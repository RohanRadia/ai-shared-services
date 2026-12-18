-- MS-01 AC10: widen llm_spend.purpose for the later media work (MS-06/07).
-- Forward-only and expand-only: every value the old CHECK accepted is still
-- accepted. Nothing in the repo records a media_* spend yet (the Go ledger
-- still refuses purposes it does not know), so this only prepares the column.
ALTER TABLE llm_spend DROP CONSTRAINT IF EXISTS llm_spend_purpose_check;
ALTER TABLE llm_spend
  ADD CONSTRAINT llm_spend_purpose_check
  CHECK (purpose IN ('embed_doc', 'embed_query', 'judge', 'media_transcribe', 'media_describe'));
