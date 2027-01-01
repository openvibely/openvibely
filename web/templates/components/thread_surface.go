package components

import (
	"context"
	"fmt"
	"io"
	"net/url"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
)

const SteeringDeniedMessage = "You don't have the permissions required to steer this execution. Queue a follow-up instead."

func (config ChatInputFormConfig) steeringAccessAttributes() templ.Attributes {
	if config.SteeringAccessEndpoint == "" {
		return nil
	}
	return templ.Attributes{
		"data-steering-access-endpoint": config.SteeringAccessEndpoint,
		"data-steering-denied-message":  SteeringDeniedMessage,
	}
}

// ThreadSurface supplies authorized endpoints to the existing task-thread view.
// An absent surface retains the task-thread endpoints and behavior.
type ThreadSurface struct{ BaseURL, ProjectID, InstanceID, SendURL, StopURL string }
type threadSurfaceKey struct{}

func WithThreadSurface(ctx context.Context, surface ThreadSurface) context.Context {
	return context.WithValue(ctx, threadSurfaceKey{}, surface)
}
func threadSurface(ctx context.Context) ThreadSurface {
	s, _ := ctx.Value(threadSurfaceKey{}).(ThreadSurface)
	return s
}
func threadAPIBase(ctx context.Context, task *models.Task) string {
	if s := threadSurface(ctx); s.BaseURL != "" {
		return s.BaseURL
	}
	return fmt.Sprintf("/tasks/%s/thread", task.ID)
}
func threadProjectID(ctx context.Context) string { return threadSurface(ctx).ProjectID }
func threadEndpoint(ctx context.Context, task *models.Task, suffix, query string) string {
	if s := threadSurface(ctx); s.ProjectID != "" {
		v, _ := url.ParseQuery(query)
		v.Set("project_id", s.ProjectID)
		query = v.Encode()
	}
	result := threadAPIBase(ctx, task) + suffix
	if query != "" {
		result += "?" + query
	}
	return result
}
func threadSendEndpoint(ctx context.Context, task *models.Task) string {
	if s := threadSurface(ctx); s.SendURL != "" {
		return s.SendURL
	}
	return fmt.Sprintf("/tasks/%s/thread?project_id=%s", task.ID, url.QueryEscape(task.ProjectID))
}
func threadStopEndpoint(ctx context.Context, task *models.Task) string {
	if s := threadSurface(ctx); s.StopURL != "" {
		return s.StopURL
	}
	return SwarmParentStopEndpoint(task, fmt.Sprintf("/tasks/%s/cancel?composer_stop=1", task.ID))
}
func threadQueuedSteerEndpoint(ctx context.Context, task *models.Task) func(models.ThreadInput) string {
	if threadProjectID(ctx) == "" {
		return TaskQueuedSteerEndpoint
	}
	return func(in models.ThreadInput) string {
		return threadEndpoint(ctx, task, "/queued/"+url.PathEscape(in.ID)+"/steer", "expected_turn_id="+url.QueryEscape(in.RunExecutionID))
	}
}

func threadEmptyMessage(ctx context.Context) string {
	if threadProjectID(ctx) != "" {
		return "Ask a question about this page."
	}
	return "No messages yet. Click Run in Details to start, then follow up here."
}

// Keep the click bound to the turn displayed before any queue promotion.
func ChatQueuedSteerEndpoint(input models.ThreadInput) string {
	endpoint := "/chat/queued/" + url.PathEscape(input.ID) + "/steer"
	if input.RunExecutionID != "" {
		endpoint += "?expected_turn_id=" + url.QueryEscape(input.RunExecutionID)
	}
	return endpoint
}

// A present key with a nil component means the execution has no pending cards.
type threadInputCardsKey struct{}

func WithThreadInputCards(thread templ.Component, cards map[string]templ.Component) templ.Component {
	return templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		return thread.Render(context.WithValue(ctx, threadInputCardsKey{}, cards), w)
	})
}

func threadInputCards(ctx context.Context, id string) (templ.Component, bool) {
	cards, _ := ctx.Value(threadInputCardsKey{}).(map[string]templ.Component)
	card, loaded := cards[id]
	return card, loaded
}
