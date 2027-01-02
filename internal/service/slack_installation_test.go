package service

import (
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
	"github.com/stretchr/testify/require"
)

// Only the in-process fake receives requests. Both workspaces deliberately
// return the same team name, bot/user IDs, channel, file URL and thread.
type slackInstallationFixture struct {
	posts           chan string
	socket          string
	checkScopes     bool
	authTestError   string
	limitedPath     string
	fileLookupError string
}

func (f *slackInstallationFixture) RoundTrip(req *http.Request) (*http.Response, error) {
	token := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
	if token == "" {
		token = req.FormValue("token")
	}
	team := map[string]string{"a": "T1", "b": "T2", "rotated": "T1"}[token]
	body := `{"ok":false,"error":"invalid_auth"}`
	header := http.Header{"Content-Type": {"application/json"}}
	if req.URL.Path == f.limitedPath {
		header.Set("Retry-After", "300")
		return &http.Response{StatusCode: http.StatusTooManyRequests, Header: header, Body: http.NoBody, Request: req}, nil
	}
	switch req.URL.Path {
	case "/api/oauth.v2.access":
		body = `{"ok":true,"app_id":"A1","access_token":"rotated","bot_user_id":"U9","team":{"id":"T1","name":"Same"}}`
		if f.checkScopes && req.FormValue("code") == "partial" {
			body = `{"ok":true,"app_id":"A1","access_token":"a","bot_user_id":"U9","team":{"id":"T1","name":"Same"}}`
		}
	case "/api/bots.info":
		body = `{"ok":true,"bot":{"id":"B9","user_id":"U9","app_id":"A1"}}`
	case "/api/apps.connections.open":
		if token == "xapp-1-A1-fixture" {
			body = fmt.Sprintf(`{"ok":true,"url":%q}`, f.socket)
		}
	case "/api/auth.test":
		if f.authTestError != "" {
			body = fmt.Sprintf(`{"ok":false,"error":%q}`, f.authTestError)
			break
		}
		if f.checkScopes {
			scopes := "chat:write,channels:history,channels:read"
			if token == "rotated" {
				scopes += ", users:read,groups:read,im:read,mpim:read"
			}
			header.Set("X-OAuth-Scopes", scopes)
		}
		if team != "" {
			body = fmt.Sprintf(`{"ok":true,"team":"Same","team_id":%q,"user":"helper","user_id":"U9","bot_id":"B9"}`, team)
		}
	case "/api/users.info":
		body = `{"ok":true,"user":{"name":"Sam","id":"U1","team_id":"T1"}}`
		if f.checkScopes && token != "rotated" {
			body = `{"ok":false,"error":"missing_scope"}`
		}
	case "/api/conversations.info":
		body = `{"ok":true,"channel":{"id":"C1","name":"engineering","context_team_id":"T1","is_member":true}}`
		if req.FormValue("channel") == "D2" {
			body = `{"ok":true,"channel":{"id":"D2","is_im":true,"user":"U1","context_team_id":"T1"}}`
		}
		if req.FormValue("channel") == "C2" {
			body = `{"ok":false,"error":"missing_scope"}`
		}
		if req.FormValue("channel") == "C4" {
			body = `{"ok":false,"error":"ratelimited"}`
		}
	case "/api/conversations.open":
		body = `{"ok":true,"channel":{"id":"D1","is_im":true,"user":"U1"}}`
	case "/api/chat.postMessage":
		f.posts <- strings.Join([]string{token, req.FormValue("channel"), req.FormValue("thread_ts"), req.FormValue("text")}, "/")
		if req.FormValue("text") == "unknown" {
			return nil, io.ErrUnexpectedEOF
		}
		body = `{"ok":true,"channel":"C1","ts":"23.01"}`
		if text := req.FormValue("text"); text == "not_in_channel" || text == "internal_error" || strings.HasPrefix(text, "restricted_action_") {
			body = fmt.Sprintf(`{"ok":false,"error":%q}`, text)
		}
	case "/api/files.info":
		if f.fileLookupError != "" {
			body = fmt.Sprintf(`{"ok":false,"error":%q}`, f.fileLookupError)
		} else if team == "T1" && req.FormValue("file") == "F1" {
			body = `{"ok":true,"file":{"id":"F1","name":"note.txt","mimetype":"text/plain","url_private_download":"https://files.slack.com/attachment"}}`
		}
	case "/attachment":
		body = "workspace " + team
	default:
		return nil, fmt.Errorf("unrecognized fake Slack API method")
	}
	return &http.Response{StatusCode: 200, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}
func newSlackInstallationFixture(t *testing.T, p *SlackService) *slackInstallationFixture {
	t.Helper()
	f := &slackInstallationFixture{posts: make(chan string, 10), socket: "wss://fixture.invalid"}
	p.httpClient = &http.Client{Transport: f}
	return f
}
func stagedSlack(t *testing.T, p *SlackService, id, token string, listen bool) *SlackService {
	t.Helper()
	v := map[string]string{"connection_id": id, "lease": "lease-" + id, SlackSettingBotToken: token}
	if listen {
		v[SlackSettingAppToken] = "xapp-1-A1-fixture"
	}
	s, err := p.NewInstallation(t.Context(), &botSettings{values: v})
	require.NoError(t, err)
	t.Cleanup(s.StopInstallation)
	return s
}
func verifySlackFixture(t *testing.T, s *SlackService, team string) {
	t.Helper()
	var profile channel.IdentityProfile
	scope, bot, err := s.VerifyInstallation(channel.WithIdentityProfile(t.Context(), &profile))
	require.Equal(t, "helper", profile.Username)
	require.NoError(t, err)
	require.Equal(t, team, scope)
	require.Equal(t, "U9", bot)
	require.False(t, s.IsRunning())
}

func TestSlackInstallationVerificationErrors(t *testing.T) {
	for _, tc := range []struct {
		code string
		want error
	}{
		{"internal_error", channel.ErrUnavailable},
		{"service_unavailable", channel.ErrUnavailable},
		{"ratelimited", channel.RetryAfter{Delay: time.Minute}},
		{"unknown_error", channel.ErrUnavailable},
		{"missing_scope", channel.ErrUnavailable},
		{"invalid_auth", channel.ErrAuthentication},
		{"token_revoked", channel.ErrAuthentication},
		{"token_expired", channel.ErrAuthentication},
		{"not_authed", channel.ErrAuthentication},
		{"account_inactive", channel.ErrAuthentication},
	} {
		t.Run(tc.code, func(t *testing.T) {
			p := &SlackService{}
			newSlackInstallationFixture(t, p).authTestError = tc.code
			bot := stagedSlack(t, p, "one", "a", false)
			_, _, err := bot.VerifyInstallation(t.Context())
			require.ErrorIs(t, err, tc.want)
		})
	}
	require.ErrorIs(t, slackVerifyError(t.Context(), &slack.RateLimitedError{RetryAfter: time.Minute}), channel.RetryAfter{Delay: time.Minute})
}

func TestSlackInstallationDeliveryRateLimits(t *testing.T) {
	for _, tc := range []struct {
		name, kind, target, endpoint, destination string
	}{
		{"channel", "channel", "C1", "conversations.info", "C1"},
		{"existing DM", "user", "D2", "conversations.info", "D2"},
		{"existing DM recipient", "user", "D2", "users.info", "D2"},
		{"user", "user", "U1", "users.info", "D1"},
		{"open DM", "user", "U1", "conversations.open", "D1"},
		{"post", "channel", "C1", "chat.postMessage", "C1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			p := &SlackService{}
			fixture := newSlackInstallationFixture(t, p)
			bot := stagedSlack(t, p, "one", "a", false)
			verifySlackFixture(t, bot, "T1")
			c := channel.Connection{ID: "one", Provider: "slack", Account: "U9", Scope: "T1", Enabled: true, CredentialRef: "fixture", Revision: 1}
			manager := channel.NewManager(1, nil)
			defer manager.Shutdown(ctx)
			manager.Register("slack", func(context.Context, channel.Connection) (channel.Runtime, error) {
				return &botRuntime{botInstallation: bot, c: c, settings: bot.settingsRepo.(*botSettings)}, nil
			})
			require.NoError(t, manager.Reload([]channel.Connection{c}))
			require.Eventually(t, func() bool { return manager.Status(c.ID, 0).State == "ready" }, time.Second, 5*time.Millisecond)
			o := channel.Origin{Provider: c.Provider, ConnectionID: c.ID, Scope: c.Scope, Account: c.Account, Revision: c.Revision}
			a := channel.Action{Origin: o, Operation: "send", Kind: tc.kind, Target: tc.target, Body: "hello"}
			allow := func(context.Context, channel.Action) error { return nil }
			fixture.limitedPath = "/api/" + tc.endpoint
			result := manager.Send(ctx, a, allow)
			require.Equal(t, channel.Result{SafeToRetry: true, RetryAfter: 5 * time.Minute}, result)
			now := time.Now().Truncate(time.Second)
			require.Equal(t, now.Add(5*time.Minute), deliveryRetryDue(now, result))
			require.True(t, manager.Status(c.ID, 0).RateLimited)
			require.Empty(t, fixture.posts)

			fixture.limitedPath = ""
			require.True(t, manager.Send(ctx, a, allow).OK)
			require.Len(t, fixture.posts, 1)
			require.Equal(t, "a/"+tc.destination+"//hello", <-fixture.posts)
		})
	}
}

