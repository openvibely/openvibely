package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type discordFixture struct {
	sync.Mutex
	revoked            bool
	failAt             int
	posts              []string
	downloads, lookups int
	failLookup         bool
}

func (f *discordFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	f.Lock()
	defer f.Unlock()
	token := req.Header.Get("Authorization")
	bot := map[string]string{"Bot a": "101", "Bot rotated": "101", "Bot b": "102"}[token]
	path := req.URL.Path
	at := func(s string) bool { return strings.HasSuffix(path, s) }
	code, body := 200, ""
	switch {
	case req.URL.Host == "cdn.discordapp.com" && at("/attachments/21/81/note.txt") && token == "" && req.URL.Query().Get("signature") == "fresh":
		f.downloads++
		body = "hello"
	case bot == "101" && at("/channels/21/messages/80"):
		f.lookups++
		if f.failLookup {
			return nil, context.DeadlineExceeded
		}
		body = `{"id":"80","author":{"id":"41"},"channel_id":"21","content":"edited","attachments":[{"id":"81","filename":"note.txt","size":5,"url":"https://cdn.discordapp.com/attachments/21/81/note.txt?signature=fresh"}]}`
	case bot == "":
		code, body = 401, `{"message":"redact me"}`
	case at("/users/@me"):
		body = fmt.Sprintf(`{"id":%q,"bot":true,"username":"helper"}`, bot)
	case at("/users/@me/guilds"):
		body = `[{"id":"1"}]`
		if bot == "101" {
			body = `[{"id":"1"},{"id":"2"}]`
		}
	case at("/channels/20"):
		body = `{"id":"20","type":0,"guild_id":"1","parent_id":"99"}`
	case at("/channels/21"):
		body = `{"id":"21","type":11,"guild_id":"1","parent_id":"20"}`
	case at("/channels/22") && bot == "101":
		body = `{"id":"22","type":0,"guild_id":"2","name":"engineering"}`
	case at("/channels/23"):
		body = `{"id":"23","type":11,"guild_id":"2","parent_id":"20"}`
	case at("/channels/24"), at("/users/@me/channels"):
		body = `{"id":"24","type":1,"recipients":[{"id":"41"}]}`
	case at("/guilds/1/members/41") && !f.revoked, at("/guilds/2/members/41") && bot == "101":
		body = `{"user":{"id":"41","username":"same"}}`
	case at("/guilds/2/members/42") && bot == "101":
		body = `{"user":{"id":"42","username":"same"}}`
	case at("/messages") && req.Method == http.MethodPost:
		var msg discordgo.MessageSend
		if err := json.NewDecoder(req.Body).Decode(&msg); err != nil {
			return nil, err
		}
		parent := ""
		if msg.Reference != nil {
			parent = msg.Reference.MessageID
		}
		f.posts = append(f.posts, token+"/"+strings.Split(path, "/channels/")[1]+"/"+parent)
		if f.failAt == len(f.posts) {
			return nil, context.DeadlineExceeded
		}
		body = `{"id":"1000"}`
	default:
		code, body = 404, `{"message":"missing"}`
	}
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func discordInstall(t *testing.T, prototype *DiscordService, id, token string) *DiscordService {
	t.Helper()
	ctx := t.Context()
	svc, err := prototype.NewInstallation(ctx, &botSettings{values: map[string]string{"connection_id": id, "lease": persistence.NewID(), DiscordSettingBotToken: token}})
	require.NoError(t, err)
	var profile channel.IdentityProfile
	scope, bot, err := svc.VerifyInstallation(channel.WithIdentityProfile(ctx, &profile))
	require.Equal(t, "helper", profile.Username)
	require.NoError(t, err)
	require.Equal(t, "discord", scope)
	svc.installation.open = func(sess *discordgo.Session) error {
		sess.State.User = &discordgo.User{ID: bot, Bot: true}
		sess.LastHeartbeatAck = time.Now()
		return nil
	}
	require.NoError(t, svc.StartInstallationContext(ctx))
	t.Cleanup(svc.StopInstallation)
	return svc
}

func TestDiscordInstallationLifecycle(t *testing.T) {
	ctx := t.Context()
	f := &discordFixture{}
	prototype := &DiscordService{httpClient: &http.Client{Transport: f}, userProjects: map[string]string{"41": "legacy"}}
	a, b := discordInstall(t, prototype, "one", "a"), discordInstall(t, prototype, "two", "b")
	require.NotSame(t, a.session, b.session)
	require.Empty(t, a.userProjects)
	require.Nil(t, a.discordAuthRepo)
	require.False(t, prototype.IsRunning())
	require.True(t, b.IsRunning())
	require.False(t, b.session.ShouldReconnectOnError)
	require.Empty(t, f.posts)
	for _, token := range []string{"", "b", "invalid"} {
		clone, err := prototype.NewInstallation(ctx, &botSettings{values: map[string]string{"connection_id": "one", DiscordSettingBotToken: token, DiscordSettingBotUserID: "101"}})
		require.NoError(t, err)
		_, _, err = clone.VerifyInstallation(ctx)
		require.Error(t, err)
		require.NotContains(t, err.Error(), "redact me")
		require.Error(t, clone.StartInstallation())
		require.True(t, a.IsRunning())
	}
	require.NoError(t, a.settingsRepo.Set(ctx, DiscordSettingSendResponses, "false"))
	require.False(t, a.IsSendResponsesEnabled(ctx))
	require.True(t, b.IsSendResponsesEnabled(ctx))
	a.session.Lock()
	a.session.LastHeartbeatAck = time.Now().Add(-3 * time.Minute)
	a.session.Unlock()
	require.False(t, a.IsRunning())
	a.StopInstallation()
	require.Error(t, a.ValidateMember(ctx, "inbound.channel", "20"))
	rotated := discordInstall(t, prototype, "one", "rotated")
	require.Equal(t, "Bot rotated", rotated.session.Token)
	require.Equal(t, "Bot b", b.session.Token)
	require.True(t, b.IsRunning())
	require.Error(t, rotated.StartInstallation())
	require.False(t, rotated.SendOutboundMessage(ctx, "20", "", "bypass").OK)
	require.False(t, rotated.SendOutboundDirectMessage(ctx, "41", "bypass").OK)
	require.Empty(t, f.posts)
}

func TestDiscordInstallationGateway(t *testing.T) {
	ctx := t.Context()
	f := &discordFixture{}
	prototype := &DiscordService{httpClient: &http.Client{Transport: f}}
	a, b := discordInstall(t, prototype, "one", "a"), discordInstall(t, prototype, "two", "b")
	for _, bad := range []string{"", "0", "001", "name", "-1", "18446744073709551616"} {
		require.False(t, discordID(bad))
		require.Error(t, a.ValidateMember(ctx, "inbound.user", bad))
	}
	var profile channel.IdentityProfile
	require.NoError(t, a.ValidateMember(channel.WithIdentityProfile(ctx, &profile), "inbound.channel", "22"))
	require.Equal(t, "engineering", profile.DisplayName)
	require.Error(t, b.ValidateMember(ctx, "inbound.channel", "22"))
	require.NoError(t, a.ValidateMember(ctx, "inbound.sender", "42"))
	require.Error(t, b.ValidateMember(ctx, "inbound.sender", "42"))
	require.Error(t, b.ValidateMember(ctx, "outbound.channel", "24"))
	require.Error(t, b.ValidateMember(ctx, "outbound.channel", "21"))
	var got []discordIncomingMessage
	record := func(m discordIncomingMessage) { got = append(got, m) }
	a.processIncomingMessageFn, b.processIncomingMessageFn = record, record
	msg := &discordgo.MessageCreate{Message: &discordgo.Message{Author: &discordgo.User{ID: "41", Username: "same"}, ID: "50", GuildID: "1", ChannelID: "20", Content: "<@!101> hello"}}
	emit := func(s *DiscordService) { s.handleMessageCreate(ctx, s.session, msg) }
	emit(a)
	emit(b)
	require.Len(t, got, 1)
	require.Equal(t, "101", got[0].BotID)
	require.Empty(t, got[0].ParentChannelID, "category must not replace channel")
	require.Equal(t, "hello", got[0].Text)
	msg.Content = "<@101> <@102>"
	msg.Attachments = []*discordgo.MessageAttachment{{ID: "51", Filename: "file.png"}}
	msg.ChannelID = "21"
	emit(a)
	emit(b)
	require.Len(t, got, 3)
	require.Equal(t, "102", got[2].BotID)
	require.Equal(t, "21", got[2].ThreadID)
	require.Equal(t, "20", got[2].ParentChannelID)
	require.Contains(t, got[2].Text, "file.png")
	msg.ChannelID = "22"
	msg.GuildID = "2"
	emit(a)
	emit(b)
	require.Len(t, got, 4)
	msg.ChannelID = "23"
	emit(a)
	msg.GuildID = "bad"
	emit(a)
	msg.GuildID = "1"
	msg.ChannelID = "22"
	emit(a)
	msg.ChannelID = "20"
	msg.Author.ID = "42"
	emit(a)
	msg.GuildID = ""
	msg.ChannelID = "24"
	msg.Content = "private"
	emit(a)
	require.Len(t, got, 4)
	msg.Author.ID = "41"
	emit(a)
	require.Len(t, got, 5)
	require.True(t, got[4].IsDM)
	msg.Author.Bot = true
	emit(a)
	require.Len(t, got, 5)
}

func TestDiscordInstallationDelivery(t *testing.T) {
	ctx := t.Context()
	f := &discordFixture{}
	prototype := &DiscordService{httpClient: &http.Client{Transport: f}}
	a, b := discordInstall(t, prototype, "one", "a"), discordInstall(t, prototype, "two", "b")
	o := channel.Origin{Provider: "discord", Scope: "discord", ConnectionID: "one", Account: "101", Conversation: "21", Parent: "50", TargetKind: "channel", AdmissionTarget: "20", Sender: "41"}
	reply := channel.Action{Origin: o, Operation: "reply", Kind: "channel", Target: "21", Thread: "50", Body: "response"}
	require.Error(t, b.DeliverInstallation(ctx, reply))
	require.NoError(t, a.DeliverInstallation(ctx, reply))
	f.revoked = true
	require.Error(t, a.ValidateDiscordOrigin(ctx, o))
	require.Error(t, a.DeliverInstallation(ctx, reply), "membership in a different guild is insufficient")
	f.revoked = false
	reply.Thread = "51"
	require.Error(t, a.DeliverInstallation(ctx, reply))
	reply.Thread = "50"
	reply.Origin.TargetKind, reply.Kind = "user", "user"
	reply.Origin.AdmissionTarget, reply.Origin.Conversation, reply.Target = "41", "24", "24"
	require.NoError(t, a.DeliverInstallation(ctx, reply))
	send := channel.Action{Origin: channel.Origin{Provider: "discord", Scope: "discord", ConnectionID: "two", Account: "102"}, Operation: "send", Kind: "channel", Target: "20", Thread: "21", Body: "new"}
	require.NoError(t, b.DeliverInstallation(ctx, send))
	send.Thread = "23"
	require.Error(t, b.DeliverInstallation(ctx, send))
	send.Thread = "22"
	require.Error(t, b.DeliverInstallation(ctx, send))
	send.Kind, send.Target, send.Thread = "user", "41", ""
	require.NoError(t, b.DeliverInstallation(ctx, send))
	require.Equal(t, []string{"Bot a/21/messages/50", "Bot a/24/messages/50", "Bot b/21/messages/", "Bot b/24/messages/"}, f.posts)
	f.failAt = 6
	send.Body = strings.Repeat("x", 3000)
	err := b.DeliverInstallation(ctx, send)
	require.Error(t, err)
	require.NotErrorIs(t, err, channel.ErrUnavailable)
	require.Len(t, f.posts, 6)
}

func TestDiscordInstallationRepeatedEvents(t *testing.T) {
	for _, authOff := range []bool{true, false} {
		t.Run(fmt.Sprintf("authOff=%t", authOff), func(t *testing.T) { discordRepeatedEvents(t, authOff) })
	}
}

func discordRepeatedEvents(t *testing.T, authOff bool) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	db.(interface{ SetEmailAuthOff(bool) }).SetEmailAuthOff(authOff)
	second := &models.Project{Name: "second"}
	require.NoError(t, env.Projects.Create(ctx, second))
	actor := models.BootstrapUserID
	allow := nativeMode("inbound.sender", "all")
	if !authOff {
		actor = discordTestMember(t, env, "discord-test")
		require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, second.ID, actor, "editor"))
		allow.RunAs = actor
	}
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	llm := NewLLMService(env.LLMConfigs, env.Executions, env.Tasks, env.Projects, env.Schedules, env.Attachments)
	worker := NewWorkerService(llm, 0, env.Projects)
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, env.ProjectAccess, authOff)
	tasks := NewTaskService(env.Tasks, env.Attachments, worker)
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), authOff)
	r.ConfigureConnections(db, channel.NewManager(2, db), db.Authorize)
	defer r.manager.Shutdown(ctx)
	calls := make(chan ChannelChatRunRequest, 8)
	prototype := NewDiscordService(env.Settings, env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, tasks, llm, worker, env.DiscordAuth, env.DiscordTaskContexts)
	f := &discordFixture{}
	prototype.httpClient = &http.Client{Transport: f}
	prototype.SetChannelMessageRouter(r)
	prototype.SetThreadInputRepo(env.ThreadInputs)
	prototype.SetChannelChatRunner(func(_ context.Context, req ChannelChatRunRequest) { calls <- req })
	var followup ChannelTaskRunRequest
	prototype.SetChannelTaskRunner(func(_ context.Context, req ChannelTaskRunRequest) { followup = req })
	a, b := discordInstall(t, prototype, "one", "a"), discordInstall(t, prototype, "two", "b")
	for _, bot := range []*DiscordService{a, b} {
		c := channel.Connection{Provider: "discord", Scope: "discord", ID: bot.installation.id, Account: bot.installation.account, OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "channel_bots"}
		require.NoError(t, db.Save(ctx, c, 0))
		for _, project := range []string{"default", second.ID} {
			require.NoError(t, db.Assign(ctx, project, c.ID, true, false, 0))
			o, err := db.Resolve(ctx, project, "discord", c.ID)
			require.NoError(t, err)
			c.Revision = o.Revision
			require.NoError(t, db.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: "41", RunAs: actor}, false))
			nativePolicy(t, ctx, db, project, "discord", nativeMode("inbound.channel", "all"), nativeMode("inbound.sender", "off"))
		}
		require.NoError(t, db.Acquire(ctx, c, bot.installation.lease))
	}
	msg := &discordgo.MessageCreate{Message: &discordgo.Message{Author: &discordgo.User{ID: "41"}, ID: "50", GuildID: "1", ChannelID: "21", Content: "<@101> <@102> hello"}}
	emit := func(bot *DiscordService) { bot.handleMessageCreate(ctx, bot.session, msg) }
	emit(a)
	for _, project := range []string{"default", second.ID} {
		nativePolicy(t, ctx, db, project, "discord", allow)
	}
	emit(a)
	require.Empty(t, calls, "denied event replayed after policy change")
	msg.ID = "49"
	f.revoked = true
	emit(b)
	f.revoked = false
	emit(b)
	require.Empty(t, calls, "replayed after guild membership restoration")
	msg.ID = "50"
	emit(b)
	emit(b)
	for range 2 {
		select {
		case req := <-calls:
			require.Equal(t, "two", req.ReplyContext.ConnectionID)
			require.False(t, req.RuntimeTools.HasDefinition("switch_project"))
			o, err := db.Origin(ctx, "execution", req.ExecID)
			require.NoError(t, err)
			require.Equal(t, "102", o.Account)
			require.Equal(t, actor, o.Principal)
			require.Equal(t, "21", o.Conversation)
			require.Equal(t, "20", o.AdmissionTarget)
			require.Equal(t, "50", o.Parent)
			if req.ProjectID == "default" {
				target := models.Task{ProjectID: req.ProjectID, Title: "follow up", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "start", AgentID: &req.Agent.ID}
				require.NoError(t, env.Tasks.Create(ctx, &target))
				input := json.RawMessage(`{"task_id":"` + target.ID + `","message":"continue"}`)
				out, handled, isError, err := req.RuntimeTools.Executor(ctx, "send_to_task", input)
				require.NoError(t, err)
				require.True(t, handled)
				require.False(t, isError, out)
				require.Equal(t, "two", followup.ReplyContext.ConnectionID)
				saved, err := db.Origin(ctx, "execution", followup.ExecID)
				require.NoError(t, err)
				require.Equal(t, o, saved)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("missing managed Discord run")
		}
	}
	msg.ID = "51"
	if authOff {
		nativePolicy(t, ctx, db, second.ID, "discord", nativeMode("inbound.channel", "off"))
	} else {
		require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, second.ID, actor, "viewer"))
	}
	emit(a)
	emit(a)
	require.Eventually(t, func() bool {
		pending, err := env.ThreadInputs.ListPendingForChat(ctx, "default")
		return err == nil && len(pending) == 1
	}, 5*time.Second, 10*time.Millisecond)
	for _, project := range []string{"default", second.ID} {
		pending, err := env.ThreadInputs.ListPendingForChat(ctx, project)
		require.NoError(t, err)
		if project == second.ID {
			require.Empty(t, pending)
		} else {
			require.Len(t, pending, 1)
			require.Equal(t, "one", pending[0].ConnectionID)
		}
	}
	require.Empty(t, calls)
}

