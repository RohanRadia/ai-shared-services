package attachgcs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/attach"
)

func TestStageFileAndFetchRoundTrip(t *testing.T) {
	pdf := []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
	jpeg := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0xff, 0xd9}
	gif := []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\xff\xff\xff\x00\x00\x00!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")

	type obj struct {
		data []byte
		gen  string
		ct   string
		meta map[string]string
	}
	stored := map[string]obj{}
	genSeq := 100

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake-tok" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.Method == http.MethodPost {
			if r.URL.Query().Get("uploadType") != "multipart" || r.URL.Query().Get("ifGenerationMatch") != "0" {
				http.Error(w, "bad query", http.StatusBadRequest)
				return
			}
			_, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil {
				http.Error(w, "bad ct", http.StatusBadRequest)
				return
			}
			mr := multipart.NewReader(r.Body, params["boundary"])
			p1, err := mr.NextPart()
			if err != nil {
				http.Error(w, "p1", http.StatusBadRequest)
				return
			}
			var meta struct {
				Name        string            `json:"name"`
				ContentType string            `json:"contentType"`
				Metadata    map[string]string `json:"metadata"`
			}
			_ = json.NewDecoder(p1).Decode(&meta)
			p2, err := mr.NextPart()
			if err != nil {
				http.Error(w, "p2", http.StatusBadRequest)
				return
			}
			data, _ := io.ReadAll(p2)
			genSeq++
			g := json.Number(strings.TrimSpace(string(rune('0'))))
			_ = g
			genStr := "1000" + string(rune('0'+genSeq-100))
			stored[meta.Name] = obj{data: data, gen: genStr, ct: meta.ContentType, meta: meta.Metadata}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"name":"` + meta.Name + `","generation":"` + genStr + `"}`))
			return
		}
		if r.Method == http.MethodGet {
			if r.URL.Query().Get("alt") != "media" {
				http.Error(w, "no alt", http.StatusBadRequest)
				return
			}
			// Path: /storage/v1/b/<bucket>/o/<object>
			idx := strings.Index(r.URL.EscapedPath(), "/o/")
			if idx < 0 {
				http.Error(w, "path", http.StatusNotFound)
				return
			}
			name := strings.ReplaceAll(r.URL.EscapedPath()[idx+3:], "%2F", "/")
			o, ok := stored[name]
			if !ok {
				http.Error(w, "not found", http.StatusNotFound)
				return
			}
			if r.URL.Query().Get("ifGenerationMatch") != o.gen {
				http.Error(w, "precondition failed", http.StatusPreconditionFailed)
				return
			}
			_, _ = w.Write(o.data)
			return
		}
		http.Error(w, "method", http.StatusMethodNotAllowed)
	}))
	defer srv.Close()

	dir := t.TempDir()
	pdfPath := filepath.Join(dir, "report.pdf")
	jpgPath := filepath.Join(dir, "shot.jpg")
	gifPath := filepath.Join(dir, "anim.gif")
	symPath := filepath.Join(dir, "link.pdf")
	badPath := filepath.Join(dir, "fake.jpg")
	docxPath := filepath.Join(dir, "doc.docx")
	_ = os.WriteFile(pdfPath, pdf, 0o600)
	_ = os.WriteFile(jpgPath, jpeg, 0o600)
	_ = os.WriteFile(gifPath, gif, 0o600)
	_ = os.Symlink(pdfPath, symPath)
	_ = os.WriteFile(badPath, []byte("<svg></svg>"), 0o600)
	_ = os.WriteFile(docxPath, []byte{'P', 'K', 0x03, 0x04}, 0o600)

	up := &Uploader{
		Bucket:     "proj-context-attach-staging",
		UploadBase: srv.URL + "/upload/storage/v1",
		Token:      func(context.Context) (string, error) { return "fake-tok", nil },
	}
	pPDF, err := up.StageFile(context.Background(), pdfPath, false)
	if err != nil {
		t.Fatalf("stage pdf: %v", err)
	}
	sumPDF := sha256.Sum256(pdf)
	if pPDF.MIME != "application/pdf" || pPDF.Disposition != attach.DispositionAttachment ||
		pPDF.SHA256 != hex.EncodeToString(sumPDF[:]) || pPDF.Generation <= 0 || pPDF.CID != "" {
		t.Fatalf("unexpected pdf part: %+v", pPDF)
	}
	if _, ok := stored["staging/"+pPDF.StagingID]; !ok {
		t.Fatalf("object not stored under staging/ prefix: %v", stored)
	}

	pJPG, err := up.StageFile(context.Background(), jpgPath, true)
	if err != nil || pJPG.Disposition != attach.DispositionInline || pJPG.MIME != "image/jpeg" {
		t.Fatalf("stage inline jpg: %+v %v", pJPG, err)
	}

	// GIF inline allowed, GIF attachment refused.
	if pGIF, err := up.StageFile(context.Background(), gifPath, true); err != nil || pGIF.MIME != "image/gif" {
		t.Fatalf("stage inline gif: %+v %v", pGIF, err)
	}
	if _, err := up.StageFile(context.Background(), gifPath, false); !errors.Is(err, attach.ErrPolicyBlocked) {
		t.Fatalf("gif attachment: %v, want ErrPolicyBlocked", err)
	}

	// Refusals: symlink, directory, SVG in .jpg, DOCX.
	for name, p := range map[string]string{
		"symlink": symPath, "dir": dir, "svg_as_jpg": badPath, "docx": docxPath,
	} {
		if _, err := up.StageFile(context.Background(), p, false); !errors.Is(err, attach.ErrPolicyBlocked) {
			t.Errorf("%s: got %v, want ErrPolicyBlocked", name, err)
		}
	}

	// Fetch with matching generation succeeds; wrong generation -> ErrAttachmentChanged (412).
	fetcher := &Fetcher{
		Bucket:       "proj-context-attach-staging",
		DownloadBase: srv.URL + "/storage/v1",
		Token:        func(context.Context) (string, error) { return "fake-tok", nil },
	}
	got, err := fetcher.Get(context.Background(), pPDF.StagingID, pPDF.Generation)
	if err != nil || !bytes.Equal(got, pdf) {
		t.Fatalf("fetch pdf: %v", err)
	}
	if _, err := fetcher.Get(context.Background(), pPDF.StagingID, pPDF.Generation+1); !errors.Is(err, attach.ErrAttachmentChanged) {
		t.Fatalf("wrong gen: %v, want ErrAttachmentChanged", err)
	}
}

// TestFetcherMetadataTokenStrictInputsAndReadCap verifies:
//   - Worker Fetcher uses the VM metadata token endpoint (Metadata-Flavor: Google)
//     and requests ONLY /b/<configured-bucket>/o/staging%2F<uuid>?alt=media&ifGenerationMatch=<gen>.
//   - Invalid bucket, non-UUID staging_id (path traversal, prefix, gs://, etc.),
//     or generation <= 0 are refused BEFORE any HTTP or metadata token call.
//   - Oversize response body is capped at 5 MiB + 1 and fails with ErrAttachmentChanged.
func TestFetcherMetadataTokenStrictInputsAndReadCap(t *testing.T) {
	const validID = "11111111-2222-4333-8444-5555555555aa"
	const bucket = "proj-context-attach-staging"

	metaCalls := 0
	metaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metaCalls++
		if r.Header.Get("Metadata-Flavor") != "Google" {
			http.Error(w, "missing metadata flavor", http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"vm-meta-tok-123","expires_in":300,"token_type":"Bearer"}`))
	}))
	defer metaSrv.Close()

	origMetaURL := MetadataTokenURL
	MetadataTokenURL = metaSrv.URL
	t.Cleanup(func() { MetadataTokenURL = origMetaURL })

	gcsCalls := 0
	var lastPath, lastQuery, lastAuth string
	var serveOversize bool
	gcsSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gcsCalls++
		lastPath = r.URL.EscapedPath()
		lastQuery = r.URL.RawQuery
		lastAuth = r.Header.Get("Authorization")
		if serveOversize {
			chunk := bytes.Repeat([]byte("A"), 64<<10)
			for n := 0; n < (6 << 20); n += len(chunk) {
				if _, err := w.Write(chunk); err != nil {
					return
				}
			}
			return
		}
		_, _ = w.Write([]byte("%PDF-1.7\n%%EOF\n"))
	}))
	defer gcsSrv.Close()

	// 1. Refuse invalid bucket / staging_id / generation BEFORE any HTTP call.
	badInputs := []struct {
		name   string
		bucket string
		id     string
		gen    int64
	}{
		{"empty_bucket", "", validID, 10},
		{"slash_bucket", "proj/other", validID, 10},
		{"dotdot_bucket", "proj..other", validID, 10},
		{"traversal_id", bucket, "../other/file", 10},
		{"prefixed_id", bucket, "staging/" + validID, 10},
		{"gs_url_id", bucket, "gs://" + bucket + "/staging/" + validID, 10},
		{"non_uuid_id", bucket, "not-a-uuid", 10},
		{"uppercase_uuid", bucket, strings.ToUpper(validID), 10},
		{"zero_gen", bucket, validID, 0},
		{"neg_gen", bucket, validID, -5},
	}
	for _, tc := range badInputs {
		f := &Fetcher{Bucket: tc.bucket, DownloadBase: gcsSrv.URL + "/storage/v1"}
		if _, err := f.Get(context.Background(), tc.id, tc.gen); err == nil {
			t.Errorf("%s: unexpectedly succeeded", tc.name)
		}
	}
	if metaCalls != 0 || gcsCalls != 0 {
		t.Fatalf("refused inputs made HTTP calls: meta=%d gcs=%d", metaCalls, gcsCalls)
	}

	// 2. Valid fetch uses VM metadata token and exact staging/<uuid> path.
	f := &Fetcher{Bucket: bucket, DownloadBase: gcsSrv.URL + "/storage/v1"}
	got, err := f.Get(context.Background(), validID, 42)
	if err != nil || string(got) != "%PDF-1.7\n%%EOF\n" {
		t.Fatalf("valid fetch: err=%v got=%q", err, got)
	}
	if metaCalls != 1 || gcsCalls != 1 {
		t.Fatalf("calls: meta=%d gcs=%d, want 1/1", metaCalls, gcsCalls)
	}
	if lastAuth != "Bearer vm-meta-tok-123" {
		t.Fatalf("Authorization = %q, want Bearer vm-meta-tok-123", lastAuth)
	}
	wantPath := "/storage/v1/b/" + bucket + "/o/staging%2F" + validID
	if lastPath != wantPath || lastQuery != "alt=media&ifGenerationMatch=42" {
		t.Fatalf("request = %s?%s, want %s?alt=media&ifGenerationMatch=42", lastPath, lastQuery, wantPath)
	}

	// 3. Response read capped at 5 MiB + 1 -> ErrAttachmentChanged.
	serveOversize = true
	if _, err := f.Get(context.Background(), validID, 42); !errors.Is(err, attach.ErrAttachmentChanged) {
		t.Fatalf("oversize response: got %v, want ErrAttachmentChanged", err)
	}
}