func TestSlackInstallationIsolationAndDelivery(t *testing.T) {
	ctx := t.Context()
	p := &SlackService{}
	f := newSlackInstallationFixture(t, p)
	a, b := stagedSlack(t, p, "one", "a", false), stagedSlack(t, p, "two", "b", false)
	verifySlackFixture(t, a, "T1")
	verifySlackFixture(t, b, "T2")
	for _, s := range []*SlackService{a, b} {
		require.NoError(t, s.StartInstallation())
		require.True(t, s.IsRunning())
		require.Equal(t, "Same", s.getSetting(ctx, SlackSettingTeamName))
		files, err := s.downloadSlackFiles(ctx, []slackIncomingFile{{Name: "file.txt", Mimetype: "text/plain", URLPrivateDownload: slackTestURL("attachment")}})
		require.NoError(t, err)
		require.Len(t, files, 1)
		contents, err := os.ReadFile(files[0].FilePath)
		cleanupSlackAttachmentSourceDirs(files)
		require.NoError(t, err)
		require.Equal(t, "workspace "+s.installation.team, string(contents))
	}
	for field, id := range map[string]string{"inbound.sender": "U1", "inbound.user": "U1", "inbound.channel": "C1", "outbound.channel": "C1", "outbound.user": "U1"} {
		var profile channel.IdentityProfile
		require.NoError(t, a.ValidateMember(channel.WithIdentityProfile(ctx, &profile), field, id))
		if id == "C1" {
			require.Equal(t, "engineering", profile.DisplayName)
		}
		require.Error(t, b.ValidateMember(ctx, field, id))
		require.Error(t, a.ValidateMember(ctx, field, "Sam"))
	}
	o := channel.Origin{Provider: "slack", ConnectionID: "one", Scope: "T1", Account: "U9", Sender: "U1", TargetKind: "channel", Conversation: "C1", Parent: "11.02", Project: "default"}
	reply := channel.Action{Origin: o, Operation: "reply", Kind: "channel", Target: "C1", Thread: "11.02", Body: "first"}
	require.ErrorIs(t, b.DeliverInstallation(ctx, reply), channel.ErrUnavailable)
	wrong := reply
	wrong.Thread = "11.03"
	require.Error(t, a.DeliverInstallation(ctx, wrong))
	require.Empty(t, f.posts)
	require.NoError(t, a.DeliverInstallation(ctx, reply))
	require.Equal(t, "a/C1/11.02/first", <-f.posts)
	require.Error(t, a.ValidateMember(ctx, "outbound.channel", "C2"))
	existing := reply
	existing.Operation, existing.Target = "send", "C2"
	require.NoError(t, a.DeliverInstallation(ctx, existing))
	require.Equal(t, "a/C2/11.02/first", <-f.posts)
	existing.Target = "C3"
	require.ErrorIs(t, a.DeliverInstallation(ctx, existing), channel.ErrUnavailable)
	// Slack can also report throttling in a JSON response without a Retry-After header.
	existing.Target = "C4"
	require.ErrorIs(t, a.ValidateMember(ctx, "outbound.channel", existing.Target), channel.ErrUnavailable)
	require.ErrorIs(t, a.DeliverInstallation(ctx, existing), channel.RetryAfter{Delay: time.Minute})
	require.Empty(t, f.posts)
	direct := reply
	direct.Origin.ConnectionID, direct.Origin.Scope = "two", "T2"
	direct.Kind, direct.Origin.TargetKind, direct.Target, direct.Origin.Conversation = "user", "user", "D1", "D1"
	require.NoError(t, b.DeliverInstallation(ctx, direct))
	require.Equal(t, "b/D1/11.02/first", <-f.posts)
	failed := stagedSlack(t, p, "one", "b", false)
	require.NoError(t, failed.setSetting(ctx, SlackSettingTeamID, "T1"))
	_, _, err := failed.VerifyInstallation(ctx)
	require.ErrorIs(t, err, channel.ErrAuthentication)
	require.True(t, a.IsRunning())
	manual := stagedSlack(t, p, "one", "a", false)
	require.NoError(t, manual.setSetting(ctx, SlackSettingBotTokenSource, SlackBotTokenSourceManual))
	_, _, err = manual.VerifyInstallation(ctx)
	require.ErrorIs(t, err, channel.ErrAuthentication)
	require.NoError(t, manual.setSetting(ctx, SlackSettingBotTokenOverride, "rotated"))
	verifySlackFixture(t, manual, "T1")
	a.StopInstallation()
	require.False(t, a.IsRunning())
	require.Error(t, a.DeliverInstallation(ctx, reply))
	require.True(t, b.IsRunning())
	require.NoError(t, manual.StartInstallation())
	require.NoError(t, manual.DeliverInstallation(ctx, reply))
	require.Equal(t, "rotated/C1/11.02/first", <-f.posts)
	require.NoError(t, manual.setSetting(ctx, SlackSettingSendResponses, "false"))
	require.Error(t, manual.DeliverInstallation(ctx, reply))
	require.True(t, b.IsSendResponsesEnabled(ctx))
	dm := reply
	dm.Operation, dm.Kind, dm.Target, dm.Thread = "send", "user", "U1", ""
	require.NoError(t, manual.DeliverInstallation(ctx, dm))
	require.Equal(t, "rotated/D1//first", <-f.posts)
	dm.Body = "unknown"
	err = manual.DeliverInstallation(ctx, dm)
	require.Error(t, err)
	require.NotErrorIs(t, err, channel.ErrUnavailable)
	require.Len(t, f.posts, 1)
	runtime := &botRuntime{botInstallation: manual}
	for _, code := range []string{"not_in_channel", "internal_error", "unknown"} {
		dm.Body = code
		result := runtime.Send(ctx, dm)
		require.False(t, result.OK || result.Blocked || result.CanRetryDelivery())
		if code == "not_in_channel" {
			require.Equal(t, "Message rejected by Slack.", result.RejectionMessage())
		} else {
			require.Empty(t, result.RejectionMessage())
		}
	}
	for _, code := range []string{"restricted_action_thread_locked", "restricted_action_non_threadable_channel", "restricted_action_thread_only_channel"} {
		post := reply
		post.Operation, post.Body = "send", code
		if code == "restricted_action_thread_only_channel" {
			post.Thread = ""
		}
		result := runtime.Send(ctx, post)
		require.False(t, result.OK || result.Blocked || result.CanRetryDelivery())
		require.Equal(t, "Message rejected by Slack.", result.RejectionMessage(), code)
	}
	tools := manual.InstallationTools(o, "task")
	require.NotNil(t, tools)
	for _, d := range tools.Definitions {
		require.NotEqual(t, "switch_project", d.Name)
	}
}
func TestSlackInstallationOAuthStaging(t *testing.T) {
	ctx := t.Context()
	p := &SlackService{}
	fake := newSlackInstallationFixture(t, p)
	fake.checkScopes = true
	draft := stagedSlack(t, p, "one", "old", true)
	require.NoError(t, draft.settingsRepo.SetMany(ctx, map[string]string{SlackSettingClientID: "id", SlackSettingClientSecret: "secret", SlackSettingTeamID: "T2", SlackSettingSendResponses: "false"}))
	url, err := draft.ConnectURL(ctx, "https://local.invalid/callback")
	require.NoError(t, err)
	state := draft.getSetting(ctx, SlackSettingOAuthState)
	require.NotEmpty(t, state)
	require.Contains(t, url, state)
	fake.limitedPath = "/api/oauth.v2.access"
	require.ErrorIs(t, draft.HandleOAuthCallback(ctx, "code", state, "https://local.invalid/callback"), channel.RetryAfter{Delay: 5 * time.Minute})
	require.Equal(t, "old", draft.resolveBotToken(ctx))
	fake.limitedPath = ""
	require.ErrorIs(t, draft.HandleOAuthCallback(ctx, "code", state, "https://local.invalid/callback"), channel.ErrAuthentication)
	require.Equal(t, "old", draft.resolveBotToken(ctx))
	require.NoError(t, draft.setSetting(ctx, SlackSettingTeamID, "T1"))
	require.NoError(t, draft.HandleOAuthCallback(ctx, "code", state, "https://local.invalid/callback"))
	require.False(t, draft.IsRunning())
	require.False(t, draft.IsSendResponsesEnabled(ctx))
	require.Empty(t, draft.getSetting(ctx, SlackSettingOAuthState))
	require.Error(t, draft.HandleOAuthCallback(ctx, "code", state, "https://local.invalid/callback"))
	verifySlackFixture(t, draft, "T1")
}

