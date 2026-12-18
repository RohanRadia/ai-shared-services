package ingest

import (
	"context"
	"strings"
	"sync"
)

type degradedKey struct{}

// DegradedSink collects what a puller reports through Degrade during one pull.
type DegradedSink struct {
	mu      sync.Mutex
	details []string
}

// WithDegradedSink returns a context whose Degrade calls land in the sink.
// The Runner does this for every pull; tests may do it directly.
func WithDegradedSink(ctx context.Context) (context.Context, *DegradedSink) {
	sink := &DegradedSink{}
	return context.WithValue(ctx, degradedKey{}, sink), sink
}

// Degrade tells the runner that this pull succeeded or failed with data
// deliberately left behind (for example a skipped IMAP UID). detail must not
// contain message content. It is a no-op when the context has no sink.
func Degrade(ctx context.Context, detail string) {
	sink, _ := ctx.Value(degradedKey{}).(*DegradedSink)
	if sink == nil || strings.TrimSpace(detail) == "" {
		return
	}
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, d := range sink.details {
		if d == detail {
			return
		}
	}
	sink.details = append(sink.details, detail)
}

// Detail joins every reported detail, or returns "" when there are none.
func (s *DegradedSink) Detail() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.details, "; ")
}
