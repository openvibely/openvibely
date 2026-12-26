package openai

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/openvibely/openvibely/internal/llm/jsonview"
	"github.com/openvibely/openvibely/internal/llm/preparedhistory"
	"github.com/openvibely/openvibely/internal/llm/requestjson"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	llmattachment "github.com/openvibely/openvibely/internal/llm/attachment"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmoauth "github.com/openvibely/openvibely/internal/llm/oauth"
	llmprompt "github.com/openvibely/openvibely/internal/llm/prompt"
	llmstream "github.com/openvibely/openvibely/internal/llm/stream"
	llmusage "github.com/openvibely/openvibely/internal/llm/usage"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	mcpclient "github.com/openvibely/openvibely/pkg/mcp_client"
	openaiclient "github.com/openvibely/openvibely/pkg/openai_client"
)

// errMaxTokens is returned when a structured provider stop reason reports that
// the output-token budget was exhausted.
var errMaxTokens = llmcontracts.NewCategorizedError(
	llmcontracts.ErrorOutputTokenLimitReached,
	"OpenAI response",
	fmt.Errorf("response truncated: max output tokens limit reached (output budget exhausted before task completed)"),
)

const (
	openAIDirectOutputBudget  = 4096
	openAIAgenticOutputBudget = 16384
	responsesTransportTTL     = 30 * time.Minute
	responsesTransportMax     = 64
)

type responsesTransportEntry struct {
	state    *openaiclient.ResponsesTransportState
	lastUsed time.Time
	leases   int
}

// isMaxTokensStopReason returns true if the stop reason indicates the response
// was truncated due to hitting the output token limit.
func isMaxTokensStopReason(reason string) bool {
	// Responses API: "max_output_tokens" (via incomplete_details.reason)
	// Completions API: "length" (via finish_reason)
	return reason == "max_output_tokens" || reason == "length"
}

// Adapter handles all OpenAI-specific provider logic.
type Adapter struct {
	llmConfigRepo   persistence.LLMConfigStore
	execRepo        persistence.ExecutionStore
	asyncToolCalls  persistence.OpenAIAsyncToolCallStore
	streamHub       llmstream.ExecutionStreamPublisher
	oauthRecovery   *llmoauth.Manager
	transportMu     sync.Mutex
	transportStates map[string]*responsesTransportEntry
}

func applyOpenAIOAuthSystemPrompt(base string, agent models.LLMConfig) string {
	if !agent.IsOpenAIOAuth() {
		return base
	}
	return llmprompt.BuildOpenAIOAuthSystemPrompt(base)
}

func mapBuiltInToolName(name string) string {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "read_file":
		return "Read"
	case "write_file":
		return "Write"
	case "edit_file":
		return "Edit"
	case "bash", "shell", "process":
		return "Bash"
	case "list_files":
		return "Glob"
	case "grep_search":
		return "Grep"
	case "web_search", "web_search_preview", "web.run":
		return "WebSearch"
	default:
		return ""
	}
}

func agentSkipDefaultTools(agentDef *models.Agent) bool {
	return agentDef != nil && agentDef.ToolConfig.SkipDefaultTools
}

func agentAllowsBuiltInTool(agentDef *models.Agent, toolName string) bool {
	var configuredTools []string
	if agentDef != nil {
		configuredTools = agentDef.Tools
	}
	return llmcontracts.AllowsBuiltInTool(toolName, llmcontracts.BuiltInToolPolicyOptions{
		SkipDefaultTools: agentSkipDefaultTools(agentDef),
		ConfiguredTools:  configuredTools,
		MapToolName:      mapBuiltInToolName,
	})
}

func runtimeOpenAITools(rt *llmcontracts.RuntimeTools, enableAsync bool) []openaiclient.ToolDefinition {
	if rt == nil || len(rt.Definitions) == 0 {
		return nil
	}
	out := make([]openaiclient.ToolDefinition, 0, len(rt.Definitions))
	for _, def := range rt.Definitions {
		name := strings.TrimSpace(def.Name)
		if name == "" {
			continue
		}
		out = append(out, openaiclient.ToolDefinition{
			Type:        "function",
			Name:        name,
			Description: strings.TrimSpace(def.Description),
			Parameters:  def.Parameters,
			Schema:      def.Schema,
			Async:       enableAsync && openAIRuntimeToolAsyncAllowed(def),
		})
	}
	return out
}

func openAIRuntimeToolAsyncAllowed(def llmcontracts.RuntimeToolDefinition) bool {
	if def.Access != llmcontracts.RuntimeToolAccessRead {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(def.Name)) {
	case "memory_view", "skill_view", "list_tasks", "list_schedules", "view_pulse", "view_usage_analytics", "list_capabilities", "get_task_goal":
		return true
	default:
		return false
	}
}

func openAIAsyncRuntimeToolsEnabled(models.LLMConfig) bool {
	// The current first-party GPT-6 models use Responses Lite. Unlike the
	// standard Responses API, Lite rejects tools marked async because async
	// execution injects acknowledgement and resume-sampling events.
	return false
}

func openAIAsyncRuntimeToolsEnabledForRequest(ctx context.Context, agent models.LLMConfig) bool {
	return openAIAsyncRuntimeToolsEnabled(agent) && !llmcontracts.ProviderAsyncToolsDisabled(ctx)
}

type openAIAsyncToolCallbacks struct {
	enabled        bool
	initialResults []openaiclient.AsyncToolResult
	onCall         func(context.Context, openaiclient.AsyncToolCall) (openaiclient.AsyncToolCallRecord, error)
	onResult       func(context.Context, openaiclient.AsyncToolCallRecord, string, bool) error
	onDelivered    func(context.Context, openaiclient.AsyncToolCallRecord) error
	onRejected     func(context.Context, openaiclient.AsyncToolCallRecord, error) error
}

func (a *Adapter) asyncToolStoresAvailable() bool {
	return a.execRepo != nil && a.asyncToolCalls != nil
}

func (a *Adapter) asyncRuntimeToolCallbacks(ctx context.Context, projectID, execID string, recover bool, tools []openaiclient.ToolDefinition, toolExecutor func(context.Context, string, json.RawMessage) (string, bool, error), toolFilter func(string) bool, workDir string) (openAIAsyncToolCallbacks, error) {
	if a == nil || !a.asyncToolStoresAvailable() || strings.TrimSpace(execID) == "" {
		return openAIAsyncToolCallbacks{}, nil
	}
	repo := a.asyncToolCalls
	execID = strings.TrimSpace(execID)
	projectID = strings.TrimSpace(projectID)
	callbacks := openAIAsyncToolCallbacks{
		enabled: true,
		onCall: func(callCtx context.Context, call openaiclient.AsyncToolCall) (openaiclient.AsyncToolCallRecord, error) {
			execution, err := a.execRepo.GetByID(persistence.WithExecutionMetadata(callCtx), execID)
			if err != nil {
				return openaiclient.AsyncToolCallRecord{}, err
			}
			if execution == nil {
				return openaiclient.AsyncToolCallRecord{}, fmt.Errorf("execution %s not found for async tool call", execID)
			}
			deadline := time.Now().UTC().Add(30 * time.Minute)
			persisted, err := repo.CreatePending(callCtx, &models.OpenAIAsyncToolCall{
				ProjectID:     projectID,
				TaskID:        strings.TrimSpace(execution.TaskID),
				ExecutionID:   execID,
				ResponseID:    strings.TrimSpace(call.ResponseID),
				CallID:        strings.TrimSpace(call.CallID),
				ToolName:      strings.TrimSpace(call.Name),
				ArgumentsJSON: strings.TrimSpace(string(call.Arguments)),
				DeadlineAt:    deadline,
			})
			if err != nil {
				return openaiclient.AsyncToolCallRecord{}, err
			}
			claimed, err := repo.ClaimForRun(callCtx, persisted.ID, time.Now().UTC())
			if err != nil {
				return openaiclient.AsyncToolCallRecord{}, err
			}
			if !claimed && persisted.Status != models.OpenAIAsyncToolCallRunning {
				return openaiclient.AsyncToolCallRecord{}, fmt.Errorf("async tool call %s is already %s", persisted.CallID, persisted.Status)
			}
			return openaiclient.AsyncToolCallRecord{ID: persisted.ID, ResponseID: persisted.ResponseID, CallID: persisted.CallID, Name: persisted.ToolName}, nil
		},
		onResult: func(resultCtx context.Context, record openaiclient.AsyncToolCallRecord, output string, isError bool) error {
			return repo.MarkCompleted(resultCtx, record.ID, output, isError, time.Now().UTC())
		},
		onDelivered: func(deliverCtx context.Context, record openaiclient.AsyncToolCallRecord) error {
			_, err := repo.MarkDelivered(deliverCtx, record.ID, time.Now().UTC())
			return err
		},
		onRejected: func(rejectCtx context.Context, record openaiclient.AsyncToolCallRecord, providerErr error) error {
			return repo.MarkProviderRejected(rejectCtx, record.ID, providerErr.Error(), time.Now().UTC())
		},
	}
	if recover {
		now := time.Now().UTC()
		if _, err := repo.ExpireDue(ctx, now); err != nil {
			return openAIAsyncToolCallbacks{}, err
		}
		initial, err := a.recoverAsyncToolResults(ctx, repo, projectID, execID, now, tools, toolExecutor, toolFilter, workDir)
		if err != nil {
			return openAIAsyncToolCallbacks{}, err
		}
		callbacks.initialResults = initial
	}
	return callbacks, nil
}

