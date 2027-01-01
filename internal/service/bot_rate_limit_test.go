package service

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func botLimitedResponse(header, body string) *http.Response {
	h := http.Header{"Content-Type": {"application/json"}}
	if header != "" {
		h.Set("Retry-After", header)
	}
	return &http.Response{StatusCode: http.StatusTooManyRequests, Header: h, Body: io.NopCloser(strings.NewReader(body))}
}

func TestBotRateLimitVerification(t *testing.T) {
	ctx := t.Context()
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) { return botLimitedResponse("", ""), nil })}
	want := channel.RetryAfter{Delay: time.Minute}
	slack := stagedSlack(t, &SlackService{httpClient: client}, "one", "a", false)
	_, _, err := slack.VerifyInstallation(ctx)
	require.ErrorIs(t, err, want)
	discord, err := (&DiscordService{httpClient: client}).NewInstallation(ctx, &botSettings{values: map[string]string{"connection_id": "bot", DiscordSettingBotToken: "a"}})
	require.NoError(t, err)
	_, _, err = discord.VerifyInstallation(ctx)
	require.ErrorIs(t, err, want)
	_, err = (&TelegramService{installationClient: client}).NewInstallation(ctx, telegramSettingsForBot("41"))
	require.ErrorIs(t, err, want)
}

func TestBotRateLimitDelivery(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			ctx := t.Context()
			var bot botInstallation
			var header, body string
			attempts := 0
			limited := func() (*http.Response, error) {
				attempts++
				return botLimitedResponse(header, body), nil
			}
			c := channel.Connection{ID: "bot", Provider: provider, Scope: provider, Enabled: true, Revision: 1, CredentialRef: "fixture"}
			a := channel.Action{Operation: "send", Kind: "channel", Body: "hello"}
			switch provider {
			case "slack":
				p := &SlackService{}
				f := newSlackInstallationFixture(t, p)
				p.httpClient.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path == "/api/chat.postMessage" {
						return limited()
					}
					return f.RoundTrip(req)
				})
				s := stagedSlack(t, p, c.ID, "a", false)
				verifySlackFixture(t, s, "T1")
				bot = s
				c.Scope, c.Account, a.Target = "T1", "U9", "C1"
			case "discord":
				f := &discordFixture{}
				transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/messages") {
						return limited()
					}
					return f.RoundTrip(req)
				})
				bot = discordInstall(t, &DiscordService{httpClient: &http.Client{Transport: transport}}, c.ID, "a")
				c.Account, a.Target = "101", "20"
			case "telegram":
				p := telegramTestPrototype(func(*http.Request, string, string) (*http.Response, error) { return limited() })
				s, err := p.NewInstallation(ctx, telegramSettingsForBot("41"))
				require.NoError(t, err)
				bot = s
				c.ID, c.Account, a.Kind, a.Target = "bot-41", "41", "chat", "-900"
			}
			m := channel.NewManager(1, nil)
			defer m.Shutdown(ctx)
			ready := make(chan struct{})
			m.Register(provider, func(context.Context, channel.Connection) (channel.Runtime, error) {
				return &queueBotRuntime{&botRuntime{botInstallation: bot, c: c}, ready}, nil
			})
			require.NoError(t, m.Reload([]channel.Connection{c}))
			select {
			case <-ready:
			case <-time.After(3 * time.Second):
				t.Fatal("bot did not start")
			}
			a.Origin = channel.Origin{Provider: c.Provider, ConnectionID: c.ID, Account: c.Account, Scope: c.Scope, Revision: c.Revision}
			for i, tc := range []struct {
				header, body string
				delay        time.Duration
			}{
				{"", "", time.Minute},
				{"", "not JSON", time.Minute},
				{"", "{}", time.Minute},
				{"180", "", 3 * time.Minute},
				{"bad", `{"retry_after":2}`, 2 * time.Second},
				{"30", `{"retry_after":45}`, 45 * time.Second},
				{"", `{"retry_after":1.25}`, 1250 * time.Millisecond},
				{"", `{"parameters":{"retry_after":9}}`, 9 * time.Second},
			} {
				header, body = tc.header, tc.body
				result := m.Send(ctx, a, func(context.Context, channel.Action) error { return nil })
				require.Equal(t, i+1, attempts, "no HTTP replay")
				require.Equal(t, channel.Result{SafeToRetry: true, RetryAfter: tc.delay}, result)
				now := time.Now().Truncate(time.Second)
				require.WithinDuration(t, now.Add(tc.delay), deliveryRetryDue(now, result), time.Second-time.Nanosecond)
				require.True(t, m.Status(c.ID, 0).RateLimited)
			}
		})
	}
}

