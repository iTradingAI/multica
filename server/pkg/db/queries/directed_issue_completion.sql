-- name: SaveDirectedIssueCompletion :exec
INSERT INTO directed_issue_completion
    (issue_id, completion_task_id, workspace_id, comment_id, agent_id, task_id, target_user_ids, eligible_user_ids)
VALUES (@issue_id, @completion_task_id, @workspace_id, @comment_id, @agent_id, @task_id, @target_user_ids, @eligible_user_ids)
ON CONFLICT (issue_id, completion_task_id) DO NOTHING;

-- name: GetDirectedIssueCompletion :one
SELECT * FROM directed_issue_completion
WHERE issue_id = @issue_id AND completion_task_id = @completion_task_id AND workspace_id = @workspace_id;

-- name: ListDueDirectedIssueCompletions :many
SELECT issue_id, completion_task_id, workspace_id, approved
FROM directed_issue_completion
WHERE next_attempt_at <= now()
ORDER BY next_attempt_at, issue_id, completion_task_id
LIMIT @batch_size;

-- name: ApproveDirectedIssueCompletion :exec
UPDATE directed_issue_completion SET approved = true, next_attempt_at = now()
WHERE issue_id = @issue_id AND completion_task_id = @completion_task_id
  AND next_attempt_at IS NOT NULL AND NOT approved;

-- name: ListDirectedFallbackMentionMembers :many
-- A synthesized completion comment is captured before its event subscribes
-- mentioned members. Use the same membership and tombstone rules as that
-- subscription. The unread write still requires an active subscriber.
SELECT m.user_id
FROM member m
WHERE m.workspace_id = @workspace_id AND m.user_id = ANY(@target_user_ids::uuid[])
  AND NOT EXISTS (
    SELECT 1 FROM issue_subscriber s
    WHERE s.issue_id = @issue_id AND s.user_type = 'member' AND s.user_id = m.user_id
      AND s.unsubscribed_at IS NOT NULL
  );

-- name: SkipDirectedIssueCompletion :exec
UPDATE directed_issue_completion
SET next_attempt_at = NULL, target_user_ids = '{}', eligible_user_ids = '{}'
WHERE issue_id = @issue_id AND completion_task_id = @completion_task_id
  AND next_attempt_at IS NOT NULL AND NOT approved;

-- name: FinishDirectedIssueCompletion :exec
-- Keep the task receipt for replay deduplication. Release the recipient details
-- once the retry queue owns the work or the completion has been skipped.
UPDATE directed_issue_completion
SET next_attempt_at = NULL, target_user_ids = '{}', eligible_user_ids = '{}'
WHERE issue_id = @issue_id AND completion_task_id = @completion_task_id AND next_attempt_at IS NOT NULL;

-- name: DeferDirectedIssueCompletion :exec
UPDATE directed_issue_completion
SET next_attempt_at = now() + interval '5 minutes'
WHERE issue_id = @issue_id AND completion_task_id = @completion_task_id AND next_attempt_at <= now();

-- name: ListDirectedCompletionsForComment :many
SELECT * FROM directed_issue_completion
WHERE workspace_id = @workspace_id AND issue_id = @issue_id AND comment_id = @comment_id
ORDER BY completion_task_id;
