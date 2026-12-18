package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"regexp"
	"strings"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example-org/ai-context-layer/internal/mailcompose"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/waid"
)

// sent_check (BUI-31 / Security Reviewer 31-r0): read-only check for whether the owner has
// already replied to an inbound message / thread or sent anything to a
// counterpart since a bounded timestamp (last 45 days). Runs in one bounded
// 5 s READ ONLY transaction via Store.SentCheck and never calls get_thread.
// Never returns bodies, snippets, email addresses, phone numbers or JIDs.

var waTokenHexRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

func (s *Server) registerSentCheck() {
	s.mcp.AddTool(&mcpsdk.Tool{
		Name: "sent_check",
		Description: "Read-only check for whether the owner has already replied to a thread or sent a message to a counterpart since 'since' (bounded to the last 45 days). " +
			"Returns metadata only (verdict, coverage, match ids, timestamps, confidence, reasons, and for email an untrusted subject capped at 120 chars); never bodies, snippets, addresses, phone numbers or JIDs. " +
			"iCloud Sent coverage excludes replies sent from Gmail. Fails closed to verdict='unknown' whenever coverage is stale (>30 min), degraded, disabled, or does not cover 'since'.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"since": map[string]any{
					"type":        "string",
					"description": "Required RFC3339 lower bound; must not be older than 45 days before now.",
				},
				"until": map[string]any{
					"type":        "string",
					"description": "Optional RFC3339 upper bound; must be >= since.",
				},
				"counterpart_email": map[string]any{
					"type":        "string",
					"description": "Bare email address of the counterpart. Supply exactly one of counterpart_email, counterpart_phone, or thread_id.",
				},
				"counterpart_phone": map[string]any{
					"type":        "string",
					"description": "Counterpart phone in E.164 (+44...) or digits (44...) for 1:1 WhatsApp lookup. Supply exactly one of counterpart_email, counterpart_phone, or thread_id.",
				},
				"thread_id": map[string]any{
					"type":        "string",
					"description": "Email thread_id or opaque WhatsApp thread token (wa:<32-hex>). Supply exactly one of counterpart_email, counterpart_phone, or thread_id.",
				},
				"inbound_message_id": map[string]any{
					"type":        "string",
					"description": "Optional inbound email Message-ID for thread-link confidence (email selectors only).",
				},
				"limit": map[string]any{
					"type":        "integer",
					"description": "Maximum matches to return (default 10, max 10; values above 10 are clamped to 10).",
				},
			},
			"required":             []string{"since"},
			"additionalProperties": false,
		},
	}, s.sentCheck)
}

type sentCheckArgs struct {
	Since            string `json:"since"`
	Until            string `json:"until,omitempty"`
	CounterpartEmail string `json:"counterpart_email,omitempty"`
	CounterpartPhone string `json:"counterpart_phone,omitempty"`
	ThreadID         string `json:"thread_id,omitempty"`
	InboundMessageID string `json:"inbound_message_id,omitempty"`
	Limit            *int   `json:"limit,omitempty"`
}

func invalidSentCheck(msg string) *mcpsdk.CallToolResult {
	return &mcpsdk.CallToolResult{
		IsError: true,
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "sent_check: " + msg}},
	}
}

