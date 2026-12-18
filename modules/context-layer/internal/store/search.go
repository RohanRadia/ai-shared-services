package store

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"
)

// SearchQuery is a hybrid full-text and vector search.
type SearchQuery struct {
	Text     string
	Source   string
	PersonID *uuid.UUID
	Since    *time.Time
	Until    *time.Time
	Limit    int
	Vector   []float32
}

// rollbackTimeout bounds the deferred rollback of a read transaction. The
// request context may already be over (the BUI-25 tool deadline), so the
// rollback runs on a detached context; without a bound a hung server or socket
// would block it forever and hold the pool slot. A var only so tests can
// shorten it.
var rollbackTimeout = 5 * time.Second

// rollbacker is the part of pgx.Tx that rollbackBounded needs.
type rollbacker interface {
	Rollback(ctx context.Context) error
}

// rollbackBounded rolls tx back on a context detached from ctx's cancellation
// and bounded by rollbackTimeout. After a successful Commit it is a no-op.
func rollbackBounded(ctx context.Context, tx rollbacker) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), rollbackTimeout)
	defer cancel()
	_ = tx.Rollback(rctx)
}

// Search runs reciprocal-rank fusion over the tsvector index and pgvector.
// An empty text with no vector lists recent documents instead.
//
// Mail iCloud deleted (documents.deleted_at set, MS-11c) is hidden: no caller
// of Search sees it. LegalHoldSearch is the only way to reach it.
//
// Person merges are resolved at read time (Round 108, migration 057): a
// PersonID filter matches every document stored on person_merge_aliases(id),
// and every returned document reports person_merge_canonical(person_id). The
// result is what a full document move along each open merge would give; no
// document row is rewritten. The same holds for ListRecent, GetThread and
// GetDocument.
func (s *Store) Search(ctx context.Context, q SearchQuery) ([]Document, error) {
	return s.search(ctx, q, false)
}

// LegalHoldSearch is Search including documents marked deleted and still
// retained (the 2-year hold). It is for an owner or retention command that has
// a legal-hold or restore reason; no MCP tool and no judge path calls it
// (TestMS11cDeletedMailPathsAreNotReachableFromMCPOrJudge).
func (s *Store) LegalHoldSearch(ctx context.Context, q SearchQuery) ([]Document, error) {
	return s.search(ctx, q, true)
}

func (s *Store) search(ctx context.Context, q SearchQuery, includeDeleted bool) ([]Document, error) {
	if q.Limit <= 0 || q.Limit > 50 {
		q.Limit = 20
	}
	if q.Text == "" && len(q.Vector) == 0 {
		return s.listRecent(ctx, q.Source, q.PersonID, q.Since, q.Until, q.Limit, includeDeleted)
	}
	var vec any
	hasVec := false
	if len(q.Vector) > 0 {
		vec = pgvector.NewVector(q.Vector).String()
		hasVec = true
	}
	tx, err := s.Pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	defer rollbackBounded(ctx, tx)
	b := &pgx.Batch{}
	b.Queue(searchTxSettingsSQL)
	if q.PersonID != nil {
		b.Queue(searchByPersonSQL, q.Text, q.Source, *q.PersonID, q.Since, q.Until, vec, q.Limit, hasVec, includeDeleted)
	} else {
		b.Queue(searchSQL, q.Text, q.Source, q.Since, q.Until, vec, q.Limit, hasVec, includeDeleted)
	}
	br := tx.SendBatch(ctx, b)
	if _, err := br.Exec(); err != nil {
		_ = br.Close()
		return nil, fmt.Errorf("search: %w", err)
	}
	rows, err := br.Query()
	if err != nil {
		_ = br.Close()
		return nil, fmt.Errorf("search: %w", err)
	}
	docs, err := scanDocs(rows)
	rows.Close()
	if cerr := br.Close(); err == nil && cerr != nil {
		err = cerr
	}
	if err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("search: %w", err)
	}
	return docs, nil
}

// searchTxSettingsSQL runs first in the search's read-only transaction
// (BUI-25): a 20 s statement_timeout and custom plans only, both local to the
// transaction (set_config is_local = true), so a cached generic plan cannot
// come back. Constants only, never formatted.
const searchTxSettingsSQL = `SELECT set_config('statement_timeout', '20000', true), set_config('plan_cache_mode', 'force_custom_plan', true)`