func TestBotRateLimitAfterPartialDelivery(t *testing.T) {
	ctx := t.Context()
	f := &discordFixture{}
	posts := 0
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/messages") {
			posts++
			if posts == 2 {
				return botLimitedResponse("", ""), nil
			}
		}
		return f.RoundTrip(req)
	})
	bot := discordInstall(t, &DiscordService{httpClient: &http.Client{Transport: transport}}, "bot", "a")
	a := channel.Action{Origin: channel.Origin{Provider: "discord", Scope: "discord", Account: "101", ConnectionID: "bot"}, Operation: "send", Kind: "channel", Target: "20", Body: strings.Repeat("x", 3000)}
	result := (&botRuntime{botInstallation: bot}).Send(ctx, a)
	require.Equal(t, 2, posts)
	require.Len(t, f.posts, 1)
	require.False(t, result.OK)
	require.False(t, result.SafeToRetry)
	require.Equal(t, 1, result.NextPart)
	require.Equal(t, time.Minute, result.RetryAfter)
	require.False(t, deliveryRetryDue(time.Now(), result).IsZero())
}

func TestManualBotConnectionTest(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			ctx, env, _, _, _, _, _, project, r, _, _, _, _ := setupChannelMessageRouterTest(t)
			ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
			m := channel.NewManager(1, nil)
			defer m.Shutdown(ctx)
			r.ConfigureConnections(env.ChannelConnections, m, env.ChannelConnections.Authorize)
			r.OpenNative(&EmailService{}, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
			var calls int
			var response *http.Response
			client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
				calls++
				if response == nil {
					return nil, errors.New("private transport detail")
				}
				return response, nil
			})}
			r.OpenBots(&SlackService{httpClient: client}, &DiscordService{httpClient: client}, &TelegramService{installationClient: client})
			c := channel.Connection{ID: "test", Provider: provider, OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, Account: "41", Scope: provider, Config: "{}", CredentialRef: "channel_bots"}
			sealed := r.native.vault.Seal(nil, nil, []byte(`{}`), botLabel(c))
			require.NoError(t, r.native.db.SaveNative(ctx, "", c, channel.Assignment{}, sealed, false))
			op := NativeChange{Global: true, ID: c.ID, Revision: 1, Provider: provider, Operation: "test", BotValues: map[string]string{provider + "_bot_token": "41:fixture"}}
			for _, action := range []string{"test", "save"} {
				t.Run(action, func(t *testing.T) {
					op := op
					if action == "save" {
						op.Operation, op.ID, op.Revision, op.Installation = "save", "", 0, "New bot"
					}
					calls = 0
					if provider != "discord" {
						t.Run("API limit without delay", func(t *testing.T) {
							body := `{"ok":false,"error":"ratelimited"}`
							if provider == "telegram" {
								body = `{"ok":false,"error_code":429,"description":"Too Many Requests"}`
							}
							response = botLimitedResponse("", body)
							response.StatusCode = http.StatusOK
							require.ErrorIs(t, r.ManageNative(ctx, project.ID, op), channel.RetryAfter{})
							require.Equal(t, 1, calls)
						})
					}
					if provider == "slack" {
						t.Run("missing bot permission", func(t *testing.T) {
							response = botLimitedResponse("", `{"ok":false,"error":"missing_scope","needed":"private provider detail"}`)
							response.StatusCode = http.StatusOK
							require.ErrorIs(t, r.ManageNative(ctx, project.ID, op), ErrSlackMissingScope)
						})
						t.Run("missing app permission", func(t *testing.T) {
							var paths []string
							original := client.Transport
							defer func() { client.Transport = original }()
							client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
								paths = append(paths, req.URL.Path)
								body := `{"ok":false,"error":"missing_scope","provided":"private provider detail"}`
								if req.URL.Path == "/api/auth.test" {
									body = `{"ok":true,"team_id":"T1","user_id":"U9","bot_id":"B9"}`
								}
								resp := botLimitedResponse("", body)
								resp.StatusCode = http.StatusOK
								return resp, nil
							})
							app := op
							app.BotValues = map[string]string{SlackSettingBotToken: "a", SlackSettingAppToken: "xapp-1-A1-fixture"}
							err := r.ManageNative(ctx, project.ID, app)
							require.Equal(t, []string{"/api/auth.test", "/api/apps.connections.open"}, paths)
							require.ErrorContains(t, err, "connections:write")
							require.NotContains(t, err.Error(), "private provider detail")
						})
					}
					for _, tc := range []struct {
						name         string
						status       int
						header, body string
						want         error
					}{
						{"delay", 429, "300", "", channel.RetryAfter{Delay: 5 * time.Minute}},
						{"no delay", 429, "", "", channel.RetryAfter{}},
						{"invalid token", 401, "", "", channel.ErrAuthentication},
						{"outage", 503, "", "private server detail", ErrConnectionTestTemporary},
						{"network", 0, "", "", ErrConnectionTestNetwork},
					} {
						t.Run(tc.name, func(t *testing.T) {
							response = botLimitedResponse(tc.header, tc.body)
							response.StatusCode = tc.status
							if tc.status == 0 {
								response = nil
							}
							calls = 0
							err := r.ManageNative(ctx, project.ID, op)
							require.ErrorIs(t, err, tc.want)
							require.Equal(t, 1, calls)
						})
					}
				})
			}
			accounts := r.NativeAccounts(ctx, project.ID)
			require.Len(t, accounts, 1)
			require.Equal(t, c.ID, accounts[0].Connection.ID)
		})
	}
}
