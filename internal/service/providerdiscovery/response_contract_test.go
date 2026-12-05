package providerdiscovery

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

// These fixtures are allowlisted fields from authenticated model-list responses.
// No credentials, account IDs, quotas, or provider instructions are retained.
func fixtureCatalog(t *testing.T, name string, cfg models.LLMConfig) []models.DiscoveredModel {
	t.Helper()
	body, err := os.ReadFile("testdata/" + name + ".json")
	require.NoError(t, err)
	c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) { return response(string(body)), nil })}}
	catalog, err := c.Fetch(t.Context(), cfg)
	require.NoError(t, err)
	// Exercise the same representation used by persisted cache and snapshots.
	encoded, err := json.Marshal(catalog)
	require.NoError(t, err)
	var restored []models.DiscoveredModel
	require.NoError(t, json.Unmarshal(encoded, &restored))
	require.Equal(t, catalog, restored)
	return restored
}
func catalogModel(t *testing.T, list []models.DiscoveredModel, id string) models.DiscoveredModel {
	t.Helper()
	for _, m := range list {
		if m.ID == id {
			return m
		}
	}
	t.Fatalf("missing model %s", id)
	return models.DiscoveredModel{}
}
func TestCapturedProviderResponses(t *testing.T) {
	t.Run("OpenVibely original schema", func(t *testing.T) {
		cfg := models.LLMConfig{Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture", BaseURL: "https://openvibely.ai/inference/v1"}
		list := fixtureCatalog(t, "openvibely", cfg)
		require.Len(t, list, 18)
		m := catalogModel(t, list, "deepseek-v4-pro")
		require.Equal(t, []string{"high", "max"}, m.ReasoningEfforts)
		require.Equal(t, "high", m.DefaultEffort)
		require.NotNil(t, m.ManagedCapabilities)
		require.Equal(t, m.ID, m.ManagedCapabilities.ModelID)
		require.True(t, *m.SupportsTemperature)
		require.True(t, *m.CanDisableThinking)
		require.True(t, *m.ManagedCapabilities.Reasoning.DefaultEnabled)
		require.True(t, m.ManagedCapabilities.Reasoning.EffortRequiresThinking)
		cfg.Model = m.ID
		cfg.ProviderConnectionID = "account"
		b, err := json.Marshal(m)
		require.NoError(t, err)
		cfg.DiscoveredModelJSON = string(b)
		require.Equal(t, m.ManagedCapabilities, cfg.ManagedCapabilities())
	})
	t.Run("OpenAI account capabilities", func(t *testing.T) {
		cfg := models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture"}
		a := catalogModel(t, fixtureCatalog(t, "openai", cfg), "gpt-6.2-sol")
		b := catalogModel(t, fixtureCatalog(t, "openai2", cfg), "gpt-6.2-sol")
		require.NotContains(t, a.ServiceTiers, "ultrafast")
		require.Contains(t, b.ServiceTiers, "ultrafast")
		require.Contains(t, a.ReasoningEfforts, "ultra")
		require.NotEmpty(t, a.DefaultEffort)
		require.Positive(t, a.ContextWindow)
		require.Nil(t, a.SupportsTemperature, "missing metadata must not disable local support")
		cfg.Model = a.ID
		cfg.ProviderConnectionID = "account"
		raw, err := json.Marshal(a)
		require.NoError(t, err)
		cfg.DiscoveredModelJSON = string(raw)
		efforts, ok := cfg.DiscoveryEfforts()
		require.True(t, ok)
		require.NotContains(t, efforts, "ultra", "app restriction survives discovery")
	})
	t.Run("Anthropic nested capabilities", func(t *testing.T) {
		list := fixtureCatalog(t, "anthropic", models.LLMConfig{Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture"})
		require.Len(t, list, 14)
		m := catalogModel(t, list, "claude-fable-5-2")
		require.Equal(t, []string{"low", "medium", "high", "xhigh", "max"}, m.ReasoningEfforts)
		require.True(t, *m.SupportsAdaptiveThinking)
		require.False(t, *m.CanDisableThinking)
		require.True(t, *m.SupportsSearch)
		require.True(t, *m.SupportsCompaction)
		require.Contains(t, m.InputModalities, "pdf")
		require.Nil(t, m.SupportsTemperature)
	})
	t.Run("Gemini grouped reasoning", func(t *testing.T) {
		list := fixtureCatalog(t, "gemini", models.LLMConfig{Provider: models.ProviderGemini, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture", OAuthRefreshToken: "ov-gemini-v1:eyJhY2NvdW50X3R5cGUiOiJwZXJzb25hbCJ9"})
		m := catalogModel(t, list, "gemini-4-hydrogen")
		require.True(t, m.Visible)
		require.Equal(t, []string{"low", "medium", "high", "xhigh"}, m.ReasoningEfforts)
		require.Equal(t, "gemini-4-hydrogen-high", m.EffortModels["high"])
		require.Positive(t, m.ContextWindow)
		require.False(t, catalogModel(t, list, "tab_flash_lite_preview").Visible)
	})
}

func TestCompatibleNestedCapabilitiesStillSupported(t *testing.T) {
	c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		return response(`{"data":[{"id":"custom","capabilities":{"reasoning":{"supported":true,"supported_efforts":["high"]},"temperature":{"supported":false}}}]}`), nil
	})}}
	list, err := c.compatible(t.Context(), "https://example.test/models", http.Header{}, false)
	require.NoError(t, err)
	require.Equal(t, []string{"high"}, list[0].ReasoningEfforts)
	require.False(t, *list[0].SupportsTemperature)
}

// Updating snapshots is an explicit maintenance operation using sanitized,
// reviewed fixtures, never the developer's live credentials.
func TestBundledSnapshotsMatchCapturedResponses(t *testing.T) {
	for name, cfg := range map[string]models.LLMConfig{
		"openai":     {Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture"},
		"anthropic":  {Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture"},
		"gemini":     {Provider: models.ProviderGemini, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture", OAuthRefreshToken: "ov-gemini-v1:eyJhY2NvdW50X3R5cGUiOiJwZXJzb25hbCJ9"},
		"openvibely": {Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture", BaseURL: "https://openvibely.ai/inference/v1"},
	} {
		t.Run(name, func(t *testing.T) {
			want := fixtureCatalog(t, name, cfg)
			// Bootstrap menus must not expose hidden/internal entries. Raw Gemini
			// variants remain in the response fixture; grouped entries carry routing.
			visible := want[:0]
			for _, m := range want {
				if m.Visible {
					visible = append(visible, m)
				}
			}
			if os.Getenv("OV_UPDATE_PROVIDER_SNAPSHOTS") == "1" {
				b, err := json.MarshalIndent(visible, "", "  ")
				require.NoError(t, err)
				require.NoError(t, os.WriteFile("snapshots/"+name+".json", append(b, '\n'), 0644))
				return // go:embed is refreshed on the next build.
			}
			require.Equal(t, visible, Bundled(cfg))
			first := Bundled(cfg)
			first[0].Name = "mutated"
			require.NotEqual(t, "mutated", Bundled(cfg)[0].Name, "connections must not share mutable snapshots")
		})
	}
	require.Empty(t, snapshotName(models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey}))
	require.Empty(t, snapshotName(models.LLMConfig{Provider: models.ProviderGemini, AuthMethod: models.AuthMethodAPIKey}))
	require.Empty(t, Bundled(models.LLMConfig{Provider: models.ProviderOpenAICompatible, PresetSlug: "custom"}))
}

func TestDiscoveryWithoutDefaultRetainsLocalEffort(t *testing.T) {
	for _, id := range []string{"claude-fable-5-2", "claude-sonnet-4-6"} {
		cfg := models.LLMConfig{Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture", Model: id, ProviderConnectionID: "account"}
		m := catalogModel(t, fixtureCatalog(t, "anthropic", cfg), id)
		b, err := json.Marshal(m)
		require.NoError(t, err)
		cfg.DiscoveredModelJSON = string(b)
		require.Equal(t, models.NormalizeModelEffort(cfg.Provider, id, ""), cfg.EffectiveEffort())
		cfg.ReasoningEffort = "high"
		require.Equal(t, "high", cfg.EffectiveEffort())
	}
}

func TestAbsentVersusUnsupportedCapabilities(t *testing.T) {
	c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		return response(`{"data":[{"id":"absent","capabilities":{}},{"id":"unsupported","capabilities":{"effort":{"supported":false},"thinking":{"supported":false},"structured_outputs":{"supported":false}}}]}`), nil
	})}}
	list, err := c.anthropic(t.Context(), http.Header{})
	require.NoError(t, err)
	require.Nil(t, list[0].SupportsThinking)
	require.Nil(t, list[0].SupportsStructuredOutputs)
	require.Nil(t, list[0].ReasoningEfforts)
	require.False(t, *list[1].SupportsThinking)
	require.False(t, *list[1].SupportsStructuredOutputs)
	require.NotNil(t, list[1].ReasoningEfforts)
	require.Empty(t, list[1].ReasoningEfforts)
	b, err := json.Marshal(list)
	require.NoError(t, err)
	var saved []models.DiscoveredModel
	require.NoError(t, json.Unmarshal(b, &saved))
	require.Equal(t, list, saved)
}

func TestLegacyCompatibleReasoningDoesNotUseManagedSchema(t *testing.T) {
	c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		return response(`{"data":[{"id":"legacy","reasoning":{"mandatory":true,"supported_efforts":["high"]}}]}`), nil
	})}}
	list, err := c.compatible(t.Context(), "https://example.test/models", http.Header{}, false)
	require.NoError(t, err)
	require.Nil(t, list[0].ManagedCapabilities)
	require.Nil(t, list[0].SupportsThinking)
}
