package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/normalize"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

type sentCheckFixture struct {
	t      *testing.T
	admin  *store.Store
	mcpDB  *store.Store
	srv    *Server
	http   *httptest.Server
	now    time.Time
	nextID uint32
}

func newSentCheckFixture(t *testing.T) *sentCheckFixture {
	t.Helper()
	admin := testutil.Store(t)
	mcpDB := testutil.OpenRole(t, "context_mcp", 2)
	now := time.Date(2026, 12, 15, 14, 0, 0, 0, time.UTC)

	tpl := Templates()
	auth := AuthConfig{
		Clients: []ClientCredential{
			scopedClient("existing-client", "tok-existing", tpl[TemplateExisting], time.Time{}),
			scopedClient("grokbot-drafter", "tok-drafter", tpl[TemplateGrokbotDrafter], now.Add(30*24*time.Hour)),
			scopedClient(AshOwnerClient, "tok-primary-drafter", tpl[TemplateAshOwnerDrafter], now.Add(15*24*time.Hour)),
		},
	}
	s := New(mcpDB, embed.Hash{}, auth)
	s.nowFunc = func() time.Time { return now }
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(ts.Close)
	return &sentCheckFixture{t: t, admin: admin, mcpDB: mcpDB, srv: s, http: ts, now: now, nextID: 100}
}

func (f *sentCheckFixture) setSentHealth(status, detail string, lastOK *time.Time) {
	f.t.Helper()
	var covStart *time.Time
	if status == "ok" || status == "degraded" {
		cut := f.now.UTC().AddDate(0, 0, -store.SentCheckMaxDays)
		d := time.Date(cut.Year(), cut.Month(), cut.Day(), 0, 0, 0, 0, time.UTC)
		covStart = &d
	}
	f.setSentHealthWithCoverage(status, detail, lastOK, covStart)
}

func (f *sentCheckFixture) setSentHealthWithCoverage(status, detail string, lastOK, covStart *time.Time) {
	f.t.Helper()
	ctx := context.Background()
	if status == "absent" {
		_, err := f.admin.Pool.Exec(ctx, `DELETE FROM source_health WHERE source = $1`, store.EmailSentHealthSource)
		if err != nil {
			f.t.Fatal(err)
		}
		return
	}
	var det any
	if detail != "" {
		det = detail
	}
	var lag any
	if covStart != nil {
		lag = covStart.UTC().Unix()
	}
	_, err := f.admin.Pool.Exec(ctx, `
		INSERT INTO source_health (source, status, last_success_at, degraded_detail, lag_seconds, updated_at)
		VALUES ($1, $2, $3, $4, $5, now())
		ON CONFLICT (source) DO UPDATE SET
			status = EXCLUDED.status,
			last_success_at = EXCLUDED.last_success_at,
			degraded_detail = EXCLUDED.degraded_detail,
			lag_seconds = EXCLUDED.lag_seconds,
			updated_at = now()
	`, store.EmailSentHealthSource, status, lastOK, det, lag)
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *sentCheckFixture) setEmailHealth(status, detail string, lastOK *time.Time) {
	f.t.Helper()
	var det any
	if detail != "" {
		det = detail
	}
	_, err := f.admin.Pool.Exec(context.Background(), `
		INSERT INTO source_health (source, status, last_success_at, degraded_detail, updated_at)
		VALUES ('email', $1, $2, $3, now())
		ON CONFLICT (source) DO UPDATE SET
			status = EXCLUDED.status,
			last_success_at = EXCLUDED.last_success_at,
			degraded_detail = EXCLUDED.degraded_detail,
			updated_at = now()
	`, status, lastOK, det)
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *sentCheckFixture) setWAHealth(status, detail string, lastOK *time.Time) {
	f.t.Helper()
	ctx := context.Background()
	if status == "absent" {
		_, err := f.admin.Pool.Exec(ctx, `DELETE FROM source_health WHERE source = 'whatsapp'`)
		if err != nil {
			f.t.Fatal(err)
		}
		return
	}
	var det any
	if detail != "" {
		det = detail
	}
	_, err := f.admin.Pool.Exec(ctx, `
		INSERT INTO source_health (source, status, last_success_at, degraded_detail, updated_at)
		VALUES ('whatsapp', $1, $2, $3, now())
		ON CONFLICT (source) DO UPDATE SET
			status = EXCLUDED.status,
			last_success_at = EXCLUDED.last_success_at,
			degraded_detail = EXCLUDED.degraded_detail,
			updated_at = now()
	`, status, lastOK, det)
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *sentCheckFixture) addEmail(em payload.Email, role string) (sourceID string) {
	f.t.Helper()
	ctx := context.Background()
	f.nextID++
	if em.UIDValidity == 0 {
		em.UIDValidity = 1
	}
	if em.UID == 0 {
		em.UID = f.nextID
	}
	if em.Mailbox == "" {
		if role == "sent" {
			em.Mailbox = "Sent Messages"
		} else {
			em.Mailbox = "INBOX"
		}
	}
	raw, err := json.Marshal(em)
	if err != nil {
		f.t.Fatal(err)
	}
	hash, err := em.ContentHash()
	if err != nil {
		f.t.Fatal(err)
	}
	sid := em.SourceID()
	if _, err := f.admin.Land(ctx, "email", sid, raw, hash, em.Date); err != nil {
		f.t.Fatal(err)
	}
	if role != "" {
		if err := f.admin.RecordEmailLocation(ctx, sid, em.Mailbox, role, em.UIDValidity, em.UID); err != nil {
			f.t.Fatal(err)
		}
	}
	proc := &ingest.Processor{
		Store:    f.admin,
		Embedder: embed.Hash{},
		Normalizers: map[string]ingest.Normalizer{
			"email":    normalize.Email{Owner: normalize.Owner{Emails: map[string]bool{"owner@owner.example.com": true}}},
			"whatsapp": normalize.WhatsApp{},
		},
	}
	if _, err := proc.Once(ctx); err != nil {
		f.t.Fatal(err)
	}
	return sid
}

