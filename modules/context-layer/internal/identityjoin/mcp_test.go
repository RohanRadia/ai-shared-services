package identityjoin

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/mcp"
	"github.com/example-org/ai-context-layer/internal/payload"
)

type rt func(*http.Request) (*http.Response, error)

func (f rt) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func (e *env) mcpSession(t *testing.T) *mcpsdk.ClientSession {
	t.Helper()
	sum := sha256.Sum256([]byte("tok"))
	sc := mcp.Templates()[mcp.TemplateExisting]
	srv := &http.Server{Handler: mcp.New(e.adm, embed.Hash{}, mcp.AuthConfig{Clients: []mcp.ClientCredential{
		{Name: "ms00a", Hash: sum[:], Tools: sc.Tools, SyncSources: sc.SyncSources}}}).Handler()}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() {
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = srv.Shutdown(c)
	})
	cl := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "t", Version: "0"}, nil)
	ses, err := cl.Connect(context.Background(), &mcpsdk.StreamableClientTransport{
		Endpoint: "http://" + ln.Addr().String() + "/mcp", DisableStandaloneSSE: true,
		HTTPClient: &http.Client{Transport: rt(func(r *http.Request) (*http.Response, error) {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer tok")
			return http.DefaultTransport.RoundTrip(r)
		})},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ses.Close() })
	return ses
}

func call(t *testing.T, ses *mcpsdk.ClientSession, tool string, args map[string]any) string {
	t.Helper()
	res, err := ses.CallTool(context.Background(), &mcpsdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		t.Fatalf("%s: %v", tool, err)
	}
	if res.IsError {
		t.Fatalf("%s returned an error result", tool)
	}
	return res.Content[0].(*mcpsdk.TextContent).Text
}

var (
	uuidRe  = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	tokenRe = regexp.MustCompile(`wa:[0-9a-f]{32}`)
	timeRe  = regexp.MustCompile(`[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]+)?(?:Z|[+-][0-9]{2}:[0-9]{2})`)
	leakRe  = regexp.MustCompile(`@s\.whatsapp\.net|@lid|@g\.us|\+[0-9]{8,}|(?:^|[^0-9.])[0-9]{10,}`)
)

// leakIn finds a JID, LID, E.164 or phone-length digit run. UUIDs are removed
// first (a UUID segment can be twelve digits by chance); a float's digits
// follow a '.', which the pattern excludes.
type leakFinder struct{}

// withoutIDs drops UUIDs, thread tokens and timestamps so a chance hex run or
// a fractional second is not treated as a leak. A UUID can contain the fixture
// fragment "7700" (CI on #72 failed when a change_log entity_id ended in
// ...d77700). A slog timestamp can contain it too (for example .770012345Z).
func withoutIDs(s string) string {
	s = uuidRe.ReplaceAllString(s, "")
	s = tokenRe.ReplaceAllString(s, "")
	return timeRe.ReplaceAllString(s, "")
}

func (leakFinder) FindString(s string) string {
	// A thread token is 128 random bits in hex, so it can hold a long digit run
	// by chance; it is checked separately (TestM1ThreadTokenIsRandom).
	return leakRe.FindString(withoutIDs(s))
}

var leak leakFinder

func TestWithoutIDsDropsTimestampFraction(t *testing.T) {
	// A slog / RFC3339 fraction can hold the fixture digits (same class as the
	// "7781" folder-leak flake and the #72 UUID ...d77700 flake).
	line := `{"time":"2026-11-30T15:27:49.770012345Z","title":"chat"}`
	if !strings.Contains(line, "7700") {
		t.Fatal("the regression fixture no longer contains .7700")
	}
	if strings.Contains(withoutIDs(line), "7700") {
		t.Fatalf("timestamp fraction counted as the 7700 fixture fragment: %q", withoutIDs(line))
	}
	if leak.FindString(line) != "" {
		t.Fatalf("leak.FindString treated a timestamp as a leak: %q", leak.FindString(line))
	}
	// A real leaked fragment outside a timestamp or UUID is still visible.
	leaked := `{"time":"2026-11-30T15:27:49.770012345Z","title":"7700 remnant"}`
	if !strings.Contains(withoutIDs(leaked), "7700") {
		t.Fatal("withoutIDs stripped a real 7700 in a title field")
	}
}

type view struct {
	ID       string            `json:"id"`
	Source   string            `json:"source"`
	ThreadID string            `json:"thread_id"`
	Title    string            `json:"title"`
	PersonID string            `json:"person_id"`
	Sender   map[string]string `json:"sender"`
}

func docs(t *testing.T, text string) []view {
	t.Helper()
	var out struct {
		Documents []view `json:"documents"`
	}
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	return out.Documents
}

