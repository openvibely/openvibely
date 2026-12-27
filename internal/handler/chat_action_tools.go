package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/lifecycle"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/pageplugins"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/update"
)

func supportsChatActionTools(agent models.LLMConfig) bool {
	return service.SupportsRuntimeChatActionTools(context.Background(), nil, agent)
}

func (h *Handler) supportsChatActionTools(ctx context.Context, agent models.LLMConfig) bool {
	if h == nil {
		return false
	}
	return service.SupportsRuntimeChatActionTools(ctx, h.llmConfigRepo, agent)
}

type chatActionSummaryCollector struct {
	createdLines []string
	editedLines  []string
}

type systemUpdateStatusToolResponse struct {
	OK                 bool                         `json:"ok"`
	Applicable         bool                         `json:"applicable"`
	Message            string                       `json:"message"`
	State              string                       `json:"state,omitempty"`
	CurrentVersion     string                       `json:"current_version,omitempty"`
	TargetVersion      string                       `json:"target_version,omitempty"`
	Distribution       string                       `json:"distribution,omitempty"`
	Channel            string                       `json:"channel,omitempty"`
	ReleaseNotesURL    string                       `json:"release_notes_url,omitempty"`
	ApplySupported     bool                         `json:"apply_supported"`
	UpdateAction       string                       `json:"update_action,omitempty"`
	Manual             bool                         `json:"manual"`
	Staged             bool                         `json:"staged"`
	Drain              systemUpdateDrainToolSummary `json:"drain"`
	ConfigurationError string                       `json:"configuration_error,omitempty"`
	Error              string                       `json:"error,omitempty"`
}

type systemUpdateDrainToolSummary struct {
	State                string `json:"state,omitempty"`
	TaskExecutions       int    `json:"task_executions"`
	ChatExecutions       int    `json:"chat_executions"`
	AutomationActivities int    `json:"automation_activities"`
	ActiveTotal          int    `json:"active_total"`
	QueuedTotal          int    `json:"queued_total"`
	ExpiresAt            string `json:"expires_at,omitempty"`
}

func newChatActionSummaryCollector() *chatActionSummaryCollector {
	return &chatActionSummaryCollector{
		createdLines: []string{},
		editedLines:  []string{},
	}
}

func (h *Handler) executeViewSystemUpdate(_ context.Context) (string, error) {
	if h == nil || h.updateCoordinator == nil || !h.updateCoordinator.Visible() {
		return marshalSystemUpdateStatus(systemUpdateStatusToolResponse{
			OK:         true,
			Applicable: false,
			Message:    "System update status is not currently visible or applicable for this installation.",
		})
	}
	snapshot := h.updateCoordinator.Snapshot()
	return marshalSystemUpdateStatus(systemUpdateStatusFromSnapshot(snapshot))
}