func (a *Adapter) recoverAsyncToolResults(ctx context.Context, repo persistence.OpenAIAsyncToolCallStore, projectID, execID string, now time.Time, tools []openaiclient.ToolDefinition, toolExecutor func(context.Context, string, json.RawMessage) (string, bool, error), toolFilter func(string) bool, workDir string) ([]openaiclient.AsyncToolResult, error) {
	calls, err := repo.ListRecoverableByExecution(ctx, execID, now, 100)
	if err != nil {
		return nil, err
	}
	if len(calls) == 0 {
		return nil, nil
	}
	results := make([]openaiclient.AsyncToolResult, 0, len(calls))
	for _, call := range calls {
		record := openAIAsyncToolRecord(call)
		if strings.TrimSpace(call.ProjectID) != "" && projectID != "" && strings.TrimSpace(call.ProjectID) != projectID {
			if err := repo.MarkStale(ctx, call.ID, "async tool call project scope no longer matches request", now); err != nil {
				return nil, err
			}
			continue
		}
		if record.CallID == "" || record.Name == "" {
			if err := repo.MarkStale(ctx, call.ID, "async tool call is missing provider call identity", now); err != nil {
				return nil, err
			}
			continue
		}
		switch call.Status {
		case models.OpenAIAsyncToolCallCompleted:
			results = append(results, openAIRecoveredAsyncToolResult(call))
		case models.OpenAIAsyncToolCallPending, models.OpenAIAsyncToolCallRunning:
			if !openAIAsyncToolDefinitionAllowed(tools, call.ToolName) || (toolFilter != nil && !toolFilter(call.ToolName)) {
				if err := repo.MarkStale(ctx, call.ID, "async tool call is no longer authorized for recovery", now); err != nil {
					return nil, err
				}
				continue
			}
			claimed, err := repo.ClaimRecoverableForRun(ctx, call.ID, now)
			if err != nil {
				return nil, err
			}
			if !claimed {
				continue
			}
			output, isError := runRecoveredOpenAIAsyncTool(ctx, workDir, toolExecutor, toolFilter, call.ToolName, json.RawMessage(call.ArgumentsJSON))
			if err := repo.MarkCompleted(ctx, call.ID, output, isError, time.Now().UTC()); err != nil {
				return nil, err
			}
			call.Result = output
			call.IsError = isError
			call.Status = models.OpenAIAsyncToolCallCompleted
			results = append(results, openAIRecoveredAsyncToolResult(call))
		}
	}
	return results, nil
}

func openAIAsyncToolRecord(call models.OpenAIAsyncToolCall) openaiclient.AsyncToolCallRecord {
	return openaiclient.AsyncToolCallRecord{ID: call.ID, ResponseID: call.ResponseID, CallID: call.CallID, Name: call.ToolName}
}

func openAIRecoveredAsyncToolResult(call models.OpenAIAsyncToolCall) openaiclient.AsyncToolResult {
	return openaiclient.AsyncToolResult{Record: openAIAsyncToolRecord(call), Arguments: json.RawMessage(call.ArgumentsJSON), Output: call.Result, IsError: call.IsError}
}

func openAIAsyncToolDefinitionAllowed(tools []openaiclient.ToolDefinition, name string) bool {
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, tool := range tools {
		if tool.Async && strings.EqualFold(strings.TrimSpace(tool.Type), "function") && strings.EqualFold(strings.TrimSpace(tool.Name), name) {
			return true
		}
	}
	return false
}

func runRecoveredOpenAIAsyncTool(ctx context.Context, workDir string, toolExecutor func(context.Context, string, json.RawMessage) (string, bool, error), toolFilter func(string) bool, name string, input json.RawMessage) (string, bool) {
	if toolFilter != nil && !toolFilter(name) {
		return fmt.Sprintf("tool %s is not allowed by this agent", name), true
	}
	if toolExecutor != nil {
		output, isError, err := toolExecutor(ctx, name, input)
		if err != nil {
			return err.Error(), true
		}
		return output, isError
	}
	output, err := openaiclient.ExecuteTool(ctx, workDir, name, input)
	if err != nil {
		return err.Error(), true
	}
	return output, false
}

func composeRuntimeToolExecutor(base func(context.Context, string, json.RawMessage) (string, bool, error), rt *llmcontracts.RuntimeTools) func(context.Context, string, json.RawMessage) (string, bool, error) {
	if rt == nil || rt.Executor == nil {
		return base
	}
	return func(ctx context.Context, name string, input json.RawMessage) (string, bool, error) {
		if output, handled, isError, err := rt.Executor(ctx, name, input); handled || err != nil {
			return output, isError, err
		}
		if base == nil {
			return "", true, fmt.Errorf("tool %q is not available", name)
		}
		return base(ctx, name, input)
	}
}

func runtimeToolPolicyOptions(isTaskFollowup bool, chatMode models.ChatMode) llmcontracts.RuntimeToolPolicyOptions {
	return llmcontracts.RuntimeToolPolicyOptions{
		IsTaskFollowup:     isTaskFollowup,
		ChatMode:           chatMode,
		AllowsReadOnlyTool: llmcontracts.DefaultPlanModeAllowsReadOnlyTool,
	}
}

func appendToolModeSystemPrompt(base string, rt *llmcontracts.RuntimeTools, chatMode models.ChatMode, isTaskFollowup bool) string {
	if chatMode != models.ChatModeOrchestrate || isTaskFollowup {
		return base
	}
	return llmprompt.ApplyChatActionToolMode(base, rt.DefinitionNames())
}

func buildOpenAIRuntime(ctx context.Context, workDir string, agentDef *models.Agent) ([]openaiclient.ToolDefinition, func(context.Context, string, json.RawMessage) (string, bool, error), func(string) bool, func()) {
	cleanup := func() {}
	if agentDef == nil || len(agentDef.MCPServers) == 0 {
		execFn := func(ctx context.Context, name string, input json.RawMessage) (string, bool, error) {
			out, err := openaiclient.ExecuteTool(ctx, workDir, name, input)
			return out, err != nil, err
		}
		filterFn := func(name string) bool {
			return agentAllowsBuiltInTool(agentDef, name)
		}
		return nil, execFn, filterFn, cleanup
	}

	manager, err := mcpclient.NewMCPManager(ctx, agentDef.MCPServers, workDir)
	if err != nil {
		applog.Infof("[openai-adapter] MCP manager init failed: %v", err)
		execFn := func(ctx context.Context, name string, input json.RawMessage) (string, bool, error) {
			out, err := openaiclient.ExecuteTool(ctx, workDir, name, input)
			return out, err != nil, err
		}
		filterFn := func(name string) bool {
			return agentAllowsBuiltInTool(agentDef, name)
		}
		return nil, execFn, filterFn, cleanup
	}
	cleanup = func() { manager.Close() }

	mcpDefs := manager.ToolDefinitions()
	extra := make([]openaiclient.ToolDefinition, 0, len(mcpDefs))
	for _, d := range mcpDefs {
		extra = append(extra, openaiclient.ToolDefinition{
			Type:        "function",
			Name:        d.Name,
			Description: d.Description,
			Parameters:  d.InputSchema,
		})
	}

	execFn := func(ctx context.Context, name string, input json.RawMessage) (string, bool, error) {
		if manager.IsMCPTool(name) {
			var args map[string]interface{}
			if len(input) > 0 {
				_ = json.Unmarshal(input, &args)
			}
			out, isErr, err := manager.ExecuteTool(ctx, name, args)
			return out, isErr, err
		}
		out, err := openaiclient.ExecuteTool(ctx, workDir, name, input)
		return out, err != nil, err
	}
	filterFn := func(name string) bool {
		if manager.IsMCPTool(name) {
			return true
		}
		return agentAllowsBuiltInTool(agentDef, name)
	}
	return extra, execFn, filterFn, cleanup
}

// New creates a new OpenAI adapter.
func New(llmConfigRepo persistence.LLMConfigStore, execRepo persistence.ExecutionStore, asyncToolCalls persistence.OpenAIAsyncToolCallStore, streamHub llmstream.ExecutionStreamPublisher) *Adapter {
	return &Adapter{
		llmConfigRepo:   llmConfigRepo,
		execRepo:        execRepo,
		asyncToolCalls:  asyncToolCalls,
		streamHub:       streamHub,
		oauthRecovery:   llmoauth.NewManager(llmConfigRepo),
		transportStates: make(map[string]*responsesTransportEntry),
	}
}

