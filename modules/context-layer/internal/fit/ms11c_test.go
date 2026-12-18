package fit

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// MS-11c: the mailbox sync is inert. No unit, compose file, workflow or
// Terraform sets IMAP_MAILBOX_SYNC_ENABLED; the config default is off; only the
// retention role's housekeeping job hard-deletes deleted mail.
func TestMS11cSyncFlagIsSetNowhereButCode(t *testing.T) {
	root := "../.."
	for _, dir := range []string{"infra", ".github", "docker-compose.yml", ".env.example", "scripts"} {
		_ = filepath.Walk(filepath.Join(root, dir), func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() {
				return nil
			}
			b, _ := os.ReadFile(p)
			if strings.Contains(string(b), "IMAP_MAILBOX_SYNC_ENABLED") {
				t.Errorf("%s sets or mentions IMAP_MAILBOX_SYNC_ENABLED; enabling is a later reviewed change", p)
			}
			return nil
		})
	}
	cfg, _ := os.ReadFile(filepath.Join(root, "internal/config/config.go"))
	if !strings.Contains(string(cfg), `getenvBool("IMAP_MAILBOX_SYNC_ENABLED", false)`) {
		t.Error("IMAP_MAILBOX_SYNC_ENABLED must default to false")
	}
}

func TestMS11cOnlyRetentionHousekeepingPurgesDeletedMail(t *testing.T) {
	var hits []string
	_ = filepath.Walk("../..", func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "PurgeDeletedMail(") || strings.Contains(string(b), "SelectorDeletedMail,") {
			hits = append(hits, filepath.ToSlash(p))
		}
		return nil
	})
	for _, h := range hits {
		if !strings.HasSuffix(h, "internal/store/email_sync.go") && !strings.HasSuffix(h, "cmd/context/housekeeping.go") {
			t.Errorf("%s purges deleted mail; only the retention housekeeping job may", h)
		}
	}
}

// Counsel DPIA v3: the legal-hold reads are reachable from no MCP tool and no
// judge or reconcile code.
func TestMS11cLegalHoldReadsAreNotReachableFromMCPOrJudge(t *testing.T) {
	for _, dir := range []string{"../mcp", "../reconcile", "../notes", "../../cmd/context"} {
		_ = filepath.Walk(dir, func(p string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
				return nil
			}
			b, _ := os.ReadFile(p)
			for _, w := range []string{"LegalHoldSearch", "LegalHoldGetDocument"} {
				if strings.Contains(string(b), w) {
					t.Errorf("%s calls %s; only an owner or retention path may reach deleted mail", filepath.ToSlash(p), w)
				}
			}
			return nil
		})
	}
	// The judge never reads the documents table: it works on note chunks only.
	_ = filepath.Walk("../reconcile", func(p string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, _ := os.ReadFile(p)
		if strings.Contains(string(b), "FROM documents") || strings.Contains(string(b), "JOIN documents") {
			t.Errorf("%s reads documents; the judge may read notes only", filepath.ToSlash(p))
		}
		return nil
	})
}
