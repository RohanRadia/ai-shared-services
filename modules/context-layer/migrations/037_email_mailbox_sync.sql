-- MS-11c: reflect iCloud moves and deletes in the corpus (inert: the puller
-- only writes these columns when IMAP_MAILBOX_SYNC_ENABLED=true, default off).
-- Nothing here sends anything, creates a role or a secret, or runs by itself.
--
-- Retention position (the owner, 2026-11-30): mail still in iCloud is kept
-- indefinitely; a message iCloud deleted is marked deleted and kept two more
-- years, then hard-deleted with its derived data (context_retention, through
-- store.Purge, audited with a count-only change_log row).
--
-- email_locations gains two close markers, both written once by the writer:
--   moved_at    the message left this folder and is live in another one
--               (matched by Message-ID); the destination has its own row.
--   deleted_at  the message is gone from this folder and from every allowlisted
--               folder. The row is kept; nothing is deleted at detection time.
-- superseded_at keeps its MS-11 meaning (older UIDVALIDITY) and is never turned
-- into a delete. A live location has all three NULL.
--
-- documents.deleted_at mirrors the locations: set when a document has a deleted
-- location and no live one, cleared when a live location appears again. The
-- writer cannot UPDATE documents, so a trigger function does it. It runs as its
-- owner (the migrator, which owns the table), pins search_path, takes no
-- arguments from the caller and touches only documents.deleted_at of the row
-- whose location changed.

ALTER TABLE email_locations
    ADD COLUMN moved_at   timestamptz,
    ADD COLUMN deleted_at timestamptz;

CREATE INDEX email_locations_deleted_idx ON email_locations (deleted_at) WHERE deleted_at IS NOT NULL;

-- The writer may close a location (and only that); it cannot clear a marker
-- once the row is closed (the trigger below refuses).
GRANT UPDATE (moved_at, deleted_at) ON email_locations TO context_writer;
-- Purge reads the markers; the DELETE itself cascades from raw_items.
GRANT SELECT ON email_locations TO context_retention;

ALTER TABLE documents ADD COLUMN deleted_at timestamptz;
CREATE INDEX documents_deleted_idx ON documents (deleted_at) WHERE deleted_at IS NOT NULL;

CREATE FUNCTION email_location_guard() RETURNS trigger
LANGUAGE plpgsql SET search_path = pg_catalog, public AS $$
BEGIN
  -- A close marker is written once and never cleared or moved; a row is closed
  -- one way only.
  IF OLD.deleted_at IS NOT NULL AND NEW.deleted_at IS DISTINCT FROM OLD.deleted_at THEN
    RAISE EXCEPTION 'email location: deleted_at is write-once';
  END IF;
  IF OLD.moved_at IS NOT NULL AND NEW.moved_at IS DISTINCT FROM OLD.moved_at THEN
    RAISE EXCEPTION 'email location: moved_at is write-once';
  END IF;
  IF NEW.deleted_at IS NOT NULL AND NEW.moved_at IS NOT NULL THEN
    RAISE EXCEPTION 'email location: a row is moved or deleted, not both';
  END IF;
  RETURN NEW;
END
$$;
CREATE TRIGGER email_location_guard BEFORE UPDATE ON email_locations
    FOR EACH ROW EXECUTE FUNCTION email_location_guard();

CREATE FUNCTION email_location_sync_document() RETURNS trigger
LANGUAGE plpgsql SECURITY DEFINER SET search_path = pg_catalog, public AS $$
DECLARE
  v_live boolean;
  v_deleted timestamptz;
BEGIN
  SELECT EXISTS (SELECT 1 FROM email_locations
                  WHERE raw_item_id = NEW.raw_item_id
                    AND superseded_at IS NULL AND moved_at IS NULL AND deleted_at IS NULL)
    INTO v_live;
  IF v_live THEN
    UPDATE documents SET deleted_at = NULL
     WHERE raw_item_id = NEW.raw_item_id AND deleted_at IS NOT NULL;
  ELSE
    SELECT max(deleted_at) INTO v_deleted FROM email_locations
     WHERE raw_item_id = NEW.raw_item_id AND deleted_at IS NOT NULL;
    IF v_deleted IS NOT NULL THEN
      UPDATE documents SET deleted_at = v_deleted
       WHERE raw_item_id = NEW.raw_item_id AND deleted_at IS DISTINCT FROM v_deleted;
    END IF;
  END IF;
  RETURN NULL;
END
$$;
REVOKE ALL ON FUNCTION email_location_sync_document() FROM PUBLIC;
CREATE TRIGGER email_location_sync_document AFTER INSERT OR UPDATE OF moved_at, deleted_at, superseded_at ON email_locations
    FOR EACH ROW EXECUTE FUNCTION email_location_sync_document();
