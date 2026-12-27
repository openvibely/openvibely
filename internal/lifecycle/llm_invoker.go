package lifecycle

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
)

// AgentCaller is the subset of the LLM service the LLM-backed HookInvoker
// uses. Defined as an interface so the invoker can be unit-tested without
// pulling in the full LLM service and so callers can shim provider-specific
// behavior.
type AgentCaller interface {
	// CallAgentDirect dispatches the supplied prompt against the configured LLM
	// provider for the agent and returns the raw text reply. Request-scoped
	// runtime tools may be attached to ctx and are available to learning hooks.
	CallAgentDirect(
		ctx context.Context,
		message string,
		attachments []models.Attachment,
		agent models.LLMConfig,
		workDir string,
	) (string, int, error)
}

type AgentDefinitionCaller interface {
	CallAgentDirectWithDefinition(
		ctx context.Context,
		message string,
		attachments []models.Attachment,
		agent models.LLMConfig,
		workDir string,
		agentDef *models.Agent,
	) (string, int, error)
}

type AgentDefinitionNoToolsCaller interface {
	CallAgentDirectWithDefinitionNoTools(
		ctx context.Context,
		message string,
		attachments []models.Attachment,
		agent models.LLMConfig,
		workDir string,
		agentDef *models.Agent,
	) (string, int, error)
}

// AgentLookup resolves a persisted agent by ID so the invoker can pick the
// correct system prompt and tool grants for the hook. Optional: when nil the
// invoker emits a default-shaped LLMConfig populated only from the model
// preference on the hook.
type AgentLookup interface {
	GetByID(ctx context.Context, id string) (*models.Agent, error)
}

// LLMConfigLookup resolves the model-routing config used by the agent. The
// runbook (§Auto-Routing) talks about per-agent model defaults; this lookup
// applies them. Optional: a nil lookup falls back to "inherit".
type LLMConfigLookup interface {
	GetDefault(ctx context.Context) (*models.LLMConfig, error)
}

type LLMConfigByIDLookup interface {
	GetByID(ctx context.Context, id string) (*models.LLMConfig, error)
}

// LLMHookInvoker dispatches a lifecycle hook to the LLM service. The hook
// input is rendered as a prompt block (skill body + prompt override + serialized
// previous outputs); the model is expected to return a JSON payload matching
// the configured output_contract.
//
// Wiring example (in server.go):
//
//	invoker := lifecycle.NewLLMHookInvoker(llmSvc, agentRepo, llmConfigRepo)
//	runner := lifecycle.NewRunner(lifecycleRepo, invoker, skillResolver)
type LLMHookInvoker struct {
	caller AgentCaller
	agents AgentLookup
	models LLMConfigLookup
}

// NewLLMHookInvoker constructs the production invoker. caller is required;
// agents/models are optional but recommended.
func NewLLMHookInvoker(caller AgentCaller, agents AgentLookup, modelCfg LLMConfigLookup) *LLMHookInvoker {
	return &LLMHookInvoker{caller: caller, agents: agents, models: modelCfg}
}

