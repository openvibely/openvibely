-- +goose Up
-- Zero means the start date already expresses the intended day.
ALTER TABLE schedules ADD COLUMN monthly_day INTEGER NOT NULL DEFAULT 0 CHECK (monthly_day BETWEEN 0 AND 31);

-- +goose StatementBegin
CREATE TRIGGER reset_monthly_moves AFTER UPDATE OF monthly_day ON schedules
WHEN OLD.monthly_day != NEW.monthly_day AND OLD.occurrence_moves != '{}'
BEGIN
    UPDATE schedules SET occurrence_moves = '{}' WHERE id = NEW.id;
END;
-- +goose StatementEnd

-- +goose Down
DROP TRIGGER reset_monthly_moves;
ALTER TABLE schedules DROP COLUMN monthly_day;
