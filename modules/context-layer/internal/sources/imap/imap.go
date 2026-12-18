// Package imap pulls iCloud Mail (or any IMAP server) into the landing table.
//
// The checkpoint for each mailbox is UIDVALIDITY + the last UID landed + the
// server's HIGHESTMODSEQ when the server returns one. New mail is found with
// UID SEARCH of (last+1):*, then fetched in batches with BODY.PEEK[]. iCloud
// answers RFC822 FETCH with an empty literal, and its UIDs are sparse, so a
// fixed window such as 1:200 can be empty while later UIDs still exist.
// A UID that SEARCH still lists and FETCH does not return is counted on the
// checkpoint. A confirmation counts only when poisonMinGap has passed since the
// last one. Until poisonFetchLimit confirmations span at least poisonMinSpan
// the pull fails and the cursor stays put. After that the UID is marked skipped,
// the cursor may pass it, and source_health goes degraded (UIDs only) until the
// skipped UID has an acknowledged ingest_quarantine row (and any other
// unacknowledged quarantine rows are acknowledged). A later successful pull
// then clears degraded_detail. --reset-checkpoint is not the acknowledgement
// path and is not used for historical skips. Any other fetch or parse error
// fails without skipping.
// Each emitted item carries the cursor of the UID just handed over. The runner
// saves that cursor only after the raw row is durable. Re-landing the same
// message is a no-op.
package imap

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	goimap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	_ "github.com/emersion/go-message/charset"
	"github.com/emersion/go-message/mail"

	"github.com/example-org/ai-context-layer/internal/config"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
)

const statusHighestModSeq goimap.StatusItem = "HIGHESTMODSEQ"

const maxBodyBytes = 200_000

// A UID that SEARCH lists and FETCH does not return is skipped only after
// poisonFetchLimit confirmations that are each at least poisonMinGap apart and
// whose first and last are at least poisonMinSpan apart. A transient iCloud
// fault that clears within a day never loses mail.
const (
	poisonFetchLimit = 3
	poisonMinGap     = 10 * time.Minute
	poisonMinSpan    = 60 * time.Minute
)

// Cursor is the persisted resume point.
type Cursor struct {
	Mailboxes map[string]MailboxCursor `json:"mailboxes"`
	// SentSync records the BUI-31 Sent folder sync state inside the email
	// checkpoint JSON. Nil on pre-BUI-31 checkpoints and INBOX-only runs.
	SentSync *SentSyncState `json:"sent_sync,omitempty"`
}

// SentSyncState records the state of the bounded Sent folder sync (BUI-31 /
// Security Reviewer 31-r0 AC 2).
type SentSyncState struct {
	Enabled  bool      `json:"enabled"`
	Status   string    `json:"status,omitempty"`
	Reason   string    `json:"reason,omitempty"`
	LastOKAt time.Time `json:"last_ok_at,omitzero"`
	Since    time.Time `json:"since,omitzero"`
}

// MailboxCursor is the resume point for one folder.
type MailboxCursor struct {
	UIDValidity uint32 `json:"uid_validity"`
	// UID is the contiguous cursor: every UID at or below it is landed,
	// quarantined, skipped or gone, except none that is still pending.
	UID uint32 `json:"uid"`
	// Frontier is the highest UID this mailbox generation has scanned. It is
	// at or above UID. The next SEARCH lists mail after Frontier, plus a retry
	// of the pending (deferred, not yet skipped) UIDs in Poison.
	Frontier uint32      `json:"frontier,omitempty"`
	ModSeq   uint64      `json:"modseq,omitempty"`
	Poison   []PoisonUID `json:"poison,omitempty"`
}

// PoisonUID is a UID that SEARCH keeps returning and FETCH never delivers.
// Attempts is the number of time-separated confirmations. FirstSeen and
// LastSeen bound them. Skipped is set when the cursor was allowed past the UID.
// Logged as the UID and the count only.
type PoisonUID struct {
	UID       uint32    `json:"uid"`
	Attempts  int       `json:"attempts"`
	FirstSeen time.Time `json:"first_seen,omitzero"`
	LastSeen  time.Time `json:"last_seen,omitzero"`
	Skipped   bool      `json:"skipped,omitempty"`
}

// Source is an IMAP puller.
type Source struct {
	Host      string
	Port      int
	TLS       bool
	Username  string
	Password  string
	Mailboxes []string
	Batch     uint32
	// SentSinceDays bounds any from-start scan of the Sent folder (first sync,
	// UIDVALIDITY change, or Rescan) to messages on or after now - N days
	// (1..45, default 45).
	SentSinceDays int
	// FolderMode is "list" (the default and today's behaviour: Mailboxes) or
	// "discover" (MS-11: the allowlist computed from LIST; Mailboxes is ignored).
	FolderMode string
	// FolderCap is the most messages one pull reads from one folder. 0 means
	// unlimited in list mode and config.DefaultDiscoverFolderCap in discover mode.
	// The cursor is saved after every message, so the next pull resumes.
	FolderCap int
	// Rescan treats every stored UID as 0 and reads the mailbox again.
	// UIDVALIDITY is kept. Upserts make the repeat a no-op for mail already landed.
	// Rescan applies to the first Pull only, so --loop does not rescan each interval.
	Rescan bool
	Dial   func(ctx context.Context) (*client.Client, error)
	// AllowPlaintext skips the encryption check on the built-in dialer. Only
	// the compose fixture sets it (IMAP_ALLOW_PLAINTEXT); a Dial hook skips
	// the check on its own.
	AllowPlaintext bool
	// Credentials, when set, supplies the login before every connection (the
	// worker reads Secret Manager). RefreshCredentials is called first once a
	// login has been rejected, so a rotated app password is picked up.
	Credentials        func(ctx context.Context) (user, pass string, err error)
	RefreshCredentials func(ctx context.Context)
	// TLSConfig replaces the default TLS settings (tests trust a local CA).
	TLSConfig *tls.Config
	// Now is the clock for poison confirmations. Nil means time.Now.
	Now func() time.Time
	// LoadAcknowledged, when set, returns acknowledged ingest_quarantine
	// rows so skippedDetail can ignore reviewed UIDs. The checkpoint
	// poison list is not pruned. A nil or failed lookup treats every
	// skipped UID as unacknowledged.
	LoadAcknowledged func(ctx context.Context) (AckSet, error)
	// Sync, when set, reflects iCloud moves and deletes in email_locations
	// (MS-11c, sync.go). Nil is the default: IMAP_MAILBOX_SYNC_ENABLED is off and
	// the puller issues no extra command and marks nothing.
	Sync MailboxSync

	breaker    loginBreaker
	shared     *loginBreaker // set by ShareBreaker
	authFailed bool

	pendingCount    int
	oldestPending   *time.Time
	deferredThisRun int

	sentHealth    ingest.SentSyncStatus
	sentHealthSet bool
}

