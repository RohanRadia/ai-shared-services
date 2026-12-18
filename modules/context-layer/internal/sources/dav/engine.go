package dav

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/example-org/ai-context-layer/internal/ingest"
)

// FullListingEvery is how often every collection is listed in full to catch
// deletes the sync report missed (brief 05, SA-316). The time of the last full
// listing lives in the checkpoint, so it survives restarts and needs no
// scheduler.
const FullListingEvery = 7 * 24 * time.Hour

// ConfirmAfter is how long a collection must stay missing, or a mass delete
// must stay proposed, before it is applied (SA-407). A single pass, however
// complete it looks, never removes a collection's data on its own.
const ConfirmAfter = time.Hour

// MassDeleteMin and MassDeleteFraction set the largest delete one pass may
// apply to a collection without a confirming pass: max(20, 50% of its items).
const (
	MassDeleteMin      = 20
	MassDeleteFraction = 0.5
)

func massDeleteLimit(items int) int {
	return max(MassDeleteMin, int(float64(items)*MassDeleteFraction))
}

// ErrIgnore is returned by Parse for a resource that is valid but not wanted
// (a VTODO, a card without a name). It is counted, not reported as degraded.
var ErrIgnore = errors.New("dav: resource ignored")

// Obj is what the checkpoint remembers about one resource.
type Obj struct {
	ETag string `json:"e,omitempty"`
	UID  string `json:"u,omitempty"`
}

// State is the checkpoint for one collection (one calendar or address book).
type State struct {
	SyncToken string         `json:"sync_token,omitempty"`
	CTag      string         `json:"ctag,omitempty"`
	Objects   map[string]Obj `json:"objects,omitempty"` // by absolute href

	// MissingSince is when Discover first stopped listing this collection.
	MissingSince *time.Time `json:"missing_since,omitempty"`
	// MassSince is when a pass first proposed a delete larger than
	// massDeleteLimit. Nothing was deleted then; a pass at least ConfirmAfter
	// later that proposes it again applies it.
	MassSince *time.Time `json:"mass_since,omitempty"`
}

func (s State) clone() State {
	o := make(map[string]Obj, len(s.Objects))
	for k, v := range s.Objects {
		o[k] = v
	}
	s.Objects = o
	return s
}

// Cursor is the persisted checkpoint for a source.
type Cursor struct {
	Collections     map[string]State `json:"collections,omitempty"`
	LastFullListing *time.Time       `json:"last_full_listing,omitempty"`
}

// DecodeCursor reads a stored checkpoint; nil or unreadable is empty.
func DecodeCursor(raw json.RawMessage) Cursor {
	var c Cursor
	if len(raw) > 0 && string(raw) != "null" {
		_ = json.Unmarshal(raw, &c)
	}
	if c.Collections == nil {
		c.Collections = map[string]State{}
	}
	return c
}

// Encode serialises the cursor.
func (c Cursor) Encode() (json.RawMessage, error) { return json.Marshal(c) }

func (c Cursor) clone() Cursor {
	o := Cursor{Collections: make(map[string]State, len(c.Collections)), LastFullListing: c.LastFullListing}
	for k, v := range c.Collections {
		o.Collections[k] = v
	}
	return o
}

// Origin says where a resource came from. It goes into the landed payload.
type Origin struct {
	Account    string
	Collection string
}

// Tombstoner removes one landed item that the server reported deleted.
// store.Store satisfies it through a SECURITY DEFINER function.
type Tombstoner interface {
	TombstoneSourceItem(ctx context.Context, source, sourceID string) (bool, error)
}

// Puller is the shared CalDAV/CardDAV pull. caldav and carddav wrap it.
type Puller struct {
	Source string // ingest source name: calendar or contacts
	Kind   string // DAV resourcetype: calendar or addressbook
	URL    string

	Username, Password string
	// Creds, when set, is called on every pull so a rotated secret is picked up.
	Creds func(ctx context.Context) (user, pass string, err error)

	// Parse turns one GET body into the source id (the UID), the landed JSON
	// and a timestamp. It must be deterministic and must not log content.
	Parse func(body []byte, o Origin) (uid string, payload []byte, received time.Time, err error)

	Deleter Tombstoner
	HTTP    *http.Client
	Hosts   *regexp.Regexp // tests only
	Now     func() time.Time

	MaxResource, MaxRun int64
}

