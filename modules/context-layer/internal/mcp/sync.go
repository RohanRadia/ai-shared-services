package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/example-org/ai-context-layer/internal/store"
)

// sync_now (Option C brief 04, ADR-0006 revised).
//
// The tool only INSERTs a row through the store and then POLLS it. It never
// uses LISTEN/NOTIFY, never holds a connection between polls, and never
// reaches the VM directly. The worker claims the row and runs the same
// parameter-free delta it runs on a timer.

const (
	syncPollEvery  = time.Second
	syncWaitMax    = 25 * time.Second
	syncMaxWaiters = 2
)

// syncBackend is the slice of the store the tool uses. Tests supply a fake.
type syncBackend interface {
	CreateSyncRequest(ctx context.Context, source, requester string) (id int64, coalesced bool, err error)
	GetSyncRequest(ctx context.Context, id int64) (store.SyncRequest, error)
}

func (s *Server) initSync() {
	if s.Store != nil {
		s.syncStore = s.Store
	}
	s.syncSem = make(chan struct{}, syncMaxWaiters)
	s.pollEvery = syncPollEvery
	s.waitMax = syncWaitMax
}

func (s *Server) registerSyncNow() {
	s.mcp.AddTool(&mcpsdk.Tool{
		Name: "sync_now",
		Description: "Ask the worker to pull new items now for one source " +
			"(icloud_mail, icloud_calendar, icloud_contacts, notes, reconcile; a client may use only the sources its token allows) " +
			"and wait up to 25 seconds for the result. " +
			"It never resets a checkpoint. WhatsApp is not supported.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"source": map[string]any{
					"type":        "string",
					"description": "icloud_mail, icloud_calendar, icloud_contacts, notes, or reconcile",
				},
			},
			"required":             []string{"source"},
			"additionalProperties": false,
		},
	}, s.syncNow)
}

// Fixed result templates. Only the result code, the count and the id are ever
// interpolated; stored free text and mail content never reach the output.
func syncText(code string, id int64, items int) string {
	switch code {
	case "ok":
		return fmt.Sprintf("sync_now request %d: ok, %d new items landed.", id, items)
	case "no_change":
		return fmt.Sprintf("sync_now request %d: no_change, nothing new.", id)
	case "source_error":
		return fmt.Sprintf("sync_now request %d: source_error, the source could not be pulled.", id)
	case "busy":
		return "sync_now: busy, other sync requests are waiting. Try again shortly."
	case "unsupported":
		return "sync_now: unsupported. Sources are icloud_mail, icloud_calendar, icloud_contacts, notes and reconcile."
	case "timeout":
		return fmt.Sprintf("sync_now request %d: timeout, still running. Ask source_health later.", id)
	case "rate_limited":
		return "sync_now: too many recent requests. Try later."
	}
	return "sync_now: source_error, the source could not be pulled."
}

func syncResult(code string, id int64, items int, isErr bool) *mcpsdk.CallToolResult {
	return &mcpsdk.CallToolResult{
		IsError: isErr,
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: syncText(code, id, items)}},
	}
}

func invalidSync(msg string) *mcpsdk.CallToolResult {
	return &mcpsdk.CallToolResult{
		IsError: true,
		Content: []mcpsdk.Content{&mcpsdk.TextContent{Text: "sync_now: " + msg}},
	}
}

func (s *Server) syncNow(ctx context.Context, req *mcpsdk.CallToolRequest) (*mcpsdk.CallToolResult, error) {
	client := store.Actor(ctx)
	var (
		id      int64
		source  = "other"
		outcome = "invalid"
	)
	defer func() {
		slog.Info("mcp.sync_now", "client", client, "request_id", id, "source", source, "outcome", outcome)
	}()

	// Everything below up to the insert is validation. No row exists until
	// every check has passed.
	if !store.ValidRequester(client) {
		outcome = "refused_no_client"
		client = "" // never log an unvalidated value
		return invalidSync("the calling client could not be identified."), nil
	}
	var args struct {
		Source string `json:"source"`
	}
	raw := req.Params.Arguments
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil || dec.More() {
		outcome = "invalid_args"
		return invalidSync("the only argument is source."), nil
	}
	if args.Source == "" {
		outcome = "invalid_args"
		return invalidSync("source is required."), nil
	}
	// Scope first: a client may only sync the sources in its registry entry.
	// No sync_sources means none. This runs before the validity check, so a
	// notes client learns nothing about the iCloud sources.
	if !s.gate.syncSourcePermitted(client, args.Source) {
		outcome = "source_not_permitted"
		return invalidSync("source_not_permitted."), nil
	}
	if !store.IsSyncSource(args.Source) {
		outcome = "unsupported"
		return syncResult("unsupported", 0, 0, false), nil
	}
	source = args.Source

	if s.syncStore == nil {
		outcome = "error"
		return invalidSync("not available."), nil
	}

	// At most two in-flight waiters per process. The slot is taken before the
	// insert, so a caller that would only be turned away creates no row.
	select {
	case s.syncSem <- struct{}{}:
		defer func() { <-s.syncSem }()
	default:
		outcome = "busy"
		return syncResult("busy", 0, 0, false), nil
	}

	var coalesced bool
	var err error
	id, coalesced, err = s.syncStore.CreateSyncRequest(ctx, source, client)
	if errors.Is(err, store.ErrRateLimited) {
		outcome = "rate_limited"
		return syncResult("rate_limited", 0, 0, false), nil
	}
	if err != nil {
		slog.Error("mcp.sync_now insert failed", "client", client, "source", source, "err", err)
		outcome = "error"
		return invalidSync("could not record the request."), nil
	}

	code, items, err := s.pollSync(ctx, id)
	switch {
	case err != nil:
		outcome = "error"
		slog.Error("mcp.sync_now poll failed", "client", client, "request_id", id, "err", err)
		return invalidSync("could not read the request."), nil
	case code == "":
		code = "timeout"
	}
	outcome = code
	if coalesced {
		outcome += "+coalesced"
	}
	return syncResult(code, id, items, false), nil
}

// pollSync reads the row once per interval until it is finished or waitMax
// passes. Each read takes a pooled connection and returns it straight away.
// An empty code means the wait timed out.
func (s *Server) pollSync(ctx context.Context, id int64) (string, int, error) {
	wait := time.NewTimer(s.waitMax)
	defer wait.Stop()
	tick := time.NewTicker(s.pollEvery)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return "", 0, ctx.Err()
		case <-wait.C:
			return "", 0, nil
		case <-tick.C:
		}
		r, err := s.syncStore.GetSyncRequest(ctx, id)
		if err != nil {
			return "", 0, err
		}
		if r.Status == "done" || r.Status == "failed" {
			code := r.ResultCode
			switch code {
			case "ok", "no_change", "source_error", "busy":
			default:
				code = "source_error"
			}
			items := r.ItemsNew
			if items < 0 || items > 100000 {
				items = 0
			}
			return code, items, nil
		}
	}
}
