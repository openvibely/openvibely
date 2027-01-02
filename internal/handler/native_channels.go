package handler

import (
	"errors"
	"net/http"
	"net/url"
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
	op := service.NativeChange{Global: true, Provider: c.FormValue("provider"), ID: c.FormValue("connection"), Revision: rev, Operation: c.FormValue("operation"), Installation: strings.TrimSpace(c.FormValue("installation"))}
	if channel.IsBot(op.Provider) {
		if op.ID != "" && (op.Operation == "save" || op.Operation == "oauth") {
			if !c.Request().PostForm.Has("original_name") {
				return echo.NewHTTPError(http.StatusConflict, "Connection changed. Refresh and try again.")
			}
			original := c.Request().PostForm.Get("original_name")
			op.OriginalName = &original
		}
		v := map[string]string{op.Provider + "_send_responses": strconv.FormatBool(c.FormValue(op.Provider+"_send_responses") == "true")}
		op.BotValues = v
		switch op.Provider {
		case "telegram":
			v[service.TelegramSettingBotToken] = strings.TrimSpace(c.FormValue("token"))
			v[service.TelegramSettingSendResponses] = strconv.FormatBool(c.FormValue("enabled") == "true")
			v[service.TelegramSettingRichMessagesV2] = strconv.FormatBool(c.FormValue("telegram_rich_messages_v2") == "true")
		case "discord":
			v[service.DiscordSettingBotToken] = strings.TrimSpace(c.FormValue("discord_bot_token"))
		case "slack":
			for _, k := range []string{service.SlackSettingClientID, service.SlackSettingClientSecret, service.SlackSettingAppToken} {
				v[k] = strings.TrimSpace(c.FormValue(k))
			}
			mode := c.FormValue("slack_bot_token_mode")
			if mode != service.SlackBotTokenSourceOAuth && mode != service.SlackBotTokenSourceManual {
				return echo.NewHTTPError(400, "Invalid Slack token source")
			}
			v[service.SlackSettingBotTokenSource] = mode
			if mode == service.SlackBotTokenSourceManual {
				v[service.SlackSettingBotTokenOverride] = strings.TrimSpace(c.FormValue("slack_bot_token"))
			}
			if op.Operation == "oauth" || mode == service.SlackBotTokenSourceOAuth && op.ID == "" && op.Operation == "save" {
				consent, err := h.channelMessageRouter.BeginSlackConsent(ctx, project, h.buildAbsoluteURL(c, "/channels/slack/callback"), op)
				if err != nil {
					return echo.NewHTTPError(400, "Check Slack credentials")
				}
				destination, err := h.bindChannelOAuth(c, "slack", consent.URL)
				if err != nil {
					return projectAccessHTTPError(err)
				}
				u, err := url.Parse(destination)
				if err != nil {
					return err
				}
				state := u.Query().Get("state")
				h.channelOAuthMu.Lock()
				flow := h.channelOAuthFlows[state]
				flow.slack = consent
				flow.project = project
				h.channelOAuthFlows[state] = flow
				h.channelOAuthMu.Unlock()
				c.Response().Header().Set("HX-Redirect", destination)
				return c.NoContent(http.StatusOK)
			}
		}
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
		if errors.Is(err, service.ErrBotListVerification) {
			setHTMXToastWithOptionsAndTriggers(c, err.Error(), "warning", "", "", "", "", "", map[string]any{channelsRefreshTrigger: true})
			return c.NoContent(http.StatusOK)
		}
		if errors.Is(err, service.ErrMailboxPassword) || errors.Is(err, service.ErrMailboxInterval) || errors.Is(err, service.ErrMailboxSMTP) || errors.Is(err, service.ErrMailboxSettingsUnreadable) {
			return c.String(http.StatusUnprocessableEntity, err.Error())
		}
		if errors.Is(err, channel.ErrConflict) {
			return echo.NewHTTPError(409, "Connection changed. Refresh and try again.")
		}
		fallback := echo.NewHTTPError(http.StatusBadRequest, "Check the account, project access and credentials.")
		switch op.Operation {
		case "test":
			return connectionVerificationFailure(c, err, nil)
		case "save":
			return connectionVerificationFailure(c, err, fallback)
		}
		return fallback
	}
	if op.Operation == "test" {
		return c.String(200, "Connection verified")
	}
	return triggerChannelsRefresh(c)
}

// Only fixed messages and the numeric delay may reach the connection dialog.
func connectionVerificationFailure(c echo.Context, err, fallback error) error {
	var retry channel.RetryAfter
	switch {
	case errors.As(err, &retry):
		message := "Rate limited. Try again later."
		if retry.Delay > 0 {
			seconds := 1 + int64((retry.Delay-1)/time.Second)
			c.Response().Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
			n, unit := seconds, "second"
			if seconds%60 == 0 {
				n, unit = seconds/60, "minute"
			}
			if n != 1 {
				unit += "s"
			}
			message = "Rate limited. Try again in " + strconv.FormatInt(n, 10) + " " + unit + "."
		}
		return c.String(http.StatusTooManyRequests, message)
	case errors.Is(err, service.ErrSlackAppScope):
		return c.String(http.StatusUnprocessableEntity, service.ErrSlackAppScope.Error())
	case errors.Is(err, service.ErrSlackMissingScope):
		return c.String(http.StatusUnprocessableEntity, service.ErrSlackMissingScope.Error())
	case errors.Is(err, channel.ErrAuthentication):
		return c.String(http.StatusUnprocessableEntity, "Authentication failed. Check your credentials.")
	case errors.Is(err, service.ErrConnectionTestNetwork):
		return c.String(http.StatusServiceUnavailable, "Unable to connect. Check your network and try again.")
	case errors.Is(err, service.ErrConnectionTestTemporary):
		return c.String(http.StatusServiceUnavailable, "Service temporarily unavailable. Try again later.")
	default:
		if fallback != nil {
			return fallback
		}
		return c.String(http.StatusUnprocessableEntity, "Could not verify the connection. Check the account settings and access.")
	}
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
	op.EmailIntakePresent = fields.Has("intake_present") || fields.Has("skip_attachments") || fields.Has("mark_existing_seen_on_start")
	cfg.SkipAttachments = fields.Get("skip_attachments") == "on"
	cfg.MarkExistingSeenOnStart = fields.Get("mark_existing_seen_on_start") == "on"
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
