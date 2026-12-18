package bridge

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"

	"go.mau.fi/whatsmeow"
	"rsc.io/qr"
)

// QRFile is the pairing QR image, inside the session directory so it sits on
// the persistent disk, under the same 0700 directory as the session.
const QRFile = "pair-qr.png"

// QRPath returns where the QR image for dir is written.
func QRPath(dir string) string { return filepath.Join(dir, QRFile) }

// RemoveQR deletes the QR image if there is one. It runs when pairing
// succeeds, when the process exits, and at the next start, so a code does not
// stay on the disk after a killed `context pair`.
func RemoveQR(dir string) {
	if err := os.Remove(QRPath(dir)); err != nil && !os.IsNotExist(err) {
		slog.Warn("whatsapp_qr_remove_failed")
	}
}

// writeQRFile writes the code as a PNG with mode 0600, replacing any earlier
// one. The code itself is never logged.
func writeQRFile(dir, code string) error {
	img, err := qr.Encode(code, qr.M)
	if err != nil {
		return fmt.Errorf("render qr: %w", err)
	}
	tmp, err := os.OpenFile(QRPath(dir)+".tmp", os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("create qr file: %w", err)
	}
	_, werr := tmp.Write(img.PNG())
	cerr := tmp.Close()
	if werr != nil || cerr != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("write qr file: %w", firstErr(werr, cerr))
	}
	if err := os.Rename(tmp.Name(), QRPath(dir)); err != nil {
		_ = os.Remove(tmp.Name())
		return fmt.Errorf("install qr file: %w", err)
	}
	return nil
}

func firstErr(errs ...error) error {
	for _, e := range errs {
		if e != nil {
			return e
		}
	}
	return nil
}

// printASCII writes a block-character rendering of code to w.
func printASCII(w io.Writer, code string) error {
	img, err := qr.Encode(code, qr.M)
	if err != nil {
		return err
	}
	for y := 0; y < img.Size; y++ {
		for x := 0; x < img.Size; x++ {
			if img.Black(x, y) {
				_, _ = io.WriteString(w, "██")
			} else {
				_, _ = io.WriteString(w, "  ")
			}
		}
		_, _ = io.WriteString(w, "\n")
	}
	return nil
}

// ErrPairTimeout means the QR channel ran out of codes (or the server closed
// the socket) before the phone confirmed. `context pair` exits non-zero on it
// so an outer loop can start a fresh run with fresh codes (SA-447).
var ErrPairTimeout = errors.New("whatsapp pairing timed out before a scan; run `context pair` again")

// ErrPairFailed means the QR channel ended with an event other than success
// or timeout. Only the event name is kept: an error from whatsmeow can carry
// a JID.
var ErrPairFailed = errors.New("whatsapp pairing failed")

// showQR delivers each rotating code to the QR file and, when asked, to a
// terminal. Only Run with Pair set starts it. It returns nil when the phone
// confirms ("success"), ErrPairTimeout on "timeout" or when the channel closes
// without a success, ErrPairFailed on any other terminal event, and ctx.Err()
// when ctx ends first. The code is written to the QR file and QRTTY only:
// never to a log, stdout or stderr.
func (r *Runner) showQR(ctx context.Context, ch <-chan whatsmeow.QRChannelItem) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case item, ok := <-ch:
			if !ok {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				// Closed with no success: treat as a timeout so the run ends.
				slog.Warn("whatsapp_pair_event", "event", "closed")
				return ErrPairTimeout
			}
			switch item.Event {
			case whatsmeow.QRChannelEventCode:
				if err := writeQRFile(r.SessionDir, item.Code); err != nil {
					slog.Error("whatsapp_qr_write_failed", "err", err)
					continue
				}
				slog.Info("whatsapp_qr_ready", "file", QRPath(r.SessionDir))
				if r.QRTTY != nil {
					if err := printASCII(r.QRTTY, item.Code); err != nil {
						slog.Error("whatsapp_qr_render_failed")
					}
				}
				continue
			case whatsmeow.QRChannelEventPasskeyRequest, whatsmeow.QRChannelEventPasskeyResponse:
				// Not terminal. The item's payload is not logged.
				slog.Info("whatsapp_pair_event", "event", item.Event)
				continue
			}
			// Every other event ends pairing. Event names carry no data; the
			// item's Error is not logged.
			RemoveQR(r.SessionDir)
			slog.Info("whatsapp_pair_event", "event", item.Event)
			go drainQR(ctx, ch)
			switch item.Event {
			case whatsmeow.QRChannelSuccess.Event:
				return nil
			case whatsmeow.QRChannelTimeout.Event:
				return ErrPairTimeout
			default:
				return fmt.Errorf("%w: %s", ErrPairFailed, item.Event)
			}
		}
	}
}

// drainQR reads what is left on the channel so whatsmeow's event handler is
// never blocked on a send nobody reads.
func drainQR(ctx context.Context, ch <-chan whatsmeow.QRChannelItem) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-ch:
			if !ok {
				return
			}
		}
	}
}

// awaitPair blocks a pairing run until ctx ends or the QR outcome arrives. A
// failed outcome (timeout included) returns at once, so `context pair` exits
// non-zero instead of idling after the codes ran out. A success keeps the run
// alive until ctx ends (the --stay window), then returns nil.
func awaitPair(ctx context.Context, outcome <-chan error) error {
	select {
	case <-ctx.Done():
		return nil
	case err := <-outcome:
		if err != nil && ctx.Err() == nil {
			return err
		}
	}
	<-ctx.Done()
	return nil
}
