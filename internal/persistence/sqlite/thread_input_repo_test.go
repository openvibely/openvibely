package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestThreadInputRepo_QueuedFIFOAndApply(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}

	first := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "first", ScheduleTimezone: "America/New_York", Source: models.TaskOriginSystemAgent, OriginAgent: models.AgentSystemKindGoal}
	second := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "second"}
	if err := repo.CreateQueued(ctx, first); err != nil {
		t.Fatalf("CreateQueued first: %v", err)
	}
	if err := repo.CreateQueued(ctx, second); err != nil {
		t.Fatalf("CreateQueued second: %v", err)
	}

	next, err := repo.FindOldestQueuedForTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("FindOldestQueuedForTask: %v", err)
	}
	if next == nil || next.ID != first.ID {
		t.Fatalf("oldest queued = %#v, want first %s", next, first.ID)
	}
	if next.ScheduleTimezone != first.ScheduleTimezone {
		t.Fatalf("lost queued timezone: %q", next.ScheduleTimezone)
	}
	if next.Source != models.TaskOriginSystemAgent || next.OriginAgent != models.AgentSystemKindGoal {
		t.Fatalf("oldest queued lineage source=%q origin_agent=%q", next.Source, next.OriginAgent)
	}
	if err := repo.MarkApplied(ctx, first.ID, active.ID, active.ID); err != nil {
		t.Fatalf("MarkApplied: %v", err)
	}
	next, err = repo.FindOldestQueuedForTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("FindOldestQueuedForTask after apply: %v", err)
	}
	if next == nil || next.ID != second.ID {
		t.Fatalf("oldest queued after apply = %#v, want second %s", next, second.ID)
	}
}

func TestThreadInputRepo_BindPreExecutionQueuedTaskInputsOnlyBindsUnguardedPendingRows(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	initial := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "initial"}
	if err := execRepo.Create(ctx, initial); err != nil {
		t.Fatalf("create initial execution: %v", err)
	}
	previous := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: "previous"}
	if err := execRepo.Create(ctx, previous); err != nil {
		t.Fatalf("create previous execution: %v", err)
	}

	preExecution := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "queued before execution exists"}
	alreadyGuarded := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, RunExecutionID: previous.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "already guarded"}
	if err := repo.CreateQueued(ctx, preExecution); err != nil {
		t.Fatalf("CreateQueued preExecution: %v", err)
	}
	if err := repo.CreateQueued(ctx, alreadyGuarded); err != nil {
		t.Fatalf("CreateQueued alreadyGuarded: %v", err)
	}

	if err := repo.BindPreExecutionQueuedTaskInputs(ctx, task.ID, initial.ID); err != nil {
		t.Fatalf("BindPreExecutionQueuedTaskInputs: %v", err)
	}
	bound, err := repo.GetByID(ctx, preExecution.ID)
	if err != nil {
		t.Fatalf("GetByID preExecution: %v", err)
	}
	if bound.RunExecutionID != initial.ID {
		t.Fatalf("pre-execution input guard = %q, want %q", bound.RunExecutionID, initial.ID)
	}
	guarded, err := repo.GetByID(ctx, alreadyGuarded.ID)
	if err != nil {
		t.Fatalf("GetByID alreadyGuarded: %v", err)
	}
	if guarded.RunExecutionID != previous.ID {
		t.Fatalf("already guarded input was retargeted to %q, want %q", guarded.RunExecutionID, previous.ID)
	}
}

func TestThreadInputRepo_ClaimQueuedValidatesPendingSurface(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)

	chatInput := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "chat queued", ChatMode: models.ChatModePlan}
	if err := repo.CreateQueued(ctx, chatInput); err != nil {
		t.Fatalf("CreateQueued chat: %v", err)
	}
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: chatInput.Content, IsFollowup: true}
	if err := repo.ClaimQueuedForTaskExecution(ctx, chatInput.ID, exec); !errors.Is(err, persistence.ErrInputNotPending) {
		t.Fatalf("expected wrong-surface claim conflict, got %v", err)
	}
	if exec.ID != "" {
		if got, err := NewExecutionRepo(db).GetByID(ctx, exec.ID); err != nil || got != nil {
			t.Fatalf("claim rollback left execution got=%#v err=%v", got, err)
		}
	}

	taskInput := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "task queued"}
	if err := repo.CreateQueued(ctx, taskInput); err != nil {
		t.Fatalf("CreateQueued task: %v", err)
	}
	chatTask := &models.Task{ProjectID: project.ID, Title: "Queued Chat", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: taskInput.Content}
	chatExec := &models.Execution{AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: taskInput.Content}
	if err := repo.ClaimQueuedForChatExecution(ctx, taskInput.ID, chatTask, chatExec, nil, nil, nil); !errors.Is(err, persistence.ErrInputNotPending) {
		t.Fatalf("expected wrong-surface chat claim conflict, got %v", err)
	}
	if chatTask.ID != "" {
		if got, err := NewTaskRepo(db, nil).GetByID(ctx, chatTask.ID); err != nil || got != nil {
			t.Fatalf("claim rollback left chat task got=%#v err=%v", got, err)
		}
	}
}

func TestThreadInputRepo_ListRecoverableQueuedTaskIDsFindsPendingInputsBehindTerminalExecutions(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	completed := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: "original"}
	if err := execRepo.Create(ctx, completed); err != nil {
		t.Fatalf("create completed execution: %v", err)
	}
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, RunExecutionID: completed.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "queued after completed worker"}
	if err := repo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("CreateQueued: %v", err)
	}

	ids, err := repo.ListRecoverableQueuedTaskIDs(ctx, 10)
	if err != nil {
		t.Fatalf("ListRecoverableQueuedTaskIDs: %v", err)
	}
	if len(ids) != 1 || ids[0] != task.ID {
		t.Fatalf("recoverable task ids = %#v, want [%s]", ids, task.ID)
	}

	running := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "another active"}
	if err := execRepo.Create(ctx, running); err != nil {
		t.Fatalf("create running execution: %v", err)
	}
	ids, err = repo.ListRecoverableQueuedTaskIDs(ctx, 10)
	if err != nil {
		t.Fatalf("ListRecoverableQueuedTaskIDs with active execution: %v", err)
	}
	if len(ids) != 0 {
		t.Fatalf("recoverable task ids with active execution = %#v, want none", ids)
	}
}

func TestThreadInputRepo_ListRecoverableQueuedChatProjectIDs_KeysetPagesAndGuards(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	agent := createThreadInputLLMConfig(t, ctx, db)

	if _, err := db.ExecContext(ctx, `
		INSERT INTO projects (id, name, description, repo_path) VALUES
			('chat-recover-001', 'Chat Recover 001', '', ''),
			('chat-recover-002', 'Chat Recover 002', '', ''),
			('chat-recover-003', 'Chat Recover 003', '', ''),
			('chat-recover-004', 'Chat Recover 004', '', ''),
			('chat-recover-005', 'Chat Recover 005', '', ''),
			('chat-recover-006', 'Chat Recover 006', '', ''),
			('chat-recover-007', 'Chat Recover 007', '', '');
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt) VALUES
			('chat-recover-terminal-task', 'chat-recover-003', 'Terminal guard', 'active', 2, 'completed', 'p'),
			('chat-recover-active-chat-task', 'chat-recover-004', 'Active Chat', 'chat', 2, 'running', 'p'),
			('chat-recover-running-guard-task', 'chat-recover-005', 'Running guard', 'active', 2, 'running', 'p'),
			('chat-recover-cancelled-task', 'chat-recover-006', 'Cancelled guard', 'active', 2, 'cancelled', 'p');
		INSERT INTO executions (id, task_id, agent_config_id, status, prompt_sent) VALUES
			('chat-recover-completed-exec', 'chat-recover-terminal-task', ?, 'completed', 'done'),
			('chat-recover-active-chat-exec', 'chat-recover-active-chat-task', ?, 'running', 'active'),
			('chat-recover-running-guard-exec', 'chat-recover-running-guard-task', ?, 'running', 'active'),
			('chat-recover-cancelled-exec', 'chat-recover-cancelled-task', ?, 'cancelled', 'cancelled');
		INSERT INTO thread_inputs (id, scope, project_id, run_execution_id, agent_config_id, input_mode, input_status, content, queue_position, chat_mode) VALUES
			('chat-recover-history', 'chat', 'chat-recover-001', NULL, ?, 'queued', 'applied', 'old applied', 1, 'orchestrate'),
			('chat-recover-eligible-002-a', 'chat', 'chat-recover-002', NULL, ?, 'queued', 'pending', 'first pending', 1, 'orchestrate'),
			('chat-recover-eligible-002-b', 'chat', 'chat-recover-002', NULL, ?, 'queued', 'pending', 'second pending same project', 2, 'orchestrate'),
			('chat-recover-eligible-003', 'chat', 'chat-recover-003', 'chat-recover-completed-exec', ?, 'queued', 'pending', 'completed guard', 1, 'orchestrate'),
			('chat-recover-active-004', 'chat', 'chat-recover-004', NULL, ?, 'queued', 'pending', 'active chat should skip', 1, 'orchestrate'),
			('chat-recover-running-guard-005', 'chat', 'chat-recover-005', 'chat-recover-running-guard-exec', ?, 'queued', 'pending', 'running guard should skip', 1, 'orchestrate'),
			('chat-recover-cancelled-006', 'chat', 'chat-recover-006', 'chat-recover-cancelled-exec', ?, 'queued', 'pending', 'cancelled guard', 1, 'orchestrate'),
			('chat-recover-eligible-007', 'chat', 'chat-recover-007', NULL, ?, 'queued', 'pending', 'later pending', 1, 'orchestrate')`, agent.ID, agent.ID, agent.ID, agent.ID, agent.ID, agent.ID, agent.ID, agent.ID, agent.ID, agent.ID, agent.ID, agent.ID); err != nil {
		t.Fatalf("seed recoverable chat fixture: %v", err)
	}

	firstPage, err := repo.ListRecoverableQueuedChatProjectIDsAfter(ctx, "", 2)
	if err != nil {
		t.Fatalf("ListRecoverableQueuedChatProjectIDsAfter first page: %v", err)
	}
	wantFirst := []string{"chat-recover-002", "chat-recover-003"}
	if strings.Join(firstPage, ",") != strings.Join(wantFirst, ",") {
		t.Fatalf("first recovery page = %#v, want %#v", firstPage, wantFirst)
	}

	secondPage, err := repo.ListRecoverableQueuedChatProjectIDsAfter(ctx, firstPage[len(firstPage)-1], 2)
	if err != nil {
		t.Fatalf("ListRecoverableQueuedChatProjectIDsAfter second page: %v", err)
	}
	wantSecond := []string{"chat-recover-006", "chat-recover-007"}
	if strings.Join(secondPage, ",") != strings.Join(wantSecond, ",") {
		t.Fatalf("second recovery page = %#v, want %#v", secondPage, wantSecond)
	}

	thirdPage, err := repo.ListRecoverableQueuedChatProjectIDsAfter(ctx, secondPage[len(secondPage)-1], 2)
	if err != nil {
		t.Fatalf("ListRecoverableQueuedChatProjectIDsAfter third page: %v", err)
	}
	if len(thirdPage) != 0 {
		t.Fatalf("third recovery page = %#v, want none", thirdPage)
	}
}

func TestThreadInputRepo_ListRecoverableQueuedChatProjectIDsAfterQueryPlan(t *testing.T) {
	db := testutil.NewTestDB(t)
	plan := explainThreadInputQueryPlan(t, db, listRecoverableQueuedChatProjectIDsAfterSQL(persistence.WithServerMaintenance(t.Context())), "", 100)
	if !strings.Contains(plan, "SEARCH ti USING COVERING INDEX idx_thread_inputs_recover_chat_project") {
		t.Fatalf("recoverable chat project plan = %q, want recovery covering index", plan)
	}
	if !strings.Contains(plan, "scope=? AND input_status=? AND input_mode=? AND project_id>?") {
		t.Fatalf("recoverable chat project plan = %q, want keyset search by scope/status/mode/project", plan)
	}
	if strings.Contains(plan, "USING INDEX idx_thread_inputs_pending_chat (scope=? AND project_id>?") {
		t.Fatalf("recoverable chat project plan = %q, want no historical chat scan by project before pending filters", plan)
	}
}

func TestThreadInputRepo_ClaimQueuedForTaskExecutionRequiresNoActiveExecution(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := NewExecutionRepo(db).Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, RunExecutionID: active.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "queued"}
	if err := repo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("CreateQueued: %v", err)
	}
	promoted := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: queued.Content, IsFollowup: true}
	if err := repo.ClaimQueuedForTaskExecution(ctx, queued.ID, promoted); !errors.Is(err, persistence.ErrActiveTurnChanged) {
		t.Fatalf("expected active-turn conflict, got %v", err)
	}
	stored, err := repo.GetByID(ctx, queued.ID)
	if err != nil {
		t.Fatalf("GetByID queued: %v", err)
	}
	if stored.InputStatus != models.ThreadInputPending || stored.RunExecutionID != active.ID {
		t.Fatalf("queued input should remain pending behind active execution, got %#v", stored)
	}
	if promoted.ID != "" {
		if got, err := NewExecutionRepo(db).GetByID(ctx, promoted.ID); err != nil || got != nil {
			t.Fatalf("claim conflict left promoted execution got=%#v err=%v", got, err)
		}
	}
}

func TestThreadInputRepo_ClaimQueuedForTaskExecutionRejectsStaleModel(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	first := createThreadInputLLMConfig(t, ctx, db)
	second := &models.LLMConfig{Name: "Second queued model", Provider: models.ProviderTest, Model: "second-queued-model"}
	require.NoError(t, NewLLMConfigRepo(db).Create(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), second))
	taskRepo := NewTaskRepo(db, nil)
	require.NoError(t, taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted))
	require.NoError(t, taskRepo.UpdateAgentID(ctx, task.ID, first.ID))
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: first.ID, InputMode: models.ThreadInputModeQueued, Content: "follow up"}
	require.NoError(t, repo.CreateQueued(ctx, queued))

	// The selection changes after the promoter reads it, before its claim.
	require.NoError(t, taskRepo.UpdateAgentID(ctx, task.ID, second.ID))
	stale := &models.Execution{TaskID: task.ID, AgentConfigID: first.ID, IsFollowup: true}
	require.ErrorIs(t, repo.ClaimQueuedForTaskExecutionWithModel(ctx, queued.ID, stale, &first.ID, first), persistence.ErrTaskModelChanged)
	stored, err := repo.GetByID(ctx, queued.ID)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputPending, stored.InputStatus)
	require.Empty(t, stale.ID)

	current := &models.Execution{TaskID: task.ID, AgentConfigID: second.ID, IsFollowup: true}
	require.NoError(t, repo.ClaimQueuedForTaskExecutionWithModel(ctx, queued.ID, current, &second.ID, second))
	storedExec, err := NewExecutionRepo(db).GetByID(ctx, current.ID)
	require.NoError(t, err)
	require.Equal(t, second.ID, storedExec.AgentConfigID)
}

func TestThreadInputRepo_ClaimQueuedForTaskExecutionRetargetsRemainingQueuedGuards(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}
	if err := NewTaskRepo(db, nil).UpdateStatus(ctx, task.ID, models.StatusCompleted); err != nil {
		t.Fatalf("terminalize task before queued promotion: %v", err)
	}

	first := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, RunExecutionID: active.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "first"}
	second := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, RunExecutionID: active.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "second"}
	if err := repo.CreateQueued(ctx, first); err != nil {
		t.Fatalf("CreateQueued first: %v", err)
	}
	if err := repo.CreateQueued(ctx, second); err != nil {
		t.Fatalf("CreateQueued second: %v", err)
	}

	promoted := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: first.Content, IsFollowup: true}
	if err := repo.ClaimQueuedForTaskExecution(ctx, first.ID, promoted); err != nil {
		t.Fatalf("ClaimQueuedForTaskExecution: %v", err)
	}
	storedSecond, err := repo.GetByID(ctx, second.ID)
	if err != nil {
		t.Fatalf("GetByID second: %v", err)
	}
	if storedSecond == nil || storedSecond.RunExecutionID != promoted.ID {
		t.Fatalf("remaining queued task input guard = %#v, want promoted exec %s", storedSecond, promoted.ID)
	}
	// The composer must not offer the new guard until a worker is running.
	pending, err := repo.ListPendingForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, second.ID, pending[0].ID)
	require.Empty(t, pending[0].RunExecutionID)
	if _, err := repo.ConvertQueuedToSteering(ctx, second.ID, promoted.ID, promoted.ID); err == nil {
		t.Fatalf("remaining queued task input should not steer before promoted execution is running")
	}
	if err := execRepo.MarkRunning(ctx, promoted.ID); err != nil {
		t.Fatalf("mark promoted execution running: %v", err)
	}
	pending, err = repo.ListPendingForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, promoted.ID, pending[0].RunExecutionID)
	if _, err := repo.ConvertQueuedToSteering(ctx, second.ID, promoted.ID, promoted.ID); err != nil {
		t.Fatalf("remaining queued task input should steer against promoted turn: %v", err)
	}
}

