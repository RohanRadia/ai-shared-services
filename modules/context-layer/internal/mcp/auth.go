package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	defaultRatePerMin   = 60
	defaultIPRatePerMin = 120
	defaultMaxBody      = 1 << 20
)

// ClientCredential is one named bearer token. Hash is the raw SHA-256 of the
// secret. ExpiresAt zero means the token does not expire. Tools is the
// allow-list of tool names and SyncSources the allow-list of sync_now sources;
// nil or empty means none (default deny).
type ClientCredential struct {
	Name        string
	Hash        []byte
	CreatedAt   time.Time
	ExpiresAt   time.Time
	Tools       []string
	SyncSources []string
}

// maxRestrictedLife is the longest a notes- or reconcile-class token may live.
const maxRestrictedLife = 90 * 24 * time.Hour

// AuthConfig is the MCP authenticator. An empty legacy token and an empty
// client list reject every call.
type AuthConfig struct {
	LegacyToken     string
	Clients         []ClientCredential
	RatePerMinute   int
	IPRatePerMinute int
	MaxBodyBytes    int64
}

// HashToken is the hex SHA-256 of a bearer token. The rotation script uses
// the same encoding.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// ErrReservedLegacyName stops startup (ParseAuth) when the registry has an
// entry named "legacy". That name is reserved for the MCP_AUTH_TOKEN client
// and its fixed scope; a registry entry with it could inherit or shadow that
// scope. On a runtime reload the previous token set is kept instead.
var ErrReservedLegacyName = errors.New(`mcp token registry: an entry is named "legacy", which is reserved for the MCP_AUTH_TOKEN client; ` +
	`fix: rename or revoke it (scripts/rotate-mcp-token.sh revoke legacy, then add it again under another name with --token-file PATH and --template or --tools) and restart`)

// ParseTokenRegistry reads the Secret Manager JSON document.
// Shape: {"tokens":[{"name","hash"|"token_sha256","created_at","expires_at",
// "tools":[..],"sync_sources":[..]}]}. An entry without `tools` may call
// nothing. An entry holding a notes- or reconcile-class tool without a valid
// expires_at (at most 90 days after created_at) loads as default-deny.
func ParseTokenRegistry(raw string) ([]ClientCredential, error) {
	return parseTokenRegistryAt(raw, time.Now())
}

func parseTokenRegistryAt(raw string, now time.Time) ([]ClientCredential, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var doc struct {
		Tokens []struct {
			Name        string   `json:"name"`
			Hash        string   `json:"hash"`
			TokenSHA256 string   `json:"token_sha256"`
			CreatedAt   string   `json:"created_at"`
			ExpiresAt   string   `json:"expires_at"`
			Tools       []string `json:"tools"`
			SyncSources []string `json:"sync_sources"`
		} `json:"tokens"`
	}
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		return nil, fmt.Errorf("mcp token registry: %w", err)
	}
	out := make([]ClientCredential, 0, len(doc.Tokens))
	seen := map[string]bool{}
	for _, t := range doc.Tokens {
		name := strings.TrimSpace(t.Name)
		if name == "" {
			return nil, errors.New("mcp token registry: a token is missing a name")
		}
		// Scopes are looked up by client name, so a duplicate name could hand
		// one token another entry's tools. Refuse the whole document; a reload
		// keeps the previous set.
		if seen[name] {
			return nil, fmt.Errorf("mcp token registry: duplicate name %s", name)
		}
		seen[name] = true
		if name == LegacyClientName {
			return nil, ErrReservedLegacyName
		}
		h, alias := strings.TrimSpace(t.Hash), strings.TrimSpace(t.TokenSHA256)
		if h != "" && alias != "" && !strings.EqualFold(h, alias) {
			return nil, fmt.Errorf("mcp token registry: %s hash and token_sha256 differ", name)
		}
		if h == "" {
			h = alias
		}
		sum, err := hex.DecodeString(h)
		if err != nil || len(sum) != sha256.Size {
			return nil, fmt.Errorf("mcp token registry: %s hash must be hex sha256", name)
		}
		var created, exp time.Time
		if strings.TrimSpace(t.CreatedAt) != "" {
			created, err = time.Parse(time.RFC3339, t.CreatedAt)
			if err != nil {
				return nil, fmt.Errorf("mcp token registry: %s created_at: %w", name, err)
			}
		}
		if strings.TrimSpace(t.ExpiresAt) != "" {
			exp, err = time.Parse(time.RFC3339, t.ExpiresAt)
			if err != nil {
				return nil, fmt.Errorf("mcp token registry: %s expires_at: %w", name, err)
			}
		}
		c := ClientCredential{
			Name: name, Hash: sum, CreatedAt: created, ExpiresAt: exp,
			Tools: cleanList(t.Tools), SyncSources: cleanList(t.SyncSources),
		}
		reason := restrictedViolation(c, now)
		if reason == "" {
			reason = sendViolation(c, now)
		}
		if reason != "" {
			slog.Warn("mcp token loaded as default-deny", "client", name, "reason", reason)
			c.Tools, c.SyncSources = nil, nil
		}
		out = append(out, c)
	}
	return out, nil
}

