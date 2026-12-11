package openai_compatible

import (
	"context"
	"testing"

	contracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestPromptToolNamesHonorsRuntimePolicy(t *testing.T) {
	for _, allowed := range []bool{false, true} {
		ctx := contracts.WithRuntimeTools(context.Background(), &contracts.RuntimeTools{
			SkipDefaultTools: true,
			Definitions:      []contracts.RuntimeToolDefinition{{Name: "read_file", Access: contracts.RuntimeToolAccessRead}},
			Filter:           func(name string) (bool, bool) { return allowed, true },
		})
		req := contracts.AgentRequest{Ctx: ctx, Operation: contracts.OperationTask}
		if allowed {
			require.Equal(t, []string{"read_file"}, PromptToolNames(req))
		} else {
			require.Empty(t, PromptToolNames(req))
		}
		req.DisableTools = true
		require.Empty(t, PromptToolNames(req))
	}
	req := contracts.AgentRequest{Operation: contracts.OperationStreaming, ChatMode: models.ChatModeOrchestrate}
	require.Empty(t, PromptToolNames(req))
	req.Followup = true
	require.Contains(t, PromptToolNames(req), "read_file")
}
