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

// BoardCategory groups stalled swarms in Backlog without changing the saved category.
func BoardCategory(task models.Task) models.TaskCategory {
	if task.SwarmRole == models.SwarmRoleParent && task.Category == models.CategoryActive && task.Status == models.StatusBlocked && !HasRunnableSwarmChild(task) {
		return models.CategoryBacklog
	}
	return task.Category
}
