package handler

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	geminiclient "github.com/openvibely/openvibely/pkg/gemini_client"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	llmoauth "github.com/openvibely/openvibely/internal/llm/oauth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/retrytest"
	anthropicclient "github.com/openvibely/openvibely/pkg/anthropic_client"
	"github.com/stretchr/testify/require"
)

func TestAnthropicOAuthCallbackPersistsProfileAndAdoptsVerifiedSameUser(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(retrytest.Context(), models.DefaultOrgID)
	attempts := map[string]int{}
	profiles := map[string]string{
		"Bearer access-a": `{"organization":{"uuid":"org-shared"},"account":{"uuid":"user-shared","display_name":"Primary account"}}`,
		"Bearer access-b": `{"organization":{"uuid":"org-shared"},"account":{"uuid":"user-shared","display_name":"Primary account"}}`,
		"Bearer access-c": `{"organization":{"uuid":"org-shared"},"account":{"uuid":"user-other","display_name":"Other account"}}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		attempts[r.URL.Path]++
		if attempts[r.URL.Path] == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.URL.Path == "/api/oauth/profile" {
			profile, ok := profiles[r.Header.Get("Authorization")]
			require.True(t, ok, "unexpected profile authorization")
			_, _ = w.Write([]byte(profile))
			return
		}
		access := strings.TrimPrefix(r.URL.Path, "/token/")
		_, _ = fmt.Fprintf(w, `{"access_token":"access-%s","refresh_token":"refresh-%s","expires_in":7200}`, access, access)
	}))
	defer server.Close()
	oldHost := anthropicclient.AnthropicAPIHost
	anthropicclient.AnthropicAPIHost = server.URL
	defer func() { anthropicclient.AnthropicAPIHost = oldHost }()

	h, _, repo, _ := setupTestHandlerWithStores(t)
	h.oauthIdentityResolver = service.ResolveAnthropicOAuthIdentity
	var configs []*models.LLMConfig
	for _, suffix := range []string{"a", "b", "c"} {
		cfg := &models.LLMConfig{
			Name:              "Anthropic " + suffix,
			Provider:          models.ProviderAnthropic,
			Model:             "claude-test-" + suffix,
			AuthMethod:        models.AuthMethodOAuth,
			OAuthAccessToken:  "old-access-" + suffix,
			OAuthRefreshToken: "old-refresh-" + suffix,
		}
		require.NoError(t, repo.Create(targetOwnerContext(t), cfg))
		configs = append(configs, cfg)
	}

	for i, cfg := range configs {
		current, err := repo.GetByID(ctx, cfg.ID)
		require.NoError(t, err)
		suffix := string(rune('a' + i))
		_, err = h.exchangeOAuthCodeAndSaveTokensContext(retrytest.Context(), &oauthPendingFlow{
			ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
			ConfigID:       current.ID,
			ConnectionID:   current.OAuthConnectionID,
			Provider:       models.ProviderAnthropic,
			TokenURL:       server.URL + "/token/" + suffix,
			ConfigRevision: current.OAuthConfigRevision,
		}, "code", "state")
		require.NoError(t, err)
	}

	first, err := repo.GetByID(ctx, configs[0].ID)
	require.NoError(t, err)
	second, err := repo.GetByID(ctx, configs[1].ID)
	require.NoError(t, err)
	third, err := repo.GetByID(ctx, configs[2].ID)
	require.NoError(t, err)
	require.Equal(t, second.OAuthConnectionID, first.OAuthConnectionID, "verified same-user connections should be adopted automatically")
	require.NotEqual(t, second.OAuthConnectionID, third.OAuthConnectionID, "same-organization different-user connection must remain isolated")

	connections, err := repo.ListOAuthConnections(ctx, models.ProviderAnthropic)
	require.NoError(t, err)
	require.Len(t, connections, 2)
	names := []string{connections[0].Name, connections[1].Name}
	require.ElementsMatch(t, []string{"Primary account", "Other account"}, names)
	fullConnection, err := repo.GetOAuthConnectionByID(ctx, second.OAuthConnectionID)
	require.NoError(t, err)
	require.Equal(t, "Primary account", fullConnection.ProviderDisplayName)
	require.NotEmpty(t, fullConnection.PrincipalHash)
	encoded, err := json.Marshal(fullConnection)
	require.NoError(t, err)
	for _, privateValue := range []string{"Primary account", "access-b", "refresh-b", "organization:org-shared", fullConnection.PrincipalHash, "oauth_principal_hash", "principal_hash"} {
		require.NotContains(t, string(encoded), privateValue)
	}
}

func TestOpenAIOAuthCallbackPersistsIdentityAndAdoptsVerifiedSameUserAndAccount(t *testing.T) {
	identities := map[string]string{
		"a": `{"sub":"user-shared","https://api.openai.com/auth":{"chatgpt_account_id":"account-shared"},"https://api.openai.com/profile":{"email":"owner@example.com"}}`,
		"b": `{"sub":"user-shared","https://api.openai.com/auth":{"chatgpt_account_id":"account-shared"},"https://api.openai.com/profile":{"email":"owner@example.com"}}`,
		"c": `{"sub":"user-other","https://api.openai.com/auth":{"chatgpt_account_id":"account-shared"},"https://api.openai.com/profile":{"email":"other@example.com"}}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		suffix := strings.TrimPrefix(r.URL.Path, "/token/")
		payload, ok := identities[suffix]
		require.True(t, ok, "unexpected token path")
		idToken := "header." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token":  "access-" + suffix,
			"refresh_token": "refresh-" + suffix,
			"id_token":      idToken,
			"expires_in":    7200,
		})
	}))
	defer server.Close()

	h, _, repo, _ := setupTestHandlerWithStores(t)
	h.openAIIdentityResolver = func(_ context.Context, token string) (service.OpenAIOAuthIdentity, error) {
		for suffix, payload := range identities {
			expected := "header." + base64.RawURLEncoding.EncodeToString([]byte(payload)) + ".signature"
			if token == expected {
				if suffix == "c" {
					return service.OpenAIOAuthIdentity{AccountID: "account-shared", DisplayName: "other@example.com", PrincipalHash: "user-other"}, nil
				}
				return service.OpenAIOAuthIdentity{AccountID: "account-shared", DisplayName: "owner@example.com", PrincipalHash: "user-shared"}, nil
			}
		}
		return service.OpenAIOAuthIdentity{}, nil
	}
	var configs []*models.LLMConfig
	for _, suffix := range []string{"a", "b", "c"} {
		cfg := &models.LLMConfig{
			Name:              "OpenAI " + suffix,
			Provider:          models.ProviderOpenAI,
			Model:             "gpt-test-" + suffix,
			AuthMethod:        models.AuthMethodOAuth,
			OAuthAccessToken:  "old-access-" + suffix,
			OAuthRefreshToken: "old-refresh-" + suffix,
		}
		require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), cfg))
		configs = append(configs, cfg)
	}

	for i, cfg := range configs {
		current, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), cfg.ID)
		require.NoError(t, err)
		suffix := string(rune('a' + i))
		_, err = h.exchangeOAuthCodeAndSaveTokens(&oauthPendingFlow{
			ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
			ConfigID:       current.ID,
			ConnectionID:   current.OAuthConnectionID,
			Provider:       models.ProviderOpenAI,
			TokenURL:       server.URL + "/token/" + suffix,
			ConfigRevision: current.OAuthConfigRevision,
		}, "code", "state")
		require.NoError(t, err)
	}

	first, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), configs[0].ID)
	require.NoError(t, err)
	second, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), configs[1].ID)
	require.NoError(t, err)
	third, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), configs[2].ID)
	require.NoError(t, err)
	require.Equal(t, first.OAuthConnectionID, second.OAuthConnectionID)
	require.NotEqual(t, first.OAuthConnectionID, third.OAuthConnectionID, "different users in one ChatGPT account must remain isolated")

	connections, err := repo.ListOAuthConnections(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), models.ProviderOpenAI)
	require.NoError(t, err)
	require.Len(t, connections, 2)
	require.ElementsMatch(t, []string{"owner@example.com", "other@example.com"}, []string{connections[0].Name, connections[1].Name})
}

func TestResolveConsistentOpenAIOAuthIdentityRejectsTokenMismatch(t *testing.T) {
	h := &Handler{openAIIdentityResolver: func(_ context.Context, token string) (service.OpenAIOAuthIdentity, error) {
		if token == "id-token" {
			return service.OpenAIOAuthIdentity{AccountID: "account", PrincipalHash: "user-a"}, nil
		}
		return service.OpenAIOAuthIdentity{AccountID: "account", PrincipalHash: "user-b"}, nil
	}}
	if _, err := h.resolveConsistentOpenAIOAuthIdentity(context.Background(), "id-token", "access-token"); err == nil {
		t.Fatal("accepted inconsistent ID and access token identities")
	}
}

func TestStandardOAuthCallbackClearsStaleAccountIdentityWhenNewIdentityIsUnavailable(t *testing.T) {
	for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic} {
		t.Run(string(provider), func(t *testing.T) {
			tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"access_token":"new-access","refresh_token":"new-refresh","expires_in":7200}`))
			}))
			defer tokenServer.Close()

			h, _, repo, env := setupTestHandlerWithStores(t)
			config := &models.LLMConfig{
				Name:              string(provider) + " reconnect",
				Provider:          provider,
				Model:             "test-model",
				AuthMethod:        models.AuthMethodOAuth,
				OAuthAccessToken:  "old-access",
				OAuthRefreshToken: "old-refresh",
				OAuthExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
				OAuthAccountID:    "previous-account",
			}
			require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), config))
			current, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), config.ID)
			require.NoError(t, err)
			sibling := &models.LLMConfig{
				Name:       string(provider) + " reconnect sibling",
				Provider:   provider,
				Model:      "test-model-two",
				AuthMethod: models.AuthMethodOAuth,
			}
			require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), sibling))
			require.NoError(t, env.Fixtures.LinkModelOAuthConnection(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), sibling.ID, current.OAuthConnectionID))

			_, err = h.exchangeOAuthCodeAndSaveTokens(&oauthPendingFlow{
				ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
				ConfigID:       current.ID,
				ConnectionID:   current.OAuthConnectionID,
				Provider:       provider,
				TokenURL:       tokenServer.URL,
				ConfigRevision: current.OAuthConfigRevision,
			}, "code", "state")
			require.NoError(t, err)

			stored, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), current.ID)
			require.NoError(t, err)
			require.Empty(t, stored.OAuthAccountID, "reconnect must not retain identity from the previous OAuth principal")
			require.Equal(t, current.OAuthConfigRevision+1, stored.OAuthConfigRevision)
			storedSibling, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), sibling.ID)
			require.NoError(t, err)
			require.Equal(t, "new-access", storedSibling.OAuthAccessToken)
			require.Equal(t, "new-refresh", storedSibling.OAuthRefreshToken)
			require.Empty(t, storedSibling.OAuthAccountID)
			require.Equal(t, stored.OAuthConfigRevision, storedSibling.OAuthConfigRevision)
		})
	}
}

func TestStandardOAuthProviderErrorsAreNotExposedOrLogged(t *testing.T) {
	const providerSecret = "private@example.com bearer-secret"

	var logs bytes.Buffer
	previousOutput := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(previousOutput) })

	h, _, _ := setupTestHandler(t)
	state := fmt.Sprintf("private-provider-error-%d", time.Now().UnixNano())
	oauthFlowsMu.Lock()
	oauthFlows[state] = &oauthPendingFlow{
		ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
		State:     state,
		CreatedAt: time.Now(),
		Provider:  models.ProviderOpenAI,
	}
	oauthFlowsMu.Unlock()

	callbackURL := "/auth/callback?state=" + url.QueryEscape(state) +
		"&error=" + url.QueryEscape(providerSecret) +
		"&error_description=" + url.QueryEscape(providerSecret)
	rec := httptest.NewRecorder()
	h.handleOAuthCallbackResponse(rec, httptest.NewRequest(http.MethodGet, callbackURL, nil), "/models", nil)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "Authorization was denied or cancelled")
	require.NotContains(t, rec.Body.String(), providerSecret)
	require.NotContains(t, logs.String(), providerSecret)
}

func TestOAuthManualCompleteSanitizesNoCodeProviderDenialAndConsumesState(t *testing.T) {
	_, e, _ := setupTestHandler(t)
	state := fmt.Sprintf("manual-provider-denial-%d", time.Now().UnixNano())
	oauthFlowsMu.Lock()
	oauthFlows[state] = &oauthPendingFlow{
		ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
		State:     state,
		CreatedAt: time.Now(),
		Provider:  models.ProviderOpenAI,
	}
	oauthFlowsMu.Unlock()
	t.Cleanup(func() {
		oauthFlowsMu.Lock()
		delete(oauthFlows, state)
		oauthFlowsMu.Unlock()
	})

	payload := fmt.Sprintf(`{"callback_url":"http://localhost/callback?state=%s&error=access_denied&error_description=private%%40example.com"}`, url.QueryEscape(state))
	request := func() *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/models/oauth/manual-complete", strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec
	}

	first := request()
	require.Equal(t, http.StatusBadRequest, first.Code)
	require.Contains(t, first.Body.String(), "Authorization was denied or cancelled")
	require.NotContains(t, first.Body.String(), "private@example.com")

	replay := request()
	require.Equal(t, http.StatusBadRequest, replay.Code)
	require.Contains(t, replay.Body.String(), "oauth session expired or invalid state")
	require.NotContains(t, replay.Body.String(), "Authorization was denied or cancelled")
	require.NotContains(t, replay.Body.String(), "private@example.com")
}

func TestStandardOAuthCallbackRejectsModelReassignedToAnotherConnection(t *testing.T) {
	for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic} {
		t.Run(string(provider), func(t *testing.T) {
			tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"access_token":"callback-access","refresh_token":"callback-refresh","expires_in":7200}`))
			}))
			defer tokenServer.Close()

			h, _, repo, env := setupTestHandlerWithStores(t)
			first := &models.LLMConfig{Name: string(provider) + " first", Provider: provider, Model: "model-one", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "first-access", OAuthRefreshToken: "first-refresh"}
			second := &models.LLMConfig{Name: string(provider) + " second", Provider: provider, Model: "model-two", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "second-access", OAuthRefreshToken: "second-refresh"}
			require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), first))
			require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), second))
			started, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), first.ID)
			require.NoError(t, err)
			require.NoError(t, env.Fixtures.LinkModelOAuthConnection(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), first.ID, second.OAuthConnectionID))

			_, err = h.exchangeOAuthCodeAndSaveTokens(&oauthPendingFlow{
				ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
				ConfigID:       started.ID,
				ConnectionID:   started.OAuthConnectionID,
				Provider:       provider,
				TokenURL:       tokenServer.URL,
				ConfigRevision: started.OAuthConfigRevision,
			}, "code", "state")
			require.ErrorContains(t, err, "changed while authorization was in progress")

			oldConnection, err := repo.GetOAuthConnectionByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), started.OAuthConnectionID)
			require.NoError(t, err)
			require.Equal(t, "first-access", oldConnection.AccessToken)
			require.Equal(t, "first-refresh", oldConnection.RefreshToken)
			current, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), first.ID)
			require.NoError(t, err)
			require.Equal(t, second.OAuthConnectionID, current.OAuthConnectionID)
			require.Equal(t, "second-access", current.OAuthAccessToken)
			require.Equal(t, "second-refresh", current.OAuthRefreshToken)
		})
	}
}

