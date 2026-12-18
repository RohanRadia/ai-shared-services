package worker

import (
	"context"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/smtpsend"
)

// Round 85 / t422u: worker dispatch switches as VM metadata, same shape as
// context-dav-enabled (SA-14.11 (e)). They are read once, at process start, so
// a flip takes effect on `systemctl restart context-worker`.
//
// The keys are read here, in Go, and not in context-worker.service: the unit
// reaches the VM through startup.sh.tftpl, i.e. metadata_startup_script, which
// is ForceNew on google_compute_instance. Changing the unit would replace the
// VM. The metadata map itself updates in place.
const (
	MailDispatchMetadataKey     = "context-mail-dispatch-enabled"
	MailDispatchMetadataURL     = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/" + MailDispatchMetadataKey
	MailDispatchEnabledEnv      = "MAIL_DISPATCH_ENABLED"
	WhatsAppDispatchMetadataKey = "context-whatsapp-dispatch-enabled"
	WhatsAppDispatchMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/" + WhatsAppDispatchMetadataKey
	WhatsAppDispatchEnabledEnv  = "WHATSAPP_DISPATCH_ENABLED"
	SendFromMetadataKey         = "context-send-from-address"
	SendFromMetadataURL         = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/" + SendFromMetadataKey
	SendFromAddressEnv          = "SEND_FROM_ADDRESS"
	// OwnerSendFromEmailEnv optionally pins the exact From address the metadata
	// gate will accept. When unset, metadata values must still be a single valid
	// bare lower-case email address; any other value fails closed to empty.
	// The SEND_FROM_ADDRESS env override is still accepted as-is for local runs.
	OwnerSendFromEmailEnv = "OWNER_SEND_FROM_EMAIL"
	// Round 106 / MS-08c: attachments feature flag (default true,
	// emergency off-switch) and private staging bucket name, read once at start
	// from VM metadata (in-place, never startup script; on both alert deny-lists).
	AttachmentsEnabledMetadataKey  = "context-attachments-enabled"
	AttachmentsEnabledMetadataURL  = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/" + AttachmentsEnabledMetadataKey
	AttachmentsEnabledEnv          = "ATTACHMENTS_ENABLED"
	AttachStagingBucketMetadataKey = "context-attach-staging-bucket"
	AttachStagingBucketMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/attributes/" + AttachStagingBucketMetadataKey
	AttachStagingBucketEnv         = "ATTACH_STAGING_BUCKET"
	// ExternalIPMetadataURL is the VM's one-to-one NAT IPv4 (the address
	// Apple sees on SMTP from this worker). Used only to build SMTP EHLO
	// when SMTP_EHLO is unset. Not a new instance-attribute key.
	ExternalIPMetadataURL = "http://metadata.google.internal/computeMetadata/v1/instance/network-interfaces/0/access-configs/0/external-ip"
)

// MailDispatchGate decides whether the mail-dispatch task is registered.
// Zero fields take the production values, so tests inject Getenv, Client and URL.
type MailDispatchGate struct {
	Getenv  func(string) string
	Client  *http.Client
	URL     string
	Timeout time.Duration
}

// WhatsAppDispatchGate decides whether the WhatsApp dispatcher attaches.
type WhatsAppDispatchGate struct {
	Getenv  func(string) string
	Client  *http.Client
	URL     string
	Timeout time.Duration
}

// SendFromGate resolves SEND_FROM_ADDRESS. Zero fields take production values.
type SendFromGate struct {
	Getenv  func(string) string
	Client  *http.Client
	URL     string
	Timeout time.Duration
}

// SMTPEhloGate resolves the RFC 5321 IPv4 address literal used as SMTP EHLO.
// Zero fields take production values.
type SMTPEhloGate struct {
	Getenv   func(string) string
	Client   *http.Client
	URL      string
	Timeout  time.Duration
	Validate func(string) error
}

// AttachmentsGate resolves whether outbound email attachments and inline CID
// photos are enabled (default true; setting false acts as an
// emergency off-switch).
type AttachmentsGate struct {
	Getenv  func(string) string
	Client  *http.Client
	URL     string
	Timeout time.Duration
}

