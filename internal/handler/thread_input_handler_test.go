package handler

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/stretchr/testify/require"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
)

// threadInputRepo uses the same stores as the test handler.

func TestCancelThreadInput_NonExistentID(t *testing.T) {
	tc := NewStoreTestContext(t)
	// CancelPending on a missing ID returns ErrInputNotPending.
	// Handler should return 200 with the hidden-row fragment so HTMX removes
	// the stale composer row rather than leaving it stuck.
	rec := tc.HTTP().Post("/thread-inputs/nonexistent-input/cancel").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	if got := rec.Header().Get(threadInputMutationStatusHeader); got != "not_pending" {
		t.Fatalf("cancel of non-existent row status header = %q, want not_pending", got)
	}
	if !strings.Contains(rec.Body.String(), `id="thread-input-nonexistent-input"`) {
		t.Error("cancel of non-existent row should return the hidden-row fragment for stale UI cleanup")
	}
}

func TestCancelThreadInput_SuccessReportsCancelled(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := targetOwnerContext(t)
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()
	queued := &models.ThreadInput{
		Scope:       models.ThreadInputScopeTask,
		ProjectID:   p.ID,
		TaskID:      task.ID,
		InputMode:   models.ThreadInputModeQueued,
		InputStatus: models.ThreadInputPending,
		Content:     "cancel me",
	}
	if err := tc.handler.threadInputRepo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("create queued input: %v", err)
	}

	rec := tc.HTTP().Post("/thread-inputs/" + queued.ID + "/cancel").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	if got := rec.Header().Get(threadInputMutationStatusHeader); got != "cancelled" {
		t.Fatalf("successful cancel status header = %q, want cancelled", got)
	}
	stored, err := tc.handler.threadInputRepo.GetByID(ctx, queued.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored == nil || stored.InputStatus != models.ThreadInputCancelled {
		t.Fatalf("stored input = %#v, want cancelled", stored)
	}
}

func TestCancelThreadInput_AlreadyAppliedReturnsRemovedRow(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := targetOwnerContext(t)
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()

	agent, _ := tc.llmConfigRepo.GetDefault(ctx)
	if agent == nil {
		t.Skip("no default agent configured")
	}

	// Create an active execution so we can create a queued input.
	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: agent.ID,
		Status:        models.ExecRunning,
		PromptSent:    "active run",
	}
	if err := tc.execRepo.Create(ctx, exec); err != nil {
		t.Fatalf("create execution: %v", err)
	}

	queued := &models.ThreadInput{
		Scope:     models.ThreadInputScopeTask,
		ProjectID: p.ID,
		TaskID:    task.ID,
		InputMode: models.ThreadInputModeQueued,
		Content:   "pending follow-up",
	}
	if err := tc.handler.threadInputRepo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("create queued input: %v", err)
	}
	if err := tc.handler.threadInputRepo.MarkApplied(ctx, queued.ID, exec.ID, exec.ID); err != nil {
		t.Fatalf("mark applied: %v", err)
	}
	stored, err := tc.handler.threadInputRepo.GetByID(ctx, queued.ID)
	if err != nil {
		t.Fatalf("load applied input: %v", err)
	}
	if stored == nil || stored.InputStatus != models.ThreadInputApplied {
		t.Fatalf("stored input before cancellation = %#v, want applied", stored)
	}

	// Now cancel should return 200 with the hidden-row fragment (row already consumed).
	rec := tc.HTTP().Post("/thread-inputs/" + queued.ID + "/cancel").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	if got := rec.Header().Get(threadInputMutationStatusHeader); got != "not_pending" {
		t.Fatalf("cancel of already-applied row status header = %q, want not_pending", got)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="thread-input-`+queued.ID) {
		t.Errorf("cancel of already-applied row should return the hidden-row fragment for UI cleanup, body=%q", body)
	}
}

