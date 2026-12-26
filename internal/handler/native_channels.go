package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/service"
)

func (h *Handler) manageNativeChannel(c echo.Context) error {
	project, err := h.getCurrentProjectID(c)
	if err != nil {
		return projectAccessHTTPError(err)
	}
	if project == "" || project != c.QueryParam("project_id") {
		return echo.NewHTTPError(400, "Choose a project")
	}
	ctx := h.projectRuntimePrincipalContext(c.Request().Context())
	rev, err := strconv.ParseInt(c.FormValue("revision"), 10, 64)
	if err != nil {
		return echo.NewHTTPError(400, "Invalid revision")
	}
	grant, err := strconv.ParseInt(c.FormValue("assignment"), 10, 64)
	if err != nil {
		return echo.NewHTTPError(400, "Invalid assignment revision")
	}
	op := service.NativeChange{Provider: c.FormValue("provider"), ID: c.FormValue("connection"), Revision: rev, Operation: c.FormValue("operation"), Installation: strings.TrimSpace(c.FormValue("installation")), Assignment: channel.Assignment{Revision: grant, Active: c.FormValue("assigned") == "on", Default: c.FormValue("default") == "on"}}
	if !op.Assignment.Active {
		op.Assignment.Default = false
	}
	if op.Provider == "email" {
		op.Email.Password = c.FormValue("password")
		if op.ID == "" {
			provider, ih, ip, sh, sp, e := service.ResolveEmailProviderSettings(c.FormValue("preset"), c.FormValue("imap"), c.FormValue("imap_port"), c.FormValue("smtp"), c.FormValue("smtp_port"))
			if e != nil {
				return echo.NewHTTPError(400, e.Error())
			}
			op.Email = service.EmailRuntimeConfig{Provider: provider, Address: c.FormValue("address"), Password: service.NormalizeEmailPasswordForProvider(provider, op.Email.Password), IMAPHost: ih, IMAPPort: ip, SMTPHost: sh, SMTPPort: sp}
		}
	}
	if err := h.channelMessageRouter.ManageNative(ctx, project, op); err != nil {
		if errors.Is(err, service.ErrMailboxSettingsUnreadable) {
			return c.String(http.StatusUnprocessableEntity, service.ErrMailboxSettingsUnreadable.Error())
		}
		if errors.Is(err, channel.ErrConflict) {
			return echo.NewHTTPError(409, "Connection changed. Refresh and try again.")
		}
		return echo.NewHTTPError(http.StatusBadRequest, "Check the account, project access and credentials.")
	}
	if op.Operation == "test" {
		return c.String(200, "Connection verified")
	}
	return triggerChannelsRefresh(c)
}
