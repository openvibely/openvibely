package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/openvibely/openvibely/internal/llm/gitdiff"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/events"
	llmworkflow "github.com/openvibely/openvibely/internal/llm/workflow"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/update"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/openvibely/openvibely/web/templates/pages"
)

const (
	backlogSortCookieName             = "backlog_sort"
	completedSortCookieName           = "completed_sort"
	defaultBacklogSort                = "created_desc"
	defaultCompletedSort              = "completed_desc"
	taskThreadWindowLimitDefault      = 5
	taskThreadWindowLimitMax          = 100
	taskExecutionHistoryWindowDefault = 18
	taskExecutionHistoryWindowMax     = 100
)

type taskSortPreferences struct {
	Backlog   string
	Completed string
}

type taskDetailContentData struct {
	task             *models.Task
	taskGoal         *models.TaskGoal
	executionMetrics models.TaskExecutionMetrics
	schedules        []models.Schedule
	agents           []models.LLMConfig
	agentDefs        []persistence.AgentTaskUIOption
	attachments      []models.Attachment
	files            components.TaskFilesSnapshot
	reviewComments   []models.ReviewComment
}

func (h *Handler) loadTaskReviewComments(ctx context.Context, taskID string) []models.ReviewComment {
	if h.reviewCommentRepo == nil {
		return nil
	}
	comments, _ := h.reviewCommentRepo.ListByTask(ctx, taskID)
	return comments
}

func getSortPreference(c echo.Context, cookieName string) string {
	if cookie, err := c.Cookie(cookieName); err == nil {
		return cookie.Value
	}
	return ""
}

func getSortPreferences(c echo.Context) taskSortPreferences {
	preferences := taskSortPreferences{
		Backlog:   getSortPreference(c, backlogSortCookieName),
		Completed: getCompletedSortPreference(c),
	}
	if preferences.Backlog == "" {
		preferences.Backlog = defaultBacklogSort
	}
	if preferences.Completed == "" {
		preferences.Completed = defaultCompletedSort
	}
	return preferences
}

// getCompletedSortPreference reads the completed-sort cookie and migrates
// stale values written by older code that used created_asc/created_desc
// for the completed column.
func getCompletedSortPreference(c echo.Context) string {
	cookie, err := c.Cookie(completedSortCookieName)
	if err != nil {
		return ""
	}
	switch cookie.Value {
	case "created_asc":
		return "completed_asc"
	case "created_desc":
		return "completed_desc"
	}
	return cookie.Value
}

func isValidBacklogSort(sortBy string) bool {
	switch sortBy {
	case "title_asc", "title_desc", "created_asc", "created_desc", "priority_asc", "priority_desc":
		return true
	default:
		return false
	}
}

func formBoolEnabled(c echo.Context, name string, defaultValue bool) bool {
	values := c.Request().PostForm[name]
	if len(values) == 0 {
		return defaultValue
	}
	for _, value := range values {
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "true", "1", "on", "yes":
			return true
		}
	}
	return false
}

func swarmMergerEnabledFormValue(c echo.Context) bool {
	if _, ok := c.Request().PostForm["swarm_merger_enabled"]; ok {
		return formBoolEnabled(c, "swarm_merger_enabled", true)
	}
	return formBoolEnabled(c, "swarm_integrator_enabled", true)
}

func isValidCompletedSort(sortBy string) bool {
	switch sortBy {
	case "title_asc", "title_desc", "completed_asc", "completed_desc", "priority_asc", "priority_desc":
		return true
	default:
		return false
	}
}

func setTaskSortCookie(c echo.Context, cookieName string, sortBy string) {
	c.SetCookie(&http.Cookie{
		Name:     cookieName,
		Value:    sortBy,
		Path:     "/",
		MaxAge:   31536000, // 1 year
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
	})
}

func (h *Handler) listAgentDefinitions(ctx context.Context) []persistence.AgentTaskUIOption {
	if h.agentRepo == nil {
		return nil
	}
	loader := h.taskUIAgentOptionsLoader
	if loader == nil {
		loader = h.agentRepo.ListTaskUIOptions
	}
	agentDefs, err := loader(ctx)
	if err != nil {
		applog.Infof("[handler] listAgentDefinitions error: %v", err)
		return nil
	}
	return agentDefs
}

func (h *Handler) loadTaskGoal(ctx context.Context, taskID string) *models.TaskGoal {
	if h.taskGoalSvc == nil || taskID == "" {
		return nil
	}
	goal, err := h.taskGoalSvc.GetGoal(ctx, taskID)
	if err != nil {
		applog.Infof("[handler] loadTaskGoal task=%s error: %v", taskID, err)
		return nil
	}
	return goal
}

func (h *Handler) listTaskFormAgentDefinitions(ctx context.Context, projectID string, currentAgentID *string) []persistence.AgentTaskUIOption {
	agentDefs := h.listAgentDefinitions(ctx)
	out := selectableTaskAgentDefinitionsForProject(agentDefs, projectID)
	if currentAgentID == nil || *currentAgentID == "" {
		return out
	}
	for _, agent := range out {
		if agent.ID == *currentAgentID {
			return out
		}
	}
	for _, agent := range agentDefs {
		if agent.ID == *currentAgentID && agentTaskUIOptionAvailableToProject(agent, projectID) && agent.GeneratedStatus != models.AgentStatusArchived && agent.ArchivedAt == nil {
			return append([]persistence.AgentTaskUIOption{agent}, out...)
		}
	}
	return out
}

func (h *Handler) listScheduleAgentOptions(ctx context.Context, projectID string) []persistence.AgentScheduleOption {
	if h.agentRepo == nil {
		return nil
	}
	options, err := h.agentRepo.ListScheduleOptions(ctx, projectID)
	if err != nil {
		applog.Infof("[handler] listScheduleAgentOptions error: %v", err)
		return nil
	}
	return options
}

func (h *Handler) taskDetailAgentLabel(ctx context.Context, projectID string, agentDefinitionID *string) string {
	if h.agentRepo == nil || agentDefinitionID == nil || *agentDefinitionID == "" {
		return ""
	}
	option, err := h.agentRepo.GetTaskDetailAgentLabel(ctx, projectID, *agentDefinitionID)
	if err != nil {
		applog.Infof("[handler] taskDetailAgentLabel error: %v", err)
		return ""
	}
	if option == nil {
		return ""
	}
	return option.Name
}

func agentDefinitionAvailableToProject(agent models.Agent, projectID string) bool {
	if agent.Scope == models.AgentScopeProject {
		return agent.ProjectID != "" && agent.ProjectID == projectID
	}
	return true
}

func selectablePrimaryAgentDefinition(agent models.Agent) bool {
	return selectablePrimaryAgent(agent.Enabled, agent.SelectableAsPrimary, agent.GeneratedStatus, agent.ArchivedAt)
}

func agentTaskUIOptionAvailableToProject(agent persistence.AgentTaskUIOption, projectID string) bool {
	if agent.Scope == models.AgentScopeProject {
		return agent.ProjectID != "" && agent.ProjectID == projectID
	}
	return true
}

func selectableTaskUIAgentOption(agent persistence.AgentTaskUIOption) bool {
	return selectablePrimaryAgent(agent.Enabled, agent.SelectableAsPrimary, agent.GeneratedStatus, agent.ArchivedAt)
}

func selectablePrimaryAgent(enabled, selectableAsPrimary bool, generatedStatus models.AgentGeneratedStatus, archivedAt *time.Time) bool {
	return enabled && selectableAsPrimary && generatedStatus != models.AgentStatusArchived && archivedAt == nil
}

func selectableTaskAgentDefinitionsForProject(agentDefs []persistence.AgentTaskUIOption, projectID string) []persistence.AgentTaskUIOption {
	out := make([]persistence.AgentTaskUIOption, 0, len(agentDefs))
	for _, agent := range agentDefs {
		if !selectableTaskUIAgentOption(agent) || !agentTaskUIOptionAvailableToProject(agent, projectID) {
			continue
		}
		out = append(out, agent)
	}
	return out
}

func (h *Handler) resolvePrimaryAgentDefinition(ctx context.Context, projectID, agentDefinitionID string) (*string, error) {
	agentDefinitionID = strings.TrimSpace(agentDefinitionID)
	if agentDefinitionID == "" {
		return nil, nil
	}
	if h.agentRepo == nil {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "primary agent is unavailable")
	}
	agent, err := h.agentRepo.GetByID(ctx, agentDefinitionID)
	if err != nil {
		return nil, err
	}
	if agent == nil || !selectablePrimaryAgentDefinition(*agent) || !agentDefinitionAvailableToProject(*agent, projectID) {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "invalid primary agent")
	}
	return &agent.ID, nil
}

func taskCardWorktreePath(path string) string {
	if resolved, err := filepath.EvalSymlinks(path); err == nil {
		return resolved
	}
	return filepath.Clean(path)
}

func taskCardWorktreeLocked(project *models.Project, task *models.Task, locks map[string]bool) bool {
	if task == nil || strings.TrimSpace(task.WorktreePath) == "" {
		return false
	}
	if locks != nil {
		return locks[taskCardWorktreePath(task.WorktreePath)]
	}
	if project == nil {
		return false
	}
	return service.IsGitWorktreeLocked(project.RepoPath, task.WorktreePath)
}

func taskStatusMayMerge(status models.TaskStatus) bool {
	switch status {
	case models.StatusCompleted, models.StatusFailed, models.StatusCancelled:
		return true
	default:
		return false
	}
}

// Badge reads take no resource ID, so explicitly route them to each owner.
func (h *Handler) boardBadgeContext(ctx context.Context, scope string, tasks []models.Task) context.Context {
	if server, ok := remoteid.ServerOf(scope); ok {
		return remote.WithServer(ctx, server)
	}
	if !models.IsAggregateProject(scope) {
		return ctx
	}
	options := make(map[string]components.TaskBadgeOptions)
	for i := range tasks {
		server, ok := remoteid.ServerOf(tasks[i].ID)
		if !ok {
			continue
		}
		if _, loaded := options[server]; loaded {
			continue
		}
		owner := remote.WithServer(ctx, server)
		var badges components.TaskBadgeOptions
		if h.llmConfigRepo != nil {
			badges.Models, _ = h.llmConfigRepo.ListBadgeOptions(owner)
		}
		badges.Agents = h.listAgentDefinitions(owner)
		options[server] = badges
	}
	return components.WithRemoteBadges(ctx, options)
}

func (h *Handler) renderKanbanBoard(c echo.Context, tasks []models.Task, projectID string, sortPrefs taskSortPreferences, llmModels []models.LLMConfig) error {
	tasks = service.AttachSwarmChildren(tasks)
	agentDefs := h.listAgentDefinitions(c.Request().Context())
	return render(c, http.StatusOK, components.KanbanBoard(tasks, projectID, sortPrefs.Backlog, sortPrefs.Completed, llmModels, agentDefs))
}

func (h *Handler) renderTaskBoardRefresh(c echo.Context, projectID string, adjustSort func(*taskSortPreferences)) error {
	projectID = layout.WorkspaceProjectID(c.Request().Context(), projectID)
	sortPrefs := getSortPreferences(c)
	if adjustSort != nil {
		adjustSort(&sortPrefs)
	}

	tasks, err := h.taskSvc.ListBoardByProjectWithCategorySorts(c.Request().Context(), projectID, "", sortPrefs.Backlog, sortPrefs.Completed)
	if err != nil {
		applog.Infof("[handler] renderTaskBoardRefresh error listing tasks project=%s: %v", projectID, err)
		return err
	}
	c.SetRequest(c.Request().WithContext(h.boardBadgeContext(c.Request().Context(), projectID, tasks)))
	agents, err := h.llmConfigRepo.ListBadgeOptions(c.Request().Context())
	if err != nil {
		applog.Infof("[handler] renderTaskBoardRefresh error listing LLM configs project=%s: %v", projectID, err)
		return err
	}
	return h.renderKanbanBoard(c, tasks, projectID, sortPrefs, agents)
}

func (h *Handler) ListTasks(c echo.Context) error {
	projectID := c.QueryParam("project_id")
	isHTMX := isHTMX(c)
	htmxTarget := c.Request().Header.Get("HX-Target")
	applog.Debugf("[handler] ListTasks project=%s htmx=%v target=%s", projectID, isHTMX, htmxTarget)

	// Read sort preferences from cookies
	sortPrefs := getSortPreferences(c)
	if sortPrefs.Backlog != "" || sortPrefs.Completed != "" {
		applog.Debugf("[handler] ListTasks using sort preferences: backlog=%s completed=%s", sortPrefs.Backlog, sortPrefs.Completed)
	}

	// For kanban-board-only refreshes (SSE, etc.), project_id must be provided
	if isHTMX && htmxTarget != "main-content" {
		if projectID == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "project_id required")
		}
		tasks, err := h.taskSvc.ListBoardByProjectWithCategorySorts(c.Request().Context(), projectID, "", sortPrefs.Backlog, sortPrefs.Completed)
		if err != nil {
			applog.Infof("[handler] ListTasks error: %v", err)
			return err
		}
		tasks = service.AttachSwarmChildren(tasks)
		applog.Debugf("[handler] ListTasks found %d tasks", len(tasks))
		c.SetRequest(c.Request().WithContext(h.boardBadgeContext(c.Request().Context(), projectID, tasks)))
		agents, _ := h.llmConfigRepo.ListBadgeOptions(c.Request().Context())
		return h.renderKanbanBoard(c, tasks, projectID, sortPrefs, agents)
	}

	// For full page and main-content swaps, default to first project.
	// The Tasks shell renders only the sidebar selector and the current project's
	// id, so the compact selector projection is sufficient; the full current
	// project is loaded via GetByID below.
	projects, _ := h.projectSvc.ListSelectorOptions(c.Request().Context())
	if projectID == "" && len(projects) > 0 {
		projectID = projects[0].ID
	}

	project, _ := h.projectSvc.GetByID(c.Request().Context(), projectID)
	if virtual := h.virtualProject(c.Request().Context(), projectID); virtual != nil {
		project = virtual
	}
	// Same-project navigation can reuse the browser's live task collection.
	// First loads, project changes and disconnected clients still get complete HTML.
	if isHTMX && projectID != "" && projectID == c.Request().Header.Get("X-OpenVibely-Live-Project") {
		return render(c, http.StatusOK, pages.TasksContent(project, nil, nil, nil, sortPrefs.Backlog, sortPrefs.Completed))
	}

	tasks, err := h.taskSvc.ListBoardByProjectWithCategorySorts(c.Request().Context(), projectID, "", sortPrefs.Backlog, sortPrefs.Completed)
	if err != nil {
		applog.Infof("[handler] ListTasks error: %v", err)
		return err
	}
	tasks = service.AttachSwarmChildren(tasks)
	applog.Debugf("[handler] ListTasks found %d tasks", len(tasks))

	c.SetRequest(c.Request().WithContext(h.boardBadgeContext(c.Request().Context(), projectID, tasks)))
	agents, _ := h.llmConfigRepo.ListBadgeOptions(c.Request().Context())
	agentDefs := h.listAgentDefinitions(c.Request().Context())

	if isHTMX {
		return render(c, http.StatusOK, pages.TasksContent(project, tasks, agents, agentDefs, sortPrefs.Backlog, sortPrefs.Completed))
	}

	return render(c, http.StatusOK, pages.Tasks(projects, project, tasks, agents, agentDefs, sortPrefs.Backlog, sortPrefs.Completed))
}

// GetTaskTags returns reusable custom task tags for the current project scope.
// @Summary List custom task tags
// @Description Returns sorted, case-insensitively unique custom tags, excluding built-in tags and chat tasks. Uses the current project when project_id is omitted.
// @Tags tasks
// @Produce json
// @Param project_id query string false "Project ID or __all_projects__ for all accessible projects"
// @Success 200 {array} string "Custom task tags (empty array when none exist)"
// @Failure 404 {object} ErrorResponse "Project not found"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /api/tasks/tags [get]
func (h *Handler) GetTaskTags(c echo.Context) error {
	projectID, err := h.getCurrentProjectID(c)
	if err != nil {
		return err
	}
	tags, err := h.taskRepo.ListCustomTags(c.Request().Context(), projectID)
	if err != nil {
		return err
	}
	if tags == nil {
		tags = []string{}
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, tags)
}

func (h *Handler) NewTask(c echo.Context) error {
	// Option requests belong to the selected destination, not the workspace.
	if c.QueryParam("agent_options") == "1" || c.QueryParam("model_options") == "1" {
		if server, remoteProject := remoteid.ServerOf(c.QueryParam("project_id")); remoteProject {
			if h.remoteDown(c.Request().Context(), server) {
				return echo.NewHTTPError(http.StatusServiceUnavailable, "Selected server is offline")
			}
			if !h.remoteSignedIn(c.Request().Context(), server) {
				return remoteReconnect(c, server)
			}
		}
		return h.renderNewTask(c)
	}
	return h.workspacePage(h.renderNewTask)(c)
}

func (h *Handler) renderNewTask(c echo.Context) error {
	ctx := c.Request().Context()
	projectID := c.QueryParam("project_id")
	var project *models.Project
	var err error
	if models.IsAggregateProject(projectID) {
		project = &models.Project{ID: projectID}
	} else {
		projectID, err = h.getCurrentProjectID(c)
		if err != nil {
			return err
		}
		project, err = h.projectSvc.GetByID(ctx, projectID)
		if err != nil {
			return err
		}
		if project == nil {
			return echo.NewHTTPError(http.StatusNotFound, "project not found")
		}
	}
	if c.QueryParam("agent_options") == "1" {
		if models.IsAggregateProject(project.ID) {
			return echo.NewHTTPError(http.StatusBadRequest, "Choose a destination project.")
		}
		options := make([]map[string]string, 0)
		if h.agentRepo != nil {
			definitions, err := h.agentRepo.ListTaskUIOptions(ctx)
			if err != nil {
				return err
			}
			for _, agent := range selectableTaskAgentDefinitionsForProject(definitions, project.ID) {
				options = append(options, map[string]string{"id": agent.ID, "name": agent.Name, "scope": string(agent.Scope), "project": agent.ProjectID})
			}
		}
		return c.JSON(http.StatusOK, options)
	}
	// Chat still requests option fragments. The task composer receives its
	// catalog and preferences from the active WebSocket subscription only.
	c.Response().Header().Set("Cache-Control", "no-store")
	if c.QueryParam("model_options") == "1" {
		agents, err := h.llmConfigRepo.ListPickerOptions(ctx)
		if err != nil {
			return err
		}
		defaultID := ""
		if project.DefaultAgentConfigID != nil {
			defaultID = *project.DefaultAgentConfigID
		}
		agents, err = h.retainProviderModelOption(ctx, agents, defaultID)
		if err != nil {
			return err
		}
		if models.IsAggregateProject(project.ID) {
			return echo.NewHTTPError(http.StatusBadRequest, "Choose a destination project.")
		}
		if currentID := c.QueryParam("current_id"); currentID != "" && currentID != "default" && currentID != "auto" {
			owner, _ := remoteid.ServerOf(currentID)
			server, _ := remoteid.ServerOf(project.ID)
			if owner != server {
				return echo.NewHTTPError(http.StatusBadRequest, "model belongs to a different server")
			}
			agents, err = h.retainProviderModelOption(ctx, agents, currentID)
			if err != nil {
				return err
			}
		}
		return render(c, http.StatusOK, components.ComposerModelOptions(agents, defaultID))
	}
	projects, err := h.projectSvc.ListSelectorOptions(ctx)
	if err != nil {
		return err
	}
	// The draft can change destination without reloading. Carry the compact
	// catalog once; the picker filters it against the selected project.
	var agentDefs []persistence.AgentTaskUIOption
	if models.IsAggregateProject(layout.WorkspaceProjectID(ctx, projectID)) {
		agentDefs = h.listAgentDefinitions(ctx)
	} else {
		agentDefs = h.listTaskFormAgentDefinitions(ctx, projectID, nil)
	}
	c.SetRequest(c.Request().WithContext(h.withTaskServerPreference(ctx, "")))
	if isHTMX(c) {
		return render(c, http.StatusOK, pages.NewTaskContent(project, nil, agentDefs, projects...))
	}
	return render(c, http.StatusOK, pages.NewTask(projects, project, nil, agentDefs))
}

func (h *Handler) applyTaskModel(ctx context.Context, task *models.Task, model string) {
	switch model {
	case "", models.TaskModelDefault:
		task.AgentID, task.ModelSelection = nil, models.TaskModelDefault
		if task.UsesStandardTaskModel() && h.llmConfigRepo != nil {
			if agent, err := h.selectTaskAgent(ctx, task.ProjectID, models.TaskModelDefault, "", false); err == nil && agent != nil {
				task.AgentID, task.ModelSelection = &agent.ID, models.TaskModelExplicit
			}
		}
	case models.TaskModelAuto:
		task.AgentID, task.ModelSelection = nil, models.TaskModelAuto
	default:
		task.AgentID, task.ModelSelection = &model, models.TaskModelExplicit
	}
}

func parseSwarmOptions(c echo.Context) *models.SwarmCreateOptions {
	if isSwarmTaskForm(c) {
		maxWorkers, _ := strconv.Atoi(c.FormValue("swarm_max_workers"))
		return &models.SwarmCreateOptions{
			MaxWorkers:      maxWorkers,
			WorkerIsolation: c.FormValue("swarm_worker_isolation"),
			ReviewerEnabled: formBoolEnabled(c, "swarm_reviewer_enabled", true),
			MergerEnabled:   swarmMergerEnabledFormValue(c),
		}
	}
	return nil
}

const delegationRequest = "\n\nUse parallel swarm workers for this task. Coordinate their assignments and verify the combined result."

func isSwarmTaskForm(c echo.Context) bool {
	v := c.FormValue("swarm_mode")
	return v == "on" || v == "true" || v == "1"
}

func taskRequiredFieldHTTPError(err error) *echo.HTTPError {
	switch {
	case errors.Is(err, models.ErrInvalidTaskTag), errors.Is(err, models.ErrInvalidWorkerIsolation):
		return echo.NewHTTPError(http.StatusBadRequest, err.Error())
	case errors.Is(err, service.ErrTaskTitleRequired):
		return echo.NewHTTPError(http.StatusBadRequest, "Task title is required")
	case errors.Is(err, service.ErrTaskPromptRequired):
		return echo.NewHTTPError(http.StatusBadRequest, "Task prompt is required")
	case errors.Is(err, service.ErrInvalidTaskPriority):
		return echo.NewHTTPError(http.StatusBadRequest, "Task priority must be between 1 and 4")
	default:
		return nil
	}
}

