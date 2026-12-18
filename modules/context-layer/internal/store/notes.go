package store

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"
)

// ChunkerVersion is the notes chunker this build writes. A bump forces a
// planned reindex rather than mixing chunk sets for the same blob.
const ChunkerVersion = 1

// HashEmbedModel is the embed_model value stored for the hash embedder.
const HashEmbedModel = "hash"

// NoteFileRow is one note_files row used by the indexer.
type NoteFileRow struct {
	Path        string
	BlobSHA     string
	CommitSHA   string
	NoteID      *string
	NoteType    *string
	Status      string
	Sensitivity *string
	Audience    []string
	AuthorAgent *string
	TaskID      *string
	Title       string
	FrontMatter []byte // JSON
	NoteUpdated *time.Time
	Present     bool
}

// NoteChunkRow is one note_chunks row.
type NoteChunkRow struct {
	BlobSHA    string
	Ordinal    int
	EmbedModel string
	Heading    string
	Content    string
	ContentSHA string
	TokensEst  int
	Embedding  []float32 // nil means store NULL (budget/backlog)
}

// NotesCheckpoint is the notes_checkpoint row for one repo.
type NotesCheckpoint struct {
	Repo                   string
	LastIndexedSHA         *string
	LastIndexedCommittedAt *time.Time
	ChunkerVersion         int
	EmbedModel             string
	ETag                   *string
	UpdatedAt              time.Time
}

// NotesPendingRow is one failure-queue entry.
type NotesPendingRow struct {
	Path      string
	BlobSHA   string
	Reason    string
	Attempts  int
	FirstSeen time.Time
}

// NotesAuditRow is one daily audit result.
type NotesAuditRow struct {
	RunAt        time.Time
	HeadSHA      string
	Files        int
	Missing      int
	Stale        int
	OrphanChunks int
	Repaired     int
}

// lockNoteBlobs takes transaction-scoped advisory locks on every blob, in
// sorted order, so concurrent ExcludeOrRemoveNote / UpsertNoteFile calls
// cannot both observe a shared blob as still referenced and leave orphans
// (Security Reviewer r10).
func lockNoteBlobs(ctx context.Context, tx pgx.Tx, blobs ...string) error {
	seen := map[string]struct{}{}
	var uniq []string
	for _, b := range blobs {
		if b == "" {
			continue
		}
		if _, ok := seen[b]; ok {
			continue
		}
		seen[b] = struct{}{}
		uniq = append(uniq, b)
	}
	sort.Strings(uniq)
	for _, b := range uniq {
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtext('note_blob:' || $1))`, b); err != nil {
			return fmt.Errorf("lock note blob: %w", err)
		}
	}
	return nil
}

// ExcludeOrRemoveNote marks path as no longer present and purges its chunks
// in ONE transaction (Security Reviewer SA-002, FF-VL-17). It is meant to run as
// context_notes, which has DELETE on note_chunks only.
//
// Chunks are keyed by blob, so they are deleted only when no other present
// note_files row still points at the same blob (a copy or a rename keeps its
// shared chunks). If either statement fails the transaction rolls back: a
// present=false row with leftover chunks, or deleted chunks with present
// still true, cannot be committed. It returns the number of chunks deleted;
// an unknown path is not an error and deletes nothing.
//
// An advisory lock on the blob is taken before the present=false write so
// two concurrent exclusions of paths that share a blob cannot both skip the
// delete.
func (s *Store) ExcludeOrRemoveNote(ctx context.Context, path string) (int64, error) {
	return s.excludeOrRemoveNote(ctx, path, nil, false)
}

// EraseNote is the Counsel erasure path: present=false, chunks deleted when
// unshared, and title / front_matter / name-bearing columns scrubbed in the
// same transaction. note_files has no metadata column; title and front_matter
// are the equivalent fields. The path (primary key) is kept so the absent row
// is not resurrected. notes-erase must refuse this while the path is still at HEAD.
func (s *Store) EraseNote(ctx context.Context, path string) (int64, error) {
	return s.excludeOrRemoveNote(ctx, path, nil, true)
}

// ErrChunksMissing means AttachNoteFile found no chunks for the blob under
// the advisory lock (a concurrent purge won the race). The caller should
// fall through to a full upsert.
var ErrChunksMissing = errors.New("attach note: chunks missing under lock")

// excludeOrRemoveNote lets a test inject a failure between the two steps.
func (s *Store) excludeOrRemoveNote(ctx context.Context, path string, between func() error, scrub bool) (int64, error) {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("exclude note: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	var blob string
	err = tx.QueryRow(ctx, `SELECT blob_sha FROM note_files WHERE path = $1 FOR UPDATE`, path).Scan(&blob)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return 0, nil
		}
		return 0, fmt.Errorf("exclude note: load: %w", err)
	}
	if err := lockNoteBlobs(ctx, tx, blob); err != nil {
		return 0, err
	}
	if scrub {
		if _, err := tx.Exec(ctx, `
			UPDATE note_files SET
				present = false,
				title = '',
				front_matter = '{}'::jsonb,
				note_id = NULL,
				note_type = NULL,
				author_agent = NULL,
				task_id = NULL,
				superseded_by = NULL,
				sensitivity = NULL,
				audience = '{all}',
				note_updated = NULL,
				indexed_at = now()
			WHERE path = $1`, path); err != nil {
			return 0, fmt.Errorf("erase note: scrub: %w", err)
		}
	} else if _, err := tx.Exec(ctx, `UPDATE note_files SET present = false, indexed_at = now() WHERE path = $1`, path); err != nil {
		return 0, fmt.Errorf("exclude note: mark absent: %w", err)
	}
	if between != nil {
		if err := between(); err != nil {
			return 0, err
		}
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM note_chunks c
		WHERE c.blob_sha = $1
		  AND NOT EXISTS (SELECT 1 FROM note_files f WHERE f.blob_sha = c.blob_sha AND f.present)`,
		blob)
	if err != nil {
		return 0, fmt.Errorf("exclude note: purge chunks: %w", err)
	}
	if _, err := tx.Exec(ctx, `SELECT clear_notes_pending($1)`, path); err != nil {
		return 0, fmt.Errorf("exclude note: clear pending: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("exclude note: commit: %w", err)
	}
	return tag.RowsAffected(), nil
}

