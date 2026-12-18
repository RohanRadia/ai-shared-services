package wadispatch

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/types"

	"github.com/example-org/ai-context-layer/internal/store"
)

func claimRow(class, kind string, target, body map[string]any) store.OutboxClaimRow {
	tb, _ := json.Marshal(target)
	pb, _ := json.Marshal(body)
	return store.OutboxClaimRow{Code: "ok", ID: "id", Kind: kind, RiskClass: class, Target: tb, Payload: pb}
}

func code(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func TestParseRefusesWhatIsNotASendableRow(t *testing.T) {
	d := &Dispatcher{}
	self, _ := types.ParseJID("15550100999@s.whatsapp.net")
	d.Attach(nil, self)
	dm := map[string]any{"chat_jid": "15550100123@s.whatsapp.net"}
	ok := map[string]any{"text": "a fake message for the parser test"}
	cases := []struct {
		name string
		row  store.OutboxClaimRow
		want string
	}{
		{"class_c", claimRow("C", "message", dm, ok), "policy_blocked"},
		{"class_f", claimRow("F", "message", dm, ok), "policy_blocked"},
		{"edit_kind", claimRow("B", "edit", dm, ok), "policy_blocked"},
		{"email_kind", claimRow("A", "email_new", dm, ok), "policy_blocked"},
		{"self_chat", claimRow("B", "message", map[string]any{"chat_jid": "15550100999@s.whatsapp.net"}, ok), "policy_blocked"},
		{"status", claimRow("B", "message", map[string]any{"chat_jid": "status@broadcast"}, ok), "invalid_recipient"},
		{"device_jid", claimRow("B", "message", map[string]any{"chat_jid": "15550100123:5@s.whatsapp.net"}, ok), "invalid_recipient"},
		{"group_flag_on_dm", claimRow("B", "message", map[string]any{"chat_jid": "15550100123@s.whatsapp.net", "is_group": true}, ok), "invalid_recipient"},
		{"dm_flag_on_group", claimRow("B", "message", map[string]any{"chat_jid": "1203630000000@g.us"}, ok), "invalid_recipient"},
		{"empty_text", claimRow("A", "message", dm, map[string]any{"text": "  \n"}), "render_failed"},
		{"control_char", claimRow("A", "message", dm, map[string]any{"text": "a\x07b"}), "render_failed"},
		{"bidi_char", claimRow("A", "message", dm, map[string]any{"text": "a‮b"}), "render_failed"},
		{"too_long", claimRow("A", "message", dm, map[string]any{"text": strings.Repeat("x", MaxTextRunes+1)}), "message_too_large"},
		{"reply_without_quote", claimRow("A", "reply", dm, ok), "render_failed"},
		{"group_reply_without_sender", claimRow("B", "reply", map[string]any{"chat_jid": "1203630000000@g.us", "is_group": true, "quote": map[string]any{"message_id": "3EB0ABCDEF"}}, ok), "render_failed"},
		{"reaction_without_target", claimRow("G", "reaction", dm, map[string]any{"emoji": "👍"}), "render_failed"},
		{"reaction_without_emoji", claimRow("G", "reaction", map[string]any{"chat_jid": "15550100123@s.whatsapp.net", "quote": map[string]any{"message_id": "3EB0ABCDEF"}}, map[string]any{"emoji": ""}), "render_failed"},
		{"bad_json", store.OutboxClaimRow{RiskClass: "A", Kind: "message", Target: []byte("["), Payload: []byte("{}")}, "render_failed"},
	}
	for _, tc := range cases {
		if _, err := d.parse(tc.row); code(err) != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, code(err), tc.want)
		}
	}
	// And the good ones: a multi-line body is kept as written.
	p, err := d.parse(claimRow("A", "message", dm, map[string]any{"text": "line one\nline two\ttabbed"}))
	if err != nil || p.text != "line one\nline two\ttabbed" || p.chatStr != "15550100123@s.whatsapp.net" {
		t.Fatalf("%+v %v", p, err)
	}
	if _, err := d.parse(claimRow("B", "message", map[string]any{"chat_jid": "198765432100123@lid"}, ok)); err != nil {
		t.Fatalf("LID chat: %v", err)
	}
}

