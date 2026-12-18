// Package reconcile is the weekly tidy-up: detect candidate pairs, judge them
// on Vertex in europe-west2 through the spend ledger, and store proposals
// (VL-05). The box-side apply (VL-06, package tidyup) re-checks every rule in
// this file from the file at HEAD before it writes anything (ADR-0012,
// Security Reviewer ruling 7). Everything here fails closed: an unknown fact excludes
// the note.
package reconcile

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/sources/notes"
)

// Config is the judge and apply allow-list. The zero value allows nothing.
type Config struct {
	// Sensitivities that may reach the judge. Only "normal" and "personal"
	// (AI-made only) are accepted, plus "financial" with IncludeFinancial.
	Sensitivities map[string]bool
	// IncludeFinancial is the owner's explicit opt-in for financial notes
	// (sensitivity financial or a 20-finance/ path). Default false.
	IncludeFinancial bool
}

// DefaultSensitivities is RECONCILE_SENSITIVITIES when unset (Security Reviewer MC7).
const DefaultSensitivities = "normal,personal"

// Env names.
const (
	EnvSensitivities    = "RECONCILE_SENSITIVITIES"
	EnvIncludeFinancial = "RECONCILE_INCLUDE_FINANCIAL"
)

// ConfigFromEnv parses the allow-list. Any value other than normal,
// personal, or financial-with-opt-in is a configuration error: the caller
// must refuse the run rather than guess (fail closed).
func ConfigFromEnv(getenv func(string) string) (Config, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	cfg := Config{Sensitivities: map[string]bool{}}
	switch strings.ToLower(strings.TrimSpace(getenv(EnvIncludeFinancial))) {
	case "", "false", "0", "no", "off":
	case "true", "1", "yes", "on":
		cfg.IncludeFinancial = true
	default:
		return Config{}, fmt.Errorf("reconcile: %s must be true or false", EnvIncludeFinancial)
	}
	raw := getenv(EnvSensitivities)
	if strings.TrimSpace(raw) == "" {
		raw = DefaultSensitivities
	}
	for _, part := range strings.Split(raw, ",") {
		v := strings.TrimSpace(part)
		canon := notes.NormaliseSensitivity(v)
		if canon == nil || *canon != v {
			return Config{}, fmt.Errorf("reconcile: %s value %q is not allowed", EnvSensitivities, v)
		}
		switch *canon {
		case "normal", "personal":
		case "financial":
			if !cfg.IncludeFinancial {
				return Config{}, fmt.Errorf("reconcile: financial needs %s=true", EnvIncludeFinancial)
			}
		default:
			return Config{}, fmt.Errorf("reconcile: %s value %q is never allowed", EnvSensitivities, v)
		}
		cfg.Sensitivities[*canon] = true
	}
	return cfg, nil
}

// Refusal codes. They are labels only: no path, title or note text.
const (
	RefParse         = "parse_error"
	RefNoID          = "no_note_id"
	RefUnlabelled    = "unlabelled"
	RefSensitivity   = "sensitivity_excluded"
	RefFinancial     = "financial_not_opted_in"
	RefHumanPersonal = "personal_not_ai_made"
	RefAudience      = "audience_not_all"
	RefSystem        = "system_path"
	RefPeople        = "people_page"
	RefPinned        = "pinned"
	RefType          = "type_excluded"
	RefStatus        = "status_excluded"
	RefRecent        = "touched_last_30_days"
	RefRecentUnknown = "last_touch_unknown"
	RefActiveLink    = "linked_from_active"
	RefActiveUnknown = "active_links_unknown"
	RefPathNotNote   = "path_not_indexable"
	RefNotNotes      = "source_not_notes" // MS-11: mail (or any non-note) is never judged
	RefDeleted       = "deleted_retained" // MS-11c: deleted-but-retained content is never judged
)

// RecencyWindow is the "touched in the last 30 days" exclusion (ADR-0012 3a).
const RecencyWindow = 30 * 24 * time.Hour

// EligibleTypes may be judged or archived (memory-reconciliation.md 4.1).
// decision, adr, rule, bot, review, person and task are never touched;
// artifacts are never auto-archived (section 7), so they are out too.
var EligibleTypes = map[string]bool{"workstream": true, "knowledge": true, "project": true, "log": true}

// EligibleStatuses are the statuses a note may be archived from.
var EligibleStatuses = map[string]bool{"active": true, "waiting": true, "dormant": true}

// Facts is what the policy needs about one note. Pointer fields are nil when
// unknown; unknown always excludes.
type Facts struct {
	// Source names where the candidate came from. Empty or "notes" is the
	// memory repository, the only thing the judge reads. Anything else, mail
	// above all (documents with source "email"), is refused (MS-11 AC7).
	Source string
	// Deleted marks content the owner's mailbox deleted and that is only
	// retained for the 2-year hold (documents.deleted_at). It is never judged
	// or archived, whatever its source says (Counsel DPIA v3).
	Deleted  bool
	Path     string
	Parsed   notes.ParsedNote
	ParseErr error
	// HumanCommit: true if any commit touching the path lacks an agent
	// Agent: trailer. nil = history unavailable.
	HumanCommit *bool
	// LastTouch is the newest commit time on the path. Zero = unknown.
	LastTouch time.Time
	// ActiveLinked: linked from an active workstream or task. nil = unknown.
	ActiveLinked *bool
}

