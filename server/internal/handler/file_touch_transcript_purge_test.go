package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/multica-ai/multica/server/internal/middleware"
	"github.com/multica-ai/multica/server/internal/service"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/filetouch"
)

type fileEvidenceTxStarter struct {
	txStarter
	beforeRow    func(context.Context, uint32)
	beforeCommit func(context.Context, uint32)
	rejectCommit bool
}

type fileEvidenceBackfillPool struct {
	*pgxpool.Pool
	starter fileEvidenceTxStarter
}

func (p fileEvidenceBackfillPool) Begin(ctx context.Context) (pgx.Tx, error) {
	return p.starter.Begin(ctx)
}

func (s fileEvidenceTxStarter) Begin(ctx context.Context) (pgx.Tx, error) {
	tx, err := s.txStarter.Begin(ctx)
	if err != nil {
		return nil, err
	}
	return fileEvidenceTx{Tx: tx, beforeRow: s.beforeRow, beforeCommit: s.beforeCommit, rejectCommit: s.rejectCommit}, nil
}

type fileEvidenceTx struct {
	pgx.Tx
	beforeRow    func(context.Context, uint32)
	beforeCommit func(context.Context, uint32)
	rejectCommit bool
}

func (tx fileEvidenceTx) QueryRow(ctx context.Context, query string, args ...any) pgx.Row {
	if tx.beforeRow != nil && (strings.Contains(query, "FOR SHARE OF t") ||
		strings.Contains(query, "-- name: MarkTaskTranscriptPurged")) {
		tx.beforeRow(ctx, tx.Conn().PgConn().PID())
	}
	return tx.Tx.QueryRow(ctx, query, args...)
}

func (tx fileEvidenceTx) Commit(ctx context.Context) error {
	if tx.beforeCommit != nil {
		tx.beforeCommit(ctx, tx.Conn().PgConn().PID())
	}
	if tx.rejectCommit {
		return errors.New("fixture: reject purge commit")
	}
	return tx.Tx.Commit(ctx)
}

type fileEvidenceGate struct {
	arrived chan uint32
	resume  chan struct{}
}

func newFileEvidenceGate() fileEvidenceGate {
	return fileEvidenceGate{make(chan uint32, 1), make(chan struct{})}
}

func (g fileEvidenceGate) wait(ctx context.Context, pid uint32) {
	g.arrived <- pid
	select {
	case <-g.resume:
	case <-ctx.Done():
	}
}

func awaitFileEvidence[T any](t *testing.T, ctx context.Context, result <-chan T) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-ctx.Done():
		t.Fatal(ctx.Err())
		var zero T
		return zero
	}
}

func requireFileEvidenceBlocked(t *testing.T, ctx context.Context, waiter, blocker uint32) {
	t.Helper()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := testPool.QueryRow(ctx, `SELECT $1::int = ANY(pg_blocking_pids($2::int))`, int32(blocker), int32(waiter)).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			t.Logf("confirmed pg_blocking_pids: waiter=%d blocker=%d", waiter, blocker)
			return
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			t.Fatalf("waiter=%d was never blocked by %d: %v", waiter, blocker, ctx.Err())
		}
	}
}

func callFileExecution(ctx context.Context, h *Handler, f touchFixture, id, cwd string) *httptest.ResponseRecorder {
	execution := filetouch.Execution{
		ID: id, DispatchedAt: f.claim.DispatchedAt, Cwd: cwd, Platform: "windows", ResourceID: f.resource,
	}
	req := newRequest(http.MethodPost, "/file-executions", execution)
	req = withURLParam(req.WithContext(f.daemonContext(ctx)), "taskId", f.task)
	rec := httptest.NewRecorder()
	h.RegisterTaskFileExecution(rec, req)
	return rec
}

