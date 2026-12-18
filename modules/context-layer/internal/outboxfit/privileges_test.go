package outboxfit

import (
	"regexp"
	"sort"
	"testing"
)

// dynamicSQL matches EXECUTE (dynamic SQL) or format() in a function body.
var dynamicSQL = regexp.MustCompile(`(?i)\bexecute\b|\bformat\s*\(`)

var loginRoles = []string{"context_writer", "context_processor", "context_notes", "context_retention", "context_owner", "context_mcp", "context_dispatcher", "context_approval", "context_migrator", "context_r_gate", "context_ops"}

// AC1 / FF-MS-04: every existing and new login role, every table in both
// schemas: no table privilege of any kind, no raw_mime access.
func TestAC1_FFMS04_NoLoginRoleHasAnyTablePrivilege(t *testing.T) {
	e := setup(t)
	rows, err := e.admin.Pool.Query(ctx(t), `
		SELECT n.nspname || '.' || c.relname FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname IN ('outbox', 'send_audit') AND c.relkind IN ('r', 'p', 'v', 'm', 'S')`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		tables = append(tables, s)
	}
	rows.Close()
	for _, want := range []string{"outbox.items", "outbox.control", "outbox.limits", "outbox.transitions", "outbox.approver_names", "send_audit.events", "send_audit.chain_base", "send_audit.tip_anchor", "outbox.selfchat_evidence", "outbox.result_codes", "outbox.approvals", "outbox.approval_requests", "outbox.passkey_credentials", "outbox.enrolment_tokens", "outbox.send_notices", "outbox.approval_method_gates", "outbox.notice_selftest"} {
		found := false
		for _, tb := range tables {
			if tb == want {
				found = true
			}
		}
		if !found {
			t.Fatalf("table %s missing; the check would be vacuous (have %v)", want, tables)
		}
	}
	for _, role := range loginRoles {
		for _, tb := range tables {
			for _, priv := range []string{"SELECT", "INSERT", "UPDATE", "DELETE", "TRUNCATE", "REFERENCES", "TRIGGER"} {
				var has bool
				if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_table_privilege($1, $2, $3)`, role, tb, priv).Scan(&has); err != nil {
					t.Fatal(err)
				}
				if has {
					t.Errorf("%s has %s on %s", role, priv, tb)
				}
			}
		}
		for _, col := range []string{"raw_mime", "payload", "target"} {
			var has bool
			if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_column_privilege($1, 'outbox.items', $2, 'SELECT,INSERT,UPDATE')`, role, col).Scan(&has); err != nil {
				t.Fatal(err)
			}
			if has {
				t.Errorf("%s has a column privilege on outbox.items (%s)", role, col)
			}
		}
	}
	// context_mcp in particular: direct reads and writes are denied for real.
	for _, q := range []string{
		`SELECT raw_mime FROM outbox.items`, `SELECT * FROM outbox.items`, `UPDATE outbox.items SET state = 'approved'`,
		`SELECT * FROM send_audit.events`, `DELETE FROM send_audit.events`, `UPDATE outbox.control SET enabled = true`,
	} {
		if _, err := e.mcp.Pool.Exec(ctx(t), q); err == nil {
			t.Errorf("context_mcp ran %q", q)
		}
		if _, err := e.dispatcher.Pool.Exec(ctx(t), q); err == nil {
			t.Errorf("context_dispatcher ran %q", q)
		}
	}
}