// CallDirect makes a non-streaming OpenAI API call.
// CallDirect issues a non-streaming direct request. projectInstructions carries
// the calling agent's own system prompt (the provider wrapper folds the agent
// definition into it); lifecycleHookCall marks a request made on behalf of a
// lifecycle hook, which keeps that agent prompt but drops the shared
// coding-agent framing it has no use for.
func (a *Adapter) CallDirect(ctx context.Context, prompt string, attachments []models.Attachment, agent models.LLMConfig, workDir string, projectInstructions string, disableTools bool, rawDirectPrompt bool, lifecycleHookCall bool, summaryInput ...[]json.RawMessage) (string, llmcontracts.Usage, error) {
	applog.Infof("[openai-adapter] CallDirect model=%s output_budget=%d attachments=%d auth_method=%s disable_tools=%v lifecycle_hook=%v", agent.Model, openAIDirectOutputBudget, len(attachments), agent.AuthMethod, disableTools, lifecycleHookCall)

	client, releaseTransport, err := a.getClient(ctx, agent, llmcontracts.TransportScopeFromContext(ctx))
	if err != nil {
		return "", llmusage.FromTotal(0), err
	}
	defer releaseTransport()
	if len(summaryInput) > 0 && summaryInput[0] != nil {
		items, err := preparedhistory.TakeRows(ctx, summaryInput[0], jsonview.ToolOutputs)
		if err != nil {
			return "", llmusage.FromTotal(0), fmt.Errorf("decode summary history: %w", err)
		}
		client.History = []openaiclient.Message{{ResponsesInputItems: items}}
	}

	fullPrompt := prompt
	if len(attachments) > 0 {
		var attached strings.Builder
		attached.WriteString(fullPrompt)
		attached.WriteString("\n\nAttached files:\n")
		for _, att := range attachments {
			fmt.Fprintf(&attached, "- %s (absolute path: %s)\n", att.FileName, llmprompt.AttachmentAbsPath(att))
		}
		fullPrompt = attached.String()
	}

	oaAttachments, err := convertAttachmentsContext(ctx, attachments, agent.Model)
	if err != nil {
		return "", llmusage.FromTotal(0), fmt.Errorf("convert attachments: %w", err)
	}

	effectiveWorkDir := workDir
	if effectiveWorkDir == "" {
		effectiveWorkDir = "."
	}
	// A lifecycle hook keeps its agent's own prompt but skips the shared
	// coding-agent system prompt; every other direct call gets both.
	systemPrompt := ""
	if rawDirectPrompt {
		// The caller supplied a complete utility prompt. Do not add coding-agent
		// or interactive commentary instructions to structured generation calls.
	} else if lifecycleHookCall {
		systemPrompt = projectInstructions
	} else {
		systemPrompt = llmprompt.BuildCodexAgentSystemPrompt(agent.Model, projectInstructions, effectiveWorkDir)
	}
	if !rawDirectPrompt && lifecycleHookCall {
		systemPrompt = applyOpenAIOAuthSystemPrompt(systemPrompt, agent)
	}

	if preserved, ok := llmcontracts.SummarySystemPromptFromContext(ctx); ok {
		systemPrompt = preserved
	}

	rt := llmcontracts.RuntimeToolsFromContext(ctx)
	if rt != nil && len(rt.Definitions) > 0 && !disableTools {
		toolPolicy := runtimeToolPolicyOptions(true, models.ChatModeOrchestrate)
		restoreOpenAIAstraReasoningState(ctx, client, agent.Model)
		resp, err := client.SendAgentic(ctx, fullPrompt, &openaiclient.AgenticOptions{
			PublishGeneratedImage:    openAIImagePublisher(rt),
			OmitExecutionEnvironment: rawDirectPrompt || lifecycleHookCall,
			Model:                    agent.Model,
			ContextWindow:            agent.ContextWindow,
			MaxOutputTokens:          openAIDirectOutputBudget,
			System:                   systemPrompt,
			ReasoningEffort:          configReasoningEffort(agent),
			ServiceTier:              agent.EffectiveServiceTier(),
			ReasoningSummary:         "auto",
			WorkDir:                  effectiveWorkDir,
			Attachments:              oaAttachments,
			ExtraTools:               runtimeOpenAITools(rt, false), ToolExecutor: composeRuntimeToolExecutor(nil, rt),
			ToolFilter:                     llmcontracts.ComposeRuntimeToolFilter(nil, rt, toolPolicy),
			OnSteeringToolRefresh:          openAISteeringToolRefresh(nil, nil, nil, toolPolicy, false, false),
			Mailbox:                        llmcontracts.MailboxFromContext(ctx),
			OnToolBoundarySteering:         llmcontracts.SteeringCallbackFromContext(ctx),
			OnLocalSteering:                openAILocalSteeringCallback(ctx, agent.Model),
			HasPendingSteering:             llmcontracts.SteeringPendingCheckFromContext(ctx),
			InitialInputCommit:             llmcontracts.InitialSteeringCommitFromContext(ctx),
			InitialInputItems:              nativeCompactionInputItems(ctx),
			ContinueFromHistory:            llmcontracts.HistoryContinuationFromContext(ctx),
			LocalSteeringWakeup:            llmcontracts.MidTurnSteeringWakeupFromContext(ctx),
			EnableAstraConfigurationUpdate: true,
			SkipDefaultTools:               rt.SkipDefaultTools})
		if err != nil {
			applog.Infof("[openai-adapter] CallDirect agentic error: %v", err)
			return "", llmusage.FromTotal(0), wrapAuthScopeError(agent, err)
		}
		usage := llmusage.FromOpenAI(resp.InputTokens, resp.OutputTokens, resp.CachedInputTokens, resp.ReasoningTokens)
		recordOpenAINativeCompactionState(&usage, resp)
		return resp.Text, usage, nil
	}

	environmentWorkDir := effectiveWorkDir
	if rawDirectPrompt || lifecycleHookCall {
		environmentWorkDir = ""
	}
	resp, err := client.Send(ctx, fullPrompt, &openaiclient.SendOptions{
		Stream:              llmcontracts.TextStreamFromContext(ctx) != nil,
		OnDelta:             llmcontracts.TextStreamFromContext(ctx),
		EnvironmentWorkDir:  environmentWorkDir,
		Model:               agent.Model,
		MaxOutputTokens:     openAIDirectOutputBudget,
		System:              systemPrompt,
		ReasoningEffort:     configReasoningEffort(agent),
		ServiceTier:         agent.EffectiveServiceTier(),
		DisableTools:        disableTools,
		SuppressToolMarkers: disableTools,
		Attachments:         oaAttachments,
	})
	if err != nil {
		applog.Infof("[openai-adapter] CallDirect error: %v", err)
		return "", llmusage.FromTotal(0), wrapAuthScopeError(agent, err)
	}

	usage := llmusage.FromOpenAI(resp.InputTokens, resp.OutputTokens, resp.CachedInputTokens, resp.ReasoningTokens)
	return resp.Text, usage, nil
}

