package worker_test

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/worker"
)

func waitStatus(t *testing.T, st *store.Store, id int64, want string) store.SyncRequest {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		r, err := st.GetSyncRequest(context.Background(), id)
		if err == nil && r.Status == want {
			return r
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("request %d never reached %s", id, want)
	return store.SyncRequest{}
}

func startSyncNow(t *testing.T, sn *worker.SyncNow) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- sn.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("sync-now exit: %v", err)
			}
		case <-time.After(5 * time.Second):
			t.Error("sync-now did not stop on cancel")
		}
	})
	time.Sleep(200 * time.Millisecond) // let LISTEN start
}

func TestSyncNowCompletesAndForgedNotifyIsOnlyAHint(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 3)
	ctx := context.Background()

	var calls atomic.Int32
	sn := &worker.SyncNow{
		Store:  writer,
		Poll:   time.Hour, // only notifications wake it
		Serial: worker.NewSyncSerial(),
		Deltas: map[string]worker.Delta{
			"icloud_mail": func(context.Context) (int, error) { calls.Add(1); return 3, nil },
		},
	}
	startSyncNow(t, sn)

	// Forged notifications with payloads and no row: nothing runs.
	for i := 0; i < 5; i++ {
		if _, err := admin.Pool.Exec(ctx, `SELECT pg_notify('sync_request', $1)`, "icloud_mail'; DROP TABLE sync_requests; --"); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(300 * time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Fatalf("forged notify with no row ran %d deltas", n)
	}

	id, _, err := admin.CreateSyncRequest(ctx, "icloud_mail", "client-a")
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if _, err := admin.Pool.Exec(ctx, `SELECT pg_notify('sync_request', 'icloud_calendar')`); err != nil {
			t.Fatal(err)
		}
	}
	r := waitStatus(t, admin, id, "done")
	time.Sleep(300 * time.Millisecond)
	if r.ResultCode != "ok" || r.ItemsNew != 3 {
		t.Fatalf("result: %+v", r)
	}
	if n := calls.Load(); n != 1 {
		t.Fatalf("one row and many notifies ran %d deltas, want 1", n)
	}
	// The table survived the forged payload.
	if _, err := admin.GetSyncRequest(ctx, id); err != nil {
		t.Fatal(err)
	}
}

func TestSyncNowResultMapping(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 3)
	ctx := context.Background()

	var mailItems atomic.Int32
	sn := &worker.SyncNow{
		Store:  writer,
		Serial: worker.NewSyncSerial(),
		MinGap: time.Millisecond,
		Deltas: map[string]worker.Delta{
			"icloud_mail":     func(context.Context) (int, error) { return int(mailItems.Load()), nil },
			"icloud_calendar": func(context.Context) (int, error) { return 0, errors.New("secret detail from the source") },
		},
	}
	run := func(source string) store.SyncRequest {
		id, _, err := admin.CreateSyncRequest(ctx, source, "client-a")
		if err != nil {
			t.Fatal(err)
		}
		sn.Drain(ctx)
		r, err := admin.GetSyncRequest(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := run("icloud_mail"); r.Status != "done" || r.ResultCode != "no_change" {
		t.Fatalf("zero new: %+v", r)
	}
	time.Sleep(5 * time.Millisecond)
	mailItems.Store(2)
	if r := run("icloud_mail"); r.Status != "done" || r.ResultCode != "ok" || r.ItemsNew != 2 {
		t.Fatalf("new items: %+v", r)
	}
	r := run("icloud_calendar")
	if r.Status != "failed" || r.ResultCode != "source_error" {
		t.Fatalf("error: %+v", r)
	}
	// A source with no handler fails closed rather than doing anything.
	if r := run("icloud_contacts"); r.Status != "failed" || r.ResultCode != "source_error" {
		t.Fatalf("no handler: %+v", r)
	}
}

func TestSyncNowSpacingAndSerialisation(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 3)
	ctx := context.Background()
	var calls atomic.Int32
	serial := worker.NewSyncSerial()
	sn := &worker.SyncNow{
		Store: writer, Serial: serial, MinGap: time.Hour,
		Deltas: map[string]worker.Delta{
			"icloud_mail": func(context.Context) (int, error) { calls.Add(1); return 1, nil },
		},
	}
	mk := func() int64 {
		id, _, err := admin.CreateSyncRequest(ctx, "icloud_mail", "client-a")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	id1 := mk()
	sn.Drain(ctx)
	id2 := mk()
	sn.Drain(ctx)
	if calls.Load() != 1 {
		t.Fatalf("deltas=%d, want 1 inside the spacing window", calls.Load())
	}
	if r, _ := admin.GetSyncRequest(ctx, id1); r.ResultCode != "ok" {
		t.Fatalf("first: %+v", r)
	}
	if r, _ := admin.GetSyncRequest(ctx, id2); r.Status != "done" || r.ResultCode != "no_change" {
		t.Fatalf("second: %+v", r)
	}

	// A timer pull holding the source lock makes a manual request busy.
	sn.MinGap = time.Millisecond
	time.Sleep(5 * time.Millisecond)
	unlock := serial.Lock("icloud_mail")
	id3 := mk()
	sn.Drain(ctx)
	unlock()
	if r, _ := admin.GetSyncRequest(ctx, id3); r.Status != "failed" || r.ResultCode != "busy" {
		t.Fatalf("busy: %+v", r)
	}
	if calls.Load() != 1 {
		t.Fatalf("busy request ran a delta")
	}
}

// The IDLE task and sync_now run one mail delta under one per-source lock.
func TestSharedDeltaSharesLockAndCheckpointPath(t *testing.T) {
	serial := worker.NewSyncSerial()
	shared := worker.Delta(serial.SharedDelta("icloud_mail"))
	if _, err := shared(context.Background()); !errors.Is(err, ingest.ErrNotConfigured) {
		t.Fatalf("unregistered: %v", err)
	}
	var calls atomic.Int32
	locked := serial.Share("icloud_mail", func(context.Context) (int, error) {
		calls.Add(1)
		return 2, nil
	})
	if n, err := locked(context.Background()); err != nil || n != 2 {
		t.Fatalf("locked: %d %v", n, err)
	}
	if n, err := shared(context.Background()); err != nil || n != 2 || calls.Load() != 2 {
		t.Fatalf("shared: %d %v calls=%d", n, err, calls.Load())
	}
	serial.Unshare("icloud_mail")
	if _, err := shared(context.Background()); !errors.Is(err, ingest.ErrNotConfigured) {
		t.Fatalf("after unshare: %v", err)
	}
}

// VL-01: notes and reconcile are valid sources with no worker task until
// VL-02. The request finishes as unsupported, not source_error, and nothing
// crashes.
func TestSyncNowNotesAndReconcileAreUnsupportedUntilVL02(t *testing.T) {
	admin := testutil.Store(t)
	writer := testutil.OpenRole(t, "context_writer", 3)
	sn := &worker.SyncNow{
		Store: writer, Poll: time.Hour, Serial: worker.NewSyncSerial(),
		Deltas: map[string]worker.Delta{},
	}
	startSyncNow(t, sn)
	for _, src := range []string{"notes", "reconcile"} {
		id, _, err := admin.CreateSyncRequest(context.Background(), src, "client-a")
		if err != nil {
			t.Fatal(err)
		}
		r := waitStatus(t, admin, id, "failed")
		if r.ResultCode != "unsupported" {
			t.Fatalf("%s: result_code %q, want unsupported", src, r.ResultCode)
		}
	}
}
