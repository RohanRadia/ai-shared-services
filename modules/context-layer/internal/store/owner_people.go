package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/example-org/ai-context-layer/internal/waid"
)

// Owner-only identity operations (MS-00a, C-00a-3). They run as
// context_retention from the `context` CLI, never from an MCP tool. Every
// result, error and audit row carries codes, ids and counts only: no body,
// E.164 number, JID or push name.

// ErrNotFound means the merge, identity or pair named does not exist.
var ErrNotFound = errors.New("not found")

// ErrAlreadyUndone means the merge was split before.
var ErrAlreadyUndone = errors.New("merge already undone")

// ErrUnsupportedKind means the identity kind cannot be owner-confirmed.
var ErrUnsupportedKind = errors.New("identity kind is not a WhatsApp JID or LID")

// MergeSummary is one ledger row, ids and codes only.
type MergeSummary struct {
	ID         uuid.UUID
	From, Into uuid.UUID
	Reason     string
	Origin     string
	Open       bool
	CreatedAt  time.Time
}

// ListMerges returns recorded merges, newest first.
func (s *Store) ListMerges(ctx context.Context, openOnly bool, limit int) ([]MergeSummary, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT id, from_person, into_person, reason, origin, undone_at IS NULL, created_at
		FROM person_merges WHERE (NOT $1 OR undone_at IS NULL)
		ORDER BY created_at DESC LIMIT $2`, openOnly, limit)
	if err != nil {
		return nil, fmt.Errorf("list merges: %w", err)
	}
	defer rows.Close()
	var out []MergeSummary
	for rows.Next() {
		var m MergeSummary
		if err := rows.Scan(&m.ID, &m.From, &m.Into, &m.Reason, &m.Origin, &m.Open, &m.CreatedAt); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// UnmergeResult is what a split restored, as counts.
type UnmergeResult struct {
	Identities  int
	Documents   int
	Unconfirmed int
}

// UnmergePeople splits one recorded merge exactly: the identities it moved
// return to the person they came from, with confirmed and owner_confirmed_at
// cleared (any class-A elevation that depended on the join is dropped now; the
// owner confirms again on purpose if they want to), and the documents return
// too, including WhatsApp documents that arrived from those handles after the
// merge. The pair is kept as an undone ledger row, so ingest and the backfill
// never re-make it. It writes one identity_audit row.
func (s *Store) UnmergePeople(ctx context.Context, mergeID uuid.UUID) (UnmergeResult, error) {
	var res UnmergeResult
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		var err error
		res, err = unmergeTx(ctx, tx, mergeID, "owner", "owner_unmerge", true)
		return err
	})
	if err != nil {
		return UnmergeResult{}, wrapOwner("unmerge", err)
	}
	return res, nil
}

// ErrBadOrigin means a bulk un-merge named an origin that is not a merge origin.
var ErrBadOrigin = errors.New("unknown merge origin")

// UnmergeBulk splits every open merge of one origin made at or after since
// (zero = all), in one transaction, so a bad backfill is undone by one command.
// Each sender of a backfill commits on its own, so its merges do not share a
// created_at. An apply prints a run_id, which every merge it made carries:
// --run=<run_id> splits exactly that run. --since=<run_at> (the start of the
// apply) splits that run and any later merge of the same origin.
//
// run narrows it to the merges one backfill apply made (its run_id); uuid.Nil
// means no narrowing.
func (s *Store) UnmergeBulk(ctx context.Context, origin string, since time.Time, run uuid.UUID) (merges int, res UnmergeResult, err error) {
	switch origin {
	case OriginIngest, OriginBackfill, OriginContactArrival:
	default:
		return 0, res, ErrBadOrigin
	}
	err = s.withTx(ctx, func(tx pgx.Tx) error {
		ids, err := queryUUIDs(ctx, tx, `
			SELECT id FROM person_merges
			WHERE undone_at IS NULL AND origin = $1 AND ($2::timestamptz IS NULL OR created_at >= $2)
			  AND ($3::uuid IS NULL OR backfill_run = $3)
			ORDER BY created_at DESC`, origin, nullTime(since), nullUUID(run))
		if err != nil {
			return fmt.Errorf("bulk unmerge select: %w", err)
		}
		for _, id := range ids {
			r, err := unmergeTx(ctx, tx, id, "owner", "owner_unmerge_bulk", true)
			if err != nil {
				return err
			}
			res.Identities += r.Identities
			res.Documents += r.Documents
			res.Unconfirmed += r.Unconfirmed
			merges++
		}
		return nil
	})
	if err != nil {
		return 0, UnmergeResult{}, wrapOwner("unmerge", err)
	}
	return merges, res, nil
}

func nullUUID(id uuid.UUID) any {
	if id == uuid.Nil {
		return nil
	}
	return id
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}

// unmergeTx is the split, inside the caller's transaction. by is the
// person_merges.undone_by code and code the audit code. clearConfirm is true
// for the owner commands (context_owner): the moved identities lose confirmed
// and owner_confirmed_at. The erasure split inside a purge runs as
// context_retention, which has no UPDATE on those columns (SA-RPT-26 C5), so it
// passes false and moves identities only.
func unmergeTx(ctx context.Context, tx pgx.Tx, mergeID uuid.UUID, by, code string, clearConfirm bool) (UnmergeResult, error) {
	var res UnmergeResult
	var from, into uuid.UUID
	var reason string
	var undone bool
	err := tx.QueryRow(ctx, `
		SELECT from_person, into_person, reason, undone_at IS NOT NULL
		FROM person_merges WHERE id = $1 FOR UPDATE`, mergeID).Scan(&from, &into, &reason, &undone)
	if errors.Is(err, pgx.ErrNoRows) {
		return res, ErrNotFound
	}
	if err != nil {
		return res, err
	}
	if undone {
		return res, ErrAlreadyUndone
	}
	// Identities first, remembering the handles for the document sweep.
	set := `person_id = $2`
	if clearConfirm {
		set += `, confirmed = false, owner_confirmed_at = NULL`
	}
	rows, err := tx.Query(ctx, `
		UPDATE identities i SET `+set+`
		FROM person_merge_items it
		WHERE it.merge_id = $1 AND it.identity_id = i.id AND i.person_id = $3
		RETURNING i.value, i.kind`, mergeID, from, into)
	if err != nil {
		return res, fmt.Errorf("unmerge identities: %w", err)
	}
	var handles []string
	for rows.Next() {
		var v, k string
		if err := rows.Scan(&v, &k); err != nil {
			rows.Close()
			return res, err
		}
		if k == waid.KindJID || k == waid.KindLID {
			handles = append(handles, v)
		}
		res.Identities++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return res, err
	}
	if clearConfirm {
		res.Unconfirmed = res.Identities
	}
	// A deferred merge (reason = 'phone_match_docs_deferred') never moved
	// documents onto into_person, so unmerging it restores identities only and
	// leaves documents untouched.
	if reason != MergeReasonDocsDeferred {
		tag, err := tx.Exec(ctx, `
			UPDATE documents d SET person_id = $2
			FROM person_merge_items it
			WHERE it.merge_id = $1 AND it.document_id = d.id AND d.person_id = $3`, mergeID, from, into)
		if err != nil {
			return res, fmt.Errorf("unmerge documents: %w", err)
		}
		res.Documents = int(tag.RowsAffected())
		if len(handles) > 0 {
			tag, err := tx.Exec(ctx, `
				UPDATE documents SET person_id = $2
				WHERE source = 'whatsapp' AND person_id = $3
				  AND NOT COALESCE((metadata->>'from_me')::boolean, false)
				  AND metadata->>'sender_jid' = ANY($1::text[])`, handles, from, into)
			if err != nil {
				return res, fmt.Errorf("unmerge documents: %w", err)
			}
			res.Documents += int(tag.RowsAffected())
		}
	}
	if _, err := tx.Exec(ctx, `UPDATE person_merges SET undone_at = now(), undone_by = $2 WHERE id = $1`, mergeID, by); err != nil {
		return res, fmt.Errorf("unmerge ledger: %w", err)
	}
	_, err = tx.Exec(ctx, `
		INSERT INTO identity_audit (action, code, merge_id, person_id, n)
		VALUES ('unmerge', $4, $1, $2, $3)`, mergeID, from, res.Identities, code)
	return res, err
}

// ConfirmIdentity marks one exact WhatsApp identity as owner-confirmed. It is
// the only writer of owner_confirmed_at. Push names, joins and merges never
// call it. The error never quotes the value.
func (s *Store) ConfirmIdentity(ctx context.Context, kind, value string) (uuid.UUID, error) {
	kind, value = normKind(kind), strings.TrimSpace(value)
	if kind != waid.KindJID && kind != waid.KindLID {
		return uuid.Nil, ErrUnsupportedKind
	}
	var id uuid.UUID
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		var person uuid.UUID
		err := tx.QueryRow(ctx, `
			UPDATE identities SET confirmed = true, owner_confirmed_at = COALESCE(owner_confirmed_at, now())
			WHERE kind = $1 AND value = $2 RETURNING id, person_id`, kind, value).Scan(&id, &person)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO identity_audit (action, code, person_id, identity_id, n)
			VALUES ('confirm', 'owner_confirm', $1, $2, 1)`, person, id)
		return err
	})
	if err != nil {
		return uuid.Nil, wrapOwner("confirm", err)
	}
	return id, nil
}

