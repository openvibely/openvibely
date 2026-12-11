package models

// TaskMove freezes the source while a task is copied to another installation.
// IDs of the destination are opaque to the source installation.
type TaskMove struct {
	ID           string `json:"id" remote:"raw"`
	TaskID       string `json:"task_id"`
	Destination  string `json:"destination" remote:"raw"`
	TargetTaskID string `json:"target_task_id" remote:"raw"`
	State        string `json:"state"`
}

type TaskMoveExecution struct {
	Execution Execution                `json:"execution"`
	Replay    []ExecutionReplayMessage `json:"replay,omitempty"`
}

// TaskMoveSnapshot contains portable conversation data, never provider sessions,
// credentials or source-machine model IDs. Attachment paths are assigned locally.
type TaskMoveSnapshot struct {
	TransferID  string              `json:"transfer_id"`
	Task        Task                `json:"task"`
	Executions  []TaskMoveExecution `json:"executions"`
	Attachments []Attachment        `json:"attachments,omitempty"`
	Head        string              `json:"head"`
	Index       string              `json:"index"`
	Worktree    string              `json:"worktree"`
	RepoURL     string              `json:"repo_url"`
}

type TaskMoveImport struct {
	TaskID string
	Ready  bool
}
