package main

import (
	"testing"

	"github.com/example-org/ai-context-layer/internal/bridge"
	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/worker"
)

func taskNames(cfg config.Config) map[string]bool {
	sup := worker.New()
	registerSyncTasks(sup, cfg, worker.NewVitals(), bridge.NewChatNames())
	out := map[string]bool{}
	for _, s := range sup.Statuses() {
		out[s.Name] = true
	}
	return out
}

// SA-407: calendar and contacts are off unless DAV_ENABLED is true, and mail
// does not depend on the flag.
func TestDAVEnabledGatesDAVTasks(t *testing.T) {
	t.Setenv("DAV_ENABLED", "")
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.DAVEnabled {
		t.Fatal("DAV_ENABLED must default to false")
	}
	got := taskNames(cfg)
	if got["dav-poll"] {
		t.Fatal("dav-poll started with DAV_ENABLED unset")
	}
	for _, want := range []string{"imap-idle", "sync-now", "processor"} {
		if !got[want] {
			t.Fatalf("%s must still start without DAV", want)
		}
	}

	t.Setenv("DAV_ENABLED", "false")
	cfg, _ = config.Load()
	if taskNames(cfg)["dav-poll"] {
		t.Fatal("dav-poll started with DAV_ENABLED=false")
	}

	t.Setenv("DAV_ENABLED", "true")
	cfg, _ = config.Load()
	if !taskNames(cfg)["dav-poll"] {
		t.Fatal("dav-poll missing with DAV_ENABLED=true")
	}
}
