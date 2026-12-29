package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration279TaskVisibility(t *testing.T) {
	db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "visibility.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 278))
	_, err := db.Exec(`INSERT INTO tasks(id,project_id,title,category,status) VALUES('saved','default','Saved','completed','completed')`)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, goose.UpTo(db, ".", 279))
		var count int
		require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM tasks WHERE id='saved' AND category='completed' AND status='completed' AND archived_at IS NULL AND trashed_at IS NULL`).Scan(&count))
		require.Equal(t, 1, count)
		_, err = db.Exec(`INSERT INTO task_pins(task_id,user_id) VALUES('saved','local-owner')`)
		require.NoError(t, err)
		require.NoError(t, goose.DownTo(db, ".", 278))
	}
}
