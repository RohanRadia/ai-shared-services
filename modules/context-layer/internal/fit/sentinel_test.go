package fit

import (
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

func allTF(t *testing.T) string {
	var b strings.Builder
	for _, src := range tfFiles(t) {
		b.WriteString(src)
		b.WriteString("\n")
	}
	return b.String()
}

// SA-401 (brief 1 acceptance): the live #13 defaults stay.
func TestSentinelBrief1Guards(t *testing.T) {
	tf := allTF(t)
	vars := tfFiles(t)["variables.tf"]

	// (a) the legacy MCP token secret is count-gated and off by default.
	mustContain(t, "mcp_token", norm(block(t, tf, `resource "google_secret_manager_secret" "mcp_token"`)),
		"count = var.mcp_legacy_token_enabled ? 1 : 0")
	mustContain(t, "mcp_legacy_token_enabled", norm(block(t, vars, `variable "mcp_legacy_token_enabled"`)), "default = false")

	// (b) the postgres superuser URL has no accessor unless migrate_bootstrap_enabled.
	mustContain(t, "migrate_bootstrap_enabled", norm(block(t, vars, `variable "migrate_bootstrap_enabled"`)), "default = false")
	requireSuperuserSecretRefsConfined(t)

	// (c) the generated password rotates by keeper.
	mustContain(t, "random_password.db", norm(block(t, tf, `resource "random_password" "db"`)),
		"keepers = {", "rotation = var.postgres_password_rotation")

	// (d) alert policies, and the secret-access threshold of 0.
	audit := tfFiles(t)["audit.tf"]
	for _, p := range []string{"job_failed", "sql_down", "mcp_auth_failed", "secret_access"} {
		block(t, audit, `resource "google_monitoring_alert_policy" "`+p+`"`)
	}
	mustContain(t, "secret_access", norm(block(t, audit, `resource "google_monitoring_alert_policy" "secret_access"`)), "threshold_value = 0")
	// The Cloud SQL-down alert is scoped to this instance, not the project.
	mustContain(t, "sql_down", norm(block(t, audit, `resource "google_monitoring_alert_policy" "sql_down"`)),
		`resource.label.database_id=\"${var.project_id}:${google_sql_database_instance.main.name}\"`)
	mustContain(t, "notification channel", tf, `resource "google_monitoring_notification_channel"`)

	// (e) alert_email has a non-empty default.
	if !regexp.MustCompile(`default\s*=\s*"[^"@\s]+@[^"@\s]+"`).MatchString(block(t, vars, `variable "alert_email"`)) {
		t.Error("alert_email has no non-empty default")
	}

	// (f) exactly one run.invoker for billing-cap@, default on.
	n := 0
	for _, m := range regexp.MustCompile(`resource "google_cloud_run[a-z0-9_]*iam_[a-z]+" "([^"]+)"`).FindAllStringSubmatch(tf, -1) {
		b := block(t, tf, m[0])
		if strings.Contains(b, "roles/run.invoker") && strings.Contains(b, "billing-cap@") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("run.invoker resources for billing-cap@ = %d, want 1", n)
	}
	mustContain(t, "billing_cap_invoker_enabled", norm(block(t, vars, `variable "billing_cap_invoker_enabled"`)), "default = false")
}

// SA-414: every workflow action is pinned to a commit SHA.
func TestWorkflowActionsArePinnedToSHAs(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(root(t), "github-workflows/*.yml"))
	if len(files) == 0 {
		t.Fatal("no workflows")
	}
	pin := regexp.MustCompile(`@[0-9a-f]{40}(\s|$)`)
	for _, f := range files {
		rel, _ := filepath.Rel(root(t), f)
		uses := 0
		for i, line := range strings.Split(read(t, rel), "\n") {
			if !regexp.MustCompile(`^\s*(-\s*)?uses:`).MatchString(line) {
				continue
			}
			uses++
			if !pin.MatchString(line) {
				t.Errorf("%s:%d: action is not pinned to a 40-hex SHA: %s", rel, i+1, strings.TrimSpace(line))
			}
		}
		if uses == 0 {
			t.Errorf("%s: no uses: lines found", rel)
		}
	}
	mustContain(t, "dependabot", read(t, ".github/dependabot.yml"), "package-ecosystem: github-actions")
}

