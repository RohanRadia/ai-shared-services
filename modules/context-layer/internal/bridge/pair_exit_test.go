package bridge

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow"
)

// SA-447: `context pair` must end when the QR codes run out, so a supervisor
// loop that restarts on exit gets a fresh set; and the pairing string must
// reach only the 0600 file (and an explicit terminal), never a log or stdio.

const pairSecret = "2@PAIRING-PAYLOAD-MUST-NOT-LEAK,ref,pub,adv"

// runPairing wires showQR and awaitPair the way Run does and returns what the
// pairing run would return, or fails the test if the run is still going after
// limit (the live bug: 40+ minutes idle after "timeout").
func runPairing(t *testing.T, ctx context.Context, r *Runner, ch <-chan whatsmeow.QRChannelItem, limit time.Duration) (error, bool) {
	t.Helper()
	outcome := make(chan error, 1)
	go func() { outcome <- r.showQR(ctx, ch) }()
	done := make(chan error, 1)
	go func() { done <- awaitPair(ctx, outcome) }()
	select {
	case err := <-done:
		return err, true
	case <-time.After(limit):
		return nil, false
	}
}

func TestPairRunEndsWithErrorOnQRTimeout(t *testing.T) {
	dir := t.TempDir()
	r := &Runner{SessionDir: dir, Pair: true}
	// whatsmeow sends the codes, then "timeout". The channel is deliberately
	// left open: the timeout event alone must end the run.
	ch := make(chan whatsmeow.QRChannelItem, 4)
	ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: pairSecret}
	ch <- whatsmeow.QRChannelTimeout

	err, returned := runPairing(t, context.Background(), r, ch, 5*time.Second)
	if !returned {
		t.Fatal("pair run still running after the QR channel timed out")
	}
	if err == nil {
		t.Fatal("pair run returned nil after a QR timeout; the process would exit 0 and not be restarted")
	}
	if !errors.Is(err, ErrPairTimeout) {
		t.Fatalf("err = %v, want ErrPairTimeout", err)
	}
	if errors.Is(err, context.Canceled) {
		t.Fatal("a timeout must not look like a clean shutdown")
	}
	if _, statErr := os.Stat(QRPath(dir)); !os.IsNotExist(statErr) {
		t.Fatal("an expired QR was left on disk")
	}
}

func TestPairRunEndsWithErrorWhenChannelClosesWithoutSuccess(t *testing.T) {
	r := &Runner{SessionDir: t.TempDir(), Pair: true}
	ch := make(chan whatsmeow.QRChannelItem, 1)
	ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: pairSecret}
	close(ch)
	err, returned := runPairing(t, context.Background(), r, ch, 5*time.Second)
	if !returned || err == nil {
		t.Fatalf("closed QR channel without success: returned=%v err=%v, want a prompt error", returned, err)
	}
}

func TestPairRunEndsWithErrorOnOtherTerminalEvents(t *testing.T) {
	for _, item := range []whatsmeow.QRChannelItem{
		whatsmeow.QRChannelErrUnexpectedEvent,
		whatsmeow.QRChannelClientOutdated,
		whatsmeow.QRChannelScannedWithoutMultidevice,
		{Event: whatsmeow.QRChannelEventError, Error: errors.New("pair error for 15550100123@s.whatsapp.net")},
	} {
		logs := captureLog(t)
		ch := make(chan whatsmeow.QRChannelItem, 1)
		ch <- item
		err, returned := runPairing(t, context.Background(), &Runner{SessionDir: t.TempDir(), Pair: true}, ch, 5*time.Second)
		if !returned || err == nil {
			t.Fatalf("%s: returned=%v err=%v, want a prompt error", item.Event, returned, err)
		}
		if strings.Contains(err.Error()+logs.String(), "15550100123") {
			t.Fatalf("%s: whatsmeow error text (a JID) leaked: %v %s", item.Event, err, logs)
		}
	}
}

func TestPairRunStaysAfterSuccessThenExitsCleanly(t *testing.T) {
	r := &Runner{SessionDir: t.TempDir(), Pair: true}
	ch := make(chan whatsmeow.QRChannelItem, 2)
	ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: pairSecret}
	ch <- whatsmeow.QRChannelSuccess
	close(ch)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Success is not the end of the run: the history sync lands during --stay.
	if err, returned := runPairing(t, ctx, r, ch, 300*time.Millisecond); returned {
		t.Fatalf("pair run returned (%v) right after success; it must stay until --stay ends", err)
	}
	// --stay ends by cancelling ctx: a clean exit.
	outcome := make(chan error, 1)
	outcome <- nil
	cancel()
	if err := awaitPair(ctx, outcome); err != nil {
		t.Fatalf("after success and --stay, err = %v, want nil (exit 0)", err)
	}
	if _, statErr := os.Stat(QRPath(r.SessionDir)); !os.IsNotExist(statErr) {
		t.Fatal("QR left on disk after a successful pairing")
	}
}

// captureStdio swaps os.Stdout and os.Stderr for pipes until the returned
// function is called, which restores them and returns what was written.
func captureStdio(t *testing.T) func() string {
	t.Helper()
	oldOut, oldErr := os.Stdout, os.Stderr
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = w, w
	var buf bytes.Buffer
	copied := make(chan struct{})
	go func() { _, _ = io.Copy(&buf, r); close(copied) }()
	restored := false
	restore := func() string {
		if !restored {
			restored = true
			os.Stdout, os.Stderr = oldOut, oldErr
			_ = w.Close()
			<-copied
			_ = r.Close()
		}
		return buf.String()
	}
	t.Cleanup(func() { restore() })
	return restore
}

func TestPairCodeNeverReachesLogsOrStdioWithoutTTY(t *testing.T) {
	dir := t.TempDir()
	logs := captureLog(t)
	stdio := captureStdio(t)

	r := &Runner{SessionDir: dir, Pair: true} // no --tty: QRTTY is nil
	ch := make(chan whatsmeow.QRChannelItem, 4)
	ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: pairSecret}
	ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: pairSecret + "-2"}
	ch <- whatsmeow.QRChannelTimeout
	close(ch)
	_, _ = runPairing(t, context.Background(), r, ch, 5*time.Second)

	out := stdio()
	for _, needle := range []string{"PAIRING-PAYLOAD", "ref,pub,adv", "██"} {
		if strings.Contains(out, needle) {
			t.Fatalf("pairing payload reached stdout/stderr (%q): %q", needle, out)
		}
		if strings.Contains(logs.String(), needle) {
			t.Fatalf("pairing payload reached the log (%q): %s", needle, logs)
		}
	}
	if !strings.Contains(logs.String(), "whatsapp_qr_ready") {
		t.Fatalf("expected the code to be delivered to the file (whatsapp_qr_ready): %s", logs)
	}
}

func TestPairCodeGoesToTTYWhenGiven(t *testing.T) {
	var tty bytes.Buffer
	r := &Runner{SessionDir: t.TempDir(), Pair: true, QRTTY: &tty}
	ch := make(chan whatsmeow.QRChannelItem, 2)
	ch <- whatsmeow.QRChannelItem{Event: whatsmeow.QRChannelEventCode, Code: pairSecret}
	ch <- whatsmeow.QRChannelTimeout
	_, _ = runPairing(t, context.Background(), r, ch, 5*time.Second)
	if !strings.Contains(tty.String(), "██") {
		t.Fatal("--tty run drew no QR on the terminal")
	}
}
