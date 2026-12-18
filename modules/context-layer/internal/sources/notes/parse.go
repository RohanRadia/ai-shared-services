package notes

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/text/unicode/norm"
	"gopkg.in/yaml.v3"
)

// FrontMatter is the YAML header of a note. Unlabelled sensitivity stays
// nil (SA-005): it is never defaulted to "normal".
type FrontMatter struct {
	ID          string         `yaml:"id"`
	Type        string         `yaml:"type"`
	Title       string         `yaml:"title"`
	Summary     string         `yaml:"summary"`
	Status      string         `yaml:"status"`
	Sensitivity *string        `yaml:"sensitivity"`
	Embed       *bool          `yaml:"embed"`
	Audience    []string       `yaml:"audience"`
	Updated     *time.Time     `yaml:"updated"`
	Provenance  Provenance     `yaml:"provenance"`
	Extra       map[string]any `yaml:",inline"`
}

// Provenance is the front-matter provenance block.
type Provenance struct {
	Agent   string `yaml:"agent"`
	Session string `yaml:"session"`
	Run     string `yaml:"run"`
	Task    string `yaml:"task"`
}

// ParsedNote is a file after front-matter extraction.
type ParsedNote struct {
	Matter FrontMatter
	Body   string
	Raw    []byte
}

// ErrPermanentParse is a YAML, encoding, or unclosed-header failure. The
// indexer must not hold the path in notes_pending (the checkpoint can advance).
var ErrPermanentParse = errors.New("notes: permanent parse failure")

// ErrUnclosedFrontMatter is a header that opens with --- but never closes.
var ErrUnclosedFrontMatter = errors.New("notes: unclosed front-matter header")

// ErrNotUTF8 is a body that is not valid UTF-8.
var ErrNotUTF8 = errors.New("notes: body is not valid UTF-8")

// ErrDuplicateFrontMatterKey is a repeated front-matter key, including a
// case-variant pair such as Sensitivity and sensitivity.
var ErrDuplicateFrontMatterKey = errors.New("notes: duplicate front-matter key")

// ErrMalformedFrontMatterFence is a first line that trims to "---" but is
// not exactly "---" (trailing spaces, tabs, or leading whitespace).
var ErrMalformedFrontMatterFence = errors.New("notes: malformed front-matter fence")

// ErrForbiddenYAMLFeature is a front-matter document that uses an anchor,
// alias, or merge key ("<<"). These are rejected before any walk that
// might follow aliases or any Decode that would expand them.
var ErrForbiddenYAMLFeature = errors.New("notes: YAML anchors, aliases, and merge keys are not allowed")

// ErrFrontMatterTooLarge is a header that exceeds the defensive size,
// depth, or node-count cap.
var ErrFrontMatterTooLarge = errors.New("notes: front matter exceeds size or depth limit")

// ErrSensitivityKeyTypo is a top-level front-matter key that looks like
// "sensitivity" but is not exactly that key after normalisation.
var ErrSensitivityKeyTypo = errors.New("notes: misspelt or look-alike sensitivity key")

// ErrYAMLSyntax is front matter that the YAML parser rejects (for example an
// unquoted ": " inside a value). Joined with ErrPermanentParse.
var ErrYAMLSyntax = errors.New("notes: front-matter YAML syntax error")

// ErrFrontMatterValue is well-formed YAML whose value does not fit the
// front-matter field type (for example an `updated:` that is not a time).
// Joined with ErrPermanentParse.
var ErrFrontMatterValue = errors.New("notes: front-matter value has the wrong type")

const (
	maxFrontMatterBytes = 16 << 10
	maxFrontMatterNodes = 1024
	maxFrontMatterDepth = 16
)

// AllowedSensitivity is the canonical allow-list stored on note_files.
// special-category is recognised so the indexer can exclude it; it is not
// stored as a present row. Unknown values are stored as NULL (SA-005),
// except a value that contains "special" after normalisation, which is
// classified as special-category (fail closed) rather than NULL.
var AllowedSensitivity = map[string]string{
	"normal":          "normal",
	"personal":        "personal",
	"financial":       "financial",
	"confidential":    "confidential",
	"thirdparty":      "third-party",
	"specialcategory": "special-category",
}

// NormaliseSensitivity applies NFKC, strips format and control (zero-width
// and invisible) characters, trims, lower-cases, and treats '-', '_', '.',
// and space as equivalent, then allow-lists the value. Empty input is nil.
// An unknown value that contains "special" after normalisation is
// classified as special-category (fail closed). Other unknown values are nil.
func NormaliseSensitivity(raw string) *string {
	key := foldSensitivityToken(raw)
	if key == "" {
		return nil
	}
	if canon, ok := AllowedSensitivity[key]; ok {
		return &canon
	}
	if strings.Contains(key, "special") || isSpecialCategoryTypo(key) {
		canon := "special-category"
		return &canon
	}
	return nil
}

