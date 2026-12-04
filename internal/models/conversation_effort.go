package models

import "strings"

// ConversationEfforts is shared by the picker and override validation.
func ConversationEfforts(c LLMConfig) []string {
	if c.Provider == ProviderOpenAICompatible && c.PresetSlug == "openvibely" {
		caps := c.ManagedCapabilities()
		if caps == nil || caps.Reasoning == nil || !caps.Reasoning.Supported {
			return nil
		}
		if caps.Reasoning.EffortRequiresThinking && !c.ManagedThinkingEnabled(caps.Reasoning) {
			return nil
		}
		return caps.Reasoning.SupportedEfforts
	}
	if efforts, ok := c.DiscoveryEfforts(); ok {
		return efforts
	}
	if spec, ok := LookupModel(c.Provider, c.Model); ok {
		return spec.ReasoningEfforts
	}
	if c.Provider == ProviderOpenAICompatible {
		if IsGigaChat4(c.Model) {
			return []string{"instant", "reasoning"}
		}
		switch strings.ToLower(strings.TrimSpace(c.Model)) {
		case "qwen4-max":
			return []string{"low", "high", "xhigh"}
		case "kimi-k3":
			return []string{"low", "high", "max"}
		case "glm-5.2":
			return []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}
		}
	}
	return nil
}

func ValidConversationEffort(c LLMConfig, effort string) bool {
	for _, value := range ConversationEfforts(c) {
		if value == effort {
			return true
		}
	}
	return false
}

// IsGigaChat4 recognizes only the canonical served IDs, not custom aliases.
func IsGigaChat4(model string) bool {
	switch strings.TrimSpace(model) {
	case "ai-sage/GigaChat4-37B-A4B", "ai-sage/GigaChat4-708B-A41B":
		return true
	}
	return false
}
