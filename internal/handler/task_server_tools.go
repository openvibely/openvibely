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
)

type taskServerChoice struct {
	ServerID  string            `json:"server_id"`
	Name      string            `json:"name"`
	ProjectID string            `json:"project_id"`
	Models    []taskServerModel `json:"models"`
	Agents    []taskServerModel `json:"agents"`
}

type taskServerModel struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// Only copies of the caller's repository are destinations, not arbitrary projects.
func (h *Handler) taskServerChoices(ctx context.Context, projectID string) []taskServerChoice {
	choices := []taskServerChoice{}
	add := func(id, name string) {
		server, remoteOwner := remoteid.ServerOf(id)
		if !remoteOwner {
			server = "local"
			name = "Local"
			if h.localServicesAllowed != nil && !h.localServicesAllowed() {
				return
			}
		}
		choices = append(choices, taskServerChoice{ServerID: server, Name: name, ProjectID: id})
	}
	servers := h.remoteServerGroups(ctx)
	for _, group := range h.repoGroups(ctx, servers) {
		if group.ID != projectID && !sharedHasMember(&group, projectID) {
			continue
		}
		for _, member := range group.Members {
			add(member.ID, member.Machine)
		}
		return choices
	}
	if projectID != "" && !models.IsAggregateProject(projectID) {
		if serverID, ok := remoteid.ServerOf(projectID); !ok {
			add(projectID, "Local")
		} else {
			// The connected server catalog contains only accessible projects.
			// A project without repository metadata still has its own destination.
			for _, server := range servers {
				if server.ID != serverID {
					continue
				}
				for _, project := range server.Projects {
					if project.ID == projectID {
						add(projectID, server.Name)
						return choices
					}
				}
			}
		}
	}
	return choices
}

type taskToolCreateArgs struct {
	ProjectID string
	Swarm     bool
	Input     json.RawMessage `remote:"raw"`
}
type taskToolCreateResult struct {
	Summary string `remote:"raw"`
	IDs     []string
}

// Run the canonical tool creation service on the owner, including model and Agent resolution.
var actTaskToolCreate = defineAction("task.tool_create", func(h *Handler, ctx context.Context, a taskToolCreateArgs) (string, authz.Permission, error) {
	return editProject(h, ctx, a.ProjectID)
}, func(h *Handler, ctx context.Context, a taskToolCreateArgs) (taskToolCreateResult, error) {
	var result taskToolCreateResult
	name := "create_task"
	if a.Swarm {
		name = "create_swarm_task"
	}
	if h.projectAccessSvc != nil {
		if err := h.requireProjectRuntimeAction(ctx, a.ProjectID, name, authz.Edit, a.Input); err != nil {
			return result, err
		}
	}
	if h.localServicesAllowed != nil && !h.localServicesAllowed() {
		return result, fmt.Errorf("Local services are disabled on the destination")
	}
	if a.Swarm {
		var input service.SwarmTaskRuntimeInput
		if err := chatcontrol.DecodeRuntimeToolInput(a.Input, &input); err != nil {
			return result, err
		}
		task, summary, err := service.ExecuteCreateSwarmTaskRuntime(ctx, service.CreateSwarmTaskRuntimeOptions{ProjectID: a.ProjectID, Input: input, TaskSvc: h.taskSvc, SwarmSvc: h.swarmSvc})
		result.Summary = summary
		if task != nil {
			result.IDs = append(result.IDs, task.ID)
		}
		return result, err
	}
	summary, tasks, err := service.ExecuteCreateTaskRuntimeAction(ctx, a.Input, service.RuntimeTaskCreationOptions{ProjectID: a.ProjectID, TaskSvc: h.taskSvc, LLMConfigRepo: h.llmConfigRepo, RequireCreated: true})
	result.Summary = summary
	for _, task := range tasks {
		result.IDs = append(result.IDs, task.ID)
	}
	return result, err
})

