package embed

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func unitVectorResponse() []byte {
	vals := make([]float32, Dimensions)
	vals[0] = 1
	body, _ := json.Marshal(map[string]any{
		"predictions": []map[string]any{
			{"embeddings": map[string]any{"values": vals}},
		},
	})
	return body
}

func rewriteHost(srv *httptest.Server) *http.Client {
	base := srv.Client()
	inner := base.Transport
	if inner == nil {
		inner = http.DefaultTransport
	}
	base.Transport = rewriteTripper{inner: inner, host: srv.URL}
	return base
}

type rewriteTripper struct {
	inner http.RoundTripper
	host  string
}

func (r rewriteTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	u, err := url.Parse(r.host)
	if err != nil {
		return nil, err
	}
	clone := req.Clone(req.Context())
	clone.URL.Scheme = u.Scheme
	clone.URL.Host = u.Host
	clone.Host = u.Host
	return r.inner.RoundTrip(clone)
}

func testVertex(srv *httptest.Server, task, title string) *Vertex {
	v := &Vertex{
		Project:  "proj",
		Location: "europe-west2",
		TaskType: task,
		Title:    title,
		Client:   rewriteHost(srv),
	}
	v.sleep = func(context.Context, time.Duration) error { return nil }
	return v
}

func TestFFVL05_VertexRequestIsOneInstanceEuropeWest2(t *testing.T) {
	var gotPath string
	var gotHost string
	var gotBody map[string]any
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		gotPath = r.URL.Path
		gotHost = r.Host
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &gotBody); err != nil {
			t.Errorf("body: %v", err)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(unitVectorResponse())
	}))
	t.Cleanup(srv.Close)

	v := testVertex(srv, TaskDocument, "Note title")
	vec, err := v.Embed(context.Background(), []string{"hello world"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vec) != 1 || len(vec[0]) != Dimensions {
		t.Fatalf("got %d vectors", len(vec))
	}
	if calls != 1 {
		t.Fatalf("calls=%d, want 1 (one instance per request)", calls)
	}
	if !strings.Contains(gotPath, "/locations/europe-west2/publishers/google/models/gemini-embedding-001:predict") {
		t.Fatalf("path = %s", gotPath)
	}
	if strings.Contains(gotHost, "aiplatform.googleapis.com") && !strings.HasPrefix(gotHost, "europe-west2-") {
		t.Fatalf("host %s is not the regional endpoint", gotHost)
	}
	instances, _ := gotBody["instances"].([]any)
	if len(instances) != 1 {
		t.Fatalf("instances=%v, want exactly 1", instances)
	}
	inst, _ := instances[0].(map[string]any)
	if inst["task_type"] != TaskDocument || inst["content"] != "hello world" || inst["title"] != "Note title" {
		t.Fatalf("instance = %v", inst)
	}
	if v.ModelName() != "vertex:gemini-embedding-001@768" {
		t.Fatalf("ModelName=%q", v.ModelName())
	}
}

func TestFFVL05_VertexQueryTaskTypeAndOneByOne(t *testing.T) {
	var bodies []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(raw, &body)
		bodies = append(bodies, body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(unitVectorResponse())
	}))
	t.Cleanup(srv.Close)
	v := testVertex(srv, TaskQuery, "ignored-title")
	vecs, err := v.Embed(context.Background(), []string{"q1", "q2"})
	if err != nil {
		t.Fatal(err)
	}
	if len(vecs) != 2 {
		t.Fatalf("got %d", len(vecs))
	}
	if len(bodies) != 2 {
		t.Fatalf("requests=%d, want 2 (one text per request)", len(bodies))
	}
	for i, body := range bodies {
		insts, _ := body["instances"].([]any)
		if len(insts) != 1 {
			t.Fatalf("request %d instances=%d", i, len(insts))
		}
		inst, _ := insts[0].(map[string]any)
		if inst["task_type"] != TaskQuery {
			t.Fatalf("request %d task_type=%v", i, inst["task_type"])
		}
		if _, ok := inst["title"]; ok {
			t.Fatalf("query instance must not include title: %v", inst)
		}
	}
}

func TestVertexRejectsGlobalLocation(t *testing.T) {
	v := &Vertex{Project: "proj", Location: "global", Client: http.DefaultClient}
	_, err := v.Embed(context.Background(), []string{"x"})
	if !errors.Is(err, ErrNeverSent) {
		t.Fatalf("err=%v, want ErrNeverSent", err)
	}
	if err == nil || !strings.Contains(err.Error(), "europe-west2") {
		t.Fatalf("err=%v, want europe-west2 mention", err)
	}
}

func TestVertexRetries429ThenSucceeds(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		if n < 3 {
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"error":"rate"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(unitVectorResponse())
	}))
	t.Cleanup(srv.Close)
	v := testVertex(srv, TaskQuery, "")
	if _, err := v.Embed(context.Background(), []string{"q"}); err != nil {
		t.Fatal(err)
	}
	if calls.Load() != 3 {
		t.Fatalf("calls=%d, want 3", calls.Load())
	}
}

func TestVertex5xxAfterMaxTriesIsStatusError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`nope`))
	}))
	t.Cleanup(srv.Close)
	v := testVertex(srv, TaskDocument, "")
	_, err := v.Embed(context.Background(), []string{"q"})
	var se *StatusError
	if !errors.As(err, &se) || se.Status != http.StatusBadGateway {
		t.Fatalf("err=%v, want StatusError 502", err)
	}
}
