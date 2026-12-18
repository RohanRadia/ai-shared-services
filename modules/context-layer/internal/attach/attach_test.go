package attach

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

var (
	samplePDF  = []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	sampleJPEG = []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0xff, 0xd9}
	samplePNG  = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x00, 0x00, 0x00, 0x0d}
	sampleGIF  = []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\xff\xff\x00\x00\x00!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
	sampleWebP = []byte{'R', 'I', 'F', 'F', 0x10, 0x00, 0x00, 0x00, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' '}
)

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestSniffBytesAndAllowList(t *testing.T) {
	good := []struct {
		name string
		data []byte
		mime string
		disp string
	}{
		{"doc.pdf", samplePDF, "application/pdf", DispositionAttachment},
		{"photo.jpg", sampleJPEG, "image/jpeg", DispositionAttachment},
		{"photo.jpeg", sampleJPEG, "image/jpeg", DispositionInline},
		{"shot.png", samplePNG, "image/png", DispositionInline},
		{"anim.gif", sampleGIF, "image/gif", DispositionInline},
		{"pic.webp", sampleWebP, "image/webp", DispositionInline},
		{"notes.txt", []byte("hello, world\n"), "text/plain", DispositionAttachment},
		{"data.csv", []byte("a,b\n1,2\n"), "text/csv", DispositionAttachment},
	}
	for _, tc := range good {
		got, err := SniffBytes(tc.name, tc.data)
		if err != nil || got != tc.mime {
			t.Errorf("SniffBytes(%s) = %q, %v; want %q", tc.name, got, err, tc.mime)
		}
		if !AllowedForDisposition(got, tc.disp) {
			t.Errorf("AllowedForDisposition(%s, %s) = false", got, tc.disp)
		}
	}

	// GIF is inline-only, NOT allowed as an attachment (Architect A1 / Security Reviewer S-AC8).
	if AllowedForDisposition("image/gif", DispositionAttachment) {
		t.Fatal("GIF attachment must be refused")
	}
	if !AllowedForDisposition("image/gif", DispositionInline) {
		t.Fatal("GIF inline must be allowed")
	}
	// PDF / text / csv cannot be inline.
	for _, m := range []string{"application/pdf", "text/plain", "text/csv"} {
		if AllowedForDisposition(m, DispositionInline) {
			t.Errorf("%s must not be allowed inline", m)
		}
	}

	// Refusals: magic mismatch, SVG/HTML, DOCX/XLSX, archives, executables, scripts, NUL in text.
	bad := []struct {
		name string
		data []byte
	}{
		{"fake.jpg", []byte("<svg xmlns='http://www.w3.org/2000/svg'></svg>")},
		{"fake.png", []byte("<html><script>alert(1)</script></html>")},
		{"fake.pdf", []byte("<!DOCTYPE html><body>hi</body>")},
		{"page.html", []byte("<html><body>hi</body></html>")},
		{"vector.svg", []byte("<svg></svg>")},
		{"report.docx", []byte{'P', 'K', 0x03, 0x04, 0x14, 0x00}},
		{"sheet.xlsx", []byte{'P', 'K', 0x03, 0x04, 0x14, 0x00}},
		{"legacy.doc", []byte{0xd0, 0xcf, 0x11, 0xe0, 0xa1, 0xb1}},
		{"archive.zip", []byte{'P', 'K', 0x03, 0x04, 0x14, 0x00}},
		{"run.sh", []byte("#!/bin/sh\necho hi\n")},
		{"bin.exe", []byte("MZ\x90\x00")},
		{"elf.txt", []byte{0x7f, 'E', 'L', 'F', 0x02}},
		{"nul.txt", []byte("hello\x00world")},
		{"badutf8.txt", []byte{0xff, 0xfe, 0xfd}},
		{"mismatch.pdf", sampleJPEG},
		{"mismatch.jpg", samplePNG},
		{"html.txt", []byte("<html>nope</html>")},
		{"svg.txt", []byte("  <svg onload=1>")},
	}
	for _, tc := range bad {
		if got, err := SniffBytes(tc.name, tc.data); err == nil {
			t.Errorf("SniffBytes(%s) accepted as %q", tc.name, got)
		} else if !errors.Is(err, ErrPolicyBlocked) {
			t.Errorf("SniffBytes(%s) err = %v, want ErrPolicyBlocked", tc.name, err)
		}
	}
}

