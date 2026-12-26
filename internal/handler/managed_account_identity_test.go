package handler

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestManagedAccountIdentityGrouping(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	env := teststores.New(t)
	ctx := targetOwnerContext(t)
	h := &Handler{llmConfigRepo: env.LLMConfigs}
	var configs []*models.LLMConfig
	for _, name := range []string{"GLM", "Kimi", "Other account"} {
		cfg := &models.LLMConfig{Name: name, Model: "model", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", BaseURL: "https://openvibely.ai/inference/v1", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture"}
		require.NoError(t, env.LLMConfigs.Create(ctx, cfg))
		configs = append(configs, cfg)
	}
	svc := service.NewUsageAnalyticsService(nil, env.LLMConfigs)
	before, err := svc.ListUsageAccounts(ctx)
	require.NoError(t, err)
	require.Len(t, before, 3)
	// Existing sign-ins acquire their identity from Hosted, not from a test-only
	// account ID pre-populated in the model configuration.
	for i, id := range []string{"account-a", "account-a", "account-b"} {
		require.NoError(t, h.saveManagedAccountID(ctx, configs[i], id))
		saved, err := env.LLMConfigs.GetByID(ctx, configs[i].ID)
		require.NoError(t, err)
		require.Equal(t, id, saved.OAuthAccountID)
	}
	after, err := svc.ListUsageAccounts(ctx)
	require.NoError(t, err)
	require.Len(t, after, 2)
	// A response from before a reconnect must not replace the new identity.
	configs[0].OAuthConfigRevision--
	require.Error(t, h.saveManagedAccountID(ctx, configs[0], "wrong-account"))
	saved, err := env.LLMConfigs.GetByID(ctx, configs[0].ID)
	require.NoError(t, err)
	require.Equal(t, "account-a", saved.OAuthAccountID)
}

func TestManagedAccountEmailSave(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	env := teststores.New(t)
	ctx := targetOwnerContext(t)
	h := &Handler{llmConfigRepo: env.LLMConfigs}
	cfg := &models.LLMConfig{Name: "Managed", Model: "model", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", BaseURL: "https://openvibely.ai/inference/v1", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture"}
	require.NoError(t, env.LLMConfigs.Create(ctx, cfg))
	require.NoError(t, h.saveManagedAccountID(ctx, cfg, "account-a"))
	require.NoError(t, h.saveManagedAccountEmail(ctx, cfg, ""))
	require.NoError(t, h.saveManagedAccountEmail(ctx, cfg, "a@example.com"))
	saved, err := env.LLMConfigs.GetByID(ctx, cfg.ID)
	require.NoError(t, err)
	require.Equal(t, "a@example.com", saved.OAuthProviderDisplayName)
	require.Equal(t, "account-a", saved.OAuthAccountID)
	// A response from before a reconnect must not replace the new identity.
	stale := *cfg
	stale.OAuthConfigRevision--
	require.Error(t, h.saveManagedAccountEmail(ctx, &stale, "wrong@example.com"))
	saved, err = env.LLMConfigs.GetByID(ctx, cfg.ID)
	require.NoError(t, err)
	require.Equal(t, "a@example.com", saved.OAuthProviderDisplayName)
}

func TestManagedReconnectSavesAccountEmail(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	h, _, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	cfg := &models.LLMConfig{Name: "OV account", Provider: models.ProviderOpenAICompatible, Model: "test"}
	managedinference.Configure(cfg)
	cfg.OAuthAccessToken = "ovi_old"
	require.NoError(t, repo.Create(ctx, cfg))
	require.NotEmpty(t, cfg.OAuthConnectionID)
	h.managedAccountClient = &http.Client{Transport: managedBalanceTransport(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "https://openvibely.ai/oauth/token", r.URL.String())
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"access_token":"ovi_new","refresh_token":"refresh","expires_in":900,"account_id":"account-a","account_email":"owner@example.com","workspace":null}`))}, nil
	})}
	flow := &oauthPendingFlow{ConfigID: cfg.ID, ConnectionID: cfg.OAuthConnectionID, ConfigRevision: cfg.OAuthConfigRevision, Provider: cfg.Provider, TokenURL: cfg.OAuthTokenURL, ClientID: cfg.OAuthClientID, CustomConfig: cfg.CustomAuthConfigJSON, ActorUserID: models.BootstrapUserID, ActorOrgID: models.DefaultOrgID}
	_, err := h.exchangeCustomOAuthCodeAndSaveTokens(flow, "code")
	require.NoError(t, err)
	saved, err := repo.GetByID(ctx, cfg.ID)
	require.NoError(t, err)
	require.Equal(t, "ovi_new", saved.OAuthAccessToken)
	require.Equal(t, "account-a", saved.OAuthAccountID)
	require.Equal(t, "owner@example.com", saved.OAuthProviderDisplayName)
}

type managedBalanceTransport func(*http.Request) (*http.Response, error)

func (f managedBalanceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestManagedBalanceUsesValidTokenWithoutRefresh(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	for _, expiry := range []int64{0, time.Now().Add(time.Hour).UnixMilli()} {
		t.Run(time.UnixMilli(expiry).String(), func(t *testing.T) {
			env := teststores.New(t)
			ctx := targetOwnerContext(t)
			h := &Handler{llmConfigRepo: env.LLMConfigs}
			cfg := &models.LLMConfig{Name: "Managed", Model: "model", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", BaseURL: "https://openvibely.ai/inference/v1", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "valid-token", OAuthExpiresAt: expiry}
			require.NoError(t, env.LLMConfigs.Create(ctx, cfg))
			calls := 0
			client := &http.Client{Transport: managedBalanceTransport(func(r *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, "https://openvibely.ai/inference/v1/balance", r.URL.String())
				require.Equal(t, "Bearer valid-token", r.Header.Get("Authorization"))
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"account_id":"balance-account","account_email":" user@example.com ","balance":{"included_micro_usd":1234567}}`))}, nil
			})}
			account, err := h.managedInferenceBalanceWithClient(ctx, cfg, client)
			require.NoError(t, err)
			require.Equal(t, 1, calls)
			require.Equal(t, "balance-account", account["account_id"])
			saved, err := env.LLMConfigs.GetByID(ctx, cfg.ID)
			require.NoError(t, err)
			require.Equal(t, "balance-account", saved.OAuthAccountID)
			require.Equal(t, "user@example.com", saved.OAuthProviderDisplayName)
			require.Equal(t, "valid-token", saved.OAuthAccessToken)
		})
	}
}