func systemUpdateStatusFromSnapshot(snapshot update.CoordinatorSnapshot) systemUpdateStatusToolResponse {
	response := systemUpdateStatusToolResponse{
		OK:                 true,
		Applicable:         true,
		Message:            systemUpdateStatusMessage(snapshot),
		State:              snapshot.State,
		CurrentVersion:     snapshot.CurrentVersion,
		Distribution:       snapshot.Distribution,
		Channel:            snapshot.Channel,
		Manual:             snapshot.Manual,
		Staged:             snapshot.Staged,
		ConfigurationError: snapshot.ConfigurationError,
		Error:              snapshot.Error,
		Drain: systemUpdateDrainToolSummary{
			State:                snapshot.Drain.State,
			TaskExecutions:       snapshot.Drain.Active.TaskExecutions,
			ChatExecutions:       snapshot.Drain.Active.ChatExecutions,
			AutomationActivities: snapshot.Drain.Active.AutomationActivities,
			ActiveTotal:          snapshot.Drain.Active.Total(),
			QueuedTotal:          snapshot.Drain.QueuedTotal,
		},
	}
	if !snapshot.Drain.ExpiresAt.IsZero() {
		response.Drain.ExpiresAt = snapshot.Drain.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if snapshot.Release != nil {
		response.TargetVersion = snapshot.Release.Metadata.Version
		response.ReleaseNotesURL = snapshot.Release.Metadata.ReleaseNotesURL
		response.ApplySupported = snapshot.Release.ApplySupported
		response.UpdateAction = snapshot.Release.Action
	}
	return response
}

func systemUpdateStatusMessage(snapshot update.CoordinatorSnapshot) string {
	target := ""
	if snapshot.Release != nil {
		target = strings.TrimSpace(snapshot.Release.Metadata.Version)
	}
	switch snapshot.State {
	case update.StateAvailable:
		if target != "" {
			return fmt.Sprintf("Update %s is available.", target)
		}
		return "A system update is available."
	case update.StateWaitingForIdle:
		return "OpenVibely is waiting for active work to finish before applying the update."
	case update.StateReady:
		return "OpenVibely is ready for the next update step."
	case update.StateApplying, update.StateRestarting, update.StateValidating, update.StateRollingBack:
		return fmt.Sprintf("System update is in progress: %s.", snapshot.State)
	case update.StateFailed:
		return "System update failed."
	case update.StateSucceeded:
		return "System update succeeded."
	case update.StateRolledBack:
		return "System update rolled back."
	case update.StateChecking:
		return "OpenVibely is checking for system updates."
	case update.StateIdle:
		return "No actionable system update is currently visible."
	default:
		if strings.TrimSpace(snapshot.State) != "" {
			return fmt.Sprintf("System update state is %s.", snapshot.State)
		}
		return "System update status is available."
	}
}

func marshalSystemUpdateStatus(response systemUpdateStatusToolResponse) (string, error) {
	b, err := json.Marshal(response)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

func (c *chatActionSummaryCollector) addCreated(summary string) {
	c.addMarkerLines(summary, "[TASK_ID:", &c.createdLines)
}

func (c *chatActionSummaryCollector) addEdited(summary string) {
	c.addMarkerLines(summary, "[TASK_EDITED:", &c.editedLines)
}

func (c *chatActionSummaryCollector) addMarkerLines(summary, marker string, target *[]string) {
	if c == nil || summary == "" || marker == "" {
		return
	}
	for _, raw := range strings.Split(summary, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || !strings.Contains(line, marker) {
			continue
		}
		if !strings.HasPrefix(line, "- ") {
			line = "- " + line
		}
		if containsSummaryLine(*target, line) {
			continue
		}
		*target = append(*target, line)
	}
}

func containsSummaryLine(items []string, target string) bool {
	for _, item := range items {
		if item == target {
			return true
		}
	}
	return false
}

func isChannelActionSurface(surface chatcontrol.Surface) bool {
	switch surface {
	case chatcontrol.SurfaceSlack, chatcontrol.SurfaceTelegram, chatcontrol.SurfaceDiscord, chatcontrol.SurfaceEmail, chatcontrol.SurfaceX:
		return true
	default:
		return false
	}
}

func (h *Handler) executeCreateSwarmTaskTool(ctx context.Context, params streamingResponseParams, input json.RawMessage, collector *chatActionSummaryCollector) (string, error) {
	var req service.SwarmTaskRuntimeInput
	if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
		return "", err
	}
	projectID := strings.TrimSpace(params.ProjectID)
	if !isChannelActionSurface(params.Surface) {
		if override := strings.TrimSpace(req.ProjectID); override != "" {
			projectID = override
		}
	}
	if projectID == "" {
		return "", fmt.Errorf("create_swarm_task: no current project")
	}
	_, summary, err := service.ExecuteCreateSwarmTaskRuntime(ctx, service.CreateSwarmTaskRuntimeOptions{ProjectID: projectID, Input: req, SwarmSvc: h.swarmSvc, TaskSvc: h.taskSvc})
	if err != nil {
		return "", err
	}
	if collector != nil {
		collector.addCreated(summary)
	}
	return summary, nil
}

// chatActionExecutor returns a RuntimeToolExecutor that uses the canonical
// chatcontrol execution engine with a surface-aware action handler map.
func (h *Handler) chatActionExecutor(params streamingResponseParams, collector *chatActionSummaryCollector, mode models.ChatMode, surface chatcontrol.Surface) llmcontracts.RuntimeToolExecutor {
	handlers := h.projectSelectedChatHandlers(params, collector, mode, surface)
	return h.authorizeSelectedProjectRuntimeExecutor(params, surface, chatcontrol.BuildRuntimeToolExecutor(mode, surface, handlers))
}

func (h *Handler) runtimeAgentMaterializationProjectRoot(ctx context.Context, projectID string, agent *models.Agent) string {
	pid := strings.TrimSpace(projectID)
	if agent != nil && strings.TrimSpace(agent.ProjectID) != "" {
		pid = strings.TrimSpace(agent.ProjectID)
	}
	if agent != nil && agent.Scope == models.AgentScopeProject && pid != "" && h.projectRepo != nil {
		return service.ProjectSkillRootForResolver(ctx, h.projectRepo, pid)
	}
	return ""
}

func (h *Handler) materializeRuntimeAgentFromChat(ctx context.Context, projectID string, agent *models.Agent) error {
	if h == nil || agent == nil || h.agentSkillRoot == "" {
		return nil
	}
	pid := strings.TrimSpace(projectID)
	if strings.TrimSpace(agent.ProjectID) != "" {
		pid = strings.TrimSpace(agent.ProjectID)
	}
	projectRoot := h.runtimeAgentMaterializationProjectRoot(ctx, projectID, agent)
	target := "/agents"
	if pid != "" {
		target += "?project_id=" + url.QueryEscape(pid)
	}
	req := httptest.NewRequest(http.MethodPost, target, nil).WithContext(ctx)
	rec := httptest.NewRecorder()
	c := echo.New().NewContext(req, rec)
	return h.materializeAgentToDisk(c, agent, projectRoot)
}

func (h *Handler) cleanupRuntimeAgentMaterializationFromChat(ctx context.Context, projectID string, agent *models.Agent) error {
	if h == nil || agent == nil || h.agentSkillRoot == "" {
		return nil
	}
	return cleanupCreatedAgentMaterialization(ctx, agent, h.runtimeAgentMaterializationProjectRoot(ctx, projectID, agent), h.agentSkillRoot)
}

func (h *Handler) chatActionHandlers(params streamingResponseParams, collector *chatActionSummaryCollector, mode models.ChatMode, surface chatcontrol.Surface) map[string]chatcontrol.RuntimeActionHandler {
	alertHandlers := service.BuildAlertRuntimeActionHandlers(service.AlertRuntimeOptions{
		ProjectID: params.ProjectID, CallerTaskID: params.TaskID, Source: "agent", AlertSvc: h.alertSvc, TaskRepo: h.taskRepo,
	})
	goalHandlers := h.taskGoalActionHandlers(params)
	handlers := map[string]chatcontrol.RuntimeActionHandler{
		"get_custom_page_status": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.customPageStatusTool(ctx, params, input)
		},
		"get_custom_page_guide": func(ctx context.Context, input json.RawMessage) (string, error) {
			return pageplugins.AuthoringGuide, nil
		},
		"publish_custom_page": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.publishCustomPageTool(ctx, params, input)
		},
		"request_user_input": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeRequestUserInputTool(ctx, params, input)
		},
		"list_automations": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeListAutomationsTool(ctx, params, input)
		},
		"get_automation": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGetAutomationTool(ctx, params, input)
		},
		"preview_automation_description": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeAutomationPreviewAction(ctx, params, input)
		},
		"save_automation": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeAutomationSaveAction(ctx, params, input)
		},
		"update_automation_template": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeUpdateAutomationTemplateTool(ctx, params, input)
		},
		"run_automation_now": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeRunAutomationNowTool(ctx, params, input)
		},
		"pause_automation": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executePauseAutomationTool(ctx, params, input)
		},
		"resume_automation": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeResumeAutomationTool(ctx, params, input)
		},
		"delete_automation": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeDeleteAutomationTool(ctx, params, input)
		},
		"create_swarm_task": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeCreateSwarmTaskTool(ctx, params, input, collector)
		},
		"create_task": func(ctx context.Context, input json.RawMessage) (string, error) {
			if strings.TrimSpace(params.ProjectID) == "" {
				return "", fmt.Errorf("create_task: no current project — cannot create task without a project context")
			}

			out, _, err := service.ExecuteCreateTaskRuntimeAction(ctx, input, service.RuntimeTaskCreationOptions{
				ProjectID:     params.ProjectID,
				TaskSvc:       h.taskSvc,
				LLMConfigRepo: h.llmConfigRepo,
				CreateTask: func(ctx context.Context, req service.TaskCreationRequest, agents []models.LLMConfig) ([]models.Task, string, bool, error) {
					summary, _ := h.executeChatTaskCreationRequests(ctx, params.ExecID, params.ProjectID, []service.TaskCreationRequest{req}, agents, params.ChannelReply)
					return nil, summary, true, nil
				},
				VerifyCreated: func(ctx context.Context, summary string, _ []models.Task) error {
					createdIDs := extractTaskIDsFromOutput(summary)
					if len(createdIDs) == 0 {
						return fmt.Errorf("create_task: no tasks were persisted (see summary for details)")

					}
					if h.taskRepo == nil {
						return nil
					}
					var missing []string
					for _, id := range createdIDs {
						task, getErr := h.taskRepo.GetByID(ctx, id)
						if getErr != nil || task == nil || task.ProjectID != params.ProjectID {
							missing = append(missing, id)
						}
					}
					if len(missing) > 0 {
						return fmt.Errorf("create_task: %d task(s) reported as created are not present in project %s: %s", len(missing), params.ProjectID, strings.Join(missing, ", "))
					}
					return nil
				},
				AddCreatedSummary: func(summary string) {
					if collector != nil {
						collector.addCreated(summary)
					}
				},
			})
			return out, err
		},
		"edit_task": func(ctx context.Context, input json.RawMessage) (string, error) {
			var req service.TaskEditRequest
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			if strings.TrimSpace(req.ID) == "" {
				return "", fmt.Errorf("edit_task requires id")
			}
			summary := h.executeChatTaskEditRequests(ctx, params.ExecID, params.ProjectID, []service.TaskEditRequest{req})
			trimmedSummary := strings.TrimSpace(summary)
			if strings.Contains(summary, "Failed to edit") && !strings.Contains(summary, "[TASK_EDITED:") {
				return trimmedSummary, fmt.Errorf("edit_task: no tasks were updated")
			}
			if collector != nil {
				collector.addEdited(summary)
			}
			return trimmedSummary, nil
		},
		"execute_tasks": func(ctx context.Context, input json.RawMessage) (string, error) {
			var req service.TaskExecutionRequest
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			if strings.TrimSpace(req.TaskID) == "" && strings.TrimSpace(req.Title) == "" && len(req.Tags) == 0 && req.MinPriority == 0 {
				return "", fmt.Errorf("execute_tasks requires task_id/title or tags/min_priority")
			}
			return strings.TrimSpace(h.executeChatTaskExecutionRequests(ctx, params.ExecID, params.ProjectID, []service.TaskExecutionRequest{req})), nil
		},
		"cancel_task": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeCancelTaskTool(ctx, params, input)
		},
		"list_tasks": func(ctx context.Context, input json.RawMessage) (string, error) {
			return service.ExecuteListTasksTool(ctx, h.taskRepo, params.ProjectID, input)
		},
		"view_swarm": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeViewSwarmTool(ctx, params, input)
		},
		"view_task_thread": func(ctx context.Context, input json.RawMessage) (string, error) {
			var req service.ViewThreadRequest
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			if strings.TrimSpace(req.TaskID) == "" && strings.TrimSpace(req.Title) == "" && params.IsTaskFollowup && params.TaskID != "" {
				req.TaskID = "current"
			}
			return h.executeViewTaskThreadRequest(ctx, params, req)
		},
		"send_to_task": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeSendToTaskTool(ctx, params, input)
		},
		"merge_task": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeMergeTaskTool(ctx, params, input)
		},
		"x_read": func(ctx context.Context, input json.RawMessage) (string, error) {
			return service.ExecuteXTool(ctx, h.channelMessageRouter.ForWork(params.TaskID, params.ExecID), params.ProjectID, "x_read", input)
		},
		"x_search": func(ctx context.Context, input json.RawMessage) (string, error) {
			return service.ExecuteXTool(ctx, h.channelMessageRouter.ForWork(params.TaskID, params.ExecID), params.ProjectID, "x_search", input)
		},
		"x_relationship": func(ctx context.Context, input json.RawMessage) (string, error) {
			return service.ExecuteXTool(ctx, h.channelMessageRouter.ForWork(params.TaskID, params.ExecID), params.ProjectID, "x_relationship", input)
		},
		"x_post_action": func(ctx context.Context, input json.RawMessage) (string, error) {
			return service.ExecuteXTool(ctx, h.channelMessageRouter.ForWork(params.TaskID, params.ExecID), params.ProjectID, "x_post_action", input)
		},
		"send_message": func(ctx context.Context, input json.RawMessage) (string, error) {
			if h.channelMessageRouter == nil {
				return "", fmt.Errorf("channel message router unavailable")
			}
			return service.ExecuteSendMessageTool(ctx, h.channelMessageRouter.ForWork(params.TaskID, params.ExecID).WithAuditContext(string(surface), params.RuntimeOriginAgent), params.ProjectID, input)
		},
		"github_create_issue": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubCreateIssueTool(ctx, params.ProjectID, input)
		},
		"github_get_issue": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubGetIssueTool(ctx, params.ProjectID, input)
		},
		"github_get_project_inbox": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubGetProjectInboxTool(ctx, params.ProjectID, input)
		},
		"github_is_actor_authorized": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubIsActorAuthorizedTool(ctx, input)
		},
		"github_list_my_assigned_issues": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubListMyAssignedIssuesTool(ctx, params.ProjectID, input)
		},
		"github_list_existing_automation_issues": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubListExistingAutomationIssuesTool(ctx, params.ProjectID, input)
		},
		"github_list_assigned_issues": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubListAssignedIssuesTool(ctx, params.ProjectID, input)
		},
		"github_list_assigned_issues_with_prs": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubListAssignedIssuesWithPRsTool(ctx, params.ProjectID, input)
		},
		"github_comment_on_issue": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubCommentOnIssueTool(ctx, params.ProjectID, input)
		},
		"github_add_issue_labels": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubAddIssueLabelsTool(ctx, params.ProjectID, input)
		},
		"github_close_issue": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubCloseIssueTool(ctx, params.ProjectID, input)
		},
		"github_open_pull_request": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubOpenPullRequestTool(ctx, params, input)
		},
		"github_replace_pull_request_branch": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubReplacePullRequestBranchTool(ctx, params, input)
		},
		"github_forward_pr_feedback_to_tasks": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGitHubForwardPRFeedbackToTasksTool(ctx, params.ProjectID, input)
		},
		"schedule_task": func(ctx context.Context, input json.RawMessage) (string, error) {
			var req service.ScheduleTaskRequest
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			if err := h.normalizeScheduleToolTaskReference(ctx, params, &req.TaskID, &req.Title, true); err != nil {
				return "", err
			}
			if req.Timezone == "" {
				req.Timezone = params.ScheduleTimezone
			}
			return strings.TrimSpace(h.executeChatScheduleRequests(ctx, params.ProjectID, []service.ScheduleTaskRequest{req})), nil
		},
		"delete_schedule": func(ctx context.Context, input json.RawMessage) (string, error) {
			var req service.DeleteScheduleRequest
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			if err := h.normalizeScheduleToolTaskReference(ctx, params, &req.TaskID, &req.Title, strings.TrimSpace(req.ScheduleID) == ""); err != nil {
				return "", err
			}
			return strings.TrimSpace(h.executeChatDeleteScheduleRequests(ctx, params.ProjectID, []service.DeleteScheduleRequest{req})), nil
		},
		"modify_schedule": func(ctx context.Context, input json.RawMessage) (string, error) {
			var req service.ModifyScheduleRequest
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			if err := h.normalizeScheduleToolTaskReference(ctx, params, &req.TaskID, &req.Title, strings.TrimSpace(req.ScheduleID) == ""); err != nil {
				return "", err
			}
			return strings.TrimSpace(h.executeChatModifyScheduleRequests(ctx, params.ProjectID, []service.ModifyScheduleRequest{req})), nil
		},
		"list_schedules": func(ctx context.Context, input json.RawMessage) (string, error) {
			return service.ExecuteListSchedulesTool(ctx, h.scheduleRepo, params.ProjectID, input)
		},
		"view_pulse": func(ctx context.Context, input json.RawMessage) (string, error) {
			return service.ExecuteViewPulseTool(ctx, h.upcomingSvc, params.ProjectID, input)
		},
		"list_models": func(ctx context.Context, _ json.RawMessage) (string, error) {
			return strings.TrimSpace(h.executeListModels(ctx)), nil
		},
		"get_model": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeGetModel(ctx, input), nil
		},
		"view_usage_analytics": func(ctx context.Context, input json.RawMessage) (string, error) {
			return h.executeViewUsageAnalytics(ctx, params.ProjectID, input)
		},
		"list_agents": func(ctx context.Context, _ json.RawMessage) (string, error) {
			return strings.TrimSpace(h.executeListAgents(ctx)), nil
		},
		"create_agent": func(ctx context.Context, input json.RawMessage) (string, error) {
			req, err := service.DecodeCreateAgentRuntimeInput(input)
			if err != nil {
				return "", err
			}
			out, saved, err := service.ExecuteCreateAgentRuntime(ctx, service.CreateAgentRuntimeOptions{
				ProjectID:     params.ProjectID,
				Input:         req,
				AgentRepo:     h.agentRepo,
				LLMConfigRepo: h.llmConfigRepo,
				ProjectRepo:   h.projectRepo,
				Materialize: func(ctx context.Context, agent *models.Agent) error {
					return h.materializeRuntimeAgentFromChat(ctx, params.ProjectID, agent)
				},
				CleanupMaterialization: func(ctx context.Context, agent *models.Agent) error {
					return h.cleanupRuntimeAgentMaterializationFromChat(ctx, params.ProjectID, agent)
				},
			})
			if err == nil && saved != nil {
				h.publishAgentChanges(saved)
			}
			return out, err
		},
		"update_agent": func(ctx context.Context, input json.RawMessage) (string, error) {
			req, err := service.DecodeUpdateAgentRuntimeInput(input)
			if err != nil {
				return "", err
			}
			out, saved, err := service.ExecuteUpdateAgentRuntime(ctx, service.UpdateAgentRuntimeOptions{
				ProjectID:     params.ProjectID,
				Input:         req,
				AgentRepo:     h.agentRepo,
				LLMConfigRepo: h.llmConfigRepo,
				ProjectRepo:   h.projectRepo,
				Materialize: func(ctx context.Context, agent *models.Agent) error {
					return h.materializeRuntimeAgentFromChat(ctx, params.ProjectID, agent)
				},
			})
			if err == nil && saved != nil {
				h.publishAgentChanges(saved)
			}
			return out, err
		},
		"view_settings": func(ctx context.Context, _ json.RawMessage) (string, error) {
			return strings.TrimSpace(h.executeViewSettings(ctx)), nil
		},
		"list_channels": func(ctx context.Context, _ json.RawMessage) (string, error) {
			return strings.TrimSpace(h.executeListChannels(ctx, params.ProjectID)), nil
		},
		"view_system_update": func(ctx context.Context, _ json.RawMessage) (string, error) {
			return h.executeViewSystemUpdate(ctx)
		},
		"project_info": func(ctx context.Context, _ json.RawMessage) (string, error) {
			return strings.TrimSpace(h.executeProjectInfo(ctx, params.ProjectID)), nil
		},
		"get_current_project": func(ctx context.Context, _ json.RawMessage) (string, error) {
			return h.executeGetCurrentProject(ctx, params.ProjectID), nil
		},
		"list_projects": func(ctx context.Context, _ json.RawMessage) (string, error) {
			return strings.TrimSpace(h.executeListProjects(ctx, params.ProjectID)), nil
		},
		"create_project": func(ctx context.Context, input json.RawMessage) (string, error) {
			return service.ExecuteCreateGitHubProjectRuntime(h.projectRuntimePrincipalContext(ctx), input, service.CreateGitHubProjectRuntimeOptions{
				RequireServerAdmin:         h.requireServerAdmin,
				ProjectSvc:                 h.projectSvc,
				GitHubSvc:                  h.githubSvc,
				WorkerSvc:                  h.workerSvc,
				MemorySvc:                  h.memorySvc,
				AgentLibraryMaintenanceSvc: h.agentLibraryMaintenanceSvc,
			})
		},
		"update_project_settings": func(ctx context.Context, input json.RawMessage) (string, error) {
			var dispatch func()
			if h.workerSvc != nil {
				dispatch = func() {
					h.workerSvc.ReconcilePendingTasks(ctx)
					h.workerSvc.DispatchNext()
				}
			}
			return service.ExecuteUpdateProjectSettingsRuntime(h.projectRuntimePrincipalContext(ctx), service.UpdateProjectSettingsRuntimeOptions{ProjectID: params.ProjectID,
				RequireServerAdmin: h.requireServerAdmin,
				Input:              input,
				ProjectSvc:         h.projectSvc,
				ProjectRepo:        h.projectRepo,
				LLMConfigRepo:      h.llmConfigRepo,
				WorkerSvc:          h.workerSvc,
				DispatchQueuedWork: dispatch,
			})
		},

		"list_alerts":                            alertHandlers["list_alerts"],
		"get_alert":                              alertHandlers["get_alert"],
		"list_existing_automation_notifications": alertHandlers["list_existing_automation_notifications"],
		"create_alert":                           alertHandlers["create_alert"],
		"create_notification":                    alertHandlers["create_notification"],
		"decide_alert":                           alertHandlers["decide_alert"],
		"claim_alert":                            alertHandlers["claim_alert"],
		"create_alert_implementation_task":       alertHandlers["create_alert_implementation_task"],
		"link_alert_implementation_task":         alertHandlers["link_alert_implementation_task"],
		"complete_alert_processing":              alertHandlers["complete_alert_processing"],
		"fail_alert_processing":                  alertHandlers["fail_alert_processing"],
		"release_alert_claim":                    alertHandlers["release_alert_claim"],
		"delete_alert": func(ctx context.Context, input json.RawMessage) (string, error) {
			var req service.DeleteAlertRequest
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			return strings.TrimSpace(h.executeDeleteAlertRequests(ctx, params.ProjectID, []service.DeleteAlertRequest{req})), nil
		},
		"toggle_alert": func(ctx context.Context, input json.RawMessage) (string, error) {
			var req service.ToggleAlertRequest
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			return strings.TrimSpace(h.executeToggleAlertRequests(ctx, params.ProjectID, []service.ToggleAlertRequest{req})), nil
		},
		"memory_view": func(_ context.Context, _ json.RawMessage) (string, error) {
			return "memory_view is unavailable for this turn. Only permitted handles in the current project memory index can be read.", nil
		},
		"get_chat_mode": func(_ context.Context, _ json.RawMessage) (string, error) {
			return fmt.Sprintf("Current chat mode: %s", mode), nil
		},
		"set_chat_mode": func(_ context.Context, input json.RawMessage) (string, error) {
			var req struct {
				Mode string `json:"mode"`
			}
			if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
				return "", err
			}
			newMode := models.NormalizeChatMode(req.Mode)
			return fmt.Sprintf("Chat mode set to %s. The mode change will take effect on the next message.", newMode), nil
		},
		"list_capabilities": func(ctx context.Context, _ json.RawMessage) (string, error) {
			summaries := chatcontrol.ListForContext(mode, surface)
			selectedMemoryHandles := service.SelectedMemoryHandlesFromContext(ctx)
			if params.IsTaskFollowup {
				summaries = filterTaskThreadCapabilitySummaries(summaries, params.AgentDefinition, len(selectedMemoryHandles) > 0)
				if params.Task != nil {
					policy := chatcontrol.TaskToolNames(params.Task.CreatedVia)
					defaults := chatcontrol.TaskToolNames("")
					kept := summaries[:0]
					for _, summary := range summaries {
						if !defaults[summary.Name] || policy[summary.Name] {
							kept = append(kept, summary)
						}
					}
					summaries = kept
				}

			} else if params.AgentDefinition != nil {
				summaries = filterAssignedAgentCapabilitySummaries(summaries, params.AgentDefinition)
			}
			if runtime := llmcontracts.RuntimeToolsFromContext(ctx); runtime != nil && runtime.Filter != nil {
				kept := summaries[:0]
				for _, summary := range summaries {
					if allow, handled := runtime.Filter(summary.Name); handled && !allow {
						if summary.Name == "memory_view" {
							selectedMemoryHandles = nil
						}
						continue
					}
					kept = append(kept, summary)
				}
				summaries = kept
			}
			return formatCapabilities(summaries, selectedMemoryHandles), nil
		},
	}
	for name, handler := range goalHandlers {
		handlers[name] = handler
	}
	h.installTaskServerTools(params, collector, surface, handlers)
	h.installPeerTaskTools(params, collector, surface, handlers)
	h.authorizeProjectRuntimeHandlers(params.ProjectID, handlers)
	return handlers
}

