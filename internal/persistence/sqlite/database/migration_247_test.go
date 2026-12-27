package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration247HandoffRoundTrip(t *testing.T) {
	db := openMigrationFixture(t, 200, filepath.Join(t.TempDir(), "handoff.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 246))
	_, err := db.Exec(`INSERT INTO tasks(id,project_id,title) VALUES('handoff','default','Handoff')`)
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		require.NoError(t, goose.UpTo(db, ".", 247))
		_, err = db.Exec(`INSERT INTO task_move_imports(transfer_id,task_id,ready) VALUES('first','handoff',1),('return','handoff',0);
   INSERT INTO task_handoff_lineage(task_id,lineage) VALUES('handoff','["first","return"]')`)
		require.NoError(t, err, "one task must support multiple transfer receipts")
		_, err = db.Exec(`INSERT INTO executions(id,task_id,status) VALUES('blocked','handoff','queued')`)
		require.ErrorContains(t, err, "transfer is not finished")
		require.NoError(t, goose.DownTo(db, ".", 246))
		var count int
		require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM sqlite_master WHERE name IN ('task_moves','task_move_imports','task_handoff_lineage','idx_task_move_import_task','task_move_no_update','task_move_no_execution','task_move_no_input','task_move_import_no_execution','task_move_import_no_input')`).Scan(&count))
		require.Zero(t, count, "rollback must remove all handoff schema objects")
	}
}
