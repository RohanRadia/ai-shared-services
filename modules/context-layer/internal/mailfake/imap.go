package mailfake

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"log"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap"
	"github.com/emersion/go-imap/backend"
	"github.com/emersion/go-imap/backend/backendutil"
	"github.com/emersion/go-imap/server"
	"github.com/emersion/go-message"
	"github.com/emersion/go-message/textproto"
)

// IMAP login used by the fake.
const (
	IMAPUser = "owner@fake.invalid"
	IMAPPass = "fake-imap-password"
)

// Mailbox names. The Sent folder is advertised with the \Sent special-use
// attribute, as iCloud does for "Sent Messages".
const (
	Inbox = "INBOX"
	Sent  = "Sent Messages"
)

// IMAPServer is a loopback IMAP server with INBOX and a Sent folder.
type IMAPServer struct {
	srv *server.Server
	ln  net.Listener
	be  *imapBackend
	log *cmdLog
}

type imapBackend struct {
	mu        sync.Mutex
	boxes     map[string]*box
	order     []string
	logins    int
	appends   int
	selects   map[string]int
	rejectAll bool
	// user and pass are the one accepted login (IMAPUser / IMAPPass unless SetLogin).
	user, pass string
	// Failure hooks (Round 104 Sent-copy tests).
	failList, failAppend, failSearch bool
}

type box struct {
	name        string
	attrs       []string
	uidValidity uint32
	nextUID     uint32
	msgs        []*msg
}

type msg struct {
	uid   uint32
	date  time.Time
	flags []string
	body  []byte
	// hidden: SEARCH lists the message but FETCH never returns it, which is how
	// a "poison" UID looks to the puller (test hook, see HideFromFetch).
	hidden bool
}

// StartIMAP starts the server on 127.0.0.1 with empty mailboxes.
func StartIMAP() (*IMAPServer, error) {
	be := &imapBackend{boxes: map[string]*box{}, selects: map[string]int{}, user: IMAPUser, pass: IMAPPass}
	be.add(Inbox, nil)
	be.add(Sent, []string{`\Sent`})
	s := server.New(be)
	s.AllowInsecureAuth = true
	s.ErrorLog = log.New(io.Discard, "", 0)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	lg := &cmdLog{}
	go func() { _ = s.Serve(recListener{Listener: ln, log: lg}) }()
	return &IMAPServer{srv: s, ln: ln, be: be, log: lg}, nil
}

func (b *imapBackend) add(name string, attrs []string) {
	b.boxes[name] = &box{name: name, attrs: attrs, uidValidity: 1, nextUID: 1}
	b.order = append(b.order, name)
}

// Addr is the host:port to dial.
func (s *IMAPServer) Addr() string { return s.ln.Addr().String() }

// Close stops the server.
func (s *IMAPServer) Close() { _ = s.srv.Close() }

// Deliver adds a message to a mailbox, as if the server filed it, and returns its UID.
func (s *IMAPServer) Deliver(mailbox string, raw []byte, at time.Time) uint32 {
	return s.be.deliver(mailbox, raw, at, nil)
}

func (b *imapBackend) deliver(mailbox string, raw []byte, at time.Time, flags []string) uint32 {
	b.mu.Lock()
	defer b.mu.Unlock()
	bx := b.boxes[mailbox]
	if bx == nil {
		return 0
	}
	if at.IsZero() {
		at = time.Now()
	}
	m := &msg{uid: bx.nextUID, date: at, flags: flags, body: append([]byte(nil), raw...)}
	bx.nextUID++
	bx.msgs = append(bx.msgs, m)
	return m.uid
}

// AddMailbox creates a folder with the given LIST attributes (\Archive, \Junk,
// \Noselect, ...). A folder that already exists is left alone.
func (s *IMAPServer) AddMailbox(name string, attrs ...string) {
	s.be.mu.Lock()
	defer s.be.mu.Unlock()
	if _, ok := s.be.boxes[name]; !ok {
		s.be.add(name, attrs)
	}
}

// HideFromFetch makes UID FETCH skip the message while SEARCH still lists it.
func (s *IMAPServer) HideFromFetch(mailbox string, uid uint32) {
	s.be.mu.Lock()
	defer s.be.mu.Unlock()
	if bx := s.be.boxes[mailbox]; bx != nil {
		for _, m := range bx.msgs {
			if m.uid == uid {
				m.hidden = true
			}
		}
	}
}

