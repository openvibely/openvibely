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
func (b *simulatedBot) ValidateMember(ctx context.Context, field, id string) error {
	token, _ := b.settings.Get(ctx, b.provider+"_bot_token")
	if id == "invalid" || token == "222" && (id == "C404" || id == "404" || id == "-404") {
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

func TestBotStaleNameEdit(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			env := teststores.New(t)
			db := env.ChannelConnections
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
			r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			m := channel.NewManager(1, db)
			defer m.Shutdown(ctx)
			r.ConfigureConnections(db, m, db.Authorize)
			r.OpenNative(&EmailService{}, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
			r.OpenBots(nil, nil, nil)
			r.native.bots[provider] = func(_ context.Context, b persistence.SettingsStore) (botInstallation, error) {
				return &simulatedBot{provider, b, nil}, nil
			}
			save := func(op NativeChange) error { return r.ManageNative(ctx, models.AllProjectsID, op) }
			account := func() NativeAccount { return r.NativeAccounts(ctx, models.AllProjectsID)[0] }
			require.NoError(t, save(NativeChange{Global: true, Provider: provider, Operation: "save", Installation: "Engineering", BotValues: map[string]string{provider + "_bot_token": "42"}}))
			initial := account().Connection
			edit := NativeChange{Global: true, Provider: provider, Operation: "save", ID: initial.ID, Revision: initial.Revision, OriginalName: &initial.DisplayName, Installation: "Development"}
			require.NoError(t, save(edit))
			require.NoError(t, save(edit), "two tabs chose the same name")
			edit.Installation = initial.DisplayName
			require.NoError(t, save(edit), "unchanged older form")
			require.Equal(t, "Development", account().Connection.DisplayName)
			edit.Installation = "Support"
			require.ErrorIs(t, save(edit), channel.ErrConflict)
			edit.BotValues = map[string]string{provider + "_send_responses": "false"}
			require.ErrorIs(t, save(edit), channel.ErrConflict)
			require.True(t, account().Bot.Responses, "conflicting edits are atomic")
			edit.Installation = initial.DisplayName
			require.NoError(t, save(edit))
			saved := account()
			require.Equal(t, "Development", saved.Connection.DisplayName)
			require.False(t, saved.Bot.Responses)
			require.ErrorIs(t, save(edit), channel.ErrConflict, "settings changes still advance the revision")

			// Another tab renames the bot between loading and committing this edit.
			edit.Revision = saved.Connection.Revision
			edit.OriginalName = &saved.Connection.DisplayName
			edit.Installation = saved.Connection.DisplayName
			edit.BotValues[provider+"_send_responses"] = "true"
			factory := r.native.bots[provider]
			r.native.bots[provider] = func(ctx context.Context, b persistence.SettingsStore) (botInstallation, error) {
				rename := saved.Connection
				rename.DisplayName = "Operations"
				ok, err := r.native.db.SaveBotLabels(ctx, "", rename, channel.Assignment{}, saved.Connection.DisplayName, nil)
				require.NoError(t, err)
				require.True(t, ok)
				return factory(ctx, b)
			}
			require.NoError(t, save(edit))
			latest := account()
			require.Equal(t, "Operations", latest.Connection.DisplayName)
			require.True(t, latest.Bot.Responses)
		})
	}
}

