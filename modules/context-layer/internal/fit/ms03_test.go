package fit

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// MS-03 (mail dispatcher, 587 rule, SMTP secret, Sent ingest): static checks.
// Behaviour is tested in internal/maildispatch, internal/smtpsend,
// internal/identityjoin (AC13) and internal/outboxfit.

func findFirewall(t *testing.T, name string) firewall {
	t.Helper()
	for _, f := range firewalls(t) {
		if f.name == name {
			return f
		}
	}
	t.Fatalf("firewall %s not found", name)
	return firewall{}
}

// AC4 / C-05 / FF-MS-09: one new egress rule for tcp 587, created disabled and
// logged, IPv4 Apple range only, on the worker tag; the existing Apple rule keeps
// exactly 993 and 443.
func TestMS03SMTPEgressRuleIsOneDisabledLoggedRule(t *testing.T) {
	r := findFirewall(t, "egress_apple_smtp")
	mustContain(t, "smtp rule", r.body,
		`name               = "context-bridge-egress-apple-smtp"`, `direction          = "EGRESS"`,
		`destination_ranges = ["17.0.0.0/8"]`, `target_tags        = ["context-bridge"]`,
		"disabled = !var.mail_smtp_egress_enabled", "log_config", `ports    = ["587"]`)
	mustNotContain(t, "smtp rule", r.body, "disabled           = true", "disabled = false")
	mustNotContain(t, "smtp rule", r.body, ":", "0.0.0.0/0", `"all"`, `"udp"`, "deny {")
	if m := regexp.MustCompile(`ports\s*=\s*\[([^\]]*)\]`).FindAllStringSubmatch(r.body, -1); len(m) != 1 || strings.TrimSpace(m[0][1]) != `"587"` {
		t.Errorf("smtp rule ports = %v, want exactly 587", m)
	}
	apple := findFirewall(t, "egress_apple")
	if m := regexp.MustCompile(`ports\s*=\s*\[([^\]]*)\]`).FindAllStringSubmatch(apple.body, -1); len(m) != 1 || strings.ReplaceAll(m[0][1], " ", "") != `"993","443"` {
		t.Errorf("the Apple rule ports = %v, want exactly 993 and 443", m)
	}
	mustNotContain(t, "apple rule", apple.body, "587", "disabled")
	// Port 587 appears only on the disabled worker SMTP rule and the
	// approval-notice rule (context-approval tag). The worker rule stays
	// disabled; A does not enable it.
	for _, f := range firewalls(t) {
		if f.name != "egress_apple_smtp" && f.name != "egress_approval_apple_587" && strings.Contains(f.body, "587") {
			t.Errorf("%s mentions 587", f.name)
		}
	}
	r2 := findFirewall(t, "egress_approval_apple_587")
	mustContain(t, "approval 587 rule", r2.body,
		`name               = "context-approval-egress-apple-587"`, `direction          = "EGRESS"`,
		`destination_ranges = ["17.0.0.0/8"]`, `target_tags        = ["context-approval"]`,
		"log_config", `ports    = ["587"]`)
	mustNotContain(t, "approval 587 rule", r2.body, "disabled", "0.0.0.0/0", `"all"`, `"udp"`, "deny {", "context-bridge")
	if m := regexp.MustCompile(`ports\s*=\s*\[([^\]]*)\]`).FindAllStringSubmatch(r2.body, -1); len(m) != 1 || strings.TrimSpace(m[0][1]) != `"587"` {
		t.Errorf("approval 587 rule ports = %v, want exactly 587", m)
	}
	n := 0
	for _, f := range firewalls(t) {
		if strings.Contains(f.body, "smtp") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d firewall rules mention smtp, want 1 (the disabled worker rule; the approval rule is named *-apple-587)", n)
	}
	// Round 84: the rule is enabled only by one bool variable that defaults false, so a default
	// plan keeps it disabled and a later reviewed targeted plan flips just this rule. No other
	// variable mentions smtp.
	vars := read(t, "infra/terraform/variables.tf")
	v := block(t, vars, `variable "mail_smtp_egress_enabled"`)
	mustContain(t, "mail_smtp_egress_enabled", v, "type        = bool", "default     = false")
	if rest := strings.Replace(strings.Replace(vars, v, "", 1), `variable "mail_smtp_egress_enabled"`, "", 1); strings.Contains(strings.ToLower(rest), "smtp") {
		t.Error("variables.tf: mail_smtp_egress_enabled must be the one smtp variable")
	}
	for name, body := range tfFiles(t) {
		if c := strings.Count(body, "var.mail_smtp_egress_enabled"); c != 0 && (name != "network.tf" || c != 1) {
			t.Errorf("%s uses var.mail_smtp_egress_enabled %d times; only the worker 587 rule may", name, c)
		}
	}
}

