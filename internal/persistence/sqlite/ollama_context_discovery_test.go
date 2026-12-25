package sqlite

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/llm/contextlimits"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestOllamaCatalogContextBudgetRefresh(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewLLMConfigRepo(testutil.NewTestDB(t))
	cfg := &models.LLMConfig{Name: "Ollama", Provider: models.ProviderOllama, Model: "muse-ember:latest", OllamaBaseURL: "http://localhost:11434"}
	connection, err := repo.CreateProviderConnection(ctx, cfg, "Local")
	require.NoError(t, err)
	for _, window := range []int{65536, 32768, 0} {
		require.NoError(t, repo.SaveProviderCatalog(ctx, connection.ID, []models.DiscoveredModel{{ID: cfg.Model, Visible: true, ContextWindow: window}, {ID: "new-model", Visible: true, ContextWindow: window}}, "live"))
		saved, err := repo.GetByID(ctx, cfg.ID)
		require.NoError(t, err)
		require.Equal(t, window, saved.ProviderContextWindow)
		require.Zero(t, saved.ContextWindow, "discovery must not create a manual override")
		want := window
		if want == 0 {
			want = contextlimits.DefaultOllamaContextWindow
		}
		require.Equal(t, want, contextlimits.Resolve(*saved).EffectiveInputWindow)
		picker, err := repo.ListPickerOptions(ctx)
		require.NoError(t, err)
		found := false
		for _, option := range picker {
			if option.Model != "new-model" {
				continue
			}
			found = true
			created, err := repo.GetByID(ctx, option.ID)
			require.NoError(t, err)
			require.Equal(t, window, created.ProviderContextWindow)
			require.Equal(t, want, contextlimits.Resolve(*created).EffectiveInputWindow)
		}
		require.True(t, found)
	}
}
