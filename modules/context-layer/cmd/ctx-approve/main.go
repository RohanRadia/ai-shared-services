// Command ctx-approve is the owner's approval client (MS-02, messaging-send v2
// section 9.2, path 2). It is HUMAN-RUN: the owner runs it in a terminal he is
// sitting at. It is not part of the server image or the VM release, it holds no
// database credential, and its token (the owner-approver MCP token) is never
// issued to a bot and never placed in an agent's environment, files or context.
//
// RETIRED (BUI-28 M3, Security Reviewer SA-RPT-118): token approval is off. Migration 058
// revoked outbox_approve_token from every login role, the MCP server loads any
// registry entry holding an approve tool as default-deny and answers approve_draft
// with token_approval_disabled for every client, and rotate-mcp-token.sh refuses
// to issue an owner-approver token. The Option R card is the only approval path
// while P is off. The code is kept unchanged for the record.
//
// What it does, for one draft:
//
//  1. get_draft_for_approval: the server returns the canonical preview, the
//     content hash, the class and the expiry. The preview is rendered by the
//     server from the stored draft; the drafting bot never supplies it.
//  2. It prints that preview itself (control and bidi characters removed again)
//     and asks the owner to type the first four characters of the hash.
//  3. approve_draft with the full hash. The server and the database refuse a
//     wrong hash, an expired draft, a draft the owner's own token created, and any
//     class above A (class B and up are approved in the WhatsApp self-chat, not
//     here). A `confirm` string is never sent: it is not a control.
//
// It refuses to run unless stdin is a terminal, so a script, a pipe or an agent
// tool call cannot drive it. Nothing here sends mail: approval only lets the
// dispatcher (when sending is enabled, which it is not by default) claim the row.
//
// Setup (once, by the owner): create the token with
//
//	scripts/rotate-mcp-token.sh add owner-approver --template owner-approver --token-file PATH
//
// (30 days), store it in a file only you can read (mode 0600) and point
// CTX_APPROVE_TOKEN_FILE at it, or on macOS add it to the Keychain:
//
//	security add-generic-password -a "$USER" -s ctx-approve -w
//
// and set CTX_APPROVE_URL to the MCP endpoint (https://.../mcp).
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"
	"unicode"

	"github.com/mattn/go-isatty"

	"github.com/example-org/ai-context-layer/internal/agentbox"
)

type env struct {
	In     io.Reader
	Out    io.Writer
	Err    io.Writer
	IsTTY  func() bool
	Getenv func(string) string
	HTTP   *http.Client
	// Token returns the owner-approver token. Tests replace it.
	Token func(getenv func(string) string) (string, error)
	// AgentBox returns the agent-box markers found on this machine (internal/agentbox).
	// ctx-approve and the owner-approver token must never live on a machine agents drive
	// (MS-10 AC18/AC10): any marker refuses before the token is read. Nil means none
	// (unit tests); main always sets it.
	AgentBox func() []string
}

func main() {
	e := env{
		In: os.Stdin, Out: os.Stdout, Err: os.Stderr,
		IsTTY:    func() bool { return isatty.IsTerminal(os.Stdin.Fd()) },
		Getenv:   os.Getenv,
		HTTP:     &http.Client{Timeout: 20 * time.Second},
		Token:    loadToken,
		AgentBox: func() []string { return agentbox.Markers(agentbox.OS()) },
	}
	if err := run(context.Background(), os.Args[1:], e); err != nil {
		fmt.Fprintln(os.Stderr, "ctx-approve:", err)
		os.Exit(1)
	}
}

const usage = "usage: ctx-approve [--url URL] approve DRAFT_ID | reject DRAFT_ID [--reason CODE]"

