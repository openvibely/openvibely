package service

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmstream "github.com/openvibely/openvibely/internal/llm/stream"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestDynamicSwarmCleanupWaitsForWorkerFollowup(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	project := models.Project{Name: "shared", RepoPath: createTestGitRepo(t)}
	require.NoError(t, env.Projects.Create(ctx, &project))
	ws := NewWorktreeService(env.Tasks, env.Projects, env.Settings)
	lead := models.Task{ProjectID: project.ID, Title: "Lead", Prompt: "delegate", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	dir, _, err := ws.SetupWorktree(ctx, &lead, project.RepoPath)
	require.NoError(t, err)
	worker := models.Task{ProjectID: project.ID, Title: "Worker", Prompt: "check", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &worker))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusCompleted))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, lead.ID, models.StatusCompleted))

	// The clean branch is already at the target tip. Only the active worker prevents cleanup.
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusRunning))
	require.NoError(t, ws.CleanupMergedWorktrees(ctx))
	require.DirExists(t, dir)

	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusCompleted))
	require.NoError(t, ws.CleanupMergedWorktrees(ctx))
	require.NoDirExists(t, dir)

	// Cleanup of an unchanged branch does not mark the lead as merged.
	cleaned, err := env.Tasks.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	require.Empty(t, cleaned.WorktreePath)
	require.NotEqual(t, models.MergeStatusMerged, cleaned.MergeStatus)
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusRunning))
	restored, _, _, err := ws.SetupFollowupWorktree(ctx, &worker, project.RepoPath)
	require.NoError(t, err)
	require.DirExists(t, restored)
	current, err := env.Tasks.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	require.Equal(t, current.WorktreePath, restored)
	require.NotEqual(t, project.RepoPath, restored)
}

func TestDynamicSwarmCleanupRestoresChainedLeadFromCurrentTarget(t *testing.T) {
	t.Run("worker", func(t *testing.T) { testChainedLeadRestoration(t, false) })
	t.Run("direct lead", func(t *testing.T) { testChainedLeadRestoration(t, true) })
}

func testChainedLeadRestoration(t *testing.T, direct bool) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	repo := createTestGitRepo(t)
	project := models.Project{Name: "shared", RepoPath: repo}
	require.NoError(t, env.Projects.Create(ctx, &project))
	ws := NewWorktreeService(env.Tasks, env.Projects, env.Settings)
	runGitTest(t, repo, "checkout", "-b", "develop")
	parent := models.Task{ProjectID: project.ID, Title: "Plan", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	require.NoError(t, env.Tasks.Create(ctx, &parent))
	lead := models.Task{ProjectID: project.ID, Title: "Implement", Category: models.CategoryActive, Status: models.StatusRunning,
		ParentTaskID: &parent.ID, BaseCommitSHA: gitRevParseTest(t, repo, "HEAD"), BaseBranch: "main", MergeTargetBranch: "develop"}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	dir, branch, err := ws.SetupWorktree(ctx, &lead, repo)
	require.NoError(t, err)
	worker := models.Task{ProjectID: project.ID, Title: "Worker", Category: models.CategoryActive, Status: models.StatusRunning,
		ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &worker))
	runGitTest(t, dir, "commit", "--allow-empty", "-m", "implementation")
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusCompleted))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, lead.ID, models.StatusCompleted))
	runGitTest(t, repo, "merge", "--ff-only", branch)
	require.NoError(t, ws.CleanupMergedWorktrees(ctx))
	require.NoDirExists(t, dir)
	runGitTest(t, repo, "commit", "--allow-empty", "-m", "later target changes")
	tip := gitRevParseTest(t, repo, "develop")

	recipient := &worker
	if direct {
		// Direct follow-up admission queues the task before resolving its checkout.
		require.NoError(t, env.Tasks.UpdateStatus(ctx, lead.ID, models.StatusQueued))
		recipient, err = env.Tasks.GetByID(ctx, lead.ID)
		require.NoError(t, err)
	} else {
		require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusRunning))
	}
	restored, _, _, err := ws.SetupFollowupWorktree(ctx, recipient, repo)
	require.NoError(t, err)
	require.Equal(t, tip, gitRevParseTest(t, restored, "HEAD"))
	require.NotEqual(t, "develop", GetCurrentBranch(restored))
	require.Equal(t, tip, gitRevParseTest(t, repo, "develop"))
}