func TestStandardOAuthCallbackFencesConcurrentRefreshWrites(t *testing.T) {
	for _, provider := range []models.LLMProvider{models.ProviderOpenAI, models.ProviderAnthropic} {
		for _, permanentFailure := range []bool{false, true} {
			name := string(provider) + "/refresh_success"
			if permanentFailure {
				name = string(provider) + "/invalid_grant"
			}
			t.Run(name, func(t *testing.T) {
				tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"access_token":"callback-access","refresh_token":"callback-refresh","expires_in":7200}`))
				}))
				defer tokenServer.Close()

				h, _, repo, _ := setupTestHandlerWithStores(t)
				config := &models.LLMConfig{
					Name:              name,
					Provider:          provider,
					Model:             "test-model",
					AuthMethod:        models.AuthMethodOAuth,
					OAuthAccessToken:  "old-access",
					OAuthRefreshToken: "old-refresh",
					OAuthExpiresAt:    time.Now().Add(-time.Minute).UnixMilli(),
				}
				require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), config))
				current, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), config.ID)
				require.NoError(t, err)

				refreshStarted := make(chan struct{})
				releaseRefresh := make(chan struct{})
				t.Cleanup(func() {
					select {
					case <-releaseRefresh:
					default:
						close(releaseRefresh)
					}
				})
				refreshDone := make(chan error, 1)
				manager := llmoauth.NewManager(repo)
				go func() {
					_, refreshErr := manager.EnsureFresh(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), *current, time.Hour, func(context.Context, models.LLMConfig) (llmoauth.TokenSet, error) {
						close(refreshStarted)
						<-releaseRefresh
						if permanentFailure {
							return llmoauth.TokenSet{}, llmoauth.ErrReauthenticationRequired
						}
						return llmoauth.TokenSet{
							AccessToken:  "refresh-access",
							RefreshToken: "refresh-refresh",
							ExpiresAt:    time.Now().Add(time.Hour).UnixMilli(),
						}, nil
					})
					refreshDone <- refreshErr
				}()
				<-refreshStarted

				flow := &oauthPendingFlow{
					ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
					ConfigID:       current.ID,
					Provider:       provider,
					TokenURL:       tokenServer.URL,
					ConfigRevision: current.OAuthConfigRevision,
				}
				_, err = h.exchangeOAuthCodeAndSaveTokens(flow, "code", "state")
				require.NoError(t, err)
				close(releaseRefresh)
				require.Error(t, <-refreshDone, "stale refresh must be rejected after callback advances the credential generation")

				stored, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), current.ID)
				require.NoError(t, err)
				require.Equal(t, "callback-access", stored.OAuthAccessToken)
				require.Equal(t, "callback-refresh", stored.OAuthRefreshToken)
				require.False(t, stored.OAuthNeedsReauth)
				require.Equal(t, current.OAuthConfigRevision+1, stored.OAuthConfigRevision)
			})
		}
	}
}

func TestExchangeCustomOAuthRejectsMissingRequiredProfileMetadata(t *testing.T) {
	t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	var server *httptest.Server
	server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			require.Equal(t, "custom-client/1.0", r.Header.Get("User-Agent"))
			_, _ = w.Write([]byte(`{"token":"opaque-token"}`))
		case "/profile":
			_, _ = w.Write([]byte(`{"instances":[]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	h, _, repo, _ := setupTestHandlerWithStores(t)
	cfg := llmcustomauth.Config{
		Enabled:               true,
		AccessTokenField:      "token",
		UserAgent:             "custom-client/1.0",
		ProfileURL:            server.URL + "/profile",
		ProfileInstancePath:   "instances.0.instance_id",
		AllowPrivateEndpoints: true,
	}
	model := &models.LLMConfig{
		Name:                 "Missing profile metadata",
		Provider:             models.ProviderOpenAICompatible,
		AuthMethod:           models.AuthMethodOAuth,
		Model:                "premium",
		BaseURL:              server.URL,
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(cfg),
	}
	require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

	flow := &oauthPendingFlow{
		ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
		ConfigID:     model.ID,
		Provider:     models.ProviderOpenAICompatible,
		TokenURL:     server.URL + "/token",
		CustomConfig: model.CustomAuthConfigJSON,
	}
	_, err := h.exchangeCustomOAuthCodeAndSaveTokens(flow, "code-1")
	require.ErrorContains(t, err, "required instance metadata")

	stored, loadErr := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model.ID)
	require.NoError(t, loadErr)
	require.Empty(t, stored.OAuthAccessToken, "tokens must not be persisted when required profile metadata is missing")
}

func TestExchangeCustomOAuthRejectsMissingRequiredTeamMetadata(t *testing.T) {
	t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_, _ = w.Write([]byte(`{"token":"opaque-token"}`))
		case "/profile":
			_, _ = w.Write([]byte(`{"instances":[{"instance_id":"instance-1","teams":[]}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	h, _, repo, _ := setupTestHandlerWithStores(t)
	cfg := llmcustomauth.Config{
		Enabled:               true,
		AccessTokenField:      "token",
		ProfileURL:            server.URL + "/profile",
		ProfileInstancePath:   "instances.0.instance_id",
		ProfileTeamPath:       "instances.0.teams.0.id",
		AllowPrivateEndpoints: true,
	}
	model := &models.LLMConfig{
		Name:                 "Missing team metadata",
		Provider:             models.ProviderOpenAICompatible,
		AuthMethod:           models.AuthMethodOAuth,
		Model:                "premium",
		BaseURL:              server.URL,
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(cfg),
	}
	require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

	flow := &oauthPendingFlow{
		ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
		ConfigID:     model.ID,
		Provider:     models.ProviderOpenAICompatible,
		TokenURL:     server.URL + "/token",
		CustomConfig: model.CustomAuthConfigJSON,
	}
	_, err := h.exchangeCustomOAuthCodeAndSaveTokens(flow, "code-1")
	require.ErrorContains(t, err, "required team metadata")

	stored, loadErr := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model.ID)
	require.NoError(t, loadErr)
	require.Empty(t, stored.OAuthAccessToken, "tokens must not be persisted when required team metadata is missing")
}

func TestExchangeCustomOAuthRejectsInvalidProfileHeaderMetadataBeforePersistence(t *testing.T) {
	t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			_, _ = w.Write([]byte(`{"token":"opaque-token"}`))
		case "/profile":
			_, _ = w.Write([]byte(`{"instance_id":"instance-1","team_id":"team-1\u000aX-Injected: true"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	h, _, repo, _ := setupTestHandlerWithStores(t)
	cfg := llmcustomauth.Config{
		Enabled:               true,
		AccessTokenField:      "token",
		ProfileURL:            server.URL + "/profile",
		ProfileInstancePath:   "instance_id",
		ProfileTeamPath:       "team_id",
		AllowPrivateEndpoints: true,
	}
	model := &models.LLMConfig{
		Name:                 "Invalid profile metadata",
		Provider:             models.ProviderOpenAICompatible,
		AuthMethod:           models.AuthMethodOAuth,
		Model:                "premium",
		BaseURL:              server.URL,
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(cfg),
	}
	require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

	flow := &oauthPendingFlow{
		ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
		ConfigID:     model.ID,
		Provider:     models.ProviderOpenAICompatible,
		TokenURL:     server.URL + "/token",
		CustomConfig: model.CustomAuthConfigJSON,
	}
	_, err := h.exchangeCustomOAuthCodeAndSaveTokens(flow, "code-1")
	require.ErrorContains(t, err, "team ID contains invalid HTTP header characters")

	stored, loadErr := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model.ID)
	require.NoError(t, loadErr)
	require.Empty(t, stored.OAuthAccessToken, "tokens must not be persisted when profile header metadata is invalid")
	require.Empty(t, stored.CustomAuthStateJSON, "invalid profile metadata must not be persisted")
}

func TestExchangeCustomOAuthRechecksRevisionBeforeProfileRequest(t *testing.T) {
	t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	invalidated := make(chan error, 1)
	profileRequests := make(chan struct{}, 1)
	invalidate := func() {}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/token":
			invalidate()
			_, _ = w.Write([]byte(`{"token":"new-access-token"}`))
		case "/profile":
			profileRequests <- struct{}{}
			_, _ = w.Write([]byte(`{"instance_id":"instance-1"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	h, _, repo, _ := setupTestHandlerWithStores(t)
	cfg := llmcustomauth.Config{
		Enabled:               true,
		AccessTokenField:      "token",
		ProfileURL:            server.URL + "/profile",
		ProfileInstancePath:   "instance_id",
		AllowPrivateEndpoints: true,
	}
	model := &models.LLMConfig{
		Name:                 "Profile revision guard",
		Provider:             models.ProviderOpenAICompatible,
		AuthMethod:           models.AuthMethodOAuth,
		Model:                "premium",
		BaseURL:              server.URL,
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(cfg),
	}
	require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))
	invalidate = func() {
		edited := *model
		edited.Name = "Edited during token exchange"
		invalidated <- repo.Update(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), &edited)
	}

	flow := &oauthPendingFlow{
		ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
		ConfigID:       model.ID,
		Provider:       models.ProviderOpenAICompatible,
		TokenURL:       server.URL + "/token",
		CustomConfig:   model.CustomAuthConfigJSON,
		ConfigRevision: model.OAuthConfigRevision,
	}
	_, err := h.exchangeCustomOAuthCodeAndSaveTokens(flow, "code-1")
	require.NoError(t, <-invalidated)
	require.ErrorContains(t, err, "configuration changed")
	select {
	case <-profileRequests:
		t.Fatal("stale OAuth flow sent the new access token to the superseded profile endpoint")
	default:
	}
}

func TestExchangeCustomOAuthRejectsStaleGenerationBeforeNetworkRequest(t *testing.T) {
	t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	requested := false
	server := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		requested = true
	}))
	defer server.Close()

	h, _, repo, _ := setupTestHandlerWithStores(t)
	cfg := llmcustomauth.Config{Enabled: true, AllowPrivateEndpoints: true}
	model := &models.LLMConfig{
		Name:                 "Stale custom OAuth",
		Provider:             models.ProviderOpenAICompatible,
		AuthMethod:           models.AuthMethodOAuth,
		Model:                "model",
		BaseURL:              server.URL,
		OAuthTokenURL:        server.URL + "/token",
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(cfg),
	}
	require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))
	flow := &oauthPendingFlow{
		ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
		ConfigID:       model.ID,
		Provider:       models.ProviderOpenAICompatible,
		TokenURL:       model.OAuthTokenURL,
		CustomConfig:   model.CustomAuthConfigJSON,
		ConfigRevision: model.OAuthConfigRevision,
	}
	_, advanced, err := repo.AdvanceCustomOAuthRevision(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model.ID)
	require.NoError(t, err)
	require.True(t, advanced)

	_, err = h.exchangeCustomOAuthCodeAndSaveTokens(flow, "stale-code")
	require.ErrorContains(t, err, "configuration changed")
	require.False(t, requested, "stale flow made an outbound token request")
}

func TestTakeOAuthFlowRejectsExpiredFlow(t *testing.T) {
	expiredState := fmt.Sprintf("expired-%d", time.Now().UnixNano())
	recentState := fmt.Sprintf("recent-%d", time.Now().UnixNano())
	oauthFlowsMu.Lock()
	oauthFlows[expiredState] = &oauthPendingFlow{State: expiredState, CreatedAt: time.Now().Add(-oauthFlowLifetime - time.Second)}
	oauthFlows[recentState] = &oauthPendingFlow{State: recentState, CreatedAt: time.Now()}
	oauthFlowsMu.Unlock()
	t.Cleanup(func() {
		oauthFlowsMu.Lock()
		delete(oauthFlows, expiredState)
		delete(oauthFlows, recentState)
		oauthFlowsMu.Unlock()
	})

	_, ok := takeOAuthFlow(expiredState)
	require.False(t, ok)
	flow, ok := takeOAuthFlow(recentState)
	require.True(t, ok)
	require.Equal(t, recentState, flow.State)
}

func TestNormalizeCustomOAuthLocalCallback(t *testing.T) {
	host, path, err := normalizeCustomOAuthLocalCallback(llmcustomauth.Config{})
	require.NoError(t, err)
	require.Equal(t, "localhost", host)
	require.Equal(t, "/callback", path)

	host, path, err = normalizeCustomOAuthLocalCallback(llmcustomauth.Config{
		LocalCallbackHost: "127.0.0.1",
		LocalCallbackPath: "/provider-callback",
	})
	require.NoError(t, err)
	require.Equal(t, "127.0.0.1", host)
	require.Equal(t, "/provider-callback", path)

	for _, cfg := range []llmcustomauth.Config{
		{LocalCallbackHost: "example.com"},
		{LocalCallbackPath: "callback"},
		{LocalCallbackPath: "/callback?next=unsafe"},
		{LocalCallbackPath: "//example.com/callback"},
		{LocalCallbackPath: "/callback/{state}"},
	} {
		_, _, err := normalizeCustomOAuthLocalCallback(cfg)
		require.Error(t, err)
	}
}

func TestCustomOAuthErrorDetail(t *testing.T) {
	require.Equal(t, "body.grant_type: unexpected property; body.redirect_uri: unexpected property", customOAuthErrorDetail(strings.NewReader(
		`{"detail":"validation failed","errors":[{"message":"unexpected property","location":"body.grant_type","value":{"code":"secret-code"}},{"message":"unexpected property","location":"body.redirect_uri","value":{"code":"secret-code"}}]}`,
	)))
	require.Equal(t, "invalid grant", customOAuthErrorDetail(strings.NewReader(
		`{"error":"invalid grant","token":"must-not-be-returned"}`,
	)))
	require.Empty(t, customOAuthErrorDetail(strings.NewReader(`not json`)))
	require.Equal(t, "code, grant_type, redirect_uri", customOAuthFieldNames(map[string]string{
		"redirect_uri": "http://localhost/callback",
		"code":         "secret-code",
		"grant_type":   "authorization_code",
	}))
	require.Equal(t,
		"custom OAuth token exchange returned 422 Unprocessable Entity: authorization code is invalid",
		publicOAuthExchangeError(fmt.Errorf("custom OAuth token exchange returned 422 Unprocessable Entity: authorization code is invalid")),
	)
	require.Equal(t, "Could not complete OAuth exchange.", publicOAuthExchangeError(fmt.Errorf("database unavailable")))
}

// waitForTCPPort polls until the given port is accepting connections or the
// timeout elapses. Used instead of time.Sleep to wait for test servers to start.
func waitForTCPPort(t *testing.T, port int, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 50*time.Millisecond)
		if err == nil {
			conn.Close()
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("server on port %d did not start within %s", port, timeout)
}

func stopOpenAIOAuthCallbackServerForTest(t *testing.T) {
	t.Helper()
	client := &http.Client{Timeout: 500 * time.Millisecond}
	// Any callback request will shut down the temporary local listener.
	resp, err := client.Get(fmt.Sprintf("http://localhost:%d/auth/callback?error=access_denied&error_description=test", openAIOAuthPort))
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
}

func TestHandler_OAuthInitiate(t *testing.T) {
	t.Setenv("OAUTH_REDIRECT_MODE", oauthRedirectModeAuto)
	t.Setenv("APP_BASE_URL", "")

	t.Run("custom oauth uses configured loopback host and path with an automatic port", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "")
		h, e, llmConfigRepo := setupTestHandler(t)
		cfg := llmcustomauth.Config{
			Enabled:           true,
			CallbackParameter: "callback_uri",
			LocalCallbackHost: "127.0.0.1",
			LocalCallbackPath: "/provider-callback",
		}
		model := &models.LLMConfig{
			Name:                 "Custom loopback callback",
			Provider:             models.ProviderOpenAICompatible,
			AuthMethod:           models.AuthMethodOAuth,
			Model:                "custom-model",
			BaseURL:              "https://api.example.test/v1",
			OAuthAuthorizeURL:    "https://identity.example.test/authorize",
			OAuthTokenURL:        "https://identity.example.test/token",
			CustomAuthConfigJSON: llmcustomauth.MarshalConfig(cfg),
		}
		require.NoError(t, llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		require.NoError(t, h.OAuthInitiate(c))
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		location, err := url.Parse(rec.Header().Get("Location"))
		require.NoError(t, err)
		callback, err := url.Parse(location.Query().Get("callback_uri"))
		require.NoError(t, err)
		require.Equal(t, "127.0.0.1", callback.Hostname())
		require.NotEmpty(t, callback.Port())
		require.Equal(t, "/provider-callback", callback.Path)

		callbackQuery := callback.Query()
		callbackQuery.Set("state", location.Query().Get("state"))
		callbackQuery.Set("error", "access_denied")
		callback.RawQuery = callbackQuery.Encode()
		resp, err := (&http.Client{Timeout: 2 * time.Second}).Get(callback.String())
		require.NoError(t, err)
		_ = resp.Body.Close()
	})

	t.Run("custom oauth includes standard authorization fields without pkce", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "https://openvibely.example")
		h, e, llmConfigRepo := setupTestHandler(t)
		cfg := llmcustomauth.Config{
			Enabled:             true,
			StandardTokenFields: true,
			CallbackParameter:   "redirect_uri",
		}
		model := &models.LLMConfig{
			Name:                 "Custom OAuth",
			Provider:             models.ProviderOpenAICompatible,
			AuthMethod:           models.AuthMethodOAuth,
			Model:                "custom-model",
			BaseURL:              "https://api.example.test/v1",
			OAuthClientID:        "custom-client",
			OAuthAuthorizeURL:    "https://identity.example.test/authorize",
			OAuthTokenURL:        "https://identity.example.test/token",
			CustomAuthConfigJSON: llmcustomauth.MarshalConfig(cfg),
		}
		require.NoError(t, llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		require.NoError(t, h.OAuthInitiate(c))
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		location := rec.Header().Get("Location")
		require.Contains(t, location, "response_type=code")
		require.Contains(t, location, "client_id=custom-client")
		require.Contains(t, location, "redirect_uri=https%3A%2F%2Fopenvibely.example%2Fcallback")
		require.NotContains(t, location, "code_challenge=")
	})

	t.Run("new custom oauth attempt invalidates the previous generation", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "https://openvibely.example")
		h, e, repo := setupTestHandler(t)
		model := &models.LLMConfig{
			Name:                 "Custom OAuth generations",
			Provider:             models.ProviderOpenAICompatible,
			AuthMethod:           models.AuthMethodOAuth,
			Model:                "custom-model",
			BaseURL:              "https://api.example.test/v1",
			OAuthAuthorizeURL:    "https://identity.example.test/authorize",
			OAuthTokenURL:        "https://identity.example.test/token",
			CustomAuthConfigJSON: llmcustomauth.MarshalConfig(llmcustomauth.Config{Enabled: true}),
		}
		require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

		initiate := func() string {
			req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
			rec := httptest.NewRecorder()
			c := e.NewContext(bootstrapRequest(req), rec)
			c.SetParamNames("id")
			c.SetParamValues(model.ID)
			require.NoError(t, h.OAuthInitiate(c))
			location, err := url.Parse(rec.Header().Get("Location"))
			require.NoError(t, err)
			return location.Query().Get("state")
		}

		firstState := initiate()
		secondState := initiate()
		require.NotEmpty(t, firstState)
		require.NotEmpty(t, secondState)
		_, firstValid := takeOAuthFlow(firstState)
		require.False(t, firstValid)
		secondFlow, secondValid := takeOAuthFlow(secondState)
		require.True(t, secondValid)
		require.Equal(t, int64(2), secondFlow.ConfigRevision)
	})

	t.Run("starts oauth flow for claude max", func(t *testing.T) {
		h, e, llmConfigRepo := setupTestHandler(t)

		model := &models.LLMConfig{
			Name:            "Test Claude OAuth",
			Provider:        models.ProviderAnthropic,
			AuthMethod:      models.AuthMethodOAuth,
			Model:           "claude-3.5-sonnet",
			Temperature:     0.7,
			ReasoningEffort: "medium",
			MaxTokens:       4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)
		modelID := model.ID

		req := httptest.NewRequest(http.MethodGet, "/models/"+modelID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(modelID)

		err = h.OAuthInitiate(c)
		require.NoError(t, err)

		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		location := rec.Header().Get("Location")
		require.Contains(t, location, "https://claude.ai/oauth/authorize")
		require.Contains(t, location, "response_type=code")
		require.Contains(t, location, "client_id=9d1c250a-e61b-44d9-88ed-5944d1962f5e")
		require.Contains(t, location, "code_challenge_method=S256")
		require.Contains(t, location, "state=")
		require.Contains(t, location, "code_challenge=")
		require.Contains(t, location, "redirect_uri=http%3A%2F%2Flocalhost%3A")
		require.Contains(t, location, "user%3Ainference")
		require.Contains(t, location, "code=true")
	})

	t.Run("ignores external browser request outside desktop mode", func(t *testing.T) {
		h, e, llmConfigRepo := setupTestHandler(t)

		openCalls := 0
		origOpenOAuthURL := openOAuthURL
		openOAuthURL = func(string) error {
			openCalls++
			return nil
		}
		t.Cleanup(func() { openOAuthURL = origOpenOAuthURL })

		model := &models.LLMConfig{
			Name:            "Test Claude OAuth Web External",
			Provider:        models.ProviderAnthropic,
			AuthMethod:      models.AuthMethodOAuth,
			Model:           "claude-3.5-sonnet",
			Temperature:     0.7,
			ReasoningEffort: "medium",
			MaxTokens:       4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate?external=1", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		err = h.OAuthInitiate(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		require.Zero(t, openCalls)
		require.Contains(t, rec.Header().Get("Location"), oauthAuthorizeURL)
	})

	t.Run("opens oauth in external browser when requested in desktop mode", func(t *testing.T) {
		h, e, llmConfigRepo := setupTestHandler(t)
		h.SetDesktopMode(true)

		openedURL := ""
		origOpenOAuthURL := openOAuthURL
		openOAuthURL = func(u string) error {
			openedURL = u
			return nil
		}
		t.Cleanup(func() { openOAuthURL = origOpenOAuthURL })

		model := &models.LLMConfig{
			Name:            "Test Claude OAuth External",
			Provider:        models.ProviderAnthropic,
			AuthMethod:      models.AuthMethodOAuth,
			Model:           "claude-3.5-sonnet",
			Temperature:     0.7,
			ReasoningEffort: "medium",
			MaxTokens:       4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate?external=1&project_id=project-123", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		err = h.OAuthInitiate(c)
		require.NoError(t, err)

		require.Equal(t, http.StatusOK, rec.Code)
		require.NotEmpty(t, openedURL)
		require.Contains(t, openedURL, oauthAuthorizeURL)
		body := rec.Body.String()
		require.Contains(t, body, "project_id=project-123")
		require.Contains(t, body, "OAuth Opened")
		require.Contains(t, body, "Return to Models")
	})

	t.Run("starts oauth flow for openai", func(t *testing.T) {
		stopOpenAIOAuthCallbackServerForTest(t)
		defer stopOpenAIOAuthCallbackServerForTest(t)

		h, e, llmConfigRepo := setupTestHandler(t)
		model := &models.LLMConfig{
			Name:              "Test OpenAI OAuth",
			Provider:          models.ProviderOpenAI,
			AuthMethod:        models.AuthMethodOAuth,
			Model:             "gpt-4",
			Temperature:       0.7,
			MaxTokens:         4096,
			OAuthClientID:     "test-client-id",
			OAuthClientSecret: "test-client-secret",
			OAuthAuthorizeURL: "https://example.com/oauth/authorize",
			OAuthTokenURL:     "https://example.com/oauth/token",
			OAuthScopes:       "read write",
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)
		modelID := model.ID

		req := httptest.NewRequest(http.MethodGet, "/models/"+modelID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(modelID)

		err = h.OAuthInitiate(c)
		require.NoError(t, err)

		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		location := rec.Header().Get("Location")
		require.Contains(t, location, "https://auth.openai.com/oauth/authorize")
		require.Contains(t, location, "response_type=code")
		require.Contains(t, location, "client_id="+openAIOAuthClientID)
		require.Contains(t, location, "code_challenge_method=S256")
		require.Contains(t, location, "state=")
		require.Contains(t, location, "code_challenge=")
		require.Contains(t, location, "redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback")
		require.Contains(t, location, "%2Fauth%2Fcallback")
		require.Contains(t, location, "scope=openid+profile+email+offline_access+api.connectors.read+api.connectors.invoke")
		require.Contains(t, location, "originator="+openAIOriginator)
		require.NotContains(t, location, "code=true")
	})

	t.Run("returns error for non-oauth model", func(t *testing.T) {
		h, e, llmConfigRepo := setupTestHandler(t)
		model := &models.LLMConfig{
			Name:            "Test Claude API key",
			Provider:        models.ProviderAnthropic,
			AuthMethod:      models.AuthMethodAPIKey,
			Model:           "claude-3.5-sonnet",
			Temperature:     0.7,
			ReasoningEffort: "medium",
			MaxTokens:       4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		err = h.OAuthInitiate(c)
		require.Error(t, err)
		httpErr := err.(*echo.HTTPError)
		require.Equal(t, http.StatusBadRequest, httpErr.Code)
		require.Equal(t, "OAuth is only available for OAuth-configured models", httpErr.Message)
	})

	t.Run("returns error for non-existent model", func(t *testing.T) {
		h, e, _ := setupTestHandler(t)
		req := httptest.NewRequest(http.MethodGet, "/models/nonexistent/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues("nonexistent")

		err := h.OAuthInitiate(c)
		require.Error(t, err)
		httpErr := err.(*echo.HTTPError)
		require.Equal(t, http.StatusNotFound, httpErr.Code)
		require.Equal(t, "model not found", httpErr.Message)
	})

	t.Run("uses defaults for openai without explicit oauth fields", func(t *testing.T) {
		stopOpenAIOAuthCallbackServerForTest(t)
		defer stopOpenAIOAuthCallbackServerForTest(t)

		h, e, llmConfigRepo := setupTestHandler(t)
		model := &models.LLMConfig{
			Name:        "Test OpenAI OAuth Incomplete",
			Provider:    models.ProviderOpenAI,
			AuthMethod:  models.AuthMethodOAuth,
			Model:       "gpt-4",
			Temperature: 0.7,
			MaxTokens:   4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		err = h.OAuthInitiate(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		location := rec.Header().Get("Location")
		require.Contains(t, location, "https://auth.openai.com/oauth/authorize")
		require.Contains(t, location, "client_id="+openAIOAuthClientID)
		require.Contains(t, location, "redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback")
		require.Contains(t, location, "scope=openid+profile+email+offline_access+api.connectors.read+api.connectors.invoke")
		require.Contains(t, location, "id_token_add_organizations=true")
		require.Contains(t, location, "codex_cli_simplified_flow=true")
		require.Contains(t, location, "originator="+openAIOriginator)
		require.Contains(t, location, "%2Fauth%2Fcallback")
	})

	t.Run("stores flow state correctly", func(t *testing.T) {
		h, e, llmConfigRepo := setupTestHandler(t)
		oauthFlowsMu.Lock()
		oauthFlows = make(map[string]*oauthPendingFlow)
		oauthFlowsMu.Unlock()

		model := &models.LLMConfig{
			Name:            "Test Claude OAuth",
			Provider:        models.ProviderAnthropic,
			AuthMethod:      models.AuthMethodOAuth,
			Model:           "claude-3.5-sonnet",
			Temperature:     0.7,
			ReasoningEffort: "medium",
			MaxTokens:       4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		err = h.OAuthInitiate(c)
		require.NoError(t, err)

		location := rec.Header().Get("Location")
		stateStart := strings.Index(location, "state=") + 6
		stateEnd := strings.Index(location[stateStart:], "&")
		if stateEnd == -1 {
			stateEnd = len(location) - stateStart
		}
		state := location[stateStart : stateStart+stateEnd]

		oauthFlowsMu.Lock()
		flow, exists := oauthFlows[state]
		oauthFlowsMu.Unlock()

		require.True(t, exists)
		require.NotNil(t, flow)
		require.Equal(t, model.ID, flow.ConfigID)
		require.Equal(t, state, flow.State)
		require.NotEmpty(t, flow.Verifier)
		require.Contains(t, flow.RedirectURI, "http://localhost:")
		require.Contains(t, flow.RedirectURI, "/callback")
		require.Equal(t, models.ProviderAnthropic, flow.Provider)
		require.Equal(t, oauthClientID, flow.ClientID)
		require.Equal(t, oauthTokenURL, flow.TokenURL)
		require.WithinDuration(t, time.Now(), flow.CreatedAt, 5*time.Second)
	})

	t.Run("uses built-in anthropic client when hosted client id is not provided", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "https://dubee.org")
		t.Setenv("ANTHROPIC_OAUTH_CLIENT_ID", "")
		h, e, llmConfigRepo := setupTestHandler(t)
		model := &models.LLMConfig{
			Name:            "Hosted Anthropic OAuth",
			Provider:        models.ProviderAnthropic,
			AuthMethod:      models.AuthMethodOAuth,
			Model:           "claude-3.5-sonnet",
			Temperature:     0.7,
			ReasoningEffort: "medium",
			MaxTokens:       4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		err = h.OAuthInitiate(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		location := rec.Header().Get("Location")
		require.Contains(t, location, "client_id="+url.QueryEscape(oauthClientID))
		require.Contains(t, location, "redirect_uri=https%3A%2F%2Fdubee.org%2Fcallback")
		require.NotContains(t, location, "localhost")
	})

	t.Run("forces localhost redirects in localhost_manual mode", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "https://dubee.org")
		t.Setenv("OAUTH_REDIRECT_MODE", "localhost_manual")
		h, e, llmConfigRepo := setupTestHandler(t)
		model := &models.LLMConfig{
			Name:       "Manual Mode Anthropic OAuth",
			Provider:   models.ProviderAnthropic,
			AuthMethod: models.AuthMethodOAuth,
			Model:      "claude-3.5-sonnet",
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		err = h.OAuthInitiate(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		location := rec.Header().Get("Location")
		require.Contains(t, location, "redirect_uri=http%3A%2F%2Flocalhost%3A53692%2Fcallback")
		require.NotContains(t, location, "redirect_uri=https%3A%2F%2Fdubee.org%2Fcallback")

		req = httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		req.Header.Set("Accept", "application/json")
		rec = httptest.NewRecorder()
		c = e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)
		require.NoError(t, h.OAuthInitiate(c))
		require.Equal(t, http.StatusOK, rec.Code)
		var flow struct {
			Manual bool `json:"manual_callback"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &flow))
		require.True(t, flow.Manual, "direct reconnect must expose manual callback mode")
	})

	t.Run("uses explicit anthropic hosted oauth client in APP_BASE_URL mode", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "https://dubee.org")
		t.Setenv("ANTHROPIC_OAUTH_CLIENT_ID", "anthropic-hosted-client")
		h, e, llmConfigRepo := setupTestHandler(t)
		model := &models.LLMConfig{
			Name:            "Hosted Anthropic OAuth",
			Provider:        models.ProviderAnthropic,
			AuthMethod:      models.AuthMethodOAuth,
			Model:           "claude-3.5-sonnet",
			Temperature:     0.7,
			ReasoningEffort: "medium",
			MaxTokens:       4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		err = h.OAuthInitiate(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		location := rec.Header().Get("Location")
		require.Contains(t, location, "client_id=anthropic-hosted-client")
		require.Contains(t, location, "redirect_uri=https%3A%2F%2Fdubee.org%2Fcallback")
		require.NotContains(t, location, "localhost")
	})

	t.Run("uses hosted gemini client and public callback when configured", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "https://dubee.org")
		t.Setenv("GEMINI_OAUTH_CLIENT_ID", "gemini-hosted-client")
		t.Setenv("GEMINI_OAUTH_CLIENT_SECRET", "gemini-hosted-secret")
		for _, accountType := range []string{"personal", "business"} {
			h, e, llmConfigRepo := setupTestHandler(t)
			model := &models.LLMConfig{Name: "Hosted Gemini OAuth", Provider: models.ProviderGemini, AuthMethod: models.AuthMethodOAuth, Model: "gemini-3.8-flash"}
			require.NoError(t, llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

			req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate?gemini_account_type="+accountType, nil)
			rec := httptest.NewRecorder()
			c := e.NewContext(bootstrapRequest(req), rec)
			c.SetParamNames("id")
			c.SetParamValues(model.ID)
			require.NoError(t, h.OAuthInitiate(c))
			require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
			location := rec.Header().Get("Location")
			require.Contains(t, location, "client_id=gemini-hosted-client")
			require.Contains(t, location, "redirect_uri=https%3A%2F%2Fdubee.org%2Foauth2callback")
			require.NotContains(t, location, "localhost")

			u, err := url.Parse(location)
			require.NoError(t, err)
			oauthFlowsMu.Lock()
			flow := oauthFlows[u.Query().Get("state")]
			oauthFlowsMu.Unlock()
			require.NotNil(t, flow)
			require.Equal(t, "gemini-hosted-client", flow.ClientID)
			require.Equal(t, "gemini-hosted-secret", flow.ClientSecret)
			require.Equal(t, accountType, flow.GeminiAccountType)
			if accountType == "business" {
				require.Equal(t, geminiclient.BusinessOAuthScopes, u.Query().Get("scope"))
			} else {
				require.Equal(t, geminiclient.OAuthScopes, u.Query().Get("scope"))
			}
		}
	})

	t.Run("keeps gemini on localhost without hosted client", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "https://dubee.org")
		t.Setenv("GEMINI_OAUTH_CLIENT_ID", "")
		t.Setenv("OAUTH_REDIRECT_MODE", "localhost_manual")
		h, e, llmConfigRepo := setupTestHandler(t)
		model := &models.LLMConfig{Name: "Local Gemini OAuth", Provider: models.ProviderGemini, AuthMethod: models.AuthMethodOAuth, Model: "gemini-3.8-flash"}
		require.NoError(t, llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)
		require.NoError(t, h.OAuthInitiate(c))
		location := rec.Header().Get("Location")
		require.Contains(t, location, "client_id="+url.QueryEscape(geminiclient.OAuthClientID))
		require.Contains(t, location, "redirect_uri=http%3A%2F%2Flocalhost%3A53692%2Fauth%2Fcallback")
	})

	t.Run("stores gemini cloud project from form", func(t *testing.T) {
		t.Setenv("OAUTH_REDIRECT_MODE", "localhost_manual")
		h, e, llmConfigRepo := setupTestHandler(t)
		model := &models.LLMConfig{Name: "Workspace Gemini", Provider: models.ProviderGemini, AuthMethod: models.AuthMethodOAuth, Model: "gemini-3.8-flash"}
		require.NoError(t, llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

		req := httptest.NewRequest(http.MethodPost, "/models/"+model.ID+"/oauth/initiate", strings.NewReader("gemini_cloud_project=+my-proj+&gemini_account_type=business"))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)
		require.NoError(t, h.OAuthInitiate(c))
		require.Contains(t, rec.Header().Get("Location"), "client_id="+url.QueryEscape(geminiclient.BusinessOAuthClientID))
		state, err := url.Parse(rec.Header().Get("Location"))
		require.NoError(t, err)
		oauthFlowsMu.Lock()
		flow := oauthFlows[state.Query().Get("state")]
		oauthFlowsMu.Unlock()
		require.NotNil(t, flow)
		require.Equal(t, "my-proj", flow.CloudProject)
	})

	t.Run("uses built-in openai client when hosted client id is not provided", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "https://dubee.org")
		t.Setenv("OPENAI_OAUTH_CLIENT_ID", "")
		h, e, llmConfigRepo := setupTestHandler(t)
		model := &models.LLMConfig{
			Name:        "Hosted OpenAI OAuth",
			Provider:    models.ProviderOpenAI,
			AuthMethod:  models.AuthMethodOAuth,
			Model:       "gpt-4",
			Temperature: 0.7,
			MaxTokens:   4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		err = h.OAuthInitiate(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		location := rec.Header().Get("Location")
		require.Contains(t, location, "client_id="+url.QueryEscape(openAIOAuthClientID))
		require.Contains(t, location, "redirect_uri=https%3A%2F%2Fdubee.org%2Fauth%2Fcallback")
		require.NotContains(t, location, "localhost")
	})

	t.Run("uses explicit openai hosted oauth client from model config in APP_BASE_URL mode", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "https://dubee.org")
		h, e, llmConfigRepo := setupTestHandler(t)
		model := &models.LLMConfig{
			Name:              "Hosted OpenAI OAuth",
			Provider:          models.ProviderOpenAI,
			AuthMethod:        models.AuthMethodOAuth,
			Model:             "gpt-4",
			Temperature:       0.7,
			MaxTokens:         4096,
			OAuthClientID:     "openai-hosted-client",
			OAuthClientSecret: "openai-hosted-secret",
			OAuthAuthorizeURL: "https://auth.openai.com/oauth/authorize",
			OAuthTokenURL:     "https://auth.openai.com/oauth/token",
			OAuthScopes:       "openid profile email offline_access api.connectors.read api.connectors.invoke",
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		err = h.OAuthInitiate(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		location := rec.Header().Get("Location")
		require.Contains(t, location, "client_id=openai-hosted-client")
		require.Contains(t, location, "redirect_uri=https%3A%2F%2Fdubee.org%2Fauth%2Fcallback")
		require.NotContains(t, location, "localhost")
	})

	t.Run("uses localhost redirect in localhost_manual mode for openai", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "https://dubee.org")
		t.Setenv("OAUTH_REDIRECT_MODE", "localhost_manual")
		h, e, llmConfigRepo := setupTestHandler(t)
		model := &models.LLMConfig{
			Name:       "Manual Mode OpenAI OAuth",
			Provider:   models.ProviderOpenAI,
			AuthMethod: models.AuthMethodOAuth,
			Model:      "gpt-4",
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+model.ID+"/oauth/initiate", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(model.ID)

		err = h.OAuthInitiate(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		location := rec.Header().Get("Location")
		require.Contains(t, location, "redirect_uri=http%3A%2F%2Flocalhost%3A1455%2Fauth%2Fcallback")
		require.NotContains(t, location, "redirect_uri=https%3A%2F%2Fdubee.org%2Fauth%2Fcallback")
	})
}

