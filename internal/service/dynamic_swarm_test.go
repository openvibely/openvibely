package service

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestDynamicSwarmSingleSlotLimits(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	one := 1
	project := &models.Project{Name: "Limited", MaxWorkers: &one}
	require.NoError(t, env.Projects.Create(ctx, project))
	model := &models.LLMConfig{Name: "Limited", Provider: models.ProviderOpenAI, Model: "gpt-5.5", APIKey: "test", MaxWorkers: 1}
	require.NoError(t, env.LLMConfigs.Create(ctx, model))
	lead := models.Task{ProjectID: project.ID, Title: "Lead", Prompt: "delegate", Status: models.StatusRunning, Category: models.CategoryActive, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	exec := models.Execution{TaskID: lead.ID, Status: models.ExecRunning, AgentConfigID: model.ID}
	require.NoError(t, env.Executions.Create(ctx, &exec))
	pool := newTestWorkerService(t)
	s := &LLMService{taskSvc: NewTaskService(env.Tasks, nil, pool), taskRepo: env.Tasks, execRepo: env.Executions, llmConfigRepo: env.LLMConfigs}
	reject := func(limit string) {
		t.Helper()
		_, err := s.spawnWorker(ctx, lead, exec.ID, json.RawMessage(`{"title":"Worker","prompt":"assignment","swarm":true}`))
		require.ErrorContains(t, err, limit+" worker limit is 1")
	}
	pool.numWorkers = 1
	reject("global")
	pool.numWorkers = 2
	pool.SetProjectRepo(env.Projects)
	reject("project")
	pool.SetProjectRepo(nil)
	pool.SetLLMConfigRepo(env.LLMConfigs)
	reject("model")
	saved, err := env.Tasks.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	require.Empty(t, saved.SwarmRole)
	children, err := env.Tasks.ListSwarmChildren(ctx, lead.ID)
	require.NoError(t, err)
	require.Empty(t, children)
}

type failedWorkerBinding struct{ persistence.RunIdentityStore }

func (failedWorkerBinding) BindTask(context.Context, string) error {
	return fmt.Errorf("submission unavailable")
}

func TestDynamicSwarmPendingSubmission(t *testing.T) {
	ctx := models.WithPrincipal(testOrgContext(t), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	env := teststores.New(t)
	require.NoError(t, env.Settings.Set(ctx, "swarm_max_workers", "1"))
	model := ensureDefaultAgent(t, env.LLMConfigs)
	lead := models.Task{ProjectID: "default", Title: "Lead", Prompt: "delegate", Status: models.StatusRunning, Category: models.CategoryActive, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	exec := models.Execution{TaskID: lead.ID, Status: models.ExecRunning, AgentConfigID: model.ID}
	require.NoError(t, env.Executions.Create(ctx, &exec))
	pool := newTestWorkerService(t)
	pool.SetRunAuthorization(failedWorkerBinding{env.RunIdentities}, env.Organizations, env.ProjectAccess, false)
	s := &LLMService{taskSvc: NewTaskService(env.Tasks, nil, pool), execRepo: env.Executions}
	out, err := s.spawnWorker(ctx, lead, exec.ID, json.RawMessage(`{"title":"Worker","prompt":"assignment","swarm":true}`))
	require.NoError(t, err)
	children, err := env.Tasks.ListSwarmChildren(ctx, lead.ID)
	require.NoError(t, err)
	require.Len(t, children, 1)
	require.Equal(t, models.StatusPending, children[0].Status)
	require.Contains(t, out, `"task_id":"`+children[0].ID+`"`)
	require.Contains(t, out, `"status":"pending"`)
	require.Empty(t, pool.queue)

	// A failed insert must still be reported to the lead.
	_, err = s.spawnWorker(ctx, lead, exec.ID, json.RawMessage(`{"title":"Extra","prompt":"other","swarm":true}`))
	require.Error(t, err)

	scheduler := SchedulerService{taskRepo: env.Tasks, workerSvc: pool}
	scheduler.checkActiveTasks(ctx)
	scheduler.checkActiveTasks(ctx)
	require.Len(t, pool.queue, 1)
	require.Equal(t, children[0].ID, pool.queue[0].ID)
}

func TestDynamicSwarmRuntime(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	repo := env.Tasks
	model := &models.LLMConfig{Name: "shared", Provider: models.ProviderOpenAI, Model: "gpt-5.5", APIKey: "test"}
	require.NoError(t, env.LLMConfigs.Create(ctx, model))
	lead := models.Task{ProjectID: "default", Title: "Lead", Prompt: "private lead history", Status: models.StatusRunning, Category: models.CategoryActive, Priority: 2}
	require.NoError(t, repo.Create(ctx, &lead))
	require.NoError(t, repo.SetModelEffort(ctx, lead.ID, *model, "high"))
	exec := models.Execution{TaskID: lead.ID, Status: models.ExecRunning, AgentConfigID: model.ID}
	require.NoError(t, env.Executions.Create(ctx, &exec))
	pool := newTestWorkerService(t)
	tasks := NewTaskService(repo, nil, pool)
	s := &LLMService{taskSvc: tasks, taskRepo: repo, execRepo: env.Executions, threadInputRepo: env.ThreadInputs, llmConfigRepo: env.LLMConfigs}
	rt := s.TaskActionRuntimeTools(ctx, lead, exec.ID)
	require.True(t, rt.HasDefinition("create_task"))
	require.True(t, rt.HasDefinition("wait_for_task"))
	require.False(t, rt.HasDefinition("create_swarm_task"))
	out, handled, bad, err := rt.Executor(ctx, "create_task", json.RawMessage(`{"title":"First","prompt":"assignment","swarm":true}`))
	require.NoError(t, err)
	require.True(t, handled)
	require.False(t, bad, out)
	children, err := repo.ListSwarmChildren(ctx, lead.ID)
	require.NoError(t, err)
	require.Len(t, children, 1)
	w, err := repo.GetByID(ctx, children[0].ID)
	require.NoError(t, err)
	require.True(t, w.SharedWorker())
	require.Empty(t, w.WorktreePath)
	require.Equal(t, "assignment", w.Prompt)
	require.Equal(t, model.ID, *w.AgentID)
	effort, err := repo.ModelEffort(ctx, w.ID, *model)
	require.NoError(t, err)
	require.Equal(t, "high", effort)
	out, _, _, err = rt.Executor(ctx, "view_swarm", json.RawMessage(`{"task_id":"current"}`))
	require.NoError(t, err)
	require.Contains(t, out, `"available_slots":3`)
	require.Contains(t, out, `"assignment":"assignment"`)
	require.NotContains(t, out, "private lead history")
	out, _, _, err = rt.Executor(ctx, "create_task", json.RawMessage(`{"title":"Independent","prompt":"separate","category":"backlog"}`))
	require.NoError(t, err)
	require.Contains(t, out, "Independent")
	ind, err := repo.GetTaskForSwarmInspection(ctx, lead.ProjectID, "", "Independent")
	require.NoError(t, err)
	require.NotNil(t, ind)
	require.Nil(t, ind.ParentTaskID)
	out, err = WaitForProjectTask(ctx, repo, lead.ProjectID, json.RawMessage(fmt.Sprintf(`{"task_id":%q,"timeout_ms":10}`, ind.ID)))
	require.NoError(t, err)
	require.JSONEq(t, `{"event":"timeout"}`, out)
	workerRT := s.TaskActionRuntimeTools(ctx, *w)
	for _, name := range []string{"create_task", "edit_task", "cancel_task", "list_tasks", "execute_tasks"} {
		require.False(t, workerRT.HasDefinition(name), name)
	}
	for _, name := range []string{"wait_for_task"} {
		require.True(t, workerRT.HasDefinition(name), name)
		_, _, bad, err = workerRT.Executor(ctx, name, json.RawMessage(fmt.Sprintf(`{"task_id":%q}`, ind.ID)))
		require.Error(t, err)
		require.True(t, bad)
	}
	_, _, _, err = rt.Executor(ctx, "cancel_task", json.RawMessage(fmt.Sprintf(`{"task_id":%q}`, ind.ID)))
	require.Error(t, err)
	_, _, _, err = rt.Executor(ctx, "cancel_task", json.RawMessage(fmt.Sprintf(`{"task_id":%q}`, w.ID)))
	require.NoError(t, err)
	out, _, _, err = rt.Executor(ctx, "wait_for_task", json.RawMessage(fmt.Sprintf(`{"task_ids":[%q]}`, w.ID)))
	require.NoError(t, err)
	require.Contains(t, out, "cancelled")
	parent, err := repo.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusRunning, parent.Status)
	require.False(t, parent.LegacySwarmParent())
	dir := createTestGitRepo(t)
	require.NoError(t, repo.UpdateWorktreeInfo(ctx, lead.ID, dir, "lead"))
	ws := &WorktreeService{taskRepo: repo}
	out, _, _, err = rt.Executor(ctx, "create_task", json.RawMessage(`{"title":"Second","prompt":"worker two","swarm":true,"effort":"low"}`))
	require.NoError(t, err, out)
	second, err := repo.GetTaskForSwarmInspection(ctx, lead.ProjectID, "", "Second")
	require.NoError(t, err)
	require.NotNil(t, second)
	effort, err = repo.ModelEffort(ctx, second.ID, *model)
	require.NoError(t, err)
	require.Equal(t, "low", effort)
	path, branch, err := ws.SetupWorktree(ctx, second, dir)
	require.NoError(t, err)
	require.Empty(t, branch)
	require.Equal(t, dir, path)
	require.ErrorContains(t, ws.checkSharedWriters(ctx, parent), "still active")
	swarm := NewSwarmService(tasks, repo, env.Executions, pool)
	require.NoError(t, swarm.CancelSwarm(ctx, parent.ID))
	stopped, err := repo.GetByID(ctx, second.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCancelled, stopped.Status)
	require.Error(t, repo.UpdateStatus(ctx, second.ID, models.StatusRunning))
	require.NoError(t, ws.checkSharedWriters(ctx, parent))
}

func TestDynamicSwarmStopDuringPromotion(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	pool := newTestWorkerService(t)
	tasks := NewTaskService(env.Tasks, nil, pool)
	tasks.SetSwarmService(NewSwarmService(tasks, env.Tasks, env.Executions, pool))
	lead := models.Task{ProjectID: "default", Title: "Lead", Prompt: "delegate", Status: models.StatusRunning, Category: models.CategoryActive, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &lead))

	// Stop observed an ordinary task just before its first worker was saved.
	observed, cutoff, err := tasks.ObserveTaskCancellation(ctx, lead.ID)
	require.NoError(t, err)
	require.Empty(t, observed.SwarmRole)
	worker := models.Task{ProjectID: lead.ProjectID, Title: "Worker", Prompt: "assignment", ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	running := worker
	running.Title, running.Status, running.Category, running.Priority = "Running", models.StatusRunning, models.CategoryActive, 2
	require.NoError(t, env.Tasks.Create(ctx, &running))
	workerCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	pool.cancelFuncs[running.ID] = cancel
	require.NoError(t, tasks.Create(ctx, &worker))
	require.Len(t, pool.queue, 1)
	require.NoError(t, tasks.CancelTaskObserved(ctx, observed, cutoff))
	require.ErrorIs(t, workerCtx.Err(), context.Canceled)
	for _, id := range []string{lead.ID, running.ID, worker.ID} {
		stopped, err := env.Tasks.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, models.StatusCancelled, stopped.Status)
	}
	require.Empty(t, pool.queue)
	worker.ID, worker.Title = "", "Late worker"
	require.ErrorContains(t, tasks.Create(ctx, &worker), "only a running")
}

func TestDynamicSwarmConcurrentLimit(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	require.NoError(t, env.Settings.Set(ctx, "swarm_max_workers", "2"))
	lead := models.Task{ProjectID: "default", Title: "lead", Prompt: "lead", Status: models.StatusRunning, Category: models.CategoryActive, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	var wg sync.WaitGroup
	errs := make(chan error, 6)
	for i := range 6 {
		wg.Go(func() {
			errs <- env.Tasks.Create(ctx, &models.Task{ProjectID: lead.ProjectID, Title: fmt.Sprint(i), Prompt: "work", Priority: 2, Category: models.CategoryActive, Status: models.StatusPending, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm})
		})
	}
	wg.Wait()
	close(errs)
	for e := range errs {
		if e != nil {
			require.ErrorContains(t, e, "limit reached")
		}
	}
	children, err := env.Tasks.ListSwarmChildren(ctx, lead.ID)
	require.NoError(t, err)
	require.Len(t, children, 2)
	require.NoError(t, env.Tasks.UpdateStatus(ctx, children[0].ID, models.StatusCompleted))
	child := children[0]
	child.Title = "again"
	child.Status = models.StatusPending
	require.NoError(t, env.Tasks.Create(ctx, &child))
}

func TestDynamicSwarmChainSavePreservesPromotion(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	svc := NewTaskService(env.Tasks, nil, nil)
	lead := models.Task{ProjectID: "default", Title: "Lead", Status: models.StatusRunning, Category: models.CategoryActive}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	// Workflow loaded the standalone task before its first worker started.
	stale, err := svc.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	require.NoError(t, stale.SetChainConfig(&models.ChainConfiguration{Enabled: true, Trigger: "on_completion"}))
	worker := models.Task{ProjectID: lead.ProjectID, Title: "Worker", Status: models.StatusRunning, Category: models.CategoryActive, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &worker))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusFailed))
	require.NoError(t, svc.UpdateChainConfig(ctx, stale.ID, stale.ChainConfig))
	current, err := svc.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	require.Equal(t, stale.ChainConfig, current.ChainConfig)
	require.Equal(t, models.SwarmRoleParent, current.SwarmRole)
	require.Equal(t, models.DynamicSwarm, current.SwarmStatus)
	require.True(t, current.HoldSharedGit())
}