type stopOnWorkerCheck struct {
	persistence.TaskStore
	stop func()
}

func (r stopOnWorkerCheck) ListSwarmChildrenForInspection(ctx context.Context, project, parent string) ([]models.Task, error) {
	children, err := r.TaskStore.ListSwarmChildrenForInspection(ctx, project, parent)
	if err == nil && len(children) > 0 {
		r.stop()
	}
	return children, err
}

func TestDynamicSwarmStopDuringFinalizationWait(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	lead := models.Task{ProjectID: "default", Title: "Lead", Prompt: "delegate", Category: models.CategoryActive, Status: models.StatusPending, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	pool := newTestWorkerService(t)
	pool.cancelFuncs[lead.ID] = cancel
	swarm := NewSwarmService(nil, env.Tasks, env.Executions, pool)
	// Stop after the finalization check sees a running worker, without relying on timing.
	repo := stopOnWorkerCheck{env.Tasks, sync.OnceFunc(func() {
		require.NoError(t, swarm.CancelSwarm(ctx, lead.ID))
	})}
	svc := NewLLMService(env.LLMConfigs, env.Executions, repo, env.Projects, env.Schedules, env.Attachments)
	svc.alertSvc = NewAlertService(env.Alerts, nil)
	agent := ensureDefaultAgent(t, env.LLMConfigs)
	agent.Provider = "stop-wait-test"
	svc.routing = nil
	svc.providerAdapters = map[models.LLMProvider]ProviderAdapter{agent.Provider: providerAdapterFunc(func(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
		worker := models.Task{ProjectID: lead.ProjectID, Title: "Worker", Prompt: "check", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
		require.NoError(t, env.Tasks.Create(ctx, &worker))
		return llmcontracts.AgentResult{Output: "done"}, nil
	})}
	run, err := svc.ExecuteTaskWithAgent(runCtx, lead, *agent)
	require.NotNil(t, run)
	require.Equal(t, models.ExecCancelled, run.Status)
	require.ErrorContains(t, err, "task cancelled")
	saved, err := env.Executions.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.Equal(t, models.ExecCancelled, saved.Status)
	task, err := env.Tasks.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCancelled, task.Status)
	require.Equal(t, models.CategoryBacklog, task.Category)
	alerts, err := env.Alerts.ListByProject(ctx, lead.ProjectID, 10)
	require.NoError(t, err)
	require.Empty(t, alerts)
}

func TestDynamicSwarmSharedFinalization(t *testing.T) {
	for _, tc := range []struct{ action, trigger string }{{models.GitOff, models.GitCompletion}, {models.GitMerge, models.GitCompletion}, {models.GitMerge, models.GitGoal}} {
		t.Run(tc.action+"/"+tc.trigger, func(t *testing.T) { testSharedFinalization(t, tc.action, tc.trigger) })
	}
}

func testSharedFinalization(t *testing.T, action, trigger string) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	p := models.Project{Name: "shared", RepoPath: createTestGitRepo(t)}
	require.NoError(t, env.Projects.Create(ctx, &p))
	lead := models.Task{ProjectID: p.ID, GitAutoAction: action, GitAutoTrigger: trigger, MergeTargetBranch: "main", Title: "Lead", Prompt: "lead", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	ws := NewWorktreeService(env.Tasks, env.Projects, env.Settings)
	goals := NewTaskGoalService(env.TaskGoals, env.Tasks, nil)
	ws.SetTaskGoalService(goals)
	goals.SetGoalAchievedHandler(ws.AutoMergeOnGoalAchieved)
	var goalID string
	if trigger == models.GitGoal {
		goal, err := goals.SetGoal(ctx, lead.ID, "Validate", GoalOptions{})
		require.NoError(t, err)
		goalID = goal.GoalID
	}
	dir, _, err := ws.SetupWorktree(ctx, &lead, p.RepoPath)
	require.NoError(t, err)
	run := models.Execution{TaskID: lead.ID, Status: models.ExecRunning}
	require.NoError(t, env.Executions.Create(ctx, &run))
	workers := make([]models.Task, 2)
	for i := range workers {
		workers[i] = models.Task{ProjectID: p.ID, Title: fmt.Sprint(i), Prompt: "original", Category: models.CategoryActive, Priority: 2, Status: models.StatusRunning, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
		require.NoError(t, env.Tasks.Create(ctx, &workers[i]))
		require.NoError(t, env.Tasks.UpdateStatus(ctx, workers[i].ID, models.StatusCompleted))
	}
	svc := &LLMService{taskRepo: env.Tasks}
	unlock, err := svc.LockSharedFinalization(ctx, &lead)
	require.NoError(t, err)
	release := sync.OnceFunc(unlock)
	defer release()
	admitted := make(chan error, 1)
	next := models.Execution{TaskID: workers[0].ID, IsFollowup: true, Status: models.ExecRunning, PromptSent: "second assignment"}
	go func() { admitted <- env.Executions.Create(ctx, &next) }()
	select {
	case err := <-admitted:
		t.Fatalf("admitted during finalization: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	require.NoError(t, env.Executions.Complete(ctx, run.ID, models.ExecCompleted, "done", "", 0, 0))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, lead.ID, models.StatusCompleted))
	release()
	require.NoError(t, <-admitted)
	updated, err := env.Tasks.GetTaskForSwarmInspection(ctx, p.ID, workers[0].ID, "")
	require.NoError(t, err)
	require.Equal(t, "second assignment", updated.Prompt)
	swarm := NewSwarmService(nil, env.Tasks, env.Executions, nil)
	swarm.SetGitService(ws)
	require.NoError(t, env.Tasks.UpdateStatus(ctx, workers[0].ID, models.StatusRunning))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "late.txt"), []byte("late changes\n"), 0644))
	before := gitRevParseTest(t, dir, "HEAD")
	require.NoError(t, swarm.OnChildCompleted(ctx, workers[1].ID))
	require.Equal(t, before, gitRevParseTest(t, dir, "HEAD"))
	require.NoError(t, env.Executions.Complete(ctx, next.ID, models.ExecCompleted, "done", "", 0, 0))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, workers[0].ID, models.StatusCompleted))
	done := make(chan error, 2)
	for _, w := range workers {
		go func() { done <- swarm.OnChildCompleted(ctx, w.ID) }()
	}
	for range workers {
		require.NoError(t, <-done)
	}
	if trigger == models.GitGoal {
		require.Equal(t, before, gitRevParseTest(t, p.RepoPath, "HEAD"))
		_, err = goals.MarkAchieved(ctx, lead.ID, goalID, "checked")
		require.NoError(t, err)
	}
	if action == models.GitMerge {
		current, err := env.Tasks.GetByID(ctx, lead.ID)
		require.NoError(t, err)
		require.Equal(t, models.StatusCompleted, current.Status)
		require.Equal(t, models.MergeStatusMerged, current.MergeStatus)
		require.Equal(t, "late changes", runGitTest(t, p.RepoPath, "show", "HEAD:late.txt"))
		restored, err := ws.SharedDirectory(ctx, &workers[0])
		require.NoError(t, err)
		require.Equal(t, "late changes", runGitTest(t, restored, "show", "HEAD:late.txt"))
	} else {
		require.Equal(t, "1", runGitTest(t, dir, "rev-list", "--count", before+"..HEAD"))
		require.Empty(t, runGitTest(t, dir, "status", "--porcelain"))
	}
	saved, err := env.Executions.GetByID(ctx, run.ID)
	require.NoError(t, err)
	require.Contains(t, saved.DiffOutput, "late.txt")
}

