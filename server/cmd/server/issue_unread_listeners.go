package main

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// registerIssueUnreadListeners marks an issue unread for its subscribed members
// when autonomous work on it ends in failure (MUL-10815), and tells each of them
// so their sidebar refetches. Retry-pending and delegated-recovery failures stay
// quiet. Completed runs are marked by settleCompletedTask, which shares one
// active-work check with turn settlement (MUL-10967).
func registerIssueUnreadListeners(bus *events.Bus, queries *db.Queries, pool *pgxpool.Pool) {
	ctx := context.Background()

	bus.Subscribe(protocol.EventTaskFailed, func(e events.Event) {
		payload, ok := e.Payload.(map[string]any)
		if !ok {
			return
		}
		if retryPending, _ := payload["retry_pending"].(bool); retryPending {
			return
		}
		issueID, _ := payload["issue_id"].(string)
		issueUUID, err := util.ParseUUID(issueID)
		if err != nil {
			return
		}
		agentID, _ := payload["agent_id"].(string)
		taskID, _ := payload["task_id"].(string)
		taskUUID := optionalUUID(taskID)
		if taskUUID.Valid {
			if hasRecovery, err := queries.TaskHasActiveDelegatedRecovery(ctx, taskUUID); err != nil {
				slog.Warn("issue unread: check delegated recovery failed; marking",
					"issue_id", issueID, "task_id", taskID, "error", err)
			} else if hasRecovery {
				return
			}
		}
		publishFailedIssueUnread(ctx, pool, bus, queries, e.WorkspaceID, issueUUID, "failed", optionalUUID(agentID), agentID, taskUUID)
	})
}

