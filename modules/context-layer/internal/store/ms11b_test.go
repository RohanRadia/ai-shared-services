package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-11b AC a: a second message under an existing Message-ID never overwrites
// the first. The store refuses it; the original row, its hash, its state and
// its document stay, and the colliding UID gets no location.
func TestMS11bCollidingMessageIDKeepsTheOriginal(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 2)
	ctx := context.Background()
	doc := landMail(t, writer, admin, "dup@example.invalid", nil, "")
	if err := writer.RecordEmailLocation(ctx, "mid:dup@example.invalid", "INBOX", "inbox", 1, 1); err != nil {
		t.Fatal(err)
	}
	var hashBefore, statusBefore, bodyBefore string
	q := `SELECT content_hash, process_status, payload->>'body' FROM raw_items WHERE source_id = 'mid:dup@example.invalid'`
	if err := admin.Pool.QueryRow(ctx, q).Scan(&hashBefore, &statusBefore, &bodyBefore); err != nil {
		t.Fatal(err)
	}
	forged, _ := json.Marshal(map[string]any{"message_id": "dup@example.invalid", "subject": "x", "body": "FORGED"})
	_, err := writer.Land(ctx, "email", "mid:dup@example.invalid", forged, "forged-hash", time.Now())
	if !errors.Is(err, store.ErrMessageIDCollision) {
		t.Fatalf("err = %v, want ErrMessageIDCollision", err)
	}
	var hash, status, body string
	if err := admin.Pool.QueryRow(ctx, q).Scan(&hash, &status, &body); err != nil {
		t.Fatal(err)
	}
	if hash != hashBefore || status != statusBefore || body != bodyBefore || status != "done" {
		t.Fatalf("row changed: %s/%s/%s -> %s/%s/%s", hashBefore, statusBefore, bodyBefore, hash, status, body)
	}
	var docBody string
	if err := admin.Pool.QueryRow(ctx, `SELECT body FROM documents WHERE id = $1`, doc).Scan(&docBody); err != nil || docBody != "body dup@example.invalid" {
		t.Fatalf("document body = %q %v", docBody, err)
	}
	if got := err.Error(); containsAny(got, "dup@example.invalid", "FORGED") {
		t.Fatalf("collision error carries identifiers: %s", got)
	}
}

func containsAny(s string, subs ...string) bool {
	for _, x := range subs {
		for i := 0; i+len(x) <= len(s); i++ {
			if s[i:i+len(x)] == x {
				return true
			}
		}
	}
	return false
}

// MS-11b AC a (locations): an existing (folder, uidvalidity, uid) is never
// re-pointed to another message, never gets a new role, and a superseded row is
// never revived.
func TestMS11bLocationConflictKeepsTheOriginalRow(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 2)
	ctx := context.Background()
	landMail(t, writer, admin, "a@example.invalid", nil, "")
	landMail(t, writer, admin, "b@example.invalid", nil, "")
	if err := writer.RecordEmailLocation(ctx, "mid:a@example.invalid", "INBOX", "inbox", 5, 9); err != nil {
		t.Fatal(err)
	}
	// Same key, other message and another role: refused, original kept.
	err := writer.RecordEmailLocation(ctx, "mid:b@example.invalid", "INBOX", "sent", 5, 9)
	if !errors.Is(err, store.ErrLocationConflict) {
		t.Fatalf("err = %v, want ErrLocationConflict", err)
	}
	var who, role string
	if err := admin.Pool.QueryRow(ctx, `SELECT d.source_id, l.role FROM email_locations l JOIN documents d USING (raw_item_id) WHERE l.folder='INBOX' AND l.uidvalidity=5 AND l.uid=9`).Scan(&who, &role); err != nil {
		t.Fatal(err)
	}
	if who != "mid:a@example.invalid" || role != "inbox" {
		t.Fatalf("location now %s/%s", who, role)
	}
	// A newer UIDVALIDITY supersedes (5,9); seeing (5,9) again must not revive it.
	if err := writer.RecordEmailLocation(ctx, "mid:b@example.invalid", "INBOX", "inbox", 6, 1); err != nil {
		t.Fatal(err)
	}
	err = writer.RecordEmailLocation(ctx, "mid:a@example.invalid", "INBOX", "inbox", 5, 9)
	if !errors.Is(err, store.ErrLocationConflict) {
		t.Fatalf("revive: err = %v, want ErrLocationConflict", err)
	}
	var superseded bool
	_ = admin.Pool.QueryRow(ctx, `SELECT superseded_at IS NOT NULL FROM email_locations WHERE uidvalidity=5 AND uid=9`).Scan(&superseded)
	if !superseded {
		t.Fatal("superseded row was revived")
	}
	if err := writer.RecordEmailLocation(ctx, "mid:a@example.invalid", "INBOX", "bogus", 7, 1); err == nil {
		t.Fatal("unknown role must be refused")
	}
}

