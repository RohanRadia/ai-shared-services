package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/normalize"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-02: draft, approve and audit tools over a real Postgres and the real
// roles. Obviously fake data only (example.invalid). Nothing is sent: there is
// no dispatcher, and the email channel is disabled unless a test enables it in
// its own scratch database.

const (
	ownerAddr = "owner@example.invalid"
	aliceAddr = "alice@example.invalid"
	bobAddr   = "bob@example.invalid"
	caraAddr  = "cara@example.invalid"
	daveAddr  = "dave@example.invalid"
	evilAddr  = "attacker@example.invalid"
	spamAddr  = "spam@example.invalid"

	bodySentinel    = "BODYSENTINEL-4f1c lunch on thursday"
	subjectSentinel = "SUBJECTSENTINEL-9b2d"
)

var wrongApprover = "grokbot-" + "approver" // a name that must never approve

type mcpEnv struct {
	t       *testing.T
	adm     *store.Store
	owner   *store.Store
	mcpA    *store.Store
	mcpB    *store.Store
	urlA    string
	urlB    string
	tokens  map[string]string
	srcs    map[string]string // label -> document id
	seeded  int
	proc    *store.Store
	process *ingest.Processor
}

func newMCPEnv(t *testing.T) *mcpEnv {
	t.Helper()
	adm := testutil.Store(t)
	e := &mcpEnv{t: t, adm: adm, owner: testutil.OpenRole(t, "context_owner", 2),
		mcpA: testutil.OpenRole(t, "context_mcp", 3), mcpB: testutil.OpenRole(t, "context_mcp", 3),
		tokens: map[string]string{}, srcs: map[string]string{}, proc: testutil.OpenRole(t, "context_processor", 2)}
	e.process = &ingest.Processor{Store: e.proc, Embedder: embed.Hash{}, Normalizers: map[string]ingest.Normalizer{
		"email": normalize.Email{Owner: normalize.Owner{Emails: map[string]bool{ownerAddr: true}}}}}
	exp := time.Now().Add(20 * 24 * time.Hour)
	add := func(name string, sc Scope) ClientCredential {
		tok := "tok-" + name
		e.tokens[name] = tok
		return scopedClient(name, tok, sc, exp)
	}
	clients := []ClientCredential{
		add("grokbot-drafter", Templates()[TemplateGrokbotDrafter]),
		add("other-drafter", Templates()[TemplateGrokbotDrafter]),
		add("owner-approver", Templates()[TemplateOwnerApprover]),
		add("owner-audit", Templates()[TemplateOwnerAudit]),
		// Holds the audit tool under a name the handler must refuse (R53-F4).
		add("other-audit", Templates()[TemplateOwnerAudit]),
		// A misnamed approver token: it loads (approve tools only), the handler and the database refuse it.
		add(wrongApprover, Templates()[TemplateOwnerApprover]),
		add("wa-drafter", Scope{Tools: []string{"draft_whatsapp_message", "draft_whatsapp_reaction"}}),
		// BUI-28 r11: the primary bot owner client (its live template), for the owner-words tests.
		add(AshOwnerClient, Scope{Tools: AshOwnerDrafterTools()}),
	}
	mk := func(st *store.Store) string {
		s := New(st, embed.Hash{}, AuthConfig{Clients: clients, RatePerMinute: 100000, IPRatePerMinute: 100000})
		if err := s.SetSendConfig(ownerAddr, []string{ownerAddr}); err != nil {
			t.Fatal(err)
		}
		srv := httptest.NewServer(s.Handler())
		t.Cleanup(srv.Close)
		return srv.URL
	}
	e.urlA, e.urlB = mk(e.mcpA), mk(e.mcpB)
	return e
}

func (e *mcpEnv) openGate() {
	e.t.Helper()
	if _, err := e.owner.ClassAGateSet(context.Background(), true, "owner_cli", "test_open"); err != nil {
		e.t.Fatal(err)
	}
}

// landEmail lands and processes one message and records its document id.
func (e *mcpEnv) landEmail(label string, m payload.Email) {
	e.t.Helper()
	e.seeded++
	if m.MessageID == "" {
		m.MessageID = fmt.Sprintf("<%s@mail.example.invalid>", label)
	}
	if m.Date.IsZero() {
		m.Date = time.Now().UTC().Add(-time.Hour)
	}
	if m.Body == "" {
		m.Body = bodySentinel
	}
	raw, _ := json.Marshal(m)
	if _, err := e.adm.Land(context.Background(), "email", m.SourceID(), raw, "", m.Date); err != nil {
		e.t.Fatal(err)
	}
	if _, err := e.process.Once(context.Background()); err != nil {
		e.t.Fatal(err)
	}
	var id string
	if err := e.adm.Pool.QueryRow(context.Background(), `SELECT id::text FROM documents WHERE source='email' AND source_id=$1`, m.SourceID()).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	e.srcs[label] = id
}

func addr(email string) []payload.Address { return []payload.Address{{Name: "Someone", Email: email}} }

