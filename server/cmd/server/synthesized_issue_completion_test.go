package main

import (
	"context"
	"encoding/json"
	"fmt"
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

// Drive the daemon's real completion entry point, including the case where a
// comment insert returns no row. Only a lost task CAS is an idempotent success.
func TestTurnSettlement_SynthesizedResultRetry(t *testing.T) {
	fx := newTurnSettlementFixture(t)
	q := db.New(testPool)
	member := func(name string) string {
		email := "completion-" + name + "@multica.ai"
		id := createNotificationMember(t, email)
		t.Cleanup(func() { cleanupTestUser(t, email) })
		return id
	}
	target, observer := member("named"), member("observer")
	for _, table := range []string{"comment", "directed_issue_completion", "inbox_item", "issue_subscriber", "issue_notify_cursor"} {
		t.Run(table, func(t *testing.T) {
			ctx := t.Context()
			bus := newTurnTestBus(t)
			issue := fx.f.Issue(t, "Synthesized completion retry")
			t.Cleanup(func() { cleanupInboxForIssue(t, issue) })
			for _, relation := range []string{"issue_notify_cursor", "issue_unread", "directed_issue_completion", "issue_completed_unread_retry"} {
				fx.f.Cleanup(t, "DELETE FROM "+relation+" WHERE issue_id = $1", issue)
			}
			addTestSubscriber(t, issue, "member", observer, "manual")
			setNotificationPref(t, observer, inbox.SquadHandoffsPref, "muted")
			task := fx.f.Task(t, fx.workerA, testutil.Cols{
				"runtime_id": fx.onlineRuntime, "issue_id": issue, "status": "running", "started_at": time.Now().Add(-time.Minute),
			})
			failure := "RAISE EXCEPTION 'test completion write failed';"
			if table == "comment" {
				failure = "RETURN NULL;"
			}
			if err := testutil.ExecDDL(ctx, testPool, fmt.Sprintf(`
				CREATE FUNCTION reject_synthesized_write() RETURNS trigger
					LANGUAGE plpgsql AS $$ BEGIN %s END; $$;
				CREATE TRIGGER reject_synthesized_write BEFORE INSERT ON %s
					FOR EACH ROW WHEN (NEW.issue_id = '%s'::uuid) EXECUTE FUNCTION reject_synthesized_write();`, failure, table, issue)); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() {
				if err := testutil.ExecDDL(context.Background(), testPool, "DROP TRIGGER IF EXISTS reject_synthesized_write ON "+table+"; DROP FUNCTION reject_synthesized_write();"); err != nil {
					t.Error(err)
				}
			})

			var completion events.Event
			var comments, completions, unread int
			bus.Subscribe(protocol.EventCommentCreated, func(e events.Event) { comments++ })
			bus.Subscribe(protocol.EventTaskCompleted, func(e events.Event) { completions++; completion = e })
			bus.Subscribe(protocol.EventIssueUnreadChanged, func(e events.Event) {
				payload := e.Payload.(map[string]any)
				if payload["issue_id"] == issue {
					unread++
					if payload["recipient_id"] != target {
						t.Error("unexpected unread recipient")
					}
				}
			})
			svc := service.NewTaskService(q, testPool, nil, bus)
			result, err := json.Marshal(map[string]string{"output": "Ready for " + memberMention(target)})
			if err != nil {
				t.Fatal(err)
			}
			finish := func() (bool, error) {
				_, won, err := svc.CompleteTaskWithTransition(ctx, util.MustParseUUID(task), result, "", "", "", false, "", "")
				return won, err
			}
			if won, err := finish(); won || err == nil {
				t.Fatalf("write failure acknowledged: won=%v err=%v", won, err)
			}
			if row, err := q.GetAgentTask(ctx, util.MustParseUUID(task)); err != nil || row.Status != "running" {
				t.Fatalf("expected retryable task, status=%s err=%v", row.Status, err)
			}
			if comments+completions+unread != 0 {
				t.Fatal("announced rolled-back work")
			}
			for _, relation := range []string{"comment", "inbox_item", "directed_issue_completion", "issue_notify_cursor", "issue_unread"} {
				if fx.f.Count(t, "SELECT count(*) FROM "+relation+" WHERE issue_id=$1", issue) != 0 {
					t.Fatalf("partial write to %s", relation)
				}
			}
			if err := testutil.ExecDDL(ctx, testPool, "DROP TRIGGER reject_synthesized_write ON "+table); err != nil {
				t.Fatal(err)
			}
			if won, err := finish(); !won || err != nil {
				t.Fatalf("retry: won=%v err=%v", won, err)
			}
			before := readTurnDeletionCursor(t, issue)
			if before.settled == "" || before.pending != "" {
				t.Fatalf("cursor=%+v", before)
			}
			if won, err := finish(); won || err != nil {
				t.Fatalf("duplicate: won=%v err=%v", won, err)
			}
			setNotificationPref(t, observer, inbox.SquadHandoffsPref, "all")
			for range 2 {
				if _, err := sweepPendingIssueNotifications(ctx, testPool, q, nil, bus); err != nil {
					t.Fatal(err)
				}
			}
			if rows := issueUnreadRows(t, issue); len(rows) != 1 || rows[target] != [2]string{"completed", task} {
				t.Fatalf("wrong unread attribution %v", rows)
			}
			if _, err := q.MarkIssueRead(ctx, db.MarkIssueReadParams{
				WorkspaceID: util.MustParseUUID(fx.f.WorkspaceID), UserID: util.MustParseUUID(target), IssueID: util.MustParseUUID(issue),
			}); err != nil {
				t.Fatal(err)
			}
			bus.Publish(completion)
			if comments != 1 || completions != 2 || unread != 1 || len(issueUnreadRows(t, issue)) != 0 || before != readTurnDeletionCursor(t, issue) {
				t.Fatalf("replay changed result: comments=%d completions (including replay)=%d unread=%d", comments, completions, unread)
			}
			if countInboxRowsByType(t, target, issue, "mentioned") != 1 || fx.f.Count(t, "SELECT count(*) FROM inbox_item WHERE issue_id=$1", issue) != 1 ||
				fx.f.Count(t, "SELECT count(*) FROM comment WHERE source_task_id=$1", task) != 1 {
				t.Fatal("expected exactly one result and one target Inbox item")
			}
		})
	}
}