func callFileTouchPurge(ctx context.Context, h *Handler, taskID string) *httptest.ResponseRecorder {
	req := asUser(newRequest(http.MethodDelete, "/api/tasks/"+taskID+"/messages", nil), testUserID)
	req = withURLParam(req.WithContext(middleware.SetMemberContext(ctx, testWorkspaceID, db.Member{})), "taskId", taskID)
	rec := httptest.NewRecorder()
	h.PurgeTaskTranscript(rec, req)
	return rec
}

func fileEvidenceHTTP(t *testing.T, rec *httptest.ResponseRecorder, expected int) {
	t.Helper()
	if rec.Code != expected {
		t.Fatalf("HTTP %d, want %d: %s", rec.Code, expected, rec.Body.String())
	}
	t.Logf("HTTP %d", rec.Code)
}

func seedTranscriptWithFileTouches(t *testing.T) touchFixture {
	t.Helper()
	f := seedFileTouchFixture(t)
	ctx := context.Background()
	req := withURLParam(newRequest(http.MethodPost, "/messages", map[string]any{"messages": []any{
		map[string]any{
			"seq": 1, "type": "tool_use", "tool": "Write", "call_id": uuid.NewString(),
			"input": map[string]string{"file_path": "safe.txt"}, "file_execution_id": f.execution,
			"path_integrity": filetouch.Integrity{ProofVersion: 1, Provider: "claude",
				Slots: []filetouch.Slot{{Slot: "file_path", State: filetouch.Verified}}},
		},
	}}), "taskId", f.task)
	req = req.WithContext(f.daemonContext(req.Context()))
	rec := httptest.NewRecorder()
	testHandler.ReportTaskMessages(rec, req)
	fileEvidenceHTTP(t, rec, http.StatusOK)
	preview, err := service.PreviewFileTouchRun(ctx, testPool, testWorkspaceID, f.task, "")
	if err != nil {
		t.Fatal(err)
	}
	plan := service.FileTouchBackfillPlan{
		WorkspaceID: testWorkspaceID, ProofVersion: 1, ExtractorVersion: filetouch.ExtractorVersion,
		Runs: []service.FileTouchBackfillRun{preview},
	}
	if err := service.ApplyFileTouchBackfill(ctx, testPool, plan); err != nil {
		t.Fatal(err)
	}
	for table, snapshot := range snapshotFileEvidence(t, ctx, f.task) {
		if snapshot == "[]" {
			t.Fatalf("fixture left %s empty", table)
		}
	}
	return f
}

func snapshotFileEvidence(t *testing.T, ctx context.Context, taskID string) map[string]string {
	t.Helper()
	tables := map[string]string{
		"task_message": "task_id", "file_touch_execution": "task_id",
		"issue_file_touch_pending": "run_id", "issue_file_touch_event": "run_id",
		"issue_file_touches": "run_id", "issue_file_touch_backfill": "run_id",
	}
	snapshots := make(map[string]string, len(tables))
	for table, column := range tables {
		var snapshot string
		err := testPool.QueryRow(ctx, `SELECT COALESCE(jsonb_agg(to_jsonb(r) ORDER BY to_jsonb(r)::text), '[]')::text
 FROM `+table+` r WHERE r.`+column+`=$1`, taskID).Scan(&snapshot)
		if err != nil {
			t.Fatal(err)
		}
		snapshots[table] = snapshot
	}
	return snapshots
}

