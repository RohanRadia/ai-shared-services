package maildispatch_test

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/example-org/ai-context-layer/internal/attach"
	"github.com/example-org/ai-context-layer/internal/maildispatch"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// TestR106SentCopyScrubber verifies that ScrubSentCopyErr strips email
// addresses, quoted strings, literal {N} payloads, mailbox names, explicit
// sensitive tokens, and tokens longer than 40 characters, flattening to one
// line truncated to at most 200 bytes.
func TestR106SentCopyScrubber(t *testing.T) {
	longTok := strings.Repeat("Z", 45)
	shortTok := "SHORT_CODE_OK"
	rawErr := errors.New(
		`append: NO [TRYCREATE] user owner@example.com pass super-secret-pw ` +
			`mailbox "Sent Messages" also 'single-secret' unquoted Sent Messages ` +
			`msg <mid-1234@example.com> ` + shortTok + ` ` + longTok +
			" {512}\r\nSubject: Private Subject\r\n\r\nSecret body bytes",
	)
	got := maildispatch.ScrubSentCopyErr(rawErr, "owner@example.com", "super-secret-pw", "<mid-1234@example.com>", "Sent Messages")
	if len(got) > 200 {
		t.Fatalf("scrubbed length %d > 200: %q", len(got), got)
	}
	if strings.ContainsAny(got, "\r\n") {
		t.Fatalf("scrubbed err has newline: %q", got)
	}
	for _, forbidden := range []string{
		"owner@example.com",
		"super-secret-pw",
		"Sent Messages",
		"single-secret",
		"mid-1234",
		longTok,
		"Private Subject",
		"Secret body",
	} {
		if strings.Contains(got, forbidden) {
			t.Errorf("scrubbed err leaked %q in %q", forbidden, got)
		}
	}
	if !strings.Contains(got, shortTok) {
		t.Errorf("expected short non-sensitive token %q to survive in %q", shortTok, got)
	}
	if !strings.Contains(got, "{literal}") {
		t.Errorf("expected literal placeholder in %q", got)
	}

	// Verify truncation at 200 bytes on very long error text.
	huge := errors.New(strings.Repeat("word ", 100))
	trunc := maildispatch.ScrubSentCopyErr(huge)
	if len(trunc) > 200 {
		t.Fatalf("truncated len = %d > 200", len(trunc))
	}
}

// icloudScriptedIMAP is a test-local loopback IMAP server speaking the exact
// iCloud wire shapes from Round 105/106:
//   - CAPABILITY without SPECIAL-USE or XLIST
//   - Plain LIST "" "*" returning INBOX, Sent Messages, Drafts
//   - Answers BAD to any LIST with a parenthesized selection/RETURN option
//   - Answers BAD to any SELECT, EXAMINE, or CREATE
//   - Records every raw command line and every APPENDed literal byte slice.
type icloudScriptedIMAP struct {
	ln net.Listener

	mu           sync.Mutex
	conns        []net.Conn
	cmds         []string // raw client command lines (trimmed CRLF)
	appended     [][]byte
	appendBox    []string
	listLines    []string
	listBAD      bool
	capBAD       bool
	appendNO     string // if non-empty, reply "<tag> NO <appendNO>"
	loginErrText string // if non-empty, reject LOGIN with "<tag> NO <loginErrText>"
}

func startICloudScriptedIMAP(t *testing.T, mutate func(*icloudScriptedIMAP)) *icloudScriptedIMAP {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &icloudScriptedIMAP{
		ln: ln,
		listLines: []string{
			`* LIST (\HasNoChildren) "/" "INBOX"`,
			`* LIST (\HasNoChildren \Sent) "/" "Sent Messages"`,
			`* LIST (\HasNoChildren \Drafts) "/" "Drafts"`,
		},
	}
	if mutate != nil {
		mutate(s)
	}
	t.Cleanup(func() {
		_ = ln.Close()
		s.mu.Lock()
		for _, c := range s.conns {
			_ = c.Close()
		}
		s.mu.Unlock()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, c)
			s.mu.Unlock()
			go s.serve(c)
		}
	}()
	return s
}

func (s *icloudScriptedIMAP) addr() string { return s.ln.Addr().String() }

func (s *icloudScriptedIMAP) snapshot() (cmds []string, appended [][]byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cmds = append([]string(nil), s.cmds...)
	for _, b := range s.appended {
		appended = append(appended, append([]byte(nil), b...))
	}
	return cmds, appended
}