func (h *Handler) CreateTask(c echo.Context) error {
	projectID := c.QueryParam("project_id")
	if _, err := parseTaskAttachmentForm(c, "CreateTask"); err != nil {
		return err
	}
	threadDraft := c.QueryParam("from") == "new" && c.QueryParam("thread") == "1"
	scheduledDraft := threadDraft && c.FormValue("add_schedule") == "on"
	if threadDraft && strings.TrimSpace(c.FormValue("message")) == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "message is required")
	}
	priority, _ := strconv.Atoi(c.FormValue("priority"))
	category := models.TaskCategory(c.FormValue("category"))
	if category == "" {
		category = models.CategoryActive
	}
	if scheduledDraft {
		category = models.CategoryScheduled
	}
	startDraft := threadDraft && category == models.CategoryActive
	if threadDraft && priority == 0 {
		priority = 2
	}
	var scheduledFormValues scheduleFormValues
	if category == models.CategoryScheduled || scheduledDraft {
		var err error
		scheduledFormValues, err = parseScheduleForm(c, models.RepeatDaily)
		if err != nil {
			return scheduleFormHTTPError(err)
		}
	}
	if scheduledDraft || (category == models.CategoryScheduled && c.QueryParam("from") == "schedule") {
		if err := validatePanelScheduleStart(scheduledFormValues.runAt); err != nil {
			return err
		}
	}

	args := createTaskArgs{
		ProjectID:               projectID,
		Title:                   c.FormValue("title"),
		Category:                category,
		Priority:                priority,
		Prompt:                  c.FormValue("prompt"),
		Tag:                     models.TaskTag(c.FormValue("tag")),
		GitAutoAction:           c.FormValue("git_auto_action"),
		AutoPRTarget:            c.FormValue("auto_pr_target"),
		GitAutoTrigger:          c.FormValue("git_auto_trigger"),
		AutoMerge:               formBoolEnabled(c, "auto_merge", false),
		AutoMergeOnGoalAchieved: formBoolEnabled(c, "auto_merge_on_goal_achieved", false),
		MergeTargetBranch:       c.FormValue("merge_target_branch"),
		Goal:                    c.FormValue("goal"),
		AgentDefinitionID:       c.FormValue("agent_definition_id"),
	}
	if agentID := c.FormValue("agent_id"); agentID != "" && (!threadDraft || (agentID != "auto" && agentID != "default")) {
		args.AgentID = &agentID
	}
	if threadDraft {
		args.Draft = &threadDraftForm{
			AgentID:   c.FormValue("agent_id"),
			Effort:    parseEffortForm(c),
			Scheduled: scheduledDraft,
			Start:     startDraft,
			Computer:  c.FormValue("computer_enabled") == "on",
		}
		args.Prompt = strings.TrimSpace(c.FormValue("message"))
		args.Title = strings.TrimSpace(args.Title)
		if !startDraft || isSwarmTaskForm(c) {
			args.Draft.PendingSession = c.FormValue("attachment_session_id")
		}
		args.Draft.ImageSession = c.FormValue("attachment_session_id")
	}
	if c.FormValue("chain_trigger") != "" {
		form, err := parseChainForm(c)
		if err != nil {
			return err
		}
		args.Chain = &form
	}
	if c.FormValue("swarm_mode") == models.DynamicSwarm && args.Prompt != "" {
		args.Prompt += delegationRequest
		if threadDraft {
			c.Request().Form.Set("message", args.Prompt)
			c.Request().PostForm.Set("message", args.Prompt)
			if form := c.Request().MultipartForm; form != nil {
				form.Value["message"] = []string{args.Prompt}
			}
		}
	}
	args.Swarm = parseSwarmOptions(c)
	if category == models.CategoryScheduled || scheduledDraft {
		args.Schedule = &createScheduleForm{
			Timezone:            scheduledFormValues.timezone,
			LocalTime:           scheduledFormValues.localTime,
			RunAt:               scheduledFormValues.runAt,
			RepeatType:          scheduledFormValues.repeatType,
			RepeatInterval:      scheduledFormValues.repeatInterval,
			ClearContextOnStart: formBoolEnabled(c, "clear_context_on_start", true),
			Paused:              threadDraft && c.FormValue("schedule_enabled") == "false",
		}
	}
	if !threadDraft {
		if form, err := c.MultipartForm(); err == nil && form != nil && len(form.File["files"]) > 0 {
			if args.Files, err = h.stageUploads(c.Request().Context(), "", projectID, requestUploads(form.File["files"])); err != nil {
				return actionHTTPError(err)
			}
		}
	}
	applog.Infof("[handler] CreateTask project=%s title=%q category=%s priority=%d tag=%s prompt_len=%d",
		projectID, args.Title, args.Category, args.Priority, args.Tag, len(args.Prompt))
	created, err := actCreateTask(h, c.Request().Context(), args)
	if err != nil {
		if ok, resp := noModelsResponse(c, err); ok {
			applog.Infof("[handler] CreateTask blocked: no models configured project=%s", projectID)
			return resp
		}
		applog.Infof("[handler] CreateTask error: %v", err)
		return err
	}
	t := created.Task
	applog.Infof("[handler] CreateTask success id=%s", t.ID)

	if threadDraft && !isSwarmTaskForm(c) {
		c.SetParamNames("taskId")
		c.SetParamValues(t.ID)
		c.Set("newTaskThread", true)
		if startDraft {
			if created.Agent != nil {
				c.Set(newTaskThreadSelectedAgentContextKey, created.Agent)
			}
			err := h.TaskThreadSend(c)
			// Creation and first-send admission are separate owner actions. If
			// admission closes between them, undo this request's new task so a
			// rejected draft cannot leave a backlog task or duplicate on retry.
			var status *echo.HTTPError
			if errors.As(err, &status) && status.Code == http.StatusServiceUnavailable &&
				(status.Message == update.ErrLocalServicesDisabled.Error() || status.Message == update.ErrDraining.Error()) {
				cleanupCtx := context.WithoutCancel(h.actionCtx(c))
				var cleanupErr error
				if _, remote := remoteid.ServerOf(t.ID); remote {
					// Remote cleanup runs on the owner. Its public delete action only trashes.
					_, cleanupErr = actDeleteTask(h, cleanupCtx, TaskRef{TaskID: t.ID})
				} else {
					cleanupErr = h.taskSvc.DeleteObservedTask(cleanupCtx, t)
				}
				if cleanupErr != nil {
					applog.Infof("[handler] CreateTask admission rollback task=%s: %v", t.ID, cleanupErr)
					message := "The first message was not accepted, but the new task could not be removed. Check Backlog before retrying."
					setHTMXToast(c, message, "failed")
					return echo.NewHTTPError(http.StatusInternalServerError, message)
				}
			}
			return err
		}
		c.Response().Header().Set("X-Created-Task-ID", t.ID)
		c.Response().Header().Set("HX-Retarget", "#main-content")
		c.Response().Header().Set("HX-Reswap", "innerHTML")
		c.Response().Header().Set("HX-Push-Url", "/tasks/"+t.ID+"?project_id="+url.QueryEscape(layout.WorkspaceProjectID(c.Request().Context(), t.ProjectID)))
		return h.GetTaskThread(c)
	}

	// If created from the schedule page, return the updated schedule content for HTMX
	// or redirect native form submissions back to the project-scoped schedule page.
	if c.QueryParam("from") == "schedule" {
		if !isHTMX(c) {
			return c.Redirect(http.StatusSeeOther, "/schedule?project_id="+url.QueryEscape(layout.WorkspaceProjectID(c.Request().Context(), projectID)))
		}
		return h.renderScheduleContentForProject(c, projectID)
	}

	if c.QueryParam("from") == "new" {
		destination := "/tasks/" + t.ID + "?project_id=" + url.QueryEscape(layout.WorkspaceProjectID(c.Request().Context(), projectID))
		if isHTMX(c) {
			// Keep navigation inside the app shell. A bare HX-Location defaults
			// to replacing body, including the native desktop controls.
			location, _ := json.Marshal(map[string]string{
				"path": destination, "target": "#main-content", "swap": "innerHTML",
			})
			c.Response().Header().Set("X-Created-Task-ID", t.ID)
			c.Response().Header().Set("HX-Location", string(location))
			return c.NoContent(http.StatusOK)
		}
		return c.Redirect(http.StatusSeeOther, destination)
	}

	// Return the full kanban board
	return h.renderTaskBoardRefresh(c, projectID, nil)
}

type threadDraftForm struct {
	AgentID   string
	Effort    effortForm
	Scheduled bool
	Start     bool
	Computer  bool
	// PendingSession holds composer uploads to publish onto a task that is
	// not sent now; ImageSession only informs automatic model selection.
	PendingSession string
	ImageSession   string
}

type createScheduleForm struct {
	LocalTime           string
	Timezone            string
	RunAt               time.Time
	RepeatType          models.RepeatType
	RepeatInterval      int
	ClearContextOnStart bool
	Paused              bool
}

type createTaskArgs struct {
	ProjectID               string
	Title                   string
	Prompt                  string
	Category                models.TaskCategory
	Priority                int
	Tag                     models.TaskTag
	GitAutoAction           string `json:"git_auto_action,omitempty"`
	AutoPRTarget            string `json:"auto_pr_target,omitempty"`
	GitAutoTrigger          string `json:"git_auto_trigger,omitempty"`
	AutoMerge               bool
	AutoMergeOnGoalAchieved bool
	MergeTargetBranch       string
	Goal                    string
	AgentID                 *string
	AgentDefinitionID       string
	Chain                   *chainForm
	Swarm                   *models.SwarmCreateOptions
	Schedule                *createScheduleForm
	Draft                   *threadDraftForm
	Files                   []uploadFile
}

type createdTask struct {
	Task *models.Task
	// Agent is the model a thread draft selected for its first send.
	Agent *models.LLMConfig
}

var actCreateTask = defineAction("task.create", func(h *Handler, ctx context.Context, a createTaskArgs) (string, authz.Permission, error) {
	id, perm, err := editProject(h, ctx, a.ProjectID)
	if a.AutoMerge || a.AutoMergeOnGoalAchieved || (a.GitAutoAction != "" && a.GitAutoAction != models.GitOff) {
		perm = authz.Manage
	}
	return id, perm, err
}, func(h *Handler, ctx context.Context, a createTaskArgs) (createdTask, error) {
	defer removeStagedUploads(a.ProjectID, a.Files)
	return h.createTask(ctx, a)
})

func (h *Handler) requireModels(ctx context.Context) error {
	hasModels, err := h.llmConfigRepo.HasAny(ctx)
	if err != nil {
		applog.Infof("[handler] model availability check error: %v", err)
		return statusErr(http.StatusInternalServerError, "failed to check model availability")
	}
	if !hasModels {
		return errNoModels
	}
	return nil
}

func (h *Handler) createTask(ctx context.Context, a createTaskArgs) (createdTask, error) {
	var out createdTask
	category := a.Category
	draft := a.Draft
	if category == models.CategoryActive && h.localServicesAllowed != nil && !h.localServicesAllowed() {
		if _, _, remote := remoteid.Split(a.ProjectID); !remote {
			return out, statusErr(http.StatusServiceUnavailable, update.ErrLocalServicesDisabled.Error())
		}
	}
	var err error
	a.Prompt, err = h.canonicalTaskMentions(ctx, a.ProjectID, a.Prompt)
	if err != nil {
		return out, err
	}
	if draft != nil {
		// Sending immediately needs a model; saving a backlog or scheduled draft does not.
		if !draft.Scheduled && category == models.CategoryActive {
			if err := h.requireModels(ctx); err != nil {
				return out, err
			}
		}
		agent, err := h.selectTaskAgent(ctx, a.ProjectID, draft.AgentID, a.Prompt, hasPendingImages(draft.ImageSession))
		if err != nil && !draft.Scheduled && category != models.CategoryBacklog {
			return out, statusErr(http.StatusBadRequest, "no agent available")
		}
		if err == nil && agent != nil {
			if err := h.applyEffort(ctx, "", agent, draft.Effort); err != nil {
				return out, err
			}
			out.Agent = agent
		} else if draft.Effort.Effort != nil && *draft.Effort.Effort != "" {
			return out, statusErr(http.StatusBadRequest, "reasoning effort requires a selected model")
		}
		if draft.Start && a.Swarm == nil {
			// The first composer send owns admission; do not also submit a worker run.
			category = models.CategoryBacklog
		}
	}
	// Creating an active task immediately submits it to the worker pool.
	// Block this when no models are configured so tasks do not get stuck queued.
	if category == models.CategoryActive {
		if err := h.requireModels(ctx); err != nil {
			return out, err
		}
	}

	t := &models.Task{
		ProjectID:               a.ProjectID,
		Title:                   a.Title,
		Category:                category,
		Priority:                a.Priority,
		Prompt:                  a.Prompt,
		Tag:                     a.Tag,
		GitAutoAction:           a.GitAutoAction,
		GitAutoTrigger:          a.GitAutoTrigger,
		AutoMerge:               a.AutoMerge,
		AutoMergeOnGoalAchieved: a.AutoMergeOnGoalAchieved,
		MergeTargetBranch:       a.MergeTargetBranch,
		AgentID:                 a.AgentID,
	}
	if a.GitAutoAction == models.GitOff {
		t.MergeTargetBranch = ""
	}
	if err := t.NormalizeGitSettings(); err != nil {
		return out, statusErr(http.StatusBadRequest, err.Error())
	}
	if t.GitAutoAction == models.GitCreatePR {
		t.AutoPRTargetURL, err = h.resolveAutoPRTarget(ctx, t.ProjectID, a.AutoPRTarget, nil)
		if err != nil {
			return out, err
		}
	}
	autoName := draft != nil && t.Title == ""
	if autoName {
		t.Title = service.ProvisionalTaskTitle(t.Prompt)
	}
	if a.Swarm == nil {
		if t.AgentID != nil && (*t.AgentID == models.TaskModelAuto || *t.AgentID == models.TaskModelDefault) {
			t.ModelSelection, t.AgentID = *t.AgentID, nil
		} else if draft != nil && draft.AgentID == models.TaskModelAuto {
			t.ModelSelection = models.TaskModelAuto
		}
		if t.AgentID == nil && t.ModelSelection != models.TaskModelAuto && out.Agent != nil {
			t.AgentID, t.ModelSelection = &out.Agent.ID, models.TaskModelExplicit
		}
	}
	if a.Chain != nil {
		config, err := a.Chain.config(t)
		if err != nil {
			return out, err
		}
		if err := setTaskPanelChainConfig(t, config); err != nil {
			return out, err
		}
	}
	if a.AgentDefinitionID != "" {
		resolved, err := h.resolvePrimaryAgentDefinition(ctx, a.ProjectID, a.AgentDefinitionID)
		if err != nil {
			return out, err
		}
		t.AgentDefinitionID = resolved
	}

	// Repeated requests may produce the same provisional title. Retry creation
	// with a unique suffix; explicit user titles retain duplicate validation.
	createWithTitle := func(create func() error) error {
		err := create()
		if autoName && errors.Is(err, service.ErrDuplicateTask) {
			runes := []rune(t.Title)
			if len(runes) > 49 {
				runes = runes[:49]
			}
			t.Title = string(runes) + " " + persistence.NewID()[:8]
			err = create()
		}
		return err
	}
	if sw := a.Swarm; sw != nil {
		if !sw.MergerEnabled && t.HasGitAutomation() {
			return out, statusErr(http.StatusBadRequest, models.ErrGitRequiresMerger.Error())
		}
		if h.swarmSvc == nil {
			return out, statusErr(http.StatusInternalServerError, "swarm service unavailable")
		}
		// Keep the planner stopped until pending uploads have been published.
		swarmCategory := category
		if draft != nil && category == models.CategoryActive {
			swarmCategory = models.CategoryBacklog
		}
		err = createWithTitle(func() error {
			created, createErr := h.swarmSvc.CreateSwarmTask(ctx, service.CreateSwarmTaskRequest{ProjectID: a.ProjectID, Title: t.Title, Prompt: t.Prompt, Goal: a.Goal, Category: swarmCategory, Priority: t.Priority, AgentID: t.AgentID, AgentDefinitionID: t.AgentDefinitionID, Tag: t.Tag, MaxWorkers: sw.MaxWorkers, WorkerIsolation: sw.WorkerIsolation, ReviewerEnabled: sw.ReviewerEnabled, MergerEnabled: sw.MergerEnabled, GitAutoAction: t.GitAutoAction, GitAutoTrigger: t.GitAutoTrigger, AutoPRTargetURL: t.AutoPRTargetURL, AutoMerge: t.AutoMerge, AutoMergeOnGoalAchieved: t.AutoMergeOnGoalAchieved, MergeTargetBranch: t.MergeTargetBranch})
			if created != nil {
				*t = *created
			}
			return createErr
		})
	} else {
		err = createWithTitle(func() error { return h.taskSvc.CreateWithGoal(ctx, t, a.Goal) })
	}
	if err != nil {
		if errors.Is(err, service.ErrDuplicateTask) {
			applog.Infof("[handler] CreateTask duplicate title=%q", t.Title)
			return out, statusErr(http.StatusConflict, "A task with this name already exists in this project")
		}
		if httpErr := taskRequiredFieldHTTPError(err); httpErr != nil {
			return out, statusErr(httpErr.Code, fmt.Sprint(httpErr.Message))
		}
		return out, err
	}
	out.Task = t

	rollback := func(step string, err error) (createdTask, error) {
		if rollbackErr := h.taskRepo.Delete(context.WithoutCancel(ctx), t.ID); rollbackErr != nil {
			return createdTask{}, fmt.Errorf("%s: %w; rolling back task: %v", step, err, rollbackErr)
		}
		return createdTask{}, err
	}
	// Save task computer opt-in before the first thread turn is submitted.
	if draft != nil && draft.Computer {
		if h.computerSvc == nil {
			return rollback("saving computer preference", statusErr(http.StatusBadRequest, "project computers unavailable"))
		}
		scoped, err := h.computerSvc.ForTask(ctx, t.ProjectID, t.ID)
		if err == nil {
			err = scoped.SetTaskEnabled(ctx, t.ProjectID, true)
		}
		if err != nil {
			return rollback("saving computer preference", statusErr(http.StatusBadRequest, err.Error()))
		}
	}
	// Persist the composer's preference before a scheduled task or swarm planner
	// can run; backlog drafts never pass through TaskThreadSend.
	if out.Agent != nil {
		if err := h.applyEffort(ctx, t.ID, out.Agent, draft.Effort); err != nil {
			return rollback("saving task effort", err)
		}
	}
	if draft != nil && draft.PendingSession != "" {
		if err := h.saveDeferredTaskUploads(ctx, t.ID, draft.PendingSession); err != nil {
			return rollback("saving attachments", err)
		}
	}
	if sc := a.Schedule; sc != nil {
		clearContext := sc.ClearContextOnStart
		sched, err := service.NewScheduleActionService(h.taskRepo, h.scheduleRepo).CreateForTask(ctx, service.CreateScheduleForTaskRequest{
			TaskID:              t.ID,
			Timezone:            sc.Timezone,
			LocalTime:           sc.LocalTime,
			RunAt:               sc.RunAt,
			RepeatType:          sc.RepeatType,
			RepeatInterval:      sc.RepeatInterval,
			ClearContextOnStart: &clearContext,
		})
		if err != nil {
			applog.Infof("[handler] CreateTask schedule create error: %v", err)
			return rollback("creating schedule", err)
		}
		if sc.Paused {
			if _, err := h.scheduleRepo.SetEnabledForTask(ctx, sched.ID, t.ID, false); err != nil {
				return rollback("pausing schedule", err)
			}
		}
		applog.Infof("[handler] CreateTask schedule created id=%s next_run=%v", sched.ID, sched.NextRun)
	}
	if autoName && h.llmSvc != nil {
		h.llmSvc.NameTaskAsync(ctx, *t, out.Agent)
	}
	if draft != nil && a.Swarm != nil && category == models.CategoryActive {
		if err := h.swarmSvc.StartPlanner(ctx, t.ID); err != nil {
			return out, err
		}
	}
	if len(a.Files) > 0 {
		h.persistTaskAttachmentFiles(ctx, t.ID, a.ProjectID, a.Files, "CreateTask")
	}
	return out, nil
}

func (h *Handler) populateTaskWorkflow(ctx context.Context, task *models.Task) {
	if task.SwarmRole == models.SwarmRoleParent {
		if children, childErr := h.taskRepo.ListSwarmChildrenForInspection(ctx, task.ProjectID, task.ID); childErr == nil {
			task.SwarmChildren = children
		}
	}
	if models.IsSwarmChildRole(task.SwarmRole) && task.ParentTaskID != nil {
		// Compact, project-scoped summary; a missing or cross-project parent leaves SwarmParent nil.
		if parent, parentErr := h.taskRepo.GetTaskForSwarmInspection(ctx, task.ProjectID, *task.ParentTaskID, ""); parentErr == nil && parent != nil {
			// The parent may remain blocked while a sibling runs. Use the same
			// activity data as the board for the initial Workflow link.
			if !models.IsTerminalStatus(parent.Status) {
				parent.SwarmChildren, _ = h.taskRepo.ListSwarmChildrenForInspection(ctx, task.ProjectID, parent.ID)
			}
			task.SwarmParent = parent
		}
	}
}

func (h *Handler) taskPickerOptions(ctx context.Context, task *models.Task) []models.LLMConfig {
	agents, _ := h.llmConfigRepo.ListPickerOptions(ctx)
	if task.AgentID != nil {
		var retainErr error
		agents, retainErr = h.retainProviderModelOption(ctx, agents, *task.AgentID)
		if retainErr != nil {
			applog.Infof("[handler] unable to load saved provider model: %v", retainErr)
		}
	}
	return agents
}

