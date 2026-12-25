package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration269ResourceOwnership(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "resources.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 268))
	_, err := db.Exec(`INSERT INTO user_github_connections(user_id,pat) VALUES('local-owner','legacy');INSERT INTO tasks(id,title,project_id,category) VALUES('old','old','__all_projects__','chat')`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 269))
	var owner, token string
	require.NoError(t, db.QueryRow(`SELECT chat_org_id,pat FROM tasks JOIN organization_github_connections ON chat_org_id=org_id WHERE tasks.id='old'`).Scan(&owner, &token))
	require.Equal(t, "default", owner)
	require.Equal(t, "legacy", token)
	require.NoError(t, goose.DownTo(db, ".", 268))
	require.NoError(t, db.QueryRow(`SELECT pat FROM user_github_connections WHERE user_id='local-owner'`).Scan(&token))
	require.Equal(t, "legacy", token)
	require.NoError(t, goose.UpTo(db, ".", 269))
	_, err = db.Exec(`UPDATE tasks SET chat_org_id='second' WHERE id='old'`)
	require.NoError(t, err)
	require.Error(t, goose.DownTo(db, ".", 268))
	require.NoError(t, db.QueryRow(`SELECT chat_org_id FROM tasks WHERE id='old'`).Scan(&owner))
	require.Equal(t, "second", owner)
}
