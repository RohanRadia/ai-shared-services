package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/example-org/ai-context-layer/internal/waid"
)

// BUI-31 sent_check bounds and thresholds.
const (
	SentCheckMaxDays      = 45
	SentCheckStaleAfter   = 30 * time.Minute
	SentCheckDefaultLimit = 10
	SentCheckMaxLimit     = 10
	SentCheckMaxSubject   = 120
	sentCheckBudget       = 5 * time.Second
	sentCheckScanCap      = 2000
	sentCheckMaxChainHops = 6
	sentCheckMaxChainDocs = 200
)

// SentCheckQuery is the validated input to Store.SentCheck.
// Exactly one of CounterpartEmail, CounterpartPhone (digits only, no '+') or
// ThreadID ("wa:<32-hex>" or email thread id) must be set.
type SentCheckQuery struct {
	Since            time.Time
	Until            *time.Time
	CounterpartEmail string
	CounterpartPhone string
	ThreadID         string
	InboundMessageID string
	Limit            int
	Now              time.Time
}

// SentCheckCoverage reports whether Sent/WhatsApp sync coverage is fresh enough
// to trust a negative ("none") result.
type SentCheckCoverage struct {
	Status            string     `json:"status"`
	LastSentSyncAt    *time.Time `json:"last_sent_sync_at,omitempty"`
	SentCoverageStart *time.Time `json:"sent_coverage_start,omitempty"`
	Reason            string     `json:"reason,omitempty"`
}

// SentCheckMatch is one outbound email or WhatsApp message matching the query.
// It carries no body, snippet, email address, phone number or WhatsApp JID.
// Subject (email only) is untrusted message content capped at 120 characters.
type SentCheckMatch struct {
	Channel    string    `json:"channel"`
	DocumentID string    `json:"document_id"`
	OccurredAt time.Time `json:"occurred_at"`
	ThreadID   string    `json:"thread_id,omitempty"`
	Subject    string    `json:"subject,omitempty"`
	Match      string    `json:"match"`
	Confidence string    `json:"confidence"`
	Reasons    []string  `json:"reasons"`
}

// SentCheckResult is the structured output of sent_check.
type SentCheckResult struct {
	Verdict   string            `json:"verdict"`
	Coverage  SentCheckCoverage `json:"coverage"`
	Matches   []SentCheckMatch  `json:"matches"`
	Truncated bool              `json:"truncated"`
}

type healthSnap struct {
	status         string
	lastSuccessAt  *time.Time
	degradedDetail string
	lagSeconds     *int64
}

// SentCheck answers whether the owner has replied to a thread or sent a message to
// a counterpart since q.Since, in a single bounded 5 s READ ONLY transaction
// with SET LOCAL statement_timeout. It never calls GetThread and reads only
// tables granted to context_mcp (source_health, documents, email_locations,
// wa_threads).
func (s *Store) SentCheck(ctx context.Context, q SentCheckQuery) (SentCheckResult, error) {
	now := q.Now
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}
	limit := q.Limit
	if limit <= 0 {
		limit = SentCheckDefaultLimit
	}
	if limit > SentCheckMaxLimit {
		limit = SentCheckMaxLimit
	}

	sctx, cancel := context.WithTimeout(ctx, sentCheckBudget)
	defer cancel()
	tx, err := s.Pool.BeginTx(sctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return SentCheckResult{}, fmt.Errorf("sent check: %w", err)
	}
	defer rollbackBounded(ctx, tx)
	// Fixed constant (5000 ms), transaction-local: no user data in SQL.
	if _, err := tx.Exec(sctx, "SET LOCAL statement_timeout = 5000"); err != nil {
		return SentCheckResult{}, fmt.Errorf("sent check: %w", err)
	}

	isWA := q.CounterpartPhone != "" || strings.HasPrefix(q.ThreadID, ThreadTokenPrefix)
	res := SentCheckResult{Matches: []SentCheckMatch{}}
	if isWA {
		cov, err := sentCheckWACoverage(sctx, tx, now)
		if err != nil {
			return SentCheckResult{}, fmt.Errorf("sent check coverage: %w", err)
		}
		res.Coverage = cov
		matches, truncated, err := sentCheckWAMatches(sctx, tx, q, limit)
		if err != nil {
			return SentCheckResult{}, fmt.Errorf("sent check whatsapp: %w", err)
		}
		res.Matches = matches
		res.Truncated = truncated
	} else {
		cov, err := sentCheckEmailCoverage(sctx, tx, q.Since.UTC(), now)
		if err != nil {
			return SentCheckResult{}, fmt.Errorf("sent check coverage: %w", err)
		}
		res.Coverage = cov
		matches, truncated, err := sentCheckEmailMatches(sctx, tx, q, limit)
		if err != nil {
			return SentCheckResult{}, fmt.Errorf("sent check email: %w", err)
		}
		res.Matches = matches
		res.Truncated = truncated
	}
	res.Verdict = computeSentCheckVerdict(res.Coverage, res.Matches)
	return res, nil
}

