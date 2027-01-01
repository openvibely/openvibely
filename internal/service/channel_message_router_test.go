package service

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type fakeSlackOutbound struct{ channelID, threadTS, userID, text string }

func (f *fakeSlackOutbound) SendOutboundMessage(_ context.Context, channelID, threadTS, text string) SendMessageResult {
	f.channelID, f.threadTS, f.text = channelID, threadTS, text
	return SendMessageResult{OK: true, Platform: "slack", Target: formatResolvedMessageTarget("slack", channelID, threadTS), MessageID: "171.1"}
}

func (f *fakeSlackOutbound) SendOutboundDirectMessage(_ context.Context, userID, text string) SendMessageResult {
	f.userID, f.text = userID, text
	return SendMessageResult{OK: true, Platform: "slack", Target: formatResolvedMessageTarget("slack", userID, ""), MessageID: "171.2"}
}

type fakeTelegramOutbound struct {
	chatID   int64
	threadID int
	text     string
}

func (f *fakeTelegramOutbound) SendOutboundMessage(_ context.Context, chatID int64, threadID int, text string) SendMessageResult {
	f.chatID, f.threadID, f.text = chatID, threadID, text
	return SendMessageResult{OK: true, Platform: "telegram", Target: formatResolvedMessageTarget("telegram", "-100123", threadIDString(threadID))}
}

type fakeEmailOutbound struct{ to, subject, body string }

func (f *fakeEmailOutbound) assign(t *testing.T, env *teststores.Env, project string, router *ChannelMessageRouter) string {
	db := env.ChannelConnections
	id := teststores.AssignMailbox(t, db, project)
	m := teststores.MailboxManager(t, db, id, func(a channel.Action) channel.Result {
		f.to, f.subject, f.body = a.Target, a.Subject, a.Body
		return channel.Result{OK: true}
	})
	router.ConfigureConnections(db, m, func(context.Context, channel.Action) error { return nil })
	router.SetProjectAuthorization(nil, true)
	return id
}

type fakeDiscordOutbound struct{ channelID, threadID, userID, text string }

func (f *fakeDiscordOutbound) SendOutboundMessage(_ context.Context, channelID, threadID, text string) SendMessageResult {
	f.channelID, f.threadID, f.text = channelID, threadID, text
	return SendMessageResult{OK: true, Platform: "discord", MessageID: "discord-msg-1"}
}

func (f *fakeDiscordOutbound) SendOutboundDirectMessage(_ context.Context, userID, text string) SendMessageResult {
	f.userID, f.text = userID, text
	return SendMessageResult{OK: true, Platform: "discord", MessageID: "discord-dm-1"}
}

func setupChannelMessageRouterTest(t *testing.T) (context.Context, *teststores.Env, persistence.SettingsStore, persistence.SlackAuthStore, persistence.TelegramAuthStore, persistence.EmailAuthStore, persistence.DiscordAuthStore, *models.Project, *ChannelMessageRouter, *fakeSlackOutbound, *fakeTelegramOutbound, *fakeEmailOutbound, *fakeDiscordOutbound) {
	t.Helper()
	storeEnv := teststores.New(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := storeEnv.Stores.Projects
	project := &models.Project{Name: "Router Project"}
	require.NoError(t, projectRepo.Create(ctx, project))
	targetRepo := storeEnv.Stores.ChannelTargets
	settingsRepo := storeEnv.Stores.Settings
	slackAuthRepo := storeEnv.Stores.SlackAuth
	telegramAuthRepo := storeEnv.Stores.TelegramAuth
	emailAuthRepo := storeEnv.Stores.EmailAuth
	discordAuthRepo := storeEnv.Stores.DiscordAuth
	router := NewChannelMessageRouter(targetRepo, settingsRepo)
	slack := &fakeSlackOutbound{}
	telegram := &fakeTelegramOutbound{}
	email := &fakeEmailOutbound{}
	discord := &fakeDiscordOutbound{}
	router.SetSlackService(slack)
	router.SetTelegramService(telegram)
	router.SetDiscordService(discord)
	router.SetSlackAuthStore(slackAuthRepo)
	router.SetTelegramAuthStore(telegramAuthRepo)
	router.SetEmailAuthStore(emailAuthRepo)
	router.SetDiscordAuthStore(discordAuthRepo)
	auditSeq := 0
	router.newID = func() string {
		auditSeq++
		return fmt.Sprintf("send-audit-id-%d", auditSeq)
	}
	return ctx, storeEnv, settingsRepo, slackAuthRepo, telegramAuthRepo, emailAuthRepo, discordAuthRepo, project, router, slack, telegram, email, discord
}

func TestExecuteSendMessageToolNormalizesAndDecodesInput(t *testing.T) {
	tests := []struct {
		name       string
		input      json.RawMessage
		wantError  string
		wantOutput string
	}{
		{name: "empty", input: nil, wantOutput: "send_message requires target"},
		{name: "whitespace", input: json.RawMessage(" \n\t "), wantOutput: "send_message requires target"},
		{name: "malformed", input: json.RawMessage(`{"action":`), wantError: "invalid tool input JSON:"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, _, _, _, _, _, _, project, router, _, _, _, _ := setupChannelMessageRouterTest(t)
			out, err := ExecuteSendMessageTool(ctx, router, project.ID, tt.input)
			if tt.wantError != "" {
				require.ErrorContains(t, err, tt.wantError)
				if tt.name == "malformed" {
					require.ErrorContains(t, err, "unexpected end of JSON input")
				}
				return
			}
			require.NoError(t, err)
			require.Contains(t, out, tt.wantOutput)
		})
	}
}

