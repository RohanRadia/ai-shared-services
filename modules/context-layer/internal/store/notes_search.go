package store

import (
	"context"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/pgvector/pgvector-go"
)

const (
	// NotesSearchDefaultLimit is the brief default for search_notes.
	NotesSearchDefaultLimit = 10
	// NotesSearchMaxLimit is the hard cap (k <= 20).
	NotesSearchMaxLimit = 20
	// NotesSnippetMax is the maximum snippet length in runes we return.
	NotesSnippetMax = 300
	// notesRRFK is the RRF constant used by the mail search as well.
	notesRRFK = 60
	// NotesQueryMaxChars is the maximum query length accepted by search_notes.
	NotesQueryMaxChars = 1000
)

// NotesSearchQuery is a hybrid search over the notes index. Sensitivity,
// financial-path, third-party and audience filters are applied in SQL
// before ranking (Architect VL-03; SA-005 / G3).
type NotesSearchQuery struct {
	Text                  string
	Vector                []float32
	EmbedModel            string
	Type                  string
	Status                string
	PathPrefix            string
	TaskID                string
	AuthorAgent           string
	IncludeArchived       bool
	IncludeFinancial      bool
	IncludeOtherAudiences bool
	ThirdPartyAllowed     bool
	CallerAudience        []string
	Limit                 int
}

// NoteHit is one search_notes or get_note_meta result. It never includes
// the full note body; Snippet is capped.
type NoteHit struct {
	Path          string   `json:"path"`
	BlobSHA       string   `json:"blob_sha"`
	CommitSHA     string   `json:"commit_sha"`
	NoteID        string   `json:"note_id,omitempty"`
	Title         string   `json:"title"`
	Heading       string   `json:"heading,omitempty"`
	Snippet       string   `json:"snippet,omitempty"`
	Score         float64  `json:"score,omitempty"`
	Status        string   `json:"status"`
	SupersededBy  string   `json:"superseded_by,omitempty"`
	Headings      []string `json:"headings,omitempty"`
	FrontMatter   []byte   `json:"-"`
	ReferenceOnly bool     `json:"reference_only,omitempty"`
	Semantic      bool     `json:"semantic,omitempty"`
}

// notesFileVisible is the fail-closed visibility predicate. It must appear
// in every ranking CTE, not only after fusion. Unknown, unnormalised and
// NULL sensitivity never match the allow-list. special-category and
// confidential are not on the default list. 20-finance/** is treated as
// financial regardless of label unless IncludeFinancial is set.
// OR clauses are parenthesized so they cannot bind less tightly than AND.
const notesFileVisible = `
	f.present
	AND ($5 OR f.status NOT IN ('archived', 'superseded'))
	AND (
		f.sensitivity IN ('normal', 'personal')
		OR ($6 AND f.sensitivity = 'financial')
		OR ($7 AND f.sensitivity = 'third-party')
	)
	AND ($6 OR (lower(f.path) <> '20-finance' AND lower(f.path) NOT LIKE '20-finance/%'))
	AND (
		'all' = ANY (f.audience)
		OR (cardinality($8::text[]) > 0 AND f.audience && $8::text[])
		OR $9
	)
	AND ($10 = '' OR f.note_type = $10)
	AND ($11 = '' OR f.status = $11)
	AND ($12 = '' OR f.path = $12 OR f.path LIKE $12 || '/%')
	AND ($13 = '' OR f.task_id = $13)
	AND ($14 = '' OR f.author_agent = $14)
`

