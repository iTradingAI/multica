package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// deliverDirectedIssueCompletion transfers the frozen audience to the unread
// outbox. If enqueue fails, the receipt remains due even if the task is never
// published again. A successful transfer also retires the completion receipt.
func deliverDirectedIssueCompletion(ctx context.Context, pool *pgxpool.Pool, queries *db.Queries, bus *events.Bus, workspaceID, issueID, completionTaskID pgtype.UUID) {
	var sourceID pgtype.UUID
	err := withIssueNotifyLock(ctx, pool, queries, workspaceID, issueID, func(q *db.Queries) error {
		work, err := q.GetDirectedIssueCompletion(ctx, db.GetDirectedIssueCompletionParams{
			IssueID: issueID, WorkspaceID: workspaceID, CompletionTaskID: completionTaskID,
		})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if !work.NextAttemptAt.Valid || !work.Approved {
			return nil
		}
		if len(work.EligibleUserIds) > 0 {
			if err := q.SaveIssueCompletedUnreadRetry(ctx, db.SaveIssueCompletedUnreadRetryParams{
				IssueID: issueID, SourceID: work.CommentID, WorkspaceID: workspaceID,
				CommentID: work.CommentID, AgentID: work.AgentID, TaskID: work.TaskID, Selected: true,
				TargetUserIds: work.TargetUserIds, EligibleUserIds: work.EligibleUserIds,
			}); err != nil {
				return err
			}
			sourceID = work.CommentID
		}
		return q.FinishDirectedIssueCompletion(ctx, db.FinishDirectedIssueCompletionParams{
			IssueID: issueID, CompletionTaskID: completionTaskID,
		})
	})
	if err == nil && sourceID.Valid {
		err = retryIssueCompletedUnread(ctx, pool, queries, bus, workspaceID, issueID, sourceID)
	}
	if err != nil {
		slog.Warn("issue unread: directed completion delivery failed", "issue_id", util.UUIDToString(issueID), "error", err)
	}
}

func approveDirectedIssueCompletion(ctx context.Context, pool *pgxpool.Pool, queries *db.Queries, bus *events.Bus, workspaceID, issueID, completionTaskID pgtype.UUID) {
	if err := queries.ApproveDirectedIssueCompletion(ctx, db.ApproveDirectedIssueCompletionParams{
		IssueID: issueID, CompletionTaskID: completionTaskID,
	}); err != nil {
		slog.Warn("issue unread: approve directed completion failed", "issue_id", util.UUIDToString(issueID), "error", err)
		return
	}
	deliverDirectedIssueCompletion(ctx, pool, queries, bus, workspaceID, issueID, completionTaskID)
}

func skipDirectedIssueCompletion(ctx context.Context, q *db.Queries, captured *db.DirectedIssueCompletion) {
	if captured == nil {
		return
	}
	if err := q.SkipDirectedIssueCompletion(ctx, db.SkipDirectedIssueCompletionParams{
		IssueID: captured.IssueID, CompletionTaskID: captured.CompletionTaskID,
	}); err != nil {
		slog.Warn("issue unread: retire directed completion failed", "issue_id", util.UUIDToString(captured.IssueID), "error", err)
	}
}

func sweepDirectedIssueCompletions(ctx context.Context, pool *pgxpool.Pool, queries *db.Queries, bus *events.Bus) error {
	due, err := queries.ListDueDirectedIssueCompletions(ctx, issueNotifySweepBatch)
	if err != nil {
		return err
	}
	for _, work := range due {
		if err := ctx.Err(); err != nil {
			return err
		}
		if work.Approved {
			deliverDirectedIssueCompletion(ctx, pool, queries, bus, work.WorkspaceID, work.IssueID, work.CompletionTaskID)
		} else {
			// Retry only the notification consumer. The task lifecycle event and
			// its other subscribers already ran (or may be running) separately.
			task, err := queries.GetAgentTask(ctx, work.CompletionTaskID)
			switch {
			case errors.Is(err, pgx.ErrNoRows), err == nil && task.IssueID != work.IssueID:
				skipDirectedIssueCompletion(ctx, queries, &db.DirectedIssueCompletion{IssueID: work.IssueID, CompletionTaskID: work.CompletionTaskID})
			case err != nil:
				return err
			default:
				settleCompletedTask(ctx, pool, queries, bus, events.Event{
					WorkspaceID: util.UUIDToString(work.WorkspaceID),
					Payload: map[string]any{
						"issue_id": util.UUIDToString(work.IssueID), "task_id": util.UUIDToString(work.CompletionTaskID),
					},
				})
			}
		}
		if err := queries.DeferDirectedIssueCompletion(ctx, db.DeferDirectedIssueCompletionParams{
			IssueID: work.IssueID, CompletionTaskID: work.CompletionTaskID,
		}); err != nil {
			return err
		}
	}
	return nil
}
