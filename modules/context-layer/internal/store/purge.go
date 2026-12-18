package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/example-org/ai-context-layer/internal/waid"
)

// Selector names for Purge. Exactly one is set on a request.
const (
	SelectorSource = "source"
	SelectorChat   = "chat"
	SelectorEmail  = "email"
	SelectorRaw    = "raw"
)

// PurgeRequest selects the rows to delete. Apply false rolls the transaction
// back after counting, which is the dry run.
type PurgeRequest struct {
	Kind      string
	Source    string
	OlderThan *time.Time
	ChatJID   string
	Email     string
	RawID     uuid.UUID
	Apply     bool

	// cp is the 1:1 counterpart's handles, read from the chat's raw rows before
	// they are deleted (SelectorChat only; see counterpartOf).
	cp counterpart
}

// PurgeCounts is the size of a purge. Summaries stored afterwards use only
// these numbers.
type PurgeCounts struct {
	RawItems   int
	Documents  int
	Identities int
	People     int
	ChangeLogs int
	// Merges counts merge-ledger rows erased with the people and identities
	// they describe (MS-00a). Audit rows for them are erased too.
	Merges int
	// SkippedOutbox counts raw rows left in place because an outbox item still
	// references them (MS-11c, Architect 69-r1). They are neither counted in
	// RawItems nor deleted.
	SkippedOutbox int
}

var errDryRun = errors.New("purge dry run")

// Purge deletes matching raw items (documents cascade), identities for the
// selector, people left with no identities, and change_log summaries of the
// deleted documents. It inserts one count-only tombstone. A dry run returns
// the same counts and writes nothing.
func (s *Store) Purge(ctx context.Context, req PurgeRequest) (PurgeCounts, error) {
	if err := req.validate(); err != nil {
		return PurgeCounts{}, fmt.Errorf("purge: %w", err)
	}
	// A dry run must not succeed for a role that could not apply it. DELETE
	// privileges are only exercised when rows match, so check them up front.
	if err := s.requirePurgeGrants(ctx); err != nil {
		return PurgeCounts{}, err
	}
	var counts PurgeCounts
	err := s.withTx(ctx, func(tx pgx.Tx) error {
		var err error
		counts, err = purgeTx(ctx, tx, req)
		if err != nil {
			return err
		}
		if !req.Apply {
			return errDryRun
		}
		return nil
	})
	if errors.Is(err, errDryRun) {
		return counts, nil
	}
	if err != nil {
		return PurgeCounts{}, fmt.Errorf("purge: %w", err)
	}
	return counts, nil
}

// purgeTables are the tables a purge deletes from, and the privilege it needs.
var purgeTables = []struct{ table, priv string }{
	{"raw_items", "DELETE"},
	{"documents", "DELETE"},
	{"wa_threads", "DELETE"},
	{"identities", "DELETE"},
	{"people", "DELETE"},
	{"person_merges", "DELETE"},
	{"identity_audit", "DELETE"},
	{"identity_audit", "INSERT"},
	{"change_log", "DELETE"},
	{"change_log", "INSERT"},
	{"task_events", "UPDATE"},
}

// requirePurgeGrants fails with "permission denied" naming the table and
// privilege, never a row or a URL.
func (s *Store) requirePurgeGrants(ctx context.Context) error {
	for _, g := range purgeTables {
		var ok bool
		if err := s.Pool.QueryRow(ctx, `SELECT has_table_privilege(current_user, $1, $2)`, g.table, g.priv).Scan(&ok); err != nil {
			return fmt.Errorf("purge: check %s on %s: %w", g.priv, g.table, err)
		}
		if !ok {
			return fmt.Errorf("purge: permission denied: this database role lacks %s on %s (use the context_retention role)", g.priv, g.table)
		}
	}
	return nil
}