var reLiteralSize = regexp.MustCompile(`\{(\d+)\+?\}$`)

func (s *icloudScriptedIMAP) serve(c net.Conn) {
	defer c.Close()
	w := func(msg string) { _, _ = c.Write([]byte(msg)) }
	// CAPABILITY without SPECIAL-USE or XLIST (iCloud shape).
	w("* OK [CAPABILITY IMAP4rev1 AUTH=PLAIN UIDPLUS] iCloud IMAP ready\r\n")
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		trimmed := strings.TrimRight(line, "\r\n")
		s.mu.Lock()
		s.cmds = append(s.cmds, trimmed)
		listLines := append([]string(nil), s.listLines...)
		listBAD := s.listBAD
		capBAD := s.capBAD
		appendNO := s.appendNO
		loginErr := s.loginErrText
		s.mu.Unlock()

		f := strings.Fields(trimmed)
		if len(f) < 2 {
			continue
		}
		tag := f[0]
		verb := strings.ToUpper(f[1])
		rest := strings.TrimSpace(trimmed[len(tag)+1+len(f[1]):])

		switch verb {
		case "CAPABILITY":
			if capBAD {
				w(tag + " BAD capability error\r\n")
			} else {
				w("* CAPABILITY IMAP4rev1 AUTH=PLAIN UIDPLUS\r\n" + tag + " OK CAPABILITY completed\r\n")
			}
		case "LOGIN":
			if loginErr != "" {
				w(tag + " NO " + loginErr + "\r\n")
			} else {
				w(tag + " OK LOGIN completed\r\n")
			}
		case "LIST":
			// Answer BAD to any LIST with a parenthesized selection or RETURN option.
			upperRest := strings.ToUpper(rest)
			if strings.Contains(rest, "(") || strings.Contains(upperRest, "RETURN") {
				w(tag + " BAD LIST-EXTENDED not supported\r\n")
				continue
			}
			if listBAD {
				w(tag + " BAD LIST failed for \"Sent Messages\" user owner@example.invalid\r\n")
				continue
			}
			for _, ll := range listLines {
				w(ll + "\r\n")
			}
			w(tag + " OK LIST completed\r\n")
		case "SELECT", "EXAMINE", "CREATE":
			w(tag + " BAD " + verb + " forbidden\r\n")
		case "APPEND":
			m := reLiteralSize.FindStringSubmatch(trimmed)
			if len(m) != 2 {
				w(tag + " BAD missing literal\r\n")
				continue
			}
			n, _ := strconv.Atoi(m[1])
			w("+ Ready for literal data\r\n")
			buf := make([]byte, n)
			if _, err := io.ReadFull(r, buf); err != nil {
				return
			}
			// Read the trailing CRLF after the literal.
			if _, err := r.ReadString('\n'); err != nil {
				return
			}
			if appendNO != "" {
				w(tag + " NO " + appendNO + "\r\n")
				continue
			}
			s.mu.Lock()
			s.appended = append(s.appended, buf)
			s.mu.Unlock()
			w(tag + " OK APPEND completed\r\n")
		case "LOGOUT":
			w("* BYE Logging out\r\n" + tag + " OK LOGOUT completed\r\n")
			return
		default:
			w(tag + " BAD unknown command\r\n")
		}
	}
}

func assertICloudWireInvariants(t *testing.T, cmds []string, wantAppend bool) {
	t.Helper()
	var sawPlainList, sawAppend bool
	reAppendLine := regexp.MustCompile(`^\S+ APPEND "Sent Messages" \(\\Seen\) "[^"]+" \{\d+\}$`)
	for _, cmd := range cmds {
		f := strings.Fields(cmd)
		if len(f) < 2 {
			continue
		}
		verb := strings.ToUpper(f[1])
		switch verb {
		case "SELECT", "EXAMINE", "CREATE":
			t.Errorf("forbidden command issued on send-time path: %q", cmd)
		case "LIST":
			rest := strings.TrimSpace(cmd[len(f[0])+1+len(f[1]):])
			if rest != `"" "*"` {
				t.Errorf("LIST command = %q, want exact `LIST \"\" \"*\"`", cmd)
			}
			sawPlainList = true
		case "APPEND":
			if !reAppendLine.MatchString(cmd) {
				t.Errorf("APPEND wire shape = %q, want `APPEND \"Sent Messages\" (\\Seen) \"<date>\" {N}`", cmd)
			}
			sawAppend = true
		}
	}
	if !sawPlainList {
		t.Errorf("expected plain LIST \"\" \"*\", got cmds=%v", cmds)
	}
	if wantAppend && !sawAppend {
		t.Errorf("expected APPEND command, got cmds=%v", cmds)
	}
}

