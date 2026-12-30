package sqlite

import (
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"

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
	migration, err := os.ReadFile("database/migrations/254_task_git_automation.sql")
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

func TestDeferredGitActionClaimsOnceAndPublishesRunning(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	bus := events.NewBroadcaster()
	tasks := NewTaskRepo(db, bus)
	task := &models.Task{ProjectID: "default", Title: "Goal publication", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "test"}
	require.NoError(t, tasks.Create(ctx, task))
	e := &models.Execution{TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "test"}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, e))
	_, err := db.Exec(`UPDATE tasks SET git_auto_run=? WHERE id=?`, e.ID, task.ID)
	require.NoError(t, err)
	sub, err := bus.Subscribe()
	require.NoError(t, err)
	defer bus.Unsubscribe(sub)
	require.NoError(t, tasks.BeginGitAction(ctx, task.ID, e.ID, "", 0, 0, true))
	require.Error(t, tasks.BeginGitAction(ctx, task.ID, e.ID, "", 0, 0, true))
	select {
	case event := <-sub:
		require.Equal(t, events.TaskStatusChanged, event.Type)
		require.Equal(t, task.ID, event.TaskID)
		require.Equal(t, string(models.StatusRunning), event.Status)
	case <-time.After(time.Second):
		t.Fatal("missing running status during deferred Git action")
	}
}

func TestGitFinalizationMigration(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)
	const old = `Include test results. After the implementation and validation are complete, call github_open_pull_request exactly once for this task and its source issue. Use base "develop" and draft=false. Opening a PR requests human review; it must not approve, merge, release, or deploy anything. Keep approval gates.`
	inbox := &models.Task{ProjectID: "default", Title: "Saved inbox", CreatedVia: "automation:id:inbox", Prompt: old, Category: models.CategoryScheduled, Status: models.StatusCompleted}
	require.NoError(t, repo.Create(ctx, inbox))
	migration, err := os.ReadFile("database/migrations/255_git_finalization.sql")
	require.NoError(t, err)
	up, _, _ := strings.Cut(string(migration), "-- +goose Down")
	_, err = db.Exec(up)
	require.NoError(t, err)
	updated, err := repo.GetByID(ctx, inbox.ID)
	require.NoError(t, err)
	require.Equal(t, `Include test results. After validation, OpenVibely publishes the PR automatically using base "develop" and draft=false. Opening a PR requests human review; it must not approve, merge, release, or deploy anything. Keep approval gates.`, updated.Prompt)
	require.Equal(t, models.GitOff, updated.GitAutoAction)
}

func TestSwarmGitAutomationRequiresMerger(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	tasks := NewTaskRepo(testutil.NewTestDB(t), events.NewBroadcaster())
	parent := models.Task{ProjectID: "default", Title: "Swarm", Prompt: "test", Category: models.CategoryBacklog, Status: models.StatusBlocked, SwarmRole: models.SwarmRoleParent, SwarmConfig: `{"generation":1}`}
	for _, action := range []string{models.GitMerge, models.GitCreatePR} {
		invalid := parent
		invalid.GitAutoAction = action
		require.ErrorContains(t, tasks.Create(ctx, &invalid), "requires the swarm Merger")
	}
	require.NoError(t, tasks.Create(ctx, &parent))
	for _, field := range []string{"auto_merge", "auto_merge_on_goal_achieved", "git_auto_action"} {
		value := "true"
		if field == "git_auto_action" {
			value = models.GitCreatePR
		}
		require.ErrorContains(t, tasks.UpdateDetailProperty(ctx, parent.ID, field, value), "requires the swarm Merger")
	}
	require.ErrorContains(t, tasks.UpdateAutoMergeSettings(ctx, parent.ID, true, nil, "main"), "requires the swarm Merger")
	parent.GitAutoAction = models.GitCreatePR
	require.ErrorContains(t, tasks.Update(ctx, &parent), "requires the swarm Merger")
	stored, err := tasks.GetByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Equal(t, models.GitOff, stored.GitAutoAction)
	parent.SwarmConfig = `{"generation":1,"merger_enabled":true}`
	require.NoError(t, tasks.Update(ctx, &parent))
}

func TestTaskSettingsPreserveConcurrentGitEdits(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	for _, tc := range []struct{ name, initial, field, value, wantAction string }{
		{"trigger edit keeps automation disabled", models.GitMerge, "git_auto_action", models.GitOff, models.GitOff},
		{"action edit keeps goal trigger", models.GitOff, "git_auto_trigger", models.GitGoal, models.GitMerge},
		{"action and trigger change together", models.GitOff, "", "", models.GitMerge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := &models.Task{ProjectID: "default", Title: tc.name, Category: models.CategoryBacklog, Status: models.StatusPending, GitAutoAction: tc.initial}
			require.NoError(t, repo.Create(ctx, task))
			before, err := repo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			edit := *before
			edit.Tag = "feature"
			edit.GitAutoAction = models.GitMerge
			edit.GitAutoTrigger = models.GitGoal
			if tc.field == "git_auto_trigger" {
				edit.GitAutoTrigger = before.GitAutoTrigger
			}
			require.NoError(t, edit.NormalizeGitSettings())
			if tc.field != "" {
				require.NoError(t, repo.UpdateDetailProperty(ctx, task.ID, tc.field, tc.value))
			}
			require.NoError(t, repo.UpdateTaskSettings(ctx, before, &edit))
			var action, trigger, tag string
			var onCompletion, onGoal bool
			require.NoError(t, db.QueryRow(`SELECT git_auto_action,git_auto_trigger,auto_merge,auto_merge_on_goal_achieved,tag FROM tasks WHERE id=?`, task.ID).Scan(&action, &trigger, &onCompletion, &onGoal, &tag))
			require.Equal(t, tc.wantAction, action)
			require.Equal(t, models.GitGoal, trigger)
			require.False(t, onCompletion)
			require.Equal(t, tc.wantAction == models.GitMerge, onGoal)
			require.Equal(t, "feature", tag)
		})
	}
}
