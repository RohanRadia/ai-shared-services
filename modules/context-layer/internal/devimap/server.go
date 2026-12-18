// Package devimap is a small IMAP server with a fixed mailbox of fixture
// messages. docker compose and the end-to-end test use it so the real IMAP
// client can run without an Apple account.
package devimap

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"log"
	"net"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
	"github.com/emersion/go-imap/backend/backendutil"
	"github.com/emersion/go-imap/server"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/textproto"
)

const (
	// Username is the mailbox login used by docker compose and tests.
	Username = "owner@local"
	// Password is the mailbox password used by docker compose and tests.
	Password = "localdev"
)

// Listen starts the fixture server on addr (for example ":1143" or "127.0.0.1:0").
func Listen(addr string) (*server.Server, net.Listener, error) {
	be := newBackend(Username, Password)
	s := server.New(be)
	s.Addr = addr
	s.AllowInsecureAuth = true
	s.ErrorLog = log.New(io.Discard, "", 0)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	go func() { _ = s.Serve(ln) }()
	return s, ln, nil
}

type imapBackend struct {
	user string
	pass string
	box  *mailbox
}

func newBackend(user, pass string) *imapBackend {
	return &imapBackend{
		user: user,
		pass: pass,
		box: &mailbox{
			name:     "INBOX",
			messages: fixtureMessages(),
		},
	}
}

func (b *imapBackend) Login(_ *imap.ConnInfo, username, password string) (backend.User, error) {
	if username == b.user && password == b.pass {
		return &user{name: username, box: b.box}, nil
	}
	return nil, backend.ErrInvalidCredentials
}

type user struct {
	name string
	box  *mailbox
}

func (u *user) Username() string { return u.name }

func (u *user) ListMailboxes(subscribed bool) ([]backend.Mailbox, error) {
	if subscribed && !u.box.subscribed {
		return nil, nil
	}
	return []backend.Mailbox{u.box}, nil
}

func (u *user) GetMailbox(name string) (backend.Mailbox, error) {
	if name != u.box.name {
		return nil, backend.ErrNoSuchMailbox
	}
	return u.box, nil
}

func (u *user) CreateMailbox(string) error         { return errors.New("read only") }
func (u *user) DeleteMailbox(string) error         { return errors.New("read only") }
func (u *user) RenameMailbox(string, string) error { return errors.New("read only") }
func (u *user) Logout() error                      { return nil }

type mailbox struct {
	name       string
	subscribed bool
	messages   []*messageItem
}

func (m *mailbox) Name() string { return m.name }

func (m *mailbox) Info() (*imap.MailboxInfo, error) {
	return &imap.MailboxInfo{Name: m.name, Delimiter: "/"}, nil
}

func (m *mailbox) Status(items []imap.StatusItem) (*imap.MailboxStatus, error) {
	st := imap.NewMailboxStatus(m.name, items)
	st.Flags = []string{imap.SeenFlag}
	st.PermanentFlags = []string{`\*`}
	st.UnseenSeqNum = 0
	var max uint32
	for _, msg := range m.messages {
		if msg.uid > max {
			max = msg.uid
		}
	}
	for _, item := range items {
		switch item {
		case imap.StatusMessages:
			st.Messages = uint32(len(m.messages))
		case imap.StatusRecent:
			st.Recent = 0
		case imap.StatusUnseen:
			st.Unseen = 0
		case imap.StatusUidNext:
			st.UidNext = max + 1
		case imap.StatusUidValidity:
			st.UidValidity = 1
		}
	}
	return st, nil
}

func (m *mailbox) SetSubscribed(v bool) error { m.subscribed = v; return nil }
func (m *mailbox) Check() error               { return nil }

func (m *mailbox) ListMessages(uid bool, seqset *imap.SeqSet, items []imap.FetchItem, ch chan<- *imap.Message) error {
	defer close(ch)
	for i, msg := range m.messages {
		seq := uint32(i + 1)
		id := seq
		if uid {
			id = msg.uid
		}
		if seqset != nil && !seqset.Contains(id) {
			continue
		}
		fetched, err := msg.fetch(seq, items)
		if err != nil {
			return err
		}
		ch <- fetched
	}
	return nil
}

func (m *mailbox) SearchMessages(uid bool, criteria *imap.SearchCriteria) ([]uint32, error) {
	var ids []uint32
	for i, msg := range m.messages {
		seq := uint32(i + 1)
		ok, err := msg.match(seq, criteria)
		if err != nil || !ok {
			continue
		}
		if uid {
			ids = append(ids, msg.uid)
		} else {
			ids = append(ids, seq)
		}
	}
	return ids, nil
}

