package models

import (
	"encoding/json"
	"errors"
)

// HookPolicy shares run_policy_json with agent-library scheduling options.
type HookPolicy struct {
	WorkingDirectory string `json:"working_directory"`
	Condition        string `json:"condition"`
}

func ParseHookPolicy(raw string, when LifecycleWhen) (HookPolicy, error) {
	var p HookPolicy
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &p); err != nil {
			return p, errors.New("invalid hook run policy")
		}
	}
	switch p.WorkingDirectory {
	case "", "project", "worktree":
	default:
		return p, errors.New("invalid hook working directory")
	}
	switch p.Condition {
	case "", "always":
	case "success", "failure", "changed":
		if when != LifecycleAfterComplete {
			return p, errors.New("execution conditions require after_complete")
		}
	default:
		return p, errors.New("invalid hook run condition")
	}
	return p, nil
}
func (p HookPolicy) Matches(runErr error, changed bool) bool {
	switch p.Condition {
	case "success":
		return runErr == nil
	case "failure":
		return runErr != nil
	case "changed":
		return runErr == nil && changed
	}
	return true
}