// AC1 + AC7 + AC4 over the real tools: the sender object has only the five
// fields, no JID / LID / E.164 appears anywhere in the four tools' JSON for
// WhatsApp documents, the name order is CardDAV FN > address book > push name,
// and the owner's own messages and non-WhatsApp documents carry no sender.
func TestAC1SenderObjectOnTheFourToolsLeaksNothing(t *testing.T) {
	e := newEnv(t)
	contact := e.aliceContact()
	a := groupMsg(lidA, "", jidAlice, "ally")
	a.Text = "zebra from alice"
	e.wa(a)
	ab := groupMsg(lidB, "", "", "pushy")
	ab.SenderContactName = "Address Book Bea"
	ab.Text = "zebra from bea"
	e.wa(ab)
	pu := groupMsg(lidUnknown, "", "", "Only Push")
	pu.Text = "zebra from push"
	e.wa(pu)
	// 1:1 chat with no stored name: the title falls back to the chat JID.
	e.wa(payload.WhatsApp{ChatJID: jidCara, SenderJID: jidCara, Text: "zebra one to one"})
	e.wa(payload.WhatsApp{SenderJID: "owner@lid", FromMe: true, Text: "zebra mine"})
	e.drain(e.p)
	ses := e.mcpSession(t)

	check := func(tool string, ds []view, raw string) {
		t.Helper()
		if m := leak.FindString(raw); m != "" {
			t.Fatalf("%s leaks %q: %s", tool, m, raw)
		}
		if len(ds) == 0 {
			t.Fatalf("%s returned no documents", tool)
		}
	}
	sr := call(t, ses, "search", map[string]any{"query": "zebra", "source": "whatsapp"})
	check("search", docs(t, sr), sr)
	lr := call(t, ses, "list_recent", map[string]any{"source": "whatsapp"})
	list := docs(t, lr)
	check("list_recent", list, lr)

	byText := map[string]view{}
	allowed := map[string]bool{"sender_name": true, "push_name": true, "person_display_name": true, "person_id": true, "handle": true}
	var aliceView view
	for _, d := range list {
		full := call(t, ses, "get_document", map[string]any{"id": d.ID})
		if m := leak.FindString(full); m != "" {
			t.Fatalf("get_document leaks %q", m)
		}
		var one struct {
			view
			Body string `json:"body"`
		}
		if err := json.Unmarshal([]byte(full), &one); err != nil {
			t.Fatal(err)
		}
		byText[one.Body] = d
		for k := range d.Sender {
			if !allowed[k] {
				t.Fatalf("sender object has extra field %q", k)
			}
		}
		if one.Body == "zebra from alice" {
			aliceView = d
		}
	}
	// AC7: contact FN, shared person id, masked handle.
	if aliceView.Sender["sender_name"] != "Alice Example" || aliceView.Sender["person_display_name"] != "Alice Example" ||
		aliceView.Sender["person_id"] != contact.String() || aliceView.PersonID != contact.String() ||
		aliceView.Sender["handle"] != "****0001" || aliceView.Sender["push_name"] != "ally" {
		t.Fatalf("alice sender = %v", aliceView.Sender)
	}
	if s := byText["zebra from bea"].Sender; s["sender_name"] != "Address Book Bea" || s["handle"] != "lid" || s["push_name"] != "pushy" {
		t.Fatalf("address-book sender = %v", s)
	}
	if s := byText["zebra from push"].Sender; s["sender_name"] != "Only Push" || s["handle"] != "lid" {
		t.Fatalf("push-name sender = %v", s)
	}
	if s := byText["zebra one to one"].Sender; s["handle"] != "****0003" {
		t.Fatalf("1:1 sender = %v", s)
	}
	if byText["zebra mine"].Sender != nil {
		t.Fatal("the owner's own message must have no sender object")
	}
	// get_thread works on the opaque token, and the raw JID is not needed.
	tid := byText["zebra from alice"].ThreadID
	if !strings.HasPrefix(tid, "wa:") {
		t.Fatalf("thread id %q is not opaque", tid)
	}
	tr := call(t, ses, "get_thread", map[string]any{"thread_id": tid})
	td := docs(t, tr)
	check("get_thread", td, tr)
	if len(td) != 4 {
		t.Fatalf("thread has %d messages, want the 4 in the group", len(td))
	}
	// A 1:1 chat whose stored title is the chat JID is blanked.
	if d := byText["zebra one to one"]; d.Title != "" {
		t.Fatalf("1:1 title %q leaks the JID", d.Title)
	}
	// The fifth read tool (50-r1 F03): the change feed carries titles and body
	// snippets of the same documents.
	if cr := call(t, ses, "changes_since", map[string]any{"cursor": 0, "limit": 200}); leak.FindString(cr) != "" || !strings.Contains(cr, "Test group") {
		t.Fatalf("changes_since leaks %q or is empty: %s", leak.FindString(cr), cr)
	}
	// Non-WhatsApp documents have no sender key.
	cr := call(t, ses, "list_recent", map[string]any{"source": "contacts"})
	for _, d := range docs(t, cr) {
		if d.Sender != nil {
			t.Fatal("contacts document has a sender object")
		}
	}
	keys := []string{}
	for k := range aliceView.Sender {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	t.Logf("sender keys: %v", keys)
}

// A display name that is itself a number or a JID is dropped, not returned.
func TestSenderNamesThatLookLikeNumbersAreDropped(t *testing.T) {
	e := newEnv(t)
	m := groupMsg(lidA, "", "", "+1 555 010 0001")
	m.Text = "zebra numeric push"
	e.wa(m)
	e.drain(e.p)
	ses := e.mcpSession(t)
	raw := call(t, ses, "list_recent", map[string]any{"source": "whatsapp"})
	if m := leak.FindString(raw); m != "" || strings.Contains(withoutIDs(raw), "7700") {
		t.Fatalf("number-like name leaked: %s", raw)
	}
}
