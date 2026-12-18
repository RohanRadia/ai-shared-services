package imap

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	goimap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

// This file is the dispatcher's read-only view of the same IMAP account (MS-03):
// find the Sent folder, look for a message by Message-ID and summarise the Sent
// folder for the one-off backfill. The one write, APPEND, is in the separate
// package sentcopy (MS-11). All of it goes through Source.Open, so the login
// breaker and the credential refresh are the ones the puller uses.

// Open dials, secures and logs in, exactly as a pull does. Close with Logout.
func (s *Source) Open(ctx context.Context) (*client.Client, error) { return s.connect(ctx) }

// SentMarker is the list-mode marker token meaning "also read the server's
// \Sent special-use folder" (BUI-31 / Security Reviewer 31-r0 AC 1). It is never passed
// as a literal mailbox name to SELECT or EXAMINE.
const SentMarker = "Sent"

// Sent sync degraded reason codes recorded in checkpoints.cursor (sent_sync)
// and source_health.degraded_detail.
const (
	SentReasonNotFound   = "sent_not_found"
	SentReasonAmbiguous  = "sent_ambiguous"
	SentReasonPullFailed = "sent_pull_failed"
	SentReasonDisabled   = "sent_disabled"
)

// resolveSentByFlag resolves the Sent mailbox ONLY as the single selectable
// mailbox flagged \Sent in a plain LIST "" "*" (BUI-31 / Security Reviewer 31-r0 AC 1).
// It never falls back to folder names: zero matches return SentReasonNotFound
// and multiple matches return SentReasonAmbiguous.
func resolveSentByFlag(c *client.Client) (resolved, reason string, err error) {
	boxes, err := listMailboxes(c, "", "*")
	if err != nil {
		return "", SentReasonPullFailed, fmt.Errorf("list: %w", err)
	}
	seen := map[string]bool{}
	var matches []string
	for _, mi := range boxes {
		if mi == nil || mi.Name == "" {
			continue
		}
		var noselect, isSent bool
		for _, a := range mi.Attributes {
			if strings.EqualFold(a, `\Noselect`) || strings.EqualFold(a, `\NonExistent`) {
				noselect = true
			}
			if strings.EqualFold(a, `\Sent`) {
				isSent = true
			}
		}
		if noselect || !isSent || seen[mi.Name] {
			continue
		}
		seen[mi.Name] = true
		matches = append(matches, mi.Name)
	}
	switch len(matches) {
	case 0:
		return "", SentReasonNotFound, nil
	case 1:
		return matches[0], "", nil
	default:
		return "", SentReasonAmbiguous, nil
	}
}

// SentFolderFallback is the iCloud name of the Sent folder, used when the server
// does not flag one with \Sent.
const SentFolderFallback = "Sent Messages"

// sentNames are the folder names recognised as Sent when no \Sent flag is given.
var sentNames = []string{"sent messages", "sent", "sent items", "sent mail"}

// mailboxExists reports whether LIST knows the folder.
func mailboxExists(c *client.Client, name string) (bool, error) {
	boxes, err := listMailboxes(c, "", name)
	if err != nil {
		return false, err
	}
	for _, mi := range boxes {
		if strings.EqualFold(mi.Name, name) {
			return true, nil
		}
	}
	return false, nil
}

// SentMailbox returns the Sent folder: the one the server flags \Sent (RFC 6154),
// else the first of the usual names that exists (fallback first), else an error.
// Always issues a plain RFC 3501 `LIST "" "*"` (never LIST-EXTENDED / RETURN).
// A mailbox whose name is not valid modified UTF-7 is skipped or kept raw so
// it cannot fail the whole LIST (see listMailboxes).
func SentMailbox(c *client.Client, fallback string) (string, error) {
	boxes, err := listMailboxes(c, "", "*")
	if err != nil {
		return "", fmt.Errorf("list: %w", err)
	}
	var names []string
	flagged := ""
	for _, mi := range boxes {
		var noselect, isSent bool
		for _, a := range mi.Attributes {
			if strings.EqualFold(a, `\Noselect`) || strings.EqualFold(a, `\NonExistent`) {
				noselect = true
			}
			if strings.EqualFold(a, `\Sent`) {
				isSent = true
			}
		}
		if noselect {
			continue
		}
		names = append(names, mi.Name)
		if isSent && flagged == "" {
			flagged = mi.Name
		}
	}
	if flagged != "" {
		return flagged, nil
	}

	candidates := sentNames
	if fb := strings.ToLower(strings.TrimSpace(fallback)); fb != "" {
		candidates = append([]string{fb}, sentNames...)
	}
	for _, want := range candidates {
		for _, n := range names {
			if strings.ToLower(n) == want {
				return n, nil
			}
		}
	}
	return "", errors.New("no Sent folder found")
}

// HasMessageID reports whether the folder holds a message with this Message-ID
// (UID SEARCH HEADER Message-ID). The folder is opened read-only.
func HasMessageID(c *client.Client, mailbox, messageID string) (bool, error) {
	if _, err := c.Select(mailbox, true); err != nil {
		return false, fmt.Errorf("select: %w", err)
	}
	crit := goimap.NewSearchCriteria()
	crit.Header.Add("Message-ID", messageID)
	uids, err := c.UidSearch(crit)
	if err != nil {
		return false, fmt.Errorf("search: %w", err)
	}
	return len(uids) > 0, nil
}

// SentSummary is the count and date range of a folder, nothing else: the
// figures for the Sent-folder backfill note (no subjects, no addresses).
type SentSummary struct {
	Mailbox string
	Count   uint32
	Oldest  time.Time
	Newest  time.Time
}

// SummarizeMailbox reads the message count and the INTERNALDATE of the first
// and the last message. It fetches no body and no header.
func SummarizeMailbox(c *client.Client, mailbox string) (SentSummary, error) {
	st, err := c.Select(mailbox, true)
	if err != nil {
		return SentSummary{}, fmt.Errorf("select: %w", err)
	}
	out := SentSummary{Mailbox: mailbox, Count: st.Messages}
	if st.Messages == 0 {
		return out, nil
	}
	date := func(seq uint32) (time.Time, error) {
		set := new(goimap.SeqSet)
		set.AddNum(seq)
		ch := make(chan *goimap.Message, 1)
		done := make(chan error, 1)
		go func() { done <- c.Fetch(set, []goimap.FetchItem{goimap.FetchInternalDate}, ch) }()
		var t time.Time
		for m := range ch {
			t = m.InternalDate
		}
		return t, <-done
	}
	if out.Oldest, err = date(1); err != nil {
		return out, fmt.Errorf("fetch: %w", err)
	}
	if out.Newest, err = date(st.Messages); err != nil {
		return out, fmt.Errorf("fetch: %w", err)
	}
	return out, nil
}
