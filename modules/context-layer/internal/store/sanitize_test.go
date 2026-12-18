package store_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// SA-445: Postgres refuses U+0000 (22P05 in jsonb, 22021 in text), lone
// surrogate escapes and invalid UTF-8. Each of these used to fail its land
// and block the source. Every one must now land, as U+FFFD.

func storedPayload(t *testing.T, st *store.Store, source, sourceID string) map[string]any {
	t.Helper()
	var raw []byte
	if err := st.Pool.QueryRow(context.Background(),
		`SELECT payload::text FROM raw_items WHERE source = $1 AND source_id = $2`, source, sourceID).Scan(&raw); err != nil {
		t.Fatalf("read %s/%q: %v", source, sourceID, err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestLandAcceptsNULSurrogatesAndBadUTF8AsReplacementChar(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	cases := []struct {
		name    string
		payload []byte
		check   func(m map[string]any) bool
	}{
		{"NUL escape in a value", []byte(`{"subject":"a\u0000b"}`),
			func(m map[string]any) bool { return m["subject"] == "a\uFFFDb" }},
		{"NUL escape in a key", []byte(`{"x\u0000":"v"}`),
			func(m map[string]any) bool { return m["x\uFFFD"] == "v" }},
		{"NUL deep in an array", []byte(`{"to":[{"name":"\u0000"}],"n":12345678901234567890}`),
			func(m map[string]any) bool {
				to := m["to"].([]any)[0].(map[string]any)
				return to["name"] == "\uFFFD" && m["n"] != nil
			}},
		{"lone high surrogate", []byte(`{"body":"x\ud800y"}`),
			func(m map[string]any) bool { return m["body"] == "x\uFFFDy" }},
		{"lone low surrogate", []byte(`{"body":"\uDC00"}`),
			func(m map[string]any) bool { return m["body"] == "\uFFFD" }},
		{"invalid UTF-8 byte", []byte("{\"body\":\"a\xffb\"}"),
			func(m map[string]any) bool { return m["body"] == "a\uFFFDb" }},
		{"valid surrogate pair is kept", []byte(`{"body":"😀 \u0000"}`),
			func(m map[string]any) bool { return m["body"] == "\U0001F600 \uFFFD" }},
	}
	for i, c := range cases {
		id := "sanitize-" + string(rune('a'+i))
		res, err := st.Land(ctx, "email", id, c.payload, "", time.Now())
		if err != nil {
			t.Fatalf("%s: land failed: %v", c.name, err)
		}
		if !res.Changed {
			t.Fatalf("%s: not landed", c.name)
		}
		m := storedPayload(t, st, "email", id)
		if !c.check(m) {
			t.Fatalf("%s: stored %v", c.name, m)
		}
	}
}

func TestLandSanitisesSourceIDAndErrorText(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	// A Message-ID with a NUL becomes the source id.
	id := "mid:bad\x00id@example.com"
	if _, err := st.Land(ctx, "email", id, []byte(`{"subject":"s"}`), "", time.Now()); err != nil {
		t.Fatalf("land with NUL source id: %v", err)
	}
	if _, err := st.RawBySourceID(ctx, "email", "mid:bad\uFFFDid@example.com"); err != nil {
		t.Fatalf("sanitised source id not stored: %v", err)
	}
	// Landing the same id again is the same row, not a second one.
	if _, err := st.Land(ctx, "email", id, []byte(`{"subject":"s"}`), "", time.Now()); err != nil {
		t.Fatal(err)
	}
	if n, _ := st.CountRaw(ctx, "email"); n != 1 {
		t.Fatalf("rows = %d, want 1", n)
	}
	// An error text that quotes it must still record.
	if err := st.RecordFailure(ctx, "email", "land email/"+id+": failed"); err != nil {
		t.Fatalf("record failure with NUL: %v", err)
	}
	if err := st.RecordDegraded(ctx, "email", "x\x00y"); err != nil {
		t.Fatalf("record degraded with NUL: %v", err)
	}
}

func TestLandHashIsOverRawBytesSoReLandIsANoop(t *testing.T) {
	st := testutil.Store(t)
	ctx := context.Background()
	raw := []byte(`{"subject":"poison\u0000subject","body":"b\u0000"}`)
	first, err := st.Land(ctx, "whatsapp", "chat/1", raw, "", time.Now())
	if err != nil || !first.Changed {
		t.Fatalf("first land: %+v %v", first, err)
	}
	got, err := st.RawBySourceID(ctx, "whatsapp", "chat/1")
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(raw)
	if got.Hash != hex.EncodeToString(sum[:]) {
		t.Fatalf("content_hash = %s, want SHA-256 of the raw bytes", got.Hash)
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE raw_items SET process_status = 'done' WHERE source = 'whatsapp'`); err != nil {
		t.Fatal(err)
	}
	again, err := st.Land(ctx, "whatsapp", "chat/1", raw, "", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if again.Changed {
		t.Fatal("re-landing the same raw message changed the row")
	}
	if st2, _ := st.RawBySourceID(ctx, "whatsapp", "chat/1"); st2.Status != "done" {
		t.Fatalf("status = %s, want done (re-land must not reset it)", st2.Status)
	}
}

func TestSanitizeJSONLeavesCleanPayloadUntouched(t *testing.T) {
	in := []byte(`{"b":"<x> & y","a":[1,2.50,"é"]}`)
	out, err := store.SanitizeJSON(in)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != string(in) {
		t.Fatalf("clean payload rewritten: %s", out)
	}
	if _, err := store.SanitizeJSON([]byte(`{"a":`)); !errors.Is(err, store.ErrInvalidPayload) {
		t.Fatalf("broken json: %v", err)
	}
	if got := store.SanitizeText("ok\x00\xff"); got != "ok\uFFFD\uFFFD" || strings.ContainsRune(got, 0) {
		t.Fatalf("SanitizeText = %q", got)
	}
}

func TestRowSQLStateOnlyForRowFaults(t *testing.T) {
	for code, want := range map[string]bool{
		"22P05": true,  // unsupported Unicode escape
		"22021": true,  // invalid byte sequence
		"54000": true,  // index row too large
		"08006": false, // connection failure
		"42501": false, // permission denied
		"57014": false, // query cancelled
		"40001": false, // serialization failure
	} {
		got, ok := store.RowSQLState(&pgconn.PgError{Code: code})
		if ok != want || (ok && got != code) {
			t.Errorf("RowSQLState(%s) = %q, %v; want row fault %v", code, got, ok, want)
		}
	}
	if _, ok := store.RowSQLState(errors.New("connection reset by peer")); ok {
		t.Error("a plain network error counted as a row fault")
	}
	if _, ok := store.RowSQLState(context.Canceled); ok {
		t.Error("cancellation counted as a row fault")
	}
}
