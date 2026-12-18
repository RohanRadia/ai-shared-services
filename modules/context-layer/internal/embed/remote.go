package embed

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	maxEmbedChars      = 8000
	defaultVertexModel = "gemini-embedding-001"
	defaultVertexLoc   = "europe-west2"
	defaultVertexRate  = 5.0 // requests per second
	// VertexMaxTries is the retry budget; a reservation must cover this many tries.
	VertexMaxTries = 5
)

// ErrNeverSent means the provider was not invoked (bad config, no token,
// rejected location). Ledger wrappers must Fail the reservation.
var ErrNeverSent = errors.New("embed: request was never sent")

// StatusError is an HTTP status from a provider that was actually called.
type StatusError struct {
	Status int
	Body   string
}

func (e *StatusError) Error() string {
	if e == nil {
		return "embed: http status"
	}
	if e.Body == "" {
		return fmt.Sprintf("embed: http %d", e.Status)
	}
	return fmt.Sprintf("embed: http %d: %s", e.Status, e.Body)
}

// Task types for gemini-embedding-001 (Vertex text-embeddings API).
const (
	TaskDocument = "RETRIEVAL_DOCUMENT"
	TaskQuery    = "RETRIEVAL_QUERY"
)

// Vertex calls gemini-embedding-001 on Vertex AI in europe-west2 only.
// Each Embed call sends one instance per request (the model rejects a batch).
// Documents use RETRIEVAL_DOCUMENT (with title when set); queries use
// RETRIEVAL_QUERY. A token bucket defaults to 5 requests/s. 429 and 5xx are
// retried with exponential backoff and jitter, at most 5 tries.
type Vertex struct {
	Project  string
	Location string
	Model    string
	TaskType string
	Title    string
	Client   *http.Client
	Rate     float64 // requests per second; 0 means defaultVertexRate

	mu       sync.Mutex
	nextSlot time.Time
	sleep    func(context.Context, time.Duration) error
	now      func() time.Time
}

// ModelName is the chunk-key form vertex:gemini-embedding-001@768.
func (v *Vertex) ModelName() string {
	model := v.Model
	if model == "" {
		model = defaultVertexModel
	}
	return fmt.Sprintf("vertex:%s@%d", model, Dimensions)
}

func (v *Vertex) Dimensions() int { return Dimensions }

func (v *Vertex) location() (string, error) {
	loc := strings.TrimSpace(v.Location)
	if loc == "" {
		loc = defaultVertexLoc
	}
	if !strings.EqualFold(loc, defaultVertexLoc) {
		return "", fmt.Errorf("%w: vertex location must be %s (never global), got %q", ErrNeverSent, defaultVertexLoc, loc)
	}
	return defaultVertexLoc, nil
}

func (v *Vertex) modelID() string {
	if strings.TrimSpace(v.Model) == "" {
		return defaultVertexModel
	}
	return strings.TrimSpace(v.Model)
}

func (v *Vertex) taskType() string {
	switch strings.ToUpper(strings.TrimSpace(v.TaskType)) {
	case TaskQuery:
		return TaskQuery
	default:
		return TaskDocument
	}
}

func (v *Vertex) rate() float64 {
	if v.Rate > 0 {
		return v.Rate
	}
	return defaultVertexRate
}

func (v *Vertex) nowFn() func() time.Time {
	if v.now != nil {
		return v.now
	}
	return time.Now
}

func (v *Vertex) sleepFn() func(context.Context, time.Duration) error {
	if v.sleep != nil {
		return v.sleep
	}
	return func(ctx context.Context, d time.Duration) error {
		t := time.NewTimer(d)
		defer t.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-t.C:
			return nil
		}
	}
}

func (v *Vertex) waitTurn(ctx context.Context) error {
	interval := time.Duration(float64(time.Second) / v.rate())
	now := v.nowFn()()
	v.mu.Lock()
	slot := v.nextSlot
	if slot.Before(now) {
		slot = now
	}
	v.nextSlot = slot.Add(interval)
	v.mu.Unlock()
	wait := slot.Sub(now)
	if wait <= 0 {
		return nil
	}
	return v.sleepFn()(ctx, wait)
}

func (v *Vertex) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	loc, err := v.location()
	if err != nil {
		return nil, err
	}
	if v.Project == "" {
		return nil, fmt.Errorf("%w: VERTEX_PROJECT is required", ErrNeverSent)
	}
	client := v.Client
	if client == nil {
		ts, err := google.DefaultTokenSource(ctx, "https://www.googleapis.com/auth/cloud-platform")
		if err != nil {
			return nil, fmt.Errorf("%w: vertex token: %v", ErrNeverSent, err)
		}
		client = oauth2.NewClient(ctx, ts)
	}
	out := make([][]float32, len(texts))
	for i, text := range texts {
		vec, err := v.embedOne(ctx, client, loc, text)
		if err != nil {
			return nil, err
		}
		out[i] = vec
	}
	return out, nil
}

