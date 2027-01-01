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

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/pageintegration"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestFollowupRevocationDeniesNextStartOnly(t *testing.T) {
	tc := NewStoreTestContext(t)
	h := tc.handler
	ctx := targetOwnerContext(t)
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	h.SetAuthMode(auth.AuthModeLocal)
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "followup-user", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
	task := createTask(t, h, "default", "Followup access", func(task *models.Task) { task.Category = models.CategoryBacklog })
	params := streamingResponseParams{TaskID: task.ID, ProjectID: "default", IsTaskFollowup: true}
	restored, err := h.followupUserContext(ctx, user.UserID)
	require.NoError(t, err)
	require.NoError(t, h.requireFollowupAccess(restored, params))
	parent, cancel := context.WithCancel(restored)
	defer cancel()
	waiting, waitCancel := context.WithCancel(parent)
	defer waitCancel()
	running, runCancel := context.WithCancel(parent)
	defer runCancel()
	input := models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: task.ID, Content: "Queued before revocation", Source: models.TaskOriginWeb}
	require.NoError(t, tc.stores.ThreadInputs.CreateQueued(restored, &input))
	policy, err := tc.stores.ProjectAccess.Get(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), "default")
	require.NoError(t, err)
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, policy.ProjectID, user.UserID, "viewer"))
	for _, child := range []context.Context{waiting, running} {
		require.NoError(t, child.Err(), "revocation does not stop a run already started")
	}
	require.ErrorIs(t, h.requireFollowupAccess(restored, params), authz.ErrDenied)
	require.ErrorIs(t, h.startQueuedTaskThreadInput(ctx, input), authz.ErrDenied)
	stored, err := tc.stores.ThreadInputs.GetByID(ctx, input.ID)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputCancelled, stored.InputStatus)

	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
	task.AutoMergeOnGoalAchieved = true
	require.NoError(t, tc.stores.Tasks.Update(ctx, task))
	require.NoError(t, h.requireFollowupAccess(restored, params))
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "maintainer"))
	require.NoError(t, h.requireFollowupAccess(restored, params))
	params.ProjectID = "foreign"
	require.ErrorIs(t, h.requireFollowupAccess(restored, params), authz.ErrDenied)
	_, err = h.followupUserContext(ctx, "")
	require.ErrorIs(t, err, authz.ErrDenied)
	h.SetAuthMode(auth.AuthModeDisabled)
	owner, err := h.followupUserContext(ctx, "")
	require.NoError(t, err)
	principal, ok := models.PrincipalFromContext(owner)
	require.True(t, ok)
	require.Equal(t, models.BootstrapUserID, principal.UserID)
}

func TestStandaloneFollowupHistoricalReviewerPolicy(t *testing.T) {
	tc := NewStoreTestContext(t)
	h, ctx := tc.handler, t.Context()
	h.SetRunIdentityStore(tc.stores.RunIdentities)
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	h.SetOrganizationService(service.NewOrganizationService(tc.stores.Organizations, "secret"))
	h.SetAuthMode(auth.AuthModeLocal)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	task := createTask(t, h, "default", "Historical followup", func(task *models.Task) { task.Category = models.CategoryBacklog; task.Status = models.StatusCompleted })
	reviewer := &models.GitHubAuthorizedActor{GitHubLogin: "reviewer"}
	require.NoError(t, tc.stores.GitHubAuth.UpsertAuthorizedActor(owner, reviewer))
	pr := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 42, PRURL: "https://github.com/example/repo/pull/42"}
	require.NoError(t, tc.stores.TaskPullRequests.Upsert(owner, pr))
	feedback := &models.GitHubPRFeedbackForwarded{TaskPullRequestID: pr.ID, TaskID: task.ID, RepoFullName: "example/repo", PRNumber: 42, FeedbackKind: "review", GitHubID: "historical", AuthorLogin: "reviewer", Body: "revise", CreatedAt: time.Now()}
	model := models.LLMConfig{Name: "Historical followup model", Provider: "test", Model: "test"}
	require.NoError(t, tc.stores.LLMConfigs.Create(owner, &model))
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, AgentConfigID: model.ID, Content: "revise"}
	recorded, err := tc.stores.GitHubPRFeedback.RecordForwardedAndQueue(owner, feedback, input)
	require.NoError(t, err)
	require.True(t, recorded)
	strict, err := h.followupUserContext(owner, models.BootstrapUserID)
	require.NoError(t, err)
	require.True(t, models.RequiredReviewerIdentity(strict))
	execution := &models.Execution{TaskID: task.ID, AgentConfigID: model.ID, IsFollowup: true}
	require.ErrorIs(t, tc.stores.ThreadInputs.ClaimQueuedForTaskExecutionWithModel(strict, input.ID, execution, task.AgentID, &model), authz.ErrDenied)
	h.SetAuthMode(auth.AuthModeDisabled)
	compatible, err := h.followupUserContext(ctx, "")
	require.NoError(t, err)
	require.False(t, models.RequiredReviewerIdentity(compatible))
	require.NoError(t, tc.stores.ThreadInputs.ClaimQueuedForTaskExecutionWithModel(compatible, input.ID, execution, task.AgentID, &model))
	params := streamingResponseParams{TaskID: task.ID, ProjectID: task.ProjectID, ExecID: execution.ID, IsTaskFollowup: true}
	require.NoError(t, h.requireFollowupAccess(compatible, params))
	h.SetAuthMode(auth.AuthModeLocal)
	// A fresh owner context must not bypass checks, nor must a later mapping be
	// mistaken for the identity captured when this historical instruction arrived.
	require.NoError(t, tc.stores.GitHubAuth.BindReviewerIdentity(owner, models.GitHubReviewerIdentity{ProjectID: "default", ActorID: reviewer.ID, Host: "github.com", ExternalUserID: 123, ApplicationUserID: models.BootstrapUserID}))
	require.ErrorIs(t, h.requireFollowupAccess(owner, params), authz.ErrDenied)
	require.ErrorIs(t, tc.stores.ThreadInputs.CheckSteeringDelivery(strict, execution.ID, nil), authz.ErrDenied)
	running, cancel := context.WithCancel(owner)
	defer cancel()
	require.NoError(t, running.Err(), "revocation does not stop a run already started")
}

func TestStandaloneFollowupValidatesLegacyExecutionScope(t *testing.T) {
	tc := NewStoreTestContext(t)
	h, ctx := tc.handler, t.Context()
	h.SetRunIdentityStore(tc.stores.RunIdentities)
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	h.SetOrganizationService(service.NewOrganizationService(tc.stores.Organizations, "secret"))
	task := createTask(t, h, "default", "Legacy followup scope")
	other := createTask(t, h, "default", "Other legacy followup scope")
	execution := &models.Execution{TaskID: other.ID, Status: models.ExecRunning}
	require.NoError(t, tc.stores.Executions.Create(testOrgContext(t), execution))
	h.SetAuthMode(auth.AuthModeDisabled)
	owner, err := h.followupUserContext(ctx, "")
	require.NoError(t, err)
	params := streamingResponseParams{TaskID: task.ID, ProjectID: task.ProjectID, ExecID: execution.ID, IsTaskFollowup: true}
	require.ErrorIs(t, h.requireFollowupAccess(owner, params), authz.ErrDenied)
	params.TaskID = other.ID
	require.NoError(t, h.requireFollowupAccess(owner, params))
	h.SetAuthMode(auth.AuthModeLocal)
	require.ErrorIs(t, h.requireFollowupAccess(owner, params), authz.ErrDenied, "authenticated legacy runs need a saved executor")
}