func (h *Handler) installTaskServerTools(params streamingResponseParams, collector *chatActionSummaryCollector, surface chatcontrol.Surface, handlers map[string]chatcontrol.RuntimeActionHandler) {
	handlers["list_task_servers"] = func(ctx context.Context, _ json.RawMessage) (string, error) {
		choices := h.taskServerChoices(ctx, params.ProjectID)
		for i := range choices {
			server := choices[i].ServerID
			if server == "local" {
				server = ""
			}
			modelCtx := remote.WithServer(ctx, server)
			if h.llmConfigRepo != nil {
				configs, err := h.llmConfigRepo.ListTaskCreationSelectionOptions(modelCtx)
				if err != nil {
					return "", err
				}
				for _, config := range service.SupportedSelectionConfigs(configs) {
					choices[i].Models = append(choices[i].Models, taskServerModel{config.ID, config.Name})
				}
			}
			if h.agentRepo != nil {
				agents, err := h.agentRepo.ListPickerOptionsForProject(modelCtx, choices[i].ProjectID)
				if err != nil {
					return "", err
				}
				for _, agent := range agents {
					choices[i].Agents = append(choices[i].Agents, taskServerModel{agent.ID, agent.Name})
				}
			}
		}
		data, err := json.Marshal(choices)
		return string(data), err
	}
	for _, name := range []string{"create_task", "create_swarm_task"} {
		original := handlers[name]
		handlers[name] = func(ctx context.Context, input json.RawMessage) (string, error) {
			var fields map[string]json.RawMessage
			if err := chatcontrol.DecodeRuntimeToolInput(input, &fields); err != nil {
				return "", err
			}
			var server string
			if value, ok := fields["server_id"]; ok {
				if err := json.Unmarshal(value, &server); err != nil {
					return "", err
				}
				delete(fields, "server_id")
			}
			server = strings.TrimSpace(server)
			destination := params.ProjectID
			if server != "" {
				if (surface != chatcontrol.SurfaceWeb && surface != chatcontrol.SurfaceAPI) || params.AutomationContext != nil {
					return "", fmt.Errorf("server selection is only available in interactive web/API conversations")
				}
				destination = ""
				for _, choice := range h.taskServerChoices(ctx, params.ProjectID) {
					if choice.ServerID == server {
						if destination != "" {
							return "", fmt.Errorf("server has multiple copies of this project; select a specific project first")
						}
						destination = choice.ProjectID
					}
				}
				if destination == "" {
					return "", fmt.Errorf("server unavailable or has no accessible copy of this project; use list_task_servers")
				}
			}
			owner, isRemote := remoteid.ServerOf(destination)
			if !isRemote && destination == params.ProjectID {
				forwarded, err := json.Marshal(fields)
				if err != nil {
					return "", err
				}
				return original(ctx, forwarded)
			}
			if params.AutomationContext != nil {
				return "", fmt.Errorf("automation task creation must stay on its owning server")
			}
			// Never silently drop inherited attachments when crossing a server boundary.
			if params.ExecID != "" {
				attachments, err := h.listMessageAttachments(ctx, params.ExecID)
				if err != nil {
					return "", err
				}
				if len(attachments) != 0 {
					return "", fmt.Errorf("cross-server task tools cannot yet copy conversation attachments; use the composer to transfer them")
				}
			}
			// JSON is raw on the wire: strip only typed model/Agent IDs, never prompts or titles.
			if err := normalizeTaskServerModelIDs(fields, owner); err != nil {
				return "", err
			}

			if _, ok := fields["source_github_issue_number"]; ok {
				return "", fmt.Errorf("cross-server creation cannot carry source GitHub inbox provenance")
			}
			delete(fields, "project_id")
			forwarded, err := json.Marshal(fields)
			if err != nil {
				return "", err
			}
			ctx = remote.WithServer(ctx, "")
			result, err := actTaskToolCreate(h, ctx, taskToolCreateArgs{ProjectID: destination, Swarm: name == "create_swarm_task", Input: forwarded})
			if err != nil {
				return "", err
			}
			if isRemote {
				for _, id := range result.IDs {
					result.Summary = strings.ReplaceAll(result.Summary, "[TASK_ID:"+remoteid.Strip(owner, id)+"]", "[TASK_ID:"+remoteid.ID(owner, remoteid.Strip(owner, id))+"]")
				}
			}
			if collector != nil {
				collector.addCreated(result.Summary)
			}
			return result.Summary, nil
		}
	}
}

// Only declared ID slots are normalized. Prompt, goal and chain instructions are opaque.
func normalizeTaskServerModelIDs(fields map[string]json.RawMessage, owner string) error {
	for _, key := range []string{"agent_id", "agent_config_id", "agent_definition_id", "child_agent_id"} {
		if value, ok := fields[key]; ok {
			var id string
			if err := json.Unmarshal(value, &id); err != nil {
				return err
			}
			if sid, remoteID := remoteid.ServerOf(id); remoteID {
				if sid != owner {
					return fmt.Errorf("%s belongs to a different server", key)
				}
				fields[key], _ = json.Marshal(remoteid.Strip(owner, id))
			}
		}
	}
	for _, key := range []string{"chain", "child_chain_config"} {
		if value, ok := fields[key]; ok && string(value) != "null" {
			var child map[string]json.RawMessage
			if err := json.Unmarshal(value, &child); err != nil {
				return err
			}
			if err := normalizeTaskServerModelIDs(child, owner); err != nil {
				return err
			}
			fields[key], _ = json.Marshal(child)
		}
	}
	return nil
}
