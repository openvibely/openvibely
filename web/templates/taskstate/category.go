package taskstate

import "github.com/openvibely/openvibely/internal/models"

func HasRunnableSwarmChild(task models.Task) bool {
	if task.SwarmRole != models.SwarmRoleParent {
		return false
	}
	for _, child := range task.SwarmChildren {
		switch child.Status {
		case models.StatusRunning, models.StatusPending, models.StatusQueued:
			return true
		}
	}
	return false
}

// BoardCategory reflects swarm activity without changing the saved category.
func BoardCategory(task models.Task) models.TaskCategory {
	if task.SwarmRole != models.SwarmRoleParent {
		return task.Category
	}
	switch task.Category {
	case models.CategoryBacklog:
		if task.Status != models.StatusCompleted && HasRunnableSwarmChild(task) {
			return models.CategoryActive
		}
	case models.CategoryActive:
		if task.Status == models.StatusBlocked && !HasRunnableSwarmChild(task) {
			return models.CategoryBacklog
		}
	}
	return task.Category
}