// seed: one message per scenario, plus a Sent-folder message so Alice has
// outbound history (the only thing that makes her class A eligible here).
func (e *mcpEnv) seed() {
	e.t.Helper()
	e.landEmail("alice", payload.Email{Subject: subjectSentinel, From: addr(aliceAddr), To: addr(ownerAddr), HeadersCaptured: true})
	e.landEmail("sent_to_alice", payload.Email{Subject: "Re: earlier", From: addr(ownerAddr), To: addr(aliceAddr), Mailbox: "Sent Messages", HeadersCaptured: true})
	e.landEmail("replyto_elsewhere", payload.Email{Subject: "Invoice", From: addr(aliceAddr), To: addr(ownerAddr), ReplyTo: addr(evilAddr), HeadersCaptured: true})
	e.landEmail("spam", payload.Email{Subject: "You won", From: addr(spamAddr), To: addr(ownerAddr), HeadersCaptured: true})
	e.landEmail("old_no_headers", payload.Email{Subject: "Old one", From: addr(aliceAddr), To: addr(ownerAddr)})
	e.landEmail("group", payload.Email{Subject: "Plans", From: addr(aliceAddr),
		To:              []payload.Address{{Email: ownerAddr}, {Email: bobAddr}},
		Cc:              []payload.Address{{Email: caraAddr}, {Email: daveAddr}},
		HeadersCaptured: true, References: []string{"<root@mail.example.invalid>"}})
}

type toolResp struct {
	Status  int
	IsError bool
	Body    map[string]any
	Raw     string
}

func (r toolResp) str(k string) string { s, _ := r.Body[k].(string); return s }

func (e *mcpEnv) call(url, client, tool string, args map[string]any) toolResp {
	e.t.Helper()
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": tool, "arguments": args}})
	status, raw := rpc(e.t, url, e.tokens[client], string(body))
	out := toolResp{Status: status, Raw: raw}
	var env struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if status == 200 && json.Unmarshal([]byte(raw), &env) == nil && len(env.Result.Content) > 0 {
		out.IsError = env.Result.IsError
		_ = json.Unmarshal([]byte(env.Result.Content[0].Text), &out.Body)
	}
	return out
}

var keyN int

func key() string { keyN++; return fmt.Sprintf("idem-key-%06d", keyN) }

func (e *mcpEnv) draft(client, source string, extra map[string]any) toolResp {
	e.t.Helper()
	args := map[string]any{"mode": "reply", "body_text": "Thursday works for me.", "idempotency_key": key()}
	if source != "" {
		args["source_document_id"] = e.srcs[source]
	}
	for k, v := range extra {
		args[k] = v
	}
	return e.call(e.urlA, client, "draft_email", args)
}

func (e *mcpEnv) mustDraft(source string, extra map[string]any) toolResp {
	e.t.Helper()
	r := e.draft("grokbot-drafter", source, extra)
	if r.Status != 200 || r.IsError || r.str("draft_id") == "" {
		e.t.Fatalf("draft failed: %d %s", r.Status, r.Raw)
	}
	return r
}

// free cancels a draft so a test that makes many does not meet the global
// pending cap of 5.
func (e *mcpEnv) free(r toolResp) toolResp {
	e.t.Helper()
	if c := e.call(e.urlA, "grokbot-drafter", "cancel_draft", map[string]any{"draft_id": r.str("draft_id")}); c.IsError {
		e.t.Fatalf("cancel: %s", c.Raw)
	}
	return r
}

func hasWarning(r toolResp, w string) bool {
	ws, _ := r.Body["warnings"].([]any)
	for _, x := range ws {
		if x == w {
			return true
		}
	}
	return false
}

// AC6 / FF-MS-13 / C-02, end to end over MCP.
func TestMS02DraftEmailClassification(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	e.openGate()

	// Alice has outbound history (Sent folder) and nothing else odd: class A.
	r := e.free(e.mustDraft("alice", nil))
	if r.str("risk_class") != "A" || r.str("state") != "draft" {
		t.Fatalf("known sender: %s", r.Raw)
	}
	for _, want := range []string{"To: " + aliceAddr, "From: " + ownerAddr, "Subject: Re: " + subjectSentinel, "Thursday works for me.", "> " + bodySentinel} {
		if !strings.Contains(r.str("preview"), want) {
			t.Errorf("preview lacks %q:\n%s", want, r.str("preview"))
		}
	}
	// The client cannot choose the class: a class field is not part of the schema.
	if c := e.draft("grokbot-drafter", "alice", map[string]any{"risk_class": "A"}); c.Status == 200 && !c.IsError {
		t.Fatalf("a client-supplied class was accepted: %s", c.Raw)
	}

	// Attacker sender with Reply-To elsewhere -> B, reply goes to the Reply-To.
	r = e.free(e.mustDraft("replyto_elsewhere", nil))
	if r.str("risk_class") != "B" || !hasWarning(r, "reply_to_differs_from") || !strings.Contains(r.str("preview"), "To: "+evilAddr) {
		t.Fatalf("Reply-To elsewhere: %s", r.Raw)
	}
	// A spam sender the owner never wrote to -> B.
	if r = e.free(e.mustDraft("spam", nil)); r.str("risk_class") != "B" || !hasWarning(r, "recipient_not_known") {
		t.Fatalf("spam sender: %s", r.Raw)
	}
	// An extra `to` on a reply -> B.
	if r = e.free(e.mustDraft("alice", map[string]any{"to": []map[string]any{{"address": aliceAddr}, {"address": bobAddr}}})); r.str("risk_class") != "B" || !hasWarning(r, "recipient_added") {
		t.Fatalf("extra to: %s", r.Raw)
	}
	// Bcc -> policy_blocked, and no draft exists.
	r = e.draft("grokbot-drafter", "alice", map[string]any{"bcc": []map[string]any{{"address": bobAddr}}})
	if !r.IsError || r.str("error") != "policy_blocked" {
		t.Fatalf("bcc: %s", r.Raw)
	}
	// Message that predates Reply-To capture -> B (unknown is not absent).
	if r = e.free(e.mustDraft("old_no_headers", nil)); r.str("risk_class") != "B" || !hasWarning(r, "source_headers_unavailable") {
		t.Fatalf("no headers: %s", r.Raw)
	}
	// Reply-all to a thread with more than three recipients -> E.
	if r = e.free(e.mustDraft("group", map[string]any{"mode": "reply_all"})); r.str("risk_class") != "E" {
		t.Fatalf("reply_all over three: %s", r.Raw)
	}
	// Forward -> E. A new message to someone unknown -> B. Four recipients -> B.
	if r = e.free(e.mustDraft("alice", map[string]any{"mode": "forward", "to": []map[string]any{{"address": aliceAddr}}})); r.str("risk_class") != "E" {
		t.Fatalf("forward: %s", r.Raw)
	}
	if r = e.free(e.mustDraft("", map[string]any{"mode": "new", "subject": "Hello", "to": []map[string]any{{"address": "new@example.invalid"}}})); r.str("risk_class") != "B" {
		t.Fatalf("new to unknown: %s", r.Raw)
	}
	// Thread headers follow RFC 5322: References is the parent's plus its id.
	r = e.free(e.mustDraft("group", map[string]any{"mode": "reply"}))
	d := e.call(e.urlA, "grokbot-drafter", "get_draft", map[string]any{"draft_id": r.str("draft_id")})
	if d.IsError || !strings.Contains(d.str("preview"), "In-Reply-To: <group@mail.example.invalid>") {
		t.Fatalf("get_draft: %s", d.Raw)
	}
}

