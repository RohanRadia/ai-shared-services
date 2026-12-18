package noticeto

import (
	"strings"
	"testing"
)

func TestCheckAcceptsOnlyTheExactAddress(t *testing.T) {
	t.Setenv(EnvVar, "")
	if err := Check(Address); err != nil {
		t.Fatalf("allowlisted address refused: %v", err)
	}
	for _, bad := range []string{
		"", " ", "owner@example.com", "OWNER-ALERTS@example.com", "owner-alerts@EXAMPLE.COM",
		" owner-alerts@example.com", "owner-alerts@example.com ", "owner-alerts@example.com\n",
		"Owner <owner-alerts@example.com>", "<owner-alerts@example.com>",
		"owner-alerts@example.com,owner@example.com", "owner-alerts@example.com; other@example.invalid",
		"owner-alerts@example.com\r\nBcc: other@example.invalid", "owner-alerts+x@example.com",
		"owner-alerts@example.org", "other@example.invalid",
	} {
		err := Check(bad)
		if err == nil {
			t.Errorf("%q accepted", bad)
			continue
		}
		if strings.Contains(err.Error(), "@") {
			t.Errorf("error quotes the value: %v", err)
		}
	}
}

func TestCheckUsesEnvOverride(t *testing.T) {
	t.Setenv(EnvVar, "alerts@mydomain.example")
	if got := Allowed(); got != "alerts@mydomain.example" {
		t.Fatalf("Allowed() = %q, want env override", got)
	}
	if err := Check("alerts@mydomain.example"); err != nil {
		t.Fatalf("configured env address refused: %v", err)
	}
	if err := Check(Address); err == nil {
		t.Fatal("default address accepted when NOTICE_TO_EMAIL overrides it")
	}
	t.Setenv(EnvVar, "Bad <alerts@mydomain.example>")
	if err := Check("Bad <alerts@mydomain.example>"); err == nil {
		t.Fatal("invalid NOTICE_TO_EMAIL must fail closed")
	}
}
