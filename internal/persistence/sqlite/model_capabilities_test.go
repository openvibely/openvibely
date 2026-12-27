package sqlite

import (
	"context"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestManagedCapabilitiesPersistenceAndPicker(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewLLMConfigRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	c := &models.LLMConfig{Name: "Managed", Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", Model: "deepseek-v4-flash", ReasoningEffort: "high", APIKey: "secret", ExtraBodyJSON: `{"reasoning":{"enabled":true},"secret":"must not enter the picker"}`, ModelCapabilitiesJSON: `{"model_id":"deepseek-v4-flash","reasoning":{"supported":true,"can_disable":true,"supported_efforts":["high","max"],"effort_requires_thinking":true}}`}
	require.NoError(t, repo.Create(ctx, c))
	saved, err := repo.GetByID(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, c.ModelCapabilitiesJSON, saved.ModelCapabilitiesJSON)
	for _, enabled := range []bool{true, false, true} {
		if enabled {
			c.ExtraBodyJSON = `{"reasoning":{"enabled":true},"secret":"hidden"}`
		} else {
			c.ExtraBodyJSON = `{"reasoning":{"enabled":false},"secret":"hidden"}`
		}
		require.NoError(t, repo.Update(ctx, c))
		options, err := repo.ListPickerOptions(ctx)
		require.NoError(t, err)
		var selected models.LLMConfig
		for _, option := range options {
			if option.ID == c.ID {
				selected = option
			}
		}
		require.Equal(t, c.ID, selected.ID)
		require.Equal(t, enabled, models.ValidConversationEffort(selected, "max"))
		require.Equal(t, c.ModelCapabilitiesJSON, selected.ModelCapabilitiesJSON)
		require.Empty(t, selected.APIKey)
		require.NotContains(t, selected.ExtraBodyJSON, "secret")
	}
}
