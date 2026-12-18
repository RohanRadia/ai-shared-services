package notes

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// notes_parse_failed logs errKind(cause) only (indexer.go failPermanent).
// A permanent parse failure must map to a fixed category, never the error
// text, the path or a front-matter value.
func TestErrKindParseCategoriesLeakNothing(t *testing.T) {
	const marker = "SECRETMARKER-7f3a"
	path := "50-people/" + marker + ".md"
	cases := []struct {
		name, raw, want string
	}{
		{"yaml_syntax", "---\ntitle: VL-07: " + marker + ": x\n---\nbody\n", "yaml_syntax"},
		{"invalid_time", "---\ntitle: ok\nupdated: " + marker + "\n---\nbody\n", "invalid_time"},
		{"invalid_time_placeholder", "---\nupdated: YYYY-MM-DD\n---\n", "invalid_time"},
		{"unclosed", "---\ntitle: " + marker + "\nbody without fence\n", "unclosed_front_matter"},
		{"not_utf8", "---\ntitle: x\n---\n" + marker + "\xff\xfe\n", "not_utf8"},
		{"forbidden_yaml", "---\na: &x " + marker + "\nb: *x\n---\n", "forbidden_yaml_feature"},
		{"duplicate_key", "---\ntitle: " + marker + "\ntitle: y\n---\n", "duplicate_key"},
		{"invalid_value", "---\naudience: {k: " + marker + "}\n---\n", "invalid_value"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := ParseFrontMatter([]byte(c.raw))
			if !errors.Is(err, ErrPermanentParse) {
				t.Fatalf("want a permanent parse failure, got %v", err)
			}
			// Wrap as the indexer may, with the path in the text.
			wrapped := fmt.Errorf("index %s: %w", path, err)
			for _, e := range []error{err, wrapped, errors.Join(err, errors.New(path))} {
				got := errKind(e)
				if got != c.want {
					t.Errorf("errKind = %q, want %q", got, c.want)
				}
				if !slices.Contains(ParseKinds, got) {
					t.Errorf("errKind %q is not in the fixed ParseKinds list", got)
				}
				if strings.Contains(got, marker) || strings.Contains(got, "/") || strings.Contains(got, "*") || strings.Contains(got, ":") {
					t.Errorf("errKind leaked text or a type name: %q", got)
				}
			}
		})
	}
	if got := errKind(errors.Join(ErrPermanentParse, errors.New(marker))); got != "parse_other" {
		t.Errorf("unknown permanent cause = %q, want parse_other", got)
	}
}