// SA-411: the sum of every configured pool maximum fits db-f1-micro
// (max_connections 25, about 22 usable).
func TestConnectionBudgetFitsDBF1Micro(t *testing.T) {
	st := read(t, "internal/store/store.go")
	konst := func(name string) int {
		m := regexp.MustCompile(name + `\s*=\s*(\d+)`).FindStringSubmatch(st)
		if m == nil {
			t.Fatalf("store.%s not found", name)
		}
		n, _ := strconv.Atoi(m[1])
		return n
	}
	vmPools := countVMPools(t)
	perPool, job, migrate := konst("WorkerPoolMaxConns"), konst("JobMaxConns"), konst("MigrateMaxConns")
	// BUI-25 (SA-RPT-114 AC-B1): each MCP instance holds the query pool plus
	// one dedicated /readyz probe connection (store.OpenMCP). DefaultMaxConns
	// is no longer the MCP term.
	mcpQuery, mcpProbe := konst("MCPQueryMaxConns"), konst("MCPProbeConns")
	mcp := mcpQuery + mcpProbe
	notes := konst("NotesPoolMaxConns")
	dispatcher := konst("DispatcherPoolMaxConns")
	// MS-10: the approval service's one-connection pool (one Cloud Run instance). It does not
	// exist until a reviewed enablement (approval.tf is count-gated, default off), but it is
	// budgeted now. 22 becomes 23 of 25: the enablement checklist (docs/RUNBOOK.md, Option P)
	// requires confirming the Cloud SQL max_connections headroom first.
	approval := konst("ApprovalPoolMaxConns")

	m := regexp.MustCompile(`max_instance_count\s*=\s*(\d+)`).FindStringSubmatch(tfFiles(t)["run.tf"])
	if m == nil {
		t.Fatal("run.tf: MCP max_instance_count not found")
	}
	instances, _ := strconv.Atoi(m[1])

	// The unit's per-pool setting may not exceed the code default.
	u := regexp.MustCompile(`WORKER_DB_MAX_CONNS=(\d+)`).FindStringSubmatch(read(t, "infra/vm/context-worker.service"))
	if u == nil {
		t.Fatal("context-worker.service sets no WORKER_DB_MAX_CONNS")
	}
	if n, _ := strconv.Atoi(u[1]); n > perPool {
		t.Errorf("WORKER_DB_MAX_CONNS=%d exceeds the budgeted %d per pool", n, perPool)
	}

	// MS-01: the dispatcher pool (2) is budgeted now, so 20 becomes 22 of 25.
	sum := vmPools*perPool + instances*mcp + notes + dispatcher + approval + job + migrate
	if sum > 23 {
		t.Errorf("connection budget = %d x %d (VM) + %d x %d (MCP query + probe) + %d (notes) + %d (dispatcher) + %d (approval) + %d (job) + %d (migrate) = %d, want <= 23",
			vmPools, perPool, instances, mcp, notes, dispatcher, approval, job, migrate, sum)
	}
	if dispatcher != 2 {
		t.Errorf("DispatcherPoolMaxConns = %d, want 2 (v2 section 8.3: 22 of 25)", dispatcher)
	}
}

// countVMPools counts the openStoreAt call sites that hold a pool for the
// life of a worker task (cmd/context/worker.go and any other file in
// cmd/context named worker*.go). cmdPair is excluded: it opens a store only
// while the WhatsApp session is unpaired, or for --stay after pairing, during
// which the WhatsApp task has closed its pool or overlaps briefly. A later
// brief that adds a worker-task site raises the count.
func countVMPools(t *testing.T) int {
	t.Helper()
	files, _ := filepath.Glob(filepath.Join(root(t), "cmd/context/worker*.go"))
	n := 0
	for _, f := range files {
		if strings.HasSuffix(f, "_test.go") {
			continue
		}
		rel, _ := filepath.Rel(root(t), f)
		src := withoutTopLevelFunc(read(t, rel), "cmdPair")
		// runNotesSync holds the budgeted NotesPoolMaxConns pool, already
		// added as the separate `notes` term in this test. Counting it here
		// would double-count and break the ≤ 20 budget.
		src = withoutTopLevelFunc(src, "runNotesSync")
		// runMailDispatch holds the budgeted DispatcherPoolMaxConns (MS-01):
		// two one-connection pools. TestMS03DispatcherPoolsFitTheBudget pins that.
		src = withoutTopLevelFunc(src, "runMailDispatch")
		// acquireDispatchStores holds those same two pools, shared by the mail
		// and WhatsApp dispatchers (MS-04): reference counted, never four.
		src = withoutTopLevelFunc(src, "acquireDispatchStores")
		n += strings.Count(src, "openStoreAt(")
	}
	if n == 0 {
		t.Fatal("no openStoreAt sites found in cmd/context/worker*.go")
	}
	return n
}

