// Package worker supervises the long-running goroutines of the always-on
// worker process: the WhatsApp bridge, a health loop, and (later briefs) the
// IMAP listener and the processor.
//
// A task that returns while the process is still running, or panics, is
// restarted with exponential backoff. The supervisor returns only when its
// context is cancelled and every task has stopped, so SIGTERM is a clean exit.
package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// ErrRepeatedPanic is returned by Run when tasks panic PanicLimit times within
// PanicWindow. The process exits non-zero and systemd restarts it with a clean
// heap; a panic that keeps recurring is not something to paper over.
var ErrRepeatedPanic = errors.New("worker: repeated panics")

// Task is one supervised goroutine.
type Task struct {
	// Name appears in logs and health output. It must be unique.
	Name string
	// Run blocks until ctx is cancelled or the task fails. Returning nil
	// before ctx is cancelled is treated as an unexpected exit and restarted.
	Run func(ctx context.Context) error
}

// Status is a snapshot of one task for the health loop.
type Status struct {
	Name      string    `json:"name"`
	Running   bool      `json:"running"`
	Restarts  int       `json:"restarts"`
	LastError string    `json:"last_error,omitempty"`
	StartedAt time.Time `json:"started_at,omitempty"`
}

// Supervisor runs registered tasks.
type Supervisor struct {
	// MinBackoff and MaxBackoff bound the delay between restarts.
	MinBackoff time.Duration
	MaxBackoff time.Duration
	// StableAfter is how long a task must run before its backoff resets.
	StableAfter time.Duration
	// PanicLimit panics within PanicWindow, counted across all tasks, stop
	// the supervisor and make Run return ErrRepeatedPanic.
	PanicLimit  int
	PanicWindow time.Duration

	now func() time.Time

	mu     sync.Mutex
	tasks  []Task
	status map[string]*Status
	ran    bool
	panics []time.Time

	onTooManyPanics func()
}

// New returns a supervisor with production backoff settings.
func New() *Supervisor {
	return &Supervisor{
		MinBackoff:  2 * time.Second,
		MaxBackoff:  2 * time.Minute,
		StableAfter: 5 * time.Minute,
		PanicLimit:  3,
		PanicWindow: 10 * time.Minute,
		now:         time.Now,
		status:      map[string]*Status{},
	}
}

// Register adds a task. This is the single registration point for the
// worker's goroutines; briefs 02 (IMAP) and 03 (process) add theirs through
// it. It panics on a duplicate name or after Run has started, because both
// are programming errors.
func (s *Supervisor) Register(t Task) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ran {
		panic("worker: Register after Run")
	}
	if t.Name == "" || t.Run == nil {
		panic("worker: task needs a name and a Run func")
	}
	if _, dup := s.status[t.Name]; dup {
		panic("worker: duplicate task " + t.Name)
	}
	s.tasks = append(s.tasks, t)
	s.status[t.Name] = &Status{Name: t.Name}
}

// Statuses returns a copy of every task's state, in registration order.
func (s *Supervisor) Statuses() []Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Status, 0, len(s.tasks))
	for _, t := range s.tasks {
		out = append(out, *s.status[t.Name])
	}
	return out
}

// Run starts every task and blocks until ctx is done and all have returned.
// It returns nil on a clean shutdown.
func (s *Supervisor) Run(ctx context.Context) error {
	s.mu.Lock()
	s.ran = true
	tasks := append([]Task(nil), s.tasks...)
	s.mu.Unlock()

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var tooMany atomic.Bool
	s.onTooManyPanics = func() { tooMany.Store(true); cancel() }

	var wg sync.WaitGroup
	for _, t := range tasks {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s.supervise(ctx, t)
		}()
	}
	wg.Wait()
	if tooMany.Load() {
		slog.Error("worker_repeated_panics", "limit", s.PanicLimit, "window", s.PanicWindow.String())
		return ErrRepeatedPanic
	}
	slog.Info("worker stopped")
	return nil
}

// recordPanic notes a panic and reports whether the limit has been reached.
func (s *Supervisor) recordPanic() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	kept := s.panics[:0]
	for _, at := range s.panics {
		if now.Sub(at) < s.PanicWindow {
			kept = append(kept, at)
		}
	}
	s.panics = append(kept, now)
	return s.PanicLimit > 0 && len(s.panics) >= s.PanicLimit
}

func (s *Supervisor) supervise(ctx context.Context, t Task) {
	backoff := s.MinBackoff
	for {
		started := time.Now()
		s.update(t.Name, func(st *Status) { st.Running, st.StartedAt = true, started })
		panicked, err := safeRun(ctx, t)
		ran := time.Since(started)
		if panicked && s.recordPanic() && s.onTooManyPanics != nil {
			s.onTooManyPanics()
		}
		if ctx.Err() != nil {
			s.update(t.Name, func(st *Status) { st.Running = false })
			slog.Info("task stopped", "task", t.Name)
			return
		}
		if err == nil {
			err = fmt.Errorf("task returned before shutdown")
		}
		s.update(t.Name, func(st *Status) {
			st.Running = false
			st.Restarts++
			st.LastError = err.Error()
		})
		if s.StableAfter > 0 && ran >= s.StableAfter {
			backoff = s.MinBackoff
		}
		slog.Error("task failed; restarting", "task", t.Name, "err", err, "backoff", backoff.String())
		select {
		case <-ctx.Done():
			return
		case <-time.After(backoff):
		}
		if backoff *= 2; backoff > s.MaxBackoff {
			backoff = s.MaxBackoff
		}
	}
}

// safeRun runs t and turns a panic into an error. The panic value is never
// logged or stored: it can carry message text or an address. Only its type is
// kept.
func safeRun(ctx context.Context, t Task) (panicked bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			panicked, err = true, fmt.Errorf("panic (%T)", r)
		}
	}()
	return false, t.Run(ctx)
}

func (s *Supervisor) update(name string, fn func(*Status)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	fn(s.status[name])
}
