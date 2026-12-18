package store

import (
	"context"
	"fmt"
	"log/slog"
	"time"
)

// LandedChannel is the NOTIFY channel migration 006 raises when a raw item
// becomes pending.
const LandedChannel = "context_landed"

// ListenLanded blocks until ctx ends. It holds one pooled connection LISTENing
// on LandedChannel and does a non-blocking send on wake for every
// notification. After a lost connection it backs off, reconnects, and sends
// one wake, because notifications sent while disconnected are gone for good.
func (s *Store) ListenLanded(ctx context.Context, wake chan<- struct{}) error {
	backoff := time.Second
	for {
		err := s.listenOnce(ctx, wake, func() { backoff = time.Second })
		if ctx.Err() != nil {
			return nil
		}
		slog.Warn("listen interrupted", "channel", LandedChannel, "err", err, "retry_in", backoff)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(backoff):
		}
		if backoff < 30*time.Second {
			backoff *= 2
		}
	}
}

func (s *Store) listenOnce(ctx context.Context, wake chan<- struct{}, connected func()) error {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("listen acquire: %w", err)
	}
	// The connection stays acquired, so it counts against the pool cap. Close
	// it before Release: a LISTENing connection must not go back to the pool.
	raw := conn.Conn()
	defer func() {
		_ = raw.Close(context.WithoutCancel(ctx))
		conn.Release()
	}()
	if _, err := raw.Exec(ctx, "LISTEN "+LandedChannel); err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	connected()
	signal(wake) // cover anything that landed before LISTEN took effect
	for {
		if _, err := raw.WaitForNotification(ctx); err != nil {
			return fmt.Errorf("wait notification: %w", err)
		}
		signal(wake)
	}
}

func signal(wake chan<- struct{}) {
	select {
	case wake <- struct{}{}:
	default:
	}
}