func computeSentCheckVerdict(cov SentCheckCoverage, matches []SentCheckMatch) string {
	// Fail closed: never answer "none" (or "clear") when coverage is not ok.
	if cov.Status != "ok" {
		return "unknown"
	}
	for _, m := range matches {
		if m.Confidence == "clear" {
			return "clear"
		}
	}
	if len(matches) > 0 {
		return "unclear"
	}
	return "none"
}

// sentCheckEmailCoverage reads Sent sync health and the persisted first-sync
// coverage start from source_health('email_sent') (and checks 'email' for a
// whole-source error). Coverage start is stored in email_sent.lag_seconds as
// UTC Unix seconds by RecordSentSyncHealth so context_mcp reads the exact
// date-truncated first-sync boundary without a checkpoints grant or new column,
// and never widens coverage from older documents.
func sentCheckEmailCoverage(ctx context.Context, tx pgx.Tx, since time.Time, now time.Time) (SentCheckCoverage, error) {
	rows, err := tx.Query(ctx, `
		SELECT source, status, last_success_at, coalesce(degraded_detail, ''), lag_seconds
		FROM source_health
		WHERE source IN ('email', $1)
	`, EmailSentHealthSource)
	if err != nil {
		return SentCheckCoverage{}, err
	}
	snaps := map[string]healthSnap{}
	for rows.Next() {
		var src string
		var h healthSnap
		if err := rows.Scan(&src, &h.status, &h.lastSuccessAt, &h.degradedDetail, &h.lagSeconds); err != nil {
			rows.Close()
			return SentCheckCoverage{}, err
		}
		snaps[src] = h
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return SentCheckCoverage{}, err
	}

	sentRow, hasSent := snaps[EmailSentHealthSource]
	emailRow, hasEmail := snaps["email"]

	if !hasSent || sentRow.status == "not_configured" {
		return SentCheckCoverage{Status: "disabled", Reason: "sent_disabled"}, nil
	}

	cov := SentCheckCoverage{LastSentSyncAt: sentRow.lastSuccessAt}
	if sentRow.lagSeconds != nil && *sentRow.lagSeconds > 0 {
		t := time.Unix(*sentRow.lagSeconds, 0).UTC()
		cov.SentCoverageStart = &t
	}

	if sentRow.status == "degraded" || sentRow.degradedDetail != "" {
		code := extractSentCode(sentRow.degradedDetail)
		if code == "" {
			code = "sent_degraded"
		}
		cov.Status = "degraded"
		cov.Reason = code
		return cov, nil
	}
	if hasEmail && emailRow.status == "error" {
		cov.Status = "degraded"
		cov.Reason = "email_error"
		return cov, nil
	}
	if sentRow.status != "ok" || sentRow.lastSuccessAt == nil {
		cov.Status = "unknown"
		cov.Reason = "sent_never_synced"
		return cov, nil
	}
	if now.Sub(sentRow.lastSuccessAt.UTC()) > SentCheckStaleAfter {
		cov.Status = "unknown"
		cov.Reason = "sent_stale"
		return cov, nil
	}
	if cov.SentCoverageStart == nil {
		cov.Status = "unknown"
		cov.Reason = "sent_coverage_start_unknown"
		return cov, nil
	}
	if since.Before(*cov.SentCoverageStart) {
		cov.Status = "unknown"
		cov.Reason = "since_before_coverage"
		return cov, nil
	}
	cov.Status = "ok"
	cov.Reason = "ok"
	return cov, nil
}