func TestCancelThreadInput_PreparedSteeringReturnsRemovedRow(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := targetOwnerContext(t)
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
		PromptSent:    "active run",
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
		Content:        "rebase against main",
	}
	if err := tc.handler.threadInputRepo.CreateSteeringForActiveExecution(ctx, steering, exec.ID); err != nil {
		t.Fatalf("create steering: %v", err)
	}

	// Prepare the steering row (simulates what PreparePendingTextSteering does: clears expected_turn_id).
	prepared, err := tc.handler.threadInputRepo.PreparePendingSteering(ctx, exec.ID, exec.ID)
	if err != nil || len(prepared) == 0 {
		t.Fatalf("prepare steering: err=%v rows=%d", err, len(prepared))
	}

	// The prepared/in-flight row is protected from cancellation in the DB.
	// The handler should still return 200 with the hidden-row fragment so
	// any stale UI entry is removed from the composer.
	rec := tc.HTTP().Post("/thread-inputs/" + steering.ID + "/cancel").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	if got := rec.Header().Get(threadInputMutationStatusHeader); got != "not_pending" {
		t.Fatalf("cancel of prepared steering status header = %q, want not_pending", got)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `id="thread-input-`+steering.ID) {
		t.Errorf("cancel of in-flight prepared steering should return hidden-row fragment for UI cleanup, body=%q", body)
	}

	// Verify the DB row is still pending (DB protection is intact).
	stored, err := tc.handler.threadInputRepo.GetByID(ctx, steering.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored == nil || stored.InputStatus != models.ThreadInputPending {
		t.Errorf("DB row should remain pending (in-flight protection intact), got %#v", stored)
	}
}

func TestChatQueuedInputSteer_WithAttachmentsShowsSteeringAttachmentIndicator(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := targetOwnerContext(t)
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).WithCategory(models.CategoryChat).Build()
	agent, _ := tc.llmConfigRepo.GetDefault(ctx)
	if agent == nil {
		t.Skip("no default agent configured")
	}
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	if err := tc.execRepo.Create(ctx, exec); err != nil {
		t.Fatalf("create execution: %v", err)
	}
	queued := &models.ThreadInput{
		Scope:               models.ThreadInputScopeChat,
		ProjectID:           p.ID,
		RunExecutionID:      exec.ID,
		InputMode:           models.ThreadInputModeQueued,
		InputStatus:         models.ThreadInputPending,
		Content:             "convert attached queued chat",
		AttachmentSessionID: "chat-convert-session",
	}
	if err := tc.handler.threadInputRepo.CreateQueued(ctx, queued); err != nil {
		t.Fatalf("create queued input: %v", err)
	}

	rec := tc.HTMX().Post("/chat/queued/" + queued.ID + "/steer").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	body := rec.Body.String()
	if !strings.Contains(body, "Steering pending") || !strings.Contains(body, "Attachments included") || !strings.Contains(body, `aria-label="Attachments included with this steering instruction"`) {
		t.Fatalf("converted chat queued row should show steering attachment indicator, got: %q", body)
	}
	stored, err := tc.handler.threadInputRepo.GetByID(ctx, queued.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if stored == nil || stored.InputMode != models.ThreadInputModeSteering || stored.AttachmentSessionID != "chat-convert-session" {
		t.Fatalf("converted row = %#v, want steering with attachment session", stored)
	}
}

func TestPublishThreadInputCancelledEvent_NilInput(t *testing.T) {
	tc := NewStoreTestContext(t)
	// publishThreadInputCancelledEvent with nil input is a no-op; call it to exercise the nil guard.
	tc.handler.publishThreadInputCancelledEvent(nil, "")
}

