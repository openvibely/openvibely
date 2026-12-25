package handler

import (
	"net/url"
	"strings"
	"testing"

	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestManagedTemperatureDiscovery(t *testing.T) {
	raw := `{"data":[{"id":"future-model","temperature":{"supported":true,"requires_thinking_disabled":true}}]}`
	decoded, err := decodeOpenAICompatibleModels(strings.NewReader(raw))
	require.NoError(t, err)
	require.Len(t, decoded, 1)
	require.NotNil(t, decoded[0].Temperature)
	require.True(t, decoded[0].Temperature.RequiresThinkingDisabled)
	var payload any
	require.NoError(t, llmcustomauth.DecodeMetadataJSON(strings.NewReader(raw), &payload, "test"))
	enriched := enrichOpenAICompatibleModels(payload, llmcustomauth.Config{})
	require.Equal(t, decoded, enriched)
}

func TestManagedTemperatureForm(t *testing.T) {
	for _, reasoning := range []string{"supported", "unsupported"} {
		cfg := &models.LLMConfig{Model: "future-model", ExtraBodyJSON: `{"temperature":0.8,"reasoning":{"enabled":true}}`}
		form := ownerFormValues(url.Values{"provider": {"openai_compatible_openvibely"}, "managed_reasoning_state": {reasoning}, "managed_temperature_state": {"supported"}, "temperature": {"0"}})
		require.NoError(t, applyOpenAICompatibleForm(form, cfg))
		require.Contains(t, cfg.ExtraBodyJSON, `"_ov_temperature_supported":true`)
		require.NotContains(t, cfg.ExtraBodyJSON, `"temperature":`)
		require.Zero(t, cfg.Temperature)
		form["managed_temperature_state"] = []string{"unsupported"}
		require.NoError(t, applyOpenAICompatibleForm(form, cfg))
		require.NotContains(t, cfg.ExtraBodyJSON, `"temperature"`)
	}
	for _, value := range []string{"", "NaN", "Inf", "oops"} {
		cfg := &models.LLMConfig{}
		form := ownerFormValues(url.Values{"provider": {"openai_compatible_openvibely"}, "managed_temperature_state": {"supported"}, "temperature": {value}})
		require.Error(t, applyOpenAICompatibleForm(form, cfg), value)
	}
	cfg := &models.LLMConfig{Temperature: 0.4, ExtraBodyJSON: `{"_ov_temperature_supported":true}`}
	require.NoError(t, applyOpenAICompatibleForm(ownerFormValues(url.Values{"provider": {"openai_compatible_openvibely"}, "managed_temperature_state": {"pending"}}), cfg))
	require.JSONEq(t, `{"_ov_temperature_supported":true}`, cfg.ExtraBodyJSON)
	require.Equal(t, 0.4, cfg.Temperature)
}
