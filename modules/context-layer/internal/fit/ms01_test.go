package fit

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// MS-01 (outbox and send_audit foundations): static checks over Terraform, the
// migration and the MCP package. The database half is internal/outboxfit.

// AC8 / D7: the send.audit.tip anchor bucket is a custom log bucket with 400-day
// retention that is deliberately NOT locked, a sink routes only the tip line to
// it, and the file adds no IAM, no secret accessor and no metadata key.
func TestMS01TipBucketIsUnlockedFourHundredDayAndGrantsNothing(t *testing.T) {
	src := tfFiles(t)["send_audit_tip.tf"]
	if src == "" {
		t.Fatal("infra/terraform/send_audit_tip.tf missing")
	}
	bucket := norm(block(t, src, `resource "google_logging_project_bucket_config" "send_audit_tip"`))
	mustContain(t, "tip bucket", bucket, `bucket_id = "send-audit-tip"`, "retention_days = 400", "locked = false", "location = var.region", "prevent_destroy = true")
	mustNotContain(t, "tip bucket", bucket, "locked = true")
	sink := norm(block(t, src, `resource "google_logging_project_sink" "send_audit_tip"`))
	mustContain(t, "tip sink", sink, "google_logging_project_bucket_config.send_audit_tip.id", `resource.labels.job_name="housekeeping-retain"`, `jsonPayload.msg="send.audit.tip"`)
	// No Terraform file may ever lock a log bucket.
	for name, body := range tfFiles(t) {
		if regexp.MustCompile(`(?m)^\s*locked\s*=\s*true`).MatchString(body) {
			t.Errorf("%s locks a log bucket (irreversible; D7 chose unlocked)", name)
		}
	}
	live := regexp.MustCompile(`(?m)^[^#\n]*`).FindAllString(src, -1)
	code := strings.Join(live, "\n")
	mustNotContain(t, "send_audit_tip.tf (code, not comments)", code,
		"secretAccessor", "google_secret_manager_secret_iam", "google_project_iam", "_iam_member", "_iam_binding", "metadata", "enable-oslogin")
	// The line the sink matches is the line the code logs.
	hk := read(t, "cmd/context/sendaudit.go")
	mustContain(t, "sendaudit.go", hk, `slog.Info("send.audit.tip"`, "send.audit.chain_broken", "TripChainVerifyFail")
	hkSrc := read(t, "cmd/context/housekeeping.go")
	mustContain(t, "housekeeping.go", hkSrc, "retentionJob(ctx, st, days, time.Now().UTC(), dbTipSource{st})", "sendAuditHousekeeping(ctx, st, tips)", "errors.Join(errs...)")
	// SA-RPT-27 R51-F3: a missing anchor and a broken chain both alert.
	mustContain(t, "send_audit_tip.tf", src, `resource "google_logging_metric" "send_audit_chain_broken"`, `jsonPayload.msg="send.audit.chain_broken"`,
		`jsonPayload.anchored=false`, `resource "google_monitoring_alert_policy" "send_audit_chain_broken"`)
}

// v2.2 section 1: the only secret accessor for the send path is the bridge
// service account. MS-01 creates no secret and no accessor. (MS-03 adds
// icloud-smtp-app-password; internal/fit/ms03_test.go pins that one.)
func TestMS01AddsNoSecretOrAccessor(t *testing.T) {
	for name, body := range tfFiles(t) {
		for _, bad := range []string{"database-url-dispatcher", "grokbot-approver"} {
			// Round 84 adds the dispatcher secret (no version, bridge-only accessor) in
			// secrets.tf; TestR84DispatcherSecretHasNoVersionAndOnlyTheBridgeReadsIt pins it.
			if name == "secrets.tf" && bad == "database-url-dispatcher" {
				continue
			}
			if strings.Contains(body, bad) {
				t.Errorf("%s mentions %s: that belongs to a later brief, not MS-01", name, bad)
			}
		}
	}
	// The outbox kill switch stays a database control row. Round 85 adds the
	// reviewed dispatch metadata keys below; no other context-send / context-dispatch gate.
	vm := tfFiles(t)["vm.tf"]
	allowed := []string{"context-mail-dispatch-enabled", "context-whatsapp-dispatch-enabled", "context-send-from-address"}
	stripped := vm
	for _, k := range allowed {
		stripped = strings.ReplaceAll(stripped, k, "")
	}
	for _, key := range []string{"context-outbox", "context-send", "context-dispatch", "context-email-send", "context-whatsapp-send"} {
		if strings.Contains(stripped, key) {
			t.Errorf("vm.tf adds a metadata gate %q; use the outbox.control row", key)
		}
	}
}

