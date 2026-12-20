package models

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestOpenAIDiscoveredExecutionModesAreNotEfforts(t *testing.T) {
	metadata := DiscoveredModel{
		ID:               "gpt-6.3-astra",
		ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max", "ultra", "persistent"},
		DefaultEffort:    "medium",
	}
	raw, err := json.Marshal(metadata)
	require.NoError(t, err)
	cfg := LLMConfig{Provider: ProviderOpenAI, Model: metadata.ID, ProviderConnectionID: "account", DiscoveredModelJSON: string(raw)}
	want := []string{"low", "medium", "high", "xhigh", "max"}
	efforts, ok := cfg.DiscoveryEfforts()
	require.True(t, ok)
	require.Equal(t, want, efforts)
	require.Equal(t, want, ConversationEfforts(cfg))
	spec, ok := cfg.ModelSpec()
	require.True(t, ok)
	require.Equal(t, want, spec.ReasoningEfforts)
	for _, mode := range []string{"ultra", "persistent"} {
		require.False(t, ValidConversationEffort(cfg, mode))
		cfg.ReasoningEffort = mode
		require.Equal(t, "medium", cfg.EffectiveEffort(), "saved unsupported mode must use the provider default")
	}
	cfg.ReasoningEffort = "max"
	require.Equal(t, "max", cfg.EffectiveEffort())
	// Preserve the provider response and leave other providers' vocabularies alone.
	require.Equal(t, metadata.ReasoningEfforts, cfg.DiscoveryMetadata().ReasoningEfforts)
	cfg.Provider = ProviderOpenAICompatible
	require.Equal(t, metadata.ReasoningEfforts, ConversationEfforts(cfg))
}