func (h *Handler) loadTaskDetailContentData(ctx context.Context, taskID string) (*taskDetailContentData, error) {
	task, err := h.taskSvc.GetByID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, echo.NewHTTPError(http.StatusNotFound, "task not found")
	}
	h.populateTaskWorkflow(ctx, task)
	executionMetrics, _ := h.execRepo.GetTaskExecutionMetrics(ctx, taskID)
	schedules, _ := h.scheduleRepo.ListByTask(ctx, taskID)
	agents := h.taskPickerOptions(ctx, task)
	attachments, _ := h.attachmentRepo.ListByTask(ctx, taskID)
	generated, err := h.attachmentRepo.ListGeneratedFiles(ctx, task.ProjectID, taskID)
	if err != nil {
		return nil, err
	}
	var messages []models.ChatAttachment
	if !service.IsTaskThread(task) && h.chatAttachmentRepo != nil {
		messages, err = h.chatAttachmentRepo.ListByTask(ctx, taskID)
		if err != nil {
			return nil, err
		}
	}
	agentDefs := h.listTaskFormAgentDefinitions(ctx, task.ProjectID, task.AgentDefinitionID)

	return &taskDetailContentData{
		task:             task,
		taskGoal:         h.loadTaskGoal(ctx, taskID),
		executionMetrics: executionMetrics,
		schedules:        schedules,
		agents:           agents,
		agentDefs:        agentDefs,
		attachments:      attachments,
		files:            components.TaskFilesSnapshot{TaskID: taskID, ProjectID: task.ProjectID, Messages: messages, Generated: generated},
		reviewComments:   h.loadTaskReviewComments(ctx, taskID),
	}, nil
}

func (h *Handler) renderTaskDetailContent(c echo.Context, taskID, selectedTab string) error {
	data, err := h.loadTaskDetailContentData(c.Request().Context(), taskID)
	if err != nil {
		return err
	}
	return h.renderTaskDetailContentData(c, data, selectedTab)
}

func (h *Handler) renderTaskDetailContentData(c echo.Context, data *taskDetailContentData, selectedTab string) error {
	c.SetRequest(c.Request().WithContext(components.WithTaskFiles(c.Request().Context(), data.files)))
	return render(c, http.StatusOK, pages.TaskDetailContent(data.task, data.taskGoal, &data.executionMetrics, data.schedules, data.agents, data.agentDefs, data.attachments, selectedTab, data.reviewComments))
}

func (h *Handler) GetTask(c echo.Context) error {
	taskID := c.Param("taskId")
	isHTMX := isHTMX(c)
	applog.Infof("[handler] GetTask id=%s htmx=%v", taskID, isHTMX)

	if isHTMX && c.Request().Header.Get("X-Task-Pane") == "1" && (c.Request().Header.Get("X-OV-Inspector") != "" || c.Request().Header.Get("X-OV-Pane-Version") == "2") {
		return h.getPaneSnapshot(c, taskID)
	}
	data, err := h.loadTaskDetailContentData(c.Request().Context(), taskID)
	if err != nil {
		if httpErr, ok := err.(*echo.HTTPError); ok && httpErr.Code == http.StatusNotFound {
			applog.Infof("[handler] GetTask not found id=%s", taskID)
		} else {
			applog.Infof("[handler] GetTask error: %v", err)
		}
		return err
	}
	applog.Infof("[handler] GetTask id=%s schedules=%d attachments=%d", taskID, len(data.schedules), len(data.attachments))

	// Determine default tab
	defaultTab := c.QueryParam("tab")
	if defaultTab == "" {
		defaultTab = "chat"
	}
	// Migrate old/alternate thread tab params to the internal chat tab key.
	if defaultTab == "history" || defaultTab == "thread" {
		defaultTab = "chat"
	}
	applog.Infof("[handler] GetTask id=%s defaultTab=%s", taskID, defaultTab)

	if defaultTab == "chat" || c.Request().Header.Get("X-OpenVibely-Thread-Refresh") == "true" {
		return h.getTaskThread(c, data, defaultTab)
	}
	if isHTMX {
		return h.renderTaskDetailContentData(c, data, defaultTab)
	}

	// Full page load: wrap in layout
	projects, _ := h.projectSvc.ListSelectorOptions(c.Request().Context())
	c.SetRequest(c.Request().WithContext(components.WithTaskFiles(c.Request().Context(), data.files)))
	return render(c, http.StatusOK, pages.TaskDetailPage(projects, data.task, data.taskGoal, &data.executionMetrics, data.schedules, data.agents, data.agentDefs, data.attachments, defaultTab, data.reviewComments))
}

// GetTaskExecutions returns the bounded execution-history fragment for a task.
// The default polling path renders only the latest window; older pages are loaded
// deliberately through ?before=<exec_id> so recurring polls do not reload all
// historical output bytes.
func (h *Handler) GetTaskExecutions(c echo.Context) error {
	taskID := c.Param("taskId")

	task, err := h.taskSvc.GetByID(c.Request().Context(), taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return echo.NewHTTPError(http.StatusNotFound, "task not found")
	}

	limit := parseThreadWindowLimit(c.QueryParam("limit"), taskExecutionHistoryWindowDefault, taskExecutionHistoryWindowMax)
	executions, hasOlder, err := h.loadTaskExecutionHistoryWindow(c.Request().Context(), taskID, c.QueryParam("before"), limit)
	if err != nil {
		return err
	}
	if c.QueryParam("before") != "" {
		return render(c, http.StatusOK, components.TaskExecutionHistoryOlderPage(task, executions, hasOlder, limit))
	}

	return render(c, http.StatusOK, components.TaskExecutionHistory(task, executions, hasOlder, limit))
}

// GetTaskDetailStatus returns just the task detail metrics (status badges) for polling updates
func (h *Handler) GetTaskDetailStatus(c echo.Context) error {
	taskID := c.Param("taskId")

	task, err := h.taskSvc.GetByID(c.Request().Context(), taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return echo.NewHTTPError(http.StatusNotFound, "task not found")
	}

	metrics, err := h.execRepo.GetTaskExecutionMetrics(c.Request().Context(), taskID)
	if err != nil {
		applog.Infof("[handler] GetTaskDetailStatus error loading execution metrics task=%s: %v", taskID, err)
	}

	agents, _ := h.llmConfigRepo.ListBadgeOptions(c.Request().Context())
	agentLabel := h.taskDetailAgentLabel(c.Request().Context(), task.ProjectID, task.AgentDefinitionID)

	return render(c, http.StatusOK, pages.TaskDetailMetricsWithGoal(task, metrics, agents, agentLabel, h.loadTaskGoal(c.Request().Context(), taskID)))
}

// GetTaskDetailActions returns just the action buttons fragment (Run Now / Edit / Delete).
// Called by the task detail page when a task_status_changed SSE event or polling detects
// that a task has transitioned to a terminal state, so the buttons update without a full refresh.
func (h *Handler) GetTaskDetailActions(c echo.Context) error {
	taskID := c.Param("taskId")

	task, err := h.taskSvc.GetDetailActionMetadata(c.Request().Context(), taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return echo.NewHTTPError(http.StatusNotFound, "task not found")
	}

	return render(c, http.StatusOK, pages.TaskDetailActions(task))
}

func taskBranchSlug(title string) string {
	slug := strings.ToLower(title)
	slug = regexp.MustCompile(`[^a-z0-9-]+`).ReplaceAllString(slug, "-")
	slug = regexp.MustCompile(`-+`).ReplaceAllString(slug, "-")
	slug = strings.Trim(slug, "-")
	if len(slug) > 50 {
		slug = slug[:50]
	}
	return slug
}

func expectedTaskBranchName(task *models.Task) string {
	if task == nil || len(task.ID) < 8 {
		return ""
	}
	slug := taskBranchSlug(task.Title)
	if slug == "" {
		slug = task.ID[:8]
	}
	return fmt.Sprintf("task/%s-%s", task.ID[:8], slug)
}

func gitRefExists(ctx context.Context, repoDir, ref string) bool {
	if repoDir == "" || ref == "" {
		return false
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--verify", ref)
	cmd.WaitDelay = time.Second
	cmd.Dir = repoDir
	return cmd.Run() == nil
}

// A target rebase can rewrite fast-forwarded commits without changing their
// patches. Only unmatched commits on the task side should reopen the merge.
func gitBranchHasUnmatchedCommits(ctx context.Context, repoDir, targetRef, branchRef string) (bool, error) {
	cmd := exec.CommandContext(ctx, "git", "rev-list", "--cherry-pick", "--right-only", "--count", "--end-of-options", targetRef+"..."+branchRef, "--")
	cmd.WaitDelay = time.Second
	cmd.Dir = repoDir
	out, err := cmd.Output()
	if err != nil {
		return false, err
	}
	return strings.TrimSpace(string(out)) != "0", nil
}

func worktreeCurrentBranch(ctx context.Context, worktreePath string) string {
	if worktreePath == "" {
		return ""
	}
	cmd := exec.CommandContext(ctx, "git", "rev-parse", "--abbrev-ref", "HEAD")
	cmd.WaitDelay = time.Second
	cmd.Dir = worktreePath
	out, err := cmd.Output()
	if err != nil {
		return ""
	}
	branch := strings.TrimSpace(string(out))
	if branch == "HEAD" {
		return ""
	}
	return branch
}

// recoverTaskWorktreeState reattaches conventional task worktree metadata and
// reconciles stale merge_status with current Git ancestry before render/merge
// decisions hide local actions.
func (h *Handler) recoverTaskWorktreeState(ctx context.Context, task *models.Task, project *models.Project) bool {
	if task == nil || project == nil || project.RepoPath == "" {
		return false
	}

	changed := false
	worktreePath := task.WorktreePath
	if worktreePath == "" && task.ID != "" {
		candidate := filepath.Join(project.RepoPath, ".worktrees", fmt.Sprintf("task_%s", task.ID))
		if info, err := os.Stat(candidate); err == nil && info.IsDir() && service.IsGitRepoContext(ctx, candidate) {
			worktreePath = candidate
			task.WorktreePath = candidate
			changed = true
		}
	}

	worktreeBranch := task.WorktreeBranch
	if worktreePath != "" {
		// The checked-out branch is authoritative for an active worktree. Follow-up
		// lineage can replace the stored branch while retaining/replacing the path;
		// using the stale DB branch makes headers, file stats, and lazy file indices
		// disagree with the live target-to-working-tree diff.
		if currentBranch := worktreeCurrentBranch(ctx, worktreePath); currentBranch != "" && currentBranch != worktreeBranch {
			if worktreeBranch != "" {
				applog.Infof("[task-changes] recovering task=%s worktree branch metadata stored=%s current=%s", task.ID, worktreeBranch, currentBranch)
			}
			worktreeBranch = currentBranch
		}
	}
	if worktreeBranch == "" {
		candidate := expectedTaskBranchName(task)
		if gitRefExists(ctx, project.RepoPath, candidate) {
			worktreeBranch = candidate
		}
	}
	if worktreeBranch != "" && task.WorktreeBranch != worktreeBranch {
		task.WorktreeBranch = worktreeBranch
		changed = true
	}

	if changed && task.WorktreeBranch != "" {
		if err := h.taskRepo.UpdateWorktreeInfo(ctx, task.ID, task.WorktreePath, task.WorktreeBranch); err != nil {
			applog.Infof("[handler] recoverTaskWorktreeState: failed to update worktree info for task %s: %v", task.ID, err)
		}
	}

	if task.WorktreeBranch == "" || task.Status == models.StatusRunning || task.Status == models.StatusQueued {
		return changed
	}
	targetBranch := task.MergeTargetBranch
	if targetBranch == "" {
		targetBranch = service.GetDefaultBranchContext(ctx, project.RepoPath)
	}
	if targetBranch == "" {
		return changed
	}

	if task.MergeStatus == models.MergeStatusMerged {
		ahead, err := gitBranchHasUnmatchedCommits(ctx, project.RepoPath, targetBranch, task.WorktreeBranch)
		if err != nil || !ahead {
			return changed
		}
		if err := h.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusPending); err != nil {
			applog.Infof("[handler] recoverTaskWorktreeState: failed to reset stale merge_status for task %s: %v", task.ID, err)
		} else {
			task.MergeStatus = models.MergeStatusPending
			changed = true
		}
	}
	return changed
}

func (h *Handler) taskRebaseAvailable(ctx context.Context, task *models.Task, project *models.Project, branchAlreadyMerged bool) bool {
	return h.taskRebaseAvailableWithLocks(ctx, task, project, branchAlreadyMerged, nil)
}

func (h *Handler) taskRebaseAvailableWithLocks(ctx context.Context, task *models.Task, project *models.Project, branchAlreadyMerged bool, worktreeLocks map[string]bool) bool {
	if task == nil || project == nil || project.RepoPath == "" || task.WorktreeBranch == "" || task.WorktreePath == "" {
		return false
	}
	if branchAlreadyMerged || task.MergeStatus == models.MergeStatusMerged {
		return false
	}
	if len(service.ActiveConflictFiles(project.RepoPath)) > 0 || taskCardWorktreeLocked(project, task, worktreeLocks) {
		return false
	}
	if status, err := service.GitStatusPorcelain(ctx, task.WorktreePath); err != nil || strings.TrimSpace(status) != "" {
		return false
	}
	targetBranch := task.MergeTargetBranch
	if targetBranch == "" {
		targetBranch = service.GetDefaultBranch(project.RepoPath)
	}
	if targetBranch == "" {
		return false
	}
	return service.IsBranchDivergedFromTarget(project.RepoPath, task.WorktreeBranch, targetBranch)
}

func taskBranchAlreadyMergedForProject(ctx context.Context, task *models.Task, project *models.Project) bool {
	if task == nil || task.WorktreeBranch == "" || project == nil || project.RepoPath == "" {
		return false
	}
	if task.Status == models.StatusRunning || task.Status == models.StatusQueued {
		return false
	}
	if task.WorktreePath != "" {
		if statusOut, statusErr := service.GitStatusPorcelain(ctx, task.WorktreePath); statusErr == nil && strings.TrimSpace(statusOut) != "" {
			return false
		}
	}

	targetBranch := task.MergeTargetBranch
	if targetBranch == "" {
		targetBranch = service.GetDefaultBranchContext(ctx, project.RepoPath)
	}
	if targetBranch == "" {
		return false
	}
	if service.IsBranchTipMergedInto(ctx, project.RepoPath, task.WorktreeBranch, targetBranch) {
		return true
	}
	// Older versions reset merged tasks to pending after a target rebase.
	// Require evidence that this exact task tip was once the target tip too.
	if task.MergeStatus != models.MergeStatusPending || models.IsSelfTarget(task.WorktreeBranch, targetBranch) {
		return false
	}
	branchRef := "refs/heads/" + task.WorktreeBranch
	targetRef := "refs/heads/" + targetBranch
	ahead, err := gitBranchHasUnmatchedCommits(ctx, project.RepoPath, targetRef, branchRef)
	if err != nil || ahead {
		return false
	}
	fork := exec.CommandContext(ctx, "git", "merge-base", "--fork-point", targetRef, branchRef)
	fork.Dir = project.RepoPath
	fork.WaitDelay = time.Second
	point, err := fork.Output()
	if err != nil {
		return false
	}
	tip := exec.CommandContext(ctx, "git", "rev-parse", "--verify", branchRef)
	tip.Dir = project.RepoPath
	tip.WaitDelay = time.Second
	head, err := tip.Output()
	return err == nil && string(head) == string(point)
}

func (h *Handler) reconcileAlreadyMergedBranch(ctx context.Context, task *models.Task) bool {
	if task == nil || task.WorktreeBranch == "" {
		return false
	}
	project, err := h.projectRepo.GetByID(ctx, task.ProjectID)
	if err != nil || project == nil || project.RepoPath == "" {
		return false
	}
	h.recoverTaskWorktreeState(ctx, task, project)
	return taskBranchAlreadyMergedForProject(ctx, task, project)
}

type taskMergeActionState struct {
	UseWorktreeContent  bool
	BranchAlreadyMerged bool
	RebaseAvailable     bool
}

func (h *Handler) resolveTaskMergeActionStateForProject(ctx context.Context, task *models.Task, project *models.Project) taskMergeActionState {
	return h.resolveTaskMergeActionStateForProjectWithLocks(ctx, task, project, nil)
}

func (h *Handler) resolveTaskMergeActionStateForProjectWithLocks(ctx context.Context, task *models.Task, project *models.Project, worktreeLocks map[string]bool) taskMergeActionState {
	var state taskMergeActionState
	if task == nil {
		return state
	}
	h.recoverTaskWorktreeState(ctx, task, project)
	if task.WorktreeBranch == "" {
		return state
	}
	state.UseWorktreeContent = true
	state.BranchAlreadyMerged = taskBranchAlreadyMergedForProject(ctx, task, project)
	state.RebaseAvailable = h.taskRebaseAvailableWithLocks(ctx, task, project, state.BranchAlreadyMerged, worktreeLocks)
	return state
}

// Order snapshots on the task owner before reading Git state. SQLite updated_at
// has second precision, and a merge and follow-up can happen in the same second.
// Unix microseconds fit exactly in JS numbers. Keep consecutive reads monotonic.
var lastMergeRevision atomic.Int64

func nextMergeRevision() int64 {
	for {
		prev := lastMergeRevision.Load()
		next := max(time.Now().UnixMicro(), prev+1)
		if lastMergeRevision.CompareAndSwap(prev, next) {
			return next
		}
	}
}

// Keep only recent public confirmation IDs to correlate in-flight notifications
// with summary reads. Missing IDs never authorize a stale notification.
type mergeConfirmations struct {
	mu      sync.Mutex
	entries [128]struct{ taskID, key string }
	next    int
}

// Reserve the ID and revision together so a later summary can identify the
// merge even while its review counts are still being prepared.
func (m *mergeConfirmations) begin(taskID, key string) int64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	revision := nextMergeRevision()
	m.entries[m.next].taskID, m.entries[m.next].key = taskID, key
	m.next = (m.next + 1) % len(m.entries)
	return revision
}

func (m *mergeConfirmations) latest(taskID string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := 1; i <= len(m.entries); i++ {
		e := m.entries[(m.next+len(m.entries)-i)%len(m.entries)]
		if e.taskID == taskID {
			return e.key
		}
	}
	return ""
}

type taskChangesWorktreeState struct {
	ComposerAction    *composerGitAction
	MergeConfirmation string `remote:"raw"`
	// Remote summaries use the owner's snapshot, including any Git reconciliation
	// that happened after the caller's initial task lookup.
	MergeRevision     int64
	MergeStatus       models.MergeStatus
	MergeTargetBranch string
	WorktreeBranch    string
	WorktreePath      string
	// Gob omits empty strings. Distinguish a cleared count from an older owner.
	HasWorktreeSummary    bool
	WorktreeSummary       string
	UseWorktreeContent    bool
	DiffOutput            string
	FileStats             []service.WorktreeFileStat
	BranchAlreadyMerged   bool
	LocalMergeUnavailable bool
	ConflictRecovery      bool
	RebaseAvailable       bool
}

type taskMergeEligibility struct {
	TargetMissing    bool
	MergeAvailable   bool
	ConflictRecovery bool
	Reason           string
	TargetBranch     string
}

func (h *Handler) resolveTaskMergeEligibility(ctx context.Context, task *models.Task, project *models.Project, branchAlreadyMerged bool) taskMergeEligibility {
	if task == nil || project == nil || project.RepoPath == "" || !service.IsGitRepo(project.RepoPath) {
		return taskMergeEligibility{Reason: "project repository is unavailable"}
	}

	targetBranch := task.MergeTargetBranch
	if targetBranch == "" {
		targetBranch = service.GetDefaultBranch(project.RepoPath)
	}
	result := taskMergeEligibility{TargetBranch: targetBranch}

	hasActiveMerge := service.HasActiveMerge(project.RepoPath)
	activeConflictFiles := service.ActiveConflictFiles(project.RepoPath)
	conflictOwnerTaskID := ""
	if !hasActiveMerge {
		owner, err := h.taskRepo.ActiveMergeConflictOwner(ctx, project.ID)
		if err != nil {
			result.Reason = "merge conflict ownership could not be verified"
			return result
		}
		conflictOwnerTaskID = owner
		if len(activeConflictFiles) == 0 && conflictOwnerTaskID != "" {
			if err := h.taskRepo.ClearActiveMergeConflictOwner(ctx, conflictOwnerTaskID); err != nil {
				result.Reason = "stale merge conflict ownership could not be cleared"
				return result
			}
			conflictOwnerTaskID = ""
		}
	}
	ownsLiveConflict := (hasActiveMerge && service.ActiveMergeMatchesBranch(project.RepoPath, task.WorktreeBranch)) ||
		(!hasActiveMerge && conflictOwnerTaskID == task.ID && len(activeConflictFiles) > 0)
	if ownsLiveConflict {
		if task.MergeStatus != models.MergeStatusConflict {
			if err := h.taskRepo.UpdateMergeStatus(ctx, task.ID, models.MergeStatusConflict); err == nil {
				task.MergeStatus = models.MergeStatusConflict
			}
		}
		result.ConflictRecovery = true
		return result
	}
	if hasActiveMerge || len(activeConflictFiles) > 0 {
		result.Reason = "another merge or conflict is active in the project repository"
		return result
	}

	if branchAlreadyMerged || task.MergeStatus == models.MergeStatusMerged {
		result.Reason = "task branch is already merged"
		return result
	}
	if !taskStatusMayMerge(task.Status) {
		result.Reason = fmt.Sprintf("task status %s is not mergeable", task.Status)
		return result
	}
	if task.WorktreeBranch == "" || !gitRefExists(ctx, project.RepoPath, task.WorktreeBranch) {
		result.Reason = "task branch does not exist"
		return result
	}
	if targetBranch == "" || !gitRefExists(ctx, project.RepoPath, targetBranch) {
		result.TargetMissing = true
		result.Reason = "target branch does not exist"
		return result
	}

	if task.SwarmStatus == models.DynamicSwarm {
		if h.worktreeSvc == nil {
			result.Reason = "swarm worker status could not be verified"
			return result
		}
		if err := h.worktreeSvc.CheckSharedMerge(ctx, task); err != nil {
			result.Reason = err.Error()
			return result
		}
	}
	result.MergeAvailable = true
	return result
}

// resolveTaskChangesWorktreeState is the canonical handler-level resolver for
// Changes surfaces that need to choose live worktree state versus preserved
// execution diffs. Endpoint handlers remain responsible only for request
// parsing, review/PR loading, and rendering their specific fragments.
func (h *Handler) resolveTaskChangesWorktreeState(ctx context.Context, task *models.Task) taskChangesWorktreeState {
	return h.taskChangesState(ctx, task, false)
}

