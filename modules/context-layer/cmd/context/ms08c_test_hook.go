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

// Round 106 / MS-08c single-use live test hook (migration 055). Mirrors
// cmd/context/t422u_email_retry2.go: flag-gated on MS08C_TEST=true (default
// false and unset on the migrate job in committed Terraform), executed as
// context_migrator via outbox_ms08c_test (Store.MS08cTest). Creates and
// pre-approves ONE class F email_new draft (one inline JPEG + one PDF
// attachment) retiring consumed+sent slot 3 into test_window_slot_retired and
// inserting a fresh slot 3 for email_new. Enables EMAIL only; never touches
// slot 1, slot 2, or WhatsApp; never sends or waits.
const (
	envMS08cTest           = "MS08C_TEST"
	envMS08cTestVerifiedBy = "MS08C_TEST_VERIFIED_BY"
	envMS08cTestParts      = "MS08C_TEST_PARTS"
	ms08cTestActor         = "context_migrator"
)

var (
	errMS08cTestVerifiedBy = errors.New("migrate: " + envMS08cTestVerifiedBy +
		" must be 3 to 200 characters with no line break when " + envMS08cTest + "=true")
	errMS08cTestParts = errors.New("migrate: " + envMS08cTestParts +
		" must be a JSON array of exactly 2 valid staged parts (one inline image/jpeg and one attachment application/pdf, no cid) when " + envMS08cTest + "=true")
)

// ms08cTestRequest validates the three migrate-job environment variables before
// migrations are applied. enabled is true only for the exact literal "true".
func ms08cTestRequest(getenv func(string) string) (enabled bool, verifiedBy string, parts json.RawMessage, err error) {
	if getenv(envMS08cTest) != "true" {
		return false, "", nil, nil
	}
	v := strings.TrimSpace(getenv(envMS08cTestVerifiedBy))
	if n := utf8.RuneCountInString(v); n < 3 || n > 200 || strings.ContainsAny(v, "\r\n") {
		return false, "", nil, errMS08cTestVerifiedBy
	}
	raw := strings.TrimSpace(getenv(envMS08cTestParts))
	if raw == "" {
		return false, "", nil, errMS08cTestParts
	}
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.DisallowUnknownFields()
	var parsed []attach.Part
	if err := dec.Decode(&parsed); err != nil || dec.More() || len(parsed) != 2 {
		return false, "", nil, errMS08cTestParts
	}
	var hasInlineJPEG, hasAttachPDF bool
	var total int64
	for _, p := range parsed {
		if err := attach.ValidatePartMeta(p, false); err != nil {
			return false, "", nil, errMS08cTestParts
		}
		total += p.Size
		if total > attach.MaxTotalBytes {
			return false, "", nil, errMS08cTestParts
		}
		switch {
		case p.Disposition == attach.DispositionInline && p.MIME == "image/jpeg" && !hasInlineJPEG:
			hasInlineJPEG = true
		case p.Disposition == attach.DispositionAttachment && p.MIME == "application/pdf" && !hasAttachPDF:
			hasAttachPDF = true
		default:
			return false, "", nil, errMS08cTestParts
		}
	}
	if !hasInlineJPEG || !hasAttachPDF {
		return false, "", nil, errMS08cTestParts
	}
	canonical, err := json.Marshal(parsed)
	if err != nil {
		return false, "", nil, errMS08cTestParts
	}
	return true, v, json.RawMessage(canonical), nil
}

type ms08cTester interface {
	MS08cTest(ctx context.Context, actor, verifiedBy string, parts json.RawMessage) (bool, string, error)
}

// runMS08cTest runs outbox_ms08c_test when MS08C_TEST=true. Logs only ok and
// the reason code — never verified_by, filenames, hashes, or CIDs.
func runMS08cTest(ctx context.Context, getenv func(string) string, o ms08cTester) error {
	enabled, verifiedBy, parts, err := ms08cTestRequest(getenv)
	if err != nil || !enabled {
		return err
	}
	ok, reason, err := o.MS08cTest(ctx, ms08cTestActor, verifiedBy, parts)
	if err != nil {
		return err
	}
	slog.Info("ms08c_test", "ok", ok, "reason", reason)
	return nil
}
