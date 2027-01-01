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

type webFollowupCheckKey struct{}

// WithWebFollowupCheck scopes a single RequireChannelTaskProvenance call.
// Before queue promotion there is no execution yet. A retry checks its source
// execution. Once admitted, the store requires a durable web admission record.
func WithWebFollowupCheck(ctx context.Context, executionID string) context.Context {
	return context.WithValue(ctx, webFollowupCheckKey{}, executionID)
}

func WebFollowupCheck(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(webFollowupCheckKey{}).(string)
	return id, ok
}
