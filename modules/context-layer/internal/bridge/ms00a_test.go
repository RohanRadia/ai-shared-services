package bridge

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"google.golang.org/protobuf/proto"

	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// AC2 / AC10: a captionless image, a captionless video and a revoke are
// distinguishable from each other and from blank text. A caption stays the body.
func TestTextOfTypeMarkers(t *testing.T) {
	revoke := waE2E.ProtocolMessage_REVOKE
	edit := waE2E.ProtocolMessage_MESSAGE_EDIT
	cases := []struct {
		name string
		msg  *waE2E.Message
		want string
	}{
		{"image", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{}}, "[image]"},
		{"video", &waE2E.Message{VideoMessage: &waE2E.VideoMessage{}}, "[video]"},
		{"revoke", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: &revoke}}, "[deleted]"},
		{"blank", &waE2E.Message{}, ""},
		{"nil", nil, ""},
		{"edit is not a delete", &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{Type: &edit}}, ""},
		{"captioned image", &waE2E.Message{ImageMessage: &waE2E.ImageMessage{Caption: proto.String("look")}}, "look"},
		{"captioned video", &waE2E.Message{VideoMessage: &waE2E.VideoMessage{Caption: proto.String("clip")}}, "clip"},
		{"audio", &waE2E.Message{AudioMessage: &waE2E.AudioMessage{}}, "[audio]"},
		{"sticker", &waE2E.Message{StickerMessage: &waE2E.StickerMessage{}}, "[sticker]"},
		{"contact", &waE2E.Message{ContactMessage: &waE2E.ContactMessage{}}, "[contact]"},
		{"location", &waE2E.Message{LocationMessage: &waE2E.LocationMessage{}}, "[location]"},
		{"file", &waE2E.Message{DocumentMessage: &waE2E.DocumentMessage{FileName: proto.String("a.pdf")}}, "[file] a.pdf"},
		{"text", &waE2E.Message{Conversation: proto.String("hi")}, "hi"},
	}
	for _, c := range cases {
		if got := textOf(c.msg); got != c.want {
			t.Errorf("%s: textOf = %q, want %q", c.name, got, c.want)
		}
	}
}

type fakeLIDs map[types.JID]types.JID

func (l fakeLIDs) GetPNForLID(_ context.Context, lid types.JID) (types.JID, error) {
	if pn, ok := l[lid]; ok {
		return pn, nil
	}
	return types.JID{}, context.DeadlineExceeded
}

type fakeAddressBook map[types.JID]types.ContactInfo

func (c fakeAddressBook) GetContact(_ context.Context, jid types.JID) (types.ContactInfo, error) {
	return c[jid], nil
}

// The bridge captures GetPNForLID and the address-book name at land time (the
// processor has no client). The push name is never taken as the address-book
// name, and only a phone JID is accepted as the PN.
func TestSenderIdentityCapture(t *testing.T) {
	lid := types.JID{User: "100000000000001", Server: types.HiddenUserServer}
	pn := types.JID{User: "15550100001", Server: types.DefaultUserServer}
	names := NewChatNames()
	names.Attach(fakeAddressBook{pn: {Found: true, FullName: "Alice Example", PushName: "ally"}},
		fakeLIDs{lid: pn}, nil)
	gotPN, gotName := names.SenderIdentity(context.Background(), lid)
	if gotPN != pn.String() || gotName != "Alice Example" {
		t.Fatalf("pn/name = %q / %q", gotPN, gotName)
	}
	// Unknown LID: nothing captured.
	other := types.JID{User: "100000000000009", Server: types.HiddenUserServer}
	if p, n := names.SenderIdentity(context.Background(), other); p != "" || n != "" {
		t.Fatalf("unknown LID captured %q %q", p, n)
	}
	// Push name only: no address-book name.
	pushOnly := NewChatNames()
	pushOnly.Attach(fakeAddressBook{pn: {Found: true, PushName: "ally"}}, fakeLIDs{lid: pn}, nil)
	if _, n := pushOnly.SenderIdentity(context.Background(), lid); n != "" {
		t.Fatalf("push name taken as address-book name: %q", n)
	}
	// A LID that maps to another LID is not a phone JID.
	lid2 := types.JID{User: "100000000000002", Server: types.HiddenUserServer}
	odd := NewChatNames()
	odd.Attach(nil, fakeLIDs{lid: lid2}, nil)
	if p, _ := odd.SenderIdentity(context.Background(), lid); p != "" {
		t.Fatal("non-phone mapping accepted as PN")
	}
	// A nil resolver is safe.
	var nilNames *ChatNames
	if p, n := nilNames.SenderIdentity(context.Background(), lid); p != "" || n != "" {
		t.Fatal("nil ChatNames returned data")
	}
}

