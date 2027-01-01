package persistence

import (
	"context"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
)

// send_to_task carries the sending task ID as lineage for web turns.
// System-agent continuations keep their separate admission rules.
func WebFollowupSource(source, agent string) bool {
	return source == models.TaskOriginWeb && (agent == "" || strings.HasPrefix(agent, "task:") && len(agent) > len("task:"))
}

// FollowupCheck identifies a single instruction for RequireChannelTaskProvenance.
// The store verifies the saved origin against the task and actor. Before queue
// promotion only InputID is available. Manual retries use the prior execution.
type FollowupCheck struct {
	ExecutionID, InputID string
	AllowWeb             bool
}

type followupCheckKey struct{}

func WithFollowupCheck(ctx context.Context, check FollowupCheck) context.Context {
	return context.WithValue(ctx, followupCheckKey{}, check)
}

func FollowupCheckFromContext(ctx context.Context) (FollowupCheck, bool) {
	check, ok := ctx.Value(followupCheckKey{}).(FollowupCheck)
	return check, ok
}
