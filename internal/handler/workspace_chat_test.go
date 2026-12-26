package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestWorkspaceChatIsPersonal(t *testing.T) {
	tc, app := organizationTestApp(t, true)
	ctx := t.Context()
	h := tc.handler
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	guarded := authz.NewProjectStore(tc.stores.Projects, &authz.Authorizer{Store: tc.stores.ProjectAccess})
	h.projectRepo = guarded
	h.projectSvc = service.NewProjectService(guarded)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	agent := createAgent(t, h.llmConfigRepo)
	create := func(c context.Context, text string) *models.Execution {
		task := &models.Task{ProjectID: models.AllProjectsID, Title: text, Category: models.CategoryChat, Status: models.StatusCompleted, AgentID: &agent.ID}
		require.NoError(t, h.taskRepo.Create(c, task))
		ex := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: text}
		require.NoError(t, h.execRepo.Create(c, ex))
		return ex
	}
	legacy := create(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), "LEGACY SHARED SECRET")
	admin := create(owner, "ADMIN PERSONAL SECRET")
	var aliceCtx, bobCtx context.Context
	var aliceCookie *http.Cookie
	var alice, bob *models.Execution
	for _, name := range []string{"alice-personal", "bob-personal"} {
		token, err := h.organizationSvc.Invite(ctx, models.BootstrapUserID, "member")
		require.NoError(t, err)
		user, err := h.organizationSvc.Accept(ctx, token, name, "long-member-password", "")
		require.NoError(t, err)
		c := models.WithPrincipal(ctx, user.Principal)
		projects, err := guarded.ListSelectorOptions(c)
		require.NoError(t, err)
		require.Empty(t, projects)
		ex := create(c, name+" PRIVATE CHAT")
		if alice == nil {
			alice = ex
			aliceCtx = c
			login := orgRequest(app, http.MethodPost, "/login", url.Values{"username": {name}, "password": {"long-member-password"}}, nil)
			aliceCookie = orgCookie(t, login)
		} else {
			bob = ex
			bobCtx = c
		}
	}

	t.Run("pending questions by execution", func(t *testing.T) {
		for ex, actor := range map[*models.Execution]context.Context{alice: aliceCtx, bob: bobCtx} {
			question := persistence.ChatInputRequestRecord{ID: persistence.NewID(), ProjectID: models.AllProjectsID, ExecutionID: ex.ID,
				QuestionsJSON: `[{"id":"q","question":"Private question?","options":[{"label":"yes"},{"label":"no"}]}]`, ExpiresAt: time.Now().Add(time.Hour)}
			require.NoError(t, tc.stores.ChatInputRequests.Create(actor, question))
			response := orgRequest(app, http.MethodGet, "/chat/input-requests?project_id="+models.AllProjectsID+"&execution_id="+ex.ID, nil, aliceCookie)
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			if ex == alice {
				require.Contains(t, response.Body.String(), question.ID)
			} else {
				require.NotContains(t, response.Body.String(), question.ID)
			}
		}
	})

	snapshot, err := h.readTaskSnapshot(aliceCtx, liveCommand{ProjectID: models.AllProjectsID, Chat: true, Mode: "thread"})
	require.NoError(t, err)
	require.Contains(t, snapshot.HTML, alice.PromptSent)
	for _, ex := range []*models.Execution{legacy, admin, bob} {
		require.NotContains(t, snapshot.HTML, ex.PromptSent)
	}
	index := promptNavigationResponse(t, h, aliceCtx, liveCommand{ProjectID: models.AllProjectsID, Mode: "index"})
	require.Equal(t, http.StatusOK, index.Code, index.Body.String())
	var page models.PromptNavigationPage
	require.NoError(t, json.Unmarshal(index.Body.Bytes(), &page))
	require.Len(t, page.Items, 1)
	require.Equal(t, alice.ID, page.Items[0].ID)

	windowFor := func(ex *models.Execution) *httptest.ResponseRecorder {
		return promptNavigationResponse(t, h, aliceCtx, liveCommand{ProjectID: models.AllProjectsID, Mode: "window", Anchor: ex.ID})
	}
	window := windowFor(alice)
	require.Equal(t, http.StatusOK, window.Code, window.Body.String())
	require.Contains(t, window.Body.String(), alice.PromptSent)
	for _, ex := range []*models.Execution{legacy, admin, bob} {
		require.NotContains(t, window.Body.String(), ex.PromptSent)
		foreignWindow := windowFor(ex)
		require.Equal(t, http.StatusNotFound, foreignWindow.Code, foreignWindow.Body.String())
	}

	// Provider history and active-turn detection are isolated too.
	modelHistory, err := h.execRepo.ListChatModelHistoryBefore(aliceCtx, models.AllProjectsID, "", "", "", 10)
	require.NoError(t, err)
	require.Len(t, modelHistory, 1)
	require.Equal(t, alice.ID, modelHistory[0].ID)
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: models.AllProjectsID, AgentConfigID: agent.ID, Content: "BOB QUEUED SECRET"}
	require.NoError(t, h.threadInputRepo.CreateQueued(bobCtx, queued))
	h.chatBroadcaster = events.NewChatBroadcaster()
	sub, err := h.chatBroadcaster.Subscribe()
	require.NoError(t, err)
	defer h.chatBroadcaster.Unsubscribe(sub)
	h.publishChatEvent(events.ChatEvent{Type: events.ChatNewMessage, ProjectID: models.AllProjectsID, ExecID: queued.ID, Queued: true})
	select {
	case event := <-sub:
		require.True(t, h.liveEventVisible(bobCtx, nil, liveFrame{Data: event}))
		require.False(t, h.liveEventVisible(aliceCtx, nil, liveFrame{Data: event}))
	case <-time.After(time.Second):
		t.Fatal("queued lifecycle event was not published to its owner")
	}

	_, err = actInputMutation(h, bobCtx, inputMutationArgs{InputID: queued.ID, Op: "edit", Content: "Bob revised"})
	require.NoError(t, err)
	select {
	case event := <-sub:
		require.Equal(t, events.ChatThreadInputEdited, event.Type)
		require.Equal(t, queued.ID, event.PendingInputID)
		require.Equal(t, "Bob revised", event.Message)
		require.True(t, h.liveEventVisible(bobCtx, nil, liveFrame{Data: event}))
		require.False(t, h.liveEventVisible(aliceCtx, nil, liveFrame{Data: event}))
	case <-time.After(time.Second):
		t.Fatal("missing private chat edit notification")
	}

	pending, err := h.threadInputRepo.ListPendingForChat(aliceCtx, models.AllProjectsID)
	require.NoError(t, err)
	require.Empty(t, pending)
	// Claiming with valid rows must still reject another user's pending input.
	task := &models.Task{ProjectID: models.AllProjectsID, Title: "promoted Bob", Category: models.CategoryChat, Status: models.StatusRunning}
	run := &models.Execution{AgentConfigID: agent.ID, Status: models.ExecRunning}
	require.Error(t, h.threadInputRepo.ClaimQueuedForChatExecution(aliceCtx, queued.ID, task, run, nil, nil, nil))
	require.NoError(t, h.threadInputRepo.ClaimQueuedForChatExecution(bobCtx, queued.ID, task, run, nil, nil, nil))
	active, err := h.execRepo.FindLatestActiveChatExecution(aliceCtx, models.AllProjectsID)
	require.NoError(t, err)
	require.Nil(t, active)
	active, err = h.execRepo.FindLatestActiveChatExecution(bobCtx, models.AllProjectsID)
	require.NoError(t, err)
	require.Equal(t, run.ID, active.ID)
	remaining := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: models.AllProjectsID, AgentConfigID: agent.ID, RunExecutionID: run.ID, Content: "Bob still queued"}
	require.NoError(t, h.threadInputRepo.CreateQueued(bobCtx, remaining))
	foreign := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: models.AllProjectsID, AgentConfigID: agent.ID, RunExecutionID: run.ID, Content: "Alice cannot join Bob's turn"}
	require.Error(t, h.threadInputRepo.CreateQueued(aliceCtx, foreign))

	require.False(t, h.liveSubscriptionAllowed(aliceCtx, liveCommand{Op: "execution", ProjectID: models.AllProjectsID, ExecID: run.ID}))
	require.NotEqual(t, models.WorkspaceChatScope(aliceCtx, models.AllProjectsID), models.WorkspaceChatScope(bobCtx, models.AllProjectsID))
	response := orgRequest(app, http.MethodGet, "/chat?project_id="+models.AllProjectsID, nil, aliceCookie)
	require.Equal(t, 200, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), alice.PromptSent)
	for _, ex := range []*models.Execution{legacy, admin, bob} {
		require.NotContains(t, response.Body.String(), ex.PromptSent)
		require.False(t, h.liveSubscriptionAllowed(aliceCtx, liveCommand{Op: "execution", ProjectID: models.AllProjectsID, ExecID: ex.ID}))
		require.ErrorIs(t, h.startInstallationContinuation(aliceCtx, persistence.ChatInputRequestRecord{ProjectID: models.AllProjectsID, ExecutionID: ex.ID}), persistence.ErrProjectDenied)

		r := orgRequest(app, http.MethodGet, "/chat/output/"+ex.ID+"?project_id="+models.AllProjectsID, nil, aliceCookie)
		require.Equal(t, 404, r.Code)
		r = orgRequest(app, http.MethodGet, "/chat/output/"+ex.ID+"?before=0&project_id="+models.AllProjectsID, nil, aliceCookie)
		require.Equal(t, 404, r.Code)
		r = orgRequest(app, http.MethodDelete, "/tasks/"+ex.TaskID+"?project_id="+models.AllProjectsID, nil, aliceCookie)
		require.Equal(t, 404, r.Code)
	}
	require.True(t, h.liveSubscriptionAllowed(aliceCtx, liveCommand{Op: "execution", ProjectID: models.AllProjectsID, ExecID: alice.ID}))
	ownOutput := orgRequest(app, http.MethodGet, "/chat/output/"+alice.ID+"?before=0&project_id="+models.AllProjectsID, nil, aliceCookie)
	require.Equal(t, 200, ownOutput.Code, ownOutput.Body.String())

	history, err := h.execRepo.ListChatHistory(owner, models.AllProjectsID, 10)
	require.NoError(t, err)
	require.Len(t, history, 2)
	p, _ := models.PrincipalFromContext(aliceCtx)
	require.True(t, h.liveEventVisible(aliceCtx, nil, liveFrame{Data: events.ChatEvent{ProjectID: models.AllProjectsID, AudienceUserID: p.UserID}}))
	require.False(t, h.liveEventVisible(aliceCtx, nil, liveFrame{Data: events.ChatEvent{ProjectID: models.AllProjectsID, AudienceUserID: models.BootstrapUserID}}))
	require.False(t, h.liveEventVisible(aliceCtx, nil, liveFrame{Data: events.ChatEvent{ProjectID: models.AllProjectsID}}))
	response = orgRequest(app, http.MethodDelete, "/chat/history?project_id="+models.AllProjectsID, nil, aliceCookie)
	require.Equal(t, 200, response.Code, response.Body.String())
	select {
	case event := <-sub:
		require.Equal(t, events.ChatHistoryCleared, event.Type)
		require.True(t, h.liveEventVisible(aliceCtx, nil, liveFrame{Data: event}))
		require.False(t, h.liveEventVisible(bobCtx, nil, liveFrame{Data: event}))
	case <-time.After(time.Second):
		t.Fatal("missing private chat clear notification")
	}
	history, err = h.execRepo.ListChatHistory(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), models.AllProjectsID, 10)
	require.NoError(t, err)
	require.Len(t, history, 4)
	history, err = h.execRepo.ListChatHistory(aliceCtx, models.AllProjectsID, 10)
	require.NoError(t, err)
	require.Empty(t, history)
	pending, err = h.threadInputRepo.ListPendingForChat(bobCtx, models.AllProjectsID)
	require.NoError(t, err)
	require.Len(t, pending, 1, "clearing Alice must not cancel Bob's pending message")
	require.Equal(t, remaining.ID, pending[0].ID)

	direct, err := actChatSteer(h, bobCtx, chatSteerArgs{ProjectID: models.AllProjectsID, ExpectedTurnID: run.ID, Message: "direct steer"})
	require.NoError(t, err)
	converted, err := actQueuedChatSteer(h, bobCtx, queuedSteerArgs{InputID: remaining.ID, ExpectedTurnID: run.ID})
	require.NoError(t, err)
	for _, id := range []string{direct.ID, converted.ID} {
		select {
		case ev := <-sub:
			require.Equal(t, events.ChatTurnSteered, ev.Type)
			require.Equal(t, id, ev.PendingInputID)
			require.True(t, h.liveEventVisible(bobCtx, nil, liveFrame{Data: ev}))
			require.False(t, h.liveEventVisible(aliceCtx, nil, liveFrame{Data: ev}))
		case <-time.After(time.Second):
			t.Fatal("missing personal steering event for " + id)
		}
	}
}