// AC5: the dedicated secret exists with NO version in Terraform, and the bridge
// service account is its only accessor.
func TestMS03SMTPSecretHasNoVersionAndOnlyTheBridgeReadsIt(t *testing.T) {
	all := tfFiles(t)
	sec := all["secrets.tf"]
	mustContain(t, "secrets.tf", sec, `resource "google_secret_manager_secret" "icloud_smtp_app_password"`, `secret_id = "icloud-smtp-app-password"`)
	for name, body := range all {
		code := strings.Join(regexp.MustCompile(`(?m)^[^#\n]*`).FindAllString(body, -1), "\n")
		if regexp.MustCompile(`google_secret_manager_secret_version"\s+"[a-z_]*smtp`).MatchString(code) ||
			regexp.MustCompile(`secret\s*=\s*google_secret_manager_secret\.icloud_smtp_app_password\.id\s*\n\s*secret_data`).MatchString(code) {
			t.Errorf("%s holds a version of the SMTP secret: Terraform must never hold its value", name)
		}
		if strings.Contains(code, "icloud_smtp_app_password") && name != "secrets.tf" {
			t.Errorf("%s refers to the SMTP secret; only secrets.tf may", name)
		}
	}
	// Every reference in secrets.tf: the secret itself and exactly one accessor entry.
	refs := regexp.MustCompile(`google_secret_manager_secret\.icloud_smtp_app_password`).FindAllStringIndex(sec, -1)
	if len(refs) != 1 {
		t.Errorf("secrets.tf refers to the SMTP secret %d times, want 1 (the bridge accessor)", len(refs))
	}
	mustContain(t, "bridge accessor", sec, `bridge_icloud_smtp_pass = {
      secret = google_secret_manager_secret.icloud_smtp_app_password.id
      member = "serviceAccount:${google_service_account.bridge.email}"
    }`)
	// No other IAM resource anywhere can touch it (no project-level secret role).
	for name, body := range all {
		if name != "secrets.tf" && regexp.MustCompile(`secretmanager\.(secretAccessor|admin|viewer)`).MatchString(body) {
			t.Errorf("%s grants a Secret Manager role outside secrets.tf", name)
		}
	}
	// There is no dispatcher service account (F04 / D9).
	for name, body := range all {
		if regexp.MustCompile(`google_service_account"\s+"[a-z_]*(dispatch|mail|smtp)`).MatchString(body) {
			t.Errorf("%s defines a dispatcher service account; there is one process and one account", name)
		}
	}
}

// AC5b: Secret Manager data-access audit stays on, all three types.
func TestMS03SecretManagerDataAccessAuditStaysOn(t *testing.T) {
	b := block(t, tfFiles(t)["audit.tf"], `resource "google_project_iam_audit_config" "secretmanager"`)
	mustContain(t, "audit.tf secretmanager", b, `service = "secretmanager.googleapis.com"`, `"ADMIN_READ"`, `"DATA_READ"`, `"DATA_WRITE"`)
	mustNotContain(t, "audit.tf secretmanager", b, "exempted_members")
}

