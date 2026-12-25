package persistence

import (
	"errors"
	"fmt"

	"github.com/openvibely/openvibely/internal/models"
)

var ErrSwarmMergerRunning = errors.New("swarm merger is running")
var ErrSwarmNotReady = errors.New("swarm has outstanding work")
var ErrSwarmRoleStopped = fmt.Errorf("%w: cancelled role requires a manual rerun", ErrSwarmNotReady)

// SwarmRoleNeedsFreshRun keeps messages from replacing a review or merge
// after workers revise the assignment. Same-generation failures remain repairable.
func SwarmRoleNeedsFreshRun(status models.TaskStatus, assigned, generation int) bool {
	return (status == models.StatusCompleted || status == models.StatusFailed) && assigned < generation
}

// SwarmWorkersReady compares each required worker with its own assignment.
// At least one assignment must cover the parent generation. Otherwise a parent
// follow-up could dispatch review before the planner assigns its new work.
func SwarmWorkersReady(children []models.Task, generation int) bool {
	current := false
	for _, child := range children {
		if child.SwarmRole != models.SwarmRoleWorker {
			continue
		}
		cfg, err := models.ParseSwarmConfig(child.SwarmConfig)
		if err != nil {
			return false
		}
		assigned := cfg.RerunGeneration
		if assigned == 0 {
			assigned = cfg.CompletedGeneration
		}
		if assigned == generation {
			current = true
		}
		if !cfg.Required {
			continue
		}
		if assigned <= 0 || assigned > generation || cfg.CompletedGeneration < assigned {
			return false
		}
		if child.Status != models.StatusCompleted || child.SwarmExecutionActive || child.SwarmInputPending {
			return false
		}
	}
	return current
}

// SwarmReviewReady requires the latest review to be complete and idle before integration.
func SwarmReviewReady(children []models.Task, parent models.SwarmConfig) bool {
	if !parent.ReviewerEnabled {
		return true
	}
	for _, child := range children {
		if child.SwarmRole == models.SwarmRoleReviewer {
			cfg, err := models.ParseSwarmConfig(child.SwarmConfig)
			return err == nil && child.Status == models.StatusCompleted && !child.SwarmExecutionActive && !child.SwarmInputPending && cfg.ReviewedGeneration == parent.Generation
		}
	}
	return false
}
