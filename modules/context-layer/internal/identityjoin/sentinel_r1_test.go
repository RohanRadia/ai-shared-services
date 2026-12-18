package identityjoin

import (
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
)

// ---- C1 (F01): the thread token is random, stable, and not a hash ----

// hashesOf is every unkeyed digest an attacker would try for a candidate JID.
func hashesOf(jid string) []string {
	digits := strings.TrimSuffix(jid, "@s.whatsapp.net")
	var out []string
	for _, in := range []string{jid, digits, "+" + digits} {
		s256 := sha256.Sum256([]byte(in))
		s1 := sha1.Sum([]byte(in))
		m5 := md5.Sum([]byte(in))
		out = append(out, hex.EncodeToString(s256[:]), hex.EncodeToString(s1[:]), hex.EncodeToString(m5[:]))
	}
	return out
}

// C1(a) and (d): the token of a known fixture JID is not a prefix of any
// sha256/sha1/md5 of the JID or its digits, and a loop over 10^5 numbers
// around the fixture finds no candidate whose digest matches it.
func TestC1TokenIsNotAHashAndCannotBeBruteForced(t *testing.T) {
	e := newEnv(t)
	tok := strings.TrimPrefix(e.tokenFor(t, jidCara, "zebra c1 brute"), "wa:")
	for _, h := range hashesOf(jidCara) {
		if strings.HasPrefix(h, tok[:24]) || strings.HasPrefix(h, tok) || strings.Contains(h, tok[:24]) {
			t.Fatalf("token is a prefix of an unkeyed digest of the fixture JID")
		}
	}
	const centre, span = 15550100003, 50000
	for n := centre - span; n < centre+span; n++ {
		for _, h := range hashesOf(fmt.Sprintf("%d@s.whatsapp.net", n)) {
			if strings.HasPrefix(h, tok[:24]) || strings.HasPrefix(h, tok) {
				t.Fatalf("brute force over 10^5 numbers matched the token")
			}
		}
	}
}

// C1(b): two MCP server instances sharing the database give one chat one token.
func TestC1SameChatSameTokenAcrossServerInstances(t *testing.T) {
	e := newEnv(t)
	first := e.tokenFor(t, jidBob, "zebra c1 two servers")
	ses2 := e.mcpSession(t) // a second server instance on the same database
	var second string
	for _, d := range docs(t, call(t, ses2, "search", map[string]any{"query": "zebra c1 two servers", "source": "whatsapp"})) {
		second = d.ThreadID
	}
	if second == "" || second != first {
		t.Fatalf("tokens differ across instances: %q vs %q", first, second)
	}
}

// C1(c): re-creating the mapping (a fresh table) gives the same chat a
// different token, so the token is not derived from anything the JID carries.
func TestC1FreshMappingGivesDifferentToken(t *testing.T) {
	e := newEnv(t)
	first := e.tokenFor(t, jidAlice, "zebra c1 fresh")
	ctx := context.Background()
	if _, err := e.adm.Pool.Exec(ctx, `DELETE FROM wa_threads`); err != nil {
		t.Fatal(err)
	}
	// Re-run the processor path that inserts the mapping for an existing chat.
	e.wa(payload.WhatsApp{ChatJID: jidAlice, SenderJID: jidAlice, Text: "zebra c1 fresh again"})
	e.drain(e.p)
	var second string
	for _, d := range docs(t, call(t, e.mcpSession(t), "search", map[string]any{"query": "zebra c1 fresh again", "source": "whatsapp"})) {
		second = d.ThreadID
	}
	if second == "" || second == first {
		t.Fatalf("a re-created mapping gave %q after %q", second, first)
	}
}

// C1(e): get_thread accepts the token and the raw JID as input; neither
// response carries a JID, a number or the raw chat id.
func TestC1GetThreadAcceptsTokenAndRawJIDButNeverReturnsIt(t *testing.T) {
	e := newEnv(t)
	tok := e.tokenFor(t, jidCara, "zebra c1 thread")
	ses := e.mcpSession(t)
	for _, in := range []string{tok, jidCara} {
		raw := call(t, ses, "get_thread", map[string]any{"thread_id": in})
		if got := docs(t, raw); len(got) != 1 {
			t.Fatalf("get_thread(%q) returned %d documents", in, len(got))
		}
		if m := leak.FindString(raw); m != "" || strings.Contains(raw, jidCara) || strings.Contains(raw, "15550100003") {
			t.Fatalf("get_thread output leaks %q", m)
		}
	}
}

// ---- C2 (F02): chat and email erasure ----

func (e *env) identityCount() int { return e.count(`SELECT count(*) FROM identities`) }
func (e *env) peopleCount() int   { return e.count(`SELECT count(*) FROM people`) }
func (e *env) waIdentityCount() int {
	return e.count(`SELECT count(*) FROM identities WHERE source = 'whatsapp'`)
}