// searchSQL is Search without a person filter: the GIN full-text branch and
// the HNSW semantic branch. It has no person branch (BUI-25 AC-Q1).
const searchSQL = `
		WITH fts AS (
			SELECT d.id,
			       row_number() OVER (ORDER BY ts_rank_cd(d.search_vector, websearch_to_tsquery('english', $1)) DESC) AS rnk
			FROM documents d
			WHERE $1 <> ''
			  AND d.search_vector @@ websearch_to_tsquery('english', $1)
			  AND ($8 OR d.deleted_at IS NULL)
			  AND ($2 = '' OR d.source = $2)
			  AND ($3::timestamptz IS NULL OR d.occurred_at >= $3)
			  AND ($4::timestamptz IS NULL OR d.occurred_at <= $4)
			LIMIT 50
		),
		sem AS (
			SELECT d.id,
			       row_number() OVER (ORDER BY d.embedding <=> $5::vector) AS rnk
			FROM documents d
			WHERE $7
			  AND d.embedding IS NOT NULL
			  AND ($8 OR d.deleted_at IS NULL)
			  AND ($2 = '' OR d.source = $2)
			  AND ($3::timestamptz IS NULL OR d.occurred_at >= $3)
			  AND ($4::timestamptz IS NULL OR d.occurred_at <= $4)
			ORDER BY d.embedding <=> $5::vector
			LIMIT 50
		),
		fused AS (
			SELECT id, sum(score) AS score
			FROM (
				SELECT id, 1.0 / (60 + rnk) AS score FROM fts
				UNION ALL
				SELECT id, 1.0 / (60 + rnk) AS score FROM sem
			) parts
			GROUP BY id
		)
		SELECT d.id, d.raw_item_id, d.source, d.source_id, d.kind, coalesce(d.thread_id, ''),
		       d.title, d.body, d.occurred_at, person_merge_canonical(d.person_id), d.metadata, f.score
		FROM fused f
		JOIN documents d ON d.id = f.id
		ORDER BY f.score DESC, d.occurred_at DESC
		LIMIT $6
	`

// searchByPersonSQL is Search with a person filter (BUI-25). The alias set
// is computed once (al, MATERIALIZED) in this statement's snapshot. Each
// branch drives documents_person_idx by equality per alias, never an
// ANY(array) the planner cannot see into:
//   - full text: the top 50 by rank of that person's matching documents;
//   - semantic: per alias, the exact top 50 by distance over that alias's
//     documents (the OFFSET 0 fence keeps the HNSW index out: its
//     post-filtering would drop matches), then the global top 50.
//
// That is the same exact ranking as an unrestricted distance sort over every
// document of the alias set, with id as the tie-break. No recency cap.
const searchByPersonSQL = `
		WITH al AS MATERIALIZED (
			SELECT unnest(person_merge_aliases($3::uuid)) AS pid
		),
		fts AS (
			SELECT x.id, row_number() OVER (ORDER BY x.rank DESC, x.id) AS rnk
			FROM (
				SELECT d.id, ts_rank_cd(d.search_vector, websearch_to_tsquery('english', $1)) AS rank
				FROM documents d
				WHERE $1 <> ''
				  AND d.person_id IN (SELECT pid FROM al)
				  AND d.search_vector @@ websearch_to_tsquery('english', $1)
				  AND ($9 OR d.deleted_at IS NULL)
				  AND ($2 = '' OR d.source = $2)
				  AND ($4::timestamptz IS NULL OR d.occurred_at >= $4)
				  AND ($5::timestamptz IS NULL OR d.occurred_at <= $5)
				ORDER BY rank DESC, d.id
				LIMIT 50
			) x
		),
		sem AS (
			SELECT c.id, row_number() OVER (ORDER BY c.dist, c.id) AS rnk
			FROM (
				SELECT b.id, b.dist
				FROM al
				CROSS JOIN LATERAL (
					SELECT e.id, e.dist
					FROM (
						SELECT d.id, d.embedding <=> $6::vector AS dist
						FROM documents d
						WHERE $8
						  AND d.person_id = al.pid
						  AND d.embedding IS NOT NULL
						  AND ($9 OR d.deleted_at IS NULL)
						  AND ($2 = '' OR d.source = $2)
						  AND ($4::timestamptz IS NULL OR d.occurred_at >= $4)
						  AND ($5::timestamptz IS NULL OR d.occurred_at <= $5)
						OFFSET 0
					) e
					ORDER BY e.dist, e.id
					LIMIT 50
				) b
				ORDER BY b.dist, b.id
				LIMIT 50
			) c
		),
		fused AS (
			SELECT id, sum(score) AS score
			FROM (
				SELECT id, 1.0 / (60 + rnk) AS score FROM fts
				UNION ALL
				SELECT id, 1.0 / (60 + rnk) AS score FROM sem
			) parts
			GROUP BY id
		)
		SELECT d.id, d.raw_item_id, d.source, d.source_id, d.kind, coalesce(d.thread_id, ''),
		       d.title, d.body, d.occurred_at, person_merge_canonical(d.person_id), d.metadata, f.score
		FROM fused f
		JOIN documents d ON d.id = f.id
		ORDER BY f.score DESC, d.occurred_at DESC, d.id
		LIMIT $7
	`

