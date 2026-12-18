package store_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/example-org/ai-context-layer/internal/embed"
	"github.com/example-org/ai-context-layer/internal/ingest"
	"github.com/example-org/ai-context-layer/internal/normalize"
	"github.com/example-org/ai-context-layer/internal/payload"
	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

// BUI-31 Security Reviewer flag test: once Sent is populated, the r15 prior-contact scan
// (corpusSentTo) finds Sent mail, so an address that is not a contact, not
// owner-confirmed and has no outbox history is NOT class A eligible before any
// Sent mail to it exists, and becomes eligible (reason outbound_history) after
// a Sent-located email to it within 90 days exists.
func TestBUI31_R15PriorContactFlagBecomesEligibleAfterSentMail(t *testing.T) {
	admin := testutil.Store(t)
	mcpRole := testutil.OpenRole(t, "context_mcp", 2)
	ctx := context.Background()

	const addr = "r15-flag-recipient@example.org"

	// 1. Before any Sent mail exists (and not a contact, not owner-confirmed, no outbox row):
	//    NOT class A eligible.
	eligible, reason := mcpRole.ClassAEligibleIdentity(ctx, "email", addr)
	if eligible {
		t.Fatalf("before Sent mail: eligible=true reason=%q, want false", reason)
	}
	if reason != store.ClassAUnknown {
		t.Fatalf("before Sent mail: reason=%q, want %q", reason, store.ClassAUnknown)
	}

	// 2. An INBOX-only email from that address still does NOT make it eligible.
	now := time.Now().UTC()
	landEmail := func(msgID, mailbox, role string, toAddr string, at time.Time, uid uint32) {
		t.Helper()
		em := payload.Email{
			Mailbox:     mailbox,
			UIDValidity: 1,
			UID:         uid,
			MessageID:   "<" + msgID + ">",
			From:        []payload.Address{{Email: "owner@owner.example.com"}},
			To:          []payload.Address{{Email: toAddr}},
			Subject:     "Hello",
			Date:        at,
			Body:        "Hi there",
		}
		raw, err := json.Marshal(em)
		if err != nil {
			t.Fatal(err)
		}
		hash, err := em.ContentHash()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Land(ctx, "email", em.SourceID(), raw, hash, at); err != nil {
			t.Fatal(err)
		}
		if err := admin.RecordEmailLocation(ctx, em.SourceID(), mailbox, role, 1, uid); err != nil {
			t.Fatal(err)
		}
		proc := &ingest.Processor{
			Store:       admin,
			Embedder:    embed.Hash{},
			Normalizers: map[string]ingest.Normalizer{"email": normalize.Email{Owner: normalize.Owner{Emails: map[string]bool{"owner@owner.example.com": true}}}},
		}
		if _, err := proc.Once(ctx); err != nil {
			t.Fatal(err)
		}
	}

	landEmail("r15-inbox-1@mail.example.invalid", "INBOX", "inbox", addr, now.Add(-2*time.Hour), 10)
	if eligible, reason := mcpRole.ClassAEligibleIdentity(ctx, "email", addr); eligible {
		t.Fatalf("after INBOX-only mail: eligible=true reason=%q, want false", reason)
	}

	// 3. After a Sent-located email to addr within 90 days exists: eligible with outbound_history.
	landEmail("r15-sent-1@mail.example.invalid", "Envoyes-Custom", "sent", addr, now.Add(-1*time.Hour), 20)
	eligible, reason = mcpRole.ClassAEligibleIdentity(ctx, "email", addr)
	if !eligible || reason != store.ClassAOutboundHistory {
		t.Fatalf("after Sent mail within 90 days: eligible=%v reason=%q, want (true, %q)", eligible, reason, store.ClassAOutboundHistory)
	}
}
