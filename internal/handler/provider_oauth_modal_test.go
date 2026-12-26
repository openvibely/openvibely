package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	geminiclient "github.com/openvibely/openvibely/pkg/gemini_client"
	"github.com/stretchr/testify/require"
)

func TestProviderOAuthConnectBeforeSaveAndReconnect(t *testing.T) {
	for _, provider := range []string{"openai", "anthropic"} {
		t.Run(provider, func(t *testing.T) {
			t.Setenv("OAUTH_REDIRECT_MODE", "hosted")
			t.Setenv("APP_BASE_URL", "https://app.example.com")
			token := "first-token"
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]any{"access_token": token, "refresh_token": "refresh", "expires_in": 3600})
			}))
			defer upstream.Close()
			t.Setenv(strings.ToUpper(provider)+"_OAUTH_TOKEN_URL", upstream.URL)
			h, e, repo := setupTestHandler(t)
			fetches := 0
			h.providerCatalogFetch = func(_ context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
				fetches++
				if fetches == 1 {
					require.Equal(t, "first-token", cfg.OAuthAccessToken)
					require.Equal(t, models.LLMProvider(provider), cfg.Provider)
				}
				return []models.DiscoveredModel{{ID: "model-one", Name: "First", Visible: true, ContextWindow: 128000}, {ID: "model-two", Visible: true}, {ID: "hidden-model"}}, nil
			}
			h.openAIIdentityResolver = func(context.Context, string) (service.OpenAIOAuthIdentity, error) {
				return service.OpenAIOAuthIdentity{AccountID: "account", DisplayName: "Account", PrincipalHash: "principal"}, nil
			}
			h.oauthIdentityResolver = func(context.Context, string) (service.AnthropicOAuthIdentity, error) {
				return service.AnthropicOAuthIdentity{AccountID: "account", DisplayName: "Account", PrincipalHash: "principal"}, nil
			}
			before, err := repo.ListProviderConnections(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
			require.NoError(t, err)
			form := url.Values{"name": {"Work"}, "provider": {provider}, "auth_method": {"oauth"}, provider + "_auth_type": {"oauth"}, "oauth_connection_id": {"new"}}
			rec := postForm(e, "/providers", form)
			require.Equal(t, 400, rec.Code, rec.Body.String())
			start := func(values url.Values) (string, string) {
				t.Helper()
				rec := postForm(e, "/models/oauth/setup", values)
				require.Equal(t, 200, rec.Code, rec.Body.String())
				var flow struct {
					Session    string `json:"session_id"`
					URL        string `json:"authorization_url"`
					Connection string `json:"connection_id"`
				}
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &flow))
				t.Cleanup(func() { removeModelOAuthSetup(flow.Session) })
				u, err := url.Parse(flow.URL)
				require.NoError(t, err)
				result := h.completeOAuthFlow(u.Query().Get("state"), "code")
				require.Equal(t, oauthCompletionSucceeded, result.Outcome, result.Err)
				return flow.Session, flow.Connection
			}
			session, connection := start(form)
			preview := func() *httptest.ResponseRecorder {
				req := httptest.NewRequest(http.MethodGet, "/models/oauth/setup/models", nil)
				req.Header.Set(modelOAuthSetupHeader, session)
				result := httptest.NewRecorder()
				e.ServeHTTP(result, req)
				return result
			}
			rec = preview()
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			require.Equal(t, "no-store", rec.Header().Get("Cache-Control"))
			require.NotContains(t, rec.Body.String(), "first-token")
			require.NotContains(t, rec.Body.String(), "hidden-model")
			var data struct {
				Models []providerSettingsModel `json:"models"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &data))
			require.Len(t, data.Models, 2)
			require.Equal(t, "model-one", data.Models[0].ID)
			require.Equal(t, "First", data.Models[0].Label)
			require.EqualValues(t, 128000, data.Models[0].Effective["context_window"])
			require.JSONEq(t, rec.Body.String(), preview().Body.String())
			require.Equal(t, 1, fetches)
			after, err := repo.ListProviderConnections(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
			require.NoError(t, err)
			require.Len(t, after, len(before), "sign-in must not create a provider card")
			form.Set("oauth_setup_session", session)
			form.Set("oauth_connection_id", connection)
			form.Set("default_id", "hidden-model")
			require.Equal(t, 400, postForm(e, "/providers", form).Code)
			form.Set("default_id", "model-two")
			for _, invalid := range []string{`[{"id":"another-account"}]`, `[{"id":"model-one","reasoning_effort":"unsupported"}]`} {
				form.Set("model_settings", invalid)
				require.Equal(t, 400, postForm(e, "/providers", form).Code)
			}
			// Numeric bounds are checked inside the write transaction, after creating
			// the connection and catalog. The entire save must roll back for retry.
			form.Set("model_settings", `[{"id":"model-one","temperature":-1}]`)
			require.Equal(t, 400, postForm(e, "/providers", form).Code)
			after, err = repo.ListProviderConnections(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
			require.NoError(t, err)
			require.Equal(t, before, after)
			form.Set("model_settings", `[{"id":"model-one","context_window":64000},{"id":"model-two","worker_timeout":600}]`)
			rec = postForm(e, "/providers", form)
			require.Equal(t, 303, rec.Code, rec.Body.String())
			after, err = repo.ListProviderConnections(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
			require.NoError(t, err)
			require.Len(t, after, len(before)+1)
			var p models.ProviderConnection
			for _, candidate := range after {
				if candidate.Name == "Work" {
					p = candidate
				}
			}
			require.NotEmpty(t, p.ID)
			require.Equal(t, "live", p.CatalogSource)
			require.Equal(t, 1, fetches, "Save should reuse the preview")
			require.Equal(t, 400, preview().Code, "preview session should be consumed")
			configs, err := repo.List(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
			require.NoError(t, err)
			byModel := map[string]models.LLMConfig{}
			for _, cfg := range configs {
				if cfg.ProviderConnectionID == p.ID && cfg.DiscoveryVisible {
					byModel[cfg.Model] = cfg
				}
			}
			require.Len(t, byModel, 2)
			require.Equal(t, 64000, byModel["model-one"].ContextWindow)
			require.Equal(t, 600, byModel["model-two"].WorkerTimeout)
			require.True(t, byModel["model-two"].IsDefault)
			saved, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), p.ConfigID)
			require.NoError(t, err)
			require.Equal(t, "first-token", saved.OAuthAccessToken)
			require.True(t, saved.DiscoveryVisible)
			token = "reconnected-token"
			reconnect := url.Values{"provider_connection_id": {p.ID}}
			session, connection = start(reconnect)
			unchanged, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), p.ConfigID)
			require.NoError(t, err)
			require.Equal(t, "first-token", unchanged.OAuthAccessToken, "reconnect waits for Save")
			reconnect.Set("oauth_setup_session", session)
			reconnect.Set("oauth_connection_id", connection)
			reconnect.Set("name", "Work reconnected")
			rec = postForm(e, "/providers/"+p.ID+"/settings", reconnect)
			require.Equal(t, 303, rec.Code, rec.Body.String())
			savedAfter, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), p.ConfigID)
			require.NoError(t, err)
			require.Equal(t, saved.ID, savedAfter.ID)
			require.Equal(t, saved.OAuthConnectionID, savedAfter.OAuthConnectionID)
			require.Equal(t, "reconnected-token", savedAfter.OAuthAccessToken)
			// The card menu applies a completed reconnect directly, without opening settings.
			direct := url.Values{"provider_connection_id": {p.ID}}
			directSession, directConnection := start(direct)
			direct.Set("oauth_setup_session", directSession)
			direct.Set("oauth_connection_id", directConnection)
			req := httptest.NewRequest(http.MethodPost, "/providers/"+p.ID+"/oauth", strings.NewReader(direct.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Accept", "application/json")
			directResult := httptest.NewRecorder()
			e.ServeHTTP(directResult, req)
			require.Equal(t, http.StatusOK, directResult.Code, directResult.Body.String())
			require.JSONEq(t, `{"saved":true}`, directResult.Body.String())
			directSaved, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), p.ConfigID)
			require.NoError(t, err)
			require.Equal(t, savedAfter.Name, directSaved.Name)
			require.Equal(t, savedAfter.OAuthConnectionID, directSaved.OAuthConnectionID)
			// Authentication switches keep every model ID but change the shared auth route.
			all, err := repo.List(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
			require.NoError(t, err)
			var ids []string
			for _, model := range all {
				if model.ProviderConnectionID == p.ID {
					ids = append(ids, model.ID)
				}
			}
			keyForm := url.Values{"name": {"Work"}, "auth_method": {"api_key"}, "api_key": {"new-api-key"}}
			rec = postForm(e, "/providers/"+p.ID+"/settings", keyForm)
			require.Equal(t, 303, rec.Code, rec.Body.String())
			for _, id := range ids {
				model, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), id)
				require.NoError(t, err)
				require.Equal(t, models.AuthMethodAPIKey, model.AuthMethod)
				require.Equal(t, "new-api-key", model.APIKey)
				require.Empty(t, model.OAuthConnectionID)
			}
			reconnect.Set("auth_method", "oauth")
			reconnect.Del("oauth_setup_session")
			reconnect.Del("oauth_connection_id")
			session, connection = start(reconnect)
			reconnect.Set("oauth_setup_session", session)
			reconnect.Set("oauth_connection_id", connection)
			rec = postForm(e, "/providers/"+p.ID+"/settings", reconnect)
			require.Equal(t, 303, rec.Code, rec.Body.String())
			for _, id := range ids {
				model, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), id)
				require.NoError(t, err)
				require.Equal(t, models.AuthMethodOAuth, model.AuthMethod)
				require.Equal(t, "reconnected-token", model.OAuthAccessToken)
				require.NotEmpty(t, model.OAuthConnectionID)
			}

		})
	}
}

func TestProviderRejectsSecondCardForSameAccount(t *testing.T) {
	for _, provider := range []string{"openai", "anthropic", "gemini", "openvibely"} {
		t.Run(provider, func(t *testing.T) {
			t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
			t.Setenv("OAUTH_REDIRECT_MODE", "hosted")
			t.Setenv("APP_BASE_URL", "https://app.example.com")
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				json.NewEncoder(w).Encode(map[string]any{"access_token": "token", "refresh_token": "refresh", "expires_in": 3600})
			}))
			defer upstream.Close()
			t.Setenv(strings.ToUpper(provider)+"_OAUTH_TOKEN_URL", upstream.URL)
			h, e, repo := setupTestHandler(t)
			h.providerCatalogFetch = func(context.Context, models.LLMConfig) ([]models.DiscoveredModel, error) {
				return []models.DiscoveredModel{{ID: "model-one", Visible: true}}, nil
			}
			account := "account-a"
			h.openAIIdentityResolver = func(context.Context, string) (service.OpenAIOAuthIdentity, error) {
				return service.OpenAIOAuthIdentity{AccountID: account, DisplayName: account, PrincipalHash: "principal-" + account}, nil
			}
			h.oauthIdentityResolver = func(context.Context, string) (service.AnthropicOAuthIdentity, error) {
				return service.AnthropicOAuthIdentity{AccountID: account, DisplayName: account, PrincipalHash: "principal-" + account}, nil
			}
			google := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/token":
					json.NewEncoder(w).Encode(map[string]any{"access_token": "token", "refresh_token": "refresh", "expires_in": 3600})
				case "/userinfo":
					json.NewEncoder(w).Encode(map[string]string{"id": account, "email": account + "@example.com"})
				default:
					json.NewEncoder(w).Encode(map[string]any{"currentTier": map[string]string{"id": "standard-tier"}, "cloudaicompanionProject": "proj-1"})
				}
			}))
			defer google.Close()
			oldToken, oldUser, oldAssist := geminiclient.OAuthTokenURL, geminiclient.UserInfoURL, geminiclient.CodeAssistBaseURL
			geminiclient.OAuthTokenURL, geminiclient.UserInfoURL, geminiclient.CodeAssistBaseURL = google.URL+"/token", google.URL+"/userinfo", google.URL+"/v1internal"
			defer func() {
				geminiclient.OAuthTokenURL, geminiclient.UserInfoURL, geminiclient.CodeAssistBaseURL = oldToken, oldUser, oldAssist
			}()
			h.managedAccountClient = &http.Client{Transport: managedBalanceTransport(func(r *http.Request) (*http.Response, error) {
				body, _ := json.Marshal(map[string]any{"access_token": "ovi_token", "refresh_token": "refresh", "expires_in": 900, "account_id": account, "account_email": account + "@example.com", "workspace": nil})
				return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body))}, nil
			})}
			signIn := func(values url.Values) url.Values {
				t.Helper()
				setup := url.Values{}
				for k, v := range values {
					setup[k] = v
				}
				if provider == "openvibely" && setup.Get("provider") != "" {
					setup.Set("provider", "openai_compatible")
					setup.Set("preset_slug", "openvibely")
				}
				rec := postForm(e, "/models/oauth/setup", setup)
				require.Equal(t, 200, rec.Code, rec.Body.String())
				var flow struct {
					Session    string `json:"session_id"`
					URL        string `json:"authorization_url"`
					Connection string `json:"connection_id"`
				}
				require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &flow))
				t.Cleanup(func() { removeModelOAuthSetup(flow.Session) })
				u, err := url.Parse(flow.URL)
				require.NoError(t, err)
				result := h.completeOAuthFlow(u.Query().Get("state"), "code")
				require.Equal(t, oauthCompletionSucceeded, result.Outcome, result.Err)
				require.Eventually(t, func() bool {
					_, err := h.modelOAuthSetupConfig(flow.Session, true)
					return err == nil
				}, 5*time.Second, 20*time.Millisecond)
				out := url.Values{}
				for k, v := range values {
					out[k] = v
				}
				out.Set("oauth_setup_session", flow.Session)
				out.Set("oauth_connection_id", flow.Connection)
				return out
			}
			add := func(name string) *httptest.ResponseRecorder {
				return postForm(e, "/providers", signIn(url.Values{"name": {name}, "provider": {provider}, "auth_method": {"oauth"}, provider + "_auth_type": {"oauth"}, "oauth_connection_id": {"new"}}))
			}
			cardID := func(name string) string {
				cards, err := repo.ListProviderConnections(targetOwnerContext(t))
				require.NoError(t, err)
				for _, card := range cards {
					if card.Name == name {
						return card.ID
					}
				}
				return ""
			}

			rec := add("Work")
			require.Equal(t, 303, rec.Code, rec.Body.String())
			before, err := repo.ListProviderConnections(targetOwnerContext(t))
			require.NoError(t, err)

			rec = add("Work again")
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "This account is already connected as Work.")
			after, err := repo.ListProviderConnections(targetOwnerContext(t))
			require.NoError(t, err)
			require.Len(t, after, len(before))

			account = "account-b"
			rec = add("Personal")
			require.Equal(t, 303, rec.Code, rec.Body.String())
			personal := cardID("Personal")
			require.NotEmpty(t, personal)

			account = "account-a"
			reconnect := signIn(url.Values{"provider_connection_id": {personal}})
			reconnect.Set("name", "Personal")
			rec = postForm(e, "/providers/"+personal+"/settings", reconnect)
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "This account is already connected as Work.")

			direct := signIn(url.Values{"provider_connection_id": {personal}})
			rec = postForm(e, "/providers/"+personal+"/oauth", direct)
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "This account is already connected as Work.")

			account = "account-b"
			reconnect = signIn(url.Values{"provider_connection_id": {personal}})
			reconnect.Set("name", "Personal")
			rec = postForm(e, "/providers/"+personal+"/settings", reconnect)
			require.Equal(t, 303, rec.Code, rec.Body.String())

			work, err := repo.GetProviderConnection(targetOwnerContext(t), cardID("Work"))
			require.NoError(t, err)
			cfg, err := repo.GetByID(targetOwnerContext(t), work.ConfigID)
			require.NoError(t, err)
			changed, err := repo.MarkLinkedOAuthConnectionNeedsReauthIfRevision(targetOwnerContext(t), cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider)
			require.NoError(t, err)
			require.True(t, changed)
			account = "account-a"
			rec = add("Work again")
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "Work is signed out. Reconnect Work to use this account.")

			// Explicit sign-out also keeps enough identity to reject a duplicate.
			changed, err = repo.DisconnectLinkedOAuthConnection(targetOwnerContext(t), cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider)
			require.NoError(t, err)
			require.True(t, changed)
			rec = add("Work after sign-out")
			require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())
			require.Contains(t, rec.Body.String(), "Work is signed out. Reconnect Work to use this account.")
			signedOut, err := repo.GetByID(targetOwnerContext(t), cfg.ID)
			require.NoError(t, err)
			require.Empty(t, signedOut.OAuthAccessToken)
			require.Empty(t, signedOut.OAuthRefreshToken)
			require.True(t, signedOut.OAuthNeedsReauth)
			cards, err := repo.ListProviderConnections(targetOwnerContext(t))
			require.NoError(t, err)
			require.Len(t, cards, len(before)+1) // Work and Personal, plus any built-in card.

			reconnect = signIn(url.Values{"provider_connection_id": {work.ID}})
			rec = postForm(e, "/providers/"+work.ID+"/oauth", reconnect)
			require.Equal(t, http.StatusSeeOther, rec.Code, rec.Body.String())
			reconnected, err := repo.GetByID(targetOwnerContext(t), cfg.ID)
			require.NoError(t, err)
			require.NotEmpty(t, reconnected.OAuthAccessToken)
			require.False(t, reconnected.OAuthNeedsReauth)
		})
	}
}