func TestManagedBalanceRefreshRejectsAccountChange(t *testing.T) {
	for _, change := range []string{"move", "reconnect"} {
		t.Run(change, func(t *testing.T) {
			env := teststores.New(t)
			repo := env.LLMConfigs
			ctx := targetOwnerContext(t)
			h := &Handler{llmConfigRepo: repo}
			cfg := models.LLMConfig{Name: "Managed", Model: "test", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", BaseURL: "https://openvibely.ai/inference/v1", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "original"}
			require.NoError(t, repo.Create(ctx, &cfg))
			if change == "move" {
				other := cfg
				other.ID = ""
				other.Name = "Other account"
				other.OAuthConnectionID = ""
				other.OAuthAccessToken = "replacement"
				require.NoError(t, repo.Create(ctx, &other))
				require.NoError(t, repo.MoveModelsToOAuthConnection(ctx, []string{cfg.ID}, other.OAuthConnectionID))
			} else {
				updated, err := repo.ReplaceLinkedOAuthConnectionWithProfileIfRevision(ctx, cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider, "replacement", "", 0, "different-account", "", "")
				require.NoError(t, err)
				require.True(t, updated)
			}
			err := h.refreshCustomCompatibleOAuth(ctx, &cfg, &http.Client{}, "original")
			require.ErrorContains(t, err, "configuration changed")
			require.Equal(t, "original", cfg.OAuthAccessToken)
		})
	}
}

func TestManagedSameAccountConnectionsMerge(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	env := teststores.New(t)
	ctx := targetOwnerContext(t)
	h := &Handler{llmConfigRepo: env.LLMConfigs}
	create := func(name, accountID string) *models.LLMConfig {
		cfg := &models.LLMConfig{Name: name, Model: "model", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", BaseURL: "https://openvibely.ai/inference/v1", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: name}
		require.NoError(t, env.LLMConfigs.Create(ctx, cfg))
		require.NoError(t, h.saveManagedAccountID(ctx, cfg, accountID))
		require.NoError(t, h.saveManagedAccountEmail(ctx, cfg, ""))
		return cfg
	}
	a := create("A", "account-a")
	b := create("B", "account-a")
	c := create("C", "account-c")
	savedA, err := env.LLMConfigs.GetByID(ctx, a.ID)
	require.NoError(t, err)
	savedB, err := env.LLMConfigs.GetByID(ctx, b.ID)
	require.NoError(t, err)
	savedC, err := env.LLMConfigs.GetByID(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, savedA.OAuthConnectionID, savedB.OAuthConnectionID)
	require.NotEqual(t, savedA.OAuthConnectionID, savedC.OAuthConnectionID)
}
