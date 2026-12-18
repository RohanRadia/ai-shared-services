package tidyup

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/reconcile"
	"github.com/example-org/ai-context-layer/internal/sources/notes"
)

const (
	// Actor is the writer identity in the Agent: trailer (Security Reviewer MC1).
	Actor = "grokbot:tidy-up"
	// PerRunCap: a run that would archive more archives nothing.
	PerRunCap = 20
	// WeeklyCap: rolling 7-day total of Tidy-Archived trailers.
	WeeklyCap = 20
	// RunWindow: at most one archiving run per 24 hours.
	RunWindow = 24 * time.Hour
	// TaskID is the task the auto commits are filed under.
	TaskID = "T-2026-11-24-enable-auto-tidy-up"
	// CommitName / CommitEmail are the git identity of auto commits.
	CommitName  = "grokbot tidy-up"
	CommitEmail = "grokbot-tidy-up@users.noreply.github.com"
	// EnvApplyEnabled must be exactly "true" for any write.
	EnvApplyEnabled = "RECONCILE_APPLY_ENABLED"
)

// Refusal reasons (observe notices). None of them is an email incident.
const (
	ReasonDisabled     = "disabled"
	ReasonPreflight    = "preflight"
	ReasonRunRate24h   = "run_rate_24h"
	ReasonPerRunCap    = "per_run_cap"
	ReasonWeeklyCap    = "weekly_cap"
	ReasonPushRejected = "push_rejected"
	ReasonGitError     = "git_error"
	ReasonSourceError  = "proposals_unavailable"
	ReasonRecordError  = "record_failed"
)

// Proposal is one reconcile proposal as listed by the box-reconcile MCP
// scope. Only ids, blob SHAs, relation and confidence are used; evidence
// text is never written.
type Proposal struct {
	ID         string         `json:"id"`
	Op         string         `json:"op"`
	OldNoteID  string         `json:"old_note_id"`
	OldBlob    string         `json:"old_blob"`
	NewNoteID  string         `json:"new_note_id"`
	NewBlob    string         `json:"new_blob"`
	Relation   string         `json:"relation"`
	Confidence float64        `json:"confidence"`
	Evidence   map[string]any `json:"evidence"`
	Status     string         `json:"status"`
}

// Proposals reads proposed rows and records outcomes (MCP box-reconcile).
type Proposals interface {
	ListProposed(ctx context.Context) ([]Proposal, error)
	Record(ctx context.Context, id, status, commitURL string) error
}

// Preflight is the SA-004 gate (restore test recorded, locked backup
// bucket with a fresh bundle) plus the private-repo check. Any error
// refuses the run.
type Preflight interface {
	Check(ctx context.Context, g *Git) error
}

// Applier is one tidy-up run.
type Applier struct {
	Git       *Git
	Remote    string // "origin"
	Branch    string // "main"
	RepoURL   string // https://github.com/example-org/ai-context (commit links)
	Proposals Proposals
	Preflight Preflight
	Config    reconcile.Config
	Enabled   bool
	Notices   *Notices
	Account   string
	Session   string
	Now       func() time.Time
	RunID     string
}

// Outcome is one proposal's result in a run.
type Outcome struct {
	ProposalID string
	Status     string // applied | rejected | expired | skipped
	Reason     string
	OldPath    string
}

// Result summarises a run.
type Result struct {
	RunID    string
	Refused  string // a run-level refusal reason, "" if the run went ahead
	Commit   string
	Archived int
	Outcomes []Outcome
}

func (a *Applier) now() time.Time {
	if a.Now != nil {
		return a.Now()
	}
	return time.Now()
}

func (a *Applier) refuse(res *Result, reason string, n int) (Result, error) {
	res.Refused = reason
	a.Notices.Add(Notice{RunID: res.RunID, Kind: "refused", Reason: reason, Count: n})
	return *res, nil
}