func (h *Handler) taskChangesState(ctx context.Context, task *models.Task, includeWorktreeSummary bool) (state taskChangesWorktreeState) {
	if task == nil {
		return state
	}
	if remote, err := h.remoteAct(ctx, task.ID, "changes.state", task.ID, &state); remote {
		if err != nil {
			applog.Infof("[task-changes] remote state task=%s: %v", task.ID, err)
		}
		return state
	}

	project, _ := h.projectRepo.GetByID(ctx, task.ProjectID)
	var preservedDiffOnce struct {
		val  string
		done bool
	}
	preservedDiff := func() string {
		if !preservedDiffOnce.done {
			preservedDiffOnce.val = h.savedDiffOutput(ctx, task.ID)
			preservedDiffOnce.done = true
		}
		return preservedDiffOnce.val
	}

	mergeState := h.resolveTaskMergeActionStateForProject(ctx, task, project)
	if includeWorktreeSummary {
		// Resolve on the worktree owner, after reconciliation and conflict checks.
		defer func() {
			if state.DiffOutput != "" && task.WorktreeBranch != "" && task.MergeStatus != models.MergeStatusMerged && !state.ConflictRecovery {
				state.ComposerAction = h.composerGitAction(ctx, task, project, !state.LocalMergeUnavailable)
			}
		}()
		// The Worktree panel compares committed branches only. The review below
		// may include uncommitted edits or a saved diff from before integration.
		state.HasWorktreeSummary = true
		if task.MergeStatus == models.MergeStatusMerged {
			state.MergeConfirmation = h.recentMerges.latest(task.ID)
		}
		if task.WorktreeBranch != "" && project != nil && project.RepoPath != "" {
			target := task.MergeTargetBranch
			if target == "" {
				target = service.GetDefaultBranchContext(ctx, project.RepoPath)
			}
			state.WorktreeSummary = pages.WorktreeFileSummary(service.GetWorktreeFileStats(project.RepoPath, task.WorktreeBranch, target))
		}
	}
	if !mergeState.UseWorktreeContent {
		state.DiffOutput = preservedDiff()
		return state
	}

	state.UseWorktreeContent = true
	state.BranchAlreadyMerged = mergeState.BranchAlreadyMerged
	mergeEligibility := h.resolveTaskMergeEligibility(ctx, task, project, state.BranchAlreadyMerged)
	// A missing old target must not prevent choosing a valid replacement.
	state.LocalMergeUnavailable = !mergeEligibility.MergeAvailable && !mergeEligibility.ConflictRecovery && !mergeEligibility.TargetMissing
	state.ConflictRecovery = mergeEligibility.ConflictRecovery
	state.RebaseAvailable = mergeEligibility.MergeAvailable && mergeState.RebaseAvailable
	isActive := task.Status == models.StatusRunning || task.Status == models.StatusQueued

	// For non-active merged tasks, live git diff is empty after integration;
	// preserve the execution diff for review while hiding local merge actions.
	if !isActive && task.MergeStatus == models.MergeStatusMerged {
		state.DiffOutput = preservedDiff()
		return state
	}

	if task.WorktreePath != "" && project != nil && project.RepoPath != "" {
		if _, err := os.Stat(task.WorktreePath); err == nil {
			targetBranch := task.MergeTargetBranch
			if targetBranch == "" {
				targetBranch = service.GetDefaultBranch(project.RepoPath)
			}
			useLiveUncommitted := isActive || task.MergeStatus != models.MergeStatusMerged
			if useLiveUncommitted {
				state.DiffOutput = service.GetWorktreeDiffWithUncommitted(project.RepoPath, task.WorktreeBranch, targetBranch, task.WorktreePath)
				state.FileStats = service.GetWorktreeFileStatsWithUncommitted(project.RepoPath, task.WorktreeBranch, targetBranch, task.WorktreePath)
			} else {
				state.DiffOutput = service.GetWorktreeDiff(project.RepoPath, task.WorktreeBranch, targetBranch)
				state.FileStats = service.GetWorktreeFileStats(project.RepoPath, task.WorktreeBranch, targetBranch)
			}
			// Cleanup may have removed the worktree while the read waited for
			// its lifecycle lock. Use the saved diff even for active tasks.
			if _, err := os.Stat(task.WorktreePath); os.IsNotExist(err) {
				state.DiffOutput = preservedDiff()
				state.FileStats = nil
				return state
			}
			// During a rerun, keep earlier reviewable changes available even when
			// the live worktree is temporarily empty. All Changes surfaces use
			// this fallback, so summary counts and the opened diff stay consistent.
			if strings.TrimSpace(state.DiffOutput) == "" && (isActive || state.BranchAlreadyMerged || service.IsBranchMerged(project.RepoPath, task.WorktreeBranch, targetBranch)) {
				if diff := preservedDiff(); diff != "" {
					state.DiffOutput = diff
					state.FileStats = nil
				}
			}
			return state
		}
	}

	// Missing/unavailable worktrees fall back to the preserved execution diff.
	state.DiffOutput = preservedDiff()
	state.FileStats = nil
	return state
}

// savedDiffOutput caps diffs saved before display limits existed.
func (h *Handler) savedDiffOutput(ctx context.Context, taskID string) string {
	diff, _ := h.execRepo.GetLatestNonEmptyDiffOutput(ctx, taskID)
	return gitdiff.Limit(diff)
}

// resolveTaskChangesDiffOutput resolves only the diff payload used by diff-only
// Changes fragments. The state decision is shared with full worktree renders.
func (h *Handler) resolveTaskChangesDiffOutput(ctx context.Context, task *models.Task) string {
	return h.resolveTaskChangesWorktreeState(ctx, task).DiffOutput
}

// resolveTaskChangesFileMeta resolves one lazy diff-card target without forcing
// worktree-backed requests through whole-task diff and stats generation.
func (h *Handler) resolveTaskChangesFileMeta(ctx context.Context, task *models.Task, fileIndex int) (components.DiffFileRenderMeta, bool) {
	if task == nil || fileIndex < 0 {
		return components.DiffFileRenderMeta{}, false
	}
	var found changesFileMeta
	if remote, err := h.remoteAct(ctx, task.ID, "changes.file", changesFileArgs{TaskID: task.ID, Index: fileIndex}, &found); remote {
		if err != nil {
			applog.Infof("[task-changes] remote file task=%s: %v", task.ID, err)
		}
		return found.Meta, found.OK
	}

	project, _ := h.projectRepo.GetByID(ctx, task.ProjectID)
	h.recoverTaskWorktreeState(ctx, task, project)

	preservedMeta := func() (components.DiffFileRenderMeta, bool) {
		diffOutput := h.savedDiffOutput(ctx, task.ID)
		return components.DiffRenderMetaByIndex(diffOutput, fileIndex)
	}

	if task.WorktreeBranch == "" {
		return preservedMeta()
	}

	isActive := task.Status == models.StatusRunning || task.Status == models.StatusQueued
	if !isActive && task.MergeStatus == models.MergeStatusMerged {
		return preservedMeta()
	}

	if task.WorktreePath == "" || project == nil || project.RepoPath == "" {
		return preservedMeta()
	}
	if _, err := os.Stat(task.WorktreePath); err != nil {
		return preservedMeta()
	}

	targetBranch := task.MergeTargetBranch
	if targetBranch == "" {
		targetBranch = service.GetDefaultBranchContext(ctx, project.RepoPath)
	}
	if targetBranch == "" {
		return components.DiffFileRenderMeta{}, false
	}

	useLiveUncommitted := isActive || task.MergeStatus != models.MergeStatusMerged
	var diffOutput string
	var ok bool
	if useLiveUncommitted {
		diffOutput, ok = service.GetWorktreeDiffFileWithUncommitted(ctx, project.RepoPath, task.WorktreeBranch, targetBranch, task.WorktreePath, fileIndex)
	} else {
		diffOutput, ok = service.GetWorktreeDiffFileWithUncommitted(ctx, project.RepoPath, task.WorktreeBranch, targetBranch, "", fileIndex)
	}
	if ctx.Err() != nil {
		return components.DiffFileRenderMeta{}, false
	}
	if _, err := os.Stat(task.WorktreePath); os.IsNotExist(err) {
		return preservedMeta()
	}
	if !ok {
		// Only use saved file indexes when the entire live diff is empty;
		// an out-of-range index in a nonempty live diff must remain missing.
		if isActive {
			empty, err := service.WorktreeDiffIsEmpty(ctx, project.RepoPath, targetBranch, task.WorktreePath)
			if err == nil && empty {
				return preservedMeta()
			}
		}
		if !isActive && (h.reconcileAlreadyMergedBranch(ctx, task) || service.IsBranchMergedContext(ctx, project.RepoPath, task.WorktreeBranch, targetBranch)) {
			return preservedMeta()
		}
		return components.DiffFileRenderMeta{}, false
	}
	meta, ok := components.DiffRenderMetaByIndex(diffOutput, 0)
	if !ok {
		return components.DiffFileRenderMeta{}, false
	}
	meta.Index = fileIndex
	return meta, true
}

func diffCounts(output string) (count, insertions, deletions int) {
	files := components.ParseDiffOutput(output)
	for _, file := range files {
		insertions += file.TooLargeAdds
		deletions += file.TooLargeDels
		for _, hunk := range file.Hunks {
			for _, line := range hunk.Lines {
				switch line.Type {
				case "add":
					insertions++
				case "del":
					deletions++
				}
			}
		}
	}
	return len(files) + gitdiff.OmittedFiles(output), insertions, deletions
}

// GetTaskChangesSummary returns authoritative counts without rendering diff cards.
func (h *Handler) GetTaskChangesSummary(c echo.Context) error {
	ctx := c.Request().Context()
	projectID := h.mutationProjectID(c)
	if projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "project context is required")
	}
	revision := nextMergeRevision()
	task, err := h.requireTaskInRequestProject(ctx, c.Param("taskId"), projectID)
	if err != nil {
		return err
	}
	state := h.taskChangesState(ctx, task, true)
	if _, remoteTask := remoteid.ServerOf(task.ID); remoteTask {
		revision = state.MergeRevision
		if revision != 0 {
			task.MergeStatus, task.MergeTargetBranch = state.MergeStatus, state.MergeTargetBranch
			task.WorktreeBranch, task.WorktreePath = state.WorktreeBranch, state.WorktreePath
		}
	}
	files, insertions, deletions := diffCounts(state.DiffOutput)
	metrics, err := h.execRepo.GetTaskExecutionMetrics(ctx, task.ID)
	if err != nil {
		return err
	}
	summary := map[string]any{
		"title": task.Title, "files": files, "insertions": insertions, "deletions": deletions,
		"review_comments":    len(h.loadTaskReviewComments(ctx, task.ID)),
		"merge_revision":     revision,
		"merge_confirmation": state.MergeConfirmation,
		"merge_status":       task.MergeStatus,
		"target_branch":      task.MergeTargetBranch,
		"has_worktree":       task.WorktreeBranch != "" || task.WorktreePath != "",
		"worktree_branch":    task.WorktreeBranch,
		"worktree_path":      task.WorktreePath,
		"action_revision":    fmt.Sprintf("%s:%s:%s:%s", task.Status, task.MergeStatus, task.WorktreeBranch, task.WorktreePath),
		"status":             task.Status, "duration": components.FormatDuration(metrics.LatestDurationMs),
	}
	if files > 0 {
		summary["composer_action"] = state.ComposerAction
	}
	if state.HasWorktreeSummary {
		summary["worktree_summary"] = state.WorktreeSummary
	}
	return c.JSON(http.StatusOK, summary)
}

// GetTaskChanges returns just the changes tab content for fresh updates when switching tabs.
// If the task has a worktree branch, it shows the worktree-specific diff.
func (h *Handler) GetTaskChanges(c echo.Context) error {
	taskID := c.Param("taskId")

	task, err := h.taskSvc.GetByID(c.Request().Context(), taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return echo.NewHTTPError(http.StatusNotFound, "task not found")
	}

	ctx := c.Request().Context()
	state := h.resolveTaskChangesWorktreeState(ctx, task)

	if c.QueryParam("composer_action") == "1" {
		var taskPR *models.TaskPullRequest
		if h.taskPullRequestRepo != nil {
			taskPR, _ = h.taskPullRequestRepo.GetByTaskID(ctx, taskID)
		}
		return render(c, http.StatusOK, pages.ComposerChangesAction(task, taskPR, state.LocalMergeUnavailable, state.ConflictRecovery))
	}

	reviewComments := h.loadTaskReviewComments(ctx, taskID)

	diffView := h.uiDiffViewPreference(ctx)

	if state.UseWorktreeContent {
		var taskPR *models.TaskPullRequest
		if h.taskPullRequestRepo != nil {
			taskPR, _ = h.taskPullRequestRepo.GetByTaskID(ctx, taskID)
		}
		return render(c, http.StatusOK, pages.TaskChangesWorktreeContentWithView(
			state.DiffOutput, task, state.FileStats, reviewComments, taskPR, state.LocalMergeUnavailable, state.ConflictRecovery, state.RebaseAvailable, diffView,
		))
	}

	return render(c, http.StatusOK, pages.TaskChangesContentWithView(state.DiffOutput, task.ID, reviewComments, diffView))
}

// GetTaskChangesFile returns one row chunk of a diff file.
func (h *Handler) GetTaskChangesFile(c echo.Context) error {
	taskID := c.Param("taskId")

	task, err := h.taskSvc.GetByID(c.Request().Context(), taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return echo.NewHTTPError(http.StatusNotFound, "task not found")
	}

	fileIndex, err := strconv.Atoi(c.QueryParam("file_index"))
	if err != nil || fileIndex < 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid file_index")
	}

	view := c.QueryParam("view")
	if view != "split" {
		view = "inline"
	}

	ctx := c.Request().Context()
	expectedPath, expectedRevision := c.QueryParam("file_path"), c.QueryParam("revision")
	chunk, err := strconv.Atoi(c.QueryParam("chunk"))
	if err != nil || chunk < 0 {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid chunk")
	}
	oldLine, newLine := 0, 0
	for name, value := range map[string]*int{"anchor_old_line": &oldLine, "anchor_new_line": &newLine} {
		if raw := c.QueryParam(name); raw != "" {
			parsed, err := strconv.Atoi(raw)
			if err != nil || parsed < 0 {
				return echo.NewHTTPError(http.StatusBadRequest, "invalid line anchor")
			}
			*value = parsed
		}
	}
	prepared, err := h.diffChunks.get(ctx, taskID, fileIndex, expectedRevision, func(loadCtx context.Context) (*preparedDiffChunks, error) {
		meta, exists := h.resolveTaskChangesFileMeta(loadCtx, task, fileIndex)
		if err := loadCtx.Err(); err != nil {
			return nil, err
		}
		if !exists {
			return nil, echo.NewHTTPError(http.StatusNotFound, "diff file no longer exists")
		}
		revision := components.DiffCodeRevision(meta.File)
		if expectedRevision != "" && expectedRevision != revision {
			return nil, echo.NewHTTPError(http.StatusConflict, "diff changed; reload Changes")
		}
		if components.DiffFileTooLarge(meta.File) {
			return nil, echo.NewHTTPError(http.StatusRequestEntityTooLarge, "diff file too large to display")
		}
		return prepareDiffChunks(meta, revision), nil
	})
	if err != nil {
		return err
	}
	if expectedPath != "" && expectedPath != prepared.path {
		return echo.NewHTTPError(http.StatusConflict, "diff files changed; reload the Changes view")
	}
	chunks := prepared.inline
	if view == "split" {
		chunks = prepared.split
	}
	if index, found := components.DiffChunkContainingLine(chunks, oldLine, newLine); found {
		chunk = index
	}
	if chunk >= len(chunks) {
		return echo.NewHTTPError(http.StatusBadRequest, "chunk out of range")
	}
	// Code snapshots are cached; annotations are always read fresh.
	comments := h.loadTaskReviewComments(ctx, taskID)
	return render(c, http.StatusOK, components.DiffChunk(chunks, prepared.index, view, taskID, comments, chunk, prepared.revision))
}

// GetTaskChangesLive returns only the diff viewer fragment for realtime updates.
func (h *Handler) GetTaskChangesLive(c echo.Context) error {
	taskID := c.Param("taskId")

	task, err := h.taskSvc.GetByID(c.Request().Context(), taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return echo.NewHTTPError(http.StatusNotFound, "task not found")
	}

	diffOutput := c.FormValue("diff_output")
	if diffOutput == "" {
		diffOutput = c.QueryParam("diff_output")
	}
	resolvedDiff := h.resolveTaskChangesDiffOutput(c.Request().Context(), task)
	if task.WorktreeBranch != "" {
		// A worktree Changes fragment never trusts an execution/ client HEAD diff:
		// use the same recovered target-to-current-worktree view as the full tab.
		// An empty resolved diff is valid when the worktree matches the target.
		diffOutput = resolvedDiff
	} else if diffOutput == "" {
		diffOutput = resolvedDiff
	}

	reviewComments := h.loadTaskReviewComments(c.Request().Context(), taskID)

	component := templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
		if _, err := io.WriteString(w, `<div id="diff-viewer-container">`); err != nil {
			return err
		}
		diffView := h.uiDiffViewPreference(c.Request().Context())
		if err := components.DiffViewer(diffOutput, task.ID, reviewComments, diffView).Render(ctx, w); err != nil {
			return err
		}
		_, err := io.WriteString(w, `</div>`)
		return err
	})

	return render(c, http.StatusOK, component)
}

// goalEdit is the edit form's goal controls; Present is false when the form
// had none.
type goalEdit struct {
	Present       bool
	Text          string
	StatusPresent bool
	Active        bool
}

func (h *Handler) applyGoalEdit(ctx context.Context, taskID string, g goalEdit) error {
	if !g.Present || h.taskGoalSvc == nil {
		return nil
	}
	existingGoal := h.loadTaskGoal(ctx, taskID)
	if g.Text == "" {
		if existingGoal != nil && existingGoal.Status != models.TaskGoalStatusCleared {
			return h.taskGoalSvc.ClearGoal(ctx, taskID, "user")
		}
		return nil
	}
	if existingGoal == nil || existingGoal.Status == models.TaskGoalStatusCleared || strings.TrimSpace(existingGoal.Objective) != g.Text {
		if _, err := h.taskGoalSvc.SetGoal(ctx, taskID, g.Text, service.GoalOptions{Actor: "user"}); err != nil {
			if err == service.ErrTaskGoalEmpty || err == service.ErrTaskGoalTooLong {
				return statusErr(http.StatusBadRequest, err.Error())
			}
			return err
		}
	}
	if !g.StatusPresent {
		return nil
	}
	latestGoal := h.loadTaskGoal(ctx, taskID)
	if latestGoal == nil || latestGoal.Status == models.TaskGoalStatusCleared {
		return nil
	}
	if g.Active && (latestGoal.Status == models.TaskGoalStatusPaused || latestGoal.Status == models.TaskGoalStatusBlocked) {
		return h.taskGoalSvc.ResumeGoal(ctx, taskID, "user")
	}
	if !g.Active && latestGoal.Status == models.TaskGoalStatusActive {
		return h.taskGoalSvc.PauseGoal(ctx, taskID, "user")
	}
	return nil
}

type updateTaskArgs struct {
	TaskRef
	SettingsHash            string
	Title                   string
	Prompt                  string
	Tag                     models.TaskTag
	TagPresent              bool
	Priority                string
	Category                models.TaskCategory
	AgentID                 string
	AgentDefinitionID       string
	GitAutoAction           string `json:"git_auto_action,omitempty"`
	GitAutoTrigger          string `json:"git_auto_trigger,omitempty"`
	AutoPRTarget            string `json:"auto_pr_target,omitempty"`
	AutoMerge               *bool
	AutoMergeOnGoalAchieved *bool
	MergeTargetBranch       string
	TargetPresent           bool
	Goal                    goalEdit
	Files                   []uploadFile
	RemoveAttachmentIDs     []string
}

func (h *Handler) UpdateTask(c echo.Context) error {
	taskID := c.Param("taskId")
	applog.Infof("[handler] UpdateTask id=%s", taskID)
	form, err := parseTaskAttachmentForm(c, "UpdateTask")
	if err != nil {
		return err
	}
	args := updateTaskArgs{
		SettingsHash:      c.FormValue("settings_hash"),
		TaskRef:           TaskRef{TaskID: taskID},
		Title:             c.FormValue("title"),
		Prompt:            c.FormValue("prompt"),
		Tag:               models.TaskTag(c.FormValue("tag")),
		TagPresent:        c.Request().Form.Has("tag"),
		Priority:          c.FormValue("priority"),
		Category:          models.TaskCategory(c.FormValue("category")),
		AgentID:           c.FormValue("agent_id"),
		AgentDefinitionID: c.FormValue("agent_definition_id"),
		GitAutoAction:     c.FormValue("git_auto_action"),
		GitAutoTrigger:    c.FormValue("git_auto_trigger"),
		AutoPRTarget:      c.FormValue("auto_pr_target"),
		MergeTargetBranch: c.FormValue("merge_target_branch"),
		TargetPresent:     c.Request().Form.Has("merge_target_branch"),
		Goal: goalEdit{
			Present:       c.FormValue("goal_present") != "",
			Text:          strings.TrimSpace(c.FormValue("goal")),
			StatusPresent: c.FormValue("goal_status_present") != "",
			Active:        c.FormValue("goal_active") == "on" || c.FormValue("goal_active") == "true",
		},
	}
	// The hidden sentinel marks a submitted checkbox; unchecked boxes send nothing.
	if c.FormValue("auto_merge_present") != "" {
		v := formBoolEnabled(c, "auto_merge", false)
		args.AutoMerge = &v
	}
	if c.FormValue("auto_merge_on_goal_achieved_present") != "" {
		v := formBoolEnabled(c, "auto_merge_on_goal_achieved", false)
		args.AutoMergeOnGoalAchieved = &v
	}
	for _, id := range strings.Split(c.FormValue("remove_attachments"), ",") {
		if id = strings.TrimSpace(id); id != "" {
			args.RemoveAttachmentIDs = append(args.RemoveAttachmentIDs, id)
		}
	}
	if form != nil && len(form.File["files"]) > 0 {
		if args.Files, err = h.stageUploads(c.Request().Context(), taskID, "", requestUploads(form.File["files"])); err != nil {
			return actionHTTPError(err)
		}
	}
	update := actUpdateTask
	if args.SettingsHash != "" {
		update = actUpdateTaskChecked
	}
	if _, err := update(h, c.Request().Context(), args); err != nil {
		var conflict *echo.HTTPError
		if errors.As(err, &conflict) && conflict.Code == http.StatusConflict && conflict.Message == persistence.ErrTaskEditConflict.Error() {
			c.Response().Header().Set("HX-Reswap", "none")
			c.Response().Header().Set("X-Task-Edit-Conflict", "true")
			setHTMXToast(c, persistence.ErrTaskEditConflict.Error(), "failed")
		}
		if ok, resp := noModelsResponse(c, err); ok {
			return resp
		}
		return err
	}
	if isHTMX(c) {
		return h.renderTaskDetailContent(c, taskID, "details")
	}
	return c.Redirect(http.StatusSeeOther, "/tasks/"+taskID)
}

