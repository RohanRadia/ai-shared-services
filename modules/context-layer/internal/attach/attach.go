// Package attach is the pure validation, sniffing, marker-binding, and CID
// package for outbound email attachments and inline CID photos (MS-08c Route A,
// Round 106). It imports only the standard library: no network, no database,
// and no send code.
package attach

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Fixed ceilings (08c-C4, Architect A7, Security Reviewer S-AC8). Inlines and attachments
// share these caps.
const (
	MaxParts         = 3
	MaxPartBytes     = 5 << 20  // 5 MiB per staged object
	MaxTotalBytes    = 10 << 20 // 10 MiB total raw (base64 stays < 14 MiB, under Apple's 20 MB)
	MaxFilenameBytes = 100
	MaxDailySends    = 3 // attachment-bearing email sends per Europe/London day
	ObjectPrefix     = "staging/"

	DispositionAttachment = "attachment"
	DispositionInline     = "inline"
)

// Security Reviewer errors returned by validation and verification helpers. Error texts
// name only field or reason codes, never filenames, addresses, hashes or bytes.
var (
	ErrInvalid           = errors.New("invalid_argument")
	ErrPolicyBlocked     = errors.New("policy_blocked")
	ErrInlineInvalid     = errors.New("inline_invalid")
	ErrAttachmentChanged = errors.New("attachment_changed")
)

// Part is one staged object reference stored in mailcompose.Payload.Attachments.
// Raw bytes never live in the database or travel over MCP.
type Part struct {
	StagingID   string `json:"staging_id"`
	Filename    string `json:"filename"`
	MIME        string `json:"mime"`
	Size        int64  `json:"size"`
	SHA256      string `json:"sha256"`
	Generation  int64  `json:"generation"`
	Disposition string `json:"disposition"`
	// CID is server-generated at draft time for inline parts only (empty for
	// attachments and refused on client input).
	CID string `json:"cid,omitempty"`
}

// Fetcher reads a staged object pinned to an exact GCS generation.
type Fetcher interface {
	Get(ctx context.Context, stagingID string, generation int64) ([]byte, error)
}

var (
	uuidV4Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	sha256Re = regexp.MustCompile(`^[0-9a-f]{64}$`)
	cidRe    = regexp.MustCompile(`^[0-9a-f]{32}@[a-z0-9-]+(\.[a-z0-9-]+)+$`)
)

// ValidStagingID reports whether id is a canonical lower-case UUID v4.
func ValidStagingID(id string) bool {
	return uuidV4Re.MatchString(id)
}

// ValidSHA256 reports whether h is 64 lower-case hex characters.
func ValidSHA256(h string) bool {
	return sha256Re.MatchString(h)
}

// ValidCID reports whether cid matches a server-generated Content-ID value.
func ValidCID(cid string) bool {
	if cid == "" || len(cid) > 128 || HasControlOrBidi(cid, false) {
		return false
	}
	return cidRe.MatchString(cid)
}

// GenerateCID returns a server-generated random Content-ID bound to the sender
// domain (<32 random hex chars>@<domain>).
func GenerateCID(fromAddress string) (string, error) {
	at := strings.LastIndex(fromAddress, "@")
	if at < 1 || at == len(fromAddress)-1 {
		return "", fmt.Errorf("%w: sender domain", ErrInvalid)
	}
	domain := strings.ToLower(strings.TrimSpace(fromAddress[at+1:]))
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", fmt.Errorf("cid rand: %w", err)
	}
	cid := hex.EncodeToString(rnd[:]) + "@" + domain
	if !ValidCID(cid) {
		return "", fmt.Errorf("%w: cid domain", ErrInvalid)
	}
	return cid, nil
}

// HasControlOrBidi reports invalid UTF-8, control characters (other than LF/TAB
// when allowNewlineTab is true), bidi overrides/isolates, format/zero-width
// characters (Unicode Cf), or line/paragraph separators (U+2028/U+2029).
func HasControlOrBidi(s string, allowNewlineTab bool) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		switch {
		case allowNewlineTab && (r == '\n' || r == '\t'):
		case r == 0x2028 || r == 0x2029:
			return true
		case unicode.IsControl(r), unicode.Is(unicode.Cf, r):
			return true
		}
	}
	return false
}

