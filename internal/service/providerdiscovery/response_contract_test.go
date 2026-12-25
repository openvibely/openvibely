package providerdiscovery

import (
	"encoding/json"
	"net/http"
	"os"
	"testing"

	"github.com/openvibely/openvibely/internal/llm/contextlimits"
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
		require.Equal(t, "medium", m.DefaultEffort, "other groups retain their own default")
		neon := catalogModel(t, list, "gemini-4-neon")
		require.Equal(t, "high", neon.DefaultEffort)
		raw, err := json.Marshal(neon)
		require.NoError(t, err)
		cfg := models.LLMConfig{Provider: models.ProviderGemini, Model: neon.ID, ProviderConnectionID: "account", DiscoveredModelJSON: string(raw)}
		require.Equal(t, "gemini-4-neon-high", neon.EffortModels[cfg.EffectiveEffort()])
		cfg.ReasoningEffort = "low"
		require.Equal(t, "gemini-4-neon-low", neon.EffortModels[cfg.EffectiveEffort()], "explicit user selection wins")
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

// Bootstrap facts must track captured provider responses, subject to explicit
// app restrictions and conservative account entitlements.
func TestBundledCatalogMatchesCapturedResponses(t *testing.T) {
	for name, cfg := range map[string]models.LLMConfig{
		"openai":     {Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture"},
		"anthropic":  {Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture"},
		"gemini":     {Provider: models.ProviderGemini, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture", OAuthRefreshToken: "ov-gemini-v1:eyJhY2NvdW50X3R5cGUiOiJwZXJzb25hbCJ9"},
		"openvibely": {Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "fixture", BaseURL: "https://openvibely.ai/inference/v1"},
	} {
		t.Run(name, func(t *testing.T) {
			live := fixtureCatalog(t, name, cfg)
			bundled := Bundled(cfg)
			count := 0
			// The captured OpenAI response predates GPT-6.3 Astra. Its
			// documented fallback is covered separately below.
			if cfg.Provider == models.ProviderOpenAI {
				count++
			}
			// The captured Anthropic response predates Opus 5.6.
			if cfg.Provider == models.ProviderAnthropic {
				catalogModel(t, bundled, "claude-opus-5-6")
				count++
			}
			for _, want := range live {
				if !want.Visible {
					continue
				}
				count++
				got := catalogModel(t, bundled, want.ID)
				require.Equal(t, want.ContextWindow, got.ContextWindow, want.ID)
				require.Equal(t, want.MaxOutputTokens, got.MaxOutputTokens, want.ID)
				require.Equal(t, want.MaxContextWindow, got.MaxContextWindow, want.ID)
				if want.ReasoningEfforts != nil {
					levels := make([]string, 0, len(want.ReasoningEfforts))
					for _, e := range want.ReasoningEfforts {
						if cfg.Provider != models.ProviderOpenAI || e != "ultra" {
							levels = append(levels, e)
						}
					}
					require.Equal(t, levels, got.ReasoningEfforts, want.ID)
				}
				// Anthropic does not supply defaults.
				if want.DefaultEffort != "" {
					require.Equal(t, want.DefaultEffort, got.DefaultEffort, want.ID)
				}
				if want.SupportsSearch != nil {
					require.Equal(t, want.SupportsSearch, got.SupportsSearch, want.ID)
				}
				if want.SupportsCompaction != nil {
					require.Equal(t, want.SupportsCompaction, got.SupportsCompaction, want.ID)
				}
				if want.SupportsTemperature != nil {
					require.Equal(t, want.SupportsTemperature, got.SupportsTemperature, want.ID)
				}
				require.Equal(t, want.EffortModels, got.EffortModels, want.ID)
				require.Equal(t, want.ManagedCapabilities, got.ManagedCapabilities, want.ID)
				require.Equal(t, want.InputModalities, got.InputModalities, want.ID)
			}
			require.Len(t, bundled, count)
			first := Bundled(cfg)
			first[0].Name = "mutated"
			if len(first[0].ReasoningEfforts) > 0 {
				first[0].ReasoningEfforts[0] = "mutated"
			}
			if first[0].SupportsThinking != nil {
				*first[0].SupportsThinking = false
			}
			require.Equal(t, bundled, Bundled(cfg), "connections cannot mutate the shared catalog")
		})
	}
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

func TestGPT63AstraBundledForBothOpenAIAuthMethods(t *testing.T) {
	for _, auth := range []models.AuthMethod{models.AuthMethodAPIKey, models.AuthMethodOAuth} {
		t.Run(string(auth), func(t *testing.T) {
			cfg := models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: auth, Model: "gpt-6.3-astra"}
			m := catalogModel(t, Bundled(cfg), cfg.Model)
			require.True(t, m.Visible)
			require.Equal(t, "GPT-6.3 Astra", m.Name)
			require.Equal(t, 272000, m.ContextWindow)
			require.Equal(t, 872000, m.MaxContextWindow)
			require.Zero(t, m.MaxOutputTokens, "use the same default output reservation as earlier Astra models")
			require.Equal(t, []string{"low", "medium", "high", "xhigh", "max"}, m.ReasoningEfforts)
			require.Equal(t, "medium", m.DefaultEffort)
			require.Equal(t, "0.177.1", m.MinimumClientVersion)
			require.True(t, models.BuiltInModelSupportedForAuth(cfg.Provider, cfg.Model, auth))
		})
	}
	spec, ok := models.LookupModel(models.ProviderOpenAI, "gpt-6.3-astra")
	require.True(t, ok)
	require.Equal(t, models.PromptProfileCodexGPT63Astra, spec.PromptProfile)
	require.True(t, spec.GPT6Workflow)
	require.True(t, spec.SupportsNativeCompaction)
	require.True(t, spec.SupportsResponsesWebSearch)
	require.False(t, spec.SupportsTemperature)
}

func TestCatalogFallbackPreservesAppPolicyAndProviderScope(t *testing.T) {
	openai := models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth}
	sol := catalogModel(t, Bundled(openai), "gpt-6.2-sol")
	require.NotContains(t, sol.ReasoningEfforts, "ultra")
	require.NotContains(t, sol.ServiceTiers, "ultrafast", "bootstrap cannot assume either account's entitlement")
	for _, m := range Bundled(openai) {
		require.NotEqual(t, "gpt-5.6-sol", m.ID, "hidden models must not be bootstrap choices")
	}
	direct, _ := models.LookupModel(models.ProviderOpenAI, "gpt-6.2-sol")
	managed := catalogModel(t, Bundled(models.LLMConfig{Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodOAuth}), "gpt-6.2-sol")
	require.Equal(t, 500000, direct.ContextWindow)
	require.Equal(t, 1050000, managed.ContextWindow)
	require.Equal(t, 8192, managed.MaxOutputTokens)
	_, ok := models.LookupModel(models.ProviderOpenAICompatible, "gpt-6.2-sol")
	require.False(t, ok, "arbitrary compatible servers must not inherit OV facts")
	// Direct Anthropic capacity is a fact; opting into it is a separate app setting.
	claude := models.LLMConfig{Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodOAuth, Model: "claude-haiku-5-5", ProviderConnectionID: "work"}
	m := catalogModel(t, Bundled(claude), claude.Model)
	require.Equal(t, 1000000, m.ContextWindow)
	raw, err := json.Marshal(m)
	require.NoError(t, err)
	claude.DiscoveredModelJSON = string(raw)
	claude.ProviderContextWindow = m.ContextWindow
	require.Equal(t, 200000, contextlimits.Resolve(claude).EffectiveInputWindow)
	claude.ContextWindow = 1000000
	require.Equal(t, 1000000, contextlimits.Resolve(claude).EffectiveInputWindow)
	require.True(t, *m.SupportsSearch)
	require.True(t, *m.SupportsCompaction)
	// Mutating one connection's nested metadata cannot alter the next fallback.
	cfg := models.LLMConfig{Provider: models.ProviderGemini, AuthMethod: models.AuthMethodOAuth, OAuthRefreshToken: "ov-gemini-v1:eyJhY2NvdW50X3R5cGUiOiJwZXJzb25hbCJ9"}
	neon := catalogModel(t, Bundled(cfg), "gemini-4-neon")
	neon.EffortModels["high"] = "other-account"
	require.Equal(t, "gemini-4-neon-high", catalogModel(t, Bundled(cfg), "gemini-4-neon").EffortModels["high"])
	managed.ManagedCapabilities.Reasoning.SupportedEfforts[0] = "mutated"
	require.Equal(t, "low", catalogModel(t, Bundled(models.LLMConfig{Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", AuthMethod: models.AuthMethodAPIKey}), "gpt-6.2-sol").ManagedCapabilities.Reasoning.SupportedEfforts[0])
}
