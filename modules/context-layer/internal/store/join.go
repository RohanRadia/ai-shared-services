package store

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/example-org/ai-context-layer/internal/waid"
)

// MS-00a: joining a WhatsApp sender to the contact that holds the same phone.
//
// Rules (all fail closed; a refusal changes nothing and carries a code):
//   - The only key is an exact E.164 number (waid.Resolve). Push names and
//     address-book names are display hints and never a key.
//   - A WhatsApp-only person is re-parented ONTO the one contacts-sourced
//     person that holds that number, never the reverse.
//   - Two different numbers for one sender (GetPNForLID vs SenderAlt), a
//     malformed JID, a card number shared by more than one contact, a person
//     that is not WhatsApp-only, or a merge the owner already split, all refuse.
//   - An unknown LID has no number, so nothing is written and it stays on its
//     own unconfirmed person.
//   - Every merge is recorded in person_merges / person_merge_items so
//     UnmergePeople can undo it exactly. The merge never sets confirmed.

// SenderJoin describes a WhatsApp sender to join. It is not stored.
type SenderJoin struct {
	SenderKind, SenderValue string
	AltKind, AltValue       string
	// Phone is the exact E.164 number resolved by waid.Resolve, or "".
	Phone string
	// Refusal is a waid status code (lid_pn_conflict, malformed_jid) when the
	// normaliser already knows the join must not happen.
	Refusal string
}

// Join outcomes.
const (
	OutcomeMerged   = "merged"
	OutcomeRecorded = "phone_recorded"
	OutcomeAlready  = "already_joined"
	OutcomeNone     = "no_phone"
	OutcomeRefused  = "refused"
)

// Merge origins (person_merges.origin).
const (
	OriginIngest         = "ingest"
	OriginBackfill       = "backfill"
	OriginContactArrival = "contact_arrival"
)

// DefaultMergeDocMoveLimit is the default inline document move cap for
// tryMerge: 0 defers every document move whenever the source person holds any
// documents (documents.person_id is indexed, so inline updates cannot be HOT
// and stall db-f1-micro). MaxMergeDocMoveLimit bounds explicit overrides so a
// typo cannot trigger a multi-hour inline move.
const (
	DefaultMergeDocMoveLimit = 0
	MaxMergeDocMoveLimit     = 20000
)

// MergeDocMoveLimit is the maximum number of existing documents moved inline
// during tryMerge. Above this limit (docCount > MergeDocMoveLimit) the identity
// merge completes normally and the document move is deferred
// (person_merges.reason = 'phone_match_docs_deferred') so a single large person
// cannot stall the processor queue. Zero (the default) defers every document
// move when the source person holds any documents. A later read-path change or
// batched backfill handles merges with reason 'phone_match_docs_deferred';
// unmerging a deferred merge restores identities only (documents never moved).
var MergeDocMoveLimit = DefaultMergeDocMoveLimit

// SetMergeDocMoveLimit sets MergeDocMoveLimit. Zero is valid and defers every
// document move whenever the source person holds any documents. Negative values
// and values above MaxMergeDocMoveLimit are rejected without changing the
// current limit.
func SetMergeDocMoveLimit(limit int) error {
	if limit < 0 || limit > MaxMergeDocMoveLimit {
		return fmt.Errorf("merge doc move limit must be between 0 and %d", MaxMergeDocMoveLimit)
	}
	MergeDocMoveLimit = limit
	return nil
}

// Merge reasons (person_merges.reason).
const (
	MergeReasonPhoneMatch   = "phone_match"
	MergeReasonDocsDeferred = "phone_match_docs_deferred"
)

// Refusal codes. Codes only ever reach logs, audit rows and reports.
const (
	ReasonNoIdentity      = "no_identity"
	ReasonOwnerSplit      = "owner_split"
	ReasonNotWAOnly       = "person_not_wa_only"
	ReasonPhoneConflict   = "phone_conflict"
	ReasonContactConflict = "contact_conflict"
	ReasonNoContactDoc    = "no_contact_doc"
	ReasonWAOnlyHolder    = "wa_only_holder"
	ReasonNotContacts     = "not_contacts_sourced"
	ReasonConcurrent      = "concurrent_write"
)

// JoinResult is the outcome of one join. Merges counts the merges made.
type JoinResult struct {
	Outcome string
	Reason  string
	Merges  int
}

