package database

import (
	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
	"path/filepath"
	"testing"
)

func TestMigration245GroupsCredentialsAndPreservesModelIDs(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "providers.db"))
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
	require.NoError(t, goose.UpTo(db, ".", 246))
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
