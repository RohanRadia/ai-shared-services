package outboxfit

import (
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// v2 section 10.1: the provider id is written ahead, in the same transaction as
// state = sending, and either side (ack or echo) joins by that key.
func TestWriteAheadProviderIDAndKeyedJoin(t *testing.T) {
	e := setup(t)
	e.enable(t, "whatsapp")
	d := e.draft(t, "grokbot-drafter", "whatsapp", "message", "A")
	e.approve(t, d)
	c, err := e.dispatcher.OutboxClaim(ctx(t), "whatsapp", "3EB0WRITEAHEAD01", time.Minute)
	if err != nil || c.Code != "ok" || c.ProviderID != "3EB0WRITEAHEAD01" {
		t.Fatalf("claim: %+v %v", c, err)
	}
	var state, pid string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT state, provider_id FROM outbox.items WHERE id = $1::uuid`, c.ID).Scan(&state, &pid); err != nil || state != "sending" || pid != "3EB0WRITEAHEAD01" {
		t.Fatalf("after claim: %s %s %v", state, pid, err)
	}
	// The provider id is write-once and unique across rows.
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.items SET provider_id = 'other' WHERE id = $1::uuid`, c.ID); err == nil || !strings.Contains(err.Error(), "immutable_column") {
		t.Fatalf("provider_id rewritten: %v", err)
	}
	var idx string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT indexdef FROM pg_indexes WHERE schemaname = 'outbox' AND indexname = 'items_provider_id_key'`).Scan(&idx); err != nil ||
		!strings.Contains(idx, "UNIQUE") || !strings.Contains(idx, "WHERE (provider_id IS NOT NULL)") {
		t.Fatalf("provider id index: %q %v", idx, err)
	}
	if n := e.count(t, `SELECT count(*) FROM pg_constraint WHERE conrelid = 'outbox.items'::regclass AND contype = 'u' AND pg_get_constraintdef(oid) LIKE 'UNIQUE (created_by, idempotency_key)'`); n != 1 {
		t.Fatal("UNIQUE (created_by, idempotency_key) missing")
	}
	d2 := e.draft(t, "grokbot-drafter", "whatsapp", "message", "A")
	e.approve(t, d2)
	e.exec(t, `UPDATE outbox.items SET claimed_at = now() - interval '2 hours' WHERE id = $1::uuid`, c.ID) // keep the burst cap out of the way
	if _, err := e.dispatcher.OutboxClaim(ctx(t), "whatsapp", "3EB0WRITEAHEAD01", time.Minute); err == nil {
		t.Fatal("a second row claimed the same provider id")
	}

	// The echo overtakes the ack: ingest (writer role) finds the row by key and links.
	id, st, _, found, err := e.writer.OutboxLookup(ctx(t), "3EB0WRITEAHEAD01")
	if err != nil || !found || id != c.ID || st != "sending" {
		t.Fatalf("lookup: %s %s %v %v", id, st, found, err)
	}
	if _, _, _, found, _ := e.writer.OutboxLookup(ctx(t), "no-such-id"); found {
		t.Fatal("lookup found a missing id")
	}
	raw := uuid.NewString()
	for i := 0; i < 2; i++ { // idempotent
		if ok, err := e.writer.OutboxLinkRaw(ctx(t), "3EB0WRITEAHEAD01", raw, "chat-jid-form-a", "echo"); err != nil || !ok {
			t.Fatalf("link raw: %v %v", ok, err)
		}
	}
	if ok, _ := e.writer.OutboxLinkRaw(ctx(t), "no-such-id", raw, "", "echo"); ok {
		t.Fatal("linked a missing id")
	}
	// The dispatcher ack arrives later with the canonical chat form.
	if err := e.dispatcher.MarkSent(ctx(t), c.ID, "chat-jid-form-b"); err != nil {
		t.Fatal(err)
	}
	if err := e.dispatcher.MarkSent(ctx(t), c.ID, "chat-jid-form-b"); err != nil { // idempotent
		t.Fatal(err)
	}
	// The processor links the finished document.
	doc := uuid.NewString()
	for i := 0; i < 2; i++ {
		if ok, err := e.processor.OutboxLinkDocument(ctx(t), "3EB0WRITEAHEAD01", doc); err != nil || !ok {
			t.Fatalf("link document: %v %v", ok, err)
		}
	}
	var rawID, docID, method, chat string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT raw_item_id::text, document_id::text, link_method, provider_chat_jid FROM outbox.items WHERE id = $1::uuid`, c.ID).Scan(&rawID, &docID, &method, &chat); err != nil {
		t.Fatal(err)
	}
	if rawID != raw || docID != doc || method != "echo" || chat != "chat-jid-form-a" {
		t.Fatalf("link state: %s %s %s %s", rawID, docID, method, chat)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'linked' AND draft_id = $1::uuid`, c.ID); n != 2 {
		t.Fatalf("linked audit rows = %d, want exactly 2 (raw, document)", n)
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'provider_ack' AND draft_id = $1::uuid`, c.ID); n != 1 {
		t.Fatalf("provider_ack rows = %d (MarkSent twice must audit once)", n)
	}
}