func TestThreadInputRepo_ClaimQueuedForChatExecutionRetargetsRemainingQueuedGuards(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	activeTask := &models.Task{ProjectID: project.ID, Title: "Active Chat", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: "active"}
	if err := NewTaskRepo(db, nil).Create(ctx, activeTask); err != nil {
		t.Fatalf("create active chat task: %v", err)
	}
	active := &models.Execution{TaskID: activeTask.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}

	first := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, RunExecutionID: active.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "first", ChatMode: models.ChatModeOrchestrate}
	second := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, RunExecutionID: active.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "second", ChatMode: models.ChatModeOrchestrate}
	if err := repo.CreateQueued(ctx, first); err != nil {
		t.Fatalf("CreateQueued first: %v", err)
	}
	if err := repo.CreateQueued(ctx, second); err != nil {
		t.Fatalf("CreateQueued second: %v", err)
	}

	chatTask := &models.Task{ProjectID: project.ID, Title: "Queued Chat", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: first.Content}
	promoted := &models.Execution{AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: first.Content}
	if err := repo.ClaimQueuedForChatExecution(ctx, first.ID, chatTask, promoted, nil, nil, nil); err != nil {
		t.Fatalf("ClaimQueuedForChatExecution: %v", err)
	}
	storedSecond, err := repo.GetByID(ctx, second.ID)
	if err != nil {
		t.Fatalf("GetByID second: %v", err)
	}
	if storedSecond == nil || storedSecond.RunExecutionID != promoted.ID {
		t.Fatalf("remaining queued chat input guard = %#v, want promoted exec %s", storedSecond, promoted.ID)
	}
	if _, err := repo.ConvertQueuedToSteering(ctx, second.ID, promoted.ID, promoted.ID); err != nil {
		t.Fatalf("remaining queued chat input should steer against promoted turn: %v", err)
	}
}

func TestThreadInputRepo_ClaimQueuedChatPersistsSlackContextWithClaim(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	agent := createThreadInputLLMConfig(t, ctx, db)

	input := &models.ThreadInput{
		Scope:          models.ThreadInputScopeChat,
		ProjectID:      project.ID,
		AgentConfigID:  agent.ID,
		InputMode:      models.ThreadInputModeQueued,
		Content:        "queued slack",
		ChatMode:       models.ChatModeOrchestrate,
		Source:         models.TaskOriginSlack,
		SlackTeamID:    "T1",
		SlackChannelID: "C1",
		SlackThreadTS:  "1710000000.100000",
		SlackUserID:    "U1",
	}
	if err := repo.CreateQueued(ctx, input); err != nil {
		t.Fatalf("CreateQueued: %v", err)
	}

	task := &models.Task{ProjectID: project.ID, Title: "Queued Slack", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: input.Content, CreatedVia: models.TaskOriginSlack}
	exec := &models.Execution{AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: input.Content}
	if err := repo.ClaimQueuedForChatExecution(ctx, input.ID, task, exec, &models.SlackTaskContext{
		SlackTeamID:    "T1",
		SlackChannelID: "C1",
		SlackThreadTS:  "1710000000.100000",
		SlackUserID:    "U1",
	}, nil, nil); err != nil {
		t.Fatalf("ClaimQueuedForChatExecution: %v", err)
	}

	stc, err := NewSlackTaskContextRepo(db).GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByTaskID: %v", err)
	}
	if stc == nil || stc.SlackChannelID != "C1" || stc.SlackThreadTS != "1710000000.100000" {
		t.Fatalf("slack context not persisted with queued claim: %#v", stc)
	}
	stored, err := repo.GetByID(ctx, input.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored == nil || stored.InputStatus != models.ThreadInputApplied || stored.RunExecutionID != exec.ID {
		t.Fatalf("queued input should be applied to created execution, got %#v", stored)
	}
}

func TestThreadInputRepo_ClaimQueuedChatPersistsEmailContextWithClaim(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	agent := createThreadInputLLMConfig(t, ctx, db)

	input := &models.ThreadInput{
		Scope:           models.ThreadInputScopeChat,
		ProjectID:       project.ID,
		AgentConfigID:   agent.ID,
		InputMode:       models.ThreadInputModeQueued,
		Content:         "queued email",
		ChatMode:        models.ChatModeOrchestrate,
		Source:          models.TaskOriginEmail,
		EmailFrom:       "sender@example.com",
		EmailMessageID:  "<message-1@example.com>",
		EmailReferences: "<root@example.com>",
		EmailSubject:    "Original subject",
		EmailSessionKey: "sender@example.com|thread-root",
	}
	if err := repo.CreateQueued(ctx, input); err != nil {
		t.Fatalf("CreateQueued: %v", err)
	}

	task := &models.Task{ProjectID: project.ID, Title: "Queued Email", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: input.Content, CreatedVia: models.TaskOriginEmail}
	exec := &models.Execution{AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: input.Content}
	if err := repo.ClaimQueuedForChatExecution(ctx, input.ID, task, exec, nil, &models.EmailTaskContext{
		EmailFrom:       "sender@example.com",
		EmailMessageID:  "<message-1@example.com>",
		EmailReferences: "<root@example.com>",
		EmailSubject:    "Original subject",
		EmailSessionKey: "sender@example.com|thread-root",
	}, nil); err != nil {
		t.Fatalf("ClaimQueuedForChatExecution: %v", err)
	}

	etc, err := NewEmailTaskContextRepo(db).GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByTaskID: %v", err)
	}
	if etc == nil || etc.EmailFrom != "sender@example.com" || etc.EmailMessageID != "<message-1@example.com>" || etc.EmailReferences != "<root@example.com>" || etc.EmailSubject != "Original subject" || etc.EmailSessionKey != "sender@example.com|thread-root" {
		t.Fatalf("email context not persisted with queued claim: %#v", etc)
	}
	stored, err := repo.GetByID(ctx, input.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored == nil || stored.InputStatus != models.ThreadInputApplied || stored.RunExecutionID != exec.ID {
		t.Fatalf("queued input should be applied to created execution, got %#v", stored)
	}
}

func TestThreadInputRepo_ClaimQueuedChatPersistsDiscordContextWithClaim(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	agent := createThreadInputLLMConfig(t, ctx, db)

	input := &models.ThreadInput{
		Scope:            models.ThreadInputScopeChat,
		ProjectID:        project.ID,
		AgentConfigID:    agent.ID,
		InputMode:        models.ThreadInputModeQueued,
		Content:          "queued discord",
		ChatMode:         models.ChatModeOrchestrate,
		Source:           models.TaskOriginDiscord,
		DiscordChannelID: "chan-1",
		DiscordThreadID:  "thread-1",
		DiscordMessageID: "msg-1",
		DiscordUserID:    "user-1",
	}
	if err := repo.CreateQueued(ctx, input); err != nil {
		t.Fatalf("CreateQueued: %v", err)
	}

	task := &models.Task{ProjectID: project.ID, Title: "Queued Discord", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: input.Content, CreatedVia: models.TaskOriginDiscord}
	exec := &models.Execution{AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: input.Content}
	if err := repo.ClaimQueuedForChatExecution(ctx, input.ID, task, exec, nil, nil, &models.DiscordTaskContext{
		DiscordChannelID: "chan-1",
		DiscordThreadID:  "thread-1",
		DiscordMessageID: "msg-1",
		DiscordUserID:    "user-1",
	}); err != nil {
		t.Fatalf("ClaimQueuedForChatExecution: %v", err)
	}

	dtc, err := NewDiscordTaskContextRepo(db).GetByTaskID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByTaskID: %v", err)
	}
	if dtc == nil || dtc.DiscordChannelID != "chan-1" || dtc.DiscordThreadID != "thread-1" || dtc.DiscordMessageID != "msg-1" || dtc.DiscordUserID != "user-1" {
		t.Fatalf("discord context not persisted with queued claim: %#v", dtc)
	}
	stored, err := repo.GetByID(ctx, input.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored == nil || stored.InputStatus != models.ThreadInputApplied || stored.RunExecutionID != exec.ID {
		t.Fatalf("queued input should be applied to created execution, got %#v", stored)
	}
}

func TestThreadInputRepo_CancelPendingReportsStaleInputs(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "queued"}
	if err := repo.CreateQueued(ctx, input); err != nil {
		t.Fatalf("CreateQueued: %v", err)
	}
	if err := repo.MarkApplied(ctx, input.ID, active.ID, active.ID); err != nil {
		t.Fatalf("MarkApplied: %v", err)
	}
	if _, err := repo.CancelPending(ctx, input.ID); !errors.Is(err, persistence.ErrInputNotPending) {
		t.Fatalf("expected stale cancel conflict, got %v", err)
	}
	if _, err := repo.CancelPending(ctx, "missing-input"); !errors.Is(err, persistence.ErrInputNotPending) {
		t.Fatalf("expected missing cancel conflict, got %v", err)
	}
}

func TestThreadInputRepo_CancelPendingAllowsUnpreparedSteeringAndPreservesPreparedSteering(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}
	steering := &models.ThreadInput{
		Scope:          models.ThreadInputScopeTask,
		ProjectID:      project.ID,
		TaskID:         task.ID,
		AgentConfigID:  agent.ID,
		InputMode:      models.ThreadInputModeSteering,
		InputStatus:    models.ThreadInputPending,
		RunExecutionID: active.ID,
		TurnID:         active.ID,
		ExpectedTurnID: active.ID,
		Content:        "active steering",
	}
	if err := repo.CreateSteeringForActiveExecution(ctx, steering, active.ID); err != nil {
		t.Fatalf("CreateSteeringForActiveExecution: %v", err)
	}
	cancelled, err := repo.CancelPending(ctx, steering.ID)
	if err != nil {
		t.Fatalf("CancelPending unprepared steering: %v", err)
	}
	if cancelled == nil || cancelled.ID != steering.ID || cancelled.TaskID != task.ID || cancelled.ProjectID != project.ID {
		t.Fatalf("CancelPending should return cancelled input metadata, got %#v", cancelled)
	}
	stored, err := repo.GetByID(ctx, steering.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored.InputStatus != models.ThreadInputCancelled {
		t.Fatalf("unprepared active steering should be cancellable, got %#v", stored)
	}

	prepared := &models.ThreadInput{
		Scope:          models.ThreadInputScopeTask,
		ProjectID:      project.ID,
		TaskID:         task.ID,
		AgentConfigID:  agent.ID,
		InputMode:      models.ThreadInputModeSteering,
		InputStatus:    models.ThreadInputPending,
		RunExecutionID: active.ID,
		TurnID:         active.ID,
		ExpectedTurnID: active.ID,
		Content:        "prepared steering",
	}
	if err := repo.CreateSteeringForActiveExecution(ctx, prepared, active.ID); err != nil {
		t.Fatalf("CreateSteeringForActiveExecution prepared: %v", err)
	}
	preparedRows, err := repo.PreparePendingSteering(ctx, active.ID, active.ID)
	if err != nil {
		t.Fatalf("PreparePendingSteering: %v", err)
	}
	if len(preparedRows) != 1 || preparedRows[0].ID != prepared.ID {
		t.Fatalf("expected prepared steering row, got %#v", preparedRows)
	}
	if _, err := repo.CancelPending(ctx, prepared.ID); !errors.Is(err, persistence.ErrInputNotPending) {
		t.Fatalf("expected prepared steering cancel conflict, got %v", err)
	}
	stored, err = repo.GetByID(ctx, prepared.ID)
	if err != nil {
		t.Fatalf("GetByID prepared: %v", err)
	}
	if stored.InputStatus != models.ThreadInputPending || stored.InputMode != models.ThreadInputModeSteering || stored.ExpectedTurnID != "" {
		t.Fatalf("prepared steering should remain protected, got %#v", stored)
	}
	if err := repo.CancelPendingForTask(ctx, task.ID); err != nil {
		t.Fatalf("CancelPendingForTask: %v", err)
	}
	stored, err = repo.GetByID(ctx, prepared.ID)
	if err != nil {
		t.Fatalf("GetByID after bulk cancel: %v", err)
	}
	if stored.InputStatus != models.ThreadInputPending || stored.InputMode != models.ThreadInputModeSteering {
		t.Fatalf("bulk cancel should preserve prepared steering, got %#v", stored)
	}
	if err := execRepo.Complete(ctx, active.ID, models.ExecCancelled, "", "", 0, 1); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if _, err := repo.CancelPending(ctx, prepared.ID); err != nil {
		t.Fatalf("CancelPending after terminal execution: %v", err)
	}
	stored, err = repo.GetByID(ctx, prepared.ID)
	if err != nil {
		t.Fatalf("GetByID after terminal cancel: %v", err)
	}
	if stored.InputStatus != models.ThreadInputCancelled {
		t.Fatalf("terminal prepared steering should be cancellable, got %#v", stored)
	}
}

func TestThreadInputRepo_CreateSteeringNotifiesActiveExecutionSubscriber(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, active))

	wakeup, unsubscribe := repo.SubscribeSteeringWakeups(active.ID)
	steering := &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID,
		AgentConfigID: agent.ID, ExpectedTurnID: active.ID, Content: "wake the active stream",
	}
	require.NoError(t, repo.CreateSteeringForActiveExecution(ctx, steering, active.ID))
	select {
	case <-wakeup:
	default:
		t.Fatal("steering creation did not notify the active execution subscriber")
	}

	unsubscribe()
	steering = &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID,
		AgentConfigID: agent.ID, ExpectedTurnID: active.ID, Content: "no listener",
	}
	require.NoError(t, repo.CreateSteeringForActiveExecution(ctx, steering, active.ID))
	select {
	case <-wakeup:
		t.Fatal("unsubscribed steering listener received a notification")
	default:
	}
}

func TestThreadInputRepo_SubscribeSteeringWakeupsSeedsExistingPendingInput(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, active))

	steering := &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID,
		AgentConfigID: agent.ID, ExpectedTurnID: active.ID, Content: "already waiting",
	}
	require.NoError(t, repo.CreateSteeringForActiveExecution(ctx, steering, active.ID))

	wakeup, unsubscribe := repo.SubscribeSteeringWakeups(active.ID)
	defer unsubscribe()
	select {
	case <-wakeup:
	default:
		t.Fatal("subscription did not seed a wakeup for existing pending steering")
	}
}

func TestThreadInputRepo_ProviderOwnedSteeringIsNeverLocallyClaimed(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, active))

	steering := &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID,
		AgentConfigID: agent.ID, ExpectedTurnID: active.ID, Content: "provider-owned steer",
	}
	require.NoError(t, repo.CreateSteeringForActiveExecution(ctx, steering, active.ID))
	_, err := db.ExecContext(ctx, `
		INSERT INTO thread_input_provider_steering
			(thread_input_id, steering_id, delivery_state)
		VALUES (?, ?, 'accepted_ambiguous')`, steering.ID, "provider-"+steering.ID)
	require.NoError(t, err)

	listed, err := repo.ListPendingSteering(ctx, active.ID, active.ID)
	require.NoError(t, err)
	require.Empty(t, listed)
	prepared, err := repo.PreparePendingSteering(ctx, active.ID, active.ID)
	require.NoError(t, err)
	require.Empty(t, prepared)

	stored, err := repo.GetByID(ctx, steering.ID)
	require.NoError(t, err)
	require.Equal(t, active.ID, stored.ExpectedTurnID, "quarantined steering must remain unclaimed")
}

