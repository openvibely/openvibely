package handler

import (
	"context"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/components"
)

type taskSubscriptionArgs struct {
	TaskID     string
	Subscribed bool
}

var actTaskSubscription = defineAction("task.subscription", func(h *Handler, ctx context.Context, a taskSubscriptionArgs) (string, authz.Permission, error) {
	task, err := h.taskSvc.GetByID(ctx, a.TaskID)
	if err != nil {
		return "", authz.View, err
	}
	if task == nil {
		return "", authz.View, authz.ErrDenied
	}
	return task.ProjectID, authz.View, nil
}, func(h *Handler, ctx context.Context, a taskSubscriptionArgs) (struct{}, error) {
	return struct{}{}, h.alertSvc.SetTaskSubscribed(ctx, a.TaskID, a.Subscribed)
})

func (h *Handler) SetTaskSubscription(c echo.Context) error {
	value := c.FormValue("subscribed")
	if value != "true" && value != "false" {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid subscription")
	}
	if h.alertSvc == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "notifications unavailable")
	}
	taskID := c.Param("taskId")
	if _, err := actTaskSubscription(h, c.Request().Context(), taskSubscriptionArgs{taskID, value == "true"}); err != nil {
		return actionHTTPError(err)
	}
	return render(c, http.StatusOK, components.TaskSubscription(taskID, value == "true"))
}
