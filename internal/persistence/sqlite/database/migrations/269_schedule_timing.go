package migrations

import (
	"context"
	"database/sql"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/pressly/goose/v3"
)

func init() {
	goose.AddNamedMigrationContext("269_schedule_timing.go", upScheduleTiming269, downScheduleTiming269)
}

func upScheduleTiming269(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `
ALTER TABLE schedules ADD COLUMN timezone TEXT NOT NULL DEFAULT '';
ALTER TABLE thread_inputs ADD COLUMN schedule_timezone TEXT NOT NULL DEFAULT '';
ALTER TABLE schedules ADD COLUMN occurrence_moves TEXT NOT NULL DEFAULT '{}';
-- Empty means the original local clock time is recoverable from run_at.
ALTER TABLE schedules ADD COLUMN local_time TEXT NOT NULL DEFAULT '';

-- Individual moves belong to the original recurrence.
CREATE TRIGGER reset_schedule_moves AFTER UPDATE OF run_at, timezone, repeat_type, repeat_interval, local_time ON schedules
WHEN OLD.occurrence_moves != '{}' AND (OLD.run_at != NEW.run_at OR OLD.timezone != NEW.timezone
    OR OLD.repeat_type != NEW.repeat_type OR OLD.repeat_interval != NEW.repeat_interval
    OR OLD.local_time != NEW.local_time)
BEGIN
    UPDATE schedules SET occurrence_moves = '{}' WHERE id = NEW.id;
END;`); err != nil {
		return err
	}
	// An unidentified zone keeps existing schedules on the server's local clock.
	zone := models.ServerScheduleTimezone()
	if zone == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE schedules SET timezone = ? WHERE timezone = ''`, zone)
	return err
}

func downScheduleTiming269(ctx context.Context, tx *sql.Tx) error {
	_, err := tx.ExecContext(ctx, `
DROP TRIGGER reset_schedule_moves;
ALTER TABLE schedules DROP COLUMN local_time;
ALTER TABLE schedules DROP COLUMN occurrence_moves;
ALTER TABLE thread_inputs DROP COLUMN schedule_timezone;
ALTER TABLE schedules DROP COLUMN timezone;`)
	return err
}
