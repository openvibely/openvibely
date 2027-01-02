package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type telegramTestSettings struct {
	persistence.SettingsStore
	mu      sync.Mutex
	values  map[string]string
	saves   int
	failure error
}

func telegramSettingsForBot(id string) *telegramTestSettings {
	return &telegramTestSettings{values: map[string]string{"connection_id": "bot-" + id, TelegramSettingBotToken: id + ":fixture", "lease": "lease-" + id}}
}
func (s *telegramTestSettings) Get(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[key], nil
}
func (s *telegramTestSettings) Set(ctx context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if key == telegramOffsetKey {
		if s.failure != nil {
			return s.failure
		}
		s.saves++
	}
	s.values[key] = value
	return nil
}
func telegramTestResponse(body string) *http.Response {
	return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}
}
func telegramTestPrototype(request func(*http.Request, string, string) (*http.Response, error)) *TelegramService {
	return &TelegramService{channelMessageRouter: &ChannelMessageRouter{}, installationClient: &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		token, method, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/bot"), "/")
		id, _, _ := strings.Cut(token, ":")
		if method == "getMe" {
			switch token {
			case "41:bad":
				return telegramTestResponse(`{"ok":false,"error_code":401,"description":"41:bad"}`), nil
			case "41:wrong":
				id = "42"
			}
			return telegramTestResponse(fmt.Sprintf(`{"ok":true,"result":{"id":%s,"is_bot":true,"username":"same"}}`, id)), nil
		}
		if err := r.ParseForm(); err != nil {
			return nil, err
		}
		return request(r, id, method)
	})}}
}

func TestTelegramInstallationsVerifyRotateAndReply(t *testing.T) {
	ctx := t.Context()
	var sent []string
	proto := telegramTestPrototype(func(r *http.Request, id, method string) (*http.Response, error) {
		sent = append(sent, strings.Join([]string{id, method, r.Form.Get("chat_id"), r.Form.Get("message_thread_id")}, "/"))
		if strings.Contains(r.Form.Get("rich_message"), "ambiguous") {
			return nil, io.ErrUnexpectedEOF
		}
		return telegramTestResponse(`{"ok":true,"result":{"message_id":5}}`), nil
	})
	first, second := telegramSettingsForBot("41"), telegramSettingsForBot("42")
	second.values[TelegramSettingRichMessagesV2] = "false"
	second.values[TelegramSettingSendResponses] = "false"
	a, err := proto.NewInstallation(ctx, first)
	require.NoError(t, err)
	b, err := proto.NewInstallation(ctx, second)
	require.NoError(t, err)
	var profile channel.IdentityProfile
	scope, account, err := a.VerifyInstallation(channel.WithIdentityProfile(ctx, &profile))
	require.Equal(t, "same", profile.Username)
	require.NoError(t, err)
	require.Equal(t, "telegram", scope)
	require.Equal(t, "41", account)
	require.False(t, a.IsRunning())
	require.False(t, b.IsRunning())
	require.Empty(t, sent)
	require.True(t, a.IsRichMessagesV2Enabled(ctx))
	require.False(t, b.IsRichMessagesV2Enabled(ctx))
	require.True(t, a.IsSendResponsesEnabled(ctx))
	require.False(t, b.IsSendResponsesEnabled(ctx))
	for _, token := range []string{"41:wrong", "41:bad", "invalid/route"} {
		candidate := telegramSettingsForBot("41")
		candidate.values[TelegramSettingBotToken] = token
		_, err := proto.NewInstallation(ctx, candidate)
		require.ErrorIs(t, err, channel.ErrAuthentication)
		require.NotContains(t, err.Error(), token)
	}
	require.ErrorIs(t, a.UpdateToken("42:fixture"), channel.ErrConflict)
	origin := channel.Origin{ConnectionID: "bot-41", Provider: "telegram", Account: "41", Scope: "telegram", Conversation: "71"}
	reply := channel.Action{Origin: origin, Operation: "reply", Kind: "chat", Target: "71", Body: "hello"}
	require.Error(t, b.DeliverInstallation(ctx, reply))
	require.NoError(t, a.DeliverInstallation(ctx, reply))
	reply.Body = "ambiguous"
	err = a.DeliverInstallation(ctx, reply)
	require.Error(t, err)
	require.NotErrorIs(t, err, channel.ErrUnavailable)
	reply.Origin.Account, reply.Origin.ConnectionID = "42", "bot-42"
	require.Error(t, b.DeliverInstallation(ctx, reply))
	reply.Operation = "send"
	require.NoError(t, b.DeliverInstallation(ctx, reply))
	candidate := telegramSettingsForBot("41")
	candidate.values[TelegramSettingBotToken] = "41:rotated"
	candidate.values[TelegramSettingRichMessagesV2] = "false"
	edited, err := proto.NewInstallation(ctx, candidate)
	require.NoError(t, err)
	require.Equal(t, "41:rotated", edited.bot.Token)
	require.Equal(t, "41:fixture", a.bot.Token)
	require.Equal(t, "42:fixture", b.bot.Token)
	origin.Conversation, origin.Parent = "-900", "12"
	topic := channel.Action{Origin: origin, Operation: "reply", Kind: "chat", Target: "-900", Thread: "13", Body: "forum reply"}
	require.Error(t, edited.DeliverInstallation(ctx, topic))
	topic.Thread = "12"
	require.NoError(t, edited.DeliverInstallation(ctx, topic))
	require.NoError(t, a.DeliverInstallation(ctx, topic))
	require.Equal(t, []string{"41/sendRichMessage/71/", "41/sendRichMessage/71/", "42/sendMessage/71/", "41/sendMessage/-900/12", "41/sendRichMessage/-900/12"}, sent)
}