// SearchNotes runs RRF (k=60) over chunk full text and cosine similarity,
// joining to visible note_files BEFORE ranking, then keeps the best chunk
// per path.
func (s *Store) SearchNotes(ctx context.Context, q NotesSearchQuery) ([]NoteHit, error) {
	if q.Limit <= 0 {
		q.Limit = NotesSearchDefaultLimit
	}
	if q.Limit > NotesSearchMaxLimit {
		q.Limit = NotesSearchMaxLimit
	}
	if q.EmbedModel == "" {
		q.EmbedModel = HashEmbedModel
	}
	if q.CallerAudience == nil {
		q.CallerAudience = []string{}
	}
	var vec any
	hasVec := false
	if len(q.Vector) > 0 {
		vec = pgvector.NewVector(q.Vector).String()
		hasVec = true
	}
	pathPrefix := q.PathPrefix
	// $12 is used as an exact-or-prefix match; LIKE metacharacters in a
	// user prefix would widen the match, so strip them.
	pathPrefix = strings.ReplaceAll(pathPrefix, "%", "")
	pathPrefix = strings.ReplaceAll(pathPrefix, "_", "")

	rows, err := s.Pool.Query(ctx, `
		WITH fts AS (
			SELECT f.path,
			       c.ordinal,
			       row_number() OVER (PARTITION BY f.path ORDER BY ts_rank_cd(c.search_vector, websearch_to_tsquery('english', $1)) DESC) AS rnk
			FROM note_chunks c
			JOIN note_files f ON f.blob_sha = c.blob_sha
			WHERE $1 <> ''
			  AND c.embed_model = $15
			  AND c.search_vector @@ websearch_to_tsquery('english', $1)
			  AND (`+notesFileVisible+`)
		),
		sem AS (
			SELECT f.path,
			       c.ordinal,
			       row_number() OVER (PARTITION BY f.path ORDER BY c.embedding <=> $3::vector) AS rnk
			FROM note_chunks c
			JOIN note_files f ON f.blob_sha = c.blob_sha
			WHERE $2
			  AND c.embed_model = $15
			  AND c.embedding IS NOT NULL
			  AND (`+notesFileVisible+`)
		),
		fused AS (
			SELECT path, ordinal, sum(score) AS score
			FROM (
				SELECT path, ordinal, 1.0 / (`+fmt.Sprintf("%d", notesRRFK)+` + rnk) AS score FROM fts WHERE rnk = 1
				UNION ALL
				SELECT path, ordinal, 1.0 / (`+fmt.Sprintf("%d", notesRRFK)+` + rnk) AS score FROM sem WHERE rnk = 1
			) parts
			GROUP BY path, ordinal
		),
		best AS (
			SELECT DISTINCT ON (f.path)
				f.path, f.blob_sha, f.commit_sha, coalesce(f.note_id, '') AS note_id, f.title,
				c.heading, left(c.content, $16) AS snippet, fused.score, f.status,
				coalesce(f.superseded_by, '') AS superseded_by,
				NOT (
					'all' = ANY (f.audience)
					OR (cardinality($8::text[]) > 0 AND f.audience && $8::text[])
				) AS reference_only
			FROM fused
			JOIN note_files f ON f.path = fused.path
			JOIN note_chunks c ON c.blob_sha = f.blob_sha AND c.ordinal = fused.ordinal AND c.embed_model = $15
			ORDER BY f.path, fused.score DESC, c.ordinal
		)
		SELECT path, blob_sha, commit_sha, note_id, title, heading, snippet, score, status, superseded_by, reference_only
		FROM best
		ORDER BY score DESC, path
		LIMIT $4
	`, q.Text, hasVec, vec, q.Limit,
		q.IncludeArchived, q.IncludeFinancial, q.ThirdPartyAllowed,
		q.CallerAudience, q.IncludeOtherAudiences,
		q.Type, q.Status, pathPrefix, q.TaskID, q.AuthorAgent,
		q.EmbedModel, NotesSnippetMax)
	if err != nil {
		return nil, fmt.Errorf("search notes: %w", err)
	}
	defer rows.Close()
	return scanNoteHits(rows)
}

// GetNoteMeta returns front matter and chunk headings for one visible note.
func (s *Store) GetNoteMeta(ctx context.Context, path, noteID string, vis NotesSearchQuery) (NoteHit, error) {
	if path == "" && noteID == "" {
		return NoteHit{}, pgx.ErrNoRows
	}
	if vis.CallerAudience == nil {
		vis.CallerAudience = []string{}
	}
	row := s.Pool.QueryRow(ctx, `
		SELECT f.path, f.blob_sha, f.commit_sha, coalesce(f.note_id, ''), f.title,
		       f.status, coalesce(f.superseded_by, ''), f.front_matter,
		       NOT (
				'all' = ANY (f.audience)
				OR (cardinality($8::text[]) > 0 AND f.audience && $8::text[])
		       ) AS reference_only
		FROM note_files f
		WHERE (`+notesFileVisible+`)
		  AND ($1 = '' OR f.path = $1)
		  AND ($2 = '' OR f.note_id = $2)
		  AND $3::boolean IS DISTINCT FROM NULL
		  AND $4::boolean IS DISTINCT FROM NULL
		LIMIT 1
	`, path, noteID,
		false, false, // $3,$4 unused by notesFileVisible; typed so Postgres can bind them
		vis.IncludeArchived, vis.IncludeFinancial, vis.ThirdPartyAllowed, // $5,$6,$7
		vis.CallerAudience, vis.IncludeOtherAudiences, // $8,$9
		"", "", "", "", "") // $10-$14 type/status/prefix/task/author
	var h NoteHit
	var fm []byte
	if err := row.Scan(&h.Path, &h.BlobSHA, &h.CommitSHA, &h.NoteID, &h.Title,
		&h.Status, &h.SupersededBy, &fm, &h.ReferenceOnly); err != nil {
		return NoteHit{}, err
	}
	h.FrontMatter = fm
	hRows, err := s.Pool.Query(ctx, `
		SELECT heading FROM note_chunks
		WHERE blob_sha = $1
		ORDER BY embed_model, ordinal
	`, h.BlobSHA)
	if err != nil {
		return NoteHit{}, fmt.Errorf("note headings: %w", err)
	}
	defer hRows.Close()
	for hRows.Next() {
		var heading string
		if err := hRows.Scan(&heading); err != nil {
			return NoteHit{}, err
		}
		if heading != "" {
			h.Headings = append(h.Headings, heading)
		}
	}
	if err := hRows.Err(); err != nil {
		return NoteHit{}, err
	}
	return h, nil
}

func scanNoteHits(rows pgx.Rows) ([]NoteHit, error) {
	var out []NoteHit
	for rows.Next() {
		var h NoteHit
		if err := rows.Scan(&h.Path, &h.BlobSHA, &h.CommitSHA, &h.NoteID, &h.Title,
			&h.Heading, &h.Snippet, &h.Score, &h.Status, &h.SupersededBy, &h.ReferenceOnly); err != nil {
			return nil, err
		}
		if n := []rune(h.Snippet); len(n) > NotesSnippetMax {
			h.Snippet = string(n[:NotesSnippetMax])
		}
		out = append(out, h)
	}
	return out, rows.Err()
}
