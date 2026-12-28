package handler

import (
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/pages"
)

// Fresh deliveries waiting for their first attempt are not failures. Keep
// them out of the administrator view and its Retry and Dismiss controls.
func inboundFailures(rows []channel.InboundSummary) []channel.InboundSummary {
	return slices.DeleteFunc(rows, func(m channel.InboundSummary) bool { return m.Status != "failed" && m.Attempts == 0 && m.Reason == "" })
}

func (h *Handler) channelInbound(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	project, err := h.getCurrentProjectID(c)
	if err != nil || project == "" || models.IsAggregateProject(project) || project != c.QueryParam("project_id") {
		return echo.NewHTTPError(403)
	}
	ctx := h.projectRuntimePrincipalContext(c.Request().Context())
	if c.Request().Method == http.MethodPost {
		req := c.Request()
		req.Body = http.MaxBytesReader(c.Response(), req.Body, 4096)
		version, err := strconv.ParseInt(req.PostFormValue("version"), 10, 64)
		if err != nil || version < 1 {
			return echo.NewHTTPError(400)
		}
		err = h.channelMessageRouter.ChangeInbound(ctx, project, req.PostFormValue("id"), version, req.PostFormValue("action"))
		if errors.Is(err, channel.ErrConflict) {
			return echo.NewHTTPError(409)
		}
		if err != nil {
			return echo.NewHTTPError(403)
		}
	}
	rows, err := h.channelMessageRouter.InboundMessages(ctx, project)
	if err != nil {
		return echo.NewHTTPError(403)
	}
	return render(c, 200, pages.InboundMessages(project, inboundFailures(rows)))
}
