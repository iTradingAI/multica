package service

import (
	"context"

	"github.com/jackc/pgx/v5"
	"github.com/multica-ai/multica/server/internal/dbreader"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// IssueHasActiveWork runs IssueHasActiveWork in its own transaction with a
// forced generic plan (MUL-11205). Planning this statement costs far more than
// executing it: it references agent_task_queue and issue several times, and
// the planner checks each of their many partial indexes. Under the default
// plan_cache_mode = auto, PostgreSQL plans it again on every call for as long
// as the generic plan's estimated cost stays above the custom plans', which
// depends on the data distribution. The generic plan uses the same issue_id
// and primary-key index scans, so forcing it lets each pooled connection plan
// the prepared statement once and reuse that plan. SET LOCAL ends with the
// transaction and does not leak to other queries on the connection.
//
// A cached plan lasts only until a table it reads is analyzed or vacuumed, so
// IssueHasActiveWork leaves out the frequently vacuumed agent_runtime and
// returns the runtimes whose status still decides the answer; a cheap
// primary-key lookup checks them (MUL-11289). REPEATABLE READ gives both
// statements one snapshot, so the answer matches a single combined query.
func IssueHasActiveWork(ctx context.Context, starter dbreader.TxStarter, params db.IssueHasActiveWorkParams) (bool, error) {
	tx, err := starter.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer tx.Rollback(ctx)
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ, READ ONLY; SET LOCAL plan_cache_mode = force_generic_plan"); err != nil {
		return false, err
	}
	q := db.New(tx)
	work, err := q.IssueHasActiveWork(ctx, params)
	if err != nil {
		return false, err
	}
	active := work.DefinitelyActive
	if !active && len(work.PendingRuntimeIds) > 0 {
		if active, err = q.AnyAgentRuntimeOnline(ctx, work.PendingRuntimeIds); err != nil {
			return false, err
		}
	}
	return active, tx.Commit(ctx)
}

// IssueHasActiveWorkInTx evaluates IssueHasActiveWork + AnyAgentRuntimeOnline
// inside the caller's existing transaction (for example while holding
// LockIssueNotifyCursor), forcing the generic plan locally for the transaction
// without opening a second pooled connection (MUL-11205, MUL-11289, MUL-11687).
func IssueHasActiveWorkInTx(ctx context.Context, tx pgx.Tx, q *db.Queries, params db.IssueHasActiveWorkParams) (bool, error) {
	if tx != nil {
		if _, err := tx.Exec(ctx, "SET LOCAL plan_cache_mode = force_generic_plan"); err != nil {
			return false, err
		}
	}
	work, err := q.IssueHasActiveWork(ctx, params)
	if err != nil {
		return false, err
	}
	if work.DefinitelyActive || len(work.PendingRuntimeIds) == 0 {
		return work.DefinitelyActive, nil
	}
	return q.AnyAgentRuntimeOnline(ctx, work.PendingRuntimeIds)
}