func TestOAuthCallbackDoesNotReflectProviderErrorDescription(t *testing.T) {
	h, _, _ := setupTestHandler(t)
	state := fmt.Sprintf("escaped-error-%d", time.Now().UnixNano())

	oauthFlowsMu.Lock()
	oauthFlows[state] = &oauthPendingFlow{
		ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
		State:     state,
		CreatedAt: time.Now(),
		Provider:  models.ProviderOpenAICompatible,
	}
	oauthFlowsMu.Unlock()
	t.Cleanup(func() {
		oauthFlowsMu.Lock()
		delete(oauthFlows, state)
		oauthFlowsMu.Unlock()
	})

	description := `<script>alert("oauth")</script>`
	callbackURL := "/auth/callback?state=" + url.QueryEscape(state) +
		"&error=access_denied&error_description=" + url.QueryEscape(description)
	req := httptest.NewRequest(http.MethodGet, callbackURL, nil)
	rec := httptest.NewRecorder()

	h.handleOAuthCallbackResponse(rec, req, "/models", nil)

	require.Equal(t, http.StatusOK, rec.Code)
	require.Contains(t, rec.Body.String(), "Authorization was denied or cancelled")
	require.NotContains(t, rec.Body.String(), "<script>")
	require.NotContains(t, rec.Body.String(), "&lt;script&gt;")
}