func TestThreadInputRepo_ConvertQueuedToSteeringRequiresActiveExecution(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)

	chatTask := &models.Task{ProjectID: project.ID, Title: "Chat", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: "active"}
	if err := NewTaskRepo(db, nil).Create(ctx, chatTask); err != nil {
		t.Fatalf("create chat task: %v", err)
	}
	active := &models.Execution{TaskID: chatTask.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}
	wrongSurfaceActive := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active task"}
	if err := execRepo.Create(ctx, wrongSurfaceActive); err != nil {
		t.Fatalf("create wrong-surface active execution: %v", err)
	}
	guardedForWrongSurface := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, RunExecutionID: wrongSurfaceActive.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "wrong surface", ChatMode: models.ChatModePlan}
	if err := repo.CreateQueued(ctx, guardedForWrongSurface); err != nil {
		t.Fatalf("CreateQueued wrong surface: %v", err)
	}
	if _, err := repo.ConvertQueuedToSteering(ctx, guardedForWrongSurface.ID, wrongSurfaceActive.ID, wrongSurfaceActive.ID); !errors.Is(err, persistence.ErrActiveTurnChanged) {
		t.Fatalf("expected wrong surface active turn conflict, got %v", err)
	}

	unguarded := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "missing guard", ChatMode: models.ChatModePlan}
	if err := repo.CreateQueued(ctx, unguarded); err != nil {
		t.Fatalf("CreateQueued unguarded: %v", err)
	}
	if _, err := repo.ConvertQueuedToSteering(ctx, unguarded.ID, active.ID, active.ID); !errors.Is(err, persistence.ErrActiveTurnChanged) {
		t.Fatalf("expected missing queued guard conflict, got %v", err)
	}

	queued := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, RunExecutionID: active.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "correct this", ChatMode: models.ChatModePlan}
	if err := repo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("CreateQueued guarded: %v", err)
	}
	wakeup, unsubscribe := repo.SubscribeSteeringWakeups(active.ID)
	defer unsubscribe()

	if _, err := repo.ConvertQueuedToSteering(ctx, queued.ID, active.ID, "stale-turn"); !errors.Is(err, persistence.ErrActiveTurnChanged) {
		t.Fatalf("expected stale turn conflict, got %v", err)
	}
	select {
	case <-wakeup:
		t.Fatal("failed queued-to-steering conversion notified the active execution subscriber")
	default:
	}
	steering, err := repo.ConvertQueuedToSteering(ctx, queued.ID, active.ID, active.ID)
	if err != nil {
		t.Fatalf("ConvertQueuedToSteering: %v", err)
	}
	select {
	case <-wakeup:
	default:
		t.Fatal("queued-to-steering conversion did not notify the active execution subscriber")
	}
	if steering == nil {
		t.Fatal("expected converted steering input")
	}
	if steering.InputMode != models.ThreadInputModeSteering || steering.InputStatus != models.ThreadInputPending || steering.TurnID != active.ID || steering.ExpectedTurnID != active.ID {
		t.Fatalf("unexpected steering state: %#v", steering)
	}
	if _, err := repo.RequeuePendingSteering(ctx, []string{steering.ID}, active.ID); err != nil {
		t.Fatalf("RequeuePendingSteering: %v", err)
	}
	requeued, err := repo.GetByID(ctx, steering.ID)
	if err != nil {
		t.Fatalf("GetByID requeued: %v", err)
	}
	if requeued.InputMode != models.ThreadInputModeQueued || requeued.InputStatus != models.ThreadInputPending || requeued.TurnID != "" || requeued.RunExecutionID != active.ID {
		t.Fatalf("unexpected requeued state: %#v", requeued)
	}
}

func TestThreadInputRepo_ConvertQueuedToSteeringRejectsExecutionThatIsNoLongerActive(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	observed := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "observed turn"}
	require.NoError(t, execRepo.Create(ctx, observed))
	current := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "new active turn"}
	require.NoError(t, execRepo.Create(ctx, current))
	queued := &models.ThreadInput{
		Scope:          models.ThreadInputScopeTask,
		ProjectID:      project.ID,
		TaskID:         task.ID,
		RunExecutionID: observed.ID,
		AgentConfigID:  agent.ID,
		InputMode:      models.ThreadInputModeQueued,
		InputStatus:    models.ThreadInputPending,
		Content:        "must remain queued",
	}
	require.NoError(t, repo.CreateQueued(ctx, queued))

	_, err := repo.ConvertQueuedToSteering(ctx, queued.ID, observed.ID, observed.ID)
	require.ErrorIs(t, err, persistence.ErrActiveTurnChanged)
	stored, err := repo.GetByID(ctx, queued.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, models.ThreadInputModeQueued, stored.InputMode)
	require.Equal(t, models.ThreadInputPending, stored.InputStatus)
	require.Equal(t, observed.ID, stored.RunExecutionID)
}

func TestThreadInputRepo_RequeuePendingSteeringSkipsAlreadyAppliedRows(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}
	first := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, ExpectedTurnID: active.ID, Content: "already applied"}
	if err := repo.CreateSteeringForActiveExecution(ctx, first, active.ID); err != nil {
		t.Fatalf("CreateSteeringForActiveExecution first: %v", err)
	}
	second := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, ExpectedTurnID: active.ID, Content: "still pending"}
	if err := repo.CreateSteeringForActiveExecution(ctx, second, active.ID); err != nil {
		t.Fatalf("CreateSteeringForActiveExecution second: %v", err)
	}
	if err := repo.MarkApplied(ctx, first.ID, active.ID, active.ID); err != nil {
		t.Fatalf("MarkApplied first: %v", err)
	}
	requeuedInputs, err := repo.RequeuePendingSteering(ctx, []string{first.ID, second.ID}, active.ID)
	if err != nil {
		t.Fatalf("RequeuePendingSteering mixed batch: %v", err)
	}
	if len(requeuedInputs) != 1 || requeuedInputs[0].ID != second.ID {
		t.Fatalf("expected only pending row returned as requeued, got %#v", requeuedInputs)
	}
	storedFirst, err := repo.GetByID(ctx, first.ID)
	if err != nil {
		t.Fatalf("GetByID first: %v", err)
	}
	if storedFirst.InputStatus != models.ThreadInputApplied || storedFirst.InputMode != models.ThreadInputModeSteering {
		t.Fatalf("already applied row should be unchanged, got %#v", storedFirst)
	}
	storedSecond, err := repo.GetByID(ctx, second.ID)
	if err != nil {
		t.Fatalf("GetByID second: %v", err)
	}
	if storedSecond.InputStatus != models.ThreadInputPending || storedSecond.InputMode != models.ThreadInputModeQueued || storedSecond.TurnID != "" {
		t.Fatalf("pending row should be requeued, got %#v", storedSecond)
	}
}

func TestThreadInputRepo_RestorePreparedSteeringMakesInputClaimableAgain(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}
	steering := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, ExpectedTurnID: active.ID, Content: "retry me"}
	if err := repo.CreateSteeringForActiveExecution(ctx, steering, active.ID); err != nil {
		t.Fatalf("CreateSteeringForActiveExecution: %v", err)
	}
	prepared, err := repo.PreparePendingTextSteering(ctx, active.ID, active.ID)
	if err != nil {
		t.Fatalf("PreparePendingTextSteering: %v", err)
	}
	if len(prepared) != 1 || prepared[0].ID != steering.ID {
		t.Fatalf("expected one prepared steering row, got %#v", prepared)
	}
	preparedAgain, err := repo.PreparePendingTextSteering(ctx, active.ID, active.ID)
	if err != nil {
		t.Fatalf("PreparePendingTextSteering again: %v", err)
	}
	if len(preparedAgain) != 0 {
		t.Fatalf("prepared row should not be claimable before restore, got %#v", preparedAgain)
	}
	if err := repo.RestorePreparedSteering(ctx, []string{steering.ID}, active.ID, active.ID); err != nil {
		t.Fatalf("RestorePreparedSteering: %v", err)
	}
	preparedAfterRestore, err := repo.PreparePendingTextSteering(ctx, active.ID, active.ID)
	if err != nil {
		t.Fatalf("PreparePendingTextSteering after restore: %v", err)
	}
	if len(preparedAfterRestore) != 1 || preparedAfterRestore[0].ID != steering.ID {
		t.Fatalf("expected restored row claimable again, got %#v", preparedAfterRestore)
	}
}

func TestThreadInputRepo_CloseWorkerSteeringRecoversUnpreparedRows(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}
	steering := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, ExpectedTurnID: active.ID, Content: "created during provider call"}
	if err := repo.CreateSteeringForActiveExecution(ctx, steering, active.ID); err != nil {
		t.Fatalf("CreateSteeringForActiveExecution: %v", err)
	}
	requeuedInputs, err := repo.CloseWorkerSteering(ctx, active.ID)
	if err != nil {
		t.Fatalf("CloseWorkerSteering: %v", err)
	}
	if len(requeuedInputs) != 1 || requeuedInputs[0].ID != steering.ID {
		t.Fatalf("expected recovered steering row returned, got %#v", requeuedInputs)
	}
	stored, err := repo.GetByID(ctx, steering.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored.InputStatus != models.ThreadInputPending || stored.InputMode != models.ThreadInputModeQueued || stored.TurnID != "" || stored.RunExecutionID != active.ID {
		t.Fatalf("unexpected recovered steering state: %#v", stored)
	}
}

func TestThreadInputRepo_ProviderOwnedSteeringIsNotAutomaticallyRequeued(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	require.NoError(t, execRepo.Create(ctx, active))
	steering := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, ExpectedTurnID: active.ID, Content: "apply exactly once"}
	require.NoError(t, repo.CreateSteeringForActiveExecution(ctx, steering, active.ID))
	prepared, err := repo.PreparePendingTextSteering(ctx, active.ID, active.ID)
	require.NoError(t, err)
	require.Len(t, prepared, 1)
	require.NoError(t, repo.RecordProviderSteering(ctx, active.ID, []string{steering.ID}, "steer_ambiguous", "resp_original", "", ProviderSteeringAcceptedPending))
	require.NoError(t, repo.MarkProviderSteeringAmbiguous(ctx, active.ID, []string{"steer_ambiguous"}))

	requeued, err := repo.CloseWorkerSteering(ctx, active.ID)
	require.NoError(t, err)
	require.Empty(t, requeued)
	stored, err := repo.GetByID(ctx, steering.ID)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputPending, stored.InputStatus)
	require.Equal(t, models.ThreadInputModeSteering, stored.InputMode)
	require.Empty(t, stored.ExpectedTurnID)
	var state string
	require.NoError(t, db.QueryRow(`SELECT delivery_state FROM thread_input_provider_steering WHERE thread_input_id = ?`, steering.ID).Scan(&state))
	require.Equal(t, ProviderSteeringAcceptedAmbiguous, state)

	pending, err := repo.ListPendingForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Empty(t, pending, "ambiguous steering must stay hidden while its execution is active")
	require.NoError(t, execRepo.Complete(ctx, active.ID, models.ExecFailed, "", "connection lost", 0, 0))
	pending, err = repo.ListPendingForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, steering.ID, pending[0].ID)
	require.Equal(t, ProviderSteeringAcceptedAmbiguous, pending[0].ProviderSteeringState)

	require.NoError(t, repo.ClearProviderSteering(ctx, active.ID, []string{"steer_ambiguous"}))
	requeued, err = repo.CloseWorkerSteering(ctx, active.ID)
	require.NoError(t, err)
	require.Len(t, requeued, 1)
	require.Equal(t, steering.ID, requeued[0].ID)
}

func TestThreadInputRepo_ConfirmedProviderSteeringIsAppliedAtomically(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	require.NoError(t, execRepo.Create(ctx, active))
	steering := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, ExpectedTurnID: active.ID, Content: "apply exactly once"}
	require.NoError(t, repo.CreateSteeringForActiveExecution(ctx, steering, active.ID))
	prepared, err := repo.PreparePendingTextSteering(ctx, active.ID, active.ID)
	require.NoError(t, err)
	require.Len(t, prepared, 1)

	require.NoError(t, repo.RecordProviderSteering(ctx, active.ID, []string{steering.ID}, "steer_confirmed", "resp_original", "resp_successor", ProviderSteeringAcceptedConfirmed))
	stored, err := repo.GetByID(ctx, steering.ID)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputApplied, stored.InputStatus)
	require.NotNil(t, stored.AppliedAt)

	// The normal end-of-call commit remains safe after the confirmation transaction.
	require.NoError(t, repo.MarkApplied(ctx, steering.ID, active.ID, active.ID))
	requeued, err := repo.CloseWorkerSteering(ctx, active.ID)
	require.NoError(t, err)
	require.Empty(t, requeued)
}

func TestThreadInputRepo_ConvertQueuedToSteeringFailsAfterTurnCompletes(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, RunExecutionID: active.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "convert too late"}
	if err := repo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("CreateQueued: %v", err)
	}
	if err := execRepo.Complete(ctx, active.ID, models.ExecCompleted, "done", "", 0, 1); err != nil {
		t.Fatalf("Complete: %v", err)
	}
	if _, err := repo.ConvertQueuedToSteering(ctx, queued.ID, active.ID, active.ID); !errors.Is(err, persistence.ErrNoActiveTurn) {
		t.Fatalf("expected completed turn conversion to fail with ErrNoActiveTurn, got %v", err)
	}
	stored, err := repo.GetByID(ctx, queued.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored == nil || stored.InputMode != models.ThreadInputModeQueued || stored.InputStatus != models.ThreadInputPending {
		t.Fatalf("late conversion should leave input queued/pending for FIFO, got %#v", stored)
	}
}

func TestThreadInputRepo_CreateSteeringForActiveExecutionFailsAfterTurnCompletes(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}
	if err := execRepo.Complete(ctx, active.ID, models.ExecCompleted, "done", "", 0, 1); err != nil {
		t.Fatalf("Complete: %v", err)
	}

	steering := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, ExpectedTurnID: active.ID, Content: "too late"}
	if err := repo.CreateSteeringForActiveExecution(ctx, steering, active.ID); !errors.Is(err, persistence.ErrNoActiveTurn) {
		t.Fatalf("expected ErrNoActiveTurn, got %v", err)
	}
	pending, err := repo.ListPendingSteering(ctx, active.ID, active.ID)
	if err != nil {
		t.Fatalf("ListPendingSteering: %v", err)
	}
	if len(pending) != 0 {
		t.Fatalf("late direct steering should not insert pending rows, got %#v", pending)
	}
}

func TestExecutionRepo_FindActiveTaskExecutionTreatsQueuedTaskAsActive(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	taskRepo := NewTaskRepo(db, nil)
	if err := taskRepo.UpdateStatus(ctx, task.ID, models.StatusQueued); err != nil {
		t.Fatalf("UpdateStatus queued: %v", err)
	}
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	queuedExec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "waiting for worker slot", IsFollowup: true}
	if err := execRepo.Create(ctx, queuedExec); err != nil {
		t.Fatalf("create queued execution: %v", err)
	}

	active, err := execRepo.FindActiveTaskExecution(ctx, task.ID, "")
	if err != nil {
		t.Fatalf("FindActiveTaskExecution: %v", err)
	}
	if active == nil || active.ID != queuedExec.ID {
		t.Fatalf("expected queued running execution to be active, got %#v", active)
	}
	stored, err := execRepo.GetByID(ctx, queuedExec.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored.Status != models.ExecRunning {
		t.Fatalf("expected queued execution to remain running, got %s", stored.Status)
	}
}

func TestExecutionRepo_FindActiveTaskThreadExecutionIncludesScheduledTask(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	taskRepo := NewTaskRepo(db, nil)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)

	for _, status := range []models.TaskStatus{models.StatusQueued, models.StatusRunning} {
		t.Run(string(status), func(t *testing.T) {
			task := &models.Task{
				ProjectID: project.ID,
				Title:     "Scheduled task-thread " + string(status),
				Category:  models.CategoryScheduled,
				Status:    status,
				Prompt:    "scheduled prompt",
			}
			require.NoError(t, taskRepo.Create(ctx, task))
			liveExec := &models.Execution{
				TaskID:        task.ID,
				AgentConfigID: agent.ID,
				Status:        models.ExecRunning,
				PromptSent:    "scheduled live turn",
			}
			require.NoError(t, execRepo.Create(ctx, liveExec))

			active, err := execRepo.FindActiveTaskThreadExecution(ctx, task.ID, "")
			require.NoError(t, err)
			require.NotNil(t, active)
			require.Equal(t, liveExec.ID, active.ID)

			hasActive, err := execRepo.HasActiveTaskThreadExecution(ctx, task.ID, "")
			require.NoError(t, err)
			require.True(t, hasActive)

			generic, err := execRepo.FindActiveTaskExecution(ctx, task.ID, "")
			require.NoError(t, err)
			require.Nil(t, generic, "generic active-task lookup must remain active-category scoped")
		})
	}
}

