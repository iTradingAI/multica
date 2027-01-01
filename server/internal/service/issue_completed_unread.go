package service

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/attribution"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

// IssueCompletedUnreadSource returns the completion's latest agent comment,
// including tombstones. A no-action leader completion may use its trigger.
func IssueCompletedUnreadSource(ctx context.Context, q *db.Queries, workspaceID, issueID pgtype.UUID, task db.AgentTaskQueue) (db.Comment, error) {
	comment, err := q.LatestAgentCommentForUnread(ctx, db.LatestAgentCommentForUnreadParams{
		IssueID: issueID, WorkspaceID: workspaceID, TaskID: task.ID,
	})
	if !errors.Is(err, pgx.ErrNoRows) || !task.IsLeaderTask || !task.TriggerCommentID.Valid {
		return comment, err
	}
	noAction, err := HasSquadLeaderNoActionEvaluationForTask(ctx, q, task)
	if err != nil {
		return db.Comment{}, err
	}
	if !noAction {
		return db.Comment{}, pgx.ErrNoRows
	}
	trigger, err := q.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{ID: task.TriggerCommentID, WorkspaceID: workspaceID})
	if err != nil {
		return db.Comment{}, err
	}
	if trigger.AuthorType != "agent" || trigger.AuthorID == task.AgentID {
		return db.Comment{}, pgx.ErrNoRows
	}
	return trigger, nil
}

// IssueCompletedUnreadScope shares the directed-question routing with Inbox.
func IssueCompletedUnreadScope(ctx context.Context, q *db.Queries, comment db.Comment) ([]pgtype.UUID, bool, error) {
	directed := false
	targeted := map[string]bool{}
	actorID := util.UUIDToString(comment.AuthorID)
	for _, mention := range util.ParseMentions(comment.Content) {
		switch mention.Type {
		case "all":
			return nil, false, nil
		case "member":
			if _, err := util.ParseUUID(mention.ID); err == nil {
				directed = true
				if mention.ID != actorID {
					targeted[mention.ID] = true
				}
			}
		case "agent", "squad":
			directed = true
		}
	}
	recipients := make([]string, 0, len(targeted))
	for id := range targeted {
		recipients = append(recipients, id)
	}
	if len(comment.Question) > 0 && string(comment.Question) != "null" {
		var err error
		recipients, err = ResolveAgentQuestionRecipients(ctx, q, util.UUIDToString(comment.WorkspaceID),
			util.UUIDToString(comment.IssueID), targeted, util.UUIDToString(comment.ParentID), util.UUIDToString(comment.SourceTaskID))
		if err != nil {
			return nil, true, err
		}
		directed = true
	}
	ids := make([]pgtype.UUID, 0, len(recipients))
	for _, id := range recipients {
		if parsed, err := util.ParseUUID(id); err == nil {
			ids = append(ids, parsed)
		}
	}
	return ids, directed, nil
}

// CaptureDirectedIssueCompletion freezes the audience and source before a
// completed task can be replayed. The caller holds the task transition open
// until this write commits; it deliberately acquires no issue or comment locks.
func CaptureDirectedIssueCompletion(ctx context.Context, q *db.Queries, completionTaskID pgtype.UUID, comment db.Comment, targets []pgtype.UUID, beforeMentionSubscription bool) error {
	eligible, err := q.ListIssueCompletedUnreadEligibleUsers(ctx, db.ListIssueCompletedUnreadEligibleUsersParams{
		IssueID: comment.IssueID, WorkspaceID: comment.WorkspaceID, Selected: true, TargetUserIds: targets,
	})
	if err != nil {
		return err
	}
	if beforeMentionSubscription && len(targets) > 0 {
		members, err := q.ListDirectedFallbackMentionMembers(ctx, db.ListDirectedFallbackMentionMembersParams{
			IssueID: comment.IssueID, WorkspaceID: comment.WorkspaceID, TargetUserIds: targets,
		})
		if err != nil {
			return err
		}
		for _, id := range members {
			if !slices.Contains(eligible, id) {
				eligible = append(eligible, id)
			}
		}
	}
	if eligible == nil {
		eligible = []pgtype.UUID{}
	}
	unreadTaskID := comment.SourceTaskID
	if !unreadTaskID.Valid {
		unreadTaskID = completionTaskID
	}
	return q.SaveDirectedIssueCompletion(ctx, db.SaveDirectedIssueCompletionParams{
		CompletionTaskID: completionTaskID, IssueID: comment.IssueID, WorkspaceID: comment.WorkspaceID,
		CommentID: comment.ID, AgentID: comment.AuthorID, TaskID: unreadTaskID,
		TargetUserIds: targets, EligibleUserIds: eligible,
	})
}

