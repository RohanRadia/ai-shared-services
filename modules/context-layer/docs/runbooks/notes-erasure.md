# Notes index erasure (Counsel must-do, VL-02)

This procedure purges one `50-people/` path from the **derived** notes index (Cloud SQL `note_files` / `note_chunks`) after the owner has given a fresh, explicit yes for that path. It does **not** rewrite git history.

**First step: delete or redact the file at HEAD first.** `context notes-erase` refuses while the path still exists at HEAD of the memory repo, so the next notes-sync cycle cannot re-index it. Tombstones are not used.

## Command

As a role that can resolve `DATABASE_URL_NOTES` (the `context_notes` login):

```
context notes-erase \
  --path=50-people/<file>.md \
  --approver='the owner' \
  --i-have-owner-yes
```

That is a dry run (it reports whether the path is in the index and how many chunks would be considered). To apply:

```
context notes-erase \
  --path=50-people/<file>.md \
  --approver='the owner' \
  --i-have-owner-yes \
  --apply
```

The command:

- refuses if the path still exists at HEAD (delete or redact the file at HEAD first);
- refuses any path that is not under `50-people/`, contains `..`, or is not markdown;
- requires `--approver` and `--i-have-owner-yes`;
- in one transaction, sets `note_files.present = false`, scrubs `title` and `front_matter` (and the other name-bearing columns; there is no `metadata` column on `note_files`), and deletes `note_chunks` for that blob only when no other present file still uses it (SA-002);
- logs `notes_erase` with approver, time, and path; never the page text.

Logging the path is the **one approved exception** to the rule that the path of a `sensitivity: third-party` note is never logged. `50-people/` pages are third-party; Counsel requires the erasure log to name the path. No other log line may include it.

`context_notes` cannot `DELETE` from `note_files`; the row remains as an absent, scrubbed path. After a git-history rewrite (see below) the next notes-sync cycle will no longer see the path in the tree.

## What this does not do

- It does **not** rewrite git history. That is the one approved erasure exception in `_system/rules/privacy.md` and needs the owner's fresh yes for that request, done separately.
- It does not contact GitHub Support, and it does not delete GitHub cached views or `refs/pull/*`. Those need a GitHub Support purge after the history rewrite.
- It does not unlock or edit backup bundles.
- Erase covers only the named path, not copies of the page elsewhere.

## Backups and GitHub caches

Locked London backup bundles have a 30-day retention lock and a 31-day bucket lifecycle: a bundle expires and is deleted just after the lock lifts, so a purged path can remain restorable from a bundle for up to 31 days.

After a history rewrite, GitHub may keep cached views and `refs/pull/*`. Ask GitHub Support to purge those; this worker cannot.

## Related

- SA-002 / G2: delete or exclude purges chunks in the same transaction.
- `ExcludeOrRemoveNote` takes an advisory lock on the blob so concurrent purges cannot orphan shared chunks.
