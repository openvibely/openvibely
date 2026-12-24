package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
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

func TestChannelIngressMessageAuthor(t *testing.T) {
	for _, tc := range []struct{ source, label string }{
		{"slack", "Slack (Sam S)"},
		{"discord", "Discord (Sam D)"},
		{"telegram", "Telegram (@sam_t)"},
		{"x", "X (@sam_x)"},
	} {
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/auth=%t", tc.source, enabled), func(t *testing.T) {
				env := teststores.New(t)
				owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
				member := discordTestMember(t, env, "teammate")
				binding := models.ChannelSenderMapping{ApplicationUserID: member}
				require.NoError(t, env.LLMConfigs.Create(owner, &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
				llm := NewLLMService(env.LLMConfigs, env.Executions, env.Tasks, env.Projects, env.Schedules, env.Attachments)
				worker := NewWorkerService(llm, 0, env.Projects)
				worker.SetRunAuthorization(env.RunIdentities, env.Organizations, env.ProjectAccess, !enabled)
				tasks := NewTaskService(env.Tasks, env.Attachments, worker)
				cb := events.NewChatBroadcaster()
				sub, err := cb.Subscribe()
				require.NoError(t, err)
				defer cb.Unsubscribe(sub)
				var run ChannelChatRunRequest
				runner := func(_ context.Context, req ChannelChatRunRequest) { run = req }
				switch tc.source {
				case "slack":
					binding.TeamID = "T1"
					require.NoError(t, env.SlackAuth.Create(owner, &models.SlackAuthorizedUser{ProjectID: "default", SlackUserID: "U1", DisplayName: "Sam S", ChannelSenderMapping: binding}))
					svc := NewSlackService(env.Settings, env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, tasks, llm, worker, env.SlackUserProjects, env.SlackTaskContexts, env.SlackAuth)
					svc.postMessageFn = func(string, string, string) (string, error) { return "ack", nil }
					svc.SetChatBroadcaster(cb)
					svc.SetChannelChatRunner(runner)
					svc.processIncomingMessage(slackIncomingMessage{TeamID: "T1", UserID: "U1", ChannelID: "C1", Source: tc.source, Text: "hello"})
				case "discord":
					require.NoError(t, env.DiscordAuth.Create(owner, &models.DiscordAuthorizedUser{ProjectID: "default", DiscordUserID: "123", DisplayName: "Old", ChannelSenderMapping: binding}))
					svc := NewDiscordService(env.Settings, env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, tasks, llm, worker, env.DiscordAuth, env.DiscordTaskContexts)
					svc.discordUserProjectRepo = env.DiscordUserProjects
					svc.sendMessageFunc = func(string, string, string) (string, error) { return "ack", nil }
					svc.SetChatBroadcaster(cb)
					svc.SetChannelChatRunner(runner)
					svc.processIncomingMessage(discordIncomingMessage{ChannelID: "channel", MessageID: "message", UserID: "123", Username: "Sam D", Source: tc.source, Text: "hello"})
				case "telegram":
					require.NoError(t, env.TelegramAuth.Create(owner, &models.TelegramAuthorizedUser{TelegramUserID: 71, TelegramUsername: "old", ChannelSenderMapping: binding}))
					svc := &TelegramService{workerSvc: worker, telegramAuthRepo: env.TelegramAuth, projectRepo: env.Projects, llmConfigRepo: env.LLMConfigs,
						taskSvc: tasks, taskRepo: env.Tasks, execRepo: env.Executions, userProjects: map[int64]string{71: "default"}, sendMessageFunc: func(int64, string) {}}
					svc.SetChatBroadcaster(cb)
					svc.SetChannelChatRunner(runner)
					require.True(t, svc.handleChatMessageWithDurableHandoff(t.Context(), &tgbotapi.Message{From: &tgbotapi.User{ID: 71, UserName: "sam_t"}, Chat: &tgbotapi.Chat{ID: 71}, Text: "hello"}, nil))
				case "x":
					require.NoError(t, env.XAuth.Create(owner, &models.XAuthorizedUser{ProjectID: "default", XUserID: "123", Username: "old", ApplicationUserID: member}))
					require.NoError(t, env.Settings.Set(owner, XSettingAccountID, "bot"))
					svc := NewXService(XCredentials{}, env.Settings, env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, tasks)
					defer svc.cancel()
					svc.SetRepositories(env.XAuth, env.XUserProjects, env.XTaskContexts, env.XInboundReceipts, env.ThreadInputs)
					svc.SetCredentialAuthorization(worker)
					svc.SetRuntime(nil, cb, nil, runner, nil, nil, nil, nil)
					svc.me = XUser{ID: "bot", Username: "openvibely"}
					svc.SetAPI(&fakeXAPI{me: svc.me})
					ok, err := svc.processMention(owner, XTweet{ID: "100", AuthorID: "123", Text: "@openvibely hello"}, XUser{ID: "123", Username: "sam_x"})
					require.NoError(t, err)
					require.True(t, ok)
				}
				require.NotEmpty(t, run.ExecID)
				select {
				case ev := <-sub:
					require.Equal(t, run.ExecID, ev.ExecID)
					require.Equal(t, tc.source, ev.Source)
					saved, err := env.Executions.GetByID(owner, run.ExecID)
					require.NoError(t, err)
					if enabled {
						require.Equal(t, member, saved.AuthorUserID)
						require.Equal(t, "teammate · "+tc.label, ev.AuthorName)
						require.Equal(t, ev.AuthorName, saved.AuthorName)
					} else {
						require.Empty(t, ev.AuthorName)
					}
				case <-time.After(time.Second):
					t.Fatal("missing live message")
				}
			})
		}
	}
}
