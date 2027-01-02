package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmoutput "github.com/openvibely/openvibely/internal/llm/output"
	llmprompt "github.com/openvibely/openvibely/internal/llm/prompt"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/pageintegration"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/taskmention"
	"github.com/openvibely/openvibely/internal/update"
	"github.com/openvibely/openvibely/internal/util"
	"github.com/openvibely/openvibely/pkg/attachmentcontext"
	"github.com/openvibely/openvibely/pkg/channelcontext"
)

const (
	chatProcessingTimeout     = 30 * time.Minute // Inactivity timeout for LLM processing in background goroutines
	chatHistoryLimit          = 50               // Number of recent chat messages to load for conversation context
	taskThreadHistoryLimit    = 21               // Load at most 20 prior turns plus the current execution for filtering
	maxFileSize               = 10 << 20         // 10 MB per file
	finalSteeringGracePeriod  = 150 * time.Millisecond
	finalSteeringPollInterval = 25 * time.Millisecond
)

var (
	// Compiled regex patterns for performance (compile once, reuse many times)
	taskIDRegex = regexp.MustCompile(`\[TASK_ID:([^\]]+)\]`)
)

// streamingResponseParams holds all parameters needed for the shared streaming
// response processor. Used by ChatSend, TaskThreadSend, and APIChatMessage to
// consolidate duplicate chat processing logic.
//
// Fields:
//   - ExecID: Execution record ID for tracking the LLM call
//   - TaskID: Task record ID (required for cancellation and status updates)
//   - Message: User's message/prompt to send to the LLM
//   - Agent: LLM configuration (model, provider, API key, etc.)
//   - ChatHistory: Prior conversation turns for context (may be empty for first message)
//   - ProjectID: Project ID for task creation/lookup
//   - SystemContext: Request-scoped system prompt context (task framing, etc.)
//   - WorkDir: Working directory for CLI agents (project repo path)
//   - ImageAttachments: Attachments; supported images are inline, other files are references
//   - IsTaskFollowup: true = coding agent prompt (executes code); false = orchestration prompt (creates tasks)
//   - ChatMode: orchestration mode for interactive chat (orchestrate/plan)
type streamingResponseParams struct {
	// An idle check after insert has a saved input but no completed task.
	queueScopeInputID string
	ScheduleTimezone  string
	// CancellationContext binds work to the owning surface lifetime.
	CancellationContext    context.Context
	ExecID                 string
	RetrySourceExecutionID string
	TaskID                 string
	Message                string
	Agent                  models.LLMConfig
	AgentDefinition        *models.Agent
	ChatHistory            []models.Execution
	ProjectID              string
	GoalID                 string
	PrincipalID            string
	SystemContext          string
	WorkDir                string
	ImageAttachments       []models.Attachment
	IsTaskFollowup         bool // true = coding agent prompt; false = orchestration prompt
	// TaskScopedChat isolates an orchestration conversation's transport, provider
	// state, and compaction checkpoints using its persisted conversation task.
	// It does not select the coding-agent prompt used by task follow-ups.
	TaskScopedChat              bool
	PageConversation            *pageintegration.Conversation
	ChatMode                    models.ChatMode
	Surface                     chatcontrol.Surface // chat entry point (web/api/telegram/slack)
	TelegramInitialAckMessageID int
	ChannelReply                service.ChannelReplyContext

	RuntimeOrigin      string
	RuntimeOriginAgent string
	InputOrigin        string
	InputOriginAgent   string

	// RuntimeTools holds channel-specific runtime tools pre-built by a channel
	// service (Discord, Slack, Telegram, Email). When non-nil, processStreamingResponse
	// uses these tools for this turn instead of rebuilding the generic handler
	// runtime, so switch_project and other channel-sensitive tools execute through
	// the channel service handler rather than the informational web/API path.
	ManagedBot        bool
	RuntimeTools      *llmcontracts.RuntimeTools
	AutomationContext *models.AutomationContext

	// DeferHistoryLoad signals processStreamingResponse to load ChatHistory,
	// SystemContext, and WorkDir lazily after acquiring worker slots. Set by
	// TaskThreadSend so the HTTP handler can return immediately without blocking
	// on a full execution-history scan when a task has many prior executions.
	DeferHistoryLoad bool
	// AttachmentContext describes current non-image attachments or attachment errors.
	// It is added only to the model-facing user message, never system context.
	AttachmentContext           string
	historicalAttachmentContext string
	attachmentSource            *attachmentcontext.Source
	// Task is the task record supplied for deferred context loading when
	// DeferHistoryLoad is true.
	Task *models.Task

	steeringOutputCursor string
	lifecycleUserMessage string

	// Tests that inspect steering recovery before a later queued turn starts
	// suppress the asynchronous promotion launched during finalization.
	suppressQueuedTurnPromotion bool
	updateWorkDone              func()
}

func streamingTransportScope(params streamingResponseParams) string {
	if params.IsTaskFollowup || params.TaskScopedChat {
		if strings.TrimSpace(params.TaskID) != "" {
			return "task:" + strings.TrimSpace(params.TaskID)
		}
		return ""
	}
	if strings.TrimSpace(params.ProjectID) != "" {
		return "chat:project:" + strings.TrimSpace(params.ProjectID)
	}
	return ""
}

func streamingTransportScopeForUser(ctx context.Context, params streamingResponseParams) string {
	if !params.IsTaskFollowup {
		params.ProjectID = models.WorkspaceChatScope(ctx, params.ProjectID)
	}
	return streamingTransportScope(params)
}

// processStreamingResponse is the shared goroutine that handles LLM streaming for
// both chat and task follow-up messages. This function runs asynchronously in a
// background goroutine, allowing the HTTP handler to return immediately.
//
// Process flow:
//  1. Creates a timeout context and registers cancellation with worker service
//  2. Attaches authorized runtime tools and calls the LLM service for streaming output
//     (writes to DB in real-time)
//  3. Evaluates final standalone task status markers
//  4. Completes the execution and updates task status
//
// Uses context.Background() for the base context since this goroutine should
// complete independently of the HTTP request (which may be canceled when the
// client disconnects). The inactivity timeout is reset by streamed model text,
// thinking, tool starts, and tool results so active work can continue.
//
// Error handling: All errors in the completion path are logged but don't fail the
// function since we're in a background goroutine. Failed completions leave tasks
// stuck in "running" status, which is why error logging is critical.
func (h *Handler) prepareChatMemoryRecall(ctx context.Context, task models.Task) context.Context {
	if h.workerSvc == nil {
		return ctx
	}
	return h.workerSvc.PrepareRecallOnlyLifecycleTurn(ctx, task).Ctx
}

func (h *Handler) prepareAutomationTaskFollowup(ctx context.Context, params *streamingResponseParams) error {
	if params == nil || !params.IsTaskFollowup || strings.TrimSpace(params.TaskID) == "" {
		return nil
	}
	if params.Task == nil {
		task, err := h.taskRepo.GetByID(ctx, params.TaskID)
		if err != nil {
			return fmt.Errorf("loading task-thread follow-up task: %w", err)
		}
		if task == nil {
			return fmt.Errorf("task-thread follow-up task not found: %s", params.TaskID)
		}
		params.Task = task
	}
	if params.AutomationContext != nil {
		if persistence.IsAutomationTaskCreatedVia(params.Task.CreatedVia) {
			params.AutomationContext.OriginTask = true
		}
		return nil
	}
	var automationContext models.AutomationContext
	var err error
	if h.automationGraphSvc != nil && strings.TrimSpace(params.ExecID) != "" {
		automationContext, err = h.automationGraphSvc.ContextForExecution(ctx, params.ProjectID, params.ExecID)
		if err != nil {
			return fmt.Errorf("loading task-thread Automation execution context: %w", err)
		}
	}
	if h.automationGraphSvc != nil && len(automationContext.Bindings) == 0 {
		automationContext, err = h.automationGraphSvc.ContextForTask(ctx, params.ProjectID, params.TaskID)
		if err != nil {
			return fmt.Errorf("loading task-thread Automation task context: %w", err)
		}
	}
	if persistence.IsAutomationTaskCreatedVia(params.Task.CreatedVia) {
		automationContext.ProjectID = params.Task.ProjectID
		automationContext.OriginTask = true
	}
	if len(automationContext.Bindings) > 0 || automationContext.OriginTask {
		params.AutomationContext = &automationContext
	}
	return nil
}

func (h *Handler) automationGitHubRuntimeTools(ctx context.Context, task models.Task, defs []llmcontracts.RuntimeToolDefinition) *llmcontracts.RuntimeTools {
	if h.githubRuntimeHook != nil {
		h.githubRuntimeHook()
	}
	return h.llmSvc.AutomationGitHubRuntimeTools(ctx, task, defs)
}

// buildStreamingResponseActionRuntime assembles the request-scoped runtime used
// by processStreamingResponse. The hardened Automation GitHub runtime is built
// once here and remains first in the dispatch chain for the whole model turn.
func (h *Handler) buildStreamingResponseActionRuntime(ctx context.Context, params streamingResponseParams, collector *chatActionSummaryCollector, defs []llmcontracts.RuntimeToolDefinition, mode models.ChatMode, surface chatcontrol.Surface) *llmcontracts.RuntimeTools {
	_, automationBound := service.AutomationContextFromContext(ctx)
	automationBound = automationBound || params.AutomationContext != nil
	if automationBound {
		filtered := make([]llmcontracts.RuntimeToolDefinition, 0, len(defs))
		for _, def := range defs {
			if def.Name != "github_comment_on_issue" {
				filtered = append(filtered, def)
			}
		}
		defs = filtered
	}
	var hardenedAutomationGitHubRT *llmcontracts.RuntimeTools
	if params.IsTaskFollowup && params.Task != nil && h.llmSvc != nil {
		hardenedAutomationGitHubRT = h.automationGitHubRuntimeTools(ctx, *params.Task, defs)
	}
	if params.IsTaskFollowup && params.Task == nil && params.TaskID != "" && h.taskRepo != nil {
		params.Task, _ = h.taskRepo.GetByID(ctx, params.TaskID)
	}

	genericRT := h.buildChatActionToolRuntimeFromDefs(params, collector, defs, mode, surface)
	runtime := llmcontracts.CompositeRuntimeTools(hardenedAutomationGitHubRT, llmcontracts.RuntimeToolsFromContext(ctx), params.RuntimeTools, genericRT)
	// Apply task policy after composition so channel/context bundles cannot restore
	// tools excluded from the generic follow-up runtime.
	if params.IsTaskFollowup && runtime != nil {
		createdVia := ""
		if params.Task != nil {
			createdVia = params.Task.CreatedVia
		}
		policy := chatcontrol.TaskToolNames(createdVia)
		// Only the scoped task runtime can authorize a lead to cancel a worker.
		if params.Task == nil || params.Task.ID == "" || h.llmSvc == nil || params.Task.Category == models.CategoryChat {
			delete(policy, "cancel_task")
		}
		// Channel-only tools and lifecycle grants retain their existing authorization.
		defaults := chatcontrol.TaskToolNames("")
		if automationBound {
			delete(policy, "github_comment_on_issue")
		}
		definitions := make([]llmcontracts.RuntimeToolDefinition, 0, len(runtime.Definitions))
		for _, def := range runtime.Definitions {
			if !defaults[def.Name] || policy[def.Name] {
				definitions = append(definitions, def)
			}
		}
		runtime.Definitions = definitions
		base := runtime.Executor
		runtime.Executor = func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
			normalized := strings.ToLower(strings.TrimSpace(name))
			if defaults[normalized] && !policy[normalized] {
				return "", false, false, nil
			}
			if normalized == "list_capabilities" && runtime.HasDefinition(normalized) {
				var summaries []chatcontrol.ActionSummary
				for _, summary := range chatcontrol.ListForContext(mode, surface) {
					if runtime.HasDefinition(summary.Name) {
						summaries = append(summaries, summary)
					}
				}
				return formatCapabilities(summaries, service.SelectedMemoryHandlesFromContext(ctx)), true, false, nil
			}
			return base(ctx, name, input)
		}
	}

	if automationBound && runtime != nil {
		baseExecutor := runtime.Executor
		runtime.Executor = func(toolCtx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
			if strings.EqualFold(strings.TrimSpace(name), "github_comment_on_issue") {
				return "", true, true, errors.New("GitHub issue status comments are disabled for Automation tasks")
			}
			return baseExecutor(toolCtx, name, input)
		}
	}
	if params.IsTaskFollowup && params.Task != nil && h.llmSvc != nil {
		runtime = h.llmSvc.WithSwarmTools(runtime, *params.Task, params.ExecID)
	}
	if params.ManagedBot && runtime != nil {
		runtime.Definitions = slices.DeleteFunc(slices.Clone(runtime.Definitions), func(d llmcontracts.RuntimeToolDefinition) bool { return d.Name == "switch_project" })
		base := runtime.Executor
		runtime.Executor = func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
			if strings.EqualFold(strings.TrimSpace(name), "switch_project") {
				return "", false, false, nil
			}
			return base(ctx, name, input)
		}
	}
	return runtime
}

// startDirectTaskFollowup announces an admitted turn to other open views
// before the worker can stream. Queued turns are announced on promotion.
func (h *Handler) startDirectTaskFollowup(ctx context.Context, task *models.Task, params streamingResponseParams) error {
	if h.broadcaster != nil {
		h.broadcaster.Publish(events.TaskEvent{
			ActorUserID: models.ActorUserID(ctx),
			Type:        events.TaskThreadExecutionStarted,
			ProjectID:   task.ProjectID,
			TaskID:      task.ID,
			TaskName:    task.Title,
			ExecID:      params.ExecID,
		})
	}
	return h.startStreamingResponse(ctx, params)
}

func (h *Handler) startStreamingResponse(ctx context.Context, params streamingResponseParams) error {
	if h.startStreamingResponseOverride != nil {
		return h.startStreamingResponseOverride(params)
	}
	class := update.WorkChat
	if params.IsTaskFollowup {
		class = update.WorkTask
	}
	if params.updateWorkDone == nil && h.updateWorkTracker != nil {
		done, err := h.updateWorkTracker.Start(class)
		if err != nil {
			h.completeWithFailure(ctx, params.ExecID, params.TaskID, err.Error(), 0, params.ChannelReply)
			return err
		}
		params.updateWorkDone = done
	}
	go h.processStreamingResponse(params)
	return nil
}

func deniedRun(err error) bool {
	return errors.Is(err, authz.ErrDenied) || errors.Is(err, persistence.ErrOrgDenied)
}

func (h *Handler) closeTurnOnAccessError(params streamingResponseParams, expected models.ExecutionStatus, cause error) {
	if params.ExecID == "" {
		return
	}
	changed, err := service.CloseExecutionOnAccessError(context.Background(), h.taskRepo, params.TaskID, params.ExecID, expected, cause)
	if err != nil {
		applog.Infof("[handler] closing execution after access check for %s: %v", params.ExecID, err)
		return
	}
	if changed {
		status, message := persistence.AccessErrorOutcome(cause)
		h.publishExecutionTerminal(params.ExecID, status, message)
		// A shared project chat can have another sender waiting. The dispatcher
		// restores and authorizes that sender independently of the previous run.
		sharedChat := params.ProjectID != "" && params.ProjectID != models.AllProjectsID &&
			!params.IsTaskFollowup && !params.TaskScopedChat && params.PageConversation == nil
		if !sharedChat && persistence.IsAccessDenied(cause) {
			params.suppressQueuedTurnPromotion = true
		}
		h.finalizeStreamingTurn(params, "")
	}
}