// AC5: no InsecureSkipVerify and no TLS floor below 1.2 in any non-test Go file;
// the SMTP client states its own floor and host verification.
func TestMS03NoInsecureTLSAnywhere(t *testing.T) {
	_ = filepath.WalkDir(root(t), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, _ := os.ReadFile(p)
		src := string(b)
		rel, _ := filepath.Rel(root(t), p)
		if strings.Contains(src, "InsecureSkipVerify") {
			t.Errorf("%s uses InsecureSkipVerify", rel)
		}
		if regexp.MustCompile(`MinVersion:\s*tls\.VersionT?LS?1[01]|MinVersion:\s*tls\.VersionSSL`).MatchString(src) {
			t.Errorf("%s sets a TLS floor below 1.2", rel)
		}
		return nil
	})
	smtp := read(t, "internal/smtpsend/smtpsend.go")
	mustContain(t, "smtpsend.go", smtp, "MinVersion: tls.VersionTLS12", "ServerName: c.host()", `c.Extension("STARTTLS")`, "ErrNoSTARTTLS")
	mustNotContain(t, "smtpsend.go", smtp, "DialTLS", "PlainAuth(\"\", creds.Username, creds.Password, \"\"")
}

// AC9 / FF-MS-03 / QA-10: channel isolation at the code-path level, and the one
// process limit stated. net/smtp and smtpsend are reached only through the
// dispatcher; the dispatcher verifies the exact bytes before the one provider
// call and re-reads the kill switch right before it.
func TestMS03CodePathIsolationAndTheOneProviderCall(t *testing.T) {
	importers := map[string][]string{}
	_ = filepath.WalkDir(root(t), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, _ := os.ReadFile(p)
		rel, _ := filepath.Rel(root(t), p)
		for _, imp := range []string{`"net/smtp"`, `internal/smtpsend"`, `internal/maildispatch"`} {
			if strings.Contains(string(b), imp) {
				importers[imp] = append(importers[imp], rel)
			}
		}
		return nil
	})
	if got := importers[`"net/smtp"`]; len(got) != 1 || got[0] != "internal/smtpsend/smtpsend.go" {
		t.Errorf("net/smtp importers = %v, want only internal/smtpsend", got)
	}
	// ADR-0016 adds exactly one importer: cmd/ops (the one-shot notice self-test job), whose
	// limits are pinned in ops_test.go (TestOpsSelftestSMTPPathIsNarrow).
	if got := importers[`internal/smtpsend"`]; len(got) != 5 || got[0] != "cmd/context/worker_mail.go" || got[1] != "cmd/ops/main.go" || got[2] != "internal/approvalmail/mailer.go" || got[3] != "internal/maildispatch/dispatch.go" || got[4] != "internal/worker/dispatchgate.go" {
		t.Errorf("smtpsend importers = %v, want only the approval notice mailer, the worker's mail task, maildispatch, the ops self-test, and dispatchgate (SMTP EHLO validation)", got)
	}
	if got := importers[`internal/maildispatch"`]; len(got) != 1 || got[0] != "cmd/context/worker_mail.go" {
		t.Errorf("maildispatch importers = %v, want only the worker's mail task", got)
	}
	// Nothing on the MCP or WhatsApp side can reach the SMTP client.
	for _, dir := range []string{"internal/mcp", "internal/bridge"} {
		for name, src := range goFiles(t, dir, false) {
			mustNotContain(t, name, src, "smtpsend", "maildispatch", "net/smtp")
		}
	}
	d := read(t, "internal/maildispatch/dispatch.go")
	// One Send call, after: claim, verify, store, verify again, kill-switch re-check.
	if strings.Count(d, "smtpsend.Send(") != 1 {
		t.Fatal("dispatch.go must call smtpsend.Send exactly once")
	}
	order := []string{"d.DB.OutboxClaim(", "mailcompose.VerifyMIMEFor(raw, row.Target, mid, row.ID)", "d.DB.StoreRawMIME(",
		"mailcompose.VerifyMIMEFor(raw, row.Target, mid, row.ID)", "d.DB.ControlEnabled(ctx, Channel)", "d.DB.OutboxDispatchCheck(ctx, row.ID)", "smtpsend.Send("}
	pos := 0
	for _, s := range order {
		i := strings.Index(d[pos:], s)
		if i < 0 {
			t.Fatalf("dispatch.go: %q is not in the required order (claim, verify, store, verify, re-check, send)", s)
		}
		pos += i + len(s)
	}
	// The F04 limit is written down in the package comment (read() drops comments).
	rawDoc, err := os.ReadFile(filepath.Join(root(t), "internal/maildispatch/dispatch.go"))
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, "dispatch.go doc", strings.ReplaceAll(string(rawDoc), "\n// ", " "), "residual R-VM", "one process")
	// The task is registered in the sync half only, off by default. Round 85
	// reads the switch from context-mail-dispatch-enabled (alert-bridge deny-list).
	w := read(t, "cmd/context/worker.go")
	mustContain(t, "worker.go", w, `if cfg.MailDispatch {`, `Name: "mail-dispatch"`)
	if strings.Contains(w[:strings.Index(w, "func registerSyncTasks")], "mail-dispatch") {
		t.Error("mail-dispatch is registered outside registerSyncTasks (it would run in the whatsapp unit)")
	}
	mustContain(t, "config.go", read(t, "internal/config/config.go"), `getenvBool("MAIL_DISPATCH_ENABLED", false)`)
	vm := tfFiles(t)["vm.tf"]
	stripped := strings.ReplaceAll(vm, "context-mail-dispatch-enabled", "")
	stripped = strings.ReplaceAll(stripped, "context-whatsapp-dispatch-enabled", "")
	for _, key := range []string{"context-mail", "context-smtp", "context-dispatch", "context-email"} {
		if strings.Contains(stripped, key) {
			t.Errorf("vm.tf: must not contain %q", key)
		}
	}
	mustNotContain(t, "startup script", read(t, "infra/vm/startup.sh.tftpl"), "SMTP", "MAIL_DISPATCH")
	mustNotContain(t, "unit", read(t, "infra/vm/context-worker.service"), "SMTP", "MAIL_DISPATCH")
}