// ConfirmIdentityByID is ConfirmIdentity for an identity row id.
func (s *Store) ConfirmIdentityByID(ctx context.Context, id uuid.UUID) error {
	var kind, value string
	if err := s.Pool.QueryRow(ctx, `SELECT kind, value FROM identities WHERE id = $1`, id).Scan(&kind, &value); err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		return wrapOwner("confirm", err)
	}
	_, err := s.ConfirmIdentity(ctx, kind, value)
	return err
}

// UnconfirmIdentityByID revokes an owner confirmation on exactly one identity
// row (50-r2 R2-F5): owner_confirmed_at goes back to NULL and confirmed to
// false, so ClassAEligibleIdentity is false afterwards. Audited as 'unconfirm'
// with a code and ids only. Owner role only. confirmed is cleared because
// ConfirmIdentity sets it; owner-email identities (OWNER_EMAILS) are not
// WhatsApp rows and are refused.
func (s *Store) UnconfirmIdentityByID(ctx context.Context, id uuid.UUID) error {
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		var person uuid.UUID
		err := tx.QueryRow(ctx, `
			UPDATE identities SET confirmed = false, owner_confirmed_at = NULL
			WHERE id = $1 AND kind IN ($2, $3) AND owner_confirmed_at IS NOT NULL
			RETURNING person_id`, id, waid.KindJID, waid.KindLID).Scan(&person)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO identity_audit (action, code, person_id, identity_id, n)
			VALUES ('unconfirm', 'owner_unconfirm', $1, $2, 1)`, person, id)
		return err
	})
	return wrapOwner("unconfirm", err)
}

// wrapOwner keeps security reviewer errors and drops driver text, which can quote a
// value in a constraint detail.
func wrapOwner(op string, err error) error {
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, ErrNotFound), errors.Is(err, ErrAlreadyUndone), errors.Is(err, ErrUnsupportedKind):
		return err
	}
	return fmt.Errorf("%s: database error", op)
}

// Class A eligibility reasons.
const (
	ClassAOwnerConfirmed  = "owner_confirmed"
	ClassAOutboundHistory = "outbound_history"
	ClassAEmailInContacts = "email_in_contacts"
	ClassANotConfirmed    = "not_owner_confirmed"
	ClassAUnknown         = "unknown_identity"
	ClassAUnsupported     = "unsupported_kind"
	ClassALookupFailed    = "lookup_failed"
	// ClassAPriorContactUnknown (BUI-28 r15): every cheaper source answered
	// "no" and the corpus Sent-folder scan, the last source, did not finish
	// inside corpusScanBudget (or failed) while the caller's context was still
	// alive. It is read as "no prior contact": never eligible, never an upgrade.
	ClassAPriorContactUnknown = "prior_contact_unknown"
	classAOutboundWindow      = 90 // days
	classASentFolderMailbx    = `^(sent|sent messages|sent items|sent mail)$`
)

type classASource struct {
	reason string
	run    func(context.Context) (bool, error)
}

func evalClassASources(ctx context.Context, sources []classASource) (eligible bool, reason string, failed bool) {
	for _, src := range sources {
		if ctx.Err() != nil {
			return false, ClassALookupFailed, true
		}
		ok, err := src.run(ctx)
		if err != nil {
			return false, ClassALookupFailed, true
		}
		if ok {
			return true, src.reason, false
		}
	}
	return false, "", false
}

// ClassAEligibleIdentity is the seam MS-02's policy engine calls for the
// "existing contact" path of class A. The handle is exact: a WhatsApp JID or
// LID, or an email address, as it would be addressed. It evaluates a pure OR of
// positive sources in cheapest-first order, stopping at the first positive:
//
//  1. that exact identity row was confirmed by an owner action
//     (owner_confirmed_at, set by ConfirmIdentity and by nothing else), or
//  2. an outbox row in state sent to that same handle in the last 90 days
//     (outbox.outbox_sent_to; a privilege error counts as false), or
//  3. (email only) a live CardDAV card lists exactly that address, or
//  4. corpus outbound history to that same handle in the last 90 days: a
//     from_me WhatsApp message in the 1:1 chat with that JID/LID, or a
//     Sent-folder email to that address (the slow documents scan runs last).
//
// None of these checks is a veto: this function is a pure OR of positives
// (vetoes live in internal/sendpolicy/policy.go and internal/store/outbox.go
// and are untouched). A positive from an earlier source returns immediately, so
// a later-source error or timeout cannot mask an earlier positive. Before
// running each source the context is checked; any error of sources 1 to 3, or
// the caller's context cancelled or past its deadline before a positive is
// found, fails closed (false, lookup_failed).
//
// Source 4 (BUI-28 r15) runs in its own short read transaction under its own
// budget (corpusScanBudget, 5 s: a context.WithTimeout of the caller's context
// plus SET LOCAL statement_timeout), so a slow scan can no longer exhaust the
// MCP tool deadline. If only that scan times out or fails while the caller's
// context is still alive, the answer is (false, prior_contact_unknown): no
// prior contact, so the draft is classified as for a new recipient and carries
// the prior_contact_unknown warning. It is never retried and never an upgrade:
// every caller treats false as not eligible (the approve-time and claim-time
// re-checks fail closed on it).
//
// An automatic join, a merge onto a CardDAV person, a WhatsApp-derived
// kind=phone row, a push name and a shared person_id all return false: this
// function never looks at the person, the phone number or the merge, and never
// reads identities.confirmed. Outbound to a different handle of the same person
// does not count.
func (s *Store) ClassAEligibleIdentity(ctx context.Context, kind, value string) (bool, string) {
	kind, value = normKind(kind), strings.TrimSpace(value)
	if kind == "email" {
		value = strings.ToLower(value)
	}
	if value == "" || (kind != waid.KindJID && kind != waid.KindLID && kind != "email") {
		return false, ClassAUnsupported
	}
	var found bool
	sources := []classASource{
		{
			reason: ClassAOwnerConfirmed,
			run: func(ctx context.Context) (bool, error) {
				var confirmed bool
				err := s.Pool.QueryRow(ctx, `
					SELECT true, owner_confirmed_at IS NOT NULL FROM identities WHERE kind = $1 AND value = $2`,
					kind, value).Scan(&found, &confirmed)
				if errors.Is(err, pgx.ErrNoRows) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
				return confirmed, nil
			},
		},
		{
			reason: ClassAOutboundHistory,
			run: func(ctx context.Context) (bool, error) {
				return s.outboxSentTo(ctx, kind, value)
			},
		},
	}
	if kind == "email" {
		sources = append(sources, classASource{
			reason: ClassAEmailInContacts,
			run: func(ctx context.Context) (bool, error) {
				return s.emailOnContactCard(ctx, value)
			},
		})
	}
	ok, reason, failed := evalClassASources(ctx, sources)
	if failed {
		return false, ClassALookupFailed
	}
	if ok {
		return true, reason
	}
	// Source 4, the corpus scan, runs once under its own budget (BUI-28 r15).
	// The caller's context is checked first, as for every other source.
	if ctx.Err() != nil {
		return false, ClassALookupFailed
	}
	sent, err := s.corpusSentToBudgeted(ctx, kind, value)
	if err != nil {
		if ctx.Err() != nil {
			// The caller gave up: fail closed as before.
			return false, ClassALookupFailed
		}
		// The scan alone timed out or failed: no prior contact (never an
		// upgrade). It is not retried.
		return false, ClassAPriorContactUnknown
	}
	if sent {
		return true, ClassAOutboundHistory
	}
	if !found {
		return false, ClassAUnknown
	}
	return false, ClassANotConfirmed
}

// outboxSentTo checks whether the outbox has a sent row to exactly this handle
// in the last 90 days. The outbox is asked through a function (the MCP role has
// no table privilege there); a role that cannot call it gets false from this
// source and later sources still count.
func (s *Store) outboxSentTo(ctx context.Context, kind, value string) (bool, error) {
	channel := "whatsapp"
	if kind == "email" {
		channel = "email"
	}
	var sent bool
	if err := s.Pool.QueryRow(ctx, `SELECT outbox.outbox_sent_to($1, $2, $3)`, channel, value, classAOutboundWindow).Scan(&sent); err != nil {
		if isPrivilegeErr(err) {
			return false, nil
		}
		return false, err
	}
	return sent, nil
}

// corpusSentTo checks whether the corpus documents show the owner wrote to exactly
// this handle in the last 90 days (a from_me WhatsApp message in a 1:1 chat, or
// a Sent-folder email).
func (s *Store) corpusSentTo(ctx context.Context, kind, value string) (bool, error) {
	return corpusSentToQ(ctx, s.Pool, kind, value)
}

// corpusScanBudgetNS is the corpus scan's own budget (BUI-28 r15): 5 s by
// default. Only SetCorpusScanBudget (test-only) changes it.
var corpusScanBudgetNS atomic.Int64

func init() { corpusScanBudgetNS.Store(int64(5 * time.Second)) }

func corpusScanBudget() time.Duration { return time.Duration(corpusScanBudgetNS.Load()) }

// SetCorpusScanBudget is TEST-ONLY: it sets the corpus Sent-folder scan budget
// and returns a func that restores the previous one. Production code never
// calls it (the budget is the fixed 5 s default).
func SetCorpusScanBudget(d time.Duration) (restore func()) {
	prev := corpusScanBudgetNS.Swap(int64(d))
	return func() { corpusScanBudgetNS.Store(prev) }
}

// corpusSentToBudgeted runs the unchanged corpus scan once, in its own
// context (the caller's, bounded by corpusScanBudget) and its own read
// transaction with SET LOCAL statement_timeout at the same budget. The
// transaction is always ended (rolled back: it only reads) on a fresh
// context, so a timeout cannot leave it open, and it is never the caller's
// transaction: it runs during classification, before any draft is created.
func (s *Store) corpusSentToBudgeted(ctx context.Context, kind, value string) (bool, error) {
	budget := corpusScanBudget()
	ms := budget.Milliseconds()
	if ms < 1 {
		ms = 1 // statement_timeout 0 would mean "no limit"
	}
	sctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()
	tx, err := s.Pool.BeginTx(sctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return false, err
	}
	defer func() {
		rctx, rcancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer rcancel()
		_ = tx.Rollback(rctx)
	}()
	// A fixed integer from the package budget: no user data in the SQL.
	if _, err := tx.Exec(sctx, "SET LOCAL statement_timeout = "+strconv.FormatInt(ms, 10)); err != nil {
		return false, err
	}
	return corpusSentToQ(sctx, tx, kind, value)
}

type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func corpusSentToQ(ctx context.Context, q rowQuerier, kind, value string) (bool, error) {
	var corpus bool
	if kind != "email" {
		err := q.QueryRow(ctx, `
			SELECT EXISTS (
			  SELECT 1 FROM documents d
			  WHERE d.source = 'whatsapp' AND d.metadata ->> 'chat_jid' = $1
			    AND d.metadata ->> 'from_me' = 'true' AND COALESCE(d.metadata ->> 'is_group', 'false') <> 'true'
			    AND d.occurred_at > now() - make_interval(days => $2))`, value, classAOutboundWindow).Scan(&corpus)
		return corpus, err
	}
	err := q.QueryRow(ctx, `
		SELECT EXISTS (
		  SELECT 1 FROM documents d
		  WHERE d.source = 'email'
		    AND d.occurred_at > now() - make_interval(days => $3)
		    AND (
		      -- MS-11b: outbound if ANY current location is a Sent folder (role
		      -- recorded at ingest, migration 035). A message first landed from
		      -- Archive and later seen in Sent counts; a superseded Sent
		      -- location does not.
		      EXISTS (SELECT 1 FROM email_locations l
		               WHERE l.raw_item_id = d.raw_item_id AND l.role = 'sent' AND l.superseded_at IS NULL
		                 AND l.moved_at IS NULL AND l.deleted_at IS NULL)
		      -- Fallback for a document with no role recorded at all (landed before
		      -- 035): the mailbox name the payload was first read from.
		      OR (d.metadata ->> 'mailbox' ~* $2
		          AND NOT EXISTS (SELECT 1 FROM email_locations l
		                           WHERE l.raw_item_id = d.raw_item_id AND l.role IS NOT NULL)))
		    AND EXISTS (
		      SELECT 1 FROM jsonb_array_elements(
		        CASE WHEN jsonb_typeof(d.metadata -> 'to') = 'array' THEN d.metadata -> 'to' ELSE '[]'::jsonb END
		     || CASE WHEN jsonb_typeof(d.metadata -> 'cc') = 'array' THEN d.metadata -> 'cc' ELSE '[]'::jsonb END) a
		      WHERE lower(a ->> 'email') = $1))`, value, classASentFolderMailbx, classAOutboundWindow).Scan(&corpus)
	return corpus, err
}

// emailOnContactCard: a live CardDAV card lists exactly this address (ADR-0013,
// Security Reviewer C-1). addr is the canonical form (mailcompose: lower case, punycode
// domain, no whitespace); a card address is compared as stored after lower-casing,
// so a card that holds a Unicode domain or stray spaces does not match (fails
// closed). Live means the document exists: a deleted card is removed by
// tombstone_source_item (011), which deletes the raw row and cascades to the
// document, so a tombstoned card cannot match. The match is on the address only:
// never a name, domain, person, merge or phone, and never identities.confirmed.
func (s *Store) emailOnContactCard(ctx context.Context, addr string) (bool, error) {
	var in bool
	err := s.Pool.QueryRow(ctx, `
		SELECT EXISTS (
		  SELECT 1 FROM documents d
		  WHERE d.source = 'contacts' AND jsonb_typeof(d.metadata -> 'emails') = 'array'
		    AND EXISTS (
		      SELECT 1 FROM jsonb_array_elements_text(
		        CASE WHEN jsonb_typeof(d.metadata -> 'emails') = 'array' THEN d.metadata -> 'emails' ELSE '[]'::jsonb END
		      ) e (v) WHERE lower(e.v) = $1))`,
		addr).Scan(&in)
	return in, err
}

func isPrivilegeErr(err error) bool {
	var pe *pgconn.PgError
	return errors.As(err, &pe) && pe.Code == "42501"
}

// PersonView is what a reader may be told about a linked person.
type PersonView struct {
	DisplayName  string
	FromContacts bool // the person holds a contacts-sourced identity (CardDAV FN)
}

// PersonViews loads display data for the given people (MCP role: SELECT only).
func (s *Store) PersonViews(ctx context.Context, ids []uuid.UUID) (map[uuid.UUID]PersonView, error) {
	out := map[uuid.UUID]PersonView{}
	if len(ids) == 0 {
		return out, nil
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT p.id, p.display_name,
		       EXISTS (SELECT 1 FROM identities i WHERE i.person_id = p.id AND i.source = 'contacts')
		FROM people p WHERE p.id = ANY($1::uuid[])`, ids)
	if err != nil {
		return nil, fmt.Errorf("person views: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var v PersonView
		if err := rows.Scan(&id, &v.DisplayName, &v.FromContacts); err != nil {
			return nil, err
		}
		out[id] = v
	}
	return out, rows.Err()
}