// Distinct actions prevent older peers silently ignoring edit preconditions.
var actUpdateTask = defineAction("task.update", ownTaskRef[updateTaskArgs], updateTaskSettings)
var actUpdateTaskChecked = defineAction("task.update.checked", ownTaskRef[updateTaskArgs], updateTaskSettings)

func updateTaskSettings(h *Handler, ctx context.Context, a updateTaskArgs) (struct{}, error) {
	defer persistence.LockTaskSettings(a.TaskID)()
	taskID := a.TaskID
	defer removeStagedUploads(taskID, a.Files)
	task, err := h.loadTask(ctx, taskID)
	if err != nil {
		return struct{}{}, err
	}
	oldCategory := task.Category
	oldStatus := task.Status
	newCategory := a.Category
	isCancellableActiveWork := oldStatus == models.StatusRunning || oldStatus == models.StatusQueued || (oldStatus == models.StatusPending && models.IsSwarmChildRole(task.SwarmRole))
	stopActiveViaCategoryUpdate := oldCategory == models.CategoryActive && newCategory != oldCategory && newCategory != models.CategoryActive && isCancellableActiveWork
	if oldCategory != newCategory && newCategory == models.CategoryActive {
		hasModels, err := h.llmConfigRepo.HasAny(ctx)
		if err != nil {
			return struct{}{}, statusErr(http.StatusInternalServerError, "failed to check model availability")
		}
		if !hasModels {
			return struct{}{}, errNoModels
		}
	}

	task.Title = a.Title
	// Category transitions go through UpdateCategory after the field update so
	// completed_at, display order, events and execution lifecycle stay consistent.
	task.Category = oldCategory
	task.Prompt, err = h.canonicalTaskMentions(ctx, task.ProjectID, a.Prompt)
	if err != nil {
		return struct{}{}, err
	}
	if a.TagPresent {
		task.Tag = a.Tag
	}
	priority, err := strconv.Atoi(strings.TrimSpace(a.Priority))
	if strings.TrimSpace(a.Priority) == "" || err != nil {
		return struct{}{}, statusErr(http.StatusBadRequest, "Task priority must be between 1 and 4")
	}
	task.Priority = priority
	h.applyTaskModel(ctx, task, a.AgentID)
	agentDefID, err := h.resolvePrimaryAgentDefinition(ctx, task.ProjectID, a.AgentDefinitionID)
	if err != nil {
		return struct{}{}, err
	}
	task.AgentDefinitionID = agentDefID
	oldGit := *task
	if a.AutoMerge != nil || a.AutoMergeOnGoalAchieved != nil {
		task.GitAutoAction = ""
		task.GitAutoTrigger = ""
	}
	if a.GitAutoAction != "" {
		task.GitAutoAction = a.GitAutoAction
	}
	if a.GitAutoTrigger != "" {
		task.GitAutoTrigger = a.GitAutoTrigger
	}
	if a.AutoMerge != nil {
		task.AutoMerge = *a.AutoMerge
	}
	if a.AutoMergeOnGoalAchieved != nil {
		task.AutoMergeOnGoalAchieved = *a.AutoMergeOnGoalAchieved
	}
	if a.GitAutoAction == models.GitOff {
		// Existing worktrees still use their target for startup sync.
		if task.WorktreeBranch == "" && task.WorktreePath == "" {
			task.MergeTargetBranch = ""
		}
	} else if a.TargetPresent || a.MergeTargetBranch != "" {
		task.MergeTargetBranch = strings.TrimSpace(a.MergeTargetBranch)
	}

	if err := task.NormalizeGitSettings(); err != nil {
		return struct{}{}, statusErr(http.StatusBadRequest, err.Error())
	}
	changeRepository := task.GitAutoAction == models.GitCreatePR && a.AutoPRTarget != "" && a.AutoPRTarget != oldGit.AutoPRTarget()
	if h.projectAccessSvc != nil && (changeRepository || task.GitAutoAction != oldGit.GitAutoAction || task.GitAutoTrigger != oldGit.GitAutoTrigger || task.MergeTargetBranch != oldGit.MergeTargetBranch) {
		if err := h.projectAccessSvc.Require(ctx, task.ProjectID, authz.Manage); err != nil {
			return struct{}{}, err
		}
	}
	if changeRepository {
		if a.SettingsHash == "" {
			return struct{}{}, statusErr(http.StatusConflict, persistence.ErrTaskEditConflict.Error())
		}
		task.AutoPRTargetURL, err = h.resolveAutoPRTarget(ctx, task.ProjectID, a.AutoPRTarget, nil)
		if err != nil {
			return struct{}{}, err
		}
	}
	applog.Infof("[handler] UpdateTask id=%s title=%q category=%s->%s tag=%s", taskID, task.Title, oldCategory, newCategory, task.Tag)
	saveCtx := ctx
	if a.SettingsHash != "" {
		saveCtx = persistence.WithTaskEditBase(ctx, taskID, a.SettingsHash)
	}
	if err := h.taskSvc.Update(saveCtx, task); err != nil {
		if errors.Is(err, persistence.ErrTaskEditConflict) || errors.Is(err, models.ErrAutoPRTargetLocked) {
			return struct{}{}, statusErr(http.StatusConflict, err.Error())
		}
		if errors.Is(err, service.ErrDuplicateTask) {
			return struct{}{}, statusErr(http.StatusConflict, "A task with this name already exists in this project")
		}
		if httpErr := taskRequiredFieldHTTPError(err); httpErr != nil {
			return struct{}{}, httpErr
		}
		return struct{}{}, err
	}
	if err := h.applyGoalEdit(ctx, taskID, a.Goal); err != nil {
		return struct{}{}, err
	}
	if len(a.Files) > 0 {
		h.persistTaskAttachmentFiles(ctx, taskID, taskID, a.Files, "UpdateTask")
	}
	for _, attID := range a.RemoveAttachmentIDs {
		att, err := h.attachmentRepo.GetByID(ctx, attID)
		if err != nil || att == nil || att.TaskID != taskID {
			continue
		}
		if err := h.attachmentRepo.Delete(ctx, attID); err != nil {
			applog.Infof("[handler] UpdateTask error deleting attachment %s: %v", attID, err)
			continue
		}
		h.removeTaskAttachmentFileIfUnreferenced(ctx, taskID, att.FilePath, "UpdateTask")
	}

	// Detail edits are metadata saves: they may change the stored category but
	// never activate or enqueue work.
	if stopActiveViaCategoryUpdate {
		return struct{}{}, h.taskSvc.UpdateCategory(ctx, taskID, newCategory)
	}
	if oldCategory != newCategory {
		return struct{}{}, h.taskRepo.UpdateCategory(ctx, taskID, newCategory)
	}
	return struct{}{}, nil
}

func liveTaskListRequest(c echo.Context) bool {
	header := c.Request().Header
	target := header.Get("HX-Target")
	return (target == "kanban-board" || target == "task-list-groups") && header.Get("X-OpenVibely-Live-Board") == "1"
}

func (h *Handler) DeleteTask(c echo.Context) error {
	taskID := c.Param("taskId")
	applog.Infof("[handler] DeleteTask task=%s", taskID)
	projectID, err := actDeleteTask(h, c.Request().Context(), TaskRef{TaskID: taskID})
	if err != nil {
		applog.Infof("[handler] DeleteTask error: %v", err)
		return err
	}
	applog.Infof("[handler] DeleteTask success id=%s", taskID)

	// If redirect=list (from task detail page), redirect to the safe return target.
	if isHTMX(c) && c.QueryParam("redirect") == "list" && c.Request().Header.Get("X-Task-Pane") != "1" && c.QueryParam("task_pane") != "1" {
		redirectURL := workspaceListReturnURL(c, "/tasks", "/tasks?project_id="+layout.WorkspaceProjectID(c.Request().Context(), projectID))
		if c.QueryParam("return_to") == "schedule" {
			redirectURL = "/schedule?project_id=" + projectID
		}
		c.Response().Header().Set("HX-Redirect", redirectURL)
		return c.NoContent(http.StatusOK)
	}

	// Keep the deletion trigger for other listeners, including project previews.
	if isHTMX(c) {
		trigger, err := json.Marshal(map[string]events.TaskEvent{"taskDeleted": {ActorUserID: models.ActorUserID(c.Request().Context()), Type: events.TaskDeleted, TaskID: taskID, ProjectID: projectID}})
		if err != nil {
			return err
		}
		c.Response().Header().Set("HX-Trigger", string(trigger))
		if c.Request().Header.Get("X-Task-Pane") == "1" || c.QueryParam("task_pane") == "1" {
			return c.NoContent(http.StatusOK)
		}
		if liveTaskListRequest(c) {
			return c.NoContent(http.StatusNoContent)
		}
		return h.renderTaskBoardRefresh(c, projectID, nil)
	}
	return c.Redirect(http.StatusSeeOther, "/tasks?project_id="+projectID)
}

func taskActivationError(c echo.Context, err error) error {
	if errors.Is(err, service.ErrTaskStillStopping) {
		setHTMXToast(c, err.Error(), "failed")
		c.Response().Header().Set("HX-Reswap", "none")
		return echo.NewHTTPError(http.StatusConflict, err.Error())
	}
	_, response := noModelsResponse(c, err)
	return response
}

func (h *Handler) RunTask(c echo.Context) error {
	taskID := c.Param("taskId")
	applog.Infof("[handler] RunTask task=%s", taskID)
	if _, err := actRunTask(h, c.Request().Context(), TaskRef{TaskID: taskID, ProjectID: h.mutationProjectID(c)}); err != nil {
		applog.Infof("[handler] RunTask error: %v", err)
		return taskActivationError(c, err)
	}
	applog.Infof("[handler] RunTask handled task=%s", taskID)

	// Return no content for HTMX requests — the dialog close handler on each page
	// will refresh relevant content (e.g., kanban board on tasks page)
	if isHTMX(c) {
		setHTMXToast(c, "Task queued to run now", "success")
		if isSchedulePageMutation(c) {
			task, err := h.loadTask(c.Request().Context(), taskID)
			if err != nil {
				return actionHTTPError(err)
			}
			return h.renderScheduleContentForProject(c, task.ProjectID)
		}
		return c.NoContent(http.StatusNoContent)
	}
	return c.Redirect(http.StatusSeeOther, "/tasks/"+taskID)
}

type taskCancellationResult struct {
	OK               bool                `json:"ok"`
	Accepted         bool                `json:"accepted"`
	TaskID           string              `json:"task_id"`
	Title            string              `json:"title"`
	PreviousStatus   models.TaskStatus   `json:"previous_status"`
	PreviousCategory models.TaskCategory `json:"previous_category"`
	FinalStatus      models.TaskStatus   `json:"final_status"`
	FinalCategory    models.TaskCategory `json:"final_category"`
	Message          string              `json:"message"`
}

func (h *Handler) cancelTaskWork(ctx context.Context, task *models.Task, cutoff int64, composerStop bool, operation string) (*taskCancellationResult, error) {
	if task == nil {
		return nil, fmt.Errorf("task not found")
	}
	result := &taskCancellationResult{
		OK:               true,
		TaskID:           task.ID,
		Title:            task.Title,
		PreviousStatus:   task.Status,
		PreviousCategory: task.Category,
		FinalStatus:      task.Status,
		FinalCategory:    task.Category,
	}
	if !models.TaskIsUserCancellable(task) {
		result.Accepted = false
		result.Message = fmt.Sprintf("Task is not currently cancellable (status=%s, category=%s).", task.Status, task.Category)
		return result, nil
	}
	if task.LegacySwarmParent() && h.swarmSvc != nil {
		var pendingSweep func() error
		if !composerStop && h.threadInputRepo != nil {
			pendingSweep = func() error { return h.threadInputRepo.CancelPendingForTask(ctx, task.ID) }
		}
		if err := h.swarmSvc.CancelSwarmObservedWithPending(ctx, task, pendingSweep); err != nil {
			applog.Infof("[handler] %s swarm cascade error: %v", operation, err)
			return nil, err
		}
	} else {
		var pendingSweep func() error
		if !composerStop && h.threadInputRepo != nil {
			pendingSweep = func() error { return h.threadInputRepo.CancelPendingForTask(ctx, task.ID) }
		}
		if err := h.taskSvc.CancelTaskObservedWithPending(ctx, task, cutoff, pendingSweep); err != nil {
			applog.Infof("[handler] %s error: %v", operation, err)
			return nil, err
		}
		if models.IsSwarmChildRole(task.SwarmRole) {
			h.notifySwarmChildTerminal(ctx, task.ID)
		}
	}
	h.cancelActiveExecutionsAndPublish(ctx, task.ID, operation, cutoff)
	updated, err := h.taskSvc.GetByID(ctx, task.ID)
	if err != nil {
		return nil, err
	}
	if updated != nil {
		result.FinalStatus = updated.Status
		result.FinalCategory = updated.Category
	}
	result.Accepted = true
	result.Message = "Cancellation requested."
	return result, nil
}

func (h *Handler) renderPulseCancelError(c echo.Context, status int, taskID, message string) error {
	if isHTMX(c) {
		setHTMXToastWithOptions(c, message, "failed", "", "", "", "pulse-stop-error:"+taskID, "")
		return c.NoContent(status)
	}
	return echo.NewHTTPError(status, message)
}

func (h *Handler) CancelTask(c echo.Context) error {
	taskID := c.Param("taskId")
	pulseRequest := c.QueryParam("pulse") == "1"
	pulseProjectID := strings.TrimSpace(c.QueryParam("project_id"))
	applog.Infof("[handler] CancelTask task=%s", taskID)

	if pulseRequest && pulseProjectID == "" {
		return h.renderPulseCancelError(c, http.StatusBadRequest, taskID, "Unable to stop this task without a project context.")
	}
	args := cancelTaskArgs{
		TaskRef:              TaskRef{TaskID: taskID},
		ComposerStop:         c.QueryParam("composer_stop") == "1",
		ExpectedGeneration:   c.QueryParam("expected_generation"),
		ExpectedStopRevision: c.QueryParam("expected_stop_revision"),
		ExpectedTurnID:       c.QueryParam("expected_turn_id"),
	}
	if pulseRequest {
		args.ProjectID = pulseProjectID
	}
	if _, err := actCancelTask(h, c.Request().Context(), args); err != nil {
		applog.Infof("[handler] CancelTask error task=%s: %v", taskID, err)
		if pulseRequest {
			var httpErr *echo.HTTPError
			status, message := http.StatusBadRequest, "Unable to stop this task. Try again."
			if errors.As(err, &httpErr) {
				switch httpErr.Code {
				case http.StatusNotFound:
					status, message = http.StatusNotFound, "This task is no longer available."
					if httpErr.Message == "This task is not available in the selected project." {
						message = "This task is not available in the selected project."
					}
				case http.StatusConflict:
					status, message = http.StatusConflict, "This task changed before Stop could be applied."
				case http.StatusInternalServerError:
					status = http.StatusInternalServerError
				}
			}
			if status == http.StatusBadRequest && errors.As(err, &httpErr) && httpErr.Code == http.StatusBadRequest {
				status, message = http.StatusConflict, "This task is no longer cancellable."
			}
			return h.renderPulseCancelError(c, status, taskID, message)
		}
		return err
	}
	applog.Infof("[handler] CancelTask cancelled task=%s", taskID)

	// Return the full Pulse fragment for its in-place Stop action. The established
	// board and task-thread response paths remain unchanged for other callers.
	if pulseRequest && isHTMX(c) {
		pulseProjectID = layout.WorkspaceProjectID(c.Request().Context(), pulseProjectID)
		upcoming, err := h.upcomingSvc.GenerateUpcoming(c.Request().Context(), pulseProjectID)
		if err != nil {
			applog.Infof("[handler] CancelTask Pulse refresh error project=%s: %v", pulseProjectID, err)
			return h.renderPulseCancelError(c, http.StatusInternalServerError, taskID, "Task stopped, but Pulse could not refresh. Try again.")
		}
		setHTMXToastWithOptions(c, "Task stopped.", "success", "", "", "", "pulse-stop-success:"+taskID, "")
		return render(c, http.StatusOK, pages.UpcomingContent(upcoming, pulseProjectID))
	}

	if isHTMX(c) {
		if args.ComposerStop {
			return render(c, http.StatusOK, components.ChatComposerActionButtonOOB(taskPaneDOMID(c, taskID, "task-thread-form-primary-action"), fmt.Sprintf("/tasks/%s/cancel?composer_stop=1", taskID), false, ""))
		}
		if liveTaskListRequest(c) {
			return c.NoContent(http.StatusNoContent)
		}
		task, err := h.loadTask(c.Request().Context(), taskID)
		if err != nil {
			return actionHTTPError(err)
		}
		return h.renderTaskBoardRefresh(c, task.ProjectID, nil)
	}
	return c.Redirect(http.StatusSeeOther, "/tasks/"+taskID)
}

func (h *Handler) activeLaneTaskMoves(ctx context.Context, taskIDs []string, encoded string) ([]persistence.ActiveLaneTaskMove, error) {
	moves := make([]persistence.ActiveLaneTaskMove, 0, len(taskIDs))
	if strings.TrimSpace(encoded) != "" {
		if err := json.Unmarshal([]byte(encoded), &moves); err != nil {
			return nil, echo.NewHTTPError(http.StatusBadRequest, "invalid Active lane task state")
		}
		if len(moves) != len(taskIDs) {
			return nil, echo.NewHTTPError(http.StatusBadRequest, "invalid Active lane task state")
		}
		for i, move := range moves {
			if move.ID != taskIDs[i] || move.ExpectedCategory == "" || move.ExpectedStatus == "" {
				return nil, echo.NewHTTPError(http.StatusBadRequest, "invalid Active lane task state")
			}
		}
		return moves, nil
	}
	// Non-browser callers may omit the optimistic snapshot. Preserve their API
	// behavior while browser drag/drop always supplies a stale-state fence.
	for _, taskID := range taskIDs {
		task, err := h.taskSvc.GetByID(ctx, taskID)
		if err != nil {
			return nil, err
		}
		if task == nil {
			return nil, echo.NewHTTPError(http.StatusNotFound, "task not found")
		}
		moves = append(moves, persistence.ActiveLaneTaskMove{ID: taskID, ExpectedCategory: task.Category, ExpectedStatus: task.Status})
	}
	return moves, nil
}

func (h *Handler) taskMoveResponse(c echo.Context, projectID string) error {
	if !isHTMX(c) {
		return c.NoContent(http.StatusOK)
	}
	if liveTaskListRequest(c) {
		return c.NoContent(http.StatusNoContent)
	}
	return h.renderTaskBoardRefresh(c, projectID, nil)
}

func (h *Handler) UpdateTaskCategory(c echo.Context) error {
	taskID := c.Param("taskId")
	category := models.TaskCategory(c.FormValue("category"))
	targetStatus := models.TaskStatus(strings.TrimSpace(c.FormValue("target_status")))
	if targetStatus != "" && (category != models.CategoryActive || (targetStatus != models.StatusPending && targetStatus != models.StatusRunning)) {
		return echo.NewHTTPError(http.StatusBadRequest, "invalid Active target status")
	}
	applog.Infof("[handler] UpdateTaskCategory task=%s newCategory=%s target_status=%s", taskID, category, targetStatus)
	projectID, err := actUpdateTaskCategory(h, c.Request().Context(), taskCategoryArgs{
		TaskRef: TaskRef{TaskID: taskID}, Category: category, TargetStatus: targetStatus, ExpectedStates: c.FormValue("expected_states"),
	})
	if err != nil {
		applog.Infof("[handler] UpdateTaskCategory error: %v", err)
		return taskActivationError(c, err)
	}
	applog.Infof("[handler] UpdateTaskCategory success task=%s -> %s", taskID, category)
	return h.taskMoveResponse(c, projectID)
}

func (h *Handler) MoveCompletedActiveToCompleted(c echo.Context) error {
	return h.boardAction(c, actMoveCompleted, strings.TrimSpace(c.QueryParam("project_id")))
}

func (h *Handler) UpdateTaskStatus(c echo.Context) error {
	taskID := c.Param("taskId")
	status := models.TaskStatus(c.FormValue("status"))
	applog.Infof("[handler] UpdateTaskStatus task=%s newStatus=%s", taskID, status)
	projectID, err := actUpdateTaskStatus(h, c.Request().Context(), taskStatusArgs{TaskRef: TaskRef{TaskID: taskID}, Status: status})
	if err != nil {
		applog.Infof("[handler] UpdateTaskStatus error: %v", err)
		return taskActivationError(c, err)
	}
	applog.Infof("[handler] UpdateTaskStatus success task=%s -> %s", taskID, status)
	return h.taskMoveResponse(c, projectID)
}

func (h *Handler) BatchUpdateTaskCategory(c echo.Context) error {
	args := batchCategoryArgs{
		ProjectID:      c.FormValue("project_id"),
		Category:       models.TaskCategory(c.FormValue("category")),
		TargetStatus:   models.TaskStatus(strings.TrimSpace(c.FormValue("target_status"))),
		ExpectedStates: c.FormValue("expected_states"),
	}
	for _, rawID := range strings.Split(c.FormValue("task_ids"), ",") {
		if id := strings.TrimSpace(rawID); id != "" {
			args.TaskIDs = append(args.TaskIDs, id)
		}
	}
	applog.Infof("[handler] BatchUpdateTaskCategory project=%s category=%s target_status=%s tasks=%d", args.ProjectID, args.Category, args.TargetStatus, len(args.TaskIDs))
	if _, err := actBatchCategory(h, c.Request().Context(), args); err != nil {
		return taskActivationError(c, err)
	}
	return h.taskMoveResponse(c, args.ProjectID)
}

func (h *Handler) DeleteAllCompletedTasks(c echo.Context) error {
	return h.boardAction(c, actDeleteCompleted, c.QueryParam("project_id"))
}

func (h *Handler) DeleteAllBacklogTasks(c echo.Context) error {
	return h.boardAction(c, actDeleteBacklog, c.QueryParam("project_id"))
}

