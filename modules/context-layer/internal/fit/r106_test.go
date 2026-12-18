package fit

import (
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/config"
)

// Security Reviewer 106-r1 §4 AC6 + AC8 + the owner override t312u:
//   - Route A only: no signBlob, serviceAccountTokenCreator, iam.serviceAccounts.*,
//     signed URL, or HMAC key anywhere in Terraform or Go production code.
//   - Only google_service_account.bridge gets a bucket role (prefix-scoped
//     roles/storage.objectViewer on objects/staging/). MCP and context-approval
//     get NO bucket role. No new SA.
//   - Bucket settings: UBLA, PAP enforced, versioning off, 7-day lifecycle delete,
//     force_destroy=false, no allUsers, Google-managed encryption (no CMEK).
//   - No change to network.tf (context-bridge-egress-apple and 587 untouched).
//   - the owner override t312u: attachments_enabled defaults to true in Terraform and
//     Go config (emergency off-switch when set to false).
//   - New VM metadata keys context-attachments-enabled and
//     context-attach-staging-bucket are on BOTH bridge_vm_notice_clause and
//     bridge_vm_pin_add_clause, never in ignore_changes or startup script.
//   - Single-use live test hook ms08c_test* defaults false/empty, lives ONLY on
//     google_cloud_run_v2_job.migrate, and adds no VM metadata key.
func TestR106SentinelAC6(t *testing.T) {
	tfs := tfFiles(t)
	att := tfs["attachments.tf"]
	if att == "" {
		t.Fatal("infra/terraform/attachments.tf missing")
	}

	// Bucket configuration (S-AC8).
	bkt := block(t, att, `resource "google_storage_bucket" "attach_staging"`)
	mustContain(t, "attach_staging bucket", bkt,
		"count                       = var.attachments_enabled ? 1 : 0",
		`name                        = "${var.project_id}-context-attach-staging"`,
		"location                    = var.region",
		"uniform_bucket_level_access = true",
		`public_access_prevention    = "enforced"`,
		"force_destroy               = false",
		"enabled = false",
		"age = 7",
		`type = "Delete"`,
	)
	mustNotContain(t, "attach_staging bucket", bkt, "allUsers", "allAuthenticatedUsers", "default_kms_key_name", "encryption")

	// Prefix-scoped IAM for bridge SA ONLY (S-IAM, S-AC6).
	iamBlk := block(t, att, `resource "google_storage_bucket_iam_member" "bridge_attach_staging_reader"`)
	mustContain(t, "bridge_attach_staging_reader", iamBlk,
		"count  = var.attachments_enabled ? 1 : 0",
		"bucket = google_storage_bucket.attach_staging[0].name",
		`role   = "roles/storage.objectViewer"`,
		`member = "serviceAccount:${google_service_account.bridge.email}"`,
		"condition {",
		`resource.name.startsWith(\"projects/_/buckets/${google_storage_bucket.attach_staging[0].name}/objects/staging/\")`,
	)
	// Exactly one IAM resource in attachments.tf; no write/delete/admin/signed-url/other SA.
	if n := strings.Count(att, "_iam_"); n != 1 {
		t.Errorf("attachments.tf has %d _iam_ resources, want exactly 1", n)
	}
	mustNotContain(t, "attachments.tf", att,
		"google_service_account.mcp", "google_service_account.approval",
		"google_service_account.migrator", "google_service_account.housekeeping",
		"objectCreator", "objectAdmin", "storage.admin",
		"signBlob", "serviceAccountTokenCreator", "google_storage_hmac_key",
		"google_service_account\" ",
	)

	// No signBlob, signed URL, or HMAC anywhere in TF; no serviceAccountTokenCreator on
	// attachments/MCP/bridge/approval/run/iam (existing billing/scheduler/budget OIDC
	// bindings are unrelated to attachments).
	for name, src := range tfs {
		mustNotContain(t, name, src, "signBlob", "google_storage_hmac_key", "SignedURL")
		switch name {
		case "attachments.tf", "iam.tf", "vm.tf", "run.tf", "approval.tf":
			mustNotContain(t, name, src, "serviceAccountTokenCreator", "iam.serviceAccounts.")
		}
		if name != "attachments.tf" {
			mustNotContain(t, name, src, "bridge_attach_staging_reader")
		}
		// MCP and approval SAs never get any storage bucket role.
		for _, m := range regexp.MustCompile(`resource "(google_storage_bucket_iam_(?:member|binding|policy))" "([^"]+)"`).FindAllStringSubmatch(src, -1) {
			b := block(t, src, m[0])
			if strings.Contains(b, "google_service_account.mcp") || strings.Contains(b, "google_service_account.approval") {
				t.Errorf("%s: %s grants a bucket role to MCP or approval SA", name, m[2])
			}
		}
	}
	lineCommentRe := regexp.MustCompile(`(?m)//.*$`)
	_ = filepath.WalkDir(root(t), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, _ := os.ReadFile(p)
		s := lineCommentRe.ReplaceAllString(string(b), "")
		for _, bad := range []string{"signBlob", "SignedURL", "serviceAccountTokenCreator", "iamcredentials.googleapis.com"} {
			if strings.Contains(s, bad) {
				rel, _ := filepath.Rel(root(t), p)
				t.Errorf("%s contains forbidden signing code %q", rel, bad)
			}
		}
		return nil
	})
}

