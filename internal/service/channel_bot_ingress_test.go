package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestChannelSharedBots(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		for _, authOff := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/authOff=%t", provider, authOff), func(t *testing.T) {
				env := teststores.New(t)
				ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
				db := env.ChannelConnections
				b := &models.Project{Name: "Other"}
				require.NoError(t, env.Projects.Create(ctx, b))
				require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
				llm := NewLLMService(env.LLMConfigs, env.Executions, env.Tasks, env.Projects, env.Schedules, env.Attachments)
				worker := NewWorkerService(llm, 0, env.Projects)
				worker.SetRunAuthorization(env.RunIdentities, env.Organizations, env.ProjectAccess, authOff)
				actor := models.BootstrapUserID
				var mapping models.ChannelSenderMapping
				if !authOff {
					actor = discordTestMember(t, env, "sender")
					require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, b.ID, actor, "editor"))
					mapping.ApplicationUserID = actor
				}
				tasks := NewTaskService(env.Tasks, env.Attachments, worker)
				scope, sender, kind := provider, "71", "channel"
				if provider == "slack" {
					scope, sender = "T1", "U1"
				}
				if provider == "telegram" {
					kind = "user" // Positive private chat IDs use the DM admission rule.
				}
				c := channel.Connection{Provider: provider, Scope: scope, ID: "bot", Account: "42", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "fixture"}
				require.NoError(t, db.Save(ctx, c, 0))
				for _, pid := range []string{"default", b.ID} {
					require.NoError(t, db.Assign(ctx, pid, c.ID, true, false, 0))
					o, err := db.Resolve(ctx, pid, provider, c.ID)
					require.NoError(t, err)
					require.NoError(t, db.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: sender, RunAs: actor}, false))
					nativePolicy(t, ctx, db, pid, provider, nativeMode("inbound."+kind, "all"), nativeMode("inbound.sender", "all"))
				}
				r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
				r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), authOff)
				r.ConfigureConnections(db, channel.NewManager(2, db), db.Authorize)
				defer r.manager.Shutdown(ctx)
				calls := make(chan ChannelChatRunRequest, 10)
				runner := func(_ context.Context, req ChannelChatRunRequest) { calls <- req }
				var send func(int) bool
				switch provider {
				case "slack":
					mapping.TeamID = scope
					require.NoError(t, env.SlackAuth.Create(ctx, &models.SlackAuthorizedUser{ProjectID: "default", SlackUserID: sender, DisplayName: "Sam", ChannelSenderMapping: mapping}))
					svc := NewSlackService(env.Settings, env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, tasks, llm, worker, env.SlackUserProjects, env.SlackTaskContexts, env.SlackAuth)
					svc.channelMessageRouter = r
					svc.threadInputRepo = env.ThreadInputs
					svc.SetChannelChatRunner(runner)
					send = func(i int) bool {
						ack := false
						svc.processIncoming(t.Context(), slackIncomingMessage{TeamID: scope, BotID: "42", UserID: sender, ChannelID: "C1", EventKey: fmt.Sprint(i), Source: provider, Text: "hello"}, func() { ack = true })
						return ack
					}
				case "discord":
					require.NoError(t, env.DiscordAuth.Create(ctx, &models.DiscordAuthorizedUser{ProjectID: "default", DiscordUserID: sender, DisplayName: "Sam", ChannelSenderMapping: mapping}))
					svc := NewDiscordService(env.Settings, env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, tasks, llm, worker, env.DiscordAuth, env.DiscordTaskContexts)
					svc.channelMessageRouter = r
					svc.threadInputRepo = env.ThreadInputs
					svc.SetChannelChatRunner(runner)
					send = func(i int) bool {
						svc.processIncomingMessage(discordIncomingMessage{BotID: "42", ChannelID: "123", GuildID: "99", MessageID: fmt.Sprint(i), UserID: sender, Source: provider, Text: "hello"})
						return true
					}
				case "telegram":
					require.NoError(t, env.TelegramAuth.Create(ctx, &models.TelegramAuthorizedUser{TelegramUserID: 71, TelegramUsername: "sam", ChannelSenderMapping: mapping}))
					svc := &TelegramService{workerSvc: worker, telegramAuthRepo: env.TelegramAuth, projectRepo: env.Projects, llmConfigRepo: env.LLMConfigs, taskSvc: tasks, taskRepo: env.Tasks, execRepo: env.Executions, threadInputRepo: env.ThreadInputs, channelMessageRouter: r}
					svc.SetChannelChatRunner(runner)
					send = func(i int) bool {
						return svc.handleTelegramUpdate(context.WithValue(t.Context(), telegramBotKey{}, "42"), tgbotapi.Update{UpdateID: i, Message: &tgbotapi.Message{From: &tgbotapi.User{ID: 71, UserName: "sam"}, Chat: &tgbotapi.Chat{ID: 71}, Text: "hello"}})
					}
				}
				failed := false
				r.policy = func(ctx context.Context, a channel.Action) error {
					if a.Origin.Project == b.ID && !failed {
						failed = true
						return context.DeadlineExceeded
					}
					return db.Authorize(ctx, a)
				}
				require.Equal(t, provider == "discord", send(1))
				require.True(t, failed)
				require.True(t, send(1))
				require.True(t, send(1))
				var projects []string
				for range 2 {
					select {
					case req := <-calls:
						o, err := db.Origin(ctx, "execution", req.ExecID)
						require.NoError(t, err)
						require.Equal(t, c.ID, o.ConnectionID)
						require.Equal(t, actor, o.Principal)
						require.Equal(t, req.ProjectID, o.Project)
						require.Equal(t, c.ID, req.ReplyContext.ConnectionID)
						history, err := env.Executions.ListChatHistory(persistence.WithChannelHistory(ctx, c.ID), o.Project, 10)
						require.NoError(t, err)
						require.Len(t, history, 1)
						require.Equal(t, req.ExecID, history[0].ID)
						other, err := env.Executions.ListChatHistory(persistence.WithChannelHistory(ctx, "other"), o.Project, 10)
						require.NoError(t, err)
						require.Empty(t, other)

						projects = append(projects, o.Project)
					case <-time.After(time.Second):
						t.Fatal("missing project delivery", projects)
					}
				}
				require.ElementsMatch(t, []string{"default", b.ID}, projects)
				nativePolicy(t, ctx, db, b.ID, provider, nativeMode("inbound.sender", "off"))
				require.True(t, send(2))
				require.True(t, send(2))
				a, err := db.Assignment(ctx, "default", c.ID)
				require.NoError(t, err)
				require.NoError(t, db.Assign(ctx, "default", c.ID, false, false, a.Revision))
				require.True(t, send(3))
				for _, pid := range projects {
					pending, err := env.ThreadInputs.ListPendingForChat(ctx, pid)
					require.NoError(t, err)
					if pid == b.ID {
						require.Empty(t, pending)
					} else {
						require.Len(t, pending, 1)
						require.Equal(t, c.ID, pending[0].ConnectionID)
					}
				}
			})
		}
	}
}

