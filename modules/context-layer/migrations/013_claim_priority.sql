-- c-13: the processor claims by priority band, not by landed_at alone.
--
-- A WhatsApp history backfill can be 187,000 rows. A FIFO drain made mail and
-- calendar wait days behind it. priority is set once, at land time, from
-- facts the connector already knows (store.Priority):
--
--   0  live            any source: new IDLE mail, a fresh DAV change, a live
--                      WhatsApp message
--   1  email           email and other sources' backlog / catch-up
--   2  dav             calendar and contacts initial or weekly full listing
--   3  whatsapp history  the pairing / history-sync blob
--
-- The claim orders by (priority, landed_at): lower first, oldest first inside
-- a band. Expand-only: the previous revision never reads the column, and its
-- INSERTs take the default. Table-level grants from 002_roles.sql cover it.

ALTER TABLE raw_items ADD COLUMN IF NOT EXISTS priority smallint NOT NULL DEFAULT 1
    CHECK (priority BETWEEN 0 AND 3);

-- Rows already waiting. A WhatsApp history sync HAS already run in production
-- (about 178,000 pending WhatsApp rows are history), and nothing in the payload
-- tells history from live. So every non-done WhatsApp row goes to band 3
-- (PriorityWhatsAppHistory): promoting the backlog to band 0 would put mail and
-- calendar behind it again, which is the problem this migration fixes. A few
-- live WhatsApp messages already pending may wait behind email and DAV; that is
-- accepted. New live messages are marked 0 by bridge.Land after deploy.
-- DAV rows are the DAV band; email keeps the default 1. Done rows are never
-- claimed again and stay as they are.
UPDATE raw_items SET priority = 3 WHERE source = 'whatsapp' AND process_status <> 'done';
UPDATE raw_items SET priority = 2 WHERE source IN ('calendar', 'contacts') AND process_status <> 'done';

CREATE INDEX IF NOT EXISTS raw_items_claim_prio_idx ON raw_items (priority, landed_at)
    WHERE process_status IN ('pending', 'failed', 'processing');
-- Superseded: same predicate, landed_at only. Two partial indexes would double
-- the write cost of every land on a db-f1-micro.
DROP INDEX IF EXISTS raw_items_claim_idx;
