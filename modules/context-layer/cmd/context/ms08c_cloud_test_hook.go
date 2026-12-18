package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"unicode/utf8"

	"github.com/example-org/ai-context-layer/internal/attach"
)

// Round 106 follow-up single-use cloud live test hook (migration 056). Mirrors
// cmd/context/t422u_email_retry2.go: flag-gated on MS08C_CLOUD_TEST=true (default
// false and unset on the migrate job in committed Terraform), executed as
// context_migrator via outbox_ms08c_cloud_test (Store.MS08cCloudTest). Creates and
// pre-approves ONE class F email_new draft (one inline JPEG + one PDF
// attachment) retiring consumed (sent or failed) slot 3 into test_window_slot_retired and
// inserting a fresh slot 3 for email_new. Enables EMAIL only; never touches
// slot 1, slot 2, or WhatsApp; never sends or waits.
const (
	envMS08cCloudTest           = "MS08C_CLOUD_TEST"
	envMS08cCloudTestVerifiedBy = "MS08C_CLOUD_TEST_VERIFIED_BY"
	envMS08cCloudTestParts      = "MS08C_CLOUD_TEST_PARTS"
	ms08cCloudTestActor         = "context_migrator"
)

var (
	errMS08cCloudTestVerifiedBy = errors.New("migrate: " + envMS08cCloudTestVerifiedBy +
		" must be 3 to 200 characters with no line break when " + envMS08cCloudTest + "=true")
	errMS08cCloudTestParts = errors.New("migrate: " + envMS08cCloudTestParts +
		" must be a JSON array of exactly 2 valid staged parts (one inline image/jpeg and one attachment application/pdf, no cid) when " + envMS08cCloudTest + "=true")
)

// ms08cCloudTestRequest validates the three migrate-job environment variables before
// migrations are applied. enabled is true only for the exact literal "true".
func ms08cCloudTestRequest(getenv func(string) string) (enabled bool, verifiedBy string, parts json.RawMessage, err error) {
	if getenv(envMS08cCloudTest) != "true" {
		return false, "", nil, nil
	}
	v := strings.TrimSpace(getenv(envMS08cCloudTestVerifiedBy))
	if n := utf8.RuneCountInString(v); n < 3 || n > 200 || strings.ContainsAny(v, "\r\n") {
		return false, "", nil, errMS08cCloudTestVerifiedBy
	}
	raw := strings.TrimSpace(getenv(envMS08cCloudTestParts))
	if raw == "" {
		return false, "", nil, errMS08cCloudTestParts
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	var parsed []attach.Part
	if err := dec.Decode(&parsed); err != nil || dec.More() || len(parsed) != 2 {
		return false, "", nil, errMS08cCloudTestParts
	}
	var hasInlineJPEG, hasAttachPDF bool
	var total int64
	for _, p := range parsed {
		if err := attach.ValidatePartMeta(p, false); err != nil {
			return false, "", nil, errMS08cCloudTestParts
		}
		total += p.Size
		if total > attach.MaxTotalBytes {
			return false, "", nil, errMS08cCloudTestParts
		}
		switch {
		case p.Disposition == attach.DispositionInline && p.MIME == "image/jpeg" && !hasInlineJPEG:
			hasInlineJPEG = true
		case p.Disposition == attach.DispositionAttachment && p.MIME == "application/pdf" && !hasAttachPDF:
			hasAttachPDF = true
		default:
			return false, "", nil, errMS08cCloudTestParts
		}
	}
	if !hasInlineJPEG || !hasAttachPDF {
		return false, "", nil, errMS08cCloudTestParts
	}
	canonical, err := json.Marshal(parsed)
	if err != nil {
		return false, "", nil, errMS08cCloudTestParts
	}
	return true, v, json.RawMessage(canonical), nil
}

type ms08cCloudTester interface {
	MS08cCloudTest(ctx context.Context, actor, verifiedBy string, parts json.RawMessage) (bool, string, error)
}

// runMS08cTest runs outbox_ms08c_test when MS08C_TEST=true. Logs only ok and
// the reason code — never verified_by, filenames, hashes, or CIDs.
func runMS08cCloudTest(ctx context.Context, getenv func(string) string, o ms08cCloudTester) error {
	enabled, verifiedBy, parts, err := ms08cCloudTestRequest(getenv)
	if err != nil || !enabled {
		return err
	}
	ok, reason, err := o.MS08cCloudTest(ctx, ms08cCloudTestActor, verifiedBy, parts)
	if err != nil {
		return err
	}
	slog.Info("ms08c_cloud_test", "ok", ok, "reason", reason)
	return nil
}