func TestWaitForDeletedWorker(t *testing.T) {
	ctx := testOrgContext(t)
	bus := events.NewBroadcaster()
	env := teststores.New(t, teststores.WithBroadcaster(bus))
	s := &LLMService{taskRepo: env.Tasks}
	lead := models.Task{ProjectID: "default", Title: "Lead", Category: models.CategoryActive, Status: models.StatusRunning}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	worker := models.Task{ProjectID: lead.ProjectID, Title: "Worker", Category: models.CategoryActive, Status: models.StatusRunning, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &worker))
	input := json.RawMessage(fmt.Sprintf(`{"task_id":%q,"timeout_ms":3000}`, worker.ID))
	result := make(chan string, 1)
	go func() {
		out, err := s.waitForTask(ctx, lead, input, &sync.Map{}, "")
		if err != nil {
			out = err.Error()
		}
		result <- out
	}()
	require.Eventually(t, func() bool { return bus.SubscriberCount() > 0 }, time.Second, time.Millisecond)
	_, deleted, err := env.Tasks.DeleteWithCleanupManifest(ctx, worker.ID, nil)
	require.NoError(t, err)
	require.True(t, deleted)
	// Deletion can land between the live status lookup and the mailbox check.
	// In that case the existing wait returns the cancellation event directly.
	want := fmt.Sprintf(`{"event":"status","task_id":%q,"status":"cancelled"}`, worker.ID)
	out := <-result
	var notice persistence.TaskMail
	require.NoError(t, json.Unmarshal([]byte(out), &notice))
	if notice.Kind == "cancelled" {
		require.Equal(t, worker.ID, notice.Sender)
	} else {
		require.JSONEq(t, want, out)
	}
	out, err = s.waitForTask(ctx, lead, input, &sync.Map{}, "")
	require.NoError(t, err)
	require.JSONEq(t, want, out)
	call, err := s.WithTaskMailbox(ctx, lead.ID)
	require.NoError(t, err)
	batch := llmcontracts.MailboxFromContext(call).Initial
	require.Len(t, batch, 1)
	require.Contains(t, batch[0].Text, `"event":"cancelled"`)
	require.NoError(t, AcknowledgeTaskMail(call))
	_, err = s.waitForTask(ctx, lead, input, &sync.Map{}, "")
	require.ErrorContains(t, err, "unknown task in current project")
}