func (f *sentCheckFixture) addWA(msg payload.WhatsApp) (waToken string) {
	f.t.Helper()
	ctx := context.Background()
	raw, err := json.Marshal(msg)
	if err != nil {
		f.t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	hash := hex.EncodeToString(sum[:])
	if _, err := f.admin.Land(ctx, "whatsapp", msg.SourceID(), raw, hash, msg.Timestamp); err != nil {
		f.t.Fatal(err)
	}
	proc := &ingest.Processor{
		Store:    f.admin,
		Embedder: embed.Hash{},
		Normalizers: map[string]ingest.Normalizer{
			"whatsapp": normalize.WhatsApp{},
		},
	}
	if _, err := proc.Once(ctx); err != nil {
		f.t.Fatal(err)
	}
	tokens, err := f.mcpDB.ThreadTokens(ctx, []string{msg.ChatJID})
	if err != nil {
		f.t.Fatal(err)
	}
	return tokens[msg.ChatJID]
}

func (f *sentCheckFixture) call(token string, args map[string]any) (httpStatus int, toolErr bool, text string) {
	f.t.Helper()
	reqObj := map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      "sent_check",
			"arguments": args,
		},
	}
	b, err := json.Marshal(reqObj)
	if err != nil {
		f.t.Fatal(err)
	}
	status, body := rpc(f.t, f.http.URL, token, string(b))
	if status != http.StatusOK {
		return status, true, body
	}
	var env struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(body), &env); err != nil {
		f.t.Fatalf("unmarshal rpc response %s: %v", body, err)
	}
	if env.Error != nil {
		return status, true, env.Error.Message
	}
	if len(env.Result.Content) > 0 {
		text = env.Result.Content[0].Text
	}
	return status, env.Result.IsError, text
}

func (f *sentCheckFixture) callOK(args map[string]any) (store.SentCheckResult, string) {
	f.t.Helper()
	status, isErr, text := f.call("tok-existing", args)
	if status != http.StatusOK || isErr {
		f.t.Fatalf("sent_check failed: status=%d isErr=%v text=%s", status, isErr, text)
	}
	var res store.SentCheckResult
	if err := json.Unmarshal([]byte(text), &res); err != nil {
		f.t.Fatalf("unmarshal result %s: %v", text, err)
	}
	return res, text
}

