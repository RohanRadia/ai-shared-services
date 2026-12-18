package outboxfit

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-34 (migration 068, Security Reviewer 34-r0 MF4, MF5, MF6, MF7, MF8):
// - duplicate_body (same chat, 10 min) + broadcast_body (3rd distinct chat, 24 h)
// - proven pre-send-failure owner_words reuse (once, 60 min, same chat/body/words)
// - DB-level backstop trigger + concurrency under advisory lock
// - all-or-nothing batch owner_words approval (1..3, replay, r_daily_cap, grants)
// - audit detail privacy (ash_pos, words_sha256, batch_size, batch_index, reuse_of).
// Fake +15550100xxx / 1203630000000000xx@g.us handles only; nothing sends.

func (e *env) bui34WADraft(t *testing.T, actor, class, chatJID, text string) store.OutboxDraft {
	t.Helper()
	seq++
	isGroup := strings.HasSuffix(chatJID, "@g.us")
	tg := map[string]any{"chat_jid": chatJID, "is_group": isGroup}
	if !isGroup {
		hk := "whatsapp_jid"
		if strings.HasSuffix(chatJID, "@lid") {
			hk = "whatsapp_lid"
		}
		tg["handle_kind"] = hk
		tg["handle"] = chatJID
	}
	target, _ := json.Marshal(tg)
	payload, _ := json.Marshal(map[string]any{"text": text})
	d, err := e.mcp.CreateDraft(ctx(t), actor, fmt.Sprintf("bui34-wa-%d", seq), "whatsapp", "message", class, target, payload, nil)
	if err != nil {
		t.Fatalf("create bui34 wa draft: %v", err)
	}
	return d
}

func (e *env) bui34WAReactionDraft(t *testing.T, actor, chatJID string) store.OutboxDraft {
	t.Helper()
	seq++
	target, _ := json.Marshal(map[string]any{
		"chat_jid": chatJID, "is_group": false,
		"quote": map[string]any{"message_id": "3EB0REACT001", "from_me": false},
	})
	payload, _ := json.Marshal(map[string]any{"emoji": "👍"})
	d, err := e.mcp.CreateDraft(ctx(t), actor, fmt.Sprintf("bui34-react-%d", seq), "whatsapp", "reaction", "G", target, payload, nil)
	if err != nil {
		t.Fatalf("create bui34 wa reaction: %v", err)
	}
	return d
}

func (e *env) bui34ClaimWA(t *testing.T) store.OutboxClaimRow {
	t.Helper()
	seq++
	c, err := e.dispatcher.OutboxClaim(ctx(t), "whatsapp", fmt.Sprintf("3EB0BUI34%08d", seq), 5*time.Minute)
	if err != nil {
		t.Fatalf("claim whatsapp: %v", err)
	}
	return c
}

