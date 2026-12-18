package mailfake

import (
	"bytes"
	"net"
	"strconv"
	"strings"
	"sync"
)

// Command recording (MS-11 AC6). The fake sees every command line a client
// sends, so a test can assert that a read-only reader issued nothing but
// read-only commands. Only the verb is kept (never arguments, so a mailbox or a
// message cannot leak into a test log).

type cmdLog struct {
	mu     sync.Mutex
	cmds   []string
	dropOn string // DropOn: close the connection on this verb
}

func (l *cmdLog) add(v string) {
	l.mu.Lock()
	l.cmds = append(l.cmds, v)
	l.mu.Unlock()
}

// Commands returns every command verb received, in order, upper case. A UID
// command is recorded as "UID FETCH", "UID SEARCH", "UID STORE" and so on.
func (s *IMAPServer) Commands() []string {
	s.log.mu.Lock()
	defer s.log.mu.Unlock()
	return append([]string(nil), s.log.cmds...)
}

// CountCommand counts the received commands equal to verb (upper case).
func (s *IMAPServer) CountCommand(verb string) int {
	n := 0
	for _, c := range s.Commands() {
		if c == verb {
			n++
		}
	}
	return n
}

// ResetCommands clears the record.
func (s *IMAPServer) ResetCommands() {
	s.log.mu.Lock()
	s.log.cmds = nil
	s.log.mu.Unlock()
}

type recListener struct {
	net.Listener
	log *cmdLog
}

func (l recListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &recConn{Conn: c, log: l.log}, nil
}

// recConn parses the client's byte stream into lines, skipping the body of a
// literal ("{n}" or "{n+}" at the end of a line), and records each tagged
// command's verb.
type recConn struct {
	net.Conn
	log  *cmdLog
	buf  []byte
	skip int
}

func (c *recConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.feed(p[:n])
	}
	return n, err
}

func (c *recConn) feed(b []byte) {
	for len(b) > 0 {
		if c.skip > 0 {
			k := min(c.skip, len(b))
			c.skip -= k
			b = b[k:]
			continue
		}
		i := bytes.IndexByte(b, '\n')
		if i < 0 {
			c.buf = append(c.buf, b...)
			return
		}
		line := append(c.buf, b[:i]...)
		c.buf = nil
		b = b[i+1:]
		line = bytes.TrimRight(line, "\r")
		if n, ok := literalLen(line); ok {
			c.skip = n
		}
		c.record(string(line))
	}
}

// literalLen reports the size announced by a trailing {n} or {n+}.
func literalLen(line []byte) (int, bool) {
	if len(line) < 3 || line[len(line)-1] != '}' {
		return 0, false
	}
	i := bytes.LastIndexByte(line, '{')
	if i < 0 {
		return 0, false
	}
	num := strings.TrimSuffix(string(line[i+1:len(line)-1]), "+")
	n, err := strconv.Atoi(num)
	return n, err == nil && n >= 0
}

func (c *recConn) record(line string) {
	f := strings.Fields(line)
	if len(f) < 2 {
		return // untagged continuation such as DONE
	}
	verb := strings.ToUpper(f[1])
	if verb == "UID" && len(f) > 2 {
		verb = "UID " + strings.ToUpper(f[2])
	}
	for _, r := range verb {
		if (r < 'A' || r > 'Z') && r != ' ' {
			return // a literal line or SASL data, not a command
		}
	}
	c.log.add(verb)
	c.log.mu.Lock()
	drop := c.log.dropOn != "" && c.log.dropOn == verb
	c.log.mu.Unlock()
	if drop {
		_ = c.Conn.Close()
	}
}