func (s *Source) sentSinceDays() int {
	if s.SentSinceDays >= config.MinIMAPSentSinceDays && s.SentSinceDays <= config.MaxIMAPSentSinceDays {
		return s.SentSinceDays
	}
	return config.DefaultIMAPSentSinceDays
}

func (s *Source) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// FromConfig builds a source from process configuration.
func FromConfig(cfg config.Config) *Source {
	return &Source{
		Host:          cfg.IMAPHost,
		Port:          cfg.IMAPPort,
		TLS:           cfg.IMAPTLS,
		Username:      cfg.IMAPUsername,
		Password:      cfg.IMAPPassword,
		Mailboxes:     cfg.IMAPMailboxes,
		Batch:         cfg.IMAPBatch,
		SentSinceDays: cfg.IMAPSentSinceDays,

		FolderMode: cfg.IMAPFolderMode,
		FolderCap:  cfg.IMAPFolderMessageCap,

		AllowPlaintext: cfg.IMAPAllowPlaintext,
	}
}

// Name implements ingest.Puller.
func (s *Source) Name() string { return "email" }

// PendingHealth implements ingest.PendingReporter. It is the snapshot from
// the last Pull: outstanding pending UIDs, the oldest first_seen, and how
// many UIDs were deferred or re-confirmed in that pull.
func (s *Source) PendingHealth() (count int, oldest *time.Time, deferredThisRun int) {
	return s.pendingCount, s.oldestPending, s.deferredThisRun
}

// SentSyncHealth implements ingest.SentSyncReporter. It reports the BUI-31 Sent
// sync state from the last Pull so the runner can mirror it into source_health
// (source = 'email_sent') for context_mcp, which has no grant on checkpoints.
func (s *Source) SentSyncHealth() (ingest.SentSyncStatus, bool) {
	return s.sentHealth, s.sentHealthSet
}

// Pull implements ingest.Puller.
func (s *Source) Pull(ctx context.Context, raw json.RawMessage, emit func(context.Context, ingest.Item) error) (json.RawMessage, error) {
	if !configured(s.Username, s.Password) {
		return raw, fmt.Errorf("%w: set IMAP_USERNAME and IMAP_PASSWORD (an Apple app-specific password for iCloud)", ingest.ErrNotConfigured)
	}
	var cur Cursor
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &cur); err != nil {
			return nil, fmt.Errorf("decode email checkpoint: %w", err)
		}
	}
	if cur.Mailboxes == nil {
		cur.Mailboxes = map[string]MailboxCursor{}
	}
	migratePoison(&cur)
	pullStart := s.now()
	defer func() {
		s.Rescan = false
		s.pendingCount, s.oldestPending, s.deferredThisRun = pendingSummary(cur, pullStart)
		var acked AckSet
		if s.LoadAcknowledged != nil {
			loaded, err := s.LoadAcknowledged(ctx)
			if err != nil {
				slog.Warn("imap acknowledged quarantine lookup failed; treating skipped UIDs as unacknowledged", "err", err)
			} else {
				acked = loaded
			}
		}
		if detail := skippedDetail(cur, acked); detail != "" {
			ingest.Degrade(ctx, detail)
		}
	}()
	c, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = c.Logout() }()

	s.sentHealth = ingest.SentSyncStatus{}
	s.sentHealthSet = false
	boxes := s.Mailboxes
	if len(boxes) == 0 {
		boxes = []string{"INBOX"}
	}
	discovered := s.FolderMode == config.FolderModeDiscover
	var roles map[string]string
	var wantSent bool
	if discovered {
		all, err := ListFolders(c)
		if err != nil {
			return nil, err
		}
		set := ComputeAllowlist(all)
		if len(set.Folders) == 0 {
			return nil, errors.New("imap discover: no ingestible folder")
		}
		// Count and roles only: folder names can be personal.
		slog.Info("imap discover", "folders", len(set.Folders), "excluded", set.Excluded,
			"inbox", set.Roles["inbox"], "sent", set.Roles["sent"], "archive", set.Roles["archive"], "user", set.Roles["user"])
		boxes = set.Folders
		roles = set.RoleOf
	} else {
		filtered := make([]string, 0, len(boxes))
		for _, b := range boxes {
			if b == SentMarker {
				wantSent = true
				continue
			}
			filtered = append(filtered, b)
		}
		boxes = filtered
	}
	lb := newLabeler(boxes, roles)
	var snaps map[string]folderSnap
	if s.Sync != nil {
		snaps = map[string]folderSnap{}
	}
	batch := s.Batch
	if batch == 0 {
		batch = 200
	}
	for _, box := range boxes {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		// A configured folder other than INBOX that the server does not have (a
		// Sent folder under another name) must not stop INBOX mail: it is
		// reported as degraded and skipped (MS-03, D8).
		if !discovered && !strings.EqualFold(box, "INBOX") {
			if ok, err := mailboxExists(c, box); err != nil {
				return nil, lb.scrub("list", box, err)
			} else if !ok {
				slog.Warn("imap mailbox not found; skipped", "folder", lb.of(box))
				ingest.Degrade(ctx, "mailbox not found: "+lb.of(box))
				continue
			}
		}
		if err := s.pullMailbox(ctx, c, box, lb, &cur, batch, emit, snaps, pullMailboxOpts{}); err != nil {
			return nil, err
		}
	}
	if !discovered {
		if wantSent {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if resolvedBox := s.pullSentMarker(ctx, c, lb, &cur, batch, emit, snaps); resolvedBox != "" {
				boxes = append(boxes, resolvedBox)
			} else if err := ctx.Err(); err != nil {
				return nil, err
			}
		} else if cur.SentSync != nil && cur.SentSync.Enabled {
			cur.SentSync.Enabled = false
			cur.SentSync.Status = ""
			cur.SentSync.Reason = SentReasonDisabled
			s.sentHealth = ingest.SentSyncStatus{Enabled: false, Status: "disabled", Reason: SentReasonDisabled}
			s.sentHealthSet = true
		}
	}
	if s.Sync != nil {
		// After every folder has been read, so a move's destination has landed.
		s.reconcile(ctx, c, boxes, lb, snaps)
	}
	out, err := json.Marshal(cur)
	if err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Source) sentSinceCutoff() time.Time {
	cut := s.now().UTC().AddDate(0, 0, -s.sentSinceDays())
	return time.Date(cut.Year(), cut.Month(), cut.Day(), 0, 0, 0, 0, time.UTC)
}

