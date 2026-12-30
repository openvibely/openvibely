package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/openvibely/openvibely/web/templates/pages"
)

func (h *Handler) archiveContext(ctx context.Context, id string) (context.Context, error) {
	if models.IsSharedProjectID(id) {
		shared := h.sharedProject(ctx, id)
		if shared == nil {
			return ctx, echo.ErrNotFound
		}
		return models.WithScopeProjects(ctx, sharedMemberIDs(shared)), nil
	}
	if id != models.AllProjectsID {
		return ctx, h.requireActionProject(ctx, id, authz.View)
	}
	return ctx, nil
}

func (h *Handler) TaskArchive(c echo.Context) error {
	ctx := c.Request().Context()
	id := c.FormValue("project_id")
	fragment := isHTMX(c) || c.Request().Method == http.MethodPost
	var projects []models.Project
	var err error
	if !fragment || id == "" {
		projects, err = h.projectSvc.ListSelectorOptions(ctx)
		if err != nil {
			return err
		}
		if id == "" && len(projects) > 0 {
			id = projects[0].ID
		}
	}
	ctx, err = h.archiveContext(ctx, id)
	if err != nil {
		return projectAccessResponse(c, err)
	}
	project := h.virtualProject(ctx, id)
	if project == nil {
		project, err = h.projectSvc.GetByID(ctx, id)
		if err != nil {
			return err
		}
	}
	if project == nil {
		return echo.ErrNotFound
	}
	tasks, err := h.taskSvc.ListHiddenTasks(ctx, id, false)
	if err != nil {
		return err
	}
	deleted, err := h.taskSvc.ListHiddenTasks(ctx, id, true)
	if err != nil {
		return err
	}
	tasks = append(tasks, deleted...)
	trash := c.FormValue("view") == "trash"
	var fallback map[string]string
	// Bulk actions send the workspace in the form instead of the query string.
	if id == models.AllProjectsID {
		c.SetRequest(c.Request().WithContext(layout.WithWorkspaceProject(ctx, id)))
		fallback = h.archiveMissingProjects(ctx, tasks)
	}
	if fragment {
		return render(c, http.StatusOK, pages.TaskArchiveContent(project, tasks, trash, fallback))
	}
	return render(c, http.StatusOK, pages.TaskArchive(projects, project, tasks, trash, fallback))
}

// The nonblocking project catalog can lag the first task read after connecting.
// Only query servers with missing labels, once each for both tabs.
func (h *Handler) archiveMissingProjects(ctx context.Context, tasks []models.Task) map[string]string {
	hub := h.remoteHub()
	if hub == nil {
		return nil
	}
	known := make(map[string]bool)
	for _, server := range h.remoteServerGroups(ctx) {
		for _, project := range server.Projects {
			known[project.ID] = true
		}
	}
	labels := make(map[string]string)
	seen := make(map[string]bool)
	for _, task := range tasks {
		server, ok := remoteid.ServerOf(task.ProjectID)
		if !ok || known[task.ProjectID] || seen[server] {
			continue
		}
		seen[server] = true
		var projects []models.Project
		var readErr error
		if err := hub.Read(ctx, server, "Projects", "ListSelectorOptions", nil, &projects, &readErr); err != nil || readErr != nil {
			continue
		}
		for _, p := range projects {
			labels[p.ID] = p.Name
		}
	}
	return labels
}

type taskLifecycleArgs struct {
	TaskRef
	Action, View string
	TrashedAt    string
}

func (a taskLifecycleArgs) owner(h *Handler, ctx context.Context) (string, authz.Permission, error) {
	if a.Action == "pin" || a.Action == "unpin" {
		return a.checkProject(h.taskActionOwner(ctx, a.TaskID, authz.View))
	}
	return a.TaskRef.owner(h, ctx)
}

func (a taskLifecycleArgs) check(t *models.Task) error {
	if t.Category == models.CategoryChat || t.Category == models.CategoryPageChat {
		return statusErr(http.StatusNotFound, "task not found")
	}
	// Bind permanent deletion to the exact Trash entry confirmed by the user.
	if a.Action == "purge" && (t.TrashedAt == nil || t.TrashedAt.UTC().Format(time.RFC3339Nano) != a.TrashedAt) {
		return statusErr(http.StatusConflict, "Trash changed. Review the selection again.")
	}
	if (a.View == "trash" && t.TrashedAt == nil) || (a.View == "archive" && (t.ArchivedAt == nil || t.TrashedAt != nil)) {
		return statusErr(http.StatusConflict, "task location changed")
	}
	return nil
}

type taskLifecycleResult struct {
	CleanupFailed bool `json:"cleanup_failed,omitempty"`
}

