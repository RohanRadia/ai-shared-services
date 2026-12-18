package outboxfit

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func samplePartJSON(sid, filename, mimeType string, size int64, sha string, gen int64, disp, cid string) map[string]any {
	m := map[string]any{
		"staging_id":  sid,
		"filename":    filename,
		"mime":        mimeType,
		"size":        size,
		"sha256":      sha,
		"generation":  gen,
		"disposition": disp,
	}
	if cid != "" {
		m["cid"] = cid
	}
	return m
}

func classFDraftPayload(t *testing.T, parts []map[string]any, body string) (json.RawMessage, json.RawMessage) {
	t.Helper()
	tj, _ := json.Marshal(map[string]any{
		"mode": "new", "from": "owner@example.com",
		"to": []string{"owner-alerts@example.com"}, "cc": []string{},
	})
	pj, _ := json.Marshal(map[string]any{
		"subject": "Attachment test", "body_text": body, "attachments": parts,
	})
	return tj, pj
}

// SQL class F rules: create checks, token approve refusal, Option R card approve
// acceptance (with class A gate), 3/London-day attachment send cap, and 20 MiB
// raw_mime storage ceiling.
func TestR106_ClassFSQLRulesTokenRefusalAndDailyCap(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	if _, err := e.owner.ClassAGateSet(ctx(t), true, "owner_cli", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.owner.RGateSet(ctx(t), true, "test fixture r106", "owner_cli"); err != nil {
		t.Fatal(err)
	}
	e.mcp.SetClassAEligibility(alwaysElig{})
	e.dispatcher.SetClassAEligibility(alwaysElig{})

	const (
		sid1 = "11111111-2222-4333-8444-555555555555"
		sid2 = "22222222-3333-4444-9555-666666666666"
		cid1 = "0123456789abcdef0123456789abcdef@example.com"
	)
	pInl := samplePartJSON(sid1, "shot.jpg", "image/jpeg", 1024, strings.Repeat("a", 64), 11, "inline", cid1)
	pPDF := samplePartJSON(sid2, "doc.pdf", "application/pdf", 2048, strings.Repeat("b", 64), 12, "attachment", "")
	tj, pj := classFDraftPayload(t, []map[string]any{pInl, pPDF}, "Hi\n{{inline:shot.jpg}}\nBye")

	// Refusals on create_draft:
	// - non-F row carrying attachments
	if _, err := e.mcp.CreateDraft(ctx(t), "bot", "bad-non-f", "email", "email_new", "A", tj, pj, nil); code(err) != "policy_blocked" {
		t.Errorf("class A with attachments: %v", err)
	}
	// - F row without attachments
	if _, err := e.mcp.CreateDraft(ctx(t), "bot", "bad-f-empty", "email", "email_new", "F", tj, json.RawMessage(`{"subject":"s","body_text":"hi"}`), nil); code(err) != "policy_blocked" {
		t.Errorf("class F without attachments: %v", err)
	}
	// - F row on forward
	if _, err := e.mcp.CreateDraft(ctx(t), "bot", "bad-f-fwd", "email", "email_forward", "F", tj, pj, nil); code(err) != "policy_blocked" {
		t.Errorf("class F on forward: %v", err)
	}
	// - F row with GIF attachment
	_, badGifPJ := classFDraftPayload(t, []map[string]any{samplePartJSON(sid1, "a.gif", "image/gif", 100, strings.Repeat("a", 64), 1, "attachment", "")}, "Hi")
	if _, err := e.mcp.CreateDraft(ctx(t), "bot", "bad-gif-att", "email", "email_new", "F", tj, badGifPJ, nil); code(err) != "policy_blocked" {
		t.Errorf("GIF attachment in SQL: %v", err)
	}
	// - F row with gs:// staging_id
	_, badSrcPJ := classFDraftPayload(t, []map[string]any{samplePartJSON("gs://b/o", "a.pdf", "application/pdf", 100, strings.Repeat("a", 64), 1, "attachment", "")}, "Hi")
	if _, err := e.mcp.CreateDraft(ctx(t), "bot", "bad-gs-url", "email", "email_new", "F", tj, badSrcPJ, nil); code(err) != "policy_blocked" {
		t.Errorf("gs:// staging_id in SQL: %v", err)
	}

	// Happy create class F.
	d, err := e.mcp.CreateDraft(ctx(t), "bot", "ok-f-1", "email", "email_new", "F", tj, pj, nil)
	if err != nil {
		t.Fatalf("create class F: %v", err)
	}
	// Audit detail records counts and total bytes only, never filenames or hashes.
	var detail string
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'created'`, d.ID).Scan(&detail)
	if !strings.Contains(detail, `"attachments": 2`) || !strings.Contains(detail, `"attachment_bytes": 3072`) ||
		strings.Contains(detail, "shot.jpg") || strings.Contains(detail, "doc.pdf") || strings.Contains(detail, cid1) {
		t.Errorf("created audit detail: %s", detail)
	}

	// Token approval MUST refuse class F with owner_approval_required (0 state changes).
	tokRes, err := testutil.ApproveTokenForTest(t, e.mcp, d.ID, d.ContentSHA256, "owner-approver")
	if err != nil || tokRes.OK || tokRes.Code != "owner_approval_required" {
		t.Fatalf("token approve F: %+v %v", tokRes, err)
	}

	// Option R card approval refuses class F when class A gate is closed.
	if _, err := e.owner.ClassAGateSet(ctx(t), false, "owner_cli", "close"); err != nil {
		t.Fatal(err)
	}
	rClosed, err := e.mcp.ApprovalRequestCreate(ctx(t), d.ID, "bot", d.ContentSHA256, strings.Repeat("1", 64), strings.Repeat("2", 64), "R", 15*time.Minute)
	if err != nil || rClosed.OK || rClosed.Code != "class_a_gate_closed" {
		t.Fatalf("R request F with gate closed: %+v %v", rClosed, err)
	}
	if _, err := e.owner.ClassAGateSet(ctx(t), true, "owner_cli", "reopen"); err != nil {
		t.Fatal(err)
	}

	// Daily cap: 3 attachment-bearing email sends per London day -> 4th claim is rate_limited.
	appr := testutil.OpenRole(t, "context_approval", 2)
	claimOne := func(i int) (store.OutboxClaimRow, string) {
		key := "r106-cap-" + string(rune('a'+i))
		dr, err := e.mcp.CreateDraft(ctx(t), "bot", key, "email", "email_new", "F", tj, pj, nil)
		if err != nil {
			t.Fatalf("create %d: %v", i, err)
		}
		nh := strings.Repeat(string(rune('1'+i)), 64)
		lh := strings.Repeat(string(rune('a'+i)), 64)
		req, err := e.mcp.ApprovalRequestCreate(ctx(t), dr.ID, "bot", dr.ContentSHA256, nh, lh, "R", 15*time.Minute)
		if err != nil || !req.OK {
			t.Fatalf("req %d: %+v %v", i, req, err)
		}
		tap, err := appr.ApproveCardTap(ctx(t), req.ID, nh, dr.ContentSHA256)
		if err != nil || !tap.OK {
			t.Fatalf("tap %d: %+v %v", i, tap, err)
		}
		e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE draft_id = '`+dr.ID+`'::uuid`)
		e.replica(t, `UPDATE outbox.send_notices SET state = 'unconfirmed'`)
		c, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<cap-000"+string(rune('1'+i))+"@example.com>", 5*time.Minute)
		if err != nil {
			t.Fatalf("claim %d: %v", i, err)
		}
		return c, dr.ID
	}

	for i := 0; i < 3; i++ {
		c, id := claimOne(i)
		if c.Code != "ok" {
			t.Fatalf("send %d: got %s, want ok", i+1, c.Code)
		}
		if i == 0 {
			// Verify outbox_store_raw_mime accepts >10 MiB (12 MiB) and refuses >20 MiB.
			big12 := bytes.Repeat([]byte("A"), 12<<20)
			stored, err := e.dispatcher.StoreRawMIME(ctx(t), id, big12)
			if err != nil || !stored {
				t.Fatalf("StoreRawMIME 12 MiB: stored=%v err=%v", stored, err)
			}
		}
		if i == 1 {
			tooBig := bytes.Repeat([]byte("B"), (20<<20)+1)
			if _, err := e.dispatcher.StoreRawMIME(ctx(t), id, tooBig); err == nil {
				t.Fatal("StoreRawMIME accepted >20 MiB")
			}
		}
		if err := e.dispatcher.MarkSent(ctx(t), id, ""); err != nil {
			t.Fatalf("MarkSent %d: %v", i, err)
		}
	}
	// 4th class F claim on same London day returns rate_limited!
	c4, _ := claimOne(3)
	if c4.Code != "rate_limited" {
		t.Fatalf("4th attachment send claim = %q, want rate_limited", c4.Code)
	}
}

