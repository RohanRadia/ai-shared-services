package notes

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/worker"
)

// DefaultPoll is NOTES_POLL_SECONDS when unset.
const DefaultPoll = 120 * time.Second

// PauseRSS is the worker RSS at which notes-sync skips a cycle.
const PauseRSS = 450 << 20

// DefaultRepo is the memory repo the indexer reads.
const DefaultRepo = "example-org/ai-context"

// DefaultRef is the branch.
const DefaultRef = "main"

// Crash step names for FF-VL-13.
const (
	CrashFetch      = "fetch"
	CrashParse      = "parse"
	CrashEmbed      = "embed"
	CrashFileTxn    = "file_txn"
	CrashCheckpoint = "checkpoint"
)

// Metrics is the in-memory snapshot the heartbeat logs. No paths or text.
type Metrics struct {
	mu            sync.Mutex
	LagS          int64
	Pending       int64
	PendingChunks int64
	EmbedUSDMTD   float64
	Unlabelled    int64
}

// Snapshot returns a copy of the current values.
func (m *Metrics) Snapshot() (lag, pending, pendingChunks int64, usd float64) {
	if m == nil {
		return 0, 0, 0, 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.LagS, m.Pending, m.PendingChunks, m.EmbedUSDMTD
}

func (m *Metrics) set(lag, pending, pendingChunks, unlabelled int64, usd float64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.LagS, m.Pending, m.PendingChunks, m.Unlabelled, m.EmbedUSDMTD = lag, pending, pendingChunks, unlabelled, usd
	m.mu.Unlock()
}

// Attrs returns heartbeat field/value pairs.
func (m *Metrics) Attrs() []any {
	lag, pending, chunks, usd := m.Snapshot()
	return []any{
		"notes_lag_s", lag,
		"notes_pending", pending,
		"notes_pending_chunks", chunks,
		"notes_embed_usd_mtd", usd,
	}
}

// Indexer runs one notes-sync cycle against a GitHub client and the notes
// store (context_notes role).
type Indexer struct {
	Store  *store.Store
	Client *Client
	Embed  embed.Embedder
	// ReadDisableSecret, if set, is consulted at the start of each cycle
	// for costed embedders. A missing secret version (404) is not disabled;
	// any other read error disables costed embedding only.
	ReadDisableSecret func(context.Context) ([]byte, error)
	EmbedModel        string
	ChunkerVersion    int
	Owner             string
	Repo              string
	Ref               string
	Metrics           *Metrics
	RSS               func() int64
	PauseAt           int64
	Now               func() time.Time

	// CrashAt / CrashPath inject a failure for FF-VL-13. Empty means off.
	CrashAt   string
	CrashPath string

	// Stats for tests.
	Writes     int64
	EmbedCalls int
	Cycles     int
	LastHalt   string

	runID string
}

// NotesEnabled reports NOTES_ENABLED (default false).
func NotesEnabled(getenv func(string) string) bool {
	if getenv == nil {
		getenv = os.Getenv
	}
	switch strings.ToLower(strings.TrimSpace(getenv("NOTES_ENABLED"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

// PollInterval is NOTES_POLL_SECONDS, default 120.
func PollInterval(getenv func(string) string) time.Duration {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv("NOTES_POLL_SECONDS"))
	if raw == "" {
		return DefaultPoll
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 {
		return DefaultPoll
	}
	return time.Duration(n) * time.Second
}

// RepoFromEnv returns owner, name, ref.
func RepoFromEnv(getenv func(string) string) (owner, repo, ref string) {
	if getenv == nil {
		getenv = os.Getenv
	}
	spec := strings.TrimSpace(getenv("NOTES_REPO"))
	if spec == "" {
		spec = DefaultRepo
	}
	owner, repo, _ = strings.Cut(spec, "/")
	if repo == "" {
		owner, repo = "example-org", spec
	}
	ref = strings.TrimSpace(getenv("NOTES_REF"))
	if ref == "" {
		ref = DefaultRef
	}
	return owner, repo, ref
}

// DefaultEmbedReserveUSD is the L1 per-call reservation used when wrapping a
// costing embedder. It is well under the per-row ReservedUSDMax.
const DefaultEmbedReserveUSD = 0.001

// NewEmbedder returns the notes embedder. Default is hash, returned as
// embed.Hash directly: the hash path must not be wrapped in LedgerEmbedder
// (Architect; hash tests stay off the ledger). Vertex and OpenAI are wrapped in
// LedgerEmbedder and require a ledger: reserve before every call.
// NOTES_VERTEX_LOCATION defaults to europe-west2 and is independent of
// VERTEX_LOCATION / EMBEDDER. Location "global" is rejected.
func NewEmbedder(getenv func(string) string, lg *store.Ledger) (embed.Embedder, string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	name := strings.ToLower(strings.TrimSpace(getenv("NOTES_EMBEDDER")))
	if name == "" {
		name = "hash"
	}
	switch name {
	case "hash":
		return embed.Hash{}, store.HashEmbedModel, nil
	case "vertex":
		if lg == nil {
			return nil, name, fmt.Errorf("NOTES_EMBEDDER=vertex requires a spend ledger")
		}
		project := strings.TrimSpace(getenv("NOTES_VERTEX_PROJECT"))
		if project == "" {
			project = strings.TrimSpace(getenv("VERTEX_PROJECT"))
		}
		if project == "" {
			return nil, name, fmt.Errorf("NOTES_EMBEDDER=vertex requires NOTES_VERTEX_PROJECT or VERTEX_PROJECT")
		}
		loc := strings.TrimSpace(getenv("NOTES_VERTEX_LOCATION"))
		if loc == "" {
			loc = "europe-west2"
		}
		task := strings.ToUpper(strings.TrimSpace(getenv("NOTES_VERTEX_TASK_TYPE")))
		if task == "" {
			task = embed.TaskDocument
		}
		inner := &embed.Vertex{Project: project, Location: loc, TaskType: task}
		model := inner.ModelName()
		return &LedgerEmbedder{
			Inner:      inner,
			Ledger:     lg,
			Caller:     "notes-sync",
			Model:      model,
			Purpose:    store.PurposeEmbedDoc,
			ReserveUSD: DefaultEmbedReserveUSD * float64(embed.VertexMaxTries),
		}, model, nil
	case "openai":
		if lg == nil {
			return nil, name, fmt.Errorf("NOTES_EMBEDDER=openai requires a spend ledger")
		}
		base := strings.TrimSpace(getenv("OPENAI_BASE_URL"))
		key := strings.TrimSpace(getenv("OPENAI_API_KEY"))
		modelName := strings.TrimSpace(getenv("OPENAI_EMBED_MODEL"))
		if base == "" || key == "" || modelName == "" {
			return nil, name, fmt.Errorf("NOTES_EMBEDDER=openai requires OPENAI_BASE_URL, OPENAI_API_KEY and OPENAI_EMBED_MODEL")
		}
		inner := &embed.OpenAI{BaseURL: base, APIKey: key, Model: modelName}
		model := "openai:" + modelName
		return &LedgerEmbedder{
			Inner:      inner,
			Ledger:     lg,
			Caller:     "notes-sync",
			Model:      model,
			Purpose:    store.PurposeEmbedDoc,
			ReserveUSD: DefaultEmbedReserveUSD * float64(embed.VertexMaxTries),
		}, model, nil
	default:
		return nil, name, fmt.Errorf("unknown NOTES_EMBEDDER %q", name)
	}
}

// NewQueryEmbedder is the MCP search_notes embedder: the same backend as
// NewEmbedder, but documents stay on the indexer path. Query embeds use
// RETRIEVAL_QUERY, purpose embed_query, and a per-request Caller (set with
// ForCaller). Hash is still unwrapped and does not reserve.
func NewQueryEmbedder(getenv func(string) string, lg *store.Ledger) (embed.Embedder, string, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	wrapped, model, err := NewEmbedder(func(k string) string {
		if k == "NOTES_VERTEX_TASK_TYPE" {
			return embed.TaskQuery
		}
		return getenv(k)
	}, lg)
	if err != nil {
		return nil, model, err
	}
	if le, ok := wrapped.(*LedgerEmbedder); ok {
		le.Purpose = store.PurposeEmbedQuery
		le.Caller = ""
		// Query task type is set on the inner Vertex via NOTES_VERTEX_TASK_TYPE.
		if v, ok := le.Inner.(*embed.Vertex); ok {
			v.TaskType = embed.TaskQuery
		}
	}
	return wrapped, model, nil
}

// EmbedModelName is the chunk-key model for an embedder (hash unless costed).
func EmbedModelName(e embed.Embedder) string {
	switch x := e.(type) {
	case *LedgerEmbedder:
		if x != nil && x.Model != "" {
			return x.Model
		}
	case *embed.Vertex:
		return x.ModelName()
	case embed.Hash, *embed.Hash:
		return store.HashEmbedModel
	}
	return store.HashEmbedModel
}

// IsCosted reports a LedgerEmbedder (reserve-before-call) as opposed to hash.
func IsCosted(e embed.Embedder) bool {
	_, ok := e.(*LedgerEmbedder)
	return ok
}

// Cycle runs one whole-tree index pass. It is safe to call again after a
// crash: the next pass re-diffs HEAD and finishes unfinished work.
func (idx *Indexer) Cycle(ctx context.Context) error {
	idx.Cycles++
	idx.LastHalt = ""
	if idx.Now == nil {
		idx.Now = time.Now
	}
	if idx.ChunkerVersion <= 0 {
		idx.ChunkerVersion = store.ChunkerVersion
	}
	if idx.EmbedModel == "" {
		idx.EmbedModel = store.HashEmbedModel
	}
	if idx.Ref == "" {
		idx.Ref = DefaultRef
	}
	if idx.PauseAt <= 0 {
		idx.PauseAt = PauseRSS
	}
	rssFn := idx.RSS
	if rssFn == nil {
		rssFn = worker.RSSBytes
	}
	if rssFn() > idx.PauseAt {
		slog.Info("notes_paused_rss", "rss_mib", rssFn()>>20)
		return nil
	}

	repoKey := idx.Owner + "/" + idx.Repo
	idx.runID = fmt.Sprintf("notes-%d", idx.Now().UTC().UnixNano())
	idx.applyLedgerCycleState(ctx)
	defer idx.logEmbedCapped(ctx)

	info, err := idx.Client.Repo(ctx, idx.Owner, idx.Repo)
	if err != nil {
		return idx.halt(ctx, err)
	}
	_ = info

	cp, err := idx.Store.GetNotesCheckpoint(ctx, repoKey)
	if err != nil {
		return err
	}
	etag := ""
	if cp.ETag != nil {
		etag = *cp.ETag
	}

	head, err := idx.Client.Commit(ctx, idx.Owner, idx.Repo, idx.Ref, etag)
	switch {
	case errors.Is(err, ErrNotModified):
		// A 304 does not include the commit SHA (client.go). Do not
		// short-circuit on last_indexed_sha merely being non-nil (Architect B1).
		// Re-fetch without If-None-Match so we know HEAD; if that still
		// leaves HEAD unknown, fall through to a full listing.
		head, err = idx.Client.Commit(ctx, idx.Owner, idx.Repo, idx.Ref, "")
		if err != nil {
			return idx.halt(ctx, err)
		}
		pending, _ := idx.Store.PendingNotesCount(ctx)
		nulls, _ := idx.Store.NotesPendingChunks(ctx)
		bound := cp.LastIndexedSHA != nil && head.SHA != "" && *cp.LastIndexedSHA == head.SHA
		// A model change (hash → vertex) must not short-circuit: existing
		// hash rows would look "clean" (no nulls, SHA bound) and the new
		// model would never be written.
		sameModel := cp.EmbedModel == idx.EmbedModel
		if pending == 0 && nulls == 0 && bound && sameModel {
			if err := idx.refreshMetrics(ctx, head.SHA, head.Committed); err != nil {
				return err
			}
			// Run the 03:30 audit even on a clean 304.
			idx.maybeAudit(ctx, head.SHA, nil)
			return nil
		}
		// HEAD changed, SHA unknown, or unfinished work: full listing.
	case err != nil:
		return idx.halt(ctx, err)
	}
	// Persist the commits ETag only in AdvanceNotesCheckpoint (Architect B1).
	// Do not call SaveNotesETag here: a crash mid-tree would bind a new
	// ETag to an unfinished last_indexed_sha and a later 304 could skip work.

	if cp.LastIndexedSHA != nil && *cp.LastIndexedSHA != "" && *cp.LastIndexedSHA != head.SHA {
		cmp, cerr := idx.Client.Compare(ctx, idx.Owner, idx.Repo, *cp.LastIndexedSHA, head.SHA)
		if cerr == nil && (cmp.Status == "diverged" || cmp.Status == "behind") {
			slog.Warn("notes_history_rewritten", "status", cmp.Status)
		}
	}

	tree, err := idx.Client.Tree(ctx, idx.Owner, idx.Repo, head.SHA)
	if err != nil {
		return idx.halt(ctx, err)
	}

	want := map[string]TreeEntry{}
	for _, e := range tree {
		if !SafeTreePath(e.Path) {
			continue
		}
		if e.Mode == modeSymlink || e.Mode == modeSubmodule || e.Type == "commit" {
			continue
		}
		if e.Type != "blob" {
			continue
		}
		if IndexablePath(e.Path) || Excluded(e.Path) {
			want[e.Path] = e
		}
	}

	have, err := idx.Store.ListNoteIndex(ctx)
	if err != nil {
		return err
	}
	haveByPath := map[string]store.NoteFileRow{}
	for _, r := range have {
		haveByPath[r.Path] = r
	}

	// Write new and changed paths first so a rename (same blob, new path)
	// is present before the old path is excluded; otherwise the shared
	// chunks would be purged and re-embedded in the same cycle.
	paths := make([]string, 0, len(want))
	for path := range want {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		ent := want[path]
		if err := ctx.Err(); err != nil {
			return err
		}
		if Excluded(path) || !IndexablePath(path) {
			continue
		}
		if existing, ok := haveByPath[path]; ok && existing.Present && existing.BlobSHA == ent.SHA {
			// Unchanged (path, blob_sha). Still retry if it is in the
			// pending queue (previous cycle failed after the write?).
			// Otherwise skip: 0 writes, 0 embeds (FF-VL-03), including
			// renames which appear as a new path with the same blob — those
			// are a different path and fall through to indexFile, which
			// reuses chunks by blob_sha and does not re-embed.
			// A model change (hash → vertex) also falls through: there are
			// no chunks yet for idx.EmbedModel, so indexFile writes a new
			// set and leaves the old model's rows in place.
			pending, _ := idx.Store.ListNotesPending(ctx)
			queued := false
			for _, p := range pending {
				if p.Path == path {
					queued = true
					break
				}
			}
			n, nerr := idx.Store.BlobChunkCount(ctx, ent.SHA, idx.EmbedModel)
			if !queued && nerr == nil && n > 0 {
				continue
			}
		}
		if err := idx.indexFile(ctx, path, ent, head.SHA); err != nil {
			// Failure is recorded in notes_pending (transient) or handled as
			// a permanent parse failure (no pending). If we could not write
			// the pending row, abort before the checkpoint.
			if errors.Is(err, errPendingWrite) {
				return err
			}
			continue
		}
	}

	// Paths in the index that are missing from the tree, or now excluded, are
	// purged this cycle (SA-002).
	for path, row := range haveByPath {
		ent, ok := want[path]
		drop := !ok || Excluded(path)
		if !drop && ok && !IndexablePath(path) {
			drop = true
		}
		if drop && row.Present {
			if err := idx.crash(CrashFileTxn, path); err != nil {
				_ = idx.Store.PutNotesPending(ctx, path, row.BlobSHA, "crash:file_txn")
				return err
			}
			if _, err := idx.Store.ExcludeOrRemoveNote(ctx, path); err != nil {
				if perr := idx.recordPending(ctx, path, row.BlobSHA, "purge"); perr != nil {
					return perr
				}
				continue
			}
		}
		_ = ent
	}

	if err := idx.backfill(ctx); err != nil {
		slog.Warn("notes_backfill_failed", "err", errKind(err))
	}

	if err := idx.crash(CrashCheckpoint, ""); err != nil {
		return err
	}
	if _, err := idx.Store.AdvanceNotesCheckpoint(ctx, repoKey, head.SHA, nullableTime(head.Committed), idx.ChunkerVersion, idx.EmbedModel, head.ETag); err != nil {
		return err
	}
	if err := idx.refreshMetrics(ctx, head.SHA, head.Committed); err != nil {
		return err
	}
	idx.maybeAudit(ctx, head.SHA, tree)
	return nil
}

func nullableTime(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

func (idx *Indexer) indexFile(ctx context.Context, path string, ent TreeEntry, commit string) error {
	if !SafeTreePath(path) {
		return nil
	}
	if err := idx.crash(CrashFetch, path); err != nil {
		return idx.failTransient(ctx, path, ent.SHA, "crash:fetch", err)
	}
	raw, err := idx.Client.Blob(ctx, idx.Owner, idx.Repo, ent.SHA)
	if err != nil {
		if errors.Is(err, ErrUnauthorized) {
			RefreshGitHubToken(ctx)
		}
		return idx.failTransient(ctx, path, ent.SHA, "fetch", err)
	}
	if raw == nil {
		// too large or binary: treat as excluded (do not store).
		if _, err := idx.Store.ExcludeOrRemoveNote(ctx, path); err != nil {
			return idx.failTransient(ctx, path, ent.SHA, "exclude", err)
		}
		return nil
	}
	if err := idx.crash(CrashParse, path); err != nil {
		return idx.failTransient(ctx, path, ent.SHA, "crash:parse", err)
	}
	parsed, err := ParseFrontMatter(raw)
	if err != nil {
		return idx.failPermanent(ctx, path, ent.SHA, err)
	}
	if parsed.Matter.SpecialCategory() || parsed.Matter.EmbedDisabled() {
		if parsed.Matter.SpecialCategory() {
			// No path: special-category must never be stored; logging the
			// event is enough. Third-party paths are also never logged.
			slog.Warn("notes_special_category")
		}
		if _, err := idx.Store.ExcludeOrRemoveNote(ctx, path); err != nil {
			return idx.failTransient(ctx, path, ent.SHA, "exclude", err)
		}
		return nil
	}

	title := parsed.Matter.Title
	fm := FrontMatterJSON(parsed.Matter)
	file := store.NoteFileRow{
		Path:        path,
		BlobSHA:     ent.SHA,
		CommitSHA:   commit,
		NoteID:      ptrString(parsed.Matter.ID),
		NoteType:    ptrString(parsed.Matter.Type),
		Status:      parsed.Matter.StatusOrDefault(),
		Sensitivity: parsed.Matter.Sensitivity,
		Audience:    parsed.Matter.AudienceOrDefault(),
		AuthorAgent: ptrString(parsed.Matter.Provenance.Agent),
		TaskID:      ptrString(parsed.Matter.Provenance.Task),
		Title:       title,
		FrontMatter: fm,
		NoteUpdated: parsed.Matter.Updated,
		Present:     true,
	}
	if n, err := idx.Store.BlobChunkCount(ctx, ent.SHA, idx.EmbedModel); err == nil && n > 0 {
		writes, err := idx.Store.AttachNoteFile(ctx, file, idx.EmbedModel)
		if errors.Is(err, store.ErrChunksMissing) {
			// Concurrent purge won the race; fall through to a full upsert.
		} else if err != nil {
			if perr := idx.purgeStale(ctx, path); perr != nil {
				return idx.failTransient(ctx, path, ent.SHA, "write", errors.Join(err, perr))
			}
			return idx.failTransient(ctx, path, ent.SHA, "write", err)
		} else {
			idx.Writes += writes
			return nil
		}
	}

	chunks := ChunkNote(title, parsed.Matter.Summary, parsed.Body)
	emb := idx.Embed
	if emb == nil {
		emb = embed.Hash{}
	}

	if err := idx.crash(CrashEmbed, path); err != nil {
		return idx.failTransient(ctx, path, ent.SHA, "crash:embed", err)
	}

	rows := make([]store.NoteChunkRow, len(chunks))
	for i, ch := range chunks {
		rows[i] = store.NoteChunkRow{
			BlobSHA:    ent.SHA,
			Ordinal:    ch.Ordinal,
			EmbedModel: idx.EmbedModel,
			Heading:    ch.Heading,
			Content:    ch.Content,
			ContentSHA: ch.ContentSHA,
			TokensEst:  ch.TokensEst,
		}
		if idx.embedCapped() {
			// Cap hit or disabled earlier this cycle: keep the text, leave
			// the embedding NULL for a later cycle, and do not reserve.
			continue
		}
		vec, err := emb.Embed(ctx, []string{ch.Content})
		idx.EmbedCalls++
		if err != nil && !errors.Is(err, store.ErrCapHit) {
			// Text is still stored; embedding stays NULL. A hard error other
			// than cap-hit also stores the text so nothing is lost (FF-VL-18).
			slog.Warn("notes_embed_failed", "err", errKind(err))
		}
		if err == nil && len(vec) > 0 {
			rows[i].Embedding = vec[0]
		}
	}

	if err := idx.crash(CrashFileTxn, path); err != nil {
		return idx.failTransient(ctx, path, ent.SHA, "crash:file_txn", err)
	}
	n, err := idx.Store.UpsertNoteFile(ctx, file, rows)
	if err != nil {
		if perr := idx.purgeStale(ctx, path); perr != nil {
			return idx.failTransient(ctx, path, ent.SHA, "write", errors.Join(err, perr))
		}
		return idx.failTransient(ctx, path, ent.SHA, "write", err)
	}
	idx.Writes += n
	return nil
}

// errPendingWrite means a notes_pending enqueue failed; Cycle must not
// advance the checkpoint.
var errPendingWrite = errors.New("notes: failed to record notes_pending")

func (idx *Indexer) recordPending(ctx context.Context, path, sha, reason string) error {
	if err := idx.Store.PutNotesPending(ctx, path, sha, reason); err != nil {
		slog.Error("notes_pending_write_failed", "err", errKind(err))
		return errors.Join(errPendingWrite, err)
	}
	return nil
}

func (idx *Indexer) failTransient(ctx context.Context, path, sha, reason string, cause error) error {
	if err := idx.recordPending(ctx, path, sha, reason); err != nil {
		return errors.Join(cause, err)
	}
	return cause
}

// failPermanent purges any already-indexed chunks for path and does not
// enqueue notes_pending, so the checkpoint can still advance (Security Reviewer C2).
func (idx *Indexer) failPermanent(ctx context.Context, path, sha string, cause error) error {
	if _, err := idx.Store.ExcludeOrRemoveNote(ctx, path); err != nil {
		return idx.failTransient(ctx, path, sha, "parse", errors.Join(cause, err))
	}
	slog.Warn("notes_parse_failed", "err", errKind(cause))
	return nil
}

// purgeStale removes stale chunks for a path whose new blob failed to write
// (Security Reviewer C2). The original write transaction has already rolled back, so
// this is a separate txn; it is the closest safe equivalent of "same txn".
func (idx *Indexer) purgeStale(ctx context.Context, path string) error {
	_, err := idx.Store.ExcludeOrRemoveNote(ctx, path)
	return err
}

func (idx *Indexer) maybeAudit(ctx context.Context, headSHA string, tree []TreeEntry) {
	if idx.Now == nil {
		idx.Now = time.Now
	}
	last, ok, _ := idx.Store.LastNotesAudit(ctx)
	var lastAt time.Time
	if ok {
		lastAt = last.RunAt
	}
	if !ShouldAudit(idx.Now(), lastAt) {
		return
	}
	if tree == nil && headSHA != "" {
		var err error
		tree, err = idx.Client.Tree(ctx, idx.Owner, idx.Repo, headSHA)
		if err != nil {
			slog.Warn("notes_audit_failed", "err", errKind(err))
			return
		}
	}
	if _, err := idx.Audit(ctx, headSHA, tree); err != nil {
		slog.Warn("notes_audit_failed", "err", errKind(err))
	}
}

func (idx *Indexer) backfill(ctx context.Context) error {
	emb := idx.Embed
	if emb == nil || idx.embedCapped() {
		return nil
	}
	pending, err := idx.Store.ListNullEmbeddingChunks(ctx, idx.EmbedModel)
	if err != nil {
		return err
	}
	for _, c := range pending {
		if idx.embedCapped() {
			// Stop at the first cap hit (BUI-23): the rest stay NULL and
			// drain on a later cycle.
			return nil
		}
		vec, err := emb.Embed(ctx, []string{c.Content})
		idx.EmbedCalls++
		if err != nil {
			if errors.Is(err, store.ErrCapHit) {
				return nil
			}
			return err
		}
		if len(vec) == 0 || vec[0] == nil {
			continue
		}
		if err := idx.Store.SetChunkEmbedding(ctx, c.BlobSHA, c.Ordinal, c.EmbedModel, vec[0]); err != nil {
			return err
		}
	}
	return nil
}

func (idx *Indexer) halt(ctx context.Context, err error) error {
	switch {
	case errors.Is(err, ErrNotPrivate):
		idx.LastHalt = "repo_not_private"
		slog.Error("notes_repo_not_private")
		_ = idx.Store.RecordNotesHealth(ctx, "error", "repo_not_private", nil, "")
	case errors.Is(err, ErrRepoNotFound):
		idx.LastHalt = "repo_not_private"
		slog.Error("notes_repo_not_private")
		_ = idx.Store.RecordNotesHealth(ctx, "error", "repo_not_found", nil, "")
	case errors.Is(err, ErrUnauthorized):
		idx.LastHalt = "unauthorized"
		slog.Error("notes_github_unauthorized")
		RefreshGitHubToken(ctx)
		// 401 is record-only: do not flip the source to a privacy halt.
		_ = idx.Store.RecordNotesHealth(ctx, "error", "unauthorized", nil, "")
	default:
		idx.LastHalt = "github"
		var se *StatusError
		if errors.As(err, &se) && se.Status >= 500 {
			_ = idx.Store.RecordNotesHealth(ctx, "error", "github_5xx", nil, "")
		} else {
			_ = idx.Store.RecordNotesHealth(ctx, "error", "github", nil, "")
		}
	}
	return err
}

func (idx *Indexer) crash(step, path string) error {
	if idx.CrashAt == "" || idx.CrashAt != step {
		return nil
	}
	if idx.CrashPath != "" && idx.CrashPath != path {
		return nil
	}
	return fmt.Errorf("injected crash at %s", step)
}

func (idx *Indexer) refreshMetrics(ctx context.Context, headSHA string, committed time.Time) error {
	cp, err := idx.Store.GetNotesCheckpoint(ctx, idx.Owner+"/"+idx.Repo)
	if err != nil {
		return err
	}
	var lag int64
	indexed := cp.LastIndexedSHA != nil && *cp.LastIndexedSHA == headSHA
	if !indexed && !committed.IsZero() {
		lag = int64(idx.Now().Sub(committed).Seconds())
		if lag < 0 {
			lag = 0
		}
	}
	pending, _ := idx.Store.PendingNotesCount(ctx)
	chunks, _ := idx.Store.NotesPendingChunks(ctx)
	unlab, _ := idx.Store.UnlabelledNotesCount(ctx)
	usd, _ := idx.Store.NotesEmbedUSDMTD(ctx)
	idx.Metrics.set(lag, int64(pending), int64(chunks), int64(unlab), usd)

	status := "ok"
	degraded := ""
	if lag > 24*3600 || pendingAgeExceeds(ctx, idx.Store, 24*time.Hour) {
		slog.Warn("notes_stale", "lag_s", lag, "pending", pending)
		// record-only: health becomes degraded, never an email from here
		status = "degraded"
		degraded = "notes_stale"
	} else if lag > 30*60 {
		status = "degraded"
		degraded = "notes_lag"
	}
	_ = idx.Store.RecordNotesHealth(ctx, status, "", &lag, degraded)
	return nil
}

func pendingAgeExceeds(ctx context.Context, st *store.Store, d time.Duration) bool {
	age, err := st.OldestNotesPendingAge(ctx)
	return err == nil && age > d
}

// parseKinds maps permanent parse causes to fixed log categories. Order
// matters: the first match wins. Only these constants are ever logged for a
// parse failure, never the error text, the path or a front-matter value.
var parseKinds = []struct {
	err  error
	kind string
}{
	{ErrNotUTF8, "not_utf8"},
	{ErrUnclosedFrontMatter, "unclosed_front_matter"},
	{ErrMalformedFrontMatterFence, "malformed_fence"},
	{ErrFrontMatterTooLarge, "front_matter_too_large"},
	{ErrForbiddenYAMLFeature, "forbidden_yaml_feature"},
	{ErrDuplicateFrontMatterKey, "duplicate_key"},
	{ErrSensitivityKeyTypo, "sensitivity_key_typo"},
	{ErrYAMLSyntax, "yaml_syntax"},
}

// ParseKinds is the closed set of labels errKind returns for a permanent
// parse failure (tests and log queries use it).
var ParseKinds = []string{"not_utf8", "unclosed_front_matter", "malformed_fence", "front_matter_too_large",
	"forbidden_yaml_feature", "duplicate_key", "sensitivity_key_typo", "yaml_syntax", "invalid_time",
	"invalid_value", "parse_other"}

// parseKind labels a permanent parse failure from a fixed list.
func parseKind(err error) string {
	for _, k := range parseKinds {
		if errors.Is(err, k.err) {
			return k.kind
		}
	}
	var te *time.ParseError
	if errors.As(err, &te) {
		return "invalid_time"
	}
	if errors.Is(err, ErrFrontMatterValue) {
		return "invalid_value"
	}
	return "parse_other"
}

// errKind is a short, text-free label for a log line.
func errKind(err error) string {
	if err == nil {
		return ""
	}
	switch {
	case errors.Is(err, ErrPermanentParse):
		return parseKind(err)
	case errors.Is(err, ErrUnauthorized):
		return "unauthorized"
	case errors.Is(err, ErrNotPrivate):
		return "not_private"
	case errors.Is(err, ErrRepoNotFound):
		return "not_found"
	case errors.Is(err, store.ErrCapHit):
		return "cap_hit"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	default:
		var se *StatusError
		if errors.As(err, &se) {
			return fmt.Sprintf("http_%d", se.Status)
		}
		return fmt.Sprintf("%T", err)
	}
}

// SafeLogPath returns path only when it is safe to log (never a third-party
// note). Tests use it to assert redaction.
func SafeLogPath(path string, thirdParty bool) string {
	if thirdParty {
		return ""
	}
	return path
}

// LogHasForbidden reports whether captured logs contain note text, a token,
// or a third-party path (FF-VL-06).
func LogHasForbidden(logs, token, thirdPartyPath string, noteTexts ...string) bool {
	if token != "" && bytes.Contains([]byte(logs), []byte(token)) {
		return true
	}
	if thirdPartyPath != "" && strings.Contains(logs, thirdPartyPath) {
		return true
	}
	for _, t := range noteTexts {
		if t != "" && strings.Contains(logs, t) {
			return true
		}
	}
	return false
}

// embedCapped reports the ledger embedder's cycle latch. Non-ledger
// embedders (hash, tests) never latch.
func (idx *Indexer) embedCapped() bool {
	le, ok := idx.Embed.(*LedgerEmbedder)
	return ok && le.CapHit()
}

// logEmbedCapped writes exactly one notes_embed_capped line for a cycle in
// which the latch was set: the cap name and the pending NULL chunk count
// only (no path, note text or token).
func (idx *Indexer) logEmbedCapped(ctx context.Context) {
	le, ok := idx.Embed.(*LedgerEmbedder)
	if !ok || !le.CapHit() {
		return
	}
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	pending, err := idx.Store.NotesPendingChunks(cctx)
	if err != nil {
		pending = -1
	}
	slog.Warn("notes_embed_capped", "cap", le.CapName(), "pending_chunks", pending)
}

func (idx *Indexer) applyLedgerCycleState(ctx context.Context) {
	le, ok := idx.Embed.(*LedgerEmbedder)
	if !ok || le == nil {
		return
	}
	// Every cycle starts unlatched (AC-A 3): no sticky cap flag.
	le.ResetCap()
	le.RunID = idx.runID
	le.Disabled = EmbeddingDisabled(nil)
	if le.Disabled || idx.ReadDisableSecret == nil {
		return
	}
	val, err := idx.ReadDisableSecret(ctx)
	if err != nil {
		if !isSecretNotFound(err) {
			le.Disabled = true
		}
		return
	}
	switch strings.ToLower(strings.TrimSpace(string(val))) {
	case "1", "true", "yes", "on":
		le.Disabled = true
	}
}

func isSecretNotFound(err error) bool {
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "status 404") || strings.Contains(s, "NotFound") || strings.Contains(s, "not found")
}