// lockCompletionIssue takes the parent locks before the task CAS when a
// callback can write a result. CreateComment updates the issue, and teardown
// locks the issue before deleting tasks. Never wait for that row holding the
// task lock. The guarded UPDATE still decides which callback wins.
func lockCompletionIssue(ctx context.Context, q *db.Queries, taskID pgtype.UUID) (pgtype.UUID, error) {
	task, err := q.GetAgentTask(ctx, taskID)
	if err != nil || task.Status != "running" || !task.IssueID.Valid {
		return pgtype.UUID{}, err
	}
	issue, err := q.GetIssue(ctx, task.IssueID)
	if err != nil {
		return pgtype.UUID{}, err
	}
	// Follow the notification listener's advisory -> workspace -> issue order.
	if err := q.LockIssueNotifyCursor(ctx, issue.ID); err != nil {
		return pgtype.UUID{}, err
	}
	if _, err := q.LockIssueNotifyWorkspace(ctx, issue.WorkspaceID); err != nil {
		return pgtype.UUID{}, err
	}
	return q.LockIssueForWrite(ctx, db.LockIssueForWriteParams{ID: issue.ID, WorkspaceID: issue.WorkspaceID})
}

// writeIssueCompletion makes the result and its directed receipt inseparable
// from the status transition. A failed write leaves the task running for the
// daemon's ordinary retry, with no comment or completion event to misroute.
func writeIssueCompletion(ctx context.Context, q *db.Queries, task db.AgentTaskQueue, finalReply string) (*agentCommentWrite, error) {
	issue, err := q.GetIssue(ctx, task.IssueID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	// A task-linked comment (including its tombstone) is authoritative even
	// when started_at is absent or the daemon reports a later start time.
	comment, err := IssueCompletedUnreadSource(ctx, q, issue.WorkspaceID, issue.ID, task)
	var write *agentCommentWrite
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		if finalReply == "" || HasWakeupCheckin(task) {
			return nil, nil
		}
		if slices.ContainsFunc(util.ParseMentions(finalReply), func(m util.Mention) bool {
			return m.Type == "agent" || m.Type == "squad"
		}) {
			// Posting the reserved handoff starts the next run after commit.
			// Request settlement then decides whether anyone took it over.
			return nil, nil
		}
		comment = db.Comment{
			ID: FinalReplyID(task.ID), IssueID: issue.ID, WorkspaceID: issue.WorkspaceID,
			AuthorID: task.AgentID, Content: finalReply, ParentID: task.TriggerCommentID, SourceTaskID: task.ID,
		}
	case err != nil:
		return nil, err
	case comment.DeletedAt.Valid || comment.IssueID != issue.ID || HasWakeupCheckin(task):
		return nil, nil
	}
	targets, directed, err := IssueCompletedUnreadScope(ctx, q, comment)
	if err != nil || !directed {
		return nil, err
	}
	if comment.ID == FinalReplyID(task.ID) && finalReply != "" {
		write, err = writeAgentComment(ctx, q, issue, db.CreateCommentParams{
			ID: comment.ID, AuthorID: task.AgentID, Content: finalReply, Type: "comment",
			ParentID: task.TriggerCommentID, SourceTaskID: task.ID,
		}, q.CreateComment)
		if err != nil {
			return nil, err
		}
		comment = write.created.Comment()
		request, err := q.MarkOwedReplyPosted(ctx, db.MarkOwedReplyPostedParams{IssueID: issue.ID, CommentID: comment.ID})
		if err != nil {
			return nil, err
		}
		if _, err := q.SupersedePendingReports(ctx, db.SupersedePendingReportsParams{
			IssueID: issue.ID, RequestTaskID: request, RunIds: []pgtype.UUID{task.ID},
		}); err != nil {
			return nil, err
		}
	}
	unreadTargets := targets
	if write != nil {
		request, err := q.GetTaskRequest(ctx, task.ID)
		if err != nil {
			return nil, err
		}
		requester, requesterID, err := ResolveIssueRunRequester(ctx, q, issue.WorkspaceID, request)
		if err != nil {
			return nil, err
		}
		if requester != "" && !slices.Contains(targets, requesterID) {
			subscribed, err := q.IsIssueSubscriber(ctx, db.IsIssueSubscriberParams{
				IssueID: issue.ID, UserType: "member", UserID: requesterID,
			})
			if err != nil {
				return nil, err
			}
			if subscribed {
				unreadTargets = append(slices.Clone(targets), requesterID)
			}
		}
	}
	if err := CaptureDirectedIssueCompletion(ctx, q, task.ID, comment, unreadTargets, write != nil); err != nil {
		return nil, err
	}
	if write != nil {
		// Mark this comment only, preserving any unrelated legacy pending.
		if err := q.MarkIssueCommentSettled(ctx, db.MarkIssueCommentSettledParams{
			IssueID: issue.ID, WorkspaceID: issue.WorkspaceID, CommentID: comment.ID,
		}); err != nil {
			return nil, err
		}
		if err := write.deliverDirectedResult(ctx, q, targets); err != nil {
			return nil, err
		}
	}
	return write, nil
}

