package maildispatch

import (
	"regexp"
	"strings"
)

var (
	reFailURL  = regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s]+`)
	reFailUUID = regexp.MustCompile(`(?i)\b[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}\b`)
	reFailHex  = regexp.MustCompile(`\b[0-9a-f]{32,}\b`)
	reFailIPv4 = regexp.MustCompile(`\b\d{1,3}(?:\.\d{1,3}){3}(?::\d+)?\b`)
)

// scrubFailCause returns a single-line diagnostic for fail() logs: no
// addresses, subjects, bodies, filenames, CIDs, staging IDs, bucket names,
// URLs, tokens, or credentials. The result is at most 200 bytes.
func scrubFailCause(err error) string {
	if err == nil {
		return ""
	}
	s := ScrubSentCopyErr(err)
	s = reFailURL.ReplaceAllString(s, "url")
	s = reFailUUID.ReplaceAllString(s, "id")
	s = reFailHex.ReplaceAllString(s, "hex")
	s = reFailIPv4.ReplaceAllString(s, "ip")
	s = reMultiSpace.ReplaceAllString(s, " ")
	s = strings.TrimSpace(s)
	if len(s) > 200 {
		s = s[:200]
	}
	return s
}
