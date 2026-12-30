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
				// Override one source in the second project only. Redelivery must not create another task.
				rows, _, err := r.ProjectChannels(ctx, b.ID, nil, true)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				target := map[string]string{"telegram": "71", "discord": "123", "slack": "C1"}[provider]
				rows[0].Routes = []models.ChannelRule{{Destination: "off"}, {Source: target, Destination: "task", Title: "Bug {{message}}", Prompt: "Fix {{message}}", Priority: 3, Defaults: models.WebhookTaskDefaults{Category: models.CategoryBacklog}, Auto: models.GitCreatePR, Branch: "develop"}}
				_, _, err = r.ProjectChannels(ctx, b.ID, rows, true)
				require.NoError(t, err)
				if !authOff {
					// An editor may create ordinary tasks, but not configure Git automation.
					send(5)
					blocked, err := env.Tasks.ListByProject(ctx, b.ID, string(models.CategoryBacklog))
					require.NoError(t, err)
					require.Empty(t, blocked)
					rows, _, err = r.ProjectChannels(ctx, b.ID, nil, true)
					require.NoError(t, err)
					rows[0].Routes[1].Auto = models.GitOff
					rows[0].Routes[1].Branch = ""
					_, _, err = r.ProjectChannels(ctx, b.ID, rows, true)
					require.NoError(t, err)
				}
				require.True(t, send(4))
				require.True(t, send(4))
				created, err := env.Tasks.ListByProject(ctx, b.ID, string(models.CategoryBacklog))
				require.NoError(t, err)
				require.Len(t, created, 1)
				require.Equal(t, "Bug hello", created[0].Title)
				require.Equal(t, "Fix hello", created[0].Prompt)
				if authOff {
					require.Equal(t, "develop", created[0].MergeTargetBranch)
				} else {
					require.False(t, created[0].HasGitAutomation())
				}
				user, err := env.RunIdentities.TaskUser(ctx, created[0].ID)
				require.NoError(t, err)
				require.Equal(t, actor, user)
				origin, err := db.Origin(ctx, "task", created[0].ID)
				require.NoError(t, err)
				require.Equal(t, actor, origin.Principal)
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
						expected := 2
						if !authOff {
							expected++
						}
						require.Len(t, pending, expected)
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
			// Revoke one project's permission after routing approved it but
			// before the queue freezes the recipients. Redelivery after restore
			// must still be limited to the other project.
			r.policy = func(actor context.Context, a channel.Action) error {
				if err := db.Authorize(actor, a); err != nil {
					return err
				}
				if a.Origin.Project == other.ID {
					nativePolicy(t, ctx, db, other.ID, provider, nativeMode("inbound."+msg.kind, "off"))
				}
				return nil
			}
			during := msg
			during.id, during.payload = "during-revocation", []byte("original")
			require.True(t, r.receiveInstallation(ctx, during))
			r.policy = db.Authorize
			nativePolicy(t, ctx, db, other.ID, provider, nativeMode("inbound."+msg.kind, "all"))
			require.True(t, r.receiveInstallation(ctx, during))
			denied, err := r.InboundMessages(ctx, other.ID)
			require.NoError(t, err)
			require.Empty(t, denied)
			allowed, err := r.InboundMessages(ctx, "default")
			require.NoError(t, err)
			require.Len(t, allowed, 1)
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
			now := time.Now().Add(time.Second)
			r.inboundNow = func() time.Time { return now }
			require.True(t, r.processInbound(ctx, c.ID, msg.lease, func(actor context.Context, e channel.Event, payload []byte) bool {
				require.Equal(t, during.id, e.ID)
				return deliver(actor)
			}))
			require.Equal(t, []string{"default"}, created)
			created = nil
			msg.payload = []byte("first")
			resume := func(actor context.Context, e channel.Event, payload []byte) bool {
				require.Equal(t, "first", string(payload))
				return deliver(actor)
			}
			process := func() bool { return r.processInbound(ctx, c.ID, msg.lease, resume) }
			require.True(t, r.receiveInstallation(ctx, msg))
			require.True(t, process())
			require.True(t, process())
			require.False(t, process())
			require.Equal(t, []string{"default"}, created)
			revoked := msg
			revoked.id = "pending-before-revocation"
			require.True(t, r.receiveInstallation(ctx, revoked))
			c.DisplayName = "Renamed"
			require.NoError(t, db.Save(ctx, c, c.Revision))
			c.Revision++
			require.False(t, r.receiveInstallation(ctx, msg))
			msg.lease = "after"
			require.NoError(t, db.Acquire(ctx, c, msg.lease))
			msg.payload = []byte("changed")
			require.True(t, r.receiveInstallation(ctx, msg))
			now = now.Add(time.Second)
			require.True(t, process())
			require.Equal(t, []string{"default", other.ID}, created)
			nativePolicy(t, ctx, db, other.ID, provider, nativeMode("inbound.sender", "off"))
			created = nil
			nativePolicy(t, ctx, db, other.ID, provider, nativeMode("inbound.sender", "all"))
			require.True(t, process())
			require.False(t, process())
			require.Equal(t, []string{"default"}, created)
		})
	}
}