var utf8BOM = []byte{0xEF, 0xBB, 0xBF}

// ParseFrontMatter splits a leading YAML document bounded by --- lines.
// A UTF-8 BOM and leading blank lines are stripped before the opening ---
// is detected. An unclosed header is a parse failure (the file is not
// indexed). A file with no header returns an empty matter and the full
// text as body. A first line that trims to "---" but is not exactly "---"
// is a permanent parse failure, not a missing header. Front-matter keys
// are matched case-insensitively; a duplicate key or case-variant pair
// is a permanent parse failure. Anchors, aliases, and merge keys are a
// permanent parse failure and are rejected by a tree walk before any
// alias is followed or the node is decoded. Sensitivity is normalised
// and allow-listed; unknown values become nil unless they contain
// "special" (fail closed).
func ParseFrontMatter(raw []byte) (ParsedNote, error) {
	p := ParsedNote{Raw: raw}
	if !utf8.Valid(raw) {
		return p, errors.Join(ErrPermanentParse, ErrNotUTF8)
	}
	s := string(bytes.TrimPrefix(raw, utf8BOM))
	s = stripLeadingBlankLines(s)
	p.Body = s
	if err := rejectMalformedOpenFence(s); err != nil {
		return p, err
	}
	if !hasOpenFence(s) {
		return p, nil
	}
	rest := s[3:]
	if strings.HasPrefix(rest, "\r\n") {
		rest = rest[2:]
	} else if strings.HasPrefix(rest, "\n") {
		rest = rest[1:]
	} else {
		// "---" at EOF or "---something" on the first line is not a header.
		return p, nil
	}
	idx, fenceLen := indexClosingFence(rest)
	if idx < 0 {
		return p, errors.Join(ErrPermanentParse, ErrUnclosedFrontMatter)
	}
	yamlText := rest[:idx]
	after := rest[idx+fenceLen:]
	after = strings.TrimPrefix(after, "\r\n")
	after = strings.TrimPrefix(after, "\n")
	if len(yamlText) > maxFrontMatterBytes {
		return p, errors.Join(ErrPermanentParse, ErrFrontMatterTooLarge)
	}
	// Unmarshal into a Node only (not a struct or map) so aliases and
	// merge keys are not expanded. Reject graph features before any
	// later walk or Decode.
	var doc yaml.Node
	if err := yaml.Unmarshal([]byte(yamlText), &doc); err != nil {
		return p, errors.Join(ErrPermanentParse, ErrYAMLSyntax, err)
	}
	if err := rejectYAMLGraphFeatures(&doc); err != nil {
		return p, err
	}
	if err := checkAndCanonicaliseYAMLKeys(&doc); err != nil {
		return p, err
	}
	var fm FrontMatter
	if err := doc.Decode(&fm); err != nil {
		return p, errors.Join(ErrPermanentParse, ErrFrontMatterValue, err)
	}
	if fm.Sensitivity != nil {
		fm.Sensitivity = NormaliseSensitivity(*fm.Sensitivity)
	}
	p.Matter = fm
	p.Body = after
	return p, nil
}

func hasOpenFence(s string) bool {
	return strings.HasPrefix(s, "---\n") || strings.HasPrefix(s, "---\r\n")
}

// rejectMalformedOpenFence fails permanently when the first non-blank line,
// after stripping Cf characters and NBSP, is "---" but is not exactly "---".
// CR-only line endings with a "---" first line are also a permanent failure
// (they would otherwise be read as "no header" and indexed unlabelled).
func rejectMalformedOpenFence(s string) error {
	if strings.Contains(s, "\r") && !strings.Contains(s, "\n") {
		line, _, _ := strings.Cut(s, "\r")
		if line == "---" || foldFenceLine(line) == "---" {
			return errors.Join(ErrPermanentParse, ErrMalformedFrontMatterFence)
		}
	}
	line := firstNonBlankLine(s)
	stripped := foldFenceLine(line)
	if stripped == "---" && line != "---" {
		return errors.Join(ErrPermanentParse, ErrMalformedFrontMatterFence)
	}
	if strings.TrimSpace(line) == "---" && line != "---" {
		return errors.Join(ErrPermanentParse, ErrMalformedFrontMatterFence)
	}
	return nil
}

