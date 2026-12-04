package openai_compatible

import (
	"math"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestManagedReasoningBypassesModelOverrides(t *testing.T) {
	for _, model := range []string{"kimi-k2.6", "glm-5.3-flash", "deepseek-v4-flash", "ergo-1.0", "gemini-4-neon", "future-model"} {
		t.Run(model, func(t *testing.T) {
			_, body, err := compatibleRequestExtras(models.LLMConfig{PresetSlug: "openvibely", Model: model, ExtraBodyJSON: `{"reasoning":{"enabled":true}}`, ReasoningEffort: "high"})
			require.NoError(t, err)
			require.Equal(t, map[string]interface{}{"reasoning": map[string]interface{}{"enabled": true, "effort": "high"}}, body)
		})
	}
	_, body, err := compatibleRequestExtras(models.LLMConfig{PresetSlug: "openvibely", Model: "kimi-k2.6"})
	require.NoError(t, err)
	require.Empty(t, body, "old managed configs must use upstream defaults, without native Kimi injection")
	_, body, err = compatibleRequestExtras(models.LLMConfig{PresetSlug: "openvibely", Model: "deepseek-v4-flash", ExtraBodyJSON: `{"reasoning":{"enabled":false}}`})
	require.NoError(t, err)
	require.Equal(t, map[string]interface{}{"reasoning": map[string]interface{}{"enabled": false}}, body)
}

func TestManagedTemperatureUsesExistingValue(t *testing.T) {
	for _, model := range []string{"future-model", "kimi-k2.6", "glm-5.3-flash"} {
		for _, value := range []float64{0, 0.4} {
			cfg := models.LLMConfig{PresetSlug: "openvibely", Model: model, Temperature: value}
			require.Equal(t, value, compatibleTemperature(cfg), "existing settings must keep their value")
			cfg.ExtraBodyJSON = `{"_ov_temperature_supported":true,"temperature":1}`
			require.Equal(t, value, compatibleTemperature(cfg))
			_, body, err := compatibleRequestExtras(cfg)
			require.NoError(t, err)
			require.NotContains(t, body, "_ov_temperature_supported")
			require.NotContains(t, body, "temperature")
			cfg.ExtraBodyJSON = `{"_ov_temperature_supported":false}`
			require.True(t, math.IsNaN(compatibleTemperature(cfg)))
			require.Equal(t, value, cfg.Temperature)
		}
	}
}

func TestManagedConversationEffortOmittedWithThinkingOff(t *testing.T) {
	cfg := models.LLMConfig{Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely", Model: "future-model", ReasoningEffort: "max", ModelCapabilitiesJSON: `{"model_id":"future-model","reasoning":{"supported":true,"can_disable":true,"supported_efforts":["high","max"],"effort_requires_thinking":true}}`, ExtraBodyJSON: `{"reasoning":{"enabled":false,"effort":"max"}}`}
	_, body, err := compatibleRequestExtras(cfg)
	require.NoError(t, err)
	require.Equal(t, map[string]interface{}{"enabled": false}, body["reasoning"])
	cfg.ExtraBodyJSON = `{"reasoning":{"enabled":true}}`
	_, body, err = compatibleRequestExtras(cfg)
	require.NoError(t, err)
	require.Equal(t, map[string]interface{}{"enabled": true, "effort": "max"}, body["reasoning"])
	require.NotContains(t, body, "model_capabilities_json")
}
