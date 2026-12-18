package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/example-org/ai-context-layer/internal/gcpsecret"
	"github.com/example-org/ai-context-layer/internal/ingest"
)

// fakeSecrets swaps the process cache for one backed by values and records
// every read.
func fakeSecrets(t *testing.T, values map[string]string) *[]string {
	t.Helper()
	var reads []string
	old := gcpsecret.Default
	gcpsecret.Default = gcpsecret.NewCache(func(_ context.Context, name string) ([]byte, error) {
		reads = append(reads, name)
		v, ok := values[name]
		if !ok {
			return nil, fmt.Errorf("secret manager status 404")
		}
		return []byte(v), nil
	})
	t.Cleanup(func() { gcpsecret.Default = old })
	return &reads
}

func TestResolveDSNFromSecretManagerMode(t *testing.T) {
	reads := fakeSecrets(t, map[string]string{
		"database-url-writer": "postgres://context_writer:pw@10.90.0.3:5432/context?sslmode=require\n",
	})
	t.Setenv(SecretsEnv, SecretsFromManager)
	for i := 0; i < 3; i++ { // supervisor restarts must not re-read
		if _, err := ResolveDSN(context.Background(), RoleWriter); err != nil {
			t.Fatal(err)
		}
	}
	if len(*reads) != 1 || (*reads)[0] != "database-url-writer" {
		t.Fatalf("reads = %v, want one read of database-url-writer", *reads)
	}
}

func TestRefreshDSNIsRateLimitedAndOnlyForManagedSecrets(t *testing.T) {
	reads := fakeSecrets(t, map[string]string{
		"database-url-writer": "postgres://context_writer:pw@h:5432/context",
	})
	t.Setenv(SecretsEnv, SecretsFromManager)
	if _, err := ResolveDSN(context.Background(), RoleWriter); err != nil {
		t.Fatal(err)
	}
	RefreshDSN(context.Background(), RoleWriter) // inside 15 minutes: no read
	RefreshDSN(context.Background(), RoleWriter)
	if len(*reads) != 1 {
		t.Fatalf("reads = %v, a refresh inside 15 minutes must not read again", *reads)
	}
	// A DSN given directly is never refreshed from Secret Manager.
	t.Setenv("DATABASE_URL_WRITER", "postgres://context_writer:pw@h:5432/context")
	RefreshDSN(context.Background(), RoleWriter)
	if len(*reads) != 1 {
		t.Fatalf("reads = %v", *reads)
	}
}

func TestIsAuthFailure(t *testing.T) {
	if !IsAuthFailure(fmt.Errorf("open: %w", &pgconn.PgError{Code: "28P01"})) {
		t.Fatal("28P01 is an auth failure")
	}
	if IsAuthFailure(&pgconn.PgError{Code: "53300"}) || IsAuthFailure(errors.New("connection refused")) {
		t.Fatal("only login failures justify a re-read")
	}
}

func TestICloudCredentials(t *testing.T) {
	t.Setenv(SecretsEnv, SecretsFromManager)

	fakeSecrets(t, map[string]string{"icloud-username": "REPLACE_ME", "icloud-app-password": "unused"})
	if _, _, err := ICloudCredentials(context.Background()); !errors.Is(err, ingest.ErrNotConfigured) {
		t.Fatalf("placeholders: err = %v, want ErrNotConfigured", err)
	}

	fakeSecrets(t, map[string]string{"icloud-username": "me@example.com\n", "icloud-app-password": "abcd-efgh\n"})
	u, p, err := ICloudCredentials(context.Background())
	if err != nil || u != "me@example.com" || p != "abcd-efgh" {
		t.Fatalf("got %q %q %v", u, p, err)
	}

	// A failing read never echoes anything from the secret.
	fakeSecrets(t, nil)
	_, _, err = ICloudCredentials(context.Background())
	if err == nil || strings.Contains(err.Error(), "abcd") {
		t.Fatalf("err = %v", err)
	}
}

func TestICloudCredentialsNeedExplicitMode(t *testing.T) {
	t.Setenv(SecretsEnv, "")
	if _, _, err := ICloudCredentials(context.Background()); err == nil {
		t.Fatal("must not read secrets unless the mode is set")
	}
}

// SA-402: the processor role resolves its own secret and its own database
// user. A writer URL is refused for it; nothing falls back to the writer.
func TestResolveDSNProcessorUsesProcessorSecret(t *testing.T) {
	reads := fakeSecrets(t, map[string]string{
		"database-url-writer":    "postgres://context_writer:pw@10.90.0.3:5432/context?sslmode=require",
		"database-url-processor": "postgres://context_processor:pw@10.90.0.3:5432/context?sslmode=require",
	})
	t.Setenv(SecretsEnv, SecretsFromManager)
	dsn, err := ResolveDSN(context.Background(), RoleProcessor)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(dsn, "context_processor:") {
		t.Fatal("processor role did not resolve the processor URL")
	}
	if len(*reads) != 1 || (*reads)[0] != "database-url-processor" || SecretName(RoleProcessor) != "database-url-processor" {
		t.Fatalf("reads = %v, want one read of database-url-processor", *reads)
	}
}

func TestResolveDSNProcessorRefusesWriterURL(t *testing.T) {
	fakeSecrets(t, map[string]string{
		"database-url-processor": "postgres://context_writer:pw@10.90.0.3:5432/context?sslmode=require",
	})
	t.Setenv(SecretsEnv, SecretsFromManager)
	if _, err := ResolveDSN(context.Background(), RoleProcessor); err == nil {
		t.Fatal("processor role accepted a writer URL")
	}
}

// VL-01: the notes role maps to its own secret and database login. No worker
// pool uses it until VL-02.
func TestNotesRoleNameAndUser(t *testing.T) {
	if RoleNotes != "notes" {
		t.Fatalf("RoleNotes = %q", RoleNotes)
	}
	if got := SecretName(RoleNotes); got != "database-url-notes" {
		t.Fatalf("SecretName = %q", got)
	}
	if got := roleUser[RoleNotes]; got != "context_notes" {
		t.Fatalf("expected login role = %q", got)
	}
	if err := CheckRoleUser("postgres://context_notes:x@h/db", roleUser[RoleNotes]); err != nil {
		t.Fatalf("notes url: %v", err)
	}
	if err := CheckRoleUser("postgres://context_writer:x@h/db", roleUser[RoleNotes]); err == nil {
		t.Fatal("writer url accepted as notes")
	}
}