func TestRegisterTaskFileExecutionSerializesWithTranscriptPurge(t *testing.T) {
	requireFileTouchIntegration(t)
	setUp := func(t *testing.T) (context.Context, touchFixture, func()) {
		t.Helper()
		target, control := seedTranscriptWithFileTouches(t), seedTranscriptWithFileTouches(t)
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		t.Cleanup(cancel)
		controlBefore := snapshotFileEvidence(t, ctx, control.task)
		return ctx, target, func() {
			t.Helper()
			for table, snapshot := range snapshotFileEvidence(t, ctx, target.task) {
				if snapshot != "[]" {
					t.Errorf("target has rows in %s after purge", table)
				}
			}
			if !reflect.DeepEqual(controlBefore, snapshotFileEvidence(t, ctx, control.task)) {
				t.Fatal("purge altered the independent control run")
			}
			t.Log("target six tables empty; control six table snapshots equal")
		}
	}
	const cwd = `C:\fixture`
	t.Run("registration commits before purge", func(t *testing.T) {
		ctx, target, check := setUp(t)
		registerGate := newFileEvidenceGate()
		h := *testHandler
		h.TxStarter = fileEvidenceTxStarter{txStarter: h.TxStarter, beforeCommit: registerGate.wait}
		id := uuid.NewString()
		registered := make(chan *httptest.ResponseRecorder, 1)
		go func() { registered <- callFileExecution(ctx, &h, target, id, cwd) }()
		registrationPID := awaitFileEvidence(t, ctx, registerGate.arrived)

		terminal, err := testPool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		terminalPID := terminal.Conn().PgConn().PID()
		terminated := make(chan error, 1)
		go func() {
			defer terminal.Rollback(ctx)
			_, err := terminal.Exec(ctx, `UPDATE agent_task_queue SET status='completed', completed_at=now() WHERE id=$1`, target.task)
			if err == nil {
				err = terminal.Commit(ctx)
			}
			terminated <- err
		}()
		requireFileEvidenceBlocked(t, ctx, terminalPID, registrationPID)
		close(registerGate.resume)
		fileEvidenceHTTP(t, awaitFileEvidence(t, ctx, registered), http.StatusOK)
		if dbfx.Count(t, `SELECT count(*) FROM file_touch_execution WHERE id=$1`, id) != 1 {
			t.Fatal("committed evidence missing")
		}
		if err := awaitFileEvidence(t, ctx, terminated); err != nil {
			t.Fatal(err)
		}
		rec := callFileTouchPurge(ctx, testHandler, target.task)
		fileEvidenceHTTP(t, rec, http.StatusOK)
		var first, second TaskTranscriptPurgeResponse
		if err := json.Unmarshal(rec.Body.Bytes(), &first); err != nil || first.MessagesDeleted != 1 || first.TranscriptPurgedBy != testUserID {
			t.Fatalf("first purge: %+v, %v", first, err)
		}
		rec = callFileTouchPurge(ctx, testHandler, target.task)
		fileEvidenceHTTP(t, rec, http.StatusOK)
		if err := json.Unmarshal(rec.Body.Bytes(), &second); err != nil || second.MessagesDeleted != 0 ||
			second.TranscriptPurgedAt != first.TranscriptPurgedAt || second.TranscriptPurgedBy != first.TranscriptPurgedBy {
			t.Fatalf("repeat purge: %+v, %v", second, err)
		}
		fileEvidenceHTTP(t, callFileExecution(ctx, testHandler, target, uuid.NewString(), cwd), http.StatusConflict)
		fileEvidenceHTTP(t, callFileExecution(ctx, testHandler, target, id, cwd), http.StatusConflict)
		check()
	})
	t.Run("purge commits before registration takes lock", func(t *testing.T) {
		ctx, target, check := setUp(t)
		registerGate, purgeGate := newFileEvidenceGate(), newFileEvidenceGate()
		registrationHandler, purgeHandler := *testHandler, *testHandler
		registrationHandler.TxStarter = fileEvidenceTxStarter{txStarter: registrationHandler.TxStarter, beforeRow: registerGate.wait}
		purgeHandler.TxStarter = fileEvidenceTxStarter{txStarter: purgeHandler.TxStarter, beforeCommit: purgeGate.wait}
		registered, purged := make(chan *httptest.ResponseRecorder, 1), make(chan *httptest.ResponseRecorder, 1)
		id := uuid.NewString()
		go func() { registered <- callFileExecution(ctx, &registrationHandler, target, id, cwd) }()
		registrationPID := awaitFileEvidence(t, ctx, registerGate.arrived)
		finishTask(t, target.task)
		go func() { purged <- callFileTouchPurge(ctx, &purgeHandler, target.task) }()
		purgePID := awaitFileEvidence(t, ctx, purgeGate.arrived)
		close(registerGate.resume)
		requireFileEvidenceBlocked(t, ctx, registrationPID, purgePID)
		close(purgeGate.resume)
		fileEvidenceHTTP(t, awaitFileEvidence(t, ctx, purged), http.StatusOK)
		fileEvidenceHTTP(t, awaitFileEvidence(t, ctx, registered), http.StatusConflict)
		check()
	})
	t.Run("idempotent replay and conflicting payload", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		t.Cleanup(cancel)
		target := seedFileTouchFixture(t)
		before := snapshotFileEvidence(t, ctx, target.task)["file_touch_execution"]
		fileEvidenceHTTP(t, callFileExecution(ctx, testHandler, target, target.execution, cwd), http.StatusOK)
		fileEvidenceHTTP(t, callFileExecution(ctx, testHandler, target, target.execution, cwd), http.StatusOK)
		fileEvidenceHTTP(t, callFileExecution(ctx, testHandler, target, target.execution, `C:\fixture\alternate`), http.StatusConflict)
		if dbfx.Count(t, `SELECT count(*) FROM file_touch_execution WHERE id=$1`, target.execution) != 1 ||
			before != snapshotFileEvidence(t, ctx, target.task)["file_touch_execution"] {
			t.Fatal("replay or collision changed the original evidence")
		}
	})
}

