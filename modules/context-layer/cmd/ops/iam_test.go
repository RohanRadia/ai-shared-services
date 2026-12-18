package main

import (
	"strings"
	"testing"
)

// Round 69: ParseConfig without a host picked the Unix socket default (no TLS), and
// overwriting Host afterwards left TLSConfig nil, so the IAM login went out unencrypted
// and pg_hba refused it. These env vars are cleared so the old code would reproduce.
func clearPGEnv(t *testing.T) {
	for _, k := range []string{"PGHOST", "PGPORT", "PGSSLMODE", "PGDATABASE", "PGUSER", "PGSERVICE", "PGSERVICEFILE", "PGSSLROOTCERT", "PGSSLCERT", "PGSSLKEY", "PGCONNECT_TIMEOUT"} {
		t.Setenv(k, "")
	}
}

func iamEnv(host, name, user string) func(string) string {
	m := map[string]string{"OPS_DB_HOST": host, "OPS_DB_NAME": name, "OPS_DB_IAM_USER": user}
	return func(k string) string { return m[k] }
}

func TestIAMPoolConfigUsesTLSOverTCP(t *testing.T) {
	clearPGEnv(t)
	cases := []struct {
		role Role
		user string
	}{
		{RoleRGate, "context-ops-r-gate@example-project.iam"},
		{RoleOps, "context-ops-notice-selftest@example-project.iam"},
	}
	for _, c := range cases {
		cfg, err := iamPoolConfig(iamEnv("10.90.0.3", "context", c.user), c.role)
		if err != nil {
			t.Fatalf("%s: %v", c.user, err)
		}
		cc := cfg.ConnConfig
		if cc.Host != "10.90.0.3" || strings.HasPrefix(cc.Host, "/") {
			t.Errorf("host = %q, want the TCP address", cc.Host)
		}
		if cc.Port != 5432 || cc.Database != "context" || cc.User != c.user {
			t.Errorf("port/db/user = %d/%q/%q", cc.Port, cc.Database, cc.User)
		}
		if cc.TLSConfig == nil {
			t.Fatal("TLSConfig is nil: the IAM login would be sent in the clear")
		}
		for i, fb := range cc.Fallbacks {
			if fb.TLSConfig == nil {
				t.Errorf("fallback %d has no TLS", i)
			}
		}
		if cc.Password != "" {
			t.Error("password must come from BeforeConnect, not the DSN")
		}
		if cfg.BeforeConnect == nil {
			t.Error("BeforeConnect (IAM token as password) is not set")
		}
	}
}

func TestIAMPoolConfigRefusals(t *testing.T) {
	clearPGEnv(t)
	good := "context-ops-r-gate@example-project.iam"
	for _, e := range []struct{ host, name, user string }{
		{"", "context", good},
		{"/var/run/postgresql", "context", good},
		{"8.8.8.8", "context", good},
		{"10.90.0.3", "context sslmode=disable", good},
		{"10.90.0.3", "context", good + " sslmode=disable"},
		{"10.90.0.3", "context", "context-ops-notice-selftest@example-project.iam"},
	} {
		if _, err := iamPoolConfig(iamEnv(e.host, e.name, e.user), RoleRGate); err == nil {
			t.Errorf("accepted host=%q name=%q user=%q", e.host, e.name, e.user)
		}
	}
}
