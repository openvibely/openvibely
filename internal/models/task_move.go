package models

// TaskMove freezes the source until handoff is confirmed and the source is retired.
// The task ID stays stable; the destination address is transport-specific.
type TaskMove struct {
	ID           string   `json:"id" remote:"raw"`
	TaskID       string   `json:"task_id"`
	Destination  string   `json:"destination" remote:"raw"`
	TargetTaskID string   `json:"target_task_id" remote:"raw"`
	State        string   `json:"state"`
	Lineage      []string `json:"lineage,omitempty" remote:"raw"`
}

type TaskMoveExecution struct {
	Execution Execution                `json:"execution"`
	Replay    []ExecutionReplayMessage `json:"replay,omitempty"`
}

type TaskMoveMode string

const (
	TaskMoveCheckout     TaskMoveMode = "checkout"
	TaskMoveConversation TaskMoveMode = "conversation"
)

// TaskMoveSnapshot contains portable conversation data, never provider sessions,
// credentials or source-machine model IDs. Attachment paths are assigned locally.
type TaskMoveSnapshot struct {
	Mode        TaskMoveMode        `json:"mode,omitempty"`
	TransferID  string              `json:"transfer_id"`
	Lineage     []string            `json:"lineage,omitempty"`
	Task        Task                `json:"task"`
	Executions  []TaskMoveExecution `json:"executions"`
	Checklist   *TaskChecklist      `json:"checklist,omitempty"`
	Attachments []Attachment        `json:"attachments,omitempty"`
	PullRequest *TaskPullRequest    `json:"pull_request,omitempty"`
	Head        string              `json:"head"`
	Index       string              `json:"index"`
	Worktree    string              `json:"worktree"`
	RepoURL     string              `json:"repo_url"`
}

type TaskMoveImport struct {
	TaskID string
	Ready  bool
}