func TestDiscordInstallationInterruptedStart(t *testing.T) {
	ctx := t.Context()
	prototype := &DiscordService{httpClient: &http.Client{Transport: &discordFixture{}}}
	live := discordInstall(t, prototype, "two", "b")
	for _, mode := range []string{"stop", "identity mismatch", "gateway failure"} {
		t.Run(mode, func(t *testing.T) {
			candidate, err := prototype.NewInstallation(ctx, &botSettings{values: map[string]string{"connection_id": "one", "lease": "candidate", DiscordSettingBotToken: "a"}})
			require.NoError(t, err)
			_, _, err = candidate.VerifyInstallation(ctx)
			require.NoError(t, err)
			entered, release := make(chan struct{}), make(chan struct{})
			candidate.installation.open = func(sess *discordgo.Session) error {
				close(entered)
				<-release
				if mode == "gateway failure" {
					return fmt.Errorf("sensitive gateway message")
				}
				id := "101"
				if mode == "identity mismatch" {
					id = "102"
				}
				sess.State.User = &discordgo.User{ID: id, Bot: true}
				sess.LastHeartbeatAck = time.Now()
				return nil
			}
			result := make(chan error, 1)
			go func() { result <- candidate.StartInstallationContext(ctx) }()
			<-entered
			if mode == "stop" {
				candidate.StopInstallation()
			}
			close(release)
			err = <-result
			require.Error(t, err)
			require.NotContains(t, err.Error(), "sensitive")
			require.False(t, candidate.IsRunning())
			candidate.StopInstallation()
			require.True(t, live.IsRunning())
		})
	}
}

