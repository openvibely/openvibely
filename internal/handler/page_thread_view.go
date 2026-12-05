package handler

import (
	"github.com/openvibely/openvibely/internal/remoteid"
	"net/http"
	"net/url"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/pageplugins"
	"github.com/openvibely/openvibely/web/templates/components"
)

func pluginThreadSurface(instanceID, projectID string) components.ThreadSurface {
	return components.ThreadSurface{BaseURL: "/api/plugin-pages/" + url.PathEscape(instanceID) + "/chat/thread", ProjectID: projectID, SendURL: pluginAPI(instanceID, projectID, "/chat"), StopURL: pluginAPI(instanceID, projectID, "/chat/stop")}
}

// pluginConversationTask resolves the authorized owning page and its persisted
// conversation. Client-supplied task IDs never select a conversation here.
func (h *Handler) pluginConversationTask(c echo.Context) (*pageplugins.Resolved, string, error) {
	r, err := h.resolvePluginForRequest(c, false)
	if err != nil {
		return nil, "", err
	}
	taskID, err := h.pagePlugins.Conversation(r.Ref()).Store.TaskID(c.Request().Context())
	if err != nil {
		return nil, "", err
	}
	if taskID != "" {
		names, values := append([]string{}, c.ParamNames()...), append([]string{}, c.ParamValues()...)
		found := false
		for i, name := range names {
			if name == "taskId" {
				values[i] = taskID
				found = true
			}
		}
		if !found {
			names = append(names, "taskId")
			values = append(values, taskID)
		}
		c.SetParamNames(names...)
		c.SetParamValues(values...)
	}
	return r, taskID, nil
}

func (h *Handler) pluginThreadContext(c echo.Context) error {
	if _, ok := remoteid.ServerOf(c.Param("instanceId")); ok {
		return h.remotePluginThreadContext(c)
	}
	r, taskID, err := h.pluginConversationTask(c)
	if err != nil {
		return err
	}
	if taskID == "" {
		return pluginNotFound()
	}
	c.SetRequest(c.Request().WithContext(components.WithThreadSurface(c.Request().Context(), pluginThreadSurface(r.Instance.ID, r.Instance.ProjectID))))
	c.Response().Header().Set("Cache-Control", "no-store")
	return nil
}

// PluginChatThread serves page-scoped chat.
// @Summary PluginChatThread
// @Tags plugin-pages
// @Param instanceId path string true "Page instance ID"
// @Success 200 {string} string "Chat response"
// @Failure 404 {object} ErrorResponse
// @Router /api/plugin-pages/{instanceId}/chat/thread [get]
func (h *Handler) PluginChatThread(c echo.Context) error {
	if err := h.pluginThreadContext(c); err != nil {
		return err
	}
	if c.QueryParam("limit") == "" {
		q := c.QueryParams()
		q.Set("limit", "50")
		c.Request().URL.RawQuery = q.Encode()
	}
	return h.GetTaskThread(c)
}

// PluginChatThreadFragment serves page-scoped chat.
// @Summary PluginChatThreadFragment
// @Tags plugin-pages
// @Param instanceId path string true "Page instance ID"
// @Param execId path string true "Resource ID"
// @Success 200 {string} string "Chat response"
// @Failure 404 {object} ErrorResponse
// @Router /api/plugin-pages/{instanceId}/chat/thread/executions/{execId}/fragment [get]
func (h *Handler) PluginChatThreadFragment(c echo.Context) error {
	if err := h.pluginThreadContext(c); err != nil {
		return err
	}
	return h.GetTaskThreadExecutionFragment(c)
}

// PluginChatThreadPending serves page-scoped chat.
// @Summary PluginChatThreadPending
// @Tags plugin-pages
// @Param instanceId path string true "Page instance ID"
// @Success 200 {string} string "Chat response"
// @Failure 404 {object} ErrorResponse
// @Router /api/plugin-pages/{instanceId}/chat/thread/pending-inputs [get]
func (h *Handler) PluginChatThreadPending(c echo.Context) error {
	if err := h.pluginThreadContext(c); err != nil {
		return err
	}
	inputs, err := h.threadInputRepo.ListPendingForTask(c.Request().Context(), c.Param("taskId"))
	if err != nil {
		return err
	}
	return render(c, http.StatusOK, components.ChatComposerQueuedInputRowsForTask(inputs, func(input models.ThreadInput) string {
		return pluginQueuedSteerURL(c.Param("instanceId"), c.QueryParam("project_id"), input)
	}, c.Param("taskId")))
}

// PluginChatPrompts serves prompt navigation for the authorized page conversation.
// @Summary Get page conversation prompt navigation
// @Tags plugin-pages
// @Produce json
// @Param instanceId path string true "Page instance ID"
// @Param project_id query string false "Project ID"
// @Param mode query string false "Navigation mode" Enums(index,window,preview,older,newer)
// @Param anchor query string false "Prompt execution ID"
// @Success 200 {object} map[string]interface{}
// @Failure 400 {object} ErrorResponse
// @Failure 404 {object} ErrorResponse
// @Router /api/plugin-pages/{instanceId}/chat/thread/prompts [get]
func (h *Handler) PluginChatPrompts(c echo.Context) error {
	if err := h.pluginThreadContext(c); err != nil {
		return err
	}
	return h.PromptNavigation(c)
}