// sentCheckWACoverage evaluates WhatsApp coverage from source_health('whatsapp').
// internal/bridge/run.go (healthLoop -> report) calls RecordSuccess("whatsapp", 0)
// every 30 s while client.IsConnected() is true, even on quiet chats with no
// message traffic. A 30-minute staleness bound therefore never marks quiet chats
// unknown while still failing closed if the worker VM has died leaving status='ok'.
func sentCheckWACoverage(ctx context.Context, tx pgx.Tx, now time.Time) (SentCheckCoverage, error) {
	var h healthSnap
	err := tx.QueryRow(ctx, `
		SELECT status, last_success_at, coalesce(degraded_detail, '')
		FROM source_health
		WHERE source = 'whatsapp'
	`).Scan(&h.status, &h.lastSuccessAt, &h.degradedDetail)
	if errors.Is(err, pgx.ErrNoRows) {
		return SentCheckCoverage{Status: "disabled", Reason: "whatsapp_disabled"}, nil
	}
	if err != nil {
		return SentCheckCoverage{}, err
	}
	if h.status == "not_configured" {
		return SentCheckCoverage{Status: "disabled", Reason: "whatsapp_disabled"}, nil
	}
	cov := SentCheckCoverage{LastSentSyncAt: h.lastSuccessAt}
	switch {
	case h.status == "degraded" || h.degradedDetail != "":
		cov.Status = "degraded"
		cov.Reason = "whatsapp_degraded"
	case h.status == "disconnected":
		cov.Status = "degraded"
		cov.Reason = "whatsapp_disconnected"
	case h.status == "error":
		cov.Status = "degraded"
		cov.Reason = "whatsapp_error"
	case (h.status != "ok" && h.status != "connected") || h.lastSuccessAt == nil:
		cov.Status = "unknown"
		cov.Reason = "whatsapp_never_synced"
	case now.Sub(h.lastSuccessAt.UTC()) > SentCheckStaleAfter:
		cov.Status = "unknown"
		cov.Reason = "whatsapp_stale"
	default:
		cov.Status = "ok"
		cov.Reason = "ok"
	}
	return cov, nil
}

func extractSentCode(detail string) string {
	for _, code := range []string{"sent_not_found", "sent_ambiguous", "sent_pull_failed"} {
		if strings.Contains(detail, code) {
			return code
		}
	}
	return ""
}

func normMsgID(s string) string {
	return strings.ToLower(strings.Trim(strings.TrimSpace(s), "<> \t"))
}

func trimMsgID(s string) string {
	return strings.Trim(strings.TrimSpace(s), "<> \t")
}

type emailMetaView struct {
	MessageID  string   `json:"message_id"`
	InReplyTo  string   `json:"in_reply_to"`
	References []string `json:"references"`
	To         []struct {
		Email string `json:"email"`
	} `json:"to"`
	Cc []struct {
		Email string `json:"email"`
	} `json:"cc"`
}

type emailSentCandidate struct {
	id       uuid.UUID
	occurred time.Time
	threadID string
	title    string
	meta     emailMetaView
}

type emailChainNode struct {
	threadID   string
	inReplyTo  string
	references []string
}