func TestDiscordDurableGatewayRecovery(t *testing.T) {
	env := teststores.New(t)
	teststores.ClearLLMConfigs(t, env.LLMConfigs)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	db.(interface{ SetEmailAuthOff(bool) }).SetEmailAuthOff(true)
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
	r.ConfigureConnections(db, channel.NewManager(2, db), db.Authorize)
	defer r.manager.Shutdown(ctx)
	now := time.Now().Add(10 * time.Second)
	r.inboundNow = func() time.Time { return now }
	llm := NewLLMService(env.LLMConfigs, env.Executions, env.Tasks, env.Projects, env.Schedules, env.Attachments)
	worker := channelTestWorker(env)
	proto := NewDiscordService(env.Settings, env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, NewTaskService(env.Tasks, env.Attachments, worker), llm, worker, env.DiscordAuth, env.DiscordTaskContexts)
	f := &discordFixture{}
	proto.httpClient = &http.Client{Transport: f}
	proto.SetChatAttachmentRepo(env.ChatAttachments)
	proto.SetUploadsDir(t.TempDir())
	proto.SetThreadInputRepo(env.ThreadInputs)
	calls := make(chan ChannelChatRunRequest, 8)
	proto.SetChannelChatRunner(func(_ context.Context, req ChannelChatRunRequest) { calls <- req })
	// Attach the router after opening so the test drives each claim itself.
	bot := discordInstall(t, proto, "one", "a")
	bot.SetChannelMessageRouter(r)
	c := channel.Connection{Provider: "discord", Scope: "discord", ID: "one", Account: "101", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "channel_bots", Revision: 1}
	require.NoError(t, db.Save(ctx, c, 0))
	require.NoError(t, db.Assign(ctx, "default", c.ID, true, false, 0))
	nativePolicy(t, ctx, db, "default", "discord", nativeMode("inbound.channel", "all"), nativeMode("inbound.sender", "all"), nativeMode("inbound.user", "all"))
	require.NoError(t, db.Acquire(ctx, c, bot.installation.lease))
	process := func() bool { return r.processInbound(ctx, c.ID, bot.installation.lease, bot.resumeDiscord) }
	msg := &discordgo.MessageCreate{Message: &discordgo.Message{Author: &discordgo.User{ID: "41"}, ID: "80", GuildID: "1", ChannelID: "21", Content: "<@101> original", Attachments: []*discordgo.MessageAttachment{{ID: "81", Filename: "note.txt", ContentType: "text/plain", Size: 5, URL: "https://cdn.discordapp.com/expired?signature=secret"}}}}
	emit := func() { bot.handleMessageCreate(ctx, bot.session, msg) }
	emit()
	msg.Content = "<@101> duplicate"
	emit()
	require.Zero(t, f.lookups, "intake should not fetch attachments")
	require.True(t, process())
	require.Equal(t, 1, f.downloads)
	require.Empty(t, calls)
	rows, err := r.InboundMessages(ctx, "default")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "model selection failed", rows[0].Reason)
	require.Equal(t, 1, rows[0].Attempts)
	require.False(t, process(), "backoff must survive duplicate intake")
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	msg.ID, msg.Attachments = "82", nil
	emit()
	require.False(t, process(), "next message cannot pass the failed head of the thread")
	msg.ID, msg.GuildID, msg.ChannelID, msg.Content = "83", "", "24", "private"
	emit()
	require.True(t, process(), "an independent DM can progress")
	expect := func(text, id string) {
		t.Helper()
		select {
		case req := <-calls:
			require.Equal(t, text, req.Message)
			require.Equal(t, id, req.ReplyContext.DiscordMessageID)
			require.Equal(t, c.ID, req.ReplyContext.ConnectionID)
			if id == "80" {
				require.Equal(t, "21", req.ReplyContext.DiscordThreadID)
				require.Contains(t, req.AttachmentContext, "note.txt")
				files, err := env.ChatAttachments.ListByExecution(ctx, req.ExecID)
				require.NoError(t, err)
				require.Len(t, files, 1)
				data, err := os.ReadFile(files[0].FilePath)
				require.NoError(t, err)
				require.Equal(t, "hello", string(data))
			}
			require.NoError(t, env.Executions.Complete(ctx, req.ExecID, models.ExecCompleted, "done", "", 1, 1))
		case <-time.After(2 * time.Second):
			t.Fatal("missing Discord run", id)
		}
	}
	expect("private", "83")
	bot.StopInstallation()
	require.NoError(t, db.Release(ctx, c.ID, bot.installation.lease))
	bot = discordInstall(t, proto, "one", "rotated")
	bot.SetChannelMessageRouter(r)
	require.NoError(t, db.Acquire(ctx, c, bot.installation.lease))
	now = now.Add(2 * time.Second)
	f.failLookup = true
	require.True(t, process())
	require.Empty(t, calls, "failed attachment lookup cannot hand off just the text")
	rows, err = r.InboundMessages(ctx, "default")
	require.NoError(t, err)
	require.NotEmpty(t, rows)
	require.Equal(t, "attachment download failed", rows[0].Reason)
	f.failLookup = false
	now = now.Add(3 * time.Second)
	require.True(t, process())
	expect("original", "80")
	require.Equal(t, 3, f.lookups)
	require.Equal(t, 2, f.downloads)
	f.revoked = true
	require.True(t, process())
	f.revoked = false
	msg.ID, msg.GuildID, msg.ChannelID, msg.Content = "82", "1", "21", "<@101> restored"
	emit()
	msg.ID = "80"
	emit()
	now = now.Add(time.Minute)
	require.False(t, process(), "neither a rejected nor a handed-off message may be revived")
	require.Empty(t, calls)
	require.Empty(t, f.posts)
}

