package worker

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func notesEmbedderGate(url string, env func(string) string) NotesEmbedderGate {
	return NotesEmbedderGate{Getenv: env, URL: url, Timeout: 200 * time.Millisecond}
}

func TestNotesEmbedderGateMetadata(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		status int
		body   string
		want   string
	}{
		{http.StatusOK, "vertex", NotesEmbedderVertex},
		{http.StatusOK, "hash", NotesEmbedderHash},
		{http.StatusOK, "VERTEX", NotesEmbedderVertex},
		{http.StatusOK, "", NotesEmbedderHash},
		{http.StatusNotFound, "", NotesEmbedderHash},
		{http.StatusInternalServerError, "vertex", NotesEmbedderHash},
		{0, "", NotesEmbedderHash},
		{http.StatusOK, "openai", "openai"}, // fail closed at NewEmbedder
	} {
		srv, _ := metadataServer(t, tc.status, tc.body)
		got, _ := notesEmbedderGate(srv.URL, vmEnv(nil)).Name(ctx)
		if got != tc.want {
			t.Errorf("status %d body %q: got %q, want %q", tc.status, tc.body, got, tc.want)
		}
	}
}

func TestNotesEmbedderGateEnvWinsAndOffVMIsHash(t *testing.T) {
	ctx := context.Background()
	srv, hits := metadataServer(t, http.StatusOK, "vertex")
	got, from := notesEmbedderGate(srv.URL, vmEnv(map[string]string{NotesEmbedderEnv: "hash"})).Name(ctx)
	if got != NotesEmbedderHash || from != "env" {
		t.Errorf("NOTES_EMBEDDER=hash must win over metadata vertex, got %q from %q", got, from)
	}
	got, from = notesEmbedderGate(srv.URL, vmEnv(map[string]string{NotesEmbedderEnv: "vertex"})).Name(ctx)
	if got != NotesEmbedderVertex || from != "env" {
		t.Errorf("NOTES_EMBEDDER=vertex must win, got %q from %q", got, from)
	}
	if *hits != 0 {
		t.Errorf("metadata asked %d times despite the env override", *hits)
	}
	got, from = notesEmbedderGate(srv.URL, func(string) string { return "" }).Name(ctx)
	if got != NotesEmbedderHash || from != "default" {
		t.Errorf("off the VM with no env, embedder must be hash, got %q from %q", got, from)
	}
	if NotesEmbedderMetadataKey != "context-notes-embedder" {
		t.Errorf("key %q", NotesEmbedderMetadataKey)
	}
}