// AC1 / C-07: no login role has EXECUTE on audit_append (or any owner-only
// helper), and neither does PUBLIC. No login role has USAGE on send_audit.
func TestAC1_NoLoginRoleCanExecuteAuditAppend(t *testing.T) {
	e := setup(t)
	owner := []string{"send_audit.audit_append", "send_audit.audit_verify", "send_audit.audit_purge", "send_audit.row_digest",
		"send_audit.events_chain", "send_audit.events_guard", "outbox._move", "outbox._approve", "outbox._cancel",
		"outbox._count_error", "outbox._window_retry", "outbox.content_digest"}
	rows, err := e.admin.Pool.Query(ctx(t), `
		SELECT p.oid::regprocedure::text FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname IN ('send_audit', 'outbox') AND (n.nspname = 'send_audit' OR p.proname LIKE '\_%' OR p.proname = 'content_digest')`)
	if err != nil {
		t.Fatal(err)
	}
	var sigs []string
	for rows.Next() {
		var s string
		_ = rows.Scan(&s)
		sigs = append(sigs, s)
	}
	rows.Close()
	if len(sigs) < len(owner)-1 {
		t.Fatalf("expected owner-only functions, found %v", sigs)
	}
	var logins []string
	lr, err := e.admin.Pool.Query(ctx(t), `SELECT rolname FROM pg_roles WHERE rolcanlogin AND NOT rolsuper`)
	if err != nil {
		t.Fatal(err)
	}
	for lr.Next() {
		var s string
		_ = lr.Scan(&s)
		logins = append(logins, s)
	}
	lr.Close()
	for _, want := range loginRoles {
		found := false
		for _, l := range logins {
			found = found || l == want
		}
		if !found {
			t.Fatalf("login role %s not enumerated (%v)", want, logins)
		}
	}
	for _, sig := range sigs {
		for _, role := range logins {
			var has bool
			if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, sig).Scan(&has); err != nil {
				t.Fatal(err)
			}
			if has {
				t.Errorf("login role %s can EXECUTE %s", role, sig)
			}
		}
		var public int
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT count(*) FROM pg_proc p, aclexplode(COALESCE(p.proacl, acldefault('f', p.proowner))) a WHERE p.oid = $1::regprocedure AND a.grantee = 0`, sig).Scan(&public); err != nil {
			t.Fatal(err)
		}
		if public != 0 {
			t.Errorf("PUBLIC can EXECUTE %s", sig)
		}
	}
	for _, role := range logins {
		var usage bool
		if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_schema_privilege($1, 'send_audit', 'USAGE')`, role).Scan(&usage); err != nil {
			t.Fatal(err)
		}
		if usage {
			t.Errorf("%s has USAGE on schema send_audit", role)
		}
	}
	// A real attempt, not just the catalog.
	if _, err := e.dispatcher.Pool.Exec(ctx(t), `SELECT send_audit.audit_append(NULL, 'dispatcher', 'dispatcher', 'approved', NULL, NULL, NULL, NULL, NULL)`); err == nil {
		t.Fatal("dispatcher forged an approved audit event")
	}
	if _, err := e.mcp.Pool.Exec(ctx(t), `SELECT send_audit.audit_append(NULL, 'x', 'client', 'approved', NULL, NULL, NULL, NULL, NULL)`); err == nil {
		t.Fatal("mcp called audit_append")
	}
}