func TestDynamicSwarmManualRerunLimit(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	require.NoError(t, env.Settings.Set(ctx, "swarm_max_workers", "1"))
	lead := models.Task{ProjectID: "default", Title: "Lead", Status: models.StatusRunning, Category: models.CategoryActive}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	worker := models.Task{ProjectID: lead.ProjectID, Title: "Finished", Status: models.StatusCompleted, Category: models.CategoryCompleted, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &worker))
	busy := models.Task{ProjectID: lead.ProjectID, Title: "Busy", Status: models.StatusRunning, Category: models.CategoryActive, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &busy))
	pool := newTestWorkerService(t)
	svc := NewTaskService(env.Tasks, nil, pool)
	require.ErrorContains(t, svc.RunTask(ctx, worker.ID), "swarm worker limit reached")
	current, err := env.Tasks.GetByID(ctx, worker.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryCompleted, current.Category)
	require.Equal(t, models.StatusCompleted, current.Status)
	require.False(t, pool.pending[worker.ID])

	require.NoError(t, env.Tasks.UpdateStatus(ctx, busy.ID, models.StatusCompleted))
	require.NoError(t, svc.RunTask(ctx, worker.ID))
	current, err = env.Tasks.GetByID(ctx, worker.ID)
	require.NoError(t, err)
	require.True(t, current.ReservesWorkerSlot())
	require.True(t, pool.pending[worker.ID])
}