func TestBotRetryAfterConnectionEdit(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			env := teststores.New(t)
			db := env.ChannelConnections
			db.(interface{ SetEmailAuthOff(bool) }).SetEmailAuthOff(true)
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
			other := &models.Project{Name: "Other"}
			require.NoError(t, env.Projects.Create(ctx, other))
			c := channel.Connection{ID: "bot", Provider: provider, Scope: provider, Account: "42", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "channel_bots", Revision: 1}
			msg := botMessage{connection: c.ID, provider: provider, scope: c.Scope, account: c.Account, id: "event", sender: "71", conversation: "123", kind: "channel", lease: "before"}
			switch provider {
			case "slack":
				msg.sender, msg.conversation = "U1", "C1"
			case "telegram":
				msg.kind, msg.conversation = "chat", "-123"
			}
			msg.target = msg.conversation
			require.NoError(t, db.Save(ctx, c, 0))
			require.NoError(t, db.Acquire(ctx, c, msg.lease))
			for _, pid := range []string{"default", other.ID} {
				require.NoError(t, db.Assign(ctx, pid, c.ID, true, false, 0))
				o, err := db.Resolve(ctx, pid, provider, c.ID)
				require.NoError(t, err)
				require.NoError(t, db.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: msg.sender, RunAs: models.BootstrapUserID}, false))
				nativePolicy(t, ctx, db, pid, provider, nativeMode("inbound."+msg.kind, "all"), nativeMode("inbound.sender", "all"))
			}
			r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
			r.ConfigureConnections(db, channel.NewManager(2, db), db.Authorize)
			defer r.manager.Shutdown(ctx)
			var created []string
			deliver := func(actor context.Context) bool {
				e := actor.Value(botDeliveryKey{}).(channel.Event)
				if e.Origin.Project == other.ID && e.Lease == "before" {
					return false
				}
				_, err := r.acceptBot(actor, e, "task", func(persistence.Tx) (string, error) {
					created = append(created, e.Origin.Project)
					return persistence.NewID(), nil
				})
				require.NoError(t, err)
				return true
			}
			require.False(t, r.receiveInstallation(ctx, msg, deliver))
			require.Equal(t, []string{"default"}, created)
			revoked := msg
			revoked.id = "pending-before-revocation"
			require.False(t, r.receiveInstallation(ctx, revoked, func(context.Context) bool { return false }))

			c.DisplayName = "Renamed"
			require.NoError(t, db.Save(ctx, c, c.Revision))
			c.Revision++
			require.False(t, r.receiveInstallation(ctx, msg, deliver), "old lease must be fenced")
			msg.lease = "after"
			require.NoError(t, db.Acquire(ctx, c, msg.lease))
			changed := msg
			changed.parent = "different-thread"
			require.True(t, r.receiveInstallation(ctx, changed, deliver))
			require.Equal(t, []string{"default"}, created)
			require.True(t, r.receiveInstallation(ctx, msg, deliver))
			require.True(t, r.receiveInstallation(ctx, msg, deliver))
			require.Equal(t, []string{"default", other.ID}, created)

			nativePolicy(t, ctx, db, other.ID, provider, nativeMode("inbound.sender", "off"))
			revoked.lease = msg.lease
			created = nil
			require.True(t, r.receiveInstallation(ctx, revoked, deliver))
			require.Equal(t, []string{"default"}, created)
		})
	}
}
