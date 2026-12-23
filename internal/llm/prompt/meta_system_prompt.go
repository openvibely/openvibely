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
// suffix. Require a family prefix so unrelated names are not matched.
func compatibleBasePrompt(model string, autonomous bool, tools ...string) string {
	name := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	// Endpoint suffixes are not part of the bundled model registry key.
	name, _, _ = strings.Cut(name, ":")
	switch {
	case strings.HasPrefix(name, "muse-"):
		return MetaAgentSystemPrompt
	case strings.HasPrefix(name, "gpt-"):
		return CodexSystemPrompt(name)
	case name == "claude-opus-5.6":
		return anthropicSnapshot("claude-opus-5-6")
	case strings.HasPrefix(name, "claude-"):
		return anthropicSnapshot(name)
	case strings.HasPrefix(name, "gemini-"):
		return GoogleBasePrompt(name, autonomous, tools)
	}
	return AgentSystemPrompt
}

func BuildCompatibleAgentSystemPrompt(model, projectInstructions string, workDir ...string) string {
	return BuildCompatibleAgentSystemPromptWithTools(model, projectInstructions, nil, workDir...)
}

func BuildCompatibleAgentSystemPromptWithTools(model, projectInstructions string, tools []string, workDir ...string) string {
	return buildAgentSystemPrompt(compatibleBasePrompt(model, true, tools...), projectInstructions, workDir...)
}

func BuildCompatibleChatSystemPrompt(model string, followup bool, mode models.ChatMode, context string, restrict bool, tools ...string) string {
	return buildChatSystemPrompt(compatibleBasePrompt(model, followup, tools...), followup, mode, context, restrict)
}
