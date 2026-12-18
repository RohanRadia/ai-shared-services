package fit

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// ---- systemd unit parsing ---------------------------------------------------

type unit map[string]map[string][]string // section -> key -> values, in order

func parseUnit(t *testing.T, rel string) unit {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root(t), rel))
	if err != nil {
		t.Fatal(err)
	}
	u := unit{}
	section := ""
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		if strings.HasPrefix(line, "[") && strings.HasSuffix(line, "]") {
			section = line[1 : len(line)-1]
			if u[section] == nil {
				u[section] = map[string][]string{}
			}
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok || section == "" {
			t.Fatalf("%s: cannot parse %q", rel, line)
		}
		u[section][k] = append(u[section][k], v)
	}
	return u
}

func (u unit) one(t *testing.T, name, section, key string) string {
	t.Helper()
	v := u[section][key]
	if len(v) != 1 {
		t.Fatalf("%s: [%s] %s has %d values, want 1", name, section, key, len(v))
	}
	return v[0]
}

// bytesOf parses a systemd size such as 380M.
func bytesOf(t *testing.T, v string) int64 {
	t.Helper()
	m := regexp.MustCompile(`^(\d+)([KMG]?)$`).FindStringSubmatch(v)
	if m == nil {
		t.Fatalf("bad size %q", v)
	}
	n, _ := strconv.ParseInt(m[1], 10, 64)
	switch m[2] {
	case "K":
		n <<= 10
	case "M":
		n <<= 20
	case "G":
		n <<= 30
	}
	return n
}

// workerUnit is the one default worker unit. The optional --only split has no
// unit file in the repo.
const workerUnit = "infra/vm/context-worker.service"

// The M2 sandbox, exactly as the revised brief 01 lists it.
func TestWorkerUnitIsSandboxed(t *testing.T) {
	want := map[string]string{
		"Type": "simple", "User": "context-worker", "Group": "context-worker",
		"ExecStart": "/opt/context/current/context worker",
		"Restart":   "on-failure", "RestartSec": "10", "UMask": "0077",
		"ProtectSystem": "strict", "ProtectHome": "true", "PrivateTmp": "true", "PrivateDevices": "true",
		"ReadWritePaths": "/var/lib/context-bridge",
		"ProtectProc":    "invisible", "ProcSubset": "pid",
		"NoNewPrivileges": "true", "CapabilityBoundingSet": "", "AmbientCapabilities": "",
		"RestrictSUIDSGID": "true", "LockPersonality": "true", "RestrictRealtime": "true", "RestrictNamespaces": "true",
		"ProtectKernelTunables": "true", "ProtectKernelModules": "true", "ProtectKernelLogs": "true",
		"ProtectControlGroups": "true", "ProtectClock": "true", "ProtectHostname": "true",
		"MemoryDenyWriteExecute": "true", "SystemCallArchitectures": "native",
		"RestrictAddressFamilies": "AF_INET AF_INET6 AF_UNIX",
		"MemoryHigh":              "550M", "MemoryMax": "650M", "TasksMax": "256", "LimitNOFILE": "4096", "OOMPolicy": "stop",
	}
	u := parseUnit(t, workerUnit)
	for k, v := range want {
		if got := u.one(t, "context-worker", "Service", k); got != v {
			t.Errorf("%s=%q, want %q", k, got, v)
		}
	}
	sf := u["Service"]["SystemCallFilter"]
	if len(sf) != 2 || sf[0] != "@system-service" || sf[1] != "~@privileged @resources" {
		t.Errorf("SystemCallFilter=%q", sf)
	}
	if u.one(t, "context-worker", "Unit", "StartLimitIntervalSec") != "600" || u.one(t, "context-worker", "Unit", "StartLimitBurst") != "5" {
		t.Error("start limits")
	}
	if u.one(t, "context-worker", "Install", "WantedBy") != "multi-user.target" {
		t.Error("WantedBy")
	}
	for _, k := range []string{"DynamicUser", "EnvironmentFile", "PassEnvironment", "SetCredential", "LoadCredential"} {
		if _, ok := u["Service"][k]; ok {
			t.Errorf("%s is forbidden in the worker unit", k)
		}
	}
	// Environment= carries non-secret settings only.
	for _, e := range u["Service"]["Environment"] {
		k, v, _ := strings.Cut(e, "=")
		switch k {
		case "LOG_FORMAT", "WORKER_SECRETS", "WORKER_DB_MAX_CONNS", "GOMEMLIMIT":
		case "WHATSAPP_SESSION_DIR":
			if !strings.HasPrefix(v, "/var/lib/context-bridge/") {
				t.Errorf("session dir %q is not on the session disk", v)
			}
		case "WORKER_HEALTH_ADDR":
			if !strings.HasPrefix(v, "127.0.0.1:") && !strings.HasPrefix(v, "[::1]:") {
				t.Errorf("health address %q is not loopback", v)
			}
		default:
			t.Errorf("Environment=%s is not on the list of non-secret settings", k)
		}
		if regexp.MustCompile(`(?i)://|password|token|@`).MatchString(v) {
			t.Errorf("Environment=%s looks like a credential", e)
		}
	}
	// The session mount is required.
	mustContain(t, "context-worker", strings.Join(u["Unit"]["RequiresMountsFor"], " "), "/var/lib/context-bridge")
}

