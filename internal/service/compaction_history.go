package service

import (
	"encoding/json"
	"github.com/openvibely/openvibely/internal/llm/jsonview"
	"github.com/openvibely/openvibely/internal/llm/requestjson"
	"strings"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmprompt "github.com/openvibely/openvibely/internal/llm/prompt"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/pkg/attachmentcontext"
	"github.com/openvibely/openvibely/pkg/channelcontext"
	"github.com/openvibely/openvibely/pkg/executionenv"
	"github.com/openvibely/openvibely/pkg/managedcontext"
)

// Rebuild current application context before committing replacement history.
// Adapters append dynamic context updates at dispatch.
func restoreCompactedApplicationContext(req llmcontracts.AgentRequest, history []models.Execution, original ...[]models.Execution) []models.Execution {
	out := make([]models.Execution, 0, len(history)+4)
	var saved []models.Execution
	// Replacement construction drops application messages. Recover their saved
	// values before refreshing from current sources, which may be unavailable.
	for _, source := range original {
		messages, _ := summaryUserHistoryInput(req.Agent.Provider, source)
		for _, raw := range messages {
			fields, err := jsonview.FoldedFields(raw)
			if err != nil {
				continue
			}
			var role string
			if json.Unmarshal(fields["role"], &role) != nil || role != "user" {
				continue
			}
			content := fields["content"]
			if len(fields["content_blocks"]) > 0 {
				content = fields["content_blocks"]
			}
			var text string
			if json.Unmarshal(content, &text) != nil {
				var blocks []struct{ Type, Text string }
				var joined strings.Builder
				_ = json.Unmarshal(content, &blocks)
				for _, block := range blocks {
					if block.Type == "text" || block.Type == "input_text" {
						joined.WriteString(block.Text)
					}
				}
				text = joined.String()
			}
			if llmprompt.IsApplicationContext(text) {
				saved = append(saved, models.Execution{PromptSent: text, Status: models.ExecCompleted, ContextKind: "application"})
			}
		}
	}
	for _, execution := range history {
		if llmprompt.IsApplicationContext(execution.PromptSent) {
			saved = append(saved, execution)
		} else {
			out = append(out, execution)
		}
	}
	read := func(execution models.Execution) (string, string) { return "user", execution.PromptSent }
	makeContext := func(text string) models.Execution {
		return models.Execution{PromptSent: text, Status: models.ExecCompleted, ContextKind: "application"}
	}
	// A missing source (for example while restoring a checkpoint) keeps its
	// saved context. An explicitly disabled index supplies a notice instead of the old index.
	saved = managedcontext.Ensure(req.Ctx, saved, read, makeContext)
	saved = attachmentcontext.Ensure(req.Ctx, saved, read, makeContext)
	saved = channelcontext.Ensure(req.Ctx, saved, read, makeContext)
	var restored []models.Execution
	if !req.RawDirectPrompt && !req.LifecycleHookCall {
		restored = append(restored, makeContext(executionenv.Context(req.WorkDir)))
	}
	for _, marker := range []string{managedcontext.Marker, attachmentcontext.Marker, channelcontext.Marker} {
		for i := len(saved) - 1; i >= 0; i-- {
			if strings.HasPrefix(saved[i].PromptSent, marker+"\n") {
				restored = append(restored, makeContext(saved[i].PromptSent))
				break
			}
		}
	}

	// Place before the last real user message, or the summary
	// when there is no retained user message.
	at := len(out)
	for i := len(out) - 1; i >= 0; i-- {
		if out[i].PromptSent != "" {
			at = i
			if !llmprompt.IsCompactionContext(out[i].PromptSent) {
				break
			}
		}
	}
	result := append([]models.Execution(nil), out[:at]...)
	result = append(result, restored...)
	return append(result, out[at:]...)
}

// Injected context already saved in history must not consume the budget twice.
func savedApplicationContextTokens(req llmcontracts.AgentRequest) int {
	texts := []string{managedcontext.Text(req.Ctx), attachmentcontext.Text(req.Ctx), channelcontext.Text(req.Ctx)}
	if !req.RawDirectPrompt && !req.LifecycleHookCall {
		texts = append(texts, executionenv.Context(req.WorkDir))
	}
	saved := map[string]bool{}
	for _, execution := range req.ChatHistory {
		if len(execution.ReplayMessages) == 0 {
			saved[execution.PromptSent] = true
		}
	}
	for _, raw := range req.SummaryInput {
		fields, err := jsonview.FoldedFields(raw)
		if err != nil {
			continue
		}
		var role string
		if json.Unmarshal(fields["role"], &role) == nil && role == "user" {
			var content string
			if json.Unmarshal(fields["content"], &content) == nil {
				saved[content] = true
			}
		}
	}
	total := 0
	for _, text := range texts {
		if text != "" && saved[text] {
			total += estimatedUTF8Tokens(text)
		}
	}
	return total
}

// Truncating text invalidates content annotations, but not the source message's
// ID. Keep its identity and message metadata while replacing the content parts.
func retainedUserTextFallback(raw json.RawMessage, text string) json.RawMessage {
	if len(raw) == 0 {
		return nil
	}
	fields, err := jsonview.Fields(raw)
	if err != nil {
		return nil
	}
	message := make(map[string]any, len(fields))
	for k, v := range fields {
		message[k] = v
	}
	message["content"] = []any{map[string]any{"type": "input_text", "text": text}}
	for _, key := range []string{"internal_chat_message_metadata", "internal_chat_message_metadata_passthrough"} {
		metadata, err := jsonview.Fields(fields[key])
		if err != nil {
			continue
		}
		if _, exists := metadata["content_item_kinds"]; exists {
			values := make(map[string]any, len(metadata))
			for k, v := range metadata {
				values[k] = v
			}
			values["content_item_kinds"] = []string{"user.text"}
			encoded, err := requestjson.MarshalValue(values)
			if err != nil {
				return nil
			}
			message[key] = json.RawMessage(encoded)
		}
	}
	encoded, _ := requestjson.MarshalValue(message)
	return encoded
}