func TestTelegramInstallationsPollRestartReplay(t *testing.T) {
	ctx := t.Context()
	polls := make(chan string, 16)
	proto := telegramTestPrototype(func(r *http.Request, id, method string) (*http.Response, error) {
		if method != "getUpdates" {
			return nil, errors.New("unexpected write")
		}
		offset := r.Form.Get("offset")
		polls <- id + "/" + offset
		if offset == "0" {
			return telegramTestResponse(`{"ok":true,"result":[{"update_id":100,"message":{"from":{"id":71,"is_bot":true},"chat":{"id":71,"type":"private"}}},{"update_id":100}]}`), nil
		}
		<-r.Context().Done()
		return nil, r.Context().Err()
	})
	next := func(want string) {
		t.Helper()
		select {
		case p := <-polls:
			require.Equal(t, want, p)
		case <-time.After(2 * time.Second):
			t.Fatal("no poll", want)
		}
	}
	first, second := telegramSettingsForBot("41"), telegramSettingsForBot("42")
	start := func(settings *telegramTestSettings) *TelegramService {
		t.Helper()
		svc, err := proto.NewInstallation(ctx, settings)
		require.NoError(t, err)
		require.NoError(t, svc.StartInstallation())
		t.Cleanup(svc.StopInstallation)
		return svc
	}
	a := start(first)
	next("41/0")
	next("41/101")
	b := start(second)
	next("42/0")
	next("42/101")
	require.NoError(t, a.StartInstallation())
	require.False(t, a.LastTelegramPoll().IsZero())
	a.StopInstallation()
	require.False(t, a.IsRunning())
	require.True(t, b.IsRunning())
	replacement, err := proto.NewInstallation(ctx, first)
	require.NoError(t, err)
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	require.NoError(t, replacement.StartInstallationContext(run))
	next("41/101")
	cancel()
	require.Eventually(t, func() bool { return !replacement.IsRunning() }, time.Second, time.Millisecond)
	replacement.StopInstallation()
	require.True(t, b.IsRunning())
	b.StopInstallation()
	require.Equal(t, 1, first.saves)
	require.Equal(t, 1, second.saves)
}

func TestTelegramInstallationPollErrors(t *testing.T) {
	ctx := t.Context()
	for _, tc := range []struct {
		name, body string
		want       error
	}{
		{"revoked", `{"ok":false,"error_code":401}`, channel.ErrAuthentication},
		{"rate limit", `{"ok":false,"error_code":429,"parameters":{"retry_after":9}}`, channel.RetryAfter{Delay: 9 * time.Second}},
		{"conflict", `{"ok":false,"error_code":409}`, channel.ErrUnavailable},
		{"incomplete routing", `{"ok":true,"result":[{"update_id":7,"message":{"from":{"id":71},"chat":{"type":"private","id":71},"text":"hello"}}]}`, channel.ErrUnavailable},
		{"checkpoint", `{"ok":true,"result":[{"update_id":7}]}`, channel.ErrConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			settings := telegramSettingsForBot("41")
			settings.failure = channel.ErrConflict
			proto := telegramTestPrototype(func(*http.Request, string, string) (*http.Response, error) { return telegramTestResponse(tc.body), nil })
			svc, err := proto.NewInstallation(ctx, settings)
			require.NoError(t, err)
			require.ErrorIs(t, svc.pollInstallation(ctx), tc.want)
			require.Zero(t, settings.saves)
			require.True(t, svc.LastTelegramPoll().IsZero())
		})
	}
}

