package prompt

import (
	_ "embed"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
)

// MetaAgentSystemPrompt provides coding instructions for Muse models in OV.
//
//go:embed meta_system_prompt.md
var MetaAgentSystemPrompt string

// compatibleBasePrompt selects by model family, not endpoint or account type.
// Routers may prefix a model with a vendor path or append a pricing/quantization
// suffix. Require the muse- family prefix so unrelated names are not matched.
func compatibleBasePrompt(model string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	if strings.HasPrefix(name, "muse-") {
		return MetaAgentSystemPrompt
	}
	return AgentSystemPrompt
}

func BuildCompatibleAgentSystemPrompt(model, projectInstructions string, workDir ...string) string {
	return buildAgentSystemPrompt(compatibleBasePrompt(model), projectInstructions, workDir...)
}

func BuildCompatibleChatSystemPrompt(model string, followup bool, mode models.ChatMode, context string, restrict bool) string {
	return buildChatSystemPrompt(compatibleBasePrompt(model), followup, mode, context, restrict)
}
