package approval

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html/template"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

//go:embed assets/*
var assets embed.FS

// DB is the approval service's database surface (*store.Store on the
// context_approval role). It has no send call, and the package imports no send
// code.
type DB interface {
	ApprovalRequestGet(ctx context.Context, linkHash string) (store.ApprovalRequestView, bool, error)
	ApprovePasskey(ctx context.Context, requestID, nonceHash, contentHash string, credentialID []byte, signCount uint32) (store.ApprovalResult, error)
	ApproveCardTap(ctx context.Context, requestID, nonceHash, contentHash string) (store.CardTapResult, error)
	ApprovalFail(ctx context.Context, requestID, code string) (int, error)
	PasskeyActive(ctx context.Context) ([]store.PasskeyRow, error)
	EnrolBegin(ctx context.Context, tokenHash, codeHash string, session json.RawMessage) (string, int, error)
	EnrolAssertBegin(ctx context.Context, tokenHash, codeHash string, nonce []byte) (string, error)
	EnrolAssertSession(ctx context.Context, tokenHash string) (string, []byte, error)
	EnrolAssertFinish(ctx context.Context, tokenHash string, credentialID []byte, signCount uint32) (string, error)
	EnrolSession(ctx context.Context, tokenHash string) (string, json.RawMessage, error)
	EnrolFinish(ctx context.Context, tokenHash string, credentialID []byte, credential json.RawMessage, signCount uint32, label string) (string, int, error)
}

// Server is the approval HTTP service. It has two surfaces:
//
//   - P (Enabled, APPROVAL_P_ENABLED): the passkey page /a/*, enrolment /enrol*, and /static/*.
//   - R (R selectable, APPROVAL_R_ENABLED plus its verified_by): the card /r/{token} and the tap
//     /r/{token}/tap, and /static/* so the card can load its CSS and JS.
//
// Round 88: R no longer needs P. With P off and R selectable, /r/* and /static/* are served
// (POSTs need an Origin in ROrigins, or in the RP's list when P is on) while /a/* and /enrol*
// stay 503. With both off (the default) every route except /healthz answers 503 and touches
// nothing: no database call, no write, no log of a request id.
type Server struct {
	// Enabled is the P surface (APPROVAL_P_ENABLED).
	Enabled bool
	RP      *RP
	// ROrigins is the exact-origin allow-list for R POSTs when there is no RP (P off). It is
	// APPROVAL_ORIGIN plus APPROVAL_EXTRA_ORIGINS, checked by ValidateRPConfig; never the Host
	// header. Empty with P off means the R surface is not served.
	ROrigins []string
	DB       DB
	// Recheck is the class A exact-handle eligibility question for a draft's
	// target, asked again at approve time (AC5). Required for class A.
	Recheck func(ctx context.Context, channel, kind string, target json.RawMessage) bool
	// R is Option R's configuration (inert). Unselectable, every /r route answers 503.
	R   RConfig
	Now func() time.Time

	limitMu sync.Mutex
	limitAt []time.Time
}

func (s *Server) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// allow is one global limit on the POST routes: 60 a minute per instance.
func (s *Server) allow() bool {
	s.limitMu.Lock()
	defer s.limitMu.Unlock()
	now := s.now()
	keep := s.limitAt[:0]
	for _, t := range s.limitAt {
		if now.Sub(t) < time.Minute {
			keep = append(keep, t)
		}
	}
	s.limitAt = keep
	if len(s.limitAt) >= 60 {
		return false
	}
	s.limitAt = append(s.limitAt, now)
	return true
}