func (r PurgeRequest) validate() error {
	switch r.Kind {
	case SelectorSource:
		switch r.Source {
		case "email", "whatsapp", "plaud", "calendar", "contacts":
		default:
			return fmt.Errorf("unknown source %q", r.Source)
		}
		if r.OlderThan != nil && r.OlderThan.IsZero() {
			return errors.New("older-than is empty")
		}
	case SelectorChat:
		if r.ChatJID == "" {
			return errors.New("chat jid is required")
		}
	case SelectorEmail:
		if r.Email == "" {
			return errors.New("email is required")
		}
	case SelectorRaw:
		if r.RawID == uuid.Nil {
			return errors.New("raw id is required")
		}
	case SelectorDeletedMail:
		if r.OlderThan == nil || r.OlderThan.IsZero() {
			return errors.New("deleted-mail cutoff is required")
		}
	default:
		return errors.New("one selector is required")
	}
	return nil
}

func purgeTx(ctx context.Context, tx pgx.Tx, req PurgeRequest) (PurgeCounts, error) {
	var c PurgeCounts
	rawIDs, err := selectRawIDs(ctx, tx, req)
	if err != nil {
		return c, err
	}
	if req.Kind == SelectorDeletedMail || req.Kind == SelectorEmail {
		// Architect 69-r1: a raw row an outbox item still references stays, for the
		// 2-year purge and for person erasure alike. Fail closed: if the helper
		// cannot answer, the purge errors and nothing is deleted.
		var kept int
		if rawIDs, kept, err = withoutOutboxReferenced(ctx, tx, rawIDs); err != nil {
			return c, err
		}
		c.SkippedOutbox = kept
	}
	c.RawItems = len(rawIDs)
	if req.Kind == SelectorChat {
		if req.cp, err = counterpartOf(ctx, tx, req.ChatJID, rawIDs); err != nil {
			return c, err
		}
	}

	if req.Kind == SelectorEmail {
		// The numbers on the cards about to be erased (read before the raw rows go).
		if req.cp.phones, err = cardPhones(ctx, tx, rawIDs); err != nil {
			return c, err
		}
	}

	var docIDs []uuid.UUID
	if len(rawIDs) > 0 {
		docIDs, err = queryUUIDs(ctx, tx, `SELECT id FROM documents WHERE raw_item_id = ANY($1::uuid[])`, rawIDs)
		if err != nil {
			return c, fmt.Errorf("select documents: %w", err)
		}
	}
	c.Documents = len(docIDs)
	// The people these documents belong to (resolved through open merges),
	// for the merge audit below.
	var docPeople []uuid.UUID
	if len(docIDs) > 0 {
		docPeople, err = queryUUIDs(ctx, tx, `
			SELECT DISTINCT person_merge_canonical(person_id) FROM documents
			WHERE id = ANY($1::uuid[]) AND person_id IS NOT NULL`, docIDs)
		if err != nil {
			return c, fmt.Errorf("select document people: %w", err)
		}
	}

	if len(docIDs) > 0 {
		tag, err := tx.Exec(ctx, `
			DELETE FROM change_log
			WHERE entity = 'document' AND entity_id = ANY($1::uuid[])
		`, docIDs)
		if err != nil {
			return c, fmt.Errorf("delete change log: %w", err)
		}
		c.ChangeLogs = int(tag.RowsAffected())
		// documents.id is ON DELETE SET NULL from task_events. Null it in this
		// transaction so the reference is gone before the raw row disappears.
		if _, err := tx.Exec(ctx, `
			UPDATE task_events SET document_id = NULL WHERE document_id = ANY($1::uuid[])
		`, docIDs); err != nil {
			return c, fmt.Errorf("clear task evidence: %w", err)
		}
	}
	if len(rawIDs) > 0 {
		if _, err := tx.Exec(ctx, `DELETE FROM raw_items WHERE id = ANY($1::uuid[])`, rawIDs); err != nil {
			return c, fmt.Errorf("delete raw: %w", err)
		}
	}

	// The opaque thread token goes with the chat's last document (M1).
	if _, err := tx.Exec(ctx, `
		DELETE FROM wa_threads w
		WHERE NOT EXISTS (SELECT 1 FROM documents d WHERE d.thread_id = w.chat_jid)`); err != nil {
		return c, fmt.Errorf("delete thread tokens: %w", err)
	}

	if req.Kind == SelectorEmail {
		// A number another remaining card still lists stays.
		var gone []string
		for _, p := range req.cp.phones {
			r, err := contactsHoldingPhone(ctx, tx, p)
			if err != nil {
				return c, err
			}
			if r.docs == 0 {
				gone = append(gone, p)
			}
		}
		req.cp.phones = gone
	}

	personIDs, nIdent, err := deleteIdentities(ctx, tx, req)
	if err != nil {
		return c, err
	}
	c.Identities = nIdent
	// Before any merge is split or any person deleted: which open merges the
	// touched people's alias sets hold. The purge tombstone records them.
	cover, err := mergeCover(ctx, tx, append(docPeople, personIDs...))
	if err != nil {
		return c, err
	}
	// A merge justified by a contact number that was just erased no longer has
	// a reason to stand: split it, so the WhatsApp person is its own person
	// again (and, if that was erased too, is removed below).
	if nIdent > 0 {
		split, err := queryUUIDs(ctx, tx, `
			SELECT id FROM person_merges WHERE phone_identity_id IS NULL AND undone_at IS NULL`)
		if err != nil {
			return c, fmt.Errorf("merge ledger: %w", err)
		}
		for _, id := range split {
			if _, err := unmergeTx(ctx, tx, id, "erasure", "erasure_split", false); err != nil {
				return c, fmt.Errorf("split merge: %w", err)
			}
			c.Merges++
		}
	}
	if len(personIDs) > 0 {
		// Merge-ledger context before the people go: a WhatsApp-only person
		// that was merged onto a purged contact is left empty and carries its
		// own push-name display, so it is erased with the contact (MS-00a).
		pairs, err := mergePairs(ctx, tx, personIDs)
		if err != nil {
			return c, err
		}
		deleted, err := deleteEmptyPeople(ctx, tx, personIDs)
		if err != nil {
			return c, fmt.Errorf("delete people: %w", err)
		}
		c.People = len(deleted) // person_merges rows cascade with them
		gone := map[uuid.UUID]bool{}
		for _, d := range deleted {
			gone[d] = true
		}
		var orphans []uuid.UUID
		for _, p := range pairs {
			if gone[p.from] || gone[p.into] {
				c.Merges++
			}
			if gone[p.into] && !gone[p.from] {
				orphans = append(orphans, p.from)
			}
		}
		if len(orphans) > 0 {
			n, err := deleteEmptyPeople(ctx, tx, orphans)
			if err != nil {
				return c, fmt.Errorf("delete merged people: %w", err)
			}
			c.People += len(n)
		}
	}
	if len(personIDs) > 0 && (req.Kind == SelectorChat || req.Kind == SelectorEmail) {
		if err := eraseEmptiedMergedPeople(ctx, tx, personIDs, &c); err != nil {
			return c, err
		}
	}
	if err := eraseMergeArtifacts(ctx, tx, &c); err != nil {
		return c, err
	}

	if !req.Apply || (c.RawItems == 0 && c.Documents == 0 && c.Identities == 0 && c.People == 0 && c.ChangeLogs == 0 && c.Merges == 0) {
		return c, nil
	}
	summary := fmt.Sprintf("raw_items=%d documents=%d identities=%d people=%d merges=%d",
		c.RawItems, c.Documents, c.Identities, c.People, c.Merges)
	if req.Kind == SelectorDeletedMail {
		// Audit (MS-11c): a distinct, count-only event for the 2-year purge.
		summary = "deleted_mail " + summary
	}
	summary += cover.summary()
	if _, err := tx.Exec(ctx, `
		INSERT INTO change_log (entity, entity_id, op, summary)
		VALUES ('purge', $1, 'purge', $2)
	`, uuid.New(), summary); err != nil {
		return c, fmt.Errorf("purge tombstone: %w", err)
	}
	return c, nil
}

