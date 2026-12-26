package anthropic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/openvibely/openvibely/internal/llm/jsonview"
	"github.com/openvibely/openvibely/internal/llm/preparedhistory"
	"math"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	llmattachment "github.com/openvibely/openvibely/internal/llm/attachment"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmoauth "github.com/openvibely/openvibely/internal/llm/oauth"
	llmprompt "github.com/openvibely/openvibely/internal/llm/prompt"
	llmstream "github.com/openvibely/openvibely/internal/llm/stream"
	"github.com/openvibely/openvibely/internal/llm/tokenestimate"
	llmusage "github.com/openvibely/openvibely/internal/llm/usage"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/transcript"
	anthropicclient "github.com/openvibely/openvibely/pkg/anthropic_client"
	"github.com/openvibely/openvibely/pkg/executionenv"
	mcpclient "github.com/openvibely/openvibely/pkg/mcp_client"
)

const claudeCodeMaxOutputTokensEnv = "CLAUDE_CODE_MAX_OUTPUT_TOKENS"

type claudeCodeOutputBudget struct {
	Default    int
	UpperLimit int
}

func anthropicModelSupportsWebSearch(model string) bool {
	spec, ok := models.LookupModel(models.ProviderAnthropic, model)
	return ok && spec.SupportsWebSearch
}

func claudeCodeOutputBudgetForModel(model string) claudeCodeOutputBudget {
	if spec, ok := models.LookupModel(models.ProviderAnthropic, model); ok && spec.DefaultOutputTokens > 0 && spec.MaxOutputTokens > 0 {
		return claudeCodeOutputBudget{Default: spec.DefaultOutputTokens, UpperLimit: spec.MaxOutputTokens}
	}
	return claudeCodeOutputBudget{Default: 32000, UpperLimit: 128000}
}

func claudeCodeMaxOutputTokens(model string) int {
	budget := claudeCodeOutputBudgetForModel(model)
	parsed, ok := parseClaudeCodeMaxOutputTokensEnv(os.Getenv(claudeCodeMaxOutputTokensEnv), budget.UpperLimit)
	if !ok || parsed <= 0 {
		return budget.Default
	}
	if parsed > budget.UpperLimit {
		return budget.UpperLimit
	}
	return parsed
}

// OutputTokenBudget returns the exact max_tokens reservation used for an
// Anthropic request so shared context budgeting cannot admit input against a
// smaller, fictional output reserve.
func OutputTokenBudget(model string) int {
	return claudeCodeMaxOutputTokens(model)
}

func parseClaudeCodeMaxOutputTokensEnv(raw string, upperLimit int) (int, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, false
	}
	end := 0
	if raw[0] == '+' || raw[0] == '-' {
		end = 1
	}
	for end < len(raw) && raw[end] >= '0' && raw[end] <= '9' {
		end++
	}
	if end == 0 || (end == 1 && (raw[0] == '+' || raw[0] == '-')) {
		return 0, false
	}
	parsed, err := strconv.ParseInt(raw[:end], 10, 64)
	if err != nil {
		if strings.HasPrefix(raw[:end], "-") {
			return math.MinInt, true
		}
		return upperLimit, true
	}
	if parsed > int64(math.MaxInt) {
		return upperLimit, true
	}
	if parsed < int64(math.MinInt) {
		return math.MinInt, true
	}
	return int(parsed), true
}

func applyAgentToSystemPrompt(base string, agent *models.Agent) string {
	if agent == nil {
		return base
	}
	var parts []string
	if agent.SystemPrompt != "" {
		parts = append(parts, agent.SystemPrompt)
	}
	for _, skill := range agent.Skills {
		if skill.Content != "" {
			parts = append(parts, fmt.Sprintf("## Skill: %s\n\n%s", skill.Name, skill.Content))
		}
	}
	if base != "" {
		parts = append(parts, base)
	}
	return strings.Join(parts, "\n\n---\n\n")
}

// errMaxTokens is returned when a structured provider stop reason reports that
// the output-token budget was exhausted.
var errMaxTokens = llmcontracts.NewCategorizedError(
	llmcontracts.ErrorOutputTokenLimitReached,
	"Anthropic response",
	fmt.Errorf("response truncated: max_tokens limit reached (output budget exhausted before task completed)"),
)

// errRefusal is returned when Anthropic returns HTTP 200 with stop_reason=refusal.
var errRefusal = fmt.Errorf("model refused the request: Anthropic returned stop_reason=refusal")

// Adapter encapsulates Anthropic provider logic.
type Adapter struct {
	llmConfigRepo persistence.LLMConfigStore
	execRepo      persistence.ExecutionStore
	streamHub     llmstream.ExecutionStreamPublisher
	oauthRecovery *llmoauth.Manager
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
	case "web_search", "web_search_20250305", "web_search_20260209":
		return "WebSearch"
	case "web_fetch", "web_fetch_20250910", "web_fetch_20260209", "web_fetch_20260309":
		return "WebFetch"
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

func planModeAllowsReadOnlyTool(name string) bool {
	if llmcontracts.DefaultPlanModeAllowsReadOnlyTool(name) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "web_search_20250305", "web_search_20260209",
		"web_fetch", "web_fetch_20250910", "web_fetch_20260209", "web_fetch_20260309":
		return true
	default:
		return false
	}
}

func runtimeAnthropicTools(rt *llmcontracts.RuntimeTools) []anthropicclient.ToolDefinition {
	if rt == nil || len(rt.Definitions) == 0 {
		return nil
	}
	out := make([]anthropicclient.ToolDefinition, 0, len(rt.Definitions))
	for _, def := range rt.Definitions {
		name := strings.TrimSpace(def.Name)
		if name == "" {
			continue
		}
		out = append(out, anthropicclient.ToolDefinition{
			Name:        anthropicRuntimeToolWireName(name),
			Description: strings.TrimSpace(def.Description),
			InputSchema: def.Parameters,
			Schema:      def.Schema,
		})
	}
	return out
}

func anthropicRuntimeToolWireName(name string) string {
	trimmed := strings.TrimSpace(name)
	if strings.EqualFold(trimmed, "skills_list") {
		return "skill_list"
	}
	return trimmed
}

