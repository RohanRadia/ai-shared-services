// Package config reads process configuration from the environment.
// Secrets come from the environment (Cloud Run injects them from Secret Manager)
// and are never logged.
package config

import (
	"fmt"
	"log/slog"
	"net"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the process configuration. Unused fields stay zero for commands
// that do not need them.
type Config struct {
	DatabaseURL          string
	DatabaseURLBootstrap string
	LogFormat            string

	MCPAddr          string
	MCPAuthToken     string
	MCPAuthTokens    string
	MCPTokensSecret  string
	MCPTokensRefresh time.Duration
	MCPRatePerMin    int
	MCPIPRatePerMin  int
	MCPMaxBodyBytes  int64
	DBReadyWait      time.Duration

	Embedder         string
	EmbedderDim      int
	VertexProject    string
	VertexLocation   string
	VertexEmbedModel string
	OpenAIBaseURL    string
	OpenAIAPIKey     string
	OpenAIEmbedModel string

	OwnerEmails []string
	// SendFromAddress is the fixed From of email drafts (MS-02). Non-secret; empty
	// means draft_email refuses (sender_not_configured). The owner's own
	// addresses for reply-all are OwnerEmails.
	SendFromAddress string
	// SMTPHost and SMTPPort are the submission endpoint of the mail dispatcher
	// (MS-03). The dispatcher is inert unless the email control row is enabled
	// AND the dedicated icloud-smtp-app-password secret holds a real value.
	SMTPHost string
	SMTPPort int
	// SMTPAppendSent files the exact submitted bytes in the Sent folder when the
	// server did not file its own copy (ICLOUD_APPEND_SENT, v2 section 10.3).
	SMTPAppendSent bool
	// MailDispatch registers the mail-dispatch worker task (MAIL_DISPATCH_ENABLED,
	// default false). It is not the gate that lets mail out: the email control row
	// in the database is, and it is disabled until the owner enables it. This only
	// decides whether the task runs at all.
	MailDispatch bool
	// AttachmentsEnabled enables outbound email attachments and inline CID photos
	// (ATTACHMENTS_ENABLED, default true per the owner override t312u; setting false
	// acts as an emergency off-switch returning policy_blocked while leaving plain
	// email sends unchanged).
	AttachmentsEnabled bool
	// AttachStagingBucket is the private GCS staging bucket name for outbound
	// attachments (ATTACH_STAGING_BUCKET, default empty). Empty means the worker
	// has no fetcher configured.
	AttachStagingBucket string
	// WhatsAppDispatch attaches the WhatsApp dispatcher (MS-04) to the bridge
	// (WHATSAPP_DISPATCH_ENABLED, default false). Like MailDispatch it is not the
	// gate that lets a message out: the whatsapp control row is, and it is
	// disabled until the owner enables it. Unset, the bridge makes no presence,
	// typing or send call and behaves exactly as before.
	WhatsAppDispatch bool
	// SelfChatApproval wires the WhatsApp self-chat approval path (MS-05) into the
	// dispatcher (SELFCHAT_APPROVAL_ENABLED, default false). Off, the dispatcher
	// sends no approval preview and acts on no YES or NO: a self-chat reply can
	// create no approval (MS-10 AC2). The MS-05 code stays in the tree.
	SelfChatApproval bool
	// ApprovalP enables the Option P approval service and the request_approval
	// tool (APPROVAL_P_ENABLED, default false). Off, the service answers every route
	// except /healthz with 503 and writes nothing, and no request is created. It is
	// not the gate that lets a message out: the kill switch, the class A gate and the
	// passkey are.
	ApprovalP bool
	// ApprovalRPID and ApprovalOrigin are the WebAuthn relying party: the service
	// hostname and the page origin (https://<hostname>, no path). A later change of
	// either needs re-enrolment (RUNBOOK "Option P").
	ApprovalRPID   string
	ApprovalOrigin string
	// ApprovalExtraOrigins is the rest of the exact-origin allow-list (APPROVAL_EXTRA_ORIGINS,
	// comma separated). Server-side configuration only: never taken from a request.
	ApprovalExtraOrigins []string
	// ApprovalREnabled selects Option R (APPROVAL_R_ENABLED, default false) and
	// ApprovalRVerifiedBy is r_risk_acceptance_verified_by (APPROVAL_R_RISK_ACCEPTANCE_VERIFIED_BY,
	// default empty). R is selectable only when both are set; neither is set anywhere by
	// default, in Terraform included. Do not set either from an agent relay.
	ApprovalREnabled    bool
	ApprovalRVerifiedBy string
	// ApprovalNoticeTo is the owner's own address for the R post-send notice (APPROVAL_NOTICE_TO,
	// default empty: nothing is sent and the notice stays queued, which blocks the next R
	// send). It must be exactly noticeto.Address (Round 80: Gmail), never the iCloud sender;
	// it is not trimmed, so a padded value fails closed rather than being fixed up. ApprovalNoticeFrom and ApprovalNoticeSMTPUser are the sender login name. The
	// password is read from APPROVAL_NOTICE_SMTP_PASSWORD by approval-serve only and is not
	// held here. None is ever logged.
	ApprovalNoticeTo       string
	ApprovalNoticeFrom     string
	ApprovalNoticeSMTPUser string
	// ApprovalNoticeEnabled is APPROVAL_NOTICE_ENABLED (default true). When false, the
	// R post-send notice mailer does not send email. Option R cards stay the approval
	// gate. Not a GCE metadata key.
	ApprovalNoticeEnabled bool

	IMAPHost      string
	IMAPPort      int
	IMAPTLS       bool
	IMAPUsername  string
	IMAPPassword  string
	IMAPMailboxes []string
	IMAPBatch     uint32
	// IMAPSentSinceDays is IMAP_SENT_SINCE_DAYS (BUI-31): bounds the first sync
	// of the Sent folder to messages on or after now - N days (1..45, default 45).
	IMAPSentSinceDays int
	// IMAPFolderMode is IMAP_FOLDER_MODE (MS-11): "list" (default) pulls exactly
	// the folders in IMAPMailboxes; "discover" computes an explicit allowlist from
	// LIST (INBOX, Sent, Archive and user folders; never Junk, Trash, Drafts, All).
	// Default list is today's behaviour. There is no override to re-include an
	// excluded folder.
	IMAPFolderMode string
	// IMAPFolderMessageCap is IMAP_FOLDER_MESSAGE_CAP: the most messages one pull
	// reads from one folder. 0 means the mode default (unlimited in list mode,
	// DefaultDiscoverFolderCap in discover mode). The next pull carries on.
	IMAPFolderMessageCap int
	// IMAPMailboxSyncEnabled is IMAP_MAILBOX_SYNC_ENABLED (MS-11c, default
	// false): reflect iCloud moves and deletes in email_locations. Enabling it is a
	// reviewed env change that needs the privacy review's GO (docs/RUNBOOK.md).
	IMAPMailboxSyncEnabled bool
	// IMAPAllowPlaintext is for the compose fixture only. See Load.
	IMAPAllowPlaintext bool
	// IMAPIdleRefresh is the longest time in one IMAP IDLE. Zero is the default.
	IMAPIdleRefresh time.Duration

	CalDAVURL  string
	CardDAVURL string
	// DAVEnabled starts the CalDAV and CardDAV pollers on the worker. Off by
	// default so mail can go live first (SA-407).
	DAVEnabled bool
	// ProcessorRate is the worker processor's cap in items a minute, resolved
	// once at start by worker.RateGate. Zero (not resolved) means the
	// conservative ingest.DefaultRatePerMinute.
	ProcessorRate int
	// MergeDocMoveLimit is MERGE_DOC_MOVE_LIMIT (default 0): maximum number of
	// existing documents tryMerge moves inline before deferring the move. Zero
	// defers every document move whenever the source person holds any documents.
	// MergeDocMoveLimitFrom is "env" or "default".
	MergeDocMoveLimit     int
	MergeDocMoveLimitFrom string
	// NotesEnabled registers notes-sync, resolved once at start by
	// worker.NotesGate (VM metadata context-notes-enabled, default false).
	NotesEnabled      bool
	ICloudUsername    string
	ICloudAppPassword string

	PlaudAccessToken string

	WhatsAppSessionDir   string
	WhatsAppOfflineAlert time.Duration
}

// Load reads configuration from the environment.
func Load() (Config, error) {
	mergeLimit, mergeLimitFrom := resolveMergeDocMoveLimit(os.Getenv(MergeDocMoveLimitEnv))
	c := Config{
		DatabaseURL:            os.Getenv("DATABASE_URL"),
		DatabaseURLBootstrap:   os.Getenv("DATABASE_URL_BOOTSTRAP"),
		LogFormat:              getenv("LOG_FORMAT", "text"),
		MCPAddr:                getenv("MCP_ADDR", ":8080"),
		MCPAuthToken:           os.Getenv("MCP_AUTH_TOKEN"),
		MCPAuthTokens:          os.Getenv("MCP_AUTH_TOKENS"),
		MCPTokensSecret:        os.Getenv("MCP_TOKENS_SECRET"),
		MCPTokensRefresh:       getenvDuration("MCP_TOKENS_REFRESH", time.Minute),
		MCPRatePerMin:          getenvInt("MCP_RATE_PER_MIN", 60),
		MCPIPRatePerMin:        getenvInt("MCP_IP_RATE_PER_MIN", 120),
		MCPMaxBodyBytes:        int64(getenvInt("MCP_MAX_BODY_BYTES", 1<<20)),
		DBReadyWait:            getenvDuration("DB_READY_WAIT", 90*time.Second),
		Embedder:               getenv("EMBEDDER", "hash"),
		EmbedderDim:            getenvInt("EMBEDDER_DIM", 768),
		VertexProject:          os.Getenv("VERTEX_PROJECT"),
		VertexLocation:         getenv("VERTEX_LOCATION", "europe-west2"),
		VertexEmbedModel:       getenv("VERTEX_EMBED_MODEL", "gemini-embedding-001"),
		OpenAIBaseURL:          os.Getenv("OPENAI_BASE_URL"),
		OpenAIAPIKey:           os.Getenv("OPENAI_API_KEY"),
		OpenAIEmbedModel:       os.Getenv("OPENAI_EMBED_MODEL"),
		OwnerEmails:            splitLower(os.Getenv("OWNER_EMAILS")),
		SendFromAddress:        strings.TrimSpace(os.Getenv("SEND_FROM_ADDRESS")),
		SMTPHost:               getenv("SMTP_HOST", "smtp.mail.me.com"),
		SMTPPort:               getenvInt("SMTP_PORT", 587),
		SMTPAppendSent:         getenvBool("ICLOUD_APPEND_SENT", true),
		MailDispatch:           getenvBool("MAIL_DISPATCH_ENABLED", false),
		AttachmentsEnabled:     getenvBool("ATTACHMENTS_ENABLED", true),
		AttachStagingBucket:    strings.TrimSpace(os.Getenv("ATTACH_STAGING_BUCKET")),
		WhatsAppDispatch:       getenvBool("WHATSAPP_DISPATCH_ENABLED", false),
		SelfChatApproval:       getenvBool("SELFCHAT_APPROVAL_ENABLED", false),
		ApprovalP:              getenvBool("APPROVAL_P_ENABLED", false),
		ApprovalRPID:           strings.ToLower(strings.TrimSpace(os.Getenv("APPROVAL_RP_ID"))),
		ApprovalOrigin:         strings.TrimRight(strings.TrimSpace(os.Getenv("APPROVAL_ORIGIN")), "/"),
		ApprovalExtraOrigins:   splitKeep(os.Getenv("APPROVAL_EXTRA_ORIGINS")),
		ApprovalREnabled:       getenvBool("APPROVAL_R_ENABLED", false),
		ApprovalRVerifiedBy:    strings.TrimSpace(os.Getenv("APPROVAL_R_RISK_ACCEPTANCE_VERIFIED_BY")),
		ApprovalNoticeTo:       os.Getenv("APPROVAL_NOTICE_TO"),
		ApprovalNoticeFrom:     strings.TrimSpace(os.Getenv("APPROVAL_NOTICE_FROM")),
		ApprovalNoticeSMTPUser: strings.TrimSpace(os.Getenv("APPROVAL_NOTICE_SMTP_USERNAME")),
		ApprovalNoticeEnabled:  getenvBool("APPROVAL_NOTICE_ENABLED", true),
		IMAPHost:               getenv("IMAP_HOST", "imap.mail.me.com"),
		IMAPPort:               getenvInt("IMAP_PORT", 993),
		IMAPTLS:                getenvBool("IMAP_TLS", true),
		IMAPUsername:           firstNonEmpty(os.Getenv("IMAP_USERNAME"), os.Getenv("ICLOUD_USERNAME")),
		IMAPPassword:           firstNonEmpty(os.Getenv("IMAP_PASSWORD"), os.Getenv("ICLOUD_APP_PASSWORD")),
		IMAPMailboxes:          splitKeep(getenv("IMAP_MAILBOXES", DefaultIMAPMailboxes)),
		IMAPBatch:              uint32(getenvInt("IMAP_BATCH", 200)),
		IMAPSentSinceDays:      resolveIMAPSentSinceDays(os.Getenv(IMAPSentSinceDaysEnv)),
		IMAPFolderMode:         strings.ToLower(strings.TrimSpace(getenv("IMAP_FOLDER_MODE", FolderModeList))),
		IMAPFolderMessageCap:   getenvInt("IMAP_FOLDER_MESSAGE_CAP", 0),
		IMAPMailboxSyncEnabled: getenvBool("IMAP_MAILBOX_SYNC_ENABLED", false),
		IMAPAllowPlaintext:     getenvBool("IMAP_ALLOW_PLAINTEXT", false),
		IMAPIdleRefresh:        getenvDuration("IDLE_REFRESH", 0),
		CalDAVURL:              getenv("CALDAV_URL", "https://caldav.icloud.com"),
		CardDAVURL:             getenv("CARDDAV_URL", "https://contacts.icloud.com"),
		DAVEnabled:             getenvBool("DAV_ENABLED", false),
		MergeDocMoveLimit:      mergeLimit,
		MergeDocMoveLimitFrom:  mergeLimitFrom,
		ICloudUsername:         os.Getenv("ICLOUD_USERNAME"),
		ICloudAppPassword:      os.Getenv("ICLOUD_APP_PASSWORD"),
		PlaudAccessToken:       os.Getenv("PLAUD_ACCESS_TOKEN"),
		WhatsAppSessionDir:     os.Getenv("WHATSAPP_SESSION_DIR"),
		WhatsAppOfflineAlert:   getenvDuration("WHATSAPP_OFFLINE_ALERT_AFTER", 10*24*time.Hour),
	}
	if c.EmbedderDim != 768 {
		return Config{}, fmt.Errorf("EMBEDDER_DIM must be 768 to match the pgvector column")
	}
	if err := c.validateIMAP(); err != nil {
		return Config{}, err
	}
	if c.IMAPBatch == 0 {
		c.IMAPBatch = 200
	}
	return c, nil
}

// MergeDocMoveLimitEnv is the env var controlling store.MergeDocMoveLimit.
// DefaultMergeDocMoveLimit is 0: every merge defers the document move when the
// source person holds any documents.
const (
	MergeDocMoveLimitEnv     = "MERGE_DOC_MOVE_LIMIT"
	DefaultMergeDocMoveLimit = 0
	MaxMergeDocMoveLimit     = 20000
)

// ParseMergeDocMoveLimit accepts a whole number from 0 to MaxMergeDocMoveLimit.
func ParseMergeDocMoveLimit(v string) (int, bool) {
	s := strings.TrimSpace(v)
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 || n > MaxMergeDocMoveLimit {
		return 0, false
	}
	return n, true
}

func resolveMergeDocMoveLimit(raw string) (int, string) {
	if strings.TrimSpace(raw) == "" {
		return DefaultMergeDocMoveLimit, "default"
	}
	if n, ok := ParseMergeDocMoveLimit(raw); ok {
		return n, "env"
	}
	slog.Warn("merge_doc_move_limit_invalid", "from", "env", "max", MaxMergeDocMoveLimit)
	return DefaultMergeDocMoveLimit, "default"
}

// DefaultIMAPMailboxes is INBOX only (SA-RPT-35 C-1 / SA-RPT-36 (c)).
// The worker path (IMAPMailboxesGate, widened in BUI-31 / Security Reviewer 31-r0)
// accepts exactly "INBOX" or "INBOX,Sent" after trim; any other value in
// IMAP_MAILBOXES or context-imap-mailboxes is rejected and fails closed to
// INBOX. See docs/PRIVACY.md.
const DefaultIMAPMailboxes = "INBOX"

// IMAP_SENT_SINCE_DAYS bounds the first sync of the Sent folder (BUI-31).
const (
	IMAPSentSinceDaysEnv     = "IMAP_SENT_SINCE_DAYS"
	DefaultIMAPSentSinceDays = 45
	MinIMAPSentSinceDays     = 1
	MaxIMAPSentSinceDays     = 45
)

// ParseIMAPSentSinceDays accepts a whole integer from 1 to 45.
func ParseIMAPSentSinceDays(v string) (int, bool) {
	s := strings.TrimSpace(v)
	if s == "" || strings.HasPrefix(s, "-") || strings.HasPrefix(s, "+") {
		return 0, false
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < MinIMAPSentSinceDays || n > MaxIMAPSentSinceDays {
		return 0, false
	}
	return n, true
}

func resolveIMAPSentSinceDays(raw string) int {
	if strings.TrimSpace(raw) == "" {
		return DefaultIMAPSentSinceDays
	}
	if n, ok := ParseIMAPSentSinceDays(raw); ok {
		return n
	}
	slog.Warn("imap_sent_since_days_invalid", "from", "env", "default", DefaultIMAPSentSinceDays)
	return DefaultIMAPSentSinceDays
}

// IsOwner reports whether email is one of the configured owner addresses.
func (c Config) IsOwner(email string) bool {
	email = strings.ToLower(strings.TrimSpace(email))
	for _, o := range c.OwnerEmails {
		if o == email {
			return true
		}
	}
	return false
}

func getenv(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func getenvInt(key string, fallback int) int {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func getenvBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "":
		return fallback
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func getenvDuration(key string, fallback time.Duration) time.Duration {
	v := os.Getenv(key)
	if v == "" {
		return fallback
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fallback
	}
	return d
}

func splitLower(s string) []string {
	parts := splitKeep(s)
	for i := range parts {
		parts[i] = strings.ToLower(parts[i])
	}
	return parts
}

func splitKeep(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	raw := strings.Split(s, ",")
	out := make([]string, 0, len(raw))
	for _, p := range raw {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

// RetentionDays reads RETENTION_DAYS_<SOURCE>. A missing variable means keep.
// The value is a positive number of days. `context retention` deletes raw items
// of that source received before now minus the days. Only that command reads
// it; the health job does not.
func RetentionDays() (map[string]int, error) {
	names := []struct {
		env    string
		source string
	}{
		{"RETENTION_DAYS_EMAIL", "email"},
		{"RETENTION_DAYS_WHATSAPP", "whatsapp"},
		{"RETENTION_DAYS_PLAUD", "plaud"},
		{"RETENTION_DAYS_CALENDAR", "calendar"},
		{"RETENTION_DAYS_CONTACTS", "contacts"},
	}
	out := map[string]int{}
	for _, n := range names {
		v := strings.TrimSpace(os.Getenv(n.env))
		if v == "" {
			continue
		}
		d, err := strconv.Atoi(v)
		if err != nil || d < 1 {
			return nil, fmt.Errorf("%s must be a positive number of days", n.env)
		}
		out[n.source] = d
	}
	return out, nil
}

// MaxIMAPIdleRefresh is the longest IDLE refresh accepted. Google Cloud drops
// idle TCP connections after 10 minutes, so the refresh stays under that.
const MaxIMAPIdleRefresh = 8 * time.Minute

// IMAP_FOLDER_MODE values.
const (
	FolderModeList     = "list"
	FolderModeDiscover = "discover"
)

// DefaultDiscoverFolderCap is the per-pull, per-folder message cap in discover
// mode when IMAP_FOLDER_MESSAGE_CAP is unset (MS-11 AC4).
const DefaultDiscoverFolderCap = 2000

func (c Config) validateIMAP() error {
	if c.IMAPFolderMode != FolderModeList && c.IMAPFolderMode != FolderModeDiscover {
		return fmt.Errorf("IMAP_FOLDER_MODE must be %q or %q", FolderModeList, FolderModeDiscover)
	}
	if c.IMAPFolderMessageCap < 0 {
		return fmt.Errorf("IMAP_FOLDER_MESSAGE_CAP must not be negative")
	}
	if c.IMAPIdleRefresh < 0 || c.IMAPIdleRefresh > MaxIMAPIdleRefresh {
		return fmt.Errorf("IDLE_REFRESH must be between 0 and %s", MaxIMAPIdleRefresh)
	}
	if c.IMAPAllowPlaintext && !IsLoopbackIP(c.IMAPHost) {
		return fmt.Errorf("IMAP_ALLOW_PLAINTEXT is honoured only for 127.0.0.1 or ::1, not %q", c.IMAPHost)
	}
	if !c.IMAPTLS && !c.IMAPAllowPlaintext && !IsLoopbackHost(c.IMAPHost) {
		return fmt.Errorf("IMAP_TLS=false is refused for host %q: use implicit TLS or STARTTLS", c.IMAPHost)
	}
	return nil
}

// IsLoopbackIP reports whether host is a loopback IP literal (127.0.0.0/8 or
// ::1). Names, including "localhost", are not accepted.
func IsLoopbackIP(host string) bool {
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}

// IsLoopbackHost reports whether host is localhost or a loopback address.
func IsLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(strings.Trim(host, "[]"))
	return ip != nil && ip.IsLoopback()
}