// pullSentMarker resolves and pulls the server's \Sent folder for the BUI-31
// "Sent" list-mode marker. It never guesses by name, never passes "Sent" to
// SELECT/EXAMINE, records role "sent" explicitly regardless of the folder's
// name, bounds any from-start scan (first sync, UIDVALIDITY change, or Rescan)
// to IMAP_SENT_SINCE_DAYS, and records Sent-only degradation solely in
// checkpoints.cursor (sent_sync) and source_health ('email_sent') without
// degrading the 'email' (INBOX) source.
func (s *Source) pullSentMarker(ctx context.Context, c *client.Client, lb *labeler, cur *Cursor, batch uint32, emit func(context.Context, ingest.Item) error, snaps map[string]folderSnap) string {
	var prevLastOK, prevSince time.Time
	if cur.SentSync != nil {
		prevLastOK = cur.SentSync.LastOKAt
		prevSince = cur.SentSync.Since
	}
	setDegraded := func(code string, keepSince time.Time) {
		cur.SentSync = &SentSyncState{
			Enabled:  true,
			Status:   "degraded",
			Reason:   code,
			LastOKAt: prevLastOK,
			Since:    keepSince,
		}
		s.sentHealth = ingest.SentSyncStatus{
			Enabled:  true,
			Status:   "degraded",
			Reason:   code,
			LastOKAt: prevLastOK,
			Since:    keepSince,
		}
		s.sentHealthSet = true
	}
	resolved, reason, err := resolveSentByFlag(c)
	if err != nil {
		slog.Warn("imap sent resolution failed", "reason", SentReasonPullFailed)
		setDegraded(SentReasonPullFailed, prevSince)
		return ""
	}
	if reason != "" {
		slog.Warn("imap sent resolution degraded", "reason", reason)
		setDegraded(reason, prevSince)
		return ""
	}
	lb.add(resolved, "sent")
	sinceCutoff := s.sentSinceCutoff()
	coverageSince := prevSince
	opts := pullMailboxOpts{
		sinceFromStart: sinceCutoff,
		onSinceApplied: func(bound time.Time) {
			if coverageSince.IsZero() || bound.After(coverageSince) {
				coverageSince = bound
			}
			// Persist the date boundary into cur.SentSync before pullMailbox
			// emits items so a mid-sync crash still preserves the exact
			// boundary used (never widening a stored coverage start).
			if cur.SentSync == nil {
				cur.SentSync = &SentSyncState{Enabled: true, Since: coverageSince}
			} else if cur.SentSync.Since.IsZero() || coverageSince.After(cur.SentSync.Since) {
				cur.SentSync.Since = coverageSince
			}
		},
	}
	if err := s.pullMailbox(ctx, c, resolved, lb, cur, batch, emit, snaps, opts); err != nil {
		if ctx.Err() != nil {
			return ""
		}
		slog.Warn("imap sent pull failed", "folder", lb.of(resolved), "reason", SentReasonPullFailed)
		keepSince := prevSince
		if mc, ok := cur.Mailboxes[resolved]; ok && mc.UIDValidity != 0 && !coverageSince.IsZero() {
			if keepSince.IsZero() || coverageSince.After(keepSince) {
				keepSince = coverageSince
			}
		}
		setDegraded(SentReasonPullFailed, keepSince)
		return ""
	}
	okAt := s.now().UTC()
	if coverageSince.IsZero() {
		coverageSince = sinceCutoff
	}
	cur.SentSync = &SentSyncState{
		Enabled:  true,
		Status:   "ok",
		LastOKAt: okAt,
		Since:    coverageSince,
	}
	s.sentHealth = ingest.SentSyncStatus{
		Enabled:  true,
		Status:   "ok",
		LastOKAt: okAt,
		Since:    coverageSince,
	}
	s.sentHealthSet = true
	return resolved
}

type pullMailboxOpts struct {
	// sinceFromStart, when non-zero, bounds UID SEARCH with SINCE whenever
	// this pull scans the mailbox from the start (no cursor yet, UIDVALIDITY
	// changed, Rescan, or zero frontier).
	sinceFromStart time.Time
	// onSinceApplied is invoked after UID SEARCH succeeds and before
	// cur.Mailboxes is updated or any item is emitted whenever sinceFromStart
	// is applied.
	onSinceApplied func(time.Time)
}

