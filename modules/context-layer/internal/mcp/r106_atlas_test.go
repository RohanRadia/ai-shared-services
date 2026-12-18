package mcp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message"

	"github.com/example-org/ai-context-layer/internal/attach"
	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/mailcompose"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

var (
	atlasPDF  = []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	atlasJPEG = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0xff, 0xd9}
)

func atlasSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func (e *mcpEnv) openClassAForAlice() {
	e.t.Helper()
	e.openGate()
	e.seed()
}

func atlasPartArg(sid, filename, mimeType string, size int64, shaHex string, gen int64, disp string) map[string]any {
	return map[string]any{
		"staging_id": sid, "filename": filename, "mime": mimeType,
		"size": size, "sha256": shaHex, "generation": gen, "disposition": disp,
	}
}

// Architect Test 1: Happy path — one {{inline:shot.jpg}} JPEG and one PDF attachment;
// MIME tree, sniffed types, CID only in HTML, plain body unchanged, flag on.
func TestR106Atlas1(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	e := newMCPEnv(t)
	e.openClassAForAlice()
	const (
		sidJPG = "11111111-2222-4333-8444-555555555555"
		sidPDF = "22222222-3333-4444-9555-666666666666"
	)
	shaJPG := atlasSHA(atlasJPEG)
	shaPDF := atlasSHA(atlasPDF)
	resp := e.call(e.urlA, "grokbot-drafter", "draft_email", map[string]any{
		"mode":            "new",
		"to":              []map[string]any{{"address": aliceAddr}},
		"subject":         "Architect 1 happy path",
		"body_text":       "Paragraph one.\n\n{{inline:shot.jpg}}\n\nParagraph two.",
		"idempotency_key": "r106-case-1",
		"attachments": []map[string]any{
			atlasPartArg(sidJPG, "shot.jpg", "image/jpeg", int64(len(atlasJPEG)), shaJPG, 101, "inline"),
			atlasPartArg(sidPDF, "doc.pdf", "application/pdf", int64(len(atlasPDF)), shaPDF, 102, "attachment"),
		},
	})
	if resp.IsError {
		t.Fatalf("draft_email failed: %+v", resp)
	}
	if resp.str("risk_class") != "F" {
		t.Fatalf("risk_class = %q, want F", resp.str("risk_class"))
	}
	draftID := resp.str("draft_id")
	d, found, err := e.mcpA.GetDraft(context.Background(), draftID, "grokbot-drafter")
	if err != nil || !found {
		t.Fatalf("GetDraft: %v %v", found, err)
	}
	// S-AC10: MCP draft_email logs carry NO address, subject, body, filename,
	// CID, staging_id, or part hash.
	testutil.AssertNoIdentifiers(t, "S-AC10 MCP draft_email logs", logs.String(),
		aliceAddr, "Architect 1 happy path", "Paragraph one.", "Paragraph two.",
		"shot.jpg", "doc.pdf", sidJPG, sidPDF, shaJPG[:8], shaPDF[:8], "cid:")
	raw, err := mailcompose.RenderMIMEWithParts(d.Target, d.Payload, map[string][]byte{
		sidJPG: atlasJPEG, sidPDF: atlasPDF,
	}, "<atlas1@example.invalid>", time.Now(), draftID)
	if err != nil {
		t.Fatalf("RenderMIMEWithParts: %v", err)
	}
	if err := mailcompose.VerifyMIMEForPayload(raw, d.Target, d.Payload, "<atlas1@example.invalid>", draftID); err != nil {
		t.Fatalf("VerifyMIMEForPayload: %v", err)
	}
	ent, err := message.Read(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	ct, _, _ := ent.Header.ContentType()
	if ct != "multipart/mixed" {
		t.Fatalf("top CT = %q, want multipart/mixed", ct)
	}
	var plainOut, htmlOut string
	var walk func(*message.Entity)
	walk = func(en *message.Entity) {
		if mr := en.MultipartReader(); mr != nil {
			for {
				sub, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				walk(sub)
			}
			return
		}
		mt, _, _ := en.Header.ContentType()
		disp, _, _ := en.Header.ContentDisposition()
		b, _ := io.ReadAll(en.Body)
		if disp == "" && mt == "text/plain" {
			plainOut = string(b)
		}
		if disp == "" && mt == "text/html" {
			htmlOut = string(b)
		}
	}
	walk(ent)
	if strings.Contains(plainOut, "cid:") || !strings.Contains(plainOut, "Paragraph one.") {
		t.Errorf("unexpected plain part: %q", plainOut)
	}
	if !strings.Contains(htmlOut, `<img src="cid:`) {
		t.Errorf("html part missing cid img: %q", htmlOut)
	}
}

// Architect Test 2: Unknown, unused, or duplicate {{inline:name}} fails closed
// (inline_invalid); no draft created, no send.
func TestR106Atlas2(t *testing.T) {
	e := newMCPEnv(t)
	e.openClassAForAlice()
	const (
		sid1 = "11111111-2222-4333-8444-555555555555"
		sid2 = "22222222-3333-4444-9555-666666666666"
	)
	inl1 := atlasPartArg(sid1, "shot.jpg", "image/jpeg", int64(len(atlasJPEG)), atlasSHA(atlasJPEG), 1, "inline")
	inlDup := atlasPartArg(sid2, "shot.jpg", "image/jpeg", int64(len(atlasJPEG)), atlasSHA(atlasJPEG), 2, "inline")
	att := atlasPartArg(sid2, "doc.pdf", "application/pdf", int64(len(atlasPDF)), atlasSHA(atlasPDF), 3, "attachment")

	cases := map[string]struct {
		body  string
		parts []map[string]any
	}{
		"unknown marker":   {"Hi\n{{inline:nope.jpg}}", []map[string]any{att}},
		"unused inline":    {"Hi there", []map[string]any{inl1}},
		"duplicate marker": {"{{inline:shot.jpg}}\n{{inline:shot.jpg}}", []map[string]any{inl1}},
		"duplicate inline": {"{{inline:shot.jpg}}", []map[string]any{inl1, inlDup}},
		"marker to attach": {"{{inline:doc.pdf}}", []map[string]any{att}},
	}
	i := 0
	for name, tc := range cases {
		i++
		resp := e.call(e.urlA, "grokbot-drafter", "draft_email", map[string]any{
			"mode": "new", "to": []map[string]any{{"address": aliceAddr}},
			"subject": "Bad markers", "body_text": tc.body,
			"idempotency_key": "r106-atlas2-" + string(rune('a'+i)),
			"attachments":     tc.parts,
		})
		if !resp.IsError || resp.str("error") != "inline_invalid" {
			t.Errorf("%s: got %+v, want inline_invalid", name, resp)
		}
	}
	// Also refuse client-supplied CID.
	withCID := atlasPartArg(sid1, "shot.jpg", "image/jpeg", int64(len(atlasJPEG)), atlasSHA(atlasJPEG), 1, "inline")
	withCID["cid"] = "0123456789abcdef0123456789abcdef@example.invalid"
	resp := e.call(e.urlA, "grokbot-drafter", "draft_email", map[string]any{
		"mode": "new", "to": []map[string]any{{"address": aliceAddr}},
		"subject": "Client CID", "body_text": "{{inline:shot.jpg}}",
		"idempotency_key": "aaaaaaaa-2", "attachments": []map[string]any{withCID},
	})
	if !resp.IsError || resp.str("error") != "inline_invalid" {
		t.Errorf("client CID: got %+v, want inline_invalid", resp)
	}
}

// Architect Test 3: Declared image/png whose bytes are SVG or HTML is refused;
// caller-supplied HTML in body is escaped, never executed; no raw HTML part.
func TestR106Atlas3(t *testing.T) {
	for name, data := range map[string][]byte{
		"svg":  []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`),
		"html": []byte(`<!doctype html><html><body><script>alert(1)</script></body></html>`),
	} {
		if _, err := attach.SniffBytes("fake.png", data); !errors.Is(err, attach.ErrPolicyBlocked) {
			t.Errorf("%s disguised as png: got %v, want ErrPolicyBlocked", name, err)
		}
	}
	cid, _ := attach.GenerateCID(ownerAddr)
	p := attach.Part{
		StagingID: "11111111-2222-4333-8444-555555555555", Filename: "shot.jpg",
		MIME: "image/jpeg", Size: int64(len(atlasJPEG)), SHA256: atlasSHA(atlasJPEG),
		Generation: 5, Disposition: attach.DispositionInline, CID: cid,
	}
	htmlOut, err := mailcompose.RenderInlineHTML("<script>alert(1)</script>\n{{inline:shot.jpg}}", []mailcompose.Part{p})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(htmlOut, "<script>") || !strings.Contains(htmlOut, "&lt;script&gt;") {
		t.Fatalf("caller HTML not escaped:\n%s", htmlOut)
	}
}

// Architect Test 4: Draft with a gs:// URL or path instead of staging_id is policy_blocked.
func TestR106Atlas4(t *testing.T) {
	e := newMCPEnv(t)
	e.openClassAForAlice()
	for i, badID := range []string{"gs://my-bucket/staging/obj", "/etc/passwd", "../secret.pdf", "50-people/alice.md", "ms06/media/123"} {
		resp := e.call(e.urlA, "grokbot-drafter", "draft_email", map[string]any{
			"mode": "new", "to": []map[string]any{{"address": aliceAddr}},
			"subject": "Bad source", "body_text": "Hi",
			"idempotency_key": "r106-atlas4-" + string(rune('a'+i)),
			"attachments":     []map[string]any{atlasPartArg(badID, "doc.pdf", "application/pdf", 100, atlasSHA(atlasPDF), 1, "attachment")},
		})
		if !resp.IsError || resp.str("error") != "policy_blocked" {
			t.Errorf("staging_id %q: got %+v, want policy_blocked", badID, resp)
		}
	}
}

// Architect Test 5: After staging, mutated GCS object (wrong generation or bytes)
// fails closed with attachment_changed via FetchAndVerify / ifGenerationMatch.
func TestR106Atlas5(t *testing.T) {
	const sid = "11111111-2222-4333-8444-555555555555"
	p := attach.Part{
		StagingID: sid, Filename: "doc.pdf", MIME: "application/pdf",
		Size: int64(len(atlasPDF)), SHA256: atlasSHA(atlasPDF), Generation: 10, Disposition: attach.DispositionAttachment,
	}
	if _, err := attach.FetchAndVerify(context.Background(), atlasFetcher{gen: 11, data: atlasPDF}, []attach.Part{p}); !errors.Is(err, attach.ErrAttachmentChanged) {
		t.Fatalf("wrong gen: %v, want ErrAttachmentChanged", err)
	}
	mut := append([]byte(nil), atlasPDF...)
	mut[len(mut)-1] = 'Z'
	if _, err := attach.FetchAndVerify(context.Background(), atlasFetcher{gen: 10, data: mut}, []attach.Part{p}); !errors.Is(err, attach.ErrAttachmentChanged) {
		t.Fatalf("mutated bytes: %v, want ErrAttachmentChanged", err)
	}
}

type atlasFetcher struct {
	gen  int64
	data []byte
}

func (f atlasFetcher) Get(_ context.Context, _ string, generation int64) ([]byte, error) {
	if generation != f.gen {
		return nil, attach.ErrAttachmentChanged
	}
	return f.data, nil
}

// Architect Test 6: Oversize (>5 MiB) or over-count (4th file) or total raw >10 MiB
// is refused; base64 growth for allowed 10 MiB raw stays well under 20 MB.
func TestR106Atlas6(t *testing.T) {
	e := newMCPEnv(t)
	e.openClassAForAlice()
	sids := []string{
		"11111111-2222-4333-8444-555555555555",
		"22222222-3333-4444-9555-666666666666",
		"33333333-4444-4555-a666-777777777777",
		"44444444-5555-4666-b777-888888888888",
	}
	p4 := make([]map[string]any, 4)
	for i := range p4 {
		p4[i] = atlasPartArg(sids[i], "f.pdf", "application/pdf", 100, atlasSHA(atlasPDF), int64(i+1), "attachment")
	}
	if resp := e.call(e.urlA, "grokbot-drafter", "draft_email", map[string]any{
		"mode": "new", "to": []map[string]any{{"address": aliceAddr}},
		"subject": "4 files", "body_text": "Hi", "idempotency_key": "r106-atlas6-4", "attachments": p4,
	}); !resp.IsError {
		t.Errorf("4th file accepted: %+v", resp)
	}
	if resp := e.call(e.urlA, "grokbot-drafter", "draft_email", map[string]any{
		"mode": "new", "to": []map[string]any{{"address": aliceAddr}},
		"subject": "Too big", "body_text": "Hi", "idempotency_key": "aaaaaaaa-6",
		"attachments": []map[string]any{atlasPartArg(sids[0], "f.pdf", "application/pdf", attach.MaxPartBytes+1, atlasSHA(atlasPDF), 1, "attachment")},
	}); !resp.IsError {
		t.Errorf(">5 MiB file accepted: %+v", resp)
	}
	overTotal := []map[string]any{
		atlasPartArg(sids[0], "a.pdf", "application/pdf", 4<<20, atlasSHA(atlasPDF), 1, "attachment"),
		atlasPartArg(sids[1], "b.pdf", "application/pdf", 4<<20, atlasSHA(atlasPDF), 2, "attachment"),
		atlasPartArg(sids[2], "c.pdf", "application/pdf", 4<<20, atlasSHA(atlasPDF), 3, "attachment"),
	}
	if resp := e.call(e.urlA, "grokbot-drafter", "draft_email", map[string]any{
		"mode": "new", "to": []map[string]any{{"address": aliceAddr}},
		"subject": "Over 10 MiB", "body_text": "Hi", "idempotency_key": "r106-atlas6-tot", "attachments": overTotal,
	}); !resp.IsError {
		t.Errorf(">10 MiB total accepted: %+v", resp)
	}
	encodedMax := (attach.MaxTotalBytes*4)/3 + 1024*256
	if encodedMax >= 20*1000*1000 {
		t.Fatalf("encoded max %d >= 20 MB", encodedMax)
	}
}

// Architect Test 7: Filename with path / CR/LF / bidi is rejected; non-ASCII
// filename is RFC 2231-encoded in MIME.
func TestR106Atlas7(t *testing.T) {
	e := newMCPEnv(t)
	e.openClassAForAlice()
	const sid = "11111111-2222-4333-8444-555555555555"
	for i, badName := range []string{"../etc/passwd.pdf", "dir/a.pdf", `dir\a.pdf`, "a\r\nb.pdf", "a\u202eb.pdf"} {
		if resp := e.call(e.urlA, "grokbot-drafter", "draft_email", map[string]any{
			"mode": "new", "to": []map[string]any{{"address": aliceAddr}},
			"subject": "Bad name", "body_text": "Hi", "idempotency_key": "r106-atlas7-" + string(rune('a'+i)),
			"attachments": []map[string]any{atlasPartArg(sid, badName, "application/pdf", int64(len(atlasPDF)), atlasSHA(atlasPDF), 1, "attachment")},
		}); !resp.IsError {
			t.Errorf("bad filename %q accepted: %+v", badName, resp)
		}
	}
	resp := e.call(e.urlA, "grokbot-drafter", "draft_email", map[string]any{
		"mode": "new", "to": []map[string]any{{"address": aliceAddr}},
		"subject": "Unicode name", "body_text": "See attached.", "idempotency_key": "aaaaaaaa-7",
		"attachments": []map[string]any{atlasPartArg(sid, "café-résumé.pdf", "application/pdf", int64(len(atlasPDF)), atlasSHA(atlasPDF), 1, "attachment")},
	})
	if resp.IsError {
		t.Fatalf("non-ASCII filename rejected: %+v", resp)
	}
	d, _, _ := e.mcpA.GetDraft(context.Background(), resp.str("draft_id"), "grokbot-drafter")
	raw, err := mailcompose.RenderMIMEWithParts(d.Target, d.Payload, map[string][]byte{sid: atlasPDF}, "<a7@example.invalid>", time.Now(), d.ID)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if !strings.Contains(string(raw), "filename*=utf-8''") {
		t.Fatalf("MIME missing RFC 2231 filename*=utf-8'':\n%s", raw)
	}
}

// Architect Test 8 (+ the owner override t312u): Default ON; when flag is turned OFF,
// drafting with attachments is policy_blocked while plain-text drafting is
// unchanged; no signed-URL or signBlob code ships.
func TestR106Atlas8(t *testing.T) {
	e := newMCPEnv(t)
	e.openClassAForAlice()

	exp := time.Now().Add(20 * 24 * time.Hour)
	srvOff := New(e.mcpA, embed.Hash{}, AuthConfig{
		Clients:       []ClientCredential{scopedClient("grokbot-drafter", "tok-off", Templates()[TemplateGrokbotDrafter], exp)},
		RatePerMinute: 100000, IPRatePerMinute: 100000,
	})
	if err := srvOff.SetSendConfig(ownerAddr, []string{ownerAddr}); err != nil {
		t.Fatal(err)
	}
	if !srvOff.isAttachmentsEnabled() {
		t.Fatal("MCP server attachmentsEnabled defaulted to false, want true (t312u)")
	}
	srvOff.SetAttachmentsEnabled(false)
	ts := httptest.NewServer(srvOff.Handler())
	t.Cleanup(ts.Close)

	eOff := *e
	eOff.urlA = ts.URL
	eOff.tokens = map[string]string{"grokbot-drafter": "tok-off"}

	const sid = "11111111-2222-4333-8444-555555555555"
	resp := eOff.call(eOff.urlA, "grokbot-drafter", "draft_email", map[string]any{
		"mode": "new", "to": []map[string]any{{"address": aliceAddr}},
		"subject": "Blocked when off", "body_text": "Hi", "idempotency_key": "r106-atlas8-att",
		"attachments": []map[string]any{atlasPartArg(sid, "doc.pdf", "application/pdf", int64(len(atlasPDF)), atlasSHA(atlasPDF), 1, "attachment")},
	})
	if !resp.IsError || resp.str("error") != "policy_blocked" {
		t.Fatalf("flag off attachment draft: %+v, want policy_blocked", resp)
	}
	plainResp := eOff.call(eOff.urlA, "grokbot-drafter", "draft_email", map[string]any{
		"mode": "new", "to": []map[string]any{{"address": aliceAddr}},
		"subject": "Plain works", "body_text": "Still works.", "idempotency_key": "aaaaaaaa-8",
	})
	if plainResp.IsError || plainResp.str("risk_class") != "A" {
		t.Fatalf("plain draft with flag off failed: %+v", plainResp)
	}

	// Verify no signBlob / SignedURL code ships in internal/attach or internal/attachgcs.
	for _, dir := range []string{"../attach", "../attachgcs"} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, ent := range entries {
			if strings.HasSuffix(ent.Name(), "_test.go") || !strings.HasSuffix(ent.Name(), ".go") {
				continue
			}
			b, _ := os.ReadFile(filepath.Join(dir, ent.Name()))
			code := stripLineComments(string(b))
			for _, bad := range []string{"signBlob", "SignedURL", "serviceAccountTokenCreator"} {
				if strings.Contains(code, bad) {
					t.Errorf("%s/%s contains forbidden %q", dir, ent.Name(), bad)
				}
			}
		}
	}
}

func stripLineComments(s string) string {
	var out []string
	for _, l := range strings.Split(s, "\n") {
		if strings.HasPrefix(strings.TrimSpace(l), "//") {
			continue
		}
		out = append(out, l)
	}
	return strings.Join(out, "\n")
}
