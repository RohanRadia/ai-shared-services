package maildispatch_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/attach"
	"github.com/example-org/ai-context-layer/internal/mailcompose"
	"github.com/example-org/ai-context-layer/internal/maildispatch"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

var (
	r106PDF  = []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	r106JPEG = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0xff, 0xd9}
)

func r106SHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

type genFetcher struct {
	objs map[string]struct {
		gen  int64
		data []byte
	}
	calls int
}

func (f *genFetcher) Get(_ context.Context, stagingID string, generation int64) ([]byte, error) {
	f.calls++
	o, ok := f.objs[stagingID]
	if !ok || o.gen != generation {
		return nil, attach.ErrAttachmentChanged
	}
	return o.data, nil
}

func (e *env) queueClassF(t *testing.T, key, body string, parts []attach.Part) string {
	t.Helper()
	if _, err := e.own.ControlEnable(ctx(), "email", "owner_cli", "test"); err != nil {
		t.Fatalf("ControlEnable: %v", err)
	}
	if _, err := e.own.RGateSet(ctx(), true, "test fixture r106", "owner_cli"); err != nil {
		t.Fatalf("RGateSet: %v", err)
	}
	tj, _ := json.Marshal(mailcompose.Target{
		Mode: mailcompose.ModeNew, From: sender, To: []string{rcpt}, Cc: []string{},
	})
	pj, _ := json.Marshal(mailcompose.Payload{
		Subject: "R106 test subject", BodyText: body, Attachments: parts,
	})
	d, err := e.mcp.CreateDraft(ctx(), "grokbot-drafter", key, "email", "email_new", "F", tj, pj, nil)
	if err != nil {
		t.Fatalf("CreateDraft F: %v", err)
	}
	nonceHash := r106SHA([]byte("nonce-" + key))
	linkHash := r106SHA([]byte("link-" + key))
	req, err := e.mcp.ApprovalRequestCreate(ctx(), d.ID, "grokbot-drafter", d.ContentSHA256, nonceHash, linkHash, "R", 15*time.Minute)
	if err != nil || !req.OK {
		t.Fatalf("ApprovalRequestCreate F: %+v %v", req, err)
	}
	appr := testutil.OpenRole(t, "context_approval", 2)
	res, err := appr.ApproveCardTap(ctx(), req.ID, nonceHash, d.ContentSHA256)
	if err != nil || !res.OK {
		t.Fatalf("ApproveCardTap F: %+v %v", res, err)
	}
	tx, err := e.adm.Pool.Begin(ctx())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = tx.Exec(ctx(), `SET LOCAL session_replication_role = replica`)
	_, _ = tx.Exec(ctx(), `UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE draft_id = $1::uuid`, d.ID)
	_ = tx.Commit(ctx())
	return d.ID
}

func (e *env) clearNotices(t *testing.T) {
	t.Helper()
	tx, err := e.adm.Pool.Begin(ctx())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = tx.Exec(ctx(), `SET LOCAL session_replication_role = replica`)
	_, _ = tx.Exec(ctx(), `UPDATE outbox.send_notices SET state = 'unconfirmed'`)
	_ = tx.Commit(ctx())
}

type fakeSentCopier struct {
	fn func(ctx context.Context, user, pass, mid string, raw []byte, at time.Time) (maildispatch.SentCopyResult, error)
}

func (f *fakeSentCopier) AppendCopy(ctx context.Context, user, pass, mid string, raw []byte, at time.Time) (maildispatch.SentCopyResult, error) {
	return f.fn(ctx, user, pass, mid, raw, at)
}