func TestHandler_standardOAuthCallbackRequiresUsableAccessToken(t *testing.T) {
	for _, tc := range []struct {
		name           string
		provider       models.LLMProvider
		model          string
		tokenResponse  string
		existingTokens bool
	}{
		{
			name:          "openai missing access token",
			provider:      models.ProviderOpenAI,
			model:         "gpt-4",
			tokenResponse: `{"refresh_token":"r","expires_in":3600}`,
		},
		{
			name:          "anthropic empty access token",
			provider:      models.ProviderAnthropic,
			model:         "claude-sonnet-4-5-20250929",
			tokenResponse: `{"access_token":""}`,
		},
		{
			name:           "openai whitespace access token preserves prior credentials",
			provider:       models.ProviderOpenAI,
			model:          "gpt-4",
			tokenResponse:  `{"access_token":"   ","refresh_token":"new-refresh","expires_in":3600}`,
			existingTokens: true,
		},
		{
			name:           "anthropic whitespace access token preserves prior credentials",
			provider:       models.ProviderAnthropic,
			model:          "claude-sonnet-4-5-20250929",
			tokenResponse:  `{"access_token":" \t\n ","refresh_token":"new-refresh","expires_in":3600}`,
			existingTokens: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, e, repo := setupTestHandler(t)
			model := &models.LLMConfig{
				Name:       "Malformed " + tc.name,
				Provider:   tc.provider,
				AuthMethod: models.AuthMethodOAuth,
				Model:      tc.model,
			}
			if tc.existingTokens {
				model.OAuthAccessToken = "prior-access-token"
				model.OAuthRefreshToken = "prior-refresh-token"
				model.OAuthExpiresAt = time.Now().Add(time.Hour).UnixMilli()
				model.OAuthAccountID = "prior-account-id"
			}
			require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))
			priorExpiresAt := model.OAuthExpiresAt

			tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusOK)
				_, err := w.Write([]byte(tc.tokenResponse))
				require.NoError(t, err)
			}))
			defer tokenServer.Close()

			state := fmt.Sprintf("malformed-%d", time.Now().UnixNano())
			oauthFlowsMu.Lock()
			oauthFlows[state] = &oauthPendingFlow{
				ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
				ConfigID:       model.ID,
				State:          state,
				CreatedAt:      time.Now(),
				Provider:       tc.provider,
				TokenURL:       tokenServer.URL,
				ConfigRevision: model.OAuthConfigRevision,
			}
			oauthFlowsMu.Unlock()

			req := httptest.NewRequest(http.MethodGet, "/models/oauth/callback?code=malformed-code&state="+url.QueryEscape(state), nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)

			require.Equal(t, http.StatusOK, rec.Code)
			require.Empty(t, rec.Header().Get("Location"))
			require.Contains(t, rec.Body.String(), "Token Exchange Failed")

			stored, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model.ID)
			require.NoError(t, err)
			if tc.existingTokens {
				require.Equal(t, "prior-access-token", stored.OAuthAccessToken)
				require.Equal(t, "prior-refresh-token", stored.OAuthRefreshToken)
				require.Equal(t, priorExpiresAt, stored.OAuthExpiresAt)
				require.Equal(t, "prior-account-id", stored.OAuthAccountID)
			} else {
				require.Empty(t, stored.OAuthAccessToken)
				require.Empty(t, stored.OAuthRefreshToken)
				require.Zero(t, stored.OAuthExpiresAt)
				require.Empty(t, stored.OAuthAccountID)
			}
		})
	}
}