// BackfillCounts is the dry-run / apply report. Counts only.
type BackfillCounts struct {
	Senders  int            `json:"senders"`
	Proposed int            `json:"proposed_joins"` // merges made (apply) or that would be made (dry run)
	Recorded int            `json:"phone_recorded"`
	Already  int            `json:"already_joined"`
	NoPhone  int            `json:"no_phone"`
	Refused  map[string]int `json:"refused_by_reason"`
	// RunID tags every merge an apply made (person_merges.backfill_run); RunAt
	// is when it started. Both are zero on a dry run.
	RunID uuid.UUID `json:"run_id,omitzero"`
	RunAt time.Time `json:"run_at,omitzero"`
}

// Equal reports whether two reports have the same counts (run id and time are
// not counts).
func (c BackfillCounts) Equal(o BackfillCounts) bool {
	if c.Senders != o.Senders || c.Proposed != o.Proposed || c.Recorded != o.Recorded || c.Already != o.Already ||
		c.NoPhone != o.NoPhone || len(c.Refused) != len(o.Refused) {
		return false
	}
	for k, v := range c.Refused {
		if o.Refused[k] != v {
			return false
		}
	}
	return true
}

type senderTriple struct{ sender, alt, pn string }

func (s *Store) backfillSenders(ctx context.Context) ([]senderTriple, error) {
	rows, err := s.Pool.Query(ctx, `
		SELECT DISTINCT metadata->>'sender_jid', COALESCE(metadata->>'sender_alt', ''), COALESCE(metadata->>'sender_pn', '')
		FROM documents
		WHERE source = 'whatsapp'
		  AND NOT COALESCE((metadata->>'from_me')::boolean, false)
		  AND COALESCE(metadata->>'sender_jid', '') <> ''
		ORDER BY 1, 2, 3`)
	if err != nil {
		return nil, fmt.Errorf("backfill select: %w", err)
	}
	defer rows.Close()
	var all []senderTriple
	for rows.Next() {
		var t senderTriple
		if err := rows.Scan(&t.sender, &t.alt, &t.pn); err != nil {
			return nil, err
		}
		all = append(all, t)
	}
	return all, rows.Err()
}

