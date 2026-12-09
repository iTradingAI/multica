package handler

import (
	"context"
	"net/http"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/testutil"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func TestIssueDeletionPermissions(t *testing.T) {
	for _, tc := range []struct {
		name, role, actor, creator string
		allowed                    bool
	}{
		{"member deletes own", "member", "member", "self", true},
		{"member denied others", "member", "member", "other", false},
		{"member deletes own agent issue", "member", "member", "owned-agent", true},
		{"member denied other agent issue", "member", "member", "other-agent", false},
		{"owner deletes others", "owner", "member", "other", true},
		{"admin deletes others", "admin", "member", "other", true},
		{"agent deletes own", "member", "agent", "owned-agent", true},
		{"agent denied human issue", "owner", "agent", "self", false},
		{"agent denied sibling issue", "owner", "agent", "other-agent", false},
		{"member denied missing agent", "member", "member", "missing-agent", false},
		{"admin deletes missing agent issue", "admin", "member", "missing-agent", true},
	} {
		for _, batch := range []bool{false, true} {
			t.Run(tc.name+"/batch="+strconv.FormatBool(batch), func(t *testing.T) {
				ws := dbfx.Workspace(t, "deletion permissions", "delete-"+uuid.NewString())
				dbfx.Member(t, ws, testUserID, tc.role)
				agent := dbfx.Agent(t, "own agent", "", testutil.Cols{"workspace_id": ws})
				other := dbfx.User(t, "Other", "delete-"+uuid.NewString()+"@example.test")
				otherAgent := dbfx.Agent(t, "other agent", "", testutil.Cols{"workspace_id": ws, "owner_id": other})
				creatorType, creatorID := "member", testUserID
				switch tc.creator {
				case "other":
					creatorID = other
				case "owned-agent":
					creatorType, creatorID = "agent", agent
				case "other-agent":
					creatorType, creatorID = "agent", otherAgent
				case "missing-agent":
					creatorType, creatorID = "agent", "00000000-0000-4000-8000-000000000001"
				}
				id := dbfx.Issue(t, "delete target", testutil.Cols{"workspace_id": ws, "creator_type": creatorType, "creator_id": creatorID})
				req := withURLParam(newRequest(http.MethodDelete, "/api/issues/"+id, nil), "id", id)
				req.Header.Set("X-Workspace-ID", ws)
				if tc.actor == "agent" {
					req.Header.Set("X-Actor-Source", "task_token")
					req.Header.Set("X-Agent-ID", agent)
				}
				handler := testHandler.DeleteIssue
				if batch {
					req = newRequest(http.MethodPost, "/api/issues/batch-delete", map[string]any{"issue_ids": []string{id}})
					req.Header.Set("X-Workspace-ID", ws)
					if tc.actor == "agent" {
						req.Header.Set("X-Actor-Source", "task_token")
						req.Header.Set("X-Agent-ID", agent)
					}
					handler = testHandler.BatchDeleteIssues
				}
				want := http.StatusForbidden
				if tc.allowed {
					want = http.StatusNoContent
					if batch {
						want = http.StatusOK
					}
				}
				testutil.Call(t, handler, req).Want(want)
				count := dbfx.Count(t, "SELECT count(*) FROM issue WHERE id=$1", id)
				if (count == 0) != tc.allowed {
					t.Fatalf("remaining issues = %d, allowed = %v", count, tc.allowed)
				}
			})
		}
	}
}