func (h *Handler) processStreamingResponse(params streamingResponseParams) {
	if params.ProjectID == models.AllProjectsID && !params.IsTaskFollowup {
		params.SystemContext = combineContexts(params.SystemContext, llmprompt.AllProjectsChatContext)
	}
	if params.updateWorkDone != nil {
		defer params.updateWorkDone()
	}
	// Task follow-ups wait for a worker slot. Both chat surfaces already
	// have a running execution when streaming admission begins.
	admissionStatus := models.ExecRunning
	if params.IsTaskFollowup {
		admissionStatus = models.ExecQueued
	}
	baseCtx := context.Background()
	if params.CancellationContext != nil {
		baseCtx = params.CancellationContext
	}
	if params.updateWorkDone != nil && h.updateWorkTracker != nil {
		baseCtx = h.updateWorkTracker.AdmittedContext(baseCtx)
	}
	baseCtx = h.followupAuthorizationContext(baseCtx)
	var watchParent context.Context
	if h.projectAccessSvc != nil && h.organizationSvc != nil {
		user := strings.TrimPrefix(params.PrincipalID, "user:")
		if user == "" && !h.authEnabled() {
			user = models.BootstrapUserID
			params.PrincipalID = "user:" + user
		}
		scoped, err := h.projectAccessSvc.ResourceActor(baseCtx, "task", params.TaskID, params.ProjectID, user)
		if err != nil {
			h.closeTurnOnAccessError(params, admissionStatus, err)
			return
		}
		project, task := params.ProjectID, params.TaskID
		var stop context.CancelFunc
		// WatchRun checks synchronously before starting its periodic checks.
		watchParent = scoped
		baseCtx, stop = authz.WatchRun(scoped, func(c context.Context) error {
			if err := h.projectAccessSvc.Require(c, project, authz.Edit); err != nil {
				return err
			}
			return h.projectAccessSvc.ChatResourceAllowed(c, "task", task)
		})
		defer stop()
		if cause := context.Cause(baseCtx); cause != nil && scoped.Err() == nil {
			h.closeTurnOnAccessError(params, admissionStatus, cause)
			return
		}
	}
	if h.organizationSvc != nil && strings.HasPrefix(params.PrincipalID, "user:") {
		user, err := h.organizationSvc.Store.UserByID(baseCtx, strings.TrimPrefix(params.PrincipalID, "user:"))
		if err == nil && (user == nil || user.Disabled || user.Role == "") {
			err = authz.ErrDenied
		}
		if err != nil {
			h.closeTurnOnAccessError(params, admissionStatus, err)
			return
		}
		baseCtx = models.WithPrincipal(baseCtx, user.Principal)
	}
	if h.projectAccessSvc != nil && isGoalContinuation(params.InputOrigin, params.InputOriginAgent) {
		authorizedCtx, err := h.queuedGoalContinuationContext(baseCtx, models.ThreadInput{GoalID: params.GoalID, TaskID: params.TaskID, Source: models.TaskOriginSystemAgent, OriginAgent: models.AgentSystemKindGoal, AuthorUserID: strings.TrimPrefix(params.PrincipalID, "user:")})
		if err != nil {
			h.closeTurnOnAccessError(params, admissionStatus, err)
			return
		}
		baseCtx = authorizedCtx
	}

	if (params.IsTaskFollowup || isVerifiedChannelRun(params)) && h.projectAccessSvc != nil {
		authorizedCtx, err := h.followupUserContext(baseCtx, strings.TrimPrefix(params.PrincipalID, "user:"))
		if err == nil {
			err = h.requireFollowupAccess(authorizedCtx, params)
		}
		if err != nil {
			h.closeTurnOnAccessError(params, admissionStatus, err)
			return
		}
		baseCtx = authorizedCtx
	}

	if params.PageConversation != nil {
		authorizedCtx, err := h.pagePrincipalContext(baseCtx, params.PrincipalID, params.ProjectID, authz.Edit)
		if err != nil {
			h.closeTurnOnAccessError(params, admissionStatus, err)
			return
		}
		baseCtx = authorizedCtx
	}

	// Memory recall is injected for task-thread followups through the full task
	// lifecycle path below. Interactive chat uses a recall-only lifecycle path so
	// relevant project memory reaches Chat without triggering after_complete memory
	// extraction for Chat prompts/mode-control text.
	timeout := chatProcessingTimeout
	if params.IsTaskFollowup && h.workerSvc != nil {
		if modelTimeout := h.workerSvc.GetModelWorkerTimeout(params.Agent.ID); modelTimeout > 0 {
			timeout = modelTimeout
		}
	}

	waitCtx := baseCtx
	var waitCancel context.CancelFunc
	var waitCancelRegistration uint64
	if params.IsTaskFollowup && h.workerSvc != nil {
		waitCtx, waitCancel = context.WithCancel(baseCtx)
		defer waitCancel()
		waitCancelRegistration = h.registerTaskCancellation(params.TaskID, waitCancel)
		defer func() { h.deregisterTaskCancellation(params.TaskID, waitCancelRegistration) }()
	}
	cleanupWaitCancellation := func() {
		if waitCancel != nil {
			h.deregisterTaskCancellation(params.TaskID, waitCancelRegistration)
			waitCancel()
			waitCancel = nil
		}
	}
	var ctx context.Context
	var cancel context.CancelFunc
	var runtimeCancelRegistration uint64
	runtimeCancelRegistered := false
	preRuntimeCtx := func() context.Context {
		if ctx != nil {
			return ctx
		}
		return baseCtx
	}
	startRuntimeCancellation := func() {
		if ctx != nil {
			return
		}
		var resetInactivity func()
		ctx, cancel, resetInactivity = withInactivityTimeout(waitCtx, timeout)
		ctx = llmcontracts.WithActivityCallback(ctx, resetInactivity)
		if waitCtx.Err() != nil {
			cancel()
		}
		runtimeCancelRegistration = h.registerTaskCancellation(params.TaskID, cancel)
		runtimeCancelRegistered = true
	}
	cleanupRuntimeCancellation := func() {
		if runtimeCancelRegistered {
			h.deregisterTaskCancellation(params.TaskID, runtimeCancelRegistration)
			runtimeCancelRegistered = false
		}
		if cancel != nil {
			cancel()
			cancel = nil
		}
	}
	defer cleanupRuntimeCancellation()
	// A cancellation from the watcher carries the lookup error. Leave user
	// cancellations and timeouts to the normal cancellation path.
	stopIfAccessLost := func(err error) bool {
		if cause := context.Cause(baseCtx); cause != nil && (deniedRun(cause) || (watchParent != nil && watchParent.Err() == nil)) {
			err = cause
		} else if !deniedRun(err) {
			return false
		}
		h.closeTurnOnAccessError(params, admissionStatus, err)
		return true
	}
	completeCancelledBeforeModel := func() {
		defer cleanupWaitCancellation()
		defer cleanupRuntimeCancellation()
		if stopIfAccessLost(nil) {
			return
		}
		h.completeWithCancellation(baseCtx, params.ExecID, params.TaskID, "", 0, 0, 0, params.ChannelReply)
		h.finalizeStreamingTurn(params, "")
	}
	alreadyCancelledBeforeModel := func() bool {
		if params.TaskID != "" {
			if task, err := h.taskRepo.GetByID(preRuntimeCtx(), params.TaskID); err == nil && task != nil && task.Status == models.StatusCancelled {
				applog.Infof("[handler] processStreamingResponse exec=%s task=%s observed cancelled task before model preparation", params.ExecID, params.TaskID)
				return true
			} else if err != nil {
				applog.Infof("[handler] processStreamingResponse exec=%s task=%s error checking task cancellation before model preparation: %v", params.ExecID, params.TaskID, err)
			}
		}
		if params.ExecID != "" {
			if exec, err := h.execRepo.GetByID(persistence.WithExecutionMetadata(preRuntimeCtx()), params.ExecID); err == nil && exec != nil && exec.Status == models.ExecCancelled {
				applog.Infof("[handler] processStreamingResponse exec=%s task=%s observed cancelled execution before model preparation", params.ExecID, params.TaskID)
				return true
			} else if err != nil {
				applog.Infof("[handler] processStreamingResponse exec=%s task=%s error checking execution cancellation before model preparation: %v", params.ExecID, params.TaskID, err)
			}
		}
		return false
	}

	// Enforce global, per-project, and per-model worker constraints for task follow-ups only.
	// Interactive chat (IsTaskFollowup=false) bypasses worker limits so the chat
	// orchestrator stays responsive even when all task workers are busy.
	// Task follow-ups (IsTaskFollowup=true) respect worker limits because they
	// execute code against active tasks and share resources with task workers.
	if params.IsTaskFollowup {
		if h.workerSvc != nil {
			// Dispatch after releasing the slots held by a successful start.
			defer h.workerSvc.DispatchNext()
		}
		for {
			if h.workerSvc != nil {
				if err := h.workerSvc.AcquireWorkerSlots(waitCtx, params.ProjectID, params.Agent.ID); err != nil {
					completeCancelledBeforeModel()
					return
				}
			}
			var progress <-chan struct{}
			if h.swarmSvc != nil && (params.Task == nil || models.IsSwarmChildRole(params.Task.SwarmRole)) {
				progress = h.swarmSvc.FollowupProgress()
			}
			if alreadyCancelledBeforeModel() || waitCtx.Err() != nil {
				if h.workerSvc != nil {
					h.workerSvc.ReleaseWorkerSlots(params.ProjectID, params.Agent.ID)
				}
				completeCancelledBeforeModel()
				return
			}
			// Recheck after every capacity or dependency wait.
			if err := h.requireFollowupAccess(waitCtx, params); err != nil {
				if h.workerSvc != nil {
					h.workerSvc.ReleaseWorkerSlots(params.ProjectID, params.Agent.ID)
				}
				h.closeTurnOnAccessError(params, admissionStatus, err)
				return
			}
			err := h.execRepo.MarkRunning(preRuntimeCtx(), params.ExecID)
			if err == nil {
				if h.workerSvc != nil {
					owned := true
					waitCtx = h.workerSvc.WithWaitCapacity(waitCtx, params.ProjectID, params.Agent.ID, &owned)
					defer func() {
						if owned {
							h.workerSvc.ReleaseWorkerSlots(params.ProjectID, params.Agent.ID)
						}
					}()
				}
				break
			}
			if h.workerSvc != nil {
				h.workerSvc.ReleaseWorkerSlots(params.ProjectID, params.Agent.ID)
			}
			if stopIfAccessLost(err) {
				return
			}
			if progress == nil || !(errors.Is(err, persistence.ErrSwarmNotReady) || errors.Is(err, persistence.ErrSwarmMergerRunning)) {
				// Cancellation can win between the preflight check and MarkRunning.
				if alreadyCancelledBeforeModel() || waitCtx.Err() != nil {
					completeCancelledBeforeModel()
					return
				}
				applog.Infof("[handler] processStreamingResponse exec=%s failed to mark execution running: %v", params.ExecID, err)
				h.completeWithFailure(preRuntimeCtx(), params.ExecID, params.TaskID, err.Error(), 0, params.ChannelReply)
				h.finalizeStreamingTurn(params, "")
				return
			}
			// Keep the same queued execution, but free capacity for its dependencies.
			if h.workerSvc != nil {
				h.workerSvc.DispatchNext()
			}
			select {
			case <-progress:
			case <-waitCtx.Done():
				completeCancelledBeforeModel()
				return
			}
		}
		admissionStatus = models.ExecRunning
		startRuntimeCancellation()

		// Transition task from "queued" to "running" now that worker slots are acquired
		if task, err := h.taskRepo.GetByID(preRuntimeCtx(), params.TaskID); err == nil && task != nil {
			if task.Status == models.StatusCancelled {
				applog.Infof("[handler] processStreamingResponse exec=%s task=%s cancelled while waiting for worker slots", params.ExecID, params.TaskID)
				completeCancelledBeforeModel()
				return
			}
			if task.Status == models.StatusQueued {
				applog.Infof("[handler] processStreamingResponse exec=%s task=%s transitioning from queued to running", params.ExecID, params.TaskID)
				if err := h.taskRepo.UpdateStatus(preRuntimeCtx(), params.TaskID, models.StatusRunning); err != nil {
					if stopIfAccessLost(err) {
						return
					}
					applog.Infof("[handler] processStreamingResponse exec=%s task=%s failed to update status to running: %v", params.ExecID, params.TaskID, err)
				}
			}
		}
		if ctx.Err() != nil {
			applog.Infof("[handler] processStreamingResponse exec=%s task=%s cancelled before model preparation: %v", params.ExecID, params.TaskID, ctx.Err())
			completeCancelledBeforeModel()
			return
		}
		// The initial start event may precede worker admission. Refresh the
		// queue after MarkRunning has committed, without remounting the transcript.
		if h.workerSvc != nil && h.broadcaster != nil {
			h.broadcaster.Publish(events.TaskEvent{Type: events.TaskThreadExecutionRunning, ProjectID: params.ProjectID, TaskID: params.TaskID, ExecID: params.ExecID})
		}
	}

	startRuntimeCancellation()
	var steeringWakeup <-chan struct{}
	if h.threadInputRepo != nil {
		var unsubscribeSteeringWakeup func()
		steeringWakeup, unsubscribeSteeringWakeup = h.threadInputRepo.SubscribeSteeringWakeups(params.ExecID)
		defer unsubscribeSteeringWakeup()
	}
	if stopIfAccessLost(nil) {
		return
	}
	if tools, err := h.channelMessageRouter.ForWork(params.TaskID, params.ExecID).BotWorkTools(ctx, params.ChannelReply); err != nil {
		h.completeWithFailure(ctx, params.ExecID, params.TaskID, "Channel authorization unavailable", 0, params.ChannelReply)
		h.finalizeStreamingTurn(params, "")
		return
	} else if tools != nil {
		params.ManagedBot = true
		if params.RuntimeTools == nil {
			params.RuntimeTools = tools
		}
	}
	if err := h.prepareAutomationTaskFollowup(ctx, &params); err != nil {
		applog.Infof("[handler] processStreamingResponse exec=%s task=%s Automation follow-up context error: %v", params.ExecID, params.TaskID, err)
		if stopIfAccessLost(err) {
			return
		}
		h.completeWithFailure(ctx, params.ExecID, params.TaskID, err.Error(), 0, params.ChannelReply)
		h.finalizeStreamingTurn(params, "")
		return
	}
	if params.AutomationContext != nil {
		ctx = service.WithAutomationContext(ctx, *params.AutomationContext)
		if params.TaskID != "" && params.ExecID != "" {
			ctx = service.WithAutomationExecution(ctx, params.TaskID, params.ExecID)
		}
	}
	if ctx.Err() != nil {
		applog.Infof("[handler] processStreamingResponse exec=%s task=%s cancelled before model preparation: %v", params.ExecID, params.TaskID, ctx.Err())
		completeCancelledBeforeModel()
		return
	}
	if alreadyCancelledBeforeModel() {
		completeCancelledBeforeModel()
		return
	}
	if params.IsTaskFollowup {
		h.resumeUserStoppedGoalForManualStart(ctx, params.TaskID, params.InputOrigin, params.InputOriginAgent)
		h.reactivateAchievedGoalForManualFollowup(ctx, params.TaskID, params.InputOrigin, params.InputOriginAgent)
	}

	chatMode := params.ChatMode
	if chatMode == "" {
		chatMode = models.ChatModeOrchestrate
	}
	// Load deferred history before attachment recovery and lifecycle selection.
	// Both need the same historical files that the model will receive.
	if params.DeferHistoryLoad && params.IsTaskFollowup && params.Task != nil {
		priorExecs, err := h.execRepo.ListByTaskChronologicalLimit(persistence.WithModelHistory(ctx, params.Agent.Provider), params.TaskID, taskThreadHistoryLimit)
		if err != nil {
			if stopIfAccessLost(err) {
				return
			}
			h.completeWithFailure(ctx, params.ExecID, params.TaskID, "Load conversation history: "+err.Error(), 0, params.ChannelReply)
			h.finalizeStreamingTurn(params, "")
			return
		}
		params.ChatHistory = filterChatHistory(priorExecs, params.ExecID)
	}
	lifecycleFiles, attachmentErr := h.prepareChatAttachmentContext(ctx, &params)
	if attachmentErr != nil {
		if stopIfAccessLost(attachmentErr) {
			return
		}
		h.completeWithFailure(ctx, params.ExecID, params.TaskID, attachmentErr.Error(), 0, params.ChannelReply)
		h.finalizeStreamingTurn(params, "")
		return
	}
	ctx = service.WithAttachedFiles(ctx, lifecycleFiles)
	agentDef := h.resolveTaskAgentDefinitionForTask(ctx, params.TaskID, params.AgentDefinition)
	params.AgentDefinition = agentDef
	ctx = llmcontracts.WithChatMode(ctx, chatMode)
	// Lifecycle integration for task-thread followups: lifecycle hooks must run on
	// every model turn including followups. Without this block, followups would
	// never see selected skills, skill runtime tools, or the available-skills
	// catalog. Interactive chat runs recall and attached-file skill selection;
	// it intentionally skips after_complete extraction so Chat prompts and mode
	// control text are not written back to managed memory.
	var lifecycleAfter func(err error, chatContext llmcontracts.ChatContext)
	if params.TaskID != "" {
		if task, terr := h.taskRepo.GetByID(ctx, params.TaskID); terr == nil && task != nil {
			if params.IsTaskFollowup && h.workerSvc != nil {
				ctx = service.WithTaskThreadLifecycleTurnPrompt(ctx, params.Message)
				turn := h.workerSvc.PrepareLifecycleTurn(ctx, *task)
				ctx = turn.Ctx
				lifecycleAfter = turn.AfterComplete
			} else if !params.IsTaskFollowup {
				chatTask := *task
				chatTask.Prompt = params.Message
				ctx = h.prepareChatMemoryRecall(ctx, chatTask)
			}
		}
	}

	actionCollector := newChatActionSummaryCollector()
	// Inject request-scoped action tools when the provider supports runtime tool
	// calling. Tool definitions are derived from the canonical chatcontrol registry
	// filtered by mode and surface. In plan mode only read actions are available.
	// Runtime action definitions are attached only when the concrete provider can
	// invoke them. Model text is never parsed as an action fallback.
	// Build these after lifecycle preparation so task follow-up capabilities see
	// selected memory handles/tools from the router.
	//
	// For channel surfaces (Discord, Slack, Telegram, Email), params.RuntimeTools
	// carries a complete channel-specific runtime pre-built by the channel service.
	// Using it directly ensures switch_project and other channel-sensitive tools
	// execute the channel service handler (with persistence) rather than the
	// generic handler.
	supportsRuntimeTools := h.supportsChatActionTools(ctx, params.Agent)
	if supportsRuntimeTools {
		surface := params.Surface
		if surface == "" {
			surface = chatcontrol.SurfaceWeb
		}
		var defs []llmcontracts.RuntimeToolDefinition
		if params.IsTaskFollowup {
			includeMemoryView := len(service.SelectedMemoryHandlesFromContext(ctx)) > 0 && !runtimeToolDefinitionsInclude(llmcontracts.RuntimeToolsFromContext(ctx), "memory_view")
			defs = filterTaskThreadRuntimeToolDefs(chatcontrol.ToolDefsForContext(models.ChatModeOrchestrate, surface, true), agentDef, includeMemoryView)
		} else {
			defs = chatToolDefsForProject(params, chatMode, surface, chatMode == models.ChatModeOrchestrate)
			if agentDef != nil {
				defs = filterAssignedAgentRuntimeToolDefs(defs, agentDef)
			}
		}
		if params.RuntimeTools != nil && len(params.RuntimeTools.Definitions) > 0 {
			// Automation-specific GitHub handlers take priority over channel and
			// generic handlers. Channel-specific handlers retain priority for all
			// other tools and generic handlers remain the final fallback.
			merged := h.buildStreamingResponseActionRuntime(ctx, params, actionCollector, defs, chatMode, surface)
			ctx = llmcontracts.WithRuntimeTools(ctx, merged)
			applog.Infof("[handler] processStreamingResponse exec=%s injected channel+generic runtime action tools surface=%s followup=%v channel_defs=%d generic_defs=%d",
				params.ExecID, surface, params.IsTaskFollowup, len(params.RuntimeTools.Definitions), len(defs))
		} else if len(defs) > 0 {
			rt := h.buildStreamingResponseActionRuntime(ctx, params, actionCollector, defs, chatMode, surface)
			ctx = llmcontracts.WithRuntimeTools(ctx, rt)
			applog.Infof("[handler] processStreamingResponse exec=%s injected %d runtime action tools mode=%s surface=%s followup=%v",
				params.ExecID, len(defs), chatMode, surface, params.IsTaskFollowup)
		}
		if params.IsTaskFollowup && params.Task != nil && h.llmSvc != nil {
			bootstrapRT := h.llmSvc.AutomationBootstrapRuntimeTools(ctx, *params.Task)
			if bootstrapRT != nil {
				ctx = llmcontracts.WithRuntimeTools(ctx, llmcontracts.CompositeRuntimeTools(llmcontracts.RuntimeToolsFromContext(ctx), bootstrapRT))
			}
		}
	}
	if params.IsTaskFollowup && supportsRuntimeTools && h.computerSvc != nil && params.ChatMode != models.ChatModePlan {
		ctx = llmcontracts.WithRuntimeTools(ctx, llmcontracts.CompositeRuntimeTools(llmcontracts.RuntimeToolsFromContext(ctx), h.computerSvc.RuntimeTools(llmcontracts.WithArtifactExecutionID(ctx, params.ExecID), params.ProjectID, params.TaskID)))
	}
	if tools := llmcontracts.RuntimeToolsFromContext(ctx); tools != nil {
		ctx = llmcontracts.WithRuntimeTools(ctx, service.GuardSteeredTools(tools, h.threadInputRepo, params.ExecID))
	}
	// Lazy-load system context and work dir for task-thread
	// follow-ups that set DeferHistoryLoad. TaskThreadSend sets this flag so
	// the HTTP handler can return immediately. History was loaded above before
	// attachment recovery; the remaining DB/FS work runs after lifecycle hooks.
	if params.DeferHistoryLoad && params.IsTaskFollowup && params.Task != nil {
		agentDefForSys := params.AgentDefinition // already resolved above
		sysCtx := combineContexts(
			buildThreadSystemContext(params.Task.Title, len(params.ChatHistory) > 0, ""),
			h.taskGoalContext(ctx, params.Task.ID, agentDefForSys),
		)
		workDir, worktreeCtx, workDirErr := h.resolveWorktreeWorkDir(ctx, params.Task)
		if workDirErr != nil {
			applog.Infof("[handler] processStreamingResponse exec=%s deferred worktree error: %v", params.ExecID, workDirErr)
			if stopIfAccessLost(workDirErr) {
				return
			}
			h.completeWithFailure(ctx, params.ExecID, params.TaskID, workDirErr.Error(), 0)
			if lifecycleAfter != nil {
				lifecycleAfter(workDirErr, llmcontracts.ChatContext{})
			}
			h.finalizeStreamingTurn(params, "")
			return
		}
		params.SystemContext = combineContexts(sysCtx, worktreeCtx)
		params.WorkDir = workDir

	}

	// Preparation may have waited on Git or lifecycle hooks. Recheck the
	// current grant before the first provider call, not just the watcher tick.
	checkTurnAccess := func() error {
		if h.projectAccessSvc == nil || ctx.Err() != nil {
			return nil
		}
		if params.IsTaskFollowup || isVerifiedChannelRun(params) {
			return h.requireFollowupAccess(ctx, params)
		}
		return h.projectAccessSvc.Require(ctx, params.ProjectID, authz.Edit)
	}
	if err := checkTurnAccess(); err != nil {
		h.closeTurnOnAccessError(params, admissionStatus, err)
		return
	}
	if stopIfAccessLost(nil) {
		return
	}

	applog.Infof("[handler] processStreamingResponse exec=%s task=%s agent=%s model=%s followup=%v history=%d",
		params.ExecID, params.TaskID, params.Agent.Name, params.Agent.Model, params.IsTaskFollowup, len(params.ChatHistory))

	service.CaptureHookBaseline(ctx, params.WorkDir, params.ExecID)
	stopDiffBroadcast, diffBroadcastDone := h.startFollowupDiffSnapshotBroadcast(ctx, params.TaskID, params.ExecID, params.WorkDir, params.IsTaskFollowup)

	var result llmcontracts.AgentResult
	var err error
	var pendingSteering preparedSteeringBatch
	var attemptSteering preparedSteeringBatch
	var steeringCallbackParams *streamingResponseParams
	steeringCallback := func(callbackCtx context.Context) (string, error) {
		if steeringCallbackParams == nil {
			return "", nil
		}
		batch, steeringErr := h.claimPendingTextSteeringInputs(callbackCtx, steeringCallbackParams)
		if steeringErr != nil || batch.count() == 0 {
			return "", steeringErr
		}
		pendingSteering.inputs = append(pendingSteering.inputs, batch.inputs...)
		attemptSteering.inputs = append(attemptSteering.inputs, batch.inputs...)
		return taskmention.Prompt(service.FormatQueuedSteeringText(batch.inputs)), nil
	}
	localSteeringCallback := func(callbackCtx context.Context) (llmcontracts.LocalSteeringInput, error) {
		if steeringCallbackParams == nil {
			return llmcontracts.LocalSteeringInput{}, nil
		}
		attachmentStart := len(steeringCallbackParams.ImageAttachments)
		batch, steeringErr := h.claimPendingSteeringInputs(callbackCtx, steeringCallbackParams)
		if steeringErr != nil || batch.count() == 0 {
			return llmcontracts.LocalSteeringInput{}, steeringErr
		}
		messages := make([]llmcontracts.LocalSteeringMessage, 0, len(batch.inputs))
		for _, input := range batch.inputs {
			var attachments []models.Attachment
			if input.AttachmentSessionID != "" {
				_, attachments, _ = h.previewSteeringAttachments(input.AttachmentSessionID, params.ExecID, params.Agent.Provider)
			}
			messages = append(messages, llmcontracts.LocalSteeringMessage{Text: taskmention.Prompt(input.Content), Attachments: attachments})
		}
		steeringCallbackParams.ImageAttachments = steeringCallbackParams.ImageAttachments[:attachmentStart]
		pendingSteering.inputs = append(pendingSteering.inputs, batch.inputs...)
		attemptSteering.inputs = append(attemptSteering.inputs, batch.inputs...)
		text := service.FormatQueuedSteeringText(batch.inputs)
		steeringCallbackParams.lifecycleUserMessage = text
		commit := h.preparedSteeringCommit(params, batch)
		return llmcontracts.LocalSteeringInput{Messages: messages, Commit: func(commitCtx context.Context, history []any) error {
			if err := commit(commitCtx, history); err != nil {
				return err
			}
			pendingSteering = removePreparedSteeringInputs(pendingSteering, batch)
			attemptSteering = removePreparedSteeringInputs(attemptSteering, batch)
			return nil
		}}, nil
	}
	start := time.Now()
	finalizeLifecycle := func(runErr error, chatContext llmcontracts.ChatContext) {
		if lifecycleAfter != nil {
			lifecycleAfter(runErr, chatContext)
		}
		if stopDiffBroadcast != nil {
			close(stopDiffBroadcast)
			stopDiffBroadcast = nil
			if diffBroadcastDone != nil {
				<-diffBroadcastDone
				diffBroadcastDone = nil
			}
		}
	}
	firstModelCall := true
modelLoop:
	for {
		// Sample fresh input before draining an early steer.
		if pendingSteering.count() == 0 && !(firstModelCall && params.Agent.Provider == models.ProviderOpenAI) {
			preparedBefore, steeringErr := h.preparePendingSteeringInputs(ctx, &params, "")
			if steeringErr != nil {
				applog.Infof("[handler] processStreamingResponse exec=%s error preparing steering before model call: %v", params.ExecID, steeringErr)
				h.requeuePendingSteeringForExecution(ctx, params.ExecID)
				err = steeringErr
				break modelLoop
			}
			if preparedBefore.count() > 0 {
				applog.Infof("[handler] processStreamingResponse exec=%s prepared %d steering inputs before model call", params.ExecID, preparedBefore.count())
				pendingSteering = preparedBefore
			}
		}
		requestImageAttachments := params.ImageAttachments
		params.ImageAttachments = nil
		steeringCallbackParams = &params
		attemptSteering = preparedSteeringBatch{}
		ctx = llmcontracts.WithSteeringCallback(ctx, steeringCallback)
		ctx = llmcontracts.WithLocalSteeringCallback(ctx, localSteeringCallback)
		if h.threadInputRepo != nil {
			ctx = llmcontracts.WithSteeringPendingCheck(ctx, func(checkCtx context.Context) (bool, error) {
				return h.threadInputRepo.HasPendingSteering(checkCtx, params.ExecID)
			})
		}
		ctx = llmcontracts.WithSteeringRetryResetCallback(ctx, func(callbackCtx context.Context) error {
			if attemptSteering.count() == 0 || h.threadInputRepo == nil {
				return nil
			}
			if err := h.threadInputRepo.RestorePreparedSteering(callbackCtx, preparedSteeringInputIDs(attemptSteering), params.ExecID, params.ExecID); err != nil {
				return err
			}
			pendingSteering = removePreparedSteeringInputs(pendingSteering, attemptSteering)
			attemptSteering = preparedSteeringBatch{}
			return nil
		})
		if ctx.Err() != nil {
			h.requeuePendingSteeringForExecution(ctx, params.ExecID)
			pendingSteering = preparedSteeringBatch{}
			steeringCallbackParams = nil
			attemptSteering = preparedSteeringBatch{}
			err = ctx.Err()
			break
		}
		// Publish and refresh before any provider builds its attachment context.
		if pendingSteering.count() > 0 {
			if deliveryErr := h.prepareSteeringAttachmentDelivery(ctx, params, &pendingSteering); deliveryErr != nil {
				h.requeueUncommittedSteering(ctx, params.ExecID, pendingSteering)
				err = deliveryErr
				break modelLoop
			}
		}
		requestCtx := llmcontracts.WithTransportScope(ctx, streamingTransportScopeForUser(ctx, params))
		if h.threadInputRepo != nil && params.ExecID != "" {
			requestCtx = llmcontracts.WithBeforeModelSend(requestCtx, func(sendCtx context.Context) error {
				return h.threadInputRepo.CheckSteeringDelivery(sendCtx, params.ExecID, preparedSteeringInputIDs(pendingSteering))
			})
		}
		requestCtx = params.withAttachmentContext(requestCtx)
		requestCtx = channelcontext.With(requestCtx, h.channelMessageRouter.ForWork(params.TaskID, params.ExecID).ChannelContext(requestCtx, params.ProjectID))
		requestCtx = llmcontracts.WithInitialSteeringCommit(requestCtx, nil)
		if params.Agent.Provider == models.ProviderOpenAI && pendingSteering.count() > 0 {
			batch := preparedSteeringBatch{inputs: append([]models.ThreadInput(nil), pendingSteering.inputs...), attachmentFinishes: pendingSteering.attachmentFinishes}
			commit := h.preparedSteeringCommit(params, batch)
			requestCtx = llmcontracts.WithInitialSteeringCommit(requestCtx, func(commitCtx context.Context, history []any) error {
				if err := commit(commitCtx, history); err != nil {
					return err
				}
				pendingSteering = removePreparedSteeringInputs(pendingSteering, batch)
				return nil
			})
		}
		requestCtx = llmcontracts.WithRetrySourceExecutionID(requestCtx, params.RetrySourceExecutionID)
		requestCtx = service.WithDirectUsageProject(requestCtx, params.ProjectID)
		requestCtx = llmcontracts.WithMidTurnSteeringWakeup(requestCtx, steeringWakeup)
		if params.lifecycleUserMessage != "" {
			requestCtx = llmcontracts.WithLifecycleCompletionUserMessage(requestCtx, params.lifecycleUserMessage)
		}
		// Steering is owned by the active agentic turn. Active model
		// sampling and its completed tools finish before pending input is drained.
		render := h.mentionRenderer(requestCtx, params.ProjectID)
		systemContext := params.SystemContext
		if params.IsTaskFollowup && params.Task != nil {
			systemContext += service.SwarmInstructions(*params.Task)
		}
		prompt := render(params.Message)
		if params.IsTaskFollowup {
			requestCtx, err = h.llmSvc.WithTaskMailbox(requestCtx, params.TaskID, params.ExecID)
			if err != nil {
				break modelLoop
			}
		}
		result, err = h.llmSvc.CallAgentDirectStreamingDetailed(
			requestCtx, prompt, requestImageAttachments, params.Agent,
			params.ExecID, historyForModel(params.ChatHistory, render), systemContext,
			params.WorkDir, agentDef, params.IsTaskFollowup,
		)
		if err == nil && params.IsTaskFollowup && requestCtx.Err() == nil {
			err = service.AcknowledgeTaskMail(requestCtx)
		}
		firstModelCall = false
		steeringCallbackParams = nil
		attemptSteering = preparedSteeringBatch{}
		// A provider can return before the next permission watcher tick.
		if accessErr := checkTurnAccess(); accessErr != nil {
			finishSteeringAttachments(pendingSteering, false)
			h.closeTurnOnAccessError(params, admissionStatus, accessErr)
			return
		}
		if err != nil || ctx.Err() != nil {
			finishSteeringAttachments(pendingSteering, false)
			if stopIfAccessLost(err) {
				return
			}
			if h.threadInputRepo != nil {
				if markErr := h.threadInputRepo.MarkProviderSteeringAmbiguous(steeringCleanupContext(ctx), params.ExecID, ambiguousSteeringIDs(err)); markErr != nil {
					applog.Infof("[handler] processStreamingResponse exec=%s error preserving ambiguous OpenAI steering: %v", params.ExecID, markErr)
				}
				if clearErr := h.threadInputRepo.ClearProviderSteering(steeringCleanupContext(ctx), params.ExecID, failedSteeringIDs(err)); clearErr != nil {
					applog.Infof("[handler] processStreamingResponse exec=%s error clearing failed OpenAI steering: %v", params.ExecID, clearErr)
				}
			}
			h.requeuePendingSteeringForExecution(ctx, params.ExecID)
			pendingSteering = preparedSteeringBatch{}
			break
		}
		if err := h.commitPreparedSteeringInputs(ctx, params, pendingSteering); err != nil {
			if stopIfAccessLost(err) {
				return
			}
			h.requeueUncommittedSteering(ctx, params.ExecID, pendingSteering)
			pendingSteering = preparedSteeringBatch{}
			finalizeLifecycle(err, result.ChatContext)
			applog.Infof("[handler] processStreamingResponse exec=%s error committing steering after successful model call: %v", params.ExecID, err)
			h.completeWithFailure(ctx, params.ExecID, params.TaskID, err.Error(), time.Since(start).Milliseconds(), params.TelegramInitialAckMessageID, params.ChannelReply)
			h.finalizeStreamingTurn(params, result.Output)
			return
		}
		pendingSteering = preparedSteeringBatch{}
		preparedAfter, steeringErr := h.preparePendingSteeringInputs(ctx, &params, result.Output)
		if steeringErr != nil {
			applog.Infof("[handler] processStreamingResponse exec=%s error preparing steering after model call: %v", params.ExecID, steeringErr)
			h.requeuePendingSteeringForExecution(ctx, params.ExecID)
			err = steeringErr
			break modelLoop
		}
		if preparedAfter.count() == 0 {
			latePrepared, lateErr := h.waitForFinalSteeringInputs(ctx, &params, result.Output)
			if lateErr != nil {
				applog.Infof("[handler] processStreamingResponse exec=%s error preparing final steering before completion: %v", params.ExecID, lateErr)
				h.requeuePendingSteeringForExecution(ctx, params.ExecID)
				err = lateErr
				break modelLoop
			}
			if latePrepared.count() == 0 {
				break modelLoop
			}
			preparedAfter = latePrepared
		}
		pendingSteering = preparedAfter
		applog.Infof("[handler] processStreamingResponse exec=%s prepared %d steering inputs for continuation", params.ExecID, pendingSteering.count())
	}
	if stopIfAccessLost(err) {
		return
	}
	durationMs := time.Since(start).Milliseconds()
	output := result.Output
	textOnlyOutput := result.TextOnlyOutput
	tokensUsed := result.Usage.TotalTokens

	if err != nil {
		status := string(models.ExecFailed)
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			status = string(models.ExecCancelled)
		}
		h.recordStreamingUsage(ctx, params, result, status, err.Error(), durationMs)
		finalizeLifecycle(err, result.ChatContext)
		applog.Infof("[handler] processStreamingResponse exec=%s task=%s LLM call failed after %dms: %v", params.ExecID, params.TaskID, durationMs, err)
		// When max_tokens is hit, partial output is returned. Preserve it in the
		// execution so the user can see what work was done before the limit.
		if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			h.completeWithCancellation(ctx, params.ExecID, params.TaskID, output, tokensUsed, durationMs, params.TelegramInitialAckMessageID, params.ChannelReply)
		} else if output != "" {
			applog.Infof("[handler] processStreamingResponse exec=%s max_tokens failure, preserving partial output (%d bytes)", params.ExecID, len(output))
			h.completeWithFailureAndOutput(ctx, params.ExecID, params.TaskID, err.Error(), output, tokensUsed, durationMs, params.TelegramInitialAckMessageID, params.ChannelReply)
		} else {
			h.completeWithFailure(ctx, params.ExecID, params.TaskID, err.Error(), durationMs, params.TelegramInitialAckMessageID, params.ChannelReply)
		}
		h.finalizeStreamingTurn(params, output)
		return
	}
	// Check context before final status processing.
	if ctx.Err() != nil {
		finalizeLifecycle(ctx.Err(), result.ChatContext)
		applog.Infof("[handler] processStreamingResponse exec=%s task=%s context cancelled, skipping final status processing", params.ExecID, params.TaskID)
		h.completeWithCancellation(ctx, params.ExecID, params.TaskID, output, tokensUsed, durationMs, params.TelegramInitialAckMessageID, params.ChannelReply)
		h.finalizeStreamingTurn(params, output)
		return
	}

	if params.IsTaskFollowup {
		statusCheckOutput := textOnlyOutput
		if statusCheckOutput == "" {
			statusCheckOutput = output
		}
		if reason, found := llmoutput.ExtractMarker(statusCheckOutput, "[STATUS: FAILED |"); found {
			finalizeLifecycle(errors.New(reason), result.ChatContext)
			applog.Infof("[handler] processStreamingResponse exec=%s task=%s agent reported STATUS FAILED reason=%q", params.ExecID, params.TaskID, reason)
			h.recordStreamingUsage(ctx, params, result, string(models.ExecFailed), reason, durationMs)
			h.completeWithFailureAndOutput(ctx, params.ExecID, params.TaskID, reason, output, tokensUsed, durationMs, params.TelegramInitialAckMessageID, params.ChannelReply)
			h.finalizeStreamingTurn(params, output)
			return
		}
	}

	applog.Infof("[handler] processStreamingResponse exec=%s task=%s success tokens=%d duration=%dms output_len=%d",
		params.ExecID, params.TaskID, tokensUsed, durationMs, len(output))

	if replayErr := h.persistSteeringReplayHistory(ctx, params, result.Output); replayErr != nil {
		if stopIfAccessLost(replayErr) {
			return
		}
		finalizeLifecycle(replayErr, result.ChatContext)
		applog.Infof("[handler] processStreamingResponse exec=%s error preserving steering replay history: %v", params.ExecID, replayErr)
		h.completeWithFailure(ctx, params.ExecID, params.TaskID, replayErr.Error(), durationMs, params.TelegramInitialAckMessageID, params.ChannelReply)
		h.finalizeStreamingTurn(params, output)
		return
	}
	completionOutcome, completionErr := h.completeTaskSuccess(ctx, params.ExecID, params.TaskID, output, params.WorkDir, tokensUsed, durationMs, params.TelegramInitialAckMessageID, params.ChannelReply)
	if completionErr != nil {
		if stopIfAccessLost(completionErr) {
			return
		}
		finalizeLifecycle(completionErr, result.ChatContext)
		applog.Infof("[handler] processStreamingResponse exec=%s task=%s completion policy failed: %v", params.ExecID, params.TaskID, completionErr)
		status := h.completeWithFinalizationError(ctx, params.ExecID, params.TaskID, completionErr, output, tokensUsed, durationMs, params.TelegramInitialAckMessageID, params.ChannelReply)
		h.recordStreamingUsage(ctx, params, result, string(status), completionErr.Error(), durationMs)
		h.finalizeStreamingTurn(params, output)
		return
	}
	if completionOutcome == persistence.CompleteSuccessCompleted {
		h.recordStreamingUsage(ctx, params, result, string(models.ExecCompleted), "", durationMs)
	}
	if completionOutcome == persistence.CompleteSuccessAlreadyTerminal {
		finalizeLifecycle(nil, result.ChatContext)
		h.finalizeStreamingTurn(params, output)
		return
	}
	if completionOutcome == persistence.CompleteSuccessPendingSteering {
		prepared, steeringErr := h.preparePendingTextSteeringInputsFromPersistedReplay(ctx, &params, output)
		if steeringErr != nil {
			finalizeLifecycle(steeringErr, result.ChatContext)
			h.requeuePendingSteeringForExecution(ctx, params.ExecID)
			applog.Infof("[handler] processStreamingResponse exec=%s error preparing steering after deferred completion: %v", params.ExecID, steeringErr)
			h.completeWithFailure(ctx, params.ExecID, params.TaskID, steeringErr.Error(), durationMs, params.TelegramInitialAckMessageID, params.ChannelReply)
			h.finalizeStreamingTurn(params, output)
			return
		}
		if prepared.count() > 0 {
			applog.Infof("[handler] processStreamingResponse exec=%s prepared %d text steering inputs after deferred completion; continuing active turn", params.ExecID, prepared.count())
			pendingSteering = prepared
			goto modelLoop
		}
		applog.Infof("[handler] processStreamingResponse exec=%s completion deferred with no text steering; requeueing remaining steering inputs", params.ExecID)
		h.requeuePendingSteeringForExecution(ctx, params.ExecID)
		completionOutcome, completionErr = h.completeTaskSuccess(ctx, params.ExecID, params.TaskID, output, params.WorkDir, tokensUsed, durationMs, params.TelegramInitialAckMessageID, params.ChannelReply)
		if completionErr != nil {
			finalizeLifecycle(completionErr, result.ChatContext)
			status := h.completeWithFinalizationError(ctx, params.ExecID, params.TaskID, completionErr, output, tokensUsed, durationMs, params.TelegramInitialAckMessageID, params.ChannelReply)
			h.recordStreamingUsage(ctx, params, result, string(status), completionErr.Error(), durationMs)
			h.finalizeStreamingTurn(params, output)
			return
		}
		if completionOutcome == persistence.CompleteSuccessAlreadyTerminal {
			finalizeLifecycle(nil, result.ChatContext)
			h.finalizeStreamingTurn(params, output)
			return
		}
		if completionOutcome != persistence.CompleteSuccessCompleted {
			completionErr := errors.New("failed to complete response after steering check")
			finalizeLifecycle(completionErr, result.ChatContext)
			h.completeWithFailure(ctx, params.ExecID, params.TaskID, completionErr.Error(), durationMs, params.TelegramInitialAckMessageID, params.ChannelReply)
			h.finalizeStreamingTurn(params, output)
			return
		}
		h.recordStreamingUsage(ctx, params, result, string(models.ExecCompleted), "", durationMs)
	}
	finalizeLifecycle(nil, result.ChatContext)
	if params.IsTaskFollowup {
		statusCheckOutput := textOnlyOutput
		if statusCheckOutput == "" {
			statusCheckOutput = output
		}
		if reason, found := llmoutput.ExtractMarker(statusCheckOutput, "[STATUS: NEEDS_FOLLOWUP |"); found {
			task, taskErr := h.taskRepo.GetByID(ctx, params.TaskID)
			if taskErr != nil {
				applog.Infof("[handler] processStreamingResponse exec=%s task=%s error loading task for followup alert: %v", params.ExecID, params.TaskID, taskErr)
			} else if task != nil && h.alertSvc != nil {
				if alertErr := h.alertSvc.CreateTaskNeedsFollowupAlert(ctx, task.ProjectID, task.ID, params.ExecID, task.Title, reason); alertErr != nil {
					applog.Infof("[handler] processStreamingResponse exec=%s task=%s error creating followup alert: %v", params.ExecID, params.TaskID, alertErr)
				}
			}
		}
	}

	h.finalizeStreamingTurn(params, output)
}

