package dav_test

import (
	"context"
	"testing"

	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// SA-446: iCloud event and card UIDs, and the hrefs built from them, are
// often address-shaped ("1700000000000.aaeed00a@Nodemailer"). No DAV error
// path may put one in a log line, a returned error or source_health.

const davUID = "1700000000000.aaeed00a@Nodemailer"

var davIDs = []string{davUID, "Nodemailer", "1700000000000.aaeed00a", "user@example.test"}

// runLogged does a clean first pull, applies change (which must alter the
// collection so the second pull lists it), then runs the second pull through
// RunAll, which logs the failure, and checks every output for identifiers.
func runLogged(t *testing.T, f *fakeDAV, change func()) {
	t.Helper()
	st := testutil.Store(t)
	ctx := context.Background()
	if err := (&ingest.Runner{Store: st}).RunAll(ctx, f.puller(t, st, nil)); err != nil {
		t.Fatalf("first pull: %v", err)
	}
	change()
	logs := testutil.CaptureLogs(t)
	err := (&ingest.Runner{Store: st}).RunAll(ctx, f.puller(t, st, nil))
	if err == nil {
		t.Fatal("want the second pull to fail")
	}
	if !logs.Has(t, "source pull failed") {
		t.Fatalf("failure not logged: %s", logs)
	}
	testutil.AssertNoIdentifiers(t, "slog output", logs.String(), davIDs...)
	testutil.AssertNoIdentifiers(t, "returned error", err.Error(), davIDs...)
	testutil.AssertNoIdentifiers(t, "source_health", testutil.HealthText(t, st), davIDs...)
}

func TestDAVLandFailureLogsNoUID(t *testing.T) {
	f := newFake(t)
	f.put(davUID+".vcf", davUID, "Ada")
	st := testutil.Store(t)
	testutil.FailLanding(t, st)
	logs := testutil.CaptureLogs(t)
	err := (&ingest.Runner{Store: st}).RunAll(context.Background(), f.puller(t, st, nil))
	if err == nil {
		t.Fatal("a failed land must fail the pull")
	}
	if !logs.Has(t, "source pull failed") {
		t.Fatalf("failure not logged: %s", logs)
	}
	testutil.AssertNoIdentifiers(t, "slog output", logs.String(), davIDs...)
	testutil.AssertNoIdentifiers(t, "returned error", err.Error(), davIDs...)
	testutil.AssertNoIdentifiers(t, "source_health", testutil.HealthText(t, st), davIDs...)
}

func TestDAVFetchFailureLogsNoHref(t *testing.T) {
	f := newFake(t)
	f.put("a.vcf", "uid-a", "Ada")
	runLogged(t, f, func() {
		f.put(davUID+".vcf", davUID, "Bob")
		f.failGET[davUID+".vcf"] = 500
	})
}

func TestDAVMalformedHrefLogsNoHref(t *testing.T) {
	f := newFake(t)
	f.put("a.vcf", "uid-a", "Ada")
	runLogged(t, f, func() {
		// An invalid escape: url.Parse would quote the whole href in its error.
		f.rawHref = "/home/book/%zz" + davUID + ".vcf"
		f.put("a.vcf", "uid-a", "Ada2")
	})
}

func TestDAVForeignHostHrefLogsNoHref(t *testing.T) {
	f := newFake(t)
	f.put("a.vcf", "uid-a", "Ada")
	runLogged(t, f, func() {
		f.rawHref = "https://evil.example/home/book/" + davUID + ".vcf"
		f.put("a.vcf", "uid-a", "Ada2")
	})
}
