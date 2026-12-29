package service

import (
	"context"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/llm/workflow"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestExecuteTaskEditsRefreshesBlockedChildChainConfigAndActivationCreatesGrandchild(t *testing.T) {
	storeEnv := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	taskSvc := NewTaskService(taskRepo, storeEnv.Stores.Attachments, nil)
	project := &models.Project{Name: "Chain Sync"}
	require.NoError(t, projectRepo.Create(ctx, project))

	initialChain := &models.ChainConfiguration{Enabled: true, Trigger: "on_completion", ChildTitle: "Initial child"}
	parent := &models.Task{ProjectID: project.ID, Title: "Parent", Prompt: "parent prompt", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, parent.SetChainConfig(initialChain))
	require.NoError(t, taskSvc.Create(ctx, parent))
	blockedChild := workflow.BuildBlockedChild(*parent, initialChain)
	require.NoError(t, taskSvc.Create(ctx, blockedChild))
	childBefore, err := taskRepo.FindBlockedChildByParent(ctx, parent.ID)
	require.NoError(t, err)
	require.NotNil(t, childBefore)
	require.Equal(t, "{}", childBefore.ChainConfig)

	updatedChain := &models.ChainConfiguration{
		Enabled:    true,
		Trigger:    "on_completion",
		ChildTitle: "Updated child",
		ChildChainConfig: &models.ChainConfiguration{
			Enabled:    true,
			Trigger:    "on_completion",
			ChildTitle: "Grandchild",
		},
	}
	notifications := 0
	taskSvc.SetTaskChainChangedHook(func(_ context.Context, changed *models.Task) {
		notifications++
		require.Equal(t, parent.ID, changed.ID)
		saved, err := taskRepo.GetByID(ctx, changed.ID)
		require.NoError(t, err)
		require.Equal(t, changed.ChainConfig, saved.ChainConfig)
	})
	edits := []TaskEditRequest{{ID: parent.ID, Chain: updatedChain}}
	summary := ExecuteTaskEdits(ctx, edits, project.ID, taskSvc, nil, "")
	require.Equal(t, 1, notifications)
	require.Contains(t, ExecuteTaskEdits(ctx, edits, project.ID, taskSvc, nil, ""), "[TASK_EDITED:"+parent.ID+"]")
	require.Equal(t, 1, notifications, "unchanged follow-up settings should not notify viewers again")
	require.Contains(t, summary, "[TASK_EDITED:"+parent.ID+"]")
	refreshedChild, err := taskRepo.FindBlockedChildByParent(ctx, parent.ID)
	require.NoError(t, err)
	require.NotNil(t, refreshedChild)
	require.Equal(t, childBefore.ID, refreshedChild.ID)
	require.Equal(t, "Updated child", refreshedChild.Title)
	childChain, err := refreshedChild.ParseChainConfig()
	require.NoError(t, err)
	require.True(t, childChain.Enabled)
	require.Equal(t, "Grandchild", childChain.ChildTitle)

	llmSvc := &LLMService{taskRepo: taskRepo, taskSvc: taskSvc}
	require.NoError(t, llmSvc.triggerTaskChain(ctx, *parent, "parent output"))
	activatedChild, err := taskRepo.GetByID(ctx, refreshedChild.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusPending, activatedChild.Status)
	require.Equal(t, "Updated child", activatedChild.Title)
	require.Equal(t, "parent output", activatedChild.Prompt)
	activatedChain, err := activatedChild.ParseChainConfig()
	require.NoError(t, err)
	require.True(t, activatedChain.Enabled)
	require.Equal(t, "Grandchild", activatedChain.ChildTitle)

	require.NoError(t, llmSvc.triggerTaskChain(ctx, *activatedChild, "child output"))
	grandchild, err := taskRepo.FindChainChildByParent(ctx, activatedChild.ID)
	require.NoError(t, err)
	require.NotNil(t, grandchild)
	require.Equal(t, "Grandchild", grandchild.Title)
	require.Equal(t, models.StatusPending, grandchild.Status)
}

func TestExecuteTaskEditsDoesNotRewriteOrDuplicateStartedChainChild(t *testing.T) {
	t.Run("ordinary", func(t *testing.T) { checkStartedChainChild(t, false) })
	t.Run("promoted to swarm lead", func(t *testing.T) { checkStartedChainChild(t, true) })
}

