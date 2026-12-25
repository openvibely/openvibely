package handler

import (
	"context"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/web/templates/pages"
)

// Register before the initial read so a change during rendering cannot be missed.
// Use the same capacity projections as the server administration page.
func (h *Handler) streamWorkerCapacity(ctx context.Context, cmd liveCommand, emit func(liveFrame) bool) {
	changed, stop := h.workerSvc.WatchCapacity()
	defer stop()
	// Project queue counts include persisted tasks that have not entered the pool.
	var tasks events.Subscriber
	var missed <-chan struct{}
	if h.broadcaster != nil {
		var err error
		tasks, err = h.broadcaster.SubscribeTaskView("")
		if err != nil {
			emit(liveFrame{Event: "retry"})
			return
		}
		defer h.broadcaster.Unsubscribe(tasks)
		missed = h.broadcaster.Missed(tasks)
	}
	if !emit(liveFrame{Event: "subscribed"}) {
		return
	}
	var last string
	push := func() bool {
		if !h.liveSubscriptionAllowed(ctx, cmd) {
			emit(liveFrame{Event: "error", Data: "access blocked"})
			return false
		}
		snapshot, ok := h.workerCapacitySnapshot(ctx)
		if !ok {
			emit(liveFrame{Event: "retry"})
			return false
		}
		if last == snapshot {
			return true
		}
		last = snapshot
		return emit(liveFrame{Event: "worker_capacity", Data: last})
	}
	if !push() {
		return
	}
	// Batch slot acquisitions, releases and task transitions in the same burst.
	var flush <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-changed:
		case <-cmd.changed:
		case <-missed:
		case ev, ok := <-tasks:
			if !ok {
				return
			}
			switch ev.Type {
			case events.TaskStatusChanged, events.TaskCategoryChanged, events.TaskDeleted, events.TaskProjectionChanged, events.TaskBoardUpdated, events.AgentsChanged:
			default:
				continue
			}
		case <-flush:
			flush = nil
			if !push() {
				return
			}
			continue
		}
		if flush == nil {
			flush = time.After(75 * time.Millisecond)
		}
	}
}

func (h *Handler) workerCapacitySnapshot(ctx context.Context) (string, bool) {
	limit, err := h.workerRepo.GetMaxWorkers(ctx)
	projects, projectsOK := h.buildProjectWorkerStats(ctx)
	models, modelsOK := h.buildModelWorkerStatsList(ctx)
	if err != nil || !projectsOK || !modelsOK {
		return "", false
	}
	var out strings.Builder
	rows := pages.ProjectStatsTableBody(limit, h.workerSvc.NumWorkers(), h.workerSvc.TotalRunning(), h.workerSvc.QueueSize(), projects)
	if rows.Render(ctx, &out) != nil || pages.ModelStatsTableBody(models).Render(ctx, &out) != nil {
		return "", false
	}
	return out.String(), true
}
