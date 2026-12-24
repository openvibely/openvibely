package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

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
		return probeResponse(200, `{"ok":true,"bot_id":"B1"}`), nil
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
				got, err := h.settingsRepo.Get(t.Context(), tc.key)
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
				mode, err := h.settingsRepo.Get(t.Context(), service.SlackSettingBotTokenSource)
				require.NoError(t, err)
				require.Equal(t, "manual", mode)
			}
		})
	}
}
