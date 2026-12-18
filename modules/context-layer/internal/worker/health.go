package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"
)

// ValidateLoopbackAddr accepts host:port only when the host is a literal
// loopback address or "localhost". The worker never binds a non-loopback
// listener: an empty host (":8080") or 0.0.0.0 is rejected.
func ValidateLoopbackAddr(addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("health addr %q: %w", addr, err)
	}
	if host == "localhost" {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return fmt.Errorf("health addr %q must be a loopback address (127.0.0.1 or ::1)", addr)
	}
	return nil
}

// HealthTask returns a task that logs task statuses every interval and, when
// addr is set, serves them on a loopback-only /healthz. It reports 503 when
// any other task is not running.
func HealthTask(s *Supervisor, addr string, interval time.Duration) (Task, error) {
	if addr != "" {
		if err := ValidateLoopbackAddr(addr); err != nil {
			return Task{}, err
		}
	}
	if interval <= 0 {
		interval = time.Minute
	}
	return Task{Name: "health", Run: func(ctx context.Context) error {
		var srv *http.Server
		if addr != "" {
			mux := http.NewServeMux()
			mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
				sts := s.Statuses()
				code := http.StatusOK
				for _, st := range sts {
					if st.Name != "health" && !st.Running {
						code = http.StatusServiceUnavailable
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(code)
				_ = json.NewEncoder(w).Encode(sts)
			})
			srv = &http.Server{Addr: addr, Handler: mux, ReadHeaderTimeout: 5 * time.Second}
			ln, err := net.Listen("tcp", addr)
			if err != nil {
				return fmt.Errorf("health listen: %w", err)
			}
			go func() {
				if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
					slog.Error("health server", "err", err)
				}
			}()
			slog.Info("health listening", "addr", ln.Addr().String())
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				if srv != nil {
					shut, cancel := context.WithTimeout(context.Background(), 5*time.Second)
					defer cancel()
					_ = srv.Shutdown(shut)
				}
				return nil
			case <-t.C:
				for _, st := range s.Statuses() {
					slog.Info("worker task", "task", st.Name, "running", st.Running, "restarts", st.Restarts)
				}
			}
		}
	}}, nil
}
