package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration253GitActions(t *testing.T) {
	db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "git.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 252))
	_, err := db.Exec(`INSERT INTO projects(id,name) VALUES('p','P'),('q','Q');
 INSERT INTO tasks(id,project_id,title) VALUES('t','p','First'),('u','p','Second'),('other','q','Third');
 INSERT INTO app_settings(key,value) VALUES('project:p:changes_action','{"method":"ff"}');`)
	require.NoError(t, err)
	count := func(want int) {
		t.Helper()
		var n int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM app_settings WHERE key GLOB 'task:*:changes_action' AND value='{"method":"ff"}'`).Scan(&n))
		require.Equal(t, want, n)
	}
	require.NoError(t, goose.UpTo(db, ".", 253))
	count(2)
	require.NoError(t, goose.DownTo(db, ".", 252))
	count(0)
	require.NoError(t, goose.UpTo(db, ".", 253))
	count(2)
	_, err = db.Exec(`DELETE FROM tasks WHERE id='t'`)
	require.NoError(t, err)
	count(1)
}