func TestTaskMailboxWakeAndConsume(t *testing.T) {
	ctx := testOrgContext(t)
	bus := events.NewBroadcaster()
	env := teststores.New(t, teststores.WithBroadcaster(bus))
	s := &LLMService{taskRepo: env.Tasks}
	lead := models.Task{ProjectID: "default", Title: "Lead", Prompt: "lead", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	worker := models.Task{ProjectID: lead.ProjectID, Title: "Worker", Prompt: "work", Category: models.CategoryActive, Priority: 2, Status: models.StatusRunning, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &worker))
	call, err := s.WithTaskMailbox(ctx, lead.ID)
	require.NoError(t, err)
	result := make(chan string, 1)
	go func() {
		out, err := s.waitForTask(ctx, lead, json.RawMessage(fmt.Sprintf(`{"task_id":%q,"timeout_ms":3000}`, worker.ID)), &sync.Map{}, "")
		if err != nil {
			out = err.Error()
		}
		result <- out
	}()
	require.Eventually(t, func() bool { return bus.SubscriberCount() > 0 }, time.Second, time.Millisecond)
	_, err = PostTaskMessage(ctx, env.Tasks, lead.ProjectID, lead.ID, worker.ID, "endpoint ready")
	require.NoError(t, err)
	out := <-result
	require.Contains(t, out, `"event":"message"`)
	require.NotContains(t, out, "endpoint ready")
	read := llmcontracts.MailboxFromContext(call).Next
	text, err := read(ctx)
	require.NoError(t, err)
	require.Len(t, text, 1)
	require.Contains(t, text[0].Text, "endpoint ready")
	text, err = read(ctx)
	require.NoError(t, err)
	require.Empty(t, text)
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusFailed))
	text, err = read(ctx)
	require.NoError(t, err)
	require.Len(t, text, 1)
	require.Contains(t, text[0].Text, `"event":"failed"`)
	require.Equal(t, worker.ID, text[0].Author)
}