// markIssueUnreadForCompletedRun marks the issue unread once a completed run
// leaves no active work behind. The caller has already skipped wakeup
// check-ins and issues that still have active work.
//
// When turn settlement just delivered a final squad_result comment (`settled`),
// every active member subscriber is marked unread attributed to that settled
// comment. Otherwise, when the completed run only produced a recipient-scoped
// boundary comment (directed @member without @all, an addressed agent_question,
// or an explicit @agent/@squad handoff), only the named recipients and verbose
// squad_handoffs="all" subscribers are marked unread so quiet bystanders do not
// see a phantom completion dot (MUL-11687).
func markIssueUnreadForCompletedRun(
	ctx context.Context,
	pool *pgxpool.Pool,
	bus *events.Bus,
	queries *db.Queries,
	e events.Event,
	issueUUID pgtype.UUID,
	completedTask *db.AgentTaskQueue,
	taskUUID pgtype.UUID,
	settled *db.Comment,
	settleFailed bool,
	captured *db.DirectedIssueCompletion,
) {
	workspaceID, err := util.ParseUUID(e.WorkspaceID)
	if err != nil {
		return
	}
	payload, _ := e.Payload.(map[string]any)
	agentID, _ := payload["agent_id"].(string)
	agentUUID := optionalUUID(agentID)
	if settled != nil {
		// The settlement transaction saved this comment's unread work.
		if err := retryIssueCompletedUnread(ctx, pool, queries, bus, workspaceID, issueUUID, settled.ID); err != nil {
			slog.Error("issue unread: failed to mark settled run", "issue_id", util.UUIDToString(issueUUID), "error", err)
		}
		return
	}
	if captured != nil {
		if !settleFailed {
			approveDirectedIssueCompletion(ctx, pool, queries, bus, workspaceID, issueUUID, captured.CompletionTaskID)
		}
		return
	}
	var rows []unreadRecipient
	var capturedTaskID pgtype.UUID
	var sourceID pgtype.UUID
	err = withIssueNotifyLock(ctx, pool, queries, workspaceID, issueUUID, func(q *db.Queries) error {
		var commentID pgtype.UUID
		if completedTask != nil && completedTask.ID.Valid {
			latest, lookupErr := q.LatestAgentCommentForUnread(ctx, db.LatestAgentCommentForUnreadParams{
				IssueID: issueUUID, WorkspaceID: workspaceID, TaskID: completedTask.ID,
			})
			if lookupErr == nil {
				commentID = latest.ID
			} else if !errors.Is(lookupErr, pgx.ErrNoRows) {
				return lookupErr
			} else if completedTask.IsLeaderTask && completedTask.TriggerCommentID.Valid {
				noAction, evalErr := service.HasSquadLeaderNoActionEvaluationForTask(ctx, q, *completedTask)
				if evalErr != nil {
					return evalErr
				}
				if noAction {
					trigger, lookupErr := q.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{
						ID: completedTask.TriggerCommentID, WorkspaceID: workspaceID,
					})
					if errors.Is(lookupErr, pgx.ErrNoRows) {
						return nil
					}
					if lookupErr != nil {
						return lookupErr
					}
					if trigger.AuthorType == "agent" && trigger.AuthorID != completedTask.AgentID {
						commentID = trigger.ID
					}
				}
			}
		}
		var selected bool
		var targets []pgtype.UUID
		if commentID.Valid {
			comment, commentErr := q.LockLiveComment(ctx, db.LockLiveCommentParams{ID: commentID, WorkspaceID: workspaceID})
			if errors.Is(commentErr, pgx.ErrNoRows) {
				return nil
			}
			if commentErr != nil {
				return commentErr
			}
			if comment.IssueID != issueUUID {
				return nil
			}
			legacy, err := legacyCommentDelivery(ctx, q, comment)
			if err != nil || legacy.known {
				return err
			}
			agentUUID = comment.AuthorID
			if comment.SourceTaskID.Valid {
				taskUUID = comment.SourceTaskID
			}
			targets, selected, err = service.IssueCompletedUnreadScope(ctx, q, comment)
			if err != nil {
				return err
			}
			if selected && !settleFailed && completedTask != nil && completedTask.ID.Valid {
				// Compatibility for a completion without a transactional receipt.
				// Never turn a late directed source into a global mark.
				capturedTaskID = completedTask.ID
				return service.CaptureDirectedIssueCompletion(ctx, q, capturedTaskID, comment, targets, false)
			}
		}
		// Preserve the generic completion dot when its scope can be confirmed.
		// Retry unresolved or directed work after a failed settlement check.
		if settleFailed && (!commentID.Valid || selected) {
			return nil
		}
		sourceID = commentID
		if !sourceID.Valid && completedTask != nil {
			sourceID = taskUUID
		}
		if !sourceID.Valid {
			rows, err = markIssueUnreadRows(ctx, q, issueUUID, "completed", agentUUID, taskUUID, selected, targets, nil)
			return err
		}
		return stageIssueCompletedUnread(ctx, q, db.IssueCompletedUnreadRetry{
			IssueID: issueUUID, WorkspaceID: workspaceID, SourceID: sourceID,
			CommentID: commentID, AgentID: agentUUID, TaskID: taskUUID,
			Selected: selected, TargetUserIds: targets,
		})
	})
	if err == nil && sourceID.Valid {
		err = retryIssueCompletedUnread(ctx, pool, queries, bus, workspaceID, issueUUID, sourceID)
	}
	if err != nil {
		slog.Error("issue unread: failed to mark completed run", "issue_id", util.UUIDToString(issueUUID), "error", err)
		return
	}
	if capturedTaskID.Valid {
		approveDirectedIssueCompletion(ctx, pool, queries, bus, workspaceID, issueUUID, capturedTaskID)
	}
	publishUnreadRows(bus, issueUUID, agentUUID, rows)
}

func markIssueUnreadForComment(ctx context.Context, pool *pgxpool.Pool, bus *events.Bus, queries *db.Queries, workspaceID string, issueUUID pgtype.UUID, comment db.Comment) {
	event := events.Event{WorkspaceID: workspaceID}
	markIssueUnreadForCompletedRun(ctx, pool, bus, queries, event, issueUUID, nil, comment.SourceTaskID, &comment, false, nil)
}

type unreadRecipient struct {
	workspaceID pgtype.UUID
	userID      pgtype.UUID
}

func markIssueUnreadRows(ctx context.Context, q *db.Queries, issueUUID pgtype.UUID, outcome string, agentID, taskID pgtype.UUID, selected bool, targets, eligible []pgtype.UUID) ([]unreadRecipient, error) {
	if selected {
		rows, err := q.MarkIssueUnreadForSelectedSubscribers(ctx, db.MarkIssueUnreadForSelectedSubscribersParams{
			IssueID: issueUUID, Outcome: outcome, AgentID: agentID, TaskID: taskID, TargetUserIds: targets,
			EligibleUserIds: eligible, IncludeLiveFollowers: eligible == nil,
		})
		recipients := make([]unreadRecipient, 0, len(rows))
		for _, row := range rows {
			recipients = append(recipients, unreadRecipient{row.WorkspaceID, row.UserID})
		}
		return recipients, err
	}
	rows, err := q.MarkIssueUnreadForSubscribers(ctx, db.MarkIssueUnreadForSubscribersParams{
		IssueID: issueUUID, Outcome: outcome, AgentID: agentID, TaskID: taskID,
		EligibleUserIds: eligible,
	})
	recipients := make([]unreadRecipient, 0, len(rows))
	for _, row := range rows {
		recipients = append(recipients, unreadRecipient{row.WorkspaceID, row.UserID})
	}
	return recipients, err
}

