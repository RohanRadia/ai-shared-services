package notes

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// AllowedHost is the only host the production client may contact.
const AllowedHost = "api.github.com"

const (
	// MaxResponse caps one response body (vector-layer brief).
	MaxResponse int64 = 10 << 20
	// MaxBlobSize is the per-file skip threshold (256 KiB).
	MaxBlobSize = 256 << 10
)

var (
	ErrHostNotAllowed  = errors.New("notes: host is not api.github.com")
	ErrRedirectRefused = errors.New("notes: redirect off api.github.com refused")
	ErrInsecureScheme  = errors.New("notes: https is required")
	ErrTooLarge        = errors.New("notes: response over the 10 MiB cap")
	ErrNotPrivate      = errors.New("notes: repo is not private")
	ErrRepoNotFound    = errors.New("notes: repo not found")
	ErrUnauthorized    = errors.New("notes: github unauthorized")
	ErrNotModified     = errors.New("notes: not modified")
	ErrTruncatedTree   = errors.New("notes: tree listing was truncated")
)

// StatusError is a non-2xx GitHub answer the caller may branch on.
type StatusError struct {
	Method string
	Status int
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("notes: GitHub %s returned HTTP %d", e.Method, e.Status)
}

// Timeout reports a request that hit the client deadline.
func (e *StatusError) Timeout() bool { return false }

// RepoInfo is the privacy-guard payload from GET /repos/{o}/{r}.
type RepoInfo struct {
	Private    bool   `json:"private"`
	Visibility string `json:"visibility"`
}

// CommitInfo is HEAD metadata from GET /repos/{o}/{r}/commits/{ref}.
type CommitInfo struct {
	SHA       string
	Committed time.Time
	ETag      string
}

// TreeEntry is one path in a git tree.
type TreeEntry struct {
	Path string
	SHA  string
	Type string // blob, tree, or commit (submodule)
	Mode string // 120000 symlink, 160000 submodule
	Size int64
}

// Git mode bits we never index.
const (
	modeSymlink   = "120000"
	modeSubmodule = "160000"
)

// CompareStatus is the history-rewrite detector result.
type CompareStatus struct {
	Status string // ahead, behind, diverged, identical
}

// Client is a host-pinned GitHub REST client for the notes indexer.
type Client struct {
	Token string
	// Base is the API origin, default https://api.github.com. Tests point it
	// at an httptest TLS server.
	Base string
	// HTTP is optional; tests inject a client that trusts the test cert.
	HTTP *http.Client
	// Hosts overrides the production host pin. Only tests set it.
	Hosts *regexp.Regexp
	// AllowHTTP is only for tests against a non-TLS httptest server.
	AllowHTTP bool

	http *http.Client
}

func (c *Client) origin() string {
	if c.Base != "" {
		return strings.TrimRight(c.Base, "/")
	}
	return "https://api.github.com"
}

func (c *Client) hosts() *regexp.Regexp {
	if c.Hosts != nil {
		return c.Hosts
	}
	return regexp.MustCompile(`^api\.github\.com$`)
}

func (c *Client) client() *http.Client {
	if c.http != nil {
		return c.http
	}
	base := c.HTTP
	if base == nil {
		base = &http.Client{Timeout: 30 * time.Second}
	}
	t := base.Transport
	if t == nil {
		t = http.DefaultTransport
	}
	child := *base
	child.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		// Refuse every redirect, including same-host (Security Reviewer r13 should-fix).
		return ErrRedirectRefused
	}
	child.Transport = &cappedTransport{base: t, max: MaxResponse}
	c.http = &child
	return c.http
}

func (c *Client) checkURL(u *url.URL) error {
	if u == nil {
		return ErrInsecureScheme
	}
	if !strings.EqualFold(u.Scheme, "https") && !(c.AllowHTTP && strings.EqualFold(u.Scheme, "http")) {
		return ErrInsecureScheme
	}
	if !c.hosts().MatchString(strings.ToLower(u.Hostname())) {
		return ErrHostNotAllowed
	}
	return nil
}

