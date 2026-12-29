package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/attachmentsession"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newTestWorkerService(t *testing.T) *WorkerService {
	t.Helper()
	// Create a worker service with no actual agent service (won't process tasks)
	ws := &WorkerService{
		pending:     make(map[string]bool),
		reserved:    make(map[string]string),
		prepared:    make(map[string]preparedAutomationDispatch),
		numWorkers:  0,
		submitted:   make(chan models.Task, 100),
		cancelFuncs: make(map[string]context.CancelFunc),
	}
	return ws
}

func TestTaskService_ListNormalizesActiveTerminalTasks(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	orphan := &models.Task{
		ProjectID: "default",
		Title:     "Active Cancelled Orphan",
		Category:  models.CategoryActive,
		Status:    models.StatusCancelled,
		Prompt:    "was stopped",
	}
	realQueued := &models.Task{
		ProjectID: "default",
		Title:     "Real Queued Task",
		Category:  models.CategoryActive,
		Status:    models.StatusQueued,
		Prompt:    "queued work",
	}
	require.NoError(t, taskRepo.Create(ctx, orphan))
	require.NoError(t, taskRepo.Create(ctx, realQueued))

	tasks, err := svc.ListByProjectWithCategorySorts(ctx, "default", "", "", "")
	require.NoError(t, err)

	var listedOrphan *models.Task
	var listedQueued *models.Task
	for i := range tasks {
		switch tasks[i].ID {
		case orphan.ID:
			listedOrphan = &tasks[i]
		case realQueued.ID:
			listedQueued = &tasks[i]
		}
	}
	require.NotNil(t, listedOrphan)
	require.Equal(t, models.CategoryBacklog, listedOrphan.Category)
	require.Equal(t, models.StatusCancelled, listedOrphan.Status)
	require.NotNil(t, listedQueued)
	require.Equal(t, models.CategoryActive, listedQueued.Category)
	require.Equal(t, models.StatusQueued, listedQueued.Status)

	storedOrphan, err := taskRepo.GetByID(ctx, orphan.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryBacklog, storedOrphan.Category)
}

func TestTaskService_UpdateCategoryStartsPlannerForBacklogSwarmParent(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	taskSvc := NewTaskService(taskRepo, nil, workerSvc)
	swarmSvc := NewSwarmService(taskSvc, taskRepo, nil, workerSvc)
	taskSvc.SetSwarmService(swarmSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	parent, err := swarmSvc.CreateSwarmTask(ctx, CreateSwarmTaskRequest{ProjectID: "default", Title: "Deferred category swarm", Prompt: "Plan this later", Category: models.CategoryBacklog, MaxWorkers: 2, ReviewerEnabled: true, MergerEnabled: true})
	require.NoError(t, err)
	require.Equal(t, models.CategoryBacklog, parent.Category)
	planner, err := taskRepo.FindSwarmChildByRole(ctx, parent.ID, models.SwarmRolePlanner)
	require.NoError(t, err)
	require.Nil(t, planner)

	require.NoError(t, taskSvc.UpdateCategory(ctx, parent.ID, models.CategoryActive))

	planner, err = taskRepo.FindSwarmChildByRole(ctx, parent.ID, models.SwarmRolePlanner)
	require.NoError(t, err)
	require.NotNil(t, planner)
	assert.Equal(t, models.CategoryActive, planner.Category)
	assert.Equal(t, models.StatusPending, planner.Status)
	storedParent, err := taskRepo.GetByID(ctx, parent.ID)
	require.NoError(t, err)
	assert.Equal(t, models.CategoryActive, storedParent.Category)
	assert.Equal(t, models.StatusBlocked, storedParent.Status)

	select {
	case submitted := <-workerSvc.Submitted():
		assert.Equal(t, planner.ID, submitted.ID)
		assert.NotEqual(t, parent.ID, submitted.ID, "swarm parent must not be submitted as a normal task")
	case <-time.After(time.Second):
		t.Fatal("expected planner to be submitted")
	}
}

func TestTaskService_Create_DefaultsStatus(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Test",
		Prompt:    "test",
	}

	if err := svc.Create(ctx, task); err != nil {
		t.Fatalf("Create: %v", err)
	}

	if task.Status != models.StatusPending {
		t.Errorf("expected Status=pending, got %q", task.Status)
	}
	if task.Category != models.CategoryActive {
		t.Errorf("expected Category=active (default), got %q", task.Category)
	}
}

func TestTaskService_Create_NormalizesPriority(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	svc := NewTaskService(taskRepo, env.Attachments, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	cases := []struct {
		name     string
		priority int
		want     int
	}{
		{name: "missing zero", priority: 0, want: 2},
		{name: "below range", priority: -1, want: 2},
		{name: "above range", priority: 5, want: 2},
		{name: "low", priority: 1, want: 1},
		{name: "normal", priority: 2, want: 2},
		{name: "high", priority: 3, want: 3},
		{name: "urgent", priority: 4, want: 4},
	}

	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			task := &models.Task{
				ProjectID: "default",
				Title:     "Priority " + tt.name,
				Prompt:    "test priority normalization",
				Category:  models.CategoryBacklog,
				Status:    models.StatusPending,
				Priority:  tt.priority,
			}
			require.NoError(t, svc.CreateWithGoal(ctx, task, ""))
			assert.Equal(t, tt.want, task.Priority)

			stored, err := taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Equal(t, tt.want, stored.Priority)
		})
	}
}

func TestTaskService_Update_RejectsInvalidPriority(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	svc := NewTaskService(taskRepo, env.Attachments, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	for _, priority := range []int{0, -1, 5} {
		t.Run(fmt.Sprintf("priority %d", priority), func(t *testing.T) {
			task := &models.Task{
				ProjectID: "default",
				Title:     fmt.Sprintf("Invalid Priority %d", priority),
				Prompt:    "original prompt",
				Category:  models.CategoryBacklog,
				Status:    models.StatusPending,
				Priority:  3,
			}
			require.NoError(t, svc.Create(ctx, task))

			task.Title = "Should Not Persist"
			task.Priority = priority
			err := svc.Update(ctx, task)
			require.ErrorIs(t, err, ErrInvalidTaskPriority)

			stored, err := taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Equal(t, fmt.Sprintf("Invalid Priority %d", priority), stored.Title)
			assert.Equal(t, 3, stored.Priority)
		})
	}
}

func TestTaskService_Update_PersistsValidPriorities(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	svc := NewTaskService(taskRepo, env.Attachments, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	for priority := 1; priority <= 4; priority++ {
		t.Run(fmt.Sprintf("priority %d", priority), func(t *testing.T) {
			initialPriority := 2
			if priority == initialPriority {
				initialPriority = 3
			}
			task := &models.Task{
				ProjectID: "default",
				Title:     fmt.Sprintf("Valid Priority %d", priority),
				Prompt:    "original prompt",
				Category:  models.CategoryBacklog,
				Status:    models.StatusPending,
				Priority:  initialPriority,
			}
			require.NoError(t, svc.Create(ctx, task))

			task.Priority = priority
			require.NoError(t, svc.Update(ctx, task))

			stored, err := taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			assert.Equal(t, priority, stored.Priority)
		})
	}
}

func TestTaskService_Create_NormalizesTitlePromptAndDuplicateCheck(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	svc := NewTaskService(taskRepo, env.Attachments, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	first := &models.Task{
		ProjectID: "default",
		Title:     " Fix checkout ",
		Prompt:    " investigate checkout ",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
	}
	require.NoError(t, svc.Create(ctx, first))
	stored, err := taskRepo.GetByID(ctx, first.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	assert.Equal(t, "Fix checkout", stored.Title)
	assert.Equal(t, "investigate checkout", stored.Prompt)

	duplicate := &models.Task{
		ProjectID: "default",
		Title:     " Fix checkout ",
		Prompt:    "different prompt",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
	}
	require.ErrorIs(t, svc.Create(ctx, duplicate), ErrDuplicateTask)

	tasks, err := taskRepo.ListByProject(ctx, "default", "")
	require.NoError(t, err)
	matches := 0
	for _, task := range tasks {
		if task.Title == "Fix checkout" {
			matches++
		}
	}
	assert.Equal(t, 1, matches)
}

func TestTaskService_CreateAndUpdateRejectNormalizedBlankTitlePrompt(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	svc := NewTaskService(taskRepo, env.Attachments, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	for _, tt := range []struct {
		name string
		task models.Task
		want error
	}{
		{name: "blank title", task: models.Task{ProjectID: "default", Title: " \t\n ", Prompt: "prompt"}, want: ErrTaskTitleRequired},
		{name: "blank prompt", task: models.Task{ProjectID: "default", Title: "Title", Prompt: " \t\n "}, want: ErrTaskPromptRequired},
	} {
		t.Run(tt.name, func(t *testing.T) {
			task := tt.task
			require.ErrorIs(t, svc.Create(ctx, &task), tt.want)
		})
	}

	storedAfterCreateFailures, err := taskRepo.ListByProject(ctx, "default", "")
	require.NoError(t, err)
	assert.Empty(t, storedAfterCreateFailures)

	task := &models.Task{ProjectID: "default", Title: "Valid task", Prompt: "valid prompt", Category: models.CategoryBacklog, Status: models.StatusPending}
	require.NoError(t, svc.Create(ctx, task))

	task.Title = "   "
	task.Prompt = "still valid"
	require.ErrorIs(t, svc.Update(ctx, task), ErrTaskTitleRequired)
	afterBlankTitle, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	assert.Equal(t, "Valid task", afterBlankTitle.Title)
	assert.Equal(t, "valid prompt", afterBlankTitle.Prompt)

	task.Title = "Valid task"
	task.Prompt = "   "
	require.ErrorIs(t, svc.Update(ctx, task), ErrTaskPromptRequired)
	afterBlankPrompt, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	assert.Equal(t, "Valid task", afterBlankPrompt.Title)
	assert.Equal(t, "valid prompt", afterBlankPrompt.Prompt)
}

func TestTaskService_Update_NormalizesTitlePromptAndDuplicateCheck(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	svc := NewTaskService(taskRepo, env.Attachments, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	existing := &models.Task{ProjectID: "default", Title: "Existing title", Prompt: "existing prompt", Category: models.CategoryBacklog, Status: models.StatusPending}
	require.NoError(t, svc.Create(ctx, existing))
	target := &models.Task{ProjectID: "default", Title: "Original title", Prompt: "original prompt", Category: models.CategoryBacklog, Status: models.StatusPending}
	require.NoError(t, svc.Create(ctx, target))

	target.Title = " Trimmed update "
	target.Prompt = " updated prompt "
	require.NoError(t, svc.Update(ctx, target))
	updated, err := taskRepo.GetByID(ctx, target.ID)
	require.NoError(t, err)
	assert.Equal(t, "Trimmed update", updated.Title)
	assert.Equal(t, "updated prompt", updated.Prompt)

	updated.Title = " Existing title "
	updated.Prompt = " conflict prompt "
	require.ErrorIs(t, svc.Update(ctx, updated), ErrDuplicateTask)
	afterConflict, err := taskRepo.GetByID(ctx, target.ID)
	require.NoError(t, err)
	assert.Equal(t, "Trimmed update", afterConflict.Title)
	assert.Equal(t, "updated prompt", afterConflict.Prompt)
}

func TestTaskService_Create_ActiveAutoSubmits(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Active Task",
		Category:  models.CategoryActive,
		Prompt:    "do something",
	}

	svc.Create(ctx, task)

	// Check that the task was submitted to the worker channel
	select {
	case submitted := <-workerSvc.Submitted():
		if submitted.ID != task.ID {
			t.Errorf("expected submitted task ID=%s, got %s", task.ID, submitted.ID)
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("expected task to be auto-submitted to worker channel")
	}
}

func TestTaskService_Create_NonActiveDoesNotSubmit(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Backlog Task",
		Category:  models.CategoryBacklog,
		Prompt:    "do something",
	}

	svc.Create(ctx, task)

	select {
	case <-workerSvc.Submitted():
		t.Error("backlog task should not be auto-submitted")
	case <-time.After(100 * time.Millisecond):
		// Expected - nothing submitted
	}
}

func TestTaskService_RunTask_ResumesGoalPausedByUserStop(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	goalSvc := NewTaskGoalService(env.TaskGoals, taskRepo, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	svc.SetTaskGoalService(goalSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{ProjectID: "default", Title: "Stopped Goal Task", Category: models.CategoryBacklog, Status: models.StatusCancelled, Prompt: "continue"}
	require.NoError(t, taskRepo.Create(ctx, task))
	goal, err := goalSvc.SetGoal(ctx, task.ID, "finish the objective", GoalOptions{Actor: "test"})
	require.NoError(t, err)
	require.NoError(t, goalSvc.PauseActiveGoalStoppedByUser(ctx, task.ID))

	require.NoError(t, svc.RunTask(ctx, task.ID))

	resumed, err := goalSvc.GetGoal(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, resumed)
	assert.Equal(t, goal.GoalID, resumed.GoalID)
	assert.Equal(t, models.TaskGoalStatusActive, resumed.Status)
	assert.Equal(t, "resumed by user", resumed.Reason)
}

func TestTaskService_RunTask_DoesNotResumeExplicitlyPausedGoal(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	goalSvc := NewTaskGoalService(env.TaskGoals, taskRepo, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	svc.SetTaskGoalService(goalSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{ProjectID: "default", Title: "Explicitly Paused Goal Task", Category: models.CategoryBacklog, Status: models.StatusCancelled, Prompt: "continue"}
	require.NoError(t, taskRepo.Create(ctx, task))
	_, err := goalSvc.SetGoal(ctx, task.ID, "finish the objective", GoalOptions{Actor: "test"})
	require.NoError(t, err)
	require.NoError(t, goalSvc.PauseGoal(ctx, task.ID, "user"))

	require.NoError(t, svc.RunTask(ctx, task.ID))

	paused, err := goalSvc.GetGoal(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, paused)
	assert.Equal(t, models.TaskGoalStatusPaused, paused.Status)
	assert.Equal(t, "paused by user", paused.Reason)
}

func TestTaskService_UpdateStatus_RunningActiveResumesGoalPausedByUserStop(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	goalSvc := NewTaskGoalService(env.TaskGoals, taskRepo, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	svc.SetTaskGoalService(goalSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{ProjectID: "default", Title: "Status Start Task", Category: models.CategoryActive, Status: models.StatusCancelled, Prompt: "continue"}
	require.NoError(t, taskRepo.Create(ctx, task))
	goal, err := goalSvc.SetGoal(ctx, task.ID, "finish the objective", GoalOptions{Actor: "test"})
	require.NoError(t, err)
	require.NoError(t, goalSvc.PauseActiveGoalStoppedByUser(ctx, task.ID))

	require.NoError(t, svc.UpdateStatus(ctx, task.ID, models.StatusRunning))

	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, models.StatusPending, updated.Status, "running requests must wait for worker admission")

	resumed, err := goalSvc.GetGoal(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, resumed)
	assert.Equal(t, goal.GoalID, resumed.GoalID)
	assert.Equal(t, models.TaskGoalStatusActive, resumed.Status)
	assert.Equal(t, "resumed by user", resumed.Reason)
}

func TestTaskService_UpdateCategory_ToActiveAutoSubmits(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Moving Task",
		Category:  models.CategoryBacklog,
		Prompt:    "do something",
	}
	svc.Create(ctx, task)

	// Drain any submissions from create
	select {
	case <-workerSvc.Submitted():
	case <-time.After(50 * time.Millisecond):
	}

	// Move to active
	if err := svc.UpdateCategory(ctx, task.ID, models.CategoryActive); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}

	select {
	case submitted := <-workerSvc.Submitted():
		if submitted.ID != task.ID {
			t.Errorf("expected submitted task ID=%s, got %s", task.ID, submitted.ID)
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("expected task to be auto-submitted when moved to active")
	}
}

func TestWorkerService_Submit_DeduplicatesSameTask(t *testing.T) {
	workerSvc := newTestWorkerService(t)

	task := models.Task{
		ID:    "dedup-test-id",
		Title: "Dedup Task",
	}

	// First submit should go through
	workerSvc.Submit(task)

	// Second submit of same task should be skipped
	workerSvc.Submit(task)

	// Only one task should be in the channel
	select {
	case got := <-workerSvc.Submitted():
		if got.ID != task.ID {
			t.Errorf("expected task ID=%s, got %s", task.ID, got.ID)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected one task in channel")
	}

	// Channel should be empty now
	select {
	case got := <-workerSvc.Submitted():
		t.Errorf("expected empty channel, got task %q", got.Title)
	case <-time.After(100 * time.Millisecond):
		// Expected - no duplicate
	}
}

func TestWorkerService_Submit_DifferentTasksAllowed(t *testing.T) {
	workerSvc := newTestWorkerService(t)

	task1 := models.Task{ID: "task-1", Title: "Task 1"}
	task2 := models.Task{ID: "task-2", Title: "Task 2"}
	task3 := models.Task{ID: "task-3", Title: "Task 3"}

	workerSvc.Submit(task1)
	workerSvc.Submit(task2)
	workerSvc.Submit(task3)

	// All three different tasks should be in the channel
	received := 0
	for i := 0; i < 3; i++ {
		select {
		case <-workerSvc.Submitted():
			received++
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("expected 3 tasks, got %d", received)
		}
	}
	if received != 3 {
		t.Errorf("expected 3 tasks, got %d", received)
	}
}

func TestWorkerService_Submit_DedupHoldsDuringExecution(t *testing.T) {
	// Verifies fix for the race condition: when a task is picked up from
	// the channel, the pending map entry should NOT be cleared until after
	// execution completes. This prevents the scheduler from re-submitting
	// the same task between channel drain and ClaimTask.
	workerSvc := newTestWorkerService(t)

	task := models.Task{ID: "race-test-id", Title: "Race Test"}

	// Submit task
	workerSvc.Submit(task)

	// Simulate worker picking up from channel (but NOT calling pending.Delete)
	<-workerSvc.Submitted()

	// The pending entry should still be present (this is the fix:
	// pending.Delete now happens AFTER execution, not when picking up)
	// Try to re-submit — should be deduped
	workerSvc.Submit(task)

	// Channel should be empty (the re-submit was deduped)
	select {
	case got := <-workerSvc.Submitted():
		t.Errorf("expected dedup to prevent re-submission during execution, got task %q", got.Title)
	case <-time.After(100 * time.Millisecond):
		// Expected — dedup prevented re-submission
	}

	// Now simulate execution completing: clear pending
	workerSvc.mu.Lock()
	delete(workerSvc.pending, task.ID)
	workerSvc.queue = nil
	workerSvc.mu.Unlock()

	// After execution completes, re-submit should work
	workerSvc.Submit(task)
	select {
	case got := <-workerSvc.Submitted():
		if got.ID != task.ID {
			t.Errorf("expected task ID=%s, got %s", task.ID, got.ID)
		}
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected task to be re-submittable after execution completes")
	}
}

func TestWorkerService_Resize_IncreasesWorkerCount(t *testing.T) {
	ws := NewWorkerService(nil, 1, nil)
	if ws.NumWorkers() != 1 {
		t.Fatalf("expected 1 worker, got %d", ws.NumWorkers())
	}

	// Resize before Start should just update the count
	ws.Resize(3)
	if ws.NumWorkers() != 3 {
		t.Errorf("expected 3 workers after Resize, got %d", ws.NumWorkers())
	}
}

func TestWorkerService_Resize_DecreasesWorkerCount(t *testing.T) {
	ws := NewWorkerService(nil, 5, nil)

	// Resize before Start
	ws.Resize(2)
	if ws.NumWorkers() != 2 {
		t.Errorf("expected 2 workers after Resize, got %d", ws.NumWorkers())
	}
}

func TestTaskService_UpdateCategory_PromotesQueuedTaskThreadFollowupBeforeOriginalPrompt(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	llmConfigRepo := env.LLMConfigs
	execRepo := env.Executions
	threadInputRepo := env.ThreadInputs
	project := &models.Project{Name: "Manual Active Promotion Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	agent := &models.LLMConfig{Name: "Test Agent", Provider: models.ProviderTest, Model: "test-model", IsDefault: true}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))
	workerSvc := NewWorkerService(nil, 0, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	task := &models.Task{ProjectID: project.ID, Title: "Manual Active Promotion Task", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "original prompt", AgentID: &agent.ID}
	require.NoError(t, taskRepo.Create(ctx, task))
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "queued follow-up"}
	require.NoError(t, threadInputRepo.CreateQueued(ctx, queued))
	svc.SetQueuedTaskThreadFollowupHook(func(ctx context.Context, taskID string) (bool, error) {
		pending, err := threadInputRepo.FindOldestQueuedForTask(ctx, taskID)
		require.NoError(t, err)
		require.NotNil(t, pending)
		exec := &models.Execution{TaskID: taskID, AgentConfigID: pending.AgentConfigID, Status: models.ExecRunning, PromptSent: pending.Content, IsFollowup: true}
		require.NoError(t, env.Fixtures.PromoteQueuedTaskInput(ctx, pending.ID, exec))
		require.NoError(t, taskRepo.UpdateStatus(ctx, taskID, models.StatusQueued))
		return true, nil
	})

	require.NoError(t, svc.UpdateCategory(ctx, task.ID, models.CategoryActive))
	execs, err := execRepo.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, execs, 1)
	assert.Equal(t, "queued follow-up", execs[0].PromptSent)
	assert.True(t, execs[0].IsFollowup)
	select {
	case submitted := <-workerSvc.Submitted():
		t.Fatalf("expected original task not to be submitted, got %s", submitted.Prompt)
	default:
	}
}

func TestTaskService_MoveTasksToActiveLaneRoutesSingleQueuedFollowupAndReturnsLaneConflict(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	taskRepo := env.Tasks
	threadRepo := env.ThreadInputs
	worker := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, env.Attachments, worker)
	task := &models.Task{ProjectID: "default", Title: "Queued followup lane move", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "original prompt"}
	require.NoError(t, taskRepo.Create(ctx, task))
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "queued followup"}
	require.NoError(t, threadRepo.CreateQueued(ctx, input))
	called := 0
	svc.SetQueuedTaskThreadFollowupHook(func(ctx context.Context, taskID string) (bool, error) {
		called++
		require.Equal(t, task.ID, taskID)
		require.NoError(t, taskRepo.UpdateCategory(ctx, taskID, models.CategoryActive))
		require.NoError(t, taskRepo.UpdateStatus(ctx, taskID, models.StatusQueued))
		return true, nil
	})
	err := svc.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending}}, models.StatusRunning)
	require.ErrorIs(t, err, ErrActiveLaneLifecycleRouted)
	require.Equal(t, 1, called)
	loaded, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryActive, loaded.Category)
	require.Equal(t, models.StatusQueued, loaded.Status)
	select {
	case submitted := <-worker.Submitted():
		t.Fatalf("original task prompt was submitted instead of preserving queued followup: %s", submitted.ID)
	default:
	}
}

func TestTaskService_MoveTasksToActiveLaneRoutesSingleFailedFollowupAndReturnsLaneConflict(t *testing.T) {
	for _, status := range []models.ExecutionStatus{models.ExecFailed, models.ExecCancelled} {
		t.Run(string(status), func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			env := teststores.New(t)
			taskRepo := env.Tasks
			execRepo := env.Executions
			worker := newTestWorkerService(t)
			svc := NewTaskService(taskRepo, env.Attachments, worker)
			task := &models.Task{ProjectID: "default", Title: "Failed followup lane move", Category: models.CategoryBacklog, Status: models.TaskStatus(status), Prompt: "original prompt"}
			require.NoError(t, taskRepo.Create(ctx, task))
			require.NoError(t, execRepo.Create(ctx, &models.Execution{TaskID: task.ID, Status: status, PromptSent: "failed followup", IsFollowup: true}))
			called := 0
			svc.SetFailedTaskThreadFollowupRetryHook(func(ctx context.Context, taskID string) (bool, error) {
				called++
				require.Equal(t, task.ID, taskID)
				require.NoError(t, taskRepo.UpdateCategory(ctx, taskID, models.CategoryActive))
				require.NoError(t, taskRepo.UpdateStatus(ctx, taskID, models.StatusQueued))
				return true, nil
			})
			err := svc.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.TaskStatus(status)}}, models.StatusRunning)
			require.ErrorIs(t, err, ErrActiveLaneLifecycleRouted)
			require.Equal(t, 1, called)
			loaded, err := taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.CategoryActive, loaded.Category)
			require.Equal(t, models.StatusQueued, loaded.Status)
			select {
			case submitted := <-worker.Submitted():
				t.Fatalf("original task prompt was submitted instead of preserving failed followup: %s", submitted.ID)
			default:
			}
		})
	}
}