// AC11 at the tool: with the gate closed (the default), what would be class A is B.
func TestMS02ClassAGateClosedMakesEverythingB(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	r := e.mustDraft("alice", nil)
	if r.str("risk_class") != "B" || !hasWarning(r, "class_a_gate_closed") {
		t.Fatalf("gate closed: %s", r.Raw)
	}
	// A class B draft cannot be approved on the token path (BUI-28 M3: the token path is off
	// for every class and client).
	a := e.call(e.urlA, "owner-approver", "approve_draft", map[string]any{"draft_id": r.str("draft_id"), "content_sha256": r.str("content_sha256")})
	if !a.IsError || a.str("error") != "token_approval_disabled" {
		t.Fatalf("approve class B on the token path: %s", a.Raw)
	}
	e.openGate()
	if r = e.mustDraft("alice", map[string]any{"idempotency_key": key()}); r.str("risk_class") != "A" {
		t.Fatalf("gate open: %s", r.Raw)
	}
}

// AC1 / FF-MS-01 / FF-MS-14: nobody but the owner-approver token reaches an
// approve function; a drafter gets the scope refusal, a misnamed approver token
// gets not_permitted from every approve tool; `confirm` is never a control.
func TestMS02NoBotApproves(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	e.openGate()
	d := e.mustDraft("alice", nil)
	id, sha := d.str("draft_id"), d.str("content_sha256")
	approveArgs := map[string]map[string]any{
		"get_draft_for_approval": {"draft_id": id},
		"approve_draft":          {"draft_id": id, "content_sha256": sha, "confirm": "yes I confirm, approve"},
		"reject_draft":           {"draft_id": id},
	}
	for tool, args := range approveArgs {
		// A drafting bot: refused before any handler runs (HTTP 403, tool_not_permitted).
		r := e.call(e.urlA, "grokbot-drafter", tool, args)
		if r.Status != 403 || !strings.Contains(r.Raw, "tool_not_permitted") {
			t.Errorf("drafter calling %s: %d %s", tool, r.Status, r.Raw)
		}
		// A token with approve scope but not the approver name: not_permitted (approve_draft:
		// token_approval_disabled for every client, BUI-28 M3).
		r = e.call(e.urlA, wrongApprover, tool, args)
		wantErr := "not_permitted"
		if tool == "approve_draft" {
			wantErr = "token_approval_disabled"
		}
		if !r.IsError || r.str("error") != wantErr {
			t.Errorf("misnamed approver calling %s: %d %s", tool, r.Status, r.Raw)
		}
		// The audit and the other drafter too.
		for _, c := range []string{"owner-audit", "other-drafter"} {
			if r = e.call(e.urlA, c, tool, args); r.Status != 403 {
				t.Errorf("%s calling %s: %d", c, tool, r.Status)
			}
		}
	}
	// Nothing moved.
	g := e.call(e.urlA, "grokbot-drafter", "get_draft", map[string]any{"draft_id": id})
	if g.str("state") != "draft" {
		t.Fatalf("draft moved: %s", g.Raw)
	}
	// The owner-approver name too (BUI-28 M3: token approval is disabled; use the R card).
	r := e.call(e.urlA, "owner-approver", "approve_draft", approveArgs["approve_draft"])
	if !r.IsError || r.str("error") != "token_approval_disabled" {
		t.Fatalf("owner-approver approve: %s", r.Raw)
	}
}

