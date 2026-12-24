package handler

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service/authz"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
)

type promptNavigationStore interface {
	ReadPromptNavigation(context.Context, string, string, string, string) (models.PromptNavigationPage, error)
}

// readPromptNavigation authorizes and serves one browser WebSocket request.
func (h *Handler) readPromptNavigation(ctx context.Context, cmd liveCommand) (any, error) {
	taskID, projectID := cmd.TaskID, cmd.ProjectID
	if cmd.InstanceID != "" {
		page, err := actPluginThread(h, ctx, PluginRefArgs{ProjectID: projectID, InstanceID: cmd.InstanceID})
		if err != nil {
			return nil, err
		}
		if page.TaskID == "" {
			return nil, echo.NewHTTPError(http.StatusNotFound)
		}
		taskID, projectID = page.TaskID, page.ProjectID
		ctx = components.WithThreadSurface(ctx, pluginThreadSurface(page.InstanceID, projectID))
	}
	if server, ok := remoteid.ServerOf(projectID); ok {
		ctx = remote.WithServer(ctx, server)
	}
	var task *models.Task
	var err error
	if taskID != "" {
		server, _ := remoteid.ServerOf(taskID)
		ctx = remote.WithServer(ctx, server)
		if cmd.InstanceID == "" {
			owned, err := h.taskRepo.IsPageConversation(ctx, taskID)
			if err != nil {
				return nil, err
			}
			if owned {
				return nil, echo.NewHTTPError(http.StatusNotFound)
			}
		}
		task, err = h.taskSvc.GetByID(ctx, taskID)
		if err != nil {
			return nil, err
		}
		if task == nil {
			return nil, echo.NewHTTPError(http.StatusNotFound)
		}
		if projectID != task.ProjectID {
			return nil, authz.ErrDenied
		}
		// Remote task reads already enforce workspace visibility on the owner.
		if server == "" && h.projectAccessSvc != nil {
			if err := h.projectAccessSvc.ChatResourceAllowed(ctx, "task", taskID); err != nil {
				return nil, err
			}
		}
	}
	if projectID == "" {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "Select a project")
	}
	if h.projectAccessSvc != nil {
		if err := h.projectAccessSvc.Require(ctx, projectID, authz.View); err != nil {
			return nil, err
		}
	}
	mode := cmd.Mode
	if mode == "" {
		mode = "index"
	}
	if mode != "index" && mode != "reference" && mode != "window" && mode != "preview" && mode != "older" && mode != "newer" {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "Invalid navigation mode")
	}
	store, ok := h.execRepo.(promptNavigationStore)
	if !ok {
		return nil, echo.NewHTTPError(http.StatusNotImplemented, "Prompt navigation unavailable")
	}
	scopedProject := projectID
	if taskID != "" {
		scopedProject = ""
	}
	page, err := store.ReadPromptNavigation(ctx, scopedProject, taskID, strings.TrimSpace(cmd.Anchor), mode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, echo.NewHTTPError(http.StatusNotFound, "Prompt no longer available")
	}
	if err != nil {
		return nil, err
	}
	if mode == "index" || mode == "reference" {
		return page, nil
	}
	if mode == "preview" {
		text := ""
		if len(page.Executions) > 0 {
			text = page.Executions[0].Output
		}
		// Do not expose thinking/tool payloads as a response preview, including a
		// bounded tail that starts in the middle of a structured output block.
		if len(page.Executions) > 0 && page.Executions[0].DisplayTail != nil {
			text = ""
		}
		text = promptPrivateBlocks.ReplaceAllString(text, "")
		text = components.CleanDisplayContent(text)
		runes := []rune(text)
		if len(runes) > 240 {
			text = string(runes[:240]) + "…"
		}
		prompt := ""
		if len(page.Items) > 0 {
			prompt = page.Items[0].Label
		}
		return map[string]string{"prompt": prompt, "response": text}, nil
	}
	var attachments map[string][]models.ChatAttachment
	if task != nil {
		attachments = h.loadMessageAttachmentsForTask(ctx, task, page.Executions, "PromptNavigation")
	} else {
		attachments = h.loadChatAttachmentsForExecutions(ctx, page.Executions, "PromptNavigation")
	}
	containerID := "chat-messages"
	if task != nil {
		containerID = "task-thread-messages"
	}
	ctx = templateui.WithMessageAuthors(ctx, h.authEnabled())
	var html bytes.Buffer
	for i, execution := range page.Executions {
		// Historical pages are snapshots. Live subscriptions restart when the
		// latest transcript is fetched; snapshots must not start their own streams.
		if execution.Status == models.ExecRunning || execution.Status == models.ExecQueued {
			execution.Status = models.ExecCompleted
		}
		if err := components.ChatExecutionPair(execution, task, []models.Execution{execution}, 0, !page.Items[i].ShowPrompt, attachments, containerID, "", projectID).Render(ctx, &html); err != nil {
			return nil, err
		}
	}
	return map[string]any{"items": page.Items, "html": html.String(), "has_earlier": page.HasEarlier, "has_newer": page.HasNewer}, nil
}

var promptPrivateBlocks = regexp.MustCompile(`(?s)\[Thinking\].*?(?:\[/Thinking\]|$)|\[Tool\s[^\]]*\].*?(?:\[/Tool\]|$)`)

// Attach only the index entry. A missing or slow read leaves the usual
// authenticated navigation request available to the interested viewer.
func (h *Handler) livePromptReference(ctx context.Context, projectID, taskID, execID string) *models.PromptReference {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	data, err := h.readPromptNavigation(ctx, liveCommand{ProjectID: projectID, TaskID: taskID, Mode: "reference", Anchor: execID})
	page, ok := data.(models.PromptNavigationPage)
	if err != nil || !ok || len(page.Items) != 1 || page.Items[0].ID != execID {
		return nil
	}
	return &page.Items[0]
}
