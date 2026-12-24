-- +goose Up
ALTER TABLE schedules ADD COLUMN occurrence_moves TEXT NOT NULL DEFAULT '{}';

-- Exceptions belong to the original recurrence, not a replacement series.
-- +goose StatementBegin
CREATE TRIGGER reset_schedule_moves AFTER UPDATE OF run_at, timezone, repeat_type, repeat_interval ON schedules
WHEN OLD.occurrence_moves != '{}' AND (OLD.run_at != NEW.run_at OR OLD.timezone != NEW.timezone
    OR OLD.repeat_type != NEW.repeat_type OR OLD.repeat_interval != NEW.repeat_interval)
BEGIN
    UPDATE schedules SET occurrence_moves = '{}' WHERE id = NEW.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER reset_schedule_moves;
ALTER TABLE schedules DROP COLUMN occurrence_moves;