type preparedSteeringBatch struct {
	inputs             []models.ThreadInput
	attachmentFinishes map[string]func(bool)
}

type ambiguousSteeringError interface {
	AmbiguousSteeringIDs() []string
}

type failedSteeringError interface {
	FailedSteeringIDs() []string
}

func ambiguousSteeringIDs(err error) []string {
	var target ambiguousSteeringError
	if err == nil || !errors.As(err, &target) {
		return nil
	}
	return target.AmbiguousSteeringIDs()
}

func failedSteeringIDs(err error) []string {
	var target failedSteeringError
	if err == nil || !errors.As(err, &target) {
		return nil
	}
	return target.FailedSteeringIDs()
}

func (b preparedSteeringBatch) count() int {
	return len(b.inputs)
}

func preparedSteeringInputIDs(batch preparedSteeringBatch) []string {
	ids := make([]string, 0, batch.count())
	for _, input := range batch.inputs {
		ids = append(ids, input.ID)
	}
	return ids
}

func removePreparedSteeringInputs(batch, remove preparedSteeringBatch) preparedSteeringBatch {
	if batch.count() == 0 || remove.count() == 0 {
		return batch
	}
	removeIDs := make(map[string]struct{}, len(remove.inputs))
	for _, input := range remove.inputs {
		removeIDs[input.ID] = struct{}{}
	}
	kept := batch.inputs[:0]
	for _, input := range batch.inputs {
		if _, ok := removeIDs[input.ID]; !ok {
			kept = append(kept, input)
		}
	}
	return preparedSteeringBatch{inputs: kept, attachmentFinishes: batch.attachmentFinishes}
}

func (h *Handler) waitForFinalSteeringInputs(ctx context.Context, params *streamingResponseParams, previousAssistantOutput string) (preparedSteeringBatch, error) {
	if h.threadInputRepo == nil || params == nil || params.ExecID == "" {
		return preparedSteeringBatch{}, nil
	}
	deadline := time.NewTimer(finalSteeringGracePeriod)
	defer deadline.Stop()
	poll := time.NewTicker(finalSteeringPollInterval)
	defer poll.Stop()
	for {
		// The provider call is idle here, so attachment-bearing input can safely
		// become the next request in the same active turn.
		prepared, err := h.preparePendingSteeringInputs(ctx, params, previousAssistantOutput)
		if prepared.count() > 0 || err != nil {
			return prepared, err
		}
		select {
		case <-ctx.Done():
			return preparedSteeringBatch{}, ctx.Err()
		case <-deadline.C:
			return preparedSteeringBatch{}, nil
		case <-poll.C:
		}
	}
}

func (h *Handler) claimPendingSteeringInputs(ctx context.Context, params *streamingResponseParams) (preparedSteeringBatch, error) {
	return h.claimPendingSteeringInputsWithOptions(ctx, params, false)
}

func (h *Handler) claimPendingTextSteeringInputs(ctx context.Context, params *streamingResponseParams) (preparedSteeringBatch, error) {
	return h.claimPendingSteeringInputsWithOptions(ctx, params, true)
}

func (h *Handler) claimPendingSteeringInputsWithOptions(ctx context.Context, params *streamingResponseParams, textOnly bool) (preparedSteeringBatch, error) {
	if h.threadInputRepo == nil || params == nil || params.ExecID == "" {
		return preparedSteeringBatch{}, nil
	}
	var inputs []models.ThreadInput
	var err error
	if textOnly {
		inputs, err = h.threadInputRepo.PreparePendingTextSteering(ctx, params.ExecID, params.ExecID)
	} else {
		inputs, err = h.threadInputRepo.PreparePendingSteering(ctx, params.ExecID, params.ExecID)
	}
	if err != nil {
		return preparedSteeringBatch{}, err
	}
	if len(inputs) == 0 {
		return preparedSteeringBatch{}, nil
	}
	prepared := make([]models.ThreadInput, 0, len(inputs))
	for _, input := range inputs {
		if textOnly && input.AttachmentSessionID != "" {
			continue
		}
		if input.AttachmentSessionID != "" {
			attachmentContext, imageAttachments, attErr := h.previewSteeringAttachments(input.AttachmentSessionID, params.ExecID, params.Agent.Provider)
			if attErr != nil {
				applog.Infof("[handler] claimPendingSteeringInputs exec=%s input=%s attachment preview error: %v", params.ExecID, input.ID, attErr)
				attachmentContext = fmt.Sprintf("⚠️ Attachment processing error: %v", attErr)
			}
			if attachmentContext != "" {
				input.Content = combineContexts(input.Content, attachmentContext)
			}
			if len(imageAttachments) > 0 {
				params.ImageAttachments = append(params.ImageAttachments, imageAttachments...)
			}
		}
		prepared = append(prepared, input)
	}
	if len(prepared) == 0 {
		return preparedSteeringBatch{}, nil
	}
	h.publishThreadInputAppliedEvents(*params, prepared)
	return preparedSteeringBatch{inputs: prepared}, nil
}

func (h *Handler) preparePendingSteeringInputs(ctx context.Context, params *streamingResponseParams, previousAssistantOutput string) (preparedSteeringBatch, error) {
	batch, err := h.claimPendingSteeringInputs(ctx, params)
	return h.prepareClaimedSteeringInputs(ctx, params, previousAssistantOutput, batch, err)
}

func (h *Handler) preparePendingTextSteeringInputs(ctx context.Context, params *streamingResponseParams, previousAssistantOutput string) (preparedSteeringBatch, error) {
	batch, err := h.claimPendingTextSteeringInputs(ctx, params)
	return h.prepareClaimedSteeringInputs(ctx, params, previousAssistantOutput, batch, err)
}

func (h *Handler) prepareClaimedSteeringInputs(ctx context.Context, params *streamingResponseParams, previousAssistantOutput string, batch preparedSteeringBatch, err error) (preparedSteeringBatch, error) {
	if err != nil || batch.count() == 0 {
		return batch, err
	}
	// Record the completed continuation before another late steer takes its
	// history snapshot. Otherwise both continuations inherit the same old replay.
	if previousAssistantOutput != "" && len(steeringContextHistory(*params)) != 0 {
		if err := h.persistSteeringReplayHistory(ctx, *params, previousAssistantOutput); err != nil {
			return batch, err
		}
	}
	steeringInstruction := service.FormatQueuedSteeringText(batch.inputs)
	params.lifecycleUserMessage = steeringInstruction
	if previousAssistantOutput != "" {
		assistantDelta := previousAssistantOutput
		if strings.HasPrefix(previousAssistantOutput, params.steeringOutputCursor) {
			assistantDelta = previousAssistantOutput[len(params.steeringOutputCursor):]
		}
		if strings.TrimSpace(params.Message) != "" || strings.TrimSpace(assistantDelta) != "" {
			reasoningContent := ""
			var replayMessages []models.ExecutionReplayMessage
			if h.execRepo != nil && strings.TrimSpace(params.ExecID) != "" {
				if exec, execErr := h.execRepo.GetByID(persistence.WithExecutionPayload(ctx, persistence.ExecutionReasoning), params.ExecID); execErr == nil && exec != nil {
					reasoningContent = exec.ReasoningContent
					replayByID, replayErr := h.execRepo.ReplayMessagesByExecutionIDs(ctx, []string{params.ExecID})
					if replayErr != nil {
						applog.Infof("[handler] preparePendingSteeringInputs exec=%s error loading replay context: %v", params.ExecID, replayErr)
					} else {
						replayMessages = replayByID[params.ExecID]
					}
				} else if execErr != nil {
					applog.Infof("[handler] preparePendingSteeringInputs exec=%s error loading reasoning context: %v", params.ExecID, execErr)
				}
			}
			params.ChatHistory = append(params.ChatHistory, models.Execution{
				ID:               nextSteeringContextID(*params),
				TaskID:           params.TaskID,
				Status:           models.ExecCompleted,
				PromptSent:       params.Message,
				Output:           assistantDelta,
				IsFollowup:       params.IsTaskFollowup,
				ReasoningContent: reasoningContent,
				ReplayMessages:   replayMessages,
			})
		}
		params.Message = steeringInstruction
	} else {
		params.Message = combineActivePromptWithSteering(params.Message, steeringInstruction)
	}
	params.steeringOutputCursor = previousAssistantOutput
	collapseSteeringContextsCoveredByLatestReplay(params)
	return batch, nil
}

func (h *Handler) preparePendingTextSteeringInputsFromPersistedReplay(ctx context.Context, params *streamingResponseParams, previousAssistantOutput string) (preparedSteeringBatch, error) {
	batch, err := h.preparePendingTextSteeringInputs(ctx, params, previousAssistantOutput)
	return h.collapsePreparedSteeringReplay(params, batch, err)
}

func (h *Handler) collapsePreparedSteeringReplay(params *streamingResponseParams, batch preparedSteeringBatch, err error) (preparedSteeringBatch, error) {
	if err != nil || batch.count() == 0 {
		return batch, err
	}
	// Completion persists one replay containing every synthetic steering turn.
	// Keep only the newly appended context that owns that replay, or the prior
	// turns would be sent both individually and through the combined replay.
	collapseSteeringContextsCoveredByLatestReplay(params)
	return batch, nil
}

func nextSteeringContextID(params streamingResponseParams) string {
	prefix := strings.TrimSpace(params.ExecID) + "-steering-context-"
	used := make(map[string]struct{}, len(params.ChatHistory))
	for _, exec := range params.ChatHistory {
		used[exec.ID] = struct{}{}
	}
	for suffix := len(params.ChatHistory) + 1; ; suffix++ {
		id := fmt.Sprintf("%s%d", prefix, suffix)
		if _, exists := used[id]; !exists {
			return id
		}
	}
}

func collapseSteeringContextsCoveredByLatestReplay(params *streamingResponseParams) {
	prefix := strings.TrimSpace(params.ExecID) + "-steering-context-"
	latestIndex := -1
	for i := range params.ChatHistory {
		if strings.HasPrefix(params.ChatHistory[i].ID, prefix) {
			latestIndex = i
		}
	}
	if latestIndex < 0 || len(params.ChatHistory[latestIndex].ReplayMessages) == 0 {
		return
	}

	history := params.ChatHistory[:0]
	for i, exec := range params.ChatHistory {
		if strings.HasPrefix(exec.ID, prefix) && i != latestIndex {
			continue
		}
		history = append(history, exec)
	}
	params.ChatHistory = history
}

func steeringContextHistory(params streamingResponseParams) []models.Execution {
	prefix := strings.TrimSpace(params.ExecID) + "-steering-context-"
	if prefix == "-steering-context-" {
		return nil
	}
	history := make([]models.Execution, 0)
	for _, exec := range params.ChatHistory {
		if strings.HasPrefix(exec.ID, prefix) {
			history = append(history, exec)
		}
	}
	return history
}

func (h *Handler) persistSteeringReplayHistory(ctx context.Context, params streamingResponseParams, finalOutput string) error {
	steeringHistory := steeringContextHistory(params)
	if len(steeringHistory) == 0 || h.execRepo == nil || strings.TrimSpace(params.ExecID) == "" {
		return nil
	}
	exec, err := h.execRepo.GetByID(persistence.WithExecutionPayload(ctx, persistence.ExecutionReasoning), params.ExecID)
	if err != nil {
		return fmt.Errorf("load current reasoning content: %w", err)
	}
	if exec == nil {
		return fmt.Errorf("load current reasoning content: execution %s not found", params.ExecID)
	}

	replay := make([]models.ExecutionReplayMessage, 0, len(steeringHistory)+1)
	var reasoning strings.Builder
	for _, turn := range steeringHistory {
		if len(turn.ReplayMessages) > 0 {
			replay = append(replay, turn.ReplayMessages...)
			for _, message := range turn.ReplayMessages {
				reasoning.WriteString(message.ReasoningContent)
			}
			continue
		}
		replay = append(replay, models.ExecutionReplayMessage{
			UserContent:      turn.PromptSent,
			AssistantContent: turn.Output,
			ReasoningContent: turn.ReasoningContent,
		})
		reasoning.WriteString(turn.ReasoningContent)
	}
	currentReplayByID, err := h.execRepo.ReplayMessagesByExecutionIDs(ctx, []string{params.ExecID})
	if err != nil {
		return fmt.Errorf("load current replay history: %w", err)
	}
	currentReplay := currentReplayByID[params.ExecID]
	// Real provider recorders already preserve the entire current execution.
	// Do not merge it again. Only text-only/legacy callers that saved no new
	// replay need the fallback below.
	previous := steeringHistory[len(steeringHistory)-1].ReplayMessages
	if len(currentReplay) > 0 && !slices.Equal(currentReplay, previous) {
		return nil
	}

	// Only callers without a provider replay need a text fallback.
	finalAssistantOutput := finalOutput
	if strings.HasPrefix(finalOutput, params.steeringOutputCursor) {
		finalAssistantOutput = finalOutput[len(params.steeringOutputCursor):]
	}
	replay = append(replay, models.ExecutionReplayMessage{
		UserContent:      params.Message,
		AssistantContent: finalAssistantOutput,
		ReasoningContent: exec.ReasoningContent,
	})
	reasoning.WriteString(exec.ReasoningContent)

	if err := h.execRepo.ReplaceReasoningReplay(context.WithoutCancel(ctx), params.ExecID, reasoning.String(), replay); err != nil {
		return fmt.Errorf("persist steering replay history: %w", err)
	}
	return nil
}

func (h *Handler) publishThreadInputAppliedEvents(params streamingResponseParams, inputs []models.ThreadInput) {
	for _, input := range inputs {
		if h.broadcaster != nil && input.TaskID != "" {
			h.broadcaster.Publish(events.TaskEvent{
				ActorUserID:    input.ActorUserID(),
				Type:           events.TaskThreadInputApplied,
				ProjectID:      input.ProjectID,
				TaskID:         input.TaskID,
				ExecID:         params.ExecID,
				Message:        input.Content,
				PendingInputID: input.ID,
				HasAttachments: input.AttachmentSessionID != "",
			})
		}
		if h.chatBroadcaster != nil && input.Scope == models.ThreadInputScopeChat {
			h.publishChatEvent(events.ChatEvent{
				ActorUserID:    input.ActorUserID(),
				Type:           events.ChatThreadInputApplied,
				ProjectID:      input.ProjectID,
				ExecID:         params.ExecID,
				TaskID:         params.TaskID,
				Message:        input.Content,
				Source:         string(input.Source),
				Steering:       true,
				PendingInputID: input.ID,
				HasAttachments: input.AttachmentSessionID != "",
			})
		}
	}
}

func (h *Handler) requeueUncommittedSteering(ctx context.Context, execID string, batch preparedSteeringBatch) {
	if h.threadInputRepo == nil || batch.count() == 0 {
		return
	}
	ids := make([]string, 0, len(batch.inputs))
	for _, input := range batch.inputs {
		ids = append(ids, input.ID)
	}
	requeued, err := h.threadInputRepo.RequeuePendingSteering(steeringCleanupContext(ctx), ids, execID)
	if err != nil {
		applog.Infof("[handler] processStreamingResponse exec=%s error requeueing uncommitted steering after failed model call: %v", execID, err)
		return
	}
	h.publishThreadInputQueuedEvents(requeued)
}

func (h *Handler) requeuePendingSteeringForExecution(ctx context.Context, execID string) {
	if h.threadInputRepo == nil || execID == "" {
		return
	}
	requeued, err := h.threadInputRepo.CloseWorkerSteering(steeringCleanupContext(ctx), execID)
	if err != nil {
		applog.Infof("[handler] processStreamingResponse exec=%s error requeueing pending steering after failed model call: %v", execID, err)
		return
	}
	h.publishThreadInputQueuedEvents(requeued)
}

func steeringCleanupContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	if ctx.Err() != nil {
		return context.WithoutCancel(ctx)
	}
	return ctx
}

func (h *Handler) taskInputAuthor(name string) string {
	if !h.authEnabled() {
		return ""
	}
	if strings.TrimSpace(name) == "" {
		return "User"
	}
	return name
}

func (h *Handler) publishTaskInputQueued(input models.ThreadInput) {
	if h.broadcaster != nil && input.TaskID != "" {
		kind := events.TaskThreadInputQueued
		if input.InputMode == models.ThreadInputModeSteering {
			kind = events.TaskThreadInputSteered
		}
		h.broadcaster.Publish(events.TaskEvent{
			ActorUserID:    input.ActorUserID(),
			Type:           kind,
			AuthorName:     h.taskInputAuthor(input.AuthorName),
			ProjectID:      input.ProjectID,
			TaskID:         input.TaskID,
			ExecID:         input.RunExecutionID,
			Message:        input.Content,
			PendingInputID: input.ID,
			InputAuthorID:  input.AuthorUserID,
			HasAttachments: input.AttachmentSessionID != "",
		})
	}
}

func (h *Handler) publishThreadInputQueuedEvents(inputs []models.ThreadInput) {
	for _, input := range inputs {
		h.publishTaskInputQueued(input)
		if h.chatBroadcaster != nil && input.Scope == models.ThreadInputScopeChat {
			h.publishChatEvent(events.ChatEvent{
				ActorUserID:    input.ActorUserID(),
				Type:           events.ChatNewMessage,
				ProjectID:      input.ProjectID,
				ExecID:         input.ID,
				Message:        input.Content,
				Source:         string(input.Source),
				Queued:         true,
				PendingInputID: input.ID,
				HasAttachments: input.AttachmentSessionID != "",
			})
		}
	}
}

// prepareSteeringAttachmentDelivery validates the refreshed list before the
// provider receives the steer. Pending uploads survive until delivery succeeds.
func (h *Handler) prepareSteeringAttachmentDelivery(ctx context.Context, params streamingResponseParams, batch *preparedSteeringBatch) error {
	if batch.attachmentFinishes == nil {
		batch.attachmentFinishes = make(map[string]func(bool))
	}
	for _, input := range batch.inputs {
		if input.AttachmentSessionID == "" || batch.attachmentFinishes[input.ID] != nil {
			continue
		}
		_, _, _, finish, err := h.stageSteeringAttachments(ctx, input.AttachmentSessionID, params.ExecID)
		if err != nil {
			finishSteeringAttachments(*batch, false)
			return err
		}
		batch.attachmentFinishes[input.ID] = finish
	}
	if len(batch.attachmentFinishes) > 0 && params.attachmentSource != nil {
		if err := params.attachmentSource.Load(ctx); err != nil {
			finishSteeringAttachments(*batch, false)
			return fmt.Errorf("couldn't refresh steering attachments; message was not sent: %w", err)
		}
	}
	return nil
}

func finishSteeringAttachments(batch preparedSteeringBatch, committed bool) {
	for id, finish := range batch.attachmentFinishes {
		finish(committed)
		delete(batch.attachmentFinishes, id)
	}
}

func (h *Handler) preparedSteeringCommit(params streamingResponseParams, batch preparedSteeringBatch) llmcontracts.InitialSteeringCommit {
	delivered := false
	return func(ctx context.Context, history []any) error {
		if !delivered {
			if err := h.prepareSteeringAttachmentDelivery(ctx, params, &batch); err != nil {
				return err
			}
		}
		if err := h.threadInputRepo.CommitLocalSteering(ctx, persistence.LocalSteeringCommit{ExecutionID: params.ExecID, InputIDs: preparedSteeringInputIDs(batch), ResponsesHistory: history}); err != nil {
			finishSteeringAttachments(batch, false)
			return err
		}
		finishSteeringAttachments(batch, true)
		delivered = true
		return nil
	}
}

func (h *Handler) commitPreparedSteeringInputs(ctx context.Context, params streamingResponseParams, batch preparedSteeringBatch) error {
	if h.threadInputRepo == nil || batch.count() == 0 {
		return nil
	}
	// Any inputs not marked applied retain their uploads for retry.
	defer finishSteeringAttachments(batch, false)
	for _, input := range batch.inputs {
		finish := batch.attachmentFinishes[input.ID]
		if finish == nil {
			finish = func(bool) {}
			if input.AttachmentSessionID != "" {
				var err error
				_, _, _, finish, err = h.stageSteeringAttachments(ctx, input.AttachmentSessionID, params.ExecID)
				if err != nil {
					return fmt.Errorf("committing steering attachments for input %s: %w", input.ID, err)
				}
			}
		}
		err := h.threadInputRepo.MarkApplied(ctx, input.ID, params.ExecID, params.ExecID)
		finish(err == nil)
		delete(batch.attachmentFinishes, input.ID)
		if err != nil {
			return err
		}
	}
	return nil
}

func combineActivePromptWithSteering(activePrompt, steeringInstruction string) string {
	activePrompt = strings.TrimSpace(activePrompt)
	steeringInstruction = strings.TrimSpace(steeringInstruction)
	if activePrompt == "" {
		return steeringInstruction
	}
	if steeringInstruction == "" {
		return activePrompt
	}
	return activePrompt + "\n\n" + steeringInstruction
}

