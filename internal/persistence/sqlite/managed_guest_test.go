package sqlite

import (
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestManagedGuestUpgradeDefault(t *testing.T) {
	for _, model := range []string{"free", "account-model"} {
		t.Run(model, func(t *testing.T) {
			ctx := t.Context()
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
