package models

import (
	"encoding/json"
	"strings"
)

// Retired requires an explicit retirement. Hiding a model alone does not retire it.
func (m *DiscoveredModel) Retired() bool {
	return m != nil && strings.EqualFold(m.Lifecycle, "retired")
}

// DiscoveryMetadata is only populated by authenticated, persisted discovery.
// Check the ID so changing a model cannot accidentally reuse its capabilities.
func (c LLMConfig) DiscoveryMetadata() *DiscoveredModel {
	if c.ProviderConnectionID == "" || c.DiscoveredModelJSON == "" {
		return nil
	}
	var m DiscoveredModel
	if json.Unmarshal([]byte(c.DiscoveredModelJSON), &m) != nil || m.ID != c.Model {
		return nil
	}
	return &m
}
func (c LLMConfig) SupportedForConnection() bool {
	if c.DiscoveryMetadata() != nil {
		return true
	}
	return BuiltInModelSupportedForAuth(c.Provider, c.Model, c.AuthMethod)
}
func (c LLMConfig) DiscoveryEfforts() ([]string, bool) {
	m := c.DiscoveryMetadata()
	if m == nil || m.ReasoningEfforts == nil {
		return nil, false
	}
	efforts := make([]string, 0, len(m.ReasoningEfforts))
	for _, e := range m.ReasoningEfforts {
		// These Codex modes need orchestration beyond a fixed reasoning effort.
		// Do not expose them until the corresponding execution modes are supported.
		if c.Provider == ProviderOpenAI && (e == "ultra" || e == "persistent") {
			continue
		}
		efforts = append(efforts, e)
	}
	return efforts, true
}
func (c LLMConfig) EffectiveEffort() string {
	if efforts, ok := c.DiscoveryEfforts(); ok {
		for _, e := range efforts {
			if e == c.ReasoningEffort {
				return e
			}
		}
		fallback := c.DiscoveryMetadata().DefaultEffort
		if fallback == "" {
			// Discovery may advertise levels without specifying a default.
			// Preserve our established policy instead of choosing the lowest.
			fallback = NormalizeModelEffort(c.Provider, c.Model, "")
			if fallback == "" && c.ReasoningEffort == "" {
				return ""
			}
		}
		for _, e := range efforts {
			if e == fallback {
				return e
			}
		}
		if len(efforts) > 0 {
			return efforts[0]
		}
		return ""
	}
	return NormalizeModelEffort(c.Provider, c.Model, c.ReasoningEffort)
}

// ModelSpec overlays provider facts while preserving application transport and
// prompt choices. New models use conservative integration defaults.
func (c LLMConfig) ModelSpec() (ModelSpec, bool) {
	spec, known := LookupModel(c.Provider, c.Model)
	m := c.DiscoveryMetadata()
	if m == nil {
		return spec, known
	}
	spec.Provider = c.Provider
	spec.ID = m.ID
	spec.Label = m.Name
	if m.ContextWindow > 0 {
		spec.ContextWindow = m.ContextWindow
	}
	if m.MaxOutputTokens > 0 {
		spec.MaxOutputTokens = m.MaxOutputTokens
	}
	if efforts, ok := c.DiscoveryEfforts(); ok {
		spec.ReasoningEfforts = efforts
		spec.DefaultReasoningEffort = m.DefaultEffort
	}
	if m.SupportsSearch != nil {
		spec.SupportsWebSearch = *m.SupportsSearch
	}
	if m.SupportsTemperature != nil {
		spec.SupportsTemperature = *m.SupportsTemperature
	}
	if m.SupportsCompaction != nil {
		spec.SupportsNativeCompaction = *m.SupportsCompaction
		if c.Provider == ProviderAnthropic && *m.SupportsCompaction {
			spec.NativeCompactionStrategy = "compact_20260112"
		}
	}
	if m.SupportsAdaptiveThinking != nil {
		spec.UsesAdaptiveThinking = *m.SupportsAdaptiveThinking
	}
	// Required thinking, transport and prompt profiles remain app policy.
	if m.ServiceTiers != nil {
		spec.SupportsFastMode = false
		for _, tier := range m.ServiceTiers {
			if tier == "priority" || tier == "fast" {
				spec.SupportsFastMode = true
			}
		}
	}
	return spec, true
}
func (c LLMConfig) SupportsFastMode() bool { spec, _ := c.ModelSpec(); return spec.SupportsFastMode }

// ModelLabel returns the provider's model name or the model ID when the name is blank.
func (c LLMConfig) ModelLabel() string {
	if m := c.DiscoveryMetadata(); m != nil && strings.TrimSpace(m.Name) != "" {
		return m.Name
	}
	return c.Model
}

func (c LLMConfig) ModelDisplayName() string {
	if c.ProviderConnectionName == "" {
		return c.Name
	}
	return c.ModelLabel() + " · " + c.ProviderConnectionName
}