func TestTelegramInstallationNativeMembersAndAttachments(t *testing.T) {
	ctx := t.Context()
	proto := telegramTestPrototype(func(r *http.Request, id, method string) (*http.Response, error) {
		switch method {
		case "getChat":
			if r.Form.Get("chat_id") == "71" {
				return telegramTestResponse(`{"ok":true,"result":{"id":71,"type":"private"}}`), nil
			}
			return telegramTestResponse(`{"ok":true,"result":{"id":-900,"type":"supergroup","title":"Engineering Team","is_forum":true}}`), nil
		case "getChatMember":
			return telegramTestResponse(`{"ok":true,"result":{"user":{"id":41},"status":"member"}}`), nil
		case "getFile":
			return telegramTestResponse(`{"ok":true,"result":{"file_path":"docs/test.txt"}}`), nil
		}
		if r.URL.Path == "/file/bot41:fixture/docs/test.txt" {
			return telegramTestResponse("fixture"), nil
		}
		return nil, errors.New("unexpected request")
	})
	a, err := proto.NewInstallation(ctx, telegramSettingsForBot("41"))
	require.NoError(t, err)
	b, err := proto.NewInstallation(ctx, telegramSettingsForBot("42"))
	require.NoError(t, err)
	for _, field := range []string{"inbound.sender", "inbound.user", "outbound.chat"} {
		require.NoError(t, a.ValidateMember(ctx, field, "71"))
		require.Error(t, a.ValidateMember(ctx, field, "72"))
	}
	for _, field := range []string{"inbound.chat", "outbound.chat"} {
		var profile channel.IdentityProfile
		require.NoError(t, a.ValidateMember(channel.WithIdentityProfile(ctx, &profile), field, "-900:7"))
		require.Equal(t, "Engineering Team", profile.DisplayName)
		require.Error(t, b.ValidateMember(ctx, field, "-900:7"))
	}
	for _, id := range []string{"@same", "71", "0", "+71", "-0900", "-900:0", "-900:07", "-900:", "-900:1:2"} {
		require.Error(t, a.ValidateMember(ctx, "inbound.chat", id))
	}
	for _, m := range []*tgbotapi.Message{
		{From: &tgbotapi.User{ID: 71}, Chat: &tgbotapi.Chat{ID: 72, Type: "private"}},
		{From: &tgbotapi.User{ID: 71}, Chat: &tgbotapi.Chat{ID: 71, Type: "group"}},
		{From: &tgbotapi.User{ID: 71}, Chat: &tgbotapi.Chat{ID: -900, Type: "group"}, SenderChat: &tgbotapi.Chat{ID: -900}},
		{From: &tgbotapi.User{ID: 0}, Chat: &tgbotapi.Chat{ID: -900, Type: "supergroup"}},
	} {
		require.True(t, a.receiveInstallationUpdate(ctx, 10, m, 0))
	}
	_, _, files, err := a.downloadAndSaveTelegramAttachment(ctx, "doc", "test.txt", 7, "text/plain")
	require.NoError(t, err)
	require.Len(t, files, 1)
	defer os.RemoveAll(filepath.Dir(files[0].FilePath))
	data, err := os.ReadFile(files[0].FilePath)
	require.NoError(t, err)
	require.Equal(t, "fixture", string(data))
}