// MS-11b AC b (grants): the writer inserts locations (with a role) and may
// update only the three columns it already could; role, folder and uid cannot be
// rewritten. context_mcp and context_processor read and write nothing.
func TestMS11bEmailLocationGrants(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 2)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	proc := testutil.OpenRole(t, "context_processor", 2)
	ctx := context.Background()
	landMail(t, writer, admin, "g@example.invalid", nil, "")
	if err := writer.RecordEmailLocation(ctx, "mid:g@example.invalid", "Sent Messages", "sent", 1, 1); err != nil {
		t.Fatalf("writer insert with role: %v", err)
	}
	if _, err := writer.Pool.Exec(ctx, `UPDATE email_locations SET last_seen_at = now(), superseded_at = now()`); err != nil {
		t.Fatalf("writer update allowed columns: %v", err)
	}
	for _, col := range []string{"role = 'inbox'", "folder = 'x'", "uid = 2", "uidvalidity = 2"} {
		if _, err := writer.Pool.Exec(ctx, `UPDATE email_locations SET `+col); !isDenied(err) {
			t.Fatalf("writer UPDATE %s: %v, want permission denied", col, err)
		}
	}
	if _, err := writer.Pool.Exec(ctx, `DELETE FROM email_locations`); !isDenied(err) {
		t.Fatalf("writer delete: %v", err)
	}
	for name, st := range map[string]*store.Store{"mcp": mcp, "processor": proc} {
		var n int
		if err := st.Pool.QueryRow(ctx, `SELECT count(*) FROM email_locations`).Scan(&n); err != nil || n != 1 {
			t.Fatalf("%s read: %d %v", name, n, err)
		}
		for _, q := range []string{
			`INSERT INTO email_locations (raw_item_id, folder, uidvalidity, uid) SELECT id, 'z', 1, 1 FROM raw_items LIMIT 1`,
			`UPDATE email_locations SET last_seen_at = now()`,
			`UPDATE email_locations SET role = 'sent'`,
			`DELETE FROM email_locations`,
		} {
			if _, err := st.Pool.Exec(ctx, q); !isDenied(err) {
				t.Fatalf("%s write %q: %v, want permission denied", name, q, err)
			}
		}
	}
}

// insertMail puts a processed email document straight into the corpus with the
// first-read mailbox in its metadata (what a pre-035 row carries).
func insertMail(t *testing.T, st *store.Store, id, firstMailbox string, age time.Duration) uuid.UUID {
	t.Helper()
	ctx := context.Background()
	var raw uuid.UUID
	if err := st.Pool.QueryRow(ctx, `
		INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
		VALUES ('email', $1, '{}', $1, now(), 'done') RETURNING id`, "mid:"+id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	meta, _ := json.Marshal(map[string]any{"mailbox": firstMailbox, "to": []map[string]string{{"email": "bob@example.invalid"}}})
	if _, err := st.Pool.Exec(ctx, `
		INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, metadata)
		VALUES ($1, 'email', $2, 'email', 't', 'b', $3, $4)`, raw, "mid:"+id, time.Now().Add(-age), meta); err != nil {
		t.Fatal(err)
	}
	return raw
}

func addLoc(t *testing.T, st *store.Store, raw uuid.UUID, folder string, role *string, uv, uid int, superseded bool) {
	t.Helper()
	var sup any
	if superseded {
		sup = time.Now()
	}
	if _, err := st.Pool.Exec(context.Background(), `
		INSERT INTO email_locations (raw_item_id, folder, role, uidvalidity, uid, superseded_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, raw, folder, role, uv, uid, sup); err != nil {
		t.Fatal(err)
	}
}

func sp(s string) *string { return &s }

// MS-11b AC b: the 90-day outbound rule reads email_locations roles.
func TestMS11bClassAOutboundUsesLocationRoles(t *testing.T) {
	admin := testutil.Store(t)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	proc := testutil.OpenRole(t, "context_processor", 2)
	ctx := context.Background()
	const bob = "bob@example.invalid"
	outbound := func(why string, want bool) {
		t.Helper()
		for name, st := range map[string]*store.Store{"mcp": mcp, "processor": proc} {
			ok, reason := st.ClassAEligibleIdentity(ctx, "email", bob)
			if ok != want || (want && reason != store.ClassAOutboundHistory) {
				t.Fatalf("%s as %s: eligible=%v (%s), want %v", why, name, ok, reason, want)
			}
		}
	}
	clear := func() {
		_, _ = admin.Pool.Exec(ctx, `DELETE FROM raw_items`)
	}

	// Archive only: not outbound.
	a := insertMail(t, admin, "arch", "Archive", 24*time.Hour)
	addLoc(t, admin, a, "Archive", sp("archive"), 1, 1, false)
	outbound("archive only", false)

	// The same message first landed from Archive, now also seen in Sent.
	addLoc(t, admin, a, "Sent Messages", sp("sent"), 1, 2, false)
	outbound("archive then sent", true)
	clear()

	// A Sent location from an older UIDVALIDITY (superseded) does not count,
	// even though the payload's first mailbox name looked like Sent.
	s := insertMail(t, admin, "sup", "Sent Messages", 24*time.Hour)
	addLoc(t, admin, s, "Sent Messages", sp("sent"), 1, 1, true)
	addLoc(t, admin, s, "INBOX", sp("inbox"), 1, 5, false)
	outbound("superseded sent", false)
	clear()

	// Older than 90 days does not count.
	o := insertMail(t, admin, "old", "Sent Messages", 100*24*time.Hour)
	addLoc(t, admin, o, "Sent Messages", sp("sent"), 1, 1, false)
	outbound("older than 90 days", false)
	clear()

	// Pre-035: no role recorded. The first-read mailbox name still works,
	// with no location rows at all (landed before 034) ...
	insertMail(t, admin, "pre034", "Sent Messages", 24*time.Hour)
	outbound("pre-034 metadata path", true)
	clear()
	// ... and with a location row whose role is NULL (landed under 034).
	p := insertMail(t, admin, "pre035", "Sent Messages", 24*time.Hour)
	addLoc(t, admin, p, "Sent Messages", nil, 1, 1, false)
	outbound("pre-035 null-role path", true)
	clear()
	// A pre-035 Archive document stays not outbound.
	q := insertMail(t, admin, "pre035a", "Archive", 24*time.Hour)
	addLoc(t, admin, q, "Archive", nil, 1, 1, false)
	outbound("pre-035 archive", false)
}