func TestChannelMessageRouter_ListTargets(t *testing.T) {
	ctx, storeEnv, _, _, _, _, _, project, router, _, _, _, _ := setupChannelMessageRouterTest(t)

	empty, err := ExecuteSendMessageTool(ctx, router, project.ID, json.RawMessage(`{"action":"list"}`))
	require.NoError(t, err)
	emptyPage := decodeChannelTargetListPage(t, empty)
	require.True(t, emptyPage.OK)
	require.Empty(t, emptyPage.Targets)
	require.Equal(t, SendMessageListDefaultLimit, emptyPage.Limit)
	require.Equal(t, 0, emptyPage.Offset)
	require.Equal(t, 0, emptyPage.Returned)
	require.False(t, emptyPage.HasMore)
	require.Nil(t, emptyPage.NextOffset)

	email := teststores.PermitOutbound(t, storeEnv, project.ID, "email", "email", "team@example.com")[0]
	slack := teststores.PermitOutbound(t, storeEnv, project.ID, "slack", "channel", "C123", "C222")
	teststores.PermitOutbound(t, storeEnv, project.ID, "telegram", "chat", "-100123:42", "-100124:43")
	require.NoError(t, storeEnv.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{ID: "ignored", ProjectID: project.ID, Platform: "slack", TargetID: "COLD"}))
	first, err := ExecuteSendMessageTool(ctx, router, project.ID, json.RawMessage(`{"action":"list","limit":2,"offset":0}`))
	require.NoError(t, err)
	firstPage := decodeChannelTargetListPage(t, first)
	require.Equal(t, 2, firstPage.Limit)
	require.Equal(t, 0, firstPage.Offset)
	require.Equal(t, 2, firstPage.Returned)
	require.True(t, firstPage.HasMore)
	require.NotNil(t, firstPage.NextOffset)
	require.Equal(t, 2, *firstPage.NextOffset)
	require.Equal(t, []string{"team@example.com", "C123"}, channelTargetIDsForListPage(firstPage.Targets))
	require.Equal(t, ChannelTarget{ConnectionID: email.ConnectionID, ProjectID: project.ID, Platform: "email", TargetKind: "email", TargetID: "team@example.com"}, firstPage.Targets[0])
	require.Equal(t, ChannelTarget{ConnectionID: slack[0].ConnectionID, ProjectID: project.ID, Platform: "slack", TargetKind: "channel", TargetID: "C123"}, firstPage.Targets[1])

	second, err := ExecuteSendMessageTool(ctx, router, project.ID, json.RawMessage(`{"action":"list","limit":2,"offset":2}`))
	require.NoError(t, err)
	secondPage := decodeChannelTargetListPage(t, second)
	require.Equal(t, []string{"C222", "-100123"}, channelTargetIDsForListPage(secondPage.Targets))
	require.True(t, secondPage.HasMore)
	require.NotNil(t, secondPage.NextOffset)
	require.Equal(t, 4, *secondPage.NextOffset)

	third, err := ExecuteSendMessageTool(ctx, router, project.ID, json.RawMessage(`{"action":"list","limit":2,"offset":4}`))
	require.NoError(t, err)
	thirdPage := decodeChannelTargetListPage(t, third)
	require.Equal(t, []string{"-100124"}, channelTargetIDsForListPage(thirdPage.Targets))
	require.False(t, thirdPage.HasMore)
	require.Nil(t, thirdPage.NextOffset)

	defaultPage, err := ExecuteSendMessageTool(ctx, router, project.ID, json.RawMessage(`{"action":"list","limit":1000,"offset":-20}`))
	require.NoError(t, err)
	capped := decodeChannelTargetListPage(t, defaultPage)
	require.Equal(t, SendMessageListMaxLimit, capped.Limit)
	require.Equal(t, 0, capped.Offset)
	require.Equal(t, 5, capped.Returned)

	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	require.NoError(t, storeEnv.ChannelConnections.Assign(owner, project.ID, email.ConnectionID, false, false, 1))
	after, err := ExecuteSendMessageTool(ctx, router, project.ID, json.RawMessage(`{"action":"list"}`))
	require.NoError(t, err)
	require.Equal(t, []string{"C123", "C222", "-100123", "-100124"}, channelTargetIDsForListPage(decodeChannelTargetListPage(t, after).Targets))
}

func TestSendMessageListConnectionNames(t *testing.T) {
	for _, tc := range []struct{ provider, kind, address string }{
		{"slack", "channel", "C12345678"},
		{"discord", "channel", "123456789012345678"},
		{"telegram", "chat", "-1001234567890"},
		{"email", "email", "team@example.com"},
		{"x", "account", "me"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			env := teststores.New(t)
			db := env.ChannelConnections
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
			const project = "default"
			field := "outbound." + tc.kind
			want := map[string]string{"first": "Engineering", "second": "Support"}
			for id, name := range want {
				c := channel.Connection{ID: id, Provider: tc.provider, Scope: "fixture", Account: id, DisplayName: name,
					OwnerKind: "organization", OwnerID: models.DefaultOrgID, CredentialRef: "fixture", Enabled: true}
				require.NoError(t, db.Save(ctx, c, 0))
				require.NoError(t, db.Assign(ctx, project, id, true, false, 0))
				o, err := db.Resolve(ctx, project, tc.provider, id)
				require.NoError(t, err)
				require.NoError(t, db.RecordMember(ctx, o, field, channel.Member{ID: tc.address}, false))
			}
			nativePolicy(t, ctx, db, project, tc.provider, nativeMode("actions.send", "ask"), nativeMode(field, "list"), nativeList("", field, tc.address))
			router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			out, err := ExecuteSendMessageTool(ctx, router, project, []byte(`{"action":"list"}`))
			require.NoError(t, err)
			require.Contains(t, out, `"connection_name"`)
			page := decodeChannelTargetListPage(t, out)
			require.Len(t, page.Targets, 2)
			got := map[string]string{}
			for _, target := range page.Targets {
				require.Equal(t, tc.address, target.TargetID)
				got[target.ConnectionID] = target.ConnectionName
			}
			require.Equal(t, want, got)

			picker, err := env.ChannelTargets.ListByProject(ctx, project)
			require.NoError(t, err)
			require.Len(t, picker, 2)
			for _, target := range picker {
				require.Equal(t, tc.address, target.TargetID)
				require.Equal(t, want[target.ConnectionID], target.ConnectionName)
			}
		})
	}
}

func decodeChannelTargetListPage(t *testing.T, raw string) ChannelTargetListPage {
	t.Helper()
	var page ChannelTargetListPage
	require.NoError(t, json.Unmarshal([]byte(raw), &page))
	return page
}

func channelTargetIDsForListPage(targets []ChannelTarget) []string {
	ids := make([]string, 0, len(targets))
	for _, target := range targets {
		ids = append(ids, target.TargetID)
	}
	return ids
}

func TestChannelMessageRouterRequiresExplicitAddresses(t *testing.T) {
	ctx, env, _, _, _, _, _, project, router, slack, _, _, _ := setupChannelMessageRouterTest(t)
	require.NoError(t, env.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{ID: "old", ProjectID: project.ID, Platform: "slack", Name: "ops", Home: true, TargetID: "C123"}))
	for _, ref := range []string{"slack", "slack:#ops", "slack:"} {
		result := router.Send(ctx, project.ID, SendMessageRequest{Target: ref, Message: "message"})
		require.False(t, result.OK)
		require.Contains(t, result.Error, "explicit")
	}
	require.False(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "slack:C123", Message: "message"}).OK)
	require.Empty(t, slack.channelID)
}

