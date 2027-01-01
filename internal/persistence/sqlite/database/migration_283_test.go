package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration283ChannelNames(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "names.db"))
	require.NoError(t, goose.UpTo(db, ".", 282))
	_, err := db.Exec(`INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled) VALUES('support','telegram','organization','default','tg','12','Support','channel_bots',1);
 INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES('default','support','telegram');
 INSERT INTO channel_verified_members VALUES('default','support','outbound.chat','-11','',1,1);`)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, goose.UpTo(db, ".", 283))
		checkChannelUpgradeRows(t, db, `SELECT count(*)=1 FROM channel_connections WHERE id='support' AND display_name='Support' AND bot_username=''`, `SELECT count(*)=1 FROM channel_verified_members WHERE connection_id='support' AND native_id='-11' AND destination_name=''`, `SELECT count(*)=0 FROM pragma_foreign_key_check`)
		require.NoError(t, goose.DownTo(db, ".", 282))
		checkChannelUpgradeRows(t, db, `SELECT count(*)=1 FROM channel_verified_members WHERE connection_id='support' AND native_id='-11'`)
	}
}
