package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration247CentralizesCustomOAuthWithoutChangingSelections(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "custom-oauth.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 246))
	_, err := db.Exec(`INSERT INTO agent_configs(id,name,provider,model,auth_method,oauth_access_token,oauth_refresh_token,oauth_client_secret,custom_auth_state_json) VALUES
 ('anchor','Custom','openai_compatible','old','oauth','current','refresh-current','secret','{"team_id":"current"}'),
 ('child','Discovered','openai_compatible','new','oauth','stale','refresh-stale','stale-secret','{"team_id":"stale"}'),
 ('other','Other account','openai_compatible','new','oauth','other-token','other-refresh','other-secret','{}');
 INSERT INTO provider_connections(id,name,config_id) VALUES('connection','Custom','anchor');
 UPDATE agent_configs SET provider_connection_id='connection' WHERE id IN ('anchor','child');
 UPDATE agent_configs SET is_default=1 WHERE id='child';
 INSERT INTO projects(id,name,default_agent_config_id) VALUES('project','Project','child');
 INSERT INTO tasks(id,project_id,title,agent_id) VALUES('task','project','Task','child');
 INSERT INTO tasks(id,project_id,title,agent_id,category) VALUES('chat','project','Chat','child','chat');
 INSERT INTO user_preferences(user_id,key,value) VALUES('local-owner','ui.model_favorites','{"child":true}');
 INSERT INTO app_settings(key,value) VALUES('conversation.chat.model.project','{"agent_id":"child"}');`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 247))
	for query, want := range map[string]string{
		`SELECT oauth_access_token FROM agent_configs WHERE id='anchor'`:             "current",
		`SELECT oauth_access_token FROM agent_configs WHERE id='child'`:              "",
		`SELECT oauth_refresh_token FROM agent_configs WHERE id='child'`:             "",
		`SELECT oauth_client_secret FROM agent_configs WHERE id='child'`:             "",
		`SELECT custom_auth_state_json FROM agent_configs WHERE id='child'`:          "",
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
	require.NoError(t, goose.DownTo(db, ".", 246))
	var restored string
	require.NoError(t, db.QueryRow(`SELECT oauth_access_token FROM agent_configs WHERE id='child'`).Scan(&restored))
	require.Equal(t, "current", restored)
}
