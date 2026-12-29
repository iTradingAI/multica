CREATE INDEX CONCURRENTLY IF NOT EXISTS issue_completed_unread_retry_due_idx
    ON issue_completed_unread_retry (next_attempt_at, issue_id, source_id);