// withoutOutboxReferenced drops the ids that outbox.items.raw_item_id still
// references. context_retention has no privilege on outbox.items; it may only
// call the narrow SECURITY DEFINER helper from migration 039. Any error is
// returned (the caller aborts, so nothing is deleted).
func withoutOutboxReferenced(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) ([]uuid.UUID, int, error) {
	if len(ids) == 0 {
		return ids, 0, nil
	}
	var ref []uuid.UUID
	if err := tx.QueryRow(ctx, `SELECT outbox.outbox_raw_items_referenced($1::uuid[])`, ids).Scan(&ref); err != nil {
		return nil, 0, fmt.Errorf("outbox reference check: %w", err)
	}
	if len(ref) == 0 {
		return ids, 0, nil
	}
	skip := make(map[uuid.UUID]bool, len(ref))
	for _, r := range ref {
		skip[r] = true
	}
	keep := make([]uuid.UUID, 0, len(ids))
	for _, id := range ids {
		if !skip[id] {
			keep = append(keep, id)
		}
	}
	return keep, len(ids) - len(keep), nil
}

func selectRawIDs(ctx context.Context, tx pgx.Tx, req PurgeRequest) ([]uuid.UUID, error) {
	switch req.Kind {
	case SelectorSource:
		return queryUUIDs(ctx, tx, `
			SELECT id FROM raw_items
			WHERE source = $1
			  AND ($2::timestamptz IS NULL OR received_at < $2)
		`, req.Source, req.OlderThan)
	case SelectorChat:
		return queryUUIDs(ctx, tx, `
			SELECT id FROM raw_items
			WHERE source = 'whatsapp'
			  AND (split_part(source_id, '/', 1) = $1 OR COALESCE(payload->>'chat_jid', '') = $1)
		`, req.ChatJID)
	case SelectorEmail:
		return queryUUIDs(ctx, tx, `
			SELECT id FROM raw_items
			WHERE EXISTS (
			  SELECT 1 FROM jsonb_array_elements(
			    CASE WHEN jsonb_typeof(payload->'from') = 'array' THEN payload->'from' ELSE '[]'::jsonb END ||
			    CASE WHEN jsonb_typeof(payload->'to') = 'array' THEN payload->'to' ELSE '[]'::jsonb END ||
			    CASE WHEN jsonb_typeof(payload->'cc') = 'array' THEN payload->'cc' ELSE '[]'::jsonb END ||
			    CASE WHEN jsonb_typeof(payload->'bcc') = 'array' THEN payload->'bcc' ELSE '[]'::jsonb END ||
			    CASE WHEN jsonb_typeof(payload->'reply_to') = 'array' THEN payload->'reply_to' ELSE '[]'::jsonb END
			  ) AS e
			  WHERE lower(e->>'email') = lower($1)
			)
			OR EXISTS (
			  SELECT 1 FROM jsonb_array_elements_text(
			    CASE WHEN jsonb_typeof(payload->'emails') = 'array' THEN payload->'emails' ELSE '[]'::jsonb END
			  ) AS e
			  WHERE lower(e) = lower($1)
			)
			OR EXISTS (
			  SELECT 1 FROM jsonb_array_elements_text(
			    CASE WHEN jsonb_typeof(payload->'attendees') = 'array' THEN payload->'attendees' ELSE '[]'::jsonb END
			  ) AS e
			  WHERE lower(e) = lower($1)
			)
		`, req.Email)
	case SelectorRaw:
		return queryUUIDs(ctx, tx, `SELECT id FROM raw_items WHERE id = $1`, req.RawID)
	case SelectorDeletedMail:
		// MS-11c: deleted in iCloud before the cutoff, and not live anywhere.
		// A raw row with any live location, or a more recent delete, stays.
		return queryUUIDs(ctx, tx, `
			SELECT r.id FROM raw_items r
			WHERE r.source = 'email'
			  AND EXISTS (SELECT 1 FROM email_locations l
			               WHERE l.raw_item_id = r.id AND l.deleted_at < $1)
			  AND NOT EXISTS (SELECT 1 FROM email_locations l
			               WHERE l.raw_item_id = r.id
			                 AND l.superseded_at IS NULL AND l.moved_at IS NULL
			                 AND (l.deleted_at IS NULL OR l.deleted_at >= $1))
		`, req.OlderThan)
	default:
		return nil, errors.New("one selector is required")
	}
}