func TestExecutionRepo_RecoverPreRestartRunningTaskExecutionsTerminalizesDirectFollowupWithoutSuccessor(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	taskRepo := NewTaskRepo(db, nil)
	execRepo := NewExecutionRepo(db)

	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "interrupted direct follow-up", IsFollowup: true}
	require.NoError(t, execRepo.Create(ctx, active))
	require.NoError(t, taskRepo.UpdateStatus(ctx, task.ID, models.StatusQueued))

	_, err := db.ExecContext(ctx, `UPDATE executions SET started_at = datetime('now', '-5 minutes') WHERE id = ?`, active.ID)
	require.NoError(t, err)

	recovered, err := execRepo.RecoverPreRestartRunningTaskExecutions(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, recovered)
	stored, err := execRepo.GetByID(ctx, active.ID)
	require.NoError(t, err)
	require.Equal(t, models.ExecFailed, stored.Status)
	require.NotNil(t, stored.CompletedAt)
	require.GreaterOrEqual(t, stored.CompletedAt.Sub(stored.StartedAt), 5*time.Minute)
	require.Zero(t, stored.DurationMs)
	storedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusFailed, storedTask.Status)
	require.Equal(t, models.CategoryBacklog, storedTask.Category)
	activePending, err := taskRepo.ListActivePendingAdmissions(ctx)
	require.NoError(t, err)
	for _, candidate := range activePending {
		if candidate.ID == task.ID {
			t.Fatalf("interrupted direct follow-up task must not be offered for original-prompt dispatch")
		}
	}
}

func TestExecutionRepo_RecoverPreRestartRunningTaskExecutionsTerminalizesQueuedFollowupAndPreservesFIFO(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	taskRepo := NewTaskRepo(db, nil)
	execRepo := NewExecutionRepo(db)
	inputRepo := NewThreadInputRepo(db)

	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "interrupted follow-up", IsFollowup: true}
	require.NoError(t, execRepo.Create(ctx, active))
	require.NoError(t, taskRepo.UpdateStatus(ctx, task.ID, models.StatusQueued))
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, RunExecutionID: active.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "next FIFO follow-up"}
	require.NoError(t, inputRepo.CreateQueued(ctx, queued))

	recovered, err := execRepo.RecoverPreRestartRunningTaskExecutions(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 1, recovered)
	storedActive, err := execRepo.GetByID(ctx, active.ID)
	require.NoError(t, err)
	require.Equal(t, models.ExecFailed, storedActive.Status)
	storedTask, err := taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusFailed, storedTask.Status)
	require.Equal(t, models.CategoryBacklog, storedTask.Category)

	ids, err := inputRepo.ListRecoverableQueuedTaskIDs(ctx, 10)
	require.NoError(t, err)
	require.Equal(t, []string{task.ID}, ids)
	promoted := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: queued.Content, IsFollowup: true}
	require.NoError(t, inputRepo.ClaimQueuedForTaskExecution(ctx, queued.ID, promoted))
	require.ErrorIs(t, inputRepo.ClaimQueuedForTaskExecution(ctx, queued.ID, &models.Execution{TaskID: task.ID, Status: models.ExecRunning}), persistence.ErrInputNotPending)
}

func TestExecutionRepo_RecoverStaleRunningTaskExecutionsRepairsPendingTaskCrashLeftover(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	taskRepo := NewTaskRepo(db, nil)
	if err := taskRepo.UpdateStatus(ctx, task.ID, models.StatusPending); err != nil {
		t.Fatalf("UpdateStatus pending: %v", err)
	}
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	staleExec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "pre-restart run"}
	if err := execRepo.Create(ctx, staleExec); err != nil {
		t.Fatalf("create stale execution: %v", err)
	}
	steering := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, RunExecutionID: staleExec.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeSteering, InputStatus: models.ThreadInputPending, TurnID: staleExec.ID, ExpectedTurnID: staleExec.ID, Content: "pending steer"}
	if err := NewThreadInputRepo(db).CreateQueued(ctx, steering); err != nil {
		t.Fatalf("create steering input fixture: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE thread_inputs SET input_mode = 'steering', turn_id = ?, expected_turn_id = ? WHERE id = ?`, staleExec.ID, staleExec.ID, steering.ID); err != nil {
		t.Fatalf("convert steering fixture: %v", err)
	}

	recovered, err := execRepo.RecoverStaleRunningTaskExecutions(ctx)
	if err != nil {
		t.Fatalf("RecoverStaleRunningTaskExecutions: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("expected 1 recovered execution, got %d", recovered)
	}
	stored, err := execRepo.GetByID(ctx, staleExec.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored.Status != models.ExecFailed {
		t.Fatalf("expected stale execution failed, got %s", stored.Status)
	}
	input, err := NewThreadInputRepo(db).GetByID(ctx, steering.ID)
	if err != nil {
		t.Fatalf("GetByID input: %v", err)
	}
	if input.InputMode != models.ThreadInputModeQueued || input.InputStatus != models.ThreadInputPending || input.TurnID != "" || input.ExpectedTurnID != "" {
		t.Fatalf("expected stale steering requeued safely, got %#v", input)
	}
}

// TestThreadInputRepo_ListPendingForTask_ExcludesPreparedSteering verifies that
// ListPendingForTask omits prepared/in-flight steering rows (expected_turn_id = NULL).
// These rows were removed from the composer UI via the SSE applied event at prepare
// time. Showing them on page refresh would leave a stale "Steering pending" row that
// the user cannot delete (the DB guard protects in-flight rows from cancellation).
//
// The test is split into two phases:
//  1. Before PreparePendingSteering — the steering row is still pending with
//     expected_turn_id set, so it should appear in the list.
//  2. After PreparePendingSteering — expected_turn_id is cleared (row is in-flight),
//     so it must be hidden from the list.
//
// TestExecutionRepo_RecoverStaleRunningTaskExecutionsPreservesRunningScheduledTask
// is a regression test for a bug where recurring scheduled tasks (e.g. the
// built-in "System: Memory Consolidation" task and any other cron-style task
// left in category="scheduled" while status="running") had their live,
// in-progress execution incorrectly reaped by the stale-recovery sweep. The
// sweep previously treated any task whose category wasn't "active" as
// inactive/stale, but the worker pool legitimately runs tasks in both the
// "active" and "scheduled" categories (see WorkerService.dispatchNext).
// RecoverStaleRunningTaskExecutions is called on virtually every
// FindActiveTaskExecution/HasActiveTaskExecution lookup (not just at server
// startup), so this bug could fail a task's execution out from under it
// mid-run, while the worker goroutine kept executing obliviously — leaving
// an inconsistent "failed execution but task still running" state.
func TestExecutionRepo_RecoverStaleRunningTaskExecutionsPreservesRunningScheduledTask(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	taskRepo := NewTaskRepo(db, nil)
	task := &models.Task{ProjectID: project.ID, Title: "System: Memory Consolidation", Category: models.CategoryScheduled, Status: models.StatusRunning, Prompt: "test"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("create scheduled task: %v", err)
	}
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	liveExec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "in-progress consolidation run"}
	if err := execRepo.Create(ctx, liveExec); err != nil {
		t.Fatalf("create live execution: %v", err)
	}

	recovered, err := execRepo.RecoverStaleRunningTaskExecutions(ctx)
	if err != nil {
		t.Fatalf("RecoverStaleRunningTaskExecutions: %v", err)
	}
	if recovered != 0 {
		t.Fatalf("expected 0 recovered executions for a legitimately running scheduled task, got %d", recovered)
	}
	stored, err := execRepo.GetByID(ctx, liveExec.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored.Status != models.ExecRunning {
		t.Fatalf("expected live scheduled-task execution to remain running, got %s (error=%q)", stored.Status, stored.ErrorMessage)
	}
}

func TestExecutionRepo_CreateDirectTaskFollowupReactivatesSwarmChildBeforeRecovery(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	taskRepo := NewTaskRepo(db, nil)
	parent := &models.Task{ProjectID: project.ID, Title: "Swarm parent", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "parent", SwarmRole: models.SwarmRoleParent, SwarmStatus: "current"}
	if err := taskRepo.Create(ctx, parent); err != nil {
		t.Fatalf("create swarm parent: %v", err)
	}
	child := &models.Task{ProjectID: project.ID, Title: "Completed swarm worker", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "worker", ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: "completed"}
	if err := taskRepo.Create(ctx, child); err != nil {
		t.Fatalf("create swarm child: %v", err)
	}
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	liveExec := &models.Execution{TaskID: child.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "channel follow-up", IsFollowup: true}
	started, err := execRepo.CreateDirectTaskFollowupOrQueue(ctx, liveExec, &models.ThreadInput{AgentConfigID: liveExec.AgentConfigID, Content: liveExec.PromptSent})
	if err != nil {
		t.Fatalf("CreateDirectTaskFollowupOrQueue: %v", err)
	}
	if !started {
		t.Fatal("expected follow-up to start immediately")
	}

	recovered, err := execRepo.RecoverStaleRunningTaskExecutions(ctx)
	if err != nil {
		t.Fatalf("RecoverStaleRunningTaskExecutions: %v", err)
	}
	if recovered != 0 {
		t.Fatalf("expected 0 recovered executions for reactivated swarm child follow-up, got %d", recovered)
	}
	stored, err := execRepo.GetByID(ctx, liveExec.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored.Status != models.ExecQueued {
		t.Fatalf("expected active swarm child follow-up execution to wait queued, got %s (error=%q)", stored.Status, stored.ErrorMessage)
	}
	updatedChild, err := taskRepo.GetByID(ctx, child.ID)
	if err != nil {
		t.Fatalf("GetByID child: %v", err)
	}
	if updatedChild.Status != models.StatusQueued || updatedChild.Category != models.CategoryActive {
		t.Fatalf("expected child reactivated before execution was exposed, got status=%s category=%s", updatedChild.Status, updatedChild.Category)
	}
}

func TestExecutionRepo_RecoverStaleRunningTaskExecutionsReproducesDirectFollowupRace(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	taskRepo := NewTaskRepo(db, nil)
	parent := &models.Task{ProjectID: project.ID, Title: "Swarm parent", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "parent", SwarmRole: models.SwarmRoleParent, SwarmStatus: "current"}
	if err := taskRepo.Create(ctx, parent); err != nil {
		t.Fatalf("create swarm parent: %v", err)
	}
	child := &models.Task{ProjectID: project.ID, Title: "Completed swarm worker", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "worker", ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: "completed"}
	if err := taskRepo.Create(ctx, child); err != nil {
		t.Fatalf("create swarm child: %v", err)
	}
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	liveExec := &models.Execution{TaskID: child.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "direct follow-up", IsFollowup: true}
	if err := execRepo.Create(ctx, liveExec); err != nil {
		t.Fatalf("create live execution with old direct-start ordering: %v", err)
	}

	recovered, err := execRepo.RecoverStaleRunningTaskExecutions(ctx)
	if err != nil {
		t.Fatalf("RecoverStaleRunningTaskExecutions: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("expected old direct-start ordering to reproduce 1 stale recovery, got %d", recovered)
	}
	stored, err := execRepo.GetByID(ctx, liveExec.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored.Status != models.ExecFailed || !strings.Contains(stored.ErrorMessage, "Recovered stale running execution") {
		t.Fatalf("expected old direct-start race to fail execution with stale recovery error, got status=%s error=%q", stored.Status, stored.ErrorMessage)
	}
}

func TestExecutionRepo_RecoverStaleRunningTaskExecutionsStillRecoversInactiveSwarmChild(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	taskRepo := NewTaskRepo(db, nil)
	parent := &models.Task{ProjectID: project.ID, Title: "Swarm parent", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "parent", SwarmRole: models.SwarmRoleParent, SwarmStatus: "running"}
	if err := taskRepo.Create(ctx, parent); err != nil {
		t.Fatalf("create swarm parent: %v", err)
	}
	child := &models.Task{ProjectID: project.ID, Title: "Inactive swarm worker", Category: models.CategoryBacklog, Status: models.StatusRunning, Prompt: "worker", ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: "running"}
	if err := taskRepo.Create(ctx, child); err != nil {
		t.Fatalf("create inactive swarm child: %v", err)
	}
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	staleExec := &models.Execution{TaskID: child.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "orphaned work"}
	if err := execRepo.Create(ctx, staleExec); err != nil {
		t.Fatalf("create stale execution: %v", err)
	}

	recovered, err := execRepo.RecoverStaleRunningTaskExecutions(ctx)
	if err != nil {
		t.Fatalf("RecoverStaleRunningTaskExecutions: %v", err)
	}
	if recovered != 1 {
		t.Fatalf("expected 1 recovered execution for inactive swarm child, got %d", recovered)
	}
	stored, err := execRepo.GetByID(ctx, staleExec.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored.Status != models.ExecFailed || !strings.Contains(stored.ErrorMessage, "Recovered stale running execution") {
		t.Fatalf("expected inactive swarm child execution recovered as failed, got status=%s error=%q", stored.Status, stored.ErrorMessage)
	}
}

func TestThreadInputRepo_ListPendingForTask_ExcludesPreparedSteering(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}

	// A normal queued follow-up — must always appear.
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "normal queued"}
	if err := repo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("CreateQueued: %v", err)
	}

	// A steering row — before PreparePendingSteering it has expected_turn_id set
	// and should be visible in the pending list.
	steer := &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID,
		AgentConfigID: agent.ID, InputMode: models.ThreadInputModeSteering,
		InputStatus: models.ThreadInputPending, RunExecutionID: active.ID,
		TurnID: active.ID, ExpectedTurnID: active.ID, Content: "rebase against main",
	}
	if err := repo.CreateSteeringForActiveExecution(ctx, steer, active.ID); err != nil {
		t.Fatalf("CreateSteeringForActiveExecution: %v", err)
	}

	// Phase 1: unprepared steering should be in the list.
	pending, err := repo.ListPendingForTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListPendingForTask before prepare: %v", err)
	}
	foundBefore := map[string]bool{}
	for _, p := range pending {
		foundBefore[p.ID] = true
	}
	if !foundBefore[queued.ID] {
		t.Errorf("phase 1: queued follow-up should appear in pending list, got %+v", pending)
	}
	if !foundBefore[steer.ID] {
		t.Errorf("phase 1: unprepared steering row (expected_turn_id set) should appear in pending list, got %+v", pending)
	}

	// Prepare the steering row (simulates what PreparePendingTextSteering does inside
	// the LLM steering callback — clears expected_turn_id).
	preparedRows, err := repo.PreparePendingSteering(ctx, active.ID, active.ID)
	if err != nil || len(preparedRows) == 0 {
		t.Fatalf("PreparePendingSteering: err=%v rows=%d", err, len(preparedRows))
	}

	// Phase 2: prepared/in-flight steering must NOT appear in the list.
	pending, err = repo.ListPendingForTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListPendingForTask after prepare: %v", err)
	}
	foundAfter := map[string]bool{}
	for _, p := range pending {
		foundAfter[p.ID] = true
	}
	if !foundAfter[queued.ID] {
		t.Errorf("phase 2: queued follow-up must still appear after steering is prepared, got %+v", pending)
	}
	if foundAfter[steer.ID] {
		t.Errorf("phase 2: prepared/in-flight steering (expected_turn_id=NULL) must NOT appear in pending list — it was already sent to the provider, got %+v", pending)
	}
}

// TestThreadInputRepo_ListPendingForChat_ExcludesPreparedSteering is the chat-scope
// equivalent of the task test above.
func TestThreadInputRepo_ListPendingForChat_ExcludesPreparedSteering(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)

	chatTask := &models.Task{ProjectID: project.ID, Title: "Chat Task", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: "chat"}
	if err := NewTaskRepo(db, nil).Create(ctx, chatTask); err != nil {
		t.Fatalf("create chat task: %v", err)
	}
	active := &models.Execution{TaskID: chatTask.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active chat"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}

	// Normal queued chat input.
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "normal queued chat"}
	if err := repo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("CreateQueued: %v", err)
	}

	// Chat steering row (unprepared: expected_turn_id set, should be visible before prepare).
	steer := &models.ThreadInput{
		Scope: models.ThreadInputScopeChat, ProjectID: project.ID,
		AgentConfigID: agent.ID, InputMode: models.ThreadInputModeSteering,
		InputStatus: models.ThreadInputPending, RunExecutionID: active.ID,
		TurnID: active.ID, ExpectedTurnID: active.ID, Content: "steer chat",
	}
	if err := repo.CreateSteeringForActiveExecution(ctx, steer, active.ID); err != nil {
		t.Fatalf("CreateSteeringForActiveExecution: %v", err)
	}

	// Phase 1: before prepare — both queued and steering visible.
	pending, err := repo.ListPendingForChat(ctx, project.ID)
	if err != nil {
		t.Fatalf("ListPendingForChat before prepare: %v", err)
	}
	foundBefore := map[string]bool{}
	for _, p := range pending {
		foundBefore[p.ID] = true
	}
	if !foundBefore[queued.ID] {
		t.Errorf("phase 1: queued chat input should appear in pending list, got %+v", pending)
	}
	if !foundBefore[steer.ID] {
		t.Errorf("phase 1: unprepared chat steering should appear in pending list, got %+v", pending)
	}

	// Prepare (in-flight): clears expected_turn_id.
	if _, err := repo.PreparePendingSteering(ctx, active.ID, active.ID); err != nil {
		t.Fatalf("PreparePendingSteering: %v", err)
	}

	// Phase 2: after prepare — steering must be hidden.
	pending, err = repo.ListPendingForChat(ctx, project.ID)
	if err != nil {
		t.Fatalf("ListPendingForChat after prepare: %v", err)
	}
	foundAfter := map[string]bool{}
	for _, p := range pending {
		foundAfter[p.ID] = true
	}
	if !foundAfter[queued.ID] {
		t.Errorf("phase 2: queued chat input must still appear, got %+v", pending)
	}
	if foundAfter[steer.ID] {
		t.Errorf("phase 2: prepared/in-flight chat steering must NOT appear in pending list, got %+v", pending)
	}
}

