package main

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/example-org/ai-context-layer/internal/store"
	"github.com/example-org/ai-context-layer/internal/testutil"
)

func TestValidateErasurePath(t *testing.T) {
	ok, err := validateErasurePath("50-people/alice.md")
	if err != nil || ok != "50-people/alice.md" {
		t.Fatalf("got %q %v", ok, err)
	}
	for _, p := range []string{
		"",
		"10-personal/x.md",
		"50-people/../10-personal/x.md",
		"/50-people/x.md",
		"50-people/x.pdf",
		"50-people",
		"50-people/\x01x.md",
	} {
		if _, err := validateErasurePath(p); err == nil {
			t.Errorf("%q: want error", p)
		}
	}
}

func TestEraseRefusedWhileAtHEAD(t *testing.T) {
	admin := testutil.Store(t)
	st := testutil.OpenRole(t, "context_notes", store.NotesPoolMaxConns)
	ctx := context.Background()
	seedErasureRow(t, admin, "50-people/alice.md", "Alice Example")
	atHead := func(context.Context, string) (bool, error) { return true, nil }
	err := eraseFromIndex(ctx, st, "50-people/alice.md", "Context Owner", true, atHead)
	if !errors.Is(err, errStillAtHead) {
		t.Fatalf("want errStillAtHead, got %v", err)
	}
	var title string
	var present bool
	if err := admin.Pool.QueryRow(ctx, `SELECT title, present FROM note_files WHERE path='50-people/alice.md'`).Scan(&title, &present); err != nil {
		t.Fatal(err)
	}
	if title != "Alice Example" || !present {
		t.Fatalf("row was mutated on refused erase: title=%q present=%v", title, present)
	}
}

func TestEraseAfterHEADRemovalScrubsNames(t *testing.T) {
	admin := testutil.Store(t)
	st := testutil.OpenRole(t, "context_notes", store.NotesPoolMaxConns)
	ctx := context.Background()
	seedErasureRow(t, admin, "50-people/alice.md", "Alice Example")
	atHead := func(context.Context, string) (bool, error) { return false, nil }
	if err := eraseFromIndex(ctx, st, "50-people/alice.md", "Context Owner", true, atHead); err != nil {
		t.Fatal(err)
	}
	var chunks int
	if err := admin.Pool.QueryRow(ctx, `SELECT count(*) FROM note_chunks c JOIN note_files f ON f.blob_sha=c.blob_sha WHERE f.path='50-people/alice.md'`).Scan(&chunks); err != nil {
		t.Fatal(err)
	}
	if chunks != 0 {
		t.Fatalf("chunks left: %d", chunks)
	}
	rows, err := admin.Pool.Query(ctx, `
		SELECT path::text, blob_sha, commit_sha,
		       coalesce(note_id,''), coalesce(note_type,''), status,
		       coalesce(sensitivity,''), array_to_string(audience, ','),
		       coalesce(author_agent,''), coalesce(task_id,''),
		       coalesce(superseded_by,''), title, front_matter::text,
		       coalesce(note_updated::text,''), present::text
		FROM note_files WHERE path='50-people/alice.md'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	if !rows.Next() {
		t.Fatal("row missing")
	}
	vals, err := rows.Values()
	if err != nil {
		t.Fatal(err)
	}
	name := "Alice"
	for i, v := range vals {
		var s string
		switch x := v.(type) {
		case []byte:
			s = string(x)
		case string:
			s = x
		default:
			s = fmt.Sprint(v)
		}
		// Path is the primary key and may still contain the filename.
		// No other column may still carry the person's name.
		if i == 0 {
			continue
		}
		if strings.Contains(s, name) {
			t.Fatalf("column %d still contains %q: %q", i, name, s)
		}
	}
}

func TestEraseRequiresHEADCheck(t *testing.T) {
	st := testutil.OpenRole(t, "context_notes", store.NotesPoolMaxConns)
	if err := eraseFromIndex(context.Background(), st, "50-people/alice.md", "the owner", true, nil); err == nil {
		t.Fatal("expected error when HEAD check is missing")
	}
}

func seedErasureRow(t *testing.T, admin *store.Store, path, title string) {
	t.Helper()
	ctx := context.Background()
	blob := "blob-alice"
	if _, err := admin.Pool.Exec(ctx, `
		INSERT INTO note_files (path, blob_sha, commit_sha, title, front_matter, author_agent, present)
		VALUES ($1, $2, 'commit1', $3, $4, 'grokbot:eng', true)`,
		path, blob, title, `{"title":"`+title+`","sensitivity":"third-party"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.Pool.Exec(ctx, `
		INSERT INTO note_chunks (blob_sha, ordinal, embed_model, heading, content, content_sha, tokens_est)
		VALUES ($1, 0, 'hash', $2, $3, 'sha1', 4)`,
		blob, title, "Body about "+title); err != nil {
		t.Fatal(err)
	}
}
