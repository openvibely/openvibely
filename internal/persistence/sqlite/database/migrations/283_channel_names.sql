-- +goose Up
-- Labels are observations only. Provider IDs and verification revisions remain authoritative.
ALTER TABLE channel_connections ADD COLUMN bot_username TEXT NOT NULL DEFAULT '';
ALTER TABLE channel_verified_members ADD COLUMN destination_name TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE channel_verified_members DROP COLUMN destination_name;
ALTER TABLE channel_connections DROP COLUMN bot_username;
