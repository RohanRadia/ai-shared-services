package agentbox

import (
	"slices"
	"testing"
)

func probe(env []string, user, home string, paths ...string) Probe {
	return Probe{
		Environ: func() []string { return env },
		User:    func() string { return user },
		Home:    func() string { return home },
		Exists:  func(p string) bool { return slices.Contains(paths, p) },
	}
}

// AC18: a clean off-box machine has no marker.
func TestCleanMachineHasNoMarker(t *testing.T) {
	if m := Markers(probe([]string{"PATH=/usr/bin", "HOME=/Users/owner"}, "owner", "/Users/owner")); len(m) != 0 {
		t.Fatalf("markers %v", m)
	}
}

// AC18: every listed marker, alone, is enough.
func TestEachMarkerAloneRefuses(t *testing.T) {
	for _, e := range EnvMarkers {
		if len(Markers(probe([]string{e + "="}, "owner", "/Users/owner"))) == 0 {
			t.Errorf("env %s is not a marker", e)
		}
	}
	if len(Markers(probe([]string{"GROK_BOT_NAME=x"}, "owner", "/Users/owner"))) == 0 {
		t.Error("GROK_BOT* is not a marker")
	}
	if len(Markers(probe(nil, "box", "/Users/owner"))) == 0 {
		t.Error("user box is not a marker")
	}
	if len(Markers(probe(nil, "owner", "/home/box/x"))) == 0 {
		t.Error("home /home/box is not a marker")
	}
	if len(Markers(probe(nil, "owner", "/Users/owner", "/workspace"))) == 0 {
		t.Error("/workspace is not a marker")
	}
}

// Marker names are labels: an environment value never appears in the result.
func TestMarkersNeverCarryValues(t *testing.T) {
	m := Markers(probe([]string{"CLAUDECODE=sk-secret-value"}, "owner", "/Users/owner"))
	for _, s := range m {
		if s != "env:CLAUDECODE" {
			t.Fatalf("unexpected marker %q", s)
		}
	}
}
