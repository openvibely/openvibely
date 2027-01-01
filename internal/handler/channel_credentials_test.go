package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

type credentialFixtureTransport func(*http.Request) (*http.Response, error)

func (f credentialFixtureTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func probeResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}
}
func successfulCredentialProbe(r *http.Request) (*http.Response, error) {
	switch r.URL.String() {
	case slackAppProbe:
		return probeResponse(200, `{"ok":true,"url":"wss://example.invalid/fixture"}`), nil
	case slackBotProbe:
		return probeResponse(200, `{"ok":true,"bot_id":"B1","user_id":"U1","team_id":"T1","team":"Workspace"}`), nil
	case discordBotProbe:
		return probeResponse(200, `{"id":"42","bot":true}`), nil
	}
	return probeResponse(404, ``), nil
}

func TestChannelCredentialSave(t *testing.T) {
	for _, tc := range []struct{ provider, field, key, endpoint string }{
		{"slack", "slack_app_token", service.SlackSettingAppToken, slackAppProbe},
		{"slack", "slack_bot_token", service.SlackSettingBotTokenOverride, slackBotProbe},
		{"discord", "discord_bot_token", service.DiscordSettingBotToken, discordBotProbe},
	} {
		t.Run(tc.field, func(t *testing.T) {
			h, e, _ := setupTestHandler(t)
			reloads, probes := 0, 0
			reload := func(context.Context) error { reloads++; return nil }
			h.SetSlackService(&fakeSlackService{reloadFn: reload})
			h.SetDiscordService(&fakeDiscordService{reloadFn: reload})
			form := url.Values{"slack_client_id": {"id"}, "slack_client_secret": {"secret"}, "slack_app_token": {"app"}, "slack_bot_token_mode": {"manual"}, "slack_bot_token": {"bot"}}
			h.channelCredentialTransport = credentialFixtureTransport(func(r *http.Request) (*http.Response, error) {
				probes++
				if r.URL.String() != tc.endpoint {
					return successfulCredentialProbe(r)
				}
				prefix := "Bearer "
				if tc.provider == "discord" {
					prefix = "Bot "
				}
				require.Equal(t, prefix+form.Get(tc.field), r.Header.Get("Authorization"))
				switch form.Get(tc.field) {
				case "bad-token":
					if tc.provider == "discord" {
						return probeResponse(401, "bad-token"), nil
					}
					return probeResponse(200, `{"ok":false,"error":"invalid_auth"}`), nil
				case "offline-token":
					return probeResponse(503, "offline-token"), nil
				}
				return successfulCredentialProbe(r)
			})
			save := func(token string, code int, want string) {
				form.Set(tc.field, token)
				req := httptest.NewRequest("POST", "/channels/"+tc.provider+"/configure", strings.NewReader(form.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("HX-Request", "true")
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				require.Equal(t, code, rec.Code, rec.Body.String())
				if code != 200 {
					trigger := rec.Header().Get("HX-Trigger")
					require.Contains(t, trigger, "openvibelyToast")
					require.Contains(t, trigger, `"status":"failed"`)
					require.NotContains(t, trigger, "channels-refresh")
					require.NotContains(t, trigger+rec.Body.String(), token)
				} else {
					assertChannelsRefreshTrigger(t, rec)
				}
				got, err := h.settingsRepo.Get(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), tc.key)
				require.NoError(t, err)
				require.Equal(t, want, got)
			}
			save("bad-token", 400, "")
			require.Zero(t, reloads)
			save("working", 200, "working")
			save("offline-token", 503, "working")
			save("bad-token", 400, "working")
			require.Equal(t, 1, reloads)
			save("rotated", 200, "rotated")
			before := probes
			form = url.Values{tc.provider + "_send_responses": {"false"}}
			save("", 200, "rotated")
			require.Equal(t, before, probes)
			if tc.provider == "slack" {
				mode, err := h.settingsRepo.Get(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), service.SlackSettingBotTokenSource)
				require.NoError(t, err)
				require.Equal(t, "manual", mode)
			}
		})
	}
}

