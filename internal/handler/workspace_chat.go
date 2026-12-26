package handler

import (
	"context"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Resolve the audience once when publishing a lifecycle event, never for output chunks.
func (h *Handler) publishChatEvent(event events.ChatEvent) bool {
	if h.chatBroadcaster == nil {
		return false
	}
	if !h.authEnabled() {
		event.AuthorName = ""
	}
	if event.ProjectID == models.AllProjectsID && h.projectAccessSvc != nil {
		kind, id := "execution", event.ExecID
		if event.PendingInputID != "" {
			kind, id = "input", event.PendingInputID
		} else if event.Queued {
			kind = "input"
		}
		if id == "" {
			kind, id = "task", event.TaskID
		}
		if id == "" {
			kind, id = "input", event.PendingInputID
		}
		owner, err := h.projectAccessSvc.ChatResourceOwner(persistence.WithServerMaintenance(context.Background()), kind, id)
		if err != nil {
			return false
		}
		ctx, err := h.projectAccessSvc.ResourceActor(context.Background(), kind, id, event.ProjectID, owner)
		if err != nil {
			return false
		}
		actor, _ := models.PrincipalFromContext(ctx)
		event.AudienceOrgID = actor.OrgID
		event.AudienceUserID = owner
	}
	h.chatBroadcaster.Publish(event)
	return true
}