// Name implements ingest.Puller.
func (p *Puller) Name() string { return p.Source }

func configured(v string) bool {
	switch v {
	case "", "REPLACE_ME", "unused", "changeme":
		return false
	}
	return true
}

type stats struct {
	collections, unchanged, fetched, skipped, ignored, deleted int
}

// Pull implements ingest.Puller. Every raw item of a collection is landed (the
// emit call returns) before that collection's token and ctag appear in the
// cursor, and the runner saves the cursor only after Pull returns.
func (p *Puller) Pull(ctx context.Context, cursor json.RawMessage, emit func(context.Context, ingest.Item) error) (json.RawMessage, error) {
	user, pass := p.Username, p.Password
	if p.Creds != nil {
		var err error
		if user, pass, err = p.Creds(ctx); err != nil {
			return cursor, err
		}
	}
	if !configured(user) || !configured(pass) {
		return cursor, fmt.Errorf("%w: set ICLOUD_USERNAME (the Apple Account address) and ICLOUD_APP_PASSWORD for %s", ingest.ErrNotConfigured, p.Source)
	}
	if p.Deleter == nil {
		return cursor, fmt.Errorf("%s: no tombstoner configured", p.Source)
	}
	now := time.Now
	if p.Now != nil {
		now = p.Now
	}
	start, err := url.Parse(p.URL)
	if err != nil {
		return cursor, fmt.Errorf("%s: bad url", p.Source)
	}
	c := &Client{Username: user, Password: pass, HTTP: p.HTTP, Hosts: p.Hosts, MaxResource: p.MaxResource, MaxRun: p.MaxRun}

	cols, err := c.Discover(ctx, p.URL, p.Kind)
	if err != nil {
		return cursor, fmt.Errorf("%s discover: %w", p.Source, err)
	}
	cur := DecodeCursor(cursor)
	t := now()
	full := cur.LastFullListing == nil || t.Sub(*cur.LastFullListing) >= FullListingEvery
	out := cur.clone()
	var st stats
	progressed := false
	var runErr error

	sort.Slice(cols, func(i, j int) bool { return cols[i].Href < cols[j].Href })
	e := &engine{p: p, c: c, emit: emit, st: &st, account: user, now: now}
	present := map[string]bool{}
	for _, col := range cols {
		href, err := c.Resolve(start, col.Href)
		if err != nil {
			runErr = err
			break
		}
		st.collections++
		present[href.String()] = true
		prev := cur.Collections[href.String()]
		prev.MissingSince = nil // listed again: the absence clock restarts
		next, err := e.syncCollection(ctx, href.String(), col, prev, full)
		if err != nil {
			if errors.Is(err, ErrRunBudget) {
				// Keep which objects landed so the next run resumes; the token
				// and ctag are not part of next on this path.
				out.Collections[href.String()] = next
				progressed = true
			}
			runErr = err
			break
		}
		out.Collections[href.String()] = next
		progressed = true
	}
	if runErr == nil {
		// Only a pass that listed every collection and synced them all may say
		// a collection has gone.
		if err := e.vanished(ctx, cur, &out, present, t); err != nil {
			runErr = err
			progressed = true
		}
	}
	slog.Info("dav pull", "source", p.Source, "collections", st.collections, "unchanged", st.unchanged,
		"fetched", st.fetched, "skipped", st.skipped, "ignored", st.ignored, "deleted", st.deleted, "full", full)
	if st.skipped > 0 {
		ingest.Degrade(ctx, fmt.Sprintf("skipped %d oversize or unreadable resources", st.skipped))
	}
	if runErr != nil {
		runErr = fmt.Errorf("%s: %w", p.Source, runErr)
		if progressed {
			if raw, err := out.Encode(); err == nil {
				return nil, &ingest.CheckpointError{Err: runErr, Cursor: raw}
			}
		}
		return cursor, runErr
	}
	if full {
		out.LastFullListing = &t
	}
	return out.Encode()
}

type engine struct {
	p       *Puller
	c       *Client
	emit    func(context.Context, ingest.Item) error
	st      *stats
	account string
	now     func() time.Time
}

