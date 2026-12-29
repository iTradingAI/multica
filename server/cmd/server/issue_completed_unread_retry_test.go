package main

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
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
		failStage     bool
		synthesized   bool
		deleteComment bool
		newerUnread   bool
	}{
		{name: "settled"},
		{name: "directed with changed audience", directed: true},
		{name: "directed enqueue fails before first unread write", directed: true, failStage: true},
		{name: "directed synthesized comment with a newly subscribed target", directed: true, synthesized: true},
		{name: "directed synthesized comment with a failed enqueue", directed: true, synthesized: true, failStage: true},
		{name: "deleted source comment", deleteComment: true},
		{name: "newer unread attribution", newerUnread: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			bus := newTurnTestBus(t)
			issueID := fx.f.Issue(t, "Completed unread recovery")
			t.Cleanup(func() { cleanupInboxForIssue(t, issueID) })
			fx.f.Cleanup(t, "DELETE FROM issue_completed_unread_retry WHERE issue_id = $1", issueID)
			fx.f.Cleanup(t, "DELETE FROM directed_issue_completion WHERE issue_id = $1", issueID)
			fx.f.Cleanup(t, "DELETE FROM issue_notify_cursor WHERE issue_id = $1", issueID)
			fx.f.Cleanup(t, "DELETE FROM issue_unread WHERE issue_id = $1", issueID)
			if !tc.synthesized {
				addTestSubscriber(t, issueID, "member", target, "manual")
			}
			body := "Finished work"
			if tc.directed {
				body += " " + memberMention(target)
				addTestSubscriber(t, issueID, "member", bystander, "manual")
				setNotificationPref(t, bystander, inbox.SquadHandoffsPref, "muted")
			}
			taskID := fx.f.Task(t, fx.workerA, testutil.Cols{
				"runtime_id": fx.onlineRuntime, "issue_id": issueID, "status": "running",
				"started_at": time.Now().Add(-time.Minute),
			})
			var commentID string
			if !tc.synthesized {
				commentID = fx.f.Comment(t, issueID, body, testutil.Cols{
					"author_type": "agent", "author_id": fx.workerA, "source_task_id": taskID,
				})
				if tc.directed {
					publishAgentCommentEvent(bus, issueID, commentID, fx.workerA, body, "comment", &taskID)
				}
			}

			failureTable := "issue_unread"
			if tc.failStage {
				failureTable = "issue_completed_unread_retry"
			}
			if err := testutil.ExecDDL(ctx, testPool, fmt.Sprintf(`
				CREATE FUNCTION completion_reject_unread_write() RETURNS trigger
					LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic unread write failure'; END; $$;
				CREATE TRIGGER completion_reject_unread_write BEFORE INSERT OR UPDATE ON %s
					FOR EACH ROW WHEN (NEW.issue_id = '%s'::uuid) EXECUTE FUNCTION completion_reject_unread_write();`, failureTable, issueID)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := testutil.ExecDDL(context.Background(), testPool, fmt.Sprintf(`
					DROP TRIGGER IF EXISTS completion_reject_unread_write ON %s;
					DROP FUNCTION completion_reject_unread_write();`, failureTable)); err != nil {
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
			var completion events.Event
			completionCount := 0
			bus.Subscribe(protocol.EventTaskCompleted, func(e events.Event) {
				if e.TaskID == taskID {
					completion, completionCount = e, completionCount+1
				}
			})
			taskService := service.NewTaskService(q, testPool, nil, bus)
			result, err := json.Marshal(map[string]string{"output": body})
			if err != nil {
				t.Fatal(err)
			}
			finish := func() bool {
				t.Helper()
				_, transitioned, err := taskService.CompleteTaskWithTransition(ctx, util.MustParseUUID(taskID),
					result, "", "", "", false, "", "")
				if err != nil {
					t.Fatal(err)
				}
				return transitioned
			}
			if !tc.directed {
				// R12 committed the comment, Inbox delivery, cursor and retry before
				// trying the separate unread write. Reproduce that handoff at upgrade.
				issue, ws, comment := util.MustParseUUID(issueID), util.MustParseUUID(fx.f.WorkspaceID), util.MustParseUUID(commentID)
				agent, task := util.MustParseUUID(fx.workerA), util.MustParseUUID(taskID)
				var notices inbox.Deferred
				err := withIssueNotifyLock(ctx, testPool, q, ws, issue, func(qtx *db.Queries) error {
					if err := qtx.MarkIssueCommentSettled(ctx, db.MarkIssueCommentSettledParams{IssueID: issue, WorkspaceID: ws, CommentID: comment}); err != nil {
						return err
					}
					details, err := json.Marshal(map[string]string{"comment_id": commentID, inbox.SquadResultDetail: "true"})
					if err != nil {
						return err
					}
					createMemberInboxItem(ctx, qtx, &notices, target, fx.f.WorkspaceID,
						events.Event{WorkspaceID: fx.f.WorkspaceID, ActorType: "agent", ActorID: fx.workerA}, issueID, "in_progress",
						"new_comment", "info", "Completed unread recovery", body, details,
						loadUserPrefs(ctx, qtx, fx.f.WorkspaceID, []string{target}))
					return stageIssueCompletedUnread(ctx, qtx, db.IssueCompletedUnreadRetry{
						IssueID: issue, WorkspaceID: ws, SourceID: comment, CommentID: comment, AgentID: agent, TaskID: task,
						TargetUserIds: []pgtype.UUID{},
					})
				})
				if err != nil {
					t.Fatal(err)
				}
				notices.Flush(bus)
				if err := retryIssueCompletedUnread(ctx, testPool, q, bus, ws, issue, comment); err == nil {
					t.Fatal("expected the original unread write to fail")
				}
			}
			if !finish() || len(issueUnreadRows(t, issueID)) != 0 || len(deliveries) != 0 {
				t.Fatal("first completion must commit without an unread row or event")
			}
			pendingTable := "issue_completed_unread_retry"
			if tc.failStage {
				pendingTable = "directed_issue_completion"
			}
			if got := fx.f.Count(t, "SELECT count(*) FROM "+pendingTable+" WHERE issue_id = $1 AND next_attempt_at IS NOT NULL", issueID); got != 1 {
				t.Fatalf("expected one pending unread write in %s, got %d", pendingTable, got)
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
			if err := testutil.ExecDDL(ctx, testPool, "DROP TRIGGER completion_reject_unread_write ON "+failureTable); err != nil {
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
			if finish() || completionCount != 1 {
				t.Fatal("duplicate completion transitioned the task or re-emitted the event")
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
			if tc.directed {
				sweepBus.Publish(completion)
			}
			sweep()
			if len(issueUnreadRows(t, issueID)) != 0 || !slices.Equal(deliveries, wantDeliveries) {
				t.Fatal("replay or sweep restored an unread row after it was read")
			}
		})
	}
}

func TestTurnSettlement_DirectedCaptureSharesCompletionTransaction(t *testing.T) {
	ctx := t.Context()
	fx := newTurnSettlementFixture(t)
	q := db.New(testPool)
	bus := newTurnTestBus(t)
	issueID := fx.f.Issue(t, "Directed completion capture")
	for _, table := range []string{"directed_issue_completion", "issue_completed_unread_retry", "issue_notify_cursor", "issue_unread"} {
		fx.f.Cleanup(t, "DELETE FROM "+table+" WHERE issue_id = $1", issueID)
	}
	t.Cleanup(func() { cleanupInboxForIssue(t, issueID) })
	const email = "directed-transaction-target@multica.ai"
	target := createNotificationMember(t, email)
	t.Cleanup(func() { cleanupTestUser(t, email) })
	addTestSubscriber(t, issueID, "member", target, "manual")
	taskID := fx.f.Task(t, fx.workerA, testutil.Cols{"runtime_id": fx.onlineRuntime, "issue_id": issueID, "status": "running"})
	body := "Please check " + memberMention(target)
	commentID := fx.f.Comment(t, issueID, body, testutil.Cols{
		"author_type": "agent", "author_id": fx.workerA, "source_task_id": taskID,
	})
	publishAgentCommentEvent(bus, issueID, commentID, fx.workerA, body, "comment", &taskID)
	if err := testutil.ExecDDL(ctx, testPool, fmt.Sprintf(`
		CREATE FUNCTION reject_completion_capture() RETURNS trigger
			LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'synthetic capture failure'; END; $$;
		CREATE TRIGGER reject_completion_capture BEFORE INSERT ON directed_issue_completion
			FOR EACH ROW WHEN (NEW.issue_id = '%s'::uuid) EXECUTE FUNCTION reject_completion_capture();`, issueID)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := testutil.ExecDDL(context.Background(), testPool, `
			DROP TRIGGER IF EXISTS reject_completion_capture ON directed_issue_completion;
			DROP FUNCTION reject_completion_capture();`); err != nil {
			t.Error(err)
		}
	})
	completed := 0
	bus.Subscribe(protocol.EventTaskCompleted, func(e events.Event) {
		if e.TaskID == taskID {
			completed++
		}
	})
	tasks := service.NewTaskService(q, testPool, nil, bus)
	finish := func() (bool, error) {
		_, transitioned, err := tasks.CompleteTaskWithTransition(ctx, util.MustParseUUID(taskID), []byte(`{"output":"done"}`), "", "", "", false, "", "")
		return transitioned, err
	}
	if transitioned, err := finish(); transitioned || err == nil || completed != 0 {
		t.Fatalf("failed capture committed: transitioned=%v, events=%d, error=%v", transitioned, completed, err)
	}
	if task, err := q.GetAgentTask(ctx, util.MustParseUUID(taskID)); err != nil || task.Status != "running" {
		t.Fatalf("failed capture changed task status to %q: %v", task.Status, err)
	}
	if err := testutil.ExecDDL(ctx, testPool, "DROP TRIGGER reject_completion_capture ON directed_issue_completion"); err != nil {
		t.Fatal(err)
	}
	if transitioned, err := finish(); !transitioned || err != nil || completed != 1 {
		t.Fatalf("completion retry failed: transitioned=%v, events=%d, error=%v", transitioned, completed, err)
	}
	if rows := issueUnreadRows(t, issueID); len(rows) != 1 || rows[target] != [2]string{"completed", taskID} {
		t.Fatalf("unexpected unread rows after retry: %v", rows)
	}
}