// Security Reviewer 106-r1 §4 AC8 + the owner override t312u + VM metadata deny-lists +
// single-use live test hook isolation.
func TestR106SentinelAC8(t *testing.T) {
	// 1. the owner override t312u: feature flag default is TRUE in both Go config and Terraform.
	t.Setenv("ATTACHMENTS_ENABLED", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.AttachmentsEnabled {
		t.Fatal("config.Load().AttachmentsEnabled defaulted to false, want true (the owner override t312u)")
	}
	t.Setenv("ATTACHMENTS_ENABLED", "false")
	cfgOff, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfgOff.AttachmentsEnabled {
		t.Fatal("ATTACHMENTS_ENABLED=false did not disable attachments")
	}

	vars := read(t, "infra/terraform/variables.tf")
	vAtt := block(t, vars, `variable "attachments_enabled"`)
	mustContain(t, "variable attachments_enabled", vAtt, "type        = bool", "default     = true")

	// 2. VM metadata keys on BOTH bridge_vm_notice_clause and bridge_vm_pin_add_clause;
	// never in ignore_changes or metadata_startup_script.
	vm := read(t, "infra/terraform/vm.tf")
	inst := block(t, vm, `resource "google_compute_instance" "bridge"`)
	md := norm(block(t, inst, "metadata = {"))
	mustContain(t, "vm metadata", md,
		"context-attachments-enabled = tostring(var.attachments_enabled)",
		"context-attach-staging-bucket = var.attachments_enabled ? google_storage_bucket.attach_staging[0].name : \"\"",
	)
	ign := norm(block(t, inst, "lifecycle {"))
	for _, k := range []string{"context-attachments-enabled", "context-attach-staging-bucket"} {
		if strings.Contains(ign, k) {
			t.Errorf("vm lifecycle ignore_changes must not include %s", k)
		}
		if !modifiedKeyDenyList(t, bridgeNoticeClause(t))[k] {
			t.Errorf("bridge_vm_notice_clause deny-list missing %s", k)
		}
		pin := heredoc(t, read(t, "infra/terraform/alerts.tf"), "bridge_vm_pin_add_clause = <<-EOT")
		if !strings.Contains(pin, `"`+k+`"`) {
			t.Errorf("bridge_vm_pin_add_clause missing %s", k)
		}
	}
	mustNotContain(t, "startup script", read(t, "infra/vm/startup.sh.tftpl"), "ATTACHMENTS_ENABLED", "ATTACH_STAGING_BUCKET", "attach-staging")
	mustNotContain(t, "worker unit", read(t, "infra/vm/context-worker.service"), "ATTACHMENTS_ENABLED", "ATTACH_STAGING_BUCKET")

	// 3. Egress rules in network.tf stay unchanged (Apple 993/443 and 587 pinned).
	mustContain(t, "egress_apple", findFirewall(t, "egress_apple").body, `name               = "context-bridge-egress-apple"`, `ports    = ["993", "443"]`)
	mustContain(t, "egress_apple_smtp", findFirewall(t, "egress_apple_smtp").body, `name               = "context-bridge-egress-apple-smtp"`, `ports    = ["587"]`)

	// 4. Single-use live test hook ms08c_test* is unset by default, ONLY on migrate[0], no VM metadata.
	vTest := block(t, vars, `variable "ms08c_test"`)
	vVer := block(t, vars, `variable "ms08c_test_verified_by"`)
	vParts := block(t, vars, `variable "ms08c_test_parts"`)
	mustContain(t, "ms08c_test", vTest, "type        = bool", "default     = false")
	mustContain(t, "ms08c_test_verified_by", vVer, `default     = ""`, `!can(regex("[\r\n]", var.ms08c_test_verified_by))`)
	mustContain(t, "ms08c_test_parts", vParts, `default     = ""`, `!can(regex("[\r\n]", var.ms08c_test_parts))`)
	for name, b := range map[string]string{"ms08c_test": vTest, "ms08c_test_verified_by": vVer, "ms08c_test_parts": vParts, "attachments_enabled": vAtt} {
		if strings.Contains(strings.ToLower(b), "smtp") {
			t.Errorf("variable %s mentions smtp", name)
		}
	}

	run := read(t, "infra/terraform/run.tf")
	mig := block(t, run, `resource "google_cloud_run_v2_job" "migrate"`)
	if n := strings.Count(mig, "for_each = var.ms08c_test ? [1] : []"); n != 3 {
		t.Errorf("migrate job: %d ms08c_test env blocks, want 3", n)
	}
	for name, body := range map[string]string{
		"approval": read(t, "infra/terraform/approval.tf"),
		"mcp":      block(t, run, `resource "google_cloud_run_v2_service" "mcp"`),
		"worker":   vm,
		"ops":      read(t, "infra/terraform/ops.tf"),
	} {
		if strings.Contains(body, "MS08C_TEST") || strings.Contains(body, "ms08c_test") {
			t.Errorf("%s carries ms08c_test flag", name)
		}
	}

	// Migrate hooks in main.go and commands.go: 049, 052, 053, 054, 055, then 056 (final return).
	mainSrc := read(t, "cmd/context/main.go")
	mustContain(t, "main.go", mainSrc,
		"if err := runT422uEmailTest3(ctx, os.Getenv, st); err != nil",
		"if err := runMS08cTest(ctx, os.Getenv, st); err != nil",
		"return runMS08cCloudTest(ctx, os.Getenv, st)",
	)
	i49 := strings.Index(mainSrc, "runT422uSlotRearm(ctx")
	i52 := strings.Index(mainSrc, "runT422uEmailRetry(ctx")
	i53 := strings.Index(mainSrc, "runT422uEmailRetry2(ctx")
	i54 := strings.Index(mainSrc, "runT422uEmailTest3(ctx")
	i55 := strings.Index(mainSrc, "runMS08cTest(ctx")
	i56 := strings.Index(mainSrc, "runMS08cCloudTest(ctx")
	if !(i49 > 0 && i49 < i52 && i52 < i53 && i53 < i54 && i54 < i55 && i55 < i56) {
		t.Errorf("main.go: hooks must run 049, 052, 053, 054, 055, then 056 (got %d, %d, %d, %d, %d, %d)", i49, i52, i53, i54, i55, i56)
	}
	cmdsSrc := read(t, "cmd/context/commands.go")
	mustContain(t, "commands.go", cmdsSrc, "ms08cTestRequest(os.Getenv)", "ms08cCloudTestRequest(os.Getenv)")
	if strings.Index(cmdsSrc, "ms08cTestRequest(os.Getenv)") > strings.Index(cmdsSrc, "applyMigrations(ctx") {
		t.Error("commands.go: the 055 request must be validated before migrations are applied")
	}
	if strings.Index(cmdsSrc, "ms08cCloudTestRequest(os.Getenv)") > strings.Index(cmdsSrc, "applyMigrations(ctx") {
		t.Error("commands.go: the 056 request must be validated before migrations are applied")
	}

	// Lock ordering in 055 matches 048, 049, 052, 053, 054, 055.
	raw055 := read(t, "migrations/055_ms08c_attachments.sql")
	code055 := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(raw055, "")
	var locks []int
	for _, k := range []string{"t422u_preapprove'", "t422u_rearm'", "t422u_email_retry'", "t422u_email_retry2'", "t422u_email_test3'", "ms08c_test'"} {
		locks = append(locks, strings.Index(code055, "hashtextextended('outbox."+k))
	}
	if !sort.IntsAreSorted(locks) || locks[0] < 0 {
		t.Errorf("055 advisory lock order: %v", locks)
	}

	// Approval and approvalmail packages make NO GCS call and import NO
	// attachgcs, Google Cloud Storage client, or maildispatch (Security Reviewer S-IAM).
	for _, dir := range []string{"internal/approval", "internal/approvalmail"} {
		for name, src := range goFiles(t, dir, false) {
			mustNotContain(t, name, src, "attachgcs", "storage.googleapis.com", "maildispatch")
			if dir == "internal/approval" {
				mustNotContain(t, name, src, "smtpsend")
			}
			f, err := parser.ParseFile(token.NewFileSet(), name, src, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse imports %s: %v", name, err)
			}
			for _, imp := range f.Imports {
				p, _ := strconv.Unquote(imp.Path.Value)
				if strings.Contains(p, "attachgcs") || strings.Contains(p, "/storage") || strings.HasSuffix(p, "storage") {
					t.Errorf("%s imports forbidden storage package %q", name, p)
				}
			}
		}
	}
}