// vanished handles collections the cursor knows and Discover no longer lists.
// The first pass that misses one records missing_since and touches nothing. A
// pass at least ConfirmAfter later that still misses it tombstones its items
// and drops its state. A UID that is live in a collection that is still listed
// (a card moved between books) is not tombstoned.
func (e *engine) vanished(ctx context.Context, cur Cursor, out *Cursor, present map[string]bool, t time.Time) error {
	live := map[string]bool{}
	for h, s := range out.Collections {
		if present[h] {
			for _, o := range s.Objects {
				if o.UID != "" {
					live[o.UID] = true
				}
			}
		}
	}
	hrefs := make([]string, 0)
	for h := range cur.Collections {
		if !present[h] {
			hrefs = append(hrefs, h)
		}
	}
	sort.Strings(hrefs)
	for _, h := range hrefs {
		s := cur.Collections[h]
		if s.MissingSince == nil {
			s.MissingSince = &t
			out.Collections[h] = s
			continue
		}
		if t.Sub(*s.MissingSince) < ConfirmAfter {
			continue // out already holds s with the original clock
		}
		uids := make([]string, 0, len(s.Objects))
		for _, o := range s.Objects {
			if o.UID != "" && !live[o.UID] {
				uids = append(uids, o.UID)
			}
		}
		sort.Strings(uids)
		for _, uid := range uids {
			if _, err := e.p.Deleter.TombstoneSourceItem(ctx, e.p.Source, uid); err != nil {
				return fmt.Errorf("tombstone vanished collection: %w", err)
			}
			e.st.deleted++
		}
		delete(out.Collections, h)
	}
	return nil
}

func collectionName(col Prop) string {
	if col.DisplayName != "" {
		return col.DisplayName
	}
	h := strings.TrimRight(col.Href, "/")
	return h[strings.LastIndex(h, "/")+1:]
}