// TSK-206 replay fixture: inbound email from Nicole (Swan and Dolphin) asking to
// confirm a Wed 16 Dec 4:30pm UK call; the owner's reply in Sent with In-Reply-To
// the inbound Message-ID, same thread; sent_check returns verdict=clear.
// Runs as context_mcp (no checkpoints grant) and verifies anti-leakage.
func TestBUI31_SentCheck_TSK206ReplayAndAntiLeakage(t *testing.T) {
	f := newSentCheckFixture(t)
	syncAt := f.now.Add(-4 * time.Minute)
	f.setEmailHealth("ok", "", &syncAt)
	f.setSentHealth("ok", "", &syncAt)

	const (
		nicoleEmail = "nicole@swan-dolphin.example.org"
		ownerEmail  = "owner@owner.example.com"
		inboundMID  = "<tsk206-inbound-1@swan-dolphin.example.org>"
		replyMID    = "<tsk206-reply-1@mail.example.com>"
		secretBody  = "CONFIDENTIAL-BODY-MARKER-998877"
	)
	inboundTime := f.now.Add(-6 * time.Hour)
	replyTime := f.now.Add(-5 * time.Hour)

	f.addEmail(payload.Email{
		MessageID: inboundMID,
		From:      []payload.Address{{Name: "Nicole", Email: nicoleEmail}},
		To:        []payload.Address{{Email: ownerEmail}},
		Subject:   "Wed 16 Dec 4:30pm UK call",
		Date:      inboundTime,
		Body:      "Hi the owner, could you confirm our Wednesday 16 Dec 4:30pm UK call?",
	}, "inbox")

	f.addEmail(payload.Email{
		MessageID:  replyMID,
		InReplyTo:  inboundMID,
		References: []string{inboundMID},
		From:       []payload.Address{{Email: ownerEmail}},
		To:         []payload.Address{{Email: nicoleEmail}},
		Subject:    "Re: Wed 16 Dec 4:30pm UK call",
		Date:       replyTime,
		Body:       "Yes, confirmed for Wed 16 Dec 4:30pm UK. " + secretBody,
	}, "sent")

	res, rawJSON := f.callOK(map[string]any{
		"counterpart_email":  nicoleEmail,
		"inbound_message_id": inboundMID,
		"since":              inboundTime.Format(time.RFC3339),
	})
	if res.Verdict != "clear" {
		t.Fatalf("verdict = %q, want clear (full: %s)", res.Verdict, rawJSON)
	}
	if res.Coverage.Status != "ok" || res.Coverage.LastSentSyncAt == nil {
		t.Fatalf("coverage = %+v, want ok", res.Coverage)
	}
	if len(res.Matches) != 1 || res.Matches[0].Match != "thread" || res.Matches[0].Confidence != "clear" {
		t.Fatalf("matches = %+v, want 1 clear thread match", res.Matches)
	}
	// Anti-leakage: no body, no email addresses in output JSON.
	for _, forbidden := range []string{secretBody, nicoleEmail, ownerEmail} {
		if strings.Contains(rawJSON, forbidden) {
			t.Errorf("sent_check output leaked %q:\n%s", forbidden, rawJSON)
		}
	}
}