// withoutTopLevelFunc removes a top-level function so one-shot command
// call sites are not counted as always-on pools.
func withoutTopLevelFunc(src, name string) string {
	sig := "\nfunc " + name + "("
	i := strings.Index(src, sig)
	start := 0
	switch {
	case i >= 0:
		start = i + 1
	case strings.HasPrefix(src, "func "+name+"("):
		start = 0
	default:
		return src
	}
	brace := strings.Index(src[start:], "{")
	if brace < 0 {
		return src[:start]
	}
	depth := 0
	for j := start + brace; j < len(src); j++ {
		switch src[j] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[:start] + src[j+1:]
			}
		}
	}
	return src[:start]
}

// requireSuperuserSecretRefsConfined: the identifier
// google_secret_manager_secret.database_url. (the postgres superuser URL) may
// appear only in its own secret and version resources, the
// migrate_bootstrap_enabled branch of local.secret_accessors, and the migrate
// job's DATABASE_URL_BOOTSTRAP env, which is itself gated on
// migrate_bootstrap_enabled.
func requireSuperuserSecretRefsConfined(t *testing.T) {
	t.Helper()
	const ident = "google_secret_manager_secret.database_url."
	top := regexp.MustCompile(`(?m)^(resource|locals|data|module|variable|output)\b[^\n]*`)
	for name, src := range tfFiles(t) {
		for off := 0; ; {
			i := strings.Index(src[off:], ident)
			if i < 0 {
				break
			}
			pos := off + i
			off = pos + len(ident)
			owner := ""
			for _, m := range top.FindAllStringIndex(src[:pos], -1) {
				owner = src[m[0]:m[1]]
			}
			switch {
			case strings.HasPrefix(owner, `resource "google_secret_manager_secret" "database_url"`),
				strings.HasPrefix(owner, `resource "google_secret_manager_secret_version" "database_url"`):
				continue
			case strings.HasPrefix(owner, "locals"):
				head := src[:pos]
				j := strings.LastIndex(head, "var.migrate_bootstrap_enabled ?")
				if j >= 0 && !strings.Contains(src[j:pos], "} : {}") {
					continue
				}
			case strings.HasPrefix(owner, "resource"):
				head := src[:pos]
				j := strings.LastIndex(head, `dynamic "env"`)
				if j >= 0 && strings.Contains(src[j:pos], "var.migrate_bootstrap_enabled") &&
					strings.Contains(src[j:pos], `"DATABASE_URL_BOOTSTRAP"`) {
					continue
				}
			}
			line := strings.Count(src[:pos], "\n") + 1
			t.Errorf("%s:%d (in %q): the postgres superuser secret database_url is referenced outside its own resources and the migrate_bootstrap_enabled gates", name, line, owner)
		}
	}
}

// Fresh-install seed: mcp_tokens v1 is seeded enabled so Cloud Run `latest`
// mounts and rotate-mcp-token.sh work on a new project, while ignore_changes
// on enabled prevents Terraform from re-enabling versions revoked later.
func TestMCPTokenVersionIgnoresEnabledAfterSeed(t *testing.T) {
	n := 0
	for name, src := range tfFiles(t) {
		for _, m := range regexp.MustCompile(`resource "google_secret_manager_secret_version" "([^"]+)"`).FindAllStringSubmatch(src, -1) {
			b := norm(block(t, src, m[0]))
			if !strings.Contains(b, "google_secret_manager_secret.mcp_tokens.id") && !strings.Contains(b, "mcp-auth-tokens") {
				continue
			}
			n++
			if !strings.Contains(b, "enabled = true") {
				t.Errorf("%s: %s manages an mcp-auth-tokens version without enabled = true for fresh installs", name, m[1])
			}
			if !regexp.MustCompile(`ignore_changes\s*=\s*\[[^\]]*\benabled\b[^\]]*\]`).MatchString(b) {
				t.Errorf("%s: %s does not ignore_changes on enabled, so an apply could re-enable a revoked version", name, m[1])
			}
		}
	}
	if n != 1 {
		t.Fatalf("found %d managed mcp-auth-tokens versions, want 1 (seeded v1)", n)
	}
}