// Invoke renders the prompt and asks the LLM for a structured reply. The
// returned bytes are passed to ValidateOutput by the runner. If the model
// returns a fenced ```json block, we extract its body so the runner does not
// have to handle Markdown formatting.
func (i *LLMHookInvoker) Invoke(ctx context.Context, hook models.AgentLifecycleHook, input HookInput) (json.RawMessage, error) {
	if i == nil || i.caller == nil {
		return nil, errors.New("lifecycle: LLMHookInvoker not configured")
	}
	prompt, err := renderHookPrompt(hook, input)
	if err != nil {
		return nil, err
	}
	cfg, agentDef, err := i.resolveLLMConfig(ctx, hook)
	if err != nil {
		return nil, err
	}
	if input.Tools != nil {
		if agentDef == nil {
			return nil, fmt.Errorf("hook agent unavailable")
		}
		ctx = llmcontracts.WithRuntimeTools(ctx, llmcontracts.CompositeRuntimeTools(input.Tools, llmcontracts.RuntimeToolsFromContext(ctx)))
	}
	if input.ReadOnlyCheckout {
		if agentDef == nil {
			return nil, fmt.Errorf("hook agent unavailable")
		}
		// File tools are supplied by the read-only checkout session. Never attach
		// a second, writable ScopedFiles session or provider-local tools here.
		copyDef := *agentDef
		copyDef.ToolConfig = models.AgentToolConfig{SkipDefaultTools: true}
		copyDef.Plugins = nil
		copyDef.MCPServers = nil
		copyDef.Tools = nil
		for _, tool := range agentDef.Tools {
			switch tool {
			case "Read":
				tool = "read_file"
			case "Glob":
				tool = "list_files"
			case "Grep":
				tool = "grep_search"
			case "ScopedFiles", "Write", "Edit", "Bash", "NotebookEdit":
				continue
			}
			copyDef.Tools = append(copyDef.Tools, tool)
		}
		agentDef = &copyDef
	}
	callCtx := contextWithHookRuntimeTools(ctx, hook, agentDef)
	callCtx = llmcontracts.WithDirectUsageProject(callCtx, input.ProjectID)
	callCtx = llmcontracts.WithLifecycleHookCall(callCtx)
	executionError, _ := input.Extras[ExecutionErrorKey].(string)
	callCtx = WithHookAgent(callCtx, HookAgent{ReadOnlyCheckout: input.ReadOnlyCheckout, AgentID: hook.AgentID, SystemKind: systemKindForHookAgent(agentDef), Tools: hookAgentTools(agentDef), TaskID: input.TaskID, TaskRunID: input.TaskRunID, ExecutionError: executionError})
	if err := validateRequiredLifecycleRuntimeTools(hook, agentDef, llmcontracts.RuntimeToolsFromContext(callCtx)); err != nil {
		RecordTraceEvent(callCtx, "available_tools_missing", map[string]any{"error": err.Error(), "tools": runtimeToolNamesForTrace(callCtx)})
		return nil, err
	}
	RecordTraceEvent(callCtx, "llm_prompt", map[string]any{
		"agent_id":        hook.AgentID,
		"agent_key":       agentKeyForTrace(agentDef),
		"skill_key":       hook.SkillKey,
		"output_contract": string(hook.OutputContract),
		"work_dir":        input.WorkDir,
		"prompt":          prompt,
	})
	RecordTraceEvent(callCtx, "available_tools", map[string]any{"tools": runtimeToolNamesForTrace(callCtx)})
	var reply string
	callAgentDef := agentDefinitionForHookCall(hook, agentDef)
	if noToolsCaller, ok := i.caller.(AgentDefinitionNoToolsCaller); ok && callAgentDef != nil && isSelectionOnlyRouteHook(hook, agentDef) {
		reply, _, err = noToolsCaller.CallAgentDirectWithDefinitionNoTools(callCtx, prompt, nil, cfg, input.WorkDir, callAgentDef)
	} else if defCaller, ok := i.caller.(AgentDefinitionCaller); ok && callAgentDef != nil {
		reply, _, err = defCaller.CallAgentDirectWithDefinition(callCtx, prompt, nil, cfg, input.WorkDir, callAgentDef)
	} else {
		reply, _, err = i.caller.CallAgentDirect(callCtx, prompt, nil, cfg, input.WorkDir)
	}
	if err != nil {
		RecordTraceEvent(callCtx, "llm_error", map[string]any{"error": err.Error()})
		return nil, fmt.Errorf("lifecycle: LLM call failed: %w", err)
	}
	RecordTraceEvent(callCtx, "llm_raw_reply", map[string]any{"reply": reply})
	extracted := extractJSONPayloadForContract(reply, hook.OutputContract)
	RecordTraceEvent(callCtx, "llm_extracted_json", map[string]any{"json": extracted})
	return json.RawMessage(extracted), nil
}

// resolveLLMConfig picks the model the hook should run under. Preference:
//  1. hook's persisted model override (future column; not implemented yet)
//  2. agent's model field as a configured model ID, with legacy slug fallback
//  3. the configured default LLMConfig
//  4. an empty config (so the caller's defaults apply)
func (i *LLMHookInvoker) resolveLLMConfig(ctx context.Context, hook models.AgentLifecycleHook) (models.LLMConfig, *models.Agent, error) {
	var agentDef *models.Agent
	if i.agents != nil && hook.AgentID != "" {
		a, err := i.agents.GetByID(ctx, hook.AgentID)
		if err != nil {
			return models.LLMConfig{}, nil, fmt.Errorf("lifecycle: looking up hook agent: %w", err)
		}
		if a == nil {
			return models.LLMConfig{}, nil, errors.New("lifecycle: hook agent unavailable")
		}
		agentDef = a
		model := strings.TrimSpace(a.Model)
		if model != "" && !strings.EqualFold(model, "inherit") {
			if byID, ok := i.models.(LLMConfigByIDLookup); ok {
				cfg, err := byID.GetByID(ctx, model)
				if err != nil {
					return models.LLMConfig{}, agentDef, err
				}
				if cfg != nil {
					return *cfg, agentDef, nil
				}
			}
			if isPersistedLLMConfigID(model) {
				return i.resolveDefaultForMissingModel(ctx, agentDef, model)
			}
			// Legacy rows stored provider model slugs instead of model config IDs.
			return models.LLMConfig{Name: a.Name, Model: model}, agentDef, nil
		}
	}
	return i.resolveDefaultForMissingModel(ctx, agentDef, "")
}