// Handler is the whole service.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		secure(w)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, "ok")
	})
	mux.HandleFunc("GET /a/{token}", s.page)
	mux.HandleFunc("POST /a/{token}/begin", s.begin)
	mux.HandleFunc("POST /a/{token}/approve", s.approve)
	mux.HandleFunc("GET /r/{token}", s.rCard)
	mux.HandleFunc("POST /r/{token}/tap", s.rTap)
	mux.HandleFunc("GET /enrol", s.enrolPage)
	mux.HandleFunc("POST /enrol/begin", s.enrolBegin)
	mux.HandleFunc("POST /enrol/assert/begin", s.enrolAssertBegin)
	mux.HandleFunc("POST /enrol/assert/finish", s.enrolAssertFinish)
	mux.HandleFunc("POST /enrol/finish", s.enrolFinish)
	mux.HandleFunc("GET /static/{name}", s.static)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secure(w)
		if r.URL.Path != "/healthz" && !s.Enabled && !(s.rOnly() && rSurface(r.URL.Path)) {
			http.Error(w, "approval service is not enabled", http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodPost && !s.originAllowed(r.Header.Get("Origin")) {
			// POST needs an Origin that is exactly one of the pinned origins (AC15, AC17). A
			// browser always sends Origin on a fetch POST; a missing or foreign one is refused.
			// The Host header is never read: the RP ID and origins come from configuration.
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		mux.ServeHTTP(w, r)
	})
}

// rOnly reports whether the R surface is served while P is off: R selectable, a database and
// a pinned origin list. Any of them missing keeps the P-off default (503 except /healthz).
func (s *Server) rOnly() bool {
	return !s.Enabled && s.R.Selectable() && s.DB != nil && len(s.ROrigins) > 0
}

// rSurface is the set of paths the R card needs: the card, its tap, and the static assets.
// /a/* and /enrol* are P only and are never in it.
func rSurface(path string) bool {
	return strings.HasPrefix(path, "/r/") || strings.HasPrefix(path, "/static/")
}

// originAllowed is the POST Origin check: the RP's pinned list when P is on, else ROrigins.
// Neither configured refuses every POST (fail closed).
func (s *Server) originAllowed(o string) bool {
	if s.RP != nil {
		return s.RP.OriginAllowed(o)
	}
	for _, a := range s.ROrigins {
		if o == a {
			return true
		}
	}
	return false
}

// secure sets the headers on every response: no third-party script, no inline
// script, no framing, no referrer, no caching.
func secure(w http.ResponseWriter) {
	h := w.Header()
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Cross-Origin-Opener-Policy", "same-origin")
	h.Set("Permissions-Policy", "publickey-credentials-get=(self), publickey-credentials-create=(self)")
}

func (s *Server) static(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var ctype string
	switch name {
	case "style.css":
		ctype = "text/css; charset=utf-8"
	case "common.js", "approve.js", "enrol.js":
		ctype = "text/javascript; charset=utf-8"
	default:
		http.NotFound(w, r)
		return
	}
	b, err := assets.ReadFile("assets/" + name)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", ctype)
	_, _ = w.Write(b)
}

var pageTmpl = template.Must(template.New("page").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer"><title>Approve a message</title>
<link rel="stylesheet" href="/static/style.css"></head>
<body>
<h1>Approve this message?</h1>
<div class="card">
<div class="note">Check the hash on the card matches:</div>
<div class="hash">{{.Prefix}}</div>
<div class="full-hash">{{.Hash}}</div>
<dl class="fields">
<dt>Channel</dt><dd>{{.Channel}} ({{.Kind}})</dd>
<dt>Class</dt><dd>{{.Class}}</dd>
<dt>Draft</dt><dd>{{.DraftID}}</dd>
{{range .Fields}}<dt>{{.Name}}</dt>{{if .Block}}<dd><pre class="block">
{{.Value}}</pre></dd>{{else}}<dd>{{.Value}}</dd>{{end}}
{{end}}</dl>
</div>
<p class="note">This is the whole draft: nothing is cut. Approving needs your passkey (Face ID). Expires {{.Expires}}.</p>
<button id="approve" type="button">Approve with Face ID</button>
<p id="status" role="status"></p>
<script src="/static/common.js"></script><script src="/static/approve.js"></script>
</body></html>`))

var gonePage = template.Must(template.New("gone").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<title>Not available</title><link rel="stylesheet" href="/static/style.css"></head>
<body><h1>{{.Title}}</h1><p class="note">{{.Text}}</p></body></html>`))