func TestEditThreadInput(t *testing.T) {
	for _, scope := range []models.ThreadInputScope{models.ThreadInputScopeTask, models.ThreadInputScopeChat} {
		t.Run(string(scope), func(t *testing.T) {
			tc := NewStoreTestContext(t)
			ctx := targetOwnerContext(t)
			p := tc.CreateProject().Build()
			task := tc.CreateTask(p.ID).Build()
			input := &models.ThreadInput{Scope: scope, ProjectID: p.ID, TaskID: task.ID, Content: "original"}
			require.NoError(t, tc.handler.threadInputRepo.CreateQueued(ctx, input))
			tc.handler.broadcaster = events.NewBroadcaster()
			sub, err := tc.handler.broadcaster.Subscribe()
			require.NoError(t, err)
			defer tc.handler.broadcaster.Unsubscribe(sub)
			endpoint := "/thread-inputs/" + input.ID + "/edit"
			rec := tc.HTTP().Post(endpoint).WithForm(url.Values{"content": {"  revised\nmessage  "}}).Execute()
			tc.Assert(rec).StatusCode(http.StatusOK)
			stored, err := tc.handler.threadInputRepo.GetByID(ctx, input.ID)
			require.NoError(t, err)
			require.Equal(t, "revised\nmessage", stored.Content)
			if scope == models.ThreadInputScopeTask {
				select {
				case event := <-sub:
					require.Equal(t, events.TaskEvent{Type: events.TaskThreadInputEdited, ActorUserID: models.BootstrapUserID, Message: stored.Content, ProjectID: p.ID, TaskID: task.ID, PendingInputID: input.ID}, event)
				case <-time.After(time.Second):
					t.Fatal("missing edit notification")
				}
			}
			require.Equal(t, input.QueuePosition, stored.QueuePosition)
			require.Equal(t, models.ThreadInputPending, stored.InputStatus)
			require.Equal(t, input.AttachmentSessionID, stored.AttachmentSessionID)
			rec = tc.HTTP().Post(endpoint).WithForm(url.Values{"content": {" \n "}}).Execute()
			tc.Assert(rec).StatusCode(http.StatusBadRequest)
			_, err = tc.handler.threadInputRepo.CancelPending(ctx, input.ID)
			require.NoError(t, err)
			rec = tc.HTTP().Post(endpoint).WithForm(url.Values{"content": {"too late"}}).Execute()
			tc.Assert(rec).StatusCode(http.StatusConflict)
			stored, err = tc.handler.threadInputRepo.GetByID(ctx, input.ID)
			require.NoError(t, err)
			require.Equal(t, "revised\nmessage", stored.Content)
		})
	}
}

func TestEditThreadInputSteeringConsumptionGuard(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := targetOwnerContext(t)
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()
	agent, err := tc.llmConfigRepo.GetDefault(ctx)
	require.NoError(t, err)
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "active"}
	require.NoError(t, tc.execRepo.Create(ctx, exec))
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: p.ID, TaskID: task.ID, Content: "original", RunExecutionID: exec.ID, TurnID: exec.ID, ExpectedTurnID: exec.ID}
	require.NoError(t, tc.handler.threadInputRepo.CreateSteeringForActiveExecution(ctx, input, exec.ID))
	endpoint := "/thread-inputs/" + input.ID + "/edit"
	holdEndpoint := "/thread-inputs/" + input.ID + "/edit-hold"
	tc.Assert(tc.HTTP().Post(holdEndpoint).Execute()).StatusCode(http.StatusOK)
	held, holdErr := tc.handler.threadInputRepo.PreparePendingSteering(ctx, exec.ID, exec.ID)
	require.NoError(t, holdErr)
	require.Empty(t, held)
	tc.Assert(tc.HTTP().Post(holdEndpoint).WithForm(url.Values{"hold": {"false"}}).Execute()).StatusCode(http.StatusOK)
	rec := tc.HTTP().Post(endpoint).WithForm(url.Values{"content": {"revised steering"}}).Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	prepared, err := tc.handler.threadInputRepo.PreparePendingSteering(ctx, exec.ID, exec.ID)
	require.NoError(t, err)
	require.Len(t, prepared, 1)
	require.Equal(t, "revised steering", prepared[0].Content)
	rec = tc.HTTP().Post(endpoint).WithForm(url.Values{"content": {"too late"}}).Execute()
	tc.Assert(rec).StatusCode(http.StatusConflict)
	stored, err := tc.handler.threadInputRepo.GetByID(ctx, input.ID)
	require.NoError(t, err)
	require.Equal(t, "revised steering", stored.Content)
}

