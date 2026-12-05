package providerdiscovery

import (
	"embed"
	"encoding/json"

	"github.com/openvibely/openvibely/internal/models"
	gemini "github.com/openvibely/openvibely/pkg/gemini_client"
)

// Snapshots use the same schema as the per-connection persistent cache.
//
//go:embed snapshots/*.json
var snapshots embed.FS

func snapshotName(cfg models.LLMConfig) string {
	if cfg.Provider == models.ProviderOpenAICompatible && cfg.PresetSlug == "openvibely" {
		return "openvibely"
	}
	if cfg.AuthMethod != models.AuthMethodOAuth {
		return ""
	}
	switch cfg.Provider {
	case models.ProviderOpenAI:
		return "openai"
	case models.ProviderAnthropic:
		return "anthropic"
	case models.ProviderGemini:
		if gemini.OAuthAuthMethod(cfg.OAuthRefreshToken) == "consumer" {
			return "gemini"
		}
	}
	return ""
}

// Bundled is a conservative bootstrap catalog. Once an account has returned a
// catalog, only its persisted snapshot may be used during an outage.
func Bundled(cfg models.LLMConfig) []models.DiscoveredModel {
	var out []models.DiscoveredModel
	if name := snapshotName(cfg); name != "" {
		if raw, err := snapshots.ReadFile("snapshots/" + name + ".json"); err == nil && json.Unmarshal(raw, &out) == nil && len(out) > 0 {
			return out
		}
	}
	out = nil
	for _, m := range models.ProviderModels(cfg.Provider) {
		if !models.BuiltInModelSupportedForAuth(cfg.Provider, m.ID, cfg.AuthMethod) {
			continue
		}
		out = append(out, models.DiscoveredModel{ID: m.ID, Name: m.Label, Visible: true, ContextWindow: m.ContextWindow, MaxOutputTokens: m.MaxOutputTokens, ReasoningEfforts: m.ReasoningEfforts, DefaultEffort: m.DefaultReasoningEffort, SupportsTemperature: boolptr(m.SupportsTemperature), SupportsSearch: boolptr(m.SupportsWebSearch), SupportsCompaction: boolptr(m.SupportsNativeCompaction)})
	}
	return out
}
func boolptr(v bool) *bool { return &v }