// One default unit, named context-worker, and nothing else that looks like a
// second worker. The two-unit split is an owner decision (SA-318) and is not
// shipped as unit files.
func TestOneDefaultWorkerUnit(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(root(t), "infra/vm/*.service"))
	var names []string
	for _, f := range files {
		names = append(names, filepath.Base(f))
	}
	sort.Strings(names)
	if got := strings.Join(names, ","); got != "context-update.service,context-worker.service" {
		t.Errorf("infra/vm units = %s; the only worker unit is context-worker.service", got)
	}
	s := read(t, "infra/vm/startup.sh.tftpl")
	mustContain(t, "startup", s, "systemctl enable context-worker.service context-update.timer",
		"WORKER_UID=65532", "WORKER_USER=context-worker", "MNT=/var/lib/context-bridge",
		`chown "$WORKER_UID:$WORKER_UID" "$MNT"`, `chmod 0700 "$MNT"`, "useradd --system --uid")
	mustNotContain(t, "startup", s, "systemctl enable context-whatsapp", "systemctl enable context-sync", "DynamicUser")
	mustContain(t, "vm.tf", tfFiles(t)["vm.tf"], "unit_worker", "context-worker.service")
	mustNotContain(t, "vm.tf", tfFiles(t)["vm.tf"], "unit_whatsapp", "unit_sync")
	// The default command needs no --only.
	mustContain(t, "worker.go", read(t, "cmd/context/worker.go"), `unit := worker.UnitAll`)
}

// Ops Agent: metrics only, logging receivers off (SA cost note).
func TestOpsAgentIsMetricsOnly(t *testing.T) {
	cfg := read(t, "infra/vm/ops-agent-config.yaml")
	src := string(stripComments([]byte(cfg)))
	// Logging default pipeline has an explicitly empty receiver list.
	i := strings.Index(src, "logging:")
	j := strings.Index(src, "metrics:")
	if i < 0 || j < i {
		t.Fatal("config must declare logging: before metrics:")
	}
	logging := src[i:j]
	if !regexp.MustCompile(`receivers:\s*\[\s*\]`).MatchString(logging) {
		t.Error("logging default_pipeline must have receivers: [] (default syslog collection is forbidden)")
	}
	for _, bad := range []string{"syslog", "journald", "files", "type: "} {
		if strings.Contains(logging, bad) {
			t.Errorf("logging section must define no receiver (%q)", bad)
		}
	}
	mustContain(t, "ops-agent-config", src, "type: hostmetrics", "receivers: [hostmetrics]")
	s := read(t, "infra/vm/startup.sh.tftpl")
	mustContain(t, "startup", s, "/etc/google-cloud-ops-agent/config.yaml", "${ops_agent_config}", "--also-install")
	mustContain(t, "vm.tf", tfFiles(t)["vm.tf"], "ops_agent_config")
	// The heartbeat is the fallback and does not depend on the agent.
	mustContain(t, "worker.go", read(t, "cmd/context/worker.go"), "HeartbeatTask")
}

