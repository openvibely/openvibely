package openaiclient

import (
	"context"

	"github.com/openvibely/openvibely/pkg/attachmentcontext"
	"github.com/openvibely/openvibely/pkg/channelcontext"
	"github.com/openvibely/openvibely/pkg/executionenv"
	"github.com/openvibely/openvibely/pkg/managedcontext"
)

func postCompactionContextWindow(items []any) (start, end int) {
	// Keep pending configuration updates trailing so the caller can replace
	// them before appending the next user request.
	end = len(items)
	for end > 0 {
		item, ok := items[end-1].(map[string]any)
		if !ok || item["type"] != "configuration_update" {
			break
		}
		end--
	}
	for i := end - 1; i >= 0; i-- {
		if item, ok := items[i].(map[string]any); ok && item["type"] == "compaction" {
			start = i + 1
			break
		}
	}
	return start, end
}

func ensureExecutionEnvironment(items []any, dir string) []any {
	start, end := postCompactionContextWindow(items)
	withEnvironment := executionenv.Ensure(items[start:end], dir, func(item any) (string, string) {
		m, ok := item.(map[string]any)
		if !ok {
			return "", ""
		}
		role, _ := m["role"].(string)
		text, _ := m["content"].(string)
		return role, text
	}, func(text string) any { return map[string]any{"type": "message", "role": "user", "content": text} })
	if len(withEnvironment) == end-start {
		return items
	}
	out := make([]any, 0, len(items)+1)
	out = append(out, items[:start]...)
	out = append(out, withEnvironment...)
	return append(out, items[end:]...)
}
func ensureCompletionsEnvironment(items []completionsMessage, dir string) []completionsMessage {
	return executionenv.Ensure(items, dir, func(m completionsMessage) (string, string) {
		text, _ := m.Content.(string)
		return m.Role, text
	}, func(text string) completionsMessage { return completionsMessage{Role: "user", Content: text} })
}

func ensureHistoryEnvironment(items []Message, dir string) []Message {
	return executionenv.Ensure(items, dir, func(m Message) (string, string) {
		return m.Role, m.Content
	}, func(text string) Message { return Message{Role: "user", Content: text} })
}

func ensureCompletionsHistoryEnvironment(items []CompletionsHistoryMessage, dir string) []CompletionsHistoryMessage {
	return executionenv.Ensure(items, dir, func(m CompletionsHistoryMessage) (string, string) {
		return m.Role, m.Content
	}, func(text string) CompletionsHistoryMessage {
		return CompletionsHistoryMessage{Role: "user", Content: text}
	})
}

func readResponsesContext(item any) (string, string) {
	m, _ := item.(map[string]any)
	role, _ := m["role"].(string)
	if role != "user" {
		return role, ""
	}
	return role, openAIInputItemContentText(m["content"])
}

// The simple client history is separate from the native replay tracker. Use
// the visible window so restored native checkpoints participate in comparison.
func channelHistoryUpdate(ctx context.Context, items []any) []Message {
	start, end := postCompactionContextWindow(items)
	return channelcontext.SeedReplay(ctx, items[start:end], []Message(nil), readResponsesContext, func(text string) Message {
		return Message{Role: "user", Content: text}
	})
}

// Restore references after the last opaque compaction item; older visible
// messages may no longer be available to the model.
func ensureAttachmentContext(ctx context.Context, items []any) []any {
	start, end := postCompactionContextWindow(items)
	read := func(item any) (string, string) {
		m, _ := item.(map[string]any)
		role, _ := m["role"].(string)
		text, _ := m["content"].(string)
		return role, text
	}
	makeMessage := func(text string) any { return map[string]any{"type": "message", "role": "user", "content": text} }
	restored := managedcontext.Ensure(ctx, items[start:end], read, makeMessage)
	restored = attachmentcontext.Ensure(ctx, restored, read, makeMessage)
	restored = channelcontext.Ensure(ctx, restored, readResponsesContext, makeMessage)
	if len(restored) == end-start {
		return items
	}
	out := append([]any(nil), items[:start]...)
	out = append(out, restored...)
	return append(out, items[end:]...)
}
