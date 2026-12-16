package models

import (
	"errors"
	"strings"
	"unicode"
)

// WorkspaceTabs is presentation state, not an authorization or task-ownership
// record. Consumers must resolve every TaskID through the normal task handler.
// Keeping references (rather than URLs or cached HTML) permits offline remote
// tabs to be restored without treating stale presentation as a capability.
type WorkspaceTabs struct {
	Version  int            `json:"version"`
	Tabs     []WorkspaceTab `json:"tabs"`
	Selected string         `json:"selected"`
}

type WorkspaceTab struct {
	ID            string             `json:"id"`
	Kind          string             `json:"kind"`
	ProjectID     string             `json:"project_id,omitempty"`
	Tasks         []WorkspaceTaskRef `json:"tasks,omitempty"`
	FocusedTaskID string             `json:"focused_task_id,omitempty"`
}

type WorkspaceTaskRef struct {
	// Cached display label for inactive tabs. The task remains authoritative.
	Title  string `json:"title,omitempty"`
	TaskID string `json:"task_id"`
	// ProjectID is a restoration hint only. Task ownership is authoritative.
	ProjectID string `json:"project_id"`
}

func workspaceReference(value string) bool {
	if value == "" || len(value) > 512 || strings.TrimSpace(value) != value {
		return false
	}
	for _, r := range value {
		if unicode.IsControl(r) || unicode.IsSpace(r) || strings.ContainsRune("/\\?#", r) {
			return false
		}
	}
	return true
}

// Validate rejects ambiguous state before it reaches persistent preferences.
// A task has a single tab owner, even when it is one half of a pair.
func (state WorkspaceTabs) Validate() error {
	invalid := errors.New("invalid workspace tabs")
	if state.Version != 1 || len(state.Tabs) == 0 {
		return invalid
	}
	ids, projects, tasks := map[string]bool{}, map[string]bool{}, map[string]bool{}
	for _, tab := range state.Tabs {
		if !workspaceReference(tab.ID) || ids[tab.ID] {
			return invalid
		}
		ids[tab.ID] = true
		switch tab.Kind {
		case "project":
			if !workspaceReference(tab.ProjectID) || projects[tab.ProjectID] || len(tab.Tasks) != 0 || tab.FocusedTaskID != "" {
				return invalid
			}
			projects[tab.ProjectID] = true
		case "task", "split":
			count := 1
			if tab.Kind == "split" {
				count = 2
			}
			if tab.ProjectID != "" || len(tab.Tasks) != count {
				return invalid
			}
			focused := tab.FocusedTaskID == ""
			for _, task := range tab.Tasks {
				if !workspaceReference(task.TaskID) || !workspaceReference(task.ProjectID) || tasks[task.TaskID] {
					return invalid
				}
				tasks[task.TaskID] = true
				if task.TaskID == tab.FocusedTaskID {
					focused = true
				}
			}
			if !focused {
				return invalid
			}
		default:
			return invalid
		}
	}
	if len(projects) == 0 || !ids[state.Selected] {
		return invalid
	}
	return nil
}
