package handler

import (
	"context"
	"net/http"
	"net/url"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/buildinfo"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/pages"
)

func (h *Handler) hostedServer() bool {
	return h.authMode == auth.AuthModeHostedSSO || h.updateMode == buildinfo.ModeHosted
}

// Use the installation's current account, including for long-lived sockets
// and remote actions. Never authorize using a cached principal's role or flag.
func (h *Handler) requireServerAdmin(ctx context.Context) error {
	if h.hostedServer() {
		return authz.ErrDenied
	}
	if h.organizationSvc == nil {
		// Standalone auth-off handlers without account storage have a single local operator.
		p, ok := models.PrincipalFromContext(ctx)
		if !h.authEnabled() && h.projectAccessSvc == nil && (!ok || p.UserID == models.BootstrapUserID) {
			return nil
		}
		return authz.ErrDenied
	}
	p, ok := models.PrincipalFromContext(h.projectRuntimePrincipalContext(ctx))
	if !ok || p.UserID == "" {
		return authz.ErrDenied
	}
	u, err := h.organizationSvc.Store.UserByID(ctx, p.UserID)
	if err != nil {
		return err
	}
	if u == nil || u.Disabled || u.Role == "" || !u.IsServerAdmin {
		return authz.ErrDenied
	}
	return nil
}

func (h *Handler) ServerAdministration(c echo.Context) error {
	ctx := c.Request().Context()
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || h.organizationSvc == nil || h.hostedServer() {
		return authz.ErrDenied
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	project := c.QueryParam("project_id")
	if c.Request().Method == http.MethodPost {
		if h.authMode != auth.AuthModeLocal {
			return authz.ErrDenied
		}
		if err := requireOrgSameOrigin(c); err != nil {
			return err
		}
		c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 16<<10)
		id, action := c.FormValue("user_id"), c.FormValue("action")
		if id == "" || (action != "promote" && action != "demote") {
			return echo.NewHTTPError(http.StatusBadRequest, "Choose an account and action")
		}
		if err := h.organizationSvc.Store.SetServerAdmin(ctx, p.UserID, id, action == "promote"); err != nil {
			return orgActionError(err)
		}
		h.organizationSvc.NotifyUser(id)
		if id == p.UserID && action == "demote" {
			return c.Redirect(http.StatusSeeOther, "/settings/account")
		}
		return c.Redirect(http.StatusSeeOther, "/settings/server?project_id="+url.QueryEscape(project))
	}
	accounts, err := h.organizationSvc.Store.ServerAccounts(ctx, p.UserID)
	if err != nil {
		return orgActionError(err)
	}
	content := pages.ServerAdministrationContent(project, accounts, p.UserID, h.authEnabled())
	if isHTMX(c) {
		return render(c, http.StatusOK, content)
	}
	projects, err := h.projectSvc.ListSelectorOptions(ctx)
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, pages.ServerAdministrationPage(projects, project, content))
}
