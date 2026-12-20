package models

// SwarmCreateOptions configures the planner for a new swarm.
type SwarmCreateOptions struct {
	MaxWorkers      int
	WorkerIsolation string
	ReviewerEnabled bool
	MergerEnabled   bool
}