func TestDynamicSwarmMixedOutcomes(t *testing.T) {
	for _, bad := range []models.TaskStatus{models.StatusFailed, models.StatusCancelled} {
		for _, first := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s-first=%t", bad, first), func(t *testing.T) {
				ctx := testOrgContext(t)
				env := teststores.New(t)
				project := models.Project{Name: "mixed", RepoPath: createTestGitRepo(t)}
				require.NoError(t, env.Projects.Create(ctx, &project))
				lead := models.Task{ProjectID: project.ID, Title: "Lead", Prompt: "test", Status: models.StatusRunning, Priority: 2, Category: models.CategoryActive, GitAutoAction: models.GitMerge, MergeTargetBranch: "main"}
				require.NoError(t, env.Tasks.Create(ctx, &lead))
				ws := NewWorktreeService(env.Tasks, env.Projects, env.Settings)
				swarm := NewSwarmService(nil, env.Tasks, env.Executions, nil)
				swarm.SetGitService(ws)
				dir, _, err := ws.SetupWorktree(ctx, &lead, project.RepoPath)
				require.NoError(t, err)
				run := models.Execution{TaskID: lead.ID, Status: models.ExecRunning}
				require.NoError(t, env.Executions.Create(ctx, &run))
				var workers [2]models.Task
				for i := range workers {
					w := &workers[i]
					*w = models.Task{ProjectID: project.ID, Title: fmt.Sprint(i), Prompt: "work", Status: models.StatusRunning, Priority: 2, Category: models.CategoryActive, SwarmRole: models.SwarmRoleWorker, ParentTaskID: &lead.ID, SwarmStatus: models.DynamicSwarm}
					require.NoError(t, env.Tasks.Create(ctx, w))
					require.NoError(t, env.Tasks.UpdateStatus(ctx, w.ID, models.StatusCompleted))
				}
				require.NoError(t, env.Executions.Complete(ctx, run.ID, models.ExecCompleted, "done", "", 0, 0))
				require.NoError(t, env.Tasks.UpdateStatus(ctx, lead.ID, models.StatusCompleted))
				for _, w := range workers {
					require.NoError(t, env.Tasks.UpdateStatus(ctx, w.ID, models.StatusRunning))
				}
				before := gitRevParseTest(t, dir, "HEAD")
				file := filepath.Join(dir, "unfinished.txt")
				require.NoError(t, os.WriteFile(file, []byte("unfinished\n"), 0644))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "successful.txt"), []byte("ready\n"), 0644))
				finish := func(index int, status models.TaskStatus) {
					require.NoError(t, env.Tasks.UpdateStatus(ctx, workers[index].ID, status))
					require.NoError(t, swarm.OnChildCompleted(ctx, workers[index].ID))
				}
				if first {
					finish(0, bad)
					finish(1, models.StatusCompleted)
				} else {
					finish(1, models.StatusCompleted)
					finish(0, bad)
				}
				require.Equal(t, before, gitRevParseTest(t, dir, "HEAD"))
				require.Equal(t, before, gitRevParseTest(t, project.RepoPath, "HEAD"))
				saved, err := env.Executions.GetByID(ctx, run.ID)
				require.NoError(t, err)
				require.Contains(t, saved.DiffOutput, "unfinished.txt")
				require.Contains(t, saved.DiffOutput, "successful.txt")
				require.NoError(t, env.Tasks.UpdateStatus(ctx, workers[0].ID, models.StatusRunning))
				require.NoError(t, os.WriteFile(file, []byte("repaired\n"), 0644))
				finish(0, models.StatusCompleted)
				require.Equal(t, "repaired", runGitTest(t, project.RepoPath, "show", "HEAD:unfinished.txt"))
				require.Equal(t, "ready", runGitTest(t, project.RepoPath, "show", "HEAD:successful.txt"))
			})
		}
	}
}

func TestTaskMailboxProviderRetry(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	svc := NewLLMService(env.LLMConfigs, env.Executions, env.Tasks, env.Projects, env.Schedules, env.Attachments)
	task := models.Task{ProjectID: "default", Title: "Mailbox", Prompt: "check", Status: models.StatusPending, Category: models.CategoryActive, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &task))
	post := func(text string) {
		_, err := PostTaskMessage(ctx, env.Tasks, task.ProjectID, task.ID, "", text)
		require.NoError(t, err)
	}
	agent := ensureDefaultAgent(t, env.LLMConfigs)
	agent.Provider = "mail-test"
	svc.routing = nil
	calls := 0
	svc.providerAdapters = map[models.LLMProvider]ProviderAdapter{agent.Provider: providerAdapterFunc(func(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
		calls++
		mailbox := llmcontracts.MailboxFromContext(req.Ctx)
		require.Len(t, mailbox.Initial, 1)
		require.Equal(t, "check", req.Message)
		switch calls {
		case 1:
			require.Contains(t, mailbox.Initial[0].Text, "first mail")
			return llmcontracts.AgentResult{}, fmt.Errorf("provider offline")
		case 2:
			require.Contains(t, mailbox.Initial[0].Text, "first mail")
			require.False(t, mailbox.Pending(req.Ctx))
			post("tool mail")
			require.True(t, mailbox.Pending(req.Ctx))
			require.True(t, mailbox.Pending(req.Ctx))
			batch, err := mailbox.Next(req.Ctx)
			require.NoError(t, err)
			require.Len(t, batch, 1)
			require.False(t, mailbox.Pending(req.Ctx))
			text := batch[0].Text
			require.Contains(t, text, "tool mail")
			require.NotContains(t, text, "first mail")
			return llmcontracts.AgentResult{}, fmt.Errorf("tool request failed")
		case 3:
			require.NotContains(t, mailbox.Initial[0].Text, "first mail")
			require.Contains(t, mailbox.Initial[0].Text, "tool mail")
			post("later mail")
		}
		return llmcontracts.AgentResult{Output: "done"}, nil
	})}
	post("first mail")
	for i := 0; i < 3; i++ {
		_, err := svc.ExecuteTaskWithAgent(ctx, task, *agent)
		if i < 2 {
			require.Error(t, err)
			require.NoError(t, env.Tasks.UpdateCategory(ctx, task.ID, models.CategoryActive))
			require.NoError(t, env.Tasks.UpdateStatus(ctx, task.ID, models.StatusPending))
		} else {
			require.NoError(t, err)
		}
	}
	require.Equal(t, 3, calls)
	cancelCtx, cancel := context.WithCancel(ctx)
	request, err := svc.WithTaskMailbox(cancelCtx, task.ID)
	require.NoError(t, err)
	cancel()
	require.ErrorIs(t, AcknowledgeTaskMail(request), context.Canceled)
	next, err := svc.WithTaskMailbox(ctx, task.ID)
	require.NoError(t, err)
	batch := llmcontracts.MailboxFromContext(next).Initial
	require.Len(t, batch, 1)
	prompt := batch[0].Text
	require.Contains(t, prompt, "later mail")
	require.NotContains(t, prompt, "tool mail")
}

