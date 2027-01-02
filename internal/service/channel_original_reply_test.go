package service

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

type originalReplyFixture struct {
	*channelFixture
	x persistence.XStore
}

func (f originalReplyFixture) Send(ctx context.Context, a channel.Action) channel.Result {
	if a.Origin.Provider == "x" && f.x.XCheck(ctx, a) != nil {
		return channel.Result{Blocked: true}
	}
	return f.channelFixture.Send(ctx, a)
}

func (originalReplyFixture) AutomaticRepliesEnabled() bool { return false }
func (originalReplyFixture) DiscordThreadParent(_ context.Context, thread string) (string, error) {
	if thread == "21" {
		return "20", nil
	}
	return "", channel.ErrUnavailable
}

func TestSendMessageOriginalReply(t *testing.T) {
	ctx, env, _, _, _, _, _, p, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	bob := discordTestMember(t, env, "bob")
	actor := models.WithPrincipal(t.Context(), models.Principal{UserID: bob, OrgID: models.DefaultOrgID})
	role := func(value string) {
		require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, bob, value))
	}
	role("editor")
	db := env.ChannelConnections
	manager := channel.NewManager(8, db)
	defer manager.Shutdown(ctx)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	r.ConfigureConnections(db, manager, db.Authorize)
	r.SetSteeringInputs(env.ThreadInputs)
	started := make(chan channel.Generation, 8)
	writes := make(chan channel.Action, 20)
	for _, provider := range []string{"email", "slack", "discord", "telegram", "x"} {
		manager.Register(provider, func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
			return originalReplyFixture{&channelFixture{c, started, writes}, db.(persistence.XStore)}, nil
		})
		c := channel.Connection{ID: provider, Provider: provider, Scope: "fixture", Account: "42", Enabled: true, OwnerID: models.DefaultOrgID, OwnerKind: "organization", CredentialRef: "fixture"}
		if provider == "x" {
			c.CredentialRef = "x_grants"
			c.Config = `{"Intake":true,"Responses":false,"WrittenApproval":true,"AutomationConsent":true,"ReplyOptIn":["77"],"DMOptIn":["77"],"Scopes":["tweet.write","tweet.read","dm.read","dm.write"]}`
		}
		if provider == "email" {
			c.CredentialRef = "channel_mailboxes"
			c.Account, c.Scope = "bot@example.org", "imap.example.org"
		}
		require.NoError(t, db.Save(ctx, c, 0))
		require.NoError(t, db.Assign(ctx, p.ID, c.ID, true, false, 0))
	}
	reload := func(t *testing.T, count int) {
		t.Helper()
		connections, err := db.Desired(ctx)
		require.NoError(t, err)
		require.NoError(t, manager.Reload(connections))
		for range count {
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("simulated provider failed to start")
			}
		}
	}
	reload(t, 5)
	pendingReview := func(t *testing.T) models.Alert {
		t.Helper()
		alerts, err := env.Alerts.ListByProject(ctx, p.ID, 30)
		require.NoError(t, err)
		var pending []models.Alert
		for _, a := range alerts {
			if a.DecisionState == models.AlertDecisionPending {
				pending = append(pending, a)
			}
		}
		require.Len(t, pending, 1)
		return pending[0]
	}
	request := SendMessageRequest{Action: "reply", Target: "original", Message: "The exact response"}
	for _, tc := range []struct{ provider, kind, sender, conversation, parent, admission, field, recipient string }{
		{"slack", "channel", "U1", "C2", "11.02", "C2", "outbound.channel", "C2"},
		{"slack", "user", "U1", "D3", "11.03", "U1", "outbound.user", "U1"},
		{"discord", "channel", "41", "21", "50", "20", "outbound.channel", "20"},
		{"discord", "user", "41", "24", "51", "41", "outbound.user", "41"},
		{"telegram", "chat", "71", "-900", "12", "-900:12", "outbound.chat", "-900:12"},
		{"email", "email", "sender@example.org", "sender@example.org", "<origin@example.org>", "sender@example.org", "outbound.email", "sender@example.org"},
		{"x", "account", "77", "99", "101", "42", "outbound.public", "77"},
		{"x", "user", "77", "77", "", "77", "outbound.user", "77"},
	} {
		t.Run(tc.provider+"_"+tc.kind, func(t *testing.T) {
			o, err := db.Resolve(ctx, p.ID, tc.provider, tc.provider)
			require.NoError(t, err)
			o.Principal, o.Sender = models.BootstrapUserID, tc.sender
			o.TargetKind, o.Conversation, o.Parent, o.AdmissionTarget = tc.kind, tc.conversation, tc.parent, tc.admission
			if tc.provider == "email" {
				o.EmailVerified, o.EmailSubject, o.EmailReferences, o.EmailSession = true, "Question", "<first@example.org>", "mail:email:session"
			}
			external := &models.Execution{IsFollowup: true, Status: models.ExecCompleted, PromptSent: "Another channel"}
			task := &models.Task{ProjectID: p.ID, CreatedVia: tc.provider, Title: t.Name(), Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
			require.NoError(t, env.Tasks.CreateWithGoalAndCallback(ctx, task, nil, func(tx persistence.Tx) error {
				if err := db.Remember(ctx, tx, "task", task.ID, o); err != nil {
					return err
				}
				external.TaskID = task.ID
				if err := env.Executions.CreateInTx(actor, tx, external); err != nil {
					return err
				}
				later := o
				later.Principal, later.Conversation, later.Parent = bob, "different", "later"
				return db.Remember(ctx, tx, "execution", external.ID, later)
			}))
			manual := &models.Execution{TaskID: task.ID, IsFollowup: true, Status: models.ExecCompleted, PromptSent: "Web follow-up"}
			require.NoError(t, env.Executions.Create(actor, manual))
			router := r.ForWork(task.ID, manual.ID)
			var info map[string]any
			require.NoError(t, json.Unmarshal([]byte(router.ChannelContext(actor, p.ID)), &info))
			require.Equal(t, tc.provider, info["origin"])
			require.Equal(t, models.TaskOriginWeb, info["execution_source"])
			require.Equal(t, true, info["original_conversation_available"])
			require.Equal(t, false, info["automatic_reply"])
			require.True(t, router.HandleReply(actor, task, ChannelReplyContext{}, "private", ""))
			// Queued inputs carry their explicit web source through completion.
			for _, problem := range []string{"", "failed", "cancelled"} {
				require.True(t, router.HandleReply(actor, task, ChannelReplyContext{Source: models.TaskOriginWeb}, "private", problem))
			}
			require.Empty(t, writes)
			state, err := env.Fixtures.ChannelDeliveryState(ctx, "reply:"+manual.ID)
			require.Error(t, err)
			require.Empty(t, state)
			target, ok := r.ForWork(task.ID, external.ID).originalReplyTarget(actor, p.ID)
			require.True(t, ok)
			require.Equal(t, o, *target.original)
			sendMode := "ask"
			if tc.provider == "x" {
				sendMode = "allow" // Both X replies and DMs still require approval.
			}
			modes := []channel.Edit{nativeMode("actions.send", sendMode), nativeMode("actions.reply", "off")}
			if tc.kind == "user" {
				modes = append(modes, nativeMode("actions.dm", "allow"))
			}
			nativePolicy(t, ctx, db, p.ID, tc.provider, modes...)
			require.NotEqual(t, channel.ErrReview.Error(), router.Send(actor, p.ID, request).Error, "no review without recipient permission")
			require.Empty(t, writes)
			require.NoError(t, db.RecordMember(ctx, o, tc.field, channel.Member{ID: tc.recipient}, false))
			nativePolicy(t, ctx, db, p.ID, tc.provider, nativeList("", tc.field, tc.recipient))
			if tc.kind == "user" {
				nativePolicy(t, ctx, db, p.ID, tc.provider, nativeMode("actions.dm", "off"))
				require.NotEqual(t, channel.ErrReview.Error(), router.Send(actor, p.ID, request).Error)
				require.Empty(t, writes)
				nativePolicy(t, ctx, db, p.ID, tc.provider, nativeMode("actions.dm", "allow"))
			}
			for _, bad := range []SendMessageRequest{
				{Action: "reply", Target: "slack:C2", Message: "wrong"},
				{Action: "reply", Target: "original", ConnectionID: tc.provider, Message: "wrong"},
				{Action: "reply", Target: "original", Subject: "changed", Message: "wrong"},
			} {
				require.False(t, router.Send(actor, p.ID, bad).OK)
			}
			_, err = ExecuteSendMessageTool(actor, router, p.ID, []byte(`{"action":"reply","target":"original","message":"wrong","thread_id":"42"}`))
			require.Error(t, err)
			require.False(t, r.ForWork("missing", external.ID).Send(actor, p.ID, request).OK)
			require.False(t, router.Send(actor, "default", request).OK)
			result := router.Send(actor, p.ID, request)
			require.Equal(t, channel.ErrReview.Error(), result.Error)
			require.Empty(t, writes)
			alert := pendingReview(t)
			require.Contains(t, alert.Body, request.Message)
			require.Contains(t, alert.Body, tc.conversation)
			require.Contains(t, alert.Body, bob)
			handled, err := r.ReviewChannelAction(ctx, p.ID, alert.ID, "approved")
			require.NoError(t, err)
			require.True(t, handled)
			require.Len(t, writes, 1)
			sent := <-writes
			require.Equal(t, bob, sent.Origin.Principal)
			require.Equal(t, task.ID, sent.OriginalTaskID)
			require.Equal(t, manual.ID, sent.ExecutionID)
			require.Equal(t, tc.conversation, sent.Target)
			require.Equal(t, tc.parent, sent.Thread)
			require.Equal(t, tc.provider, sent.Origin.ConnectionID)
			require.Equal(t, request.Message, sent.Body)
			_, err = r.ReviewChannelAction(ctx, p.ID, alert.ID, "approved")
			require.Error(t, err)
			forged := sent
			forged.Thread, forged.Origin.Parent = "other", "other"
			require.ErrorIs(t, db.Authorize(actor, forged), channel.ErrUnavailable)
			if tc.provider == "email" {
				checkOriginalEmailDelivery(t, actor, sent)
			}
			nativePolicy(t, ctx, db, p.ID, tc.provider, nativeMode("actions.send", "off"), nativeMode("actions.reply", "allow"))
			require.False(t, router.Send(actor, p.ID, request).OK)
			require.Empty(t, writes)
			if tc.provider == "slack" && tc.kind == "user" {
				// A new default with the same recipient must never take over a task.
				other := channel.Connection{ID: "other", Provider: "slack", Scope: "other", Account: "43", Enabled: true, OwnerID: models.DefaultOrgID, OwnerKind: "organization", CredentialRef: "fixture"}
				require.NoError(t, db.Save(ctx, other, 0))
				require.NoError(t, db.Assign(ctx, p.ID, other.ID, true, true, 0))
				reload(t, 1)
				nativePolicy(t, ctx, db, p.ID, tc.provider, nativeMode("actions.send", "allow"), nativeMode(tc.field, "all"))
				require.True(t, router.Send(actor, p.ID, request).OK)
				require.Len(t, writes, 1)
				require.Equal(t, sent, <-writes)
				require.NoError(t, db.Assign(ctx, p.ID, o.ConnectionID, false, false, 1))
				require.False(t, router.Send(actor, p.ID, request).OK)
				require.NoError(t, db.Assign(ctx, p.ID, o.ConnectionID, true, false, 2))
				require.False(t, router.Send(actor, p.ID, request).OK)
				require.Empty(t, writes)
			}
			if tc.provider == "slack" && tc.kind == "channel" {
				nativePolicy(t, ctx, db, p.ID, tc.provider, nativeMode("actions.send", "allow"))
				input, err := json.Marshal(request)
				require.NoError(t, err)
				out, err := ExecuteSendMessageTool(actor, router, p.ID, input)
				require.NoError(t, err)
				require.Contains(t, out, `"ok":true`)
				require.Len(t, writes, 1)
				require.Equal(t, sent, <-writes)
				nativePolicy(t, ctx, db, p.ID, tc.provider, nativeMode("actions.send", "ask"))
				later := r.ForWork(task.ID, external.ID)
				require.Equal(t, channel.ErrReview.Error(), later.Send(actor, p.ID, request).Error)
				pending := pendingReview(t)
				role("viewer")
				_, err = r.ReviewChannelAction(ctx, p.ID, pending.ID, "approved")
				require.ErrorIs(t, err, channel.ErrConflict)
				require.Empty(t, writes)
				_, err = r.ReviewChannelAction(ctx, p.ID, pending.ID, "dismissed")
				require.NoError(t, err)
				require.False(t, router.Send(actor, p.ID, request).OK)
				role("editor")
			}
		})
	}
}

