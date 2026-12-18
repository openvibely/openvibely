package sqlite

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTaskGitSettingsMigration(t *testing.T) {
	db, err := sql.Open("sqlite", ":memory:")
	require.NoError(t, err)
	defer db.Close()
	db.SetMaxOpenConns(1)
	exec := func(q string) { t.Helper(); _, err := db.Exec(q); require.NoError(t, err) }
	exec(`CREATE TABLE tasks(id INTEGER PRIMARY KEY, auto_merge INTEGER, auto_merge_on_goal_achieved INTEGER,merge_target_branch TEXT,worktree_branch TEXT,worktree_path TEXT,project_id TEXT,status TEXT);
 CREATE TABLE task_goals(task_id INTEGER,goal_id TEXT,status TEXT);
 INSERT INTO tasks(id,auto_merge,auto_merge_on_goal_achieved,merge_target_branch) VALUES (1,0,0,'main'),(2,1,0,'main'),(3,0,1,'main'),(4,1,1,'main');`)
	migration, err := os.ReadFile("database/migrations/253_task_git_automation.sql")
	require.NoError(t, err)
	up, down, ok := strings.Cut(string(migration), "-- +goose Down")
	require.True(t, ok)
	exec(up)
	var got string
	require.NoError(t, db.QueryRow(`SELECT group_concat(choice,',') FROM (SELECT git_auto_action||'/'||git_auto_trigger AS choice FROM tasks ORDER BY id)`).Scan(&got))
	require.Equal(t, "off/completion,merge/completion,merge/goal_achieved,merge/completion", got)
	exec(`UPDATE tasks SET git_auto_action='create_pr',git_auto_trigger='goal_achieved' WHERE id=1;
 UPDATE tasks SET git_auto_run='old',git_auto_error='failed' WHERE id=1;
 UPDATE tasks SET merge_target_branch='develop' WHERE id=1;`)
	require.NoError(t, db.QueryRow(`SELECT git_auto_run||git_auto_error FROM tasks WHERE id=1`).Scan(&got))
	require.Empty(t, got)
	exec(down)
	require.NoError(t, db.QueryRow(`SELECT merge_target_branch FROM tasks WHERE id=4`).Scan(&got))
	require.Equal(t, "main", got)
}
