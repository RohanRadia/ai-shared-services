// Package sentcopy is the one place the IMAP APPEND command is issued (MS-11).
//
// The mail dispatcher (internal/maildispatch, inert by default) files the exact
// bytes it submitted in the Sent folder. That is the only write this program
// ever makes to the mailbox. It lives in its own package so the ingest reader
// (internal/sources/imap) does not import it and cannot reach it; the fitness
// test TestMS11AppendIsIsolated allows APPEND only in this file and an import of
// this package only from internal/maildispatch.
package sentcopy

import (
	"fmt"
	"io"
	"time"

	goimap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

// AppendSent files the exact submitted bytes in the Sent folder, flagged \Seen.
func AppendSent(c *client.Client, mailbox string, raw []byte, at time.Time) error {
	lit := &literal{b: raw}
	if err := c.Append(mailbox, []string{goimap.SeenFlag}, at, lit); err != nil {
		return fmt.Errorf("append: %w", err)
	}
	return nil
}

type literal struct {
	b   []byte
	off int
}

func (l *literal) Len() int { return len(l.b) }
func (l *literal) Read(p []byte) (int, error) {
	if l.off >= len(l.b) {
		return 0, io.EOF
	}
	n := copy(p, l.b[l.off:])
	l.off += n
	return n, nil
}
