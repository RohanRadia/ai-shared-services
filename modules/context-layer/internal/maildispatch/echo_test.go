package maildispatch_test

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/maildispatch"
	"github.com/example-org/ai-context-layer/internal/mailfake"
	"github.com/example-org/ai-context-layer/internal/normalize"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// FF-DD-ML-2, -3, -5, -7 (v2 section 10.4): a sent message coming back through
// the Sent-folder ingest never makes a second document and always links to its
// outbox row. The puller here is the real imap.Source and ingest.Runner against
// the in-process fake IMAP server, on the writer and processor roles.

type echo struct {
	*env
	runner *ingest.Runner
	proc   *ingest.Processor
	puller func() error
}

func newEcho(t *testing.T) *echo {
	t.Helper()
	e := setup(t, nil)
	e.enable()
	w := testutil.OpenRole(t, "context_writer", 2)
	p := testutil.OpenRole(t, "context_processor", 2)
	src := e.imapSource()
	r := &ingest.Runner{Store: w}
	pr := &ingest.Processor{Store: p, Embedder: embed.Hash{}, Normalizers: map[string]ingest.Normalizer{"email": normalize.Email{}}}
	return &echo{env: e, runner: r, proc: pr, puller: func() error { return r.Run(ctx(), src) }}
}

func (e *echo) pull() {
	e.t.Helper()
	if err := e.puller(); err != nil {
		e.t.Fatalf("pull: %v", err)
	}
	for i := 0; i < 3; i++ {
		if _, err := e.proc.Once(ctx()); err != nil {
			e.t.Fatalf("process: %v", err)
		}
	}
}

type link struct {
	raw, doc, method string
	review           bool
}

func (e *echo) link(id string) link {
	e.t.Helper()
	var raw, doc, method *string
	if err := e.adm.Pool.QueryRow(ctx(), `SELECT raw_item_id::text, document_id::text, link_method FROM outbox.items WHERE id = $1::uuid`, id).Scan(&raw, &doc, &method); err != nil {
		e.t.Fatal(err)
	}
	l := link{}
	if raw != nil {
		l.raw = *raw
	}
	if doc != nil {
		l.doc = *doc
	}
	if method != nil {
		l.method = *method
	}
	l.review = e.count(`SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'linked' AND detail->>'review' = 'true'`, id) > 0
	return l
}

func (e *echo) docs() int { return e.count(`SELECT count(*) FROM documents WHERE source = 'email'`) }
func (e *echo) raws() int { return e.count(`SELECT count(*) FROM raw_items WHERE source = 'email'`) }
func (e *echo) linked(t *testing.T, id string) link {
	t.Helper()
	l := e.link(id)
	if l.raw == "" || l.doc == "" {
		t.Fatalf("not linked: %+v", l)
	}
	return l
}

// ML-3: the dispatcher marks sent, then the puller lands the Sent copy.
func TestEchoAfterMarkSentLinksAndMakesOneDocument(t *testing.T) {
	e := newEcho(t)
	d := e.approved()
	if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeSent {
		t.Fatal(r, err)
	}
	e.pull()
	l := e.linked(t, d.ID)
	if e.raws() != 1 || e.docs() != 1 || l.method != "sent_folder" {
		t.Fatalf("raws %d docs %d link %+v", e.raws(), e.docs(), l)
	}
	// The Sent copy is the sent message: same Message-ID as the outbox key.
	if n := e.count(`SELECT count(*) FROM raw_items r JOIN outbox.items i ON r.source_id = 'mid:' || trim(both '<>' from i.provider_id) WHERE i.id = $1::uuid`, d.ID); n != 1 {
		t.Fatal("the landed row is not keyed by the write-ahead Message-ID")
	}
	// ML-4 / dedup: pulling again lands nothing new and changes nothing.
	e.pull()
	if e.raws() != 1 || e.docs() != 1 {
		t.Fatalf("second pull: raws %d docs %d", e.raws(), e.docs())
	}
	// ML-5: a UIDVALIDITY reset on Sent renumbers the folder; still one document.
	e.imap.ResetMailbox(mailfake.Sent, 7)
	e.pull()
	if e.raws() != 1 || e.docs() != 1 {
		t.Fatalf("after UIDVALIDITY reset: raws %d docs %d", e.raws(), e.docs())
	}
	if e.link(d.ID).raw != l.raw {
		t.Fatal("the link moved")
	}
}

