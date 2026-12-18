package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/example-org/ai-context-layer/internal/gcpsecret"
	"github.com/example-org/ai-context-layer/internal/ingest"
)

// Database roles the worker may hold. Each goroutine asks for its own role so
// a bug in one cannot use another's grants.
const (
	RoleWriter    = "writer"    // raw_items, checkpoints, source health
	RoleProcessor = "processor" // brief 03
	// RoleNotes is the notes indexer and reconcile role. notes-sync opens this
	// pool only when NOTES_ENABLED=true.
	RoleNotes = "notes"
	// RoleRetention is used by `context purge` and `context retention`, never by
	// a supervised worker task.
	RoleRetention = "retention"
	// RoleOwner is used by the owner-run identity commands (people-confirm,
	// people-unmerge, people-list-unconfirmed) and nothing else. Its URL is
	// database-url-owner, which no runtime service account may read (SA-RPT-26 C5).
	RoleOwner = "owner"
	// RoleDispatcher is the mail dispatcher's role (MS-03). No secret
	// database-url-dispatcher exists yet, so the task cannot start until the
	// owner creates one (RUNBOOK "Enable the mail channel").
	RoleDispatcher = "dispatcher"
)

var roleUser = map[string]string{
	RoleWriter:     "context_writer",
	RoleProcessor:  "context_processor",
	RoleNotes:      "context_notes",
	RoleRetention:  "context_retention",
	RoleOwner:      "context_owner",
	RoleDispatcher: "context_dispatcher",
}

// The default is one unit, UnitAll: `context worker` runs every task in one
// process (user context-worker). UnitWhatsApp and UnitSync are the optional
// split (`--only=`), which is not deployed by default: it waits on measured
// RSS of both halves on an e2-micro.
const (
	UnitAll      = "all"
	UnitWhatsApp = "whatsapp"
	UnitSync     = "sync"
)

// CheckUnitEnv enforces the split when the optional two-unit shape is used.
// The default single unit holds both halves and has no extra check. The whatsapp unit holds
// no iCloud login (not even a configured one in its environment); the sync
// unit has no session disk. No unit takes a password from its environment on
// the VM: credentials come from Secret Manager.
func CheckUnitEnv(unit string, getenv func(string) string) error {
	var bad []string
	switch unit {
	case UnitAll:
		return nil
	case UnitWhatsApp:
		bad = []string{"ICLOUD_USERNAME", "ICLOUD_APP_PASSWORD", "IMAP_USERNAME", "IMAP_PASSWORD", "PLAUD_TOKEN"}
	case UnitSync:
		bad = []string{"WHATSAPP_SESSION_DIR"}
	default:
		return fmt.Errorf("unknown worker unit %q", unit)
	}
	for _, k := range bad {
		if getenv(k) != "" {
			return fmt.Errorf("%s must not be set on the %s unit", k, unit)
		}
	}
	return nil
}

// forbiddenEnv are URLs the worker must never be given.
var forbiddenEnv = []string{"DATABASE_URL_BOOTSTRAP", "DATABASE_URL_MIGRATOR"}

// CheckEnv fails when the process environment carries the postgres bootstrap
// or migrator URL.
func CheckEnv(getenv func(string) string) error {
	for _, k := range forbiddenEnv {
		if getenv(k) != "" {
			return fmt.Errorf("%s must not be set on the worker", k)
		}
	}
	return nil
}

