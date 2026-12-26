package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestChannelUpgrade263(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	for range 2 {
		db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "fixture.db"))
		require.NoError(t, goose.UpTo(db, ".", 262))
		_, err := db.Exec(`INSERT OR REPLACE INTO app_settings(key,value) VALUES ('slack_bot_user_id','UBOT'),('slack_team_id','T'),('slack_bot_token','fixture'),('telegram_bot_token','fixture'),('email_address','mail@example.org'),('discord_bot_user_id','123'),('x_account_id','42'),('x_access_token','fixture'),('x_mentions_since_id','99'),('x_send_responses','false'),('send_message_allow_explicit_targets','false');
 INSERT INTO user_github_connections(user_id,pat,login) VALUES('local-owner','fixture','login');
 INSERT INTO webhook_endpoints(id,project_id,name,path_token,enabled) VALUES('w','default','Hook','fixture',0);
 INSERT INTO slack_authorized_users(slack_user_id,mapping_review) VALUES ('U1',1);
 INSERT INTO channel_targets(id,project_id,platform,target_kind,name,target_id,thread_id,is_home,default_subject) VALUES ('s','default','slack','channel','ops','C1','thread',1,'subject'),('x','default','x','account','announcements','me','',1,''),('t','default','telegram','chat','room','-123','7',0,'');
 INSERT INTO thread_inputs(id,scope,project_id,input_mode,content,queue_position,source,x_account_id,x_reply_to_tweet_id) VALUES('i','chat','default','queued','fixture',1,'x','42','parent'),('unknown','chat','default','queued','fixture',2,'x','43','other');`)
		require.NoError(t, err)
		for range 2 {
			require.NoError(t, goose.UpTo(db, ".", 263))
			for query, want := range map[string]string{
				`SELECT count(*) FROM channel_connections`:                                                                                    `7`,
				`SELECT count(*) FROM channel_assignments WHERE active=1`:                                                                     `1`,
				`SELECT count(*) FROM channel_connections WHERE enabled=1 OR credential_ref LIKE '%fixture%'`:                                 `0`,
				`SELECT account||scope FROM channel_connections WHERE id='legacy:slack'`:                                                      `UBOTT`,
				`SELECT owner_kind||owner_id FROM channel_connections WHERE provider='github'`:                                                `userlocal-owner`,
				`SELECT credential_ref FROM channel_connections WHERE provider='discord'`:                                                     ``,
				`SELECT channel_connection_id||x_reply_to_tweet_id FROM thread_inputs WHERE id='i'`:                                           `legacy:xparent`,
				`SELECT channel_connection_id FROM thread_inputs WHERE id='unknown'`:                                                          ``,
				`SELECT connection_id||name||thread_id||is_home||default_subject FROM channel_targets WHERE id='s'`:                           `legacy:slackopsthread1subject`,
				`SELECT connection_id FROM channel_targets WHERE id='t'`:                                                                      ``,
				`SELECT name FROM channel_targets WHERE id='x'`:                                                                               `announcements`,
				`SELECT mapping_review||application_user_id FROM slack_authorized_users`:                                                      `1`,
				`SELECT checkpoint FROM channel_runtime`:                                                                                      `99`,
				`SELECT count(*) FROM app_settings WHERE key IN ('x_send_responses','send_message_allow_explicit_targets') AND value='false'`: `2`,
				`SELECT count(*) FROM pragma_foreign_key_check`:                                                                               `0`,
			} {
				var got string
				require.NoError(t, db.QueryRow(query).Scan(&got), query)
				require.Equal(t, want, got, query)
			}
		}
	}
}

func TestChannelUpgrade263SlackCredentials(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "slack.db"))
	require.NoError(t, goose.UpTo(db, ".", 262))
	for _, tc := range []struct{ name, mode, manual, oauth, want string }{
		{"manual only", "manual", "fixture-manual", "", "settings:slack"},
		{"manual fallback", "manual", "  ", "fixture-oauth", "settings:slack"},
		{"oauth ignores inactive override", "oauth", "fixture-manual", "", ""},
		{"oauth only", "oauth", "", "fixture-oauth", "settings:slack"},
		{"missing credentials", "manual", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := db.Exec(`INSERT OR REPLACE INTO app_settings(key,value) VALUES
				('slack_bot_token_source',?),('slack_bot_token_override',?),('slack_bot_token',?)`, tc.mode, tc.manual, tc.oauth)
			require.NoError(t, err)
			require.NoError(t, goose.UpTo(db, ".", 263))
			var ref, manual, oauth string
			require.NoError(t, db.QueryRow(`SELECT credential_ref,
				(SELECT value FROM app_settings WHERE key='slack_bot_token_override'),
				(SELECT value FROM app_settings WHERE key='slack_bot_token')
				FROM channel_connections WHERE id='legacy:slack'`).Scan(&ref, &manual, &oauth))
			require.Equal(t, tc.want, ref)
			require.Equal(t, tc.manual, manual)
			require.Equal(t, tc.oauth, oauth)
			require.NoError(t, goose.DownTo(db, ".", 262))
		})
	}
}

func TestChannelUpgrade264PreservesGrantRevision(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationFixture(t, 250, filepath.Join(t.TempDir(), "assignment.db"))
	require.NoError(t, goose.UpTo(db, ".", 263))
	_, err := db.Exec(`INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled)
		VALUES('bot','x','organization','default','app','42','Bot','fixture',1);
		INSERT INTO channel_assignments(project_id,connection_id,provider,revision) VALUES('default','bot','x',7)`)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, goose.UpTo(db, ".", 264))
		var grant int
		require.NoError(t, db.QueryRow(`SELECT grant_revision FROM channel_assignments WHERE connection_id='bot'`).Scan(&grant))
		require.Equal(t, 7, grant)
		require.NoError(t, goose.DownTo(db, ".", 263))
	}
}
