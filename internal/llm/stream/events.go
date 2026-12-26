package stream

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/openvibely/openvibely/internal/llm/tooloutput"
)

// EventType represents a canonical stream event emitted by provider parsers/callbacks.
type EventType string

const (
	EventResponseBoundary EventType = "response_boundary"
	EventTextDelta        EventType = "text_delta"
	EventTextOnly         EventType = "text_only"
	EventRawOutput        EventType = "raw_output"
	EventThinkingOpen     EventType = "thinking_open"
	EventThinkingText     EventType = "thinking_text"
	EventThinkingEnd      EventType = "thinking_end"
	EventToolUse          EventType = "tool_use"
	EventToolResult       EventType = "tool_result"
	EventSessionID        EventType = "session_id"
	EventError            EventType = "error"
)

// Event is a provider-agnostic stream event shape.
type Event struct {
	Type      EventType
	Text      string
	ToolName  string
	Secondary string
	Output    string
	IsError   bool
	SessionID string
}

// TruncateToolSecondary normalizes a tool activity detail and clips it to max
// bytes at a UTF-8 boundary, appending an ellipsis when clipping. A non-positive max disables
// clipping while retaining the normalization behavior.
func TruncateToolSecondary(value string, max int) string {
	value = strings.TrimSpace(strings.ReplaceAll(value, "\n", " "))
	if max <= 0 || len(value) <= max {
		return value
	}
	for max > 0 && !utf8.RuneStart(value[max]) {
		max--
	}
	return value[:max] + "…"
}

// ResponseBoundary starts a revised answer without discarding the displayed transcript.
func (w *Writer) ResponseBoundary() {
	WriteEvent(w, Event{Type: EventResponseBoundary}, false)
}

// WriteEvent maps canonical events to writer output/state in one place.
func WriteEvent(writer *Writer, event Event, skipThinking bool) {
	if writer.eventStructured(event, skipThinking) {
		return
	}
	switch event.Type {
	case EventResponseBoundary:
		writer.mu.Lock()
		hasText := writer.textBuf.Len() > 0
		writer.textBuf.Reset()
		writer.mu.Unlock()
		if hasText {
			writer.WriteString("\n\n")
		}
	case EventTextDelta:
		if event.Text == "" {
			return
		}
		writer.WriteString(event.Text)
		writer.WriteTextString(event.Text)
	case EventTextOnly:
		if event.Text == "" {
			return
		}
		writer.WriteTextString(event.Text)
	case EventRawOutput:
		if event.Text == "" {
			return
		}
		writer.WriteString(event.Text)
	case EventThinkingOpen:
		if skipThinking {
			return
		}
		writer.WriteString("\n[Thinking]\n")
	case EventThinkingText:
		if skipThinking || event.Text == "" {
			return
		}
		writer.WriteString(event.Text)
	case EventThinkingEnd:
		if skipThinking {
			return
		}
		writer.WriteString("\n[/Thinking]\n")
	case EventToolUse:
		toolName := sanitizeToolMarkerPart(event.ToolName)
		if toolName == "" {
			return
		}
		secondary := sanitizeToolMarkerPart(event.Secondary)
		if secondary != "" {
			writer.WriteString(fmt.Sprintf("\n[Using tool: %s | %s]\n", toolName, secondary))
			return
		}
		writer.WriteString(fmt.Sprintf("\n[Using tool: %s]\n", toolName))
	case EventToolResult:
		status := "done"
		if event.IsError {
			status = "error"
		}
		writer.WriteString(fmt.Sprintf("[Tool %s %s]\n%s\n[/Tool]\n", event.ToolName, status, tooloutput.Encode(event.Output)))
	case EventSessionID:
		if event.SessionID != "" {
			writer.SetSessionID(event.SessionID)
		}
	case EventError:
		if event.IsError {
			writer.MarkError()
		}
	}
}

// sanitizeToolMarkerPart prevents reserved marker delimiters from leaking into
// [Using tool: ...] lines where they can break downstream parsing/rendering.
func sanitizeToolMarkerPart(value string) string {
	if value == "" {
		return ""
	}
	value = strings.ReplaceAll(value, "]", ")")
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	return strings.TrimSpace(value)
}