// Never auto-resend: a crashed send becomes unknown, resolves to sent on
// evidence, and only the owner role may mark it not sent.
func TestUnknownIsNeverRetriedAndResolvesOnEvidence(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	d := e.draft(t, "grokbot-drafter", "email", "email_reply", "A")
	e.approve(t, d)
	c, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<crash-0001@example.invalid>", time.Minute)
	if err != nil || c.Code != "ok" {
		t.Fatal(c.Code, err)
	}
	if ok, err := e.dispatcher.Pool.Exec(ctx(t), `SELECT outbox.outbox_store_raw_mime($1::uuid, $2)`, c.ID, []byte("Message-ID: <crash-0001@example.invalid>\r\n\r\nbody")); err != nil || ok.RowsAffected() != 1 {
		t.Fatalf("store raw mime: %v", err)
	}
	var stored bool
	if err := e.dispatcher.Pool.QueryRow(ctx(t), `SELECT outbox.outbox_store_raw_mime($1::uuid, $2)`, c.ID, []byte("again")).Scan(&stored); err != nil || stored {
		t.Fatalf("raw_mime is write-once: %v %v", stored, err)
	}
	e.exec(t, `UPDATE outbox.items SET lease_until = now() - interval '1 minute' WHERE id = $1::uuid`, c.ID)
	if n, err := e.dispatcher.ReapStale(ctx(t)); err != nil || n != 1 {
		t.Fatalf("reap: %d %v", n, err)
	}
	// A second claim never picks an unknown row.
	if got, _ := e.dispatcher.OutboxClaim(ctx(t), "email", "<crash-0002@example.invalid>", time.Minute); got.Code != "none" {
		t.Fatalf("unknown row was claimed again: %+v", got)
	}
	// The dispatcher cannot mark it not sent; the owner can.
	if _, err := e.dispatcher.Pool.Exec(ctx(t), `SELECT outbox.outbox_resolve_unknown($1::uuid, 'failed', 'owner', 'dispatcher')`, c.ID); err == nil || !strings.Contains(err.Error(), "not_permitted") {
		t.Fatalf("dispatcher marked not sent: %v", err)
	}
	if _, err := e.dispatcher.Pool.Exec(ctx(t), `SELECT outbox.outbox_resolve_unknown($1::uuid, 'sent', 'echo', 'dispatcher')`, c.ID); err != nil {
		t.Fatalf("sent on echo evidence: %v", err)
	}
	if e.state(t, c.ID) != "sent" {
		t.Fatal("not sent")
	}
	// A second unknown, resolved by the owner as not sent.
	d2 := e.draft(t, "grokbot-drafter", "email", "email_reply", "A")
	e.approve(t, d2)
	c2, _ := e.dispatcher.OutboxClaim(ctx(t), "email", "<crash-0003@example.invalid>", time.Minute)
	if err := e.dispatcher.MarkUnknown(ctx(t), c2.ID, "timeout"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.owner.Pool.Exec(ctx(t), `SELECT outbox.outbox_resolve_unknown($1::uuid, 'failed', 'owner', 'owner_cli')`, c2.ID); err != nil {
		t.Fatal(err)
	}
	if e.state(t, c2.ID) != "failed" {
		t.Fatal("not failed")
	}
}

// Draft and approved TTLs: 24 h and 1 h, swept by expire_due, and an expired
// approval is never claimed.
func TestTTLExpiryAndSweep(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	old := e.draft(t, "grokbot-drafter", "email", "email_reply", "A")
	appr := e.draft(t, "grokbot-drafter", "email", "email_reply", "A")
	e.approve(t, appr)
	// Past the draft TTL: approve is refused.
	e.exec(t, `UPDATE outbox.items SET approved_expires_at = now() - interval '1 second' WHERE id = $1::uuid`, appr.ID)
	e.replica(t, `UPDATE outbox.items SET expires_at = now() - interval '1 second' WHERE id = '`+old.ID+`'`)
	if r, _ := testutil.ApproveTokenForTest(t, e.mcp, old.ID, old.ContentSHA256, "owner-approver"); r.OK || r.Code != "draft_expired" {
		t.Fatalf("approve after TTL: %+v", r)
	}
	if got, _ := e.dispatcher.OutboxClaim(ctx(t), "email", "<ttl-0001@example.invalid>", time.Minute); got.Code != "none" {
		t.Fatalf("claimed an expired approval: %+v", got)
	}
	if n, err := e.dispatcher.ExpireDue(ctx(t)); err != nil || n != 2 {
		t.Fatalf("expire due: %d %v", n, err)
	}
	if e.state(t, old.ID) != "expired" || e.state(t, appr.ID) != "expired" {
		t.Fatal("not expired")
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'expired'`); n != 2 {
		t.Fatalf("expired audit rows = %d", n)
	}
	if n, _ := e.dispatcher.ExpireDue(ctx(t)); n != 0 {
		t.Fatalf("second sweep expired %d", n)
	}
}

// Retention hook: 30 days after terminal, payload, target and raw_mime are gone;
// the row, its hash and its audit trail stay. Younger rows are untouched.
func TestRetentionScrubsBodiesThirtyDaysAfterTerminal(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	c := e.sendOne(t, "email", "email_reply")
	young := e.sendOne(t, "email", "email_reply")
	live := e.draft(t, "grokbot-drafter", "email", "email_new", "A")
	e.replica(t, `UPDATE outbox.items SET raw_mime = '\x78', terminal_at = now() - interval '31 days' WHERE id = '`+c.ID+`'`,
		`UPDATE outbox.items SET terminal_at = now() - interval '29 days' WHERE id = '`+young.ID+`'`)
	if _, err := e.retention.OutboxPurgeBodies(ctx(t), 29); err == nil || !strings.Contains(err.Error(), "retention_floor") {
		t.Fatalf("below the 30-day floor: %v", err)
	}
	n, err := e.retention.OutboxPurgeBodies(ctx(t), 30)
	if err != nil || n != 1 {
		t.Fatalf("scrubbed %d, %v", n, err)
	}
	var payload, target string
	var raw []byte
	var purged *time.Time
	var sha string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT payload::text, target::text, raw_mime, bodies_purged_at, content_sha256 FROM outbox.items WHERE id = $1::uuid`, c.ID).Scan(&payload, &target, &raw, &purged, &sha); err != nil {
		t.Fatal(err)
	}
	if payload != "{}" || target != "{}" || raw != nil || purged == nil || sha != c.ContentSHA256 {
		t.Fatalf("scrub: %s %s %v %v %s", payload, target, raw, purged, sha)
	}
	var live1 string
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT payload::text FROM outbox.items WHERE id = $1::uuid`, young.ID).Scan(&live1)
	if !strings.Contains(live1, "MARKER") {
		t.Fatal("a row under 30 days was scrubbed")
	}
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT payload::text FROM outbox.items WHERE id = $1::uuid`, live.ID).Scan(&live1)
	if !strings.Contains(live1, "MARKER") {
		t.Fatal("a non-terminal row was scrubbed")
	}
	if n, _ := e.retention.OutboxPurgeBodies(ctx(t), 30); n != 0 {
		t.Fatalf("second scrub touched %d", n)
	}
	r, err := e.retention.AuditVerify(ctx(t), nil)
	if err != nil || !r.OK {
		t.Fatalf("audit after scrub: %+v %v", r, err)
	}
}

