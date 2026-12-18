# ADR-0014: Capture WhatsApp Media to a Private London Bucket and Enrich With Regional Gemini Under the Spend Ledger

Status: proposed (not accepted; not to be filed or built until Counsel's DPIA addendum, C-11). **Nothing in this ADR is built.** No bucket, lifecycle rule, media table, enrichment or generative call exists in the repository. MS-06 and MS-07 are not started.
Date: 2026-11-28 (revised v2, same day, after SA-RPT-23; retention decided by the owner at 15:24 Europe/London, 28 Nov 2026, D5 and D6)
Context and problem: incoming WhatsApp voice notes, images and files are discarded after a placeholder is landed. the owner wants a transcript with a non-speech check, and a stored original with a short description, under a spend cap, in GCP, in region.

Decision drivers: privacy and UK GDPR (Counsel decides); cost inside the existing LLM cap and a media sub-cap; `europe-west2` only; no image decode on the `e2-micro`; proportionality for one owner.

Considered options:
- A. Store originals in a private GCS bucket in `europe-west2` with lifecycle rules; transcribe and describe with Gemini on Vertex `europe-west2` under the existing spend ledger (proposed, after C-11).
- B. Google Drive as the store (rejected: no Terraform lifecycle, heavier IAM).
- C. Cloud Speech-to-Text as the primary transcriber (kept as a backup; about three times the cost).
- D. Signed URLs from the MCP service via `serviceAccountTokenCreator` (rejected, Q8 / C-12).

Decision: We would use option A once Counsel's addendum exists. Originals are kept for 3 years (1,095 days) in a Standard-class bucket; voice audio is kept for 3 years unless Counsel says otherwise (D6). There is no signed-URL grant and no token-creator role; originals are fetched by the owner out of band. Previews are JPEG, PNG or WebP only, decoded in Cloud Run with a pixel check first, concurrency 1; no HEIC, PDF or Office previews. The MCP service account is read-only on the bucket. Transcripts and descriptions are separate documents labelled `origin: third_party_media` and `sensitivity: personal`, never trusted as instructions, and confidential chats are not embedded without opt-in. A specific erasure request still deletes that person's objects immediately (C-12b). The Vertex generative-use settings are reserved for Counsel's addendum and are not decided here.

Consequences:
- Good: regional, capped, reversible, no new always-on service, originals kept, enrichment separate from the landed message.
- Bad: third-party voice and images go to Vertex and sit at rest for 3 years (R-MED); theoretical monthly spend can pass the £20 guidance if the LLM cap is fully used on top of idle (C-13); Opus/Ogg handling is unverified.
- Neutral / follow-ups: Counsel's addendum is a filing gate (it must be told of the 3-year third-party voice and image hold and of the Sent-folder backfill); Vertex data-governance settings must be recorded in `docs/PRIVACY.md`; the erasure procedure is extended to cover the new stores.

Confirmation: FF-MED-1 to FF-MED-5 in the v2 design; C-11, C-12, C-13. None is implemented.

Links: `docs/PRIVACY.md` ("Media and voice"), `docs/RUNBOOK.md` ("GCS cost note"), ADR-0013 (proposed).
