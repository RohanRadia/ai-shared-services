package identityjoin

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/store"
)

// threadOf lands a 1:1 message in chat and returns the token a reader sees.
func (e *env) tokenFor(t *testing.T, chat, text string) string {
	t.Helper()
	e.wa(payload.WhatsApp{ChatJID: chat, SenderJID: chat, Text: text})
	e.drain(e.p)
	ses := e.mcpSession(t)
	for _, d := range docs(t, call(t, ses, "search", map[string]any{"query": text, "source": "whatsapp"})) {
		return d.ThreadID
	}
	t.Fatal("no document for " + text)
	return ""
}

// Review 50-r1 M1: the token is random. Hashing every number in a small range
// (the way an attacker with a token would) must not find it, and two fresh
// databases give the same chat different tokens.
func TestM1ThreadTokenIsRandom(t *testing.T) {
	e := newEnv(t)
	tok1 := e.tokenFor(t, jidCara, "zebra token one")
	if !strings.HasPrefix(tok1, "wa:") || len(tok1) != 3+32 {
		t.Fatalf("token shape %q", tok1)
	}
	raw := strings.TrimPrefix(tok1, "wa:")
	for n := 15550100000; n <= 15550100999; n++ {
		jid := fmt.Sprintf("%d@s.whatsapp.net", n)
		sum := sha256.Sum256([]byte(jid))
		h := hex.EncodeToString(sum[:])
		if strings.HasPrefix(h, raw[:24]) || strings.HasPrefix(h, raw) || strings.Contains(h, raw) {
			t.Fatalf("token is a hash of %s: it can be brute-forced", jid)
		}
	}
	// Stable inside one database, different in a fresh one.
	if again := e.tokenFor(t, jidCara, "zebra token two"); again != tok1 {
		t.Fatalf("token changed within one database: %q vs %q", tok1, again)
	}
	// Start over as a fresh database (testutil holds one exclusive lock per
	// test, so a second newEnv would block): wipe the data, land the same chat.
	if _, err := e.adm.Pool.Exec(context.Background(), `TRUNCATE raw_items, documents, identities, people, wa_threads, change_log CASCADE`); err != nil {
		t.Fatal(err)
	}
	if tok2 := e.tokenFor(t, jidCara, "zebra token three"); tok2 == tok1 {
		t.Fatalf("same chat got the same token in two databases: token is a function of the JID")
	}
}

// get_thread by token is the join through wa_threads and returns the chat.
func TestM1GetThreadByTokenAndUnknownToken(t *testing.T) {
	e := newEnv(t)
	tok := e.tokenFor(t, jidBob, "zebra bob chat")
	e.wa(payload.WhatsApp{ChatJID: jidBob, SenderJID: jidBob, Text: "second in bob chat"})
	e.drain(e.p)
	ses := e.mcpSession(t)
	if got := docs(t, call(t, ses, "get_thread", map[string]any{"thread_id": tok})); len(got) != 2 {
		t.Fatalf("thread by token has %d docs, want 2", len(got))
	}
	// The old-style truncated sha256 token, and a made-up one, find nothing.
	sum := sha256.Sum256([]byte(jidBob))
	old := "wa:" + hex.EncodeToString(sum[:])[:32]
	for _, bad := range []string{old, "wa:00000000000000000000000000000000"} {
		if got := docs(t, call(t, ses, "get_thread", map[string]any{"thread_id": bad})); len(got) != 0 {
			t.Fatalf("token %s returned %d docs", bad, len(got))
		}
	}
}