// Run applies the accepted proposals. Every refusal archives nothing and
// records an observe notice.
func (a *Applier) Run(ctx context.Context) (Result, error) {
	res := Result{RunID: a.RunID}
	if res.RunID == "" {
		res.RunID = newUUID()
	}
	if !a.Enabled {
		return a.refuse(&res, ReasonDisabled, 0)
	}
	if a.Preflight == nil {
		return a.refuse(&res, ReasonPreflight, 0)
	}
	if err := a.Preflight.Check(ctx, a.Git); err != nil {
		slog.Warn("tidy-up preflight refused", "err", err)
		return a.refuse(&res, ReasonPreflight, 0)
	}
	now := a.now()
	// Guards from git history at HEAD (durable, not a local file).
	recent, err := a.Git.Since(ctx, now.Add(-7*24*time.Hour))
	if err != nil {
		return a.refuse(&res, ReasonGitError, 0)
	}
	weekly := 0
	for _, c := range recent {
		if reconcile.CommitAgent(c.Message) != Actor {
			continue
		}
		if now.Sub(c.Time) < RunWindow {
			return a.refuse(&res, ReasonRunRate24h, 0)
		}
		n, ok := archivedTrailer(c.Message)
		if !ok {
			// An auto commit without a readable count: fail closed.
			n = WeeklyCap + 1
		}
		weekly += n
	}
	props, err := a.Proposals.ListProposed(ctx)
	if err != nil {
		return a.refuse(&res, ReasonSourceError, 0)
	}
	repo, err := a.indexRepo(ctx)
	if err != nil {
		return a.refuse(&res, ReasonGitError, 0)
	}
	type accepted struct {
		p       Proposal
		oldPath string
		newRaw  []byte
	}
	var acc []accepted
	touched := map[string]bool{}
	sort.SliceStable(props, func(i, j int) bool { return props[i].ID < props[j].ID })
	for _, p := range props {
		if p.Status != "" && p.Status != "proposed" {
			continue
		}
		if p.Op != reconcile.OpArchive {
			continue // LINK / REVIEW are never applied
		}
		st, reason, oldPath := a.check(ctx, repo, p, now)
		if st != "" {
			res.Outcomes = append(res.Outcomes, Outcome{ProposalID: p.ID, Status: st, Reason: reason, OldPath: oldPath})
			continue
		}
		if touched[strings.ToLower(p.OldNoteID)] || touched[strings.ToLower(p.NewNoteID)] {
			// One note per run, and never archive a note that another
			// accepted pair keeps as the newer one.
			res.Outcomes = append(res.Outcomes, Outcome{ProposalID: p.ID, Status: "skipped", Reason: "note_in_another_pair"})
			continue
		}
		touched[strings.ToLower(p.OldNoteID)] = true
		touched[strings.ToLower(p.NewNoteID)] = true
		acc = append(acc, accepted{p: p, oldPath: oldPath})
	}
	if len(acc) > PerRunCap {
		return a.refuse(&res, ReasonPerRunCap, len(acc))
	}
	if len(acc) > 0 && weekly+len(acc) > WeeklyCap {
		return a.refuse(&res, ReasonWeeklyCap, weekly+len(acc))
	}
	today := ukDate(now)
	var paths []string
	var lines []string
	for _, x := range acc {
		raw, err := a.Git.ReadFile(x.oldPath)
		if err != nil {
			return a.refuse(&res, ReasonGitError, 0)
		}
		ar := Archive{SupersededBy: x.p.NewNoteID, SupersededAt: today, ValidTo: validTo(x.p, today),
			Reason: reasonFor(x.p.Relation), RunID: res.RunID}
		out, err := ApplyArchive(raw, ar)
		if err != nil {
			res.Outcomes = append(res.Outcomes, Outcome{ProposalID: x.p.ID, Status: "rejected", Reason: "edit_refused", OldPath: x.oldPath})
			continue
		}
		if err := a.Git.WriteFile(x.oldPath, out); err != nil {
			return a.refuse(&res, ReasonGitError, 0)
		}
		paths = append(paths, x.oldPath)
		lines = append(lines, fmt.Sprintf("- %s -> %s (%s)", x.p.OldNoteID, x.p.NewNoteID, ar.Reason))
		res.Outcomes = append(res.Outcomes, Outcome{ProposalID: x.p.ID, Status: "applied", OldPath: x.oldPath})
	}
	if len(paths) > 0 {
		msg := a.message(res.RunID, lines)
		sha, err := a.Git.CommitFiles(ctx, msg, paths, CommitName, CommitEmail)
		if err != nil {
			return a.refuse(&res, ReasonGitError, 0)
		}
		if err := a.Git.Push(ctx, a.Remote, a.Branch); err != nil {
			slog.Warn("tidy-up push rejected; nothing applied", "err", err)
			for i := range res.Outcomes {
				if res.Outcomes[i].Status == "applied" {
					res.Outcomes[i].Status = "skipped"
					res.Outcomes[i].Reason = ReasonPushRejected
				}
			}
			return a.refuse(&res, ReasonPushRejected, len(paths))
		}
		res.Commit = sha
		res.Archived = len(paths)
	}
	// Record outcomes only after the push landed.
	recordFailed := 0
	for _, o := range res.Outcomes {
		var url string
		switch o.Status {
		case "applied":
			url = strings.TrimSuffix(a.RepoURL, "/") + "/commit/" + res.Commit
		case "rejected", "expired":
		default:
			continue
		}
		if err := a.Proposals.Record(ctx, o.ProposalID, o.Status, url); err != nil {
			recordFailed++
		}
	}
	if recordFailed > 0 {
		a.Notices.Add(Notice{RunID: res.RunID, Kind: "warning", Reason: ReasonRecordError, Count: recordFailed, Commit: res.Commit})
	}
	a.Notices.Add(Notice{RunID: res.RunID, Kind: "run", Reason: "ok", Count: res.Archived, Commit: res.Commit})
	return res, nil
}