// Existing subscriptions, opt-ins and mention preferences are evaluated
// before a direct mention subscribes a new member. Only one callback wins.
func TestTurnSettlement_SynthesizedResultAudience(t *testing.T) {
	ctx := t.Context()
	fx := newTurnSettlementFixture(t)
	bus := newTurnTestBus(t)
	q := db.New(testPool)
	issue := fx.f.Issue(t, "Completion audience")
	t.Cleanup(func() { cleanupInboxForIssue(t, issue) })
	for _, relation := range []string{"issue_notify_cursor", "issue_unread", "directed_issue_completion", "issue_completed_unread_retry"} {
		fx.f.Cleanup(t, "DELETE FROM "+relation+" WHERE issue_id=$1", issue)
	}
	member := func(name string, subscribed bool) string {
		email := "synthesized-" + name + "@multica.ai"
		id := createNotificationMember(t, email)
		t.Cleanup(func() { cleanupTestUser(t, email) })
		if subscribed {
			addTestSubscriber(t, issue, "member", id, "manual")
		}
		return id
	}
	target := member("target", true)
	muted := member("muted", true)
	newMuted := member("new", false)
	verbose := member("verbose", true)
	quiet := member("quiet", true)
	setNotificationPref(t, muted, "mentions", "muted")
	setNotificationPref(t, newMuted, "mentions", "muted")
	setNotificationPref(t, verbose, inbox.SquadHandoffsPref, "all")
	task := fx.f.Task(t, fx.workerA, testutil.Cols{"runtime_id": fx.onlineRuntime, "issue_id": issue, "status": "running", "started_at": time.Now().Add(-time.Minute)})
	svc := service.NewTaskService(q, testPool, nil, bus)
	body := "Review " + memberMention(target) + " " + memberMention(target) + " " + memberMention(muted) + " " + memberMention(newMuted)
	result, err := json.Marshal(map[string]string{"output": body})
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		won bool
		err error
	}
	out := make(chan outcome, 2)
	for range 2 {
		go func() {
			_, won, err := svc.CompleteTaskWithTransition(ctx, util.MustParseUUID(task), result, "", "", "", false, "", "")
			out <- outcome{won, err}
		}()
	}
	a, b := <-out, <-out
	if a.err != nil || b.err != nil || a.won == b.won {
		t.Fatalf("concurrent completion outcomes: %+v, %+v", a, b)
	}
	rows := issueUnreadRows(t, issue)
	if len(rows) != 4 {
		t.Fatalf("unread rows: %v", rows)
	}
	for _, id := range []string{target, muted, newMuted, verbose} {
		if rows[id] != [2]string{"completed", task} {
			t.Errorf("wrong unread attribution for %s: %v", id, rows[id])
		}
	}
	for id, kind := range map[string]string{target: "mentioned", muted: "new_comment", verbose: "new_comment"} {
		if countInboxRowsByType(t, id, issue, kind) != 1 {
			t.Errorf("expected a single %s for %s", kind, id)
		}
	}
	for _, id := range []string{newMuted, quiet} {
		if fx.f.Count(t, "SELECT count(*) FROM inbox_item WHERE issue_id=$1 AND recipient_id=$2", issue, id) != 0 {
			t.Errorf("unexpected Inbox for %s", id)
		}
	}
	if fx.f.Count(t, "SELECT count(*) FROM inbox_item WHERE issue_id=$1", issue) != 3 || fx.f.Count(t, "SELECT count(*) FROM comment WHERE source_task_id=$1", task) != 1 {
		t.Fatal("duplicate delivery")
	}
}
