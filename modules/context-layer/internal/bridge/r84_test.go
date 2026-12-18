package bridge

import (
	"context"
	"errors"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/testwindow"
	"github.com/example-org/ai-context-layer/internal/wadispatch"
)

// Round 84 (migration 046): the WhatsApp dispatcher asks the test-window allowlist itself, after
// the claim and before any presence, typing or SendMessage call. The database window is off here
// (the test reset), so these tests model a claim that let a row through and check that the Go
// layer alone refuses it with no provider call.

const r84LID = "10000000000000@lid"

type windowDB struct {
	*store.Store
	enforced    bool
	enforcedErr error
	has         func(kind, value string) (bool, error)
}

func (w windowDB) TestWindowEnforced(context.Context) (bool, error) { return w.enforced, w.enforcedErr }
func (w windowDB) TestAllowlistHas(_ context.Context, kind, value string) (bool, error) {
	if w.has == nil {
		return false, nil
	}
	return w.has(kind, value)
}

func onlyLID(kind, value string) (bool, error) { return kind == "whatsapp_lid" && value == r84LID, nil }

func TestR84_GoSideAllowlistRefusesBeforeAnyWhatsAppCall(t *testing.T) {
	for name, db := range map[string]func(*store.Store) windowDB{
		"not on the list": func(s *store.Store) windowDB { return windowDB{Store: s, enforced: true, has: onlyLID} },
		"lookup error": func(s *store.Store) windowDB {
			return windowDB{Store: s, enforced: true, has: func(string, string) (bool, error) { return true, errors.New("db down") }}
		},
		"window state unreadable": func(s *store.Store) windowDB {
			return windowDB{Store: s, enforcedErr: errors.New("db down"), has: onlyLID}
		},
	} {
		t.Run(name, func(t *testing.T) {
			e := newWEnv(t)
			e.enable()
			e.d.DB = db(e.disp)
			d := e.approvedA(customerChat, "FAKE-WA-BODY r84")
			r, err := e.d.RunOnce(bg())
			if err != nil || r.Code != wadispatch.CodeFailed {
				t.Fatalf("%+v %v", r, err)
			}
			if row := e.row(d.ID); row.state != "failed" || row.result != testwindow.CodeNotAllowlisted {
				t.Fatalf("row %+v", row)
			}
			if e.fake.sendCount() != 0 || e.fake.order() != "" {
				t.Fatalf("provider calls: %q", e.fake.order())
			}
		})
	}
}

// The LID passes only as a LID; the same digits as a phone JID, or a group, are refused even when
// the lookup would say yes.
func TestR84_GoSideAllowlistIsExactForWhatsApp(t *testing.T) {
	e := newWEnv(t)
	e.enable()
	e.d.DB = windowDB{Store: e.disp, enforced: true, has: onlyLID}
	d := e.draft("message", "A", map[string]any{"chat_jid": r84LID, "handle_kind": "whatsapp_lid", "handle": r84LID, "is_group": false},
		map[string]any{"text": "Test from the owner's assistant, please ignore"})
	if r, err := testutil.ApproveTokenForTest(t, e.mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
		t.Fatalf("approve %+v %v", r, err)
	}
	if r, err := e.d.RunOnce(bg()); err != nil || r.Code != wadispatch.CodeSent || e.fake.sendCount() != 1 {
		t.Fatalf("LID send: %+v %v sends %d", r, err, e.fake.sendCount())
	}
	jid := e.approvedA("10000000000000@s.whatsapp.net", "FAKE-WA-BODY jid form")
	if r, _ := e.d.RunOnce(bg()); r.Code != wadispatch.CodeFailed || e.row(jid.ID).result != testwindow.CodeNotAllowlisted {
		t.Fatalf("JID form: %+v", r)
	}
	e.d.DB = windowDB{Store: e.disp, enforced: true, has: func(string, string) (bool, error) { return true, nil }}
	g := e.draft("message", "B", map[string]any{"chat_jid": "120363000000000001@g.us", "is_group": true}, map[string]any{"text": "FAKE group"})
	e.forceApprove(g.ID)
	if r, _ := e.d.RunOnce(bg()); r.Code != wadispatch.CodeFailed || e.row(g.ID).result != testwindow.CodeNotAllowlisted {
		t.Fatalf("group: %+v", r)
	}
	if e.fake.sendCount() != 1 {
		t.Fatalf("sends %d, want only the LID one", e.fake.sendCount())
	}
}

// The owner's own chat is never allowlisted: while the window is enforced no approval preview
// (or acknowledgement) is sent to it.
func TestR84_NoSelfChatPreviewWhileTheWindowIsEnforced(t *testing.T) {
	e := selfEnv(t)
	e.d.DB = windowDB{Store: e.disp, enforced: true, has: func(string, string) (bool, error) { return true, nil }}
	e.classB("FAKE-WA-BODY preview r84")
	r := e.previewOnce()
	if r.Sent != 0 || e.fake.sendCount() != 0 {
		t.Fatalf("preview sent while enforced: %+v sends %d", r, e.fake.sendCount())
	}
}