func TestFollowupUnmappedChannelRecoveryDenied(t *testing.T) {
	for _, origin := range []string{models.TaskOriginTelegram, models.TaskOriginDiscord, models.TaskOriginEmail} {
		t.Run(origin, func(t *testing.T) {
			tc := NewStoreTestContext(t)
			h := tc.handler
			h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
			h.SetAuthMode(auth.AuthModeLocal)
			task := createTask(t, h, "default", origin+" followup", func(task *models.Task) { task.CreatedVia = origin; task.Category = models.CategoryBacklog })
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
			params := streamingResponseParams{TaskID: task.ID, ProjectID: task.ProjectID}
			require.ErrorIs(t, h.requireFollowupAccess(ctx, params), authz.ErrDenied)
			h.SetAuthMode(auth.AuthModeDisabled)
			require.NoError(t, h.requireFollowupAccess(ctx, params))
			h.SetAuthMode(auth.AuthModeLocal)
			running, cancel := context.WithCancel(ctx)
			defer cancel()
			require.NoError(t, running.Err(), "revocation does not stop a run already started")
			browser := createTask(t, h, "default", origin+" browser task")
			params.TaskID = browser.ID
			params.ChannelReply.Source = origin
			require.ErrorIs(t, h.requireFollowupAccess(ctx, params), authz.ErrDenied, "channel reply cannot borrow browser task authority")
		})
	}
}

func TestFollowupDiscordRequiresCurrentSenderBinding(t *testing.T) {
	tc := NewStoreTestContext(t)
	h := tc.handler
	ctx := t.Context()
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	h.SetAuthMode(auth.AuthModeLocal)
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	h.SetDiscordAuthRepo(tc.stores.DiscordAuth)
	h.SetRunIdentityStore(tc.stores.RunIdentities)
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "discord-followup", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	entry := &models.DiscordAuthorizedUser{ProjectID: "default", DiscordUserID: "323456789"}
	require.NoError(t, tc.stores.DiscordAuth.Create(owner, entry))
	require.NoError(t, tc.stores.DiscordAuth.BindApplicationUser(owner, "default", entry.ID, user.UserID))
	admitted := models.WithDiscordIngressIdentity(models.WithPrincipal(ctx, models.Principal{UserID: user.UserID}), models.DiscordIngressIdentity{ProjectID: "default", ExternalUserID: entry.DiscordUserID, UserID: user.UserID})
	task := &models.Task{ProjectID: "default", Title: "Discord bound followup", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2, CreatedVia: models.TaskOriginDiscord}
	require.NoError(t, tc.stores.Tasks.Create(admitted, task))
	params := streamingResponseParams{TaskID: task.ID, ProjectID: "default", IsTaskFollowup: true, ChannelReply: service.ChannelReplyContext{Source: models.TaskOriginDiscord, DiscordUserID: entry.DiscordUserID}}
	restored, err := h.followupUserContext(ctx, user.UserID)
	require.NoError(t, err)
	require.NoError(t, h.requireFollowupAccess(restored, params))
	ownerCtx, err := h.followupUserContext(ctx, models.BootstrapUserID)
	require.NoError(t, err)
	require.ErrorIs(t, h.requireFollowupAccess(ownerCtx, params), authz.ErrDenied, "owner cannot replace the bound sender")
	foreign := params
	foreign.ChannelReply.DiscordUserID = "999999999"
	require.Error(t, h.requireFollowupAccess(restored, foreign))
	running, cancel := context.WithCancel(restored)
	defer cancel()
	require.NoError(t, tc.stores.DiscordAuth.DeleteForProject(owner, "default", entry.ID))
	require.NoError(t, running.Err(), "revocation does not stop a run already started")
	require.Error(t, h.requireFollowupAccess(restored, params))
}

func TestFollowupTelegramRequiresCurrentSenderBinding(t *testing.T) {
	tc := NewStoreTestContext(t)
	h := tc.handler
	ctx := t.Context()
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	h.SetAuthMode(auth.AuthModeLocal)
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	h.SetTelegramAuthRepo(tc.stores.TelegramAuth)
	h.SetRunIdentityStore(tc.stores.RunIdentities)
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "telegram-followup", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	entry := &models.TelegramAuthorizedUser{TelegramUserID: 323456789, ChannelSenderMapping: models.ChannelSenderMapping{ApplicationUserID: user.UserID}}
	require.NoError(t, tc.stores.TelegramAuth.Create(owner, entry))
	admitted := models.WithTelegramIngressIdentity(models.WithPrincipal(ctx, models.Principal{UserID: user.UserID}), models.TelegramIngressIdentity{ExternalUserID: entry.TelegramUserID, UserID: user.UserID})
	task := &models.Task{ProjectID: "default", Title: "Telegram bound followup", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2, CreatedVia: models.TaskOriginTelegram}
	require.NoError(t, tc.stores.Tasks.Create(admitted, task))
	params := streamingResponseParams{TaskID: task.ID, ProjectID: "default", IsTaskFollowup: true, ChannelReply: service.ChannelReplyContext{Source: models.TaskOriginTelegram, TelegramUserID: entry.TelegramUserID}}
	restored, err := h.followupUserContext(ctx, user.UserID)
	require.NoError(t, err)
	require.NoError(t, h.requireFollowupAccess(restored, params))
	ownerCtx, err := h.followupUserContext(ctx, models.BootstrapUserID)
	require.NoError(t, err)
	require.ErrorIs(t, h.requireFollowupAccess(ownerCtx, params), authz.ErrDenied, "owner cannot replace the bound sender")
	foreign := params
	foreign.ChannelReply.TelegramUserID = 999999999
	require.Error(t, h.requireFollowupAccess(restored, foreign))
	running, cancel := context.WithCancel(restored)
	defer cancel()
	require.NoError(t, tc.stores.TelegramAuth.DeleteForProject(owner, "default", entry.ID))
	require.NoError(t, running.Err(), "revocation does not stop a run already started")
	require.Error(t, h.requireFollowupAccess(restored, params))
}

