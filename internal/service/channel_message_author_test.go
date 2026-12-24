package service

import (
	"context"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestChannelMessageAuthor(t *testing.T) {
	for _, tc := range []struct{ source, label string }{
		{"slack", "Slack (Sam)"},
		{"slack", "Slack"},
		{"discord", "Discord (Sam D)"},
		{"telegram", "Telegram (@sam)"},
		{"x", "X (@sam)"},
		{"email", "Email (sam@example.org)"},
	} {
		t.Run(tc.source, func(t *testing.T) {
			env := teststores.New(t)
			const uid = models.BootstrapUserID
			owner := models.WithPrincipal(t.Context(), models.Principal{UserID: uid, Username: "sam@ov.test"})
			ctx := owner
			binding := models.ChannelSenderMapping{ApplicationUserID: uid}
			switch tc.source {
			case "slack":
				binding.TeamID = "T1"
				display := "Sam"
				if tc.label == "Slack" {
					display = ""
				}
				require.NoError(t, env.SlackAuth.Create(owner, &models.SlackAuthorizedUser{ChannelSenderMapping: binding, ProjectID: "default", SlackUserID: "U1", DisplayName: display}))
				ctx = models.WithSlackIngressIdentity(owner, models.SlackIngressIdentity{UserID: uid, TeamID: "T1", ExternalUserID: "U1", ProjectID: "default"})
			case "discord":
				require.NoError(t, env.DiscordAuth.Create(owner, &models.DiscordAuthorizedUser{ChannelSenderMapping: binding, ProjectID: "default", DiscordUserID: "123", DisplayName: "Sam D"}))
				ctx = models.WithDiscordIngressIdentity(owner, models.DiscordIngressIdentity{UserID: uid, ExternalUserID: "123", ProjectID: "default"})
			case "telegram":
				require.NoError(t, env.TelegramAuth.Create(owner, &models.TelegramAuthorizedUser{ChannelSenderMapping: binding, ProjectID: "default", TelegramUserID: 123, TelegramUsername: "sam"}))
				ctx = models.WithTelegramIngressIdentity(owner, models.TelegramIngressIdentity{UserID: uid, ExternalUserID: 123})
			case "x":
				require.NoError(t, env.XAuth.Create(owner, &models.XAuthorizedUser{ApplicationUserID: uid, ProjectID: "default", XUserID: "123", Username: "older"}))
				ctx = models.WithXIngressIdentity(owner, models.XIngressIdentity{UserID: uid, InstallerUserID: uid, ExternalUserID: "123", ProjectID: "default"})
				ctx = models.WithChannelSenderName(ctx, tc.source, "@sam")
			case "email":
				// Exercise display metadata only. Email ingress still requires its own authorization.
				ctx = models.WithChannelSenderName(owner, tc.source, "sam@example.org")
			}
			agent := &models.LLMConfig{Name: "Author test", Provider: models.ProviderTest, Model: "test"}
			require.NoError(t, env.LLMConfigs.Create(owner, agent))
			worker := &WorkerService{runOrganizations: env.Organizations, runAccess: env.ProjectAccess}
			tasks := NewTaskService(env.Tasks, nil, worker)
			cb := events.NewChatBroadcaster()
			sub, err := cb.Subscribe()
			require.NoError(t, err)
			defer cb.Unsubscribe(sub)
			task := &models.Task{Title: "External message"}
			handled, _ := runChannelChatFirstTurn(ctx, channelChatIngressFirstTurnOptions{
				Platform: tc.source, Source: tc.source, ProjectID: "default", Message: "Hello",
				Task: task, TaskSvc: tasks, Agent: agent, TaskRepo: env.Tasks, ExecRepo: env.Executions,
				ChatBroadcaster: cb, ChannelChatRunner: func(context.Context, ChannelChatRunRequest) {},
			})
			require.True(t, handled)
			want := "sam@ov.test · " + tc.label
			var activeID string
			select {
			case ev := <-sub:
				require.Equal(t, want, ev.AuthorName)
				activeID = ev.ExecID
				saved, err := env.Executions.GetByID(owner, ev.ExecID)
				require.NoError(t, err)
				require.Equal(t, want, saved.AuthorName)
				require.Equal(t, uid, saved.AuthorUserID)
			case <-time.After(time.Second):
				t.Fatal("missing live event")
			}
			require.True(t, runChannelChatQueuedInput(ctx, channelChatIngressQueueOptions{
				TaskSvc: tasks, Platform: tc.source, Source: tc.source, ProjectID: "default",
				ActiveExecID: activeID, Message: "Next", AgentID: agent.ID,
				ThreadInputRepo: env.ThreadInputs, ChatBroadcaster: cb,
			}))
			select {
			case ev := <-sub:
				require.True(t, ev.Queued)
				require.Equal(t, want, ev.AuthorName)
				stored, err := env.ThreadInputs.GetByID(owner, ev.ExecID)
				require.NoError(t, err)
				require.Equal(t, want, stored.AuthorName)
			case <-time.After(time.Second):
				t.Fatal("missing queued event")
			}
			followup := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, IsFollowup: true, Status: models.ExecCompleted, PromptSent: "External"}
			require.NoError(t, env.Executions.Create(ctx, followup))
			require.Equal(t, want, followup.AuthorName)
			reply := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, IsFollowup: true, Status: models.ExecCompleted, PromptSent: "Web"}
			require.NoError(t, env.Executions.Create(owner, reply))
			require.Equal(t, "sam@ov.test", reply.AuthorName)
			worker.runAuthOff = true
			require.Empty(t, channelEventAuthor(tasks, want))
		})
	}
}
