package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration282ChannelAccess(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "channels.db"))
	require.NoError(t, goose.UpTo(db, ".", 281))
	_, err := db.Exec(`INSERT INTO webhook_endpoints (id,project_id,name,path_token,secret,run_as_user_id,prompt_template,git_auto_action,merge_target_branch,task_defaults) VALUES ('hook','default','Current','token','secret','original','{{summary}}','create_pr','develop','{"category":"backlog"}')`)
	require.NoError(t, err)
	check := func() {
		checkChannelUpgradeRows(t, db,
			`SELECT count(*)=1 FROM webhook_endpoints WHERE id='hook' AND project_id='default' AND path_token='token' AND secret='secret' AND prompt_template='{{summary}}' AND git_auto_action='create_pr' AND merge_target_branch='develop' AND json_extract(task_defaults,'$.category')='backlog'`,
			`SELECT count(*)=1 AND min(project_id)='default' AND min(active)=0 FROM channel_assignments WHERE connection_id='legacy:webhook:hook'`,
			`SELECT count(*)=0 FROM pragma_foreign_key_check`)
	}
	for range 2 {
		require.NoError(t, goose.UpTo(db, ".", 282))
		check()
		checkChannelUpgradeRows(t, db,
			`SELECT webhook_actor='' FROM channel_assignments WHERE connection_id='legacy:webhook:hook'`,
			`SELECT count(*)=0 FROM pragma_table_info('webhook_endpoints') WHERE name='run_as_user_id'`)
		require.NoError(t, goose.DownTo(db, ".", 281))
		check()
		checkChannelUpgradeRows(t, db, `SELECT run_as_user_id='' FROM webhook_endpoints WHERE id='hook'`)
	}
}