var enrolTmpl = template.Must(template.New("enrol").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">
<meta name="referrer" content="no-referrer"><title>Enrol a passkey</title><link rel="stylesheet" href="/static/style.css"></head>
<body><h1>Enrol a passkey</h1>
<p class="note">Only do this on your own phone, and only if you started it in a terminal just now. Type the code shown on that terminal. Face ID creates the passkey on this origin. You can add a backup passkey in the same sitting.</p>
<p><label for="code">Code shown on your terminal</label><br><input id="code" type="text" autocomplete="off" autocapitalize="characters" maxlength="9" size="12"></p>
<button id="enrol" type="button">Create passkey with Face ID</button>
<p id="status" role="status"></p>
<script src="/static/common.js"></script><script src="/static/enrol.js"></script></body></html>`))

func gone(w http.ResponseWriter, status int, title, text string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_ = gonePage.Execute(w, map[string]string{"Title": title, "Text": text})
}

// loaded is a request that passed every read-side check.
type loaded struct {
	view store.ApprovalRequestView
	c    Canonical
}

// load reads a request by the hash of its unguessable URL token, and the draft it
// covers, re-renders the draft and checks the canonical hash is still the one
// requested. An unknown token and a malformed token are the same not_found (no hint,
// no body). A draft that cannot be rendered in full, or whose hash moved, is a
// refusal: never a truncated page. method is "P" or "R": a request of the other
// method is not served here.
func (s *Server) load(ctx context.Context, token, method string) (loaded, string) {
	lh, err := LinkHash(token)
	if err != nil {
		return loaded{}, CodeNotFound
	}
	v, found, err := s.DB.ApprovalRequestGet(ctx, lh)
	if err != nil {
		return loaded{}, CodeUnavailable
	}
	if !found || v.Method != method {
		return loaded{}, CodeNotFound
	}
	switch {
	case v.ReqState == "approved" || v.ReqState == "consumed":
		return loaded{}, "request_used"
	case v.ReqState != "pending":
		return loaded{}, "request_" + v.ReqState
	case !v.ExpiresAt.After(s.now()):
		return loaded{}, "request_expired"
	case v.DraftState != "draft":
		return loaded{}, CodeRequestGone
	}
	c, err := Build(v.DraftID, v.Channel, v.Kind, v.Target, v.Payload)
	if err != nil {
		return loaded{}, CodeUnrenderable
	}
	if c.Hash() != v.ContentHash {
		return loaded{}, CodeDraftChanged
	}
	return loaded{view: v, c: c}, ""
}

func (s *Server) eligible(ctx context.Context, v store.ApprovalRequestView) bool {
	if v.RiskClass != "A" && v.RiskClass != "F" {
		return true
	}
	return s.Recheck != nil && s.Recheck(ctx, v.Channel, v.Kind, v.Target)
}

func (s *Server) page(w http.ResponseWriter, r *http.Request) {
	l, code := s.load(r.Context(), r.PathValue("token"), "P")
	if code != "" {
		slog.Info("approval page refused", "code", code)
		switch code {
		case CodeUnrenderable:
			gone(w, http.StatusUnprocessableEntity, "Cannot show this draft in full", "This draft is too large or contains content that cannot be shown faithfully, so it cannot be approved here. Nothing was approved.")
		case CodeNotFound:
			gone(w, http.StatusNotFound, "Not found", "There is no such request.")
		case CodeUnavailable:
			gone(w, http.StatusServiceUnavailable, "Unavailable", "Try again in a moment.")
		default:
			gone(w, http.StatusGone, "No longer valid", "This request has expired, was already used, or the draft changed. Ask for a new request.")
		}
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	err := pageTmpl.Execute(w, map[string]any{
		"Prefix":  Prefix(l.c.Hash()),
		"Hash":    l.c.Hash(),
		"Channel": l.c.Channel,
		"Kind":    l.c.Kind,
		"Class":   l.view.RiskClass,
		"DraftID": l.c.DraftID,
		"Fields":  l.c.Fields,
		"Expires": l.view.ExpiresAt.UTC().Format("15:04 UTC"),
	})
	if err != nil {
		slog.Error("approval page render failed")
	}
}

type beginIn struct {
	Nonce string `json:"nonce"`
}

type approveIn struct {
	Nonce     string          `json:"nonce"`
	Assertion json.RawMessage `json:"assertion"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func refuse(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]any{"ok": false, "code": code})
}