// ---- New action executors ----

type githubCreateIssueToolInput struct {
	Title     string   `json:"title"`
	Body      string   `json:"body"`
	Labels    []string `json:"labels"`
	Assignees []string `json:"assignees"`
	RepoURL   string   `json:"repo_url"`
}

func (h *Handler) resolveGitHubRepoForToolURL(ctx context.Context, projectID, repoURL string) (*service.GitHubRepoRef, error) {
	if h.githubSvc == nil {
		return nil, fmt.Errorf("github service unavailable")
	}
	if h.projectRepo == nil {
		return nil, fmt.Errorf("project repository unavailable")
	}
	project, err := h.projectRepo.GetByID(ctx, projectID)
	if err != nil {
		return nil, err
	}
	if project == nil {
		return nil, fmt.Errorf("current project not found")
	}
	return service.ResolveGitHubToolRepository(ctx, h.githubSvc, projectID, repoURL, project)
}

func requireAutomationGitHubRepo(ctx context.Context, projectID string, project *models.Project) error {
	if automationContext, ok := service.AutomationContextFromContext(ctx); ok && automationContext.ProjectID == projectID &&
		(project == nil || (strings.TrimSpace(project.RepoURL) == "" && strings.TrimSpace(project.RepoPath) == "")) {
		return fmt.Errorf("Automation GitHub runtime requires a project repository URL or local Git checkout")
	}
	return nil
}