// ListRecent returns documents newest first.
// Documents marked deleted are hidden (see Search).
func (s *Store) ListRecent(ctx context.Context, source string, personID *uuid.UUID, since, until *time.Time, limit int) ([]Document, error) {
	return s.listRecent(ctx, source, personID, since, until, limit, false)
}

// listRecentByPersonSQL is listRecent with a person filter. It runs per
// alias, so each branch is a documents_person_idx (person_id, occurred_at
// DESC) scan stopped at the limit; an ANY(array) filter hides the array from
// the planner and it walks documents_occurred_idx instead (Round 108 bench,
// 291k documents: 43 ms vs 0.13 ms). The alias set is computed once, in this
// statement's snapshot. Ties on occurred_at are unordered, as without a
// person filter.
const listRecentByPersonSQL = `
		SELECT d.id, d.raw_item_id, d.source, d.source_id, d.kind, coalesce(d.thread_id, ''),
		       d.title, d.body, d.occurred_at, person_merge_canonical(d.person_id), d.metadata, 0::float8
		FROM unnest(person_merge_aliases($2::uuid)) AS a(pid)
		CROSS JOIN LATERAL (
			SELECT id, raw_item_id, source, source_id, kind, thread_id,
			       title, body, occurred_at, person_id, metadata
			FROM documents
			WHERE person_id = a.pid
			  AND ($1 = '' OR source = $1)
			  AND ($3::timestamptz IS NULL OR occurred_at >= $3)
			  AND ($4::timestamptz IS NULL OR occurred_at <= $4)
			  AND ($6 OR deleted_at IS NULL)
			ORDER BY occurred_at DESC
			LIMIT $5
		) d
		ORDER BY d.occurred_at DESC
		LIMIT $5
	`

func (s *Store) listRecent(ctx context.Context, source string, personID *uuid.UUID, since, until *time.Time, limit int, includeDeleted bool) ([]Document, error) {
	if limit <= 0 || limit > 50 {
		limit = 20
	}
	if personID != nil {
		rows, err := s.Pool.Query(ctx, listRecentByPersonSQL, source, *personID, since, until, limit, includeDeleted)
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		return scanDocs(rows)
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT id, raw_item_id, source, source_id, kind, coalesce(thread_id, ''),
		       title, body, occurred_at, person_merge_canonical(person_id), metadata, 0::float8
		FROM documents
		WHERE ($1 = '' OR source = $1)
		  AND ($2::timestamptz IS NULL OR occurred_at >= $2)
		  AND ($3::timestamptz IS NULL OR occurred_at <= $3)
		  AND ($5 OR deleted_at IS NULL)
		ORDER BY occurred_at DESC
		LIMIT $4
	`, source, since, until, limit, includeDeleted)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDocs(rows)
}

// GetThread returns every document in a thread, oldest first.
func (s *Store) GetThread(ctx context.Context, threadID string) ([]Document, error) {
	if tok, ok := strings.CutPrefix(threadID, ThreadTokenPrefix); ok && len(tok) == threadTokenLen {
		return s.getThreadByToken(ctx, tok)
	}
	rows, err := s.Pool.Query(ctx, `
		WITH t AS (
			SELECT id, raw_item_id, source, source_id, kind, thread_id,
			       title, body, occurred_at, person_id, metadata
			FROM documents
			WHERE thread_id = $1 AND deleted_at IS NULL
		)`+canonicalJoin+`
		ORDER BY t.occurred_at ASC
	`, threadID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDocs(rows)
}

// GetDocument returns one document by id. A document marked deleted (MS-11c)
// is reported as pgx.ErrNoRows: drafts and prompts never quote deleted mail.
func (s *Store) GetDocument(ctx context.Context, id uuid.UUID) (Document, error) {
	return s.getDocument(ctx, id, false)
}

// LegalHoldGetDocument is GetDocument including a document marked deleted.
func (s *Store) LegalHoldGetDocument(ctx context.Context, id uuid.UUID) (Document, error) {
	return s.getDocument(ctx, id, true)
}

func (s *Store) getDocument(ctx context.Context, id uuid.UUID, includeDeleted bool) (Document, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT id, raw_item_id, source, source_id, kind, coalesce(thread_id, ''),
		       title, body, occurred_at, person_merge_canonical(person_id), metadata, 0::float8
		FROM documents WHERE id = $1 AND ($2 OR deleted_at IS NULL)
	`, id, includeDeleted)
	if err != nil {
		return Document{}, err
	}
	defer rows.Close()
	docs, err := scanDocs(rows)
	if err != nil {
		return Document{}, err
	}
	if len(docs) == 0 {
		return Document{}, pgx.ErrNoRows
	}
	return docs[0], nil
}

