package models

// RepositorySync's zero value represents an unconfigured, manual-only project.
type RepositorySync struct {
	Mode    string `json:"mode" remote:"raw"`
	Remote  string `json:"remote" remote:"raw"`
	Branch  string `json:"branch" remote:"raw"`
	Trigger string `json:"trigger" remote:"raw"`
}

const (
	SyncFastForward = "ff"
	SyncMirror      = "mirror"
	SyncManual      = "manual"
	SyncBeforeTask  = "before_task"
)