// TestThreadInputRepo_ListPendingForTask_PreparedSteeringReappearsAfterRequeue verifies
// that a requeued (recovered) steering row is visible again after provider failure.
func TestThreadInputRepo_ListPendingForTask_PreparedSteeringReappearsAfterRequeue(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatalf("create active execution: %v", err)
	}

	steering := &models.ThreadInput{
		Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID,
		AgentConfigID: agent.ID, InputMode: models.ThreadInputModeSteering,
		InputStatus: models.ThreadInputPending, RunExecutionID: active.ID,
		TurnID: active.ID, ExpectedTurnID: active.ID, Content: "rebase against main",
	}
	if err := repo.CreateSteeringForActiveExecution(ctx, steering, active.ID); err != nil {
		t.Fatalf("CreateSteeringForActiveExecution: %v", err)
	}

	// Prepare (in-flight) — should be hidden from UI.
	if _, err := repo.PreparePendingSteering(ctx, active.ID, active.ID); err != nil {
		t.Fatalf("PreparePendingSteering: %v", err)
	}
	pending, err := repo.ListPendingForTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListPendingForTask after prepare: %v", err)
	}
	for _, p := range pending {
		if p.ID == steering.ID {
			t.Fatal("prepared in-flight steering must not appear in pending list")
		}
	}

	// Simulate provider failure: requeue the steering.
	requeued, err := repo.CloseWorkerSteering(ctx, active.ID)
	if err != nil || len(requeued) == 0 {
		t.Fatalf("CloseWorkerSteering: err=%v rows=%d", err, len(requeued))
	}

	// After requeue, the row is now input_mode='queued' and must reappear.
	pending, err = repo.ListPendingForTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("ListPendingForTask after requeue: %v", err)
	}
	found := false
	for _, p := range pending {
		if p.ID == steering.ID {
			found = true
			if p.InputMode != models.ThreadInputModeQueued {
				t.Errorf("requeued steering should have input_mode=queued, got %s", p.InputMode)
			}
		}
	}
	if !found {
		t.Errorf("requeued steering row should reappear in pending list after provider failure, got %+v", pending)
	}
}

func TestExecutionRepo_TaskFollowupAdmissionConcurrentDirectStartsExactlyOnce(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	if err := NewTaskRepo(db, nil).UpdateStatus(ctx, task.ID, models.StatusPending); err != nil {
		t.Fatalf("set task pending: %v", err)
	}
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)

	const submissions = 12
	type result struct {
		content string
		started bool
		err     error
	}
	results := make(chan result, submissions)
	var wg sync.WaitGroup
	for i := 0; i < submissions; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			content := fmt.Sprintf("direct race follow-up %02d", i)
			exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: content, IsFollowup: true}
			started, err := execRepo.CreateDirectTaskFollowupOrQueue(ctx, exec, &models.ThreadInput{AgentConfigID: agent.ID, Content: content})
			results <- result{content: content, started: started, err: err}
		}(i)
	}
	wg.Wait()
	close(results)
	startedCount := 0
	allContent := make(map[string]bool, submissions)
	for result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		allContent[result.content] = true
		if result.started {
			startedCount++
		}
	}
	if startedCount != 1 {
		t.Fatalf("expected exactly one direct admission winner, got %d", startedCount)
	}
	execs, err := execRepo.ListByTaskChronological(ctx, task.ID)
	if err != nil || len(execs) != 1 || execs[0].Status != models.ExecQueued {
		t.Fatalf("expected one queued direct execution, got %#v err=%v", execs, err)
	}
	if err := execRepo.MarkRunning(ctx, execs[0].ID); err != nil {
		t.Fatalf("mark direct execution running: %v", err)
	}
	promoted, err := execRepo.GetByID(ctx, execs[0].ID)
	if err != nil {
		t.Fatalf("get promoted execution: %v", err)
	}
	if promoted.Status != models.ExecRunning {
		t.Fatalf("expected promoted direct execution to be running, got %s", promoted.Status)
	}
	pending, err := NewThreadInputRepo(db).ListPendingForTask(ctx, task.ID)
	if err != nil || len(pending) != submissions-1 {
		t.Fatalf("expected %d queued losers, got %#v err=%v", submissions-1, pending, err)
	}
	delete(allContent, execs[0].PromptSent)
	for _, input := range pending {
		delete(allContent, input.Content)
	}
	if len(allContent) != 0 {
		t.Fatalf("lost concurrent submissions: %#v", allContent)
	}
}

func TestExecutionRepo_TaskFollowupAdmissionConcurrentSubmissionsAreDurable(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)

	const submissions = 12
	errs := make(chan error, submissions)
	var wg sync.WaitGroup
	for i := 0; i < submissions; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			content := fmt.Sprintf("concurrent follow-up %02d", i)
			exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: content, IsFollowup: true}
			started, err := execRepo.CreateDirectTaskFollowupOrQueue(ctx, exec, &models.ThreadInput{AgentConfigID: agent.ID, Content: content})
			if err != nil {
				errs <- err
				return
			}
			if started {
				errs <- fmt.Errorf("submission %d started behind claimed task", i)
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	pending, err := NewThreadInputRepo(db).ListPendingForTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(pending) != submissions {
		t.Fatalf("expected %d durable inputs, got %d", submissions, len(pending))
	}
	seen := make(map[string]bool, submissions)
	for _, input := range pending {
		if seen[input.Content] {
			t.Fatalf("duplicate queued input %q", input.Content)
		}
		seen[input.Content] = true
	}
	execs, err := execRepo.ListByTaskChronological(ctx, task.ID)
	if err != nil || len(execs) != 0 {
		t.Fatalf("expected no direct execution behind claim, got %#v err=%v", execs, err)
	}
}

func TestExecutionRepo_TaskFollowupAdmissionSerializesClaimAndFIFORecovery(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	execRepo := NewExecutionRepo(db)
	inputRepo := NewThreadInputRepo(db)

	prior := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: "prior turn"}
	if err := execRepo.Create(ctx, prior); err != nil {
		t.Fatalf("create prior execution: %v", err)
	}
	for _, content := range []string{"first follow-up", "second follow-up"} {
		exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: content, IsFollowup: true}
		input := &models.ThreadInput{AgentConfigID: agent.ID, Content: content}
		started, err := execRepo.CreateDirectTaskFollowupOrQueue(ctx, exec, input)
		if err != nil {
			t.Fatalf("admit %q: %v", content, err)
		}
		if started {
			t.Fatalf("claimed ordinary run must queue %q", content)
		}
	}
	pending, err := inputRepo.ListPendingForTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("list pending: %v", err)
	}
	if len(pending) != 2 || pending[0].Content != "first follow-up" || pending[1].Content != "second follow-up" {
		t.Fatalf("expected FIFO queued inputs, got %#v", pending)
	}

	reset, err := NewTaskRepo(db, nil).ResetOrphanedRunning(ctx)
	if err != nil || reset != 1 {
		t.Fatalf("recover claimed task: reset=%d err=%v", reset, err)
	}
	promoted := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: pending[0].Content, IsFollowup: true}
	if err := inputRepo.ClaimQueuedForTaskExecution(ctx, pending[0].ID, promoted); err != nil {
		t.Fatalf("promote oldest input: %v", err)
	}
	if err := inputRepo.ClaimQueuedForTaskExecution(ctx, pending[0].ID, &models.Execution{TaskID: task.ID, Status: models.ExecRunning}); !errors.Is(err, persistence.ErrInputNotPending) {
		t.Fatalf("expected exactly-once promotion guard, got %v", err)
	}
	remaining, err := inputRepo.ListPendingForTask(ctx, task.ID)
	if err != nil || len(remaining) != 1 || remaining[0].Content != "second follow-up" {
		t.Fatalf("expected second FIFO input to remain pending, got %#v err=%v", remaining, err)
	}
}

func TestExecutionRepo_TaskFollowupAdmissionWinsBeforeSchedulerClaim(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	taskRepo := NewTaskRepo(db, nil)
	if err := taskRepo.UpdateStatus(ctx, task.ID, models.StatusPending); err != nil {
		t.Fatalf("set pending: %v", err)
	}
	agent := createThreadInputLLMConfig(t, ctx, db)
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "direct follow-up", IsFollowup: true}
	input := &models.ThreadInput{AgentConfigID: agent.ID, Content: exec.PromptSent}
	started, err := NewExecutionRepo(db).CreateDirectTaskFollowupOrQueue(ctx, exec, input)
	if err != nil || !started {
		t.Fatalf("direct admission: started=%v err=%v", started, err)
	}
	if _, claimed, err := taskRepo.ClaimTaskForDispatch(ctx, task.ID); err != nil || claimed {
		t.Fatalf("scheduler must not claim behind direct follow-up: claimed=%v err=%v", claimed, err)
	}
}

func TestThreadInputRepo_QueuedPromotionBlockedByOrdinaryTaskClaim(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	inputRepo := NewThreadInputRepo(db)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, Content: "queued"}
	if err := inputRepo.CreateQueued(ctx, input); err != nil {
		t.Fatalf("create queued input: %v", err)
	}
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: input.Content, IsFollowup: true}
	if err := inputRepo.ClaimQueuedForTaskExecution(ctx, input.ID, exec); !errors.Is(err, persistence.ErrInputNotPending) {
		t.Fatalf("claimed ordinary task must block queued promotion, got %v", err)
	}
	if exec.ID != "" {
		t.Fatalf("blocked promotion created execution %s", exec.ID)
	}
}

func explainThreadInputQueryPlan(t testing.TB, db *sql.DB, query string, args ...any) string {
	t.Helper()
	rows, err := db.Query("EXPLAIN QUERY PLAN "+query, args...)
	if err != nil {
		t.Fatalf("explain query plan: %v", err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate query plan: %v", err)
	}
	return strings.Join(details, "; ")
}

func createThreadInputProject(t *testing.T, ctx context.Context, db *sql.DB) *models.Project {
	t.Helper()
	repo := NewProjectRepo(db)
	project := &models.Project{Name: "Thread Input Project", RepoPath: t.TempDir()}
	if err := repo.Create(defaultProjectFixtureContext(ctx), project); err != nil {
		t.Fatalf("create project: %v", err)
	}
	return project
}

func createThreadInputTask(t *testing.T, ctx context.Context, db *sql.DB, projectID string) *models.Task {
	t.Helper()
	repo := NewTaskRepo(db, nil)
	task := &models.Task{ProjectID: projectID, Title: "Thread Input Task", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "test"}
	if err := repo.Create(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	return task
}

func createThreadInputLLMConfig(t *testing.T, ctx context.Context, db *sql.DB) *models.LLMConfig {
	t.Helper()
	repo := NewLLMConfigRepo(db)
	agent, err := repo.GetDefault(ctx)
	if err != nil {
		t.Fatalf("get default agent: %v", err)
	}
	if agent == nil {
		t.Fatal("expected default agent")
	}
	return agent
}

func TestThreadInputEditHoldGuardsAtomicClaims(t *testing.T) {
	for _, scope := range []models.ThreadInputScope{models.ThreadInputScopeTask, models.ThreadInputScopeChat} {
		t.Run(string(scope), func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := persistence.WithServerMaintenance(context.Background())
			repo := NewThreadInputRepo(db)
			project := createThreadInputProject(t, ctx, db)
			task := createThreadInputTask(t, ctx, db, project.ID)
			require.NoError(t, NewTaskRepo(db, nil).UpdateStatus(ctx, task.ID, models.StatusCompleted))
			agent := createThreadInputLLMConfig(t, ctx, db)
			input := &models.ThreadInput{Scope: scope, ProjectID: project.ID, TaskID: task.ID, Content: "old text"}
			require.NoError(t, repo.CreateQueued(ctx, input))
			_, err := repo.SetEditHold(ctx, input.ID, true)
			require.NoError(t, err)
			claim := func() (*models.Execution, error) {
				execution := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "old text", IsFollowup: true}
				if scope == models.ThreadInputScopeTask {
					return execution, repo.ClaimQueuedForTaskExecution(ctx, input.ID, execution)
				}
				chatTask := &models.Task{ProjectID: project.ID, Title: "Chat", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: "old text"}
				return execution, repo.ClaimQueuedForChatExecution(ctx, input.ID, chatTask, execution, nil, nil, nil)
			}
			_, err = claim()
			require.ErrorIs(t, err, persistence.ErrInputNotPending)
			// Saving after a consumer read the old text must still run the newly saved text.
			_, err = repo.EditPending(ctx, input.ID, "new text")
			require.NoError(t, err)
			execution, err := claim()
			require.NoError(t, err)
			require.Equal(t, "new text", execution.PromptSent)
			stored, err := NewExecutionRepo(db).GetByID(ctx, execution.ID)
			require.NoError(t, err)
			require.Equal(t, "new text", stored.PromptSent)
			_, err = repo.SetEditHold(ctx, input.ID, true)
			require.ErrorIs(t, err, persistence.ErrInputNotPending)
		})
	}
}

func TestEditHoldRenewalAndExpiry(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, Content: "saved"}
	require.NoError(t, repo.CreateQueued(ctx, input))
	_, err := repo.SetEditHold(ctx, input.ID, true)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `UPDATE thread_inputs SET edit_hold_until = datetime('now', '+5 seconds') WHERE id = ?`, input.ID)
	require.NoError(t, err)
	require.NoError(t, repo.RenewEditHold(ctx, input.ID))
	var renewed bool
	require.NoError(t, db.QueryRowContext(ctx, `SELECT edit_hold_until > datetime('now', '+100 seconds') FROM thread_inputs WHERE id = ?`, input.ID).Scan(&renewed))
	require.True(t, renewed)
	released, err := repo.ReleaseExpiredEditHolds(ctx)
	require.NoError(t, err)
	require.Empty(t, released)
	_, err = db.ExecContext(ctx, `UPDATE thread_inputs SET edit_hold_until = datetime('now', '-1 second') WHERE id = ?`, input.ID)
	require.NoError(t, err)
	require.ErrorIs(t, repo.RenewEditHold(ctx, input.ID), persistence.ErrInputNotPending)
	released, err = repo.ReleaseExpiredEditHolds(ctx)
	require.NoError(t, err)
	require.Len(t, released, 1)
	next, err := repo.FindOldestQueuedForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, input.ID, next.ID)
	require.Equal(t, "saved", next.Content)
	require.ErrorIs(t, repo.RenewEditHold(ctx, input.ID), persistence.ErrInputNotPending)
}

func TestEditHoldOwnership(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, Content: "original"}
	require.NoError(t, repo.CreateQueued(ctx, input))
	_, err := repo.SetEditHold(ctx, input.ID, true, "first")
	require.NoError(t, err)
	_, err = repo.SetEditHold(ctx, input.ID, true, "second")
	require.ErrorIs(t, err, persistence.ErrInputNotPending)
	require.ErrorIs(t, repo.RenewEditHold(ctx, input.ID, "second"), persistence.ErrInputNotPending)
	_, err = repo.EditPending(ctx, input.ID, "wrong", "second")
	require.ErrorIs(t, err, persistence.ErrInputNotPending)
	_, err = repo.SetEditHold(ctx, input.ID, false, "second")
	require.ErrorIs(t, err, persistence.ErrInputNotPending)
	_, err = repo.SetEditHold(ctx, input.ID, false, "first")
	require.NoError(t, err)
	_, err = repo.SetEditHold(ctx, input.ID, true, "second")
	require.NoError(t, err)
	_, err = repo.SetEditHold(ctx, input.ID, false, "first")
	require.ErrorIs(t, err, persistence.ErrInputNotPending)
	require.NoError(t, repo.RenewEditHold(ctx, input.ID, "second"))
	updated, err := repo.EditPending(ctx, input.ID, "revised", "second")
	require.NoError(t, err)
	require.Equal(t, "revised", updated.Content)
}