func TestWorkerFinalAnswersReachIdleLead(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	lead := models.Task{ProjectID: "default", Title: "Lead", Prompt: "lead", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	worker := models.Task{ProjectID: lead.ProjectID, Title: "Worker", Prompt: "test", Category: models.CategoryActive, Priority: 2, Status: models.StatusRunning, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &worker))
	first := models.Execution{TaskID: worker.ID, Status: models.ExecRunning}
	require.NoError(t, env.Executions.Create(ctx, &first))
	transcript := "Checking now.\n[Thinking]\nprivate reasoning\n[/Thinking]\n[Tool shell done]\ntool output\n[/Tool]\nPassword reset failed."
	require.NoError(t, env.Executions.Complete(ctx, first.ID, models.ExecCompleted, transcript, "", 0, 0))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusCompleted))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, lead.ID, models.StatusCompleted))
	for _, output := range []string{"Reset fixed.", "Checking now.\n[Tool shell done]\ntool output\n[/Tool]"} {
		next := models.Execution{TaskID: worker.ID, Status: models.ExecRunning, IsFollowup: true, PromptSent: "retry"}
		require.NoError(t, env.Executions.Create(ctx, &next))
		require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusRunning))
		if output == "Reset fixed." {
			writer := llmstream.NewStructuredWriterWithPublisher(next.ID, worker.ID, env.Executions, ctx, time.Hour, nil)
			llmstream.WriteEvent(writer, llmstream.Event{Type: llmstream.EventTextDelta, Text: "Reset still broken."}, false)
			writer.ResponseBoundary()
			llmstream.WriteEvent(writer, llmstream.Event{Type: llmstream.EventTextDelta, Text: output}, false)
			transcript, err := writer.Result()
			writer.Stop()
			require.NoError(t, err)
			require.Equal(t, "Reset still broken.\n\nReset fixed.", transcript)
			output = transcript
		}
		_, err := env.Tasks.CompleteExecutionSuccess(ctx, next.ID, output, 0, 0)
		require.NoError(t, err)
	}
	box := persistence.MailboxFor(env.Tasks)
	for _, bodies := range []bool{false, true} {
		mail, err := box.TaskMail(ctx, lead.ID, 0, bodies)
		require.NoError(t, err)
		require.Len(t, mail, 3)
		if bodies {
			require.Equal(t, "Password reset failed.", mail[0].Body)
			require.Equal(t, "Reset fixed.", mail[1].Body)
		} else {
			require.Empty(t, mail[0].Body)
			require.Empty(t, mail[1].Body)
		}
		require.Empty(t, mail[2].Body)
	}
	current, err := env.Tasks.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusCompleted, current.Status)
	svc := &LLMService{taskRepo: env.Tasks}
	opening, err := svc.WithTaskMailbox(ctx, lead.ID)
	require.NoError(t, err)
	batch := llmcontracts.MailboxFromContext(opening).Initial
	require.Len(t, batch, 3)
	require.NotContains(t, batch[2].Text, `"message":`)
	require.Contains(t, batch[0].Text, `"message":"Password reset failed."`)
	require.Contains(t, batch[1].Text, `"message":"Reset fixed."`)
	for _, hidden := range []string{"Checking now", "private reasoning", "tool output"} {
		for _, m := range batch {
			require.NotContains(t, m.Text, hidden)
		}
	}
	// Without a provider response the same batch is available for retry.
	retry, err := svc.WithTaskMailbox(ctx, lead.ID)
	require.NoError(t, err)
	require.Equal(t, batch, llmcontracts.MailboxFromContext(retry).Initial)

	// Deleting the worker during delivery must preserve the remaining reports
	// with their original IDs, without reviving an acknowledged report.
	mail, err := box.TaskMail(ctx, lead.ID, 0, true)
	require.NoError(t, err)
	require.Len(t, mail, 3)
	require.NoError(t, box.AcknowledgeTaskMail(ctx, lead.ID, mail[0].ID))
	_, deleted, err := env.Tasks.DeleteWithCleanupManifest(ctx, worker.ID, nil)
	require.NoError(t, err)
	require.True(t, deleted)
	remaining, err := box.TaskMail(ctx, lead.ID, 0, true)
	require.NoError(t, err)
	require.Equal(t, mail[1:], remaining)
	out, err := svc.waitForTask(ctx, lead, json.RawMessage(fmt.Sprintf(`{"task_id":%q}`, worker.ID)), &sync.Map{}, "")
	require.NoError(t, err)
	require.JSONEq(t, fmt.Sprintf(`{"event":"status","task_id":%q,"status":"completed"}`, worker.ID), out)
	require.NoError(t, AcknowledgeTaskMail(retry))
	empty, err := svc.WithTaskMailbox(ctx, lead.ID)
	require.NoError(t, err)
	require.Empty(t, llmcontracts.MailboxFromContext(empty).Initial)
}

