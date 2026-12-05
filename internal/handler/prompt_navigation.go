package handler

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/templates/components"
)

type promptNavigationStore interface {
	ReadPromptNavigation(context.Context, string, string, string, string) (models.PromptNavigationPage, error)
}

// PromptNavigation shares the UI's project/task scope and bounded display reads.
func (h *Handler) PromptNavigation(c echo.Context) error {
	ctx := c.Request().Context()
	taskID := c.Param("taskId")
	var task *models.Task
	var projectID string
	var err error
	if taskID != "" {
		server, _ := remoteid.ServerOf(taskID)
		ctx = remote.WithServer(ctx, server)
		c.SetRequest(c.Request().WithContext(ctx))
		task, err = h.taskSvc.GetByID(ctx, taskID)
		if err != nil {
			return err
		}
		if task == nil {
			return echo.NewHTTPError(http.StatusNotFound)
		}
		projectID = task.ProjectID
	} else {
		projectID, err = h.getCurrentProjectID(c)
		if err != nil {
			return err
		}
		ctx = c.Request().Context()
		if projectID == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "Select a project")
		}
	}
	mode := c.QueryParam("mode")
	if mode == "" {
		mode = "index"
	}
	if mode != "index" && mode != "window" && mode != "preview" && mode != "older" && mode != "newer" {
		return echo.NewHTTPError(http.StatusBadRequest, "Invalid navigation mode")
	}
	store, ok := h.execRepo.(promptNavigationStore)
	if !ok {
		return echo.NewHTTPError(http.StatusNotImplemented, "Prompt navigation unavailable")
	}
	scopedProject := projectID
	if taskID != "" {
		scopedProject = ""
	}
	page, err := store.ReadPromptNavigation(ctx, scopedProject, taskID, strings.TrimSpace(c.QueryParam("anchor")), mode)
	if errors.Is(err, sql.ErrNoRows) {
		return echo.NewHTTPError(http.StatusNotFound, "Prompt no longer available")
	}
	if err != nil {
		return err
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	if mode == "index" {
		return c.JSON(http.StatusOK, page)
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
		return c.JSON(http.StatusOK, map[string]string{"response": text})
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
	var html bytes.Buffer
	for i, execution := range page.Executions {
		// Historical pages are snapshots. Live subscriptions restart when the
		// latest transcript is fetched; snapshots must not start their own streams.
		if execution.Status == models.ExecRunning || execution.Status == models.ExecQueued {
			execution.Status = models.ExecCompleted
		}
		if err := components.ChatExecutionPair(execution, task, []models.Execution{execution}, 0, !page.Items[i].ShowPrompt, attachments, containerID, "", projectID).Render(ctx, &html); err != nil {
			return err
		}
	}
	return c.JSON(http.StatusOK, map[string]any{"items": page.Items, "html": html.String(), "has_earlier": page.HasEarlier, "has_newer": page.HasNewer})
}

var promptPrivateBlocks = regexp.MustCompile(`(?s)\[Thinking\].*?(?:\[/Thinking\]|$)|\[Tool\s[^\]]*\].*?(?:\[/Tool\]|$)`)