func joinOf(t senderTriple) SenderJoin {
	phone, st := waid.Resolve(t.sender, t.alt, t.pn)
	j := SenderJoin{SenderKind: waid.IdentityKind(t.sender), SenderValue: t.sender, Phone: phone}
	if t.alt != "" {
		j.AltKind, j.AltValue = waid.IdentityKind(t.alt), t.alt
	}
	if st == waid.StatusConflict || st == waid.StatusMalformed {
		j.Refusal = string(st)
	}
	return j
}

func (c *BackfillCounts) add(r JoinResult) {
	switch r.Outcome {
	case OutcomeMerged:
		c.Proposed += r.Merges
	case OutcomeRecorded:
		c.Recorded++
	case OutcomeAlready:
		c.Already++
	case OutcomeNone:
		c.NoPhone++
	default:
		c.Refused[r.Reason]++
	}
}

// BackfillSenderJoins passes every distinct WhatsApp sender in the stored
// documents through the same join as ingest. For rows landed before the bridge
// captured GetPNForLID it uses only a SenderAlt that is a phone JID
// (waid.Resolve ignores a LID alt); it never guesses. A second apply finds
// every join already made and changes nothing.
//
// A dry run is one transaction that is always rolled back, so its senders see
// each other's merges exactly as an apply would and the two reports can be
// compared. An apply commits each sender in its own transaction (review 50-r1
// F06): row locks are held for one sender at a time, never for the run, and a
// failure leaves the senders already joined in place and tagged with RunID.
//
// This is the ungated engine. The CLI goes through RunBackfill, which refuses
// an apply with no matching dry-run report.
func (s *Store) BackfillSenderJoins(ctx context.Context, apply bool) (BackfillCounts, error) {
	counts := BackfillCounts{Refused: map[string]int{}}
	all, err := s.backfillSenders(ctx)
	if err != nil {
		return BackfillCounts{}, err
	}
	if !apply {
		errRollback := errors.New("dry run")
		err := s.withTx(ctx, func(tx pgx.Tx) error {
			for _, t := range all {
				counts.Senders++
				r, err := joinSender(ctx, tx, joinOf(t), OriginBackfill)
				if err != nil {
					return err
				}
				counts.add(r)
			}
			return errRollback
		})
		if err != nil && !errors.Is(err, errRollback) {
			return BackfillCounts{}, fmt.Errorf("backfill: %w", err)
		}
		return counts, nil
	}
	counts.RunID = uuid.New()
	if err := s.Pool.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&counts.RunAt); err != nil {
		return BackfillCounts{}, fmt.Errorf("backfill: %w", err)
	}
	runCtx := withRun(ctx, counts.RunID)
	for _, t := range all {
		counts.Senders++
		var r JoinResult
		err := s.withTx(runCtx, func(tx pgx.Tx) error {
			var err error
			r, err = joinSender(runCtx, tx, joinOf(t), OriginBackfill)
			return err
		})
		if err != nil {
			return BackfillCounts{}, fmt.Errorf("backfill: %w", err)
		}
		counts.add(r)
	}
	return counts, nil
}