// JudgeRefusal returns "" if the note may be sent to the judge, else a
// refusal code. It applies to both notes of a pair (privacy and type).
func JudgeRefusal(cfg Config, f Facts) string {
	if f.Deleted {
		return RefDeleted
	}
	if f.Source != "" && f.Source != "notes" {
		return RefNotNotes
	}
	if f.ParseErr != nil {
		return RefParse
	}
	if !notes.IndexablePath(f.Path) {
		return RefPathNotNote
	}
	m := f.Parsed.Matter
	lower := strings.ToLower(strings.TrimPrefix(strings.ReplaceAll(f.Path, "\\", "/"), "/"))
	switch {
	case strings.HasPrefix(lower, "_system/"):
		return RefSystem
	case strings.HasPrefix(lower, "50-people/"):
		return RefPeople
	}
	if strings.TrimSpace(m.ID) == "" {
		return RefNoID
	}
	if m.Sensitivity == nil {
		return RefUnlabelled
	}
	sens := *m.Sensitivity
	financial := sens == "financial" || strings.HasPrefix(lower, "20-finance/")
	if financial && !cfg.IncludeFinancial {
		return RefFinancial
	}
	switch sens {
	case "normal", "personal":
		if !cfg.Sensitivities[sens] {
			return RefSensitivity
		}
	case "financial":
		if !cfg.Sensitivities["financial"] {
			return RefSensitivity
		}
	default: // confidential, third-party, special-category, anything else
		return RefSensitivity
	}
	if sens == "personal" {
		if !IsAgentID(m.Provenance.Agent) || f.HumanCommit == nil || *f.HumanCommit {
			return RefHumanPersonal
		}
	}
	aud := m.AudienceOrDefault()
	if len(aud) != 1 || strings.ToLower(strings.TrimSpace(aud[0])) != "all" {
		return RefAudience
	}
	if Pinned(m) {
		return RefPinned
	}
	typ := strings.ToLower(strings.TrimSpace(m.Type))
	if !EligibleTypes[typ] {
		return RefType
	}
	if !EligibleStatuses[strings.ToLower(m.StatusOrDefault())] {
		return RefStatus
	}
	return ""
}

// ArchiveRefusal is JudgeRefusal plus the archive-target rules: not touched
// in the last 30 days and not linked from an active workstream or task.
func ArchiveRefusal(cfg Config, f Facts, now time.Time) string {
	if r := JudgeRefusal(cfg, f); r != "" {
		return r
	}
	if f.LastTouch.IsZero() {
		return RefRecentUnknown
	}
	last := f.LastTouch
	if u := f.Parsed.Matter.Updated; u != nil && u.After(last) {
		last = *u
	}
	if now.Sub(last) < RecencyWindow {
		return RefRecent
	}
	if f.ActiveLinked == nil {
		return RefActiveUnknown
	}
	if *f.ActiveLinked {
		return RefActiveLink
	}
	return ""
}

// Pinned reports pin: true (any truthy spelling).
func Pinned(m notes.FrontMatter) bool {
	for k, v := range m.Extra {
		if strings.EqualFold(k, "pin") {
			switch t := v.(type) {
			case bool:
				return t
			case string:
				s := strings.ToLower(strings.TrimSpace(t))
				return s != "" && s != "false" && s != "no" && s != "0"
			default:
				return v != nil
			}
		}
	}
	return false
}

var agentIDRe = regexp.MustCompile(`^(grokbot:[a-z0-9][a-z0-9._-]{0,63}|claude-code(:[A-Za-z0-9._-]{1,64})?|hermes(:[A-Za-z0-9._-]{1,64})?)$`)

// IsAgentID reports a bot or coding-agent id (multi-agent.md 3). Anything
// else, including an empty value or a person's name, is not an agent.
func IsAgentID(s string) bool { return agentIDRe.MatchString(strings.TrimSpace(s)) }

var agentTrailerRe = regexp.MustCompile(`(?m)^Agent:[ \t]*(\S+)[ \t]*$`)

// CommitAgent returns the agent id from a commit message's Agent: trailer,
// or "" if there is none naming an agent. All bots push with one token, so
// the trailer is the only reliable author (multi-agent.md 3).
func CommitAgent(message string) string {
	for _, m := range agentTrailerRe.FindAllStringSubmatch(message, -1) {
		if IsAgentID(m[1]) {
			return m[1]
		}
	}
	return ""
}

// HumanAuthored is true if any message has no agent trailer. An empty
// history is unknown (nil): the caller excludes the note.
func HumanAuthored(messages []string) *bool {
	if len(messages) == 0 {
		return nil
	}
	human := false
	for _, msg := range messages {
		if CommitAgent(msg) == "" {
			human = true
			break
		}
	}
	return &human
}
