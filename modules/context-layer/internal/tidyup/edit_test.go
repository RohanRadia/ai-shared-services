package tidyup

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"strings"
	"testing"
)

var testArchive = Archive{SupersededBy: "new-1", SupersededAt: "2026-11-24", ValidTo: "2026-11-20", Reason: ReasonSuperseded, RunID: "0b3c5d7e-1111-4222-8333-444455556666"}

func TestApplyArchiveEdits(t *testing.T) {
	in := "---\nid: old-1\ntype: knowledge\nstatus: active # keep?\ntags: [a, b]\nsensitivity: normal\n---\nBody line 1\n---\nnot a header\n"
	out, err := ApplyArchive([]byte(in), testArchive)
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.HasSuffix(s, "---\nBody line 1\n---\nnot a header\n") {
		t.Errorf("body changed:\n%s", s)
	}
	for _, want := range []string{"\nstatus: archived\n", "\ntags: [a, b]\n", "\nsuperseded_by: new-1\n", "\nreconciled_by: tidy-up@0b3c5d7e-1111-4222-8333-444455556666\n"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %q", want)
		}
	}
}

func TestApplyArchiveRefusals(t *testing.T) {
	cases := map[string]string{
		"multi-line status": "---\nid: a\nstatus: |\n  active\n---\nb\n",
		"block list key":    "---\nid: a\nsuperseded_by:\n  - x\n---\nb\n",
		"case variant":      "---\nid: a\nStatus: active\n---\nb\n",
		"repeated key":      "---\nid: a\nvalid_to: 2026-01-01\nvalid_to: 2026-01-02\n---\nb\n",
		"open flow":         "---\nid: a\nvalid_to: [2026-01-01,\n  2026-01-02]\n---\nb\n",
		"crlf":              "---\r\nid: a\r\n---\r\nb\r\n",
		"bom":               "\xef\xbb\xbf---\nid: a\n---\nb\n",
		"no header":         "just text\n",
		"unclosed":          "---\nid: a\nstatus: active\n",
		"anchor value":      "---\nid: a\nstatus: &s active\n---\nb\n",
		"open quote":        "---\nid: a\nstatus: \"active\n  more\"\n---\nb\n",
		"invalid yaml":      "---\nid: a\nfoo: [\n---\nb\n",
	}
	for name, in := range cases {
		if _, err := ApplyArchive([]byte(in), testArchive); !errors.Is(err, ErrEdit) {
			t.Errorf("%s: err %v", name, err)
		}
	}
	bad := []Archive{
		{SupersededBy: "../x", SupersededAt: "2026-11-24", ValidTo: "2026-11-24", Reason: ReasonSuperseded, RunID: testArchive.RunID},
		{SupersededBy: "a: b", SupersededAt: "2026-11-24", ValidTo: "2026-11-24", Reason: ReasonSuperseded, RunID: testArchive.RunID},
		{SupersededBy: "a", SupersededAt: "2026-13-40", ValidTo: "2026-11-24", Reason: ReasonSuperseded, RunID: testArchive.RunID},
		{SupersededBy: "a", SupersededAt: "2026-11-24", ValidTo: "2026-11-24", Reason: "the model said so", RunID: testArchive.RunID},
		{SupersededBy: "a", SupersededAt: "2026-11-24", ValidTo: "2026-11-24", Reason: ReasonDuplicate, RunID: "x"},
	}
	for i, a := range bad {
		if _, err := ApplyArchive([]byte("---\nid: a\n---\nb\n"), a); !errors.Is(err, ErrEdit) {
			t.Errorf("bad archive %d accepted", i)
		}
	}
}

func TestValidToUsesJudgeDateOnlyIfValidAndPast(t *testing.T) {
	for in, want := range map[any]string{"2026-11-01": "2026-11-01", "2027-01-01": "2026-11-24", "soon": "2026-11-24", 5: "2026-11-24", "2026-02-30": "2026-11-24"} {
		if got := validTo(Proposal{Evidence: map[string]any{"valid_to": in}}, "2026-11-24"); got != want {
			t.Errorf("%v: %s", in, got)
		}
	}
}