func (i *LLMHookInvoker) resolveDefaultForMissingModel(ctx context.Context, agentDef *models.Agent, missingModel string) (models.LLMConfig, *models.Agent, error) {
	if i.models != nil {
		if def, err := i.models.GetDefault(ctx); err != nil {
			return models.LLMConfig{}, agentDef, err
		} else if def != nil {
			return *def, agentDef, nil
		}
	}
	if missingModel != "" {
		return models.LLMConfig{}, agentDef, fmt.Errorf("lifecycle: configured model %q for Agent %q is unavailable and no default model is configured", missingModel, agentDef.Name)
	}
	return models.LLMConfig{Model: "inherit"}, agentDef, nil
}

// LLM config IDs are generated by the repository as lower-case hex(randomblob(16)).
// Values outside that representation are retained for compatibility with legacy
// Agent rows that stored provider model slugs directly.
func isPersistedLLMConfigID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, c := range value {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') && (c < 'A' || c > 'F') {
			return false
		}
	}
	return true
}

const (
	lifecycleHookInputPromptTemplate = "Hook input:\n```json\n%s\n```"
	outputContractPromptTemplate     = "Return one JSON object that matches the `%s` output contract. Do not wrap the JSON in prose.%s"
)

// renderHookPrompt builds the prompt the hook sends to the LLM. The skill
// body anchors the procedure; the prompt override (if any) is appended; the
// hook input snapshot lands in a fenced JSON block so the model can read the
// relevant context without ambiguity.
func renderHookPrompt(hook models.AgentLifecycleHook, input HookInput) (string, error) {
	encoded, err := json.MarshalIndent(sanitizedHookInputForPrompt(input), "", "  ")
	if err != nil {
		return "", fmt.Errorf("render hook prompt: %w", err)
	}

	sections := compactPromptSections(
		input.SkillBody,
		hook.PromptOverride,
		renderOutputContractPrompt(hook.OutputContract),
		fmt.Sprintf(lifecycleHookInputPromptTemplate, encoded),
	)
	return strings.Join(sections, "\n\n") + "\n", nil
}

func compactPromptSections(parts ...string) []string {
	sections := make([]string, 0, len(parts))
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part != "" {
			sections = append(sections, part)
		}
	}
	return sections
}

func renderOutputContractPrompt(contract models.LifecycleOutputContract) string {
	if contract == "" {
		return ""
	}
	spec := outputContractPromptSpec(contract)
	if spec != "" {
		spec = "\n" + spec
	}
	return fmt.Sprintf(outputContractPromptTemplate, contract, spec)
}

// sanitizedHookInputForPrompt strips fields that renderHookPrompt already
// emits as their own prompt section. Leaving them in the JSON block would send
// the same text to the model twice.
func sanitizedHookInputForPrompt(input HookInput) HookInput {
	input.SkillBody = ""
	input.PromptOverride = ""
	input.PreviousOutputs = sanitizeHookOutputsForPrompt(input.PreviousOutputs)
	return input
}

type HookAgent struct {
	ReadOnlyCheckout bool
	AgentID          string
	SystemKind       string
	Tools            []string
	TaskID           string
	TaskRunID        string
	ExecutionError   string
}

type hookAgentCtxKey struct{}

func WithHookAgent(ctx context.Context, agent HookAgent) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, hookAgentCtxKey{}, agent)
}

func HookAgentFromContext(ctx context.Context) (HookAgent, bool) {
	if ctx == nil {
		return HookAgent{}, false
	}
	agent, ok := ctx.Value(hookAgentCtxKey{}).(HookAgent)
	return agent, ok
}

func systemKindForHookAgent(agentDef *models.Agent) string {
	if agentDef == nil {
		return ""
	}
	return agentDef.SystemKind
}

