package worker

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// IMAP mailbox pin (SA-RPT-35 C-1 / SA-RPT-36 (c), widened in BUI-31 /
// Security Reviewer 31-r0). The worker reads the VM metadata attribute
// context-imap-mailboxes (Terraform var.imap_mailboxes, validated to exactly
// "INBOX" or "INBOX,Sent") once at process start, like context-notes-enabled.
// It is never set in context-worker.service or startup.sh.tftpl: both render
// into metadata_startup_script, which is ForceNew and would replace the VM.
const (
	IMAPMailboxesMetadataKey = "context-imap-mailboxes"
	IMAPMailboxesMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/" + IMAPMailboxesMetadataKey

	// IMAPMailboxesEnv is read for local and dev runs. The gate accepts
	// exactly "INBOX" or "INBOX,Sent" (after trim, exact case); any other
	// value is rejected and fails closed to INBOX. "Sent" is a marker for the
	// server's \Sent special-use folder, never a literal folder name to SELECT.
	IMAPMailboxesEnv = "IMAP_MAILBOXES"

	// IMAPMailboxesFallback is the fail-closed value: INBOX only.
	IMAPMailboxesFallback = "INBOX"

	// IMAPMailboxesInboxSent is the BUI-31 allow-listed value enabling the
	// bounded iCloud Sent folder alongside INBOX.
	IMAPMailboxesInboxSent = "INBOX,Sent"
)

// parseIMAPMailboxes accepts only the two exact values ("INBOX" or "INBOX,Sent")
// after outer trim. Exact case, no extra whitespace, no other lists.
func parseIMAPMailboxes(raw string) ([]string, bool) {
	switch strings.TrimSpace(raw) {
	case IMAPMailboxesFallback:
		return []string{IMAPMailboxesFallback}, true
	case IMAPMailboxesInboxSent:
		return []string{IMAPMailboxesFallback, "Sent"}, true
	default:
		return nil, false
	}
}

// IMAPMailboxesGate resolves the mailbox list. Zero fields take production
// values, so tests inject Getenv, Client and URL.
type IMAPMailboxesGate struct {
	Getenv  func(string) string
	Client  *http.Client
	URL     string
	Timeout time.Duration
}

// Mailboxes returns the mailbox tokens to read. After trim, the gate accepts
// exactly "INBOX" or "INBOX,Sent". In order:
//
//  1. IMAP_MAILBOXES set (non-empty after trim): "INBOX" or "INBOX,Sent" is
//     used; anything else (Archive, another list, spaces around the comma, or
//     a different case) is rejected, fails closed to INBOX, and does not fall
//     through to metadata.
//  2. On the VM (see useMetadata): the metadata attribute, if it is exactly
//     "INBOX" or "INBOX,Sent" after trim.
//  3. Otherwise (key missing, metadata unavailable, empty value, rejected
//     value, or not on the VM): INBOX only.
//
// Folder names are never logged, only where the value came from and the count.
// A rejected value logs a names-free warning (imap_mailboxes_rejected).
func (g IMAPMailboxesGate) Mailboxes(ctx context.Context) []string {
	getenv := g.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.TrimSpace(getenv(IMAPMailboxesEnv)); v != "" {
		if boxes, ok := parseIMAPMailboxes(v); ok {
			slog.Info("imap_mailboxes", "from", "env", "count", len(boxes))
			return boxes
		}
		slog.Warn("imap_mailboxes_rejected", "from", "env")
		slog.Info("imap_mailboxes", "from", "default", "count", 1)
		return []string{IMAPMailboxesFallback}
	}
	if useMetadata(getenv) {
		url := g.URL
		if url == "" {
			url = IMAPMailboxesMetadataURL
		}
		val, answered := readAttribute(ctx, g.Client, url, g.Timeout)
		if !answered {
			slog.Warn("imap_mailboxes_metadata_unavailable")
		} else if boxes, ok := parseIMAPMailboxes(val); ok {
			slog.Info("imap_mailboxes", "from", "metadata", "count", len(boxes))
			return boxes
		} else {
			slog.Warn("imap_mailboxes_rejected", "from", "metadata")
		}
	}
	slog.Info("imap_mailboxes", "from", "default", "count", 1)
	return []string{IMAPMailboxesFallback}
}
