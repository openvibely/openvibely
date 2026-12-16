package handler

import (
	"context"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/components"
)

func taskPaneContext(c echo.Context) context.Context {
	ctx := c.Request().Context()
	if c.QueryParam("task_pane") == "1" || c.Request().Header.Get("X-Task-Pane") == "1" {
		return components.WithTaskPane(ctx)
	}
	return ctx
}

func taskPaneDOMID(c echo.Context, taskID, role string) string {
	return components.TaskPaneDOMID(taskPaneContext(c), taskID, role)
}

// TaskTabPresence reconciles missed renames and deletions without treating authorization or
// connectivity failures on task routes as proof that a task was deleted.
func (h *Handler) TaskTabPresence(c echo.Context) error {
	ctx := c.Request().Context()
	projectID, taskIDs := c.QueryParam("project_id"), c.QueryParams()["task_id"]
	if projectID == "" || len(taskIDs) == 0 || len(taskIDs) > 128 || models.IsAggregateProject(projectID) {
		return echo.NewHTTPError(http.StatusBadRequest, "a concrete project and task are required")
	}
	if h.projectAccessSvc != nil {
		if err := h.projectAccessSvc.Require(ctx, projectID, authz.View); err != nil {
			return err
		}
	}
	project, err := h.projectRepo.GetByID(ctx, projectID)
	if err != nil {
		return err
	}
	if project == nil {
		return echo.NewHTTPError(http.StatusNotFound, "project not found")
	}
	refs, err := h.taskRepo.ListTaskReferences(ctx, projectID)
	if err != nil {
		return err
	}
	present := make(map[string]string, len(refs))
	for _, ref := range refs {
		present[ref.ID] = ref.Title
	}
	var result struct {
		Titles  map[string]string                  `json:"titles,omitempty"`
		Missing []string                           `json:"missing"`
		Moved   map[string]models.WorkspaceTaskRef `json:"moved,omitempty"`
	}
	result.Titles = make(map[string]string)
	result.Missing = []string{}
	result.Moved = make(map[string]models.WorkspaceTaskRef)
	// Bound the whole batch, not each server lookup separately.
	lookup, cancel := context.WithTimeout(remote.WithServer(ctx, ""), 3*time.Second)
	defer cancel()
	source, _ := remoteid.ServerOf(projectID)
	for _, id := range taskIDs {
		if title, ok := present[id]; ok {
			result.Titles[id] = title
			continue
		}
		server, localID, _ := remoteid.Split(id)
		if server != source || lookup.Err() != nil {
			continue
		}
		if remoteid.IsEntityID(localID) {
			target, complete := h.taskMoveDestination(lookup, source, localID)
			if target.TaskID != "" {
				result.Moved[id] = models.WorkspaceTaskRef{TaskID: target.TaskID, ProjectID: target.ProjectID}
				continue
			}
			if !complete {
				continue
			}
		}
		result.Missing = append(result.Missing, id)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, result)
}