func deleteIdentities(ctx context.Context, tx pgx.Tx, req PurgeRequest) ([]uuid.UUID, int, error) {
	var q string
	var args []any
	switch req.Kind {
	case SelectorEmail:
		// The address, and the contacts-sourced numbers of the erased cards
		// that no remaining card lists. A WhatsApp-derived row is not matched:
		// it is WhatsApp data, erased by the chat or source selector.
		q = `
			DELETE FROM identities i
			WHERE (i.kind = 'email' AND lower(i.value) = lower($1))
			   OR (i.source = 'contacts' AND i.kind = 'phone' AND i.value = ANY($2::text[]))
			RETURNING i.person_id`
		args = []any{req.Email, nz(req.cp.phones)}
	case SelectorChat:
		// The chat JID itself, and for a 1:1 chat the counterpart's other
		// WhatsApp handles and the number WhatsApp derived for them
		// (kind=phone, source=whatsapp). A contacts-sourced identity is never
		// matched: source = 'whatsapp' is in every clause but the first, and a
		// contacts card is not WhatsApp data. Group chats keep member
		// identities (see docs/PRIVACY.md).
		q = `
			DELETE FROM identities
			WHERE value = $1
			   OR (source = 'whatsapp' AND kind IN ('whatsapp_jid', 'whatsapp_lid') AND value = ANY($2::text[]))
			   OR (source = 'whatsapp' AND kind = 'phone' AND value = ANY($3::text[]))
			   OR (source = 'whatsapp' AND kind IN ('whatsapp_jid', 'whatsapp_lid', 'phone') AND person_id = ANY($4::uuid[]))
			RETURNING person_id`
		args = []any{req.ChatJID, nz(req.cp.handles), nz(req.cp.phones), nzu(req.cp.persons)}
	case SelectorDeletedMail:
		// Derived: email handles whose person now has no email document. A
		// person's documents include those still stored on the people merged
		// into it (deferred merges, migration 057).
		q = `
			DELETE FROM identities i
			WHERE i.source = 'email'
			  AND NOT EXISTS (
			    SELECT 1 FROM documents d
			    WHERE d.person_id = ANY (person_merge_aliases(i.person_id)) AND d.source = 'email'
			  )
			RETURNING person_id`
	case SelectorSource:
		if req.OlderThan != nil {
			// Raw rows already deleted. Keep a handle that still has a document
			// of this source, on its person or on a person merged into it.
			// Drop handles whose mail (or chat) is gone.
			q = `
				DELETE FROM identities i
				WHERE i.source = $1
				  AND NOT EXISTS (
				    SELECT 1 FROM documents d
				    WHERE d.person_id = ANY (person_merge_aliases(i.person_id)) AND d.source = $1
				  )
				RETURNING person_id`
			args = []any{req.Source}
		} else {
			q = `DELETE FROM identities WHERE source = $1 RETURNING person_id`
			args = []any{req.Source}
		}
	default:
		return nil, 0, nil
	}
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, 0, fmt.Errorf("delete identities: %w", err)
	}
	defer rows.Close()
	seen := map[uuid.UUID]struct{}{}
	var people []uuid.UUID
	n := 0
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, 0, err
		}
		n++
		if _, ok := seen[id]; ok {
			continue
		}
		seen[id] = struct{}{}
		people = append(people, id)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return people, n, nil
}