func TestDynamicSwarmManualMergeWaitsForWorkerFollowup(t *testing.T) {
	ctx := testOrgContext(t)
	env := teststores.New(t)
	project := models.Project{Name: "shared", RepoPath: createTestGitRepo(t)}
	require.NoError(t, env.Projects.Create(ctx, &project))
	ws := NewWorktreeService(env.Tasks, env.Projects, env.Settings)
	lead := models.Task{ProjectID: project.ID, Title: "Lead", Category: models.CategoryActive, Status: models.StatusRunning}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	dir, _, err := ws.SetupWorktree(ctx, &lead, project.RepoPath)
	require.NoError(t, err)
	worker := models.Task{ProjectID: project.ID, Title: "Worker", Category: models.CategoryActive, Status: models.StatusRunning, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &worker))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusCompleted))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, lead.ID, models.StatusCompleted))
	current, err := env.Tasks.GetByID(ctx, lead.ID)
	require.NoError(t, err)
	file := filepath.Join(dir, "followup.txt")
	require.NoError(t, os.WriteFile(file, []byte("unfinished"), 0644))
	before := gitRevParseTest(t, dir, "HEAD")
	for _, status := range []models.TaskStatus{models.StatusPending, models.StatusQueued, models.StatusRunning} {
		require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, status))
		for _, mode := range []string{"merge", "squash", "ff"} {
			_, err := ws.MergeBranch(ctx, current, project.RepoPath, mode)
			require.ErrorIs(t, err, ErrMergeEligibilityChanged, "%s during %s", mode, status)
			require.ErrorContains(t, err, "Wait for swarm workers to finish before merging")
		}
	}
	require.Equal(t, before, gitRevParseTest(t, dir, "HEAD"))
	require.Equal(t, before, gitRevParseTest(t, project.RepoPath, "HEAD"))
	require.Equal(t, "?? followup.txt", runGitTest(t, dir, "status", "--porcelain"))
	require.NoError(t, os.WriteFile(file, []byte("done"), 0644))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusCompleted))
	result, err := ws.MergeBranch(ctx, current, project.RepoPath, "merge")
	require.NoError(t, err)
	require.True(t, result.Success)
	require.Equal(t, "done", runGitTest(t, project.RepoPath, "show", "HEAD:followup.txt"))
}
