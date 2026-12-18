package tidyup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// SA-004 (G6): tidy-up writes to main only while force-push recovery is in
// place: the restore test is recorded in the backup-bucket task, the backup
// bucket's retention is locked for at least 30 days, and a bundle newer
// than 8 days exists. The ai-context repo must also be private.
const (
	BackupBucket       = "example-ai-context-backup"
	BackupTaskPath     = "75-tasks/T-2026-11-24-backup-bucket.md"
	MinRetention       = 30 * 24 * time.Hour
	MaxBundleAge       = 8 * 24 * time.Hour
	gcsBase            = "https://storage.googleapis.com/storage/v1"
	githubAPI          = "https://api.github.com"
	maxPreflightReadMB = 4
)

// restoreRecordedRe is the ticked acceptance criterion for the restore test.
var restoreRecordedRe = regexp.MustCompile(`(?m)^- \[[xX]\] One restore test to an identical repo is recorded`)

// Checks is the production preflight. Token functions return short-lived
// bearer tokens; they are never logged.
type Checks struct {
	HTTP        *http.Client
	GCSBase     string
	GitHubAPI   string
	Owner, Repo string
	GCSToken    func(ctx context.Context) (string, error)
	GitHubToken func() string
	Now         func() time.Time
}

func (c *Checks) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Checks) client() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return &http.Client{Timeout: 20 * time.Second}
}

// Check runs every precondition; the first failure refuses the run.
func (c *Checks) Check(ctx context.Context, g *Git) error {
	if err := RestoreRecorded(g); err != nil {
		return err
	}
	if err := c.repoPrivate(ctx); err != nil {
		return err
	}
	return c.bucket(ctx)
}

// RestoreRecorded requires the ticked restore-test criterion in the
// backup-bucket task file at HEAD.
func RestoreRecorded(g *Git) error {
	raw, err := g.ReadFile(BackupTaskPath)
	if err != nil {
		return fmt.Errorf("preflight: backup task unreadable")
	}
	if !restoreRecordedRe.Match(raw) {
		return errors.New("preflight: restore test not recorded")
	}
	return nil
}

func (c *Checks) get(ctx context.Context, u, token string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.client().Do(req)
	if err != nil {
		return fmt.Errorf("preflight: request failed")
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxPreflightReadMB<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("preflight: status %d", resp.StatusCode)
	}
	return json.Unmarshal(body, out)
}

func (c *Checks) repoPrivate(ctx context.Context) error {
	if c.GitHubToken == nil || c.GitHubToken() == "" {
		return errors.New("preflight: no GitHub token")
	}
	base := c.GitHubAPI
	if base == "" {
		base = githubAPI
	}
	var repo struct {
		Private  bool   `json:"private"`
		FullName string `json:"full_name"`
	}
	if err := c.get(ctx, base+"/repos/"+url.PathEscape(c.Owner)+"/"+url.PathEscape(c.Repo), c.GitHubToken(), &repo); err != nil {
		return err
	}
	if !repo.Private || !strings.EqualFold(repo.FullName, c.Owner+"/"+c.Repo) {
		return errors.New("preflight: repository is not private")
	}
	return nil
}

func (c *Checks) bucket(ctx context.Context) error {
	if c.GCSToken == nil {
		return errors.New("preflight: no GCS token source")
	}
	tok, err := c.GCSToken(ctx)
	if err != nil || tok == "" {
		return errors.New("preflight: GCS token unavailable")
	}
	base := c.GCSBase
	if base == "" {
		base = gcsBase
	}
	var b struct {
		RetentionPolicy *struct {
			RetentionPeriod string `json:"retentionPeriod"`
			IsLocked        bool   `json:"isLocked"`
		} `json:"retentionPolicy"`
	}
	if err := c.get(ctx, base+"/b/"+BackupBucket+"?fields=retentionPolicy", tok, &b); err != nil {
		return err
	}
	if b.RetentionPolicy == nil || !b.RetentionPolicy.IsLocked {
		return errors.New("preflight: backup bucket retention not locked")
	}
	var secs int64
	if _, err := fmt.Sscan(b.RetentionPolicy.RetentionPeriod, &secs); err != nil || time.Duration(secs)*time.Second < MinRetention {
		return errors.New("preflight: backup retention under 30 days")
	}
	newest := time.Time{}
	page := ""
	for i := 0; i < 20; i++ {
		u := base + "/b/" + BackupBucket + "/o?fields=items(name,timeCreated),nextPageToken&maxResults=1000"
		if page != "" {
			u += "&pageToken=" + url.QueryEscape(page)
		}
		var list struct {
			Items []struct {
				Name        string    `json:"name"`
				TimeCreated time.Time `json:"timeCreated"`
			} `json:"items"`
			NextPageToken string `json:"nextPageToken"`
		}
		if err := c.get(ctx, u, tok, &list); err != nil {
			return err
		}
		for _, it := range list.Items {
			if strings.HasSuffix(it.Name, ".bundle") && it.TimeCreated.After(newest) {
				newest = it.TimeCreated
			}
		}
		if list.NextPageToken == "" {
			break
		}
		page = list.NextPageToken
	}
	if newest.IsZero() || c.now().Sub(newest) > MaxBundleAge {
		return errors.New("preflight: no backup bundle newer than 8 days")
	}
	return nil
}