// SA-421: release and enable are separate. worker_enabled defaults to false,
// is written to metadata, and the unit refuses to start unless it is true.
func TestWorkerEnabledGate(t *testing.T) {
	tfs := tfFiles(t)
	mustContain(t, "worker_enabled", norm(block(t, tfs["variables.tf"], `variable "worker_enabled"`)), "type = bool", "default = false")
	vm := tfs["vm.tf"]
	mustContain(t, "vm metadata", vm, "context-worker-enabled", "var.worker_enabled")
	if i := strings.Index(vm, "ignore_changes"); i >= 0 {
		line := vm[i : i+strings.Index(vm[i:], "\n")]
		if strings.Contains(line, "context-worker-enabled") || strings.Contains(line, "metadata,") {
			t.Errorf("context-worker-enabled must not be in ignore_changes: %s", line)
		}
	}
	u := read(t, "infra/vm/context-worker.service")
	var cond string
	for _, l := range strings.Split(u, "\n") {
		if strings.HasPrefix(l, "ExecCondition=") {
			cond = l
		}
	}
	if cond == "" {
		t.Fatal("context-worker.service has no ExecCondition=")
	}
	mustContain(t, "ExecCondition", cond, "context-worker-enabled", "Metadata-Flavor: Google", "metadata.google.internal/computeMetadata/v1/instance/attributes/")
	mustContain(t, "unit", u, "ConditionPathExists=/opt/context/current/context")
}

// SA-416/SA-419: container_image has no default and rejects empty.
func TestContainerImageRequired(t *testing.T) {
	v := norm(block(t, tfFiles(t)["variables.tf"], `variable "container_image"`))
	mustNotContain(t, "container_image", v, "default")
	mustContain(t, "container_image", v, "length(var.container_image) > 0")
	if strings.Contains(allTF(t), "restrict_db_roles") {
		t.Error("restrict_db_roles must not exist")
	}
}

// SA-417 / MF-3, inverted 2026-11-24: live schedulers are ENABLED, so the
// default is false (an apply that omits the var must not pause them). Every
// scheduler still takes paused = var.schedulers_paused so a pause is explicit.
func TestSchedulersPausedByDefault(t *testing.T) {
	vars := tfFiles(t)["variables.tf"]
	mustContain(t, "schedulers_paused", norm(block(t, vars, `variable "schedulers_paused"`)), "type = bool", "default = false")

	found := 0
	for name, src := range tfFiles(t) {
		for _, m := range regexp.MustCompile(`resource "google_cloud_scheduler_job" "([^"]+)"`).FindAllStringSubmatch(src, -1) {
			found++
			b := norm(block(t, src, m[0]))
			if !strings.Contains(b, "paused = var.schedulers_paused") {
				t.Errorf("%s: scheduler %s missing paused = var.schedulers_paused", name, m[1])
			}
		}
	}
	if found == 0 {
		t.Fatal("no google_cloud_scheduler_job resources")
	}
}

// SA-14.11 (e): the DAV switch is an in-place metadata key, never the startup
// template. dav_enabled defaults to false, Terraform owns context-dav-enabled
// (it is not ignored, so an apply sets it), the worker reads it at start, and
// neither the startup script nor the unit it renders mentions it: those feed
// metadata_startup_script, which is ForceNew and would replace the VM.
func TestDAVEnabledIsInPlaceMetadataKey(t *testing.T) {
	tfs := tfFiles(t)
	mustContain(t, "dav_enabled", norm(block(t, tfs["variables.tf"], `variable "dav_enabled"`)), "type = bool", "default = false")

	inst := block(t, tfs["vm.tf"], `resource "google_compute_instance" "bridge"`)
	md := norm(block(t, inst, "metadata = {"))
	mustContain(t, "instance metadata", md, "context-dav-enabled = tostring(var.dav_enabled)")

	lists := ignoreChangesLists(t, block(t, inst, "lifecycle {"))
	if len(lists) == 0 {
		t.Fatal("instance lifecycle has no ignore_changes; the check would be vacuous")
	}
	for _, l := range lists {
		if !strings.Contains(l, "desired_status") {
			t.Fatalf("ignore_changes list parsed wrong (no desired_status): %q", l)
		}
		for _, item := range strings.Split(l, ",") {
			item = strings.TrimSpace(item)
			if strings.Contains(item, "context-dav-enabled") || item == "metadata" {
				t.Errorf("context-dav-enabled must not be in ignore_changes (found %q): an apply would never flip it", item)
			}
		}
	}

	sss := norm(block(t, inst, "metadata_startup_script = templatefile("))
	for _, f := range []string{"infra/vm/startup.sh.tftpl", "infra/vm/context-worker.service"} {
		mustNotContain(t, f, read(t, f), "context-dav-enabled", "dav_enabled", "DAV_ENABLED")
	}
	mustNotContain(t, "metadata_startup_script", sss, "dav")

	mustContain(t, "worker DAV gate", read(t, "internal/worker/davgate.go"),
		`DAVMetadataKey = "context-dav-enabled"`, "computeMetadata/v1/instance/attributes/", `"Metadata-Flavor", "Google"`)
	mustContain(t, "cmd worker", read(t, "cmd/context/worker.go"), "cfg.DAVEnabled = worker.DAVGate{}.Enabled(ctx)")
}