func TestAuthenticatedFollowupRestart(t *testing.T) {
	for _, action := range []string{"run", "active lane"} {
		for _, status := range []models.ExecutionStatus{models.ExecCancelled, models.ExecFailed} {
			for _, role := range []string{"editor", "viewer"} {
				t.Run(fmt.Sprintf("%s/%s/%s", action, status, role), func(t *testing.T) {
					tc := NewStoreTestContext(t)
					h, ctx := tc.handler, targetOwnerContext(t)
					h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
					h.SetRunIdentityStore(tc.stores.RunIdentities)
					h.SetAuthMode(auth.AuthModeLocal)
					org := service.NewOrganizationService(tc.stores.Organizations, "secret")
					h.SetOrganizationService(org)
					invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
					require.NoError(t, err)
					user, err := org.Accept(ctx, invite, "retry-user", "long-password-value", "")
					require.NoError(t, err)
					require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, role))
					agent := createAgent(t, tc.llmConfigRepo)
					task := createTask(t, h, "default", "Authenticated restart", func(task *models.Task) {
						task.Category = models.CategoryBacklog
						task.Status = models.TaskStatus(status)
						task.AgentID = &agent.ID
						task.Prompt = "original prompt"
					})
					createExec(t, h, task.ID, agent.ID, func(exec *models.Execution) {
						exec.Status = status
						exec.IsFollowup = true
						exec.PromptSent = "longer!"
					})
					mock := testutil.NewMockLLMCaller()
					mock.Response, mock.TextOnly = "finished", "finished"
					h.llmSvc.SetLLMCaller(mock)
					caller := models.WithPrincipal(ctx, user.Principal)
					form := url.Values{"project_id": {"default"}, "category": {"active"}, "target_status": {"running"}}
					req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/run?project_id=default", strings.NewReader(form.Encode())).WithContext(caller)
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					req.Header.Set("HX-Request", "true")
					c := tc.echo.NewContext(req, httptest.NewRecorder())
					c.SetParamNames("taskId")
					c.SetParamValues(task.ID)
					if action == "run" {
						err = h.RunTask(c)
					} else {
						err = h.UpdateTaskCategory(c)
					}
					if role == "viewer" {
						require.Error(t, err)
						execs, loadErr := h.execRepo.ListByTaskChronological(ctx, task.ID)
						require.NoError(t, loadErr)
						require.Len(t, execs, 1)
						require.Zero(t, mock.CallCount())
						return
					}
					// Active-lane routing can return a conflict after successfully starting
					// its lifecycle-owned follow-up; execution state is the success criterion.
					if action == "run" {
						require.NoError(t, err)
					}
					require.Eventually(t, func() bool {
						execs, loadErr := h.execRepo.ListByTaskChronological(ctx, task.ID)
						return loadErr == nil && len(execs) == 2 && execs[1].Status == models.ExecCompleted
					}, 3*time.Second, 10*time.Millisecond)
					require.Equal(t, 1, mock.CallCount())
					require.Equal(t, "longer!", mock.LastCall().Prompt)
					execs, err := h.execRepo.ListByTaskChronological(ctx, task.ID)
					require.NoError(t, err)
					executor, found, err := tc.stores.RunIdentities.ExecutionUser(ctx, execs[1].ID)
					require.NoError(t, err)
					require.True(t, found)
					require.Equal(t, user.UserID, executor)
				})
			}
		}
	}
}

type unavailableChatAccess struct{ persistence.ProjectAccessStore }

func (unavailableChatAccess) Role(context.Context, string, string) (string, error) {
	return "", fmt.Errorf("database busy")
}

func TestChatAccessLookupFailure(t *testing.T) {
	tc := NewStoreTestContext(t)
	h := tc.handler
	h.SetProjectAccessService(service.NewProjectAccessService(unavailableChatAccess{tc.stores.ProjectAccess}))
	h.SetOrganizationService(service.NewOrganizationService(tc.stores.Organizations, "secret"))
	caller := testutil.NewMockLLMCaller()
	h.llmSvc.SetLLMCaller(caller)
	model := createAgent(t, tc.llmConfigRepo)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	task := &models.Task{Title: "Followup", ProjectID: "default", Category: models.CategoryActive, Status: models.StatusQueued}
	require.NoError(t, tc.stores.Tasks.Create(ctx, task))
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: model.ID, Status: models.ExecQueued, IsFollowup: true}
	require.NoError(t, tc.stores.Executions.Create(ctx, exec))
	h.executionStreamHub = events.NewExecutionStreamHub()
	stream, unsubscribe, err := h.executionStreamHub.Subscribe(exec.ID)
	require.NoError(t, err)
	defer unsubscribe()
	h.processStreamingResponse(streamingResponseParams{TaskID: task.ID, ProjectID: task.ProjectID, ExecID: exec.ID, PrincipalID: "user:" + models.BootstrapUserID, IsTaskFollowup: true, Agent: *model})
	require.Zero(t, caller.CallCount())
	select {
	case event := <-stream:
		require.Equal(t, events.ExecutionStreamError, event.Type)
		require.Equal(t, "Could not verify execution permissions", event.Error)
	case <-time.After(time.Second):
		t.Fatal("missing failure event")
	}
	stored, err := tc.stores.Executions.GetByID(ctx, exec.ID)
	require.NoError(t, err)
	require.Equal(t, models.ExecFailed, stored.Status)
	card, err := tc.stores.Tasks.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusFailed, card.Status)
	require.Equal(t, models.CategoryActive, card.Category)
}

func TestLegacyQueuedTaskFollowupWithoutAuthor(t *testing.T) {
	for _, mode := range []auth.AuthMode{auth.AuthModeDisabled, auth.AuthModeLocal, auth.AuthModeHostedSSO} {
		t.Run(string(mode), func(t *testing.T) {
			tc := NewStoreTestContext(t)
			h := tc.handler
			h.SetAuthMode(mode)
			h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
			h.SetOrganizationService(service.NewOrganizationService(tc.stores.Organizations, "secret"))
			h.SetRunIdentityStore(tc.stores.RunIdentities)
			ctx := targetOwnerContext(t)
			model := createAgent(t, tc.llmConfigRepo)
			task := &models.Task{Title: "Followups", ProjectID: "default", Category: models.CategoryActive, Status: models.StatusFailed, AgentID: &model.ID}
			require.NoError(t, tc.stores.Tasks.Create(ctx, task))
			first := &models.Execution{TaskID: task.ID, AgentConfigID: model.ID, Status: models.ExecFailed, IsFollowup: true}
			require.NoError(t, tc.stores.Executions.Create(ctx, first))
			next := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: task.ID, RunExecutionID: first.ID, AgentConfigID: model.ID, Content: "Next message", Source: models.TaskOriginWeb}
			require.NoError(t, tc.stores.ThreadInputs.CreateQueued(testOrgContext(t), next))
			caller := testutil.NewMockLLMCaller()
			caller.Response = "Done"
			h.llmSvc.SetLLMCaller(caller)

			require.Empty(t, next.AuthorUserID)
			err := h.startQueuedTaskThreadInput(t.Context(), *next)
			if mode != auth.AuthModeDisabled {
				require.ErrorIs(t, err, authz.ErrDenied)
				stored, err := tc.stores.ThreadInputs.GetByID(ctx, next.ID)
				require.NoError(t, err)
				require.Equal(t, models.ThreadInputCancelled, stored.InputStatus)
				require.Zero(t, caller.CallCount())
				return
			}
			require.NoError(t, err)
			require.Eventually(t, func() bool {
				input, err := tc.stores.ThreadInputs.GetByID(ctx, next.ID)
				if err != nil || input == nil || input.InputStatus != models.ThreadInputApplied {
					return false
				}
				run, err := tc.stores.Executions.GetByID(ctx, input.RunExecutionID)
				return err == nil && run != nil && run.Status == models.ExecCompleted && run.PromptSent == next.Content
			}, 3*time.Second, 10*time.Millisecond)
			require.Equal(t, 1, caller.CallCount())
		})
	}
}