func TestBUI31_SentCheck_EmailMatchingAndConfidenceRules(t *testing.T) {
	f := newSentCheckFixture(t)
	syncAt := f.now.Add(-2 * time.Minute)
	f.setEmailHealth("ok", "", &syncAt)
	f.setSentHealth("ok", "", &syncAt)

	since := f.now.Add(-24 * time.Hour)
	const (
		peer  = "counterpart@example.org"
		other = "other@example.org"
		owner = "owner@owner.example.com"
	)

	// 1. Same address on a DIFFERENT thread (no inbound link) -> unclear.
	f.addEmail(payload.Email{
		MessageID: "<unrelated-1@mail.example.com>",
		From:      []payload.Address{{Email: owner}},
		To:        []payload.Address{{Email: peer}},
		Subject:   "Unrelated topic",
		Date:      f.now.Add(-3 * time.Hour),
		Body:      "Different subject",
	}, "sent")

	res, _ := f.callOK(map[string]any{
		"counterpart_email":  peer,
		"inbound_message_id": "<waiting-inbound@example.org>",
		"since":              since.Format(time.RFC3339),
	})
	if res.Verdict != "unclear" || len(res.Matches) != 1 || res.Matches[0].Match != "address" || res.Matches[0].Confidence != "unclear" {
		t.Fatalf("address-only: got verdict=%q matches=%+v, want unclear address match", res.Verdict, res.Matches)
	}

	// 2. Cc-only match (even when thread-linked!) -> unclear with cc_only reason.
	const ccInbound = "<cc-inbound@example.org>"
	f.addEmail(payload.Email{
		MessageID: "<cc-reply@mail.example.com>",
		InReplyTo: ccInbound,
		From:      []payload.Address{{Email: owner}},
		To:        []payload.Address{{Email: other}},
		Cc:        []payload.Address{{Email: "cc-person@example.org"}},
		Subject:   "Re: cc thread",
		Date:      f.now.Add(-2 * time.Hour),
		Body:      "Looping in",
	}, "sent")

	res, _ = f.callOK(map[string]any{
		"counterpart_email":  "cc-person@example.org",
		"inbound_message_id": ccInbound,
		"since":              since.Format(time.RFC3339),
	})
	if res.Verdict != "unclear" || len(res.Matches) != 1 || res.Matches[0].Confidence != "unclear" {
		t.Fatalf("cc-only: got verdict=%q matches=%+v, want unclear", res.Verdict, res.Matches)
	}
	if !strings.Contains(strings.Join(res.Matches[0].Reasons, ","), "cc_only") {
		t.Fatalf("cc-only reasons = %v, want cc_only", res.Matches[0].Reasons)
	}

	// 3. Clear by same thread_id (multi-message thread via References[0]).
	const rootThread = "root-thread-99@example.org"
	const secondInbound = "<second-inbound-99@example.org>"
	f.addEmail(payload.Email{
		MessageID:  secondInbound,
		References: []string{"<" + rootThread + ">"},
		From:       []payload.Address{{Email: "thread-peer@example.org"}},
		To:         []payload.Address{{Email: owner}},
		Subject:    "Re: Project",
		Date:       f.now.Add(-4 * time.Hour),
		Body:       "Checking in",
	}, "inbox")
	f.addEmail(payload.Email{
		MessageID:  "<owner-thread-reply@mail.example.com>",
		References: []string{"<" + rootThread + ">"},
		From:       []payload.Address{{Email: owner}},
		To:         []payload.Address{{Email: "thread-peer@example.org"}},
		Subject:    "Re: Project",
		Date:       f.now.Add(-1 * time.Hour),
		Body:       "All sorted",
	}, "sent")

	// Via thread_id selector -> clear.
	res, _ = f.callOK(map[string]any{
		"thread_id": rootThread,
		"since":     since.Format(time.RFC3339),
	})
	if res.Verdict != "clear" || len(res.Matches) != 1 || res.Matches[0].Confidence != "clear" {
		t.Fatalf("thread_id selector: got verdict=%q matches=%+v, want clear", res.Verdict, res.Matches)
	}
	// Via counterpart_email + inbound_message_id (resolves inbound's thread_id) -> clear.
	res, _ = f.callOK(map[string]any{
		"counterpart_email":  "thread-peer@example.org",
		"inbound_message_id": secondInbound,
		"since":              since.Format(time.RFC3339),
	})
	if res.Verdict != "clear" || len(res.Matches) != 1 || res.Matches[0].Confidence != "clear" {
		t.Fatalf("same thread via inbound_message_id: got verdict=%q matches=%+v, want clear", res.Verdict, res.Matches)
	}

	// 4. Superseded, moved, and deleted Sent locations are ignored.
	for _, mode := range []string{"superseded", "moved", "deleted"} {
		addr := mode + "-peer@example.org"
		sid := f.addEmail(payload.Email{
			MessageID: "<loc-" + mode + "@mail.example.com>",
			From:      []payload.Address{{Email: owner}},
			To:        []payload.Address{{Email: addr}},
			Subject:   "Should be ignored " + mode,
			Date:      f.now.Add(-1 * time.Hour),
			Body:      "gone",
		}, "sent")
		col := mode + "_at"
		if _, err := f.admin.Pool.Exec(context.Background(), `
			UPDATE email_locations SET `+col+` = now()
			WHERE raw_item_id = (SELECT id FROM raw_items WHERE source = 'email' AND source_id = $1)
		`, sid); err != nil {
			t.Fatal(err)
		}
		res, _ = f.callOK(map[string]any{
			"counterpart_email": addr,
			"since":             since.Format(time.RFC3339),
		})
		if res.Verdict != "none" || len(res.Matches) != 0 {
			t.Fatalf("%s Sent location was not ignored: verdict=%q matches=%+v", mode, res.Verdict, res.Matches)
		}
	}

	// 5. No-Message-ID fallback: counts by Sent location/time, unclear unless thread-linked.
	f.addEmail(payload.Email{
		MessageID: "", // intentionally missing
		From:      []payload.Address{{Email: owner}},
		To:        []payload.Address{{Email: "nomid-peer@example.org"}},
		Subject:   "No message id",
		Date:      f.now.Add(-30 * time.Minute),
		Body:      "plain",
	}, "sent")
	res, _ = f.callOK(map[string]any{
		"counterpart_email": "nomid-peer@example.org",
		"since":             since.Format(time.RFC3339),
	})
	if res.Verdict != "unclear" || len(res.Matches) != 1 || !strings.Contains(strings.Join(res.Matches[0].Reasons, ","), "no_message_id") {
		t.Fatalf("no-Message-ID: verdict=%q matches=%+v, want unclear with no_message_id", res.Verdict, res.Matches)
	}

	// 6. Subject capped at 120 chars.
	longSubj := strings.Repeat("A", 200)
	f.addEmail(payload.Email{
		MessageID: "<longsubj@mail.example.com>",
		From:      []payload.Address{{Email: owner}},
		To:        []payload.Address{{Email: "longsubj@example.org"}},
		Subject:   longSubj,
		Date:      f.now.Add(-20 * time.Minute),
		Body:      "body",
	}, "sent")
	res, _ = f.callOK(map[string]any{
		"counterpart_email": "longsubj@example.org",
		"since":             since.Format(time.RFC3339),
	})
	if len(res.Matches) != 1 || len(res.Matches[0].Subject) != 120 {
		t.Fatalf("subject len = %d, want 120 (%q)", len(res.Matches[0].Subject), res.Matches[0].Subject)
	}

	// 7. Thread-id selector finds a Sent reply whose thread_id differs from the
	// root when linked through In-Reply-To/References (both 1-hop and multi-hop).
	const (
		chainRoot = "chain-root@example.org"
		chainMid1 = "<chain-mid1@example.org>"
		chainMid2 = "<chain-mid2@example.org>"
	)
	f.addEmail(payload.Email{
		MessageID: "<" + chainRoot + ">",
		From:      []payload.Address{{Email: "chain-peer@example.org"}},
		To:        []payload.Address{{Email: owner}},
		Subject:   "Chain root",
		Date:      f.now.Add(-8 * time.Hour),
		Body:      "Start",
	}, "inbox")
	// mid1 has thread_id = chainRoot (via In-Reply-To: <chainRoot>).
	f.addEmail(payload.Email{
		MessageID: chainMid1,
		InReplyTo: "<" + chainRoot + ">",
		From:      []payload.Address{{Email: "chain-peer@example.org"}},
		To:        []payload.Address{{Email: owner}},
		Subject:   "Re: Chain root",
		Date:      f.now.Add(-7 * time.Hour),
		Body:      "Followup 1",
	}, "inbox")
	// mid2 dropped References so its own thread_id is chain-mid1 (NOT chainRoot).
	f.addEmail(payload.Email{
		MessageID: chainMid2,
		InReplyTo: chainMid1,
		From:      []payload.Address{{Email: "chain-peer@example.org"}},
		To:        []payload.Address{{Email: owner}},
		Subject:   "Re: Chain root",
		Date:      f.now.Add(-6 * time.Hour),
		Body:      "Followup 2",
	}, "inbox")
	// the owner's Sent reply also dropped References and only sets In-Reply-To: chainMid2,
	// so its documents.thread_id is chain-mid2 (differs from chainRoot).
	f.addEmail(payload.Email{
		MessageID: "<chain-owner-reply@mail.example.com>",
		InReplyTo: chainMid2,
		From:      []payload.Address{{Email: owner}},
		To:        []payload.Address{{Email: "chain-peer@example.org"}},
		Subject:   "Re: Chain root",
		Date:      f.now.Add(-15 * time.Minute),
		Body:      "Done",
	}, "sent")

	res, _ = f.callOK(map[string]any{
		"thread_id": chainRoot,
		"since":     since.Format(time.RFC3339),
	})
	if res.Verdict != "clear" || len(res.Matches) != 1 || res.Matches[0].Confidence != "clear" || res.Matches[0].Match != "thread" {
		t.Fatalf("multi-hop chain thread_id selector: verdict=%q matches=%+v, want 1 clear thread match", res.Verdict, res.Matches)
	}
	if !strings.Contains(strings.Join(res.Matches[0].Reasons, ","), "thread_chain_match") {
		t.Fatalf("multi-hop chain reasons = %v, want thread_chain_match", res.Matches[0].Reasons)
	}
}

