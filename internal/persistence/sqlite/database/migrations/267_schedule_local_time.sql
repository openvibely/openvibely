-- +goose Up
-- Empty means the original local clock time is recoverable from run_at.
ALTER TABLE schedules ADD COLUMN local_time TEXT NOT NULL DEFAULT '';
-- +goose StatementBegin
CREATE TRIGGER reset_schedule_clock_moves AFTER UPDATE OF local_time ON schedules
WHEN OLD.local_time != NEW.local_time AND OLD.occurrence_moves != '{}'
BEGIN
    UPDATE schedules SET occurrence_moves = '{}' WHERE id = NEW.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER reset_schedule_clock_moves;
ALTER TABLE schedules DROP COLUMN local_time;