func queryUUIDs(ctx context.Context, tx pgx.Tx, q string, args ...any) ([]uuid.UUID, error) {
	rows, err := tx.Query(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, rows.Err()
}

type mergePair struct{ from, into uuid.UUID }

// mergePairs lists the ledger rows that touch any of the given people.
func mergePairs(ctx context.Context, tx pgx.Tx, people []uuid.UUID) ([]mergePair, error) {
	rows, err := tx.Query(ctx, `
		SELECT from_person, into_person FROM person_merges
		WHERE from_person = ANY($1::uuid[]) OR into_person = ANY($1::uuid[])`, people)
	if err != nil {
		return nil, fmt.Errorf("merge ledger: %w", err)
	}
	defer rows.Close()
	var out []mergePair
	for rows.Next() {
		var p mergePair
		if err := rows.Scan(&p.from, &p.into); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// eraseMergeArtifacts removes ledger and audit rows that no longer describe
// anything: a merge with no moved item left (its identities or documents were
// erased), and audit rows whose merge, person or identity is gone. They hold
// ids and codes only, but an id of an erased person is still a link.
func eraseMergeArtifacts(ctx context.Context, tx pgx.Tx, c *PurgeCounts) error {
	// An open merge about to go may still explain deferred documents (stored
	// on its source or on a person merged into that source): re-home them
	// first, as a document move would have left them.
	cut, err := queryUUIDs(ctx, tx, `
		SELECT DISTINCT m.from_person FROM person_merges m
		WHERE m.undone_at IS NULL
		  AND NOT EXISTS (SELECT 1 FROM person_merge_items it WHERE it.merge_id = m.id)`)
	if err != nil {
		return fmt.Errorf("merge ledger: %w", err)
	}
	if err := rehomeDeferred(ctx, tx, cut, nil); err != nil {
		return err
	}
	froms, err := queryUUIDs(ctx, tx, `
		DELETE FROM person_merges m
		WHERE NOT EXISTS (SELECT 1 FROM person_merge_items it WHERE it.merge_id = m.id)
		RETURNING from_person`)
	if err != nil {
		return fmt.Errorf("delete merge ledger: %w", err)
	}
	c.Merges += len(froms)
	if len(froms) > 0 {
		// The WhatsApp person a merge emptied keeps its push-name display
		// until it is erased with the ledger row that explained it.
		n, err := deleteEmptyPeople(ctx, tx, froms)
		if err != nil {
			return fmt.Errorf("delete merged people: %w", err)
		}
		c.People += len(n)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM identity_audit a
		WHERE (a.merge_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM person_merges m WHERE m.id = a.merge_id))
		   OR (a.person_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM people p WHERE p.id = a.person_id))
		   OR (a.identity_id IS NOT NULL AND NOT EXISTS (SELECT 1 FROM identities i WHERE i.id = a.identity_id))`); err != nil {
		return fmt.Errorf("delete identity audit: %w", err)
	}
	return nil
}

// cardPhones lists the normalised numbers on the contacts rows among rawIDs.
func cardPhones(ctx context.Context, tx pgx.Tx, rawIDs []uuid.UUID) ([]string, error) {
	if len(rawIDs) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT p FROM raw_items r, jsonb_array_elements_text(
		  CASE WHEN jsonb_typeof(r.payload->'phones') = 'array' THEN r.payload->'phones' ELSE '[]'::jsonb END
		) p
		WHERE r.id = ANY($1::uuid[]) AND r.source = 'contacts'`, rawIDs)
	if err != nil {
		return nil, fmt.Errorf("card phones: %w", err)
	}
	defer rows.Close()
	seen := map[string]bool{}
	var out []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			return nil, err
		}
		if n := waid.NormalisePhone(p); n != "" && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out, rows.Err()
}