// Purge removes the mapping with the chat's last document; other chats keep
// theirs.
func TestM1PurgeDeletesTokenWithLastDocument(t *testing.T) {
	e := newEnv(t)
	e.tokenFor(t, jidAlice, "zebra alice chat")
	e.tokenFor(t, jidBob, "zebra bob chat")
	ctx := context.Background()
	count := func() int {
		var n int
		if err := e.adm.Pool.QueryRow(ctx, `SELECT count(*) FROM wa_threads`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if count() != 2 {
		t.Fatalf("want 2 tokens, got %d", count())
	}
	if _, err := e.ret.Purge(ctx, store.PurgeRequest{Kind: store.SelectorChat, ChatJID: jidAlice}); err != nil { // dry run
		t.Fatal(err)
	}
	if count() != 2 {
		t.Fatal("a dry run removed a token")
	}
	if _, err := e.ret.Purge(ctx, store.PurgeRequest{Kind: store.SelectorChat, ChatJID: jidAlice, Apply: true}); err != nil {
		t.Fatal(err)
	}
	var left string
	if err := e.adm.Pool.QueryRow(ctx, `SELECT chat_jid FROM wa_threads`).Scan(&left); err != nil || left != jidBob {
		t.Fatalf("after purging alice's chat the remaining mapping is %q (%v), want bob's", left, err)
	}
	if _, err := e.ret.Purge(ctx, store.PurgeRequest{Kind: store.SelectorSource, Source: "whatsapp", Apply: true}); err != nil {
		t.Fatal(err)
	}
	if count() != 0 {
		t.Fatal("tokens survive a purge of every WhatsApp document")
	}
}

// Chats that pre-date migration 022 get a token from the migration itself, run
// by the owner role (no runtime role writes the backfill).
func TestM1MigrationBackfillsExistingChats(t *testing.T) {
	e := newEnv(t)
	e.wa(payload.WhatsApp{ChatJID: jidCara, SenderJID: jidCara, Text: "zebra legacy"})
	e.drain(e.p)
	ctx := context.Background()
	if _, err := e.adm.Pool.Exec(ctx, `DELETE FROM wa_threads`); err != nil { // a chat from before 022
		t.Fatal(err)
	}
	sql, err := os.ReadFile("../../migrations/022_wa_threads.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.adm.Pool.Exec(ctx, string(sql)); err != nil { // idempotent re-run
		t.Fatal(err)
	}
	var tok string
	if err := e.adm.Pool.QueryRow(ctx, `SELECT token FROM wa_threads WHERE chat_jid = $1`, jidCara).Scan(&tok); err != nil {
		t.Fatalf("existing chat has no token after the migration: %v", err)
	}
	if len(tok) != 32 {
		t.Fatalf("backfilled token %q", tok)
	}
}

// Least privilege: the processor cannot read a token, the MCP role cannot
// write one, the writer has nothing.
func TestM1WaThreadsGrants(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	has := func(role, priv, obj string) bool {
		var ok bool
		if err := e.adm.Pool.QueryRow(ctx, `SELECT has_table_privilege($1, 'wa_threads', $2)`, role, priv).Scan(&ok); err != nil {
			t.Fatal(err)
		}
		return ok
	}
	for _, c := range []struct {
		role, priv string
		want       bool
	}{
		{"context_mcp", "SELECT", true}, {"context_mcp", "INSERT", false}, {"context_mcp", "UPDATE", false}, {"context_mcp", "DELETE", false},
		{"context_processor", "DELETE", false}, {"context_processor", "UPDATE", false},
		{"context_writer", "SELECT", false}, {"context_writer", "INSERT", false},
		{"context_retention", "DELETE", true},
	} {
		if got := has(c.role, c.priv, ""); got != c.want {
			t.Errorf("%s %s on wa_threads = %v, want %v", c.role, c.priv, got, c.want)
		}
	}
	if _, err := e.proc.Pool.Exec(ctx, `SELECT token FROM wa_threads`); err == nil {
		t.Error("the processor can read tokens")
	}
}

// Review 50-r1 M2: a WhatsApp title that is a number or JID is blanked, in
// every shape, while an ordinary name is kept.
func TestM2TitlesThatLookLikeNumbersAreBlanked(t *testing.T) {
	e := newEnv(t)
	titles := []string{"07700 900123", "15550100123", "+44 7700 900123", "15550100124@s.whatsapp.net", "100000000000003@lid"}
	for i, ti := range titles {
		chat := fmt.Sprintf("44770090020%d@s.whatsapp.net", i)
		e.wa(payload.WhatsApp{ChatJID: chat, SenderJID: chat, ChatName: ti, Text: fmt.Sprintf("zebra title %d", i)})
	}
	e.wa(payload.WhatsApp{ChatJID: "15550100300@s.whatsapp.net", SenderJID: "15550100300@s.whatsapp.net", ChatName: "Dentist", Text: "zebra title named"})
	e.drain(e.p)
	ses := e.mcpSession(t)
	list := docs(t, call(t, ses, "search", map[string]any{"query": "zebra", "source": "whatsapp", "limit": 20}))
	if len(list) != len(titles)+1 {
		t.Fatalf("got %d documents", len(list))
	}
	for _, d := range list {
		if d.Title != "" && d.Title != "Dentist" {
			t.Errorf("title %q reached the reader", d.Title)
		}
		if strings.Contains(d.Title, "7700") || strings.Contains(d.Title, "@") {
			t.Errorf("title %q leaks", d.Title)
		}
	}
	named := 0
	for _, d := range list {
		if d.Title == "Dentist" {
			named++
		}
	}
	if named != 1 {
		t.Fatal("an ordinary chat name was blanked")
	}
}

// S4: resolve_person.display_name never returns a JID or number.
func TestS4ResolvePersonDisplayNameIsFiltered(t *testing.T) {
	e := newEnv(t)
	// A WhatsApp-only person whose stored display falls back to the JID.
	e.wa(payload.WhatsApp{ChatJID: group, IsGroup: true, ChatName: "G", SenderJID: lidUnknown, Text: "zebra nameless"})
	e.drain(e.p)
	if _, err := e.adm.Pool.Exec(context.Background(), `UPDATE people SET display_name = $1 WHERE id = $2`, "+15550100009", e.personOf("whatsapp_lid", lidUnknown)); err != nil {
		t.Fatal(err)
	}
	ses := e.mcpSession(t)
	raw := call(t, ses, "resolve_person", map[string]any{"kind": "whatsapp_lid", "value": lidUnknown})
	if m := leak.FindString(raw); m != "" || strings.Contains(withoutIDs(raw), "7700") {
		t.Fatalf("resolve_person leaks: %s", raw)
	}
}

// S6: one number on two cards where one is nameless is ambiguous.
func TestS6NamelessCardCountsAsAnotherCard(t *testing.T) {
	e := newEnv(t)
	e.contact("card-1", "Alice Example", []string{"+1 555 010 0001"}, []string{"a1@example.test"})
	e.contact("card-2", "", []string{"+1 555 010 0001"}, []string{"a2@example.test"})
	e.drain(e.p)
	e.wa(groupMsg(lidA, "", jidAlice, "x"))
	e.drain(e.p)
	if e.merges() != 0 {
		t.Fatal("a nameless second card must make the number ambiguous")
	}
}

// S5: one command splits a whole backfill run, and only that origin.
func TestS5BulkUnmergeSplitsABackfillRun(t *testing.T) {
	e := newEnv(t)
	e.contact("card-alice", "Alice Example", []string{"+1 555 010 0001"}, nil)
	e.contact("card-bob", "Bob Example", []string{"+1 555 010 0002"}, nil)
	e.drain(e.p)
	// Land senders with the pre-join normaliser so only the backfill joins them.
	pre := e.processor(noJoin{})
	e.wa(groupMsg(lidA, "", jidAlice, "a"))
	e.wa(groupMsg(lidB, "", jidBob, "b"))
	e.drain(pre)
	if e.merges() != 0 {
		t.Fatal("setup: ingest must not have joined")
	}
	ctx := context.Background()
	counts, err := e.proc.BackfillSenderJoins(ctx, true)
	if err != nil {
		t.Fatal(err)
	}
	if counts.Proposed != 2 || counts.RunAt.IsZero() {
		t.Fatalf("backfill counts %+v", counts)
	}
	// Wrong origin splits nothing; unknown origin is refused.
	if n, _, err := e.own.UnmergeBulk(ctx, store.OriginIngest, counts.RunAt.Add(0), uuid.Nil); err != nil || n != 0 {
		t.Fatalf("ingest origin: %d, %v", n, err)
	}
	if _, _, err := e.own.UnmergeBulk(ctx, "nope", counts.RunAt, uuid.Nil); err == nil {
		t.Fatal("unknown origin accepted")
	}
	// A window after the run splits nothing.
	if n, _, err := e.own.UnmergeBulk(ctx, store.OriginBackfill, counts.RunAt.Add(1e9), uuid.Nil); err != nil || n != 0 {
		t.Fatalf("later window: %d, %v", n, err)
	}
	n, res, err := e.own.UnmergeBulk(ctx, store.OriginBackfill, counts.RunAt, uuid.Nil)
	if err != nil || n != 2 || res.Identities == 0 {
		t.Fatalf("bulk unmerge: n=%d res=%+v err=%v", n, res, err)
	}
	if e.merges() != 0 {
		t.Fatal("open merges remain")
	}
	if e.personOf("whatsapp_lid", lidA) == e.personOf("phone", phoneAlice) || e.personOf("whatsapp_lid", lidB) == e.personOf("phone", phoneBob) {
		t.Fatal("senders are still on the contact people")
	}
	// The undone pairs stay tombstones: a second backfill does not redo them.
	again, err := e.proc.BackfillSenderJoins(ctx, true)
	if err != nil || again.Proposed != 0 {
		t.Fatalf("backfill redid undone merges: %+v %v", again, err)
	}
}
