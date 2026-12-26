package models

import (
	"crypto/sha256"
	"fmt"
)

func (p *Project) RepositorySyncFingerprint() string {
	// A managed checkout can keep its path when the project URL changes.
	return fmt.Sprintf("%x", sha256.Sum256([]byte(p.RepoPath+"\x00"+p.RepoURL)))
}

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