// Security Reviewer 106-r1 §4 AC7 + AC8 (log redaction):
// Happy path with inline JPEG + PDF attachment; IMAP Sent APPEND payload equals
// SMTP payload byte-for-byte; APPEND failure cannot un-mark, retry SMTP, or trip
// the shared breaker; logs/audit contain no body, HTML, address, filename, CID,
// or blob bytes.
func TestR106SentinelAC7(t *testing.T) {
	logs := testutil.CaptureLogs(t)
	e := setup(t, nil)
	const (
		sidJPG = "11111111-2222-4333-8444-555555555555"
		sidPDF = "22222222-3333-4444-9555-666666666666"
	)
	cid, _ := attach.GenerateCID(sender)
	parts := []attach.Part{
		{StagingID: sidJPG, Filename: "secret-photo-name.jpg", MIME: "image/jpeg", Size: int64(len(r106JPEG)), SHA256: r106SHA(r106JPEG), Generation: 10, Disposition: attach.DispositionInline, CID: cid},
		{StagingID: sidPDF, Filename: "secret-report-name.pdf", MIME: "application/pdf", Size: int64(len(r106PDF)), SHA256: r106SHA(r106PDF), Generation: 20, Disposition: attach.DispositionAttachment},
	}
	body := "Secret body paragraph one.\n\n{{inline:secret-photo-name.jpg}}\n\nSecret body paragraph two."
	id := e.queueClassF(t, "r106-ac7-happy", body, parts)

	fetcher := &genFetcher{objs: map[string]struct {
		gen  int64
		data []byte
	}{
		sidJPG: {gen: 10, data: r106JPEG},
		sidPDF: {gen: 20, data: r106PDF},
	}}
	var appendedRaw []byte
	e.d.Attachments = fetcher
	e.d.AppendSent = true
	e.d.SentCopy = &fakeSentCopier{
		fn: func(_ context.Context, _, _, _ string, raw []byte, _ time.Time) (maildispatch.SentCopyResult, error) {
			appendedRaw = append([]byte(nil), raw...)
			return maildispatch.SentCopyAppended, nil
		},
	}
	res, err := e.d.RunOnce(ctx())
	if err != nil || res.Code != maildispatch.CodeSent || res.SentCopy != string(maildispatch.SentCopyAppended) {
		t.Fatalf("RunOnce: %+v %v", res, err)
	}
	if e.smtp.Data() != 1 {
		t.Fatalf("SMTP DATA count = %d, want 1", e.smtp.Data())
	}
	smtpRaw := e.smtp.Messages()[0]
	if !bytes.Equal(appendedRaw, smtpRaw) {
		t.Fatal("IMAP Sent APPEND bytes != SMTP bytes")
	}
	var storedRaw []byte
	_ = e.adm.Pool.QueryRow(ctx(), `SELECT raw_mime FROM outbox.items WHERE id = $1::uuid`, id).Scan(&storedRaw)
	if !bytes.Equal(storedRaw, smtpRaw) {
		t.Fatal("stored raw_mime != SMTP bytes")
	}
	if !strings.Contains(string(smtpRaw), "secret-report-name.pdf") || !strings.Contains(string(smtpRaw), "cid:"+cid) {
		t.Fatal("submitted MIME missing PDF or inline CID")
	}

	// S-AC8 / S-AC10: Logs and audit contain NO address, subject, body, HTML,
	// filename, CID, staging_id, part hash, or blob bytes.
	logText := logs.String()
	for _, secret := range []string{
		"R106 test subject", "Secret body", "secret-photo-name", "secret-report-name",
		cid, sidJPG, sidPDF, parts[0].SHA256[:8], parts[1].SHA256[:8],
		rcpt, sender, "%PDF-1.4", "<html>",
	} {
		if strings.Contains(logText, secret) {
			t.Errorf("logs leaked %q:\n%s", secret, logText)
		}
	}
	var auditDump string
	_ = e.adm.Pool.QueryRow(ctx(), `SELECT COALESCE(string_agg(detail::text, ' '), '') FROM send_audit.events WHERE draft_id = $1::uuid`, id).Scan(&auditDump)
	for _, secret := range []string{
		"R106 test subject", "Secret body", "secret-photo-name", "secret-report-name",
		cid, sidJPG, sidPDF, parts[0].SHA256[:8], parts[1].SHA256[:8], rcpt, sender,
	} {
		if strings.Contains(auditDump, secret) {
			t.Errorf("audit leaked %q: %s", secret, auditDump)
		}
	}

	// APPEND failure cannot un-mark, retry SMTP, or trip shared breaker.
	e.clearNotices(t)
	id2 := e.queueClassF(t, "r106-ac7-append-fail", body, parts)
	e.d.SentCopy = &fakeSentCopier{
		fn: func(_ context.Context, _, _, _ string, _ []byte, _ time.Time) (maildispatch.SentCopyResult, error) {
			return maildispatch.SentCopyFailed, errors.New("imap append failed")
		},
	}
	res2, err := e.d.RunOnce(ctx())
	if err != nil || res2.Code != maildispatch.CodeSent || res2.SentCopy != string(maildispatch.SentCopyFailed) {
		t.Fatalf("RunOnce append fail: %+v %v", res2, err)
	}
	if e.smtp.Data() != 2 {
		t.Fatalf("SMTP DATA after append fail = %d, want 2 (no retry)", e.smtp.Data())
	}
	var st2 string
	_ = e.adm.Pool.QueryRow(ctx(), `SELECT state FROM outbox.items WHERE id = $1::uuid`, id2).Scan(&st2)
	if st2 != "sent" {
		t.Fatalf("row state = %q after APPEND failure, want sent", st2)
	}
	if open, _ := e.src.BreakerOpen(); open {
		t.Fatal("APPEND failure tripped shared breaker")
	}
}

