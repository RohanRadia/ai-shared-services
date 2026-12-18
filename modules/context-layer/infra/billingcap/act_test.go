package billingcap

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
)

const overBudget = `{"costAmount":35.5,"budgetAmount":35,"currencyCode":"GBP"}`

type recorder struct {
	mu    sync.Mutex
	calls []string
	// fail maps a path substring to a status code.
	fail map[string]int
	// policy is returned by getIamPolicy.
	policy string
	bodies map[string]string
}

func (r *recorder) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		r.mu.Lock()
		call := req.Method + " " + req.URL.Path
		r.calls = append(r.calls, call)
		if r.bodies == nil {
			r.bodies = map[string]string{}
		}
		r.bodies[call] = string(body)
		r.mu.Unlock()
		for sub, code := range r.fail {
			if strings.Contains(req.URL.Path, sub) {
				http.Error(w, "forced", code)
				return
			}
		}
		if strings.HasSuffix(req.URL.Path, ":getIamPolicy") {
			_, _ = io.WriteString(w, r.policy)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	})
}

func (r *recorder) index(sub string) int {
	for i, c := range r.calls {
		if strings.Contains(c, sub) {
			return i
		}
	}
	return -1
}

const publicPolicy = `{"etag":"abc","bindings":[
 {"role":"roles/run.invoker","members":["allUsers"]},
 {"role":"roles/run.admin","members":["user:owner@example.com"]}]}`

func newRec(t *testing.T, fail map[string]int) (*recorder, *Stopper, func()) {
	r := &recorder{fail: fail, policy: publicPolicy}
	srv := httptest.NewServer(r.handler(t))
	return r, testStopper(srv, false), srv.Close
}

func enabledCfg() Config { return Config{Enabled: true} }

func TestBelowBudgetAndAlertOnlyDoNothing(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload string
		cfg     Config
	}{
		{"20 of 35", `{"costAmount":20,"budgetAmount":35}`, enabledCfg()},
		{"over budget but not enabled (default)", overBudget, Config{}},
		{"over budget, unlink flag without enable", overBudget, Config{DisableBilling: true}},
	} {
		r, stop, done := newRec(t, nil)
		if err := Handle(context.Background(), []byte(tc.payload), tc.cfg, stop); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if len(r.calls) != 0 {
			t.Errorf("%s: unexpected calls %v", tc.name, r.calls)
		}
		done()
	}
}

func TestHandleMalformedIsAcked(t *testing.T) {
	r, stop, done := newRec(t, nil)
	defer done()
	if err := Handle(context.Background(), []byte("nope"), enabledCfg(), stop); err != nil || len(r.calls) != 0 {
		t.Fatalf("err=%v calls=%v", err, r.calls)
	}
}

func TestStopSpendOrderVMFirstAndNoBillingUnlink(t *testing.T) {
	r, stop, done := newRec(t, nil)
	defer done()
	if err := Handle(context.Background(), []byte(overBudget), enabledCfg(), stop); err != nil {
		t.Fatal(err)
	}
	vm, mcp, sched := r.index("/instances/context-bridge/stop"), r.index(":setIamPolicy"), r.index("housekeeping-observe:pause")
	if vm != 0 || !(vm < mcp && mcp < sched) {
		t.Fatalf("order wrong: %v", r.calls)
	}
	if r.index("housekeeping-retain:pause") < 0 {
		t.Errorf("second scheduler job not paused: %v", r.calls)
	}
	if r.index("billingInfo") >= 0 {
		t.Errorf("billing unlinked without opt-in")
	}
	// Only the public member goes; the owner binding stays.
	body := r.bodies["POST /v2/projects/p/locations/europe-west2/services/context-mcp:setIamPolicy"]
	if strings.Contains(body, "allUsers") || !strings.Contains(body, "user:owner@example.com") || !strings.Contains(body, `"etag":"abc"`) {
		t.Errorf("policy body = %s", body)
	}
	for _, c := range r.calls {
		if c[:5] == "PATCH" || strings.Contains(r.bodies[c], "maxInstanceCount") {
			t.Errorf("must not patch Cloud Run scaling: %s", c)
		}
	}
}

