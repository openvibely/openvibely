-- +goose Up
-- Freeze even an empty admission set. A redelivery may finish previously
-- admitted projects, but cannot gain recipients from a later assignment.
CREATE TABLE channel_bot_events (
 connection_id TEXT NOT NULL REFERENCES channel_connections(id),
 event_id TEXT NOT NULL,
 origins BLOB NOT NULL,
 PRIMARY KEY(connection_id,event_id)
);
-- +goose Down
DROP TABLE channel_bot_events;
