package store_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
	"github.com/example-org/ai-context-layer/internal/waid"
)

// BUI-28 r9: ClassAEligibleIdentity source reordering (identity -> outbox ->
// contact card -> corpus). Pure OR of positives; cheap sources run before the
// slow documents scan so an earlier positive is never masked by a scan error
// or timeout.

func TestBUI28R9_EvalClassASources(t *testing.T) {
	errScan := errors.New("statement timeout")

	// Reference OR in the OLD order: identity -> outbox -> corpus -> contact card.
	oldOrderRef := func(ident, outbox, card, corpus bool) (bool, string) {
		switch {
		case ident:
			return true, store.ClassAOwnerConfirmed
		case outbox:
			return true, store.ClassAOutboundHistory
		case corpus:
			return true, store.ClassAOutboundHistory
		case card:
			return true, store.ClassAEmailInContacts
		default:
			return false, ""
		}
	}

	t.Run("all_16_combos_and_last_source_error", func(t *testing.T) {
		for mask := 0; mask < 16; mask++ {
			ident := mask&1 != 0
			outbox := mask&2 != 0
			card := mask&4 != 0
			corpus := mask&8 != 0
			for _, lastErr := range []bool{false, true} {
				name := fmt.Sprintf("id=%v_ob=%v_card=%v_corp=%v_lastErr=%v", ident, outbox, card, corpus, lastErr)
				t.Run(name, func(t *testing.T) {
					corpusCalled := false
					sources := []store.ClassASource{
						store.NewClassASource(store.ClassAOwnerConfirmed, func(context.Context) (bool, error) { return ident, nil }),
						store.NewClassASource(store.ClassAOutboundHistory, func(context.Context) (bool, error) { return outbox, nil }),
						store.NewClassASource(store.ClassAEmailInContacts, func(context.Context) (bool, error) { return card, nil }),
						store.NewClassASource(store.ClassAOutboundHistory, func(context.Context) (bool, error) {
							corpusCalled = true
							if lastErr {
								return false, errScan
							}
							return corpus, nil
						}),
					}

					gotOK, gotReason, gotFailed := store.EvalClassASourcesForTest(context.Background(), sources)
					oldOK, oldReason := oldOrderRef(ident, outbox, card, corpus)

					if !lastErr {
						if gotFailed {
							t.Fatalf("unexpected failed=true (reason=%q)", gotReason)
						}
						if gotOK != oldOK {
							t.Fatalf("eligibility = %v, old order = %v", gotOK, oldOK)
						}
						// Reason matches old order except when card and corpus are both true
						// and neither identity nor outbox matched.
						wantReason := oldReason
						if !ident && !outbox && card && corpus {
							wantReason = store.ClassAEmailInContacts
						}
						if gotReason != wantReason {
							t.Fatalf("reason = %q, want %q (old=%q)", gotReason, wantReason, oldReason)
						}
						return
					}

					// lastErr == true: error on the last (corpus) source only.
					earlierPositive := ident || outbox || card
					if earlierPositive {
						if !gotOK || gotFailed {
							t.Fatalf("earlier positive masked by scan error: ok=%v reason=%q failed=%v", gotOK, gotReason, gotFailed)
						}
						if corpusCalled {
							t.Fatal("corpus scan was called despite earlier positive")
						}
					} else {
						if gotOK || !gotFailed || gotReason != store.ClassALookupFailed {
							t.Fatalf("scan error without earlier positive = (%v, %q, %v), want (false, %q, true)",
								gotOK, gotReason, gotFailed, store.ClassALookupFailed)
						}
						if !corpusCalled {
							t.Fatal("expected corpus scan to run when earlier sources were false")
						}
					}
				})
			}
		}
	})

	t.Run("scan_error_with_no_earlier_positive_fails_closed", func(t *testing.T) {
		sources := []store.ClassASource{
			store.NewClassASource(store.ClassAOwnerConfirmed, func(context.Context) (bool, error) { return false, nil }),
			store.NewClassASource(store.ClassAOutboundHistory, func(context.Context) (bool, error) { return false, nil }),
			store.NewClassASource(store.ClassAEmailInContacts, func(context.Context) (bool, error) { return false, nil }),
			store.NewClassASource(store.ClassAOutboundHistory, func(context.Context) (bool, error) { return false, errScan }),
		}
		ok, reason, failed := store.EvalClassASourcesForTest(context.Background(), sources)
		if ok || !failed || reason != store.ClassALookupFailed {
			t.Fatalf("got (%v, %q, %v), want (false, %q, true)", ok, reason, failed, store.ClassALookupFailed)
		}
	})

	t.Run("early_source_error_fails_closed", func(t *testing.T) {
		for failIdx := 0; failIdx < 3; failIdx++ {
			var ran []int
			sources := make([]store.ClassASource, 4)
			for i := 0; i < 4; i++ {
				idx := i
				sources[i] = store.NewClassASource("r", func(context.Context) (bool, error) {
					ran = append(ran, idx)
					if idx == failIdx {
						return false, errScan
					}
					return false, nil
				})
			}
			ok, reason, failed := store.EvalClassASourcesForTest(context.Background(), sources)
			if ok || !failed || reason != store.ClassALookupFailed {
				t.Fatalf("failIdx=%d: got (%v, %q, %v), want (false, %q, true)", failIdx, ok, reason, failed, store.ClassALookupFailed)
			}
			if len(ran) != failIdx+1 {
				t.Fatalf("failIdx=%d: ran %v, expected stop at %d", failIdx, ran, failIdx)
			}
		}
	})

	t.Run("scan_error_after_earlier_positive_never_called", func(t *testing.T) {
		cases := []struct {
			name   string
			hitIdx int
			reason string
		}{
			{"identity", 0, store.ClassAOwnerConfirmed},
			{"outbox", 1, store.ClassAOutboundHistory},
			{"contact_card", 2, store.ClassAEmailInContacts},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				scanCalled := false
				reasons := []string{store.ClassAOwnerConfirmed, store.ClassAOutboundHistory, store.ClassAEmailInContacts}
				var sources []store.ClassASource
				for i, r := range reasons {
					hit := i == tc.hitIdx
					sources = append(sources, store.NewClassASource(r, func(context.Context) (bool, error) { return hit, nil }))
				}
				sources = append(sources, store.NewClassASource(store.ClassAOutboundHistory, func(context.Context) (bool, error) {
					scanCalled = true
					return false, errScan
				}))
				ok, reason, failed := store.EvalClassASourcesForTest(context.Background(), sources)
				if !ok || failed || reason != tc.reason {
					t.Fatalf("got (%v, %q, %v), want (true, %q, false)", ok, reason, failed, tc.reason)
				}
				if scanCalled {
					t.Fatal("corpus scan was called after earlier positive")
				}
			})
		}
	})

	t.Run("context_cancellation_and_deadline", func(t *testing.T) {
		t.Run("already_cancelled_runs_no_source", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			called := 0
			sources := []store.ClassASource{
				store.NewClassASource(store.ClassAOwnerConfirmed, func(context.Context) (bool, error) { called++; return true, nil }),
				store.NewClassASource(store.ClassAOutboundHistory, func(context.Context) (bool, error) { called++; return true, nil }),
			}
			ok, reason, failed := store.EvalClassASourcesForTest(ctx, sources)
			if ok || !failed || reason != store.ClassALookupFailed {
				t.Fatalf("got (%v, %q, %v), want (false, %q, true)", ok, reason, failed, store.ClassALookupFailed)
			}
			if called != 0 {
				t.Fatalf("called %d sources on already-cancelled context, want 0", called)
			}
		})

		t.Run("already_past_deadline_runs_no_source", func(t *testing.T) {
			ctx, cancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
			defer cancel()
			called := 0
			sources := []store.ClassASource{
				store.NewClassASource(store.ClassAOwnerConfirmed, func(context.Context) (bool, error) { called++; return true, nil }),
			}
			ok, reason, failed := store.EvalClassASourcesForTest(ctx, sources)
			if ok || !failed || reason != store.ClassALookupFailed {
				t.Fatalf("got (%v, %q, %v), want (false, %q, true)", ok, reason, failed, store.ClassALookupFailed)
			}
			if called != 0 {
				t.Fatalf("called %d sources on expired deadline, want 0", called)
			}
		})

		t.Run("cancelled_between_sources_before_positive_fails_closed", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			var ran []string
			sources := []store.ClassASource{
				store.NewClassASource(store.ClassAOwnerConfirmed, func(context.Context) (bool, error) {
					ran = append(ran, "identity")
					return false, nil
				}),
				store.NewClassASource(store.ClassAOutboundHistory, func(context.Context) (bool, error) {
					ran = append(ran, "outbox")
					cancel()
					return false, nil
				}),
				store.NewClassASource(store.ClassAEmailInContacts, func(context.Context) (bool, error) {
					ran = append(ran, "contact_card")
					return true, nil
				}),
				store.NewClassASource(store.ClassAOutboundHistory, func(context.Context) (bool, error) {
					ran = append(ran, "corpus")
					return true, nil
				}),
			}
			ok, reason, failed := store.EvalClassASourcesForTest(ctx, sources)
			if ok || !failed || reason != store.ClassALookupFailed {
				t.Fatalf("got (%v, %q, %v), want (false, %q, true)", ok, reason, failed, store.ClassALookupFailed)
			}
			if !slices.Equal(ran, []string{"identity", "outbox"}) {
				t.Fatalf("ran = %v, want [identity outbox]", ran)
			}
		})

		t.Run("deadline_exceeded_between_sources_fails_closed", func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
			defer cancel()
			var ran []string
			sources := []store.ClassASource{
				store.NewClassASource(store.ClassAOwnerConfirmed, func(ctx context.Context) (bool, error) {
					ran = append(ran, "identity")
					<-ctx.Done()
					return false, nil
				}),
				store.NewClassASource(store.ClassAOutboundHistory, func(context.Context) (bool, error) {
					ran = append(ran, "outbox")
					return true, nil
				}),
			}
			ok, reason, failed := store.EvalClassASourcesForTest(ctx, sources)
			if ok || !failed || reason != store.ClassALookupFailed {
				t.Fatalf("got (%v, %q, %v), want (false, %q, true)", ok, reason, failed, store.ClassALookupFailed)
			}
			if !slices.Equal(ran, []string{"identity"}) {
				t.Fatalf("ran = %v, want [identity]", ran)
			}
		})

		t.Run("positive_found_before_cancel_is_eligible", func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var ran []string
			sources := []store.ClassASource{
				store.NewClassASource(store.ClassAOwnerConfirmed, func(context.Context) (bool, error) {
					ran = append(ran, "identity")
					return false, nil
				}),
				store.NewClassASource(store.ClassAOutboundHistory, func(context.Context) (bool, error) {
					ran = append(ran, "outbox")
					cancel()
					return true, nil
				}),
				store.NewClassASource(store.ClassAEmailInContacts, func(context.Context) (bool, error) {
					ran = append(ran, "contact_card")
					return false, nil
				}),
			}
			ok, reason, failed := store.EvalClassASourcesForTest(ctx, sources)
			if !ok || failed || reason != store.ClassAOutboundHistory {
				t.Fatalf("got (%v, %q, %v), want (true, %q, false)", ok, reason, failed, store.ClassAOutboundHistory)
			}
			if !slices.Equal(ran, []string{"identity", "outbox"}) {
				t.Fatalf("ran = %v, want [identity outbox]", ran)
			}
		})
	})

	t.Run("exact_call_order", func(t *testing.T) {
		var order []string
		sources := []store.ClassASource{
			store.NewClassASource(store.ClassAOwnerConfirmed, func(context.Context) (bool, error) {
				order = append(order, "identity")
				return false, nil
			}),
			store.NewClassASource(store.ClassAOutboundHistory, func(context.Context) (bool, error) {
				order = append(order, "outbox")
				return false, nil
			}),
			store.NewClassASource(store.ClassAEmailInContacts, func(context.Context) (bool, error) {
				order = append(order, "contact_card")
				return false, nil
			}),
			store.NewClassASource(store.ClassAOutboundHistory, func(context.Context) (bool, error) {
				order = append(order, "corpus")
				return false, nil
			}),
		}
		ok, reason, failed := store.EvalClassASourcesForTest(context.Background(), sources)
		if ok || failed || reason != "" {
			t.Fatalf("got (%v, %q, %v), want (false, \"\", false)", ok, reason, failed)
		}
		want := []string{"identity", "outbox", "contact_card", "corpus"}
		if !slices.Equal(order, want) {
			t.Fatalf("call order = %v, want %v", order, want)
		}
	})
}