func (h *Handler) finalizeStreamingTurn(params streamingResponseParams, output string) {
	// Broadcast response done for chat messages and task-thread follow-ups.
	// Include completed output and the persisted terminal status so live UI
	// fallbacks converge even when the per-execution terminal event races or is missed.
	terminalStatus := ""
	if h.execRepo != nil && params.ExecID != "" {
		if exec, err := h.execRepo.GetByID(persistence.WithExecutionMetadata(persistence.WithServerMaintenance(context.Background())), params.ExecID); err == nil && exec != nil {
			terminalStatus = string(exec.Status)
		} else if err != nil {
			applog.Infof("[handler] finalizeStreamingTurn exec=%s error loading terminal status: %v", params.ExecID, err)
		}
	}
	if h.chatBroadcaster != nil {
		h.publishChatEvent(events.ChatEvent{
			Type:            events.ChatResponseDone,
			ProjectID:       params.ProjectID,
			ExecID:          params.ExecID,
			TaskID:          params.TaskID,
			CompletedOutput: output,
			Status:          terminalStatus,
			IsTaskFollowup:  params.IsTaskFollowup,
		})
	}
	if !params.suppressQueuedTurnPromotion {
		h.goStartNextQueuedTurnAfter(params, "")
	}
}

// trackQueuedPromotion holds update-drain accounting for queued-turn promotion; if the
// tracker refuses (draining), promotion proceeds untracked exactly as before.
func (h *Handler) trackQueuedPromotion(completed streamingResponseParams) func() {
	if h.updateWorkTracker == nil {
		return func() {}
	}
	class := update.WorkChat
	if completed.IsTaskFollowup || completed.TaskID != "" {
		class = update.WorkTask
	}
	done, err := h.updateWorkTracker.Start(class)
	if err != nil {
		return func() {}
	}
	return done
}

// goStartNextQueuedTurnAfter promotes the next queued turn in the background while holding
// update-drain accounting, so the promotion is visible as active work until it finishes.
func (h *Handler) goStartNextQueuedTurnAfter(completed streamingResponseParams, excludeExecID string) {
	done := h.trackQueuedPromotion(completed)
	go func() {
		defer done()
		h.startNextQueuedTurnAfter(context.Background(), completed, excludeExecID)
	}()
}

func (h *Handler) resolveTaskAgentDefinitionForTask(ctx context.Context, taskID string, current *models.Agent) *models.Agent {
	if current != nil {
		return current
	}
	if h.agentRepo == nil || h.taskRepo == nil || taskID == "" {
		return nil
	}
	task, err := h.taskRepo.GetByID(ctx, taskID)
	if err != nil || task == nil || task.AgentDefinitionID == nil || *task.AgentDefinitionID == "" {
		return nil
	}
	ad, err := h.agentRepo.GetByID(ctx, *task.AgentDefinitionID)
	if err != nil || ad == nil {
		return nil
	}
	return ad
}

// startNextQueuedTurnAfter is the shared queue dispatcher for completion, edit
// release, expired editors, and restart recovery. Recover page identity here so
// callers with only a persisted task ID cannot accidentally use the coding runner.
func (h *Handler) startNextQueuedTurnAfter(ctx context.Context, completed streamingResponseParams, excludeExecID string) {
	if completed.ProjectID == models.AllProjectsID && !completed.IsTaskFollowup && h.projectAccessSvc != nil {
		if _, identified := models.PrincipalFromContext(ctx); !identified {
			if !strings.HasPrefix(completed.PrincipalID, "user:") {
				// Recovery enumerates each saved sender rather than sharing an active turn.
				h.PromoteQueuedChatInput(completed.ProjectID)
				return
			}
			user := strings.TrimPrefix(completed.PrincipalID, "user:")
			kind, id := "task", completed.TaskID
			if completed.queueScopeInputID != "" {
				kind, id = "input", completed.queueScopeInputID
			}
			scoped, err := h.projectAccessSvc.ResourceActor(ctx, kind, id, completed.ProjectID, user)
			if err != nil {
				return
			}
			restored, err := h.followupUserContext(scoped, user)
			if err != nil {
				return
			}
			ctx = restored
		}
	}
	// Queue routing needs the persisted input before its author can be restored.
	inventory := persistence.WithServerMaintenance(ctx)
	if completed.PageConversation == nil && completed.TaskID != "" && (completed.IsTaskFollowup || completed.TaskScopedChat) {
		if h.taskRepo == nil {
			return
		}
		task, err := h.taskRepo.GetByID(inventory, completed.TaskID)
		if err != nil || task == nil {
			applog.Infof("[handler] queue routing task=%s: unavailable (%v)", completed.TaskID, err)
			return
		}
		completed.ProjectID = task.ProjectID
		if task.Category == models.CategoryPageChat {
			binding, err := h.recoverPageConversation(inventory, task)
			if err != nil {
				applog.Infof("[page-chat] queue routing task=%s: %v", task.ID, err)
				return
			}
			completed.PageConversation = &binding
		}
	}
	if completed.PageConversation != nil {
		h.startInstallationContinuations(ctx, completed.ProjectID, completed.TaskID)
		h.startNextQueuedPageTurn(ctx, *completed.PageConversation)
		return
	}
	if completed.TaskScopedChat {
		return
	}

	installationTaskID := completed.TaskID
	if !completed.IsTaskFollowup {
		installationTaskID = ""
	}
	h.startInstallationContinuations(ctx, completed.ProjectID, installationTaskID)
	if h.execRepo == nil || h.threadInputRepo == nil {
		return
	}
	if completed.IsTaskFollowup {
		if completed.TaskID == "" {
			return
		}
		if h.computerSvc != nil && completed.ProjectID != "" {
			scoped, err := h.computerSvc.ForTask(ctx, completed.ProjectID, completed.TaskID)
			if err == nil {
				state, err := scoped.Get(ctx, completed.ProjectID)
				if err == nil && state.Held {
					return
				}
			}
		}
		active, activeErr := h.execRepo.HasActiveTaskThreadExecution(inventory, completed.TaskID, excludeExecID)
		if activeErr != nil {
			applog.Infof("[handler] startNextQueuedTurn error checking active task turn task=%s: %v", completed.TaskID, activeErr)
			return
		}
		if active {
			return
		}
		queued, err := h.threadInputRepo.FindOldestQueuedForTask(inventory, completed.TaskID)
		if err != nil {
			applog.Infof("[handler] startNextQueuedTurn error finding queued task input task=%s: %v", completed.TaskID, err)
			return
		}
		if queued == nil {
			return
		}
		if startErr := h.startQueuedTaskThreadInput(ctx, *queued); startErr != nil {
			applog.Infof("[handler] startNextQueuedTurn task=%s input=%s start error: %v", completed.TaskID, queued.ID, startErr)
		}
		return
	}
	if completed.ProjectID == "" {
		return
	}
	activeChat, activeErr := h.execRepo.FindLatestActiveChatExecution(inventory, completed.ProjectID)
	if activeErr != nil {
		applog.Infof("[handler] startNextQueuedTurn error checking active chat turn project=%s: %v", completed.ProjectID, activeErr)
		return
	}
	if activeChat != nil {
		return
	}
	queued, err := h.threadInputRepo.FindOldestQueuedForChat(inventory, completed.ProjectID)
	if err != nil {
		applog.Infof("[handler] startNextQueuedTurn error finding queued chat input project=%s: %v", completed.ProjectID, err)
		return
	}
	if queued == nil {
		return
	}
	ctx = persistence.WithQueueClaimGuard(ctx, queued.ID, persistence.QueueClaimGuard{})
	h.startQueuedChatInput(ctx, *queued)
}

func (h *Handler) rejectUnauthorizedQueuedChat(ctx context.Context, input models.ThreadInput, cause error) error {
	// Project access is checked before the claim, channel access inside it.
	// Only a confirmed denial should discard a pending message.
	if !deniedRun(cause) || !h.cancelUnstartableQueuedInput(persistence.WithServerMaintenance(ctx), input) {
		return cause
	}
	if input.ProjectID != models.AllProjectsID {
		// Restore the next sender independently and recheck that Chat is idle.
		h.goStartNextQueuedTurnAfter(streamingResponseParams{ProjectID: input.ProjectID}, "")
	}
	return cause
}

func (h *Handler) startQueuedChatInput(ctx context.Context, input models.ThreadInput) error {
	if h.projectAccessSvc != nil {
		// Verify the queued sender before loading history or any provider context.
		user := input.AuthorUserID
		if user == "" && !h.authEnabled() {
			user = models.BootstrapUserID
		}
		restored, err := h.projectAccessSvc.ResourceActor(ctx, "input", input.ID, input.ProjectID, user)
		if err == nil {
			restored, err = h.followupUserContext(restored, user)
		}
		if err == nil {
			err = h.projectAccessSvc.Require(restored, input.ProjectID, authz.Edit)
		}
		if err == nil {
			err = h.projectAccessSvc.ChatResourceAllowed(restored, "input", input.ID)
		}
		if err != nil {
			return h.rejectUnauthorizedQueuedChat(ctx, input, err)
		}
		ctx = restored
	}

	var updateWorkDone func()
	if h.updateWorkTracker != nil {
		var err error
		updateWorkDone, err = h.updateWorkTracker.Start(update.WorkChat)
		if err != nil {
			return err
		}
		defer func() {
			if updateWorkDone != nil {
				updateWorkDone()
			}
		}()
	}
	agent, unstartable, err := h.resolveQueuedInputAgent(ctx, input)
	if err != nil {
		applog.Infof("[handler] startQueuedChatInput input=%s agent=%s load error: %v", input.ID, input.AgentConfigID, err)
		return err
	}
	if agent == nil {
		applog.Infof("[handler] startQueuedChatInput input=%s agent=%s no usable model", input.ID, input.AgentConfigID)
		if unstartable && h.cancelUnstartableQueuedInput(ctx, input) {
			h.startNextQueuedTurnAfter(ctx, streamingResponseParams{ProjectID: input.ProjectID}, "")
		}
		return fmt.Errorf("no usable model for queued input %s", input.ID)
	}
	selectedAgentID := agent.ID
	task := &models.Task{
		ProjectID: input.ProjectID,
		Title:     fmt.Sprintf("Chat %s: %s", time.Now().Format("15:04:05.000"), chatTitlePreview(input.Content)),
		Prompt:    input.Content,
		Status:    models.StatusRunning,
		Category:  models.CategoryChat,
		AgentID:   &selectedAgentID,
	}
	if input.Source == models.TaskOriginTelegram {
		task.CreatedVia = models.TaskOriginTelegram
		task.TelegramChatID = input.TelegramChatID
	} else if input.Source == models.TaskOriginSlack {
		task.CreatedVia = models.TaskOriginSlack
	} else if input.Source == models.TaskOriginEmail {
		task.CreatedVia = models.TaskOriginEmail
	} else if input.Source == models.TaskOriginDiscord {
		task.CreatedVia = models.TaskOriginDiscord
	} else if input.Source == models.TaskOriginX {
		task.CreatedVia = models.TaskOriginX
	}
	exec := &models.Execution{AgentConfigID: agent.ID,
		Status:       models.ExecRunning,
		PromptSent:   input.Content,
		AuthorUserID: input.AuthorUserID, AuthorName: input.AuthorName,
	}
	var slackContext *models.SlackTaskContext
	if input.Source == models.TaskOriginSlack {
		slackContext = &models.SlackTaskContext{
			SlackTeamID:    input.SlackTeamID,
			SlackChannelID: input.SlackChannelID,
			SlackThreadTS:  input.SlackThreadTS,
			SlackUserID:    input.SlackUserID,
		}
	}
	var emailContext *models.EmailTaskContext
	if input.Source == models.TaskOriginEmail {
		emailContext = &models.EmailTaskContext{
			EmailFrom:       input.EmailFrom,
			EmailMessageID:  input.EmailMessageID,
			EmailReferences: input.EmailReferences,
			EmailSubject:    input.EmailSubject,
			EmailSessionKey: input.EmailSessionKey,
		}
	}
	var discordContext *models.DiscordTaskContext
	if input.Source == models.TaskOriginDiscord {
		discordContext = &models.DiscordTaskContext{
			DiscordChannelID: input.DiscordChannelID,
			DiscordThreadID:  input.DiscordThreadID,
			DiscordMessageID: input.DiscordMessageID,
			DiscordUserID:    input.DiscordUserID,
		}
	}
	if err := h.threadInputRepo.ClaimQueuedForChatExecution(ctx, input.ID, task, exec, slackContext, emailContext, discordContext); err != nil {
		if err != persistence.ErrInputNotPending {
			applog.Infof("[handler] startQueuedChatInput input=%s claim error: %v", input.ID, err)
		}
		return h.rejectUnauthorizedQueuedChat(ctx, input, err)
	}

	input.Content = exec.PromptSent

	var attachmentContext string
	var imageAttachments []models.Attachment
	if input.AttachmentSessionID != "" {
		var attErr error
		attachmentContext, imageAttachments, _, attErr = h.processAttachmentsWithReturn(ctx, input.AttachmentSessionID, exec.ID)
		if attErr != nil {
			applog.Infof("[handler] startQueuedChatInput exec=%s attachment processing error: %v", exec.ID, attErr)
			attachmentContext = fmt.Sprintf("⚠️ Attachment processing error: %v", attErr)
		}
	}
	history, err := h.queuedChatHistory(persistence.WithModelHistory(ctx, agent.Provider), input, exec.ID)
	if err != nil {
		applog.Infof("[handler] startQueuedChatInput exec=%s history error: %v", exec.ID, err)
		history = []models.Execution{}
	}
	workDir := h.resolveWorkDir(ctx, input.ProjectID)
	chatMode := models.NormalizeChatMode(string(input.ChatMode))
	if chatMode == "" {
		chatMode = models.ChatModeOrchestrate
	}
	if h.chatBroadcaster != nil {
		h.publishChatEvent(events.ChatEvent{
			ActorUserID:    input.ActorUserID(),
			Type:           events.ChatNewMessage,
			AuthorName:     exec.AuthorName,
			ProjectID:      input.ProjectID,
			ExecID:         exec.ID,
			TaskID:         task.ID,
			Message:        input.Content,
			Source:         string(input.Source),
			AgentName:      agent.Name,
			PendingInputID: input.ID,
		})
	}

	queuedPrincipalID := ""
	if input.AuthorUserID != "" {
		queuedPrincipalID = "user:" + input.AuthorUserID
	}
	runtimeTools := h.xRuntimeToolsForThreadInput(task.ID, input)
	if input.Source == models.TaskOriginEmail {
		runtimeTools = h.channelMessageRouter.EmailInputTools(ctx, input)
	}
	h.startStreamingResponse(ctx, streamingResponseParams{
		ScheduleTimezone: input.ScheduleTimezone,
		ExecID:           exec.ID,
		PrincipalID:      queuedPrincipalID,
		TaskID:           task.ID,
		Message:          input.Content,
		Agent:            *agent,
		ChatHistory:      history, ProjectID: input.ProjectID,
		AttachmentContext: attachmentContext,
		WorkDir:           workDir,
		ImageAttachments:  imageAttachments,
		IsTaskFollowup:    false,
		ChatMode:          chatMode,
		Surface:           surfaceForThreadInput(input),
		ChannelReply:      channelReplyFromThreadInput(input),
		RuntimeTools:      runtimeTools,
		updateWorkDone:    updateWorkDone,
	})
	updateWorkDone = nil
	return nil
}

func (h *Handler) queuedChatHistory(ctx context.Context, input models.ThreadInput, currentExecID string) ([]models.Execution, error) {
	if input.Source == models.TaskOriginEmail && strings.TrimSpace(input.EmailSessionKey) != "" {
		history, err := h.execRepo.ListEmailChatHistory(ctx, input.ProjectID, input.EmailSessionKey, chatHistoryLimit)
		return filterChatHistory(history, currentExecID), err
	}
	history, err := h.execRepo.ListChatHistory(persistence.WithChannelHistory(ctx, input.ConnectionID), input.ProjectID, chatHistoryLimit)
	return filterChatHistory(history, currentExecID), err
}

func surfaceForThreadInput(input models.ThreadInput) chatcontrol.Surface {
	switch input.Source {
	case models.TaskOriginTelegram:
		return chatcontrol.SurfaceTelegram
	case models.TaskOriginSlack:
		return chatcontrol.SurfaceSlack
	case models.TaskOriginEmail:
		return chatcontrol.SurfaceEmail
	case models.TaskOriginDiscord:
		return chatcontrol.SurfaceDiscord
	case models.TaskOriginX:
		return chatcontrol.SurfaceX
	default:
		return chatcontrol.SurfaceWeb
	}
}