// MF4: SQL duplicate_body (same chat within 10 min) + broadcast_body (3rd distinct
// chat within 24 h), short body exempt, after 10 min allowed, grants asserted.
func TestBUI34_MF4_DuplicateBodyAndAntiBroadcastSQL(t *testing.T) {
	e, _ := bui28Env(t)
	e.enable(t, "whatsapp")

	// Grants on outbox_wa_refuse_duplicate: context_dispatcher only, PUBLIC revoked.
	const fnDup = "outbox.outbox_wa_refuse_duplicate(uuid)"
	for _, role := range loginRoles {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fnDup).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if want := role == "context_dispatcher"; has != want {
			t.Errorf("%s EXECUTE on %s = %v, want %v", role, fnDup, has, want)
		}
	}
	var pubCnt int
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT count(*) FROM pg_proc p, aclexplode(COALESCE(p.proacl, acldefault('f', p.proowner))) a
		WHERE p.oid = $1::regprocedure AND a.grantee = 0`, fnDup).Scan(&pubCnt); err != nil || pubCnt != 0 {
		t.Fatalf("PUBLIC EXECUTE on %s = %d (err %v)", fnDup, pubCnt, err)
	}

	const (
		chat1 = "15550100801@s.whatsapp.net"
		chat2 = "15550100802@s.whatsapp.net"
		chat3 = "15550100803@s.whatsapp.net"
		long  = "Please remember the address is 42 Example Road London."
		short = "See you at 5pm!" // <24 chars
	)

	// Helper to approve + claim a WA draft (bypassing daily/rate caps via backdate when needed).
	approveClaim := func(chat, body string, pos int64) store.OutboxClaimRow {
		t.Helper()
		d := e.bui34WADraft(t, ashOwnerActor, "B", chat, body)
		ev := nextEvidence(pos)
		r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, ev, ev.Timestamp)
		if err != nil || !r.OK {
			t.Fatalf("approve %s: %+v %v", chat, r, err)
		}
		c := e.bui34ClaimWA(t)
		if c.Code != "ok" || c.ID != d.ID {
			t.Fatalf("claim %s: %+v", chat, c)
		}
		return c
	}

	// 1. Send 1 to chat1.
	c1 := approveClaim(chat1, long, 9401)
	if refused, err := e.dispatcher.WhatsAppRefuseDuplicate(ctx(t), c1.ID); err != nil || refused {
		t.Fatalf("first send refused=%v err=%v", refused, err)
	}
	if err := e.dispatcher.MarkSent(ctx(t), c1.ID, chat1); err != nil {
		t.Fatal(err)
	}

	// 2. Same body to SAME chat within 10 min -> refused duplicate_body.
	cSame := approveClaim(chat1, "  "+strings.ToUpper(long)+"\n", 9402)
	if refused, err := e.dispatcher.WhatsAppRefuseDuplicate(ctx(t), cSame.ID); err != nil || !refused {
		t.Fatalf("same chat within 10 min: refused=%v err=%v", refused, err)
	}
	var st, rc string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT state, result_code FROM outbox.items WHERE id = $1::uuid`, cSame.ID).Scan(&st, &rc); err != nil {
		t.Fatal(err)
	}
	if st != "failed" || rc != "duplicate_body" {
		t.Fatalf("same chat row = (%s, %s), want (failed, duplicate_body)", st, rc)
	}

	// 3. Backdate c1 claimed_at to 11 minutes ago -> same body to SAME chat now allowed!
	e.replica(t, fmt.Sprintf(`UPDATE outbox.items SET claimed_at = now() - interval '11 minutes' WHERE id = '%s'::uuid`, c1.ID))
	cSameAfter := approveClaim(chat1, long, 9403)
	if refused, err := e.dispatcher.WhatsAppRefuseDuplicate(ctx(t), cSameAfter.ID); err != nil || refused {
		t.Fatalf("same chat after 10 min: refused=%v err=%v", refused, err)
	}
	if err := e.dispatcher.MarkSent(ctx(t), cSameAfter.ID, chat1); err != nil {
		t.Fatal(err)
	}

	// 4. Backdate c1 & cSameAfter by 6 hours (and approvals to keep r_daily_cap clear);
	// send same body to 2nd distinct chat (chat2) -> allowed!
	e.replica(t,
		`UPDATE outbox.items SET claimed_at = now() - interval '6 hours' WHERE channel = 'whatsapp'`,
		`UPDATE outbox.approvals SET approved_at = approved_at - interval '2 days', consumed_at = consumed_at - interval '2 days'`,
		`UPDATE outbox.approval_requests SET created_at = created_at - interval '2 days', expires_at = expires_at - interval '2 days', decided_at = decided_at - interval '2 days'`)
	c2 := approveClaim(chat2, long, 9404)
	if refused, err := e.dispatcher.WhatsAppRefuseDuplicate(ctx(t), c2.ID); err != nil || refused {
		t.Fatalf("2nd distinct chat 6h apart: refused=%v err=%v", refused, err)
	}
	if err := e.dispatcher.MarkSent(ctx(t), c2.ID, chat2); err != nil {
		t.Fatal(err)
	}

	// 5. Same body to 3rd distinct chat (chat3) within 24 h -> refused broadcast_body!
	c3 := approveClaim(chat3, long, 9405)
	if refused, err := e.dispatcher.WhatsAppRefuseDuplicate(ctx(t), c3.ID); err != nil || !refused {
		t.Fatalf("3rd distinct chat within 24h: refused=%v err=%v", refused, err)
	}
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT state, result_code FROM outbox.items WHERE id = $1::uuid`, c3.ID).Scan(&st, &rc); err != nil {
		t.Fatal(err)
	}
	if st != "failed" || rc != "broadcast_body" {
		t.Fatalf("3rd chat row = (%s, %s), want (failed, broadcast_body)", st, rc)
	}

	// 6. Short body (<24 chars) is never refused (same chat or 3+ chats).
	e.replica(t,
		`UPDATE outbox.items SET claimed_at = now() - interval '2 days' WHERE channel = 'whatsapp' AND claimed_at IS NOT NULL`,
		`UPDATE outbox.approvals SET approved_at = approved_at - interval '2 days', consumed_at = consumed_at - interval '2 days'`,
		`UPDATE outbox.approval_requests SET created_at = created_at - interval '2 days', expires_at = expires_at - interval '2 days', decided_at = decided_at - interval '2 days'`)
	for i, ch := range []string{chat1, chat1, chat2, chat3} {
		if i == 3 {
			e.replica(t, `UPDATE outbox.items SET claimed_at = now() - interval '15 minutes' WHERE channel = 'whatsapp' AND claimed_at IS NOT NULL AND claimed_at > now() - interval '1 hour'`)
		}
		cs := approveClaim(ch, short, int64(9410+i))
		if refused, err := e.dispatcher.WhatsAppRefuseDuplicate(ctx(t), cs.ID); err != nil || refused {
			t.Fatalf("short body %d (%s): refused=%v err=%v", i, ch, refused, err)
		}
		if err := e.dispatcher.MarkSent(ctx(t), cs.ID, ch); err != nil {
			t.Fatal(err)
		}
	}
}

// MF5 & MF8: proven pre-send-failure reuse rules (once, 60 min, exact match,
// every excluded state and non-allow-listed failed code refused, failed-after-
// unknown refused, audit detail records reuse_of with no body/JID/words).
func TestBUI34_MF5_MF8_OwnerWordsReuseRulesAndAudit(t *testing.T) {
	e, _ := bui28Env(t)
	e.enable(t, "whatsapp")

	const (
		chatA = "15550100811@s.whatsapp.net"
		chatB = "15550100812@s.whatsapp.net"
		bodyA = "FAKE-BUI34-REUSE-BODY please confirm arrival time today"
		bodyB = "FAKE-BUI34-OTHER-BODY completely different message text"
		words = "YES-BUI34-SECRET-WORDS send that message now"
	)
	resetCaps := func() {
		e.replica(t,
			`UPDATE outbox.approvals SET approved_at = approved_at - interval '2 days', consumed_at = consumed_at - interval '2 days'`,
			`UPDATE outbox.approval_requests SET created_at = created_at - interval '2 days', expires_at = expires_at - interval '2 days', decided_at = decided_at - interval '2 days'`,
			`UPDATE outbox.items SET created_at = created_at - interval '2 hours', claimed_at = CASE WHEN claimed_at IS NOT NULL THEN claimed_at - interval '2 days' ELSE NULL END`)
	}
	evFor := func(pos int64, w string) store.OwnerWordsEvidence {
		return store.OwnerWordsEvidence{
			AshPosition: pos,
			Timestamp:   time.Now().UTC().Truncate(time.Second).Format(time.RFC3339),
			ExactWords:  w,
		}
	}

	// 1. Happy path: draft fails with duplicate_body -> identical re-draft approved once with same pos; 2nd reuse refused!
	dSeed := e.bui34WADraft(t, ashOwnerActor, "B", chatA, bodyA)
	evSeed := evFor(9500, "seed yes")
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dSeed.ID, dSeed.ContentSHA256, ashOwnerActor, evSeed, evSeed.Timestamp); err != nil || !r.OK {
		t.Fatalf("seed approve: %+v %v", r, err)
	}
	cSeed := e.bui34ClaimWA(t)
	if err := e.dispatcher.MarkSent(ctx(t), cSeed.ID, chatA); err != nil {
		t.Fatal(err)
	}

	dFail := e.bui34WADraft(t, ashOwnerActor, "B", chatA, bodyA)
	ev1 := evFor(9501, words)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dFail.ID, dFail.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp); err != nil || !r.OK {
		t.Fatalf("dFail approve: %+v %v", r, err)
	}
	cFail := e.bui34ClaimWA(t)
	if refused, err := e.dispatcher.WhatsAppRefuseDuplicate(ctx(t), cFail.ID); err != nil || !refused {
		t.Fatalf("dFail duplicate refuse: %v %v", refused, err)
	}

	// Negative checks before valid reuse: different chat, different body, different words -> all words_reused!
	dDiffChat := e.bui34WADraft(t, ashOwnerActor, "B", chatB, bodyA)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dDiffChat.ID, dDiffChat.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp); err != nil || r.OK || r.Code != "words_reused" {
		t.Fatalf("diff chat reuse: %+v %v, want words_reused", r, err)
	}
	_, _ = e.mcp.CancelDraft(ctx(t), dDiffChat.ID, ashOwnerActor)

	dDiffBody := e.bui34WADraft(t, ashOwnerActor, "B", chatA, bodyB)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dDiffBody.ID, dDiffBody.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp); err != nil || r.OK || r.Code != "words_reused" {
		t.Fatalf("diff body reuse: %+v %v, want words_reused", r, err)
	}
	_, _ = e.mcp.CancelDraft(ctx(t), dDiffBody.ID, ashOwnerActor)

	dSame := e.bui34WADraft(t, ashOwnerActor, "B", chatA, "  "+strings.ToUpper(bodyA)+" ")
	evDiffWords := evFor(9501, "different words")
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dSame.ID, dSame.ContentSHA256, ashOwnerActor, evDiffWords, evDiffWords.Timestamp); err != nil || r.OK || r.Code != "words_reused" {
		t.Fatalf("diff words reuse: %+v %v, want words_reused", r, err)
	}

	// Valid reuse (folded body matches, same chat, same words, within 60 min) -> ok!
	rReuse, err := e.mcp.ApproveOwnerWords(ctx(t), dSame.ID, dSame.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp)
	if err != nil || !rReuse.OK || rReuse.Code != "ok" {
		t.Fatalf("valid reuse: %+v %v", rReuse, err)
	}
	// MF8: audit detail has ash_pos, words_sha256, reuse_of and NO body/JID/words.
	var detailRaw string
	if err := e.admin.Pool.QueryRow(ctx(t),
		`SELECT detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approved'`, dSame.ID).Scan(&detailRaw); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(words))
	wantSHA := hex.EncodeToString(sum[:])
	for _, want := range []string{`"ash_pos": 9501`, wantSHA, `"reuse_of": "` + dFail.ID + `"`} {
		if !strings.Contains(detailRaw, want) {
			t.Errorf("reuse audit missing %q: %s", want, detailRaw)
		}
	}
	for _, leak := range []string{bodyA, chatA, words} {
		if strings.Contains(detailRaw, leak) {
			t.Errorf("reuse audit leaked %q: %s", leak, detailRaw)
		}
	}

	// Fail dSame with duplicate_body too, then attempt a SECOND reuse at pos 9501 -> MUST be words_reused!
	cSame := e.bui34ClaimWA(t)
	if refused, err := e.dispatcher.WhatsAppRefuseDuplicate(ctx(t), cSame.ID); err != nil || !refused {
		t.Fatalf("dSame duplicate refuse: %v %v", refused, err)
	}
	dSecondReuse := e.bui34WADraft(t, ashOwnerActor, "B", chatA, bodyA)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dSecondReuse.ID, dSecondReuse.ContentSHA256, ashOwnerActor, ev1, ev1.Timestamp); err != nil || r.OK || r.Code != "words_reused" {
		t.Fatalf("second reuse: %+v %v, want words_reused", r, err)
	}
	_, _ = e.mcp.CancelDraft(ctx(t), dSecondReuse.ID, ashOwnerActor)

	// 2. After 60 minutes -> words_reused.
	resetCaps()
	dOld := e.bui34WADraft(t, ashOwnerActor, "B", chatA, bodyA)
	evOld := evFor(9502, words)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dOld.ID, dOld.ContentSHA256, ashOwnerActor, evOld, evOld.Timestamp); err != nil || !r.OK {
		t.Fatalf("dOld approve: %+v %v", r, err)
	}
	cOld := e.bui34ClaimWA(t)
	if err := e.dispatcher.MarkFailed(ctx(t), cOld.ID, "render_failed"); err != nil {
		t.Fatal(err)
	}
	e.replica(t, fmt.Sprintf(`UPDATE outbox.approvals SET approved_at = now() - interval '61 minutes' WHERE draft_id = '%s'::uuid`, dOld.ID))
	dAfter60 := e.bui34WADraft(t, ashOwnerActor, "B", chatA, bodyA)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dAfter60.ID, dAfter60.ContentSHA256, ashOwnerActor, evOld, evOld.Timestamp); err != nil || r.OK || r.Code != "words_reused" {
		t.Fatalf("reuse after 60m: %+v %v, want words_reused", r, err)
	}
	_, _ = e.mcp.CancelDraft(ctx(t), dAfter60.ID, ashOwnerActor)

	// 3. Excluded states: cancelled, expired, approved, sending, sent, unknown -> words_reused.
	for i, stateCase := range []string{"cancelled", "expired", "approved", "sending", "sent", "unknown"} {
		resetCaps()
		pos := int64(9510 + i)
		ev := evFor(pos, words)
		d := e.bui34WADraft(t, ashOwnerActor, "B", chatA, bodyA)
		if r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, ev, ev.Timestamp); err != nil || !r.OK {
			t.Fatalf("%s approve: %+v %v", stateCase, r, err)
		}
		switch stateCase {
		case "cancelled":
			if can, err := e.mcp.CancelDraft(ctx(t), d.ID, ashOwnerActor); err != nil || !can.OK {
				t.Fatalf("cancel: %+v %v", can, err)
			}
		case "expired":
			e.replica(t, fmt.Sprintf(`UPDATE outbox.items SET approved_expires_at = now() - interval '1 minute' WHERE id = '%s'::uuid`, d.ID))
			if _, err := e.dispatcher.ExpireDue(ctx(t)); err != nil {
				t.Fatal(err)
			}
		case "approved":
			// stays approved
		case "sending":
			_ = e.bui34ClaimWA(t)
		case "sent":
			c := e.bui34ClaimWA(t)
			if err := e.dispatcher.MarkSent(ctx(t), c.ID, chatA); err != nil {
				t.Fatal(err)
			}
		case "unknown":
			c := e.bui34ClaimWA(t)
			if err := e.dispatcher.MarkUnknown(ctx(t), c.ID, "timeout"); err != nil {
				t.Fatal(err)
			}
		}
		dRetry := e.bui34WADraft(t, ashOwnerActor, "B", chatA, bodyA)
		if r, err := e.mcp.ApproveOwnerWords(ctx(t), dRetry.ID, dRetry.ContentSHA256, ashOwnerActor, ev, ev.Timestamp); err != nil || r.OK || r.Code != "words_reused" {
			t.Errorf("state %s reuse: %+v %v, want words_reused", stateCase, r, err)
		}
		_, _ = e.mcp.CancelDraft(ctx(t), dRetry.ID, ashOwnerActor)
		// Move approved/sending out of claim queue for next loop iteration.
		e.replica(t, fmt.Sprintf(`UPDATE outbox.items SET state = 'cancelled' WHERE id = '%s'::uuid AND state IN ('approved', 'sending')`, d.ID))
	}

	// 4. Non-allow-listed failed codes -> words_reused.
	for i, badCode := range []string{"send_failed", "not_connected", "not_on_whatsapp", "invalid_recipient", "provider_refused", "provider_error"} {
		resetCaps()
		pos := int64(9530 + i)
		ev := evFor(pos, words)
		d := e.bui34WADraft(t, ashOwnerActor, "B", chatA, bodyA)
		if r, err := e.mcp.ApproveOwnerWords(ctx(t), d.ID, d.ContentSHA256, ashOwnerActor, ev, ev.Timestamp); err != nil || !r.OK {
			t.Fatalf("%s approve: %+v %v", badCode, r, err)
		}
		c := e.bui34ClaimWA(t)
		if err := e.dispatcher.MarkFailed(ctx(t), c.ID, badCode); err != nil {
			t.Fatalf("MarkFailed %s: %v", badCode, err)
		}
		// MarkFailed increments consecutive_errors and trips after 3; re-enable so
		// the next check tests words_reused rather than channel_disabled.
		e.enable(t, "whatsapp")
		dRetry := e.bui34WADraft(t, ashOwnerActor, "B", chatA, bodyA)
		if r, err := e.mcp.ApproveOwnerWords(ctx(t), dRetry.ID, dRetry.ContentSHA256, ashOwnerActor, ev, ev.Timestamp); err != nil || r.OK || r.Code != "words_reused" {
			t.Errorf("failed(%s) reuse: %+v %v, want words_reused", badCode, r, err)
		}
		_, _ = e.mcp.CancelDraft(ctx(t), dRetry.ID, ashOwnerActor)
	}

	// 5. Failed AFTER having entered 'unknown' -> MUST be words_reused even if result_code is in allow-list!
	resetCaps()
	evUnk := evFor(9550, words)
	dUnk := e.bui34WADraft(t, ashOwnerActor, "B", chatA, bodyA)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dUnk.ID, dUnk.ContentSHA256, ashOwnerActor, evUnk, evUnk.Timestamp); err != nil || !r.OK {
		t.Fatalf("dUnk approve: %+v %v", r, err)
	}
	cUnk := e.bui34ClaimWA(t)
	if err := e.dispatcher.MarkUnknown(ctx(t), cUnk.ID, "ack_timeout"); err != nil {
		t.Fatal(err)
	}
	if _, err := e.owner.Pool.Exec(ctx(t), `SELECT outbox.outbox_resolve_unknown($1::uuid, 'failed', 'owner', 'owner_cli')`, cUnk.ID); err != nil {
		t.Fatal(err)
	}
	// Even if result_code were forced to duplicate_body, the send_audit history proves it entered unknown.
	e.replica(t, fmt.Sprintf(`UPDATE outbox.items SET result_code = 'duplicate_body' WHERE id = '%s'::uuid`, dUnk.ID))
	dRetryUnk := e.bui34WADraft(t, ashOwnerActor, "B", chatA, bodyA)
	if r, err := e.mcp.ApproveOwnerWords(ctx(t), dRetryUnk.ID, dRetryUnk.ContentSHA256, ashOwnerActor, evUnk, evUnk.Timestamp); err != nil || r.OK || r.Code != "words_reused" {
		t.Fatalf("failed-after-unknown reuse: %+v %v, want words_reused", r, err)
	}
}