func (h *Handler) executeGitHubCreateIssueTool(ctx context.Context, projectID string, input json.RawMessage) (string, error) {
	var req githubCreateIssueToolInput
	if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
		return "", err
	}
	repo, err := h.resolveGitHubRepoForToolURL(ctx, projectID, req.RepoURL)
	if err != nil {
		return "", err
	}
	issue, err := h.githubSvc.CreateIssue(ctx, repo, service.GitHubCreateIssueRequest{Title: req.Title, Body: req.Body, Labels: req.Labels, Assignees: req.Assignees})
	if err != nil {
		return "", err
	}
	return githubToolJSON(map[string]any{"ok": true, "issue": issue})
}

func (h *Handler) githubIssueActionCore(projectID string) *service.GitHubIssueActionCore {
	return service.NewGitHubIssueActionCore(h.githubSvc, h.githubAuthRepo, projectID,
		chatcontrol.DecodeRuntimeToolInput,
		func(ctx context.Context, repoURL string) (*service.GitHubRepoRef, error) {
			return h.resolveGitHubRepoForToolURL(ctx, projectID, repoURL)
		})
}

func (h *Handler) executeGitHubGetIssueTool(ctx context.Context, projectID string, input json.RawMessage) (string, error) {
	return h.githubIssueActionCore(projectID).ExecuteGetIssue(ctx, input)
}

func (h *Handler) executeGitHubGetProjectInboxTool(ctx context.Context, projectID string, input json.RawMessage) (string, error) {
	return h.githubIssueActionCore(projectID).ExecuteGetProjectInbox(ctx, input)
}

func (h *Handler) executeGitHubIsActorAuthorizedTool(ctx context.Context, input json.RawMessage) (string, error) {
	return h.githubIssueActionCore("").ExecuteIsActorAuthorized(ctx, input)
}

func (h *Handler) executeGitHubListMyAssignedIssuesTool(ctx context.Context, projectID string, input json.RawMessage) (string, error) {
	return h.githubIssueActionCore(projectID).ExecuteListMyAssignedIssues(ctx, input)
}

