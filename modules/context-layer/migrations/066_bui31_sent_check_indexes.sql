-- BUI-31 (Security Reviewer 31-r0): partial indexes for sent_check and the r15 prior-contact
-- outbound scans.
-- Forward-only; 065 and earlier are not edited.
--
-- What this file does, in this migration's own transaction:
--   1. Adds a partial index on email_locations (raw_item_id) for current Sent
--      locations (role = 'sent' AND superseded_at IS NULL AND moved_at IS NULL
--      AND deleted_at IS NULL) so sent_check and corpusSentTo probe only live
--      Sent rows.
--   2. Adds a partial index on documents ((metadata ->> 'chat_jid'), occurred_at DESC)
--      for outgoing WhatsApp messages (source = 'whatsapp' AND metadata ->> 'from_me' = 'true')
--      so sent_check and corpusSentTo look up outgoing WhatsApp history directly.
--
-- NOT touched: no tables, no columns, no constraints, no triggers, no functions,
-- no outbox objects, no roles, and no existing indexes.
--
-- NEW GRANTS: none.

CREATE INDEX IF NOT EXISTS email_locations_sent_live_idx
    ON email_locations (raw_item_id)
    WHERE role = 'sent'
      AND superseded_at IS NULL
      AND moved_at IS NULL
      AND deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS documents_whatsapp_from_me_chat_occurred_idx
    ON documents ((metadata ->> 'chat_jid'), occurred_at DESC)
    WHERE source = 'whatsapp'
      AND metadata ->> 'from_me' = 'true';
