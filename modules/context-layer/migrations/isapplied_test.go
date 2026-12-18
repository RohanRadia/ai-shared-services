package migrations

import (
	"context"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

type stubRow struct {
	val string
	err error
}

func (r stubRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	switch d := dest[0].(type) {
	case *string:
		*d = r.val
	case **string:
		if r.val == "" {
			*d = nil
		} else {
			s := r.val
			*d = &s
		}
	default:
		return errors.New("unexpected Scan dest")
	}
	return nil
}

type stubQuerier struct{ row stubRow }

func (q stubQuerier) QueryRow(context.Context, string, ...any) pgx.Row { return q.row }

func TestIsApplied(t *testing.T) {
	ctx := context.Background()

	got, err := isApplied(ctx, stubQuerier{stubRow{err: pgx.ErrNoRows}}, "001_init")
	if err != nil || got {
		t.Fatalf("no rows: got=%v err=%v, want pending", got, err)
	}

	got, err = isApplied(ctx, stubQuerier{stubRow{val: "001_init"}}, "001_init")
	if err != nil || !got {
		t.Fatalf("applied: got=%v err=%v, want applied", got, err)
	}

	denied := &pgconn.PgError{Code: "42501", Message: "permission denied for table schema_migrations"}
	got, err = isApplied(ctx, stubQuerier{stubRow{err: denied}}, "001_init")
	if err == nil || got {
		t.Fatalf("other error: got=%v err=%v, want error", got, err)
	}
	if !IsPrivilege(err) || !errors.Is(err, denied) {
		t.Fatalf("error not wrapped with cause: %v", err)
	}
}
