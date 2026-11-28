package capability

import (
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestForAgent_Vision(t *testing.T) {
	cases := []struct {
		name     string
		agent    models.LLMConfig
		visionOK bool
	}{
		{"anthropic unsupported", models.LLMConfig{Provider: models.ProviderAnthropic, AuthMethod: "unsupported"}, false},
		{"anthropic apikey", models.LLMConfig{Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodAPIKey}, true},
		{"openai oauth", models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth}, true},
		{"openai unsupported", models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: "unsupported"}, false},
		{"ollama", models.LLMConfig{Provider: models.ProviderOllama}, true},
	}

	for _, tc := range cases {
		got := ForAgent(tc.agent)
		if got.Vision != tc.visionOK {
			t.Fatalf("%s: expected vision=%v got %v", tc.name, tc.visionOK, got.Vision)
		}
	}
}

func TestForAgent_ZAICodingPlanVision(t *testing.T) {
	const codingURL = "https://api.z.ai/api/coding/paas/v4"
	for _, tc := range []struct {
		model, baseURL string
		vision         bool
	}{
		{"glm-5.4", codingURL, true},
		{"glm-5.4", codingURL + "/", true},
		{"glm-5.3", codingURL, false},
		{"glm-5.3-flash", codingURL, false},
		{"glm-5.4-preview", codingURL, false},
		{"vendor/model", codingURL, false},
		{"glm-5.4", "https://api.z.ai/api/paas/v4/", false},
		{"glm-5.4", "https://other.example/v1", false},
		{"glm-5.4", "", false},
	} {
		t.Run(tc.model+tc.baseURL, func(t *testing.T) {
			got := ForAgent(models.LLMConfig{Provider: models.ProviderOpenAICompatible, Model: tc.model, BaseURL: tc.baseURL, PresetSlug: "zai_coding_plan"})
			if got.Vision != tc.vision || !got.Streaming || !got.Tools {
				t.Fatalf("unexpected capabilities: %+v", got)
			}
		})
	}
}
