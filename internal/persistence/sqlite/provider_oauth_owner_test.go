package sqlite

import (
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestProviderCustomOAuthUsesOneCredentialOwner(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	create := func(name string) (*models.LLMConfig, *models.ProviderConnection, []models.LLMConfig) {
		cfg := &models.LLMConfig{Name: name, Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodOAuth, Model: "original", BaseURL: "https://example.com/v1", OAuthAccessToken: name + "-old", OAuthRefreshToken: name + "-refresh", OAuthClientSecret: "secret", CustomAuthStateJSON: `{"team_id":"old"}`}
		p, err := repo.CreateProviderConnection(ctx, cfg, name)
		require.NoError(t, err)
		require.Empty(t, cfg.OAuthConnectionID)
		require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "one", Visible: true}, {ID: "two", Visible: true}}, "live"))
		all, err := repo.ListPickerOptions(ctx)
		require.NoError(t, err)
		var children []models.LLMConfig
		for _, option := range all {
			if option.ProviderConnectionID == p.ID && option.ID != cfg.ID {
				children = append(children, option)
			}
		}
		require.Len(t, children, 2)
		return cfg, p, children
	}
	anchor, p, children := create("Work")
	other, _, otherChildren := create("Personal")
	first, err := repo.GetByID(ctx, children[0].ID)
	require.NoError(t, err)
	require.Equal(t, "Work-old", first.OAuthAccessToken)
	require.Equal(t, "secret", first.OAuthClientSecret)
	before, err := repo.GetByID(ctx, anchor.ID)
	require.NoError(t, err)
	staleFingerprint := before.DiscoveryFingerprint()
	revision, ok, err := repo.AdvanceCustomOAuthRevision(ctx, children[0].ID)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = repo.UpdateCustomOAuthConnectionIfRevision(ctx, anchor.ID, revision, "new-login", "new-refresh", 12345, `{"team_id":"new"}`)
	require.NoError(t, err)
	require.True(t, ok)
	for _, id := range []string{anchor.ID, children[0].ID, children[1].ID} {
		cfg, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, id, cfg.ID)
		require.Equal(t, "new-login", cfg.OAuthAccessToken)
		require.Equal(t, "new-refresh", cfg.OAuthRefreshToken)
		require.Equal(t, revision, cfg.OAuthConfigRevision)
		require.JSONEq(t, `{"team_id":"new"}`, cfg.CustomAuthStateJSON)
	}
	ok, err = repo.UpdateCustomOAuthTokensIfRevision(ctx, children[1].ID, revision-1, "stale", "stale", 1)
	require.NoError(t, err)
	require.False(t, ok)
	require.ErrorIs(t, repo.SaveProviderCatalogIfCurrent(ctx, p.ID, []models.DiscoveredModel{{ID: "stale-model", Visible: true}}, "live", staleFingerprint), persistence.ErrProviderDiscoveryStale)
	ok, err = repo.UpdateCustomOAuthTokensIfRevision(ctx, children[1].ID, revision, "refreshed", "rotated", 99999)
	require.NoError(t, err)
	require.True(t, ok)
	fresh, err := repo.GetByID(ctx, children[0].ID)
	require.NoError(t, err)
	require.Equal(t, "refreshed", fresh.OAuthAccessToken)
	for _, id := range []string{other.ID, otherChildren[0].ID} {
		cfg, err := repo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "Personal-old", cfg.OAuthAccessToken)
	}
	now := time.Now()
	ok, err = repo.TryAcquireOAuthRefreshLease(ctx, children[0].ID, "worker-a", now, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = repo.TryAcquireOAuthRefreshLease(ctx, children[1].ID, "worker-b", now, time.Minute)
	require.NoError(t, err)
	require.False(t, ok)
	require.NoError(t, repo.ReleaseOAuthRefreshLease(ctx, children[0].ID, "worker-a"))
	ok, err = repo.TryAcquireOAuthRefreshLease(ctx, children[1].ID, "worker-b", now, time.Minute)
	require.NoError(t, err)
	require.True(t, ok)
	ok, err = repo.MarkOAuthNeedsReauthIfRevision(ctx, children[0].ID, revision, models.ProviderOpenAICompatible)
	require.NoError(t, err)
	require.True(t, ok)
	fresh, err = repo.GetByID(ctx, children[1].ID)
	require.NoError(t, err)
	require.True(t, fresh.OAuthNeedsReauth)
	// Discovery stores credentials only on the anchor, including after refresh.
	var copies int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM agent_configs WHERE provider_connection_id=? AND id!=? AND (oauth_access_token!='' OR oauth_refresh_token!='' OR oauth_client_secret!='' OR custom_auth_state_json!='')`, p.ID, anchor.ID).Scan(&copies))
	require.Zero(t, copies)
}

func TestCustomOAuthDefaultAndGenericSaveDoNotCopyCredentials(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	owner := &models.LLMConfig{Name: "Custom owner", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodOAuth, Model: "original", BaseURL: "https://example.com/v1", OAuthAccessToken: "access", OAuthRefreshToken: "refresh", OAuthClientSecret: "secret", CustomAuthStateJSON: `{"team":"one"}`}
	conn, err := repo.CreateProviderConnection(ctx, owner, "Custom")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, conn.ID, []models.DiscoveredModel{{ID: "child", Visible: true}}, "live"))
	options, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	var id string
	for _, option := range options {
		if option.ProviderConnectionID == conn.ID && option.Model == "child" {
			id = option.ID
		}
	}
	require.NotEmpty(t, id)
	before, err := repo.GetByID(ctx, owner.ID)
	require.NoError(t, err)
	child, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "access", child.OAuthAccessToken)
	assertNoCopies := func() {
		t.Helper()
		var access, refresh, secret, state string
		var revision, expires int64
		require.NoError(t, db.QueryRowContext(ctx, `SELECT oauth_access_token,oauth_refresh_token,oauth_client_secret,custom_auth_state_json,oauth_config_revision,oauth_expires_at FROM agent_configs WHERE id=?`, id).Scan(&access, &refresh, &secret, &state, &revision, &expires))
		require.Empty(t, access)
		require.Empty(t, refresh)
		require.Empty(t, secret)
		require.Empty(t, state)
		require.Zero(t, revision)
		require.Zero(t, expires)
	}
	require.NoError(t, repo.SetDefault(ctx, id))
	assertNoCopies()
	saved, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.True(t, saved.IsDefault)
	require.Equal(t, child.Name, saved.Name)
	after, err := repo.GetByID(ctx, owner.ID)
	require.NoError(t, err)
	require.Equal(t, before.DiscoveryFingerprint(), after.DiscoveryFingerprint())
	require.Equal(t, before.OAuthConfigRevision, after.OAuthConfigRevision)
	require.Error(t, repo.SetDefault(ctx, "missing"))
	saved, err = repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.True(t, saved.IsDefault)
	// A hydrated model saved after token rotation must not write stale token copies.
	require.NoError(t, repo.UpdateOAuthTokens(ctx, owner.ID, "rotated", "rotated-refresh", 999))
	saved.Name = "Renamed model"
	require.NoError(t, repo.Update(ctx, saved))
	assertNoCopies()
	reloaded, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "rotated", reloaded.OAuthAccessToken)
	require.Equal(t, "Renamed model", reloaded.Name)
	require.True(t, reloaded.IsDefault)
}