// The dispatcher's two one-connection pools are the budgeted DispatcherPoolMaxConns.
func TestMS03DispatcherPoolsFitTheBudget(t *testing.T) {
	src := read(t, "cmd/context/worker_mail.go")
	if n := strings.Count(src, "openStoreAt("); n != 1 {
		t.Errorf("worker_mail.go openStoreAt count = %d, want 1 (processor eligibility only)", n)
	}
	if n := strings.Count(src, "store.OpenReady("); n != 1 {
		t.Errorf("worker_mail.go OpenReady count = %d, want 1 (dispatcher pool; no Ensure)", n)
	}
	mustContain(t, "worker_mail.go", src, "const store1 = 1")
	mustContain(t, "store.go", read(t, "internal/store/store.go"), "DispatcherPoolMaxConns = 2")
}

// AC10 originally defaulted Sent into the mailbox list; SA-RPT-35 C-1 made
// the unconfigured default INBOX-only, and BUI-31 widened the opt-in to the
// marker list INBOX,Sent (resolved via \Sent only).
func TestMS03SentFolderIsInTheDefaultMailboxes(t *testing.T) {
	// SA-RPT-35 C-1 / BUI-31: the code default is INBOX and Sent is an explicit
	// opt-in ("INBOX,Sent" marker, bounded by IMAP_SENT_SINCE_DAYS).
	mustContain(t, "config.go", read(t, "internal/config/config.go"), `DefaultIMAPMailboxes = "INBOX"`)
	mustContain(t, ".env.example", read(t, ".env.example"), "IMAP_MAILBOXES=INBOX", "IMAP_SENT_SINCE_DAYS=45")
}