func TestChannelDiscordEditPreservesMigratedTarget(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	project := tc.CreateProject().WithName("Discord edit").Build()
	require.NoError(t, tc.settingsRepo.SetMany(ctx, map[string]string{
		service.DiscordSettingBotToken: "original", service.DiscordSettingBotUserID: "11",
	}))
	require.NoError(t, tc.stores.Fixtures.SeedMigratedChannelConnection(ctx, "discord", "discord", "11"))
	target := models.ChannelTarget{ID: "alerts", ProjectID: project.ID, Platform: "discord", ConnectionID: "legacy:discord", TargetID: "1518288288572641398", Name: "alerts", Home: true}
	require.NoError(t, tc.stores.Fixtures.SeedChannelTarget(ctx, target))
	tc.handler.SetDiscordService(&fakeDiscordService{reloadFn: func(context.Context) error { return nil }})
	tc.handler.channelCredentialTransport = credentialFixtureTransport(successfulCredentialProbe)
	require.NoError(t, tc.handler.configureDiscordOnOwner(ctx, url.Values{"discord_bot_token": {"replacement"}}))
	origin, err := tc.stores.ChannelConnections.Resolve(ctx, project.ID, "discord", target.ConnectionID)
	require.NoError(t, err)
	require.Equal(t, "42", origin.Account)
	discord := &outboundTargetTestDiscord{}
	router := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.settingsRepo)
	router.ConfigureConnections(tc.stores.ChannelConnections, nil, nil)
	router.SetDiscordService(discord)
	result := router.Send(ctx, project.ID, service.SendMessageRequest{Target: "discord:channel:" + target.TargetID, Message: "fixture"})
	require.True(t, result.OK, result.Error)
	require.Equal(t, target.TargetID, discord.channelID)
}

func TestChannelSlackEditPreservesMigratedTarget(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	project := tc.CreateProject().WithName("Slack edit").Build()
	require.NoError(t, tc.settingsRepo.SetMany(ctx, map[string]string{
		service.SlackSettingClientID: "client", service.SlackSettingClientSecret: "secret", service.SlackSettingAppToken: "app",
		service.SlackSettingBotTokenSource: "manual", service.SlackSettingBotTokenOverride: "original",
		service.SlackSettingBotUserID: "U0", service.SlackSettingTeamID: "T0",
	}))
	require.NoError(t, tc.stores.Fixtures.SeedMigratedChannelConnection(ctx, "slack", "T0", "U0"))
	target := models.ChannelTarget{ID: "alerts", ProjectID: project.ID, Platform: "slack", ConnectionID: "legacy:slack", TargetID: "C123", ThreadID: "123.456", Name: "alerts", Home: true}
	require.NoError(t, tc.stores.Fixtures.SeedChannelTarget(ctx, target))
	form := url.Values{"slack_bot_token": {"replacement"}}
	tc.handler.channelCredentialTransport = credentialFixtureTransport(func(*http.Request) (*http.Response, error) {
		return probeResponse(200, `{"ok":true,"bot_id":"B1","user_id":"U1"}`), nil
	})
	require.Error(t, tc.handler.configureSlackOnOwner(ctx, form))
	before, err := tc.stores.ChannelConnections.Resolve(ctx, project.ID, "slack", target.ConnectionID)
	require.NoError(t, err)
	require.Equal(t, "U0", before.Account)
	tc.handler.channelCredentialTransport = credentialFixtureTransport(successfulCredentialProbe)
	require.NoError(t, tc.handler.configureSlackOnOwner(ctx, form))
	after, err := tc.stores.ChannelConnections.Resolve(ctx, project.ID, "slack", target.ConnectionID)
	require.NoError(t, err)
	require.Equal(t, "U1", after.Account)
	require.Equal(t, "T1", after.Scope)
	slack := &outboundTargetTestSlack{}
	router := service.NewChannelMessageRouter(tc.stores.ChannelTargets, tc.settingsRepo)
	router.ConfigureConnections(tc.stores.ChannelConnections, nil, nil)
	router.SetSlackService(slack)
	result := router.Send(ctx, project.ID, service.SendMessageRequest{Target: "slack:" + target.TargetID + ":" + target.ThreadID, Message: "fixture"})
	require.True(t, result.OK, result.Error)
	require.Equal(t, target.TargetID, slack.channelID)
	require.Equal(t, target.ThreadID, slack.threadTS)
}
