-- +goose Up
CREATE TABLE x_apps(client TEXT PRIMARY KEY, owner TEXT NOT NULL, sealed BLOB NOT NULL, cap INTEGER NOT NULL, paused INTEGER NOT NULL DEFAULT 0);
CREATE TABLE x_grants(connection TEXT PRIMARY KEY REFERENCES channel_connections(id),client TEXT NOT NULL REFERENCES x_apps(client),sealed BLOB NOT NULL,version INTEGER NOT NULL DEFAULT 1,cap INTEGER NOT NULL, estimate INTEGER NOT NULL,subscription TEXT NOT NULL DEFAULT '', last_gap INTEGER NOT NULL DEFAULT 0, problem TEXT NOT NULL DEFAULT '');
CREATE TABLE x_cost(client TEXT NOT NULL,connection TEXT NOT NULL,at INTEGER NOT NULL DEFAULT(unixepoch()),amount INTEGER NOT NULL);
CREATE INDEX x_cost_window ON x_cost(client,at);
CREATE INDEX x_cost_account ON x_cost(connection,at);
CREATE TABLE x_effects(key TEXT PRIMARY KEY,connection TEXT NOT NULL,at INTEGER NOT NULL DEFAULT(unixepoch()),outcome TEXT NOT NULL DEFAULT 'unknown');
CREATE UNIQUE INDEX x_active_identity ON channel_connections(account) WHERE provider='x' AND credential_ref='x_grants' AND enabled;
-- +goose Down
DROP INDEX x_active_identity;
DROP TABLE x_effects;
DROP TABLE x_cost;
DROP TABLE x_grants;
DROP TABLE x_apps;
