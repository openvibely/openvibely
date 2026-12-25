-- +goose Up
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

-- Receipt and work commit together, including when fallback polling wins.
-- +goose StatementBegin
CREATE TRIGGER x_mention_delivered AFTER INSERT ON channel_receipts WHEN NEW.kind='mention'
BEGIN
 DELETE FROM x_mention_inbox WHERE connection_id=NEW.connection_id AND event_id=NEW.event_id;
END;
-- +goose StatementEnd
-- +goose StatementBegin
CREATE TRIGGER x_mention_retire AFTER UPDATE OF revision ON channel_connections
WHEN NEW.provider='x' AND OLD.revision<>NEW.revision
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
DROP TRIGGER x_mention_unassign;
DROP TRIGGER x_mention_retire;
DROP TRIGGER x_mention_delivered;
DROP TABLE x_mention_inbox;
