package main

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/inbox"
	"github.com/multica-ai/multica/server/internal/service"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

func TestTurnSettlement_CompletedUnreadRecovery(t *testing.T) {
	fx := newTurnSettlementFixture(t)
	q := db.New(testPool)
	const targetEmail = "completion-recovery-target@multica.ai"
	const bystanderEmail = "completion-recovery-bystander@multica.ai"
	target := createNotificationMember(t, targetEmail)
	bystander := createNotificationMember(t, bystanderEmail)
	t.Cleanup(func() { cleanupTestUser(t, targetEmail) })
	t.Cleanup(func() { cleanupTestUser(t, bystanderEmail) })

	for _, tc := range []struct {
		name          string
		directed      bool
		deleteComment bool
		newerUnread   bool
	}{
		{name: "settled"},
		{name: "directed with changed audience", directed: true},
		{name: "deleted source comment", deleteComment: true},
		{name: "newer unread attribution", newerUnread: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			bus := newTurnTestBus(t)
			issueID := fx.f.Issue(t, "Completed unread recovery")
			t.Cleanup(func() { cleanupInboxForIssue(t, issueID) })
			fx.f.Cleanup(t, "DELETE FROM issue_completed_unread_retry WHERE issue_id = $1", issueID)
			fx.f.Cleanup(t, "DELETE FROM issue_notify_cursor WHERE issue_id = $1", issueID)
			fx.f.Cleanup(t, "DELETE FROM issue_unread WHERE issue_id = $1", issueID)
			addTestSubscriber(t, issueID, "member", target, "manual")
			body := "Finished work"
			if tc.directed {
				body += " " + memberMention(target)
				addTestSubscriber(t, issueID, "member", bystander, "manual")
			}
			taskID := fx.f.Task(t, fx.workerA, testutil.Cols{
				"runtime_id": fx.onlineRuntime, "issue_id": issueID, "status": "running",
				"started_at": time.Now().Add(-time.Minute),
			})
			commentID := fx.f.Comment(t, issueID, body, testutil.Cols{
				"author_type": "agent", "author_id": fx.workerA, "source_task_id": taskID,
			})
			publishAgentCommentEvent(bus, issueID, commentID, fx.workerA, body, "comment", &taskID)

			if err := testutil.ExecDDL(ctx, testPool, fmt.Sprintf(`
				CREATE FUNCTION completion_reject_unread_write() RETURNS trigger
					LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic unread write failure'; END; $$;
				CREATE TRIGGER completion_reject_unread_write BEFORE INSERT OR UPDATE ON issue_unread
					FOR EACH ROW WHEN (NEW.issue_id = '%s'::uuid) EXECUTE FUNCTION completion_reject_unread_write();`, issueID)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := testutil.ExecDDL(context.Background(), testPool, `
					DROP TRIGGER IF EXISTS completion_reject_unread_write ON issue_unread;
					DROP FUNCTION completion_reject_unread_write();`); err != nil {
					t.Error(err)
				}
			})

			var deliveries []string
			onUnread := func(e events.Event) {
				payload := e.Payload.(map[string]any)
				if payload["issue_id"] == issueID {
					deliveries = append(deliveries, payload["recipient_id"].(string))
				}
			}
			bus.Subscribe(protocol.EventIssueUnreadChanged, onUnread)
			taskService := service.NewTaskService(q, testPool, nil, bus)
			finish := func() bool {
				t.Helper()
				_, transitioned, err := taskService.CompleteTaskWithTransition(ctx, util.MustParseUUID(taskID),
					[]byte(`{"output":"finished"}`), "", "", "", false, "", "")
				if err != nil {
					t.Fatal(err)
				}
				return transitioned
			}
			if !finish() || len(issueUnreadRows(t, issueID)) != 0 || len(deliveries) != 0 {
				t.Fatal("first completion must commit without an unread row or event")
			}
			if got := fx.f.Count(t, "SELECT count(*) FROM issue_completed_unread_retry WHERE issue_id = $1", issueID); got != 1 {
				t.Fatalf("expected one pending unread write, got %d", got)
			}
			cursor := readTurnDeletionCursor(t, issueID)
			if !tc.directed && (cursor.settled != commentID || cursor.pending != "") {
				t.Fatalf("expected settled cursor, got %+v", cursor)
			}
			inboxType := "new_comment"
			if tc.directed {
				inboxType = "mentioned"
			}
			if got := countInboxRowsByType(t, target, issueID, inboxType); got != 1 {
				t.Fatalf("expected one Inbox delivery, got %d", got)
			}
			if err := testutil.ExecDDL(ctx, testPool, "DROP TRIGGER completion_reject_unread_write ON issue_unread"); err != nil {
				t.Fatal(err)
			}

			wantTask := taskID
			wantDeliveries := []string{target}
			if tc.directed {
				setNotificationPref(t, bystander, inbox.SquadHandoffsPref, "all")
			}
			if tc.deleteComment {
				fx.f.Exec(t, "UPDATE comment SET deleted_at = now() WHERE id = $1", commentID)
				wantTask = ""
				wantDeliveries = nil
			}
			if tc.newerUnread {
				wantTask = fx.f.Task(t, fx.workerA, testutil.Cols{
					"issue_id": issueID, "status": "completed", "completed_at": time.Now().Add(time.Minute),
				})
				fx.f.Exec(t, `INSERT INTO issue_unread (workspace_id, user_id, issue_id, outcome, agent_id, task_id)
					VALUES ($1, $2, $3, 'completed', $4, $5)`, fx.f.WorkspaceID, target, issueID, fx.workerA, wantTask)
				wantDeliveries = nil
			}
			if finish() {
				t.Fatal("duplicate completion transitioned the task")
			}

			// An independent server bus can claim the saved retry.
			sweepBus := newTurnTestBus(t)
			sweepBus.Subscribe(protocol.EventIssueUnreadChanged, onUnread)
			sweep := func() {
				t.Helper()
				if _, err := sweepPendingIssueNotifications(ctx, testPool, q, nil, sweepBus); err != nil {
					t.Fatal(err)
				}
			}
			sweep()
			sweep()
			wantRows := map[string][2]string{}
			if wantTask != "" {
				wantRows[target] = [2]string{"completed", wantTask}
			}
			if rows := issueUnreadRows(t, issueID); !maps.Equal(rows, wantRows) {
				t.Fatalf("unread rows = %v, want %v", rows, wantRows)
			}
			if !slices.Equal(deliveries, wantDeliveries) {
				t.Fatalf("unread events = %v, want %v", deliveries, wantDeliveries)
			}
			if got := countInboxRowsByType(t, target, issueID, inboxType); got != 1 {
				t.Fatalf("retry changed Inbox count to %d", got)
			}
			if after := readTurnDeletionCursor(t, issueID); after != cursor {
				t.Fatalf("retry changed cursor: before %+v, after %+v", cursor, after)
			}

			if _, err := q.MarkIssueRead(ctx, db.MarkIssueReadParams{
				WorkspaceID: util.MustParseUUID(fx.f.WorkspaceID), UserID: util.MustParseUUID(target), IssueID: util.MustParseUUID(issueID),
			}); err != nil {
				t.Fatal(err)
			}
			sweep()
			if len(issueUnreadRows(t, issueID)) != 0 || !slices.Equal(deliveries, wantDeliveries) {
				t.Fatal("clean sweep restored an unread row after it was read")
			}
		})
	}
}
