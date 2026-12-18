// Package agentbox is a guard for commands that must never run on a machine agents drive
// (MS-10 AC18, SA-RPT-46 M5): passkey enrolment and revocation, and ctx-approve.
//
// The documented rule is "never run these on the agent box". This guard is defence in
// depth: it refuses when it can see a known marker of an agent-driven machine. It cannot
// prove a machine is safe, and an empty result is not a promise. The marker list is
// explicit and tested; adding to it is cheap, removing from it needs a recorded reason.
package agentbox

import (
	"os"
	"os/user"
	"strings"
)

// EnvMarkers are environment variables that agent runtimes set. Presence of any
// (even empty-valued) is a marker.
var EnvMarkers = []string{
	"CLAUDECODE", "CLAUDE_CODE_ENTRYPOINT", "CURSOR_AGENT", "AI_AGENT", "CODEX_SANDBOX", "GEMINI_CLI",
}

// EnvPrefixMarkers are variable-name prefixes: any variable starting with one is a marker.
var EnvPrefixMarkers = []string{"GROK_BOT"}

// UserMarkers are login names of the agent box.
var UserMarkers = []string{"box"}

// HomeMarkers are home-directory prefixes of the agent box.
var HomeMarkers = []string{"/home/box"}

// PathMarkers are paths that exist on the agent box.
var PathMarkers = []string{"/workspace"}

// Probe is what the guard looks at. Production uses OS(); tests inject.
type Probe struct {
	Environ func() []string
	User    func() string
	Home    func() string
	Exists  func(path string) bool
}

// OS probes the real machine.
func OS() Probe {
	return Probe{
		Environ: os.Environ,
		User: func() string {
			if u, err := user.Current(); err == nil {
				return u.Username
			}
			return os.Getenv("USER")
		},
		Home: func() string { h, _ := os.UserHomeDir(); return h },
		Exists: func(p string) bool {
			_, err := os.Stat(p)
			return err == nil
		},
	}
}

// Markers returns the names of every agent-box marker found. The names are fixed
// labels, never values (an environment value could be a secret).
func Markers(p Probe) []string {
	var out []string
	for _, kv := range p.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		for _, m := range EnvMarkers {
			if name == m {
				out = append(out, "env:"+m)
			}
		}
		for _, pre := range EnvPrefixMarkers {
			if strings.HasPrefix(name, pre) {
				out = append(out, "env:"+pre+"*")
			}
		}
	}
	u := p.User()
	for _, m := range UserMarkers {
		if u == m {
			out = append(out, "user:"+m)
		}
	}
	h := p.Home()
	for _, m := range HomeMarkers {
		if h == m || strings.HasPrefix(h, m+"/") {
			out = append(out, "home:"+m)
		}
	}
	for _, m := range PathMarkers {
		if p.Exists(m) {
			out = append(out, "path:"+m)
		}
	}
	return dedupe(out)
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}