func anthropicRuntimeToolCanonicalName(name string) string {
	if strings.EqualFold(strings.TrimSpace(name), "skill_list") {
		return "skills_list"
	}
	return name
}

func composeRuntimeToolExecutor(base func(context.Context, string, json.RawMessage) (string, bool, error), rt *llmcontracts.RuntimeTools) func(context.Context, string, json.RawMessage) (string, bool, error) {
	if rt == nil || rt.Executor == nil {
		return base
	}
	return func(ctx context.Context, name string, input json.RawMessage) (string, bool, error) {
		canonicalName := anthropicRuntimeToolCanonicalName(name)
		if output, handled, isError, err := rt.Executor(ctx, canonicalName, input); handled || err != nil {
			return output, isError, err
		}
		if base == nil {
			return "", true, fmt.Errorf("tool %q is not available", canonicalName)
		}
		return base(ctx, canonicalName, input)
	}
}

func runtimeToolPolicyOptions(isTaskFollowup bool, chatMode models.ChatMode) llmcontracts.RuntimeToolPolicyOptions {
	return llmcontracts.RuntimeToolPolicyOptions{
		IsTaskFollowup:     isTaskFollowup,
		ChatMode:           chatMode,
		CanonicalName:      anthropicRuntimeToolCanonicalName,
		AllowsReadOnlyTool: planModeAllowsReadOnlyTool,
	}
}

func composeTaskRuntimeToolFilter(base func(string) bool, rt *llmcontracts.RuntimeTools) func(string) bool {
	return llmcontracts.ComposeRuntimeToolFilter(base, rt, runtimeToolPolicyOptions(true, models.ChatModeOrchestrate))
}

func appendToolModeSystemPrompt(base string, rt *llmcontracts.RuntimeTools, chatMode models.ChatMode, isTaskFollowup bool) string {
	if chatMode != models.ChatModeOrchestrate || isTaskFollowup {
		return base
	}
	return llmprompt.ApplyChatActionToolMode(base, rt.DefinitionNames())
}

func shouldSkipDefaultToolsForChatMode(isTaskFollowup bool, chatMode models.ChatMode, rt *llmcontracts.RuntimeTools) bool {
	// In orchestrate chat with runtime action tools, advertise only runtime tools.
	// Local coding tools are blocked by filter in this mode, so exposing them
	// causes pointless "tool not allowed" turns.
	return !isTaskFollowup && chatMode == models.ChatModeOrchestrate && rt != nil && len(rt.Definitions) > 0
}

func resolveChatToolPolicy(isTaskFollowup bool, chatMode models.ChatMode, rt *llmcontracts.RuntimeTools) (disableTools bool, skipDefaultTools bool) {
	skipDefaultTools = shouldSkipDefaultToolsForChatMode(isTaskFollowup, chatMode, rt)
	disableTools = !isTaskFollowup && chatMode != models.ChatModePlan && rt == nil
	return disableTools, skipDefaultTools
}

func buildAnthropicRuntime(ctx context.Context, workDir string, agentDef *models.Agent) ([]anthropicclient.ToolDefinition, func(context.Context, string, json.RawMessage) (string, bool, error), func(string) bool, func()) {
	cleanup := func() {}
	if agentDef == nil || len(agentDef.MCPServers) == 0 {
		execFn := func(ctx context.Context, name string, input json.RawMessage) (string, bool, error) {
			out, err := anthropicclient.ExecuteTool(ctx, workDir, name, input)
			return out, err != nil, err
		}
		filterFn := func(name string) bool {
			return agentAllowsBuiltInTool(agentDef, name)
		}
		return nil, execFn, filterFn, cleanup
	}

	manager, err := mcpclient.NewMCPManager(ctx, agentDef.MCPServers, workDir)
	if err != nil {
		applog.Infof("[anthropic] MCP manager init failed: %v", err)
		execFn := func(ctx context.Context, name string, input json.RawMessage) (string, bool, error) {
			out, err := anthropicclient.ExecuteTool(ctx, workDir, name, input)
			return out, err != nil, err
		}
		filterFn := func(name string) bool {
			return agentAllowsBuiltInTool(agentDef, name)
		}
		return nil, execFn, filterFn, cleanup
	}
	cleanup = func() { manager.Close() }

	execFn := func(ctx context.Context, name string, input json.RawMessage) (string, bool, error) {
		if manager.IsMCPTool(name) {
			var args map[string]interface{}
			if len(input) > 0 {
				_ = json.Unmarshal(input, &args)
			}
			out, isErr, err := manager.ExecuteTool(ctx, name, args)
			return out, isErr, err
		}
		out, err := anthropicclient.ExecuteTool(ctx, workDir, name, input)
		return out, err != nil, err
	}
	filterFn := func(name string) bool {
		if manager.IsMCPTool(name) {
			return true
		}
		return agentAllowsBuiltInTool(agentDef, name)
	}
	return manager.ToolDefinitions(), execFn, filterFn, cleanup
}

// New creates a new Anthropic adapter.
func New(llmConfigRepo persistence.LLMConfigStore, execRepo persistence.ExecutionStore, streamHub llmstream.ExecutionStreamPublisher) *Adapter {
	return &Adapter{
		llmConfigRepo: llmConfigRepo,
		execRepo:      execRepo,
		streamHub:     streamHub,
		oauthRecovery: llmoauth.NewManager(llmConfigRepo),
	}
}

func anthropicAgentResult(output, textOnly string, usage llmcontracts.Usage, err error) llmcontracts.AgentResult {
	res := llmcontracts.AgentResult{
		Output:                    output,
		TextOnlyOutput:            textOnly,
		Usage:                     usage,
		StopReason:                stopReasonIfMaxTokens(err),
		NativeCompactionSummary:   usage.ProviderIDs["native_compaction_summary"],
		NativeCompactionStrategy:  usage.ProviderIDs["native_compaction_strategy"],
		NativeCompactionStateJSON: usage.NativeCompactionStateJSON,
	}
	if strings.TrimSpace(res.NativeCompactionSummary) != "" || strings.TrimSpace(res.NativeCompactionStateJSON) != "" {
		res.Compacted = true
	}
	return res
}