// The heartbeat reports numbers and fixed names only.
func TestHeartbeatCarriesNoContent(t *testing.T) {
	s := read(t, "internal/worker/heartbeat.go")
	mustContain(t, "heartbeat.go", s, `"worker_heartbeat"`, "rss_mib", "heap_mib", "whatsapp_connected", "_age_s", "HeartbeatInterval = 5 * time.Minute")
	mustNotContain(t, "heartbeat.go", s, "err.Error()", "JID", "Subject")
}

func stripComments(b []byte) []byte {
	var out [][]byte
	for _, l := range bytes.Split(b, []byte("\n")) {
		if !bytes.HasPrefix(bytes.TrimSpace(l), []byte("#")) {
			out = append(out, l)
		}
	}
	return bytes.Join(out, []byte("\n"))
}

// Memory plan for an e2-micro (1 GiB, no swap): the worker, the Ops Agent and
// the OS fit with the worker at its hard cap.
func TestMemoryBudgetFitsE2Micro(t *testing.T) {
	const (
		ramMiB         = 1024
		osReserveMiB   = 200 // kernel, systemd, journald, sshd, guest agent: estimate, see docs/RUNBOOK.md
		opsAgentMiB    = 100 // otel collector + idle fluent-bit, metrics only: estimate
		headroomMiB    = 64  // page cache, update agent, an SSH session
		wantMemoryHigh = 550
		wantMemoryMax  = 650
	)
	u := parseUnit(t, workerUnit)
	high := bytesOf(t, u.one(t, "context-worker", "Service", "MemoryHigh"))
	max := bytesOf(t, u.one(t, "context-worker", "Service", "MemoryMax"))
	if high>>20 != wantMemoryHigh || max>>20 != wantMemoryMax || high >= max {
		t.Errorf("MemoryHigh/Max = %d/%d MiB, want %d/%d", high>>20, max>>20, wantMemoryHigh, wantMemoryMax)
	}
	var goLimit int64
	for _, e := range u["Service"]["Environment"] {
		if v, ok := strings.CutPrefix(e, "GOMEMLIMIT="); ok {
			goLimit = bytesOf(t, strings.TrimSuffix(v, "iB")) // 450MiB -> 450M
		}
	}
	if goLimit == 0 || goLimit >= high {
		t.Errorf("GOMEMLIMIT %d must be set and below MemoryHigh %d so the Go GC acts before systemd throttles", goLimit, high)
	}
	if total := max>>20 + osReserveMiB + opsAgentMiB + headroomMiB; total > ramMiB {
		t.Errorf("MemoryMax %d MiB + OS %d + Ops Agent %d + headroom %d = %d MiB exceeds %d MiB", max>>20, osReserveMiB, opsAgentMiB, headroomMiB, total, ramMiB)
	}
	upd := parseUnit(t, "infra/vm/context-update.service")
	if bytesOf(t, upd.one(t, "update", "Service", "MemoryMax")) > 128<<20 {
		t.Error("the updater must be capped at 128M")
	}
}

func TestUpdateUnitAndTimer(t *testing.T) {
	u := parseUnit(t, "infra/vm/context-update.service")
	for k, want := range map[string]string{"Type": "oneshot", "ExecStart": "/usr/local/sbin/context-update", "SuccessExitStatus": "3",
		"ProtectSystem": "strict", "ReadWritePaths": "/opt/context", "NoNewPrivileges": "true", "PrivateTmp": "true"} {
		if got := u.one(t, "update", "Service", k); got != want {
			t.Errorf("update: %s=%q, want %q", k, got, want)
		}
	}
	if _, ok := u["Service"]["User"]; ok {
		t.Error("the updater runs as root (no User=): it installs under /opt and restarts units")
	}
	tm := parseUnit(t, "infra/vm/context-update.timer")
	if tm.one(t, "timer", "Timer", "OnUnitActiveSec") != "60s" {
		t.Error("the timer must poll every 60s so a rollback lands in under two minutes")
	}
}