func (h *Handler) resolveQueuedInputAgent(ctx context.Context, input models.ThreadInput) (selected *models.LLMConfig, unavailable bool, resultErr error) {
	defer func() {
		if selected != nil && resultErr == nil && selected.ID == input.AgentConfigID && input.ServiceTier != "" && models.ValidServiceTier(*selected, input.ServiceTier) {
			selected.ServiceTier = input.ServiceTier
		}
		if selected != nil && resultErr == nil && selected.ID == input.AgentConfigID && models.ValidConversationEffort(*selected, input.ReasoningEffort) {
			selected.ReasoningEffort = input.ReasoningEffort
		}
	}()

	if strings.TrimSpace(input.AgentConfigID) != "" {
		agent, err := h.llmConfigRepo.GetByID(ctx, input.AgentConfigID)
		if err != nil || agent != nil {
			return agent, false, err
		}
	}
	agent, err := h.selectDefaultAgent(ctx, false)
	if err != nil {
		if errors.Is(err, errNoModels) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return agent, agent == nil, nil
}

func (h *Handler) resolveTaskThreadExecutionAgent(ctx context.Context, task *models.Task) (selected *models.LLMConfig, unavailable bool, resultErr error) {
	selected, unavailable, resultErr = h.resolveTaskThreadExecutionAgentBase(ctx, task)
	if selected != nil && task != nil && h.taskRepo != nil && resultErr == nil {
		resultErr = h.taskRepo.ApplyModelEffort(ctx, task.ID, selected)
	}
	return
}

// The queued claim reads effort under its write transaction, so it starts with
// the saved model default rather than a possibly stale task override.
func (h *Handler) resolveTaskThreadExecutionAgentBase(ctx context.Context, task *models.Task) (selected *models.LLMConfig, unavailable bool, resultErr error) {

	if task == nil || h.llmConfigRepo == nil {
		return nil, true, nil
	}
	if task.AgentID != nil && strings.TrimSpace(*task.AgentID) != "" {
		agent, err := h.llmConfigRepo.GetByID(ctx, strings.TrimSpace(*task.AgentID))
		if err != nil || agent != nil {
			return agent, false, err
		}
	}
	if h.projectRepo != nil && strings.TrimSpace(task.ProjectID) != "" {
		project, err := h.projectRepo.GetByID(ctx, task.ProjectID)
		if err != nil {
			return nil, false, err
		}
		if project != nil && project.DefaultAgentConfigID != nil && strings.TrimSpace(*project.DefaultAgentConfigID) != "" {
			agent, err := h.llmConfigRepo.GetByID(ctx, strings.TrimSpace(*project.DefaultAgentConfigID))
			if err != nil || agent != nil {
				return agent, false, err
			}
		}
	}
	agent, err := h.selectDefaultAgent(ctx, false)
	if err != nil {
		if errors.Is(err, errNoModels) {
			return nil, true, nil
		}
		return nil, false, err
	}
	return agent, agent == nil, nil
}

func (h *Handler) cancelUnstartableQueuedInput(ctx context.Context, input models.ThreadInput) bool {
	if h.threadInputRepo == nil || input.ID == "" {
		return false
	}
	if cancelled, err := h.threadInputRepo.CancelPending(ctx, input.ID); err == nil {
		h.publishThreadInputCancelledEvent(cancelled, "")
		h.recheckSwarmAfterInputCancellation(ctx, cancelled)
		return true
	} else if !errors.Is(err, persistence.ErrInputNotPending) {
		applog.Infof("[handler] cancelUnstartableQueuedInput input=%s error: %v", input.ID, err)
	}
	return false
}

func (h *Handler) xRuntimeToolsForThreadInput(taskID string, input models.ThreadInput) *llmcontracts.RuntimeTools {
	if input.Source != models.TaskOriginX {
		return nil
	}
	if h.xAccounts != nil {
		if tools, managed := h.xAccounts.InputTools(context.Background(), taskID, input); managed {
			return tools
		}
	}
	// Historical queued inputs retain their project and author context.
	svc := service.NewXService(h.settingsRepo, h.projectRepo, h.llmConfigRepo, h.taskRepo, h.execRepo, h.scheduleRepo, h.taskSvc)
	svc.SetCredentialAuthorization(h.workerSvc)
	svc.SetRepositories(h.xAuthRepo, h.xTaskContextRepo, h.threadInputRepo)
	svc.SetRuntime(h.agentRepo, h.chatBroadcaster, h.executionStreamHub, h.StartChannelChatRun, h.StartChannelTaskRun, h.PromoteQueuedChatInput, h.PromoteQueuedTaskThreadInput, h.channelMessageRouter)
	return svc.RuntimeTools(taskID, input.ProjectID, input.XAccountID, input.XUserID, input.XConversationID, input.XReplyToTweetID, input.XUsername)
}

func channelReplyFromThreadInput(input models.ThreadInput) service.ChannelReplyContext {
	source := input.Source
	if source == models.TaskOriginWeb && input.RetrySourceExecutionID != "" {
		// Web initiated the retry. Resolve the reply from the saved execution
		// origin just as we do when the retry starts immediately.
		source = ""
	}
	return service.ChannelReplyContext{
		Source:           source,
		TelegramChatID:   input.TelegramChatID,
		TelegramUserID:   input.TelegramUserID,
		SlackTeamID:      input.SlackTeamID,
		SlackChannelID:   input.SlackChannelID,
		SlackThreadTS:    input.SlackThreadTS,
		SlackUserID:      input.SlackUserID,
		EmailFrom:        input.EmailFrom,
		EmailMessageID:   input.EmailMessageID,
		EmailReferences:  input.EmailReferences,
		EmailSubject:     input.EmailSubject,
		EmailSessionKey:  input.EmailSessionKey,
		DiscordChannelID: input.DiscordChannelID,
		DiscordThreadID:  input.DiscordThreadID,
		DiscordMessageID: input.DiscordMessageID,
		DiscordUserID:    input.DiscordUserID,
		ConnectionID:     input.ConnectionID,
		XAccountID:       input.XAccountID,
		XConversationID:  input.XConversationID,
		XReplyToTweetID:  input.XReplyToTweetID,
		XUserID:          input.XUserID,
		XUsername:        input.XUsername,
	}
}

// Check the existing turn under the same gate used by Stop. Admissions that
// follow this read check again in their own transaction before writing.
func (h *Handler) taskThreadActiveForActivation(ctx context.Context, taskID string) (bool, error) {
	unlock := persistence.LockTaskLifecycle(taskID)
	defer unlock()
	if err := persistence.CheckTaskActivation(ctx, taskID); err != nil {
		return false, err
	}
	return h.execRepo.HasActiveTaskThreadExecution(ctx, taskID, "")
}

func (h *Handler) StartPendingTaskThreadFollowup(ctx context.Context, taskID string) (bool, error) {
	if h.threadInputRepo == nil || h.execRepo == nil || taskID == "" {
		return false, nil
	}
	ctx = h.workerSvc.TaskActivationContext(ctx)
	active, err := h.taskThreadActiveForActivation(ctx, taskID)
	if err != nil {
		applog.Infof("[handler] startPendingTaskThreadFollowup task=%s active check error: %v", taskID, err)
		return false, err
	}
	if active {
		return true, nil
	}
	queued, err := h.threadInputRepo.FindOldestQueuedForTask(ctx, taskID)
	if err != nil {
		applog.Infof("[handler] startPendingTaskThreadFollowup task=%s queued lookup error: %v", taskID, err)
		return false, err
	}
	if queued == nil {
		return false, nil
	}
	if err := h.startQueuedTaskThreadInput(ctx, *queued); err != nil {
		return true, err
	}
	return true, nil
}

func (h *Handler) RetryLatestFailedTaskThreadFollowup(ctx context.Context, taskID string) (bool, error) {
	if h.execRepo == nil || h.taskRepo == nil || taskID == "" {
		return false, nil
	}
	ctx = h.workerSvc.TaskActivationContext(ctx)
	active, err := h.taskThreadActiveForActivation(ctx, taskID)
	if err != nil {
		return false, err
	}
	if active {
		return true, nil
	}
	failed, err := h.execRepo.GetLatestFailedFollowupByTask(ctx, taskID)
	if err != nil {
		return false, err
	}
	if failed == nil || strings.TrimSpace(failed.PromptSent) == "" {
		return false, nil
	}
	if err := h.retryFailedTaskThreadExecution(ctx, taskID, *failed); err != nil {
		return true, err
	}
	return true, nil
}

func (h *Handler) retryFailedTaskThreadExecution(ctx context.Context, taskID string, failed models.Execution) error {
	var updateWorkDone func()
	if h.updateWorkTracker != nil {
		var err error
		updateWorkDone, err = h.updateWorkTracker.Start(update.WorkTask)
		if err != nil {
			return err
		}
		defer func() {
			if updateWorkDone != nil {
				updateWorkDone()
			}
		}()
	}
	task, err := h.taskRepo.GetByID(ctx, taskID)
	if err != nil || task == nil {
		if err == nil {
			err = fmt.Errorf("task not found: %s", taskID)
		}
		return err
	}
	agent, _, err := h.resolveTaskThreadExecutionAgent(ctx, task)
	if err != nil {
		return err
	}
	if agent == nil {
		return fmt.Errorf("no model configured for failed task-thread retry: %s", taskID)
	}
	exec := &models.Execution{
		TaskID:        taskID,
		AgentConfigID: agent.ID,
		Status:        models.ExecQueued,
		PromptSent:    failed.PromptSent,
		IsFollowup:    true,
	}
	queued := &models.ThreadInput{AgentConfigID: agent.ID, Content: failed.PromptSent, Source: models.TaskOriginWeb, RetrySourceExecutionID: failed.ID}
	started, err := h.execRepo.CreateDirectTaskFollowupOrQueue(h.workerSvc.TaskAdmissionContext(ctx), exec, queued)
	if err != nil {
		return err
	}
	if !started {
		h.publishTaskInputQueued(*queued)
		go h.PromoteQueuedTaskThreadInput(taskID)
		return nil
	}
	if err := h.applySwarmChildFollowupRetryStart(ctx, task, failed.PromptSent); err != nil {
		h.completeWithFailure(ctx, exec.ID, taskID, err.Error(), 0)
		return err
	}
	if updatedTask, getErr := h.taskRepo.GetByID(ctx, taskID); getErr == nil && updatedTask != nil {
		task = updatedTask
	}
	if h.broadcaster != nil {
		h.broadcaster.Publish(events.TaskEvent{
			ActorUserID: models.ActorUserID(ctx),
			Type:        events.TaskThreadExecutionStarted,
			ProjectID:   task.ProjectID,
			TaskID:      taskID,
			TaskName:    task.Title,
			ExecID:      exec.ID,
			Message:     failed.PromptSent,
		})
	}
	h.resumeUserStoppedGoalForManualStart(ctx, taskID, models.TaskOriginWeb, "")
	h.reactivateAchievedGoalForManualFollowup(ctx, taskID, models.TaskOriginWeb, "")
	priorExecs, _ := h.execRepo.ListByTaskChronologicalLimit(persistence.WithModelHistory(ctx, agent.Provider), taskID, taskThreadHistoryLimit)
	priorHistory := filterRetryChatHistory(priorExecs, exec.ID, failed.ID)
	var agentDef *models.Agent
	if task.AgentDefinitionID != nil && h.agentRepo != nil {
		if ad, adErr := h.agentRepo.GetByID(ctx, *task.AgentDefinitionID); adErr == nil && ad != nil {
			agentDef = ad
		}
	}
	systemContext := combineContexts(buildThreadSystemContext(task.Title, len(priorHistory) > 0, ""), h.taskGoalContext(ctx, task.ID, agentDef))
	workDir, worktreeContext, workDirErr := h.resolveWorktreeWorkDir(ctx, task)
	if workDirErr != nil {
		h.completeWithFailure(ctx, exec.ID, taskID, workDirErr.Error(), 0)
		go h.startNextQueuedTurnAfter(context.Background(), streamingResponseParams{ProjectID: task.ProjectID, TaskID: task.ID, IsTaskFollowup: true}, exec.ID)
		return nil
	}
	var automationContext *models.AutomationContext
	if h.automationGraphSvc != nil {
		if value, contextErr := h.automationGraphSvc.ContextForExecution(ctx, task.ProjectID, failed.ID); contextErr != nil {
			return contextErr
		} else if len(value.Bindings) > 0 {
			automationContext = &value
		}
	}
	principalID := ""
	if principal, ok := models.PrincipalFromContext(ctx); ok {
		principalID = "user:" + principal.UserID
	}
	h.startStreamingResponse(ctx, streamingResponseParams{
		PrincipalID:            principalID,
		ExecID:                 exec.ID,
		RetrySourceExecutionID: failed.ID,
		TaskID:                 taskID,
		Message:                failed.PromptSent,
		Agent:                  *agent,
		AgentDefinition:        agentDef,
		ChatHistory:            priorHistory,
		ProjectID:              task.ProjectID,
		SystemContext:          combineContexts(systemContext, worktreeContext),
		WorkDir:                workDir,

		IsTaskFollowup:    true,
		InputOrigin:       models.TaskOriginWeb,
		Task:              task,
		AutomationContext: automationContext,
		updateWorkDone:    updateWorkDone,
	})
	updateWorkDone = nil
	return nil
}

func (h *Handler) applySwarmChildFollowupStart(ctx context.Context, task *models.Task, message string) error {
	if h.swarmSvc == nil || task == nil || !models.IsSwarmChildRole(task.SwarmRole) {
		return nil
	}
	return h.swarmSvc.HandleChildFollowup(ctx, task.ID, message)
}

func (h *Handler) applySwarmChildFollowupRetryStart(ctx context.Context, task *models.Task, message string) error {
	if h.swarmSvc == nil || task == nil || !models.IsSwarmChildRole(task.SwarmRole) {
		return nil
	}
	if task.SwarmStatus == "followup_pending" {
		return h.swarmSvc.ReactivateParentForChildFollowupRetry(ctx, task.ID)
	}
	return h.swarmSvc.HandleChildFollowup(ctx, task.ID, message)
}

func (h *Handler) startQueuedTaskThreadInput(ctx context.Context, input models.ThreadInput) error {
	if h.projectAccessSvc != nil {
		userID := h.followupUserID(input.AuthorUserID)
		scoped, err := h.projectAccessSvc.ResourceActor(ctx, "input", input.ID, input.ProjectID, userID)
		if err != nil {
			return h.rejectUnauthorizedQueuedFollowup(ctx, input, err)
		}
		restored, err := h.followupUserContext(scoped, userID)
		if err == nil {
			err = h.requireFollowupAccess(restored, streamingResponseParams{
				TaskID: input.TaskID, ProjectID: input.ProjectID, IsTaskFollowup: true, queueScopeInputID: input.ID, GoalID: input.GoalID,
				InputOrigin: string(input.Source), InputOriginAgent: input.OriginAgent, RetrySourceExecutionID: input.RetrySourceExecutionID,
			})
		}
		if err != nil {
			return h.rejectUnauthorizedQueuedFollowup(ctx, input, err)
		}
		ctx = restored
	}
	var authorizationErr error
	ctx, authorizationErr = h.queuedGoalContinuationContext(ctx, input)
	if authorizationErr != nil {
		return h.rejectUnauthorizedQueuedFollowup(ctx, input, authorizationErr)
	}

	var updateWorkDone func()
	if h.updateWorkTracker != nil {
		var err error
		updateWorkDone, err = h.updateWorkTracker.Start(update.WorkTask)
		if err != nil {
			return err
		}
		defer func() {
			if updateWorkDone != nil {
				updateWorkDone()
			}
		}()
	}
	var task *models.Task
	var agent *models.LLMConfig
	var exec *models.Execution
	for {
		var err error
		task, err = h.taskRepo.GetByID(ctx, input.TaskID)
		if err != nil || task == nil {
			if err == nil {
				err = fmt.Errorf("task not found: %s", input.TaskID)
			}
			applog.Infof("[handler] startQueuedTaskThreadInput input=%s task=%s load error: %v", input.ID, input.TaskID, err)
			return err
		}
		var unstartable bool
		agent, unstartable, err = h.resolveTaskThreadExecutionAgentBase(ctx, task)
		if err != nil {
			applog.Infof("[handler] startQueuedTaskThreadInput input=%s task=%s model load error: %v", input.ID, task.ID, err)
			return err
		}
		if agent == nil {
			applog.Infof("[handler] startQueuedTaskThreadInput input=%s task=%s no usable current model", input.ID, task.ID)
			if unstartable && h.cancelUnstartableQueuedInput(ctx, input) {
				h.startNextQueuedTurnAfter(ctx, streamingResponseParams{ProjectID: task.ProjectID, TaskID: task.ID, IsTaskFollowup: true}, "")
				return nil
			}
			return fmt.Errorf("model not found for queued task-thread input: %s", input.AgentConfigID)
		}
		exec = &models.Execution{
			TaskID:        input.TaskID,
			AgentConfigID: agent.ID,
			Status:        models.ExecQueued,
			PromptSent:    input.Content,
			AuthorUserID:  input.AuthorUserID, AuthorName: input.AuthorName,
			IsFollowup: true,
		}
		err = h.threadInputRepo.ClaimQueuedForTaskExecutionWithModel(h.workerSvc.TaskAdmissionContext(ctx), input.ID, exec, task.AgentID, agent)
		if errors.Is(err, persistence.ErrTaskModelChanged) {
			continue
		}
		if errors.Is(err, persistence.ErrSwarmNotReady) || errors.Is(err, persistence.ErrSwarmMergerRunning) {
			// Only a manual send needs a response. Automatic promotion waits for completion.
			if guard, ok := persistence.QueueClaimGuardFor(ctx, input.ID); ok && guard.ExpectedTurnID != "" {
				return queuedSwarmConflict(task.SwarmRole, err)
			}
			return nil
		}
		if err != nil {
			if err != persistence.ErrInputNotPending {
				applog.Infof("[handler] startQueuedTaskThreadInput input=%s claim error: %v", input.ID, err)
			}
			// The claim rechecks channel access inside its transaction.
			return h.rejectUnauthorizedQueuedFollowup(ctx, input, err)
		}
		break
	}
	input.Content = exec.PromptSent
	if err := h.applySwarmChildFollowupStart(ctx, task, input.Content); err != nil {
		applog.Infof("[handler] startQueuedTaskThreadInput input=%s swarm child follow-up routing failed: %v", input.ID, err)
		h.completeWithFailure(ctx, exec.ID, exec.TaskID, err.Error(), 0, channelReplyFromThreadInput(input))
		go h.startNextQueuedTurnAfter(context.Background(), streamingResponseParams{ProjectID: task.ProjectID, TaskID: task.ID, IsTaskFollowup: true}, exec.ID)
		return nil
	}
	task.Status = models.StatusQueued
	task.Category = models.CategoryActive
	var attachmentContext string
	var imageAttachments []models.Attachment
	if input.AttachmentSessionID != "" {
		var attErr error
		attachmentContext, imageAttachments, _, attErr = h.processAttachmentsWithReturn(ctx, input.AttachmentSessionID, exec.ID)
		if attErr != nil {
			applog.Infof("[handler] startQueuedTaskThreadInput exec=%s attachment processing error: %v", exec.ID, attErr)
			attachmentContext = fmt.Sprintf("⚠️ Attachment processing error: %v", attErr)
		}
	}
	if h.broadcaster != nil {
		h.broadcaster.Publish(events.TaskEvent{
			ActorUserID:    input.ActorUserID(),
			Type:           events.TaskThreadExecutionStarted,
			ProjectID:      task.ProjectID,
			TaskID:         input.TaskID,
			TaskName:       task.Title,
			ExecID:         exec.ID,
			Message:        input.Content,
			PendingInputID: input.ID,
		})
		h.broadcaster.Publish(events.TaskEvent{
			ActorUserID:    input.ActorUserID(),
			Type:           events.TaskThreadInputApplied,
			ProjectID:      task.ProjectID,
			TaskID:         input.TaskID,
			TaskName:       task.Title,
			ExecID:         exec.ID,
			Message:        input.Content,
			PendingInputID: input.ID,
		})
	}
	h.resumeUserStoppedGoalForManualStart(ctx, input.TaskID, string(input.Source), input.OriginAgent)
	h.reactivateAchievedGoalForManualFollowup(ctx, input.TaskID, string(input.Source), input.OriginAgent)
	priorExecs, _ := h.execRepo.ListByTaskChronologicalLimit(persistence.WithModelHistory(ctx, agent.Provider), exec.TaskID, taskThreadHistoryLimit)
	priorHistory := filterRetryChatHistory(priorExecs, exec.ID, input.RetrySourceExecutionID)
	var agentDef *models.Agent
	if task.AgentDefinitionID != nil && h.agentRepo != nil {
		if ad, adErr := h.agentRepo.GetByID(ctx, *task.AgentDefinitionID); adErr == nil && ad != nil {
			agentDef = ad
		}
	}
	systemContext := combineContexts(buildThreadSystemContext(task.Title, len(priorHistory) > 0, ""), h.taskGoalContext(ctx, task.ID, agentDef))
	workDir, worktreeContext, workDirErr := h.resolveWorktreeWorkDir(ctx, task)
	if workDirErr != nil {
		h.completeWithFailure(ctx, exec.ID, exec.TaskID, workDirErr.Error(), 0, channelReplyFromThreadInput(input))
		go h.startNextQueuedTurnAfter(context.Background(), streamingResponseParams{ProjectID: task.ProjectID, TaskID: task.ID, IsTaskFollowup: true}, exec.ID)
		return nil
	}
	var automationContext *models.AutomationContext
	if h.automationGraphSvc != nil {
		if value, contextErr := h.automationGraphSvc.ContextForThreadInput(ctx, task.ProjectID, input.ID); contextErr != nil {
			applog.Infof("[handler] startQueuedTaskThreadInput input=%s automation context load failed: %v", input.ID, contextErr)
		} else if len(value.Bindings) > 0 {
			automationContext = &value
		}
	}
	principalID := ""
	if p, ok := models.PrincipalFromContext(ctx); ok {
		principalID = "user:" + p.UserID
	}

	h.startStreamingResponse(ctx, streamingResponseParams{
		ScheduleTimezone:       input.ScheduleTimezone,
		GoalID:                 input.GoalID,
		PrincipalID:            principalID,
		ExecID:                 exec.ID,
		RetrySourceExecutionID: input.RetrySourceExecutionID,
		TaskID:                 exec.TaskID,
		Message:                input.Content,
		Agent:                  *agent,
		AgentDefinition:        agentDef,
		ChatHistory:            priorHistory,
		ProjectID:              task.ProjectID,
		SystemContext:          combineContexts(systemContext, worktreeContext),
		AttachmentContext:      attachmentContext,
		WorkDir:                workDir,

		ImageAttachments:  imageAttachments,
		IsTaskFollowup:    true,
		Surface:           surfaceForThreadInput(input),
		ChannelReply:      channelReplyFromThreadInput(input),
		RuntimeTools:      h.xRuntimeToolsForThreadInput(task.ID, input),
		InputOrigin:       string(input.Source),
		InputOriginAgent:  input.OriginAgent,
		Task:              task,
		AutomationContext: automationContext,
		updateWorkDone:    updateWorkDone,
	})
	updateWorkDone = nil
	return nil
}

func (h *Handler) registerTaskCancellation(taskID string, cancel context.CancelFunc) uint64 {
	if h.workerSvc != nil {
		return h.workerSvc.RegisterCancelOwned(taskID, cancel)
	}
	return 0
}

// deregisterTaskCancellation removes a task's cancel function from the worker service.
// No-op if worker service is unavailable.
func (h *Handler) deregisterTaskCancellation(taskID string, registrationID uint64) {
	if h.workerSvc != nil {
		h.workerSvc.DeregisterCancelOwned(taskID, registrationID)
	}
}

// completeWithFinalizationError preserves cancellation ownership when Stop or a
// deadline interrupts finalization, just as cancellation during the model call does.
func (h *Handler) completeWithFinalizationError(ctx context.Context, execID, taskID string, err error, output string, tokensUsed int, durationMs int64, completionOptions ...interface{}) models.ExecutionStatus {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		telegramMessageID, channelReply := parseCompletionOptions(completionOptions...)
		h.completeWithCancellation(ctx, execID, taskID, output, tokensUsed, durationMs, telegramMessageID, channelReply)
		return models.ExecCancelled
	}
	h.completeWithFailureAndOutput(ctx, execID, taskID, err.Error(), output, tokensUsed, durationMs, completionOptions...)
	return models.ExecFailed
}

func (h *Handler) completeTaskSuccess(ctx context.Context, execID, taskID, output, workDir string, tokensUsed int, durationMs int64, completionOptions ...interface{}) (persistence.CompleteSuccessOutcome, error) {
	telegramMessageID, channelReply := parseCompletionOptions(completionOptions...)

	// Keep the execution running until its diff and merge state are ready. Both
	// stream events and database catch-up can trigger the client's final refresh.
	readiness, err := h.execRepo.SuccessCompletionReadiness(ctx, execID)
	if err != nil {
		return persistence.CompleteSuccessAlreadyTerminal, err
	}
	if readiness != persistence.CompleteSuccessCompleted {
		return readiness, nil
	}
	// Load task state before publishing the terminal event so any final status
	// transition is visible when the client refreshes in response to ExecCompleted.
	task, err := h.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return readiness, err
	}
	if task != nil && h.llmSvc != nil && task.SwarmStatus == models.DynamicSwarm && task.SwarmRole == models.SwarmRoleParent {
		unlock, err := h.llmSvc.LockSharedFinalization(ctx, task)
		if err != nil {
			return readiness, err
		}
		defer unlock()
	}
	// Capture changes and clear stale merge state before completion becomes visible.
	var commitErr error
	if workDir != "" {
		execForCommit, _ := h.execRepo.GetByID(persistence.WithExecutionPayload(ctx, persistence.ExecutionPrompt), execID)
		var diffOutput string
		diffOutput, commitErr = h.captureTaskDiffOutput(ctx, task, execForCommit, workDir, output)

		if diffOutput != "" {
			if err := h.execRepo.UpdateDiffOutput(ctx, execID, diffOutput); err != nil {
				applog.Infof("[handler] completeWithSuccess exec=%s error updating diff: %v", execID, err)
			}

			// Reset stale terminal merge states when follow-up creates new changes.
			if task != nil && task.WorktreePath != "" &&
				(task.MergeStatus == models.MergeStatusMerged || task.MergeStatus == models.MergeStatusConflict) {
				applog.Infof("[handler] completeWithSuccess task=%s resetting merge_status from %s to pending (new changes detected)", taskID, task.MergeStatus)
				if err := h.taskRepo.UpdateMergeStatus(ctx, taskID, models.MergeStatusPending); err != nil {
					applog.Infof("[handler] completeWithSuccess task=%s error resetting merge status: %v", taskID, err)
				}
			}
		}
	}

	if task != nil && task.HasGitAutomation() && h.worktreeSvc == nil {
		return readiness, errors.New("Git automation is unavailable.")
	}
	if task != nil && h.worktreeSvc != nil && (task.HasGitAutomation() || task.WorktreePath != "") {
		if err := h.worktreeSvc.FinalizeGit(ctx, taskID, &models.Execution{ID: execID, Output: output, TokensUsed: tokensUsed, DurationMs: durationMs}, commitErr); err != nil {
			return readiness, err
		}
	}
	// The shared publisher validates the returned head before saving it. A second
	// live read may still see GitHub's previous head. Legacy tasks without a Git
	// checkpoint must still pass the existing live publication check.
	if task != nil && h.automationGraphSvc != nil {
		fresh, err := h.taskRepo.GetByID(ctx, taskID)
		if err != nil {
			return readiness, err
		}
		task = fresh
	}
	if task != nil && task.GitAutoRun != execID {
		if blocked, reason := h.blockGitHubSDLCSuccessWithoutPullRequest(ctx, task); blocked {
			return readiness, errors.New(reason)
		}
	}
	outcome, err := h.taskRepo.CompleteExecutionSuccess(ctx, execID, output, tokensUsed, durationMs)
	if err != nil {
		applog.Infof("[handler] completeWithSuccess exec=%s error completing execution: %v", execID, err)
		return persistence.CompleteSuccessAlreadyTerminal, err
	}
	if outcome == persistence.CompleteSuccessPendingSteering {
		applog.Infof("[handler] completeWithSuccess exec=%s deferred completion because pending steering exists", execID)
		return outcome, nil
	}
	if outcome == persistence.CompleteSuccessAlreadyTerminal {
		applog.Infof("[handler] completeWithSuccess exec=%s skipped because execution is already terminal", execID)
		return outcome, nil
	}
	// Only invalidate after terminal admission succeeds: pending steering may
	// continue this same execution and produce a new diff.
	if task != nil && workDir != "" {
		project, _ := h.projectRepo.GetByID(ctx, task.ProjectID)
		repoDir, _, _, managed := resolveTaskChangesWorktreeRefs(task, project, workDir)
		if managed {
			if err := service.InvalidateEmptyTaskDiff(ctx, h.execRepo, task, execID, repoDir); err != nil {
				applog.Infof("[handler] could not verify empty task diff task=%s: %v", task.ID, err)
			}
		}
	}
	if h.worktreeSvc != nil && task != nil && (task.HasGitAutomation() || task.WorktreePath != "") {
		h.worktreeSvc.ReconcilePendingGit(ctx, taskID)
	}
	h.publishExecutionTerminal(execID, models.ExecCompleted, "")
	h.sendChannelResponse(ctx, task, channelReply, output, "", telegramMessageID, execID)
	h.notifySwarmChildTerminal(ctx, taskID)
	return persistence.CompleteSuccessCompleted, nil
}

func (h *Handler) blockGitHubSDLCSuccessWithoutPullRequest(ctx context.Context, task *models.Task) (bool, string) {
	if h == nil || task == nil || h.automationGraphSvc == nil {
		return false, ""
	}
	provenance, err := h.automationGraphSvc.GitHubIssueTaskProvenance(ctx, task.ProjectID, task.ID)
	if err != nil {
		return true, fmt.Sprintf("GitHub SDLC pull request publication could not be verified: %v", err)
	}
	if provenance == nil {
		return false, ""
	}
	if h.taskPullRequestRepo == nil {
		return true, "GitHub SDLC pull request publication could not be verified because pull request records are unavailable"
	}
	pullRequest, err := h.taskPullRequestRepo.GetByTaskID(ctx, task.ID)
	if err != nil {
		return true, fmt.Sprintf("GitHub SDLC pull request publication could not be verified: %v", err)
	}
	if pullRequest == nil {
		return true, "GitHub SDLC implementation completed without publishing a pull request; rerun after resolving PR publication"
	}
	if !service.IsOpenPullRequestState(pullRequest.PRState) {
		state := strings.TrimSpace(pullRequest.PRState)
		if state == "" {
			state = "not open"
		}
		return true, fmt.Sprintf("GitHub SDLC implementation linked pull request #%d is %s; rerun after resolving PR publication", pullRequest.PRNumber, state)
	}
	if h.githubSvc == nil || h.projectRepo == nil {
		return true, "GitHub SDLC pull request publication could not be verified because GitHub live-state verification is unavailable"
	}
	project, err := h.projectRepo.GetByID(ctx, task.ProjectID)
	if err != nil {
		return true, fmt.Sprintf("GitHub SDLC pull request publication could not be verified: %v", err)
	}
	if project == nil {
		return true, "GitHub SDLC pull request publication could not be verified because the project was not found"
	}
	repoPathForResolution := ""
	if strings.TrimSpace(project.RepoURL) == "" {
		repoPathForResolution = project.RepoPath
	}
	repoRef, err := h.githubSvc.ResolveRepo(ctx, project.RepoURL, repoPathForResolution)
	if err != nil {
		return true, fmt.Sprintf("GitHub SDLC pull request publication could not be verified: %v", err)
	}
	repoRef.ProjectID = project.ID
	if err := service.ConfigureProjectGitHub(ctx, h.githubSvc, repoRef); err != nil {
		return true, fmt.Sprintf("GitHub SDLC pull request publication could not be verified: %v", err)
	}
	targetRepo, err := service.TaskPullRequestTarget(pullRequest.PRURL, pullRequest.PRNumber, repoRef)
	if err != nil {
		return true, fmt.Sprintf("GitHub PR target could not be verified: %v", err)
	}
	livePR, err := h.githubSvc.GetPullRequest(ctx, targetRepo, pullRequest.PRNumber)
	if err != nil {
		return true, fmt.Sprintf("GitHub SDLC pull request publication could not be verified: %v", err)
	}
	if pullRequest.HeadRepoURL != "" {
		head, err := service.SameHostGitHubRepo(pullRequest.HeadRepoURL, repoRef)
		if err != nil {
			return true, fmt.Sprintf("GitHub PR source could not be verified: %v", err)
		}
		if !strings.EqualFold(head.FullName, repoRef.FullName) {
			validator, ok := h.githubSvc.(interface {
				ValidatePublicationRepository(context.Context, *service.GitHubRepoRef, *service.GitHubRepoRef) error
			})
			if !ok {
				return true, "GitHub integration cannot verify the publication fork"
			}
			if err := validator.ValidatePublicationRepository(ctx, repoRef, head); err != nil {
				return true, fmt.Sprintf("GitHub PR source could not be verified: %v", err)
			}
		}
		repoRef = head
	}
	if err := service.ValidateTaskPullRequestCurrentPublication(project, task, repoRef, livePR, pullRequest.PublishedHeadSHA); err != nil {
		return true, fmt.Sprintf("GitHub SDLC implementation linked pull request #%d is not reviewable with the current published task work: %v; rerun after resolving PR publication", pullRequest.PRNumber, err)
	}
	return false, ""
}

// Cancelling the final input leaves no execution to send a completion event.
func (h *Handler) recheckSwarmAfterInputCancellation(ctx context.Context, input *models.ThreadInput) {
	if h.swarmSvc == nil || input == nil || input.Scope != models.ThreadInputScopeTask {
		return
	}
	task, err := h.taskRepo.GetByID(ctx, input.TaskID)
	if err != nil {
		applog.Infof("[handler] checking cancelled input task=%s: %v", input.TaskID, err)
		return
	}
	if task == nil || task.ParentTaskID == nil || !models.IsSwarmChildRole(task.SwarmRole) {
		return
	}
	if task.Status != models.StatusCompleted && task.Status != models.StatusFailed && task.Status != models.StatusCancelled {
		return
	}
	if err := h.swarmSvc.RecomputeParentStatus(ctx, *task.ParentTaskID); err != nil {
		applog.Infof("[handler] swarm input cancellation task=%s: %v", task.ID, err)
	}
}

func (h *Handler) notifySwarmChildTerminal(ctx context.Context, taskID string) {
	if h.swarmSvc == nil || taskID == "" {
		return
	}
	if err := h.swarmSvc.OnChildCompleted(ctx, taskID); err != nil {
		applog.Infof("[handler] swarm child completion hook task=%s error: %v", taskID, err)
	}
}

func (h *Handler) recordStreamingUsage(ctx context.Context, params streamingResponseParams, result llmcontracts.AgentResult, status, errMsg string, durationMs int64) {
	if ctx == nil || ctx.Err() != nil {
		ctx = context.Background()
	}
	operation := string(llmcontracts.OperationStreaming)
	if params.IsTaskFollowup {
		operation = "task_followup"
	}
	service.RecordUsageFromResult(ctx, h.usageRepo, service.UsageCapture{
		ProjectID:    params.ProjectID,
		TaskID:       params.TaskID,
		ExecutionID:  params.ExecID,
		ChatThreadID: params.TaskID,
		TurnID:       params.ExecID,
		Operation:    operation,
		Status:       status,
		ErrorMessage: errMsg,
		LatencyMs:    durationMs,
		OccurredAt:   time.Now().UTC(),
	}, params.Agent, result)
}

func parseCompletionOptions(options ...interface{}) (int, service.ChannelReplyContext) {
	var telegramMessageID int
	var channelReply service.ChannelReplyContext
	for _, option := range options {
		switch v := option.(type) {
		case int:
			telegramMessageID = v
		case service.ChannelReplyContext:
			channelReply = v
		}
	}
	return telegramMessageID, channelReply
}

func (h *Handler) completeWithCancellation(parent context.Context, execID, taskID, output string, tokensUsed int, durationMs int64, telegramMessageID int, channelReply ...service.ChannelReplyContext) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 30*time.Second)
	defer cancel()
	h.requeuePendingSteeringForExecution(ctx, execID)
	if err := h.execRepo.Complete(ctx, execID, models.ExecCancelled, output, "cancelled", tokensUsed, durationMs); err != nil {
		applog.Infof("[handler] completeWithCancellation exec=%s error completing cancelled execution: %v", execID, err)
	} else {
		h.publishExecutionTerminal(execID, models.ExecCancelled, "cancelled")
	}
	finalized, err := h.taskRepo.FinalizeExecutionCancellation(ctx, taskID, execID)
	if err != nil {
		applog.Infof("[handler] completeWithCancellation task=%s error finalizing cancellation: %v", taskID, err)
	} else if !finalized {
		applog.Infof("[handler] completeWithCancellation task=%s exec=%s preserved newer active execution", taskID, execID)
	}
	task, err := h.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		applog.Infof("[handler] completeWithCancellation task=%s error getting task: %v", taskID, err)
		return
	}
	if finalized && task != nil && task.Category == models.CategoryBacklog {
		applog.Infof("[handler] completeWithCancellation task=%s moved to backlog", taskID)
	}
	reply := service.ChannelReplyContext{}
	if len(channelReply) > 0 {
		reply = channelReply[0]
	}
	h.notifySwarmChildTerminal(ctx, taskID)
	h.sendChannelResponse(ctx, task, reply, output, "cancelled", telegramMessageID, execID)
}

