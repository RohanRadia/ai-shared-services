// Package mcp serves the context layer over the Model Context Protocol.
package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/sendpolicy"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/waid"
)

// Server is the HTTP MCP server.
type Server struct {
	Store           *store.Store
	Embedder        embed.Embedder
	NotesEmbedder   embed.Embedder // NOTES_EMBEDDER query path; nil falls back to Embedder (hash in tests)
	QueryCount      func(context.Context, string) (int, error)
	gate            *gate
	mcp             *mcpsdk.Server
	refreshFailures int

	// Policy is the MS-02 risk classifier. New wires it to the store (the
	// eligibility seam and the class A gate); tests may replace it.
	Policy             sendpolicy.Engine
	sendFrom           string   // fixed From address for drafts (SetSendConfig)
	sendOwn            []string // the owner's own addresses
	attachmentsEnabled *bool    // nil defaults to true (the owner t312u); false is emergency off-switch

	// sync_now state. See sync.go.
	syncStore syncBackend
	syncSem   chan struct{}
	pollEvery time.Duration
	waitMax   time.Duration

	// personSem admits one person-filtered search at a time (BUI-25 AC-B2).
	personSem chan struct{}

	// nowFunc is a test clock seam for sent_check; nil uses time.Now().UTC().
	nowFunc func() time.Time
}

// BUI-25 timings (Security Reviewer SA-RPT-114 section 5.4). Variables so tests can
// lower them; TestBUI25ProductionTimings pins the production values. The
// order is: search statement 20 s (store) < pool statement_timeout 25 s
// (store.OpenMCP) < toolDeadline 30 s < HTTP WriteTimeout 120 s.
var (
	// toolDeadline bounds every tools/call, handler and render() included.
	toolDeadline = 30 * time.Second
	// embedTimeout bounds the query embedding inside search; on expiry the
	// search runs full text only, as on any embed failure.
	embedTimeout = 8 * time.Second
	// personSearchWait is the longest a person-filtered search waits for the
	// semaphore before it returns busy.
	personSearchWait = 2 * time.Second
)

// errBusy is the tool error for a person-filtered search refused by the
// semaphore. errTimedOut replaces any tool error once the deadline passed.
var (
	errBusy     = errors.New("busy")
	errTimedOut = errors.New("timed out")
)

// New builds the tool server. Auth with no tokens rejects every MCP call.
func New(st *store.Store, emb embed.Embedder, auth AuthConfig) *Server {
	s := &Server{Store: st, Embedder: emb, gate: newGate(auth), personSem: make(chan struct{}, 1)}
	s.initSync()
	if st != nil {
		s.Policy = sendpolicy.Engine{Eligible: st, Gate: st}
	}
	impl := &mcpsdk.Implementation{Name: "context-layer", Version: "0.1.0"}
	s.mcp = mcpsdk.NewServer(impl, &mcpsdk.ServerOptions{
		Instructions: "Read-only tools over the owner's personal context store, plus task updates. " +
			"Search is hybrid full-text and vector. Times are UTC. " +
			"Task states: proposed, accepted, waiting, done, cancelled.",
	})
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "search", Description: "Hybrid full-text and semantic search across email, WhatsApp, transcripts, calendar and contacts."}, s.search)
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "get_thread", Description: "Fetch every document in a thread (email references or a WhatsApp chat), oldest first."}, s.getThread)
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "list_recent", Description: "List the newest documents, optionally filtered by source or person."}, s.listRecent)
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "get_document", Description: "Fetch one document by id, including its body."}, s.getDocument)
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "resolve_person", Description: "Look up a person by an identity handle (email, phone, whatsapp_jid, whatsapp_lid). The confirmed flag is identity-level; not class A."}, s.resolvePerson)
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "list_tasks", Description: "List tasks. Set due_for_chase to only return waiting tasks whose chase date has passed."}, s.listTasks)
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "create_task", Description: "Create a task in the proposed state."}, s.createTask)
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "update_task", Description: "Move a task (proposed, accepted, waiting, done, cancelled) or record a chase. Illegal transitions are rejected."}, s.updateTask)
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "source_health", Description: "Per-source sync health: last success, last error, staleness."}, s.sourceHealth)
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "changes_since", Description: "Monotonic change feed for a heartbeat. Pass the previous next_cursor."}, s.changesSince)
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "search_notes", Description: notesToolDesc("Hybrid full-text and semantic search")}, s.searchNotes)
	mcpsdk.AddTool(s.mcp, &mcpsdk.Tool{Name: "get_note_meta", Description: notesToolDesc("Read front matter and chunk headings")}, s.getNoteMeta)
	s.registerSyncNow()
	s.registerReconcile()
	s.registerDrafts()
	s.registerSentCheck()
	// Layer a of the tool scope check: authoritative, and independent of the
	// HTTP check in protect(). Added last so it wraps every registered tool.
	s.mcp.AddReceivingMiddleware(s.scopeMiddleware)
	return s
}