type conversationReplayKey struct{}
type replaySaverKey struct{}

func replaySaver(ctx context.Context) func(context.Context, []anthropicclient.Message, int) error {
	saver, _ := ctx.Value(replaySaverKey{}).(func(context.Context, []anthropicclient.Message, int) error)
	return saver
}

func recordConversationReplay(ctx context.Context) func([]anthropicclient.Message) {
	return func(messages []anthropicclient.Message) {
		if target, ok := ctx.Value(conversationReplayKey{}).(*[]anthropicclient.Message); ok {
			*target = messages
		}
	}
}

type recoveryMessagesKey struct{}

func recoveryMessages(ctx context.Context) []anthropicclient.Message {
	messages, _ := ctx.Value(recoveryMessagesKey{}).([]anthropicclient.Message)
	return messages
}

// Call handles Anthropic LLM requests.
func (a *Adapter) Call(ctx context.Context, req llmcontracts.AgentRequest, workDir string, w *llmstream.Writer) (result llmcontracts.AgentResult, callErr error) {
	agent := req.Agent
	var replayMessages []anthropicclient.Message
	ctx = context.WithValue(ctx, conversationReplayKey{}, &replayMessages)
	ctx = llmcontracts.WithNativeCompactionState(ctx, req.NativeState())
	if req.SummaryInput != nil {
		messages := make([]anthropicclient.Message, 0, len(req.SummaryInput)+1)
		for _, raw := range req.SummaryInput {
			message, err := anthropicclient.DecodeReplayMessage(raw)
			if err != nil {
				return result, fmt.Errorf("decode summary history: %w", err)
			}
			messages = append(messages, message)
		}
		messages = append(messages, anthropicclient.Message{Role: "user", Content: req.Message})
		ctx = context.WithValue(ctx, recoveryMessagesKey{}, messages)
	}
	if llmcontracts.HistoryContinuationFromContext(ctx) {
		messages := preparedhistory.Take(ctx, req.ChatHistory, buildRecoveryHistory)
		// Service-side compaction stores its final summary as execution output.
		// Claude reintroduces that summary as user context, not an assistant
		// prefill (which Claude 4.6+ rejects). Keep ordinary history unchanged.
		if n := len(messages); n > 0 && messages[n-1].Role == "assistant" {
			summary := messages[n-1].Content
			messages = appendMergedMessage(messages[:n-1], "user", summary)
		}
		ctx = context.WithValue(ctx, recoveryMessagesKey{}, messages)
	}

	// API paths only (OAuth or API key).
	if !agent.IsOAuth() && !agent.IsAnthropicAPIKey() {
		return llmcontracts.AgentResult{}, fmt.Errorf("anthropic adapter requires OAuth or API key auth method")
	}

	// Apply agent definition: inject system prompt + skill content into chat context
	if req.AgentDefinition != nil {
		req.ChatSystemContext = applyAgentToSystemPrompt(req.ChatSystemContext, req.AgentDefinition)
		req.ProjectInstructions = applyAgentToSystemPrompt(req.ProjectInstructions, req.AgentDefinition)
		if req.AgentDefinition.Model != "" && req.AgentDefinition.Model != "inherit" {
			agent.Model = req.AgentDefinition.Model
			req.Agent = agent
		}
	}

	if spec, ok := agent.ModelSpec(); ok {
		agent.Model = spec.ID
		req.Agent = agent
	} else {
		return llmcontracts.AgentResult{}, fmt.Errorf("Anthropic model %q is no longer supported; select a supported model", agent.Model)
	}

	if a.execRepo != nil && req.ExecID != "" && !req.RawDirectPrompt && !req.LifecycleHookCall {
		// Store the actual environment for this execution, not the environment
		// of a future client rebuilding its history.
		environment := executionenv.Context(workDir)
		recorder, err := transcript.OpenExchangeRecorder(ctx, a.execRepo, models.ConversationOwner{ExecutionID: req.ExecID}, llmcontracts.HistoryContinuationFromContext(ctx))
		if err != nil {
			return result, err
		}
		envJSON, _ := json.Marshal(environment)
		header := transcript.ReplayHeader{Format: "envelope", ItemsKey: "messages", Envelope: map[string]json.RawMessage{"anthropic_execution_environment": envJSON}, UserContent: req.Message}
		ctx = context.WithValue(ctx, replaySaverKey{}, func(saveCtx context.Context, messages []anthropicclient.Message, firstChanged int) error {
			replayMessages = messages
			err := recorder.SaveChanged(saveCtx, header, transcript.Values(messages), firstChanged)
			return err
		})
		defer func() {
			if len(replayMessages) == 0 {
				replayMessages = []anthropicclient.Message{{Role: "user", Content: req.Message}, {Role: "assistant", Content: result.TextOnlyOutput}}
			}
			header.AssistantContent = result.TextOnlyOutput
			err := recorder.Save(context.WithoutCancel(ctx), header, transcript.Values(replayMessages))
			if err != nil {
				callErr = errors.Join(callErr, fmt.Errorf("persist Anthropic execution environment: %w", err))
			}
		}()
	}

	extraTools, toolExecutor, toolFilter, cleanupRuntime := buildAnthropicRuntime(ctx, workDir, req.AgentDefinition)
	defer cleanupRuntime()
	agentSkipDefaults := agentSkipDefaultTools(req.AgentDefinition)

	switch req.Operation {
	case llmcontracts.OperationTask:
		output, textOnly, usage, err := a.callStreaming(ctx, req.Message, req.Attachments, agent, req.ExecID, workDir, req.ProjectInstructions, extraTools, toolExecutor, toolFilter, agentSkipDefaults)
		return anthropicAgentResult(output, textOnly, usage, err), err
	case llmcontracts.OperationStreaming:
		if req.Followup || req.ChatHistory != nil || req.ChatMode == models.ChatModeOrchestrate || req.ChatMode == models.ChatModePlan {
			output, textOnly, usage, err := a.callChatStreaming(ctx, req.Message, req.Attachments, agent, req.ExecID, req.ChatHistory, req.ChatSystemContext, req.Followup, req.ChatMode, workDir, extraTools, toolExecutor, toolFilter, agentSkipDefaults)
			return anthropicAgentResult(output, textOnly, usage, err), err
		}
		output, textOnly, usage, err := a.callStreaming(ctx, req.Message, req.Attachments, agent, req.ExecID, workDir, req.ProjectInstructions, extraTools, toolExecutor, toolFilter, agentSkipDefaults)
		return anthropicAgentResult(output, textOnly, usage, err), err
	case llmcontracts.OperationDirect:
		rt := llmcontracts.RuntimeToolsFromContext(ctx)
		extraTools = append(extraTools, runtimeAnthropicTools(rt)...)
		toolExecutor = composeRuntimeToolExecutor(toolExecutor, rt)
		toolFilter = llmcontracts.ComposeRuntimeToolFilter(toolFilter, rt, runtimeToolPolicyOptions(false, models.ChatModeOrchestrate))
		if rt != nil && len(rt.Definitions) > 0 {
			req.DisableTools = false
		}
		skipDefaultTools := agentSkipDefaultTools(req.AgentDefinition) || llmcontracts.RuntimeSkipDefaultTools(rt)
		output, usage, err := a.callDirect(ctx, req.Message, req.Attachments, agent, workDir, req.ProjectInstructions, extraTools, toolExecutor, toolFilter, req.DisableTools, skipDefaultTools, req.RawDirectPrompt, req.LifecycleHookCall)
		return anthropicAgentResult(output, output, usage, err), err
	default:
		return llmcontracts.AgentResult{}, fmt.Errorf("unsupported operation: %s", req.Operation)
	}
}

