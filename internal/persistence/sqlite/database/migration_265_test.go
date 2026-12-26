package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration265ServerAdmin(t *testing.T) {
	db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "admin.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 264))
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('second','bob'); INSERT INTO org_memberships VALUES('default','second','owner')`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 265))
	var owners, admins int
	require.NoError(t, db.QueryRow(`SELECT count(*),sum(is_server_admin) FROM users JOIN org_memberships ON users.id=user_id WHERE role='owner'`).Scan(&owners, &admins))
	require.Equal(t, 2, owners)
	require.Zero(t, admins, "hosted databases must not receive a local grant during migration")
	_, err = db.Exec(`UPDATE users SET is_server_admin=2`)
	require.Error(t, err)
	require.NoError(t, goose.DownTo(db, ".", 264))
	require.NoError(t, goose.UpTo(db, ".", 265))
}
