package migrations

import (
	"context"
	"database/sql"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/pressly/goose/v3"
)

func init() {
	goose.AddNamedMigrationContext("264_schedule_server_timezone.go", upScheduleServerTimezone, downScheduleServerTimezone)
}

func upScheduleServerTimezone(ctx context.Context, tx *sql.Tx) error {
	zone := models.ServerScheduleTimezone()
	if zone == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE schedules SET timezone = ? WHERE timezone = ''`, zone)
	return err
}

func downScheduleServerTimezone(context.Context, *sql.Tx) error {
	// Backfilled zones cannot be distinguished from explicit user selections.
	return nil
}
