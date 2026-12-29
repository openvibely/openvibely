package database

import (
	"database/sql"
	"os"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func checkChannelUpgradeRows(t *testing.T, db *sql.DB, queries ...string) {
	t.Helper()
	for _, query := range queries {
		var ok bool
		require.NoError(t, db.QueryRow(query).Scan(&ok), query)
		require.True(t, ok, query)
	}
}

func migrateChannelsTwice(t *testing.T, db *sql.DB, check func()) {
	t.Helper()
	for range 2 {
		require.NoError(t, goose.Up(db, "."))
		version, err := goose.GetDBVersion(db)
		require.NoError(t, err)
		require.EqualValues(t, latestMigrationVersion, version)
		checkChannelUpgradeRows(t, db, `SELECT count(*)=0 FROM pragma_foreign_key_check`, `SELECT integrity_check='ok' FROM pragma_integrity_check`)
		check()
	}
}

func TestChannelUpgradeCleanInstall(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "clean.db"))
	migrateChannelsTwice(t, db, func() {
		checkChannelUpgradeRows(t, db, `SELECT count(*)=0 FROM channel_connections`, `SELECT count(*)=0 FROM channel_assignments`,
			`SELECT count(*)=0 FROM channel_permissions`, `SELECT count(*)=0 FROM channel_verified_members`,
			`SELECT count(*)=0 FROM channel_runtime`, `SELECT count(*)=0 FROM channel_mailboxes`, `SELECT count(*)=0 FROM x_grants`)
	})
}

