package store

import (
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Cloud Run URLs are postgres://ROLE:PASS@<private-ip>:5432/context?sslmode=require.
// They must not use a /cloudsql socket host. pgx accepts that form and turns
// sslmode=require into TLS.
func TestPrivateIPURLAcceptedByPgx(t *testing.T) {
	raw := "postgres://context_mcp:secret@10.90.0.3:5432/context?sslmode=require"
	if strings.Contains(raw, "/cloudsql") {
		t.Fatal("url uses the socket path")
	}
	cfg, err := pgxpool.ParseConfig(raw)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConnConfig.Host != "10.90.0.3" || cfg.ConnConfig.Port != 5432 {
		t.Fatalf("host %s port %d", cfg.ConnConfig.Host, cfg.ConnConfig.Port)
	}
	if cfg.ConnConfig.TLSConfig == nil {
		t.Fatal("sslmode=require did not enable TLS")
	}
	if cfg.ConnConfig.Host == "/cloudsql" || strings.Contains(cfg.ConnConfig.Host, "cloudsql") {
		t.Fatalf("host %s", cfg.ConnConfig.Host)
	}
}
