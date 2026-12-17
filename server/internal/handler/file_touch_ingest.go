package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/multica-ai/multica/server/internal/middleware"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
	"github.com/multica-ai/multica/server/pkg/filetouch"
)

func (h *Handler) fileTouchCollectionEnabled() bool {
	return os.Getenv("MULTICA_FILE_TOUCHES_ENABLED") == "true"
}

// Bootstrap through an already authorized claim, using the registered owner
// rather than a caller-supplied daemon_id. PAT transcript reports alone never
// gain machine identity. Legacy machine MDTs remain supported on their daemon.
func fileEvidenceClaimCaller(ctx context.Context, runtime db.AgentRuntime) bool {
	if !runtime.DaemonID.Valid || runtime.DaemonID.String == "" {
		return false
	}
	if daemon := middleware.DaemonIDFromContext(ctx); daemon != "" {
		return daemon == runtime.DaemonID.String
	}
	return runtime.OwnerID.Valid && middleware.DaemonUserIDFromContext(ctx) == uuidToString(runtime.OwnerID)
}

func (h *Handler) fileTouchClaim(task db.AgentTaskQueue, runtime db.AgentRuntime, response AgentTaskResponse) filetouch.Claim {
	claim := filetouch.Claim{ProofVersion: filetouch.ProofVersion, WorkspaceID: response.WorkspaceID, ProjectID: response.ProjectID, RuntimeID: uuidToString(runtime.ID), DaemonID: runtime.DaemonID.String, Provider: runtime.Provider, DispatchedAt: task.DispatchedAt.Time.UTC().Format(time.RFC3339Nano)}
	for _, resource := range response.ProjectResources {
		if resource.ResourceType != "local_directory" || resource.BindingGeneration <= 0 {
			continue
		}
		var ref struct {
			Root   string `json:"local_path"`
			Daemon string `json:"daemon_id"`
			Mode   string `json:"execution_mode"`
		}
		if json.Unmarshal(resource.ResourceRef, &ref) != nil || ref.Daemon != claim.DaemonID || ref.Root == "" {
			continue
		}
		if ref.Mode == "" {
			ref.Mode = "in_place"
		}
		claim.Bindings = append(claim.Bindings, filetouch.Binding{ResourceID: resource.ID, Generation: resource.BindingGeneration, Root: ref.Root, DaemonID: ref.Daemon, Mode: ref.Mode})
	}
	return claim
}