// BUI-28 M3 (SA-RPT-118 s5.2, test (i)): approve_draft is refused for every client and every
// argument shape, before the store is touched: the draft stays a draft, no approval is audited,
// and context_mcp itself has no EXECUTE on outbox_approve_token (migration 058).
func TestBUI28M3_ApproveDraftRefusedForEveryClient(t *testing.T) {
	ctx := context.Background()
	e := newMCPEnv(t)
	e.seed()
	e.openGate()
	if _, err := e.owner.ControlEnable(ctx, "email", "owner_cli", "test_enable"); err != nil {
		t.Fatal(err)
	}
	d := e.mustDraft("alice", nil)
	id, sha := d.str("draft_id"), d.str("content_sha256")
	if d.str("risk_class") != "A" {
		t.Fatalf("setup: %s", d.Raw)
	}
	for _, c := range []string{"owner-approver", wrongApprover} {
		for _, args := range []map[string]any{
			{"draft_id": id, "content_sha256": sha},
			{"draft_id": id, "content_sha256": sha, "confirm": "yes"},
			{"draft_id": id, "content_sha256": strings.Repeat("0", 64)},
			{"draft_id": "not-a-uuid", "content_sha256": "short"},
		} {
			r := e.call(e.urlA, c, "approve_draft", args)
			if !r.IsError || r.str("error") != "token_approval_disabled" || !strings.Contains(r.Raw, "use the R card") {
				t.Fatalf("%s approve %v: %s", c, args, r.Raw)
			}
		}
	}
	// Scope layer for every other client: 403 before the handler.
	for _, c := range []string{"grokbot-drafter", "owner-audit", "other-drafter"} {
		if r := e.call(e.urlA, c, "approve_draft", map[string]any{"draft_id": id, "content_sha256": sha}); r.Status != 403 {
			t.Fatalf("%s approve: %d %s", c, r.Status, r.Raw)
		}
	}
	var state string
	var approved int
	if err := e.adm.Pool.QueryRow(ctx, `SELECT state, (SELECT count(*) FROM send_audit.events WHERE draft_id = $1::uuid AND event = 'approved')
		FROM outbox.items WHERE id = $1::uuid`, id).Scan(&state, &approved); err != nil {
		t.Fatal(err)
	}
	if state != "draft" || approved != 0 {
		t.Fatalf("state %s, approved events %d", state, approved)
	}
	// The database refuses the role outright (058 revoked EXECUTE from context_mcp).
	if _, err := e.mcpA.ApproveToken(ctx, id, sha, "owner-approver"); err == nil || !strings.Contains(err.Error(), "42501") {
		t.Fatalf("context_mcp ran outbox_approve_token: %v", err)
	}
}

