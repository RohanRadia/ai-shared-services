package fit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

func TestR90_DispatcherStoreUsesOpenReadyAndMailEHLOHasANICFallback(t *testing.T) {
	mail := read(t, "cmd/context/worker_mail.go")
	mustContain(t, "acquireDispatchStores", mail, "store.OpenReady(ctx, dsn, store1, cfg.DBReadyWait)")
	after, _, _ := strings.Cut(mail, "func acquireDispatchStores")
	dispOpen, _, _ := strings.Cut(after, "worker.RoleProcessor")
	if strings.Contains(dispOpen, "openStoreAt(") {
		t.Fatal("dispatcher pool still opened with openStoreAt / migrations.Ensure")
	}
	mustContain(t, "worker_mail.go EHLO fallback", mail, "(worker.SMTPEhloGate{}).Literal(ctx)")
	mustContain(t, "worker_wadispatch.go logs the store error", read(t, "cmd/context/worker_wadispatch.go"),
		`slog.Info("whatsapp dispatcher not started", "reason", reason, "err", err)`)

	rawMail, err := os.ReadFile(filepath.Join(root(t), "cmd/context/worker_mail.go"))
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, "worker_mail.go comment", string(rawMail), "context_dispatcher has no SELECT on", "schema_migrations")
	rawStore, err := os.ReadFile(filepath.Join(root(t), "internal/store/store.go"))
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, "OpenReady comment names context_dispatcher", string(rawStore), "context_dispatcher")
	if regexp.MustCompile(`GRANT SELECT ON schema_migrations TO[^
]*context_dispatcher`).FindString(read(t, "migrations/002_roles.sql")) != "" {
		t.Fatal("do not widen schema_migrations to context_dispatcher; OpenReady is the fix")
	}
}
