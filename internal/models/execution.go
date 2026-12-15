package models

import (
	"encoding/json"
	"time"
)

type ExecutionStatus string

const (
	ExecQueued    ExecutionStatus = "queued"
	ExecRunning   ExecutionStatus = "running"
	ExecCompleted ExecutionStatus = "completed"
	ExecFailed    ExecutionStatus = "failed"
	ExecCancelled ExecutionStatus = "cancelled"
)

// DisplayTail describes a bounded public view, never provider replay state.
type DisplayTail struct {
	Text    string `json:"text"`
	Context string `json:"context,omitempty"`
	// ContextToolOffsets maps tool header byte positions in Context to their
	// original byte positions in the execution output.
	ContextToolOffsets map[int]int64 `json:"context_tool_offsets,omitempty"`
	EndOffset          int64         `json:"end_offset,string,omitempty"`
	Before             int64         `json:"before,string"`
	Revision           string        `json:"revision"`
	Plan               string        `json:"plan,omitempty"`
}

type Execution struct {
	DisplayPlan  string       `json:"-"`
	DisplayTail  *DisplayTail `json:"-"`
	AuthorUserID string       `json:"author_user_id,omitempty"`
	AuthorName   string       `json:"author_name,omitempty"`
	// HistoryOrder is the server tie-breaker for equal start times in transcript windows.
	HistoryOrder int64 `json:"-"`

	// ContextKind marks synthetic checkpoint records, so replay hydration cannot
	// replace retained user text with the original execution's tool history.
	ContextKind         string          `json:"context_kind,omitempty"`
	RetainedUserMessage json.RawMessage `json:"-"`

	ID               string                   `json:"id"`
	TaskID           string                   `json:"task_id"`
	AgentConfigID    string                   `json:"agent_config_id"`
	Status           ExecutionStatus          `json:"status"`
	PromptSent       string                   `json:"prompt_sent"`
	Output           string                   `json:"output"`
	ErrorMessage     string                   `json:"error_message"`
	TokensUsed       int                      `json:"tokens_used"`
	DurationMs       int64                    `json:"duration_ms"`
	IsFollowup       bool                     `json:"is_followup"`
	StartsNewContext bool                     `json:"starts_new_context"`
	DiffOutput       string                   `json:"diff_output"`
	CliSessionID     string                   `json:"cli_session_id"`
	DispatchID       string                   `json:"dispatch_id,omitempty"`
	ReasoningContent string                   `json:"-"`
	ReplayMessages   []ExecutionReplayMessage `json:"-"`
	// ReplayMetadataOnly defers legacy prompt/output loading until after checkpoint selection.
	ReplayMetadataOnly bool       `json:"-"`
	StartedAt          time.Time  `json:"started_at"`
	CompletedAt        *time.Time `json:"completed_at"`
}

// TaskExecutionMetrics is the compact execution projection needed by task
// detail status/metrics badges. It intentionally excludes prompt, output,
// reasoning, error, and diff text.
type TaskExecutionMetrics struct {
	LatestStartedAt  *time.Time
	LatestDurationMs int64
	MeasuredAt       time.Time // Sampled by the execution owner, which may be a remote server.
}

func (m TaskExecutionMetrics) ElapsedMs() int64 {
	if m.LatestStartedAt == nil {
		return 0
	}
	now := m.MeasuredAt
	if now.IsZero() { // Older peers only send the start time.
		now = time.Now()
	}
	return max(0, now.Sub(*m.LatestStartedAt).Milliseconds())
}

// ExecutionReplayMessage preserves one exact user/assistant exchange made
// inside an execution that continued after live steering.
type ExecutionReplayMessage struct {
	Rows             *ReplayRows `json:"-"`
	UserContent      string
	AssistantContent string
	ReasoningContent string
	TranscriptJSON   string
}

// LiveExecution identifies an active thread without loading transcript blobs.
type LiveExecution struct {
	Stale        bool         `json:"stale,omitempty"`
	HistoryOrder int64        `json:"history_order,string"`
	ID           string       `json:"id"`
	TaskID       string       `json:"task_id"`
	ProjectID    string       `json:"project_id"`
	Category     TaskCategory `json:"category"`
	StartedAt    time.Time    `json:"started_at"`
}