type alwaysElig struct{}

func (alwaysElig) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return true, "owner_confirmed"
}

// Single-use live test hook outbox_ms08c_test: happy path, already_done,
// retry_exhausted, and refusals (window_not_enforced, notice_queued,
// cap_reached, retry_not_eligible, non-migrator role).
func TestR106_MS08cTestHookHappyPathAndRefusals(t *testing.T) {
	e := setup(t)
	migrator := testutil.OpenRole(t, "context_migrator", 2)

	partsJSON, _ := json.Marshal([]map[string]any{
		samplePartJSON("11111111-2222-4333-8444-555555555555", "photo.jpg", "image/jpeg", 2048, strings.Repeat("a", 64), 100, "inline", ""),
		samplePartJSON("22222222-3333-4444-9555-666666666666", "sample.pdf", "application/pdf", 4096, strings.Repeat("b", 64), 101, "attachment", ""),
	})

	// 1. Non-migrator / non-owner cannot execute.
	if _, _, err := e.mcp.MS08cTest(ctx(t), "context_mcp", "the owner yes", partsJSON); err == nil {
		t.Fatal("context_mcp executed outbox_ms08c_test")
	}

	// 2. Window not enforced -> ok=false, window_not_enforced.
	ok, reason, err := migrator.MS08cTest(ctx(t), "context_migrator", "the owner t305u yes", partsJSON)
	if err != nil || ok || reason != "window_not_enforced" {
		t.Fatalf("window off: ok=%v reason=%q err=%v", ok, reason, err)
	}

	testutil.EnforceTestWindow(t, e.admin)

	// 3. Slot 3 not yet consumed+sent -> retry_not_eligible.
	if _, _, err := migrator.MS08cTest(ctx(t), "context_migrator", "the owner t305u yes", partsJSON); code(err) != "retry_not_eligible" {
		t.Fatalf("unbound slot 3: %v, want retry_not_eligible", err)
	}

	// Simulate post-R105 state: slots 1, 2, 3 all consumed+sent, email disabled.
	seedSlotSent := func(slot int, ch, kind, key, pid string, tj, pj []byte) (string, string) {
		var h, id string
		_ = e.admin.Pool.QueryRow(ctx(t), `SELECT outbox.content_digest($1::jsonb, $2::jsonb, NULL)`, tj, pj).Scan(&h)
		e.replica(t, `INSERT INTO outbox.items (channel, kind, state, created_by, idempotency_key, risk_class, target, payload, content_sha256, provider_id, expires_at, claimed_at, sent_at)
			VALUES ('`+ch+`', '`+kind+`', 'sent', 'r105_sender', '`+key+`', 'A', '`+string(tj)+`'::jsonb, '`+string(pj)+`'::jsonb, '`+h+`', '`+pid+`', now() + interval '1 day', now() - interval '1 hour', now() - interval '55 minutes')`)
		_ = e.admin.Pool.QueryRow(ctx(t), `SELECT id::text FROM outbox.items WHERE idempotency_key = $1`, key).Scan(&id)
		e.replica(t, `UPDATE outbox.test_window_slots SET draft_id = '`+id+`'::uuid, content_sha256 = '`+h+`', bound_at = now() - interval '2 hours', consumed_at = now() - interval '1 hour' WHERE slot = `+string(rune('0'+slot)))
		return id, h
	}
	tj1, _ := json.Marshal(map[string]any{"chat_jid": "10000000000000@lid", "handle_kind": "whatsapp_lid", "handle": "10000000000000@lid", "is_group": false})
	pj1, _ := json.Marshal(map[string]any{"text": "Test slot 1"})
	seedSlotSent(1, "whatsapp", "message", "r105-slot1", "wa-s1-0001", tj1, pj1)
	tj2, _ := json.Marshal(map[string]any{"mode": "new", "from": "owner@example.com", "to": []string{"owner-alerts@example.com"}, "cc": []string{}})
	pj2, _ := json.Marshal(map[string]any{"subject": "Test", "body_text": "Test"})
	seedSlotSent(2, "email", "email_new", "r105-slot2", "<r105-s2@example.com>", tj2, pj2)
	tj3, _ := json.Marshal(map[string]any{"mode": "reply", "from": "owner@example.com", "to": []string{"owner-alerts@example.com"}, "cc": []string{}})
	pj3, _ := json.Marshal(map[string]any{"subject": "Re: Test", "body_text": "Test", "in_reply_to": "<r105-s2@example.com>", "references": []string{"<r105-s2@example.com>"}})
	old3ID, old3Hash := seedSlotSent(3, "email", "email_reply", "r105-slot3", "<r105-s3@example.com>", tj3, pj3)

	// Record valid tip anchor for audit_verify.
	if _, err := e.retention.AuditTipRecord(ctx(t)); err != nil {
		t.Fatalf("AuditTipRecord: %v", err)
	}

	// 4. Queued notice -> ok=false, notice_queued (writes nothing).
	e.replica(t, `INSERT INTO outbox.send_notices (draft_id, channel, hash_prefix, state) VALUES ('`+old3ID+`'::uuid, 'email', '`+old3Hash[:8]+`', 'queued')`)
	ok, reason, err = migrator.MS08cTest(ctx(t), "context_migrator", "the owner t305u yes", partsJSON)
	if err != nil || ok || reason != "notice_queued" {
		t.Fatalf("notice queued: ok=%v reason=%q err=%v", ok, reason, err)
	}
	e.replica(t, `UPDATE outbox.send_notices SET state = 'unconfirmed'`)

	// 5. Happy path: retires slot 3, creates fresh slot 3 email_new, pre-approves class F draft, enables email ONLY.
	ok, reason, err = migrator.MS08cTest(ctx(t), "context_migrator", "the owner t305u 2 Dec 2026 yes", partsJSON)
	if err != nil || !ok || reason != "preapproved" {
		t.Fatalf("happy path: ok=%v reason=%q err=%v", ok, reason, err)
	}
	// Exactly 3 slots still (never a 4th), 1 retired row for slot 3, email enabled, whatsapp still disabled.
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots`); n != 3 {
		t.Fatalf("slot count = %d, want 3", n)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired WHERE slot = 3 AND reason = 'ms08c_test'`); n != 1 {
		t.Fatalf("retired slot 3 rows = %d, want 1", n)
	}
	var emailOn, waOn bool
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT enabled FROM outbox.control WHERE channel = 'email'`).Scan(&emailOn)
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT enabled FROM outbox.control WHERE channel = 'whatsapp'`).Scan(&waOn)
	if !emailOn || waOn {
		t.Fatalf("control states: email=%v whatsapp=%v, want true/false", emailOn, waOn)
	}
	// Verify server generated a CID on the inline JPEG and body contains the exact marker line.
	var payloadRaw []byte
	_ = e.admin.Pool.QueryRow(ctx(t), `SELECT payload FROM outbox.items WHERE created_by = 'ms08c_test'`).Scan(&payloadRaw)
	if !strings.Contains(string(payloadRaw), `"cid":`) || !strings.Contains(string(payloadRaw), `{{inline:photo.jpg}}`) {
		t.Fatalf("ms08c_test payload missing cid or marker: %s", payloadRaw)
	}

	// 6. Idempotent repeat -> ok=true, already_done.
	ok, reason, err = migrator.MS08cTest(ctx(t), "context_migrator", "the owner t305u 2 Dec 2026 yes", partsJSON)
	if err != nil || !ok || reason != "already_done" {
		t.Fatalf("repeat: ok=%v reason=%q err=%v", ok, reason, err)
	}

	// 7. Once consumed, a second run raises retry_exhausted.
	e.replica(t, `UPDATE outbox.test_window_slots SET consumed_at = now() WHERE slot = 3`)
	if _, _, err := migrator.MS08cTest(ctx(t), "context_migrator", "the owner t305u 2 Dec 2026 yes", partsJSON); code(err) != "retry_exhausted" {
		t.Fatalf("after consumption: %v, want retry_exhausted", err)
	}

	// Audit chain must still verify cleanly!
	if res, err := e.owner.AuditVerify(ctx(t), nil); err != nil || !res.OK {
		t.Fatalf("audit verify: %+v %v", res, err)
	}
}

