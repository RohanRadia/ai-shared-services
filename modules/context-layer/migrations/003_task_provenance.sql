-- Provenance for task writes (SA-20261122-003).
-- created_by and client name the authenticated MCP client. Existing rows stay NULL.
-- New columns are nullable so a revision that has not been updated still inserts.

ALTER TABLE tasks ADD COLUMN created_by text;
ALTER TABLE task_events ADD COLUMN client text;

-- context_mcp (migrations/002_roles.sql, which may land before or after this
-- file) inserts and updates tasks. A table GRANT covers columns added later;
-- re-assert it when the role already exists. Skip when this file runs first.
DO $$
BEGIN
  IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_mcp') THEN
    GRANT SELECT, INSERT, UPDATE ON tasks TO context_mcp;
    GRANT SELECT, INSERT ON task_events TO context_mcp;
  END IF;
END $$;