func sentCheckEmailMatches(ctx context.Context, tx pgx.Tx, q SentCheckQuery, limit int) ([]SentCheckMatch, bool, error) {
	inboundID := normMsgID(q.InboundMessageID)
	threadSel := normMsgID(q.ThreadID)
	inboundThread := ""
	targetIDs := map[string]bool{}
	rawSeedThreads := []string{}
	normSeedThreads := map[string]bool{}

	addSeedThread := func(raw string) {
		raw = trimMsgID(raw)
		n := normMsgID(raw)
		if n == "" {
			return
		}
		targetIDs[n] = true
		if !normSeedThreads[n] {
			normSeedThreads[n] = true
			rawSeedThreads = append(rawSeedThreads, raw)
		}
	}

	if threadSel != "" {
		addSeedThread(q.ThreadID)
	}
	if inboundID != "" {
		targetIDs[inboundID] = true
		rawIn := trimMsgID(q.InboundMessageID)
		var rawThread, rawInReply string
		var rawRefs []byte
		err := tx.QueryRow(ctx, `
			SELECT coalesce(thread_id, ''), coalesce(metadata ->> 'in_reply_to', ''), coalesce(metadata -> 'references', '[]'::jsonb)
			FROM documents
			WHERE source = 'email'
			  AND deleted_at IS NULL
			  AND source_id = $1
			LIMIT 1
		`, "mid:"+rawIn).Scan(&rawThread, &rawInReply, &rawRefs)
		if errors.Is(err, pgx.ErrNoRows) {
			err = tx.QueryRow(ctx, `
				SELECT coalesce(thread_id, ''), coalesce(metadata ->> 'in_reply_to', ''), coalesce(metadata -> 'references', '[]'::jsonb)
				FROM documents
				WHERE source = 'email'
				  AND deleted_at IS NULL
				  AND lower(trim(both '<> ' from coalesce(metadata ->> 'message_id', ''))) = $1
				ORDER BY occurred_at DESC
				LIMIT 1
			`, inboundID).Scan(&rawThread, &rawInReply, &rawRefs)
		}
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, false, err
		}
		if err == nil {
			inboundThread = normMsgID(rawThread)
			addSeedThread(rawThread)
			if r := normMsgID(rawInReply); r != "" {
				targetIDs[r] = true
			}
			var refs []string
			if json.Unmarshal(rawRefs, &refs) == nil {
				for _, r := range refs {
					if nr := normMsgID(r); nr != "" {
						targetIDs[nr] = true
					}
				}
			}
		}
	}

	// Expand seed threads (using documents_thread_idx) so replies whose
	// In-Reply-To/References point to any message in the thread (not only its
	// root) are immediately recognized as thread-linked.
	if len(rawSeedThreads) > 0 {
		if err := expandThreadTargetIDs(ctx, tx, rawSeedThreads, normSeedThreads, targetIDs); err != nil {
			return nil, false, err
		}
	}

	var rows pgx.Rows
	var err error
	if q.CounterpartEmail != "" {
		rows, err = tx.Query(ctx, `
			WITH live_sent AS (
				SELECT DISTINCT raw_item_id
				FROM email_locations
				WHERE role = 'sent'
				  AND superseded_at IS NULL
				  AND moved_at IS NULL
				  AND deleted_at IS NULL
			)
			SELECT d.id, d.occurred_at, coalesce(d.thread_id, ''), d.title, d.metadata
			FROM live_sent ls
			JOIN documents d ON d.raw_item_id = ls.raw_item_id
			WHERE d.source = 'email'
			  AND d.deleted_at IS NULL
			  AND d.occurred_at >= $1
			  AND ($2::timestamptz IS NULL OR d.occurred_at <= $2)
			  AND EXISTS (
			    SELECT 1 FROM jsonb_array_elements(
			      CASE WHEN jsonb_typeof(d.metadata -> 'to') = 'array' THEN d.metadata -> 'to' ELSE '[]'::jsonb END
			   || CASE WHEN jsonb_typeof(d.metadata -> 'cc') = 'array' THEN d.metadata -> 'cc' ELSE '[]'::jsonb END
			    ) a
			    WHERE lower(trim(coalesce(a ->> 'email', ''))) = $3
			  )
			ORDER BY d.occurred_at DESC, d.id DESC
			LIMIT $4
		`, q.Since.UTC(), q.Until, q.CounterpartEmail, sentCheckScanCap+1)
	} else {
		rows, err = tx.Query(ctx, `
			WITH live_sent AS (
				SELECT DISTINCT raw_item_id
				FROM email_locations
				WHERE role = 'sent'
				  AND superseded_at IS NULL
				  AND moved_at IS NULL
				  AND deleted_at IS NULL
			)
			SELECT d.id, d.occurred_at, coalesce(d.thread_id, ''), d.title, d.metadata
			FROM live_sent ls
			JOIN documents d ON d.raw_item_id = ls.raw_item_id
			WHERE d.source = 'email'
			  AND d.deleted_at IS NULL
			  AND d.occurred_at >= $1
			  AND ($2::timestamptz IS NULL OR d.occurred_at <= $2)
			ORDER BY d.occurred_at DESC, d.id DESC
			LIMIT $3
		`, q.Since.UTC(), q.Until, sentCheckScanCap+1)
	}
	if err != nil {
		return nil, false, err
	}

	candidates := make([]emailSentCandidate, 0, min(limit+1, 32))
	scanTruncated := false
	for rows.Next() {
		var c emailSentCandidate
		var rawMeta []byte
		if err := rows.Scan(&c.id, &c.occurred, &c.threadID, &c.title, &rawMeta); err != nil {
			rows.Close()
			return nil, false, err
		}
		if len(candidates) >= sentCheckScanCap {
			scanTruncated = true
			continue
		}
		_ = json.Unmarshal(rawMeta, &c.meta)
		candidates = append(candidates, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, false, err
	}

	// For any candidate whose thread_id/In-Reply-To/References does not directly
	// hit targetIDs, walk its ancestor chain (bounded hops and node count) via
	// indexed source_id lookups so multi-hop replies whose thread_id differs from
	// the root are still linked to the thread.
	chainLinked := make([]bool, len(candidates))
	if len(targetIDs) > 0 && len(candidates) > 0 {
		if err := resolveEmailThreadChains(ctx, tx, candidates, targetIDs, chainLinked); err != nil {
			return nil, false, err
		}
	}

	matches := make([]SentCheckMatch, 0, min(len(candidates), limit))
	for i, c := range candidates {
		m, linked := classifyEmailMatch(c.id, c.occurred, c.threadID, c.title, c.meta, q.CounterpartEmail, threadSel, inboundID, inboundThread, chainLinked[i])
		if q.CounterpartEmail == "" && !linked {
			continue
		}
		matches = append(matches, m)
	}

	// Rank clear thread matches ahead of unclear matches, then newest first.
	sort.Slice(matches, func(i, j int) bool {
		ci := matches[i].Confidence == "clear"
		cj := matches[j].Confidence == "clear"
		if ci != cj {
			return ci
		}
		if !matches[i].OccurredAt.Equal(matches[j].OccurredAt) {
			return matches[i].OccurredAt.After(matches[j].OccurredAt)
		}
		return matches[i].DocumentID > matches[j].DocumentID
	})

	truncated := scanTruncated && len(matches) >= limit
	if len(matches) > limit {
		matches = matches[:limit]
		truncated = true
	}
	return matches, truncated, nil
}