func TestTelegramInstallationCollidingEventsAndTopicOrigins(t *testing.T) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
	r.ConfigureConnections(db, channel.NewManager(2, db), db.Authorize)
	defer r.manager.Shutdown(ctx)
	r.OpenNative(nil, nil, "")
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	worker := channelTestWorker(env)
	proto := NewTelegramPrototype(NewTaskService(env.Tasks, env.Attachments, worker), env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, env.ChatAttachments, nil, worker)
	proto.SetChannelMessageRouter(r)
	proto.SetThreadInputRepo(env.ThreadInputs)
	calls := make(chan ChannelChatRunRequest, 8)
	proto.SetChannelChatRunner(func(_ context.Context, req ChannelChatRunRequest) { calls <- req })
	followups := make(chan ChannelTaskRunRequest, 4)
	proto.SetChannelTaskRunner(func(_ context.Context, req ChannelTaskRunRequest) { followups <- req })
	proto.installationClient = telegramTestPrototype(func(r *http.Request, id, method string) (*http.Response, error) {
		if method == "getUpdates" && r.Form.Get("offset") == "0" {
			return telegramTestResponse(`{"ok":true,"result":[{"update_id":9,"message":{"from":{"id":71,"username":"same"},"chat":{"type":"supergroup","id":-900},"message_thread_id":12,"text":"same topic"}}]}`), nil
		}
		return telegramTestResponse(`{"ok":false,"error_code":409}`), nil
	}).installationClient
	for _, id := range []string{"41", "42"} {
		settings := &botSettings{values: telegramSettingsForBot(id).values}
		c := channel.Connection{ID: settings.values["connection_id"], Provider: "telegram", Scope: "telegram", Account: id, OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "channel_bots", Revision: 1}
		require.NoError(t, db.Save(ctx, c, 0))
		require.NoError(t, db.Assign(ctx, "default", c.ID, true, false, 0))
		require.NoError(t, db.Acquire(ctx, c, settings.values["lease"]))
		nativePolicy(t, ctx, db, "default", "telegram", nativeMode("inbound.sender", "all"), nativeMode("inbound.chat", "all"), nativeMode("inbound.user", "off"))
		svc, err := proto.NewInstallation(ctx, settings)
		require.NoError(t, err)
		from := &tgbotapi.User{ID: 71, UserName: "same"}
		private := &tgbotapi.Message{From: from, Chat: &tgbotapi.Chat{Type: "private", ID: 71}, Text: "denied"}
		require.True(t, svc.receiveInstallationUpdate(t.Context(), 8, private, 0))
		nativePolicy(t, ctx, db, "default", "telegram", nativeMode("inbound.user", "all"))
		require.True(t, svc.receiveInstallationUpdate(t.Context(), 8, private, 0))
		msg := &tgbotapi.Message{From: from, Chat: &tgbotapi.Chat{Type: "supergroup", ID: -900}, Text: "same topic"}
		settings.checkpoint = func(ctx context.Context, v string) error {
			return r.connections.(botStore).BotCheckpoint(ctx, c, settings.values["lease"], v)
		}
		require.ErrorIs(t, svc.pollTelegramUpdates(t.Context(), 0), channel.ErrUnavailable)
		offset, _, err := db.Checkpoint(ctx, c.ID)
		require.NoError(t, err)
		require.Equal(t, "10", offset)
		replacement, err := proto.NewInstallation(ctx, settings)
		require.NoError(t, err)
		require.True(t, replacement.receiveInstallationUpdate(t.Context(), 9, msg, 12))
		require.Empty(t, calls)
		require.True(t, r.processInbound(t.Context(), c.ID, settings.values["lease"], replacement.resumeTelegram))
		require.True(t, replacement.receiveInstallationUpdate(t.Context(), 9, msg, 12))
		require.False(t, r.processInbound(t.Context(), c.ID, settings.values["lease"], replacement.resumeTelegram))
		select {
		case call := <-calls:
			require.Equal(t, c.ID, call.ReplyContext.ConnectionID)
			origin, err := db.Origin(ctx, "execution", call.ExecID)
			require.NoError(t, err)
			require.Equal(t, id, origin.Account)
			require.Equal(t, "71", origin.Sender)
			require.Equal(t, "-900", origin.Conversation)
			require.Equal(t, "12", origin.Parent)
			require.Equal(t, "-900:12", origin.AdmissionTarget)
			require.Empty(t, call.ChatHistory)
			require.NoError(t, env.Executions.Complete(ctx, call.ExecID, models.ExecCompleted, "done", "", 1, 1))
			require.NotNil(t, call.RuntimeTools)
			for _, d := range call.RuntimeTools.Definitions {
				require.NotEqual(t, "switch_project", d.Name)
			}
			task := &models.Task{ProjectID: call.ProjectID, Title: "Topic followup " + id, Category: models.CategoryBacklog, Status: models.StatusPending, AgentID: &call.Agent.ID}
			require.NoError(t, env.Tasks.Create(ctx, task))
			input := json.RawMessage(`{"task_id":"` + task.ID + `","message":"continue"}`)
			result, handled, isErr, err := call.RuntimeTools.Executor(ctx, "send_to_task", input)
			require.NoError(t, err)
			require.True(t, handled)
			require.False(t, isErr, result)
			require.Contains(t, result, "Sent message")
			select {
			case run := <-followups:
				got, err := db.Origin(ctx, "execution", run.ExecID)
				require.NoError(t, err)
				require.Equal(t, origin, got)
				require.Equal(t, c.ID, run.ReplyContext.ConnectionID)
			case <-time.After(2 * time.Second):
				t.Fatal("missing follow-up")
			}
			nativePolicy(t, ctx, db, "default", "telegram", nativeMode("inbound.chat", "off"))
			_, _, isErr, err = call.RuntimeTools.Executor(ctx, "send_to_task", input)
			require.True(t, isErr || err != nil)
			require.Empty(t, followups)
		case <-time.After(2 * time.Second):
			t.Fatal("missing project delivery")
		}
		pending, err := env.ThreadInputs.ListPendingForChat(ctx, "default")
		require.NoError(t, err)
		require.Empty(t, pending)
		private.Text = "allowed private"
		require.True(t, replacement.receiveInstallationUpdate(t.Context(), 10, private, 0))
		require.True(t, r.processInbound(t.Context(), c.ID, settings.values["lease"], replacement.resumeTelegram))
		select {
		case call := <-calls:
			require.Equal(t, c.ID, call.ReplyContext.ConnectionID)
			origin, err := db.Origin(ctx, "execution", call.ExecID)
			require.NoError(t, err)
			require.Equal(t, "71", origin.Conversation)
			require.Empty(t, origin.Parent)
			require.NoError(t, env.Executions.Complete(ctx, call.ExecID, models.ExecCompleted, "done", "", 1, 1))
		case <-time.After(2 * time.Second):
			t.Fatal("missing private delivery")
		}
	}
	require.Empty(t, calls)
}