func (m *mailbox) CreateMessage([]string, time.Time, imap.Literal) error {
	return errors.New("read only")
}
func (m *mailbox) UpdateMessagesFlags(bool, *imap.SeqSet, imap.FlagsOp, []string) error {
	return nil
}
func (m *mailbox) CopyMessages(bool, *imap.SeqSet, string) error { return errors.New("read only") }
func (m *mailbox) Expunge() error                                { return nil }

type messageItem struct {
	uid  uint32
	date time.Time
	body []byte
}

func (m *messageItem) fetch(seq uint32, items []imap.FetchItem) (*imap.Message, error) {
	fetched := imap.NewMessage(seq, items)
	for _, item := range items {
		switch item {
		case imap.FetchEnvelope:
			hdr, _, _ := headerAndBody(m.body)
			fetched.Envelope, _ = backendutil.FetchEnvelope(hdr)
		case imap.FetchBody, imap.FetchBodyStructure:
			hdr, body, _ := headerAndBody(m.body)
			fetched.BodyStructure, _ = backendutil.FetchBodyStructure(hdr, body, item == imap.FetchBodyStructure)
		case imap.FetchFlags:
			fetched.Flags = []string{}
		case imap.FetchInternalDate:
			fetched.InternalDate = m.date
		case imap.FetchRFC822Size:
			fetched.Size = uint32(len(m.body))
		case imap.FetchUid:
			fetched.Uid = m.uid
		default:
			section, err := imap.ParseBodySectionName(item)
			if err != nil {
				break
			}
			body := bufio.NewReader(bytes.NewReader(m.body))
			hdr, err := textproto.ReadHeader(body)
			if err != nil {
				return nil, err
			}
			lit, err := backendutil.FetchBodySection(hdr, body, section)
			if err != nil {
				return nil, err
			}
			fetched.Body[section] = lit
		}
	}
	return fetched, nil
}

func (m *messageItem) match(seq uint32, c *imap.SearchCriteria) (bool, error) {
	e, err := message.Read(bytes.NewReader(m.body))
	if err != nil {
		return false, err
	}
	return backendutil.Match(e, seq, m.uid, m.date, nil, c)
}

func headerAndBody(raw []byte) (textproto.Header, io.Reader, error) {
	body := bufio.NewReader(bytes.NewReader(raw))
	hdr, err := textproto.ReadHeader(body)
	return hdr, body, err
}

func fixtureMessages() []*messageItem {
	type row struct {
		uid  uint32
		date time.Time
		raw  string
	}
	rows := []row{
		{
			uid:  1,
			date: time.Date(2026, 11, 18, 14, 10, 0, 0, time.UTC),
			raw: "From: Anand Shah <anand@example.com>\r\n" +
				"To: Context Owner <owner@example.com>\r\n" +
				"Subject: Loft project allocation\r\n" +
				"Date: Wed, 18 Nov 2026 14:10:00 +0000\r\n" +
				"Message-ID: <loft-1@example.com>\r\n" +
				"Content-Type: text/plain; charset=utf-8\r\n" +
				"\r\n" +
				"Please allocate someone to the loft project this week. I will follow up if I do not hear back.\r\n",
		},
		{
			uid:  2,
			date: time.Date(2026, 11, 18, 15, 2, 0, 0, time.UTC),
			raw: "From: Context Owner <owner@example.com>\r\n" +
				"To: Anand Shah <anand@example.com>\r\n" +
				"Subject: Re: Loft project allocation\r\n" +
				"Date: Wed, 18 Nov 2026 15:02:00 +0000\r\n" +
				"Message-ID: <loft-2@example.com>\r\n" +
				"In-Reply-To: <loft-1@example.com>\r\n" +
				"References: <loft-1@example.com>\r\n" +
				"Content-Type: text/plain; charset=utf-8\r\n" +
				"\r\n" +
				"I asked the team manager to allocate someone to the loft project.\r\n",
		},
		{
			uid:  3,
			date: time.Date(2026, 11, 19, 9, 0, 0, 0, time.UTC),
			raw: "From: Hotel Loyalty <points@hotel.example>\r\n" +
				"To: Context Owner <owner@example.com>\r\n" +
				"Subject: Your points refund is still pending\r\n" +
				"Date: Thu, 19 Nov 2026 09:00:00 +0000\r\n" +
				"Message-ID: <hotel-points@example.com>\r\n" +
				"Content-Type: text/plain; charset=utf-8\r\n" +
				"\r\n" +
				"The points refund from last year's stay has not been applied. Reply to chase it.\r\n",
		},
	}
	out := make([]*messageItem, len(rows))
	for i, row := range rows {
		out[i] = &messageItem{uid: row.uid, date: row.date, body: []byte(row.raw)}
	}
	return out
}