// Architect Test 5 + nil fetcher + emergency off-switch (flag false -> policy_blocked,
// plain sends unchanged): generation/hash mismatch fails with attachment_changed
// and zero SMTP.
func TestR106Atlas5AndFlagOff(t *testing.T) {
	e := setup(t, nil)
	const sidPDF = "22222222-3333-4444-9555-666666666666"
	part := attach.Part{
		StagingID: sidPDF, Filename: "doc.pdf", MIME: "application/pdf",
		Size: int64(len(r106PDF)), SHA256: r106SHA(r106PDF), Generation: 10, Disposition: attach.DispositionAttachment,
	}

	// 1. Mutated generation -> attachment_changed, zero SMTP.
	id1 := e.queueClassF(t, "r106-gen-mismatch", "See attached.", []attach.Part{part})
	e.d.Attachments = &genFetcher{objs: map[string]struct {
		gen  int64
		data []byte
	}{sidPDF: {gen: 99, data: r106PDF}}}
	res, err := e.d.RunOnce(ctx())
	if err != nil || res.Code != maildispatch.CodeFailed || e.smtp.Data() != 0 {
		t.Fatalf("gen mismatch RunOnce: %+v %v smtp=%d", res, err, e.smtp.Data())
	}
	var rc1 string
	_ = e.adm.Pool.QueryRow(ctx(), `SELECT result_code FROM outbox.items WHERE id = $1::uuid`, id1).Scan(&rc1)
	if rc1 != "attachment_changed" {
		t.Fatalf("result_code = %q, want attachment_changed", rc1)
	}
	e.clearNotices(t)

	// 2. Nil fetcher -> render_failed, zero SMTP.
	id2 := e.queueClassF(t, "r106-nil-fetcher", "See attached.", []attach.Part{part})
	e.d.Attachments = nil
	res2, err := e.d.RunOnce(ctx())
	if err != nil || res2.Code != maildispatch.CodeFailed || e.smtp.Data() != 0 {
		t.Fatalf("nil fetcher: %+v %v smtp=%d", res2, err, e.smtp.Data())
	}
	var rc2 string
	_ = e.adm.Pool.QueryRow(ctx(), `SELECT result_code FROM outbox.items WHERE id = $1::uuid`, id2).Scan(&rc2)
	if rc2 != "render_failed" {
		t.Fatalf("nil fetcher result_code = %q, want render_failed", rc2)
	}
	e.clearNotices(t)

	// 3. Emergency off-switch (AttachmentsEnabled = false) -> policy_blocked, zero SMTP; plain send still succeeds!
	id3 := e.queueClassF(t, "r106-flag-off", "See attached.", []attach.Part{part})
	off := false
	e.d.AttachmentsEnabled = &off
	e.d.Attachments = &genFetcher{objs: map[string]struct {
		gen  int64
		data []byte
	}{sidPDF: {gen: 10, data: r106PDF}}}
	res3, err := e.d.RunOnce(ctx())
	if err != nil || res3.Code != maildispatch.CodeFailed || e.smtp.Data() != 0 {
		t.Fatalf("flag off: %+v %v smtp=%d", res3, err, e.smtp.Data())
	}
	var rc3 string
	_ = e.adm.Pool.QueryRow(ctx(), `SELECT result_code FROM outbox.items WHERE id = $1::uuid`, id3).Scan(&rc3)
	if rc3 != "policy_blocked" {
		t.Fatalf("flag off result_code = %q, want policy_blocked", rc3)
	}
	e.clearNotices(t)

	// Plain send with AttachmentsEnabled=false still goes through unchanged
	// (re-enable email after the 3 consecutive failure tests tripped consecutive_errors).
	if _, err := e.own.ControlEnable(ctx(), "email", "owner_cli", "re_enable"); err != nil {
		t.Fatal(err)
	}
	tj, _ := json.Marshal(mailcompose.Target{Mode: mailcompose.ModeNew, From: sender, To: []string{rcpt}, Cc: []string{}})
	pj, _ := json.Marshal(mailcompose.Payload{Subject: "Plain ok", BodyText: "Plain hello."})
	dp, err := e.mcp.CreateDraft(ctx(), "grokbot-drafter", "r106-plain-while-off", "email", "email_new", "A", tj, pj, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ar, err := testutil.ApproveTokenForTest(t, e.mcp, dp.ID, dp.ContentSHA256, "owner-approver"); err != nil || !ar.OK {
		t.Fatalf("ApproveToken plain: %+v %v", ar, err)
	}
	res4, err := e.d.RunOnce(ctx())
	if err != nil || res4.Code != maildispatch.CodeSent || e.smtp.Data() != 1 {
		t.Fatalf("plain send while flag off: %+v %v smtp=%d", res4, err, e.smtp.Data())
	}
}

// Round 106 pass 2: dispatcher fails closed BEFORE SMTP (SMTP Data count 0) on
// size mismatch, hash mismatch, and sniff/type mismatch, recording
// result_code=attachment_changed in each case.
func TestR106SizeHashSniffMismatchFailBeforeSMTP(t *testing.T) {
	e := setup(t, nil)
	const sidPDF = "22222222-3333-4444-9555-666666666666"
	part := attach.Part{
		StagingID: sidPDF, Filename: "doc.pdf", MIME: "application/pdf",
		Size: int64(len(r106PDF)), SHA256: r106SHA(r106PDF), Generation: 10, Disposition: attach.DispositionAttachment,
	}

	// 1. Size mismatch (same generation, wrong byte length) -> attachment_changed, zero SMTP.
	id1 := e.queueClassF(t, "r106-size-mismatch", "See attached.", []attach.Part{part})
	e.d.Attachments = &genFetcher{objs: map[string]struct {
		gen  int64
		data []byte
	}{sidPDF: {gen: 10, data: append(append([]byte(nil), r106PDF...), ' ')}}}
	if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeFailed || e.smtp.Data() != 0 {
		t.Fatalf("size mismatch: %+v %v smtp=%d", r, err, e.smtp.Data())
	}
	var rc1 string
	_ = e.adm.Pool.QueryRow(ctx(), `SELECT result_code FROM outbox.items WHERE id = $1::uuid`, id1).Scan(&rc1)
	if rc1 != "attachment_changed" {
		t.Fatalf("size mismatch result_code = %q, want attachment_changed", rc1)
	}
	e.clearNotices(t)

	// 2. Hash mismatch (same generation, same length, valid PDF magic, mutated content) -> attachment_changed, zero SMTP.
	mutatedPDF := append([]byte(nil), r106PDF...)
	mutatedPDF[len(mutatedPDF)-2] = 'X'
	id2 := e.queueClassF(t, "r106-hash-mismatch", "See attached.", []attach.Part{part})
	e.d.Attachments = &genFetcher{objs: map[string]struct {
		gen  int64
		data []byte
	}{sidPDF: {gen: 10, data: mutatedPDF}}}
	if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeFailed || e.smtp.Data() != 0 {
		t.Fatalf("hash mismatch: %+v %v smtp=%d", r, err, e.smtp.Data())
	}
	var rc2 string
	_ = e.adm.Pool.QueryRow(ctx(), `SELECT result_code FROM outbox.items WHERE id = $1::uuid`, id2).Scan(&rc2)
	if rc2 != "attachment_changed" {
		t.Fatalf("hash mismatch result_code = %q, want attachment_changed", rc2)
	}
	e.clearNotices(t)

	// 3. Sniff mismatch (same generation, size, and sha256 match SVG bytes, but part claims application/pdf) -> attachment_changed, zero SMTP.
	svgBytes := []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>")
	sniffPart := attach.Part{
		StagingID: sidPDF, Filename: "doc.pdf", MIME: "application/pdf",
		Size: int64(len(svgBytes)), SHA256: r106SHA(svgBytes), Generation: 10, Disposition: attach.DispositionAttachment,
	}
	id3 := e.queueClassF(t, "r106-sniff-mismatch", "See attached.", []attach.Part{sniffPart})
	e.d.Attachments = &genFetcher{objs: map[string]struct {
		gen  int64
		data []byte
	}{sidPDF: {gen: 10, data: svgBytes}}}
	if r, err := e.d.RunOnce(ctx()); err != nil || r.Code != maildispatch.CodeFailed || e.smtp.Data() != 0 {
		t.Fatalf("sniff mismatch: %+v %v smtp=%d", r, err, e.smtp.Data())
	}
	var rc3 string
	_ = e.adm.Pool.QueryRow(ctx(), `SELECT result_code FROM outbox.items WHERE id = $1::uuid`, id3).Scan(&rc3)
	if rc3 != "attachment_changed" {
		t.Fatalf("sniff mismatch result_code = %q, want attachment_changed", rc3)
	}
}