// (a) The MCP step 403s: the VM was already stopped first, the schedulers still
// run, and an error comes back so Pub/Sub retries.
func TestMCPFailureStillStopsVMAndPausesSchedulers(t *testing.T) {
	r, stop, done := newRec(t, map[string]int{"/services/": http.StatusForbidden})
	defer done()
	err := Handle(context.Background(), []byte(overBudget), enabledCfg(), stop)
	if err == nil || !strings.Contains(err.Error(), "mcp_offline") {
		t.Fatalf("err = %v", err)
	}
	if r.index("/instances/context-bridge/stop") != 0 {
		t.Errorf("VM not stopped first: %v", r.calls)
	}
	if r.index("housekeeping-observe:pause") < 0 {
		t.Errorf("schedulers skipped after MCP failure: %v", r.calls)
	}
}

// (b) The VM stop fails: MCP and schedulers still run.
func TestVMFailureStillRunsLaterSteps(t *testing.T) {
	r, stop, done := newRec(t, map[string]int{"/instances/": http.StatusForbidden})
	defer done()
	err := Handle(context.Background(), []byte(overBudget), enabledCfg(), stop)
	if err == nil || !strings.Contains(err.Error(), "stop_vm") {
		t.Fatalf("err = %v", err)
	}
	if r.index(":setIamPolicy") < 0 || r.index("housekeeping-retain:pause") < 0 {
		t.Errorf("later steps skipped: %v", r.calls)
	}
}

func TestIdempotentSteps(t *testing.T) {
	r, stop, done := newRec(t, map[string]int{"/instances/": http.StatusNotFound, "jobs/": http.StatusNotFound})
	defer done()
	r.policy = `{"etag":"x","bindings":[{"role":"roles/run.invoker","members":["serviceAccount:a@b"]}]}`
	if err := Handle(context.Background(), []byte(overBudget), enabledCfg(), stop); err != nil {
		t.Fatalf("missing VM/jobs and no public invoker must succeed: %v", err)
	}
	if r.index(":setIamPolicy") >= 0 {
		t.Errorf("policy rewritten although nothing public: %v", r.calls)
	}
}

func TestDryRunChangesNothing(t *testing.T) {
	r, stop, done := newRec(t, nil)
	defer done()
	stop.DryRun = true
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	if err := Handle(context.Background(), []byte(overBudget), Config{Enabled: true, DryRun: true}, stop); err != nil {
		t.Fatal(err)
	}
	// Zero API calls of any kind, so zero writes.
	if len(r.calls) != 0 {
		t.Errorf("dry run made calls: %v", r.calls)
	}
	// The three intended actions are logged, as dry_run, in this order.
	logs := buf.String()
	last := -1
	for _, step := range []string{"stop_vm", "mcp_offline", "pause_schedulers"} {
		i := strings.Index(logs, "step="+step+" result=dry_run")
		if i < 0 {
			t.Fatalf("step %s not logged as dry_run:\n%s", step, logs)
		}
		if i < last {
			t.Errorf("step %s logged out of order:\n%s", step, logs)
		}
		last = i
	}
	if strings.Contains(logs, "unlink_billing") {
		t.Errorf("dry run mentions unlinking billing without opt-in:\n%s", logs)
	}
}

func TestPerMessageDryRunChangesNothing(t *testing.T) {
	r, stop, done := newRec(t, nil)
	defer done()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	defer slog.SetDefault(old)
	payload := `{"costAmount":40,"budgetAmount":35,"currencyCode":"GBP","dryRun":true}`
	if err := Handle(context.Background(), []byte(payload), Config{Enabled: true}, stop); err != nil {
		t.Fatal(err)
	}
	if len(r.calls) != 0 {
		t.Errorf("per-message dry run made calls: %v", r.calls)
	}
	logs := buf.String()
	if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "action=stop_spend") {
		t.Fatalf("decision was not logged at WARN: %s", logs)
	}
	if !strings.Contains(logs, "dry_run=true") || !strings.Contains(logs, "cost=40") {
		t.Fatalf("decision log missing cost/dry_run: %s", logs)
	}
	for _, step := range []string{"stop_vm", "mcp_offline", "pause_schedulers"} {
		if !strings.Contains(logs, "step="+step+" result=dry_run") {
			t.Fatalf("step %s not logged as dry_run:\n%s", step, logs)
		}
	}
}

func TestUnlinkRefusedUnlessOptedIn(t *testing.T) {
	r, stop, done := newRec(t, nil)
	defer done()
	if err := stop.DisableBilling(context.Background()); err == nil {
		t.Fatal("unlink allowed without opt-in")
	}
	if len(r.calls) != 0 {
		t.Errorf("calls: %v", r.calls)
	}
	stop.AllowDisable = true
	if err := Handle(context.Background(), []byte(overBudget), Config{Enabled: true, DisableBilling: true}, stop); err != nil {
		t.Fatal(err)
	}
	if r.index("billingInfo") < 0 || r.index("billingInfo") < r.index("housekeeping-retain:pause") {
		t.Errorf("unlink should come last: %v", r.calls)
	}
}

