package models

import (
	"errors"
	"fmt"
	"strings"
)

const (
	GitOff        = "off"
	GitMerge      = "merge"
	GitCreatePR   = "create_pr"
	GitCompletion = "completion"
	GitGoal       = "goal_achieved"
)

var ErrAutoPRTargetLocked = errors.New("The target cannot change during publication.")

var ErrGitRequiresMerger = errors.New("Git automation requires the swarm Merger to be enabled.")

// AutoPRTarget is the repository choice shown in the task inspector.
func (t *Task) AutoPRTarget() string {
	switch {
	case t.AutoPRTargetURL == nil:
		return "inherit"
	case *t.AutoPRTargetURL == "":
		return "project"
	default:
		return "upstream"
	}
}

func (t *Task) SwarmWithoutMerger() bool {
	if !t.LegacySwarmParent() {
		return false
	}
	cfg, err := ParseSwarmConfig(t.SwarmConfig)
	return err != nil || !cfg.MergerEnabled
}

func (t Task) HasGitAutomation() bool {
	return t.GitAutoAction == GitCreatePR || t.GitAutoAction == GitMerge || t.AutoMerge || t.AutoMergeOnGoalAchieved
}

// NormalizeGitSettings accepts legacy clients, but selects exactly one trigger.
// For old dual-trigger tasks completion wins. Keep the old flags as a wire
// projection for clients that haven't upgraded yet.
func (t *Task) NormalizeGitSettings() error {
	legacy := t.GitAutoAction == ""
	if legacy {
		t.GitAutoAction = GitOff
		if t.AutoMerge || t.AutoMergeOnGoalAchieved {
			t.GitAutoAction = GitMerge
			t.GitAutoTrigger = GitCompletion
			if !t.AutoMerge {
				t.GitAutoTrigger = GitGoal
			}
		}
	} else if !(t.AutoMerge && t.AutoMergeOnGoalAchieved && t.GitAutoAction == GitMerge && t.GitAutoTrigger == GitCompletion) {
		t.AutoMerge = t.GitAutoAction == GitMerge && t.GitAutoTrigger != GitGoal
		t.AutoMergeOnGoalAchieved = t.GitAutoAction == GitMerge && t.GitAutoTrigger == GitGoal
	}
	if t.GitAutoTrigger == "" {
		t.GitAutoTrigger = GitCompletion
	}
	if t.GitAutoAction != GitMerge && t.GitAutoAction != GitCreatePR && t.GitAutoAction != GitOff {
		return fmt.Errorf("invalid Git action")
	}
	if t.GitAutoTrigger != GitGoal && t.GitAutoTrigger != GitCompletion {
		return fmt.Errorf("invalid Git trigger")
	}
	if t.GitAutoAction != GitOff && t.SwarmWithoutMerger() {
		return ErrGitRequiresMerger
	}
	if !legacy && t.GitAutoAction != GitOff && t.SwarmRole != "" && t.SwarmRole != SwarmRoleParent {
		return fmt.Errorf("configure Git automation on the swarm parent")
	}
	if IsSelfTarget(t.WorktreeBranch, t.MergeTargetBranch) {
		return fmt.Errorf("target cannot be the task branch")
	}
	return ValidateGitTarget(t.MergeTargetBranch)
}

// IsSelfTarget also covers explicit local refs from older clients.
func IsSelfTarget(branch, target string) bool {
	return branch != "" && (target == branch || target == "refs/heads/"+branch || target == "heads/"+branch)
}

func ValidateGitTarget(branch string) error {
	if branch == "" {
		return nil
	}
	invalid := func() error { return fmt.Errorf("invalid Git target branch") }
	if len(branch) > 1024 || strings.HasPrefix(branch, "-") || strings.HasSuffix(branch, ".") || strings.ContainsAny(branch, " ~^:?*[\\") || strings.Contains(branch, "..") || strings.Contains(branch, "@{") || branch == "HEAD" || branch == "@" {
		return invalid()
	}
	for _, ch := range branch {
		if ch < 32 || ch == 127 {
			return invalid()
		}
	}
	for _, part := range strings.Split(branch, "/") {
		if part == "" || strings.HasPrefix(part, ".") || strings.HasSuffix(part, ".lock") {
			return invalid()
		}
	}
	return nil
}