func TestMessageIDIsWhatsAppShapedAndUnique(t *testing.T) {
	re := regexp.MustCompile(`^3EB0[0-9A-F]{32}$`)
	seen := map[string]bool{}
	for i := 0; i < 50; i++ {
		id := NewMessageID()
		if !re.MatchString(id) || seen[id] {
			t.Fatalf("bad or repeated id %q", id)
		}
		seen[id] = true
	}
	// outbox_claim accepts [!-~]{8,250}.
	if !regexp.MustCompile(`^[!-~]{8,250}$`).MatchString(NewMessageID()) {
		t.Fatal("the id would be refused by the claim")
	}
}

func TestBuildQuotesAndReactsAsDrafted(t *testing.T) {
	d := &Dispatcher{}
	grp, _ := types.ParseJID("1203630000000@g.us")
	snd, _ := types.ParseJID("15550100123@s.whatsapp.net")
	m := d.build(plan{kind: "reaction", chat: grp, chatStr: grp.String(), isGroup: true, quoteID: "3EB0ABCDEF", quoteSnd: snd, emoji: "👍"})
	k := m.GetReactionMessage().GetKey()
	if k.GetID() != "3EB0ABCDEF" || k.GetRemoteJID() != grp.String() || k.GetParticipant() != snd.String() || k.GetFromMe() {
		t.Fatalf("key %v", k)
	}
	m = d.build(plan{kind: "reply", chat: snd, chatStr: snd.String(), quoteID: "3EB0ABCDEF", text: "ok"})
	if ci := m.GetExtendedTextMessage().GetContextInfo(); ci.GetStanzaID() != "3EB0ABCDEF" || ci.GetParticipant() != snd.String() {
		t.Fatalf("context %v", ci)
	}
	if m := d.build(plan{kind: "message", text: "plain"}); m.GetConversation() != "plain" {
		t.Fatal("plain message")
	}
}

// BUI-28 r11b (Security Reviewer ruling b, migration 062): the owner's own chat (phone or LID form)
// is sendable only for a row approved through approve_with_owner_words: approved_by AND
// the approval's auth_method must both be owner_words. Any other row to it is refused.
func TestParseOwnerSelfOnlyForOwnerWords(t *testing.T) {
	d := &Dispatcher{}
	self, _ := types.ParseJID("15550100999@s.whatsapp.net")
	d.Attach(nil, self)
	d.SetSelfLID(types.JID{User: "198765432100999", Server: types.HiddenUserServer})
	ok := map[string]any{"text": "a fake note to self for the parser test"}
	for _, chat := range []string{"15550100999@s.whatsapp.net", "198765432100999@lid"} {
		for _, tc := range []struct {
			by, method, want string
		}{
			{"owner_words", "owner_words", ""},
			{"card_tap", "card_tap", "policy_blocked"},
			{"owner_passkey", "webauthn", "policy_blocked"},
			{"owner-approver", "", "policy_blocked"},
			{"owner_words", "card_tap", "policy_blocked"},
			{"card_tap", "owner_words", "policy_blocked"},
			{"", "", "policy_blocked"},
		} {
			row := claimRow("B", "message", map[string]any{"chat_jid": chat}, ok)
			row.ApprovedBy, row.AuthMethod = tc.by, tc.method
			if _, err := d.parse(row); code(err) != tc.want {
				t.Errorf("%s by=%q method=%q: %q, want %q", chat, tc.by, tc.method, code(err), tc.want)
			}
		}
	}
	// Another chat is unaffected by how the row was approved.
	row := claimRow("B", "message", map[string]any{"chat_jid": "15550100123@s.whatsapp.net"}, ok)
	row.ApprovedBy, row.AuthMethod = "card_tap", "card_tap"
	if _, err := d.parse(row); err != nil {
		t.Errorf("non-self card row: %v", err)
	}
}
