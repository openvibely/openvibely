-- +goose Up
-- Rebuild atomically. A downgrade with multiple deliveries of one event
-- must fail its unique constraint rather than discard receipts or pending work.
DROP TRIGGER x_mention_delivered;
DROP TRIGGER x_mention_retire;
DROP TRIGGER x_mention_unassign;
DROP INDEX x_mention_fifo;
ALTER TABLE channel_receipts RENAME TO previous_receipts;
ALTER TABLE x_mention_inbox RENAME TO previous_mentions;
CREATE TABLE channel_receipts (
 connection_id TEXT NOT NULL REFERENCES channel_connections(id), kind TEXT NOT NULL, event_id TEXT NOT NULL,
 project_id TEXT NOT NULL, work_id TEXT NOT NULL, PRIMARY KEY(connection_id,kind,event_id,project_id)
);
CREATE TABLE x_mention_inbox (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 connection_id TEXT NOT NULL,
 event_id TEXT NOT NULL,
 project_id TEXT NOT NULL,
 assignment INTEGER NOT NULL,
 expires INTEGER NOT NULL,
 sealed BLOB NOT NULL,
 UNIQUE(connection_id,event_id,project_id),
 FOREIGN KEY(project_id,connection_id) REFERENCES channel_assignments(project_id,connection_id) ON DELETE CASCADE
);
CREATE INDEX x_mention_fifo ON x_mention_inbox(connection_id,seq);

INSERT INTO channel_receipts SELECT * FROM previous_receipts;
INSERT INTO x_mention_inbox SELECT * FROM previous_mentions;
DROP TABLE previous_receipts;
DROP TABLE previous_mentions;
-- +goose StatementBegin
CREATE TRIGGER x_mention_delivered AFTER INSERT ON channel_receipts WHEN NEW.kind='mention'
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.connection_id AND event_id=NEW.event_id AND project_id=NEW.project_id;
END;
-- +goose StatementEnd

-- Renewing consent fences the listener via its lease. Keep queued work only
-- for the same active identity with mention intake still enabled.
-- +goose StatementBegin
CREATE TRIGGER x_mention_retire AFTER UPDATE OF revision ON channel_connections
WHEN OLD.provider='x' AND OLD.revision<>NEW.revision AND (
 NOT OLD.enabled OR NOT NEW.enabled OR OLD.provider<>NEW.provider
 OR OLD.account<>NEW.account OR OLD.scope<>NEW.scope
 OR OLD.owner_kind<>NEW.owner_kind OR OLD.owner_id<>NEW.owner_id
 OR OLD.credential_ref<>NEW.credential_ref
 OR CASE WHEN json_valid(NEW.config) THEN json_extract(NEW.config,'$.Intake') END IS NOT 1
)
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER x_mention_unassign AFTER UPDATE OF grant_revision,active ON channel_assignments
WHEN NEW.provider='x' AND (OLD.grant_revision<>NEW.grant_revision OR NOT NEW.active)
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.connection_id AND project_id=NEW.project_id;
END;
-- +goose StatementEnd

-- +goose Down
-- Rebuild atomically. A downgrade with multiple deliveries of one event
-- must fail its unique constraint rather than discard receipts or pending work.
DROP TRIGGER x_mention_delivered;
DROP TRIGGER x_mention_retire;
DROP TRIGGER x_mention_unassign;
DROP INDEX x_mention_fifo;
ALTER TABLE channel_receipts RENAME TO previous_receipts;
ALTER TABLE x_mention_inbox RENAME TO previous_mentions;
CREATE TABLE channel_receipts (
 connection_id TEXT NOT NULL REFERENCES channel_connections(id), kind TEXT NOT NULL, event_id TEXT NOT NULL,
 project_id TEXT NOT NULL, work_id TEXT NOT NULL, PRIMARY KEY(connection_id,kind,event_id)
);
CREATE TABLE x_mention_inbox (
 seq INTEGER PRIMARY KEY AUTOINCREMENT,
 connection_id TEXT NOT NULL,
 event_id TEXT NOT NULL,
 project_id TEXT NOT NULL,
 assignment INTEGER NOT NULL,
 expires INTEGER NOT NULL,
 sealed BLOB NOT NULL,
 UNIQUE(connection_id,event_id),
 FOREIGN KEY(project_id,connection_id) REFERENCES channel_assignments(project_id,connection_id) ON DELETE CASCADE
);
CREATE INDEX x_mention_fifo ON x_mention_inbox(connection_id,seq);

INSERT INTO channel_receipts SELECT * FROM previous_receipts;
INSERT INTO x_mention_inbox SELECT * FROM previous_mentions;
DROP TABLE previous_receipts;
DROP TABLE previous_mentions;
-- +goose StatementBegin
CREATE TRIGGER x_mention_delivered AFTER INSERT ON channel_receipts WHEN NEW.kind='mention'
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.connection_id AND event_id=NEW.event_id;
END;
-- +goose StatementEnd

-- Renewing consent fences the listener via its lease. Keep queued work only
-- for the same active identity with mention intake still enabled.
-- +goose StatementBegin
CREATE TRIGGER x_mention_retire AFTER UPDATE OF revision ON channel_connections
WHEN OLD.provider='x' AND OLD.revision<>NEW.revision AND (
 NOT OLD.enabled OR NOT NEW.enabled OR OLD.provider<>NEW.provider
 OR OLD.account<>NEW.account OR OLD.scope<>NEW.scope
 OR OLD.owner_kind<>NEW.owner_kind OR OLD.owner_id<>NEW.owner_id
 OR OLD.credential_ref<>NEW.credential_ref
 OR CASE WHEN json_valid(NEW.config) THEN json_extract(NEW.config,'$.Intake') END IS NOT 1
)
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.id;
END;
-- +goose StatementEnd

-- +goose StatementBegin
CREATE TRIGGER x_mention_unassign AFTER UPDATE OF grant_revision,active ON channel_assignments
WHEN NEW.provider='x' AND (OLD.grant_revision<>NEW.grant_revision OR NOT NEW.active)
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.connection_id AND project_id=NEW.project_id;
END;
-- +goose StatementEnd