// DeliverFlags is Deliver with message flags (\Seen, \Flagged, a keyword).
func (s *IMAPServer) DeliverFlags(mailbox string, raw []byte, at time.Time, flags ...string) uint32 {
	return s.be.deliver(mailbox, raw, at, append([]string(nil), flags...))
}

// Flags returns a copy of the flags of one message, and whether it exists.
func (s *IMAPServer) Flags(mailbox string, uid uint32) ([]string, bool) {
	s.be.mu.Lock()
	defer s.be.mu.Unlock()
	if bx := s.be.boxes[mailbox]; bx != nil {
		for _, m := range bx.msgs {
			if m.uid == uid {
				return append([]string{}, m.flags...), true
			}
		}
	}
	return nil, false
}

// Mailboxes lists the folder names in creation order.
func (s *IMAPServer) Mailboxes() []string {
	s.be.mu.Lock()
	defer s.be.mu.Unlock()
	return append([]string(nil), s.be.order...)
}

// Appends is the number of IMAP APPEND commands received.
func (s *IMAPServer) Appends() int { s.be.mu.Lock(); defer s.be.mu.Unlock(); return s.be.appends }

// Count is the number of messages in a mailbox.
func (s *IMAPServer) Count(mailbox string) int {
	s.be.mu.Lock()
	defer s.be.mu.Unlock()
	if bx := s.be.boxes[mailbox]; bx != nil {
		return len(bx.msgs)
	}
	return 0
}

// Logins is the number of LOGIN commands received.
func (s *IMAPServer) Logins() int { s.be.mu.Lock(); defer s.be.mu.Unlock(); return s.be.logins }

// Raw returns a copy of the stored message with this UID, or nil.
func (s *IMAPServer) Raw(mailbox string, uid uint32) []byte {
	s.be.mu.Lock()
	defer s.be.mu.Unlock()
	if bx := s.be.boxes[mailbox]; bx != nil {
		for _, m := range bx.msgs {
			if m.uid == uid {
				return append([]byte(nil), m.body...)
			}
		}
	}
	return nil
}

// ResetMailbox simulates a UIDVALIDITY change: the messages are kept, renumbered
// from 1, under a new UIDVALIDITY.
func (s *IMAPServer) ResetMailbox(mailbox string, newValidity uint32) {
	s.be.mu.Lock()
	defer s.be.mu.Unlock()
	bx := s.be.boxes[mailbox]
	if bx == nil {
		return
	}
	bx.uidValidity = newValidity
	for i, m := range bx.msgs {
		m.uid = uint32(i + 1)
	}
	bx.nextUID = uint32(len(bx.msgs) + 1)
}

// SetLoginRejected makes every LOGIN fail (to exercise the shared breaker).
func (s *IMAPServer) SetLoginRejected(v bool) {
	s.be.mu.Lock()
	s.be.rejectAll = v
	s.be.mu.Unlock()
}

// SetLogin replaces the one accepted login (default IMAPUser / IMAPPass), so a
// test can make the fake accept only a different credential.
func (s *IMAPServer) SetLogin(user, pass string) {
	s.be.mu.Lock()
	s.be.user, s.be.pass = user, pass
	s.be.mu.Unlock()
}

// SetMailboxAttrs replaces the LIST attributes of an existing folder (for
// example to drop \Sent from "Sent Messages").
func (s *IMAPServer) SetMailboxAttrs(name string, attrs ...string) {
	s.be.mu.Lock()
	defer s.be.mu.Unlock()
	if bx := s.be.boxes[name]; bx != nil {
		bx.attrs = append([]string(nil), attrs...)
	}
}

// RemoveMailbox deletes a folder and its messages.
func (s *IMAPServer) RemoveMailbox(name string) {
	s.be.mu.Lock()
	defer s.be.mu.Unlock()
	if _, ok := s.be.boxes[name]; !ok {
		return
	}
	delete(s.be.boxes, name)
	kept := s.be.order[:0]
	for _, n := range s.be.order {
		if n != name {
			kept = append(kept, n)
		}
	}
	s.be.order = kept
}

// SetFailures makes LIST, APPEND or SEARCH answer NO.
func (s *IMAPServer) SetFailures(list, appendNO, search bool) {
	s.be.mu.Lock()
	s.be.failList, s.be.failAppend, s.be.failSearch = list, appendNO, search
	s.be.mu.Unlock()
}