// AC4 / FF-MS-08 registry scan: nothing in the MCP package can enable a channel,
// and there is no bot approver template.
func TestMS01McpHasNoEnablePathAndNoBotApprover(t *testing.T) {
	var hits []string
	err := filepath.Walk(filepath.Join(root(t), "internal/mcp"), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return err
		}
		b, _ := os.ReadFile(path)
		low := strings.ToLower(string(b))
		for _, bad := range []string{"controlenable", "outbox_control_enable", "grokbot-approver", "audit_append", "outbox.items", "send_audit."} {
			if strings.Contains(low, bad) {
				hits = append(hits, filepath.Base(path)+": "+bad)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) > 0 {
		t.Fatalf("internal/mcp must not reach the enable path, raw outbox tables or audit_append: %v", hits)
	}
	// Only the owner CLI (context_owner) calls ControlEnable.
	var callers []string
	_ = filepath.Walk(root(t), func(path string, info os.FileInfo, err error) error {
		if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		if strings.Contains(path, "/.git/") {
			return nil
		}
		b, _ := os.ReadFile(path)
		if strings.Contains(string(b), ".ControlEnable(") {
			rel, _ := filepath.Rel(root(t), path)
			callers = append(callers, rel)
		}
		return nil
	})
	if len(callers) != 1 || callers[0] != "cmd/context/sendaudit.go" {
		t.Fatalf("ControlEnable callers = %v, want only cmd/context/sendaudit.go (the owner CLI)", callers)
	}
	cli := read(t, "cmd/context/sendaudit.go")
	mustContain(t, "owner CLI", cli, "openOwnerStore(ctx)", "requireApproval(", "con.IsTTY()", "confirmEnable(ctx, st, con, *channel)", "auditActor(who)")
	// Only the fail-safe direction may use the retention role; enable and the class A
	// open never do (R53-F2), and say so before any challenge is printed.
	mustContain(t, "owner CLI", cli, `if err == nil {`, `if action == "enable" || action == "open" {`, "needs the owner credential")
	if strings.Count(cli, "openRetentionStore") != 1 || strings.Contains(cli, "RoleRetention") {
		t.Error("the owner CLI may open the retention store only in openControlStore (disable and status)")
	}
	// MS-01 adds no second owner login role: the enable path is context_owner (023).
	mustNotContain(t, "025", read(t, "migrations/025_outbox_send_audit.sql"), "CREATE ROLE context_owner", "context_outbox_login")
	mustNotContain(t, "scopes.go", read(t, "internal/mcp/scopes.go"), "grokbot-approver")
}

// AC5 / AC6 / AC7, static half: migration 025 grants no table privilege, grants
// nothing to PUBLIC, never mentions the dropped columns, seeds the kill switch
// disabled, and every SECURITY DEFINER function pins search_path.
func TestMS01MigrationStaticShape(t *testing.T) {
	sql := read(t, "migrations/025_outbox_send_audit.sql")
	code := regexp.MustCompile(`(?m)^\s*--.*$`).ReplaceAllString(sql, "")
	for _, bad := range []string{"recipient_hash", "recipient_seen"} {
		if regexp.MustCompile(`(?i)create\s+table[^;]*`+bad).MatchString(code) || regexp.MustCompile(`(?i)\b`+bad+`\b\s+(text|bytea|uuid)`).MatchString(code) {
			t.Errorf("025 defines %s", bad)
		}
	}
	if regexp.MustCompile(`(?i)GRANT\s+(ALL|SELECT|INSERT|UPDATE|DELETE|TRUNCATE|REFERENCES|TRIGGER)[^;]*\bON\s+(TABLE|ALL TABLES|outbox\.|send_audit\.)`).MatchString(code) {
		t.Error("025 grants a table privilege")
	}
	if regexp.MustCompile(`(?i)GRANT[^;]*\bTO\s+PUBLIC`).MatchString(code) {
		t.Error("025 grants to PUBLIC")
	}
	if regexp.MustCompile(`(?i)GRANT[^;]*audit_append`).MatchString(code) {
		t.Error("025 grants audit_append")
	}
	mustContain(t, "022", norm(code),
		"enabled boolean NOT NULL DEFAULT false",
		"CREATE ROLE context_outbox_owner NOLOGIN",
		"SET LOCAL ROLE context_outbox_owner",
		"CHECK (approval_path IN ('owner_selfchat', 'owner_token'))",
		"('whatsapp', false, 'default_disabled', 'migration'), ('email', false, 'default_disabled', 'migration')")
	// Every CREATE FUNCTION marked SECURITY DEFINER pins search_path with pg_temp last.
	defs := regexp.MustCompile(`(?is)CREATE FUNCTION\s+([\w.]+)\(.*?\$\$.*?\$\$;`).FindAllString(code, -1)
	n := 0
	for _, d := range defs {
		head := d[:strings.Index(d, "$$")]
		if !strings.Contains(strings.ToUpper(head), "SECURITY DEFINER") {
			continue
		}
		n++
		if !regexp.MustCompile(`SET search_path = pg_catalog, (outbox|send_audit), pg_temp`).MatchString(head) {
			t.Errorf("SECURITY DEFINER function without a pinned search_path:\n%s", head)
		}
	}
	if n < 25 {
		t.Fatalf("found %d SECURITY DEFINER functions; the scan looks broken", n)
	}
	// The post-migrate role assertion covers both new roles.
	mustContain(t, "migrations.go", read(t, "migrations/migrations.go"), "'context_dispatcher'", "'context_outbox_owner'")
}
