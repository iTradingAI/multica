package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// stageIssueCompletedUnread records the original audience while the source
// and issue are locked. Commit this receipt before attempting the unread
// write so even a lost database connection leaves recoverable work.
func stageIssueCompletedUnread(ctx context.Context, q *db.Queries, work db.IssueCompletedUnreadRetry) error {
	if work.TargetUserIds == nil {
		work.TargetUserIds = []pgtype.UUID{}
	}
	eligible, err := q.ListIssueCompletedUnreadEligibleUsers(ctx, db.ListIssueCompletedUnreadEligibleUsersParams{
		IssueID: work.IssueID, WorkspaceID: work.WorkspaceID, Selected: work.Selected, TargetUserIds: work.TargetUserIds,
	})
	if err != nil || len(eligible) == 0 {
		return err
	}
	return q.SaveIssueCompletedUnreadRetry(ctx, db.SaveIssueCompletedUnreadRetryParams{
		IssueID: work.IssueID, SourceID: work.SourceID, WorkspaceID: work.WorkspaceID,
		CommentID: work.CommentID, AgentID: work.AgentID, TaskID: work.TaskID,
		Selected: work.Selected, TargetUserIds: work.TargetUserIds, EligibleUserIds: eligible,
	})
}

func retryIssueCompletedUnread(ctx context.Context, pool *pgxpool.Pool, queries *db.Queries, bus *events.Bus, workspaceID, issueID, sourceID pgtype.UUID) error {
	var rows []unreadRecipient
	var agentID pgtype.UUID
	err := withIssueNotifyLock(ctx, pool, queries, workspaceID, issueID, func(q *db.Queries) error {
		work, err := q.GetIssueCompletedUnreadRetry(ctx, db.GetIssueCompletedUnreadRetryParams{IssueID: issueID, SourceID: sourceID})
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if work.NextAttemptAt.InfinityModifier == pgtype.Infinity {
			return nil
		}
		if work.CommentID.Valid {
			pending, err := q.HasPendingReportForCompletedUnread(ctx, db.HasPendingReportForCompletedUnreadParams{
				IssueID: work.IssueID, WorkspaceID: work.WorkspaceID, CommentID: work.CommentID,
			})
			if err != nil || pending {
				// Leave the verified audience available while request settlement
				// still has to commit or retry its Inbox delivery.
				return err
			}
		}
		agentID = work.AgentID
		rows, err = applyIssueCompletedUnreadRetry(ctx, q, work)
		return err
	})
	if err == nil {
		publishUnreadRows(bus, issueID, agentID, rows)
	}
	return err
}

// applyIssueCompletedUnreadRetry runs under the issue notification lock. It
// consumes the retry atomically with the unread write, and shares the regular
// recipient checks and newer-run guard. A deleted source consumes its retry.
func applyIssueCompletedUnreadRetry(ctx context.Context, q *db.Queries, work db.IssueCompletedUnreadRetry) ([]unreadRecipient, error) {
	params := db.DeleteIssueCompletedUnreadRetryParams{IssueID: work.IssueID, SourceID: work.SourceID}
	if work.CommentID.Valid {
		comment, err := q.LockLiveComment(ctx, db.LockLiveCommentParams{ID: work.CommentID, WorkspaceID: work.WorkspaceID})
		switch {
		case errors.Is(err, pgx.ErrNoRows):
			return nil, q.DeleteIssueCompletedUnreadRetry(ctx, params)
		case err != nil:
			return nil, err
		case comment.IssueID != work.IssueID:
			return nil, q.DeleteIssueCompletedUnreadRetry(ctx, params)
		}
	}
	if work.TaskID.Valid {
		if _, err := q.GetAgentTask(ctx, work.TaskID); errors.Is(err, pgx.ErrNoRows) {
			return nil, q.DeleteIssueCompletedUnreadRetry(ctx, params)
		} else if err != nil {
			return nil, err
		}
	}
	rows, err := markIssueUnreadRows(ctx, q, work.IssueID, "completed",
		work.AgentID, work.TaskID, work.Selected, work.TargetUserIds, work.EligibleUserIds)
	if err != nil {
		return nil, err
	}
	if work.CommentID.Valid {
		directed, err := q.ListDirectedCompletionsForComment(ctx, db.ListDirectedCompletionsForCommentParams{
			WorkspaceID: work.WorkspaceID, IssueID: work.IssueID, CommentID: work.CommentID,
		})
		if err != nil {
			return nil, err
		}
		if len(directed) == 0 {
			return rows, q.FinishIssueCompletedUnreadRetry(ctx, db.FinishIssueCompletedUnreadRetryParams(params))
		}
	}
	return rows, q.DeleteIssueCompletedUnreadRetry(ctx, params)
}

func sweepIssueCompletedUnreadRetries(ctx context.Context, pool *pgxpool.Pool, queries *db.Queries, bus *events.Bus) error {
	due, err := queries.ListDueIssueCompletedUnreadRetries(ctx, issueNotifySweepBatch)
	if err != nil {
		return err
	}
	for _, entry := range due {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		err := retryIssueCompletedUnread(ctx, pool, queries, bus, entry.WorkspaceID, entry.IssueID, entry.SourceID)
		if err != nil {
			slog.Warn("issue unread: retry completed run failed", "issue_id", util.UUIDToString(entry.IssueID), "error", err)
			// Move a persistently failing row behind other work in the bounded scan.
			if err := queries.DeferIssueCompletedUnreadRetry(ctx, db.DeferIssueCompletedUnreadRetryParams{
				IssueID: entry.IssueID, SourceID: entry.SourceID,
			}); err != nil {
				return fmt.Errorf("defer completed unread retry: %w", err)
			}
		}
	}
	return nil
}
