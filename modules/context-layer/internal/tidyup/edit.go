package tidyup

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/example-org/ai-context-layer/internal/sources/notes"
)

// ArchiveKeys are the only front-matter keys tidy-up may write, in order.
var ArchiveKeys = []string{"status", "superseded_by", "superseded_at", "valid_to", "archived_reason", "reconciled_by"}

// Archived reasons are fixed codes; no model text is ever written.
const (
	ReasonSuperseded = "superseded"
	ReasonDuplicate  = "duplicate"
)

var (
	noteIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,159}$`)
	dateRe   = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
	uuidRe   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// ErrEdit is any refusal to edit a note's front matter.
var ErrEdit = errors.New("tidyup: front-matter edit refused")

// Archive is the validated set of values written into the old note.
type Archive struct {
	SupersededBy string // new note id
	SupersededAt string // YYYY-MM-DD (UK)
	ValidTo      string // YYYY-MM-DD
	Reason       string // superseded | duplicate
	RunID        string // uuid
}

func (a Archive) validate() error {
	switch {
	case !noteIDRe.MatchString(a.SupersededBy):
		return fmt.Errorf("%w: superseded_by", ErrEdit)
	case !validDate(a.SupersededAt), !validDate(a.ValidTo):
		return fmt.Errorf("%w: date", ErrEdit)
	case a.Reason != ReasonSuperseded && a.Reason != ReasonDuplicate:
		return fmt.Errorf("%w: reason", ErrEdit)
	case !uuidRe.MatchString(a.RunID):
		return fmt.Errorf("%w: run id", ErrEdit)
	}
	return nil
}

func validDate(s string) bool {
	if !dateRe.MatchString(s) {
		return false
	}
	_, err := time.Parse("2006-01-02", s)
	return err == nil
}

func (a Archive) values() map[string]string {
	return map[string]string{
		"status":          "archived",
		"superseded_by":   a.SupersededBy,
		"superseded_at":   a.SupersededAt,
		"valid_to":        a.ValidTo,
		"archived_reason": a.Reason,
		"reconciled_by":   "tidy-up@" + a.RunID,
	}
}

// ApplyArchive rewrites only the ArchiveKeys lines of a note's front matter
// and returns the new bytes. The body bytes are unchanged (asserted), and
// a re-parse must show that no other key changed. Anything it cannot edit
// line by line with certainty (CRLF, BOM, a multi-line or flow value for
// one of these keys, a case-variant key) is refused.
func ApplyArchive(raw []byte, a Archive) ([]byte, error) {
	if err := a.validate(); err != nil {
		return nil, err
	}
	if bytes.Contains(raw, []byte("\r")) || bytes.HasPrefix(raw, []byte("\xef\xbb\xbf")) || !bytes.HasPrefix(raw, []byte("---\n")) {
		return nil, fmt.Errorf("%w: unsupported header format", ErrEdit)
	}
	rest := raw[4:]
	end := -1
	off := 0
	for off <= len(rest) {
		nl := bytes.IndexByte(rest[off:], '\n')
		var line []byte
		if nl < 0 {
			line = rest[off:]
		} else {
			line = rest[off : off+nl]
		}
		if string(line) == "---" {
			end = off
			break
		}
		if nl < 0 {
			break
		}
		off += nl + 1
	}
	if end < 0 {
		return nil, fmt.Errorf("%w: no closing fence", ErrEdit)
	}
	header := string(rest[:end])
	body := rest[end:] // starts at the closing "---"
	lines := strings.Split(strings.TrimSuffix(header, "\n"), "\n")
	if header == "" {
		lines = nil
	}
	vals := a.values()
	for _, key := range ArchiveKeys {
		idx := -1
		for i, l := range lines {
			k, ok := topKey(l)
			if !ok || !strings.EqualFold(k, key) {
				continue
			}
			if k != key || idx >= 0 {
				return nil, fmt.Errorf("%w: key %s repeated or case variant", ErrEdit, key)
			}
			idx = i
		}
		newLine := key + ": " + vals[key]
		if idx < 0 {
			lines = append(lines, newLine)
			continue
		}
		v := strings.TrimSpace(lines[idx][len(key)+1:])
		if multiLine(v) || (idx+1 < len(lines) && continuation(lines[idx+1])) {
			return nil, fmt.Errorf("%w: multi-line value for %s", ErrEdit, key)
		}
		lines[idx] = newLine
	}
	var out bytes.Buffer
	out.WriteString("---\n")
	for _, l := range lines {
		out.WriteString(l)
		out.WriteByte('\n')
	}
	out.Write(body)
	res := out.Bytes()
	if err := verifyEdit(raw, res, a); err != nil {
		return nil, err
	}
	return res, nil
}

// topKey returns the key of a top-level "key: value" line.
func topKey(l string) (string, bool) {
	if l == "" || l[0] == ' ' || l[0] == '\t' || l[0] == '#' || l[0] == '-' {
		return "", false
	}
	i := strings.IndexByte(l, ':')
	if i <= 0 {
		return "", false
	}
	return strings.TrimSpace(l[:i]), true
}

func multiLine(v string) bool {
	if v == "" || strings.HasPrefix(v, "|") || strings.HasPrefix(v, ">") ||
		strings.HasPrefix(v, "&") || strings.HasPrefix(v, "*") || strings.HasPrefix(v, "!") {
		return true
	}
	if strings.HasPrefix(v, "[") && !strings.Contains(v, "]") || strings.HasPrefix(v, "{") && !strings.Contains(v, "}") {
		return true
	}
	if (strings.HasPrefix(v, `"`) && (len(v) < 2 || !strings.HasSuffix(v, `"`))) ||
		(strings.HasPrefix(v, "'") && (len(v) < 2 || !strings.HasSuffix(v, "'"))) {
		return true
	}
	return false
}

func continuation(next string) bool {
	return next != "" && (next[0] == ' ' || next[0] == '\t' || strings.HasPrefix(next, "- "))
}

// verifyEdit re-parses both versions: the body is byte-identical, every key
// outside ArchiveKeys is unchanged, and the archive keys hold exactly the
// validated values.
func verifyEdit(before, after []byte, a Archive) error {
	pb, err := notes.ParseFrontMatter(before)
	if err != nil {
		return fmt.Errorf("%w: original does not parse", ErrEdit)
	}
	pa, err := notes.ParseFrontMatter(after)
	if err != nil {
		return fmt.Errorf("%w: result does not parse", ErrEdit)
	}
	if pb.Body != pa.Body || !bytes.HasSuffix(after, []byte(pb.Body)) {
		return fmt.Errorf("%w: body changed", ErrEdit)
	}
	mb, err := headerMap(before)
	if err != nil {
		return err
	}
	ma, err := headerMap(after)
	if err != nil {
		return err
	}
	vals := a.values()
	for _, k := range ArchiveKeys {
		got, ok := ma[k]
		if !ok || fmt.Sprint(normaliseScalar(got)) != vals[k] {
			return fmt.Errorf("%w: %s not written as expected", ErrEdit, k)
		}
		delete(ma, k)
		delete(mb, k)
	}
	if !reflect.DeepEqual(mb, ma) {
		return fmt.Errorf("%w: another key changed", ErrEdit)
	}
	if pa.Matter.ID != pb.Matter.ID || pa.Matter.StatusOrDefault() != "archived" {
		return fmt.Errorf("%w: id or status mismatch", ErrEdit)
	}
	return nil
}

func normaliseScalar(v any) any {
	if t, ok := v.(time.Time); ok {
		return t.UTC().Format("2006-01-02")
	}
	return v
}

func headerMap(raw []byte) (map[string]any, error) {
	s := string(raw)
	if !strings.HasPrefix(s, "---\n") {
		return nil, fmt.Errorf("%w: header", ErrEdit)
	}
	rest := s[4:]
	i := strings.Index(rest, "\n---\n")
	j := strings.Index(rest, "\n---")
	switch {
	case strings.HasPrefix(rest, "---\n") || rest == "---":
		return map[string]any{}, nil
	case i >= 0:
		rest = rest[:i]
	case j >= 0 && j+4 == len(rest):
		rest = rest[:j]
	default:
		return nil, fmt.Errorf("%w: header", ErrEdit)
	}
	m := map[string]any{}
	if err := yaml.Unmarshal([]byte(rest), &m); err != nil {
		return nil, fmt.Errorf("%w: header yaml", ErrEdit)
	}
	return m, nil
}
