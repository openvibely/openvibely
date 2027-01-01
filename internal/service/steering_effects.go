package service

import (
	"context"
	"encoding/json"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Native actions can outlive the tool call when human approval is required.
// Carry only the server-assigned execution ID, never a model argument.
type steeredToolKey struct{}

func steeredToolExecution(ctx context.Context) string {
	id, _ := ctx.Value(steeredToolKey{}).(string)
	return id
}

// GuardSteeredTools covers actions taken after the model has received input.
// The model call may have outlived a participant's privileges. Never modify
// the shared tool registry or let denial fall through to a default executor.
func GuardSteeredTools(tools *llmcontracts.RuntimeTools, inputs persistence.ThreadInputStore, execution string) *llmcontracts.RuntimeTools {
	if inputs == nil || execution == "" || tools == nil || tools.Executor == nil {
		return tools
	}
	guarded := *tools
	guarded.Executor = func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
		if err := CheckSteeringParticipants(ctx, inputs, execution); err != nil {
			return "Could not verify execution permissions.", true, true, err
		}
		return tools.Executor(context.WithValue(ctx, steeredToolKey{}, execution), name, input)
	}
	return &guarded
}