func refused(reason string) JoinResult { return JoinResult{Outcome: OutcomeRefused, Reason: reason} }

type identityRef struct {
	id     uuid.UUID
	person uuid.UUID
	source string
}

func lookupIdentity(ctx context.Context, tx pgx.Tx, kind, value string) (identityRef, bool, error) {
	var r identityRef
	err := tx.QueryRow(ctx, `SELECT id, person_id, source FROM identities WHERE kind = $1 AND value = $2`, kind, value).
		Scan(&r.id, &r.person, &r.source)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, false, nil
	}
	return r, err == nil, err
}

// joinSender applies the rules to one sender inside the caller's transaction.
func joinSender(ctx context.Context, tx pgx.Tx, j SenderJoin, origin string) (JoinResult, error) {
	if j.Refusal != "" {
		return refused(j.Refusal), nil
	}
	if j.Phone == "" {
		return JoinResult{Outcome: OutcomeNone}, nil
	}
	if !waid.IsE164(j.Phone) {
		return refused(string(waid.StatusMalformed)), nil
	}
	sender, ok, err := lookupIdentity(ctx, tx, j.SenderKind, j.SenderValue)
	if err != nil {
		return JoinResult{}, fmt.Errorf("join sender: %w", err)
	}
	if !ok {
		return refused(ReasonNoIdentity), nil
	}
	persons := []uuid.UUID{sender.person}
	if j.AltValue != "" {
		if alt, ok, err := lookupIdentity(ctx, tx, j.AltKind, j.AltValue); err != nil {
			return JoinResult{}, fmt.Errorf("join sender: %w", err)
		} else if ok && alt.person != sender.person {
			persons = append(persons, alt.person)
		}
	}
	holder, held, err := lookupIdentity(ctx, tx, "phone", j.Phone)
	if err != nil {
		return JoinResult{}, fmt.Errorf("join sender: %w", err)
	}
	if !held {
		// Nobody holds the number: record it on the sender's own person as a
		// WhatsApp-derived, unconfirmed row. It is not a contact.
		sp, err := tx.Begin(ctx)
		if err != nil {
			return JoinResult{}, err
		}
		_, err = sp.Exec(ctx, `
			INSERT INTO identities (person_id, kind, value, display, confidence, confirmed, source)
			VALUES ($1, 'phone', $2, $2, 0.5, false, 'whatsapp')`, sender.person, j.Phone)
		if err != nil {
			_ = sp.Rollback(ctx)
			if isUnique(err) {
				return refused(ReasonConcurrent), nil
			}
			return JoinResult{}, fmt.Errorf("join sender: %w", err)
		}
		if err := sp.Commit(ctx); err != nil {
			return JoinResult{}, err
		}
		return JoinResult{Outcome: OutcomeRecorded}, nil
	}
	switch holder.source {
	case "contacts":
	case "whatsapp":
		if holder.person == sender.person {
			return JoinResult{Outcome: OutcomeAlready}, nil
		}
		return refused(ReasonWAOnlyHolder), nil
	default:
		return refused(ReasonNotContacts), nil
	}
	res := JoinResult{Outcome: OutcomeAlready}
	var firstRefusal string
	for _, p := range persons {
		if p == holder.person {
			continue
		}
		r, err := tryMerge(ctx, tx, p, holder.person, holder.id, j.Phone, origin)
		if err != nil {
			return JoinResult{}, err
		}
		switch r.Outcome {
		case OutcomeMerged:
			res.Outcome, res.Reason = OutcomeMerged, r.Reason
			res.Merges += r.Merges
		case OutcomeRefused:
			if firstRefusal == "" {
				firstRefusal = r.Reason
			}
		}
	}
	if res.Outcome != OutcomeMerged && firstRefusal != "" {
		return refused(firstRefusal), nil
	}
	return res, nil
}

type runKey struct{}

// withRun tags every merge made under ctx with a backfill run id.
func withRun(ctx context.Context, id uuid.UUID) context.Context {
	return context.WithValue(ctx, runKey{}, id)
}

func runFrom(ctx context.Context) uuid.UUID {
	id, _ := ctx.Value(runKey{}).(uuid.UUID)
	return id
}