const (
	errToolNotPermitted  = "tool_not_permitted"
	codeToolNotPermitted = -32003
)

// scopeMiddleware enforces per-client tool scopes inside the SDK. A tools/call
// for a tool the client does not hold is refused before any handler runs, and
// tools/list shows only the tools the client may call. The client comes from
// the request context set by AnnotateRequest; none means nothing is allowed.
func (s *Server) scopeMiddleware(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
	return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
		client := store.Actor(ctx)
		switch method {
		case "tools/call":
			name := ""
			if cr, ok := req.(*mcpsdk.CallToolRequest); ok && cr.Params != nil {
				name = cr.Params.Name
			}
			if !s.gate.toolPermitted(client, name) {
				// protect() refuses every call it can parse with a 403 and an
				// mcp.audit line, so reaching here means the HTTP layer could not
				// parse the request (Security Reviewer S-1). Never log arguments.
				slog.Info("mcp.denied",
					"client", client,
					"tool", logToolName(name),
					"layer", "sdk",
					"reason", errToolNotPermitted,
				)
				return nil, &jsonrpc.Error{Code: codeToolNotPermitted, Message: errToolNotPermitted}
			}
			// BUI-25 AC-D1: after the permission check, every permitted call
			// gets one deadline covering the handler and render().
			return s.callWithDeadline(ctx, name, method, req, next)
		case "tools/list":
			res, err := next(ctx, method, req)
			if err != nil {
				return res, err
			}
			if lr, ok := res.(*mcpsdk.ListToolsResult); ok && lr != nil {
				kept := make([]*mcpsdk.Tool, 0, len(lr.Tools))
				for _, t := range lr.Tools {
					if s.gate.toolPermitted(client, t.Name) {
						kept = append(kept, t)
					}
				}
				lr.Tools = kept
			}
			return res, nil
		}
		return next(ctx, method, req)
	}
}

// callWithDeadline runs one permitted tools/call under toolDeadline and
// records its outcome for the mcp.audit line (BUI-25 AC-D6). A call that
// fails after the deadline passed returns the fixed tool error "timed out":
// no error text from the handler or the database reaches the client or a log.
func (s *Server) callWithDeadline(ctx context.Context, tool, method string, req mcpsdk.Request, next mcpsdk.MethodHandler) (mcpsdk.Result, error) {
	tctx, cancel := context.WithTimeout(ctx, toolDeadline)
	defer cancel()
	res, err := next(tctx, method, req)
	cr, _ := res.(*mcpsdk.CallToolResult)
	failed := err != nil || (cr != nil && cr.IsError)
	outcome := outcomeOK
	switch {
	case failed && errors.Is(tctx.Err(), context.DeadlineExceeded) && ctx.Err() == nil:
		outcome = outcomeTimeout
		out := &mcpsdk.CallToolResult{}
		out.SetError(errTimedOut)
		res, err = out, nil
	case cr != nil && errors.Is(cr.GetError(), errBusy):
		outcome = outcomeBusy
	case failed:
		outcome = outcomeToolError
	}
	recordOutcome(ctx, tool, outcome)
	return res, err
}

