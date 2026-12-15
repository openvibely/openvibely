package models

// Checklist item identifiers are client-generated and portable between servers.
type ChecklistItem struct {
	ID          string   `json:"id" remote:"raw"`
	Title       string   `json:"title" remote:"raw"`
	Content     string   `json:"content" remote:"raw"`
	Note        string   `json:"note,omitempty" remote:"raw"`
	FileGroup   string   `json:"file_group,omitempty" remote:"raw"`
	Attachments []string `json:"attachments,omitempty" remote:"raw"`
}

type TaskChecklist struct {
	Items     []ChecklistItem `json:"items"`
	Selected  string          `json:"selected" remote:"raw"`
	Collapsed bool            `json:"collapsed"`
	Revision  int64           `json:"revision"`
	Mutation  string          `json:"mutation" remote:"raw"`
}
