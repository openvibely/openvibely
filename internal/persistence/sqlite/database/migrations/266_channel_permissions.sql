-- +goose Up
CREATE TABLE channel_permissions (
 project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
 provider TEXT NOT NULL, revision INTEGER NOT NULL, rules TEXT NOT NULL CHECK(json_valid(rules)),
 PRIMARY KEY(project_id,provider)
);
CREATE TABLE channel_permission_audit (
 project_id TEXT NOT NULL, provider TEXT NOT NULL, revision INTEGER NOT NULL,
 actor TEXT NOT NULL, changes TEXT NOT NULL, created INTEGER NOT NULL DEFAULT(unixepoch()),
 PRIMARY KEY(project_id,provider,revision)
);
-- Only verified provider adapters populate this installation-local directory.
CREATE TABLE channel_verified_members (
 project_id TEXT NOT NULL, connection_id TEXT NOT NULL, field TEXT NOT NULL, native_id TEXT NOT NULL,
 run_as TEXT NOT NULL, revision INTEGER NOT NULL, grant_revision INTEGER NOT NULL,
 PRIMARY KEY(project_id,connection_id,field,native_id),
 FOREIGN KEY(project_id,connection_id) REFERENCES channel_assignments(project_id,connection_id) ON DELETE CASCADE
);
CREATE TABLE channel_reviews (
 alert_id TEXT PRIMARY KEY REFERENCES alerts(id) ON DELETE CASCADE,
 payload TEXT NOT NULL, revision INTEGER NOT NULL, expires INTEGER NOT NULL,
 reviewer TEXT NOT NULL DEFAULT '', outcome TEXT NOT NULL DEFAULT 'pending'
);
-- +goose StatementBegin
CREATE TRIGGER immutable_channel_review BEFORE UPDATE OF payload,revision,expires,alert_id ON channel_reviews
BEGIN SELECT RAISE(ABORT,'immutable channel review'); END;
-- +goose StatementEnd
-- +goose Down
CREATE TEMP TABLE channel_rollback_guard (n INTEGER CHECK(n=0));
INSERT INTO channel_rollback_guard SELECT count(*) FROM channel_permissions;
DROP TABLE channel_rollback_guard;
DROP TABLE channel_reviews;
DROP TABLE channel_verified_members;
DROP TABLE channel_permission_audit;
DROP TABLE channel_permissions;