// FF-RC-02 property test: over 500 generated notes, an archive edit either
// refuses or leaves the body bytes and every other key unchanged.
func TestArchiveEditPropertyFFRC02(t *testing.T) {
	rng := rand.New(rand.NewSource(20261124))
	keys := []string{"type", "title", "tags", "relates_to", "workstream", "updated", "audience", "summary", "status", "superseded_by", "valid_to", "provenance", "pin"}
	vals := []string{"knowledge", "\"quoted: value\"", "[a, b]", "x", "2026-01-02", "[all]", "'single'", "active", "old-x", "{agent: grokbot:primary}", "false", "|\n  block\n  text", "\n  - one\n  - two", "plain # comment", ">\n  folded"}
	bodies := []string{"", "Body.\n", "---\nfake: header\n---\n", "line\r\nwith crlf\n", "status: archived\n", "\n\n  indented\n", "unicode ✓ ünïcode\n", "no newline at end"}
	applied, refused := 0, 0
	for i := 0; i < 500; i++ {
		var b strings.Builder
		b.WriteString("---\nid: n-" + fmt.Sprint(i) + "\n")
		used := map[string]bool{"id": true}
		for j := 0; j < rng.Intn(8); j++ {
			k := keys[rng.Intn(len(keys))]
			if used[k] && rng.Intn(4) != 0 {
				continue
			}
			used[k] = true
			v := vals[rng.Intn(len(vals))]
			if strings.HasPrefix(v, "\n") {
				b.WriteString(k + ":" + v + "\n")
			} else {
				b.WriteString(k + ": " + v + "\n")
			}
		}
		b.WriteString("---\n")
		body := bodies[rng.Intn(len(bodies))]
		raw := []byte(b.String() + body)
		out, err := ApplyArchive(raw, testArchive)
		if err != nil {
			if !errors.Is(err, ErrEdit) {
				t.Fatalf("note %d: unexpected error %v", i, err)
			}
			refused++
			continue
		}
		applied++
		if !bytes.HasSuffix(out, []byte("---\n"+body)) {
			t.Fatalf("note %d: body bytes changed\n%q\n%q", i, raw, out)
		}
		mb, err1 := headerMap(raw)
		ma, err2 := headerMap(out)
		if err1 != nil || err2 != nil {
			t.Fatalf("note %d: header %v %v", i, err1, err2)
		}
		for _, k := range ArchiveKeys {
			delete(mb, k)
			delete(ma, k)
		}
		if fmt.Sprint(mb) != fmt.Sprint(ma) {
			t.Fatalf("note %d: other keys changed\n%v\n%v", i, mb, ma)
		}
	}
	t.Logf("FF-RC-02: %d applied, %d refused", applied, refused)
	if applied < 150 || refused < 20 {
		t.Fatalf("generator too narrow: applied %d refused %d", applied, refused)
	}
}

// The line editor refuses case-variant keys itself (not only via the
// re-parse backstop).
func TestCaseVariantRefusedByEditor(t *testing.T) {
	_, err := ApplyArchive([]byte("---\nid: a\nStatus: active\n---\nb\n"), testArchive)
	if err == nil || !strings.Contains(err.Error(), "repeated or case variant") {
		t.Fatalf("err %v", err)
	}
}

// verifyEdit is the backstop after the line edit: a changed body, a changed
// other key, or a wrong archive value is refused.
func TestVerifyEditBackstop(t *testing.T) {
	before := []byte("---\nid: old-1\ntype: knowledge\nstatus: active\n---\nBody.\n")
	good, err := ApplyArchive(before, testArchive)
	if err != nil {
		t.Fatal(err)
	}
	if err := verifyEdit(before, good, testArchive); err != nil {
		t.Fatalf("good edit refused: %v", err)
	}
	for name, after := range map[string]string{
		"body changed":       strings.Replace(string(good), "Body.", "Body!", 1),
		"another key":        strings.Replace(string(good), "type: knowledge", "type: decision", 1),
		"archive value":      strings.Replace(string(good), "superseded_by: new-1", "superseded_by: other", 1),
		"archive key absent": strings.Replace(string(good), "archived_reason: superseded\n", "", 1),
		"key added":          strings.Replace(string(good), "type: knowledge\n", "type: knowledge\npin: false\n", 1),
	} {
		if err := verifyEdit(before, []byte(after), testArchive); !errors.Is(err, ErrEdit) {
			t.Errorf("%s: accepted", name)
		}
	}
}

// Multi-line, flow and anchored values for an archive key are refused by
// the editor itself (not only by the re-parse backstop).
func TestMultiLineRefusedByEditor(t *testing.T) {
	for _, in := range []string{
		"---\nid: a\nstatus: |\n  active\n---\nb\n",
		"---\nid: a\nsuperseded_by:\n  - x\n---\nb\n",
		"---\nid: a\nvalid_to: [2026-01-01,\n  2026-01-02]\n---\nb\n",
		"---\nid: a\nstatus: &s active\n---\nb\n",
		"---\nid: a\nstatus: \"active\n  more\"\n---\nb\n",
		"---\nid: a\nstatus: >\n  active\n---\nb\n",
	} {
		_, err := ApplyArchive([]byte(in), testArchive)
		if err == nil || !strings.Contains(err.Error(), "multi-line value") {
			t.Errorf("%q: %v", in, err)
		}
	}
}