func (s *Source) pullMailbox(ctx context.Context, c *client.Client, box string, lb *labeler, cur *Cursor, batch uint32, emit func(context.Context, ingest.Item) error, snaps map[string]folderSnap, opts pullMailboxOpts) error {
	// Read-only: EXAMINE must not set \Seen. BODY.PEEK[] is required on iCloud;
	// RFC822 comes back as an empty literal there.
	status, err := c.Select(box, true)
	if err != nil {
		return lb.scrub("select", box, err)
	}
	if status.UidValidity == 0 {
		return fmt.Errorf("select %s: server returned UIDVALIDITY 0", lb.of(box))
	}
	slog.Info("imap select",
		"folder", lb.of(box),
		"exists", status.Messages,
		"uidnext", status.UidNext,
		"uidvalidity", status.UidValidity,
	)
	prev, hadCursor := cur.Mailboxes[box]
	next := MailboxCursor{
		UIDValidity: status.UidValidity,
		UID:         prev.UID,
		Frontier:    max(prev.Frontier, prev.UID),
		ModSeq:      readModSeq(c, box),
		Poison:      append([]PoisonUID(nil), prev.Poison...),
	}
	fromStart := !hadCursor || prev.UIDValidity == 0
	if fromStart {
		next.UID = 0
		next.Frontier = 0
		next.Poison = nil
	}
	if prev.UIDValidity != 0 && prev.UIDValidity != status.UidValidity {
		// The mailbox was recreated. UIDs start again. Message-IDs keep
		// landing idempotent, so re-reading from UID 1 is safe.
		slog.Warn("imap uidvalidity changed", "folder", lb.of(box), "old", prev.UIDValidity, "new", status.UidValidity)
		next.UID = 0
		next.Frontier = 0
		next.Poison = nil
		fromStart = true
	}
	if s.Rescan {
		slog.Info("imap rescan", "folder", lb.of(box), "uidvalidity", status.UidValidity)
		next.UID = 0
		next.Frontier = 0
		next.Poison = nil
		fromStart = true
	}
	if next.Frontier == 0 {
		fromStart = true
	}
	var since time.Time
	if fromStart && !opts.sinceFromStart.IsZero() {
		since = opts.sinceFromStart
	}
	now := s.now()
	var found []uint32
	if !since.IsZero() {
		found, err = searchNewUIDsSince(c, next.Frontier, since)
	} else {
		found, err = searchNewUIDs(c, box, lb, next.Frontier)
	}
	if err != nil {
		return lb.scrub("search", box, err)
	}
	uids, passed := dropPoison(withPending(found, next.Poison), &next)
	if len(passed) > 0 {
		slog.Warn("imap poison skip", "folder", lb.of(box), "count", len(passed), "uids", passed)
	}
	uids = capUIDs(uids, s.folderCap())
	slog.Info("imap search", "folder", lb.of(box), "after", next.Frontier, "uids", len(uids))
	if since.IsZero() && len(found) == 0 && status.Messages > 0 && next.UID == 0 && len(next.Poison) == 0 {
		return fmt.Errorf("search %s: mailbox has %d messages but UID SEARCH returned none", lb.of(box), status.Messages)
	}
	// On a date-bounded from-start sync with zero recent matches, advance the
	// cursor past existing older messages (using UIDNEXT - 1) so the next pull
	// only scans newly arriving mail rather than backfilling older history.
	if !since.IsZero() && len(found) == 0 && status.Messages > 0 && status.UidNext > 1 && next.Frontier == 0 {
		next.UID = status.UidNext - 1
		next.Frontier = status.UidNext - 1
	}
	if !since.IsZero() && opts.onSinceApplied != nil {
		opts.onSinceApplied(since)
	}
	cur.Mailboxes[box] = next
	for _, part := range chunkUIDs(uids, batch) {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := fetchBatch(ctx, c, box, lb, status.UidValidity, part, cur, now, emit); err != nil {
			return err
		}
	}
	if snaps != nil {
		// MS-11c: the full UID set (read-only UID SEARCH ALL on the EXAMINEd folder).
		if snap, ok := snapshotFolder(c, box, lb, status); ok {
			snaps[box] = snap
		}
	}
	return nil
}

// folderCap is the effective per-pull, per-folder message cap (0 = none).
func (s *Source) folderCap() int {
	if s.FolderCap > 0 {
		return s.FolderCap
	}
	if s.FolderMode == config.FolderModeDiscover {
		return config.DefaultDiscoverFolderCap
	}
	return 0
}

// capUIDs keeps the lowest n UIDs. The rest are found again by the next pull,
// because the cursor only advances over UIDs that were handled (MS-11 AC4).
func capUIDs(uids []uint32, n int) []uint32 {
	if n <= 0 || len(uids) <= n {
		return uids
	}
	sorted := append([]uint32(nil), uids...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	return sorted[:n]
}

// connect dials, secures the socket and logs in. The password is never sent
// before the connection is encrypted (see requireSecure).
func (s *Source) connect(ctx context.Context) (*client.Client, error) {
	if err := s.refreshCredentials(ctx); err != nil {
		return nil, err
	}
	if ok, _ := s.brk().allow(s.now(), s.Username, s.Password); !ok {
		return nil, &AuthError{BreakerOpen: true}
	}
	c, err := s.dial(ctx)
	if err != nil {
		return nil, err
	}
	if s.Dial == nil && !s.plaintextAllowed() {
		// A Dial hook is a test seam. The built-in dialer is always checked
		// unless the operator set IMAP_ALLOW_PLAINTEXT (compose fixture only).
		if err := s.requireSecure(c, s.TLS); err != nil {
			_ = c.Terminate()
			return nil, err
		}
	}
	if err := c.Login(s.Username, s.Password); err != nil {
		_ = c.Terminate()
		err = classifyLogin(err)
		var ae *AuthError
		if errors.As(err, &ae) {
			s.brk().failure(s.now(), s.Username, s.Password)
			s.authFailed = true
			return nil, err
		}
		return nil, fmt.Errorf("imap login: %w", err)
	}
	s.brk().success()
	s.authFailed = false
	return c, nil
}

// plaintextAllowed reports whether the encryption check may be skipped:
// AllowPlaintext is honoured only for a loopback IP literal, so setting
// IMAP_ALLOW_PLAINTEXT can never send the iCloud password in the clear.
func (s *Source) plaintextAllowed() bool {
	return s.AllowPlaintext && config.IsLoopbackIP(s.Host)
}

// Dial limits. The timeout bounds connect and TLS handshake; keepalive makes
// the kernel notice a silently dead peer.
const (
	dialTimeout   = 10 * time.Second
	dialKeepAlive = 30 * time.Second
)

func (s *Source) dialer() *net.Dialer {
	return &net.Dialer{Timeout: dialTimeout, KeepAlive: dialKeepAlive}
}

func (s *Source) dial(ctx context.Context) (*client.Client, error) {
	if s.Dial != nil {
		return s.Dial(ctx)
	}
	addr := net.JoinHostPort(s.Host, strconv.Itoa(s.Port))
	conn, err := s.dialer().DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("imap dial %s: %w", addr, err)
	}
	if s.TLS {
		tc := tls.Client(conn, s.tlsConfig())
		hctx, cancel := context.WithTimeout(ctx, dialTimeout)
		defer cancel()
		if err := tc.HandshakeContext(hctx); err != nil {
			_ = conn.Close()
			return nil, fmt.Errorf("imap tls %s: %w", addr, err)
		}
		conn = tc
	}
	c, err := client.New(conn)
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("imap greeting %s: %w", addr, err)
	}
	return c, nil
}

// ErrPlaintextAuth means the server offered no encryption, so no credential
// was sent.
var ErrPlaintextAuth = errors.New("imap: refusing to authenticate on an unencrypted connection")

// requireSecure makes the connection safe for a password: it must be TLS
// already (implicitTLS: dial completed a verified handshake) or be upgraded with STARTTLS, and after that the
// server must advertise AUTH=PLAIN or AUTH=LOGIN. It never authenticates.
func (s *Source) requireSecure(c *client.Client, implicitTLS bool) error {
	if c.State() != goimap.NotAuthenticatedState {
		return errors.New("imap: unexpected connection state")
	}
	if !implicitTLS && !c.IsTLS() {
		ok, err := c.SupportStartTLS()
		if err != nil {
			return fmt.Errorf("imap capability: %w", err)
		}
		if !ok {
			return ErrPlaintextAuth
		}
		if err := c.StartTLS(s.tlsConfig()); err != nil {
			return fmt.Errorf("imap starttls: %w", err)
		}
	}
	caps, err := c.Capability()
	if err != nil {
		return fmt.Errorf("imap capability: %w", err)
	}
	if !authAdvertised(caps) {
		return errors.New("imap: server offers neither AUTH=PLAIN nor AUTH=LOGIN after TLS")
	}
	return nil
}

