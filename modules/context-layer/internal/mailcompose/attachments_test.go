package mailcompose

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-message"

	"github.com/example-org/ai-context-layer/internal/attach"
)

var (
	testPDF  = []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	testJPEG = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0xff, 0xd9}
	testPNG  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d}
	testGIF  = []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\xff\xff\x00\x00\x00!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
)

func testSHA(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func makePart(sid, filename, mimeType string, data []byte, gen int64, disp, cid string) Part {
	return Part{
		StagingID: sid, Filename: filename, MIME: mimeType,
		Size: int64(len(data)), SHA256: testSHA(data), Generation: gen,
		Disposition: disp, CID: cid,
	}
}

// Golden test: an attachment-free payload serialises without an "attachments" key
// and produces byte-identical MIME and Preview output.
func TestPlainDraftByteAndHashIdentity(t *testing.T) {
	tgt := Target{Mode: ModeNew, From: from, To: []string{alice}, Cc: []string{}}
	pl := Payload{Subject: "Plain test", BodyText: "Hello Alice.\n"}
	pj, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(pj), "attachments") {
		t.Fatalf("plain payload contains attachments key: %s", pj)
	}
	wantJSON := `{"subject":"Plain test","body_text":"Hello Alice.\n"}`
	if string(pj) != wantJSON {
		t.Fatalf("plain payload json = %s, want %s", pj, wantJSON)
	}
	tj, _ := json.Marshal(tgt)
	ts := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	mid := "<plain-001@example.invalid>"
	draftID := "11111111-2222-3333-4444-555555555555"
	m1, err := RenderMIMEFor(tj, pj, mid, ts, draftID)
	if err != nil {
		t.Fatal(err)
	}
	m2, err := RenderMIMEWithParts(tj, pj, nil, mid, ts, draftID)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(m1, m2) {
		t.Fatal("RenderMIMEWithParts diverged from RenderMIMEFor for plain draft")
	}
	if err := VerifyMIMEForPayload(m1, tj, pj, mid, draftID); err != nil {
		t.Fatalf("VerifyMIMEForPayload plain: %v", err)
	}
}

