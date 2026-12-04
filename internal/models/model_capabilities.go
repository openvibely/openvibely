package models

import "encoding/json"

// ModelCapabilities is a saved snapshot of the managed catalog entry. ModelID
// prevents metadata from being reused after changing the configured model.
type ModelCapabilities struct {
	ModelID     string                   `json:"model_id"`
	Reasoning   *ReasoningCapabilities   `json:"reasoning,omitempty"`
	Temperature *TemperatureCapabilities `json:"temperature,omitempty"`
}

type ReasoningCapabilities struct {
	Supported              bool     `json:"supported"`
	CanDisable             bool     `json:"can_disable"`
	DefaultEnabled         *bool    `json:"default_enabled,omitempty"`
	SupportedEfforts       []string `json:"supported_efforts"`
	DefaultEffort          string   `json:"default_effort,omitempty"`
	EffortRequiresThinking bool     `json:"effort_requires_thinking"`
}

type TemperatureCapabilities struct {
	Supported                bool `json:"supported"`
	RequiresThinkingDisabled bool `json:"requires_thinking_disabled"`
}

func (c LLMConfig) ManagedCapabilities() *ModelCapabilities {
	if c.Provider != ProviderOpenAICompatible || c.PresetSlug != "openvibely" {
		return nil
	}
	if m := c.DiscoveryMetadata(); m != nil && m.ManagedCapabilities != nil {
		return m.ManagedCapabilities
	}
	var caps ModelCapabilities
	if json.Unmarshal([]byte(c.ModelCapabilitiesJSON), &caps) != nil || caps.ModelID != c.Model {
		return nil
	}
	return &caps
}

func (c LLMConfig) ManagedThinkingEnabled(caps *ReasoningCapabilities) bool {
	if caps == nil || !caps.Supported {
		return false
	}
	if !caps.CanDisable {
		return true
	}
	var body struct {
		Reasoning struct {
			Enabled *bool `json:"enabled"`
		} `json:"reasoning"`
	}
	_ = json.Unmarshal([]byte(c.ExtraBodyJSON), &body)
	if body.Reasoning.Enabled != nil {
		return *body.Reasoning.Enabled
	}
	return caps.DefaultEnabled == nil || *caps.DefaultEnabled
}