// TestR106SentCopyiCloudWireShapes verifies the Round 106 Sent-copy fix against
// the exact iCloud wire shapes:
//   - flagged \Sent
//   - no \Sent flag, matched by name "Sent Messages"
//   - LIST BAD -> direct APPEND to "Sent Messages" succeeds (result=appended)
//   - APPEND NO [TRYCREATE] -> fails with class=append (never CREATE, row stays sent,
//     SMTP not retried, channel not tripped, shared breaker untouched)
//   - S-AC7: attachment + inline MIME bytes appended byte-identical to SMTP bytes
//   - No log line contains credential, address, Message-ID, subject, body, filename, CID, staging_id or part hash.
func TestR106SentCopyiCloudWireShapes(t *testing.T) {
	t.Run("flagged_sent", func(t *testing.T) {
		logs := testutil.CaptureLogs(t)
		srv := startICloudScriptedIMAP(t, nil)
		e, lm := sentCopyEnv(t)
		lm.Host, lm.Port = splitAddr(srv.addr())
		e.enable()
		d := e.approved()

		r := e.sendOne()
		if r.SentCopy != string(maildispatch.SentCopyAppended) {
			t.Fatalf("SentCopy = %q, want appended", r.SentCopy)
		}
		cmds, appended := srv.snapshot()
		assertICloudWireInvariants(t, cmds, true)
		if len(appended) != 1 || !bytes.Equal(appended[0], e.row(d.ID).raw) {
			t.Fatalf("appended bytes count=%d mismatch submitted raw_mime", len(appended))
		}
		e.assertSentUntouched(d.ID, nil)
		mid := strings.Trim(e.row(d.ID).provider, "<>")
		testutil.AssertNoIdentifiers(t, "flagged_sent logs", logs.String(),
			rcpt, sender, smtpPass, bodyText, subjectTx, mid, "Sent Messages")
	})

	t.Run("no_flag_by_name", func(t *testing.T) {
		srv := startICloudScriptedIMAP(t, func(s *icloudScriptedIMAP) {
			s.listLines = []string{
				`* LIST (\HasNoChildren) "/" "INBOX"`,
				`* LIST (\HasNoChildren) "/" "Sent Messages"`,
				`* LIST (\HasNoChildren) "/" "Drafts"`,
			}
		})
		e, lm := sentCopyEnv(t)
		lm.Host, lm.Port = splitAddr(srv.addr())
		e.enable()
		d := e.approved()

		r := e.sendOne()
		if r.SentCopy != string(maildispatch.SentCopyAppended) {
			t.Fatalf("SentCopy = %q, want appended", r.SentCopy)
		}
		cmds, appended := srv.snapshot()
		assertICloudWireInvariants(t, cmds, true)
		if len(appended) != 1 || !bytes.Equal(appended[0], e.row(d.ID).raw) {
			t.Fatalf("appended bytes mismatch submitted raw_mime")
		}
		e.assertSentUntouched(d.ID, nil)
	})

	t.Run("invalid_utf7_name_still_appends_to_flagged_sent", func(t *testing.T) {
		logs := testutil.CaptureLogs(t)
		srv := startICloudScriptedIMAP(t, func(s *icloudScriptedIMAP) {
			s.listLines = []string{
				`* LIST (\HasNoChildren) "/" "INBOX"`,
				`* LIST (\HasNoChildren) "/" "Bad&Folder"`,
				`* LIST (\HasNoChildren \Sent) "/" "Sent Messages"`,
				`* LIST (\HasNoChildren \Drafts) "/" "Drafts"`,
			}
		})
		e, lm := sentCopyEnv(t)
		lm.Host, lm.Port = splitAddr(srv.addr())
		e.enable()
		d := e.approved()

		r := e.sendOne()
		if r.SentCopy != string(maildispatch.SentCopyAppended) {
			t.Fatalf("SentCopy = %q, want appended", r.SentCopy)
		}
		cmds, appended := srv.snapshot()
		assertICloudWireInvariants(t, cmds, true)
		if len(appended) != 1 || !bytes.Equal(appended[0], e.row(d.ID).raw) {
			t.Fatalf("appended bytes mismatch submitted raw_mime")
		}
		// Must not fall back through a list-class step error; LIST completed
		// and \Sent was chosen despite the undecodable sibling name.
		for _, l := range logs.Lines(t) {
			if l["msg"] == "sent copy step" && l["step"] == "list" {
				t.Errorf("unexpected list-step error after tolerant LIST: %v", l)
			}
		}
		e.assertSentUntouched(d.ID, nil)
	})

	t.Run("list_bad_direct_append_succeeds", func(t *testing.T) {
		logs := testutil.CaptureLogs(t)
		srv := startICloudScriptedIMAP(t, func(s *icloudScriptedIMAP) {
			s.listBAD = true
		})
		e, lm := sentCopyEnv(t)
		lm.Host, lm.Port = splitAddr(srv.addr())
		e.enable()
		d := e.approved()

		r := e.sendOne()
		if r.SentCopy != string(maildispatch.SentCopyAppended) {
			t.Fatalf("SentCopy = %q, want appended on LIST BAD fallback", r.SentCopy)
		}
		cmds, appended := srv.snapshot()
		assertICloudWireInvariants(t, cmds, true)
		if len(appended) != 1 || !bytes.Equal(appended[0], e.row(d.ID).raw) {
			t.Fatalf("appended bytes mismatch submitted raw_mime")
		}
		// Must log ONE scrubbed `sent copy step` for list, plus final `sent copy result=appended`.
		var listSteps, finalOK int
		for _, l := range logs.Lines(t) {
			if l["msg"] == "sent copy step" && l["step"] == "list" && l["class"] == "list" {
				listSteps++
			}
			if l["msg"] == "sent copy" && l["result"] == "appended" {
				finalOK++
			}
		}
		if listSteps != 1 || finalOK != 1 {
			t.Fatalf("logs: listSteps=%d finalOK=%d\n%s", listSteps, finalOK, logs.String())
		}
		mid := strings.Trim(e.row(d.ID).provider, "<>")
		testutil.AssertNoIdentifiers(t, "list_bad logs", logs.String(),
			rcpt, sender, smtpPass, bodyText, subjectTx, mid, "Sent Messages")
		e.assertSentUntouched(d.ID, nil)
	})

	t.Run("append_no_trycreate_fails_class_append", func(t *testing.T) {
		logs := testutil.CaptureLogs(t)
		longTok := strings.Repeat("Q", 48)
		srv := startICloudScriptedIMAP(t, func(s *icloudScriptedIMAP) {
			s.appendNO = `[TRYCREATE] Mailbox "Sent Messages" missing for ` + sender + ` ` + longTok
		})
		e, lm := sentCopyEnv(t)
		cb := &countBreaker{inner: e.src}
		e.d.Breaker = cb
		lm.Host, lm.Port = splitAddr(srv.addr())
		e.enable()
		d := e.approved()

		r := e.sendOne()
		if r.SentCopy != string(maildispatch.SentCopyFailed) {
			t.Fatalf("SentCopy = %q, want failed", r.SentCopy)
		}
		cmds, appended := srv.snapshot()
		assertICloudWireInvariants(t, cmds, true)
		if len(appended) != 0 {
			t.Fatalf("expected 0 stored appends, got %d", len(appended))
		}
		// Verify both diagnostic `sent copy step` and final `sent copy` log lines.
		var appendSteps, finalFailed int
		for _, l := range logs.Lines(t) {
			if l["msg"] == "sent copy step" && l["step"] == "append" && l["class"] == "append" {
				appendSteps++
			}
			if l["msg"] == "sent copy" && l["result"] == "failed" && l["class"] == "append" {
				finalFailed++
			}
		}
		if appendSteps != 1 || finalFailed != 1 {
			t.Fatalf("logs: appendSteps=%d finalFailed=%d\n%s", appendSteps, finalFailed, logs.String())
		}
		mid := strings.Trim(e.row(d.ID).provider, "<>")
		testutil.AssertNoIdentifiers(t, "append_no logs", logs.String(),
			rcpt, sender, smtpPass, bodyText, subjectTx, mid, "Sent Messages", longTok)
		e.assertSentUntouched(d.ID, cb)
	})

	t.Run("attachment_mime_byte_identical_S_AC7_and_no_log_leaks", func(t *testing.T) {
		logs := testutil.CaptureLogs(t)
		srv := startICloudScriptedIMAP(t, nil)
		e, lm := sentCopyEnv(t)
		lm.Host, lm.Port = splitAddr(srv.addr())
		e.enable()

		jpegBytes := append([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00}, bytes.Repeat([]byte{0x42}, 64)...)
		pdfBytes := []byte("%PDF-1.7\n1 0 obj\n<<>>\nendobj\n%%EOF\n")
		shaHex := func(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

		const (
			sid1 = "11111111-2222-4333-8444-555555555555"
			sid2 = "22222222-3333-4444-9555-666666666666"
			cid1 = "abcdef0123456789abcdef0123456789@example.invalid"
			fn1  = "unique_photo_99.jpg"
			fn2  = "unique_report_88.pdf"
			body = "Unique Paragraph One\n\n{{inline:unique_photo_99.jpg}}\n\nUnique Paragraph Two"
		)
		parts := []attach.Part{
			{StagingID: sid1, Filename: fn1, MIME: "image/jpeg", Size: int64(len(jpegBytes)), SHA256: shaHex(jpegBytes), Generation: 10, Disposition: attach.DispositionInline, CID: cid1},
			{StagingID: sid2, Filename: fn2, MIME: "application/pdf", Size: int64(len(pdfBytes)), SHA256: shaHex(pdfBytes), Generation: 20, Disposition: attach.DispositionAttachment},
		}
		e.d.Attachments = &genFetcher{objs: map[string]struct {
			gen  int64
			data []byte
		}{
			sid1: {gen: 10, data: jpegBytes},
			sid2: {gen: 20, data: pdfBytes},
		}}
		draftID := e.queueClassF(t, "r106-sac7-wire", body, parts)

		r := e.sendOne()
		if r.SentCopy != string(maildispatch.SentCopyAppended) {
			t.Fatalf("SentCopy = %q, want appended", r.SentCopy)
		}
		cmds, appended := srv.snapshot()
		assertICloudWireInvariants(t, cmds, true)
		if len(appended) != 1 {
			t.Fatalf("expected 1 appended message, got %d", len(appended))
		}
		smtpMsg := e.smtp.Messages()[0]
		if !bytes.Equal(appended[0], smtpMsg) {
			t.Fatalf("S-AC7: appended attachment MIME (%d bytes) differs from SMTP bytes (%d bytes)", len(appended[0]), len(smtpMsg))
		}
		row := e.row(draftID)
		if !bytes.Equal(appended[0], row.raw) {
			t.Fatalf("S-AC7: appended MIME differs from stored raw_mime")
		}
		mid := strings.Trim(row.provider, "<>")
		// S-AC10: happy-path dispatcher + sent-copy logs carry NO sensitive identifiers.
		testutil.AssertNoIdentifiers(t, "S-AC10 happy-path dispatcher logs", logs.String(),
			rcpt, sender, smtpPass, "R106 test subject", "Unique Paragraph One", "Unique Paragraph Two",
			fn1, fn2, cid1, sid1, sid2, parts[0].SHA256[:12], parts[1].SHA256[:12], mid, "Sent Messages")
		e.assertSentUntouched(draftID, nil)
	})

	t.Run("step_failure_logs_never_leak_secrets", func(t *testing.T) {
		logs := testutil.CaptureLogs(t)
		srv := startICloudScriptedIMAP(t, func(s *icloudScriptedIMAP) {
			s.loginErrText = fmt.Sprintf(`AUTHENTICATIONFAILED for %s pass %s "Sent Messages"`, sender, smtpPass)
		})
		e, lm := sentCopyEnv(t)
		lm.Host, lm.Port = splitAddr(srv.addr())
		e.enable()
		d := e.approved()

		r := e.sendOne()
		if r.SentCopy != string(maildispatch.SentCopyFailed) {
			t.Fatalf("SentCopy = %q, want failed", r.SentCopy)
		}
		var loginSteps int
		for _, l := range logs.Lines(t) {
			if l["msg"] == "sent copy step" && l["step"] == "login" && l["class"] == "login" {
				loginSteps++
			}
		}
		if loginSteps != 1 {
			t.Fatalf("expected 1 login step log, got %d:\n%s", loginSteps, logs.String())
		}
		mid := strings.Trim(e.row(d.ID).provider, "<>")
		testutil.AssertNoIdentifiers(t, "login failure logs", logs.String(),
			rcpt, sender, smtpPass, bodyText, subjectTx, mid, "Sent Messages")
		e.assertSentUntouched(d.ID, nil)
	})
}
