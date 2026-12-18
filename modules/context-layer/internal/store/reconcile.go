package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/pgvector/pgvector-go"
)

// Reconcile (tidy-up) storage, VL-05. The worker writes runs, proposals and
// pair decisions as context_notes. context_mcp reads proposals and run
// summaries and may change only status, pr_url, decided_by and decided_at on
// a proposal (015 column grants).

// Reconcile run statuses and reasons.
const (
	ReconcileRunning = "running"
	ReconcileDone    = "done"
	ReconcileAborted = "aborted"
	ReconcileFailed  = "failed"
	ReconcileRefused = "refused"

	ReasonRunRate24h = "run_rate_24h"

	ReconcileTriggerWeekly  = "weekly"
	ReconcileTriggerRequest = "request"
)

// ReconcileRunWindow is the run-rate guard: at most one run per 24 hours.
const ReconcileRunWindow = 24 * time.Hour

// reconcileRunLock is the advisory lock key that serialises run starts.
const reconcileRunLock = `hashtext('context.reconcile_run_start')`

// ErrReconcileRefused means the 24-hour guard refused the trigger. A
// refused row was recorded (observe notice); no judge call may follow.
var ErrReconcileRefused = errors.New("reconcile: a run started in the last 24 hours")

// StartReconcileRun applies the run-rate guard and, only if no non-refused
// run started in the last 24 hours, inserts a running row and returns its
// id. The check and insert share one transaction under an advisory lock, so
// two concurrent triggers cannot both start. A refusal records a 'refused'
// row (reason run_rate_24h) and returns ErrReconcileRefused.
func (s *Store) StartReconcileRun(ctx context.Context, trigger string) (string, error) {
	if trigger != ReconcileTriggerWeekly && trigger != ReconcileTriggerRequest {
		return "", fmt.Errorf("reconcile: unknown trigger %q", trigger)
	}
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return "", fmt.Errorf("reconcile start: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(`+reconcileRunLock+`)`); err != nil {
		return "", fmt.Errorf("reconcile start lock: %w", err)
	}
	var recent int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM reconcile_runs
		WHERE status <> 'refused' AND started_at > now() - $1::interval`,
		fmt.Sprintf("%d seconds", int(ReconcileRunWindow.Seconds()))).Scan(&recent); err != nil {
		return "", fmt.Errorf("reconcile start check: %w", err)
	}
	if recent > 0 {
		if _, err := tx.Exec(ctx, `
			INSERT INTO reconcile_runs (status, trigger, reason, finished_at)
			VALUES ('refused', $1, $2, now())`, trigger, ReasonRunRate24h); err != nil {
			return "", fmt.Errorf("reconcile refuse: %w", err)
		}
		if err := tx.Commit(ctx); err != nil {
			return "", fmt.Errorf("reconcile refuse: %w", err)
		}
		return "", ErrReconcileRefused
	}
	var id string
	if err := tx.QueryRow(ctx, `
		INSERT INTO reconcile_runs (status, trigger) VALUES ('running', $1) RETURNING id::text`,
		trigger).Scan(&id); err != nil {
		return "", fmt.Errorf("reconcile start insert: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return "", fmt.Errorf("reconcile start commit: %w", err)
	}
	return id, nil
}

// ReconcileRunTotals are the counters written when a run ends.
type ReconcileRunTotals struct {
	Candidates int
	Judged     int
	Proposed   int
	EstUSD     float64
}

// FinishReconcileRun closes a running row. Reason is a short label.
func (s *Store) FinishReconcileRun(ctx context.Context, id, status, reason string, t ReconcileRunTotals) error {
	switch status {
	case ReconcileDone, ReconcileAborted, ReconcileFailed:
	default:
		return fmt.Errorf("reconcile finish: bad status %q", status)
	}
	if len(reason) > 64 {
		reason = reason[:64]
	}
	tag, err := s.Pool.Exec(ctx, `
		UPDATE reconcile_runs SET status = $2, reason = $3, finished_at = now(),
		  candidates = $4, judged = $5, proposed = $6, est_usd = $7
		WHERE id = $1::uuid AND status = 'running'`,
		id, status, reason, t.Candidates, t.Judged, t.Proposed, t.EstUSD)
	if err != nil {
		return fmt.Errorf("reconcile finish: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return errors.New("reconcile finish: run is not running")
	}
	return nil
}

// LastReconcileRunStart returns the start of the newest non-refused run, or
// the zero time if there is none.
func (s *Store) LastReconcileRunStart(ctx context.Context) (time.Time, error) {
	var t *time.Time
	if err := s.Pool.QueryRow(ctx, `SELECT max(started_at) FROM reconcile_runs WHERE status <> 'refused'`).Scan(&t); err != nil {
		return time.Time{}, fmt.Errorf("reconcile last run: %w", err)
	}
	if t == nil {
		return time.Time{}, nil
	}
	return *t, nil
}

// LastDoneReconcileRunStart is the scope checkpoint: notes indexed after the
// newest done run started are the changed set. Zero = first run.
func (s *Store) LastDoneReconcileRunStart(ctx context.Context) (time.Time, error) {
	var t *time.Time
	if err := s.Pool.QueryRow(ctx, `SELECT max(started_at) FROM reconcile_runs WHERE status = 'done'`).Scan(&t); err != nil {
		return time.Time{}, fmt.Errorf("reconcile last done: %w", err)
	}
	if t == nil {
		return time.Time{}, nil
	}
	return *t, nil
}

// ReconcileNote is one present note with its note-level vector (chunk 0 of
// the given embed model). DB columns are only a pre-filter; the worker
// re-checks eligibility from the blob itself.
type ReconcileNote struct {
	Path        string
	BlobSHA     string
	NoteID      string
	NoteType    string
	Status      string
	Sensitivity *string
	Audience    []string
	FrontMatter []byte
	NoteUpdated *time.Time
	IndexedAt   time.Time
	Vector      []float32
}

// ReconcileNotes returns present, labelled notes in the pre-filter allow-list
// (sensitivities given) with a chunk-0 vector for embedModel. _system/,
// 50-people/, artifacts/, docs/, templates, READMEs and non-"all" audiences are dropped here and again in Go.
func (s *Store) ReconcileNotes(ctx context.Context, embedModel string, sensitivities []string) ([]ReconcileNote, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT f.path, f.blob_sha, coalesce(f.note_id, ''), coalesce(f.note_type, ''), f.status,
		       f.sensitivity, f.audience, f.front_matter, f.note_updated, f.indexed_at, c.embedding
		FROM note_files f
		JOIN note_chunks c ON c.blob_sha = f.blob_sha AND c.ordinal = 0 AND c.embed_model = $1
		WHERE f.present AND f.sensitivity IS NOT NULL AND f.sensitivity = ANY($2::text[])
		  AND f.audience = '{all}'
		  AND lower(f.path) NOT LIKE '\_system/%'
		  AND lower(f.path) NOT LIKE '50-people/%'
		  AND lower(f.path) NOT LIKE 'artifacts/%'
		  AND lower(f.path) NOT LIKE 'docs/%'
		  AND lower(f.path) NOT LIKE '\_system/templates/%'
		  AND lower(regexp_replace(f.path, '^.*/', '')) <> 'readme.md'
		  AND coalesce(f.note_id, '') <> ''
		  AND c.embedding IS NOT NULL
		ORDER BY f.path`, embedModel, sensitivities)
	if err != nil {
		return nil, fmt.Errorf("reconcile notes: %w", err)
	}
	defer rows.Close()
	var out []ReconcileNote
	for rows.Next() {
		var n ReconcileNote
		var vec pgvector.Vector
		if err := rows.Scan(&n.Path, &n.BlobSHA, &n.NoteID, &n.NoteType, &n.Status, &n.Sensitivity,
			&n.Audience, &n.FrontMatter, &n.NoteUpdated, &n.IndexedAt, &vec); err != nil {
			return nil, fmt.Errorf("reconcile notes scan: %w", err)
		}
		n.Vector = vec.Slice()
		out = append(out, n)
	}
	return out, rows.Err()
}