func TestMIMETreeStructuresAndNonASCIIFilename(t *testing.T) {
	const (
		sid1    = "11111111-2222-4333-8444-555555555555"
		sid2    = "22222222-3333-4444-9555-666666666666"
		draftID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		mid     = "<mime-tree-1@example.invalid>"
	)
	ts := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	cid1, _ := attach.GenerateCID(from)
	tgt := raw(t, Target{Mode: ModeNew, From: from, To: []string{alice}, Cc: []string{}})

	// 1. Attachments only -> top-level multipart/mixed (no multipart/related, no text/html).
	pAtt := makePart(sid1, "résumé.pdf", "application/pdf", testPDF, 42, attach.DispositionAttachment, "")
	plAtt := raw(t, Payload{Subject: "Attached", BodyText: "Please see attached.", Attachments: []Part{pAtt}})
	rawAtt, err := RenderMIMEWithParts(tgt, plAtt, map[string][]byte{sid1: testPDF}, mid, ts, draftID)
	if err != nil {
		t.Fatalf("render attach-only: %v", err)
	}
	if err := VerifyMIMEForPayload(rawAtt, tgt, plAtt, mid, draftID); err != nil {
		t.Fatalf("verify attach-only: %v", err)
	}
	ent, err := message.Read(bytes.NewReader(rawAtt))
	if err != nil {
		t.Fatal(err)
	}
	ct, _, _ := ent.Header.ContentType()
	if ct != "multipart/mixed" {
		t.Fatalf("attach-only top CT = %q, want multipart/mixed", ct)
	}
	// RFC 2231 encoding for non-ASCII filename (Architect Test 7).
	if !strings.Contains(string(rawAtt), "filename*=utf-8''") {
		t.Fatalf("non-ASCII filename not RFC 2231 encoded:\n%s", rawAtt)
	}

	// 2. Inline only -> top-level multipart/related (drops outer multipart/mixed).
	pInl := makePart(sid1, "shot.jpg", "image/jpeg", testJPEG, 43, attach.DispositionInline, cid1)
	plInl := raw(t, Payload{Subject: "Inline only", BodyText: "Look:\n\n{{inline:shot.jpg}}\n\nNice.", Attachments: []Part{pInl}})
	rawInl, err := RenderMIMEWithParts(tgt, plInl, map[string][]byte{sid1: testJPEG}, mid, ts, draftID)
	if err != nil {
		t.Fatalf("render inline-only: %v", err)
	}
	if err := VerifyMIMEForPayload(rawInl, tgt, plInl, mid, draftID); err != nil {
		t.Fatalf("verify inline-only: %v", err)
	}
	ent2, _ := message.Read(bytes.NewReader(rawInl))
	ct2, _, _ := ent2.Header.ContentType()
	if ct2 != "multipart/related" {
		t.Fatalf("inline-only top CT = %q, want multipart/related", ct2)
	}

	// 3. Both inline + attachment -> multipart/mixed -> multipart/related -> multipart/alternative + inline, then attachment.
	pPDF := makePart(sid2, "doc.pdf", "application/pdf", testPDF, 44, attach.DispositionAttachment, "")
	plBoth := raw(t, Payload{Subject: "Both", BodyText: "Para 1\n\n{{inline:shot.jpg}}\n\nPara 2", Attachments: []Part{pInl, pPDF}})
	rawBoth, err := RenderMIMEWithParts(tgt, plBoth, map[string][]byte{sid1: testJPEG, sid2: testPDF}, mid, ts, draftID)
	if err != nil {
		t.Fatalf("render both: %v", err)
	}
	if err := VerifyMIMEForPayload(rawBoth, tgt, plBoth, mid, draftID); err != nil {
		t.Fatalf("verify both: %v", err)
	}
	// Verify plain-text preview shows part metadata and [inline photo: shot.jpg].
	prev, err := Preview(tgt, plBoth)
	if err != nil {
		t.Fatalf("Preview: %v", err)
	}
	for _, want := range []string{"Inline: shot.jpg (image/jpeg,", "Attachment: doc.pdf (application/pdf,", "[inline photo: shot.jpg]", "gen:43", "gen:44", pInl.SHA256[:8], pPDF.SHA256[:8]} {
		if !strings.Contains(prev, want) {
			t.Errorf("Preview missing %q:\n%s", want, prev)
		}
	}
	// VerifyMIMEForPayload catches tampered decoded bytes.
	tampered := bytes.Replace(rawBoth, []byte("%PDF-1.4"), []byte("%PDF-1.5"), 1)
	if !bytes.Equal(tampered, rawBoth) {
		if err := VerifyMIMEForPayload(tampered, tgt, plBoth, mid, draftID); err == nil {
			t.Error("VerifyMIMEForPayload accepted tampered bytes")
		}
	}
}

