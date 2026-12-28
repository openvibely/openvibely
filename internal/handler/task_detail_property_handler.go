package handler

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/web/templates/pages"
)

// UpdateTaskDetailProperty saves one property without replacing the mounted thread.
func (h *Handler) UpdateTaskDetailProperty(c echo.Context) error {
	projectID := h.mutationProjectID(c)
	if projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "project context required")
	}
	field := c.FormValue("field")
	args := taskPropertyArgs{
		TaskRef: TaskRef{TaskID: c.Param("taskId"), ProjectID: projectID},
		Field:   field, Value: strings.TrimSpace(c.FormValue("value")),
	}
	update := actTaskProperty
	if field == "prompt" && c.Request().Form.Has("original_prompt") {
		base := c.FormValue("original_prompt")
		args.OriginalPrompt = &base
		update = actTaskPropertyChecked
	}
	task, err := update(h, c.Request().Context(), args)
	if err != nil {
		return err
	}
	if c.Get("liveUI") == true {
		return c.NoContent(http.StatusOK)
	}
	switch field {
	case "git_auto_action", "git_auto_trigger", "auto_pr_target", "merge_target_branch", "auto_merge", "auto_merge_on_goal_achieved":
		return render(c, http.StatusOK, pages.TaskAutoMergePanel(task))
	case "prompt":
		return render(c, http.StatusOK, pages.TaskPromptPanel(task))
	}
	// The task feed updates inspector fields. A late HTML response could overwrite newer execution timing.
	return c.NoContent(http.StatusOK)
}

type taskPropertyArgs struct {
	TaskRef
	Field          string
	Value          string
	OriginalPrompt *string `remote:"raw"`
}

func (a taskPropertyArgs) ref() TaskRef { return a.TaskRef }

var actTaskProperty = defineAction("task.property", taskPropertyOwner, updateTaskProperty)
var actTaskPropertyChecked = defineAction("task.property.checked", taskPropertyOwner, updateTaskProperty)

func taskPropertyOwner(h *Handler, ctx context.Context, a taskPropertyArgs) (string, authz.Permission, error) {
	id, permission, err := a.TaskRef.owner(h, ctx)
	switch a.Field {
	case "git_auto_action", "git_auto_trigger", "auto_pr_target", "merge_target_branch", "auto_merge", "auto_merge_on_goal_achieved":
		permission = authz.Manage
	}
	return id, permission, err
}

func updateTaskProperty(h *Handler, ctx context.Context, a taskPropertyArgs) (*models.Task, error) {
	task, err := h.loadTask(ctx, a.TaskID)
	if err != nil {
		return nil, err
	}
	value := a.Value
	switch a.Field {
	case "git_auto_action", "git_auto_trigger", "auto_pr_target", "merge_target_branch":
		if value == "" && a.Field != "merge_target_branch" {
			return nil, statusErr(http.StatusBadRequest, "Missing Git setting")
		}
		switch a.Field {
		case "git_auto_action":
			task.GitAutoAction = value
		case "git_auto_trigger":
			task.GitAutoTrigger = value
		case "auto_pr_target":
			if task.GitAutoAction != models.GitCreatePR {
				return nil, statusErr(http.StatusBadRequest, "Select Create PR and a repository.")
			}
			target, err := h.resolveAutoPRTarget(ctx, task.ProjectID, value, nil)
			if err != nil {
				return nil, err
			}
			if target != nil {
				value = *target
			}
		default:
			task.MergeTargetBranch = value
		}
		if err := task.NormalizeGitSettings(); err != nil {
			return nil, statusErr(http.StatusBadRequest, err.Error())
		}
	case "agent_id":
		if value == "default" {
			model, err := h.selectTaskAgent(ctx, task.ProjectID, "default", "", false)
			if err != nil {
				return nil, statusErr(http.StatusBadRequest, err.Error())
			}
			value = model.ID
		}
		if value != "" {
			options, err := h.llmConfigRepo.ListBadgeOptions(ctx)
			if err != nil {
				return nil, err
			}
			found := false
			for _, option := range options {
				if option.ID == value {
					found = true
				}
			}
			if !found {
				return nil, statusErr(http.StatusBadRequest, "invalid model selection")
			}
		}
	case "agent_definition_id":
		if _, err := h.resolvePrimaryAgentDefinition(ctx, task.ProjectID, value); err != nil {
			return nil, err
		}
	case "auto_merge", "auto_merge_on_goal_achieved":
		if value == "true" && task.SwarmWithoutMerger() {
			return nil, statusErr(http.StatusBadRequest, models.ErrGitRequiresMerger.Error())
		}
		if value != "true" && value != "false" {
			return nil, statusErr(http.StatusBadRequest, "invalid auto-merge setting")
		}
	case "priority":
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 4 {
			return nil, statusErr(http.StatusBadRequest, "Priority must be between 1 and 4")
		}
	case "tag":
		tag, tagErr := models.NormalizeTaskTag(value)
		if tagErr != nil {
			return nil, statusErr(http.StatusBadRequest, tagErr.Error())
		}
		value = string(tag)
	case "prompt":
		if value == "" {
			return nil, statusErr(http.StatusBadRequest, "Prompt is required")
		}
		value, err = h.canonicalTaskMentions(ctx, task.ProjectID, value)
		if err != nil {
			return nil, err
		}
	case "category":
		valid := false
		for _, category := range models.SelectableCategories {
			if string(category) == value {
				valid = true
			}
		}
		if !valid {
			return nil, statusErr(http.StatusBadRequest, "invalid category")
		}
		if value == string(models.CategoryScheduled) {
			schedules, err := h.scheduleRepo.ListByTask(ctx, task.ID)
			if err != nil {
				return nil, err
			}
			if len(schedules) == 0 {
				return nil, statusErr(http.StatusBadRequest, "Add a schedule first")
			}
		}
		// Match task edit semantics: do not start work merely by changing a property.
		if task.Category != models.TaskCategory(value) {
			if task.Category == models.CategoryActive && (task.Status == models.StatusRunning || task.Status == models.StatusQueued) {
				err = h.taskSvc.UpdateCategory(ctx, task.ID, models.TaskCategory(value))
			} else {
				err = h.taskRepo.UpdateCategory(ctx, task.ID, models.TaskCategory(value))
			}
		}
		return task, err
	default:
		return nil, statusErr(http.StatusBadRequest, "unsupported task property")
	}
	if a.Field == "prompt" && a.OriginalPrompt != nil {
		ctx = persistence.WithTaskEditBase(ctx, task.ID, *a.OriginalPrompt)
	}
	if err := h.taskRepo.UpdateDetailProperty(ctx, task.ID, a.Field, value); err != nil {
		if errors.Is(err, persistence.ErrTaskEditConflict) || errors.Is(err, models.ErrAutoPRTargetLocked) {
			return nil, statusErr(http.StatusConflict, err.Error())
		}
		return nil, err
	}
	switch a.Field {
	case "git_auto_action", "git_auto_trigger", "auto_pr_target", "merge_target_branch", "auto_merge", "auto_merge_on_goal_achieved":
		return h.loadTask(ctx, task.ID)
	case "prompt":
		task.Prompt = value
	}
	return task, nil
}

