package database

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/persistence/sqlite/database/migrations"
	"github.com/pressly/goose/v3"
	"github.com/stretchr/testify/require"
)

func TestMigration251TaskModelSelection(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "model-selection.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 250))
	_, err := db.Exec(`INSERT INTO projects(id,name) VALUES('p','P');
 INSERT INTO agent_configs(id,name,model) VALUES('a','A','a');
 INSERT INTO tasks(id,project_id,title,agent_id) VALUES ('t','p','Assigned','a'),('u','p','Unassigned',NULL);`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 251))
	check := func(id, want string) {
		t.Helper()
		var got string
		require.NoError(t, db.QueryRow(`SELECT model_selection FROM tasks WHERE id=?`, id).Scan(&got))
		require.Equal(t, want, got)
	}
	check("t", "explicit")
	check("u", "default")
	_, err = db.Exec(`UPDATE tasks SET model_selection='auto' WHERE id='u';UPDATE tasks SET agent_id=agent_id,priority=4 WHERE id='u';`)
	require.NoError(t, err)
	check("u", "auto")
	_, err = db.Exec(`UPDATE tasks SET agent_id='a' WHERE id='u';UPDATE tasks SET agent_id=NULL WHERE id='t';`)
	require.NoError(t, err)
	check("t", "default")
	check("u", "explicit")
	require.NoError(t, goose.DownTo(db, ".", 250))
}

func TestMigration252PinsOnlyRegularDefaults(t *testing.T) {
	db := openMigrationTestDB(t, filepath.Join(t.TempDir(), "pin.db"))
	goose.SetBaseFS(migrations.FS)
	require.NoError(t, goose.SetDialect("sqlite3"))
	require.NoError(t, goose.UpTo(db, ".", 251))
	_, err := db.Exec(`UPDATE agent_configs SET is_default=0;
 INSERT INTO agent_configs(id,name,model,is_default) VALUES('a','A','a',1),('b','B','b',0);
 INSERT INTO projects(id,name,default_agent_config_id) VALUES('p','P','b'),('q','Q',NULL);
 INSERT INTO tasks(id,project_id,title,model_selection,agent_id) VALUES
 ('project','p','Project','default',NULL),('global','q','Global','default',NULL),('auto','q','Auto','auto',NULL),('explicit','p','Explicit','explicit','a');`)
	require.NoError(t, err)
	require.NoError(t, goose.UpTo(db, ".", 252))
	for id, want := range map[string]string{"global": "explicit:a", "project": "explicit:b", "auto": "auto:", "explicit": "explicit:a"} {
		var got string
		require.NoError(t, db.QueryRow(`SELECT model_selection||':'||COALESCE(agent_id,'') FROM tasks WHERE id=?`, id).Scan(&got))
		require.Equal(t, want, got, id)
	}
	require.NoError(t, goose.DownTo(db, ".", 251))
}