func TestCheckFilenameAndFuzz(t *testing.T) {
	bad := []string{
		"", ".", "..", "../a.pdf", "a/b.pdf", `a\b.pdf`, "a..b.pdf",
		"a\r\nb.pdf", "a\nb.pdf", "a\x00b.pdf", "a\u202eb.pdf", "a\u200bb.pdf",
		" leading.pdf", "trailing.pdf ", "dot.", "noext",
		strings.Repeat("a", 97) + ".pdf", // 101 bytes > 100
		"a{{inline:b}}.pdf",
	}
	for _, n := range bad {
		if err := CheckFilename(n); err == nil {
			t.Errorf("CheckFilename(%q) accepted", n)
		}
	}
	good := []string{
		"invoice.pdf", "résumé.pdf", "photo (1).jpg", `pic<1>&"2".jpg`,
		strings.Repeat("a", 96) + ".pdf", // exactly 100 bytes
	}
	for _, n := range good {
		if err := CheckFilename(n); err != nil {
			t.Errorf("CheckFilename(%q) rejected: %v", n, err)
		}
	}
}

// FF-MS-11 style fuzz test on attachment filenames.
func FuzzCheckFilename(f *testing.F) {
	for _, seed := range []string{
		"invoice.pdf", "../etc/passwd", "a/b.png", `a\b.jpg`, "x\r\nBcc: y@z",
		"x\x00.pdf", "x\u202e.pdf", "résumé.pdf", `a<script>.jpg`, strings.Repeat("a", 120) + ".pdf",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, name string) {
		err := CheckFilename(name)
		if err != nil {
			return
		}
		if len(name) == 0 || len(name) > MaxFilenameBytes {
			t.Fatalf("accepted bad length %d", len(name))
		}
		if strings.ContainsAny(name, "/\\\r\n\x00") || strings.Contains(name, "..") {
			t.Fatalf("accepted unsafe filename %q", name)
		}
		if HasControlOrBidi(name, false) {
			t.Fatalf("accepted control/bidi filename %q", name)
		}
	})
}