func TestFollowupLookupFailurePromotesNextQueuedInput(t *testing.T) {
	tc := NewStoreTestContext(t)
	h := tc.handler
	h.SetAuthMode(auth.AuthModeLocal)
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	h.SetOrganizationService(service.NewOrganizationService(tc.stores.Organizations, "secret"))
	h.SetRunIdentityStore(tc.stores.RunIdentities)
	ctx := targetOwnerContext(t)
	model := createAgent(t, tc.llmConfigRepo)
	task := &models.Task{Title: "Followups", ProjectID: "default", Category: models.CategoryActive, Status: models.StatusRunning, AgentID: &model.ID}
	require.NoError(t, tc.stores.Tasks.Create(ctx, task))
	first := &models.Execution{TaskID: task.ID, AgentConfigID: model.ID, Status: models.ExecRunning, IsFollowup: true}
	require.NoError(t, tc.stores.Executions.Create(ctx, first))
	next := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: task.ID, RunExecutionID: first.ID, AgentConfigID: model.ID, Content: "Next message", Source: models.TaskOriginWeb}
	require.NoError(t, tc.stores.ThreadInputs.CreateQueued(ctx, next))
	caller := testutil.NewMockLLMCaller()
	caller.Response = "Done"
	h.llmSvc.SetLLMCaller(caller)

	h.closeTurnOnAccessError(streamingResponseParams{TaskID: task.ID, ProjectID: task.ProjectID, ExecID: first.ID, IsTaskFollowup: true}, models.ExecRunning, fmt.Errorf("database busy"))
	stored, err := tc.stores.Executions.GetByID(ctx, first.ID)
	require.NoError(t, err)
	require.Equal(t, models.ExecFailed, stored.Status)
	require.Eventually(t, func() bool {
		input, err := tc.stores.ThreadInputs.GetByID(ctx, next.ID)
		if err != nil || input == nil || input.InputStatus != models.ThreadInputApplied {
			return false
		}
		run, err := tc.stores.Executions.GetByID(ctx, input.RunExecutionID)
		return err == nil && run != nil && run.Status == models.ExecCompleted && run.PromptSent == next.Content && run.AuthorUserID == models.BootstrapUserID
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, caller.CallCount())
}

func TestRevokedBeforeStreamingCancelsWithoutFailure(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := t.Context()
	h := tc.handler
	h.SetAuthMode(auth.AuthModeLocal)
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	h.SetRunIdentityStore(tc.stores.RunIdentities)
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "revoked-chat", "long-password-value", "")
	require.NoError(t, err)
	h.executionStreamHub = events.NewExecutionStreamHub()
	caller := testutil.NewMockLLMCaller()
	h.llmSvc.SetLLMCaller(caller)
	model := createAgent(t, tc.llmConfigRepo)
	t.Run("queued chat", func(t *testing.T) {
		require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
		input := models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: "default", AgentConfigID: model.ID, Content: "Queued", Source: models.TaskOriginWeb}
		require.NoError(t, tc.stores.ThreadInputs.CreateQueued(models.WithPrincipal(ctx, user.Principal), &input))
		require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "viewer"))
		require.ErrorIs(t, h.startQueuedChatInput(ctx, input), authz.ErrDenied)
		stored, err := tc.stores.ThreadInputs.GetByID(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), input.ID)
		require.NoError(t, err)
		require.Equal(t, models.ThreadInputCancelled, stored.InputStatus)
	})
	for _, category := range []models.TaskCategory{models.CategoryActive, models.CategoryChat, models.CategoryPageChat} {
		t.Run(string(category), func(t *testing.T) {
			require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
			actor := models.WithPrincipal(ctx, user.Principal)
			task := &models.Task{Title: "Revoked " + string(category), ProjectID: "default", Category: category, Status: models.StatusRunning}
			exec := &models.Execution{AgentConfigID: model.ID, Status: models.ExecRunning, IsFollowup: category != models.CategoryChat}
			want := category
			if category == models.CategoryActive {
				task.Status, exec.Status, want = models.StatusQueued, models.ExecQueued, models.CategoryBacklog
			}
			require.NoError(t, tc.stores.Tasks.Create(actor, task))
			exec.TaskID = task.ID
			require.NoError(t, tc.stores.Executions.Create(actor, exec))
			params := streamingResponseParams{ProjectID: task.ProjectID, TaskID: task.ID, ExecID: exec.ID, PrincipalID: "user:" + user.UserID, IsTaskFollowup: category == models.CategoryActive, Agent: *model}
			if category == models.CategoryPageChat {
				params.PageConversation = &pageintegration.Conversation{}
			}
			require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "viewer"))
			stream, unsubscribe, err := h.executionStreamHub.Subscribe(exec.ID)
			require.NoError(t, err)
			defer unsubscribe()
			h.processStreamingResponse(params)
			require.Zero(t, caller.CallCount())
			select {
			case event := <-stream:
				require.Equal(t, string(models.ExecCancelled), event.Status)
			case <-time.After(time.Second):
				t.Fatal("missing cancellation event")
			}
			stored, err := tc.stores.Executions.GetByID(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), exec.ID)
			require.NoError(t, err)
			require.Equal(t, models.ExecCancelled, stored.Status)
			card, err := tc.stores.Tasks.GetByID(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), task.ID)
			require.NoError(t, err)
			require.Equal(t, models.StatusCancelled, card.Status)
			require.Equal(t, want, card.Category)
			alerts, err := tc.stores.Alerts.ListByProject(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), task.ProjectID, 10)
			require.NoError(t, err)
			require.Empty(t, alerts)
		})
	}
}

func TestRevokedDuringStreamingClosesExecution(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := t.Context()
	h := tc.handler
	h.SetAuthMode(auth.AuthModeLocal)
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	h.SetRunIdentityStore(tc.stores.RunIdentities)
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "revoked-chat", "long-password-value", "")
	require.NoError(t, err)
	h.executionStreamHub = events.NewExecutionStreamHub()
	model := createAgent(t, tc.llmConfigRepo)
	for _, wait := range []bool{true, false} {
		t.Run(fmt.Sprintf("waitForWatcher=%t", wait), func(t *testing.T) {
			require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
			actor := models.WithPrincipal(ctx, user.Principal)
			task := &models.Task{Title: t.Name(), ProjectID: "default", Category: models.CategoryChat, Status: models.StatusRunning}
			require.NoError(t, tc.stores.Tasks.Create(actor, task))
			exec := &models.Execution{TaskID: task.ID, AgentConfigID: model.ID, Status: models.ExecRunning}
			require.NoError(t, tc.stores.Executions.Create(actor, exec))
			caller := testutil.NewMockLLMCaller()
			caller.Response = "late result"
			owner := targetOwnerContext(t)
			next := models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: task.ProjectID, AgentConfigID: model.ID, Content: "authorized message", Source: models.TaskOriginWeb}
			caller.OnCall = func(run context.Context, _ testutil.MockLLMCall) {
				if caller.CallCount() != 1 {
					return
				}
				require.NoError(t, tc.stores.ThreadInputs.CreateQueued(owner, &next))
				require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "viewer"))
				if wait {
					select {
					case <-run.Done():
						require.ErrorIs(t, context.Cause(run), authz.ErrDenied)
					case <-time.After(5 * time.Second):
						t.Fatal("revocation did not interrupt streaming")
					}
				}
			}
			h.llmSvc.SetLLMCaller(caller)
			h.processStreamingResponse(streamingResponseParams{ProjectID: task.ProjectID, TaskID: task.ID, ExecID: exec.ID, PrincipalID: "user:" + user.UserID, Agent: *model, Message: "hello"})
			require.Eventually(t, func() bool {
				input, err := tc.stores.ThreadInputs.GetByID(owner, next.ID)
				if err != nil || input == nil || input.InputStatus != models.ThreadInputApplied {
					return false
				}
				run, err := h.execRepo.GetByID(owner, input.RunExecutionID)
				return err == nil && run != nil && run.Status == models.ExecCompleted && run.AuthorUserID == models.BootstrapUserID && run.PromptSent == next.Content
			}, 3*time.Second, 10*time.Millisecond)
			require.Equal(t, 2, caller.CallCount())
			stored, err := tc.stores.Executions.GetByID(owner, exec.ID)
			require.NoError(t, err)
			require.Equal(t, models.ExecCancelled, stored.Status)
			card, err := tc.stores.Tasks.GetByID(owner, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.StatusCancelled, card.Status)
			require.Equal(t, models.CategoryChat, card.Category)
			alerts, err := tc.stores.Alerts.ListByProject(owner, task.ProjectID, 10)
			require.NoError(t, err)
			require.Empty(t, alerts)
		})
	}
}

