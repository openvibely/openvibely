package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestSlackInboundOrderUpgrade281(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "slack.db"))
	require.NoError(t, goose.UpTo(db, ".", 280))
	_, err := db.Exec(`INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled)
 VALUES('bot','slack','organization','default','T1','U9','bot','channel_bots',1);
 INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES('default','bot','slack');
 INSERT INTO channel_bot_events VALUES('bot','T1|C1|10.01|U1','[]'),('bot','T1|C1|11.01|U1','[]');
 INSERT INTO channel_inbound_events(connection_id,event_id,project_id,origin,conversation,thread,attempts,due)
 SELECT connection_id,event_id,'default','{"Provider":"slack","Scope":"T1","Sender":"U1"}','C1','10.01',3,456 FROM channel_bot_events;`)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, goose.UpTo(db, ".", 281))
		for id, want := range map[string]int{"T1|C1|10.01|U1": 1, "T1|C1|11.01|U1": 0} {
			var root int
			require.NoError(t, db.QueryRow(`SELECT slack_root FROM channel_inbound_events WHERE event_id=? AND thread='10.01' AND attempts=3 AND due=456`, id).Scan(&root))
			require.Equal(t, want, root)
		}
		require.NoError(t, goose.DownTo(db, ".", 280))
	}
}