func TestValidatePartsAndMarkers(t *testing.T) {
	const sid1 = "11111111-2222-4333-8444-555555555555"
	const sid2 = "22222222-3333-4444-9555-666666666666"
	const sid3 = "33333333-4444-4555-a666-777777777777"
	const sid4 = "44444444-5555-4666-b777-888888888888"

	cid1, err := GenerateCID("owner@example.com")
	if err != nil || !ValidCID(cid1) {
		t.Fatalf("GenerateCID: %q %v", cid1, err)
	}
	cid2, _ := GenerateCID("owner@example.com")
	if cid1 == cid2 {
		t.Fatal("CIDs collided")
	}

	inl := Part{StagingID: sid1, Filename: "shot.jpg", MIME: "image/jpeg", Size: int64(len(sampleJPEG)), SHA256: sha(sampleJPEG), Generation: 10, Disposition: DispositionInline}
	att := Part{StagingID: sid2, Filename: "doc.pdf", MIME: "application/pdf", Size: int64(len(samplePDF)), SHA256: sha(samplePDF), Generation: 11, Disposition: DispositionAttachment}

	// Happy path (client input, no CID yet).
	if err := ValidatePartsAndMarkers("Hi\n\n{{inline:shot.jpg}}\n\nBye", []Part{inl, att}, false); err != nil {
		t.Fatalf("happy client: %v", err)
	}
	// Client-supplied CID refused.
	inlWithCID := inl
	inlWithCID.CID = cid1
	if err := ValidatePartsAndMarkers("Hi\n{{inline:shot.jpg}}\nBye", []Part{inlWithCID}, false); !errors.Is(err, ErrInlineInvalid) {
		t.Fatalf("client cid: %v", err)
	}
	// Stored draft requires CID.
	if err := ValidatePartsAndMarkers("Hi\n{{inline:shot.jpg}}\nBye", []Part{inl}, true); !errors.Is(err, ErrInlineInvalid) {
		t.Fatalf("missing stored cid: %v", err)
	}
	if err := ValidatePartsAndMarkers("Hi\n{{inline:shot.jpg}}\nBye", []Part{inlWithCID, att}, true); err != nil {
		t.Fatalf("happy stored: %v", err)
	}

	// Marker mismatches -> ErrInlineInvalid.
	for name, tc := range map[string]struct {
		body  string
		parts []Part
	}{
		"unknown marker":      {"Hi\n{{inline:missing.jpg}}\nBye", []Part{att}},
		"stray marker plain":  {"Hi\n{{inline:missing.jpg}}\nBye", nil},
		"marker to attach":    {"Hi\n{{inline:doc.pdf}}\nBye", []Part{att}},
		"unused inline":       {"Hi\nBye", []Part{inlWithCID}},
		"marker used twice":   {"{{inline:shot.jpg}}\n{{inline:shot.jpg}}", []Part{inlWithCID}},
		"mid-line marker":     {"see {{inline:shot.jpg}} here", []Part{inlWithCID}},
		"dup inline filename": {"{{inline:shot.jpg}}", []Part{inlWithCID, {StagingID: sid3, Filename: "shot.jpg", MIME: "image/jpeg", Size: 10, SHA256: sha(sampleJPEG), Generation: 12, Disposition: DispositionInline, CID: cid2}}},
	} {
		if err := ValidatePartsAndMarkers(tc.body, tc.parts, true); !errors.Is(err, ErrInlineInvalid) {
			t.Errorf("%s: got %v, want ErrInlineInvalid", name, err)
		}
	}

	// Non-staging sources -> ErrPolicyBlocked.
	for _, badID := range []string{"gs://my-bucket/staging/x", "/etc/passwd", "../secret", "50-people/owner.md", "ms06/obj"} {
		badPart := att
		badPart.StagingID = badID
		if err := ValidatePartMeta(badPart, false); !errors.Is(err, ErrPolicyBlocked) {
			t.Errorf("staging_id %q: got %v, want ErrPolicyBlocked", badID, err)
		}
	}

	// Caps: >3 parts, >5 MiB single, >10 MiB total.
	big := att
	big.Size = MaxPartBytes + 1
	if err := ValidatePartsAndMarkers("Hi", []Part{big}, true); err == nil {
		t.Error("oversize part accepted")
	}
	p4 := []Part{
		att,
		{StagingID: sid1, Filename: "a.pdf", MIME: "application/pdf", Size: 10, SHA256: sha(samplePDF), Generation: 1, Disposition: DispositionAttachment},
		{StagingID: sid3, Filename: "b.pdf", MIME: "application/pdf", Size: 10, SHA256: sha(samplePDF), Generation: 2, Disposition: DispositionAttachment},
		{StagingID: sid4, Filename: "c.pdf", MIME: "application/pdf", Size: 10, SHA256: sha(samplePDF), Generation: 3, Disposition: DispositionAttachment},
	}
	if err := ValidatePartsAndMarkers("Hi", p4, true); err == nil {
		t.Error("4th part accepted")
	}
	overTotal := []Part{
		{StagingID: sid1, Filename: "a.pdf", MIME: "application/pdf", Size: 4 << 20, SHA256: sha(samplePDF), Generation: 1, Disposition: DispositionAttachment},
		{StagingID: sid2, Filename: "b.pdf", MIME: "application/pdf", Size: 4 << 20, SHA256: sha(samplePDF), Generation: 2, Disposition: DispositionAttachment},
		{StagingID: sid3, Filename: "c.pdf", MIME: "application/pdf", Size: 3 << 20, SHA256: sha(samplePDF), Generation: 3, Disposition: DispositionAttachment},
	}
	if err := ValidatePartsAndMarkers("Hi", overTotal, true); err == nil {
		t.Error("total > 10 MiB accepted")
	}
}

type fakeFetcher map[string][]byte

func (f fakeFetcher) Get(_ context.Context, id string, _ int64) ([]byte, error) {
	b, ok := f[id]
	if !ok {
		return nil, ErrAttachmentChanged
	}
	return b, nil
}

func TestFetchAndVerifyDetectsMutation(t *testing.T) {
	const sid = "11111111-2222-4333-8444-555555555555"
	p := Part{StagingID: sid, Filename: "doc.pdf", MIME: "application/pdf", Size: int64(len(samplePDF)), SHA256: sha(samplePDF), Generation: 7, Disposition: DispositionAttachment}
	got, err := FetchAndVerify(context.Background(), fakeFetcher{sid: samplePDF}, []Part{p})
	if err != nil || !bytes.Equal(got[sid], samplePDF) {
		t.Fatalf("happy fetch: %v", err)
	}
	// Mutated bytes same length -> ErrAttachmentChanged.
	mut := append([]byte(nil), samplePDF...)
	mut[len(mut)-1] = 'X'
	if _, err := FetchAndVerify(context.Background(), fakeFetcher{sid: mut}, []Part{p}); !errors.Is(err, ErrAttachmentChanged) {
		t.Fatalf("mutated bytes: %v", err)
	}
	// Nil fetcher -> error.
	if _, err := FetchAndVerify(context.Background(), nil, []Part{p}); err == nil {
		t.Fatal("nil fetcher accepted")
	}
}