// No credential anywhere under infra/vm, and no environment file.
func TestVMFilesCarryNoCredentials(t *testing.T) {
	files, _ := filepath.Glob(filepath.Join(root(t), "infra/vm/*"))
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := string(stripComments(b))
		if strings.Contains(src, "EnvironmentFile") {
			t.Errorf("%s: EnvironmentFile", f)
		}
		if regexp.MustCompile(`(?i)(ICLOUD_APP_PASSWORD|DATABASE_URL[A-Z_]*|IMAP_PASSWORD)\s*=`).MatchString(src) {
			t.Errorf("%s: assigns a credential variable", f)
		}
	}
	// Nothing in the repo's infra or scripts assigns a value to these either.
	for _, dir := range []string{"infra", "scripts"} {
		_ = filepath.Walk(filepath.Join(root(t), dir), func(p string, fi os.FileInfo, err error) error {
			if err != nil || fi.IsDir() || strings.Contains(p, "/.terraform/") || strings.HasSuffix(p, ".lock.hcl") {
				return nil
			}
			b, _ := os.ReadFile(p)
			if regexp.MustCompile(`(ICLOUD_APP_PASSWORD|DATABASE_URL[A-Z_]*)\s*=\s*["']?[^"'\s$]`).Match(stripComments(b)) {
				t.Errorf("%s: assigns a credential variable", p)
			}
			return nil
		})
	}
}

// ---- release path ---------------------------------------------------------

func updateScript(t *testing.T) string { return filepath.Join(root(t), "infra/vm/context-update.sh") }

type harness struct {
	t    *testing.T
	root string
	dir  string
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("the updater targets Linux (GNU sed, find, sha256sum)")
	}
	if _, err := exec.LookPath("bash"); err != nil {
		t.Skip("no bash")
	}
	d := t.TempDir()
	return &harness{t: t, root: filepath.Join(d, "opt"), dir: d}
}

func (h *harness) artefact(name string, content []byte) (path, sha string) {
	p := filepath.Join(h.dir, name)
	if err := os.WriteFile(p, content, 0o644); err != nil {
		h.t.Fatal(err)
	}
	sum := sha256.Sum256(content)
	return p, hex.EncodeToString(sum[:])
}

// apply sources the real script, replaces only the network and systemd seams,
// and runs apply_release for the release (version, sha) with src as the
// downloadable artefact. It returns the exit code and stderr.
func (h *harness) apply(version, sha, src string) (int, string) {
	h.t.Helper()
	script := `
source "$1"
ROOT="$2"; VERSION_IN="$3"; SHA_IN="$4"; SRC="$5"; LOGDIR="$6"
mkdir -p "$ROOT"
read_release() { VERSION="$VERSION_IN"; SHA="$SHA_IN"; }
fetch_artifact() { echo x >> "$LOGDIR/fetches"; [[ -n "$SRC" ]] && cp "$SRC" "$2"; }
restart_units() { echo "$VERSION" >> "$LOGDIR/restarts"; }
units_active() { return 0; }
rc=0; apply_release || rc=$?
exit "$rc"
`
	cmd := exec.Command("bash", "-c", script, "bash", updateScript(h.t), h.root, version, sha, src, h.dir)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		h.t.Fatal(err)
	}
	return code, stderr.String()
}

func (h *harness) lines(name string) int {
	b, _ := os.ReadFile(filepath.Join(h.dir, name))
	return strings.Count(string(b), "\n")
}

func (h *harness) current() string {
	l, err := os.Readlink(filepath.Join(h.root, "current"))
	if err != nil {
		return ""
	}
	return l
}

func TestUpdaterInstallsVerifiedArtefact(t *testing.T) {
	h := newHarness(t)
	src, sha := h.artefact("v1", []byte("binary-one"))
	code, log := h.apply("1.0.0", sha, src)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, log)
	}
	if h.current() != "1.0.0" {
		t.Fatalf("current -> %q", h.current())
	}
	got, _ := os.ReadFile(filepath.Join(h.root, "current", "context"))
	if string(got) != "binary-one" {
		t.Fatalf("installed %q", got)
	}
	if fi, _ := os.Stat(filepath.Join(h.root, "1.0.0", "context")); fi == nil || fi.Mode().Perm() != 0o755 {
		t.Fatal("artefact is not 0755")
	}
	if h.lines("restarts") != 1 {
		t.Fatalf("restarts = %d", h.lines("restarts"))
	}
	// Same release again: nothing to do.
	if code, _ := h.apply("1.0.0", sha, src); code != 0 || h.lines("restarts") != 1 || h.lines("fetches") != 1 {
		t.Fatal("an unchanged release must not download or restart")
	}
}

