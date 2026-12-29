-- +goose Up
ALTER TABLE projects ADD COLUMN auto_pr_target_url TEXT NOT NULL DEFAULT '';

-- NULL inherits the project setting. An empty string explicitly selects the project repository.
ALTER TABLE tasks ADD COLUMN auto_pr_target_url TEXT;

-- View PR can point to a newer PR than the one Auto-PR just updated.
ALTER TABLE task_pull_requests ADD COLUMN reused_review_id TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE task_pull_requests DROP COLUMN reused_review_id;
ALTER TABLE tasks DROP COLUMN auto_pr_target_url;
ALTER TABLE projects DROP COLUMN auto_pr_target_url;
