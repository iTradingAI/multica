package service

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/multica-ai/multica/server/internal/util"
	db "github.com/multica-ai/multica/server/pkg/db/generated"
)

func threadRootID(ctx context.Context, q *db.Queries, wsUUID pgtype.UUID, c db.Comment) pgtype.UUID {
	if !c.ParentID.Valid {
		return c.ID
	}
	root, err := q.GetThreadRoot(ctx, db.GetThreadRootParams{
		CommentID:   c.ID,
		WorkspaceID: wsUUID,
	})
	if err != nil {
		return c.ParentID
	}
	return root.ID
}

func uuidSliceContains(ids []pgtype.UUID, target pgtype.UUID) bool {
	if !target.Valid {
		return false
	}
	for _, id := range ids {
		if id == target {
			return true
		}
	}
	return false
}

// StrictSameCommentThread reports whether two comments belong to the same
// reply thread (either the same comment, one replying in the other's thread,
// or both replying under the same root comment). Two distinct top-level
// comments (both parent_id IS NULL with different IDs) are independent tracks
// and return false.
func StrictSameCommentThread(ctx context.Context, q *db.Queries, wsUUID pgtype.UUID, a, b db.Comment) bool {
	if a.ID == b.ID {
		return true
	}
	return threadRootID(ctx, q, wsUUID, a) == threadRootID(ctx, q, wsUUID, b)
}

const maxTaskLineageHops = 16

func TaskWakeupID(task db.AgentTaskQueue) pgtype.UUID {
	if task.TriggerEvidenceKind.String == "issue_wakeup" && task.TriggerEvidenceRefID.Valid {
		return task.TriggerEvidenceRefID
	}
	if len(task.Context) > 0 {
		var ctxObj struct {
			WakeupID string `json:"wakeup_id"`
		}
		if err := json.Unmarshal(task.Context, &ctxObj); err == nil && ctxObj.WakeupID != "" {
			if id, parseErr := util.ParseUUID(ctxObj.WakeupID); parseErr == nil {
				return id
			}
		}
	}
	return pgtype.UUID{}
}

// TaskBelongsToPendingChain reports whether startTask belongs to the same
// causal task/thread lineage as pending (MUL-11687). It walks bounded ancestor
// hops across trigger comments, delivered/coalesced comment inputs, delegation/
// parent/retry/rerun/escalation links, and wakeup provenance
// (issue_wakeup.source_task_id and parent_comment_id), without blanket
// leader/top-level heuristics.
func TaskBelongsToPendingChain(
	ctx context.Context,
	q *db.Queries,
	wsUUID pgtype.UUID,
	startTask db.AgentTaskQueue,
	pending db.Comment,
) bool {
	if !startTask.ID.Valid {
		return false
	}
	visited := map[pgtype.UUID]struct{}{startTask.ID: {}}
	queue := []db.AgentTaskQueue{startTask}

	enqueueTaskID := func(id pgtype.UUID) {
		if !id.Valid || len(visited) >= maxTaskLineageHops {
			return
		}
		if _, seen := visited[id]; seen {
			return
		}
		visited[id] = struct{}{}
		if t, err := q.GetAgentTask(ctx, id); err == nil && t.IssueID == pending.IssueID {
			queue = append(queue, t)
		}
	}

	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]

		if pending.SourceTaskID.Valid && cur.ID == pending.SourceTaskID {
			return true
		}
		if uuidSliceContains(cur.DeliveredCommentIds, pending.ID) ||
			uuidSliceContains(cur.CoalescedCommentIds, pending.ID) {
			return true
		}
		if cur.TriggerCommentID.Valid {
			if cur.TriggerCommentID == pending.ID {
				return true
			}
			if trigger, err := q.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{
				ID:          cur.TriggerCommentID,
				WorkspaceID: wsUUID,
			}); err == nil {
				if StrictSameCommentThread(ctx, q, wsUUID, trigger, pending) {
					return true
				}
				enqueueTaskID(trigger.SourceTaskID)
			}
		}
		if wakeupID := TaskWakeupID(cur); wakeupID.Valid {
			if w, err := q.LocklessWakeup(ctx, wakeupID); err == nil && w.IssueID == pending.IssueID {
				if w.ParentCommentID.Valid {
					if w.ParentCommentID == pending.ID {
						return true
					}
					if wp, err := q.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{
						ID:          w.ParentCommentID,
						WorkspaceID: wsUUID,
					}); err == nil {
						if StrictSameCommentThread(ctx, q, wsUUID, wp, pending) {
							return true
						}
						enqueueTaskID(wp.SourceTaskID)
					}
				}
				enqueueTaskID(w.SourceTaskID)
			}
		}

		enqueueTaskID(cur.DelegatedFromTaskID)
		enqueueTaskID(cur.ParentTaskID)
		enqueueTaskID(cur.RetryOfTaskID)
		enqueueTaskID(cur.RerunOfTaskID)
		enqueueTaskID(cur.EscalationForTaskID)
	}
	return false
}