func (h *Handler) sendChannelResponse(ctx context.Context, task *models.Task, reply service.ChannelReplyContext, output, errMsg string, telegramMessageID int, execution ...string) {
	if task == nil {
		return
	}
	if h.channelMessageRouter.ForWork(task.ID, execution...).HandleReply(ctx, task, reply, output, errMsg) {
		return
	}
	if task.Category != models.CategoryChat && reply.Source == "" {
		return
	}
	if reply.Source == models.TaskOriginTelegram && task.Category != models.CategoryChat && reply.TelegramChatID != 0 {
		if h.telegramService != nil {
			h.telegramService.SendTaskCompletionToChat(ctx, reply.TelegramChatID, task.Title, output, errMsg)
		}
		return
	}
	if reply.Source == models.TaskOriginSlack && task.Category != models.CategoryChat && reply.SlackChannelID != "" {
		if svc, ok := h.slackSvc.(interface {
			SendTaskCompletionToThread(context.Context, string, string, string, string, string, string)
		}); ok {
			svc.SendTaskCompletionToThread(ctx, reply.SlackChannelID, reply.SlackThreadTS, task.Title, output, errMsg, reply.SlackUserID)
		}
		return
	}
	if reply.Source == models.TaskOriginDiscord && task.Category != models.CategoryChat && reply.DiscordChannelID != "" {
		if svc, ok := h.discordSvc.(interface {
			SendTaskCompletionToThread(context.Context, string, string, string, string, string, string, string)
		}); ok {
			svc.SendTaskCompletionToThread(ctx, reply.DiscordChannelID, reply.DiscordThreadID, reply.DiscordMessageID, task.Title, output, errMsg, reply.DiscordUserID)
		}
		return
	}
	if reply.Source == models.TaskOriginX && reply.XReplyToTweetID != "" {
		return
	}
	switch task.CreatedVia {
	case models.TaskOriginTelegram:
		if h.telegramService == nil {
			return
		}
		if task.Category == models.CategoryChat {
			h.telegramService.SendChatResponse(ctx, *task, output, errMsg, telegramMessageID)
		} else {
			h.telegramService.SendTaskCompletionNotification(ctx, *task, output, errMsg)
		}
	case models.TaskOriginSlack:
		if task.Category == models.CategoryChat {
			if svc, ok := h.slackSvc.(interface {
				SendChatResponse(context.Context, models.Task, string, string)
			}); ok {
				svc.SendChatResponse(ctx, *task, output, errMsg)
			}
		} else if svc, ok := h.slackSvc.(interface {
			SendTaskCompletionNotification(context.Context, models.Task, string, string)
		}); ok {
			svc.SendTaskCompletionNotification(ctx, *task, output, errMsg)
		}
	case models.TaskOriginDiscord:
		if task.Category == models.CategoryChat {
			if svc, ok := h.discordSvc.(interface {
				SendChatResponse(context.Context, models.Task, string, string)
			}); ok {
				svc.SendChatResponse(ctx, *task, output, errMsg)
			}
		} else if svc, ok := h.discordSvc.(interface {
			SendTaskCompletionNotification(context.Context, models.Task, string, string)
		}); ok {
			svc.SendTaskCompletionNotification(ctx, *task, output, errMsg)
		}
	}
}

// resolveTaskChangesWorktreeRefs identifies the managed worktree and explicit
// comparison target used by Task Changes. Worktree tasks are review views: the
// base is the task's merge target (or resolved repository default), and the tip
// is the current worktree state. git diff HEAD is reserved for non-worktree
// executions that only expose pending changes.
func resolveTaskChangesWorktreeRefs(task *models.Task, project *models.Project, workDir string) (repoDir, branch, target string, ok bool) {
	if task == nil || project == nil || project.RepoPath == "" || workDir == "" || !service.IsGitRepo(workDir) {
		return "", "", "", false
	}
	managedPath := task.WorktreePath == workDir
	if !managedPath {
		rel, err := filepath.Rel(project.RepoPath, workDir)
		base := filepath.Base(workDir)
		expectedBase := "task_" + task.ID
		managedPath = err == nil && !filepath.IsAbs(rel) && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) &&
			filepath.Dir(rel) == ".worktrees" && (base == expectedBase || strings.HasPrefix(base, expectedBase+"_followup_"))
	}
	if !managedPath {
		return "", "", "", false
	}

	target = task.MergeTargetBranch
	if target == "" {
		target = service.GetDefaultBranch(project.RepoPath)
	}
	if target == "" {
		return "", "", "", false
	}
	branch = service.GetCurrentBranch(workDir)
	if branch == "" {
		branch = task.WorktreeBranch
	}
	return project.RepoPath, branch, target, true
}

func (h *Handler) startFollowupDiffSnapshotBroadcast(ctx context.Context, taskID, execID, workDir string, isTaskFollowup bool) (chan struct{}, chan struct{}) {
	if !isTaskFollowup || workDir == "" || h.fileChangeBroadcaster == nil || h.execRepo == nil {
		return nil, nil
	}

	task, err := h.taskRepo.GetByID(ctx, taskID)
	if err != nil || task == nil {
		return nil, nil
	}

	project, _ := h.projectRepo.GetByID(ctx, task.ProjectID)
	repoDir, worktreeBranch, targetBranch, worktreeDiff := resolveTaskChangesWorktreeRefs(task, project, workDir)
	if worktreeDiff {
		applog.Debugf("[task-changes] follow-up diff base task=%s target=%s branch=%s worktree=%s", task.ID, targetBranch, worktreeBranch, workDir)
	}

	captureDiff := func() string {
		if worktreeDiff {
			return service.GetWorktreeDiffWithUncommitted(repoDir, worktreeBranch, targetBranch, workDir)
		}
		return h.llmSvc.CaptureGitDiff(workDir)
	}

	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()

		state := &service.DiffSnapshotState{}
		publish := func(final bool) {
			diffOutput := captureDiff()
			if diffOutput == "" {
				return
			}
			service.PublishDiffSnapshotIfChanged(ctx, h.execRepo, h.fileChangeBroadcaster, state, taskID, execID, diffOutput, final)
		}

		for {
			select {
			case <-stop:
				publish(true)
				return
			default:
			}

			select {
			case <-stop:
				publish(true)
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				publish(false)
			}
		}
	}()

	return stop, done
}

func (h *Handler) captureTaskDiffOutput(ctx context.Context, task *models.Task, exec *models.Execution, workDir string, outputSummary string) (string, error) {
	if workDir == "" {
		return "", nil
	}

	if task != nil && task.SharedWorker() {
		return h.llmSvc.CaptureGitDiff(workDir), nil
	}
	if task != nil {
		project, _ := h.projectRepo.GetByID(ctx, task.ProjectID)
		repoDir, worktreeBranch, targetBranch, worktreeDiff := resolveTaskChangesWorktreeRefs(task, project, workDir)
		if worktreeDiff {
			if task.HoldSharedGit() {
				return service.SharedWorktreeDiff(task, repoDir), nil
			}
			commitCtx := service.WorktreeCommitMessageContext{
				Phase:     service.WorktreeCommitPhaseFollowup,
				TaskTitle: task.Title,
				Summary:   outputSummary,
			}
			if exec != nil {
				commitCtx.TurnIntent = exec.PromptSent
				if h.llmSvc != nil {
					commitCtx.DiffSummary = h.llmSvc.SummarizeWorktreeCommitDiffForAgentID(service.WithDirectUsageProject(ctx, task.ProjectID), workDir, exec.AgentConfigID, commitCtx)
				}
			}
			commitErr := service.WithRepositoryMutation(repoDir, func() error {
				if h.llmSvc != nil {
					return h.llmSvc.CommitTaskWorktreeChanges(ctx, task, exec, workDir, service.BuildWorktreeCommitMessage(workDir, commitCtx))
				}
				return service.CommitWorktreeChangesContext(ctx, workDir, service.BuildWorktreeCommitMessage(workDir, commitCtx))
			})
			if commitErr != nil {
				applog.Infof("[handler] error committing task follow-up worktree changes task=%s worktree=%s: %v", task.ID, workDir, commitErr)
			}
			return service.GetWorktreeDiffWithUncommitted(repoDir, worktreeBranch, targetBranch, workDir), commitErr
		}
	}

	return h.llmSvc.CaptureGitDiff(workDir), nil
}

// completeWithFailure marks an execution and its task as failed, moves it to backlog,
// and creates a failure alert. Keep the caller’s authorization when the LLM times out.
func (h *Handler) completeWithFailure(parent context.Context, execID, taskID, errorMessage string, durationMs int64, completionOptions ...interface{}) {
	telegramMessageID, channelReply := parseCompletionOptions(completionOptions...)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 30*time.Second)
	defer cancel()

	h.requeuePendingSteeringForExecution(ctx, execID)
	if err := h.execRepo.Complete(ctx, execID, models.ExecFailed, "", errorMessage, 0, durationMs); err != nil {
		applog.Infof("[handler] completeWithFailure exec=%s error completing execution: %v", execID, err)
	} else {
		h.publishExecutionTerminal(execID, models.ExecFailed, errorMessage)
	}

	if err := h.taskRepo.UpdateStatus(ctx, taskID, models.StatusFailed); err != nil {
		applog.Infof("[handler] completeWithFailure task=%s error updating status: %v", taskID, err)
	}

	// Move task to backlog so it can be re-executed
	task, err := h.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		applog.Infof("[handler] completeWithFailure task=%s error getting task: %v", taskID, err)
		return
	}
	h.sendChannelResponse(ctx, task, channelReply, "", errorMessage, telegramMessageID, execID)
	if task != nil && (task.Category == models.CategoryActive || task.Category == models.CategoryCompleted) {
		if err := h.taskRepo.UpdateCategory(ctx, taskID, models.CategoryBacklog); err != nil {
			applog.Infof("[handler] completeWithFailure task=%s error moving to backlog: %v", taskID, err)
		} else {
			applog.Infof("[handler] completeWithFailure task=%s moved to backlog", taskID)
		}
	}

	// Create failure alert
	if task != nil && h.alertSvc != nil {
		if err := h.alertSvc.CreateTaskFailedAlert(ctx, task.ProjectID, taskID, execID, task.Title, errorMessage); err != nil {
			applog.Infof("[handler] completeWithFailure task=%s error creating alert: %v", taskID, err)
		}
	}
	h.notifySwarmChildTerminal(ctx, taskID)
}

// completeWithFailureAndOutput is like completeWithFailure but preserves partial output
// (e.g., when max_tokens is hit and the LLM produced output before the limit).
func (h *Handler) completeWithFailureAndOutput(parent context.Context, execID, taskID, errorMessage, output string, tokensUsed int, durationMs int64, completionOptions ...interface{}) {
	telegramMessageID, channelReply := parseCompletionOptions(completionOptions...)
	ctx, cancel := context.WithTimeout(context.WithoutCancel(parent), 30*time.Second)
	defer cancel()

	h.requeuePendingSteeringForExecution(ctx, execID)
	if err := h.execRepo.Complete(ctx, execID, models.ExecFailed, output, errorMessage, tokensUsed, durationMs); err != nil {
		applog.Infof("[handler] completeWithFailureAndOutput exec=%s error completing execution: %v", execID, err)
	} else {
		h.publishExecutionTerminal(execID, models.ExecFailed, errorMessage)
	}

	if err := h.taskRepo.UpdateStatus(ctx, taskID, models.StatusFailed); err != nil {
		applog.Infof("[handler] completeWithFailureAndOutput task=%s error updating status: %v", taskID, err)
	}

	// Move task to backlog so it can be re-executed
	task, err := h.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		applog.Infof("[handler] completeWithFailureAndOutput task=%s error getting task: %v", taskID, err)
		return
	}
	h.sendChannelResponse(ctx, task, channelReply, output, errorMessage, telegramMessageID, execID)
	if task != nil && (task.Category == models.CategoryActive || task.Category == models.CategoryCompleted) {
		if err := h.taskRepo.UpdateCategory(ctx, taskID, models.CategoryBacklog); err != nil {
			applog.Infof("[handler] completeWithFailureAndOutput task=%s error moving to backlog: %v", taskID, err)
		} else {
			applog.Infof("[handler] completeWithFailureAndOutput task=%s moved to backlog", taskID)
		}
	}

	// Create failure alert
	if task != nil && h.alertSvc != nil {
		if err := h.alertSvc.CreateTaskFailedAlert(ctx, task.ProjectID, taskID, execID, task.Title, errorMessage); err != nil {
			applog.Infof("[handler] completeWithFailureAndOutput task=%s error creating alert: %v", taskID, err)
		}
	}
	h.notifySwarmChildTerminal(ctx, taskID)
}

// filterChatHistory filters a list of executions to exclude the current execution
// and any running executions, returning only completed/failed executions for
// conversation context.
//
// The function ensures the returned slice is non-nil (even when empty) so that
// CallAgentDirectStreaming correctly routes to the chat path instead of treating
// it as a single-turn execution.
//
// Parameters:
//   - executions: all executions to filter (typically from a task or chat history)
//   - currentExecID: the execution ID currently being processed (will be excluded)
//
// Returns a slice of executions suitable for conversation history, preserving order.
func filterChatHistory(executions []models.Execution, currentExecID string) []models.Execution {
	if len(executions) == 0 {
		return []models.Execution{}
	}

	start := 0
	for i := len(executions) - 1; i >= 0; i-- {
		if executions[i].StartsNewContext && executions[i].ID != currentExecID {
			start = i
			break
		}
	}
	result := make([]models.Execution, 0, len(executions)-start)
	for i := start; i < len(executions); i++ {
		if executions[i].ID == currentExecID || executions[i].Status == models.ExecRunning {
			continue
		}
		result = append(result, executions[i])
	}
	return result
}

func filterRetryChatHistory(executions []models.Execution, currentExecID, failedSourceExecID string) []models.Execution {
	history := filterChatHistory(executions, currentExecID)
	filtered := make([]models.Execution, 0, len(history))
	for _, exec := range history {
		if exec.ID == failedSourceExecID {
			continue
		}
		filtered = append(filtered, exec)
	}
	return filtered
}

// selectAgent handles agent selection with vision-awareness for both chat and task thread.
//
// Selection logic:
//   - If agentID is "default", uses the project's default model (marked IsDefault in agent_configs)
//   - If agentID is specified (not "auto", "default", or empty), validates and returns that agent
//   - If agentID is "auto" or empty, automatically selects based on:
//   - Message complexity (using service.AnalyzeComplexity)
//   - Vision requirements (hasImages flag)
//   - Available vision-capable models (Anthropic provider required for images)
//
// Parameters:
//   - ctx: request context
//   - agentID: specific agent ID, "auto", "default", or empty for auto-selection
//   - message: user's message text (used for complexity analysis)
//   - hasImages: whether the request includes image attachments
//
// Returns the selected LLM configuration or an error if no suitable agent is found.
// Logs a warning if a non-Anthropic agent is explicitly selected with image attachments.
func (h *Handler) selectAgent(ctx context.Context, agentID, message string, hasImages bool) (*models.LLMConfig, error) {
	// Default model selection
	if agentID == "default" {
		return h.selectDefaultAgent(ctx, hasImages)
	}

	// Explicit agent selection
	if agentID != "" && agentID != "auto" {
		return h.selectExplicitAgent(ctx, agentID, hasImages)
	}

	// Auto-select
	return h.autoSelectAgent(ctx, message, hasImages)
}

// selectDefaultAgent retrieves the project's default model (the one marked IsDefault in agent_configs).
// Falls back to the first available agent if no default is configured.
// selectTaskAgent applies project defaults only to the explicit Default choice.
func (h *Handler) selectTaskAgent(ctx context.Context, projectID, agentID, message string, hasImages bool) (*models.LLMConfig, error) {
	if agentID == "default" && h.projectRepo != nil && projectID != "" {
		project, err := h.projectRepo.GetByID(ctx, projectID)
		if err != nil {
			return nil, err
		}
		if project != nil && project.DefaultAgentConfigID != nil {
			model, err := h.llmConfigRepo.GetByID(ctx, *project.DefaultAgentConfigID)
			if err != nil || (model != nil && model.Model != "pending-discovery" && model.SupportedForConnection()) {
				return model, err
			}
		}
	}
	return h.selectAgent(ctx, agentID, message, hasImages)
}

func (h *Handler) selectDefaultAgent(ctx context.Context, hasImages bool) (*models.LLMConfig, error) {
	agent, err := h.llmConfigRepo.GetDefault(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to get default agent: %w", err)
	}
	if agent == nil || agent.Model == "pending-discovery" || !agent.SupportedForConnection() {
		agents, err := h.llmConfigRepo.List(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list agents: %w", err)
		}
		for _, candidate := range agents {
			if candidate.DiscoveryVisible && candidate.Model != "pending-discovery" && candidate.SupportedForConnection() {
				return &candidate, nil
			}
		}
		return nil, errNoModels
	}
	if hasImages && !agent.IsAnthropicAPIKey() && !agent.IsOAuth() {
		applog.Infof("[handler] selectDefaultAgent warning: agent %s may not support vision with image attachments", agent.Name)
	}
	return agent, nil
}

// selectExplicitAgent retrieves and validates an explicitly specified agent.
func (h *Handler) selectExplicitAgent(ctx context.Context, agentID string, hasImages bool) (*models.LLMConfig, error) {
	agent, err := h.llmConfigRepo.GetByID(ctx, agentID)
	if err != nil {
		return nil, fmt.Errorf("failed to get agent %s: %w", agentID, err)
	}
	if agent == nil {
		return nil, fmt.Errorf("agent %s not found", agentID)
	}
	if hasImages && !agent.IsAnthropicAPIKey() && !agent.IsOAuth() {
		applog.Infof("[handler] selectExplicitAgent warning: agent %s may not support vision with image attachments", agent.Name)
	}
	return agent, nil
}

// autoSelectAgent automatically selects an agent based on message complexity and vision requirements.
func (h *Handler) autoSelectAgent(ctx context.Context, message string, hasImages bool) (*models.LLMConfig, error) {
	selectedID, err := service.AutoModelID(ctx, h.llmConfigRepo, message, hasImages)
	if err != nil {
		return nil, err
	}
	agent, err := h.llmConfigRepo.GetByID(ctx, selectedID)
	if err != nil {
		return nil, fmt.Errorf("failed to hydrate selected agent %s: %w", selectedID, err)
	}
	if agent == nil {
		return nil, fmt.Errorf("selected agent %s not found", selectedID)
	}
	return agent, nil
}

// resolveWorkDir retrieves the repository path for a project to use as the
// working directory for model calls and task execution.
//
// Returns an empty string if the project is not found or has no configured repo path.
// This graceful degradation allows the LLM service to handle missing work directories
// appropriately based on the agent type.
func (h *Handler) resolveWorkDir(ctx context.Context, projectID string) string {
	if project, err := h.projectSvc.GetByID(ctx, projectID); err == nil && project != nil {
		return project.RepoPath
	}
	return ""
}

// resolveWorktreeWorkDir resolves the working directory for a task followup,
// preferring the task's git worktree. Falls back to project repo path for
// non-git projects, chat tasks, or when worktree service is unavailable.
func (h *Handler) resolveWorktreeWorkDir(ctx context.Context, task *models.Task) (string, string, error) {
	project, err := h.projectSvc.GetByID(ctx, task.ProjectID)
	if err != nil || project == nil || project.RepoPath == "" {
		return "", "", nil
	}
	repoDir := project.RepoPath

	if task.Category == models.CategoryChat || !service.IsGitRepo(repoDir) {
		return repoDir, "", nil
	}

	if h.worktreeSvc == nil {
		return repoDir, "", nil
	}

	wtPath, wtBranch, skipStartupSync, wtErr := h.worktreeSvc.SetupFollowupWorktree(ctx, task, repoDir)
	if wtErr != nil {
		applog.Infof("[handler] resolveWorktreeWorkDir worktree setup failed for task %s; refusing to use main repo: %v", task.ID, wtErr)
		return "", "", fmt.Errorf("setting up isolated task worktree: %w", wtErr)
	}
	if task.SharedWorker() {
		return wtPath, "", nil
	}
	task.WorktreePath = wtPath
	task.WorktreeBranch = wtBranch

	if skipStartupSync {
		applog.Infof("[handler] resolveWorktreeWorkDir task=%s using fresh current-target follow-up worktree path=%s", task.ID, wtPath)
		return wtPath, "", nil
	}

	if syncErr := h.worktreeSvc.SyncWorktreeFromMainAtStart(ctx, task, repoDir); syncErr != nil {
		var conflictErr *service.StartupSyncConflictError
		if errors.As(syncErr, &conflictErr) {
			return wtPath, buildStartupSyncConflictContext(conflictErr), nil
		}
		return "", "", syncErr
	}
	return wtPath, "", nil
}

// executeChatTaskCreationRequests creates tasks from typed runtime-tool requests,
// copies Chat attachments, and defers activation until attachment publication succeeds.
func (h *Handler) executeChatTaskCreationRequests(ctx context.Context, execID, projectID string, taskRequests []service.TaskCreationRequest, agents []models.LLMConfig, channelReply ...service.ChannelReplyContext) (string, int) {
	if len(taskRequests) == 0 {
		return "", 0
	}

	applog.Infof("[handler] executeChatTaskCreationRequests exec=%s found %d task creation requests", execID, len(taskRequests))

	chatAtts, err := h.listMessageAttachments(ctx, execID)
	if err != nil {
		applog.Infof("[handler] attachment lifecycle stage=metadata-load execution=%s destination_task=uncreated error=%v", execID, err)
		return fmt.Sprintf("Failed to create %d task(s): Chat attachments could not be loaded; no tasks were created.", len(taskRequests)), 0
	}
	deferredRequestIndexes := h.deferActiveTasksWithAttachments(taskRequests, chatAtts, agents)

	if reply := firstChannelReply(channelReply); reply.Source == models.TaskOriginEmail && h.authMode != auth.AuthModeDisabled && h.projectAccessSvc != nil {
		ctx, err = h.emailTaskContext(ctx, execID, projectID, reply)
		if err != nil {
			return "Email authorization unavailable. No tasks were created.", 0
		}
	}
	createdResults, summary := h.executeChatTaskCreationsWithAttachments(ctx, taskRequests, projectID, execID, agents)
	createdTasks := tasksFromCreationResults(createdResults)
	h.applyChannelOriginToCreatedTasks(ctx, createdTasks, firstChannelReply(channelReply))

	totalAttachmentsCopied, attachmentReadyByTask := h.copyAttachmentsToTasks(ctx, execID, createdTasks, chatAtts)
	activatedTaskIDs := h.activateDeferredTasks(ctx, createdResults, deferredRequestIndexes, attachmentReadyByTask)
	summary = summarizeActivatedTasks(summary, createdResults, activatedTaskIDs)
	if len(attachmentReadyByTask) != len(createdTasks) {
		applog.Infof("[handler] attachment lifecycle stage=activation-partial execution=%s ready=%d tasks=%d", execID, len(attachmentReadyByTask), len(createdTasks))
		summary += "\nAttachment conversion failed; affected tasks were left in Backlog without broken attachment records."
	}

	return strings.TrimSpace(h.appendCreationSummary("", summary, totalAttachmentsCopied, chatAtts)), totalAttachmentsCopied
}

// deferActiveTasksWithAttachments resolves each request's effective category and
// defers anything that would activate until attachment conversion succeeds.
// Returns the original request indexes that should be activated after copying.
func firstChannelReply(replies []service.ChannelReplyContext) service.ChannelReplyContext {
	if len(replies) == 0 {
		return service.ChannelReplyContext{}
	}
	return replies[0]
}

func (h *Handler) applyChannelOriginToCreatedTasks(ctx context.Context, tasks []models.Task, reply service.ChannelReplyContext) {
	if len(tasks) == 0 || reply.Source != models.TaskOriginEmail || strings.TrimSpace(reply.EmailFrom) == "" {
		return
	}
	for _, task := range tasks {
		if h.taskRepo != nil {
			if err := h.taskRepo.UpdateEmailOrigin(ctx, task.ID); err != nil {
				applog.Infof("[handler] applyChannelOriginToCreatedTasks task=%s email origin update failed: %v", task.ID, err)
			}
		}
		if h.emailTaskContextRepo != nil {
			if err := h.emailTaskContextRepo.Upsert(ctx, &models.EmailTaskContext{
				TaskID:          task.ID,
				EmailFrom:       reply.EmailFrom,
				EmailMessageID:  reply.EmailMessageID,
				EmailReferences: reply.EmailReferences,
				EmailSubject:    reply.EmailSubject,
				EmailSessionKey: reply.EmailSessionKey,
			}); err != nil {
				applog.Infof("[handler] applyChannelOriginToCreatedTasks task=%s email context update failed: %v", task.ID, err)
			}
		}
	}
}

func (h *Handler) deferActiveTasksWithAttachments(taskRequests []service.TaskCreationRequest, chatAtts []models.ChatAttachment, agents []models.LLMConfig) map[int]bool {
	if len(chatAtts) == 0 {
		return nil
	}

	deferredRequestIndexes := make(map[int]bool)
	for i := range taskRequests {
		if service.EffectiveTaskCreationCategory(taskRequests[i], agents) == models.CategoryActive {
			deferredRequestIndexes[i] = true
			taskRequests[i].Category = string(models.CategoryBacklog)
			applog.Infof("[handler] deferActiveTasksWithAttachments deferred auto-submit for request=%d task=%q (has attachments)", i, taskRequests[i].Title)
		}
	}
	return deferredRequestIndexes
}

// copyAttachmentsToTasks copies chat attachments to all created tasks.
// Returns the total count of attachments successfully copied and the IDs of tasks
// whose complete attachment batch is ready.
func (h *Handler) copyAttachmentsToTasks(ctx context.Context, execID string, createdTasks []models.Task, chatAtts []models.ChatAttachment) (int, map[string]bool) {
	readyByTask := make(map[string]bool, len(createdTasks))
	if len(chatAtts) == 0 {
		for _, task := range createdTasks {
			readyByTask[task.ID] = true
		}
		return 0, readyByTask
	}

	totalCopied := 0
	for _, task := range createdTasks {
		copiedCount, err := h.copyChatAttachmentsToTask(ctx, execID, task.ID)
		if err != nil {
			applog.Infof("[handler] attachment lifecycle stage=convert execution=%s task=%s error=%v", execID, task.ID, err)
		} else if copiedCount != len(chatAtts) {
			applog.Infof("[handler] attachment lifecycle stage=verify-count execution=%s task=%s expected=%d copied=%d", execID, task.ID, len(chatAtts), copiedCount)
		} else {
			totalCopied += copiedCount
			readyByTask[task.ID] = true
		}
	}
	return totalCopied, readyByTask
}

func tasksFromCreationResults(results []service.TaskCreationResult) []models.Task {
	tasks := make([]models.Task, 0, len(results))
	for _, result := range results {
		tasks = append(tasks, result.Task)
	}
	return tasks
}

