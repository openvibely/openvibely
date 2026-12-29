package handler

import (
	"context"
	"errors"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestDiscordConfigurationAtomicAdmission(t *testing.T) {
	for _, provider := range []string{"discord"} {
		for _, scenario := range []string{"failure", "revoked", "concurrent", "success"} {
			t.Run(provider+"/"+scenario, func(t *testing.T) {
				h, e, _, stores := setupTestHandlerWithStores(t)
				ctx := targetOwnerContext(t)
				org := service.NewOrganizationService(stores.Organizations, "secret")
				invite, err := org.Invite(ctx, models.BootstrapUserID, "admin")
				require.NoError(t, err)
				actor, err := org.Accept(ctx, invite, "channel-editor", "long-password-value", "")
				require.NoError(t, err)
				secret, preference := service.DiscordSettingBotToken, service.DiscordSettingSendResponses
				form := url.Values{"discord_bot_token": {"new-secret"}, "discord_send_responses": {"false"}}
				old := map[string]string{secret: "old-secret", preference: "true"}
				require.NoError(t, stores.Settings.SetMany(ctx, old))
				wrapper := &slackConfigurationStore{SettingsStore: stores.Settings}
				want := 200
				switch scenario {
				case "failure":
					wrapper.failure = errors.New("write failed")
					want = 500
				case "revoked":
					wrapper.before = func() {
						require.NoError(t, stores.Organizations.ChangeMember(ctx, models.BootstrapUserID, actor.UserID, "member", false))
					}
					want = 403
				case "concurrent":
					wrapper.before = func() { require.NoError(t, stores.Settings.Set(ctx, secret, "concurrent-secret")) }
					want = 409
				}
				h.settingsRepo = wrapper
				reloads := 0
				reload := func(context.Context) error { reloads++; return nil }
				h.SetDiscordService(&fakeDiscordService{reloadFn: reload})
				req := httptest.NewRequest("POST", "/channels/"+provider+"/configure", strings.NewReader(form.Encode())).WithContext(models.WithPrincipal(ctx, actor.Principal))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("HX-Request", "true")
				rec := httptest.NewRecorder()
				e.ServeHTTP(rec, req)
				require.Equal(t, want, rec.Code, rec.Body.String())
				if scenario == "success" {
					require.Equal(t, 1, reloads)
					old[secret] = "new-secret"
					old[preference] = "false"
				} else {
					require.Zero(t, reloads)
				}
				if scenario == "concurrent" {
					old[secret] = "concurrent-secret"
				}
				for key, value := range old {
					got, err := stores.Settings.Get(ctx, key)
					require.NoError(t, err)
					require.Equal(t, value, got, key)
				}
			})
		}
	}
}

func TestGitHubRejectsUnversionedChanges(t *testing.T) {
	h, e, _, stores := setupTestHandlerWithStores(t)
	ctx := targetOwnerContext(t)
	old := map[string]string{service.GitHubSettingAuthMode: "app", service.GitHubSettingAppID: "42", service.GitHubSettingAppSlug: "team", service.GitHubSettingAppPrivateKey: "synthetic", "github_app_installation_id": "12", service.GitHubSettingPAT: "saved", service.GitHubSettingAPIEndpoint: "https://git.example.org/api/v3"}
	require.NoError(t, stores.Settings.SetMany(ctx, old))
	for _, mode := range []string{"pat", "app"} {
		form := url.Values{"github_auth_mode": {mode}, "github_revision": {"1"}, "github_pat": {"new-pat"}, "github_app_id": {"42"}, "github_app_slug": {"team"}, "github_app_private_key": {"other-key"}, "github_api_endpoint": {"https://other.example.org/api/v3"}}
		require.Equal(t, 400, htmxPost(e, "/channels/github/configure", form).Code)
		form.Set("github_named", "0")
		require.Equal(t, 400, htmxPost(e, "/channels/github/configure", form).Code)
		_, err := actChannelConfigure(h, ctx, channelConfigureArgs{ProjectID: "default", Provider: "github", Values: form})
		require.Error(t, err)
	}
	for _, route := range []string{"disconnect", "remove"} {
		require.Equal(t, 404, htmxPost(e, "/channels/github/"+route, nil).Code)
	}
	require.Equal(t, 400, serveBulkDeleteRequest(t, e, "/channels/bulk?project_id=default", bulkIDsRequest{IDs: []string{"channel:github"}}).Code)
	for key, want := range old {
		got, err := stores.Settings.Get(ctx, key)
		require.NoError(t, err)
		require.Equal(t, want, got, key)
	}
}
