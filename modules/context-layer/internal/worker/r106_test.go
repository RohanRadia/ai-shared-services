package worker

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestAttachmentsGateDefaultOnAndOffSwitch(t *testing.T) {
	// Default ON when env unset and metadata unavailable (the owner override t312u).
	g := AttachmentsGate{Getenv: func(string) string { return "" }, Timeout: 100 * time.Millisecond}
	if !g.Enabled(context.Background()) {
		t.Fatal("AttachmentsGate defaulted to false, want true (t312u)")
	}
	// Env false overrides to off.
	gOff := AttachmentsGate{Getenv: func(k string) string {
		if k == AttachmentsEnabledEnv {
			return "false"
		}
		return ""
	}}
	if gOff.Enabled(context.Background()) {
		t.Fatal("ATTACHMENTS_ENABLED=false did not disable AttachmentsGate")
	}
	// Metadata server value "false" disables; "true" enables.
	var metaVal string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "no", 403)
			return
		}
		w.Header().Set("Metadata-Flavor", "Google")
		_, _ = w.Write([]byte(metaVal))
	}))
	defer srv.Close()
	gm := AttachmentsGate{Getenv: vmEnv(nil), URL: srv.URL, Timeout: 200 * time.Millisecond}
	metaVal = "false"
	if gm.Enabled(context.Background()) {
		t.Fatal("metadata false did not disable AttachmentsGate")
	}
	metaVal = "true"
	if !gm.Enabled(context.Background()) {
		t.Fatal("metadata true did not enable AttachmentsGate")
	}

	// AttachBucketGate validates bucket names.
	metaVal = "my-proj-context-attach-staging"
	gb := AttachBucketGate{Getenv: vmEnv(nil), URL: srv.URL, Timeout: 200 * time.Millisecond}
	if got := gb.Bucket(context.Background()); got != metaVal {
		t.Fatalf("AttachBucketGate = %q, want %q", got, metaVal)
	}
	metaVal = "bad/bucket name"
	if got := gb.Bucket(context.Background()); got != "" {
		t.Fatalf("invalid bucket accepted: %q", got)
	}
}