// Security Reviewer 106-r1 §4 AC2: HTML escapes user AND agent text (body & filename);
// no client/agent text/html part; no raw-HTML or markdown passthrough in renderer.
func TestR106SentinelAC2(t *testing.T) {
	const sid = "11111111-2222-4333-8444-555555555555"
	cid, _ := attach.GenerateCID(from)
	craftedName := `pic<1>&"2".jpg`
	pInl := makePart(sid, craftedName, "image/jpeg", testJPEG, 9, attach.DispositionInline, cid)
	body := `Hello <user> & "agent" <img src="https://example/x"> <script>alert('x')</script>` + "\n" +
		"{{inline:" + craftedName + "}}\n" +
		`After 'quotes' & <b>bold</b>`
	htmlOut, err := RenderInlineHTML(body, []Part{pInl})
	if err != nil {
		t.Fatalf("RenderInlineHTML: %v", err)
	}
	for _, rawBad := range []string{`<img src="https://`, `<script>`, `<b>bold</b>`, `<user>`, `alt="pic<1>`} {
		if strings.Contains(htmlOut, rawBad) {
			t.Errorf("HTML contains unescaped %q:\n%s", rawBad, htmlOut)
		}
	}
	for _, wantEsc := range []string{
		`&lt;img src=&#34;https://example/x&#34;&gt;`,
		`&lt;script&gt;alert(&#39;x&#39;)&lt;/script&gt;`,
		`alt="pic&lt;1&gt;&amp;&#34;2&#34;.jpg"`,
		`<img src="cid:` + cid + `"`,
	} {
		if !strings.Contains(htmlOut, wantEsc) {
			t.Errorf("HTML missing escaped %q:\n%s", wantEsc, htmlOut)
		}
	}
	// Static check on mailcompose.go: no body_html field, no markdown/HTML passthrough library.
	srcBytes, err := os.ReadFile("mailcompose.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(srcBytes)
	for _, banned := range []string{"body_html", "BodyHTML", "template.HTML", "goldmark", "blackfriday", "bluemonday"} {
		if strings.Contains(src, banned) {
			t.Errorf("mailcompose.go contains banned raw-HTML/markdown construct %q", banned)
		}
	}
	// Unknown field body_html is rejected by strict decode.
	tgt := raw(t, Target{Mode: ModeNew, From: from, To: []string{alice}, Cc: []string{}})
	if _, err := Preview(tgt, json.RawMessage(`{"subject":"s","body_text":"hi","body_html":"<b>hi</b>"}`)); err == nil {
		t.Error("body_html field was accepted")
	}
}

// Security Reviewer 106-r1 §4 AC3: No remote content or tracking in generated HTML.
func TestR106SentinelAC3(t *testing.T) {
	const sid = "11111111-2222-4333-8444-555555555555"
	cid, _ := attach.GenerateCID(from)
	pInl := makePart(sid, "photo.png", "image/png", testPNG, 12, attach.DispositionInline, cid)
	body := strings.Join([]string{
		"Visit https://example.com/track.png and http://evil.example/px",
		"data:image/svg+xml;base64,PHN2Zz4= javascript:alert(1) file:///etc/passwd",
		"![tracker](https://evil.example/md.png)",
		"{{inline:photo.png}}",
	}, "\n")
	htmlOut, err := RenderInlineHTML(body, []Part{pInl})
	if err != nil {
		t.Fatalf("RenderInlineHTML: %v", err)
	}
	// Only src attributes allowed are src="cid:...".
	srcAttrRe := regexp.MustCompile(`(?i)\bsrc\s*=\s*"([^"]*)"`)
	matches := srcAttrRe.FindAllStringSubmatch(htmlOut, -1)
	if len(matches) != 1 || matches[0][1] != "cid:"+cid {
		t.Fatalf("unexpected src attributes: %v\n%s", matches, htmlOut)
	}
	// No srcset, CSS url(, style=, href=, or active/external tags.
	for _, pat := range []string{
		`(?i)\bsrcset\s*=`, `(?i)url\s*\(`, `(?i)\bstyle\s*=`, `(?i)\bhref\s*=`,
		`(?i)<\s*(script|iframe|object|embed|link|style|a)\b`,
	} {
		if regexp.MustCompile(pat).MatchString(htmlOut) {
			t.Errorf("HTML matched forbidden pattern %q:\n%s", pat, htmlOut)
		}
	}
	// Bare URLs remain escaped plain text inside <p>.
	if !strings.Contains(htmlOut, "Visit https://example.com/track.png") {
		t.Errorf("bare URL not preserved as text:\n%s", htmlOut)
	}
}

// Security Reviewer 106-r1 §4 AC4: Each <img src="cid:..."> resolves 1:1 to an inline
// part's Content-ID; missing/attachment/leftover -> inline_invalid; server CIDs.
func TestR106SentinelAC4(t *testing.T) {
	const (
		sid1    = "11111111-2222-4333-8444-555555555555"
		sid2    = "22222222-3333-4444-9555-666666666666"
		sid3    = "33333333-4444-4555-a666-777777777777"
		draftID = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"
		mid     = "<ac4-1@example.invalid>"
	)
	cid1, _ := attach.GenerateCID(from)
	cid2, _ := attach.GenerateCID(from)
	if strings.Contains(cid1, "one.jpg") || strings.Contains(cid2, "two.gif") {
		t.Fatalf("CID derived from filename: %s / %s", cid1, cid2)
	}
	p1 := makePart(sid1, "one.jpg", "image/jpeg", testJPEG, 1, attach.DispositionInline, cid1)
	p2 := makePart(sid2, "two.gif", "image/gif", testGIF, 2, attach.DispositionInline, cid2)
	pAtt := makePart(sid3, "doc.pdf", "application/pdf", testPDF, 3, attach.DispositionAttachment, "")
	tgt := raw(t, Target{Mode: ModeNew, From: from, To: []string{alice}, Cc: []string{}})
	pl := raw(t, Payload{
		Subject:     "Two inlines + PDF",
		BodyText:    "A\n{{inline:one.jpg}}\nB\n{{inline:two.gif}}\nC",
		Attachments: []Part{p1, p2, pAtt},
	})
	rawMIME, err := RenderMIMEWithParts(tgt, pl, map[string][]byte{sid1: testJPEG, sid2: testGIF, sid3: testPDF}, mid, time.Now(), draftID)
	if err != nil {
		t.Fatalf("render: %v", err)
	}
	if err := VerifyMIMEForPayload(rawMIME, tgt, pl, mid, draftID); err != nil {
		t.Fatalf("verify: %v", err)
	}

	// Verify parsed HTML has exact 1:1 cid match to inline Content-IDs and plain text has no cid:.
	ent, _ := message.Read(bytes.NewReader(rawMIME))
	var plainText, htmlText string
	var inlineCIDs []string
	var walk func(*message.Entity)
	walk = func(e *message.Entity) {
		if mr := e.MultipartReader(); mr != nil {
			for {
				sub, err := mr.NextPart()
				if errors.Is(err, io.EOF) {
					break
				}
				walk(sub)
			}
			return
		}
		mt, _, _ := e.Header.ContentType()
		disp, _, _ := e.Header.ContentDisposition()
		b, _ := io.ReadAll(e.Body)
		if disp == "" && mt == "text/plain" {
			plainText = string(b)
		} else if disp == "" && mt == "text/html" {
			htmlText = string(b)
		} else if disp == "inline" {
			inlineCIDs = append(inlineCIDs, strings.Trim(strings.TrimSpace(e.Header.Get("Content-ID")), "<>"))
		}
	}
	walk(ent)
	if strings.Contains(plainText, "cid:") {
		t.Errorf("plain text part must not contain cid:: %s", plainText)
	}
	if len(inlineCIDs) != 2 || inlineCIDs[0] != cid1 || inlineCIDs[1] != cid2 {
		t.Fatalf("inline CIDs = %v, want [%s %s]", inlineCIDs, cid1, cid2)
	}
	if strings.Count(htmlText, "cid:"+cid1) != 1 || strings.Count(htmlText, "cid:"+cid2) != 1 {
		t.Fatalf("HTML does not reference each CID once:\n%s", htmlText)
	}

	// Negative cases -> ErrInlineInvalid.
	for name, body := range map[string]string{
		"missing inline":   "A\n{{inline:missing.jpg}}",
		"attach as inline": "A\n{{inline:one.jpg}}\n{{inline:two.gif}}\n{{inline:doc.pdf}}",
		"leftover inline":  "A\n{{inline:one.jpg}}",
	} {
		badPL := raw(t, Payload{Subject: "Bad", BodyText: body, Attachments: []Part{p1, p2, pAtt}})
		if _, err := RenderMIMEWithParts(tgt, badPL, map[string][]byte{sid1: testJPEG, sid2: testGIF, sid3: testPDF}, mid, time.Now(), draftID); !errors.Is(err, attach.ErrInlineInvalid) {
			t.Errorf("%s: got %v, want ErrInlineInvalid", name, err)
		}
	}
}
