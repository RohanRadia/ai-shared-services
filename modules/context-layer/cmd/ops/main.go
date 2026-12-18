// Command ops is the one-shot operations binary of ADR-0016 (ATL-4, option D). It ships in
// the same image as `context` (at /ops) and is run only as one of two Cloud Run jobs, each
// with its own service account, its own Cloud SQL IAM database user and its own egress:
//
//	ops r-gate-set        open the Option R method gate  (job context-ops-r-gate)
//	ops r-gate-close      close it (rollback)            (job context-ops-r-gate, args changed by a reviewed plan)
//	ops notice-selftest   submit ONE self-test notice     (job context-ops-notice-selftest)
//
// It takes no flags and no further arguments, and never reads stdin. Every input is a
// reviewed environment literal from Terraform:
//
//	OPS_DB_HOST, OPS_DB_NAME, OPS_DB_IAM_USER   the Cloud SQL private IP, database and the
//	                                            job's own IAM user (the password is the job
//	                                            service account's OAuth token, in memory only)
//	OPS_R_GATE_VERIFIED_BY, OPS_R_GATE_ACTOR    r-gate-set only (owner approval reference and a
//	                                            stable actor code)
//	APPROVAL_NOTICE_TO, APPROVAL_NOTICE_FROM,   notice-selftest only, the same reviewed values
//	APPROVAL_NOTICE_SMTP_USERNAME,              as the approval service; To must match
//	APPROVAL_NOTICE_SMTP_PASSWORD               noticeto.Allowed(), From must equal the SMTP
//	                                            username; the password is the dedicated
//	                                            approval-notice-smtp-password secret
//	SMTP_EHLO                                   notice-selftest only: the RFC 5321 IPv4 address
//	                                            literal of the reserved Direct VPC NAT IP
//	                                            ("[x.x.x.x]", local.smtp_ehlo); anything else
//	                                            fails closed before any database or SMTP call
//
// There is no database URL, no owner credential and no flag that names a recipient. The
// r-gate path connects only as context_r_gate (or its IAM member) and the self-test only as
// context_ops (or its IAM member); each refuses any other session user, context_owner
// included. The ready check is SELECT 1 (store.OpenReady*): neither role can read
// schema_migrations, and neither is granted it.
//
// The self-test does not touch outbox.send_notices, drafts, claims, approvals, the class A
// gate or notice_unsent. Its only database surface is outbox_notice_selftest_begin/finish,
// which allow one attempt ever (plus a privileged, flag-gated reopen: migrations 042, 043).
// It logs no recipient, sender, subject or body.
//
// An SMTP 250 at the end of DATA means Apple accepted the submission, not that the notice
// reached an inbox: a later bounce (round 74: 550 5.7.1 [CS101]) arrives as a separate
// message. The outcome is therefore recorded as unconfirmed / smtp_accepted, never "sent".
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/example-org/ai-context-layer/internal/gcpsecret"
	"github.com/example-org/ai-context-layer/internal/mailcompose"
	"github.com/example-org/ai-context-layer/internal/noticeto"
	"github.com/example-org/ai-context-layer/internal/smtpsend"
	"github.com/example-org/ai-context-layer/internal/store"
)

// Role is the database identity a subcommand may run as.
type Role int

const (
	// RoleRGate is context_r_gate: EXECUTE on outbox_r_gate_set / _get only.
	RoleRGate Role = iota
	// RoleOps is context_ops: EXECUTE on outbox_notice_selftest_begin / _finish only.
	RoleOps
)

var (
	rGateUserRe = regexp.MustCompile(`^(context_r_gate|context-ops-r-gate@[a-z][a-z0-9-]{4,28}[a-z0-9]\.iam)$`)
	opsUserRe   = regexp.MustCompile(`^(context_ops|context-ops-notice-selftest@[a-z][a-z0-9-]{4,28}[a-z0-9]\.iam)$`)
	actorRe     = regexp.MustCompile(`^[a-z0-9_.:-]{1,64}$`)
	dbNameRe    = regexp.MustCompile(`^[a-z_][a-z0-9_]{0,62}$`)
)

func (r Role) userRe() *regexp.Regexp {
	if r == RoleRGate {
		return rGateUserRe
	}
	return opsUserRe
}

// SelftestActor is the audit actor of the self-test (a code, never an address).
const SelftestActor = "ops_notice_selftest"

