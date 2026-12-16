-- +goose Up
ALTER TABLE task_pull_requests ADD COLUMN pending_head_sha TEXT NOT NULL DEFAULT '';
ALTER TABLE task_pull_requests ADD COLUMN pending_local_head_sha TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE task_pull_requests DROP COLUMN pending_local_head_sha;
ALTER TABLE task_pull_requests DROP COLUMN pending_head_sha;
