package billingcap

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Stopper calls the Google APIs that halt spend. It does not log response bodies.
type Stopper struct {
	Project       string
	Region        string
	Zone          string
	Instance      string
	MCPService    string
	Jobs          []string
	AllowDisable  bool
	DryRun        bool
	Token         func(ctx context.Context) (string, error)
	HTTP          *http.Client
	ComputeBase   string
	SchedulerBase string
	RunBase       string
	BillingBase   string
}

// Config is the operator's choice, read from the function environment.
type Config struct {
	Project    string
	Region     string
	Zone       string
	Instance   string
	MCPService string
	Jobs       []string
	// Enabled is the explicit opt-in. false (the default) means a trip is logged
	// and nothing is stopped.
	Enabled bool
	// DryRun logs each step that would run and changes nothing.
	DryRun bool
	// DisableBilling unlinks billing after the stop. Needs Enabled as well.
	DisableBilling bool
}

// ConfigFromEnv reads the function environment. Every switch is off unless its
// variable is true, 1, or yes.
func ConfigFromEnv(getenv func(string) string) Config {
	def := func(k, d string) string {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
		return d
	}
	project := getenv("GOOGLE_CLOUD_PROJECT")
	if project == "" {
		project = getenv("GCP_PROJECT")
	}
	var jobs []string
	for _, j := range strings.Split(def("BILLING_CAP_SCHEDULER_JOBS", "housekeeping-observe,housekeeping-retain"), ",") {
		if j = strings.TrimSpace(j); j != "" {
			jobs = append(jobs, j)
		}
	}
	return Config{
		Project:        project,
		Region:         def("BILLING_CAP_REGION", "europe-west2"),
		Zone:           def("BRIDGE_ZONE", "europe-west2-a"),
		Instance:       def("BRIDGE_INSTANCE", "context-bridge"),
		MCPService:     def("BILLING_CAP_MCP_SERVICE", "context-mcp"),
		Jobs:           jobs,
		Enabled:        envBool(getenv("BILLING_CAP_ENABLED")),
		DryRun:         envBool(getenv("BILLING_CAP_DRY_RUN")),
		DisableBilling: envBool(getenv("BILLING_CAP_DISABLE_BILLING")),
	}
}

func envBool(v string) bool {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "true", "yes":
		return true
	default:
		return false
	}
}

// logDecision writes the kill-switch decision twice: slog.Warn for tests and
// local runs, and a Cloud Logging JSON line on stdout with severity WARNING.
// Cloud Run only assigns severity when the line is structured JSON; a plain
// text slog line can land in stderr with no severity (RT-09 / PR #13).
func logDecision(n Notification, action Action, reason string, dryRun bool) {
	slog.Warn("billing-cap", "action", action, "reason", reason, "dry_run", dryRun, "cost", n.CostAmount, "budget", n.BudgetAmount, "currency", n.CurrencyCode)
	msg := fmt.Sprintf("Budget decision cost=%v threshold=%v currency=%s dry_run=%t action=%s",
		n.CostAmount, n.BudgetAmount, n.CurrencyCode, dryRun, action)
	line, err := json.Marshal(map[string]string{"severity": "WARNING", "message": msg})
	if err != nil {
		return
	}
	_, _ = os.Stdout.Write(append(line, '\n'))
}

// NewStopper builds a stopper for the real APIs.
func NewStopper(cfg Config) *Stopper {
	return &Stopper{
		Project:       cfg.Project,
		Region:        cfg.Region,
		Zone:          cfg.Zone,
		Instance:      cfg.Instance,
		MCPService:    cfg.MCPService,
		Jobs:          cfg.Jobs,
		AllowDisable:  cfg.DisableBilling,
		DryRun:        cfg.DryRun,
		Token:         metadataToken,
		HTTP:          &http.Client{Timeout: 30 * time.Second},
		ComputeBase:   "https://compute.googleapis.com",
		SchedulerBase: "https://cloudscheduler.googleapis.com",
		RunBase:       "https://run.googleapis.com",
		BillingBase:   "https://cloudbilling.googleapis.com",
	}
}