func TestTelegramInstallationRateLimitAndPartialWrite(t *testing.T) {
	ctx := t.Context()
	var methods []string
	proto := telegramTestPrototype(func(r *http.Request, id, method string) (*http.Response, error) {
		methods = append(methods, method)
		require.Equal(t, "7", r.Form.Get("message_thread_id"))
		if method == "sendRichMessage" {
			return telegramTestResponse(`{"ok":false,"error_code":404}`), nil
		}
		if strings.HasPrefix(r.Form.Get("text"), "y") {
			return botLimitedResponse("", ""), nil
		}
		if len(r.Form.Get("text")) == maxMessageLength {
			return telegramTestResponse(`{"ok":true,"result":{"message_id":9}}`), nil
		}
		return telegramTestResponse(`{"ok":false,"error_code":429,"parameters":{"retry_after":30}}`), nil
	})
	svc, err := proto.NewInstallation(ctx, telegramSettingsForBot("41"))
	require.NoError(t, err)
	a := channel.Action{Origin: channel.Origin{Provider: "telegram", Scope: "telegram", ConnectionID: "bot-41", Account: "41"}, Operation: "send", Kind: "chat", Target: "-900", Thread: "7", Body: "short"}
	require.ErrorIs(t, svc.DeliverInstallation(ctx, a), channel.RetryAfter{Delay: 30 * time.Second})
	a.Body = strings.Repeat("x", maxMessageLength+1)
	err = svc.DeliverInstallation(ctx, a)
	require.Error(t, err)
	var retry channel.RetryAfter
	require.False(t, errors.As(err, &retry))
	require.NotErrorIs(t, err, channel.ErrUnavailable)
	require.Equal(t, []string{"sendRichMessage", "sendMessage", "sendRichMessage", "sendMessage", "sendMessage"}, methods)

	// A 429 on the first chunk is safe to retry, but never replay an accepted chunk.
	methods = nil
	a.Body = strings.Repeat("y", maxMessageLength+1)
	require.ErrorIs(t, svc.DeliverInstallation(ctx, a), channel.RetryAfter{Delay: time.Minute})
	require.Equal(t, []string{"sendRichMessage", "sendMessage"}, methods)
	a.Body = strings.Repeat("x", maxMessageLength) + "y"
	err = svc.DeliverInstallation(ctx, a)
	require.Error(t, err)
	require.False(t, errors.As(err, &retry))
	require.Equal(t, []string{"sendRichMessage", "sendMessage", "sendRichMessage", "sendMessage", "sendMessage"}, methods)

	// A discarded whitespace chunk cannot have reached the chat.
	methods = nil
	a.Body = strings.Repeat(" ", maxMessageLength) + "\nshort"
	require.ErrorIs(t, svc.DeliverInstallation(ctx, a), channel.RetryAfter{Delay: 30 * time.Second})
	require.Equal(t, []string{"sendRichMessage", "sendMessage"}, methods)
}

type telegramMissingModel struct{ persistence.LLMConfigStore }

func (m telegramMissingModel) ListChatSelectionOptions(ctx context.Context) ([]models.LLMConfig, error) {
	if ctx.Value(botProjectKey{}) == "default" {
		return nil, nil
	}
	return m.LLMConfigStore.ListChatSelectionOptions(ctx)
}

