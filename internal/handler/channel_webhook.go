package handler

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func (h *Handler) globalWebhook(c echo.Context) error {
	db := h.channelMessageRouter.WebhookConnections()
	if db == nil {
		return echo.NewHTTPError(503)
	}
	ctx := h.projectRuntimePrincipalContext(c.Request().Context())
	op := c.Param("op")
	if c.Request().Method == http.MethodPost && c.Param("id") == "" {
		op = "save"
	} else if c.Request().Method == http.MethodGet {
		op = "get"
	} else if c.Request().Method == http.MethodDelete {
		op = "delete"
	}
	w := &models.WebhookEndpoint{ID: c.Param("id")}
	c.Response().Header().Set("Cache-Control", "no-store")
	if op == "rotate-secret" {
		op = "rotate"
	}
	if op == "save" {
		w.Name = strings.TrimSpace(c.FormValue("name"))
		w.Enabled = c.FormValue("enabled") == "on"
		w.Secret = c.FormValue("secret")
		w.PathToken = c.FormValue("path_token")
		w.ReplaceSecret = w.Secret != ""
		w.RouteRevision, _ = strconv.ParseInt(c.FormValue("revision"), 10, 64)
		if w.Name == "" || len(w.Name) > 256 || w.ID == "" && (len(w.PathToken) != 32 || !webhookCredentialHex.MatchString(w.PathToken)) || (w.ID == "" || w.ReplaceSecret) && (len(w.Secret) != 64 || !webhookCredentialHex.MatchString(w.Secret)) {
			return echo.NewHTTPError(400, "Check webhook settings")
		}
	}
	endpoint, err := db.GlobalWebhook(ctx, op, w)
	if err != nil {
		return echo.NewHTTPError(409, "Webhook unavailable or changed. Refresh Connections.")
	}
	if op == "get" {
		return c.JSON(200, map[string]any{"name": endpoint.Name, "enabled": endpoint.Enabled, "secret": endpoint.Secret, "path_token": endpoint.PathToken, "revision": endpoint.RouteRevision})
	}
	if op == "test" {
		if !endpoint.Enabled {
			return c.String(200, "Webhook disabled")
		}
		targets, err := db.Deliveries(persistence.WithServerMaintenance(ctx), endpoint)
		if err != nil {
			return echo.NewHTTPError(500)
		}
		if len(targets) == 0 {
			return c.HTML(http.StatusOK, `<div class="text-error">No active task destinations. Check Permissions → Access and Routing.</div>`)
		}
		event := webhookEvent{eventType: "test", summary: "Webhook test", raw: `{"event_type":"test"}`, synthetic: true}
		result, _ := h.deliverWebhookTasks(ctx, targets, event)
		if len(targets) == 1 && result.failedToStart == 1 {
			return c.HTML(http.StatusOK, webhookTestStartupWarning)
		}
		message := "Test tasks created: " + strconv.Itoa(result.created)
		if result.failedToStart > 0 {
			message += ". " + strconv.Itoa(result.failedToStart) + " failed to start"
		}
		if failed := len(targets) - result.created; failed > 0 {
			message += ". " + strconv.Itoa(failed) + " could not be created"
		}
		if result.failedToStart > 0 || result.created < len(targets) {
			return c.HTML(http.StatusOK, `<div class="text-error">`+message+`.</div>`)
		}
		return c.String(http.StatusOK, message)
	}
	return triggerChannelsRefresh(c)
}