func TestTaskService_MoveTasksToActiveLaneFencesConcurrentLifecycleOwnedTransition(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	taskRepo := env.Tasks
	threadRepo := env.ThreadInputs
	worker := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, env.Attachments, worker)
	task := &models.Task{ProjectID: "default", Title: "Concurrent lifecycle lane move", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "original prompt"}
	require.NoError(t, taskRepo.Create(ctx, task))
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "queued followup"}
	require.NoError(t, threadRepo.CreateQueued(ctx, input))
	svc.SetQueuedTaskThreadFollowupHook(func(routeCtx context.Context, taskID string) (bool, error) {
		exec := &models.Execution{TaskID: taskID, Status: models.ExecQueued, PromptSent: input.Content, IsFollowup: true}
		err := env.Fixtures.PromoteQueuedTaskInput(routeCtx, input.ID, exec)
		return true, err
	})
	svc.beforeActiveLaneLifecycleRoute = func() {
		require.NoError(t, taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted))
	}

	err := svc.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending}}, models.StatusRunning)
	require.ErrorIs(t, err, persistence.ErrActiveLaneTaskChanged)
	loaded, loadErr := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, loadErr)
	require.Equal(t, models.CategoryBacklog, loaded.Category)
	require.Equal(t, models.StatusCompleted, loaded.Status)
	storedInput, inputErr := threadRepo.GetByID(ctx, input.ID)
	require.NoError(t, inputErr)
	require.Equal(t, models.ThreadInputPending, storedInput.InputStatus)
	select {
	case submitted := <-worker.Submitted():
		t.Fatalf("concurrently completed task was submitted: %s", submitted.ID)
	default:
	}
}

func TestTaskService_MoveTasksToActiveLaneFencesConcurrentFailedFollowupTransition(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	taskRepo := env.Tasks
	execRepo := env.Executions
	worker := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, env.Attachments, worker)
	task := &models.Task{ProjectID: "default", Title: "Concurrent failed followup lane move", Category: models.CategoryBacklog, Status: models.StatusFailed, Prompt: "original prompt"}
	require.NoError(t, taskRepo.Create(ctx, task))
	failed := &models.Execution{TaskID: task.ID, Status: models.ExecFailed, PromptSent: "failed followup", IsFollowup: true}
	require.NoError(t, execRepo.Create(ctx, failed))
	svc.SetFailedTaskThreadFollowupRetryHook(func(routeCtx context.Context, taskID string) (bool, error) {
		retry := &models.Execution{TaskID: taskID, Status: models.ExecQueued, PromptSent: failed.PromptSent, IsFollowup: true}
		_, err := execRepo.CreateDirectTaskFollowupOrQueue(routeCtx, retry, &models.ThreadInput{Content: failed.PromptSent})
		return true, err
	})
	svc.beforeActiveLaneLifecycleRoute = func() {
		require.NoError(t, taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted))
	}

	err := svc.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusFailed}}, models.StatusRunning)
	require.ErrorIs(t, err, persistence.ErrActiveLaneTaskChanged)
	loaded, loadErr := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, loadErr)
	require.Equal(t, models.CategoryBacklog, loaded.Category)
	require.Equal(t, models.StatusCompleted, loaded.Status)
	executions, execErr := execRepo.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, execErr)
	require.Len(t, executions, 1)
}

func TestTaskService_MoveTasksToActiveLaneRejectsLifecycleOwnedGroupBeforeSubmission(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	taskRepo := env.Tasks
	threadRepo := env.ThreadInputs
	worker := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, env.Attachments, worker)
	ordinary := &models.Task{ProjectID: "default", Title: "Ordinary lifecycle group card", Category: models.CategoryBacklog, Status: models.StatusPending}
	owned := &models.Task{ProjectID: "default", Title: "Owned lifecycle group card", Category: models.CategoryBacklog, Status: models.StatusPending}
	for _, task := range []*models.Task{ordinary, owned} {
		require.NoError(t, taskRepo.Create(ctx, task))
	}
	require.NoError(t, threadRepo.CreateQueued(ctx, &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: owned.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "queued"}))

	err := svc.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{
		{ID: ordinary.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending},
		{ID: owned.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending},
	}, models.StatusRunning)
	require.ErrorIs(t, err, persistence.ErrActiveLaneLifecycleOwned)
	loaded, loadErr := taskRepo.GetByID(ctx, ordinary.ID)
	require.NoError(t, loadErr)
	require.Equal(t, models.CategoryBacklog, loaded.Category)
	select {
	case submitted := <-worker.Submitted():
		t.Fatalf("batch submitted before lifecycle-owned rejection: %s", submitted.ID)
	default:
	}
}

func TestTaskService_UpdateCategory_RollsBackDeferredActivationWhenReloadFails(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	taskRepo := env.Tasks
	svc := NewTaskService(taskRepo, env.Attachments, newTestWorkerService(t))
	task := &models.Task{
		ProjectID: "default",
		Title:     "Deferred activation reload failure",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "process attachment",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	svc.updateCategoryTaskLoader = func(context.Context, string) (*models.Task, error) {
		return nil, assert.AnError
	}

	require.ErrorIs(t, svc.UpdateCategory(ctx, task.ID, models.CategoryActive), assert.AnError)
	got, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	assert.Equal(t, models.CategoryBacklog, got.Category)
	assert.Equal(t, models.StatusPending, got.Status)
}

func TestTaskService_UpdateCategory_RollsBackDeferredActivationWhenReloadContextIsCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	env := teststores.New(t)
	taskRepo := env.Tasks
	svc := NewTaskService(taskRepo, env.Attachments, newTestWorkerService(t))
	task := &models.Task{
		ProjectID: "default",
		Title:     "Deferred activation cancelled reload",
		Category:  models.CategoryBacklog,
		Status:    models.StatusFailed,
		Prompt:    "retry attachment processing",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	svc.updateCategoryTaskLoader = func(ctx context.Context, _ string) (*models.Task, error) {
		cancel()
		return nil, ctx.Err()
	}

	require.ErrorIs(t, svc.UpdateCategory(ctx, task.ID, models.CategoryActive), context.Canceled)
	got, err := taskRepo.GetByID(context.WithoutCancel(ctx), task.ID)
	require.NoError(t, err)
	assert.Equal(t, models.CategoryBacklog, got.Category)
	assert.Equal(t, models.StatusFailed, got.Status)
}

func TestTaskService_UpdateCategory_QueuedFollowupRetryCreatesOneExecutionAfterActivationFailure(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	execRepo := env.Executions
	threadInputRepo := env.ThreadInputs
	llmConfigRepo := env.LLMConfigs
	workerSvc := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, env.Attachments, workerSvc)
	project := &models.Project{Name: "Deferred queued retry project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	agent := &models.LLMConfig{Name: "Deferred queued retry model", Provider: models.ProviderTest, Model: "test-model"}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))
	task := &models.Task{ProjectID: project.ID, Title: "Deferred queued retry", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "original prompt", AgentID: &agent.ID}
	require.NoError(t, taskRepo.Create(ctx, task))
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "queued follow-up"}
	require.NoError(t, threadInputRepo.CreateQueued(ctx, queued))

	calls := 0
	svc.SetQueuedTaskThreadFollowupHook(func(ctx context.Context, taskID string) (bool, error) {
		calls++
		if calls == 1 {
			return true, assert.AnError
		}
		existing, err := execRepo.ListByTaskChronological(ctx, taskID)
		if err != nil {
			return true, err
		}
		if len(existing) > 0 {
			return true, nil
		}
		exec := &models.Execution{TaskID: taskID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: queued.Content, IsFollowup: true}
		return true, env.Fixtures.PromoteQueuedTaskInput(ctx, queued.ID, exec)
	})

	require.ErrorIs(t, svc.UpdateCategory(ctx, task.ID, models.CategoryActive), assert.AnError)
	got, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	assert.Equal(t, models.CategoryBacklog, got.Category)
	assert.Equal(t, models.StatusPending, got.Status)
	execs, err := execRepo.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, err)
	require.Empty(t, execs)
	pending, err := threadInputRepo.GetByID(ctx, queued.ID)
	require.NoError(t, err)
	assert.Equal(t, models.ThreadInputPending, pending.InputStatus)

	require.NoError(t, svc.UpdateCategory(ctx, task.ID, models.CategoryActive))
	require.NoError(t, svc.UpdateCategory(ctx, task.ID, models.CategoryActive))
	execs, err = execRepo.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, execs, 1)
	assert.Equal(t, queued.Content, execs[0].PromptSent)
	assert.True(t, execs[0].IsFollowup)
	pending, err = threadInputRepo.GetByID(ctx, queued.ID)
	require.NoError(t, err)
	assert.Equal(t, models.ThreadInputApplied, pending.InputStatus)
	select {
	case submitted := <-workerSvc.Submitted():
		t.Fatalf("original task was submitted during queued follow-up retry: %s", submitted.ID)
	default:
	}
}

func TestTaskService_UpdateCategory_FailedFollowupRetryCreatesOneExecutionAfterActivationFailure(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	execRepo := env.Executions
	llmConfigRepo := env.LLMConfigs
	workerSvc := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, env.Attachments, workerSvc)
	project := &models.Project{Name: "Deferred failed retry project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	agent := &models.LLMConfig{Name: "Deferred failed retry model", Provider: models.ProviderTest, Model: "test-model"}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))
	task := &models.Task{ProjectID: project.ID, Title: "Deferred failed retry", Category: models.CategoryBacklog, Status: models.StatusFailed, Prompt: "original prompt", AgentID: &agent.ID}
	require.NoError(t, taskRepo.Create(ctx, task))
	failed := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecFailed, PromptSent: "failed follow-up", IsFollowup: true}
	require.NoError(t, execRepo.Create(ctx, failed))

	calls := 0
	svc.SetFailedTaskThreadFollowupRetryHook(func(ctx context.Context, taskID string) (bool, error) {
		calls++
		if calls == 1 {
			return true, assert.AnError
		}
		active, err := execRepo.HasActiveTaskExecution(ctx, taskID, "")
		if err != nil || active {
			return active, err
		}
		retry := &models.Execution{TaskID: taskID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: failed.PromptSent, IsFollowup: true}
		started, err := execRepo.CreateDirectTaskFollowupOrQueue(ctx, retry, &models.ThreadInput{AgentConfigID: retry.AgentConfigID, Content: retry.PromptSent})
		require.True(t, started, "retry must be admitted directly")
		return true, err
	})

	require.ErrorIs(t, svc.UpdateCategory(ctx, task.ID, models.CategoryActive), assert.AnError)
	got, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	assert.Equal(t, models.CategoryBacklog, got.Category)
	assert.Equal(t, models.StatusFailed, got.Status)
	execs, err := execRepo.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, execs, 1)

	require.NoError(t, svc.UpdateCategory(ctx, task.ID, models.CategoryActive))
	require.NoError(t, svc.UpdateCategory(ctx, task.ID, models.CategoryActive))
	execs, err = execRepo.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, execs, 2)
	queued := 0
	for _, exec := range execs {
		if exec.Status == models.ExecQueued {
			queued++
			assert.Equal(t, failed.PromptSent, exec.PromptSent)
			assert.True(t, exec.IsFollowup)
		}
	}
	assert.Equal(t, 1, queued, "retry must create exactly one queued follow-up execution")
	select {
	case submitted := <-workerSvc.Submitted():
		t.Fatalf("original task was submitted during failed follow-up retry: %s", submitted.ID)
	default:
	}
}

func TestTaskService_RunTask_PromotesQueuedTaskThreadFollowupBeforeOriginalPrompt(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	llmConfigRepo := env.LLMConfigs
	execRepo := env.Executions
	threadInputRepo := env.ThreadInputs
	project := &models.Project{Name: "Manual Run Promotion Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	agent := &models.LLMConfig{Name: "Test Agent", Provider: models.ProviderTest, Model: "test-model", IsDefault: true}
	require.NoError(t, llmConfigRepo.Create(ctx, agent))
	workerSvc := NewWorkerService(nil, 0, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	task := &models.Task{ProjectID: project.ID, Title: "Manual Run Promotion Task", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "original prompt", AgentID: &agent.ID}
	require.NoError(t, taskRepo.Create(ctx, task))
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "queued follow-up"}
	require.NoError(t, threadInputRepo.CreateQueued(ctx, queued))
	svc.SetQueuedTaskThreadFollowupHook(func(ctx context.Context, taskID string) (bool, error) {
		pending, err := threadInputRepo.FindOldestQueuedForTask(ctx, taskID)
		require.NoError(t, err)
		if pending == nil {
			return false, nil
		}
		exec := &models.Execution{TaskID: taskID, AgentConfigID: pending.AgentConfigID, Status: models.ExecRunning, PromptSent: pending.Content, IsFollowup: true}
		if err := env.Fixtures.PromoteQueuedTaskInput(ctx, pending.ID, exec); err != nil {
			return true, err
		}
		require.NoError(t, taskRepo.UpdateStatus(ctx, taskID, models.StatusQueued))
		return true, nil
	})

	require.NoError(t, svc.RunTask(ctx, task.ID))
	execs, err := execRepo.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, execs, 1)
	assert.Equal(t, "queued follow-up", execs[0].PromptSent)
	assert.True(t, execs[0].IsFollowup)
	select {
	case submitted := <-workerSvc.Submitted():
		t.Fatalf("expected original task not to be submitted, got %s", submitted.Prompt)
	default:
	}
}

func TestTaskService_UpdateCategory_RetriesFailedTaskThreadFollowupBeforeOriginalPrompt(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	project := &models.Project{Name: "Manual Active Failed Followup Retry Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	workerSvc := NewWorkerService(nil, 0, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	task := &models.Task{ProjectID: project.ID, Title: "Manual Active Failed Followup Retry Task", Category: models.CategoryBacklog, Status: models.StatusFailed, Prompt: "original prompt"}
	require.NoError(t, taskRepo.Create(ctx, task))
	var retriedTaskID string
	svc.SetFailedTaskThreadFollowupRetryHook(func(ctx context.Context, taskID string) (bool, error) {
		retriedTaskID = taskID
		require.NoError(t, taskRepo.UpdateStatus(ctx, taskID, models.StatusQueued))
		require.NoError(t, taskRepo.UpdateCategory(ctx, taskID, models.CategoryActive))
		return true, nil
	})

	require.NoError(t, svc.UpdateCategory(ctx, task.ID, models.CategoryActive))
	assert.Equal(t, task.ID, retriedTaskID)
	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	assert.Equal(t, models.StatusQueued, updated.Status)
	assert.Equal(t, models.CategoryActive, updated.Category)
	select {
	case submitted := <-workerSvc.Submitted():
		t.Fatalf("expected original task not to be submitted, got %s", submitted.Prompt)
	default:
	}
}

func TestTaskService_RunTask_DoesNotRerunOriginalPromptWhenQueuedFollowupPromotionFails(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	workerSvc := NewWorkerService(nil, 0, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	task := &models.Task{ProjectID: "default", Title: "Promotion Failure", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "original prompt"}
	require.NoError(t, taskRepo.Create(ctx, task))
	svc.SetQueuedTaskThreadFollowupHook(func(ctx context.Context, taskID string) (bool, error) {
		return true, assert.AnError
	})

	err := svc.RunTask(ctx, task.ID)
	require.ErrorIs(t, err, assert.AnError)
	got, getErr := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, getErr)
	assert.Equal(t, models.StatusCompleted, got.Status)
	assert.Equal(t, models.CategoryCompleted, got.Category)
	select {
	case submitted := <-workerSvc.Submitted():
		t.Fatalf("expected original task not to be submitted after promotion failure, got %s", submitted.Prompt)
	default:
	}
}

func TestTaskService_AttachingScheduleKeepsWaitingTaskOnBoard(t *testing.T) {
	t.Run("keep schedule", func(t *testing.T) { checkScheduledRunCompletion(t, false) })
	t.Run("remove last schedule during execution", func(t *testing.T) { checkScheduledRunCompletion(t, true) })
}

func checkScheduledRunCompletion(t *testing.T, removeSchedule bool) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	limit := 1
	project := &models.Project{Name: "Queued schedule", MaxWorkers: &limit}
	require.NoError(t, env.Projects.Create(ctx, project))
	agent := &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test-model"}
	require.NoError(t, env.LLMConfigs.Create(ctx, agent))
	task := &models.Task{ProjectID: project.ID, Title: "Waiting", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "review", AgentID: &agent.ID}
	require.NoError(t, env.Tasks.Create(ctx, task))
	llm := NewLLMService(env.LLMConfigs, env.Executions, env.Tasks, env.Projects, nil, env.Attachments)
	claimed, release := make(chan struct{}), make(chan struct{})
	llm.SetLLMCaller(&testutil.MockLLMCaller{Response: "done", TextOnly: "done", OnCall: func(context.Context, testutil.MockLLMCall) { close(claimed); <-release }})
	worker := NewWorkerService(llm, 2, env.Projects)
	worker.SetTaskRepo(env.Tasks)
	worker.SetLLMConfigRepo(env.LLMConfigs)
	require.True(t, worker.TryAcquireProjectSlot(project.ID))
	worker.SetExecutionRepo(env.Executions)
	worker.Start(ctx)
	defer worker.Stop()
	finish := sync.OnceFunc(func() { close(release) })
	defer finish()
	svc := NewTaskService(env.Tasks, env.Attachments, worker)
	move := persistence.ActiveLaneTaskMove{ID: task.ID, ExpectedCategory: task.Category, ExpectedStatus: task.Status}
	require.NoError(t, svc.MoveTasksToActiveLane(ctx, project.ID, []persistence.ActiveLaneTaskMove{move}, models.StatusPending))
	schedules := NewScheduleActionService(env.Tasks, env.Schedules, worker)
	result, err := schedules.CreateAbsoluteForTask(ctx, CreateAbsoluteScheduleForTaskRequest{ProjectID: project.ID, TaskID: task.ID, RunAt: time.Now().Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1})
	require.NoError(t, err)
	require.Equal(t, 1, worker.QueueSize())
	checkBoard := func(status models.TaskStatus, waiting bool) {
		t.Helper()
		cards, err := svc.ListBoardByProjectWithCategorySorts(ctx, project.ID, "", "", "")
		require.NoError(t, err)
		require.Len(t, cards, 1)
		card, err := svc.BoardTask(ctx, project.ID, task.ID)
		require.NoError(t, err)
		for _, row := range []models.Task{cards[0], *card} {
			require.Equal(t, models.CategoryScheduled, row.Category)
			require.Equal(t, status, row.Status)
			require.Equal(t, waiting, row.WorkerCapacityQueued)
		}
	}
	checkBoard(models.StatusRunning, true)
	worker.ReleaseProjectSlot(project.ID)
	worker.DispatchNext()
	select {
	case <-claimed:
	case <-time.After(3 * time.Second):
		t.Fatal("queued task was not claimed")
	}
	checkBoard(models.StatusRunning, false)
	want := models.CategoryScheduled
	if removeSchedule {
		require.NoError(t, env.Schedules.Delete(ctx, result.Schedule.ID))
		want = models.CategoryCompleted
	}
	finish()
	require.Eventually(t, func() bool { return worker.TotalRunning() == 0 }, 5*time.Second, 20*time.Millisecond)
	card, err := svc.BoardTask(ctx, project.ID, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCompleted, card.Status)
	require.Equal(t, want, card.Category)
}

func TestTaskService_CancelAfterAttachingSchedule(t *testing.T) {
	for _, action := range []string{"stop", "archive", "trash", "idle"} {
		t.Run(action, func(t *testing.T) {
			ctx := testOrgContext(t)
			env := teststores.New(t)
			worker := newTestWorkerService(t)
			worker.SetExecutionRepo(env.Executions)
			worker.llmSvc = &LLMService{}
			svc := NewTaskService(env.Tasks, env.Attachments, worker)
			task := &models.Task{ProjectID: "default", Title: "Waiting", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "review"}
			require.NoError(t, env.Tasks.Create(ctx, task))
			if action != "idle" {
				move := persistence.ActiveLaneTaskMove{ID: task.ID, ExpectedCategory: task.Category, ExpectedStatus: task.Status}
				require.NoError(t, svc.MoveTasksToActiveLane(ctx, task.ProjectID, []persistence.ActiveLaneTaskMove{move}, models.StatusPending))
				require.Equal(t, 1, worker.QueueSize())
			}
			schedules := NewScheduleActionService(env.Tasks, env.Schedules, worker)
			_, err := schedules.CreateAbsoluteForTask(ctx, CreateAbsoluteScheduleForTaskRequest{ProjectID: task.ProjectID, TaskID: task.ID, RunAt: time.Now().Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1})
			require.NoError(t, err)
			before, err := env.Schedules.ListByTask(ctx, task.ID)
			require.NoError(t, err)
			require.Len(t, before, 1)
			observed, cutoff, err := svc.ObserveTaskCancellation(ctx, task.ID)
			require.NoError(t, err)
			assert.Equal(t, action != "idle", models.TaskIsUserCancellable(observed))
			switch action {
			case "stop":
				require.NoError(t, svc.CancelTaskObserved(ctx, observed, cutoff))
			case "archive":
				require.NoError(t, svc.ArchiveTask(ctx, task.ID))
			case "trash":
				require.NoError(t, svc.TrashTask(ctx, task.ID))
			case "idle":
				require.Error(t, svc.CancelTask(ctx, task.ID))
			}
			require.Zero(t, worker.QueueSize())
			runs, err := env.Executions.ListByTask(ctx, task.ID)
			require.NoError(t, err)
			if action == "idle" {
				require.Empty(t, runs)
			} else {
				require.Len(t, runs, 1)
				require.Equal(t, models.ExecCancelled, runs[0].Status)
			}
			if action == "archive" || action == "trash" {
				require.NoError(t, svc.RestoreTask(ctx, task.ID))
			}
			current, err := env.Tasks.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.CategoryScheduled, current.Category)
			if action == "idle" {
				require.Equal(t, models.StatusPending, current.Status)
			} else {
				require.Equal(t, models.StatusCancelled, current.Status)
			}
			after, err := env.Schedules.ListByTask(ctx, task.ID)
			require.NoError(t, err)
			require.Len(t, after, 1)
			require.Equal(t, before[0].ID, after[0].ID)
			require.True(t, after[0].Enabled)
			require.Equal(t, models.RepeatDaily, after[0].RepeatType)
			require.NotNil(t, after[0].NextRun)
			require.True(t, before[0].NextRun.Equal(*after[0].NextRun), "next run changed from %v to %v", before[0].NextRun, after[0].NextRun)
		})
	}
}