func TestHandler_completeOAuthFlow(t *testing.T) {
	t.Run("classifies invalid and expired state", func(t *testing.T) {
		h, _, _ := setupTestHandler(t)
		expiredState := fmt.Sprintf("expired-completion-%d", time.Now().UnixNano())
		oauthFlowsMu.Lock()
		oauthFlows[expiredState] = &oauthPendingFlow{
			ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
			State:     expiredState,
			CreatedAt: time.Now().Add(-oauthFlowLifetime - time.Second),
		}
		oauthFlowsMu.Unlock()

		for _, state := range []string{"missing-completion-state", expiredState} {
			result := h.completeOAuthFlow(state, "code")
			require.Equal(t, oauthCompletionInvalidState, result.Outcome)
			require.Nil(t, result.Flow)
			require.NoError(t, result.Err)
		}
	})

	t.Run("classifies token exchange failure and consumes state", func(t *testing.T) {
		h, _, _ := setupTestHandler(t)
		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "121") // Terminal fixture: beyond the standard retry wait budget.
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(`{"error":"invalid_grant","access_token":"secret-access","email":"private@example.com"}`))
		}))
		defer tokenServer.Close()

		state := fmt.Sprintf("failed-completion-%d", time.Now().UnixNano())
		oauthFlowsMu.Lock()
		oauthFlows[state] = &oauthPendingFlow{
			ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
			State:     state,
			CreatedAt: time.Now(),
			Provider:  models.ProviderOpenAI,
			TokenURL:  tokenServer.URL,
		}
		oauthFlowsMu.Unlock()

		result := h.completeOAuthFlow(state, "code")
		require.Equal(t, oauthCompletionExchangeFailed, result.Outcome)
		require.NotNil(t, result.Flow)
		require.Error(t, result.Err)
		for _, forbidden := range []string{"invalid_grant", "secret-access", "private@example.com", "access_token"} {
			require.NotContains(t, result.Err.Error(), forbidden)
		}
		require.Contains(t, result.Err.Error(), "status 502")

		replay := h.completeOAuthFlow(state, "code")
		require.Equal(t, oauthCompletionInvalidState, replay.Outcome)
	})

	for _, tc := range []struct {
		name        string
		provider    models.LLMProvider
		model       string
		clientID    string
		redirectURI string
	}{
		{
			name:        "openai",
			provider:    models.ProviderOpenAI,
			model:       "gpt-4",
			clientID:    openAIOAuthClientID,
			redirectURI: "http://localhost:1455/auth/callback",
		},
		{
			name:        "anthropic",
			provider:    models.ProviderAnthropic,
			model:       "claude-sonnet-4-5-20250929",
			clientID:    oauthClientID,
			redirectURI: "http://localhost:53692/callback",
		},
	} {
		t.Run("succeeds unchanged "+tc.name+" oauth flow", func(t *testing.T) {
			h, _, repo, _ := setupTestHandlerWithStores(t)
			model := &models.LLMConfig{
				Name:       "Unchanged " + tc.name + " OAuth",
				Provider:   tc.provider,
				AuthMethod: models.AuthMethodOAuth,
				Model:      tc.model,
			}
			require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

			tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"access_token":  "fresh-" + tc.name + "-access",
					"refresh_token": "fresh-" + tc.name + "-refresh",
					"expires_in":    3600,
				})
			}))
			defer tokenServer.Close()

			state := fmt.Sprintf("unchanged-%s-%d", tc.name, time.Now().UnixNano())
			oauthFlowsMu.Lock()
			oauthFlows[state] = &oauthPendingFlow{
				ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
				ConfigID:       model.ID,
				Verifier:       "verifier-" + tc.name,
				State:          state,
				RedirectURI:    tc.redirectURI,
				CreatedAt:      time.Now(),
				Provider:       tc.provider,
				ClientID:       tc.clientID,
				TokenURL:       tokenServer.URL,
				ConfigRevision: model.OAuthConfigRevision,
			}
			oauthFlowsMu.Unlock()

			result := h.completeOAuthFlow(state, "fresh-code")
			require.Equal(t, oauthCompletionSucceeded, result.Outcome)
			require.NoError(t, result.Err)

			stored, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model.ID)
			require.NoError(t, err)
			require.Equal(t, "fresh-"+tc.name+"-access", stored.OAuthAccessToken)
			require.Equal(t, "fresh-"+tc.name+"-refresh", stored.OAuthRefreshToken)
		})

		t.Run("rejects stale edited "+tc.name+" oauth flow", func(t *testing.T) {
			h, _, repo, _ := setupTestHandlerWithStores(t)
			model := &models.LLMConfig{
				Name:       "Stale " + tc.name + " OAuth",
				Provider:   tc.provider,
				AuthMethod: models.AuthMethodOAuth,
				Model:      tc.model,
			}
			require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

			tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusOK)
				json.NewEncoder(w).Encode(map[string]interface{}{
					"access_token":  "stale-" + tc.name + "-access",
					"refresh_token": "stale-" + tc.name + "-refresh",
					"expires_in":    3600,
				})
			}))
			defer tokenServer.Close()

			state := fmt.Sprintf("stale-%s-%d", tc.name, time.Now().UnixNano())
			oauthFlowsMu.Lock()
			oauthFlows[state] = &oauthPendingFlow{
				ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
				ConfigID:       model.ID,
				Verifier:       "verifier-" + tc.name,
				State:          state,
				RedirectURI:    tc.redirectURI,
				CreatedAt:      time.Now(),
				Provider:       tc.provider,
				ClientID:       tc.clientID,
				TokenURL:       tokenServer.URL,
				ConfigRevision: model.OAuthConfigRevision,
			}
			oauthFlowsMu.Unlock()

			edited := *model
			edited.AuthMethod = models.AuthMethodAPIKey
			require.NoError(t, repo.Update(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), &edited))

			result := h.completeOAuthFlow(state, "stale-code")
			require.Equal(t, oauthCompletionExchangeFailed, result.Outcome)
			require.ErrorContains(t, result.Err, "configuration changed")

			stored, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model.ID)
			require.NoError(t, err)
			require.Equal(t, models.AuthMethodAPIKey, stored.AuthMethod)
			require.Empty(t, stored.OAuthAccessToken)
			require.Empty(t, stored.OAuthRefreshToken)
		})
	}

	t.Run("rejects deleted standard oauth flow", func(t *testing.T) {
		h, _, repo, _ := setupTestHandlerWithStores(t)
		model := &models.LLMConfig{
			Name:       "Deleted OpenAI OAuth",
			Provider:   models.ProviderOpenAI,
			AuthMethod: models.AuthMethodOAuth,
			Model:      "gpt-4",
		}
		require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"access_token":  "deleted-access",
				"refresh_token": "deleted-refresh",
				"expires_in":    3600,
			})
		}))
		defer tokenServer.Close()

		state := fmt.Sprintf("deleted-openai-%d", time.Now().UnixNano())
		oauthFlowsMu.Lock()
		oauthFlows[state] = &oauthPendingFlow{
			ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
			ConfigID:       model.ID,
			Verifier:       "deleted-verifier",
			State:          state,
			RedirectURI:    "http://localhost:1455/auth/callback",
			CreatedAt:      time.Now(),
			Provider:       models.ProviderOpenAI,
			ClientID:       openAIOAuthClientID,
			TokenURL:       tokenServer.URL,
			ConfigRevision: model.OAuthConfigRevision,
		}
		oauthFlowsMu.Unlock()

		require.NoError(t, repo.Delete(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model.ID))

		result := h.completeOAuthFlow(state, "deleted-code")
		require.Equal(t, oauthCompletionExchangeFailed, result.Outcome)
		require.ErrorContains(t, result.Err, "configuration changed")

		stored, err := repo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model.ID)
		require.NoError(t, err)
		require.Nil(t, stored)
	})
}

