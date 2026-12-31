package pages

import (
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestProjectDefaultModelOptions(t *testing.T) {
	agents := []models.LLMConfig{
		{ID: "guest", Name: "glm-5.3-free · OpenVibely · glm-5.3-free · abcdef12", Provider: models.ProviderOpenAICompatible, Model: "glm-5.3-free", ProviderConnectionName: "OpenVibely", ProviderConnectionID: "abcdef1234", IsDefault: true},
		{ID: "custom", Name: "Writer", Provider: models.ProviderOpenAI, Model: "custom-model"},
		{ID: "small", ProviderConnectionID: "work", ProviderConnectionName: "Work", Model: "model-s", DiscoveredModelJSON: `{"id":"model-s","name":"Model"}`},
		{ID: "large", ProviderConnectionID: "work", ProviderConnectionName: "Work", Model: "model-l", DiscoveredModelJSON: `{"id":"model-l","name":"Model"}`},
		{ID: "11111111aa", ProviderConnectionID: "a", ProviderConnectionName: "Home", Model: "same"},
		{ID: "22222222bb", ProviderConnectionID: "b", ProviderConnectionName: "Home", Model: "same"},
	}
	var out strings.Builder
	project := &models.Project{DefaultAgentConfigID: &agents[1].ID}
	require.NoError(t, ProjectDefaultsFields("edit-project", project, agents, 4, true).Render(t.Context(), &out))
	markup := strings.ReplaceAll(out.String(), " </option>", "</option>")
	for _, option := range []string{
		`value="">Global default</option>`,
		`value="guest">glm-5.3-free · OpenVibely [global default]</option>`,
		`value="custom" selected>Writer (openai/custom-model)</option>`,
		`value="small">model-s · Work</option>`,
		`value="large">model-l · Work</option>`,
		`value="11111111aa">same · Home · 11111111</option>`,
		`value="22222222bb">same · Home · 22222222</option>`,
	} {
		require.Contains(t, markup, option)
	}
}
