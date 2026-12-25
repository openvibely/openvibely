-- +goose Up
-- One file per media review. Its owner is the alert, not a task or chat.
CREATE TABLE alert_attachments (
 alert_id TEXT PRIMARY KEY REFERENCES alerts(id) ON DELETE CASCADE,
 file_name TEXT NOT NULL, media_type TEXT NOT NULL, file_size INTEGER NOT NULL,
 digest TEXT NOT NULL
);
-- +goose Down
DROP TABLE alert_attachments;