// rejectYAMLGraphFeatures walks the Node tree iteratively, without
// following aliases, and fails permanently if any node has an Anchor,
// is an AliasNode, or any mapping key is the merge key "<<". A depth
// and node-count cap bounds the walk.
func rejectYAMLGraphFeatures(n *yaml.Node) error {
	if n == nil {
		return nil
	}
	type item struct {
		n     *yaml.Node
		depth int
	}
	stack := []item{{n, 0}}
	seen := 0
	for len(stack) > 0 {
		it := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		node := it.n
		if node == nil {
			continue
		}
		if it.depth > maxFrontMatterDepth {
			return errors.Join(ErrPermanentParse, ErrFrontMatterTooLarge)
		}
		seen++
		if seen > maxFrontMatterNodes {
			return errors.Join(ErrPermanentParse, ErrFrontMatterTooLarge)
		}
		if node.Anchor != "" || node.Kind == yaml.AliasNode {
			return errors.Join(ErrPermanentParse, ErrForbiddenYAMLFeature)
		}
		if node.Kind == yaml.MappingNode {
			for i := 0; i+1 < len(node.Content); i += 2 {
				key, val := node.Content[i], node.Content[i+1]
				if isYAMLMergeKey(key) {
					return errors.Join(ErrPermanentParse, ErrForbiddenYAMLFeature)
				}
				stack = append(stack, item{key, it.depth + 1}, item{val, it.depth + 1})
			}
			continue
		}
		for _, c := range node.Content {
			stack = append(stack, item{c, it.depth + 1})
		}
	}
	return nil
}

func isYAMLMergeKey(n *yaml.Node) bool {
	if n == nil {
		return false
	}
	if n.Value == "<<" {
		return true
	}
	switch n.ShortTag() {
	case "!!merge", "!merge":
		return true
	}
	return false
}

// checkAndCanonicaliseYAMLKeys lower-cases mapping keys so struct tags
// match case-insensitively, and fails permanently on a duplicate key or
// a case-variant pair (Sensitivity and sensitivity). It never follows
// aliases; an AliasNode here is a permanent failure (fail closed).
func checkAndCanonicaliseYAMLKeys(n *yaml.Node) error {
	return canonicaliseYAMLKeys(n, true)
}

func canonicaliseYAMLKeys(n *yaml.Node, top bool) error {
	if n == nil {
		return nil
	}
	switch n.Kind {
	case yaml.DocumentNode, yaml.SequenceNode:
		for _, c := range n.Content {
			if err := canonicaliseYAMLKeys(c, top && n.Kind == yaml.DocumentNode); err != nil {
				return err
			}
		}
	case yaml.AliasNode:
		return errors.Join(ErrPermanentParse, ErrForbiddenYAMLFeature)
	case yaml.MappingNode:
		seen := make(map[string]struct{})
		for i := 0; i+1 < len(n.Content); i += 2 {
			key, val := n.Content[i], n.Content[i+1]
			if key.Kind == yaml.ScalarNode {
				if top {
					folded := foldSensitivityToken(key.Value)
					if folded == "sensitivity" {
						key.Value = "sensitivity"
					} else if folded != "" && editDistance(folded, "sensitivity") <= 2 {
						return errors.Join(ErrPermanentParse, ErrSensitivityKeyTypo)
					}
				}
				normKey := strings.ToLower(key.Value)
				if key.Value == "sensitivity" {
					normKey = "sensitivity"
				}
				if _, ok := seen[normKey]; ok {
					return errors.Join(ErrPermanentParse, ErrDuplicateFrontMatterKey)
				}
				seen[normKey] = struct{}{}
				key.Value = normKey
			}
			if err := canonicaliseYAMLKeys(val, false); err != nil {
				return err
			}
		}
	}
	return nil
}

// indexClosingFence finds a --- / ---\r fence at the start of a line.
// It returns the index in rest and the length of the newline-plus-fence.
func indexClosingFence(rest string) (int, int) {
	// rest is the text after the opening fence and its trailing newline.
	// A closing fence is a line that is exactly "---" (optional CR).
	offset := 0
	for {
		line := rest[offset:]
		if strings.HasPrefix(line, "---\n") || line == "---" {
			return offset, 3
		}
		if strings.HasPrefix(line, "---\r\n") || line == "---\r" {
			return offset, 3
		}
		nl := strings.IndexByte(line, '\n')
		if nl < 0 {
			return -1, 0
		}
		offset += nl + 1
	}
}

func stripLeadingBlankLines(s string) string {
	for s != "" {
		nl := strings.IndexByte(s, '\n')
		var line string
		if nl < 0 {
			line = s
			if strings.TrimSpace(strings.TrimSuffix(line, "\r")) == "" {
				return ""
			}
			return s
		}
		line = s[:nl]
		if strings.TrimSpace(strings.TrimSuffix(line, "\r")) != "" {
			return s
		}
		s = s[nl+1:]
	}
	return s
}