func TestQueuedChatAdvancesPastRevokedSender(t *testing.T) {
	tc := NewStoreTestContext(t)
	h := tc.handler
	ctx := t.Context()
	owner := targetOwnerContext(t)
	h.SetAuthMode(auth.AuthModeLocal)
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	org := service.NewOrganizationService(tc.stores.Organizations, "secret")
	h.SetOrganizationService(org)
	h.SetRunIdentityStore(tc.stores.RunIdentities)
	h.executionStreamHub = events.NewExecutionStreamHub()
	caller := testutil.NewMockLLMCaller()
	caller.Response, caller.TextOnly = "done", "done"
	h.llmSvc.SetLLMCaller(caller)
	model := createAgent(t, tc.llmConfigRepo)
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	sender, err := org.Accept(ctx, invite, "first-sender", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", sender.UserID, "editor"))
	enqueue := func(actor context.Context, content string) string {
		t.Helper()
		input := models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: "default", AgentConfigID: model.ID, Content: content, Source: models.TaskOriginWeb}
		require.NoError(t, tc.stores.ThreadInputs.CreateQueued(actor, &input))
		return input.ID
	}
	first := enqueue(models.WithPrincipal(ctx, sender.Principal), "revoked message")
	next := enqueue(owner, "authorized message")
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", sender.UserID, "viewer"))
	h.PromoteQueuedChatInput("default")
	cancelled, err := tc.stores.ThreadInputs.GetByID(owner, first)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputCancelled, cancelled.InputStatus)
	require.Eventually(t, func() bool {
		input, err := tc.stores.ThreadInputs.GetByID(owner, next)
		if err != nil || input == nil || input.InputStatus != models.ThreadInputApplied {
			return false
		}
		run, err := h.execRepo.GetByID(owner, input.RunExecutionID)
		return err == nil && run != nil && run.Status == models.ExecCompleted && run.AuthorUserID == models.BootstrapUserID && run.PromptSent == "authorized message"
	}, 3*time.Second, 10*time.Millisecond)
	require.Equal(t, 1, caller.CallCount())
}

func TestEmailVerifiedTurnAccess(t *testing.T) {
	h, _, _, env := setupTestHandlerWithStores(t)
	p := createProject(t, h, "Email signed turns")
	actor := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"}
	ctx := models.WithPrincipal(t.Context(), actor)
	db := env.ChannelConnections
	r := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	access := service.NewProjectAccessService(env.ProjectAccess)
	r.ConfigureConnections(db, nil, db.Authorize)
	r.SetProjectAuthorization(access, false)
	r.OpenNative(nil, nil, "")
	h.SetProjectAccessService(access)
	h.SetAuthMode(auth.AuthModeLocal)
	h.SetRunIdentityStore(env.RunIdentities)
	h.SetChannelMessageRouter(r)
	c := channel.Connection{ID: "mail", Provider: "email", Account: "team@example.org", Scope: "imap.example.org", CredentialRef: "channel_mailboxes", OwnerKind: "organization", OwnerID: actor.OrgID, Enabled: true, Revision: 1}
	require.NoError(t, db.Save(ctx, c, 0))
	require.NoError(t, db.Assign(ctx, p.ID, c.ID, true, false, 0))
	require.NoError(t, db.Acquire(ctx, c, "lease"))
	setMode := func(mode, user string) {
		changes := []channel.Changes{{Provider: "email"}}
		rows, err := db.Permissions(ctx, p.ID, changes, false)
		require.NoError(t, err)
		changes[0].Version = rows[0].Version
		changes[0].Edits = []channel.Edit{{IDs: []string{c.ID}, Field: "inbound.sender", Op: "mode", Mode: mode, RunAs: user}}
		_, err = db.Permissions(ctx, p.ID, changes, true)
		require.NoError(t, err)
	}
	setMode("all", actor.UserID)
	o, err := db.Resolve(ctx, p.ID, "email", c.ID)
	require.NoError(t, err)
	const sender = "sender@example.com"
	o.Principal, o.Sender, o.Conversation, o.TargetKind, o.AdmissionTarget, o.EmailVerified = actor.UserID, sender, sender, "email", sender, true
	task := models.Task{ProjectID: p.ID, CreatedVia: models.TaskOriginEmail, Title: "Verified mail", Category: models.CategoryChat, Status: models.StatusRunning, Priority: 2}
	exec := models.Execution{Status: models.ExecRunning, PromptSent: "hello"}
	ok, err := db.Accept(ctx, channel.Event{Origin: o, ID: "event", Kind: "mail", Lease: "lease", TargetKind: "email", WorkKind: "task"}, func(tx persistence.Tx) (string, error) {
		if err := env.Tasks.CreateInTx(ctx, tx, &task); err != nil {
			return "", err
		}
		exec.TaskID = task.ID
		if err := env.Executions.CreateInTx(ctx, tx, &exec); err != nil {
			return "", err
		}
		return task.ID, db.Remember(ctx, tx, "execution", exec.ID, o)
	})
	require.NoError(t, err)
	require.True(t, ok)
	params := streamingResponseParams{TaskID: task.ID, ExecID: exec.ID, ProjectID: p.ID, ChannelReply: service.ChannelReplyContext{Source: "email", ConnectionID: c.ID, EmailFrom: sender}}
	require.True(t, isVerifiedChannelRun(params))
	require.NoError(t, h.requireFollowupAccess(ctx, params))
	params.ChannelReply.EmailFrom = "forged@example.org"
	require.ErrorIs(t, h.requireFollowupAccess(ctx, params), authz.ErrDenied)
	params.ChannelReply.EmailFrom = sender
	setMode("off", "")
	require.ErrorIs(t, h.requireFollowupAccess(ctx, params), authz.ErrDenied)
}

