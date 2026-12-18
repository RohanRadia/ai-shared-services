-- VL-02: notes-sync health and pending-queue helpers.
-- context_notes still has no table grant on source_health (same pattern as
-- record_llm_cap_hit in 015). It also still has no DELETE on notes_pending;
-- resolved queue rows are removed only through clear_notes_pending.

-- record_notes_health writes the single source_health row for 'notes'.
-- p_status is ok, error or degraded. p_message and p_degraded are truncated
-- and must not carry note text, tokens, or a third-party path (caller duty).
-- A NULL p_lag leaves lag_seconds unchanged; a non-NULL value overwrites it.
CREATE FUNCTION record_notes_health(p_status text, p_message text, p_lag bigint, p_degraded text) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
  IF p_status IS NULL OR p_status NOT IN ('ok', 'error', 'degraded') THEN
    RAISE EXCEPTION 'record_notes_health: status must be ok, error or degraded';
  END IF;
  INSERT INTO source_health (source, status, last_error, last_error_at, last_success_at, lag_seconds, degraded_detail, updated_at)
  VALUES (
    'notes',
    p_status,
    left(coalesce(p_message, ''), 200),
    CASE WHEN p_status = 'error' THEN now() ELSE NULL END,
    CASE WHEN p_status = 'ok' THEN now() ELSE NULL END,
    p_lag,
    left(coalesce(p_degraded, ''), 200),
    now()
  )
  ON CONFLICT (source) DO UPDATE SET
    status = EXCLUDED.status,
    last_error = CASE
      WHEN EXCLUDED.last_error = '' THEN source_health.last_error
      ELSE EXCLUDED.last_error
    END,
    last_error_at = CASE
      WHEN p_status = 'error' THEN now()
      ELSE source_health.last_error_at
    END,
    last_success_at = CASE
      WHEN p_status = 'ok' THEN now()
      ELSE source_health.last_success_at
    END,
    lag_seconds = COALESCE(EXCLUDED.lag_seconds, source_health.lag_seconds),
    degraded_detail = CASE
      WHEN p_degraded IS NULL THEN source_health.degraded_detail
      WHEN p_degraded = '' THEN NULL
      ELSE EXCLUDED.degraded_detail
    END,
    updated_at = now();
END
$$;
REVOKE ALL ON FUNCTION record_notes_health(text, text, bigint, text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION record_notes_health(text, text, bigint, text) TO context_notes;
ALTER FUNCTION record_notes_health(text, text, bigint, text) OWNER TO context_migrator;

-- context_migrator owns the definer function and only had SELECT on
-- notes_pending (015). Grant DELETE so the function can actually remove rows.
GRANT DELETE ON notes_pending TO context_migrator;

-- clear_notes_pending removes one failure-queue row after that path succeeds
-- or is purged. An empty path is refused so a bug cannot wipe the queue.
CREATE FUNCTION clear_notes_pending(p_path text) RETURNS void
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
BEGIN
  IF p_path IS NULL OR length(p_path) = 0 THEN
    RAISE EXCEPTION 'clear_notes_pending: path is required';
  END IF;
  DELETE FROM notes_pending WHERE path = p_path;
END
$$;
REVOKE ALL ON FUNCTION clear_notes_pending(text) FROM PUBLIC;
GRANT EXECUTE ON FUNCTION clear_notes_pending(text) TO context_notes;
ALTER FUNCTION clear_notes_pending(text) OWNER TO context_migrator;
