package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/taskmention"
)

// Share one fresh project lookup between the cache check and the actual search.
func (h *Handler) withTaskDiscoveryScope(ctx context.Context, projectID string) context.Context {
	ctx = withProjectLookups(h.projectRuntimePrincipalContext(ctx))
	ids := []string{remote.SessionOwner(ctx), projectID}
	for _, peer := range h.taskPeerProjects(ctx, projectID) {
		ids = append(ids, peer.ProjectID)
	}
	return chatcontrol.WithDiscoveryScope(ctx, ids)
}

// Use the same one-copy-per-machine rule as the mention picker. A connected
// server alone is never sufficient authority to address an arbitrary task.
func (h *Handler) taskPeerProjects(ctx context.Context, project string) []service.TaskDiscoveryPeer {
	if project == "" || models.IsAggregateProject(project) || h.remoteHub() == nil || h.projectSvc == nil {
		return nil
	}
	if _, remote := remoteid.ServerOf(project); remote {
		return nil
	}
	servers := h.remoteServerGroups(ctx)
	if len(servers) == 0 {
		return nil
	}
	for _, group := range h.repoGroups(ctx, servers) {
		if !sharedHasMember(&group, project) {
			continue
		}
		names := make(map[string]string, len(servers))
		for _, server := range servers {
			names[server.ID] = server.Name
		}
		var peers []service.TaskDiscoveryPeer
		for _, id := range group.MachineProjectIDs() {
			if server, ok := remoteid.ServerOf(id); ok {
				peers = append(peers, service.TaskDiscoveryPeer{ProjectID: id, Machine: names[server]})
			}
		}
		return peers
	}
	return nil
}

// The executor and handler authorize independently before routing the same
// tool call. Share only its validated target, never a whole conversation's cache.
type peerTaskLookupKey struct{}

type peerTaskLookup struct {
	user, project string
	task          *models.Task
}

func (h *Handler) runtimePeerTask(ctx context.Context, project, id string) (*models.Task, error) {
	lookup, _ := ctx.Value(peerTaskLookupKey{}).(*peerTaskLookup)
	if lookup == nil || lookup.project != project || lookup.user != remote.SessionOwner(ctx) {
		return h.peerTask(ctx, project, id)
	}
	if lookup.task != nil && lookup.task.ID == id {
		return lookup.task, nil
	}
	task, err := h.peerTask(ctx, project, id)
	if err == nil && lookup.task == nil {
		lookup.task = task
	}
	return task, err
}

func (h *Handler) peerTask(ctx context.Context, project, id string) (*models.Task, error) {
	server, raw, ok := remoteid.Split(id)
	if ok && remoteid.IsEntityID(raw) {
		for _, peer := range h.taskPeerProjects(ctx, project) {
			copyID := peer.ProjectID
			if owner, _ := remoteid.ServerOf(copyID); owner != server {
				continue
			}
			task, err := h.taskRepo.GetByIDForProject(ctx, copyID, id)
			if err == nil && task != nil && task.ID == id && task.ProjectID == copyID && task.Category != models.CategoryChat && task.Category != models.CategoryPageChat {
				return task, nil
			}
			break
		}
	}
	return nil, fmt.Errorf("remote task unavailable in this project; check the computer connection and permissions")
}

func peerTaskTool(name string) bool {
	switch name {
	case "view_task_thread", "view_swarm", "edit_task", "execute_tasks", "send_to_task":
		return true
	}
	return false
}

func (h *Handler) routeInitialTaskPeers(task models.Task, handlers map[string]chatcontrol.RuntimeActionHandler) {
	params := streamingResponseParams{ProjectID: task.ProjectID, TaskID: task.ID, IsTaskFollowup: true}
	h.installPeerTaskTools(params, nil, chatcontrol.SurfaceWeb, handlers)
}

