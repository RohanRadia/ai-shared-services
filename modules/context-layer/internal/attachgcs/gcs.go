// Package attachgcs talks to the private attachment staging bucket over the
// Google Cloud Storage JSON API (MS-08c Route A). It uses no signed URLs, no
// signBlob, and no HMAC keys:
//
//   - StageFile (owner CLI only) uploads with Application Default Credentials
//     and ifGenerationMatch=0 (create-only).
//   - Fetcher (worker dispatcher only) reads staging/<id> with
//     ifGenerationMatch=<generation> using the VM metadata-server access token.
package attachgcs

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google/uuid"
	"golang.org/x/oauth2/google"

	"github.com/example-org/ai-context-layer/internal/attach"
)

// Endpoints are variables so tests can point them at httptest servers.
var (
	StorageDownloadBaseURL = "https://storage.googleapis.com/storage/v1"
	StorageUploadBaseURL   = "https://storage.googleapis.com/upload/storage/v1"
	MetadataTokenURL       = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"
)

// TokenFunc returns a Bearer access token for GCS API calls.
type TokenFunc func(ctx context.Context) (string, error)

// Uploader stages owner-selected local files into the private staging bucket.
type Uploader struct {
	Bucket     string
	UploadBase string
	Client     *http.Client
	Token      TokenFunc
}

var validBucketRe = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{1,61}[a-z0-9]$`)

func validBucket(name string) bool {
	return validBucketRe.MatchString(name) && !strings.Contains(name, "..")
}

// StageFile lstat-checks path (regular file only, no symlink/dir/device),
// reads at most MaxPartBytes, validates filename and magic bytes, computes
// sha256, and uploads to staging/<uuid> with ifGenerationMatch=0.
func (u *Uploader) StageFile(ctx context.Context, filePath string, inline bool) (attach.Part, error) {
	if !validBucket(u.Bucket) {
		return attach.Part{}, fmt.Errorf("%w: bucket", attach.ErrInvalid)
	}
	info, err := os.Lstat(filePath)
	if err != nil {
		return attach.Part{}, fmt.Errorf("stat file: %w", err)
	}
	if !info.Mode().IsRegular() {
		return attach.Part{}, fmt.Errorf("%w: not a regular file", attach.ErrPolicyBlocked)
	}
	if info.Size() <= 0 || info.Size() > attach.MaxPartBytes {
		return attach.Part{}, fmt.Errorf("%w: file size", attach.ErrInvalid)
	}
	// Open with O_NOFOLLOW to close the Lstat-to-Open symlink swap window.
	f, err := os.OpenFile(filePath, os.O_RDONLY|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return attach.Part{}, fmt.Errorf("open file: %w", err)
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		return attach.Part{}, fmt.Errorf("%w: not a regular file", attach.ErrPolicyBlocked)
	}
	data, err := io.ReadAll(io.LimitReader(f, attach.MaxPartBytes+1))
	if err != nil {
		return attach.Part{}, fmt.Errorf("read file: %w", err)
	}
	if len(data) == 0 || int64(len(data)) > attach.MaxPartBytes {
		return attach.Part{}, fmt.Errorf("%w: file size", attach.ErrInvalid)
	}
	filename := filepath.Base(filePath)
	sniffed, err := attach.SniffBytes(filename, data)
	if err != nil {
		return attach.Part{}, err
	}
	disp := attach.DispositionAttachment
	if inline {
		disp = attach.DispositionInline
	}
	if !attach.AllowedForDisposition(sniffed, disp) {
		return attach.Part{}, fmt.Errorf("%w: disposition mime", attach.ErrPolicyBlocked)
	}
	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])
	stagingID := strings.ToLower(uuid.NewString())
	if !attach.ValidStagingID(stagingID) {
		return attach.Part{}, fmt.Errorf("%w: staging_id", attach.ErrInvalid)
	}

	tokFn := u.Token
	if tokFn == nil {
		tokFn = adcToken
	}
	tok, err := tokFn(ctx)
	if err != nil {
		return attach.Part{}, fmt.Errorf("gcs token: %w", err)
	}

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	metaHeader := make(textproto.MIMEHeader)
	metaHeader.Set("Content-Type", "application/json; charset=UTF-8")
	metaPart, err := mw.CreatePart(metaHeader)
	if err != nil {
		return attach.Part{}, err
	}
	metaPayload := map[string]any{
		"name":        attach.ObjectPrefix + stagingID,
		"contentType": sniffed,
		"metadata": map[string]string{
			"sha256":   shaHex,
			"filename": filename,
			"mime":     sniffed,
		},
	}
	if err := json.NewEncoder(metaPart).Encode(metaPayload); err != nil {
		return attach.Part{}, err
	}
	mediaHeader := make(textproto.MIMEHeader)
	mediaHeader.Set("Content-Type", sniffed)
	mediaPart, err := mw.CreatePart(mediaHeader)
	if err != nil {
		return attach.Part{}, err
	}
	if _, err := mediaPart.Write(data); err != nil {
		return attach.Part{}, err
	}
	if err := mw.Close(); err != nil {
		return attach.Part{}, err
	}

	base := u.UploadBase
	if base == "" {
		base = StorageUploadBaseURL
	}
	endpoint := fmt.Sprintf("%s/b/%s/o?uploadType=multipart&ifGenerationMatch=0",
		strings.TrimRight(base, "/"), url.PathEscape(u.Bucket))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, &body)
	if err != nil {
		return attach.Part{}, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Content-Type", "multipart/related; boundary="+mw.Boundary())

	cli := u.Client
	if cli == nil {
		cli = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := cli.Do(req)
	if err != nil {
		return attach.Part{}, fmt.Errorf("gcs upload: %w", err)
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return attach.Part{}, fmt.Errorf("gcs upload response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return attach.Part{}, fmt.Errorf("gcs upload status %d", resp.StatusCode)
	}
	var parsed struct {
		Generation string `json:"generation"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return attach.Part{}, fmt.Errorf("gcs upload parse: %w", err)
	}
	gen, err := strconv.ParseInt(parsed.Generation, 10, 64)
	if err != nil || gen <= 0 {
		return attach.Part{}, fmt.Errorf("gcs upload invalid generation")
	}
	part := attach.Part{
		StagingID:   stagingID,
		Filename:    filename,
		MIME:        sniffed,
		Size:        int64(len(data)),
		SHA256:      shaHex,
		Generation:  gen,
		Disposition: disp,
	}
	if err := attach.ValidatePartMeta(part, false); err != nil {
		return attach.Part{}, err
	}
	return part, nil
}