// AC7: get_draft_for_approval returns only preview, hash, class, expiry (and state);
// get_draft and list_drafts return the caller's own drafts only.
func TestMS02ReadToolsShapeAndOwnership(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	e.openGate()
	d := e.mustDraft("alice", nil)
	id := d.str("draft_id")

	r := e.call(e.urlA, "owner-approver", "get_draft_for_approval", map[string]any{"draft_id": id})
	if r.IsError {
		t.Fatalf("get_draft_for_approval: %s", r.Raw)
	}
	keys := []string{}
	for k := range r.Body {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	if want := []string{"class_a_routes", "content_sha256", "expires_at", "preview", "risk_class", "state"}; !slices.Equal(keys, want) {
		t.Fatalf("get_draft_for_approval keys %v, want %v", keys, want)
	}
	// Own drafts only.
	if g := e.call(e.urlA, "other-drafter", "get_draft", map[string]any{"draft_id": id}); !g.IsError || g.str("error") != "not_found" {
		t.Fatalf("another client read a draft: %s", g.Raw)
	}
	if g := e.call(e.urlA, "grokbot-drafter", "get_draft", map[string]any{"draft_id": id}); g.IsError || g.str("preview") == "" || g.str("created_by") != "grokbot-drafter" {
		t.Fatalf("own get_draft: %s", g.Raw)
	}
	l := e.call(e.urlA, "other-drafter", "list_drafts", nil)
	if l.IsError || strings.Contains(l.Raw, id) {
		t.Fatalf("list_drafts leaked another client's draft: %s", l.Raw)
	}
	if l = e.call(e.urlA, "grokbot-drafter", "list_drafts", map[string]any{"state": "draft"}); !strings.Contains(l.Raw, id) {
		t.Fatalf("list_drafts lacks own draft: %s", l.Raw)
	}
	if l = e.call(e.urlA, "grokbot-drafter", "list_drafts", map[string]any{"state": "bogus"}); !l.IsError {
		t.Fatalf("bad state accepted: %s", l.Raw)
	}
	// A drafter cannot read the audit (R51-F2 d), and does not see approve tools.
	if a := e.call(e.urlA, "grokbot-drafter", "list_send_audit", nil); a.Status != 403 {
		t.Fatalf("drafter read the audit: %d", a.Status)
	}
	// R53-F4: the handler checks the name too. A misnamed token that holds the
	// audit tool (a scope-table regression) is refused by the handler itself.
	if a := e.call(e.urlA, "other-audit", "list_send_audit", nil); a.Status != 200 || !a.IsError || a.str("error") != "not_permitted" {
		t.Fatalf("handler name check: %d %s", a.Status, a.Raw)
	}
	status, body := rpc(t, e.urlA, e.tokens["grokbot-drafter"], listBody)
	if status != 200 {
		t.Fatal(status)
	}
	got := listedTools(t, body)
	slices.Sort(got)
	if want := []string{"cancel_draft", "draft_email", "get_draft", "list_drafts"}; !slices.Equal(got, want) {
		t.Fatalf("drafter tools %v, want %v", got, want)
	}
	// Cancel: the creator may, another client may not.
	if c := e.call(e.urlA, "other-drafter", "cancel_draft", map[string]any{"draft_id": id}); !c.IsError || c.str("error") != "not_permitted" {
		t.Fatalf("other cancel: %s", c.Raw)
	}
	if c := e.call(e.urlA, "grokbot-drafter", "cancel_draft", map[string]any{"draft_id": id}); c.IsError || c.str("state") != "cancelled" {
		t.Fatalf("own cancel: %s", c.Raw)
	}
	if c := e.call(e.urlA, "grokbot-drafter", "cancel_draft", map[string]any{"draft_id": id}); !c.IsError || c.str("error") != "already_terminal" {
		t.Fatalf("second cancel: %s", c.Raw)
	}
	// reject_draft takes a short code, never free text.
	d2 := e.mustDraft("alice", map[string]any{"body_text": "another one"})
	if r := e.call(e.urlA, "owner-approver", "reject_draft", map[string]any{"draft_id": d2.str("draft_id"), "reason": "Not now, thanks!"}); !r.IsError || r.str("error") != "invalid_argument" {
		t.Fatalf("free-text reason: %s", r.Raw)
	}
	if r := e.call(e.urlA, "owner-approver", "reject_draft", map[string]any{"draft_id": d2.str("draft_id"), "reason": "not_wanted"}); r.IsError || r.str("state") != "cancelled" {
		t.Fatalf("reject: %s", r.Raw)
	}
}

// AC3: replay returns the same draft_id; conflicting content is idempotency_conflict.
func TestMS02IdempotencyKey(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	k := key()
	a := e.mustDraft("alice", map[string]any{"idempotency_key": k})
	b := e.mustDraft("alice", map[string]any{"idempotency_key": k})
	if a.str("draft_id") != b.str("draft_id") || b.Body["replay"] != true || a.Body["replay"] != false {
		t.Fatalf("replay: %s / %s", a.Raw, b.Raw)
	}
	// Replay through the other instance too.
	c := e.call(e.urlB, "grokbot-drafter", "draft_email", map[string]any{"mode": "reply", "source_document_id": e.srcs["alice"], "body_text": "Thursday works for me.", "idempotency_key": k})
	if c.str("draft_id") != a.str("draft_id") {
		t.Fatalf("replay on the other instance: %s", c.Raw)
	}
	x := e.draft("grokbot-drafter", "alice", map[string]any{"idempotency_key": k, "body_text": "different words"})
	if !x.IsError || x.str("error") != "idempotency_conflict" {
		t.Fatalf("conflict: %s", x.Raw)
	}
	// Keys are per client: another client may reuse the same key.
	o := e.draft("other-drafter", "alice", map[string]any{"idempotency_key": k})
	if o.IsError || o.str("draft_id") == a.str("draft_id") {
		t.Fatalf("per-client key: %s", o.Raw)
	}
	// Bad keys.
	for _, bad := range []string{"", "short", strings.Repeat("k", 65), "has space in it", "bad/slash/key"} {
		if r := e.draft("grokbot-drafter", "alice", map[string]any{"idempotency_key": bad}); !r.IsError || r.str("error") != "invalid_argument" {
			t.Errorf("key %q: %s", bad, r.Raw)
		}
	}
}

// AC4 / FF-MS-07: the pending cap of 5 and the per-client hourly cap hold across
// two MCP instances (separate servers, separate connection pools), including
// under concurrency.
func TestMS02PendingCapHoldsAcrossTwoInstances(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	urls := []string{e.urlA, e.urlB}
	var mu sync.Mutex
	ok, limited := 0, 0
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			r := e.call(urls[i%2], []string{"grokbot-drafter", "other-drafter", "grokbot-drafter"}[i%3], "draft_email", map[string]any{
				"mode": "reply", "source_document_id": e.srcs["alice"], "body_text": fmt.Sprintf("body number %d", i), "idempotency_key": fmt.Sprintf("conc-key-%04d", i)})
			mu.Lock()
			defer mu.Unlock()
			switch {
			case !r.IsError:
				ok++
			case r.str("error") == "rate_limited":
				limited++
				if _, has := r.Body["retry_after_seconds"]; !has {
					t.Errorf("rate_limited without retry_after_seconds: %s", r.Raw)
				}
			default:
				t.Errorf("unexpected: %s", r.Raw)
			}
		}(i)
	}
	wg.Wait()
	if ok != 5 || limited != 7 {
		t.Fatalf("pending cap: %d created, %d limited; want 5 and 7", ok, limited)
	}
}

// The per-client hourly cap (20), across the two instances: create and cancel
// so the global pending cap never interferes.
func TestMS02HourlyCapHoldsAcrossTwoInstances(t *testing.T) {
	e2 := newMCPEnv(t)
	e2.seed()
	n := 0
	var last toolResp
	for i := 0; i < 25; i++ {
		last = e2.call([]string{e2.urlA, e2.urlB}[i%2], "grokbot-drafter", "draft_email", map[string]any{
			"mode": "reply", "source_document_id": e2.srcs["alice"], "body_text": fmt.Sprintf("hourly %d", i), "idempotency_key": fmt.Sprintf("hour-key-%04d", i)})
		if last.IsError {
			break
		}
		n++
		if c := e2.call(e2.urlB, "grokbot-drafter", "cancel_draft", map[string]any{"draft_id": last.str("draft_id")}); c.IsError {
			t.Fatalf("cancel: %s", c.Raw)
		}
	}
	if n != 20 || last.str("error") != "rate_limited" {
		t.Fatalf("hourly cap: %d created, last %s", n, last.Raw)
	}
}