// authAdvertised reports whether the capability list names a password
// mechanism. It is read after TLS, never before.
func authAdvertised(caps map[string]bool) bool {
	return caps["AUTH=PLAIN"] || caps["AUTH=LOGIN"]
}

func (s *Source) tlsConfig() *tls.Config {
	if s.TLSConfig != nil {
		return s.TLSConfig.Clone()
	}
	return &tls.Config{ServerName: s.Host, MinVersion: tls.VersionTLS12}
}

// ZeroUIDs sets every mailbox UID in an email checkpoint to 0 and clears the
// poison list.
// UIDVALIDITY and modseq are left as stored, so the next pull scans from
// the start of the same mailbox generation. An empty cursor is unchanged.
func ZeroUIDs(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return raw, nil
	}
	var cur Cursor
	if err := json.Unmarshal(raw, &cur); err != nil {
		return nil, fmt.Errorf("decode email checkpoint: %w", err)
	}
	if cur.Mailboxes == nil {
		return raw, nil
	}
	for name, mc := range cur.Mailboxes {
		mc.UID = 0
		mc.Frontier = 0
		mc.Poison = nil
		cur.Mailboxes[name] = mc
	}
	out, err := json.Marshal(cur)
	if err != nil {
		return nil, err
	}
	return out, nil
}

// uidSetAfter is the UID SEARCH range (after+1):*.
// ok is false when after is the maximum UID and nothing greater can exist.
func uidSetAfter(after uint32) (*goimap.SeqSet, bool) {
	if after == ^uint32(0) {
		return nil, false
	}
	set := new(goimap.SeqSet)
	set.AddRange(after+1, 0) // 0 stop is "*"
	return set, true
}

// uidsNewerThan sorts, dedupes, and drops UIDs at or below after.
// RFC 3501 says UID n:* includes the highest UID even when it is less than n,
// so a caught-up mailbox can echo the cursor back. Those UIDs are not new.
func uidsNewerThan(uids []uint32, after uint32) []uint32 {
	if len(uids) == 0 {
		return nil
	}
	sort.Slice(uids, func(i, j int) bool { return uids[i] < uids[j] })
	out := make([]uint32, 0, len(uids))
	for _, uid := range uids {
		if uid == 0 || uid <= after {
			continue
		}
		if len(out) > 0 && uid == out[len(out)-1] {
			continue
		}
		out = append(out, uid)
	}
	return out
}

func chunkUIDs(uids []uint32, batch uint32) [][]uint32 {
	if len(uids) == 0 {
		return nil
	}
	if batch == 0 {
		batch = 200
	}
	n := int(batch)
	var out [][]uint32
	for len(uids) > 0 {
		if len(uids) < n {
			n = len(uids)
		}
		out = append(out, uids[:n])
		uids = uids[n:]
	}
	return out
}

func searchNewUIDsSince(c *client.Client, after uint32, since time.Time) ([]uint32, error) {
	criteria := goimap.NewSearchCriteria()
	criteria.Since = since
	if after > 0 {
		set, ok := uidSetAfter(after)
		if !ok {
			return nil, nil
		}
		criteria.Uid = set
	}
	uids, err := c.UidSearch(criteria)
	if err != nil {
		return nil, err
	}
	return uidsNewerThan(uids, after), nil
}

func searchNewUIDs(c *client.Client, mailbox string, lb *labeler, after uint32) ([]uint32, error) {
	set, ok := uidSetAfter(after)
	if !ok {
		return nil, nil
	}
	criteria := goimap.NewSearchCriteria()
	criteria.Uid = set
	uids, err := c.UidSearch(criteria)
	if err != nil {
		// Some servers reject n:*. ALL still lists the real UIDs.
		slog.Warn("imap uid search range failed", "folder", lb.of(mailbox), "after", after, "err", lb.scrub("search", mailbox, err))
		uids, err = c.UidSearch(goimap.NewSearchCriteria())
		if err != nil {
			return nil, err
		}
	}
	return uidsNewerThan(uids, after), nil
}

