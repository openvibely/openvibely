package handler

import (
	"context"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
)

func (cmd liveCommand) signalBadge() {
	select {
	case cmd.badgeChanged <- struct{}{}:
	default:
	}
}

// Serialize reads off the event loop. A change during a read schedules one
// fresh count, even when a bulk action publishes many notifications.
func (h *Handler) streamAlertBadge(ctx context.Context, cmd liveCommand, send func(liveFrame) bool) {
	server, isRemote := remoteid.ServerOf(cmd.ProjectID)
	if hub := h.remoteHub(); hub != nil && (isRemote || models.IsAggregateProject(cmd.ProjectID)) {
		defer hub.WatchReconcile(remote.SessionOwner(ctx), server, cmd.badgeChanged)()
	}
	cmd.signalBadge()
	last := -1
	failures := 0
	var retry <-chan time.Time
	for {
		select {
		case <-ctx.Done():
			return
		case <-cmd.badgeChanged:
			failures = 0
		case <-retry:
		}
		retry = nil
		read, cancel := context.WithTimeout(ctx, 10*time.Second)
		if models.IsSharedProjectID(cmd.ProjectID) {
			shared := h.sharedProject(read, cmd.ProjectID)
			if shared == nil {
				cancel()
				continue
			}
			read = models.WithScopeProjects(read, sharedMemberIDs(shared))
		}
		count, err := h.alertSvc.CountUnread(read, cmd.ProjectID)
		cancel()
		if err != nil {
			if failures < 3 {
				retry = time.After(time.Second << failures)
				failures++
			}
			continue
		}
		if count != last {
			if !send(liveFrame{Event: "alert_count", Data: count}) {
				return
			}
			last = count
		}
	}
}
