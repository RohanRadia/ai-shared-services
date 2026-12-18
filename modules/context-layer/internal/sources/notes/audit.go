package notes

import (
	"context"
	"crypto/sha256"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"github.com/example-org/ai-context-layer/internal/store"
)

// AuditHour and AuditMinute are 03:30 Europe/London.
const (
	AuditHour   = 3
	AuditMinute = 30
	auditSample = 200
)

// ShouldAudit reports whether a daily audit is due at now (Europe/London).
func ShouldAudit(now, last time.Time) bool {
	loc, err := time.LoadLocation("Europe/London")
	if err != nil {
		loc = time.UTC
	}
	n := now.In(loc)
	threshold := time.Date(n.Year(), n.Month(), n.Day(), AuditHour, AuditMinute, 0, 0, loc)
	if n.Before(threshold) {
		return false
	}
	if last.IsZero() {
		return true
	}
	l := last.In(loc)
	return l.Year() != n.Year() || l.YearDay() != n.YearDay()
}

// Audit compares the HEAD tree to the index, repairs mismatches, samples
// content_sha values, and writes a notes_audit row.
func (idx *Indexer) Audit(ctx context.Context, headSHA string, tree []TreeEntry) (store.NotesAuditRow, error) {
	want := map[string]TreeEntry{}
	for _, e := range tree {
		if !UsableBlob(e) || !IndexablePath(e.Path) || Excluded(e.Path) {
			continue
		}
		want[e.Path] = e
	}
	have, err := idx.Store.ListNoteIndex(ctx)
	if err != nil {
		return store.NotesAuditRow{}, err
	}

	var missing, stale, repaired int
	for path, ent := range want {
		row, ok := findPath(have, path)
		if !ok || !row.Present {
			missing++
			if err := idx.indexFile(ctx, path, ent, headSHA); err != nil {
				continue
			}
			repaired++
			continue
		}
		if row.BlobSHA != ent.SHA {
			stale++
			if err := idx.indexFile(ctx, path, ent, headSHA); err != nil {
				continue
			}
			repaired++
		}
	}
	for _, row := range have {
		if !row.Present {
			continue
		}
		if _, ok := want[row.Path]; !ok {
			stale++ // extra present row
			if _, err := idx.Store.ExcludeOrRemoveNote(ctx, row.Path); err == nil {
				repaired++
			}
		}
	}

	// Rotating 200-file content check.
	var present []string
	for _, row := range have {
		if row.Present {
			if _, ok := want[row.Path]; ok {
				present = append(present, row.Path)
			}
		}
	}
	sort.Strings(present)
	start := 0
	if last, ok, _ := idx.Store.LastNotesAudit(ctx); ok {
		// Rotate by day-of-year so coverage walks the list.
		if len(present) > 0 {
			start = last.RunAt.UTC().YearDay() % len(present)
		}
	}
	n := auditSample
	if n > len(present) {
		n = len(present)
	}
	model := idx.EmbedModel
	if model == "" {
		model = store.HashEmbedModel
	}
	for i := 0; i < n; i++ {
		path := present[(start+i)%len(present)]
		// Only the current model's chunks (BUI-23 1c): a blob that also keeps
		// an older model's rows must not look stale.
		shas, blob, err := idx.Store.FileChunkContentSHAs(ctx, path, model)
		if err != nil || blob == "" {
			continue
		}
		ent := want[path]
		raw, err := idx.Client.Blob(ctx, idx.Owner, idx.Repo, ent.SHA)
		if err != nil || raw == nil {
			continue
		}
		parsed, err := ParseFrontMatter(raw)
		if err != nil {
			continue
		}
		chunks := ChunkNote(parsed.Matter.Title, parsed.Matter.Summary, parsed.Body)
		if !contentSHAMatch(shas, chunks) {
			stale++
			if err := idx.indexFile(ctx, path, ent, headSHA); err == nil {
				repaired++
			}
		}
	}

	orphans, _ := idx.Store.OrphanNoteChunks(ctx)
	row := store.NotesAuditRow{
		RunAt:        idx.now().UTC(),
		HeadSHA:      headSHA,
		Files:        len(want),
		Missing:      missing,
		Stale:        stale,
		OrphanChunks: orphans,
		Repaired:     repaired,
	}
	if err := idx.Store.WriteNotesAudit(ctx, row); err != nil {
		return row, err
	}
	if missing+stale+orphans > 0 {
		if prev, ok, _ := idx.previousAudit(ctx, row.RunAt); ok && prev.Missing+prev.Stale+prev.OrphanChunks > 0 {
			slog.Warn("notes_audit_mismatch_consecutive", "missing", missing, "stale", stale, "orphans", orphans)
		}
	}
	return row, nil
}

func (idx *Indexer) now() time.Time {
	if idx.Now != nil {
		return idx.Now()
	}
	return time.Now()
}

func (idx *Indexer) previousAudit(ctx context.Context, current time.Time) (store.NotesAuditRow, bool, error) {
	// LastNotesAudit is the latest row, which is `current` just written.
	// Read the second-latest.
	rows, err := idx.Store.Pool.Query(ctx, `
		SELECT run_at, head_sha, files, missing, stale, orphan_chunks, repaired
		FROM notes_audit WHERE run_at < $1 ORDER BY run_at DESC LIMIT 1`, current)
	if err != nil {
		return store.NotesAuditRow{}, false, err
	}
	defer rows.Close()
	if !rows.Next() {
		return store.NotesAuditRow{}, false, nil
	}
	var r store.NotesAuditRow
	if err := rows.Scan(&r.RunAt, &r.HeadSHA, &r.Files, &r.Missing, &r.Stale, &r.OrphanChunks, &r.Repaired); err != nil {
		return r, false, err
	}
	return r, true, nil
}

func findPath(have []store.NoteFileRow, path string) (store.NoteFileRow, bool) {
	for _, r := range have {
		if r.Path == path {
			return r, true
		}
	}
	return store.NoteFileRow{}, false
}

func contentSHAMatch(have []string, chunks []Chunk) bool {
	// No current-model chunks for a file with content is a mismatch, so the
	// file is re-indexed under the current model.
	if len(have) == 0 && len(chunks) > 0 {
		return false
	}
	if len(have) != len(chunks) {
		return false
	}
	for i, c := range chunks {
		if have[i] != c.ContentSHA {
			return false
		}
	}
	return true
}

// ContentSHA is exported for tests that want to hash a chunk independently.
func ContentSHA(s string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(s)))
}