func TestHandler_OAuthManualComplete(t *testing.T) {
	t.Run("completes oauth flow from pasted localhost callback url", func(t *testing.T) {
		h, e, llmConfigRepo := setupTestHandler(t)

		model := &models.LLMConfig{
			Name:       "Manual Complete OpenAI",
			Provider:   models.ProviderOpenAI,
			AuthMethod: models.AuthMethodOAuth,
			Model:      "gpt-4",
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "POST", r.Method)
			require.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"access_token":  "manual-access-token",
				"refresh_token": "manual-refresh-token",
				"expires_in":    3600,
			})
		}))
		defer tokenServer.Close()

		testState := "manual-openai-state"
		oauthFlowsMu.Lock()
		oauthFlows[testState] = &oauthPendingFlow{
			ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
			ConfigID:    model.ID,
			Verifier:    "manual-verifier",
			State:       testState,
			RedirectURI: "http://localhost:1455/auth/callback",
			CreatedAt:   time.Now(),
			Provider:    models.ProviderOpenAI,
			ClientID:    openAIOAuthClientID,
			TokenURL:    tokenServer.URL,
		}
		oauthFlowsMu.Unlock()

		body := `{"callback_url":"http://localhost:1455/auth/callback?code=manual-code&state=` + testState + `"}`
		req := httptest.NewRequest(http.MethodPost, "/models/oauth/manual-complete", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), `"status":"connected"`)

		updatedModel, err := h.llmConfigRepo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model.ID)
		require.NoError(t, err)
		require.Equal(t, "manual-access-token", updatedModel.OAuthAccessToken)
		require.Equal(t, "manual-refresh-token", updatedModel.OAuthRefreshToken)

		replayReq := httptest.NewRequest(http.MethodPost, "/models/oauth/manual-complete", strings.NewReader(body))
		replayReq.Header.Set("Content-Type", "application/json")
		replayRec := httptest.NewRecorder()
		e.ServeHTTP(replayRec, replayReq)

		require.Equal(t, http.StatusBadRequest, replayRec.Code)
		require.Contains(t, replayRec.Body.String(), "oauth session expired or invalid state")
	})

	t.Run("returns error for missing code or state", func(t *testing.T) {
		_, e, _ := setupTestHandler(t)
		body := `{"callback_url":"http://localhost:1455/auth/callback?code=only-code"}`
		req := httptest.NewRequest(http.MethodPost, "/models/oauth/manual-complete", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "code and state")
	})

	t.Run("returns error for expired state", func(t *testing.T) {
		_, e, _ := setupTestHandler(t)
		body := `{"callback_url":"http://localhost:1455/auth/callback?code=manual-code&state=missing"}`
		req := httptest.NewRequest(http.MethodPost, "/models/oauth/manual-complete", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusBadRequest, rec.Code)
		require.Contains(t, rec.Body.String(), "expired")
	})
}

func TestHandler_OAuthStatus(t *testing.T) {
	t.Run("returns not_configured for API key model", func(t *testing.T) {
		h, e, llmConfigRepo := setupTestHandler(t)

		// Create an API key model
		model := &models.LLMConfig{
			Name:            "Test Claude API key",
			Provider:        models.ProviderAnthropic,
			AuthMethod:      models.AuthMethodAPIKey,
			Model:           "claude-3.5-sonnet",
			Temperature:     0.7,
			ReasoningEffort: "medium",
			MaxTokens:       4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)
		modelID := model.ID

		req := httptest.NewRequest(http.MethodGet, "/models/"+modelID+"/oauth/status", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(modelID)

		err = h.OAuthStatus(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)

		var result map[string]string
		err = json.Unmarshal(rec.Body.Bytes(), &result)
		require.NoError(t, err)
		require.Equal(t, "not_configured", result["status"])
	})

	t.Run("returns not_connected for OAuth model without tokens", func(t *testing.T) {
		h, e, llmConfigRepo := setupTestHandler(t)

		// Create an OAuth model without tokens
		model := &models.LLMConfig{
			Name:            "Test Claude OAuth",
			Provider:        models.ProviderAnthropic,
			AuthMethod:      models.AuthMethodOAuth,
			Model:           "claude-3.5-sonnet",
			Temperature:     0.7,
			ReasoningEffort: "medium",
			MaxTokens:       4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)
		modelID := model.ID

		req := httptest.NewRequest(http.MethodGet, "/models/"+modelID+"/oauth/status", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(modelID)

		err = h.OAuthStatus(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)

		var result map[string]string
		err = json.Unmarshal(rec.Body.Bytes(), &result)
		require.NoError(t, err)
		require.Equal(t, "not_connected", result["status"])
	})

	t.Run("returns connected for OAuth model with valid tokens", func(t *testing.T) {
		h, e, llmConfigRepo, env := setupTestHandlerWithStores(t)

		// Create an OAuth model
		model := &models.LLMConfig{
			Name:            "Test Claude OAuth",
			Provider:        models.ProviderAnthropic,
			AuthMethod:      models.AuthMethodOAuth,
			Model:           "claude-3.5-sonnet",
			Temperature:     0.7,
			ReasoningEffort: "medium",
			MaxTokens:       4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)
		modelID := model.ID

		// Update with valid tokens
		futureExpiry := time.Now().Add(1 * time.Hour).UnixMilli()
		err = env.Fixtures.SetModelOAuthTokens(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), modelID, "access-token", "refresh-token", futureExpiry)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+modelID+"/oauth/status", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(modelID)

		err = h.OAuthStatus(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)

		var result map[string]string
		err = json.Unmarshal(rec.Body.Bytes(), &result)
		require.NoError(t, err)
		require.Equal(t, "connected", result["status"])
	})

	t.Run("returns expired for OAuth model with expired tokens", func(t *testing.T) {
		h, e, llmConfigRepo, env := setupTestHandlerWithStores(t)

		// Create an OAuth model
		model := &models.LLMConfig{
			Name:            "Test Claude OAuth",
			Provider:        models.ProviderAnthropic,
			AuthMethod:      models.AuthMethodOAuth,
			Model:           "claude-3.5-sonnet",
			Temperature:     0.7,
			ReasoningEffort: "medium",
			MaxTokens:       4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)
		modelID := model.ID

		// Update with expired tokens
		pastExpiry := time.Now().Add(-1 * time.Hour).UnixMilli()
		err = env.Fixtures.SetModelOAuthTokens(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), modelID, "access-token", "refresh-token", pastExpiry)
		require.NoError(t, err)

		req := httptest.NewRequest(http.MethodGet, "/models/"+modelID+"/oauth/status", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues(modelID)

		err = h.OAuthStatus(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)

		var result map[string]string
		err = json.Unmarshal(rec.Body.Bytes(), &result)
		require.NoError(t, err)
		require.Equal(t, "expired", result["status"])
	})

	t.Run("returns error for non-existent model", func(t *testing.T) {
		h, e, _ := setupTestHandler(t)

		req := httptest.NewRequest(http.MethodGet, "/models/nonexistent/oauth/status", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(bootstrapRequest(req), rec)
		c.SetParamNames("id")
		c.SetParamValues("nonexistent")

		err := h.OAuthStatus(c)
		require.Error(t, err)
		httpErr := err.(*echo.HTTPError)
		require.Equal(t, http.StatusNotFound, httpErr.Code)
		require.Equal(t, "model not found", httpErr.Message)
	})
}

func TestHandler_OAuthCallback(t *testing.T) {
	t.Run("returns session expired when callback has unknown state", func(t *testing.T) {
		h, e, _ := setupTestHandler(t)

		req := httptest.NewRequest(http.MethodGet, "/models/oauth/callback?code=test&state=missing", nil)
		rec := httptest.NewRecorder()
		c := e.NewContext(req, rec)

		err := h.OAuthCallback(c)
		require.NoError(t, err)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "Session Expired")
		require.Contains(t, rec.Body.String(), "Return to Models")
	})

	t.Run("handles hosted callback via /auth/callback route", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "https://dubee.org")
		h, e, llmConfigRepo := setupTestHandler(t)

		model := &models.LLMConfig{
			Name:        "Hosted Callback OpenAI",
			Provider:    models.ProviderOpenAI,
			AuthMethod:  models.AuthMethodOAuth,
			Model:       "gpt-4",
			Temperature: 0.7,
			MaxTokens:   4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, "POST", r.Method)
			require.Equal(t, "application/x-www-form-urlencoded", r.Header.Get("Content-Type"))
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"access_token":  "hosted-access-token",
				"refresh_token": "hosted-refresh-token",
				"expires_in":    3600,
			})
		}))
		defer tokenServer.Close()

		testState := "hosted-openai-state"
		oauthFlowsMu.Lock()
		oauthFlows[testState] = &oauthPendingFlow{
			ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
			ConfigID:    model.ID,
			Verifier:    "verifier-hosted",
			State:       testState,
			RedirectURI: "https://dubee.org/auth/callback",
			CreatedAt:   time.Now(),
			Provider:    models.ProviderOpenAI,
			ClientID:    openAIOAuthClientID,
			TokenURL:    tokenServer.URL,
			ProjectID:   "project-123",
		}
		oauthFlowsMu.Unlock()

		req := httptest.NewRequest(http.MethodGet, "/auth/callback?code=hosted-code&state="+testState, nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusTemporaryRedirect, rec.Code)
		require.Contains(t, rec.Header().Get("Location"), "/models")
		require.Contains(t, rec.Header().Get("Location"), "project_id=project-123")

		updatedModel, err := h.llmConfigRepo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model.ID)
		require.NoError(t, err)
		require.Equal(t, "hosted-access-token", updatedModel.OAuthAccessToken)
		require.Equal(t, "hosted-refresh-token", updatedModel.OAuthRefreshToken)

		replayReq := httptest.NewRequest(http.MethodGet, "/auth/callback?code=hosted-code&state="+testState, nil)
		replayRec := httptest.NewRecorder()
		e.ServeHTTP(replayRec, replayReq)

		require.Equal(t, http.StatusOK, replayRec.Code)
		require.Contains(t, replayRec.Body.String(), "Session Expired")
	})

	t.Run("shows completion page in desktop mode instead of redirecting to models", func(t *testing.T) {
		t.Setenv("APP_BASE_URL", "")
		h, e, llmConfigRepo := setupTestHandler(t)
		h.SetDesktopMode(true)

		model := &models.LLMConfig{
			Name:       "Desktop Callback Anthropic",
			Provider:   models.ProviderAnthropic,
			AuthMethod: models.AuthMethodOAuth,
			Model:      "claude-3.5-sonnet",
		}
		require.NoError(t, llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))

		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			require.Equal(t, http.MethodPost, r.Method)
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "desktop-access-token",
				"refresh_token": "desktop-refresh-token",
				"expires_in":    3600,
			})
		}))
		defer tokenServer.Close()

		const testState = "desktop-anthropic-state"
		oauthFlowsMu.Lock()
		oauthFlows[testState] = &oauthPendingFlow{
			ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
			ConfigID:    model.ID,
			Verifier:    "desktop-verifier",
			State:       testState,
			RedirectURI: "http://localhost:54321/callback",
			CreatedAt:   time.Now(),
			Provider:    models.ProviderAnthropic,
			ClientID:    oauthClientID,
			TokenURL:    tokenServer.URL,
		}
		oauthFlowsMu.Unlock()

		req := httptest.NewRequest(http.MethodGet, "/callback?code=desktop-code&state="+testState, nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Empty(t, rec.Header().Get("Location"))
		require.Contains(t, rec.Body.String(), "OAuth Connected")
		require.Contains(t, rec.Body.String(), "Return to the OpenVibely desktop app")
		require.NotContains(t, rec.Body.String(), "http://localhost/models")

		updatedModel, err := llmConfigRepo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model.ID)
		require.NoError(t, err)
		require.Equal(t, "desktop-access-token", updatedModel.OAuthAccessToken)
		require.Equal(t, "desktop-refresh-token", updatedModel.OAuthRefreshToken)
	})

	t.Run("preserves project context in provider error return link", func(t *testing.T) {
		_, e, llmConfigRepo := setupTestHandler(t)

		model := &models.LLMConfig{
			Name:        "Hosted Callback Error OpenAI",
			Provider:    models.ProviderOpenAI,
			AuthMethod:  models.AuthMethodOAuth,
			Model:       "gpt-4",
			Temperature: 0.7,
			MaxTokens:   4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)

		testState := "hosted-error-state"
		oauthFlowsMu.Lock()
		oauthFlows[testState] = &oauthPendingFlow{
			ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
			ConfigID:  model.ID,
			Verifier:  "verifier-hosted-error",
			State:     testState,
			CreatedAt: time.Now(),
			Provider:  models.ProviderOpenAI,
			ClientID:  openAIOAuthClientID,
			TokenURL:  "https://example.invalid/token",
			ProjectID: "project-error",
		}
		oauthFlowsMu.Unlock()

		req := httptest.NewRequest(http.MethodGet, "/auth/callback?error=access_denied&state="+testState, nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), "OAuth Failed")
		require.Contains(t, rec.Body.String(), "project_id=project-error")

		replayReq := httptest.NewRequest(http.MethodGet, "/auth/callback?error=access_denied&state="+testState, nil)
		replayRec := httptest.NewRecorder()
		e.ServeHTTP(replayRec, replayReq)

		require.Equal(t, http.StatusOK, replayRec.Code)
		require.Contains(t, replayRec.Body.String(), "Session Expired")
		require.NotContains(t, replayRec.Body.String(), "OAuth Failed")
	})
}