// DropOn closes the client's connection as soon as a command with this verb
// (upper case, for example "APPEND") is received. Empty turns it off.
func (s *IMAPServer) DropOn(verb string) {
	s.log.mu.Lock()
	s.log.dropOn = verb
	s.log.mu.Unlock()
}

func (b *imapBackend) Login(_ *imap.ConnInfo, username, password string) (backend.User, error) {
	b.mu.Lock()
	b.logins++
	rej := b.rejectAll
	user, pass := b.user, b.pass
	b.mu.Unlock()
	if rej || username != user || password != pass {
		return nil, backend.ErrInvalidCredentials
	}
	return &imapUser{b: b}, nil
}

type imapUser struct{ b *imapBackend }

func (u *imapUser) Username() string { return IMAPUser }

func (u *imapUser) ListMailboxes(subscribed bool) ([]backend.Mailbox, error) {
	u.b.mu.Lock()
	defer u.b.mu.Unlock()
	if u.b.failList {
		return nil, errors.New("list failed")
	}
	var out []backend.Mailbox
	for _, n := range u.b.order {
		out = append(out, &imapBox{b: u.b, name: n})
	}
	return out, nil
}

func (u *imapUser) GetMailbox(name string) (backend.Mailbox, error) {
	u.b.mu.Lock()
	defer u.b.mu.Unlock()
	bx, ok := u.b.boxes[name]
	if !ok {
		return nil, backend.ErrNoSuchMailbox
	}
	for _, a := range bx.attrs {
		if strings.EqualFold(a, `\Noselect`) || strings.EqualFold(a, `\NonExistent`) {
			return nil, backend.ErrNoSuchMailbox
		}
	}
	u.b.selects[name]++
	return &imapBox{b: u.b, name: name}, nil
}

func (u *imapUser) CreateMailbox(string) error         { return errors.New("read only") }
func (u *imapUser) DeleteMailbox(string) error         { return errors.New("read only") }
func (u *imapUser) RenameMailbox(string, string) error { return errors.New("read only") }
func (u *imapUser) Logout() error                      { return nil }

type imapBox struct {
	b    *imapBackend
	name string
}

func (m *imapBox) Name() string { return m.name }

func (m *imapBox) Info() (*imap.MailboxInfo, error) {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	return &imap.MailboxInfo{Name: m.name, Delimiter: "/", Attributes: m.b.boxes[m.name].attrs}, nil
}

func (m *imapBox) Status(items []imap.StatusItem) (*imap.MailboxStatus, error) {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	bx := m.b.boxes[m.name]
	st := imap.NewMailboxStatus(m.name, items)
	st.Flags = []string{imap.SeenFlag}
	st.PermanentFlags = []string{`\*`}
	for _, it := range items {
		switch it {
		case imap.StatusMessages:
			st.Messages = uint32(len(bx.msgs))
		case imap.StatusUidNext:
			st.UidNext = bx.nextUID
		case imap.StatusUidValidity:
			st.UidValidity = bx.uidValidity
		}
	}
	return st, nil
}

func (m *imapBox) SetSubscribed(bool) error { return nil }
func (m *imapBox) Check() error             { return nil }

func (m *imapBox) snapshot() []*msg {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	return append([]*msg(nil), m.b.boxes[m.name].msgs...)
}

func (m *imapBox) ListMessages(uid bool, seqset *imap.SeqSet, items []imap.FetchItem, ch chan<- *imap.Message) error {
	defer close(ch)
	for i, mm := range m.snapshot() {
		seq := uint32(i + 1)
		id := seq
		if uid {
			id = mm.uid
		}
		if seqset != nil && !seqset.Contains(id) {
			continue
		}
		if mm.hidden {
			continue
		}
		f, err := mm.fetch(seq, items)
		if err != nil {
			return err
		}
		ch <- f
	}
	return nil
}

func (m *imapBox) SearchMessages(uid bool, c *imap.SearchCriteria) ([]uint32, error) {
	m.b.mu.Lock()
	fail := m.b.failSearch
	m.b.mu.Unlock()
	if fail {
		return nil, errors.New("search failed")
	}
	var ids []uint32
	for i, mm := range m.snapshot() {
		seq := uint32(i + 1)
		e, err := message.Read(bytes.NewReader(mm.body))
		if err != nil && !message.IsUnknownCharset(err) {
			continue
		}
		ok, err := backendutil.Match(e, seq, mm.uid, mm.date, mm.flags, c)
		if err != nil || !ok {
			continue
		}
		if uid {
			ids = append(ids, mm.uid)
		} else {
			ids = append(ids, seq)
		}
	}
	return ids, nil
}