func TestEditingHoldsQueuedMessageAfterTurnFinishes(t *testing.T) {
	for _, scope := range []models.ThreadInputScope{models.ThreadInputScopeTask, models.ThreadInputScopeChat} {
		t.Run(string(scope), func(t *testing.T) {
			tc := NewStoreTestContext(t)
			ctx := targetOwnerContext(t)
			p := tc.CreateProject().Build()
			task := tc.CreateTask(p.ID).Build()
			input := &models.ThreadInput{Scope: scope, ProjectID: p.ID, TaskID: task.ID, Content: "original"}
			require.NoError(t, tc.handler.threadInputRepo.CreateQueued(ctx, input))
			second := &models.ThreadInput{Scope: scope, ProjectID: p.ID, TaskID: task.ID, Content: "second"}
			require.NoError(t, tc.handler.threadInputRepo.CreateQueued(ctx, second))
			endpoint := "/thread-inputs/" + input.ID
			tc.Assert(tc.HTTP().Post(endpoint + "/edit-hold").Execute()).StatusCode(http.StatusOK)
			tc.handler.startNextQueuedTurnAfter(ctx, streamingResponseParams{ProjectID: p.ID, TaskID: task.ID, IsTaskFollowup: scope == models.ThreadInputScopeTask}, "")
			stored, err := tc.handler.threadInputRepo.GetByID(ctx, input.ID)
			require.NoError(t, err)
			require.Equal(t, models.ThreadInputPending, stored.InputStatus)
			var next *models.ThreadInput
			if scope == models.ThreadInputScopeTask {
				next, err = tc.handler.threadInputRepo.FindOldestQueuedForTask(ctx, task.ID)
			} else {
				next, err = tc.handler.threadInputRepo.FindOldestQueuedForChat(ctx, p.ID)
			}
			require.NoError(t, err)
			require.Nil(t, next, "held head must also prevent later messages overtaking it")
			// A consumer with a stale reference must be rejected atomically as well.
			require.ErrorIs(t, tc.handler.threadInputRepo.MarkApplied(ctx, input.ID, "", ""), persistence.ErrInputNotPending)
			tc.Assert(tc.HTTP().Post(endpoint + "/edit").WithForm(url.Values{"content": {"edited"}}).Execute()).StatusCode(http.StatusOK)
			if scope == models.ThreadInputScopeTask {
				next, err = tc.handler.threadInputRepo.FindOldestQueuedForTask(ctx, task.ID)
			} else {
				next, err = tc.handler.threadInputRepo.FindOldestQueuedForChat(ctx, p.ID)
			}
			require.NoError(t, err)
			require.NotNil(t, next)
			require.Equal(t, input.ID, next.ID)
			require.Equal(t, "edited", next.Content)
		})
	}
}

func TestFinishingQueuedEditResumesAfterCompletedTurn(t *testing.T) {
	for _, save := range []bool{false, true} {
		t.Run(fmt.Sprint("save=", save), func(t *testing.T) {
			tc := NewStoreTestContext(t)
			wireStreamingIdentity(tc.handler, tc.stores.Stores)
			ctx := targetOwnerContext(t)
			p := tc.CreateProject().Build()
			task := tc.CreateTask(p.ID).Build()
			agent, err := tc.llmConfigRepo.GetDefault(ctx)
			require.NoError(t, err)
			input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: p.ID, TaskID: task.ID, AgentConfigID: agent.ID, Content: "original"}
			require.NoError(t, tc.handler.threadInputRepo.CreateQueued(ctx, input))
			endpoint := "/thread-inputs/" + input.ID
			tc.Assert(tc.HTTP().Post(endpoint + "/edit-hold").Execute()).StatusCode(http.StatusOK)
			want := "original"
			if save {
				want = "revised"
				tc.Assert(tc.HTTP().Post(endpoint + "/edit").WithForm(url.Values{"content": {want}, "resume": {"true"}}).Execute()).StatusCode(http.StatusOK)
			} else {
				tc.Assert(tc.HTTP().Post(endpoint + "/edit-hold").WithForm(url.Values{"hold": {"false"}}).Execute()).StatusCode(http.StatusOK)
			}
			require.Eventually(t, func() bool {
				stored, err := tc.handler.threadInputRepo.GetByID(ctx, input.ID)
				if err != nil || stored.InputStatus != models.ThreadInputApplied {
					return false
				}
				execution, err := tc.execRepo.GetByID(ctx, stored.RunExecutionID)
				return err == nil && execution != nil && execution.PromptSent == want && execution.Status != models.ExecRunning
			}, 5*time.Second, 10*time.Millisecond)
		})
	}
}

