package tidyup

import (
	"bufio"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"
)

// Notice is one observe notice: a JSON line on stderr and in the notices
// file, read by the Monday digest. It carries codes and counts only, never
// note text.
type Notice struct {
	Time   time.Time `json:"time"`
	RunID  string    `json:"run_id"`
	Kind   string    `json:"kind"` // refused | run | warning
	Reason string    `json:"reason"`
	Count  int       `json:"count,omitempty"`
	Commit string    `json:"commit,omitempty"`
}

// Notices appends to a JSONL file (mode 0600) and writes each notice to
// Stderr.
type Notices struct {
	Path   string
	Stderr io.Writer
	Now    func() time.Time
	added  []Notice
}

// Add records a notice. A nil receiver drops it.
func (n *Notices) Add(x Notice) {
	if n == nil {
		return
	}
	if x.Time.IsZero() {
		if n.Now != nil {
			x.Time = n.Now()
		} else {
			x.Time = time.Now()
		}
	}
	n.added = append(n.added, x)
	line, _ := json.Marshal(x)
	if n.Stderr != nil {
		_, _ = n.Stderr.Write(append(append([]byte("tidy_up_notice "), line...), '\n'))
	}
	if x.Kind == "refused" {
		slog.Warn("tidy_up_observe_notice", "run_id", x.RunID, "reason", x.Reason, "count", x.Count)
	}
	if n.Path == "" {
		return
	}
	if err := os.MkdirAll(filepath.Dir(n.Path), 0o700); err != nil {
		slog.Error("tidy-up notices dir", "err", err)
		return
	}
	f, err := os.OpenFile(n.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		slog.Error("tidy-up notices file", "err", err)
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

// Added returns the notices recorded by this process.
func (n *Notices) Added() []Notice {
	if n == nil {
		return nil
	}
	return append([]Notice(nil), n.added...)
}

// ReadNotices returns notices from the file newer than since. Unreadable
// lines are skipped.
func ReadNotices(path string, since time.Time) ([]Notice, error) {
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Notice
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		var x Notice
		if json.Unmarshal(sc.Bytes(), &x) == nil && x.Time.After(since) {
			out = append(out, x)
		}
	}
	return out, sc.Err()
}
