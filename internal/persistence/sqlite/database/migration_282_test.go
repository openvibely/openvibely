package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration282OrganizationAlertsAndChannelNames(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "alerts.db"))
	require.NoError(t, goose.UpTo(db, ".", 281))
	_, err := db.Exec(`INSERT INTO projects(id,name) VALUES('second','Second');
 INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled) VALUES('support','telegram','organization','default','tg','12','Support','channel_bots',1);
 INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES('default','support','telegram'),('second','support','telegram');
 INSERT INTO channel_verified_members VALUES('default','support','outbound.chat','-11','',1,1);
 INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled) VALUES('unassigned','x','organization','default','x','42','Account','x_grants',1);
 INSERT INTO x_apps(client,owner,sealed,cap) VALUES('client','default',X'00',1);
 INSERT INTO x_grants(connection,client,sealed,cap,estimate,problem) VALUES('unassigned','client',X'00',1,1,'reauthorize');
 INSERT INTO alerts(id,project_id,source,idempotency_key,title) VALUES('a','default','channel_auth','channel_auth:support','Failure'),('b','second','channel_auth','channel_auth:support','Failure'),('c','default','x_stream_auth','x_stream_auth:12','Streaming');
 INSERT INTO alert_reads VALUES('a','local-owner');`)
	require.NoError(t, err)
	upgrade := func() {
		t.Helper()
		require.NoError(t, goose.UpTo(db, ".", 282))
		checkChannelUpgradeRows(t, db,
			`SELECT count(*)=2 FROM organization_alerts`,
			`SELECT count(*)=1 FROM organization_alerts WHERE connection_id='support'`,
			`SELECT count(*)=1 FROM organization_alerts WHERE connection_id='unassigned' AND source='x_reauthorize'`,
			`SELECT count(*)=1 FROM organization_alert_reads WHERE user_id='local-owner'`,
			`SELECT count(*)=0 FROM alerts WHERE source='channel_auth'`,
			`SELECT count(*)=1 FROM alerts WHERE id='c'`,
			`SELECT count(*)=1 FROM channel_connections WHERE id='support' AND display_name='Support' AND bot_username=''`,
			`SELECT count(*)=1 FROM channel_verified_members WHERE connection_id='support' AND native_id='-11' AND destination_name=''`,
			`SELECT count(*)=0 FROM pragma_foreign_key_check`)
	}
	upgrade()
	require.NoError(t, goose.DownTo(db, ".", 281))
	checkChannelUpgradeRows(t, db,
		`SELECT count(*)=2 FROM alerts WHERE source='channel_auth'`,
		`SELECT count(*)=2 FROM alert_reads WHERE user_id='local-owner'`,
		`SELECT count(*)=1 FROM channel_verified_members WHERE connection_id='support' AND native_id='-11'`,
		`SELECT count(*)=0 FROM pragma_table_info('channel_connections') WHERE name='bot_username'`,
		`SELECT count(*)=0 FROM pragma_table_info('channel_verified_members') WHERE name='destination_name'`,
		`SELECT count(*)=0 FROM pragma_foreign_key_check`)
	upgrade()
}
