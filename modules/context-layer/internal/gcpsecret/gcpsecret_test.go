package gcpsecret

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestFetchLatest(t *testing.T) {
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "no", 403)
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok"}`))
	}))
	defer meta.Close()
	var gotPath string
	sm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		if r.Header.Get("Authorization") != "Bearer tok" {
			http.Error(w, "no", 401)
			return
		}
		_, _ = w.Write([]byte(`{"payload":{"data":"` + base64.StdEncoding.EncodeToString([]byte("s3cret")) + `"}}`))
	}))
	defer sm.Close()
	oldM, oldS := MetadataTokenURL, SecretManagerURL
	MetadataTokenURL, SecretManagerURL = meta.URL, sm.URL+"/v1/"
	defer func() { MetadataTokenURL, SecretManagerURL = oldM, oldS }()

	got, err := Fetch(context.Background(), "projects/p/secrets/database-url-writer")
	if err != nil {
		t.Fatal(err)
	}
	if string(got) != "s3cret" {
		t.Fatalf("payload = %q", got)
	}
	if want := "/v1/projects/p/secrets/database-url-writer/versions/latest:access"; gotPath != want {
		t.Fatalf("path = %q want %q", gotPath, want)
	}
}

func TestFetchRejectsBadResource(t *testing.T) {
	if _, err := Fetch(context.Background(), "not a secret/name"); err == nil || !strings.Contains(err.Error(), "projects/P/secrets/S") {
		t.Fatalf("err = %v", err)
	}
}

func TestFetchErrorOmitsBody(t *testing.T) {
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"access_token":"tok"}`))
	}))
	defer meta.Close()
	sm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "PERMISSION_DENIED hunter2", 403)
	}))
	defer sm.Close()
	oldM, oldS := MetadataTokenURL, SecretManagerURL
	MetadataTokenURL, SecretManagerURL = meta.URL, sm.URL+"/"
	defer func() { MetadataTokenURL, SecretManagerURL = oldM, oldS }()
	_, err := Fetch(context.Background(), "projects/p/secrets/s")
	if err == nil || strings.Contains(err.Error(), "hunter2") {
		t.Fatalf("err = %v", err)
	}
}

func TestFetchBareNameUsesMetadataProject(t *testing.T) {
	meta := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/project-id") {
			_, _ = w.Write([]byte("my-proj-1\n"))
			return
		}
		_, _ = w.Write([]byte(`{"access_token":"tok"}`))
	}))
	defer meta.Close()
	var gotPath string
	sm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		_, _ = w.Write([]byte(`{"payload":{"data":"` + base64.StdEncoding.EncodeToString([]byte("x")) + `"}}`))
	}))
	defer sm.Close()
	oldT, oldP, oldS := MetadataTokenURL, MetadataProjectURL, SecretManagerURL
	MetadataTokenURL, MetadataProjectURL, SecretManagerURL = meta.URL+"/token", meta.URL+"/project-id", sm.URL+"/v1/"
	defer func() { MetadataTokenURL, MetadataProjectURL, SecretManagerURL = oldT, oldP, oldS }()

	if _, err := Fetch(context.Background(), "icloud-username"); err != nil {
		t.Fatal(err)
	}
	if want := "/v1/projects/my-proj-1/secrets/icloud-username/versions/latest:access"; gotPath != want {
		t.Fatalf("path = %q want %q", gotPath, want)
	}
}

func TestCacheReadsOnceAndRefreshIsRateLimited(t *testing.T) {
	now := time.Unix(1000, 0)
	reads := 0
	c := NewCache(func(context.Context, string) ([]byte, error) {
		reads++
		return []byte("v" + string(rune('0'+reads))), nil
	})
	c.now = func() time.Time { return now }
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		if v, err := c.Get(ctx, "s"); err != nil || string(v) != "v1" {
			t.Fatalf("Get = %q, %v", v, err)
		}
	}
	if reads != 1 {
		t.Fatalf("reads after Get x3 = %d, want 1", reads)
	}
	// An auth failure right away must not re-read.
	now = now.Add(14 * time.Minute)
	if v, err := c.Refresh(ctx, "s"); !errors.Is(err, ErrRefreshTooSoon) || string(v) != "v1" || reads != 1 {
		t.Fatalf("early Refresh = %q, %v, reads %d", v, err, reads)
	}
	// After 15 minutes one re-read is allowed, and the clock restarts.
	now = now.Add(2 * time.Minute)
	if v, err := c.Refresh(ctx, "s"); err != nil || string(v) != "v2" || reads != 2 {
		t.Fatalf("late Refresh = %q, %v, reads %d", v, err, reads)
	}
	if _, err := c.Refresh(ctx, "s"); !errors.Is(err, ErrRefreshTooSoon) {
		t.Fatalf("second Refresh err = %v", err)
	}
}

func TestCacheErrorsDoNotCache(t *testing.T) {
	fail := true
	c := NewCache(func(context.Context, string) ([]byte, error) {
		if fail {
			return nil, errors.New("boom")
		}
		return []byte("ok"), nil
	})
	if _, err := c.Get(context.Background(), "s"); err == nil {
		t.Fatal("want error")
	}
	fail = false
	if v, err := c.Get(context.Background(), "s"); err != nil || string(v) != "ok" {
		t.Fatalf("Get = %q, %v", v, err)
	}
}
