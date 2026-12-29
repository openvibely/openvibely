package handler

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
)

// Names, resource types and permissions are server-defined. Clients cannot
// supply a route, method, headers or an arbitrary remote action.
type liveUIRoute struct {
	method, path string
	handle       echo.HandlerFunc
}

func (h *Handler) uiRoutes() map[string]liveUIRoute {
	return map[string]liveUIRoute{
		"property":            {"PATCH", "/tasks/:taskId/details/property", h.UpdateTaskDetailProperty},
		"category":            {"PATCH", "/tasks/:taskId/category", h.UpdateTaskCategory},
		"status":              {"PATCH", "/tasks/:taskId/status", h.UpdateTaskStatus},
		"reorder":             {"PATCH", "/tasks/:taskId/reorder", h.ReorderTask},
		"batch_category":      {"PATCH", "/tasks/batch-category", h.BatchUpdateTaskCategory},
		"run":                 {"POST", "/tasks/:taskId/run", h.RunTask},
		"cancel":              {"POST", "/tasks/:taskId/cancel", h.CancelTask},
		"task_message":        {"POST", "/tasks/:taskId/thread", h.TaskThreadSend},
		"page_message":        {"POST", "/api/plugin-pages/:instanceId/chat", h.PluginChatSend},
		"chat_clear":          {"DELETE", "/chat/history", h.ClearChat},
		"chat_edit":           {"POST", "/thread-inputs/:inputId/edit", h.EditThreadInput},
		"chat_steer":          {"POST", "/chat/steer", h.ChatSteer},
		"chat_queued_steer":   {"POST", "/chat/queued/:inputId/steer", h.ChatQueuedInputSteer},
		"update_status":       {"GET", "/api/system/update", h.SystemUpdate},
		"health":              {"GET", "/api/system/health", h.SystemHealth},
		"server_preferences":  {"GET", "/ui/task-server", h.readTaskServerPreferences},
		"server_preference":   {"POST", "/ui/task-server", h.saveTaskServerPreference},
		"servers":             {"GET", "/servers", h.Servers},
		"git_targets":         {"GET", "/api/tasks/git-targets", h.GetGitTargets},
		"git_settings":        {"GET", "/tasks/:taskId/worktree/action-settings", h.GetChangesActionSettings},
		"git_save":            {"POST", "/tasks/:taskId/worktree/action-settings", h.SaveChangesActionSettings},
		"git_branches":        {"GET", "/tasks/:taskId/worktree/action-branches", h.GetChangesActionBranches},
		"git_local":           {"GET", "/tasks/:taskId/worktree/action-local", h.GetChangesLocalEligibility},
		"summary":             {"GET", "/tasks/:taskId/changes/summary", h.GetTaskChangesSummary},
		"lifecycle":           {"GET", "/api/tasks/:id/lifecycle-executions", h.GetTaskLifecycleExecutions},
		"lifecycle_execution": {"GET", "/api/tasks/:id/lifecycle-executions/:executionID", h.GetTaskLifecycleExecution},
		"presence":            {"GET", "/tasks/presence", h.TaskTabPresence},
	}
}