// AC5 / FF-MS-16: the SECURITY DEFINER inventory. Every function in both
// schemas is owned by the NOLOGIN owner, pins search_path with pg_temp last,
// has no PUBLIC execute and contains no dynamic SQL; the full grant matrix is
// golden, so any new function or grant fails here until reviewed.
func TestAC5_FFMS16_SecurityDefinerInventory(t *testing.T) {
	e := setup(t)
	var login, super bool
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT rolcanlogin, rolsuper FROM pg_roles WHERE rolname = 'context_outbox_owner'`).Scan(&login, &super); err != nil {
		t.Fatal(err)
	}
	if login || super {
		t.Fatalf("owner role must be NOLOGIN and not superuser (login=%v super=%v)", login, super)
	}
	rows, err := e.admin.Pool.Query(ctx(t), `
		SELECT n.nspname, p.proname, pg_get_function_identity_arguments(p.oid), p.prosecdef,
		       pg_get_userbyid(p.proowner), COALESCE(p.proconfig, '{}'), p.prosrc,
		       COALESCE((SELECT string_agg(r.rolname, ',' ORDER BY r.rolname)
		                 FROM aclexplode(COALESCE(p.proacl, acldefault('f', p.proowner))) a
		                 JOIN pg_roles r ON r.oid = a.grantee
		                 WHERE a.privilege_type = 'EXECUTE' AND r.rolname <> 'context_outbox_owner'), '')
		FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
		WHERE n.nspname IN ('outbox', 'send_audit') ORDER BY 1, 2, 3`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	definers := 0
	for rows.Next() {
		var schema, name, args, ownerName, src, grants string
		var secdef bool
		var cfg []string
		if err := rows.Scan(&schema, &name, &args, &secdef, &ownerName, &cfg, &src, &grants); err != nil {
			t.Fatal(err)
		}
		fq := schema + "." + name
		if ownerName != "context_outbox_owner" {
			t.Errorf("%s owned by %s", fq, ownerName)
		}
		want := "search_path=pg_catalog, " + schema + ", pg_temp"
		pinned := false
		for _, c := range cfg {
			pinned = pinned || c == want
		}
		if !pinned {
			t.Errorf("%s: search_path not pinned to %q (config %v)", fq, want, cfg)
		}
		if dynamicSQL.MatchString(src) {
			t.Errorf("%s contains dynamic SQL", fq)
		}
		if secdef {
			definers++
		}
		got[fq+"("+args+")"] = grants
		t.Logf("inventory: %-62s definer=%-5v grants=[%s]", fq+"("+args+")", secdef, grants)
	}
	if definers < 25 {
		t.Fatalf("only %d SECURITY DEFINER functions found; the inventory looks vacuous", definers)
	}
	// Golden grant matrix: every public entry point and who may run it. Anything
	// not listed here must have no grantee at all.
	golden := map[string]string{
		"outbox.outbox_claim(p_channel text, p_provider_id text, p_lease_seconds integer)": "context_dispatcher",
		// 065 (BUI-29): row-locked pre-send re-check, dispatcher only.
		"outbox.outbox_dispatch_check(p_draft_id uuid)": "context_dispatcher",
		// 046 (Round 84 / t422u): the test window.
		"outbox.outbox_test_window_enforced()":                                                          "context_dispatcher",
		"outbox.outbox_test_allowlist_has(p_kind text, p_value text)":                                   "context_dispatcher",
		"outbox.outbox_test_allowlist_add(p_kind text, p_value text, p_actor text, p_verified_by text)": "context_migrator,context_owner",
		"outbox.outbox_class_a_gate_open_allowlist(p_actor text, p_verified_by text)":                   "context_migrator,context_owner",
		// 047 (Round 86 / t422u): the test-window channel enable (email and whatsapp only).
		"outbox.outbox_control_enable_allowlist(p_actor text, p_verified_by text)": "context_migrator,context_owner",
		// 048 (Round 88 / t422u): pre-approve the three hash-bound test-window slots.
		"outbox.outbox_t422u_slot_preapprove(p_actor text, p_verified_by text)": "context_migrator,context_owner",
		"outbox.outbox_t422u_slot_rearm(p_actor text, p_verified_by text)":      "context_migrator,context_owner",
		// 052 (Round 101 / t422u): the one-time retry of the two failed test emails.
		"outbox.outbox_t422u_email_retry(p_actor text, p_verified_by text)": "context_migrator,context_owner",
		// 053 (Round 102 / t422u): the second, single-use retry of the two test emails.
		"outbox.outbox_t422u_email_retry2(p_actor text, p_verified_by text)": "context_migrator,context_owner",
		// 054 (Round 105 / t422u): arm ONE more test email (slot 3 replaced, email only).
		"outbox.outbox_t422u_email_test3(p_actor text, p_verified_by text)": "context_migrator,context_owner",
		"outbox.outbox_store_raw_mime(p_id uuid, p_raw_mime bytea)":         "context_dispatcher",
		"outbox.outbox_mark_sent(p_id uuid, p_provider_chat_jid text)":      "context_dispatcher",
		"outbox.outbox_mark_unknown(p_id uuid, p_code text)":                "context_dispatcher",
		"outbox.outbox_mark_failed(p_id uuid, p_code text)":                 "context_dispatcher",
		// 055 (Round 106 / MS-08c): the single-use attachment + inline live test hook.
		"outbox.outbox_ms08c_test(p_actor text, p_verified_by text, p_parts jsonb)":       "context_migrator,context_owner",
		"outbox.outbox_ms08c_cloud_test(p_actor text, p_verified_by text, p_parts jsonb)": "context_migrator,context_owner",
		"outbox.outbox_approve_selfchat(p_draft_id uuid, p_content_sha256 text, p_decision text, p_hash_prefix text, p_from_me boolean, p_in_self_chat boolean, p_sender_device integer, p_bridge_device integer, p_quoted_preview_id text, p_evidence_raw_item_id uuid, p_message_at timestamp with time zone)": "", // 046: revoked; the function is kept, nobody may run it
		"outbox.outbox_reject_selfchat(p_draft_id uuid, p_content_sha256 text, p_decision text, p_hash_prefix text, p_from_me boolean, p_in_self_chat boolean, p_sender_device integer, p_bridge_device integer, p_quoted_preview_id text, p_evidence_raw_item_id uuid, p_message_at timestamp with time zone)":  "", // 046: revoked; the function is kept, nobody may run it
		"outbox.outbox_send_caps_check(p_channel text, p_kind text)":                                     "context_dispatcher",
		"outbox.outbox_expire_due()":                                                                     "context_dispatcher",
		"outbox.outbox_reap_stale()":                                                                     "context_dispatcher",
		"outbox.outbox_resolve_unknown(p_id uuid, p_outcome text, p_method text, p_actor text)":          "context_dispatcher,context_owner",
		"outbox.outbox_link_raw(p_provider_id text, p_raw_item_id uuid, p_chat_jid text, p_method text)": "context_dispatcher,context_writer",
		"outbox.outbox_provider_lookup(p_provider_id text)":                                              "context_dispatcher,context_processor,context_writer",
		"outbox.outbox_control_enabled(p_channel text)":                                                  "context_dispatcher",
		"outbox.outbox_control_get(p_channel text)":                                                      "context_dispatcher,context_mcp,context_owner,context_retention",
		"outbox.outbox_control_trip(p_channel text, p_code text)":                                        "context_dispatcher,context_mcp,context_retention",
		"outbox.outbox_create_draft(p_client text, p_idempotency_key text, p_channel text, p_kind text, p_risk_class text, p_target jsonb, p_payload jsonb, p_ref_document_id uuid)": "context_mcp",
		"outbox.outbox_approve_token(p_draft_id uuid, p_content_sha256 text, p_actor text)":                                                                                          "", // 058 (BUI-28 M3): revoked; the function is kept, nobody may run it
		// 060/064/068 (BUI-28 r6/r13, BUI-34): in-chat owner-words approval (actor primary-bot-drafter only).
		"outbox.outbox_approve_owner_words(p_draft_id uuid, p_content_sha256 text, p_actor text, p_verified_by jsonb, p_words_at text)":             "context_mcp",
		"outbox.outbox_approve_owner_words_batch(p_draft_ids uuid[], p_content_sha256s text[], p_actor text, p_verified_by jsonb, p_words_at text)": "context_mcp",
		// 061 (BUI-28 r11, SA-RPT-127 D5): the draft's warning codes, written once by the creator.
		"outbox.outbox_set_draft_warnings(p_draft_id uuid, p_client text, p_warnings text)": "context_mcp",
		// 062 (BUI-28 r11b, Security Reviewer ruling b): read back the caller's own draft warnings (owner_self).
		"outbox.outbox_draft_warnings_get(p_draft_id uuid, p_client text)":           "context_mcp",
		"outbox.outbox_cancel(p_draft_id uuid, p_actor text)":                        "context_mcp",
		"outbox.outbox_reject(p_draft_id uuid, p_actor text, p_reason text)":         "context_mcp",
		"outbox.outbox_get(p_draft_id uuid, p_client text)":                          "context_mcp",
		"outbox.outbox_list(p_client text, p_state text, p_limit integer)":           "context_mcp",
		"outbox.outbox_get_for_approval(p_draft_id uuid, p_actor text)":              "context_mcp",
		"outbox.outbox_audit_list(p_after_id bigint, p_limit integer)":               "context_mcp",
		"outbox.outbox_control_disable(p_channel text, p_actor text, p_reason text)": "context_mcp,context_owner,context_retention",
		"outbox.outbox_control_enable(p_channel text, p_actor text, p_reason text)":  "context_owner",
		"outbox.outbox_audit_verify(p_expected_id bigint, p_expected_hash text)":     "context_owner,context_retention",
		"outbox.outbox_audit_purge()":                                                "context_retention",
		"outbox.outbox_purge_bodies(p_days integer)":                                 "context_retention",
		"outbox.outbox_tip_get()":                                                    "context_retention",
		"outbox.outbox_tip_record()":                                                 "context_retention",
		"outbox.outbox_link_document(p_provider_id text, p_document_id uuid)":        "context_processor",
		// MS-02 (migration 028): the class A gate and the outbound-history lookup.
		"outbox.outbox_class_a_gate_get()":                                            "context_mcp,context_owner,context_retention",
		"outbox.outbox_class_a_gate_set(p_open boolean, p_actor text, p_reason text)": "context_owner,context_retention",
		"outbox.outbox_sent_to(p_channel text, p_handle text, p_days integer)":        "context_approval,context_mcp,context_processor",
		// MS-02 (migration 029): class A routes (codes only) and a SQL draft filter.
		"outbox.outbox_set_class_a_routes(p_draft_id uuid, p_client text, p_routes text)":     "context_mcp",
		"outbox.outbox_class_a_routes_get(p_draft_id uuid, p_actor text)":                     "context_mcp",
		"outbox.outbox_audit_list_draft(p_draft_id uuid, p_after_id bigint, p_limit integer)": "context_mcp",
		// MS-03 (migration 030): the mail dispatcher's reconcile list and the
		// de-duplication contingency joins.
		"outbox.outbox_email_reconcile_list(p_limit integer)":                                                                                                      "context_dispatcher",
		"outbox.outbox_link_raw_by_ref(p_draft_id uuid, p_raw_item_id uuid, p_from text, p_method text)":                                                           "context_writer",
		"outbox.outbox_link_raw_heuristic(p_raw_item_id uuid, p_from text, p_recipients text[], p_subject text, p_body_sha text, p_date timestamp with time zone)": "context_writer",
		"outbox.outbox_link_document_by_raw(p_raw_item_id uuid, p_document_id uuid)":                                                                               "context_processor",
		// AC13: claim-time class A refusal (the row was just claimed, nothing sent).
		"outbox.outbox_claim_refuse_class_a(p_id uuid)": "context_dispatcher",
		// MS-04 (migration 031): the WhatsApp reconcile list and the identical-body
		// refusal, both the dispatcher's alone.
		"outbox.outbox_wa_reconcile_list(p_limit integer)": "context_dispatcher",
		"outbox.outbox_wa_refuse_duplicate(p_id uuid)":     "context_dispatcher",
		// MS-05 (migration 032): owner approval over the self-chat. The dispatcher's
		// preview and acknowledgement functions, and the retention job's read of the
		// evidence list. outbox._is_self and outbox._user_part are owner-only helpers.
		"outbox.outbox_record_self(p_user_part text)":                                                           "context_dispatcher",
		"outbox.outbox_preview_pending(p_limit integer)":                                                        "context_dispatcher",
		"outbox.outbox_preview_create(p_draft_id uuid, p_provider_id text, p_shown_hash text, p_chat_jid text)": "context_dispatcher",
		"outbox.outbox_ack_create(p_draft_id uuid, p_provider_id text, p_chat_jid text)":                        "context_dispatcher",
		"outbox.outbox_preview_cancel(p_id uuid)":                                                               "context_dispatcher",
		"outbox.outbox_preview_lookup(p_provider_id text)":                                                      "context_dispatcher",
		"outbox.outbox_selfchat_evidence_list(p_limit integer)":                                                 "context_retention",
		// MS-10 (migration 036): owner approval in the Grok Bot app (Option P, Option R inert).
		// The approval service alone can approve (passkey or, inert, card tap) or complete an
		// enrolment; context_mcp may only ask (a request is never an approval); the owner mints
		// enrolment tokens, revokes credentials and (never in this release) moves the R gate;
		// retention reads the orphan and notice counts; the approval service (the notice mailer, 038) reads and marks the notice queue.
		// context_approval holds no EXECUTE on create_draft, claim or any send function (AC19).
		"outbox.outbox_approve_passkey(p_request_id uuid, p_nonce_hash text, p_content_hash text, p_credential_id bytea, p_sign_count bigint)": "context_approval",
		"outbox.outbox_approve_card_tap(p_request_id uuid, p_nonce_hash text, p_content_hash text)":                                            "context_approval",
		"outbox.outbox_approval_request_get(p_link_hash text)":                                                                                 "context_approval",
		"outbox.outbox_approval_fail(p_request_id uuid, p_code text)":                                                                          "context_approval",
		"outbox.outbox_passkey_active()": "context_approval",
		"outbox.outbox_passkey_enrol_begin(p_token_hash text, p_code_hash text, p_session jsonb)":                                                                              "context_approval",
		"outbox.outbox_passkey_enrol_session(p_token_hash text)":                                                                                                               "context_approval",
		"outbox.outbox_passkey_enrol_finish(p_token_hash text, p_credential_id bytea, p_credential jsonb, p_sign_count bigint, p_label text)":                                  "context_approval",
		"outbox.outbox_passkey_enrol_assert_begin(p_token_hash text, p_code_hash text, p_nonce bytea)":                                                                         "context_approval",
		"outbox.outbox_passkey_enrol_assert_session(p_token_hash text)":                                                                                                        "context_approval",
		"outbox.outbox_passkey_enrol_assert_finish(p_token_hash text, p_credential_id bytea, p_sign_count bigint)":                                                             "context_approval",
		"outbox.outbox_approval_request_create(p_draft_id uuid, p_actor text, p_content_hash text, p_nonce_hash text, p_link_hash text, p_method text, p_ttl_seconds integer)": "context_mcp",
		"outbox.outbox_approval_status(p_draft_id uuid)":                                                                                                                       "context_approval,context_dispatcher,context_mcp",
		"outbox.outbox_passkey_enrol_token_create(p_token_hash text, p_code_hash text, p_actor text, p_max_uses integer, p_ttl_seconds integer)":                               "context_owner",
		"outbox.outbox_passkey_list()":                                         "context_owner",
		"outbox.outbox_passkey_revoke(p_id uuid, p_actor text, p_reason text)": "context_owner",
		// ADR-0016 (migration 041): context_r_gate gets the R gate functions and nothing else.
		"outbox.outbox_r_gate_get()": "context_owner,context_r_gate,context_retention",
		"outbox.outbox_r_gate_set(p_open boolean, p_verified_by text, p_actor text)": "context_owner,context_r_gate,context_retention",
		"outbox.outbox_approval_orphans()":                                           "context_retention",
		"outbox.outbox_notice_backlog()":                                             "context_retention",
		"outbox.outbox_notice_pending(p_limit integer)":                              "context_approval",
		// 059 (BUI-28 M4): the notice policy, read-only, for approval-serve's start-up mismatch log.
		"outbox.outbox_notice_policy_get()": "context_approval",
		// Round 76 (migration 044): an SMTP 250 is recorded unconfirmed. mark_sent is
		// executable by no login role (absent here = no grantee).
		"outbox.outbox_notice_mark_unconfirmed(p_id uuid)": "context_approval",
		// MS-11c delta (migration 039): the purge's outbox-reference guard.
		"outbox.outbox_raw_items_referenced(p_ids uuid[])": "context_retention",
		// Round 94 (migration 050): SELECT-only test-window slot item state.
		"outbox.outbox_item_state()": "context_retention",
		// ADR-0016 (migration 041): the one-shot notice self-test ledger, context_ops only.
		"outbox.outbox_notice_selftest_begin(p_actor text)":                              "context_ops",
		"outbox.outbox_notice_selftest_finish(p_actor text, p_result text, p_code text)": "context_ops",
		// Round 72 (migration 042): the one privileged self-test retry; never context_ops.
		"outbox.outbox_notice_selftest_allow_one_retry(p_actor text, p_verified_by text)": "context_migrator,context_owner",
	}
	var keys []string
	for k := range got {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		want := golden[k]
		if got[k] != want {
			t.Errorf("grants on %s: got [%s], want [%s]", k, got[k], want)
		}
	}
	for k := range golden {
		if _, ok := got[k]; !ok {
			t.Errorf("golden function %s does not exist", k)
		}
	}
	// Every table and schema is owned by the owner role too.
	var bad int
	if err := e.admin.Pool.QueryRow(ctx(t), `
		SELECT count(*) FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname IN ('outbox', 'send_audit') AND c.relkind IN ('r', 'S', 'i') AND pg_get_userbyid(c.relowner) <> 'context_outbox_owner'`).Scan(&bad); err != nil {
		t.Fatal(err)
	}
	if bad != 0 {
		t.Fatalf("%d relations are not owned by context_outbox_owner", bad)
	}
	if err := e.admin.Pool.QueryRow(ctx(t), `SELECT count(*) FROM pg_namespace WHERE nspname IN ('outbox', 'send_audit') AND pg_get_userbyid(nspowner) <> 'context_outbox_owner'`).Scan(&bad); err != nil {
		t.Fatal(err)
	}
	if bad != 0 {
		t.Fatal("a schema is not owned by context_outbox_owner")
	}
}

// AC6: approve_selfchat is executable by no login role since 046 (it was the dispatcher's), and
// approve_token by no login role since 058 (BUI-28 M3; it was context_mcp's). SA-RPT-118 s5.3 R3
// (b): nothing re-grants the self-chat functions.
func TestAC6_ApproveFunctionsAreSplitByCaller(t *testing.T) {
	e := setup(t)
	check := func(sig string, only string) {
		for _, role := range loginRoles {
			var has bool
			if err := e.admin.Pool.QueryRow(ctx(t), `SELECT has_function_privilege($1, $2, 'EXECUTE')`, role, sig).Scan(&has); err != nil {
				t.Fatal(err)
			}
			if has != (role == only) {
				t.Errorf("%s EXECUTE on %s = %v, want %v", role, sig, has, role == only)
			}
		}
	}
	// Migration 046 (Round 84): self-chat approval is unreachable in SQL; no login role may run it.
	check("outbox.outbox_approve_selfchat(uuid, text, text, text, boolean, boolean, integer, integer, text, uuid, timestamptz)", "")
	check("outbox.outbox_reject_selfchat(uuid, text, text, text, boolean, boolean, integer, integer, text, uuid, timestamptz)", "")
	check("outbox.outbox_approve_token(uuid, text, text)", "")
	check("outbox.outbox_control_enable(text, text, text)", "context_owner")
	d := e.draft(t, "grokbot-drafter", "email", "email_reply", "A")
	if _, err := e.mcp.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_approve_selfchat($1::uuid, $2, 'YES', $3, true, true, 0, 12, 'x', gen_random_uuid(), now())`, d.ID, d.ContentSHA256, d.ContentSHA256[:4]); err == nil {
		t.Fatal("context_mcp ran outbox_approve_selfchat")
	}
	if _, err := e.dispatcher.Pool.Exec(ctx(t), `SELECT * FROM outbox.outbox_approve_token($1::uuid, $2, 'owner-approver')`, d.ID, d.ContentSHA256); err == nil {
		t.Fatal("dispatcher ran outbox_approve_token")
	}
	if e.state(t, d.ID) != "draft" {
		t.Fatal("draft moved")
	}
}
