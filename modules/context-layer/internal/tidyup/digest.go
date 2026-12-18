package tidyup

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/reconcile"
)

// Digest writes the Monday digest section: every auto commit in the last
// 7 days (with its revert command) and every notice.
func Digest(ctx context.Context, w io.Writer, g *Git, noticesPath, repoURL string, now time.Time) error {
	since := now.Add(-7 * 24 * time.Hour)
	commits, err := g.Since(ctx, since)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "## Tidy-up (last 7 days to %s UK)\n\n", ukDate(now))
	n := 0
	for _, c := range commits {
		if reconcile.CommitAgent(c.Message) != Actor {
			continue
		}
		n++
		count, _ := archivedTrailer(c.Message)
		fmt.Fprintf(w, "- %s/commit/%s · %s · archived %d · revert: `git revert %s`\n",
			strings.TrimSuffix(repoURL, "/"), c.SHA, ukDate(c.Time), count, c.SHA[:12])
		fmt.Fprintf(w, "  sha %s · %s\n", c.SHA, provenanceLine(c.Message))
		for _, l := range strings.Split(c.Message, "\n") {
			if strings.HasPrefix(l, "- ") && strings.Contains(l, " -> ") {
				fmt.Fprintf(w, "  %s\n", l)
			}
		}
	}
	if n == 0 {
		fmt.Fprintln(w, "- No auto tidy-up commits.")
	}
	ns, err := ReadNotices(noticesPath, since)
	if err != nil {
		return err
	}
	fmt.Fprintln(w, "\nNotices:")
	if len(ns) == 0 {
		fmt.Fprintln(w, "- none")
	}
	for _, x := range ns {
		fmt.Fprintf(w, "- %s · %s · %s · count %d\n", x.Time.In(londonOrUTC()).Format("2006-01-02 15:04"), x.Kind, x.Reason, x.Count)
	}
	return nil
}

// DigestTrailers are the provenance trailers echoed for every auto commit
// (Architect VL-05/06 review SHOULD, Security Reviewer C2).
var DigestTrailers = []string{"Agent", "Account", "Session", "Run", "Task"}

// trailerValue returns the value of the last "Key: value" line for key
// (exact key, as written by Applier), or "" if absent.
func trailerValue(msg, key string) string {
	v := ""
	for _, l := range strings.Split(msg, "\n") {
		if strings.HasPrefix(l, key+":") {
			v = strings.TrimSpace(strings.TrimPrefix(l, key+":"))
		}
	}
	return v
}

// provenanceLine renders "Agent: x · Account: y · ..." with "(missing)" for
// any absent trailer, so a gap is visible in the digest.
func provenanceLine(msg string) string {
	parts := make([]string, 0, len(DigestTrailers))
	for _, k := range DigestTrailers {
		v := trailerValue(msg, k)
		if v == "" {
			v = "(missing)"
		}
		parts = append(parts, k+": "+v)
	}
	return strings.Join(parts, " · ")
}

func londonOrUTC() *time.Location {
	if loc, err := time.LoadLocation("Europe/London"); err == nil {
		return loc
	}
	return time.UTC
}
