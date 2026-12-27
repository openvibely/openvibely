package handler

import (
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/builtinskills"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
)

// Auth-off browsers have no login cookie. Use a separate opaque selection
// session that can never authenticate a password login after a mode change.
const workspaceCookie = "ov_workspace"

func (h *Handler) localWorkspace(r *http.Request) (*models.OrgUser, error) {
	if c, err := r.Cookie(workspaceCookie); err == nil {
		u, err := h.organizationSvc.WorkspaceSession(r.Context(), c.Value)
		if err != nil || u != nil {
			return u, err
		}
	}
	return h.organizationSvc.Store.UserByID(r.Context(), models.BootstrapUserID)
}

func (h *Handler) SelectOrganization(c echo.Context) error {
	if h.organizationSvc == nil {
		return echo.NewHTTPError(http.StatusNotFound)
	}
	if err := requireOrgSameOrigin(c); err != nil {
		return err
	}
	ctx := c.Request().Context()
	p, ok := models.PrincipalFromContext(ctx)
	if !ok || c.Request().Header.Get("Authorization") != "" {
		return echo.NewHTTPError(http.StatusForbidden)
	}
	var id, name string
	if c.Path() == "/organization/create" {
		var err error
		name, err = organizationName(c)
		if err != nil {
			return err
		}
	} else {
		id = strings.TrimSpace(c.FormValue("org_id"))
		if id == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "Choose an organization.")
		}
	}
	token, err := h.organizationSessionToken(c, p)
	if err != nil {
		return err
	}
	id, err = h.organizationSvc.SelectOrganization(ctx, token, id, name)
	if err != nil {
		return orgActionError(err)
	}
	if name != "" {
		p.OrgID, p.Role = id, "owner"
		files := service.AgentFileRoots(models.WithPrincipal(ctx, p), h.agentSkillRoot, "")
		if err := builtinskills.SyncStandaloneTo(files.Global); err != nil {
			// Creation has committed. Startup synchronization will retry.
			applog.Infof("warning: failed to sync built-in skills for organization %s: %v", id, err)
		}
	}
	return c.JSON(http.StatusOK, map[string]string{"org_id": id})
}

func (h *Handler) organizationSessionToken(c echo.Context, p models.Principal) (string, error) {
	if h.authEnabled() {
		key := auth.DefaultCookieName
		if h.authMode == auth.AuthModeLocal {
			key = h.authCfg.CookieName
		}
		cookie, err := c.Cookie(key)
		if err != nil {
			return "", echo.NewHTTPError(http.StatusUnauthorized)
		}
		return cookie.Value, nil
	}
	if p.UserID != models.BootstrapUserID {
		return "", echo.NewHTTPError(http.StatusForbidden)
	}
	if cookie, err := c.Cookie(workspaceCookie); err == nil {
		// Middleware has already resolved this selection. Revalidate inside the
		// write transaction, including the source organization and expiration.
		if c.Get("workspace_session") == true {
			return "workspace:" + cookie.Value, nil
		}
	}
	const ttl = 365 * 24 * time.Hour
	value, err := h.organizationSvc.NewWorkspaceSession(c.Request().Context(), ttl)
	if err != nil {
		return "", err
	}
	c.SetCookie(auth.Config{CookieName: workspaceCookie, SessionTTL: ttl}.SessionCookie(value, c.Scheme() == "https"))
	return "workspace:" + value, nil
}

// Resolve selection before remote routing. A deleted project or expired grant
// must not send the new shell back to an inaccessible project URL.
func (h *Handler) resumeOrganization(c echo.Context) {
	ctx := c.Request().Context()
	id, err := h.getCurrentProjectID(c)
	if err != nil || id == "" {
		id = models.AllProjectsID
	}
	if h.settingsRepo != nil {
		selected, _ := h.settingsRepo.Get(ctx, uiPreferenceSelectedProjectIDKey)
		if selected == models.AllProjectsID || (models.IsSharedProjectID(selected) && h.sharedProject(ctx, selected) != nil) {
			id = selected
		}
	}
	q := c.QueryParams()
	q.Set("project_id", id)
	c.Request().URL.RawQuery = q.Encode()
}