func cleanList(in []string) []string {
	var out []string
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// restrictedViolation applies the 90-day rule. It returns "" when the entry
// is fine, else a short reason that names no secret.
func restrictedViolation(c ClientCredential, now time.Time) string {
	if !slices.ContainsFunc(c.Tools, IsRestrictedTool) {
		return ""
	}
	if c.ExpiresAt.IsZero() {
		return "notes/reconcile tools require expires_at"
	}
	base := now
	if !c.CreatedAt.IsZero() {
		base = c.CreatedAt
	}
	if c.ExpiresAt.After(base.Add(maxRestrictedLife)) {
		return "expires_at is more than 90 days out"
	}
	return ""
}

// tokenApprovalDisabled is the code for the switched-off token approval path (BUI-28 M3,
// SA-RPT-118 s5.2). Migration 058 revoked EXECUTE on outbox_approve_token from context_mcp; the
// registry and the approve_draft handler refuse it too, for every client. The Option R card is
// the only approval path while P is off.
const (
	tokenApprovalDisabled       = "token_approval_disabled"
	tokenApprovalDisabledReason = tokenApprovalDisabled + " (token approval is disabled; use the R card)"
)

// sendViolation applies the MS-02 rules (v2 section 7.1, C-01, C-03). It returns
// "" when the entry is fine, else a short reason that names no secret; the entry
// then loads as default-deny.
//
//   - An entry holding any ApproveTools tool is denied outright (BUI-28 M3: token
//     approval is disabled; use the R card). The older rule (approve tools only, in a
//     non-agent client, 30 days) is kept below as a second layer.
//   - An entry holding OwnerWordsTools (approve_with_owner_words, BUI-28 r6 /
//     SA-RPT-122) is allowed ONLY when its name is exactly AshOwnerClient
//     ("primary-bot-drafter"), it holds only tools in AshOwnerDrafterTools() (the
//     6 tools: email draft tools, draft_whatsapp_message, and
//     approve_with_owner_words — never draft_whatsapp_reaction, sync_sources, or
//     mail/search/notes/ops/audit/approve tools), and it expires within 30 days
//     (maxApproveLife). Any other entry holding that tool loads as default-deny.
//   - Any entry named AshOwnerClient holding draft_whatsapp_reaction loads as
//     default-deny even when it holds no OwnerWordsTools (BUI-28 r9).
//   - An entry holding AuditTools holds nothing else (a drafter must not read
//     the audit).
//   - MediaTools are not enabled (MS-06/07): any entry listing one is denied.
//   - Draft and audit entries expire within 90 days; approve and owner-words
//     entries within 30.
func sendViolation(c ClientCredential, now time.Time) string {
	hasApprove := slices.ContainsFunc(c.Tools, func(t string) bool { return slices.Contains(ApproveTools, t) })
	hasOwnerWords := slices.ContainsFunc(c.Tools, func(t string) bool { return slices.Contains(OwnerWordsTools, t) })
	hasDraft := slices.ContainsFunc(c.Tools, func(t string) bool { return slices.Contains(DraftTools, t) })
	hasAudit := slices.ContainsFunc(c.Tools, func(t string) bool { return slices.Contains(AuditTools, t) })
	// BUI-28 M3: token approval is off. Any entry holding an approve tool (owner-approver
	// included) loads as default-deny, whatever else it holds or when it expires.
	if hasApprove {
		return tokenApprovalDisabledReason
	}
	if slices.ContainsFunc(c.Tools, func(t string) bool { return slices.Contains(MediaTools, t) }) {
		return "media tools are not enabled"
	}
	if !hasApprove && !hasOwnerWords && !hasDraft && !hasAudit {
		return ""
	}
	if c.Name == AshOwnerClient && slices.Contains(c.Tools, "draft_whatsapp_reaction") {
		return "primary-bot-drafter may not hold draft_whatsapp_reaction"
	}
	if hasOwnerWords {
		if c.Name != AshOwnerClient {
			return "owner-words approval is restricted to primary-bot-drafter"
		}
		allowed := AshOwnerDrafterTools()
		if slices.ContainsFunc(c.Tools, func(t string) bool { return !slices.Contains(allowed, t) }) {
			return "primary-bot-drafter may hold only AshOwnerDrafterTools (no draft_whatsapp_reaction)"
		}
		if len(c.SyncSources) > 0 {
			return "primary-bot-drafter may not hold sync_sources"
		}
	}
	if hasApprove && slices.ContainsFunc(c.Tools, func(t string) bool { return !slices.Contains(ApproveTools, t) }) {
		return "an approver entry may hold only approve tools"
	}
	if hasAudit && slices.ContainsFunc(c.Tools, func(t string) bool { return !slices.Contains(AuditTools, t) }) {
		return "an audit entry may hold only audit tools"
	}
	if hasDraft && hasApprove {
		return "draft and approve tools may not share an entry"
	}
	limit := maxDraftAuditLife
	if hasApprove || hasOwnerWords {
		limit = maxApproveLife
	}
	if c.ExpiresAt.IsZero() {
		return "send tools require expires_at"
	}
	base := now
	if !c.CreatedAt.IsZero() {
		base = c.CreatedAt
	}
	if c.ExpiresAt.After(base.Add(limit)) {
		return "expires_at is beyond the limit for send tools"
	}
	return ""
}

// ParseAuth builds an AuthConfig from process environment values.
// rate and ipRate of 0 disable that limiter. maxBody of 0 uses 1 MiB.
func ParseAuth(legacy, registry string, rate, ipRate int, maxBody int64) (AuthConfig, error) {
	clients, err := ParseTokenRegistry(registry)
	if err != nil {
		return AuthConfig{}, err
	}
	if strings.TrimSpace(legacy) == "" && len(clients) == 0 {
		return AuthConfig{}, errors.New("MCP auth is empty: set MCP_AUTH_TOKEN or MCP_AUTH_TOKENS")
	}
	if maxBody == 0 {
		maxBody = defaultMaxBody
	}
	return AuthConfig{
		LegacyToken:     legacy,
		Clients:         clients,
		RatePerMinute:   rate,
		IPRatePerMinute: ipRate,
		MaxBodyBytes:    maxBody,
	}, nil
}

type gate struct {
	mu      sync.Mutex
	legacy  []byte
	clients []ClientCredential
	buckets map[string]*bucket
	rate    int
	ipRate  int
	burst   int
	ipBurst int
	maxBody int64
	now     func() time.Time
}

type bucket struct {
	tokens  float64
	updated time.Time
}

func newGate(cfg AuthConfig) *gate {
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = defaultMaxBody
	}
	g := &gate{
		clients: append([]ClientCredential(nil), cfg.Clients...),
		buckets: map[string]*bucket{},
		rate:    cfg.RatePerMinute,
		ipRate:  cfg.IPRatePerMinute,
		burst:   burstFor(cfg.RatePerMinute),
		ipBurst: burstFor(cfg.IPRatePerMinute),
		maxBody: cfg.MaxBodyBytes,
		now:     time.Now,
	}
	if strings.TrimSpace(cfg.LegacyToken) != "" {
		sum := sha256.Sum256([]byte(cfg.LegacyToken))
		g.legacy = sum[:]
	}
	return g
}