// EmbedDisabled reports front matter embed: false.
func (f FrontMatter) EmbedDisabled() bool {
	return f.Embed != nil && !*f.Embed
}

// SpecialCategory reports sensitivity: special-category (any spelling
// variant that NormaliseSensitivity maps to the canonical form).
func (f FrontMatter) SpecialCategory() bool {
	return f.Sensitivity != nil && *f.Sensitivity == "special-category"
}

// ThirdParty reports sensitivity: third-party (never log this path).
func (f FrontMatter) ThirdParty() bool {
	return f.Sensitivity != nil && *f.Sensitivity == "third-party"
}

// AudienceOrDefault returns the audience list, or {"all"} when empty.
func (f FrontMatter) AudienceOrDefault() []string {
	if len(f.Audience) == 0 {
		return []string{"all"}
	}
	return f.Audience
}

// StatusOrDefault returns the note status, or "active".
func (f FrontMatter) StatusOrDefault() string {
	if f.Status == "" {
		return "active"
	}
	return f.Status
}

func ptrString(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

func foldSensitivityToken(raw string) string {
	s := norm.NFD.String(norm.NFKC.String(raw))
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Cc, r) {
			return -1
		}
		r = foldConfusable(r)
		switch {
		case r == '-' || r == '_' || r == '.' || r == '\u00a0' || unicode.IsSpace(r):
			return -1
		default:
			return unicode.ToLower(r)
		}
	}, strings.TrimSpace(s))
}

func isSpecialCategoryTypo(key string) bool {
	if key == "" {
		return false
	}
	if editDistance(key, "specialcategory") <= 3 {
		return true
	}
	if key == "special" || editDistance(key, "special") <= 2 {
		return true
	}
	return false
}

func foldConfusable(r rune) rune {
	switch r {
	case '\u0430', '\u03b1': // Cyrillic/Greek a
		return 'a'
	case '\u0435', '\u03b5':
		return 'e'
	case '\u043e', '\u03bf':
		return 'o'
	case '\u0456', '\u03b9':
		return 'i'
	case '\u0455':
		return 's'
	case '\u0441', '\u03c2', '\u03c3':
		return 'c'
	case '\u0440', '\u03c1':
		return 'p'
	case '\u0443':
		return 'y'
	case '\u0445', '\u03c7':
		return 'x'
	case '\u04bb':
		return 'h'
	case '\u04cf':
		return 'l'
	case '\u0501':
		return 'd'
	case '\u051b':
		return 'q'
	case '\u051d':
		return 'p'
	default:
		return r
	}
}

func editDistance(a, b string) int {
	ar, br := []rune(a), []rune(b)
	if len(ar) == 0 {
		return len(br)
	}
	if len(br) == 0 {
		return len(ar)
	}
	prev := make([]int, len(br)+1)
	curr := make([]int, len(br)+1)
	for j := range prev {
		prev[j] = j
	}
	for i, ca := range ar {
		curr[0] = i + 1
		for j, cb := range br {
			ins, del, sub := curr[j]+1, prev[j+1]+1, prev[j]
			if ca != cb {
				sub++
			}
			if ins < del {
				del = ins
			}
			if sub < del {
				del = sub
			}
			curr[j+1] = del
		}
		prev, curr = curr, prev
	}
	return prev[len(br)]
}

func foldFenceLine(line string) string {
	s := norm.NFKC.String(line)
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Cc, r) || r == '\u00a0' {
			return -1
		}
		return r
	}, s)
}

func firstNonBlankLine(s string) string {
	rest := s
	for rest != "" {
		line, next := cutAnyNewline(rest)
		if strings.TrimSpace(foldFenceLine(line)) != "" {
			return line
		}
		rest = next
	}
	return ""
}

func cutAnyNewline(s string) (line, rest string) {
	for i, r := range s {
		if r == '\n' {
			return s[:i], s[i+1:]
		}
		if r == '\r' {
			if i+1 < len(s) && s[i+1] == '\n' {
				return s[:i], s[i+2:]
			}
			return s[:i], s[i+1:]
		}
	}
	return s, ""
}

// FrontMatterJSON is the exact encoding the indexer stores in
// note_files.front_matter. FrontMatter has no JSON tags, so fields use their
// Go names and unknown keys sit under "Extra". Exported so tests use the same
// code path as the indexer.
func FrontMatterJSON(m FrontMatter) []byte {
	b, _ := json.Marshal(m)
	return b
}