func checkOriginalEmailDelivery(t *testing.T, ctx context.Context, a channel.Action) {
	t.Helper()
	var delivered []string
	mail := &EmailService{sendMail: func(_ context.Context, c EmailRuntimeConfig, to, subject, body, id, parent, refs string) error {
		delivered = append(delivered, c.Address, to, subject, body, parent, refs)
		return nil
	}}
	cfg := EmailRuntimeConfig{Address: a.Origin.Account, IMAPHost: a.Origin.Scope, SMTPHost: "smtp.example.org", SMTPPort: 587, IMAPPort: 993, Password: "fixture", SendResponses: false}
	m := mailboxRuntime{base: mail, c: channel.Connection{ID: a.Origin.ConnectionID}, cfg: cfg}
	auto := a
	auto.OriginalTaskID = ""
	require.True(t, m.Send(ctx, auto).Blocked)
	require.True(t, m.Send(ctx, a).OK)
	require.Equal(t, []string{"bot@example.org", "sender@example.org", "Re: Question", a.Body, "<origin@example.org>", "<first@example.org> <origin@example.org>"}, delivered)
}

func TestSendMessageOriginalReplyAdapters(t *testing.T) {
	ctx := t.Context()
	check := func(origin channel.Origin, deliver func(context.Context, channel.Action) error) {
		t.Helper()
		reply := origin.OriginalReply("task", "bob", "message")
		auto := reply
		auto.OriginalTaskID = ""
		require.ErrorIs(t, deliver(ctx, auto), channel.ErrUnavailable)
		require.NoError(t, deliver(ctx, reply))
	}
	slack := &SlackService{}
	posts := newSlackInstallationFixture(t, slack).posts
	workspace := stagedSlack(t, slack, "one", "a", false)
	verifySlackFixture(t, workspace, "T1")
	require.NoError(t, workspace.setSetting(ctx, SlackSettingSendResponses, "false"))
	require.NoError(t, workspace.StartInstallation())
	origin := channel.Origin{Provider: "slack", ConnectionID: "one", Scope: "T1", Account: "U9", Sender: "U1", TargetKind: "channel", Conversation: "C1", Parent: "11.02"}
	check(origin, workspace.DeliverInstallation)
	origin.TargetKind, origin.Conversation = "user", "D2"
	check(origin, workspace.DeliverInstallation)
	require.Len(t, posts, 2)
	require.Equal(t, "a/C1/11.02/message", <-posts)
	require.Equal(t, "a/D2/11.02/message", <-posts)

	f := &discordFixture{}
	discord := discordInstall(t, &DiscordService{httpClient: &http.Client{Transport: f}}, "one", "a")
	require.NoError(t, discord.settingsRepo.Set(ctx, DiscordSettingSendResponses, "false"))
	origin = channel.Origin{Provider: "discord", Scope: "discord", ConnectionID: "one", Account: "101", Conversation: "21", Parent: "50", TargetKind: "channel", AdmissionTarget: "20", Sender: "41"}
	check(origin, discord.DeliverInstallation)
	origin.TargetKind, origin.Conversation, origin.AdmissionTarget = "user", "24", "41"
	check(origin, discord.DeliverInstallation)
	require.Equal(t, []string{"Bot a/21/messages/50", "Bot a/24/messages/50"}, f.posts)

	var sent []string
	telegram := telegramTestPrototype(func(r *http.Request, id, method string) (*http.Response, error) {
		sent = append(sent, id+"/"+method+"/"+r.Form.Get("chat_id")+"/"+r.Form.Get("message_thread_id"))
		return telegramTestResponse(`{"ok":true,"result":{"message_id":5}}`), nil
	})
	settings := telegramSettingsForBot("41")
	settings.values[TelegramSettingSendResponses] = "false"
	bot, err := telegram.NewInstallation(ctx, settings)
	require.NoError(t, err)
	origin = channel.Origin{Provider: "telegram", Scope: "telegram", ConnectionID: "bot-41", Account: "41", Conversation: "-900", Parent: "12", TargetKind: "chat", Sender: "71"}
	check(origin, bot.DeliverInstallation)
	require.Equal(t, []string{"41/sendRichMessage/-900/12"}, sent)
}