// Fetcher reads staged objects pinned to an exact generation using the worker's
// metadata-server credentials (or an injected TokenFunc in tests).
type Fetcher struct {
	Bucket       string
	DownloadBase string
	Client       *http.Client
	Token        TokenFunc
}

// Get fetches staging/<stagingID> with ifGenerationMatch=<generation>.
// A 412 (generation mismatch), 404 (missing/expired), or oversize object
// returns attach.ErrAttachmentChanged.
func (f *Fetcher) Get(ctx context.Context, stagingID string, generation int64) ([]byte, error) {
	if !validBucket(f.Bucket) {
		return nil, fmt.Errorf("%w: bucket", attach.ErrInvalid)
	}
	if !attach.ValidStagingID(stagingID) || generation <= 0 {
		return nil, fmt.Errorf("%w: ref", attach.ErrAttachmentChanged)
	}
	tokFn := f.Token
	if tokFn == nil {
		tokFn = metadataToken
	}
	tok, err := tokFn(ctx)
	if err != nil {
		return nil, fmt.Errorf("gcs token: %w", err)
	}
	base := f.DownloadBase
	if base == "" {
		base = StorageDownloadBaseURL
	}
	objectName := url.PathEscape(attach.ObjectPrefix + stagingID)
	endpoint := fmt.Sprintf("%s/b/%s/o/%s?alt=media&ifGenerationMatch=%d",
		strings.TrimRight(base, "/"), url.PathEscape(f.Bucket), objectName, generation)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)

	cli := f.Client
	if cli == nil {
		cli = &http.Client{Timeout: 30 * time.Second}
	}
	resp, err := cli.Do(req)
	if err != nil {
		return nil, fmt.Errorf("gcs get: %w", err)
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusPreconditionFailed, http.StatusNotFound:
		return nil, fmt.Errorf("%w: status %d", attach.ErrAttachmentChanged, resp.StatusCode)
	default:
		return nil, fmt.Errorf("gcs get status %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, attach.MaxPartBytes+1))
	if err != nil {
		return nil, fmt.Errorf("gcs read: %w", err)
	}
	if len(data) == 0 || int64(len(data)) > attach.MaxPartBytes {
		return nil, fmt.Errorf("%w: size limit", attach.ErrAttachmentChanged)
	}
	return data, nil
}

func adcToken(ctx context.Context) (string, error) {
	ts, err := google.DefaultTokenSource(ctx, "https://www.googleapis.com/auth/devstorage.read_write")
	if err != nil {
		return "", err
	}
	t, err := ts.Token()
	if err != nil {
		return "", err
	}
	if t.AccessToken == "" {
		return "", errors.New("empty adc access token")
	}
	return t.AccessToken, nil
}

func metadataToken(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, MetadataTokenURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Metadata-Flavor", "Google")
	cli := &http.Client{Timeout: 10 * time.Second}
	resp, err := cli.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("metadata token status %d", resp.StatusCode)
	}
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&out); err != nil {
		return "", err
	}
	if out.AccessToken == "" {
		return "", errors.New("empty metadata access token")
	}
	return out.AccessToken, nil
}