func burstFor(perMin int) int {
	if perMin <= 0 {
		return 0
	}
	if perMin < 30 {
		return perMin
	}
	return 30
}

// authenticate compares the bearer token with every configured hash.
// The presented secret is hashed once and compared in constant time. When the
// token matches an expired entry it returns ("", false, <entry name>) so the
// caller can audit the 401; the name is the registry name, never the token.
func (g *gate) authenticate(presented string) (name string, ok bool, expiredName string) {
	sum := sha256.Sum256([]byte(presented))
	g.mu.Lock()
	defer g.mu.Unlock()
	matched := 0
	expiredMatch := 0
	now := g.now()
	for _, c := range g.clients {
		if len(c.Hash) != sha256.Size {
			continue
		}
		eq := subtle.ConstantTimeCompare(sum[:], c.Hash)
		expired := 0
		if !c.ExpiresAt.IsZero() && !now.Before(c.ExpiresAt) {
			expired = 1
		}
		if eq == 1 && expired == 0 && matched == 0 {
			name = c.Name
			matched = 1
		}
		if eq == 1 && expired == 1 && expiredMatch == 0 {
			expiredName = c.Name
			expiredMatch = 1
		}
	}
	if len(g.legacy) == sha256.Size {
		eq := subtle.ConstantTimeCompare(sum[:], g.legacy)
		if eq == 1 && matched == 0 {
			name = LegacyClientName
			matched = 1
		}
	} else {
		// A compare still runs when no legacy token is configured.
		var blank [sha256.Size]byte
		subtle.ConstantTimeCompare(sum[:], blank[:])
	}
	if matched == 1 && name != "" {
		return name, true, ""
	}
	return "", false, expiredName
}