// MF6: concurrent approvals with one ash_position -> exactly one succeeds;
// direct INSERT into outbox.approvals bypassing the function is refused by
// the BEFORE INSERT backstop trigger; old unique index is gone.
func TestBUI34_MF6_ConcurrentApprovalsAndDirectInsertBackstop(t *testing.T) {
	e, _ := bui28Env(t)
	e.enable(t, "whatsapp")

	// Verify index replacement.
	if n := e.count(t, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'outbox' AND c.relname = 'approvals_owner_words_once'`); n != 0 {
		t.Fatalf("approvals_owner_words_once still exists")
	}
	if n := e.count(t, `SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE n.nspname = 'outbox' AND c.relname = 'approvals_owner_words_pos'`); n != 1 {
		t.Fatalf("approvals_owner_words_pos missing")
	}

	// 1. Concurrent approvals racing on the same ash_position -> exactly one succeeds.
	d1 := e.bui34WADraft(t, ashOwnerActor, "B", "15550100821@s.whatsapp.net", "Concurrent draft 1")
	d2 := e.bui34WADraft(t, ashOwnerActor, "B", "15550100822@s.whatsapp.net", "Concurrent draft 2")
	d3 := e.bui34WADraft(t, ashOwnerActor, "B", "15550100823@s.whatsapp.net", "Concurrent draft 3")
	drafts := []store.OutboxDraft{d1, d2, d3}
	ev := nextEvidence(9601)

	mcpPool := testutil.OpenRole(t, "context_mcp", 4)
	var wg sync.WaitGroup
	start := make(chan struct{})
	results := make([]store.OwnerWordsResult, len(drafts))
	errs := make([]error, len(drafts))
	for i, d := range drafts {
		wg.Add(1)
		go func(idx int, dr store.OutboxDraft) {
			defer wg.Done()
			<-start
			results[idx], errs[idx] = mcpPool.ApproveOwnerWords(ctx(t), dr.ID, dr.ContentSHA256, ashOwnerActor, ev, ev.Timestamp)
		}(i, d)
	}
	close(start)
	wg.Wait()

	okCnt, reusedCnt := 0, 0
	for i := range drafts {
		if errs[i] != nil {
			t.Fatalf("goroutine %d err: %v", i, errs[i])
		}
		if results[i].OK {
			okCnt++
		} else if results[i].Code == "words_reused" {
			reusedCnt++
		} else {
			t.Errorf("goroutine %d unexpected result: %+v", i, results[i])
		}
	}
	if okCnt != 1 || reusedCnt != 2 {
		t.Fatalf("concurrent race: ok=%d reused=%d, want 1 and 2 (%+v)", okCnt, reusedCnt, results)
	}

	// 2. Direct INSERT into outbox.approvals bypassing outbox_approve_owner_words -> refused by trigger!
	dDirect := e.bui34WADraft(t, ashOwnerActor, "B", "15550100824@s.whatsapp.net", "Direct bypass draft")
	var reqID string
	seq++
	nh, lh := fmt.Sprintf("%064x", seq+90000), fmt.Sprintf("%063x9", seq+90000)
	if err := e.admin.Pool.QueryRow(ctx(t), `
		INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at, state, decided_at)
		SELECT id, content_sha256, content_sha256, $2, $3, 'R', $4, now() + interval '15 minutes', 'approved', now()
		FROM outbox.items WHERE id = $1::uuid RETURNING id::text
	`, dDirect.ID, nh, lh, ashOwnerActor).Scan(&reqID); err != nil {
		t.Fatal(err)
	}
	owJSON := fmt.Sprintf(`{"ash_position":9601,"timestamp":%q,"exact_words":"forged bypass","words_at":%q}`, ev.Timestamp, ev.Timestamp)
	_, err := e.admin.Pool.Exec(ctx(t), `
		INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref,
		                              evidence_type, auth_method, approval_channel, sign_count, hold_until, owner_words)
		SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, NULL, 'R', 'owner_words', 'ash_chat', 0, now(), $2::jsonb
		FROM outbox.approval_requests r WHERE r.id = $1::uuid
	`, reqID, owJSON)
	if err == nil || !strings.Contains(err.Error(), "words_reused") {
		t.Fatalf("direct bypass INSERT error = %v, want words_reused from trigger", err)
	}
}

// MF7 & MF8: SQL batch approval (2 and 3 drafts, invalid inputs, stale hash,
// class G reaction, replay, different set, r_daily_cap counting N, non-primary bot,
// grants, audit detail, zero orphans, audit chain verify).
func TestBUI34_MF7_MF8_BatchApprovalSQLAndGrants(t *testing.T) {
	e, _ := bui28Env(t)
	e.enable(t, "whatsapp")

	// 1. Grants: context_mcp ONLY, PUBLIC revoked; non-MCP gets 42501; helpers nobody.
	const fnBatch = "outbox.outbox_approve_owner_words_batch(uuid[], text[], text, jsonb, text)"
	for _, role := range loginRoles {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, fnBatch).Scan(&has); err != nil {
			t.Fatal(err)
		}
		if want := role == "context_mcp"; has != want {
			t.Errorf("%s EXECUTE on %s = %v, want %v", role, fnBatch, has, want)
		}
	}
	for _, helper := range []string{"outbox._owner_words_reuse_ok(bigint, uuid, text)", "outbox.approvals_owner_words_pos_guard()"} {
		for _, role := range loginRoles {
			var has bool
			if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, helper).Scan(&has); err != nil {
				t.Fatal(err)
			}
			if has {
				t.Errorf("login role %s has EXECUTE on owner-only helper %s", role, helper)
			}
		}
	}

	const grpJID = "120363000000000077@g.us"
	d1 := e.bui34WADraft(t, ashOwnerActor, "B", grpJID, "Batch SQL one")
	d2 := e.bui34WADraft(t, ashOwnerActor, "B", "15550100831@s.whatsapp.net", "Batch SQL two")
	d3 := e.ashDraft(t, "A", "email_new")
	ev := nextEvidence(9701)

	// Non-MCP role call -> 42501.
	if _, err := e.dispatcher.ApproveOwnerWordsBatch(ctx(t), []store.OwnerWordsBatchItem{{DraftID: d1.ID, ContentSHA256: d1.ContentSHA256}}, ashOwnerActor, ev, ev.Timestamp); err == nil || !strings.Contains(err.Error(), "42501") {
		t.Errorf("context_dispatcher ran batch function: %v", err)
	}
	// Non-primary bot actor -> not_permitted.
	if rows, err := e.mcp.ApproveOwnerWordsBatch(ctx(t), []store.OwnerWordsBatchItem{{DraftID: d1.ID, ContentSHA256: d1.ContentSHA256}}, "grokbot-drafter", ev, ev.Timestamp); err != nil || len(rows) != 1 || rows[0].OK || rows[0].Code != "not_permitted" {
		t.Fatalf("non-primary-bot actor: %+v %v", rows, err)
	}

	// Invalid array shapes: 0, 4, duplicate ids, mismatched lengths.
	var ok bool
	var code string
	for _, tc := range []struct {
		name string
		sql  string
	}{
		{"0 items", `SELECT ok, code FROM outbox.outbox_approve_owner_words_batch(ARRAY[]::uuid[], ARRAY[]::text[], 'primary-bot-drafter', $1::jsonb, $2)`},
		{"4 items", fmt.Sprintf(`SELECT ok, code FROM outbox.outbox_approve_owner_words_batch(ARRAY['%s','%s','%s','00000000-0000-4000-8000-000000000099']::uuid[], ARRAY['%s','%s','%s','%s']::text[], 'primary-bot-drafter', $1::jsonb, $2)`, d1.ID, d2.ID, d3.ID, d1.ContentSHA256, d2.ContentSHA256, d3.ContentSHA256, d1.ContentSHA256)},
		{"mismatched lengths", fmt.Sprintf(`SELECT ok, code FROM outbox.outbox_approve_owner_words_batch(ARRAY['%s','%s']::uuid[], ARRAY['%s']::text[], 'primary-bot-drafter', $1::jsonb, $2)`, d1.ID, d2.ID, d1.ContentSHA256)},
		{"duplicate ids", fmt.Sprintf(`SELECT ok, code FROM outbox.outbox_approve_owner_words_batch(ARRAY['%s','%s']::uuid[], ARRAY['%s','%s']::text[], 'primary-bot-drafter', $1::jsonb, $2)`, d1.ID, d1.ID, d1.ContentSHA256, d1.ContentSHA256)},
	} {
		rawEV, _ := json.Marshal(ev)
		if err := e.mcp.Pool.QueryRow(ctx(t), tc.sql, string(rawEV), ev.Timestamp).Scan(&ok, &code); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if ok || code != "invalid_argument" {
			t.Errorf("%s: got (%v, %q), want (false, invalid_argument)", tc.name, ok, code)
		}
	}

	// Stale hash on 2nd draft -> none approved, fail_index = 2, policy_denied audited with batch_index = 2.
	rows, err := e.mcp.ApproveOwnerWordsBatch(ctx(t), []store.OwnerWordsBatchItem{
		{DraftID: d1.ID, ContentSHA256: d1.ContentSHA256},
		{DraftID: d2.ID, ContentSHA256: strings.Repeat("f", 64)},
	}, ashOwnerActor, ev, ev.Timestamp)
	if err != nil || len(rows) != 1 || rows[0].OK || rows[0].Code != "hash_mismatch" || rows[0].FailIndex != 2 {
		t.Fatalf("stale hash batch: %+v %v", rows, err)
	}
	if e.state(t, d1.ID) != "draft" || e.state(t, d2.ID) != "draft" {
		t.Fatalf("stale hash approved a draft: d1=%s d2=%s", e.state(t, d1.ID), e.state(t, d2.ID))
	}
	if n := e.count(t, `SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'policy_denied' AND (detail->>'batch_index')::int = 2 AND detail->>'code' = 'hash_mismatch'`, d2.ID); n != 1 {
		t.Errorf("policy_denied audit with batch_index=2 count = %d, want 1", n)
	}

	// Batch containing class G reaction -> none approved, fail_index = 2, class_a_only.
	dReact := e.bui34WAReactionDraft(t, ashOwnerActor, "15550100831@s.whatsapp.net")
	rows, err = e.mcp.ApproveOwnerWordsBatch(ctx(t), []store.OwnerWordsBatchItem{
		{DraftID: d1.ID, ContentSHA256: d1.ContentSHA256},
		{DraftID: dReact.ID, ContentSHA256: dReact.ContentSHA256},
	}, ashOwnerActor, ev, ev.Timestamp)
	if err != nil || len(rows) != 1 || rows[0].OK || rows[0].Code != "class_a_only" || rows[0].FailIndex != 2 {
		t.Fatalf("class G batch: %+v %v", rows, err)
	}
	if e.state(t, d1.ID) != "draft" || e.state(t, dReact.ID) != "draft" {
		t.Fatalf("class G batch approved a draft")
	}
	_, _ = e.mcp.CancelDraft(ctx(t), dReact.ID, ashOwnerActor)

	// Approve batch of 2 -> both approved, hold 0, audit detail checked.
	items2 := []store.OwnerWordsBatchItem{
		{DraftID: d1.ID, ContentSHA256: d1.ContentSHA256},
		{DraftID: d2.ID, ContentSHA256: d2.ContentSHA256},
	}
	rows, err = e.mcp.ApproveOwnerWordsBatch(ctx(t), items2, ashOwnerActor, ev, ev.Timestamp)
	if err != nil || len(rows) != 2 || !rows[0].OK || rows[0].Code != "ok" || !rows[1].OK || rows[1].Code != "ok" {
		t.Fatalf("batch 2 approve: %+v %v", rows, err)
	}
	sum := sha256.Sum256([]byte(ev.ExactWords))
	wantWordsSHA := hex.EncodeToString(sum[:])
	for idx, dr := range []store.OutboxDraft{d1, d2} {
		var detRaw string
		if err := e.admin.Pool.QueryRow(ctx(t),
			`SELECT detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approved'`, dr.ID).Scan(&detRaw); err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`"ash_pos": 9701`, wantWordsSHA, `"batch_size": 2`, fmt.Sprintf(`"batch_index": %d`, idx+1), `"hold": 0`} {
			if !strings.Contains(detRaw, want) {
				t.Errorf("batch item %d audit missing %q: %s", idx+1, want, detRaw)
			}
		}
		for _, leak := range []string{"Batch SQL", grpJID, "15550100831", ownerWordsSentinel} {
			if strings.Contains(detRaw, leak) {
				t.Errorf("batch item %d audit leaked %q: %s", idx+1, leak, detRaw)
			}
		}
	}

	// Replay identical set & words -> code = 'replay', NO new approvals!
	replayRows, err := e.mcp.ApproveOwnerWordsBatch(ctx(t), items2, ashOwnerActor, ev, ev.Timestamp)
	if err != nil || len(replayRows) != 2 || !replayRows[0].OK || replayRows[0].Code != "replay" || replayRows[1].Code != "replay" {
		t.Fatalf("batch 2 replay: %+v %v", replayRows, err)
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.approvals WHERE owner_words->>'ash_position' = '9701'`); n != 2 {
		t.Fatalf("approvals count after replay = %d, want 2", n)
	}

	// Replay with different words -> words_reused (Q10).
	evBadWords := store.OwnerWordsEvidence{AshPosition: 9701, Timestamp: ev.Timestamp, ExactWords: "different words"}
	if badRep, err := e.mcp.ApproveOwnerWordsBatch(ctx(t), items2, ashOwnerActor, evBadWords, ev.Timestamp); err != nil || len(badRep) != 1 || badRep[0].OK {
		t.Fatalf("replay with diff words should fail: %+v %v", badRep, err)
	}

	// Different set with same position -> words_reused.
	if diffSet, err := e.mcp.ApproveOwnerWordsBatch(ctx(t), []store.OwnerWordsBatchItem{
		{DraftID: d3.ID, ContentSHA256: d3.ContentSHA256},
	}, ashOwnerActor, ev, ev.Timestamp); err != nil || len(diffSet) != 1 || diffSet[0].OK || diffSet[0].Code != "words_reused" {
		t.Fatalf("different set same pos: %+v %v, want words_reused", diffSet, err)
	}

	// r_daily_cap (5) counts all N drafts: 2 already approved today; a batch of 3 fits (2+3=5),
	// wait: test overflow first (e.g. 2 used + 2 = 4, then batch of 2 -> 4+2=6 > 5 -> r_daily_cap, none approved!).
	d4 := e.bui34WADraft(t, ashOwnerActor, "B", "15550100832@s.whatsapp.net", "Batch cap 4")
	d5 := e.bui34WADraft(t, ashOwnerActor, "B", "15550100833@s.whatsapp.net", "Batch cap 5")
	d6 := e.bui34WADraft(t, ashOwnerActor, "B", "15550100834@s.whatsapp.net", "Batch cap 6")
	// Approve d3 + d4 (now 4 used today).
	ev2 := nextEvidence(9702)
	if r, err := e.mcp.ApproveOwnerWordsBatch(ctx(t), []store.OwnerWordsBatchItem{
		{DraftID: d3.ID, ContentSHA256: d3.ContentSHA256},
		{DraftID: d4.ID, ContentSHA256: d4.ContentSHA256},
	}, ashOwnerActor, ev2, ev2.Timestamp); err != nil || len(r) != 2 || !r[0].OK {
		t.Fatalf("batch 2 (total 4): %+v %v", r, err)
	}
	// Batch of 2 (d5 + d6) -> 4 + 2 = 6 > 5 -> r_daily_cap, NONE approved!
	ev3 := nextEvidence(9703)
	capRows, err := e.mcp.ApproveOwnerWordsBatch(ctx(t), []store.OwnerWordsBatchItem{
		{DraftID: d5.ID, ContentSHA256: d5.ContentSHA256},
		{DraftID: d6.ID, ContentSHA256: d6.ContentSHA256},
	}, ashOwnerActor, ev3, ev3.Timestamp)
	if err != nil || len(capRows) != 1 || capRows[0].OK || capRows[0].Code != "r_daily_cap" || capRows[0].FailIndex != 2 {
		t.Fatalf("r_daily_cap batch: %+v %v, want r_daily_cap fail_index=2", capRows, err)
	}
	if e.state(t, d5.ID) != "draft" || e.state(t, d6.ID) != "draft" {
		t.Fatalf("r_daily_cap batch approved a draft: d5=%s d6=%s", e.state(t, d5.ID), e.state(t, d6.ID))
	}

	// Reset cap & verify a batch of 3 succeeds!
	e.replica(t,
		`UPDATE outbox.approvals SET approved_at = approved_at - interval '2 days'`,
		`UPDATE outbox.approval_requests SET created_at = created_at - interval '2 days', expires_at = expires_at - interval '2 days', decided_at = decided_at - interval '2 days'`)
	d7 := e.bui34WADraft(t, ashOwnerActor, "B", "15550100835@s.whatsapp.net", "Batch 3 item 3")
	ev4 := nextEvidence(9704)
	rows3, err := e.mcp.ApproveOwnerWordsBatch(ctx(t), []store.OwnerWordsBatchItem{
		{DraftID: d5.ID, ContentSHA256: d5.ContentSHA256},
		{DraftID: d6.ID, ContentSHA256: d6.ContentSHA256},
		{DraftID: d7.ID, ContentSHA256: d7.ContentSHA256},
	}, ashOwnerActor, ev4, ev4.Timestamp)
	if err != nil || len(rows3) != 3 || !rows3[0].OK || !rows3[1].OK || !rows3[2].OK {
		t.Fatalf("batch 3 approve: %+v %v", rows3, err)
	}

	// Zero orphans and intact audit chain.
	orph, err := e.retention.ApprovalOrphans(ctx(t))
	if err != nil {
		t.Fatal(err)
	}
	for k, n := range orph {
		if n != 0 {
			t.Errorf("orphan %s = %d", k, n)
		}
	}
	ver, err := e.retention.AuditVerify(ctx(t), nil)
	if err != nil || !ver.OK {
		t.Fatalf("audit verify: %+v %v", ver, err)
	}
}