func (e *env) purgeChat(chat string) store.PurgeCounts {
	e.t.Helper()
	c, err := e.ret.Purge(context.Background(), store.PurgeRequest{Kind: store.SelectorChat, ChatJID: chat, Apply: true})
	if err != nil {
		e.t.Fatal(err)
	}
	return c
}

// An unmerged counterpart: LID sender with a derived phone. A chat purge leaves
// no phone identity, no LID, no person, no ledger and no audit row.
func TestC2ChatPurgeRemovesDerivedPhoneLIDAndPerson(t *testing.T) {
	e := newEnv(t)
	e.wa(payload.WhatsApp{ChatJID: jidBob, SenderJID: lidB, SenderPN: jidBob, PushName: "bobby", Text: "zebra c2 plain"})
	e.drain(e.p)
	if !e.hasIdentity("phone", phoneBob) || !e.hasIdentity("whatsapp_lid", lidB) {
		t.Fatal("fixture: no derived phone / LID")
	}
	if _, err := e.own.ConfirmIdentity(context.Background(), "whatsapp_lid", lidB); err != nil { // an audit row
		t.Fatal(err)
	}
	e.purgeChat(jidBob)
	if e.hasIdentity("phone", phoneBob) || e.hasIdentity("whatsapp_lid", lidB) || e.hasIdentity("whatsapp_jid", jidBob) {
		t.Fatal("the counterpart's identities survived a chat purge")
	}
	if e.identityCount() != 0 || e.peopleCount() != 0 {
		t.Fatalf("identities=%d people=%d left", e.identityCount(), e.peopleCount())
	}
	if m, i, a := e.ledgerRows(); m+i+a != 0 {
		t.Fatalf("ledger %d/%d audit %d left", m, i, a)
	}
	if e.count(`SELECT count(*) FROM wa_threads`) != 0 {
		t.Fatal("the thread mapping survived")
	}
}

// A merged counterpart: the contact card stays (person and CardDAV phone), and
// everything WhatsApp-sourced for that counterpart, the WhatsApp-only person,
// the ledger and the audit rows go.
func TestC2ChatPurgeOfMergedCounterpartKeepsTheContact(t *testing.T) {
	e := newEnv(t)
	contact := e.aliceContact()
	e.wa(payload.WhatsApp{ChatJID: jidAlice, SenderJID: lidA, SenderPN: jidAlice, PushName: "ally", Text: "zebra c2 merged"})
	e.drain(e.p)
	if e.merges() != 1 {
		t.Fatal("fixture: no merge")
	}
	if _, err := e.own.ConfirmIdentity(context.Background(), "whatsapp_lid", lidA); err != nil {
		t.Fatal(err)
	}
	waPerson := e.count(`SELECT count(*) FROM people WHERE display_name <> 'Alice Example'`)
	if waPerson != 1 {
		t.Fatalf("fixture: %d WhatsApp-only people", waPerson)
	}
	e.purgeChat(jidAlice)
	if e.waIdentityCount() != 0 {
		t.Fatalf("%d WhatsApp identities left", e.waIdentityCount())
	}
	if got := e.personOf("phone", phoneAlice); got != contact {
		t.Fatal("the contact's CardDAV phone was touched")
	}
	if !e.hasIdentity("email", "alice@example.test") || e.count(`SELECT count(*) FROM documents WHERE source='contacts'`) != 1 {
		t.Fatal("the contact card was touched")
	}
	if n := e.count(`SELECT count(*) FROM people WHERE display_name <> 'Alice Example'`); n != 0 {
		t.Fatalf("%d WhatsApp-only people left", n)
	}
	if m, i, a := e.ledgerRows(); m+i+a != 0 {
		t.Fatalf("ledger %d/%d audit %d left", m, i, a)
	}
}

// WhatsApp saw the number first and the card came later: the number row now
// belongs to the card (contacts source) and a chat purge must not take it.
func TestC2ChatPurgeNeverDeletesACardPhoneThatTookOverADerivedRow(t *testing.T) {
	e := newEnv(t)
	e.wa(payload.WhatsApp{ChatJID: jidAlice, SenderJID: jidAlice, Text: "zebra c2 first"})
	e.drain(e.p)
	e.aliceContact()
	e.purgeChat(jidAlice)
	if !e.hasIdentity("phone", phoneAlice) {
		t.Fatal("a contacts-sourced phone identity was deleted by a chat purge")
	}
	if e.waIdentityCount() != 0 {
		t.Fatal("WhatsApp identities left")
	}
}

// A group chat purge keeps shared member identities (documented in PRIVACY.md).
func TestC2GroupChatPurgeKeepsMemberIdentities(t *testing.T) {
	e := newEnv(t)
	e.wa(groupMsg(lidA, "", jidAlice, "ally"))
	e.drain(e.p)
	before := e.identityCount()
	e.purgeChat(group)
	if e.identityCount() != before || !e.hasIdentity("whatsapp_lid", lidA) {
		t.Fatal("a group purge removed a member's identity")
	}
	if e.count(`SELECT count(*) FROM documents WHERE source='whatsapp'`) != 0 {
		t.Fatal("group documents survived")
	}
}