func TestWorkspaceChatIdleAfterInsertRestoresQueuedSender(t *testing.T) {
	h, _, configs, stores := setupTestHandlerWithStores(t)
	h.SetRunIdentityStore(stores.RunIdentities)
	h.SetProjectAccessService(service.NewProjectAccessService(stores.ProjectAccess))
	h.SetOrganizationService(service.NewOrganizationService(stores.Organizations, "queue-test"))
	owner := targetOwnerContext(t)
	require.NoError(t, stores.Fixtures.SeedOrganizationOwner(t.Context(), "second", models.BootstrapUserID))
	second := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	other := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: models.AllProjectsID, AgentConfigID: createAgent(t, configs).ID, Content: "default org message"}
	require.NoError(t, h.threadInputRepo.CreateQueued(owner, other))
	agent := &models.LLMConfig{Name: "Second", Provider: models.ProviderTest, Model: "test", MaxTokens: 4096, IsDefault: true}
	require.NoError(t, configs.Create(second, agent))
	task := &models.Task{ProjectID: models.AllProjectsID, Title: "previous", Category: models.CategoryChat, Status: models.StatusRunning, AgentID: &agent.ID}
	require.NoError(t, h.taskRepo.Create(second, task))
	run := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning}
	require.NoError(t, h.execRepo.Create(second, run))
	input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: models.AllProjectsID, BindActiveTurn: true, RunExecutionID: run.ID, AgentConfigID: agent.ID, Content: "second org message"}
	require.NoError(t, h.threadInputRepo.CreateQueued(second, input))
	// Force completion between saving the message and the post-insert idle check.
	require.NoError(t, h.execRepo.Complete(second, run.ID, models.ExecCompleted, "done", "", 0, 0))
	started := make(chan streamingResponseParams, 2)
	h.startStreamingResponseOverride = func(p streamingResponseParams) error { started <- p; return nil }
	h.promoteChatIfIdleAfterInsert(second, input)
	select {
	case p := <-started:
		if p.updateWorkDone != nil {
			defer p.updateWorkDone()
		}
		require.Equal(t, input.Content, p.Message)
		require.Equal(t, agent.ID, p.Agent.ID)
		require.Equal(t, "user:"+models.BootstrapUserID, p.PrincipalID)
		active, err := h.execRepo.FindLatestActiveChatExecution(second, models.AllProjectsID)
		require.NoError(t, err)
		require.NotNil(t, active)
		require.Equal(t, p.ExecID, active.ID)
	case <-time.After(2 * time.Second):
		t.Fatal("idle All Projects message was not started")
	}
	applied, err := h.threadInputRepo.GetByID(second, input.ID)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputApplied, applied.InputStatus)
	stored, err := h.threadInputRepo.GetByID(owner, other.ID)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputPending, stored.InputStatus)
}