func newSlackQueueFixture(t *testing.T) (*SlackService, *slackInstallationFixture, *teststores.Env, context.Context, string, <-chan ChannelChatRunRequest) {
	t.Helper()
	p, env, _, _, _, _, project := newSlackSocketIngressTestService(t)
	f := newSlackInstallationFixture(t, p)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	p.SetUploadsDir(t.TempDir())
	p.SetChatAttachmentRepo(env.ChatAttachments)
	router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
	router.ConfigureConnections(db, nil, db.Authorize)
	p.SetChannelMessageRouter(router)
	calls := make(chan ChannelChatRunRequest, 4)
	p.SetChannelChatRunner(func(_ context.Context, req ChannelChatRunRequest) { calls <- req })
	for id, team := range map[string]string{"one": "T1", "two": "T2"} {
		c := channel.Connection{ID: id, Provider: "slack", Scope: team, Account: "U9", DisplayName: "Same", Enabled: true, OwnerKind: "organization", OwnerID: models.DefaultOrgID, CredentialRef: "fixture"}
		require.NoError(t, db.Save(ctx, c, 0))
		require.NoError(t, db.Assign(ctx, project, id, true, false, 0))
		o, err := db.Resolve(ctx, project, "slack", id)
		require.NoError(t, err)
		c.Revision = o.Revision
		require.NoError(t, db.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: "U1", RunAs: models.BootstrapUserID}, false))
		require.NoError(t, db.Acquire(ctx, c, "lease-"+id))
	}
	nativePolicy(t, ctx, db, project, "slack", nativeMode("inbound.sender", "list"), nativeList("", "inbound.sender", "U1"), nativeMode("inbound.channel", "all"), nativeMode("inbound.user", "all"))
	return p, f, env, ctx, project, calls
}

