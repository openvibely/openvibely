package models

// PromptReference is a lightweight UI index entry, independent of rendered output.
type PromptReference struct {
	StartedAt  string `json:"started_at"`
	Order      string `json:"order"`
	ID         string `json:"id"`
	TaskID     string `json:"task_id"`
	Label      string `json:"label,omitempty"`
	ShowPrompt bool   `json:"show_prompt"`
}

type PromptNavigationPage struct {
	Items      []PromptReference `json:"items"`
	Executions []Execution       `json:"executions,omitempty"`
	HasNewer   bool              `json:"has_newer"`
	HasEarlier bool              `json:"has_earlier"`
}