// ErrBackfillNotReviewed means an apply was asked for with no dry-run report
// from the last 24 hours that matches it, and no review flag.
var ErrBackfillNotReviewed = errors.New("no matching dry-run report in the last 24 hours")

// BackfillReportTTL is how long a dry-run report authorises an apply.
const BackfillReportTTL = 24 * time.Hour

func (s *Store) recordBackfill(ctx context.Context, kind, approver string, c BackfillCounts) error {
	ref, err := json.Marshal(c.Refused)
	if err != nil {
		return err
	}
	var appr any
	if approver != "" {
		appr = approver
	}
	_, err = s.Pool.Exec(ctx, `
		INSERT INTO backfill_runs (kind, approver, senders, proposed, recorded, already, no_phone, refused)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::jsonb)`,
		kind, appr, c.Senders, c.Proposed, c.Recorded, c.Already, c.NoPhone, string(ref))
	if err != nil {
		return fmt.Errorf("record backfill: database error")
	}
	return nil
}

// RunBackfill is the CLI entry. Without apply it runs the dry run and stores
// its counts. With apply it re-runs the dry run, and proceeds only when the
// latest stored dry-run report from the last 24 hours has equal counts, or when
// reviewedBy names the person who reviewed the dry run by hand (the flag is
// audited as kind apply_unreviewed). Counts and codes only are stored.
func (s *Store) RunBackfill(ctx context.Context, apply bool, reviewedBy string) (BackfillCounts, error) {
	now, err := s.BackfillSenderJoins(ctx, false)
	if err != nil {
		return BackfillCounts{}, err
	}
	if !apply {
		if err := s.recordBackfill(ctx, "dry_run", "", now); err != nil {
			return BackfillCounts{}, err
		}
		return now, nil
	}
	kind := "apply"
	last, ok, err := s.lastDryRun(ctx)
	if err != nil {
		return BackfillCounts{}, err
	}
	if !ok || !last.Equal(now) {
		if reviewedBy == "" {
			return BackfillCounts{}, ErrBackfillNotReviewed
		}
		kind = "apply_unreviewed"
	}
	counts, err := s.BackfillSenderJoins(ctx, true)
	if err != nil {
		return BackfillCounts{}, err
	}
	approver := ""
	if kind == "apply_unreviewed" {
		approver = reviewedBy
	}
	if err := s.recordBackfill(ctx, kind, approver, counts); err != nil {
		return counts, err
	}
	return counts, nil
}