// Installation answers must have a durable queue fallback before HTTP delivery
// touches the in-memory broker. Ordinary questions retain their existing behavior.
func TestInstallationAnswerAtomicDelivery(t *testing.T) {
	for _, label := range []string{"Install dependencies", "Not now"} {
		t.Run(label, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := persistence.WithServerMaintenance(context.Background())
			project := createThreadInputProject(t, ctx, db)
			task := createThreadInputTask(t, ctx, db, project.ID)
			model := createThreadInputLLMConfig(t, ctx, db)
			execution := &models.Execution{TaskID: task.ID, AgentConfigID: model.ID, Status: models.ExecRunning}
			require.NoError(t, NewExecutionRepo(db).Create(ctx, execution))
			repo := NewChatInputRequestRepo(db)
			question := persistence.ChatInputRequestRecord{ID: "installation", ProjectID: project.ID, ExecutionID: execution.ID, ExpiresAt: time.Now().Add(time.Hour), QuestionsJSON: `{"kind":"skill_installation","questions":[],"installation":{"manifest":{"identity":{"skill":"fixture"}}}}`}
			require.NoError(t, repo.Create(ctx, question))
			answer := fmt.Sprintf(`[{"question_id":"install","label":%q}]`, label)
			_, err := repo.Resolve(ctx, question.ID, project.ID, answer)
			require.NoError(t, err)
			restarted := NewChatInputRequestRepo(db)
			ready, err := restarted.ListReadyInstallationAnswers(ctx, project.ID, task.ID)
			require.NoError(t, err)
			require.Len(t, ready, 1)
			// Repeated answers remain one durable question, never a queue item.
			_, err = restarted.Resolve(ctx, question.ID, project.ID, answer)
			require.NoError(t, err)
			var count int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM thread_inputs`).Scan(&count))
			require.Zero(t, count)

			// If the live tool is still present, it consumes the fallback atomically.
			claimed, err := restarted.ClaimInstallationAnswer(ctx, question.ID, project.ID, false)
			require.NoError(t, err)
			require.NotNil(t, claimed)
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM thread_inputs`).Scan(&count))
			require.Zero(t, count)
			claimed, err = restarted.ClaimInstallationAnswer(ctx, question.ID, project.ID, false)
			require.NoError(t, err)
			require.Nil(t, claimed)
		})
	}
}

func TestInstallationDirectExecutionClaimIsAtomic(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	model := createThreadInputLLMConfig(t, ctx, db)
	execution := &models.Execution{TaskID: task.ID, AgentConfigID: model.ID, Status: models.ExecFailed}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, execution))
	repo := NewChatInputRequestRepo(db)
	question := persistence.ChatInputRequestRecord{ID: "installation", ProjectID: project.ID, ExecutionID: execution.ID, ExpiresAt: time.Now().Add(time.Hour), QuestionsJSON: `{"kind":"skill_installation","questions":[],"installation":{"manifest":{"identity":{"skill":"fixture"}}}}`}
	require.NoError(t, repo.Create(ctx, question))
	_, err := repo.Resolve(ctx, question.ID, project.ID, `[{"question_id":"install","label":"Install dependencies"}]`)
	require.NoError(t, err)
	// A failed execution insert must roll back the claim, leaving the answer available.
	_, err = db.Exec(`CREATE TRIGGER reject_continuation BEFORE INSERT ON executions BEGIN SELECT RAISE(ABORT,'injected execution failure'); END`)
	require.NoError(t, err)
	_, err = repo.ClaimInstallationAnswer(ctx, question.ID, project.ID, true)
	require.ErrorContains(t, err, "injected execution failure")
	ready, err := repo.ListReadyInstallationAnswers(ctx, project.ID, task.ID)
	require.NoError(t, err)
	require.Len(t, ready, 1)
	_, err = db.Exec(`DROP TRIGGER reject_continuation`)
	require.NoError(t, err)
	saved, err := repo.ClaimInstallationAnswer(ctx, question.ID, project.ID, true)
	require.NoError(t, err)
	require.NotNil(t, saved)
	_, meta, err := saved.DecodeQuestions()
	require.NoError(t, err)
	require.NotEmpty(t, meta.ContinuationExecutionID)
	claimed, err := repo.ClaimInstallationAnswer(ctx, question.ID, project.ID, false)
	require.NoError(t, err)
	require.Nil(t, claimed)
	claimed, err = repo.ClaimInstallationAnswer(ctx, question.ID, project.ID, true)
	require.NoError(t, err)
	require.Nil(t, claimed)
	var count int
	require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM thread_inputs`).Scan(&count))
	require.Zero(t, count)

}

func TestInstallationResultSavedAtomicallyWithCompletion(t *testing.T) {
	for _, label := range []string{"Install dependencies", "Not now"} {
		t.Run(label, func(t *testing.T) {
			ctx := persistence.WithServerMaintenance(context.Background())
			db := testutil.NewTestDB(t)
			project := createThreadInputProject(t, ctx, db)
			task := createThreadInputTask(t, ctx, db, project.ID)
			model := createThreadInputLLMConfig(t, ctx, db)
			executions := NewExecutionRepo(db)
			original := &models.Execution{TaskID: task.ID, AgentConfigID: model.ID, Status: models.ExecFailed}
			require.NoError(t, executions.Create(ctx, original))
			repo := NewChatInputRequestRepo(db)
			question := persistence.ChatInputRequestRecord{ID: "result-question", ProjectID: project.ID, ExecutionID: original.ID, ExpiresAt: time.Now().Add(time.Hour), QuestionsJSON: `{"kind":"skill_installation","questions":[],"installation":{"manifest":{"identity":{"skill":"fixture"}}}}`}
			require.NoError(t, repo.Create(ctx, question))
			saved, err := repo.Resolve(ctx, question.ID, project.ID, fmt.Sprintf(`[{"question_id":"install","label":%q}]`, label))
			require.NoError(t, err)
			saved, err = repo.ClaimInstallationAnswer(ctx, question.ID, project.ID, true)
			require.NoError(t, err)
			require.NotNil(t, saved)
			_, meta, err := saved.DecodeQuestions()
			require.NoError(t, err)
			followup, err := executions.GetByID(ctx, meta.ContinuationExecutionID)
			require.NoError(t, err)
			require.NoError(t, executions.MarkRunning(ctx, followup.ID))

			hidden, err := repo.LoadInstallationContinuation(t.Context(), project.ID, followup.ID, "")
			require.NoError(t, err)
			require.Nil(t, hidden)

			record, err := repo.LoadInstallationContinuation(ctx, project.ID, followup.ID, "")
			require.NoError(t, err)
			require.NotNil(t, record)
			_, loadedMeta, err := record.DecodeQuestions()
			require.NoError(t, err)
			require.False(t, loadedMeta.Handled)
			// A failed result/completion write must leave the question incomplete.
			_, err = db.Exec(`CREATE TRIGGER fail_installation_completion BEFORE UPDATE OF questions_json ON chat_input_requests WHEN json_extract(NEW.questions_json,'$.installation.handled')=1 BEGIN SELECT RAISE(ABORT,'injected completion failure'); END`)
			require.NoError(t, err)
			result := "actual skill_view result: " + label
			require.ErrorContains(t, repo.SaveInstallationContinuationResult(ctx, question.ID, followup.ID, result), "injected completion failure")
			persisted, err := executions.GetByID(ctx, followup.ID)
			require.NoError(t, err)
			require.Equal(t, original.PromptSent, persisted.PromptSent)
			saved, err = repo.Get(ctx, question.ID)
			require.NoError(t, err)
			_, loadedMeta, err = saved.DecodeQuestions()
			require.NoError(t, err)
			require.False(t, loadedMeta.Handled)
			// A new execution is an ordinary retry, not another delivery of
			// this installation answer. It must not claim or rebind the question.
			retry := &models.Execution{TaskID: task.ID, AgentConfigID: model.ID, Status: models.ExecRunning, PromptSent: "original user request"}
			require.NoError(t, executions.Create(ctx, retry))
			record, err = repo.LoadInstallationContinuation(ctx, project.ID, retry.ID, "")
			require.NoError(t, err)
			require.Nil(t, record)
			var bound string
			require.NoError(t, db.QueryRow(`SELECT json_extract(questions_json,'$.installation.continuation_execution_id') FROM chat_input_requests WHERE id=?`, question.ID).Scan(&bound))
			require.Equal(t, followup.ID, bound)
			_, err = db.Exec(`DROP TRIGGER fail_installation_completion`)
			require.NoError(t, err)
			require.NoError(t, repo.SaveInstallationContinuationResult(ctx, question.ID, followup.ID, result))
			saved, err = repo.Get(ctx, question.ID)
			require.NoError(t, err)
			_, loadedMeta, err = saved.DecodeQuestions()
			require.NoError(t, err)
			require.True(t, loadedMeta.Handled)
			persisted, err = executions.GetByID(ctx, followup.ID)
			require.NoError(t, err)
			require.Equal(t, original.PromptSent, persisted.PromptSent)
			require.Equal(t, result, loadedMeta.Result)
			var content string
			require.NoError(t, db.QueryRow(`SELECT prompt_sent FROM executions WHERE id=?`, meta.ContinuationExecutionID).Scan(&content))
			require.Equal(t, original.PromptSent, content)
			record, err = repo.LoadInstallationContinuation(ctx, project.ID, followup.ID, "")
			require.NoError(t, err)
			require.NotNil(t, record) // retries load the saved result, never re-execute the tool
			_, resultMeta, err := record.DecodeQuestions()
			require.NoError(t, err)
			require.True(t, resultMeta.Handled)
		})
	}
}

func TestInstallationActiveQuestionsExcludeAnsweredHistory(t *testing.T) {
	ctx := persistence.WithServerMaintenance(context.Background())
	db := testutil.NewTestDB(t)
	project := createThreadInputProject(t, ctx, db)
	other := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	model := createThreadInputLLMConfig(t, ctx, db)
	execution := &models.Execution{TaskID: task.ID, AgentConfigID: model.ID, Status: models.ExecFailed}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, execution))
	otherTask := createThreadInputTask(t, ctx, db, other.ID)
	otherExecution := &models.Execution{TaskID: otherTask.ID, AgentConfigID: model.ID, Status: models.ExecFailed}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, otherExecution))
	repo := NewChatInputRequestRepo(db)
	now := time.Now().UTC()
	for _, tc := range []struct {
		id, project, status   string
		installation, expired bool
	}{
		{"pending-installation", project.ID, "pending", true, false},
		{"expired-installation", project.ID, "pending", true, true},
		{"answered-installation", project.ID, "resolved", true, false},
		{"old-answered-installation", project.ID, "resolved", true, true},
		{"other-project-installation", other.ID, "pending", true, true},
		{"pending-chat", project.ID, "pending", false, false},
		{"resolved-chat", project.ID, "resolved", false, false},
		{"expired-chat", project.ID, "pending", false, true},
	} {
		payload := `[]`
		if tc.installation {
			payload = `{"kind":"skill_installation","questions":[],"installation":{"manifest":{"identity":{"skill":"fixture"}}}}`
		}
		expires := now.Add(time.Hour)
		if tc.expired {
			expires = now.Add(-time.Hour)
		}
		origin := execution.ID
		if tc.project == other.ID {
			origin = otherExecution.ID
		}
		require.NoError(t, repo.Create(ctx, persistence.ChatInputRequestRecord{ID: tc.id, ProjectID: tc.project, ExecutionID: origin, QuestionsJSON: payload, ExpiresAt: expires}))
		_, err := db.Exec(`UPDATE chat_input_requests SET status=? WHERE id=?`, tc.status, tc.id)
		require.NoError(t, err)
	}
	records, err := repo.ListActiveByProject(ctx, project.ID, now)
	require.NoError(t, err)
	var ids []string
	for _, record := range records {
		ids = append(ids, record.ID)
	}
	// Ordinary Chat expiry semantics stay unchanged. Installation cards remain
	// answerable after expiry, but answered cards no longer load their history.
	require.ElementsMatch(t, []string{"pending-installation", "expired-installation", "pending-chat", "resolved-chat"}, ids)
	old, err := repo.Get(ctx, "old-answered-installation")
	require.NoError(t, err)
	require.NotNil(t, old, "filtering active cards must not delete history")
}

func TestQueuedSteerFallbackClaim(t *testing.T) {
	for _, newer := range []bool{false, true} {
		t.Run(fmt.Sprintf("newer=%t", newer), func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := persistence.WithServerMaintenance(t.Context())
			repo := NewThreadInputRepo(db)
			project := createThreadInputProject(t, ctx, db)
			task := createThreadInputTask(t, ctx, db, project.ID)
			agent := createThreadInputLLMConfig(t, ctx, db)
			executions := NewExecutionRepo(db)
			prior := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: "first"}
			require.NoError(t, executions.Create(ctx, prior))
			require.NoError(t, NewTaskRepo(db, nil).UpdateStatus(ctx, task.ID, models.StatusCompleted))
			input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, RunExecutionID: prior.ID, AgentConfigID: agent.ID, Content: "queued"}
			require.NoError(t, repo.CreateQueued(ctx, input))
			manual := persistence.WithQueueClaimGuard(ctx, input.ID, persistence.QueueClaimGuard{ExpectedTurnID: prior.ID})
			claim := func(ctx context.Context) error {
				return repo.ClaimQueuedForTaskExecution(ctx, input.ID, &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, IsFollowup: true})
			}
			if newer {
				require.NoError(t, executions.Create(ctx, &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: "intervening"}))
				require.ErrorIs(t, claim(manual), persistence.ErrActiveTurnChanged)
				stored, err := repo.GetByID(ctx, input.ID)
				require.NoError(t, err)
				require.Equal(t, models.ThreadInputPending, stored.InputStatus)
				return
			}
			results := make(chan error, 2)
			ready := make(chan struct{})
			for _, c := range []context.Context{ctx, manual} {
				go func() { <-ready; results <- claim(c) }()
			}
			close(ready)
			require.ElementsMatch(t, []error{nil, persistence.ErrInputNotPending}, []error{<-results, <-results})
			all, err := executions.ListByTaskChronological(ctx, task.ID)
			require.NoError(t, err)
			require.Len(t, all, 2)
		})
	}
}

func TestQueuedSteerChatFallbackBlocksConcurrentAutomaticPromotion(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithServerMaintenance(t.Context())
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	agent := createThreadInputLLMConfig(t, ctx, db)
	task := &models.Task{ProjectID: project.ID, Category: models.CategoryChat, Status: models.StatusCompleted, Title: "Previous chat"}
	require.NoError(t, NewTaskRepo(db, nil).Create(ctx, task))
	prior := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: "previous"}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, prior))
	queue := func(message string) string {
		input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, RunExecutionID: prior.ID, AgentConfigID: agent.ID, Content: message}
		require.NoError(t, repo.CreateQueued(ctx, input))
		return input.ID
	}
	first, selected := queue("automatic"), queue("selected")
	claim := func(id string, guard persistence.QueueClaimGuard) error {
		next := &models.Task{ProjectID: project.ID, Category: models.CategoryChat, Status: models.StatusRunning, Title: "Next chat"}
		exec := &models.Execution{AgentConfigID: agent.ID, Status: models.ExecRunning}
		return repo.ClaimQueuedForChatExecution(persistence.WithQueueClaimGuard(ctx, id, guard), id, next, exec, nil, nil, nil)
	}
	require.NoError(t, claim(selected, persistence.QueueClaimGuard{ExpectedTurnID: prior.ID}))
	require.ErrorIs(t, claim(first, persistence.QueueClaimGuard{}), persistence.ErrActiveTurnChanged)
	stored, err := repo.GetByID(ctx, first)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputPending, stored.InputStatus)
}

func TestThreadInputRepo_ChatPromotionPreservesEmailSessions(t *testing.T) {
	const session = "email:alice@example.com:<first@example.com>"
	for _, promotedSession := range []string{"", session} {
		t.Run(fmt.Sprintf("email=%t", promotedSession != ""), func(t *testing.T) {
			ctx := persistence.WithServerMaintenance(t.Context())
			db := testutil.NewTestDB(t)
			repo := NewThreadInputRepo(db)
			project := createThreadInputProject(t, ctx, db)
			agent := createThreadInputLLMConfig(t, ctx, db)
			original := &models.Task{ProjectID: project.ID, Title: "Original", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: "first"}
			require.NoError(t, NewTaskRepo(db, nil).Create(ctx, original))
			require.NoError(t, NewEmailTaskContextRepo(db).Upsert(ctx, &models.EmailTaskContext{TaskID: original.ID, EmailFrom: "alice@example.com", EmailSessionKey: session}))
			turn := &models.Execution{TaskID: original.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: original.Prompt}
			execs := NewExecutionRepo(db)
			require.NoError(t, execs.Create(ctx, turn))
			queue := func(key string) *models.ThreadInput {
				input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, AgentConfigID: agent.ID,
					RunExecutionID: turn.ID, Content: "follow-up", Source: models.TaskOriginWeb, BindActiveTurn: true}
				if key != "" {
					input.Source, input.EmailFrom, input.EmailSessionKey = models.TaskOriginEmail, "alice@example.com", key
				}
				require.NoError(t, repo.CreateQueued(ctx, input))
				return input
			}
			first := queue(promotedSession)
			web, email := queue(""), queue(session)
			// Replies keep their email metadata while following the project turn.
			other := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, AgentConfigID: agent.ID,
				RunExecutionID: turn.ID, Content: "other reply", Source: models.TaskOriginEmail,
				EmailFrom: "alice@example.com", EmailSessionKey: "email:alice@example.com:<other@example.com>"}
			require.NoError(t, repo.CreateQueued(ctx, other))
			// A second email session becomes the latest project turn before promotion.
			const otherSession = "email:alice@example.com:<other@example.com>"
			second := &models.Task{ProjectID: project.ID, Title: "Second", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: "second"}
			require.NoError(t, NewTaskRepo(db, nil).Create(ctx, second))
			require.NoError(t, NewEmailTaskContextRepo(db).Upsert(ctx, &models.EmailTaskContext{TaskID: second.ID, EmailFrom: "alice@example.com", EmailSessionKey: otherSession}))
			secondTurn := &models.Execution{TaskID: second.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: second.Prompt}
			require.NoError(t, execs.Create(ctx, secondTurn))
			laterWeb, laterEmail := queue(""), queue(otherSession)
			remaining := []*models.ThreadInput{web, email, other, laterWeb, laterEmail}
			if promotedSession != "" {
				// Another reply to the promoted thread arrived behind a different project turn.
				reply := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, AgentConfigID: agent.ID,
					RunExecutionID: secondTurn.ID, Content: "later reply", Source: models.TaskOriginEmail,
					EmailFrom: "alice@example.com", EmailSessionKey: promotedSession}
				require.NoError(t, repo.CreateQueued(ctx, reply))
				remaining = append(remaining, reply)
			}
			// ChatSend leaves Source unset for browser submissions.
			for _, source := range []string{"", models.TaskOriginSlack, models.TaskOriginDiscord, models.TaskOriginTelegram, models.TaskOriginX} {
				input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, AgentConfigID: agent.ID,
					Content: "follow-up", Source: source, BindActiveTurn: true}
				require.NoError(t, repo.CreateQueued(ctx, input))
				require.Equal(t, secondTurn.ID, input.RunExecutionID)
				remaining = append(remaining, input)
			}
			require.Equal(t, secondTurn.ID, laterWeb.RunExecutionID)
			require.Equal(t, secondTurn.ID, laterEmail.RunExecutionID)
			require.NoError(t, execs.Complete(ctx, secondTurn.ID, models.ExecCompleted, "done", "", 0, 0))
			require.NoError(t, execs.Complete(ctx, turn.ID, models.ExecCompleted, "done", "", 0, 0))
			task := &models.Task{ProjectID: project.ID, Title: "Promoted", Category: models.CategoryChat, Status: models.StatusRunning, CreatedVia: first.Source}
			next := &models.Execution{AgentConfigID: agent.ID, Status: models.ExecRunning}
			var emailCtx *models.EmailTaskContext
			if promotedSession != "" {
				emailCtx = &models.EmailTaskContext{EmailFrom: first.EmailFrom, EmailSessionKey: first.EmailSessionKey}
			}
			require.NoError(t, repo.ClaimQueuedForChatExecution(ctx, first.ID, task, next, nil, emailCtx, nil))
			for _, input := range remaining {
				stored, err := repo.GetByID(ctx, input.ID)
				require.NoError(t, err)
				require.Equal(t, input.EmailSessionKey, stored.EmailSessionKey)
				require.Equal(t, next.ID, stored.RunExecutionID, "source=%s", input.Source)
				_, err = repo.ConvertQueuedToSteering(ctx, input.ID, next.ID, next.ID)
				require.NoError(t, err)
			}
		})
	}
}

func TestThreadInputRepo_FollowupApproval(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	_, err := db.Exec(`UPDATE tasks SET status='completed' WHERE id=?`, task.ID)
	require.NoError(t, err)
	agent := createThreadInputLLMConfig(t, ctx, db)
	createExec := func() {
		require.NoError(t, NewExecutionRepo(db).Create(ctx, &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: "implement"}))
	}
	createExec()
	alerts := NewAlertRepo(db)
	notify := func(body string) *models.Alert {
		a, err := alerts.CreateIdempotent(ctx, &models.Alert{ProjectID: project.ID, Scope: models.AlertScopeProject, Type: models.AlertCustom, Severity: models.SeverityInfo, SourceTaskID: &task.ID, DecisionState: models.AlertDecisionPending, ProcessingState: models.AlertProcessingUnclaimed, IdempotencyKey: models.AlertFollowupPrefix, Body: body, Title: "Suggestion"})
		require.NoError(t, err)
		return a
	}
	a := notify("fix the issue")
	require.Equal(t, a.ID, notify(a.Body).ID)
	require.Error(t, alerts.SetDecision(ctx, project.ID, a.ID, models.AlertDecisionApproved))
	queue := func(id, body string) error {
		return repo.CreateQueued(ctx, &models.ThreadInput{Scope: models.ThreadInputScopeTask, TaskID: task.ID, ProjectID: project.ID, AgentConfigID: agent.ID, Content: models.FollowupVerification + body, ApprovedAlertID: id, BindActiveTurn: true})
	}
	require.Error(t, queue(a.ID, "different"))
	require.NoError(t, queue(a.ID, a.Body))
	require.Error(t, queue(a.ID, a.Body))
	rejected := notify("rejected")
	require.NoError(t, alerts.SetDecision(ctx, project.ID, rejected.ID, models.AlertDecisionRejected))
	require.Error(t, queue(rejected.ID, rejected.Body))
	second := notify("second finding")
	third := notify("third finding")
	later := notify("later finding")
	merged := notify("merged task")
	first, err := repo.FindOldestQueuedForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, a.FollowupInstructions(), first.Content)
	active := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: first.Content, IsFollowup: true}
	require.NoError(t, repo.ClaimQueuedForTaskExecution(ctx, first.ID, active))
	require.NoError(t, queue(second.ID, second.Body))
	execs := NewExecutionRepo(db)
	require.NoError(t, execs.MarkRunning(ctx, active.ID))
	require.NoError(t, queue(third.ID, third.Body))
	require.Error(t, queue(second.ID, second.Body))
	pending, err := repo.ListPendingForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	require.Equal(t, second.FollowupInstructions(), pending[0].Content)
	require.Equal(t, third.FollowupInstructions(), pending[1].Content)
	require.Equal(t, active.ID, pending[1].RunExecutionID)
	require.NoError(t, execs.Complete(ctx, active.ID, models.ExecCompleted, "done", "", 0, 0))
	require.NoError(t, NewTaskRepo(db, nil).UpdateStatus(ctx, task.ID, models.StatusCompleted))
	createExec() // An unrelated turn also leaves existing approvals available.
	require.NoError(t, queue(later.ID, later.Body))
	_, err = db.Exec(`UPDATE tasks SET merge_status='merged' WHERE id=?`, task.ID)
	require.NoError(t, err)
	require.Error(t, queue(merged.ID, merged.Body))
	require.NoError(t, NewTaskRepo(db, nil).Delete(ctx, task.ID))
	require.Error(t, queue(merged.ID, merged.Body))
}

func TestThreadInputReadScope(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second'); INSERT INTO org_memberships VALUES('second','local-owner','owner')`)
	require.NoError(t, err)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewThreadInputRepo(db)
	project := createThreadInputProject(t, ctx, db)
	task := createThreadInputTask(t, ctx, db, project.ID)
	agent := createThreadInputLLMConfig(t, ctx, db)
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: task.ID, AgentConfigID: agent.ID, Content: "queued"}
	require.NoError(t, repo.CreateQueued(ctx, queued))
	chat := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, AgentConfigID: agent.ID, Content: "chat"}
	require.NoError(t, repo.CreateQueued(ctx, chat))
	running := &models.Task{ProjectID: project.ID, Title: "Steering", Category: models.CategoryActive, Status: models.StatusRunning}
	require.NoError(t, NewTaskRepo(db, nil).Create(ctx, running))
	run := &models.Execution{TaskID: running.ID, AgentConfigID: agent.ID, Status: models.ExecRunning}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, run))
	for _, msg := range []string{"applied", "pending"} {
		input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: running.ID, AgentConfigID: agent.ID, ExpectedTurnID: run.ID, Content: msg}
		require.NoError(t, repo.CreateSteeringForActiveExecution(ctx, input, run.ID))
		if msg == "applied" {
			require.NoError(t, repo.MarkApplied(ctx, input.ID, run.ID, run.ID))
		}
	}
	for _, tc := range []struct {
		name string
		ctx  context.Context
		want int
	}{
		{"missing", t.Context(), 0}, {"foreign", persistence.WithMaintenanceOrg(t.Context(), "second"), 0},
		{"other membership", models.WithPrincipal(t.Context(), models.Principal{OrgID: "second", UserID: models.BootstrapUserID}), 0},
		{"owner", models.WithPrincipal(t.Context(), models.Principal{OrgID: models.DefaultOrgID, UserID: models.BootstrapUserID}), 1},
		{"maintenance", ctx, 1}, {"recovery", persistence.WithServerMaintenance(t.Context()), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			inputs, err := repo.ListPendingForTask(tc.ctx, task.ID)
			require.NoError(t, err)
			require.Len(t, inputs, tc.want)
			inputs, err = repo.ListPendingForChat(tc.ctx, project.ID)
			require.NoError(t, err)
			require.Len(t, inputs, tc.want)
			pending, err := repo.HasPendingSteering(tc.ctx, run.ID)
			require.NoError(t, err)
			require.Equal(t, tc.want > 0, pending)
			inputs, err = repo.ListPendingSteering(tc.ctx, run.ID, run.ID)
			require.NoError(t, err)
			require.Len(t, inputs, tc.want)
			inputs, err = repo.ListAppliedSteeringByExecution(tc.ctx, run.ID)
			require.NoError(t, err)
			require.Len(t, inputs, tc.want)
			ids, err := repo.ListRecoverableQueuedTaskIDs(tc.ctx, 10)
			require.NoError(t, err)
			require.Len(t, ids, tc.want)
			ids, err = repo.ListRecoverableQueuedChatProjectIDsAfter(tc.ctx, "", 10)
			require.NoError(t, err)
			require.Len(t, ids, tc.want)
		})
	}
	foreign := persistence.WithMaintenanceOrg(t.Context(), "second")
	_, err = repo.EditPending(foreign, queued.ID, "overwritten")
	require.ErrorIs(t, err, persistence.ErrInputNotPending)
	_, err = repo.SetEditHold(foreign, queued.ID, true)
	require.ErrorIs(t, err, persistence.ErrInputNotPending)
	_, err = repo.ConvertQueuedToSteering(foreign, queued.ID, run.ID, run.ID)
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	_, err = db.Exec(`UPDATE thread_inputs SET edit_hold=1,edit_hold_until=NULL WHERE id=?`, queued.ID)
	require.NoError(t, err)

	released, err := repo.ReleaseExpiredEditHolds(foreign)
	require.NoError(t, err)
	require.Empty(t, released)
	released, err = repo.ReleaseExpiredEditHolds(ctx)
	require.NoError(t, err)
	require.Len(t, released, 1)
	require.Equal(t, queued.ID, released[0].ID)
	_, err = repo.CloseWorkerSteering(foreign, run.ID)
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	requeued, err := repo.CloseWorkerSteering(ctx, run.ID)
	require.NoError(t, err)
	require.Len(t, requeued, 1)
}

