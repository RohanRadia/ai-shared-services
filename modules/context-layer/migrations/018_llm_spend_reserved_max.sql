-- VL-04: per-row upper bound on reserved_usd. A single reservation cannot
-- exceed the coded £10 monthly hard cap converted at £1 = US$1.30958
-- (13.09580). The Go ledger enforces the same limit before INSERT.

ALTER TABLE llm_spend
  DROP CONSTRAINT IF EXISTS llm_spend_reserved_usd_max;

ALTER TABLE llm_spend
  ADD CONSTRAINT llm_spend_reserved_usd_max
  CHECK (reserved_usd <= 13.09580);
