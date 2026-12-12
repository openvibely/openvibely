package handler

// Tests for the ChatPendingInputs and TaskThreadPendingInputs endpoints.
//
// These endpoints are called on SSE reconnect (e.g. Chrome tab blur/refocus) to
// reconcile the #pending-thread-inputs container. The server-side query must exclude
// prepared/in-flight steering rows (expected_turn_id=NULL, input_mode=steering,
// input_status=pending) so that stale "Steering pending" rows are removed from the
// UI without requiring a manual page refresh.

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// Chat surface
// ---------------------------------------------------------------------------

func TestChatPendingInputs_NoPendingInputs(t *testing.T) {
	tc := NewStoreTestContext(t)
	p := tc.CreateProject().Build()

	rec := tc.HTTP().Get("/chat/pending-inputs?project_id=" + p.ID).Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	body := rec.Body.String()
	// Container should be present even when empty so HTMX outerHTML swap works.
	if !strings.Contains(body, `id="pending-thread-inputs"`) {
		t.Errorf("expected #pending-thread-inputs in response, got: %q", body)
	}
}

func TestChatPendingInputs_ExcludesPreparedInFlightSteering(t *testing.T) {
	// Regression: prepared/in-flight steering (expected_turn_id=NULL) must NOT appear
	// in the pending-inputs fragment returned on reconnect. The steering row was
	// already consumed by the provider; showing it again would be a stale ghost.
	tc := NewStoreTestContext(t)
	ctx := context.Background()
	p := tc.CreateProject().Build()
	// Chat steering requires a chat-category task (exec must join a chat task).
	task := tc.CreateTask(p.ID).WithCategory(models.CategoryChat).Build()

	agent, _ := tc.llmConfigRepo.GetDefault(ctx)
	if agent == nil {
		t.Skip("no default agent configured")
	}

	// Create a synthetic active execution backed by the chat task.
	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "active",
	}
	if err := tc.execRepo.Create(ctx, exec); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	// Create a valid pending steering row.
	steering := &models.ThreadInput{
		Scope:          models.ThreadInputScopeChat,
		ProjectID:      p.ID,
		InputMode:      models.ThreadInputModeSteering,
		InputStatus:    models.ThreadInputPending,
		RunExecutionID: exec.ID,
		TurnID:         exec.ID,
		ExpectedTurnID: exec.ID,
		Content:        "valid-steer",
	}
	if err := tc.handler.threadInputRepo.CreateSteeringForActiveExecution(ctx, steering, exec.ID); err != nil {
		t.Fatalf("create steering: %v", err)
	}

	// Simulate prepare (two-phase consumption): clears expected_turn_id → NULL.
	if _, err := tc.handler.threadInputRepo.PreparePendingSteering(ctx, exec.ID, exec.ID); err != nil {
		t.Fatalf("prepare steering: %v", err)
	}

	rec := tc.HTTP().Get("/chat/pending-inputs?project_id=" + p.ID).Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	body := rec.Body.String()
	if strings.Contains(body, "valid-steer") {
		t.Errorf("prepared/in-flight steering row must be excluded from pending-inputs fragment, got: %q", body)
	}
}

func TestChatPendingInputs_IncludesValidPendingSteering(t *testing.T) {
	// A steering row that has NOT been prepared yet (expected_turn_id still set)
	// should appear in the pending-inputs fragment.
	tc := NewStoreTestContext(t)
	ctx := context.Background()
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).WithCategory(models.CategoryChat).Build()

	agent, _ := tc.llmConfigRepo.GetDefault(ctx)
	if agent == nil {
		t.Skip("no default agent configured")
	}

	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "active",
	}
	if err := tc.execRepo.Create(ctx, exec); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	steering := &models.ThreadInput{
		Scope:               models.ThreadInputScopeChat,
		ProjectID:           p.ID,
		InputMode:           models.ThreadInputModeSteering,
		InputStatus:         models.ThreadInputPending,
		RunExecutionID:      exec.ID,
		TurnID:              exec.ID,
		ExpectedTurnID:      exec.ID,
		Content:             "unprepared-steer",
		AttachmentSessionID: "chat-steering-session",
	}
	if err := tc.handler.threadInputRepo.CreateSteeringForActiveExecution(ctx, steering, exec.ID); err != nil {
		t.Fatalf("create steering: %v", err)
	}

	rec := tc.HTTP().Get("/chat/pending-inputs?project_id=" + p.ID).Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	body := rec.Body.String()
	if !strings.Contains(body, "unprepared-steer") {
		t.Errorf("valid (unprepared) pending steering must appear in pending-inputs fragment, got: %q", body)
	}
	if !strings.Contains(body, "Attachments included") || !strings.Contains(body, `aria-label="Attachments included with this steering instruction"`) {
		t.Errorf("pending steering with attachments must show attachment indicator, got: %q", body)
	}
}

