package components

import (
	"context"
	"encoding/hex"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
)

type taskPaneKey struct{}

// WithTaskPane selects collision-free IDs for explicitly mounted task panes.
// The task identity always comes from the authorized task, never a client DOM ID.
func WithTaskPane(ctx context.Context) context.Context {
	return context.WithValue(ctx, taskPaneKey{}, true)
}

func TaskPaneDOMID(ctx context.Context, taskID, role string) string {
	enabled, _ := ctx.Value(taskPaneKey{}).(bool)
	if !enabled || taskID == "" {
		return role
	}
	suffix := "--" + hex.EncodeToString([]byte(taskID))
	if strings.HasPrefix(role, "task-thread-form") {
		return "task-thread-form" + suffix + strings.TrimPrefix(role, "task-thread-form")
	}
	return role + suffix
}

func taskThreadResponseTaskID(executions []models.Execution) string {
	if len(executions) > 0 {
		return executions[0].TaskID
	}
	return ""
}