func TestChannelMessageRouter_ResolvesExplicitAndThreadTargets(t *testing.T) {
	ctx, storeEnv, _, _, _, _, _, project, router, slack, telegram, email, discord := setupChannelMessageRouterTest(t)
	require.NoError(t, storeEnv.Settings.Set(ctx, SendMessageAllowExplicitTargetsSetting, "true"))
	require.True(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "slack:COPS:1690000000.000000", Message: "thread msg"}).OK)
	require.Equal(t, "COPS", slack.channelID)
	require.Equal(t, "1690000000.000000", slack.threadTS)

	require.True(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "telegram:-100123:42", Message: "topic msg"}).OK)
	require.Equal(t, 42, telegram.threadID)

	email.assign(t, storeEnv, project.ID, router)
	require.True(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "email:ops@example.com", Message: "body", Subject: "Subject"}).OK)
	require.Equal(t, "ops@example.com", email.to)
	require.Equal(t, "Subject", email.subject)

	require.True(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:channel:987654321:111222333", Message: "discord thread"}).OK)
	require.Equal(t, "987654321", discord.channelID)
	require.Equal(t, "111222333", discord.threadID)
}

func TestChannelMessageRouter_SlackDMConversation(t *testing.T) {
	ctx, _, _, _, _, _, _, project, router, slack, _, _, _ := setupChannelMessageRouterTest(t)
	result := router.SendDirectTarget(ctx, project.ID, ChannelTarget{Platform: "slack", TargetKind: "user", TargetID: "D123"}, SendMessageRequest{Message: "report"})
	require.True(t, result.OK, result.Error)
	require.Equal(t, "D123", slack.channelID)
	require.Empty(t, slack.userID)
	require.False(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "slack:user:D123", Message: "wrong syntax"}).OK)
	require.Equal(t, "report", slack.text)
}

func TestChannelMessageRouter_SendDirectTargetDoesNotRequireSavedOrExplicitPolicy(t *testing.T) {
	ctx, storeEnv, _, _, _, _, _, project, router, _, _, email, discord := setupChannelMessageRouterTest(t)
	res := router.SendDirectTarget(ctx, project.ID, ChannelTarget{ConnectionID: email.assign(t, storeEnv, project.ID, router), Platform: "email", TargetID: "Draft@Example.com", DefaultSubject: "Draft Subject"}, SendMessageRequest{Message: "draft test"})
	require.True(t, res.OK)
	require.Equal(t, "draft@example.com", email.to)
	require.Equal(t, "Draft Subject", email.subject)

	res = router.SendDirectTarget(ctx, project.ID, ChannelTarget{Platform: "discord", TargetID: "CDRAFT", ThreadID: "TDRAFT"}, SendMessageRequest{Message: "discord draft"})
	require.True(t, res.OK)
	require.Equal(t, "CDRAFT", discord.channelID)
	require.Equal(t, "TDRAFT", discord.threadID)

	targets, err := storeEnv.ChannelTargets.ListByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Empty(t, targets, "draft test must not save outbound targets")
	sends, err := storeEnv.Fixtures.ChannelMessageSends(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, sends, 2)
	var sawEmail, sawDiscord bool
	for _, send := range sends {
		require.True(t, send.Success)
		switch send.TargetID {
		case "draft@example.com":
			sawEmail = true
			require.Equal(t, "email", send.TargetKind)
		case "CDRAFT":
			sawDiscord = true
			require.Equal(t, "channel", send.TargetKind)
		}
	}
	require.True(t, sawEmail)
	require.True(t, sawDiscord)
}

func TestChannelMessageRouter_RejectsZeroTelegramChatIDs(t *testing.T) {
	ctx, env, _, _, _, _, _, project, router, _, telegram, _, _ := setupChannelMessageRouterTest(t)
	dest := models.ChannelTarget{ID: "legacy", ProjectID: project.ID, Platform: "telegram", Name: "old", Home: true}
	for _, id := range []string{"0", "-0", "+0", "000"} {
		dest.TargetID = id
		_, err := NormalizeOutboundChannelTarget(dest)
		require.Error(t, err, id)
	}
	dest.TargetID = "0"
	require.NoError(t, env.Fixtures.SeedChannelTarget(ctx, dest))
	for _, ref := range []string{"telegram", "telegram:#old", "telegram:0"} {
		result := router.Send(ctx, project.ID, SendMessageRequest{Target: ref, Message: "test"})
		require.False(t, result.OK, ref)
	}
	require.Empty(t, telegram.text)
}

func TestChannelMessageRouter_RejectsNonpositiveTelegramTopics(t *testing.T) {
	for _, topic := range []string{"0", "-1", "00"} {
		t.Run(topic, func(t *testing.T) {
			ctx, env, _, _, _, _, _, project, router, _, telegram, _, _ := setupChannelMessageRouterTest(t)
			dest := models.ChannelTarget{ID: "legacy", ProjectID: project.ID, Platform: "telegram", TargetID: "-100123", Name: "topic", ThreadID: topic, Home: true}
			_, err := NormalizeOutboundChannelTarget(dest)
			require.ErrorContains(t, err, "must be positive")
			require.NoError(t, env.Fixtures.SeedChannelTarget(ctx, dest))

			result := router.Send(ctx, project.ID, SendMessageRequest{Target: "telegram:-100123:" + topic, Message: "test"})
			require.False(t, result.OK)
			require.Contains(t, result.Error, "must be positive")
			require.Zero(t, telegram.chatID)
		})
	}
}

