-- MS-00a (review 50-r1, SA-RPT-26 S1/F06): backfill runs.
--
-- people-backfill --apply needs a dry-run report from the last 24 hours whose
-- counts equal the apply's, or an explicit audited --i-reviewed-the-dry-run.
-- backfill_runs holds those reports: counts and reason codes only, no number,
-- JID, name or id of a person. Every merge an apply makes is tagged with the
-- run id (person_merges.backfill_run) so one command can split exactly that
-- run now that each sender commits in its own transaction.
--
-- NEW GRANTS
--   context_processor : SELECT, INSERT backfill_runs (the backfill runs as it).
--   context_owner     : SELECT backfill_runs.
--   context_migrator  : SELECT.
-- Nobody gets DELETE or UPDATE. person_merges keeps its existing grants; the
-- processor's table-wide INSERT already covers the new column.

ALTER TABLE person_merges ADD COLUMN backfill_run uuid;
CREATE INDEX person_merges_backfill_run_idx ON person_merges (backfill_run) WHERE backfill_run IS NOT NULL;

CREATE TABLE backfill_runs (
    id        uuid PRIMARY KEY DEFAULT gen_random_uuid(),
    at        timestamptz NOT NULL DEFAULT now(),
    kind      text NOT NULL CHECK (kind IN ('dry_run', 'apply', 'apply_unreviewed')),
    approver  text CHECK (approver IS NULL OR approver ~ '^[A-Za-z0-9 ._-]{1,64}$'),
    senders   integer NOT NULL,
    proposed  integer NOT NULL,
    recorded  integer NOT NULL,
    already   integer NOT NULL,
    no_phone  integer NOT NULL,
    refused   jsonb NOT NULL DEFAULT '{}'::jsonb CHECK (jsonb_typeof(refused) = 'object')
);
CREATE INDEX backfill_runs_at_idx ON backfill_runs (kind, at DESC);

GRANT SELECT ON backfill_runs TO context_migrator, context_owner;
GRANT SELECT, INSERT ON backfill_runs TO context_processor;