func (m *imapBox) CreateMessage(flags []string, date time.Time, body imap.Literal) error {
	raw, err := io.ReadAll(body)
	if err != nil {
		return err
	}
	m.b.mu.Lock()
	m.b.appends++
	fail := m.b.failAppend
	m.b.mu.Unlock()
	if fail {
		return errors.New("append refused")
	}
	m.b.deliver(m.name, raw, date, flags)
	return nil
}

// UpdateMessagesFlags applies a STORE for real, so a test that asserts flags are
// unchanged is not passing only because the fake ignores the command.
func (m *imapBox) UpdateMessagesFlags(uid bool, seqset *imap.SeqSet, op imap.FlagsOp, flags []string) error {
	m.b.mu.Lock()
	defer m.b.mu.Unlock()
	for i, mm := range m.b.boxes[m.name].msgs {
		id := uint32(i + 1)
		if uid {
			id = mm.uid
		}
		if seqset != nil && !seqset.Contains(id) {
			continue
		}
		mm.flags = backendutil.UpdateFlags(mm.flags, op, flags)
	}
	return nil
}
func (m *imapBox) CopyMessages(bool, *imap.SeqSet, string) error { return errors.New("read only") }
func (m *imapBox) Expunge() error                                { return nil }

func (mm *msg) fetch(seq uint32, items []imap.FetchItem) (*imap.Message, error) {
	f := imap.NewMessage(seq, items)
	for _, item := range items {
		switch item {
		case imap.FetchEnvelope:
			hdr, _, _ := splitHeader(mm.body)
			f.Envelope, _ = backendutil.FetchEnvelope(hdr)
		case imap.FetchBody, imap.FetchBodyStructure:
			hdr, body, _ := splitHeader(mm.body)
			f.BodyStructure, _ = backendutil.FetchBodyStructure(hdr, body, item == imap.FetchBodyStructure)
		case imap.FetchFlags:
			f.Flags = append([]string{}, mm.flags...)
		case imap.FetchInternalDate:
			f.InternalDate = mm.date
		case imap.FetchRFC822Size:
			f.Size = uint32(len(mm.body))
		case imap.FetchUid:
			f.Uid = mm.uid
		default:
			section, err := imap.ParseBodySectionName(item)
			if err != nil {
				break
			}
			r := bufio.NewReader(bytes.NewReader(mm.body))
			hdr, err := textproto.ReadHeader(r)
			if err != nil {
				return nil, err
			}
			lit, err := backendutil.FetchBodySection(hdr, r, section)
			if err != nil {
				return nil, err
			}
			f.Body[section] = lit
		}
	}
	return f, nil
}

func splitHeader(raw []byte) (textproto.Header, io.Reader, error) {
	r := bufio.NewReader(bytes.NewReader(raw))
	h, err := textproto.ReadHeader(r)
	return h, r, err
}

// HeaderValue returns one header of a raw message (a test helper).
func HeaderValue(raw []byte, name string) string {
	e, err := message.Read(bytes.NewReader(raw))
	if err != nil && !message.IsUnknownCharset(err) {
		return ""
	}
	return strings.TrimSpace(e.Header.Get(name))
}

// Remove drops a message from a folder, as iCloud does when the owner deletes
// it or moves it away (fixture side: it is not an IMAP command the reader sends).
func (s *IMAPServer) Remove(mailbox string, uid uint32) bool {
	s.be.mu.Lock()
	defer s.be.mu.Unlock()
	bx := s.be.boxes[mailbox]
	if bx == nil {
		return false
	}
	for i, m := range bx.msgs {
		if m.uid == uid {
			bx.msgs = append(bx.msgs[:i:i], bx.msgs[i+1:]...)
			return true
		}
	}
	return false
}

// Move removes a message from one folder and delivers the same bytes to
// another, returning the new UID (0 if the source message or folder is absent).
func (s *IMAPServer) Move(from string, uid uint32, to string) uint32 {
	raw := s.Raw(from, uid)
	if raw == nil || !s.Remove(from, uid) {
		return 0
	}
	return s.be.deliver(to, raw, time.Now(), nil)
}