func readJSON(w http.ResponseWriter, r *http.Request, v any) bool {
	ct, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";")
	if strings.TrimSpace(strings.ToLower(ct)) != "application/json" {
		refuse(w, http.StatusUnsupportedMediaType, "bad_request")
		return false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil || json.Unmarshal(body, v) != nil {
		refuse(w, http.StatusBadRequest, "bad_request")
		return false
	}
	return true
}

// nonceFor decodes the client's nonce and checks it against the stored hash. A
// wrong nonce is refused here, before any passkey is asked for.
func nonceFor(v store.ApprovalRequestView, raw string) ([]byte, bool) {
	n, err := DecodeNonce(raw)
	if err != nil || NonceHash(n) != v.NonceHash {
		return nil, false
	}
	return n, true
}

func (s *Server) begin(w http.ResponseWriter, r *http.Request) {
	var in beginIn
	if !readJSON(w, r, &in) {
		return
	}
	if !s.allow() {
		refuse(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	l, code := s.load(r.Context(), r.PathValue("token"), "P")
	if code != "" {
		refuse(w, statusFor(code), code)
		return
	}
	nonce, ok := nonceFor(l.view, in.Nonce)
	if !ok {
		refuse(w, http.StatusForbidden, "nonce_mismatch")
		return
	}
	if !s.eligible(r.Context(), l.view) {
		_, _ = s.DB.ApprovalFail(r.Context(), l.view.RequestID, CodeNotEligible)
		refuse(w, http.StatusForbidden, CodeNotEligible)
		return
	}
	creds, err := s.DB.PasskeyActive(r.Context())
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	opts, err := s.RP.BeginApprove(creds, l.view.ContentHash, nonce)
	if err != nil {
		refuse(w, http.StatusForbidden, CodeNoPasskey)
		return
	}
	writeJSON(w, http.StatusOK, opts)
}

func statusFor(code string) int {
	if code == CodeNotFound {
		return http.StatusNotFound
	}
	if code == CodeUnavailable {
		return http.StatusServiceUnavailable
	}
	return http.StatusGone
}

// SignCountAlert is the fixed log line a non-increasing non-zero sign count raises
// (M3, AC16). A log-based metric and alert in Terraform watch for exactly this message.
const SignCountAlert = "approval.signcount.regressed"

func (s *Server) approve(w http.ResponseWriter, r *http.Request) {
	var in approveIn
	if !readJSON(w, r, &in) {
		return
	}
	if !s.allow() {
		refuse(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	ctx := r.Context()
	l, code := s.load(ctx, r.PathValue("token"), "P")
	if code != "" {
		refuse(w, statusFor(code), code)
		return
	}
	fail := func(status int, code string) {
		_, _ = s.DB.ApprovalFail(ctx, l.view.RequestID, code)
		slog.Info("approval refused", "code", code)
		refuse(w, status, code)
	}
	nonce, ok := nonceFor(l.view, in.Nonce)
	if !ok {
		fail(http.StatusForbidden, "nonce_mismatch")
		return
	}
	if !s.eligible(ctx, l.view) {
		fail(http.StatusForbidden, CodeNotEligible)
		return
	}
	creds, err := s.DB.PasskeyActive(ctx)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	ver, err := s.RP.FinishApprove(creds, l.view.ContentHash, nonce, in.Assertion, l.view.ExpiresAt)
	if err != nil {
		if errors.Is(err, ErrSignCount) {
			slog.Error(SignCountAlert, "step", "approve")
		}
		fail(http.StatusForbidden, CodeBadAssertion)
		return
	}
	res, err := s.DB.ApprovePasskey(ctx, l.view.RequestID, l.view.NonceHash, l.view.ContentHash, ver.CredentialID, ver.SignCount)
	if err != nil {
		slog.Error("approval write failed")
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	slog.Info("approval decided", "ok", res.OK, "code", res.Code)
	if !res.OK {
		if res.Code == store.ApprovalSignCountBad {
			slog.Error(SignCountAlert, "step", "approve_sql")
		}
		refuse(w, http.StatusForbidden, res.Code)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// rGate answers 503 unless Option R is selectable (flag on AND verified_by set).
func (s *Server) rGate(w http.ResponseWriter) bool {
	if !s.R.Selectable() {
		refuse(w, http.StatusServiceUnavailable, CodeREnabled)
		return false
	}
	return true
}

// rCard serves the Option R card: the same canonical draft as the P page, in full, as
// JSON for the card to show (full body, every recipient, hash prefix, no truncation).
// Inert: 503 unless R is selectable.
func (s *Server) rCard(w http.ResponseWriter, r *http.Request) {
	if !s.rGate(w) {
		return
	}
	l, code := s.load(r.Context(), r.PathValue("token"), "R")
	if code != "" {
		refuse(w, statusFor(code), code)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "draft_id": l.c.DraftID, "channel": l.c.Channel, "kind": l.c.Kind, "class": l.view.RiskClass,
		"hash": l.c.Hash(), "hash_prefix": Prefix(l.c.Hash()), "fields": l.c.Fields,
		"expires_at": l.view.ExpiresAt.UTC(),
	})
}

// rTap is the Option R approve signal. Inert: 503 unless R is selectable; the SQL then
// refuses unless the R gate is open, the draft is class A and the daily cap allows it,
// and it sets the 120-second hold itself. A tap is not a passkey and is evidence only
// under the recorded risk acceptance (AC13, not built).
func (s *Server) rTap(w http.ResponseWriter, r *http.Request) {
	if !s.rGate(w) {
		return
	}
	var in beginIn
	if !readJSON(w, r, &in) {
		return
	}
	if !s.allow() {
		refuse(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	ctx := r.Context()
	l, code := s.load(ctx, r.PathValue("token"), "R")
	if code != "" {
		refuse(w, statusFor(code), code)
		return
	}
	if _, ok := nonceFor(l.view, in.Nonce); !ok {
		_, _ = s.DB.ApprovalFail(ctx, l.view.RequestID, "nonce_mismatch")
		refuse(w, http.StatusForbidden, "nonce_mismatch")
		return
	}
	if !s.eligible(ctx, l.view) {
		_, _ = s.DB.ApprovalFail(ctx, l.view.RequestID, CodeNotEligible)
		refuse(w, http.StatusForbidden, CodeNotEligible)
		return
	}
	res, err := s.DB.ApproveCardTap(ctx, l.view.RequestID, l.view.NonceHash, l.view.ContentHash)
	if err != nil {
		slog.Error("approval write failed")
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	slog.Info("approval decided", "ok", res.OK, "code", res.Code, "method", "R")
	if !res.OK {
		refuse(w, http.StatusForbidden, res.Code)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hold_until": res.HoldUntil})
}

func (s *Server) enrolPage(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = enrolTmpl.Execute(w, nil)
}

// TokenHash is the SHA-256 of an enrolment token (32 bytes, base64url) as hex.
func TokenHash(token string) (string, error) {
	b, err := DecodeNonce(token) // the same 32-byte base64url form
	if err != nil {
		return "", errors.New("approval: bad token")
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:]), nil
}

type enrolBeginIn struct {
	Token string `json:"token"`
	Code  string `json:"code"`
}

type enrolAssertFinishIn struct {
	Token     string          `json:"token"`
	Assertion json.RawMessage `json:"assertion"`
}

type enrolFinishIn struct {
	Token      string          `json:"token"`
	Label      string          `json:"label"`
	Credential json.RawMessage `json:"credential"`
}

var labelRe = regexp.MustCompile(`^[a-z0-9_.:-]{1,40}$`)

func (s *Server) enrolBegin(w http.ResponseWriter, r *http.Request) {
	var in enrolBeginIn
	if !readJSON(w, r, &in) {
		return
	}
	if !s.allow() {
		refuse(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	th, err := TokenHash(in.Token)
	if err != nil {
		refuse(w, http.StatusForbidden, "token_invalid")
		return
	}
	ctx := r.Context()
	existing, err := s.DB.PasskeyActive(ctx)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	creation, session, err := s.RP.BeginEnrol(existing)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	sj, err := json.Marshal(session)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	code, _, err := s.DB.EnrolBegin(ctx, th, CodeHash(in.Code), sj)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	if code != "ok" {
		slog.Info("enrolment refused", "code", code)
		refuse(w, http.StatusForbidden, code)
		return
	}
	writeJSON(w, http.StatusOK, creation)
}

// enrolAssertBegin starts the assertion a token minted while a passkey exists needs: the
// code, then a challenge an already-enrolled passkey must sign.
func (s *Server) enrolAssertBegin(w http.ResponseWriter, r *http.Request) {
	var in enrolBeginIn
	if !readJSON(w, r, &in) {
		return
	}
	if !s.allow() {
		refuse(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	th, err := TokenHash(in.Token)
	if err != nil {
		refuse(w, http.StatusForbidden, "token_invalid")
		return
	}
	ctx := r.Context()
	nonce, err := NewNonce()
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	code, err := s.DB.EnrolAssertBegin(ctx, th, CodeHash(in.Code), nonce)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	if code != "ok" {
		slog.Info("enrolment refused", "code", code)
		refuse(w, http.StatusForbidden, code)
		return
	}
	creds, err := s.DB.PasskeyActive(ctx)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	ch, err := EnrolChallenge(th, nonce)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	opts, err := s.RP.BeginAssert(creds, ch)
	if err != nil {
		refuse(w, http.StatusForbidden, CodeNoPasskey)
		return
	}
	writeJSON(w, http.StatusOK, opts)
}

func (s *Server) enrolAssertFinish(w http.ResponseWriter, r *http.Request) {
	var in enrolAssertFinishIn
	if !readJSON(w, r, &in) {
		return
	}
	if !s.allow() {
		refuse(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	th, err := TokenHash(in.Token)
	if err != nil {
		refuse(w, http.StatusForbidden, "token_invalid")
		return
	}
	ctx := r.Context()
	code, nonce, err := s.DB.EnrolAssertSession(ctx, th)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	if code != "ok" {
		refuse(w, http.StatusForbidden, code)
		return
	}
	creds, err := s.DB.PasskeyActive(ctx)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	ch, err := EnrolChallenge(th, nonce)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	ver, err := s.RP.FinishAssert(creds, ch, in.Assertion, s.now().Add(5*time.Minute))
	if err != nil {
		if errors.Is(err, ErrSignCount) {
			slog.Error(SignCountAlert, "step", "enrol_assert")
		}
		refuse(w, http.StatusForbidden, CodeBadAssertion)
		return
	}
	code, err = s.DB.EnrolAssertFinish(ctx, th, ver.CredentialID, ver.SignCount)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	if code != "ok" {
		if code == store.ApprovalSignCountBad {
			slog.Error(SignCountAlert, "step", "enrol_assert_sql")
		}
		refuse(w, http.StatusForbidden, code)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) enrolFinish(w http.ResponseWriter, r *http.Request) {
	var in enrolFinishIn
	if !readJSON(w, r, &in) {
		return
	}
	if !s.allow() {
		refuse(w, http.StatusTooManyRequests, "rate_limited")
		return
	}
	th, err := TokenHash(in.Token)
	if err != nil {
		refuse(w, http.StatusForbidden, "token_invalid")
		return
	}
	ctx := r.Context()
	code, session, err := s.DB.EnrolSession(ctx, th)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	if code != "ok" {
		refuse(w, http.StatusForbidden, code)
		return
	}
	existing, err := s.DB.PasskeyActive(ctx)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	credJSON, id, sc, err := s.RP.FinishEnrol(existing, session, in.Credential)
	if err != nil {
		slog.Info("enrolment refused", "code", "registration_rejected")
		refuse(w, http.StatusForbidden, "registration_rejected")
		return
	}
	label := ""
	if labelRe.MatchString(in.Label) {
		label = in.Label
	}
	code, remaining, err := s.DB.EnrolFinish(ctx, th, id, credJSON, sc, label)
	if err != nil {
		refuse(w, http.StatusServiceUnavailable, CodeUnavailable)
		return
	}
	if code != "ok" {
		refuse(w, http.StatusForbidden, code)
		return
	}
	slog.Info("enrolment finished", "remaining", remaining)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "remaining": remaining})
}