// Handle applies one budget payload. A payload that does not parse is acked so
// Pub/Sub does not retry it. A stop that fails is returned so Pub/Sub retries.
func Handle(ctx context.Context, payload []byte, cfg Config, stop *Stopper) error {
	n, err := BudgetFromPayload(payload)
	if err != nil {
		return nil
	}
	if n.DryRun {
		cfg.DryRun = true
		if stop != nil {
			stop.DryRun = true
		}
	}
	action, reason := Decide(n, cfg.Enabled, cfg.DisableBilling)
	logDecision(n, action, reason, cfg.DryRun)
	switch action {
	case ActionNone, ActionAlertOnly:
		return nil
	case ActionStopSpend:
		return stop.StopSpend(ctx)
	case ActionDisableBilling:
		stopErr := stop.StopSpend(ctx)
		// Unlinking is not skipped because a step failed: the owner opted in, and
		// the failures are still returned so the message is retried.
		return errors.Join(stopErr, stop.DisableBilling(ctx))
	default:
		return fmt.Errorf("unknown billing-cap action %s", action)
	}
}

// StopSpend runs three independent steps in order: the VM first (the spend that
// matters), then MCP, then the schedulers. A failing step never prevents the
// next. Every step is logged, and all failures are returned together so Pub/Sub
// retries. Each step is idempotent.
func (s *Stopper) StopSpend(ctx context.Context) error {
	if s.Project == "" {
		return fmt.Errorf("billing-cap project is empty")
	}
	steps := []struct {
		name string
		run  func(context.Context) error
	}{
		{"stop_vm", s.stopInstance},
		{"mcp_offline", s.takeMCPOffline},
		{"pause_schedulers", s.pauseSchedulerJobs},
	}
	var errs []error
	for _, st := range steps {
		if s.DryRun {
			slog.Warn("billing-cap step", "step", st.name, "result", "dry_run")
			continue
		}
		if err := st.run(ctx); err != nil {
			slog.Error("billing-cap step", "step", st.name, "result", "error", "err", err)
			errs = append(errs, fmt.Errorf("%s: %w", st.name, err))
			continue
		}
		slog.Warn("billing-cap step", "step", st.name, "result", "ok")
	}
	return errors.Join(errs...)
}

// DisableBilling unlinks the project. It refuses when AllowDisable is false,
// which is the default, so a code bug cannot unlink billing on its own.
func (s *Stopper) DisableBilling(ctx context.Context) error {
	if !s.AllowDisable {
		return fmt.Errorf("billing unlink is not enabled")
	}
	if s.DryRun {
		slog.Warn("billing-cap step", "step", "unlink_billing", "result", "dry_run")
		return nil
	}
	endpoint := s.BillingBase + "/v1/projects/" + url.PathEscape(s.Project) + "/billingInfo"
	status, _, err := s.do(ctx, http.MethodPut, endpoint, []byte(`{"billingAccountName":""}`))
	if err != nil {
		return fmt.Errorf("unlink billing: %w", err)
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("unlink billing: status %d", status)
	}
	return nil
}

// pauseSchedulerJobs pauses the named jobs only (the two housekeeping jobs by
// default). A missing or already paused job is success.
func (s *Stopper) pauseSchedulerJobs(ctx context.Context) error {
	var errs []error
	for _, job := range s.Jobs {
		endpoint := fmt.Sprintf("%s/v1/projects/%s/locations/%s/jobs/%s:pause", s.SchedulerBase, url.PathEscape(s.Project), url.PathEscape(s.Region), url.PathEscape(job))
		status, body, err := s.do(ctx, http.MethodPost, endpoint, []byte("{}"))
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("pause scheduler job %s: %w", job, err))
		case status == http.StatusNotFound, status == http.StatusConflict:
		case status == http.StatusBadRequest && strings.Contains(strings.ToLower(string(body)), "paused"):
		case status < 200 || status >= 300:
			errs = append(errs, fmt.Errorf("pause scheduler job %s: status %d", job, status))
		}
	}
	return errors.Join(errs...)
}