// ML-2: the puller lands the Sent copy before the dispatcher marks sent.
func TestEchoBeforeMarkSentLinksAndTheMarkIsIdempotent(t *testing.T) {
	e := newEcho(t)
	d := e.approved()
	var stateAtPull string
	e.d.Fault = func(p string) {
		if p == maildispatch.PointAfterSMTP {
			e.imap.Deliver(mailfake.Sent, e.smtp.Messages()[0], time.Now()) // the server filed it
			e.pull()
			stateAtPull = e.row(d.ID).state
		}
	}
	if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeSent {
		t.Fatal(r, err)
	}
	if stateAtPull != "sending" {
		t.Fatalf("the pull should have won the race, state %s", stateAtPull)
	}
	e.pull()
	e.linked(t, d.ID)
	if e.raws() != 1 || e.docs() != 1 || e.row(d.ID).state != "sent" || e.imap.Appends() != 0 {
		t.Fatalf("raws %d docs %d state %s appends %d", e.raws(), e.docs(), e.row(d.ID).state, e.imap.Appends())
	}
	if n := e.count(`SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'provider_ack'`, d.ID); n != 1 {
		t.Fatalf("provider_ack rows %d", n)
	}
}

var (
	midHeader = regexp.MustCompile(`(?im)^Message-Id:.*\r?\n`)
	refHeader = regexp.MustCompile(`(?im)^X-Context-Outbox:.*\r?\n`)
	dateHdr   = regexp.MustCompile(`(?im)^Date:.*\r?\n`)
)

// rewritten is the sent message as a server that changed the Message-ID would
// file it; keepRef keeps the private header; the Date is made current so the
// heuristic window applies.
func rewritten(raw []byte, newID string, keepRef bool) []byte {
	s := midHeader.ReplaceAllString(string(raw), "Message-Id: "+newID+"\r\n")
	if !keepRef {
		s = refHeader.ReplaceAllString(s, "")
	}
	s = dateHdr.ReplaceAllString(s, "Date: "+time.Now().UTC().Format(time.RFC1123Z)+"\r\n")
	return []byte(s)
}

// ML-7: the server rewrote the Message-ID. The private header joins; with that
// stripped too, a unique heuristic match joins and is flagged for review.
func TestRewrittenMessageIDJoinsByPrivateHeaderThenHeuristic(t *testing.T) {
	for _, tc := range []struct {
		name     string
		keepRef  bool
		method   string
		wantFlag bool
	}{{"private header", true, "sent_folder", false}, {"heuristic", false, "heuristic", true}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEcho(t)
			e.d.AppendSent = false
			d := e.approved()
			if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeSent {
				t.Fatal(r, err)
			}
			e.imap.Deliver(mailfake.Sent, rewritten(e.smtp.Messages()[0], "<rewritten-by-server-0001@example.invalid>", tc.keepRef), time.Now())
			e.pull()
			l := e.linked(t, d.ID)
			if l.method != tc.method || l.review != tc.wantFlag || e.docs() != 1 {
				t.Fatalf("link %+v docs %d", l, e.docs())
			}
		})
	}
}

// Two unlinked rows that both fit: the heuristic links neither.
func TestHeuristicRefusesAnAmbiguousMatch(t *testing.T) {
	e := newEcho(t)
	e.d.AppendSent = false
	var ids []string
	for i := 0; i < 2; i++ {
		d := e.approved()
		ids = append(ids, d.ID)
		if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeSent {
			t.Fatal(r, err)
		}
	}
	e.imap.Deliver(mailfake.Sent, rewritten(e.smtp.Messages()[0], "<rewritten-by-server-0002@example.invalid>", false), time.Now())
	e.pull()
	for _, id := range ids {
		if l := e.link(id); l.raw != "" {
			t.Fatalf("an ambiguous copy was linked: %+v", l)
		}
	}
	if e.docs() != 1 {
		t.Fatalf("docs %d", e.docs())
	}
}

// Logs of the join path carry no identifier.
func TestJoinLogsCarryNoIdentifier(t *testing.T) {
	cap := testutil.CaptureLogs(t)
	e := newEcho(t)
	d := e.approved()
	if _, err := e.d.RunOnce(ctx()); err != nil {
		t.Fatal(err)
	}
	e.pull()
	row := e.row(d.ID)
	testutil.AssertNoIdentifiers(t, "join logs", cap.String(), rcpt, sender, bodyText, subjectTx, strings.Trim(row.provider, "<>"), d.ID)
}