func (h *Handler) executeGitHubListExistingAutomationIssuesTool(ctx context.Context, projectID string, input json.RawMessage) (string, error) {
	return h.githubIssueActionCore(projectID).ExecuteListExistingAutomationIssues(ctx, input)
}

func (h *Handler) executeGitHubListAssignedIssuesTool(ctx context.Context, projectID string, input json.RawMessage) (string, error) {
	return h.githubIssueActionCore(projectID).ExecuteListAssignedIssues(ctx, input)
}

func (h *Handler) executeGitHubListAssignedIssuesWithPRsTool(ctx context.Context, projectID string, input json.RawMessage) (string, error) {
	return h.githubIssueActionCore(projectID).ExecuteListAssignedIssuesWithPRs(ctx, input)
}

func (h *Handler) executeGitHubCommentOnIssueTool(ctx context.Context, projectID string, input json.RawMessage) (string, error) {
	return h.githubIssueActionCore(projectID).ExecuteCommentOnIssue(ctx, input)
}

func (h *Handler) executeGitHubAddIssueLabelsTool(ctx context.Context, projectID string, input json.RawMessage) (string, error) {
	return h.githubIssueActionCore(projectID).ExecuteAddIssueLabels(ctx, input)
}

func (h *Handler) executeGitHubCloseIssueTool(ctx context.Context, projectID string, input json.RawMessage) (string, error) {
	return h.githubIssueActionCore(projectID).ExecuteCloseIssue(ctx, input)
}

func (h *Handler) executeGitHubForwardPRFeedbackToTasksTool(ctx context.Context, projectID string, input json.RawMessage) (string, error) {
	if h.taskPullRequestRepo == nil || h.githubPRFeedbackRepo == nil || h.githubAuthRepo == nil {
		return "", fmt.Errorf("github pr feedback forwarding dependencies unavailable")
	}
	var req service.GitHubIssueActionRequest
	if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
		return "", err
	}
	repo, err := h.resolveGitHubRepoForToolURL(ctx, projectID, req.RepoURL)
	if err != nil {
		return "", err
	}
	result, err := service.NewGitHubPRFeedbackForwarder(h.githubSvc, h.taskPullRequestRepo, h.githubPRFeedbackRepo, h.githubAuthRepo).ForwardAuthorizedFeedback(ctx, projectID, repo)
	if err != nil {
		return "", err
	}
	seen := map[string]bool{}
	for _, forwarded := range result.Forwarded {
		if strings.TrimSpace(forwarded.TaskID) == "" || seen[forwarded.TaskID] {
			continue
		}
		seen[forwarded.TaskID] = true
		h.PromoteQueuedTaskThreadInput(forwarded.TaskID)
	}
	return githubToolJSON(map[string]any{"ok": true, "result": result})
}

func (h *Handler) resolveGitHubPRTaskForTool(ctx context.Context, params streamingResponseParams, taskID, title string) (*models.Task, *models.Project, error) {
	resolvedTaskID, err := h.resolveTaskIDForTool(ctx, params, taskID, title)
	if err != nil {
		return nil, nil, err
	}
	task, err := h.taskRepo.GetByID(ctx, resolvedTaskID)
	if err != nil {
		return nil, nil, err
	}
	if task == nil || task.ProjectID != params.ProjectID {
		return nil, nil, fmt.Errorf("task not found in current project")
	}
	project, err := h.projectRepo.GetByID(ctx, params.ProjectID)
	if err != nil {
		return nil, nil, err
	}
	if project == nil {
		return nil, nil, fmt.Errorf("current project not found")
	}
	if err := requireAutomationGitHubRepo(ctx, params.ProjectID, project); err != nil {
		return nil, nil, err
	}
	return task, project, nil
}

func (h *Handler) executeGitHubOpenPullRequestTool(ctx context.Context, params streamingResponseParams, input json.RawMessage) (string, error) {
	if h.taskPullRequestRepo == nil {
		return "", fmt.Errorf("task pull request repository unavailable")
	}
	var req service.GitHubIssueActionRequest
	if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
		return "", err
	}
	task, project, err := h.resolveGitHubPRTaskForTool(ctx, params, req.TaskID, req.Title)
	if err != nil {
		return "", err
	}
	var issueNumber *int
	if req.IssueNumber > 0 {
		issueNumber = &req.IssueNumber
	}
	result, err := h.newTaskPullRequestService().OpenForTask(ctx, project, task, service.OpenTaskPullRequestOptions{
		Title:       req.PRTitle,
		Body:        req.PRBody,
		Base:        req.Base,
		Draft:       req.Draft,
		IssueNumber: issueNumber,
		IssueURL:    req.IssueURL,
	})
	if err != nil {
		return "", err
	}
	return githubToolJSON(map[string]any{"ok": true, "task_id": task.ID, "pull_request": result.PullRequest, "reused_existing_record": result.ReusedExistingRecord, "reused_remote": result.ReusedRemote, "created": result.Created})
}

func (h *Handler) executeGitHubReplacePullRequestBranchTool(ctx context.Context, params streamingResponseParams, input json.RawMessage) (string, error) {
	if h.taskPullRequestRepo == nil {
		return "", fmt.Errorf("task pull request repository unavailable")
	}
	var req service.GitHubIssueActionRequest
	if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
		return "", err
	}
	if !req.ConfirmHistoryRewrite {
		return "", fmt.Errorf("confirm_history_rewrite must be true to replace pull request branch history")
	}
	task, project, err := h.resolveGitHubPRTaskForTool(ctx, params, req.TaskID, req.Title)
	if err != nil {
		return "", err
	}
	record, err := h.newTaskPullRequestService().ReplaceBranchHeadForTask(ctx, project, task, req.ExpectedHeadSHA)
	if err != nil {
		return "", err
	}
	return githubToolJSON(map[string]any{
		"ok":                true,
		"task_id":           task.ID,
		"pull_request":      record,
		"replaced_branch":   task.WorktreeBranch,
		"expected_head_sha": strings.ToLower(strings.TrimSpace(req.ExpectedHeadSHA)),
	})
}

func githubToolJSON(payload map[string]any) (string, error) {
	b, err := json.Marshal(payload)
	return string(b), err
}

func (h *Handler) executeViewUsageAnalytics(ctx context.Context, projectID string, input json.RawMessage) (string, error) {
	return service.ExecuteViewUsageAnalyticsTool(ctx, h.usageAnalyticsSvc, projectID, input)
}

func (h *Handler) executeGetModel(ctx context.Context, input json.RawMessage) string {
	var req struct {
		ModelID string `json:"model_id"`
		Name    string `json:"name"`
	}
	if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
		return "Invalid input for get_model."
	}

	c, err := h.llmConfigRepo.GetRuntimeSummary(ctx, req.ModelID, req.Name)
	if err != nil {
		applog.Infof("[handler] executeGetModel error: %v", err)
		return "Error retrieving model configurations."
	}
	if c != nil {
		defaultStr := ""
		if c.IsDefault {
			defaultStr = " (default)"
		}
		workerInfo := ""
		if c.MaxWorkers > 0 {
			workerInfo = fmt.Sprintf(", max_workers: %d", c.MaxWorkers)
		}
		authStr := string(c.AuthMethod)
		if authStr == "" {
			authStr = string(models.AuthMethodAPIKey)
		}
		return fmt.Sprintf("Model: %s%s\n  Provider: %s\n  Model ID: %s\n  Auth: %s%s",
			c.Name, defaultStr, c.Provider, c.Model, authStr, workerInfo)
	}

	if req.ModelID != "" {
		return fmt.Sprintf("Model with id %q not found.", req.ModelID)
	}
	return fmt.Sprintf("Model with name %q not found.", req.Name)
}

func (h *Handler) executeGetCurrentProject(ctx context.Context, projectID string) string {
	project, err := h.projectRepo.GetByID(ctx, projectID)
	if err != nil || project == nil {
		return fmt.Sprintf("Current project ID: %s (details unavailable)", projectID)
	}
	desc := ""
	if project.Description != "" {
		desc = fmt.Sprintf("\nDescription: %s", project.Description)
	}
	repo := ""
	if project.RepoPath != "" {
		repo = fmt.Sprintf("\nRepository: %s", project.RepoPath)
	}
	return fmt.Sprintf("Current project: %s (id: %s)%s%s", project.Name, project.ID, desc, repo)
}

