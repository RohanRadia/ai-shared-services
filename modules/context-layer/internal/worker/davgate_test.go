package worker

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// metadataServer mimics the GCE metadata server for the one attribute.
// status 0 means "hang until the client gives up".
func metadataServer(t *testing.T, status int, body string) (*httptest.Server, *int) {
	t.Helper()
	hits := new(int)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*hits++
		if r.Header.Get("Metadata-Flavor") != "Google" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if status == 0 {
			<-r.Context().Done()
			return
		}
		w.Header().Set("Metadata-Flavor", "Google")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv, hits
}

func vmEnv(extra map[string]string) func(string) string {
	m := map[string]string{SecretsEnv: SecretsFromManager}
	for k, v := range extra {
		m[k] = v
	}
	return func(k string) string { return m[k] }
}

func gate(srv *httptest.Server, env func(string) string) DAVGate {
	return DAVGate{Getenv: env, URL: srv.URL + "/computeMetadata/v1/instance/attributes/" + DAVMetadataKey, Timeout: 200 * time.Millisecond}
}

// The pollers start on the VM only when the metadata attribute says "true";
// anything else, including a missing key or a dead metadata server, is off.
func TestDAVGateMetadataDecides(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"true", 200, "true", true},
		{"false", 200, "false", false},
		{"key not set (404)", 404, "", false},
		{"server error", 500, "true", false},
		{"not exactly true", 200, "TRUE-ish", false},
		{"timeout", 0, "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			srv, hits := metadataServer(t, c.status, c.body)
			if got := gate(srv, vmEnv(nil)).Enabled(context.Background()); got != c.want {
				t.Fatalf("Enabled = %v, want %v", got, c.want)
			}
			if *hits != 1 {
				t.Fatalf("metadata asked %d times, want 1", *hits)
			}
		})
	}
}

func TestDAVGateUnreachableIsOff(t *testing.T) {
	srv, _ := metadataServer(t, 200, "true")
	g := gate(srv, vmEnv(nil))
	srv.Close()
	if g.Enabled(context.Background()) {
		t.Fatal("unreachable metadata server enabled DAV")
	}
}

// DAV_ENABLED is the local/dev override and wins over metadata either way.
func TestDAVGateEnvOverride(t *testing.T) {
	on, hitsOn := metadataServer(t, 200, "true")
	if gate(on, vmEnv(map[string]string{DAVEnabledEnv: "false"})).Enabled(context.Background()) {
		t.Fatal("DAV_ENABLED=false must override metadata true")
	}
	off, hitsOff := metadataServer(t, 404, "")
	if !gate(off, vmEnv(map[string]string{DAVEnabledEnv: "true"})).Enabled(context.Background()) {
		t.Fatal("DAV_ENABLED=true must override a missing metadata key")
	}
	if *hitsOn+*hitsOff != 0 {
		t.Fatal("metadata server was asked although DAV_ENABLED was set")
	}
}

// Off the VM (no WORKER_SECRETS=secretmanager) the metadata server is never
// dialled, so local runs and tests stay hermetic; WORKER_METADATA forces it.
func TestDAVGateMetadataOnlyOnGCE(t *testing.T) {
	srv, hits := metadataServer(t, 200, "true")
	local := func(string) string { return "" }
	if gate(srv, local).Enabled(context.Background()) || *hits != 0 {
		t.Fatalf("local run asked the metadata server (hits=%d)", *hits)
	}
	if gate(srv, vmEnv(map[string]string{MetadataEnv: "off"})).Enabled(context.Background()) || *hits != 0 {
		t.Fatal("WORKER_METADATA=off still asked the metadata server")
	}
	forced := func(k string) string {
		if k == MetadataEnv {
			return "gce"
		}
		return ""
	}
	if !gate(srv, forced).Enabled(context.Background()) {
		t.Fatal("WORKER_METADATA=gce did not read the key")
	}
}

// The production URL names the key Terraform writes.
func TestDAVGateReadsTheTerraformKey(t *testing.T) {
	if !strings.HasSuffix(DAVMetadataURL, "/computeMetadata/v1/instance/attributes/context-dav-enabled") ||
		!strings.HasPrefix(DAVMetadataURL, "http://metadata.google.internal/") {
		t.Fatalf("DAVMetadataURL = %s", DAVMetadataURL)
	}
}

// The log line is an event name and the decision; never the metadata body.
func TestDAVGateLogsNoValues(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	srv, _ := metadataServer(t, 200, "true-but-secret-shaped-xyz")
	gate(srv, vmEnv(nil)).Enabled(context.Background())
	srv.Close()
	gate(srv, vmEnv(nil)).Enabled(context.Background())
	out := buf.String()
	if strings.Contains(out, "secret-shaped") || strings.Contains(out, "127.0.0.1") || strings.Contains(out, "refused") {
		t.Fatalf("dav gate log carries a value: %s", out)
	}
	for _, want := range []string{`"msg":"dav_gate"`, `"msg":"dav_gate_metadata_unavailable"`} {
		if !strings.Contains(out, want) {
			t.Fatalf("missing %s in %s", want, out)
		}
	}
}