// ResolveDSN returns the database URL for role. Sources, in order:
//
//	DATABASE_URL_<ROLE>         the URL itself (compose, tests)
//	DATABASE_URL_<ROLE>_FILE    a file the service user can read (mode 0600)
//	DATABASE_URL_<ROLE>_SECRET  projects/P/secrets/S (or a bare name S), read
//	                            from Secret Manager
//	WORKER_SECRETS=secretmanager  the secret database-url-<role> in the VM's
//	                            own project, so a unit file carries no
//	                            secret name or value
//
// Secret Manager values come from gcpsecret.Default: held in memory only,
// read once per process, and re-read at most every 15 minutes after an
// authentication failure (see RefreshDSN).
//
// The URL's user must be the role's database user, so the worker cannot be
// pointed at the postgres or migrator login.
func ResolveDSN(ctx context.Context, role string) (string, error) {
	want, ok := roleUser[role]
	if !ok {
		return "", fmt.Errorf("unknown database role %q", role)
	}
	key := "DATABASE_URL_" + strings.ToUpper(role)
	if role == RoleOwner {
		// 50-r2 R2-F2: gcpsecret reads with the metadata-server token, i.e. a
		// service account, and no service account may read database-url-owner.
		// Only the environment or a file (put there by the owner) can supply it.
		if os.Getenv(key+"_SECRET") != "" {
			return "", fmt.Errorf("%s_SECRET is not supported for the owner role: use %s or %s_FILE", key, key, key)
		}
		if os.Getenv(key) == "" && os.Getenv(key+"_FILE") == "" {
			return "", fmt.Errorf("%s or %s_FILE is required", key, key)
		}
	}
	var dsn string
	switch {
	case os.Getenv(key) != "":
		dsn = os.Getenv(key)
	case os.Getenv(key+"_FILE") != "":
		b, err := os.ReadFile(os.Getenv(key + "_FILE"))
		if err != nil {
			return "", fmt.Errorf("read %s_FILE: %w", key, err)
		}
		dsn = string(b)
	case os.Getenv(key+"_SECRET") != "":
		b, err := gcpsecret.Default.Get(ctx, os.Getenv(key+"_SECRET"))
		if err != nil {
			return "", fmt.Errorf("fetch %s: %w", key, err)
		}
		dsn = string(b)
	case os.Getenv(SecretsEnv) == SecretsFromManager:
		b, err := gcpsecret.Default.Get(ctx, SecretName(role))
		if err != nil {
			return "", fmt.Errorf("fetch %s: %w", key, err)
		}
		dsn = string(b)
	default:
		return "", fmt.Errorf("%s, %s_FILE or %s_SECRET is required", key, key, key)
	}
	dsn = strings.TrimSpace(dsn)
	if err := CheckRoleUser(dsn, want); err != nil {
		return "", fmt.Errorf("%s: %w", key, err)
	}
	return dsn, nil
}

// SecretsEnv selects where the worker reads credentials. The only value is
// SecretsFromManager. It is a mode switch, not a secret.
const (
	SecretsEnv         = "WORKER_SECRETS"
	SecretsFromManager = "secretmanager"
)

// SecretName is the Secret Manager name of a role's database URL.
func SecretName(role string) string { return "database-url-" + role }

// IsAuthFailure reports whether err is a database login failure (bad
// password or role), the only error that justifies re-reading a credential.
func IsAuthFailure(err error) bool {
	var pg *pgconn.PgError
	if errors.As(err, &pg) {
		return pg.Code == "28P01" || pg.Code == "28000"
	}
	return false
}

// RefreshDSN re-reads the role's secret after IsAuthFailure, at most once
// per gcpsecret.RefreshInterval. It only applies when the DSN came from
// Secret Manager; for other sources it does nothing. The next ResolveDSN
// returns the refreshed value.
func RefreshDSN(ctx context.Context, role string) {
	key := "DATABASE_URL_" + strings.ToUpper(role)
	name := os.Getenv(key + "_SECRET")
	if name == "" && os.Getenv(SecretsEnv) == SecretsFromManager {
		name = SecretName(role)
	}
	if name == "" || os.Getenv(key) != "" || os.Getenv(key+"_FILE") != "" {
		return
	}
	if _, err := gcpsecret.Default.Refresh(ctx, name); err != nil && !errors.Is(err, gcpsecret.ErrRefreshTooSoon) {
		slog.Warn("credential refresh failed", "role", role, "err", err)
	}
}