func TestMarkAppliedRequiresInputAccessAndMatchingExecution(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewThreadInputRepo(db)
	task := createThreadInputTask(t, ctx, db, "default")
	other := createRuntimeScheduledTask(t, ctx, NewTaskRepo(db, nil), "default", "Other")
	run := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	unrelated := &models.Execution{TaskID: other.ID, Status: models.ExecRunning}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, run))
	require.NoError(t, NewExecutionRepo(db).Create(ctx, unrelated))
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, Content: "follow-up"}
	require.NoError(t, repo.CreateQueued(ctx, input))
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO org_memberships VALUES('second','local-owner','owner');
 INSERT INTO users(id,username) VALUES('member','member');
 INSERT INTO org_memberships VALUES('default','member','member');
 INSERT INTO project_members VALUES('default','member','viewer')`)
	require.NoError(t, err)
	member := models.WithPrincipal(t.Context(), models.Principal{UserID: "member", OrgID: models.DefaultOrgID})
	for _, denied := range []context.Context{t.Context(), persistence.WithMaintenanceOrg(t.Context(), "second"), models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"}), member} {
		require.ErrorIs(t, repo.MarkApplied(denied, input.ID, run.ID, run.ID), persistence.ErrProjectDenied)
		require.ErrorIs(t, repo.MarkApplied(denied, input.ID, "", ""), persistence.ErrProjectDenied)
	}
	_, err = db.Exec(`DELETE FROM project_members WHERE user_id='member'`)
	require.NoError(t, err)
	require.ErrorIs(t, repo.MarkApplied(member, input.ID, run.ID, run.ID), persistence.ErrProjectDenied)
	require.ErrorIs(t, repo.MarkApplied(ctx, input.ID, unrelated.ID, unrelated.ID), persistence.ErrProjectDenied)
	pending, err := repo.FindOldestQueuedForTask(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, pending)
	require.Equal(t, input.ID, pending.ID)
	_, err = db.Exec(`INSERT INTO project_members VALUES('default','member','editor')`)
	require.NoError(t, err)
	require.NoError(t, repo.MarkApplied(member, input.ID, run.ID, run.ID))
	saved, err := repo.GetByID(ctx, input.ID)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputApplied, saved.InputStatus)
	require.Equal(t, run.ID, saved.RunExecutionID)
}

func TestMarkAppliedPersonalChatMatchesOwnerAndOrganization(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO org_memberships VALUES('second','local-owner','owner');
 INSERT INTO users(id,username) VALUES('other','other');
 INSERT INTO org_memberships VALUES('default','other','member')`)
	require.NoError(t, err)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	repo := NewThreadInputRepo(db)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: models.AllProjectsID, Content: "private"}
	require.NoError(t, repo.CreateQueued(owner, input))
	createRun := func(ctx context.Context, title string) string {
		t.Helper()
		task := &models.Task{ProjectID: models.AllProjectsID, Title: title, Category: models.CategoryChat, Status: models.StatusRunning}
		require.NoError(t, NewTaskRepo(db, nil).Create(ctx, task))
		run := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
		require.NoError(t, NewExecutionRepo(db).Create(ctx, run))
		return run.ID
	}
	for _, p := range []models.Principal{{UserID: "other", OrgID: models.DefaultOrgID}, {UserID: models.BootstrapUserID, OrgID: "second"}} {
		foreign := models.WithPrincipal(t.Context(), p)
		run := createRun(foreign, p.UserID)
		require.ErrorIs(t, repo.MarkApplied(foreign, input.ID, run, run), persistence.ErrProjectDenied)
		require.ErrorIs(t, repo.MarkApplied(owner, input.ID, run, run), persistence.ErrProjectDenied)
	}
	run := createRun(owner, "mine")
	require.NoError(t, repo.MarkApplied(owner, input.ID, run, run))
}

func TestQueuedTaskPromotionRequiresMatchingTaskAndEditAccess(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewThreadInputRepo(db)
	task := createThreadInputTask(t, ctx, db, "default")
	other := createRuntimeScheduledTask(t, ctx, NewTaskRepo(db, nil), "default", "Other")
	model := createThreadInputLLMConfig(t, ctx, db)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, AgentConfigID: model.ID, Content: "private follow-up"}
	require.NoError(t, repo.CreateQueued(ctx, input))
	_, err := db.Exec(`UPDATE tasks SET status='completed' WHERE id=?;
 INSERT INTO organizations VALUES('second','Second');
 INSERT INTO org_memberships VALUES('second','local-owner','owner');
 INSERT INTO users(id,username) VALUES('member','member');
 INSERT INTO org_memberships VALUES('default','member','member');
 INSERT INTO project_members VALUES('default','member','viewer')`, task.ID)
	require.NoError(t, err)
	denied := func(c context.Context, taskID string) {
		t.Helper()
		run := models.Execution{TaskID: taskID, AgentConfigID: model.ID, PromptSent: "unchanged", IsFollowup: true}
		before := run
		require.Error(t, repo.ClaimQueuedForTaskExecution(c, input.ID, &run))
		require.Equal(t, before, run)
		pending, err := repo.FindOldestQueuedForTask(ctx, task.ID)
		require.NoError(t, err)
		require.NotNil(t, pending)
		require.Equal(t, input.ID, pending.ID)
	}
	denied(ctx, other.ID)
	denied(t.Context(), task.ID)
	denied(persistence.WithMaintenanceOrg(t.Context(), "second"), task.ID)
	denied(models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"}), task.ID)
	member := models.WithPrincipal(t.Context(), models.Principal{UserID: "member", OrgID: models.DefaultOrgID})
	denied(member, task.ID)
	_, err = db.Exec(`DELETE FROM project_members WHERE user_id='member'`)
	require.NoError(t, err)
	denied(member, task.ID)
	_, err = db.Exec(`INSERT INTO project_members VALUES('default','member','editor')`)
	require.NoError(t, err)
	run := &models.Execution{TaskID: task.ID, AgentConfigID: model.ID, IsFollowup: true}
	require.NoError(t, repo.ClaimQueuedForTaskExecution(member, input.ID, run))
	require.NotEmpty(t, run.ID)
	require.Equal(t, input.Content, run.PromptSent)
}

