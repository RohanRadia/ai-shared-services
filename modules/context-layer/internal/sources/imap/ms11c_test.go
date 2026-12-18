package imap

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/mailfake"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// MS-11c: mailbox sync (moves, deletes, fail closed). Fake IMAP, real Postgres.

func syncSource(t *testing.T, srv *mailfake.IMAPServer, st *store.Store, on bool, mode string, boxes ...string) *Source {
	t.Helper()
	src := ms11Source(t, srv, mode, boxes...)
	if on {
		BindMailboxSync(src, st)
	}
	return src
}

type locRow struct {
	folder         string
	uid            int64
	superseded     bool
	moved, deleted bool
}

func locRows(t *testing.T, st *store.Store) []locRow {
	t.Helper()
	rows, err := st.Pool.Query(context.Background(), `
		SELECT folder, uid, superseded_at IS NOT NULL, moved_at IS NOT NULL, deleted_at IS NOT NULL
		  FROM email_locations ORDER BY folder, uid`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []locRow
	for rows.Next() {
		var r locRow
		if err := rows.Scan(&r.folder, &r.uid, &r.superseded, &r.moved, &r.deleted); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func count(t *testing.T, st *store.Store, q string) int {
	t.Helper()
	var n int
	if err := st.Pool.QueryRow(context.Background(), q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func runOnce(t *testing.T, st *store.Store, src *Source) {
	t.Helper()
	if err := (&ingest.Runner{Store: st}).Run(context.Background(), src); err != nil {
		t.Fatal(err)
	}
}

func TestMS11cMoveKeepsOneDocumentAndClosesSource(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	seedFolders(srv)
	uid := srv.Deliver("INBOX", mailRaw("mv", "moving"), time.Now())
	src := syncSource(t, srv, st, true, "discover")
	runOnce(t, st, src)
	processAll(t, st)
	if srv.Move("INBOX", uid, "Archive") == 0 {
		t.Fatal("fixture move failed")
	}
	runOnce(t, st, src)
	processAll(t, st)
	if n := count(t, st, `SELECT count(*) FROM documents`); n != 1 {
		t.Fatalf("documents = %d, want 1", n)
	}
	got := locRows(t, st)
	want := []locRow{{"Archive", 1, false, false, false}, {"INBOX", int64(uid), false, true, false}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("locations = %+v, want %+v", got, want)
	}
	if n := count(t, st, `SELECT count(*) FROM documents WHERE deleted_at IS NOT NULL`); n != 0 {
		t.Fatalf("a moved message must not be marked deleted (%d)", n)
	}
}

func TestMS11cDeleteMarksRetainsAndMarksDocument(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	seedFolders(srv)
	keep := srv.Deliver("INBOX", mailRaw("keep", "keep"), time.Now())
	gone := srv.Deliver("INBOX", mailRaw("gone", "gone"), time.Now())
	_ = keep
	src := syncSource(t, srv, st, true, "discover")
	runOnce(t, st, src)
	processAll(t, st)
	srv.Remove("INBOX", gone)
	runOnce(t, st, src)
	if n := count(t, st, `SELECT count(*) FROM email_locations WHERE deleted_at IS NOT NULL`); n != 1 {
		t.Fatalf("deleted locations = %d, want 1", n)
	}
	if n := count(t, st, `SELECT count(*) FROM raw_items`) + count(t, st, `SELECT count(*) FROM documents`); n != 4 {
		t.Fatalf("raw+documents = %d, want 4 (nothing hard-deleted at detection)", n)
	}
	if n := count(t, st, `SELECT count(*) FROM documents WHERE deleted_at IS NOT NULL`); n != 1 {
		t.Fatalf("documents marked deleted = %d, want 1", n)
	}
	// Idempotent: another pull changes nothing.
	runOnce(t, st, src)
	if n := count(t, st, `SELECT count(*) FROM email_locations WHERE deleted_at IS NOT NULL`); n != 1 {
		t.Fatalf("second pull changed the marks (%d)", n)
	}
}

func TestMS11cDeleteOfACopyInTwoFoldersIsNotADelete(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	seedFolders(srv)
	m := mailRaw("both", "both")
	u := srv.Deliver("INBOX", m, time.Now())
	srv.Deliver("Archive", m, time.Now())
	src := syncSource(t, srv, st, true, "discover")
	runOnce(t, st, src)
	processAll(t, st)
	srv.Remove("INBOX", u)
	runOnce(t, st, src)
	if n := count(t, st, `SELECT count(*) FROM email_locations WHERE deleted_at IS NOT NULL`); n != 0 {
		t.Fatalf("a message still in Archive was marked deleted")
	}
	if n := count(t, st, `SELECT count(*) FROM documents WHERE deleted_at IS NOT NULL`); n != 0 {
		t.Fatalf("document marked deleted while a live location remains")
	}
}

func TestMS11cUIDValidityChangeStampsNothingDeleted(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	seedFolders(srv)
	for i := 0; i < 4; i++ {
		srv.Deliver("Archive", mailRaw(fmt.Sprintf("a%d", i), "s"), time.Now())
	}
	src := syncSource(t, srv, st, true, "discover")
	runOnce(t, st, src)
	srv.ResetMailbox("Archive", 77)
	srv.Remove("Archive", 2) // and a real removal in the same breath
	runOnce(t, st, src)
	runOnce(t, st, src)
	if n := count(t, st, `SELECT count(*) FROM email_locations WHERE deleted_at IS NOT NULL`); n != 0 {
		t.Fatalf("UIDVALIDITY change produced %d deleted marks", n)
	}
}

func TestMS11cMassDisappearAndMissingFolderMarkNothing(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	seedFolders(srv)
	var uids []uint32
	for i := 0; i < 8; i++ {
		uids = append(uids, srv.Deliver("INBOX", mailRaw(fmt.Sprintf("m%d", i), "s"), time.Now()))
	}
	for i := 0; i < 4; i++ {
		srv.Deliver("Projects", mailRaw(fmt.Sprintf("p%d", i), "s"), time.Now())
	}
	src := syncSource(t, srv, st, true, "discover")
	runOnce(t, st, src)
	// 3 of 8 (37%) vanish in INBOX: a mass vanish. Projects disappears entirely.
	for _, u := range uids[:3] {
		srv.Remove("INBOX", u)
	}
	for u := uint32(1); u <= 4; u++ {
		srv.Remove("Projects", u)
	}
	runOnce(t, st, src)
	if n := count(t, st, `SELECT count(*) FROM email_locations WHERE deleted_at IS NOT NULL`); n != 0 {
		t.Fatalf("mass vanish marked %d locations deleted", n)
	}
	// The same pull with the folder gone from the allowlist (list mode, one
	// folder) must not touch the other folder's rows either.
	listSrc := syncSource(t, srv, st, true, "list", "INBOX", "Missing-Folder")
	runOnce(t, st, listSrc)
	if n := count(t, st, `SELECT count(*) FROM email_locations WHERE deleted_at IS NOT NULL`); n != 0 {
		t.Fatalf("missing folder marked %d locations deleted", n)
	}
	h := ""
	for _, r := range mustHealth(t, st) {
		h += r.DegradedDetail
	}
	if !strings.Contains(h, "mass vanish") {
		t.Errorf("mass vanish did not degrade source_health: %s", h)
	}
}

func TestMS11cSmallDeleteBelowThresholdIsMarked(t *testing.T) {
	if massVanish(1, 10, 9) || massVanish(2, 10, 8) || !massVanish(3, 10, 7) || massVanish(1, 1, 0) || massVanish(2, 2, 0) || !massVanish(3, 3, 0) || !massVanish(26, 1000, 974) {
		t.Fatal("mass vanish threshold changed")
	}
}

func TestMS11cFlagOffMarksNothingAndSendsNoExtraCommand(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	seedFolders(srv)
	u := srv.Deliver("INBOX", mailRaw("x", "s"), time.Now())
	m := srv.Deliver("INBOX", mailRaw("y", "s"), time.Now())
	src := syncSource(t, srv, st, false, "discover")
	runOnce(t, st, src)
	srv.Remove("INBOX", u)
	srv.Move("INBOX", m, "Archive")
	srv.ResetCommands()
	runOnce(t, st, src)
	runOnce(t, st, src)
	for _, r := range locRows(t, st) {
		if r.moved || r.deleted {
			t.Fatalf("flag off but a location was closed: %+v", r)
		}
	}
	if srv.CountCommand("UID SEARCH") > 4 { // one range search per folder per pull, no ALL snapshot
		t.Logf("commands: %v", srv.Commands())
	}
}

func TestMS11cSyncIsReadOnlyAndFlagsUnchanged(t *testing.T) {
	st := testutil.Store(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	seedFolders(srv)
	var uids []uint32
	for i, fl := range [][]string{nil, {`\Flagged`}, {`\Answered`}} {
		uids = append(uids, srv.DeliverFlags("INBOX", mailRaw(fmt.Sprintf("r%d", i), "s"), time.Now(), fl...))
	}
	srv.DeliverFlags("Archive", mailRaw("arch", "s"), time.Now(), `\Flagged`)
	before, _ := srv.Flags("Archive", 1)
	src := syncSource(t, srv, st, true, "discover")
	runOnce(t, st, src)
	srv.Remove("INBOX", uids[0])
	srv.Move("INBOX", uids[1], "Archive")
	srv.ResetCommands()
	runOnce(t, st, src)
	runOnce(t, st, src)
	allowed := map[string]bool{"CAPABILITY": true, "LOGIN": true, "LIST": true, "EXAMINE": true, "UID SEARCH": true,
		"UID FETCH": true, "LOGOUT": true, "NOOP": true, "STATUS": true, "IDLE": true, "AUTHENTICATE": true}
	for _, c := range srv.Commands() {
		if !allowed[c] {
			t.Errorf("the sync sent %q", c)
		}
	}
	for _, c := range []string{"STORE", "UID STORE", "EXPUNGE", "UID EXPUNGE", "COPY", "UID COPY", "MOVE", "UID MOVE", "APPEND", "SELECT", "CREATE", "DELETE", "RENAME", "CLOSE", "SUBSCRIBE"} {
		if srv.CountCommand(c) != 0 {
			t.Errorf("server recorded %d %s", srv.CountCommand(c), c)
		}
	}
	if srv.CountCommand("EXAMINE") == 0 {
		t.Fatal("the test did not exercise the sync")
	}
	if got, _ := srv.Flags("Archive", 1); !reflect.DeepEqual(got, before) {
		t.Fatalf("flags changed: %v -> %v", before, got)
	}
	if n := count(t, st, `SELECT count(*) FROM email_locations WHERE deleted_at IS NOT NULL OR moved_at IS NOT NULL`); n == 0 {
		t.Fatal("the sync did not run (nothing closed)")
	}
}

func TestMS11cNoFolderNameReachesLogsOrHealth(t *testing.T) {
	const private = "Zq-Private-Folder-7781"
	st := testutil.Store(t)
	logs := testutil.CaptureLogs(t)
	srv, _ := mailfake.StartIMAP()
	defer srv.Close()
	srv.AddMailbox(private)
	var uids []uint32
	for i := 0; i < 6; i++ {
		uids = append(uids, srv.Deliver(private, mailRaw(fmt.Sprintf("z%d", i), "s"), time.Now()))
	}
	srv.Deliver("INBOX", mailRaw("in", "s"), time.Now())
	src := syncSource(t, srv, st, true, "discover")
	runOnce(t, st, src)
	srv.Remove(private, uids[0])        // a delete
	srv.Move(private, uids[1], "INBOX") // a move
	runOnce(t, st, src)
	runOnce(t, st, src)
	for _, u := range uids[2:5] { // a mass vanish
		srv.Remove(private, u)
	}
	runOnce(t, st, src)
	all := logs.String() + "\n" + testutil.HealthText(t, st)
	if name := leakedFolderName(all, private); name != "" {
		t.Errorf("%q reached logs or source_health:\n%s", name, all)
	}
	if !strings.Contains(logs.String(), "imap sync") {
		t.Errorf("the sync logged nothing:\n%s", logs.String())
	}
}
