package handler

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/channel"
)

func (h *Handler) channelPermissions(c echo.Context) error {
	project, err := h.getCurrentProjectID(c)
	if err != nil || project == "" {
		return echo.NewHTTPError(400, "project required")
	}
	req := struct {
		Changes []channel.Changes `json:"changes"`
		Preview bool              `json:"preview"`
	}{}
	save := c.Request().Method == http.MethodPost
	if save {
		dec := json.NewDecoder(http.MaxBytesReader(c.Response(), c.Request().Body, 4<<20))
		dec.DisallowUnknownFields()
		if dec.Decode(&req) != nil || dec.Decode(new(any)) != io.EOF || len(req.Changes) == 0 {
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
	snapshots, err := h.channelMessageRouter.Permissions(ctx, project, req.Changes, save)
	switch {
	case errors.Is(err, channel.ErrConflict):
		return echo.NewHTTPError(409, err.Error())
	case errors.Is(err, channel.ErrInvalidPolicy):
		return echo.NewHTTPError(400, err.Error())
	case err != nil:
		return echo.NewHTTPError(403, "channel permissions unavailable")
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(200, snapshots)
}
