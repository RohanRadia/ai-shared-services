package imap

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/mailfake"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-11b fixtures: the real puller, runner and processor against the fake IMAP
// server and Postgres. Fake data only.

func mailRawBody(id, body string) []byte {
	return []byte("Message-ID: <" + id + "@mail.example.invalid>\r\nFrom: Alice <alice@example.invalid>\r\nTo: owner@example.invalid\r\n" +
		"Subject: s\r\nDate: Sat, 28 Nov 2026 10:00:00 +0000\r\n\r\n" + body + "\r\n")
}

func mailRawNoID(body string) []byte {
	return []byte("From: Alice <alice@example.invalid>\r\nTo: owner@example.invalid\r\n" +
		"Subject: s\r\nDate: Sat, 28 Nov 2026 10:00:00 +0000\r\n\r\n" + body + "\r\n")
}

// AC a: a different message under an existing Message-ID, in a second folder,
// is quarantined. The original raw row, its hash, state and document stay, and
// the colliding UID gets no location. The same message in two folders stays one
// document with two locations. Roles are recorded.
func TestMS11bMessageIDCollisionIsQuarantinedAndSameHashKeepsOneDocument(t *testing.T) {
	st := testutil.Store(t)
	logs := testutil.CaptureLogs(t)
	srv, err := mailfake.StartIMAP()
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	srv.AddMailbox("Archive", `\Archive`)
	srv.Deliver("INBOX", mailRawBody("orig", "the original body"), time.Now())
	srv.Deliver("INBOX", mailRawBody("same", "shared body"), time.Now())
	collideUID := srv.Deliver("Archive", mailRawBody("orig", "A FORGED BODY"), time.Now())
	srv.Deliver("Archive", mailRawBody("same", "shared body"), time.Now())
	ctx := context.Background()
	r := &ingest.Runner{Store: st}
	if err := r.Run(ctx, ms11Source(t, srv, "discover")); err != nil {
		t.Fatal(err)
	}
	processAll(t, st)

	var hash, status, body string
	if err := st.Pool.QueryRow(ctx, `SELECT content_hash, process_status, payload->>'body' FROM raw_items WHERE source_id = 'mid:orig@mail.example.invalid'`).Scan(&hash, &status, &body); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(body, "the original body") || strings.Contains(body, "FORGED") || status != "done" {
		t.Fatalf("original row: status %s body %q", status, body)
	}
	var docBody string
	if err := st.Pool.QueryRow(ctx, `SELECT body FROM documents WHERE source_id = 'mid:orig@mail.example.invalid'`).Scan(&docBody); err != nil || strings.Contains(docBody, "FORGED") {
		t.Fatalf("document body %q %v", docBody, err)
	}
	q, err := st.ListQuarantine(ctx, "email")
	if err != nil || len(q) != 1 || q[0].SQLState != ingest.MessageIDCollisionSQLState || q[0].UID != collideUID {
		t.Fatalf("quarantine = %+v %v", q, err)
	}
	var pointing int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM email_locations l JOIN raw_items r ON r.id = l.raw_item_id
		WHERE r.source_id = 'mid:orig@mail.example.invalid' AND l.folder = 'Archive'`).Scan(&pointing)
	if pointing != 0 {
		t.Fatalf("%d location(s) point the colliding UID at the original", pointing)
	}
	var docs, locs int
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM documents WHERE source_id = 'mid:same@mail.example.invalid'`).Scan(&docs)
	_ = st.Pool.QueryRow(ctx, `SELECT count(*) FROM email_locations l JOIN raw_items r ON r.id = l.raw_item_id WHERE r.source_id = 'mid:same@mail.example.invalid'`).Scan(&locs)
	if docs != 1 || locs != 2 {
		t.Fatalf("same-hash duplicate: %d documents, %d locations, want 1 and 2", docs, locs)
	}
	roles := map[string]string{}
	rows, _ := st.Pool.Query(ctx, `SELECT DISTINCT folder, role FROM email_locations`)
	for rows.Next() {
		var f, ro string
		_ = rows.Scan(&f, &ro)
		roles[f] = ro
	}
	rows.Close()
	if roles["INBOX"] != "inbox" || roles["Archive"] != "archive" {
		t.Fatalf("roles = %v", roles)
	}
	// A second pull changes nothing and quarantines nothing more.
	if err := r.Run(ctx, ms11Source(t, srv, "discover")); err != nil {
		t.Fatal(err)
	}
	if q2, _ := st.ListQuarantine(ctx, "email"); len(q2) != 1 {
		t.Fatalf("quarantine rows after a second pull = %d", len(q2))
	}
	out := logs.String()
	for _, bad := range []string{"orig@", "FORGED", "Archive"} {
		if strings.Contains(out, bad) {
			t.Errorf("log carries %q:\n%s", bad, out)
		}
	}
}

