package service

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestDynamicSwarmSharedFinalization(t *testing.T) {
	for _, tc := range []struct{ action, trigger string }{{models.GitOff, models.GitCompletion}, {models.GitMerge, models.GitCompletion}, {models.GitMerge, models.GitGoal}} {
		t.Run(tc.action+"/"+tc.trigger, func(t *testing.T) { testSharedFinalization(t, tc.action, tc.trigger) })
	}
}

func testSharedFinalization(t *testing.T, action, trigger string) {
	ctx := t.Context()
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
	unlock, err := svc.LockSharedFinalization(ctx, lead)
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

func TestTaskMailboxWakeAndConsume(t *testing.T) {
	ctx := t.Context()
	bus := events.NewBroadcaster()
	env := teststores.New(t, teststores.WithBroadcaster(bus))
	s := &LLMService{taskRepo: env.Tasks}
	lead := models.Task{ProjectID: "default", Title: "Lead", Prompt: "lead", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2}
	require.NoError(t, env.Tasks.Create(ctx, &lead))
	worker := models.Task{ProjectID: lead.ProjectID, Title: "Worker", Prompt: "work", Category: models.CategoryActive, Priority: 2, Status: models.StatusRunning, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	require.NoError(t, env.Tasks.Create(ctx, &worker))
	call, _, err := s.WithTaskMailbox(ctx, lead.ID, "prompt")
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
	read := llmcontracts.SteeringCallbackFromContext(call)
	text, err := read(ctx)
	require.NoError(t, err)
	require.Contains(t, text, "endpoint ready")
	text, err = read(ctx)
	require.NoError(t, err)
	require.Empty(t, text)
	require.NoError(t, env.Tasks.UpdateStatus(ctx, worker.ID, models.StatusFailed))
	text, err = read(ctx)
	require.NoError(t, err)
	require.Contains(t, text, `"event":"failed"`)
	require.Contains(t, text, worker.ID)
}