// CallStreaming makes a streaming OpenAI API call with tool use.
func (a *Adapter) CallStreaming(ctx context.Context, prompt string, attachments []models.Attachment, agent models.LLMConfig, execID string, projectID string, workDir string, projectInstructions string, agentDef *models.Agent) (string, string, llmcontracts.Usage, error) {
	applog.Debugf("[openai-adapter] CallStreaming model=%s output_budget=%d attachments=%d exec=%s auth_method=%s workDir=%s", agent.Model, openAIAgenticOutputBudget, len(attachments), execID, agent.AuthMethod, workDir)

	client, releaseTransport, err := a.getClient(ctx, agent, a.taskTransportScope(ctx, execID))
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}
	defer releaseTransport()

	rt := llmcontracts.RuntimeToolsFromContext(ctx)
	fullPrompt := llmprompt.BuildAttachmentInstructions(attachments) +
		prompt

	oaAttachments, err := convertAttachmentsContext(ctx, attachments, agent.Model)
	if err != nil {
		return "", "", llmusage.FromTotal(0), fmt.Errorf("convert attachments: %w", err)
	}

	effectiveWorkDir := workDir
	if effectiveWorkDir == "" {
		effectiveWorkDir = "."
	}
	extraTools, toolExecutor, toolFilter, cleanupRuntime := buildOpenAIRuntime(ctx, effectiveWorkDir, agentDef)
	defer cleanupRuntime()
	steeringBaseTools := append([]openaiclient.ToolDefinition(nil), extraTools...)
	steeringBaseExecutor, steeringBaseFilter := toolExecutor, toolFilter
	enableAsyncTools := openAIAsyncRuntimeToolsEnabledForRequest(ctx, agent) && strings.TrimSpace(execID) != "" && a.asyncToolStoresAvailable()
	toolPolicy := runtimeToolPolicyOptions(true, models.ChatModeOrchestrate)
	extraTools = append(extraTools, runtimeOpenAITools(rt, enableAsyncTools)...)
	toolExecutor = composeRuntimeToolExecutor(toolExecutor, rt)
	toolFilter = llmcontracts.ComposeRuntimeToolFilter(toolFilter, rt, toolPolicy)

	sw := llmstream.NewStructuredWriterWithPublisher(execID, "", a.execRepo, ctx, 500*time.Millisecond, a.streamHub)
	defer sw.Stop()
	inThinking := false

	skipDefaultTools := agentSkipDefaultTools(agentDef) || llmcontracts.RuntimeSkipDefaultTools(rt)
	asyncCallbacks, err := a.asyncRuntimeToolCallbacks(ctx, projectID, execID, enableAsyncTools, extraTools, toolExecutor, toolFilter, effectiveWorkDir)
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}
	restoreOpenAIAstraReasoningState(ctx, client, agent.Model)
	saveReplay, err := a.responsesExchangeRecorder(ctx, execID)
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}
	resp, err := client.SendAgentic(ctx, fullPrompt, &openaiclient.AgenticOptions{
		PublishGeneratedImage:     openAIImagePublisher(rt),
		Model:                     agent.Model,
		ContextWindow:             agent.ContextWindow,
		MaxOutputTokens:           openAIAgenticOutputBudget,
		System:                    llmprompt.BuildCodexAgentSystemPrompt(agent.Model, projectInstructions, effectiveWorkDir) + llmprompt.BuildTaskStatusInstructions(),
		ReasoningEffort:           configReasoningEffort(agent),
		ServiceTier:               agent.EffectiveServiceTier(),
		ReasoningSummary:          "auto",
		AutoCompaction:            !agent.DisableNativeCompaction,
		CompactionTokenThreshold:  agent.CompactionThreshold,
		ForceCompactionBeforeTurn: agent.ForceNativeCompaction,
		InitialInputItems:         nativeCompactionInputItems(ctx),
		WebSearchEnabled:          true,
		WorkDir:                   effectiveWorkDir, Attachments: oaAttachments,
		ExtraTools:                     extraTools,
		ToolExecutor:                   toolExecutor,
		ToolFilter:                     toolFilter,
		SkipDefaultTools:               skipDefaultTools,
		EnableAsyncToolCalls:           enableAsyncTools && asyncCallbacks.enabled,
		InitialAsyncToolResults:        asyncCallbacks.initialResults,
		OnAsyncToolCall:                asyncCallbacks.onCall,
		OnAsyncToolResult:              asyncCallbacks.onResult,
		OnAsyncToolDelivered:           asyncCallbacks.onDelivered,
		OnAsyncToolRejected:            asyncCallbacks.onRejected,
		OnSteeringToolRefresh:          openAISteeringToolRefresh(steeringBaseTools, steeringBaseExecutor, steeringBaseFilter, toolPolicy, agentSkipDefaultTools(agentDef), enableAsyncTools),
		Mailbox:                        llmcontracts.MailboxFromContext(ctx),
		OnResponseBoundary:             sw.ResponseBoundary,
		OnToolBoundarySteering:         llmcontracts.SteeringCallbackFromContext(ctx),
		OnLocalSteering:                openAILocalSteeringCallback(ctx, agent.Model),
		HasPendingSteering:             llmcontracts.SteeringPendingCheckFromContext(ctx),
		InitialInputCommit:             llmcontracts.InitialSteeringCommitFromContext(ctx),
		OnReplayChanged:                saveReplay,
		ContinueFromHistory:            llmcontracts.HistoryContinuationFromContext(ctx),
		LocalSteeringWakeup:            llmcontracts.MidTurnSteeringWakeupFromContext(ctx),
		EnableAstraConfigurationUpdate: true,
		OnThinking: func(text string) {
			if !inThinking {
				inThinking = true
				llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventThinkingOpen}, false)
			}
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventThinkingText, Text: text}, false)
		},
		OnText: func(text string) {
			if inThinking {
				inThinking = false
				llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventThinkingEnd}, false)
			}
			if isStreamingMarkerChunk(text) {
				llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventRawOutput, Text: text}, false)
				return
			}
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventTextDelta, Text: text}, false)
		},
		OnToolUse: func(name string, input json.RawMessage) {
			if inThinking {
				inThinking = false
				llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventThinkingEnd}, false)
			}
			secondary := toolSecondaryInfo(name, input)
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventToolUse, ToolName: name, Secondary: secondary}, false)
		},
		OnToolResult: func(name string, output string, isError bool) {
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventToolResult, ToolName: name, Output: output, IsError: isError}, false)
		},
		OnWebSearchResult: func(result openaiclient.WebSearchResult) {
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventToolResult, ToolName: "web.run", Output: result.StructuredOutput()}, false)
		},
		OnCompactionProgress: llmstream.CompactionReporter(sw, &inThinking),
		OnCompaction: func(summary string) {
			applog.Infof("[openai-adapter] CallStreaming context compacted, summary_len=%d", len(summary))
		}})
	if err != nil {
		sw.Flush()
		err = errors.Join(err, sw.PersistenceError())
		applog.Infof("[openai-adapter] CallStreaming error: %v", err)
		return "", "", llmusage.FromTotal(0), wrapAuthScopeError(agent, err)
	}
	if inThinking {
		inThinking = false
		llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventThinkingEnd}, false)
	}

	sw.Flush()

	output, outputErr := sw.Result()
	if outputErr != nil {
		return "", "", llmusage.FromTotal(0), outputErr
	}
	textOnly := sw.TextString()
	usage := llmusage.FromOpenAI(resp.InputTokens, resp.OutputTokens, resp.CachedInputTokens, resp.ReasoningTokens)
	recordOpenAINativeCompactionState(&usage, resp)
	applog.Debugf("[openai-adapter] CallStreaming success output_len=%d tokens=%d tools=%d stop=%s compacted=%v", len(output), usage.TotalTokens, len(resp.ToolCalls), resp.StopReason, resp.Compacted)
	if isMaxTokensStopReason(resp.StopReason) {
		return output, textOnly, usage, errMaxTokens
	}
	return output, textOnly, usage, nil
}