func TestTelegramPollMissingModelRecovery(t *testing.T) {
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
	r.ConfigureConnections(db, channel.NewManager(2, db), db.Authorize)
	defer r.manager.Shutdown(ctx)
	r.OpenNative(nil, nil, "")
	other := &models.Project{Name: "Working"}
	require.NoError(t, env.Projects.Create(ctx, other))
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Working", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	worker := channelTestWorker(env)
	proto := NewTelegramPrototype(NewTaskService(env.Tasks, env.Attachments, worker), env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, env.ChatAttachments, nil, worker)
	proto.SetChannelMessageRouter(r)
	proto.SetThreadInputRepo(env.ThreadInputs)
	calls := make(chan ChannelChatRunRequest, 8)
	proto.SetChannelChatRunner(func(_ context.Context, req ChannelChatRunRequest) { calls <- req })
	proto.installationClient = telegramTestPrototype(func(r *http.Request, id, method string) (*http.Response, error) {
		if method == "getUpdates" && r.Form.Get("offset") == "0" {
			return telegramTestResponse(`{"ok":true,"result":[
 {"update_id":9,"message":{"from":{"id":71},"chat":{"type":"supergroup","id":-900},"message_thread_id":12,"text":"original"}},
 {"update_id":10,"message":{"from":{"id":71},"chat":{"type":"private","id":71},"text":"/start","entities":[{"type":"bot_command","offset":0,"length":6}]}},
 {"update_id":11,"message":{"from":{"id":71},"chat":{"type":"private","id":71},"text":"pending revocation"}}
 ]}`), nil
		}
		return telegramTestResponse(`{"ok":false,"error_code":409}`), nil
	}).installationClient
	settings := &botSettings{values: telegramSettingsForBot("41").values}
	c := channel.Connection{ID: "bot-41", Provider: "telegram", Scope: "telegram", Account: "41", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "channel_bots", Revision: 1}
	require.NoError(t, db.Save(ctx, c, 0))
	require.NoError(t, db.Assign(ctx, "default", c.ID, true, false, 0))
	require.NoError(t, db.Assign(ctx, other.ID, c.ID, true, false, 0))
	nativePolicy(t, ctx, db, other.ID, "telegram", nativeMode("inbound.sender", "all"), nativeMode("inbound.chat", "all"), nativeMode("inbound.user", "off"))
	lease := settings.values["lease"]
	require.NoError(t, db.Acquire(ctx, c, lease))
	nativePolicy(t, ctx, db, "default", "telegram", nativeMode("inbound.sender", "all"), nativeMode("inbound.chat", "all"), nativeMode("inbound.user", "all"))
	settings.checkpoint = func(ctx context.Context, v string) error { return db.(botStore).BotCheckpoint(ctx, c, lease, v) }
	proto.llmConfigRepo = telegramMissingModel{env.LLMConfigs}
	svc, err := proto.NewInstallation(ctx, settings)
	require.NoError(t, err)
	require.ErrorIs(t, svc.pollTelegramUpdates(t.Context(), 0), channel.ErrUnavailable)
	offset, _, err := db.Checkpoint(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, "12", offset)
	expectRun := func(project string) {
		t.Helper()
		select {
		case call := <-calls:
			require.Equal(t, project, call.ProjectID)
			require.Equal(t, "original", call.Message)
			o, err := db.Origin(ctx, "execution", call.ExecID)
			require.NoError(t, err)
			require.Equal(t, "-900:12", o.AdmissionTarget)
			require.Equal(t, "71", o.Sender)
			require.Equal(t, c.ID, o.ConnectionID)
			require.NoError(t, env.Executions.Complete(ctx, call.ExecID, models.ExecCompleted, "done", "", 1, 1))
		case <-time.After(2 * time.Second):
			t.Fatal("expected project delivery", project)
		}
	}
	require.Empty(t, calls)
	now := time.Now()
	r.inboundNow = func() time.Time { return now }
	// Two project deliveries, a command notice, and a private message.
	for range 4 {
		require.True(t, r.processInbound(t.Context(), c.ID, lease, svc.resumeTelegram))
	}
	expectRun(other.ID)
	pending, err := r.InboundMessages(ctx, "default")
	require.NoError(t, err)
	require.Len(t, pending, 2)
	var due int64
	for _, item := range pending {
		require.Equal(t, "pending", item.Status)
		require.Equal(t, "model selection failed", item.Reason)
		require.Equal(t, 1, item.Attempts)
		require.Greater(t, item.Due, item.Updated)
		if item.Due > due {
			due = item.Due
		}
	}
	now = time.Unix(due, 0)

	// Replace the listener after restoring model availability. A revoked DM
	// must be retired while the original group message resumes exactly once.
	nativePolicy(t, ctx, db, "default", "telegram", nativeMode("inbound.user", "off"))
	require.NoError(t, db.Release(ctx, c.ID, lease))
	lease = "replacement"
	require.NoError(t, db.Acquire(ctx, c, lease))
	settings = &botSettings{values: map[string]string{"connection_id": c.ID, "lease": lease, TelegramSettingBotToken: "41:fixture", telegramOffsetKey: offset}}
	proto.llmConfigRepo = env.LLMConfigs
	proto.installationClient = telegramTestPrototype(func(r *http.Request, id, method string) (*http.Response, error) {
		if method == "getUpdates" && r.Form.Get("offset") == offset {
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return nil, errors.New("unexpected provider request")
	}).installationClient
	replacement, err := proto.NewInstallation(ctx, settings)
	require.NoError(t, err)
	require.False(t, r.processInbound(t.Context(), c.ID, "lease-41", svc.resumeTelegram))
	require.Empty(t, calls)
	require.NoError(t, replacement.StartInstallationContext(t.Context()))
	defer replacement.StopInstallation()
	expectRun("default")
	require.Eventually(t, func() bool {
		pending, err := r.InboundMessages(ctx, "default")
		return err == nil && len(pending) == 1 && pending[0].Status == "failed" && !pending[0].Retryable
	}, 2*time.Second, 10*time.Millisecond)
	replacement.StopInstallation()
	nativePolicy(t, ctx, db, "default", "telegram", nativeMode("inbound.user", "all"))
	require.False(t, r.processInbound(t.Context(), c.ID, lease, replacement.resumeTelegram))
	pending, err = r.InboundMessages(ctx, "default")
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, "failed", pending[0].Status)
	require.False(t, pending[0].Retryable)
	require.Error(t, r.ChangeInbound(ctx, "default", pending[0].ID, pending[0].Version, "retry"))
	require.NoError(t, r.ChangeInbound(ctx, "default", pending[0].ID, pending[0].Version, "dismiss"))
	pending, err = r.InboundMessages(ctx, "default")
	require.NoError(t, err)
	require.Empty(t, pending)
	for _, pid := range []string{"default", other.ID} {
		inputs, err := env.ThreadInputs.ListPendingForChat(ctx, pid)
		require.NoError(t, err)
		require.Empty(t, inputs)
	}
	require.Empty(t, calls)
}