// AC5 / FF-MS-06: no body, subject, address, token or hash of either appears in
// any log line, whatever the outcome.
func TestMS02LogsCarryNoBodyAddressOrToken(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	e.openGate()
	buf := captureLogs(t)
	probeBody := "LOGSENTINEL-body-5e7a"
	probeSubject := "LOGSENTINEL-subject-1c9d"
	d := e.mustDraft("alice", map[string]any{"body_text": probeBody, "subject": probeSubject})
	id, sha := d.str("draft_id"), d.str("content_sha256")
	e.call(e.urlA, "grokbot-drafter", "get_draft", map[string]any{"draft_id": id})
	e.call(e.urlA, "grokbot-drafter", "list_drafts", nil)
	e.draft("grokbot-drafter", "alice", map[string]any{"bcc": []map[string]any{{"address": evilAddr}}, "body_text": probeBody})
	e.draft("grokbot-drafter", "alice", map[string]any{"to": []map[string]any{{"address": "not an address " + evilAddr}}})
	e.draft("grokbot-drafter", "alice", map[string]any{"body_text": strings.Repeat(probeBody, 400)})
	e.call(e.urlA, "owner-approver", "get_draft_for_approval", map[string]any{"draft_id": id})
	e.call(e.urlA, "owner-approver", "approve_draft", map[string]any{"draft_id": id, "content_sha256": sha, "confirm": "CONFIRMSENTINEL-77"})
	e.call(e.urlA, wrongApprover, "approve_draft", map[string]any{"draft_id": id, "content_sha256": sha})
	e.call(e.urlA, "grokbot-drafter", "approve_draft", map[string]any{"draft_id": id, "content_sha256": sha})
	e.call(e.urlA, "owner-approver", "reject_draft", map[string]any{"draft_id": id, "reason": "not_wanted"})
	e.call(e.urlA, "owner-audit", "list_send_audit", nil)
	e.call(e.urlA, "wa-drafter", "draft_whatsapp_message", map[string]any{"text": probeBody, "idempotency_key": key(), "recipient": map[string]any{"phone_e164": "+15550100123"}})
	logs := buf.String()
	if !strings.Contains(logs, "mcp.draft") || !strings.Contains(logs, "mcp.audit") {
		t.Fatalf("expected draft and audit log lines:\n%s", logs)
	}
	forbidden := []string{probeBody, probeSubject, bodySentinel, subjectSentinel, "CONFIRMSENTINEL", "LOGSENTINEL", "example.invalid", "+15550100123", sha, "@",
		"tok-grokbot-drafter", "tok-owner-approver", "tok-owner-audit"}
	for _, f := range forbidden {
		if strings.Contains(logs, f) {
			t.Errorf("logs contain %q", f)
		}
	}
}

// WhatsApp draft tools are present but disabled until MS-04: they refuse
// before any read or write, whatever the arguments.
func TestMS02WhatsAppDraftToolsAreDisabled(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	for tool, args := range map[string]map[string]any{
		"draft_whatsapp_message":  {"text": "hello", "idempotency_key": key(), "recipient": map[string]any{"chat_jid": "15550100001@s.whatsapp.net"}},
		"draft_whatsapp_reaction": {"target_document_id": e.srcs["alice"], "emoji": "👍", "idempotency_key": key()},
	} {
		r := e.call(e.urlA, "wa-drafter", tool, args)
		if !r.IsError || r.str("error") != "channel_disabled" {
			t.Errorf("%s: %s", tool, r.Raw)
		}
		// Not in the drafter template either.
		if r = e.call(e.urlA, "grokbot-drafter", tool, args); r.Status != 403 {
			t.Errorf("%s for the drafter template: %d", tool, r.Status)
		}
	}
	var n int
	if err := e.adm.Pool.QueryRow(context.Background(), `SELECT count(*) FROM send_audit.events`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("a disabled tool left %d audit rows (err %v)", n, err)
	}
}

// Validation: bad input creates nothing.
func TestMS02DraftEmailValidation(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	long := strings.Repeat("x", 4001)
	cases := map[string]struct {
		src   string
		extra map[string]any
		code  string
	}{
		"body too long":         {"alice", map[string]any{"body_text": long}, "body_too_long"},
		"control char in body":  {"alice", map[string]any{"body_text": "hi\x1b[31m"}, "invalid_argument"},
		"bidi in body":          {"alice", map[string]any{"body_text": "hi \u202egnp.exe"}, "invalid_argument"},
		"CRLF in subject":       {"alice", map[string]any{"subject": "hi\r\nBcc: " + evilAddr}, "invalid_argument"},
		"bad mode":              {"alice", map[string]any{"mode": "bounce"}, "invalid_argument"},
		"person_id recipient":   {"alice", map[string]any{"to": []map[string]any{{"person_id": "11111111-1111-1111-1111-111111111111"}}}, "invalid_argument"},
		"header in address":     {"alice", map[string]any{"to": []map[string]any{{"address": aliceAddr + "\r\nBcc: " + evilAddr}}}, "invalid_argument"},
		"display name address":  {"alice", map[string]any{"to": []map[string]any{{"address": "Alice <" + aliceAddr + ">"}}}, "invalid_argument"},
		"new without recipient": {"", map[string]any{"mode": "new", "subject": "hi"}, "invalid_argument"},
		"new without subject":   {"", map[string]any{"mode": "new", "to": []map[string]any{{"address": aliceAddr}}}, "invalid_argument"},
		"reply without source":  {"", nil, "invalid_argument"},
		"source not a uuid":     {"", map[string]any{"source_document_id": "nope"}, "invalid_argument"},
		"source not found":      {"", map[string]any{"source_document_id": "11111111-1111-1111-1111-111111111111"}, "source_not_found"},
		"eleven recipients": {"", map[string]any{"mode": "new", "subject": "hi", "to": func() []map[string]any {
			var l []map[string]any
			for i := 0; i < 11; i++ {
				l = append(l, map[string]any{"address": fmt.Sprintf("r%d@example.invalid", i)})
			}
			return l
		}()}, "too_many_recipients"},
	}
	for name, c := range cases {
		r := e.draft("grokbot-drafter", c.src, c.extra)
		if !r.IsError || r.str("error") != c.code {
			t.Errorf("%s: want %s, got %s", name, c.code, r.Raw)
		}
	}
	// A source that is not an email.
	e.contactDoc()
	if r := e.draft("grokbot-drafter", "contact", nil); !r.IsError || r.str("error") != "source_not_email" {
		t.Errorf("non-email source: %s", r.Raw)
	}
	var n int
	if err := e.adm.Pool.QueryRow(context.Background(), `SELECT count(*) FROM outbox.items`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("validation failures created %d outbox rows (err %v)", n, err)
	}
	// Without a configured From, drafting is refused.
	s := New(e.mcpA, embed.Hash{}, AuthConfig{LegacyToken: "x"})
	if s.sendFrom != "" {
		t.Fatal("a fresh server has a From address")
	}
}