// canonicalJoin projects the scanDocs columns from a CTE named t (the
// documents of one thread) with person_id resolved through the merge ledger
// once per distinct person rather than once per row: a thread can hold
// thousands of messages from a handful of senders.
const canonicalJoin = `,
		c AS (
			SELECT pid, person_merge_canonical(pid) AS canon
			FROM (SELECT DISTINCT person_id AS pid FROM t WHERE person_id IS NOT NULL) x
		)
		SELECT t.id, t.raw_item_id, t.source, t.source_id, t.kind, coalesce(t.thread_id, ''),
		       t.title, t.body, t.occurred_at, c.canon, t.metadata, 0::float8
		FROM t LEFT JOIN c ON c.pid = t.person_id`

// PersonAliases returns the persons whose stored documents belong to id once
// open merges are resolved (person_merge_aliases, migration 057): id itself
// plus every person merged into it, directly or through a chain. It is empty
// when id was itself merged away. Any future person-scoped read or delete
// (for example a DPIA person erasure) must select documents with
// person_id = ANY(PersonAliases(id)), never person_id = id alone: deferred
// merges leave older documents on the source person.
//
// It is the only Go helper for that, and it equals the SQL function exactly
// (TestR108AC3PersonAliasesEqualsTheSQLFunction). The result is a snapshot of
// the ledger: do not keep it across statements. A delete should evaluate
// person_merge_aliases inside its own statement (as the identity steps in
// purge.go do), so the ledger and the rows it deletes are read together (AC2).
func (s *Store) PersonAliases(ctx context.Context, id uuid.UUID) ([]uuid.UUID, error) {
	var out []uuid.UUID
	if err := s.Pool.QueryRow(ctx, `SELECT person_merge_aliases($1)`, id).Scan(&out); err != nil {
		return nil, fmt.Errorf("person aliases: %w", err)
	}
	return out, nil
}

func scanDocs(rows pgx.Rows) ([]Document, error) {
	var out []Document
	for rows.Next() {
		var d Document
		if err := rows.Scan(&d.ID, &d.RawItemID, &d.Source, &d.SourceID, &d.Kind, &d.ThreadID,
			&d.Title, &d.Body, &d.OccurredAt, &d.PersonID, &d.Metadata, &d.Score); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// ThreadTokenPrefix marks an opaque WhatsApp thread id. A WhatsApp thread id is
// the chat JID, which holds a phone number (1:1) or a LID, so the read tools
// hand out a token instead (MS-00a). GetThread accepts either form.
const ThreadTokenPrefix = "wa:"

// threadTokenLen is the hex length of a token: 128 random bits.
const threadTokenLen = 32

// newThreadToken makes a random token. It is deliberately not a function of the
// chat JID: a 1:1 JID is a phone number and the space is small enough that a
// hash of it can be brute-forced (review 50-r1 M1). The wa_threads table is the
// only link from a token to a chat.
func newThreadToken() (string, error) {
	var b [threadTokenLen / 2]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("thread token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// ensureThreadToken inserts the chat's token on first sight. It only needs
// INSERT plus SELECT of chat_jid (the processor can never read a token).
func ensureThreadToken(ctx context.Context, tx pgx.Tx, chatJID string) error {
	tok, err := newThreadToken()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO wa_threads (chat_jid, token) VALUES ($1, $2) ON CONFLICT (chat_jid) DO NOTHING`,
		chatJID, tok); err != nil {
		return fmt.Errorf("thread token insert: %w", err)
	}
	return nil
}

// ThreadTokens returns "wa:<token>" for each chat JID that has one. A chat with
// no row is absent from the map; the caller must then show no thread id (never
// the JID).
func (s *Store) ThreadTokens(ctx context.Context, chatJIDs []string) (map[string]string, error) {
	out := map[string]string{}
	if len(chatJIDs) == 0 {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx, `SELECT chat_jid, token FROM wa_threads WHERE chat_jid = ANY($1::text[])`, chatJIDs)
	if err != nil {
		return nil, fmt.Errorf("thread tokens: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var jid, tok string
		if err := rows.Scan(&jid, &tok); err != nil {
			return nil, err
		}
		out[jid] = ThreadTokenPrefix + tok
	}
	return out, rows.Err()
}

// getThreadByToken is an indexed lookup: token (unique) to chat JID to the
// thread_id index.
func (s *Store) getThreadByToken(ctx context.Context, tok string) ([]Document, error) {
	rows, err := s.Pool.Query(ctx, `
		WITH t AS (
			SELECT d.id, d.raw_item_id, d.source, d.source_id, d.kind, d.thread_id,
			       d.title, d.body, d.occurred_at, d.person_id, d.metadata
			FROM wa_threads w
			JOIN documents d ON d.thread_id = w.chat_jid AND d.source = 'whatsapp'
			WHERE w.token = $1 AND d.deleted_at IS NULL
		)`+canonicalJoin+`
		ORDER BY t.occurred_at ASC
	`, tok)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanDocs(rows)
}