func TestChatPendingInputs_IncludesQueuedInput(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := context.Background()
	p := tc.CreateProject().Build()

	queued := &models.ThreadInput{
		Scope:       models.ThreadInputScopeChat,
		ProjectID:   p.ID,
		InputMode:   models.ThreadInputModeQueued,
		InputStatus: models.ThreadInputPending,
		Content:     "queued-chat-msg",
	}
	if err := tc.handler.threadInputRepo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("create queued: %v", err)
	}

	rec := tc.HTTP().Get("/chat/pending-inputs?project_id=" + p.ID).Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	body := rec.Body.String()
	if !strings.Contains(body, "queued-chat-msg") {
		t.Errorf("queued input must appear in pending-inputs fragment, got: %q", body)
	}
}

// ---------------------------------------------------------------------------
// Task thread surface
// ---------------------------------------------------------------------------

func TestTaskThreadPendingInputs_NoPendingInputs(t *testing.T) {
	tc := NewStoreTestContext(t)
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()

	rec := tc.HTTP().Get("/tasks/" + task.ID + "/thread/pending-inputs").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	body := rec.Body.String()
	if !strings.Contains(body, `id="pending-thread-inputs"`) {
		t.Errorf("expected #pending-thread-inputs in response, got: %q", body)
	}
}

func TestTaskThreadPendingInputs_QueryFailureIsServerError(t *testing.T) {
	tc := NewStoreTestContext(t)
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()
	if err := tc.stores.Close(); err != nil {
		t.Fatalf("close test database: %v", err)
	}

	rec := tc.HTTP().Get("/tasks/" + task.ID + "/thread/pending-inputs").Execute()
	tc.Assert(rec).StatusCode(http.StatusInternalServerError)
	if strings.Contains(rec.Body.String(), `id="pending-thread-inputs"`) {
		t.Fatalf("query failure returned an empty pending-input fragment: %q", rec.Body.String())
	}
}

func TestTaskThreadPendingInputs_ExcludesPreparedInFlightSteering(t *testing.T) {
	// Regression: prepared/in-flight steering must not appear in the fragment.
	tc := NewStoreTestContext(t)
	ctx := context.Background()
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()

	agent, _ := tc.llmConfigRepo.GetDefault(ctx)
	if agent == nil {
		t.Skip("no default agent configured")
	}

	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "active",
	}
	if err := tc.execRepo.Create(ctx, exec); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	steering := &models.ThreadInput{
		Scope:          models.ThreadInputScopeTask,
		ProjectID:      p.ID,
		TaskID:         task.ID,
		InputMode:      models.ThreadInputModeSteering,
		InputStatus:    models.ThreadInputPending,
		RunExecutionID: exec.ID,
		TurnID:         exec.ID,
		ExpectedTurnID: exec.ID,
		Content:        "task-valid-steer",
	}
	if err := tc.handler.threadInputRepo.CreateSteeringForActiveExecution(ctx, steering, exec.ID); err != nil {
		t.Fatalf("create steering: %v", err)
	}

	if _, err := tc.handler.threadInputRepo.PreparePendingSteering(ctx, exec.ID, exec.ID); err != nil {
		t.Fatalf("prepare steering: %v", err)
	}

	rec := tc.HTTP().Get("/tasks/" + task.ID + "/thread/pending-inputs").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	body := rec.Body.String()
	if strings.Contains(body, "task-valid-steer") {
		t.Errorf("prepared/in-flight steering row must be excluded from task pending-inputs fragment, got: %q", body)
	}
}

func TestTaskThreadPendingInputs_IncludesValidPendingSteering(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := context.Background()
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()

	agent, _ := tc.llmConfigRepo.GetDefault(ctx)
	if agent == nil {
		t.Skip("no default agent configured")
	}

	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "active",
	}
	if err := tc.execRepo.Create(ctx, exec); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	steering := &models.ThreadInput{
		Scope:               models.ThreadInputScopeTask,
		ProjectID:           p.ID,
		TaskID:              task.ID,
		InputMode:           models.ThreadInputModeSteering,
		InputStatus:         models.ThreadInputPending,
		RunExecutionID:      exec.ID,
		TurnID:              exec.ID,
		ExpectedTurnID:      exec.ID,
		Content:             "task-unprepared-steer",
		AttachmentSessionID: "task-steering-session",
	}
	if err := tc.handler.threadInputRepo.CreateSteeringForActiveExecution(ctx, steering, exec.ID); err != nil {
		t.Fatalf("create steering: %v", err)
	}

	rec := tc.HTTP().Get("/tasks/" + task.ID + "/thread/pending-inputs").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	body := rec.Body.String()
	if !strings.Contains(body, "task-unprepared-steer") {
		t.Errorf("valid (unprepared) pending steering must appear in task pending-inputs fragment, got: %q", body)
	}
	if !strings.Contains(body, "Attachments included") || !strings.Contains(body, `aria-label="Attachments included with this steering instruction"`) {
		t.Errorf("task pending steering with attachments must show attachment indicator, got: %q", body)
	}
}