func TestBUI31_SentCheck_WhatsAppRulesAndAntiLeakage(t *testing.T) {
	f := newSentCheckFixture(t)
	syncAt := f.now.Add(-1 * time.Minute)
	f.setWAHealth("ok", "", &syncAt)

	since := f.now.Add(-12 * time.Hour)
	const (
		phoneDigits = "15550100555"
		phoneE164   = "+15550100555"
		chat1to1    = phoneDigits + "@s.whatsapp.net"
		chatInbound = "15550100666@s.whatsapp.net"
		chatGroup   = "120363000000111@g.us"
		waBody      = "WA-SECRET-BODY-554433"
	)

	// 1. 1:1 inbound only (from_me = false) -> NOT a match (verdict = none).
	f.addWA(payload.WhatsApp{
		ChatJID:   chatInbound,
		MessageID: "wa-in-1",
		SenderJID: chatInbound,
		FromMe:    false,
		IsGroup:   false,
		Timestamp: f.now.Add(-2 * time.Hour),
		Text:      "Are you coming?",
	})
	res, _ := f.callOK(map[string]any{
		"counterpart_phone": "+15550100666",
		"since":             since.Format(time.RFC3339),
	})
	if res.Verdict != "none" || len(res.Matches) != 0 {
		t.Fatalf("inbound WA matched: verdict=%q matches=%+v, want none", res.Verdict, res.Matches)
	}

	// 2. 1:1 from_me -> clear (works with E.164, bare digits, and wa: thread token).
	tok1to1 := f.addWA(payload.WhatsApp{
		ChatJID:   chat1to1,
		MessageID: "wa-out-1",
		SenderJID: "15550100000@s.whatsapp.net",
		FromMe:    true,
		IsGroup:   false,
		Timestamp: f.now.Add(-1 * time.Hour),
		Text:      waBody,
	})
	for name, args := range map[string]map[string]any{
		"e164":     {"counterpart_phone": phoneE164, "since": since.Format(time.RFC3339)},
		"digits":   {"counterpart_phone": phoneDigits, "since": since.Format(time.RFC3339)},
		"wa_token": {"thread_id": tok1to1, "since": since.Format(time.RFC3339)},
	} {
		res, rawJSON := f.callOK(args)
		if res.Verdict != "clear" || len(res.Matches) != 1 || res.Matches[0].Confidence != "clear" || res.Matches[0].ThreadID != tok1to1 {
			t.Fatalf("%s: verdict=%q matches=%+v, want clear with token %q", name, res.Verdict, res.Matches, tok1to1)
		}
		if res.Matches[0].Subject != "" {
			t.Errorf("%s: WhatsApp match had subject %q", name, res.Matches[0].Subject)
		}
		for _, forbidden := range []string{waBody, phoneDigits, phoneE164, chat1to1, "s.whatsapp.net"} {
			if strings.Contains(rawJSON, forbidden) {
				t.Errorf("%s: output leaked %q:\n%s", name, forbidden, rawJSON)
			}
		}
	}

	// 3. Group chat from_me -> NEVER clear (must be unclear with group_chat).
	tokGroup := f.addWA(payload.WhatsApp{
		ChatJID:   chatGroup,
		MessageID: "wa-grp-1",
		SenderJID: "15550100000@s.whatsapp.net",
		FromMe:    true,
		IsGroup:   true,
		Timestamp: f.now.Add(-30 * time.Minute),
		Text:      "Group reply",
	})
	res, rawJSON := f.callOK(map[string]any{
		"thread_id": tokGroup,
		"since":     since.Format(time.RFC3339),
	})
	if res.Verdict != "unclear" || len(res.Matches) != 1 || res.Matches[0].Confidence != "unclear" {
		t.Fatalf("group WA: verdict=%q matches=%+v, want unclear", res.Verdict, res.Matches)
	}
	if strings.Contains(rawJSON, chatGroup) || strings.Contains(rawJSON, "@g.us") {
		t.Errorf("group WA leaked JID:\n%s", rawJSON)
	}

	// 4. WhatsApp stale (>30 min without bridge 30s health heartbeat) -> unknown/whatsapp_stale.
	staleWA := f.now.Add(-31 * time.Minute)
	f.setWAHealth("ok", "", &staleWA)
	res, _ = f.callOK(map[string]any{"counterpart_phone": phoneE164, "since": since.Format(time.RFC3339)})
	if res.Verdict != "unknown" || res.Coverage.Status != "unknown" || res.Coverage.Reason != "whatsapp_stale" {
		t.Fatalf("stale WA: verdict=%q coverage=%+v, want unknown/unknown/whatsapp_stale", res.Verdict, res.Coverage)
	}

	// 5. WhatsApp disconnected -> unknown/degraded/whatsapp_disconnected.
	f.setWAHealth("disconnected", "", &syncAt)
	res, _ = f.callOK(map[string]any{"counterpart_phone": phoneE164, "since": since.Format(time.RFC3339)})
	if res.Verdict != "unknown" || res.Coverage.Status != "degraded" || res.Coverage.Reason != "whatsapp_disconnected" {
		t.Fatalf("disconnected WA: verdict=%q coverage=%+v, want unknown/degraded/whatsapp_disconnected", res.Verdict, res.Coverage)
	}
}

