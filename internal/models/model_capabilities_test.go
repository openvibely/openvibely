package models

import (
	"github.com/stretchr/testify/require"
	"testing"
)

func TestManagedConversationEfforts(t *testing.T) {
	c := LLMConfig{Provider: ProviderOpenAICompatible, PresetSlug: "openvibely", Model: "future-model", ModelCapabilitiesJSON: `{"model_id":"future-model","reasoning":{"supported":true,"can_disable":true,"supported_efforts":["high","max"],"effort_requires_thinking":true}}`}
	require.Equal(t, []string{"high", "max"}, ConversationEfforts(c))
	require.True(t, ValidConversationEffort(c, "max"))
	require.False(t, ValidConversationEffort(c, "medium"))
	c.ExtraBodyJSON = `{"reasoning":{"enabled":false}}`
	require.Empty(t, ConversationEfforts(c))
	require.False(t, ValidConversationEffort(c, "max"))
	c.ExtraBodyJSON = `{"reasoning":{"enabled":true}}`
	require.Equal(t, []string{"high", "max"}, ConversationEfforts(c))
	c.Model = "different-model"
	require.Empty(t, ConversationEfforts(c))
	c.Model = "glm-5.2" // A local rule must not substitute for omitted managed metadata.
	c.ModelCapabilitiesJSON = ""
	require.Empty(t, ConversationEfforts(c))
	c.PresetSlug = "zai_glm"
	require.NotEmpty(t, ConversationEfforts(c))
}