func (e *mcpEnv) contactDoc() {
	e.t.Helper()
	proc := &ingest.Processor{Store: e.proc, Embedder: embed.Hash{}, Normalizers: map[string]ingest.Normalizer{"contacts": normalize.Contact{}}}
	raw, _ := json.Marshal(payload.Contact{UID: "card-1", Name: "Alice Example", Emails: []string{aliceAddr}})
	if _, err := e.adm.Land(context.Background(), "contacts", "card-1", raw, "", time.Now()); err != nil {
		e.t.Fatal(err)
	}
	if _, err := proc.Once(context.Background()); err != nil {
		e.t.Fatal(err)
	}
	var id string
	if err := e.adm.Pool.QueryRow(context.Background(), `SELECT id::text FROM documents WHERE source='contacts'`).Scan(&id); err != nil {
		e.t.Fatal(err)
	}
	e.srcs["contact"] = id
}

// A quote is cut so the whole body stays within 4,000 characters, and untrusted
// control and bidi characters in the quoted message never reach the preview.
func TestMS02QuoteIsCutAndCleaned(t *testing.T) {
	e := newMCPEnv(t)
	e.landEmail("big", payload.Email{Subject: "Big \u202e one", From: addr(aliceAddr), To: addr(ownerAddr), HeadersCaptured: true,
		Body: "line\u202e with bidi\x1b[2J and control\n" + strings.Repeat("quoted text line\n", 600)})
	r := e.mustDraft("big", map[string]any{"body_text": strings.Repeat("y", 3000)})
	p := r.str("preview")
	if !strings.Contains(p, "[quote truncated]") || strings.ContainsAny(p, "\u202e\x1b") {
		t.Fatalf("quote not cut or not cleaned:\n%.300s", p)
	}
	body := p[strings.Index(p, "\n\n")+2:]
	if n := len([]rune(strings.TrimRight(body, "\n"))); n > 4000 {
		t.Fatalf("body is %d runes", n)
	}
	if !strings.Contains(p, "Subject: Re: Big  one") {
		t.Fatalf("subject not cleaned:\n%.200s", p)
	}
	// include_quote=false leaves only what the caller wrote.
	r = e.mustDraft("big", map[string]any{"include_quote": false, "idempotency_key": key()})
	if strings.Contains(r.str("preview"), "> ") {
		t.Fatalf("quote present with include_quote=false:\n%s", r.str("preview"))
	}
}

// Registry rules (C-01, C-03, FF-MS-01): an approver entry carrying anything
// else loads as default-deny; expiries are enforced; media is not enabled.
func TestMS02RegistryRules(t *testing.T) {
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	day := 24 * time.Hour
	entry := func(name string, tools []string, created time.Time, exp time.Time) string {
		row := map[string]any{"name": name, "hash": HashToken(name), "created_at": created.Format(time.RFC3339), "tools": tools}
		if !exp.Equal(created) { // exp == created stands for "no expires_at"
			row["expires_at"] = exp.Format(time.RFC3339)
		}
		b, _ := json.Marshal(map[string]any{"tokens": []map[string]any{row}})
		return string(b)
	}
	load := func(tools []string, exp time.Duration) []string {
		cs, err := parseTokenRegistryAt(entry("entry", tools, now, now.Add(exp)), now)
		if err != nil || len(cs) != 1 {
			t.Fatalf("parse: %v", err)
		}
		return cs[0].Tools
	}
	approve := slices.Clone(ApproveTools)
	deny := func(what string, tools []string, exp time.Duration) {
		t.Helper()
		if got := load(tools, exp); len(got) != 0 {
			t.Errorf("%s: loaded %v, want default-deny", what, got)
		}
	}
	allow := func(what string, tools []string, exp time.Duration) {
		t.Helper()
		if got := load(tools, exp); !slices.Equal(got, tools) {
			t.Errorf("%s: loaded %v, want %v", what, got, tools)
		}
	}
	// BUI-28 M3: token approval is disabled, so every entry holding an approve tool is denied,
	// whatever its expiry, alone or together.
	deny("owner-approver at 30 days", approve, 30*day)
	deny("owner-approver at 1 day", approve, day)
	for _, tool := range ApproveTools {
		deny(tool+" alone", []string{tool}, day)
	}
	deny("owner-approver at 31 days", approve, 31*day)
	deny("owner-approver without expiry", approve, 0)
	deny("approver + search", append(slices.Clone(approve), "search"), 10*day)
	deny("approver + MailTools", append(slices.Clone(approve), MailTools...), 10*day)
	deny("approver + notes", append(slices.Clone(approve), "search_notes"), 10*day)
	deny("approver + DraftTools", append(slices.Clone(approve), "draft_email"), 10*day)
	deny("approver + audit", append(slices.Clone(approve), "list_send_audit"), 10*day)
	deny("approver + tasks", append(slices.Clone(approve), "list_tasks"), 10*day)
	allow("drafter at 90 days", DraftTemplateTools(), 90*day)
	deny("drafter at 91 days", DraftTemplateTools(), 91*day)
	deny("drafter without expiry", DraftTemplateTools(), 0)
	allow("drafter + MailTools (separate grant)", slices.Concat(DraftTemplateTools(), MailTools), 30*day)
	allow("audit at 90 days", AuditTools, 90*day)
	deny("audit at 91 days", AuditTools, 91*day)
	deny("audit + drafts", append(slices.Clone(AuditTools), "get_draft"), 10*day)
	deny("media tools are not enabled", []string{"get_media"}, 10*day)
	// The old rules still hold.
	allow("existing tools need no expiry", ExistingTools(), 0)
}

