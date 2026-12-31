package handler

import (
	"context"
	"net/http"
	"strings"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service/authz"
)

type alertMutationArgs struct {
	ProjectID, AlertID                         string
	AlertIDs                                   []string
	Operation                                  string
	Revision, PublicationAction, Body, Subject string
	State                                      models.AlertDecisionState
}

func (h *Handler) mutateAlert(ctx context.Context, a alertMutationArgs) error {
	if a.Operation == "read" && models.IsAggregateProject(a.ProjectID) && strings.HasPrefix(a.AlertID, "org-") {
		// There is no owning project to route this receipt to. MarkRead
		// rechecks the current audience inside the write transaction.
		return h.alertSvc.MarkRead(ctx, a.ProjectID, a.AlertID)
	}
	if a.AlertID != "" && models.IsSharedProjectID(a.ProjectID) {
		// The owning server cannot resolve this machine's shared project ID.
		alert, err := h.alertSvc.GetByID(ctx, a.ProjectID, a.AlertID)
		if err != nil {
			return err
		}
		a.ProjectID = alert.ProjectID
	}
	_, err := actAlertMutation(h, ctx, a)
	return err
}

var actAlertMutation = defineAction("alert.mutate", func(h *Handler, ctx context.Context, a alertMutationArgs) (string, authz.Permission, error) {
	permission := authz.Edit
	if a.Operation == "read" || a.Operation == "read_bulk" || a.Operation == "read_all" || a.Operation == "check_read" {
		permission = authz.View
	}
	if a.AlertID != "" && models.IsAggregateProject(a.ProjectID) {
		alert, err := h.alertSvc.GetByID(ctx, a.ProjectID, a.AlertID)
		if err != nil {
			return "", permission, err
		}
		return alert.ProjectID, permission, nil
	}
	return a.ProjectID, permission, h.requireActionProject(h.projectRuntimePrincipalContext(ctx), a.ProjectID, permission)
}, func(h *Handler, ctx context.Context, a alertMutationArgs) (struct{}, error) {
	var err error
	switch a.Operation {
	case "check", "check_read":
		return struct{}{}, nil
	case "publication":
		ctx = h.projectRuntimePrincipalContext(ctx)
		alert, getErr := h.alertSvc.GetByID(ctx, a.ProjectID, a.AlertID)
		if getErr != nil || alert == nil || alert.Publication == nil {
			return struct{}{}, statusErr(http.StatusNotFound, "publication unavailable")
		}
		if err = h.requireActionProject(ctx, alert.ProjectID, authz.Edit); err != nil {
			return struct{}{}, err
		}
		if a.PublicationAction == "regenerate" && !alert.Publication.ScheduledSource {
			if h.taskSvc == nil {
				return struct{}{}, statusErr(http.StatusConflict, "source task unavailable")
			}
			err = h.taskSvc.RegeneratePublication(ctx, h.alertSvc, alert, a.Revision)
		} else {
			err = h.alertSvc.ReviewPublication(ctx, alert.ProjectID, a.AlertID, a.Revision, a.PublicationAction, a.Body, a.Subject)
		}
	case "follow_up":
		ctx = h.projectRuntimePrincipalContext(ctx)
		alert, err := h.alertSvc.GetByID(ctx, a.ProjectID, a.AlertID)
		if err != nil || alert == nil || !alert.IsFollowup() || alert.SourceTaskID == nil || alert.DecisionState != models.AlertDecisionPending || alert.IdempotencyKey != a.Revision {
			return struct{}{}, statusErr(http.StatusConflict, "follow-up no longer available")
		}
		if err = h.requireActionProject(ctx, alert.ProjectID, authz.Edit); err != nil {
			return struct{}{}, err
		}
		_, err = h.enqueueTaskThreadInputConfigured(ctx, *alert.SourceTaskID, alert.FollowupInstructions(), models.TaskOriginWeb, "", func(input *models.ThreadInput) { input.ApprovedAlertID = alert.ID })
		if err != nil {
			return struct{}{}, err
		}
		if h.broadcaster != nil {
			h.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.AlertCreated, ProjectID: alert.ProjectID, AlertID: alert.ID})
		}
	case "decision":
		if handled, reviewErr := h.channelMessageRouter.ReviewChannelAction(h.projectRuntimePrincipalContext(ctx), a.ProjectID, a.AlertID, string(a.State)); handled || reviewErr != nil {
			return struct{}{}, reviewErr
		}
		err = h.alertSvc.SetDecision(ctx, a.ProjectID, a.AlertID, a.State)
	case "read":
		err = h.alertSvc.MarkRead(ctx, a.ProjectID, a.AlertID)
	case "read_bulk":
		err = h.alertSvc.MarkReadBulk(ctx, a.ProjectID, a.AlertIDs)
	case "read_all":
		err = h.alertSvc.MarkAllRead(ctx, a.ProjectID)
	case "delete":
		err = h.alertSvc.Delete(ctx, a.ProjectID, a.AlertID)
	case "delete_bulk":
		err = h.alertSvc.DeleteBulk(ctx, a.ProjectID, a.AlertIDs)
	case "delete_all":
		err = h.alertSvc.DeleteAll(ctx, a.ProjectID)
	default:
		err = statusErr(http.StatusBadRequest, "unknown alert action")
	}
	return struct{}{}, err
})