// callDirect calls the Anthropic API using OAuth tokens.
func (a *Adapter) callDirect(ctx context.Context, prompt string, attachments []models.Attachment, agent models.LLMConfig, workDir string, projectInstructions string, extraTools []anthropicclient.ToolDefinition, toolExecutor func(context.Context, string, json.RawMessage) (string, bool, error), toolFilter func(string) bool, disableTools bool, skipDefaultTools bool, rawDirectPrompt bool, lifecycleHookCall bool) (string, llmcontracts.Usage, error) {
	maxTokens := OutputTokenBudgetForConfig(agent)
	spec, _ := agent.ModelSpec()
	applog.Infof("[anthropic] callDirect model=%s max_tokens=%d workDir=%s attachments=%d disable_tools=%v", agent.Model, maxTokens, workDir, len(attachments), disableTools)

	client, err := a.getClient(ctx, agent)
	if err != nil {
		return "", llmusage.FromTotal(0), err
	}

	mcAttachments, err := convertAttachmentsContext(ctx, attachments, agent.Model)
	if err != nil {
		return "", llmusage.FromTotal(0), fmt.Errorf("convert attachments: %w", err)
	}

	fullPrompt := prompt
	systemPrompt := ""
	webSearchEnabled := false
	switch {
	case rawDirectPrompt:
		// Message is already fully composed; send it untouched.
	case lifecycleHookCall:
		// Lifecycle hooks return structured JSON; they do not edit files, run
		// builds, or browse. Keep the hook agent's own prompt so its identity
		// and rules survive, but drop the shared coding-agent system prompt
		// and provider web tools.
		systemPrompt = projectInstructions
	default:
		systemPrompt = llmprompt.BuildAnthropicAgentSystemPrompt(agent.Model, projectInstructions, workDir)
		webSearchEnabled = anthropicConfigSupportsWebSearch(agent)
	}
	if preserved, ok := llmcontracts.SummarySystemPromptFromContext(ctx); ok {
		systemPrompt = preserved
	}

	compactionSummary := ""
	opts := &anthropicclient.AgenticOptions{
		OnText:                    llmcontracts.TextStreamFromContext(ctx),
		Model:                     agent.Model,
		ContextWindow:             agent.ContextWindow,
		MaxTokens:                 maxTokens,
		Effort:                    agent.EffectiveEffort(),
		ModelCapabilities:         &spec,
		ServiceTier:               agent.EffectiveServiceTier(),
		System:                    systemPrompt,
		WorkDir:                   workDir,
		Attachments:               mcAttachments,
		OmitExecutionEnvironment:  rawDirectPrompt || lifecycleHookCall,
		DisableTools:              disableTools,
		SkipDefaultTools:          skipDefaultTools,
		AutoCompaction:            !agent.DisableNativeCompaction && spec.SupportsNativeCompaction,
		ForceNativeCompaction:     agent.ForceNativeCompaction,
		NativeCompactionStateJSON: llmcontracts.NativeCompactionStateFromContext(ctx).TranscriptJSON,
		NativeCompactionStateRows: llmcontracts.NativeCompactionStateFromContext(ctx).Rows,
		CompactionTokenThreshold:  agent.CompactionThreshold,
		WebSearchEnabled:          webSearchEnabled,
		ExtraTools:                extraTools,
		ToolExecutor:              toolExecutor,
		ToolFilter:                toolFilter,
		Mailbox:                   llmcontracts.MailboxFromContext(ctx),
		OnToolBoundarySteering:    llmcontracts.SteeringCallbackFromContext(ctx),
		OnReplayChanged:           replaySaver(ctx),
		OnReplay:                  recordConversationReplay(ctx),
		RecoveryMessages:          recoveryMessages(ctx),
		OnCompaction: func(summary string) {
			compactionSummary = strings.TrimSpace(summary)
			applog.Infof("[anthropic] callDirect context compacted, summary_len=%d", len(summary))
		},
	}
	resp, err := client.SendAgentic(ctx, fullPrompt, opts)
	if err != nil {
		applog.Infof("[anthropic] callDirect error: %v", err)
		return "", anthropicContextUsage(resp), fmt.Errorf("anthropicclient agentic call: %w", err)
	}

	usage := anthropicContextUsage(resp)
	if compactionSummary != "" || usage.NativeCompactionStateJSON != "" {
		usage.ProviderIDs = map[string]string{"native_compaction_strategy": "anthropic_context_management"}
		if compactionSummary != "" {
			usage.ProviderIDs["native_compaction_summary"] = compactionSummary
		}
	}
	applog.Infof("[anthropic] callDirect success model=%s input=%d output=%d tools=%d stop=%s compacted=%v", resp.Model, resp.InputTokens, resp.OutputTokens, len(resp.ToolCalls), resp.StopReason, resp.Compacted)
	if resp.StopReason == "max_tokens" {
		return resp.Text, usage, errMaxTokens
	}
	if resp.StopReason == "refusal" {
		return resp.Text, usage, errRefusal
	}
	return resp.Text, usage, nil
}