// scopeFor returns the scope of an authenticated client, looked up by name
// under the gate mutex because the registry reloads at runtime. An empty or
// unknown name gets nothing. The legacy token is deny-all (legacyScope).
func (g *gate) scopeFor(client string) Scope {
	if client == "" {
		return Scope{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if client == LegacyClientName {
		if len(g.legacy) == sha256.Size {
			return legacyScope()
		}
		return Scope{}
	}
	for _, c := range g.clients {
		if c.Name == client {
			return Scope{Tools: c.Tools, SyncSources: c.SyncSources}
		}
	}
	return Scope{}
}

// toolPermitted reports whether client may call tool.
func (g *gate) toolPermitted(client, tool string) bool {
	if g == nil || tool == "" {
		return false
	}
	return slices.Contains(g.scopeFor(client).Tools, tool)
}

// syncSourcePermitted reports whether client may sync_now this source.
func (g *gate) syncSourcePermitted(client, source string) bool {
	if g == nil || source == "" {
		return false
	}
	return slices.Contains(g.scopeFor(client).SyncSources, source)
}

func (g *gate) replaceClients(clients []ClientCredential) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.clients = append([]ClientCredential(nil), clients...)
}

func (g *gate) allow(key string, perMin, burst int) bool {
	if perMin <= 0 {
		return true
	}
	now := g.now()
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.buckets) > 1024 {
		for k, b := range g.buckets {
			if now.Sub(b.updated) > 10*time.Minute {
				delete(g.buckets, k)
			}
		}
	}
	b := g.buckets[key]
	if b == nil {
		b = &bucket{tokens: float64(burst), updated: now}
		g.buckets[key] = b
	} else {
		b.tokens += now.Sub(b.updated).Minutes() * float64(perMin)
		if b.tokens > float64(burst) {
			b.tokens = float64(burst)
		}
		b.updated = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func (s *Server) protect(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" || r.URL.Path == "/readyz" {
			next.ServeHTTP(w, r)
			return
		}
		body, err := readBodyLimit(r.Body, s.gate.maxBody)
		if err != nil {
			if errors.Is(err, errBodyTooLarge) {
				http.Error(w, "request too large", http.StatusRequestEntityTooLarge)
				return
			}
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		ip := clientIP(r)
		if !s.gate.allow("ip:"+ip, s.gate.ipRate, s.gate.ipBurst) {
			w.Header().Set("Retry-After", "60")
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		presented := bearerToken(r.Header.Get("Authorization"))
		calls := peekCalls(body)
		client, ok, expired := s.gate.authenticate(presented)
		if !ok {
			if expired != "" {
				// An expired entry is still a named client: audit the refusal.
				for _, c := range calls {
					if c.method == "tools/call" {
						auditCall(expired, c.tool, http.StatusUnauthorized, 0, ip, 0, outcomeToolError)
					}
				}
			} else {
				slog.Info("mcp.auth_failed", "remote_ip", ip)
			}
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if !s.gate.allow("client:"+client, s.gate.rate, s.gate.burst) {
			w.Header().Set("Retry-After", "60")
			slog.Info("mcp.rate_limited", "client", client, "remote_ip", ip)
			http.Error(w, "too many requests", http.StatusTooManyRequests)
			return
		}
		// Layer b of the tool scope check (layer a is the SDK middleware in
		// scopeMiddleware). A batch is refused if any call in it is not permitted.
		for _, c := range calls {
			if c.method == "tools/call" && !s.gate.toolPermitted(client, c.tool) {
				for _, d := range calls {
					if d.method == "tools/call" {
						auditCall(client, d.tool, http.StatusForbidden, 0, ip, 0, outcomeToolError)
					}
				}
				writeNotPermitted(w, c.id)
				return
			}
		}
		rec := &captureWriter{ResponseWriter: w}
		start := time.Now()
		// The authenticated token name reaches create_task/update_task through
		// the request context. Dropping this call loses attribution.
		ar := AnnotateRequest(r, client)
		octx, outcomes := withOutcomes(ar.Context())
		next.ServeHTTP(rec, ar.WithContext(octx))
		status := rec.status
		if status == 0 {
			status = http.StatusOK
		}
		for _, c := range calls {
			if c.method == "tools/call" {
				auditCall(client, c.tool, status, rec.n, ip, time.Since(start).Milliseconds(), outcomes.get(c.tool, status))
			}
		}
	})
}

// validToolName is the shape a tool name must have to be logged verbatim.
var validToolName = regexp.MustCompile(`^[a-z_]{1,64}$`)

// logToolName returns the tool name for a log line: the name itself only if
// it matches ^[a-z_]{1,64}$, otherwise "invalid". A client controls this
// string, so nothing else reaches the log (Security Reviewer S-2).
func logToolName(name string) string {
	if validToolName.MatchString(name) {
		return name
	}
	return "invalid"
}

// auditCall writes the mcp.audit line. It never carries arguments or error
// text; outcome is one of the fixed values ok, tool_error, timeout, busy
// (BUI-25 AC-D6).
func auditCall(client, tool string, status, resultBytes int, ip string, durationMS int64, outcome string) {
	slog.Info("mcp.audit",
		"client", client,
		"tool", logToolName(tool),
		"status", status,
		"result_bytes", resultBytes,
		"remote_ip", ip,
		"duration_ms", durationMS,
		"outcome", outcome,
	)
}

// mcp.audit outcome values (BUI-25 AC-D6). Nothing else is ever logged there.
const (
	outcomeOK        = "ok"
	outcomeToolError = "tool_error"
	outcomeTimeout   = "timeout"
	outcomeBusy      = "busy"
)

func outcomeRank(o string) int {
	switch o {
	case outcomeTimeout:
		return 3
	case outcomeBusy:
		return 2
	case outcomeToolError:
		return 1
	}
	return 0
}

type outcomesKey struct{}

// callOutcomes carries each tool call's outcome from the SDK middleware
// (callWithDeadline) back to protect(), which writes the audit line. It is
// placed in the request context by protect(). A batch holding the same tool
// twice keeps the worst outcome.
type callOutcomes struct {
	mu sync.Mutex
	m  map[string]string
}

func withOutcomes(ctx context.Context) (context.Context, *callOutcomes) {
	o := &callOutcomes{m: map[string]string{}}
	return context.WithValue(ctx, outcomesKey{}, o), o
}

func recordOutcome(ctx context.Context, tool, outcome string) {
	o, _ := ctx.Value(outcomesKey{}).(*callOutcomes)
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if prev, ok := o.m[tool]; !ok || outcomeRank(outcome) > outcomeRank(prev) {
		o.m[tool] = outcome
	}
}

// get returns the recorded outcome. A call that never reached the
// middleware (the SDK refused it, or the HTTP status is an error) is
// tool_error; ok is only ever a recorded success.
func (o *callOutcomes) get(tool string, status int) string {
	o.mu.Lock()
	defer o.mu.Unlock()
	if v, ok := o.m[tool]; ok && status < 400 {
		return v
	}
	if v, ok := o.m[tool]; ok && v != outcomeOK {
		return v
	}
	return outcomeToolError
}

// writeNotPermitted answers a refused tools/call: HTTP 403 with a JSON-RPC
// error. id is the raw request id, or nil for null.
func writeNotPermitted(w http.ResponseWriter, id json.RawMessage) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	body, _ := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      id,
		"error":   map[string]any{"code": codeToolNotPermitted, "message": errToolNotPermitted},
	})
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusForbidden)
	_, _ = w.Write(body)
}

