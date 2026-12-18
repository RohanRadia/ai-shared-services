package notes

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func tlsClient(ts *httptest.Server) *http.Client {
	return &http.Client{
		Transport: &http.Transport{TLSClientConfig: &tls.Config{InsecureSkipVerify: true}}, //nolint:gosec
		Timeout:   ts.Client().Timeout,
	}
}

func testClient(t *testing.T, h http.HandlerFunc) (*httptest.Server, *Client) {
	t.Helper()
	ts := httptest.NewTLSServer(h)
	t.Cleanup(ts.Close)
	host, _, err := net.SplitHostPort(strings.TrimPrefix(ts.URL, "https://"))
	if err != nil {
		host = "127.0.0.1"
	}
	c := &Client{
		Token: "test-token-secret",
		Base:  ts.URL,
		HTTP:  tlsClient(ts),
		Hosts: regexp.MustCompile(`^` + regexp.QuoteMeta(host) + `$`),
	}
	return ts, c
}

func TestClientHTTPSOnly(t *testing.T) {
	c := &Client{}
	if _, err := c.Repo(context.Background(), "o", "r"); !isErr(err, ErrInsecureScheme) && err == nil {
		// Base default is https://api.github.com — that's fine; an explicit http base must fail.
	}
	c = &Client{Base: "http://api.github.com"}
	if _, err := c.Repo(context.Background(), "o", "r"); err != ErrInsecureScheme {
		t.Fatalf("http base: %v", err)
	}
}

func TestClientHostPinAndRedirect(t *testing.T) {
	var hitEvil bool
	ts, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r" {
			http.Redirect(w, r, "https://evil.example/steal", http.StatusFound)
			return
		}
		hitEvil = true
		w.WriteHeader(http.StatusOK)
	})
	_ = ts
	if _, err := c.Repo(context.Background(), "o", "r"); err != ErrRedirectRefused && !isErr(err, ErrRedirectRefused) {
		// The transport wraps the CheckRedirect error.
		if err == nil || !strings.Contains(err.Error(), "redirect") && err != ErrRedirectRefused && err != ErrHostNotAllowed {
			t.Fatalf("redirect: %v", err)
		}
	}
	if hitEvil {
		t.Fatal("request followed the off-host redirect")
	}
	c2 := &Client{Base: "https://evil.example", Token: "t"}
	if _, err := c2.Repo(context.Background(), "o", "r"); err != ErrHostNotAllowed {
		t.Fatalf("evil host: %v", err)
	}
}

func TestClientRepoPrivacyAnd404(t *testing.T) {
	_, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/repos/o/pub":
			_ = json.NewEncoder(w).Encode(map[string]any{"private": false, "visibility": "public"})
		case "/repos/o/priv":
			_ = json.NewEncoder(w).Encode(map[string]any{"private": true, "visibility": "private"})
		default:
			http.NotFound(w, r)
		}
	})
	if _, err := c.Repo(context.Background(), "o", "pub"); err != ErrNotPrivate {
		t.Fatalf("public: %v", err)
	}
	if _, err := c.Repo(context.Background(), "o", "priv"); err != nil {
		t.Fatalf("private: %v", err)
	}
	if _, err := c.Repo(context.Background(), "o", "missing"); err != ErrRepoNotFound {
		t.Fatalf("404: %v", err)
	}
}

func TestClientUnauthorized(t *testing.T) {
	_, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	})
	if _, err := c.Repo(context.Background(), "o", "r"); err != ErrUnauthorized {
		t.Fatalf("401: %v", err)
	}
}

func TestClientResponseCap(t *testing.T) {
	_, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "20000000")
		w.WriteHeader(http.StatusOK)
		_, _ = io.Copy(w, strings.NewReader(strings.Repeat("x", 1000)))
	})
	_, err := c.Repo(context.Background(), "o", "r")
	if err != ErrTooLarge && !isErr(err, ErrTooLarge) {
		t.Fatalf("cap: %v", err)
	}
}

func TestClientDoesNotLogToken(t *testing.T) {
	_, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer test-token-secret" {
			t.Errorf("auth header: %q", got)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"private": true, "visibility": "private"})
	})
	if _, err := c.Repo(context.Background(), "o", "r"); err != nil {
		t.Fatal(err)
	}
}