func TestTaskThreadPendingInputs_IncludesQueuedInput(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := context.Background()
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()

	queued := &models.ThreadInput{
		Scope:       models.ThreadInputScopeTask,
		ProjectID:   p.ID,
		TaskID:      task.ID,
		InputMode:   models.ThreadInputModeQueued,
		InputStatus: models.ThreadInputPending,
		Content:     "queued-task-msg",
	}
	if err := tc.handler.threadInputRepo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("create queued: %v", err)
	}

	rec := tc.HTTP().Get("/tasks/" + task.ID + "/thread/pending-inputs").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	body := rec.Body.String()
	if !strings.Contains(body, "queued-task-msg") {
		t.Errorf("queued input must appear in task pending-inputs fragment, got: %q", body)
	}
	if !strings.Contains(body, `data-task-id="`+task.ID+`"`) {
		t.Errorf("task pending-inputs fragment must carry task id on container and rows, got: %q", body)
	}
}

func TestTaskThreadQueuedInputSteer_ResponseCarriesTaskID(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := context.Background()
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).WithStatus(models.StatusRunning).Build()
	agent, _ := tc.llmConfigRepo.GetDefault(ctx)
	if agent == nil {
		t.Skip("no default agent configured")
	}
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	require.NoError(t, tc.execRepo.Create(ctx, exec))
	queued := &models.ThreadInput{
		Scope:               models.ThreadInputScopeTask,
		ProjectID:           p.ID,
		TaskID:              task.ID,
		RunExecutionID:      exec.ID,
		InputMode:           models.ThreadInputModeQueued,
		InputStatus:         models.ThreadInputPending,
		ExpectedTurnID:      exec.ID,
		Content:             "convert me",
		AttachmentSessionID: "task-convert-session",
	}
	require.NoError(t, tc.handler.threadInputRepo.CreateQueued(ctx, queued))

	rec := tc.HTMX().Post("/tasks/" + task.ID + "/thread/queued/" + queued.ID + "/steer?expected_turn_id=" + exec.ID).Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	body := rec.Body.String()
	if !strings.Contains(body, `data-task-id="`+task.ID+`"`) || !strings.Contains(body, `data-thread-input-id="`+queued.ID+`"`) {
		t.Fatalf("task queued-to-steering response must carry task/input identity, got: %q", body)
	}
	if !strings.Contains(body, "Attachments included") || !strings.Contains(body, `aria-label="Attachments included with this steering instruction"`) {
		t.Fatalf("task queued-to-steering response must show attachment indicator, got: %q", body)
	}
	stored, err := tc.handler.threadInputRepo.GetByID(ctx, queued.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	if stored.InputMode != models.ThreadInputModeSteering || stored.AttachmentSessionID != "task-convert-session" {
		t.Fatalf("converted task row = %#v, want steering with attachment session", stored)
	}
}

func TestTaskThreadQueuedInputSteerRejectsStaleClientTurnWithoutMutation(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := context.Background()
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).WithStatus(models.StatusRunning).Build()
	agent, _ := tc.llmConfigRepo.GetDefault(ctx)
	if agent == nil {
		t.Skip("no default agent configured")
	}
	current := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "current turn"}
	require.NoError(t, tc.execRepo.Create(ctx, current))
	queued := &models.ThreadInput{
		Scope:          models.ThreadInputScopeTask,
		ProjectID:      p.ID,
		TaskID:         task.ID,
		RunExecutionID: current.ID, // This row may have been retargeted after the client observed the prior turn.
		InputMode:      models.ThreadInputModeQueued,
		InputStatus:    models.ThreadInputPending,
		Content:        "keep queued",
	}
	require.NoError(t, tc.handler.threadInputRepo.CreateQueued(ctx, queued))

	rec := tc.HTMX().Post("/tasks/" + task.ID + "/thread/queued/" + queued.ID + "/steer").WithForm(url.Values{"expected_turn_id": {"stale-turn"}}).Execute()
	tc.Assert(rec).StatusCode(http.StatusConflict)
	stored, err := tc.handler.threadInputRepo.GetByID(ctx, queued.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, models.ThreadInputModeQueued, stored.InputMode)
	require.Equal(t, models.ThreadInputPending, stored.InputStatus)
	require.Equal(t, current.ID, stored.RunExecutionID)
}