func TestDynamicSwarmRestart(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	lead := models.Task{ProjectID: "default", Title: "Lead", Prompt: "Lead", Status: models.StatusRunning, Category: models.CategoryActive, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	child := models.Task{ProjectID: lead.ProjectID, Title: "Build", Prompt: "Build", Status: models.StatusRunning, Category: models.CategoryActive, Priority: 2, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm, ParentTaskID: &lead.ID}
	require.NoError(t, env.Tasks.Create(ctx, &child))
	count, err := env.Tasks.ResetOrphanedRunning(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, count)
	parent, err := env.Tasks.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	require.False(t, parent.LegacySwarmParent())
	require.Equal(t, models.StatusPending, parent.Status)
	children, err := env.Tasks.ListSwarmChildrenForInspection(ctx, lead.ProjectID, lead.ID)
	require.NoError(t, err)
	require.Len(t, children, 1)
	require.True(t, children[0].SharedWorker())
	require.True(t, children[0].ReservesWorkerSlot())
}

func TestDynamicSwarmWaitCapacity(t *testing.T) {
	pool := newTestWorkerService(t)
	pool.numWorkers = 1
	ctx, cancel := context.WithTimeout(testOrgContext(t), 3*time.Second)
	defer cancel()
	require.NoError(t, pool.AcquireWorkerSlots(ctx, "default", ""))
	owned := true
	ctx = pool.WithWaitCapacity(ctx, "default", "", &owned)
	deadline := time.Now().Add(20 * time.Millisecond)
	require.NoError(t, whileWaiting(ctx, deadline, taskWakeups{}, func() (bool, error) {
		require.True(t, owned)
		require.Equal(t, 1, pool.TotalRunning())
		return !time.Now().Before(deadline), nil
	}))
	require.NoError(t, ctx.Err())
	require.NoError(t, waitForIdleWorkers(ctx, taskWakeups{}, func() (bool, error) { return pool.TotalRunning() == 0, nil }))
	require.True(t, owned)
	require.Equal(t, 1, pool.TotalRunning())
	cancel()
	require.ErrorIs(t, whileWaiting(ctx, time.Time{}, taskWakeups{}, func() (bool, error) { return false, nil }), context.Canceled)
	require.True(t, owned)
	require.Equal(t, 1, pool.TotalRunning())
	pool.ReleaseWorkerSlots("default", "")
}

// Promote the lead after edit_task reads it but before the edit is saved.
type promoteDuringEdit struct {
	persistence.TaskStore
	promote func()
}

func (s *promoteDuringEdit) GetByID(ctx context.Context, id string) (*models.Task, error) {
	task, err := s.TaskStore.GetByID(ctx, id)
	if s.promote != nil {
		s.promote()
		s.promote = nil
	}
	return task, err
}

func TestExecuteTaskEditsPreservesConcurrentSwarmPromotion(t *testing.T) {
	ctx := testOrgContext(t)
	repo := teststores.New(t).Tasks
	lead := models.Task{ProjectID: "default", Title: "Lead", Prompt: "delegate", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2}
	require.NoError(t, repo.Create(ctx, &lead))
	store := &promoteDuringEdit{TaskStore: repo, promote: func() {
		worker := models.Task{ProjectID: lead.ProjectID, Title: "Worker", Prompt: "implement", Category: models.CategoryActive, Status: models.StatusRunning, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
		require.NoError(t, repo.Create(ctx, &worker))
		require.NoError(t, repo.UpdateStatus(ctx, worker.ID, models.StatusFailed))
		require.NoError(t, repo.UpdateDetailProperty(ctx, lead.ID, "tag", "feature"))
	}}
	summary := ExecuteTaskEdits(ctx, []TaskEditRequest{{ID: lead.ID, Priority: 4, Prompt: "Updated"}}, lead.ProjectID, NewTaskService(store, nil, nil), nil, "")
	require.Contains(t, summary, "[TASK_EDITED:"+lead.ID+"]")
	saved, err := repo.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	require.Equal(t, 4, saved.Priority)
	require.Equal(t, "Updated", saved.Prompt)
	require.Equal(t, models.SwarmRoleParent, saved.SwarmRole)
	require.Equal(t, models.DynamicSwarm, saved.SwarmStatus)
	require.True(t, saved.HoldSharedGit())
	require.Equal(t, models.TaskTag("feature"), saved.Tag)
}

func TestDynamicSwarmScheduledRerunLimit(t *testing.T) {
	env := teststores.New(t)
	ctx := testOrgContext(t)
	require.NoError(t, env.Settings.Set(ctx, "swarm_max_workers", "1"))
	lead := models.Task{ProjectID: "default", Title: "Lead", Status: models.StatusRunning, Category: models.CategoryActive}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	worker := models.Task{ProjectID: lead.ProjectID, Title: "Scheduled", Status: models.StatusCompleted, Category: models.CategoryCompleted, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &worker))
	busy := models.Task{ProjectID: lead.ProjectID, Title: "Busy", Status: models.StatusRunning, Category: models.CategoryActive, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &busy))
	now := time.Now().UTC().Truncate(time.Second)
	schedule := &models.Schedule{TaskID: worker.ID, RunAt: now, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true}
	require.NoError(t, env.Schedules.Create(ctx, schedule))
	ok, err := env.Tasks.AdmitScheduledCalendarOccurrence(ctx, *schedule, now, nil)
	require.NoError(t, err)
	require.True(t, ok)
	queued, err := env.Schedules.ListCalendarAdmissions(ctx)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	id := queued[0].ExecutionID
	_, started, err := env.Tasks.ClaimReservedTaskForDispatch(ctx, worker.ID, id)
	require.NoError(t, err)
	require.False(t, started)

	require.NoError(t, env.Tasks.UpdateStatus(ctx, busy.ID, models.StatusCompleted))
	queued, err = env.Schedules.ListCalendarAdmissions(ctx)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	require.Equal(t, id, queued[0].ExecutionID)
	require.Equal(t, models.StatusPending, queued[0].Task.Status)
	claim, started, err := env.Tasks.ClaimReservedTaskForDispatch(ctx, worker.ID, id)
	require.NoError(t, err)
	require.True(t, started)
	require.Equal(t, models.StatusRunning, claim.Task.Status)
}

