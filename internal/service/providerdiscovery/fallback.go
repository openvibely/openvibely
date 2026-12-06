package providerdiscovery

import (
	"sort"

	"github.com/openvibely/openvibely/internal/models"
	gemini "github.com/openvibely/openvibely/pkg/gemini_client"
)

// Bundled uses the maintained Go catalog. A successful account-specific cache
// always takes precedence; this bootstrap list does not establish account access.
func Bundled(cfg models.LLMConfig) []models.DiscoveredModel {
	var out []models.DiscoveredModel
	for _, spec := range models.ProviderModels(cfg.Provider) {
		if spec.PresetSlug != cfg.PresetSlug && (spec.PresetSlug != "" || cfg.Provider == models.ProviderOpenAICompatible) {
			continue
		}
		if !models.BuiltInModelSupportedForAuth(cfg.Provider, spec.ID, cfg.AuthMethod) {
			continue
		}
		// Personal Google OAuth has a different catalog from Code Assist/API keys.
		oauthCatalog := cfg.AuthMethod == models.AuthMethodOAuth && (cfg.Provider != models.ProviderGemini || gemini.OAuthAuthMethod(cfg.OAuthRefreshToken) == "consumer")
		if oauthCatalog && !spec.OAuthListed {
			continue
		}
		efforts := spec.ReasoningEfforts
		if oauthCatalog && spec.OAuthReasoningEfforts != nil {
			efforts = spec.OAuthReasoningEfforts
		}
		contextWindow := spec.ContextWindow
		if spec.CatalogContextWindow > 0 {
			contextWindow = spec.CatalogContextWindow
		}
		out = append(out, models.DiscoveredModel{
			ID: spec.ID, Name: spec.Label, Visible: true,
			ContextWindow: contextWindow, MaxContextWindow: spec.MaxContextWindow, MaxOutputTokens: spec.MaxOutputTokens,
			ReasoningEfforts: efforts, DefaultEffort: spec.DefaultReasoningEffort,
			SupportsTemperature: boolPtr(spec.SupportsTemperature), SupportsSearch: boolPtr(spec.SupportsWebSearch), SupportsCompaction: boolPtr(spec.SupportsNativeCompaction),
			SupportsThinking: spec.SupportsThinking, SupportsAdaptiveThinking: spec.SupportsAdaptiveThinking, CanDisableThinking: spec.CanDisableThinking,
			SupportsStructuredOutputs: spec.SupportsStructuredOutputs, SupportsParallelTools: spec.SupportsParallelTools,
			InputModalities: spec.InputModalities, ServiceTiers: spec.ServiceTiers, EffortModels: spec.EffortModels,
			ManagedCapabilities: spec.ManagedCapabilities, Lifecycle: spec.Lifecycle, MinimumClientVersion: spec.MinimumClientVersion,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}