func TestIssueDeletionBatchRejectsBeforeCancellingRuns(t *testing.T) {
	ws := dbfx.Workspace(t, "batch deletion", "delete-"+uuid.NewString())
	dbfx.Member(t, ws, testUserID, "member")
	other := dbfx.User(t, "Other", "delete-"+uuid.NewString()+"@example.test")
	owned := dbfx.Issue(t, "owned", testutil.Cols{"workspace_id": ws})
	denied := dbfx.Issue(t, "denied", testutil.Cols{"workspace_id": ws, "creator_id": other})
	runtime := dbfx.Runtime(t, "batch runtime", testutil.Cols{"workspace_id": ws})
	agent := dbfx.Agent(t, "batch agent", runtime, testutil.Cols{"workspace_id": ws})
	task := dbfx.Task(t, agent, testutil.Cols{"issue_id": owned, "runtime_id": runtime})
	req := newRequest(http.MethodPost, "/api/issues/batch-delete", map[string]any{"issue_ids": []string{owned, denied}})
	req.Header.Set("X-Workspace-ID", ws)
	testutil.Call(t, testHandler.BatchDeleteIssues, req).Want(http.StatusForbidden)
	if n := dbfx.Count(t, "SELECT count(*) FROM issue WHERE id = ANY($1::uuid[])", []string{owned, denied}); n != 2 {
		t.Fatalf("remaining issues = %d", n)
	}
	var status string
	dbfx.QueryRow(t, "SELECT status FROM agent_task_queue WHERE id=$1", task).Scan(&status)
	if status != "queued" {
		t.Fatalf("denied batch changed run to %s", status)
	}
	// Once the unauthorized entry is removed, the same endpoint remains usable.
	req = newRequest(http.MethodPost, "/api/issues/batch-delete", map[string]any{"issue_ids": []string{owned}})
	req.Header.Set("X-Workspace-ID", ws)
	testutil.Call(t, testHandler.BatchDeleteIssues, req).Want(http.StatusOK)
}

func TestIssueDeletionCursorIsWorkspaceScoped(t *testing.T) {
	targetWS := dbfx.Workspace(t, "Cursor target", "cursor-"+uuid.NewString())
	neighborWS := dbfx.Workspace(t, "Cursor neighbor", "cursor-"+uuid.NewString())
	dbfx.Member(t, targetWS, testUserID, "owner")
	dbfx.Member(t, neighborWS, testUserID, "owner")
	target := dbfx.Issue(t, "Cursor target", testutil.Cols{"workspace_id": targetWS})
	neighbor := dbfx.Issue(t, "Cursor neighbor", testutil.Cols{"workspace_id": neighborWS})
	targetComment, neighborComment := uuid.NewString(), uuid.NewString()
	for _, fixture := range []struct{ issue, workspace, comment string }{
		{target, targetWS, targetComment}, {neighbor, neighborWS, neighborComment},
	} {
		dbfx.Exec(t, "INSERT INTO issue_notify_cursor (issue_id, workspace_id, last_settled_comment_id) VALUES ($1, $2, $3)",
			fixture.issue, fixture.workspace, fixture.comment)
	}
	t.Cleanup(func() {
		_, _ = testPool.Exec(context.Background(), "DELETE FROM issue_notify_cursor WHERE issue_id IN ($1, $2)", target, neighbor)
	})
	assertCursor := func(issue, workspace, wantComment string) {
		t.Helper()
		var got string
		dbfx.QueryRow(t, "SELECT last_settled_comment_id FROM issue_notify_cursor WHERE issue_id = $1 AND workspace_id = $2",
			issue, workspace).Scan(&got)
		if got != wantComment {
			t.Fatalf("settled cursor = %q, want %q", got, wantComment)
		}
	}

	if err := testHandler.Queries.DeleteIssue(t.Context(), db.DeleteIssueParams{ID: parseUUID(target), WorkspaceID: parseUUID(neighborWS)}); err != nil {
		t.Fatalf("wrong workspace query: %v", err)
	}
	req := withURLParam(newRequest(http.MethodDelete, "/api/issues/"+target, nil), "id", target)
	req.Header.Set("X-Workspace-ID", neighborWS)
	testutil.Call(t, testHandler.DeleteIssue, req).Want(http.StatusNotFound)
	assertCursor(target, targetWS, targetComment)

	req = withURLParam(newRequest(http.MethodDelete, "/api/issues/"+target, nil), "id", target)
	req.Header.Set("X-Workspace-ID", targetWS)
	testutil.Call(t, testHandler.DeleteIssue, req).Want(http.StatusNoContent)
	if count := dbfx.Count(t, "SELECT count(*) FROM issue_notify_cursor WHERE issue_id = $1", target); count != 0 {
		t.Fatalf("target issue cursors = %d, want 0", count)
	}
	assertCursor(neighbor, neighborWS, neighborComment)
}
