-- +goose Up
ALTER TABLE projects ADD COLUMN auto_pr_target_url TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE projects DROP COLUMN auto_pr_target_url;