// CallChatStreaming makes a streaming OpenAI chat call with history.
func (a *Adapter) CallChatStreaming(ctx context.Context, message string, attachments []models.Attachment, agent models.LLMConfig, execID, projectID, transportScope string, chatHistory []models.Execution, chatSystemContext string, isTaskFollowup bool, chatMode models.ChatMode, workDir string, agentDef *models.Agent) (string, llmcontracts.Usage, error) {
	applog.Debugf("[openai-adapter] CallChatStreaming model=%s history=%d message_len=%d context_len=%d attachments=%d exec=%s isTaskFollowup=%v auth_method=%s workDir=%s",
		agent.Model, len(chatHistory), len(message), len(chatSystemContext), len(attachments), execID, isTaskFollowup, agent.AuthMethod, workDir)

	transportScope = strings.TrimSpace(transportScope)
	client, releaseTransport, err := a.getClient(ctx, agent, transportScope)
	if err != nil {
		return "", llmusage.FromTotal(0), err
	}
	defer releaseTransport()

	// Replay must be loaded before service-level budgeting and compaction.
	// Reloading it here would undo an intentionally trimmed request.
	client.History = append(client.History, preparedhistory.Take(ctx, chatHistory, buildPreparedHistory)...)
	rt := llmcontracts.RuntimeToolsFromContext(ctx)
	systemPromptStr := llmprompt.BuildCodexChatSystemPrompt(agent.Model, isTaskFollowup, chatMode, chatSystemContext, false)
	if !isTaskFollowup {
		systemPromptStr = applyOpenAIOAuthSystemPrompt(systemPromptStr, agent)
	}
	systemPromptStr = appendToolModeSystemPrompt(systemPromptStr, rt, chatMode, isTaskFollowup)

	oaAttachments, err := convertAttachmentsContext(ctx, attachments, agent.Model)
	if err != nil {
		return "", llmusage.FromTotal(0), fmt.Errorf("convert attachments: %w", err)
	}

	effectiveWorkDir := workDir
	if effectiveWorkDir == "" {
		effectiveWorkDir = "."
	}
	extraTools, toolExecutor, toolFilter, cleanupRuntime := buildOpenAIRuntime(ctx, effectiveWorkDir, agentDef)
	defer cleanupRuntime()
	steeringBaseTools := append([]openaiclient.ToolDefinition(nil), extraTools...)
	steeringBaseExecutor, steeringBaseFilter := toolExecutor, toolFilter
	enableAsyncTools := openAIAsyncRuntimeToolsEnabledForRequest(ctx, agent) && strings.TrimSpace(execID) != "" && a.asyncToolStoresAvailable()
	toolPolicy := runtimeToolPolicyOptions(isTaskFollowup, chatMode)
	extraTools = append(extraTools, runtimeOpenAITools(rt, enableAsyncTools)...)
	toolExecutor = composeRuntimeToolExecutor(toolExecutor, rt)
	toolFilter = llmcontracts.ComposeRuntimeToolFilter(toolFilter, rt, toolPolicy)

	sw := llmstream.NewStructuredWriterWithPublisher(execID, "", a.execRepo, ctx, 500*time.Millisecond, a.streamHub)
	defer sw.Stop()
	chatInThinking := false

	disableTools := !isTaskFollowup && chatMode != models.ChatModePlan && rt == nil
	skipDefaultTools := agentSkipDefaultTools(agentDef) || llmcontracts.RuntimeSkipDefaultTools(rt)
	asyncCallbacks, err := a.asyncRuntimeToolCallbacks(ctx, projectID, execID, enableAsyncTools, extraTools, toolExecutor, toolFilter, effectiveWorkDir)
	if err != nil {
		return "", llmusage.FromTotal(0), err
	}
	restoreOpenAIAstraReasoningState(ctx, client, agent.Model)
	saveReplay, err := a.responsesExchangeRecorder(ctx, execID)
	if err != nil {
		return "", llmusage.FromTotal(0), err
	}
	resp, err := client.SendAgentic(ctx, message, &openaiclient.AgenticOptions{
		PublishGeneratedImage:     openAIImagePublisher(rt),
		Model:                     agent.Model,
		ContextWindow:             agent.ContextWindow,
		MaxOutputTokens:           openAIAgenticOutputBudget,
		System:                    systemPromptStr,
		ReasoningEffort:           configReasoningEffort(agent),
		ServiceTier:               agent.EffectiveServiceTier(),
		ReasoningSummary:          "auto",
		AutoCompaction:            !agent.DisableNativeCompaction,
		CompactionTokenThreshold:  agent.CompactionThreshold,
		ForceCompactionBeforeTurn: agent.ForceNativeCompaction,
		InitialInputItems:         nativeCompactionInputItems(ctx),
		WebSearchEnabled:          true,
		DisableTools:              disableTools, WorkDir: effectiveWorkDir,
		Attachments:                    oaAttachments,
		ExtraTools:                     extraTools,
		ToolExecutor:                   toolExecutor,
		ToolFilter:                     toolFilter,
		SkipDefaultTools:               skipDefaultTools,
		EnableAsyncToolCalls:           enableAsyncTools && asyncCallbacks.enabled,
		InitialAsyncToolResults:        asyncCallbacks.initialResults,
		OnAsyncToolCall:                asyncCallbacks.onCall,
		OnAsyncToolResult:              asyncCallbacks.onResult,
		OnAsyncToolDelivered:           asyncCallbacks.onDelivered,
		OnAsyncToolRejected:            asyncCallbacks.onRejected,
		OnSteeringToolRefresh:          openAISteeringToolRefresh(steeringBaseTools, steeringBaseExecutor, steeringBaseFilter, toolPolicy, agentSkipDefaultTools(agentDef), enableAsyncTools),
		Mailbox:                        llmcontracts.MailboxFromContext(ctx),
		OnResponseBoundary:             sw.ResponseBoundary,
		OnToolBoundarySteering:         llmcontracts.SteeringCallbackFromContext(ctx),
		OnLocalSteering:                openAILocalSteeringCallback(ctx, agent.Model),
		HasPendingSteering:             llmcontracts.SteeringPendingCheckFromContext(ctx),
		InitialInputCommit:             llmcontracts.InitialSteeringCommitFromContext(ctx),
		OnReplayChanged:                saveReplay,
		ContinueFromHistory:            llmcontracts.HistoryContinuationFromContext(ctx),
		LocalSteeringWakeup:            llmcontracts.MidTurnSteeringWakeupFromContext(ctx),
		EnableAstraConfigurationUpdate: true,
		OnThinking: func(text string) {
			if !chatInThinking {
				chatInThinking = true
				llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventThinkingOpen}, false)
			}
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventThinkingText, Text: text}, false)
		},
		OnText: func(text string) {
			if chatInThinking {
				chatInThinking = false
				llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventThinkingEnd}, false)
			}
			if isStreamingMarkerChunk(text) {
				llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventRawOutput, Text: text}, false)
				return
			}
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventTextDelta, Text: text}, false)
		},
		OnToolUse: func(name string, input json.RawMessage) {
			if chatInThinking {
				chatInThinking = false
				llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventThinkingEnd}, false)
			}
			secondary := toolSecondaryInfo(name, input)
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventToolUse, ToolName: name, Secondary: secondary}, false)
		},
		OnToolResult: func(name string, output string, isError bool) {
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventToolResult, ToolName: name, Output: output, IsError: isError}, false)
		},
		OnWebSearchResult: func(result openaiclient.WebSearchResult) {
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventToolResult, ToolName: "web.run", Output: result.StructuredOutput()}, false)
		},
		OnCompactionProgress: llmstream.CompactionReporter(sw, &chatInThinking),
		OnCompaction: func(summary string) {
			applog.Infof("[openai-adapter] CallChatStreaming context compacted, summary_len=%d", len(summary))
		}})
	if err != nil {
		sw.Flush()
		err = errors.Join(err, sw.PersistenceError())
		applog.Infof("[openai-adapter] CallChatStreaming error: %v", err)
		return "", llmusage.FromTotal(0), wrapAuthScopeError(agent, err)
	}
	if chatInThinking {
		chatInThinking = false
		llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventThinkingEnd}, false)
	}

	sw.Flush()

	output, outputErr := sw.Result()
	if outputErr != nil {
		return "", llmusage.FromTotal(0), outputErr
	}
	usage := llmusage.FromOpenAI(resp.InputTokens, resp.OutputTokens, resp.CachedInputTokens, resp.ReasoningTokens)
	recordOpenAINativeCompactionState(&usage, resp)
	applog.Debugf("[openai-adapter] CallChatStreaming success output_len=%d tokens=%d tools=%d stop=%s compacted=%v", len(output), usage.TotalTokens, len(resp.ToolCalls), resp.StopReason, resp.Compacted)
	if isMaxTokensStopReason(resp.StopReason) {
		return output, usage, errMaxTokens
	}
	return output, usage, nil
}

// CallCompletionsStreaming uses /v1/chat/completions as a fallback.
func (a *Adapter) CallCompletionsStreaming(ctx context.Context, prompt string, attachments []models.Attachment, agent models.LLMConfig, execID string, workDir string, projectInstructions string, agentDef *models.Agent) (string, string, llmcontracts.Usage, error) {
	applog.Debugf("[openai-adapter] CallCompletionsStreaming (fallback) model=%s exec=%s", agent.Model, execID)

	client, releaseTransport, err := a.getClient(ctx, agent, "")
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}
	defer releaseTransport()

	rt := llmcontracts.RuntimeToolsFromContext(ctx)
	fullPrompt := llmprompt.BuildAttachmentInstructions(attachments) +
		prompt

	oaAttachments, err := convertAttachmentsContext(ctx, attachments, agent.Model)
	if err != nil {
		return "", "", llmusage.FromTotal(0), fmt.Errorf("convert attachments: %w", err)
	}

	effectiveWorkDir := workDir
	if effectiveWorkDir == "" {
		effectiveWorkDir = "."
	}
	extraTools, toolExecutor, toolFilter, cleanupRuntime := buildOpenAIRuntime(ctx, effectiveWorkDir, agentDef)
	defer cleanupRuntime()
	extraTools = append(extraTools, runtimeOpenAITools(rt, false)...)
	toolExecutor = composeRuntimeToolExecutor(toolExecutor, rt)
	toolFilter = llmcontracts.ComposeRuntimeToolFilter(toolFilter, rt, runtimeToolPolicyOptions(true, models.ChatModeOrchestrate))

	sw := llmstream.NewStructuredWriterWithPublisher(execID, "", a.execRepo, ctx, 500*time.Millisecond, a.streamHub)
	defer sw.Stop()

	skipDefaultTools := agentSkipDefaultTools(agentDef) || llmcontracts.RuntimeSkipDefaultTools(rt)
	resp, err := client.SendCompletions(ctx, fullPrompt, &openaiclient.CompletionsOptions{
		Mailbox:             llmcontracts.MailboxFromContext(ctx),
		OnResponseBoundary:  sw.ResponseBoundary,
		ContinueFromHistory: llmcontracts.HistoryContinuationFromContext(ctx),
		Model:               agent.Model,
		ReasoningEffort:     configReasoningEffort(agent),
		ServiceTier:         agent.EffectiveServiceTier(),
		FirstPartyOpenAI:    true,
		Temperature:         agent.Temperature,
		ContextWindow:       agent.ContextWindow,
		MaxOutputTokens:     openAIAgenticOutputBudget,
		System:              llmprompt.BuildCodexAgentSystemPrompt(agent.Model, projectInstructions, effectiveWorkDir) + llmprompt.BuildTaskStatusInstructions(),
		WorkDir:             effectiveWorkDir,
		Attachments:         oaAttachments,
		ExtraTools:          extraTools,
		ToolExecutor:        toolExecutor,
		ToolFilter:          toolFilter,
		SkipDefaultTools:    skipDefaultTools,
		OnText: func(text string) {
			if isStreamingMarkerChunk(text) {
				llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventRawOutput, Text: text}, false)
				return
			}
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventTextDelta, Text: text}, false)
		},
		OnToolUse: func(name string, input json.RawMessage) {
			secondary := toolSecondaryInfo(name, input)
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventToolUse, ToolName: name, Secondary: secondary}, false)
		},
		OnToolResult: func(name string, output string, isError bool) {
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventToolResult, ToolName: name, Output: output, IsError: isError}, false)
		},
	})
	err = a.saveCompletionsHistory(ctx, execID, client, err)
	if err != nil {
		sw.Flush()
		err = errors.Join(err, sw.PersistenceError())
		return "", "", llmusage.FromTotal(0), fmt.Errorf("completions API: %w", err)
	}

	sw.Flush()

	output, outputErr := sw.Result()
	if outputErr != nil {
		return "", "", llmusage.FromTotal(0), outputErr
	}
	textOnly := sw.TextString()
	usage := llmusage.FromOpenAI(resp.InputTokens, resp.OutputTokens, resp.CachedInputTokens, resp.ReasoningTokens)
	applog.Debugf("[openai-adapter] CallCompletionsStreaming success output_len=%d tokens=%d tools=%d stop=%s", len(output), usage.TotalTokens, len(resp.ToolCalls), resp.StopReason)
	if isMaxTokensStopReason(resp.StopReason) {
		return output, textOnly, usage, errMaxTokens
	}
	return output, textOnly, usage, nil
}