// ActiveNoteCount is the number of present, non-archived notes (circuit
// breaker denominator).
func (s *Store) ActiveNoteCount(ctx context.Context) (int, error) {
	var n int
	err := s.Pool.QueryRow(ctx, `
		SELECT count(*) FROM note_files
		WHERE present AND status NOT IN ('archived', 'superseded', 'done', 'abandoned')`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("reconcile active count: %w", err)
	}
	return n, nil
}

// LinkerNote is a present workstream or task note (by type or folder) with
// its indexed chunk text, used to build the active-link exclusion.
type LinkerNote struct {
	Path    string
	BlobSHA string
	HasText bool
	Text    string
}

// ReconcileLinkerNotes returns workstream and task notes. Status filtering
// (active or not) happens in Go from the blob.
func (s *Store) ReconcileLinkerNotes(ctx context.Context) ([]LinkerNote, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT f.path, f.blob_sha
		FROM note_files f
		WHERE f.present AND (lower(coalesce(f.note_type, '')) IN ('workstream', 'task')
		   OR lower(f.path) LIKE '70-workstreams/%' OR lower(f.path) LIKE '75-tasks/%')
		ORDER BY f.path`)
	if err != nil {
		return nil, fmt.Errorf("reconcile linkers: %w", err)
	}
	defer rows.Close()
	var out []LinkerNote
	for rows.Next() {
		var n LinkerNote
		if err := rows.Scan(&n.Path, &n.BlobSHA); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// DecidedReconcilePairs returns (old_blob, new_blob) pairs already decided
// or already proposed. They are not judged again until either note changes.
func (s *Store) DecidedReconcilePairs(ctx context.Context) (map[[2]string]bool, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT old_blob, new_blob FROM reconcile_pair_decisions
		UNION SELECT old_blob, new_blob FROM reconcile_proposals`)
	if err != nil {
		return nil, fmt.Errorf("reconcile decided: %w", err)
	}
	defer rows.Close()
	out := map[[2]string]bool{}
	for rows.Next() {
		var a, b string
		if err := rows.Scan(&a, &b); err != nil {
			return nil, err
		}
		out[[2]string{a, b}] = true
	}
	return out, rows.Err()
}

