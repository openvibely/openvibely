-- +goose Up
-- View PR can point to a newer PR than the one Auto-PR just updated.
ALTER TABLE task_pull_requests ADD COLUMN reused_review_id TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE task_pull_requests DROP COLUMN reused_review_id;