var actGitBranches = defineAction("task.git-branches", func(h *Handler, ctx context.Context, id string) (string, authz.Permission, error) {
	return id, authz.View, nil
}, func(h *Handler, ctx context.Context, id string) ([]string, error) {
	p, err := h.projectRepo.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if p == nil || p.RepoPath == "" {
		return []string{}, nil
	}
	return service.LocalChangesBranches(ctx, p.RepoPath)
})

// GetGitBranches lists local targets for task Git automation.
// @Summary List local task target branches
// @Tags tasks
// @Produce json
// @Param project_id query string true "Project ID"
// @Success 200 {array} string "Local branches"
// @Router /api/tasks/git-branches [get]
func (h *Handler) GetGitBranches(c echo.Context) error {
	id, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	branches, err := actGitBranches(h, c.Request().Context(), id)
	if err != nil {
		return err
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, branches)
}

// Auto-PR uses the composer's GitHub choices, but its base is a local worktree
// branch. Reading the choices must not apply the user's manual PR preferences.
type gitTargets struct {
	Repositories   []changesRepositoryChoice `json:"repositories"`
	ProjectDefault string                    `json:"project_default"`
	DefaultBranch  string                    `json:"default_branch"`
	LinkedPR       *changesActionPreferences `json:"linked_pr,omitempty"`
	Unavailable    bool                      `json:"unavailable,omitempty"`
}

var actGitTargets = defineAction("task.git-targets", func(h *Handler, ctx context.Context, a TaskRef) (string, authz.Permission, error) {
	if a.TaskID != "" {
		return a.checkProject(viewTask(h, ctx, a.TaskID))
	}
	return a.ProjectID, authz.View, nil
}, func(h *Handler, ctx context.Context, a TaskRef) (gitTargets, error) {
	var result gitTargets
	project, err := h.projectRepo.GetByID(ctx, a.ProjectID)
	if err != nil || project == nil {
		return result, err
	}
	result.DefaultBranch, err = service.DefaultAutoPRBranch(ctx, h.settingsRepo, project)
	if err != nil {
		return result, err
	}
	choices, source, lookupErr := h.changesRepositories(ctx, project)
	result.Unavailable = lookupErr != nil
	if source == nil {
		if ref, parseErr := service.ParseGitHubRepoURL(project.RepoURL); parseErr == nil {
			source = &ref
		}
	}
	if len(choices) == 0 && source != nil {
		choices = []changesRepositoryChoice{{URL: source.HTMLURL, Name: source.FullName}}
	}
	result.Repositories = choices
	result.ProjectDefault = project.AutoPRTargetURL
	if result.ProjectDefault == "" && source != nil {
		result.ProjectDefault = source.HTMLURL
	}
	result.LinkedPR, err = h.linkedPRTarget(ctx, a.TaskID, source)
	return result, err
})

// GetGitTargets resolves repository names for task, schedule and webhook editors.
func (h *Handler) GetGitTargets(c echo.Context) error {
	id, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	targets, err := actGitTargets(h, c.Request().Context(), TaskRef{ProjectID: id, TaskID: c.QueryParam("task_id")})
	if err != nil {
		return actionHTTPError(err)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, targets)
}
