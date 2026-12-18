package imap

import (
	"errors"
	"strings"

	goimap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
	"github.com/emersion/go-imap/commands"
	"github.com/emersion/go-imap/responses"
	"github.com/emersion/go-imap/utf7"
)

// listMailboxes issues a plain RFC 3501 LIST (never LIST-EXTENDED / RETURN)
// and returns every mailbox it can parse. A single name that is not valid
// modified UTF-7 is kept as the server's raw name and does not fail the
// whole LIST — iCloud has been observed to return at least one such name,
// which made go-imap's Client.List abort before \Sent could be chosen.
func listMailboxes(c *client.Client, ref, mailbox string) ([]*goimap.MailboxInfo, error) {
	ch := make(chan *goimap.MailboxInfo, 32)
	done := make(chan error, 1)
	go func() {
		defer close(ch)
		cmd := &commands.List{Reference: ref, Mailbox: mailbox}
		status, err := c.Execute(cmd, listTolerant{ch: ch})
		if err != nil {
			done <- err
			return
		}
		done <- status.Err()
	}()
	var out []*goimap.MailboxInfo
	for mi := range ch {
		out = append(out, mi)
	}
	return out, <-done
}

// listTolerant is a LIST response handler that skips only an unparsable
// mailbox (or keeps a name whose UTF-7 decode fails) instead of failing LIST.
type listTolerant struct {
	ch chan *goimap.MailboxInfo
}

func (r listTolerant) Handle(resp goimap.Resp) error {
	name, fields, ok := goimap.ParseNamedResp(resp)
	if !ok || !strings.EqualFold(name, "LIST") {
		return responses.ErrUnhandled
	}
	mbox := &goimap.MailboxInfo{}
	if err := parseMailboxInfoTolerant(mbox, fields); err != nil {
		return nil
	}
	r.ch <- mbox
	return nil
}

func parseMailboxInfoTolerant(info *goimap.MailboxInfo, fields []interface{}) error {
	if err := info.Parse(fields); err == nil {
		return nil
	}
	// Retry the same 3-field LIST shape, keeping the raw name when UTF-7 fails.
	if len(fields) < 3 {
		return errMailboxFields
	}
	attrs, err := goimap.ParseStringList(fields[0])
	if err != nil {
		return err
	}
	info.Attributes = attrs
	if delim, ok := fields[1].(string); ok {
		info.Delimiter = delim
	} else if fields[1] != nil {
		return errMailboxFields
	} else {
		info.Delimiter = ""
	}
	raw, err := goimap.ParseString(fields[2])
	if err != nil || raw == "" {
		return errMailboxFields
	}
	if decoded, err := utf7.Encoding.NewDecoder().String(raw); err == nil {
		info.Name = goimap.CanonicalMailboxName(decoded)
	} else {
		info.Name = goimap.CanonicalMailboxName(raw)
	}
	return nil
}

var errMailboxFields = errors.New("mailbox info needs at least 3 fields")
