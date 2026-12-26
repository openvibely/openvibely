package handler

import (
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/templates/pages"
)

// Resolve every selection before changing any account. Manage rechecks the
// project administrator, active assignment and revision at disconnect time.
func (h *Handler) selectedXAccounts(ctx context.Context, project string, selections []string) ([]service.XManage, error) {
	if len(selections) == 0 {
		return nil, nil
	}
	if h.xAccounts == nil || h.localServicesAllowed != nil && !h.localServicesAllowed() {
		return nil, echo.NewHTTPError(503, "X OAuth unavailable")
	}
	accounts, err := h.xConfiguredAccounts(ctx, project)
	if err != nil {
		return nil, echo.NewHTTPError(403, "X account access denied")
	}
	available := make(map[string]service.XManage)
	for _, a := range accounts {
		c := a.Connection
		available[pages.XAccountSelection(c.ID, c.Revision)] = service.XManage{Operation: "disconnect", Connection: c.ID, Revision: c.Revision}
	}
	var out []service.XManage
	for _, key := range selections {
		op, ok := available[key]
		if !ok {
			return nil, echo.NewHTTPError(409, "X account changed or unavailable. Refresh Channels.")
		}
		out = append(out, op)
		delete(available, key)
	}
	return out, nil
}

func (h *Handler) disconnectXAccounts(ctx context.Context, project string, ops []service.XManage) error {
	var incomplete bool
	for _, op := range ops {
		result, err := h.xAccounts.Manage(h.projectRuntimePrincipalContext(ctx), project, op)
		if err != nil {
			return echo.NewHTTPError(409, "Could not complete X account removal. Refresh Channels.").SetInternal(err)
		}
		state, _ := result.(map[string]bool)
		if !state["unsubscribed"] || !state["revoked"] {
			incomplete = true
		}
	}
	if incomplete {
		return echo.NewHTTPError(502, "X accounts disconnected locally. Verify subscription removal and revoke app access on X.")
	}
	return nil
}

func (h *Handler) handleXRemove(c echo.Context) error {
	if !c.QueryParams().Has("selection") {
		return echo.NewHTTPError(400, "Select an X account to disconnect")
	}
	ctx, project := c.Request().Context(), c.QueryParam("project_id")
	ops, err := h.selectedXAccounts(ctx, project, []string{c.QueryParam("selection")})
	if err != nil {
		return err
	}
	if err = h.disconnectXAccounts(ctx, project, ops); err != nil {
		return err
	}
	return returnToChannels(c)
}
func (h *Handler) xAuthorizedUserProjectID(c echo.Context) (string, error) {
	if projectID := strings.TrimSpace(c.FormValue("project_id")); projectID != "" {
		project, err := h.projectSvc.GetByID(c.Request().Context(), projectID)
		if err != nil {
			return "", err
		}
		if project == nil {
			return "", fmt.Errorf("project not found")
		}
		return projectID, nil
	}
	return h.getCurrentProjectID(c)
}

func (h *Handler) createXSender(ctx context.Context, u *models.XAuthorizedUser) error {
	u.ApplicationUserID = strings.TrimSpace(u.ApplicationUserID)
	if u.ApplicationUserID == "" {
		if h.authMode != auth.AuthModeDisabled {
			return statusErr(http.StatusBadRequest, "An application user ID is required when login is enabled")
		}
		u.ApplicationUserID = models.BootstrapUserID
	}
	return h.xAuthRepo.Create(h.projectRuntimePrincipalContext(ctx), u)
}

func (h *Handler) AddXAuthorizedUser(c echo.Context) error {
	if handled, err := h.remoteChannelTrust(c, "x", "create"); handled {
		return err
	}
	if h.xAuthRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "X authorization repository not configured")
	}
	projectID, err := h.xAuthorizedUserProjectID(c)
	if err != nil || projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "project is required")
	}
	userID := strings.TrimSpace(c.FormValue("x_user_id"))
	if userID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "X user ID is required")
	}
	if _, err := strconv.ParseUint(userID, 10, 64); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "X user ID must be numeric")
	}
	u := &models.XAuthorizedUser{ProjectID: projectID, XUserID: userID, Username: strings.TrimPrefix(strings.TrimSpace(c.FormValue("x_username")), "@"), ApplicationUserID: c.FormValue("application_user_id")}
	if err := h.createXSender(c.Request().Context(), u); err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	}
	return returnToChannels(c)
}
func (h *Handler) RemoveXAuthorizedUser(c echo.Context) error {
	if handled, err := h.remoteChannelTrust(c, "x", "delete"); handled {
		return err
	}
	if h.xAuthRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "X authorization repository not configured")
	}
	projectID, err := h.getCurrentProjectID(c)
	if err != nil || projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "project is required")
	}
	if err := h.xAuthRepo.Delete(h.projectRuntimePrincipalContext(c.Request().Context()), projectID, c.Param("id")); err != nil {
		return echo.NewHTTPError(http.StatusNotFound, "X authorized user not found")
	}
	return returnToChannels(c)
}