// callChatStreaming calls the Anthropic API with streaming for chat/followup.
func (a *Adapter) callChatStreaming(ctx context.Context, message string, attachments []models.Attachment, agent models.LLMConfig, execID string, chatHistory []models.Execution, chatSystemContext string, isTaskFollowup bool, chatMode models.ChatMode, workDir string, extraTools []anthropicclient.ToolDefinition, toolExecutor func(context.Context, string, json.RawMessage) (string, bool, error), toolFilter func(string) bool, agentSkipDefaults bool) (string, string, llmcontracts.Usage, error) {
	maxTokens := OutputTokenBudgetForConfig(agent)
	spec, _ := agent.ModelSpec()
	applog.Infof("[anthropic] callChatStreaming model=%s max_tokens=%d history=%d exec=%s isTaskFollowup=%v workDir=%s attachments=%d", agent.Model, maxTokens, len(chatHistory), execID, isTaskFollowup, workDir, len(attachments))

	client, err := a.getClient(ctx, agent)
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}

	rt := llmcontracts.RuntimeToolsFromContext(ctx)
	systemPromptStr := llmprompt.BuildAnthropicChatSystemPrompt(agent.Model, isTaskFollowup, chatMode, chatSystemContext, false)
	systemPromptStr = appendToolModeSystemPrompt(systemPromptStr, rt, chatMode, isTaskFollowup)
	client.History = append(client.History, preparedhistory.Take(ctx, chatHistory, buildClientHistory)...)

	mcAttachments, err := convertAttachmentsContext(ctx, attachments, agent.Model)
	if err != nil {
		return "", "", llmusage.FromTotal(0), fmt.Errorf("convert attachments: %w", err)
	}

	sw := llmstream.NewStructuredWriterWithPublisher(execID, "", a.execRepo, ctx, 500*time.Millisecond, a.streamHub)
	defer sw.Stop()

	extraTools = append(extraTools, runtimeAnthropicTools(rt)...)
	toolExecutor = composeRuntimeToolExecutor(toolExecutor, rt)
	toolFilter = llmcontracts.ComposeRuntimeToolFilter(toolFilter, rt, runtimeToolPolicyOptions(isTaskFollowup, chatMode))
	disableTools, skipDefaultTools := resolveChatToolPolicy(isTaskFollowup, chatMode, rt)
	skipDefaultTools = skipDefaultTools || agentSkipDefaults || llmcontracts.RuntimeSkipDefaultTools(rt)
	chatInThinking := false
	compactionSummary := ""
	opts := &anthropicclient.AgenticOptions{
		Model:                     agent.Model,
		ContextWindow:             agent.ContextWindow,
		MaxTokens:                 maxTokens,
		Effort:                    agent.EffectiveEffort(),
		ModelCapabilities:         &spec,
		ServiceTier:               agent.EffectiveServiceTier(),
		EnableThinking:            agent.DiscoveryMetadata() == nil || agent.DiscoveryMetadata().SupportsThinking == nil || *agent.DiscoveryMetadata().SupportsThinking,
		DisableTools:              disableTools,
		SkipDefaultTools:          skipDefaultTools,
		System:                    systemPromptStr,
		WorkDir:                   workDir,
		Attachments:               mcAttachments,
		AutoCompaction:            !agent.DisableNativeCompaction && spec.SupportsNativeCompaction,
		ForceNativeCompaction:     agent.ForceNativeCompaction,
		NativeCompactionStateJSON: llmcontracts.NativeCompactionStateFromContext(ctx).TranscriptJSON,
		NativeCompactionStateRows: llmcontracts.NativeCompactionStateFromContext(ctx).Rows,
		CompactionTokenThreshold:  agent.CompactionThreshold,
		WebSearchEnabled:          anthropicConfigSupportsWebSearch(agent),
		ExtraTools:                extraTools, ToolExecutor: toolExecutor,
		ToolFilter:             toolFilter,
		Mailbox:                llmcontracts.MailboxFromContext(ctx),
		OnResponseBoundary:     sw.ResponseBoundary,
		OnToolBoundarySteering: llmcontracts.SteeringCallbackFromContext(ctx),
		OnReplayChanged:        replaySaver(ctx),
		OnReplay:               recordConversationReplay(ctx),
		RecoveryMessages:       recoveryMessages(ctx),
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
		OnCompactionProgress: llmstream.CompactionReporter(sw, &chatInThinking),
		OnCompaction: func(summary string) {
			compactionSummary = strings.TrimSpace(summary)
			applog.Infof("[anthropic] callChatStreaming context compacted, summary_len=%d", len(summary))
		}}

	resp, err := client.SendAgentic(ctx, message, opts)
	if err != nil {
		sw.Flush()
		err = errors.Join(err, sw.PersistenceError())
		applog.Infof("[anthropic] callChatStreaming error: %v", err)
		return "", "", anthropicContextUsage(resp), fmt.Errorf("anthropicclient agentic chat streaming call: %w", err)
	}

	sw.Flush()

	output, outputErr := sw.Result()
	if outputErr != nil {
		return "", "", llmusage.FromTotal(0), outputErr
	}
	textOnly := sw.TextString()
	usage := anthropicContextUsage(resp)
	if compactionSummary != "" || usage.NativeCompactionStateJSON != "" {
		usage.ProviderIDs = map[string]string{"native_compaction_strategy": "anthropic_context_management"}
		if compactionSummary != "" {
			usage.ProviderIDs["native_compaction_summary"] = compactionSummary
		}
	}
	applog.Infof("[anthropic] callChatStreaming success output_len=%d tokens=%d tools=%d stop=%s compacted=%v", len(output), usage.TotalTokens, len(resp.ToolCalls), resp.StopReason, resp.Compacted)
	if resp.StopReason == "max_tokens" {
		return output, textOnly, usage, errMaxTokens
	}
	if resp.StopReason == "refusal" {
		return output, textOnly, usage, errRefusal
	}
	return output, textOnly, usage, nil
}

