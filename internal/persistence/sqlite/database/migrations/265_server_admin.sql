-- +goose Up
-- Only application startup knows whether this is a local or hosted install.
ALTER TABLE users ADD COLUMN is_server_admin INTEGER NOT NULL DEFAULT 0 CHECK(is_server_admin IN (0,1));
CREATE TABLE server_admin_bootstrap (id INTEGER PRIMARY KEY CHECK(id=1));

-- +goose Down
DROP TABLE server_admin_bootstrap;
ALTER TABLE users DROP COLUMN is_server_admin;
