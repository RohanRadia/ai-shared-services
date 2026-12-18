-- VL-05: reconcile run bookkeeping for the 24-hour run-rate guard (Security Reviewer
-- MC2) and observe notices (ADR-0012 amendment item 7).
--
-- NEW GRANTS (every one in this file)
--   context_mcp: SELECT on reconcile_runs (run summaries for the box tidy-up
--     runner and the Monday digest: ids, times, counts, status, reason; no
--     note text, ids or paths live in this table).
-- No other grant is added or widened. context_notes already holds SELECT,
-- INSERT, UPDATE on reconcile_runs (015).

ALTER TABLE reconcile_runs ADD COLUMN IF NOT EXISTS trigger text NOT NULL DEFAULT 'weekly'
  CHECK (trigger IN ('weekly', 'request'));
ALTER TABLE reconcile_runs ADD COLUMN IF NOT EXISTS reason text NOT NULL DEFAULT ''
  CHECK (length(reason) <= 64);

-- 'refused' records a trigger the 24-hour guard turned away. A refused row
-- never counts as a run for the guard itself.
ALTER TABLE reconcile_runs DROP CONSTRAINT IF EXISTS reconcile_runs_status_check;
ALTER TABLE reconcile_runs ADD CONSTRAINT reconcile_runs_status_check
  CHECK (status IN ('running', 'done', 'aborted', 'failed', 'refused'));

CREATE INDEX IF NOT EXISTS reconcile_runs_started_idx ON reconcile_runs (started_at);

GRANT SELECT ON reconcile_runs TO context_mcp;
