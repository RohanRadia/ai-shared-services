package outboxfit

import (
	"encoding/json"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// MS-05 (migration 032): the database side of owner approval over the self-chat.
// Fake +15550100xxx numbers and example.invalid only; nothing sends.

const (
	ownPhone = "15550100999"
	ownLID   = "198765432100999"
)

func (e *env) recordSelf(t *testing.T) {
	t.Helper()
	for _, u := range []string{ownPhone, ownLID} {
		if _, err := e.dispatcher.RecordSelf(ctx(t), u); err != nil {
			t.Fatalf("record self: %v", err)
		}
	}
}

func (e *env) waDraft(t *testing.T, chat, class, text string) (store.OutboxDraft, error) {
	t.Helper()
	seq++
	tg, _ := json.Marshal(map[string]any{"chat_jid": chat, "handle_kind": "whatsapp_jid", "handle": chat, "is_group": false})
	pl, _ := json.Marshal(map[string]any{"text": text})
	return e.mcp.CreateDraft(ctx(t), "grokbot-drafter", "ms05-"+time.Now().Format("150405.000000")+"-"+string(rune('a'+seq%26))+strings.Repeat("x", seq%7), "whatsapp", "message", class, tg, pl, nil)
}

// AC3: the server refuses any draft whose recipient is the owner's own JID, in the
// phone form, the LID form and with a device suffix; other recipients are fine.
func TestMS05_AC3_DraftToTheOwnersOwnChatIsRefused(t *testing.T) {
	e := setup(t)
	testutil.GrantSelfChatForTest(t, e.admin) // 046 revoked it; the SQL evidence checks stay covered
	e.enable(t, "whatsapp")
	// A draft created before the owner's JID was recorded cannot be approved in the
	// chat afterwards (recipient_is_self); a NO is still allowed.
	early, err := e.waDraft(t, ownPhone+"@s.whatsapp.net", "B", "FAKE-EARLY-DRAFT")
	if err != nil {
		t.Fatal(err)
	}
	early2, err := e.waDraft(t, ownLID+"@lid", "B", "FAKE-EARLY-DRAFT-TWO")
	if err != nil {
		t.Fatal(err)
	}
	e.recordSelf(t)
	if p, _ := e.dispatcher.PreviewPending(ctx(t), 10); len(p) != 0 {
		t.Fatalf("a preview was offered for a draft to the owner: %+v", p)
	}
	if r, err := e.dispatcher.ApproveSelfChat(ctx(t), early.ID, early.ContentSHA256, e.evidence(t, early, "YES")); err != nil || r.OK || r.Code != "recipient_is_self" {
		t.Fatalf("approve a draft to the owner: %+v %v", r, err)
	}
	if r, err := e.dispatcher.RejectSelfChat(ctx(t), early2.ID, early2.ContentSHA256, e.evidence(t, early2, "NO")); err != nil || !r.OK {
		t.Fatalf("reject: %+v %v", r, err)
	}
	for _, chat := range []string{
		ownPhone + "@s.whatsapp.net", ownPhone + ":17@s.whatsapp.net", ownLID + "@lid", "+" + ownPhone,
	} {
		_, err := e.waDraft(t, chat, "B", "FAKE-SELF-LOOP-BODY")
		if code(err) != "policy_blocked" {
			t.Errorf("draft to own chat %q: err %v, want policy_blocked", chat, err)
		}
	}
	if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE kind <> 'approval_preview'`); n != 2 {
		t.Fatalf("%d rows exist, want only the two early drafts", n)
	}
	if _, err := e.waDraft(t, "15550100123@s.whatsapp.net", "B", "FAKE-OTHER-BODY"); err != nil {
		t.Fatalf("a draft to someone else was refused: %v", err)
	}
	// The record is append-only and writable only through the dispatcher's function.
	if _, err := e.mcp.Pool.Exec(ctx(t), `SELECT outbox.outbox_record_self('15550100555')`); err == nil {
		t.Fatal("context_mcp recorded an owner identity")
	}
	if _, err := e.admin.Pool.Exec(ctx(t), `DELETE FROM outbox.owner_self`); err == nil {
		t.Fatal("owner_self rows can be deleted")
	}
	if _, err := e.dispatcher.RecordSelf(ctx(t), "not-digits"); err == nil {
		t.Fatal("a malformed user part was recorded")
	}
}

// AC6: class B, E and G are approvable only in the self-chat. The token path refuses
// them for the owner-approver too; the self-chat path approves them.
func TestMS05_AC6_ClassBAndAboveApproveOnlyInTheSelfChat(t *testing.T) {
	e := setup(t)
	testutil.GrantSelfChatForTest(t, e.admin) // 046 revoked it; the SQL evidence checks stay covered
	e.enable(t, "whatsapp")
	e.enable(t, "email")
	for _, class := range []string{"B", "E", "G"} {
		d := e.draft(t, "grokbot-drafter", "whatsapp", "message", class)
		r, err := testutil.ApproveTokenForTest(t, e.mcp, d.ID, d.ContentSHA256, "owner-approver")
		if err != nil || r.OK || r.Code != "owner_approval_required" {
			t.Fatalf("class %s on the token path: %+v %v", class, r, err)
		}
		if st := e.state(t, d.ID); st != "draft" {
			t.Fatalf("class %s moved to %s", class, st)
		}
		r, err = e.dispatcher.ApproveSelfChat(ctx(t), d.ID, d.ContentSHA256, e.evidence(t, d, "YES"))
		if err != nil || !r.OK || r.State != "approved" {
			t.Fatalf("class %s in the self-chat: %+v %v", class, r, err)
		}
		var path string
		_ = e.admin.Pool.QueryRow(ctx(t), `SELECT approval_path FROM outbox.items WHERE id = $1::uuid`, d.ID).Scan(&path)
		if path != "owner_selfchat" {
			t.Fatalf("approval_path %q", path)
		}
		// AC5: the audit row says the path.
		var detail string
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT detail::text FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approved'`, d.ID).Scan(&detail); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(detail, `"path": "owner_selfchat"`) || !strings.Contains(detail, `"via": "selfchat"`) {
			t.Fatalf("audit detail %s", detail)
		}
	}
}

