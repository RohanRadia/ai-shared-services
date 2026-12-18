-- sync_now request table (Option C brief 04, ADR-0006 revised).
--
-- context_mcp may INSERT (source, requester) and SELECT. It cannot UPDATE or
-- DELETE. context_writer (the VM worker) claims and finishes rows through a
-- column-limited UPDATE. Rate limits live in a BEFORE INSERT trigger so they
-- hold across every MCP instance. WhatsApp is not a v1 source.

-- context_retention is created by a later brief. Create it here when missing
-- so the GRANT below is valid; the later brief's IF NOT EXISTS then skips it.
DO $$
BEGIN
  IF NOT EXISTS (SELECT 1 FROM pg_roles WHERE rolname = 'context_retention') THEN
    IF current_user = 'context' THEN
      CREATE ROLE context_retention LOGIN PASSWORD 'context_retention';
    ELSE
      CREATE ROLE context_retention LOGIN;
    END IF;
  END IF;
END $$;

GRANT CONNECT ON DATABASE context TO context_retention;
GRANT USAGE ON SCHEMA public TO context_retention;

CREATE TABLE sync_requests (
  id           bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
  source       text NOT NULL CHECK (source IN ('icloud_mail','icloud_calendar','icloud_contacts')),
  requester    text NOT NULL CHECK (requester ~ '^[a-z0-9_.:-]{1,64}$'),
  requested_at timestamptz NOT NULL DEFAULT now(),
  status       text NOT NULL DEFAULT 'pending' CHECK (status IN ('pending','running','done','failed')),
  started_at   timestamptz,
  finished_at  timestamptz,
  result_code  text CHECK (result_code IN ('ok','no_change','source_error','busy','unsupported','timeout')),
  items_new    integer CHECK (items_new BETWEEN 0 AND 100000)
);

CREATE UNIQUE INDEX sync_requests_one_open ON sync_requests (source) WHERE status IN ('pending','running');
CREATE INDEX sync_requests_requested_at ON sync_requests (requested_at);

GRANT SELECT ON sync_requests TO context_mcp;
GRANT INSERT (source, requester) ON sync_requests TO context_mcp;
GRANT SELECT ON sync_requests TO context_writer;
GRANT UPDATE (status, started_at, finished_at, result_code, items_new) ON sync_requests TO context_writer;
GRANT SELECT, DELETE ON sync_requests TO context_retention;

CREATE FUNCTION sync_requests_notify() RETURNS trigger LANGUAGE plpgsql AS
$$ BEGIN PERFORM pg_notify('sync_request', ''); RETURN NEW; END $$;

CREATE TRIGGER sync_requests_notify AFTER INSERT ON sync_requests
  FOR EACH ROW EXECUTE FUNCTION sync_requests_notify();

-- Database-side limits: 10 rows per requester per 10 minutes, 60 rows per
-- hour in total. The advisory lock serialises inserts so parallel callers
-- cannot all pass the count. It is transaction-scoped and released on commit.
CREATE FUNCTION sync_requests_rate_limit() RETURNS trigger LANGUAGE plpgsql AS
$$
BEGIN
  PERFORM pg_advisory_xact_lock(7143210);
  IF (SELECT count(*) FROM sync_requests
        WHERE requester = NEW.requester AND requested_at > now() - interval '10 minutes') >= 10
     OR (SELECT count(*) FROM sync_requests
        WHERE requested_at > now() - interval '1 hour') >= 60 THEN
    RAISE EXCEPTION 'rate_limited';
  END IF;
  RETURN NEW;
END
$$;

CREATE TRIGGER sync_requests_rate_limit BEFORE INSERT ON sync_requests
  FOR EACH ROW EXECUTE FUNCTION sync_requests_rate_limit();
