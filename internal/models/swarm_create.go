package models

import "errors"

var ErrInvalidWorkerIsolation = errors.New("worker isolation must be worktree or read_only")

func ValidateWorkerIsolation(isolation string) error {
	if isolation != "worktree" && isolation != "read_only" {
		return ErrInvalidWorkerIsolation
	}
	return nil
}

// SwarmCreateOptions configures the planner for a new swarm.
type SwarmCreateOptions struct {
	MaxWorkers      int
	WorkerIsolation string
	ReviewerEnabled bool
	MergerEnabled   bool
}