func TestNormalizeOutboundChannelTargetDefaultsAndSharedValidation(t *testing.T) {
	tests := []struct {
		name       string
		target     models.ChannelTarget
		wantKind   string
		wantID     string
		wantThread string
		wantErr    string
	}{
		{name: "slack channel default", target: models.ChannelTarget{Platform: " Slack ", TargetID: "C123"}, wantKind: "channel", wantID: "C123"},
		{name: "telegram chat default", target: models.ChannelTarget{Platform: "telegram", TargetID: "-100123", ThreadID: "42"}, wantKind: "chat", wantID: "-100123", wantThread: "42"},
		{name: "email default normalizes address", target: models.ChannelTarget{Platform: "email", TargetID: "Recipient <MAILBOX@Example.com>"}, wantKind: "email", wantID: "mailbox@example.com"},
		{name: "discord channel default", target: models.ChannelTarget{Platform: "discord", TargetID: "123456789"}, wantKind: "channel", wantID: "123456789"},
		{name: "invalid telegram thread", target: models.ChannelTarget{Platform: "telegram", TargetID: "-100123", ThreadID: "topic"}, wantErr: "telegram thread id must be an integer"},
		{name: "slack conversation", target: models.ChannelTarget{Platform: "slack", TargetKind: "user", TargetID: " D123 "}, wantKind: "user", wantID: "D123"},
		{name: "invalid slack conversation", target: models.ChannelTarget{Platform: "slack", TargetKind: "user", TargetID: "D-123"}, wantErr: "Invalid Slack user ID"},
		{name: "slack conversation thread", target: models.ChannelTarget{Platform: "slack", TargetKind: "user", TargetID: "D123", ThreadID: "123.456"}, wantErr: "direct messages do not support thread IDs"},
		{name: "invalid slack user", target: models.ChannelTarget{Platform: "slack", TargetKind: "user", TargetID: "C123"}, wantErr: "Invalid Slack user ID"},
		{name: "invalid discord user", target: models.ChannelTarget{Platform: "discord", TargetKind: "user", TargetID: "not-a-snowflake"}, wantErr: "Invalid Discord user ID"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeOutboundChannelTarget(tt.target)
			if tt.wantErr != "" {
				require.ErrorContains(t, err, tt.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, tt.wantKind, got.TargetKind)
			require.Equal(t, tt.wantID, got.TargetID)
			require.Equal(t, tt.wantThread, got.ThreadID)
		})
	}
}

func TestChannelMessageRouter_ExplicitTargetsRequireSetting(t *testing.T) {
	ctx, storeEnv, settingsRepo, _, _, _, _, project, router, _, _, email, _ := setupChannelMessageRouterTest(t)
	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "email:Person@Example.com", Message: "body"})
	require.False(t, res.OK)
	require.Contains(t, res.Error, "Check Permissions → Outbound")

	require.NoError(t, settingsRepo.Set(ctx, SendMessageAllowExplicitTargetsSetting, "true"))
	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "email:Person@Example.com", Message: "body"})
	require.Contains(t, res.Error, "assigned Email mailbox")
	email.assign(t, storeEnv, project.ID, router)
	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "email:Person@Example.com", Message: "body"})
	require.True(t, res.OK)
	require.Equal(t, "person@example.com", email.to)

	sends, err := storeEnv.Fixtures.ChannelMessageSends(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, sends, 3)
	require.True(t, sends[0].Success)
	require.False(t, sends[1].Success)
	require.False(t, sends[2].Success)
}

func TestChannelMessageRouter_AuthorizedEmailSenderBypassesExplicitTargetPolicy(t *testing.T) {
	ctx, storeEnv, _, _, _, emailAuthRepo, _, project, router, _, _, email, _ := setupChannelMessageRouterTest(t)
	require.NoError(t, emailAuthRepo.Create(ctx, &models.EmailAuthorizedSender{ProjectID: project.ID, EmailAddress: "recipient@example.com", DisplayName: "Recipient", AddedBy: "test"}))

	email.assign(t, storeEnv, project.ID, router)
	res := router.Send(ctx, project.ID, SendMessageRequest{Target: `email:Recipient <RECIPIENT@Example.com>`, Message: "body", Subject: "Subject"})
	require.True(t, res.OK, "authorized email senders should be sendable without a saved outbound target: %#v", res)
	require.Equal(t, "recipient@example.com", email.to)
	require.Equal(t, "Subject", email.subject)
	require.Equal(t, "body", email.body)

	targets, err := storeEnv.ChannelTargets.ListByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Empty(t, targets, "authorized-recipient fallback must not persist outbound targets")

	sends, err := storeEnv.Fixtures.ChannelMessageSends(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, sends, 1)
	require.True(t, sends[0].Success)
	require.Equal(t, "email", sends[0].TargetKind)
	require.Equal(t, "recipient@example.com", sends[0].TargetID)
}

func TestChannelMessageRouter_RejectsUnsavedUnauthorizedEmailWhenExplicitTargetsDisabled(t *testing.T) {
	ctx, storeEnv, _, _, _, emailAuthRepo, _, project, router, _, _, _, _ := setupChannelMessageRouterTest(t)
	require.NoError(t, emailAuthRepo.Create(ctx, &models.EmailAuthorizedSender{ProjectID: project.ID, EmailAddress: "authorized@example.com", AddedBy: "test"}))

	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "email:not-authorized@example.com", Message: "body"})
	require.False(t, res.OK)
	require.Contains(t, res.Error, "Check Permissions → Outbound")

	targets, err := storeEnv.ChannelTargets.ListByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Empty(t, targets)

	sends, err := storeEnv.Fixtures.ChannelMessageSends(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, sends, 1)
	require.False(t, sends[0].Success)
}

func TestChannelMessageRouter_AuthorizedTelegramUserBypassesExplicitTargetPolicy(t *testing.T) {
	ctx, storeEnv, _, _, telegramAuthRepo, _, _, project, router, _, telegram, _, _ := setupChannelMessageRouterTest(t)
	require.NoError(t, telegramAuthRepo.Create(ctx, &models.TelegramAuthorizedUser{ProjectID: project.ID, TelegramUserID: 123456789, DisplayName: "Telegram User", AddedBy: "test"}))

	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "telegram:123456789", Message: "body"})
	require.True(t, res.OK, "authorized Telegram user IDs should be sendable without a saved outbound target: %#v", res)
	require.Equal(t, int64(123456789), telegram.chatID)
	require.Equal(t, 0, telegram.threadID)
	require.Equal(t, "body", telegram.text)

	targets, err := storeEnv.ChannelTargets.ListByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Empty(t, targets, "authorized-recipient fallback must not persist outbound targets")

	sends, err := storeEnv.Fixtures.ChannelMessageSends(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, sends, 1)
	require.True(t, sends[0].Success)
	require.Equal(t, "chat", sends[0].TargetKind)
	require.Equal(t, "123456789", sends[0].TargetID)
}