func hookAgentTools(agentDef *models.Agent) []string {
	if agentDef == nil || len(agentDef.Tools) == 0 {
		return nil
	}
	tools := make([]string, len(agentDef.Tools))
	copy(tools, agentDef.Tools)
	return tools
}

func sanitizeHookOutputsForPrompt(outputs []HookOutput) []HookOutput {
	if len(outputs) == 0 {
		return outputs
	}
	out := make([]HookOutput, 0, len(outputs))
	for _, output := range outputs {
		if len(output.Payload) > 0 && !json.Valid(output.Payload) {
			output.Payload = json.RawMessage(strconv.Quote(string(output.Payload)))
		}
		// Strip internal DB metadata that must never be exposed to the model.
		output.ExecutionID = ""
		out = append(out, output)
	}
	return out
}

func contextWithHookRuntimeTools(ctx context.Context, hook models.AgentLifecycleHook, agentDef *models.Agent) context.Context {
	base := llmcontracts.RuntimeToolsFromContext(ctx)
	filtered := filterRuntimeToolsForAgent(base, agentDef)
	filtered = filterRuntimeToolsForHook(filtered, hook, agentDef)
	filtered = llmcontracts.TraceRuntimeTools(filtered, TraceRecorderFromContext(ctx))
	if filtered == base {
		return ctx
	}
	return llmcontracts.WithRuntimeTools(ctx, filtered)
}

func filterRuntimeToolsForAgent(rt *llmcontracts.RuntimeTools, agentDef *models.Agent) *llmcontracts.RuntimeTools {
	if rt == nil || agentDef == nil {
		return rt
	}
	granted := allowedRuntimeToolNamesForAgent(agentDef)
	allowed := make(map[string]struct{})
	defs := make([]llmcontracts.RuntimeToolDefinition, 0, len(rt.Definitions))
	for _, def := range rt.Definitions {
		key := strings.ToLower(strings.TrimSpace(def.Name))
		if _, ok := granted[key]; ok {
			allowed[key] = struct{}{}
			defs = append(defs, def)
		}
	}
	_, scoped := granted[strings.ToLower(models.AgentToolScopedFiles)]
	return &llmcontracts.RuntimeTools{
		Definitions:      defs,
		Executor:         filteredRuntimeToolExecutor(rt.Executor, allowed),
		Filter:           filteredRuntimeToolFilter(rt.Filter, allowed, scoped),
		Metadata:         rt.Metadata,
		SkipDefaultTools: rt.SkipDefaultTools,
	}
}

func filterRuntimeToolsForHook(rt *llmcontracts.RuntimeTools, hook models.AgentLifecycleHook, agentDef *models.Agent) *llmcontracts.RuntimeTools {
	if rt == nil || agentDef == nil {
		return rt
	}
	if isSelectionOnlyRouteHook(hook, agentDef) {
		return &llmcontracts.RuntimeTools{SkipDefaultTools: true}
	}
	return rt
}

func agentDefinitionForHookCall(hook models.AgentLifecycleHook, agentDef *models.Agent) *models.Agent {
	if agentDef == nil || !isSelectionOnlyRouteHook(hook, agentDef) {
		return agentDef
	}
	copyDef := *agentDef
	copyDef.Tools = nil
	copyDef.ToolConfig = models.AgentToolConfig{SkipDefaultTools: true}
	copyDef.Plugins = nil
	copyDef.MCPServers = nil
	return &copyDef
}

// isSelectionOnlyRouteHook reports whether a route_task hook is a pure
// selection step whose index already arrives in the hook payload. These hooks
// need no tools at all: attaching them costs tool-schema tokens on every task
// turn and invites a classifier into a tool loop that re-sends the whole
// prompt each iteration.
//
// Scoped to built-in system agents so custom route hooks, whose skill bodies
// may legitimately call read tools, keep their existing tool access.
func isSelectionOnlyRouteHook(hook models.AgentLifecycleHook, agentDef *models.Agent) bool {
	if agentDef == nil || hook.When != models.LifecycleRouteTask {
		return false
	}
	switch agentDef.SystemKind {
	case models.AgentSystemKindMemoryCurator:
		return hook.OutputContract == models.OutputContractSelectedMemories
	case models.AgentSystemKindSkillCurator:
		return hook.OutputContract == models.OutputContractSelectedSkills
	default:
		return false
	}
}