// ReconcileProposal is one row of reconcile_proposals.
type ReconcileProposal struct {
	ID           string         `json:"id"`
	RunID        string         `json:"run_id"`
	Op           string         `json:"op"`
	OldNoteID    string         `json:"old_note_id"`
	OldBlob      string         `json:"old_blob"`
	NewNoteID    string         `json:"new_note_id"`
	NewBlob      string         `json:"new_blob"`
	Relation     string         `json:"relation"`
	Confidence   float64        `json:"confidence"`
	Evidence     map[string]any `json:"evidence"`
	AutoEligible bool           `json:"auto_eligible"`
	Status       string         `json:"status"`
	PRURL        string         `json:"pr_url,omitempty"`
	DecidedBy    string         `json:"decided_by,omitempty"`
}

// ReconcilePairDecision records a judged pair so it is not re-judged.
type ReconcilePairDecision struct {
	OldBlob  string
	NewBlob  string
	Decision string
}

// SaveReconcileResults writes proposals and pair decisions in one
// transaction.
func (s *Store) SaveReconcileResults(ctx context.Context, runID string, props []ReconcileProposal, pairs []ReconcilePairDecision) error {
	tx, err := s.Pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("reconcile save: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	for _, p := range props {
		if _, err := tx.Exec(ctx, `
			INSERT INTO reconcile_proposals (run_id, op, old_note_id, old_blob, new_note_id, new_blob,
			  relation, confidence, evidence, auto_eligible)
			VALUES ($1::uuid, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
			runID, p.Op, p.OldNoteID, p.OldBlob, p.NewNoteID, p.NewBlob, p.Relation, p.Confidence,
			p.Evidence, p.Op == "ARCHIVE"); err != nil {
			return fmt.Errorf("reconcile save proposal: %w", err)
		}
	}
	for _, d := range pairs {
		if _, err := tx.Exec(ctx, `
			INSERT INTO reconcile_pair_decisions (old_blob, new_blob, decision) VALUES ($1, $2, $3)
			ON CONFLICT (old_blob, new_blob) DO UPDATE SET decision = EXCLUDED.decision, decided_at = now()`,
			d.OldBlob, d.NewBlob, d.Decision); err != nil {
			return fmt.Errorf("reconcile save pair: %w", err)
		}
	}
	return tx.Commit(ctx)
}

// ListReconcileProposals returns proposals, newest first, optionally
// filtered by status. limit is clamped to 1..200.
func (s *Store) ListReconcileProposals(ctx context.Context, status string, limit int) ([]ReconcileProposal, error) {
	if limit <= 0 || limit > 200 {
		limit = 200
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT p.id::text, p.run_id::text, p.op, p.old_note_id, p.old_blob, p.new_note_id, p.new_blob,
		       p.relation, p.confidence, p.evidence, p.auto_eligible, p.status,
		       coalesce(p.pr_url, ''), coalesce(p.decided_by, '')
		FROM reconcile_proposals p
		WHERE ($1 = '' OR p.status = $1)
		ORDER BY p.id DESC
		LIMIT $2`, status, limit)
	if err != nil {
		return nil, fmt.Errorf("reconcile list: %w", err)
	}
	defer rows.Close()
	var out []ReconcileProposal
	for rows.Next() {
		var p ReconcileProposal
		var conf float32
		if err := rows.Scan(&p.ID, &p.RunID, &p.Op, &p.OldNoteID, &p.OldBlob, &p.NewNoteID, &p.NewBlob,
			&p.Relation, &conf, &p.Evidence, &p.AutoEligible, &p.Status, &p.PRURL, &p.DecidedBy); err != nil {
			return nil, fmt.Errorf("reconcile list scan: %w", err)
		}
		p.Confidence = float64(conf)
		out = append(out, p)
	}
	return out, rows.Err()
}

// ReconcileDecisionStatuses are the outcomes a client may record. Only a
// 'proposed' row moves, and only once.
var ReconcileDecisionStatuses = map[string]bool{"applied": true, "rejected": true, "expired": true}

// ErrReconcileNotProposed means the proposal is missing or already decided.
var ErrReconcileNotProposed = errors.New("reconcile: proposal not found or already decided")

// RecordReconcileDecision moves a proposal from proposed to applied,
// rejected or expired. pr_url holds the auto commit URL (https only).
func (s *Store) RecordReconcileDecision(ctx context.Context, id, status, url, decidedBy string) error {
	if !ReconcileDecisionStatuses[status] {
		return fmt.Errorf("reconcile decision: status %q not allowed", status)
	}
	if url != "" && (!strings.HasPrefix(url, "https://github.com/") || len(url) > 300 || strings.ContainsAny(url, " \n\t")) {
		return errors.New("reconcile decision: url must be an https://github.com/ link")
	}
	if decidedBy == "" {
		return errors.New("reconcile decision: decided_by required")
	}
	var urlArg any
	if url != "" {
		urlArg = url
	}
	tag, err := s.Pool.Exec(ctx, `
		UPDATE reconcile_proposals SET status = $2, pr_url = $3, decided_by = $4, decided_at = now()
		WHERE id = $1::uuid AND status = 'proposed'`, id, status, urlArg, decidedBy)
	if err != nil {
		var invalid bool
		if strings.Contains(err.Error(), "invalid input syntax for type uuid") {
			invalid = true
		}
		if invalid {
			return ErrReconcileNotProposed
		}
		return fmt.Errorf("reconcile decision: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return ErrReconcileNotProposed
	}
	return nil
}

// ReconcileRunSummary is one run for the digest. No note text.
type ReconcileRunSummary struct {
	ID         string     `json:"id"`
	StartedAt  time.Time  `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at,omitempty"`
	Trigger    string     `json:"trigger"`
	Status     string     `json:"status"`
	Reason     string     `json:"reason,omitempty"`
	Candidates int        `json:"candidates"`
	Judged     int        `json:"judged"`
	Proposed   int        `json:"proposed"`
	EstUSD     float64    `json:"est_usd"`
}

// RecentReconcileRuns returns runs started in the last `days` days.
func (s *Store) RecentReconcileRuns(ctx context.Context, days int) ([]ReconcileRunSummary, error) {
	if days <= 0 || days > 60 {
		days = 14
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT id::text, started_at, finished_at, trigger, status, reason, candidates, judged, proposed, est_usd::float8
		FROM reconcile_runs WHERE started_at > now() - make_interval(days => $1)
		ORDER BY started_at DESC LIMIT 100`, days)
	if err != nil {
		return nil, fmt.Errorf("reconcile runs: %w", err)
	}
	defer rows.Close()
	var out []ReconcileRunSummary
	for rows.Next() {
		var r ReconcileRunSummary
		if err := rows.Scan(&r.ID, &r.StartedAt, &r.FinishedAt, &r.Trigger, &r.Status, &r.Reason,
			&r.Candidates, &r.Judged, &r.Proposed, &r.EstUSD); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