func (a *Applier) message(runID string, lines []string) string {
	account := a.Account
	if account == "" {
		account = "example-org"
	}
	session := a.Session
	if session == "" {
		session = "tidy-up-" + ukDate(a.now())
	}
	return fmt.Sprintf("tidy-up: archive %d superseded note(s)\n\nAutomatic tidy-up (ADR-0012). Front matter only; bodies unchanged.\nRevert with: git revert <this commit>\n\n%s\n\nAgent: %s\nAccount: %s\nSession: %s\nRun: %s\nTask: %s\nTidy-Archived: %d\n",
		len(lines), strings.Join(lines, "\n"), Actor, account, session, runID, TaskID, len(lines))
}

var archivedRe = regexp.MustCompile(`(?m)^Tidy-Archived:\s*(\d{1,4})\s*$`)

func archivedTrailer(msg string) (int, bool) {
	m := archivedRe.FindAllStringSubmatch(msg, -1)
	if len(m) != 1 {
		return 0, false
	}
	n, err := strconv.Atoi(m[0][1])
	return n, err == nil
}

func reasonFor(rel string) string {
	if rel == reconcile.RelDuplicate {
		return ReasonDuplicate
	}
	return ReasonSuperseded
}

// validTo is the judge's date only when it is a valid date not after today;
// otherwise today.
func validTo(p Proposal, today string) string {
	if v, ok := p.Evidence["valid_to"].(string); ok && validDate(v) && v <= today {
		return v
	}
	return today
}

func ukDate(t time.Time) string {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		return t.UTC().Format("2006-01-02")
	}
	return t.In(loc).Format("2006-01-02")
}

func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// repoIndex is the repository at HEAD: note ids to paths and the active
// link index.
type repoIndex struct {
	ids   map[string][]string // lower-case id -> paths
	links *reconcile.LinkIndex
}

var (
	rawIDRe   = regexp.MustCompile(`(?mi)^id:\s*["']?([^"'\s#]+)`)
	rawTypeRe = regexp.MustCompile(`(?mi)^type:\s*["']?(task|workstream)\b`)
)

