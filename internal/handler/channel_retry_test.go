package handler

import (
	"context"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

type retryDiscordFixture struct {
	started chan channel.Generation
	sent    []channel.Action
}

func (*retryDiscordFixture) Identity() (string, string) { return "fixture", "42" }
func (f *retryDiscordFixture) Run(ctx context.Context, g channel.Generation) error {
	f.started <- g
	<-ctx.Done()
	return ctx.Err()
}
func (*retryDiscordFixture) Close() {}
func (*retryDiscordFixture) DiscordThreadParent(_ context.Context, id string) (string, error) {
	if id != "222" {
		return "", channel.ErrUnavailable
	}
	return "111", nil
}
func (f *retryDiscordFixture) Send(_ context.Context, a channel.Action) channel.Result {
	f.sent = append(f.sent, a)
	return channel.Result{OK: true}
}

func TestChannelQueuedWebRetryRepliesToDiscordThread(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	project := tc.CreateProject().WithName("retry").Build()
	agent := tc.CreateLLMConfig().WithName("fixture").Build()
	task := tc.CreateTask(project.ID).WithTitle("retry").WithStatus(models.StatusRunning).Build()
	failed := tc.CreateExecution(task.ID, agent.ID).WithStatus(models.ExecFailed).WithPromptSent("try again").Build()
	busy := tc.CreateExecution(task.ID, agent.ID).Build()
	store := tc.stores.ChannelConnections
	manager := channel.NewManager(1, store)
	defer manager.Shutdown(ctx)
	fixture := &retryDiscordFixture{started: make(chan channel.Generation, 1)}
	manager.Register("discord", func(context.Context, channel.Connection) (channel.Runtime, error) { return fixture, nil })
	router := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.settingsRepo)
	router.ConfigureConnections(store, manager, func(context.Context, channel.Action) error { return nil })
	tc.handler.SetChannelMessageRouter(router)
	c := channel.Connection{ID: "bot", Provider: "discord", Account: "42", Scope: "fixture", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
	require.NoError(t, store.Save(ctx, c, 0))
	require.NoError(t, store.Assign(ctx, project.ID, c.ID, true, false, 0))
	require.NoError(t, router.ReloadConnections(ctx))
	var g channel.Generation
	select {
	case g = <-fixture.started:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture startup timed out")
	}
	o, err := store.Inbound(ctx, c.ID, "222", "111")
	require.NoError(t, err)
	o.Principal, o.Sender, o.TargetKind, o.Parent = models.BootstrapUserID, "user", "channel", "333"
	o.AdmissionTarget = "111"
	accepted, err := store.Accept(ctx, channel.Event{Origin: o, Route: o.AdmissionTarget, TargetKind: o.TargetKind, Lease: g.Lease, Kind: "message", ID: "event", WorkKind: "execution"}, func(persistence.Tx) (string, error) { return failed.ID, nil })
	require.NoError(t, err)
	require.True(t, accepted)
	retry := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, IsFollowup: true, Status: models.ExecRunning}
	input := &models.ThreadInput{AgentConfigID: agent.ID, Content: failed.PromptSent, Source: models.TaskOriginWeb, RetrySourceExecutionID: failed.ID}
	started, err := tc.execRepo.CreateDirectTaskFollowupOrQueue(ctx, retry, input)
	require.NoError(t, err)
	require.False(t, started)
	require.NoError(t, tc.execRepo.Complete(ctx, busy.ID, models.ExecCompleted, "done", "", 0, 0))
	require.NoError(t, tc.taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted))
	pending, err := tc.stores.ThreadInputs.ListPendingForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, models.TaskOriginWeb, pending[0].Source)
	require.NoError(t, tc.stores.ThreadInputs.ClaimQueuedForTaskExecutionWithModel(ctx, pending[0].ID, retry, task.AgentID, agent))
	tc.handler.sendChannelResponse(ctx, task, channelReplyFromThreadInput(pending[0]), "answer", "", 0, retry.ID)
	require.Len(t, fixture.sent, 1)
	require.Equal(t, o, fixture.sent[0].Origin)
	require.Equal(t, "222", fixture.sent[0].Target)
	require.Equal(t, "333", fixture.sent[0].Thread)
}
