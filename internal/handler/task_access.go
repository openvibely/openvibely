package handler

import (
	"net/http"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/service/authz"
)

// authorizeTaskResource resolves the persisted object's project. A supplied or
// selected project is never used as evidence that an arbitrary object belongs
// to it. Existing boundary middleware additionally checks nested IDs/context.
func (h *Handler) authorizeTaskResource(c echo.Context) error {
	ctx := c.Request().Context()
	path := c.Path()
	taskID := ""
	permission := authz.Edit
	if c.Request().Method == http.MethodGet || c.Request().Method == http.MethodHead || path == "/tasks/:taskId/changes/live" || path == "/attachments/:id/download" || path == "/tasks/:taskId/subscription" || path == "/tasks/:taskId/pin" || path == "/tasks/:taskId/unpin" {
		permission = authz.View
	}
	switch {
	case strings.HasPrefix(path, "/tasks/:taskId"):
		taskID = c.Param("taskId")
	case strings.HasPrefix(path, "/api/tasks/:id/"):
		taskID = c.Param("id")
	case strings.HasPrefix(path, "/schedules/"), strings.HasPrefix(path, "/api/schedules/"):
		id := c.Param("id")
		if id == "" {
			id = c.Param("scheduleId")
		}
		if id == "" {
			return nil
		}
		schedule, err := h.scheduleRepo.GetByID(ctx, id)
		if err != nil {
			return err
		}
		if schedule == nil {
			return authz.ErrDenied
		}
		taskID = schedule.TaskID
	case path == "/executions/:id":
		var err error
		taskID, err = h.execRepo.GetExecutionTaskID(ctx, c.Param("id"))
		if err != nil {
			return err
		}
		if taskID == "" {
			return authz.ErrDenied
		}
	case path == "/api/chat/message/:id":
		var err error
		taskID, err = h.execRepo.GetExecutionTaskID(ctx, c.Param("id"))
		if err != nil {
			return err
		}
		if taskID == "" {
			if h.threadInputRepo == nil {
				return authz.ErrDenied
			}
			input, err := h.threadInputRepo.GetByID(ctx, c.Param("id"))
			if err != nil {
				return err
			}
			if input == nil {
				return authz.ErrDenied
			}
			if err := h.projectAccessSvc.ChatResourceAllowed(ctx, "input", input.ID); err != nil {
				return err
			}
			return h.projectAccessSvc.Require(ctx, input.ProjectID, authz.View)
		}
	case strings.HasPrefix(path, "/attachments/:id"):
		attachment, err := h.attachmentRepo.GetByID(ctx, c.Param("id"))
		if err != nil {
			return err
		}
		if attachment == nil {
			return authz.ErrDenied
		}
		taskID = attachment.TaskID
	case strings.HasPrefix(path, "/thread-inputs/"), strings.HasPrefix(path, "/chat/queued/"):
		input, err := h.threadInputRepo.GetByID(ctx, c.Param("inputId"))
		if err != nil {
			return err
		}
		if input == nil {
			return authz.ErrDenied
		}
		if err := h.projectAccessSvc.ChatResourceAllowed(ctx, "input", input.ID); err != nil {
			return err
		}
		return h.projectAccessSvc.Require(ctx, input.ProjectID, permission)
	case path == "/tasks" || strings.HasPrefix(path, "/tasks/") || strings.HasPrefix(path, "/api/tasks/"):
		projectID := c.QueryParam("project_id")
		if path == "/tasks/batch-category" {
			projectID = c.FormValue("project_id")
			if projectID == "" {
				return authz.ErrDenied
			}
		} else if projectID == "" {
			var err error
			projectID, err = h.getCurrentProjectID(c)
			if err != nil {
				return err
			}
			// The handler must use exactly the project that was authorized, including
			// legacy requests that omitted project context.
			query := c.QueryParams()
			query.Set("project_id", projectID)
			c.Request().URL.RawQuery = query.Encode()
		}
		if path == "/tasks/backlog/sort" || path == "/tasks/completed/sort" {
			permission = authz.View
		}
		return h.projectAccessSvc.Require(ctx, projectID, permission)
	default:
		return nil
	}
	if taskID == "" {
		return authz.ErrDenied
	}
	task, err := h.taskRepo.GetThreadRenderMetadata(ctx, taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return authz.ErrDenied
	}
	if permission == authz.Edit {
		switch {
		case strings.HasSuffix(path, "/worktree/cleanup"), strings.HasSuffix(path, "/worktree/rebase"),
			strings.HasSuffix(path, "/swarm/rerun-merger"), strings.HasSuffix(path, "/swarm/rerun-integrator"):
			permission = authz.Manage
		}
	}
	return h.projectAccessSvc.Require(ctx, task.ProjectID, permission)
}
