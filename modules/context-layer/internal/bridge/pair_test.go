package bridge

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(old) })
	return &buf
}

func TestQRFileIsPrivateAndRemoved(t *testing.T) {
	dir := t.TempDir()
	const code = "2@PAIRING-STRING-THAT-MUST-NOT-LEAK,key,key,1"
	logs := captureLog(t)

	if err := writeQRFile(dir, code); err != nil {
		t.Fatal(err)
	}
	fi, err := os.Stat(QRPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("qr file mode = %v, want 0600", fi.Mode().Perm())
	}
	if _, err := os.Stat(QRPath(dir) + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("temporary qr file left behind")
	}
	// A second code replaces the first.
	if err := writeQRFile(dir, code+"2"); err != nil {
		t.Fatal(err)
	}
	RemoveQR(dir)
	if _, err := os.Stat(QRPath(dir)); !os.IsNotExist(err) {
		t.Fatal("RemoveQR left the file")
	}
	RemoveQR(dir) // idempotent
	if strings.Contains(logs.String(), "PAIRING-STRING") {
		t.Fatalf("pairing string reached the log: %s", logs)
	}
}

func TestASCIIRenderingGoesOnlyToTheWriterGiven(t *testing.T) {
	var out bytes.Buffer
	logs := captureLog(t)
	if err := printASCII(&out, "2@abc,def,ghi,1"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "██") {
		t.Fatal("no QR drawn")
	}
	if logs.Len() != 0 {
		t.Fatalf("rendering logged: %s", logs)
	}
}

func TestWorkerModeRefusesUnpairedSessionWithoutQR(t *testing.T) {
	// Run opens the real session store; an empty directory is an unpaired one.
	dir := t.TempDir()
	logs := captureLog(t)
	r := &Runner{SessionDir: dir} // Pair is false: the worker shape
	err := r.Run(context.Background())
	if !errors.Is(err, ErrNotPaired) {
		t.Fatalf("err = %v, want ErrNotPaired", err)
	}
	if _, statErr := os.Stat(QRPath(dir)); !os.IsNotExist(statErr) {
		t.Fatal("worker mode wrote a QR file")
	}
	if !strings.Contains(logs.String(), "whatsapp_not_paired") {
		t.Fatalf("missing whatsapp_not_paired log: %s", logs)
	}
	// The lock is released on return, so `context pair` can take it.
	unlock, err := LockSession(dir)
	if err != nil {
		t.Fatalf("lock still held: %v", err)
	}
	unlock()
}

func TestStaleQRIsDeletedAtStart(t *testing.T) {
	dir := t.TempDir()
	if err := writeQRFile(dir, "2@stale"); err != nil {
		t.Fatal(err)
	}
	_ = (&Runner{SessionDir: dir}).Run(context.Background())
	if _, err := os.Stat(QRPath(dir)); !os.IsNotExist(err) {
		t.Fatal("stale QR survived a start")
	}
}

func TestSessionLockIsExclusive(t *testing.T) {
	dir := t.TempDir()
	unlock, err := LockSession(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := LockSession(dir); !errors.Is(err, ErrSessionInUse) {
		t.Fatalf("second lock err = %v, want ErrSessionInUse", err)
	}
	unlock()
	again, err := LockSession(dir)
	if err != nil {
		t.Fatalf("lock after release: %v", err)
	}
	again()
}

func TestQuietLoggerNeverFormatsArguments(t *testing.T) {
	logs := captureLog(t)
	l := newQuietLogger("whatsmeow").Sub("Client")
	l.Warnf("Failed to decrypt message from %s (%s)", "15550100123@s.whatsapp.net", "hello secret text")
	l.Errorf("send failed for %v", "15550100123@s.whatsapp.net")
	l.Infof("connected as %s", "15550100123@s.whatsapp.net")
	l.Debugf("raw %s", "hello secret text")
	out := logs.String()
	for _, leak := range []string{"15550100123", "secret text", "whatsapp.net"} {
		if strings.Contains(out, leak) {
			t.Fatalf("log leaks %q: %s", leak, out)
		}
	}
	if strings.Count(out, "\n") != 2 || strings.Contains(out, "connected") || strings.Contains(out, "raw") {
		t.Fatalf("only WARN and ERROR may be emitted, got: %s", out)
	}
}

func TestEventLogsCarryNoJIDOrText(t *testing.T) {
	logs := captureLog(t)
	r := &Runner{SessionDir: t.TempDir()}
	chat := types.NewJID("15550100123", types.DefaultUserServer)
	evt := &events.UndecryptableMessage{}
	evt.Info.Chat = chat
	evt.Info.Sender = chat
	evt.Info.ID = "3EB0SECRETMESSAGEID"
	if !r.onEvent(context.Background(), nil, evt) {
		t.Fatal("undecryptable must still be acked")
	}
	for _, leak := range []string{"15550100123", "3EB0SECRET", "whatsapp.net"} {
		if strings.Contains(logs.String(), leak) {
			t.Fatalf("log leaks %q: %s", leak, logs)
		}
	}
}

func TestErrKindDoesNotQuote(t *testing.T) {
	err := errors.New(`land whatsapp/15550100123@s.whatsapp.net/ABC: boom`)
	if k := ErrKind(err); k != "other" {
		t.Fatalf("kind = %q", k)
	}
	if ErrKind(context.Canceled) != "canceled" {
		t.Fatal("canceled not classified")
	}
}
