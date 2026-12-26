package database

import (
	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
)

func TestMigration245GroupsCredentialsAndPreservesModelIDs(t *testing.T) {
	db := openMigrationFixture(t, 200, filepath.Join(t.TempDir(), "providers.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 244))
	_, err := db.Exec(`INSERT INTO agent_configs(id,name,provider,model,api_key) VALUES ('personal-a','Personal A','openai','model-a','personal-key'),('personal-b','Personal B','openai','model-b','personal-key'),('work-a','Work A','openai','model-a','work-key')`)
	require.NoError(t, err)
	_, err = db.Exec(`UPDATE agent_configs SET is_default=(id='personal-a');
 INSERT INTO projects(id,name,default_agent_config_id) VALUES('identity-project','Identity','work-a');
 INSERT INTO tasks(id,project_id,title,agent_id) VALUES('identity-task','identity-project','Saved task','personal-b');
 INSERT INTO tasks(id,project_id,title,agent_id,category) VALUES('identity-chat','identity-project','Saved chat','work-a','chat');
 INSERT INTO app_settings(key,value) VALUES('conversation.chat.model.identity-project','{"agent_id":"work-a"}');
 INSERT INTO user_preferences(user_id,key,value) VALUES('local-owner','ui.model_favorites','{"personal-b":true,"work-a":true}');`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 245))
	for query, want := range map[string]string{
		`SELECT id FROM agent_configs WHERE is_default=1`:                                             "personal-a",
		`SELECT default_agent_config_id FROM projects WHERE id='identity-project'`:                    "work-a",
		`SELECT agent_id FROM tasks WHERE id='identity-task'`:                                         "personal-b",
		`SELECT agent_id FROM tasks WHERE id='identity-chat'`:                                         "work-a",
		`SELECT value FROM app_settings WHERE key='conversation.chat.model.identity-project'`:         `{"agent_id":"work-a"}`,
		`SELECT value FROM user_preferences WHERE user_id='local-owner' AND key='ui.model_favorites'`: `{"personal-b":true,"work-a":true}`,
	} {
		var got string
		require.NoError(t, db.QueryRow(query).Scan(&got))
		require.Equal(t, want, got, query)
	}
	var a, b, work string
	require.NoError(t, db.QueryRow(`SELECT provider_connection_id FROM agent_configs WHERE id='personal-a'`).Scan(&a))
	require.NoError(t, db.QueryRow(`SELECT provider_connection_id FROM agent_configs WHERE id='personal-b'`).Scan(&b))
	require.NoError(t, db.QueryRow(`SELECT provider_connection_id FROM agent_configs WHERE id='work-a'`).Scan(&work))
	require.NotEmpty(t, a)
	require.Equal(t, a, b)
	require.NotEqual(t, a, work)
	require.NoError(t, goose.DownTo(db, ".", 244))
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM agent_configs WHERE id IN ('personal-a','personal-b','work-a')`).Scan(&count))
	require.Equal(t, 3, count)
}

func TestMigration245PreservesCustomOAuthAccountsAndRestoresOwnerOnRollback(t *testing.T) {
	db := openMigrationFixture(t, 200, filepath.Join(t.TempDir(), "custom-oauth.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 244))
	_, err := db.Exec(`INSERT INTO agent_configs(id,name,provider,model,auth_method,oauth_access_token,oauth_refresh_token,oauth_client_secret,custom_auth_state_json) VALUES
 ('anchor','Custom','openai_compatible','old','oauth','current','refresh-current','secret','{"team_id":"current"}'),
 ('child','Discovered','openai_compatible','new','oauth','stale','refresh-stale','stale-secret','{"team_id":"stale"}'),
 ('other','Other account','openai_compatible','new','oauth','other-token','other-refresh','other-secret','{}');
 UPDATE agent_configs SET is_default=1 WHERE id='child';
 INSERT INTO projects(id,name,default_agent_config_id) VALUES('project','Project','child');
 INSERT INTO tasks(id,project_id,title,agent_id) VALUES('task','project','Task','child');
 INSERT INTO tasks(id,project_id,title,agent_id,category) VALUES('chat','project','Chat','child','chat');
 INSERT INTO user_preferences(user_id,key,value) VALUES('local-owner','ui.model_favorites','{"child":true}');
 INSERT INTO app_settings(key,value) VALUES('conversation.chat.model.project','{"agent_id":"child"}');`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 245))
	for query, want := range map[string]string{
		`SELECT oauth_access_token FROM agent_configs WHERE id='anchor'`:             "current",
		`SELECT oauth_access_token FROM agent_configs WHERE id='child'`:              "stale",
		`SELECT oauth_refresh_token FROM agent_configs WHERE id='child'`:             "refresh-stale",
		`SELECT oauth_client_secret FROM agent_configs WHERE id='child'`:             "stale-secret",
		`SELECT custom_auth_state_json FROM agent_configs WHERE id='child'`:          "{\"team_id\":\"stale\"}",
		`SELECT oauth_access_token FROM agent_configs WHERE id='other'`:              "other-token",
		`SELECT id FROM agent_configs WHERE is_default=1`:                            "child",
		`SELECT default_agent_config_id FROM projects WHERE id='project'`:            "child",
		`SELECT agent_id FROM tasks WHERE id='task'`:                                 "child",
		`SELECT agent_id FROM tasks WHERE id='chat'`:                                 "child",
		`SELECT value FROM user_preferences WHERE key='ui.model_favorites'`:          `{"child":true}`,
		`SELECT value FROM app_settings WHERE key='conversation.chat.model.project'`: `{"agent_id":"child"}`,
	} {
		var got string
		require.NoError(t, db.QueryRow(query).Scan(&got))
		require.Equal(t, want, got, query)
	}
	// Custom OAuth accounts existed independently before provider discovery.
	var distinct int
	require.NoError(t, db.QueryRow(`SELECT count(DISTINCT provider_connection_id) FROM agent_configs WHERE id IN ('anchor','child','other')`).Scan(&distinct))
	require.Equal(t, 3, distinct)
	// Simulate a model created by discovery after upgrade, with owner-only credentials.
	_, err = db.Exec(`DELETE FROM provider_connections WHERE config_id='child';
 UPDATE agent_configs SET provider_connection_id=(SELECT provider_connection_id FROM agent_configs WHERE id='anchor'), oauth_access_token='',oauth_refresh_token='',oauth_client_secret='',custom_auth_state_json='' WHERE id='child';`)
	require.NoError(t, err)
	require.NoError(t, goose.DownTo(db, ".", 244))
	var restored string
	require.NoError(t, db.QueryRow(`SELECT oauth_access_token FROM agent_configs WHERE id='child'`).Scan(&restored))
	require.Equal(t, "current", restored)
}
