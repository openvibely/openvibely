package handler

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestManagedAccountIdentityGrouping(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	env := teststores.New(t)
	ctx := context.Background()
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