// counterpart is who a 1:1 chat purge reaches beyond the chat JID.
type counterpart struct {
	handles []string    // WhatsApp JIDs and LIDs the counterpart sent as
	phones  []string    // E.164 numbers WhatsApp derived for them
	persons []uuid.UUID // people that hold the chat JID (chat selector)
}

func nz(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func nzu(s []uuid.UUID) []uuid.UUID {
	if s == nil {
		return []uuid.UUID{}
	}
	return s
}

// counterpartOf reads, before the raw rows go, the handles the other side of a
// 1:1 chat used (sender JID, alternate JID/LID, the phone WhatsApp reported)
// and the people that hold the chat JID. A group, broadcast or newsletter has
// no single counterpart: it returns nothing, so shared member identities stay.
func counterpartOf(ctx context.Context, tx pgx.Tx, chatJID string, rawIDs []uuid.UUID) (counterpart, error) {
	var cp counterpart
	if !waid.IsPhoneJID(chatJID) && !waid.IsLID(chatJID) {
		return cp, nil
	}
	handles := map[string]bool{chatJID: true}
	phones := map[string]bool{}
	addPhone := func(jid string) {
		if p, ok := waid.PhoneE164(jid); ok {
			phones[p] = true
		}
	}
	addPhone(chatJID)
	if len(rawIDs) > 0 {
		rows, err := tx.Query(ctx, `
			SELECT DISTINCT COALESCE(payload->>'sender_jid', ''), COALESCE(payload->>'sender_alt', ''), COALESCE(payload->>'sender_pn', '')
			FROM raw_items
			WHERE id = ANY($1::uuid[]) AND NOT COALESCE((payload->>'from_me')::boolean, false)`, rawIDs)
		if err != nil {
			return cp, fmt.Errorf("counterpart: %w", err)
		}
		for rows.Next() {
			var sender, alt, pn string
			if err := rows.Scan(&sender, &alt, &pn); err != nil {
				rows.Close()
				return cp, err
			}
			for _, j := range []string{sender, alt, pn} {
				if j == "" {
					continue
				}
				if waid.IsPhoneJID(j) || waid.IsLID(j) {
					handles[j] = true
				}
				addPhone(j)
			}
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return cp, err
		}
	}
	for h := range handles {
		cp.handles = append(cp.handles, h)
	}
	for p := range phones {
		cp.phones = append(cp.phones, p)
	}
	var err error
	cp.persons, err = queryUUIDs(ctx, tx, `SELECT DISTINCT person_id FROM identities WHERE value = ANY($1::text[])`, cp.handles)
	if err != nil {
		return cp, fmt.Errorf("counterpart: %w", err)
	}
	return cp, nil
}

// eraseEmptiedMergedPeople removes the WhatsApp-only people that a merge moved
// onto one of the given people and that no longer hold any identity, with their
// ledger rows (person_merges cascades). The merged-onto person is kept when it
// still holds a contacts identity. Used by the chat and email selectors.
func eraseEmptiedMergedPeople(ctx context.Context, tx pgx.Tx, into []uuid.UUID, c *PurgeCounts) error {
	froms, err := queryUUIDs(ctx, tx, `
		SELECT DISTINCT from_person FROM person_merges WHERE into_person = ANY($1::uuid[])`, into)
	if err != nil {
		return fmt.Errorf("merge ledger: %w", err)
	}
	if len(froms) == 0 {
		return nil
	}
	n, err := deleteEmptyPeople(ctx, tx, froms)
	if err != nil {
		return fmt.Errorf("delete merged people: %w", err)
	}
	c.People += len(n)
	return nil
}

// deleteEmptyPeople deletes those of ids that hold no identity and returns
// the ids deleted. Every purge path deletes people through it.
//
// With deferred merges (MergeDocMoveLimit 0, Round 108) a merged-away person
// can still hold documents, and a person's documents can resolve through a
// chain of merges (person_merge_aliases). Deleting a person drops its merge
// rows (ON DELETE CASCADE) and sets documents.person_id to NULL on its own
// documents, so the documents that resolved through it would end up on a
// different person than a full document move would have left them. They are
// re-homed first (rehomeDeferred); documents whose canonical person is itself
// being deleted end NULL, exactly as ON DELETE SET NULL treats moved ones.
//
// There is no person-scoped purge selector. A future one must select
// documents with person_id = ANY(person_merge_aliases(id)) (Store.PersonAliases),
// never person_id = id alone.
func deleteEmptyPeople(ctx context.Context, tx pgx.Tx, ids []uuid.UUID) ([]uuid.UUID, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	doomed, err := queryUUIDs(ctx, tx, `
		SELECT id FROM people
		WHERE id = ANY($1::uuid[])
		  AND NOT EXISTS (SELECT 1 FROM identities i WHERE i.person_id = people.id)`, ids)
	if err != nil || len(doomed) == 0 {
		return nil, err
	}
	if err := rehomeDeferred(ctx, tx, doomed, doomed); err != nil {
		return nil, err
	}
	return queryUUIDs(ctx, tx, `
		DELETE FROM people
		WHERE id = ANY($1::uuid[])
		  AND NOT EXISTS (SELECT 1 FROM identities i WHERE i.person_id = people.id)
		RETURNING id`, doomed)
}

// rehomeDeferred is the erasure half of read-time merge resolution (migration
// 057). cut holds people about to be deleted or whose open outgoing merge is
// about to be deleted. Every document stored on a merged-away person whose
// merge path passes through cut gets its canonical person as resolved now,
// before the ledger changes, or NULL when that person is in doomed. Only the
// rows a delete would otherwise re-attribute are touched (a deleted person's
// own rows would be set NULL by the foreign key anyway); nothing else moves,
// and an unmerge never calls it.
func rehomeDeferred(ctx context.Context, tx pgx.Tx, cut, doomed []uuid.UUID) error {
	if len(cut) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		WITH src AS (
			SELECT p, person_merge_path(p) AS path
			FROM (SELECT DISTINCT from_person AS p FROM person_merges WHERE undone_at IS NULL) s
		),
		hit AS (
			SELECT p, person_merge_canonical(p) AS canon
			FROM src
			WHERE path && $1::uuid[]
		)
		UPDATE documents d
		SET person_id = CASE WHEN h.canon = ANY ($2::uuid[]) THEN NULL ELSE h.canon END
		FROM hit h
		WHERE d.person_id = h.p`, cut, nzu(doomed)); err != nil {
		return fmt.Errorf("rehome deferred documents: %w", err)
	}
	return nil
}

// aliasCover is the merge context of one purge (Round 108, SA-RPT-108 AC5):
// the size of the union of the alias sets of every person the purge touched
// (people whose documents or identities it deleted, each taken through its
// canonical person) and the open merges inside that union. Merge ids are
// random UUIDs, not personal data; they let an auditor tie the purge to the
// ledger rows it covered even after eraseMergeArtifacts has deleted them.
type aliasCover struct {
	people int
	merges []uuid.UUID
}

// summary is the suffix of the purge change_log row, empty when no merge was
// covered (so a purge outside any merge keeps its old summary).
func (a aliasCover) summary() string {
	if len(a.merges) == 0 {
		return ""
	}
	ids := make([]string, len(a.merges))
	for i, m := range a.merges {
		ids[i] = m.String()
	}
	return fmt.Sprintf(" alias_set=%d alias_merges=%d merge_ids=%s", a.people, len(a.merges), strings.Join(ids, ","))
}

func mergeCover(ctx context.Context, tx pgx.Tx, people []uuid.UUID) (aliasCover, error) {
	var a aliasCover
	if len(people) == 0 {
		return a, nil
	}
	if err := tx.QueryRow(ctx, `
		WITH s AS (
			SELECT DISTINCT u.a
			FROM unnest($1::uuid[]) AS t(p)
			CROSS JOIN LATERAL unnest(person_merge_aliases(person_merge_canonical(t.p))) AS u(a)
		)
		SELECT (SELECT count(*) FROM s),
		       COALESCE((SELECT array_agg(m.id ORDER BY m.id) FROM person_merges m
		                 WHERE m.undone_at IS NULL AND m.from_person IN (SELECT a FROM s)), '{}'::uuid[])`,
		people).Scan(&a.people, &a.merges); err != nil {
		return a, fmt.Errorf("merge cover: %w", err)
	}
	return a, nil
}