func (s *Store) lastDryRun(ctx context.Context) (BackfillCounts, bool, error) {
	c := BackfillCounts{Refused: map[string]int{}}
	var ref []byte
	err := s.Pool.QueryRow(ctx, `
		SELECT senders, proposed, recorded, already, no_phone, refused FROM backfill_runs
		WHERE kind = 'dry_run' AND at > now() - make_interval(secs => $1)
		ORDER BY at DESC LIMIT 1`, BackfillReportTTL.Seconds()).
		Scan(&c.Senders, &c.Proposed, &c.Recorded, &c.Already, &c.NoPhone, &ref)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, false, nil
	}
	if err != nil {
		return c, false, fmt.Errorf("backfill report: database error")
	}
	if err := json.Unmarshal(ref, &c.Refused); err != nil {
		return c, false, err
	}
	return c, true, nil
}

// Unconfirmed is one WhatsApp identity awaiting the owner's decision, shown
// with no number and no JID.
type Unconfirmed struct {
	IdentityID  uuid.UUID `json:"identity_id"`
	DisplayName string    `json:"person_display_name"`
	Handle      string    `json:"handle"`
	Kind        string    `json:"kind"`
	Joined      bool      `json:"joined_to_contact"`
}

// ListUnconfirmed lists WhatsApp JID and LID identities with no owner
// confirmation, so the owner can find an identity id for people-confirm. The
// display name is filtered like the MCP sender name; the handle is the masked
// form (****1234 from the person's phone, or "lid"). The JID and number are
// read to build it and never returned.
func (s *Store) ListUnconfirmed(ctx context.Context, limit int) ([]Unconfirmed, error) {
	if limit <= 0 || limit > 500 {
		limit = 200
	}
	rows, err := s.Pool.Query(ctx, `
		SELECT i.id, i.kind, i.value, p.display_name,
		       (SELECT ph.value FROM identities ph WHERE ph.person_id = i.person_id AND ph.kind = 'phone' ORDER BY ph.created_at LIMIT 1),
		       EXISTS (SELECT 1 FROM identities c WHERE c.person_id = i.person_id AND c.source = 'contacts')
		FROM identities i JOIN people p ON p.id = i.person_id
		WHERE i.kind IN ('whatsapp_jid', 'whatsapp_lid') AND i.owner_confirmed_at IS NULL
		ORDER BY i.created_at DESC LIMIT $1`, limit)
	if err != nil {
		return nil, fmt.Errorf("list unconfirmed: database error")
	}
	defer rows.Close()
	var out []Unconfirmed
	for rows.Next() {
		var u Unconfirmed
		var value string
		var phone *string
		if err := rows.Scan(&u.IdentityID, &u.Kind, &value, &u.DisplayName, &phone, &u.Joined); err != nil {
			return nil, fmt.Errorf("list unconfirmed: database error")
		}
		u.DisplayName = waid.SafeName(u.DisplayName)
		if p, ok := waid.PhoneE164(value); ok {
			u.Handle = waid.Mask(p)
		} else if phone != nil && waid.IsE164(*phone) {
			u.Handle = waid.Mask(*phone)
		} else if waid.IsLID(value) {
			u.Handle = waid.LIDHandle
		}
		out = append(out, u)
	}
	return out, rows.Err()
}