var scopedFileToolNames = []string{"list_files", "read_file", "write_file", "edit_file", "grep_search", "delete_file"}

func allowedRuntimeToolNamesForAgent(agentDef *models.Agent) map[string]struct{} {
	allowed := make(map[string]struct{}, len(agentDef.Tools))
	for _, tool := range agentDef.Tools {
		name := strings.ToLower(strings.TrimSpace(tool))
		if name == "" {
			continue
		}
		allowed[name] = struct{}{}
		if strings.EqualFold(name, models.AgentToolScopedFiles) {
			for _, scopedTool := range scopedFileToolNames {
				allowed[scopedTool] = struct{}{}
			}
		}
	}
	return allowed
}

func filteredRuntimeToolExecutor(base llmcontracts.RuntimeToolExecutor, allowed map[string]struct{}) llmcontracts.RuntimeToolExecutor {
	if base == nil {
		return nil
	}
	return func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
		if _, ok := allowed[strings.ToLower(strings.TrimSpace(name))]; !ok {
			return "", false, false, nil
		}
		return base(ctx, name, input)
	}
}

func filteredRuntimeToolFilter(base llmcontracts.RuntimeToolFilter, allowed map[string]struct{}, scoped bool) llmcontracts.RuntimeToolFilter {
	return func(name string) (bool, bool) {
		key := strings.ToLower(strings.TrimSpace(name))
		if _, ok := allowed[key]; !ok {
			// Direct calls attach ScopedFiles after hook filtering. Let that
			// session decide access to its own tools when it is present.
			if scoped && slices.Contains(scopedFileToolNames, key) {
				return false, false
			}
			return false, true
		}
		if base != nil {
			allow, handled := base(name)
			if handled {
				return allow, true
			}
		}
		return true, true
	}
}

