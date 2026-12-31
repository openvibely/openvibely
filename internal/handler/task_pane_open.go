package handler

import (
	"context"
	"fmt"
	"net/http"
	"strings"

	"github.com/a-h/templ"
	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/openvibely/openvibely/web/templates/pages"
)

// The shell and composer live in the startup document. Only specialized leaf
// renderers (e.g. input cards) return markup in this projection.
type paneBootstrap struct {
	Task            string                          `json:"task"`
	Project         string                          `json:"project"`
	Suffix          string                          `json:"suffix"`
	Title           string                          `json:"title"`
	Status          models.TaskStatus               `json:"status"`
	Category        models.TaskCategory             `json:"category"`
	Revision        string                          `json:"revision"`
	Model           string                          `json:"model"`
	Selection       *components.TaskModelPreference `json:"selection,omitempty"`
	Agent           string                          `json:"agent"`
	Movable         bool                            `json:"movable"`
	Server          string                          `json:"server"`
	PreferredServer string                          `json:"preferredServer,omitempty"`
	PreferredName   string                          `json:"preferredName,omitempty"`
	Turn            string                          `json:"turn"`
	Stop            string                          `json:"stop"`
	Messages        []components.PaneMessage        `json:"messages"`
	Header          string                          `json:"header,omitempty"`
	Pending         string                          `json:"pending,omitempty"`
	GoalProgress    string                          `json:"goalProgress,omitempty"`
	Indicator       string                          `json:"indicator,omitempty"`
}

func (h *Handler) openTaskPane(ctx context.Context, task *models.Task) (taskSnapshot, error) {
	const limit = taskThreadWindowLimitDefault
	rows, earlier, err := h.loadTaskExecutionWindow(ctx, task.ID, "", limit)
	if err != nil {
		return taskSnapshot{}, err
	}
	ctx = templateui.WithMessageAuthors(ctx, h.authEnabled())
	p := &paneBootstrap{Task: task.ID, Project: task.ProjectID, Title: task.Title,
		Suffix: components.TaskPaneDOMID(ctx, task.ID, ""), Status: task.Status, Category: task.Category,
		Agent: optionalString(task.AgentDefinitionID), Selection: h.taskSelection(ctx, task),
		Movable: task.SwarmRole == "" && task.ParentTaskID == nil}
	p.Server, _ = remoteid.ServerOf(task.ProjectID)
	if p.Movable {
		p.PreferredServer, p.PreferredName = components.TaskServerPreference(h.withTaskServerPreference(ctx, task.ID))
	}
	p.Turn, p.Stop = components.PaneAction(ctx, task, rows)
	var files map[string][]models.ChatAttachment
	if len(rows) > 0 {
		files = h.loadMessageAttachmentsForTask(ctx, task, rows, "openTaskPane")
	}
	p.Messages, err = components.PaneMessages(ctx, task, rows, earlier, files, h.taskInputCards(ctx, task, rows))
	if err != nil {
		return taskSnapshot{}, err
	}
	effective := task
	if task.ModelChoice() == models.TaskModelDefault {
		id, err := h.projectRepo.GetDefaultAgentConfigID(ctx, task.ProjectID)
		if err != nil {
			return taskSnapshot{}, err
		}
		if optionalString(id) == "" {
			id, err = h.llmConfigRepo.GetDefaultID(ctx)
			if err != nil {
				return taskSnapshot{}, err
			}
		}
		copy := *task
		copy.AgentID = id
		effective = &copy
	}
	p.Model = optionalString(effective.AgentID)
	p.Revision = components.TaskThreadRevision(effective, rows)
	p.GoalProgress = components.GoalProgressMessage(*task)
	var header []templ.Component
	if p.Agent != "" && h.agentRepo != nil {
		agent, _ := h.agentRepo.GetByID(ctx, p.Agent)
		header = append(header, components.TaskPrimaryAgentBanner(agent))
	}
	if earlier && len(rows) > 0 {
		header = append(header, components.ChatEarlierMessagesLoader(components.TaskPaneDOMID(ctx, task.ID, "task-thread-messages"), fmt.Sprintf("/tasks/%s/thread?before=%s&limit=%d", task.ID, rows[0].ID, limit), limit))
	}
	var pending []models.ThreadInput
	if h.threadInputRepo != nil {
		pending, err = h.threadInputRepo.ListPendingForTask(ctx, task.ID)
		if err != nil {
			return taskSnapshot{}, err
		}
	}
	render := func(dest *string, c templ.Component) error {
		var b strings.Builder
		err := c.Render(ctx, &b)
		*dest = b.String()
		return err
	}
	if err = render(&p.Header, templ.Join(header...)); err != nil {
		return taskSnapshot{}, err
	}
	if len(pending) > 0 {
		if err = render(&p.Pending, components.ChatComposerQueuedInputRowsForTask(pending, components.TaskQueuedSteerEndpoint, task.ID)); err != nil {
			return taskSnapshot{}, err
		}
	}
	if task.Status == models.StatusFailed {
		if err = render(&p.Indicator, components.TaskThreadStatusIndicator(task, rows)); err != nil {
			return taskSnapshot{}, err
		}
	}
	return taskSnapshot{Pane: p}, nil
}

