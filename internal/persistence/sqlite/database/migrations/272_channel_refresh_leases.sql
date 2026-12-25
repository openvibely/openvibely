-- +goose Up
CREATE TABLE channel_refresh_leases (
    connection TEXT PRIMARY KEY REFERENCES channel_connections(id) ON DELETE CASCADE,
    owner TEXT NOT NULL,
    expires INTEGER NOT NULL
);
-- +goose Down
DROP TABLE channel_refresh_leases;
