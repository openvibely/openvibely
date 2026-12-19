package openai_compatible

import (
	"context"

	contracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	openaiclient "github.com/openvibely/openvibely/pkg/openai_client"
)

// PromptToolNames applies the same tool policy as the outgoing request. Both
// request assembly and context budgeting use this list for conditional guidance.
func PromptToolNames(req contracts.AgentRequest) []string {
	ctx := req.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	if req.DisableTools {
		return nil
	}
	chat := requestUsesChatStreaming(req)
	if chat && !req.Followup && req.ChatMode != models.ChatModePlan && contracts.RuntimeToolsFromContext(ctx) == nil {
		return nil
	}
	skip := taskSkipDefaultTools(ctx, req.AgentDefinition)
	filter := toolFilter(ctx, true, models.ChatModeOrchestrate, req.AgentDefinition)
	if chat {
		skip = chatSkipDefaultTools(ctx, req.Followup, req.ChatMode, req.AgentDefinition)
		filter = toolFilter(ctx, req.Followup, req.ChatMode, req.AgentDefinition)
	}
	var definitions []openaiclient.ToolDefinition
	if !skip {
		definitions = openaiclient.DefaultTools()
	}
	definitions = append(definitions, runtimeTools(ctx)...)
	var names []string
	for _, definition := range definitions {
		if filter == nil || filter(definition.Name) {
			names = append(names, definition.Name)
		}
	}
	return names
}
