-- +goose Up
-- Empty account denotes an app-level limit for this endpoint. OAuth calls
-- can be throttled before the app or its first grant is committed.
CREATE TABLE x_rate_limits (
    client TEXT NOT NULL,
    account TEXT NOT NULL,
    endpoint TEXT NOT NULL,
    until INTEGER NOT NULL,
    PRIMARY KEY (client, account, endpoint)
);
-- The old pause did not record which endpoint was throttled.
ALTER TABLE x_apps DROP COLUMN paused;
-- +goose Down
ALTER TABLE x_apps ADD COLUMN paused INTEGER NOT NULL DEFAULT 0;
DROP TABLE x_rate_limits;
