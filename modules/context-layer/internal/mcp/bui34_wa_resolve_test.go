package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/example-org/ai-context-layer/internal/approval"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-34 (Security Reviewer 34-r0 MF1, MF2, MF3, MF7, MF8, MF9): server-side WhatsApp
// recipient resolution (thread_id, reply_to_document_id, person_id), masked
// recipient render with zero JID/number leaks, R card canonical compatibility,
// and MCP batch owner-words approval. Fake +15550100xxx / 1203630000000000xx@g.us
// / fake LIDs only; nothing sends.

var (
	bui34UUIDRe       = regexp.MustCompile(`[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}`)
	bui34Hex64Re      = regexp.MustCompile(`\b[0-9a-f]{64}\b`)
	bui34HashPrefixRe = regexp.MustCompile(`\\?"hash_prefix\\?":\\?"[0-9a-f]{8}\\?"`)
	bui34WATokRe      = regexp.MustCompile(`wa:[0-9a-f]{8,32}`)
	bui34TSRe         = regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}[T ][0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]+)?(?:Z|[+-][0-9]{2}:?[0-9]{2})`)
	bui34DigitRunRe   = regexp.MustCompile(`[0-9]{7,}`)
)

// assertNoWALeak scans any response or error payload for WhatsApp JID servers
// or any run of 7+ digits outside UUIDs, hashes/hash_prefix, wa: tokens and timestamps.
func assertNoWALeak(t *testing.T, label, raw string) {
	t.Helper()
	for _, bad := range []string{"@s.whatsapp.net", "@g.us", "@lid"} {
		if strings.Contains(raw, bad) {
			t.Errorf("%s leaked %q in: %s", label, bad, raw)
		}
	}
	cleaned := bui34UUIDRe.ReplaceAllString(raw, "")
	cleaned = bui34Hex64Re.ReplaceAllString(cleaned, "")
	cleaned = bui34HashPrefixRe.ReplaceAllString(cleaned, "")
	cleaned = bui34WATokRe.ReplaceAllString(cleaned, "")
	cleaned = bui34TSRe.ReplaceAllString(cleaned, "")
	if m := bui34DigitRunRe.FindString(cleaned); m != "" {
		t.Errorf("%s leaked 7+ digit run %q in: %s", label, m, raw)
	}
}

func (e *mcpEnv) bui34SeedWAThread(chatJID, tokHex string) {
	e.t.Helper()
	if _, err := e.adm.Pool.Exec(context.Background(),
		`INSERT INTO wa_threads (chat_jid, token) VALUES ($1, $2) ON CONFLICT (chat_jid) DO NOTHING`,
		chatJID, tokHex); err != nil {
		e.t.Fatal(err)
	}
}

func (e *mcpEnv) bui34SeedWADoc(chatJID, msgID, title string, personID *uuid.UUID, isGroup, deleted bool) uuid.UUID {
	e.t.Helper()
	ctx := context.Background()
	srcID := chatJID + "/" + msgID
	meta, _ := json.Marshal(map[string]any{"chat_jid": chatJID, "is_group": isGroup, "from_me": false})
	var docID uuid.UUID
	err := e.adm.Pool.QueryRow(ctx, `
		WITH r AS (
			INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
			VALUES ('whatsapp', $1, '{}', $1, now(), 'done')
			RETURNING id
		)
		INSERT INTO documents (raw_item_id, source, source_id, kind, thread_id, title, body, occurred_at, person_id, metadata, deleted_at)
		SELECT r.id, 'whatsapp', $1, 'whatsapp', $2, $3, 'hi', now(), $4, $5::jsonb,
		       CASE WHEN $6 THEN now() ELSE NULL END
		FROM r
		RETURNING id
	`, srcID, chatJID, title, personID, string(meta), deleted).Scan(&docID)
	if err != nil {
		e.t.Fatal(err)
	}
	return docID
}

func (e *mcpEnv) bui34SeedPerson(displayName string) uuid.UUID {
	e.t.Helper()
	var pid uuid.UUID
	if err := e.adm.Pool.QueryRow(context.Background(),
		`INSERT INTO people (display_name) VALUES ($1) RETURNING id`, displayName).Scan(&pid); err != nil {
		e.t.Fatal(err)
	}
	return pid
}

func (e *mcpEnv) bui34SeedIdent(pid uuid.UUID, kind, val string, ownerConfirm bool) uuid.UUID {
	e.t.Helper()
	ctx := context.Background()
	var id uuid.UUID
	if err := e.adm.Pool.QueryRow(ctx,
		`INSERT INTO identities (person_id, kind, value, source) VALUES ($1, $2, $3, 'whatsapp') RETURNING id`,
		pid, kind, val).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	if ownerConfirm {
		if err := e.owner.ConfirmIdentityByID(ctx, id); err != nil {
			e.t.Fatal(err)
		}
	}
	return id
}

// MF1: drafts resolved from thread_id, reply_to_document_id and person_id store
// no extra target key (no resolved_from), decode cleanly through internal/approval
// canon (no ErrUnrenderable), and can create/load an R card request.
func TestBUI34_MF1_ResolvedDraftsDecodeThroughApprovalCanonAndRCard(t *testing.T) {
	e := newMCPEnv(t)
	e.r11Setup()
	e.enableWA()

	const (
		chat1 = "15550100701@s.whatsapp.net"
		tok1  = "00bf21d7000000000000000000000001"
	)
	pid := e.bui34SeedPerson("Alice Example")
	e.bui34SeedIdent(pid, "whatsapp_jid", chat1, true) // owner-confirmed -> class A
	e.bui34SeedWAThread(chat1, tok1)
	doc1 := e.bui34SeedWADoc(chat1, "m1", "Alice Example", &pid, false, false)

	cases := []struct {
		name string
		args map[string]any
	}{
		{"thread_id", map[string]any{"recipient": map[string]any{"thread_id": "wa:" + tok1}, "text": "Hello via thread", "idempotency_key": key()}},
		{"reply_to_document_id", map[string]any{"reply_to_document_id": doc1.String(), "text": "Hello via doc", "idempotency_key": key()}},
		{"person_id", map[string]any{"recipient": map[string]any{"person_id": pid.String()}, "text": "Hello via person", "idempotency_key": key()}},
	}

	appr := testutil.OpenRole(t, "context_approval", 2)
	e.mcpA.SetClassAEligibility(e.mcpA)
	req := &approval.Requester{
		DB:      e.mcpA,
		Origin:  "https://approve.example.invalid",
		Recheck: e.mcpA.ClassAStillEligibleDraft,
		R:       approval.RConfig{Enabled: true, VerifiedBy: "bui34 test"},
	}

	for _, tc := range cases {
		d := e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", tc.args)
		if d.IsError || d.str("risk_class") != "A" {
			t.Fatalf("%s draft failed: %s", tc.name, d.Raw)
		}
		draftID := d.str("draft_id")
		var targetRaw, payloadRaw []byte
		var kind string
		if err := e.adm.Pool.QueryRow(context.Background(),
			`SELECT kind, target, payload FROM outbox.items WHERE id = $1::uuid`, draftID).Scan(&kind, &targetRaw, &payloadRaw); err != nil {
			t.Fatal(err)
		}
		if kind != "message" {
			t.Errorf("%s kind = %q, want message", tc.name, kind)
		}
		if strings.Contains(string(targetRaw), "resolved_from") {
			t.Errorf("%s stored forbidden key resolved_from in target: %s", tc.name, targetRaw)
		}
		if _, err := approval.Build(draftID, "whatsapp", kind, targetRaw, payloadRaw); err != nil {
			t.Errorf("%s approval.Build failed (must not be ErrUnrenderable): %v", tc.name, err)
		}
		// Full R card request create + load through context_approval.
		out, err := req.CreateWith(context.Background(), AshOwnerClient, draftID, "R")
		if err != nil {
			t.Fatalf("%s R card CreateWith failed: %v", tc.name, err)
		}
		pathPart, _, _ := strings.Cut(out.URL, "#")
		tok := strings.TrimPrefix(pathPart, "https://approve.example.invalid/r/")
		lh, err := approval.LinkHash(tok)
		if err != nil {
			t.Fatalf("%s LinkHash(%q): %v", tc.name, tok, err)
		}
		loaded, found, err := appr.ApprovalRequestGet(context.Background(), lh)
		if err != nil || !found {
			t.Fatalf("%s R card ApprovalRequestGet: found=%v err=%v", tc.name, found, err)
		}
		if _, err := approval.Build(loaded.DraftID, loaded.Channel, loaded.Kind, loaded.Target, loaded.Payload); err != nil {
			t.Errorf("%s loaded R card approval.Build failed: %v", tc.name, err)
		}
		_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": draftID})
	}
}

// MF2 & MF3: exact resolution for every selector, ambiguity, deleted docs,
// merged aliases, groups, hash binding across chats, render checks, log privacy,
// and full JID/digit leak scan across all responses and errors.
func TestBUI34_MF2_MF3_ResolutionRenderHashBindingAndLeakScan(t *testing.T) {
	e := newMCPEnv(t)
	e.r11Setup()
	e.enableWA()

	const (
		grpJID      = "120363000000000042@g.us"
		grpTok      = "00bf21d7000000000000000000000042"
		dmPhoneJID  = "15550100711@s.whatsapp.net"
		dmPhoneTok  = "aa112233445566778899aabbccddeeff"
		dmLIDJID    = "198765432100711@lid"
		dmLIDTok    = "bb112233445566778899aabbccddeeff"
		deletedJID  = "15550100712@s.whatsapp.net"
		deletedTok  = "cc112233445566778899aabbccddeeff"
		mergedJID   = "15550100713@s.whatsapp.net"
		mergedTok   = "dd112233445566778899aabbccddeeff"
		grpOnlyJID  = "120363000000000043@g.us"
		grpOnlyTok  = "ee112233445566778899aabbccddeeff"
		phoneOnlyJD = "15550100714@s.whatsapp.net"
		phoneOnlyTk = "ff112233445566778899aabbccddeeff"
	)

	// Group thread + live doc.
	e.bui34SeedWAThread(grpJID, grpTok)
	grpDoc := e.bui34SeedWADoc(grpJID, "gm1", "Family Group", nil, true, false)

	// Person 1: BOTH a phone chat and a LID chat -> ambiguous!
	pAmbig := e.bui34SeedPerson("Ambiguous Person")
	e.bui34SeedIdent(pAmbig, "whatsapp_jid", dmPhoneJID, true)
	e.bui34SeedIdent(pAmbig, "whatsapp_lid", dmLIDJID, false)
	e.bui34SeedWAThread(dmPhoneJID, dmPhoneTok)
	e.bui34SeedWAThread(dmLIDJID, dmLIDTok)
	dmDoc := e.bui34SeedWADoc(dmPhoneJID, "dm1", "Ambiguous Person", &pAmbig, false, false)
	e.bui34SeedWADoc(dmLIDJID, "lid1", "Ambiguous Person", &pAmbig, false, false)

	// Deleted chat: wa_threads row exists, but all docs are soft-deleted.
	e.bui34SeedWAThread(deletedJID, deletedTok)
	delDoc := e.bui34SeedWADoc(deletedJID, "del1", "Deleted Chat", nil, false, true)

	// Merged person: source merged into canonical; query canonical OR source -> resolves source's 1:1 chat.
	pSrc := e.bui34SeedPerson("Merged Source")
	pCanon := e.bui34SeedPerson("Merged Canonical")
	e.bui34SeedWAThread(mergedJID, mergedTok)
	e.bui34SeedWADoc(mergedJID, "mg1", "Merged Source", &pSrc, false, false)
	if _, err := e.adm.Pool.Exec(context.Background(),
		`INSERT INTO person_merges (from_person, into_person, origin, reason) VALUES ($1, $2, 'ingest', 'phone_match_docs_deferred')`,
		pSrc, pCanon); err != nil {
		t.Fatal(err)
	}

	// Person seen ONLY in a group chat -> recipient_not_found for person_id.
	pGroupOnly := e.bui34SeedPerson("Group Only Member")
	e.bui34SeedWAThread(grpOnlyJID, grpOnlyTok)
	e.bui34SeedWADoc(grpOnlyJID, "go1", "Some Group", &pGroupOnly, true, false)

	// Person with ONLY a phone identity (contacts) matching a live 1:1 chat -> resolves via rule (b).
	pPhone := e.bui34SeedPerson("Phone Card Person")
	e.bui34SeedIdent(pPhone, "phone", "+15550100714", false)
	e.bui34SeedWAThread(phoneOnlyJD, phoneOnlyTk)
	e.bui34SeedWADoc(phoneOnlyJD, "po1", "Phone Card Person", nil, false, false)

	buf := captureLogs(t)

	// 1. thread_id for group -> class B group_chat, masked GROUP render, get_draft matches.
	dGrp := e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", map[string]any{
		"recipient":       map[string]any{"thread_id": "wa:" + grpTok},
		"text":            "Hello group from thread_id",
		"idempotency_key": key(),
	})
	if dGrp.IsError || dGrp.str("risk_class") != "B" || fmt.Sprint(dGrp.Body["warnings"]) != "[group_chat]" {
		t.Fatalf("group thread_id draft: %s", dGrp.Raw)
	}
	assertNoWALeak(t, "group thread_id draft", dGrp.Raw)
	if dGrp.str("text") != "Hello group from thread_id" ||
		!strings.Contains(dGrp.str("render"), `WhatsApp GROUP "Family Group"`) ||
		!strings.Contains(dGrp.str("render"), "wa:00bf21d7") {
		t.Fatalf("group render missing expected fields: %s", dGrp.Raw)
	}
	rcptGrp, _ := dGrp.Body["recipient"].(map[string]any)
	if rcptGrp["kind"] != "GROUP" || rcptGrp["group_name"] != "Family Group" || rcptGrp["name_source"] != "chat_title" || rcptGrp["thread_id"] != "wa:"+grpTok {
		t.Fatalf("group recipient map: %v", rcptGrp)
	}

	// get_draft for WhatsApp draft returns masked recipient, text, render and no JID.
	gd := e.call(e.urlA, AshOwnerClient, "get_draft", map[string]any{"draft_id": dGrp.str("draft_id")})
	if gd.IsError || gd.str("text") != "Hello group from thread_id" || !strings.Contains(gd.str("render"), `WhatsApp GROUP "Family Group"`) {
		t.Fatalf("get_draft group: %s", gd.Raw)
	}
	assertNoWALeak(t, "get_draft group", gd.Raw)

	// Approve group draft with owner_words -> masked recipient, no chat_jid!
	owGrp := e.ownerWords(AshOwnerClient, dGrp)
	if owGrp.IsError || owGrp.str("code") != "ok" {
		t.Fatalf("owner_words group: %s", owGrp.Raw)
	}
	assertNoWALeak(t, "owner_words group", owGrp.Raw)
	_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": dGrp.str("draft_id")})

	// 2. reply_to_document_id (group doc & 1:1 doc): kind stays message, render says not a quoted reply.
	dDoc := e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", map[string]any{
		"reply_to_document_id": grpDoc.String(),
		"text":                 "Hello via group doc",
		"idempotency_key":      key(),
	})
	if dDoc.IsError || dDoc.str("risk_class") != "B" ||
		!strings.Contains(dDoc.str("render"), "new message to the chat of that document; not a quoted reply") ||
		!strings.Contains(dDoc.str("render"), `WhatsApp GROUP "Family Group"`) {
		t.Fatalf("reply_to_document_id group: %s", dDoc.Raw)
	}
	assertNoWALeak(t, "reply_to_document_id group", dDoc.Raw)
	_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": dDoc.str("draft_id")})

	// 3. Same text resolved to two different chats -> different content_sha256; cross-hash approve -> hash_mismatch.
	const sharedText = "Same text to two different chats"
	dChatA := e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", map[string]any{
		"recipient":       map[string]any{"thread_id": "wa:" + dmPhoneTok},
		"text":            sharedText,
		"idempotency_key": key(),
	})
	dChatB := e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", map[string]any{
		"recipient":       map[string]any{"thread_id": "wa:" + dmLIDTok},
		"text":            sharedText,
		"idempotency_key": key(),
	})
	if dChatA.IsError || dChatB.IsError {
		t.Fatalf("two chat drafts: %s / %s", dChatA.Raw, dChatB.Raw)
	}
	assertNoWALeak(t, "1:1 phone draft", dChatA.Raw)
	assertNoWALeak(t, "1:1 lid draft", dChatB.Raw)
	if dChatA.str("content_sha256") == dChatB.str("content_sha256") {
		t.Fatalf("identical hash for two different chats: %s", dChatA.str("content_sha256"))
	}
	if rA, _ := dChatA.Body["recipient"].(map[string]any); rA["handle"] != "****0711" || rA["kind"] != "1:1" {
		t.Fatalf("phone chat recipient: %v", rA)
	}
	if rB, _ := dChatB.Body["recipient"].(map[string]any); rB["handle"] != "lid" || rB["kind"] != "1:1" {
		t.Fatalf("lid chat recipient: %v", rB)
	}
	// Approve chatA with chatB's hash -> hash_mismatch.
	nowTS := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)
	mismatch := e.call(e.urlA, AshOwnerClient, "approve_with_owner_words", map[string]any{
		"draft_id":     dChatA.str("draft_id"),
		"content_hash": dChatB.str("content_sha256"),
		"words_at":     nowTS,
		"verified_by":  map[string]any{"ash_position": 8401, "timestamp": nowTS, "exact_words": "yes"},
	})
	if !mismatch.IsError || mismatch.str("error") != "hash_mismatch" {
		t.Fatalf("cross-hash approve: %s, want hash_mismatch", mismatch.Raw)
	}
	assertNoWALeak(t, "hash_mismatch err", mismatch.Raw)
	_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": dChatA.str("draft_id")})
	_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": dChatB.str("draft_id")})

	// 4. person_id: 1 chat (via phone identity rule b) -> ok; merged alias (canonical & source) -> ok.
	dPhonePerson := e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", map[string]any{
		"recipient":       map[string]any{"person_id": pPhone.String()},
		"text":            "Hi via phone identity",
		"idempotency_key": key(),
	})
	if dPhonePerson.IsError || !strings.Contains(dPhonePerson.str("render"), "****0714") {
		t.Fatalf("person_id phone rule: %s", dPhonePerson.Raw)
	}
	assertNoWALeak(t, "person_id phone", dPhonePerson.Raw)
	_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": dPhonePerson.str("draft_id")})

	for _, pid := range []uuid.UUID{pCanon, pSrc} {
		dMerged := e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", map[string]any{
			"recipient":       map[string]any{"person_id": pid.String()},
			"text":            "Hi merged person",
			"idempotency_key": key(),
		})
		if dMerged.IsError || !strings.Contains(dMerged.str("render"), "****0713") {
			t.Fatalf("merged person_id %s: %s", pid, dMerged.Raw)
		}
		assertNoWALeak(t, "merged person_id", dMerged.Raw)
		_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": dMerged.str("draft_id")})
	}

	// 5. person_id with LID chat + phone chat -> recipient_ambiguous with 2 masked candidates, NO JIDs.
	ambig := e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", map[string]any{
		"recipient":       map[string]any{"person_id": pAmbig.String()},
		"text":            "Hi ambiguous",
		"idempotency_key": key(),
	})
	if !ambig.IsError || ambig.str("error") != "recipient_ambiguous" {
		t.Fatalf("ambiguous person_id: %s", ambig.Raw)
	}
	assertNoWALeak(t, "recipient_ambiguous", ambig.Raw)
	cands, _ := ambig.Body["candidates"].([]any)
	if len(cands) != 2 {
		t.Fatalf("candidates len = %d, want 2: %s", len(cands), ambig.Raw)
	}
	handles := map[string]bool{}
	tokens := map[string]bool{}
	for _, c := range cands {
		cm, _ := c.(map[string]any)
		handles[fmt.Sprint(cm["handle"])] = true
		tokens[fmt.Sprint(cm["thread_id"])] = true
		if _, hasJID := cm["chat_jid"]; hasJID {
			t.Fatalf("candidate leaked chat_jid: %v", cm)
		}
	}
	if !handles["****0711"] || !handles["lid"] || !tokens["wa:"+dmPhoneTok] || !tokens["wa:"+dmLIDTok] {
		t.Fatalf("candidates unexpected: %v", cands)
	}

	// 6. Failure cases (MF3):
	badCases := []struct {
		name string
		args map[string]any
		want string
	}{
		{"malformed thread_id", map[string]any{"recipient": map[string]any{"thread_id": "wa:nothex"}, "text": "x", "idempotency_key": key()}, "invalid_argument"},
		{"uppercase thread_id", map[string]any{"recipient": map[string]any{"thread_id": "wa:" + strings.ToUpper(grpTok)}, "text": "x", "idempotency_key": key()}, "invalid_argument"},
		{"unknown thread_id", map[string]any{"recipient": map[string]any{"thread_id": "wa:00000000000000000000000000000099"}, "text": "x", "idempotency_key": key()}, "recipient_not_found"},
		{"thread_id all docs deleted", map[string]any{"recipient": map[string]any{"thread_id": "wa:" + deletedTok}, "text": "x", "idempotency_key": key()}, "recipient_not_found"},
		{"deleted reply_to_document_id", map[string]any{"reply_to_document_id": delDoc.String(), "text": "x", "idempotency_key": key()}, "recipient_not_found"},
		{"non-whatsapp reply_to_document_id", map[string]any{"reply_to_document_id": e.srcs["alice"], "text": "x", "idempotency_key": key()}, "recipient_not_found"},
		{"malformed reply_to_document_id", map[string]any{"reply_to_document_id": "not-a-uuid", "text": "x", "idempotency_key": key()}, "invalid_argument"},
		{"recipient + reply_to_document_id", map[string]any{"recipient": map[string]any{"thread_id": "wa:" + grpTok}, "reply_to_document_id": dmDoc.String(), "text": "x", "idempotency_key": key()}, "invalid_argument"},
		{"empty recipient + reply_to_document_id", map[string]any{"recipient": map[string]any{}, "reply_to_document_id": dmDoc.String(), "text": "x", "idempotency_key": key()}, "invalid_argument"},
		{"no selector at all", map[string]any{"text": "x", "idempotency_key": key()}, "invalid_argument"},
		{"two recipient fields", map[string]any{"recipient": map[string]any{"thread_id": "wa:" + grpTok, "chat_jid": grpJID}, "text": "x", "idempotency_key": key()}, "invalid_argument"},
		{"group_name still refused", map[string]any{"recipient": map[string]any{"group_name": "Family Group"}, "text": "x", "idempotency_key": key()}, "recipient_form_unsupported"},
		{"person only in groups", map[string]any{"recipient": map[string]any{"person_id": pGroupOnly.String()}, "text": "x", "idempotency_key": key()}, "recipient_not_found"},
		{"malformed person_id", map[string]any{"recipient": map[string]any{"person_id": "not-uuid"}, "text": "x", "idempotency_key": key()}, "invalid_argument"},
	}
	for _, tc := range badCases {
		r := e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", tc.args)
		if !r.IsError || r.str("error") != tc.want {
			t.Errorf("%s: got %s, want error %q", tc.name, r.Raw, tc.want)
		}
		assertNoWALeak(t, tc.name, r.Raw)
	}

	// 7. Raw chat_jid and phone_e164 inputs also return masked render with zero JID/number leak.
	for _, rcpt := range []map[string]any{{"chat_jid": dmPhoneJID}, {"phone_e164": "+15550100711"}} {
		r := e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", map[string]any{
			"recipient": rcpt, "text": "Raw input still masked", "idempotency_key": key(),
		})
		if r.IsError || !strings.Contains(r.str("render"), "****0711") {
			t.Fatalf("raw input %v: %s", rcpt, r.Raw)
		}
		assertNoWALeak(t, fmt.Sprintf("raw %v", rcpt), r.Raw)
		_ = e.call(e.urlA, AshOwnerClient, "cancel_draft", map[string]any{"draft_id": r.str("draft_id")})
	}

	// 8. Logs carry selector kinds, never JIDs, numbers, or message text (MF8).
	logs := buf.String()
	for _, want := range []string{"thread_id", "document_id", "person_id", "chat_jid", "phone"} {
		if !strings.Contains(logs, want) {
			t.Errorf("logs missing selector kind %q", want)
		}
	}
	for _, leak := range []string{grpJID, dmPhoneJID, dmLIDJID, "15550100711", "15550100713", "15550100714", "120363000000000042", "Hello group from thread_id"} {
		if strings.Contains(logs, leak) {
			t.Errorf("logs leaked %q:\n%s", leak, logs)
		}
	}
}

// MF7 & MF2: MCP approve_with_owner_words batch mode (2 and 3 drafts, mixed
// channels, replay, validation, fail_index, zero JID/number leaks).
func TestBUI34_MF7_MCPBatchOwnerWordsAndToolDescriptions(t *testing.T) {
	e := newMCPEnv(t)
	e.r11Setup()
	e.enableWA()

	const (
		grpJID = "120363000000000055@g.us"
		grpTok = "11223344556677889900aabbccddeeff"
		dmJID  = "15550100755@s.whatsapp.net"
		dmTok  = "22334455667788990011aabbccddeeff"
	)
	e.bui34SeedWAThread(grpJID, grpTok)
	e.bui34SeedWADoc(grpJID, "b1", "Family Group", nil, true, false)
	e.bui34SeedWAThread(dmJID, dmTok)
	e.bui34SeedWADoc(dmJID, "b2", "Alice Example", nil, false, false)

	d1 := e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", map[string]any{
		"recipient": map[string]any{"thread_id": "wa:" + grpTok}, "text": "Batch message one", "idempotency_key": key(),
	})
	d2 := e.call(e.urlA, AshOwnerClient, "draft_whatsapp_message", map[string]any{
		"recipient": map[string]any{"thread_id": "wa:" + dmTok}, "text": "Batch message two", "idempotency_key": key(),
	})
	d3 := e.draft(AshOwnerClient, "alice", nil) // email class A
	if d1.IsError || d2.IsError || d3.IsError {
		t.Fatalf("seed drafts: %s / %s / %s", d1.Raw, d2.Raw, d3.Raw)
	}
	nowTS := time.Now().UTC().Truncate(time.Second).Format(time.RFC3339)

	// Invalid shapes: both single and batch, empty batch, 4 drafts, duplicate ids.
	for _, tc := range []struct {
		name string
		args map[string]any
	}{
		{"both single and drafts", map[string]any{
			"draft_id": d1.str("draft_id"), "content_hash": d1.str("content_sha256"),
			"drafts":      []map[string]any{{"draft_id": d1.str("draft_id"), "content_hash": d1.str("content_sha256")}},
			"words_at":    nowTS,
			"verified_by": map[string]any{"ash_position": 8500, "timestamp": nowTS, "exact_words": "send"},
		}},
		{"neither single nor drafts", map[string]any{
			"words_at":    nowTS,
			"verified_by": map[string]any{"ash_position": 8500, "timestamp": nowTS, "exact_words": "send"},
		}},
		{"empty drafts", map[string]any{
			"drafts":      []map[string]any{},
			"words_at":    nowTS,
			"verified_by": map[string]any{"ash_position": 8500, "timestamp": nowTS, "exact_words": "send"},
		}},
		{"4 drafts", map[string]any{
			"drafts": []map[string]any{
				{"draft_id": d1.str("draft_id"), "content_hash": d1.str("content_sha256")},
				{"draft_id": d2.str("draft_id"), "content_hash": d2.str("content_sha256")},
				{"draft_id": d3.str("draft_id"), "content_hash": d3.str("content_sha256")},
				{"draft_id": uuid.NewString(), "content_hash": strings.Repeat("a", 64)},
			},
			"words_at":    nowTS,
			"verified_by": map[string]any{"ash_position": 8500, "timestamp": nowTS, "exact_words": "send"},
		}},
		{"duplicate draft_ids", map[string]any{
			"drafts": []map[string]any{
				{"draft_id": d1.str("draft_id"), "content_hash": d1.str("content_sha256")},
				{"draft_id": d1.str("draft_id"), "content_hash": d1.str("content_sha256")},
			},
			"words_at":    nowTS,
			"verified_by": map[string]any{"ash_position": 8500, "timestamp": nowTS, "exact_words": "send"},
		}},
	} {
		r := e.call(e.urlA, AshOwnerClient, "approve_with_owner_words", tc.args)
		if !r.IsError || r.str("error") != "invalid_argument" {
			t.Errorf("%s: got %s, want invalid_argument", tc.name, r.Raw)
		}
		assertNoWALeak(t, tc.name, r.Raw)
	}

	// Stale hash at index 2 -> fail_index=2, hash_mismatch, NONE approved.
	badHash := e.call(e.urlA, AshOwnerClient, "approve_with_owner_words", map[string]any{
		"drafts": []map[string]any{
			{"draft_id": d1.str("draft_id"), "content_hash": d1.str("content_sha256")},
			{"draft_id": d2.str("draft_id"), "content_hash": strings.Repeat("f", 64)},
			{"draft_id": d3.str("draft_id"), "content_hash": d3.str("content_sha256")},
		},
		"words_at":    nowTS,
		"verified_by": map[string]any{"ash_position": 8501, "timestamp": nowTS, "exact_words": "Send all three"},
	})
	if !badHash.IsError || badHash.str("error") != "hash_mismatch" || badHash.Body["fail_index"] != float64(2) {
		t.Fatalf("badHash: %s", badHash.Raw)
	}
	assertNoWALeak(t, "batch badHash", badHash.Raw)
	for _, d := range []toolResp{d1, d2, d3} {
		if st := e.waState(d.str("draft_id")); st != "draft" {
			t.Fatalf("draft %s moved to %s on failed batch", d.str("draft_id"), st)
		}
	}

	// Valid batch of 3 (mixed WhatsApp group + WhatsApp 1:1 + email).
	batchArgs := map[string]any{
		"drafts": []map[string]any{
			{"draft_id": d1.str("draft_id"), "content_hash": d1.str("content_sha256")},
			{"draft_id": d2.str("draft_id"), "content_hash": d2.str("content_sha256")},
			{"draft_id": d3.str("draft_id"), "content_hash": d3.str("content_sha256")},
		},
		"words_at":    nowTS,
		"verified_by": map[string]any{"ash_position": 8502, "timestamp": nowTS, "exact_words": "Send all three"},
	}
	okBatch := e.call(e.urlA, AshOwnerClient, "approve_with_owner_words", batchArgs)
	if okBatch.IsError || okBatch.Body["ok"] != true || okBatch.str("code") != "ok" {
		t.Fatalf("batch 3 approve: %s", okBatch.Raw)
	}
	assertNoWALeak(t, "batch 3 ok", okBatch.Raw)
	results, _ := okBatch.Body["results"].([]any)
	if len(results) != 3 {
		t.Fatalf("batch 3 results len = %d: %s", len(results), okBatch.Raw)
	}
	// Email keeps address; WhatsApp keeps masked render (no chat_jid).
	r2Map, _ := results[2].(map[string]any)
	if r2Map["channel"] != "email" || !strings.Contains(fmt.Sprint(r2Map["recipients"]), aliceAddr) {
		t.Fatalf("batch email result: %v", r2Map)
	}

	// Idempotent replay of identical batch -> code "replay", still 3 approvals total.
	replay := e.call(e.urlA, AshOwnerClient, "approve_with_owner_words", batchArgs)
	if replay.IsError || replay.Body["ok"] != true || replay.str("code") != "replay" {
		t.Fatalf("batch 3 replay: %s", replay.Raw)
	}
	assertNoWALeak(t, "batch 3 replay", replay.Raw)
	if n := e.count(`SELECT count(*) FROM outbox.approvals WHERE owner_words->>'ash_position' = '8502'`); n != 3 {
		t.Fatalf("approvals count after replay = %d, want 3", n)
	}

	// Tool descriptions (MF9 / Part C).
	_, listRaw := rpc(t, e.urlA, e.tokens[AshOwnerClient], `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`)
	for _, want := range []string{
		"recipient.thread_id",
		"reply_to_document_id",
		"recipient.person_id",
		"recipient_ambiguous",
		"not a quoted reply",
		"WhatsApp GROUP messages",
		"drafts[]",
		"ONE combined render",
		"within 60 minutes",
		"cancelled drafts never",
	} {
		if !strings.Contains(listRaw, want) {
			t.Errorf("tools/list missing %q", want)
		}
	}
}
