package imap

import (
	"fmt"
	"strings"
)

// Folder roles and log labels (MS-11b). A folder name can be personal ("Divorce
// 2026"), so no log line, error string or source_health detail carries one.
// They carry the role (inbox, sent, archive, user) and, within one pull, the
// folder's index in the list being pulled: "user#3". The index is not derived
// from the name, so it cannot be reversed; it is only stable inside one run.
// ingest_quarantine.mailbox (a database column, not a log) may keep the name.

// RoleFor classifies a folder from LIST: INBOX, the SPECIAL-USE attributes
// \Sent and \Archive, then the Sent-name fallback, else user.
func RoleFor(name string, attrs []string) string {
	switch {
	case strings.EqualFold(name, "INBOX"):
		return "inbox"
	case hasAttr(attrs, `\Sent`):
		return "sent"
	case hasAttr(attrs, `\Archive`):
		return "archive"
	}
	return RoleByName(name)
}

// RoleByName is RoleFor without attributes: the name rules only. list mode uses
// it for the configured names, and a log path with no LIST result to hand.
func RoleByName(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	switch {
	case n == "inbox":
		return "inbox"
	case isSentName(n):
		return "sent"
	case n == "archive":
		return "archive"
	}
	return "user"
}

func isSentName(lower string) bool {
	for _, s := range sentNames {
		if lower == s {
			return true
		}
	}
	return false
}

// labeler maps the folders of one pull to roles and log labels.
type labeler struct {
	role  map[string]string
	label map[string]string
}

// newLabeler builds the labels for boxes in order. roles may be nil or partial:
// a folder without an entry gets RoleByName.
func newLabeler(boxes []string, roles map[string]string) *labeler {
	l := &labeler{role: map[string]string{}, label: map[string]string{}}
	for i, b := range boxes {
		r := roles[b]
		if r == "" {
			r = RoleByName(b)
		}
		l.role[b] = r
		if r == "inbox" {
			l.label[b] = "INBOX" // a protocol constant, not a user name
		} else {
			l.label[b] = fmt.Sprintf("%s#%d", r, i)
		}
	}
	return l
}

func (l *labeler) add(box, role string) {
	if l == nil {
		return
	}
	if role == "" {
		role = RoleByName(box)
	}
	l.role[box] = role
	if role == "inbox" {
		l.label[box] = "INBOX"
		return
	}
	l.label[box] = fmt.Sprintf("%s#%d", role, len(l.label))
}

func (l *labeler) roleOf(box string) string {
	if l != nil {
		if r, ok := l.role[box]; ok {
			return r
		}
	}
	return RoleByName(box)
}

func (l *labeler) of(box string) string {
	if l != nil {
		if s, ok := l.label[box]; ok {
			return s
		}
	}
	return RoleByName(box) + "#?"
}

// scrubbedError is err with every occurrence of the folder name in its text
// replaced by the label. Servers echo names in NO responses and go-imap wraps
// them; the original error stays reachable through Unwrap.
type scrubbedError struct {
	msg string
	err error
}

func (e *scrubbedError) Error() string { return e.msg }
func (e *scrubbedError) Unwrap() error { return e.err }

// scrub returns "op label: <err text with the name removed>".
func (l *labeler) scrub(op, box string, err error) error {
	if err == nil {
		return nil
	}
	text := err.Error()
	if box != "" {
		text = strings.ReplaceAll(text, box, l.of(box))
	}
	return &scrubbedError{msg: op + " " + l.of(box) + ": " + text, err: err}
}
