-- +goose Up
-- Existing sessions were issued exclusively for the bootstrap organization.
ALTER TABLE user_sessions ADD COLUMN org_id TEXT NOT NULL DEFAULT 'default';

-- +goose Down
-- Older servers would interpret every surviving session as a default login.
DELETE FROM user_sessions WHERE org_id <> 'default';
ALTER TABLE user_sessions DROP COLUMN org_id;