// CallCompletionsChatStreaming uses /v1/chat/completions for chat with history.
func (a *Adapter) CallCompletionsChatStreaming(ctx context.Context, message string, attachments []models.Attachment, agent models.LLMConfig, execID string, chatHistory []models.Execution, chatSystemContext string, isTaskFollowup bool, chatMode models.ChatMode, workDir string, agentDef *models.Agent) (string, llmcontracts.Usage, error) {
	applog.Debugf("[openai-adapter] CallCompletionsChatStreaming (fallback) model=%s history=%d exec=%s", agent.Model, len(chatHistory), execID)

	client, releaseTransport, err := a.getClient(ctx, agent, "")
	if err != nil {
		return "", llmusage.FromTotal(0), err
	}
	defer releaseTransport()

	client.SetCompletionsHistory(preparedhistory.Take(ctx, chatHistory, buildCompletionsHistory))
	rt := llmcontracts.RuntimeToolsFromContext(ctx)
	systemPromptStr := llmprompt.BuildCodexChatSystemPrompt(agent.Model, isTaskFollowup, chatMode, chatSystemContext, false)
	if !isTaskFollowup {
		systemPromptStr = applyOpenAIOAuthSystemPrompt(systemPromptStr, agent)
	}
	systemPromptStr = appendToolModeSystemPrompt(systemPromptStr, rt, chatMode, isTaskFollowup)

	oaAttachments, err := convertAttachmentsContext(ctx, attachments, agent.Model)
	if err != nil {
		return "", llmusage.FromTotal(0), fmt.Errorf("convert attachments: %w", err)
	}

	effectiveWorkDir := workDir
	if effectiveWorkDir == "" {
		effectiveWorkDir = "."
	}
	extraTools, toolExecutor, toolFilter, cleanupRuntime := buildOpenAIRuntime(ctx, effectiveWorkDir, agentDef)
	defer cleanupRuntime()
	extraTools = append(extraTools, runtimeOpenAITools(rt, false)...)
	toolExecutor = composeRuntimeToolExecutor(toolExecutor, rt)
	toolFilter = llmcontracts.ComposeRuntimeToolFilter(toolFilter, rt, runtimeToolPolicyOptions(isTaskFollowup, chatMode))

	sw := llmstream.NewStructuredWriterWithPublisher(execID, "", a.execRepo, ctx, 500*time.Millisecond, a.streamHub)
	defer sw.Stop()

	disableTools := !isTaskFollowup && chatMode != models.ChatModePlan && rt == nil
	skipDefaultTools := agentSkipDefaultTools(agentDef) || llmcontracts.RuntimeSkipDefaultTools(rt)
	resp, err := client.SendCompletions(ctx, message, &openaiclient.CompletionsOptions{
		Mailbox:             llmcontracts.MailboxFromContext(ctx),
		OnResponseBoundary:  sw.ResponseBoundary,
		ContinueFromHistory: llmcontracts.HistoryContinuationFromContext(ctx),
		Model:               agent.Model,
		ReasoningEffort:     configReasoningEffort(agent),
		ServiceTier:         agent.EffectiveServiceTier(),
		FirstPartyOpenAI:    true,
		Temperature:         agent.Temperature,
		ContextWindow:       agent.ContextWindow,
		MaxOutputTokens:     openAIAgenticOutputBudget,
		System:              systemPromptStr,
		DisableTools:        disableTools,
		WorkDir:             effectiveWorkDir,
		Attachments:         oaAttachments,
		ExtraTools:          extraTools,
		ToolExecutor:        toolExecutor,
		ToolFilter:          toolFilter,
		SkipDefaultTools:    skipDefaultTools,
		OnText: func(text string) {
			if isStreamingMarkerChunk(text) {
				llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventRawOutput, Text: text}, false)
				return
			}
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventTextDelta, Text: text}, false)
		},
		OnToolUse: func(name string, input json.RawMessage) {
			secondary := toolSecondaryInfo(name, input)
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventToolUse, ToolName: name, Secondary: secondary}, false)
		},
		OnToolResult: func(name string, output string, isError bool) {
			llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventToolResult, ToolName: name, Output: output, IsError: isError}, false)
		},
	})
	err = a.saveCompletionsHistory(ctx, execID, client, err)
	if err != nil {
		sw.Flush()
		err = errors.Join(err, sw.PersistenceError())
		return "", llmusage.FromTotal(0), fmt.Errorf("completions API: %w", err)
	}

	sw.Flush()

	output, outputErr := sw.Result()
	if outputErr != nil {
		return "", llmusage.FromTotal(0), outputErr
	}
	usage := llmusage.FromOpenAI(resp.InputTokens, resp.OutputTokens, resp.CachedInputTokens, resp.ReasoningTokens)
	applog.Debugf("[openai-adapter] CallCompletionsChatStreaming success output_len=%d tokens=%d tools=%d stop=%s", len(output), usage.TotalTokens, len(resp.ToolCalls), resp.StopReason)
	if isMaxTokensStopReason(resp.StopReason) {
		return output, usage, errMaxTokens
	}
	return output, usage, nil
}

func (a *Adapter) openAIRefreshFunc() llmoauth.RefreshFunc {
	return llmoauth.OpenAIRefreshFunc()
}

func (a *Adapter) ensureFreshOAuth(ctx context.Context, agent models.LLMConfig) (models.LLMConfig, error) {
	return a.oauthRecovery.EnsureFresh(ctx, agent, time.Hour, a.openAIRefreshFunc())
}

func (a *Adapter) recoverUnauthorized(ctx context.Context, agent models.LLMConfig, tokenUsed string) (models.LLMConfig, bool, error) {
	return a.oauthRecovery.RecoverUnauthorized(ctx, agent, tokenUsed, a.openAIRefreshFunc())
}

func (a *Adapter) newOAuthClient(ctx context.Context, agent models.LLMConfig) *openaiclient.Client {
	client := openaiclient.NewWithOAuthToken(agent.OAuthAccessToken, agent.OAuthRefreshToken, agent.OAuthExpiresAt, agent.OAuthAccountID)
	client.SetOAuthUnauthorizedHandler(func(ctx context.Context, tokenUsed string) (openaiclient.OAuthTokens, bool, error) {
		fresh, recovered, err := a.recoverUnauthorized(ctx, agent, tokenUsed)
		if err != nil || !recovered {
			return openaiclient.OAuthTokens{}, recovered, err
		}
		return openaiclient.OAuthTokens{AccessToken: fresh.OAuthAccessToken, RefreshToken: fresh.OAuthRefreshToken, ExpiresAt: fresh.OAuthExpiresAt, AccountID: fresh.OAuthAccountID}, true, nil
	})
	return client
}

