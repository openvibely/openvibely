package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestChannelInboundUpgrade278(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "inbound.db"))
	require.NoError(t, goose.UpTo(db, ".", 277))
	_, err := db.Exec(`INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled)
 VALUES('bot','slack','organization','default','T1','U9','bot','channel_bots',1);
 INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES('default','bot','slack');`)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, goose.UpTo(db, ".", 278))
		_, err = db.Exec(`INSERT INTO channel_bot_events VALUES('bot','T1|C1|10.01|U1','[]'),('bot','T1|C1|11.01|U1','[]');
 INSERT INTO channel_inbound_events(connection_id,event_id,project_id,origin,conversation,thread)
 SELECT connection_id,event_id,'default','{"Provider":"slack","Scope":"T1","Sender":"U1"}','C1','10.01' FROM channel_bot_events;`)
		require.NoError(t, err)
		for id, want := range map[string]int{"T1|C1|10.01|U1": 1, "T1|C1|11.01|U1": 0} {
			var root int
			require.NoError(t, db.QueryRow(`SELECT slack_root FROM channel_inbound_events WHERE event_id=?`, id).Scan(&root))
			require.Equal(t, want, root)
		}
		require.NoError(t, goose.DownTo(db, ".", 277))
		var remaining int
		require.NoError(t, db.QueryRow(`SELECT count(*) FROM sqlite_schema WHERE name IN ('channel_bot_events','channel_inbound_events')`).Scan(&remaining))
		require.Zero(t, remaining)
	}
}