func TestBotAccountIgnoresOldReviewCount(t *testing.T) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	m := channel.NewManager(1, db)
	defer m.Shutdown(ctx)
	r.ConfigureConnections(db, m, db.Authorize)
	r.OpenNative(&EmailService{}, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	r.OpenBots(nil, nil, nil)
	for _, provider := range []string{"slack", "discord", "telegram"} {
		c := channel.Connection{ID: "imported-" + provider, Provider: provider, Scope: "fixture", Account: "42", Enabled: true, OwnerID: models.DefaultOrgID, OwnerKind: "organization", CredentialRef: "channel_bots", Config: `{"review":16}`}
		sealed, err := r.native.sealBotSettings(c, map[string]string{provider + "_bot_token": "42", slackSettingScopes: "channels:read", SlackSettingBotTokenSource: SlackBotTokenSourceManual})
		require.NoError(t, err)
		require.NoError(t, r.native.db.SaveNative(ctx, "", c, channel.Assignment{}, sealed, false))
	}
	accounts := r.NativeAccounts(ctx, models.AllProjectsID)
	require.Len(t, accounts, 3)
	for _, a := range accounts {
		require.Empty(t, a.Warning)
		require.NotNil(t, a.Bot)
		require.True(t, a.Bot.HasToken)
		if a.Connection.Provider == "slack" {
			require.Contains(t, a.Bot.ScopeWarning, "users:read")
		}
	}
}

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
			ref := "discord:channel:" + destination
			switch provider {
			case "slack":
				ref = "slack:C20"
				destination, sender = "C20", "U17"
				require.NoError(t, env.SlackAuth.Create(ctx, &models.SlackAuthorizedUser{SlackUserID: sender}))
				require.NoError(t, env.SlackUserProjects.SetUserProject(ctx, provider, sender, project))
			case "discord":
				require.NoError(t, env.DiscordAuth.Create(ctx, &models.DiscordAuthorizedUser{DiscordUserID: sender}))
				require.NoError(t, env.DiscordUserProjects.SetUserProject(ctx, sender, project))
			case "telegram":
				destination, kind = "-20", "chat"
				ref = "telegram:-20"
				require.NoError(t, env.TelegramAuth.Create(ctx, &models.TelegramAuthorizedUser{TelegramUserID: 17}))
				require.NoError(t, env.TelegramUserProjects.SetUserProject(ctx, sender, project))
				require.NoError(t, env.Settings.Set(ctx, "telegram_offset", "99"))
			}
			require.NoError(t, env.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{ID: "home", ProjectID: project, Name: "chat", Platform: provider, TargetKind: kind, TargetID: destination, Home: true}))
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
			legacyOrigin, err := db.Origin(ctx, "task", legacyTask.ID)
			require.NoError(t, err)
			require.Empty(t, legacyOrigin.ConnectionID, "old conversations stay unbound")
			accounts := r.NativeAccounts(ctx, models.AllProjectsID)
			require.Len(t, accounts, 1)
			require.True(t, accounts[0].Bot.HasToken)
			require.Empty(t, accounts[0].Warning)
			_, err = db.Assignment(ctx, project, old)
			require.ErrorIs(t, err, channel.ErrUnavailable)
			require.Equal(t, "111", accounts[0].Connection.Account)
			if provider == "telegram" {
				offset, _, err := db.Checkpoint(ctx, old)
				require.NoError(t, err)
				require.Equal(t, "99", offset)
			}
			_, err = db.Assignment(ctx, other.ID, old)
			require.Error(t, err)
			targets, err := env.ChannelTargets.ListByProject(ctx, project)
			require.NoError(t, err)
			for _, target := range targets {
				require.NotEqual(t, destination, target.TargetID)
			}
			// Access and policy are explicit choices after the connection-only import.
			require.NoError(t, db.Assign(ctx, project, old, true, true, 0))
			require.NoError(t, r.ReloadConnections(ctx))
			ready := func(id string) {
				require.Eventually(t, func() bool { return m.Status(id, 0).State == "ready" }, 3*time.Second, 10*time.Millisecond)
			}
			ready(old)
			send := func() SendMessageResult {
				return r.Send(ctx, project, SendMessageRequest{ConnectionID: old, Target: ref, Message: "test"})
			}
			require.False(t, send().OK)
			snapBefore := nativePolicy(t, ctx, db, project, provider)
			modeForOld := func(field, value string) channel.Edit {
				return channel.Edit{IDs: []string{old}, Field: field, Op: "mode", Mode: value}
			}
			_, err = r.Permissions(ctx, project, []channel.Changes{{Provider: provider, Version: snapBefore.Version, Edits: []channel.Edit{
				modeForOld("actions.send", "allow"), modeForOld("actions.reply", "allow"),
				modeForOld("inbound.sender", "list"), nativeList(old, "inbound.sender", sender),
				modeForOld("inbound."+kind, "all"), nativeList(old, "outbound."+kind, destination),
			}}}, true)
			require.NoError(t, err)
			// A new conversation on the imported bot stays bound when the default changes.
			history, err := db.Resolve(ctx, project, provider, old)
			require.NoError(t, err)
			history.Sender, history.Principal, history.TargetKind = sender, models.BootstrapUserID, kind
			history.Conversation, history.AdmissionTarget = destination, destination
			switch provider {
			case "slack":
				history.Parent = "1234567890.123456"
			case "discord":
				history.Conversation, history.Parent = "21", "123"
			}
			task := &models.Task{Title: "Managed conversation", ProjectID: project, Status: models.StatusCompleted, Category: models.CategoryChat, CreatedVia: provider}
			require.NoError(t, env.Tasks.CreateWithGoalAndCallback(ctx, task, nil, func(tx persistence.Tx) error {
				return db.Remember(ctx, tx, "task", task.ID, history)
			}))
			run := &models.Execution{TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "Managed request"}
			require.NoError(t, env.Executions.Create(ctx, run))
			require.True(t, send().OK)
			require.Equal(t, old, (<-sent).Origin.ConnectionID)
			scheduled := *r
			scheduled.scheduledRun = true
			result := scheduled.Send(ctx, project, SendMessageRequest{ConnectionID: old, Target: ref, Message: "scheduled"})
			require.True(t, result.OK, "%+v", result)
			require.NotEmpty(t, result.DeliveryID)
			require.Equal(t, old, (<-sent).Origin.ConnectionID)
			op := NativeChange{Provider: provider, Operation: "save", Installation: "Other", Assignment: channel.Assignment{Active: true, Default: true}, BotValues: map[string]string{token: "222"}}
			require.NoError(t, r.ManageNative(ctx, project, op))
			o, err := db.Resolve(ctx, project, provider, "")
			require.NoError(t, err)
			require.Equal(t, "222", o.Account)
			ready(o.ConnectionID)
			require.True(t, r.ForWork(task.ID, run.ID).HandleReply(ctx, task, ChannelReplyContext{Source: provider}, "result", ""))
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
			generation := m.Status(op.ID, 0).Generation
			require.NoError(t, r.ManageNative(ctx, project, op))
			require.Equal(t, generation, m.Status(op.ID, 0).Generation, "unchanged save keeps the current listener")
			op.Installation = "Renamed"
			require.NoError(t, r.ManageNative(ctx, project, op))
			ready(o.ConnectionID)
			renamed, err := db.Resolve(ctx, project, provider, op.ID)
			require.NoError(t, err)
			require.Equal(t, o.Revision, renamed.Revision)
			require.Equal(t, generation, m.Status(op.ID, 0).Generation)
			grant, err := db.Assignment(ctx, project, op.ID)
			require.NoError(t, err)
			require.Equal(t, op.Assignment, grant)
			field := "inbound." + kind
			blocked := map[string]string{"slack": "C404", "discord": "404", "telegram": "-404"}[provider]
			first, next := destination+"1", destination+"2"
			require.NoError(t, save(nativeMode(field, "list"), nativeList("", field, first)))
			require.NoError(t, db.Assign(ctx, other.ID, old, true, false, 0))
			require.NoError(t, db.Assign(ctx, other.ID, op.ID, true, false, 0))
			op.Operation = "disable"
			require.NoError(t, r.ManageNative(ctx, project, op))
			op.Revision++
			op.Assignment, err = db.Assignment(ctx, project, op.ID)
			require.NoError(t, err)
			require.Empty(t, r.UpgradeBots(t.Context(), env.Settings, ""))
			paused := nativePolicy(t, ctx, db, project, provider)
			require.Len(t, paused.Accounts, 1)
			require.Equal(t, old, paused.Accounts[0].ID)
			require.Error(t, save(nativeList(op.ID, field, destination)))
			require.NoError(t, save(nativeList("", field, destination)))
			// A second project can also prepare a list while its permission is Off.
			otherSnap := nativePolicy(t, ctx, db, other.ID, provider)
			_, err = r.Permissions(ctx, other.ID, []channel.Changes{{Provider: provider, Version: otherSnap.Version, Edits: []channel.Edit{nativeMode(field, "off"), nativeList("", field, destination+"4")}}}, true)
			require.NoError(t, err)
			// A global enable must pick up changes made while only the other bot was active.
			switchGlobal := func(operation string) {
				require.NoError(t, r.ManageNative(ctx, models.AllProjectsID, NativeChange{Global: true, Provider: provider, ID: op.ID, Revision: op.Revision, Operation: operation}))
				op.Revision++
			}
			switchGlobal("enable")
			resumed := nativePolicy(t, ctx, db, project, provider)
			require.Len(t, resumed.Accounts, 2)
			for _, a := range resumed.Accounts {
				require.True(t, a.Values[field].InheritsList)
				require.Len(t, a.Values[field].Members, 2)
				require.Empty(t, a.Values[field].UnverifiedIDs)
			}
			otherSnap = nativePolicy(t, ctx, db, other.ID, provider)
			require.Len(t, otherSnap.Accounts, 2)
			for _, a := range otherSnap.Accounts {
				v := a.Values[field]
				require.Equal(t, "off", v.Mode)
				require.True(t, v.InheritsList)
				require.Equal(t, []channel.Member{{ID: destination + "4"}}, v.Members)
				require.Empty(t, v.UnverifiedIDs)
			}
			switchGlobal("disable")
			paused = nativePolicy(t, ctx, db, project, provider)
			op.Operation = "disconnect"
			require.NoError(t, r.ManageNative(ctx, project, op))
			// Exercise the pre-marker storage format and an idempotent startup repair.
			require.Len(t, nativePolicy(t, ctx, db, project, provider).Accounts, 1)
			inventory, err := db.Desired(ctx)
			require.NoError(t, err)
			var detached channel.Connection
			for _, c := range inventory {
				if c.ID == op.ID {
					detached = c
				}
			}
			sealed, err := r.native.db.Mailbox(ctx, detached)
			require.NoError(t, err)
			detached.Config = `{}`
			assignment, err := db.Assignment(ctx, project, op.ID)
			require.NoError(t, err)
			require.NoError(t, r.native.db.SaveNative(ctx, project, detached, assignment, sealed, false))
			detached.Revision++
			op.Revision++
			for range 2 {
				require.Empty(t, r.UpgradeBots(t.Context(), env.Settings, ""))
			}
			disconnected := nativePolicy(t, ctx, db, project, provider)
			require.Len(t, disconnected.Accounts, 1)
			require.Equal(t, old, disconnected.Accounts[0].ID)
			require.NotEqual(t, paused.Version, disconnected.Version)
			edits := []channel.Edit{nativeList("", field, next), nativeList("", field, blocked)}
			preview, err := r.Permissions(ctx, project, []channel.Changes{{Provider: provider, Version: disconnected.Version, Edits: edits}}, false)
			require.NoError(t, err)
			require.Len(t, preview[0].Defaults[field].Members, 4)
			require.Len(t, nativePolicy(t, ctx, db, project, provider).Defaults[field].Members, 2)
			require.NoError(t, save(edits...))
			_, err = db.Resolve(ctx, project, provider, "")
			require.Error(t, err, "disabled default must block implicit sends")
			ready(old)
			op.Revision++
			op.Assignment, err = db.Assignment(ctx, project, op.ID)
			require.NoError(t, err)
			// A policy edit during the provider lookup must abort the stale reconnect.
			changed := false
			err = r.native.db.SaveBot(ctx, project, detached, op.Assignment, sealed, detached.DisplayName, func(context.Context, string, string) error {
				if !changed {
					changed = true
					require.NoError(t, save(nativeList("", field, destination+"3")))
				}
				return nil
			})
			require.ErrorIs(t, err, channel.ErrConflict)
			require.Len(t, nativePolicy(t, ctx, db, project, provider).Accounts, 1)
			otherSnap = nativePolicy(t, ctx, db, other.ID, provider)
			require.Len(t, otherSnap.Accounts, 1)
			_, err = r.Permissions(ctx, other.ID, []channel.Changes{{Provider: provider, Version: otherSnap.Version, Edits: []channel.Edit{nativeList("", field, destination+"5")}}}, true)
			require.NoError(t, err)
			op.Operation = "save"
			op.BotValues[token] = "222"
			require.NoError(t, r.ManageNative(ctx, project, op))
			ready(op.ID)
			otherSnap = nativePolicy(t, ctx, db, other.ID, provider)
			require.Len(t, otherSnap.Accounts, 2)
			for _, a := range otherSnap.Accounts {
				require.Equal(t, []channel.Member{{ID: destination + "4"}, {ID: destination + "5"}}, a.Values[field].Members)
				require.Empty(t, a.Values[field].UnverifiedIDs)
			}
			restored := nativePolicy(t, ctx, db, project, provider)
			require.Len(t, restored.Accounts, 2)
			for _, a := range restored.Accounts {
				v := a.Values[field]
				require.True(t, v.InheritsList)
				require.Len(t, v.Members, 5)
				if a.ID == op.ID {
					require.Equal(t, []string{blocked}, v.UnverifiedIDs)
					require.False(t, a.Values["inbound.sender"].InheritsList)
					require.Equal(t, sender, a.Values["inbound.sender"].Members[0].ID)
				} else {
					require.Empty(t, v.UnverifiedIDs)
				}
			}
			mode := nativeMode("inbound.sender", "list")
			mode.IDs = []string{op.ID}
			require.NoError(t, save(mode))
			check := func(id, target string) error {
				origin, err := db.Resolve(ctx, project, provider, id)
				require.NoError(t, err)
				origin.Sender, origin.Conversation, origin.TargetKind, origin.AdmissionTarget = sender, target, kind, target
				_, err = r.authorizeBotAction(ctx, origin)
				return err
			}
			require.NoError(t, check(op.ID, next))
			require.NoError(t, check(op.ID, first))
			require.Error(t, check(op.ID, blocked))
			require.NoError(t, check(old, blocked))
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

			// Restore access with custom sender and reply lists but an inherited source list.
			add.IDs, add.Op = ids, "replace"
			out := nativeList(o.ConnectionID, field, o.Conversation)
			out.Op = "replace"
			before, err := changes(true, nativeMode("inbound."+o.TargetKind, "list"), add, out)
			require.NoError(t, err)
			require.Empty(t, toggleProjectAccess(t, ctx, r, project, o.ConnectionID, false))
			require.Error(t, db.Authorize(run, action))
			require.Empty(t, toggleProjectAccess(t, ctx, r, project, o.ConnectionID, true))
			after := nativePolicy(t, ctx, db, project, provider)
			require.Equal(t, before[0].Defaults, after.Defaults)
			for _, key := range []string{"inbound.sender", "inbound." + o.TargetKind, field} {
				require.Equal(t, before[0].Accounts[0].Values[key], after.Accounts[0].Values[key], key)
			}
			require.Error(t, db.Authorize(run, action), "old grant must stay revoked")
			live, err := db.Resolve(ctx, project, provider, o.ConnectionID)
			require.NoError(t, err)
			o.Assignment = live.Assignment
			fresh, err := r.authorizeBotAction(ctx, o)
			require.NoError(t, err)
			action.Origin = o
			require.NoError(t, db.Authorize(fresh, action))

			// Losing the Run as role must not prevent unrelated lists from resuming.
			require.Empty(t, toggleProjectAccess(t, ctx, r, project, o.ConnectionID, false))
			require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project, actor, "viewer"))
			require.Contains(t, toggleProjectAccess(t, ctx, r, project, o.ConnectionID, true), "could not be verified")
			values := nativePolicy(t, ctx, db, project, provider).Accounts[0].Values
			require.Equal(t, []string{o.Sender}, values["inbound.sender"].UnverifiedIDs)
			require.Equal(t, actor, values["inbound.sender"].Members[0].RunAs)
			require.Empty(t, values["inbound."+o.TargetKind].UnverifiedIDs)
			require.Empty(t, values[field].UnverifiedIDs)

			// Reverify the same sender after restoring their role, then use the
			// returned version for another edit without reloading Permissions.
			require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project, actor, "editor"))
			inactive := nativePolicy(t, ctx, db, project, provider)
			add.Op, add.Rebind = "add", true
			repair := []channel.Changes{{Provider: provider, Version: inactive.Version, Edits: []channel.Edit{add}}}
			preview, err = r.Permissions(ctx, project, repair, false)
			require.NoError(t, err)
			require.Equal(t, inactive.Version, preview[0].Version)
			saved, err = r.Permissions(ctx, project, repair, true)
			require.NoError(t, err)
			require.Empty(t, saved[0].Accounts[0].Values["inbound.sender"].UnverifiedIDs)
			require.Equal(t, inactive.Revision, saved[0].Revision)
			_, err = r.Permissions(ctx, project, repair, true)
			require.ErrorIs(t, err, channel.ErrConflict, "the pre-repair version must now be stale")
			_, err = r.Permissions(ctx, project, []channel.Changes{{Provider: provider, Version: saved[0].Version, Edits: []channel.Edit{nativeMode("actions.reply", "off")}}}, true)
			require.NoError(t, err)
		})
	}
}