func TestChannelMessageRouter_RejectsUnsavedUnauthorizedTelegramWhenExplicitTargetsDisabled(t *testing.T) {
	ctx, storeEnv, _, _, telegramAuthRepo, _, _, project, router, _, telegram, _, _ := setupChannelMessageRouterTest(t)
	require.NoError(t, telegramAuthRepo.Create(ctx, &models.TelegramAuthorizedUser{ProjectID: project.ID, TelegramUserID: 123456789, AddedBy: "test"}))

	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "telegram:987654321", Message: "body"})
	require.False(t, res.OK)
	require.Contains(t, res.Error, "Check Permissions → Outbound")
	require.Zero(t, telegram.chatID)

	targets, err := storeEnv.ChannelTargets.ListByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Empty(t, targets)

	sends, err := storeEnv.Fixtures.ChannelMessageSends(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, sends, 1)
	require.False(t, sends[0].Success)
}

func TestChannelMessageRouter_TelegramGroupTargetsDoNotUseAuthorizedUserFallback(t *testing.T) {
	ctx, _, _, _, telegramAuthRepo, _, _, project, router, _, telegram, _, _ := setupChannelMessageRouterTest(t)
	require.NoError(t, telegramAuthRepo.Create(ctx, &models.TelegramAuthorizedUser{ProjectID: project.ID, TelegramUserID: 123456789, AddedBy: "test"}))

	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "telegram:-100123456", Message: "body"})
	require.False(t, res.OK)
	require.Contains(t, res.Error, "Check Permissions → Outbound")
	require.Zero(t, telegram.chatID, "unsaved Telegram group/channel targets must not be authorized by a user allowlist")
}

func TestChannelMessageRouter_SavedTelegramTargetCannotAuthorizeTopic(t *testing.T) {
	ctx, storeEnv, _, _, telegramAuthRepo, _, _, project, router, _, telegram, _, _ := setupChannelMessageRouterTest(t)
	require.NoError(t, telegramAuthRepo.Create(ctx, &models.TelegramAuthorizedUser{ProjectID: project.ID, TelegramUserID: 123456789, AddedBy: "test"}))
	require.NoError(t, storeEnv.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{ID: "telegram-topic", ProjectID: project.ID, Platform: "telegram", TargetID: "123456789", ThreadID: "42"}))

	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "telegram:123456789:42", Message: "topic body"})
	require.False(t, res.OK)
	require.Empty(t, telegram.chatID)
}

func TestChannelMessageRouter_ExplicitSlackTelegramAndDiscordChannelTargets(t *testing.T) {
	ctx, _, settingsRepo, _, _, _, _, project, router, slack, telegram, _, discord := setupChannelMessageRouterTest(t)
	require.NoError(t, settingsRepo.Set(ctx, SendMessageAllowExplicitTargetsSetting, "true"))
	require.True(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "slack:C123:169.1", Message: "slack"}).OK)
	require.Equal(t, "C123", slack.channelID)
	require.Equal(t, "169.1", slack.threadTS)
	require.True(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "telegram:-100123:7", Message: "telegram"}).OK)
	require.Equal(t, int64(-100123), telegram.chatID)
	require.Equal(t, 7, telegram.threadID)

	bareDiscord := router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:123456789:987654321", Message: "discord"})
	require.False(t, bareDiscord.OK)
	require.Contains(t, bareDiscord.Error, "ambiguous")
	require.Empty(t, discord.channelID, "bare Discord snowflakes must not be sent as raw channel IDs")

	require.True(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:channel:123456789:987654321", Message: "discord"}).OK)
	require.Equal(t, "123456789", discord.channelID)
	require.Equal(t, "987654321", discord.threadID)
}

func TestChannelMessageRouter_AuthorizedUserIDsResolveToDirectMessages(t *testing.T) {
	ctx, _, _, slackAuthRepo, _, _, discordAuthRepo, project, router, slack, _, _, discord := setupChannelMessageRouterTest(t)

	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "slack:U0AQYLJR14Y", Message: "hi"})
	require.False(t, res.OK)
	require.Contains(t, res.Error, "Invalid slack target")

	require.NoError(t, slackAuthRepo.Create(ctx, &models.SlackAuthorizedUser{ProjectID: project.ID, SlackUserID: "U0AQYLJR14Y", DisplayName: "Slack User", AddedBy: "test"}))
	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "slack:U0AQYLJR14Y", Message: "hi"})
	require.True(t, res.OK, "authorized Slack user IDs should send as DMs: %#v", res)
	require.Equal(t, "U0AQYLJR14Y", slack.userID)
	require.Equal(t, "hi", slack.text)
	require.Empty(t, slack.channelID, "authorized user DM should not be treated as a Slack channel ID")

	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:1518288288572641398", Message: "hi"})
	require.False(t, res.OK)
	require.Contains(t, res.Error, "not authorized")

	require.NoError(t, discordAuthRepo.Create(ctx, &models.DiscordAuthorizedUser{ProjectID: project.ID, DiscordUserID: "1518288288572641398", DisplayName: "Discord User", AddedBy: "test"}))
	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:1518288288572641398", Message: "hi"})
	require.True(t, res.OK, "authorized Discord user IDs should send as DMs: %#v", res)
	require.Equal(t, "1518288288572641398", discord.userID)
	require.Equal(t, "hi", discord.text)
	require.Empty(t, discord.channelID, "authorized Discord user ID should not be treated as a channel ID")
}

func TestChannelMessageRouter_SavedDiscordTargetCannotOverrideAuthorizedUserID(t *testing.T) {
	ctx, storeEnv, _, _, _, _, discordAuthRepo, project, router, _, _, _, discord := setupChannelMessageRouterTest(t)
	require.NoError(t, discordAuthRepo.Create(ctx, &models.DiscordAuthorizedUser{ProjectID: project.ID, DiscordUserID: "1518288288572641398", DisplayName: "Discord User", AddedBy: "test"}))
	require.NoError(t, storeEnv.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{ID: "discord-channel", ProjectID: project.ID, Platform: "discord", TargetID: "1518288288572641398"}))

	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:1518288288572641398", Message: "hi channel"})
	require.True(t, res.OK, res.Error)
	require.Equal(t, "1518288288572641398", discord.userID)
	require.Empty(t, discord.channelID)
}