func expandThreadTargetIDs(ctx context.Context, tx pgx.Tx, rawSeeds []string, normSeeds map[string]bool, targetIDs map[string]bool) error {
	// Fast indexed lookup using documents_thread_idx on exact trimmed thread_id.
	rows, err := tx.Query(ctx, `
		SELECT coalesce(metadata ->> 'message_id', ''), coalesce(metadata ->> 'in_reply_to', ''), coalesce(metadata -> 'references', '[]'::jsonb)
		FROM documents
		WHERE source = 'email'
		  AND deleted_at IS NULL
		  AND thread_id = ANY($1)
		LIMIT $2
	`, rawSeeds, sentCheckMaxChainDocs)
	if err != nil {
		return err
	}
	found := 0
	for rows.Next() {
		var mid, irt string
		var rawRefs []byte
		if err := rows.Scan(&mid, &irt, &rawRefs); err != nil {
			rows.Close()
			return err
		}
		found++
		if n := normMsgID(mid); n != "" {
			targetIDs[n] = true
		}
		if n := normMsgID(irt); n != "" {
			targetIDs[n] = true
		}
		var refs []string
		if json.Unmarshal(rawRefs, &refs) == nil {
			for _, r := range refs {
				if nr := normMsgID(r); nr != "" {
					targetIDs[nr] = true
				}
			}
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	if found > 0 {
		return nil
	}
	// Fallback when caller supplied different case or angle brackets than stored.
	normList := make([]string, 0, len(normSeeds))
	for k := range normSeeds {
		normList = append(normList, k)
	}
	rows, err = tx.Query(ctx, `
		SELECT coalesce(metadata ->> 'message_id', ''), coalesce(metadata ->> 'in_reply_to', ''), coalesce(metadata -> 'references', '[]'::jsonb)
		FROM documents
		WHERE source = 'email'
		  AND deleted_at IS NULL
		  AND lower(trim(both '<> ' from coalesce(thread_id, ''))) = ANY($1)
		LIMIT $2
	`, normList, sentCheckMaxChainDocs)
	if err != nil {
		return err
	}
	for rows.Next() {
		var mid, irt string
		var rawRefs []byte
		if err := rows.Scan(&mid, &irt, &rawRefs); err != nil {
			rows.Close()
			return err
		}
		if n := normMsgID(mid); n != "" {
			targetIDs[n] = true
		}
		if n := normMsgID(irt); n != "" {
			targetIDs[n] = true
		}
		var refs []string
		if json.Unmarshal(rawRefs, &refs) == nil {
			for _, r := range refs {
				if nr := normMsgID(r); nr != "" {
					targetIDs[nr] = true
				}
			}
		}
	}
	rows.Close()
	return rows.Err()
}

func resolveEmailThreadChains(ctx context.Context, tx pgx.Tx, candidates []emailSentCandidate, targetIDs map[string]bool, linked []bool) error {
	// First check direct hits against targetIDs (which already include the seed
	// thread(s), inbound_message_id, and every message in those threads).
	frontier := map[string]string{} // normID -> raw trimmed ID
	unresolved := make([]int, 0)
	for i, c := range candidates {
		if hitsTarget(c.threadID, c.meta.InReplyTo, c.meta.References, targetIDs) {
			linked[i] = true
			continue
		}
		hasParent := false
		if raw := trimMsgID(c.meta.InReplyTo); raw != "" {
			frontier[normMsgID(raw)] = raw
			hasParent = true
		}
		for _, r := range c.meta.References {
			if raw := trimMsgID(r); raw != "" {
				frontier[normMsgID(raw)] = raw
				hasParent = true
			}
		}
		if hasParent {
			unresolved = append(unresolved, i)
		}
	}
	if len(unresolved) == 0 || len(frontier) == 0 {
		return nil
	}

	// Batched ancestor walk via UNIQUE (source, source_id) index.
	nodes := map[string]emailChainNode{}
	queried := map[string]bool{}
	for hop := 0; hop < sentCheckMaxChainHops && len(frontier) > 0 && len(queried) < sentCheckMaxChainDocs; hop++ {
		sourceIDs := make([]string, 0, len(frontier))
		for n, raw := range frontier {
			if queried[n] {
				continue
			}
			if len(queried) >= sentCheckMaxChainDocs {
				break
			}
			queried[n] = true
			sourceIDs = append(sourceIDs, "mid:"+raw)
		}
		if len(sourceIDs) == 0 {
			break
		}
		rows, err := tx.Query(ctx, `
			SELECT source_id, coalesce(thread_id, ''), coalesce(metadata ->> 'in_reply_to', ''), coalesce(metadata -> 'references', '[]'::jsonb)
			FROM documents
			WHERE source = 'email'
			  AND deleted_at IS NULL
			  AND source_id = ANY($1)
		`, sourceIDs)
		if err != nil {
			return err
		}
		nextFrontier := map[string]string{}
		for rows.Next() {
			var sid, th, irt string
			var rawRefs []byte
			if err := rows.Scan(&sid, &th, &irt, &rawRefs); err != nil {
				rows.Close()
				return err
			}
			var refs []string
			_ = json.Unmarshal(rawRefs, &refs)
			nKey := normMsgID(strings.TrimPrefix(sid, "mid:"))
			nodes[nKey] = emailChainNode{threadID: th, inReplyTo: irt, references: refs}
			if hitsTarget(th, irt, refs, targetIDs) {
				continue
			}
			if raw := trimMsgID(irt); raw != "" {
				if nk := normMsgID(raw); !queried[nk] {
					nextFrontier[nk] = raw
				}
			}
			for _, r := range refs {
				if raw := trimMsgID(r); raw != "" {
					if nk := normMsgID(raw); !queried[nk] {
						nextFrontier[nk] = raw
					}
				}
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		frontier = nextFrontier
	}

	// Evaluate whether each unresolved candidate reaches targetIDs through nodes.
	for _, idx := range unresolved {
		c := candidates[idx]
		visited := map[string]bool{}
		stack := []string{}
		if n := normMsgID(c.meta.InReplyTo); n != "" {
			stack = append(stack, n)
		}
		for _, r := range c.meta.References {
			if n := normMsgID(r); n != "" {
				stack = append(stack, n)
			}
		}
		for len(stack) > 0 {
			cur := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if visited[cur] {
				continue
			}
			visited[cur] = true
			if targetIDs[cur] {
				linked[idx] = true
				break
			}
			node, ok := nodes[cur]
			if !ok {
				continue
			}
			if hitsTarget(node.threadID, node.inReplyTo, node.references, targetIDs) {
				linked[idx] = true
				break
			}
			if n := normMsgID(node.inReplyTo); n != "" && !visited[n] {
				stack = append(stack, n)
			}
			for _, r := range node.references {
				if n := normMsgID(r); n != "" && !visited[n] {
					stack = append(stack, n)
				}
			}
		}
	}
	return nil
}

func hitsTarget(threadID, inReplyTo string, refs []string, targetIDs map[string]bool) bool {
	if n := normMsgID(threadID); n != "" && targetIDs[n] {
		return true
	}
	if n := normMsgID(inReplyTo); n != "" && targetIDs[n] {
		return true
	}
	for _, r := range refs {
		if n := normMsgID(r); n != "" && targetIDs[n] {
			return true
		}
	}
	return false
}

func classifyEmailMatch(id uuid.UUID, occurred time.Time, threadID, title string, meta emailMetaView, counterpartEmail, threadSel, inboundID, inboundThread string, chainLinked bool) (SentCheckMatch, bool) {
	normDocThread := normMsgID(threadID)
	normReplyTo := normMsgID(meta.InReplyTo)
	normDocMsgID := normMsgID(meta.MessageID)

	hasRef := func(target string) bool {
		if target == "" {
			return false
		}
		for _, r := range meta.References {
			if normMsgID(r) == target {
				return true
			}
		}
		return false
	}

	reasons := []string{"sent_location"}
	inReplyToMatch := (inboundID != "" && normReplyTo == inboundID) || (threadSel != "" && normReplyTo == threadSel)
	referencesMatch := hasRef(inboundID) || hasRef(threadSel)
	threadIDMatch := (threadSel != "" && normDocThread == threadSel) ||
		(inboundID != "" && normDocThread == inboundID) ||
		(inboundThread != "" && normDocThread == inboundThread)

	if inReplyToMatch {
		reasons = append(reasons, "in_reply_to_match")
	}
	if referencesMatch {
		reasons = append(reasons, "references_match")
	}
	if threadIDMatch {
		reasons = append(reasons, "thread_id_match")
	}
	directLinked := inReplyToMatch || referencesMatch || threadIDMatch
	if chainLinked && !directLinked {
		reasons = append(reasons, "thread_chain_match")
	}
	if normDocMsgID == "" {
		reasons = append(reasons, "no_message_id")
	}
	threadLinked := directLinked || chainLinked

	ccOnly := false
	if counterpartEmail != "" {
		inTo, inCc := false, false
		for _, a := range meta.To {
			if strings.EqualFold(strings.TrimSpace(a.Email), counterpartEmail) {
				inTo = true
				break
			}
		}
		for _, a := range meta.Cc {
			if strings.EqualFold(strings.TrimSpace(a.Email), counterpartEmail) {
				inCc = true
				break
			}
		}
		ccOnly = !inTo && inCc
	}

	matchKind := "address"
	confidence := "unclear"
	switch {
	case ccOnly:
		reasons = append(reasons, "cc_only")
		if threadLinked {
			matchKind = "thread"
		}
		confidence = "unclear"
	case threadLinked:
		matchKind = "thread"
		confidence = "clear"
	default:
		reasons = append(reasons, "address_only")
		matchKind = "address"
		confidence = "unclear"
	}

	return SentCheckMatch{
		Channel:    "email",
		DocumentID: id.String(),
		OccurredAt: occurred.UTC(),
		ThreadID:   threadID,
		Subject:    capSubject(title, SentCheckMaxSubject),
		Match:      matchKind,
		Confidence: confidence,
		Reasons:    reasons,
	}, threadLinked
}

func sentCheckWAMatches(ctx context.Context, tx pgx.Tx, q SentCheckQuery, limit int) ([]SentCheckMatch, bool, error) {
	var targetJID, waToken string
	if q.CounterpartPhone != "" {
		targetJID = q.CounterpartPhone + "@" + waid.PhoneServer
		var tok string
		err := tx.QueryRow(ctx, `SELECT token FROM wa_threads WHERE chat_jid = $1`, targetJID).Scan(&tok)
		if err == nil && tok != "" {
			waToken = ThreadTokenPrefix + tok
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, false, err
		}
	} else {
		tok := strings.TrimPrefix(q.ThreadID, ThreadTokenPrefix)
		err := tx.QueryRow(ctx, `SELECT chat_jid FROM wa_threads WHERE token = $1`, tok).Scan(&targetJID)
		if errors.Is(err, pgx.ErrNoRows) {
			return []SentCheckMatch{}, false, nil
		}
		if err != nil {
			return nil, false, err
		}
		waToken = q.ThreadID
	}

	rows, err := tx.Query(ctx, `
		SELECT d.id, d.occurred_at, coalesce(d.metadata ->> 'is_group', 'false')
		FROM documents d
		WHERE d.source = 'whatsapp'
		  AND d.deleted_at IS NULL
		  AND d.metadata ->> 'from_me' = 'true'
		  AND d.metadata ->> 'chat_jid' = $1
		  AND d.occurred_at >= $2
		  AND ($3::timestamptz IS NULL OR d.occurred_at <= $3)
		ORDER BY d.occurred_at DESC, d.id DESC
		LIMIT $4
	`, targetJID, q.Since.UTC(), q.Until, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()

	jidIsGroup := strings.HasSuffix(strings.ToLower(targetJID), "@g.us")
	matches := []SentCheckMatch{}
	truncated := false
	for rows.Next() {
		var id uuid.UUID
		var occurred time.Time
		var isGroupStr string
		if err := rows.Scan(&id, &occurred, &isGroupStr); err != nil {
			return nil, false, err
		}
		if len(matches) >= limit {
			truncated = true
			continue
		}
		isGroup := jidIsGroup || strings.EqualFold(isGroupStr, "true")
		confidence := "clear"
		reasons := []string{"whatsapp_from_me", "direct_chat"}
		if isGroup {
			confidence = "unclear"
			reasons = []string{"whatsapp_from_me", "group_chat"}
		}
		matches = append(matches, SentCheckMatch{
			Channel:    "whatsapp",
			DocumentID: id.String(),
			OccurredAt: occurred.UTC(),
			ThreadID:   waToken,
			Match:      "chat",
			Confidence: confidence,
			Reasons:    reasons,
		})
	}
	if err := rows.Err(); err != nil {
		return nil, false, err
	}
	return matches, truncated, nil
}

// capSubject cleans control characters and caps an email subject to at most
// maxLen characters (both rune count and byte length <= maxLen).
func capSubject(s string, maxLen int) string {
	var b strings.Builder
	b.Grow(min(len(s), maxLen))
	runes := 0
	prevSpace := true
	for _, r := range s {
		if r == '\r' || r == '\n' || r == '\t' {
			r = ' '
		} else if unicode.IsControl(r) {
			continue
		}
		if r == ' ' {
			if prevSpace {
				continue
			}
			prevSpace = true
		} else {
			prevSpace = false
		}
		rl := utf8.RuneLen(r)
		if rl < 0 || runes+1 > maxLen || b.Len()+rl > maxLen {
			break
		}
		b.WriteRune(r)
		runes++
	}
	return strings.TrimRight(b.String(), " ")
}
