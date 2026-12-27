package service

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/dbid"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

// A synthesized directed result has no separate comment request to retry.
// Write its Inbox items and mention subscriptions before acknowledging the
// daemon. Keep the same precedence as comment:created: direct mention, then
// existing issue/project subscriptions, then subscribe newly named members.
func (w *agentCommentWrite) deliverDirectedResult(ctx context.Context, q *db.Queries, targets []pgtype.UUID) error {
	issue, comment := w.issue, w.created.Comment()
	subs, err := q.ListIssueSubscribers(ctx, issue.ID)
	if err != nil {
		return err
	}
	reasons := make(map[pgtype.UUID]string)
	for _, sub := range subs {
		if sub.UserType == "member" {
			reasons[sub.UserID] = sub.Reason
		}
	}
	if issue.ProjectID.Valid {
		watchers, err := q.ListProjectSubscribersForIssue(ctx, issue.ID)
		if err != nil {
			return err
		}
		for _, watcher := range watchers {
			// Project subscribers receive every comment, even if their direct
			// subscription only covers key updates.
			reasons[watcher.UserID] = "project"
		}
	}
	named := make(map[pgtype.UUID]bool)
	for _, id := range targets {
		named[id] = true
		if _, exists := reasons[id]; !exists {
			reasons[id] = ""
		}
	}
	delete(reasons, comment.AuthorID)
	ids := slices.SortedFunc(maps.Keys(reasons), func(a, b pgtype.UUID) int {
		return bytes.Compare(a.Bytes[:], b.Bytes[:])
	})
	prefs := inbox.LoadPreferences(ctx, q, issue.WorkspaceID, ids)
	owner, err := inbox.LoadIssueOwner(ctx, q, issue)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	var participants []pgtype.UUID
	loadedThread := false
	for _, id := range ids {
		user := util.UUIDToString(id)
		settings := prefs[user]
		details := map[string]string{"comment_id": util.UUIDToString(comment.ID)}
		kind := "new_comment"
		if named[id] && !inbox.Muted(settings, "mentioned") {
			kind = "mentioned"
			details["mention_via"] = inbox.MentionViaMember
		} else {
			if reasons[id] == "" {
				continue
			}
			if !named[id] {
				details[inbox.SquadHandoffDetail] = "true"
			}
			if inbox.SubscriptionDelivery(reasons[id], settings, func() bool { return owner.IsSomeoneElses(user) }) == inbox.DeliveryKeyUpdates {
				if !loadedThread {
					participants, err = q.ListThreadMemberAuthors(ctx, db.ListThreadMemberAuthorsParams{CommentID: comment.ID, WorkspaceID: issue.WorkspaceID})
					if err != nil {
						return err
					}
					loadedThread = true
				}
				if !slices.Contains(participants, id) {
					continue
				}
			}
		}
		raw, err := json.Marshal(details)
		if err != nil {
			return err
		}
		if _, _, err := inbox.Deliver(ctx, q, &w.announcements, inbox.Notification{
			Params: db.CreateInboxItemParams{
				ID: dbid.NewV7(), WorkspaceID: issue.WorkspaceID, RecipientType: "member", RecipientID: id,
				Type: kind, Severity: "info", IssueID: issue.ID, Title: issue.Title, Body: util.StrToText(comment.Content),
				ActorType: util.StrToText("agent"), ActorID: comment.AuthorID, Details: raw,
			},
			IssueStatus: &issue.Status, Preferences: prefs,
		}); err != nil {
			return err
		}
	}

	for _, id := range ids {
		if !named[id] {
			continue
		}
		_, err := q.GetMemberByUserAndWorkspace(ctx, db.GetMemberByUserAndWorkspaceParams{UserID: id, WorkspaceID: issue.WorkspaceID})
		if errors.Is(err, pgx.ErrNoRows) {
			continue
		}
		if err != nil {
			return err
		}
		n, err := q.AddIssueSubscriber(ctx, db.AddIssueSubscriberParams{IssueID: issue.ID, UserType: "member", UserID: id, Reason: "mentioned"})
		if err != nil {
			return err
		}
		if n != 0 {
			w.announcements.Publish(events.Event{
				Type: protocol.EventSubscriberAdded, WorkspaceID: util.UUIDToString(issue.WorkspaceID),
				Payload: map[string]any{"issue_id": util.UUIDToString(issue.ID), "user_type": "member", "user_id": util.UUIDToString(id), "reason": "mentioned"},
			})
		}
	}
	w.delivered = true
	return nil
}