// Existing task/exec stores route reads using qualified IDs. Writes must run
// on the owning server so its queue, workers and authorization stay in charge.
func (h *Handler) installPeerTaskTools(params streamingResponseParams, collector *chatActionSummaryCollector, surface chatcontrol.Surface, handlers map[string]chatcontrol.RuntimeActionHandler) {
	if _, remote := remoteid.ServerOf(params.ProjectID); remote {
		return // This runtime already targets a specific computer.
	}
	if (surface != chatcontrol.SurfaceWeb && surface != chatcontrol.SurfaceAPI) || h.remoteHub() == nil {
		return
	}
	handlers["list_tasks"] = func(ctx context.Context, input json.RawMessage) (string, error) {
		return service.ListTasksAcrossCopies(ctx, h.taskRepo, params.ProjectID, h.taskPeerProjects(ctx, params.ProjectID), input)
	}
	for name, local := range handlers {
		if !peerTaskTool(name) {
			continue
		}
		handlers[name] = func(ctx context.Context, input json.RawMessage) (string, error) {
			var target struct {
				TaskID string `json:"task_id"`
				ID     string `json:"id"`
			}
			if err := chatcontrol.DecodeRuntimeToolInput(input, &target); err != nil {
				return "", err
			}
			field, id := "task_id", target.TaskID
			if name == "edit_task" {
				field, id = "id", target.ID
			}
			id = strings.TrimSpace(id)
			server, raw, ok := remoteid.Split(id)
			if !ok {
				return local(ctx, input)
			}
			task, err := h.runtimePeerTask(ctx, params.ProjectID, id)
			if err != nil {
				return "", err
			}
			switch name {
			case "view_task_thread":
				var req service.ViewThreadRequest
				if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
					return "", err
				}
				_, source, _ := remoteid.Split(task.ProjectID)
				rewrite := h.remapThreadMentions(ctx, source, params.ProjectID, "")
				return h.readTaskThread(ctx, task, req, func(text string) string {
					return taskmention.Prompt(rewrite(text))
				})
			case "view_swarm":
				scoped := params
				scoped.ProjectID = task.ProjectID
				return h.executeViewSwarmTool(ctx, scoped, input)
			case "send_to_task":
				var send service.SendToTaskRequest
				if err := chatcontrol.DecodeRuntimeToolInput(input, &send); err != nil {
					return "", err
				}
				if err := h.rejectStaleLifecycleSendToTask(ctx); err != nil {
					return "", err
				}
				if err := h.rejectCancelledLifecycleSendToTask(ctx, id); err != nil {
					return "", err
				}
			}
			var fields map[string]json.RawMessage
			if err := chatcontrol.DecodeRuntimeToolInput(input, &fields); err != nil {
				return "", err
			}
			fields[field], _ = json.Marshal(raw)
			if name == "edit_task" {
				if err := normalizeTaskServerModelIDs(fields, server); err != nil {
					return "", err
				}
			}
			if name == "edit_task" || name == "send_to_task" {
				key := "message"
				if name == "edit_task" {
					key = "prompt"
				}
				if value, ok := fields[key]; ok {
					var text string
					if err := json.Unmarshal(value, &text); err != nil {
						return "", err
					}
					text, err = h.peerWriteMentions(ctx, params.ProjectID, task.ProjectID, text)
					if err != nil {
						return "", err
					}
					fields[key], _ = json.Marshal(text)
				}
			}
			forwarded, err := json.Marshal(fields)
			if err != nil {
				return "", err
			}
			var result peerTaskResult
			_, err = h.remoteAct(ctx, id, "task.tool_write", peerTaskWrite{TaskRef: TaskRef{ProjectID: task.ProjectID, TaskID: id}, Name: name, Input: forwarded}, &result)
			if err != nil {
				return "", err
			}
			if name == "send_to_task" {
				if result.Summary != "" {
					// Mailbox receipts arrive as raw JSON with the peer-local task ID.
					var receipt map[string]json.RawMessage
					if err := json.Unmarshal([]byte(result.Summary), &receipt); err != nil || receipt == nil {
						return "", fmt.Errorf("invalid remote mailbox receipt")
					}
					receipt["task_id"], _ = json.Marshal(id)
					out, err := json.Marshal(receipt)
					return string(out), err
				}
				return taskDeliveryResult(id, result)
			}
			summary := strings.ReplaceAll(result.Summary, "[TASK_EDITED:"+raw+"]", "[TASK_EDITED:"+id+"]")
			summary = strings.ReplaceAll(summary, "[TASK_ID:"+raw+"]", "[TASK_ID:"+id+"]")
			if name == "execute_tasks" {
				summary = strings.Replace(summary, "task_id="+raw, "task_id="+id, 1)
			}
			if name == "edit_task" && collector != nil {
				collector.addEdited(summary)
			}
			return summary, nil
		}
	}
}

