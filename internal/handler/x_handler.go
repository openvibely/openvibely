package handler

import (
	"context"

	"github.com/openvibely/openvibely/internal/models"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/templates/pages"
)

// Resolve every selection before changing any account. Each disconnect rechecks
// the project administrator, active assignment and revision at commit time.
func (h *Handler) selectedXAccounts(ctx context.Context, project string, selections []string) ([]service.XManage, error) {
	if len(selections) == 0 {
		return nil, nil
	}
	if problem := h.xSetupProblem(); problem != "" {
		return nil, echo.NewHTTPError(503, problem)
	}
	accounts, err := h.xConfiguredAccounts(ctx, project)
	if err != nil {
		return nil, echo.NewHTTPError(403, "X account access denied")
	}
	available := make(map[string]service.XManage)
	for _, a := range accounts {
		c := a.Connection
		key := pages.XAccountSelection(c.ID, c.Revision, a.AssignmentSetRevision)
		available[key] = service.XManage{
			Project: a.CardProject, Operation: "disconnect", Connection: c.ID,
			Revision: c.Revision, AssignmentSetRevision: a.AssignmentSetRevision,
		}
	}
	var out []service.XManage
	for _, key := range selections {
		op, ok := available[key]
		if !ok {
			return nil, echo.NewHTTPError(409, "X account changed or unavailable. Refresh Channels.")
		}
		out = append(out, op)
		delete(available, key)
	}
	return out, nil
}

func (h *Handler) disconnectXAccounts(ctx context.Context, ops []service.XManage) error {
	var incomplete bool
	for _, op := range ops {
		result, err := h.xAccounts.Manage(h.projectRuntimePrincipalContext(ctx), op.Project, op)
		if err != nil {
			return echo.NewHTTPError(409, "Could not complete X account removal. Refresh Channels.").SetInternal(err)
		}
		state, _ := result.(map[string]bool)
		if !state["unsubscribed"] || !state["revoked"] {
			incomplete = true
		}
	}
	if incomplete {
		return echo.NewHTTPError(502, "X accounts disconnected locally. Verify subscription removal and revoke app access on X.")
	}
	return nil
}

func (h *Handler) handleXRemove(c echo.Context) error {
	if !c.QueryParams().Has("selection") {
		return echo.NewHTTPError(400, "Select an X account to disconnect")
	}
	ctx := c.Request().Context()
	ops, err := h.selectedXAccounts(ctx, models.AllProjectsID, []string{c.QueryParam("selection")})
	if err != nil {
		return err
	}
	if err = h.disconnectXAccounts(ctx, ops); err != nil {
		return err
	}
	return returnToChannels(c)
}