func (s *Server) nowUTC() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) sentCheck(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	client := store.Actor(ctx)
	var (
		channel  = "unknown"
		selector = "none"
		outcome  = "invalid_args"
		verdict  = ""
		covStat  = ""
		covCode  = ""
		nMatches = 0
	)
	defer func() {
		// Codes and counts only: never log arguments, addresses, phones, JIDs or subjects.
		slog.Info("mcp.sent_check",
			"client", client,
			"channel", channel,
			"selector", selector,
			"outcome", outcome,
			"verdict", verdict,
			"coverage", covStat,
			"reason", covCode,
			"matches", nMatches,
		)
	}()

	var args sentCheckArgs
	raw := req.Params.Arguments
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil || dec.More() {
		return invalidSentCheck("invalid arguments (unknown fields are not permitted)."), nil
	}

	sinceStr := strings.TrimSpace(args.Since)
	if sinceStr == "" {
		return invalidSentCheck("since is required (RFC3339)."), nil
	}
	since, err := time.Parse(time.RFC3339, sinceStr)
	if err != nil {
		return invalidSentCheck("since must be a valid RFC3339 timestamp."), nil
	}
	since = since.UTC()

	now := s.nowUTC()
	maxAge := time.Duration(store.SentCheckMaxDays) * 24 * time.Hour
	if now.Sub(since) > maxAge {
		outcome = "since_too_old"
		return invalidSentCheck("since must not be older than 45 days."), nil
	}

	var until *time.Time
	if u := strings.TrimSpace(args.Until); u != "" {
		tm, err := time.Parse(time.RFC3339, u)
		if err != nil {
			return invalidSentCheck("until must be a valid RFC3339 timestamp."), nil
		}
		tm = tm.UTC()
		if tm.Before(since) {
			return invalidSentCheck("until must be >= since."), nil
		}
		until = &tm
	}

	limit := store.SentCheckDefaultLimit
	if args.Limit != nil {
		if *args.Limit < 0 {
			return invalidSentCheck("limit must not be negative."), nil
		}
		if *args.Limit > 0 {
			limit = *args.Limit
		}
		if limit > store.SentCheckMaxLimit {
			limit = store.SentCheckMaxLimit
		}
	}

	emailArg := strings.TrimSpace(args.CounterpartEmail)
	phoneArg := strings.TrimSpace(args.CounterpartPhone)
	threadArg := strings.TrimSpace(args.ThreadID)
	inboundArg := strings.TrimSpace(args.InboundMessageID)

	selCount := 0
	if emailArg != "" {
		selCount++
	}
	if phoneArg != "" {
		selCount++
	}
	if threadArg != "" {
		selCount++
	}
	if selCount != 1 {
		return invalidSentCheck("provide exactly one of counterpart_email, counterpart_phone, or thread_id."), nil
	}

	q := store.SentCheckQuery{
		Since: since,
		Until: until,
		Limit: limit,
		Now:   now,
	}

	switch {
	case emailArg != "":
		channel = "email"
		selector = "counterpart_email"
		norm, err := mailcompose.NormalizeAddress(emailArg)
		if err != nil {
			return invalidSentCheck("invalid counterpart_email."), nil
		}
		q.CounterpartEmail = norm
	case phoneArg != "":
		channel = "whatsapp"
		selector = "counterpart_phone"
		if inboundArg != "" {
			return invalidSentCheck("inbound_message_id is only valid for email checks."), nil
		}
		digits, ok := parseCounterpartPhone(phoneArg)
		if !ok {
			return invalidSentCheck("invalid counterpart_phone; expected E.164 (+44...) or digits."), nil
		}
		q.CounterpartPhone = digits
	case threadArg != "":
		selector = "thread_id"
		if hasControlChar(threadArg) || len(threadArg) > 512 {
			return invalidSentCheck("invalid thread_id."), nil
		}
		if strings.HasPrefix(threadArg, store.ThreadTokenPrefix) {
			channel = "whatsapp"
			tok := strings.TrimPrefix(threadArg, store.ThreadTokenPrefix)
			if !waTokenHexRe.MatchString(tok) {
				return invalidSentCheck("invalid WhatsApp thread_id token."), nil
			}
			if inboundArg != "" {
				return invalidSentCheck("inbound_message_id is only valid for email checks."), nil
			}
			q.ThreadID = threadArg
		} else {
			if looksLikeWhatsAppJID(threadArg) {
				return invalidSentCheck("raw WhatsApp JIDs are not accepted in thread_id; use a wa: token or counterpart_phone."), nil
			}
			channel = "email"
			cleaned := strings.Trim(threadArg, "<> \t")
			if cleaned == "" {
				return invalidSentCheck("invalid thread_id."), nil
			}
			q.ThreadID = cleaned
		}
	}

	if inboundArg != "" {
		if hasControlChar(inboundArg) || len(inboundArg) > 512 {
			return invalidSentCheck("invalid inbound_message_id."), nil
		}
		cleaned := strings.Trim(inboundArg, "<> \t")
		if cleaned == "" {
			return invalidSentCheck("invalid inbound_message_id."), nil
		}
		q.InboundMessageID = cleaned
	}

	if s.Store == nil {
		outcome = "error"
		return invalidSentCheck("not available."), nil
	}

	res, err := s.Store.SentCheck(ctx, q)
	if err != nil {
		outcome = "error"
		return invalidSentCheck("query failed."), nil
	}

	outcome = "ok"
	verdict = res.Verdict
	covStat = res.Coverage.Status
	covCode = res.Coverage.Reason
	nMatches = len(res.Matches)

	out, _, err := textResult(res)
	if err != nil {
		outcome = "error"
		return invalidSentCheck("encode failed."), nil
	}
	return out, nil
}

// parseCounterpartPhone accepts an E.164 phone ("+15550100123") or bare
// international digits ("15550100123") and returns the digits only.
func parseCounterpartPhone(raw string) (string, bool) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return "", false
	}
	if strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	if len(s) < 8 || len(s) > 15 {
		return "", false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return "", false
		}
	}
	if !waid.IsE164("+" + s) {
		return "", false
	}
	return s, true
}

func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func looksLikeWhatsAppJID(s string) bool {
	low := strings.ToLower(s)
	for _, suf := range []string{"@s.whatsapp.net", "@lid", "@g.us", "@broadcast", "@newsletter", "@c.us"} {
		if strings.HasSuffix(low, suf) {
			return true
		}
	}
	return false
}