// takeMCPOffline removes allUsers and allAuthenticatedUsers from the MCP
// service's roles/run.invoker binding. That edits the IAM policy only: there is
// no new revision, so iam.serviceAccounts.actAs is not needed. It deliberately
// does not set template.scaling.maxInstanceCount to 0, which Cloud Run reads as
// the default of 100, not as "off".
func (s *Stopper) takeMCPOffline(ctx context.Context) error {
	if s.MCPService == "" {
		return nil
	}
	resource := fmt.Sprintf("projects/%s/locations/%s/services/%s", url.PathEscape(s.Project), url.PathEscape(s.Region), url.PathEscape(s.MCPService))
	status, body, err := s.do(ctx, http.MethodGet, s.RunBase+"/v2/"+resource+":getIamPolicy", nil)
	if err != nil {
		return fmt.Errorf("get mcp iam policy: %w", err)
	}
	if status == http.StatusNotFound {
		return nil
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("get mcp iam policy: status %d", status)
	}
	var policy map[string]any
	if err := json.Unmarshal(body, &policy); err != nil {
		return fmt.Errorf("get mcp iam policy: %w", err)
	}
	changed := false
	bindings, _ := policy["bindings"].([]any)
	kept := make([]any, 0, len(bindings))
	for _, b := range bindings {
		bm, ok := b.(map[string]any)
		if !ok {
			kept = append(kept, b)
			continue
		}
		members, _ := bm["members"].([]any)
		var ms []any
		for _, m := range members {
			if str, _ := m.(string); str == "allUsers" || str == "allAuthenticatedUsers" {
				changed = true
				continue
			}
			ms = append(ms, m)
		}
		if len(ms) == 0 {
			continue
		}
		bm["members"] = ms
		kept = append(kept, bm)
	}
	if !changed {
		return nil
	}
	policy["bindings"] = kept
	out, err := json.Marshal(map[string]any{"policy": policy})
	if err != nil {
		return fmt.Errorf("set mcp iam policy: %w", err)
	}
	status, _, err = s.do(ctx, http.MethodPost, s.RunBase+"/v2/"+resource+":setIamPolicy", out)
	if err != nil {
		return fmt.Errorf("set mcp iam policy: %w", err)
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("set mcp iam policy: status %d", status)
	}
	return nil
}

func (s *Stopper) stopInstance(ctx context.Context) error {
	if s.Instance == "" {
		return nil
	}
	endpoint := fmt.Sprintf("%s/compute/v1/projects/%s/zones/%s/instances/%s/stop", s.ComputeBase, url.PathEscape(s.Project), url.PathEscape(s.Zone), url.PathEscape(s.Instance))
	status, body, err := s.do(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return fmt.Errorf("stop bridge: %w", err)
	}
	if status == http.StatusNotFound {
		return nil
	}
	if status == http.StatusBadRequest && alreadyStopped(body) {
		return nil
	}
	if status < 200 || status >= 300 {
		return fmt.Errorf("stop bridge: status %d", status)
	}
	return nil
}

func alreadyStopped(body []byte) bool {
	text := strings.ToLower(string(body))
	return strings.Contains(text, "already") || strings.Contains(text, "terminated")
}

func (s *Stopper) do(ctx context.Context, method, endpoint string, body []byte) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if s.Token != nil {
		tok, err := s.Token(ctx)
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	client := s.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, respBody, nil
}

func metadataToken(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token", nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("metadata token: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return "", fmt.Errorf("metadata token: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("metadata token: status %d", resp.StatusCode)
	}
	var parsed struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("metadata token: %w", err)
	}
	if parsed.AccessToken == "" {
		return "", fmt.Errorf("metadata token: empty")
	}
	return parsed.AccessToken, nil
}