func TestBotConnectionAuthenticationAlerts(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			env := teststores.New(t)
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
			other := &models.Project{Name: "Also assigned"}
			require.NoError(t, env.Projects.Create(ctx, other))
			db := env.ChannelConnections
			m := channel.NewManager(1, db)
			defer m.Shutdown(ctx)
			r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			r.ConfigureConnections(db, m, db.Authorize)
			r.SetAlertService(NewAlertService(env.Alerts, nil))
			r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
			r.OpenNative(&EmailService{}, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
			r.OpenBots(nil, nil, nil)
			results := make(chan error, 1)
			r.native.bots[provider] = func(ctx context.Context, b persistence.SettingsStore) (botInstallation, error) {
				select {
				case err := <-results:
					if err != nil {
						return nil, err
					}
				case <-ctx.Done():
					return nil, ctx.Err()
				}
				return &simulatedBot{provider: provider, settings: b}, nil
			}
			results <- nil // Credential validation when saving the bot.
			require.NoError(t, r.ManageNative(ctx, "default", NativeChange{Provider: provider, Operation: "save", Installation: "Support", Assignment: channel.Assignment{Active: true}, BotValues: map[string]string{provider + "_bot_token": "111"}}))
			cards := r.NativeAccounts(ctx, "default")
			require.Len(t, cards, 1)
			id := cards[0].Connection.ID
			require.NoError(t, db.Assign(ctx, other.ID, id, true, false, 0))
			check := func(state, label string, count int) []string {
				t.Helper()
				var ids []string
				require.Eventually(t, func() bool {
					ids = nil
					if m.Status(id, 0).State != state {
						return false
					}
					for _, project := range []string{"default", other.ID} {
						rows, err := env.Alerts.ListByProject(ctx, project, 10)
						if err != nil || len(rows) != count {
							return false
						}
						for _, row := range rows {
							ids = append(ids, row.ID)
						}
					}
					return true
				}, 3*time.Second, 5*time.Millisecond)
				require.Equal(t, label, r.NativeAccounts(ctx, "default")[0].Status)
				if m.Status(id, 0).RateLimited {
					label = "Rate limited"
				}
				want := models.ConnectionWarning{Status: label, Unavailable: state == "authentication_failed"}
				require.Equal(t, want, r.ConnectionWarnings(ctx, map[string]string{id: provider})[id])
				targets := []models.ChannelTarget{{Platform: provider, ConnectionID: id}, {Platform: provider, ConnectionID: "another"}}
				r.AnnotateDestinations(ctx, targets)
				require.Equal(t, want, targets[0].Warning)
				require.Empty(t, targets[1].Warning)
				return ids
			}
			results <- channel.RetryAfter{Delay: time.Minute}
			check("backoff", "Reconnecting", 0)
			op := NativeChange{Global: true, Provider: provider, ID: id, Revision: cards[0].Connection.Revision, Operation: "save", Installation: "Support"}
			save := func() {
				t.Helper()
				results <- nil // Manual verification succeeds with the stored token.
				require.NoError(t, r.ManageNative(ctx, "default", op))
				require.Equal(t, op.Revision, r.NativeAccounts(ctx, "default")[0].Connection.Revision)
			}
			limited := m.Status(id, 0)
			require.True(t, limited.RateLimited)
			save()
			require.Equal(t, limited, m.Status(id, 0))
			restart := func(err error) {
				t.Helper()
				require.NoError(t, m.Reconnect(id))
				results <- err
			}
			restart(channel.ErrAuthentication)
			first := check("authentication_failed", "Authentication failed", 1)
			require.Equal(t, first[0], first[1])
			restart(channel.ErrAuthentication)
			require.Equal(t, first, check("authentication_failed", "Authentication failed", 1))
			restart(channel.ErrUnavailable)
			check("backoff", "Reconnecting", 1)
			restart(nil)
			check("ready", "", 0)
			restart(channel.ErrAuthentication)
			require.NotEqual(t, first, check("authentication_failed", "Authentication failed", 1))
			results <- channel.ErrAuthentication
			require.ErrorIs(t, r.ManageNative(ctx, "default", op), channel.ErrAuthentication)
			check("authentication_failed", "Authentication failed", 1)
			save()
			results <- nil // The restarted listener authenticates independently.
			check("ready", "", 0)
			generation := m.Status(id, 0).Generation
			save()
			require.Equal(t, generation, m.Status(id, 0).Generation)

			restart(channel.ErrTerminal)
			check("disconnected", "Disconnected", 0)
			save()
			results <- nil
			check("ready", "", 0)
		})
	}
}

