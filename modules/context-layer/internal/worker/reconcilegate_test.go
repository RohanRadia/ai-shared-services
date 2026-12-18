package worker

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func reconcileGate(url string, env func(string) string) ReconcileGate {
	return ReconcileGate{Getenv: env, URL: url, Timeout: 200 * time.Millisecond}
}

func TestReconcileGateMetadata(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{http.StatusOK, "true", true},
		{http.StatusOK, "false", false},
		{http.StatusOK, "TRUE", false},
		{http.StatusNotFound, "", false},
		{http.StatusInternalServerError, "true", false},
		{0, "", false},
	} {
		srv, _ := metadataServer(t, tc.status, tc.body)
		if got := reconcileGate(srv.URL, vmEnv(nil)).Enabled(ctx); got != tc.want {
			t.Errorf("status %d body %q: got %v, want %v", tc.status, tc.body, got, tc.want)
		}
	}
}

func TestReconcileGateEnvWinsAndOffVMIsOff(t *testing.T) {
	ctx := context.Background()
	srv, hits := metadataServer(t, http.StatusOK, "true")
	if reconcileGate(srv.URL, vmEnv(map[string]string{ReconcileEnabledEnv: "false"})).Enabled(ctx) {
		t.Error("RECONCILE_ENABLED=false must win over metadata true")
	}
	if !reconcileGate(srv.URL, vmEnv(map[string]string{ReconcileEnabledEnv: "on"})).Enabled(ctx) {
		t.Error("RECONCILE_ENABLED=on must enable")
	}
	if *hits != 0 {
		t.Errorf("metadata asked %d times despite the env override", *hits)
	}
	if reconcileGate(srv.URL, func(string) string { return "" }).Enabled(ctx) {
		t.Error("off the VM with no env, reconcile must be off")
	}
	if ReconcileMetadataKey != "context-reconcile-enabled" {
		t.Errorf("key %q", ReconcileMetadataKey)
	}
}
