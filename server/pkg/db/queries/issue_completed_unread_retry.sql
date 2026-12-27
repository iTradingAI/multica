-- name: ListIssueCompletedUnreadEligibleUsers :many
-- Freeze the eligible audience of the original write. Retrying will also check
-- current eligibility so new subscriptions and preference changes cannot widen it.
SELECT s.user_id
FROM issue_subscriber s
JOIN member m ON m.workspace_id = @workspace_id AND m.user_id = s.user_id
LEFT JOIN notification_preference np
  ON np.workspace_id = m.workspace_id AND np.user_id = s.user_id
WHERE s.issue_id = @issue_id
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

-- name: ListDueIssueCompletedUnreadRetries :many
SELECT issue_id, source_id, workspace_id
FROM issue_completed_unread_retry
WHERE next_attempt_at <= now()
ORDER BY next_attempt_at, issue_id, source_id
LIMIT @batch_size;

-- name: DeleteIssueCompletedUnreadRetry :exec
DELETE FROM issue_completed_unread_retry
WHERE issue_id = @issue_id AND source_id = @source_id;

-- name: DeferIssueCompletedUnreadRetry :exec
UPDATE issue_completed_unread_retry
SET next_attempt_at = now() + interval '5 minutes'
WHERE issue_id = @issue_id AND source_id = @source_id AND next_attempt_at <= now();
