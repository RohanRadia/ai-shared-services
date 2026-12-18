package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/example-org/ai-context-layer/internal/waid"
)

// Task states. Transitions are enforced by CanTransition.
const (
	StateProposed  = "proposed"
	StateAccepted  = "accepted"
	StateWaiting   = "waiting"
	StateDone      = "done"
	StateCancelled = "cancelled"
)

// CanTransition reports whether a task may move from one state to another.
// Staying in the same state is allowed so chase fields can be updated.
func CanTransition(from, to string) bool {
	if from == to {
		return true
	}
	switch from {
	case StateProposed:
		return to == StateAccepted || to == StateCancelled
	case StateAccepted:
		return to == StateWaiting || to == StateDone || to == StateCancelled
	case StateWaiting:
		return to == StateAccepted || to == StateDone || to == StateCancelled
	default:
		return false
	}
}

// Task is one tracked commitment.
type Task struct {
	ID                uuid.UUID
	Title             string
	Body              string
	State             string
	WaitingOnPersonID *uuid.UUID
	WaitingUntil      *time.Time
	ChaseAfter        *time.Time
	LastChasedAt      *time.Time
	ChaseCount        int
	Evidence          json.RawMessage
	CreatedAt         time.Time
	UpdatedAt         time.Time
	// CreatedBy is the authenticated MCP client that created the task. Empty for
	// rows written before migration 003.
	CreatedBy string
}

// CreateTask inserts a task in the proposed state.
func (s *Store) CreateTask(ctx context.Context, title, body, reason string) (Task, error) {
	if title == "" {
		return Task{}, errors.New("task title is required")
	}
	var t Task
	client := Actor(ctx)
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `
			INSERT INTO tasks (title, body, state, created_by)
			VALUES ($1, $2, 'proposed', NULLIF($3, ''))
			RETURNING id, title, body, state, waiting_on_person_id, waiting_until, chase_after,
			          last_chased_at, chase_count, evidence, created_at, updated_at, coalesce(created_by, '')
		`, title, body, client).Scan(
			&t.ID, &t.Title, &t.Body, &t.State, &t.WaitingOnPersonID, &t.WaitingUntil, &t.ChaseAfter,
			&t.LastChasedAt, &t.ChaseCount, &t.Evidence, &t.CreatedAt, &t.UpdatedAt, &t.CreatedBy,
		)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_events (task_id, from_state, to_state, reason, client)
			VALUES ($1, NULL, 'proposed', $2, NULLIF($3, ''))
		`, t.ID, reason, client); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO change_log (entity, entity_id, op, summary)
			VALUES ('task', $1, 'create', $2)
		`, t.ID, title)
		return err
	})
	if err != nil {
		return Task{}, fmt.Errorf("create task: %w", err)
	}
	return t, nil
}

// TaskUpdate is a partial update. Nil pointers leave the column unchanged,
// except State which is required.
type TaskUpdate struct {
	State             string
	Reason            string
	WaitingOnPersonID *uuid.UUID
	WaitingUntil      *time.Time
	ChaseAfter        *time.Time
	SetWaitingOn      bool
	SetWaitingUntil   bool
	SetChaseAfter     bool
	RecordChase       bool
	DocumentID        *uuid.UUID
}

// UpdateTask moves a task when the transition is legal and appends an event.
func (s *Store) UpdateTask(ctx context.Context, id uuid.UUID, upd TaskUpdate) (Task, error) {
	var t Task
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		var current string
		err := tx.QueryRow(ctx, `SELECT state FROM tasks WHERE id = $1 FOR UPDATE`, id).Scan(&current)
		if err != nil {
			return err
		}
		next := upd.State
		if next == "" {
			next = current
		}
		if !CanTransition(current, next) {
			return fmt.Errorf("illegal task transition %s -> %s", current, next)
		}
		if next == StateWaiting && !upd.SetChaseAfter && upd.ChaseAfter == nil {
			// A waiting task with no chase date gets one three days out,
			// unless the caller set one explicitly.
		}
		err = tx.QueryRow(ctx, `
			UPDATE tasks SET
				state = $2,
				waiting_on_person_id = CASE WHEN $3 THEN $4 ELSE waiting_on_person_id END,
				waiting_until = CASE WHEN $5 THEN $6 ELSE waiting_until END,
				chase_after = CASE
					WHEN $7 THEN $8
					WHEN $2 = 'waiting' AND chase_after IS NULL THEN COALESCE($6, now() + interval '3 days')
					ELSE chase_after
				END,
				last_chased_at = CASE WHEN $9 THEN now() ELSE last_chased_at END,
				chase_count = CASE WHEN $9 THEN chase_count + 1 ELSE chase_count END,
				updated_at = now()
			WHERE id = $1
			RETURNING id, title, body, state, waiting_on_person_id, waiting_until, chase_after,
			          last_chased_at, chase_count, evidence, created_at, updated_at, coalesce(created_by, '')
		`, id, next, upd.SetWaitingOn, upd.WaitingOnPersonID, upd.SetWaitingUntil, upd.WaitingUntil,
			upd.SetChaseAfter, upd.ChaseAfter, upd.RecordChase).Scan(
			&t.ID, &t.Title, &t.Body, &t.State, &t.WaitingOnPersonID, &t.WaitingUntil, &t.ChaseAfter,
			&t.LastChasedAt, &t.ChaseCount, &t.Evidence, &t.CreatedAt, &t.UpdatedAt, &t.CreatedBy,
		)
		if err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO task_events (task_id, from_state, to_state, reason, document_id, client)
			VALUES ($1, $2, $3, $4, $5, NULLIF($6, ''))
		`, id, current, next, upd.Reason, upd.DocumentID, Actor(ctx)); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO change_log (entity, entity_id, op, summary)
			VALUES ('task', $1, 'update', $2)
		`, id, t.Title+": "+current+" -> "+next)
		return err
	})
	if err != nil {
		return Task{}, err
	}
	return t, nil
}

