-- +goose Up
ALTER TABLE oauth_connections ADD COLUMN oauth_account_type TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE oauth_connections DROP COLUMN oauth_account_type;
