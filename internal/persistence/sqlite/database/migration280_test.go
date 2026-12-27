package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration280ProjectReceipts(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "events.db"))
	require.NoError(t, goose.UpTo(db, ".", 279))
	_, err := db.Exec(`INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,org_id) VALUES('bot','x','organization','default','x','42','test','fixture',1,'default');
 INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES('default','bot','x');
 INSERT INTO channel_receipts VALUES('bot','mention','1','default','task');
 INSERT INTO x_mention_inbox(connection_id,event_id,project_id,assignment,expires,sealed) VALUES('bot','2','default',1,0,X'1234');`)
	require.NoError(t, err)
	for _, v := range []int64{280, 279, 280} {
		if v == 279 {
			require.NoError(t, goose.DownTo(db, ".", v))
		} else {
			require.NoError(t, goose.UpTo(db, ".", v))
		}
		var data string
		require.NoError(t, db.QueryRow(`SELECT work_id||hex(sealed) FROM channel_receipts JOIN x_mention_inbox USING(connection_id,project_id) WHERE channel_receipts.event_id='1' AND x_mention_inbox.event_id='2'`).Scan(&data))
		require.Equal(t, "task1234", data)
	}
	_, err = db.Exec(`INSERT INTO channel_receipts VALUES('bot','mention','2','other','task2')`)
	require.NoError(t, err)
	var n int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM x_mention_inbox`).Scan(&n))
	require.Equal(t, 1, n)
	_, err = db.Exec(`INSERT INTO channel_receipts VALUES('bot','mention','2','default','task3')`)
	require.NoError(t, err)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM x_mention_inbox`).Scan(&n))
	require.Zero(t, n)
	require.Error(t, goose.DownTo(db, ".", 279))
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_receipts`).Scan(&n))
	require.Equal(t, 3, n)
}