func TestDiscordInboundPayloadOmitsSignedURLs(t *testing.T) {
	msg := discordIncomingMessage{Attachments: []discordIncomingAttachment{{ID: "81", FileName: "note.txt", URL: "https://cdn.discordapp.com/?secret", ProxyURL: "https://media.discordapp.net/?secret"}}}
	raw, err := json.Marshal(msg)
	require.NoError(t, err)
	require.NotContains(t, string(raw), "secret")
	require.Contains(t, string(raw), "81")
}

func TestDiscordGatewayAdmissionOrder(t *testing.T) {
	bot := discordInstall(t, &DiscordService{httpClient: &http.Client{Transport: &discordFixture{}}}, "one", "a")
	require.True(t, bot.session.SyncEvents)
	ready, release := make(chan struct{}), make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	got := make(chan string, 3)
	bot.processIncomingMessageFn = func(msg discordIncomingMessage) {
		if msg.MessageID == "51" {
			<-release
		}
		got <- msg.MessageID
	}
	handler := bot.discordGatewayHandler(bot.ctx, ready)
	emit := func(id, channel string) {
		handler(bot.session, &discordgo.MessageCreate{Message: &discordgo.Message{Author: &discordgo.User{ID: "41"}, ID: id, GuildID: "1", ChannelID: channel, Content: "<@101> hello"}})
	}
	emit("51", "21")
	emit("52", "21")
	emit("53", "20")
	require.Empty(t, got)
	close(ready)
	expect := func(id string) {
		t.Helper()
		select {
		case actual := <-got:
			require.Equal(t, id, actual)
		case <-time.After(2 * time.Second):
			t.Fatal("missing gateway callback", id)
		}
	}
	expect("53")
	close(release)
	expect("51")
	expect("52")
}