// callStreaming calls the Anthropic API with streaming.
func (a *Adapter) callStreaming(ctx context.Context, prompt string, attachments []models.Attachment, agent models.LLMConfig, execID string, workDir string, projectInstructions string, extraTools []anthropicclient.ToolDefinition, toolExecutor func(context.Context, string, json.RawMessage) (string, bool, error), toolFilter func(string) bool, agentSkipDefaults bool) (string, string, llmcontracts.Usage, error) {
	maxTokens := OutputTokenBudgetForConfig(agent)
	spec, _ := agent.ModelSpec()
	applog.Infof("[anthropic] callStreaming model=%s max_tokens=%d exec=%s workDir=%s attachments=%d", agent.Model, maxTokens, execID, workDir, len(attachments))

	client, err := a.getClient(ctx, agent)
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}

	rt := llmcontracts.RuntimeToolsFromContext(ctx)
	fullPrompt := prompt
	mcAttachments, err := convertAttachmentsContext(ctx, attachments, agent.Model)
	if err != nil {
		return "", "", llmusage.FromTotal(0), fmt.Errorf("convert attachments: %w", err)
	}

	sw := llmstream.NewStructuredWriterWithPublisher(execID, "", a.execRepo, ctx, 500*time.Millisecond, a.streamHub)
	defer sw.Stop()

	extraTools = append(extraTools, runtimeAnthropicTools(rt)...)
	toolExecutor = composeRuntimeToolExecutor(toolExecutor, rt)
	toolFilter = composeTaskRuntimeToolFilter(toolFilter, rt)
	skipDefaultTools := agentSkipDefaults || llmcontracts.RuntimeSkipDefaultTools(rt)

	inThinking := false
	compactionSummary := ""
	opts := &anthropicclient.AgenticOptions{
		Model:                     agent.Model,
		ContextWindow:             agent.ContextWindow,
		MaxTokens:                 maxTokens,
		Effort:                    agent.EffectiveEffort(),
		ModelCapabilities:         &spec,
		ServiceTier:               agent.EffectiveServiceTier(),
		EnableThinking:            agent.DiscoveryMetadata() == nil || agent.DiscoveryMetadata().SupportsThinking == nil || *agent.DiscoveryMetadata().SupportsThinking,
		SkipDefaultTools:          skipDefaultTools,
		System:                    llmprompt.BuildAnthropicAgentSystemPrompt(agent.Model, projectInstructions, workDir) + llmprompt.BuildTaskStatusInstructions(),
		WorkDir:                   workDir,
		Attachments:               mcAttachments,
		AutoCompaction:            !agent.DisableNativeCompaction && spec.SupportsNativeCompaction,
		ForceNativeCompaction:     agent.ForceNativeCompaction,
		NativeCompactionStateJSON: llmcontracts.NativeCompactionStateFromContext(ctx).TranscriptJSON,
		NativeCompactionStateRows: llmcontracts.NativeCompactionStateFromContext(ctx).Rows,
		CompactionTokenThreshold:  agent.CompactionThreshold,
		WebSearchEnabled:          anthropicConfigSupportsWebSearch(agent),
		ExtraTools:                extraTools, ToolExecutor: toolExecutor,
		ToolFilter:             toolFilter,
		Mailbox:                llmcontracts.MailboxFromContext(ctx),
		OnResponseBoundary:     sw.ResponseBoundary,
		OnToolBoundarySteering: llmcontracts.SteeringCallbackFromContext(ctx),
		OnReplayChanged:        replaySaver(ctx),
		OnReplay:               recordConversationReplay(ctx),
		RecoveryMessages:       recoveryMessages(ctx),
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
		OnCompactionProgress: llmstream.CompactionReporter(sw, &inThinking),
		OnCompaction: func(summary string) {
			compactionSummary = strings.TrimSpace(summary)
			applog.Infof("[anthropic] callStreaming context compacted, summary_len=%d", len(summary))
		},
	}

	resp, err := client.SendAgentic(ctx, fullPrompt, opts)
	if err != nil {
		sw.Flush()
		err = errors.Join(err, sw.PersistenceError())
		applog.Infof("[anthropic] callStreaming error: %v", err)
		return "", "", anthropicContextUsage(resp), fmt.Errorf("anthropicclient agentic streaming call: %w", err)
	}

	sw.Flush()

	output, outputErr := sw.Result()
	if outputErr != nil {
		return "", "", llmusage.FromTotal(0), outputErr
	}
	textOnly := sw.TextString()
	usage := anthropicContextUsage(resp)
	if compactionSummary != "" || usage.NativeCompactionStateJSON != "" {
		usage.ProviderIDs = map[string]string{"native_compaction_strategy": "anthropic_context_management"}
		if compactionSummary != "" {
			usage.ProviderIDs["native_compaction_summary"] = compactionSummary
		}
	}
	applog.Infof("[anthropic] callStreaming success output_len=%d tokens=%d tools=%d stop=%s compacted=%v", len(output), usage.TotalTokens, len(resp.ToolCalls), resp.StopReason, resp.Compacted)
	if resp.StopReason == "max_tokens" {
		return output, textOnly, usage, errMaxTokens
	}
	if resp.StopReason == "refusal" {
		return output, textOnly, usage, errRefusal
	}
	return output, textOnly, usage, nil
}

func (a *Adapter) anthropicRefreshFunc() llmoauth.RefreshFunc {
	return llmoauth.AnthropicRefreshFunc()
}

func (a *Adapter) ensureFreshOAuth(ctx context.Context, agent models.LLMConfig) (models.LLMConfig, error) {
	return a.oauthRecovery.EnsureFresh(ctx, agent, time.Hour, a.anthropicRefreshFunc())
}

