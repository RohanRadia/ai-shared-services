package fit

import (
	"regexp"
	"strings"
	"testing"
)

// Step 10: every zip-sourced Cloud Function pins the source object's
// generation. With the object name only, a new upload changes nothing on the
// function, so it keeps running the old source (billing-cap stayed on the
// 22 Nov build without VL-04's HardStopGBP).
func TestFunctionSourcePinsObjectGeneration(t *testing.T) {
	objRe := regexp.MustCompile(`object\s*=\s*google_storage_bucket_object\.([a-z0-9_]+)(\[0\])?\.name`)
	n := 0
	for name, src := range tfFiles(t) {
		for _, hdr := range regexp.MustCompile(`resource "google_cloudfunctions2_function" "[a-z0-9_]+"`).FindAllString(src, -1) {
			fn := block(t, src, hdr)
			if !strings.Contains(fn, "storage_source") {
				continue
			}
			n++
			ss := norm(block(t, fn, "storage_source {"))
			m := objRe.FindStringSubmatch(ss)
			if m == nil {
				t.Errorf("%s %s: storage_source does not name a google_storage_bucket_object", name, hdr)
				continue
			}
			want := "generation = google_storage_bucket_object." + m[1] + m[2] + ".generation"
			if !strings.Contains(ss, want) {
				t.Errorf("%s %s: storage_source must pin %q", name, hdr, want)
			}
		}
	}
	if n < 2 {
		t.Fatalf("found %d zip-sourced functions, want at least 2 (billing_cap, notes_embed_cap): the check is vacuous", n)
	}
}