func TestChannelMessageRouter_BareDiscordSnowflakeDoesNotFallThroughToChannel(t *testing.T) {
	ctx, _, settingsRepo, _, _, _, _, project, router, _, _, _, discord := setupChannelMessageRouterTest(t)
	require.NoError(t, settingsRepo.Set(ctx, SendMessageAllowExplicitTargetsSetting+":"+project.ID, "true"))

	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:1518288288572641398", Message: "hi"})
	require.False(t, res.OK)
	require.Contains(t, res.Error, "not authorized")
	require.Empty(t, discord.channelID, "bare Discord user-shaped targets must not be sent as raw channel IDs")
	require.Empty(t, discord.userID)
}

func TestChannelMessageRouter_ValidationFailures(t *testing.T) {
	ctx, _, settingsRepo, _, _, _, _, project, router, _, _, _, _ := setupChannelMessageRouterTest(t)
	require.False(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "", Message: "x"}).OK)
	require.False(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "slack:C123", Message: ""}).OK)
	require.False(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "unknown:123", Message: "x"}).OK)
	require.NoError(t, settingsRepo.Set(ctx, SendMessageAllowExplicitTargetsSetting, "true"))
	require.False(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "email:not-an-email", Message: "x"}).OK)
	require.False(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "telegram:-100:abc", Message: "x"}).OK)
}

// TestChannelMessageRouter_UserDMSyntaxAllowsAuthorizedUsers verifies that
// platform:user:<id> follows saved-target, authorized-user, then explicit-policy precedence.
func TestChannelMessageRouter_UserDMSyntaxAllowsAuthorizedUsers(t *testing.T) {
	ctx, storeEnv, settingsRepo, slackAuthRepo, _, _, discordAuthRepo, project, router, slack, _, _, discord := setupChannelMessageRouterTest(t)

	// slack:user:U... is rejected when the target is not saved, not authorized, and explicit targets are off.
	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "slack:user:U0AQYLJR14Y", Message: "hi"})
	require.False(t, res.OK)
	require.Contains(t, res.Error, "The slack DM recipient")
	require.Empty(t, slack.userID, "slack:user:<id> must not dispatch until saved, authorized, or explicit targets are enabled")

	// Authorized Slack users can be reached through the canonical DM syntax without saved targets.
	require.NoError(t, slackAuthRepo.Create(ctx, &models.SlackAuthorizedUser{ProjectID: project.ID, SlackUserID: "U0AQYLJR14Y", DisplayName: "Slack User", AddedBy: "test"}))
	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "slack:user:U0AQYLJR14Y", Message: "hi"})
	require.True(t, res.OK, "authorized slack:user:<id> must send as DM without explicit targets: %#v", res)
	require.Equal(t, "U0AQYLJR14Y", slack.userID)
	require.Empty(t, slack.channelID, "slack:user:<id> must not be treated as a channel ID")

	// Enabling explicit targets still allows unsaved slack:user:<id> sends without authorized users.
	require.NoError(t, settingsRepo.Set(ctx, SendMessageAllowExplicitTargetsSetting+":"+project.ID, "true"))
	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "slack:user:U0BBBBBBB", Message: "hi explicit"})
	require.True(t, res.OK, "slack:user:<id> with explicit targets enabled must send as DM: %#v", res)
	require.Equal(t, "U0BBBBBBB", slack.userID)

	// Reset explicit targets for discord test.
	require.NoError(t, settingsRepo.Set(ctx, SendMessageAllowExplicitTargetsSetting+":"+project.ID, "false"))

	// discord:user:<id> is rejected when the target is not saved, not authorized, and explicit targets are off.
	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:user:1518288288572641398", Message: "hi"})
	require.False(t, res.OK)
	require.Contains(t, res.Error, "The discord DM recipient")
	require.Empty(t, discord.userID)

	// Authorized Discord users can be reached through the canonical DM syntax without saved targets.
	require.NoError(t, discordAuthRepo.Create(ctx, &models.DiscordAuthorizedUser{ProjectID: project.ID, DiscordUserID: "1518288288572641398", DisplayName: "Discord User", AddedBy: "test"}))
	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:user:1518288288572641398", Message: "hi"})
	require.True(t, res.OK, "authorized discord:user:<id> must send as DM without explicit targets: %#v", res)
	require.Equal(t, "1518288288572641398", discord.userID)
	require.Empty(t, discord.channelID, "discord:user:<id> must not be treated as a channel ID")

	// Enabling explicit targets allows another unsaved discord:user:<id> send without authorized users.
	require.NoError(t, settingsRepo.Set(ctx, SendMessageAllowExplicitTargetsSetting+":"+project.ID, "true"))
	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:user:2518288288572641398", Message: "hi explicit"})
	require.True(t, res.OK, "discord:user:<id> with explicit targets enabled must send as DM: %#v", res)
	require.Equal(t, "2518288288572641398", discord.userID)
	require.Empty(t, discord.channelID, "discord:user:<id> must not be treated as a channel ID")

	// Authorized and explicit DM sends must not create saved targets.
	targets, err := storeEnv.ChannelTargets.ListByProject(ctx, project.ID)
	require.NoError(t, err)
	require.Empty(t, targets, "authorized and explicit DM sends must not create saved targets")
}

// TestChannelMessageRouter_SavedUserKindTargetRoutesAsDM verifies that saved targets with
// target_kind='user' dispatch as direct messages without requiring the auth store.
func TestChannelMessageRouter_SavedUserDoesNotAuthorizeDM(t *testing.T) {
	ctx, env, _, _, _, _, _, project, router, slack, _, _, discord := setupChannelMessageRouterTest(t)
	for _, dest := range []models.ChannelTarget{{ID: "old-user", ProjectID: project.ID, Platform: "slack", TargetKind: "user", TargetID: "U0AQYLJR14Y"}, {ID: "old-discord", ProjectID: project.ID, Platform: "discord", TargetKind: "user", TargetID: "1518288288572641398"}} {
		require.NoError(t, env.Fixtures.SeedChannelTarget(ctx, dest))
		for _, prefix := range []string{":", ":user:"} {
			require.False(t, router.Send(ctx, project.ID, SendMessageRequest{Target: dest.Platform + prefix + dest.TargetID, Message: "blocked"}).OK)
		}
	}
	require.Empty(t, slack.userID)
	require.Empty(t, discord.userID)
}

// TestChannelMessageRouter_DiscordChannelSyntaxSendsToChannel verifies that
// discord:channel:<id> routes as a channel send, not a DM.
func TestChannelMessageRouter_DiscordChannelSyntaxSendsToChannel(t *testing.T) {
	ctx, _, settingsRepo, _, _, _, _, project, router, _, _, _, discord := setupChannelMessageRouterTest(t)
	require.NoError(t, settingsRepo.Set(ctx, SendMessageAllowExplicitTargetsSetting+":"+project.ID, "true"))

	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:channel:123456789012345678", Message: "hello"})
	require.True(t, res.OK, "discord:channel:<id> must route as channel send: %#v", res)
	require.Equal(t, "123456789012345678", discord.channelID)
	require.Empty(t, discord.userID, "discord:channel:<id> must not dispatch as a DM")
}