// syncCollection brings one collection up to date. On error it returns prev
// unchanged, except for ErrRunBudget where it returns the objects that did land
// (still with the old token and ctag).
func (e *engine) syncCollection(ctx context.Context, colURL string, desc Prop, prev State, full bool) (State, error) {
	if prev.Objects == nil {
		prev.Objects = map[string]Obj{}
	}
	// A collection this account has never synced is a backfill: its items are
	// claimed behind live changes (c-13 priority bands). Everything after the
	// first pass, including the weekly full listing, only lands changes.
	initial := prev.CTag == "" && prev.SyncToken == "" && len(prev.Objects) == 0
	// A held mass delete is confirmed by a full listing, which is the only
	// answer that can say what is missing; the ctag and token shortcuts are off.
	if !full && prev.MassSince == nil && prev.CTag != "" && desc.CTag == prev.CTag {
		e.st.unchanged++
		return prev, nil
	}
	base, _ := url.Parse(colURL)
	next := prev.clone()
	next.CTag = desc.CTag

	type change struct{ href, etag string }
	var changes []change
	deleted := map[string]bool{}
	newToken := ""

	tokenMode := !full && prev.SyncToken != "" && prev.MassSince == nil
	if tokenMode {
		props, tok, err := e.c.ReportSync(ctx, colURL, prev.SyncToken)
		switch {
		case IsGone(err):
			tokenMode = false // stale token: full listing below, token cleared
		case err != nil:
			return prev, err
		default:
			newToken = tok
			if newToken == "" {
				newToken = prev.SyncToken
			}
			for _, pr := range props {
				u, err := e.c.Resolve(base, pr.Href)
				if err != nil {
					return prev, err
				}
				h := u.String()
				if h == colURL || strings.TrimRight(h, "/") == strings.TrimRight(colURL, "/") {
					continue
				}
				if pr.Status == http.StatusNotFound {
					deleted[h] = true
				} else if prev.Objects[h].ETag == "" || prev.Objects[h].ETag != pr.ETag {
					changes = append(changes, change{h, pr.ETag})
				}
			}
		}
	}
	if !tokenMode {
		props, err := e.c.Propfind(ctx, colURL, "1", listingProps)
		if err != nil {
			return prev, err
		}
		seen := map[string]bool{}
		for _, pr := range props {
			if pr.HasType(e.p.Kind) || pr.HasType("collection") {
				continue
			}
			u, err := e.c.Resolve(base, pr.Href)
			if err != nil {
				return prev, err
			}
			h := u.String()
			if strings.TrimRight(h, "/") == strings.TrimRight(colURL, "/") || pr.Status == http.StatusNotFound {
				continue
			}
			seen[h] = true
			if prev.Objects[h].ETag == "" || prev.Objects[h].ETag != pr.ETag {
				changes = append(changes, change{h, pr.ETag})
			}
		}
		for h := range prev.Objects {
			if !seen[h] {
				deleted[h] = true
			}
		}
		newToken = desc.SyncToken // taken before the listing: a race re-reads, never skips
	}
	sort.Slice(changes, func(i, j int) bool { return changes[i].href < changes[j].href })

	// Mass-delete guard (SA-407). A successful but wrong answer (an empty
	// listing, a truncated one) must not wipe a collection in one pass. A delete
	// larger than max(20, 50%) of the collection's items is held: nothing is
	// removed, the token and ctag stay where they were so the next pass sees the
	// same deletes, and a pass at least ConfirmAfter later that proposes it
	// again applies it.
	held := false
	if len(deleted) > massDeleteLimit(len(prev.Objects)) {
		switch {
		case prev.MassSince == nil:
			held = true
			next.MassSince = ptr(e.now())
		case e.now().Sub(*prev.MassSince) < ConfirmAfter:
			held = true // the clock keeps its first value
		default:
			next.MassSince = nil // confirmed
		}
	} else {
		next.MassSince = nil
	}
	if held {
		slog.Warn("dav mass delete held", "source", e.p.Source, "proposed", len(deleted), "items", len(prev.Objects))
		deleted = map[string]bool{}
	}

	// Deletes first: a card moved to another address book has a new href and the
	// same UID, and the new copy must be landed after the old one is removed.
	live := map[string]bool{}
	for h, o := range prev.Objects {
		if !deleted[h] && o.UID != "" {
			live[o.UID] = true
		}
	}
	hrefs := make([]string, 0, len(deleted))
	for h := range deleted {
		hrefs = append(hrefs, h)
	}
	sort.Strings(hrefs)
	for _, h := range hrefs {
		if uid := prev.Objects[h].UID; uid != "" && !live[uid] {
			if _, err := e.p.Deleter.TombstoneSourceItem(ctx, e.p.Source, uid); err != nil {
				return prev, err
			}
		}
		delete(next.Objects, h)
		e.st.deleted++
	}

	origin := Origin{Account: e.account, Collection: collectionName(desc)}
	partial := func(err error) (State, error) {
		if errors.Is(err, ErrRunBudget) {
			p := prev.clone()
			p.Objects = next.Objects
			p.MassSince = next.MassSince
			return p, err
		}
		return prev, err
	}
	for _, ch := range changes {
		resp, err := e.c.Do(ctx, "GET", ch.href, map[string]string{"Accept": "text/calendar, text/vcard, */*"}, nil)
		var se *StatusError
		switch {
		case errors.Is(err, ErrTooLarge):
			// Cut off and skipped: remember the etag so it is not refetched
			// until it changes.
			e.st.skipped++
			next.Objects[ch.href] = Obj{ETag: ch.etag, UID: prev.Objects[ch.href].UID}
			continue
		case errors.As(err, &se) && se.Status == http.StatusNotFound:
			if uid := prev.Objects[ch.href].UID; uid != "" && !live[uid] {
				if _, err := e.p.Deleter.TombstoneSourceItem(ctx, e.p.Source, uid); err != nil {
					return partial(err)
				}
			}
			delete(next.Objects, ch.href)
			e.st.deleted++
			continue
		case err != nil:
			return partial(err)
		}
		e.st.fetched++
		etag := ch.etag
		if etag == "" {
			etag = strings.Trim(resp.Header.Get("ETag"), `"`)
		}
		uid, payload, received, err := e.p.Parse(resp.Body, origin)
		if errors.Is(err, ErrIgnore) {
			e.st.ignored++
			next.Objects[ch.href] = Obj{ETag: etag}
			continue
		}
		if err != nil || uid == "" {
			e.st.skipped++
			next.Objects[ch.href] = Obj{ETag: etag, UID: prev.Objects[ch.href].UID}
			continue
		}
		if err := e.emit(ctx, ingest.Item{SourceID: uid, ReceivedAt: received, Payload: payload, Backlog: initial}); err != nil {
			return partial(err)
		}
		next.Objects[ch.href] = Obj{ETag: etag, UID: uid}
	}
	next.SyncToken = newToken
	if held {
		next.SyncToken, next.CTag = prev.SyncToken, prev.CTag
	}
	return next, nil
}

func ptr[T any](v T) *T { return &v }