func TestConfigDefaultsAreOff(t *testing.T) {
	c := ConfigFromEnv(func(string) string { return "" })
	if c.Enabled || c.DryRun || c.DisableBilling {
		t.Fatalf("%+v", c)
	}
	if len(c.Jobs) != 2 || c.MCPService != "context-mcp" || c.Instance != "context-bridge" {
		t.Fatalf("%+v", c)
	}
}

func testStopper(srv *httptest.Server, allow bool) *Stopper {
	return &Stopper{
		Project:       "p",
		Region:        "europe-west2",
		Zone:          "europe-west2-a",
		Instance:      "context-bridge",
		MCPService:    "context-mcp",
		Jobs:          []string{"housekeeping-observe", "housekeeping-retain"},
		AllowDisable:  allow,
		Token:         func(context.Context) (string, error) { return "test-token", nil },
		HTTP:          srv.Client(),
		ComputeBase:   srv.URL,
		SchedulerBase: srv.URL,
		RunBase:       srv.URL,
		BillingBase:   srv.URL,
	}
}

func TestDecisionWritesCloudLoggingWarningJSON(t *testing.T) {
	_, stop, done := newRec(t, nil)
	defer done()
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = pw
	handleErr := Handle(context.Background(), []byte(overBudget), Config{Enabled: true, DryRun: true}, stop)
	pw.Close()
	os.Stdout = old
	if handleErr != nil {
		t.Fatal(handleErr)
	}
	out, err := io.ReadAll(pr)
	pr.Close()
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]string
	if err := json.Unmarshal(bytes.TrimSpace(out), &rec); err != nil {
		t.Fatalf("stdout is not Cloud Logging JSON: %q err=%v", out, err)
	}
	if rec["severity"] != "WARNING" {
		t.Fatalf("severity=%q want WARNING body=%v", rec["severity"], rec)
	}
	msg := rec["message"]
	for _, want := range []string{"cost=35.5", "threshold=35", "currency=GBP", "dry_run=true", "action=stop_spend"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message missing %q: %s", want, msg)
		}
	}
}

// The function environment must carry the project. Cloud Functions gen2 on the
// Go runtime sets neither GOOGLE_CLOUD_PROJECT nor GCP_PROJECT, so billing.tf
// has to (internal/fit checks that). An empty project makes StopSpend fail
// before any step, in dry-run and for real.
func TestProjectFromEnv(t *testing.T) {
	get := func(m map[string]string) func(string) string {
		return func(k string) string { return m[k] }
	}
	if p := ConfigFromEnv(get(map[string]string{"GOOGLE_CLOUD_PROJECT": "proj-a"})).Project; p != "proj-a" {
		t.Fatalf("GOOGLE_CLOUD_PROJECT not read: %q", p)
	}
	if p := ConfigFromEnv(get(map[string]string{"GCP_PROJECT": "proj-b"})).Project; p != "proj-b" {
		t.Fatalf("GCP_PROJECT fallback not read: %q", p)
	}
	if p := ConfigFromEnv(get(nil)).Project; p != "" {
		t.Fatalf("expected an empty project with no env, got %q", p)
	}
}

func TestStopSpendFailsWhenProjectEnvEmptyAndPassesWhenSet(t *testing.T) {
	for _, dry := range []bool{true, false} {
		env := map[string]string{"BILLING_CAP_ENABLED": "true", "BILLING_CAP_DRY_RUN": "false"}
		if dry {
			env["BILLING_CAP_DRY_RUN"] = "true"
		}
		get := func(k string) string { return env[k] }

		// Empty project: fails, naming the cause.
		cfg := ConfigFromEnv(get)
		err := Handle(context.Background(), []byte(overBudget), cfg, NewStopper(cfg))
		if err == nil || !strings.Contains(err.Error(), "project is empty") {
			t.Fatalf("dry=%v: want a project-is-empty error, got %v", dry, err)
		}

		// Project set (dry-run only: a live run would call the real APIs).
		if !dry {
			continue
		}
		env["GOOGLE_CLOUD_PROJECT"] = "proj-a"
		cfg = ConfigFromEnv(get)
		if err := Handle(context.Background(), []byte(overBudget), cfg, NewStopper(cfg)); err != nil {
			t.Fatalf("dry-run with the project set must succeed: %v", err)
		}
	}
}