// A one-byte-modified artefact is refused: the old version keeps running.
func TestUpdaterRefusesOneByteModifiedArtefact(t *testing.T) {
	h := newHarness(t)
	good, goodSHA := h.artefact("v1", []byte("binary-one"))
	if code, log := h.apply("1.0.0", goodSHA, good); code != 0 {
		t.Fatalf("setup: %d %s", code, log)
	}
	restartsBefore := h.lines("restarts")

	v2 := []byte("binary-two-with-more-bytes")
	_, v2SHA := h.artefact("v2-real", v2)
	tampered := append([]byte(nil), v2...)
	tampered[len(tampered)/2] ^= 0x01 // one bit, one byte
	tamperedPath, _ := h.artefact("v2-tampered", tampered)

	code, log := h.apply("2.0.0", v2SHA, tamperedPath)
	if code == 0 {
		t.Fatal("a modified artefact must be refused")
	}
	if !strings.Contains(log, "release_verify_failed") {
		t.Fatalf("log must say release_verify_failed, got: %s", log)
	}
	if h.current() != "1.0.0" {
		t.Fatalf("current moved to %q", h.current())
	}
	if _, err := os.Stat(filepath.Join(h.root, "2.0.0")); !os.IsNotExist(err) {
		t.Fatal("the refused artefact was installed")
	}
	if h.lines("restarts") != restartsBefore {
		t.Fatal("units were restarted after a failed verification")
	}
	if entries, _ := filepath.Glob(filepath.Join(h.root, ".incoming.*")); len(entries) != 0 {
		t.Fatalf("temporary download left behind: %v", entries)
	}
	// An immediate retry backs off instead of downloading again.
	fetches := h.lines("fetches")
	if code, _ := h.apply("2.0.0", v2SHA, tamperedPath); code == 0 || h.lines("fetches") != fetches {
		t.Fatal("a failed release must back off, not re-download every poll")
	}
	// The corrected artefact is accepted once the backoff file is gone.
	for _, f := range mustGlob(t, filepath.Join(h.root, ".failed-*")) {
		_ = os.Remove(f)
	}
	real, _ := h.artefact("v2-real2", v2)
	if code, log := h.apply("2.0.0", v2SHA, real); code != 0 || h.current() != "2.0.0" {
		t.Fatalf("good artefact refused: %d %s", code, log)
	}
}

