package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/analytics"
	"github.com/multica-ai/multica/server/internal/events"
	"github.com/multica-ai/multica/server/internal/handler"
	"github.com/multica-ai/multica/server/internal/realtime"
	"github.com/multica-ai/multica/server/internal/testutil"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/protocol"
)

const turnRaceTimeout = 15 * time.Second

func newTurnDeletionWorkspace(t *testing.T) *testutil.Fixture {
	t.Helper()
	root := workspaceFixture(t)
	workspace := root.Workspace(t, "Turn cursor deletion", "turn-cursor-"+uuid.NewString())
	root.Member(t, workspace, testUserID, "owner")
	return testutil.New(testPool, workspace, testUserID)
}

func newTurnDeletionIssue(t *testing.T, f *testutil.Fixture) string {
	t.Helper()
	issue := f.Issue(t, "Turn cursor deletion")
	f.Cleanup(t, "DELETE FROM issue_notify_cursor WHERE issue_id = $1", issue)
	f.Cleanup(t, "DELETE FROM issue_pending_report WHERE issue_id = $1", issue)
	f.Cleanup(t, "DELETE FROM issue_completed_unread_retry WHERE issue_id = $1", issue)
	f.Cleanup(t, "DELETE FROM directed_issue_completion WHERE issue_id = $1", issue)
	f.Cleanup(t, "DELETE FROM inbox_item WHERE issue_id = $1", issue)
	f.Cleanup(t, "DELETE FROM issue_unread WHERE issue_id = $1", issue)
	f.Cleanup(t, "DELETE FROM issue_subscriber WHERE issue_id = $1", issue)
	return issue
}

func turnDeletionEvents(t *testing.T, f *testutil.Fixture, issue string, settled bool) (events.Event, events.Event) {
	t.Helper()
	runtime := f.Runtime(t, "Turn cursor runtime")
	agent := f.Agent(t, "Turn cursor author", runtime)
	task := f.Task(t, agent, testutil.Cols{"issue_id": issue, "runtime_id": runtime, "status": "completed"})
	content := "Turn cursor outcome"
	if settled {
		content += " " + memberMention(testUserID)
	}
	comment := f.Comment(t, issue, content, testutil.Cols{
		"author_type": "agent", "author_id": agent, "source_task_id": task,
	})
	return events.Event{
			Type: protocol.EventCommentCreated, WorkspaceID: f.WorkspaceID,
			ActorID: agent, ActorType: "agent",
			Payload: map[string]any{
				"comment": handler.CommentResponse{
					ID: comment, IssueID: issue, AuthorType: "agent", AuthorID: agent,
					Content: content, Type: "comment", SourceTaskID: &task,
				},
				"issue_title": "Turn cursor deletion", "issue_status": "todo",
			},
		}, events.Event{
			Type: protocol.EventTaskCompleted, WorkspaceID: f.WorkspaceID, ActorType: "system",
			Payload: map[string]any{"issue_id": issue, "task_id": task, "agent_id": agent},
		}
}

type turnCursorState struct {
	workspace, pending, settled, snapshot string
}

func readTurnDeletionCursor(t *testing.T, issue string) turnCursorState {
	t.Helper()
	var state turnCursorState
	err := testPool.QueryRow(t.Context(), `
		SELECT workspace_id::text, COALESCE(pending_comment_id::text, ''),
		       COALESCE(last_settled_comment_id::text, ''), to_jsonb(c)::text
		FROM issue_notify_cursor c WHERE issue_id = $1
	`, issue).Scan(&state.workspace, &state.pending, &state.settled, &state.snapshot)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("read turn cursor: %v", err)
	}
	return state
}

func seedTurnDeletionCursor(t *testing.T, f *testutil.Fixture, issue string) turnCursorState {
	t.Helper()
	settled := f.Comment(t, issue, "Previous outcome")
	pending := f.Comment(t, issue, "Current outcome")
	f.Exec(t, `
		INSERT INTO issue_notify_cursor
		    (workspace_id, issue_id, last_settled_comment_id, settled_at, pending_comment_id, pending_since)
		VALUES ($1, $2, $3, now(), $4, now())
	`, f.WorkspaceID, issue, settled, pending)
	return readTurnDeletionCursor(t, issue)
}