var (
	uuidRe   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	reasonRe = regexp.MustCompile(`^[a-z0-9_]{1,40}$`)
	hashRe   = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

func run(ctx context.Context, args []string, e env) error {
	endpoint := e.Getenv("CTX_APPROVE_URL")
	for len(args) >= 2 && args[0] == "--url" {
		endpoint, args = args[1], args[2:]
	}
	if len(args) < 2 {
		return errors.New(usage)
	}
	cmd, id := args[0], strings.ToLower(args[1])
	reason := "rejected"
	if cmd == "reject" && len(args) == 4 && args[2] == "--reason" {
		reason = args[3]
	} else if len(args) != 2 {
		return errors.New(usage)
	}
	if cmd != "approve" && cmd != "reject" {
		return errors.New(usage)
	}
	if !uuidRe.MatchString(id) {
		return errors.New("draft id must be a uuid")
	}
	if !reasonRe.MatchString(reason) {
		return errors.New("--reason must be a short code like not_wanted")
	}
	// Human-run only: a terminal on stdin, checked before anything else happens.
	if !e.IsTTY() {
		return errors.New("needs an interactive terminal; stdin is not a TTY. This command is for the owner to run by hand, never from a script or an agent")
	}
	if e.AgentBox != nil {
		if m := e.AgentBox(); len(m) > 0 {
			return fmt.Errorf("refusing to run on a machine agents drive (%s). The owner-approver token and this command never live on the agent box: run it on your own machine", strings.Join(m, ", "))
		}
	}
	u, err := checkURL(endpoint)
	if err != nil {
		return err
	}
	token, err := e.Token(e.Getenv)
	if err != nil {
		return err
	}
	c := &client{http: e.HTTP, url: u, token: token}

	if cmd == "reject" {
		res, err := c.call(ctx, "reject_draft", map[string]any{"draft_id": id, "reason": reason})
		if err != nil {
			return err
		}
		fmt.Fprintf(e.Out, "rejected: state %s\n", res.str("state"))
		return nil
	}

	view, err := c.call(ctx, "get_draft_for_approval", map[string]any{"draft_id": id})
	if err != nil {
		return err
	}
	hash, class := view.str("content_sha256"), view.str("risk_class")
	if !hashRe.MatchString(hash) {
		return errors.New("the server returned no valid content hash")
	}
	if state := view.str("state"); state != "draft" {
		return fmt.Errorf("draft is %s, not awaiting approval", clean(state, 20))
	}
	fmt.Fprintf(e.Out, "\n%s\n----\nClass %s   expires %s\nHash %s\n\n", clean(view.str("preview"), 20000), clean(class, 4), clean(view.str("expires_at"), 40), hash)
	printRoutes(e.Out, view)
	if class != "A" {
		return fmt.Errorf("class %s cannot be approved here; approve it in the WhatsApp self-chat", clean(class, 4))
	}
	want := hash[:4]
	fmt.Fprintf(e.Out, "To approve exactly this text, type the first four characters of the hash (%s). Anything else cancels.\n> ", want)
	line, _ := bufio.NewReader(e.In).ReadString('\n')
	if strings.ToLower(strings.TrimSpace(line)) != want {
		return errors.New("not approved: the hash prefix did not match; nothing changed")
	}
	res, err := c.call(ctx, "approve_draft", map[string]any{"draft_id": id, "content_sha256": hash})
	if err != nil {
		return err
	}
	fmt.Fprintf(e.Out, "approved: state %s. Sending itself stays off unless the email channel is enabled.\n", res.str("state"))
	return nil
}

// printRoutes shows, for each recipient, why the server called the draft class A
// (ADR-0013 C-3): the label for the stored route code. Server text is cleaned
// before it reaches the terminal.
func printRoutes(out io.Writer, view result) {
	rows, _ := view["class_a_routes"].([]any)
	if len(rows) == 0 {
		return
	}
	fmt.Fprintln(out, "Why class A, per recipient:")
	for _, x := range rows {
		m, _ := x.(map[string]any)
		rcpt, _ := m["recipient"].(string)
		label, _ := m["route_label"].(string)
		fmt.Fprintf(out, "  %s: %s\n", clean(rcpt, 320), clean(label, 80))
	}
	fmt.Fprintln(out)
}

// checkURL requires https, except for a loopback host (local development).
func checkURL(s string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(s))
	if err != nil || u.Host == "" {
		return "", errors.New("set CTX_APPROVE_URL (or --url) to the MCP endpoint, https://.../mcp")
	}
	loop := u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost" || u.Hostname() == "::1"
	if u.Scheme != "https" && !(u.Scheme == "http" && loop) {
		return "", errors.New("the MCP endpoint must be https")
	}
	if u.User != nil {
		return "", errors.New("the MCP endpoint must not carry credentials")
	}
	return u.String(), nil
}

