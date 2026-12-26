package sqlite

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite/database"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestTaskModelEffort_UsesDedicatedWriter(t *testing.T) {
	connections, err := database.NewReadWrite(filepath.Join(t.TempDir(), "task-effort.db"))
	require.NoError(t, err)
	defer connections.Close()
	unregister := RegisterDedicatedWriter(connections.Reader, connections.Writer)
	defer unregister()

	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	project := createThreadInputProject(t, ctx, connections.Writer)
	task := createThreadInputTask(t, ctx, connections.Writer, project.ID)
	agent := &models.LLMConfig{Name: "Effort test model", Provider: models.ProviderOpenAI, Model: "gpt-5.5", APIKey: "test", ReasoningEffort: "medium"}
	require.NoError(t, NewLLMConfigRepo(connections.Writer).Create(ctx, agent))

	repo := NewTaskRepo(connections.Reader, nil)
	require.NoError(t, repo.SetModelEffort(ctx, task.ID, *agent, "high"))
	effort, err := repo.ModelEffort(ctx, task.ID, *agent)
	require.NoError(t, err)
	require.Equal(t, "high", effort)
}

func TestQueuedTaskClaimUsesEffortCurrentAtClaim(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	config := &models.LLMConfig{Name: "Queued effort model", Provider: models.ProviderOpenAI, Model: "gpt-5.5", APIKey: "test", ReasoningEffort: "medium"}
	require.NoError(t, NewLLMConfigRepo(db).Create(ctx, config))
	taskRepo := NewTaskRepo(db, nil)
	require.NoError(t, taskRepo.UpdateAgentID(ctx, task.ID, config.ID))
	require.NoError(t, taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted))
	inputRepo := NewThreadInputRepo(db)
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: config.ID, InputMode: models.ThreadInputModeQueued, Content: "follow up"}
	require.NoError(t, inputRepo.CreateQueued(ctx, queued))

	// The promoter has the saved default. The user changes effort before claim.
	selected := *config
	require.NoError(t, taskRepo.SetModelEffort(ctx, task.ID, *config, "high"))
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: config.ID, IsFollowup: true}
	require.NoError(t, inputRepo.ClaimQueuedForTaskExecutionWithModel(ctx, queued.ID, exec, &config.ID, &selected))
	require.Equal(t, "high", selected.ReasoningEffort)
	stored, err := NewExecutionRepo(db).GetByID(ctx, exec.ID)
	require.NoError(t, err)
	require.Equal(t, config.ID, stored.AgentConfigID)
}

func TestTaskModelEffort_IsolatedAndModelBound(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewTaskRepo(db, nil)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	other := &models.Task{ProjectID: project.ID, Title: "Other task", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "test"}
	require.NoError(t, repo.Create(ctx, other))
	agent := createThreadInputLLMConfig(t, ctx, db)
	agent.Provider = models.ProviderOpenAI
	agent.Model = "gpt-5.5"
	agent.ReasoningEffort = "medium"
	require.NoError(t, repo.SetModelEffort(ctx, task.ID, *agent, "high"))
	copy := *agent
	require.NoError(t, repo.ApplyModelEffort(ctx, task.ID, &copy))
	require.Equal(t, "high", copy.ReasoningEffort)
	copy = *agent
	require.NoError(t, repo.ApplyModelEffort(ctx, other.ID, &copy))
	require.Equal(t, "medium", copy.ReasoningEffort)
	copy = *agent
	copy.Model = "gpt-5.4"
	require.NoError(t, repo.ApplyModelEffort(ctx, task.ID, &copy))
	require.Equal(t, "medium", copy.ReasoningEffort)
	queue := NewThreadInputRepo(db)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, AgentConfigID: agent.ID, Content: "queued", ReasoningEffort: "high"}
	require.NoError(t, queue.CreateQueued(ctx, input))
	got, err := queue.FindOldestQueuedForChat(ctx, project.ID)
	require.NoError(t, err)
	require.Equal(t, "high", got.ReasoningEffort)
}

func TestTaskModelEffort_SwarmPlannerUsesParentConversation(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewTaskRepo(db, nil)
	project := createThreadInputProject(t, ctx, db)
	parent := &models.Task{ProjectID: project.ID, Title: "Swarm", Category: models.CategoryActive, Status: models.StatusBlocked, SwarmRole: models.SwarmRoleParent}
	require.NoError(t, repo.Create(ctx, parent))
	agent := createThreadInputLLMConfig(t, ctx, db)
	agent.Provider = models.ProviderOpenAI
	agent.Model = "gpt-5.5"
	require.NoError(t, repo.SetModelEffort(ctx, parent.ID, *agent, "high"))
	for _, role := range []models.SwarmRole{models.SwarmRolePlanner, models.SwarmRoleWorker} {
		child := &models.Task{ProjectID: project.ID, Title: string(role), Category: models.CategoryActive, Status: models.StatusPending, ParentTaskID: &parent.ID, SwarmRole: role}
		require.NoError(t, repo.Create(ctx, child))
		effort, err := repo.ModelEffort(ctx, child.ID, *agent)
		require.NoError(t, err)
		if role == models.SwarmRolePlanner {
			require.Equal(t, "high", effort)
		} else {
			require.Empty(t, effort)
		}
		require.NoError(t, repo.SetModelEffort(ctx, child.ID, *agent, ""))
		effort, err = repo.ModelEffort(ctx, child.ID, *agent)
		require.NoError(t, err)
		require.Empty(t, effort)
	}
}

func TestTaskModelPreferenceRollback(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := &models.LLMConfig{Name: "Selection", Provider: models.ProviderOpenAI, Model: "gpt-5.5", APIKey: "test"}
	require.NoError(t, NewLLMConfigRepo(db).Create(ctx, agent))
	repo := NewTaskRepo(db, nil)
	_, err := db.Exec(`CREATE TRIGGER refuse_preference BEFORE INSERT ON user_preferences BEGIN SELECT RAISE(ABORT, 'preference failed'); END`)
	require.NoError(t, err)
	prefs := map[string]string{"ui.task_model.local": "{}"}
	require.ErrorIs(t, repo.SaveTaskModel(ctx, task.ID, agent, "high", "priority", agent.ID, prefs, nil), persistence.ErrOrgDenied)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	err = repo.SaveTaskModel(owner, task.ID, agent, "high", "priority", agent.ID, prefs, nil)
	require.ErrorContains(t, err, "preference failed")
	stored, err := repo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task.AgentID, stored.AgentID)
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM task_model_overrides WHERE task_id=?`, task.ID).Scan(&count))
	require.Zero(t, count)
}
