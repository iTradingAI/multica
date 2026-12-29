-- name: ListIssueCompletedUnreadEligibleUsers :many
-- Freeze the eligible audience of the original write. Retrying will also check
-- current eligibility so new subscriptions and preference changes cannot widen it.
SELECT s.user_id
FROM issue i
JOIN issue_subscriber s ON s.issue_id = i.id
JOIN member m ON m.workspace_id = i.workspace_id AND m.user_id = s.user_id
LEFT JOIN project p ON p.id = i.project_id AND p.workspace_id = i.workspace_id
LEFT JOIN notification_preference np
  ON np.workspace_id = m.workspace_id AND np.user_id = s.user_id
WHERE i.id = @issue_id AND i.workspace_id = @workspace_id
  AND m.role IN ('owner', 'admin', 'member', 'guest')
  AND ((m.role <> 'guest' AND p.visibility IS DISTINCT FROM 'private')
       OR EXISTS (SELECT 1 FROM project_member pm
                  WHERE pm.workspace_id = i.workspace_id AND pm.project_id = i.project_id
                    AND pm.user_id = m.user_id))
  AND s.user_type = 'member'
  AND s.unsubscribed_at IS NULL
  AND s.reason <> 'delegated'
  AND (NOT @selected::boolean
       OR s.user_id = ANY(@target_user_ids::uuid[])
       OR np.preferences->>'squad_handoffs' = 'all');

-- name: SaveIssueCompletedUnreadRetry :exec
INSERT INTO issue_completed_unread_retry
    (issue_id, source_id, workspace_id, comment_id, agent_id, task_id, selected, target_user_ids, eligible_user_ids)
VALUES (@issue_id, @source_id, @workspace_id, sqlc.narg(comment_id), sqlc.narg(agent_id),
        sqlc.narg(task_id), @selected, @target_user_ids, @eligible_user_ids)
ON CONFLICT (issue_id, source_id) DO NOTHING;

-- name: GetIssueCompletedUnreadRetry :one
SELECT * FROM issue_completed_unread_retry
WHERE issue_id = @issue_id AND source_id = @source_id;

-- name: HasPendingReportForCompletedUnread :one
SELECT EXISTS (
    SELECT 1 FROM issue_pending_report
    WHERE issue_id = @issue_id AND workspace_id = @workspace_id AND comment_id = @comment_id
)::boolean;

-- name: ListDueIssueCompletedUnreadRetries :many
SELECT r.issue_id, r.source_id, r.workspace_id
FROM issue_completed_unread_retry r
WHERE r.next_attempt_at <= now()
  AND NOT EXISTS (
      SELECT 1 FROM issue_pending_report p
      WHERE p.issue_id = r.issue_id AND p.workspace_id = r.workspace_id AND p.comment_id = r.comment_id
  )
ORDER BY r.next_attempt_at, r.issue_id, r.source_id
LIMIT @batch_size;

-- name: DeleteIssueCompletedUnreadRetry :exec
DELETE FROM issue_completed_unread_retry
WHERE issue_id = @issue_id AND source_id = @source_id;

-- name: DeferIssueCompletedUnreadRetry :exec
UPDATE issue_completed_unread_retry
SET next_attempt_at = now() + interval '5 minutes'
WHERE issue_id = @issue_id AND source_id = @source_id AND next_attempt_at <= now();

-- name: FinishIssueCompletedUnreadRetry :exec
-- Keep the frozen audience as evidence for request settlement arriving later.
UPDATE issue_completed_unread_retry
SET next_attempt_at = 'infinity'::timestamptz
WHERE issue_id = @issue_id AND source_id = @source_id;
