package service

import (
	"context"
	"encoding/base64"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type simulatedBot struct {
	provider string
	settings persistence.SettingsStore
	sent     chan channel.Action
}

func (b *simulatedBot) VerifyInstallation(ctx context.Context) (string, string, error) {
	id, _ := b.settings.Get(ctx, b.provider+"_bot_token")
	if id == "bad" || id == "" {
		return "", "", channel.ErrAuthentication
	}
	return b.provider, id, nil
}
func (b *simulatedBot) StartInstallation() error { return nil }
func (b *simulatedBot) StopInstallation()        {}
func (b *simulatedBot) IsRunning() bool          { return true }
func (b *simulatedBot) ValidateMember(_ context.Context, field, id string) error {
	if id == "invalid" {
		return channel.ErrUnavailable
	}
	return nil
}
func (b *simulatedBot) DeliverInstallation(_ context.Context, a channel.Action) error {
	b.sent <- a
	return nil
}
func (b *simulatedBot) DiscordDMRecipient(context.Context, string) (string, error)  { return "", nil }
func (b *simulatedBot) DiscordThreadParent(context.Context, string) (string, error) { return "20", nil }

func TestBotInstallations(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			env := teststores.New(t)
			db := env.ChannelConnections
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
			const project = "default"
			r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			m := channel.NewManager(3, db)
			defer m.Shutdown(ctx)
			r.ConfigureConnections(db, m, db.Authorize)
			r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
			r.OpenNative(&EmailService{}, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
			r.OpenBots(nil, nil, nil)
			sent := make(chan channel.Action, 10)
			r.native.bots[provider] = func(ctx context.Context, b persistence.SettingsStore) (botInstallation, error) {
				return &simulatedBot{provider, b, sent}, nil
			}
			token := provider + "_bot_token"
			require.NoError(t, env.Settings.Set(ctx, token, "111"))
			other := &models.Project{Name: "Other"}
			require.NoError(t, env.Projects.Create(ctx, other))
			destination, kind, sender := "20", "channel", "17"
			switch provider {
			case "slack":
				destination, sender = "C20", "U17"
				require.NoError(t, env.SlackAuth.Create(ctx, &models.SlackAuthorizedUser{SlackUserID: sender}))
				require.NoError(t, env.SlackUserProjects.SetUserProject(ctx, provider, sender, project))
			case "discord":
				require.NoError(t, env.DiscordAuth.Create(ctx, &models.DiscordAuthorizedUser{DiscordUserID: sender}))
				require.NoError(t, env.DiscordUserProjects.SetUserProject(ctx, sender, project))
			case "telegram":
				destination, kind = "-20", "chat"
				require.NoError(t, env.TelegramAuth.Create(ctx, &models.TelegramAuthorizedUser{TelegramUserID: 17}))
				require.NoError(t, env.TelegramUserProjects.SetUserProject(ctx, sender, project))
				require.NoError(t, env.Settings.Set(ctx, "telegram_offset", "99"))
			}
			require.NoError(t, env.ChannelTargets.ReplaceProjectTargets(ctx, project, []models.ChannelTarget{{ID: "home", ProjectID: project, Name: "chat", Platform: provider, TargetKind: kind, TargetID: destination, Home: true}}))
			legacyTask := &models.Task{Title: "Pre-upgrade conversation", ProjectID: project, Status: models.StatusCompleted, Category: models.CategoryChat, CreatedVia: provider}
			if provider == "telegram" {
				legacyTask.TelegramChatID = 17
			}
			require.NoError(t, env.Tasks.Create(ctx, legacyTask))
			switch provider {
			case "slack":
				require.NoError(t, env.SlackTaskContexts.Upsert(ctx, &models.SlackTaskContext{TaskID: legacyTask.ID, SlackChannelID: destination, SlackThreadTS: "1234567890.123456", SlackUserID: sender, SlackTeamID: provider}))
			case "discord":
				require.NoError(t, env.DiscordTaskContexts.Upsert(ctx, &models.DiscordTaskContext{TaskID: legacyTask.ID, DiscordChannelID: destination, DiscordUserID: sender, DiscordThreadID: "21", DiscordMessageID: "123"}))
			}
			for range 2 {
				require.Empty(t, r.UpgradeBots(t.Context(), env.Settings, ""))
			}
			old := "imported-" + provider
			history, err := db.Origin(ctx, "task", legacyTask.ID)
			require.NoError(t, err)
			require.Equal(t, old, history.ConnectionID)
			require.Equal(t, sender, history.Sender)
			switch provider {
			case "slack":
				require.Equal(t, "1234567890.123456", history.Parent)
			case "discord":
				require.Equal(t, "21", history.Conversation)
				require.Equal(t, "123", history.Parent)
			case "telegram":
				require.Equal(t, "17", history.Conversation)
			}
			accounts := r.NativeAccounts(ctx, project)
			require.Len(t, accounts, 1)
			require.True(t, accounts[0].Assignment.Default)
			require.Equal(t, "111", accounts[0].Connection.Account)
			if provider == "telegram" {
				offset, _, err := db.Checkpoint(ctx, old)
				require.NoError(t, err)
				require.Equal(t, "99", offset)
			}
			_, err = db.Assignment(ctx, other.ID, old)
			require.Error(t, err)
			target, err := env.ChannelTargets.FindHome(ctx, project, provider)
			require.NoError(t, err)
			require.Equal(t, old, target.ConnectionID)
			require.NoError(t, r.ReloadConnections(ctx))
			ready := func(id string) {
				require.Eventually(t, func() bool { return m.Status(id, 0).State == "ready" }, 3*time.Second, 10*time.Millisecond)
			}
			ready(old)
			send := func() SendMessageResult {
				return r.Send(ctx, project, SendMessageRequest{Target: provider + ":#chat", Message: "test"})
			}
			require.True(t, send().OK)
			require.Equal(t, old, (<-sent).Origin.ConnectionID)
			scheduled := *r
			scheduled.scheduledRun = true
			result := scheduled.Send(ctx, project, SendMessageRequest{Target: provider + ":#chat", Message: "scheduled"})
			require.True(t, result.OK, "%+v", result)
			require.NotEmpty(t, result.DeliveryID)
			require.Equal(t, old, (<-sent).Origin.ConnectionID)
			op := NativeChange{Provider: provider, Operation: "save", Installation: "Other", Assignment: channel.Assignment{Active: true, Default: true}, BotValues: map[string]string{token: "222"}}
			require.NoError(t, r.ManageNative(ctx, project, op))
			o, err := db.Resolve(ctx, project, provider, "")
			require.NoError(t, err)
			require.Equal(t, "222", o.Account)
			ready(o.ConnectionID)
			require.True(t, r.ForWork(legacyTask.ID, "old-reply").HandleReply(ctx, legacyTask, ChannelReplyContext{Source: provider}, "result", ""))
			require.Len(t, sent, 1)
			reply := <-sent
			require.Equal(t, old, reply.Origin.ConnectionID)
			require.Equal(t, history.Conversation, reply.Target)
			require.Equal(t, history.Parent, reply.Thread)
			require.True(t, send().OK)
			require.Equal(t, old, (<-sent).Origin.ConnectionID)
			save := func(edits ...channel.Edit) error {
				snap := nativePolicy(t, ctx, db, project, provider)
				_, err := r.Permissions(ctx, project, []channel.Changes{{Provider: provider, Version: snap.Version, Edits: edits}}, true)
				return err
			}
			bulk := nativeList(o.ConnectionID, "inbound.sender", sender)
			bulk.IDs = append(bulk.IDs, old)
			require.NoError(t, save(bulk))
			require.Error(t, save(nativeList(o.ConnectionID, "inbound.sender", "invalid")))
			snap := nativePolicy(t, ctx, db, project, provider)
			for _, a := range snap.Accounts {
				if a.ID == o.ConnectionID {
					require.Equal(t, "off", a.Values["inbound.sender"].Mode)
					require.True(t, a.Values["inbound.sender"].InheritsMode)
				}
			}
			ask := nativeMode("actions.send", "ask")
			ask.IDs = []string{old}
			require.NoError(t, save(ask))
			require.False(t, send().OK)
			require.Empty(t, sent)
			alerts, err := env.Alerts.ListByProject(ctx, project, 10)
			require.NoError(t, err)
			require.Len(t, alerts, 1)
			_, err = r.ReviewChannelAction(ctx, project, alerts[0].ID, "approved")
			require.NoError(t, err)
			require.Len(t, sent, 1)
			require.Equal(t, old, (<-sent).Origin.ConnectionID)
			op.ID = o.ConnectionID
			op.Revision = o.Revision
			op.Assignment.Revision = 1
			op.BotValues[token] = "bad"
			require.Error(t, r.ManageNative(ctx, project, op))
			ready(o.ConnectionID)
			op.BotValues[token] = ""
			op.Installation = "Renamed"
			require.NoError(t, r.ManageNative(ctx, project, op))
			ready(o.ConnectionID)
			op.Revision++
			op.Assignment, err = db.Assignment(ctx, project, op.ID)
			require.NoError(t, err)
			op.Operation = "disconnect"
			require.NoError(t, r.ManageNative(ctx, project, op))
			_, err = db.Resolve(ctx, project, provider, "")
			require.Error(t, err, "disabled default must block implicit sends")
			ready(old)
			op.Revision++
			op.Assignment, err = db.Assignment(ctx, project, op.ID)
			require.NoError(t, err)
			op.Operation = "save"
			op.BotValues[token] = "222"
			require.NoError(t, r.ManageNative(ctx, project, op))
			ready(op.ID)
			op.ID = old
			op.Revision = 1
			op.Assignment, err = db.Assignment(ctx, project, old)
			require.NoError(t, err)
			op.Operation = "disable"
			require.NoError(t, r.ManageNative(ctx, project, op))
			require.False(t, send().OK)
			require.Empty(t, sent)
			ready(o.ConnectionID)
		})
	}
}