var actTaskLifecycle = defineAction("task.lifecycle", func(h *Handler, ctx context.Context, a taskLifecycleArgs) (string, authz.Permission, error) {
	return a.owner(h, ctx)
}, func(h *Handler, ctx context.Context, a taskLifecycleArgs) (taskLifecycleResult, error) {
	t, err := h.loadTask(ctx, a.TaskID)
	if err != nil {
		return taskLifecycleResult{}, err
	}
	if err = a.check(t); err != nil {
		return taskLifecycleResult{}, err
	}
	ctx = persistence.WithTaskVisibilitySelection(ctx, t)
	switch a.Action {
	case "pin", "unpin":
		err = h.taskSvc.SetTaskPinned(ctx, t.ID, a.Action == "pin")
	case "archive":
		err = h.taskSvc.ArchiveTask(ctx, t.ID)
	case "restore":
		err = h.taskSvc.RestoreTask(ctx, t.ID)
	case "trash":
		err = h.taskSvc.TrashTask(ctx, t.ID)
	case "purge":
		err = h.taskSvc.PurgeTask(ctx, t.ID)
		if a.View == "trash" && errors.Is(err, service.ErrTaskPurgeCleanup) {
			applog.Infof("[task-archive] task %s cleanup failed: %v", t.ID, err)
			return taskLifecycleResult{CleanupFailed: true}, nil
		}
	default:
		return taskLifecycleResult{}, statusErr(http.StatusBadRequest, "invalid task action")
	}
	if errors.Is(err, service.ErrTaskVisibilityChanged) {
		err = statusErr(http.StatusConflict, err.Error())
	}
	if errors.Is(err, service.ErrTaskNotFoundInProject) {
		err = statusErr(http.StatusNotFound, "task not found")
	}
	return taskLifecycleResult{}, err
})

func (h *Handler) taskLifecycle(action string, bulk bool) echo.HandlerFunc {
	return func(c echo.Context) error {
		project := c.FormValue("project_id")
		ids := []string{c.Param("taskId")}
		view := ""
		if bulk {
			form, err := c.FormParams()
			if err != nil {
				return echo.ErrBadRequest
			}
			ids = form["task_id"]
			view = c.FormValue("view")
			if len(ids) == 0 || project == "" || (view != "archive" && view != "trash") {
				return echo.ErrBadRequest
			}
		}
		ctx := c.Request().Context()
		if models.IsSharedProjectID(project) {
			var err error
			ctx, err = h.archiveContext(ctx, project)
			if err != nil {
				return err
			}
		}
		// Check every owner and location before applying a bulk selection.
		seen := map[string]bool{}
		var actions []taskLifecycleArgs
		for _, id := range ids {
			if id == "" {
				return echo.ErrBadRequest
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			a := taskLifecycleArgs{TaskRef: TaskRef{TaskID: id, ProjectID: project}, Action: action, View: view}
			owner, perm, err := a.owner(h, ctx)
			if err != nil {
				return actionHTTPError(err)
			}
			if !models.InScope(ctx, owner) {
				return echo.ErrNotFound
			}
			if err = h.requireActionProject(ctx, owner, perm); err != nil {
				return projectAccessResponse(c, err)
			}
			a.ProjectID = owner
			if action == "purge" {
				a.TrashedAt = c.FormValue("trashed_at_" + id)
			}
			if bulk {
				t, err := h.loadTask(ctx, id)
				if err != nil {
					return actionHTTPError(err)
				}
				if err = a.check(t); err != nil {
					return actionHTTPError(err)
				}
			}
			actions = append(actions, a)
		}
		failed, cleanupFailed := 0, 0
		for _, a := range actions {
			result, err := actTaskLifecycle(h, ctx, a)
			if err != nil {
				if !bulk || action != "purge" {
					return actionHTTPError(err)
				}
				applog.Infof("[task-archive] task %s purge failed: %v", a.TaskID, err)
				failed++
			} else if result.CleanupFailed {
				cleanupFailed++
			}
		}
		if failed+cleanupFailed > 0 {
			message := purgeOutcome(len(actions)-failed, failed, cleanupFailed)
			trigger, _ := json.Marshal(map[string]map[string]string{
				"taskUpdated":     {"target": "body"},
				"openvibelyToast": {"target": "body", "status": "failed", "message": message},
			})
			c.Response().Header().Set("HX-Trigger", string(trigger))
			return h.TaskArchive(c)
		}
		if bulk {
			// Switching tabs can detach the submitting form before the response arrives.
			c.Response().Header().Set("HX-Trigger", `{"taskUpdated":{"target":"body"}}`)
			return h.TaskArchive(c)
		}
		trigger, _ := json.Marshal(map[string]any{"taskUpdated": map[string]string{"project_id": actions[0].ProjectID, "task_id": ids[0]}})
		c.Response().Header().Set("HX-Trigger", string(trigger))
		return c.NoContent(http.StatusNoContent)
	}
}

func purgeOutcome(deleted, failed, cleanupFailed int) string {
	tasks := func(n int) string {
		if n == 1 {
			return "1 task"
		}
		return fmt.Sprintf("%d tasks", n)
	}
	message := tasks(deleted) + " permanently deleted."
	if failed > 0 {
		message += " " + tasks(failed) + " could not be deleted."
	}
	if cleanupFailed > 0 {
		message += " Cleanup failed for " + tasks(cleanupFailed) + "."
	}
	return message
}
