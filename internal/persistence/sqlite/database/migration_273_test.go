package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration273MonthlyDay(t *testing.T) {
	db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "monthly.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 272))
	_, err := db.Exec(`INSERT INTO tasks(id,project_id,title) VALUES('t','default','Monthly');
		INSERT INTO schedules(id,task_id,run_at,next_run,repeat_type,occurrence_moves)
		VALUES ('s','t','2027-02-28 09:00:00','2027-02-28 09:00:00','monthly','{"10":20}')`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 273))
	var day int
	var moves string
	read := func() {
		t.Helper()
		require.NoError(t, db.QueryRow(`SELECT monthly_day, occurrence_moves FROM schedules WHERE id='s'`).Scan(&day, &moves))
	}
	read()
	require.Zero(t, day)
	require.Equal(t, `{"10":20}`, moves)
	_, err = db.Exec(`UPDATE schedules SET monthly_day=31 WHERE id='s'`)
	require.NoError(t, err)
	read()
	require.Equal(t, 31, day)
	require.Equal(t, "{}", moves)
	require.NoError(t, goose.DownTo(db, ".", 272))
	require.NoError(t, goose.UpTo(db, ".", 273))
	read()
	require.Zero(t, day)
}