// ignoreChangesLists returns the body of every `ignore_changes = [ ... ]` in
// src, matching brackets so `metadata["k"]` items do not end the list early.
func ignoreChangesLists(t *testing.T, src string) []string {
	t.Helper()
	var out []string
	for _, loc := range regexp.MustCompile(`ignore_changes\s*=\s*\[`).FindAllStringIndex(src, -1) {
		depth, start := 1, loc[1]
		j := start
		for ; j < len(src) && depth > 0; j++ {
			switch src[j] {
			case '[':
				depth++
			case ']':
				depth--
			}
		}
		if depth != 0 {
			t.Fatal("unterminated ignore_changes list")
		}
		out = append(out, src[start:j-1])
	}
	return out
}

// c-13: the processor rate is an in-place metadata key like context-dav-enabled.
// Terraform owns it (not in ignore_changes), it never appears in the startup
// template or the unit (ForceNew), the worker reads it at start, and the
// default Terraform applies can never exceed the ceiling the worker accepts.
func TestProcessorRateIsInPlaceMetadataKeyAndWithinTheCeiling(t *testing.T) {
	tfs := tfFiles(t)
	vb := norm(block(t, tfs["variables.tf"], `variable "processor_rate_per_minute"`))
	mustContain(t, "processor_rate_per_minute", vb, "type = number")

	inst := block(t, tfs["vm.tf"], `resource "google_compute_instance" "bridge"`)
	md := norm(block(t, inst, "metadata = {"))
	mustContain(t, "instance metadata", md, "context-processor-rate = tostring(var.processor_rate_per_minute)")
	for _, l := range ignoreChangesLists(t, block(t, inst, "lifecycle {")) {
		for _, item := range strings.Split(l, ",") {
			item = strings.TrimSpace(item)
			if strings.Contains(item, "context-processor-rate") || item == "metadata" {
				t.Errorf("context-processor-rate must not be in ignore_changes (found %q): an apply would never change it", item)
			}
		}
	}
	for _, f := range []string{"infra/vm/startup.sh.tftpl", "infra/vm/context-worker.service"} {
		mustNotContain(t, f, read(t, f), "context-processor-rate", "processor_rate", "PROCESSOR_RATE")
	}
	mustNotContain(t, "metadata_startup_script", norm(block(t, inst, "metadata_startup_script = templatefile(")), "processor")
	mustContain(t, "worker rate gate", read(t, "internal/worker/rategate.go"),
		`RateMetadataKey = "context-processor-rate"`, "computeMetadata/v1/instance/attributes/")

	// The Terraform default must be a valid worker rate: at least 1 and no more
	// than ingest.MaxRatePerMinute. A rate above the ceiling would be ignored by
	// the worker (it falls back to 20), so Terraform must not offer one.
	maxm := regexp.MustCompile(`MaxRatePerMinute\s*=\s*(\d+)`).FindStringSubmatch(read(t, "internal/ingest/process.go"))
	defm := regexp.MustCompile(`default\s*=\s*(\d+)`).FindStringSubmatch(vb)
	if maxm == nil || defm == nil {
		t.Fatalf("could not read the ceiling (%v) or the Terraform default (%v)", maxm, defm)
	}
	ceiling, _ := strconv.Atoi(maxm[1])
	def, _ := strconv.Atoi(defm[1])
	if def < 1 || def > ceiling {
		t.Fatalf("var.processor_rate_per_minute default %d is outside 1..%d", def, ceiling)
	}
	mustContain(t, "processor_rate_per_minute validation", vb, "<= "+maxm[1], ">= 1")
}
