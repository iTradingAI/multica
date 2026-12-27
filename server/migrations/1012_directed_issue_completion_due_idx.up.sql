CREATE INDEX CONCURRENTLY IF NOT EXISTS directed_issue_completion_due_idx
    ON directed_issue_completion (next_attempt_at, issue_id, completion_task_id)
    WHERE next_attempt_at IS NOT NULL;
