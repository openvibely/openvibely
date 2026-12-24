-- +goose Up
ALTER TABLE thread_inputs ADD COLUMN schedule_timezone TEXT NOT NULL DEFAULT '';

-- +goose Down
ALTER TABLE thread_inputs DROP COLUMN schedule_timezone;
