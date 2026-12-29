CREATE TABLE issue_completed_unread_retry (
    issue_id uuid NOT NULL,
    source_id uuid NOT NULL,
    workspace_id uuid NOT NULL,
    comment_id uuid,
    agent_id uuid,
    task_id uuid,
    selected boolean NOT NULL,
    target_user_ids uuid[] NOT NULL,
    eligible_user_ids uuid[] NOT NULL,
    next_attempt_at timestamptz NOT NULL DEFAULT now(),
    PRIMARY KEY (issue_id, source_id)
);