// ListTasks filters by state. dueForChase limits the result to waiting tasks
// whose chase_after has passed and which have not been chased since then.
func (s *Store) ListTasks(ctx context.Context, state string, dueForChase bool, limit int) ([]Task, error) {
	if limit <= 0 || limit > 100 {
		limit = 50
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT id, title, body, state, waiting_on_person_id, waiting_until, chase_after,
		       last_chased_at, chase_count, evidence, created_at, updated_at, coalesce(created_by, '')
		FROM tasks
		WHERE ($1 = '' OR state = $1)
		  AND (
		    NOT $2
		    OR (
		      state = 'waiting'
		      AND chase_after IS NOT NULL
		      AND chase_after <= now()
		      AND (last_chased_at IS NULL OR last_chased_at < chase_after)
		    )
		  )
		ORDER BY coalesce(chase_after, updated_at) ASC
		LIMIT $3
	`, state, dueForChase, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Task
	for rows.Next() {
		var t Task
		if err := rows.Scan(&t.ID, &t.Title, &t.Body, &t.State, &t.WaitingOnPersonID, &t.WaitingUntil, &t.ChaseAfter,
			&t.LastChasedAt, &t.ChaseCount, &t.Evidence, &t.CreatedAt, &t.UpdatedAt, &t.CreatedBy); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Change is one row of the heartbeat feed.
type Change struct {
	ID        int64
	Entity    string
	EntityID  uuid.UUID
	Source    string
	Op        string
	Summary   string
	CreatedAt time.Time
}

// ChangesSince returns change_log rows with id greater than cursor.
func (s *Store) ChangesSince(ctx context.Context, cursor int64, limit int) ([]Change, error) {
	if limit <= 0 || limit > 200 {
		limit = 100
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT id, entity, entity_id, coalesce(source, ''), op,
		       CASE WHEN entity = 'document' AND EXISTS (
		              SELECT 1 FROM documents d WHERE d.id = change_log.entity_id AND d.deleted_at IS NOT NULL)
		            THEN '' ELSE coalesce(summary, '') END,
		       created_at
		FROM change_log
		WHERE id > $1
		ORDER BY id
		LIMIT $2
	`, cursor, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Change
	for rows.Next() {
		var c Change
		if err := rows.Scan(&c.ID, &c.Entity, &c.EntityID, &c.Source, &c.Op, &c.Summary, &c.CreatedAt); err != nil {
			return nil, err
		}
		// Rows written before the write-side redaction may hold a chat JID.
		c.Summary = ChangeSummary(c.Source, c.Summary)
		out = append(out, c)
	}
	return out, rows.Err()
}

// ChangeSummary is the form of a change_log summary a reader may see. WhatsApp
// summaries lose JIDs, numbers and phone-like runs; other sources are as stored.
func ChangeSummary(source, summary string) string {
	if source != "whatsapp" {
		return summary
	}
	return waid.RedactText(summary)
}

// FindPerson looks up a person by an identity handle.
func (s *Store) FindPerson(ctx context.Context, kind, value string) (uuid.UUID, string, bool, error) {
	var id uuid.UUID
	var name string
	var confirmed bool
	err := s.Pool.QueryRow(ctx, `
		SELECT p.id, p.display_name, i.confirmed
		FROM identities i
		JOIN people p ON p.id = i.person_id
		WHERE i.kind = $1 AND i.value = $2
	`, kind, value).Scan(&id, &name, &confirmed)
	if errors.Is(err, pgx.ErrNoRows) {
		return uuid.Nil, "", false, nil
	}
	if err != nil {
		return uuid.Nil, "", false, err
	}
	return id, name, confirmed, nil
}

// WhatsAppChatTitle is a display fallback for a WhatsApp chat (BUI-28 r11 D4):
// the title of the newest live document in that chat, preferring a message
// not sent by the owner (a from_me message's title can be the owner's own push
// name). Empty when nothing is landed. A display hint only, never a key.
func (s *Store) WhatsAppChatTitle(ctx context.Context, chatJID string) (string, error) {
	var title string
	err := s.Pool.QueryRow(ctx, `
		SELECT d.title
		FROM documents d
		WHERE d.source = 'whatsapp' AND d.thread_id = $1 AND d.deleted_at IS NULL AND COALESCE(d.title, '') <> ''
		ORDER BY COALESCE((d.metadata->>'from_me')::boolean, false), d.occurred_at DESC
		LIMIT 1
	`, chatJID).Scan(&title)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	return title, err
}

// IdentityDisplayName returns the display name of the person holding exactly
// this identity handle, or "" (BUI-28 r11 D4: the owner-words result shows the owner
// who a recipient is), and whether the owner confirmed that exact identity
// (identities.owner_confirmed_at set; BUI-28 r12, SA-RPT-128 S2), so the result
// can say where the name came from. A display hint only: no person id, and never
// an input to the class or to eligibility (that stays ClassAEligibleIdentity).
func (s *Store) IdentityDisplayName(ctx context.Context, kind, value string) (string, bool, error) {
	var name string
	var ownerConfirmed bool
	err := s.Pool.QueryRow(ctx, `
		SELECT COALESCE(p.display_name, ''), i.owner_confirmed_at IS NOT NULL
		FROM identities i
		JOIN people p ON p.id = i.person_id
		WHERE i.kind = $1 AND i.value = $2
	`, kind, value).Scan(&name, &ownerConfirmed)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return name, ownerConfirmed, err
}