func (h *Handler) taskInspectorSection(ctx context.Context, task *models.Task, name, workspaceID string) (context.Context, templ.Component, error) {
	var data taskDetailContentData
	var err error
	switch name {
	case "details":
		// Workspace scope affects presentation only. Resolve the label from the
		// authorized task, never from a client-supplied destination.
		if workspaceID == models.AllProjectsID {
			ctx = layout.WithWorkspaceProject(ctx, workspaceID)
			if templateui.ProjectLabel(ctx, task.ProjectID) == "" {
				owner, err := h.projectRepo.GetIdentityByID(ctx, task.ProjectID)
				if err != nil {
					return ctx, nil, err
				}
				if owner != nil {
					ctx = templateui.WithProjectNames(ctx, []models.Project{{ID: task.ProjectID, Name: owner.Name}})
				}
			}
		}
		data.executionMetrics, err = h.execRepo.GetTaskExecutionMetrics(ctx, task.ID)
		data.taskGoal = h.loadTaskGoal(ctx, task.ID)
		data.agents = h.taskPickerOptions(ctx, task)
		data.agentDefs = h.listTaskFormAgentDefinitions(ctx, task.ProjectID, task.AgentDefinitionID)
		if err == nil {
			data.attachments, err = h.attachmentRepo.ListByTask(ctx, task.ID)
		}
		if err == nil {
			data.schedules, err = h.scheduleRepo.ListByTask(ctx, task.ID)
		}
	case "schedules":
		data.schedules, err = h.scheduleRepo.ListByTask(ctx, task.ID)
	case "chaining":
		// Only navigation links use the workspace. Workflow data stays scoped to the task owner.
		if workspaceID == models.AllProjectsID {
			ctx = layout.WithWorkspaceProject(ctx, workspaceID)
		} else if group := h.sharedProject(ctx, workspaceID); group != nil && sharedHasMember(group, task.ProjectID) {
			ctx = layout.WithWorkspaceProject(ctx, workspaceID)
		}
		h.populateTaskWorkflow(ctx, task)
		data.agents, err = h.llmConfigRepo.ListBadgeOptions(ctx)
	case "attachments":
		data.attachments, err = h.attachmentRepo.ListByTask(ctx, task.ID)
		files := components.TaskFilesSnapshot{ProjectID: task.ProjectID, TaskID: task.ID}
		if err == nil {
			files.Generated, err = h.attachmentRepo.ListGeneratedFiles(ctx, task.ProjectID, task.ID)
		}
		ctx = components.WithTaskFiles(ctx, files)
	case "computer", "lifecycle":
	default:
		return ctx, nil, echo.ErrBadRequest
	}
	if err != nil {
		return ctx, nil, err
	}
	return ctx, pages.TaskInspectorSections(name, task, data.taskGoal, &data.executionMetrics, data.schedules, data.agents, data.agentDefs, data.attachments, name), nil
}

// The ordinary task route still handles authorization, offline peers and moves
// when a desktop click beats the socket handshake.
func (h *Handler) getPaneSnapshot(c echo.Context, taskID string) error {
	server, _ := remoteid.ServerOf(taskID)
	ctx := remote.WithServer(taskPaneContext(c), server)
	task, err := h.taskSvc.GetByID(ctx, taskID)
	if err != nil {
		return err
	}
	if task == nil || task.Category == models.CategoryChat || task.Category == models.CategoryPageChat {
		return echo.ErrNotFound
	}
	headers := c.Request().Header
	if name := headers.Get("X-OV-Inspector"); name != "" {
		if task.ProjectID != c.QueryParam("project_id") {
			return echo.ErrNotFound
		}
		ctx, component, err := h.taskInspectorSection(ctx, task, name, c.QueryParam("workspace_id"))
		if err != nil {
			return err
		}
		c.SetRequest(c.Request().WithContext(ctx))
		c.Response().Header().Set("Cache-Control", "no-store")
		return render(c, http.StatusOK, component)
	}
	result, err := h.openTaskPane(ctx, task)
	if err != nil {
		return err
	}
	c.Response().Header().Set("X-OV-Pane-Version", "2")
	return writePaneJSON(c, result)
}