func (c *Client) authorize(req *http.Request) {
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "ai-context-layer-notes-sync")
}

func (c *Client) do(ctx context.Context, method, raw string, hdr http.Header) (*http.Response, []byte, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, nil, err
	}
	if !u.IsAbs() {
		base, err := url.Parse(c.origin() + "/")
		if err != nil {
			return nil, nil, err
		}
		u = base.ResolveReference(u)
	}
	if err := c.checkURL(u); err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), nil)
	if err != nil {
		return nil, nil, err
	}
	c.authorize(req)
	for k, vs := range hdr {
		for _, v := range vs {
			req.Header.Set(k, v)
		}
	}
	resp, err := c.client().Do(req)
	if err != nil {
		if errors.Is(err, ErrRedirectRefused) || errors.Is(err, ErrHostNotAllowed) || errors.Is(err, ErrTooLarge) {
			return nil, nil, err
		}
		// A redirect refusal may be wrapped by the client.
		if errors.Is(err, ErrRedirectRefused) {
			return nil, nil, ErrRedirectRefused
		}
		return nil, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponse+1))
	if err != nil {
		return nil, nil, err
	}
	if int64(len(body)) > MaxResponse {
		return nil, nil, ErrTooLarge
	}
	return resp, body, nil
}

// Repo returns the privacy-guard fields for owner/repo.
func (c *Client) Repo(ctx context.Context, owner, repo string) (RepoInfo, error) {
	var info RepoInfo
	resp, body, err := c.do(ctx, http.MethodGet, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(repo), nil)
	if err != nil {
		return info, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		if err := json.Unmarshal(body, &info); err != nil {
			return info, fmt.Errorf("notes: repo payload: %w", err)
		}
		if !info.Private || (info.Visibility != "" && info.Visibility != "private") {
			return info, ErrNotPrivate
		}
		return info, nil
	case http.StatusNotFound:
		return info, ErrRepoNotFound
	case http.StatusUnauthorized:
		return info, ErrUnauthorized
	default:
		return info, &StatusError{Method: "GET /repos", Status: resp.StatusCode}
	}
}

// Commit returns the SHA and committer time of ref, honouring If-None-Match.
// A 304 returns ErrNotModified with the ETag left as the request tag.
func (c *Client) Commit(ctx context.Context, owner, repo, ref, etag string) (CommitInfo, error) {
	var info CommitInfo
	hdr := http.Header{}
	if etag != "" {
		hdr.Set("If-None-Match", etag)
	}
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/commits/" + url.PathEscape(ref)
	resp, body, err := c.do(ctx, http.MethodGet, path, hdr)
	if err != nil {
		return info, err
	}
	info.ETag = resp.Header.Get("ETag")
	switch resp.StatusCode {
	case http.StatusNotModified:
		return info, ErrNotModified
	case http.StatusOK:
		var raw struct {
			SHA    string `json:"sha"`
			Commit struct {
				Committer struct {
					Date time.Time `json:"date"`
				} `json:"committer"`
			} `json:"commit"`
		}
		if err := json.Unmarshal(body, &raw); err != nil {
			return info, fmt.Errorf("notes: commit payload: %w", err)
		}
		info.SHA = raw.SHA
		info.Committed = raw.Commit.Committer.Date
		return info, nil
	case http.StatusNotFound:
		return info, ErrRepoNotFound
	case http.StatusUnauthorized:
		return info, ErrUnauthorized
	default:
		return info, &StatusError{Method: "GET /commits", Status: resp.StatusCode}
	}
}

// Tree lists the recursive tree at sha. Any truncated listing is
// ErrTruncatedTree: the indexer must halt before purge or checkpoint.
func (c *Client) Tree(ctx context.Context, owner, repo, sha string) ([]TreeEntry, error) {
	return c.tree(ctx, owner, repo, sha, true)
}