// Deps is the seam the commands are tested through.
type Deps struct {
	Getenv func(string) string
	// Open connects as the given role. Production builds a Cloud SQL IAM login from the
	// OPS_DB_* literals; tests pass a local role URL.
	Open func(ctx context.Context, role Role) (*store.Store, error)
	// Send is the single SMTP submission call (smtpsend.Send in production).
	Send func(ctx context.Context, cfg smtpsend.Config, creds smtpsend.Creds, from string, rcpts []string, raw []byte) error
	SMTP smtpsend.Config
	Out  io.Writer
	Now  func() time.Time
}

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, nil)))
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	d := Deps{Getenv: os.Getenv, Send: smtpsend.Send, Out: os.Stdout, Now: time.Now,
		SMTP: smtpsend.Config{Host: smtpsend.DefaultHost, Port: smtpsend.DefaultPort}}
	d.Open = func(ctx context.Context, role Role) (*store.Store, error) { return openIAM(ctx, d.Getenv, role) }
	if err := Run(ctx, os.Args[1:], d); err != nil {
		// err is a fixed code or a wrapped database error code, never an address or text.
		slog.Error("ops failed", "err", err.Error())
		os.Exit(1)
	}
}

// Run dispatches exactly one subcommand with no further arguments.
func Run(ctx context.Context, args []string, d Deps) error {
	if len(args) != 1 {
		return errors.New("usage: ops r-gate-set | r-gate-close | notice-selftest (no flags or arguments)")
	}
	if strings.TrimSpace(d.Getenv("DATABASE_URL_OWNER")) != "" || strings.TrimSpace(d.Getenv("DATABASE_URL_OWNER_FILE")) != "" {
		return errors.New("ops: the owner credential is never used here")
	}
	switch args[0] {
	case "r-gate-set":
		return rGate(ctx, d, true)
	case "r-gate-close":
		return rGate(ctx, d, false)
	case "notice-selftest":
		return noticeSelftest(ctx, d)
	default:
		return errors.New("ops: unknown subcommand")
	}
}

// openAs opens the role and checks the session user before anything else runs.
func openAs(ctx context.Context, d Deps, role Role) (*store.Store, error) {
	st, err := d.Open(ctx, role)
	if err != nil {
		return nil, err
	}
	var who string
	if err := st.Pool.QueryRow(ctx, `SELECT session_user`).Scan(&who); err != nil || !role.userRe().MatchString(who) {
		st.Close()
		return nil, errors.New("ops: wrong database role for this subcommand")
	}
	return st, nil
}

// openIAM builds the Cloud SQL IAM login: private IP, TLS (sslmode=require), the job's own
// IAM user, the service-account token as the password (fetched per connection, never logged).
func openIAM(ctx context.Context, getenv func(string) string, role Role) (*store.Store, error) {
	cfg, err := iamPoolConfig(getenv, role)
	if err != nil {
		return nil, err
	}
	return store.OpenReadyConfig(ctx, cfg, store.JobMaxConns, 2*time.Minute)
}

// iamPoolConfig validates the OPS_DB_* literals and parses one DSN that carries the host,
// port, database, user and sslmode together. pgx derives TLSConfig (and Fallbacks) from
// the host at parse time: parsing without a host picks the Unix socket default, which has
// no TLS, and overwriting Host afterwards leaves TLSConfig nil (round 69: pg_hba rejected
// "no encryption"). The instance is ENCRYPTED_ONLY and IAM login needs TLS, so a config
// without TLS on every attempt is refused here, before any connection.
//
// sslmode=require, not verify-ca: the Cloud SQL server CA is not available to the job
// without a new secret, IAM grant or the Cloud SQL connector, and verify-full cannot match
// the private IP (the certificate names the instance connection name).
func iamPoolConfig(getenv func(string) string, role Role) (*pgxpool.Config, error) {
	host := strings.TrimSpace(getenv("OPS_DB_HOST"))
	name := strings.TrimSpace(getenv("OPS_DB_NAME"))
	user := strings.TrimSpace(getenv("OPS_DB_IAM_USER"))
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsPrivate() {
		return nil, errors.New("ops: OPS_DB_HOST must be the private Cloud SQL address")
	}
	if !dbNameRe.MatchString(name) {
		return nil, errors.New("ops: OPS_DB_NAME is invalid")
	}
	if !role.userRe().MatchString(user) || !strings.HasSuffix(user, ".iam") {
		return nil, errors.New("ops: OPS_DB_IAM_USER is not this job's IAM user")
	}
	dsn := fmt.Sprintf("host=%s port=5432 dbname=%s user=%s sslmode=require connect_timeout=10",
		dsnQuote(ip.String()), dsnQuote(name), dsnQuote(user))
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		return nil, errors.New("ops db config: invalid connection settings")
	}
	cc := cfg.ConnConfig
	if cc.Host != ip.String() || cc.Port != 5432 || cc.TLSConfig == nil {
		return nil, errors.New("ops db config: TLS to the private address is not configured")
	}
	for _, fb := range cc.Fallbacks {
		if fb.TLSConfig == nil {
			return nil, errors.New("ops db config: a fallback without TLS is not allowed")
		}
	}
	cfg.BeforeConnect = func(ctx context.Context, cc *pgx.ConnConfig) error {
		tok, err := gcpsecret.AccessToken(ctx)
		if err != nil {
			return fmt.Errorf("iam login token: %w", err)
		}
		cc.Password = tok
		return nil
	}
	return cfg, nil
}