// tryMerge re-parents WhatsApp-only person `from` onto contacts-sourced person
// `into`, which holds phone (identity phoneIdentity).
func tryMerge(ctx context.Context, tx pgx.Tx, from, into, phoneIdentity uuid.UUID, phone, origin string) (JoinResult, error) {
	if from == into {
		return JoinResult{Outcome: OutcomeAlready}, nil
	}
	var split bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM person_merges WHERE from_person = $1 AND into_person = $2 AND undone_at IS NOT NULL)`,
		from, into).Scan(&split); err != nil {
		return JoinResult{}, fmt.Errorf("merge guard: %w", err)
	}
	if split {
		return refused(ReasonOwnerSplit), nil
	}
	// The moving person must be WhatsApp-only: every identity is a WhatsApp
	// JID or LID, or a number WhatsApp derived (and it must be this number).
	rows, err := tx.Query(ctx, `SELECT kind, value, source FROM identities WHERE person_id = $1 FOR UPDATE`, from)
	if err != nil {
		return JoinResult{}, fmt.Errorf("merge guard: %w", err)
	}
	n := 0
	reason := ""
	for rows.Next() {
		var kind, value, source string
		if err := rows.Scan(&kind, &value, &source); err != nil {
			rows.Close()
			return JoinResult{}, err
		}
		n++
		switch {
		case source != "whatsapp":
			reason = ReasonNotWAOnly
		case kind == "phone" && value != phone:
			reason = ReasonPhoneConflict
		case kind != "phone" && kind != waid.KindJID && kind != waid.KindLID:
			reason = ReasonNotWAOnly
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return JoinResult{}, err
	}
	if n == 0 {
		return refused(ReasonNotWAOnly), nil
	}
	if reason != "" {
		return refused(reason), nil
	}
	// The number must belong to exactly one contact card.
	cr, err := contactsHoldingPhone(ctx, tx, phone)
	if err != nil {
		return JoinResult{}, err
	}
	switch {
	case cr.docs == 0:
		return refused(ReasonNoContactDoc), nil
	case cr.titles > 1:
		return refused(ReasonContactConflict), nil
	case cr.nameless > 0 && cr.docs > 1:
		// A nameless card cannot be shown to be a duplicate of another card
		// with the same number, so two cards with one of them nameless refuse
		// (review 50-r1 S6).
		return refused(ReasonContactConflict), nil
	}

	limit := MergeDocMoveLimit
	if limit < 0 {
		limit = 0
	}
	var docCount int
	if err := tx.QueryRow(ctx, `
		SELECT count(*) FROM (SELECT 1 FROM documents WHERE person_id = $1 LIMIT $2) s`,
		from, limit+1).Scan(&docCount); err != nil {
		return JoinResult{}, fmt.Errorf("merge doc count: %w", err)
	}
	deferDocs := docCount > limit
	mergeReason := MergeReasonPhoneMatch
	changeSummary := MergeReasonPhoneMatch
	if deferDocs {
		mergeReason = MergeReasonDocsDeferred
		changeSummary = "docs_deferred"
	}

	var mergeID uuid.UUID
	var run any
	if id := runFrom(ctx); id != uuid.Nil {
		run = id
	}
	if err := tx.QueryRow(ctx, `
		INSERT INTO person_merges (from_person, into_person, phone_identity_id, reason, origin, backfill_run)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id`,
		from, into, phoneIdentity, mergeReason, origin, run).Scan(&mergeID); err != nil {
		if isUnique(err) {
			return refused(ReasonConcurrent), nil
		}
		return JoinResult{}, fmt.Errorf("merge ledger: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO person_merge_items (merge_id, identity_id)
		SELECT $1, id FROM identities WHERE person_id = $2`, mergeID, from); err != nil {
		return JoinResult{}, fmt.Errorf("merge ledger: %w", err)
	}
	if !deferDocs {
		if _, err := tx.Exec(ctx, `
			INSERT INTO person_merge_items (merge_id, document_id)
			SELECT $1, id FROM documents WHERE person_id = $2`, mergeID, from); err != nil {
			return JoinResult{}, fmt.Errorf("merge ledger: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE identities SET person_id = $2 WHERE person_id = $1`, from, into); err != nil {
		return JoinResult{}, fmt.Errorf("merge identities: %w", err)
	}
	if deferDocs {
		// Document move is deferred for a later batched backfill over
		// person_merges rows with reason 'phone_match_docs_deferred'. Unmerging
		// such a merge restores identities only (documents never moved).
		slog.Info("person merge documents deferred", "merge_id", mergeID.String(), "documents", docCount, "limit", limit)
	} else {
		var moved int64
		var batches int
		for {
			if err := ctx.Err(); err != nil {
				return JoinResult{}, fmt.Errorf("merge documents: %w", err)
			}
			tag, err := tx.Exec(ctx, `
				UPDATE documents SET person_id = $2
				WHERE id IN (SELECT id FROM documents WHERE person_id = $1 LIMIT 1000)`, from, into)
			if err != nil {
				return JoinResult{}, fmt.Errorf("merge documents: %w", err)
			}
			n := tag.RowsAffected()
			if n == 0 {
				break
			}
			moved += n
			batches++
		}
		slog.Info("person merge documents moved", "merge_id", mergeID.String(), "documents", moved, "batches", batches)
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO change_log (entity, entity_id, source, op, summary)
		VALUES ('person_merge', $1, 'whatsapp', 'merge', $2)`, mergeID, changeSummary); err != nil {
		return JoinResult{}, fmt.Errorf("merge change log: %w", err)
	}
	return JoinResult{Outcome: OutcomeMerged, Reason: mergeReason, Merges: 1}, nil
}

type contactReach struct{ docs, titles, nameless int }

// contactsHoldingPhone reports every contacts document whose card lists this
// exact E.164 number: how many, and how many distinct names. One number under
// two different names is ambiguous, and so is one number on two cards when any
// of them has no name (the owner kept the cards apart). The same
// name on two cards is a duplicate of one contact, not a conflict.
func contactsHoldingPhone(ctx context.Context, tx pgx.Tx, phone string) (contactReach, error) {
	var r contactReach
	err := tx.QueryRow(ctx, `
		SELECT count(*), count(DISTINCT lower(title)) FILTER (WHERE title <> ''),
		       count(*) FILTER (WHERE title = '')
		FROM documents d
		WHERE d.source = 'contacts'
		  AND EXISTS (
		    SELECT 1 FROM jsonb_array_elements_text(
		      CASE WHEN jsonb_typeof(d.metadata->'phones') = 'array' THEN d.metadata->'phones' ELSE '[]'::jsonb END
		    ) p
		    WHERE p ~ '^[^0-9+]*[+]'
		      AND '+' || regexp_replace(p, '[^0-9]', '', 'g') = $1
		  )`, phone).Scan(&r.docs, &r.titles, &r.nameless)
	if err != nil {
		return r, fmt.Errorf("contact guard: %w", err)
	}
	return r, nil
}

// phoneClaim is a contacts card that took over a WhatsApp-derived number row.
type phoneClaim struct {
	waPerson, contactPerson, identity uuid.UUID
	phone                             string
}

// claimDerivedPhone handles a contacts card arriving after WhatsApp already
// derived the same number. The derived row is only a marker (re-derivable from
// the JID), so it moves to a new person for the card; the card never joins the
// WhatsApp person. The caller then runs tryMerge(WA person -> card person).
func claimDerivedPhone(ctx context.Context, tx pgx.Tx, ident Identity, phone, display string) (uuid.UUID, *phoneClaim, error) {
	row, ok, err := lookupIdentity(ctx, tx, "phone", phone)
	if err != nil || !ok || row.source != "whatsapp" || ident.Source != "contacts" {
		return uuid.Nil, nil, err
	}
	var person uuid.UUID
	if err := tx.QueryRow(ctx, `INSERT INTO people (display_name) VALUES ($1) RETURNING id`, display).Scan(&person); err != nil {
		return uuid.Nil, nil, err
	}
	if _, err := tx.Exec(ctx, `
		UPDATE identities SET person_id = $2, source = 'contacts', display = $3, confidence = $4
		WHERE id = $1`, row.id, person, display, ident.Confidence); err != nil {
		return uuid.Nil, nil, err
	}
	return person, &phoneClaim{waPerson: row.person, contactPerson: person, identity: row.id, phone: phone}, nil
}

func normKind(s string) string { return strings.ToLower(strings.TrimSpace(s)) }
