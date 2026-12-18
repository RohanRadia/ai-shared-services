package store

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// ExcludeOrRemoveNoteWithFailure runs the purge and fails between the two
// statements, to prove the transaction rolls back.
func (s *Store) ExcludeOrRemoveNoteWithFailure(ctx context.Context, path string, fail error) (int64, error) {
	return s.excludeOrRemoveNote(ctx, path, func() error { return fail }, false)
}

// TryMergeForTest runs the real MS-00a merge step (tryMerge) inside the
// caller's transaction, so a test can race two merges of one source person
// (Round 108, SA-RPT-108 AC1).
func TryMergeForTest(ctx context.Context, tx pgx.Tx, from, into, phoneIdentity uuid.UUID, phone string) (JoinResult, error) {
	return tryMerge(ctx, tx, from, into, phoneIdentity, phone, OriginIngest)
}

// ListRecentByPersonSQL is the person-filtered ListRecent statement, for the
// Round 108 plan test (EXPLAIN without ANALYZE).
const ListRecentByPersonSQL = listRecentByPersonSQL

// BUI-28 r9: test hooks for ClassAEligibleIdentity source-order tests.
type ClassASource = classASource

func NewClassASource(reason string, run func(context.Context) (bool, error)) ClassASource {
	return classASource{reason: reason, run: run}
}

func EvalClassASourcesForTest(ctx context.Context, sources []ClassASource) (bool, string, bool) {
	return evalClassASources(ctx, sources)
}

func (s *Store) OutboxSentToForTest(ctx context.Context, kind, value string) (bool, error) {
	return s.outboxSentTo(ctx, kind, value)
}

func (s *Store) CorpusSentToForTest(ctx context.Context, kind, value string) (bool, error) {
	return s.corpusSentTo(ctx, kind, value)
}

// CorpusScanBudgetForTest reads the BUI-28 r15 corpus scan budget.
func CorpusScanBudgetForTest() time.Duration { return corpusScanBudget() }

func (s *Store) EmailOnContactCardForTest(ctx context.Context, addr string) (bool, error) {
	return s.emailOnContactCard(ctx, addr)
}