// Only the authenticated machine identity can report execution evidence.
// PAT and JWT access to transcripts does not grant this capability.
func (h *Handler) RegisterTaskFileExecution(w http.ResponseWriter, r *http.Request) {
	task, ws, ok := h.requireDaemonTaskAccessWithWorkspace(w, r, chi.URLParam(r, "taskId"))
	if !ok {
		return
	}
	daemon := middleware.DaemonIDFromContext(r.Context())
	if daemon == "" || !filetouch.Ready(r.Context(), h.DB) {
		writeError(w, http.StatusServiceUnavailable, "file evidence unavailable")
		return
	}
	var execution filetouch.Execution
	decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16384))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&execution) != nil {
		writeError(w, 400, "invalid execution evidence")
		return
	}
	id, err := uuid.Parse(execution.ID)
	var claim filetouch.Claim
	if err != nil || id == uuid.Nil || json.Unmarshal(task.FileClaimSnapshot, &claim) != nil || claim.ProofVersion != filetouch.ProofVersion || claim.WorkspaceID != ws || claim.RuntimeID != uuidToString(task.RuntimeID) || claim.DaemonID != daemon || claim.DispatchedAt != execution.DispatchedAt || !filetouch.ValidExecution(execution) || task.Status != "running" {
		writeError(w, 409, "execution claim changed")
		return
	}
	selected := execution.ResourceID == ""
	for _, binding := range claim.Bindings {
		selected = selected || binding.ResourceID == execution.ResourceID
	}
	if !selected {
		writeError(w, 400, "invalid execution resource")
		return
	}
	ctx := r.Context()
	tx, err := h.TxStarter.Begin(ctx)
	if err != nil {
		writeError(w, 500, "failed to persist execution evidence")
		return
	}
	defer tx.Rollback(ctx)
	if _, err = tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL READ COMMITTED"); err != nil {
		writeError(w, 500, "failed to persist execution evidence")
		return
	}
	// Termination and purge update this row. Check eligibility in a fresh
	// statement after taking the lock, since either may have committed while
	// this request was waiting.
	var lockedID string
	err = tx.QueryRow(ctx, `SELECT t.id::text FROM agent_task_queue t WHERE t.id=$1 FOR SHARE OF t`, task.ID).Scan(&lockedID)
	if isNotFound(err) {
		writeError(w, 409, "execution claim changed")
		return
	}
	if err != nil {
		writeError(w, 500, "failed to persist execution evidence")
		return
	}

	var eligible, inserted bool
	err = tx.QueryRow(ctx, `WITH eligible AS (
 SELECT t.id,t.issue_id,t.runtime_id,t.dispatched_at,t.file_claim_snapshot
 FROM agent_task_queue t JOIN agent_runtime rt ON rt.id=t.runtime_id JOIN issue i ON i.id=t.issue_id
 WHERE t.id=$8 AND i.workspace_id=$2 AND t.status='running' AND t.transcript_purged_at IS NULL
   AND rt.daemon_id=$3 AND t.dispatched_at=$9 AND t.file_claim_snapshot=$10::jsonb
   AND t.issue_id=$11 AND t.runtime_id=$12
), inserted AS (
 INSERT INTO file_touch_execution
 (id,workspace_id,task_id,issue_id,runtime_id,daemon_id,dispatched_at,project_id,cwd,path_platform,selected_resource_id,claim_snapshot)
 SELECT $1,$2,id,issue_id,runtime_id,$3,dispatched_at,NULLIF($4,'')::uuid,$5,$6,NULLIF($7,'')::uuid,file_claim_snapshot
 FROM eligible
 ON CONFLICT (id) DO NOTHING
 RETURNING id
)
SELECT EXISTS (SELECT 1 FROM eligible), EXISTS (SELECT 1 FROM inserted)`,
		id.String(), ws, daemon, claim.ProjectID, execution.Cwd, execution.Platform, execution.ResourceID,
		lockedID, task.DispatchedAt, task.FileClaimSnapshot, task.IssueID, task.RuntimeID).Scan(&eligible, &inserted)
	if err != nil {
		writeError(w, 500, "failed to persist execution evidence")
		return
	}
	if !eligible {
		writeError(w, 409, "execution claim changed")
		return
	}
	if !inserted {
		// A new statement sees an identical concurrent INSERT even when
		// ON CONFLICT waited for it to commit.
		var same bool
		err = tx.QueryRow(ctx, `SELECT EXISTS (
 SELECT 1 FROM file_touch_execution e JOIN agent_runtime rt ON rt.id=e.runtime_id
 WHERE e.id=$1 AND e.workspace_id=$2 AND e.task_id=$3 AND e.daemon_id=$4 AND rt.daemon_id=$4
 AND e.dispatched_at=$5 AND e.cwd=$6 AND e.path_platform=$7 AND COALESCE(e.selected_resource_id::text,'')=$8
 AND e.claim_snapshot=$9::jsonb AND e.issue_id=$10 AND e.runtime_id=$11
 AND COALESCE(e.project_id::text,'')=$12
)`, id.String(), ws, lockedID, daemon, task.DispatchedAt, execution.Cwd, execution.Platform,
			execution.ResourceID, task.FileClaimSnapshot, task.IssueID, task.RuntimeID, claim.ProjectID).Scan(&same)
		if err != nil || !same {
			writeError(w, 409, "execution claim changed")
			return
		}
	}
	if err = tx.Commit(ctx); err != nil {
		writeError(w, 500, "failed to persist execution evidence")
		return
	}
	writeJSON(w, 200, map[string]string{"status": "ok"})
}

func (h *Handler) terminalFileTouchProof(ctx context.Context, task db.GetTaskMessageReportTargetRow, ws string, msg TaskMessageRequest, beforeTool string, beforeInput map[string]any, lossless bool) (filetouch.Integrity, string, string) {
	proof := filetouch.Integrity{}
	if msg.PathIntegrity != nil {
		proof = *msg.PathIntegrity
	}
	trusted := false
	executionID, sourceID := "", ""
	daemon := middleware.DaemonIDFromContext(ctx)
	if msg.Type == "tool_use" && daemon != "" && lossless && h.DB != nil && msg.PathIntegrity != nil {
		id, err := uuid.Parse(msg.FileExecutionID)
		if err == nil && id != uuid.Nil {
			var provider string
			err = h.DB.QueryRow(ctx, `SELECT e.claim_snapshot->>'provider' FROM file_touch_execution e
   JOIN agent_runtime rt ON rt.id=e.runtime_id
   JOIN agent_task_queue t ON t.id=e.task_id AND t.runtime_id=e.runtime_id
   WHERE e.id=$1 AND e.workspace_id=$2 AND e.task_id=$3 AND e.runtime_id=$4 AND e.daemon_id=$5
   AND e.dispatched_at=t.dispatched_at AND e.claim_snapshot=t.file_claim_snapshot AND rt.daemon_id=e.daemon_id`, id.String(), ws, uuidToString(task.ID), uuidToString(task.RuntimeID), daemon).Scan(&provider)
			trusted = err == nil && provider == proof.Provider
			if trusted {
				executionID = id.String()
				if msg.CallID == "" {
					sid, parseErr := uuid.Parse(msg.SourceEventID)
					if parseErr == nil && sid != uuid.Nil {
						sourceID = sid.String()
					}
				}
			}
		}
	}
	return filetouch.Transform(proof, beforeTool, beforeInput, msg.Tool, msg.Input, trusted), executionID, sourceID
}

// Avoid an untrusted tool name in coverage outputs.
func fileTouchTool(tool string) string {
	switch strings.TrimSpace(tool) {
	case "Write", "Edit", "MultiEdit", "patch_apply":
		return tool
	}
	return "unsupported"
}
