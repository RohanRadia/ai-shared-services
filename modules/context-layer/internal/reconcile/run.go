package reconcile

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/example-org/ai-context-layer/internal/sources/notes"
	"github.com/example-org/ai-context-layer/internal/store"
)

// Detection defaults (memory-reconciliation.md 4.2).
const (
	DefaultSimMin = 0.78
	DefaultTopK   = 8
	// Caller is the ledger caller for judge spend.
	Caller = "reconcile"
	// MaxJudgeCallsPerRun mirrors the ledger's per-run judge cap (90) as a
	// local backstop.
	MaxJudgeCallsPerRun = 90
	// CircuitBreakerFloor is the minimum archive count that trips the
	// breaker; the breaker is max(20, 5% of active notes) (FF-RC-03).
	CircuitBreakerFloor = 20

	// Observe notice reasons.
	ReasonCircuitBreaker = "circuit_breaker"
	ReasonJudgeError     = "judge_error"
	ReasonConfig         = "config_error"
	ReasonStore          = "store_error"
)

// Source reads the memory repo for the judge (VM: GitHub, RO token).
type Source interface {
	Blob(ctx context.Context, sha string) ([]byte, error)
	PathCommits(ctx context.Context, path string) ([]notes.PathCommit, error)
}

// GitHubSource is the production Source.
type GitHubSource struct {
	Client           *notes.Client
	Owner, Repo, Ref string
}

func (g *GitHubSource) Blob(ctx context.Context, sha string) ([]byte, error) {
	return g.Client.Blob(ctx, g.Owner, g.Repo, sha)
}

func (g *GitHubSource) PathCommits(ctx context.Context, path string) ([]notes.PathCommit, error) {
	return g.Client.PathCommits(ctx, g.Owner, g.Repo, g.Ref, path)
}

// Runner is one reconcile worker. Zero-valued tunables take the defaults.
type Runner struct {
	Store      *store.Store
	Ledger     *store.Ledger
	Judge      Judge
	Source     Source
	Config     Config
	ConfigErr  error
	EmbedModel string
	Now        func() time.Time
	SimMin     float64
	TopK       int
}

// Result summarises a run. It carries counts and labels only.
type Result struct {
	RunID      string
	Status     string
	Reason     string
	Refused    bool
	Candidates int
	Judged     int
	JudgeCalls int
	Proposed   int
	Archives   int
	Refusals   map[string]int
	EstUSD     float64
	Proposals  []store.ReconcileProposal
}

// Notice logs an observe notice: a control that worked, not an incident.
func notice(runID, reason string) {
	slog.Warn("reconcile_observe_notice", "run_id", runID, "reason", reason)
}

