-- A source can finish a pull cleanly and still have left data behind (an IMAP
-- UID skipped as poison). degraded_detail records that and survives later
-- clean runs until the owner clears it (context ingest --reset-checkpoint).
-- Detail holds UIDs only, never message content.
-- Table-level grants from 002_roles.sql already cover the new column.
ALTER TABLE source_health ADD COLUMN IF NOT EXISTS degraded_detail text;