func checkStartedChainChild(t *testing.T, promoted bool) {
	t.Helper()
	storeEnv := teststores.New(t)
	ctx := testOrgContext(t)
	projectRepo := storeEnv.Stores.Projects
	taskRepo := storeEnv.Stores.Tasks
	taskSvc := NewTaskService(taskRepo, storeEnv.Stores.Attachments, nil)
	project := &models.Project{Name: "Started Chain Child"}
	require.NoError(t, projectRepo.Create(ctx, project))

	parent := &models.Task{ProjectID: project.ID, Title: "Parent", Prompt: "parent prompt", Category: models.CategoryBacklog, Status: models.StatusCompleted, Priority: 2}
	require.NoError(t, parent.SetChainConfig(&models.ChainConfiguration{Enabled: true, Trigger: "on_completion", ChildTitle: "Original child"}))
	require.NoError(t, taskSvc.Create(ctx, parent))
	startedChild := &models.Task{ProjectID: project.ID, Title: "Started child", Prompt: "already running", Category: models.CategoryActive, Status: models.StatusPending, Priority: 2, ParentTaskID: &parent.ID, ChainConfig: "{}"}
	require.NoError(t, taskSvc.Create(ctx, startedChild))
	if promoted {
		require.NoError(t, taskRepo.UpdateSwarmFields(ctx, startedChild.ID, models.SwarmRoleParent, models.DynamicSwarm, "{}", 0))
	}

	summary := ExecuteTaskEdits(ctx, []TaskEditRequest{{ID: parent.ID, Chain: &models.ChainConfiguration{Enabled: true, Trigger: "on_completion", ChildTitle: "Edited child"}}}, project.ID, taskSvc, nil, "")
	require.Contains(t, summary, "[TASK_EDITED:"+parent.ID+"]")
	reloadedStarted, err := taskRepo.GetByID(ctx, startedChild.ID)
	require.NoError(t, err)
	require.Equal(t, "Started child", reloadedStarted.Title)
	require.Equal(t, "{}", reloadedStarted.ChainConfig)
	blockedChild, err := taskRepo.FindBlockedChildByParent(ctx, parent.ID)
	require.NoError(t, err)
	require.Nil(t, blockedChild)

	projectTasks, err := taskRepo.ListByProject(ctx, project.ID, "")
	require.NoError(t, err)
	childCount := 0
	for _, task := range projectTasks {
		if task.ParentTaskID != nil && *task.ParentTaskID == parent.ID {
			childCount++
		}
	}
	require.Equal(t, 1, childCount)
	require.False(t, strings.Contains(summary, "Edited child"))
}

func TestRegularChainHiddenChild(t *testing.T) {
	for _, tc := range []struct {
		name, category string
		archive, trash bool
	}{
		{"archive", "active", true, false},
		{"trash", "active", false, true},
		{"trash from archive", "", true, true},
		{"backlog", "backlog", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stores := teststores.New(t).Stores
			ctx := testOrgContext(t)
			workers := NewWorkerService(nil, 0, nil)
			tasks := NewTaskService(stores.Tasks, stores.Attachments, workers)
			llm := &LLMService{taskRepo: stores.Tasks, taskSvc: tasks}
			project := &models.Project{Name: "Chain"}
			require.NoError(t, stores.Projects.Create(ctx, project))
			config := &models.ChainConfiguration{Enabled: true, Trigger: "on_completion", ChildCategory: tc.category}
			parent := &models.Task{ProjectID: project.ID, Title: "Plan", Prompt: "Plan", Category: models.CategoryCompleted, Status: models.StatusCompleted}
			require.NoError(t, parent.SetChainConfig(config))
			require.NoError(t, stores.Tasks.Create(ctx, parent))
			child := workflow.BuildBlockedChild(*parent, config)
			require.NoError(t, stores.Tasks.Create(ctx, child))
			if tc.archive {
				require.NoError(t, tasks.ArchiveTask(ctx, child.ID))
			}
			if tc.trash {
				require.NoError(t, tasks.TrashTask(ctx, child.ID))
			}
			require.NoError(t, llm.triggerTaskChain(ctx, *parent, "Plan output"))
			saved, err := stores.Tasks.GetByID(ctx, child.ID)
			require.NoError(t, err)
			require.NotNil(t, saved)
			if tc.category == "backlog" {
				require.NotNil(t, saved.ArchivedAt)
				require.NotNil(t, saved.TrashedAt)
				require.Equal(t, models.StatusBlocked, saved.Status)
				require.Empty(t, workers.Submitted())
				return
			}
			require.False(t, saved.Hidden())
			require.Equal(t, models.CategoryActive, saved.Category)
			require.Equal(t, models.StatusPending, saved.Status)
			require.Equal(t, "Plan output", saved.Prompt)
			select {
			case submitted := <-workers.Submitted():
				require.Equal(t, child.ID, submitted.ID)
				require.False(t, submitted.Hidden())
				claimed, err := stores.Tasks.ClaimTask(ctx, submitted.ID)
				require.NoError(t, err)
				require.True(t, claimed)
			default:
				t.Fatal("child was not submitted")
			}
		})
	}
}
