package bridge

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"

	"github.com/example-org/ai-context-layer/internal/store"
)

// BUI-28 r11b (Security Reviewer ruling (b) on SA-RPT-127, migration 062), end to end with the fake
// client: a note to the owner's own chat drafted by primary-bot-drafter, approved through
// owner words, is claimed and sent (phone and LID form). A self row approved any other way
// is cancelled at claim and the fake client is never called.

const r11bAsh = "primary-bot-drafter"

func r11bEnvW(t *testing.T) *wenv {
	t.Helper()
	e := newWEnv(t)
	e.d.SetSelfLID(types.JID{User: ownLIDUser, Server: types.HiddenUserServer})
	for _, u := range []string{"15550100999", ownLIDUser} {
		if _, err := e.disp.RecordSelf(bg(), u); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.own.RGateSet(bg(), true, "test fixture r11b, not an owner acceptance", "owner_cli"); err != nil {
		t.Fatal(err)
	}
	e.enable()
	return e
}

func (e *wenv) r11bAshDraft(chat string) store.OutboxDraft {
	e.t.Helper()
	e.n++
	hk := "whatsapp_jid"
	if strings.HasSuffix(chat, "@lid") {
		hk = "whatsapp_lid"
	}
	tb, _ := json.Marshal(map[string]any{"chat_jid": chat, "handle_kind": hk, "handle": chat, "is_group": false})
	pb, _ := json.Marshal(map[string]any{"text": fmt.Sprintf("FAKE-R11B-NOTE-%d reminder to self", e.n)})
	d, err := e.mcp.CreateDraft(bg(), r11bAsh, fmt.Sprintf("r11b-%d", e.n), "whatsapp", "message", "B", tb, pb, nil)
	if err != nil {
		e.t.Fatalf("primary-bot draft to %s: %v", chat, err)
	}
	if ok, err := e.mcp.SetDraftWarnings(bg(), d.ID, r11bAsh, []string{"recipient_not_known"}); err != nil || !ok {
		e.t.Fatalf("warnings: %v %v", ok, err)
	}
	return d
}

func (e *wenv) r11bPastHold(id string) {
	e.t.Helper()
	e.replicaExec(`UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE draft_id = '` + id + `'::uuid`)
}

// replicaExec runs test setup with triggers bypassed (superuser), as the outboxfit helper does.
func (e *wenv) replicaExec(stmts ...string) {
	e.t.Helper()
	tx, err := e.adm.Pool.Begin(bg())
	if err != nil {
		e.t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(bg()) }()
	for _, q := range append([]string{`SET LOCAL session_replication_role = replica`}, stmts...) {
		if _, err := tx.Exec(bg(), q); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := tx.Commit(bg()); err != nil {
		e.t.Fatal(err)
	}
}

func TestBUI28R11b_OwnerWordsNoteToSelfIsSentEndToEnd(t *testing.T) {
	for i, chat := range []string{selfJIDStr, ownLIDUser + "@lid"} {
		t.Run(chat, func(t *testing.T) {
			e := r11bEnvW(t)
			d := e.r11bAshDraft(chat)
			w, rec, err := e.mcp.DraftWarnings(bg(), d.ID, r11bAsh)
			if err != nil || !rec || len(w) == 0 || w[0] != "owner_self" {
				t.Fatalf("warnings %v %v %v, want owner_self first", w, rec, err)
			}
			nowTS := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
			r, err := e.mcp.ApproveOwnerWords(bg(), d.ID, d.ContentSHA256, r11bAsh, store.OwnerWordsEvidence{
				AshPosition: int64(6500 + i), Timestamp: nowTS,
				ExactWords: "yes send that note to myself"}, nowTS)
			if err != nil || !r.OK {
				t.Fatalf("owner words: %+v %v", r, err)
			}
			// Under BUI-33 / 067 owner_words has zero hold, so RunOnce claims and sends immediately.
			e.d.ID = func() string { return fmt.Sprintf("3EB0R11BSELF%08d", i) }
			e.dispatchOK()
			if e.fake.sendCount() != 1 {
				t.Fatalf("sends %d, want 1", e.fake.sendCount())
			}
			if got := e.row(d.ID); got.state != "sent" || got.chat != chat {
				t.Fatalf("row %+v", got)
			}
			// The echo lands and links like any other own send: one raw row, one document.
			id, text := e.lastSend()
			if id != fmt.Sprintf("3EB0R11BSELF%08d", i) || !strings.HasPrefix(text, "FAKE-R11B-NOTE-") {
				t.Fatalf("sent %q %q", id, text)
			}
			if !e.echo(chat, id, text) {
				t.Fatal("echo not acked")
			}
			e.assertOneEverything(d.ID)
		})
	}
}

// A self row approved on any other path never reaches the client: the claim cancels it.
func TestBUI28R11b_SelfRowNotOwnerWordsNeverSent(t *testing.T) {
	e := r11bEnvW(t)
	for _, tc := range []struct{ by, path string }{
		{"card_tap", "owner_card"}, {"owner_passkey", "owner_passkey"}, {"owner-approver", "owner_token"}, {"dispatcher", "owner_selfchat"},
	} {
		d := e.r11bAshDraft(selfJIDStr)
		e.replicaExec(`UPDATE outbox.items SET state = 'approved', approved_by = '` + tc.by + `', approval_path = '` + tc.path + `',
				approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = '` + d.ID + `'::uuid`)
		res, err := e.d.RunOnce(bg())
		if err != nil || res.Code != "recipient_is_self" {
			t.Fatalf("%s: %+v %v, want recipient_is_self", tc.path, res, err)
		}
		if got := e.row(d.ID); got.state != "cancelled" || got.result != "recipient_is_self" {
			t.Fatalf("%s row %+v", tc.path, got)
		}
	}
	if e.fake.sendCount() != 0 {
		t.Fatalf("sends %d, want 0", e.fake.sendCount())
	}
}