// AttachBucketGate resolves the private GCS staging bucket name for the worker.
// Empty means feature unconfigured (nil fetcher).
type AttachBucketGate struct {
	Getenv  func(string) string
	Client  *http.Client
	URL     string
	Timeout time.Duration
}

// Enabled returns true only for an explicit yes. In order:
//
//  1. MAIL_DISPATCH_ENABLED set: that value wins (true/1/yes/on); any other
//     non-empty value is off.
//  2. Metadata not in use (not on the VM, or WORKER_METADATA=off): off.
//  3. The metadata attribute is exactly "true": on. A 404, any other status,
//     a timeout or an unreachable server: off.
//
// Logs carry the event name, the decision and where it came from, never the
// metadata body or an error text.
func (g MailDispatchGate) Enabled(ctx context.Context) bool {
	return boolGate(ctx, boolGateCfg{
		getenv:  g.Getenv,
		client:  g.Client,
		url:     firstNonEmpty(g.URL, MailDispatchMetadataURL),
		timeout: g.Timeout,
		envName: MailDispatchEnabledEnv,
		event:   "mail_dispatch_gate",
	})
}

func (g WhatsAppDispatchGate) Enabled(ctx context.Context) bool {
	return boolGate(ctx, boolGateCfg{
		getenv:  g.Getenv,
		client:  g.Client,
		url:     firstNonEmpty(g.URL, WhatsAppDispatchMetadataURL),
		timeout: g.Timeout,
		envName: WhatsAppDispatchEnabledEnv,
		event:   "whatsapp_dispatch_gate",
	})
}

// Address returns the From address. In order:
//
//  1. SEND_FROM_ADDRESS set (after trim): that value wins (local/dev).
//  2. Metadata not in use: empty.
//  3. The metadata attribute is read. If OWNER_SEND_FROM_EMAIL is set, the
//     metadata value must match it exactly; otherwise it must be a single valid
//     bare lower-case email address. Any other value, a 404, a timeout or an
//     unreachable server: empty.
//
// Logs carry the event name and where it came from, never the address.
func (g SendFromGate) Address(ctx context.Context) string {
	getenv := g.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.TrimSpace(getenv(SendFromAddressEnv)); v != "" {
		slog.Info("send_from_gate", "set", true, "from", "env")
		return v
	}
	if !useMetadata(getenv) {
		slog.Info("send_from_gate", "set", false, "from", "default")
		return ""
	}
	url := firstNonEmpty(g.URL, SendFromMetadataURL)
	val, ok := readAttribute(ctx, g.Client, url, g.Timeout)
	if !ok {
		slog.Info("send_from_gate_metadata_unavailable")
		slog.Info("send_from_gate", "set", false, "from", "metadata")
		return ""
	}
	okVal := validBareLowerEmail(val)
	if pin := strings.TrimSpace(getenv(OwnerSendFromEmailEnv)); pin != "" {
		okVal = okVal && val == pin
	}
	slog.Info("send_from_gate", "set", okVal, "from", "metadata")
	if !okVal {
		return ""
	}
	return val
}

func validBareLowerEmail(s string) bool {
	if s == "" || s != strings.ToLower(s) || strings.ContainsAny(s, " \t\r\n\x00<>\"(),;:\\[]") {
		return false
	}
	at := strings.IndexByte(s, '@')
	if at <= 0 || at != strings.LastIndexByte(s, '@') || at == len(s)-1 {
		return false
	}
	domain := s[at+1:]
	return strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".")
}

