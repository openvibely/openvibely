package models

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestWorkspaceTabsValidate(t *testing.T) {
	valid := WorkspaceTabs{Version: 1, Selected: "pair", Tabs: []WorkspaceTab{
		{ID: "project:p", Kind: "project", ProjectID: "p"},
		{ID: "pair", Kind: "split", FocusedTaskID: "r-0123456789abcdef-task-b", Tasks: []WorkspaceTaskRef{
			{TaskID: "task-a", ProjectID: "p"},
			{TaskID: "r-0123456789abcdef-task-b", ProjectID: "r-0123456789abcdef-project-b"},
		}},
	}}
	if err := valid.Validate(); err != nil {
		t.Fatal(err)
	}
	tests := map[string]func(*WorkspaceTabs){
		"unknown version":   func(s *WorkspaceTabs) { s.Version = 2 },
		"missing selection": func(s *WorkspaceTabs) { s.Selected = "missing" },
		"duplicate tab":     func(s *WorkspaceTabs) { s.Tabs[1].ID = s.Tabs[0].ID },
		"duplicate project": func(s *WorkspaceTabs) {
			s.Tabs = append(s.Tabs, WorkspaceTab{ID: "other", Kind: "project", ProjectID: "p"})
		},
		"duplicate task across tabs": func(s *WorkspaceTabs) {
			s.Tabs = append(s.Tabs, WorkspaceTab{ID: "other", Kind: "task", Tasks: []WorkspaceTaskRef{s.Tabs[1].Tasks[0]}})
		},
		"self split":  func(s *WorkspaceTabs) { s.Tabs[1].Tasks[1] = s.Tabs[1].Tasks[0] },
		"wrong focus": func(s *WorkspaceTabs) { s.Tabs[1].FocusedTaskID = "missing" },
		"oversized split": func(s *WorkspaceTabs) {
			s.Tabs[1].Tasks = append(s.Tabs[1].Tasks, WorkspaceTaskRef{TaskID: "c", ProjectID: "p"})
		},
		"URL instead of task": func(s *WorkspaceTabs) { s.Tabs[1].Tasks[0].TaskID = "https://example.com" },
		"missing owner hint":  func(s *WorkspaceTabs) { s.Tabs[1].Tasks[0].ProjectID = "" },
		"project with tasks":  func(s *WorkspaceTabs) { s.Tabs[0].Tasks = s.Tabs[1].Tasks },
		"no project tab":      func(s *WorkspaceTabs) { s.Tabs = s.Tabs[1:] },
	}
	raw, _ := json.Marshal(valid)
	for name, change := range tests {
		t.Run(name, func(t *testing.T) {
			var state WorkspaceTabs
			_ = json.Unmarshal(raw, &state)
			change(&state)
			if state.Validate() == nil {
				t.Fatal("accepted invalid state")
			}
		})
	}
}

func TestWorkspaceTabsLargeState(t *testing.T) {
	state := WorkspaceTabs{Version: 1, Selected: "p", Tabs: []WorkspaceTab{{ID: "p", Kind: "project", ProjectID: "p"}}}
	for i := 1; i <= 130; i++ {
		state.Tabs = append(state.Tabs, WorkspaceTab{ID: fmt.Sprint(i), Kind: "task", Tasks: []WorkspaceTaskRef{{TaskID: fmt.Sprint(i), ProjectID: "p"}}})
	}
	if err := state.Validate(); err != nil {
		t.Fatal(err)
	}
}
