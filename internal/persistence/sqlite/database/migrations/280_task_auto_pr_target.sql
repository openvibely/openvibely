-- +goose Up
-- NULL inherits the project setting. An empty string explicitly selects the project repository.
ALTER TABLE tasks ADD COLUMN auto_pr_target_url TEXT;

-- +goose Down
ALTER TABLE tasks DROP COLUMN auto_pr_target_url;