// Literal returns a validated "[x.x.x.x]" or empty. In order:
//
//  1. SMTP_EHLO set (exactly, not trimmed): that value wins if it is a public
//     IPv4 literal; an invalid env value fails closed and does not fall through.
//  2. Metadata not in use: empty.
//  3. The VM's access-config external IPv4, formatted as a literal, if valid.
//     A 404, timeout, private address or unreachable server: empty.
//
// Logs carry the event name, whether a literal was set, and where it came from,
// never the address.
func (g SMTPEhloGate) Literal(ctx context.Context) string {
	getenv := g.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	validate := g.Validate
	if validate == nil {
		validate = defaultEHLOValidate
	}
	if v := getenv("SMTP_EHLO"); v != "" {
		if err := validate(v); err != nil {
			slog.Info("smtp_ehlo_gate", "set", false, "from", "env")
			return ""
		}
		slog.Info("smtp_ehlo_gate", "set", true, "from", "env")
		return v
	}
	if !useMetadata(getenv) {
		slog.Info("smtp_ehlo_gate", "set", false, "from", "default")
		return ""
	}
	url := firstNonEmpty(g.URL, ExternalIPMetadataURL)
	val, ok := readAttribute(ctx, g.Client, url, g.Timeout)
	if !ok {
		slog.Info("smtp_ehlo_gate_metadata_unavailable")
		slog.Info("smtp_ehlo_gate", "set", false, "from", "nic")
		return ""
	}
	lit := "[" + val + "]"
	if err := validate(lit); err != nil {
		slog.Info("smtp_ehlo_gate", "set", false, "from", "nic")
		return ""
	}
	slog.Info("smtp_ehlo_gate", "set", true, "from", "nic")
	return lit
}

type boolGateCfg struct {
	getenv  func(string) string
	client  *http.Client
	url     string
	timeout time.Duration
	envName string
	event   string
}

func boolGate(ctx context.Context, g boolGateCfg) bool {
	getenv := g.getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.ToLower(strings.TrimSpace(getenv(g.envName))); v != "" {
		on := v == "true" || v == "1" || v == "yes" || v == "on"
		slog.Info(g.event, "enabled", on, "from", "env")
		return on
	}
	if !useMetadata(getenv) {
		slog.Info(g.event, "enabled", false, "from", "default")
		return false
	}
	val, ok := readAttribute(ctx, g.client, g.url, g.timeout)
	on := ok && val == "true"
	if !ok {
		slog.Info(g.event + "_metadata_unavailable")
	}
	slog.Info(g.event, "enabled", on, "from", "metadata")
	return on
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func defaultEHLOValidate(s string) error { return smtpsend.ValidateEHLO(s) }

// Enabled returns whether outbound attachments are enabled. Default is true:
// an explicit false in env or metadata acts as an emergency off-switch.
func (g AttachmentsGate) Enabled(ctx context.Context) bool {
	getenv := g.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.ToLower(strings.TrimSpace(getenv(AttachmentsEnabledEnv))); v != "" {
		on := v == "true" || v == "1" || v == "yes" || v == "on"
		slog.Info("attachments_gate", "enabled", on, "from", "env")
		return on
	}
	if !useMetadata(getenv) {
		slog.Info("attachments_gate", "enabled", true, "from", "default")
		return true
	}
	url := firstNonEmpty(g.URL, AttachmentsEnabledMetadataURL)
	val, ok := readAttribute(ctx, g.Client, url, g.Timeout)
	if !ok {
		slog.Info("attachments_gate_metadata_unavailable")
		slog.Info("attachments_gate", "enabled", true, "from", "default")
		return true
	}
	on := val == "true"
	slog.Info("attachments_gate", "enabled", on, "from", "metadata")
	return on
}

func validBucketName(s string) bool {
	if len(s) < 3 || len(s) > 63 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.'
		if !ok {
			return false
		}
		if (i == 0 || i == len(s)-1) && (c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// Bucket returns the validated staging bucket name from env or VM metadata, or
// empty when unset or invalid. Never logs the bucket value on failure.
func (g AttachBucketGate) Bucket(ctx context.Context) string {
	getenv := g.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	if v := strings.TrimSpace(getenv(AttachStagingBucketEnv)); v != "" {
		ok := validBucketName(v)
		slog.Info("attach_bucket_gate", "set", ok, "from", "env")
		if !ok {
			return ""
		}
		return v
	}
	if !useMetadata(getenv) {
		slog.Info("attach_bucket_gate", "set", false, "from", "default")
		return ""
	}
	url := firstNonEmpty(g.URL, AttachStagingBucketMetadataURL)
	val, ok := readAttribute(ctx, g.Client, url, g.Timeout)
	if !ok {
		slog.Info("attach_bucket_gate_metadata_unavailable")
		slog.Info("attach_bucket_gate", "set", false, "from", "metadata")
		return ""
	}
	okVal := validBucketName(val)
	slog.Info("attach_bucket_gate", "set", okVal, "from", "metadata")
	if !okVal {
		return ""
	}
	return val
}