func TestBUI31_SentCheck_CoverageFailClosedAndBounds(t *testing.T) {
	f := newSentCheckFixture(t)
	since := f.now.Add(-6 * time.Hour)

	// Seed a clear Sent match so we also verify verdict stays "unknown" even when matches exist.
	const peer = "cov-peer@example.org"
	const inMID = "<cov-in@example.org>"
	f.addEmail(payload.Email{
		MessageID: "<cov-reply@mail.example.com>",
		InReplyTo: inMID,
		From:      []payload.Address{{Email: "owner@owner.example.com"}},
		To:        []payload.Address{{Email: peer}},
		Subject:   "Re: cov",
		Date:      f.now.Add(-1 * time.Hour),
		Body:      "reply",
	}, "sent")

	// 1. Disabled (no email_sent row) -> unknown.
	f.setSentHealth("absent", "", nil)
	res, _ := f.callOK(map[string]any{"counterpart_email": peer, "inbound_message_id": inMID, "since": since.Format(time.RFC3339)})
	if res.Verdict != "unknown" || res.Coverage.Status != "disabled" {
		t.Fatalf("disabled: verdict=%q coverage=%+v, want unknown/disabled", res.Verdict, res.Coverage)
	}

	// 2. Degraded (sent_not_found) -> unknown (matches still returned).
	okAt := f.now.Add(-5 * time.Minute)
	f.setSentHealth("degraded", "sent_not_found", &okAt)
	res, _ = f.callOK(map[string]any{"counterpart_email": peer, "inbound_message_id": inMID, "since": since.Format(time.RFC3339)})
	if res.Verdict != "unknown" || res.Coverage.Status != "degraded" || res.Coverage.Reason != "sent_not_found" || len(res.Matches) != 1 {
		t.Fatalf("degraded: verdict=%q coverage=%+v matches=%d, want unknown/degraded/sent_not_found with 1 match", res.Verdict, res.Coverage, len(res.Matches))
	}

	// 3. Stale (>30 min) -> unknown / sent_stale.
	staleAt := f.now.Add(-31 * time.Minute)
	f.setSentHealth("ok", "", &staleAt)
	res, _ = f.callOK(map[string]any{"counterpart_email": "nobody@example.org", "since": since.Format(time.RFC3339)})
	if res.Verdict != "unknown" || res.Coverage.Status != "unknown" || res.Coverage.Reason != "sent_stale" {
		t.Fatalf("stale: verdict=%q coverage=%+v, want unknown/unknown/sent_stale", res.Verdict, res.Coverage)
	}

	// 4. since before persisted sent_coverage_start -> unknown / since_before_coverage.
	// Even if an older Sent document exists in the DB (e.g. from a prior copy),
	// coverage must NEVER widen earlier than the persisted first-sync boundary.
	freshAt := f.now.Add(-2 * time.Minute)
	covStart10d := time.Date(f.now.AddDate(0, 0, -10).Year(), f.now.AddDate(0, 0, -10).Month(), f.now.AddDate(0, 0, -10).Day(), 0, 0, 0, 0, time.UTC)
	f.addEmail(payload.Email{
		MessageID: "<older-than-cov@mail.example.com>",
		From:      []payload.Address{{Email: "owner@owner.example.com"}},
		To:        []payload.Address{{Email: "older-peer@example.org"}},
		Subject:   "Older copy",
		Date:      f.now.AddDate(0, 0, -35),
		Body:      "old",
	}, "sent")
	f.setSentHealthWithCoverage("ok", "", &freshAt, &covStart10d)
	res, _ = f.callOK(map[string]any{"counterpart_email": "nobody@example.org", "since": f.now.AddDate(0, 0, -20).Format(time.RFC3339)})
	if res.Verdict != "unknown" || res.Coverage.Reason != "since_before_coverage" {
		t.Fatalf("since before coverage: verdict=%q coverage=%+v, want unknown/since_before_coverage", res.Verdict, res.Coverage)
	}
	if res.Coverage.SentCoverageStart == nil || !res.Coverage.SentCoverageStart.Equal(covStart10d) {
		t.Fatalf("sent_coverage_start = %v, want persisted %v (must not widen)", res.Coverage.SentCoverageStart, covStart10d)
	}

	// 4b. Missing persisted coverage start (lag_seconds NULL) fails closed to unknown.
	f.setSentHealthWithCoverage("ok", "", &freshAt, nil)
	res, _ = f.callOK(map[string]any{"counterpart_email": "nobody@example.org", "since": since.Format(time.RFC3339)})
	if res.Verdict != "unknown" || res.Coverage.Reason != "sent_coverage_start_unknown" {
		t.Fatalf("missing coverage start: verdict=%q coverage=%+v, want unknown/sent_coverage_start_unknown", res.Verdict, res.Coverage)
	}
	f.setSentHealth("ok", "", &freshAt)

	// 5. Validation errors: since >45d, zero selectors, two selectors, unknown field, until < since.
	for name, args := range map[string]map[string]any{
		"since_too_old":   {"counterpart_email": peer, "since": f.now.AddDate(0, 0, -46).Format(time.RFC3339)},
		"zero_selectors":  {"since": since.Format(time.RFC3339)},
		"two_selectors":   {"counterpart_email": peer, "counterpart_phone": "+15550100555", "since": since.Format(time.RFC3339)},
		"unknown_field":   {"counterpart_email": peer, "since": since.Format(time.RFC3339), "extra": true},
		"until_before":    {"counterpart_email": peer, "since": since.Format(time.RFC3339), "until": since.Add(-time.Minute).Format(time.RFC3339)},
		"raw_jid_thread":  {"thread_id": "15550100555@s.whatsapp.net", "since": since.Format(time.RFC3339)},
		"bad_email":       {"counterpart_email": "Not An Email", "since": since.Format(time.RFC3339)},
		"bad_phone":       {"counterpart_phone": "07700900555", "since": since.Format(time.RFC3339)},
		"inbound_with_wa": {"counterpart_phone": "+15550100555", "inbound_message_id": inMID, "since": since.Format(time.RFC3339)},
	} {
		_, isErr, text := f.call("tok-existing", args)
		if !isErr {
			t.Errorf("%s: expected error, got ok: %s", name, text)
		}
	}

	// 6. Limit > 10 is clamped to 10 with truncated=true.
	const busyPeer = "busy-peer@example.org"
	for i := 0; i < 12; i++ {
		f.addEmail(payload.Email{
			MessageID: fmt.Sprintf("<busy-%d@mail.example.com>", i),
			From:      []payload.Address{{Email: "owner@owner.example.com"}},
			To:        []payload.Address{{Email: busyPeer}},
			Subject:   fmt.Sprintf("Msg %d", i),
			Date:      f.now.Add(-time.Duration(i+1) * time.Minute),
			Body:      "hi",
		}, "sent")
	}
	res, _ = f.callOK(map[string]any{
		"counterpart_email": busyPeer,
		"since":             since.Format(time.RFC3339),
		"limit":             50,
	})
	if len(res.Matches) != 10 || !res.Truncated {
		t.Fatalf("limit clamp: len=%d truncated=%v, want 10/true", len(res.Matches), res.Truncated)
	}
}

func TestBUI31_SentCheck_ScopesDrafter403MailToolsAllowed(t *testing.T) {
	f := newSentCheckFixture(t)
	syncAt := f.now.Add(-1 * time.Minute)
	f.setSentHealth("ok", "", &syncAt)

	args := map[string]any{
		"counterpart_email": "anyone@example.org",
		"since":             f.now.Add(-1 * time.Hour).Format(time.RFC3339),
	}

	// Both grokbot-drafter and primary-bot-drafter must receive HTTP 403 tool_not_permitted.
	for name, tok := range map[string]string{
		"grokbot-drafter":   "tok-drafter",
		"primary-bot-drafter": "tok-primary-drafter",
	} {
		status, _, body := f.call(tok, args)
		if status != http.StatusForbidden || !strings.Contains(body, errToolNotPermitted) {
			t.Fatalf("%s: status=%d body=%q, want 403 %s", name, status, body, errToolNotPermitted)
		}
	}

	// MailTools / existing client is permitted and gets 200.
	status, isErr, text := f.call("tok-existing", args)
	if status != http.StatusOK || isErr {
		t.Fatalf("existing client: status=%d isErr=%v text=%s, want 200 ok", status, isErr, text)
	}
}