// Handler is the authenticated HTTP handler. MCP is served at /mcp.
// /healthz and /readyz are unauthenticated.
func (s *Server) Handler() http.Handler {
	mcpHandler := mcpsdk.NewStreamableHTTPHandler(func(*http.Request) *mcpsdk.Server {
		return s.mcp
	}, &mcpsdk.StreamableHTTPOptions{
		Stateless:    true,
		JSONResponse: true,
		Logger:       slog.Default(),
	})
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	// BUI-25: /readyz reads the probe's cached state (store.Probe, its own
	// connection) and never touches the query pool, so a saturated pool is
	// not reported as a database outage. No probe means not ready.
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) {
		if s.Store == nil || !s.Store.Probe.Ready() {
			writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	mux.Handle("/mcp", mcpHandler)
	return s.protect(mux)
}

type searchIn struct {
	Query    string `json:"query" jsonschema:"words or a phrase to search for"`
	Source   string `json:"source,omitempty" jsonschema:"optional source filter: email, whatsapp, plaud, calendar, contacts"`
	PersonID string `json:"person_id,omitempty" jsonschema:"optional person uuid"`
	Since    string `json:"since,omitempty" jsonschema:"optional RFC3339 lower bound"`
	Until    string `json:"until,omitempty" jsonschema:"optional RFC3339 upper bound"`
	Limit    int    `json:"limit,omitempty" jsonschema:"max 50, default 20"`
}

type docOut struct {
	ID         string    `json:"id"`
	Source     string    `json:"source"`
	Kind       string    `json:"kind"`
	ThreadID   string    `json:"thread_id,omitempty"`
	Title      string    `json:"title"`
	Snippet    string    `json:"snippet"`
	Body       string    `json:"body,omitempty"`
	OccurredAt time.Time `json:"occurred_at"`
	PersonID   string    `json:"person_id,omitempty"`
	Score      float64   `json:"score,omitempty"`
	// Sender is set on WhatsApp messages from someone other than the owner.
	// It never carries a JID or a phone number (MS-00a, C-00a-4).
	Sender *senderOut `json:"sender,omitempty"`
}

// senderOut is the whole of what a reader learns about a WhatsApp sender.
// Handle is "****" and the last four digits of the number, or "lid".
type senderOut struct {
	SenderName        string `json:"sender_name,omitempty"`
	PushName          string `json:"push_name,omitempty"`
	PersonDisplayName string `json:"person_display_name,omitempty"`
	PersonID          string `json:"person_id,omitempty"`
	Handle            string `json:"handle,omitempty"`
}

func (s *Server) search(ctx context.Context, _ *mcpsdk.CallToolRequest, in searchIn) (*mcpsdk.CallToolResult, any, error) {
	q := store.SearchQuery{Text: in.Query, Source: in.Source, Limit: in.Limit}
	var err error
	if q.Since, err = parseTime(in.Since); err != nil {
		return nil, nil, err
	}
	if q.Until, err = parseTime(in.Until); err != nil {
		return nil, nil, err
	}
	if q.PersonID, err = parseUUID(in.PersonID); err != nil {
		return nil, nil, err
	}
	if in.Query != "" && s.Embedder != nil {
		// BUI-25 AC-D5: the embedding has its own sub-deadline so embed plus
		// the 20 s statement fit inside the tool deadline.
		ectx, cancel := context.WithTimeout(ctx, embedTimeout)
		vecs, err := s.Embedder.Embed(ectx, []string{in.Query})
		cancel()
		if err != nil {
			slog.Warn("search embed failed; using full text only", "err", err)
		} else if len(vecs) == 1 {
			q.Vector = vecs[0]
		}
	}
	if q.PersonID != nil {
		release, err := s.acquirePersonSearch(ctx)
		if err != nil {
			return nil, nil, err
		}
		defer release()
	}
	docs, err := s.Store.Search(ctx, q)
	if err != nil {
		return nil, nil, err
	}
	out := map[string]any{"documents": s.render(ctx, docs, false)}
	return textResult(out)
}

// acquirePersonSearch admits one person-filtered search per instance (BUI-25
// AC-B2). It waits at most personSearchWait, then returns errBusy; there is
// no queue beyond that wait.
func (s *Server) acquirePersonSearch(ctx context.Context) (func(), error) {
	t := time.NewTimer(personSearchWait)
	defer t.Stop()
	select {
	case s.personSem <- struct{}{}:
		return func() { <-s.personSem }, nil
	case <-t.C:
		return nil, errBusy
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

type threadIn struct {
	ThreadID string `json:"thread_id" jsonschema:"thread id returned by search"`
}

func (s *Server) getThread(ctx context.Context, _ *mcpsdk.CallToolRequest, in threadIn) (*mcpsdk.CallToolResult, any, error) {
	if in.ThreadID == "" {
		return nil, nil, errors.New("thread_id is required")
	}
	docs, err := s.Store.GetThread(ctx, in.ThreadID)
	if err != nil {
		return nil, nil, err
	}
	return textResult(map[string]any{"documents": s.render(ctx, docs, true)})
}

type recentIn struct {
	Source   string `json:"source,omitempty"`
	PersonID string `json:"person_id,omitempty"`
	Since    string `json:"since,omitempty"`
	Until    string `json:"until,omitempty"`
	Limit    int    `json:"limit,omitempty"`
}

func (s *Server) listRecent(ctx context.Context, _ *mcpsdk.CallToolRequest, in recentIn) (*mcpsdk.CallToolResult, any, error) {
	since, err := parseTime(in.Since)
	if err != nil {
		return nil, nil, err
	}
	until, err := parseTime(in.Until)
	if err != nil {
		return nil, nil, err
	}
	person, err := parseUUID(in.PersonID)
	if err != nil {
		return nil, nil, err
	}
	docs, err := s.Store.ListRecent(ctx, in.Source, person, since, until, in.Limit)
	if err != nil {
		return nil, nil, err
	}
	return textResult(map[string]any{"documents": s.render(ctx, docs, false)})
}

type idIn struct {
	ID string `json:"id" jsonschema:"document uuid"`
}

func (s *Server) getDocument(ctx context.Context, _ *mcpsdk.CallToolRequest, in idIn) (*mcpsdk.CallToolResult, any, error) {
	id, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("id: %w", err)
	}
	doc, err := s.Store.GetDocument(ctx, id)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil, errors.New("document not found")
	}
	if err != nil {
		return nil, nil, err
	}
	out := s.render(ctx, []store.Document{doc}, true)
	return textResult(out[0])
}

type resolveIn struct {
	Kind  string `json:"kind" jsonschema:"email, phone, whatsapp_jid, whatsapp_lid, or plaud_speaker"`
	Value string `json:"value" jsonschema:"the handle, for example an email address"`
}

func (s *Server) resolvePerson(ctx context.Context, _ *mcpsdk.CallToolRequest, in resolveIn) (*mcpsdk.CallToolResult, any, error) {
	if in.Kind == "" || in.Value == "" {
		return nil, nil, errors.New("kind and value are required")
	}
	value := strings.TrimSpace(in.Value)
	if in.Kind == "email" {
		value = strings.ToLower(value)
	}
	id, name, confirmed, err := s.Store.FindPerson(ctx, in.Kind, value)
	if err != nil {
		return nil, nil, err
	}
	if id == uuid.Nil {
		return textResult(map[string]any{"found": false})
	}
	return textResult(map[string]any{
		"found": true, "person_id": id.String(), "display_name": safeName(name), "confirmed": confirmed,
	})
}

type listTasksIn struct {
	State       string `json:"state,omitempty" jsonschema:"proposed, accepted, waiting, done, or cancelled"`
	DueForChase bool   `json:"due_for_chase,omitempty"`
	Limit       int    `json:"limit,omitempty"`
}

func (s *Server) listTasks(ctx context.Context, _ *mcpsdk.CallToolRequest, in listTasksIn) (*mcpsdk.CallToolResult, any, error) {
	tasks, err := s.Store.ListTasks(ctx, in.State, in.DueForChase, in.Limit)
	if err != nil {
		return nil, nil, err
	}
	return textResult(map[string]any{"tasks": tasks})
}

type createTaskIn struct {
	Title  string `json:"title"`
	Body   string `json:"body,omitempty"`
	Reason string `json:"reason,omitempty"`
}

func (s *Server) createTask(ctx context.Context, _ *mcpsdk.CallToolRequest, in createTaskIn) (*mcpsdk.CallToolResult, any, error) {
	t, err := s.Store.CreateTask(ctx, in.Title, in.Body, in.Reason)
	if err != nil {
		return nil, nil, err
	}
	return textResult(t)
}

type updateTaskIn struct {
	ID                string `json:"id"`
	State             string `json:"state,omitempty" jsonschema:"proposed, accepted, waiting, done, or cancelled"`
	Reason            string `json:"reason,omitempty"`
	WaitingOnPersonID string `json:"waiting_on_person_id,omitempty"`
	WaitingUntil      string `json:"waiting_until,omitempty" jsonschema:"RFC3339"`
	ChaseAfter        string `json:"chase_after,omitempty" jsonschema:"RFC3339"`
	RecordChase       bool   `json:"record_chase,omitempty" jsonschema:"mark that a chase was sent"`
	DocumentID        string `json:"document_id,omitempty" jsonschema:"evidence document"`
}

func (s *Server) updateTask(ctx context.Context, _ *mcpsdk.CallToolRequest, in updateTaskIn) (*mcpsdk.CallToolResult, any, error) {
	id, err := uuid.Parse(in.ID)
	if err != nil {
		return nil, nil, fmt.Errorf("id: %w", err)
	}
	upd := store.TaskUpdate{State: in.State, Reason: in.Reason, RecordChase: in.RecordChase}
	if in.WaitingOnPersonID != "" {
		pid, err := uuid.Parse(in.WaitingOnPersonID)
		if err != nil {
			return nil, nil, fmt.Errorf("waiting_on_person_id: %w", err)
		}
		upd.WaitingOnPersonID = &pid
		upd.SetWaitingOn = true
	}
	if in.WaitingUntil != "" {
		tm, err := time.Parse(time.RFC3339, in.WaitingUntil)
		if err != nil {
			return nil, nil, fmt.Errorf("waiting_until: %w", err)
		}
		upd.WaitingUntil = &tm
		upd.SetWaitingUntil = true
	}
	if in.ChaseAfter != "" {
		tm, err := time.Parse(time.RFC3339, in.ChaseAfter)
		if err != nil {
			return nil, nil, fmt.Errorf("chase_after: %w", err)
		}
		upd.ChaseAfter = &tm
		upd.SetChaseAfter = true
	}
	if in.DocumentID != "" {
		did, err := uuid.Parse(in.DocumentID)
		if err != nil {
			return nil, nil, fmt.Errorf("document_id: %w", err)
		}
		upd.DocumentID = &did
	}
	t, err := s.Store.UpdateTask(ctx, id, upd)
	if err != nil {
		return nil, nil, err
	}
	return textResult(t)
}

func (s *Server) sourceHealth(ctx context.Context, _ *mcpsdk.CallToolRequest, _ struct{}) (*mcpsdk.CallToolResult, any, error) {
	rows, err := s.Store.ListHealth(ctx)
	if err != nil {
		return nil, nil, err
	}
	return textResult(map[string]any{"sources": rows})
}

type changesIn struct {
	Cursor int64 `json:"cursor,omitempty" jsonschema:"id from the previous page; 0 starts at the beginning"`
	Limit  int   `json:"limit,omitempty"`
}

func (s *Server) changesSince(ctx context.Context, _ *mcpsdk.CallToolRequest, in changesIn) (*mcpsdk.CallToolResult, any, error) {
	rows, err := s.Store.ChangesSince(ctx, in.Cursor, in.Limit)
	if err != nil {
		return nil, nil, err
	}
	next := in.Cursor
	for _, row := range rows {
		if row.ID > next {
			next = row.ID
		}
	}
	return textResult(map[string]any{"changes": rows, "next_cursor": next})
}

// render loads the people the documents point to and builds their views. The
// lookup is by id only and fails soft: without it a sender object just has no
// person fields.
func (s *Server) render(ctx context.Context, docs []store.Document, full bool) []docOut {
	var ids []uuid.UUID
	var chats []string
	seen := map[uuid.UUID]bool{}
	seenChat := map[string]bool{}
	for _, d := range docs {
		if d.Source == "whatsapp" && d.ThreadID != "" && !seenChat[d.ThreadID] {
			seenChat[d.ThreadID] = true
			chats = append(chats, d.ThreadID)
		}
		if d.Source == "whatsapp" && d.PersonID != nil && !seen[*d.PersonID] {
			seen[*d.PersonID] = true
			ids = append(ids, *d.PersonID)
		}
	}
	people, err := s.Store.PersonViews(ctx, ids)
	if err != nil {
		slog.Warn("sender lookup failed")
		people = nil
	}
	tokens, err := s.Store.ThreadTokens(ctx, chats)
	if err != nil {
		// Fail closed: no token means no thread id, never the JID.
		slog.Warn("thread token lookup failed")
		tokens = nil
	}
	return views(docs, full, people, tokens)
}

// views is the one place a document becomes tool output, and so the one place
// the sender object is assembled. A WhatsApp thread id and a title that fell
// back to the chat JID are replaced, so no JID or number reaches a reader.
func views(docs []store.Document, full bool, people map[uuid.UUID]store.PersonView, tokens map[string]string) []docOut {
	out := make([]docOut, 0, len(docs))
	for _, d := range docs {
		body := d.Body
		view := docOut{
			ID: d.ID.String(), Source: d.Source, Kind: d.Kind, ThreadID: d.ThreadID,
			Title: d.Title, Snippet: snippet(body), OccurredAt: d.OccurredAt, Score: d.Score,
		}
		if d.PersonID != nil {
			view.PersonID = d.PersonID.String()
		}
		if d.Source == "whatsapp" {
			// The thread id is the chat JID: show the random token, or nothing.
			view.ThreadID = tokens[d.ThreadID]
			// A title that is itself a number or JID is blanked, as sender
			// names are; Redact still cleans mixed text.
			if waid.LooksLikeIdentifier(d.Title) {
				view.Title = ""
			} else {
				view.Title = waid.Redact(d.Title)
			}
			view.Sender = senderView(d, people)
		}
		if full {
			if len(body) > 8000 {
				body = body[:8000]
			}
			view.Body = body
		}
		out = append(out, view)
	}
	return out
}

func snippet(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > 280 {
		return s[:280] + "…"
	}
	return s
}

func parseTime(s string) (*time.Time, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	tm, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return nil, fmt.Errorf("time %q: %w", s, err)
	}
	return &tm, nil
}