var errBodyTooLarge = errors.New("body too large")

func readBodyLimit(r io.Reader, max int64) ([]byte, error) {
	if max <= 0 {
		max = defaultMaxBody
	}
	body, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > max {
		return nil, errBodyTooLarge
	}
	return body, nil
}

func bearerToken(header string) string {
	const prefix = "Bearer "
	if len(header) < len(prefix) || !strings.EqualFold(header[:len(prefix)], prefix) {
		return ""
	}
	return strings.TrimSpace(header[len(prefix):])
}

func clientIP(r *http.Request) string {
	// The last hop is the one Cloud Run appended. Earlier hops are client-supplied.
	if xff := r.Header.Get("X-Forwarded-For"); xff != "" {
		parts := strings.Split(xff, ",")
		ip := strings.TrimSpace(parts[len(parts)-1])
		if ip != "" {
			return ip
		}
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

type peeked struct {
	method, tool string
	id           json.RawMessage
}

// peekCalls reads the method, tool name and id of one JSON-RPC request or of
// each element of a batch. Anything unparsable yields no entries; the SDK
// middleware still refuses a tool the client may not call.
func peekCalls(body []byte) []peeked {
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return nil
	}
	var raws []json.RawMessage
	if trimmed[0] == '[' {
		if err := json.Unmarshal(trimmed, &raws); err != nil {
			return nil
		}
	} else {
		raws = []json.RawMessage{trimmed}
	}
	var out []peeked
	for _, r := range raws {
		var env struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		if err := json.Unmarshal(r, &env); err != nil {
			continue
		}
		p := peeked{method: env.Method, id: env.ID}
		if env.Method == "tools/call" {
			p.tool = env.Params.Name
		}
		out = append(out, p)
	}
	return out
}

type captureWriter struct {
	http.ResponseWriter
	status int
	n      int
}

func (c *captureWriter) WriteHeader(code int) {
	if c.status == 0 {
		c.status = code
	}
	c.ResponseWriter.WriteHeader(code)
}

func (c *captureWriter) Write(b []byte) (int, error) {
	if c.status == 0 {
		c.status = http.StatusOK
	}
	n, err := c.ResponseWriter.Write(b)
	c.n += n
	return n, err
}

// RefreshTokens polls Secret Manager and replaces the named-token set.
// The legacy MCP_AUTH_TOKEN stays in effect for the life of the process.
// A fetch or parse error keeps the previous set. It does not start accepting
// unauthenticated calls. After ten consecutive failures the log is Error.
func (s *Server) RefreshTokens(ctx context.Context, secretResource string, every time.Duration) {
	if secretResource == "" || every <= 0 {
		return
	}
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.reloadTokens(ctx, secretResource); err != nil {
				s.noteRefreshFailure(err)
			} else {
				s.refreshFailures = 0
			}
		}
	}
}