type r9AllowAllElig struct{}

func (r9AllowAllElig) ClassAEligibleIdentity(context.Context, string, string) (bool, string) {
	return true, store.ClassAOwnerConfirmed
}

// oldOrderClassAEligible mirrors the pre-BUI-28-r9 evaluation order:
// (1) identities.owner_confirmed_at -> (2) outboxSentTo -> (3) corpusSentTo ->
// (4) emailOnContactCard (email only), using the real SQL helpers.
func oldOrderClassAEligible(ctx context.Context, s *store.Store, kind, value string) (bool, string) {
	kind, value = strings.ToLower(strings.TrimSpace(kind)), strings.TrimSpace(value)
	if kind == "email" {
		value = strings.ToLower(value)
	}
	if value == "" || (kind != waid.KindJID && kind != waid.KindLID && kind != "email") {
		return false, store.ClassAUnsupported
	}
	var found, confirmed bool
	err := s.Pool.QueryRow(ctx, `
		SELECT true, owner_confirmed_at IS NOT NULL FROM identities WHERE kind = $1 AND value = $2`,
		kind, value).Scan(&found, &confirmed)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
	case err != nil:
		return false, store.ClassALookupFailed
	case confirmed:
		return true, store.ClassAOwnerConfirmed
	}
	if sent, err := s.OutboxSentToForTest(ctx, kind, value); err != nil {
		return false, store.ClassALookupFailed
	} else if sent {
		return true, store.ClassAOutboundHistory
	}
	if sent, err := s.CorpusSentToForTest(ctx, kind, value); err != nil {
		return false, store.ClassALookupFailed
	} else if sent {
		return true, store.ClassAOutboundHistory
	}
	if kind == "email" {
		if in, err := s.EmailOnContactCardForTest(ctx, value); err != nil {
			return false, store.ClassALookupFailed
		} else if in {
			return true, store.ClassAEmailInContacts
		}
	}
	if !found {
		return false, store.ClassAUnknown
	}
	return false, store.ClassANotConfirmed
}

