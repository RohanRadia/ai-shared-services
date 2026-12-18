-- MS-00a 50-r2 R2-F5: the owner can revoke an owner confirmation
-- (people-unconfirm). The audit row records the action and a code only.
--
-- NEW GRANTS: none. context_owner already has UPDATE (confirmed,
-- owner_confirmed_at) on identities and INSERT on identity_audit (023).
-- Numbered 027 (025 and 026 are taken on another branch).

ALTER TABLE identity_audit DROP CONSTRAINT IF EXISTS identity_audit_action_check;
ALTER TABLE identity_audit ADD CONSTRAINT identity_audit_action_check
    CHECK (action IN ('unmerge', 'confirm', 'unconfirm'));