func TestTaskService_RunTask_ScheduledReservationSurvivesRestart(t *testing.T) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	task := &models.Task{ProjectID: "default", Title: "Manual scheduled run", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "review"}
	require.NoError(t, env.Tasks.Create(ctx, task))
	require.NoError(t, env.Schedules.Create(ctx, &models.Schedule{TaskID: task.ID, RunAt: time.Now().Add(time.Hour), RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}))
	before, err := env.Schedules.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, before, 1)
	worker := newTestWorkerService(t)
	svc := NewTaskService(env.Tasks, env.Attachments, worker)
	idle, err := svc.BoardTask(ctx, task.ProjectID, task.ID)
	require.NoError(t, err)
	require.False(t, idle.WorkerCapacityQueued)
	require.NoError(t, svc.RunTask(ctx, task.ID))
	require.NoError(t, svc.RunTask(ctx, task.ID))
	id := worker.reserved[task.ID]
	require.NotEmpty(t, id)
	reset, err := env.Tasks.ResetOrphanedRunning(ctx)
	require.NoError(t, err)
	require.Zero(t, reset)
	fresh := newTestWorkerService(t)
	fresh.taskRepo = env.Tasks
	fresh.admissionOpen = func() bool { return false } // Hold capacity while inspecting recovery.
	fresh.Start(ctx)
	defer fresh.Stop()
	fresh.ReconcileReservedTasks(ctx)
	require.Equal(t, 1, fresh.QueueSize())
	require.Equal(t, id, fresh.reserved[task.ID])
	claim, ok, err := env.Tasks.ClaimReservedTaskForDispatch(ctx, task.ID, id)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, models.CategoryScheduled, claim.Task.Category)
	require.False(t, claim.Task.ScheduledRun)
	_, ok, err = env.Tasks.ClaimReservedTaskForDispatch(ctx, task.ID, id)
	require.NoError(t, err)
	require.False(t, ok)
	after, err := env.Schedules.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestTaskService_RunTask_ResetsStatusAndSubmits(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	workerSvc.execRepo = env.Executions
	workerSvc.llmSvc = &LLMService{}
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Run Test",
		Category:  models.CategoryScheduled,
		Prompt:    "do something",
	}
	require.NoError(t, svc.Create(ctx, task))
	require.NoError(t, env.Schedules.Create(ctx, &models.Schedule{TaskID: task.ID, RunAt: time.Now().Add(time.Hour), RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: false}))

	// Drain create submission
	select {
	case <-workerSvc.Submitted():
	case <-time.After(50 * time.Millisecond):
	}

	// Manually set status to completed
	taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted)

	// RunTask reserves the running lane while the execution waits for capacity.
	if err := svc.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask: %v", err)
	}

	got, _ := taskRepo.GetByID(ctx, task.ID)
	require.Equal(t, models.CategoryScheduled, got.Category)
	card, err := svc.BoardTask(ctx, task.ProjectID, task.ID)
	require.NoError(t, err)
	require.True(t, card.WorkerCapacityQueued)
	observed, _, err := svc.ObserveTaskCancellation(ctx, task.ID)
	require.NoError(t, err)
	require.True(t, models.TaskIsUserCancellable(observed))
	require.Equal(t, models.StatusRunning, got.Status)

	select {
	case submitted := <-workerSvc.Submitted():
		if submitted.ID != task.ID {
			t.Errorf("expected submitted task ID=%s, got %s", task.ID, submitted.ID)
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("expected task to be submitted via RunTask")
	}

	require.NoError(t, svc.CancelTask(ctx, task.ID))
	require.Zero(t, workerSvc.QueueSize())
	queued, err := taskRepo.ListReservedActiveLaneAdmissions(ctx)
	require.NoError(t, err)
	require.Empty(t, queued)
	got, err = taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, got.Category)
	require.Equal(t, models.StatusCancelled, got.Status)
}

func TestTaskService_RunTask_MovesBacklogToActive(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create a task in backlog category
	task := &models.Task{
		ProjectID: "default",
		Title:     "Backlog Task",
		Category:  models.CategoryBacklog,
		Prompt:    "do something",
	}
	svc.Create(ctx, task)

	// Drain create submission
	select {
	case <-workerSvc.Submitted():
	case <-time.After(50 * time.Millisecond):
	}

	// RunTask should move to active category and set status to pending
	if err := svc.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask: %v", err)
	}

	got, _ := taskRepo.GetByID(ctx, task.ID)
	if got.Category != models.CategoryActive {
		t.Errorf("expected Category=active after RunTask, got %q", got.Category)
	}
	if got.Status != models.StatusPending {
		t.Errorf("expected Status=pending after RunTask, got %q", got.Status)
	}

	select {
	case submitted := <-workerSvc.Submitted():
		if submitted.ID != task.ID {
			t.Errorf("expected submitted task ID=%s, got %s", task.ID, submitted.ID)
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("expected task to be submitted via RunTask")
	}
}

func TestTaskService_RunTask_KeepsActiveCategory(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create task in backlog, then manually move to active via repo
	// (avoids Create auto-submit which causes dedup issues in test)
	task := &models.Task{
		ProjectID: "default",
		Title:     "Active Task",
		Category:  models.CategoryBacklog,
		Prompt:    "do something",
	}
	svc.Create(ctx, task)

	// Drain create submission (backlog tasks don't auto-submit, but drain just in case)
	select {
	case <-workerSvc.Submitted():
	case <-time.After(50 * time.Millisecond):
	}

	// Move to active directly in the DB
	taskRepo.UpdateCategory(ctx, task.ID, models.CategoryActive)

	if err := svc.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask: %v", err)
	}

	got, _ := taskRepo.GetByID(ctx, task.ID)
	if got.Category != models.CategoryActive {
		t.Errorf("expected Category=active (unchanged), got %q", got.Category)
	}

	select {
	case <-workerSvc.Submitted():
	case <-time.After(100 * time.Millisecond):
		t.Error("expected task to be submitted")
	}
}

func TestTaskService_RunTask_RunningNoOpDoesNotSubmit(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Running No-op",
		Category:  models.CategoryBacklog,
		Prompt:    "do something",
	}
	svc.Create(ctx, task)

	if err := taskRepo.UpdateCategory(ctx, task.ID, models.CategoryActive); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}
	if err := taskRepo.UpdateStatus(ctx, task.ID, models.StatusRunning); err != nil {
		t.Fatalf("UpdateStatus running: %v", err)
	}

	if err := svc.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask: %v", err)
	}

	got, _ := taskRepo.GetByID(ctx, task.ID)
	if got.Status != models.StatusRunning {
		t.Errorf("expected Status=running to remain unchanged, got %q", got.Status)
	}

	select {
	case submitted := <-workerSvc.Submitted():
		t.Errorf("expected no submit for running task, got task ID=%s", submitted.ID)
	case <-time.After(100 * time.Millisecond):
		// Expected no-op
	}
}

func TestTaskService_RunTask_QueuedNoOpDoesNotSubmit(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Queued No-op",
		Category:  models.CategoryBacklog,
		Prompt:    "do something",
	}
	svc.Create(ctx, task)

	if err := taskRepo.UpdateCategory(ctx, task.ID, models.CategoryActive); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}
	if err := taskRepo.UpdateStatus(ctx, task.ID, models.StatusQueued); err != nil {
		t.Fatalf("UpdateStatus queued: %v", err)
	}

	if err := svc.RunTask(ctx, task.ID); err != nil {
		t.Fatalf("RunTask: %v", err)
	}

	got, _ := taskRepo.GetByID(ctx, task.ID)
	if got.Status != models.StatusQueued {
		t.Errorf("expected Status=queued to remain unchanged, got %q", got.Status)
	}

	select {
	case submitted := <-workerSvc.Submitted():
		t.Errorf("expected no submit for queued task, got task ID=%s", submitted.ID)
	case <-time.After(100 * time.Millisecond):
		// Expected no-op
	}
}

func TestTaskService_MoveCompletedActiveToCompleted(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	projectB := &models.Project{Name: "Move completed service project B"}
	require.NoError(t, env.Projects.Create(ctx, projectB))

	// Create tasks in various states
	completedActive := &models.Task{
		ProjectID: "default",
		Title:     "Completed Active",
		Category:  models.CategoryActive,
		Status:    models.StatusCompleted,
		Prompt:    "p",
	}
	pendingActive := &models.Task{
		ProjectID: "default",
		Title:     "Pending Active",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	foreignCompletedActive := &models.Task{
		ProjectID: projectB.ID,
		Title:     "Foreign Completed Active",
		Category:  models.CategoryActive,
		Status:    models.StatusCompleted,
		Prompt:    "p",
	}

	taskRepo.Create(ctx, completedActive)
	taskRepo.Create(ctx, pendingActive)
	taskRepo.Create(ctx, foreignCompletedActive)

	// Drain any auto-submissions from active category
	for i := 0; i < 2; i++ {
		select {
		case <-workerSvc.Submitted():
		case <-time.After(50 * time.Millisecond):
		}
	}

	_, err := svc.MoveCompletedActiveToCompleted(ctx, " ")
	require.ErrorIs(t, err, ErrTaskProjectScopeRequired)

	// Move completed active tasks
	count, err := svc.MoveCompletedActiveToCompleted(ctx, "default")
	if err != nil {
		t.Fatalf("MoveCompletedActiveToCompleted: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 task moved, got %d", count)
	}

	// Verify the completed task was moved to completed category
	movedTask, _ := taskRepo.GetByID(ctx, completedActive.ID)
	if movedTask.Category != models.CategoryCompleted {
		t.Errorf("expected completed task moved to completed category, got %q", movedTask.Category)
	}

	// Verify the pending task remained in active
	unchangedTask, _ := taskRepo.GetByID(ctx, pendingActive.ID)
	if unchangedTask.Category != models.CategoryActive {
		t.Errorf("expected pending task to remain active, got %q", unchangedTask.Category)
	}

	foreignTask, _ := taskRepo.GetByID(ctx, foreignCompletedActive.ID)
	if foreignTask.Category != models.CategoryActive {
		t.Errorf("expected foreign task to remain active, got %q", foreignTask.Category)
	}
}

func TestTaskService_Create_DuplicateTitle(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task1 := &models.Task{
		ProjectID: "default",
		Title:     "Duplicate Task",
		Category:  models.CategoryActive,
		Prompt:    "do something",
	}
	if err := svc.Create(ctx, task1); err != nil {
		t.Fatalf("Create first task: %v", err)
	}

	// Drain auto-submission
	select {
	case <-workerSvc.Submitted():
	case <-time.After(50 * time.Millisecond):
	}

	// Attempt to create another task with the same title
	task2 := &models.Task{
		ProjectID: "default",
		Title:     "Duplicate Task",
		Category:  models.CategoryBacklog,
		Prompt:    "do something else",
	}
	err := svc.Create(ctx, task2)
	if err != ErrDuplicateTask {
		t.Errorf("expected ErrDuplicateTask, got %v", err)
	}
}

func TestTaskService_Update_DuplicateTitle(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task1 := &models.Task{
		ProjectID: "default",
		Title:     "Task 1",
		Category:  models.CategoryActive,
		Prompt:    "do something",
	}
	task2 := &models.Task{
		ProjectID: "default",
		Title:     "Task 2",
		Category:  models.CategoryActive,
		Prompt:    "do something else",
	}
	svc.Create(ctx, task1)
	svc.Create(ctx, task2)

	// Drain auto-submissions
	for i := 0; i < 2; i++ {
		select {
		case <-workerSvc.Submitted():
		case <-time.After(50 * time.Millisecond):
		}
	}

	// Try to update task2 to have the same title as task1
	task2.Title = "Task 1"
	err := svc.Update(ctx, task2)
	if err != ErrDuplicateTask {
		t.Errorf("expected ErrDuplicateTask, got %v", err)
	}
}

func TestTaskService_Delete_StopsDynamicSwarm(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	tasks := teststores.New(t).Tasks
	pool := newTestWorkerService(t)
	pool.taskRepo = tasks
	svc := NewTaskService(tasks, nil, pool)
	lead := &models.Task{ProjectID: "default", Title: "Lead", Category: models.CategoryActive, Status: models.StatusRunning}
	require.NoError(t, tasks.Create(ctx, lead))
	all := []*models.Task{lead}
	for _, status := range []models.TaskStatus{models.StatusRunning, models.StatusQueued, models.StatusPending} {
		child := &models.Task{ProjectID: lead.ProjectID, Title: string(status), Category: models.CategoryActive, Status: status, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
		require.NoError(t, tasks.Create(ctx, child))
		all = append(all, child)
	}
	chain := &models.Task{ProjectID: lead.ProjectID, Title: "Chain", Category: models.CategoryBacklog, Status: models.StatusPending, ParentTaskID: &lead.ID}
	require.NoError(t, tasks.Create(ctx, chain))
	for _, task := range all[2:] {
		pool.queue = append(pool.queue, *task)
		pool.pending[task.ID] = true
	}
	leadCtx, cancelLead := context.WithCancel(ctx)
	defer cancelLead()
	pool.RegisterCancel(lead.ID, cancelLead)
	workerCtx, cancelWorker := context.WithCancel(ctx)
	defer cancelWorker()
	pool.RegisterCancel(all[1].ID, cancelWorker)
	deleted, err := svc.DeleteWithResult(ctx, lead.ID)
	require.NoError(t, err)
	require.True(t, deleted)
	require.ErrorIs(t, leadCtx.Err(), context.Canceled)
	require.ErrorIs(t, workerCtx.Err(), context.Canceled)
	require.Zero(t, pool.QueueSize())
	for _, task := range all {
		got, err := tasks.GetByID(ctx, task.ID)
		require.NoError(t, err)
		require.Nil(t, got)
	}
	got, err := tasks.GetByID(ctx, chain.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Nil(t, got.ParentTaskID)
}

func TestTaskService_Delete_TerminalizesRetainedSwarmChildren(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, nil, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	parent := &models.Task{ProjectID: "default", Title: "Deleted swarm", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p", SwarmRole: models.SwarmRoleParent, SwarmStatus: "current"}
	require.NoError(t, taskRepo.Create(ctx, parent))
	worker := &models.Task{ProjectID: "default", Title: "Deleted swarm · Worker", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "p", ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: "running"}
	reviewer := &models.Task{ProjectID: "default", Title: "Deleted swarm · Reviewer", Category: models.CategoryActive, Status: models.StatusBlocked, Prompt: "p", ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleReviewer, SwarmStatus: "pending"}
	integrator := &models.Task{ProjectID: "default", Title: "Deleted swarm · Integrator", Category: models.CategoryActive, Status: models.StatusBlocked, Prompt: "p", ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleLegacyIntegrator, SwarmStatus: "pending"}
	require.NoError(t, taskRepo.Create(ctx, worker))
	require.NoError(t, taskRepo.Create(ctx, reviewer))
	require.NoError(t, taskRepo.Create(ctx, integrator))

	cancelled := make(map[string]bool)
	for _, child := range []*models.Task{worker, reviewer, integrator} {
		childID := child.ID
		workerSvc.cancelMu.Lock()
		workerSvc.cancelFuncs[childID] = func() { cancelled[childID] = true }
		workerSvc.cancelMu.Unlock()
	}

	deleted, deleteErr := svc.DeleteWithResult(ctx, parent.ID)
	require.NoError(t, deleteErr)
	require.True(t, deleted)

	deletedParent, err := taskRepo.GetByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Nil(t, deletedParent)
	for _, child := range []*models.Task{worker, reviewer, integrator} {
		got, err := taskRepo.GetByID(ctx, child.ID)
		require.NoError(t, err)
		require.NotNil(t, got)
		assert.Nil(t, got.ParentTaskID)
		assert.Equal(t, models.CategoryCompleted, got.Category)
		assert.Equal(t, models.StatusCancelled, got.Status)
		assert.Equal(t, "cancelled", got.SwarmStatus)
		assert.True(t, cancelled[child.ID], "expected CancelRunningTask invoked for child %s", child.SwarmRole)
	}
}

func TestTaskService_Delete_PreservesAttachmentsWhenDurableDeleteFails(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, newTestWorkerService(t))
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Delete failure", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "test"}
	require.NoError(t, taskRepo.Create(ctx, task))
	path := filepath.Join(t.TempDir(), "attachment.txt")
	require.NoError(t, os.WriteFile(path, []byte("content"), 0o600))
	require.NoError(t, attachmentRepo.Create(ctx, &models.Attachment{TaskID: task.ID, FileName: "attachment.txt", FilePath: path, MediaType: "text/plain", FileSize: 7}))
	err := env.Fixtures.FailTaskDeletion(ctx, task.ID, "injected delete failure")
	require.NoError(t, err)

	deleted, err := svc.DeleteWithResult(ctx, task.ID)
	require.ErrorContains(t, err, "injected delete failure")
	require.False(t, deleted)
	require.FileExists(t, path)
	stored, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	attachments, err := attachmentRepo.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, attachments, 1)
}

func TestTaskService_Delete_RollsBackPendingSessionRetirementWhenDeleteFails(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	threadInputRepo := env.ThreadInputs
	uploadsDir := filepath.Join(t.TempDir(), "uploads")
	svc := NewTaskService(taskRepo, env.Attachments, newTestWorkerService(t))
	svc.SetDeletionUploadsDir(uploadsDir)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Failed delete pending owner", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "test"}
	require.NoError(t, taskRepo.Create(ctx, task))
	const sessionID = "cccccccccccccccccccccccccccccccc"
	require.NoError(t, threadInputRepo.CreateQueued(ctx, &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID,
		InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending,
		Content: "owned before failed deletion", AttachmentSessionID: sessionID,
	}))
	sessionDir := filepath.Join(uploadsDir, "chat", "pending", sessionID)
	require.NoError(t, os.MkdirAll(sessionDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "pending.txt"), []byte("pending"), 0o600))
	err := env.Fixtures.FailTaskDeletion(ctx, task.ID, "injected pending delete failure")
	require.NoError(t, err)

	deleted, err := svc.DeleteWithResult(ctx, task.ID)
	require.ErrorContains(t, err, "injected pending delete failure")
	require.False(t, deleted)
	require.DirExists(t, sessionDir)
	retired, err := threadInputRepo.IsAttachmentSessionRetired(ctx, sessionID)
	require.NoError(t, err)
	require.False(t, retired, "failed durable deletion must roll back session retirement")
	stored, getErr := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, getErr)
	require.NotNil(t, stored)
}

func TestTaskService_Delete_PreventsUploadMetadataRaceFromLeakingFile(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	chatAttachmentRepo := env.ChatAttachments
	workerSvc := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	svc.SetDeletionUploadsDir(filepath.Join(t.TempDir(), "uploads"))
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Concurrent upload", Category: models.CategoryBacklog, Status: models.StatusRunning, Prompt: "test"}
	require.NoError(t, taskRepo.Create(ctx, task))
	require.NoError(t, env.Executions.Create(ctx, &models.Execution{ID: "race-exec", TaskID: task.ID, Status: models.ExecRunning, PromptSent: "prompt"}))

	latePath := filepath.Join(t.TempDir(), "late-upload.txt")
	require.NoError(t, os.WriteFile(latePath, []byte("late"), 0o600))
	insertResult := make(chan error, 1)
	workerSvc.RegisterCancel(task.ID, func() {
		go func() {
			err := chatAttachmentRepo.Create(context.Background(), &models.ChatAttachment{
				ExecutionID: "race-exec", FileName: "late-upload.txt", FilePath: latePath, MediaType: "text/plain", FileSize: 4,
			})
			if err != nil {
				_ = os.Remove(latePath) // normal upload publication rollback
			}
			insertResult <- err
		}()
		// Give the competing metadata write an opportunity to enter the old
		// snapshot-to-delete gap. The fixed path holds the deletion transaction.
		time.Sleep(25 * time.Millisecond)
	})

	deleted, deleteErr := svc.DeleteWithResult(ctx, task.ID)
	require.NoError(t, deleteErr)
	require.True(t, deleted)
	require.Error(t, <-insertResult, "metadata publication after deletion starts must fail")
	require.NoFileExists(t, latePath)
}

func TestTaskService_Delete_SerializesPendingPublicationAfterRetirement(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	threadInputRepo := env.ThreadInputs
	uploadsDir := filepath.Join(t.TempDir(), "uploads")
	svc := NewTaskService(taskRepo, env.Attachments, newTestWorkerService(t))
	svc.SetDeletionUploadsDir(uploadsDir)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Retired publication", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "test"}
	require.NoError(t, taskRepo.Create(ctx, task))
	const sessionID = "abababababababababababababababab"
	require.NoError(t, threadInputRepo.CreateQueued(ctx, &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID,
		InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending,
		Content: "owned before deletion", AttachmentSessionID: sessionID,
	}))
	sessionDir := filepath.Join(uploadsDir, "chat", "pending", sessionID)
	require.NoError(t, os.MkdirAll(sessionDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "pending.txt"), []byte("pending"), 0o600))

	cleanupPaused := make(chan struct{})
	continueCleanup := make(chan struct{})
	svc.beforePendingSessionRemoval = func(gotSessionID string) {
		assert.Equal(t, sessionID, gotSessionID)
		close(cleanupPaused)
		<-continueCleanup
	}
	deleteResult := make(chan error, 1)
	go func() {
		deleted, err := svc.DeleteWithResult(ctx, task.ID)
		assert.True(t, deleted)
		deleteResult <- err
	}()
	<-cleanupPaused

	type publicationResult struct {
		retired bool
		err     error
	}
	publicationStarted := make(chan struct{})
	publicationDone := make(chan publicationResult, 1)
	go func() {
		close(publicationStarted)
		unlockSession := attachmentsession.Lock(sessionID)
		defer unlockSession()
		retired, err := threadInputRepo.IsAttachmentSessionRetired(context.Background(), sessionID)
		if err == nil && !retired {
			err = os.WriteFile(filepath.Join(sessionDir, "late.txt"), []byte("late"), 0o600)
		}
		publicationDone <- publicationResult{retired: retired, err: err}
	}()
	<-publicationStarted
	select {
	case result := <-publicationDone:
		t.Fatalf("publication completed while same-session cleanup was paused: %+v", result)
	case <-time.After(100 * time.Millisecond):
	}

	close(continueCleanup)
	require.NoError(t, <-deleteResult)
	result := <-publicationDone
	require.NoError(t, result.err)
	require.True(t, result.retired)
	require.NoDirExists(t, sessionDir)
}