// activateDeferredTasks activates only tasks whose exact originating request was deferred
// and whose complete attachment batch is ready. It returns the IDs of tasks whose
// activation succeeded.
func (h *Handler) activateDeferredTasks(ctx context.Context, createdResults []service.TaskCreationResult, deferredRequestIndexes map[int]bool, attachmentReadyByTask map[string]bool) map[string]bool {
	activatedTaskIDs := make(map[string]bool, len(deferredRequestIndexes))
	for _, result := range createdResults {
		if deferredRequestIndexes[result.RequestIndex] && attachmentReadyByTask[result.Task.ID] {
			task := result.Task
			applog.Infof("[handler] activateDeferredTasks activating request=%d task=%s %q", result.RequestIndex, task.ID, task.Title)
			if err := h.taskSvc.UpdateCategory(ctx, task.ID, models.CategoryActive); err != nil {
				applog.Infof("[handler] activateDeferredTasks error activating request=%d task=%s: %v", result.RequestIndex, task.ID, err)
				continue
			}
			activatedTaskIDs[task.ID] = true
		}
	}
	return activatedTaskIDs
}

func summarizeActivatedTasks(summary string, createdResults []service.TaskCreationResult, activatedTaskIDs map[string]bool) string {
	for _, result := range createdResults {
		if !activatedTaskIDs[result.Task.ID] {
			continue
		}
		backlogLine := fmt.Sprintf("- \"%s\" (%s) [TASK_ID:%s]", result.Task.Title, models.CategoryBacklog, result.Task.ID)
		activeLine := fmt.Sprintf("- \"%s\" (%s) [TASK_ID:%s]", result.Task.Title, models.CategoryActive, result.Task.ID)
		summary = strings.Replace(summary, backlogLine, activeLine, 1)
	}
	return summary
}

// appendCreationSummary appends task creation summary and attachment info to output.
func (h *Handler) appendCreationSummary(output, summary string, totalAttachmentsCopied int, chatAtts []models.ChatAttachment) string {
	if summary == "" {
		return output
	}

	output += summary
	if totalAttachmentsCopied > 0 {
		attachmentFileNames := make([]string, 0, len(chatAtts))
		for _, att := range chatAtts {
			attachmentFileNames = append(attachmentFileNames, att.FileName)
		}

		if len(attachmentFileNames) > 0 {
			output += fmt.Sprintf("\n\nAttachments copied to tasks: %s", strings.Join(attachmentFileNames, ", "))
		} else {
			output += fmt.Sprintf("\n(%d attachment(s) copied to created tasks)", totalAttachmentsCopied)
		}
	}
	return output
}

// executeChatTaskEditRequests applies typed runtime-tool task edits, including
// copying current Chat attachments when requested.
func (h *Handler) executeChatTaskEditRequests(ctx context.Context, execID, projectID string, editRequests []service.TaskEditRequest) string {
	if len(editRequests) == 0 {
		return ""
	}

	applog.Infof("[handler] executeChatTaskEditRequests exec=%s found %d task edit requests", execID, len(editRequests))
	output := ""

	// Authorize every target before attachment copying can mutate files or prompts.
	var scopedEdits []service.TaskEditRequest
	for _, req := range editRequests {
		task, err := h.taskRepo.GetByID(ctx, req.ID)
		if err != nil || task == nil || projectID == "" || task.ProjectID != projectID {
			output += fmt.Sprintf("\nFailed to edit task %s: target unavailable in current project.\n", req.ID)
			continue
		}
		scopedEdits = append(scopedEdits, req)
	}
	editRequests = scopedEdits

	// Handle "chat" attachment keyword: copy chat attachments to target tasks
	chatAttCopied, chatOnlyTaskIDs := h.processChatAttachmentsForEdits(ctx, execID, editRequests)

	// Filter out edit requests that only had "chat" attachments and no other changes
	var remainingEdits []service.TaskEditRequest
	for _, req := range editRequests {
		if chatOnlyTaskIDs[req.ID] && !hasOtherEditFields(req) {
			continue // Skip: only change was chat attachment copy, already handled
		}
		remainingEdits = append(remainingEdits, req)
	}

	editSummary := executeChatTaskEdits(ctx, remainingEdits, projectID, h.taskSvc, h.attachmentRepo, uploadsDir)
	if editSummary != "" {
		output += editSummary
	}

	// Append chat attachment copy info if any were copied
	if chatAttCopied > 0 {
		output += fmt.Sprintf("\n(%d chat attachment(s) copied to task)", chatAttCopied)
	}

	return output
}

// processChatAttachmentsForEdits handles the special "chat" attachment value in
// typed edit_task requests by copying the current execution's attachments.
// Returns the total number of chat attachments copied and a set of task IDs that had the "chat" keyword.
func (h *Handler) processChatAttachmentsForEdits(ctx context.Context, execID string, editRequests []service.TaskEditRequest) (int, map[string]bool) {
	totalCopied := 0
	chatOnlyTaskIDs := make(map[string]bool)

	for i := range editRequests {
		hasChatKeyword := false
		var filteredAttachments []string
		for _, att := range editRequests[i].Attachments {
			if att == "chat" {
				hasChatKeyword = true
			} else {
				filteredAttachments = append(filteredAttachments, att)
			}
		}

		if !hasChatKeyword {
			continue
		}

		// Replace attachments list with only non-"chat" entries
		editRequests[i].Attachments = filteredAttachments
		chatOnlyTaskIDs[editRequests[i].ID] = true

		taskID := editRequests[i].ID
		if taskID == "" {
			continue
		}

		copiedCount, err := h.copyChatAttachmentsToTask(ctx, execID, taskID)
		if err != nil {
			applog.Infof("[handler] processChatAttachmentsForEdits error copying chat attachments to task %s: %v", taskID, err)
		} else if copiedCount > 0 {
			totalCopied += copiedCount
			applog.Infof("[handler] processChatAttachmentsForEdits copied %d chat attachments to task %s", copiedCount, taskID)
		} else {
			applog.Infof("[handler] processChatAttachmentsForEdits no chat attachments to copy for exec=%s", execID)
		}
	}
	return totalCopied, chatOnlyTaskIDs
}

// hasOtherEditFields returns true if a TaskEditRequest has fields beyond just attachments.
func hasOtherEditFields(req service.TaskEditRequest) bool {
	return req.Title != "" || req.Prompt != "" || req.Category != "" ||
		req.PrioritySet || req.Priority != 0 || req.TagSet || req.Tag != "" || req.AgentID != "" ||
		req.AgentConfigID != "" || req.AgentDefinitionID != "" || req.Agent != "" ||
		req.ClearAgentDefinition || req.Chain != nil || len(req.Attachments) > 0 ||
		req.GitAutoAction != "" || req.GitAutoTrigger != "" || req.AutoMerge != nil || req.AutoMergeOnGoalAchieved != nil || req.MergeTargetBranch != nil
}

// executeChatTaskExecutionRequests executes tasks from typed runtime-tool requests.
func (h *Handler) executeChatTaskExecutionRequests(ctx context.Context, execID, projectID string, execRequests []service.TaskExecutionRequest) string {
	if len(execRequests) == 0 {
		return ""
	}

	applog.Infof("[handler] executeChatTaskExecutionRequests exec=%s found %d task execution requests", execID, len(execRequests))
	return executeChatTaskExecutions(ctx, execRequests, projectID, h.taskSvc)
}

// executeViewTaskThreadRequest resolves a typed runtime-tool task reference and
// returns its execution history. A task_id of "current" resolves to the
// persisted task backing this task-thread follow-up, matching the resolution
// used by the goal and send_to_task runtime tools.
func (h *Handler) executeViewTaskThreadRequest(ctx context.Context, params streamingResponseParams, req service.ViewThreadRequest) (string, error) {
	if strings.TrimSpace(req.TaskID) == "" && strings.TrimSpace(req.Title) == "" {
		return "", fmt.Errorf("view_task_thread requires task_id or title")
	}
	taskID, err := h.resolveTaskIDForTool(ctx, params, req.TaskID, req.Title)
	if err != nil {
		return "", err
	}
	task, err := h.resolveTaskReference(ctx, params.ProjectID, taskID, "")
	if err != nil {
		return "", err
	}
	return h.readTaskThread(ctx, task, req, h.mentionRenderer(ctx, task.ProjectID))
}

func (h *Handler) readTaskThread(ctx context.Context, task *models.Task, req service.ViewThreadRequest, render func(string) string) (string, error) {
	total, err := h.execRepo.CountByTask(ctx, task.ID)
	if err != nil {
		return "", fmt.Errorf("counting thread executions for task %q: %w", task.Title, err)
	}

	offset := req.Offset
	if offset < 0 {
		offset = 0
	}
	var executions []models.Execution
	if total > 0 && offset < total {
		if req.Limit > 0 {
			executions, err = h.execRepo.ListByTaskChronologicalPage(ctx, task.ID, offset, req.Limit)
		} else {
			executions, err = service.LoadBoundedTaskThreadExecutions(ctx, h.execRepo, task, total, offset, func(loaded []models.Execution) bool {
				return h.formatThreadTranscriptPage(task, loaded, total, offset, render).budgetExceeded
			})
		}
		if err != nil {
			return "", fmt.Errorf("retrieving thread for task %q: %w", task.Title, err)
		}
	}
	return strings.TrimSpace(h.formatThreadTranscriptPage(task, executions, total, offset, render).transcript), nil
}

type scheduleActionExecutor[Req any] struct {
	header        string
	logName       string
	warningLabel  string
	requests      []Req
	execute       func(*service.ScheduleActionService, context.Context, string, Req) (*service.ScheduleActionResult, error)
	formatError   func(Req, *service.ScheduleActionResult, error, *service.ScheduleActionError) string
	formatSuccess func(Req, *service.ScheduleActionResult) string
}

func executeChatScheduleActionRequests[Req any](ctx context.Context, h *Handler, projectID string, executor scheduleActionExecutor[Req]) string {
	if len(executor.requests) == 0 {
		return ""
	}
	actions := service.NewScheduleActionService(h.taskRepo, h.scheduleRepo, h.workerSvc)
	results := make([]string, 0, len(executor.requests))
	for _, req := range executor.requests {
		result, err := executor.execute(actions, ctx, projectID, req)
		if err != nil {
			var actionErr *service.ScheduleActionError
			errors.As(err, &actionErr)
			results = append(results, executor.formatError(req, result, err, actionErr))
			continue
		}
		for _, warning := range result.Warnings {
			applog.Infof("[handler] %s %s: %v", executor.logName, executor.warningLabel, warning)
		}
		results = append(results, executor.formatSuccess(req, result))
	}
	return executor.header + "\n" + strings.Join(results, "\n")
}

// executeChatScheduleRequests schedules tasks from typed runtime-tool requests.
func (h *Handler) executeChatScheduleRequests(ctx context.Context, projectID string, requests []service.ScheduleTaskRequest) string {
	return executeChatScheduleActionRequests(ctx, h, projectID, scheduleActionExecutor[service.ScheduleTaskRequest]{
		header:       "Schedule Results:",
		logName:      "executeChatScheduleRequests",
		warningLabel: "task transition warning",
		requests:     requests,
		execute: func(actions *service.ScheduleActionService, ctx context.Context, projectID string, req service.ScheduleTaskRequest) (*service.ScheduleActionResult, error) {
			return actions.Create(ctx, projectID, req)
		},
		formatError: func(req service.ScheduleTaskRequest, result *service.ScheduleActionResult, err error, actionErr *service.ScheduleActionError) string {
			switch {
			case actionErr != nil && actionErr.Kind == service.ScheduleActionReferenceError:
				applog.Infof("[handler] executeChatScheduleRequests error resolving task: %v", err)
				return fmt.Sprintf("- Could not find task: %v", err)
			case actionErr != nil && actionErr.Kind == service.ScheduleActionTimeError:
				if actionErr.Value == "" {
					return "- " + err.Error()
				}
				applog.Infof("[handler] executeChatScheduleRequests invalid time: %s", req.Time)
				return fmt.Sprintf("- Invalid time %q for task \"%s\" (expected HH:MM, 00:00-23:59)", req.Time, result.Task.Title)
			case actionErr != nil && actionErr.Kind == service.ScheduleActionRepeatError:
				return fmt.Sprintf("- Unknown repeat type %q for task \"%s\"", req.Repeat, result.Task.Title)
			case actionErr != nil && actionErr.Kind == service.ScheduleActionDaysError:
				return fmt.Sprintf("- Invalid weekly days for task \"%s\": %v", result.Task.Title, err)
			case actionErr != nil && actionErr.Kind == service.ScheduleActionIntervalError:
				return fmt.Sprintf("- Invalid interval %d for task \"%s\" (%v)", req.Interval, result.Task.Title, err)
			default:
				title := req.Title
				if result != nil && result.Task != nil {
					title = result.Task.Title
				}
				applog.Infof("[handler] executeChatScheduleRequests error creating schedule: %v", err)
				return fmt.Sprintf("- Error scheduling task \"%s\": %v", title, err)
			}
		},
		formatSuccess: func(req service.ScheduleTaskRequest, result *service.ScheduleActionResult) string {
			applog.Infof("[handler] executeChatScheduleRequests scheduled task=%s schedule=%s at %s repeat=%s", result.Task.ID, result.Schedule.ID, req.Time, result.Schedule.RepeatType)
			return "- " + result.CreationMessage(req.Days)
		},
	})
}

// executeChatDeleteScheduleRequests deletes schedules from typed runtime-tool requests.
func (h *Handler) executeChatDeleteScheduleRequests(ctx context.Context, projectID string, requests []service.DeleteScheduleRequest) string {
	return executeChatScheduleActionRequests(ctx, h, projectID, scheduleActionExecutor[service.DeleteScheduleRequest]{
		header:       "Schedule Delete Results:",
		logName:      "executeChatDeleteScheduleRequests",
		warningLabel: "transition warning",
		requests:     requests,
		execute: func(actions *service.ScheduleActionService, ctx context.Context, projectID string, req service.DeleteScheduleRequest) (*service.ScheduleActionResult, error) {
			return actions.Delete(ctx, projectID, req)
		},
		formatError: func(req service.DeleteScheduleRequest, result *service.ScheduleActionResult, err error, actionErr *service.ScheduleActionError) string {
			if actionErr != nil && actionErr.Kind == service.ScheduleActionReferenceError {
				applog.Infof("[handler] executeChatDeleteScheduleRequests error resolving schedule: %v", err)
				return fmt.Sprintf("- Could not find schedule: %v", err)
			}
			title := req.Title
			if result != nil && result.Task != nil {
				title = result.Task.Title
			}
			applog.Infof("[handler] executeChatDeleteScheduleRequests error deleting schedule: %v", err)
			return fmt.Sprintf("- Error deleting schedule for task \"%s\": %v", title, err)
		},
		formatSuccess: func(_ service.DeleteScheduleRequest, result *service.ScheduleActionResult) string {
			applog.Infof("[handler] executeChatDeleteScheduleRequests deleted schedule=%s task=%s", result.Schedule.ID, result.Task.ID)
			return fmt.Sprintf("- Deleted schedule for task \"%s\" [TASK_ID:%s]", result.Task.Title, result.Task.ID)
		},
	})
}

// executeChatModifyScheduleRequests modifies schedules from typed runtime-tool requests.
func (h *Handler) executeChatModifyScheduleRequests(ctx context.Context, projectID string, requests []service.ModifyScheduleRequest) string {
	return executeChatScheduleActionRequests(ctx, h, projectID, scheduleActionExecutor[service.ModifyScheduleRequest]{
		header:       "Schedule Modify Results:",
		logName:      "executeChatModifyScheduleRequests",
		warningLabel: "transition warning",
		requests:     requests,
		execute: func(actions *service.ScheduleActionService, ctx context.Context, projectID string, req service.ModifyScheduleRequest) (*service.ScheduleActionResult, error) {
			return actions.Modify(ctx, projectID, req)
		},
		formatError: func(req service.ModifyScheduleRequest, result *service.ScheduleActionResult, err error, actionErr *service.ScheduleActionError) string {
			title := req.Title
			if result != nil && result.Task != nil {
				title = result.Task.Title
			}
			switch {
			case actionErr != nil && actionErr.Kind == service.ScheduleActionReferenceError:
				applog.Infof("[handler] executeChatModifyScheduleRequests error resolving schedule: %v", err)
				return fmt.Sprintf("- Could not find schedule: %v", err)
			case actionErr != nil && actionErr.Kind == service.ScheduleActionTimeError:
				if actionErr.Value == "" {
					return fmt.Sprintf("- %s", err)
				}
				applog.Infof("[handler] executeChatModifyScheduleRequests invalid time: %s", req.Time)
				return fmt.Sprintf("- Invalid time %q for schedule on task \"%s\" (expected HH:MM, 00:00-23:59)", req.Time, title)
			case actionErr != nil && actionErr.Kind == service.ScheduleActionRepeatError:
				applog.Infof("[handler] executeChatModifyScheduleRequests unknown repeat type %q", req.Repeat)
				return fmt.Sprintf("- Unknown repeat type %q for schedule on task \"%s\"", req.Repeat, title)
			case actionErr != nil && actionErr.Kind == service.ScheduleActionDaysError:
				return fmt.Sprintf("- Invalid weekly days for schedule on task \"%s\": %v", title, err)
			case actionErr != nil && actionErr.Kind == service.ScheduleActionIntervalError:
				return fmt.Sprintf("- Invalid interval %d for schedule on task \"%s\" (%v)", *req.Interval, title, err)
			default:
				applog.Infof("[handler] executeChatModifyScheduleRequests error updating schedule: %v", err)
				return fmt.Sprintf("- Error updating schedule for task \"%s\": %v", title, err)
			}
		},
		formatSuccess: func(_ service.ModifyScheduleRequest, result *service.ScheduleActionResult) string {
			if len(result.Changes) == 0 {
				return fmt.Sprintf("- No changes specified for schedule on task \"%s\"", result.Task.Title)
			}
			applog.Infof("[handler] executeChatModifyScheduleRequests updated schedule=%s task=%s changes=%s", result.Schedule.ID, result.Task.ID, strings.Join(result.Changes, ", "))
			return fmt.Sprintf("- Updated schedule for task \"%s\" [TASK_ID:%s]: %s", result.Task.Title, result.Task.ID, strings.Join(result.Changes, ", "))
		},
	})
}

// resolveTaskReference finds a task by ID or title within the current project.
func (h *Handler) resolveTaskReference(ctx context.Context, projectID, taskID, title string) (*models.Task, error) {
	return service.ResolveTaskReference(ctx, h.taskRepo, projectID, taskID, title, service.TaskReferenceResolutionOptions{})
}

// maxThreadTranscriptBytes is the total size budget for a thread transcript (80KB).
// If the full transcript exceeds this, only the most recent executions that fit are included.
const maxThreadTranscriptBytes = 80 * 1024

// maxPerMessageBytes is a safety limit for a single message within the transcript (50KB).
const maxPerMessageBytes = 50 * 1024

type threadTranscriptFormatResult struct {
	transcript     string
	budgetExceeded bool
}

func (h *Handler) formatThreadTranscriptPage(task *models.Task, executions []models.Execution, total, offset int, render func(string) string) threadTranscriptFormatResult {
	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("\n\n---\n**Thread history for task: \"%s\"** [TASK_ID:%s]\n", task.Title, task.ID))
	sb.WriteString(fmt.Sprintf("Status: %s | Category: %s | Priority: %d\n", task.Status, task.Category, task.Priority))
	sb.WriteString(fmt.Sprintf("Total executions: %d\n\n", total))

	if total == 0 {
		sb.WriteString("No execution history found for this task.\n")
		return threadTranscriptFormatResult{transcript: sb.String()}
	}
	if offset > 0 && offset >= total {
		sb.WriteString(fmt.Sprintf("Offset %d exceeds total executions (%d). Use a lower offset.\n", offset, total))
		return threadTranscriptFormatResult{transcript: sb.String()}
	}

	// Format each execution, tracking total size
	budgetExceeded := false
	included := 0
	for i, exec := range executions {
		execIdx := offset + i
		timestamp := exec.StartedAt.Local().Format("2006-01-02 15:04:05")

		var entry strings.Builder

		// User message
		prompt := exec.PromptSent
		if !exec.IsFollowup && execIdx == 0 {
			prompt = task.Prompt
		}
		if prompt != "" {
			if render != nil {
				prompt = render(prompt)
			}
			prompt = util.TruncateWithSuffix(prompt, maxPerMessageBytes, "\n... (message truncated at 50KB)")
			entry.WriteString(fmt.Sprintf("**[%s] User:**\n%s\n\n", timestamp, prompt))
		}

		// Assistant response (strip thinking blocks so thread context stays clean)
		if exec.Output != "" {
			cleaned := llmoutput.CleanChatOutput(exec.Output)
			cleaned = util.TruncateWithSuffix(cleaned, maxPerMessageBytes, "\n... (message truncated at 50KB)")
			entry.WriteString(fmt.Sprintf("**[%s] Assistant** (status: %s):\n%s\n\n", timestamp, exec.Status, cleaned))
		}

		// Error message
		if exec.ErrorMessage != "" {
			entry.WriteString(fmt.Sprintf("**Error:** %s\n\n", exec.ErrorMessage))
		}

		// Check total budget before appending
		if sb.Len()+entry.Len() > maxThreadTranscriptBytes {
			budgetExceeded = true
			break
		}

		sb.WriteString(entry.String())
		included++
	}

	remaining := total - offset - included
	if budgetExceeded && remaining > 0 {
		sb.WriteString(fmt.Sprintf("\n---\n⚠️ Transcript size limit reached. Showing executions %d–%d of %d. Use `offset: %d` to fetch the next page.\n",
			offset+1, offset+included, total, offset+included))
	} else if offset > 0 {
		sb.WriteString(fmt.Sprintf("\n---\nShowing executions %d–%d of %d.\n", offset+1, offset+included, total))
	}

	return threadTranscriptFormatResult{transcript: sb.String(), budgetExceeded: budgetExceeded}
}

// executeListModels returns available model configurations.
func (h *Handler) executeListModels(ctx context.Context) string {
	configs, err := h.llmConfigRepo.ListRuntimeSummaries(ctx)
	if err != nil {
		return "Model Settings:\n- Error retrieving model configurations: " + err.Error()
	}

	var sb strings.Builder
	sb.WriteString("\n\n---\nConfigured Models:\n")
	if len(configs) == 0 {
		sb.WriteString("No models configured.\n")
	} else {
		for _, c := range configs {
			defaultStr := ""
			if c.IsDefault {
				defaultStr = " (default)"
			}
			authStr := string(c.AuthMethod)
			if authStr == "" {
				authStr = string(models.AuthMethodAPIKey)
			}
			workerInfo := ""
			if c.MaxWorkers > 0 {
				workerInfo = fmt.Sprintf(" | max_workers: %d", c.MaxWorkers)
			}
			sb.WriteString(fmt.Sprintf("- **%s**%s — provider: %s, model: %s, auth: %s%s\n",
				c.Name, defaultStr, c.Provider, c.Model, authStr, workerInfo))
		}
	}

	return sb.String()
}

// executeListAgents returns available agent definitions.
func (h *Handler) executeListAgents(ctx context.Context) string {
	if h.agentRepo == nil {
		return "Configured Agents:\nAgent definitions not available.\n"
	}

	agents, err := h.agentRepo.ListRuntimeSummaries(ctx)
	if err != nil {
		return "Configured Agents:\n- Error: " + err.Error()
	}

	var sb strings.Builder
	sb.WriteString("\n\n---\nConfigured Agents:\n")
	if len(agents) == 0 {
		sb.WriteString("No agents configured.\n")
	} else {
		for _, a := range agents {
			modelStr := ""
			if a.Model != "inherit" {
				modelStr = fmt.Sprintf(", model: %s", a.Model)
			}
			sb.WriteString(fmt.Sprintf("- **%s** — %s%s, %d skills, %d MCP servers\n",
				a.Name, a.Description, modelStr, a.SkillCount, a.MCPServerCount))
		}
	}
	return sb.String()
}

// executeViewSettings returns current application settings.
func (h *Handler) executeViewSettings(ctx context.Context) string {
	var sb strings.Builder
	sb.WriteString("\n\n---\nApp Settings:\n")

	// Model count
	configs, err := h.llmConfigRepo.ListRuntimeSummaries(ctx)
	if err != nil {
		applog.Infof("[handler] executeViewSettings error listing models: %v", err)
	} else {
		sb.WriteString(fmt.Sprintf("- **Configured models:** %d\n", len(configs)))
		for _, c := range configs {
			defaultStr := ""
			if c.IsDefault {
				defaultStr = " (default)"
			}
			sb.WriteString(fmt.Sprintf("  - %s%s — %s/%s\n", c.Name, defaultStr, c.Provider, c.Model))
		}
	}

	if h.requireServerAdmin(ctx) == nil {
		if h.workerRepo != nil {
			globalMax, err := h.workerRepo.GetMaxWorkers(ctx)
			if err != nil {
				applog.Infof("[handler] executeViewSettings error reading global workers: %v", err)
				sb.WriteString("- **Global max workers:** error reading\n")
			} else if globalMax == 0 {
				sb.WriteString("- **Global max workers:** unlimited\n")
			} else {
				sb.WriteString(fmt.Sprintf("- **Global max workers:** %d\n", globalMax))
			}
		} else {
			sb.WriteString("- **Global max workers:** not configured\n")
		}
	}

	// Per-project worker limits
	projects, err := h.projectRepo.List(ctx)
	if err != nil {
		applog.Infof("[handler] executeViewSettings error listing projects: %v", err)
	} else {
		hasProjectLimits := false
		for _, p := range projects {
			if p.MaxWorkers == nil || *p.MaxWorkers <= 0 {
				continue
			}
			if !hasProjectLimits {
				sb.WriteString("- **Per-project worker limits:**\n")
				hasProjectLimits = true
			}
			sb.WriteString(fmt.Sprintf("  - %s: %d\n", p.Name, *p.MaxWorkers))
		}
		if !hasProjectLimits {
			sb.WriteString("- **Per-project worker limits:** none configured\n")
		}
	}

	// Per-model worker pools
	if configs != nil {
		hasModelPools := false
		for _, c := range configs {
			if c.MaxWorkers > 0 {
				if !hasModelPools {
					sb.WriteString("- **Per-model worker pools:**\n")
					hasModelPools = true
				}
				if c.WorkerTimeout > 0 {
					sb.WriteString(fmt.Sprintf("  - %s: max_workers=%d, timeout=%ds\n", c.Name, c.MaxWorkers, c.WorkerTimeout))
				} else {
					sb.WriteString(fmt.Sprintf("  - %s: max_workers=%d\n", c.Name, c.MaxWorkers))
				}
			}
		}
		if !hasModelPools {
			sb.WriteString("- **Per-model worker pools:** none configured\n")
		}
	}

	return sb.String()
}