func (a *Adapter) recoverUnauthorized(ctx context.Context, agent models.LLMConfig, tokenUsed string) (models.LLMConfig, bool, error) {
	return a.oauthRecovery.RecoverUnauthorized(ctx, agent, tokenUsed, a.anthropicRefreshFunc())
}

func (a *Adapter) newOAuthClient(ctx context.Context, agent models.LLMConfig) *anthropicclient.Client {
	client := anthropicclient.NewWithOAuthToken(agent.OAuthAccessToken, agent.OAuthRefreshToken, agent.OAuthExpiresAt)
	client.SetOAuthUnauthorizedHandler(func(ctx context.Context, tokenUsed string) (anthropicclient.OAuthTokens, bool, error) {
		fresh, recovered, err := a.recoverUnauthorized(ctx, agent, tokenUsed)
		if err != nil || !recovered {
			return anthropicclient.OAuthTokens{}, recovered, err
		}
		return anthropicclient.OAuthTokens{AccessToken: fresh.OAuthAccessToken, RefreshToken: fresh.OAuthRefreshToken, ExpiresAt: fresh.OAuthExpiresAt}, true, nil
	})
	return client
}

// getClient creates an anthropicclient.Client from API key or OAuth tokens.
func (a *Adapter) getClient(ctx context.Context, agent models.LLMConfig) (*anthropicclient.Client, error) {
	if agent.IsAnthropicAPIKey() {
		if strings.TrimSpace(agent.APIKey) == "" {
			return nil, fmt.Errorf("Anthropic API key not configured for model %q", agent.Name)
		}
		return anthropicclient.NewWithAPIKey(agent.APIKey), nil
	}

	if agent.OAuthAccessToken == "" {
		return nil, fmt.Errorf("OAuth not configured for model %q - click 'Connect with OAuth' on the Models page", agent.Name)
	}

	agent, err := a.ensureFreshOAuth(ctx, agent)
	if err != nil {
		applog.Infof("[anthropic] getClient token refresh failed for agent=%s: %v", agent.Name, err)
		return nil, err
	}

	return a.newOAuthClient(ctx, agent), nil
}

func anthropicContextUsage(resp *anthropicclient.AgenticResponse) llmcontracts.Usage {
	if resp == nil {
		return llmcontracts.Usage{}
	}
	usage := llmusage.FromAnthropic(resp.InputTokens, resp.OutputTokens, resp.CacheCreationInputTokens, resp.CacheReadInputTokens)
	usage.LastContextTokens = resp.LastContextTokens
	usage.NativeCompactionStateJSON = resp.NativeCompactionStateJSON
	return usage
}

func buildClientHistory(chatHistory []models.Execution) []anthropicclient.Message {
	// Callers exclude the current execution; a trailing user message belongs to
	// prior history and must survive when the new prompt is appended.
	return buildRecoveryHistory(chatHistory)
}

type anthropicEnvironmentReplay struct {
	Environment string                    `json:"anthropic_execution_environment"`
	Messages    []anthropicclient.Message `json:"messages,omitempty"`
}

func buildRecoveryHistory(chatHistory []models.Execution) []anthropicclient.Message {
	var messages []anthropicclient.Message
	var joined strings.Builder
	joinedIndex := -1
	appendPlain := func(role, content string) {
		if canMergeMessage(messages, role, content) {
			index := len(messages) - 1
			if joinedIndex != index {
				joined.Reset()
				joined.WriteString(messages[index].Content)
				joinedIndex = index
			}
			joined.WriteString("\n\n")
			joined.WriteString(content)
			messages[index].Content = joined.String()
		} else {
			messages = append(messages, anthropicclient.Message{Role: role, Content: content})
			joinedIndex = -1
		}
	}
	lastEnvironment := ""
	for _, exec := range chatHistory {
		var structured []anthropicclient.Message
		for _, replay := range exec.ReplayMessages {
			var saved struct {
				Environment string            `json:"anthropic_execution_environment"`
				Messages    []json.RawMessage `json:"messages,omitempty"`
			}
			if replay.DecodeTranscript(&saved) != nil {
				continue
			}
			if len(saved.Messages) > 0 {
				decoded := make([]anthropicclient.Message, 0, len(saved.Messages))
				valid := true
				for _, row := range saved.Messages {
					message, err := anthropicclient.DecodeReplayMessage(row)
					if err != nil {
						valid = false
						break
					}
					decoded = append(decoded, message)
				}
				if !valid {
					continue
				}
				structured = decoded
			}
			if strings.HasPrefix(saved.Environment, executionenv.Marker+"\n") && saved.Environment != lastEnvironment {
				messages = append(messages, anthropicclient.Message{Role: "user", Content: saved.Environment})
				lastEnvironment = saved.Environment
			}
		}
		if len(structured) > 0 {
			messages = append(messages, structured...)
			// A failed stream can persist its partial answer after the last
			// replay checkpoint (often a tool result). Keep that answer too.
			last := structured[len(structured)-1]
			if (last.Role != "assistant" || (last.Content == "" && len(last.ContentBlocks) == 0)) && (exec.Status == models.ExecFailed || exec.Status == models.ExecRunning) {
				if output := llmprompt.ReplayAssistantContent(exec); output != "" {
					appendPlain("assistant", output)
				}
			}
			continue
		}
		if exec.PromptSent != "" {
			appendPlain("user", exec.PromptSent)
		}
		if replay := llmprompt.ReplayAssistantContent(exec); replay != "" {
			appendPlain("assistant", replay)
		}
	}
	return messages
}

// SummaryHistory converts native summaries to user compaction context for the
// textual summarizer. Normal continuation replay stays untouched.
func SummaryHistory(history []models.Execution) []anthropicclient.Message {
	return PortableSummaryMessages(buildRecoveryHistory(history))
}

