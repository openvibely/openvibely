package handler

import (
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/service/authz"
)

// authorizeChatResource pins the authorized project for chat and model settings
// so the handler cannot resolve a different selected project afterwards.
func (h *Handler) authorizeChatResource(c echo.Context) error {
	path := c.Path()
	method := c.Request().Method
	permission := authz.View
	switch path {
	case "/chat", "/chat/output/:id", "/chat/composer-action", "/chat/pending-inputs", "/chat/attachments/:id/download":
	case "/chat/send", "/chat/stop", "/chat/steer", "/chat/steering-access", "/chat/attachments", "/chat/attachments/:id", "/chat/history":
		permission = authz.Edit
	case "/conversation/model-settings":
		if method != http.MethodGet && method != http.MethodHead {
			permission = authz.Edit
		}
	default:
		return nil
	}
	ctx := c.Request().Context()
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	if projectID == "" {
		return nil
	}
	if err := h.projectAccessSvc.Require(ctx, projectID, permission); err != nil {
		return err
	}
	if path == "/chat/output/:id" {
		if err := h.projectAccessSvc.ChatResourceAllowed(ctx, "execution", c.Param("id")); err != nil {
			return err
		}
	}
	query := c.QueryParams()
	query.Set("project_id", projectID)
	c.Request().URL.RawQuery = query.Encode()
	return nil
}
