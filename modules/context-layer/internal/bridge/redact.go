package bridge

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
	signallog "go.mau.fi/libsignal/logger"
	"go.mau.fi/whatsmeow/types"
	waLog "go.mau.fi/whatsmeow/util/log"

	"github.com/example-org/ai-context-layer/internal/store"
)

// ErrSessionInUse means another process (the worker or `context pair`) holds
// the session lock.
var ErrSessionInUse = errors.New("whatsapp session is in use by another process; stop context-worker before pairing")

// ErrKind classifies err for a log line without quoting it. Errors from
// landing wrap the source id, which contains the chat JID.
func ErrKind(err error) string {
	var pg *pgconn.PgError
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline"
	case errors.As(err, &pg):
		return "sqlstate_" + pg.Code
	default:
		return "other"
	}
}

// Redact removes anything identifier-shaped from free text before it can
// reach a log line (SA-446): a token holding '@' (a JID or an address), a run
// of five or more digits (a phone number, with or without a server), or a
// hex-looking token of twelve or more characters (a WhatsApp message id).
// Phone JIDs are enumerable, so they are dropped, never hashed.
func Redact(s string) string {
	fields := strings.Fields(s)
	for i, f := range fields {
		if identifierLike(f) {
			fields[i] = "[redacted]"
		}
	}
	out := strings.Join(fields, " ")
	if len(out) > 120 {
		out = strings.ToValidUTF8(out[:120], "")
	}
	return out
}

func identifierLike(tok string) bool {
	if strings.ContainsRune(tok, '@') {
		return true
	}
	digits, hexRun := 0, 0
	for _, r := range tok {
		switch {
		case r >= '0' && r <= '9':
			digits++
			hexRun++
		case (r >= 'a' && r <= 'f') || (r >= 'A' && r <= 'F'):
			digits = 0
			hexRun++
		default:
			digits, hexRun = 0, 0
		}
		if digits >= 5 || hexRun >= 12 {
			return true
		}
	}
	return false
}

// quietLogger adapts whatsmeow's logger to slog. whatsmeow's messages
// interpolate JIDs, push names and sometimes text, so the arguments are
// never formatted: only the format string is kept, redacted, and only at
// WARN and above. INFO and DEBUG are dropped. Output goes through slog, so it
// is JSON in production like every other line.
type quietLogger struct{ module string }

func newQuietLogger(module string) waLog.Logger { return quietLogger{module: module} }

func (q quietLogger) Warnf(msg string, _ ...interface{})  { q.log(slog.LevelWarn, msg) }
func (q quietLogger) Errorf(msg string, _ ...interface{}) { q.log(slog.LevelError, msg) }
func (q quietLogger) Infof(string, ...interface{})        {}
func (q quietLogger) Debugf(string, ...interface{})       {}
func (q quietLogger) Sub(module string) waLog.Logger {
	return quietLogger{module: q.module + "/" + module}
}

func (q quietLogger) log(level slog.Level, format string) {
	// A caller that pre-formats (Errorf(fmt.Sprintf(...))) would put a JID in
	// the format itself; Redact catches that.
	slog.Log(context.Background(), level, "whatsmeow", "module", q.module, "format", Redact(format))
}

// signalLogger replaces libsignal's default logger, which printed
// "[ERROR] <time> <file>.go:<line> ▶ <message>" lines to stdout with the
// arguments formatted in (for example a signal address, which is a phone
// number). libsignal hands over an already formatted message, so only the
// leading constant text before the first ':' is kept, then redacted.
type signalLogger struct{}

func (signalLogger) Debug(string, string)       {}
func (signalLogger) Info(string, string)        {}
func (signalLogger) Configure(string)           {}
func (signalLogger) Warning(caller, msg string) { logSignal(slog.LevelWarn, caller, msg) }
func (signalLogger) Error(caller, msg string)   { logSignal(slog.LevelError, caller, msg) }

func logSignal(level slog.Level, caller, msg string) {
	if i := strings.IndexByte(msg, ':'); i >= 0 {
		msg = msg[:i]
	}
	slog.Log(context.Background(), level, "libsignal", "caller", Redact(caller), "format", Redact(msg))
}

func init() {
	// Process-wide: every whatsmeow client in this binary shares libsignal.
	signallog.Logger = signalLogger{}
}

// ChatKind names the kind of chat a JID is, for logs. It is the only thing a
// log line may say about a chat: never the JID, never a hash of it.
func ChatKind(j types.JID) string {
	switch j.Server {
	case types.DefaultUserServer, types.LegacyUserServer, types.HiddenUserServer, types.HostedServer, types.HostedLIDServer:
		return "dm"
	case types.GroupServer:
		return "group"
	case types.BroadcastServer:
		if j.User == "status" {
			return "status"
		}
		return "broadcast"
	case types.NewsletterServer:
		return "newsletter"
	case types.BotServer:
		return "bot"
	case "":
		return "none"
	default:
		return "other"
	}
}

// MessageHash is the 12-hex id a log line may carry for a WhatsApp message:
// store.ShortHash of the message id, the same id store.LogID gives the row.
func MessageHash(id types.MessageID) string { return store.ShortHash(string(id)) }