func fetchBatch(ctx context.Context, c *client.Client, mailbox string, lb *labeler, uidValidity uint32, uids []uint32, cur *Cursor, now time.Time, emit func(context.Context, ingest.Item) error) error {
	msgs, err := fetchUIDs(c, uids)
	if err != nil {
		return lb.scrub("fetch", mailbox, err)
	}
	byUID := make(map[uint32]*goimap.Message, len(msgs))
	for _, msg := range msgs {
		if msg == nil || msg.Uid == 0 {
			continue
		}
		byUID[msg.Uid] = msg
	}
	slog.Info("imap batch",
		"folder", lb.of(mailbox),
		"from", uids[0],
		"to", uids[len(uids)-1],
		"requested", len(uids),
		"fetched", len(byUID),
	)
	var missing []uint32
	for _, uid := range uids {
		if _, ok := byUID[uid]; !ok {
			missing = append(missing, uid)
		}
	}
	var still map[uint32]bool
	if len(missing) > 0 {
		still, err = uidsStillPresent(c, missing)
		if err != nil {
			return lb.scrub("search", mailbox, err)
		}
	}
	var expunged int
	// missed handles a UID that is listed but has no usable fetched body. It
	// never aborts the pass: the confirmation is kept in the cursor, the
	// contiguous UID stays before it, and later UIDs carry on. Only when the
	// skip rule is met does it emit the poison item (SA-448).
	missed := func(uid uint32) error {
		attempts, skip := notePoison(cur, mailbox, uid, now)
		slog.Warn("imap poison uid", "folder", lb.of(mailbox), "uid", uid, "attempts", attempts, "skip", skip)
		next := cur.Mailboxes[mailbox]
		next.Frontier = max(next.Frontier, uid)
		if !skip {
			settle(&next)
			cur.Mailboxes[mailbox] = next
			return nil
		}
		slog.Warn("imap poison skip", "folder", lb.of(mailbox), "uid", uid, "attempts", attempts)
		settle(&next)
		cur.Mailboxes[mailbox] = next
		// SA-448: the skip must be visible. Hand the runner a poison item:
		// it records ingest_quarantine, counts it toward the quarantine
		// bound, and saves this cursor only after that record is durable.
		skipped := ingest.Item{
			Poison:        true,
			QuarantineKey: PoisonKey(mailbox, uidValidity, uid),
			Mailbox:       mailbox,
			Role:          lb.roleOf(mailbox),
			UID:           uid,
		}
		var err error
		if skipped.Cursor, err = json.Marshal(cur); err != nil {
			return err
		}
		return emit(ctx, skipped)
	}
	for _, uid := range uids {
		if err := ctx.Err(); err != nil {
			return err
		}
		msg, ok := byUID[uid]
		if !ok {
			if !still[uid] {
				expunged++
				next := cur.Mailboxes[mailbox]
				next.Poison = clearPending(next.Poison, uid)
				next.Frontier = max(next.Frontier, uid)
				settle(&next)
				cur.Mailboxes[mailbox] = next
				continue
			}
			if err := missed(uid); err != nil {
				return err
			}
			continue
		}
		item, err := toItem(mailbox, uidValidity, msg)
		if errors.Is(err, errNoBody) {
			// An incomplete fetch, not a parse failure: retry it the same way
			// as a UID FETCH did not return. Mailbox and UID only (SA-446).
			slog.Warn("imap body missing uid", "folder", lb.of(mailbox), "uid", uid)
			if err := missed(uid); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			// A fetched message that cannot be parsed (for example an unknown
			// charset) must not block the mailbox. Log mailbox and UID only:
			// the error text can quote header content (SA-446).
			slog.Warn("imap parse uid", "folder", lb.of(mailbox), "uid", uid)
			item = ingest.Item{
				QuarantineCode: ingest.ParseSQLState,
				QuarantineKey:  parseFailureKey(mailbox, uidValidity, msg),
				Mailbox:        mailbox,
				Role:           lb.roleOf(mailbox),
				UID:            uid,
			}
		}
		item.Role = lb.roleOf(mailbox)
		next := cur.Mailboxes[mailbox]
		next.Poison = clearPending(next.Poison, uid)
		next.Frontier = max(next.Frontier, uid)
		settle(&next)
		cur.Mailboxes[mailbox] = next
		item.Cursor, err = json.Marshal(cur)
		if err != nil {
			return err
		}
		if err := emit(ctx, item); err != nil {
			return err
		}
	}
	if expunged > 0 {
		slog.Info("imap uid expunged", "folder", lb.of(mailbox), "count", expunged)
	}
	return nil
}

// dropPoison removes UIDs already skipped.
// The cursor moves past a skipped UID only when no earlier UID is still waiting
// to be fetched. A skipped UID above pending mail stays listed until that mail lands.
func dropPoison(uids []uint32, mc *MailboxCursor) (keep, passed []uint32) {
	for _, uid := range uids {
		if !poisonSkipped(mc.Poison, uid) {
			keep = append(keep, uid)
		}
	}
	ceiling := ^uint32(0)
	if len(keep) > 0 {
		ceiling = keep[0]
	}
	for _, uid := range uids {
		if !poisonSkipped(mc.Poison, uid) || uid >= ceiling {
			continue
		}
		passed = append(passed, uid)
		mc.Frontier = max(mc.Frontier, uid)
	}
	settle(mc)
	return keep, passed
}

// settle moves the contiguous UID forward as far as is safe: up to the
// frontier, but never to or past a pending (deferred, not yet skipped) UID.
// It never moves the cursor back.
func settle(mc *MailboxCursor) {
	c := mc.Frontier
	for _, p := range mc.Poison {
		if !p.Skipped && p.UID > 0 && p.UID-1 < c {
			c = p.UID - 1
		}
	}
	if c > mc.UID {
		mc.UID = c
	}
}

