package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration283SteeringAccess(t *testing.T) {
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "steering.db"))
	require.NoError(t, goose.UpTo(db, ".", 282))
	_, err := db.Exec(`INSERT INTO tasks(id,project_id,title,prompt) VALUES('recipient','default','Recipient','prompt');
 INSERT INTO executions(id,task_id,status) VALUES('run','recipient','running'),('deleted','recipient','completed');
 INSERT INTO execution_run_identities(execution_id,user_id) VALUES('run','local-owner');
 INSERT INTO task_mailbox(recipient,sender,kind,body) VALUES('recipient','legacy','message','unknown sender');
 INSERT INTO thread_inputs(id,scope,project_id,task_id,run_execution_id,input_mode,input_status,content,queue_position,author_user_id) VALUES
 ('applied','task_thread','default','recipient','run','steering','applied','one',1,'first'),
 ('prepared','task_thread','default','recipient','run','steering','pending','two',2,'second'),
 ('unsent','task_thread','default','recipient','run','steering','pending','three',3,'third'),
 ('unknown','task_thread','default','recipient','run','steering','applied','four',4,''),
 ('stale','task_thread','default','recipient','deleted','steering','applied','five',5,'stale');
 DELETE FROM executions WHERE id='deleted';
 INSERT INTO thread_input_provider_steering(thread_input_id,steering_id,delivery_state) VALUES('prepared','batch','accepted_ambiguous');`)
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		require.NoError(t, goose.UpTo(db, ".", 283))
		checkChannelUpgradeRows(t, db,
			`SELECT count(*)=1 FROM task_mailbox WHERE actor_user_id IS NULL AND body='unknown sender'`,
			`SELECT count(*)=1 FROM execution_run_identities WHERE manual_web_followup=0`,
			`SELECT count(*)=2 FROM execution_steering_participants WHERE execution_id='run' AND user_id IN ('first','second')`,
			`SELECT count(*)=1 FROM execution_steering_participants WHERE execution_id='run' AND user_id=''`,
			`SELECT count(*)=0 FROM execution_steering_participants WHERE execution_id='deleted'`,
			`SELECT count(*)=0 FROM execution_steering_participants WHERE user_id='third'`)
		require.NoError(t, goose.DownTo(db, ".", 282))
		require.False(t, tableHasColumn(t, db, "thread_inputs", "steering_actor_id"))
		require.False(t, tableHasColumn(t, db, "task_mailbox", "actor_user_id"))
		require.False(t, tableHasColumn(t, db, "execution_run_identities", "manual_web_followup"))
	}
}