// ICloudCredentials returns the iCloud login from Secret Manager, in memory
// only. It returns ingest.ErrNotConfigured while either secret still holds a
// placeholder. Brief 02 registers the IMAP goroutine on the sync unit and
// calls this; the whatsapp unit never does.
func ICloudCredentials(ctx context.Context) (user, password string, err error) {
	if os.Getenv(SecretsEnv) != SecretsFromManager {
		return "", "", errors.New(SecretsEnv + "=" + SecretsFromManager + " is required")
	}
	u, err := gcpsecret.Default.Get(ctx, "icloud-username")
	if err != nil {
		return "", "", fmt.Errorf("fetch icloud username: %w", err)
	}
	p, err := gcpsecret.Default.Get(ctx, "icloud-app-password")
	if err != nil {
		return "", "", fmt.Errorf("fetch icloud password: %w", err)
	}
	user, password = strings.TrimSpace(string(u)), strings.TrimSpace(string(p))
	for _, v := range []string{user, password} {
		switch v {
		case "", "REPLACE_ME", "unused", "changeme":
			return "", "", ingest.ErrNotConfigured
		}
	}
	return user, password, nil
}

// RefreshICloud re-reads both iCloud secrets after an IMAP authentication
// failure, at most once per gcpsecret.RefreshInterval each.
func RefreshICloud(ctx context.Context) {
	for _, n := range []string{"icloud-username", "icloud-app-password"} {
		if _, err := gcpsecret.Default.Refresh(ctx, n); err != nil && !errors.Is(err, gcpsecret.ErrRefreshTooSoon) {
			slog.Warn("credential refresh failed", "secret", n, "err", err)
		}
	}
}

// CheckRoleUser verifies the URL logs in as want. The error never includes
// the URL.
func CheckRoleUser(dsn, want string) error {
	u, err := url.Parse(dsn)
	if err != nil || u.User == nil {
		return errors.New("database url is not a valid postgres URL")
	}
	if got := u.User.Username(); got != want {
		return fmt.Errorf("database user is %q, want %q", got, want)
	}
	return nil
}

// SMTPSecret is the dedicated app-specific password for mail submission (C-06):
// not the IMAP password, and only the bridge VM service account may read it. It
// has no version in Terraform; the owner adds one by hand when enabling mail.
const SMTPSecret = "icloud-smtp-app-password"

// SMTPCredentials returns the SMTP login for the sender address: the full
// address as user, the dedicated password from Secret Manager (memory only).
// A secret with no version, or a placeholder value, is ingest.ErrNotConfigured: the
// dispatcher is inert.
func SMTPCredentials(ctx context.Context, user string) (string, string, error) {
	if os.Getenv(SecretsEnv) != SecretsFromManager {
		return "", "", errors.New(SecretsEnv + "=" + SecretsFromManager + " is required")
	}
	if strings.TrimSpace(user) == "" {
		return "", "", ingest.ErrNotConfigured
	}
	p, err := gcpsecret.Default.Get(ctx, SMTPSecret)
	if err != nil {
		if strings.Contains(err.Error(), "status 404") {
			return "", "", ingest.ErrNotConfigured
		}
		return "", "", fmt.Errorf("fetch smtp password: %w", err)
	}
	pass := strings.TrimSpace(string(p))
	switch pass {
	case "", "REPLACE_ME", "unused", "changeme":
		return "", "", ingest.ErrNotConfigured
	}
	return strings.TrimSpace(user), pass, nil
}

// RefreshSMTP re-reads the SMTP password after a rejected AUTH, at most once per
// gcpsecret.RefreshInterval.
func RefreshSMTP(ctx context.Context) {
	if _, err := gcpsecret.Default.Refresh(ctx, SMTPSecret); err != nil && !errors.Is(err, gcpsecret.ErrRefreshTooSoon) {
		slog.Warn("credential refresh failed", "secret", SMTPSecret, "err", err)
	}
}
