-- +goose Up
-- An empty zone keeps existing schedules on the server's local clock.
ALTER TABLE schedules ADD COLUMN timezone TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE schedules DROP COLUMN timezone;
