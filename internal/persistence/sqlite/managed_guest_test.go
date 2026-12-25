package sqlite

import (
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestManagedGuestUpgradeDefault(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	for _, model := range []string{"free", "account-model"} {
		t.Run(model, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			db := testutil.NewTestDB(t)
			_, err := db.Exec(`DELETE FROM agent_configs`)
			require.NoError(t, err)
			repo := NewLLMConfigRepo(db)
			require.NoError(t, repo.BootstrapManagedGuest(ctx))
			providers, err := repo.ListProviderConnections(ctx)
			require.NoError(t, err)
			require.Len(t, providers, 1)
			p := providers[0]
			tools := true
			require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "free", Visible: true, IsFree: true, SupportsTools: &tools}}, "live"))
			original, err := repo.GetDefault(ctx)
			require.NoError(t, err)
			require.Equal(t, "free", original.Model)
			cfg, err := repo.GetByID(ctx, p.ConfigID)
			require.NoError(t, err)
			fingerprint := cfg.DiscoveryFingerprint()
			cfg.OAuthScopes = "inference"
			cfg.OAuthAccessToken = "registered"
			cfg.OAuthRefreshToken = "refresh"
			cfg.OAuthExpiresAt = time.Now().Add(time.Hour).UnixMilli()
			require.NoError(t, repo.SaveProviderSettings(ctx, p.ID, p.Name, cfg, nil, "", fingerprint))
			// If discovery is unavailable, preserve the selection until a live result.
			selected, err := repo.GetDefault(ctx)
			require.NoError(t, err)
			require.Equal(t, original.ID, selected.ID)
			require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: model, Visible: true}}, "live"))
			selected, err = repo.GetDefault(ctx)
			require.NoError(t, err)
			require.Equal(t, model, selected.Model)
			require.False(t, selected.IsManagedGuest())
			require.Equal(t, "registered", selected.OAuthAccessToken)
			if model == "free" {
				require.Equal(t, original.ID, selected.ID)
			}
		})
	}
}

func TestBuiltinOpenVibelyReusesConnection(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	cfg := &models.LLMConfig{Name: "Personal", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodAPIKey, APIKey: "test", Model: "existing"}
	p, err := repo.CreateProviderConnection(ctx, cfg, "Personal")
	require.NoError(t, err)
	require.NoError(t, repo.BootstrapManagedProvider(ctx, false))
	require.NoError(t, repo.BootstrapManagedProvider(ctx, false))
	saved, err := repo.GetProviderConnection(ctx, p.ID)
	require.NoError(t, err)
	require.True(t, saved.Builtin)
	require.Equal(t, "Personal", saved.Name)
	require.ErrorContains(t, repo.DeleteProviderConnection(ctx, p.ID), "cannot be removed")
	require.ErrorContains(t, repo.Delete(ctx, cfg.ID), "cannot be removed")
	unchanged, err := repo.GetByID(ctx, cfg.ID)
	require.NoError(t, err)
	require.Equal(t, "test", unchanged.APIKey)
	require.Equal(t, "existing", unchanged.Model)
	other := &models.LLMConfig{Name: "Backup", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodAPIKey, Model: "other"}
	extra, err := repo.CreateProviderConnection(ctx, other, "Backup")
	require.NoError(t, err)
	require.NoError(t, repo.DeleteProviderConnection(ctx, extra.ID))
}

func TestBuiltinOpenVibelyCreatesGuestAfterPreviousRemoval(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`DELETE FROM agent_configs`)
	require.NoError(t, err)
	_, err = db.Exec(`INSERT INTO app_settings(key,value) VALUES('managed_guest_initialized','true')`)
	require.NoError(t, err)
	repo := NewLLMConfigRepo(db)
	require.NoError(t, repo.BootstrapManagedGuest(ctx))
	require.NoError(t, repo.BootstrapManagedGuest(ctx))
	providers, err := repo.ListProviderConnections(ctx)
	require.NoError(t, err)
	require.Len(t, providers, 1)
	require.True(t, providers[0].Builtin)
	require.True(t, providers[0].Guest)
	cfg, err := repo.GetByID(ctx, providers[0].ConfigID)
	require.NoError(t, err)
	require.Empty(t, cfg.OAuthAccessToken)
	require.False(t, cfg.DiscoveryVisible)
}

func TestBuiltinOpenVibelyWithoutGuestAccess(t *testing.T) {
	for _, workspace := range []bool{false, true} {
		t.Run(map[bool]string{false: "oauth", true: "workspace"}[workspace], func(t *testing.T) {
			t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
			if workspace {
				t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "true")
				t.Setenv("OPENVIBELY_HOSTED_CONTROL_URL", "https://openvibely.ai")
				t.Setenv("OPENVIBELY_HOSTED_AGENT_TOKEN", "test-workspace-secret")
			}
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			db := testutil.NewTestDB(t)
			repo := NewLLMConfigRepo(db)
			require.NoError(t, repo.BootstrapManagedProvider(ctx, false))
			providers, err := repo.ListProviderConnections(ctx)
			require.NoError(t, err)
			require.Len(t, providers, 1)
			p := providers[0]
			require.True(t, p.Builtin)
			require.False(t, p.Guest)
			cfg, err := repo.GetByID(ctx, p.ConfigID)
			require.NoError(t, err)
			require.False(t, cfg.IsManagedGuest())
			require.Empty(t, cfg.APIKey)
			require.Empty(t, cfg.OAuthAccessToken)
			if workspace {
				require.Equal(t, models.AuthMethodAPIKey, cfg.AuthMethod)
				require.Equal(t, "https://openvibely.ai/inference/v1", cfg.BaseURL)
			} else {
				require.Equal(t, models.AuthMethodOAuth, cfg.AuthMethod)
				require.NotEmpty(t, cfg.OAuthAuthorizeURL)
				require.NotEmpty(t, cfg.OAuthTokenURL)
				require.NotEmpty(t, cfg.OAuthClientID)
				require.NotEmpty(t, cfg.CustomAuthConfigJSON)
			}
			require.NoError(t, repo.BootstrapManagedProvider(ctx, false))
			saved, err := repo.GetProviderConnection(ctx, p.ID)
			require.NoError(t, err)
			require.Equal(t, p.ConfigID, saved.ConfigID)
			require.ErrorContains(t, repo.DeleteProviderConnection(ctx, p.ID), "cannot be removed")
		})
	}
}
