package database

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration269ScheduleTiming(t *testing.T) {
	for _, zone := range []string{"America/New_York", "UTC", ""} {
		t.Run(zone, func(t *testing.T) {
			db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "schedule.db"))
			goose.SetBaseFS(migrations.FS)
			require.NoError(t, goose.SetDialect("sqlite3"))
			require.NoError(t, goose.UpTo(db, ".", 268))
			_, err := db.Exec(`INSERT INTO tasks(id,project_id,title) VALUES('t1','default','Legacy'),('t2','default','Explicit');
    INSERT INTO schedules(id,task_id,run_at,next_run,repeat_type) VALUES
    ('old','t1','2026-01-01 14:00:00','2026-07-01 13:00:00','daily')`)
			require.NoError(t, err)
			original := time.Local
			defer func() { time.Local = original }()
			if zone == "" {
				time.Local = time.FixedZone("Unknown", 3600)
			} else {
				loc, err := time.LoadLocation(zone)
				require.NoError(t, err)
				time.Local = loc
			}
			require.NoError(t, goose.UpTo(db, ".", 269))
			_, err = db.Exec(`INSERT INTO schedules(id,task_id,run_at,next_run,repeat_type,timezone) VALUES
    ('explicit','t2','2026-01-01 14:00:00','2026-07-01 13:00:00','daily','Asia/Tokyo')`)
			require.NoError(t, err)
			time.Local = time.UTC
			require.NoError(t, goose.UpTo(db, ".", 269))
			for id, want := range map[string]string{"old": zone, "explicit": "Asia/Tokyo"} {
				var got, start, next string
				require.NoError(t, db.QueryRow(`SELECT timezone,CAST(run_at AS TEXT),CAST(next_run AS TEXT) FROM schedules WHERE id=?`, id).Scan(&got, &start, &next))
				require.Equal(t, want, got)
				require.Equal(t, "2026-01-01 14:00:00", start)
				require.Equal(t, "2026-07-01 13:00:00", next)
			}
			_, err = db.Exec(`UPDATE schedules SET occurrence_moves='{"10":20}' WHERE id='old';
                UPDATE schedules SET local_time='02:30' WHERE id='old'`)
			require.NoError(t, err)
			var moves string
			require.NoError(t, db.QueryRow(`SELECT occurrence_moves FROM schedules WHERE id='old'`).Scan(&moves))
			require.Equal(t, "{}", moves)
			require.NoError(t, goose.DownTo(db, ".", 268))
			require.NoError(t, goose.UpTo(db, ".", 269))
			var count int
			require.NoError(t, db.QueryRow(`SELECT count(*) FROM schedules WHERE timezone='UTC' AND occurrence_moves='{}' AND local_time=''`).Scan(&count))
			require.Equal(t, 2, count)
		})
	}
}