func (r *Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Run executes one reconcile run. The 24-hour guard runs first and a refusal
// makes no judge call.
// The named result lets the deferred finish set Status and Reason on what the
// caller receives.
func (r *Runner) Run(ctx context.Context, trigger string) (res Result, err error) {
	res = Result{Refusals: map[string]int{}}
	id, err := r.Store.StartReconcileRun(ctx, trigger)
	if errors.Is(err, store.ErrReconcileRefused) {
		res.Refused, res.Status, res.Reason = true, store.ReconcileRefused, store.ReasonRunRate24h
		notice("", store.ReasonRunRate24h)
		return res, nil
	}
	if err != nil {
		return res, err
	}
	res.RunID = id
	status, reason := store.ReconcileDone, ""
	defer func() {
		fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		res.Status, res.Reason = status, reason
		if reason != "" {
			notice(id, reason)
		}
		if ferr := r.Store.FinishReconcileRun(fctx, id, status, reason, store.ReconcileRunTotals{
			Candidates: res.Candidates, Judged: res.Judged, Proposed: res.Proposed, EstUSD: res.EstUSD,
		}); ferr != nil {
			slog.Error("reconcile finish failed", "run_id", id, "err", ferr)
		}
	}()
	if r.ConfigErr != nil || len(r.Config.Sensitivities) == 0 {
		status, reason = store.ReconcileFailed, ReasonConfig
		return res, nil
	}
	pairs, err := r.candidates(ctx)
	if err != nil {
		status, reason = store.ReconcileFailed, ReasonStore
		return res, err
	}
	res.Candidates = len(pairs)
	var props []store.ReconcileProposal
	var decided []store.ReconcilePairDecision
	facts := map[string]*noteFacts{}
	var links *LinkIndex
	for _, cp := range pairs {
		if ctx.Err() != nil {
			status, reason = store.ReconcileFailed, "cancelled"
			break
		}
		oldF := r.facts(ctx, facts, cp.Old, true)
		newF := r.facts(ctx, facts, cp.New, cp.New.personal())
		if ref := JudgeRefusal(r.Config, newF.Facts); ref != "" {
			res.Refusals[ref]++
			continue
		}
		if links == nil {
			links = r.linkIndex(ctx)
		}
		oldF.ActiveLinked = activeLinked(links, cp.Old.Path, oldF.Parsed.Matter.ID)
		if ref := ArchiveRefusal(r.Config, oldF.Facts, r.now()); ref != "" {
			res.Refusals[ref]++
			continue
		}
		// The note ids written into a proposal are the parsed front-matter
		// ids, re-read from the blob, never from judge output.
		if oldF.Parsed.Matter.ID != cp.Old.NoteID || newF.Parsed.Matter.ID != cp.New.NoteID {
			res.Refusals["id_mismatch"]++
			continue
		}
		pair := Pair{Old: noteText(oldF.Parsed), New: noteText(newF.Parsed)}
		v, stop := r.call(ctx, id, pair, &res)
		if stop != "" {
			status, reason = stopStatus(stop), stop
			break
		}
		if v == nil {
			decided = append(decided, store.ReconcilePairDecision{OldBlob: cp.Old.BlobSHA, NewBlob: cp.New.BlobSHA, Decision: "invalid"})
			continue
		}
		var rev *Verdict
		if NeedsReverse(*v) && QuotesVerified(*v, pair) {
			rv, stop := r.call(ctx, id, Pair{Old: pair.New, New: pair.Old}, &res)
			if stop != "" {
				status, reason = stopStatus(stop), stop
				break
			}
			if rv == nil {
				rv = &Verdict{Relation: RelSupersedes} // unreadable reverse = inconsistent
			}
			rev = rv
		}
		res.Judged++
		op := Decide(*v, pair, rev)
		decided = append(decided, store.ReconcilePairDecision{OldBlob: cp.Old.BlobSHA, NewBlob: cp.New.BlobSHA, Decision: op})
		if op == OpNoop {
			continue
		}
		ev := map[string]any{
			"old_quote": v.OldQuote, "new_quote": v.NewQuote, "reason": clipRunes(v.Reason, 300),
			"similarity": math.Round(cp.Sim*1000) / 1000,
		}
		if v.ValidTo != nil {
			ev["valid_to"] = clipRunes(*v.ValidTo, 10)
		}
		props = append(props, store.ReconcileProposal{
			Op: op, OldNoteID: cp.Old.NoteID, OldBlob: cp.Old.BlobSHA, NewNoteID: cp.New.NoteID,
			NewBlob: cp.New.BlobSHA, Relation: v.Relation, Confidence: v.Confidence, Evidence: ev,
		})
		if op == OpArchive {
			res.Archives++
		}
	}
	active, err := r.Store.ActiveNoteCount(ctx)
	if err != nil {
		status, reason = store.ReconcileFailed, ReasonStore
		return res, err
	}
	if res.Archives > BreakerLimit(active) {
		// FF-RC-03: abort, propose nothing, record the observe notice.
		// Judged pairs are not recorded either, so nothing is lost.
		status, reason = store.ReconcileAborted, ReasonCircuitBreaker
		res.Proposed = 0
		return res, nil
	}
	if err := r.Store.SaveReconcileResults(ctx, id, props, decided); err != nil {
		status, reason = store.ReconcileFailed, ReasonStore
		return res, err
	}
	res.Proposed = len(props)
	res.Proposals = props
	return res, nil
}

// BreakerLimit is max(20, 5% of active notes).
func BreakerLimit(active int) int {
	five := int(math.Ceil(float64(active) * 0.05))
	if five > CircuitBreakerFloor {
		return five
	}
	return CircuitBreakerFloor
}

func stopStatus(reason string) string {
	if strings.HasPrefix(reason, "cap:") {
		return store.ReconcileDone
	}
	return store.ReconcileFailed
}

// call reserves, calls the judge once, and settles. It returns the verdict
// (nil for a billed invalid verdict) or a stop reason that ends the run: a
// cap hit ("cap:<name>"), a ledger error, or a judge transport error.
func (r *Runner) call(ctx context.Context, runID string, p Pair, res *Result) (*Verdict, string) {
	if res.JudgeCalls >= MaxJudgeCallsPerRun {
		return nil, "cap:" + store.CapRunJudge
	}
	if r.Ledger == nil || r.Judge == nil {
		return nil, ReasonConfig
	}
	lid, err := r.Ledger.Reserve(ctx, store.PurposeJudge, Caller, JudgeModel, runID, ReserveUSD)
	if err != nil {
		var ch *store.CapHitError
		if errors.As(err, &ch) {
			return nil, "cap:" + ch.Cap
		}
		return nil, "ledger_unavailable"
	}
	res.JudgeCalls++
	wctx := context.WithoutCancel(ctx)
	v, usage, err := r.Judge.Judge(ctx, p)
	switch {
	case err == nil:
		cost := usage.CostUSD()
		res.EstUSD += cost
		_ = r.Ledger.Settle(wctx, lid, cost)
		return &v, ""
	case errors.Is(err, ErrNeverSent):
		_ = r.Ledger.Fail(wctx, lid)
		res.JudgeCalls--
		return nil, ReasonJudgeError
	case errors.Is(err, ErrBadVerdict):
		cost := usage.CostUSD()
		res.EstUSD += cost
		_ = r.Ledger.Settle(wctx, lid, cost)
		return nil, ""
	default:
		// Timeout, 4xx/5xx, or unknown: count at least the reservation and
		// stop the run; unjudged candidates stay queued.
		res.EstUSD += ReserveUSD
		_ = r.Ledger.SettleUnknown(wctx, lid, usage.CostUSD())
		return nil, ReasonJudgeError
	}
}

// candidate is one note row with its parsed front-matter gate fields.
type candidate struct {
	store.ReconcileNote
	relates map[string]bool
	tags    map[string]bool
	stream  string
	world   time.Time
}

func (c candidate) personal() bool { return c.Sensitivity != nil && *c.Sensitivity == "personal" }

// CandidatePair is an (older, newer) pair that passed every cheap gate.
type CandidatePair struct {
	Old, New candidate
	Sim      float64
}

func (r *Runner) candidates(ctx context.Context) ([]CandidatePair, error) {
	sens := make([]string, 0, len(r.Config.Sensitivities))
	for s := range r.Config.Sensitivities {
		sens = append(sens, s)
	}
	sort.Strings(sens)
	rows, err := r.Store.ReconcileNotes(ctx, r.EmbedModel, sens)
	if err != nil {
		return nil, err
	}
	checkpoint, err := r.Store.LastDoneReconcileRunStart(ctx)
	if err != nil {
		return nil, err
	}
	decided, err := r.Store.DecidedReconcilePairs(ctx)
	if err != nil {
		return nil, err
	}
	cands := make([]candidate, 0, len(rows))
	for _, row := range rows {
		if ReconcilePathExcluded(row.Path) {
			continue
		}
		c := candidate{ReconcileNote: row}
		var fm map[string]any
		if json.Unmarshal(row.FrontMatter, &fm) != nil {
			continue
		}
		liftTopicKeys(fm)
		c.relates = stringSet(fm["relates_to"])
		c.tags = stringSet(fm["tags"])
		if s, ok := fm["workstream"].(string); ok {
			c.stream = strings.ToLower(strings.TrimSpace(s))
		}
		c.world = worldDate(fm, row.NoteUpdated)
		if c.world.IsZero() {
			continue // no world time: the order gate cannot pass
		}
		cands = append(cands, c)
	}
	simMin, topK := r.SimMin, r.TopK
	if simMin <= 0 {
		simMin = DefaultSimMin
	}
	if topK <= 0 {
		topK = DefaultTopK
	}
	seen := map[[2]string]bool{}
	var out []CandidatePair
	for _, n := range cands {
		if !checkpoint.IsZero() && !n.IndexedAt.After(checkpoint) {
			continue
		}
		var mine []CandidatePair
		for _, o := range cands {
			if o.Path == n.Path || o.NoteID == n.NoteID || o.BlobSHA == n.BlobSHA {
				continue
			}
			if !o.world.Before(n.world) {
				continue
			}
			key := [2]string{o.BlobSHA, n.BlobSHA}
			if decided[key] || seen[key] {
				continue
			}
			sim := cosine(o.Vector, n.Vector)
			if sim < simMin || !SameTopic(o.relates, n.relates, o.tags, n.tags, o.stream, n.stream) {
				continue
			}
			mine = append(mine, CandidatePair{Old: o, New: n, Sim: sim})
		}
		sort.Slice(mine, func(i, j int) bool { return mine[i].Sim > mine[j].Sim })
		if len(mine) > topK {
			mine = mine[:topK]
		}
		for _, p := range mine {
			seen[[2]string{p.Old.BlobSHA, p.New.BlobSHA}] = true
			out = append(out, p)
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Sim != out[j].Sim {
			return out[i].Sim > out[j].Sim
		}
		return out[i].Old.Path+out[i].New.Path < out[j].Old.Path+out[j].New.Path
	})
	return out, nil
}

// liftTopicKeys copies relates_to, tags, workstream and valid_from from
// fm["Extra"] to the top level of fm. The indexer stores notes.FrontMatter
// with json.Marshal and no JSON tags, so these free-form keys (which are not
// typed fields) are nested under "Extra" in note_files.front_matter. Only
// these four keys are lifted, and an existing top-level key is never
// overwritten. Nothing else in Extra (sensitivity-like or audience-like
// keys, owner, ...) may influence candidate selection.
func liftTopicKeys(fm map[string]any) {
	extra, ok := fm["Extra"].(map[string]any)
	if !ok {
		return
	}
	for _, k := range []string{"relates_to", "tags", "workstream", "valid_from"} {
		if _, exists := fm[k]; exists {
			continue
		}
		if v, ok := extra[k]; ok {
			fm[k] = v
		}
	}
}

// SameTopic is the entity/topic gate: a shared relates_to id, the same
// workstream, or at least two shared tags.
func SameTopic(ra, rb, ta, tb map[string]bool, sa, sb string) bool {
	for k := range ra {
		if rb[k] {
			return true
		}
	}
	if sa != "" && sa == sb {
		return true
	}
	shared := 0
	for k := range ta {
		if tb[k] {
			shared++
		}
	}
	return shared >= 2
}

func stringSet(v any) map[string]bool {
	out := map[string]bool{}
	switch t := v.(type) {
	case string:
		if s := strings.ToLower(strings.TrimSpace(t)); s != "" {
			out[s] = true
		}
	case []any:
		for _, e := range t {
			if s, ok := e.(string); ok {
				if s = strings.ToLower(strings.TrimSpace(s)); s != "" {
					out[s] = true
				}
			}
		}
	}
	return out
}

// worldDate is valid_from if present, else the front-matter updated date.
func worldDate(fm map[string]any, updated *time.Time) time.Time {
	if s, ok := fm["valid_from"].(string); ok {
		for _, layout := range []string{"2006-01-02", time.RFC3339} {
			if t, err := time.Parse(layout, strings.TrimSpace(s)); err == nil {
				return t
			}
		}
	}
	if updated != nil {
		return *updated
	}
	return time.Time{}
}

func cosine(a, b []float32) float64 {
	if len(a) == 0 || len(a) != len(b) {
		return 0
	}
	var dot, na, nb float64
	for i := range a {
		dot += float64(a[i]) * float64(b[i])
		na += float64(a[i]) * float64(a[i])
		nb += float64(b[i]) * float64(b[i])
	}
	if na == 0 || nb == 0 {
		return 0
	}
	return dot / (math.Sqrt(na) * math.Sqrt(nb))
}

type noteFacts struct {
	Facts
	fetched bool
}

// facts loads a note's blob (verifying its git blob SHA) and, when needed,
// its path history. Any failure leaves the fact unknown, which excludes.
func (r *Runner) facts(ctx context.Context, cache map[string]*noteFacts, c candidate, history bool) *noteFacts {
	f, ok := cache[c.BlobSHA+"\x00"+c.Path]
	if !ok {
		f = &noteFacts{Facts: Facts{Path: c.Path}}
		raw, err := r.Source.Blob(ctx, c.BlobSHA)
		if err == nil && GitBlobSHA(raw) != c.BlobSHA {
			err = errors.New("reconcile: blob sha mismatch")
		}
		if err != nil {
			f.ParseErr = err
		} else {
			f.Parsed, f.ParseErr = notes.ParseFrontMatter(raw)
		}
		cache[c.BlobSHA+"\x00"+c.Path] = f
	}
	if history && !f.fetched {
		f.fetched = true
		commits, err := r.Source.PathCommits(ctx, c.Path)
		if err == nil && len(commits) > 0 {
			msgs := make([]string, len(commits))
			for i, cm := range commits {
				msgs[i] = cm.Message
				if cm.Committed.After(f.LastTouch) {
					f.LastTouch = cm.Committed
				}
			}
			f.HumanCommit = HumanAuthored(msgs)
		}
	}
	return f
}

// linkIndex builds the active-link index from every workstream and task blob.
// A blob that cannot be read marks the index incomplete (all unknown).
func (r *Runner) linkIndex(ctx context.Context) *LinkIndex {
	ix := NewLinkIndex()
	linkers, err := r.Store.ReconcileLinkerNotes(ctx)
	if err != nil {
		ix.Complete = false
		return ix
	}
	for _, l := range linkers {
		raw, err := r.Source.Blob(ctx, l.BlobSHA)
		if err != nil || GitBlobSHA(raw) != l.BlobSHA {
			ix.Complete = false
			continue
		}
		ix.AddRaw(l.Path, raw)
	}
	return ix
}

func activeLinked(ix *LinkIndex, path, id string) *bool {
	if ix == nil || !ix.Complete {
		return nil
	}
	v := ix.Linked(path, id)
	return &v
}

// GitBlobSHA is git's blob id for content.
func GitBlobSHA(raw []byte) string {
	h := sha1.New()
	fmt.Fprintf(h, "blob %d\x00", len(raw))
	h.Write(raw)
	return hex.EncodeToString(h.Sum(nil))
}

// noteText is the judge's view of a note: allow-listed header fields and the
// first MaxBodyChars of the body. No path, id, provenance or other keys.
func noteText(p notes.ParsedNote) NoteText {
	m := p.Matter
	var h strings.Builder
	line := func(k, v string) {
		v = strings.TrimSpace(strings.ReplaceAll(v, "\n", " "))
		if v != "" {
			fmt.Fprintf(&h, "%s: %s\n", k, clipRunes(v, 200))
		}
	}
	line("title", m.Title)
	line("type", m.Type)
	line("status", m.StatusOrDefault())
	if m.Updated != nil {
		line("updated", m.Updated.Format("2006-01-02"))
	}
	if s, ok := m.Extra["valid_from"].(string); ok {
		line("valid_from", s)
	}
	return NoteText{Header: strings.TrimRight(h.String(), "\n"), Body: clipRunes(p.Body, MaxBodyChars)}
}

func clipRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	r := []rune(s)
	return string(r[:n])
}

// WeeklyDue reports whether the weekly run is due: the newest Sunday 02:00
// Europe/London at or before now has no run started since.
func WeeklyDue(now, lastStart time.Time) bool {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		return false
	}
	l := now.In(loc)
	daysBack := int(l.Weekday()) // Sunday = 0
	anchor := time.Date(l.Year(), l.Month(), l.Day()-daysBack, 2, 0, 0, 0, loc)
	if anchor.After(l) {
		anchor = anchor.AddDate(0, 0, -7)
	}
	return lastStart.Before(anchor)
}