// Round 106 pass 2: run 055 (outbox_ms08c_test) against the EXACT post-R105
// (054) live shape built through the real paths (053 -> 054 -> claim ->
// StoreRawMIME -> MarkSent -> notice drained). Verifies both:
//   - email already enabled (the owner t312u live state): no-op on outbox.control,
//     no extra channel_enable_opens or kill_switch audit row;
//   - email disabled: enables email only, writes 1 enable open + 1 kill_switch
//     audit row, leaves WhatsApp disabled;
//
// and verifies the generated draft's subject, two-paragraph body with the
// {{inline:<jpeg name>}} marker line, To/From, slot 3 retirement, and real
// OutboxClaim after hold expiry.
func TestR106_MS08cTestHookAfterR105RealPathEmailEnabledAndDisabled(t *testing.T) {
	partsJSON, _ := json.Marshal([]map[string]any{
		samplePartJSON("11111111-2222-4333-8444-555555555555", "holiday.jpg", "image/jpeg", 2048, strings.Repeat("a", 64), 100, "inline", ""),
		samplePartJSON("22222222-3333-4444-9555-666666666666", "brief.pdf", "application/pdf", 4096, strings.Repeat("b", 64), 101, "attachment", ""),
	})

	for _, tc := range []struct {
		name         string
		disableEmail bool
	}{
		{name: "email_already_enabled", disableEmail: false},
		{name: "email_disabled", disableEmail: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setup(t)
			// Build R103 state through real paths, then run 054 through real paths.
			e.r105LiveShape(t)
			if n := e.r102DrainNotices(t); n != 1 {
				t.Fatalf("drain R103 slot 3 notice = %d, want 1", n)
			}
			if ok, reason, err := e.migrator.T422uEmailTest3(ctx(t), "context_migrator", r105Verified); err != nil || !ok || reason != "armed3" {
				t.Fatalf("054 T422uEmailTest3: ok=%v reason=%q err=%v", ok, reason, err)
			}
			// Claim and send 054's slot 3 email_new draft through the real dispatcher path.
			e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE consumed_at IS NULL`)
			e.dispatcher.SetClassAEligibility(e.processor)
			cl54, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<r105-real-claim@example.com>", 5*time.Minute)
			if err != nil || cl54.Code != "ok" || cl54.Kind != "email_new" {
				t.Fatalf("054 claim: %+v %v", cl54, err)
			}
			if ok, err := e.dispatcher.StoreRawMIME(ctx(t), cl54.ID, []byte("Subject: r105\r\n\r\nr105\r\n")); err != nil || !ok {
				t.Fatalf("054 StoreRawMIME: %v %v", ok, err)
			}
			if err := e.dispatcher.MarkSent(ctx(t), cl54.ID, ""); err != nil {
				t.Fatalf("054 MarkSent: %v", err)
			}
			if n := e.r102DrainNotices(t); n != 1 {
				t.Fatalf("drain 054 notice = %d, want 1", n)
			}

			if tc.disableEmail {
				if _, err := e.owner.ControlDisable(ctx(t), "email", "owner_cli", "r106_test_disable"); err != nil {
					t.Fatalf("disable email: %v", err)
				}
			}

			// Record pre-055 snapshots of slot 1, slot 2, whatsapp control, email control,
			// channel_enable_opens count, and kill_switch audit count.
			slot1Before := e.text(t, r101Slot1Row)
			slot2Before := e.text(t, r105Slot2Row)
			waBefore := e.text(t, r101WARow)
			emailCtrlBefore := e.text(t, `SELECT row_to_json(c)::text FROM outbox.control c WHERE channel = 'email'`)
			opensBefore := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens`)
			killAuditBefore := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'kill_switch'`)

			// Run 055 hook.
			ok, reason, err := e.migrator.MS08cTest(ctx(t), "context_migrator", "the owner t312u 2 Dec 2026 yes", partsJSON)
			if err != nil || !ok || reason != "preapproved" {
				t.Fatalf("055 MS08cTest: ok=%v reason=%q err=%v", ok, reason, err)
			}

			// Slot 1, slot 2, and WhatsApp control are byte-identical.
			if got := e.text(t, r101Slot1Row); got != slot1Before {
				t.Fatalf("slot 1 changed:\n%s\n%s", slot1Before, got)
			}
			if got := e.text(t, r105Slot2Row); got != slot2Before {
				t.Fatalf("slot 2 changed:\n%s\n%s", slot2Before, got)
			}
			if got := e.text(t, r101WARow); got != waBefore {
				t.Fatalf("whatsapp control changed:\n%s\n%s", waBefore, got)
			}
			if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slots`); n != 3 {
				t.Fatalf("slot count = %d, want 3", n)
			}
			if n := e.count(t, `SELECT count(*) FROM outbox.test_window_slot_retired WHERE slot = 3 AND reason = 'ms08c_test' AND draft_id = $1::uuid AND kind = 'email_new' AND old_item_state = 'sent'`, cl54.ID); n != 1 {
				t.Fatalf("retired 054 slot 3 count = %d, want 1", n)
			}

			// Control row & audit expectations depend on whether email was already enabled.
			emailCtrlAfter := e.text(t, `SELECT row_to_json(c)::text FROM outbox.control c WHERE channel = 'email'`)
			opensAfter := e.count(t, `SELECT count(*) FROM outbox.channel_enable_opens`)
			killAuditAfter := e.count(t, `SELECT count(*) FROM send_audit.events WHERE event = 'kill_switch'`)
			if !tc.disableEmail {
				if emailCtrlAfter != emailCtrlBefore {
					t.Fatalf("email control changed when already enabled:\nbefore: %s\nafter:  %s", emailCtrlBefore, emailCtrlAfter)
				}
				if opensAfter != opensBefore {
					t.Fatalf("channel_enable_opens changed when email already enabled: %d -> %d", opensBefore, opensAfter)
				}
				if killAuditAfter != killAuditBefore {
					t.Fatalf("kill_switch audit events changed when email already enabled: %d -> %d", killAuditBefore, killAuditAfter)
				}
			} else {
				if n := e.count(t, `SELECT count(*) FROM outbox.control WHERE channel = 'email' AND enabled AND reason = 'ms08c_test' AND changed_by = 'context_migrator'`); n != 1 {
					t.Fatalf("email not enabled with reason ms08c_test: %s", emailCtrlAfter)
				}
				if opensAfter != opensBefore+1 {
					t.Fatalf("channel_enable_opens = %d, want %d", opensAfter, opensBefore+1)
				}
				if killAuditAfter != killAuditBefore+1 {
					t.Fatalf("kill_switch audit events = %d, want %d", killAuditAfter, killAuditBefore+1)
				}
			}

			// Verify draft shape: subject, two-paragraph body with {{inline:holiday.jpg}} line between them,
			// To owner-alerts@example.com only (no Cc/Bcc), From owner@example.com.
			var targetRaw, payloadRaw []byte
			var draftID string
			if err := e.admin.Pool.QueryRow(ctx(t), `SELECT id::text, target, payload FROM outbox.items WHERE created_by = 'ms08c_test'`).Scan(&draftID, &targetRaw, &payloadRaw); err != nil {
				t.Fatalf("select ms08c_test item: %v", err)
			}
			var tgt struct {
				Mode string   `json:"mode"`
				From string   `json:"from"`
				To   []string `json:"to"`
				Cc   []string `json:"cc"`
				Bcc  []string `json:"bcc"`
			}
			if err := json.Unmarshal(targetRaw, &tgt); err != nil {
				t.Fatal(err)
			}
			if tgt.Mode != "new" || tgt.From != "owner@example.com" || len(tgt.To) != 1 || tgt.To[0] != "owner-alerts@example.com" || len(tgt.Cc) != 0 || len(tgt.Bcc) != 0 {
				t.Fatalf("unexpected target: %+v", tgt)
			}
			var pl struct {
				Subject  string `json:"subject"`
				BodyText string `json:"body_text"`
			}
			if err := json.Unmarshal(payloadRaw, &pl); err != nil {
				t.Fatal(err)
			}
			const wantSubj = "Test from the owner's assistant: inline photo and PDF, please ignore"
			if pl.Subject != wantSubj {
				t.Fatalf("subject = %q, want %q", pl.Subject, wantSubj)
			}
			paras := strings.Split(pl.BodyText, "\n\n")
			if len(paras) != 3 || paras[1] != "{{inline:holiday.jpg}}" || strings.TrimSpace(paras[0]) == "" || strings.TrimSpace(paras[2]) == "" {
				t.Fatalf("body_text must have two paragraphs with {{inline:holiday.jpg}} between them, got %q", pl.BodyText)
			}

			// Idempotent repeat -> already_done.
			if ok, reason, err := e.migrator.MS08cTest(ctx(t), "context_migrator", "the owner t312u repeat", partsJSON); err != nil || !ok || reason != "already_done" {
				t.Fatalf("repeat: ok=%v reason=%q err=%v", ok, reason, err)
			}

			// Real dispatcher claim after hold expiry succeeds (and consumes slot 3).
			e.replica(t, `UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE consumed_at IS NULL`)
			cl55, err := e.dispatcher.OutboxClaim(ctx(t), "email", "<r106-real-claim@example.com>", 5*time.Minute)
			if err != nil || cl55.Code != "ok" || cl55.ID != draftID || cl55.RiskClass != "F" {
				t.Fatalf("055 real claim: %+v %v", cl55, err)
			}
			if res, err := e.owner.AuditVerify(ctx(t), nil); err != nil || !res.OK {
				t.Fatalf("audit verify: %+v %v", res, err)
			}
		})
	}
}

