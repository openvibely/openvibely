package handler

import (
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/service"
)

func (h *Handler) SetPersonalGitHubService(s *service.GitHubService) { h.personalGitHub = s }

func (h *Handler) lookupPersonalGitHub(c echo.Context) error {
	if h.personalGitHub == nil {
		return echo.NewHTTPError(503, "Personal GitHub connections are not available")
	}
	ctx := h.projectRuntimePrincipalContext(c.Request().Context())
	token := strings.TrimSpace(c.FormValue("github_pat"))
	if token == "" {
		return echo.NewHTTPError(400, "Enter a token to look up a GitHub identity")
	}
	identity, err := h.personalGitHub.LookupPersonalGitHubIdentity(ctx, token, c.FormValue("github_api_endpoint"))
	if err != nil {
		return echo.NewHTTPError(400, err.Error())
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, identity)
}