func TestTaskService_Delete_RejectsPendingSessionOwnerAcquiredAfterCommitBeforeRemoval(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	threadInputRepo := env.ThreadInputs
	uploadsDir := filepath.Join(t.TempDir(), "uploads")
	svc := NewTaskService(taskRepo, env.Attachments, newTestWorkerService(t))
	svc.SetDeletionUploadsDir(uploadsDir)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	deletedTask := &models.Task{ProjectID: "default", Title: "Deleted pending owner", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "test"}
	lateTask := &models.Task{ProjectID: "default", Title: "Late pending owner", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "test"}
	require.NoError(t, taskRepo.Create(ctx, deletedTask))
	require.NoError(t, taskRepo.Create(ctx, lateTask))
	const sessionID = "dddddddddddddddddddddddddddddddd"
	require.NoError(t, threadInputRepo.CreateQueued(ctx, &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: deletedTask.ID,
		InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending,
		Content: "owned before deletion", AttachmentSessionID: sessionID,
	}))
	sessionDir := filepath.Join(uploadsDir, "chat", "pending", sessionID)
	require.NoError(t, os.MkdirAll(sessionDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sessionDir, "pending.txt"), []byte("pending"), 0o600))

	var ownershipErr error
	svc.beforePendingSessionRemoval = func(gotSessionID string) {
		require.Equal(t, sessionID, gotSessionID)
		ownershipErr = threadInputRepo.CreateQueued(ctx, &models.ThreadInput{
			Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: lateTask.ID,
			InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending,
			Content: "late durable owner", AttachmentSessionID: sessionID,
		})
	}

	deleted, deleteErr := svc.DeleteWithResult(ctx, deletedTask.ID)
	require.NoError(t, deleteErr)
	require.True(t, deleted)
	require.ErrorContains(t, ownershipErr, "attachment session retired")
	require.NoDirExists(t, sessionDir)
	stored, err := taskRepo.GetByID(ctx, lateTask.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
}

func TestTaskService_Delete_RejectsUnsafePendingUploadSessionBeforeCancellation(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	workerSvc := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	svc.SetDeletionUploadsDir(filepath.Join(t.TempDir(), "uploads"))
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Unsafe pending upload", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "test"}
	require.NoError(t, taskRepo.Create(ctx, task))
	require.NoError(t, env.ThreadInputs.CreateQueued(ctx, &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, Content: "follow up", AttachmentSessionID: "../outside",
	}))
	cancelled := false
	workerSvc.RegisterCancel(task.ID, func() { cancelled = true })

	deleted, err := svc.DeleteWithResult(ctx, task.ID)
	require.ErrorContains(t, err, "invalid pending attachment session")
	require.False(t, deleted)
	require.False(t, cancelled)
	stored, getErr := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, getErr)
	require.NotNil(t, stored)
}

func TestTaskService_Delete_RejectsPendingUploadsWithoutConfiguredRoot(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, env.Attachments, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Missing upload root", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "test"}
	require.NoError(t, taskRepo.Create(ctx, task))
	require.NoError(t, env.ThreadInputs.CreateQueued(ctx, &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, Content: "follow up", AttachmentSessionID: "abcdefabcdefabcdefabcdefabcdefab",
	}))
	cancelled := false
	workerSvc.RegisterCancel(task.ID, func() { cancelled = true })

	deleted, err := svc.DeleteWithResult(ctx, task.ID)
	require.ErrorContains(t, err, "uploads directory is not configured")
	require.False(t, deleted)
	require.False(t, cancelled)
	stored, getErr := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, getErr)
	require.NotNil(t, stored)
}

func TestTaskService_Delete_PreservesFilesStillReferencedByAnotherTask(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	uploadsDir := filepath.Join(t.TempDir(), "uploads")
	svc := NewTaskService(taskRepo, attachmentRepo, newTestWorkerService(t))
	svc.SetDeletionUploadsDir(uploadsDir)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	first := &models.Task{ProjectID: "default", Title: "First owner", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "test"}
	second := &models.Task{ProjectID: "default", Title: "Second owner", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "test"}
	require.NoError(t, taskRepo.Create(ctx, first))
	require.NoError(t, taskRepo.Create(ctx, second))
	sharedPath := filepath.Join(t.TempDir(), "shared.txt")
	require.NoError(t, os.WriteFile(sharedPath, []byte("shared"), 0o600))
	for _, task := range []*models.Task{first, second} {
		require.NoError(t, attachmentRepo.Create(ctx, &models.Attachment{TaskID: task.ID, FileName: "shared.txt", FilePath: sharedPath, MediaType: "text/plain", FileSize: 6}))
	}
	const sharedSession = "1234567890abcdef1234567890abcdef"
	sharedDir := filepath.Join(uploadsDir, "chat", "pending", sharedSession)
	require.NoError(t, os.MkdirAll(sharedDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sharedDir, "pending.txt"), []byte("pending"), 0o600))
	for _, task := range []*models.Task{first, second} {
		require.NoError(t, env.ThreadInputs.CreateQueued(ctx, &models.ThreadInput{
			Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, Content: "follow up", AttachmentSessionID: sharedSession,
		}))
	}

	deleted, deleteErr := svc.DeleteWithResult(ctx, first.ID)
	require.NoError(t, deleteErr)
	require.True(t, deleted)
	require.FileExists(t, sharedPath)
	require.DirExists(t, sharedDir)
	stored, err := taskRepo.GetByID(ctx, second.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
}

func TestTaskService_Delete_PreservesExecutionLinkedSessionOwnedByAnotherProject(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	uploadsDir := filepath.Join(t.TempDir(), "uploads")
	svc := NewTaskService(taskRepo, env.Attachments, newTestWorkerService(t))
	svc.SetDeletionUploadsDir(uploadsDir)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	stores := env.Stores
	otherProject := &models.Project{Name: "Other project"}
	require.NoError(t, stores.Projects.Create(ctx, otherProject))
	first := &models.Task{ProjectID: "default", Title: "First chat owner", Category: models.CategoryChat, Status: models.StatusCompleted, Prompt: "test"}
	second := &models.Task{ProjectID: otherProject.ID, Title: "Second chat owner", Category: models.CategoryChat, Status: models.StatusCompleted, Prompt: "test"}
	require.NoError(t, taskRepo.Create(ctx, first))
	require.NoError(t, taskRepo.Create(ctx, second))
	firstExec := &models.Execution{TaskID: first.ID, Status: models.ExecCompleted, PromptSent: "first"}
	secondExec := &models.Execution{TaskID: second.ID, Status: models.ExecCompleted, PromptSent: "second"}
	require.NoError(t, stores.Executions.Create(ctx, firstExec))
	require.NoError(t, stores.Executions.Create(ctx, secondExec))
	const sharedSession = "abcdef0123456789abcdef0123456789"
	sharedDir := filepath.Join(uploadsDir, "chat", "pending", sharedSession)
	require.NoError(t, os.MkdirAll(sharedDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(sharedDir, "pending.txt"), []byte("pending"), 0o600))
	require.NoError(t, stores.ThreadInputs.CreateQueued(ctx, &models.ThreadInput{
		Scope: models.ThreadInputScopeChat, ProjectID: "default", RunExecutionID: firstExec.ID,
		InputStatus: models.ThreadInputCancelled, Content: "first", AttachmentSessionID: sharedSession,
	}))
	require.NoError(t, stores.ThreadInputs.CreateQueued(ctx, &models.ThreadInput{
		Scope: models.ThreadInputScopeChat, ProjectID: otherProject.ID, RunExecutionID: secondExec.ID,
		Content: "second", AttachmentSessionID: sharedSession,
	}))

	deleted, deleteErr := svc.DeleteWithResult(ctx, first.ID)
	require.NoError(t, deleteErr)
	require.True(t, deleted)
	require.DirExists(t, sharedDir)
	stored, err := taskRepo.GetByID(ctx, second.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
}

func TestTaskService_Delete_SurfacesPostDeleteAttachmentCleanupFailure(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, newTestWorkerService(t))
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Cleanup failure", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "test"}
	require.NoError(t, taskRepo.Create(ctx, task))
	nonEmptyDirectory := filepath.Join(t.TempDir(), "not-a-file")
	require.NoError(t, os.Mkdir(nonEmptyDirectory, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(nonEmptyDirectory, "child"), []byte("content"), 0o600))
	require.NoError(t, attachmentRepo.Create(ctx, &models.Attachment{TaskID: task.ID, FileName: "attachment.txt", FilePath: nonEmptyDirectory, MediaType: "text/plain", FileSize: 7}))

	deleted, err := svc.DeleteWithResult(ctx, task.ID)
	require.ErrorContains(t, err, "task deleted but removing attachment")
	require.True(t, deleted)
	stored, getErr := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, getErr)
	require.Nil(t, stored)
	require.DirExists(t, nonEmptyDirectory)
}

func TestTaskService_Delete_DeletesAttachments(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	workerSvc := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	chatAttachmentRepo := env.ChatAttachments
	uploadsDir := filepath.Join(t.TempDir(), "uploads")
	svc.SetDeletionUploadsDir(uploadsDir)
	cancelled := make(chan struct{})
	managedWorktree := filepath.Join(t.TempDir(), "managed-worktree")
	if err := os.Mkdir(managedWorktree, 0o755); err != nil {
		t.Fatal(err)
	}

	// Create a task
	task := &models.Task{
		ProjectID:    "default",
		Title:        "Test Task",
		Category:     models.CategoryBacklog,
		Status:       models.StatusPending,
		Prompt:       "test",
		WorktreePath: managedWorktree,
	}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("Create task: %v", err)
	}
	workerSvc.RegisterCancel(task.ID, func() { close(cancelled) })

	// Create a temporary file to simulate an attachment
	tmpFile, err := os.CreateTemp(t.TempDir(), "test-attachment-*.txt")
	if err != nil {
		t.Fatalf("creating temp file: %v", err)
	}
	tmpFile.WriteString("test content")
	tmpFile.Close()
	tmpFilePath := tmpFile.Name()

	// Create an attachment
	attachment := &models.Attachment{
		TaskID:    task.ID,
		FileName:  "test.txt",
		FilePath:  tmpFilePath,
		MediaType: "text/plain",
		FileSize:  12,
	}
	if err := attachmentRepo.Create(ctx, attachment); err != nil {
		t.Fatalf("Create attachment: %v", err)
	}

	executionAttachmentPath := filepath.Join(uploadsDir, "chat", "delete-exec", "execution.txt")
	require.NoError(t, os.MkdirAll(filepath.Dir(executionAttachmentPath), 0o700))
	require.NoError(t, os.WriteFile(executionAttachmentPath, []byte("execution attachment"), 0o600))
	require.NoError(t, env.Executions.Create(ctx, &models.Execution{ID: "delete-exec", TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "prompt"}))
	require.NoError(t, chatAttachmentRepo.Create(ctx, &models.ChatAttachment{
		ExecutionID: "delete-exec",
		FileName:    "execution.txt",
		FilePath:    executionAttachmentPath,
		MediaType:   "text/plain",
		FileSize:    20,
	}))

	const pendingSessionID = "0123456789abcdef0123456789abcdef"
	pendingUploadDir := filepath.Join(uploadsDir, "chat", "pending", pendingSessionID)
	require.NoError(t, os.MkdirAll(pendingUploadDir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(pendingUploadDir, "pending.txt"), []byte("pending"), 0o600))
	require.NoError(t, env.ThreadInputs.CreateQueued(ctx, &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, Content: "follow up", AttachmentSessionID: pendingSessionID,
	}))

	// Verify attachment exists in DB
	attachments, err := attachmentRepo.ListByTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListByTask before delete: %v", err)
	}
	if len(attachments) != 1 {
		t.Fatalf("expected 1 attachment before delete, got %d", len(attachments))
	}

	// Verify file exists
	if _, err := os.Stat(tmpFilePath); os.IsNotExist(err) {
		t.Fatalf("file should exist before deletion")
	}

	// Delete the task
	deleted, deleteErr := svc.DeleteWithResult(ctx, task.ID)
	require.NoError(t, deleteErr)
	require.True(t, deleted)
	select {
	case <-cancelled:
	default:
		t.Fatal("deleting a task did not cancel its registered execution")
	}

	// Verify task was deleted
	deletedTask, err := taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByID after delete: %v", err)
	}
	if deletedTask != nil {
		t.Error("expected task to be deleted")
	}

	// Verify attachment was deleted from DB
	attachments, err = attachmentRepo.ListByTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListByTask after delete: %v", err)
	}
	if len(attachments) != 0 {
		t.Errorf("expected 0 attachments after delete, got %d", len(attachments))
	}

	// Verify physical file was deleted
	if _, err := os.Stat(tmpFilePath); !os.IsNotExist(err) {
		t.Error("expected task attachment file to be deleted")
	}
	if _, err := os.Stat(executionAttachmentPath); !os.IsNotExist(err) {
		t.Error("expected execution attachment file to be deleted")
	}
	if _, err := os.Stat(pendingUploadDir); !os.IsNotExist(err) {
		t.Error("expected pending upload session to be deleted")
	}
	if _, err := os.Stat(managedWorktree); err != nil {
		t.Fatalf("task deletion must preserve managed worktrees for lineage-safe cleanup: %v", err)
	}
}

func TestTaskService_UpdateCategory_FromCompletedToActiveResetsStatus(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create a task in the completed category with completed status
	task := &models.Task{
		ProjectID: "default",
		Title:     "Completed Task",
		Category:  models.CategoryCompleted,
		Status:    models.StatusCompleted,
		Prompt:    "do something",
	}
	taskRepo.Create(ctx, task)

	// Move it to active
	if err := svc.UpdateCategory(ctx, task.ID, models.CategoryActive); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}

	// Verify the task still exists
	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if updatedTask == nil {
		t.Fatal("task should still exist after moving to active")
	}

	// Verify category was updated to active
	if updatedTask.Category != models.CategoryActive {
		t.Errorf("expected Category=active, got %q", updatedTask.Category)
	}

	// Verify status was reset to pending
	if updatedTask.Status != models.StatusPending {
		t.Errorf("expected Status=pending after moving completed task to active, got %q", updatedTask.Status)
	}

	// Verify it was auto-submitted
	select {
	case submitted := <-workerSvc.Submitted():
		if submitted.ID != task.ID {
			t.Errorf("expected submitted task ID=%s, got %s", task.ID, submitted.ID)
		}
		if submitted.Status != models.StatusPending {
			t.Errorf("expected submitted task status=pending, got %q", submitted.Status)
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("expected task to be auto-submitted when moved from completed to active")
	}
}

func TestTaskService_UpdateCategory_UnchangedScheduledOrNonRunnableDoesNotCancel(t *testing.T) {
	cases := []struct {
		name        string
		category    models.TaskCategory
		status      models.TaskStatus
		destination models.TaskCategory
	}{
		{name: "running chat task", category: models.CategoryChat, status: models.StatusRunning, destination: models.CategoryCompleted},
		{name: "queued backlog task", category: models.CategoryBacklog, status: models.StatusQueued, destination: models.CategoryCompleted},
		{name: "unchanged running scheduled task", category: models.CategoryScheduled, status: models.StatusRunning, destination: models.CategoryScheduled},
		{name: "unchanged queued scheduled task", category: models.CategoryScheduled, status: models.StatusQueued, destination: models.CategoryScheduled},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := teststores.New(t)
			taskRepo := env.Tasks
			workerSvc := newTestWorkerService(t)
			goalSvc := NewTaskGoalService(env.TaskGoals, taskRepo, nil)
			svc := NewTaskService(taskRepo, env.Attachments, workerSvc)
			svc.SetTaskGoalService(goalSvc)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

			task := &models.Task{
				ProjectID: "default",
				Title:     tc.name,
				Prompt:    "test",
				Status:    tc.status,
				Category:  tc.category,
			}
			require.NoError(t, taskRepo.Create(ctx, task))
			goal, err := goalSvc.SetGoal(ctx, task.ID, "Keep going until done", GoalOptions{Actor: "test"})
			require.NoError(t, err)

			cancelled := make(chan struct{}, 1)
			workerSvc.RegisterCancel(task.ID, func() { cancelled <- struct{}{} })

			require.NoError(t, svc.UpdateCategory(ctx, task.ID, tc.destination))

			select {
			case <-cancelled:
				t.Fatal("category update must not cancel worker work")
			default:
			}
			assert.False(t, workerSvc.IsCancellationRequested(task.ID))

			updated, err := taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.NotNil(t, updated)
			assert.Equal(t, tc.status, updated.Status)
			assert.Equal(t, tc.destination, updated.Category)

			updatedGoal, err := goalSvc.GetGoal(ctx, task.ID)
			require.NoError(t, err)
			require.NotNil(t, updatedGoal)
			assert.Equal(t, goal.GoalID, updatedGoal.GoalID)
			assert.Equal(t, models.TaskGoalStatusActive, updatedGoal.Status)
		})
	}
}

func TestTaskService_CancelTask_AllowsActivePendingTask(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Active Pending Task",
		Prompt:    "test",
		Status:    models.StatusPending,
		Category:  models.CategoryActive,
	}
	require.NoError(t, taskRepo.Create(ctx, task))

	require.NoError(t, svc.CancelTask(ctx, task.ID))

	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, models.StatusCancelled, updated.Status)
	assert.Equal(t, models.CategoryBacklog, updated.Category)
}

func TestTaskService_CancelTask_DoesNotAllowOrdinaryScheduledPendingTask(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, env.Attachments, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Ordinary Scheduled Pending Task",
		Prompt:    "test",
		Status:    models.StatusPending,
		Category:  models.CategoryScheduled,
	}
	require.NoError(t, taskRepo.Create(ctx, task))

	err := svc.CancelTask(ctx, task.ID)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not running, queued, or active pending")
	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, updated)
	require.Equal(t, models.StatusPending, updated.Status)
	require.Equal(t, models.CategoryScheduled, updated.Category)
}

func TestTaskService_CancelTask_RunningTaskPreservesCancellationOrdering(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	goalSvc := NewTaskGoalService(env.TaskGoals, taskRepo, nil)
	svc := NewTaskService(taskRepo, env.Attachments, workerSvc)
	svc.SetTaskGoalService(goalSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Running Explicit Cancel",
		Prompt:    "test",
		Status:    models.StatusRunning,
		Category:  models.CategoryActive,
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	goal, err := goalSvc.SetGoal(ctx, task.ID, "Keep going until done", GoalOptions{Actor: "test"})
	require.NoError(t, err)

	type cancellationObservation struct {
		markerSet bool
		status    models.TaskStatus
		category  models.TaskCategory
		err       error
	}
	observed := make(chan cancellationObservation, 1)
	workerSvc.RegisterCancel(task.ID, func() {
		beforeStatus, getErr := taskRepo.GetByID(context.WithoutCancel(ctx), task.ID)
		if beforeStatus == nil {
			observed <- cancellationObservation{markerSet: workerSvc.IsCancellationRequested(task.ID), err: getErr}
			return
		}
		observed <- cancellationObservation{
			markerSet: workerSvc.IsCancellationRequested(task.ID),
			status:    beforeStatus.Status,
			category:  beforeStatus.Category,
			err:       getErr,
		}
	})

	require.NoError(t, svc.CancelTask(ctx, task.ID))

	select {
	case got := <-observed:
		require.NoError(t, got.err)
		assert.True(t, got.markerSet, "cancellation intent must be marked before the worker callback")
		assert.Equal(t, models.StatusRunning, got.status, "durable task cancellation must follow worker cancellation")
		assert.Equal(t, models.CategoryActive, got.category)
	case <-time.After(time.Second):
		t.Fatal("expected running task cancel callback")
	}

	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, models.StatusCancelled, updated.Status)
	assert.Equal(t, models.CategoryBacklog, updated.Category)

	paused, err := goalSvc.GetGoal(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, paused)
	assert.Equal(t, goal.GoalID, paused.GoalID)
	assert.Equal(t, models.TaskGoalStatusPaused, paused.Status)
	assert.Equal(t, "stopped by user", paused.Reason)
}

func TestTaskService_CancelTask_AllowsQueuedTask(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Queued Task",
		Prompt:    "test",
		Status:    models.StatusQueued,
		Category:  models.CategoryActive,
	}
	require.NoError(t, taskRepo.Create(ctx, task))

	cancelled := make(chan struct{}, 1)
	workerSvc.RegisterCancel(task.ID, func() { cancelled <- struct{}{} })

	require.NoError(t, svc.CancelTask(ctx, task.ID))

	select {
	case <-cancelled:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected queued task cancel function to be called")
	}

	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, models.StatusCancelled, updated.Status)
	assert.Equal(t, models.CategoryBacklog, updated.Category)
}

func TestTaskService_CancelTaskObservedDoesNotCancelNewFollowup(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	execRepo := env.Executions
	worker := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, env.Attachments, worker)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Superseded Stop", Prompt: "test", Status: models.StatusRunning, Category: models.CategoryActive}
	require.NoError(t, taskRepo.Create(ctx, task))
	old := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "old"}
	require.NoError(t, execRepo.Create(ctx, old))
	observed, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	cutoff, err := execRepo.TaskExecutionHistoryCutoff(ctx, task.ID)
	require.NoError(t, err)

	// The old turn completes and a direct follow-up is admitted before Stop
	// reaches the callback and durable task status update.
	require.NoError(t, execRepo.Complete(ctx, old.ID, models.ExecCompleted, "", "", 0, 0))
	require.NoError(t, taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted))
	next := &models.Execution{TaskID: task.ID, IsFollowup: true, PromptSent: "new"}
	started, err := execRepo.CreateDirectTaskFollowupOrQueue(ctx, next, &models.ThreadInput{Content: "new"})
	require.NoError(t, err)
	require.True(t, started)
	inputRepo := env.ThreadInputs
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, Content: "another follow-up"}
	require.NoError(t, inputRepo.CreateQueued(ctx, queued))
	cancelled := make(chan struct{}, 1)
	worker.RegisterCancel(task.ID, func() { cancelled <- struct{}{} })

	swept := false
	require.ErrorIs(t, svc.CancelTaskObservedWithPending(ctx, observed, cutoff, func() error {
		swept = true
		return inputRepo.CancelPendingForTask(ctx, task.ID)
	}), ErrTaskCancellationSuperseded)
	require.False(t, swept, "stale Stop must not sweep pending follow-ups")
	require.False(t, worker.IsCancellationRequested(task.ID), "stale Stop must not mark the new run")
	select {
	case <-cancelled:
		t.Fatal("new follow-up callback was cancelled")
	default:
	}
	current, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusQueued, current.Status)
	require.Equal(t, models.CategoryActive, current.Category)
	stored, err := execRepo.GetByID(ctx, next.ID)
	require.NoError(t, err)
	require.Equal(t, models.ExecQueued, stored.Status)
	pending, err := inputRepo.ListPendingForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, queued.ID, pending[0].ID)
}