func TestSendMessageListAllowAllBots(t *testing.T) {
	for _, provider := range []string{"slack", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			env := teststores.New(t)
			db := env.ChannelConnections
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
			const project = "default"
			m := channel.NewManager(2, db)
			defer m.Shutdown(ctx)
			r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			r.ConfigureConnections(db, m, db.Authorize)
			r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
			r.OpenNative(&EmailService{}, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
			r.OpenBots(nil, nil, nil)
			sent := make(chan channel.Action, 2)
			r.native.bots[provider] = func(_ context.Context, b persistence.SettingsStore) (botInstallation, error) {
				return &simulatedBot{provider, b, sent}, nil
			}
			for name, token := range map[string]string{"Engineering": "111", "Support": "222"} {
				require.NoError(t, r.ManageNative(ctx, project, NativeChange{Provider: provider, Operation: "save", Installation: name, Assignment: channel.Assignment{Active: true}, BotValues: map[string]string{provider + "_bot_token": token}}))
			}
			kind := models.DefaultChannelTargetKind(provider)
			nativePolicy(t, ctx, db, project, provider, nativeMode("actions.send", "allow"), nativeMode("outbound."+kind, "all"))
			list := func(input string) ChannelTargetListPage {
				t.Helper()
				out, err := ExecuteSendMessageTool(ctx, r, project, []byte(input))
				require.NoError(t, err)
				page := decodeChannelTargetListPage(t, out)
				require.True(t, page.OK)
				require.Empty(t, page.Targets)
				require.Zero(t, page.Returned)
				return page
			}
			first := list(`{"action":"list","limit":1}`)
			require.True(t, first.HasMore)
			require.NotNil(t, first.NextOffset)
			require.Equal(t, 1, *first.NextOffset)
			second := list(`{"action":"list","limit":1,"offset":1}`)
			require.False(t, second.HasMore)
			ids := map[string]string{}
			for _, page := range []ChannelTargetListPage{first, second} {
				require.Len(t, page.Accounts, 1)
				a := page.Accounts[0]
				require.Equal(t, provider, a.Platform)
				require.Equal(t, []string{kind}, a.AllowAllKinds)
				require.Eventually(t, func() bool { return m.Status(a.ConnectionID, 0).State == "ready" }, 3*time.Second, 5*time.Millisecond)
				ids[a.Name] = a.ConnectionID
			}
			require.Contains(t, ids, "Engineering")
			require.Contains(t, ids, "Support")
			req := SendMessageRequest{Target: map[string]string{"slack": "slack:C12345678", "telegram": "telegram:-1001234567890"}[provider], Message: "Deployment completed"}
			require.False(t, r.Send(ctx, project, req).OK, "ambiguous sends must still require a connection")
			req.ConnectionID = ids["Engineering"]
			require.True(t, r.Send(ctx, project, req).OK)
			require.Len(t, sent, 1)
			require.Equal(t, req.ConnectionID, (<-sent).Origin.ConnectionID)

			nativePolicy(t, ctx, db, project, provider, nativeMode("actions.send", "ask"), channel.Edit{IDs: []string{ids["Support"]}, Field: "outbound." + kind, Op: "mode", Mode: "list"})
			page := list(`{"action":"list"}`)
			require.Len(t, page.Accounts, 1)
			require.Equal(t, req.ConnectionID, page.Accounts[0].ConnectionID)
			require.Equal(t, channel.ErrReview.Error(), r.Send(ctx, project, req).Error)
			require.Empty(t, sent)
			require.NoError(t, db.Assign(ctx, project, req.ConnectionID, false, false, 1))
			require.Empty(t, list(`{"action":"list"}`).Accounts)
		})
	}
}