func TestManagedBotTurnAccess(t *testing.T) {
	for _, tc := range []struct {
		provider, scope, account, sender, kind, target string
		reply                                          service.ChannelReplyContext
	}{
		{"telegram", "telegram", "42", "17", "chat", "17", service.ChannelReplyContext{TelegramUserID: 17, TelegramChatID: 17}},
		{"discord", "discord", "42", "17", "channel", "99", service.ChannelReplyContext{DiscordUserID: "17", DiscordChannelID: "99"}},
		{"slack", "T99", "U42", "U17", "channel", "C99", service.ChannelReplyContext{SlackTeamID: "T99", SlackUserID: "U17", SlackChannelID: "C99"}},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			h, _, configs, env := setupTestHandlerWithStores(t)
			p := createProject(t, h, "Managed chat")
			actor := models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"}
			ctx := models.WithPrincipal(t.Context(), actor)
			db := env.ChannelConnections
			router := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			access := service.NewProjectAccessService(env.ProjectAccess)
			manager := channel.NewManager(1, db)
			defer manager.Shutdown(ctx)
			router.ConfigureConnections(db, manager, db.Authorize)
			router.SetProjectAuthorization(access, false)
			router.OpenNative(nil, nil, "")
			router.OpenBots(nil, nil, nil)
			h.SetChannelMessageRouter(router)
			h.SetProjectAccessService(access)
			h.SetAuthMode(auth.AuthModeLocal)
			h.SetRunIdentityStore(env.RunIdentities)
			// The managed installation has no corresponding legacy sender mapping.
			h.SetTelegramAuthRepo(env.TelegramAuth)
			h.SetDiscordAuthRepo(env.DiscordAuth)
			h.SetSlackAuthRepo(env.SlackAuth)
			c := channel.Connection{ID: "imported-" + tc.provider, Provider: tc.provider, Account: tc.account, Scope: tc.scope, CredentialRef: "channel_bots", OwnerKind: "organization", OwnerID: actor.OrgID, Enabled: true, Revision: 1}
			require.NoError(t, db.Save(ctx, c, 0))
			require.NoError(t, db.Assign(ctx, p.ID, c.ID, true, false, 0))
			require.NoError(t, db.Acquire(ctx, c, "lease"))
			setAccess := func(mode string) {
				t.Helper()
				kind := tc.kind
				if c.Provider == "telegram" {
					kind = "user" // Telegram private chat.
				}
				changes := []channel.Changes{{Provider: c.Provider}}
				rows, err := db.Permissions(ctx, p.ID, changes, false)
				require.NoError(t, err)
				changes[0].Version = rows[0].Version
				changes[0].Edits = []channel.Edit{
					{IDs: []string{c.ID}, Field: "inbound.sender", Op: "mode", Mode: "all", RunAs: actor.UserID},
					{IDs: []string{c.ID}, Field: "inbound." + kind, Op: "mode", Mode: mode},
				}
				_, err = db.Permissions(ctx, p.ID, changes, true)
				require.NoError(t, err)
			}
			setAccess("all")
			o, err := db.Resolve(ctx, p.ID, c.Provider, c.ID)
			require.NoError(t, err)
			o.Principal, o.Sender, o.TargetKind, o.Conversation, o.AdmissionTarget = actor.UserID, tc.sender, tc.kind, tc.target, tc.target
			task := models.Task{ProjectID: p.ID, CreatedVia: c.Provider, Title: "Managed turn", Category: models.CategoryChat, Status: models.StatusRunning, Priority: 2}
			exec := models.Execution{Status: models.ExecRunning, PromptSent: "2+2="}
			ok, err := db.Accept(ctx, channel.Event{Origin: o, ID: "msg", Kind: "message", Lease: "lease", TargetKind: tc.kind, WorkKind: "task"}, func(tx persistence.Tx) (string, error) {
				if err := env.Tasks.CreateInTx(ctx, tx, &task); err != nil {
					return "", err
				}
				exec.TaskID = task.ID
				if err := env.Executions.CreateInTx(ctx, tx, &exec); err != nil {
					return "", err
				}
				return task.ID, db.Remember(ctx, tx, "execution", exec.ID, o)
			})
			require.NoError(t, err)
			require.True(t, ok)
			params := streamingResponseParams{ProjectID: p.ID, TaskID: task.ID, ExecID: exec.ID, ChannelReply: tc.reply}
			params.ChannelReply.Source, params.ChannelReply.ConnectionID = c.Provider, c.ID
			require.NoError(t, h.requireFollowupAccess(ctx, params))
			t.Run("sender lookup timeout", func(t *testing.T) {
				release, err := env.SuspendIO(ctx)
				require.NoError(t, err)
				defer release()
				blocked, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
				cause := h.requireFollowupAccess(blocked, params)
				require.ErrorIs(t, cause, context.DeadlineExceeded)
				status, message := persistence.AccessErrorOutcome(cause)
				require.Equal(t, models.ExecFailed, status)
				require.Equal(t, "Could not verify execution permissions", message)
			})
			require.NoError(t, h.requireFollowupAccess(ctx, params))
			wrong := params
			wrong.ExecID = "missing-execution"
			require.ErrorIs(t, h.requireFollowupAccess(ctx, wrong), authz.ErrDenied)
			wrong = params
			wrong.ChannelReply.ConnectionID = "other"
			require.ErrorIs(t, h.requireFollowupAccess(ctx, wrong), authz.ErrDenied)
			wrong = params
			wrong.ExecID = ""
			require.ErrorIs(t, h.requireFollowupAccess(ctx, wrong), authz.ErrDenied)
			wrong = params
			switch c.Provider {
			case "telegram":
				wrong.ChannelReply.TelegramUserID = 77
			case "discord":
				wrong.ChannelReply.DiscordUserID = "77"
			case "slack":
				wrong.ChannelReply.SlackTeamID = "T77"
				require.ErrorIs(t, h.requireFollowupAccess(ctx, wrong), authz.ErrDenied)
				wrong = params
				wrong.ChannelReply.SlackUserID = "U77"
			}
			require.ErrorIs(t, h.requireFollowupAccess(ctx, wrong), authz.ErrDenied)
			// A queued Telegram input has no separate sender ID. Its execution
			// inherits the verified sender from the admitted input.
			agent := createAgent(t, configs)
			in := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: p.ID, AgentConfigID: agent.ID, Content: "queued", Source: c.Provider, ConnectionID: c.ID,
				TelegramChatID: tc.reply.TelegramChatID, DiscordUserID: tc.reply.DiscordUserID, DiscordChannelID: tc.reply.DiscordChannelID,
				SlackUserID: tc.reply.SlackUserID, SlackTeamID: tc.reply.SlackTeamID, SlackChannelID: tc.reply.SlackChannelID}
			ok, err = db.Accept(ctx, channel.Event{Origin: o, ID: "second", Kind: "message", Lease: "lease", TargetKind: tc.kind, WorkKind: "input"}, func(tx persistence.Tx) (string, error) {
				err := env.ThreadInputs.CreateQueuedInTx(ctx, tx, in)
				return in.ID, err
			})
			require.NoError(t, err)
			require.True(t, ok)
			in, err = env.ThreadInputs.GetByID(ctx, in.ID)
			require.NoError(t, err)
			queued := models.Task{ProjectID: p.ID, CreatedVia: c.Provider, Title: "Queued", Category: models.CategoryChat, Status: models.StatusRunning, Priority: 2}
			promoted := models.Execution{AgentConfigID: agent.ID, Status: models.ExecRunning}
			require.NoError(t, env.ThreadInputs.ClaimQueuedForChatExecution(ctx, in.ID, &queued, &promoted, nil, nil, nil))
			follow := streamingResponseParams{ProjectID: p.ID, TaskID: queued.ID, ExecID: promoted.ID, ChannelReply: channelReplyFromThreadInput(*in)}
			require.NoError(t, h.requireFollowupAccess(ctx, follow))
			wrong = follow
			wrong.TaskID = task.ID
			require.ErrorIs(t, h.requireFollowupAccess(ctx, wrong), authz.ErrDenied)
			setAccess("off")
			require.ErrorIs(t, h.requireFollowupAccess(ctx, params), authz.ErrDenied)
			setAccess("all")
			require.NoError(t, h.requireFollowupAccess(ctx, follow))
			require.NoError(t, db.Assign(ctx, p.ID, c.ID, false, false, 1))
			require.ErrorIs(t, h.requireFollowupAccess(ctx, follow), authz.ErrDenied)
			require.NoError(t, db.Assign(ctx, p.ID, c.ID, true, false, 2))
			require.ErrorIs(t, h.requireFollowupAccess(ctx, follow), authz.ErrDenied, "renewed access must not revive an old grant")

			// A connection ID on an older adapter doesn't replace a legacy binding.
			c.CredentialRef = "fixture"
			require.NoError(t, db.Save(ctx, c, 1))
			require.Error(t, h.requireBotSender(ctx, params))
		})
	}
}

