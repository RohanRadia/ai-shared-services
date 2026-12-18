package worker

import (
	"context"
	"errors"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func fast() *Supervisor {
	s := New()
	s.MinBackoff, s.MaxBackoff, s.StableAfter = time.Millisecond, 5*time.Millisecond, time.Hour
	return s
}

func TestRestartsFailingTask(t *testing.T) {
	s := fast()
	var calls atomic.Int32
	done := make(chan struct{})
	s.Register(Task{Name: "flaky", Run: func(ctx context.Context) error {
		if calls.Add(1) < 3 {
			return errors.New("boom")
		}
		close(done)
		<-ctx.Done()
		return nil
	}})
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() { res <- s.Run(ctx) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("task was not restarted")
	}
	st := s.Statuses()[0]
	if st.Restarts != 2 || !st.Running {
		t.Fatalf("status = %+v", st)
	}
	cancel()
	if err := <-res; err != nil {
		t.Fatal(err)
	}
}

func TestRestartsPanickingTask(t *testing.T) {
	s := fast()
	var calls atomic.Int32
	done := make(chan struct{})
	s.Register(Task{Name: "panicky", Run: func(ctx context.Context) error {
		if calls.Add(1) == 1 {
			panic("oops")
		}
		close(done)
		<-ctx.Done()
		return nil
	}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Run(ctx) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("panicking task was not restarted")
	}
}

func TestUnexpectedNilReturnRestarts(t *testing.T) {
	s := fast()
	var calls atomic.Int32
	done := make(chan struct{})
	s.Register(Task{Name: "quitter", Run: func(ctx context.Context) error {
		if calls.Add(1) == 2 {
			close(done)
			<-ctx.Done()
		}
		return nil
	}})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = s.Run(ctx) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("task returning nil was not restarted")
	}
}

func TestCleanShutdownOnSIGTERM(t *testing.T) {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	s := fast()
	var stopped atomic.Int32
	started := make(chan struct{}, 2)
	for _, name := range []string{"a", "b"} {
		s.Register(Task{Name: name, Run: func(ctx context.Context) error {
			started <- struct{}{}
			<-ctx.Done()
			stopped.Add(1)
			return ctx.Err()
		}})
	}
	res := make(chan error, 1)
	go func() { res <- s.Run(ctx) }()
	<-started
	<-started
	if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-res:
		if err != nil {
			t.Fatalf("Run = %v, want nil", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor did not stop on SIGTERM")
	}
	if stopped.Load() != 2 {
		t.Fatalf("stopped = %d", stopped.Load())
	}
	for _, st := range s.Statuses() {
		if st.Restarts != 0 || st.Running {
			t.Fatalf("status = %+v", st)
		}
	}
}

func TestRegisterGuards(t *testing.T) {
	s := fast()
	s.Register(Task{Name: "x", Run: func(context.Context) error { return nil }})
	for name, fn := range map[string]func(){
		"duplicate": func() { s.Register(Task{Name: "x", Run: func(context.Context) error { return nil }}) },
		"empty":     func() { s.Register(Task{}) },
	} {
		func() {
			defer func() {
				if recover() == nil {
					t.Errorf("%s: expected panic", name)
				}
			}()
			fn()
		}()
	}
}

func TestValidateLoopbackAddr(t *testing.T) {
	for _, ok := range []string{"127.0.0.1:9000", "[::1]:9000", "localhost:9000", "127.0.0.2:1"} {
		if err := ValidateLoopbackAddr(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{":9000", "0.0.0.0:9000", "10.8.0.2:9000", "[::]:9000", "example.com:80", "9000"} {
		if err := ValidateLoopbackAddr(bad); err == nil {
			t.Errorf("%s: want error", bad)
		}
	}
}

func TestHealthTaskRejectsPublicBind(t *testing.T) {
	if _, err := HealthTask(New(), "0.0.0.0:8080", time.Second); err == nil {
		t.Fatal("want error")
	}
}

func TestCheckEnv(t *testing.T) {
	env := map[string]string{}
	get := func(k string) string { return env[k] }
	if err := CheckEnv(get); err != nil {
		t.Fatal(err)
	}
	env["DATABASE_URL_BOOTSTRAP"] = "x"
	if err := CheckEnv(get); err == nil {
		t.Fatal("want error")
	}
}

func TestResolveDSNEnforcesRoleUser(t *testing.T) {
	t.Setenv("DATABASE_URL_WRITER", "postgres://postgres:pw@10.90.0.3:5432/context?sslmode=require")
	_, err := ResolveDSN(context.Background(), RoleWriter)
	if err == nil {
		t.Fatal("postgres login must be refused")
	}
	if msg := err.Error(); contains(msg, "pw@") || contains(msg, "10.90.0.3") {
		t.Fatalf("error leaks the URL: %v", err)
	}
	t.Setenv("DATABASE_URL_WRITER", "postgres://context_migrator:pw@10.90.0.3:5432/context")
	if _, err := ResolveDSN(context.Background(), RoleWriter); err == nil {
		t.Fatal("migrator login must be refused")
	}
	t.Setenv("DATABASE_URL_WRITER", "postgres://context_writer:pw@10.90.0.3:5432/context?sslmode=require")
	got, err := ResolveDSN(context.Background(), RoleWriter)
	if err != nil || got == "" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestResolveDSNFromFile(t *testing.T) {
	f := t.TempDir() + "/dsn"
	if err := os.WriteFile(f, []byte("postgres://context_writer:pw@h:5432/context\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DATABASE_URL_WRITER_FILE", f)
	got, err := ResolveDSN(context.Background(), RoleWriter)
	if err != nil || got != "postgres://context_writer:pw@h:5432/context" {
		t.Fatalf("got %q, %v", got, err)
	}
}

func TestResolveDSNRequiresSource(t *testing.T) {
	if _, err := ResolveDSN(context.Background(), RoleWriter); err == nil {
		t.Fatal("want error")
	}
	if _, err := ResolveDSN(context.Background(), "root"); err == nil {
		t.Fatal("want error for unknown role")
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

func TestPanicDoesNotStopSiblingTask(t *testing.T) {
	s := fast()
	var sibling atomic.Bool
	var calls atomic.Int32
	s.Register(Task{Name: "imap", Run: func(ctx context.Context) error {
		if calls.Add(1) == 1 {
			panic("secret message text")
		}
		<-ctx.Done()
		return nil
	}})
	s.Register(Task{Name: "whatsapp", Run: func(ctx context.Context) error {
		sibling.Store(true)
		<-ctx.Done()
		return nil
	}})
	ctx, cancel := context.WithCancel(context.Background())
	res := make(chan error, 1)
	go func() { res <- s.Run(ctx) }()
	for calls.Load() < 2 { // the panic happened and the task was restarted
		time.Sleep(time.Millisecond)
	}
	for _, st := range s.Statuses() {
		if st.Name == "whatsapp" && (!st.Running || st.Restarts != 0) {
			t.Fatalf("sibling disturbed: %+v", st)
		}
		if st.LastError != "" && contains(st.LastError, "secret message text") {
			t.Fatalf("panic payload kept in status: %q", st.LastError)
		}
	}
	cancel()
	<-res
	if !sibling.Load() {
		t.Fatal("sibling never ran")
	}
}

func TestThreePanicsInWindowExitProcess(t *testing.T) {
	s := fast()
	s.MinBackoff, s.MaxBackoff = time.Millisecond, time.Millisecond
	var calls atomic.Int32
	s.Register(Task{Name: "p", Run: func(ctx context.Context) error {
		calls.Add(1)
		panic("x")
	}})
	s.Register(Task{Name: "other", Run: func(ctx context.Context) error { <-ctx.Done(); return nil }})
	res := make(chan error, 1)
	go func() { res <- s.Run(context.Background()) }()
	select {
	case err := <-res:
		if !errors.Is(err, ErrRepeatedPanic) {
			t.Fatalf("err = %v, want ErrRepeatedPanic", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("supervisor did not give up")
	}
	if n := calls.Load(); n != 3 {
		t.Fatalf("task ran %d times, want 3", n)
	}
}

func TestPanicsOutsideWindowAreForgotten(t *testing.T) {
	s := fast()
	clock := time.Unix(0, 0)
	s.now = func() time.Time { return clock }
	for i := 0; i < 10; i++ {
		if s.recordPanic() {
			t.Fatalf("panic %d tripped the limit although each was 11 minutes apart", i)
		}
		clock = clock.Add(11 * time.Minute)
	}
	// Three inside the window trip it.
	s.recordPanic()
	clock = clock.Add(time.Minute)
	s.recordPanic()
	clock = clock.Add(time.Minute)
	if !s.recordPanic() {
		t.Fatal("three panics inside ten minutes must trip the limit")
	}
}

func TestCheckUnitEnvSplitsTheUnits(t *testing.T) {
	env := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if err := CheckUnitEnv(UnitWhatsApp, env(map[string]string{"WHATSAPP_SESSION_DIR": "/x"})); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"ICLOUD_USERNAME", "ICLOUD_APP_PASSWORD", "IMAP_PASSWORD"} {
		if err := CheckUnitEnv(UnitWhatsApp, env(map[string]string{k: "v"})); err == nil {
			t.Errorf("whatsapp unit must refuse %s", k)
		}
	}
	if err := CheckUnitEnv(UnitSync, env(map[string]string{"WHATSAPP_SESSION_DIR": "/x"})); err == nil {
		t.Error("sync unit must refuse a session dir")
	}
	if err := CheckUnitEnv(UnitSync, env(nil)); err != nil {
		t.Fatal(err)
	}
	if err := CheckUnitEnv(UnitAll, env(map[string]string{"ICLOUD_USERNAME": "u", "WHATSAPP_SESSION_DIR": "/x"})); err != nil {
		t.Fatalf("default unit must accept both halves: %v", err)
	}
	if err := CheckUnitEnv("other", env(nil)); err == nil {
		t.Error("unknown unit must be refused")
	}
}