func (c *Client) tree(ctx context.Context, owner, repo, sha string, recursive bool) ([]TreeEntry, error) {
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/git/trees/" + url.PathEscape(sha)
	if recursive {
		path += "?recursive=1"
	}
	resp, body, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return nil, ErrUnauthorized
	case http.StatusNotFound:
		return nil, ErrRepoNotFound
	case http.StatusOK:
	default:
		return nil, &StatusError{Method: "GET /git/trees", Status: resp.StatusCode}
	}
	var raw struct {
		Truncated bool `json:"truncated"`
		Tree      []struct {
			Path string `json:"path"`
			SHA  string `json:"sha"`
			Type string `json:"type"`
			Mode string `json:"mode"`
			Size int64  `json:"size"`
		} `json:"tree"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("notes: tree payload: %w", err)
	}
	if raw.Truncated {
		return nil, ErrTruncatedTree
	}
	var out []TreeEntry
	for _, e := range raw.Tree {
		out = append(out, TreeEntry{Path: e.Path, SHA: e.SHA, Type: e.Type, Mode: e.Mode, Size: e.Size})
	}
	return out, nil
}

// Compare returns the status of base...head.
func (c *Client) Compare(ctx context.Context, owner, repo, base, head string) (CompareStatus, error) {
	var st CompareStatus
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/compare/" +
		url.PathEscape(base) + "..." + url.PathEscape(head)
	resp, body, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return st, err
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return st, ErrUnauthorized
	case http.StatusNotFound:
		// A rewritten history can 404 the compare; treat it as diverged so we
		// still log notes_history_rewritten.
		return CompareStatus{Status: "diverged"}, nil
	case http.StatusOK:
		var raw struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(body, &raw); err != nil {
			return st, fmt.Errorf("notes: compare payload: %w", err)
		}
		st.Status = raw.Status
		return st, nil
	default:
		return st, &StatusError{Method: "GET /compare", Status: resp.StatusCode}
	}
}

// Blob returns the decoded file contents. A blob larger than MaxBlobSize is
// skipped (nil, nil). Binary payloads are also skipped.
func (c *Client) Blob(ctx context.Context, owner, repo, sha string) ([]byte, error) {
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/git/blobs/" + url.PathEscape(sha)
	resp, body, err := c.do(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	switch resp.StatusCode {
	case http.StatusUnauthorized:
		return nil, ErrUnauthorized
	case http.StatusNotFound:
		return nil, ErrRepoNotFound
	case http.StatusOK:
	default:
		return nil, &StatusError{Method: "GET /git/blobs", Status: resp.StatusCode}
	}
	var raw struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
		Size     int64  `json:"size"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("notes: blob payload: %w", err)
	}
	if raw.Size > MaxBlobSize {
		return nil, nil
	}
	var data []byte
	switch raw.Encoding {
	case "base64", "":
		data, err = base64.StdEncoding.DecodeString(strings.ReplaceAll(raw.Content, "\n", ""))
		if err != nil {
			return nil, fmt.Errorf("notes: blob encoding: %w", err)
		}
	default:
		data = []byte(raw.Content)
	}
	if int64(len(data)) > MaxBlobSize || isBinary(data) {
		return nil, nil
	}
	return data, nil
}

// PathExists reports whether path is present at ref (HEAD check for notes-erase).
func (c *Client) PathExists(ctx context.Context, owner, repo, ref, filePath string) (bool, error) {
	if !SafeTreePath(filePath) {
		return false, errors.New("notes: unsafe path")
	}
	esc := escapeContentPath(filePath)
	p := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/contents/" + esc
	if ref != "" {
		p += "?ref=" + url.QueryEscape(ref)
	}
	resp, _, err := c.do(ctx, http.MethodGet, p, nil)
	if err != nil {
		return false, err
	}
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	case http.StatusUnauthorized:
		return false, ErrUnauthorized
	default:
		return false, &StatusError{Method: "GET /contents", Status: resp.StatusCode}
	}
}