// executeProjectInfo returns current project details and task counts.
func (h *Handler) executeProjectInfo(ctx context.Context, projectID string) string {
	var sb strings.Builder
	sb.WriteString("\n\n---\nProject Info:\n")

	// Get project details
	project, err := h.projectRepo.GetByID(ctx, projectID)
	if err != nil || project == nil {
		applog.Infof("[handler] executeProjectInfo error getting project: %v", err)
		sb.WriteString("- Error retrieving project details\n")
		return sb.String()
	}

	sb.WriteString(fmt.Sprintf("- **Name:** %s\n", project.Name))
	if project.Description != "" {
		sb.WriteString(fmt.Sprintf("- **Description:** %s\n", project.Description))
	}
	if project.RepoPath != "" {
		sb.WriteString(fmt.Sprintf("- **Repository:** %s\n", project.RepoPath))
	}

	// Task counts by category
	categoryCounts, err := h.taskRepo.CountByProjectAndCategory(ctx, projectID)
	if err != nil {
		applog.Infof("[handler] executeProjectInfo error counting tasks: %v", err)
	} else {
		total := 0
		for _, count := range categoryCounts {
			total += count
		}
		sb.WriteString(fmt.Sprintf("- **Total tasks:** %d\n", total))
		sb.WriteString("- **Tasks by category:**\n")
		for category, count := range categoryCounts {
			sb.WriteString(fmt.Sprintf("  - %s: %d\n", category, count))
		}
	}

	return sb.String()
}

// executeListProjects returns all available projects.
func (h *Handler) executeListProjects(ctx context.Context, projectID string) string {
	projects, err := h.projectRepo.List(ctx)
	if err != nil {
		return "Available Projects:\n- Error retrieving projects: " + err.Error()
	}

	var sb strings.Builder
	sb.WriteString("\n\n---\nAvailable Projects:\n")
	if len(projects) == 0 {
		sb.WriteString("No projects found.\n")
	} else {
		for _, p := range projects {
			marker := ""
			if p.ID == projectID {
				marker = " ← _current_"
			}
			desc := ""
			if p.Description != "" {
				desc = fmt.Sprintf(" — %s", p.Description)
			}
			sb.WriteString(fmt.Sprintf("- **%s** (project_id: %s)%s%s\n", p.Name, p.ID, desc, marker))
		}
	}

	return sb.String()
}

// executeAlertMutationRequests applies one alert mutation to each requested ID and formats the results.
func (h *Handler) executeAlertMutationRequests(
	ctx context.Context,
	projectID string,
	alertIDs []string,
	mutate func(context.Context, string, string) error,
	operationName string,
	unavailableMessage string,
	resultHeading string,
	successMessage func(string) string,
	errorMessage func(string, error) string,
) string {
	if len(alertIDs) == 0 {
		return ""
	}
	if h.alertSvc == nil {
		return unavailableMessage
	}

	var results []string
	for _, alertID := range alertIDs {
		if err := mutate(ctx, projectID, alertID); err != nil {
			applog.Infof("[handler] %s error: %v", operationName, err)
			results = append(results, errorMessage(alertID, err))
			continue
		}
		results = append(results, successMessage(alertID))
	}

	if len(results) == 0 {
		return ""
	}
	return resultHeading + ":\n" + strings.Join(results, "\n")
}

// executeDeleteAlertRequests deletes alerts from typed runtime-tool requests.
func (h *Handler) executeDeleteAlertRequests(ctx context.Context, projectID string, requests []service.DeleteAlertRequest) string {
	alertIDs := make([]string, len(requests))
	for i, req := range requests {
		alertIDs[i] = req.AlertID
	}
	return h.executeAlertMutationRequests(
		ctx,
		projectID,
		alertIDs,
		func(ctx context.Context, projectID, alertID string) error {
			return h.alertSvc.Delete(ctx, projectID, alertID)
		},
		"executeDeleteAlertRequests",
		"Alert Delete Results:\n- Alert service not available",
		"Alert Delete Results",
		func(alertID string) string {
			return fmt.Sprintf("- Deleted alert `%s`", alertID)
		},
		func(alertID string, err error) string {
			return fmt.Sprintf("- Error deleting alert %q: %v", alertID, err)
		},
	)
}

// executeToggleAlertRequests marks alerts read from typed runtime-tool requests.
func (h *Handler) executeToggleAlertRequests(ctx context.Context, projectID string, requests []service.ToggleAlertRequest) string {
	alertIDs := make([]string, len(requests))
	for i, req := range requests {
		alertIDs[i] = req.AlertID
	}
	return h.executeAlertMutationRequests(
		ctx,
		projectID,
		alertIDs,
		func(ctx context.Context, projectID, alertID string) error {
			return h.alertSvc.MarkRead(ctx, projectID, alertID)
		},
		"executeToggleAlertRequests",
		"Alert Toggle Results:\n- Alert service not available",
		"Alert Toggle Results",
		func(alertID string) string {
			return fmt.Sprintf("- Marked alert `%s` as read", alertID)
		},
		func(alertID string, err error) string {
			return fmt.Sprintf("- Error marking alert %q as read: %v", alertID, err)
		},
	)
}

// buildThreadSystemContext builds the system context string for task thread follow-ups.
// When there is prior conversation history (hasHistory=true), the original task prompt
// is already present as the first user message in the history, so we do NOT re-inject it.
// Re-injecting it causes the model to restart work from scratch instead of continuing.
func buildThreadSystemContext(taskTitle string, hasHistory bool, attachmentContext string) string {
	var systemContext string
	if hasHistory {
		systemContext = fmt.Sprintf("You are continuing work on a task titled %q. The conversation history shows the original task prompt and all prior work done on this task. The user's new message is a follow-up instruction — continue from where you left off, do NOT restart the original task from scratch.", taskTitle)
	} else {
		systemContext = "You are starting work on a task. The task prompt is provided as the user's message below."
	}
	if attachmentContext != "" {
		systemContext += "\n\n" + attachmentContext
	}
	return systemContext
}

// combineContexts merges task context and attachment context into a single context
// string for LLM prompts.
//
// The function handles empty inputs gracefully:
//   - If both are empty, returns empty string
//   - If only one is present, returns that one
//   - If both are present, joins them with a single newline
//
// This standardized context combining ensures consistent formatting across chat
// and task follow-up scenarios.
func buildStartupSyncConflictContext(conflict *service.StartupSyncConflictError) string {
	return service.StartupSyncConflictContext(conflict)
}

func combineContexts(taskContext, attachmentContext string) string {
	fullContext := taskContext
	if attachmentContext != "" {
		if fullContext != "" {
			fullContext += "\n"
		}
		fullContext += attachmentContext
	}
	return fullContext
}

// extractTaskIDsFromOutput reads [TASK_ID:xxx] result metadata emitted by
// successful runtime task-creation actions. It identifies which tasks were created
// during a chat execution without querying the database.
//
// The format is: [TASK_ID:abc123]
// Returns task IDs in the order they appear in the output.
// Uses a pre-compiled regex pattern for performance.
func extractTaskIDsFromOutput(output string) []string {
	matches := taskIDRegex.FindAllStringSubmatch(output, -1)

	var taskIDs []string
	for _, match := range matches {
		if len(match) > 1 {
			taskIDs = append(taskIDs, match[1])
		}
	}
	return taskIDs
}

// hasPendingImages checks if there are any image files in the pending uploads directory
// for a given attachment session ID. Returns true if at least one image file exists.
func hasPendingImages(sessionID string) bool {
	if sessionID == "" {
		return false
	}

	pendingDir := filepath.Join(uploadsDir, "chat", "pending", sessionID)
	entries, err := os.ReadDir(pendingDir)
	if err != nil {
		return false // Directory doesn't exist or can't be read
	}

	for _, entry := range entries {
		if !entry.IsDir() && isImageFile(entry.Name()) {
			return true
		}
	}
	return false
}

func (h *Handler) taskHasStartingFirstTurn(ctx context.Context, task *models.Task) (bool, error) {
	if task == nil || task.ID == "" || h.execRepo == nil {
		return false, nil
	}
	if task.Category != models.CategoryActive || (task.Status != models.StatusPending && task.Status != models.StatusQueued && task.Status != models.StatusRunning) {
		return false, nil
	}
	count, err := h.execRepo.CountByTask(ctx, task.ID)
	if err != nil {
		return false, err
	}
	return count == 0, nil
}

func (h *Handler) bindQueuedTaskInputToActiveExecutionIfAvailable(ctx context.Context, input *models.ThreadInput) error {
	if input == nil || input.RunExecutionID != "" || h.execRepo == nil || h.threadInputRepo == nil {
		return nil
	}
	active, err := h.execRepo.FindActiveTaskThreadExecution(ctx, input.TaskID, "")
	if err != nil || active == nil {
		return err
	}
	if err := h.threadInputRepo.BindPreExecutionQueuedTaskInputs(ctx, input.TaskID, active.ID); err != nil {
		return err
	}
	input.RunExecutionID = active.ID
	return nil
}

// The previous turn may have checked an empty queue before this insert committed.
// Recheck after persistence, even when the input still carries that turn's ID.
func (h *Handler) shouldPromoteQueuedInput(ctx context.Context, task *models.Task, input *models.ThreadInput) (bool, error) {
	if task == nil || input == nil {
		return false, nil
	}
	if input.RunExecutionID != "" {
		active, err := h.execRepo.HasActiveTaskThreadExecution(ctx, task.ID, "")
		return !active, err
	}
	starting, err := h.taskHasStartingFirstTurn(ctx, task)
	if err != nil || starting {
		return false, err
	}
	return true, nil
}

type taskFollowupAdmissionOp string

const (
	taskFollowupAdmissionOpActiveCheck       taskFollowupAdmissionOp = "active_check"
	taskFollowupAdmissionOpFirstTurnCheck    taskFollowupAdmissionOp = "first_turn_check"
	taskFollowupAdmissionOpQueueUnavailable  taskFollowupAdmissionOp = "queue_unavailable"
	taskFollowupAdmissionOpQueueCreate       taskFollowupAdmissionOp = "queue_create"
	taskFollowupAdmissionOpBind              taskFollowupAdmissionOp = "bind"
	taskFollowupAdmissionOpPromotionCheck    taskFollowupAdmissionOp = "promotion_check"
	taskFollowupAdmissionOpDirectAdmission   taskFollowupAdmissionOp = "direct_admission"
	taskFollowupAdmissionOpSwarmChildRouting taskFollowupAdmissionOp = "swarm_child_routing"
)

type taskFollowupAdmissionError struct {
	Op  taskFollowupAdmissionOp
	Err error
}

func (e *taskFollowupAdmissionError) Error() string {
	if e == nil || e.Err == nil {
		return "task follow-up admission failed"
	}
	return e.Err.Error()
}

func (e *taskFollowupAdmissionError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

type taskFollowupAdmissionRequest struct {
	ScheduleTimezone    string
	Task                *models.Task
	Agent               *models.LLMConfig
	Message             string
	Source              string
	AttachmentSessionID string
	LogPrefix           string
	FatalQueueCareError bool
}

type taskFollowupAdmissionResult struct {
	Execution *models.Execution
	Queued    *models.ThreadInput
	Task      *models.Task
}

func (h *Handler) admitTaskFollowup(ctx context.Context, req taskFollowupAdmissionRequest) (*taskFollowupAdmissionResult, error) {
	if req.Task == nil {
		return nil, fmt.Errorf("task is required")
	}
	if req.Agent == nil {
		return nil, fmt.Errorf("agent is required")
	}
	if req.Source == "" {
		req.Source = models.TaskOriginWeb
	}
	logPrefix := req.LogPrefix
	if logPrefix == "" {
		logPrefix = "admitTaskFollowup"
	}
	task := req.Task
	activeExec, err := h.execRepo.FindActiveTaskThreadExecution(ctx, task.ID, "")
	if err != nil {
		return nil, &taskFollowupAdmissionError{Op: taskFollowupAdmissionOpActiveCheck, Err: err}
	}
	queueBehindFirstTurn, err := h.taskHasStartingFirstTurn(ctx, task)
	if err != nil {
		return nil, &taskFollowupAdmissionError{Op: taskFollowupAdmissionOpFirstTurnCheck, Err: err}
	}
	if activeExec == nil && !queueBehindFirstTurn {
		activeExec, err = h.execRepo.FindActiveTaskThreadExecution(ctx, task.ID, "")
		if err != nil {
			return nil, &taskFollowupAdmissionError{Op: taskFollowupAdmissionOpActiveCheck, Err: err}
		}
	}
	if activeExec != nil || queueBehindFirstTurn {
		if h.threadInputRepo == nil {
			return nil, &taskFollowupAdmissionError{Op: taskFollowupAdmissionOpQueueUnavailable, Err: fmt.Errorf("thread input queue is unavailable")}
		}
		runExecutionID := ""
		if activeExec != nil {
			runExecutionID = activeExec.ID
		}
		queued := h.buildTaskFollowupQueuedInput(task, req.Agent.ID, req.Message, req.Source, req.AttachmentSessionID, runExecutionID)
		queued.ScheduleTimezone = req.ScheduleTimezone
		if err := h.threadInputRepo.CreateQueued(ctx, queued); err != nil {
			return nil, &taskFollowupAdmissionError{Op: taskFollowupAdmissionOpQueueCreate, Err: err}
		}
		if err := h.bindQueuedTaskInputToActiveExecutionIfAvailable(ctx, queued); err != nil {
			if req.FatalQueueCareError {
				return nil, &taskFollowupAdmissionError{Op: taskFollowupAdmissionOpBind, Err: err}
			}
			applog.Infof("[handler] %s task=%s input=%s active execution bind skipped: %v", logPrefix, task.ID, queued.ID, err)
		}
		h.publishTaskInputQueued(*queued)
		if shouldPromote, promoteErr := h.shouldPromoteQueuedInput(ctx, task, queued); promoteErr != nil {
			if req.FatalQueueCareError {
				return nil, &taskFollowupAdmissionError{Op: taskFollowupAdmissionOpPromotionCheck, Err: promoteErr}
			}
			applog.Infof("[handler] %s task=%s input=%s promotion recheck skipped: %v", logPrefix, task.ID, queued.ID, promoteErr)
		} else if shouldPromote {
			go h.PromoteQueuedTaskThreadInput(task.ID)
		}
		return &taskFollowupAdmissionResult{Queued: queued, Task: task}, nil
	}

	exec := &models.Execution{
		TaskID:        task.ID,
		AgentConfigID: req.Agent.ID,
		Status:        models.ExecQueued,
		PromptSent:    req.Message,
		IsFollowup:    true,
	}
	queued := h.buildTaskFollowupQueuedInput(task, req.Agent.ID, req.Message, req.Source, req.AttachmentSessionID, "")
	queued.ScheduleTimezone = req.ScheduleTimezone
	started, err := h.execRepo.CreateDirectTaskFollowupOrQueue(h.workerSvc.TaskAdmissionContext(ctx), exec, queued)
	if err != nil {
		return nil, &taskFollowupAdmissionError{Op: taskFollowupAdmissionOpDirectAdmission, Err: err}
	}
	if !started {
		if err := h.bindQueuedTaskInputToActiveExecutionIfAvailable(ctx, queued); err != nil {
			if req.FatalQueueCareError {
				return nil, &taskFollowupAdmissionError{Op: taskFollowupAdmissionOpBind, Err: err}
			}
			applog.Infof("[handler] %s task=%s input=%s active execution bind skipped: %v", logPrefix, task.ID, queued.ID, err)
		}
		h.publishTaskInputQueued(*queued)
		go h.PromoteQueuedTaskThreadInput(task.ID)
		return &taskFollowupAdmissionResult{Queued: queued, Task: task}, nil
	}
	if err := h.applySwarmChildFollowupStart(ctx, task, req.Message); err != nil {
		h.completeWithFailure(ctx, exec.ID, task.ID, err.Error(), 0)
		return nil, &taskFollowupAdmissionError{Op: taskFollowupAdmissionOpSwarmChildRouting, Err: err}
	}
	if h.taskRepo != nil {
		if updatedTask, getErr := h.taskRepo.GetByID(ctx, task.ID); getErr == nil && updatedTask != nil {
			task = updatedTask
		}
	}
	return &taskFollowupAdmissionResult{Execution: exec, Task: task}, nil
}

func (h *Handler) buildTaskFollowupQueuedInput(task *models.Task, agentID, message, source, attachmentSessionID, runExecutionID string) *models.ThreadInput {
	return &models.ThreadInput{
		BindActiveTurn:      true,
		Scope:               models.ThreadInputScopeTask,
		ProjectID:           task.ProjectID,
		TaskID:              task.ID,
		RunExecutionID:      runExecutionID,
		AgentConfigID:       agentID,
		InputMode:           models.ThreadInputModeQueued,
		InputStatus:         models.ThreadInputPending,
		Content:             message,
		Source:              source,
		AttachmentSessionID: attachmentSessionID,
	}
}

func setTaskInputEmailContext(input *models.ThreadInput, origin string, reply service.ChannelReplyContext) {
	if origin == models.TaskOriginEmail && strings.TrimSpace(reply.EmailFrom) != "" {
		input.EmailFrom = reply.EmailFrom
		input.EmailMessageID = reply.EmailMessageID
		input.EmailReferences = reply.EmailReferences
		input.EmailSubject = reply.EmailSubject
		input.EmailSessionKey = reply.EmailSessionKey
	}
}

func (h *Handler) enqueueTaskThreadInput(ctx context.Context, taskID, message, origin, originAgent string, channelReply ...service.ChannelReplyContext) (*models.ThreadInput, error) {
	return h.enqueueTaskThreadInputConfigured(ctx, taskID, message, origin, originAgent, nil, channelReply...)
}

func (h *Handler) enqueueTaskThreadInputConfigured(ctx context.Context, taskID, message, origin, originAgent string, configure func(*models.ThreadInput), channelReply ...service.ChannelReplyContext) (*models.ThreadInput, error) {
	return h.enqueueTaskMessage(ctx, taskID, message, origin, originAgent, configure, false, channelReply...)
}

// Receipt only. Never persist this status on a thread input.
const taskInputStartupUnknown models.ThreadInputStatus = "unknown"

func (h *Handler) enqueueTaskMessage(ctx context.Context, taskID, message, origin, originAgent string, configure func(*models.ThreadInput), reportStart bool, channelReply ...service.ChannelReplyContext) (*models.ThreadInput, error) {
	if h.threadInputRepo == nil {
		return nil, fmt.Errorf("thread input queue is unavailable")
	}
	message = strings.TrimSpace(message)
	if message == "" {
		return nil, fmt.Errorf("message is required")
	}
	task, err := h.taskRepo.GetByID(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if task == nil {
		return nil, fmt.Errorf("task not found: %s", taskID)
	}
	if isGoalContinuation(origin, originAgent) {
		ctx, err = h.resolveGoalContinuation(ctx, taskID, "")
		if err != nil {
			return nil, err
		}
	}

	agentID := ""
	if task.AgentID != nil {
		agentID = *task.AgentID
	} else if h.llmConfigRepo != nil {
		if agent, err := h.selectDefaultAgent(ctx, false); err == nil && agent != nil {
			agentID = agent.ID
		}
	}
	if strings.TrimSpace(origin) == "" {
		origin = models.TaskOriginWeb
	}
	activeExecutionID := ""
	if h.execRepo != nil {
		if active, activeErr := h.execRepo.FindActiveTaskThreadExecution(ctx, task.ID, ""); activeErr != nil {
			return nil, activeErr
		} else if active != nil {
			activeExecutionID = active.ID
		}
	}
	queueBehindFirstTurn, err := h.taskHasStartingFirstTurn(ctx, task)
	if err != nil {
		return nil, err
	}
	goalID, _ := ctx.Value(continuationGoalKey{}).(string)
	reply := firstChannelReply(channelReply)
	queued := &models.ThreadInput{
		ConnectionID:   reply.ConnectionID,
		BindActiveTurn: true,
		Scope:          models.ThreadInputScopeTask,
		ProjectID:      task.ProjectID,
		TaskID:         task.ID,
		RunExecutionID: activeExecutionID,
		AgentConfigID:  agentID,
		InputMode:      models.ThreadInputModeQueued,
		InputStatus:    models.ThreadInputPending,
		Content:        message,
		Source:         origin,
		OriginAgent:    originAgent,
		GoalID:         goalID,
	}
	if configure != nil {
		configure(queued)
	}
	setTaskInputEmailContext(queued, origin, reply)
	automationContext, hasAutomationContext := service.AutomationContextFromContext(ctx)
	if !hasAutomationContext && origin == models.TaskOriginSystemAgent && originAgent == models.AgentSystemKindGoal && h.automationGraphSvc != nil {
		derivedContext, contextErr := h.automationGraphSvc.ContextForTask(ctx, task.ProjectID, task.ID)
		if contextErr != nil {
			return nil, fmt.Errorf("loading Automation context for goal continuation: %w", contextErr)
		}
		if len(derivedContext.Bindings) > 0 {
			automationContext = derivedContext
			hasAutomationContext = true
		}
	}
	if hasAutomationContext && automationContext.ProjectID == task.ProjectID && len(automationContext.Bindings) > 0 {
		if err := h.threadInputRepo.CreateQueuedWithAutomationContext(ctx, queued, automationContext, "causal"); err != nil {
			return nil, err
		}
	} else if err := h.threadInputRepo.CreateQueued(ctx, queued); err != nil {
		return nil, err
	}
	if err := h.bindQueuedTaskInputToActiveExecutionIfAvailable(ctx, queued); err != nil {
		applog.Infof("[handler] enqueueTaskThreadInput task=%s input=%s active execution bind skipped: %v", task.ID, queued.ID, err)
	}
	if h.broadcaster != nil {
		h.broadcaster.Publish(events.TaskEvent{
			ActorUserID:    queued.ActorUserID(),
			Type:           events.TaskThreadInputQueued,
			AuthorName:     h.taskInputAuthor(queued.AuthorName),
			ProjectID:      task.ProjectID,
			TaskID:         task.ID,
			TaskName:       task.Title,
			ExecID:         queued.RunExecutionID,
			PendingInputID: queued.ID,
			InputAuthorID:  queued.AuthorUserID,
			Message:        message,
		})
		if originAgent == "goal" {
			h.broadcaster.Publish(events.TaskEvent{
				Type:           events.TaskGoalFollowupQueued,
				ProjectID:      task.ProjectID,
				TaskID:         task.ID,
				TaskName:       task.Title,
				PendingInputID: queued.ID,
				Message:        message,
			})
		}
	}
	if shouldPromote, promoteErr := h.shouldPromoteQueuedInput(ctx, task, queued); promoteErr != nil {
		applog.Infof("[handler] enqueueTaskThreadInput task=%s input=%s promotion recheck skipped: %v", task.ID, queued.ID, promoteErr)
	} else if shouldPromote || (!queueBehindFirstTurn && queued.RunExecutionID == "") {
		if reportStart {
			// Wait only for admission, never for the model. Another input may be first in line.
			h.PromoteQueuedTaskThreadInput(task.ID)
			if saved, err := h.threadInputRepo.GetByID(ctx, queued.ID); err == nil && saved != nil {
				if saved.InputStatus == models.ThreadInputCancelled {
					return nil, fmt.Errorf("follow-up cancelled before startup")
				}
				return saved, nil
			}
			// Promotion may have already started the follow-up. Only acceptance is certain.
			return &models.ThreadInput{ID: queued.ID, InputMode: queued.InputMode, InputStatus: taskInputStartupUnknown}, nil
		} else {
			go h.PromoteQueuedTaskThreadInput(task.ID)
		}
	}
	return queued, nil
}

func (h *Handler) reactivateAchievedGoalForManualFollowup(ctx context.Context, taskID, origin, originAgent string) {
	origin, ok := normalizeManualGoalFollowupOrigin(origin, originAgent)
	if !ok || h.taskGoalSvc == nil || taskID == "" {
		return
	}
	goal, err := h.taskGoalSvc.ReactivateAchievedGoal(ctx, taskID, origin)
	if err != nil {
		applog.Infof("[handler] task=%s error reactivating achieved goal for follow-up: %v", taskID, err)
		return
	}
	if goal != nil {
		applog.Infof("[handler] task=%s goal=%s reactivated achieved goal for %s follow-up", taskID, goal.GoalID, origin)
	}
}

func (h *Handler) resumeUserStoppedGoalForManualStart(ctx context.Context, taskID, origin, originAgent string) {
	origin, ok := normalizeManualGoalFollowupOrigin(origin, originAgent)
	if !ok || h.taskGoalSvc == nil || taskID == "" {
		return
	}
	goal, err := h.taskGoalSvc.ResumeGoalStoppedByUser(ctx, taskID, origin)
	if err != nil {
		applog.Infof("[handler] task=%s error resuming user-stopped goal for follow-up: %v", taskID, err)
		return
	}
	if goal != nil {
		applog.Infof("[handler] task=%s goal=%s resumed user-stopped goal for %s follow-up", taskID, goal.GoalID, origin)
	}
}

func normalizeManualGoalFollowupOrigin(origin, originAgent string) (string, bool) {
	if strings.TrimSpace(originAgent) != "" {
		return "", false
	}
	origin = strings.TrimSpace(origin)
	if origin == "" {
		origin = models.TaskOriginWeb
	}
	if origin == models.TaskOriginSystemAgent {
		return "", false
	}
	return origin, true
}

func (h *Handler) GoalAgentAfterCompleteRuntimeTools(ctx context.Context, task models.Task) *llmcontracts.RuntimeTools {
	if h == nil || h.taskGoalSvc == nil || task.ID == "" {
		return nil
	}
	params := streamingResponseParams{
		ProjectID:       task.ProjectID,
		TaskID:          task.ID,
		IsTaskFollowup:  true,
		Surface:         chatcontrol.SurfaceWeb,
		AgentDefinition: h.resolveTaskAgentDefinitionForTask(ctx, task.ID, nil),
	}
	defs := filterGoalAgentRuntimeToolDefs(chatcontrol.LifecycleToolDefsForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceWeb, true))
	if len(defs) == 0 {
		return nil
	}
	return h.buildLifecycleChatActionToolRuntimeFromDefs(params, nil, defs, models.ChatModeOrchestrate, chatcontrol.SurfaceWeb)
}

func (h *Handler) taskGoalContext(ctx context.Context, taskID string, agentDef *models.Agent) string {
	if h.taskGoalSvc == nil || taskID == "" {
		return ""
	}
	goal, err := h.taskGoalSvc.GetGoal(ctx, taskID)
	if err != nil || goal == nil || goal.Status == models.TaskGoalStatusCleared {
		return ""
	}
	guidance := `Goal tools are available for this task thread. Use task_id="current" to read, update, pause, resume, or clear this goal.`
	grantedStatusTools := explicitlyGrantedGoalStatusTools(agentDef)
	if len(grantedStatusTools) > 0 {
		guidance += fmt.Sprintf(` This assigned agent is explicitly granted these goal status tools: %s. Use only the granted status tools when appropriate. Status writes are accepted only for this same goal_id while the goal is still active, so reload the goal first if state may have changed.`, strings.Join(grantedStatusTools, ", "))
	} else {
		guidance += ` Goal completion and blocker evaluation are handled by the protected Goal Agent unless this assigned agent is explicitly granted mark_task_goal_achieved or report_task_goal_blocked.`
	}
	return fmt.Sprintf("Task goal (%s):\n%s\n\n%s", goal.Status, goal.Objective, guidance)
}
