package models

// PromptReference is a lightweight UI index entry, independent of rendered output.
type PromptReference struct {
	ID         string `json:"id"`
	TaskID     string `json:"task_id"`
	Label      string `json:"label"`
	ShowPrompt bool   `json:"show_prompt"`
}

type PromptNavigationPage struct {
	Items      []PromptReference `json:"items"`
	Executions []Execution       `json:"executions,omitempty"`
	HasNewer   bool              `json:"has_newer"`
	HasEarlier bool              `json:"has_earlier"`
}