func TestPurgeTaskTranscript_RollsBackFileEvidenceAndOutput(t *testing.T) {
	requireFileTouchIntegration(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	target := seedTranscriptWithFileTouches(t)
	var id string
	dbfx.QueryRow(t, `SELECT agent_id FROM agent_task_queue WHERE id=$1`, target.task).Scan(&id)
	autopilotTask := createAutopilotRunOnlyTask(t, id)
	dbfx.Exec(t, `UPDATE agent_task_queue SET autopilot_run_id=(
 SELECT autopilot_run_id FROM agent_task_queue WHERE id=$2
) WHERE id=$1`, target.task, autopilotTask)
	dbfx.Exec(t, `UPDATE autopilot_run SET result='{"output":"synthetic autopilot tail"}'::jsonb
 WHERE id=(SELECT autopilot_run_id FROM agent_task_queue WHERE id=$1)`, target.task)
	finishTask(t, target.task)
	before := snapshotFileEvidence(t, ctx, target.task)

	h := *testHandler
	h.TxStarter = fileEvidenceTxStarter{txStarter: h.TxStarter, rejectCommit: true}
	fileEvidenceHTTP(t, callFileTouchPurge(ctx, &h, target.task), http.StatusInternalServerError)
	if !reflect.DeepEqual(before, snapshotFileEvidence(t, ctx, target.task)) {
		t.Fatal("failed purge changed persisted messages or file evidence")
	}
	var intact bool
	dbfx.QueryRow(t, `SELECT q.transcript_purged_at IS NULL AND q.transcript_purged_by IS NULL
 AND q.result ? 'output' AND a.result->>'output' = 'synthetic autopilot tail'
 FROM agent_task_queue q JOIN autopilot_run a ON a.id=q.autopilot_run_id WHERE q.id=$1`, target.task).Scan(&intact)
	if !intact {
		t.Fatal("failed purge changed audit fields, task output, or autopilot output")
	}
}

func TestPurgeTaskTranscript_SerializesFileTouchWorkers(t *testing.T) {
	requireFileTouchIntegration(t)
	for _, worker := range []string{"projector", "backfill"} {
		for _, purgeFirst := range []bool{false, true} {
			order := "worker commits first"
			if purgeFirst {
				order = "purge commits first"
			}
			t.Run(worker+"/"+order, func(t *testing.T) {
				target, control := seedTranscriptWithFileTouches(t), seedTranscriptWithFileTouches(t)
				ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
				defer cancel()
				finishTask(t, target.task)
				dbfx.Exec(t, "UPDATE issue_file_touch_pending SET completed=false WHERE run_id=$1", target.task)
				dbfx.Exec(t, "UPDATE issue_file_touch_backfill SET completed=false, checkpoint=NULL WHERE run_id=$1", target.task)
				controlBefore := snapshotFileEvidence(t, ctx, control.task)
				preview, err := service.PreviewFileTouchRun(ctx, testPool, testWorkspaceID, target.task, "")
				if err != nil {
					t.Fatal(err)
				}
				plan := service.FileTouchBackfillPlan{
					WorkspaceID: testWorkspaceID, ProofVersion: filetouch.ProofVersion,
					ExtractorVersion: filetouch.ExtractorVersion, Runs: []service.FileTouchBackfillRun{preview},
				}
				runWorker := func(starter fileEvidenceTxStarter, wantProjected int) error {
					if worker == "backfill" {
						return service.ApplyFileTouchBackfill(ctx, fileEvidenceBackfillPool{testPool, starter}, plan)
					}
					n, err := service.ProjectPendingFileTouches(ctx, starter)
					if err == nil && n != wantProjected {
						return fmt.Errorf("projected %d messages, want %d", n, wantProjected)
					}
					return err
				}
				workerGate, purgeGate := newFileEvidenceGate(), newFileEvidenceGate()
				workerTx := fileEvidenceTxStarter{txStarter: testPool}
				purger := *testHandler
				purger.TxStarter = fileEvidenceTxStarter{txStarter: testPool, beforeCommit: purgeGate.wait}
				workerResult := make(chan error, 1)
				purgeResult := make(chan *httptest.ResponseRecorder, 1)
				if !purgeFirst {
					workerTx.beforeCommit = workerGate.wait
					go func() { workerResult <- runWorker(workerTx, 1) }()
					workerPID := awaitFileEvidence(t, ctx, workerGate.arrived)
					purger.TxStarter = fileEvidenceTxStarter{txStarter: testPool, beforeRow: purgeGate.wait}
					go func() { purgeResult <- callFileTouchPurge(ctx, &purger, target.task) }()
					purgePID := awaitFileEvidence(t, ctx, purgeGate.arrived)
					close(purgeGate.resume)
					requireFileEvidenceBlocked(t, ctx, purgePID, workerPID)
					close(workerGate.resume)
				} else if worker == "backfill" {
					workerTx.beforeRow = workerGate.wait
					go func() { workerResult <- runWorker(workerTx, 0) }()
					workerPID := awaitFileEvidence(t, ctx, workerGate.arrived)
					go func() { purgeResult <- callFileTouchPurge(ctx, &purger, target.task) }()
					purgePID := awaitFileEvidence(t, ctx, purgeGate.arrived)
					close(workerGate.resume)
					requireFileEvidenceBlocked(t, ctx, workerPID, purgePID)
					close(purgeGate.resume)
				} else {
					go func() { purgeResult <- callFileTouchPurge(ctx, &purger, target.task) }()
					awaitFileEvidence(t, ctx, purgeGate.arrived)
					if err := runWorker(workerTx, 0); err != nil {
						t.Fatal(err)
					}
					t.Log("projector skipped the run while purge held its task lock")
					close(purgeGate.resume)
					workerResult <- nil
				}
				if err := awaitFileEvidence(t, ctx, workerResult); err != nil {
					t.Fatal(err)
				}
				fileEvidenceHTTP(t, awaitFileEvidence(t, ctx, purgeResult), http.StatusOK)
				for table, snapshot := range snapshotFileEvidence(t, ctx, target.task) {
					if snapshot != "[]" {
						t.Errorf("target has rows in %s after purge", table)
					}
				}
				if !reflect.DeepEqual(controlBefore, snapshotFileEvidence(t, ctx, control.task)) {
					t.Fatal("worker or purge altered the independent control run")
				}
				t.Log("target six tables empty; control six table snapshots equal")
			})
		}
	}
}