func TestTaskThreadPendingInputs_SteerEndpointUsesTaskID(t *testing.T) {
	// Ensures the generated Steer button href uses the task ID so converted-queued
	// rows can be promoted through the correct /tasks/:taskId/thread/queued/:id/steer path.
	tc := NewStoreTestContext(t)
	ctx := context.Background()
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).WithStatus(models.StatusRunning).Build()
	agent, err := tc.llmConfigRepo.GetDefault(ctx)
	require.NoError(t, err)
	require.NotNil(t, agent)
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	require.NoError(t, tc.execRepo.Create(ctx, exec))

	queued := &models.ThreadInput{
		Scope:          models.ThreadInputScopeTask,
		ProjectID:      p.ID,
		TaskID:         task.ID,
		RunExecutionID: exec.ID,
		InputMode:      models.ThreadInputModeQueued,
		InputStatus:    models.ThreadInputPending,
		Content:        "steer-endpoint-check",
	}
	if err := tc.handler.threadInputRepo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("create queued: %v", err)
	}

	rec := tc.HTTP().Get("/tasks/" + task.ID + "/thread/pending-inputs?reconnect=1").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	require.Equal(t, exec.ID, rec.Header().Get("X-Active-Turn-ID"))
	body := rec.Body.String()
	expectedPath := "/tasks/" + task.ID + "/thread/queued/" + queued.ID + "/steer?expected_turn_id=" + exec.ID
	if !strings.Contains(body, expectedPath) {
		t.Errorf("task pending-inputs fragment must contain steer endpoint %q, got: %q", expectedPath, body)
	}
}

func TestChatPendingInputs_SharedRowsAndProjectIsolation(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := context.Background()
	project := tc.CreateProject().Build()
	foreign := tc.CreateProject().Build()
	agent, err := tc.llmConfigRepo.GetDefault(ctx)
	require.NoError(t, err)
	require.NotNil(t, agent)
	for _, p := range []models.Project{*project, *foreign} {
		task := tc.CreateTask(p.ID).WithCategory(models.CategoryChat).Build()
		execution := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
		require.NoError(t, tc.execRepo.Create(ctx, execution))
		for _, mode := range []models.ThreadInputMode{models.ThreadInputModeQueued, models.ThreadInputModeSteering} {
			for _, attachments := range []bool{false, true} {
				input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: p.ID, InputMode: mode, InputStatus: models.ThreadInputPending, Content: fmt.Sprintf("%s %s %t <preview>", p.ID, mode, attachments)}
				if attachments {
					input.AttachmentSessionID = "attachment-session"
				}
				if mode == models.ThreadInputModeQueued {
					require.NoError(t, tc.handler.threadInputRepo.CreateQueued(ctx, input))
				} else {
					input.RunExecutionID = execution.ID
					input.TurnID = execution.ID
					input.ExpectedTurnID = execution.ID
					require.NoError(t, tc.handler.threadInputRepo.CreateSteeringForActiveExecution(ctx, input, execution.ID))
				}
			}
		}
	}
	inputs, err := tc.handler.threadInputRepo.ListPendingForChat(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, inputs, 4)
	var expected bytes.Buffer
	// Match the auth-off context supplied by the HTTP renderer.
	renderCtx := templateui.WithMessageAuthors(ctx, false)
	require.NoError(t, components.ChatComposerQueuedInputRows(inputs, func(input models.ThreadInput) string { return "/chat/queued/" + input.ID + "/steer" }).Render(renderCtx, &expected))
	for i := 0; i < 2; i++ {
		rec := tc.HTTP().Get("/chat/pending-inputs?project_id=" + project.ID).Execute()
		tc.Assert(rec).StatusCode(http.StatusOK)
		require.Equal(t, expected.String(), rec.Body.String())
		require.NotContains(t, rec.Body.String(), `>User</span>`)
		require.NotContains(t, rec.Body.String(), "User · Steering pending")
		require.NotContains(t, rec.Body.String(), foreign.ID)
		for _, input := range inputs {
			require.Equal(t, 1, strings.Count(rec.Body.String(), `id="thread-input-`+input.ID+`"`))
		}
	}
}