// AC7: the approvable body is 4,000 characters; a longer draft is refused for chat
// approval (no preview is listed or created, and a YES is refused), and exactly
// 4,000 is fine.
func TestMS05_AC7_BodyLimitForChatApproval(t *testing.T) {
	e := setup(t)
	testutil.GrantSelfChatForTest(t, e.admin) // 046 revoked it; the SQL evidence checks stay covered
	e.enable(t, "whatsapp")
	e.recordSelf(t)
	ok4000, err := e.waDraft(t, "15550100111@s.whatsapp.net", "B", strings.Repeat("a", 4000))
	if err != nil {
		t.Fatal(err)
	}
	long, err := e.waDraft(t, "15550100222@s.whatsapp.net", "B", strings.Repeat("é", 4001)) // characters, not bytes
	if err != nil {
		t.Fatal(err)
	}
	pend, err := e.dispatcher.PreviewPending(ctx(t), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(pend) != 1 || pend[0].ID != ok4000.ID {
		t.Fatalf("pending %+v: only the 4,000-character draft is listed", pend)
	}
	if r, err := e.dispatcher.PreviewCreate(ctx(t), long.ID, "3EB0LONGPREVIEW0001", long.ContentSHA256, ownPhone+"@s.whatsapp.net"); err != nil || r.OK || r.Code != "body_too_long" {
		t.Fatalf("preview of a long draft: %+v %v", r, err)
	}
	// Even with a preview row forced in, the SQL refuses the YES.
	ev := e.evidence(t, long, "YES")
	if r, err := e.dispatcher.ApproveSelfChat(ctx(t), long.ID, long.ContentSHA256, ev); err != nil || r.OK || r.Code != "body_too_long" {
		t.Fatalf("approve a long draft: %+v %v", r, err)
	}
	if r, err := e.dispatcher.ApproveSelfChat(ctx(t), ok4000.ID, ok4000.ContentSHA256, e.evidence(t, ok4000, "YES")); err != nil || !r.OK {
		t.Fatalf("approve 4,000 characters: %+v %v", r, err)
	}
}

// The preview rows: write-ahead, bound to one draft with the hash shown, one live at
// a time, a bounded number of tries, never created for a disabled channel.
func TestMS05_PreviewRowsAreBoundAndBounded(t *testing.T) {
	e := setup(t)
	self := ownPhone + "@s.whatsapp.net"
	d, err := e.waDraft(t, "15550100111@s.whatsapp.net", "B", "FAKE-PREVIEW-SUBJECT-BODY")
	if err != nil {
		t.Fatal(err)
	}
	// Disabled by default: nothing is created.
	e.recordSelf(t)
	if r, _ := e.dispatcher.PreviewCreate(ctx(t), d.ID, "3EB0PREVIEWROW00001", d.ContentSHA256, self); r.OK || r.Code != "channel_disabled" {
		t.Fatalf("preview on a disabled channel: %+v", r)
	}
	if p, _ := e.dispatcher.PreviewPending(ctx(t), 5); len(p) != 1 {
		t.Fatalf("pending %d", len(p))
	}
	e.enable(t, "whatsapp")
	// A wrong shown hash, a chat that is not the owner's, a bad id.
	if r, _ := e.dispatcher.PreviewCreate(ctx(t), d.ID, "3EB0PREVIEWROW00001", strings.Repeat("0", 64), self); r.OK || r.Code != "hash_mismatch" {
		t.Fatalf("wrong hash: %+v", r)
	}
	if r, _ := e.dispatcher.PreviewCreate(ctx(t), d.ID, "3EB0PREVIEWROW00001", d.ContentSHA256, "15550100111@s.whatsapp.net"); r.OK || r.Code != "not_self_chat" {
		t.Fatalf("preview to somebody else's chat: %+v", r)
	}
	if _, err := e.dispatcher.PreviewCreate(ctx(t), d.ID, "x", d.ContentSHA256, self); err == nil {
		t.Fatal("a short provider id was accepted")
	}
	r, err := e.dispatcher.PreviewCreate(ctx(t), d.ID, "3EB0PREVIEWROW00001", d.ContentSHA256, self)
	if err != nil || !r.OK || r.Row.ProviderID != "3EB0PREVIEWROW00001" {
		t.Fatalf("create: %+v %v", r, err)
	}
	// Found by lookup with the hash it showed; the draft is no longer pending.
	ref, found, err := e.dispatcher.PreviewLookup(ctx(t), "3EB0PREVIEWROW00001")
	if err != nil || !found || ref.DraftID != d.ID || ref.ShownHash != d.ContentSHA256 || ref.DraftState != "draft" {
		t.Fatalf("lookup %+v %v %v", ref, found, err)
	}
	if p, _ := e.dispatcher.PreviewPending(ctx(t), 5); len(p) != 0 {
		t.Fatalf("a draft with a live preview is still pending")
	}
	if r, _ := e.dispatcher.PreviewCreate(ctx(t), d.ID, "3EB0PREVIEWROW00002", d.ContentSHA256, self); r.OK || r.Code != "preview_exists" {
		t.Fatalf("second live preview: %+v", r)
	}
	// Created, audited as the dispatcher, with no body, address or number in it.
	var detail, actor string
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT detail::text, actor_class FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'created'`, r.Row.ID).Scan(&detail, &actor); err != nil {
		t.Fatal(err)
	}
	if actor != "dispatcher" || strings.Contains(detail, "FAKE-PREVIEW") || strings.Contains(detail, "4477009") {
		t.Fatalf("audit %s %s", actor, detail)
	}
	// A cancelled preview (send refused locally) frees the next try; three is the limit.
	if ok, _ := e.dispatcher.PreviewCancel(ctx(t), r.Row.ID); !ok {
		t.Fatal("cancel the live one")
	}
	for _, id := range []string{"3EB0PREVIEWROW00003", "3EB0PREVIEWROW00004"} {
		row := mustRow(t, e, d, id, self)
		if p, _ := e.dispatcher.PreviewPending(ctx(t), 5); id == "3EB0PREVIEWROW00003" && len(p) != 0 {
			t.Fatal("pending while a preview is live")
		}
		if ok, err := e.dispatcher.PreviewCancel(ctx(t), row.ID); err != nil || !ok {
			t.Fatalf("cancel: %v %v", ok, err)
		}
	}
	if r, _ := e.dispatcher.PreviewCreate(ctx(t), d.ID, "3EB0PREVIEWROW00009", d.ContentSHA256, self); r.OK || r.Code != "preview_limit" {
		t.Fatalf("fourth preview: %+v", r)
	}
	if p, _ := e.dispatcher.PreviewPending(ctx(t), 5); len(p) != 0 {
		t.Fatal("a draft at its preview limit is still pending")
	}
	// A preview is never a candidate for the dispatcher's customer claim.
	if _, err := e.dispatcher.PreviewCancel(ctx(t), d.ID); err != nil {
		t.Fatal(err)
	}
	if st := e.state(t, d.ID); st != "draft" {
		t.Fatalf("PreviewCancel acted on a real draft: %s", st)
	}
	// Other roles cannot reach any of it.
	for _, q := range []string{
		`SELECT * FROM outbox.outbox_preview_pending(3)`,
		`SELECT outbox.outbox_preview_cancel('00000000-0000-4000-8000-000000000001')`,
		`SELECT * FROM outbox.outbox_preview_lookup('x')`,
	} {
		for name, s := range map[string]*store.Store{"mcp": e.mcp, "writer": e.writer, "processor": e.processor, "retention": e.retention} {
			if _, err := s.Pool.Exec(ctx(t), q); err == nil {
				t.Errorf("%s can run %s", name, q)
			}
		}
	}
}

func mustRow(t *testing.T, e *env, d store.OutboxDraft, id, self string) store.PreviewRow {
	t.Helper()
	r, err := e.dispatcher.PreviewCreate(ctx(t), d.ID, id, d.ContentSHA256, self)
	if err != nil || !r.OK {
		t.Fatalf("create %s: %+v %v", id, r, err)
	}
	return r.Row
}

// An acknowledgement row is the same kind but can never be the quoted preview of an
// approval: it has no preview_for, so the lookup does not find it and the SQL check
// returns preview_not_found.
func TestMS05_AnAcknowledgementIsNeverAPreview(t *testing.T) {
	e := setup(t)
	testutil.GrantSelfChatForTest(t, e.admin) // 046 revoked it; the SQL evidence checks stay covered
	e.enable(t, "whatsapp")
	e.recordSelf(t)
	self := ownPhone + "@s.whatsapp.net"
	d, err := e.waDraft(t, "15550100111@s.whatsapp.net", "B", "FAKE-ACK-BODY")
	if err != nil {
		t.Fatal(err)
	}
	row, ok, err := e.dispatcher.AckCreate(ctx(t), d.ID, "3EB0ACKROWID000001", self)
	if err != nil || !ok {
		t.Fatalf("ack create %v %v", ok, err)
	}
	if _, found, _ := e.dispatcher.PreviewLookup(ctx(t), row.ProviderID); found {
		t.Fatal("an acknowledgement was found as a preview")
	}
	ev := e.evidence(t, d, "YES")
	ev.QuotedPreviewID = row.ProviderID
	if r, err := e.dispatcher.ApproveSelfChat(ctx(t), d.ID, d.ContentSHA256, ev); err != nil || r.OK || r.Code != "preview_not_found" {
		t.Fatalf("approve quoting an acknowledgement: %+v %v", r, err)
	}
	// Disabled channel: no acknowledgement row at all.
	if _, err := e.owner.ControlDisable(ctx(t), "whatsapp", "owner_cli", "test"); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := e.dispatcher.AckCreate(ctx(t), d.ID, "3EB0ACKROWID000002", self); ok {
		t.Fatal("an acknowledgement row was created while the channel is disabled")
	}
}

// The retention job's read: ids, the decision and times, nothing else.
func TestMS05_EvidenceListHasNoContent(t *testing.T) {
	e := setup(t)
	testutil.GrantSelfChatForTest(t, e.admin) // 046 revoked it; the SQL evidence checks stay covered
	e.enable(t, "whatsapp")
	d := e.draft(t, "grokbot-drafter", "whatsapp", "message", "B")
	ev := e.evidence(t, d, "YES")
	if r, err := e.dispatcher.ApproveSelfChat(ctx(t), d.ID, d.ContentSHA256, ev); err != nil || !r.OK {
		t.Fatalf("approve %+v %v", r, err)
	}
	rows, err := e.retention.SelfChatEvidenceList(ctx(t), 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("list %+v %v", rows, err)
	}
	if rows[0].RawItemID != ev.EvidenceRawItemID || rows[0].PreviewID != ev.QuotedPreviewID || rows[0].DraftID != d.ID || rows[0].Decision != "YES" {
		t.Fatalf("row %+v", rows[0])
	}
	if _, err := e.dispatcher.SelfChatEvidenceList(ctx(t), 10); err == nil {
		t.Fatal("the dispatcher can read the evidence list")
	}
}