func TestDynamicSwarmScheduleCancelledLead(t *testing.T) {
	for _, when := range []string{"before occurrence", "before dispatch"} {
		t.Run(when, func(t *testing.T) {
			env := teststores.New(t)
			ctx := testOrgContext(t)
			lead := models.Task{ProjectID: "default", Title: "Lead", Status: models.StatusRunning, Category: models.CategoryActive}
			require.NoError(t, env.Tasks.Create(ctx, &lead))
			worker := models.Task{ProjectID: lead.ProjectID, Title: "Scheduled", Status: models.StatusCompleted, Category: models.CategoryCompleted, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
			require.NoError(t, env.Tasks.Create(ctx, &worker))
			now := time.Now().UTC().Truncate(time.Second)
			schedule := &models.Schedule{TaskID: worker.ID, RunAt: now, RepeatType: models.RepeatHours, RepeatInterval: 1, Enabled: true}
			require.NoError(t, env.Schedules.Create(ctx, schedule))
			if when == "before occurrence" {
				require.NoError(t, env.Tasks.UpdateStatus(ctx, lead.ID, models.StatusCancelled))
			}
			admitted, err := env.Tasks.AdmitScheduledCalendarOccurrence(ctx, *schedule, now, schedule.ComputeNextRun(now))
			require.NoError(t, err)
			require.Equal(t, when == "before dispatch", admitted)
			if admitted {
				queued, err := env.Schedules.ListCalendarAdmissions(ctx)
				require.NoError(t, err)
				require.Len(t, queued, 1)
				require.NoError(t, env.Tasks.UpdateStatus(ctx, lead.ID, models.StatusCancelled))
				_, started, err := env.Tasks.ClaimReservedTaskForDispatch(ctx, worker.ID, queued[0].ExecutionID)
				require.NoError(t, err)
				require.False(t, started)
			}
			queued, err := env.Schedules.ListCalendarAdmissions(ctx)
			require.NoError(t, err)
			require.Empty(t, queued)
			due, err := env.Schedules.ListDue(ctx, now.Add(time.Minute))
			require.NoError(t, err)
			require.Empty(t, due)
			due, err = env.Schedules.ListDue(ctx, now.Add(time.Hour))
			require.NoError(t, err)
			require.Len(t, due, 1)
			runs, err := env.Executions.ListByTask(ctx, worker.ID)
			require.NoError(t, err)
			if admitted {
				require.Len(t, runs, 1)
				require.Equal(t, models.ExecCancelled, runs[0].Status)
			} else {
				require.Empty(t, runs)
			}
		})
	}
}