// loadToken reads the owner-approver token from a mode-0600 file named by
// CTX_APPROVE_TOKEN_FILE, or from the macOS Keychain. It is deliberately not
// read from an environment variable: an environment is what a bot runtime
// inherits.
func loadToken(getenv func(string) string) (string, error) {
	if path := getenv("CTX_APPROVE_TOKEN_FILE"); path != "" {
		fi, err := os.Stat(path)
		if err != nil || !fi.Mode().IsRegular() {
			return "", errors.New("CTX_APPROVE_TOKEN_FILE is not a readable file")
		}
		if fi.Mode().Perm()&0o077 != 0 {
			return "", errors.New("CTX_APPROVE_TOKEN_FILE must be mode 0600 (readable by you only)")
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return "", errors.New("could not read the token file")
		}
		return trimToken(string(b))
	}
	if runtime.GOOS == "darwin" {
		out, err := exec.Command("security", "find-generic-password", "-a", getenv("USER"), "-s", "ctx-approve", "-w").Output()
		if err == nil {
			return trimToken(string(out))
		}
	}
	return "", errors.New("no token: set CTX_APPROVE_TOKEN_FILE to a 0600 file, or add it to the macOS Keychain as service ctx-approve")
}

func trimToken(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, " \t\r\n") {
		return "", errors.New("the token is empty or malformed")
	}
	return s, nil
}

type client struct {
	http  *http.Client
	url   string
	token string
}

type result map[string]any

func (r result) str(k string) string {
	switch v := r[k].(type) {
	case string:
		return v
	case nil:
		return ""
	default:
		return fmt.Sprint(v)
	}
}

// call runs one tools/call. A refusal comes back as an error carrying the
// stable code only.
func (c *client) call(ctx context.Context, tool string, args map[string]any) (result, error) {
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool, "arguments": args}})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, errors.New("could not reach the MCP server")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, errors.New("the server rejected the token (expired or revoked?)")
	}
	if resp.StatusCode == http.StatusForbidden {
		return nil, errors.New("not_permitted: this token may not use " + tool)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the server answered HTTP %d", resp.StatusCode)
	}
	var rpc struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &rpc); err != nil || rpc.Error != nil || len(rpc.Result.Content) == 0 {
		return nil, errors.New("unexpected reply from the server")
	}
	var out result
	if err := json.Unmarshal([]byte(rpc.Result.Content[0].Text), &out); err != nil {
		return nil, errors.New("unexpected reply from the server")
	}
	if rpc.Result.IsError {
		return nil, fmt.Errorf("refused: %s", clean(out.str("error"), 40))
	}
	return out, nil
}

// clean removes everything a terminal could misinterpret: control characters
// other than newline and tab, escape sequences, and bidi and other format
// characters. It is applied to every server string before it is printed.
func clean(s string, max int) string {
	var b strings.Builder
	n := 0
	for _, r := range strings.ToValidUTF8(s, "") {
		if r == '\n' || r == '\t' {
			b.WriteRune(r)
		} else if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == 0x2028 || r == 0x2029 {
			continue
		} else {
			b.WriteRune(r)
		}
		if n++; n >= max {
			break
		}
	}
	return b.String()
}