func TestWorkspaceChatRecoveryWithoutSavedAuthor(t *testing.T) {
	for _, mode := range []auth.AuthMode{auth.AuthModeDisabled, auth.AuthModeLocal, auth.AuthModeHostedSSO} {
		t.Run(string(mode), func(t *testing.T) {
			h, _, configs, stores := setupTestHandlerWithStores(t)
			h.SetAuthMode(mode)
			h.SetRunIdentityStore(stores.RunIdentities)
			h.SetProjectAccessService(service.NewProjectAccessService(stores.ProjectAccess))
			h.SetOrganizationService(service.NewOrganizationService(stores.Organizations, "queue-test"))
			input := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: models.AllProjectsID, AgentConfigID: createAgent(t, configs).ID, Content: "legacy message"}
			require.NoError(t, h.threadInputRepo.CreateQueued(testOrgContext(t), input))
			require.Empty(t, input.AuthorUserID)
			caller := testutil.NewMockLLMCaller()
			caller.Response = "Done"
			h.llmSvc.SetLLMCaller(caller)
			h.RecoverQueuedInputs(t.Context())
			stored, err := h.threadInputRepo.GetByID(targetOwnerContext(t), input.ID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			if mode != auth.AuthModeDisabled {
				require.Zero(t, caller.CallCount())
				require.Equal(t, models.ThreadInputPending, stored.InputStatus)
				return
			}
			require.Equal(t, models.ThreadInputApplied, stored.InputStatus)
			require.Eventually(t, func() bool {
				run, err := h.execRepo.GetByID(targetOwnerContext(t), stored.RunExecutionID)
				return err == nil && run != nil && run.Status == models.ExecCompleted && run.PromptSent == input.Content
			}, 3*time.Second, 10*time.Millisecond)
			require.Equal(t, 1, caller.CallCount())
		})
	}
}
