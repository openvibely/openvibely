-- +goose Up
ALTER TABLE webhook_endpoints ADD COLUMN task_defaults TEXT NOT NULL DEFAULT '{}' CHECK (json_valid(task_defaults));

-- +goose Down
ALTER TABLE webhook_endpoints DROP COLUMN task_defaults;