func TestSlackInstallationSocketAndEventIsolation(t *testing.T) {
	p, f, env, ctx, project, calls := newSlackQueueFixture(t)
	db := env.ChannelConnections
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	a, b := stagedSlack(t, p, "one", "a", true), stagedSlack(t, p, "two", "b", true)
	verifySlackFixture(t, a, "T1")
	verifySlackFixture(t, b, "T2")
	duplicate := stagedSlack(t, p, "other", "a", true)
	verifySlackFixture(t, duplicate, "T1")
	// Only the socket handshake and cancellation use a local WebSocket server.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	f.socket = "ws" + strings.TrimPrefix(server.URL, "http")
	require.NoError(t, a.StartInstallation())
	require.NoError(t, b.StartInstallation())
	require.ErrorIs(t, duplicate.StartInstallation(), channel.ErrConflict)
	require.True(t, a.IsRunning())
	require.True(t, b.IsRunning())
	ack := map[string]int{}
	for _, s := range []*SlackService{a, b} {
		s.ackSocketRequestFn = func(_ *socketmode.Client, r socketmode.Request) { ack[r.EnvelopeID]++ }
	}
	send := func(team, bot string, inner any) {
		evt := socketmode.Event{Type: socketmode.EventTypeEventsAPI, Request: &socketmode.Request{EnvelopeID: team}, Data: slackevents.EventsAPIEvent{TeamID: team, APIAppID: "A1", Type: slackevents.CallbackEvent, Data: &slackevents.EventsAPICallbackEvent{Authorizations: []slack.EventAuthorization{{IsBot: true, UserID: bot, TeamID: team}}}, InnerEvent: slackevents.EventsAPIInnerEvent{Data: inner}}}
		a.routeInstallationSocket(ctx, nil, evt)
	}
	mention := slackevents.AppMentionEvent{User: "U1", Channel: "C1", Text: "<@U9> hello", TimeStamp: "10.01", ThreadTimeStamp: "9.01"}
	send("T1", "U8", mention)
	send("T1", "U9", slackevents.MessageEvent{ChannelType: "channel", Channel: "C1", Text: "<@U8> wrong", User: "U1", TimeStamp: "10.02"})
	require.Empty(t, calls)
	send("T1", "U9", mention)
	send("T1", "U9", slackevents.MessageEvent{ChannelType: "channel", Channel: "C1", Text: mention.Text, User: "U1", TimeStamp: mention.TimeStamp, ThreadTimeStamp: mention.ThreadTimeStamp})
	select {
	case req := <-calls:
		require.Equal(t, "one", req.ReplyContext.ConnectionID)
		require.Equal(t, "9.01", req.ReplyContext.SlackThreadTS)
	case <-time.After(5 * time.Second):
		t.Fatal("missing first delivery", ack)
	}
	dm := slackevents.MessageEvent{ChannelType: "im", Channel: "D1", Text: "hello", User: "U1", TimeStamp: "10.01"}
	send("T2", "U9", dm)
	send("T2", "U9", dm)
	require.Eventually(t, func() bool {
		pending, err := env.ThreadInputs.ListPendingForChat(ctx, project)
		return err == nil && len(pending) == 1
	}, 5*time.Second, 10*time.Millisecond)
	pending, err := env.ThreadInputs.ListPendingForChat(ctx, project)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, "two", pending[0].ConnectionID)
	require.Equal(t, "D1", pending[0].SlackChannelID)
	require.Equal(t, "10.01", pending[0].SlackThreadTS)
	require.Equal(t, map[string]int{"T1": 4, "T2": 2}, ack)
	b.StopInstallation()
	require.True(t, a.IsRunning())
	require.False(t, b.IsRunning())
	send("T2", "U9", dm)
	require.Equal(t, 2, ack["T2"])
	run, cancel := context.WithCancel(ctx)
	defer cancel()
	require.NoError(t, b.StartInstallationContext(run))
	send("T2", "U9", dm)
	require.Equal(t, 3, ack["T2"])
	pending, err = env.ThreadInputs.ListPendingForChat(ctx, project)
	require.NoError(t, err)
	require.Len(t, pending, 1)

	nativePolicy(t, ctx, db, project, "slack", nativeMode("inbound.user", "off"))
	dm.TimeStamp = "12.01"
	send("T2", "U9", dm)
	nativePolicy(t, ctx, db, project, "slack", nativeMode("inbound.user", "all"))
	send("T2", "U9", dm)
	require.Equal(t, 5, ack["T2"])
	pending, err = env.ThreadInputs.ListPendingForChat(ctx, project)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	cancel()
	require.Eventually(t, func() bool { return !b.IsRunning() }, time.Second, time.Millisecond)
	require.True(t, a.IsRunning())
}