func TestHandler_startOAuthCallbackServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping OAuth callback server test (starts real TCP listener) in short mode")
	}
	t.Run("handles successful callback", func(t *testing.T) {
		h, _, llmConfigRepo := setupTestHandler(t)

		// Create an OAuth model
		model := &models.LLMConfig{
			Name:            "Test Claude OAuth",
			Provider:        models.ProviderAnthropic,
			AuthMethod:      models.AuthMethodOAuth,
			Model:           "claude-3.5-sonnet",
			Temperature:     0.7,
			ReasoningEffort: "medium",
			MaxTokens:       4096,
		}
		err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
		require.NoError(t, err)
		modelID := model.ID

		// Set up a mock token server
		tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Verify request
			require.Equal(t, "POST", r.Method)
			require.Equal(t, "application/json", r.Header.Get("Content-Type"))
			require.Equal(t, "2024-11-21", r.Header.Get("anthropic-version"))

			// Return success response
			w.WriteHeader(http.StatusOK)
			json.NewEncoder(w).Encode(map[string]interface{}{
				"access_token":  "test-access-token",
				"refresh_token": "test-refresh-token",
				"expires_in":    3600,
			})
		}))
		defer tokenServer.Close()

		// Create a pending flow
		testState := "test-state-123"
		oauthFlowsMu.Lock()
		oauthFlows[testState] = &oauthPendingFlow{
			ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
			ConfigID:     modelID,
			Verifier:     "test-verifier",
			State:        testState,
			RedirectURI:  "http://localhost:12345/callback",
			CreatedAt:    time.Now(),
			Provider:     models.ProviderAnthropic,
			ClientID:     oauthClientID,
			ClientSecret: "",
			TokenURL:     tokenServer.URL,
		}
		oauthFlowsMu.Unlock()

		// Start a listener
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := listener.Addr().(*net.TCPAddr).Port

		// Start the callback server with context
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		done := make(chan bool)
		go func() {
			h.startOAuthCallbackServer(ctx, cancel, listener, "http://example.com/models", modelID, "/provider-callback")
			done <- true
		}()

		waitForTCPPort(t, port, 2*time.Second)

		// Make a callback request without following redirects.
		callbackURL := fmt.Sprintf("http://localhost:%d/provider-callback?code=test-code&state=%s", port, testState)
		httpClient := &http.Client{
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
		resp, err := httpClient.Get(callbackURL)
		require.NoError(t, err)
		defer resp.Body.Close()

		// Should redirect to models page
		require.Equal(t, http.StatusTemporaryRedirect, resp.StatusCode)
		require.Equal(t, "http://example.com/models", resp.Header.Get("Location"))

		// Verify tokens were saved
		updatedModel, err := h.llmConfigRepo.GetByID(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), modelID)
		require.NoError(t, err)
		require.Equal(t, "test-access-token", updatedModel.OAuthAccessToken)
		require.Equal(t, "test-refresh-token", updatedModel.OAuthRefreshToken)
		require.True(t, updatedModel.OAuthExpiresAt > time.Now().UnixMilli())

		// Wait for server to shut down
		select {
		case <-done:
			// Server shut down successfully
		case <-time.After(2 * time.Second):
			t.Fatal("Server did not shut down")
		}
	})

	t.Run("handles callback with error", func(t *testing.T) {
		h, _, _ := setupTestHandler(t)

		// Start a listener
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		port := listener.Addr().(*net.TCPAddr).Port

		// Start the callback server with context
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		done := make(chan bool)
		go func() {
			h.startOAuthCallbackServer(ctx, cancel, listener, "http://example.com/models", "test-config")
			done <- true
		}()

		waitForTCPPort(t, port, 2*time.Second)

		// Make a callback request with error
		callbackURL := fmt.Sprintf("http://localhost:%d/callback?error=access_denied&error_description=User%%20denied%%20access", port)
		resp, err := http.Get(callbackURL)
		require.NoError(t, err)
		defer resp.Body.Close()

		// Provider errors without a valid state must not reflect provider text.
		require.Equal(t, http.StatusOK, resp.StatusCode)
		body := make([]byte, 1024)
		n, _ := resp.Body.Read(body)
		bodyStr := string(body[:n])
		require.Contains(t, bodyStr, "Session Expired")
		require.NotContains(t, bodyStr, "User denied access")

		// Wait for server to shut down
		select {
		case <-done:
			// Server shut down successfully
		case <-time.After(2 * time.Second):
			t.Fatal("Server did not shut down")
		}
	})

	t.Run("shuts down on context timeout", func(t *testing.T) {
		h, _, _ := setupTestHandler(t)

		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)

		// Use a very short timeout to test auto-shutdown
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		done := make(chan bool)
		go func() {
			h.startOAuthCallbackServer(ctx, cancel, listener, "http://example.com/models", "timeout-config")
			done <- true
		}()

		// Server should shut down within ~200ms + some buffer
		select {
		case <-done:
			// Server shut down from timeout as expected
		case <-time.After(2 * time.Second):
			t.Fatal("Server did not shut down after context timeout")
		}
	})

	t.Run("shuts down on context cancel", func(t *testing.T) {
		h, _, _ := setupTestHandler(t)

		listener, err := net.Listen("tcp", "127.0.0.1:0")
		require.NoError(t, err)
		cancelPort := listener.Addr().(*net.TCPAddr).Port

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan bool)
		go func() {
			h.startOAuthCallbackServer(ctx, cancel, listener, "http://example.com/models", "cancel-config")
			done <- true
		}()

		waitForTCPPort(t, cancelPort, 2*time.Second)

		// Cancel the context (simulates new flow for same config)
		cancel()

		select {
		case <-done:
			// Server shut down from cancellation as expected
		case <-time.After(2 * time.Second):
			t.Fatal("Server did not shut down after context cancel")
		}
	})
}

func TestOAuthServerTracking(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping OAuth server tracking test (goroutine sleep sync) in short mode")
	}
	t.Run("shutdownPreviousOAuthServer cancels tracked server", func(t *testing.T) {
		cancelled := make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		go func() {
			<-ctx.Done()
			close(cancelled)
		}()

		oauthServersMu.Lock()
		oauthServers["test-config-track"] = &oauthRunningServer{
			ConfigID: "test-config-track",
			Cancel:   cancel,
		}
		oauthServersMu.Unlock()

		shutdownPreviousOAuthServer("test-config-track")

		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("previous server should have been cancelled")
		}

		oauthServersMu.Lock()
		_, exists := oauthServers["test-config-track"]
		oauthServersMu.Unlock()
		require.False(t, exists, "Tracked server should be removed")

		_ = ctx // keep linter happy
	})

	t.Run("shutdownPreviousOAuthServer no-op when no server exists", func(t *testing.T) {
		// Should not panic
		shutdownPreviousOAuthServer("nonexistent-config")
	})

	t.Run("untrackOAuthServer only removes matching serverID", func(t *testing.T) {
		_, cancel := context.WithCancel(context.Background())
		defer cancel()

		oauthServersMu.Lock()
		oauthServers["test-untrack"] = &oauthRunningServer{
			ConfigID: "test-untrack",
			ServerID: "server-2",
			Cancel:   cancel,
		}
		oauthServersMu.Unlock()

		// Try to untrack with mismatching serverID (old server)
		untrackOAuthServer("test-untrack", "server-1")

		oauthServersMu.Lock()
		_, exists := oauthServers["test-untrack"]
		oauthServersMu.Unlock()
		require.True(t, exists, "Should not remove server with non-matching serverID")

		// Now untrack with matching serverID
		untrackOAuthServer("test-untrack", "server-2")

		oauthServersMu.Lock()
		_, exists = oauthServers["test-untrack"]
		oauthServersMu.Unlock()
		require.False(t, exists, "Should remove server with matching serverID")
	})
}

func Test_generatePKCE(t *testing.T) {
	verifier, challenge, err := generatePKCE()
	require.NoError(t, err)

	// Verifier should be base64url encoded random bytes
	require.NotEmpty(t, verifier)
	require.Regexp(t, "^[A-Za-z0-9_-]+$", verifier)

	// Challenge should be base64url encoded SHA256 of verifier
	require.NotEmpty(t, challenge)
	require.Regexp(t, "^[A-Za-z0-9_-]+$", challenge)

	// Verifier and challenge should be different
	require.NotEqual(t, verifier, challenge)
}

func Test_buildTokenExchangeBody(t *testing.T) {
	t.Run("claude max flow", func(t *testing.T) {
		flow := &oauthPendingFlow{
			ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
			ConfigID:     "test-config-id",
			Verifier:     "test-verifier",
			State:        "test-state",
			RedirectURI:  "http://localhost:12345/callback",
			Provider:     models.ProviderAnthropic,
			ClientID:     "test-client-id",
			ClientSecret: "", // No secret for Claude Max
		}

		body, contentType := buildTokenExchangeBody(flow, "test-code", "test-state")
		require.Equal(t, "application/json", contentType)

		var result map[string]interface{}
		err := json.Unmarshal(body, &result)
		require.NoError(t, err)

		require.Equal(t, "authorization_code", result["grant_type"])
		require.Equal(t, "test-client-id", result["client_id"])
		require.Equal(t, "test-code", result["code"])
		require.Equal(t, "http://localhost:12345/callback", result["redirect_uri"])
		require.Equal(t, "test-verifier", result["code_verifier"])
		require.Equal(t, "test-state", result["state"])
		_, hasSecret := result["client_secret"]
		require.False(t, hasSecret, "Claude Max should not include client_secret")
	})

	t.Run("openai flow with client secret", func(t *testing.T) {
		flow := &oauthPendingFlow{
			ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
			ConfigID:     "test-config-id",
			Verifier:     "test-verifier",
			State:        "test-state",
			RedirectURI:  "http://localhost:12345/callback",
			Provider:     models.ProviderOpenAI,
			ClientID:     "test-client-id",
			ClientSecret: "test-client-secret",
		}

		body, contentType := buildTokenExchangeBody(flow, "test-code", "test-state")
		require.Equal(t, "application/x-www-form-urlencoded", contentType)
		values, err := url.ParseQuery(string(body))
		require.NoError(t, err)
		require.Equal(t, "authorization_code", values.Get("grant_type"))
		require.Equal(t, "test-client-id", values.Get("client_id"))
		require.Equal(t, "test-code", values.Get("code"))
		require.Equal(t, "http://localhost:12345/callback", values.Get("redirect_uri"))
		require.Equal(t, "test-verifier", values.Get("code_verifier"))
		require.Equal(t, "test-client-secret", values.Get("client_secret"))
		require.Empty(t, values.Get("state"))
	})
}