func (h *Handler) ReorderTask(c echo.Context) error {
	taskID := c.Param("taskId")
	beforeID, afterID := c.FormValue("before_task_id"), c.FormValue("after_task_id")
	if beforeID != "" && afterID != "" {
		return echo.NewHTTPError(http.StatusBadRequest, "choose one reorder target")
	}
	projectID, err := actReorderTask(h, c.Request().Context(), reorderTaskArgs{
		TaskRef:  TaskRef{TaskID: taskID},
		Scope:    layout.WorkspaceProjectID(c.Request().Context(), h.mutationProjectID(c)),
		BeforeID: beforeID, AfterID: afterID, Position: c.FormValue("position"),
	})
	if err != nil {
		return err
	}
	return h.taskMoveResponse(c, projectID)
}

func (h *Handler) ExecuteBacklogTasks(c echo.Context) error {
	projectID := c.QueryParam("project_id")
	priority := 0
	if priorityStr := c.QueryParam("priority"); priorityStr != "" {
		var err error
		priority, err = strconv.Atoi(priorityStr)
		if err != nil || priority < 0 || priority > 4 {
			return echo.NewHTTPError(http.StatusBadRequest, "invalid priority")
		}
	}
	if _, err := actExecuteBacklog(h, c.Request().Context(), executeBacklogArgs{ProjectID: projectID, Priority: priority}); err != nil {
		return err
	}
	return h.boardRefresh(c, projectID)
}

// TaskReference is the compact machine-facing task projection used by terminal
// selectors and non-canonical task reference resolution. It intentionally omits
// task execution, worktree, swarm configuration, and other detail-only fields.
type TaskReference struct {
	ID           string   `json:"id"`
	ProjectID    string   `json:"project_id"`
	Title        string   `json:"title"`
	Prompt       string   `json:"prompt"`
	Category     string   `json:"category"`
	Status       string   `json:"status"`
	DisplayOrder int      `json:"display_order"`
	Badges       []string `json:"badges,omitempty"`
}

// TaskReferenceCatalogResponse is the complete compact task catalog for one
// project. The envelope leaves room for response metadata without changing the
// task projection consumed by terminal clients.
type TaskReferenceCatalogResponse struct {
	Tasks []TaskReference `json:"tasks"`
}

// GetTaskReferenceCatalog returns all top-level board tasks for one project as a
// compact JSON projection. It mirrors the task set exposed by the rendered board
// while avoiding the board's controls, scripts, and unrelated page data.
// @Summary Get project task reference catalog
// @Description Returns the complete compact task projection used to resolve terminal task references. Chat, non-visible scheduled, and nested swarm-child tasks are omitted because they are not top-level Kanban cards.
// @Tags tasks
// @Produce json
// @Param project_id query string true "Project ID"
// @Success 200 {object} TaskReferenceCatalogResponse "Complete project task reference catalog"
// @Failure 400 {object} ErrorResponse "Project ID is required"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /api/tasks/reference-catalog [get]
func (h *Handler) GetTaskReferenceCatalog(c echo.Context) error {
	projectID := strings.TrimSpace(c.QueryParam("project_id"))
	if projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "project_id required")
	}

	ctx := c.Request().Context()
	if h.taskSvc == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "task service is unavailable")
	}
	tasks, err := h.taskSvc.ListTaskReferences(ctx, projectID)
	if err != nil {
		applog.Infof("[handler] GetTaskReferenceCatalog project=%s error listing tasks: %v", projectID, err)
		return err
	}

	var llmModels []models.LLMConfig
	if h.llmConfigRepo != nil {
		llmModels, err = h.llmConfigRepo.ListBadgeOptions(ctx)
		if err != nil {
			applog.Infof("[handler] GetTaskReferenceCatalog project=%s error listing model badges: %v", projectID, err)
			llmModels = nil
		}
	}
	agentDefs := h.listTaskFormAgentDefinitions(ctx, projectID, nil)
	visibleTasks := make([]persistence.TaskReference, 0, len(tasks))
	for _, task := range tasks {
		if taskReferenceVisible(task) {
			visibleTasks = append(visibleTasks, task)
		}
	}
	sort.SliceStable(visibleTasks, func(i, j int) bool {
		left, right := visibleTasks[i], visibleTasks[j]
		leftOrder, rightOrder := taskReferenceBoardOrder(left), taskReferenceBoardOrder(right)
		if leftOrder != rightOrder {
			return leftOrder < rightOrder
		}
		if left.DisplayOrder != right.DisplayOrder {
			return left.DisplayOrder < right.DisplayOrder
		}
		// Prefer cards already stored in this board column over cards projected
		// into it (blocked swarm parents and active scheduled tasks). Their
		// per-category display orders can legitimately collide.
		leftProjected := taskReferenceProjectedToAnotherBoardColumn(left)
		rightProjected := taskReferenceProjectedToAnotherBoardColumn(right)
		if leftProjected != rightProjected {
			return !leftProjected
		}
		return left.ID < right.ID
	})
	refs := make([]TaskReference, 0, len(visibleTasks))
	for _, task := range visibleTasks {
		refs = append(refs, TaskReference{
			ID:           task.ID,
			ProjectID:    task.ProjectID,
			Title:        task.Title,
			Prompt:       task.Prompt,
			Category:     string(task.Category),
			Status:       string(task.Status),
			DisplayOrder: task.DisplayOrder,
			Badges:       taskReferenceBadges(task, llmModels, agentDefs),
		})
	}
	return c.JSON(http.StatusOK, TaskReferenceCatalogResponse{Tasks: refs})
}

func taskReferenceProjectedToAnotherBoardColumn(task persistence.TaskReference) bool {
	switch taskReferenceBoardOrder(task) {
	case 0:
		return task.Category != models.CategoryBacklog
	case 1:
		return task.Category != models.CategoryActive
	case 2:
		return task.Category != models.CategoryCompleted
	default:
		return false
	}
}

func taskReferenceBoardOrder(task persistence.TaskReference) int {
	category := task.Category
	if task.SwarmRole == models.SwarmRoleParent &&
		category == models.CategoryActive && task.Status == models.StatusBlocked &&
		!task.HasRunnableSwarmChild {
		category = models.CategoryBacklog
	}
	if category == models.CategoryScheduled &&
		(task.Status == models.StatusRunning ||
			(task.AutomationCapacityQueued && (task.Status == models.StatusPending || task.Status == models.StatusQueued))) {
		category = models.CategoryActive
	}
	switch category {
	case models.CategoryBacklog:
		return 0
	case models.CategoryActive:
		return 1
	case models.CategoryCompleted:
		return 2
	default:
		return 3
	}
}

func taskReferenceVisible(task persistence.TaskReference) bool {
	if task.Category == models.CategoryChat || models.IsSwarmChildRole(task.SwarmRole) {
		return false
	}
	switch task.Category {
	case models.CategoryActive, models.CategoryBacklog, models.CategoryCompleted:
		return true
	case models.CategoryScheduled:
		return task.Status == models.StatusRunning ||
			(task.AutomationCapacityQueued && (task.Status == models.StatusPending || task.Status == models.StatusQueued))
	default:
		return false
	}
}

func taskReferenceBadges(task persistence.TaskReference, llmModels []models.LLMConfig, agentDefs []persistence.AgentTaskUIOption) []string {
	badges := make([]string, 0, 8)
	if task.ParentTaskID != nil {
		badges = append(badges, "Chained")
	}
	if task.ChainEnabled {
		badges = append(badges, "Chain")
	}
	if task.HasGoal {
		badges = append(badges, "Goal")
	}
	if task.SwarmRole == models.SwarmRoleParent {
		badges = append(badges, "Swarm")
	}
	if len(llmModels) > 0 {
		badges = append(badges, taskReferenceModelName(task, llmModels))
	}
	if task.AgentDefinitionID != nil {
		for _, agent := range agentDefs {
			if agent.ID == *task.AgentDefinitionID {
				badges = append(badges, agent.Name)
				break
			}
		}
	}
	if label := components.TagLabel(task.Tag); label != "" {
		badges = append(badges, label)
	}
	if label := components.PriorityLabel(task.Priority); label != "" {
		badges = append(badges, label)
	}
	if len(badges) == 0 {
		return nil
	}
	return badges
}

func taskReferenceModelName(task persistence.TaskReference, llmModels []models.LLMConfig) string {
	if task.AgentID != nil {
		for _, model := range llmModels {
			if model.ID == *task.AgentID {
				return model.Name
			}
		}
	} else {
		for _, model := range llmModels {
			if model.IsDefault {
				return model.Name
			}
		}
	}
	return "No Model"
}

// TaskStatusCountsResponse is the compact machine-facing task projection used
// by terminal status. Full task board responses remain HTML and unchanged.
type TaskStatusCountsResponse struct {
	ActiveTasks int `json:"active_tasks"`
	QueuedTasks int `json:"queued_tasks"`
	FailedTasks int `json:"failed_tasks"`
}

// GetTaskStatusCounts returns active-category, queued-status, and failed-status counts for one project.
// @Summary Get project task status counts
// @Description Returns only the active-category, queued-status, and failed-status predicates needed by terminal status.
// @Tags tasks
// @Produce json
// @Param project_id query string true "Project ID"
// @Success 200 {object} TaskStatusCountsResponse "Project task status counts"
// @Failure 400 {object} ErrorResponse "Project ID is required"
// @Failure 500 {object} ErrorResponse "Internal server error"
// @Router /api/tasks/status-counts [get]
func (h *Handler) GetTaskStatusCounts(c echo.Context) error {
	projectID := strings.TrimSpace(c.QueryParam("project_id"))
	if projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "project_id required")
	}
	counts, err := h.taskRepo.CountProjectStatus(c.Request().Context(), projectID)
	if err != nil {
		applog.Infof("[handler] GetTaskStatusCounts project=%s error: %v", projectID, err)
		return err
	}
	return c.JSON(http.StatusOK, TaskStatusCountsResponse{
		ActiveTasks: counts.ActiveTasks,
		QueuedTasks: counts.QueuedTasks,
		FailedTasks: counts.FailedTasks,
	})
}

func (h *Handler) CountBacklogByPriority(c echo.Context) error {
	projectID := c.QueryParam("project_id")
	applog.Infof("[handler] CountBacklogByPriority project=%s", projectID)

	counts, err := h.taskSvc.CountBacklogByPriority(c.Request().Context(), projectID)
	if err != nil {
		applog.Infof("[handler] CountBacklogByPriority error: %v", err)
		return err
	}

	return c.JSON(http.StatusOK, counts)
}

func (h *Handler) SetBacklogSort(c echo.Context) error {
	projectID := c.QueryParam("project_id")
	sortBy := c.QueryParam("sort")
	applog.Infof("[handler] SetBacklogSort project=%s sort=%s", projectID, sortBy)

	if !isValidBacklogSort(sortBy) {
		applog.Infof("[handler] SetBacklogSort invalid sort: %s", sortBy)
		return echo.NewHTTPError(http.StatusBadRequest, "invalid sort parameter")
	}

	setTaskSortCookie(c, backlogSortCookieName, sortBy)
	applog.Infof("[handler] SetBacklogSort cookie set: %s", sortBy)

	if liveTaskListRequest(c) {
		return c.NoContent(http.StatusNoContent)
	}
	if isHTMX(c) {
		return h.renderTaskBoardRefresh(c, projectID, func(sortPrefs *taskSortPreferences) {
			sortPrefs.Backlog = sortBy
		})
	}

	return c.Redirect(http.StatusSeeOther, "/tasks?project_id="+projectID)
}

func (h *Handler) SetCompletedSort(c echo.Context) error {
	projectID := c.QueryParam("project_id")
	sortBy := c.QueryParam("sort")
	applog.Infof("[handler] SetCompletedSort project=%s sort=%s", projectID, sortBy)

	if !isValidCompletedSort(sortBy) {
		applog.Infof("[handler] SetCompletedSort invalid sort: %s", sortBy)
		return echo.NewHTTPError(http.StatusBadRequest, "invalid sort parameter")
	}

	setTaskSortCookie(c, completedSortCookieName, sortBy)
	applog.Infof("[handler] SetCompletedSort cookie set: %s", sortBy)

	if liveTaskListRequest(c) {
		return c.NoContent(http.StatusNoContent)
	}
	if isHTMX(c) {
		return h.renderTaskBoardRefresh(c, projectID, func(sortPrefs *taskSortPreferences) {
			sortPrefs.Completed = sortBy
		})
	}

	return c.Redirect(http.StatusSeeOther, "/tasks?project_id="+projectID)
}

// Keep disabled configurations so the panel can resume them; removal is explicit.
func setTaskPanelChainConfig(task *models.Task, config *models.ChainConfiguration) error {
	if config == nil {
		return task.SetChainConfig(nil)
	}
	data, err := json.Marshal(config)
	if err != nil {
		return err
	}
	task.ChainConfig = string(data)
	return nil
}

// chainForm is the task panel's chain controls. Absent title/prefix fields
// are nil so applying the form preserves values other clients set.
type chainForm struct {
	Remove            bool
	Enabled           bool
	Trigger           string
	ChildAgentID      string
	ChildModel        string
	ChildCategory     string
	ChildTitle        *string
	ChildPromptPrefix *string
}

func parseChainForm(c echo.Context) (chainForm, error) {
	f := chainForm{
		Remove:        c.FormValue("chain_remove") == "true",
		Enabled:       c.FormValue("chain_enabled") == "true",
		Trigger:       c.FormValue("chain_trigger"),
		ChildAgentID:  c.FormValue("chain_child_agent_id"),
		ChildModel:    c.FormValue("chain_child_model"),
		ChildCategory: c.FormValue("chain_child_category"),
	}
	params, err := c.FormParams()
	if err != nil {
		return f, err
	}
	if _, ok := params["chain_child_title"]; ok {
		v := c.FormValue("chain_child_title")
		f.ChildTitle = &v
	}
	if _, ok := params["chain_child_prompt_prefix"]; ok {
		v := c.FormValue("chain_child_prompt_prefix")
		f.ChildPromptPrefix = &v
	}
	return f, nil
}

// config preserves server-owned handoff fields while editing the panel's controls.
func (f chainForm) config(task *models.Task) (*models.ChainConfiguration, error) {
	if f.Remove {
		return nil, nil
	}
	config, err := task.ParseChainConfig()
	if err != nil {
		return nil, statusErr(http.StatusBadRequest, "invalid chain configuration")
	}
	config.Enabled = f.Enabled
	config.Trigger = f.Trigger
	if config.Trigger == "" {
		config.Trigger = "on_completion"
	}
	config.ChildAgentID = f.ChildAgentID
	config.ChildModel = f.ChildModel
	config.ChildCategory = f.ChildCategory
	if config.Trigger != "on_completion" && config.Trigger != "on_planning_complete" {
		return nil, statusErr(http.StatusBadRequest, "invalid chain trigger")
	}
	if config.ChildCategory != "" && config.ChildCategory != "active" && config.ChildCategory != "backlog" {
		return nil, statusErr(http.StatusBadRequest, "invalid child category")
	}
	if f.ChildTitle != nil {
		config.ChildTitle = *f.ChildTitle
	}
	if f.ChildPromptPrefix != nil {
		config.ChildPromptPrefix = *f.ChildPromptPrefix
	}
	return config, nil
}

func (h *Handler) publishTaskChainChanged(ctx context.Context, task *models.Task) {
	if h.broadcaster != nil {
		h.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskChainChanged, ProjectID: task.ProjectID, TaskID: task.ID})
	}
}

func (h *Handler) UpdateTaskChainConfig(c echo.Context) error {
	taskID := c.Param("taskId")
	applog.Infof("[handler] UpdateTaskChainConfig id=%s", taskID)
	form, err := parseChainForm(c)
	if err != nil {
		return err
	}
	task, err := actTaskChain(h, c.Request().Context(), taskChainArgs{TaskRef: TaskRef{TaskID: taskID}, Form: form})
	if err != nil {
		return err
	}
	if c.QueryParam("from") == "task-panel" {
		agents, err := h.llmConfigRepo.ListBadgeOptions(c.Request().Context())
		if err != nil {
			return err
		}
		return pages.TaskChainPanel(task, agents).Render(taskPaneContext(c), c.Response().Writer)
	}
	if isHTMX(c) {
		return h.renderTaskDetailContent(c, taskID, "chaining")
	}
	return c.NoContent(http.StatusOK)
}

type taskChainArgs struct {
	TaskRef
	Form chainForm
}

func (a taskChainArgs) ref() TaskRef { return a.TaskRef }

var actTaskChain = defineAction("task.chain", ownTaskRef[taskChainArgs], func(h *Handler, ctx context.Context, a taskChainArgs) (*models.Task, error) {
	taskID := a.TaskID
	task, err := h.loadTask(ctx, taskID)
	if err != nil {
		return nil, err
	}
	config, err := a.Form.config(task)
	if err != nil {
		return nil, err
	}
	enabled := config != nil && config.Enabled
	if err := setTaskPanelChainConfig(task, config); err != nil {
		applog.Infof("[handler] UpdateTaskChainConfig error serializing config: %v", err)
		return nil, statusErr(http.StatusBadRequest, "invalid chain configuration")
	}
	if err := h.taskSvc.UpdateChainConfig(ctx, taskID, task.ChainConfig); err != nil {
		applog.Infof("[handler] UpdateTaskChainConfig error updating task: %v", err)
		return nil, err
	}

	h.publishTaskChainChanged(ctx, task)

	// Keep a blocked child visible on the board while the chain is enabled.
	if enabled {
		existing, _ := h.taskRepo.FindBlockedChildByParent(ctx, taskID)
		if existing == nil {
			chainChild, findChildErr := h.taskRepo.FindChainChildByParent(ctx, taskID)
			if findChildErr != nil {
				applog.Infof("[handler] UpdateTaskChainConfig error checking existing chain child for parent=%s: %v", taskID, findChildErr)
			} else if chainChild != nil {
				applog.Infof("[handler] UpdateTaskChainConfig chain child already left blocked status id=%s status=%s for parent=%s", chainChild.ID, chainChild.Status, taskID)
			} else {
				blockedChild := llmworkflow.BuildBlockedChild(*task, config)
				if createErr := h.taskSvc.Create(ctx, blockedChild); createErr != nil {
					applog.Infof("[handler] UpdateTaskChainConfig error creating blocked child: %v", createErr)
				}
			}
		} else if !existing.Hidden() {
			llmworkflow.ApplyBlockedChildMaterialization(*task, config, existing)
			if updateErr := h.taskSvc.Update(ctx, existing); updateErr != nil {
				applog.Infof("[handler] UpdateTaskChainConfig error refreshing blocked child id=%s for parent=%s: %v", existing.ID, taskID, updateErr)
			}
		}
	} else if delErr := h.taskRepo.DeleteBlockedChildrenByParent(ctx, taskID); delErr != nil {
		applog.Infof("[handler] UpdateTaskChainConfig error deleting blocked children: %v", delErr)
	}
	return task, nil
})

func (h *Handler) TaskThreadComposerAction(c echo.Context) error {
	taskID := c.Param("taskId")
	task, err := h.taskSvc.GetByID(c.Request().Context(), taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return echo.NewHTTPError(http.StatusNotFound, "task not found")
	}
	component, err := h.taskThreadComposerActionComponent(taskPaneContext(c), task)
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, component)
}

func (h *Handler) taskThreadComposerActionComponent(ctx context.Context, task *models.Task) (templ.Component, error) {
	taskID := task.ID
	executions, err := h.execRepo.ListByTaskChronological(persistence.WithExecutionMetadata(ctx), taskID)
	if err != nil {
		return nil, err
	}
	activeTurnID := ""
	queuedTurnID := ""
	for _, exec := range executions {
		if exec.Status == models.ExecRunning {
			activeTurnID = exec.ID
		}
		if exec.Status == models.ExecQueued {
			queuedTurnID = exec.ID
		}
	}
	if activeTurnID == "" {
		activeTurnID = queuedTurnID
	}
	return components.ChatComposerActionButtonOOB(components.TaskPaneDOMID(ctx, taskID, "task-thread-form-primary-action"), components.SwarmParentStopEndpoint(task, fmt.Sprintf("/tasks/%s/cancel?composer_stop=1", taskID)), components.TaskThreadHasActiveComposerStopState(task, executions), activeTurnID), nil
}

// TaskThreadSelectModel persists a task-thread composer model selection
// immediately, independent of sending a message. Without this, changing the
// model dropdown only mutates client-side DOM/hidden-input state; since task
// threads intentionally do not use the Chat page's localStorage persistence
// (which is keyed by ProjectID), navigating away and back would otherwise
// re-render the composer from the task's unchanged Task.AgentID and silently
// revert the visible selection. Regular tasks persist Default and Auto separately.
func (h *Handler) TaskThreadSelectModel(c echo.Context) error {
	_, err := actThreadModel(h, h.actionCtx(c), threadModelArgs{TaskRef: TaskRef{TaskID: c.Param("taskId")}, AgentID: c.FormValue("agent_id"), Effort: parseEffortForm(c)})
	if err != nil {
		return err
	}
	return c.NoContent(http.StatusNoContent)
}

type threadModelArgs struct {
	TaskRef
	AgentID string
	Effort  effortForm
}

func (a threadModelArgs) ref() TaskRef { return a.TaskRef }

var actThreadModel = defineAction("thread.model", ownTaskRef[threadModelArgs], func(h *Handler, ctx context.Context, a threadModelArgs) (struct{}, error) {
	task, err := h.loadTask(ctx, a.TaskID)
	if err != nil {
		return struct{}{}, err
	}
	return struct{}{}, h.persistThreadModel(ctx, task, a.AgentID, a.Effort)
})

// Persist the parent selection for future swarm children as well as ordinary runs.
func (h *Handler) persistThreadModel(ctx context.Context, task *models.Task, agentID string, effort effortForm) error {

	if h.taskRepo != nil && ((agentID == "auto" && task.UsesStandardTaskModel()) ||
		((agentID == "auto" || agentID == "") && task.SwarmRole == models.SwarmRoleParent)) {
		return h.taskRepo.UpdateAgentID(ctx, task.ID, "")
	}

	if agentID != "" && agentID != "auto" && h.taskRepo != nil {
		agent, selErr := h.selectTaskAgent(ctx, task.ProjectID, agentID, "", false)
		if selErr != nil || agent == nil {
			return echo.NewHTTPError(http.StatusBadRequest, "invalid model selection")
		}
		if err := h.applyEffort(ctx, task.ID, agent, effort); err != nil {
			return err
		}
		choice := agent.ID
		if task.ModelChoice() != choice {
			if updErr := h.taskRepo.UpdateAgentID(ctx, task.ID, choice); updErr != nil {
				applog.Infof("[handler] TaskThreadSelectModel error persisting selected model task=%s agent=%s: %v", task.ID, agent.ID, updErr)
				return echo.NewHTTPError(http.StatusInternalServerError, "failed to persist model selection")
			}
		}
	}

	return nil
}