func (a *Adapter) acquireResponsesTransportState(agent models.LLMConfig, scope string) (*openaiclient.ResponsesTransportState, func()) {
	key := strings.TrimSpace(agent.ID)
	if key == "" {
		key = strings.Join([]string{string(agent.Provider), string(agent.AuthMethod), agent.Name, agent.Model}, "|")
	}
	key += "|" + responsesTransportAuthIdentity(agent) + "|" + scope
	now := time.Now()
	a.transportMu.Lock()
	if a.transportStates == nil {
		a.transportStates = make(map[string]*responsesTransportEntry)
	}
	var evicted []*openaiclient.ResponsesTransportState
	for existingKey, entry := range a.transportStates {
		if entry.leases == 0 && now.Sub(entry.lastUsed) >= responsesTransportTTL {
			delete(a.transportStates, existingKey)
			evicted = append(evicted, entry.state)
		}
	}
	if entry, ok := a.transportStates[key]; ok {
		entry.lastUsed = now
		entry.leases++
		a.transportMu.Unlock()
		for _, stale := range evicted {
			stale.Close()
		}
		return entry.state, a.responsesTransportRelease(key, entry)
	}
	if len(a.transportStates) >= responsesTransportMax {
		oldestKey := ""
		var oldest *responsesTransportEntry
		for existingKey, entry := range a.transportStates {
			if entry.leases == 0 && (oldestKey == "" || entry.lastUsed.Before(oldest.lastUsed)) {
				oldestKey, oldest = existingKey, entry
			}
		}
		if oldestKey != "" {
			delete(a.transportStates, oldestKey)
			evicted = append(evicted, oldest.state)
		}
	}
	state := openaiclient.NewResponsesTransportState()
	entry := &responsesTransportEntry{state: state, lastUsed: now, leases: 1}
	a.transportStates[key] = entry
	a.transportMu.Unlock()
	for _, stale := range evicted {
		stale.Close()
	}
	return state, a.responsesTransportRelease(key, entry)
}

func (a *Adapter) responsesTransportRelease(key string, entry *responsesTransportEntry) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			now := time.Now()
			var stale *openaiclient.ResponsesTransportState
			a.transportMu.Lock()
			if entry.leases > 0 {
				entry.leases--
			}
			if current, ok := a.transportStates[key]; ok && current == entry && entry.leases == 0 &&
				(now.Sub(entry.lastUsed) >= responsesTransportTTL || len(a.transportStates) > responsesTransportMax) {
				delete(a.transportStates, key)
				stale = entry.state
			}
			a.transportMu.Unlock()
			if stale != nil {
				stale.Close()
			}
		})
	}
}

func responsesTransportAuthIdentity(agent models.LLMConfig) string {
	if agent.IsOpenAIOAuth() {
		if accountID := strings.TrimSpace(agent.OAuthAccountID); accountID != "" {
			return credentialFingerprint("oauth-account", accountID)
		}
		return credentialFingerprint("oauth-token", agent.OAuthAccessToken)
	}
	return credentialFingerprint("api-key", agent.APIKey)
}

func credentialFingerprint(kind, credential string) string {
	sum := sha256.Sum256([]byte(credential))
	return fmt.Sprintf("%s:%x", kind, sum[:8])
}

func (a *Adapter) getClient(ctx context.Context, agent models.LLMConfig, transportScope string) (*openaiclient.Client, func(), error) {
	releaseTransport := func() {}
	if agent.IsOpenAIAPIKey() {
		if strings.TrimSpace(agent.APIKey) == "" {
			return nil, releaseTransport, fmt.Errorf("OpenAI API key not configured for model %q", agent.Name)
		}
		client := openaiclient.NewWithAPIKey(agent.APIKey)
		releaseTransport = client.CloseResponsesTransport
		if transportScope != "" {
			state, release := a.acquireResponsesTransportState(agent, transportScope)
			client.SetResponsesTransportState(state)
			if strings.HasPrefix(transportScope, "compaction:") {
				// Summary attempts share a session only until their compact turn ends.
				context.AfterFunc(ctx, state.Close)
			}
			releaseTransport = release
		}
		return client, releaseTransport, nil
	}

	if agent.IsOpenAIOAuth() {
		if strings.TrimSpace(agent.OAuthAccessToken) == "" {
			return nil, releaseTransport, fmt.Errorf("OAuth not configured for model %q - click 'Connect with OAuth' on the Models page", agent.Name)
		}

		agent, err := a.ensureFreshOAuth(ctx, agent)
		if err != nil {
			applog.Infof("[openai-adapter] getClient token refresh failed for agent=%s: %v", agent.Name, err)
			return nil, releaseTransport, err
		}
		client := a.newOAuthClient(ctx, agent)
		releaseTransport = client.CloseResponsesTransport
		if transportScope != "" {
			state, release := a.acquireResponsesTransportState(agent, transportScope)
			client.SetResponsesTransportState(state)
			if strings.HasPrefix(transportScope, "compaction:") {
				context.AfterFunc(ctx, state.Close)
			}
			releaseTransport = release
		}
		return client, releaseTransport, nil
	}

	return nil, releaseTransport, fmt.Errorf("OpenAI model %q is configured with auth_method=%q; expected api_key or oauth", agent.Name, agent.AuthMethod)
}

func (a *Adapter) taskTransportScope(ctx context.Context, execID string) string {
	execID = strings.TrimSpace(execID)
	if execID == "" || a.execRepo == nil {
		return ""
	}
	execution, err := a.execRepo.GetByID(persistence.WithExecutionMetadata(ctx), execID)
	if err != nil {
		applog.Infof("[openai-adapter] resolve task transport scope exec=%s: %v", execID, err)
		return ""
	}
	if execution == nil || strings.TrimSpace(execution.TaskID) == "" {
		return ""
	}
	return "task:" + strings.TrimSpace(execution.TaskID)
}

func buildClientHistory(chatHistory []models.Execution) []openaiclient.Message {
	return buildHistory(chatHistory, false)
}
func buildPreparedHistory(chatHistory []models.Execution) []openaiclient.Message {
	return buildHistory(chatHistory, true)
}
func buildHistory(chatHistory []models.Execution, borrow bool) []openaiclient.Message {
	var messages []openaiclient.Message
	for _, exec := range chatHistory {
		if len(exec.RetainedUserMessage) > 0 {
			var item any
			if json.Unmarshal(exec.RetainedUserMessage, &item) == nil {
				prefix := historyMessageItems(messages)
				messages = []openaiclient.Message{{ResponsesInputItems: append(prefix, item)}}
				continue
			}
		}
		checkpoint := false
		for _, replay := range exec.ReplayMessages {
			items, err := responsesReplayItems(replay, borrow)
			if err == nil && len(items) > 0 {
				if replay.HasResponsesInput() {
					messages = nil
				}
				messages = append(messages, openaiclient.Message{ResponsesInputItems: items, ResponsesInputAppend: !replay.HasResponsesInput()})
				checkpoint = true
			} else if items := completionsReplayMessageInput(replay); len(items) > 0 {
				// Completions records contain this execution only; preserve the prefix.
				prefix := historyMessageItems(messages)
				messages = []openaiclient.Message{{ResponsesInputItems: append(prefix, items...)}}
				checkpoint = true
			} else if checkpoint {
				// Text continuations after the native checkpoint are newer history,
				// not part of the prefix replaced by that checkpoint.
				if replay.UserContent != "" {
					messages = append(messages, openaiclient.Message{Role: "user", Content: replay.UserContent})
				}
				if replay.AssistantContent != "" {
					messages = append(messages, openaiclient.Message{Role: "assistant", Content: replay.AssistantContent})
				}
			}
		}
		if checkpoint {
			continue
		}
		if exec.PromptSent != "" {
			messages = append(messages, openaiclient.Message{Role: "user", Content: exec.PromptSent})
		}
		if replay := llmprompt.ReplayAssistantContent(exec); replay != "" {
			messages = append(messages, openaiclient.Message{Role: "assistant", Content: replay})
		}
	}
	return messages
}

func nativeCompactionInputItems(ctx context.Context) []any {
	if items, ok := preparedhistory.TakeTransfer[[]any](ctx); ok {
		preparedhistory.ForgetState[[]any](ctx)
		return items
	}
	replay := llmcontracts.NativeCompactionStateFromContext(ctx)
	if !replay.HasTranscript() {
		preparedhistory.ForgetState[[]any](ctx)
		return nil
	}
	items, err := preparedhistory.TakeReplayState(ctx, replay, decodeNativeReplayInput)
	if err != nil {
		applog.Infof("[openai-adapter] ignoring invalid native compaction checkpoint: %v", err)
		return nil
	}
	return items
}

