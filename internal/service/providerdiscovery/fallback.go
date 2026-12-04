package providerdiscovery

import "github.com/openvibely/openvibely/internal/models"

// Bundled is a conservative bootstrap catalog. Once an account has returned a
// catalog, only its persisted snapshot may be used during an outage.
func Bundled(cfg models.LLMConfig) []models.DiscoveredModel {
	var out []models.DiscoveredModel
	for _, m := range models.ProviderModels(cfg.Provider) {
		if !models.BuiltInModelSupportedForAuth(cfg.Provider, m.ID, cfg.AuthMethod) {
			continue
		}
		out = append(out, models.DiscoveredModel{ID: m.ID, Name: m.Label, Visible: true, ContextWindow: m.ContextWindow, MaxOutputTokens: m.MaxOutputTokens, ReasoningEfforts: m.ReasoningEfforts, DefaultEffort: m.DefaultReasoningEffort, SupportsTemperature: boolptr(m.SupportsTemperature), SupportsSearch: boolptr(m.SupportsWebSearch), SupportsCompaction: boolptr(m.SupportsNativeCompaction)})
	}
	return out
}
func boolptr(v bool) *bool { return &v }