func mustGlob(t *testing.T, pattern string) []string {
	t.Helper()
	m, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func TestUpdaterRollbackIsAMetadataChange(t *testing.T) {
	h := newHarness(t)
	s1, sha1 := h.artefact("v1", []byte("one"))
	s2, sha2 := h.artefact("v2", []byte("two"))
	h.apply("1.0.0", sha1, s1)
	h.apply("2.0.0", sha2, s2)
	if h.current() != "2.0.0" {
		t.Fatal("setup")
	}
	fetches := h.lines("fetches")
	// Metadata goes back to 1.0.0. The previous version is still on disk, so
	// nothing is downloaded (the source is empty: a fetch would fail).
	if code, log := h.apply("1.0.0", sha1, ""); code != 0 {
		t.Fatalf("rollback: %d %s", code, log)
	}
	if h.current() != "1.0.0" || h.lines("fetches") != fetches {
		t.Fatalf("current=%q fetches %d->%d", h.current(), fetches, h.lines("fetches"))
	}
	if h.lines("restarts") != 3 {
		t.Fatalf("restarts = %d, want 3", h.lines("restarts"))
	}
	// A kept version whose file was altered on disk is not trusted either.
	if err := os.WriteFile(filepath.Join(h.root, "2.0.0", "context"), []byte("tw0"), 0o755); err != nil {
		t.Fatal(err)
	}
	if code, _ := h.apply("2.0.0", sha2, ""); code == 0 || h.current() != "1.0.0" {
		t.Fatal("a kept version with a wrong hash must not be switched to")
	}
}

func TestUpdaterKeepsCurrentAndPreviousTwo(t *testing.T) {
	h := newHarness(t)
	for i := 1; i <= 5; i++ {
		v := "1.0." + strconv.Itoa(i)
		src, sha := h.artefact("a"+v, []byte("bin"+v))
		if code, log := h.apply(v, sha, src); code != 0 {
			t.Fatalf("%s: %d %s", v, code, log)
		}
	}
	var kept []string
	for _, m := range mustGlob(t, filepath.Join(h.root, "1.0.*")) {
		kept = append(kept, filepath.Base(m))
	}
	if len(kept) != 3 || h.current() != "1.0.5" {
		t.Fatalf("kept %v, current %q; want the newest three", kept, h.current())
	}
	for _, v := range []string{"1.0.3", "1.0.4", "1.0.5"} {
		if _, err := os.Stat(filepath.Join(h.root, v, "context")); err != nil {
			t.Errorf("%s was pruned", v)
		}
	}
}

func TestUpdaterRejectsMalformedMetadata(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("linux only")
	}
	for _, c := range []struct{ raw, want string }{
		{"none", "release_none"},
		{"", "release_none"},
		{"version=../../etc sha256=" + strings.Repeat("a", 64), "release_metadata_invalid"},
		{"version=1.0.0 sha256=NOTHEX", "release_metadata_invalid"},
		{"version=1.0.0", "release_metadata_invalid"},
	} {
		script := `source "$1"; meta() { printf '%s' "$RAW"; }; rc=0; read_release || rc=$?; echo "rc=$rc VERSION=$VERSION"`
		cmd := exec.Command("bash", "-c", script, "bash", updateScript(t))
		cmd.Env = append(os.Environ(), "RAW="+c.raw)
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(stderr.String(), c.want) || strings.Contains(string(out), "rc=0") {
			t.Errorf("%q: out %q log %q, want %s and a non-zero code", c.raw, out, stderr.String(), c.want)
		}
	}
}

func TestUpdaterNeverPutsTheTokenOnACommandLine(t *testing.T) {
	s := read(t, "infra/vm/context-update.sh")
	mustContain(t, "context-update", s, `curl -fsS --max-time 150 --max-filesize 268435456 -K -`, "sha256sum", "release_verify_failed", "mv -T")
	mustNotContain(t, "context-update", s, `Authorization: Bearer $token" "`, "--output-dir", "eval ")
	// Verification comes before the symlink switch.
	if strings.Index(s, "sha_ok \"$tmp/context\"") > strings.Index(s, `mv -T -- "$ROOT/current.new"`) {
		t.Error("the SHA-256 must be verified before /opt/context/current is switched")
	}
}

func TestReleasePathIsCIOnlyAndVerified(t *testing.T) {
	deploy := read(t, "scripts/deploy.sh")
	mustContain(t, "deploy.sh", deploy, "-trimpath", "-X main.version", "sha256sum", "gcloud artifacts generic upload",
		"gcloud compute instances add-metadata", "context-release=")
	mustNotContain(t, "deploy.sh", deploy, "compute ssh", "compute scp", "gcloud storage cp", "context-worker-update", "--tunnel-through-iap")
	wf := read(t, "github-workflows/deploy.yml")
	mustContain(t, "deploy.yml", wf, "environment: production", "refs/heads/main", "override_spend_cap", "instances describe", "TERMINATED", "STOPPING")
	// The spend-cap pre-check runs before anything is applied.
	if strings.Index(wf, "instances describe") > strings.Index(wf, "bash scripts/deploy.sh") {
		t.Error("the VM status pre-check must come before the deploy step")
	}
	vm := tfFiles(t)["vm.tf"]
	mustContain(t, "vm.tf", vm, `context-release = "none"`, "metadata[\"context-release\"]", `format        = "GENERIC"`)
}

func TestRunbookDocumentsOperationalProcedures(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(root(t), "docs/RUNBOOK.md"))
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, "RUNBOOK.md", string(b), "Memory budget", "Restore drill", "scratch disk", "re-pairing", "context pair",
		"Egress policy", "Rollback", "release_verify_failed", "compute.snapshots", "osAdminLogin")
}