func TestTaskService_ObserveTaskCancellationKeepsTaskAndCutoffTogether(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	execRepo := env.Executions
	svc := NewTaskService(taskRepo, env.Attachments, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Atomic Stop Observation", Prompt: "test", Status: models.StatusRunning, Category: models.CategoryActive}
	require.NoError(t, taskRepo.Create(ctx, task))
	old := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "old"}
	require.NoError(t, execRepo.Create(ctx, old))
	oldCutoff, err := execRepo.TaskExecutionHistoryCutoff(ctx, task.ID)
	require.NoError(t, err)

	unlock := persistence.LockTaskLifecycle(task.ID)
	require.NoError(t, execRepo.Complete(ctx, old.ID, models.ExecCompleted, "", "", 0, 0))
	require.NoError(t, taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted))
	next := &models.Execution{TaskID: task.ID, IsFollowup: true, PromptSent: "new"}
	admitted := make(chan error, 1)
	go func() {
		started, admissionErr := execRepo.CreateDirectTaskFollowupOrQueue(ctx, next, &models.ThreadInput{Content: "new"})
		if admissionErr == nil && !started {
			admissionErr = fmt.Errorf("follow-up was queued instead of started")
		}
		admitted <- admissionErr
	}()
	type observation struct {
		task   *models.Task
		cutoff int64
		err    error
	}
	observed := make(chan observation, 1)
	go func() {
		snapshot, cutoff, snapshotErr := svc.ObserveTaskCancellation(ctx, task.ID)
		observed <- observation{snapshot, cutoff, snapshotErr}
	}()
	unlock()
	require.NoError(t, <-admitted)
	got := <-observed
	require.NoError(t, got.err)
	require.NotNil(t, got.task)
	newCutoff, err := execRepo.TaskExecutionHistoryCutoff(ctx, task.ID)
	require.NoError(t, err)
	require.Greater(t, newCutoff, oldCutoff)
	if got.cutoff == oldCutoff {
		require.Equal(t, models.StatusCompleted, got.task.Status)
	} else {
		require.Equal(t, newCutoff, got.cutoff)
		require.Equal(t, models.StatusQueued, got.task.Status)
	}
}

func TestTaskService_CancelTaskRejectsRestartUntilCleanupFinishes(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	worker := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, env.Attachments, worker)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Rerun During Stop", Prompt: "test", Status: models.StatusRunning, Category: models.CategoryActive}
	require.NoError(t, taskRepo.Create(ctx, task))
	observed, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	cutoff, err := taskRepo.TaskExecutionHistoryCutoff(ctx, task.ID)
	require.NoError(t, err)
	stopEntered := make(chan struct{})
	releaseStop := make(chan struct{})
	registration := worker.RegisterCancelOwned(task.ID, func() {
		close(stopEntered)
		<-releaseStop
	})
	stopDone := make(chan error, 1)
	go func() { stopDone <- svc.CancelTaskObserved(ctx, observed, cutoff) }()
	select {
	case <-stopEntered:
	case <-time.After(time.Second):
		t.Fatal("Stop did not reach its callback")
	}
	rerunDone := make(chan error, 1)
	go func() { rerunDone <- svc.RunTask(ctx, task.ID) }()
	close(releaseStop)
	require.NoError(t, <-stopDone)
	require.ErrorIs(t, <-rerunDone, ErrTaskStillStopping)
	require.True(t, worker.IsTaskStopping(task.ID))
	worker.DeregisterCancelOwned(task.ID, registration)
	require.NoError(t, svc.RunTask(ctx, task.ID))
	current, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusPending, current.Status)
	require.Equal(t, models.CategoryActive, current.Category)
	worker.mu.Lock()
	defer worker.mu.Unlock()
	require.True(t, worker.pending[task.ID])
	require.Len(t, worker.queue, 1)
	require.Equal(t, task.ID, worker.queue[0].ID)
}

func TestTaskService_CancelTask_ReturnsCategoryUpdateFailure(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Category Failure Cancel Task",
		Prompt:    "test",
		Status:    models.StatusQueued,
		Category:  models.CategoryActive,
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	err := env.Fixtures.FailTaskBacklogMove(ctx, task.ID)
	require.NoError(t, err)

	err = svc.CancelTask(ctx, task.ID)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "move cancelled task to backlog")

	updated, getErr := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, getErr)
	require.NotNil(t, updated)
	assert.Equal(t, models.StatusCancelled, updated.Status)
	assert.Equal(t, models.CategoryActive, updated.Category)
}

func TestTaskService_UpdateCategory_FromActiveToCompletedCancelsRunning(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	goalSvc := NewTaskGoalService(env.TaskGoals, taskRepo, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	svc.SetTaskGoalService(goalSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create a running task in the active category
	task := &models.Task{
		ProjectID: "default",
		Title:     "Running Active Task",
		Category:  models.CategoryActive,
		Status:    models.StatusRunning,
		Prompt:    "do something",
	}
	taskRepo.Create(ctx, task)
	goal, err := goalSvc.SetGoal(ctx, task.ID, "Keep going until done", GoalOptions{Actor: "test"})
	require.NoError(t, err)

	// Move to completed — should cancel the running execution, pause the goal, and keep the requested category.
	if err := svc.UpdateCategory(ctx, task.ID, models.CategoryCompleted); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}

	// Verify status was set to cancelled and category stayed completed.
	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if updatedTask.Status != models.StatusCancelled {
		t.Errorf("expected Status=cancelled after moving running task away from active, got %q", updatedTask.Status)
	}
	if updatedTask.Category != models.CategoryCompleted {
		t.Errorf("expected Category=completed after dropping running task on completed, got %q", updatedTask.Category)
	}
	paused, err := goalSvc.GetGoal(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, paused)
	assert.Equal(t, models.TaskGoalStatusPaused, paused.Status)
	assert.Equal(t, goal.GoalID, paused.GoalID)
	assert.Equal(t, "stopped by user", paused.Reason)
}

func TestTaskService_UpdateCategoryDemotionDoesNotCancelConcurrentFollowup(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	execRepo := env.Executions
	worker := newTestWorkerService(t)
	svc := NewTaskService(taskRepo, env.Attachments, worker)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Demotion Follow-up", Prompt: "test", Status: models.StatusRunning, Category: models.CategoryActive}
	require.NoError(t, taskRepo.Create(ctx, task))
	old := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "old"}
	require.NoError(t, execRepo.Create(ctx, old))
	categoryUpdated := make(chan struct{})
	releaseLoader := make(chan struct{})
	svc.updateCategoryTaskLoader = func(loadCtx context.Context, id string) (*models.Task, error) {
		close(categoryUpdated)
		<-releaseLoader
		return taskRepo.GetByID(loadCtx, id)
	}
	demoted := make(chan error, 1)
	go func() { demoted <- svc.UpdateCategory(ctx, task.ID, models.CategoryBacklog) }()
	select {
	case <-categoryUpdated:
	case <-time.After(time.Second):
		t.Fatal("category demotion did not reach its loader")
	}
	require.NoError(t, execRepo.Complete(ctx, old.ID, models.ExecCompleted, "", "", 0, 0))
	require.NoError(t, taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted))
	next := &models.Execution{TaskID: task.ID, IsFollowup: true, PromptSent: "new"}
	admitted := make(chan error, 1)
	go func() {
		started, admissionErr := execRepo.CreateDirectTaskFollowupOrQueue(ctx, next, &models.ThreadInput{Content: "new"})
		if admissionErr == nil && !started {
			admissionErr = fmt.Errorf("follow-up was queued instead of started")
		}
		admitted <- admissionErr
	}()
	select {
	case err := <-admitted:
		t.Fatalf("follow-up entered while category cancellation was still in flight: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	close(releaseLoader)
	require.NoError(t, <-demoted)
	require.NoError(t, <-admitted)
	current, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusQueued, current.Status)
	require.Equal(t, models.CategoryActive, current.Category)
	stored, err := execRepo.GetByID(ctx, next.ID)
	require.NoError(t, err)
	require.Equal(t, models.ExecQueued, stored.Status)
}

func TestTaskService_UpdateCategory_FromActiveToCompletedCancelsQueued(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	goalSvc := NewTaskGoalService(env.TaskGoals, taskRepo, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	svc.SetTaskGoalService(goalSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Queued Active Task",
		Category:  models.CategoryActive,
		Status:    models.StatusQueued,
		Prompt:    "wait for capacity",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	goal, err := goalSvc.SetGoal(ctx, task.ID, "Keep going until done", GoalOptions{Actor: "test"})
	require.NoError(t, err)
	cancelled := make(chan struct{}, 1)
	workerSvc.RegisterCancel(task.ID, func() { cancelled <- struct{}{} })

	require.NoError(t, svc.UpdateCategory(ctx, task.ID, models.CategoryCompleted))

	select {
	case <-cancelled:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected queued task cancel function to be called")
	}
	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, updatedTask)
	assert.Equal(t, models.StatusCancelled, updatedTask.Status)
	assert.Equal(t, models.CategoryCompleted, updatedTask.Category)
	paused, err := goalSvc.GetGoal(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, paused)
	assert.Equal(t, models.TaskGoalStatusPaused, paused.Status)
	assert.Equal(t, goal.GoalID, paused.GoalID)
	assert.Equal(t, "stopped by user", paused.Reason)
}

func TestTaskService_UpdateCategory_SwarmParentCancelsChildren(t *testing.T) {
	for _, status := range []models.TaskStatus{models.StatusRunning, models.StatusQueued, models.StatusPending, models.StatusBlocked} {
		for _, destination := range []models.TaskCategory{models.CategoryBacklog, models.CategoryCompleted} {
			t.Run(string(status)+"/"+string(destination), func(t *testing.T) {
				env := teststores.New(t)
				ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
				worker := newTestWorkerService(t)
				svc := NewTaskService(env.Tasks, nil, worker)
				svc.SetSwarmService(NewSwarmService(svc, env.Tasks, nil, worker))
				goals := NewTaskGoalService(env.TaskGoals, env.Tasks, nil)
				svc.SetTaskGoalService(goals)
				parent := &models.Task{ProjectID: "default", Title: "Parent", Prompt: "test", Category: models.CategoryActive, Status: status, SwarmRole: models.SwarmRoleParent}
				require.NoError(t, env.Tasks.Create(ctx, parent))
				_, err := goals.SetGoal(ctx, parent.ID, "Finish swarm", GoalOptions{Actor: "test"})
				require.NoError(t, err)
				var children []*models.Task
				cancelled := false
				for _, childStatus := range []models.TaskStatus{models.StatusRunning, models.StatusQueued, models.StatusPending, models.StatusBlocked, models.StatusCompleted} {
					child := &models.Task{ProjectID: "default", Title: string(childStatus), Prompt: "test", Category: models.CategoryActive, Status: childStatus, ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleWorker}
					require.NoError(t, env.Tasks.Create(ctx, child))
					children = append(children, child)
					if childStatus == models.StatusRunning {
						worker.RegisterCancel(child.ID, func() {
							cancelled = true
							assert.True(t, worker.IsCancellationRequested(child.ID))
						})
					}
				}
				require.NoError(t, svc.UpdateCategory(ctx, parent.ID, destination))
				require.True(t, cancelled, "running child must be stopped")
				updated, err := env.Tasks.GetByID(ctx, parent.ID)
				require.NoError(t, err)
				assert.Equal(t, destination, updated.Category)
				assert.Equal(t, models.StatusCancelled, updated.Status)
				goal, err := goals.GetGoal(ctx, parent.ID)
				require.NoError(t, err)
				assert.Equal(t, models.TaskGoalStatusPaused, goal.Status)
				for _, child := range children {
					updated, err := env.Tasks.GetByID(ctx, child.ID)
					require.NoError(t, err)
					if child.Status == models.StatusCompleted {
						assert.Equal(t, models.StatusCompleted, updated.Status)
						assert.False(t, worker.IsCancellationRequested(child.ID))
					} else {
						assert.Equal(t, models.StatusCancelled, updated.Status)
						assert.True(t, worker.IsCancellationRequested(child.ID))
					}
				}
			})
		}
	}
}

func TestTaskService_UpdateCategory_FromScheduledCancelsWork(t *testing.T) {
	for _, status := range []models.TaskStatus{models.StatusRunning, models.StatusQueued} {
		for _, destination := range []models.TaskCategory{models.CategoryBacklog, models.CategoryCompleted} {
			t.Run(string(status)+"/"+string(destination), func(t *testing.T) {
				env := teststores.New(t)
				taskRepo := env.Tasks
				workerSvc := newTestWorkerService(t)
				attachmentRepo := env.Attachments
				goalSvc := NewTaskGoalService(env.TaskGoals, taskRepo, nil)
				svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
				svc.SetTaskGoalService(goalSvc)
				ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

				task := &models.Task{
					ProjectID: "default",
					Title:     "Scheduled Task",
					Category:  models.CategoryScheduled,
					Status:    status,
					Prompt:    "wait for capacity",
				}
				require.NoError(t, taskRepo.Create(ctx, task))
				goal, err := goalSvc.SetGoal(ctx, task.ID, "Keep going until done", GoalOptions{Actor: "test"})
				require.NoError(t, err)
				cancelled := make(chan struct{}, 1)
				workerSvc.RegisterCancel(task.ID, func() { cancelled <- struct{}{} })

				require.NoError(t, svc.UpdateCategory(ctx, task.ID, destination))
				assert.True(t, workerSvc.IsCancellationRequested(task.ID))

				select {
				case <-cancelled:
				case <-time.After(100 * time.Millisecond):
					t.Fatal("expected scheduled task cancel function to be called")
				}
				updatedTask, err := taskRepo.GetByID(ctx, task.ID)
				require.NoError(t, err)
				require.NotNil(t, updatedTask)
				assert.Equal(t, models.StatusCancelled, updatedTask.Status)
				assert.Equal(t, destination, updatedTask.Category)
				paused, err := goalSvc.GetGoal(ctx, task.ID)
				require.NoError(t, err)
				require.NotNil(t, paused)
				assert.Equal(t, models.TaskGoalStatusPaused, paused.Status)
				assert.Equal(t, goal.GoalID, paused.GoalID)
				assert.Equal(t, "stopped by user", paused.Reason)
			})
		}
	}
}

func TestTaskService_UpdateCategory_FromActiveToBacklogCancelsQueued(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	goalSvc := NewTaskGoalService(env.TaskGoals, taskRepo, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	svc.SetTaskGoalService(goalSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Queued Active Task To Backlog",
		Category:  models.CategoryActive,
		Status:    models.StatusQueued,
		Prompt:    "wait for capacity",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	goal, err := goalSvc.SetGoal(ctx, task.ID, "Keep going until done", GoalOptions{Actor: "test"})
	require.NoError(t, err)
	cancelled := make(chan struct{}, 1)
	workerSvc.RegisterCancel(task.ID, func() { cancelled <- struct{}{} })

	require.NoError(t, svc.UpdateCategory(ctx, task.ID, models.CategoryBacklog))

	select {
	case <-cancelled:
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected queued task cancel function to be called")
	}
	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, updatedTask)
	assert.Equal(t, models.StatusCancelled, updatedTask.Status)
	assert.Equal(t, models.CategoryBacklog, updatedTask.Category)
	paused, err := goalSvc.GetGoal(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, paused)
	assert.Equal(t, models.TaskGoalStatusPaused, paused.Status)
	assert.Equal(t, goal.GoalID, paused.GoalID)
	assert.Equal(t, "stopped by user", paused.Reason)
}

func TestTaskService_UpdateCategory_ToActiveResumesGoalPausedByUserStop(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	goalSvc := NewTaskGoalService(env.TaskGoals, taskRepo, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	svc.SetTaskGoalService(goalSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Drag Back To Active Task",
		Category:  models.CategoryCompleted,
		Status:    models.StatusCancelled,
		Prompt:    "continue",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	goal, err := goalSvc.SetGoal(ctx, task.ID, "finish the objective", GoalOptions{Actor: "test"})
	require.NoError(t, err)
	require.NoError(t, goalSvc.PauseActiveGoalStoppedByUser(ctx, task.ID))

	require.NoError(t, svc.UpdateCategory(ctx, task.ID, models.CategoryActive))

	resumed, err := goalSvc.GetGoal(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, resumed)
	assert.Equal(t, goal.GoalID, resumed.GoalID)
	assert.Equal(t, models.TaskGoalStatusActive, resumed.Status)
	assert.Equal(t, "resumed by user", resumed.Reason)
}

func TestTaskService_UpdateCategory_FromRunningToActiveResetsStatus(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create a task with stale "running" status (e.g., prior execution finished without resetting)
	task := &models.Task{
		ProjectID: "default",
		Title:     "Stale Running Task",
		Category:  models.CategoryBacklog,
		Status:    models.StatusRunning,
		Prompt:    "do something",
	}
	taskRepo.Create(ctx, task)

	// Move it to active — should reset status and auto-submit despite "running" status
	if err := svc.UpdateCategory(ctx, task.ID, models.CategoryActive); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}

	// Verify status was reset to pending
	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if updatedTask.Status != models.StatusPending {
		t.Errorf("expected Status=pending after moving running task to active, got %q", updatedTask.Status)
	}

	// Verify it was auto-submitted
	select {
	case submitted := <-workerSvc.Submitted():
		if submitted.ID != task.ID {
			t.Errorf("expected submitted task ID=%s, got %s", task.ID, submitted.ID)
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("expected task to be auto-submitted when moved from running to active")
	}
}

func TestTaskService_ActiveTaskWithCompletedStatusIsNotDeleted(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create a task in the active category
	task := &models.Task{
		ProjectID: "default",
		Title:     "Active Task",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "do something",
	}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Manually set status to completed (simulating a race condition where task completes quickly)
	if err := taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}

	// Verify the task still exists and is in active category with completed status
	updatedTask, err := taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if updatedTask == nil {
		t.Fatal("task should exist")
	}
	if updatedTask.Category != models.CategoryActive {
		t.Errorf("expected Category=active, got %q", updatedTask.Category)
	}
	if updatedTask.Status != models.StatusCompleted {
		t.Errorf("expected Status=completed, got %q", updatedTask.Status)
	}

	// Verify it appears when listing tasks in the active category
	activeTasks, err := taskRepo.ListByProject(ctx, "default", "active")
	if err != nil {
		t.Fatalf("ListByProject: %v", err)
	}

	found := false
	for _, at := range activeTasks {
		if at.ID == task.ID {
			found = true
			break
		}
	}
	if !found {
		t.Error("task with category=active and status=completed should appear in active category listing")
	}
}

func TestTaskService_DeleteAll_CleansEveryUploadOwner(t *testing.T) {
	tests := []struct {
		name     string
		category models.TaskCategory
		delete   func(*TaskService, context.Context, string) (int, error)
	}{
		{name: "completed", category: models.CategoryCompleted, delete: func(s *TaskService, ctx context.Context, projectID string) (int, error) {
			return s.DeleteAllCompleted(ctx, projectID)
		}},
		{name: "backlog", category: models.CategoryBacklog, delete: func(s *TaskService, ctx context.Context, projectID string) (int, error) {
			return s.DeleteAllBacklog(ctx, projectID)
		}},
		{name: "chat", category: models.CategoryChat, delete: func(s *TaskService, ctx context.Context, projectID string) (int, error) {
			return s.DeleteAllChat(ctx, projectID)
		}},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := teststores.New(t)
			taskRepo := env.Tasks
			attachmentRepo := env.Attachments
			chatAttachmentRepo := env.ChatAttachments
			uploadsDir := filepath.Join(t.TempDir(), "uploads")
			svc := NewTaskService(taskRepo, attachmentRepo, newTestWorkerService(t))
			svc.SetDeletionUploadsDir(uploadsDir)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			task := &models.Task{ProjectID: "default", Title: "Bulk " + tt.name, Category: tt.category, Status: models.StatusCompleted, Prompt: "test"}
			require.NoError(t, taskRepo.Create(ctx, task))

			taskPath := filepath.Join(t.TempDir(), "task.txt")
			require.NoError(t, os.WriteFile(taskPath, []byte("task"), 0o600))
			require.NoError(t, attachmentRepo.Create(ctx, &models.Attachment{TaskID: task.ID, FileName: "task.txt", FilePath: taskPath, MediaType: "text/plain", FileSize: 4}))
			execID := fmt.Sprintf("bulk-exec-%d", i)
			require.NoError(t, env.Executions.Create(ctx, &models.Execution{ID: execID, TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "prompt"}))
			execPath := filepath.Join(uploadsDir, "chat", execID, "execution.txt")
			require.NoError(t, os.MkdirAll(filepath.Dir(execPath), 0o700))
			require.NoError(t, os.WriteFile(execPath, []byte("execution"), 0o600))
			require.NoError(t, chatAttachmentRepo.Create(ctx, &models.ChatAttachment{ExecutionID: execID, FileName: "execution.txt", FilePath: execPath, MediaType: "text/plain", FileSize: 9}))
			sessionID := fmt.Sprintf("%032x", i+1)
			pendingDir := filepath.Join(uploadsDir, "chat", "pending", sessionID)
			require.NoError(t, os.MkdirAll(pendingDir, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(pendingDir, "pending.txt"), []byte("pending"), 0o600))
			input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, Content: "follow up", AttachmentSessionID: sessionID}
			if tt.category == models.CategoryChat {
				input = &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: "default", RunExecutionID: execID, Content: "follow up", AttachmentSessionID: sessionID}
			}
			require.NoError(t, env.ThreadInputs.CreateQueued(ctx, input))
			count, err := tt.delete(svc, ctx, "default")
			require.NoError(t, err)
			require.Equal(t, 1, count)
			require.NoFileExists(t, taskPath)
			require.NoFileExists(t, execPath)
			require.NoDirExists(t, pendingDir)
		})
	}
}