func formatCapabilities(summaries []chatcontrol.ActionSummary, selectedMemoryHandles []string) string {
	if len(summaries) == 0 {
		return "No capabilities available in the current mode."
	}
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("Available capabilities (%d actions):\n", len(summaries)))
	if len(selectedMemoryHandles) > 0 {
		sb.WriteString("\nAvailable memories for this turn:\n")
		for _, handle := range selectedMemoryHandles {
			sb.WriteString(fmt.Sprintf("  - %s\n", handle))
		}
	}
	currentDomain := ""
	for _, s := range summaries {
		if s.Domain != currentDomain {
			currentDomain = s.Domain
			sb.WriteString(fmt.Sprintf("\n[%s]\n", currentDomain))
		}
		accessTag := ""
		if s.Access == "write" {
			accessTag = " (write)"
		}
		sb.WriteString(fmt.Sprintf("  - %s%s: %s\n", s.Name, accessTag, s.Description))
	}
	return sb.String()
}

// buildChatActionToolRuntimeFromDefs creates a RuntimeTools from pre-computed tool
// definitions and the shared executor. Used by processStreamingResponse which
// computes defs from the registry before calling this.
func (h *Handler) buildChatActionToolRuntimeFromDefs(params streamingResponseParams, collector *chatActionSummaryCollector, defs []llmcontracts.RuntimeToolDefinition, mode models.ChatMode, surface chatcontrol.Surface) *llmcontracts.RuntimeTools {
	executor := h.chatActionExecutor(params, collector, mode, surface)
	if params.IsTaskFollowup {
		base := executor
		allowed := make(map[string]bool, len(defs))
		for _, def := range defs {
			allowed[def.Name] = true
		}
		executor = func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
			if !allowed[strings.ToLower(strings.TrimSpace(name))] {
				return "", false, false, nil
			}
			return base(ctx, name, input)
		}
	}
	return &llmcontracts.RuntimeTools{Definitions: defs, Executor: executor}
}

func (h *Handler) buildLifecycleChatActionToolRuntimeFromDefs(params streamingResponseParams, collector *chatActionSummaryCollector, defs []llmcontracts.RuntimeToolDefinition, mode models.ChatMode, surface chatcontrol.Surface) *llmcontracts.RuntimeTools {
	handlers := h.chatActionHandlers(params, collector, mode, surface)
	return &llmcontracts.RuntimeTools{
		Definitions: defs,
		Executor:    h.authorizeProjectRuntimeExecutor(params.ProjectID, chatcontrol.BuildLifecycleRuntimeToolExecutor(mode, surface, handlers)),
	}
}

type cancelTaskToolInput struct {
	TaskID string `json:"task_id"`
	Title  string `json:"title"`
}

func (h *Handler) executeCancelTaskTool(ctx context.Context, params streamingResponseParams, input json.RawMessage) (string, error) {
	var req cancelTaskToolInput
	if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
		return "", err
	}
	taskIDInput := strings.TrimSpace(req.TaskID)
	if taskIDInput == "" && strings.TrimSpace(req.Title) == "" && params.IsTaskFollowup && params.TaskID != "" {
		taskIDInput = "current"
	}
	taskID, err := h.resolveTaskIDForTool(ctx, params, taskIDInput, req.Title)
	if err != nil {
		return "", err
	}
	task, err := h.resolveTaskReference(ctx, params.ProjectID, taskID, "")
	if err != nil {
		return "", err
	}
	if taskIDInput == "" && strings.TrimSpace(req.Title) != "" && !strings.EqualFold(strings.TrimSpace(task.Title), strings.TrimSpace(req.Title)) {
		return "", fmt.Errorf("no task found with exact title %q", strings.TrimSpace(req.Title))
	}
	observed, cutoff, err := h.taskSvc.ObserveTaskCancellation(ctx, task.ID)
	if err != nil || observed == nil {
		if err == nil {
			err = fmt.Errorf("task not found: %s", task.ID)
		}
		return "", err
	}
	result, err := h.cancelTaskWork(ctx, observed, cutoff, false, "ChatCancelTask")
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(result)
	return string(b), err
}

func (h *Handler) executeViewSwarmTool(ctx context.Context, params streamingResponseParams, input json.RawMessage) (string, error) {
	var req service.ViewSwarmRequest
	if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
		return "", fmt.Errorf("view_swarm: %w", err)
	}
	taskID := strings.TrimSpace(req.TaskID)
	title := strings.TrimSpace(req.Title)
	if taskID == "current" || (taskID == "" && title == "" && params.IsTaskFollowup && params.TaskID != "") {
		resolvedTaskID, err := h.resolveTaskIDForTool(ctx, params, "current", "")
		if err != nil {
			return "", err
		}
		req.TaskID = resolvedTaskID
		req.Title = ""
		encoded, err := json.Marshal(req)
		if err != nil {
			return "", err
		}
		input = encoded
	}
	return service.ExecuteViewSwarmTool(ctx, h.taskRepo, params.ProjectID, input)
}

func (h *Handler) normalizeScheduleToolTaskReference(ctx context.Context, params streamingResponseParams, taskID, title *string, defaultOmittedToCurrent bool) error {
	if taskID == nil || title == nil {
		return nil
	}
	trimmedTaskID := strings.TrimSpace(*taskID)
	trimmedTitle := strings.TrimSpace(*title)
	if trimmedTaskID != "current" {
		if trimmedTaskID != "" || trimmedTitle != "" || !defaultOmittedToCurrent || !params.IsTaskFollowup || params.TaskID == "" {
			return nil
		}
		trimmedTaskID = "current"
	}
	resolvedTaskID, err := h.resolveTaskIDForTool(ctx, params, trimmedTaskID, trimmedTitle)
	if err != nil {
		return err
	}
	*taskID = resolvedTaskID
	*title = ""
	return nil
}

func (h *Handler) resolveTaskIDForTool(ctx context.Context, params streamingResponseParams, taskID, title string) (string, error) {
	taskID = strings.TrimSpace(taskID)
	if taskID == "" && strings.TrimSpace(title) == "" && params.IsTaskFollowup && params.TaskID != "" {
		taskID = "current"
	}
	if taskID == "current" {
		if !params.IsTaskFollowup || params.TaskID == "" {
			return "", fmt.Errorf("task_id current is only valid in a persisted task thread")
		}
		taskID = params.TaskID
	}
	if taskID != "" {
		task, err := h.resolveTaskReference(ctx, params.ProjectID, taskID, "")
		if err != nil {
			return "", err
		}
		return task.ID, nil
	}
	if strings.TrimSpace(title) != "" {
		task, err := h.resolveTaskReference(ctx, params.ProjectID, "", title)
		if err != nil {
			return "", err
		}
		return task.ID, nil
	}
	return "", fmt.Errorf("task_id is required")
}

func (h *Handler) taskGoalActionHandlers(params streamingResponseParams) map[string]chatcontrol.RuntimeActionHandler {
	return service.BuildTaskGoalRuntimeActionHandlers(service.TaskGoalRuntimeActionOptions{
		TaskGoalSvc: h.taskGoalSvc,
		ResolveTaskID: func(ctx context.Context, req service.TaskGoalRuntimeToolInput) (string, error) {
			return h.resolveTaskIDForTool(ctx, params, req.TaskID, req.Title)
		},
		AuthorizeStatusTool: func(ctx context.Context, toolName string) error {
			return requireGoalStatusToolGrant(ctx, params, toolName)
		},
	})
}

func requireGoalStatusToolGrant(ctx context.Context, params streamingResponseParams, toolName string) error {
	if hookAgent, ok := lifecycle.HookAgentFromContext(ctx); ok {
		if hookAgent.SystemKind == models.AgentSystemKindGoal {
			return nil
		}
		if hasToolGrant(hookAgent.Tools, toolName) {
			return nil
		}
		return fmt.Errorf("tool %s requires an explicit agent tool grant", toolName)
	}
	if hasToolGrant(agentTools(params.AgentDefinition), toolName) {
		return nil
	}
	return fmt.Errorf("tool %s requires an explicit agent tool grant", toolName)
}