// UpsertNoteFile writes one file and its chunks in a single transaction,
// purging chunks the path no longer uses when no other present file shares
// that blob. Writes is the number of note_files/note_chunks rows inserted or
// updated (unchanged chunks do not count).
func (s *Store) UpsertNoteFile(ctx context.Context, file NoteFileRow, chunks []NoteChunkRow) (int64, error) {
	if file.Path == "" || file.BlobSHA == "" || file.CommitSHA == "" {
		return 0, errors.New("upsert note: path, blob and commit are required")
	}
	if file.Status == "" {
		file.Status = "active"
	}
	if len(file.Audience) == 0 {
		file.Audience = []string{"all"}
	}
	if file.FrontMatter == nil {
		file.FrontMatter = []byte("{}")
	}

	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("upsert note: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	var oldBlob *string
	err = tx.QueryRow(ctx, `SELECT blob_sha FROM note_files WHERE path = $1 FOR UPDATE`, file.Path).Scan(&oldBlob)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("upsert note: load: %w", err)
	}
	old := ""
	if oldBlob != nil {
		old = *oldBlob
	}
	if err := lockNoteBlobs(ctx, tx, old, file.BlobSHA); err != nil {
		return 0, err
	}

	var writes int64
	tag, err := tx.Exec(ctx, `
		INSERT INTO note_files (
			path, blob_sha, commit_sha, note_id, note_type, status, sensitivity,
			audience, author_agent, task_id, title, front_matter, note_updated, present, indexed_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13, true, now())
		ON CONFLICT (path) DO UPDATE SET
			blob_sha = EXCLUDED.blob_sha,
			commit_sha = EXCLUDED.commit_sha,
			note_id = EXCLUDED.note_id,
			note_type = EXCLUDED.note_type,
			status = EXCLUDED.status,
			sensitivity = EXCLUDED.sensitivity,
			audience = EXCLUDED.audience,
			author_agent = EXCLUDED.author_agent,
			task_id = EXCLUDED.task_id,
			title = EXCLUDED.title,
			front_matter = EXCLUDED.front_matter,
			note_updated = EXCLUDED.note_updated,
			present = true,
			indexed_at = now()`,
		file.Path, file.BlobSHA, file.CommitSHA, file.NoteID, file.NoteType, file.Status,
		file.Sensitivity, file.Audience, file.AuthorAgent, file.TaskID, file.Title,
		file.FrontMatter, file.NoteUpdated)
	if err != nil {
		return 0, fmt.Errorf("upsert note: file: %w", err)
	}
	writes += tag.RowsAffected()

	// Replace this blob's chunks for the current embed_model when the set
	// changed. Existing identical (content_sha, ordinal, model) rows are kept
	// so a rename or a second pass does not rewrite them.
	for _, c := range chunks {
		if c.BlobSHA == "" {
			c.BlobSHA = file.BlobSHA
		}
		if c.EmbedModel == "" {
			c.EmbedModel = HashEmbedModel
		}
		var emb any
		if len(c.Embedding) > 0 {
			emb = pgvector.NewVector(c.Embedding)
		}
		ctag, err := tx.Exec(ctx, `
			INSERT INTO note_chunks (blob_sha, ordinal, embed_model, heading, content, content_sha, tokens_est, embedding)
			VALUES ($1,$2,$3,$4,$5,$6,$7,$8)
			ON CONFLICT (blob_sha, ordinal, embed_model) DO UPDATE SET
				heading = EXCLUDED.heading,
				content = EXCLUDED.content,
				content_sha = EXCLUDED.content_sha,
				tokens_est = EXCLUDED.tokens_est,
				embedding = COALESCE(EXCLUDED.embedding, note_chunks.embedding)
			WHERE note_chunks.content_sha IS DISTINCT FROM EXCLUDED.content_sha
			   OR (note_chunks.embedding IS NULL AND EXCLUDED.embedding IS NOT NULL)
			   OR note_chunks.heading IS DISTINCT FROM EXCLUDED.heading
			   OR note_chunks.tokens_est IS DISTINCT FROM EXCLUDED.tokens_est`,
			c.BlobSHA, c.Ordinal, c.EmbedModel, c.Heading, c.Content, c.ContentSHA, c.TokensEst, emb)
		if err != nil {
			return 0, fmt.Errorf("upsert note: chunk: %w", err)
		}
		writes += ctag.RowsAffected()
	}

	// Drop leftover ordinals for this blob+model when the new set is shorter,
	// but only when no other present file (other than this path, which we just
	// pointed at this blob) still needs them. Other present paths sharing the
	// blob must see the same chunks, so we only delete ordinals not in the new
	// set when this path is the sole present owner *or* we are rewriting the
	// shared set (same blob, same model).
	ords := make([]int, len(chunks))
	model := HashEmbedModel
	if len(chunks) > 0 && chunks[0].EmbedModel != "" {
		model = chunks[0].EmbedModel
	}
	for i, c := range chunks {
		ords[i] = c.Ordinal
		if c.EmbedModel != "" {
			model = c.EmbedModel
		}
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM note_chunks c
		WHERE c.blob_sha = $1 AND c.embed_model = $2
		  AND NOT (c.ordinal = ANY($3::int[]))
		  AND NOT EXISTS (
			SELECT 1 FROM note_files f
			WHERE f.blob_sha = c.blob_sha AND f.present AND f.path <> $4
		  )`, file.BlobSHA, model, ords, file.Path); err != nil {
		return 0, fmt.Errorf("upsert note: trim chunks: %w", err)
	}

	if old != "" && old != file.BlobSHA {
		if _, err := tx.Exec(ctx, `
			DELETE FROM note_chunks c
			WHERE c.blob_sha = $1
			  AND NOT EXISTS (SELECT 1 FROM note_files f WHERE f.blob_sha = c.blob_sha AND f.present)`,
			old); err != nil {
			return 0, fmt.Errorf("upsert note: purge old blob: %w", err)
		}
	}

	if _, err := tx.Exec(ctx, `SELECT clear_notes_pending($1)`, file.Path); err != nil {
		return 0, fmt.Errorf("upsert note: clear pending: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("upsert note: commit: %w", err)
	}
	return writes, nil
}

// AttachNoteFile upserts the file row for a blob whose chunks already exist
// (a rename or copy). It does not write or delete chunks. The chunk count is
// re-checked under the advisory lock so a concurrent purge cannot attach a
// path to a blob that no longer has chunks.
func (s *Store) AttachNoteFile(ctx context.Context, file NoteFileRow, embedModel string) (int64, error) {
	if file.Path == "" || file.BlobSHA == "" || file.CommitSHA == "" {
		return 0, errors.New("attach note: path, blob and commit are required")
	}
	if file.Status == "" {
		file.Status = "active"
	}
	if len(file.Audience) == 0 {
		file.Audience = []string{"all"}
	}
	if file.FrontMatter == nil {
		file.FrontMatter = []byte("{}")
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("attach note: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var oldBlob *string
	err = tx.QueryRow(ctx, `SELECT blob_sha FROM note_files WHERE path = $1 FOR UPDATE`, file.Path).Scan(&oldBlob)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("attach note: load: %w", err)
	}
	old := ""
	if oldBlob != nil {
		old = *oldBlob
	}
	if err := lockNoteBlobs(ctx, tx, old, file.BlobSHA); err != nil {
		return 0, err
	}
	if embedModel == "" {
		embedModel = HashEmbedModel
	}
	var n int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM note_chunks WHERE blob_sha = $1 AND embed_model = $2`, file.BlobSHA, embedModel).Scan(&n); err != nil {
		return 0, fmt.Errorf("attach note: chunk count: %w", err)
	}
	if n == 0 {
		return 0, ErrChunksMissing
	}
	tag, err := tx.Exec(ctx, `
		INSERT INTO note_files (
			path, blob_sha, commit_sha, note_id, note_type, status, sensitivity,
			audience, author_agent, task_id, title, front_matter, note_updated, present, indexed_at
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13, true, now())
		ON CONFLICT (path) DO UPDATE SET
			blob_sha = EXCLUDED.blob_sha,
			commit_sha = EXCLUDED.commit_sha,
			note_id = EXCLUDED.note_id,
			note_type = EXCLUDED.note_type,
			status = EXCLUDED.status,
			sensitivity = EXCLUDED.sensitivity,
			audience = EXCLUDED.audience,
			author_agent = EXCLUDED.author_agent,
			task_id = EXCLUDED.task_id,
			title = EXCLUDED.title,
			front_matter = EXCLUDED.front_matter,
			note_updated = EXCLUDED.note_updated,
			present = true,
			indexed_at = now()`,
		file.Path, file.BlobSHA, file.CommitSHA, file.NoteID, file.NoteType, file.Status,
		file.Sensitivity, file.Audience, file.AuthorAgent, file.TaskID, file.Title,
		file.FrontMatter, file.NoteUpdated)
	if err != nil {
		return 0, fmt.Errorf("attach note: file: %w", err)
	}
	if old != "" && old != file.BlobSHA {
		if _, err := tx.Exec(ctx, `
			DELETE FROM note_chunks c
			WHERE c.blob_sha = $1
			  AND NOT EXISTS (SELECT 1 FROM note_files f WHERE f.blob_sha = c.blob_sha AND f.present)`,
			old); err != nil {
			return 0, fmt.Errorf("attach note: purge old blob: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `SELECT clear_notes_pending($1)`, file.Path); err != nil {
		return 0, fmt.Errorf("attach note: clear pending: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("attach note: commit: %w", err)
	}
	return tag.RowsAffected(), nil
}

// BlobChunkCount is how many chunks a blob already has for a model.
func (s *Store) BlobChunkCount(ctx context.Context, blob, model string) (int, error) {
	if model == "" {
		model = HashEmbedModel
	}
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks WHERE blob_sha = $1 AND embed_model = $2`, blob, model).Scan(&n)
	return n, err
}

// ListNoteIndex returns every note_files path and blob, including absent ones,
// so a whole-tree diff can mark deletions.
func (s *Store) ListNoteIndex(ctx context.Context) ([]NoteFileRow, error) {
	rows, err := s.Pool.Query(ctx, `SELECT path, blob_sha, commit_sha, present FROM note_files`)
	if err != nil {
		return nil, fmt.Errorf("list note index: %w", err)
	}
	defer rows.Close()
	var out []NoteFileRow
	for rows.Next() {
		var r NoteFileRow
		if err := rows.Scan(&r.Path, &r.BlobSHA, &r.CommitSHA, &r.Present); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PutNotesPending records or increments a per-path failure. The reason must
// not contain note text, tokens, or a third-party path.
func (s *Store) PutNotesPending(ctx context.Context, path, blob, reason string) error {
	if path == "" {
		return errors.New("notes pending: path is required")
	}
	if len(reason) > 200 {
		reason = reason[:200]
	}
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO notes_pending (path, blob_sha, reason, attempts, first_seen)
		VALUES ($1, $2, $3, 1, now())
		ON CONFLICT (path) DO UPDATE SET
			blob_sha = EXCLUDED.blob_sha,
			reason = EXCLUDED.reason,
			attempts = notes_pending.attempts + 1`, path, blob, reason)
	if err != nil {
		return fmt.Errorf("notes pending: %w", err)
	}
	return nil
}

// ClearNotesPending removes a resolved queue row.
func (s *Store) ClearNotesPending(ctx context.Context, path string) error {
	if _, err := s.Pool.Exec(ctx, `SELECT clear_notes_pending($1)`, path); err != nil {
		return fmt.Errorf("clear notes pending: %w", err)
	}
	return nil
}

// ListNotesPending returns the failure queue.
func (s *Store) ListNotesPending(ctx context.Context) ([]NotesPendingRow, error) {
	rows, err := s.Pool.Query(ctx, `SELECT path, blob_sha, reason, attempts, first_seen FROM notes_pending ORDER BY first_seen`)
	if err != nil {
		return nil, fmt.Errorf("list notes pending: %w", err)
	}
	defer rows.Close()
	var out []NotesPendingRow
	for rows.Next() {
		var r NotesPendingRow
		if err := rows.Scan(&r.Path, &r.BlobSHA, &r.Reason, &r.Attempts, &r.FirstSeen); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// PendingNotesCount is the size of the failure queue.
func (s *Store) PendingNotesCount(ctx context.Context) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM notes_pending`).Scan(&n)
	return n, err
}

// OldestNotesPendingAge returns how long the oldest pending row has been
// waiting, or 0 if the queue is empty.
func (s *Store) OldestNotesPendingAge(ctx context.Context) (time.Duration, error) {
	var first *time.Time
	if err := s.Pool.QueryRow(ctx, `SELECT min(first_seen) FROM notes_pending`).Scan(&first); err != nil {
		return 0, err
	}
	if first == nil {
		return 0, nil
	}
	return time.Since(*first), nil
}

// GetNotesCheckpoint returns the checkpoint for repo, or a zero value if none.
func (s *Store) GetNotesCheckpoint(ctx context.Context, repo string) (NotesCheckpoint, error) {
	var c NotesCheckpoint
	c.Repo = repo
	err := s.Pool.QueryRow(ctx, `
		SELECT last_indexed_sha, last_indexed_committed_at, chunker_version, embed_model, etag, updated_at
		FROM notes_checkpoint WHERE repo = $1`, repo).Scan(
		&c.LastIndexedSHA, &c.LastIndexedCommittedAt, &c.ChunkerVersion, &c.EmbedModel, &c.ETag, &c.UpdatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, nil
	}
	return c, err
}

// AdvanceNotesCheckpoint writes last_indexed_sha and the commits ETag only
// when the failure queue is empty, in the same statement (Architect B1). It
// returns false (and does not write) if any notes_pending row exists, so a
// partial run cannot move the checkpoint (FF-VL-14) or bind a new ETag to
// an unfinished SHA.
func (s *Store) AdvanceNotesCheckpoint(ctx context.Context, repo, sha string, committedAt *time.Time, chunkerVersion int, embedModel, etag string) (bool, error) {
	if repo == "" || sha == "" {
		return false, errors.New("advance checkpoint: repo and sha are required")
	}
	if chunkerVersion <= 0 {
		chunkerVersion = ChunkerVersion
	}
	if embedModel == "" {
		embedModel = HashEmbedModel
	}
	var pending int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM notes_pending`).Scan(&pending); err != nil {
		return false, fmt.Errorf("advance checkpoint: pending: %w", err)
	}
	if pending > 0 {
		return false, nil
	}
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO notes_checkpoint (repo, last_indexed_sha, last_indexed_committed_at, chunker_version, embed_model, etag, updated_at)
		VALUES ($1,$2,$3,$4,$5,$6, now())
		ON CONFLICT (repo) DO UPDATE SET
			last_indexed_sha = EXCLUDED.last_indexed_sha,
			last_indexed_committed_at = EXCLUDED.last_indexed_committed_at,
			chunker_version = EXCLUDED.chunker_version,
			embed_model = EXCLUDED.embed_model,
			etag = EXCLUDED.etag,
			updated_at = now()`,
		repo, sha, committedAt, chunkerVersion, embedModel, nullableString(etag))
	if err != nil {
		return false, fmt.Errorf("advance checkpoint: %w", err)
	}
	return true, nil
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// SaveNotesETag is retained only so mutation tests can re-introduce an early
// ETag write. The indexer must not call it: the ETag is persisted solely by
// AdvanceNotesCheckpoint after every file transaction succeeds (Architect B1).
func (s *Store) SaveNotesETag(ctx context.Context, repo, etag, embedModel string) error {
	if embedModel == "" {
		embedModel = HashEmbedModel
	}
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO notes_checkpoint (repo, chunker_version, embed_model, etag, updated_at)
		VALUES ($1, $2, $3, $4, now())
		ON CONFLICT (repo) DO UPDATE SET etag = EXCLUDED.etag, updated_at = now()`,
		repo, ChunkerVersion, embedModel, nullableString(etag))
	return err
}

// WriteNotesAudit inserts one daily audit row.
func (s *Store) WriteNotesAudit(ctx context.Context, row NotesAuditRow) error {
	if row.RunAt.IsZero() {
		row.RunAt = time.Now().UTC()
	}
	_, err := s.Pool.Exec(ctx, `
		INSERT INTO notes_audit (run_at, head_sha, files, missing, stale, orphan_chunks, repaired)
		VALUES ($1,$2,$3,$4,$5,$6,$7)`,
		row.RunAt, row.HeadSHA, row.Files, row.Missing, row.Stale, row.OrphanChunks, row.Repaired)
	if err != nil {
		return fmt.Errorf("notes audit: %w", err)
	}
	return nil
}

// LastNotesAudit returns the most recent audit row, or false if none.
func (s *Store) LastNotesAudit(ctx context.Context) (NotesAuditRow, bool, error) {
	var r NotesAuditRow
	err := s.Pool.QueryRow(ctx, `
		SELECT run_at, head_sha, files, missing, stale, orphan_chunks, repaired
		FROM notes_audit ORDER BY run_at DESC LIMIT 1`).Scan(
		&r.RunAt, &r.HeadSHA, &r.Files, &r.Missing, &r.Stale, &r.OrphanChunks, &r.Repaired)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

// NotesPendingChunks is the count of chunks with a NULL embedding.
func (s *Store) NotesPendingChunks(ctx context.Context) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `
		SELECT count(*) FROM note_chunks c
		JOIN note_files f ON f.blob_sha = c.blob_sha AND f.present
		WHERE c.embedding IS NULL`).Scan(&n)
	return n, err
}