func TestSlackInstallationPermissionConsent(t *testing.T) {
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	env := teststores.New(t)
	db := env.ChannelConnections
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	manager := channel.NewManager(2, db)
	defer manager.Shutdown(ctx)
	r.ConfigureConnections(db, manager, db.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
	r.OpenNative(&EmailService{}, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	p := &SlackService{}
	fake := newSlackInstallationFixture(t, p)
	fake.checkScopes = true
	r.OpenBots(p, nil, nil)
	const project = "default"
	op := NativeChange{Provider: "slack", Operation: "save", Installation: "Studio", Assignment: channel.Assignment{Active: true, Default: true}, BotValues: map[string]string{SlackSettingBotToken: "a", SlackSettingBotTokenSource: SlackBotTokenSourceOAuth, SlackSettingClientID: "id", SlackSettingClientSecret: "secret", SlackSettingSendResponses: "false"}}
	require.NoError(t, r.ManageNative(ctx, project, op))
	account := func() NativeAccount {
		accounts := r.NativeAccounts(ctx, project)
		require.Len(t, accounts, 1)
		return accounts[0]
	}
	a := account()
	require.Contains(t, a.Bot.ScopeWarning, "Reconnect Slack")
	require.Contains(t, a.Bot.ScopeWarning, "users:read")
	require.NotContains(t, a.Bot.ScopeWarning, "channels:read")
	require.Eventually(t, func() bool { return manager.Status(a.Connection.ID, 0).Warning == a.Bot.ScopeWarning }, 3*time.Second, 10*time.Millisecond)
	save := func(field, id string) error {
		snap := nativePolicy(t, ctx, db, project, "slack")
		_, err := r.Permissions(ctx, project, []channel.Changes{{Provider: "slack", Version: snap.Version, Edits: []channel.Edit{nativeList(a.Connection.ID, field, id)}}}, true)
		return err
	}
	require.NoError(t, save("inbound.channel", "C1"))
	require.ErrorIs(t, save("inbound.sender", "U1"), channel.ErrInvalidPolicy)
	op.ID, op.Revision, op.Assignment = a.Connection.ID, a.Connection.Revision, a.Assignment
	op.BotValues = map[string]string{SlackSettingBotTokenSource: SlackBotTokenSourceOAuth}
	reconnect := func(code string) error {
		flow, err := r.BeginSlackConsent(ctx, project, "https://local.invalid/callback", op)
		require.NoError(t, err)
		dest, err := url.Parse(flow.URL)
		require.NoError(t, err)
		require.ElementsMatch(t, strings.Split("app_mentions:read,channels:history,groups:history,im:history,mpim:history,chat:write,im:write,files:read,users:read,channels:read,groups:read,im:read,mpim:read", ","), strings.Split(dest.Query().Get("scope"), ","))
		return flow.Finish(ctx, code, dest.Query().Get("state"))
	}
	require.ErrorIs(t, reconnect("partial"), ErrSlackReadScopes)
	require.Equal(t, a.Connection.Revision, account().Connection.Revision)
	require.NoError(t, reconnect("complete"))
	restored := account()
	require.Equal(t, a.Connection.ID, restored.Connection.ID)
	require.True(t, restored.Assignment.Active && restored.Assignment.Default)
	require.False(t, restored.Bot.Responses)
	require.Empty(t, restored.Bot.ScopeWarning)
	require.NoError(t, save("inbound.sender", "U1"))
	require.Equal(t, []channel.Member{{ID: "C1"}}, nativePolicy(t, ctx, db, project, "slack").Accounts[0].Values["inbound.channel"].Members)
	require.Empty(t, fake.posts)
	require.Empty(t, slackScopeWarning("", SlackBotTokenSourceOAuth))
	require.Contains(t, slackScopeWarning("chat:write", SlackBotTokenSourceManual), "manual bot token")
}