func inboundAccessFixture(t *testing.T, provider string) (*teststores.Env, context.Context, string, channel.Connection, botMessage, *ChannelMessageRouter) {
	t.Helper()
	env := teststores.New(t)
	db := env.ChannelConnections
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	actor := discordTestMember(t, env, "sender")
	c := channel.Connection{ID: "original", Provider: provider, Scope: provider, Account: "42", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "channel_bots", Revision: 1}
	msg := botMessage{connection: c.ID, provider: provider, scope: c.Scope, account: c.Account, id: "first", sender: "71", conversation: "123", kind: "channel", lease: "before", payload: []byte("body")}
	switch provider {
	case "slack":
		msg.sender, msg.conversation = "U1", "C1"
	case "telegram":
		msg.kind, msg.conversation = "chat", "-123"
	}
	msg.target = msg.conversation
	require.NoError(t, db.Save(ctx, c, 0))
	require.NoError(t, db.Assign(ctx, "default", c.ID, true, false, 0))
	require.NoError(t, db.Acquire(ctx, c, msg.lease))
	allow := nativeMode("inbound.sender", "all")
	allow.RunAs = actor
	nativePolicy(t, ctx, db, "default", provider, allow, nativeMode("inbound."+msg.kind, "all"))
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	r.ConfigureConnections(db, nil, db.Authorize)
	return env, ctx, actor, c, msg, r
}

func TestChannelInboundOwnershipTransfer(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			env, ctx, actor, c, msg, r := inboundAccessFixture(t, provider)
			access := NewProjectAccessService(env.ProjectAccess)
			policy, err := access.Policy(ctx, "default")
			require.NoError(t, err)
			transfer := func(owner string) {
				t.Helper()
				policy.OwnerUserID = owner
				require.NoError(t, access.Update(ctx, *policy))
			}

			// Ownership is the Run as user's only grant for the first message.
			transfer(actor)
			require.NoError(t, access.SetMember(ctx, "default", actor, ""))
			require.True(t, r.receiveInstallation(ctx, msg))
			transfer(models.BootstrapUserID)
			transfer(actor)
			rows, err := r.InboundMessages(ctx, "default")
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "failed", rows[0].Status)
			require.False(t, rows[0].Retryable)
			require.Error(t, r.ChangeInbound(ctx, "default", rows[0].ID, rows[0].Version, "retry"))

			// A new message survives the same transfer with an editor grant.
			require.NoError(t, access.SetMember(ctx, "default", actor, "editor"))
			msg.id = "second"
			require.True(t, r.receiveInstallation(ctx, msg))
			transfer(models.BootstrapUserID)
			r.inboundNow = func() time.Time { return time.Now().Add(time.Minute) }
			var accepted string
			require.True(t, r.processInbound(t.Context(), c.ID, msg.lease, func(ctx context.Context, e channel.Event, _ []byte) bool {
				_, err := r.acceptBot(ctx, e, "task", func(persistence.Tx) (string, error) {
					accepted = e.ID
					return "accepted", nil
				})
				require.NoError(t, err)
				return true
			}))
			require.Equal(t, "second", accepted)
		})
	}
}

func TestChannelInboundOrgRoleChange(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			env, ctx, actor, c, msg, r := inboundAccessFixture(t, provider)
			change := func(role string, remove bool) {
				t.Helper()
				require.NoError(t, env.Organizations.ChangeMember(ctx, models.BootstrapUserID, actor, role, remove))
			}
			change("admin", false)
			// The actor keeps an explicit editor grant on default. The other projects
			// depend on organization admin rights for edit access.
			var lost []string
			for _, role := range []string{"", "viewer"} {
				project := &models.Project{Name: "Other " + role + " project"}
				require.NoError(t, env.Projects.Create(ctx, project))
				lost = append(lost, project.ID)
				if role != "" {
					require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, actor, role))
				}
				require.NoError(t, env.ChannelConnections.Assign(ctx, project.ID, c.ID, true, false, 0))
				allow := nativeMode("inbound.sender", "all")
				allow.RunAs = actor
				nativePolicy(t, ctx, env.ChannelConnections, project.ID, provider, allow, nativeMode("inbound."+msg.kind, "all"))
			}
			require.True(t, r.receiveInstallation(ctx, msg))
			change("member", false)
			change("admin", false)
			assertRevoked := func(project string) {
				t.Helper()
				rows, err := r.InboundMessages(ctx, project)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, "failed", rows[0].Status)
				require.False(t, rows[0].Retryable)
				require.Error(t, r.ChangeInbound(ctx, project, rows[0].ID, rows[0].Version, "retry"))
			}
			for _, project := range lost {
				assertRevoked(project)
			}
			change("member", false)
			r.inboundNow = func() time.Time { return time.Now().Add(time.Minute) }
			accepted := false
			require.True(t, r.processInbound(t.Context(), c.ID, msg.lease, func(ctx context.Context, e channel.Event, _ []byte) bool {
				require.Equal(t, "default", e.Origin.Project)
				_, err := r.acceptBot(ctx, e, "task", func(persistence.Tx) (string, error) { return "accepted", nil })
				require.NoError(t, err)
				accepted = true
				return true
			}))
			require.True(t, accepted)
			msg.id = "second"
			require.True(t, r.receiveInstallation(ctx, msg))
			change("", true)
			assertRevoked("default")
		})
	}
}

