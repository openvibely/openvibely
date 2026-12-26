package sqlite

import (
	"fmt"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
	"slices"
	"testing"
)

func TestProviderSettingsAtomicAndDiscoveryPreservesOverrides(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewLLMConfigRepo(testutil.NewTestDB(t))
	create := func(name string) (*models.LLMConfig, *models.ProviderConnection) {
		cfg := &models.LLMConfig{Name: name, Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey, Model: "shared-model", APIKey: name + "-key", BaseURL: "http://localhost:8000/v1"}
		p, err := repo.CreateProviderConnection(ctx, cfg, name)
		require.NoError(t, err)
		return cfg, p
	}
	work, p := create("Work")
	personal, _ := create("Personal")
	work, err := repo.GetByID(ctx, work.ID)
	require.NoError(t, err)
	fingerprint := work.DiscoveryFingerprint()
	work.APIKey = "new-key"
	edits := []models.ProviderModelSettings{{ID: work.ID, Temperature: 0.6, ContextWindow: 32000, DefaultMaxTokens: 4096, CompactionThreshold: 24000, MaxWorkers: 3, WorkerTimeout: 900, AutoStartTasks: true}, {ID: personal.ID, Temperature: 1}}
	require.Error(t, repo.SaveProviderSettings(ctx, p.ID, "Renamed", work, edits, work.ID, fingerprint))
	unchanged, err := repo.GetByID(ctx, work.ID)
	require.NoError(t, err)
	require.Equal(t, "Work-key", unchanged.APIKey)
	require.Zero(t, unchanged.ContextWindow)
	same, err := repo.GetProviderConnection(ctx, p.ID)
	require.NoError(t, err)
	require.Equal(t, "Work", same.Name)
	require.NoError(t, repo.SaveProviderSettings(ctx, p.ID, "Renamed", work, edits[:1], work.ID, fingerprint))
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{
		{ID: "shared-model", Visible: true, ContextWindow: 128000},
		{ID: "new-model", Visible: true},
	}, "live"))
	configs, err := repo.List(ctx)
	require.NoError(t, err)
	idx := slices.IndexFunc(configs, func(cfg models.LLMConfig) bool {
		return cfg.ProviderConnectionID == p.ID && cfg.Model == "new-model"
	})
	require.NotEqual(t, -1, idx)
	require.False(t, configs[idx].AutoStartTasks)
	require.Zero(t, configs[idx].MaxWorkers)
	require.Zero(t, configs[idx].WorkerTimeout)
	saved, err := repo.GetByID(ctx, work.ID)
	require.NoError(t, err)
	require.Equal(t, "new-key", saved.APIKey)
	require.Equal(t, 32000, saved.ContextWindow)
	require.Equal(t, 4096, saved.DefaultMaxTokens)
	require.Equal(t, 24000, saved.CompactionThreshold)
	require.Equal(t, 0.6, saved.Temperature)
	require.Equal(t, 3, saved.MaxWorkers)
	require.Equal(t, 900, saved.WorkerTimeout)
	require.True(t, saved.AutoStartTasks)
	require.True(t, saved.IsDefault)
	other, err := repo.GetByID(ctx, personal.ID)
	require.NoError(t, err)
	require.Equal(t, "Personal-key", other.APIKey)
	require.Zero(t, other.ContextWindow)
	require.Error(t, repo.SaveProviderSettings(ctx, p.ID, "Stale", nil, nil, "", fingerprint))
}

func TestProviderSettingsCredentialSavePreservesConcurrentModelChanges(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewLLMConfigRepo(testutil.NewTestDB(t))
	work := &models.LLMConfig{Name: "Work", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey, Model: "shared", APIKey: "old", IsDefault: true}
	personal := &models.LLMConfig{Name: "Personal", Provider: models.ProviderOpenAICompatible, AuthMethod: models.AuthMethodAPIKey, Model: "shared"}
	p, err := repo.CreateProviderConnection(ctx, work, "Work")
	require.NoError(t, err)
	require.NoError(t, repo.Create(ctx, personal))
	stale, err := repo.GetByID(ctx, work.ID)
	require.NoError(t, err)
	fingerprint := stale.DiscoveryFingerprint()
	require.NoError(t, repo.SetDefault(ctx, personal.ID))
	require.NoError(t, repo.SaveProviderSettings(ctx, p.ID, "Work", nil, []models.ProviderModelSettings{{ID: work.ID, ContextWindow: 64000, Temperature: 0.4}}, "", fingerprint))
	stale.APIKey = "new"
	require.NoError(t, repo.SaveProviderSettings(ctx, p.ID, "Work", stale, nil, "", fingerprint))
	saved, err := repo.GetByID(ctx, work.ID)
	require.NoError(t, err)
	require.Equal(t, "new", saved.APIKey)
	require.Equal(t, 64000, saved.ContextWindow)
	require.Equal(t, 0.4, saved.Temperature)
	require.False(t, saved.IsDefault)
	other, err := repo.GetByID(ctx, personal.ID)
	require.NoError(t, err)
	require.True(t, other.IsDefault)
}

func TestProviderRenameRequiresDistinctName(t *testing.T) {
	for _, settings := range []bool{false, true} {
		t.Run(fmt.Sprint("settings=", settings), func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			repo := NewLLMConfigRepo(testutil.NewTestDB(t))
			create := func(name, preset string) *models.ProviderConnection {
				cfg := &models.LLMConfig{Name: name, Provider: models.ProviderOpenAICompatible, PresetSlug: preset, AuthMethod: models.AuthMethodAPIKey, Model: "test-model", BaseURL: "http://localhost:8000/v1"}
				p, err := repo.CreateProviderConnection(ctx, cfg, name)
				require.NoError(t, err)
				return p
			}
			create("Work", "vllm")
			backup := create("Backup", "vllm")
			other := create("Other", "lmstudio")
			rename := func(id, name string) error {
				if settings {
					return repo.SaveProviderSettings(ctx, id, name, nil, nil, "", "")
				}
				return repo.RenameProviderConnection(ctx, id, name)
			}
			require.ErrorContains(t, rename(backup.ID, " wOrK "), "distinct")
			saved, err := repo.GetProviderConnection(ctx, backup.ID)
			require.NoError(t, err)
			require.Equal(t, "Backup", saved.Name)
			require.NoError(t, rename(backup.ID, "Backup"))
			require.NoError(t, rename(backup.ID, "Personal"))
			require.NoError(t, rename(other.ID, "Work"))
		})
	}
}
