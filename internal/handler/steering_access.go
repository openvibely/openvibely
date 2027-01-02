package handler

import (
	"context"
	"errors"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/components"
)

func steeringForbidden() error {
	return echo.NewHTTPError(http.StatusForbidden, components.SteeringDeniedMessage)
}

type steeringAccess struct {
	ExecutionID    string   `json:"execution_id"`
	Allowed        bool     `json:"allowed"`
	QueuedInputIDs []string `json:"queued_input_ids,omitempty"`
}

// Resolve both the active turn and the requesting user's access on the owning
// server. Never attach an actor-specific decision to a shared execution event.
var actSteeringAccess = defineAction("thread.steering_access", func(h *Handler, ctx context.Context, a TaskRef) (string, authz.Permission, error) {
	if a.TaskID != "" {
		return a.owner(h, ctx)
	}
	return editProject(h, ctx, a.ProjectID)
}, func(h *Handler, ctx context.Context, a TaskRef) (steeringAccess, error) {
	var active *models.Execution
	var err error
	if a.TaskID != "" {
		active, err = h.activeConversationTaskExecution(ctx, a.TaskID)
	} else {
		active, err = h.execRepo.FindLatestActiveChatExecution(ctx, a.ProjectID)
	}
	if err != nil || active == nil {
		return steeringAccess{}, err
	}
	err = service.CheckSteeringAccess(ctx, h.threadInputRepo, active.ID)
	if errors.Is(err, persistence.ErrProjectDenied) {
		return steeringAccess{ExecutionID: active.ID}, nil
	}
	if err != nil {
		return steeringAccess{}, err
	}
	// Conversion preserves the original author. Even a permitted actor cannot
	// steer a queued instruction whose author lacks equivalent privileges.
	var inputs []models.ThreadInput
	if a.TaskID != "" {
		inputs, err = h.threadInputRepo.ListPendingForTask(ctx, a.TaskID)
	} else {
		inputs, err = h.threadInputRepo.ListPendingForChat(ctx, a.ProjectID)
	}
	if err != nil {
		return steeringAccess{}, err
	}
	access := steeringAccess{ExecutionID: active.ID, Allowed: true}
	for _, input := range inputs {
		if input.InputMode == models.ThreadInputModeQueued && input.RunExecutionID == active.ID && service.CheckQueuedSteeringAccess(ctx, h.threadInputRepo, active.ID, input.ID) == nil {
			access.QueuedInputIDs = append(access.QueuedInputIDs, input.ID)
		}
	}
	return access, nil
})

func (h *Handler) SteeringAccess(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	ref := TaskRef{TaskID: c.Param("taskId")}
	if ref.TaskID == "" {
		projectID, err := h.getCurrentProjectID(c)
		if err != nil {
			return err
		}
		ref.ProjectID = projectID
	}
	access, err := actSteeringAccess(h, h.actionCtx(c), ref)
	if err != nil {
		return err
	}
	return c.JSON(http.StatusOK, access)
}

// PluginChatSteeringAccess reports the current user's steering options in a page conversation.
// @Summary Check steering access for the active page conversation
// @Tags plugin-pages
// @Param instanceId path string true "Page instance ID"
// @Success 200 {object} steeringAccess
// @Failure 404 {object} ErrorResponse
// @Router /api/plugin-pages/{instanceId}/chat/thread/steering-access [get]
func (h *Handler) PluginChatSteeringAccess(c echo.Context) error {
	if err := h.pluginThreadContext(c); err != nil {
		return err
	}
	return h.SteeringAccess(c)
}
