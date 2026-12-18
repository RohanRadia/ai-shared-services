package worker

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"runtime"
	"sort"
	"strconv"
	"sync"
	"time"
)

// HeartbeatInterval is how often the worker logs its vitals.
const HeartbeatInterval = 5 * time.Minute

// Vitals is the in-process state the heartbeat reports: which sources have
// landed something and when, and whether the WhatsApp socket is up. It holds
// no ids and no content, so the heartbeat cannot leak any. It implements
// bridge.Vitals. The zero value is not usable; use NewVitals.
type Vitals struct {
	mu        sync.Mutex
	now       func() time.Time
	landed    map[string]time.Time
	connected map[string]bool
}

func NewVitals() *Vitals {
	return &Vitals{now: time.Now, landed: map[string]time.Time{}, connected: map[string]bool{}}
}

// Landed records that source durably landed an item just now.
func (v *Vitals) Landed(source string) {
	v.mu.Lock()
	v.landed[source] = v.now()
	v.mu.Unlock()
}

// SetConnected records whether source holds a live connection.
func (v *Vitals) SetConnected(source string, c bool) {
	v.mu.Lock()
	v.connected[source] = c
	v.mu.Unlock()
}

// Snapshot returns the age in seconds of each source's last landing (-1 when
// it has not landed since the process started) and the connected flags. Both
// maps are copies.
func (v *Vitals) Snapshot(sources ...string) (ageSeconds map[string]int64, connected map[string]bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	ageSeconds = map[string]int64{}
	connected = map[string]bool{}
	for _, s := range sources {
		if t, ok := v.landed[s]; ok {
			ageSeconds[s] = int64(v.now().Sub(t).Seconds())
		} else {
			ageSeconds[s] = -1
		}
	}
	for k, c := range v.connected {
		connected[k] = c
	}
	return ageSeconds, connected
}

// RSSBytes returns the resident set size of this process from
// /proc/self/statm, or 0 where that is unavailable (not Linux, or hidden).
func RSSBytes() int64 {
	b, err := os.ReadFile("/proc/self/statm")
	if err != nil {
		return 0
	}
	return parseStatmRSS(b, int64(os.Getpagesize()))
}

func parseStatmRSS(b []byte, pageSize int64) int64 {
	f := bytes.Fields(b)
	if len(f) < 2 {
		return 0
	}
	n, err := strconv.ParseInt(string(f[1]), 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n * pageSize
}

// HeartbeatTask logs one structured line every interval: RSS, Go heap, the age
// of each source's last landing and the WhatsApp connected flag. It is the
// fallback for guest-memory metrics when the Ops Agent is down, and it goes
// through the journal (logging stays off in the Ops Agent). Fields are
// numbers, booleans and fixed source names only.
func HeartbeatTask(v *Vitals, interval time.Duration, sources ...string) Task {
	return HeartbeatTaskExtra(v, interval, nil, sources...)
}

// ExtraMetrics returns additional heartbeat attributes (numbers and fixed
// names only; never note text, tokens, or third-party paths).
type ExtraMetrics func() []any

// HeartbeatTaskExtra is HeartbeatTask with optional extra numeric fields
// (notes_lag_s and friends).
func HeartbeatTaskExtra(v *Vitals, interval time.Duration, extra ExtraMetrics, sources ...string) Task {
	if interval <= 0 {
		interval = HeartbeatInterval
	}
	sort.Strings(sources)
	return Task{Name: "heartbeat", Run: func(ctx context.Context) error {
		beat := func() {
			var ms runtime.MemStats
			runtime.ReadMemStats(&ms)
			ages, conn := v.Snapshot(sources...)
			attrs := []any{
				"rss_mib", RSSBytes() >> 20,
				"heap_mib", ms.HeapAlloc >> 20,
				"heap_sys_mib", ms.HeapSys >> 20,
				"goroutines", runtime.NumGoroutine(),
				"whatsapp_connected", conn["whatsapp"],
			}
			for _, s := range sources {
				attrs = append(attrs, s+"_age_s", ages[s])
			}
			if extra != nil {
				attrs = append(attrs, extra()...)
			}
			slog.Info("worker_heartbeat", attrs...)
		}
		beat()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return nil
			case <-t.C:
				beat()
			}
		}
	}}
}