func (h *Handler) executeSendToTaskTool(ctx context.Context, params streamingResponseParams, input json.RawMessage) (string, error) {
	var req service.SendToTaskRequest
	if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
		return "", err
	}
	taskIDInput := strings.TrimSpace(req.TaskID)
	if taskIDInput == "" && strings.TrimSpace(req.Title) == "" && params.IsTaskFollowup && params.TaskID != "" {
		taskIDInput = "current"
	}
	taskID, err := h.resolveTaskIDForTool(ctx, params, taskIDInput, req.Title)
	if err != nil {
		return "", err
	}
	origin, originAgent := sanitizeSendToTaskLineage(ctx, req.Origin, req.OriginAgent, params)
	if err := h.rejectStaleLifecycleSendToTask(ctx); err != nil {
		return "", err
	}
	if err := h.rejectCancelledLifecycleSendToTask(ctx, taskID); err != nil {
		return "", err
	}
	if origin == models.TaskOriginSystemAgent && originAgent == models.AgentSystemKindGoal && h.taskGoalSvc != nil {
		goal, goalErr := h.taskGoalSvc.GetContinuationGoal(ctx, taskID)
		if goalErr != nil {
			return "", goalErr
		}
		if goal == nil {
			return "", fmt.Errorf("task goal is unavailable; continuation was not queued")
		}
	}
	ctx, err = h.channelMessageRouter.ForWork(params.TaskID, params.ExecID).FollowupContext(ctx, params.ChannelReply)
	if err != nil {
		return "", err
	}
	sent, err := h.deliverTaskMessage(ctx, taskID, req, origin, originAgent, params.ChannelReply)
	if err != nil {
		return "", err
	}
	return taskDeliveryResult(taskID, h.taskMessageReceipt(ctx, sent))
}

func (h *Handler) taskMessageReceipt(ctx context.Context, sent *models.ThreadInput) peerTaskResult {
	if sent.InputMode == models.ThreadInputModeSteering {
		return peerTaskResult{SteeringID: sent.ID}
	}
	result := peerTaskResult{QueuedID: sent.ID}
	if sent.InputStatus == taskInputStartupUnknown {
		result.StartupStatus = "unknown"
	} else if sent.InputStatus == models.ThreadInputApplied {
		result.StartedExecutionID = sent.RunExecutionID
		result.StartupStatus, result.StartupError = service.FollowupStartupStatus(ctx, h.execRepo, sent.RunExecutionID)
	}
	return result
}

func taskDeliveryResult(taskID string, receipt peerTaskResult) (string, error) {
	result := map[string]any{"ok": true, "task_id": taskID}
	switch {
	case receipt.SteeringID != "":
		result["mode"], result["status"], result["message_id"] = service.DeliverySteer, "steered", receipt.SteeringID
	case receipt.StartupStatus == "unknown" && receipt.StartedExecutionID == "":
		result["mode"], result["status"], result["message_id"] = service.DeliveryQueue, receipt.StartupStatus, receipt.QueuedID
		result["message"] = "Message accepted, startup status unknown. Do not resend."
	case receipt.StartedExecutionID != "":
		result["mode"], result["status"], result["message_id"] = service.DeliveryQueue, receipt.StartupStatus, receipt.QueuedID
		if receipt.StartupStatus != "started" && receipt.StartupStatus != "completed" {
			result["ok"] = false
			result["error"] = receipt.StartupError
		}
		result["execution_id"] = receipt.StartedExecutionID
	default:
		result["mode"], result["status"], result["message_id"] = service.DeliveryQueue, "queued", receipt.QueuedID
		result["queued_message_id"] = receipt.QueuedID
	}
	b, err := json.Marshal(result)
	return string(b), err
}

func (h *Handler) deliverTaskMessage(ctx context.Context, taskID string, req service.SendToTaskRequest, origin, agent string, reply service.ChannelReplyContext) (*models.ThreadInput, error) {
	if req.Mode != service.DeliverySteer || isGoalContinuation(origin, agent) {
		return h.enqueueTaskThreadInput(ctx, taskID, req.Message, origin, agent, reply)
	}
	task, err := h.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	input, err := service.SteerTaskInput(ctx, h.execRepo, h.threadInputRepo, task, req.Message, origin, func(*models.Task, string, string) *models.ThreadInput {
		in := &models.ThreadInput{OriginAgent: agent, ConnectionID: reply.ConnectionID}
		setTaskInputEmailContext(in, origin, reply)
		return in
	})
	if err != nil {
		return nil, err
	}
	if input == nil {
		return h.enqueueTaskMessage(ctx, taskID, req.Message, origin, agent, nil, true, reply)
	}
	h.publishTaskInputQueued(*input)
	// The store may have queued this message atomically as the turn closed.
	if input.InputMode == models.ThreadInputModeQueued {
		if promote, _ := h.shouldPromoteQueuedInput(ctx, task, input); promote {
			go h.PromoteQueuedTaskThreadInput(taskID)
		}
	}
	return input, nil
}

func isGoalLifecycleHookAgent(ctx context.Context) bool {
	agent, ok := lifecycle.HookAgentFromContext(ctx)
	return ok && agent.SystemKind == models.AgentSystemKindGoal
}

func (h *Handler) rejectCancelledLifecycleSendToTask(ctx context.Context, destinationTaskID string) error {
	agent, ok := lifecycle.HookAgentFromContext(ctx)
	if !ok || h.taskRepo == nil {
		return nil
	}
	for _, taskID := range []string{strings.TrimSpace(agent.TaskID), strings.TrimSpace(destinationTaskID)} {
		if taskID == "" {
			continue
		}
		if h.workerSvc != nil && h.workerSvc.IsCancellationRequested(taskID) {
			return fmt.Errorf("cancelled lifecycle task %s cannot enqueue continuation", taskID)
		}
		task, err := h.taskRepo.GetByID(ctx, taskID)
		if err != nil {
			return err
		}
		if task != nil && task.Status == models.StatusCancelled && !lifecycleHookMayContinueFromCancelledSource(agent, taskID) {
			return fmt.Errorf("cancelled lifecycle task %s cannot enqueue continuation", taskID)
		}
	}
	return nil
}

func lifecycleHookMayContinueFromCancelledSource(agent lifecycle.HookAgent, taskID string) bool {
	if strings.TrimSpace(agent.TaskID) == "" || strings.TrimSpace(agent.TaskID) != strings.TrimSpace(taskID) {
		return false
	}
	return lifecycleHookHasNonCancellationExecutionError(agent.ExecutionError)
}

func lifecycleHookHasNonCancellationExecutionError(executionError string) bool {
	msg := strings.ToLower(strings.TrimSpace(executionError))
	if msg == "" {
		return false
	}
	switch msg {
	case "task cancelled", "task canceled", "task cancelled by user", "task canceled by user", "context canceled", "context cancelled":
		return false
	default:
		return true
	}
}

func (h *Handler) rejectStaleLifecycleSendToTask(ctx context.Context) error {
	agent, ok := lifecycle.HookAgentFromContext(ctx)
	sourceTaskID := strings.TrimSpace(agent.TaskID)
	sourceRunID := strings.TrimSpace(agent.TaskRunID)
	if !ok || sourceTaskID == "" || sourceRunID == "" || h.lifecycleRepo == nil {
		return nil
	}
	detail, err := h.lifecycleRepo.TaskRunFreshness(ctx, sourceTaskID, sourceRunID)
	if err != nil {
		return err
	}
	if detail.Stale {
		applog.Infof("[handler] rejected lifecycle send_to_task as stale source_task=%s source_run=%s source_started_at=%s source_rowid=%d latest_run=%s latest_started_at=%s latest_rowid=%d",
			sourceTaskID, sourceRunID, detail.SourceStartedAt, detail.SourceRowID, detail.LatestRunID, detail.LatestStartedAt, detail.LatestRowID)
		return fmt.Errorf("stale lifecycle task run source_task=%s source_run=%s source_started_at=%s source_rowid=%d latest_run=%s latest_started_at=%s latest_rowid=%d; continuation was not queued",
			sourceTaskID, sourceRunID, detail.SourceStartedAt, detail.SourceRowID, detail.LatestRunID, detail.LatestStartedAt, detail.LatestRowID)
	}
	return nil
}