func TestTaskService_DeleteAll_SkipsWorkersDeletedWithLead(t *testing.T) {
	for _, category := range []models.TaskCategory{models.CategoryCompleted, models.CategoryBacklog} {
		t.Run(string(category), func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			tasks := teststores.New(t).Tasks
			svc := NewTaskService(tasks, nil, newTestWorkerService(t))
			status := models.StatusCompleted
			if category == models.CategoryBacklog {
				status = models.StatusCancelled
			}
			lead := &models.Task{ProjectID: "default", Title: "Lead", Category: models.CategoryActive, Status: models.StatusRunning}
			require.NoError(t, tasks.Create(ctx, lead))
			worker := &models.Task{ProjectID: lead.ProjectID, Title: "Worker", Category: models.CategoryActive, Status: status, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
			require.NoError(t, tasks.Create(ctx, worker))
			require.NoError(t, tasks.UpdateCategory(ctx, worker.ID, category))
			// Only the ordinary chained task is visible in this category while the lead is active.
			chained := &models.Task{ProjectID: lead.ProjectID, Title: "Follow-up", Category: category, Status: status, ParentTaskID: &lead.ID}
			require.NoError(t, tasks.Create(ctx, chained))
			count, err := svc.deleteAllByCategory(ctx, lead.ProjectID, category)
			require.NoError(t, err)
			require.Equal(t, 1, count)
			kept, err := tasks.GetByID(ctx, worker.ID)
			require.NoError(t, err)
			require.NotNil(t, kept)
			require.Equal(t, &lead.ID, kept.ParentTaskID)

			require.NoError(t, tasks.UpdateStatus(ctx, lead.ID, status))
			require.NoError(t, tasks.UpdateCategory(ctx, lead.ID, category))
			selected, err := tasks.ListByProject(ctx, lead.ProjectID, string(category))
			require.NoError(t, err)
			require.Len(t, selected, 2)
			require.ElementsMatch(t, []string{lead.ID, worker.ID}, []string{selected[0].ID, selected[1].ID})

			count, err = svc.deleteAllByCategory(ctx, lead.ProjectID, category)
			require.NoError(t, err)
			require.Equal(t, 2, count)
			remaining, err := tasks.ListByProject(ctx, lead.ProjectID, "")
			require.NoError(t, err)
			require.Empty(t, remaining)
		})
	}
}

func TestTaskService_DeleteAll_PreservesFilesWhenDurableDeleteFails(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, newTestWorkerService(t))
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Bulk delete failure", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "test"}
	require.NoError(t, taskRepo.Create(ctx, task))
	path := filepath.Join(t.TempDir(), "attachment.txt")
	require.NoError(t, os.WriteFile(path, []byte("content"), 0o600))
	require.NoError(t, attachmentRepo.Create(ctx, &models.Attachment{TaskID: task.ID, FileName: "attachment.txt", FilePath: path, MediaType: "text/plain", FileSize: 7}))
	err := env.Fixtures.FailTaskDeletion(ctx, task.ID, "injected bulk delete failure")
	require.NoError(t, err)

	count, err := svc.DeleteAllCompleted(ctx, "default")
	require.Zero(t, count)
	require.ErrorContains(t, err, "injected bulk delete failure")
	require.FileExists(t, path)
	stored, getErr := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, getErr)
	require.NotNil(t, stored)
}

func TestTaskService_DeleteAll_SurfacesCleanupFailureAfterDurableDelete(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, newTestWorkerService(t))
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Bulk cleanup failure", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "test"}
	require.NoError(t, taskRepo.Create(ctx, task))
	nonEmptyDirectory := filepath.Join(t.TempDir(), "not-a-file")
	require.NoError(t, os.Mkdir(nonEmptyDirectory, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(nonEmptyDirectory, "child"), []byte("content"), 0o600))
	require.NoError(t, attachmentRepo.Create(ctx, &models.Attachment{TaskID: task.ID, FileName: "attachment.txt", FilePath: nonEmptyDirectory, MediaType: "text/plain", FileSize: 7}))

	count, err := svc.DeleteAllBacklog(ctx, "default")
	require.Equal(t, 1, count)
	require.ErrorContains(t, err, "task deleted but removing attachment")
	stored, getErr := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, getErr)
	require.Nil(t, stored)
}

func TestTaskService_DeleteAllCompleted(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	projectRepo := env.Projects
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create test projects
	project1 := &models.Project{Name: "Test Project 1"}
	project2 := &models.Project{Name: "Test Project 2"}
	if err := projectRepo.Create(ctx, project1); err != nil {
		t.Fatalf("failed to create project1: %v", err)
	}
	if err := projectRepo.Create(ctx, project2); err != nil {
		t.Fatalf("failed to create project2: %v", err)
	}

	// Create tasks in various categories for project1
	completedTask1 := &models.Task{
		ProjectID: project1.ID,
		Title:     "Completed Task 1",
		Category:  models.CategoryCompleted,
		Status:    models.StatusCompleted,
		Prompt:    "p",
	}
	completedTask2 := &models.Task{
		ProjectID: project1.ID,
		Title:     "Completed Task 2",
		Category:  models.CategoryCompleted,
		Status:    models.StatusCompleted,
		Prompt:    "p",
	}
	activeTask := &models.Task{
		ProjectID: project1.ID,
		Title:     "Active Task",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "p",
	}

	// Create completed task in different project (should NOT be deleted)
	completedTaskProject2 := &models.Task{
		ProjectID: project2.ID,
		Title:     "Completed Task Project 2",
		Category:  models.CategoryCompleted,
		Status:    models.StatusCompleted,
		Prompt:    "p",
	}

	taskRepo.Create(ctx, completedTask1)
	taskRepo.Create(ctx, completedTask2)
	taskRepo.Create(ctx, completedTaskProject2)
	svc.Create(ctx, activeTask)

	// Drain any auto-submissions
	select {
	case <-workerSvc.Submitted():
	case <-time.After(50 * time.Millisecond):
	}

	// Delete all completed tasks for project1
	count, err := svc.DeleteAllCompleted(ctx, project1.ID)
	if err != nil {
		t.Fatalf("DeleteAllCompleted: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 tasks deleted, got %d", count)
	}

	// Verify completed tasks from project1 were deleted
	task1, _ := taskRepo.GetByID(ctx, completedTask1.ID)
	if task1 != nil {
		t.Error("expected completed task 1 to be deleted")
	}

	task2, _ := taskRepo.GetByID(ctx, completedTask2.ID)
	if task2 != nil {
		t.Error("expected completed task 2 to be deleted")
	}

	// Verify active task still exists
	activeTaskResult, _ := taskRepo.GetByID(ctx, activeTask.ID)
	if activeTaskResult == nil {
		t.Error("expected active task to still exist")
	}

	// Verify completed task from project2 was NOT deleted
	taskProject2, _ := taskRepo.GetByID(ctx, completedTaskProject2.ID)
	if taskProject2 == nil {
		t.Error("expected completed task from project2 to still exist")
	}
}

func TestTaskService_DeleteAllBacklog(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	projectRepo := env.Projects
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create test projects
	project1 := &models.Project{Name: "Test Project 1"}
	project2 := &models.Project{Name: "Test Project 2"}
	if err := projectRepo.Create(ctx, project1); err != nil {
		t.Fatalf("failed to create project1: %v", err)
	}
	if err := projectRepo.Create(ctx, project2); err != nil {
		t.Fatalf("failed to create project2: %v", err)
	}

	// Create tasks in various categories for project1
	backlogTask1 := &models.Task{
		ProjectID: project1.ID,
		Title:     "Backlog Task 1",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	backlogTask2 := &models.Task{
		ProjectID: project1.ID,
		Title:     "Backlog Task 2",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	activeTask := &models.Task{
		ProjectID: project1.ID,
		Title:     "Active Task",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "p",
	}

	// Create backlog task in different project (should NOT be deleted)
	backlogTaskProject2 := &models.Task{
		ProjectID: project2.ID,
		Title:     "Backlog Task Project 2",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "p",
	}

	taskRepo.Create(ctx, backlogTask1)
	taskRepo.Create(ctx, backlogTask2)
	taskRepo.Create(ctx, backlogTaskProject2)
	svc.Create(ctx, activeTask)

	// Drain any auto-submissions
	select {
	case <-workerSvc.Submitted():
	case <-time.After(50 * time.Millisecond):
	}

	// Delete all backlog tasks for project1
	count, err := svc.DeleteAllBacklog(ctx, project1.ID)
	if err != nil {
		t.Fatalf("DeleteAllBacklog: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 tasks deleted, got %d", count)
	}

	// Verify backlog tasks from project1 were deleted
	task1, _ := taskRepo.GetByID(ctx, backlogTask1.ID)
	if task1 != nil {
		t.Error("expected backlog task 1 to be deleted")
	}

	task2, _ := taskRepo.GetByID(ctx, backlogTask2.ID)
	if task2 != nil {
		t.Error("expected backlog task 2 to be deleted")
	}

	// Verify active task still exists
	activeTaskResult, _ := taskRepo.GetByID(ctx, activeTask.ID)
	if activeTaskResult == nil {
		t.Error("expected active task to still exist")
	}

	// Verify backlog task from project2 was NOT deleted
	taskProject2, _ := taskRepo.GetByID(ctx, backlogTaskProject2.ID)
	if taskProject2 == nil {
		t.Error("expected backlog task from project2 to still exist")
	}
}

func TestTaskService_ActivateAllBacklog(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	projectRepo := env.Projects
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create test projects
	project1 := &models.Project{Name: "Test Project 1"}
	if err := projectRepo.Create(ctx, project1); err != nil {
		t.Fatalf("failed to create project1: %v", err)
	}

	// Create backlog tasks for project1
	backlogTask1 := &models.Task{
		ProjectID: project1.ID,
		Title:     "Backlog Task 1",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	backlogTask2 := &models.Task{
		ProjectID: project1.ID,
		Title:     "Backlog Task 2",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "p",
	}

	taskRepo.Create(ctx, backlogTask1)
	taskRepo.Create(ctx, backlogTask2)

	// Activate all backlog tasks for project1
	count, err := svc.ActivateAllBacklog(ctx, project1.ID)
	if err != nil {
		t.Fatalf("ActivateAllBacklog: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 tasks activated, got %d", count)
	}

	// Verify tasks are now active with pending status
	task1, _ := taskRepo.GetByID(ctx, backlogTask1.ID)
	if task1 == nil {
		t.Fatal("expected backlog task 1 to exist")
	}
	if task1.Category != models.CategoryActive {
		t.Errorf("expected task 1 category to be active, got %s", task1.Category)
	}
	if task1.Status != models.StatusPending {
		t.Errorf("expected task 1 status to be pending, got %s", task1.Status)
	}

	task2, _ := taskRepo.GetByID(ctx, backlogTask2.ID)
	if task2 == nil {
		t.Fatal("expected backlog task 2 to exist")
	}
	if task2.Category != models.CategoryActive {
		t.Errorf("expected task 2 category to be active, got %s", task2.Category)
	}
	if task2.Status != models.StatusPending {
		t.Errorf("expected task 2 status to be pending, got %s", task2.Status)
	}

	// Verify tasks were submitted to worker
	submittedTasks := make(map[string]bool)
	timeout := time.After(100 * time.Millisecond)
	for i := 0; i < 2; i++ {
		select {
		case task := <-workerSvc.Submitted():
			submittedTasks[task.ID] = true
		case <-timeout:
			break
		}
	}

	if !submittedTasks[backlogTask1.ID] {
		t.Error("expected task 1 to be submitted to worker")
	}
	if !submittedTasks[backlogTask2.ID] {
		t.Error("expected task 2 to be submitted to worker")
	}
}

func TestTaskService_ActivateAllBacklog_ResumesGoalPausedByUserStop(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	projectRepo := env.Projects
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	goalSvc := NewTaskGoalService(env.TaskGoals, taskRepo, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	svc.SetTaskGoalService(goalSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	project := &models.Project{Name: "Stopped Goal Activation Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	task := &models.Task{
		ProjectID: project.ID,
		Title:     "Stopped Backlog Goal",
		Category:  models.CategoryBacklog,
		Status:    models.StatusCancelled,
		Prompt:    "continue",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	goal, err := goalSvc.SetGoal(ctx, task.ID, "finish the objective", GoalOptions{Actor: "test"})
	require.NoError(t, err)
	require.NoError(t, goalSvc.PauseActiveGoalStoppedByUser(ctx, task.ID))

	count, err := svc.ActivateAllBacklog(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, count)

	updated, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, updated)
	assert.Equal(t, models.CategoryActive, updated.Category)
	assert.Equal(t, models.StatusPending, updated.Status)

	select {
	case submitted := <-workerSvc.Submitted():
		assert.Equal(t, task.ID, submitted.ID)
	case <-time.After(100 * time.Millisecond):
		t.Fatal("expected activated task to be submitted to worker")
	}

	resumed, err := goalSvc.GetGoal(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, resumed)
	assert.Equal(t, goal.GoalID, resumed.GoalID)
	assert.Equal(t, models.TaskGoalStatusActive, resumed.Status)
	assert.Equal(t, "resumed by user", resumed.Reason)
}

func TestWorkerService_Submit_SkipsChatTasks(t *testing.T) {
	workerSvc := newTestWorkerService(t)

	chatTask := models.Task{
		ID:       "chat-task-id",
		Title:    "Chat: hello",
		Category: models.CategoryChat,
		Status:   models.StatusPending,
		Prompt:   "hello",
	}

	// Submit chat task - should be rejected
	workerSvc.Submit(chatTask)

	// Verify it was NOT submitted to the channel
	select {
	case <-workerSvc.Submitted():
		t.Error("chat task should NOT be submitted to worker pool")
	case <-time.After(100 * time.Millisecond):
		// Expected - nothing submitted
	}
}

func TestTaskService_ExecuteBacklogTasks_All(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create backlog tasks with different priorities
	task1 := &models.Task{
		ProjectID: "default",
		Title:     "Backlog Low",
		Category:  models.CategoryBacklog,
		Priority:  1,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	task2 := &models.Task{
		ProjectID: "default",
		Title:     "Backlog High",
		Category:  models.CategoryBacklog,
		Priority:  3,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	task3 := &models.Task{
		ProjectID: "default",
		Title:     "Backlog Urgent",
		Category:  models.CategoryBacklog,
		Priority:  4,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	taskRepo.Create(ctx, task1)
	taskRepo.Create(ctx, task2)
	taskRepo.Create(ctx, task3)

	// Execute all backlog tasks (priority=0 means all)
	tasks, submitted, err := svc.ExecuteBacklogTasks(ctx, "default", 0)
	if err != nil {
		t.Fatalf("ExecuteBacklogTasks: %v", err)
	}
	if len(tasks) != 3 {
		t.Errorf("expected 3 tasks, got %d", len(tasks))
	}
	if submitted != 3 {
		t.Errorf("expected 3 submitted, got %d", submitted)
	}

	// Verify all tasks moved to active with pending status
	for _, taskID := range []string{task1.ID, task2.ID, task3.ID} {
		task, _ := taskRepo.GetByID(ctx, taskID)
		if task.Category != models.CategoryActive {
			t.Errorf("task %s: expected category=active, got %s", taskID, task.Category)
		}
		if task.Status != models.StatusPending {
			t.Errorf("task %s: expected status=pending, got %s", taskID, task.Status)
		}
	}

	// Drain submitted tasks from worker channel
	submittedIDs := make(map[string]bool)
	for i := 0; i < 3; i++ {
		select {
		case task := <-workerSvc.Submitted():
			submittedIDs[task.ID] = true
		case <-time.After(100 * time.Millisecond):
			t.Fatalf("expected 3 tasks in channel, got %d", len(submittedIDs))
		}
	}
	if !submittedIDs[task1.ID] || !submittedIDs[task2.ID] || !submittedIDs[task3.ID] {
		t.Error("not all tasks were submitted to worker channel")
	}
}

func TestTaskService_ExecuteBacklogTasks_ResumesGoalPausedByUserStop(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	goalSvc := NewTaskGoalService(env.TaskGoals, taskRepo, nil)
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	svc.SetTaskGoalService(goalSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Stopped Backlog Goal",
		Category:  models.CategoryBacklog,
		Priority:  3,
		Status:    models.StatusCancelled,
		Prompt:    "continue",
	}
	require.NoError(t, taskRepo.Create(ctx, task))
	goal, err := goalSvc.SetGoal(ctx, task.ID, "finish the objective", GoalOptions{Actor: "test"})
	require.NoError(t, err)
	require.NoError(t, goalSvc.PauseActiveGoalStoppedByUser(ctx, task.ID))

	_, submitted, err := svc.ExecuteBacklogTasks(ctx, "default", 0)
	require.NoError(t, err)
	assert.Equal(t, 1, submitted)
	resumed, err := goalSvc.GetGoal(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, resumed)
	assert.Equal(t, goal.GoalID, resumed.GoalID)
	assert.Equal(t, models.TaskGoalStatusActive, resumed.Status)
	assert.Equal(t, "resumed by user", resumed.Reason)
}

func TestTaskService_ExecuteBacklogTasks_FilterByPriority(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create backlog tasks with different priorities
	taskLow := &models.Task{
		ProjectID: "default",
		Title:     "Low Priority",
		Category:  models.CategoryBacklog,
		Priority:  1,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	taskHigh := &models.Task{
		ProjectID: "default",
		Title:     "High Priority",
		Category:  models.CategoryBacklog,
		Priority:  3,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	taskUrgent := &models.Task{
		ProjectID: "default",
		Title:     "Urgent Priority",
		Category:  models.CategoryBacklog,
		Priority:  4,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	taskRepo.Create(ctx, taskLow)
	taskRepo.Create(ctx, taskHigh)
	taskRepo.Create(ctx, taskUrgent)

	// Execute only priority 3 (high) tasks
	tasks, submitted, err := svc.ExecuteBacklogTasks(ctx, "default", 3)
	if err != nil {
		t.Fatalf("ExecuteBacklogTasks: %v", err)
	}
	if len(tasks) != 1 {
		t.Errorf("expected 1 task, got %d", len(tasks))
	}
	if submitted != 1 {
		t.Errorf("expected 1 submitted, got %d", submitted)
	}

	// Verify only the high priority task was moved
	high, _ := taskRepo.GetByID(ctx, taskHigh.ID)
	if high.Category != models.CategoryActive {
		t.Errorf("high priority task: expected category=active, got %s", high.Category)
	}

	// Low and urgent should remain in backlog
	low, _ := taskRepo.GetByID(ctx, taskLow.ID)
	if low.Category != models.CategoryBacklog {
		t.Errorf("low priority task: expected category=backlog, got %s", low.Category)
	}
	urgent, _ := taskRepo.GetByID(ctx, taskUrgent.ID)
	if urgent.Category != models.CategoryBacklog {
		t.Errorf("urgent priority task: expected category=backlog, got %s", urgent.Category)
	}

	// Drain submitted task
	select {
	case task := <-workerSvc.Submitted():
		if task.ID != taskHigh.ID {
			t.Errorf("expected submitted task ID=%s, got %s", taskHigh.ID, task.ID)
		}
	case <-time.After(100 * time.Millisecond):
		t.Error("expected task to be submitted to worker channel")
	}
}

func TestTaskService_ExecuteBacklogTasks_ReExecutesFailedTasks(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create a failed backlog task
	task := &models.Task{
		ProjectID: "default",
		Title:     "Failed Task",
		Category:  models.CategoryBacklog,
		Priority:  2,
		Status:    models.StatusFailed,
		Prompt:    "p",
	}
	taskRepo.Create(ctx, task)

	// Execute all backlog tasks - should include failed tasks
	tasks, submitted, err := svc.ExecuteBacklogTasks(ctx, "default", 0)
	if err != nil {
		t.Fatalf("ExecuteBacklogTasks: %v", err)
	}
	if len(tasks) != 1 {
		t.Errorf("expected 1 task (failed), got %d", len(tasks))
	}
	if submitted != 1 {
		t.Errorf("expected 1 submitted, got %d", submitted)
	}

	// Verify task was moved and status reset
	updated, _ := taskRepo.GetByID(ctx, task.ID)
	if updated.Category != models.CategoryActive {
		t.Errorf("expected category=active, got %s", updated.Category)
	}
	if updated.Status != models.StatusPending {
		t.Errorf("expected status=pending, got %s", updated.Status)
	}
}

func TestTaskService_ExecuteBacklogTasks_SkipsRunningTasks(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create a running backlog task (edge case - shouldn't normally happen, but protects against it)
	task := &models.Task{
		ProjectID: "default",
		Title:     "Running Backlog Task",
		Category:  models.CategoryBacklog,
		Priority:  2,
		Status:    models.StatusRunning,
		Prompt:    "p",
	}
	taskRepo.Create(ctx, task)

	// Execute all - running tasks should NOT be included
	tasks, submitted, err := svc.ExecuteBacklogTasks(ctx, "default", 0)
	if err != nil {
		t.Fatalf("ExecuteBacklogTasks: %v", err)
	}
	if len(tasks) != 0 {
		t.Errorf("expected 0 tasks (running excluded), got %d", len(tasks))
	}
	if submitted != 0 {
		t.Errorf("expected 0 submitted, got %d", submitted)
	}
}

func TestTaskService_ExecuteBacklogTasks_EmptyBacklog(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Execute with no backlog tasks
	tasks, submitted, err := svc.ExecuteBacklogTasks(ctx, "default", 0)
	if err != nil {
		t.Fatalf("ExecuteBacklogTasks: %v", err)
	}
	if len(tasks) != 0 {
		t.Errorf("expected 0 tasks, got %d", len(tasks))
	}
	if submitted != 0 {
		t.Errorf("expected 0 submitted, got %d", submitted)
	}
}

func TestTaskService_ExecuteBacklogTasks_ReExecutesCompletedTasks(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create a completed task in backlog with urgent priority
	completedTask := &models.Task{
		ProjectID: "default",
		Title:     "Completed Urgent",
		Prompt:    "previously completed",
		Category:  models.CategoryBacklog,
		Status:    models.StatusCompleted,
		Priority:  4,
	}
	if err := taskRepo.Create(ctx, completedTask); err != nil {
		t.Fatalf("Create: %v", err)
	}

	tasks, submitted, err := svc.ExecuteBacklogTasks(ctx, "default", 4)
	if err != nil {
		t.Fatalf("ExecuteBacklogTasks: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	if submitted != 1 {
		t.Errorf("expected 1 submitted, got %d", submitted)
	}

	// Verify task was moved to active and reset to pending
	updated, _ := taskRepo.GetByID(ctx, completedTask.ID)
	if updated.Category != models.CategoryActive {
		t.Errorf("expected category active, got %q", updated.Category)
	}
	if updated.Status != models.StatusPending {
		t.Errorf("expected status pending, got %q", updated.Status)
	}
}

func TestTaskRepo_CountBacklogByPriority(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create backlog tasks with different priorities
	tasks := []*models.Task{
		{ProjectID: "default", Title: "Low 1", Category: models.CategoryBacklog, Priority: 1, Status: models.StatusPending, Prompt: "p"},
		{ProjectID: "default", Title: "Low 2", Category: models.CategoryBacklog, Priority: 1, Status: models.StatusPending, Prompt: "p"},
		{ProjectID: "default", Title: "Normal 1", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending, Prompt: "p"},
		{ProjectID: "default", Title: "High 1", Category: models.CategoryBacklog, Priority: 3, Status: models.StatusFailed, Prompt: "p"},
		{ProjectID: "default", Title: "Running Skip", Category: models.CategoryBacklog, Priority: 3, Status: models.StatusRunning, Prompt: "p"},
		{ProjectID: "default", Title: "Active Skip", Category: models.CategoryActive, Priority: 4, Status: models.StatusPending, Prompt: "p"},
	}
	for _, task := range tasks {
		if err := taskRepo.Create(ctx, task); err != nil {
			t.Fatalf("Create task %s: %v", task.Title, err)
		}
	}

	counts, err := taskRepo.CountBacklogByPriority(ctx, "default")
	if err != nil {
		t.Fatalf("CountBacklogByPriority: %v", err)
	}

	if counts[1] != 2 {
		t.Errorf("expected 2 low priority tasks, got %d", counts[1])
	}
	if counts[2] != 1 {
		t.Errorf("expected 1 normal priority task, got %d", counts[2])
	}
	if counts[3] != 1 {
		t.Errorf("expected 1 high priority task (failed), got %d", counts[3])
	}
	if counts[4] != 0 {
		t.Errorf("expected 0 urgent priority tasks (active excluded), got %d", counts[4])
	}
}

func TestTaskService_Create_ChatTaskDoesNotAutoSubmit(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	attachmentRepo := env.Attachments
	svc := NewTaskService(taskRepo, attachmentRepo, workerSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	chatTask := &models.Task{
		ProjectID: "default",
		Title:     "Chat: test message",
		Category:  models.CategoryChat,
		Prompt:    "test message",
	}

	if err := svc.Create(ctx, chatTask); err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Verify chat task was NOT auto-submitted to worker pool
	select {
	case <-workerSvc.Submitted():
		t.Error("chat task should NOT be auto-submitted to worker pool")
	case <-time.After(100 * time.Millisecond):
		// Expected - nothing submitted
	}
}

func TestWorkerService_ProjectConcurrency_Tracking(t *testing.T) {
	env := teststores.New(t)
	projectRepo := env.Projects
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create a project with max_workers = 2
	maxW := 2
	p := &models.Project{
		Name:       "Limited Project",
		MaxWorkers: &maxW,
	}
	if err := projectRepo.Create(ctx, p); err != nil {
		t.Fatalf("Create project: %v", err)
	}

	ws := NewWorkerService(nil, 0, projectRepo)

	// Initial state: 0 running
	if got := ws.TotalRunning(); got != 0 {
		t.Errorf("expected TotalRunning=0, got %d", got)
	}
	if got := ws.ProjectRunning(p.ID); got != 0 {
		t.Errorf("expected ProjectRunning=0, got %d", got)
	}

	// Acquire first slot - should succeed
	if !ws.tryAcquireProjectSlot(p.ID) {
		t.Error("expected first slot acquisition to succeed")
	}
	if got := ws.ProjectRunning(p.ID); got != 1 {
		t.Errorf("expected ProjectRunning=1, got %d", got)
	}
	if got := ws.TotalRunning(); got != 1 {
		t.Errorf("expected TotalRunning=1, got %d", got)
	}

	// Acquire second slot - should succeed (limit is 2)
	if !ws.tryAcquireProjectSlot(p.ID) {
		t.Error("expected second slot acquisition to succeed")
	}
	if got := ws.ProjectRunning(p.ID); got != 2 {
		t.Errorf("expected ProjectRunning=2, got %d", got)
	}

	// Acquire third slot - should FAIL (limit is 2)
	if ws.tryAcquireProjectSlot(p.ID) {
		t.Error("expected third slot acquisition to FAIL (project at capacity)")
	}
	if got := ws.ProjectRunning(p.ID); got != 2 {
		t.Errorf("expected ProjectRunning still 2, got %d", got)
	}

	// Release a slot
	ws.releaseProjectSlot(p.ID)
	if got := ws.ProjectRunning(p.ID); got != 1 {
		t.Errorf("expected ProjectRunning=1 after release, got %d", got)
	}
	if got := ws.TotalRunning(); got != 1 {
		t.Errorf("expected TotalRunning=1 after release, got %d", got)
	}

	// Now acquire should succeed again
	if !ws.tryAcquireProjectSlot(p.ID) {
		t.Error("expected slot acquisition to succeed after release")
	}
}

func TestWorkerService_ProjectConcurrency_NoLimit(t *testing.T) {
	env := teststores.New(t)
	projectRepo := env.Projects

	ws := NewWorkerService(nil, 0, projectRepo)

	// Default project has no max_workers limit
	// Should always succeed
	for i := 0; i < 10; i++ {
		if !ws.tryAcquireProjectSlot("default") {
			t.Errorf("expected slot %d to succeed for unlimited project", i)
		}
	}
	if got := ws.ProjectRunning("default"); got != 10 {
		t.Errorf("expected ProjectRunning=10, got %d", got)
	}
	if got := ws.TotalRunning(); got != 10 {
		t.Errorf("expected TotalRunning=10, got %d", got)
	}

	// Release all
	for i := 0; i < 10; i++ {
		ws.releaseProjectSlot("default")
	}
	if got := ws.TotalRunning(); got != 0 {
		t.Errorf("expected TotalRunning=0 after all releases, got %d", got)
	}
}

func TestWorkerService_ProjectConcurrency_NilProjectRepo(t *testing.T) {
	// When projectRepo is nil, all slots should be allowed (no limit enforcement)
	ws := NewWorkerService(nil, 0, nil)

	for i := 0; i < 5; i++ {
		if !ws.tryAcquireProjectSlot("any-project") {
			t.Errorf("expected slot %d to succeed with nil projectRepo", i)
		}
	}
	if got := ws.TotalRunning(); got != 5 {
		t.Errorf("expected TotalRunning=5, got %d", got)
	}
}

func TestWorkerService_ProjectConcurrency_MultipleProjects(t *testing.T) {
	env := teststores.New(t)
	projectRepo := env.Projects
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Project A: max 1 worker
	maxA := 1
	pA := &models.Project{Name: "Project A", MaxWorkers: &maxA}
	projectRepo.Create(ctx, pA)

	// Project B: max 3 workers
	maxB := 3
	pB := &models.Project{Name: "Project B", MaxWorkers: &maxB}
	projectRepo.Create(ctx, pB)

	ws := NewWorkerService(nil, 0, projectRepo)

	// Fill up project A
	if !ws.tryAcquireProjectSlot(pA.ID) {
		t.Error("expected project A first slot to succeed")
	}
	if ws.tryAcquireProjectSlot(pA.ID) {
		t.Error("expected project A second slot to FAIL")
	}

	// Project B should still work
	if !ws.tryAcquireProjectSlot(pB.ID) {
		t.Error("expected project B first slot to succeed")
	}
	if !ws.tryAcquireProjectSlot(pB.ID) {
		t.Error("expected project B second slot to succeed")
	}
	if !ws.tryAcquireProjectSlot(pB.ID) {
		t.Error("expected project B third slot to succeed")
	}
	if ws.tryAcquireProjectSlot(pB.ID) {
		t.Error("expected project B fourth slot to FAIL")
	}

	// Total running should be 4 (1 from A + 3 from B)
	if got := ws.TotalRunning(); got != 4 {
		t.Errorf("expected TotalRunning=4, got %d", got)
	}
}

func TestWorkerService_SubmitReservedUpgradesExistingQueuedTask(t *testing.T) {
	ws := NewWorkerService(nil, 1, nil)
	task := models.Task{ID: "already-queued", ProjectID: "default", Category: models.CategoryActive, Status: models.StatusPending}
	ws.Submit(task)
	task.Status = models.StatusRunning
	ws.SubmitReserved(task, "durable-execution")

	ws.mu.Lock()
	defer ws.mu.Unlock()
	if ws.reserved[task.ID] != "durable-execution" || len(ws.queue) != 1 || ws.queue[0].Status != models.StatusRunning {
		t.Fatalf("queued task was not upgraded atomically: reserved=%q queue=%#v", ws.reserved[task.ID], ws.queue)
	}
}

func TestWorkerService_StartReconcilesDurableActiveLaneReservationWhileCapacityFull(t *testing.T) {
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	defer cancel()
	env := teststores.New(t)
	taskRepo := env.Tasks
	execRepo := env.Executions
	task := &models.Task{ProjectID: "default", Title: "Restart reserved worker task", Category: models.CategoryBacklog, Status: models.StatusPending}
	require.NoError(t, taskRepo.Create(ctx, task))
	admissions, err := taskRepo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending}}, models.StatusRunning)
	require.NoError(t, err)
	require.Len(t, admissions, 1)

	worker := NewWorkerService(nil, 1, nil)
	worker.SetTaskRepo(taskRepo)
	require.True(t, worker.TryAcquireProjectSlot("occupied-project"))
	defer worker.ReleaseProjectSlot("occupied-project")
	worker.Start(ctx)
	defer worker.Stop()
	worker.mu.Lock()
	defer worker.mu.Unlock()
	require.True(t, worker.pending[task.ID])
	require.Equal(t, admissions[0].ExecutionID, worker.reserved[task.ID])
	require.Len(t, worker.queue, 1)
	reserved, err := execRepo.GetByID(ctx, admissions[0].ExecutionID)
	require.NoError(t, err)
	require.Equal(t, models.ExecQueued, reserved.Status)
}

func TestWorkerService_ReservedDispatchRefreshesMetadataAfterCapacityWait(t *testing.T) {
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	defer cancel()
	env := teststores.New(t)
	taskRepo := env.Tasks
	execRepo := env.Executions
	modelRepo := env.LLMConfigs
	firstModel := &models.LLMConfig{Name: "Capacity original model", Provider: models.ProviderTest, Model: "original-model"}
	secondModel := &models.LLMConfig{Name: "Capacity current model", Provider: models.ProviderTest, Model: "current-model"}
	require.NoError(t, modelRepo.Create(ctx, firstModel))
	require.NoError(t, modelRepo.Create(ctx, secondModel))
	task := &models.Task{ProjectID: "default", Title: "Reserved metadata capacity wait", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "original prompt", AgentID: &firstModel.ID}
	require.NoError(t, taskRepo.Create(ctx, task))
	admissions, err := taskRepo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending}}, models.StatusRunning)
	require.NoError(t, err)
	require.Len(t, admissions, 1)

	defaultProject, err := env.Projects.GetByID(ctx, "default")
	require.NoError(t, err)
	maxWorkers := 1
	defaultProject.MaxWorkers = &maxWorkers
	require.NoError(t, env.Projects.Update(ctx, defaultProject))
	worker := NewWorkerService(nil, 2, nil)
	worker.SetProjectRepo(env.Projects)
	worker.SetTaskRepo(taskRepo)
	worker.SetExecutionRepo(execRepo)
	worker.SetLLMConfigRepo(modelRepo)
	require.True(t, worker.TryAcquireProjectSlot("default"))
	worker.Start(ctx)
	defer worker.Stop()
	boardTasks, err := taskRepo.ListBoardByProjectWithCategorySorts(ctx, "default", "", "", "")
	require.NoError(t, err)
	require.Len(t, boardTasks, 1)
	require.True(t, boardTasks[0].WorkerCapacityQueued, "project capacity wait must render in Queued")
	waitingExecution, err := execRepo.GetByID(ctx, admissions[0].ExecutionID)
	require.NoError(t, err)
	require.Equal(t, models.ExecQueued, waitingExecution.Status)

	current, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	current.Prompt = "current prompt"
	current.AgentID = &secondModel.ID
	require.NoError(t, taskRepo.Update(ctx, current))
	worker.ReleaseProjectSlot("default")
	worker.dispatchNext()

	require.Eventually(t, func() bool {
		execution, getErr := execRepo.GetByID(ctx, admissions[0].ExecutionID)
		return getErr == nil && execution != nil && execution.Status != models.ExecQueued
	}, 3*time.Second, 10*time.Millisecond)
	execution, err := execRepo.GetByID(ctx, admissions[0].ExecutionID)
	require.NoError(t, err)
	require.Equal(t, "current prompt", execution.PromptSent)
	require.Equal(t, secondModel.ID, execution.AgentConfigID)
	count, err := execRepo.CountByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, 1, count)
}

func TestWorkerService_RetriesTransientReservedClaimFailureWithSameExecution(t *testing.T) {
	ctx, cancel := context.WithCancel(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID))
	defer cancel()
	env := teststores.New(t)
	taskRepo := env.Tasks
	execRepo := env.Executions
	task := &models.Task{ProjectID: "default", Title: "Retry reserved claim", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "run once"}
	require.NoError(t, taskRepo.Create(ctx, task))
	admissions, err := taskRepo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending}}, models.StatusRunning)
	require.NoError(t, err)
	require.Len(t, admissions, 1)

	worker := NewWorkerService(nil, 1, nil)
	worker.SetTaskRepo(taskRepo)
	worker.SetExecutionRepo(execRepo)
	var attempts atomic.Int32
	worker.beforeReservedTaskClaim = func(models.Task) error {
		if attempts.Add(1) == 1 {
			return assert.AnError
		}
		return nil
	}
	worker.Start(ctx)
	defer worker.Stop()
	require.Eventually(t, func() bool {
		execution, getErr := execRepo.GetByID(ctx, admissions[0].ExecutionID)
		return getErr == nil && execution != nil && execution.Status != models.ExecQueued && attempts.Load() >= 2
	}, 3*time.Second, 10*time.Millisecond)
	count, err := execRepo.CountByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, 1, count, "retry must reuse the durable execution reservation")
}

func TestWorkerService_PrunesAndCancelsStaleDurableReservation(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	env := teststores.New(t)
	taskRepo := env.Tasks
	execRepo := env.Executions
	task := &models.Task{ProjectID: "default", Title: "Cancelled reserved worker task", Category: models.CategoryBacklog, Status: models.StatusPending}
	require.NoError(t, taskRepo.Create(ctx, task))
	admissions, err := taskRepo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending}}, models.StatusRunning)
	require.NoError(t, err)
	err = env.Fixtures.SetTaskStatus(ctx, task.ID, models.StatusCancelled)
	require.NoError(t, err)

	worker := NewWorkerService(nil, 1, nil)
	worker.SetTaskRepo(taskRepo)
	worker.SetExecutionRepo(execRepo)
	worker.Start(ctx)
	defer worker.Stop()
	worker.SubmitReserved(admissions[0].Task, admissions[0].ExecutionID)
	worker.mu.Lock()
	require.False(t, worker.pending[task.ID])
	require.Empty(t, worker.reserved[task.ID])
	worker.mu.Unlock()
	execution, err := execRepo.GetByID(ctx, admissions[0].ExecutionID)
	require.NoError(t, err)
	require.Equal(t, models.ExecCancelled, execution.Status)
}

