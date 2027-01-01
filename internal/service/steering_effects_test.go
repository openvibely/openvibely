package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type allowedTelegramDrafts struct{ persistence.ChannelStore }

func (allowedTelegramDrafts) AllowBotDraft(context.Context, channel.Action) error { return nil }

func TestSteeringRecheckAfterMailAcknowledgement(t *testing.T) {
	env := teststores.New(t)
	user := func(id string) context.Context {
		return models.WithPrincipal(t.Context(), models.Principal{UserID: id, OrgID: models.DefaultOrgID})
	}
	owner := user(models.BootstrapUserID)
	alice, bob := user(discordTestMember(t, env, "alice")), discordTestMember(t, env, "bob")
	task := &models.Task{ProjectID: "default", Title: "Collaboration", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2}
	require.NoError(t, env.Tasks.Create(alice, task))
	run := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, env.Executions.Create(alice, run))
	_, err := PostTaskMessage(user(bob), env.Tasks, task.ProjectID, task.ID, "", "Add the tests")
	require.NoError(t, err)
	svc := &LLMService{taskRepo: env.Tasks, threadInputRepo: env.ThreadInputs}
	ctx, err := svc.WithTaskMailbox(alice, task.ID, run.ID)
	require.NoError(t, err)
	require.Positive(t, pendingMailID(ctx))
	require.NoError(t, AcknowledgeTaskMail(ctx))
	ws := NewWorktreeService(env.Tasks, env.Projects, env.Settings)
	ws.SetLLMService(svc)
	require.NoError(t, ws.checkGitParticipants(ctx, run.ID))
	calls := 0
	tools := GuardSteeredTools(&llmcontracts.RuntimeTools{Executor: func(context.Context, string, json.RawMessage) (string, bool, bool, error) {
		calls++
		return "ok", true, false, nil
	}}, env.ThreadInputs, run.ID)
	_, _, _, err = tools.Executor(ctx, "test", nil)
	require.NoError(t, err)
	db := env.ChannelConnections
	m := channel.NewManager(1, db)
	defer m.Shutdown(owner)
	started, writes := make(chan channel.Generation, 1), make(chan channel.Action, 2)
	m.Register("slack", func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
		return &channelFixture{c, started, writes}, nil
	})
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	r.ConfigureConnections(db, m, db.Authorize)
	r.SetSteeringInputs(env.ThreadInputs)
	c := channel.Connection{ID: "shared", Provider: "slack", Scope: "T1", Account: "U1", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "fixture"}
	require.NoError(t, db.Save(owner, c, 0))
	require.NoError(t, db.Assign(owner, task.ProjectID, c.ID, true, true, 0))
	nativePolicy(t, owner, db, task.ProjectID, c.Provider, nativeMode("actions.send", "ask"), nativeMode("outbound.channel", "all"))
	require.NoError(t, r.ReloadConnections(owner))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("missing test runtime")
	}
	req := SendMessageRequest{ConnectionID: c.ID, Target: "slack:C1", Message: "review me"}
	require.Equal(t, channel.ErrReview.Error(), r.ForWork(task.ID, run.ID).Send(ctx, task.ProjectID, req).Error)
	alerts, err := env.Alerts.ListByProject(owner, task.ProjectID, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	preview := &ChannelMessageRouter{connections: allowedTelegramDrafts{db}, steeringInputs: env.ThreadInputs}
	origin := channel.Origin{Provider: "telegram", Conversation: "71"}
	require.True(t, preview.canPreviewTelegram(ctx, run.ID, origin, "first draft"))
	require.NoError(t, env.ProjectAccess.SetMember(owner, models.BootstrapUserID, task.ProjectID, bob, "viewer"))
	require.False(t, preview.canPreviewTelegram(ctx, run.ID, origin, "next draft"))
	_, handled, failed, err := tools.Executor(ctx, "test", nil)
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	require.True(t, handled && failed)
	require.Equal(t, 1, calls)
	require.Error(t, ws.checkGitParticipants(ctx, run.ID))
	handled, err = r.ReviewChannelAction(owner, task.ProjectID, alerts[0].ID, "approved")
	require.NoError(t, err)
	require.True(t, handled)
	require.Empty(t, writes)
	require.NoError(t, env.Executions.Complete(alice, run.ID, models.ExecCompleted, "done", "", 0, 0))
	next := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, IsFollowup: true}
	require.NoError(t, env.Executions.Create(alice, next))
	require.NoError(t, ws.checkGitParticipants(alice, next.ID))
	nativePolicy(t, owner, db, task.ProjectID, c.Provider, nativeMode("actions.send", "allow"))
	require.True(t, r.ForWork(task.ID, next.ID).Send(alice, task.ProjectID, req).OK)
	require.Len(t, writes, 1)
	require.Equal(t, next.ID, (<-writes).ExecutionID)
}