// dsnQuote single-quotes a keyword/value DSN value (the inputs are already validated).
func dsnQuote(v string) string {
	return "'" + strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace(v) + "'"
}

// rGate opens (or closes) the Option R method gate and prints only enabled, verified_by,
// changed_by and changed_at.
func rGate(ctx context.Context, d Deps, open bool) error {
	actor := strings.TrimSpace(d.Getenv("OPS_R_GATE_ACTOR"))
	if !actorRe.MatchString(actor) {
		return errors.New("ops: OPS_R_GATE_ACTOR is missing or invalid")
	}
	var vb string
	if open {
		vb = strings.TrimSpace(d.Getenv("OPS_R_GATE_VERIFIED_BY"))
		if n := len([]rune(vb)); n < 3 || n > 200 || strings.ContainsAny(vb, "\r\n") {
			return errors.New("ops: OPS_R_GATE_VERIFIED_BY must be 3-200 characters with no newlines")
		}
	}
	st, err := openAs(ctx, d, RoleRGate)
	if err != nil {
		return err
	}
	defer st.Close()
	changed, err := st.RGateSet(ctx, open, vb, actor)
	if err != nil {
		return err
	}
	g, err := st.RGateStatusGet(ctx)
	if err != nil {
		return err
	}
	if g.Enabled != open {
		return errors.New("ops: r gate state did not change as requested")
	}
	slog.Info("ops.r_gate", "open", open, "changed", changed)
	return json.NewEncoder(d.Out).Encode(struct {
		Enabled    bool   `json:"enabled"`
		VerifiedBy string `json:"verified_by"`
		ChangedBy  string `json:"changed_by"`
		ChangedAt  string `json:"changed_at"`
	}{g.Enabled, g.VerifiedBy, g.ChangedBy, g.ChangedAt})
}

// selftestConfig is read from the environment only. To must be exactly the allowlisted notice
// address (noticeto.Allowed()). From and the SMTP user must be one bare lower-case address
// and equal each other (the submission login); they are not required to equal
// To. Anything else, or a missing password, fails closed before any database or network call.
type selftestConfig struct {
	To, From string
	Creds    smtpsend.Creds
	// EHLO is SMTP_EHLO, validated by smtpsend.EHLOFromEnv (an IPv4 address literal).
	EHLO string
}

func loadSelftest(getenv func(string) string) (selftestConfig, error) {
	raw := getenv("APPROVAL_NOTICE_TO")
	if strings.TrimSpace(raw) == "" {
		return selftestConfig{}, errors.New("ops: APPROVAL_NOTICE_TO is missing")
	}
	// Exact match only: nothing is trimmed, case-folded or parsed out of a list or a display name.
	if noticeto.Check(raw) != nil {
		return selftestConfig{}, errors.New("ops: APPROVAL_NOTICE_TO is not the allowlisted notice address")
	}
	to := noticeto.Allowed()
	rawFrom := getenv("APPROVAL_NOTICE_FROM")
	from, err := mailcompose.NormalizeAddress(rawFrom)
	if err != nil || strings.TrimSpace(rawFrom) != from {
		return selftestConfig{}, errors.New("ops: APPROVAL_NOTICE_FROM is not one bare lower-case address")
	}
	rawUser := getenv("APPROVAL_NOTICE_SMTP_USERNAME")
	user, err := mailcompose.NormalizeAddress(rawUser)
	if err != nil || strings.TrimSpace(rawUser) != user || user != from {
		return selftestConfig{}, errors.New("ops: APPROVAL_NOTICE_SMTP_USERNAME must equal APPROVAL_NOTICE_FROM")
	}
	pw := getenv("APPROVAL_NOTICE_SMTP_PASSWORD")
	if strings.TrimSpace(pw) == "" {
		return selftestConfig{}, errors.New("ops: the notice SMTP password is missing")
	}
	ehlo, err := smtpsend.EHLOFromEnv(getenv)
	if err != nil {
		return selftestConfig{}, errors.New("ops: SMTP_EHLO must be an IPv4 address literal such as [203.0.113.10]")
	}
	return selftestConfig{To: to, From: from, Creds: smtpsend.Creds{Username: user, Password: pw}, EHLO: ehlo}, nil
}