func TestChannelInboundAccessBetweenAttempts(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			env, ctx, actor, c, msg, r := inboundAccessFixture(t, provider)
			db := env.ChannelConnections
			allow := nativeMode("inbound.sender", "all")
			allow.RunAs = actor
			now := time.Now().Add(time.Second)
			r.inboundNow = func() time.Time { return now }
			// An inconclusive permission lookup cannot freeze an empty admission.
			lookupFailed := func(context.Context, channel.Action) error { return fmt.Errorf("permission read failed") }
			r.policy = lookupFailed
			require.False(t, r.receiveInstallation(ctx, msg))
			r.policy = db.Authorize
			require.True(t, r.receiveInstallation(ctx, msg))
			// Once durable, the same failure must leave work retryable.
			r.policy = lookupFailed
			require.True(t, r.processInbound(t.Context(), c.ID, msg.lease, func(context.Context, channel.Event, []byte) bool {
				t.Fatal("unexpected handoff without confirmed access")
				return false
			}))
			r.policy = db.Authorize
			pending, err := r.InboundMessages(ctx, "default")
			require.NoError(t, err)
			require.Len(t, pending, 1)
			require.Equal(t, "pending", pending[0].Status)
			require.True(t, pending[0].Retryable)
			replacement := allow
			replacement.RunAs = models.BootstrapUserID
			nativePolicy(t, ctx, db, "default", provider, replacement)
			nativePolicy(t, ctx, db, "default", provider, allow)
			msg.id = "second"
			require.True(t, r.receiveInstallation(ctx, msg))
			require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", actor, "viewer"))
			require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", actor, "editor"))
			viewer := models.WithPrincipal(ctx, models.Principal{UserID: actor, OrgID: models.DefaultOrgID})
			_, err = r.InboundMessages(viewer, "default")
			require.Error(t, err)
			rows, err := r.InboundMessages(ctx, "default")
			require.NoError(t, err)
			require.Len(t, rows, 2)
			for _, row := range rows {
				require.False(t, row.Retryable)
				require.Error(t, r.ChangeInbound(viewer, "default", row.ID, row.Version, "dismiss"))
				require.Error(t, r.ChangeInbound(ctx, "default", row.ID, row.Version, "retry"))
			}
			msg.id = "third"
			require.True(t, r.receiveInstallation(ctx, msg))
			c.Enabled = false
			require.NoError(t, db.Save(ctx, c, c.Revision))
			c.Revision++
			require.NoError(t, db.(interface {
				MarkBotDisconnected(context.Context, channel.Connection) error
			}).MarkBotDisconnected(persistence.WithServerMaintenance(t.Context()), c))
			now = now.Add(time.Hour)
			resume := func(ctx context.Context, e channel.Event, _ []byte) bool {
				require.Equal(t, "third", e.ID)
				require.Equal(t, actor, e.Origin.Principal)
				_, err := r.acceptBot(ctx, e, "task", func(persistence.Tx) (string, error) { return "accepted", nil })
				require.NoError(t, err)
				return true
			}
			require.False(t, r.processInbound(t.Context(), c.ID, msg.lease, resume))
			c.Enabled = true
			require.NoError(t, db.Save(ctx, c, c.Revision))
			c.Revision++
			msg.lease = "reconnected"
			require.NoError(t, db.Acquire(ctx, c, msg.lease))
			require.True(t, r.processInbound(t.Context(), c.ID, msg.lease, resume))
			require.False(t, r.processInbound(t.Context(), c.ID, msg.lease, resume))
		})
	}
}

// Drive one claim at a time under the fixture clock.
func (r *ChannelMessageRouter) processInbound(ctx context.Context, id, lease string, resume inboundResume) bool {
	db, ok := r.connections.(inboundStore)
	if !ok {
		return false
	}
	e, payload, err := db.ClaimInbound(ctx, id, lease, r.inboundTime())
	if err != nil || e.Claim == "" {
		return false
	}
	r.handoffInbound(ctx, db, e, payload, resume)
	return true
}
