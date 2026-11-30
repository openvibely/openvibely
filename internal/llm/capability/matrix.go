package capability

import (
	"strings"

	"github.com/openvibely/openvibely/internal/models"
)

// Features captures coarse provider/model capabilities used for routing and docs.
type Features struct {
	Vision    bool
	Streaming bool
	Tools     bool
}

// ForAgent returns a conservative capability profile for the configured agent.
func ForAgent(agent models.LLMConfig) Features {
	f := Features{Streaming: true, Tools: true}

	switch agent.Provider {
	case models.ProviderAnthropic:
		f.Vision = agent.IsAnthropicAPIKey() || agent.IsOAuth()
	case models.ProviderOpenAI:
		// Direct OpenAI API/OAuth supports multimodal attachments.
		f.Vision = agent.IsOpenAIAPIKey() || agent.IsOpenAIOAuth()
	case models.ProviderGemini:
		f.Vision = true
	case models.ProviderOpenAICompatible:
		// Z.AI documents GLM-5.4 images via Coding Plan Chat Completions:
		// https://docs.z.ai/devpack/latest-model
		// Keep standard API access and other compatible models conservative.
		f.Vision = strings.TrimSpace(agent.Model) == "glm-5.4" &&
			strings.TrimRight(strings.TrimSpace(agent.BaseURL), "/") == "https://api.z.ai/api/coding/paas/v4"
	case models.ProviderOllama:
		// Image attachments use the shared Chat Completions content parts.
		f.Vision = true
	default:
		f.Vision = false
	}

	// Defensive model hint: if model name explicitly suggests no vision, downgrade.
	m := strings.ToLower(strings.TrimSpace(agent.Model))
	if strings.Contains(m, "text-only") || strings.Contains(m, "-text") {
		f.Vision = false
	}

	return f
}
