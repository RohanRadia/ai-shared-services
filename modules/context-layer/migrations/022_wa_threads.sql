-- MS-00a (review 50-r1 M1): opaque WhatsApp thread tokens from a mapping table.
--
-- A 1:1 chat JID is <digits>@s.whatsapp.net, so any token derived from it (a
-- hash, even truncated) can be brute-forced back to the number. The token is
-- therefore random, and this table is the only link between it and the chat.
--
-- Roles: the processor INSERTs a row the first time it lands a document for a
-- chat: INSERT of both columns, and SELECT of chat_jid only (ON CONFLICT needs
-- to read the key; it can never read a token back). context_mcp reads
-- (SELECT only). context_retention SELECTs and DELETEs, so a purge removes the
-- mapping with the chat's last document. The writer has no grant at all.
--
-- Chats that already have documents get a token here, as the migration owner,
-- from gen_random_uuid() (122 random bits, not derived from the JID). That is
-- the least-privilege way to cover existing rows: no runtime role needs
-- write access to backfill, and the MCP role never writes.
CREATE TABLE IF NOT EXISTS wa_threads (
    chat_jid   text PRIMARY KEY,
    token      text NOT NULL UNIQUE CHECK (token ~ '^[0-9a-f]{32}$'),
    created_at timestamptz NOT NULL DEFAULT now()
);

INSERT INTO wa_threads (chat_jid, token)
SELECT t.thread_id, replace(gen_random_uuid()::text, '-', '')
FROM (SELECT DISTINCT thread_id FROM documents
      WHERE source = 'whatsapp' AND thread_id IS NOT NULL AND thread_id <> '') t
ON CONFLICT (chat_jid) DO NOTHING;

GRANT INSERT (chat_jid, token) ON wa_threads TO context_processor;
GRANT SELECT (chat_jid) ON wa_threads TO context_processor;
GRANT SELECT ON wa_threads TO context_mcp;
GRANT SELECT, DELETE ON wa_threads TO context_retention;