func parseUUID(s string) (*uuid.UUID, error) {
	if strings.TrimSpace(s) == "" {
		return nil, nil
	}
	id, err := uuid.Parse(s)
	if err != nil {
		return nil, fmt.Errorf("uuid %q: %w", s, err)
	}
	return &id, nil
}

func textResult(v any) (*mcpsdk.CallToolResult, any, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, nil, err
	}
	return &mcpsdk.CallToolResult{
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: string(b)}},
	}, v, nil
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// senderView builds the sender object for one WhatsApp document, or nil for a
// message from the owner or one with no sender recorded. Names are display
// data from other people: any that look like a JID or a number are dropped.
func senderView(d store.Document, people map[uuid.UUID]store.PersonView) *senderOut {
	var m struct {
		SenderJID   string `json:"sender_jid"`
		SenderAlt   string `json:"sender_alt"`
		SenderPN    string `json:"sender_pn"`
		ContactName string `json:"sender_contact_name"`
		PushName    string `json:"push_name"`
		FromMe      bool   `json:"from_me"`
	}
	if json.Unmarshal(d.Metadata, &m) != nil || m.FromMe || m.SenderJID == "" {
		return nil
	}
	out := &senderOut{
		PushName: safeName(m.PushName),
		Handle:   waid.Handle(m.SenderJID, m.SenderAlt, m.SenderPN),
	}
	name := ""
	if d.PersonID != nil {
		out.PersonID = d.PersonID.String()
		if p, ok := people[*d.PersonID]; ok {
			out.PersonDisplayName = safeName(p.DisplayName)
			if p.FromContacts {
				name = out.PersonDisplayName // CardDAV FN first
			}
		}
	}
	if name == "" {
		name = safeName(m.ContactName) // then the WhatsApp address-book name
	}
	if name == "" {
		name = out.PushName // push name last: a hint, never a key
	}
	out.SenderName = name
	return out
}

func safeName(s string) string { return waid.SafeName(s) }