func TestExpiredEditorResumesQueuedMessage(t *testing.T) {
	tc := NewStoreTestContext(t)
	tc.handler.SetRunIdentityStore(tc.stores.RunIdentities)
	tc.handler.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	tc.handler.SetOrganizationService(service.NewOrganizationService(tc.stores.Organizations, "queue-test"))
	ctx := targetOwnerContext(t)
	tc.echo.Pre(func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			c.SetRequest(c.Request().WithContext(ctx))
			return next(c)
		}
	})
	p := tc.CreateProject().Build()
	task := tc.CreateTask(p.ID).Build()
	agent, err := tc.llmConfigRepo.GetDefault(ctx)
	require.NoError(t, err)
	input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: p.ID, TaskID: task.ID, AgentConfigID: agent.ID, Content: "last saved text"}
	require.NoError(t, tc.handler.threadInputRepo.CreateQueued(ctx, input))
	endpoint := "/thread-inputs/" + input.ID + "/edit-hold"
	tc.Assert(tc.HTTP().Post(endpoint).Execute()).StatusCode(http.StatusOK)
	tc.Assert(tc.HTTP().Post(endpoint).WithForm(url.Values{"renew": {"true"}}).Execute()).StatusCode(http.StatusNoContent)
	tc.handler.RecoverExpiredInputEdits(t.Context())
	next, err := tc.handler.threadInputRepo.FindOldestQueuedForChat(ctx, p.ID)
	require.NoError(t, err)
	require.Nil(t, next)
	// Simulate a crashed browser without waiting for wall-clock expiry.
	err = tc.stores.Fixtures.SetInputEditHoldUntil(ctx, input.ID, time.Now().UTC().Add(-time.Second))
	require.NoError(t, err)
	tc.Assert(tc.HTTP().Post(endpoint).WithForm(url.Values{"renew": {"true"}}).Execute()).StatusCode(http.StatusConflict)
	tc.handler.RecoverExpiredInputEdits(t.Context())
	require.Eventually(t, func() bool {
		stored, err := tc.handler.threadInputRepo.GetByID(ctx, input.ID)
		if err != nil || stored.InputStatus != models.ThreadInputApplied {
			return false
		}
		execution, err := tc.execRepo.GetByID(ctx, stored.RunExecutionID)
		return err == nil && execution != nil && execution.PromptSent == "last saved text" && execution.Status != models.ExecRunning
	}, 5*time.Second, 10*time.Millisecond)
}

func TestPendingEditOnlyByAuthor(t *testing.T) {
	for _, scope := range []models.ThreadInputScope{models.ThreadInputScopeChat, models.ThreadInputScopeTask} {
		t.Run(string(scope), func(t *testing.T) {
			tc := NewStoreTestContext(t)
			alice := models.WithPrincipal(t.Context(), steeringEditor(t, tc, "alice"))
			bob := models.WithPrincipal(t.Context(), steeringEditor(t, tc, "bob"))
			agent := createAgent(t, tc.llmConfigRepo)
			task := &models.Task{ProjectID: "default", Title: "Shared task", Prompt: "test", AgentID: &agent.ID, Status: models.StatusRunning, Category: models.CategoryActive}
			if scope == models.ThreadInputScopeChat {
				task.Category = models.CategoryChat
			}
			require.NoError(t, tc.taskRepo.Create(alice, task))
			run := createExecAs(t, alice, tc.handler, task.ID, agent.ID)
			repo := tc.stores.ThreadInputs
			in := &models.ThreadInput{Scope: scope, ProjectID: task.ProjectID, TaskID: task.ID, Content: "Bob's draft", RunExecutionID: run.ID, AgentConfigID: agent.ID}
			require.NoError(t, repo.CreateQueued(bob, in))
			base := "/tasks/" + task.ID + "/thread"
			if scope == models.ThreadInputScopeChat {
				base = "/chat"
			}
			request := func(ctx context.Context, method, path string, values url.Values, want int) string {
				t.Helper()
				req := httptest.NewRequest(method, path+"?project_id=default", strings.NewReader(values.Encode())).WithContext(ctx)
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("HX-Request", "true")
				rec := httptest.NewRecorder()
				tc.echo.ServeHTTP(rec, req)
				require.Equal(t, want, rec.Code, "%s %s", path, rec.Body.String())
				return rec.Body.String()
			}
			path := "/thread-inputs/" + in.ID
			hold := url.Values{"edit_token": {"session"}}
			renew := url.Values{"edit_token": {"session"}, "renew": {"true"}}
			release := url.Values{"edit_token": {"session"}, "hold": {"false"}}
			edit := url.Values{"edit_token": {"session"}, "content": {"Revised"}}
			const button = `aria-label="Edit message"`
			for _, mode := range []models.ThreadInputMode{models.ThreadInputModeQueued, models.ThreadInputModeSteering} {
				if mode == models.ThreadInputModeSteering {
					// Conversion by a peer must leave editing with the original author.
					result := request(alice, "POST", base+"/queued/"+in.ID+"/steer", url.Values{"expected_turn_id": {run.ID}}, 200)
					require.Contains(t, result, "Steering pending")
					require.NotContains(t, result, button)
				}
				request(alice, "POST", path+"/edit-hold", hold, 403)
				require.Contains(t, request(bob, "GET", base+"/pending-inputs", nil, 200), button)
				peer := request(alice, "GET", base+"/pending-inputs", nil, 200)
				require.Contains(t, peer, in.ID)
				require.NotContains(t, peer, button)
				request(bob, "POST", path+"/edit-hold", hold, 200)
				request(alice, "POST", path+"/edit-hold", renew, 403)
				request(alice, "POST", path+"/edit-hold", release, 403)
				request(alice, "POST", path+"/edit", edit, 403)
				stored, err := repo.GetByID(bob, in.ID)
				require.NoError(t, err)
				require.Equal(t, in.Content, stored.Content)
				request(bob, "POST", path+"/edit-hold", renew, 204)
				if mode == models.ThreadInputModeQueued {
					request(bob, "POST", path+"/edit-hold", release, 200)
				} else {
					request(bob, "POST", path+"/edit", edit, 200)
				}
			}
			stored, err := repo.GetByID(bob, in.ID)
			require.NoError(t, err)
			require.Equal(t, "Revised", stored.Content)
			require.Equal(t, in.AuthorUserID, stored.AuthorUserID)
		})
	}
}