func TestChannelMessageRouter_DiscordChannelSyntaxDoesNotResolveSavedUserTarget(t *testing.T) {
	ctx, storeEnv, _, _, _, _, _, project, router, _, _, _, discord := setupChannelMessageRouterTest(t)
	require.NoError(t, storeEnv.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{ID: "discord-user-only", ProjectID: project.ID, Platform: "discord", TargetKind: "user", TargetID: "1518288288572641398"}))

	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:channel:1518288288572641398", Message: "channel message"})
	require.False(t, res.OK)
	require.Contains(t, res.Error, "This discord channel is unavailable")
	require.Empty(t, discord.channelID, "user-only saved target must not satisfy discord:channel:<id>")
	require.Empty(t, discord.userID, "discord:channel:<id> must not dispatch through a saved user-DM target")
}

func TestExecuteSendMessageToolDiscordTargetRoundTrip(t *testing.T) {
	ctx, _, settings, _, _, _, _, project, router, _, _, _, discord := setupChannelMessageRouterTest(t)
	require.NoError(t, settings.Set(ctx, SendMessageAllowExplicitTargetsSetting, "true"))
	for _, target := range []string{"discord:channel:20", "discord:channel:20:21", "discord:user:20"} {
		t.Run(target, func(t *testing.T) {
			*discord = fakeDiscordOutbound{}
			out, err := ExecuteSendMessageTool(ctx, router, project.ID, json.RawMessage(fmt.Sprintf(`{"target":%q,"message":"first"}`, target)))
			require.NoError(t, err)
			var result SendMessageResult
			require.NoError(t, json.Unmarshal([]byte(out), &result))
			require.True(t, result.OK, result.Error)
			require.Equal(t, target, result.Target)
			want := *discord
			want.text = "follow-up"
			*discord = fakeDiscordOutbound{}
			next := router.Send(ctx, project.ID, SendMessageRequest{Target: result.Target, Message: want.text})
			require.True(t, next.OK, next.Error)
			require.Equal(t, want, *discord)
		})
	}
}

func TestChannelMessageRouter_DiscordTypedTargetsIgnoreSavedTargets(t *testing.T) {
	ctx, storeEnv, _, _, _, _, _, project, router, _, _, _, discord := setupChannelMessageRouterTest(t)
	require.NoError(t, storeEnv.Settings.Set(ctx, SendMessageAllowExplicitTargetsSetting, "true"))
	require.NoError(t, storeEnv.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{ID: "discord-colliding-user", ProjectID: project.ID, Platform: "discord", TargetKind: "user", TargetID: "1518288288572641398"}))
	require.NoError(t, storeEnv.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{ID: "discord-colliding-channel", ProjectID: project.ID, Platform: "discord", TargetKind: "channel", TargetID: "1518288288572641398"}))
	require.NoError(t, storeEnv.Fixtures.SeedChannelTarget(ctx, models.ChannelTarget{ID: "discord-threaded-channel", ProjectID: project.ID, Platform: "discord", TargetKind: "channel", TargetID: "2518288288572641398", ThreadID: "987654321012345678"}))

	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:channel:1518288288572641398", Message: "channel message"})
	require.True(t, res.OK, "discord:channel:<id> must resolve the channel target when user and channel IDs collide: %#v", res)
	require.Equal(t, "1518288288572641398", discord.channelID)
	require.Empty(t, discord.threadID)
	require.Empty(t, discord.userID)

	discord.channelID = ""
	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:channel:2518288288572641398:987654321012345678", Message: "threaded channel message"})
	require.True(t, res.OK, "discord:channel:<id>:<thread_id> must preserve thread handling: %#v", res)
	require.Equal(t, "2518288288572641398", discord.channelID)
	require.Equal(t, "987654321012345678", discord.threadID)
	require.Empty(t, discord.userID)

	discord.channelID = ""
	discord.threadID = ""
	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:user:1518288288572641398", Message: "dm message"})
	require.True(t, res.OK, "discord:user:<id> must still resolve the user-DM target: %#v", res)
	require.Equal(t, "1518288288572641398", discord.userID)
	require.Empty(t, discord.channelID)
}

// TestChannelMessageRouter_UserDMSyntaxInvalidIDRejected verifies that malformed user IDs
// with the platform:user:<id> syntax are rejected cleanly.
func TestChannelMessageRouter_UserDMSyntaxInvalidIDRejected(t *testing.T) {
	ctx, _, settingsRepo, _, _, _, _, project, router, slack, _, _, discord := setupChannelMessageRouterTest(t)
	require.NoError(t, settingsRepo.Set(ctx, SendMessageAllowExplicitTargetsSetting+":"+project.ID, "true"))

	res := router.Send(ctx, project.ID, SendMessageRequest{Target: "slack:user:", Message: "hi"})
	require.False(t, res.OK)
	require.Contains(t, res.Error, "slack:user:<user_id>")
	require.Empty(t, slack.userID)

	res = router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:user:", Message: "hi"})
	require.False(t, res.OK)
	require.Contains(t, res.Error, "discord:user:<user_id>")
	require.Empty(t, discord.userID)
}

// TestChannelMessageRouter_AuditRowIncludesTargetKind verifies that send audit rows
// record target_kind for both channel and user DM sends.
func TestChannelMessageRouter_AuditRowIncludesTargetKind(t *testing.T) {
	ctx, storeEnv, _, _, _, _, _, project, router, slack, _, _, discord := setupChannelMessageRouterTest(t)
	require.NoError(t, storeEnv.Settings.Set(ctx, SendMessageAllowExplicitTargetsSetting, "true"))

	// Channel target send — audit row should record target_kind 'channel'.
	require.True(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "slack:C123", Message: "channel msg"}).OK)
	require.Equal(t, "C123", slack.channelID)

	// User-kind DM target send — audit row should record target_kind 'user'.
	require.True(t, router.Send(ctx, project.ID, SendMessageRequest{Target: "discord:user:1518288288572641398", Message: "dm msg"}).OK)
	require.Equal(t, "1518288288572641398", discord.userID)

	sends, err := storeEnv.Fixtures.ChannelMessageSends(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, sends, 2)
	var sawChannel, sawUser bool
	for _, s := range sends {
		if s.TargetID == "C123" {
			sawChannel = true
			require.Equal(t, "channel", s.TargetKind, "channel send audit must record target_kind=channel")
		}
		if s.TargetID == "1518288288572641398" {
			sawUser = true
			require.Equal(t, "user", s.TargetKind, "user DM send audit must record target_kind=user")
		}
	}
	require.True(t, sawChannel, "expected channel send audit row")
	require.True(t, sawUser, "expected user DM send audit row")
}

