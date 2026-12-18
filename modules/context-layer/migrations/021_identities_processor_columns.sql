-- MS-00a: the processor may not write identities.owner_confirmed_at.
--
-- 002_roles.sql gave context_processor table-wide INSERT and UPDATE on
-- identities, which would let it mark an identity as owner-confirmed (the
-- only thing class A trusts). Replace it with column grants that leave that
-- one column out. Idempotent on purpose: the role tests re-apply 002 and this
-- file together, and 002 would otherwise put the table-wide grant back.
-- (Column grants do not cover id/created_at, which have defaults.)
REVOKE INSERT, UPDATE ON identities FROM context_processor;
GRANT INSERT (person_id, kind, value, display, confidence, confirmed, source) ON identities TO context_processor;
GRANT UPDATE (person_id, display, confidence, confirmed, source) ON identities TO context_processor;
