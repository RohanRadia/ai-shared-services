-- Brief 03: wake the worker's processor when a raw item becomes pending.
-- pg_notify is queued by the writing session and delivered only if that
-- transaction commits, so a rolled-back land never wakes anyone. The row is
-- the source of truth; the notify is a hint, and the worker also polls.
-- Expand-only: a previous revision ignores the trigger.
--
-- Fires on a new row, and on an update that puts a row back to pending (a
-- changed content_hash from Land). A no-op re-land updates nothing, so it
-- sends nothing. Claim/Fail/Finish never set pending, so they send nothing.

CREATE OR REPLACE FUNCTION notify_raw_item_landed() RETURNS trigger
LANGUAGE plpgsql AS $$
BEGIN
  PERFORM pg_notify('context_landed', NEW.source);
  RETURN NULL;
END;
$$;

DROP TRIGGER IF EXISTS raw_items_landed_notify_ins ON raw_items;
CREATE TRIGGER raw_items_landed_notify_ins
  AFTER INSERT ON raw_items
  FOR EACH ROW WHEN (NEW.process_status = 'pending')
  EXECUTE FUNCTION notify_raw_item_landed();

DROP TRIGGER IF EXISTS raw_items_landed_notify_upd ON raw_items;
CREATE TRIGGER raw_items_landed_notify_upd
  AFTER UPDATE OF process_status ON raw_items
  FOR EACH ROW WHEN (NEW.process_status = 'pending' AND OLD.process_status IS DISTINCT FROM 'pending')
  EXECUTE FUNCTION notify_raw_item_landed();

-- The writer fires the trigger through its INSERT/UPDATE on raw_items; the
-- processor listens (LISTEN needs no grant). Grant execute explicitly so a
-- later REVOKE ... FROM PUBLIC cannot break landing.
REVOKE ALL ON FUNCTION notify_raw_item_landed() FROM PUBLIC;
GRANT EXECUTE ON FUNCTION notify_raw_item_landed() TO context_migrator, context_writer, context_processor;
GRANT SELECT, INSERT, UPDATE ON raw_items TO context_writer;
GRANT SELECT, UPDATE ON raw_items TO context_processor;

-- SA-319: the writer and the processor never delete. Retention and purge run
-- as the retention role only. 002_roles.sql gave the processor DELETE on people
-- (to tidy a lost race on a new identity); linkIdentity now rolls back to a
-- savepoint instead, so the grant goes. Revoke rather than edit 002.
-- TRUNCATE is revoked with it so "no DELETE" cannot be dodged.
DO $$
DECLARE r text;
BEGIN
  FOREACH r IN ARRAY ARRAY['context_writer', 'context_processor'] LOOP
    IF EXISTS (SELECT 1 FROM pg_roles WHERE rolname = r) THEN
      EXECUTE format('REVOKE DELETE, TRUNCATE ON ALL TABLES IN SCHEMA public FROM %I', r);
    END IF;
  END LOOP;
END $$;

-- The processor reports its own backlog (delayed, stuck) in its source_health
-- row. It reads and writes health, nothing else new.
GRANT SELECT, INSERT, UPDATE ON source_health TO context_processor;
