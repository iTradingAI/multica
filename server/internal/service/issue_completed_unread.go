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
	"github.com/multica-ai/multica/server/pkg/redact"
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
func writeIssueCompletion(ctx context.Context, q *db.Queries, task db.AgentTaskQueue, output string) (*agentCommentWrite, error) {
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
		write, err = writeCompletionFallback(ctx, q, issue, task, output)
		if err != nil || write == nil {
			return nil, err
		}
		comment = write.created.Comment()
	case err != nil:
		return nil, err
	case comment.DeletedAt.Valid || comment.IssueID != issue.ID:
		return nil, nil
	}
	if HasWakeupCheckin(task) {
		return write, nil
	}
	targets, directed, err := IssueCompletedUnreadScope(ctx, q, comment)
	if err != nil || !directed {
		return write, err
	}
	if err := CaptureDirectedIssueCompletion(ctx, q, task.ID, comment, targets, write != nil); err != nil {
		return nil, err
	}
	if write != nil {
		settle := true
		for _, m := range util.ParseMentions(comment.Content) {
			if m.Type == "agent" || m.Type == "squad" {
				settle = false
				break
			}
		}
		var active bool
		if settle {
			active, err = IssueHasActiveWorkInTx(ctx, nil, q, db.IssueHasActiveWorkParams{IssueID: issue.ID, ExcludeTaskID: task.ID})
			if err != nil {
				return nil, err
			}
		}
		if err := ApplyIssueCommentBoundary(ctx, q, issue.WorkspaceID, issue.ID, comment.ID, false, settle, active); err != nil {
			return nil, err
		}
		if err := write.deliverDirectedResult(ctx, q, targets); err != nil {
			return nil, err
		}
	}
	return write, nil
}

func writeCompletionFallback(ctx context.Context, q *db.Queries, issue db.Issue, task db.AgentTaskQueue, output string) (*agentCommentWrite, error) {
	if output == "" {
		return nil, nil
	}
	if HasWakeupCheckin(task) {
		hasSupplement, err := q.TaskHasSupplement(ctx, task.ID)
		if err != nil || !hasSupplement {
			return nil, err
		}
	}
	noAction, noActionErr := HasSquadLeaderNoActionEvaluationForTask(ctx, q, task)
	commented, commentedErr := q.HasAgentCommentedSince(ctx, db.HasAgentCommentedSinceParams{
		IssueID: issue.ID, AuthorID: task.AgentID, Since: task.StartedAt,
	})
	if noAction || commented {
		return nil, nil
	}
	body := util.DecodeEscapedAgentOutput(output)
	if task.TriggerCommentID.Valid && isTrivialDoneOutput(body) {
		return nil, nil
	}
	// Redact before bounding the output so no raw stream excerpt escapes.
	content := truncateFallbackCommentBody(redact.Prose(body), maxSynthesizedFallbackCommentRunes)
	if content == "" {
		return nil, nil
	}
	write, err := writeAgentComment(ctx, q, issue, task.AgentID, content, "comment", task.TriggerCommentID, task.ID)
	if err != nil {
		return nil, err
	}
	// An inconclusive guard cannot authorize starting another agent.
	write.dispatch = noActionErr == nil && commentedErr == nil
	return write, nil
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
		}); err == nil && parent.AuthorType == "member" && !parent.DeletedAt.Valid {
			return []string{util.UUIDToString(parent.AuthorID)}, nil
		} else if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
	}
	var runsAs pgtype.UUID
	if sourceTaskID != "" {
		facts, err := queries.GetDelegatedSubscriptionFacts(ctx, db.GetDelegatedSubscriptionFactsParams{
			OriginTaskID: util.MustParseUUID(sourceTaskID), WorkspaceID: ws, ThroughWakeups: true,
		})
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, err
		}
		if requester, ok := attribution.HumanRequester(attribution.RequesterFacts{
			Originator:       facts.OriginatorUserID,
			RootSource:       attribution.Source(facts.RootSource.String),
			RootMemberWakeup: facts.RootMemberWakeup,
		}); ok {
			return []string{util.UUIDToString(requester)}, nil
		}
		runsAs = facts.OriginatorUserID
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
