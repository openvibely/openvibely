package handler

import (
	"net/url"
	"os"
	"os/exec"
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

func TestManagedTemperatureModal(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node unavailable")
	}
	source, err := os.ReadFile("../../web/templates/pages/models.templ")
	require.NoError(t, err)
	text := string(source)
	start := strings.Index(text, "function updateTemperatureField(provider, model)")
	end := strings.Index(text[start:], "var managedWorkspace") + start
	script := `
 const assert=require('assert');
 const elements={};
 const document={getElementById:id=>elements[id]||(elements[id]={dataset:{},value:'',classList:{toggle(){}},removeAttribute(n){delete this[n]}})};
 function isOpenAICompatibleProvider(p){return p==='managed'}
 function openAICompatiblePresetForProvider(){return 'openvibely'}
 function modelSupportsTemperature(){return true}
 const openAICompatibleDiscoveredModels={};
 ` + text[start:end] + `
 const input=document.getElementById('model_temperature'); input.value='0';
 const state=document.getElementById('model_managed_temperature_state');
 const thinking=document.getElementById('model_managed_thinking');
 updateTemperatureField('managed','a'); assert(input.disabled); assert.equal(state.value,'pending');
 openAICompatibleDiscoveredModels.a={temperature:{supported:true,requires_thinking_disabled:true}};
 thinking.value='enabled'; updateTemperatureField('managed','a'); assert(input.disabled); assert.equal(state.value,'unsupported');
 thinking.value='disabled'; updateTemperatureField('managed','a'); assert(!input.disabled); assert.equal(input.value,'0');
 input.value='0'; updateTemperatureField('managed','a'); assert.equal(input.value,'0');
 thinking.value='enabled'; updateTemperatureField('managed','a'); assert(input.disabled);
 thinking.value='disabled'; updateTemperatureField('managed','a'); assert.equal(input.value,'0');
 openAICompatibleDiscoveredModels.b={}; updateTemperatureField('managed','b'); assert(input.disabled); assert.equal(state.value,'unsupported');
 openAICompatibleDiscoveredModels.c={temperature:{supported:false}}; updateTemperatureField('managed','c'); assert(input.disabled);
 input.value='0.4'; input.dataset.model='saved'; updateTemperatureField('managed','saved'); assert.equal(input.value,'0.4');
 openAICompatibleDiscoveredModels.saved={temperature:{supported:true,}};
 updateTemperatureField('managed','saved'); assert.equal(input.value,'0.4'); assert(!input.disabled);
 updateTemperatureField('other','saved'); assert(state.disabled); assert(!input.disabled);
 `
	out, err := exec.Command(node, "-e", script).CombinedOutput()
	require.NoError(t, err, string(out))
}