func publishFailedIssueUnread(ctx context.Context, pool *pgxpool.Pool, bus *events.Bus, queries *db.Queries, workspaceID string, issueUUID pgtype.UUID, outcome string, agentUUID pgtype.UUID, agentID string, taskUUID pgtype.UUID) {
	workspaceUUID, err := util.ParseUUID(workspaceID)
	if err != nil {
		return
	}
	var rows []unreadRecipient
	err = withIssueNotifyLock(ctx, pool, queries, workspaceUUID, issueUUID, func(q *db.Queries) error {
		rows, err = markIssueUnreadRows(ctx, q, issueUUID, outcome, agentUUID, taskUUID, false, nil, nil)
		return err
	})
	if err != nil {
		slog.Error("issue unread: failed to mark subscribers", "issue_id", util.UUIDToString(issueUUID), "error", err)
		return
	}
	for _, row := range rows {
		emitIssueUnreadChanged(bus, util.UUIDToString(row.workspaceID), util.UUIDToString(row.userID), util.UUIDToString(issueUUID), agentID)
	}
}

func publishUnreadRows(bus *events.Bus, issueID, agentID pgtype.UUID, rows []unreadRecipient) {
	for _, row := range rows {
		emitIssueUnreadChanged(bus, util.UUIDToString(row.workspaceID), util.UUIDToString(row.userID), util.UUIDToString(issueID), util.UUIDToString(agentID))
	}
}

func emitIssueUnreadChanged(bus inbox.Publisher, workspaceID, recipientID, issueID, agentID string) {
	bus.Publish(events.Event{
		Type:        protocol.EventIssueUnreadChanged,
		WorkspaceID: workspaceID,
		ActorType:   "agent",
		ActorID:     agentID,
		Payload: map[string]any{
			"workspace_id": workspaceID,
			"recipient_id": recipientID,
			"issue_id":     issueID,
			"unread":       true,
		},
	})
}

func publishIssueUnread(ctx context.Context, pub inbox.Publisher, queries *db.Queries, issueUUID pgtype.UUID, issueID, outcome string, agentUUID pgtype.UUID, agentID string, taskUUID pgtype.UUID) {
	rows, err := queries.MarkIssueUnreadForSubscribers(ctx, db.MarkIssueUnreadForSubscribersParams{
		Outcome: outcome,
		AgentID: agentUUID,
		TaskID:  taskUUID,
		IssueID: issueUUID,
	})
	if err != nil {
		slog.Error("issue unread: failed to mark subscribers", "issue_id", issueID, "error", err)
		return
	}
	for _, row := range rows {
		emitIssueUnreadChanged(pub, util.UUIDToString(row.WorkspaceID), util.UUIDToString(row.UserID), issueID, agentID)
	}
}

// publishIssueUnreadForSelected marks the issue unread for the named members and,
// with includeLiveFollowers, for everyone who follows handoffs live.
func publishIssueUnreadForSelected(ctx context.Context, pub inbox.Publisher, queries *db.Queries, issueUUID pgtype.UUID, issueID, outcome string, agentUUID pgtype.UUID, agentID string, taskUUID pgtype.UUID, targetIDs []pgtype.UUID, includeLiveFollowers bool) {
	if targetIDs == nil {
		targetIDs = []pgtype.UUID{}
	}
	rows, err := queries.MarkIssueUnreadForSelectedSubscribers(ctx, db.MarkIssueUnreadForSelectedSubscribersParams{
		Outcome:              outcome,
		AgentID:              agentUUID,
		TaskID:               taskUUID,
		IssueID:              issueUUID,
		TargetUserIds:        targetIDs,
		IncludeLiveFollowers: includeLiveFollowers,
	})
	if err != nil {
		slog.Error("issue unread: failed to mark selected subscribers", "issue_id", issueID, "error", err)
		return
	}
	for _, row := range rows {
		emitIssueUnreadChanged(pub, util.UUIDToString(row.WorkspaceID), util.UUIDToString(row.UserID), issueID, agentID)
	}
}