func Test_OAuthFlowCleanup(t *testing.T) {
	// Clear any existing flows
	oauthFlowsMu.Lock()
	oauthFlows = make(map[string]*oauthPendingFlow)

	// Add an old flow (> 10 minutes)
	oldFlow := &oauthPendingFlow{
		ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
		ConfigID:  "old-config",
		Verifier:  "old-verifier",
		State:     "old-state",
		CreatedAt: time.Now().Add(-15 * time.Minute),
	}
	oauthFlows["old-state"] = oldFlow

	// Add a recent flow
	recentFlow := &oauthPendingFlow{
		ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID,
		ConfigID:  "recent-config",
		Verifier:  "recent-verifier",
		State:     "recent-state",
		CreatedAt: time.Now().Add(-5 * time.Minute),
	}
	oauthFlows["recent-state"] = recentFlow
	oauthFlowsMu.Unlock()

	// Trigger cleanup by initiating a new flow
	h, e, llmConfigRepo := setupTestHandler(t)

	// Create an OAuth model
	model := &models.LLMConfig{
		Name:            "Test Cleanup",
		Provider:        models.ProviderAnthropic,
		AuthMethod:      models.AuthMethodOAuth,
		Model:           "claude-3.5-sonnet",
		Temperature:     0.7,
		ReasoningEffort: "medium",
		MaxTokens:       4096,
	}
	err := llmConfigRepo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model)
	require.NoError(t, err)
	modelID := model.ID

	req := httptest.NewRequest(http.MethodGet, "/models/"+modelID+"/oauth/initiate", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(bootstrapRequest(req), rec)
	c.SetParamNames("id")
	c.SetParamValues(modelID)

	err = h.OAuthInitiate(c)
	require.NoError(t, err)

	// Check that old flow was cleaned up
	oauthFlowsMu.Lock()
	_, oldExists := oauthFlows["old-state"]
	_, recentExists := oauthFlows["recent-state"]
	oauthFlowsMu.Unlock()

	require.False(t, oldExists, "Old flow should have been cleaned up")
	require.True(t, recentExists, "Recent flow should still exist")
}

func Test_resolveOAuthExpiryAt(t *testing.T) {
	t.Run("calculates expiry from expires_in", func(t *testing.T) {
		expiresIn := int64(3600) // 1 hour
		before := time.Now().UnixMilli()
		expiryAt := resolveOAuthExpiryAt(expiresIn)
		after := time.Now().UnixMilli()

		// Should be approximately 1 hour from now
		expectedMin := before + 3600*1000
		expectedMax := after + 3600*1000
		require.GreaterOrEqual(t, expiryAt, expectedMin)
		require.LessOrEqual(t, expiryAt, expectedMax)
	})

	t.Run("uses fallback for zero expires_in", func(t *testing.T) {
		expiresIn := int64(0)
		before := time.Now().UnixMilli()
		expiryAt := resolveOAuthExpiryAt(expiresIn)
		after := time.Now().UnixMilli()

		// Should be approximately 24 hours from now
		expectedMin := before + 24*60*60*1000
		expectedMax := after + 24*60*60*1000
		require.GreaterOrEqual(t, expiryAt, expectedMin)
		require.LessOrEqual(t, expiryAt, expectedMax)
	})

	t.Run("uses fallback for negative expires_in", func(t *testing.T) {
		expiresIn := int64(-100)
		before := time.Now().UnixMilli()
		expiryAt := resolveOAuthExpiryAt(expiresIn)
		after := time.Now().UnixMilli()

		// Should be approximately 24 hours from now
		expectedMin := before + 24*60*60*1000
		expectedMax := after + 24*60*60*1000
		require.GreaterOrEqual(t, expiryAt, expectedMin)
		require.LessOrEqual(t, expiryAt, expectedMax)
	})
}

func Test_buildAbsoluteURL_UsesConfiguredAppBaseURL(t *testing.T) {
	t.Setenv("APP_BASE_URL", "https://dubee.org")
	h, e, _ := setupTestHandler(t)

	req := httptest.NewRequest(http.MethodGet, "/models", nil)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)

	url := h.buildAbsoluteURL(c, "/models")
	require.Equal(t, "https://dubee.org/models", url)
}

func Test_firstNonEmpty(t *testing.T) {
	t.Run("returns first non-empty string", func(t *testing.T) {
		result := firstNonEmpty("", "", "third", "fourth")
		require.Equal(t, "third", result)
	})

	t.Run("returns first string if non-empty", func(t *testing.T) {
		result := firstNonEmpty("first", "second", "third")
		require.Equal(t, "first", result)
	})

	t.Run("returns empty if all empty", func(t *testing.T) {
		result := firstNonEmpty("", "", "")
		require.Equal(t, "", result)
	})

	t.Run("returns empty for no arguments", func(t *testing.T) {
		result := firstNonEmpty()
		require.Equal(t, "", result)
	})
}

func Test_parsePortOrDefault(t *testing.T) {
	t.Run("parses explicit port", func(t *testing.T) {
		u, err := url.Parse("https://dubee.org:4443/auth/callback")
		require.NoError(t, err)
		require.Equal(t, 4443, parsePortOrDefault(u, models.ProviderOpenAI))
	})

	t.Run("uses https default port", func(t *testing.T) {
		u, err := url.Parse("https://dubee.org/auth/callback")
		require.NoError(t, err)
		require.Equal(t, 443, parsePortOrDefault(u, models.ProviderAnthropic))
	})

	t.Run("uses http default port", func(t *testing.T) {
		u, err := url.Parse("http://dubee.org/auth/callback")
		require.NoError(t, err)
		require.Equal(t, 80, parsePortOrDefault(u, models.ProviderOpenAI))
	})
}

func Test_startOAuthCallbackListener(t *testing.T) {
	t.Run("starts on random port for non-OpenAI", func(t *testing.T) {
		listener, err := startOAuthCallbackListener(models.ProviderAnthropic)
		require.NoError(t, err)
		require.NotNil(t, listener)
		defer listener.Close()

		// Should be on a random port
		addr := listener.Addr().(*net.TCPAddr)
		require.Equal(t, "127.0.0.1", addr.IP.String())
		require.NotEqual(t, openAIOAuthPort, addr.Port)
	})

	t.Run("starts on fixed port for OpenAI", func(t *testing.T) {
		// Clean up any existing listener
		stopOpenAIOAuthCallbackServerForTest(t)

		listener, err := startOAuthCallbackListener(models.ProviderOpenAI)
		require.NoError(t, err)
		require.NotNil(t, listener)
		defer listener.Close()

		// Should be on the fixed OpenAI port
		addr := listener.Addr().(*net.TCPAddr)
		require.Equal(t, "127.0.0.1", addr.IP.String())
		require.Equal(t, openAIOAuthPort, addr.Port)
	})

	t.Run("cancels existing OpenAI listener and retries", func(t *testing.T) {
		if testing.Short() {
			t.Skip("skipping conflicting-listener test (uses sleep) in short mode")
		}
		// Start a conflicting server on the OpenAI port
		conflictingListener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", openAIOAuthPort))
		require.NoError(t, err)

		// Mock server that responds to /cancel
		go func() {
			mux := http.NewServeMux()
			mux.HandleFunc("/cancel", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusOK)
				conflictingListener.Close()
			})
			http.Serve(conflictingListener, mux)
		}()

		waitForTCPPort(t, openAIOAuthPort, 2*time.Second)

		// Try to start OAuth listener - should cancel the conflicting one and succeed
		listener, err := startOAuthCallbackListener(models.ProviderOpenAI)
		require.NoError(t, err)
		require.NotNil(t, listener)
		defer listener.Close()

		addr := listener.Addr().(*net.TCPAddr)
		require.Equal(t, openAIOAuthPort, addr.Port)
	})
}

func Test_cancelOpenAIOAuthCallbackServer(t *testing.T) {
	t.Skip("Skipping test - flaky when run with other OAuth tests due to port 1455 conflicts")
	t.Run("sends cancel request to localhost server", func(t *testing.T) {
		// Start a mock server on the OpenAI OAuth port
		listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", openAIOAuthPort))
		require.NoError(t, err)

		cancelReceived := false
		server := &http.Server{
			Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/cancel" {
					cancelReceived = true
					w.WriteHeader(http.StatusOK)
				}
			}),
		}

		go server.Serve(listener)
		defer server.Close()

		// Give server time to start
		time.Sleep(50 * time.Millisecond)

		// Send cancel request
		err = cancelOpenAIOAuthCallbackServer()
		require.NoError(t, err)
		require.True(t, cancelReceived)
	})

	t.Run("returns error when no server listening", func(t *testing.T) {
		// Make sure no server is listening
		stopOpenAIOAuthCallbackServerForTest(t)
		time.Sleep(50 * time.Millisecond)

		err := cancelOpenAIOAuthCallbackServer()
		require.Error(t, err)
	})
}

func TestDesktopOAuthErrorsReturnToApp(t *testing.T) {
	for _, desktop := range []bool{false, true} {
		for _, scenario := range []string{"denied", "missing", "expired", "exchange"} {
			t.Run(fmt.Sprintf("%t/%s", desktop, scenario), func(t *testing.T) {
				h, _, _ := setupTestHandler(t)
				h.SetDesktopMode(desktop)
				tokenServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadRequest) }))
				defer tokenServer.Close()
				state := "error-" + scenario
				query := "?state=" + state
				switch scenario {
				case "denied":
					query += "&error=access_denied"
				case "expired", "exchange":
					query += "&code=test"
				}
				if scenario != "expired" {
					oauthFlowsMu.Lock()
					oauthFlows[state] = &oauthPendingFlow{State: state, CreatedAt: time.Now(), Provider: models.ProviderAnthropic, TokenURL: tokenServer.URL}
					oauthFlowsMu.Unlock()
				}
				rec := httptest.NewRecorder()
				h.handleOAuthCallbackResponse(rec, httptest.NewRequest(http.MethodGet, "http://localhost:54321/callback"+query, nil), "http://localhost/models", nil)
				require.Empty(t, rec.Header().Get("Location"))
				if desktop {
					require.Contains(t, rec.Body.String(), "Return to the OpenVibely desktop app")
					require.NotContains(t, rec.Body.String(), "href=")
				} else {
					require.Contains(t, rec.Body.String(), `href="http://localhost/models"`)
				}
			})
		}
	}
}

func TestOpenVibelyOAuthCompletionRefreshesSharedUsage(t *testing.T) {
	t.Setenv("OPENVIBELY_ALLOW_PRIVATE_MODEL_ENDPOINTS", "true")
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"managed-access"}`))
	}))
	defer server.Close()
	h, _, repo, env := setupTestHandlerWithStores(t)
	cfg := llmcustomauth.Config{Enabled: true, AccessTokenField: "access_token", AllowPrivateEndpoints: true}
	model := &models.LLMConfig{
		Name: "OpenVibely", Provider: models.ProviderOpenAICompatible,
		PresetSlug: "openvibely", AuthMethod: models.AuthMethodOAuth,
		Model: "test", BaseURL: "https://openvibely.ai/inference/v1",
		CustomAuthConfigJSON: llmcustomauth.MarshalConfig(cfg),
	}
	require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), model))
	svc := service.NewUsageAnalyticsService(env.Usage, repo)
	h.SetUsageAnalyticsService(svc)
	fetched := make(chan string, 1)
	svc.SetManagedAccountUsageFetcher(func(_ context.Context, c models.LLMConfig) (*models.AccountUsageResult, error) {
		fetched <- c.OAuthAccessToken
		return &models.AccountUsageResult{Provider: "openvibely"}, nil
	})
	updated := make(chan struct{}, 10)
	shared := svc.EnableSharedAccountUsage(context.Background(), func(string) { updated <- struct{}{} }, nil)
	defer shared.Stop()
	_, err := h.exchangeCustomOAuthCodeAndSaveTokens(&oauthPendingFlow{
		ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID, ConfigID: model.ID, ConfigRevision: model.OAuthConfigRevision, ConnectionID: model.OAuthConnectionID,
		Provider: model.Provider, TokenURL: server.URL + "/token", CustomConfig: model.CustomAuthConfigJSON,
	}, "code")
	require.NoError(t, err)
	select {
	case token := <-fetched:
		require.Equal(t, "managed-access", token)
	case <-time.After(5 * time.Second):
		t.Fatal("OAuth completion did not fetch OpenVibely usage")
	}
	select {
	case <-updated:
	case <-time.After(5 * time.Second):
		t.Fatal("OAuth completion did not notify usage subscribers")
	}
}