func agentTools(agentDef *models.Agent) []string {
	if agentDef == nil {
		return nil
	}
	return agentDef.Tools
}

func hasToolGrant(tools []string, toolName string) bool {
	for _, tool := range tools {
		if strings.EqualFold(strings.TrimSpace(tool), toolName) {
			return true
		}
	}
	return false
}

func runtimeToolDefinitionsInclude(rt *llmcontracts.RuntimeTools, toolName string) bool {
	return rt != nil && rt.HasDefinition(toolName)
}

func sanitizeSendToTaskLineage(ctx context.Context, requestedOrigin, requestedOriginAgent string, params streamingResponseParams) (string, string) {
	if isGoalLifecycleHookAgent(ctx) {
		return models.TaskOriginSystemAgent, models.AgentSystemKindGoal
	}
	if strings.TrimSpace(params.RuntimeOrigin) != "" || strings.TrimSpace(params.RuntimeOriginAgent) != "" {
		origin := strings.TrimSpace(params.RuntimeOrigin)
		if origin == "" {
			origin = models.TaskOriginSystemAgent
		}
		return origin, strings.TrimSpace(params.RuntimeOriginAgent)
	}
	origin := strings.TrimSpace(requestedOrigin)
	if origin == "" {
		origin = strings.TrimSpace(params.ChannelReply.Source)
	}
	switch origin {
	case models.TaskOriginSlack, models.TaskOriginTelegram, models.TaskOriginEmail, models.TaskOriginDiscord, models.TaskOriginX:
		return origin, ""
	default:
		return models.TaskOriginWeb, ""
	}
}

func filterTaskThreadRuntimeToolDefs(defs []llmcontracts.RuntimeToolDefinition, agentDef *models.Agent, includeSelectedMemoryView bool) []llmcontracts.RuntimeToolDefinition {
	allowed := taskThreadAllowedRuntimeToolNames(agentDef)
	if includeSelectedMemoryView {
		allowed["memory_view"] = true
	}
	return filterRuntimeToolDefs(defs, allowed)
}

func filterTaskThreadCapabilitySummaries(summaries []chatcontrol.ActionSummary, agentDef *models.Agent, includeSelectedMemoryView bool) []chatcontrol.ActionSummary {
	allowed := taskThreadAllowedRuntimeToolNames(agentDef)
	if includeSelectedMemoryView {
		allowed["memory_view"] = true
	}
	out := make([]chatcontrol.ActionSummary, 0, len(summaries))
	for _, summary := range summaries {
		if allowed[summary.Name] {
			out = append(out, summary)
		}
	}
	return out
}

func filterAssignedAgentRuntimeToolDefs(defs []llmcontracts.RuntimeToolDefinition, agentDef *models.Agent) []llmcontracts.RuntimeToolDefinition {
	out := make([]llmcontracts.RuntimeToolDefinition, 0, len(defs))
	for _, def := range defs {
		if assignedAgentToolDenied(def.Name, agentDef) {
			continue
		}
		out = append(out, def)
	}
	return out
}

func filterAssignedAgentCapabilitySummaries(summaries []chatcontrol.ActionSummary, agentDef *models.Agent) []chatcontrol.ActionSummary {
	out := make([]chatcontrol.ActionSummary, 0, len(summaries))
	for _, summary := range summaries {
		if assignedAgentToolDenied(summary.Name, agentDef) {
			continue
		}
		out = append(out, summary)
	}
	return out
}

func assignedAgentToolDenied(toolName string, agentDef *models.Agent) bool {
	return false
}

func taskThreadAllowedRuntimeToolNames(agentDef *models.Agent) map[string]bool {
	allowed := chatcontrol.TaskToolNames("")
	for _, tool := range explicitlyGrantedTaskThreadRuntimeTools(agentDef) {
		allowed[tool] = true
	}
	return allowed
}

func explicitlyGrantedTaskThreadRuntimeTools(agentDef *models.Agent) []string {
	if agentDef == nil || len(agentDef.Tools) == 0 {
		return nil
	}
	granted := []string{}
	for _, tool := range agentDef.Tools {
		switch strings.ToLower(strings.TrimSpace(tool)) {
		case "send_message", "x_read", "x_search", "x_relationship", "x_post_action":
			granted = append(granted, strings.ToLower(strings.TrimSpace(tool)))
		}
	}
	granted = append(granted, explicitlyGrantedGoalStatusTools(agentDef)...)
	return granted
}

func explicitlyGrantedGoalStatusTools(agentDef *models.Agent) []string {
	if agentDef == nil || len(agentDef.Tools) == 0 {
		return nil
	}
	granted := []string{}
	for _, tool := range agentDef.Tools {
		switch strings.ToLower(strings.TrimSpace(tool)) {
		case "mark_task_goal_achieved":
			granted = append(granted, "mark_task_goal_achieved")
		case "report_task_goal_blocked":
			granted = append(granted, "report_task_goal_blocked")
		}
	}
	return granted
}

func filterGoalAgentRuntimeToolDefs(defs []llmcontracts.RuntimeToolDefinition) []llmcontracts.RuntimeToolDefinition {
	return filterRuntimeToolDefs(defs, map[string]bool{
		"view_task_thread":         true,
		"send_to_task":             true,
		"get_task_goal":            true,
		"mark_task_goal_achieved":  true,
		"report_task_goal_blocked": true,
	})
}

func filterRuntimeToolDefs(defs []llmcontracts.RuntimeToolDefinition, allowed map[string]bool) []llmcontracts.RuntimeToolDefinition {
	out := make([]llmcontracts.RuntimeToolDefinition, 0, len(defs))
	for _, def := range defs {
		if allowed[def.Name] {
			out = append(out, def)
		}
	}
	return out
}

// initialTaskRuntimeTools reuses the task-thread policy and handlers for tools
// not owned by the service runtime, including thread reads and messaging.
func (h *Handler) initialTaskRuntimeTools(ctx context.Context, task models.Task, executionID string, missing map[string]bool) *llmcontracts.RuntimeTools {
	if len(missing) == 0 {
		return nil
	}
	params := streamingResponseParams{ProjectID: task.ProjectID, TaskID: task.ID, Task: &task, ExecID: executionID, IsTaskFollowup: true, ChatMode: models.ChatModeOrchestrate}
	if automation, ok := service.AutomationContextFromContext(ctx); ok {
		params.AutomationContext = &automation
	}
	defs := filterRuntimeToolDefs(chatcontrol.ToolDefsForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, true), missing)
	return &llmcontracts.RuntimeTools{Definitions: defs, Executor: h.authorizeProjectRuntimeExecutor(params.ProjectID, chatcontrol.BuildRuntimeToolExecutorForActions(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, h.chatActionHandlers(params, nil, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb), missing))}
}

// Custom hooks may inspect task data and raise alerts. Keep decisions, external
// publication and task mutations behind their existing interactive boundaries.
func (h *Handler) CustomHookRuntimeTools(ctx context.Context, task models.Task, agent *models.Agent, when models.LifecycleWhen) *llmcontracts.RuntimeTools {
	if agent == nil || agent.SystemKind != "" || agent.ProjectID != "" && agent.ProjectID != task.ProjectID {
		return nil
	}
	allowed := chatcontrol.TaskToolNames(task.CreatedVia)
	defs := chatcontrol.LifecycleToolDefsForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, true)
	selected := defs[:0]
	for _, d := range defs {
		if !allowed[d.Name] || !hasToolGrant(agent.Tools, d.Name) {
			continue
		}
		if d.Access == llmcontracts.RuntimeToolAccessRead || d.Name == "create_notification" || d.Name == "create_alert" || (when == models.LifecycleAfterComplete && d.Name == "send_to_task") {
			selected = append(selected, d)
		}
	}
	if len(selected) == 0 {
		return nil
	}
	params := streamingResponseParams{ProjectID: task.ProjectID, TaskID: task.ID, IsTaskFollowup: true, Surface: chatcontrol.SurfaceWeb, AgentDefinition: agent}
	rt := h.buildLifecycleChatActionToolRuntimeFromDefs(params, nil, selected, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
	execute := rt.Executor
	rt.Executor = func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
		if !rt.HasDefinition(name) {
			return "", false, false, nil
		}
		return execute(ctx, name, input)
	}
	return rt
}