func TestQueuedChatChannelPermissions(t *testing.T) {
	testQueuedChannelPermissions(t, models.ThreadInputScopeChat)
}

func TestQueuedTaskChannelPermissions(t *testing.T) {
	testQueuedChannelPermissions(t, models.ThreadInputScopeTask)
}

func testQueuedChannelPermissions(t *testing.T, scope models.ThreadInputScope) {
	changes := []string{"sender revoked", "connection disabled"}
	if scope == models.ThreadInputScopeTask {
		changes = append(changes, "different task sender")
	}
	for _, provider := range []string{"telegram", "discord", "slack", "email", "x"} {
		for _, change := range changes {
			t.Run(provider+"/"+change, func(t *testing.T) {
				h, _, configs, env := setupTestHandlerWithStores(t)
				p := createProject(t, h, "Shared channel queue")
				ctx := targetOwnerContext(t)
				h.SetAuthMode(auth.AuthModeLocal)
				h.SetProjectAccessService(service.NewProjectAccessService(env.ProjectAccess))
				h.SetOrganizationService(service.NewOrganizationService(env.Organizations, "secret"))
				h.SetRunIdentityStore(env.RunIdentities)
				h.executionStreamHub = events.NewExecutionStreamHub()
				caller := testutil.NewMockLLMCaller()
				caller.Response, caller.TextOnly = "done", "done"
				h.llmSvc.SetLLMCaller(caller)
				agent := createAgent(t, configs)
				db := env.ChannelConnections
				senderID := models.BootstrapUserID
				if change == "different task sender" {
					org := service.NewOrganizationService(env.Organizations, "secret")
					invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
					require.NoError(t, err)
					bob, err := org.Accept(ctx, invite, "bob", "fixture-password-only", "")
					require.NoError(t, err)
					senderID = bob.UserID
					require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, senderID, "editor"))
				}
				c := channel.Connection{ID: "queued-" + provider, Provider: provider, Scope: provider, Account: "42", CredentialRef: "channel_bots", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, Revision: 1}
				in := &models.ThreadInput{Scope: scope, ProjectID: p.ID, AgentConfigID: agent.ID, Content: "channel message", Source: provider, ConnectionID: c.ID}
				kind, sender, target, event := "channel", "17", "99", "message"
				switch provider {
				case "telegram":
					kind, target, in.TelegramChatID = "chat", "-99", -99
				case "discord":
					in.DiscordUserID, in.DiscordChannelID = sender, target
				case "slack":
					c.Scope, c.Account, sender, target = "T99", "U42", "U17", "C99"
					in.SlackTeamID, in.SlackUserID, in.SlackChannelID = c.Scope, sender, target
				case "email":
					c.Scope, c.Account, c.CredentialRef = "imap.example.org", "team@example.org", "channel_mailboxes"
					kind, event, sender = "email", "mail", "sender@example.org"
					target, in.EmailFrom = sender, sender
				case "x":
					kind, event, target = "account", "mention", c.Account
					in.XAccountID, in.XUserID, in.XReplyToTweetID, in.XConversationID = c.Account, sender, "111", "110"
				}
				if provider == "x" {
					x := db.(persistence.XStore)
					c.Revision, c.Config = 0, `{"Intake":true,"AutomationConsent":true,"Scopes":["tweet.read"]}`
					require.NoError(t, x.XCommit(ctx, p.ID, persistence.XGrant{C: c, App: []byte("app"), Token: []byte("token"), AppCap: 50, Cap: 20, Estimate: 1}, false, false))
					g, err := x.XLoad(ctx, c.ID)
					require.NoError(t, err)
					c = g.C
					require.NoError(t, env.XAuth.Create(ctx, &models.XAuthorizedUser{ProjectID: p.ID, XUserID: sender, ApplicationUserID: senderID}))
				} else {
					require.NoError(t, db.Save(ctx, c, 0))
					require.NoError(t, db.Assign(ctx, p.ID, c.ID, true, false, 0))
				}
				require.NoError(t, db.Acquire(ctx, c, "lease"))
				o, err := db.Resolve(ctx, p.ID, provider, c.ID)
				require.NoError(t, err)
				o.Principal, o.Sender, o.TargetKind, o.Conversation, o.AdmissionTarget = senderID, sender, kind, target, target
				o.EmailVerified = provider == "email"
				if provider == "x" {
					o.Parent, o.Conversation = in.XReplyToTweetID, in.XConversationID
					require.NoError(t, db.RecordMember(ctx, o, "inbound.account", channel.Member{ID: c.Account}, false))
					require.NoError(t, db.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: sender, RunAs: o.Principal}, false))
				}
				setAccess := func(mode string) {
					t.Helper()
					changes := []channel.Changes{{Provider: provider}}
					rows, err := db.Permissions(ctx, p.ID, changes, false)
					require.NoError(t, err)
					changes[0].Version = rows[0].Version
					edit := channel.Edit{IDs: []string{c.ID}, Field: "inbound.sender", Op: "mode", Mode: mode}
					if mode == "all" && provider != "x" {
						edit.RunAs = o.Principal
					}
					changes[0].Edits = []channel.Edit{edit}
					if provider != "email" {
						changes[0].Edits = append(changes[0].Edits, channel.Edit{IDs: []string{c.ID}, Field: "inbound." + kind, Op: "mode", Mode: "all"})
					}
					_, err = db.Permissions(ctx, p.ID, changes, true)
					require.NoError(t, err)
				}
				setAccess("all")
				if change == "different task sender" {
					testManagedChannelHandoff(t, h, env, o, *in, setAccess)
					return
				}
				if scope == models.ThreadInputScopeTask {
					task := &models.Task{ProjectID: p.ID, Title: "Follow-ups", Category: models.CategoryActive, Status: models.StatusCompleted, AgentID: &agent.ID}
					require.NoError(t, env.Tasks.Create(ctx, task))
					in.TaskID = task.ID
					require.NoError(t, env.ThreadInputs.CreateQueued(persistence.WithFollowupOrigin(ctx, o), in))
				} else {
					ok, err := db.Accept(ctx, channel.Event{Origin: o, Lease: "lease", ID: "111", Checkpoint: "111", Kind: event, TargetKind: kind, WorkKind: "input"}, func(tx persistence.Tx) (string, error) {
						err := env.ThreadInputs.CreateQueuedInTx(ctx, tx, in)
						return in.ID, err
					})
					require.NoError(t, err)
					require.True(t, ok)
				}
				web := &models.ThreadInput{Scope: scope, TaskID: in.TaskID, ProjectID: p.ID, AgentConfigID: agent.ID, Content: "authorized web message", Source: models.TaskOriginWeb}
				require.NoError(t, env.ThreadInputs.CreateQueued(ctx, web))
				if change == "connection disabled" {
					c.Enabled = false
					require.NoError(t, db.Save(ctx, c, c.Revision))
				} else {
					setAccess("off")
				}
				if scope == models.ThreadInputScopeTask {
					h.PromoteQueuedTaskThreadInput(in.TaskID)
				} else {
					h.PromoteQueuedChatInput(p.ID)
				}
				first, err := env.ThreadInputs.GetByID(ctx, in.ID)
				require.NoError(t, err)
				require.Equal(t, models.ThreadInputCancelled, first.InputStatus)
				require.Empty(t, first.RunExecutionID)
				require.Eventually(t, func() bool {
					next, err := env.ThreadInputs.GetByID(ctx, web.ID)
					if err != nil || next == nil || next.InputStatus != models.ThreadInputApplied {
						return false
					}
					run, err := env.Executions.GetByID(ctx, next.RunExecutionID)
					return err == nil && run != nil && run.Status == models.ExecCompleted && run.PromptSent == web.Content
				}, 3*time.Second, 10*time.Millisecond)
				require.Equal(t, 1, caller.CallCount())
			})
		}
	}
}

