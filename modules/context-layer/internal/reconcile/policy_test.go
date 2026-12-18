package reconcile

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/sources/notes"
)

var testNow = time.Date(2026, 11, 24, 12, 0, 0, 0, time.UTC)

func bptr(b bool) *bool { return &b }

func defCfg(t *testing.T) Config {
	t.Helper()
	cfg, err := ConfigFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func facts(t *testing.T, path, raw string, human *bool) Facts {
	t.Helper()
	p, err := notes.ParseFrontMatter([]byte(raw))
	return Facts{Path: path, Parsed: p, ParseErr: err, HumanCommit: human,
		LastTouch: testNow.Add(-60 * 24 * time.Hour), ActiveLinked: bptr(false)}
}

func note(sens, extra string) string {
	s := "---\nid: n1\ntype: knowledge\nstatus: active\n"
	if sens != "" {
		s += "sensitivity: " + sens + "\n"
	}
	return s + extra + "---\nBody text.\n"
}

const agentProv = "provenance: {agent: grokbot:primary, account: example-org, session: s, run: r, task: none}\n"

// VL-05 AC (Security Reviewer MC7) fail-closed tests on the request generator.
func TestJudgeAllowListFailsClosed(t *testing.T) {
	cfg := defCfg(t)
	cases := []struct {
		name  string
		path  string
		raw   string
		human *bool
		want  string
	}{
		{"normal allowed", "60-knowledge/a.md", note("normal", ""), bptr(true), ""},
		{"(a) personal the owner wrote himself", "10-personal/a.md", note("personal", agentProv), bptr(true), RefHumanPersonal},
		{"personal without agent provenance", "10-personal/a.md", note("personal", "provenance: {agent: owner}\n"), bptr(false), RefHumanPersonal},
		{"personal with unknown history", "10-personal/a.md", note("personal", agentProv), nil, RefHumanPersonal},
		{"(b) AI-made personal may be sent", "10-personal/a.md", note("personal", agentProv), bptr(false), ""},
		{"(c) unlabelled", "60-knowledge/a.md", note("", ""), bptr(false), RefUnlabelled},
		{"(c) unknown label stored as unlabelled", "60-knowledge/a.md", note("secretish", ""), bptr(false), RefUnlabelled},
		{"(c) confidential", "60-knowledge/a.md", note("confidential", ""), bptr(false), RefSensitivity},
		{"(c) third-party", "60-knowledge/a.md", note("third-party", ""), bptr(false), RefSensitivity},
		{"(c) special-category", "60-knowledge/a.md", note("special-category", ""), bptr(false), RefSensitivity},
		{"(c) financial label", "60-knowledge/a.md", note("financial", ""), bptr(false), RefFinancial},
		{"(c) 20-finance path labelled normal", "20-finance/a.md", note("normal", ""), bptr(false), RefFinancial},
		{"(c) 20-finance path upper case", "20-Finance/a.md", note("normal", ""), bptr(false), RefFinancial},
		{"people page", "50-people/bob.md", note("normal", ""), bptr(false), RefPeople},
		{"person type", "60-knowledge/a.md", strings.Replace(note("normal", ""), "type: knowledge", "type: person", 1), bptr(false), RefType},
		{"system path", "_system/rules/x.md", note("normal", ""), bptr(false), RefSystem},
		{"pinned", "60-knowledge/a.md", note("normal", "pin: true\n"), bptr(false), RefPinned},
		{"audience not all", "60-knowledge/a.md", note("normal", "audience: [grokbot:primary]\n"), bptr(false), RefAudience},
		{"decision type", "60-knowledge/a.md", strings.Replace(note("normal", ""), "type: knowledge", "type: decision", 1), bptr(false), RefType},
		{"task type", "75-tasks/a.md", strings.Replace(note("normal", ""), "type: knowledge", "type: task", 1), bptr(false), RefType},
		{"already archived", "60-knowledge/a.md", strings.Replace(note("normal", ""), "status: active", "status: archived", 1), bptr(false), RefStatus},
		{"no id", "60-knowledge/a.md", strings.Replace(note("normal", ""), "id: n1\n", "", 1), bptr(false), RefNoID},
		{"parse error", "60-knowledge/a.md", "---\nid: [\n---\nx", bptr(false), RefParse},
		{"not markdown", "60-knowledge/a.pdf", note("normal", ""), bptr(false), RefPathNotNote},
	}
	for _, tc := range cases {
		if got := JudgeRefusal(cfg, facts(t, tc.path, tc.raw, tc.human)); got != tc.want {
			t.Errorf("%s: refusal %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestFinancialOptInCoversLabelAndPath(t *testing.T) {
	env := map[string]string{EnvIncludeFinancial: "true", EnvSensitivities: "normal,personal,financial"}
	cfg, err := ConfigFromEnv(func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	if r := JudgeRefusal(cfg, facts(t, "60-knowledge/a.md", note("financial", ""), bptr(false))); r != "" {
		t.Errorf("opted-in financial label refused: %s", r)
	}
	if r := JudgeRefusal(cfg, facts(t, "20-finance/a.md", note("normal", ""), bptr(false))); r != "" {
		t.Errorf("opted-in 20-finance path refused: %s", r)
	}
	// The opt-in never admits confidential or third-party.
	if r := JudgeRefusal(cfg, facts(t, "20-finance/a.md", note("confidential", ""), bptr(false))); r == "" {
		t.Error("confidential admitted by financial opt-in")
	}
}

func TestConfigFromEnvFailsClosed(t *testing.T) {
	bad := []map[string]string{
		{EnvSensitivities: "normal,confidential"},
		{EnvSensitivities: "normal,third-party"},
		{EnvSensitivities: "normal,special-category"},
		{EnvSensitivities: "normal,financial"}, // without the opt-in
		{EnvSensitivities: "normal,bogus"},
		{EnvSensitivities: "Normal"}, // not canonical
		{EnvIncludeFinancial: "maybe"},
	}
	for _, env := range bad {
		if _, err := ConfigFromEnv(func(k string) string { return env[k] }); err == nil {
			t.Errorf("%v: accepted", env)
		}
	}
	cfg, err := ConfigFromEnv(func(string) string { return "" })
	if err != nil || !cfg.Sensitivities["normal"] || !cfg.Sensitivities["personal"] || cfg.IncludeFinancial || len(cfg.Sensitivities) != 2 {
		t.Fatalf("default config %+v %v", cfg, err)
	}
	if JudgeRefusal(Config{}, facts(t, "60-knowledge/a.md", note("normal", ""), bptr(false))) == "" {
		t.Error("zero Config must allow nothing")
	}
}

// VL-05/VL-06 AC: never judge or archive a note touched in the last 30 days
// or linked from an active workstream or task; unknown facts exclude.
func TestArchiveRecencyAndActiveLinkFailClosed(t *testing.T) {
	cfg := defCfg(t)
	base := facts(t, "60-knowledge/a.md", note("normal", ""), bptr(false))
	if r := ArchiveRefusal(cfg, base, testNow); r != "" {
		t.Fatalf("eligible base refused: %s", r)
	}
	f := base
	f.LastTouch = testNow.Add(-29 * 24 * time.Hour)
	if r := ArchiveRefusal(cfg, f, testNow); r != RefRecent {
		t.Errorf("touched 29 days ago: %q", r)
	}
	f = base
	f.LastTouch = time.Time{}
	if r := ArchiveRefusal(cfg, f, testNow); r != RefRecentUnknown {
		t.Errorf("unknown last touch: %q", r)
	}
	f = facts(t, "60-knowledge/a.md", note("normal", "updated: 2026-11-20\n"), bptr(false))
	if r := ArchiveRefusal(cfg, f, testNow); r != RefRecent {
		t.Errorf("front-matter updated 4 days ago: %q", r)
	}
	f = base
	f.ActiveLinked = bptr(true)
	if r := ArchiveRefusal(cfg, f, testNow); r != RefActiveLink {
		t.Errorf("actively linked: %q", r)
	}
	f = base
	f.ActiveLinked = nil
	if r := ArchiveRefusal(cfg, f, testNow); r != RefActiveUnknown {
		t.Errorf("unknown links: %q", r)
	}
}

// L-4 (SA-RPT-20261124-21, Q3): git itself compares trailer keys
// case-insensitively, but here only the exact key "Agent:" counts. A
// case-variant key ("agent:", "AGENT:", "Agent :") is treated as no agent
// trailer, so the commit counts as human and the note is excluded. This only
// ever narrows "AI-made" (fail closed); it must never widen it.
func TestCommitAgentCaseVariantTrailerIsHuman(t *testing.T) {
	for _, msg := range []string{
		"note\n\nagent: grokbot:x\n",
		"note\n\nAGENT: grokbot:x\n",
		"note\n\naGeNt: grokbot:x\n",
		"note\n\nAgent : grokbot:x\n",
		" note\n\n Agent: grokbot:x\n",
	} {
		if a := CommitAgent(msg); a != "" {
			t.Errorf("%q gave agent %q", msg, a)
		}
		if h := HumanAuthored([]string{msg}); h == nil || !*h {
			t.Errorf("%q not human", msg)
		}
	}
	if CommitAgent("note\n\nAgent: grokbot:x\n") != "grokbot:x" {
		t.Error("exact Agent: trailer not recognised")
	}
}

func TestCommitAgentAndHumanAuthored(t *testing.T) {
	agent := "primary-bot: record x — y\n\nAgent: grokbot:primary\nAccount: example-org\n"
	human := "Fix typo\n"
	fake := "note\n\nAgent: owner\n"
	if CommitAgent(agent) != "grokbot:primary" || CommitAgent(human) != "" || CommitAgent(fake) != "" {
		t.Fatal("CommitAgent")
	}
	if h := HumanAuthored([]string{agent, agent}); h == nil || *h {
		t.Error("all-agent history must be AI-made")
	}
	if h := HumanAuthored([]string{agent, human}); h == nil || !*h {
		t.Error("one human commit must count")
	}
	if HumanAuthored(nil) != nil {
		t.Error("empty history must be unknown")
	}
	for _, id := range []string{"grokbot:architect", "claude-code", "claude-code:owner", "hermes"} {
		if !IsAgentID(id) {
			t.Errorf("%s not an agent", id)
		}
	}
	for _, id := range []string{"", "owner", "Context Owner", "grokbot:", "grokbot:primary bot", "human"} {
		if IsAgentID(id) {
			t.Errorf("%q is an agent", id)
		}
	}
	_ = errors.New
}

// MS-11 AC7: mail (any non-note source) never reaches the judge.
func TestMS11JudgeRefusesMailSource(t *testing.T) {
	for _, src := range []string{"email", "whatsapp", "contacts", "calendar"} {
		if got := JudgeRefusal(Config{}, Facts{Source: src, Path: "60-knowledge/a.md"}); got != RefNotNotes {
			t.Errorf("source %q: refusal %q, want %q", src, got, RefNotNotes)
		}
		if got := ArchiveRefusal(Config{}, Facts{Source: src, Path: "60-knowledge/a.md"}, time.Now()); got != RefNotNotes {
			t.Errorf("archive, source %q: refusal %q", src, got)
		}
	}
	if got := JudgeRefusal(Config{}, Facts{Source: "notes", Path: "60-knowledge/a.md"}); got == RefNotNotes {
		t.Error("the notes source must not be refused as non-notes")
	}
}

// Counsel DPIA v3: deleted-but-retained content is never judged or archived,
// whatever else is true of it; the same facts undeleted are not refused for it.
func TestMS11cDeletedRetainedContentIsNeverJudged(t *testing.T) {
	f := Facts{Source: "notes", Path: "60-knowledge/a.md", Deleted: true}
	if got := JudgeRefusal(Config{}, f); got != RefDeleted {
		t.Fatalf("judge refusal = %q, want %q", got, RefDeleted)
	}
	if got := ArchiveRefusal(Config{}, f, time.Now()); got != RefDeleted {
		t.Fatalf("archive refusal = %q, want %q", got, RefDeleted)
	}
	f.Deleted = false
	if got := JudgeRefusal(Config{}, f); got == RefDeleted {
		t.Fatal("a live note was refused as deleted")
	}
}