func TestWorkerService_DispatchPrunesNonPendingTasks(t *testing.T) {
	// When dispatchNext scans the queue, tasks whose status changed to
	// completed should be pruned from the queue instead of being dispatched.
	env := teststores.New(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	project := &models.Project{Name: "Test Project"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	ws := NewWorkerService(nil, 1, projectRepo)
	ws.SetTaskRepo(taskRepo)

	// Create a task and mark it completed
	task := &models.Task{
		ProjectID: project.ID,
		Title:     "Already Completed Task",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "test",
	}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("failed to create task: %v", err)
	}
	if err := taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted); err != nil {
		t.Fatalf("failed to update status: %v", err)
	}

	// Add directly to queue and pending map
	ws.mu.Lock()
	ws.pending[task.ID] = true
	ws.queue = append(ws.queue, *task)
	ws.mu.Unlock()

	// Start the service — dispatchNext will be called and should prune the stale task
	ws.Start(ctx)
	defer ws.Stop()
	ws.dispatchNext()

	ws.mu.Lock()
	inPending := ws.pending[task.ID]
	queueLen := len(ws.queue)
	ws.mu.Unlock()

	if inPending {
		t.Error("expected completed task to be pruned from pending map")
	}
	if queueLen != 0 {
		t.Errorf("expected empty queue after pruning, got %d", queueLen)
	}
}

func TestWorkerService_DispatchPrunesNonActiveCategoryTasks(t *testing.T) {
	// When a task's category is changed away from active/scheduled,
	// dispatchNext should prune it from the queue.
	env := teststores.New(t)
	projectRepo := env.Projects
	taskRepo := env.Tasks
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	project := &models.Project{Name: "Test Project"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("failed to create project: %v", err)
	}

	ws := NewWorkerService(nil, 1, projectRepo)
	ws.SetTaskRepo(taskRepo)

	task := &models.Task{
		ProjectID: project.ID,
		Title:     "Moved Away Task",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "test",
	}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("failed to create task: %v", err)
	}
	if err := taskRepo.UpdateCategory(ctx, task.ID, models.CategoryCompleted); err != nil {
		t.Fatalf("failed to update category: %v", err)
	}

	// Add directly to queue
	ws.mu.Lock()
	ws.pending[task.ID] = true
	ws.queue = append(ws.queue, *task)
	ws.mu.Unlock()

	ws.Start(ctx)
	defer ws.Stop()
	ws.dispatchNext()

	ws.mu.Lock()
	inPending := ws.pending[task.ID]
	queueLen := len(ws.queue)
	ws.mu.Unlock()

	if inPending {
		t.Error("expected non-active-category task to be pruned from pending map")
	}
	if queueLen != 0 {
		t.Errorf("expected empty queue after pruning, got %d", queueLen)
	}
}
func TestTaskService_MoveTasksToActiveLaneRoutesSingleSwarmPlannerAndReturnsLaneConflict(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	taskSvc := NewTaskService(taskRepo, nil, workerSvc)
	swarmSvc := NewSwarmService(taskSvc, taskRepo, nil, workerSvc)
	taskSvc.SetSwarmService(swarmSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	parent, err := swarmSvc.CreateSwarmTask(ctx, CreateSwarmTaskRequest{ProjectID: "default", Title: "Lane move swarm", Prompt: "plan later", Category: models.CategoryBacklog, MaxWorkers: 2, ReviewerEnabled: true, MergerEnabled: true})
	require.NoError(t, err)

	err = taskSvc.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: parent.ID, ExpectedCategory: parent.Category, ExpectedStatus: parent.Status}}, models.StatusRunning)
	require.ErrorIs(t, err, ErrActiveLaneLifecycleRouted)
	assertPlannerSubmittedForParent(t, taskRepo, workerSvc, parent.ID)
}

func TestTaskService_MoveTasksToActiveLaneFencesConcurrentSwarmParentTransition(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	taskSvc := NewTaskService(taskRepo, nil, workerSvc)
	swarmSvc := NewSwarmService(taskSvc, taskRepo, nil, workerSvc)
	taskSvc.SetSwarmService(swarmSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	parent, err := swarmSvc.CreateSwarmTask(ctx, CreateSwarmTaskRequest{ProjectID: "default", Title: "Concurrent lane move swarm", Prompt: "plan later", Category: models.CategoryBacklog, MaxWorkers: 2, ReviewerEnabled: true, MergerEnabled: true})
	require.NoError(t, err)
	taskSvc.beforeActiveLaneLifecycleRoute = func() {
		require.NoError(t, taskRepo.UpdateStatus(ctx, parent.ID, models.StatusCompleted))
	}

	err = taskSvc.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: parent.ID, ExpectedCategory: parent.Category, ExpectedStatus: parent.Status}}, models.StatusRunning)
	require.ErrorIs(t, err, persistence.ErrActiveLaneTaskChanged)
	loaded, loadErr := taskRepo.GetByID(ctx, parent.ID)
	require.NoError(t, loadErr)
	require.Equal(t, models.CategoryBacklog, loaded.Category)
	require.Equal(t, models.StatusCompleted, loaded.Status)
	planner, plannerErr := taskRepo.FindSwarmChildByRole(ctx, parent.ID, models.SwarmRolePlanner)
	require.NoError(t, plannerErr)
	require.Nil(t, planner)
}