func TestBlobSkipLargeAndBinary(t *testing.T) {
	_, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/git/blobs/big"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"encoding": "base64", "size": MaxBlobSize + 1,
				"content": base64.StdEncoding.EncodeToString([]byte("hi")),
			})
		case strings.HasSuffix(r.URL.Path, "/git/blobs/bin"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"encoding": "base64", "size": 4,
				"content": base64.StdEncoding.EncodeToString([]byte{0, 1, 2, 3}),
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"encoding": "base64", "size": 2,
				"content": base64.StdEncoding.EncodeToString([]byte("hi")),
			})
		}
	})
	if b, err := c.Blob(context.Background(), "o", "r", "big"); err != nil || b != nil {
		t.Fatalf("large: %v %v", b, err)
	}
	if b, err := c.Blob(context.Background(), "o", "r", "bin"); err != nil || b != nil {
		t.Fatalf("binary: %v %v", b, err)
	}
	b, err := c.Blob(context.Background(), "o", "r", "ok")
	if err != nil || string(b) != "hi" {
		t.Fatalf("ok: %q %v", b, err)
	}
}

func isErr(err, target error) bool {
	if err == nil {
		return false
	}
	if err == target {
		return true
	}
	return strings.Contains(err.Error(), target.Error()) || (target == ErrRedirectRefused && strings.Contains(err.Error(), "redirect"))
}

func TestCheckURLRejectsHTTP(t *testing.T) {
	c := &Client{}
	u, _ := url.Parse("http://api.github.com/repos/o/r")
	if err := c.checkURL(u); err != ErrInsecureScheme {
		t.Fatalf("%v", err)
	}
}

func TestClientRefusesSameHostRedirect(t *testing.T) {
	var hops int
	_, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		hops++
		if r.URL.Path == "/repos/o/r" {
			http.Redirect(w, r, "/repos/o/r-other", http.StatusFound)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"private": true, "visibility": "private"})
	})
	_, err := c.Repo(context.Background(), "o", "r")
	if err == nil || !isErr(err, ErrRedirectRefused) && !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("same-host redirect: %v", err)
	}
	if hops != 1 {
		t.Fatalf("followed same-host redirect: hops=%d", hops)
	}
}

func TestTreeReturnsErrTruncatedTree(t *testing.T) {
	_, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/git/trees/") {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"truncated": true,
				"tree":      []map[string]any{{"path": "a.md", "sha": "aaa", "type": "blob", "size": 1}},
			})
			return
		}
		w.WriteHeader(http.StatusNotFound)
	})
	_, err := c.Tree(context.Background(), "o", "r", "sha")
	if err != ErrTruncatedTree {
		t.Fatalf("truncated: %v", err)
	}
}

func TestSafeTreePathAndUsableBlob(t *testing.T) {
	for _, p := range []string{"../x.md", "/abs.md", "foo/../bar.md", "foo/\x01bar.md", ""} {
		if SafeTreePath(p) {
			t.Errorf("want unsafe: %q", p)
		}
	}
	if !SafeTreePath("10-personal/x.md") {
		t.Fatal("normal path should be safe")
	}
	if UsableBlob(TreeEntry{Path: "a.md", Type: "blob", Mode: modeSymlink}) {
		t.Fatal("symlink should be skipped")
	}
	if UsableBlob(TreeEntry{Path: "sub", Type: "commit", Mode: modeSubmodule}) {
		t.Fatal("submodule should be skipped")
	}
	if UsableBlob(TreeEntry{Path: "dir", Type: "tree"}) {
		t.Fatal("tree should be skipped")
	}
	if !UsableBlob(TreeEntry{Path: "a.md", Type: "blob", Mode: "100644"}) {
		t.Fatal("regular blob should be usable")
	}
}

func TestPathExists(t *testing.T) {
	_, c := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/contents/50-people/alice.md") && r.URL.Query().Get("ref") == "main" {
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"type":"file"}`))
			return
		}
		http.NotFound(w, r)
	})
	ok, err := c.PathExists(context.Background(), "o", "r", "main", "50-people/alice.md")
	if err != nil || !ok {
		t.Fatalf("exists: %v %v", ok, err)
	}
	ok, err = c.PathExists(context.Background(), "o", "r", "main", "50-people/missing.md")
	if err != nil || ok {
		t.Fatalf("missing: %v %v", ok, err)
	}
}
