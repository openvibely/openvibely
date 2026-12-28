package handler

import (
	"context"
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service/authz"
)

func (h *Handler) prepareChannelSenderOptions(c echo.Context, _ string, _ bool) error {
	if h.organizationSvc == nil {
		return nil
	}
	ctx := h.projectRuntimePrincipalContext(c.Request().Context())
	p, ok := models.PrincipalFromContext(ctx)
	if !ok {
		return authz.ErrDenied
	}
	actor, err := h.organizationSvc.Store.UserByID(ctx, p.UserID)
	if err != nil {
		return err
	}
	if actor == nil || actor.Disabled || actor.Role == "" {
		return authz.ErrDenied
	}
	options := models.ChannelSenderOptions{Actor: actor.Principal, Authenticated: true}
	if actor.IsOrgAdmin() {
		options.Users, err = h.organizationSvc.Store.Members(ctx)
		if err != nil {
			return err
		}
	} else {
		options.Users = []models.OrgUser{*actor}
	}
	ctx = models.WithPrincipal(ctx, actor.Principal)
	c.SetRequest(c.Request().WithContext(models.WithChannelSenderOptions(ctx, options)))
	return nil
}

// X author bindings require project edit access. Load the project grants once
// and retain the organization-wide sender options for other providers.
func (h *Handler) xAuthorOptions(ctx context.Context, project string) ([]models.Principal, error) {
	options := models.SenderOptions(ctx)
	if h.projectAccessSvc == nil || !options.Actor.IsOrgAdmin() || project == "" || models.IsAggregateProject(project) {
		return nil, nil
	}
	policy, err := h.projectAccessSvc.Policy(ctx, project)
	if err != nil || policy == nil {
		return nil, err
	}
	members, err := h.projectAccessSvc.Members(ctx, project)
	if err != nil {
		return nil, err
	}
	eligible := map[string]bool{policy.OwnerUserID: true}
	for _, m := range members {
		if authz.Rank(m.Role) >= authz.Minimum(authz.Edit) {
			eligible[m.UserID] = true
		}
	}
	var users []models.Principal
	for _, u := range options.Users {
		if !u.Disabled && (u.IsOrgAdmin() || eligible[u.UserID]) {
			users = append(users, u.Principal)
		}
	}
	return users, nil
}

func senderMappingForm(c echo.Context) models.ChannelSenderMapping {
	return models.ChannelSenderMapping{ApplicationUserID: strings.TrimSpace(c.FormValue("application_user_id")), TeamID: strings.TrimSpace(c.FormValue("team_id"))}
}

type channelSenderBinder interface {
	BindSender(context.Context, string, string, string) error
}

func (h *Handler) BindChannelSender(c echo.Context) error {
	if handled, err := h.remoteChannelSender(c, c.Param("channel"), "bind"); handled {
		return err
	}
	if err := h.prepareChannelSenderOptions(c, "", true); err != nil {
		return projectAccessHTTPError(err)
	}
	var repo any
	if h.channelMessageRouter.ManagedBots() && channel.IsBot(c.Param("channel")) {
		return echo.NewHTTPError(http.StatusNotFound, "Use Channels Permissions")
	}
	var reload func(echo.Context, string) error
	switch c.Param("channel") {
	case "telegram":
		repo = h.telegramAuthRepo
		reload = h.telegramAuthorizedUserCRUD().reload
	case "slack":
		repo = h.slackAuthRepo
		reload = h.slackAuthorizedUserCRUD().reload
	case "discord":
		repo = h.discordAuthRepo
		reload = h.discordAuthorizedUserCRUD().reload
	case "email":
		repo = h.emailAuthRepo
		reload = h.emailAuthorizedUserCRUD().reload
	default:
		return echo.ErrNotFound
	}
	binder, ok := repo.(channelSenderBinder)
	if !ok {
		return echo.NewHTTPError(http.StatusServiceUnavailable, "Channel sender mappings unavailable")
	}
	m := senderMappingForm(c)
	if err := binder.BindSender(c.Request().Context(), c.Param("id"), m.ApplicationUserID, m.TeamID); err != nil {
		return projectAccessHTTPError(err)
	}
	return reload(c, "")
}