const (
	newTaskThreadSelectedAgentContextKey = "newTaskThreadSelectedAgent"
	// newTaskThreadForceReselectionContextKey lets paired handler benchmarks model
	// the pre-handoff behavior without changing the production request path.
	newTaskThreadForceReselectionContextKey = "newTaskThreadForceReselection"
)

func (h *Handler) processTaskThreadAttachments(ctx context.Context, sessionID, executionID string) (string, []models.Attachment, []models.ChatAttachment, error) {
	if h.processTaskThreadAttachmentsOverride != nil {
		return h.processTaskThreadAttachmentsOverride(ctx, sessionID, executionID)
	}
	return h.processAttachmentsWithReturn(ctx, sessionID, executionID)
}

func acknowledgeStartedMessage(c echo.Context) error {
	c.Response().Header().Set("X-OpenVibely-Accepted", "1")
	return c.NoContent(http.StatusNoContent)
}

// Legacy HTTP clients can still request a rendered row. Socket clients
// resynchronize the queue if the owner did not publish an event.
func acknowledgeLiveQueue(c echo.Context, taskID string, published bool) bool {
	if !published && c.Get("liveUI") == true {
		// Legacy owners may accept the input without publishing a queue event.
		c.Response().Header().Set("X-OpenVibely-Queue-Resync", "1")
	} else if !published || taskID == "" || c.Request().Header.Get("X-OpenVibely-Live-Queue") != taskID {
		return false
	}
	c.Response().Header().Set("X-OpenVibely-Queued", "1")
	return true
}

// TaskThreadSend handles sending a follow-up message in the task thread.
// Uses shared agent selection and streaming response processing from chat_processing.go.
func (h *Handler) TaskThreadSend(c echo.Context) error {
	taskID := c.Param("taskId")
	ctx := h.actionCtx(c)
	if c.Get("newTaskThread") != true && c.FormValue("server_id") != "" {
		server, _ := remoteid.ServerOf(taskID)
		if server == "" {
			server = "local"
		}
		if c.FormValue("server_id") != server {
			return h.sendTaskOnServer(c)
		}
	}
	if c.Get("newTaskThread") == true && c.Get(newTaskThreadForceReselectionContextKey) != true {
		if agent, ok := c.Get(newTaskThreadSelectedAgentContextKey).(*models.LLMConfig); ok {
			ctx = context.WithValue(ctx, selectedThreadAgentKey{}, agent)
		}
	}
	out, err := actThreadSend(h, ctx, threadSendArgs{
		ScheduleTimezone: c.FormValue("schedule_timezone"),
		TaskRef:          TaskRef{TaskID: taskID}, Message: c.FormValue("message"), AgentID: c.FormValue("agent_id"),
		Checklist: checklistSelection(c), SessionID: c.FormValue("attachment_session_id"), Effort: parseEffortForm(c),
		ManagedModelSelection: c.FormValue("model_selection_managed") == "1", Previous: previousTaskModel(c),
		PreserveDefault: c.FormValue("preserve_default") == "1",
	})
	if err != nil {
		if _, remoteTask := remoteid.ServerOf(taskID); !remoteTask && isActionNotFound(err) {
			if cleanupErr := h.cleanupUnpublishedPendingAttachmentSession(ctx, c.FormValue("attachment_session_id")); cleanupErr != nil {
				applog.Infof("[handler] TaskThreadSend stale task upload cleanup: %v", cleanupErr)
			}
		}
		var status *echo.HTTPError
		if errors.As(err, &status) && status.Code == http.StatusServiceUnavailable {
			message := fmt.Sprint(status.Message)
			if message != update.ErrLocalServicesDisabled.Error() {
				c.Response().Header().Set("Retry-After", "30")
			}
			c.Response().Header().Set("HX-Reswap", "none")
			if message == update.ErrLocalServicesDisabled.Error() {
				setHTMXToastWithOptions(c, message, "failed", "/servers", "Servers settings", "", "", "/servers")
			} else {
				setHTMXToast(c, message, "failed")
			}
		}
		return err
	}
	if out.ModelSaveFailed {
		c.Response().Header().Set("X-Task-Model-Save-Failed", "1")
	}
	// A run can finish while a queue command is in flight. Its replacement
	// already publishes execution_started, so only acknowledge acceptance.
	if out.Queued == nil && c.Get("liveUI") == true {
		return acknowledgeStartedMessage(c)
	}
	if out.Swarm {
		return render(c, http.StatusOK, templ.Join(components.TaskThreadQueuedFollowupResponse(out.Message, nil, out.Task.ProjectID, out.AuthorName), components.ChatComposerActionButtonOOB(taskPaneDOMID(c, taskID, "task-thread-form-primary-action"), fmt.Sprintf("/tasks/%s/cancel?composer_stop=1", taskID), false, "")))
	}
	if q := out.Queued; q != nil {
		if acknowledgeLiveQueue(c, taskID, out.QueuePublished) {
			return c.NoContent(http.StatusNoContent)
		}
		return render(c, http.StatusOK, components.ChatQueuedInputRowOOBForTask(q.ID, out.Message, components.TaskQueuedSteerEndpoint(*q), q.AttachmentSessionID != "", taskID, q.RunExecutionID, q.AuthorName))
	}
	if c.Get("newTaskThread") == true {
		c.Response().Header().Set("X-Created-Task-ID", taskID)
		c.Response().Header().Set("HX-Retarget", "#main-content")
		c.Response().Header().Set("HX-Reswap", "innerHTML")
		c.Response().Header().Set("HX-Push-Url", "/tasks/"+taskID+"?project_id="+url.QueryEscape(layout.WorkspaceProjectID(ctx, out.Task.ProjectID)))
		return h.GetTaskThread(c)
	}
	return render(c, http.StatusOK, templ.Join(components.TaskThreadFollowupResponse(out.Message, out.Execution.ID, out.Attachments, out.Task.ProjectID, *out.Execution), components.ChatComposerActionButtonOOB(taskPaneDOMID(c, taskID, "task-thread-form-primary-action"), fmt.Sprintf("/tasks/%s/cancel?composer_stop=1", taskID), true, out.Execution.ID)))
}

type selectedThreadAgentKey struct{}

func (h *Handler) selectThreadActionAgent(ctx context.Context, projectID, agentID, message string, images bool) (*models.LLMConfig, error) {
	if agent, ok := ctx.Value(selectedThreadAgentKey{}).(*models.LLMConfig); ok {
		return agent, nil
	}
	return h.selectTaskAgent(ctx, projectID, agentID, message, images)
}

type threadSendArgs struct {
	ScheduleTimezone string
	TaskRef
	Checklist             checklistSendFiles `remote:"raw"`
	Message               string             `remote:"raw"`
	AgentID               string
	SessionID             string
	Effort                effortForm
	ManagedModelSelection bool
	PreserveDefault       bool
	Previous              *models.TaskModelSnapshot
}

func (a threadSendArgs) ref() TaskRef { return a.TaskRef }

type threadSendResult struct {
	QueuePublished  bool
	ModelSaveFailed bool `json:",omitempty"`
	Task            *models.Task
	Execution       *models.Execution
	Queued          *models.ThreadInput
	Message         string `remote:"raw"`
	Attachments     []models.ChatAttachment
	Swarm           bool
	AuthorName      string `remote:"raw"`
}

var actThreadSend = defineAction("thread.send", ownTaskRef[threadSendArgs], func(h *Handler, ctx context.Context, a threadSendArgs) (out threadSendResult, sendErr error) {
	taskID := a.TaskID
	message := strings.TrimSpace(a.Message)
	agentID := a.AgentID
	sessionID := a.SessionID
	if sessionID != "" && !isValidPendingAttachmentSessionID(sessionID) {
		return threadSendResult{}, echo.NewHTTPError(http.StatusBadRequest, "invalid attachment session ID")
	}
	// The picker persists the current task selection separately. A delayed send
	// can carry an older model for this message without changing that selection.
	managedModelSelection := a.ManagedModelSelection

	if message == "" {
		return threadSendResult{}, echo.NewHTTPError(http.StatusBadRequest, "message is required")
	}

	applog.Infof("[handler] TaskThreadSend task=%s message=%q agent_id=%s", taskID, message, agentID)

	task, err := h.taskSvc.GetByID(ctx, taskID)
	if err != nil {
		return threadSendResult{}, err
	}
	// Page turns require their owning surface's authorization and context.
	// Never admit them through the ordinary coding-task follow-up path.
	pageOwned, err := h.taskRepo.IsPageConversation(ctx, taskID)
	if err != nil {
		return threadSendResult{}, err
	}
	if task == nil || pageOwned {
		if cleanupErr := h.cleanupUnpublishedPendingAttachmentSession(ctx, sessionID); cleanupErr != nil {
			applog.Infof("[handler] TaskThreadSend error cleaning unpublished attachment session %s for missing task: %v", sessionID, cleanupErr)
		}
		return threadSendResult{}, echo.NewHTTPError(http.StatusNotFound, "task not found")
	}
	message, mentionErr := h.canonicalTaskMentions(ctx, task.ProjectID, message)
	if mentionErr != nil {
		return threadSendResult{}, mentionErr
	}
	// Refuse before model selection, task mutation, attachments, or queue admission.
	if h.localServicesAllowed != nil && !h.localServicesAllowed() {
		return threadSendResult{}, echo.NewHTTPError(http.StatusServiceUnavailable, update.ErrLocalServicesDisabled.Error())
	}
	// Reserve admission before creating an execution. An accepted send may finish
	// if local services are switched off while this request is in flight.
	var updateWorkDone func()
	if h.updateWorkTracker != nil {
		updateWorkDone, err = h.updateWorkTracker.Start(update.WorkTask)
		if err != nil {
			return threadSendResult{}, echo.NewHTTPError(http.StatusServiceUnavailable, err.Error())
		}
		defer func() {
			if updateWorkDone != nil {
				updateWorkDone()
			}
		}()
		ctx = h.updateWorkTracker.AdmittedContext(ctx)
	}
	// A failed handoff returns this session to the composer for retry. When
	// checklist files are combined, only the temporary combined copy is disposable.
	movedDraft := isMoveDraft(sessionID)
	if a.Checklist.Group != "" {
		draft := sessionID
		sessionID, err = h.checklistMessageSession(ctx, task, a.Checklist.Item, a.Checklist.Group, draft)
		if err != nil {
			return threadSendResult{}, err
		}
		defer func() { h.finishChecklistSession(ctx, sessionID, draft, sendErr == nil) }()
	}
	if h.swarmSvc != nil && task.LegacySwarmParent() {
		var modelSelection []service.SwarmFollowupModelSelection
		if agentID == "auto" || agentID == "" {
			model, err := h.selectTaskAgent(ctx, task.ProjectID, agentID, message, hasPendingImages(sessionID))
			if err != nil || model == nil {
				return threadSendResult{}, echo.NewHTTPError(http.StatusBadRequest, "no model available for automatic selection")
			}
			modelSelection = []service.SwarmFollowupModelSelection{{ModelID: model.ID}}
		} else if managedModelSelection {
			model, err := h.selectTaskAgent(ctx, task.ProjectID, agentID, "", false)
			if err != nil || model == nil {
				return threadSendResult{}, echo.NewHTTPError(http.StatusBadRequest, "invalid model selection")
			}
			if err := h.applyEffort(ctx, "", model, a.Effort); err != nil {
				return threadSendResult{}, err
			}
			selection := service.SwarmFollowupModelSelection{ModelID: model.ID}
			selection.ServiceTier = a.Effort.Tier
			selection.ReasoningEffort = a.Effort.Effort
			modelSelection = []service.SwarmFollowupModelSelection{selection}
		}
		if !managedModelSelection {
			if err := h.persistThreadModel(ctx, task, agentID, a.Effort); err != nil {
				return threadSendResult{}, err
			}
		}
		err = h.withTaskUploads(ctx, task.ID, sessionID, func() error {
			if err := h.swarmSvc.HandleParentFollowup(ctx, task.ID, message, modelSelection...); err != nil {
				applog.Infof("[handler] TaskThreadSend swarm parent follow-up routing failed task=%s: %v", taskID, err)
				return echo.NewHTTPError(http.StatusInternalServerError, "failed to route swarm follow-up")
			}
			return nil
		})
		if err != nil {
			return threadSendResult{}, err
		}
		if a.Checklist.Group != "" || movedDraft {
			h.discardChecklistSession(ctx, sessionID)
		}
		principal, _ := models.PrincipalFromContext(ctx)
		return threadSendResult{Task: task, Message: message, Swarm: true, AuthorName: principal.Username}, nil
	}

	// Select agent: prefer form value, fall back to task's assigned agent, then auto-select.
	// "auto" routes through complexity-based auto-selection; explicit IDs route directly.
	hasImages := hasPendingImages(sessionID)
	agent, err := h.selectThreadActionAgent(ctx, task.ProjectID, agentID, message, hasImages)
	if err != nil {
		if managedModelSelection {
			return threadSendResult{}, echo.NewHTTPError(http.StatusBadRequest, "selected model is unavailable")
		}
		applog.Infof("[handler] TaskThreadSend agent selection error: %v, trying task fallback", err)
		if task.AgentID != nil {
			agent, _ = h.llmConfigRepo.GetByID(ctx, *task.AgentID)
		}
		if agent == nil {
			return threadSendResult{}, echo.NewHTTPError(http.StatusBadRequest, "no agent available")
		}
	}

	effortTaskID := task.ID
	if managedModelSelection {
		// The picker saved the selected effort separately. This send only uses
		// its captured value and must not overwrite a later effort change.
		effortTaskID = ""
	}
	if err := h.applyEffort(ctx, effortTaskID, agent, a.Effort); err != nil {
		return threadSendResult{}, err
	}

	// A failed picker save can travel with Send. Only repair the task, never
	// replay a personal preference or turn an automatic choice into a fixed one.
	modelSaveFailed := false
	if managedModelSelection && a.Previous != nil && task.UsesStandardTaskModel() &&
		agentID != "" && a.Effort.Effort != nil && a.Effort.Tier != nil {
		if store, ok := h.taskRepo.(persistence.TaskModelSaver); ok {
			selection := agent
			choice := agentID
			if choice == models.TaskModelDefault {
				choice = agent.ID
			}
			if a.PreserveDefault && a.Previous.AgentID == models.TaskModelDefault {
				choice = models.TaskModelDefault
			}
			if agentID == "auto" {
				selection = nil // The resolved model is only for this message.
			}
			if err := store.SaveTaskModel(ctx, taskID, selection, *a.Effort.Effort, *a.Effort.Tier, choice, nil, a.Previous); err != nil {
				modelSaveFailed = true
				applog.Infof("[handler] TaskThreadSend failed to recover picker settings for task %s: %v", taskID, err)
			}
		}
	}
	// Direct callers still persist an explicit model as the task's assignment.
	// Picker sends carry a snapshot for this message; the picker has already
	// saved its current selection, which may have changed since Send was pressed.
	// Each queued/direct execution carries the resolved agent.ID independently.
	if !managedModelSelection && agentID != "" && agentID != "auto" && h.taskRepo != nil {
		newAgentID := agent.ID
		if task.ModelChoice() != newAgentID {
			if updErr := h.taskRepo.UpdateAgentID(ctx, taskID, newAgentID); updErr != nil {
				applog.Infof("[handler] TaskThreadSend error persisting selected model task=%s agent=%s: %v", taskID, newAgentID, updErr)
			} else {
				task.AgentID, task.ModelSelection = &newAgentID, models.TaskModelExplicit
			}
		}
	}

	admission, err := h.admitTaskFollowup(ctx, taskFollowupAdmissionRequest{
		ScheduleTimezone:    a.ScheduleTimezone,
		Task:                task,
		Agent:               agent,
		Message:             message,
		Source:              models.TaskOriginWeb,
		AttachmentSessionID: sessionID,
		LogPrefix:           "TaskThreadSend",
	})
	if err != nil {
		if admissionErr, ok := err.(*taskFollowupAdmissionError); ok {
			switch admissionErr.Op {
			case taskFollowupAdmissionOpActiveCheck:
				applog.Infof("[handler] TaskThreadSend active execution check failed task=%s: %v", taskID, admissionErr.Err)
				return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to check active task turn")
			case taskFollowupAdmissionOpFirstTurnCheck:
				applog.Infof("[handler] TaskThreadSend first-turn state check failed task=%s: %v", taskID, admissionErr.Err)
				return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to check task queue")
			case taskFollowupAdmissionOpQueueUnavailable:
				return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "thread input queue is unavailable")
			case taskFollowupAdmissionOpQueueCreate, taskFollowupAdmissionOpDirectAdmission:
				applog.Infof("[handler] TaskThreadSend admission %s failed: %v", admissionErr.Op, admissionErr.Err)
				if !movedDraft && a.Checklist.Group == "" {
					if cleanupErr := h.cleanupUnpublishedPendingAttachmentSession(ctx, sessionID); cleanupErr != nil {
						applog.Infof("[handler] TaskThreadSend error cleaning unpublished attachment session %s: %v", sessionID, cleanupErr)
					}
				}
				if errors.Is(err, persistence.ErrSwarmMergerRunning) {
					return threadSendResult{}, echo.NewHTTPError(http.StatusConflict, reviewerMessageConflict)
				}
				if errors.Is(err, persistence.ErrSwarmNotReady) {
					return threadSendResult{}, echo.NewHTTPError(http.StatusConflict, swarmNotReadyMessage(task.SwarmRole, err))
				}
				if admissionErr.Op == taskFollowupAdmissionOpQueueCreate {
					return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to queue follow-up")
				}
				return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to admit execution")
			case taskFollowupAdmissionOpSwarmChildRouting:
				applog.Infof("[handler] TaskThreadSend swarm child follow-up routing failed task=%s: %v", taskID, admissionErr.Err)
				return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to route swarm follow-up")
			}
		}
		return threadSendResult{}, echo.NewHTTPError(http.StatusInternalServerError, "failed to admit execution")
	}
	if admission.Queued != nil {
		queued := admission.Queued
		return threadSendResult{Task: task, Message: message, Queued: queued, QueuePublished: h.broadcaster != nil, ModelSaveFailed: modelSaveFailed}, nil
	}
	exec := admission.Execution
	task = admission.Task

	applog.Infof("[handler] TaskThreadSend created followup exec=%s for task=%s agent=%s status=%s", exec.ID, taskID, agent.Name, exec.Status)
	// Handle file attachments if present (same as ChatSend)
	var attachmentContext string
	var imageAttachments []models.Attachment
	var chatAttachments []models.ChatAttachment
	if sessionID != "" {
		applog.Infof("[handler] TaskThreadSend processing attachments for session=%s", sessionID)
		var attErr error
		if a.Checklist.Group != "" || movedDraft {
			var finish func(bool)
			attachmentContext, imageAttachments, chatAttachments, finish, attErr = h.stageMessageAttachments(ctx, sessionID, exec.ID)
			if attErr != nil {
				applog.Infof("[handler] staging message attachments: %v", attErr)
				h.completeWithFailure(ctx, exec.ID, taskID, "Could not attach message files", 0)
				return threadSendResult{}, echo.NewHTTPError(500, "Could not attach message files")
			}
			defer func() { finish(sendErr == nil) }()
		} else {
			attachmentContext, imageAttachments, chatAttachments, attErr = h.processTaskThreadAttachments(ctx, sessionID, exec.ID)
		}
		if attErr != nil {
			applog.Infof("[handler] TaskThreadSend error processing attachments: %v", attErr)
			message = message + fmt.Sprintf("\n\n⚠️ Attachment processing error: %v", attErr)
		}
	}

	h.resumeUserStoppedGoalForManualStart(ctx, taskID, models.TaskOriginWeb, "")
	h.reactivateAchievedGoalForManualFollowup(ctx, taskID, models.TaskOriginWeb, "")

	// Spawn LLM processing goroutine (acquires per-model worker slot in processStreamingResponse).
	// DeferHistoryLoad=true moves the full ListByTaskChronological scan, agent-definition
	// loading, system/goal context building, and worktree resolution out of the
	// HTTP handler and into the background goroutine, eliminating the per-execution O(N) block
	// that caused visible UI hangs on tasks with many prior executions.
	if err := h.startDirectTaskFollowup(ctx, task, streamingResponseParams{
		ScheduleTimezone:  a.ScheduleTimezone,
		updateWorkDone:    updateWorkDone,
		PrincipalID:       principalIDFromContext(ctx),
		ExecID:            exec.ID,
		TaskID:            taskID,
		Message:           message,
		Agent:             *agent,
		ProjectID:         task.ProjectID,
		ImageAttachments:  imageAttachments,
		IsTaskFollowup:    true,
		InputOrigin:       models.TaskOriginWeb,
		DeferHistoryLoad:  true,
		AttachmentContext: attachmentContext,
		Task:              task,
	}); err != nil {
		return threadSendResult{}, echo.NewHTTPError(http.StatusServiceUnavailable, err.Error())
	}

	updateWorkDone = nil // The streaming response now owns the reservation.

	return threadSendResult{Task: task, Execution: exec, Message: message, Attachments: chatAttachments, ModelSaveFailed: modelSaveFailed}, nil
})

func (h *Handler) TaskThreadSteer(c echo.Context) error {
	args := threadSteerArgs{TaskRef: TaskRef{TaskID: c.Param("taskId")}, Message: strings.TrimSpace(c.FormValue("message")), ExpectedTurnID: c.FormValue("expected_turn_id"), Checklist: checklistSelection(c), SessionID: c.FormValue("attachment_session_id")}
	if args.Message == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "message is required")
	}
	input, err := actThreadSteer(h, h.actionCtx(c), args)
	if err != nil {
		return err
	}
	if input.InputMode == models.ThreadInputModeQueued {
		return render(c, http.StatusOK, components.ChatQueuedInputRowForTask(input.ID, input.Content, "", input.AttachmentSessionID != "", args.TaskID, input.RunExecutionID, input.AuthorName))
	}
	return render(c, http.StatusOK, components.ChatSteeringInputRowForTask(input.ID, input.Content, input.AttachmentSessionID != "", args.TaskID, input.AuthorName))
}