func TestProviderSteeringRequiresEditAndMatchingExecution(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewThreadInputRepo(db)
	create := func(task *models.Task) *models.ThreadInput {
		t.Helper()
		run := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
		require.NoError(t, NewExecutionRepo(db).Create(ctx, run))
		input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: task.ID, ExpectedTurnID: run.ID, Content: "instruction"}
		require.NoError(t, repo.CreateSteeringForActiveExecution(ctx, input, run.ID))
		return input
	}
	task := createThreadInputTask(t, ctx, db, "default")
	first := create(task)
	other := create(task)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('member','member');
 INSERT INTO org_memberships VALUES('default','member','member');
 INSERT INTO project_members VALUES('default','member','viewer')`)
	require.NoError(t, err)
	member := models.WithPrincipal(t.Context(), models.Principal{UserID: "member", OrgID: models.DefaultOrgID})
	confirm := func(c context.Context, ids ...string) error {
		return repo.RecordProviderSteering(c, first.RunExecutionID, ids, "steer", "prev", "response", ProviderSteeringAcceptedConfirmed)
	}
	for _, denied := range []context.Context{t.Context(), persistence.WithMaintenanceOrg(t.Context(), "second"), member} {
		require.Error(t, confirm(denied, first.ID))
	}
	_, err = db.Exec(`UPDATE project_members SET role='editor' WHERE user_id='member'`)
	require.NoError(t, err)
	require.ErrorIs(t, confirm(member, first.ID, other.ID), persistence.ErrInputNotPending)
	_, err = db.Exec(`DELETE FROM project_members WHERE user_id='member'`)
	require.NoError(t, err)
	require.ErrorIs(t, confirm(member, first.ID), persistence.ErrInputNotPending)
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM thread_input_provider_steering`).Scan(&count))
	require.Zero(t, count)
	for _, id := range []string{first.ID, other.ID} {
		saved, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, models.ThreadInputPending, saved.InputStatus)
	}
	_, err = db.Exec(`INSERT INTO project_members VALUES('default','member','editor')`)
	require.NoError(t, err)
	require.NoError(t, confirm(member, first.ID))
}

func TestPrivateChatInputRequestVisibility(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES ('second','Second');
 INSERT INTO org_memberships VALUES ('second','local-owner','owner');
 INSERT INTO users(id,username) VALUES('bob','bob');
 INSERT INTO org_memberships VALUES('default','bob','member');
 INSERT INTO tasks(id,title,project_id,category,chat_org_id,chat_owner_user_id) VALUES
 ('a','a','__all_projects__','chat','default','local-owner'),('b','b','__all_projects__','chat','second','local-owner');
 INSERT INTO executions(id,task_id,status) VALUES ('ea','a','completed'),('eb','b','completed')`)
	require.NoError(t, err)
	repo := NewChatInputRequestRepo(db)
	now := time.Now().UTC()
	for org, id := range map[string]string{models.DefaultOrgID: "ea", "second": "eb"} {
		actor := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: org})
		require.NoError(t, repo.Create(actor, persistence.ChatInputRequestRecord{ID: id, ExecutionID: id, ProjectID: models.AllProjectsID, QuestionsJSON: `{"kind":"skill_installation","questions":[]}`, ExpiresAt: now.Add(time.Hour)}))
	}
	check := func(ctx context.Context, want string) {
		t.Helper()
		for _, id := range []string{"ea", "eb"} {
			rec, err := repo.Get(ctx, id)
			require.NoError(t, err)
			require.Equal(t, id == want, rec != nil)
		}
		batch, err := repo.ListByExecutions(ctx, models.AllProjectsID, []string{"ea", "eb"})
		require.NoError(t, err)
		active, err := repo.ListActiveByProject(ctx, models.AllProjectsID, now)
		require.NoError(t, err)
		require.Equal(t, batch, active)
		if want == "" {
			require.Empty(t, batch)
			return
		}
		require.Len(t, batch, 1)
		require.Equal(t, want, batch[0].ExecutionID)
	}
	check(t.Context(), "")
	check(models.WithPrincipal(t.Context(), models.Principal{UserID: "bob", OrgID: models.DefaultOrgID}), "")
	check(models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}), "ea")
	second := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	check(second, "eb")
	_, err = db.Exec(`DELETE FROM org_memberships WHERE org_id='second'`)
	require.NoError(t, err)
	check(second, "")
}

func TestQueuedChatPromotionRequiresMatchingProjectAndEditAccess(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewThreadInputRepo(db)
	model := createThreadInputLLMConfig(t, ctx, db)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: "default", AgentConfigID: model.ID, Content: "private message"}
	require.NoError(t, repo.CreateQueued(ctx, input))
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('member','member');
 INSERT INTO org_memberships VALUES('default','member','member');
 INSERT INTO project_members VALUES('default','member','viewer')`)
	require.NoError(t, err)
	member := models.WithPrincipal(t.Context(), models.Principal{UserID: "member", OrgID: models.DefaultOrgID})
	task := models.Task{ProjectID: input.ProjectID, Category: models.CategoryChat, Status: models.StatusRunning, Title: "Chat"}
	run := models.Execution{AgentConfigID: model.ID, Status: models.ExecRunning}
	denied := func(c context.Context, destination models.Task) {
		t.Helper()
		before, execution := destination, run
		require.ErrorIs(t, repo.ClaimQueuedForChatExecution(c, input.ID, &destination, &execution, nil, nil, nil), persistence.ErrInputNotPending)
		require.Equal(t, before, destination)
		require.Equal(t, run, execution)
		pending, err := repo.FindOldestQueuedForChat(ctx, input.ProjectID)
		require.NoError(t, err)
		require.NotNil(t, pending)
		require.Equal(t, input.ID, pending.ID)
	}
	wrong := task
	wrong.ProjectID = models.AllProjectsID
	denied(ctx, wrong)
	wrong = task
	wrong.Category = models.CategoryActive
	denied(ctx, wrong)
	denied(t.Context(), task)
	denied(persistence.WithMaintenanceOrg(t.Context(), "second"), task)
	denied(member, task)
	_, err = db.Exec(`DELETE FROM project_members WHERE user_id='member'`)
	require.NoError(t, err)
	denied(member, task)
	_, err = db.Exec(`INSERT INTO project_members VALUES('default','member','editor')`)
	require.NoError(t, err)
	require.NoError(t, repo.ClaimQueuedForChatExecution(member, input.ID, &task, &run, nil, nil, nil))
	require.NotEmpty(t, run.ID)
	require.Equal(t, input.Content, run.PromptSent)
	require.Equal(t, input.Content, task.Prompt)
}

func TestQueuedMessageCreationRequiresDestinationEditAccess(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewThreadInputRepo(db)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	task := createThreadInputTask(t, ctx, db, "default")
	other := createThreadInputProject(t, ctx, db)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('member','member');
 INSERT INTO org_memberships VALUES('default','member','member');
 INSERT INTO project_members VALUES('default','member','viewer')`)
	require.NoError(t, err)
	member := models.WithPrincipal(t.Context(), models.Principal{UserID: "member", OrgID: models.DefaultOrgID})
	chat := models.ThreadInput{ProjectID: "default", Scope: models.ThreadInputScopeChat, Content: "chat"}
	followup := models.ThreadInput{ProjectID: "default", TaskID: task.ID, Scope: models.ThreadInputScopeTask, Content: "followup"}
	deny := func(actor context.Context, input models.ThreadInput) {
		t.Helper()
		require.ErrorIs(t, repo.CreateQueued(actor, &input), persistence.ErrProjectDenied)
		require.Empty(t, input.ID)
	}
	for _, input := range []models.ThreadInput{chat, followup} {
		deny(t.Context(), input)
		deny(persistence.WithMaintenanceOrg(t.Context(), "second"), input)
		deny(member, input)
	}
	mismatch := followup
	mismatch.ProjectID = other.ID
	deny(ctx, mismatch)
	mismatch.Scope = models.ThreadInputScopeChat
	deny(ctx, mismatch)
	run := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, run))
	deny(ctx, models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: other.ID, RunExecutionID: run.ID, Content: "wrong run"})
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM thread_inputs`).Scan(&count))
	require.Zero(t, count)
	_, err = db.Exec(`UPDATE project_members SET role='editor' WHERE user_id='member'`)
	require.NoError(t, err)
	require.NoError(t, repo.CreateQueued(member, &chat))
	require.NoError(t, repo.CreateQueued(member, &followup))
	_, err = db.Exec(`DELETE FROM org_memberships WHERE user_id='member'`)
	require.NoError(t, err)
	deny(member, models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: models.AllProjectsID, Content: "private"})
}

func TestSteeringCleanupRequiresExecutionEdit(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewThreadInputRepo(db)
	task := createThreadInputTask(t, ctx, db, "default")
	create := func(providerID string) *models.ThreadInput {
		t.Helper()
		run := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
		require.NoError(t, NewExecutionRepo(db).Create(ctx, run))
		input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: task.ID, ExpectedTurnID: run.ID, Content: "instruction"}
		require.NoError(t, repo.CreateSteeringForActiveExecution(ctx, input, run.ID))
		require.NoError(t, repo.RecordProviderSteering(ctx, run.ID, []string{input.ID}, providerID, "prev", "", ProviderSteeringAcceptedPending))
		return input
	}
	first, other := create("first"), create("other")
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('member','member'); INSERT INTO org_memberships VALUES('default','member','member'); INSERT INTO project_members VALUES('default','member','editor')`)
	require.NoError(t, err)
	member := models.WithPrincipal(t.Context(), models.Principal{UserID: "member"})
	run := first.RunExecutionID
	denied := func(c context.Context, providerIDs, ids []string) {
		t.Helper()
		require.ErrorIs(t, repo.MarkProviderSteeringAmbiguous(c, run, providerIDs), persistence.ErrProjectDenied)
		require.ErrorIs(t, repo.ClearProviderSteering(c, run, providerIDs), persistence.ErrProjectDenied)
		require.ErrorIs(t, repo.RestorePreparedSteering(c, ids, run, "changed"), persistence.ErrProjectDenied)
	}
	for _, c := range []context.Context{t.Context(), persistence.WithMaintenanceOrg(t.Context(), "other")} {
		denied(c, []string{"first"}, []string{first.ID})
	}
	denied(member, []string{"first", "other"}, []string{first.ID, other.ID})
	_, err = db.Exec(`UPDATE project_members SET role='viewer' WHERE user_id='member'`)
	require.NoError(t, err)
	denied(member, []string{"first"}, []string{first.ID})
	for _, input := range []*models.ThreadInput{first, other} {
		saved, err := repo.GetByID(ctx, input.ID)
		require.NoError(t, err)
		require.Equal(t, input.RunExecutionID, saved.ExpectedTurnID)
		var state string
		require.NoError(t, db.QueryRow(`SELECT delivery_state FROM thread_input_provider_steering WHERE thread_input_id=?`, input.ID).Scan(&state))
		require.Equal(t, ProviderSteeringAcceptedPending, state)
	}
}

func TestInstallationContinuationWaitsOnlyForSameWorkspaceChat(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	_, err := db.Exec(`INSERT INTO organizations VALUES ('second','Second');
		INSERT INTO org_memberships VALUES ('second','local-owner','owner');
		INSERT INTO users(id,username) VALUES('bob','bob');
		INSERT INTO org_memberships VALUES('default','bob','member');
		INSERT INTO tasks(id,title,project_id,category,chat_org_id,chat_owner_user_id) VALUES
		('original','a','__all_projects__','chat','default','local-owner'),
		('same','b','__all_projects__','chat','default','local-owner'),
		('bob','c','__all_projects__','chat','default','bob'),
		('second','d','__all_projects__','chat','second','local-owner');
		INSERT INTO executions(id,task_id,status) VALUES ('original','original','completed'),
		('same','same','queued'),('bob','bob','running'),('second','second','running')`)
	require.NoError(t, err)
	repo := NewChatInputRequestRepo(db)
	question := persistence.ChatInputRequestRecord{ID: "installation", ProjectID: models.AllProjectsID, ExecutionID: "original", ExpiresAt: time.Now().Add(time.Hour), QuestionsJSON: `{"kind":"skill_installation","questions":[],"installation":{"manifest":{"identity":{"skill":"fixture"}}}}`}
	require.NoError(t, repo.Create(ctx, question))
	_, err = repo.Resolve(ctx, question.ID, question.ProjectID, `[{"question_id":"install","label":"Install dependencies"}]`)
	require.NoError(t, err)
	claim := func() *persistence.ChatInputRequestRecord {
		t.Helper()
		answer, err := repo.ClaimInstallationAnswer(ctx, question.ID, question.ProjectID, true)
		require.NoError(t, err)
		return answer
	}
	require.Nil(t, claim())
	_, err = db.Exec(`UPDATE executions SET status='running' WHERE id='same'`)
	require.NoError(t, err)
	require.Nil(t, claim())
	_, err = db.Exec(`UPDATE executions SET status='completed' WHERE id='same'`)
	require.NoError(t, err)
	require.NotNil(t, claim(), "other users and organizations must not block this chat")
	require.Nil(t, claim(), "the answer can only be claimed once")
}

func TestChatQuestionWritesRequireConversationEdit(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
		INSERT INTO org_memberships VALUES('second','local-owner','owner');
		INSERT INTO users(id,username) VALUES('bob','bob');
		INSERT INTO org_memberships VALUES('default','bob','member');
		INSERT INTO project_members VALUES('default','bob','viewer');
		INSERT INTO tasks(id,title,project_id,category,chat_org_id,chat_owner_user_id) VALUES
		('private','Private','__all_projects__','chat','default','local-owner'),
		('shared','Shared','default','chat','default','');
		INSERT INTO executions(id,task_id,status) VALUES ('private','private','completed'),('shared','shared','completed')`)
	require.NoError(t, err)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	denied := []context.Context{t.Context(), persistence.WithMaintenanceOrg(t.Context(), "second"),
		models.WithPrincipal(t.Context(), models.Principal{UserID: "bob"}),
		models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})}
	repo := NewChatInputRequestRepo(db)
	for id, project := range map[string]string{"private": models.AllProjectsID, "shared": "default"} {
		t.Run(id, func(t *testing.T) {
			q := persistence.ChatInputRequestRecord{ID: id, ProjectID: project, ExecutionID: id, ExpiresAt: time.Now().Add(time.Hour), QuestionsJSON: `{"kind":"skill_installation","questions":[],"installation":{}}`}
			require.NoError(t, repo.Create(owner, q))
			const answer = `[{"question_id":"install","label":"Install dependencies"}]`
			for _, c := range denied {
				got, err := repo.Resolve(c, id, project, answer)
				require.Error(t, err)
				require.Nil(t, got)
			}
			pending, err := repo.Get(owner, id)
			require.NoError(t, err)
			require.Equal(t, persistence.ChatInputRequestPending, pending.Status)
			_, err = repo.Resolve(owner, id, project, answer)
			require.NoError(t, err)
			for _, c := range denied {
				for _, resume := range []bool{false, true} {
					got, err := repo.ClaimInstallationAnswer(c, id, project, resume)
					require.Error(t, err)
					require.Nil(t, got)
				}
			}
			claimed, err := repo.ClaimInstallationAnswer(owner, id, project, true)
			require.NoError(t, err)
			require.NotNil(t, claimed)
			_, meta, err := claimed.DecodeQuestions()
			require.NoError(t, err)
			run := meta.ContinuationExecutionID
			require.NoError(t, repo.SaveInstallationContinuationResult(owner, id, run, "saved"))
			for _, c := range denied {
				require.Error(t, repo.SaveInstallationContinuationResult(c, id, run, "replacement"))
			}
			var result string
			require.NoError(t, db.QueryRow(`SELECT json_extract(questions_json,'$.installation.result') FROM chat_input_requests WHERE id=?`, id).Scan(&result))
			require.Equal(t, "saved", result)
		})
	}
}