func recordOpenAINativeCompactionState(usage *llmcontracts.Usage, resp *openaiclient.AgenticResponse) {
	if usage != nil && resp != nil {
		usage.LastContextTokens = resp.LastContextTokens
		usage.ProviderSessionStateJSON = strings.TrimSpace(resp.AstraReasoningStateJSON)
	}
	if usage == nil || resp == nil || len(resp.CompactedInputItems) == 0 {
		return
	}
	prepared, err := requestjson.PrepareItems("input", resp.CompactedInputItems)
	if err != nil {
		applog.Infof("[openai-adapter] marshal native compaction checkpoint: %v", err)
		return
	}
	usage.NativeCompactionStateJSON = string(prepared.JSON())
	if usage.ProviderIDs == nil {
		usage.ProviderIDs = make(map[string]string)
	}
	usage.ProviderIDs["native_compaction_strategy"] = "openai_responses"
}

func restoreOpenAIAstraReasoningState(ctx context.Context, client *openaiclient.Client, model string) {
	if client == nil {
		return
	}
	raw := strings.TrimSpace(llmcontracts.ProviderSessionStateJSONFromContext(ctx))
	if raw == "" {
		return
	}
	if err := client.RestoreAstraReasoningState(model, raw); err != nil {
		applog.Infof("[openai-adapter] ignoring invalid Astra reasoning session state: %v", err)
	}
}

func convertAttachmentsContext(ctx context.Context, attachments []models.Attachment, model string) ([]*openaiclient.FileAttachment, error) {
	spec, _ := models.LookupModel(models.ProviderOpenAI, model)
	inputs, err := llmattachment.ModelInputsWithProfile(ctx, attachments, spec.ImageResizeProfile)
	if err != nil {
		return nil, err
	}
	out := make([]*openaiclient.FileAttachment, 0, len(inputs))
	for _, input := range inputs {
		out = append(out, &openaiclient.FileAttachment{FileName: input.Name, MediaType: input.MediaType, Data: input.Data})
	}
	return out, nil
}

func openAILocalSteeringCallback(ctx context.Context, model string) func(context.Context) (openaiclient.LocalSteeringInput, error) {
	callback := llmcontracts.LocalSteeringCallbackFromContext(ctx)
	if callback == nil {
		return nil
	}
	return func(callbackCtx context.Context) (openaiclient.LocalSteeringInput, error) {
		input, err := callback(callbackCtx)
		if err != nil {
			return openaiclient.LocalSteeringInput{}, err
		}
		return convertLocalSteeringInput(callbackCtx, input, model)
	}
}

func convertLocalSteeringInput(ctx context.Context, input llmcontracts.LocalSteeringInput, model string) (openaiclient.LocalSteeringInput, error) {
	attachments, err := convertAttachmentsContext(ctx, input.Attachments, model)
	if err != nil {
		return openaiclient.LocalSteeringInput{}, err
	}
	messages := make([]openaiclient.LocalSteeringMessage, 0, len(input.Messages))
	for _, message := range input.Messages {
		messageAttachments, convertErr := convertAttachmentsContext(ctx, message.Attachments, model)
		if convertErr != nil {
			return openaiclient.LocalSteeringInput{}, convertErr
		}
		messages = append(messages, openaiclient.LocalSteeringMessage{Text: message.Text, Attachments: messageAttachments})
	}
	return openaiclient.LocalSteeringInput{Text: input.Text, Attachments: attachments, Messages: messages, Commit: input.Commit}, nil
}

func openAISteeringToolRefresh(
	baseTools []openaiclient.ToolDefinition,
	baseExecutor func(context.Context, string, json.RawMessage) (string, bool, error),
	baseFilter func(string) bool,
	policy llmcontracts.RuntimeToolPolicyOptions,
	skipDefaultTools bool,
	enableAsync bool,
) func(context.Context) (openaiclient.AgenticToolSnapshot, error) {
	base := append([]openaiclient.ToolDefinition(nil), baseTools...)
	return func(callbackCtx context.Context) (openaiclient.AgenticToolSnapshot, error) {
		rt := llmcontracts.RuntimeToolsFromContext(callbackCtx)
		extraTools := append([]openaiclient.ToolDefinition(nil), base...)
		extraTools = append(extraTools, runtimeOpenAITools(rt, enableAsync)...)
		return openaiclient.AgenticToolSnapshot{
			ExtraTools:       extraTools,
			SkipDefaultTools: skipDefaultTools || llmcontracts.RuntimeSkipDefaultTools(rt),
			ToolExecutor:     composeRuntimeToolExecutor(baseExecutor, rt),
			ToolFilter:       llmcontracts.ComposeRuntimeToolFilter(baseFilter, rt, policy),
		}, nil
	}
}

func reasoningEffort(model, value string) string {
	effort := llmprompt.NormalizeReasoningEffortValue(value)
	if llmprompt.StringInSlice(effort, llmprompt.CodexSupportedReasoningEfforts(model)) {
		return effort
	}
	return llmprompt.CodexDefaultReasoningEffort(model)
}

func isStreamingMarkerChunk(text string) bool {
	return strings.Contains(text, "[Using tool:") ||
		strings.Contains(text, "[Tool ") ||
		strings.Contains(text, "[/Tool]")
}

func wrapAuthScopeError(agent models.LLMConfig, err error) error {
	if err == nil {
		return nil
	}
	if agent.IsOpenAIOAuth() && strings.Contains(strings.ToLower(err.Error()), "missing scopes:") {
		return fmt.Errorf("openai API call failed: OAuth token is valid but lacks required API scopes for /v1/responses (%w)", err)
	}
	return fmt.Errorf("openai API call: %w", err)
}

func toolSecondaryInfo(name string, input json.RawMessage) string {
	m, err := jsonview.ToolDisplayFields(input)
	if err != nil {
		return ""
	}
	switch name {
	case "read_file", "write_file", "edit_file":
		if fp, ok := m["file_path"].(string); ok {
			parts := strings.Split(fp, "/")
			return parts[len(parts)-1]
		}
	case "bash", "shell":
		if cmd, ok := m["command"].(string); ok {
			cmd = llmstream.TruncateToolSecondary(cmd, 320)
			return "$ " + cmd
		}
	case "grep_search":
		if p, ok := m["pattern"].(string); ok {
			return llmstream.TruncateToolSecondary(p, 140)
		}
	case "list_files":
		if p, ok := m["path"].(string); ok {
			return p
		}
		if p, ok := m["pattern"].(string); ok {
			return p
		}
	case "web_search", "web_search_preview", "web.run":
		if detail := webSearchSecondaryFromInput(m); detail != "" {
			return llmstream.TruncateToolSecondary(detail, 140)
		}
	}
	return ""
}

func webSearchSecondaryFromInput(m map[string]interface{}) string {
	getString := func(key string) string {
		v, _ := m[key].(string)
		return strings.TrimSpace(v)
	}

	query := getString("query")
	if query != "" {
		return query
	}
	firstOperation := func(key string) map[string]interface{} {
		items, _ := m[key].([]interface{})
		if len(items) == 0 {
			return nil
		}
		item, _ := items[0].(map[string]interface{})
		return item
	}
	for _, key := range []string{"search_query", "image_query"} {
		if item := firstOperation(key); item != nil {
			if value, _ := item["q"].(string); strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
	}
	if item := firstOperation("find"); item != nil {
		refID, _ := item["ref_id"].(string)
		findPattern, _ := item["pattern"].(string)
		if strings.TrimSpace(findPattern) != "" {
			return "'" + strings.TrimSpace(findPattern) + "' in " + strings.TrimSpace(refID)
		}
	}
	if item := firstOperation("open"); item != nil {
		if refID, _ := item["ref_id"].(string); strings.TrimSpace(refID) != "" {
			return strings.TrimSpace(refID)
		}
	}

	url := getString("url")
	pattern := getString("pattern")

	action := strings.ToLower(getString("action"))
	if action == "" {
		if actionMap, ok := m["action"].(map[string]interface{}); ok {
			if t, ok := actionMap["type"].(string); ok {
				action = strings.ToLower(strings.TrimSpace(t))
			}
		}
	}

	switch action {
	case "findinpage", "find_in_page":
		if pattern != "" && url != "" {
			return "'" + pattern + "' in " + url
		}
		if pattern != "" {
			return "'" + pattern + "'"
		}
		if url != "" {
			return url
		}
	case "openpage", "open_page":
		if url != "" {
			return url
		}
	}

	if pattern != "" && url != "" {
		return "'" + pattern + "' in " + url
	}
	if pattern != "" {
		return "'" + pattern + "'"
	}
	if url != "" {
		return url
	}
	return ""
}

func responsesReplayItems(replay models.ExecutionReplayMessage, borrow bool) ([]any, error) {
	items, _, err := replay.ResponsesReplay()
	if err != nil {
		return nil, err
	}
	out := make([]any, len(items))
	for i, raw := range items {
		var err error
		if borrow {
			out[i], err = jsonview.ToolOutput(raw)
		} else {
			err = json.Unmarshal(raw, &out[i])
		}
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func configReasoningEffort(agent models.LLMConfig) string {
	if _, ok := agent.DiscoveryEfforts(); ok {
		return agent.EffectiveEffort()
	}
	return reasoningEffort(agent.Model, agent.ReasoningEffort)
}
