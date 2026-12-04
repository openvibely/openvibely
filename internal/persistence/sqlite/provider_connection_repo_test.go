package sqlite

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestProviderCatalogAccountIsolationAndLastGoodCache(t *testing.T) {
	ctx := context.Background()
	repo := NewLLMConfigRepo(testutil.NewTestDB(t))
	create := func(name, key string) (*models.ProviderConnection, *models.LLMConfig) {
		cfg := &models.LLMConfig{Name: name, Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, APIKey: key, Model: "legacy"}
		require.NoError(t, repo.Create(ctx, cfg))
		p, err := repo.AttachProviderConnection(ctx, cfg.ID, name)
		require.NoError(t, err)
		return p, cfg
	}
	a, seed := create("Personal", "secret-a")
	b, _ := create("Work", "secret-b")
	catalog := []models.DiscoveredModel{{ID: "new-model", Name: "New model", Visible: true, ContextWindow: 123456, ReasoningEfforts: []string{"low", "high"}}, {ID: "internal", Visible: false}}
	require.NoError(t, repo.SaveProviderCatalog(ctx, a.ID, catalog, "live"))
	require.NoError(t, repo.SaveProviderCatalog(ctx, b.ID, catalog, "live"))
	picker, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	require.Len(t, picker, 3)
	picker = picker[1:]
	require.NotEqual(t, picker[0].ID, picker[1].ID)
	for _, option := range picker {
		require.Empty(t, option.APIKey)
		require.Equal(t, "new-model", option.Model)
		full, err := repo.GetByID(ctx, option.ID)
		require.NoError(t, err)
		if option.ProviderConnectionID == a.ID {
			require.Equal(t, "secret-a", full.APIKey)
		} else {
			require.Equal(t, "secret-b", full.APIKey)
		}
		require.True(t, full.SupportedForConnection())
		require.Equal(t, 123456, full.ProviderContextWindow)
	}
	require.Error(t, repo.SaveProviderCatalog(ctx, a.ID, nil, "live"))
	require.NoError(t, repo.SetProviderDiscoveryError(ctx, a.ID, "provider unavailable"))
	require.NoError(t, repo.SaveProviderCatalog(ctx, a.ID, []models.DiscoveredModel{{ID: "bundled", Visible: true}}, "bundled"))
	cached, err := repo.GetProviderConnection(ctx, a.ID)
	require.NoError(t, err)
	require.Equal(t, catalog, cached.Catalog)
	require.Equal(t, "live", cached.CatalogSource)
	// Historical references continue to resolve even after the model is hidden.
	old, err := repo.GetByID(ctx, seed.ID)
	require.NoError(t, err)
	require.Equal(t, "legacy", old.Model)
	require.NoError(t, repo.SaveProviderCatalog(ctx, a.ID, catalog, "live"))
	again, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	require.Equal(t, picker, again[1:])
}

func TestProviderKeyRotationAndRemoval(t *testing.T) {
	repo := NewLLMConfigRepo(testutil.NewTestDB(t))
	ctx := t.Context()
	seed := &models.LLMConfig{Name: "Personal", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, APIKey: "old", Model: "old-model"}
	require.NoError(t, repo.Create(ctx, seed))
	p, err := repo.AttachProviderConnection(ctx, seed.ID, "Personal")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "new-model", Visible: true}}, "live"))
	seed, err = repo.GetByID(ctx, seed.ID)
	require.NoError(t, err)
	require.False(t, seed.DiscoveryVisible)
	seed.APIKey = "rotated"
	require.NoError(t, repo.Update(ctx, seed))
	options, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	for _, option := range options {
		if option.ProviderConnectionID == p.ID {
			full, err := repo.GetByID(ctx, option.ID)
			require.NoError(t, err)
			require.Equal(t, "rotated", full.APIKey)
			require.True(t, full.DiscoveryVisible)
		}
	}
	require.NoError(t, repo.DeleteProviderConnection(ctx, p.ID))
	p, err = repo.GetProviderConnection(ctx, p.ID)
	require.NoError(t, err)
	require.Nil(t, p)
}

func TestProviderRemovalDeletesOnlyItsUnsharedOAuthCredential(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	ctx := t.Context()
	var accounts []*models.ProviderConnection
	var oauthIDs []string
	for _, name := range []string{"Personal OAuth", "Work OAuth"} {
		cfg := &models.LLMConfig{Name: name, Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, Model: "gpt-5.6-luna"}
		require.NoError(t, repo.Create(ctx, cfg))
		p, err := repo.AttachProviderConnection(ctx, cfg.ID, name)
		require.NoError(t, err)
		accounts = append(accounts, p)
		oauthIDs = append(oauthIDs, cfg.OAuthConnectionID)
	}
	require.NotEqual(t, oauthIDs[0], oauthIDs[1])
	require.NoError(t, repo.DeleteProviderConnection(ctx, accounts[0].ID))
	var count int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM oauth_connections WHERE id=?`, oauthIDs[0]).Scan(&count))
	require.Zero(t, count)
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM oauth_connections WHERE id=?`, oauthIDs[1]).Scan(&count))
	require.Equal(t, 1, count)
}