func TestChannelUpgradeLegacyBackupRestore(t *testing.T) {
	dir := t.TempDir()
	db := openMigrationFixture(t, 250, filepath.Join(dir, "legacy.db"))
	require.NoError(t, goose.UpTo(db, ".", 262))
	settings := map[string]string{
		"slack_team_id": "T900", "slack_team_name": "Example", "slack_bot_user_id": "UBOT", "slack_bot_token": "fixture-oauth",
		"slack_client_id": "123", "slack_client_secret": "fixture-client", "slack_app_token": "fixture-app", "slack_app_id": "A900",
		"slack_bot_token_source": "manual", "slack_bot_token_override": "fixture-manual", "slack_connected_at": "1700000000", "slack_send_responses": "false",
		"discord_bot_user_id": "900", "discord_bot_token": "fixture-discord", "discord_send_responses": "false",
		"telegram_bot_token": "fixture-telegram", "telegram_offset": "82", "telegram_rich_messages_v2": "true", "telegram_send_responses": "false",
		"send_message_allow_explicit_targets": "true", "send_message_allow_explicit_targets:default": "false",
		"email_address": "inbox@example.invalid", "email_password": "fixture-mail", "email_smtp_host": "smtp.example.invalid",
		"x_account_id": "42", "x_consumer_key": "fixture-key", "x_consumer_secret": "fixture-consumer", "x_access_token": "fixture-access",
		"x_access_token_secret": "fixture-secret", "x_mentions_since_id": "998", "x_mentions_pagination_state": "page-2", "x_send_responses": "false",
	}
	for key, value := range settings {
		_, err := db.Exec(`INSERT OR REPLACE INTO app_settings(key,value) VALUES(?,?)`, key, value)
		require.NoError(t, err)
	}
	_, err := db.Exec(`INSERT INTO slack_authorized_users(id,slack_user_id,mapping_review) VALUES('pending','U18',1);
		INSERT INTO channel_sender_migration_review VALUES('slack','pending','{"project_id":"default"}');
		INSERT INTO discord_authorized_users(id,discord_user_id,application_user_id) VALUES('verified','17','local-owner');
		INSERT INTO discord_sender_identities VALUES('verified','local-owner','local-owner');
		INSERT INTO email_authorized_senders(email_address) VALUES('sender@example.invalid');
		INSERT INTO user_github_connections(user_id,pat,login) VALUES('local-owner','fixture-pat','person');
		INSERT INTO webhook_endpoints(id,project_id,name,path_token,secret,enabled) VALUES('hook','default','Hook','fixture-path','fixture-hook',0);
		INSERT INTO channel_targets(id,project_id,platform,target_kind,name,target_id,thread_id,is_home,default_subject) VALUES
		 ('s','default','slack','channel','ops','C10','100.01',1,''),('t','default','telegram','chat','topic','-20','7',1,''),
		 ('e','default','email','address','inbox','sender@example.invalid','',1,'Status'),('x','default','x','account','news','me','',1,'');
		INSERT INTO tasks(id,project_id,title,created_via) VALUES('task','default','Mention','x');
		INSERT INTO x_task_context(task_id,project_id,account_id,conversation_id,reply_to_tweet_id,x_user_id) VALUES('task','default','42','90','99','17');
		INSERT INTO x_inbound_receipts(tweet_id,project_id,status,task_id) VALUES('99','default','completed','task');
		INSERT INTO thread_inputs(id,scope,project_id,input_mode,content,queue_position,source,x_account_id,x_reply_to_tweet_id) VALUES
		 ('known','chat','default','queued','one',1,'x','42','99'),('foreign','chat','default','queued','two',2,'x','43','88');
		INSERT INTO alerts(id,project_id,title,decision_state,processing_state,publication_json)
		 VALUES('review','default','Publication','pending','unclaimed','{"version_id":"v1","target":"x:#news"}')`)
	require.NoError(t, err)
	checkLegacy := func() {
		for key, value := range settings {
			var got string
			require.NoError(t, db.QueryRow(`SELECT value FROM app_settings WHERE key=?`, key).Scan(&got))
			require.Equal(t, value, got, key)
		}
		checkChannelUpgradeRows(t, db,
			`SELECT mapping_review=1 AND application_user_id='' FROM slack_authorized_users WHERE id='pending'`,
			`SELECT count(*)=1 FROM channel_sender_migration_review WHERE original_id='pending'`,
			`SELECT application_user_id='local-owner' AND verified_by='local-owner' FROM discord_sender_identities WHERE allowlist_id='verified'`,
			`SELECT enabled=0 AND path_token='fixture-path' AND secret='fixture-hook' FROM webhook_endpoints WHERE id='hook'`,
			`SELECT decision_state='pending' AND processing_state='unclaimed' AND publication_json='{"version_id":"v1","target":"x:#news"}' FROM alerts WHERE id='review'`,
			`SELECT count(*)=2 FROM thread_inputs WHERE input_mode='queued' AND input_status='pending' AND source='x'`,
			`SELECT count(*)=4 FROM channel_targets WHERE is_home AND project_id='default'`)
	}
	checkHead := func() {
		checkLegacy()
		checkChannelUpgradeRows(t, db,
			`SELECT count(*)=0 FROM channel_connections WHERE provider IN ('email','x','telegram','slack','discord') AND (enabled OR NOT legacy)`,
			`SELECT count(*)=0 FROM channel_mailboxes`, `SELECT count(*)=0 FROM x_grants`,
			`SELECT count(*)=0 FROM channel_permissions WHERE provider<>'webhook'`,
			`SELECT count(*)=0 FROM channel_assignments WHERE active AND provider<>'webhook'`,
			`SELECT count(*)=0 FROM channel_connections WHERE credential_ref LIKE '%fixture-%' OR config LIKE '%fixture-%'`,
			`SELECT count(*)=1 FROM organization_github_connections WHERE org_id='default' AND user_id='local-owner' AND pat='fixture-pat'`,
			`SELECT count(*)=1 FROM channel_connections WHERE provider='github' AND owner_kind='user' AND owner_id='local-owner' AND enabled`,
			`SELECT enabled=0 AND legacy=0 FROM channel_connections WHERE id='legacy:webhook:hook'`,
			`SELECT checkpoint='998' AND pagination='page-2' FROM channel_runtime WHERE connection_id='legacy:x'`,
			`SELECT count(*)=1 FROM channel_receipts WHERE event_id='99' AND connection_id='legacy:x' AND work_id='task'`,
			`SELECT channel_connection_id='legacy:x' AND x_reply_to_tweet_id='99' FROM thread_inputs WHERE id='known'`,
			`SELECT channel_connection_id='' AND x_reply_to_tweet_id='88' FROM thread_inputs WHERE id='foreign'`,
			`SELECT connection_id='legacy:slack' AND name='ops' AND thread_id='100.01' FROM channel_targets WHERE id='s'`,
			`SELECT connection_id='' AND name='inbox' AND default_subject='Status' FROM channel_targets WHERE id='e'`,
			`SELECT connection_id='' AND target_id='-20' AND thread_id='7' FROM channel_targets WHERE id='t'`)
	}
	// Snapshot while the source is in WAL mode. Restore into a fresh path so
	// no sidecars from the upgraded database can influence the recovery.
	backup := filepath.Join(dir, "backup.db")
	_, err = db.Exec(`VACUUM INTO ?`, backup)
	require.NoError(t, err)
	migrateChannelsTwice(t, db, checkHead)
	require.NoError(t, db.Close())
	data, err := os.ReadFile(backup)
	require.NoError(t, err)
	restored := filepath.Join(dir, "restored.db")
	require.NoError(t, os.WriteFile(restored, data, 0600))
	db = openMigrationTestDB(t, restored)
	version, err := goose.GetDBVersion(db)
	require.NoError(t, err)
	require.EqualValues(t, 262, version)
	checkChannelUpgradeRows(t, db, `SELECT count(*)=0 FROM sqlite_master WHERE name='channel_connections'`, `SELECT pat='fixture-pat' FROM user_github_connections WHERE user_id='local-owner'`)
	checkLegacy()
	migrateChannelsTwice(t, db, checkHead)
}