// SelftestSubject is the fixed subject; the body is fixed too. Neither carries any draft data.
// Round 75 (CS101 bounce): no "[TEST]" tag, no X-Context-Test header, no leading TEST in the
// body and a display name on From. Round 76 (SA-RPT-83): EHLO is the SMTP_EHLO address literal
// of the NAT source IPv4, never a host name (no Cloud Run, Apple or invented name).
const SelftestSubject = "Context layer approval notice self-test"

// SelftestResult and SelftestCode record an SMTP 250 at the end of DATA: accepted for
// submission, delivery unconfirmed (a bounce can still follow).
const (
	SelftestResult = "unconfirmed"
	SelftestCode   = "smtp_accepted"
)

func renderSelftest(c selftestConfig, now time.Time) ([]byte, error) {
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return nil, err
	}
	domain := c.From[strings.LastIndex(c.From, "@")+1:]
	var b strings.Builder
	h := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	from, err := smtpsend.FromHeader(c.From)
	if err != nil {
		return nil, err
	}
	h("From", from)
	h("To", c.To)
	h("Subject", SelftestSubject)
	h("Date", now.UTC().Format(time.RFC1123Z))
	h("Message-ID", "<selftest-"+hex.EncodeToString(rnd[:])+"@"+domain+">")
	h("MIME-Version", "1.0")
	h("Content-Type", "text/plain; charset=us-ascii")
	h("Content-Transfer-Encoding", "7bit")
	b.WriteString("\r\n")
	b.WriteString(strings.ReplaceAll(selftestBody, "\n", "\r\n"))
	raw := []byte(b.String())
	if err := smtpsend.RefuseCustomHeaders(raw); err != nil {
		return nil, err
	}
	return raw, nil
}

// selftestBody is the fixed body (LF here, CRLF on the wire): plain prose, us-ascii, no URLs.
const selftestBody = `This is a one-time self-test of the Context layer approval notice path.

No message was sent as you. No draft, approval or claim exists for this test,
and the class A gate was not touched. You do not need to do anything.

A real notice arrives only after a card-tap (Option R) send. This test cannot
be unsent, and the self-test job will not send another.
`

// noticeSelftest makes at most one SMTP attempt per allowed claim, to APPROVAL_NOTICE_TO only
// (RCPT TO is the allowlisted To; MAIL FROM and AUTH stay the From / SMTP user).
func noticeSelftest(ctx context.Context, d Deps) error {
	c, err := loadSelftest(d.Getenv)
	if err != nil {
		return err
	}
	st, err := openAs(ctx, d, RoleOps)
	if err != nil {
		return err
	}
	defer st.Close()
	raw, err := renderSelftest(c, d.Now())
	if err != nil {
		return errors.New("ops: render")
	}
	ok, state, err := st.NoticeSelftestBegin(ctx, SelftestActor)
	if err != nil {
		return err
	}
	if !ok {
		slog.Info("notice_selftest_skipped", "state", state)
		return json.NewEncoder(d.Out).Encode(map[string]any{"sent": false, "reason": "already_attempted", "state": state})
	}
	result, code := SelftestResult, SelftestCode
	scfg := d.SMTP
	scfg.EHLO = c.EHLO
	if err := d.Send(ctx, scfg, c.Creds, c.From, []string{c.To}, raw); err != nil {
		var se *smtpsend.Error
		result, code = "unknown", "send_failed"
		if errors.As(err, &se) {
			code = se.Kind
			if se.Definite {
				result = "failed"
			}
		}
	}
	// A background context: the outcome must be recorded even if the job is being stopped.
	fctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if _, ferr := st.NoticeSelftestFinish(fctx, SelftestActor, result, code); ferr != nil {
		slog.Error("notice_selftest_unrecorded", "result", result, "code", code)
		return ferr
	}
	if result != SelftestResult {
		slog.Error("notice_selftest_failed", "result", result, "code", code)
		return fmt.Errorf("ops: notice self-test %s (%s)", result, code)
	}
	// Accepted for submission only. Delivery is unconfirmed: check the inbox for the notice or
	// a Mail Delivery System bounce.
	slog.Info("notice_selftest_unconfirmed", "result", result, "code", code)
	return json.NewEncoder(d.Out).Encode(map[string]any{"submitted": true, "delivery": "unconfirmed", "result": result, "code": code})
}