func TestPendingEditLiveAuthor(t *testing.T) {
	tc, server := liveTestServer(t)
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "live", ProjectID: "default"})
	client.next(t, "live", "subscribed")
	for _, author := range []string{models.BootstrapUserID, "other", ""} {
		tc.handler.publishTaskInputQueued(models.ThreadInput{ProjectID: "default", TaskID: "task", ID: "row", AuthorUserID: author, InputMode: models.ThreadInputModeQueued})
		frame := client.next(t, "live", string(events.TaskThreadInputQueued))
		own, _ := frame.Data.(map[string]any)["own_pending_input"].(bool)
		require.Equal(t, author == models.BootstrapUserID, own)
	}
	// A different editor may have converted the row to steering.
	tc.handler.broadcaster.Publish(events.TaskEvent{ProjectID: "default", TaskID: "task", Type: events.TaskThreadInputSteered, PendingInputID: "row", ActorUserID: models.BootstrapUserID, InputAuthorID: "other"})
	frame := client.next(t, "live", string(events.TaskThreadInputSteered))
	require.NotContains(t, frame.Data, "own_pending_input")
}

func TestEditHoldOwnerRoutes(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := targetOwnerContext(t)
	project := tc.CreateProject().Build()
	input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: project.ID, Content: "original"}
	require.NoError(t, tc.handler.threadInputRepo.CreateQueued(ctx, input))
	base := "/thread-inputs/" + input.ID
	tc.Assert(tc.HTTP().Post(base + "/edit-hold").WithForm(url.Values{"edit_token": {"owner"}}).Execute()).StatusCode(http.StatusOK)
	for _, values := range []url.Values{{"edit_token": {"other"}}, {"edit_token": {"other"}, "renew": {"true"}}, {"edit_token": {"other"}, "hold": {"false"}}} {
		tc.Assert(tc.HTTP().Post(base + "/edit-hold").WithForm(values).Execute()).StatusCode(http.StatusConflict)
	}
	tc.Assert(tc.HTTP().Post(base + "/edit").WithForm(url.Values{"edit_token": {"other"}, "content": {"wrong"}}).Execute()).StatusCode(http.StatusConflict)
	tc.Assert(tc.HTTP().Post(base + "/edit").WithForm(url.Values{"edit_token": {"owner"}, "content": {"saved"}}).Execute()).StatusCode(http.StatusOK)
}