// turnQueryGate pauses a real statement immediately after execution, while its
// transaction still owns its locks. It uses no test hooks in production code.
type turnQueryGate struct {
	match   string
	arrived chan int32
	resume  chan struct{}
	once    sync.Once
	testCtx context.Context
}

type turnQueryGateKey struct{}

func newTurnQueryGate(ctx context.Context, query string) *turnQueryGate {
	return &turnQueryGate{
		match: "-- name: " + query + " ", arrived: make(chan int32, 1),
		resume: make(chan struct{}), testCtx: ctx,
	}
}

func (g *turnQueryGate) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.HasPrefix(data.SQL, g.match) {
		return context.WithValue(ctx, turnQueryGateKey{}, true)
	}
	return ctx
}

func (g *turnQueryGate) TraceQueryEnd(ctx context.Context, conn *pgx.Conn, data pgx.TraceQueryEndData) {
	if ctx.Value(turnQueryGateKey{}) != true || data.Err != nil {
		return
	}
	select {
	case g.arrived <- int32(conn.PgConn().PID()):
	default:
	}
	select {
	case <-g.resume:
	case <-g.testCtx.Done():
	}
}

func (g *turnQueryGate) release() { g.once.Do(func() { close(g.resume) }) }

func awaitTurnStep[T any](t *testing.T, ctx context.Context, done <-chan T, step string) T {
	t.Helper()
	select {
	case result := <-done:
		return result
	case <-ctx.Done():
		t.Fatalf("timed out waiting for %s: %v", step, ctx.Err())
		var zero T
		return zero
	}
}

func turnRacePool(t *testing.T, app string, gate *turnQueryGate) *pgxpool.Pool {
	t.Helper()
	config := testPool.Config()
	config.ConnConfig.RuntimeParams["application_name"] = app
	config.ConnConfig.RuntimeParams["statement_timeout"] = "15000"
	config.ConnConfig.Tracer = gate
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func assertTurnQueryBlocked(t *testing.T, ctx context.Context, app, query string, blocker int32) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var waiter int32
		err := testPool.QueryRow(ctx, `
			SELECT pid FROM pg_stat_activity
			WHERE datname = current_database() AND application_name = $1
			  AND query LIKE $2 AND $3 = ANY(pg_blocking_pids(pid))
		`, app, "-- name: "+query+" %", blocker).Scan(&waiter)
		if err == nil {
			t.Logf("pg_blocking_pids(%d) contains %d while %s waits", waiter, blocker, query)
			return
		}
		if !errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("observe %s blocked by pid %d: %v", query, blocker, err)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("%s never waited on pid %d: %v", query, blocker, ctx.Err())
		case <-ticker.C:
		}
	}
}

type turnDeletionRoute struct {
	name, deleteLock, listenerLock string
}

func TestTurnSettlement_DeletedTargetCursor(t *testing.T) {
	routes := []turnDeletionRoute{
		{"issue", "LockIssueForDelete", "LockIssueNotifyIssue"},
		{"workspace", "LockWorkspaceForDelete", "LockIssueNotifyWorkspace"},
	}
	for _, route := range routes {
		for _, timing := range []string{"late", "delete-first", "writer-first"} {
			for _, mode := range []string{"pending", "settled"} {
				t.Run(route.name+"/"+timing+"/"+mode, func(t *testing.T) {
					testTurnDeletionTiming(t, route, timing, mode == "settled")
				})
			}
		}
	}
}