func (a *Applier) indexRepo(ctx context.Context) (*repoIndex, error) {
	files, err := a.Git.Files(ctx)
	if err != nil {
		return nil, err
	}
	ix := &repoIndex{ids: map[string][]string{}, links: reconcile.NewLinkIndex()}
	for _, f := range files {
		if !strings.HasSuffix(strings.ToLower(f), ".md") {
			continue
		}
		raw, err := a.Git.ReadFile(f)
		if err != nil {
			return nil, err
		}
		parsed, perr := notes.ParseFrontMatter(raw)
		lower := strings.ToLower(f)
		linkerFolder := strings.HasPrefix(lower, "70-workstreams/") || strings.HasPrefix(lower, "75-tasks/")
		if perr != nil {
			// Fail closed: an unreadable note still claims its id, and an
			// unreadable possible linker makes the link index unknown.
			if m := rawIDRe.FindSubmatch(raw); m != nil {
				id := strings.ToLower(string(m[1]))
				ix.ids[id] = append(ix.ids[id], f)
			}
			if linkerFolder || rawTypeRe.Match(raw) {
				ix.links.Complete = false
			}
			continue
		}
		if id := strings.ToLower(strings.TrimSpace(parsed.Matter.ID)); id != "" {
			ix.ids[id] = append(ix.ids[id], f)
		}
		if reconcile.IsActiveLinker(f, parsed.Matter) {
			ix.links.Add(parsed.Matter, parsed.Body)
		}
	}
	return ix, nil
}

// check re-resolves one proposal at HEAD and re-applies every rule from the
// file itself. It returns "" when the proposal may be applied, else the
// outcome status (rejected / expired) and a reason code.
func (a *Applier) check(ctx context.Context, ix *repoIndex, p Proposal, now time.Time) (string, string, string) {
	switch p.Relation {
	case reconcile.RelSupersedes:
		if p.Confidence < reconcile.ThresholdSupersedes {
			return "rejected", "confidence", ""
		}
	case reconcile.RelDuplicate:
		if p.Confidence < reconcile.ThresholdDuplicate {
			return "rejected", "confidence", ""
		}
	default:
		return "rejected", "relation", ""
	}
	if !noteIDRe.MatchString(p.OldNoteID) || !noteIDRe.MatchString(p.NewNoteID) || strings.EqualFold(p.OldNoteID, p.NewNoteID) {
		return "rejected", "bad_id", ""
	}
	oldPaths := ix.ids[strings.ToLower(p.OldNoteID)]
	newPaths := ix.ids[strings.ToLower(p.NewNoteID)]
	switch {
	case len(oldPaths) == 0 || len(newPaths) == 0:
		return "expired", "missing_at_head", ""
	case len(oldPaths) > 1 || len(newPaths) > 1:
		return "rejected", "duplicate_id", ""
	}
	oldPath, newPath := oldPaths[0], newPaths[0]
	oldRaw, err1 := a.Git.ReadFile(oldPath)
	newRaw, err2 := a.Git.ReadFile(newPath)
	if err1 != nil || err2 != nil {
		return "expired", "unreadable", oldPath
	}
	if reconcile.GitBlobSHA(oldRaw) != p.OldBlob || reconcile.GitBlobSHA(newRaw) != p.NewBlob {
		return "expired", "changed_since_proposal", oldPath
	}
	oldF := a.facts(ctx, ix, oldPath, oldRaw)
	newF := a.facts(ctx, ix, newPath, newRaw)
	if oldF.Parsed.Matter.ID != p.OldNoteID || newF.Parsed.Matter.ID != p.NewNoteID {
		return "rejected", "id_mismatch", oldPath
	}
	if r := reconcile.JudgeRefusal(a.Config, newF); r != "" {
		return "rejected", "new_" + r, oldPath
	}
	if r := reconcile.ArchiveRefusal(a.Config, oldF, now); r != "" {
		return "rejected", r, oldPath
	}
	return "", "", oldPath
}

func (a *Applier) facts(ctx context.Context, ix *repoIndex, p string, raw []byte) reconcile.Facts {
	f := reconcile.Facts{Path: p}
	f.Parsed, f.ParseErr = notes.ParseFrontMatter(raw)
	commits, err := a.Git.PathLog(ctx, p)
	if err == nil && len(commits) > 0 {
		msgs := make([]string, len(commits))
		for i, c := range commits {
			msgs[i] = c.Message
			if c.Time.After(f.LastTouch) {
				f.LastTouch = c.Time
			}
		}
		f.HumanCommit = reconcile.HumanAuthored(msgs)
	}
	if ix.links.Complete {
		v := ix.links.Linked(p, f.Parsed.Matter.ID)
		f.ActiveLinked = &v
	}
	return f
}

// ErrRefused is returned by callers that need an error for a refused run.
var ErrRefused = errors.New("tidyup: run refused")
