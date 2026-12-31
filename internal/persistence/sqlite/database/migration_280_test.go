package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration280TaskVisibility(t *testing.T) {
	db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "visibility.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 279))
	_, err := db.Exec(`INSERT INTO tasks(id,project_id,title,category,status) VALUES('saved','default','Saved','completed','completed')`)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, goose.UpTo(db, ".", 280))
		var count int
		require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE id='saved' AND category='completed' AND status='completed' AND archived_at IS NULL AND trashed_at IS NULL`).Scan(&count))
		require.Equal(t, 1, count)
		_, err = db.Exec(`INSERT INTO task_pins(task_id,user_id) VALUES('saved','local-owner')`)
		require.NoError(t, err)
		require.NoError(t, goose.DownTo(db, ".", 279))
	}
}

func TestMigration280ScheduleCategory(t *testing.T) {
	db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "schedule.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 279))
	_, err := db.Exec(`INSERT INTO tasks(id,project_id,title,category,status) VALUES('saved','default','Saved','completed','failed');
 INSERT INTO schedules(id,task_id,run_at,repeat_type,repeat_interval,enabled) VALUES('paused','saved',datetime('now'),'daily',1,0)`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 280))
	check := func(category string) {
		t.Helper()
		var count int
		require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE id='saved' AND category=? AND status='failed' AND NOT EXISTS (SELECT 1 FROM executions WHERE task_id='saved')`, category).Scan(&count))
		require.Equal(t, 1, count)
	}
	check("scheduled")
	var paused bool
	require.NoError(t, db.QueryRow(`SELECT enabled=0 AND last_run IS NULL AND next_run IS NULL FROM schedules WHERE id='paused'`).Scan(&paused))
	require.True(t, paused)
	_, err = db.Exec(`INSERT INTO schedules(id,task_id,run_at,repeat_type,repeat_interval,enabled) VALUES('once','saved',datetime('now'),'once',1,1); DELETE FROM schedules WHERE id='paused'`)
	require.NoError(t, err)
	check("scheduled")
	_, err = db.Exec(`DELETE FROM schedules WHERE id='once'`)
	require.NoError(t, err)
	check("backlog")
	require.NoError(t, goose.DownTo(db, ".", 279))
}

func TestMigration280PreservesQueuedOccurrence(t *testing.T) {
	db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "scheduled.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 279))
	_, err := db.Exec(`INSERT INTO tasks(id,project_id,title,category,status) VALUES('t','default','Waiting','scheduled','pending');
 INSERT INTO schedules(id,task_id,run_at,repeat_type,repeat_interval,enabled) VALUES('first','t',datetime('now'),'daily',1,1),('other','t',datetime('now'),'daily',1,0);
 INSERT INTO executions(id,task_id,task_project_id,status) VALUES('run','t','default','queued');
 INSERT INTO schedule_dispatch_admissions(task_id,schedule_id,execution_id,starts_new_context,run_as_user_id) VALUES('t','first','run',1,'local-owner');`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 280))
	check := func(category string) {
		t.Helper()
		var count int
		require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM schedule_dispatch_admissions a JOIN tasks t ON t.id=a.task_id JOIN executions e ON e.id=a.execution_id WHERE t.category=? AND e.status='queued' AND e.id='run' AND a.run_as_user_id='local-owner' AND a.starts_new_context=1`, category).Scan(&count))
		require.Equal(t, 1, count)
	}
	check("scheduled")
	_, err = db.Exec(`DELETE FROM schedules WHERE id='other'`)
	require.NoError(t, err)
	check("scheduled")
	_, err = db.Exec(`DELETE FROM schedules WHERE id='first'`)
	require.NoError(t, err)
	check("active")
	require.NoError(t, goose.DownTo(db, ".", 279))
	var status string
	require.NoError(t, db.QueryRow(`SELECT status FROM executions WHERE id='run'`).Scan(&status))
	require.Equal(t, "cancelled", status)
	require.NoError(t, goose.UpTo(db, ".", 280))
}