type liveUIResult struct {
	Status  int               `json:"status"`
	Value   json.RawMessage   `json:"value,omitempty"`
	Message string            `json:"message,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// Collect JSON from the same handlers used by legacy clients. No loopback
// request is made. Never forward cookies, arbitrary headers or markup.
type uiOutput struct {
	bytes.Buffer
	headers http.Header
	status  int
}

func (o *uiOutput) Header() http.Header    { return o.headers }
func (o *uiOutput) WriteHeader(status int) { o.status = status }

func (h *Handler) runUICommand(ctx context.Context, e *echo.Echo, session *http.Request, user any, route liveUIRoute, cmd liveCommand) (result liveUIResult) {
	defer func() {
		if v := recover(); v != nil {
			applog.Infof("[live] UI command %s failed: %v", cmd.Mode, v)
			result = liveUIResult{Status: 500, Message: "Command failed"}
		}
	}()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	bad := liveUIResult{Status: 400, Message: "Invalid command"}
	if route.handle == nil {
		return bad
	}
	if cmd.Mode == "property" {
		switch cmd.Fields.Get("field") {
		case "category", "priority", "tag", "agent_id", "agent_definition_id", "git_auto_action", "git_auto_trigger", "auto_pr_target", "merge_target_branch":
		default:
			return bad
		}
	}
	// A task handoff always uses its dedicated HTTP flow.
	if cmd.Fields.Get("server_id") != "" {
		return bad
	}
	// Resolve a single scope even for forms with a hidden project field.
	if project := cmd.Fields.Get("project_id"); project != "" {
		if cmd.ProjectID != "" && cmd.ProjectID != project {
			return bad
		}
		cmd.ProjectID = project
	}
	query := url.Values{}
	if cmd.ProjectID != "" {
		query.Set("project_id", cmd.ProjectID)
	}
	switch cmd.Mode {
	case "git_branches":
		query.Set("repository", cmd.Fields.Get("repository"))
		query.Set("page", cmd.Fields.Get("page"))
	case "git_local":
		query.Set("target", cmd.Fields.Get("target"))
	case "servers":
		query.Set("connection-status", "1")
	case "presence", "server_preferences":
		query["task_id"] = cmd.Fields["task_id"]
	case "lifecycle":
		for _, key := range []string{"before", "after", "limit"} {
			query[key] = cmd.Fields[key]
		}
	}
	parts := strings.Split(route.path, "/")
	var names, values []string
	for i, part := range parts {
		if !strings.HasPrefix(part, ":") {
			continue
		}
		id := cmd.TaskID
		switch part {
		case ":executionID":
			id = cmd.ExecID
		case ":inputId":
			id = cmd.InputID
		case ":instanceId":
			id = cmd.InstanceID
		}
		if id == "" || len(id) > 512 || strings.ContainsAny(id, "/\\?#%\x00") || id == "." || id == ".." {
			return bad
		}
		names = append(names, part[1:])
		values = append(values, id)
		parts[i] = id
	}
	r := &http.Request{Method: route.method, URL: &url.URL{Path: strings.Join(parts, "/"), RawQuery: query.Encode()}, Host: session.Host, RemoteAddr: session.RemoteAddr, TLS: session.TLS, Header: http.Header{}, Body: http.NoBody}
	r.RequestURI = r.URL.RequestURI()
	r.Header.Set("Accept", "application/json")
	if cmd.Mode == "git_save" {
		body := cmd.Fields.Get("preferences")
		r.Body = io.NopCloser(strings.NewReader(body))
		r.ContentLength = int64(len(body))
		r.Header.Set("Content-Type", "application/json")
	} else if route.method != "GET" {
		r.PostForm = cmd.Fields
		r.Form = url.Values{}
		for k, v := range cmd.Fields {
			r.Form[k] = v
		}
		for k, v := range query {
			r.Form[k] = v
		}
		r.Header.Set("HX-Request", "true")
		r.Header.Set("HX-Target", "kanban-board")
		r.Header.Set("X-OpenVibely-Live-Board", "1")
		r.Header.Set("X-OpenVibely-Live-Save", "chat")
		r.Header.Set("X-OpenVibely-Live-Queue", cmd.TaskID)
	}
	out := &uiOutput{headers: http.Header{}, status: 200}
	if route.method != http.MethodGet {
		ctx = models.WithUserAction(ctx)
	}
	c := e.NewContext(r.WithContext(ctx), out)
	c.SetPath(route.path)
	c.SetParamNames(names...)
	c.SetParamValues(values...)
	c.Set("auth_user", user)
	c.Set("liveUI", true)
	err := route.handle(c)
	result.Status = out.status
	if err != nil {
		result.Status = 500
		var he *echo.HTTPError
		if errors.As(actionHTTPError(err), &he) {
			result.Status = he.Code
			result.Message, _ = he.Message.(string)
		}
	} else if out.Len() > 0 {
		if !json.Valid(out.Bytes()) {
			// A 409 means steering was rejected and permits a normal send.
			// Never infer it from an unrecognized response after a write.
			if result.Status < 400 {
				result.Status = 502
			}
			result.Message = "View changed. Refresh to check the result."
		} else {
			result.Value = out.Bytes()
		}
	}
	if result.Status >= 400 && result.Message == "" {
		result.Message = http.StatusText(result.Status)
	}
	for _, key := range []string{"HX-Trigger", "HX-Redirect", "X-OpenVibely-Permission-Denied", "X-OpenVibely-Can-Manage-Updates", "X-OpenVibely-Queued", "X-OpenVibely-Accepted", "X-OpenVibely-Queue-Resync", "X-Task-Model-Save-Failed", "X-Task-Location", "X-Task-Location-Source", "X-Task-Handoff-Project"} {
		if value := out.headers.Get(key); value != "" {
			if result.Headers == nil {
				result.Headers = map[string]string{}
			}
			result.Headers[key] = value
		}
	}
	return result
}