func telegramAttachmentFixture(t *testing.T, client tgbotapi.HTTPClient) (*TelegramService, *botSettings, context.Context, <-chan ChannelChatRunRequest) {
	t.Helper()
	oldDir := telegramUploadsDir
	telegramUploadsDir = t.TempDir()
	t.Cleanup(func() { telegramUploadsDir = oldDir })
	env := teststores.New(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
	r.ConfigureConnections(db, channel.NewManager(2, db), db.Authorize)
	t.Cleanup(func() { r.manager.Shutdown(ctx) })
	r.OpenNative(nil, nil, "")
	worker := channelTestWorker(env)
	proto := NewTelegramPrototype(NewTaskService(env.Tasks, env.Attachments, worker), env.Projects, env.LLMConfigs, env.Tasks, env.Executions, env.Schedules, env.ChatAttachments, nil, worker)
	proto.SetChannelMessageRouter(r)
	proto.SetThreadInputRepo(env.ThreadInputs)
	calls := make(chan ChannelChatRunRequest, 2)
	proto.SetChannelChatRunner(func(_ context.Context, req ChannelChatRunRequest) { calls <- req })
	proto.installationClient = client
	settings := &botSettings{values: telegramSettingsForBot("41").values}
	c := channel.Connection{ID: "bot-41", Provider: "telegram", Scope: "telegram", Account: "41", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "channel_bots", Revision: 1}
	require.NoError(t, db.Save(ctx, c, 0))
	require.NoError(t, db.Assign(ctx, "default", c.ID, true, false, 0))
	lease := settings.values["lease"]
	require.NoError(t, db.Acquire(ctx, c, lease))
	nativePolicy(t, ctx, db, "default", "telegram", nativeMode("inbound.sender", "all"), nativeMode("inbound.user", "all"))
	svc, err := proto.NewInstallation(ctx, settings)
	require.NoError(t, err)
	settings.checkpoint = func(ctx context.Context, v string) error { return db.(botStore).BotCheckpoint(ctx, c, lease, v) }
	return svc, settings, ctx, calls
}

func TestTelegramOversizedAttachmentReleasesChat(t *testing.T) {
	client := telegramTestPrototype(func(req *http.Request, id, method string) (*http.Response, error) {
		if method == "getFile" {
			switch req.Form.Get("file_id") {
			case "metadata":
				return telegramTestResponse(fmt.Sprintf(`{"ok":true,"result":{"file_size":%d}}`, telegramMaxFileSize+1)), nil
			case "rejected":
				return telegramTestResponse(`{"ok":false,"error_code":400,"description":"Bad Request: file is too big"}`), nil
			case "stream":
				return telegramTestResponse(`{"ok":true,"result":{"file_path":"docs/large"}}`), nil
			}
		}
		if req.URL.Path == "/file/bot41:fixture/docs/large" {
			return telegramTestResponse(strings.Repeat("x", telegramMaxFileSize+1)), nil
		}
		t.Errorf("unexpected request %s", method)
		return telegramTestResponse(`{"ok":false,"error_code":409}`), nil
	}).installationClient
	svc, settings, ctx, calls := telegramAttachmentFixture(t, client)
	r := svc.channelMessageRouter
	msg := &tgbotapi.Message{From: &tgbotapi.User{ID: 71}, Chat: &tgbotapi.Chat{Type: "private", ID: 71}}
	for i, id := range []string{"declared", "metadata", "rejected", "stream"} {
		msg.Document = &tgbotapi.Document{FileID: id, FileName: "large.txt"}
		if id == "declared" {
			msg.Document.FileSize = telegramMaxFileSize + 1
		}
		require.True(t, svc.receiveInstallationUpdate(ctx, i+1, msg, 0))
	}
	msg.Document = nil
	msg.Text = "next message"
	require.True(t, svc.receiveInstallationUpdate(ctx, 5, msg, 0))
	now := time.Now().Add(time.Minute)
	r.inboundNow = func() time.Time { return now }
	process := func() bool {
		return r.processInbound(t.Context(), settings.values["connection_id"], settings.values["lease"], svc.resumeTelegram)
	}
	for i := 0; i < 4; i++ {
		require.True(t, process())
		rows, err := r.InboundMessages(ctx, "default")
		require.NoError(t, err)
		require.Len(t, rows, 5)
		require.Equal(t, "failed", rows[i].Status)
		require.False(t, rows[i].Retryable)
		require.Equal(t, "attachment too large", rows[i].Reason)
	}
	require.True(t, process())
	select {
	case call := <-calls:
		require.Equal(t, "next message", call.Message)
	case <-time.After(2 * time.Second):
		t.Fatal("next message blocked")
	}
}

func TestTelegramAttachmentRetryAfterCheckpointFailure(t *testing.T) {
	available := false
	client := telegramTestPrototype(func(r *http.Request, id, method string) (*http.Response, error) {
		if method == "getUpdates" && r.Form.Get("offset") == "0" {
			return telegramTestResponse(`{"ok":true,"result":[{"update_id":1,"message":{"from":{"id":71},"chat":{"type":"private","id":71},"caption":"review","document":{"file_id":"stored-id","file_name":"note.txt","mime_type":"text/plain","file_size":7}}}]}`), nil
		}
		if available && method == "getFile" && r.Form.Get("file_id") == "stored-id" {
			return telegramTestResponse(`{"ok":true,"result":{"file_path":"docs/note.txt"}}`), nil
		}
		if available && r.URL.Path == "/file/bot41:fixture/docs/note.txt" {
			return telegramTestResponse("fixture"), nil
		}
		return telegramTestResponse(`{"ok":false,"error_code":409}`), nil
	}).installationClient
	svc, settings, ctx, calls := telegramAttachmentFixture(t, client)
	r := svc.channelMessageRouter
	db := r.connections
	connection, lease := settings.values["connection_id"], settings.values["lease"]
	checkpoint := settings.checkpoint
	settings.checkpoint = func(context.Context, string) error { return channel.ErrConflict }
	require.ErrorIs(t, svc.pollTelegramUpdates(t.Context(), 0), channel.ErrConflict)
	pending, err := r.InboundMessages(ctx, "default")
	require.NoError(t, err)
	require.Len(t, pending, 1, "intake survives checkpoint failure")
	require.Equal(t, 0, pending[0].Attempts)
	settings.checkpoint = checkpoint
	require.ErrorIs(t, svc.pollTelegramUpdates(t.Context(), 0), channel.ErrUnavailable)
	offset, _, err := db.Checkpoint(ctx, connection)
	require.NoError(t, err)
	require.Equal(t, "2", offset)
	require.True(t, r.processInbound(t.Context(), connection, lease, svc.resumeTelegram))
	pending, err = r.InboundMessages(ctx, "default")
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, "attachment download failed", pending[0].Reason)
	require.Empty(t, calls)
	available = true
	require.NoError(t, r.ChangeInbound(ctx, "default", pending[0].ID, pending[0].Version, "retry"))
	require.True(t, r.processInbound(t.Context(), connection, lease, svc.resumeTelegram))
	select {
	case call := <-calls:
		require.Contains(t, call.AttachmentContext, "note.txt")
		content, err := os.ReadFile(filepath.Join(telegramUploadsDir, "chat", call.ExecID, "note.txt"))
		require.NoError(t, err)
		require.Equal(t, "fixture", string(content))
		require.Contains(t, call.Message, "review")
	case <-time.After(2 * time.Second):
		t.Fatal("no recovered attachment")
	}
	pending, err = r.InboundMessages(ctx, "default")
	require.NoError(t, err)
	require.Empty(t, pending)
}

