package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/attach"
	"github.com/example-org/ai-context-layer/internal/attachgcs"
)

func TestAttachStageCLIAndFlagOff(t *testing.T) {
	httpCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		httpCalls++
		if r.Method != http.MethodPost || r.URL.Query().Get("ifGenerationMatch") != "0" {
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"name":"staging/ok","generation":"987654321"}`))
	}))
	defer srv.Close()

	dir := t.TempDir()
	pdfPath := filepath.Join(dir, "invoice.pdf")
	_ = os.WriteFile(pdfPath, []byte("%PDF-1.4\n%%EOF\n"), 0o600)
	symPath := filepath.Join(dir, "link.pdf")
	_ = os.Symlink(pdfPath, symPath)
	bigPath := filepath.Join(dir, "too-big.pdf")
	big := append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("A"), attach.MaxPartBytes)...)
	_ = os.WriteFile(bigPath, big, 0o600)

	up := &attachgcs.Uploader{
		UploadBase: srv.URL,
		Token:      func(context.Context) (string, error) { return "tok", nil },
	}

	envDefault := func(k string) string {
		if k == "ATTACH_STAGING_BUCKET" {
			return "proj-context-attach-staging"
		}
		return ""
	}

	// 0. Refused inputs BEFORE any HTTP call: symlink, directory, device (/dev/null), >5 MiB.
	var discard bytes.Buffer
	for name, path := range map[string]string{
		"symlink": symPath,
		"dir":     dir,
		"device":  "/dev/null",
		"over5m":  bigPath,
	} {
		if err := runAttachStage(context.Background(), []string{"--file=" + path}, envDefault, &discard, up); err == nil {
			t.Errorf("%s (%s): unexpectedly succeeded", name, path)
		}
	}
	if httpCalls != 0 {
		t.Fatalf("refused attach-stage inputs made %d HTTP calls, want 0", httpCalls)
	}

	// 1. Default ON (the owner override t312u): prints exactly one JSON line matching attach.Part.
	var out bytes.Buffer
	if err := runAttachStage(context.Background(), []string{"--file=" + pdfPath}, envDefault, &out, up); err != nil {
		t.Fatalf("runAttachStage default on: %v", err)
	}
	if httpCalls != 1 {
		t.Fatalf("happy attach-stage HTTP calls = %d, want 1", httpCalls)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 1 {
		t.Fatalf("expected 1 JSON line, got %d: %q", len(lines), out.String())
	}
	var p attach.Part
	if err := json.Unmarshal([]byte(lines[0]), &p); err != nil {
		t.Fatalf("unmarshal part: %v", err)
	}
	if p.Filename != "invoice.pdf" || p.MIME != "application/pdf" || p.Generation != 987654321 || p.Disposition != attach.DispositionAttachment {
		t.Fatalf("unexpected part: %+v", p)
	}

	// 2. Emergency off-switch ATTACHMENTS_ENABLED=false -> policy_blocked, zero HTTP.
	envOff := func(k string) string {
		switch k {
		case "ATTACHMENTS_ENABLED":
			return "false"
		case "ATTACH_STAGING_BUCKET":
			return "proj-context-attach-staging"
		}
		return ""
	}
	if err := runAttachStage(context.Background(), []string{"--file=" + pdfPath}, envOff, &out, up); !errors.Is(err, attach.ErrPolicyBlocked) {
		t.Fatalf("flag off: got %v, want ErrPolicyBlocked", err)
	}
	if httpCalls != 1 {
		t.Fatalf("flag off made HTTP call (calls=%d)", httpCalls)
	}

	// 3. Missing bucket -> error, zero HTTP.
	if err := runAttachStage(context.Background(), []string{"--file=" + pdfPath}, func(string) string { return "" }, &out, up); err == nil {
		t.Fatal("missing bucket accepted")
	}
	if httpCalls != 1 {
		t.Fatalf("missing bucket made HTTP call (calls=%d)", httpCalls)
	}
}

type fakeMS08cTester struct {
	called bool
	ok     bool
	reason string
}

func (f *fakeMS08cTester) MS08cTest(_ context.Context, _, _ string, _ json.RawMessage) (bool, string, error) {
	f.called = true
	return f.ok, f.reason, nil
}

func TestMS08cTestHookRequestValidation(t *testing.T) {
	validParts := `[{"staging_id":"11111111-2222-4333-8444-555555555555","filename":"shot.jpg","mime":"image/jpeg","size":100,"sha256":"` + strings.Repeat("a", 64) + `","generation":10,"disposition":"inline"},{"staging_id":"22222222-3333-4444-9555-666666666666","filename":"doc.pdf","mime":"application/pdf","size":200,"sha256":"` + strings.Repeat("b", 64) + `","generation":11,"disposition":"attachment"}]`

	// Unset -> disabled, no error.
	if en, _, _, err := ms08cTestRequest(func(string) string { return "" }); err != nil || en {
		t.Fatalf("unset: en=%v err=%v", en, err)
	}
	// Enabled with valid parts -> ok.
	goodEnv := func(k string) string {
		switch k {
		case envMS08cTest:
			return "true"
		case envMS08cTestVerifiedBy:
			return "the owner t305u 2 Dec 2026"
		case envMS08cTestParts:
			return validParts
		}
		return ""
	}
	if en, vb, raw, err := ms08cTestRequest(goodEnv); err != nil || !en || vb == "" || len(raw) == 0 {
		t.Fatalf("valid: en=%v vb=%q err=%v", en, vb, err)
	}
	// Client-supplied cid refused.
	badCID := strings.Replace(validParts, `"disposition":"inline"`, `"disposition":"inline","cid":"0123456789abcdef0123456789abcdef@example.com"`, 1)
	if _, _, _, err := ms08cTestRequest(func(k string) string {
		if k == envMS08cTestParts {
			return badCID
		}
		return goodEnv(k)
	}); err == nil {
		t.Fatal("client cid accepted")
	}
	// runMS08cTest invokes store only when enabled.
	ft := &fakeMS08cTester{ok: true, reason: "preapproved"}
	if err := runMS08cTest(context.Background(), goodEnv, ft); err != nil || !ft.called {
		t.Fatalf("runMS08cTest: called=%v err=%v", ft.called, err)
	}
}