func TestChannelMessageRouterXRequiresOAuth2AndAuditsFailure(t *testing.T) {
	ctx, storeEnv, _, _, _, _, _, project, router, _, _, _, _ := setupChannelMessageRouterTest(t)
	require.NoError(t, storeEnv.Settings.Set(ctx, SendMessageAllowExplicitTargetsSetting, "true"))
	target, err := NormalizeOutboundChannelTarget(models.ChannelTarget{ID: "x-home", ProjectID: project.ID, Platform: "x", TargetID: "me", Home: true})
	require.NoError(t, err)
	require.Equal(t, "account", target.TargetKind)
	require.NoError(t, storeEnv.Fixtures.SeedChannelTarget(ctx, target))
	result := router.Send(ctx, project.ID, SendMessageRequest{Target: "x:me", Message: "release update"})
	require.False(t, result.OK)
	require.Contains(t, result.Error, "OAuth 2.0")
	sends, err := storeEnv.Fixtures.ChannelMessageSends(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, sends, 1)
	require.Equal(t, "x", sends[0].Platform)
	require.Equal(t, "account", sends[0].TargetKind)
	bad := router.Send(ctx, project.ID, SendMessageRequest{Target: "x:not-me", Message: "blocked"})
	require.False(t, bad.OK)
}

func TestOutboundRetrySafety(t *testing.T) {
	ctx := context.Background()
	discord, _, _, _, _, _, _ := newDiscordServiceForTest(t)
	require.True(t, discord.SendOutboundMessage(ctx, "channel", "", "text").SafeToRetry)
	require.True(t, discord.SendOutboundDirectMessage(ctx, "user", "text").SafeToRetry)
	discord.sendMessageFunc = func(string, string, string) (string, error) {
		return "", fmt.Errorf("discord bot token is not configured")
	}
	require.False(t, discord.SendOutboundMessage(ctx, "channel", "", "text").SafeToRetry)
	discord.sendMessageFunc = func(string, string, string) (string, error) { return "", context.DeadlineExceeded }
	require.False(t, discord.SendOutboundMessage(ctx, "channel", "", "text").SafeToRetry)
	require.True(t, new(TelegramService).SendOutboundMessage(ctx, 0, 0, "text").SafeToRetry)
	require.True(t, new(TelegramService).SendOutboundMessage(ctx, 123, 0, "text").SafeToRetry)
}

func TestChannelMessageRouterRejectsUnsupportedThreads(t *testing.T) {
	for _, tc := range []struct{ platform, kind, id string }{
		{"slack", "user", "U12345"}, {"discord", "user", "123456789123456780"}, {"email", "email", "team@example.org"},
	} {
		t.Run(tc.platform, func(t *testing.T) {
			ctx, env, _, _, _, _, _, project, router, slack, _, email, discord := setupChannelMessageRouterTest(t)
			dest := models.ChannelTarget{ID: "legacy", ProjectID: project.ID, Platform: tc.platform, TargetKind: tc.kind, TargetID: tc.id, Name: "old", ThreadID: "123", Home: true}
			if tc.platform == "email" {
				dest.ConnectionID = email.assign(t, env, project.ID, router)
			}
			_, err := NormalizeOutboundChannelTarget(dest)
			require.ErrorContains(t, err, "do not support thread IDs")
			require.NoError(t, env.Fixtures.SeedChannelTarget(ctx, dest))
			for _, ref := range []string{tc.platform, tc.platform + ":#old"} {
				result := router.Send(ctx, project.ID, SendMessageRequest{Target: ref, Message: "test"})
				require.False(t, result.OK)
				require.Contains(t, result.Error, "explicit")
			}
			direct := ChannelTarget{ConnectionID: dest.ConnectionID, Platform: tc.platform, TargetKind: tc.kind, TargetID: tc.id, ThreadID: "123"}
			result := router.SendDirectTarget(ctx, project.ID, direct, SendMessageRequest{Message: "test"})
			require.Contains(t, result.Error, "do not support thread IDs")
			require.Empty(t, slack.userID)
			require.Empty(t, discord.userID)
			require.Empty(t, email.to)
			direct.ThreadID = ""
			result = router.SendDirectTarget(ctx, project.ID, direct, SendMessageRequest{Message: "test"})
			require.True(t, result.OK, result.Error)
		})
	}
}

func TestChannelMessageRouter_DirectMessageRetryBoundary(t *testing.T) {
	for platform, user := range map[string]string{"slack": "U0AQYLJR14Y", "discord": "1518288288572641398"} {
		t.Run(platform, func(t *testing.T) {
			router := NewChannelMessageRouter(nil, nil)
			target := ChannelTarget{ProjectID: "project", Platform: platform, TargetKind: "user", TargetID: user, Name: "recipient"}
			opens, posts := 0, 0
			open := func(id string) (string, error) {
				require.Equal(t, user, id)
				opens++
				if opens == 1 {
					return "", context.DeadlineExceeded
				}
				return "dm", nil
			}
			post := func(channel, thread, text string) (string, error) {
				require.Equal(t, "dm", channel)
				posts++
				return "", context.DeadlineExceeded
			}
			router.SetSlackService(&SlackService{openConversationFn: open, postMessageFn: post})
			router.SetDiscordService(&DiscordService{createDMChannelFunc: open, sendMessageFunc: post})
			send := func() SendMessageResult {
				return router.SendDirectTarget(t.Context(), target.ProjectID, target, SendMessageRequest{Message: "Reviewed reply"})
			}
			first := send()
			require.False(t, first.OK)
			require.Equal(t, 1, opens)
			require.Zero(t, posts)
			require.True(t, first.SafeToRetry)
			retry := send()
			require.False(t, retry.OK)
			require.Equal(t, 2, opens)
			require.Equal(t, 1, posts)
			require.False(t, retry.SafeToRetry)
		})
	}
}