func TestTelegramInboundPayloadAndRoute(t *testing.T) {
	ctx := t.Context()
	svc, err := telegramTestPrototype(nil).NewInstallation(ctx, telegramSettingsForBot("41"))
	require.NoError(t, err)
	m := &tgbotapi.Message{
		MessageID: 19, From: &tgbotapi.User{ID: 71, UserName: "same", FirstName: "private name"},
		Chat:           &tgbotapi.Chat{ID: -900, Type: "supergroup", Title: "private title"},
		ReplyToMessage: &tgbotapi.Message{Text: "unrelated history"},
		Document:       &tgbotapi.Document{FileID: "stored-id", FileName: "note.txt"}, Caption: "review",
	}
	payload, err := telegramPayload(m, 12)
	require.NoError(t, err)
	for _, excluded := range []string{"41:fixture", "private name", "private title", "unrelated history"} {
		require.NotContains(t, string(payload), excluded)
	}
	var input telegramRetryPayload
	require.NoError(t, json.Unmarshal(payload, &input))
	require.Equal(t, "stored-id", input.Message.Document.FileID)
	require.Equal(t, "review", input.Message.Caption)
	route, ok := svc.telegramRoute(&input.Message, input.Topic)
	require.True(t, ok)
	require.Equal(t, "12", route.thread)
	require.Equal(t, "-900:12", route.target)
	e := channel.Event{ID: "9", Kind: "message", Lease: "lease-41", TargetKind: "chat", Route: "-900:12",
		Origin: channel.Origin{ConnectionID: "bot-41", Provider: "telegram", Scope: "telegram", Account: "41", Project: "default", Principal: "actor", Sender: "71", Conversation: "-900", Parent: "12", TargetKind: "chat", AdmissionTarget: "-900:12"}}
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: "actor"})
	ctx = context.WithValue(ctx, botProjectKey{}, "default")
	for _, mutate := range []func(*channel.Event){
		func(e *channel.Event) { e.Origin.Account = "42" },
		func(e *channel.Event) { e.Origin.Sender = "72" },
		func(e *channel.Event) { e.Origin.Principal = "other" },
		func(e *channel.Event) { e.Origin.Conversation = "-901" },
		func(e *channel.Event) { e.Origin.Parent = "13" },
		func(e *channel.Event) { e.Origin.AdmissionTarget = "-900:13" },
		func(e *channel.Event) { e.Route = "-900:13" },
	} {
		changed := e
		mutate(&changed)
		failures := make(chan inboundFailure, 1)
		attempt := context.WithValue(ctx, inboundFailureKey{}, failures)
		require.False(t, svc.resumeTelegram(context.WithValue(attempt, botDeliveryKey{}, changed), changed, payload))
		require.Len(t, failures, 1)
		require.True(t, (<-failures).permanent)
	}
	m.Text, m.Entities = "/start", []tgbotapi.MessageEntity{{Type: "bot_command", Length: 100}}
	_, ok = svc.telegramRoute(m, 12)
	require.False(t, ok)
}