func (s *Server) noteRefreshFailure(err error) {
	s.refreshFailures++
	if s.refreshFailures >= 10 {
		slog.Error("mcp token refresh failed", "consecutive", s.refreshFailures, "err", err)
		return
	}
	slog.Warn("mcp token refresh failed", "consecutive", s.refreshFailures, "err", err)
}

func (s *Server) reloadTokens(ctx context.Context, secretResource string) error {
	raw, err := fetchSecretPayload(ctx, secretResource)
	if err != nil {
		return err
	}
	clients, err := ParseTokenRegistry(string(raw))
	if err != nil {
		return err
	}
	if s.gate.sameClients(clients) {
		return nil
	}
	s.gate.replaceClients(clients)
	slog.Info("mcp tokens reloaded", "count", len(clients))
	return nil
}

func (g *gate) sameClients(clients []ClientCredential) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.clients) != len(clients) {
		return false
	}
	for i := range clients {
		a, b := g.clients[i], clients[i]
		if a.Name != b.Name || !bytes.Equal(a.Hash, b.Hash) ||
			!a.ExpiresAt.Equal(b.ExpiresAt) || !a.CreatedAt.Equal(b.CreatedAt) ||
			!slices.Equal(a.Tools, b.Tools) || !slices.Equal(a.SyncSources, b.SyncSources) {
			return false
		}
	}
	return true
}

func fetchSecretPayload(ctx context.Context, resource string) ([]byte, error) {
	token, err := metadataAccessToken(ctx)
	if err != nil {
		return nil, err
	}
	url := "https://secretmanager.googleapis.com/v1/" + strings.TrimPrefix(resource, "/") + "/versions/latest:access"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	client := &http.Client{Timeout: 10 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("secret manager status %d", resp.StatusCode)
	}
	var decoded struct {
		Payload struct {
			Data string `json:"data"`
		} `json:"payload"`
	}
	if err := json.Unmarshal(body, &decoded); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(decoded.Payload.Data)
}

func metadataAccessToken(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	if err != nil {
		return "", err
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata token status %d", resp.StatusCode)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &tok); err != nil {
		return "", err
	}
	if tok.AccessToken == "" {
		return "", errors.New("metadata token is empty")
	}
	return tok.AccessToken, nil
}