// The sender of a new turn can differ from the original channel's Run as user.
func testManagedChannelHandoff(t *testing.T, h *Handler, env *teststores.Env, caller channel.Origin, input models.ThreadInput, setAccess func(string)) {
	owner := targetOwnerContext(t)
	db := env.ChannelConnections
	router := service.NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	manager := channel.NewManager(1, db)
	defer manager.Shutdown(owner)
	router.ConfigureConnections(db, manager, db.Authorize)
	router.SetProjectAuthorization(service.NewProjectAccessService(env.ProjectAccess), false)
	router.OpenNative(nil, nil, "")
	router.OpenBots(nil, nil, nil)
	h.SetChannelMessageRouter(router)
	actor, err := h.followupUserContext(owner, caller.Principal)
	require.NoError(t, err)
	admission := persistence.WithFollowupOrigin(actor, caller)
	// Keep the original conversation, even when its connection is no longer active.
	c := channel.Connection{ID: "original", Provider: "email", Account: "support@example.org", Scope: "imap.example.org", CredentialRef: "channel_mailboxes", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true}
	kind, sender, target := "email", "alice@example.org", "alice@example.org"
	switch caller.Provider {
	case models.TaskOriginEmail:
		c.Provider, c.Scope, c.Account, c.CredentialRef = "telegram", "telegram", "55", "channel_bots"
		kind, sender, target = "chat", "66", "-88"
	case models.TaskOriginX:
		c.Provider, c.Scope, c.Account, c.CredentialRef = "discord", "discord", "55", "channel_bots"
		kind, sender, target = "channel", "66", "88"
	}
	require.NoError(t, db.Save(owner, c, 0))
	require.NoError(t, db.Assign(owner, input.ProjectID, c.ID, true, false, 0))
	original, err := db.Resolve(owner, input.ProjectID, c.Provider, c.ID)
	require.NoError(t, err)
	original.Principal, original.Sender, original.TargetKind, original.EmailVerified = models.BootstrapUserID, sender, kind, c.Provider == models.TaskOriginEmail
	original.Conversation, original.AdmissionTarget = target, target
	c.Enabled = false
	require.NoError(t, db.Save(owner, c, original.Revision))
	for _, queued := range []bool{false, true} {
		task := models.Task{ProjectID: input.ProjectID, Title: fmt.Sprintf("Channel handoff queued=%t", queued), CreatedVia: c.Provider, Category: models.CategoryActive, Status: models.StatusCompleted, AgentID: &input.AgentConfigID}
		require.NoError(t, env.Tasks.CreateWithGoalAndCallback(owner, &task, nil, func(tx persistence.Tx) error { return db.Remember(owner, tx, "task", task.ID, original) }))
		in := input
		in.TaskID = task.ID
		exec := models.Execution{TaskID: task.ID, AgentConfigID: in.AgentConfigID, PromptSent: in.Content, IsFollowup: true}
		if queued {
			require.NoError(t, env.ThreadInputs.CreateQueued(admission, &in))
			h.PromoteQueuedTaskThreadInput(task.ID)
			row, err := env.ThreadInputs.GetByID(owner, in.ID)
			require.NoError(t, err)
			require.Equal(t, models.ThreadInputApplied, row.InputStatus)
			exec.ID = row.RunExecutionID
			// The fixture has no live bot listeners. Wait for the handler to release the turn.
			require.Eventually(t, func() bool {
				run, err := env.Executions.GetByID(owner, exec.ID)
				if err != nil || run == nil || run.AuthorUserID != caller.Principal {
					return false
				}
				if channel.IsBot(caller.Provider) {
					return run.Status == models.ExecFailed && run.ErrorMessage == "Channel authorization unavailable"
				}
				return run.Status == models.ExecCompleted
			}, 5*time.Second, 10*time.Millisecond)
		} else {
			started, err := env.Executions.CreateDirectTaskFollowupOrQueue(admission, &exec, &in)
			require.NoError(t, err)
			require.True(t, started)
		}
		params := streamingResponseParams{TaskID: task.ID, ProjectID: in.ProjectID, ExecID: exec.ID, ChannelReply: channelReplyFromThreadInput(in), Surface: surfaceForThreadInput(in), IsTaskFollowup: true, InputOrigin: in.Source}
		require.NoError(t, h.requireFollowupAccess(actor, params))
		require.ErrorIs(t, h.requireFollowupAccess(owner, params), authz.ErrDenied)
		got, err := db.WorkOrigin(actor, task.ID, exec.ID)
		require.NoError(t, err)
		require.Equal(t, caller, got)
		got, err = db.Origin(owner, "task", task.ID)
		require.NoError(t, err)
		require.Equal(t, original, got)
		setAccess("off")
		require.ErrorIs(t, h.requireFollowupAccess(actor, params), authz.ErrDenied)
		setAccess("all")
		if queued {
			require.NoError(t, env.ProjectAccess.SetMember(owner, models.BootstrapUserID, task.ProjectID, caller.Principal, "viewer"))
			require.ErrorIs(t, h.requireFollowupAccess(actor, params), authz.ErrDenied)
		}
	}
}
