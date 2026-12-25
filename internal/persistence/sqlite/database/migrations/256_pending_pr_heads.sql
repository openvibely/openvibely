-- +goose Up
-- A branch push may succeed before GitHub accepts the first pull request.
CREATE TABLE pending_pr_heads (
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    repo_url TEXT NOT NULL COLLATE NOCASE,
    branch TEXT NOT NULL,
    head_sha TEXT NOT NULL,
    PRIMARY KEY (task_id, repo_url, branch)
);
-- +goose StatementBegin
CREATE TRIGGER clear_pending_pr_heads AFTER INSERT ON task_pull_requests
BEGIN
    DELETE FROM pending_pr_heads WHERE task_id = NEW.task_id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER clear_pending_pr_heads;
DROP TABLE pending_pr_heads;
