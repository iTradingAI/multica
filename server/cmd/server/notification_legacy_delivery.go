package main

import (
	"context"
	"errors"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

type legacyDelivery struct {
	known, pending, selected bool
	activeReceipt            bool
	targets, eligible        []pgtype.UUID
}

// legacyCommentDelivery runs under the issue notification lock. A receipt
// belongs to its comment, even when the completing task was a later handoff.
func legacyCommentDelivery(ctx context.Context, q *db.Queries, comment db.Comment) (legacyDelivery, error) {
	receipts, err := q.ListDirectedCompletionsForComment(ctx, db.ListDirectedCompletionsForCommentParams{
		WorkspaceID: comment.WorkspaceID, IssueID: comment.IssueID, CommentID: comment.ID,
	})
	if err != nil {
		return legacyDelivery{}, err
	}
	work, err := q.GetIssueCompletedUnreadRetry(ctx, db.GetIssueCompletedUnreadRetryParams{
		IssueID: comment.IssueID, SourceID: comment.ID,
	})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return legacyDelivery{}, err
	}
	if err == nil && work.WorkspaceID == comment.WorkspaceID && work.CommentID == comment.ID {
		// The transferred work owns delivery even after its receipt is retired.
		if work.NextAttemptAt.InfinityModifier == pgtype.Infinity {
			return legacyDelivery{known: true}, nil
		}
		if work.NextAttemptAt.Valid && work.NextAttemptAt.InfinityModifier == pgtype.Finite {
			return legacyDelivery{known: true, pending: true, selected: work.Selected,
				targets: work.TargetUserIds, eligible: work.EligibleUserIds}, nil
		}
	}
	if len(receipts) == 1 {
		receipt := receipts[0]
		if receipt.NextAttemptAt.Valid {
			return legacyDelivery{known: true, activeReceipt: true, pending: receipt.Approved, selected: true,
				targets: receipt.TargetUserIds, eligible: receipt.EligibleUserIds}, nil
		}
	}
	// Ambiguous or terminal receipts can fence the comment without vouching
	// for an audience. Never combine independently captured recipient lists.
	return legacyDelivery{known: len(receipts) != 0}, nil
}

func deliverLegacyReport(ctx context.Context, q *db.Queries, pub inbox.Publisher,
	legacy legacyDelivery, issue db.LockIssueForReportsRow, comment db.Comment,
	mentions []mention, requester string, details []byte) error {
	workspaceID, issueID := util.UUIDToString(comment.WorkspaceID), util.UUIDToString(comment.IssueID)
	authorID := util.UUIDToString(comment.AuthorID)
	upgraded, err := q.UpgradeLegacyHandoffs(ctx, db.UpgradeLegacyHandoffsParams{
		WorkspaceID: comment.WorkspaceID, IssueID: comment.IssueID, CommentID: comment.ID, ResultDetails: details,
	})
	if err != nil {
		return err
	}
	for _, recipient := range upgraded {
		pub.Publish(events.Event{
			Type: protocol.EventInboxBatchRead, WorkspaceID: workspaceID, ActorType: "agent", ActorID: authorID,
			Payload: map[string]any{"recipient_id": util.UUIDToString(recipient), "count": 0},
		})
	}
	if !legacy.pending || len(legacy.eligible) == 0 {
		return nil
	}

	delivered, err := q.ListCommentRecipients(ctx, db.ListCommentRecipientsParams{
		WorkspaceID: comment.WorkspaceID, IssueID: comment.IssueID, CommentID: comment.ID,
	})
	if err != nil {
		return err
	}
	skip := make(map[string]bool, len(delivered)+1)
	skip[authorID] = true
	for _, item := range delivered {
		skip[util.UUIDToString(item.RecipientID)] = true
	}
	recipients, err := q.ListEligibleLegacyReportRecipients(ctx, db.ListEligibleLegacyReportRecipientsParams{
		WorkspaceID: comment.WorkspaceID, IssueID: comment.IssueID, Selected: legacy.selected,
		TargetUserIds: legacy.targets, EligibleUserIds: legacy.eligible,
	})
	if err != nil {
		return err
	}
	author := events.Event{Type: protocol.EventTaskCompleted, WorkspaceID: workspaceID, ActorType: "agent", ActorID: authorID}
	targeted := targetedMemberIDs(mentions, authorID)
	if len(targeted) != 0 {
		var scoped []mention
		for _, m := range mentions {
			if m.Type == "member" && targeted[m.ID] && slices.Contains(recipients, optionalUUID(m.ID)) {
				scoped = append(scoped, m)
			}
		}
		for id := range notifyMentionedMembers(pub, q, author, scoped, issueID, issue.Title, issue.Status, issue.Title, comment.Content, skip, details) {
			skip[id] = true
		}
	}
	for _, recipient := range recipients {
		id := util.UUIDToString(recipient)
		if skip[id] || (len(targeted) != 0 && id != requester) {
			continue
		}
		createMemberInboxItem(ctx, q, pub, id, workspaceID, author, issueID, issue.Status,
			"new_comment", "info", issue.Title, comment.Content, details,
			loadUserPrefs(ctx, q, workspaceID, []string{id}))
	}
	return nil
}