func TestBUI28R9_ClassAEligibleIdentityDBMatchesOldOrder(t *testing.T) {
	admin := testutil.Store(t)
	mcp := testutil.OpenRole(t, "context_mcp", 2)
	owner := testutil.OpenRole(t, "context_owner", 2)
	disp := testutil.OpenRole(t, "context_dispatcher", 2)
	ctx := context.Background()

	// Helper: insert an identities row (confirmed or unconfirmed).
	addIdentity := func(kind, value string, ownerConfirmed bool) {
		t.Helper()
		var pid uuid.UUID
		if err := admin.Pool.QueryRow(ctx, `INSERT INTO people (display_name) VALUES ('fixture') RETURNING id`).Scan(&pid); err != nil {
			t.Fatal(err)
		}
		var ts any
		if ownerConfirmed {
			ts = time.Now().UTC()
		}
		if _, err := admin.Pool.Exec(ctx, `
			INSERT INTO identities (person_id, kind, value, source, confirmed, owner_confirmed_at)
			VALUES ($1, $2, $3, 'test', $4, $5)`, pid, kind, value, ownerConfirmed, ts); err != nil {
			t.Fatal(err)
		}
	}

	// Helper: insert a live CardDAV contact document listing addr.
	addContactCard := func(uid, addr string) {
		t.Helper()
		var raw uuid.UUID
		if err := admin.Pool.QueryRow(ctx, `
			INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
			VALUES ('contacts', $1, '{}', $1, now(), 'done') RETURNING id`, uid).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		meta, _ := json.Marshal(map[string]any{"emails": []string{addr}})
		if _, err := admin.Pool.Exec(ctx, `
			INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, metadata)
			VALUES ($1, 'contacts', $2, 'contact', 'card', 'card', now(), $3)`, raw, uid, meta); err != nil {
			t.Fatal(err)
		}
	}

	// Helper: insert a Sent-folder email document to addr within the 90-day window.
	addSentEmailDoc := func(id, addr string) {
		t.Helper()
		var raw uuid.UUID
		if err := admin.Pool.QueryRow(ctx, `
			INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
			VALUES ('email', $1, '{}', $1, now(), 'done') RETURNING id`, "mid:"+id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		meta, _ := json.Marshal(map[string]any{
			"mailbox": "Sent Messages",
			"to":      []map[string]string{{"email": addr}},
		})
		if _, err := admin.Pool.Exec(ctx, `
			INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, metadata)
			VALUES ($1, 'email', $2, 'email', 't', 'b', $3, $4)`, raw, "mid:"+id, time.Now().Add(-24*time.Hour), meta); err != nil {
			t.Fatal(err)
		}
		addLoc(t, admin, raw, "Sent Messages", sp("sent"), 1, int(raw[0])+1, false)
	}

	// Helper: insert a 1:1 from_me WhatsApp document in chat within the 90-day window.
	addSentWADoc := func(id, chat string) {
		t.Helper()
		var raw uuid.UUID
		if err := admin.Pool.QueryRow(ctx, `
			INSERT INTO raw_items (source, source_id, payload, content_hash, received_at, process_status)
			VALUES ('whatsapp', $1, '{}', $1, now(), 'done') RETURNING id`, chat+"/"+id).Scan(&raw); err != nil {
			t.Fatal(err)
		}
		meta, _ := json.Marshal(map[string]any{
			"chat_jid": chat,
			"from_me":  true,
			"is_group": false,
		})
		if _, err := admin.Pool.Exec(ctx, `
			INSERT INTO documents (raw_item_id, source, source_id, kind, title, body, occurred_at, metadata)
			VALUES ($1, 'whatsapp', $2, 'message', 'wa', 'hi', $3, $4)`, raw, chat+"/"+id, time.Now().Add(-24*time.Hour), meta); err != nil {
			t.Fatal(err)
		}
	}

	// Enable channels + class A gate so we can create real sent outbox rows.
	if _, err := owner.ClassAGateSet(ctx, true, "owner_cli", "r9_test"); err != nil {
		t.Fatal(err)
	}
	for _, ch := range []string{"email", "whatsapp"} {
		if _, err := owner.ControlEnable(ctx, ch, "owner_cli", "r9_test"); err != nil {
			t.Fatal(err)
		}
	}
	disp.SetClassAEligibility(r9AllowAllElig{})

	addOutboxSentEmail := func(idem, addr string) {
		t.Helper()
		target, _ := json.Marshal(map[string]any{"to": []string{addr}})
		payload, _ := json.Marshal(map[string]any{"subject": "s", "body": "b"})
		d, err := mcp.CreateDraft(ctx, "grokbot-drafter", idem, "email", "email_new", "A", target, payload, nil)
		if err != nil {
			t.Fatal(err)
		}
		if r, err := testutil.ApproveTokenForTest(t, mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
			t.Fatalf("approve email outbox fixture: %+v %v", r, err)
		}
		row, err := disp.OutboxClaim(ctx, "email", "<"+idem+"@example.invalid>", 5*time.Minute)
		if err != nil || row.Code != "ok" {
			t.Fatalf("claim email outbox fixture: %+v %v", row, err)
		}
		if err := disp.MarkSent(ctx, row.ID, "<"+idem+"@example.invalid>"); err != nil {
			t.Fatal(err)
		}
	}

	addOutboxSentWA := func(idem, chat string) {
		t.Helper()
		target, _ := json.Marshal(map[string]any{"chat_jid": chat})
		payload, _ := json.Marshal(map[string]any{"text": "hi"})
		d, err := mcp.CreateDraft(ctx, "grokbot-drafter", idem, "whatsapp", "message", "A", target, payload, nil)
		if err != nil {
			t.Fatal(err)
		}
		if r, err := testutil.ApproveTokenForTest(t, mcp, d.ID, d.ContentSHA256, "owner-approver"); err != nil || !r.OK {
			t.Fatalf("approve wa outbox fixture: %+v %v", r, err)
		}
		row, err := disp.OutboxClaim(ctx, "whatsapp", "WAMID-"+idem, 5*time.Minute)
		if err != nil || row.Code != "ok" {
			t.Fatalf("claim wa outbox fixture: %+v %v", row, err)
		}
		if err := disp.MarkSent(ctx, row.ID, "WAMID-"+idem); err != nil {
			t.Fatal(err)
		}
	}

	// Set up fixtures covering every eligibility source and overlap case.
	const (
		emailConfirmed     = "confirmed@example.invalid"
		emailOutboxOnly    = "outbox-only@example.invalid"
		emailOutboxAndCard = "outbox-and-card@example.invalid"
		emailCorpusOnly    = "corpus-only@example.invalid"
		emailCardOnly      = "card-only@example.invalid"
		emailCardAndCorpus = "card-and-corpus@example.invalid"
		emailUnconfirmed   = "unconfirmed@example.invalid"
		emailUnknown       = "unknown@example.invalid"

		waConfirmed   = "15550100101@s.whatsapp.net"
		waOutboxOnly  = "15550100102@s.whatsapp.net"
		waCorpusOnly  = "100000000103@lid"
		waUnconfirmed = "100000000104@lid"
		waUnknown     = "15550100199@s.whatsapp.net"
	)

	addIdentity("email", emailConfirmed, true)
	addOutboxSentEmail("r9-ob-only", emailOutboxOnly)
	addOutboxSentEmail("r9-ob-card", emailOutboxAndCard)
	addContactCard("card-ob", emailOutboxAndCard)
	addSentEmailDoc("r9-corpus-only", emailCorpusOnly)
	addContactCard("card-only", emailCardOnly)
	addContactCard("card-overlap", emailCardAndCorpus)
	addSentEmailDoc("r9-corpus-overlap", emailCardAndCorpus)
	addIdentity("email", emailUnconfirmed, false)

	addIdentity(waid.KindJID, waConfirmed, true)
	addOutboxSentWA("r9-wa-ob", waOutboxOnly)
	addSentWADoc("m1", waCorpusOnly)
	addIdentity(waid.KindLID, waUnconfirmed, false)

	cases := []struct {
		name           string
		kind           string
		value          string
		wantOK         bool
		wantNewReason  string
		wantOldReason  string
		reasonDiffOkay bool
	}{
		{"email_owner_confirmed", "email", emailConfirmed, true, store.ClassAOwnerConfirmed, store.ClassAOwnerConfirmed, false},
		{"email_outbox_only", "email", emailOutboxOnly, true, store.ClassAOutboundHistory, store.ClassAOutboundHistory, false},
		{"email_outbox_and_card", "email", emailOutboxAndCard, true, store.ClassAOutboundHistory, store.ClassAOutboundHistory, false},
		{"email_corpus_only", "email", emailCorpusOnly, true, store.ClassAOutboundHistory, store.ClassAOutboundHistory, false},
		{"email_card_only", "email", emailCardOnly, true, store.ClassAEmailInContacts, store.ClassAEmailInContacts, false},
		{"email_card_and_corpus_overlap", "email", emailCardAndCorpus, true, store.ClassAEmailInContacts, store.ClassAOutboundHistory, true},
		{"email_found_unconfirmed", "email", emailUnconfirmed, false, store.ClassANotConfirmed, store.ClassANotConfirmed, false},
		{"email_unknown", "email", emailUnknown, false, store.ClassAUnknown, store.ClassAUnknown, false},
		{"wa_jid_owner_confirmed", waid.KindJID, waConfirmed, true, store.ClassAOwnerConfirmed, store.ClassAOwnerConfirmed, false},
		{"wa_jid_outbox_only", waid.KindJID, waOutboxOnly, true, store.ClassAOutboundHistory, store.ClassAOutboundHistory, false},
		{"wa_lid_corpus_only", waid.KindLID, waCorpusOnly, true, store.ClassAOutboundHistory, store.ClassAOutboundHistory, false},
		{"wa_lid_found_unconfirmed", waid.KindLID, waUnconfirmed, false, store.ClassANotConfirmed, store.ClassANotConfirmed, false},
		{"wa_jid_unknown", waid.KindJID, waUnknown, false, store.ClassAUnknown, store.ClassAUnknown, false},
		{"unsupported_kind_phone", "phone", "+15550100101", false, store.ClassAUnsupported, store.ClassAUnsupported, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			newOK, newReason := mcp.ClassAEligibleIdentity(ctx, tc.kind, tc.value)
			oldOK, oldReason := oldOrderClassAEligible(ctx, mcp, tc.kind, tc.value)

			if newOK != tc.wantOK || oldOK != tc.wantOK {
				t.Fatalf("eligibility new=%v (%s) old=%v (%s), want %v", newOK, newReason, oldOK, oldReason, tc.wantOK)
			}
			if newOK != oldOK {
				t.Fatalf("eligibility mismatch: new=%v old=%v", newOK, oldOK)
			}
			if newReason != tc.wantNewReason {
				t.Fatalf("new reason = %q, want %q", newReason, tc.wantNewReason)
			}
			if oldReason != tc.wantOldReason {
				t.Fatalf("old reason = %q, want %q", oldReason, tc.wantOldReason)
			}
			if !tc.reasonDiffOkay && newReason != oldReason {
				t.Fatalf("unexpected reason diff: new=%q old=%q", newReason, oldReason)
			}
		})
	}

	// Cancelled context against the real Store must fail closed without returning eligible.
	t.Run("cancelled_context_fails_closed", func(t *testing.T) {
		cctx, cancel := context.WithCancel(ctx)
		cancel()
		if ok, reason := mcp.ClassAEligibleIdentity(cctx, "email", emailConfirmed); ok || reason != store.ClassALookupFailed {
			t.Fatalf("cancelled ctx: got (%v, %q), want (false, %q)", ok, reason, store.ClassALookupFailed)
		}
	})
}