// AC10: llm_spend.purpose accepts the media purposes and still the old three.
func TestAC10_LLMSpendPurposeWidened(t *testing.T) {
	e := setup(t)
	for i, p := range []string{"embed_doc", "embed_query", "judge", "media_transcribe", "media_describe"} {
		if _, err := e.admin.Pool.Exec(ctx(t), `INSERT INTO llm_spend (purpose, caller, model, reserved_usd, state) VALUES ($1, 'ms01-test', 'm', 0.001, 'reserved')`, p); err != nil {
			t.Errorf("purpose %s (%d): %v", p, i, err)
		}
	}
	for _, p := range []string{"bogus", "media", ""} {
		if _, err := e.admin.Pool.Exec(ctx(t), `INSERT INTO llm_spend (purpose, caller, model, reserved_usd, state) VALUES ($1, 'ms01-test', 'm', 0.001, 'reserved')`, p); err == nil {
			t.Errorf("purpose %q accepted", p)
		}
	}
	// context_mcp is still limited to embed_query by the existing trigger.
	if _, err := e.mcp.Pool.Exec(ctx(t), `INSERT INTO llm_spend (purpose, caller, model, reserved_usd, state) VALUES ('media_transcribe', 'ms01-test', 'm', 0.001, 'reserved')`); err == nil {
		t.Error("context_mcp recorded a media purpose")
	}
	var def string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conrelid = 'llm_spend'::regclass AND conname = 'llm_spend_purpose_check'`).Scan(&def); err != nil || !strings.Contains(def, "media_describe") {
		t.Fatalf("constraint: %q %v", def, err)
	}
}