// Email erasure of a contact removes the card, its address and the card's
// numbers; the merged WhatsApp person is split off, kept (it is WhatsApp data),
// and the contact's person is gone.
func TestC2EmailPurgeRemovesTheContactNumberAndSplitsTheMerge(t *testing.T) {
	e := newEnv(t)
	e.aliceContact()
	e.wa(payload.WhatsApp{ChatJID: jidAlice, SenderJID: lidA, SenderPN: jidAlice, PushName: "ally", Text: "zebra c2 email"})
	e.drain(e.p)
	if _, err := e.ret.Purge(context.Background(), store.PurgeRequest{Kind: store.SelectorEmail, Email: "alice@example.test", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if e.hasIdentity("email", "alice@example.test") || e.hasIdentity("phone", phoneAlice) {
		t.Fatal("the erased contact's address or number survived an email purge")
	}
	if e.count(`SELECT count(*) FROM people WHERE display_name = 'Alice Example'`) != 0 {
		t.Fatal("the erased contact's person survived")
	}
	if e.merges() != 0 || !e.hasIdentity("whatsapp_lid", lidA) {
		t.Fatal("the WhatsApp person should be split off and kept")
	}
}

// ---- C3 (F03): changes_since ----

func TestC3ChangesSinceLeaksNoIdentifierForAnUnnamedChat(t *testing.T) {
	e := newEnv(t)
	// Unnamed 1:1: the stored title is the chat JID. One message body carries a
	// formatted number; its snippet becomes the summary of a titleless note.
	e.wa(payload.WhatsApp{ChatJID: jidCara, SenderJID: jidCara, Text: "zebra c3 first"})
	e.wa(payload.WhatsApp{ChatJID: lidUnknown, SenderJID: lidUnknown, Text: "zebra c3 call 07700 900123 or +15550100123 or 15550100124@s.whatsapp.net"})
	e.drain(e.p)
	// A row written before the write-side redaction.
	if _, err := e.adm.Pool.Exec(context.Background(),
		`INSERT INTO change_log (entity, entity_id, source, op, summary) VALUES ('document', gen_random_uuid(), 'whatsapp', 'upsert', $1)`, jidCara); err != nil {
		t.Fatal(err)
	}
	raw := call(t, e.mcpSession(t), "changes_since", map[string]any{"cursor": 0, "limit": 200})
	if m := leak.FindString(raw); m != "" || strings.Contains(withoutIDs(raw), "7700") {
		t.Fatalf("changes_since leaks %q: %s", m, raw)
	}
	// Stored summaries from the write path are clean (the hand-inserted legacy
	// row above is the only one that may carry an identifier).
	if n := e.count(`SELECT count(*) FROM change_log WHERE source='whatsapp' AND summary ~ '@s\.whatsapp\.net|@lid|7700'`); n != 1 {
		t.Fatalf("%d stored summaries carry an identifier, want only the legacy row", n)
	}
}

// A body snippet becomes a summary when a document has no title: numbers and
// JIDs in it are removed, the rest stays, on write and on read.
func TestC3ChangeSummaryRedactsBodySnippets(t *testing.T) {
	for in, want := range map[string]string{
		"call 07700 900123 now":                            "call  now",
		"ping +15550100123 and 15550100124@s.whatsapp.net": "ping  and",
		"15550100123@s.whatsapp.net":                       "",
		"07700 900123":                                     "",
		"lunch at 12:30 on 2026-11-28":                     "lunch at 12:30 on 2026-11-28",
		"Dentist":                                          "Dentist",
		// 50-r2 R2-F4: other separators.
		"call 07700\u00a0900123 now": "call  now",
		"call 07700/900123 now":      "call  now",
		"call 07700·900123 now":      "call  now",
		"call 07700\u2009900123 now": "call  now",
		"07700\u00a0900123":          "",
		"on 28/11/2026 at 10:30":     "on 28/11/2026 at 10:30",
		// R52-N1: non-breaking hyphen, en dash, zero-width space, underscore,
		// tab and fullwidth digits.
		"call 07700\u2011900123 now":             "call  now",
		"call 07700\u2013900123 now":             "call  now",
		"call 07700\u200b900123 now":             "call  now",
		"call 07700_900123 now":                  "call  now",
		"call 07700\t900123 now":                 "call  now",
		"call ０７７００900123 now":                   "call  now",
		"call ０７７００９００１２３ now":                   "call  now",
		"07700\u2011900123":                      "",
		"lunch at 12:30 on 2026\u201111\u201128": "lunch at 12:30 on 2026\u201111\u201128",
	} {
		if got := store.ChangeSummary("whatsapp", in); got != want {
			t.Errorf("ChangeSummary(%q) = %q, want %q", in, got, want)
		}
	}
	if got := store.ChangeSummary("email", "re: 07700 900123"); got != "re: 07700 900123" {
		t.Errorf("other sources must be unchanged, got %q", got)
	}
}