// Invariant 2: the content hash ignores the enrichment, so a finished row that
// is redelivered with the enrichment attached stays done and is not reset.
func TestEnrichmentDoesNotChangeContentHash(t *testing.T) {
	m := payload.WhatsApp{ChatJID: "120363000000000001@g.us", MessageID: "M1", SenderJID: "100000000000001@lid",
		Timestamp: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC), Text: "hi", IsGroup: true}
	before, err := contentHash(m)
	if err != nil {
		t.Fatal(err)
	}
	// For a message without enrichment the hash is the SHA-256 of the raw
	// payload, as it was before MS-00a, so rows already landed are unaffected.
	raw, _ := json.Marshal(m)
	if sum := sha256.Sum256(raw); before != hex.EncodeToString(sum[:]) {
		t.Fatal("hash of an un-enriched message differs from the pre-MS-00a hash")
	}
	m.SenderPN, m.SenderContactName = "15550100001@s.whatsapp.net", "Alice Example"
	after, err := contentHash(m)
	if err != nil {
		t.Fatal(err)
	}
	if before != after {
		t.Fatal("enrichment changed the content hash")
	}
	m.Text = "[image]"
	if changed, _ := contentHash(m); changed == before {
		t.Fatal("a changed message must change the hash")
	}
}

func TestRedeliveryWithEnrichmentKeepsDoneRowDone(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	m := payload.WhatsApp{ChatJID: "120363000000000001@g.us", MessageID: "M1", SenderJID: "100000000000001@lid",
		Timestamp: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC), Text: "hi", IsGroup: true}
	if err := Land(ctx, st, m); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE raw_items SET process_status='done', processed_at=now()`); err != nil {
		t.Fatal(err)
	}
	var hash string
	if err := st.Pool.QueryRow(ctx, `SELECT content_hash FROM raw_items`).Scan(&hash); err != nil {
		t.Fatal(err)
	}
	m.SenderPN, m.SenderContactName = "15550100001@s.whatsapp.net", "Alice Example"
	if err := Land(ctx, st, m); err != nil {
		t.Fatal(err)
	}
	var status, hash2 string
	var n int
	if err := st.Pool.QueryRow(ctx, `SELECT process_status, content_hash, (SELECT count(*) FROM raw_items) FROM raw_items`).Scan(&status, &hash2, &n); err != nil {
		t.Fatal(err)
	}
	if status != "done" || hash2 != hash || n != 1 {
		t.Fatalf("status=%s rows=%d samehash=%v: a done row flapped or duplicated", status, n, hash == hash2)
	}
}

// AC8: a 1:1 LID chat is still titled through GetPNForLID and the contacts
// store; a group is still titled by its own name, not by any sender.
func TestAC8OneToOneLIDTitleStillUsesGetPNForLID(t *testing.T) {
	lid := types.JID{User: "100000000000001", Server: types.HiddenUserServer}
	pn := types.JID{User: "15550100001", Server: types.DefaultUserServer}
	names := NewChatNames()
	names.Attach(fakeAddressBook{pn: {Found: true, FullName: "Alice Example"}}, fakeLIDs{lid: pn}, nil)
	if got, ok := names.LocalName(context.Background(), lid); !ok || got != "Alice Example" {
		t.Fatalf("1:1 LID title = %q %v", got, ok)
	}
	group := types.JID{User: "120363000000000001", Server: types.GroupServer}
	names.Remember(group, "Flat chat")
	if got := names.Resolve(context.Background(), group); got != "Flat chat" {
		t.Fatalf("group title = %q", got)
	}
}