type threadSteerArgs struct {
	TaskRef
	Checklist      checklistSendFiles `remote:"raw"`
	Message        string             `remote:"raw"`
	ExpectedTurnID string
	SessionID      string
}

func (a threadSteerArgs) ref() TaskRef { return a.TaskRef }

var actThreadSteer = defineAction("thread.steer", ownTaskRef[threadSteerArgs], func(h *Handler, ctx context.Context, a threadSteerArgs) (out *models.ThreadInput, sendErr error) {
	taskID := a.TaskID
	message := strings.TrimSpace(a.Message)
	if message == "" {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "message is required")
	}
	if h.threadInputRepo == nil {
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "thread input queue is unavailable")
	}
	task, err := h.taskSvc.GetByID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, echo.NewHTTPError(http.StatusNotFound, "task not found")
	}
	message, mentionErr := h.canonicalTaskMentions(ctx, task.ProjectID, message)
	if mentionErr != nil {
		return nil, mentionErr
	}
	active, err := h.activeConversationTaskExecution(ctx, taskID)
	if err != nil {
		applog.Infof("[handler] TaskThreadSteer active execution check failed task=%s: %v", taskID, err)
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "failed to check active response")
	}
	if active == nil {
		return nil, echo.NewHTTPError(http.StatusConflict, "no active response to steer; send a normal follow-up instead")
	}
	expectedTurnID := a.ExpectedTurnID
	if expectedTurnID == "" {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "expected turn id is required")
	}
	if expectedTurnID != active.ID {
		return nil, echo.NewHTTPError(http.StatusConflict, "active turn changed; queue the message instead")
	}
	if a.Checklist.Group != "" {
		draft := a.SessionID
		a.SessionID, err = h.checklistMessageSession(ctx, task, a.Checklist.Item, a.Checklist.Group, draft)
		if err != nil {
			return nil, err
		}
		defer func() { h.finishChecklistSession(ctx, a.SessionID, draft, sendErr == nil) }()
	}
	input := &models.ThreadInput{
		Scope:               models.ThreadInputScopeTask,
		ProjectID:           task.ProjectID,
		TaskID:              taskID,
		AgentConfigID:       active.AgentConfigID,
		Source:              models.TaskOriginWeb,
		RunExecutionID:      active.ID,
		InputMode:           models.ThreadInputModeSteering,
		InputStatus:         models.ThreadInputPending,
		TurnID:              active.ID,
		ExpectedTurnID:      expectedTurnID,
		Content:             message,
		AttachmentSessionID: a.SessionID,
	}
	if err := h.saveSteering(ctx, input, active); err != nil {
		applog.Infof("[handler] TaskThreadSteer error creating steering input: %v", err)
		var httpErr *echo.HTTPError
		if errors.As(err, &httpErr) {
			return nil, httpErr
		}
		if errors.Is(err, persistence.ErrExpectedTurnEmpty) {
			return nil, echo.NewHTTPError(http.StatusBadRequest, "expected turn id is required")
		}
		if errors.Is(err, persistence.ErrNoActiveTurn) || errors.Is(err, persistence.ErrActiveTurnChanged) {
			return nil, echo.NewHTTPError(http.StatusConflict, "active turn changed; queue the message instead")
		}
		return nil, echo.NewHTTPError(http.StatusInternalServerError, "failed to save steering input")
	}
	if h.broadcaster != nil {
		kind := events.TaskThreadInputSteered
		if input.InputMode == models.ThreadInputModeQueued {
			kind = events.TaskThreadInputQueued
		}
		h.broadcaster.Publish(events.TaskEvent{
			ActorUserID:    models.ActorUserID(ctx),
			Type:           kind,
			ProjectID:      input.ProjectID,
			AuthorName:     h.taskInputAuthor(input.AuthorName),
			TaskID:         input.TaskID,
			ExecID:         input.RunExecutionID,
			Message:        input.Content,
			PendingInputID: input.ID,
			HasAttachments: input.AttachmentSessionID != "",
		})
	}
	return input, nil
})

// GetTaskThread returns the task thread view (for polling updates)
func (h *Handler) GetTaskThread(c echo.Context) error {
	return h.getTaskThread(c, nil, "chat")
}

// A cached task-page refresh includes the bounded thread in the page response.
// Normal thread requests retain their existing paging and polling behavior.
func (h *Handler) getTaskThread(c echo.Context, detail *taskDetailContentData, selectedTab string) error {
	taskID := c.Param("taskId")
	// A newly created thread is rendered inside the creation request, before
	// routing runs for its task URL. Scope unqualified model reads to the task's
	// owner, including clearing a remote scope when the new task is Local.
	serverID, _ := remoteid.ServerOf(taskID)
	ctx := remote.WithServer(c.Request().Context(), serverID)
	c.SetRequest(c.Request().WithContext(ctx))
	limit := parseThreadWindowLimit(c.QueryParam("limit"), taskThreadWindowLimitDefault, taskThreadWindowLimitMax)
	beforeExecID := strings.TrimSpace(c.QueryParam("before"))
	isPoll := c.QueryParam("poll") == "1"

	var (
		task *models.Task
		err  error
	)
	if detail != nil {
		task = detail.task
		// These query parameters apply to /thread, not a full task page.
		limit, beforeExecID, isPoll = taskThreadWindowLimitDefault, "", false
	} else if isPoll && beforeExecID == "" {
		task, err = h.taskSvc.GetThreadRenderMetadata(ctx, taskID)
	} else {
		task, err = h.taskSvc.GetByID(ctx, taskID)
	}
	if err != nil {
		return err
	}
	if task == nil {
		return echo.NewHTTPError(http.StatusNotFound, "task not found")
	}

	executions, hasEarlier, err := h.loadTaskExecutionWindow(ctx, taskID, beforeExecID, limit)
	if targetID := strings.TrimSpace(c.QueryParam("approval_execution_id")); targetID != "" && beforeExecID == "" && !isPoll {
		target, targetErr := h.loadDisplayExecution(ctx, targetID)
		if targetErr == nil && target != nil && target.TaskID == taskID {
			older, more, loadErr := h.loadTaskExecutionWindow(ctx, taskID, target.ID, limit)
			if loadErr == nil {
				executions = append(older, *target)
				hasEarlier = more
				err = nil
			}
		}
	}
	if err != nil {
		applog.Infof("[handler] GetTaskThread error loading executions: %v", err)
		executions = []models.Execution{}
		hasEarlier = false
	}
	if !isPoll && beforeExecID == "" && detail == nil && c.Get("newTaskThread") == true {
		detail, err = h.loadTaskDetailContentData(ctx, taskID)
		if err != nil {
			return err
		}
	}
	thread := h.taskThreadComponent(ctx, task, executions, hasEarlier, limit, threadRenderOptions{
		detail: detail, earlier: beforeExecID != "", snapshot: isPoll, preserved: c.QueryParam("preserved_exec_ids"),
		// Opening page chat refreshes the transcript while the user can already type.
		keepComposer: isPoll && task.Category == models.CategoryPageChat,
	})
	if beforeExecID != "" || isPoll {
		return render(c, http.StatusOK, thread)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	c.SetRequest(c.Request().WithContext(h.taskSelectionContext(ctx, task)))
	if detail != nil {
		c.SetRequest(c.Request().WithContext(components.WithTaskFiles(c.Request().Context(), detail.files)))
		if !isHTMX(c) {
			projects, _ := h.projectSvc.ListSelectorOptions(ctx)
			return render(c, http.StatusOK, pages.TaskDetailPage(projects, detail.task, detail.taskGoal, &detail.executionMetrics, detail.schedules, detail.agents, detail.agentDefs, detail.attachments, selectedTab, detail.reviewComments, thread))
		}
		return render(c, http.StatusOK, pages.TaskDetailContent(detail.task, detail.taskGoal, &detail.executionMetrics, detail.schedules, detail.agents, detail.agentDefs, detail.attachments, selectedTab, detail.reviewComments, thread))
	}
	return render(c, http.StatusOK, thread)
}

func (h *Handler) taskSelectionContext(ctx context.Context, task *models.Task) context.Context {
	if choice := h.taskSelection(ctx, task); choice != nil {
		return components.WithTaskSelection(h.withTaskServerPreference(ctx, task.ID), *choice)
	}
	return ctx
}
func (h *Handler) taskSelection(ctx context.Context, task *models.Task) *components.TaskModelPreference {
	if task.UsesStandardTaskModel() {
		choice := task.ModelChoice()
		selection := components.TaskModelPreference{AgentID: choice}
		if choice != models.TaskModelAuto {
			if saved, err := actConversationModel(h, ctx, conversationModelArgs{ProjectID: task.ProjectID, TaskID: task.ID, Request: conversationModelRequest{AgentID: choice}}); err == nil && saved.Saved {
				selection.Effort, selection.Tier = saved.Effort, saved.Tier
			}
		}
		return &selection
	}
	return nil
}

type threadRenderOptions struct {
	detail                          *taskDetailContentData
	earlier, snapshot, keepComposer bool
	preserved                       string
}

func (h *Handler) withTaskInputCards(ctx context.Context, task *models.Task, executions []models.Execution, thread templ.Component) templ.Component {
	return components.WithThreadInputCards(thread, h.taskInputCards(ctx, task, executions))
}

// Only use the authorized task's execution window. Missing entries (including
// failed reads) leave the normal execution-scoped browser loader enabled.
func (h *Handler) taskInputCards(ctx context.Context, task *models.Task, executions []models.Execution) map[string]templ.Component {
	if h.chatInputRequestRepo == nil || task.ProjectID == "" || task.Category == models.CategoryChat {
		return nil
	}
	ids := make([]string, 0, len(executions))
	cards := make(map[string]templ.Component, len(executions))
	for _, exec := range executions {
		if exec.TaskID == task.ID && exec.ID != "" {
			ids = append(ids, exec.ID)
			cards[exec.ID] = nil
		}
	}
	if len(ids) == 0 {
		return nil
	}
	records, err := h.chatInputRequestRepo.ListByExecutions(ctx, task.ProjectID, ids)
	if err != nil {
		applog.Infof("[handler] task thread input requests: %v", err)
		return nil
	}
	pending := make(map[string][]*events.ChatInputRequestEvent)
	for _, r := range records {
		if _, ok := cards[r.ExecutionID]; !ok || r.ProjectID != task.ProjectID {
			continue
		}
		item, err := pendingExecutionInput(r)
		if err != nil {
			delete(cards, r.ExecutionID)
			delete(pending, r.ExecutionID)
			continue
		}
		if item != nil {
			pending[r.ExecutionID] = append(pending[r.ExecutionID], item)
		}
	}
	for id, items := range pending {
		cards[id] = pages.ChatInputRequestCards(items)
	}
	return cards
}

func (h *Handler) taskThreadComponent(ctx context.Context, task *models.Task, executions []models.Execution, hasEarlier bool, limit int, opts threadRenderOptions) templ.Component {
	thread := h.taskThreadView(ctx, task, executions, hasEarlier, limit, opts)
	return h.withTaskInputCards(ctx, task, executions, thread)
}

func (h *Handler) taskThreadView(ctx context.Context, task *models.Task, executions []models.Execution, hasEarlier bool, limit int, opts threadRenderOptions) templ.Component {
	taskID := task.ID
	// Socket snapshots keep the mounted composer. Only inherited models
	// need picker options to resolve the transcript's effective model.
	keepComposer := opts.snapshot && opts.keepComposer
	var agents []models.LLMConfig
	if opts.detail != nil {
		agents = opts.detail.agents
	} else if !keepComposer {
		agents = h.taskPickerOptions(ctx, task)
	} else if task.AgentID == nil && task.ModelSelection != models.TaskModelAuto {
		agents, _ = h.llmConfigRepo.ListPickerOptions(ctx)
	}
	var chatAttachmentsByExec map[string][]models.ChatAttachment
	if len(executions) > 0 {
		chatAttachmentsByExec = h.loadMessageAttachmentsForTask(ctx, task, executions, "GetTaskThread")
	}

	pendingInputs := []models.ThreadInput{}
	if h.threadInputRepo != nil {
		if inputs, inputErr := h.threadInputRepo.ListPendingForTask(ctx, taskID); inputErr == nil {
			pendingInputs = inputs
		} else {
			applog.Infof("[handler] GetTaskThread error loading pending inputs: %v", inputErr)
		}
	}

	var agentDef *models.Agent
	if task.AgentDefinitionID != nil && h.agentRepo != nil {
		if ad, adErr := h.agentRepo.GetByID(ctx, *task.AgentDefinitionID); adErr == nil && ad != nil {
			agentDef = ad
		}
	}

	if opts.earlier {
		return components.TaskThreadEarlierMessages(task, executions, chatAttachmentsByExec, hasEarlier, limit)
	}

	pickerDefaultAgentID := ""
	if (!keepComposer || task.AgentID == nil && task.ModelSelection != models.TaskModelAuto) && h.projectRepo != nil {
		if id, err := h.projectRepo.GetDefaultAgentConfigID(ctx, task.ProjectID); err == nil && id != nil {
			pickerDefaultAgentID = *id
		}
	}
	renderTask := taskWithEffectiveAgent(task, agents, pickerDefaultAgentID)
	if opts.snapshot {
		renderTask = taskThreadPollRenderTaskWithExecutionPrompt(renderTask, executions, hasEarlier)
		preservedExecIDs := make(map[string]bool)
		for index, id := range strings.Split(opts.preserved, ",") {
			if index >= taskThreadWindowLimitMax {
				break
			}
			id = strings.TrimSpace(id)
			if id != "" && len(id) <= 128 {
				preservedExecIDs[id] = true
			}
		}
		if opts.keepComposer {
			return components.TaskThreadSocketView(renderTask, executions, agentDef, chatAttachmentsByExec, pendingInputs, hasEarlier, limit, preservedExecIDs)
		}
		return components.TaskThreadPollView(renderTask, executions, agents, agentDef, chatAttachmentsByExec, pendingInputs, hasEarlier, limit, preservedExecIDs, pickerDefaultAgentID)
	}
	return components.TaskThreadView(renderTask, executions, agents, agentDef, chatAttachmentsByExec, pendingInputs, hasEarlier, limit, pickerDefaultAgentID)
}

func (h *Handler) taskThreadRenderTaskWithEffectiveAgent(ctx context.Context, task *models.Task, agents []models.LLMConfig) *models.Task {
	if task == nil || task.AgentID != nil || task.ModelSelection == models.TaskModelAuto {
		return task
	}
	var projectDefault *string
	if h.projectRepo != nil && strings.TrimSpace(task.ProjectID) != "" {
		projectDefault, _ = h.projectRepo.GetDefaultAgentConfigID(ctx, task.ProjectID)
	}
	return taskWithEffectiveAgent(task, agents, optionalString(projectDefault))
}

func taskWithEffectiveAgent(task *models.Task, agents []models.LLMConfig, projectDefault string) *models.Task {
	if task.AgentID != nil || task.ModelSelection == models.TaskModelAuto {
		return task
	}
	resolvedID := taskThreadDefaultID(agents, projectDefault)
	if resolvedID == "" {
		return task
	}
	renderTask := *task
	renderTask.AgentID = &resolvedID
	return &renderTask
}

func taskThreadDefaultID(agents []models.LLMConfig, projectDefault string) string {
	if id := strings.TrimSpace(projectDefault); taskThreadAgentIDInBadgeOptions(agents, id) {
		return id
	}
	for _, agent := range agents {
		if agent.IsDefault && strings.TrimSpace(agent.ID) != "" {
			return agent.ID
		}
	}
	return ""
}

func taskThreadAgentIDInBadgeOptions(agents []models.LLMConfig, id string) bool {
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	for _, agent := range agents {
		if agent.ID == id {
			return true
		}
	}
	return false
}

func taskThreadPollRenderTaskWithExecutionPrompt(task *models.Task, executions []models.Execution, hasEarlier bool) *models.Task {
	if task == nil || task.Prompt != "" || hasEarlier {
		return task
	}
	for _, exec := range executions {
		if !exec.IsFollowup && exec.PromptSent != "" {
			renderTask := *task
			renderTask.Prompt = exec.PromptSent
			return &renderTask
		}
	}
	return task
}

// TaskThreadPendingInputs returns the current pending-inputs composer fragment for a task.
// Called by the task thread page on SSE reconnect to reconcile any steering/queued rows
// missed while the tab was hidden. The server-side query excludes prepared/in-flight steering
// rows (expected_turn_id=NULL) so a stale "Steering pending" row is cleanly replaced.
func (h *Handler) TaskThreadPendingInputs(c echo.Context) error {
	taskID := c.Param("taskId")
	if taskID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "task id required")
	}
	return h.renderThreadPendingInputs(c, taskID, components.TaskQueuedSteerEndpoint)
}

func (h *Handler) renderThreadPendingInputs(c echo.Context, taskID string, steerEndpoint func(models.ThreadInput) string) error {
	if h.threadInputRepo == nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "thread input queue is unavailable")
	}
	ctx := c.Request().Context()
	inputs, err := h.threadInputRepo.ListPendingForTask(ctx, taskID)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to load pending inputs")
	}
	if c.QueryParam("reconnect") == "1" {
		active, err := h.activeConversationTaskExecution(ctx, taskID)
		if err != nil {
			return err
		}
		if active != nil {
			c.Response().Header().Set("X-Active-Turn-ID", active.ID)
		}
	}
	return render(c, http.StatusOK, components.ChatComposerQueuedInputRowsForTask(inputs, steerEndpoint, taskID))
}

func (h *Handler) loadTaskExecutionWindow(ctx context.Context, taskID, beforeExecID string, limit int) ([]models.Execution, bool, error) {
	if store, ok := h.execRepo.(interface {
		ListDisplayExecutions(context.Context, string, string, string, int, int) ([]models.Execution, bool, error)
	}); ok {
		return store.ListDisplayExecutions(ctx, "", taskID, beforeExecID, limit, 1024*1024)
	}
	queryLimit := limit + 1
	var rows []models.Execution
	var err error
	if beforeExecID != "" {
		rows, err = h.execRepo.ListByTaskChronologicalBefore(ctx, taskID, beforeExecID, queryLimit)
	} else {
		rows, err = h.execRepo.ListByTaskChronologicalLimit(ctx, taskID, queryLimit)
	}
	if err != nil {
		return nil, false, err
	}
	visible, hasEarlier := trimExecutionWindow(rows, limit)
	return visible, hasEarlier, nil
}

func (h *Handler) loadTaskExecutionHistoryWindow(ctx context.Context, taskID, beforeExecID string, limit int) ([]models.Execution, bool, error) {
	// The execution-history panel has its own count-based pagination and
	// renders complete output. Automatic byte windows belong only to threads.
	var rows []models.Execution
	var err error
	if beforeExecID != "" {
		rows, err = h.execRepo.ListByTaskChronologicalBefore(ctx, taskID, beforeExecID, limit+1)
	} else {
		rows, err = h.execRepo.ListByTaskChronologicalLimit(ctx, taskID, limit+1)
	}
	if err != nil {
		return nil, false, err
	}
	visible, hasOlder := trimExecutionWindow(rows, limit)
	for i, j := 0, len(visible)-1; i < j; i, j = i+1, j-1 {
		visible[i], visible[j] = visible[j], visible[i]
	}
	return visible, hasOlder, nil
}

func (h *Handler) GetTaskThreadExecutionFragment(c echo.Context) error {
	taskID := c.Param("taskId")
	execID := c.Param("execId")
	if taskID == "" || execID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "task and execution are required")
	}

	task, err := h.taskSvc.GetByID(c.Request().Context(), taskID)
	if err != nil {
		return err
	}
	if task == nil {
		return echo.NewHTTPError(http.StatusNotFound, "task not found")
	}
	component, err := h.taskExecutionFragmentComponent(taskPaneContext(c), task, execID)
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, component)
}

func (h *Handler) taskExecutionFragmentComponent(ctx context.Context, task *models.Task, execID string) (templ.Component, error) {
	taskID := task.ID

	exec, err := h.loadDisplayExecution(ctx, execID)
	if err != nil {
		return nil, err
	}
	if exec == nil || exec.TaskID != taskID {
		return nil, echo.NewHTTPError(http.StatusNotFound, "execution not found")
	}

	attachments := h.loadMessageAttachmentsForTask(ctx, task, []models.Execution{*exec}, "GetTaskThreadExecutionFragment")[exec.ID]
	attachmentsByExecution := map[string][]models.ChatAttachment{exec.ID: attachments}
	pair := components.ChatExecutionPair(
		*exec,
		task,
		[]models.Execution{*exec},
		0,
		true,
		attachmentsByExecution,
		components.TaskPaneDOMID(ctx, task.ID, "task-thread-messages"),
		components.TaskPaneDOMID(ctx, task.ID, "task-thread-view"),
		task.ProjectID,
	)
	return h.withTaskInputCards(ctx, task, []models.Execution{*exec}, pair), nil
}

func (h *Handler) TaskListPanel(c echo.Context) error {
	projectID := c.QueryParam("project_id")
	if projectID == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "project_id required")
	}
	sortPrefs := getSortPreferences(c)
	tasks, err := h.taskSvc.ListBoardByProjectWithCategorySorts(persistence.WithSidebarTasks(c.Request().Context()), projectID, "", sortPrefs.Backlog, sortPrefs.Completed)
	if err != nil {
		return err
	}
	// Preserve individually pinned and archived children as sidebar entries.
	grouped := service.AttachSwarmChildren(tasks)
	for _, task := range tasks {
		if task.ParentTaskID != nil && models.IsSwarmChildRole(task.SwarmRole) && (task.Pinned || task.ArchivedAt != nil) {
			grouped = append(grouped, task)
		}
	}
	tasks = grouped
	menus := make(map[string]templ.Component, len(tasks))
	for _, task := range tasks {
		menus[task.ID] = components.TaskListMenuItems(task)
	}
	if models.IsAggregateProject(projectID) {
		projects, err := h.workspaceProjectOptions(c.Request().Context(), projectID)
		if err != nil {
			return err
		}
		names := make(map[string]string, len(projects))
		for _, project := range projects {
			names[project.ID] = project.Name
		}
		return render(c, http.StatusOK, layout.TaskListPanelContentWithProjects(projectID, layout.TaskListGroups(tasks), names, menus))
	}
	return render(c, http.StatusOK, layout.TaskListPanelContent(projectID, layout.TaskListGroups(tasks), menus))
}