func testTurnDeletionTiming(t *testing.T, route turnDeletionRoute, timing string, settled bool) {
	t.Helper()
	f := newTurnDeletionWorkspace(t)
	issue := newTurnDeletionIssue(t, f)
	comment, complete := turnDeletionEvents(t, f, issue, settled)
	addTestSubscriber(t, issue, "member", testUserID, "manual")
	neighbor := newTurnDeletionWorkspace(t)
	neighborIssue := newTurnDeletionIssue(t, neighbor)
	before := seedTurnDeletionCursor(t, neighbor, neighborIssue)

	path := "/api/issues/" + issue
	if route.name == "workspace" {
		path = "/api/workspaces/" + f.WorkspaceID
	}
	upsert := "InsertPendingReport"
	if settled {
		upsert = "MarkIssueCommentSettled"
	}

	ctx, cancel := context.WithTimeout(t.Context(), turnRaceTimeout)
	defer cancel()
	deleteGate := newTurnQueryGate(ctx, route.deleteLock)
	writerGate := newTurnQueryGate(ctx, upsert)
	defer deleteGate.release()
	defer writerGate.release()
	deletePool, listenerPool := testPool, testPool
	if timing != "late" {
		deletePool = turnRacePool(t, "turn-cursor-delete", deleteGate)
		listenerPool = turnRacePool(t, "turn-cursor-writer", writerGate)
	}
	bus := newTurnTestBusWithPool(t, listenerPool)
	var unreadEvents atomic.Int32
	var deleted atomic.Bool
	bus.Subscribe(protocol.EventIssueUnreadChanged, func(e events.Event) {
		if payload, ok := e.Payload.(map[string]any); ok && payload["issue_id"] == issue && deleted.Load() {
			unreadEvents.Add(1)
		}
	})
	router := NewRouter(deletePool, realtime.NewHub(), events.New(), analytics.NoopClient{}, nil)
	req := httptest.NewRequestWithContext(ctx, http.MethodDelete, path, nil)
	req.Header.Set("Authorization", "Bearer "+testToken)
	req.Header.Set("X-Workspace-ID", f.WorkspaceID)
	var workers sync.WaitGroup
	t.Cleanup(workers.Wait)
	deleteDone := make(chan *httptest.ResponseRecorder, 1)
	startDelete := func() {
		workers.Go(func() {
			response := httptest.NewRecorder()
			router.ServeHTTP(response, req)
			deleteDone <- response
		})
	}
	writerDone := make(chan struct{}, 1)
	startWriter := func() {
		workers.Go(func() {
			bus.Publish(comment)
			if settled {
				bus.Publish(complete)
			}
			writerDone <- struct{}{}
		})
	}

	switch timing {
	case "late":
		seedTurnDeletionCursor(t, f, issue)
		f.Exec(t, `INSERT INTO issue_completed_unread_retry
			(issue_id, source_id, workspace_id, selected, target_user_ids, eligible_user_ids, next_attempt_at)
			VALUES ($1, $1, $2, false, '{}', ARRAY[$3::uuid], now() + interval '1 hour')`, issue, f.WorkspaceID, testUserID)
		f.Exec(t, `INSERT INTO directed_issue_completion
			(issue_id, completion_task_id, workspace_id, comment_id, agent_id, task_id, target_user_ids, eligible_user_ids)
			VALUES ($1, $1, $2, $1, $3, $1, ARRAY[$4::uuid], ARRAY[$4::uuid])`, issue, f.WorkspaceID, comment.ActorID, testUserID)
		startDelete()
	case "delete-first":
		writerGate.release()
		seedTurnDeletionCursor(t, f, issue)
		// Even an existing subscription now takes the issue lock before checking
		// for a conflict, so the full event waits in AddIssueSubscriber first.
		f.Exec(t, "INSERT INTO issue_subscriber (issue_id, user_type, user_id, reason) VALUES ($1, 'agent', $2, 'commenter')",
			issue, comment.ActorID)
		if settled {
			// Delivering a mention to the inbox can also lock the parent.
			// Muting it isolates the cursor lock while still settling the mention.
			f.Insert(t, "notification_preference", testutil.Cols{
				"workspace_id": f.WorkspaceID, "user_id": testUserID, "preferences": `{"mentions":"muted"}`,
			})
		}
		startDelete()
		deletePID := awaitTurnStep(t, ctx, deleteGate.arrived, route.deleteLock)
		startWriter()
		var notificationDone chan struct{}
		if route.name == "issue" {
			assertTurnQueryBlocked(t, ctx, "turn-cursor-writer", "AddIssueSubscriber", deletePID)
			// Exercise the notification listener independently to also verify
			// its cursor lock while the same issue deletion is in flight.
			notificationBus := events.New()
			registerNotificationListeners(notificationBus, listenerPool)
			notificationDone = make(chan struct{}, 1)
			workers.Go(func() {
				notificationBus.Publish(comment)
				notificationDone <- struct{}{}
			})
		}
		assertTurnQueryBlocked(t, ctx, "turn-cursor-writer", route.listenerLock, deletePID)
		deleteGate.release()
		awaitTurnStep(t, ctx, writerDone, "writer after deletion")
		if notificationDone != nil {
			awaitTurnStep(t, ctx, notificationDone, "notification listener after deletion")
		}
	case "writer-first":
		startWriter()
		writerPID := awaitTurnStep(t, ctx, writerGate.arrived, upsert)
		startDelete()
		assertTurnQueryBlocked(t, ctx, "turn-cursor-delete", route.deleteLock, writerPID)
		writerGate.release()
		awaitTurnStep(t, ctx, deleteGate.arrived, route.deleteLock)
		wantComment := comment.Payload.(map[string]any)["comment"].(handler.CommentResponse).ID
		state := readTurnDeletionCursor(t, issue)
		if settled {
			if state.workspace != f.WorkspaceID || state.pending != "" || state.settled != wantComment {
				t.Fatalf("committed cursor before delete cleanup: %+v", state)
			}
		} else {
			pending := pendingReports(t, issue)
			if len(pending) != 1 || pending[0] != wantComment {
				t.Fatalf("committed pending reports before delete cleanup: %v", pending)
			}
		}
		deleteGate.release()
		awaitTurnStep(t, ctx, writerDone, "writer after commit")
	}
	response := awaitTurnStep(t, ctx, deleteDone, "HTTP deletion")
	if response.Code != http.StatusNoContent {
		t.Fatalf("DELETE returned %d: %s", response.Code, response.Body.String())
	}
	deleted.Store(true)
	var issueExists, workspaceExists bool
	err := testPool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM issue WHERE id = $1),
		       EXISTS (SELECT 1 FROM workspace WHERE id = $2)
	`, issue, f.WorkspaceID).Scan(&issueExists, &workspaceExists)
	if err != nil || issueExists || workspaceExists != (route.name == "issue") {
		t.Fatalf("parents after DELETE: issue=%v workspace=%v err=%v", issueExists, workspaceExists, err)
	}
	assertEmpty := func(stage string) {
		t.Helper()
		if state := readTurnDeletionCursor(t, issue); state != (turnCursorState{}) {
			t.Errorf("%s: deleted target has a cursor row: %+v", stage, state)
		}
		if pending := pendingReports(t, issue); len(pending) != 0 {
			t.Errorf("%s: deleted target has pending reports: %v", stage, pending)
		}
		if n := f.Count(t, "SELECT count(*) FROM issue_unread WHERE issue_id = $1", issue); n != 0 {
			t.Errorf("%s: deleted target has %d unread rows", stage, n)
		}
		if n := f.Count(t, "SELECT count(*) FROM issue_completed_unread_retry WHERE issue_id = $1", issue); n != 0 {
			t.Errorf("%s: deleted target has %d completed unread retries", stage, n)
		}
		if n := f.Count(t, "SELECT count(*) FROM directed_issue_completion WHERE issue_id = $1", issue); n != 0 {
			t.Errorf("%s: deleted target has %d directed completion receipts", stage, n)
		}
		if route.name == "workspace" {
			if n := f.Count(t, "SELECT count(*) FROM issue_notify_cursor WHERE workspace_id = $1", f.WorkspaceID); n != 0 {
				t.Errorf("%s: deleted workspace has %d cursor rows", stage, n)
			}
		}
	}
	assertEmpty("after HTTP delete and any in-flight writer")
	bus.Publish(comment)
	assertEmpty("after late comment delivery")
	bus.Publish(comment)
	assertEmpty("after duplicate comment delivery")
	bus.Publish(complete)
	assertEmpty("after task completion")
	failed := complete
	failed.Type = protocol.EventTaskFailed
	bus.Publish(failed)
	assertEmpty("after task failure")
	if got := unreadEvents.Load(); got != 0 {
		t.Errorf("deleted target emitted %d unread events", got)
	}
	if got := readTurnDeletionCursor(t, neighborIssue); got != before {
		t.Fatalf("neighbor cursor changed: before %+v, after %+v", before, got)
	}
}

func TestTurnSettlement_CursorRejectsWrongWorkspace(t *testing.T) {
	for _, mode := range []string{"pending", "settled"} {
		t.Run(mode, func(t *testing.T) {
			f := newTurnDeletionWorkspace(t)
			wrong := newTurnDeletionWorkspace(t)
			issue := newTurnDeletionIssue(t, f)
			comment, complete := turnDeletionEvents(t, f, issue, mode == "settled")
			comment.WorkspaceID = wrong.WorkspaceID
			complete.WorkspaceID = wrong.WorkspaceID
			addTestSubscriber(t, issue, "member", testUserID, "manual")
			bus := newTurnTestBus(t)
			issueUUID, err := util.ParseUUID(issue)
			if err != nil {
				t.Fatal(err)
			}
			unreadEvents := 0
			bus.Subscribe(protocol.EventIssueUnreadChanged, func(e events.Event) {
				unreadEvents++
			})

			bus.Publish(comment)
			if got := readTurnDeletionCursor(t, issue); got != (turnCursorState{}) {
				t.Fatalf("wrong workspace created a cursor: %+v", got)
			}
			before := seedTurnDeletionCursor(t, f, issue)
			bus.Publish(comment)
			bus.Publish(complete)
			failed := complete
			failed.Type = protocol.EventTaskFailed
			bus.Publish(failed)
			// The sweep uses the cursor workspace to authorize the unread write.
			markIssueUnreadForComment(t.Context(), testPool, bus, db.New(testPool), wrong.WorkspaceID, issueUUID, db.Comment{
				AuthorID: optionalUUID(comment.ActorID),
			})
			if rows := issueUnreadRows(t, issue); len(rows) != 0 || unreadEvents != 0 {
				t.Fatalf("wrong workspace wrote unread rows or published an event: %v, %d", rows, unreadEvents)
			}
			if got := readTurnDeletionCursor(t, issue); got != before {
				t.Fatalf("wrong workspace changed a cursor: before %+v, after %+v", before, got)
			}
		})
	}
}

func TestTurnSettlement_SweepDoesNotSettleReplacedPendingTurn(t *testing.T) {
	f := newTurnDeletionWorkspace(t)
	issue := newTurnDeletionIssue(t, f)
	seedTurnDeletionCursor(t, f, issue)
	scanned := readTurnDeletionCursor(t, issue)
	cutoff := time.Now().Add(-time.Hour)
	f.Exec(t, "UPDATE issue_notify_cursor SET pending_since = $2 WHERE issue_id = $1",
		issue, cutoff.Add(-time.Minute))

	// The scan saw an overdue cursor. A replacement committed before the
	// sweeper could lock the issue, so the scan's grace decision is obsolete.
	pending, _ := turnDeletionEvents(t, f, issue, false)
	comment := pending.Payload.(map[string]any)["comment"].(handler.CommentResponse)
	f.Exec(t, "UPDATE issue_notify_cursor SET pending_comment_id = $2, pending_since = now() WHERE issue_id = $1",
		issue, comment.ID)
	live := readTurnDeletionCursor(t, issue)
	issueID, err := util.ParseUUID(issue)
	if err != nil {
		t.Fatal(err)
	}
	scan := &db.IssueNotifyCursor{PendingCommentID: optionalUUID(scanned.pending), PendingSince: pgtype.Timestamptz{Time: cutoff.Add(-time.Minute), Valid: true}}
	result, err := settleScannedReports(t.Context(), testPool, db.New(testPool), newTurnTestBus(t),
		f.WorkspaceID, issueID, pgtype.UUID{}, scan)
	if err != nil || result.delivered != 0 {
		t.Fatalf("stale sweep must leave the replacement pending, got %v, %v", result, err)
	}
	if after := readTurnDeletionCursor(t, issue); after != live {
		t.Fatalf("stale sweep changed the cursor: before %+v, after %+v", live, after)
	}
	scan.PendingCommentID = optionalUUID(live.pending)
	result, err = settleScannedReports(t.Context(), testPool, db.New(testPool), newTurnTestBus(t),
		f.WorkspaceID, issueID, pgtype.UUID{}, scan)
	if err != nil || result.delivered != 0 {
		t.Fatalf("overdue scan must not settle the same comment after a timestamp refresh, got %v, %v", result, err)
	}
	if after := readTurnDeletionCursor(t, issue); after != live {
		t.Fatalf("overdue scan changed a refreshed cursor: before %+v, after %+v", live, after)
	}
}