func TestTaskService_ActivateAllBacklogStartsSwarmPlanner(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	projectRepo := env.Projects
	workerSvc := newTestWorkerService(t)
	taskSvc := NewTaskService(taskRepo, nil, workerSvc)
	swarmSvc := NewSwarmService(taskSvc, taskRepo, nil, workerSvc)
	taskSvc.SetSwarmService(swarmSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	project := &models.Project{Name: "Swarm Bulk Activation"}
	require.NoError(t, projectRepo.Create(ctx, project))
	parent, err := swarmSvc.CreateSwarmTask(ctx, CreateSwarmTaskRequest{ProjectID: project.ID, Title: "Deferred swarm", Prompt: "plan later", Category: models.CategoryBacklog, MaxWorkers: 2, ReviewerEnabled: true, MergerEnabled: true})
	require.NoError(t, err)

	count, err := taskSvc.ActivateAllBacklog(ctx, project.ID)
	require.NoError(t, err)
	assert.Equal(t, 1, count)
	assertPlannerSubmittedForParent(t, taskRepo, workerSvc, parent.ID)
}

func TestTaskService_ExecuteBacklogTasksStartsSwarmPlanner(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	taskSvc := NewTaskService(taskRepo, nil, workerSvc)
	swarmSvc := NewSwarmService(taskSvc, taskRepo, nil, workerSvc)
	taskSvc.SetSwarmService(swarmSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	parent, err := swarmSvc.CreateSwarmTask(ctx, CreateSwarmTaskRequest{ProjectID: "default", Title: "Deferred priority swarm", Prompt: "plan later", Category: models.CategoryBacklog, Priority: 3, MaxWorkers: 2, ReviewerEnabled: true, MergerEnabled: true})
	require.NoError(t, err)

	_, submitted, err := taskSvc.ExecuteBacklogTasks(ctx, "default", 3)
	require.NoError(t, err)
	assert.Equal(t, 1, submitted)
	assertPlannerSubmittedForParent(t, taskRepo, workerSvc, parent.ID)
}

func TestTaskService_ExecuteTasksByTagsStartsSwarmPlanner(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	taskSvc := NewTaskService(taskRepo, nil, workerSvc)
	swarmSvc := NewSwarmService(taskSvc, taskRepo, nil, workerSvc)
	taskSvc.SetSwarmService(swarmSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	parent, err := swarmSvc.CreateSwarmTask(ctx, CreateSwarmTaskRequest{ProjectID: "default", Title: "Deferred tagged swarm", Prompt: "plan later", Category: models.CategoryBacklog, Tag: models.TagBug, Priority: 4, MaxWorkers: 2, ReviewerEnabled: true, MergerEnabled: true})
	require.NoError(t, err)

	_, submitted, err := taskSvc.ExecuteTasksByTags(ctx, []models.TaskTag{models.TagBug}, "default", 1, false)
	require.NoError(t, err)
	assert.Equal(t, 1, submitted)
	assertPlannerSubmittedForParent(t, taskRepo, workerSvc, parent.ID)
}

// Regression for #1935: a bulk rerun must not complete on the prior generation.
func TestTaskService_ExecuteTasksByTagsRerunsCompletedSwarm(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stages bool
		tags   []models.TaskTag
	}{
		{"workers only", false, []models.TaskTag{"release"}},
		{"review and merge", true, []models.TaskTag{"release"}},
		{"priority only", true, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stages := tc.stages
			env := teststores.New(t)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			ws := newTestWorkerService(t)
			taskSvc := NewTaskService(env.Tasks, nil, ws)
			swarm := NewSwarmService(taskSvc, env.Tasks, env.Executions, ws)
			taskSvc.SetSwarmService(swarm)
			parent, err := swarm.CreateSwarmTask(ctx, CreateSwarmTaskRequest{ProjectID: "default", Title: "Release checks", Prompt: "Check current inputs", Category: models.CategoryBacklog, Tag: "release", MaxWorkers: 1, ReviewerEnabled: stages, MergerEnabled: stages})
			require.NoError(t, err)
			load := func(id string) *models.Task {
				task, err := env.Tasks.GetByID(ctx, id)
				require.NoError(t, err)
				require.NotNil(t, task)
				return task
			}
			child := func(role models.SwarmRole) *models.Task {
				task, err := env.Tasks.FindSwarmChildByRole(ctx, parent.ID, role)
				require.NoError(t, err)
				require.NotNil(t, task)
				return task
			}
			// Consume the fake worker queue as executions are driven explicitly below.
			take := func(id string) {
				select {
				case task := <-ws.Submitted():
					require.Equal(t, id, task.ID)
				case <-time.After(time.Second):
					t.Fatal("expected fresh submission")
				}
				ws.mu.Lock()
				delete(ws.pending, id)
				for i, task := range ws.queue {
					if task.ID == id {
						ws.queue = append(ws.queue[:i], ws.queue[i+1:]...)
						break
					}
				}
				ws.mu.Unlock()
			}
			noSubmission := func() {
				select {
				case task := <-ws.Submitted():
					t.Fatalf("unexpected submission: %s", task.ID)
				default:
				}
			}
			completedAt := time.Now().Add(-time.Hour)
			finish := func(id, output string) {
				task := load(id)
				execution := &models.Execution{TaskID: id, Status: models.ExecRunning, PromptSent: task.Prompt}
				require.NoError(t, env.Executions.Create(ctx, execution))
				require.NoError(t, env.Executions.Complete(ctx, execution.ID, models.ExecCompleted, output, "", 0, 1))
				// Keep simulated runs ordered even with second-resolution timestamps.
				completedAt = completedAt.Add(time.Second)
				require.NoError(t, env.Fixtures.SetExecutionCompletedAt(ctx, execution.ID, completedAt))
				require.NoError(t, env.Tasks.UpdateStatus(ctx, id, models.StatusCompleted))
				require.NoError(t, swarm.OnChildCompleted(ctx, id))
			}
			plan := func(id string) string {
				return fmt.Sprintf(`{"workers":[{"task_id":%q,"title":"Release worker","prompt":"Check current inputs","worker_kind":"backend","ownership":["internal/service"],"isolation":"worktree","required":true}],"reviewer_prompt":"Review fresh checks","merger_prompt":"Integrate fresh checks"}`, id)
			}
			_, submitted, err := taskSvc.ExecuteTasksByTags(ctx, []models.TaskTag{"release"}, "default", 1, false)
			require.NoError(t, err)
			require.Equal(t, 1, submitted)
			planner := child(models.SwarmRolePlanner)
			take(planner.ID)
			noSubmission()
			finish(planner.ID, plan(""))
			worker := child(models.SwarmRoleWorker)
			require.Empty(t, worker.Tag)
			take(worker.ID)
			finish(worker.ID, "original checks")
			if stages {
				reviewer := child(models.SwarmRoleReviewer)
				take(reviewer.ID)
				finish(reviewer.ID, "original review")
				merger := child(models.SwarmRoleMerger)
				take(merger.ID)
				finish(merger.ID, "original integration")
			}
			require.Equal(t, models.StatusCompleted, load(parent.ID).Status)
			oldConfig, err := models.ParseSwarmConfig(load(parent.ID).SwarmConfig)
			require.NoError(t, err)
			before := load(parent.ID)
			tasks, submitted, err := taskSvc.ExecuteTasksByTags(ctx, []models.TaskTag{"release"}, "default", 1, false)
			require.NoError(t, err)
			require.Empty(t, tasks)
			require.Zero(t, submitted)
			require.Equal(t, before, load(parent.ID))
			noSubmission()

			children, err := env.Tasks.ListSwarmChildren(ctx, parent.ID)
			require.NoError(t, err)
			tasks, submitted, err = taskSvc.ExecuteTasksByTags(ctx, []models.TaskTag{""}, "default", 1, true)
			require.NoError(t, err)
			require.Zero(t, submitted)
			require.Empty(t, tasks)
			noSubmission()
			require.Equal(t, before, load(parent.ID))
			after, err := env.Tasks.ListSwarmChildren(ctx, parent.ID)
			require.NoError(t, err)
			require.ElementsMatch(t, children, after)

			tasks, submitted, err = taskSvc.ExecuteTasksByTags(ctx, tc.tags, "default", 1, true)
			require.NoError(t, err)
			require.Equal(t, 1, submitted)
			require.Len(t, tasks, 1)
			require.Equal(t, parent.ID, tasks[0].ID)
			take(planner.ID)
			noSubmission()
			cfg, err := models.ParseSwarmConfig(load(parent.ID).SwarmConfig)
			require.NoError(t, err)
			require.Equal(t, oldConfig.Generation+1, cfg.Generation)
			require.Less(t, cfg.ReviewedGeneration, cfg.Generation)
			require.Less(t, cfg.MergedGeneration, cfg.Generation)
			require.NotEqual(t, models.StatusCompleted, load(parent.ID).Status)
			finish(planner.ID, plan(worker.ID))
			take(worker.ID)
			workerCfg, err := models.ParseSwarmConfig(load(worker.ID).SwarmConfig)
			require.NoError(t, err)
			require.Equal(t, cfg.Generation, workerCfg.RerunGeneration)
			require.Less(t, workerCfg.CompletedGeneration, cfg.Generation)
			require.Equal(t, models.StatusPending, load(worker.ID).Status)
			require.NotEqual(t, models.StatusCompleted, load(parent.ID).Status)
			// The same applied plan callback must never enqueue the worker again.
			require.NoError(t, swarm.OnChildCompleted(ctx, planner.ID))
			noSubmission()
			finish(worker.ID, "fresh checks")
			if stages {
				require.NotEqual(t, models.StatusCompleted, load(parent.ID).Status)
				reviewer := child(models.SwarmRoleReviewer)
				take(reviewer.ID)
				noSubmission() // The previous review must not start the merger.
				finish(reviewer.ID, "fresh review")
				require.NotEqual(t, models.StatusCompleted, load(parent.ID).Status)
				merger := child(models.SwarmRoleMerger)
				take(merger.ID)
				finish(merger.ID, "fresh integration")
			}
			require.Equal(t, models.StatusCompleted, load(parent.ID).Status)
			workerExecutions, err := env.Executions.ListByTask(ctx, worker.ID)
			require.NoError(t, err)
			require.Len(t, workerExecutions, 2, "rerun must execute the existing worker again")
			workerCfg, err = models.ParseSwarmConfig(load(worker.ID).SwarmConfig)
			require.NoError(t, err)
			require.Equal(t, cfg.Generation, workerCfg.CompletedGeneration)
			require.NoError(t, swarm.OnChildCompleted(ctx, planner.ID))
			noSubmission()

			ordinary := &models.Task{ProjectID: "default", Title: "Ordinary", Prompt: "Check inputs", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 1}
			require.NoError(t, env.Tasks.Create(ctx, ordinary))
			tasks, submitted, err = taskSvc.ExecuteTasksByTags(ctx, []models.TaskTag{""}, "default", 1, true)
			require.NoError(t, err)
			require.Equal(t, 1, submitted)
			require.Len(t, tasks, 1)
			require.Equal(t, ordinary.ID, tasks[0].ID)
			take(ordinary.ID)
			noSubmission()
		})
	}
}

func TestTaskService_UpdateStatusPendingStartsSwarmPlanner(t *testing.T) {
	env := teststores.New(t)
	taskRepo := env.Tasks
	workerSvc := newTestWorkerService(t)
	taskSvc := NewTaskService(taskRepo, nil, workerSvc)
	swarmSvc := NewSwarmService(taskSvc, taskRepo, nil, workerSvc)
	taskSvc.SetSwarmService(swarmSvc)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	parent, err := swarmSvc.CreateSwarmTask(ctx, CreateSwarmTaskRequest{ProjectID: "default", Title: "Active failed swarm", Prompt: "plan later", Category: models.CategoryBacklog, MaxWorkers: 2, ReviewerEnabled: true, MergerEnabled: true})
	require.NoError(t, err)
	require.NoError(t, taskRepo.UpdateCategory(ctx, parent.ID, models.CategoryActive))
	require.NoError(t, taskRepo.UpdateStatus(ctx, parent.ID, models.StatusFailed))

	require.NoError(t, taskSvc.UpdateStatus(ctx, parent.ID, models.StatusPending))
	assertPlannerSubmittedForParent(t, taskRepo, workerSvc, parent.ID)
}

func assertPlannerSubmittedForParent(t *testing.T, taskRepo persistence.TaskStore, workerSvc *WorkerService, parentID string) {
	t.Helper()
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	planner, err := taskRepo.FindSwarmChildByRole(ctx, parentID, models.SwarmRolePlanner)
	require.NoError(t, err)
	require.NotNil(t, planner)
	assert.Equal(t, models.CategoryActive, planner.Category)
	assert.Equal(t, models.StatusPending, planner.Status)

	storedParent, err := taskRepo.GetByID(ctx, parentID)
	require.NoError(t, err)
	require.NotNil(t, storedParent)
	assert.Equal(t, models.CategoryActive, storedParent.Category)
	assert.Equal(t, models.StatusBlocked, storedParent.Status)

	select {
	case submitted := <-workerSvc.Submitted():
		assert.Equal(t, planner.ID, submitted.ID)
		assert.NotEqual(t, parentID, submitted.ID, "swarm parent must not be submitted as a normal task")
	case <-time.After(time.Second):
		t.Fatal("expected planner to be submitted")
	}

	select {
	case submitted := <-workerSvc.Submitted():
		t.Fatalf("unexpected extra submitted task %s", submitted.ID)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestTaskService_ConcurrentStopRejectsActivation(t *testing.T) {
	for _, action := range []string{"run", "category"} {
		for _, admission := range []string{"original", "retry", "queued"} {
			t.Run(action+"/"+admission, func(t *testing.T) {
				env := teststores.New(t)
				worker := newTestWorkerService(t)
				svc := NewTaskService(env.Tasks, env.Attachments, worker)
				ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
				task := &models.Task{ProjectID: "default", Title: "Concurrent stop", Prompt: "original", Category: models.CategoryBacklog, Status: models.StatusRunning}
				require.NoError(t, env.Tasks.Create(ctx, task))
				agent, err := env.LLMConfigs.GetDefault(ctx)
				require.NoError(t, err)
				require.NotNil(t, agent)
				input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, InputMode: models.ThreadInputModeQueued, Content: "latest follow-up"}
				if admission == "queued" {
					require.NoError(t, env.ThreadInputs.CreateQueued(ctx, input))
				}
				runningCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				registration := worker.RegisterCancelOwned(task.ID, cancel)
				defer worker.DeregisterCancelOwned(task.ID, registration)
				entered, release := make(chan struct{}), make(chan struct{})
				calls := 0
				hook := func(hookCtx context.Context, taskID string) (bool, error) {
					calls++
					if calls == 1 {
						close(entered)
						<-release
					}
					exec := &models.Execution{TaskID: taskID, AgentConfigID: agent.ID, Status: models.ExecQueued, PromptSent: "latest follow-up", IsFollowup: true}
					switch admission {
					case "retry":
						_, err := env.Executions.CreateDirectTaskFollowupOrQueue(hookCtx, exec, &models.ThreadInput{Content: exec.PromptSent})
						return true, err
					case "queued":
						return true, env.ThreadInputs.ClaimQueuedForTaskExecutionWithModel(hookCtx, input.ID, exec, task.AgentID, agent)
					default:
						return false, nil
					}
				}
				if admission == "retry" {
					svc.SetFailedTaskThreadFollowupRetryHook(hook)
				} else {
					svc.SetQueuedTaskThreadFollowupHook(hook)
				}
				start := func() error {
					if action == "category" {
						return svc.UpdateCategory(ctx, task.ID, models.CategoryActive)
					}
					return svc.RunTask(ctx, task.ID)
				}
				done := make(chan error, 1)
				go func() { done <- start() }()
				select {
				case <-entered:
				case <-time.After(time.Second):
					t.Fatal("activation did not reach admission hook")
				}
				require.NoError(t, svc.CancelTask(ctx, task.ID))
				require.ErrorIs(t, runningCtx.Err(), context.Canceled)
				require.True(t, worker.IsTaskStopping(task.ID))
				close(release)
				require.ErrorIs(t, <-done, ErrTaskStillStopping)
				stopped, err := env.Tasks.GetByID(ctx, task.ID)
				require.NoError(t, err)
				require.Equal(t, models.CategoryBacklog, stopped.Category)
				require.Equal(t, models.StatusCancelled, stopped.Status)
				executions, err := env.Executions.ListByTaskChronological(ctx, task.ID)
				require.NoError(t, err)
				require.Empty(t, executions)
				worker.mu.Lock()
				pending := worker.pending[task.ID]
				worker.mu.Unlock()
				require.False(t, pending)
				worker.DeregisterCancelOwned(task.ID, registration)
				require.NoError(t, start())
			})
		}
	}
}

func TestTaskService_RunTask_StoppingRejectionKeepsGoalPaused(t *testing.T) {
	env := teststores.New(t)
	worker := newTestWorkerService(t)
	svc := NewTaskService(env.Tasks, env.Attachments, worker)
	goals := NewTaskGoalService(env.TaskGoals, env.Tasks, nil)
	svc.SetTaskGoalService(goals)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Stopped goal", Prompt: "continue", Category: models.CategoryActive, Status: models.StatusRunning}
	require.NoError(t, env.Tasks.Create(ctx, task))
	_, err := goals.SetGoal(ctx, task.ID, "Finish the work", GoalOptions{})
	require.NoError(t, err)
	registration := worker.RegisterCancelOwned(task.ID, func() {})
	defer worker.DeregisterCancelOwned(task.ID, registration)
	require.NoError(t, svc.CancelTask(ctx, task.ID))
	for i := 0; i < 2; i++ {
		require.ErrorIs(t, svc.RunTask(ctx, task.ID), ErrTaskStillStopping)
		goal, err := goals.GetGoal(ctx, task.ID)
		require.NoError(t, err)
		require.Equal(t, models.TaskGoalStatusPaused, goal.Status)
		require.Equal(t, TaskGoalStoppedByUserReason, goal.Reason)
	}
	worker.DeregisterCancelOwned(task.ID, registration)
	require.NoError(t, svc.RunTask(ctx, task.ID))
	goal, err := goals.GetGoal(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.TaskGoalStatusActive, goal.Status)
}

func TestTaskServiceBulkDeleteSkipsHandoff(t *testing.T) {
	env := teststores.New(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "In-flight handoff", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	require.NoError(t, env.Tasks.Create(ctx, task))
	_, err := env.Tasks.BeginTaskMove(ctx, task.ID, "cloud")
	require.NoError(t, err)
	ordinary := &models.Task{ProjectID: "default", Title: "Ordinary completed task", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	require.NoError(t, env.Tasks.Create(ctx, ordinary))
	svc := NewTaskService(env.Tasks, env.Attachments, newTestWorkerService(t))
	count, err := svc.DeleteAllCompleted(ctx, "default")
	require.NoError(t, err)
	require.Equal(t, 1, count)
	kept, err := env.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, kept)
}

func TestTaskHandoffOrdinaryCleanupAfterRetirement(t *testing.T) {
	env := teststores.New(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := createTestGitRepo(t)
	project := &models.Project{Name: "handoff cleanup", RepoPath: repo}
	require.NoError(t, env.Projects.Create(ctx, project))
	task := &models.Task{ProjectID: project.ID, Title: "Moved task", Category: models.CategoryCompleted, Status: models.StatusCompleted, WorktreeBranch: "task/cleanup-handoff"}
	require.NoError(t, env.Tasks.Create(ctx, task))
	task.WorktreePath = filepath.Join(repo, ".worktrees", "task_"+task.ID)
	runGitTest(t, repo, "worktree", "add", "-b", task.WorktreeBranch, task.WorktreePath, "HEAD")
	require.NoError(t, env.Tasks.Update(ctx, task))
	move, err := env.Tasks.BeginTaskMove(ctx, task.ID, "cloud")
	require.NoError(t, err)
	ws := NewWorktreeService(env.Tasks, env.Projects, env.Settings)
	require.NoError(t, ws.CleanupMergedWorktrees(ctx))
	_, err = os.Stat(task.WorktreePath)
	require.NoError(t, err)
	require.NoError(t, env.Tasks.FinishTaskMove(ctx, task.ID, move.ID, task.ID))
	count, err := ws.CleanupOrphanedWorktrees(ctx)
	require.NoError(t, err)
	require.Zero(t, count)
	require.NoError(t, env.Tasks.RetireTaskMove(ctx, task.ID, move.ID))
	count, err = ws.CleanupOrphanedWorktrees(ctx)
	require.NoError(t, err)
	require.Equal(t, 1, count)
	_, err = os.Stat(task.WorktreePath)
	require.True(t, os.IsNotExist(err))
}

func TestTaskService_AttachingScheduleKeepsQueuedRunAcrossRestart(t *testing.T) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	org := NewOrganizationService(env.Organizations, "secret")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	editor, err := org.Accept(ctx, invite, "schedule-editor", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", editor.UserID, "editor"))
	task := &models.Task{ProjectID: "default", Title: "Waiting before schedule", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "review"}
	require.NoError(t, env.Tasks.Create(ctx, task))
	worker := newTestWorkerService(t)
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, env.ProjectAccess, false)
	svc := NewTaskService(env.Tasks, env.Attachments, worker)
	move := persistence.ActiveLaneTaskMove{ID: task.ID, ExpectedCategory: task.Category, ExpectedStatus: task.Status}
	require.NoError(t, svc.MoveTasksToActiveLane(ctx, task.ProjectID, []persistence.ActiveLaneTaskMove{move}, models.StatusPending))
	require.Equal(t, 1, worker.QueueSize())
	schedules := NewScheduleActionService(env.Tasks, env.Schedules, worker)
	_, err = schedules.CreateAbsoluteForTask(models.WithPrincipal(t.Context(), editor.Principal), CreateAbsoluteScheduleForTaskRequest{ProjectID: task.ProjectID, TaskID: task.ID, RunAt: time.Now().Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1})
	require.NoError(t, err)
	before, err := env.Schedules.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, before, 1)
	require.Equal(t, 1, worker.QueueSize())
	fresh := newTestWorkerService(t)
	fresh.taskRepo = env.Tasks
	fresh.admissionOpen = func() bool { return false }
	fresh.Start(ctx)
	defer fresh.Stop()
	fresh.ReconcilePendingTasks(ctx)
	fresh.ReconcileReservedTasks(ctx)
	require.Equal(t, 1, fresh.QueueSize())
	id := fresh.reserved[task.ID]
	require.NotEmpty(t, id)
	require.Equal(t, worker.reserved[task.ID], id)
	user, ok, err := env.RunIdentities.ExecutionUser(ctx, id)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, models.BootstrapUserID, user)
	claim, ok, err := env.Tasks.ClaimReservedTaskForDispatch(ctx, task.ID, id)
	require.NoError(t, err)
	require.True(t, ok)
	require.False(t, claim.Task.ScheduledRun)
	_, ok, err = env.Tasks.ClaimReservedTaskForDispatch(ctx, task.ID, id)
	require.NoError(t, err)
	require.False(t, ok)
	after, err := env.Schedules.ListByTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, before, after)
}

func TestDeleteLastSchedulePreservesWork(t *testing.T) {
	for _, state := range []string{"idle", "queued", "running", "timer queued", "timer running"} {
		t.Run(state, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			env := teststores.New(t)
			task := &models.Task{ProjectID: "default", Title: "Delete last schedule", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "review"}
			require.NoError(t, env.Tasks.Create(ctx, task))
			now := time.Now().UTC().Truncate(time.Second)
			schedule := &models.Schedule{TaskID: task.ID, RunAt: now, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true, ClearContextOnStart: true}
			require.NoError(t, env.Schedules.Create(ctx, schedule))
			worker := newTestWorkerService(t)
			svc := NewTaskService(env.Tasks, env.Attachments, worker)
			timer := state == "timer queued" || state == "timer running"
			queued := state == "queued" || state == "timer queued"
			if timer {
				ok, err := env.Fixtures.ClaimScheduleOccurrence(ctx, *schedule, now, nil)
				require.NoError(t, err)
				require.True(t, ok)
			} else if state != "idle" {
				require.NoError(t, svc.RunTask(ctx, task.ID))
			}
			var id string
			if state != "idle" {
				admissions, err := env.Tasks.ListReservedActiveLaneAdmissions(ctx)
				require.NoError(t, err)
				require.Len(t, admissions, 1)
				id = admissions[0].ExecutionID
				if !queued {
					_, ok, err := env.Tasks.ClaimReservedTaskForDispatch(ctx, task.ID, id)
					require.NoError(t, err)
					require.True(t, ok)
				}
			}
			_, err := NewScheduleActionService(env.Tasks, env.Schedules, worker).Delete(ctx, task.ProjectID, DeleteScheduleRequest{ScheduleID: schedule.ID})
			require.NoError(t, err)
			got, err := env.Tasks.GetByID(ctx, task.ID)
			require.NoError(t, err)
			if state == "idle" {
				require.Equal(t, models.CategoryBacklog, got.Category)
				return
			}
			require.Equal(t, models.CategoryActive, got.Category)
			if queued {
				fresh := newTestWorkerService(t)
				fresh.taskRepo = env.Tasks
				fresh.admissionOpen = func() bool { return false }
				fresh.Start(ctx)
				defer fresh.Stop()
				fresh.ReconcilePendingTasks(ctx)
				require.Equal(t, 1, fresh.QueueSize())
				require.Equal(t, id, fresh.reserved[task.ID])
				claim, ok, err := env.Tasks.ClaimReservedTaskForDispatch(ctx, task.ID, id)
				require.NoError(t, err)
				require.True(t, ok)
				require.Equal(t, timer, claim.Task.ScheduledRun)
			}
			runs, err := env.Executions.ListByTask(ctx, task.ID)
			require.NoError(t, err)
			require.Len(t, runs, 1)
			require.Equal(t, id, runs[0].ID)
			require.Equal(t, models.ExecRunning, runs[0].Status)
		})
	}
}