// PortableSummaryMessages preserves ordinary message roles while moving readable
// native summaries into user messages with the shared historical-context marker.
func PortableSummaryMessages(messages []anthropicclient.Message) []anthropicclient.Message {
	var result []anthropicclient.Message
	for _, message := range messages {
		var blocks []json.RawMessage
		if len(message.ContentBlocks) == 0 || json.Unmarshal(message.ContentBlocks, &blocks) != nil {
			result = append(result, message)
			continue
		}
		var ordinary []json.RawMessage
		flush := func() {
			if len(ordinary) == 0 {
				return
			}
			part := message
			part.Content = ""
			part.ContentBlocks, _ = json.Marshal(ordinary)
			result = append(result, part)
			ordinary = nil
		}
		for _, raw := range blocks {
			var block struct {
				Type    string  `json:"type"`
				Content *string `json:"content"`
			}
			if json.Unmarshal(raw, &block) != nil || block.Type != "compaction" {
				ordinary = append(ordinary, raw)
				continue
			}
			flush()
			if block.Content != nil && strings.TrimSpace(*block.Content) != "" {
				result = append(result, anthropicclient.Message{Role: "user", Content: llmprompt.CompactionSummaryPrefix + "\n\n" + strings.TrimSpace(*block.Content)})
			}
		}
		flush()
	}
	return result
}

// EstimateHistoryTokens counts the messages actually reconstructed for Anthropic,
// including environment changes, without counting durable replay copies twice.
func EstimateHistoryTokens(history []models.Execution) int {
	return EstimateHistoryTokensContext(context.Background(), history)
}

func EstimateHistoryTokensContext(ctx context.Context, history []models.Execution) int {
	total := 0
	for _, message := range preparedhistory.Read(ctx, history, buildRecoveryHistory) {
		if len(message.ContentBlocks) == 0 {
			total += tokenestimate.FromText(message.Content)
			continue
		}
		// ContentBlocks replaces Content on the wire. Count image blocks using
		// the same fixed cost as the client, rather than counting base64 as text.
		tokens := tokenestimate.FromContentBlocks(message.ContentBlocks, "image", 2000)
		total += tokens
	}
	return total
}

// appendMergedMessage appends a message, merging with the previous if same role.
func appendMergedMessage(messages []anthropicclient.Message, role, content string) []anthropicclient.Message {
	if canMergeMessage(messages, role, content) {
		messages[len(messages)-1].Content += "\n\n" + content
		return messages
	}
	return append(messages, anthropicclient.Message{Role: role, Content: content})
}

// convertAttachmentsContext prepares file references and supported images for Anthropic.
func convertAttachmentsContext(ctx context.Context, attachments []models.Attachment, model string) ([]*anthropicclient.FileAttachment, error) {
	spec, _ := models.LookupModel(models.ProviderAnthropic, model)
	inputs, err := llmattachment.ModelInputsWithProfile(ctx, attachments, spec.ImageResizeProfile)
	if err != nil {
		return nil, err
	}
	out := make([]*anthropicclient.FileAttachment, 0, len(inputs))
	for _, input := range inputs {
		out = append(out, &anthropicclient.FileAttachment{FileName: input.Name, MediaType: input.MediaType, Data: input.Data})
	}
	return out, nil
}

// stopReasonIfMaxTokens returns "max_tokens" if err is errMaxTokens, else empty string.
func stopReasonIfMaxTokens(err error) string {
	if err == errMaxTokens {
		return "max_tokens"
	}
	return ""
}

// toolSecondaryInfo extracts a short secondary label from tool input.
func toolSecondaryInfo(name string, input json.RawMessage) string {
	m, err := jsonview.ToolDisplayFields(input)
	if err != nil {
		return ""
	}
	switch name {
	case "read_file", "write_file", "edit_file", "Read", "Write", "Edit":
		if fp, ok := m["file_path"].(string); ok {
			parts := splitPath(fp)
			return parts[len(parts)-1]
		}
	case "bash", "Bash", "shell":
		if cmd, ok := m["command"].(string); ok {
			cmd = llmstream.TruncateToolSecondary(cmd, 320)
			return "$ " + cmd
		}
	case "grep_search", "Grep":
		if p, ok := m["pattern"].(string); ok {
			return llmstream.TruncateToolSecondary(p, 140)
		}
	case "list_files", "Glob":
		if p, ok := m["path"].(string); ok {
			return p
		}
		if p, ok := m["pattern"].(string); ok {
			return p
		}
	case "web_search", "web_search_20250305", "web_search_20260209", "WebSearch":
		if q, ok := m["query"].(string); ok {
			return llmstream.TruncateToolSecondary(q, 140)
		}
	case "web_fetch", "web_fetch_20250910", "web_fetch_20260209", "web_fetch_20260309", "WebFetch":
		if u, ok := m["url"].(string); ok {
			return llmstream.TruncateToolSecondary(u, 140)
		}
	}
	return ""
}

func splitPath(p string) []string {
	// Historical behavior omits the empty prefix for an absolute path.
	return strings.Split(strings.TrimPrefix(p, "/"), "/")
}

func canMergeMessage(messages []anthropicclient.Message, role, content string) bool {
	return len(messages) > 0 && messages[len(messages)-1].Role == role && len(messages[len(messages)-1].ContentBlocks) == 0 && !llmprompt.IsApplicationContext(messages[len(messages)-1].Content) && !llmprompt.IsApplicationContext(content) && !llmprompt.IsCompactionContext(content) && !llmprompt.IsCompactionContext(messages[len(messages)-1].Content)
}

func anthropicConfigSupportsWebSearch(agent models.LLMConfig) bool {
	spec, _ := agent.ModelSpec()
	return spec.SupportsWebSearch
}

// OutputTokenBudgetForConfig respects discovered limits and the existing output override.
func OutputTokenBudgetForConfig(agent models.LLMConfig) int {
	value := claudeCodeMaxOutputTokens(agent.Model)
	if m := agent.DiscoveryMetadata(); m != nil && m.MaxOutputTokens > 0 {
		if override, ok := parseClaudeCodeMaxOutputTokensEnv(os.Getenv(claudeCodeMaxOutputTokensEnv), m.MaxOutputTokens); ok && override > 0 {
			value = override
		}
		value = min(value, m.MaxOutputTokens)
	}
	return value
}
