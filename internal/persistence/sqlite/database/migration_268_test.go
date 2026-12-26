package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestChannelUpgrade268(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "permissions.db"))
	require.NoError(t, goose.UpTo(db, ".", 267))
	_, err := db.Exec(`INSERT OR REPLACE INTO app_settings(key,value) VALUES ('send_message_allow_explicit_targets:default','false')`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 268))
	require.NoError(t, goose.DownTo(db, ".", 267))
	require.NoError(t, goose.UpTo(db, ".", 268))
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_permissions`).Scan(&count))
	require.Zero(t, count)
	_, err = db.Exec(`INSERT INTO channel_permissions VALUES('default','slack',1,'{}')`)
	require.NoError(t, err)
	require.Error(t, goose.DownTo(db, ".", 267))
	var setting string
	require.NoError(t, db.QueryRow(`SELECT value FROM app_settings WHERE key='send_message_allow_explicit_targets:default'`).Scan(&setting))
	require.Equal(t, "false", setting)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_permissions`).Scan(&count))
	require.Equal(t, 1, count)
}