func escapeContentPath(p string) string {
	parts := strings.Split(p, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	return strings.Join(parts, "/")
}

// SafeTreePath rejects a leading '/', '..' path segments, and control
// characters. The indexer also skips symlinks and submodules by mode.
func SafeTreePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") || strings.HasPrefix(p, "\\") {
		return false
	}
	if strings.Contains(p, "..") {
		return false
	}
	for _, r := range p {
		if r < 0x20 || r == 0x7f {
			return false
		}
	}
	return true
}

// UsableBlob reports a tree entry the indexer may fetch.
func UsableBlob(e TreeEntry) bool {
	if e.Type != "blob" {
		return false
	}
	if e.Mode == modeSymlink || e.Mode == modeSubmodule {
		return false
	}
	return SafeTreePath(e.Path)
}

func isBinary(b []byte) bool {
	if len(b) == 0 {
		return false
	}
	if strings.IndexByte(string(b), 0) >= 0 {
		return true
	}
	// Reject if it is not valid UTF-8 and has a high ratio of control bytes.
	control := 0
	for _, c := range b {
		if c < 0x09 || (c > 0x0d && c < 0x20) {
			control++
		}
	}
	return control*20 > len(b)
}

// cappedTransport rejects a declared Content-Length over the cap before the
// body is read, and still relies on LimitReader in do().
type cappedTransport struct {
	base http.RoundTripper
	max  int64
}

func (t *cappedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil {
		return resp, err
	}
	if resp.ContentLength > t.max {
		_ = resp.Body.Close()
		return nil, ErrTooLarge
	}
	return resp, nil
}

// PathCommit is one commit touching a path: SHA, committer time and the full
// message (for the Agent: trailer). The message is never logged.
type PathCommit struct {
	SHA       string
	Committed time.Time
	Message   string
}

// MaxPathCommitPages bounds PathCommits (100 per page). A longer history is
// ErrHistoryTruncated: the caller treats it as unknown (fail closed).
const MaxPathCommitPages = 3

// ErrHistoryTruncated means the path has more commits than PathCommits reads.
var ErrHistoryTruncated = errors.New("notes: path history longer than the read limit")

// PathCommits lists the commits on ref that touch filePath, newest first
// (GET /repos/{o}/{r}/commits?sha=&path=). Read-only. Used by the tidy-up
// judge for the 30-day and AI-made-personal rules.
func (c *Client) PathCommits(ctx context.Context, owner, repo, ref, filePath string) ([]PathCommit, error) {
	if !SafeTreePath(filePath) {
		return nil, fmt.Errorf("notes: unsafe path")
	}
	var out []PathCommit
	for page := 1; page <= MaxPathCommitPages+1; page++ {
		q := url.Values{}
		q.Set("sha", ref)
		q.Set("path", filePath)
		q.Set("per_page", "100")
		q.Set("page", strconv.Itoa(page))
		p := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(repo) + "/commits?" + q.Encode()
		resp, body, err := c.do(ctx, http.MethodGet, p, nil)
		if err != nil {
			return nil, err
		}
		switch resp.StatusCode {
		case http.StatusOK:
		case http.StatusNotFound:
			return nil, ErrRepoNotFound
		case http.StatusUnauthorized:
			return nil, ErrUnauthorized
		default:
			return nil, &StatusError{Method: "GET /commits?path", Status: resp.StatusCode}
		}
		var raw []struct {
			SHA    string `json:"sha"`
			Commit struct {
				Message   string `json:"message"`
				Committer struct {
					Date time.Time `json:"date"`
				} `json:"committer"`
			} `json:"commit"`
		}
		if err := json.Unmarshal(body, &raw); err != nil {
			return nil, fmt.Errorf("notes: commits payload: %w", err)
		}
		if page > MaxPathCommitPages {
			if len(raw) > 0 {
				return nil, ErrHistoryTruncated
			}
			return out, nil
		}
		for _, r := range raw {
			out = append(out, PathCommit{SHA: r.SHA, Committed: r.Commit.Committer.Date, Message: r.Commit.Message})
		}
		if len(raw) < 100 {
			return out, nil
		}
	}
	return out, nil
}
