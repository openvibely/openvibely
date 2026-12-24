package handler

import (
	"context"
	"time"

	"github.com/openvibely/openvibely/internal/models"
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
		defer hub.WatchReconcile(principalUserID(ctx), server, cmd.badgeChanged)()
	}
	cmd.signalBadge()
	var mentions liveMentions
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
		var mentionErr error
		if p, ok := models.PrincipalFromContext(read); err == nil && ok && p.UserID != "" && (count > 0 || last < 0) {
			mentionErr = mentions.refresh(read, h, cmd.ProjectID, send)
		}
		cancel()
		if err != nil || mentionErr != nil {
			if failures < 3 {
				retry = time.After(time.Second << failures)
				failures++
			}
			if err != nil {
				continue
			}
		}
		if count != last {
			if !send(liveFrame{Event: "alert_count", Data: count}) {
				return
			}
			last = count
		}
	}
}

// Keep mention details on the recipient's badge stream, never the project broadcast.
// Seed on subscribe so reconnects don't toast the existing inbox. Include read rows
// so marking one read cannot shift an older unread mention into the window.
type liveMentions map[string]bool

func (seen *liveMentions) refresh(ctx context.Context, h *Handler, projectID string, send func(liveFrame) bool) error {
	rows, err := h.alertSvc.ListSummariesPage(ctx, projectID, models.AlertListFilter{Source: "task_mention", PersonalOnly: true, Limit: 100})
	if err != nil {
		return err
	}
	next := make(liveMentions, len(rows))
	for _, a := range rows {
		next[a.ID] = true
		if *seen == nil || (*seen)[a.ID] || a.IsRead || a.TaskID == nil || a.Source != "task_mention" {
			continue
		}
		if !send(liveFrame{Event: "mention_toast", Data: map[string]string{
			"id": a.ID, "project_id": a.ProjectID, "task_id": *a.TaskID, "title": a.Title,
		}}) {
			return context.Canceled
		}
	}
	*seen = next
	return nil
}