// AC a (residual, documented in PRIVACY and RUNBOOK): a message with no
// Message-ID is keyed by mailbox:uidvalidity:uid, so the same message in two
// folders becomes two documents. This pins that behaviour.
func TestMS11bMissingMessageIDResidualTwoFoldersTwoDocuments(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	srv.AddMailbox("Archive", `\Archive`)
	srv.Deliver("INBOX", mailRawNoID("no id here"), time.Now())
	srv.Deliver("Archive", mailRawNoID("no id here"), time.Now())
	r := &ingest.Runner{Store: st}
	if err := r.Run(context.Background(), ms11Source(t, srv, "discover")); err != nil {
		t.Fatal(err)
	}
	processAll(t, st)
	var docs int
	_ = st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM documents WHERE source = 'email'`).Scan(&docs)
	if docs != 2 {
		t.Fatalf("documents = %d, want 2 (the documented no-Message-ID residual)", docs)
	}
	ids := rawSourceIDs(t, st)
	for _, id := range ids {
		if strings.HasPrefix(id, "mid:") {
			t.Fatalf("source id %q should be the mailbox:uidvalidity:uid fallback", id)
		}
	}
}

// AC c: no folder name in any log record, error or source_health text, on the
// backfill, UIDVALIDITY change, poison skip, parse failure, collision, and
// missing-folder paths.
func TestMS11bFolderNamesNeverReachLogsOrHealth(t *testing.T) {
	const private = "Zq-Private-Folder-7781"
	const missing = "Zq-Missing-Folder-7781"
	st := testutil.Store(t)
	logs := testutil.CaptureLogs(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	srv.AddMailbox(private)
	srv.Deliver("INBOX", mailRawBody("dup", "inbox copy"), time.Now())
	srv.Deliver(private, mailRawBody("fine", "fine"), time.Now())
	srv.Deliver(private, mailRawBody("dup", "different copy"), time.Now()) // collision
	srv.Deliver(private, []byte("Message-ID: <wide@mail.example.invalid>\r\nSubject: w\r\nDate: Sat, 28 Nov 2026 10:00:00 +0000\r\n"+
		"Content-Type: text/plain; charset=\"utf-32\"\r\n\r\nbody\r\n"), time.Now()) // parse failure
	hidden := srv.Deliver(private, mailRawBody("hidden", "never fetched"), time.Now())
	srv.HideFromFetch(private, hidden)
	srv.Deliver(private, mailRawBody("after", "after"), time.Now())

	ctx := context.Background()
	clk := &fakeClock{t: time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)}
	src := ms11Source(t, srv, "discover")
	src.Now = clk.Now
	r := &ingest.Runner{Store: st}
	var errs []string
	run := func(s *Source) {
		if err := r.Run(ctx, s); err != nil {
			errs = append(errs, err.Error())
		}
	}
	for i := 0; i < 8; i++ { // past the 60 minute poison confirmation
		run(src)
		clk.Advance(10 * time.Minute)
	}
	srv.ResetMailbox(private, 99) // UIDVALIDITY change
	run(src)
	listSrc := ms11Source(t, srv, "list", "INBOX", missing)
	run(listSrc)
	if q, _ := st.ListQuarantine(ctx, "email"); len(q) == 0 {
		t.Fatal("fixture quarantined nothing: the poison/parse/collision paths did not run")
	}
	all := logs.String() + "\n" + testutil.HealthText(t, st) + "\n" + strings.Join(errs, "\n")
	for _, h := range mustHealth(t, st) {
		all += "\n" + h.DegradedDetail
	}
	if name := leakedFolderName(all, private, missing); name != "" {
		t.Errorf("%q reached logs, errors or source_health:\n%s", name, all)
	}
	if !strings.Contains(logs.String(), "user#") {
		t.Errorf("expected role labels in the log, got:\n%s", logs.String())
	}
}

// The label helper removes the name from server text that echoes it, and the
// original error is still reachable.
func TestMS11bScrubRemovesTheName(t *testing.T) {
	lb := newLabeler([]string{"INBOX", "Zq-Private-Folder-7781"}, nil)
	base := errors.New(`NO [NONEXISTENT] Mailbox "Zq-Private-Folder-7781" does not exist`)
	err := lb.scrub("select", "Zq-Private-Folder-7781", base)
	if strings.Contains(err.Error(), "Zq-Private-Folder-7781") || !strings.Contains(err.Error(), "user#1") {
		t.Fatalf("scrubbed error = %q", err)
	}
	if !errors.Is(err, base) {
		t.Fatal("scrub lost the wrapped error")
	}
	// RoleFor: flags first, then the Sent names, never a private name.
	for _, c := range []struct {
		name  string
		attrs []string
		want  string
	}{{"INBOX", nil, "inbox"}, {"x", []string{`\Sent`}, "sent"}, {"Sent Messages", nil, "sent"}, {"Sent Items", nil, "sent"},
		{"x", []string{`\Archive`}, "archive"}, {"Projects", nil, "user"}} {
		if got := RoleFor(c.name, c.attrs); got != c.want {
			t.Errorf("RoleFor(%q,%v) = %q, want %q", c.name, c.attrs, got, c.want)
		}
	}
}