// CheckFilename enforces basename-only, <= 100 bytes, no path traversal, no
// NUL/CR/LF/control/bidi characters, and a non-empty extension. Angle brackets,
// ampersands, and quotes are permitted here and HTML-escaped at every render
// site (Security Reviewer S-AC2).
func CheckFilename(name string) error {
	if name == "" || len(name) > MaxFilenameBytes {
		return fmt.Errorf("%w: filename length", ErrInvalid)
	}
	if HasControlOrBidi(name, false) {
		return fmt.Errorf("%w: filename characters", ErrInvalid)
	}
	if strings.TrimSpace(name) != name || strings.HasSuffix(name, ".") {
		return fmt.Errorf("%w: filename boundary", ErrInvalid)
	}
	if strings.ContainsAny(name, `/\`) || strings.Contains(name, "..") || name == "." {
		return fmt.Errorf("%w: filename path", ErrInvalid)
	}
	if strings.Contains(name, "{{") || strings.Contains(name, "}}") {
		return fmt.Errorf("%w: filename marker", ErrInvalid)
	}
	if path.Base(name) != name {
		return fmt.Errorf("%w: filename basename", ErrInvalid)
	}
	if path.Ext(name) == "" {
		return fmt.Errorf("%w: filename extension", ErrInvalid)
	}
	return nil
}

// ExtensionMIME maps an allow-listed lower-case extension to its canonical MIME.
// TODO(MS-08c): DOCX/XLSX (.docx, .xlsx) are deferred in Round 106 and refused
// with ErrPolicyBlocked until OOXML content-types + macro-free validation lands.
func ExtensionMIME(filename string) (string, error) {
	ext := strings.ToLower(path.Ext(filename))
	switch ext {
	case ".pdf":
		return "application/pdf", nil
	case ".jpg", ".jpeg":
		return "image/jpeg", nil
	case ".png":
		return "image/png", nil
	case ".gif":
		return "image/gif", nil
	case ".webp":
		return "image/webp", nil
	case ".txt":
		return "text/plain", nil
	case ".csv":
		return "text/csv", nil
	default:
		return "", fmt.Errorf("%w: extension", ErrPolicyBlocked)
	}
}

// AllowedForDisposition reports whether mime is allowed for the given
// disposition. GIF is inline-only (Architect A1, Security Reviewer S-AC8).
func AllowedForDisposition(mimeType, disposition string) bool {
	switch disposition {
	case DispositionAttachment:
		switch mimeType {
		case "application/pdf", "image/jpeg", "image/png", "image/webp", "text/plain", "text/csv":
			return true
		}
	case DispositionInline:
		switch mimeType {
		case "image/jpeg", "image/png", "image/gif", "image/webp":
			return true
		}
	}
	return false
}

// SniffBytes determines the true MIME type from the raw bytes and requires
// strict agreement with the filename extension. Declared MIME is never trusted.
func SniffBytes(filename string, data []byte) (string, error) {
	if err := CheckFilename(filename); err != nil {
		return "", err
	}
	if len(data) == 0 {
		return "", fmt.Errorf("%w: empty", ErrInvalid)
	}
	if int64(len(data)) > MaxPartBytes {
		return "", fmt.Errorf("%w: part too large", ErrInvalid)
	}
	wantMIME, err := ExtensionMIME(filename)
	if err != nil {
		return "", err
	}
	sniffed, err := sniffMagic(data, wantMIME)
	if err != nil {
		return "", err
	}
	if sniffed != wantMIME {
		return "", fmt.Errorf("%w: magic mismatch", ErrPolicyBlocked)
	}
	return sniffed, nil
}

func sniffMagic(data []byte, wantMIME string) (string, error) {
	// Refuse SVG / HTML / XML / script bytes regardless of extension or declared MIME.
	trimmed := bytes.TrimLeft(data, " \t\r\n")
	// Strip UTF-8 BOM if present before prefix inspection.
	trimmed = bytes.TrimPrefix(trimmed, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimLeft(trimmed, " \t\r\n")
	low := bytes.ToLower(trimmed[:min(len(trimmed), 64)])
	for _, bad := range [][]byte{
		[]byte("<!doctype"), []byte("<html"), []byte("<svg"), []byte("<?xml"), []byte("<script"),
	} {
		if bytes.HasPrefix(low, bad) {
			return "", fmt.Errorf("%w: active markup", ErrPolicyBlocked)
		}
	}
	// Refuse archives, executables, scripts, and Office containers (incl. DOCX/XLSX ZIP and OLE2).
	for _, bad := range [][]byte{
		{'P', 'K', 0x03, 0x04}, {'P', 'K', 0x05, 0x06}, {'P', 'K', 0x07, 0x08}, // ZIP / OOXML
		{0x7f, 'E', 'L', 'F'},         // ELF
		{'M', 'Z'},                    // PE/EXE
		{0x1f, 0x8b},                  // gzip
		{'B', 'Z', 'h'},               // bzip2
		{0xfd, '7', 'z', 'X', 'Z', 0}, // xz
		{'R', 'a', 'r', '!'},          // RAR
		{'7', 'z', 0xbc, 0xaf},        // 7z
		{'#', '!'},                    // shell/script shebang
		{0xd0, 0xcf, 0x11, 0xe0},      // OLE2 Office
		{0xca, 0xfe, 0xba, 0xbe},      // Mach-O fat / Java class
		{0xcf, 0xfa, 0xed, 0xfe},      // Mach-O 64
		{0xfe, 0xed, 0xfa, 0xce},      // Mach-O 32
	} {
		if bytes.HasPrefix(data, bad) {
			return "", fmt.Errorf("%w: disallowed container", ErrPolicyBlocked)
		}
	}

	// Binary allow-listed magic checks.
	switch {
	case bytes.HasPrefix(data, []byte("%PDF-")):
		return "application/pdf", nil
	case len(data) >= 3 && data[0] == 0xff && data[1] == 0xd8 && data[2] == 0xff:
		return "image/jpeg", nil
	case bytes.HasPrefix(data, []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}):
		return "image/png", nil
	case bytes.HasPrefix(data, []byte("GIF87a")) || bytes.HasPrefix(data, []byte("GIF89a")):
		return "image/gif", nil
	case len(data) >= 12 && bytes.Equal(data[0:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp", nil
	}

	// Text formats: valid UTF-8 with no NUL byte.
	if wantMIME == "text/plain" || wantMIME == "text/csv" {
		if !utf8.Valid(data) || bytes.IndexByte(data, 0) >= 0 {
			return "", fmt.Errorf("%w: invalid text", ErrPolicyBlocked)
		}
		return wantMIME, nil
	}
	return "", fmt.Errorf("%w: unrecognised magic", ErrPolicyBlocked)
}

// ValidatePartMeta validates a single Part's metadata without reading bytes.
// requireCID is false on client input (where any client-supplied CID is refused)
// and true on stored drafts (where every inline part must carry a server CID).
func ValidatePartMeta(p Part, requireCID bool) error {
	if !ValidStagingID(p.StagingID) {
		return fmt.Errorf("%w: staging_id", ErrPolicyBlocked)
	}
	if err := CheckFilename(p.Filename); err != nil {
		return err
	}
	if p.MIME == "" || HasControlOrBidi(p.MIME, false) {
		return fmt.Errorf("%w: mime", ErrInvalid)
	}
	if p.Disposition != DispositionAttachment && p.Disposition != DispositionInline {
		return fmt.Errorf("%w: disposition", ErrInvalid)
	}
	extMIME, err := ExtensionMIME(p.Filename)
	if err != nil {
		return err
	}
	if !AllowedForDisposition(p.MIME, p.Disposition) {
		return fmt.Errorf("%w: mime not allowed", ErrPolicyBlocked)
	}
	if p.MIME != extMIME {
		return fmt.Errorf("%w: extension mime mismatch", ErrPolicyBlocked)
	}
	if p.Size <= 0 || p.Size > MaxPartBytes {
		return fmt.Errorf("%w: size", ErrInvalid)
	}
	if !ValidSHA256(p.SHA256) {
		return fmt.Errorf("%w: sha256", ErrInvalid)
	}
	if p.Generation <= 0 {
		return fmt.Errorf("%w: generation", ErrInvalid)
	}
	switch p.Disposition {
	case DispositionAttachment:
		if p.CID != "" {
			return fmt.Errorf("%w: attachment cid", ErrInlineInvalid)
		}
	case DispositionInline:
		if !requireCID {
			if p.CID != "" {
				return fmt.Errorf("%w: client cid", ErrInlineInvalid)
			}
		} else {
			if !ValidCID(p.CID) {
				return fmt.Errorf("%w: missing or invalid cid", ErrInlineInvalid)
			}
		}
	}
	return nil
}

// InlineMarker parses a single line for an exact `{{inline:<filename>}}` marker.
// ok is true when the line is an exact marker line; malformed is true when the
// line contains `{{inline:` in a non-exact form.
func InlineMarker(line string) (name string, ok bool, malformed bool) {
	if strings.HasPrefix(line, "{{inline:") && strings.HasSuffix(line, "}}") {
		inner := line[len("{{inline:") : len(line)-len("}}")]
		if inner == "" || strings.Contains(inner, "{{") || strings.Contains(inner, "}}") {
			return "", false, true
		}
		return inner, true, false
	}
	if strings.Contains(line, "{{inline:") {
		return "", false, true
	}
	return "", false, false
}

// ValidatePartsAndMarkers checks combined part caps, per-part metadata, and the
// 1:1 binding between `{{inline:<filename>}}` lines in body and inline parts.
func ValidatePartsAndMarkers(body string, parts []Part, requireCID bool) error {
	if len(parts) > MaxParts {
		return fmt.Errorf("%w: part count", ErrInvalid)
	}
	var total int64
	inlineByName := map[string]Part{}
	seenCIDs := map[string]bool{}
	for _, p := range parts {
		if err := ValidatePartMeta(p, requireCID); err != nil {
			return err
		}
		total += p.Size
		if total > MaxTotalBytes {
			return fmt.Errorf("%w: total size", ErrInvalid)
		}
		if p.Disposition == DispositionInline {
			if _, dup := inlineByName[p.Filename]; dup {
				return fmt.Errorf("%w: duplicate inline name", ErrInlineInvalid)
			}
			inlineByName[p.Filename] = p
			if requireCID {
				if seenCIDs[p.CID] {
					return fmt.Errorf("%w: duplicate cid", ErrInlineInvalid)
				}
				seenCIDs[p.CID] = true
			}
		}
	}

	used := map[string]int{}
	for _, line := range strings.Split(body, "\n") {
		name, ok, malformed := InlineMarker(line)
		if malformed {
			return fmt.Errorf("%w: malformed marker", ErrInlineInvalid)
		}
		if !ok {
			continue
		}
		if err := CheckFilename(name); err != nil {
			return fmt.Errorf("%w: marker filename", ErrInlineInvalid)
		}
		if _, exists := inlineByName[name]; !exists {
			return fmt.Errorf("%w: unknown or non-inline marker", ErrInlineInvalid)
		}
		used[name]++
		if used[name] > 1 {
			return fmt.Errorf("%w: duplicate marker", ErrInlineInvalid)
		}
	}
	for name := range inlineByName {
		if used[name] != 1 {
			return fmt.Errorf("%w: unused inline part", ErrInlineInvalid)
		}
	}
	return nil
}

// VerifyBytes checks fetched bytes against a Part's stored size, sha256,
// sniffed MIME, and disposition. Any mismatch returns ErrAttachmentChanged.
func VerifyBytes(p Part, data []byte) error {
	if int64(len(data)) != p.Size || len(data) == 0 || int64(len(data)) > MaxPartBytes {
		return fmt.Errorf("%w: size mismatch", ErrAttachmentChanged)
	}
	sum := sha256.Sum256(data)
	if hex.EncodeToString(sum[:]) != p.SHA256 {
		return fmt.Errorf("%w: hash mismatch", ErrAttachmentChanged)
	}
	sniffed, err := SniffBytes(p.Filename, data)
	if err != nil || sniffed != p.MIME || !AllowedForDisposition(sniffed, p.Disposition) {
		return fmt.Errorf("%w: type mismatch", ErrAttachmentChanged)
	}
	return nil
}

// FetchAndVerify fetches every part through f pinned to its stored generation
// and re-verifies size, sha256, and sniffed MIME. Returns bytes keyed by
// staging_id.
func FetchAndVerify(ctx context.Context, f Fetcher, parts []Part) (map[string][]byte, error) {
	if len(parts) == 0 {
		return nil, nil
	}
	if len(parts) > MaxParts {
		return nil, fmt.Errorf("%w: part count", ErrInvalid)
	}
	if f == nil {
		return nil, fmt.Errorf("%w: fetcher not configured", ErrInvalid)
	}
	out := make(map[string][]byte, len(parts))
	var total int64
	for _, p := range parts {
		if err := ValidatePartMeta(p, true); err != nil {
			return nil, err
		}
		total += p.Size
		if total > MaxTotalBytes {
			return nil, fmt.Errorf("%w: total size", ErrInvalid)
		}
		b, err := f.Get(ctx, p.StagingID, p.Generation)
		if err != nil {
			return nil, err
		}
		if err := VerifyBytes(p, b); err != nil {
			return nil, err
		}
		out[p.StagingID] = b
	}
	return out, nil
}