// Security Reviewer 102-r1 should-fix: class F is approved only via the Option R card.
// Method P requests, a passkey (P) approve check, and a self-chat YES on a
// class F row are refused in SQL with card_only; R still works and self-chat NO
// is not blocked by the class F rule.
func TestR106_ClassFRefusesPasskeyAndSelfChatYes(t *testing.T) {
	e := setup(t)
	e.enable(t, "email")
	if _, err := e.owner.ClassAGateSet(ctx(t), true, "owner_cli", "test"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.owner.RGateSet(ctx(t), true, "test fixture r106", "owner_cli"); err != nil {
		t.Fatal(err)
	}
	e.mcp.SetClassAEligibility(alwaysElig{})
	e.dispatcher.SetClassAEligibility(alwaysElig{})

	const (
		sid1 = "11111111-2222-4333-8444-555555555555"
		sid2 = "22222222-3333-4444-9555-666666666666"
		cid1 = "0123456789abcdef0123456789abcdef@example.com"
	)
	pInl := samplePartJSON(sid1, "shot.jpg", "image/jpeg", 1024, strings.Repeat("a", 64), 11, "inline", cid1)
	pPDF := samplePartJSON(sid2, "doc.pdf", "application/pdf", 2048, strings.Repeat("b", 64), 12, "attachment", "")
	tj, pj := classFDraftPayload(t, []map[string]any{pInl, pPDF}, "Hi\n{{inline:shot.jpg}}\nBye")
	d, err := e.mcp.CreateDraft(ctx(t), "bot", "r106-cardonly", "email", "email_new", "F", tj, pj, nil)
	if err != nil {
		t.Fatalf("create class F: %v", err)
	}

	// 1. Method P request refused (before any passkey lookup), and audited.
	pReq, err := e.mcp.ApprovalRequestCreate(ctx(t), d.ID, "bot", d.ContentSHA256, strings.Repeat("1", 64), strings.Repeat("2", 64), "P", 15*time.Minute)
	if err != nil || pReq.OK || pReq.Code != "card_only" {
		t.Fatalf("P request for class F: %+v %v", pReq, err)
	}
	var denied int
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'policy_denied' AND detail->>'code' = 'card_only'`, d.ID).Scan(&denied); err != nil || denied != 1 {
		t.Fatalf("card_only audit rows = %d %v", denied, err)
	}

	// 2. A P request row that already exists (e.g. created before the rule) cannot
	// be approved: the shared approve check (passkey and card tap) refuses it.
	var reqID string
	if err := e.admin.Pool.QueryRow(ctx(t), `INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at)
		SELECT i.id, i.content_sha256, i.content_sha256, repeat('3', 64), repeat('4', 64), 'P', 'bot', now() + interval '10 minutes'
		FROM outbox.items i WHERE i.id = $1::uuid RETURNING id::text`, d.ID).Scan(&reqID); err != nil {
		t.Fatalf("insert P request: %v", err)
	}
	var common *string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT outbox._approve_common_check(r, i, r.nonce_hash, r.content_hash)
		FROM outbox.approval_requests r JOIN outbox.items i ON i.id = r.draft_id WHERE r.id = $1::uuid`, reqID).Scan(&common); err != nil {
		t.Fatalf("common check: %v", err)
	}
	if common == nil || *common != "card_only" {
		t.Fatalf("P approve check for class F = %v, want card_only", common)
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `UPDATE outbox.approval_requests SET state = 'superseded', decided_at = now() WHERE id = $1::uuid`, reqID); err != nil {
		t.Fatal(err)
	}

	// 3. Self-chat YES refused for class F with well-formed evidence; NO is not.
	selfchat := func(want string) *string {
		var c *string
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT outbox._selfchat_check($1::uuid, $2, $3, $3, left($2, 4), true, true, 2, 1,
			'preview-x', gen_random_uuid(), now())`, d.ID, d.ContentSHA256, want).Scan(&c); err != nil {
			t.Fatalf("selfchat %s: %v", want, err)
		}
		return c
	}
	if c := selfchat("YES"); c == nil || *c != "card_only" {
		t.Fatalf("self-chat YES for class F = %v, want card_only", c)
	}
	if c := selfchat("NO"); c != nil && *c == "card_only" {
		t.Fatalf("self-chat NO must not be blocked by the class F rule")
	}

	// 4. The Option R card still approves the same draft.
	appr := testutil.OpenRole(t, "context_approval", 2)
	nh, lh := strings.Repeat("5", 64), strings.Repeat("6", 64)
	rReq, err := e.mcp.ApprovalRequestCreate(ctx(t), d.ID, "bot", d.ContentSHA256, nh, lh, "R", 15*time.Minute)
	if err != nil || !rReq.OK {
		t.Fatalf("R request: %+v %v", rReq, err)
	}
	tap, err := appr.ApproveCardTap(ctx(t), rReq.ID, nh, d.ContentSHA256)
	if err != nil || !tap.OK {
		t.Fatalf("R card tap for class F: %+v %v", tap, err)
	}
	var state, path string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT state, approval_path FROM outbox.items WHERE id = $1::uuid`, d.ID).Scan(&state, &path); err != nil || state != "approved" || path != "owner_card" {
		t.Fatalf("after card tap: %s %s %v", state, path, err)
	}
}
