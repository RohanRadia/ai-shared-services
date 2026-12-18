package store_test

import (
	"context"
	"sync"
	"testing"

	"github.com/example-org/ai-context-layer/internal/testutil"
)

// Concurrent exclude of two present paths that share a blob must not leave
// orphan chunks (Security Reviewer r10 advisory lock). Without the lock, both
// transactions can see the other row still present and skip the delete.
func TestFFVL17_ConcurrentExcludeSharedBlobDoesNotOrphan(t *testing.T) {
	admin := testutil.Store(t)
	ctx := context.Background()
	notes := openRole(t, baseURL(), "context_notes", "context_notes")

	const rounds = 25
	for i := 0; i < rounds; i++ {
		if _, err := admin.Pool.Exec(ctx, `TRUNCATE note_files, note_chunks, notes_pending`); err != nil {
			t.Fatal(err)
		}
		seedNote(t, admin, "a.md", "sharedBlob", 3)
		if _, err := admin.Pool.Exec(ctx, `INSERT INTO note_files (path, blob_sha, commit_sha) VALUES ('b.md', 'sharedBlob', 'c1')`); err != nil {
			t.Fatal(err)
		}

		var wg sync.WaitGroup
		errCh := make(chan error, 2)
		wg.Add(2)
		for _, p := range []string{"a.md", "b.md"} {
			path := p
			go func() {
				defer wg.Done()
				_, err := notes.ExcludeOrRemoveNote(ctx, path)
				errCh <- err
			}()
		}
		wg.Wait()
		close(errCh)
		for err := range errCh {
			if err != nil {
				t.Fatalf("round %d: %v", i, err)
			}
		}
		if n := count(t, admin, `SELECT count(*) FROM note_chunks WHERE blob_sha='sharedBlob'`); n != 0 {
			t.Fatalf("round %d: %d orphan chunks left after concurrent exclude", i, n)
		}
		if n := count(t, admin, `SELECT count(*) FROM note_files WHERE present`); n != 0 {
			t.Fatalf("round %d: present rows remain", i)
		}
	}
}