// withPending adds the pending UIDs to the SEARCH result so they are fetched
// again. The result is sorted and has no duplicates.
func withPending(found []uint32, poison []PoisonUID) []uint32 {
	seen := make(map[uint32]bool, len(found))
	for _, u := range found {
		seen[u] = true
	}
	out := append([]uint32(nil), found...)
	for _, p := range poison {
		if !p.Skipped && !seen[p.UID] {
			seen[p.UID] = true
			out = append(out, p.UID)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// clearPending drops the confirmation clock of a UID that FETCH has now
// returned. A UID already skipped keeps its entry, so the owner still sees it.
func clearPending(poison []PoisonUID, uid uint32) []PoisonUID {
	out := poison[:0:0]
	for _, p := range poison {
		if p.UID == uid && !p.Skipped {
			continue
		}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func poisonSkipped(poison []PoisonUID, uid uint32) bool {
	for _, p := range poison {
		if p.UID == uid {
			return p.Skipped
		}
	}
	return false
}

func poisonAttempts(poison []PoisonUID, uid uint32) int {
	for _, p := range poison {
		if p.UID == uid {
			return p.Attempts
		}
	}
	return 0
}

// PoisonKey is the string a skipped UID's quarantine id is the 12-hex SHA-256
// of. FETCH returned nothing for the UID, so its Message-ID is not known; the
// key is "<mailbox>/<UIDVALIDITY>/<UID>". (Were a Message-ID known, the id
// would be that of the Message-ID, as for a message the database refuses.)
func PoisonKey(mailbox string, uidValidity, uid uint32) string {
	return fmt.Sprintf("%s/%d/%d", mailbox, uidValidity, uid)
}

// parseFailureKey is the string an unparseable message's quarantine id is the
// 12-hex SHA-256 of: the Message-ID from the IMAP envelope (angle brackets
// trimmed) when the server gave one, else the PoisonKey shape.
func parseFailureKey(mailbox string, uidValidity uint32, msg *goimap.Message) string {
	if msg.Envelope != nil {
		if id := strings.Trim(msg.Envelope.MessageId, "<> \t"); id != "" {
			return id
		}
	}
	return PoisonKey(mailbox, uidValidity, msg.Uid)
}

// notePoison records that SEARCH listed uid and FETCH did not return it.
// A confirmation counts only if poisonMinGap has passed since the last one.
// skip is true once poisonFetchLimit confirmations span poisonMinSpan; the UID
// is then marked Skipped in the cursor.
func notePoison(cur *Cursor, mailbox string, uid uint32, now time.Time) (attempts int, skip bool) {
	mc := cur.Mailboxes[mailbox]
	idx := -1
	for i := range mc.Poison {
		if mc.Poison[i].UID == uid {
			idx = i
			break
		}
	}
	if idx < 0 {
		mc.Poison = append(mc.Poison, PoisonUID{UID: uid, Attempts: 1, FirstSeen: now, LastSeen: now})
		cur.Mailboxes[mailbox] = mc
		return 1, false
	}
	p := &mc.Poison[idx]
	if p.FirstSeen.IsZero() {
		p.FirstSeen = now
	}
	if p.LastSeen.IsZero() || now.Sub(p.LastSeen) >= poisonMinGap {
		p.Attempts++
		p.LastSeen = now
	}
	if p.Attempts >= poisonFetchLimit && p.LastSeen.Sub(p.FirstSeen) >= poisonMinSpan {
		p.Skipped = true
		skip = true
	}
	attempts = p.Attempts
	cur.Mailboxes[mailbox] = mc
	return attempts, skip
}

// migratePoison upgrades cursors written before Skipped existed. Under the old
// rule a UID at the attempt limit had already been passed, so mark it skipped
// and let the degraded report surface it.
func migratePoison(cur *Cursor) {
	for _, mc := range cur.Mailboxes {
		for i := range mc.Poison {
			p := &mc.Poison[i]
			if !p.Skipped && p.FirstSeen.IsZero() && p.Attempts >= poisonFetchLimit {
				p.Skipped = true
			}
		}
	}
}

// pendingSummary reports outstanding deferred (not skipped) UIDs, the oldest
// first_seen, and how many of them were confirmed on this pull (LastSeen or
// FirstSeen at or after pullStart).
func pendingSummary(cur Cursor, pullStart time.Time) (count int, oldest *time.Time, deferredThisRun int) {
	var oldestT time.Time
	for _, box := range cur.Mailboxes {
		for _, p := range box.Poison {
			if p.Skipped {
				continue
			}
			count++
			if !p.FirstSeen.IsZero() && (oldestT.IsZero() || p.FirstSeen.Before(oldestT)) {
				oldestT = p.FirstSeen
			}
			confirmed := (!p.LastSeen.IsZero() && !p.LastSeen.Before(pullStart)) ||
				(!p.FirstSeen.IsZero() && !p.FirstSeen.Before(pullStart))
			if confirmed {
				deferredThisRun++
			}
		}
	}
	if !oldestT.IsZero() {
		oldest = &oldestT
	}
	return
}

// AckSet is the acknowledged ingest_quarantine rows for one source. A skipped
// checkpoint UID is ignored when it matches an acknowledged row by mailbox+UID
// or by the 12-hex id of PoisonKey(mailbox, uidValidity, uid).
type AckSet struct {
	ByItemID     map[string]struct{}
	ByMailboxUID map[string]struct{} // "mailbox/uid"
}

// AckSetFromRows builds an AckSet from store rows. The checkpoint is not modified.
func AckSetFromRows(rows []store.AcknowledgedQuarantine) AckSet {
	a := AckSet{
		ByItemID:     make(map[string]struct{}, len(rows)),
		ByMailboxUID: make(map[string]struct{}, len(rows)),
	}
	for _, r := range rows {
		if r.ItemID != "" {
			a.ByItemID[r.ItemID] = struct{}{}
		}
		if r.Mailbox != "" && r.UID > 0 {
			a.ByMailboxUID[fmt.Sprintf("%s/%d", r.Mailbox, r.UID)] = struct{}{}
		}
	}
	return a
}

// Has reports whether a skipped UID has an acknowledged quarantine row.
func (a AckSet) Has(mailbox string, uidValidity, uid uint32) bool {
	if a.ByMailboxUID != nil {
		if _, ok := a.ByMailboxUID[fmt.Sprintf("%s/%d", mailbox, uid)]; ok {
			return true
		}
	}
	if a.ByItemID != nil && uidValidity != 0 {
		id := store.ShortHash(PoisonKey(mailbox, uidValidity, uid))
		if _, ok := a.ByItemID[id]; ok {
			return true
		}
	}
	return false
}

// BindAcknowledgements makes src consult st for acknowledged skipped UIDs
// on every Pull. st may be nil (no-op).
func BindAcknowledgements(src *Source, st *store.Store) {
	if src == nil || st == nil {
		return
	}
	src.LoadAcknowledged = func(ctx context.Context) (AckSet, error) {
		rows, err := st.ListAcknowledgedQuarantine(ctx, "email")
		if err != nil {
			return AckSet{}, err
		}
		return AckSetFromRows(rows), nil
	}
}

// skippedDetail describes unacknowledged skipped UIDs in the cursor. UIDs only.
// Acknowledged rows are omitted; the checkpoint poison list is not pruned.
func skippedDetail(cur Cursor, acked AckSet) string {
	boxes := make([]string, 0, len(cur.Mailboxes))
	for box := range cur.Mailboxes {
		boxes = append(boxes, box)
	}
	sort.Strings(boxes)
	var ids []string
	for i, box := range boxes {
		mc := cur.Mailboxes[box]
		// A label, never the name (MS-11b): INBOX, or role#position among the
		// cursor's folders. ingest_quarantine.mailbox has the name for the owner.
		label := "INBOX"
		if !strings.EqualFold(box, "INBOX") {
			label = fmt.Sprintf("%s#%d", RoleByName(box), i)
		}
		for _, p := range mc.Poison {
			if !p.Skipped {
				continue
			}
			if acked.Has(box, mc.UIDValidity, p.UID) {
				continue
			}
			ids = append(ids, fmt.Sprintf("%s/%d", label, p.UID))
		}
	}
	if len(ids) == 0 {
		return ""
	}
	return fmt.Sprintf("%d uids skipped, UIDs: %s", len(ids), strings.Join(ids, ", "))
}

func fetchUIDs(c *client.Client, uids []uint32) ([]*goimap.Message, error) {
	seq := new(goimap.SeqSet)
	seq.AddNum(uids...)
	// BODY.PEEK[] rather than RFC822: imap.mail.me.com returns no literal for RFC822.
	section := &goimap.BodySectionName{Peek: true}
	items := []goimap.FetchItem{goimap.FetchUid, goimap.FetchEnvelope, goimap.FetchInternalDate, section.FetchItem()}
	ch := make(chan *goimap.Message, 16)
	done := make(chan error, 1)
	go func() {
		done <- c.UidFetch(seq, items, ch)
	}()
	var msgs []*goimap.Message
	for msg := range ch {
		msgs = append(msgs, msg)
	}
	if err := <-done; err != nil {
		return nil, err
	}
	return msgs, nil
}

func uidsStillPresent(c *client.Client, uids []uint32) (map[uint32]bool, error) {
	set := new(goimap.SeqSet)
	set.AddNum(uids...)
	criteria := goimap.NewSearchCriteria()
	criteria.Uid = set
	found, err := c.UidSearch(criteria)
	if err != nil {
		return nil, err
	}
	still := make(map[uint32]bool, len(found))
	for _, uid := range found {
		still[uid] = true
	}
	return still, nil
}

// errNoBody marks a fetched message whose body section is missing: an
// incomplete fetch to retry, not something to quarantine as unparseable.
var errNoBody = errors.New("has no body")

func toItem(mailbox string, uidValidity uint32, msg *goimap.Message) (ingest.Item, error) {
	section := &goimap.BodySectionName{Peek: true}
	body := msg.GetBody(section)
	if body == nil {
		return ingest.Item{}, fmt.Errorf("uid %d: %w", msg.Uid, errNoBody)
	}
	rawBody, err := io.ReadAll(body)
	if err != nil {
		return ingest.Item{}, fmt.Errorf("uid %d: %w", msg.Uid, err)
	}
	if len(rawBody) == 0 {
		// A present but empty literal is an incomplete fetch, same as nil
		// (go-imap itself maps a nil section body to an empty reader).
		return ingest.Item{}, fmt.Errorf("uid %d: %w", msg.Uid, errNoBody)
	}
	email, err := parseMessage(bytes.NewReader(rawBody))
	if err != nil {
		return ingest.Item{}, err
	}
	if email.Date.IsZero() && !msg.InternalDate.IsZero() {
		email.Date = msg.InternalDate
	}
	if email.MessageID == "" && msg.Envelope != nil {
		email.MessageID = msg.Envelope.MessageId
	}
	if email.Subject == "" && msg.Envelope != nil {
		email.Subject = msg.Envelope.Subject
	}
	email.Mailbox = mailbox
	email.UIDValidity = uidValidity
	email.UID = msg.Uid
	raw, err := json.Marshal(email)
	if err != nil {
		return ingest.Item{}, err
	}
	hash, err := email.ContentHash()
	if err != nil {
		return ingest.Item{}, err
	}
	received := email.Date
	if received.IsZero() {
		received = time.Now().UTC()
	}
	return ingest.Item{
		SourceID:   email.SourceID(),
		ReceivedAt: received,
		Payload:    raw,
		Hash:       hash,
		// A message the database refuses is quarantined under the first 12
		// hex of SHA-256 of its Message-ID (SA-445), with mailbox and UID.
		QuarantineKey: strings.Trim(email.MessageID, "<> \t"),
		Mailbox:       mailbox,
		UID:           msg.Uid,
		UIDValidity:   uidValidity,
	}, nil
}

// outboxRefRe is a draft id (a UUID). Anything else in X-Context-Outbox is ignored.
var outboxRefRe = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func parseMessage(r io.Reader) (payload.Email, error) {
	mr, err := mail.CreateReader(r)
	if err != nil {
		return payload.Email{}, err
	}
	h := mr.Header
	var out payload.Email
	if id, err := h.MessageID(); err == nil {
		out.MessageID = id
	}
	if subject, err := h.Subject(); err == nil {
		out.Subject = subject
	}
	if date, err := h.Date(); err == nil {
		out.Date = date.UTC()
	}
	if from, err := h.AddressList("From"); err == nil {
		out.From = convertAddrs(from)
	}
	if to, err := h.AddressList("To"); err == nil {
		out.To = convertAddrs(to)
	}
	if cc, err := h.AddressList("Cc"); err == nil {
		out.Cc = convertAddrs(cc)
	}
	if bcc, err := h.AddressList("Bcc"); err == nil {
		out.Bcc = convertAddrs(bcc)
	}
	// Reply-To (MS-02 send policy). Absent is a known fact; present but
	// unparsable is unknown, so HeadersCaptured stays false.
	if !h.Has("Reply-To") {
		out.HeadersCaptured = true
	} else if rt, err := h.AddressList("Reply-To"); err == nil {
		out.ReplyTo = convertAddrs(rt)
		out.HeadersCaptured = true
	}
	if ref := strings.TrimSpace(h.Get("X-Context-Outbox")); outboxRefRe.MatchString(ref) {
		out.OutboxRef = ref
	}
	if reply, err := h.MsgIDList("In-Reply-To"); err == nil && len(reply) > 0 {
		out.InReplyTo = reply[0]
	}
	if refs, err := h.MsgIDList("References"); err == nil {
		out.References = refs
	}
	var plain, html string
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			break
		}
		switch hdr := part.Header.(type) {
		case *mail.InlineHeader:
			ct, _, _ := hdr.ContentType()
			b, _ := io.ReadAll(io.LimitReader(part.Body, maxBodyBytes))
			switch ct {
			case "text/plain", "":
				if plain == "" {
					plain = string(b)
				}
			case "text/html":
				if html == "" {
					html = string(b)
				}
			}
		}
	}
	out.Body = strings.TrimSpace(plain)
	if out.Body == "" && html != "" {
		out.Body = strings.TrimSpace(stripTags(html))
	}
	if len(out.Body) > maxBodyBytes {
		out.Body = out.Body[:maxBodyBytes]
	}
	return out, nil
}

func convertAddrs(in []*mail.Address) []payload.Address {
	out := make([]payload.Address, 0, len(in))
	for _, a := range in {
		if a == nil || a.Address == "" {
			continue
		}
		out = append(out, payload.Address{Name: a.Name, Email: a.Address})
	}
	return out
}

func stripTags(s string) string {
	var b strings.Builder
	inTag := false
	for _, r := range s {
		switch {
		case r == '<':
			inTag = true
		case r == '>':
			inTag = false
		case !inTag:
			b.WriteRune(r)
		}
	}
	return b.String()
}

func readModSeq(c *client.Client, mailbox string) uint64 {
	st, err := c.Status(mailbox, []goimap.StatusItem{statusHighestModSeq})
	if err != nil || st == nil {
		return 0
	}
	v, ok := st.Items[statusHighestModSeq]
	if !ok || v == nil {
		return 0
	}
	n, err := goimap.ParseNumber(v)
	if err != nil {
		return 0
	}
	return uint64(n)
}

func configured(user, pass string) bool {
	if strings.TrimSpace(user) == "" || strings.TrimSpace(pass) == "" {
		return false
	}
	switch strings.TrimSpace(pass) {
	case "REPLACE_ME", "unused", "changeme":
		return false
	default:
		return true
	}
}