func ResolveIssueRunRequester(ctx context.Context, q *db.Queries, workspaceID, taskID pgtype.UUID) (string, pgtype.UUID, error) {
	if !taskID.Valid {
		return "", pgtype.UUID{}, nil
	}
	facts, err := q.GetDelegatedSubscriptionFacts(ctx, db.GetDelegatedSubscriptionFactsParams{
		OriginTaskID: taskID, WorkspaceID: workspaceID, ThroughAllWakeups: true,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return "", pgtype.UUID{}, nil
	}
	if err != nil {
		return "", pgtype.UUID{}, err
	}
	requester, ok := attribution.HumanRequester(attribution.RequesterFacts{
		Originator: facts.OriginatorUserID, RootSource: attribution.Source(facts.RootSource.String),
		RootMemberWakeup: facts.RootMemberWakeup,
	})
	if ok {
		return util.UUIDToString(requester), facts.OriginatorUserID, nil
	}
	return "", facts.OriginatorUserID, nil
}

// ResolveAgentQuestionRecipients is the shared recipient policy for question
// cards and completion unread marks.
func ResolveAgentQuestionRecipients(ctx context.Context, queries *db.Queries, workspaceID, issueID string, targeted map[string]bool, parentID, sourceTaskID string) ([]string, error) {
	if len(targeted) > 0 {
		return slices.Sorted(maps.Keys(targeted)), nil
	}
	ws := util.MustParseUUID(workspaceID)
	if parentID != "" {
		if parent, err := queries.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{
			ID: util.MustParseUUID(parentID), WorkspaceID: ws,
		}); err == nil && parent.AuthorType == "member" && !parent.DeletedAt.Valid && parent.IssueID == util.MustParseUUID(issueID) {
			return []string{util.UUIDToString(parent.AuthorID)}, nil
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	taskID, _ := util.ParseUUID(sourceTaskID)
	requester, runsAs, err := ResolveIssueRunRequester(ctx, queries, ws, taskID)
	if err != nil {
		return nil, err
	}
	if requester != "" {
		return []string{requester}, nil
	}
	issue, err := queries.GetIssueInWorkspace(ctx, db.GetIssueInWorkspaceParams{
		ID: util.MustParseUUID(issueID), WorkspaceID: ws,
	})
	switch {
	case err != nil:
		return nil, err
	case issue.AssigneeType.String == "member" && issue.AssigneeID.Valid:
		return []string{util.UUIDToString(issue.AssigneeID)}, nil
	case issue.CreatorType == "member" && issue.CreatorID.Valid:
		return []string{util.UUIDToString(issue.CreatorID)}, nil
	case runsAs.Valid:
		return []string{util.UUIDToString(runsAs)}, nil
	}
	return nil, nil
}
