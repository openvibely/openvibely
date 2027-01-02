package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/web/templates/pages"
)

func (h *Handler) channelPermissions(c echo.Context) error {
	page := c.Request().Method == http.MethodGet && !c.QueryParams().Has("provider")
	var project string
	var err error
	if !page || c.QueryParam("project_id") != "" {
		project, err = h.getCurrentProjectID(c)
		if err != nil {
			return projectAccessHTTPError(err)
		}
	}
	if page {
		if err := h.prepareChannelSenderOptions(c, project, false); err != nil {
			return projectAccessHTTPError(err)
		}
		ctx := c.Request().Context()
		projects, err := h.projectSvc.ListSelectorOptions(ctx)
		if err != nil {
			return err
		}
		if project == "" || models.IsSharedProjectID(project) {
			if selected := h.settingsProjectID(c, projects); selected != "" {
				project = selected
			}
		}
		options := models.SenderOptions(ctx)
		options.XUsers, err = h.xAuthorOptions(ctx, project)
		if err != nil {
			return projectAccessHTTPError(err)
		}
		c.SetRequest(c.Request().WithContext(models.WithChannelSenderOptions(ctx, options)))
		view := "Permissions"
		if c.Path() == "/channels/routing" {
			view = "Routing"
		} else if c.QueryParam("view") == "access" {
			view = "Access"
		}
		if isHTMX(c) {
			return render(c, 200, pages.ChannelPermissionsContent(projects, project, view))
		}
		return render(c, 200, pages.ChannelPermissionsPage(projects, project, view))
	}
	if project == "" || models.IsAggregateProject(project) {
		return echo.NewHTTPError(400, "project required")
	}
	req := struct {
		VerifyUser *channel.BotUserLookup `json:"verify_user"`
		Changes    []channel.Changes      `json:"changes"`
		Preview    bool                   `json:"preview"`
	}{}
	save := c.Request().Method == http.MethodPost
	if save {
		dec := json.NewDecoder(http.MaxBytesReader(c.Response(), c.Request().Body, 4<<20))
		dec.DisallowUnknownFields()
		if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF ||
			(req.VerifyUser == nil && len(req.Changes) == 0) || (req.VerifyUser != nil && (req.Preview || len(req.Changes) != 0)) {
			return echo.NewHTTPError(400, "invalid change set")
		}
		save = !req.Preview
	} else {
		for _, provider := range c.QueryParams()["provider"] {
			req.Changes = append(req.Changes, channel.Changes{Provider: provider})
		}
		if len(req.Changes) == 0 {
			return echo.NewHTTPError(400, "provider required")
		}
	}
	ctx := h.projectRuntimePrincipalContext(c.Request().Context())
	c.Response().Header().Set("Cache-Control", "no-store")
	// Keep volatile health separate from the policy document and its version.
	respond := func(rows []channel.Snapshot) error {
		type view struct {
			channel.Snapshot
			Warnings map[string]models.ConnectionWarning `json:"warnings,omitempty"`
		}
		views := make([]view, len(rows))
		for i, row := range rows {
			providers := make(map[string]string)
			for _, a := range row.Accounts {
				if a.Enabled {
					providers[a.ID] = row.Provider
				}
			}
			views[i] = view{row, h.channelMessageRouter.ConnectionWarnings(ctx, providers)}
		}
		return c.JSON(200, views)
	}
	// Discovery must omit inaccessible providers without weakening atomic edits.
	if c.Request().Method == http.MethodGet && c.QueryParam("provider") == "available" {
		out := []channel.Snapshot{}
		for _, provider := range []string{"discord", "email", "github", "slack", "telegram", "webhook", "x"} {
			rows, e := h.channelMessageRouter.Permissions(ctx, project, []channel.Changes{{Provider: provider}}, false)
			if errors.Is(e, channel.ErrUnavailable) || errors.Is(e, persistence.ErrProjectDenied) {
				continue
			}
			if e != nil {
				return echo.NewHTTPError(403, "Channel permissions unavailable")
			}
			out = append(out, rows...)
		}
		return respond(out)
	}
	var snapshots []channel.Snapshot
	if req.VerifyUser != nil && req.VerifyUser.Provider == "github" {
		var member channel.Member
		member, err = h.channelMessageRouter.VerifyGitHubSender(ctx, project, *req.VerifyUser)
		if err == nil {
			return c.JSON(http.StatusOK, member)
		}
	} else if req.VerifyUser != nil {
		var name string
		name, err = h.channelMessageRouter.VerifyBotMember(ctx, project, *req.VerifyUser)
		if err == nil {
			return c.JSON(http.StatusOK, map[string]any{"verified": true, "destination_name": name})
		}
	} else {
		snapshots, err = h.channelMessageRouter.Permissions(ctx, project, req.Changes, save)
	}
	switch {
	case errors.Is(err, channel.ErrConflict):
		return echo.NewHTTPError(409, err.Error())
	case errors.Is(err, channel.ErrInvalidPolicy):
		return echo.NewHTTPError(400, err.Error())
	case err != nil:
		return echo.NewHTTPError(403, "channel permissions unavailable")
	}
	return respond(snapshots)
}