// NotesEmbedUSDMTD is the UK-month-to-date spend for caller notes-sync,
// counting reserved rows in full (COALESCE).
func (s *Store) NotesEmbedUSDMTD(ctx context.Context) (float64, error) {
	var n float64
	err := s.Pool.QueryRow(ctx, `
		SELECT COALESCE(SUM(COALESCE(actual_usd, reserved_usd)), 0)
		FROM llm_spend
		WHERE caller = 'notes-sync'
		  AND at >= date_trunc('month', timezone('Europe/London', now()))
		        AT TIME ZONE 'Europe/London'`).Scan(&n)
	return n, err
}

// UnlabelledNotesCount is present files with NULL sensitivity (SA-005).
func (s *Store) UnlabelledNotesCount(ctx context.Context) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM note_files WHERE present AND sensitivity IS NULL`).Scan(&n)
	return n, err
}

// OrphanNoteChunks counts chunks no present file references.
func (s *Store) OrphanNoteChunks(ctx context.Context) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `
		SELECT count(*) FROM note_chunks c
		WHERE NOT EXISTS (SELECT 1 FROM note_files f WHERE f.blob_sha = c.blob_sha AND f.present)`).Scan(&n)
	return n, err
}

// RecordNotesHealth writes the 'notes' source_health row via the definer
// function. status is ok, error or degraded. message and degraded must not
// carry note text, tokens, or a third-party path.
func (s *Store) RecordNotesHealth(ctx context.Context, status, message string, lag *int64, degraded string) error {
	var lagArg any
	if lag != nil {
		lagArg = *lag
	}
	if _, err := s.Pool.Exec(ctx, `SELECT record_notes_health($1,$2,$3,$4)`, status, message, lagArg, degraded); err != nil {
		return fmt.Errorf("record notes health: %w", err)
	}
	return nil
}

// NoteChunkSet is the (blob_sha, ordinal, content_sha) set for present files,
// used by FF-VL-04.
func (s *Store) NoteChunkSet(ctx context.Context) (map[string]struct{}, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT c.blob_sha, c.ordinal, c.content_sha
		FROM note_chunks c
		JOIN note_files f ON f.blob_sha = c.blob_sha AND f.present`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]struct{}{}
	for rows.Next() {
		var blob, sha string
		var ord int
		if err := rows.Scan(&blob, &ord, &sha); err != nil {
			return nil, err
		}
		out[fmt.Sprintf("%s\x00%d\x00%s", blob, ord, sha)] = struct{}{}
	}
	return out, rows.Err()
}