func validateRequiredLifecycleRuntimeTools(hook models.AgentLifecycleHook, agentDef *models.Agent, rt *llmcontracts.RuntimeTools) error {
	if agentDef == nil || agentDef.SystemKind != models.AgentSystemKindGoal || hook.SkillKey != "evaluate_task_goal" {
		return nil
	}
	missing := []string{}
	for _, name := range []string{"get_task_goal", "send_to_task", "mark_task_goal_achieved", "report_task_goal_blocked"} {
		if rt == nil || !rt.HasDefinition(name) {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("goal evaluation required runtime tools unavailable: %s", strings.Join(missing, ", "))
	}
	return nil
}

func runtimeToolNamesForTrace(ctx context.Context) []string {
	rt := llmcontracts.RuntimeToolsFromContext(ctx)
	if rt == nil {
		return nil
	}
	names := make([]string, 0, len(rt.Definitions))
	for _, def := range rt.Definitions {
		name := strings.TrimSpace(def.Name)
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

func agentKeyForTrace(agentDef *models.Agent) string {
	if agentDef == nil {
		return ""
	}
	return agentDef.Key
}

func outputContractPromptSpec(contract models.LifecycleOutputContract) string {
	switch contract {
	case models.OutputContractLearningSummary:
		return "Required JSON shape: {\"summary\":\"string\",\"nothing_to_save\":boolean,\"created_skills\":[\"skill_or_assigned_agent/skill\"],\"updated_skills\":[\"skill_or_assigned_agent/skill\"],\"archived_skills\":[\"skill_or_assigned_agent/skill\"],\"support_files_written\":[\"path\"],\"blocked_changes\":[\"reason\"],\"evidence_refs\":[{\"task_id\":\"id\",\"task_run_id\":\"id\",\"reason\":\"why\"}]}. Agent definition fields must be omitted or empty; agents are user-managed. Agent-owned skill changes are allowed only through server-scoped agent_skill_manage for the task's assigned agent. If there is nothing durable to save, return exactly: {\"summary\":\"No durable learning to save.\",\"nothing_to_save\":true}"
	case models.OutputContractSelectedMode:
		return "Required JSON shape: {\"mode\":\"agent_key\",\"action\":\"continue|switch\",\"confidence\":0.0,\"reason\":\"string\",\"needs_clarification\":false,\"clarifying_question\":\"string\"}."
	case models.OutputContractSelectedSkills:
		return "Required JSON shape: {\"skills\":[\"skill_key\"],\"confidence\":0.0,\"reason\":\"Why these skills fit the task\",\"needs_clarification\":false,\"clarifying_question\":\"string\"}. Choose only handles listed in available_skills for this turn. Return an empty skills array when no listed skill is relevant."
	case models.OutputContractSelectedMemories:
		return "Required JSON shape: {\"memories\":[{\"file\":\"memory_file.md\",\"topic\":\"optional debug label\"}],\"confidence\":0.0,\"reason\":\"Why these memory handles fit the task\",\"needs_clarification\":false,\"clarifying_question\":\"string\"}. Choose only memory file handles listed in available_memories for this turn. Task context will receive selected file handles only; topic is debug metadata and content, summary, or snippet fields must stay empty. Return an empty memories array when no listed memory is relevant."
	case models.OutputContractContextBlock:
		return "Required JSON shape: {\"content\":\"string\",\"sources\":[\"source\"],\"confidence\":0.0}."
	case models.OutputContractActivitySummary:
		return "Required JSON shape: {\"summary\":\"string\",\"changed_paths\":[\"path\"],\"created\":[\"id\"],\"updated\":[\"id\"],\"skipped\":false,\"skip_reason\":\"string\"}."
	case models.OutputContractLibraryUpdateSummary:
		return "Required JSON shape: {\"summary\":\"string\",\"created_skills\":[\"agent/skill\"],\"updated_skills\":[\"agent/skill\"],\"archived_skills\":[\"agent/skill\"],\"skill_consolidations\":[{\"from\":\"agent/skill\",\"into\":\"agent/skill\",\"reason\":\"why\"}],\"skill_prunings\":[{\"handle\":\"agent/skill\",\"reason\":\"why\"}],\"blocked_changes\":[\"reason\"]}. Agent arrays/consolidations/prunings must be omitted or empty; agents are user-managed."
	default:
		return ""
	}
}

func extractJSONPayloadForContract(reply string, contract models.LifecycleOutputContract) string {
	s := strings.TrimSpace(reply)
	if s == "" {
		return s
	}
	candidates := jsonPayloadCandidates(s)
	for _, candidate := range candidates {
		if ValidateOutput(contract, json.RawMessage(candidate)) == nil {
			return candidate
		}
	}
	if len(candidates) > 0 {
		return candidates[0]
	}
	return s
}

func jsonPayloadCandidates(s string) []string {
	var candidates []string
	addCandidate := func(candidate string) {
		candidate = normalizeJSONPayloadCandidate(candidate)
		if candidate == "" {
			return
		}
		for _, existing := range candidates {
			if existing == candidate {
				return
			}
		}
		candidates = append(candidates, candidate)
	}
	if (s[0] == '{' || s[0] == '[') && json.Valid([]byte(s)) {
		addCandidate(s)
	}
	if idx := strings.Index(s, "```json"); idx >= 0 {
		rest := s[idx+len("```json"):]
		if end := strings.Index(rest, "```"); end >= 0 {
			addCandidate(strings.TrimSpace(rest[:end]))
		}
	}
	if idx := strings.Index(s, "```"); idx >= 0 {
		rest := s[idx+3:]
		if end := strings.Index(rest, "```"); end >= 0 {
			addCandidate(strings.TrimSpace(rest[:end]))
		}
	}
	for _, candidate := range balancedJSONValues(s) {
		addCandidate(candidate)
	}
	return candidates
}

func normalizeJSONPayloadCandidate(candidate string) string {
	candidate = strings.TrimSpace(candidate)
	if candidate == "" || json.Valid([]byte(candidate)) {
		return candidate
	}
	if payload := firstBalancedJSONValue(candidate); payload != "" {
		return payload
	}
	return candidate
}

func firstBalancedJSONValue(s string) string {
	values := balancedJSONValues(s)
	if len(values) == 0 {
		return ""
	}
	return values[0]
}

func balancedJSONValues(s string) []string {
	values := make([]string, 0, 2)
	for offset := 0; offset < len(s); {
		start := -1
		for i := offset; i < len(s); i++ {
			if s[i] == '{' || s[i] == '[' {
				start = i
				break
			}
		}
		if start < 0 {
			break
		}

		dec := json.NewDecoder(strings.NewReader(s[start:]))
		var raw json.RawMessage
		if err := dec.Decode(&raw); err != nil || len(raw) == 0 {
			offset = start + 1
			continue
		}
		values = append(values, strings.TrimSpace(string(raw)))
		next := start + int(dec.InputOffset())
		if next <= start {
			next = start + 1
		}
		offset = next
	}
	return values
}
