package outboxfit

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Single-use cloud live-test hook outbox_ms08c_cloud_test: retires a consumed
// failed slot 3 (the 055 hook's render_failed item), pre-approves a class F
// draft with the cloud subject, already_done, retry_exhausted, and role refusals.
func TestR106b_MS08cCloudTestHookHappyPathAndRefusals(t *testing.T) {
	e := setup(t)
	migrator := testutil.OpenRole(t, "context_migrator", 2)

	partsJSON, _ := json.Marshal([]map[string]any{
		samplePartJSON("11111111-2222-4333-8444-555555555555", "photo.jpg", "image/jpeg", 2048, strings.Repeat("a", 64), 100, "inline", ""),
		samplePartJSON("22222222-3333-4444-9555-666666666666", "sample.pdf", "application/pdf", 4096, strings.Repeat("b", 64), 101, "attachment", ""),
	})

	if _, _, err := e.mcp.MS08cCloudTest(ctx(t), "context_mcp", "the owner yes", partsJSON); err == nil {
		t.Fatal("context_mcp executed outbox_ms08c_cloud_test")
	}

	ok, reason, err := migrator.MS08cCloudTest(ctx(t), "context_migrator", "the owner t332u yes", partsJSON)
	if err != nil || ok || reason != "window_not_enforced" {
		t.Fatalf("window off: ok=%v reason=%q err=%v", ok, reason, err)
	}

	testutil.EnforceTestWindow(t, e.admin)

	if _, _, err := migrator.MS08cCloudTest(ctx(t), "context_migrator", "the owner t332u yes", partsJSON); code(err) != "retry_not_eligible" {
		t.Fatalf("unbound slot 3: %v, want retry_not_eligible", err)
	}

	seedSlot := func(slot int, ch, kind, key, pid, state, result string, tj, pj []byte) (string, string) {
		var h, id string
		_ = e.admin.Pool.QueryRow(ctx(t), `SELECT outbox.content_digest($1::jsonb, $2::jsonb, NULL)`, tj, pj).Scan(&h)
		sentAt := "NULL"
		if state == "sent" {
			sentAt = "now() - interval '55 minutes'"
		}
		res := "NULL"
		if result != "" {
			res = "'" + result + "'"
		}
		risk := "A"
		if slot == 3 {
			risk = "F"
		}
		e.replica(t, `INSERT INTO outbox.items (channel, kind, state, result_code, created_by, idempotency_key, risk_class, target, payload, content_sha256, provider_id, expires_at, claimed_at, sent_at)
			VALUES ('`+ch+`', '`+kind+`', '`+state+`', `+res+`, 'r105_sender', '`+key+`', '`+risk+`', '`+string(tj)+`'::jsonb, '`+string(pj)+`'::jsonb, '`+h+`', '`+pid+`', now() + interval '1 day', now() - interval '1 hour', `+sentAt+`)`)
		_ = e.admin.Pool.QueryRow(ctx(t), `SELECT id::text FROM outbox.items WHERE idempotency_key = $1`, key).Scan(&id)
		e.replica(t, `UPDATE outbox.test_window_slots SET draft_id = '`+id+`'::uuid, content_sha256 = '`+h+`', bound_at = now() - interval '2 hours', consumed_at = now() - interval '1 hour' WHERE slot = `+string(rune('0'+slot)))
		return id, h
	}
	tj1, _ := json.Marshal(map[string]any{"chat_jid": "10000000000000@lid", "handle_kind": "whatsapp_lid", "handle": "10000000000000@lid", "is_group": false})
	pj1, _ := json.Marshal(map[string]any{"text": "Test slot 1"})
	seedSlot(1, "whatsapp", "message", "r105-slot1", "wa-s1-0001", "sent", "", tj1, pj1)
	tj2, _ := json.Marshal(map[string]any{"mode": "new", "from": "owner@example.com", "to": []string{"owner-alerts@example.com"}, "cc": []string{}})
	pj2, _ := json.Marshal(map[string]any{"subject": "Test", "body_text": "Test"})
	seedSlot(2, "email", "email_new", "r105-slot2", "<r105-s2@example.com>", "sent", "", tj2, pj2)
	tj3, _ := json.Marshal(map[string]any{"mode": "new", "from": "owner@example.com", "to": []string{"owner-alerts@example.com"}, "cc": []string{}})
	pj3, _ := json.Marshal(map[string]any{"subject": "Old failed hook draft", "body_text": "Test"})
	old3ID, old3Hash := seedSlot(3, "email", "email_new", "r106-slot3-failed", "<r106-s3@example.com>", "failed", "render_failed", tj3, pj3)
	_ = old3Hash

	// A leftover 055 run row must not block 056.
	e.replica(t, `INSERT INTO outbox.ms08c_test_runs (actor, verified_by, reason) VALUES ('context_migrator', 'the owner t305u yes', 'ms08c_test')`)

	if _, err := e.retention.AuditTipRecord(ctx(t)); err != nil {
		t.Fatalf("AuditTipRecord: %v", err)
	}

	e.replica(t, `INSERT INTO outbox.send_notices (draft_id, channel, hash_prefix, state) VALUES ('`+old3ID+`'::uuid, 'email', '`+old3Hash[:8]+`', 'queued')`)
	ok, reason, err = migrator.MS08cCloudTest(ctx(t), "context_migrator", "the owner t332u yes", partsJSON)
	if err != nil || ok || reason != "notice_queued" {
		t.Fatalf("notice queued: ok=%v reason=%q err=%v", ok, reason, err)
	}
	e.replica(t, `UPDATE outbox.send_notices SET state = 'unconfirmed'`)

	ok, reason, err = migrator.MS08cCloudTest(ctx(t), "context_migrator", "the owner t332u 2 Dec 2026 yes", partsJSON)
	if err != nil || !ok || reason != "preapproved" {
		t.Fatalf("happy path: ok=%v reason=%q err=%v", ok, reason, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots`); n != 3 {
		t.Fatalf("slot count = %d, want 3", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired WHERE slot = 3 AND reason = 'ms08c_cloud_test' AND old_item_state = 'failed' AND old_result_code = 'render_failed'`); n != 1 {
		t.Fatalf("retired failed slot 3 rows = %d, want 1", n)
	}
	var emailOn, waOn bool
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT enabled FROM outbox.control WHERE channel = 'email'`).Scan(&emailOn)
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT enabled FROM outbox.control WHERE channel = 'whatsapp'`).Scan(&waOn)
	if !emailOn || waOn {
		t.Fatalf("control states: email=%v whatsapp=%v, want true/false", emailOn, waOn)
	}
	var payloadRaw, subject string
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT payload, payload->>'subject' FROM outbox.items WHERE created_by = 'ms08c_cloud_test'`).Scan(&payloadRaw, &subject)
	if subject != "Cloud test: inline photo and PDF, please ignore" {
		t.Fatalf("subject = %q", subject)
	}
	if !strings.Contains(string(payloadRaw), `"cid":`) || !strings.Contains(string(payloadRaw), `{{inline:photo.jpg}}`) {
		t.Fatalf("ms08c_cloud_test payload missing cid or marker: %s", payloadRaw)
	}

	ok, reason, err = migrator.MS08cCloudTest(ctx(t), "context_migrator", "the owner t332u 2 Dec 2026 yes", partsJSON)
	if err != nil || !ok || reason != "already_done" {
		t.Fatalf("repeat: ok=%v reason=%q err=%v", ok, reason, err)
	}

	e.replica(t, `UPDATE outbox.test_window_slots SET consumed_at = now() WHERE slot = 3`)
	if _, _, err := migrator.MS08cCloudTest(ctx(t), "context_migrator", "the owner t332u 2 Dec 2026 yes", partsJSON); code(err) != "retry_exhausted" {
		t.Fatalf("after consumption: %v, want retry_exhausted", err)
	}

	if res, err := e.owner.AuditVerify(ctx(t), nil); err != nil || !res.OK {
		t.Fatalf("audit verify: %+v %v", res, err)
	}
}
