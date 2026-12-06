package components

import (
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestPickerDefaultDetail(t *testing.T) {
	agent := models.LLMConfig{ID: "account-model", Provider: models.ProviderAnthropic, Model: "claude-opus-5-5", ProviderConnectionID: "account", ProviderConnectionName: "Anthropic", DiscoveredModelJSON: `{"id":"claude-opus-5-5","name":"Claude Opus 5.5"}`}
	for _, tc := range []struct{ name, connection, want string }{
		{"provider named connection", "Anthropic", "Claude Opus 5.5 · Anthropic"},
		{"custom connection", "Work", "Claude Opus 5.5 · Work"},
		{"unnamed connection", "", "Claude Opus 5.5 · Anthropic"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent.ProviderConnectionName = tc.connection
			if got := pickerDefaultDetail([]models.LLMConfig{agent}, agent.ID); got != tc.want {
				t.Fatalf("got %q, want %q", got, tc.want)
			}
		})
	}
	agent.DiscoveredModelJSON = ""
	if got := pickerDefaultDetail([]models.LLMConfig{agent}, agent.ID); got != "claude-opus-5-5 · Anthropic" {
		t.Fatalf("model ID fallback: %q", got)
	}
	if got := pickerDefaultDetail(nil, ""); got != "" {
		t.Fatalf("missing default: %q", got)
	}
}