// commentSupersedesPending reports whether boundary comment C supersedes an
// already-pending comment P on issue_notify_cursor (MUL-11687).
//
// A boundary comment from an unrelated parallel thread or unrelated top-level
// task (e.g. a side thread posting "cc @member" or an unrelated wakeup) must
// NOT clear or overwrite the main track's pending receipt, regardless of
// whether the main track finished before or after the side thread.
func commentSupersedesPending(
	ctx context.Context,
	q *db.Queries,
	wsUUID pgtype.UUID,
	comment db.Comment,
	pending db.Comment,
	allMention bool,
) bool {
	if allMention || comment.ID == pending.ID {
		return true
	}
	if comment.SourceTaskID.Valid && pending.SourceTaskID.Valid && comment.SourceTaskID == pending.SourceTaskID {
		return true
	}
	if StrictSameCommentThread(ctx, q, wsUUID, comment, pending) {
		return true
	}
	if !comment.SourceTaskID.Valid {
		return false
	}
	authorTask, err := q.GetAgentTask(ctx, comment.SourceTaskID)
	if err != nil {
		return false
	}
	return TaskBelongsToPendingChain(ctx, q, wsUUID, authorTask, pending)
}

// ApplyIssueCommentBoundary updates the pending turn under LockIssueNotifyCursor.
// Both the comment listener and the transactional completion path must preserve
// an unrelated parallel track.
func ApplyIssueCommentBoundary(ctx context.Context, q *db.Queries, wsUUID, issueUUID, commentUUID pgtype.UUID, allMention, settle, otherActive bool) error {
	cursor, cursorErr := q.GetIssueNotifyCursor(ctx, issueUUID)
	hasCursor := cursorErr == nil
	if cursorErr != nil && !errors.Is(cursorErr, pgx.ErrNoRows) {
		return cursorErr
	}

	if !commentUUID.Valid {
		return nil
	}
	boundaryComment, boundaryErr := q.LockLiveComment(ctx, db.LockLiveCommentParams{
		ID: commentUUID, WorkspaceID: wsUUID,
	})
	if errors.Is(boundaryErr, pgx.ErrNoRows) {
		return nil
	}
	if boundaryErr != nil {
		return boundaryErr
	}
	if boundaryComment.IssueID != issueUUID {
		return nil
	}

	if hasCursor && cursor.PendingCommentID.Valid {
		pendingComment, pendingErr := q.GetCommentInWorkspace(ctx, db.GetCommentInWorkspaceParams{
			ID:          cursor.PendingCommentID,
			WorkspaceID: wsUUID,
		})
		if pendingErr == nil {
			if !commentSupersedesPending(ctx, q, wsUUID, boundaryComment, pendingComment, allMention) {
				return nil
			}
		} else if !errors.Is(pendingErr, pgx.ErrNoRows) {
			return pendingErr
		}

		if settle {
			return q.MarkIssueCommentSettled(ctx, db.MarkIssueCommentSettledParams{
				IssueID:     issueUUID,
				WorkspaceID: wsUUID,
				CommentID:   commentUUID,
			})
		}
		return q.ClearPendingIssueNotify(ctx, issueUUID)
	}

	if !settle {
		if hasCursor && cursor.PendingSince.Valid {
			return q.ClearPendingIssueNotify(ctx, issueUUID)
		}
		return nil
	}
	if allMention || !otherActive {
		return q.MarkIssueCommentSettled(ctx, db.MarkIssueCommentSettledParams{
			IssueID:     issueUUID,
			WorkspaceID: wsUUID,
			CommentID:   commentUUID,
		})
	}
	return nil
}