type peerTaskWrite struct {
	TaskRef
	Name  string
	Input json.RawMessage `remote:"raw"`
}
type peerTaskResult struct {
	Summary            string `remote:"raw"`
	QueuedID           string
	SteeringID         string
	StartedExecutionID string
	StartupStatus      string
	StartupError       string `remote:"raw"`
}

func init() {
	registerAction("task.tool_write", func(h *Handler, ctx context.Context, a peerTaskWrite) (string, authz.Permission, error) {
		if a.Name != "edit_task" && a.Name != "execute_tasks" && a.Name != "send_to_task" {
			return "", "", authz.ErrDenied
		}
		if _, remote := remoteid.ServerOf(a.ProjectID); remote || !remoteid.IsEntityID(a.TaskID) || a.ProjectID == "" || models.IsAggregateProject(a.ProjectID) {
			return "", "", authz.ErrDenied
		}
		return a.TaskRef.owner(h, ctx)
	}, runPeerTaskWrite)
}
func runPeerTaskWrite(h *Handler, ctx context.Context, a peerTaskWrite) (peerTaskResult, error) {
	var result peerTaskResult
	if h.localServicesAllowed != nil && !h.localServicesAllowed() {
		return result, fmt.Errorf("local services disabled on destination")
	}
	if h.projectAccessSvc != nil {
		if err := h.requireProjectRuntimeAction(ctx, a.ProjectID, a.Name, authz.Edit, a.Input); err != nil {
			return result, err
		}
	}
	task, err := h.taskRepo.GetThreadRenderMetadata(ctx, a.TaskID)
	if err != nil || task == nil || task.ProjectID != a.ProjectID || task.Category == models.CategoryChat || task.Category == models.CategoryPageChat {
		return result, authz.ErrDenied
	}
	switch a.Name {
	case "edit_task":
		var req service.TaskEditRequest
		if err := chatcontrol.DecodeRuntimeToolInput(a.Input, &req); err != nil {
			return result, err
		}
		if req.ID != a.TaskID {
			return result, authz.ErrDenied
		}
		if len(req.Attachments) != 0 {
			return result, fmt.Errorf("remote edits cannot attach file paths")
		}
		req.Prompt, err = h.canonicalTaskMentions(ctx, a.ProjectID, req.Prompt)
		if err != nil {
			return result, err
		}
		result.Summary = strings.TrimSpace(h.executeChatTaskEditRequests(ctx, "", a.ProjectID, []service.TaskEditRequest{req}))
		if !strings.Contains(result.Summary, "[TASK_EDITED:") {
			return result, fmt.Errorf("edit_task: %s", result.Summary)
		}
	case "execute_tasks":
		var req service.TaskExecutionRequest
		if err := chatcontrol.DecodeRuntimeToolInput(a.Input, &req); err != nil {
			return result, err
		}
		if req.TaskID != a.TaskID || len(req.Tags) > 0 || req.MinPriority != 0 || req.Title != "" || req.IncludeCompleted {
			return result, fmt.Errorf("remote execution requires only an exact task ID")
		}
		result.Summary = strings.TrimSpace(h.executeChatTaskExecutionRequests(ctx, "", a.ProjectID, []service.TaskExecutionRequest{req}))
	case "send_to_task":
		var req service.SendToTaskRequest
		if err := chatcontrol.DecodeRuntimeToolInput(a.Input, &req); err != nil {
			return result, err
		}
		if req.TaskID != a.TaskID {
			return result, authz.ErrDenied
		}
		message, err := h.canonicalTaskMentions(ctx, a.ProjectID, req.Message)
		if err != nil {
			return result, err
		}
		origin, agent := sanitizeSendToTaskLineage(ctx, req.Origin, req.OriginAgent, streamingResponseParams{ProjectID: a.ProjectID})
		if req.Mode == service.DeliveryMessage {
			result.Summary, err = service.PostTaskMessage(ctx, h.taskRepo, a.ProjectID, a.TaskID, "", message)
			return result, err
		}
		req.Message = message
		sent, err := h.deliverTaskMessage(ctx, a.TaskID, req, origin, agent, service.ChannelReplyContext{})
		if err != nil {
			return result, err
		}
		result = h.taskMessageReceipt(ctx, sent)
	default:
		return result, authz.ErrDenied
	}
	return result, nil
}