// SA-438: the VM has a public IP, so what listens on it matters even behind
// deny-all ingress. Intent: only sshd (22) and the Ops Agent's own ports
// (20201 otelopscol, 20202 fluent-bit) listen on a non-loopback address;
// everything else is loopback. LLMNR (5355) and mDNS are turned off.
func TestListenerAllowList(t *testing.T) {
	s := read(t, "infra/vm/startup.sh.tftpl")

	// systemd-resolved must not answer LLMNR or mDNS on the network.
	mustContain(t, "startup resolved drop-in", s,
		"/etc/systemd/resolved.conf.d/", "[Resolve]", "LLMNR=no", "MulticastDNS=no",
		"systemctl restart systemd-resolved")

	// The allow-list is exactly 22, 20201 and 20202.
	m := regexp.MustCompile(`(?m)^LISTEN_ALLOW="([^"]*)"`).FindStringSubmatch(s)
	if m == nil {
		t.Fatal("startup: no LISTEN_ALLOW")
	}
	got := strings.Fields(m[1])
	sort.Strings(got)
	if strings.Join(got, " ") != "20201 20202 22" {
		t.Errorf("LISTEN_ALLOW = %q, want exactly 22 20201 20202", m[1])
	}

	// Run the startup script's own checker against the listeners seen on the
	// live VM before SA-438 (p3b-post-ss.txt). It must flag exactly LLMNR,
	// and pass sshd, the Ops Agent ports and every loopback listener.
	fn := regexp.MustCompile(`(?s)LISTEN_ALLOW="[^"]*"\n.*?unexpected_listeners\(\) \{.*?\n\}\n`).FindString(s)
	if fn == "" {
		t.Fatal("startup: no unexpected_listeners function")
	}
	observed := strings.Join([]string{
		"LISTEN 0 4096 127.0.0.54:53 0.0.0.0:*",
		"LISTEN 0 128 0.0.0.0:22 0.0.0.0:*",
		"LISTEN 0 4096 0.0.0.0:5355 0.0.0.0:*",
		"LISTEN 0 128 0.0.0.0:20202 0.0.0.0:*",
		"LISTEN 0 4096 127.0.0.53%lo:53 0.0.0.0:*",
		"LISTEN 0 20 127.0.0.1:25 0.0.0.0:*",
		"LISTEN 0 20 [::1]:25 [::]:*",
		"LISTEN 0 128 [::]:22 [::]:*",
		"LISTEN 0 4096 [::]:5355 [::]:*",
		"LISTEN 0 4096 *:20201 *:*",
		"LISTEN 0 4096 0.0.0.0:8080 0.0.0.0:*",
		"LISTEN 0 4096 10.0.0.5:5432 0.0.0.0:*",
	}, "\n") + "\n"
	cmd := exec.Command("bash", "-c", fn+"unexpected_listeners")
	cmd.Stdin = strings.NewReader(observed)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("unexpected_listeners: %v", err)
	}
	flagged := strings.Fields(string(out))
	sort.Strings(flagged)
	want := []string{"0.0.0.0:5355", "0.0.0.0:8080", "10.0.0.5:5432", "[::]:5355"}
	if strings.Join(flagged, " ") != strings.Join(want, " ") {
		t.Errorf("checker flagged %v, want %v", flagged, want)
	}
	mustContain(t, "startup listener check", s, "ss -ltnH", "WARNING: unexpected non-loopback listeners")

	// The worker itself listens on nothing unless WORKER_HEALTH_ADDR is set,
	// and then only on loopback.
	w := read(t, "infra/vm/context-worker.service")
	if m := regexp.MustCompile(`WORKER_HEALTH_ADDR=(\S*)`).FindStringSubmatch(w); m != nil &&
		!strings.HasPrefix(m[1], "127.") && !strings.HasPrefix(m[1], "[::1]") && !strings.HasPrefix(m[1], "localhost") {
		t.Errorf("context-worker.service: WORKER_HEALTH_ADDR=%s must be loopback", m[1])
	}
}