func TestBotInstallationDelegation(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			env := teststores.New(t)
			db := env.ChannelConnections
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
			actor := discordTestMember(t, env, "bot-runner")
			const project = "default"
			r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			m := channel.NewManager(2, db)
			defer m.Shutdown(ctx)
			r.ConfigureConnections(db, m, db.Authorize)
			r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
			r.OpenNative(&EmailService{}, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
			r.OpenBots(nil, nil, nil)
			r.native.bots[provider] = func(ctx context.Context, b persistence.SettingsStore) (botInstallation, error) {
				return &simulatedBot{provider, b, make(chan channel.Action, 1)}, nil
			}
			require.NoError(t, r.ManageNative(ctx, project, NativeChange{Provider: provider, Operation: "save", Installation: "First", Assignment: channel.Assignment{Active: true}, BotValues: map[string]string{provider + "_bot_token": "444"}}))
			o, err := db.Resolve(ctx, project, provider, "")
			require.NoError(t, err)
			o.TargetKind = "channel"
			o.Conversation = "99"
			o.Sender = "17"
			o.Parent = "100"
			switch provider {
			case "slack":
				o.Sender = "U17"
				o.Conversation = "C99"
				o.Parent = "1234567890.123456"
			case "telegram":
				o.TargetKind = "chat"
				o.Conversation = "-99"
				o.Parent = ""
			}
			o.AdmissionTarget = o.Conversation
			changes := func(save bool, edits ...channel.Edit) ([]channel.Snapshot, error) {
				s := nativePolicy(t, ctx, db, project, provider)
				require.True(t, s.DirectMembers)
				require.True(t, s.RequireRunAs)
				return r.Permissions(ctx, project, []channel.Changes{{Provider: provider, Version: s.Version, Edits: edits}}, save)
			}
			add := nativeList("", "inbound.sender", o.Sender)
			_, err = changes(true, add)
			require.Error(t, err)
			add.Members[0].RunAs = actor
			edits := []channel.Edit{add, nativeMode("inbound.sender", "list"), nativeMode("inbound."+o.TargetKind, "list"), nativeList("", "inbound."+o.TargetKind, o.Conversation), nativeMode("actions.reply", "allow")}
			preview, err := changes(false, edits...)
			require.NoError(t, err)
			require.Empty(t, preview[0].Accounts[0].Values["inbound.sender"].UnverifiedIDs)
			_, err = r.authorizeBotAction(ctx, o)
			require.Error(t, err)
			saved, err := changes(true, edits...)
			require.NoError(t, err)
			require.Equal(t, saved[0].Version, nativePolicy(t, ctx, db, project, provider).Version)
			run, err := r.authorizeBotAction(ctx, o)
			require.NoError(t, err)
			p, _ := models.PrincipalFromContext(run)
			require.Equal(t, actor, p.UserID)
			o.Principal = p.UserID
			action := channel.Action{Origin: o, Operation: "reply", Kind: o.TargetKind, Target: o.Conversation, Thread: o.Parent, Body: "reply"}
			require.Error(t, db.Authorize(run, action), "inbound cannot authorize replies")
			field := "outbound." + o.TargetKind
			ids := []string{saved[0].Accounts[0].ID}
			_, err = changes(true, channel.Edit{Field: field, IDs: ids, Op: "replace", Members: []channel.Member{}})
			require.NoError(t, err)
			_, err = changes(true, channel.Edit{Field: field, IDs: ids, Op: "reset_list"}, nativeList("", field, o.Conversation))
			require.NoError(t, err)
			require.NoError(t, db.Authorize(run, action))
			tool, err := r.authorizeBotAction(run, o)
			require.NoError(t, err)
			task := &models.Task{Title: "bound task", Status: models.StatusPending, ProjectID: project, Category: models.CategoryBacklog}
			require.NoError(t, env.Tasks.Create(tool, task))
			require.NoError(t, env.RunIdentities.RequireChannelTaskProvenance(run, task.ID))
			_, err = changes(true, nativeMode("inbound."+o.TargetKind, "off"))
			require.NoError(t, err)
			require.Error(t, db.Authorize(run, action))
			require.Error(t, env.RunIdentities.RequireChannelTaskProvenance(run, task.ID))
		})
	}
}