func queuedSwarmWorker(t *testing.T) (*TestContext, *models.Task, *models.Task, models.ThreadInput) {
	t.Helper()
	tc := NewStoreTestContext(t)
	h := tc.handler
	ctx := targetOwnerContext(t)
	project := tc.CreateProject().Build()
	svc := service.NewSwarmService(h.taskSvc, h.taskRepo, h.execRepo, nil)
	h.swarmSvc = svc
	parent, err := svc.CreateSwarmTask(ctx, service.CreateSwarmTaskRequest{ProjectID: project.ID, Title: "Queue check", Prompt: "Build", Category: models.CategoryActive, MaxWorkers: 1, ReviewerEnabled: true})
	require.NoError(t, err)
	planner, err := h.taskRepo.FindSwarmChildByRole(ctx, parent.ID, models.SwarmRolePlanner)
	require.NoError(t, err)
	require.NoError(t, svc.ApplyPlannerOutput(ctx, planner.ID, service.PlannerOutput{Workers: []service.PlannerWorker{{Title: "API", Prompt: "Build API", WorkerKind: "backend", Ownership: []string{"api"}, Isolation: "worktree", Required: true}}, ReviewerPrompt: "Review"}))
	worker, err := h.taskRepo.FindSwarmChildByRole(ctx, parent.ID, models.SwarmRoleWorker)
	require.NoError(t, err)
	input := models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: project.ID, TaskID: worker.ID, InputMode: models.ThreadInputModeQueued, Content: "cancel me"}
	require.NoError(t, h.threadInputRepo.CreateQueued(ctx, &input))
	return tc, parent, worker, input
}

func TestCancelLastQueuedSwarmInputReleasesReviewer(t *testing.T) {
	tc, parent, worker, input := queuedSwarmWorker(t)
	h, ctx := tc.handler, targetOwnerContext(t)
	require.NoError(t, h.taskRepo.UpdateStatus(ctx, worker.ID, models.StatusCompleted))
	require.NoError(t, h.swarmSvc.OnChildCompleted(ctx, worker.ID))
	reviewer, err := h.taskRepo.FindSwarmChildByRole(ctx, parent.ID, models.SwarmRoleReviewer)
	require.NoError(t, err)
	require.Equal(t, models.StatusBlocked, reviewer.Status)
	rec := tc.HTTP().Post("/thread-inputs/" + input.ID + "/cancel").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	reviewer, err = h.taskRepo.GetByID(ctx, reviewer.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusPending, reviewer.Status)
}

func TestCancelLastQueuedSwarmInputOnFailedWorker(t *testing.T) {
	tc, parent, worker, input := queuedSwarmWorker(t)
	h, ctx := tc.handler, targetOwnerContext(t)
	require.NoError(t, h.taskRepo.UpdateStatus(ctx, worker.ID, models.StatusFailed))
	require.NoError(t, h.swarmSvc.OnChildCompleted(ctx, worker.ID))
	before, err := h.taskRepo.GetByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusRunning, before.Status)
	rec := tc.HTTP().Post("/thread-inputs/" + input.ID + "/cancel").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	after, err := h.taskRepo.GetByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusFailed, after.Status)
	reviewer, err := h.taskRepo.FindSwarmChildByRole(ctx, parent.ID, models.SwarmRoleReviewer)
	require.NoError(t, err)
	require.Equal(t, models.StatusBlocked, reviewer.Status)
}

func TestCancelLastQueuedSwarmInputOnCancelledWorker(t *testing.T) {
	tc, parent, worker, input := queuedSwarmWorker(t)
	h, ctx := tc.handler, targetOwnerContext(t)
	sibling := &models.Task{
		ProjectID: parent.ProjectID, ParentTaskID: &parent.ID, Title: "UI", Prompt: "Build UI",
		Category: models.CategoryActive, Status: models.StatusRunning,
		SwarmRole: models.SwarmRoleWorker, SwarmConfig: worker.SwarmConfig,
	}
	require.NoError(t, h.taskRepo.Create(ctx, sibling))
	require.NoError(t, h.taskRepo.UpdateStatus(ctx, worker.ID, models.StatusCancelled))
	require.NoError(t, h.swarmSvc.OnChildCompleted(ctx, worker.ID))
	require.NoError(t, h.taskRepo.UpdateStatus(ctx, sibling.ID, models.StatusCompleted))
	require.NoError(t, h.swarmSvc.OnChildCompleted(ctx, sibling.ID))
	before, err := h.taskRepo.GetByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusRunning, before.Status)

	rec := tc.HTTP().Post("/thread-inputs/" + input.ID + "/cancel").Execute()
	tc.Assert(rec).StatusCode(http.StatusOK)
	after, err := h.taskRepo.GetByID(ctx, parent.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusBlocked, after.Status)
	reviewer, err := h.taskRepo.FindSwarmChildByRole(ctx, parent.ID, models.SwarmRoleReviewer)
	require.NoError(t, err)
	require.Equal(t, models.StatusBlocked, reviewer.Status)
}
