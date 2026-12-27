package handler

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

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
		if op.Operation != "disable" && op.Operation != "disconnect" {
			if err := mailboxForm(c, &op); err != nil {
				return c.String(http.StatusUnprocessableEntity, err.Error())
			}
		}
	}
	if err := h.channelMessageRouter.ManageNative(ctx, project, op); err != nil {
		if errors.Is(err, service.ErrMailboxPassword) || errors.Is(err, service.ErrMailboxInterval) || errors.Is(err, service.ErrMailboxSMTP) || errors.Is(err, service.ErrMailboxSettingsUnreadable) {
			return c.String(http.StatusUnprocessableEntity, err.Error())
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

func mailboxForm(c echo.Context, op *service.NativeChange) error {
	fields, err := c.FormParams()
	if err != nil {
		return err
	}
	cfg := &op.Email
	cfg.Address = fields.Get("address")
	if fields.Has("poll_seconds") {
		seconds, err := strconv.ParseInt(fields.Get("poll_seconds"), 10, 64)
		if err != nil || seconds < 5 || seconds > int64((1<<63-1)/time.Second) {
			return service.ErrMailboxInterval
		}
		cfg.PollInterval = time.Duration(seconds) * time.Second
	}
	if fields.Has("responses_present") || fields.Has("send_responses") {
		enabled := fields.Get("send_responses") == "on"
		op.EmailSendResponses = &enabled
	}
	if op.ID == "" || fields.Has("preset") || fields.Has("imap") || fields.Has("smtp") || fields.Has("imap_port") || fields.Has("smtp_port") {
		preset := fields.Get("preset")
		if preset != "" && service.NormalizeEmailProvider(preset) != preset {
			return errors.New("Choose a valid email provider.")
		}
		if (preset == "custom" || preset == "") && (fields.Get("imap_port") == "" || fields.Get("smtp_port") == "") {
			return errors.New("Enter both mail server ports.")
		}
		cfg.Provider, cfg.IMAPHost, cfg.IMAPPort, cfg.SMTPHost, cfg.SMTPPort, err = service.ResolveEmailProviderSettings(preset, fields.Get("imap"), fields.Get("imap_port"), fields.Get("smtp"), fields.Get("smtp_port"))
	}
	return err
}
