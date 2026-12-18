package outboxfit

import (
	"fmt"
	"testing"
)

// r12PasskeyApprove seeds a passkey (evidence P) approval of d as the test superuser: a live
// credential, an approved P request and the approval row, then the item in 'approved' on the
// owner_passkey path. No function writes this while P is off; the claim must still be safe.
func (e *env) r12PasskeyApprove(t *testing.T, draftID string) {
	t.Helper()
	seq++
	var credID string
	if err := e.admin.Pool.QueryRow(ctx(t), `INSERT INTO outbox.passkey_credentials (credential_id, credential, label, enrolled_via)
		VALUES (decode(lpad(to_hex($1::int), 32, 'e'), 'hex'), '{"id":"test"}'::jsonb, 'test_key', gen_random_uuid()) RETURNING id::text`, seq).Scan(&credID); err != nil {
		t.Fatal(err)
	}
	nh, lh := fmt.Sprintf("%064x", seq), fmt.Sprintf("%063x9", seq)
	var reqID string
	if err := e.admin.Pool.QueryRow(ctx(t), `INSERT INTO outbox.approval_requests (draft_id, draft_digest, content_hash, nonce_hash, link_hash, method, requested_by, expires_at, state, decided_at)
		SELECT id, content_sha256, content_sha256, $2, $3, 'P', 'grokbot-drafter', now() + interval '10 minutes', 'approved', now()
		FROM outbox.items WHERE id = $1::uuid RETURNING id::text`, draftID, nh, lh).Scan(&reqID); err != nil {
		t.Fatal(err)
	}
	e.exec(t, `INSERT INTO outbox.approvals (request_id, draft_id, draft_digest, content_hash, nonce_hash, credential_ref, evidence_type, auth_method, approval_channel, sign_count, hold_until)
		SELECT r.id, r.draft_id, r.draft_digest, r.content_hash, r.nonce_hash, $2::uuid, 'P', 'webauthn', 'grok_app_link', 1, NULL
		FROM outbox.approval_requests r WHERE r.id = $1::uuid`, reqID, credID)
	e.replica(t, `UPDATE outbox.items SET state = 'approved', approved_by = 'owner_passkey', approval_path = 'owner_passkey', approved_at = now(), approved_expires_at = now() + interval '1 hour' WHERE id = '`+draftID+`'::uuid`)
}

// C1 (SA-RPT-128 F-1, migration 063): a passkey approval of a class B draft is cancelled
// class_a_only at claim and never handed to the dispatcher; so are E and G. A passkey approval
// of class A still claims.
func TestBUI28R12_PasskeyClassBCancelledAtClaim(t *testing.T) {
	for _, tc := range []struct{ class, kind string }{
		{"B", "email_new"}, {"E", "email_forward"}, {"G", "email_new"},
	} {
		t.Run(tc.class, func(t *testing.T) {
			e, _ := bui28Env(t)
			d := e.bui28Draft(t, tc.class, tc.kind, bui28Friend)
			e.r12PasskeyApprove(t, d.ID)
			c := e.bui28Claim(t)
			if c.Code != "class_a_only" || c.ID != "" {
				t.Fatalf("claim of passkey-approved class %s: %+v, want class_a_only", tc.class, c)
			}
			if n := e.count(t, `SELECT count(*) FROM outbox.items WHERE id = $1::uuid AND state = 'cancelled' AND result_code = 'class_a_only' AND sent_at IS NULL`, d.ID); n != 1 {
				t.Fatalf("passkey-approved class %s row not cancelled class_a_only", tc.class)
			}
			if n := e.count(t, `SELECT count(*) FROM outbox.approvals WHERE draft_id = $1::uuid AND consumed_at IS NOT NULL`, d.ID); n != 0 {
				t.Fatal("a cancelled passkey approval was consumed")
			}
		})
	}
}

func TestBUI28R12_PasskeyClassAStillClaims(t *testing.T) {
	e, _ := bui28Env(t)
	d := e.bui28Draft(t, "A", "email_new", bui28Friend)
	e.r12PasskeyApprove(t, d.ID)
	c := e.bui28Claim(t)
	if c.Code != "ok" || c.ID != d.ID || c.RiskClass != "A" {
		t.Fatalf("claim of passkey-approved class A: %+v, want ok", c)
	}
	if c.AuthMethod != "webauthn" {
		t.Fatalf("auth_method %q, want webauthn", c.AuthMethod)
	}
}
