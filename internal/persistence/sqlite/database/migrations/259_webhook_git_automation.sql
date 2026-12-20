-- +goose Up
ALTER TABLE webhook_endpoints ADD COLUMN git_auto_action TEXT NOT NULL DEFAULT 'off' CHECK (git_auto_action IN ('off', 'merge', 'create_pr'));
ALTER TABLE webhook_endpoints ADD COLUMN merge_target_branch TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE webhook_endpoints DROP COLUMN merge_target_branch;
ALTER TABLE webhook_endpoints DROP COLUMN git_auto_action;
