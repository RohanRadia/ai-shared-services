package worker

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func notesGate(url string, env func(string) string) NotesGate {
	return NotesGate{Getenv: env, URL: url, Timeout: 200 * time.Millisecond}
}

func TestNotesGateMetadata(t *testing.T) {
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
		if got := notesGate(srv.URL, vmEnv(nil)).Enabled(ctx); got != tc.want {
			t.Errorf("status %d body %q: got %v, want %v", tc.status, tc.body, got, tc.want)
		}
	}
}

func TestNotesGateEnvWinsAndOffVMIsOff(t *testing.T) {
	ctx := context.Background()
	srv, hits := metadataServer(t, http.StatusOK, "true")
	if notesGate(srv.URL, vmEnv(map[string]string{NotesEnabledEnv: "false"})).Enabled(ctx) {
		t.Error("NOTES_ENABLED=false must win over metadata true")
	}
	if !notesGate(srv.URL, vmEnv(map[string]string{NotesEnabledEnv: "on"})).Enabled(ctx) {
		t.Error("NOTES_ENABLED=on must enable")
	}
	if *hits != 0 {
		t.Errorf("metadata asked %d times despite the env override", *hits)
	}
	if notesGate(srv.URL, func(string) string { return "" }).Enabled(ctx) {
		t.Error("off the VM with no env, notes must be off")
	}
	if NotesMetadataKey != "context-notes-enabled" {
		t.Errorf("key %q", NotesMetadataKey)
	}
}
