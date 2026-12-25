package handler

import (
	"errors"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/buildinfo"
	"github.com/openvibely/openvibely/internal/update"
	"github.com/openvibely/openvibely/web/templates/pages"
)

func (h *Handler) UpdateSettings(c echo.Context) error {
	if h.updateCoordinator == nil {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "App updates are unavailable")
	}
	if err := h.requireServerAdmin(c.Request().Context()); err != nil {
		return err
	}
	saved := false
	message := ""
	var attemptedValue *bool
	if c.Request().Method == http.MethodPost {
		if !computerSameOrigin(c.Request()) {
			return echo.NewHTTPError(http.StatusForbidden, "Cross-origin request denied")
		}
		if h.updateCoordinator.Snapshot().Distribution == buildinfo.DistributionHosted {
			return echo.NewHTTPError(http.StatusForbidden, "Your host manages updates automatically.")
		}
		switch c.FormValue("action") {
		case "check":
			return h.checkForUpdates(c)
		case "": // Save the automatic update preference.
		default:
			return echo.NewHTTPError(http.StatusBadRequest, "Unknown update action")
		}
		value := c.FormValue("automatic_updates")
		if value != "" && value != "true" && value != "false" {
			return echo.NewHTTPError(http.StatusBadRequest, "Choose enabled or disabled")
		}
		if err := h.auditedSystemUpdate(c, "settings", func() error {
			return h.updateCoordinator.SetAutomaticUpdates(value == "true")
		}); err != nil {
			message = "Could not confirm update settings were saved. Please try again."
			enabled := value == "true"
			attemptedValue = &enabled
		} else {
			saved = true
		}
	}
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	snapshot := h.updateCoordinator.Snapshot()
	if attemptedValue != nil {
		snapshot.AutomaticUpdates = *attemptedValue
	}
	if isHTMX(c) {
		return render(c, http.StatusOK, pages.UpdateSettingsContent(projectID, snapshot, saved, message))
	}
	projects, err := h.projectSvc.ListSelectorOptions(c.Request().Context())
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, pages.UpdateSettingsPage(projects, projectID, snapshot, saved, message))
}

func (h *Handler) checkForUpdates(c echo.Context) error {
	err := h.auditedSystemUpdate(c, "check", func() error {
		return h.updateCoordinator.CheckNow(c.Request().Context())
	})
	if errors.Is(err, update.ErrUpdateBusy) {
		return c.String(http.StatusOK, "An update or check is already in progress.")
	}
	if err != nil {
		return c.String(http.StatusOK, "Could not check for updates. Please try again.")
	}
	return render(c, http.StatusOK, pages.UpdateCheckResult(h.updateCoordinator.Snapshot().Release))
}
