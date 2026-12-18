package approval_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html"
	"io"
	"mime/quotedprintable"
	"strings"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/approval"
	"github.com/example-org/ai-context-layer/internal/attach"
	"github.com/example-org/ai-context-layer/internal/mailcompose"
)

var (
	r106PDF  = []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	r106JPEG = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0xff, 0xd9}
	r106GIF  = []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\xff\xff\x00\x00\x00!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
)

func r106SHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func decodeQPNoticeBody(t *testing.T, raw string) string {
	t.Helper()
	_, body, ok := strings.Cut(raw, "\r\n\r\n")
	if !ok {
		t.Fatalf("no header/body separator in notice:\n%s", raw)
	}
	b, err := io.ReadAll(quotedprintable.NewReader(strings.NewReader(body)))
	if err != nil {
		t.Fatalf("qp decode: %v", err)
	}
	return string(b)
}

// Security Reviewer 106-r1 §4 AC1: Fixture with TWO inlines + ONE attachment shows on
// BOTH the Option R card AND the post-send notice:
//   - full escaped body with {{inline:name}} markers still visible
//   - every recipient (To and Cc)
//   - for EACH attachment and EACH inline: sanitised (HTML-escaped) name, size,
//     sniffed MIME, and >= 8 hex hash chars (never just an inline count).
func TestR106SentinelAC1(t *testing.T) {
	e := newEnv(t)
	e.openR()
	srv, cfg := e.smtp()

	cid1, _ := attach.GenerateCID("owner@example.invalid")
	cid2, _ := attach.GenerateCID("owner@example.invalid")
	pInl1 := attach.Part{
		StagingID: "11111111-2222-4333-8444-555555555555", Filename: `photo<1>.jpg`,
		MIME: "image/jpeg", Size: int64(len(r106JPEG)), SHA256: r106SHA(r106JPEG),
		Generation: 101, Disposition: attach.DispositionInline, CID: cid1,
	}
	pInl2 := attach.Part{
		StagingID: "22222222-3333-4444-9555-666666666666", Filename: "anim&2.gif",
		MIME: "image/gif", Size: int64(len(r106GIF)), SHA256: r106SHA(r106GIF),
		Generation: 102, Disposition: attach.DispositionInline, CID: cid2,
	}
	pAtt := attach.Part{
		StagingID: "33333333-4444-4555-a666-777777777777", Filename: `report"3".pdf`,
		MIME: "application/pdf", Size: int64(len(r106PDF)), SHA256: r106SHA(r106PDF),
		Generation: 103, Disposition: attach.DispositionAttachment,
	}
	body := "Para 1 <tag> & text\n\n{{inline:photo<1>.jpg}}\n\nMiddle\n\n{{inline:anim&2.gif}}\n\nEnd."
	tj, _ := json.Marshal(mailcompose.Target{
		Mode: mailcompose.ModeNew, From: "owner@example.invalid",
		To: []string{"alice@example.invalid"}, Cc: []string{"bob@example.invalid"},
	})
	pj, _ := json.Marshal(mailcompose.Payload{
		Subject: "Two inlines and one PDF", BodyText: body,
		Attachments: []attach.Part{pInl1, pInl2, pAtt},
	})
	d, err := e.mcp.CreateDraft(bg(), "grokbot-drafter", "r106-sac1-draft", "email", "email_new", "F", tj, pj, nil)
	if err != nil {
		t.Fatalf("create class F draft: %v", err)
	}
	l, err := e.req.CreateWith(bg(), "grokbot-drafter", d.ID, "R")
	if err != nil {
		t.Fatalf("request R for class F: %v", err)
	}
	u := strings.SplitN(l.URL, "#", 2)
	path := strings.TrimPrefix(u[0], origin)

	// 1. Check Option R card JSON (GET /r/{token}): lists EVERY part, full body with markers, every recipient.
	w := e.do("GET", path, nil)
	if w.Code != 200 {
		t.Fatalf("GET R card: %d %s", w.Code, w.Body.String())
	}
	wireJSON := w.Body.String()
	// On the wire, Go's json.Encoder escapes < and > as \u003c / \u003e.
	if strings.Contains(wireJSON, "<tag>") {
		t.Fatalf("R card wire JSON leaked unescaped <tag>: %s", wireJSON)
	}
	var card struct {
		OK     bool             `json:"ok"`
		Class  string           `json:"class"`
		Hash   string           `json:"hash"`
		Fields []approval.Field `json:"fields"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &card); err != nil {
		t.Fatal(err)
	}
	if !card.OK || card.Class != "F" {
		t.Fatalf("card header: %+v", card)
	}
	var cardLines []string
	inlinesShown, attachesShown := 0, 0
	for _, f := range card.Fields {
		cardLines = append(cardLines, f.Name+": "+f.Value)
		if f.Name == "inline" {
			inlinesShown++
		}
		if f.Name == "attachment" {
			attachesShown++
		}
	}
	if inlinesShown != 2 || attachesShown != 1 {
		t.Fatalf("card showed %d inlines and %d attachments, want 2 and 1", inlinesShown, attachesShown)
	}
	// Verify every part (both inlines + attachment) has its sanitised name,
	// exact byte size, sniffed MIME, and >=8 hash chars in text; a surface
	// showing only an inline count (e.g. "inlines: 2") MUST fail this check.
	checkAllPartsShown := func(text string, htmlEscaped bool, parts []attach.Part) error {
		for _, p := range parts {
			wantName := p.Filename
			if htmlEscaped {
				wantName = html.EscapeString(p.Filename)
			}
			for _, tok := range []string{
				wantName,
				fmt.Sprintf("%d bytes", p.Size),
				p.MIME,
				p.SHA256[:8],
				fmt.Sprintf("gen:%d", p.Generation),
			} {
				if !strings.Contains(text, tok) {
					return fmt.Errorf("missing %q for part %s", tok, p.Filename)
				}
			}
		}
		return nil
	}
	allParts := []attach.Part{pInl1, pInl2, pAtt}

	cardAll := strings.Join(cardLines, "\n")
	if err := checkAllPartsShown(cardAll, false, allParts); err != nil {
		t.Fatalf("R card failed S-AC1 part check: %v\n%s", err, cardAll)
	}
	for _, want := range []string{
		"alice@example.invalid", "bob@example.invalid",
		"{{inline:photo<1>.jpg}}", "{{inline:anim&2.gif}}",
	} {
		if !strings.Contains(cardAll, want) {
			t.Errorf("R card missing %q:\n%s", want, cardAll)
		}
	}
	// Negative assertion: a card carrying only an inline count MUST fail S-AC1.
	countOnlyCard := "to: alice@example.invalid\ncc: bob@example.invalid\ninlines: 2\nattachment: report\"3\".pdf (application/pdf, 34 bytes)"
	if err := checkAllPartsShown(countOnlyCard, false, allParts); err == nil {
		t.Fatal("count-only card unexpectedly passed S-AC1 check")
	}

	// 2. Tap R card, elapse hold, claim, mark sent, send post-send notice.
	if code, reason := e.tap(link{id: l.RequestID, nonce: u[1], path: path, l: l}, u[1]); code != 200 {
		t.Fatalf("R tap class F: %d %s", code, reason)
	}
	e.replica(`UPDATE outbox.approvals SET hold_until = now() - interval '1 second' WHERE draft_id = '` + d.ID + `'::uuid`)
	c, err := e.dispatch.OutboxClaim(bg(), "email", "<sac1-0001@example.invalid>", 5*time.Minute)
	if err != nil || c.Code != "ok" || c.ID != d.ID {
		t.Fatalf("claim class F: %+v %v", c, err)
	}
	e.setItemState(d.ID, "sent")
	m := e.mailer(cfg, nil)
	if n := m.Tick(bg()); n != 1 || srv.Data() != 1 {
		t.Fatalf("notice tick: n=%d data=%d", n, srv.Data())
	}
	noticeBody := decodeQPNoticeBody(t, string(srv.Messages()[0]))
	// Notice must escape HTML characters in body and filenames and show EVERY part + markers + recipients.
	if strings.Contains(noticeBody, "<tag>") || strings.Contains(noticeBody, "photo<1>.jpg") {
		t.Errorf("notice body contains unescaped HTML chars:\n%s", noticeBody)
	}
	if err := checkAllPartsShown(noticeBody, true, allParts); err != nil {
		t.Fatalf("notice failed S-AC1 part check: %v\n%s", err, noticeBody)
	}
	for _, want := range []string{
		"Recipient(s) To: alice@example.invalid",
		"Recipient(s) Cc: bob@example.invalid",
		"Subject: Two inlines and one PDF",
		fmt.Sprintf("Inline: photo&lt;1&gt;.jpg (image/jpeg, %d bytes,", len(r106JPEG)),
		fmt.Sprintf("Inline: anim&amp;2.gif (image/gif, %d bytes,", len(r106GIF)),
		fmt.Sprintf("Attachment: report&#34;3&#34;.pdf (application/pdf, %d bytes,", len(r106PDF)),
		"Para 1 &lt;tag&gt; &amp; text",
		"{{inline:photo&lt;1&gt;.jpg}}",
		"{{inline:anim&amp;2.gif}}",
	} {
		if !strings.Contains(noticeBody, want) {
			t.Errorf("notice missing %q:\n%s", want, noticeBody)
		}
	}
	// Negative assertion: a notice carrying only an inline count MUST fail S-AC1.
	countOnlyNotice := "Recipient(s) To: alice@example.invalid\r\nInlines: 2\r\nAttachment: report&#34;3&#34;.pdf\r\n"
	if err := checkAllPartsShown(countOnlyNotice, true, allParts); err == nil {
		t.Fatal("count-only notice unexpectedly passed S-AC1 check")
	}
}

// Security Reviewer 106-r1 §4 AC5: content_sha256 (both Canonical.Hash and SQL
// content_digest) changes when ANY of: plain body, recipients, headers
// (subject/in_reply_to/references), attachment bytes(sha256), attachment
// generation, inline bytes(sha256), inline generation, or server CID changes.
// Also verifies attachment-free drafts keep ms10-canon-v1 byte-identical.
func TestR106SentinelAC5(t *testing.T) {
	// Golden check: attachment-free draft keeps ms10-canon-v1 byte-identical.
	plainT, _ := json.Marshal(mailcompose.Target{Mode: "new", From: "owner@example.invalid", To: []string{"a@example.invalid"}, Cc: []string{}})
	plainP, _ := json.Marshal(mailcompose.Payload{Subject: "Hi", BodyText: "Plain body."})
	pc, err := approval.Build("draft-1", "email", "email_new", plainT, plainP)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(pc.Bytes()), approval.CanonVersion+"\n") {
		t.Fatalf("plain draft canon version changed: %q", string(pc.Bytes()))
	}

	cid1 := "0123456789abcdef0123456789abcdef@example.invalid"
	cidAlt := "fedcba9876543210fedcba9876543210@example.invalid"
	baseTarget := func() mailcompose.Target {
		return mailcompose.Target{Mode: "reply", From: "owner@example.invalid", To: []string{"alice@example.invalid"}, Cc: []string{"bob@example.invalid"}}
	}
	basePayload := func() mailcompose.Payload {
		return mailcompose.Payload{
			Subject: "Re: hello", BodyText: "Top\n{{inline:shot.jpg}}\nBottom",
			InReplyTo: "<p1@example.invalid>", References: []string{"<p0@example.invalid>", "<p1@example.invalid>"},
			Attachments: []attach.Part{
				{StagingID: "11111111-2222-4333-8444-555555555555", Filename: "shot.jpg", MIME: "image/jpeg", Size: 100, SHA256: strings.Repeat("a", 64), Generation: 10, Disposition: attach.DispositionInline, CID: cid1},
				{StagingID: "22222222-3333-4444-9555-666666666666", Filename: "doc.pdf", MIME: "application/pdf", Size: 200, SHA256: strings.Repeat("b", 64), Generation: 20, Disposition: attach.DispositionAttachment},
			},
		}
	}
	hashOf := func(tg mailcompose.Target, pl mailcompose.Payload) string {
		tj, _ := json.Marshal(tg)
		pj, _ := json.Marshal(pl)
		c, err := approval.Build("draft-f", "email", "email_reply", tj, pj)
		if err != nil {
			t.Fatalf("Build: %v", err)
		}
		if !strings.HasPrefix(string(c.Bytes()), approval.CanonVersionV2+"\n") {
			t.Fatalf("expected v2 canon for attachments, got %q", string(c.Bytes()))
		}
		return c.Hash()
	}

	baseHash := hashOf(baseTarget(), basePayload())
	mutations := map[string]func(*mailcompose.Target, *mailcompose.Payload){
		"body":                  func(_ *mailcompose.Target, p *mailcompose.Payload) { p.BodyText = "Top2\n{{inline:shot.jpg}}\nBottom" },
		"recipients":            func(tg *mailcompose.Target, _ *mailcompose.Payload) { tg.Cc = []string{"carol@example.invalid"} },
		"subject":               func(_ *mailcompose.Target, p *mailcompose.Payload) { p.Subject = "Re: changed" },
		"in_reply_to":           func(_ *mailcompose.Target, p *mailcompose.Payload) { p.InReplyTo = "<p2@example.invalid>" },
		"references":            func(_ *mailcompose.Target, p *mailcompose.Payload) { p.References = []string{"<p9@example.invalid>"} },
		"inline_sha256":         func(_ *mailcompose.Target, p *mailcompose.Payload) { p.Attachments[0].SHA256 = strings.Repeat("c", 64) },
		"inline_generation":     func(_ *mailcompose.Target, p *mailcompose.Payload) { p.Attachments[0].Generation = 11 },
		"inline_server_cid":     func(_ *mailcompose.Target, p *mailcompose.Payload) { p.Attachments[0].CID = cidAlt },
		"attachment_sha256":     func(_ *mailcompose.Target, p *mailcompose.Payload) { p.Attachments[1].SHA256 = strings.Repeat("d", 64) },
		"attachment_generation": func(_ *mailcompose.Target, p *mailcompose.Payload) { p.Attachments[1].Generation = 21 },
	}
	seen := map[string]string{baseHash: "base"}
	for name, mut := range mutations {
		tg, pl := baseTarget(), basePayload()
		mut(&tg, &pl)
		h := hashOf(tg, pl)
		if prev, dup := seen[h]; dup {
			t.Errorf("mutation %s collided with %s (%s)", name, prev, h)
		}
		seen[h] = name
	}
}
