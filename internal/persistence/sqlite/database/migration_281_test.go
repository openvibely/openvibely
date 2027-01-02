package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestGitHubFeedbackIdentityUpgrade281(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "feedback.db"))
	require.NoError(t, goose.UpTo(db, ".", 280))
	_, err := db.Exec(`INSERT INTO tasks(id,project_id,title) VALUES('task','default','Review');
 INSERT INTO executions(id,task_id,status) VALUES('run','task','running');
 INSERT INTO thread_inputs(id,scope,project_id,task_id,content,input_mode,input_status,queue_position)
 VALUES('pending','task_thread','default','task','pending','queued','pending',1);
 INSERT INTO github_reviewer_input_provenance VALUES('pending','reviewer');
 INSERT INTO github_reviewer_execution_provenance VALUES('run','reviewer');`)
	require.NoError(t, err)
	for range 2 {
		require.NoError(t, goose.UpTo(db, ".", 281))
		checkChannelUpgradeRows(t, db,
			`SELECT external_user_id IS NULL FROM github_reviewer_input_provenance WHERE input_id='pending' AND reviewer_login='reviewer'`,
			`SELECT external_user_id IS NULL FROM github_reviewer_execution_provenance WHERE execution_id='run' AND reviewer_login='reviewer'`)
		_, err = db.Exec(`INSERT OR IGNORE INTO github_reviewer_execution_provenance VALUES
 ('run','reviewer','',NULL),('run','reviewer','github.com',123),('run','reviewer','github.com',456)`)
		require.NoError(t, err)
		checkChannelUpgradeRows(t, db, `SELECT count(*)=3 FROM github_reviewer_execution_provenance`)
		require.NoError(t, goose.DownTo(db, ".", 280))
		checkChannelUpgradeRows(t, db, `SELECT count(*)=1 FROM github_reviewer_execution_provenance`, `SELECT count(*)=0 FROM pragma_foreign_key_check`)
	}
}

func TestMigration281ChannelAccess(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "channels.db"))
	require.NoError(t, goose.UpTo(db, ".", 280))
	_, err := db.Exec(`INSERT INTO webhook_endpoints (id,project_id,name,path_token,secret,run_as_user_id,prompt_template,git_auto_action,merge_target_branch,task_defaults) VALUES ('hook','default','Current','token','secret','original','{{summary}}','create_pr','develop','{"category":"backlog"}')`)
	require.NoError(t, err)
	check := func() {
		checkChannelUpgradeRows(t, db,
			`SELECT count(*)=1 FROM webhook_endpoints WHERE id='hook' AND project_id='default' AND path_token='token' AND secret='secret' AND prompt_template='{{summary}}' AND git_auto_action='create_pr' AND merge_target_branch='develop' AND json_extract(task_defaults,'$.category')='backlog'`,
			`SELECT count(*)=1 AND min(project_id)='default' AND min(active)=0 FROM channel_assignments WHERE connection_id='legacy:webhook:hook'`,
			`SELECT count(*)=0 FROM pragma_foreign_key_check`)
	}
	for range 2 {
		require.NoError(t, goose.UpTo(db, ".", 281))
		check()
		checkChannelUpgradeRows(t, db,
			`SELECT webhook_actor='' FROM channel_assignments WHERE connection_id='legacy:webhook:hook'`,
			`SELECT count(*)=0 FROM pragma_table_info('webhook_endpoints') WHERE name='run_as_user_id'`)
		require.NoError(t, goose.DownTo(db, ".", 280))
		check()
		checkChannelUpgradeRows(t, db, `SELECT run_as_user_id='' FROM webhook_endpoints WHERE id='hook'`)
	}
}