func (v *Vertex) embedOne(ctx context.Context, client *http.Client, loc, text string) ([]float32, error) {
	instance := map[string]string{
		"content":   clip(text),
		"task_type": v.taskType(),
	}
	if v.taskType() == TaskDocument {
		if title := strings.TrimSpace(v.Title); title != "" {
			instance["title"] = clip(title)
		}
	}
	body, err := json.Marshal(map[string]any{
		"instances": []map[string]string{instance},
		"parameters": map[string]any{
			"outputDimensionality": Dimensions,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrNeverSent, err)
	}
	endpoint := fmt.Sprintf("https://%s-aiplatform.googleapis.com/v1/projects/%s/locations/%s/publishers/google/models/%s:predict",
		loc, v.Project, loc, v.modelID())
	var last error
	for try := 0; try < VertexMaxTries; try++ {
		if err := v.waitTurn(ctx); err != nil {
			if try == 0 {
				return nil, fmt.Errorf("%w: %v", ErrNeverSent, err)
			}
			return nil, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrNeverSent, err)
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			// The request left the process; treat as unknown / timeout.
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			last = err
			if try == VertexMaxTries-1 {
				return nil, fmt.Errorf("vertex embed: %w", err)
			}
			if err := v.backoff(ctx, try); err != nil {
				return nil, err
			}
			continue
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()
		if readErr != nil {
			last = readErr
			if try == VertexMaxTries-1 {
				return nil, readErr
			}
			if err := v.backoff(ctx, try); err != nil {
				return nil, err
			}
			continue
		}
		if resp.StatusCode == http.StatusOK {
			return parseVertexPrediction(raw)
		}
		se := &StatusError{Status: resp.StatusCode, Body: clipErr(raw)}
		last = se
		if !retryableStatus(resp.StatusCode) || try == VertexMaxTries-1 {
			return nil, se
		}
		if err := v.backoff(ctx, try); err != nil {
			return nil, err
		}
	}
	if last != nil {
		return nil, last
	}
	return nil, errors.New("vertex embed: retries exhausted")
}

func retryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code >= 500
}

func (v *Vertex) backoff(ctx context.Context, try int) error {
	// Exponential backoff with full jitter: [0, 100ms * 2^try].
	cap := 100 * time.Millisecond * time.Duration(1<<try)
	d := time.Duration(rand.Int63n(int64(cap) + 1))
	return v.sleepFn()(ctx, d)
}

func parseVertexPrediction(raw []byte) ([]float32, error) {
	var parsed struct {
		Predictions []struct {
			Embeddings struct {
				Values []float32 `json:"values"`
			} `json:"embeddings"`
		} `json:"predictions"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("vertex embed decode: %w", err)
	}
	if len(parsed.Predictions) != 1 {
		return nil, fmt.Errorf("vertex embed returned %d vectors, want 1", len(parsed.Predictions))
	}
	values := parsed.Predictions[0].Embeddings.Values
	if len(values) != Dimensions {
		return nil, fmt.Errorf("vertex embed dim %d, want %d", len(values), Dimensions)
	}
	return normalise(values), nil
}

// OpenAI calls an OpenAI-compatible /embeddings endpoint.
type OpenAI struct {
	BaseURL string
	APIKey  string
	Model   string
	Client  *http.Client
}

func (o *OpenAI) Dimensions() int { return Dimensions }

func (o *OpenAI) Embed(ctx context.Context, texts []string) ([][]float32, error) {
	client := o.Client
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second}
	}
	inputs := make([]string, len(texts))
	for i, t := range texts {
		inputs[i] = clip(t)
	}
	body, err := json.Marshal(map[string]any{
		"model":      o.Model,
		"input":      inputs,
		"dimensions": Dimensions,
	})
	if err != nil {
		return nil, err
	}
	endpoint := strings.TrimRight(o.BaseURL, "/") + "/embeddings"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+o.APIKey)
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("openai embed: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &StatusError{Status: resp.StatusCode, Body: clipErr(raw)}
	}
	var parsed struct {
		Data []struct {
			Index     int       `json:"index"`
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return nil, fmt.Errorf("openai embed decode: %w", err)
	}
	if len(parsed.Data) != len(texts) {
		return nil, fmt.Errorf("openai embed returned %d vectors for %d texts", len(parsed.Data), len(texts))
	}
	out := make([][]float32, len(texts))
	for _, row := range parsed.Data {
		if row.Index < 0 || row.Index >= len(out) {
			return nil, fmt.Errorf("openai embed index %d out of range", row.Index)
		}
		if len(row.Embedding) != Dimensions {
			return nil, fmt.Errorf("openai embed dim %d, want %d", len(row.Embedding), Dimensions)
		}
		out[row.Index] = normalise(row.Embedding)
	}
	for i, v := range out {
		if v == nil {
			return nil, fmt.Errorf("openai embed missing vector %d", i)
		}
	}
	return out, nil
}

func clip(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return " "
	}
	if len(s) > maxEmbedChars {
		return s[:maxEmbedChars]
	}
	return s
}

func clipErr(b []byte) string {
	s := string(b)
	if len(s) > 300 {
		return s[:300]
	}
	return s
}

func normalise(v []float32) []float32 {
	var norm float64
	for _, x := range v {
		norm += float64(x) * float64(x)
	}
	if norm == 0 {
		return v
	}
	inv := float32(1 / math.Sqrt(norm))
	out := make([]float32, len(v))
	for i, x := range v {
		out[i] = x * inv
	}
	return out
}
