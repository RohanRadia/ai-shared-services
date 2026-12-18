package imap

import (
	"bufio"
	"net"
	"strings"
	"sync"
	"testing"

	goimap "github.com/emersion/go-imap"
	"github.com/emersion/go-imap/client"
)

// TestSentMailboxToleratesInvalidUTF7Name is the local proof that a mailbox
// whose name is not valid modified UTF-7 (observed as `list: utf7: invalid
// UTF-7` on iCloud LIST) does not fail Sent discovery. go-imap's Client.List
// still errors; our LIST handler keeps \Sent.
func TestSentMailboxToleratesInvalidUTF7Name(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var mu sync.Mutex
	var cmds []string
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			go serveUTF7List(c, &mu, &cmds)
		}
	}()

	dial := func(t *testing.T) *client.Client {
		t.Helper()
		conn, err := net.Dial("tcp", ln.Addr().String())
		if err != nil {
			t.Fatal(err)
		}
		c, err := client.New(conn)
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Login("user", "pass"); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = c.Logout() })
		return c
	}

	t.Run("library_list_fails", func(t *testing.T) {
		c := dial(t)
		ch := make(chan *goimap.MailboxInfo, 16)
		done := make(chan error, 1)
		go func() { done <- c.List("", "*", ch) }()
		for range ch {
		}
		if err := <-done; err == nil {
			t.Fatal("go-imap Client.List accepted an invalid UTF-7 mailbox name")
		} else if !strings.Contains(err.Error(), "utf7") {
			t.Fatalf("Client.List error = %v, want utf7", err)
		}
	})

	t.Run("sent_mailbox_finds_flagged", func(t *testing.T) {
		c := dial(t)
		name, err := SentMailbox(c, "Sent Messages")
		if err != nil {
			t.Fatalf("SentMailbox: %v", err)
		}
		if name != "Sent Messages" {
			t.Fatalf("SentMailbox = %q, want Sent Messages", name)
		}
	})

	mu.Lock()
	sawPlain := false
	for _, cmd := range cmds {
		f := strings.Fields(cmd)
		if len(f) >= 2 && strings.EqualFold(f[1], "LIST") {
			rest := strings.TrimSpace(cmd[len(f[0])+1+len(f[1]):])
			if rest == `"" "*"` {
				sawPlain = true
			} else if strings.Contains(rest, "(") || strings.Contains(strings.ToUpper(rest), "RETURN") {
				t.Errorf("LIST-EXTENDED issued: %q", cmd)
			}
		}
		up := strings.ToUpper(cmd)
		for _, bad := range []string{" SELECT ", " EXAMINE ", " CREATE "} {
			if strings.Contains(up, bad) || strings.HasSuffix(up, strings.TrimSpace(bad)) {
				// tag + verb at start
			}
		}
		if len(f) >= 2 {
			switch strings.ToUpper(f[1]) {
			case "SELECT", "EXAMINE", "CREATE":
				t.Errorf("forbidden command: %q", cmd)
			}
		}
	}
	mu.Unlock()
	if !sawPlain {
		t.Errorf("expected plain LIST \"\" \"*\", cmds=%v", cmds)
	}
}

func serveUTF7List(c net.Conn, mu *sync.Mutex, cmds *[]string) {
	defer c.Close()
	_, _ = c.Write([]byte("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN] ready\r\n"))
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimRight(line, "\r\n")
		mu.Lock()
		*cmds = append(*cmds, trimmed)
		mu.Unlock()
		f := strings.Fields(trimmed)
		if len(f) < 2 {
			continue
		}
		tag, verb := f[0], strings.ToUpper(f[1])
		switch verb {
		case "LOGIN", "LOGOUT":
			_, _ = c.Write([]byte(tag + " OK " + verb + " completed\r\n"))
			if verb == "LOGOUT" {
				return
			}
		case "LIST":
			rest := strings.TrimSpace(trimmed[len(tag)+1+len(f[1]):])
			if strings.Contains(rest, "(") || strings.Contains(strings.ToUpper(rest), "RETURN") {
				_, _ = c.Write([]byte(tag + " BAD LIST-EXTENDED not supported\r\n"))
				continue
			}
			// "Bad&Folder" is invalid modified UTF-7 (unescaped '&').
			_, _ = c.Write([]byte(
				`* LIST (\HasNoChildren) "/" "INBOX"` + "\r\n" +
					`* LIST (\HasNoChildren) "/" "Bad&Folder"` + "\r\n" +
					`* LIST (\HasNoChildren \Sent) "/" "Sent Messages"` + "\r\n" +
					tag + " OK LIST completed\r\n"))
		default:
			_, _ = c.Write([]byte(tag + " BAD forbidden\r\n"))
		}
	}
}
