-- +goose Up
-- Only failed, previously admitted projects retain a payload. The original
-- admission set and the normal message receipts remain authoritative.
CREATE TABLE telegram_retries (
 connection_id TEXT NOT NULL,
 event_id TEXT NOT NULL,
 project_id TEXT NOT NULL,
 payload BLOB NOT NULL,
 reason TEXT NOT NULL,
 attempts INTEGER NOT NULL DEFAULT 0,
 due INTEGER NOT NULL DEFAULT (unixepoch()),
 PRIMARY KEY(connection_id,event_id,project_id),
 FOREIGN KEY(connection_id,event_id) REFERENCES channel_bot_events(connection_id,event_id) ON DELETE CASCADE,
 FOREIGN KEY(project_id,connection_id) REFERENCES channel_assignments(project_id,connection_id) ON DELETE CASCADE
);
CREATE INDEX telegram_retries_due ON telegram_retries(connection_id,due);

-- +goose Down
DROP TABLE telegram_retries;
