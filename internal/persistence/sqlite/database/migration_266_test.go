package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration266OrganizationSessions(t *testing.T) {
	db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "sessions.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 265))
	_, err := db.Exec(`INSERT INTO user_sessions VALUES('legacy','local-owner',12345)`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 266))
	var org string
	require.NoError(t, db.QueryRow(`SELECT org_id FROM user_sessions WHERE token_hash='legacy' AND expires_at=12345`).Scan(&org))
	require.Equal(t, "default", org)
	_, err = db.Exec(`INSERT INTO user_sessions VALUES('other','local-owner',12345,'second')`)
	require.NoError(t, err)
	require.NoError(t, goose.DownTo(db, ".", 265))
	var token string
	require.NoError(t, db.QueryRow(`SELECT group_concat(token_hash) FROM user_sessions`).Scan(&token))
	require.Equal(t, "legacy", token)
}
