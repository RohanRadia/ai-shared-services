package outboxfit

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

const r94StateSig = "outbox.outbox_item_state()"

func read050(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../migrations/050_outbox_item_state.sql")
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestR94_ItemStateGrantsAndShape(t *testing.T) {
	e := setup(t)
	for _, role := range loginRoles {
		var has bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, r94StateSig).Scan(&has); err != nil {
			t.Fatal(err)
		}
		want := role == "context_retention"
		if has != want {
			t.Errorf("%s EXECUTE on %s = %v, want %v", role, r94StateSig, has, want)
		}
	}
	var pub bool
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT EXISTS (SELECT 1 FROM pg_proc p, aclexplode(p.proacl) a
		WHERE p.oid = $1::regprocedure AND a.grantee = 0)`, r94StateSig).Scan(&pub); err != nil || pub {
		t.Fatalf("PUBLIC may execute outbox_item_state: %v %v", pub, err)
	}

	code := regexp.MustCompile(`(?m)--.*$`).ReplaceAllString(read050(t), "")
	for _, bad := range []string{
		"TO PUBLIC",
		"TO context_dispatcher",
		"TO context_mcp",
		"TO context_owner",
		"TO context_migrator",
		"TO context_writer",
		"TO context_processor",
		"TO context_approval",
		"database-url-owner",
		"GRANT SELECT",
		"GRANT INSERT",
		"GRANT UPDATE",
		"GRANT DELETE",
		"INSERT INTO",
		"UPDATE ",
		"DELETE FROM",
	} {
		if strings.Contains(code, bad) {
			t.Errorf("050 contains %q", bad)
		}
	}
	if !strings.Contains(code, "RAISE LOG") || !strings.Contains(code, "session_user") {
		t.Error("050 must RAISE LOG an audit line with session_user per call")
	}
	if !strings.Contains(code, "SET search_path = pg_catalog, outbox, pg_temp") {
		t.Error("050 must pin search_path")
	}
	// The SELECT list must not expose bodies, recipients, MIME, Message-ID or secrets.
	for _, bad := range []string{"payload", "raw_mime", "provider_id", "recipient_value", "t.body", "i.target", "i.payload"} {
		if strings.Contains(code, bad) {
			t.Errorf("050 SELECT or body mentions %q", bad)
		}
	}
}

func TestR94_ItemStateSelectOnlyNamedColumnsAndRetentionOnly(t *testing.T) {
	e := setup(t)
	var got []string
	if err := e.admin.Pool.QueryRow(ctx(t), `
		SELECT coalesce(array_agg(u.name ORDER BY u.ord), '{}')
		  FROM pg_proc p
		  JOIN pg_namespace n ON n.oid = p.pronamespace
		  JOIN unnest(p.proargmodes, p.proargnames) WITH ORDINALITY AS u(mode, name, ord) ON true
		 WHERE n.nspname = 'outbox' AND p.proname = 'outbox_item_state' AND u.mode = 't'`).Scan(&got); err != nil {
		t.Fatalf("describe columns: %v", err)
	}
	want := []string{"slot", "state", "result_code", "consumed_at", "created_at", "bound_at", "approved_at", "claimed_at", "sent_at", "terminal_at", "lease_until", "hash"}
	if len(got) != len(want) {
		t.Fatalf("columns %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("column %d = %s, want %s (all %v)", i, got[i], want[i], got)
		}
	}

	rows, err := e.retention.Pool.Query(ctx(t), `SELECT slot, state, result_code, consumed_at, created_at, bound_at, approved_at, claimed_at, sent_at, terminal_at, lease_until, hash FROM outbox.outbox_item_state()`)
	if err != nil {
		t.Fatalf("retention call: %v", err)
	}
	defer rows.Close()
	n := 0
	slots := map[int16]bool{}
	for rows.Next() {
		var slot int16
		var state, result, hash *string
		var consumedAt, createdAt, boundAt, approvedAt, claimedAt, sentAt, terminalAt, leaseUntil any
		if err := rows.Scan(&slot, &state, &result, &consumedAt, &createdAt, &boundAt, &approvedAt, &claimedAt, &sentAt, &terminalAt, &leaseUntil, &hash); err != nil {
			t.Fatalf("scan: %v", err)
		}
		slots[slot] = true
		n++
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if n != 3 || !slots[1] || !slots[2] || !slots[3] {
		t.Fatalf("rows=%d slots=%v, want slots 1,2,3", n, slots)
	}

	approval := testutil.OpenRole(t, "context_approval", 1)
	for name, st := range map[string]*struct{ q func() error }{
		"dispatcher": {func() error {
			_, err := e.dispatcher.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_item_state()`)
			return err
		}},
		"mcp": {func() error {
			_, err := e.mcp.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_item_state()`)
			return err
		}},
		"owner": {func() error {
			_, err := e.owner.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_item_state()`)
			return err
		}},
		"writer": {func() error {
			_, err := e.writer.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_item_state()`)
			return err
		}},
		"processor": {func() error {
			_, err := e.processor.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_item_state()`)
			return err
		}},
		"migrator": {func() error {
			_, err := e.migrator.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_item_state()`)
			return err
		}},
		"approval": {func() error {
			_, err := approval.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_item_state()`)
			return err
		}},
		"notes": {func() error {
			_, err := e.notes.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_item_state()`)
			return err
		}},
	} {
		if err := st.q(); err == nil {
			t.Errorf("%s executed outbox_item_state, want refusal", name)
		}
	}
}