// ListNullEmbeddingChunks returns chunks (for present files) that still need
// a vector, for the backfill pass.
func (s *Store) ListNullEmbeddingChunks(ctx context.Context, embedModel string) ([]NoteChunkRow, error) {
	if embedModel == "" {
		embedModel = HashEmbedModel
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT c.blob_sha, c.ordinal, c.embed_model, c.heading, c.content, c.content_sha, c.tokens_est
		FROM note_chunks c
		JOIN note_files f ON f.blob_sha = c.blob_sha AND f.present
		WHERE c.embedding IS NULL AND c.embed_model = $1
		ORDER BY c.blob_sha, c.ordinal`, embedModel)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []NoteChunkRow
	for rows.Next() {
		var c NoteChunkRow
		if err := rows.Scan(&c.BlobSHA, &c.Ordinal, &c.EmbedModel, &c.Heading, &c.Content, &c.ContentSHA, &c.TokensEst); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetChunkEmbedding stores a vector on an existing chunk. A nil or empty vec
// leaves the row as a backlog entry (no write of a zero vector).
func (s *Store) SetChunkEmbedding(ctx context.Context, blob string, ordinal int, model string, vec []float32) error {
	if model == "" {
		model = HashEmbedModel
	}
	if len(vec) == 0 {
		return nil
	}
	_, err := s.Pool.Exec(ctx, `
		UPDATE note_chunks SET embedding = $4
		WHERE blob_sha = $1 AND ordinal = $2 AND embed_model = $3`,
		blob, ordinal, model, pgvector.NewVector(vec))
	return err
}

// FileChunkContentSHAs returns content_sha values for a path's current blob
// under exactly one embed model, ordered by ordinal, for the daily rotating
// audit (BUI-23 1c). Chunks kept for another model (for example the hash
// rows left beside Vertex) are not counted. An empty list for the current
// model means the file has no current-model chunks and is stale.
func (s *Store) FileChunkContentSHAs(ctx context.Context, path, embedModel string) ([]string, string, error) {
	if embedModel == "" {
		embedModel = HashEmbedModel
	}
	var blob string
	if err := s.Pool.QueryRow(ctx, `SELECT blob_sha FROM note_files WHERE path = $1 AND present`, path).Scan(&blob); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, "", nil
		}
		return nil, "", err
	}
	rows, err := s.Pool.Query(ctx, `SELECT content_sha FROM note_chunks WHERE blob_sha = $1 AND embed_model = $2 ORDER BY ordinal`, blob, embedModel)
	if err != nil {
		return nil, blob, err
	}
	defer rows.Close()
	var shas []string
	for rows.Next() {
		var sha string
		if err := rows.Scan(&sha); err != nil {
			return nil, blob, err
		}
		shas = append(shas, sha)
	}
	return shas, blob, rows.Err()
}
