CREATE TABLE directed_issue_completion (
    issue_id uuid NOT NULL,
    completion_task_id uuid NOT NULL,
    workspace_id uuid NOT NULL,
    comment_id uuid NOT NULL,
    agent_id uuid NOT NULL,
    task_id uuid NOT NULL,
    target_user_ids uuid[] NOT NULL,
    eligible_user_ids uuid[] NOT NULL,
    approved boolean NOT NULL DEFAULT false,
    next_attempt_at timestamptz DEFAULT (now() + interval '1 minute'),
    PRIMARY KEY (issue_id, completion_task_id)
);