// FF-MS-01: the three templates, nothing combined, no bot approver.
func TestMS02TemplatesAndClasses(t *testing.T) {
	tpl := Templates()
	if got := tpl[TemplateOwnerApprover].Tools; !slices.Equal(got, ApproveTools) {
		t.Fatalf("owner-approver = %v", got)
	}
	if got := tpl[TemplateOwnerAudit].Tools; !slices.Equal(got, AuditTools) {
		t.Fatalf("owner-audit = %v", got)
	}
	for _, tool := range tpl[TemplateGrokbotDrafter].Tools {
		if !slices.Contains(DraftTools, tool) {
			t.Errorf("drafter template holds %s", tool)
		}
		if slices.Contains(ApproveTools, tool) || slices.Contains(AuditTools, tool) || slices.Contains(MailTools, tool) {
			t.Errorf("drafter template holds %s", tool)
		}
	}
	for _, tool := range []string{"draft_whatsapp_message", "draft_whatsapp_reaction"} {
		if slices.Contains(tpl[TemplateGrokbotDrafter].Tools, tool) {
			t.Errorf("drafter template grants the disabled WhatsApp tool %s", tool)
		}
	}
	// Classes are disjoint.
	classes := map[string][]string{"mail": MailTools, "notes": NotesTools, "reconcile": ReconcileTools, "task": TaskTools, "ops": OpsTools,
		"draft": DraftTools, "approve": ApproveTools, "audit": AuditTools, "media": MediaTools}
	seen := map[string]string{}
	for c, tools := range classes {
		for _, tool := range tools {
			if prev, dup := seen[tool]; dup {
				t.Errorf("%s is in both %s and %s", tool, prev, c)
			}
			seen[tool] = c
		}
	}
	// ExistingTools contains no send-side tools (BUI-31 adds read-only sent_check to MailTools).
	if len(ExistingTools()) != 12 {
		t.Fatalf("existing tools: %v", ExistingTools())
	}
	for _, tool := range ExistingTools() {
		if IsSendTool(tool) {
			t.Errorf("existing template includes the send tool %s", tool)
		}
	}
	// The legacy token is deny-all for every send tool.
	if len(legacyScope().Tools) != 0 {
		t.Fatal("legacy scope is not deny-all")
	}
}

// Handler-level: OwnerApproverClient mirrors outbox.approver_names exactly.
func TestMS02OwnerApproverNameMatchesDatabase(t *testing.T) {
	st := testutil.Store(t)
	rows, err := st.Pool.Query(context.Background(), `SELECT name FROM outbox.approver_names`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var names []string
	for rows.Next() {
		var n string
		_ = rows.Scan(&n)
		names = append(names, n)
	}
	if !slices.Equal(names, []string{OwnerApproverClient}) {
		t.Fatalf("outbox.approver_names = %v, want only %s", names, OwnerApproverClient)
	}
}

// The email channel stays disabled and no draft moves it: tools never reach the control row.
func TestMS02ToolsNeverEnableAChannel(t *testing.T) {
	e := newMCPEnv(t)
	e.seed()
	e.openGate()
	e.mustDraft("alice", nil)
	for _, ch := range []string{"email", "whatsapp"} {
		c, err := e.mcpA.ControlGet(context.Background(), ch)
		if err != nil || c.Enabled {
			t.Fatalf("%s control: %+v %v", ch, c, err)
		}
	}
}

// Expired registry entries are 401 and audited (existing VL-00 behaviour holds for send tokens).
func TestMS02ExpiredApproverTokenIs401(t *testing.T) {
	st := testutil.Store(t)
	exp := scopedClient("owner-approver", "approver-tok", Templates()[TemplateOwnerApprover], time.Now().Add(-time.Minute))
	s := New(st, embed.Hash{}, AuthConfig{Clients: []ClientCredential{exp}, RatePerMinute: 1000, IPRatePerMinute: 1000})
	srv := httptest.NewServer(s.Handler())
	t.Cleanup(srv.Close)
	buf := captureLogs(t)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"approve_draft","arguments":{}}}`
	if status, _ := rpc(t, srv.URL, "approver-tok", body); status != 401 {
		t.Fatalf("expired approver: %d", status)
	}
	if lines := auditLines(t, buf); len(lines) != 1 || lines[0]["client"] != "owner-approver" || lines[0]["status"] != float64(401) {
		t.Fatalf("audit lines: %v", lines)
	}
}
