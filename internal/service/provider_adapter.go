package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/openvibely/openvibely/internal/llm/preparedhistory"
	"github.com/openvibely/openvibely/internal/llm/requestjson"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openvibely/openvibely/internal/agentplugins"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/events"
	llmanthropic "github.com/openvibely/openvibely/internal/llm/anthropic"
	llmattachment "github.com/openvibely/openvibely/internal/llm/attachment"
	"github.com/openvibely/openvibely/internal/llm/contextlimits"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmgemini "github.com/openvibely/openvibely/internal/llm/gemini"
	llmmixture "github.com/openvibely/openvibely/internal/llm/mixture"
	llmollama "github.com/openvibely/openvibely/internal/llm/ollama"
	llmopenai "github.com/openvibely/openvibely/internal/llm/openai"
	llmopenai_compatible "github.com/openvibely/openvibely/internal/llm/openai_compatible"
	llmprompt "github.com/openvibely/openvibely/internal/llm/prompt"
	llmstream "github.com/openvibely/openvibely/internal/llm/stream"
	"github.com/openvibely/openvibely/internal/llm/tokenestimate"
	llmusage "github.com/openvibely/openvibely/internal/llm/usage"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	anthropicclient "github.com/openvibely/openvibely/pkg/anthropic_client"
	"github.com/openvibely/openvibely/pkg/attachment"
	"github.com/openvibely/openvibely/pkg/attachmentcontext"
	"github.com/openvibely/openvibely/pkg/channelcontext"
	"github.com/openvibely/openvibely/pkg/executionenv"
	"github.com/openvibely/openvibely/pkg/managedcontext"
	openaiclient "github.com/openvibely/openvibely/pkg/openai_client"
	"github.com/openvibely/openvibely/pkg/toolschema"
)

// ProviderAdapter isolates provider-specific call routing from core orchestration.
// Implementations choose the active API/OAuth transport for each provider.
type ProviderAdapter interface {
	Call(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error)
}

var resolvePluginRuntimeBundleFn = agentplugins.ResolveRuntimeBundle

func (s *LLMService) initProviderAdapters() {
	anthropicAdapter := llmanthropic.New(s.llmConfigRepo, s.execRepo, s.executionStreamHub)
	openaiAdapter := llmopenai.New(s.llmConfigRepo, s.execRepo, s.openAIAsyncToolCallRepo, s.executionStreamHub)
	openaiCompatibleAdapter := llmopenai_compatible.NewWithConfigRepo(s.llmConfigRepo, s.execRepo, s.executionStreamHub)
	ollamaAdapter := llmollama.New(s.execRepo, s.executionStreamHub)
	geminiAdapter := llmgemini.New(s.llmConfigRepo, s.execRepo, s.executionStreamHub)
	s.providerAdapters = map[models.LLMProvider]ProviderAdapter{
		models.ProviderAnthropic:        &anthropicProviderAdapter{svc: s, adapter: anthropicAdapter},
		models.ProviderOpenAI:           &openAIProviderAdapter{svc: s, adapter: openaiAdapter},
		models.ProviderOpenAICompatible: &openAICompatibleProviderAdapter{svc: s, adapter: openaiCompatibleAdapter},
		models.ProviderOllama:           &ollamaProviderAdapter{svc: s, adapter: ollamaAdapter},
		models.ProviderGemini:           &geminiProviderAdapter{adapter: geminiAdapter},
		models.ProviderMixture:          &mixtureProviderAdapter{svc: s},
		models.ProviderTest:             &testProviderAdapter{svc: s},
	}
}

func (s *LLMService) adapterFor(provider models.LLMProvider) (ProviderAdapter, bool) {
	if s.providerAdapters == nil {
		s.initProviderAdapters()
	}
	adapter, ok := s.providerAdapters[provider]
	return adapter, ok
}

func requestUsesChatStreaming(req llmcontracts.AgentRequest) bool {
	if req.Operation != llmcontracts.OperationStreaming {
		return false
	}
	if req.Followup {
		return true
	}
	mode := strings.TrimSpace(string(req.ChatMode))
	return mode == string(models.ChatModeOrchestrate) || mode == string(models.ChatModePlan)
}

func canonicalResult(output, textOnly string, usage llmcontracts.Usage, err error) (llmcontracts.AgentResult, error) {
	if textOnly == "" {
		textOnly = output
	}
	res := llmcontracts.AgentResult{
		Output:                    output,
		TextOnlyOutput:            textOnly,
		Usage:                     usage,
		NativeCompactionSummary:   usage.ProviderIDs["native_compaction_summary"],
		NativeCompactionStrategy:  usage.ProviderIDs["native_compaction_strategy"],
		NativeCompactionStateJSON: usage.NativeCompactionStateJSON,
		ProviderSessionStateJSON:  usage.ProviderSessionStateJSON,
	}
	if strings.TrimSpace(res.NativeCompactionSummary) != "" || strings.TrimSpace(res.NativeCompactionStateJSON) != "" {
		res.Compacted = true
	}
	// Structured stop reasons are categorized by concrete provider adapters.
	// Keep the legacy prefix check only for adapters that cannot expose structure.
	if err != nil && (llmcontracts.ErrorIs(err, llmcontracts.ErrorOutputTokenLimitReached) || strings.HasPrefix(err.Error(), "response truncated: max")) {
		res.StopReason = "max_tokens"
	}
	return res, err
}

func callProviderOnce(fn func() (llmcontracts.AgentResult, error)) (llmcontracts.AgentResult, error) {
	// Provider transports own retry decisions because they know whether a
	// streamed attempt has emitted output. Replaying here could duplicate a
	// partial turn and would multiply the provider's bounded retry budget.
	res, err := fn()
	return res, categorizeProviderError(err)
}

func categorizeProviderError(err error) error {
	if err == nil {
		return nil
	}
	var categorized *llmcontracts.CategorizedError
	if errors.As(err, &categorized) {
		return err
	}
	var compatibleErr *openaiclient.CompatibleStreamError
	if errors.As(err, &compatibleErr) {
		return openaiclient.CategorizeCompatibleStreamError(err)
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "max output tokens") || strings.Contains(msg, "max_tokens limit") || strings.Contains(msg, "output budget") {
		return llmcontracts.NewCategorizedError(llmcontracts.ErrorOutputTokenLimitReached, "provider response", err)
	}
	if strings.Contains(msg, "compaction") && (strings.Contains(msg, "unsupported") || strings.Contains(msg, "does not support") || strings.Contains(msg, "not available") || strings.Contains(msg, "unknown beta")) {
		return llmcontracts.NewCategorizedError(llmcontracts.ErrorNativeCompactionUnsupported, "native compaction", err)
	}
	for _, needle := range []string{"context length", "context_length", "context window", "maximum context", "too many tokens", "input is too long", "prompt is too long"} {
		if strings.Contains(msg, needle) {
			return llmcontracts.NewCategorizedError(llmcontracts.ErrorContextWindowExceeded, "provider request", err)
		}
	}
	if strings.Contains(msg, "compaction") || strings.Contains(msg, "context management") || strings.Contains(msg, "context-management") {
		return llmcontracts.NewCategorizedError(llmcontracts.ErrorNativeCompactionFailed, "native compaction", err)
	}
	for _, needle := range []string{"connection reset", "connection refused", "broken pipe", "unexpected eof", "stream read", "websocket"} {
		if strings.Contains(msg, needle) {
			return llmcontracts.NewCategorizedError(llmcontracts.ErrorTransportFailure, "provider transport", err)
		}
	}
	return err
}

type contextCompactionFallbackKey struct{}

var knownUnsupportedNativeCompaction sync.Map

const localContextCompactionInstruction = `You are performing a CONTEXT CHECKPOINT COMPACTION. Create a handoff summary
for another LLM that will resume the task.

Include:
- Current progress and key decisions made
- Important context, constraints, or user preferences
- What remains to be done, with clear next steps
- Critical data, examples, file paths, identifiers, and tool results needed to continue

Clearly distinguish completed work from proposed work. Do not treat assistant
suggestions as user authorization. Be concise, structured, and focused on helping
the next LLM continue without restarting. Return only the summary.`

const compactedHistorySummaryPrefix = llmprompt.CompactionSummaryPrefix

const (
	retainedUserMessageTokenBudget = 20000
	defaultAnthropicContextWindow  = 200000
	defaultOpenAIContextWindow     = 200000
	defaultReservedOutputTokens    = 16384
	pendingInputSampleBytes        = 1024
	maxArtifactReadBytes           = 65536
	oversizedInputReaderTool       = "read_input_artifact"
)

type requestBudget struct {
	ContextWindow        int
	SafeInputLimit       int
	ReservedOutputTokens int
	SafetyMargin         int
	FixedTokens          int
	HistoryTokens        int
	NativeStateTokens    int
	PendingTokens        int
	AttachmentTokens     int
}

func (b requestBudget) TotalInputTokens() int {
	return b.FixedTokens + b.HistoryTokens + b.NativeStateTokens + b.PendingTokens + b.AttachmentTokens
}

type compactionLimits struct {
	ContextWindow      int
	AutoLimit          int
	TriggerLimit       int
	EffectiveHardLimit int
}

type compactionScope struct {
	Type string
	ID   string
}

func withoutContextCompactionFallback(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, contextCompactionFallbackKey{}, true)
}

func contextCompactionFallbackDisabled(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	disabled, _ := ctx.Value(contextCompactionFallbackKey{}).(bool)
	return disabled
}

func recognizedContextLengthError(err error) bool {
	if llmcontracts.ErrorIs(err, llmcontracts.ErrorMidTurnCompactionFailed) {
		return false
	}
	if err == nil {
		return false
	}
	if llmcontracts.ErrorIs(err, llmcontracts.ErrorContextWindowExceeded) || llmcontracts.ErrorIs(err, llmcontracts.ErrorCompactionInputInfeasible) {
		return true
	}
	var compatibleErr *openaiclient.CompatibleStreamError
	if errors.As(err, &compatibleErr) {
		return compatibleErr.IsContextOverflow()
	}
	msg := strings.ToLower(err.Error())
	if strings.Contains(msg, "max output tokens") || strings.Contains(msg, "max_tokens") || strings.Contains(msg, "output budget") {
		return false
	}
	needles := []string{
		"context length",
		"context_length",
		"context window",
		"maximum context",
		"context limit",
		"too many tokens",
		"token limit exceeded",
		"input tokens exceed",
		"input is too long",
		"prompt is too long",
		"model_context_window_exceeded",
	}
	for _, needle := range needles {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func nativeCompactionFailure(err error) bool {
	if llmcontracts.ErrorIs(err, llmcontracts.ErrorMidTurnCompactionFailed) {
		return false
	}
	if err == nil {
		return false
	}
	if llmcontracts.ErrorIs(err, llmcontracts.ErrorNativeCompactionFailed) || llmcontracts.ErrorIs(err, llmcontracts.ErrorNativeCompactionUnsupported) {
		return true
	}
	msg := strings.ToLower(err.Error())
	needles := []string{
		"compaction returned empty",
		"compaction returned 0",
		"compaction response returned",
		"context management",
		"context-management",
		"unsupported beta",
		"beta feature",
		"compaction unsupported",
		"unsupported compaction",
		"/responses/compact",
		"pre-turn compaction",
		"overflow recovery compaction",
	}
	for _, needle := range needles {
		if strings.Contains(msg, needle) {
			return true
		}
	}
	return false
}

func nativeCompactionUnsupportedError(err error) bool {
	if err == nil {
		return false
	}
	if llmcontracts.ErrorIs(err, llmcontracts.ErrorNativeCompactionUnsupported) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unsupported") || strings.Contains(msg, "does not support") || strings.Contains(msg, "unknown beta") || strings.Contains(msg, "beta feature") || strings.Contains(msg, "not available")
}

func providerSupportsNativeCompaction(agent models.LLMConfig) bool {
	if strings.TrimSpace(agent.Model) == "" {
		return false
	}
	if agent.AuthMethod != "" && agent.AuthMethod != models.AuthMethodAPIKey && agent.AuthMethod != models.AuthMethodOAuth {
		return false
	}
	switch agent.Provider {
	case models.ProviderOpenAI:
		spec, ok := agent.ModelSpec()
		return ok && spec.SupportsNativeCompaction
	case models.ProviderAnthropic:
		// Anthropic context management is a Messages capability. A transport
		// override denotes a different concrete protocol and must not inherit it.
		spec, ok := agent.ModelSpec()
		return strings.TrimSpace(agent.Transport) == "" && ok && spec.SupportsNativeCompaction
	default:
		return false
	}
}

func providerCompatibilityKey(agent models.LLMConfig) string {
	authIdentity := agent.APIKey
	if agent.AuthMethod == models.AuthMethodOAuth {
		authIdentity = strings.Join([]string{agent.OAuthConnectionID, agent.OAuthAccountID}, "|")
	}
	identity := strings.Join([]string{
		string(agent.Provider), strings.ToLower(strings.TrimSpace(agent.Model)),
		strings.TrimRight(strings.TrimSpace(agent.BaseURL), "/"), strings.TrimRight(strings.TrimSpace(agent.OllamaBaseURL), "/"),
		strings.ToLower(strings.TrimSpace(agent.Transport)), string(agent.AuthMethod), authIdentity,
	}, "\x00")
	sum := sha256.Sum256([]byte(identity))
	return hex.EncodeToString(sum[:])
}

func nativeCompactionSessionKey(agent models.LLMConfig) string {
	return providerCompatibilityKey(agent)
}

func providerTransport(req llmcontracts.AgentRequest) string {
	if transport := strings.TrimSpace(req.Agent.GetTransport()); transport != "" {
		return transport
	}
	switch req.Agent.Provider {
	case models.ProviderOpenAI:
		if spec, ok := models.LookupModel(models.ProviderOpenAI, req.Agent.Model); ok && spec.Transport != "" {
			return spec.Transport
		}
		return "responses_http"
	case models.ProviderAnthropic:
		return "anthropic_messages_http"
	case models.ProviderOllama:
		return "chat_completions"
	case models.ProviderGemini:
		return "gemini_generate_content"
	case models.ProviderTest:
		return "test"
	default:
		return "unknown"
	}
}

func historyRetentionCounts(original, final []models.Execution) (retained, removed int) {
	if len(original) == len(final) && (len(original) == 0 || &original[0] == &final[0]) {
		return len(final), 0
	}
	matched := make([]bool, len(final))
	for _, source := range original {
		for i, candidate := range final {
			if matched[i] {
				continue
			}
			same := source.ID != "" && source.ID == candidate.ID
			if source.ID == "" && candidate.ID == "" {
				same = source.PromptSent == candidate.PromptSent && source.Output == candidate.Output && source.ReasoningContent == candidate.ReasoningContent
			}
			if same {
				matched[i] = true
				retained++
				break
			}
		}
	}
	return retained, max(0, len(original)-retained)
}

func contextFailureCategory(err error) string {
	category := llmcontracts.ErrorCategoryOf(err)
	if category == "" {
		return "none"
	}
	return string(category)
}

func logContextDecisionWithBudget(originalHistory []models.Execution, req llmcontracts.AgentRequest, strategy string, externalized bool, trigger error, budget requestBudget) {
	retained, removed := historyRetentionCounts(originalHistory, req.ChatHistory)
	logf := applog.Infof
	if strategy == "none" && !externalized && removed == 0 && trigger == nil {
		logf = applog.Debugf
	}
	logf("[agent-svc] context decision provider=%s model=%s transport=%s context_window=%d safe_input_limit=%d fixed_tokens=%d history_tokens=%d pending_tokens=%d attachment_tokens=%d reserved_output_tokens=%d safety_margin=%d strategy=%s externalized=%t history_retained=%d history_removed=%d retry_source_execution_id=%s failure_category=%s", req.Agent.Provider, req.Agent.Model, providerTransport(req), budget.ContextWindow, budget.SafeInputLimit, budget.FixedTokens, budget.HistoryTokens+budget.NativeStateTokens, budget.PendingTokens, budget.AttachmentTokens, budget.ReservedOutputTokens, budget.SafetyMargin, strategy, externalized, retained, removed, req.RetrySourceExecutionID, contextFailureCategory(trigger))
}

func logContextFailureWithBudget(req llmcontracts.AgentRequest, err error, budget requestBudget) {
	category := llmcontracts.ErrorCategoryOf(err)
	if category == "" {
		return
	}
	externalized := false
	if rt := llmcontracts.RuntimeToolsFromContext(req.Ctx); rt != nil {
		externalized = rt.HasDefinition(oversizedInputReaderTool)
	}
	applog.Infof("[agent-svc] context failure provider=%s model=%s transport=%s context_window=%d safe_input_limit=%d fixed_tokens=%d history_tokens=%d pending_tokens=%d attachment_tokens=%d reserved_output_tokens=%d safety_margin=%d strategy=failed externalized=%t history_retained=%d history_removed=0 retry_source_execution_id=%s failure_category=%s", req.Agent.Provider, req.Agent.Model, providerTransport(req), budget.ContextWindow, budget.SafeInputLimit, budget.FixedTokens, budget.HistoryTokens+budget.NativeStateTokens, budget.PendingTokens, budget.AttachmentTokens, budget.ReservedOutputTokens, budget.SafetyMargin, externalized, len(req.ChatHistory), req.RetrySourceExecutionID, category)
}

func compactionLimitsForAgent(agent models.LLMConfig) compactionLimits {
	resolved := contextlimits.Resolve(agent)
	return compactionLimits{
		ContextWindow:      resolved.EffectiveInputWindow,
		AutoLimit:          resolved.AutoLimit,
		TriggerLimit:       resolved.TriggerLimit,
		EffectiveHardLimit: resolved.EffectiveHardLimit,
	}
}

func requestBudgetForAgent(agent models.LLMConfig) requestBudget {
	limits := compactionLimitsForAgent(agent)
	resolved := contextlimits.Resolve(agent)
	reserved := resolved.EffectiveOutputCap
	if reserved <= 0 {
		reserved = agent.GetDefaultMaxTokens(defaultReservedOutputTokens)
	}
	safety := limits.ContextWindow / 50
	if agent.Provider == models.ProviderOllama {
		// Match the shared Chat Completions final-payload admission margin.
		safety = max(1024, safety)
	}
	switch agent.Provider {
	case models.ProviderAnthropic:
		reserved = anthropicclient.CompactionOutputReserve(llmanthropic.OutputTokenBudgetForConfig(agent))
		safety = limits.ContextWindow - limits.EffectiveHardLimit - reserved
	}
	if limits.ContextWindow < 32768 && reserved > limits.ContextWindow/4 && !(agent.Provider == models.ProviderOllama && agent.DefaultMaxTokens > 0) {
		// Keep deliberately tiny synthetic/test windows useful while preserving
		// the concrete provider reservation for production-sized windows.
		reserved = limits.ContextWindow / 4
	}
	if reserved < 1 {
		reserved = 1
	}
	if safety < 64 {
		safety = 64
	}
	hardInput := limits.ContextWindow - reserved - safety
	if hardInput < 1 {
		hardInput = 1
	}
	safe := hardInput
	if agent.Provider != models.ProviderAnthropic && limits.TriggerLimit > 0 && limits.TriggerLimit < safe {
		safe = limits.TriggerLimit
	}
	return requestBudget{ContextWindow: limits.ContextWindow, SafeInputLimit: safe, ReservedOutputTokens: reserved, SafetyMargin: safety}
}

func estimateDefaultProviderToolTokens(provider models.LLMProvider) int {
	switch provider {
	case models.ProviderAnthropic:
		return anthropicDefaultToolTokens()
	case models.ProviderOpenAI, models.ProviderOpenAICompatible, models.ProviderOllama, models.ProviderGemini:
		return openAIDefaultToolTokens()
	default:
		return 0
	}
}

var anthropicDefaultToolTokens = sync.OnceValue(func() int {
	field, err := requestjson.Prepare("tools", anthropicclient.DefaultTools())
	if err != nil {
		return 0
	}
	return tokenestimate.FromByteCount(len(field.JSON()))
})
var openAIDefaultToolTokens = sync.OnceValue(func() int {
	field, err := requestjson.Prepare("tools", openaiclient.DefaultTools())
	if err != nil {
		return 0
	}
	return tokenestimate.FromByteCount(len(field.JSON()))
})

func calculateRequestBudget(req llmcontracts.AgentRequest) requestBudget {
	budget := requestBudgetForAgent(req.Agent)
	fixedReq := req
	fixedReq.Message = ""
	fixedReq.ChatHistory = nil
	fixedReq.SummaryInput = nil
	fixedReq.NativeCompactionStateJSON = ""
	fixedReq.NativeCompactionStateRows = nil
	fixedReq.Attachments = nil
	budget.FixedTokens = max(0, estimateModelVisibleRequestTokens(fixedReq)-savedApplicationContextTokens(req))
	rt := llmcontracts.RuntimeToolsFromContext(req.Ctx)
	if !req.DisableTools && (req.AgentDefinition == nil || !req.AgentDefinition.ToolConfig.SkipDefaultTools) && !llmcontracts.RuntimeSkipDefaultTools(rt) {
		budget.FixedTokens += estimateDefaultProviderToolTokens(req.Agent.Provider)
	}
	budget.PendingTokens = estimatedUTF8Tokens(req.Message)
	if req.Agent.Provider == models.ProviderOpenAI {
		budget.HistoryTokens, budget.NativeStateTokens = llmopenai.EstimateContinuationReplayTokens(req.Ctx, req.ChatHistory, req.NativeState())
	} else {
		budget.NativeStateTokens = estimateNativeStateTokens(req)
		budget.HistoryTokens = estimateHistoryTokensContext(req.Ctx, req.Agent.Provider, req.ChatHistory)
	}
	budget.HistoryTokens += estimateSummaryInputTokensContext(req.Ctx, req.Agent.Provider, req.SummaryInput)
	for _, att := range req.Attachments {
		budget.AttachmentTokens += estimateRequestAttachmentTokens(req, att)
	}
	return budget
}

func estimateRequestAttachmentTokens(req llmcontracts.AgentRequest, att models.Attachment) int {
	return estimateAttachmentTokens(req.Agent.Provider, att)
}

// Image payload bytes are not text tokens. Match the harness estimates for
// the image modes we send: OpenAI detail:auto and Anthropic image blocks.
// Compatible providers use a 2,000-token fallback, not an exact model charge.
// Attachment does not currently expose OpenAI original-detail images.
func estimateAttachmentTokens(provider models.LLMProvider, att models.Attachment) int {
	metadata := estimatedUTF8Tokens(att.FileName) + estimatedUTF8Tokens(att.MediaType) + estimatedUTF8Tokens(att.FilePath)
	if !llmattachment.DirectImage(att) {
		return estimatedUTF8Tokens(llmattachment.Reference(att)) + estimatedUTF8Tokens(att.FileName)*2 + 32
	}
	if provider == models.ProviderOpenAI {
		return metadata + 1844
	}
	return metadata + 2000
}

func estimateExecutionTokens(exec models.Execution) int {
	total := estimatedUTF8Tokens(exec.PromptSent) + estimatedUTF8Tokens(exec.Output) + estimatedUTF8Tokens(exec.ErrorMessage) + estimatedUTF8Tokens(exec.ReasoningContent)
	for _, replay := range exec.ReplayMessages {
		total += estimatedUTF8Tokens(replay.UserContent) + estimatedUTF8Tokens(replay.AssistantContent) + estimatedUTF8Tokens(replay.ReasoningContent) + tokenestimate.FromByteCount(replay.TranscriptBytes())
	}
	return total
}

func estimateHistoryTokens(provider models.LLMProvider, history []models.Execution) int {
	return estimateHistoryTokensContext(context.Background(), provider, history)
}

func estimateHistoryTokensContext(ctx context.Context, provider models.LLMProvider, history []models.Execution) int {
	if provider == models.ProviderOpenAICompatible || provider == models.ProviderOllama {
		return llmopenai_compatible.EstimateHistoryTokensContext(ctx, history)
	}
	if provider == models.ProviderOpenAI {
		return llmopenai.EstimateHistoryTokens(history)
	}
	if provider == models.ProviderAnthropic {
		return llmanthropic.EstimateHistoryTokensContext(ctx, history)
	}
	if provider == models.ProviderGemini {
		return llmgemini.EstimateHistoryTokensContext(ctx, history)
	}
	total := 0
	for _, exec := range history {
		total += estimateExecutionTokens(exec)
		for _, replay := range exec.ReplayMessages {
			imageType, imageTokens := "image_url", 2000
			if provider == models.ProviderAnthropic {
				imageType = "image"
			}
			if replay.TranscriptJSON == "" && replay.Rows != nil && replay.Rows.Format == "array" && !replay.Rows.NullItems {
				if tokens, err := tokenestimate.FromRows(replay.Rows.Items, imageType, imageTokens, "content_blocks", "image_content"); err == nil {
					total += tokens - tokenestimate.FromByteCount(replay.TranscriptBytes())
				}
			} else if replay.TranscriptJSON == "" && replay.Rows != nil && replay.Rows.Format == "envelope" && replay.Rows.ItemsKey == "messages" && !hasOtherMessageField(replay.Rows.Envelope) {
				if tokens, err := tokenestimate.FromEnvelopeRows(replay.TranscriptBytes(), replay.Rows.Items, imageType, imageTokens); err == nil {
					total += tokens - tokenestimate.FromByteCount(replay.TranscriptBytes())
				}
			} else if raw := replay.FullTranscriptJSON(); raw != "" {
				if tokens, err := estimateReplayTranscriptImageTokens(raw, imageType, imageTokens); err == nil {
					total += tokens - estimatedUTF8Tokens(raw)
				}
			}
		}
	}
	return total
}

// Stored completion transcripts are message arrays, while provider admission
// expects a request object. Normalize only that envelope and image content field.
func estimateReplayTranscriptImageTokens(raw, imageType string, imageTokens int) (int, error) {
	return tokenestimate.FromLegacyTranscript([]byte(raw), imageType, imageTokens)
}

func historyNeedsCompaction(b requestBudget, triggerLimit int) bool {
	if b.HistoryTokens+b.NativeStateTokens == 0 {
		return false
	}
	if b.FixedTokens+b.HistoryTokens+b.NativeStateTokens >= triggerLimit {
		return true
	}
	// If pending input cannot fit by itself, compaction cannot solve that
	// condition. Externalize or reject it before considering combined pressure.
	if pendingInputInfeasible(b) {
		return false
	}
	return b.TotalInputTokens() >= triggerLimit && b.HistoryTokens+b.NativeStateTokens >= max(256, triggerLimit/20)
}

func pendingInputInfeasible(b requestBudget) bool {
	return b.FixedTokens+b.PendingTokens+b.AttachmentTokens > b.SafeInputLimit
}

func providerSupportsArtifactReader(req llmcontracts.AgentRequest) bool {
	if strings.TrimSpace(req.WorkDir) == "" || req.DisableTools {
		return false
	}
	switch req.Agent.Provider {
	case models.ProviderOpenAI, models.ProviderAnthropic, models.ProviderOpenAICompatible, models.ProviderOllama, models.ProviderGemini:
		return true
	default:
		return false
	}
}

func artifactReaderRuntime(path string) *llmcontracts.RuntimeTools {
	return &llmcontracts.RuntimeTools{
		Definitions: []llmcontracts.RuntimeToolDefinition{{
			Name: oversizedInputReaderTool, Access: llmcontracts.RuntimeToolAccessRead,
			Description: "Read one bounded byte range from the oversized current input artifact. Use targeted offsets and never request the entire file.",
			Schema:      artifactReaderSchema,
		}},
		Executor: func(_ context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
			if name != oversizedInputReaderTool {
				return "", false, false, nil
			}
			var args struct {
				Offset int64 `json:"offset"`
				Limit  int   `json:"limit"`
			}
			if err := json.Unmarshal(input, &args); err != nil {
				return "", true, true, err
			}
			if args.Offset < 0 || args.Limit < 1 || args.Limit > maxArtifactReadBytes {
				return "", true, true, fmt.Errorf("offset must be non-negative and limit must be between 1 and %d", maxArtifactReadBytes)
			}
			file, err := os.Open(path)
			if err != nil {
				return "", true, true, err
			}
			defer file.Close()
			if _, err := file.Seek(args.Offset, io.SeekStart); err != nil {
				return "", true, true, err
			}
			buf := make([]byte, args.Limit)
			n, err := file.Read(buf)
			if err != nil && err != io.EOF {
				return "", true, true, err
			}
			return string(buf[:n]), true, false, nil
		},
		Filter: func(name string) (bool, bool) {
			if name == oversizedInputReaderTool {
				return true, true
			}
			return false, false
		},
	}
}

func (s *LLMService) preparePendingInputWithBudget(req llmcontracts.AgentRequest, budget requestBudget) (llmcontracts.AgentRequest, bool, func(), error) {
	if !pendingInputInfeasible(budget) {
		return req, false, func() {}, nil
	}
	if !providerSupportsArtifactReader(req) {
		return req, false, func() {}, llmcontracts.NewCategorizedError(llmcontracts.ErrorPendingInputInfeasible, "request preflight", fmt.Errorf("current request requires %d tokens (instructions/tools=%d, message=%d, attachments=%d); safe input limit is %d and no authorized artifact reader is available", budget.FixedTokens+budget.PendingTokens+budget.AttachmentTokens, budget.FixedTokens, budget.PendingTokens, budget.AttachmentTokens, budget.SafeInputLimit))
	}
	root := ""
	if s != nil {
		root = strings.TrimSpace(s.globalSkillRoot)
	}
	if root == "" {
		root = strings.TrimSpace(os.Getenv("OPENVIBELY_APP_DATA_DIR"))
	}
	if root == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return req, false, func() {}, llmcontracts.NewCategorizedError(llmcontracts.ErrorPendingInputInfeasible, "artifact root", err)
		}
		root = filepath.Join(home, ".openvibely")
	}
	// Artifact identities may refer to lifecycle_executions, not executions.
	// Keep them separate from ExecID, which also owns persisted conversations.
	id := strings.TrimSpace(llmcontracts.ArtifactExecutionIDFromContext(req.Ctx))
	if id == "" {
		id = strings.TrimSpace(req.ExecID)
	}
	if id == "" || filepath.Base(id) != id || id == "." || id == ".." {
		return req, false, func() {}, llmcontracts.NewCategorizedError(llmcontracts.ErrorPendingInputInfeasible, "artifact identity", fmt.Errorf("execution id is unavailable or unsafe"))
	}
	dir := filepath.Join(root, "task-inputs", id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return req, false, func() {}, llmcontracts.NewCategorizedError(llmcontracts.ErrorPendingInputInfeasible, "create input artifact", err)
	}
	cleanup := func() {
		if err := os.RemoveAll(dir); err != nil {
			applog.Infof("[agent-svc] cleanup oversized input artifact exec=%s: %v", id, err)
		}
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		cleanup()
		return req, false, func() {}, llmcontracts.NewCategorizedError(llmcontracts.ErrorPendingInputInfeasible, "secure input artifact directory", err)
	}
	path := filepath.Join(dir, "prompt.txt")
	if err := os.WriteFile(path, []byte(req.Message), 0o600); err != nil {
		cleanup()
		return req, false, func() {}, llmcontracts.NewCategorizedError(llmcontracts.ErrorPendingInputInfeasible, "write input artifact", err)
	}
	original := req.Message
	lines := 0
	if original != "" {
		lines = strings.Count(original, "\n") + 1
	}
	head := takePrefixBytes([]rune(original), pendingInputSampleBytes)
	tail := takeSuffixBytes([]rune(original), pendingInputSampleBytes)
	req.Ctx = llmcontracts.WithRuntimeTools(req.Ctx, llmcontracts.CompositeRuntimeTools(artifactReaderRuntime(path), llmcontracts.RuntimeToolsFromContext(req.Ctx)))
	req.Message = fmt.Sprintf("The user supplied an oversized input. The complete original remains stored in the execution record.\n\nFull input:\n  %s\n\nBytes:\n  %d\n\nLines:\n  %d\n\nUse %s with targeted offsets and bounded reads. Do not load the complete artifact into a single model request.\n\nBeginning sample:\n%s\n\nEnding sample:\n%s", path, len([]byte(original)), lines, oversizedInputReaderTool, head, tail)
	return req, true, cleanup, nil
}

func ensureRequestFitsWithBudget(req llmcontracts.AgentRequest, budget requestBudget, op string) error {
	if budget.TotalInputTokens() <= budget.SafeInputLimit {
		return nil
	}
	return llmcontracts.NewCategorizedError(llmcontracts.ErrorContextWindowExceeded, op, fmt.Errorf("complete request requires %d input tokens; safe limit is %d (fixed=%d history=%d native=%d pending=%d attachments=%d reserve=%d safety=%d)", budget.TotalInputTokens(), budget.SafeInputLimit, budget.FixedTokens, budget.HistoryTokens, budget.NativeStateTokens, budget.PendingTokens, budget.AttachmentTokens, budget.ReservedOutputTokens, budget.SafetyMargin))
}

func openAIContextWindow(model string) int {
	if spec, ok := models.LookupModel(models.ProviderOpenAI, model); ok && spec.ContextWindow > 0 {
		return spec.ContextWindow
	}
	return defaultOpenAIContextWindow
}

func estimateNativeStateTokens(req llmcontracts.AgentRequest) int {
	if req.Agent.Provider == models.ProviderAnthropic {
		return anthropicclient.EstimateNativeCompactionReplayTokens(req.Ctx, req.NativeState())
	}
	return estimatedUTF8Tokens(req.NativeState().FullTranscriptJSON())
}

func estimateModelVisibleRequestTokens(req llmcontracts.AgentRequest) int {
	total := estimatedUTF8Tokens(req.Message)
	if req.Agent.Provider == models.ProviderOpenAI {
		history, native := llmopenai.EstimateContinuationReplayTokens(req.Ctx, req.ChatHistory, req.NativeState())
		total += history + native
	} else {
		total += estimateNativeStateTokens(req) + estimateHistoryTokensContext(req.Ctx, req.Agent.Provider, req.ChatHistory)
	}
	total += estimatedUTF8Tokens(attachmentcontext.Text(req.Ctx))
	total += estimatedUTF8Tokens(channelcontext.Text(req.Ctx))
	total += estimatedUTF8Tokens(managedcontext.Text(req.Ctx))
	total += estimateProviderSystemPromptTokens(req)
	if !req.RawDirectPrompt && !req.LifecycleHookCall {
		total += estimatedUTF8Tokens(executionenv.Context(req.WorkDir))
	}
	total += estimateRuntimeToolDefinitionTokens(llmcontracts.RuntimeToolsFromContext(req.Ctx))
	total += estimateAgentDefinitionTokens(req.AgentDefinition)
	for _, att := range req.Attachments {
		total += estimateRequestAttachmentTokens(req, att)
	}
	total += estimateSummaryInputTokensContext(req.Ctx, req.Agent.Provider, req.SummaryInput)
	return total - savedApplicationContextTokens(req)
}

func estimateProviderSystemPromptTokens(req llmcontracts.AgentRequest) int {
	return estimatedUTF8Tokens(providerSystemPrompt(req))
}

// Render the system instructions separately from the conversation so summary
// calls can retain the original task/chat instructions without prompt wrapping.
func providerSystemPrompt(req llmcontracts.AgentRequest) string {
	if prompt, ok := llmcontracts.SummarySystemPromptFromContext(req.Ctx); ok {
		return prompt
	}
	agentPrompt := func() string {
		switch req.Agent.Provider {
		case models.ProviderOpenAI:
			return llmprompt.BuildCodexAgentSystemPrompt(req.Agent.Model, req.ProjectInstructions, req.WorkDir)
		case models.ProviderGemini:
			return llmprompt.BuildGoogleAgentSystemPrompt(llmgemini.BaseSystemPrompt(req), req.ProjectInstructions, req.WorkDir)
		case models.ProviderAnthropic:
			return llmprompt.BuildAnthropicAgentSystemPrompt(req.Agent.Model, req.ProjectInstructions, req.WorkDir)
		case models.ProviderOpenAICompatible, models.ProviderOllama:
			return llmprompt.BuildCompatibleAgentSystemPromptWithTools(req.Agent.Model, req.ProjectInstructions, llmopenai_compatible.PromptToolNames(req), req.WorkDir)
		default:
			return llmprompt.BuildAgentSystemPrompt(req.ProjectInstructions, req.WorkDir)
		}
	}
	switch req.Operation {
	case llmcontracts.OperationStreaming:
		if req.Followup || req.ChatHistory != nil || req.ChatMode == models.ChatModeOrchestrate || req.ChatMode == models.ChatModePlan {
			base := llmprompt.BuildChatSystemPrompt(req.Followup, req.ChatMode, req.ChatSystemContext, false)
			switch req.Agent.Provider {
			case models.ProviderOpenAI:
				base = llmprompt.BuildCodexChatSystemPrompt(req.Agent.Model, req.Followup, req.ChatMode, req.ChatSystemContext, false)
				if !req.Followup && req.Agent.IsOpenAIOAuth() {
					base = llmprompt.BuildOpenAIOAuthSystemPrompt(base)
				}
			case models.ProviderGemini:
				base = llmprompt.BuildGoogleChatSystemPrompt(llmgemini.BaseSystemPrompt(req), req.Followup, req.ChatMode, req.ChatSystemContext, false)
			case models.ProviderAnthropic:
				base = llmprompt.BuildAnthropicChatSystemPrompt(req.Agent.Model, req.Followup, req.ChatMode, req.ChatSystemContext, false)
			case models.ProviderOpenAICompatible, models.ProviderOllama:
				base = llmprompt.BuildCompatibleChatSystemPrompt(req.Agent.Model, req.Followup, req.ChatMode, req.ChatSystemContext, false, llmopenai_compatible.PromptToolNames(req)...)
			}
			if req.ChatMode == models.ChatModeOrchestrate && !req.Followup {
				rt := llmcontracts.RuntimeToolsFromContext(req.Ctx)
				base = llmprompt.ApplyChatActionToolMode(base, rt.DefinitionNames())
			}
			return base
		}
		return agentPrompt() + llmprompt.BuildTaskStatusInstructions()
	case llmcontracts.OperationTask:
		return agentPrompt() + llmprompt.BuildTaskStatusInstructions()
	case llmcontracts.OperationDirect:
		if req.RawDirectPrompt {
			return ""
		}
		if req.LifecycleHookCall {
			base := req.ProjectInstructions
			if req.Agent.IsOpenAIOAuth() {
				base = llmprompt.BuildOpenAIOAuthSystemPrompt(base)
			}
			return base
		}
		return agentPrompt()
	default:
		return ""
	}
}

func estimateRuntimeToolDefinitionTokens(rt *llmcontracts.RuntimeTools) int {
	if rt == nil {
		return 0
	}
	total := 0
	for _, def := range rt.Definitions {
		total += estimatedUTF8Tokens(def.Name) + estimatedUTF8Tokens(def.Description) + tokenestimate.FromByteCount(len(def.ParameterSchema())) + estimatedUTF8Tokens(string(def.Access))
	}
	return total
}

func estimateAgentDefinitionTokens(agentDef *models.Agent) int {
	if agentDef == nil {
		return 0
	}
	total := estimatedUTF8Tokens(agentDef.Name) + estimatedUTF8Tokens(agentDef.Description) + estimatedUTF8Tokens(agentDef.SystemPrompt) + estimatedUTF8Tokens(strings.Join(agentDef.Tools, "\n"))
	for _, skill := range agentDef.Skills {
		total += estimatedUTF8Tokens(skill.Name) + estimatedUTF8Tokens(skill.Description) + estimatedUTF8Tokens(skill.Tools) + estimatedUTF8Tokens(skill.Content)
	}
	for _, scoped := range agentDef.ToolConfig.ScopedFiles {
		total += estimatedUTF8Tokens(scoped.Directory) + estimatedUTF8Tokens(strings.Join(scoped.Permissions, "\n"))
	}
	return total
}

func (s *LLMService) callProviderWithContextCompactionFallback(adapter ProviderAdapter, req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
	if s == nil || s.execRepo == nil || contextCompactionFallbackDisabled(req.Ctx) {
		return s.callProviderWithCompaction(adapter, req)
	}
	scope, ok := s.compactionScopeForRequest(req)
	if !ok {
		return s.callProviderWithCompaction(adapter, req)
	}
	model := req.Agent.Model
	if req.AgentDefinition != nil && req.AgentDefinition.Model != "" && req.AgentDefinition.Model != "inherit" {
		model = req.AgentDefinition.Model
	}
	key := strings.Join([]string{req.Agent.ID, string(req.Agent.Provider), model, req.Agent.BaseURL, string(req.Agent.AuthMethod)}, "|")
	baseline, err := s.execRepo.GetChatContextUsage(req.Ctx, scope.Type, scope.ID, key)
	if err == nil && baseline != nil {
		req.ContextTokenEstimate = estimateContextFromReportedUsage(req, *baseline)
	}
	res, err := s.callProviderWithCompaction(adapter, req)
	if err == nil && req.ExecID != "" {
		usage := models.ChatContextUsage{SourceExecutionID: req.ExecID, ContextTokens: res.Usage.LastContextTokens, OverheadTokens: requestContextOverhead(req)}
		if saveErr := s.execRepo.SaveChatContextUsage(req.Ctx, scope.Type, scope.ID, key, usage); saveErr != nil {
			applog.Infof("[agent-svc] persist context usage: %v", saveErr)
		}
	}
	return res, err
}

func requestContextOverhead(req llmcontracts.AgentRequest) int {
	req.Message = ""
	if req.ChatHistory != nil {
		req.ChatHistory = []models.Execution{}
	}
	req.Attachments = nil
	req.NativeCompactionStateJSON = ""
	req.NativeCompactionStateRows = nil
	return estimateModelVisibleRequestTokens(req)
}

func estimateContextFromReportedUsage(req llmcontracts.AgentRequest, baseline models.ChatContextUsage) int {
	if baseline.ContextTokens <= 0 || baseline.SourceExecutionID == "" {
		return 0
	}
	for i, item := range req.ChatHistory {
		if item.ID != baseline.SourceExecutionID {
			continue
		}
		for _, later := range req.ChatHistory[i+1:] {
			if later.StartsNewContext {
				return 0
			}
		}
		req.ChatHistory = req.ChatHistory[i+1:]
		req.NativeCompactionStateJSON = ""
		req.NativeCompactionStateRows = nil
		// The reported count already includes the previous system/tools. Only
		// add changes to that overhead and new user/tool content.
		return max(1, baseline.ContextTokens+estimateModelVisibleRequestTokens(req)-baseline.OverheadTokens)
	}
	return 0 // Missing anchor: do not reuse an unrelated or truncated baseline.
}

func resolveProviderRequestForBudget(req llmcontracts.AgentRequest) llmcontracts.AgentRequest {
	if req.ProviderRuntimeResolved {
		return req
	}
	_, runtimeAgentDef := resolveAgentRuntime(req.Ctx, req.AgentDefinition)
	if runtimeAgentDef != nil {
		req.AgentDefinition = runtimeAgentDef
		if model := strings.TrimSpace(runtimeAgentDef.Model); model != "" && model != "inherit" {
			req.Agent.Model = model
		}
	}
	req.ProviderRuntimeResolved = true
	return req
}

func (s *LLMService) callProviderWithCompaction(adapter ProviderAdapter, req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
	if req.Ctx == nil {
		req.Ctx = context.Background()
	}

	req.Ctx = preparedhistory.WithScope(req.Ctx)
	req.Ctx = attachment.WithToolImages(req.Ctx)
	req.Ctx = s.withDependencyProgress(req)
	req.Ctx = s.withSkillDependencyApproval(req)
	if files := s.fileRuntime(req); files != nil {
		req.Ctx = llmcontracts.WithRuntimeTools(req.Ctx, llmcontracts.CompositeRuntimeTools(llmcontracts.RuntimeToolsFromContext(req.Ctx), files))
	}
	req = resolveProviderRequestForBudget(req)
	if turn, ok := req.Ctx.Value(managedTurnKey{}).(managedTurn); ok {
		var agent *models.Agent
		if turn.task.AgentDefinitionID != nil && s.agentRepo != nil {
			agent, _ = s.agentRepo.GetByID(req.Ctx, *turn.task.AgentDefinitionID)
		}
		req.Ctx = context.WithValue(req.Ctx, managedWorkDirKey{}, req.WorkDir)
		req.Ctx = withManagedFileReadAuthorization(req.Ctx, s.projectRepo, turn.task, turn.chat, agent)
		req.Ctx = llmcontracts.WithRuntimeTools(req.Ctx, guardManagedTools(req.Ctx, llmcontracts.RuntimeToolsFromContext(req.Ctx), s.projectRepo, turn.task, turn.chat, agent))
		if !projectManagedPermissions(req.Ctx, s.projectRepo, turn.task.ProjectID).ReadSkills && req.AgentDefinition != nil {
			definition := *req.AgentDefinition
			definition.Skills = nil
			req.AgentDefinition = &definition
		}
	}

	if google, ok := adapter.(*geminiProviderAdapter); ok {
		req.Ctx = google.adapter.PreparePrompt(req)
	}

	installationContinuation := false
	if s.skillInstallationResult != nil && !req.LifecycleHookCall && req.ExecID != "" {
		result, err := s.skillInstallationResult(req.Ctx, req)
		if err != nil {
			return llmcontracts.AgentResult{}, err
		}
		if result != "" {
			req.Message = result
			installationContinuation = strings.HasPrefix(result, llmcontracts.SkillInputResultPrefix)
		}
	}
	req = trackSteeringRecovery(req)
	var replayErr error
	if installationContinuation {
		// Installation completion edits the existing replay before restoration.
		req, replayErr = s.completeReplayHistory(req)
		if replayErr != nil {
			return llmcontracts.AgentResult{}, replayErr
		}
		req, replayErr = s.loadProviderReplayHistory(req)
		if replayErr != nil {
			return llmcontracts.AgentResult{}, replayErr
		}
		req, replayErr = s.completeInstallationTranscript(req)
		if replayErr != nil {
			return llmcontracts.AgentResult{}, replayErr
		}
	}
	// Mixture is virtual. Its adapter resolves concrete reference and aggregator
	// models, then re-enters this budget boundary for each pinned route.
	if req.Agent.Provider == models.ProviderMixture {
		return adapter.Call(req)
	}
	originalHistory := req.ChatHistory
	uncompactedReq := req
	// Apply the saved boundary before conversion can synthesize assistant
	// messages from aggregate execution output already covered by a summary.
	req = s.restoreCompactionCheckpoint(req)
	if req.RestoredCompactionSourceExecutionID == "" && !req.HasNativeState() {
		req, replayErr = s.completeReplayHistory(req)
		if replayErr != nil {
			return llmcontracts.AgentResult{}, replayErr
		}
	}
	// Hydrate only the executions that survive the saved boundary. Full replay
	// remains available on demand if native recovery needs the original history.
	req, replayErr = s.loadProviderReplayHistory(req)
	if replayErr != nil {
		return llmcontracts.AgentResult{}, replayErr
	}
	if req.Agent.Provider != models.ProviderOpenAI {
		recoverySource := req
		needsRecovery := hasOpaqueCompaction(req.ChatHistory)
		req, replayErr = s.recoverPortableProviderHistory(req)
		if replayErr != nil {
			return llmcontracts.AgentResult{}, replayErr
		}
		if needsRecovery {
			return s.callProviderWithTruncatedRecovery(adapter, recoverySource, req)
		}
	}
	// Budget and send the destination provider's actual history format, rather
	// than letting its adapter silently fall back to prompt/answer text.
	req.ChatHistory = normalizeProviderReplay(req.Agent.Provider, req.ChatHistory, false)
	if contextCompactionFallbackDisabled(req.Ctx) {
		budget := calculateRequestBudget(req)
		if err := ensureRequestFitsWithBudget(req, budget, "provider request"); err != nil {
			return llmcontracts.AgentResult{}, err
		}
		res, err := adapter.Call(req)
		if err == nil {
			s.persistNativeCompactionCheckpoint(req, res)
		}
		return res, err
	}
	loadUncompactedHistory := func() ([]models.Execution, error) {
		full, err := s.completeReplayHistory(uncompactedReq)
		if err != nil {
			return nil, err
		}
		loaded, err := s.loadProviderReplayHistory(full)
		if err != nil {
			return nil, err
		}
		return normalizeProviderReplay(req.Agent.Provider, loaded.ChatHistory, false), nil
	}
	compactionStrategy := "none"
	if req.HasNativeState() {
		compactionStrategy = "provider_native_checkpoint"
	} else if req.RestoredCompactionSourceExecutionID != "" {
		compactionStrategy = "textual_checkpoint"
	}
	locallyCompactedBeforeProvider := false
	budget := calculateRequestBudget(req)
	if req.ContextTokenEstimate > 0 {
		// Reported context already includes the restored native state. Only
		// attribute the remainder to history so the checkpoint is not counted twice.
		reportedHistory := req.ContextTokenEstimate - budget.FixedTokens - budget.PendingTokens - budget.AttachmentTokens - budget.NativeStateTokens
		if reportedHistory > budget.HistoryTokens {
			budget.HistoryTokens = reportedHistory
		}
	}
	limits := compactionLimitsForAgent(req.Agent)
	if budget.SafeInputLimit < limits.TriggerLimit {
		limits.TriggerLimit = budget.SafeInputLimit
	}
	historyPressure := historyNeedsCompaction(budget, limits.TriggerLimit)
	triggered, used := historyPressure, budget.TotalInputTokens()
	if limits.TriggerLimit > 0 {
		req.NativeCompactionTokenThreshold = limits.TriggerLimit
		req.Agent.CompactionThreshold = limits.TriggerLimit
	}
	req = applyNativeCompactionSupport(req)
	if triggered && providerSupportsNativeCompaction(req.Agent) && !req.DisableNativeCompaction && !req.Agent.DisableNativeCompaction {
		req.ForceNativeCompaction = true
		req.Agent.ForceNativeCompaction = true
		compactionStrategy = "provider_native"
	}
	if triggered && shouldUseLocalSummaryBeforeProvider(req) {
		originalReq := req
		if req.HasNativeState() {
			if req.Agent.Provider == models.ProviderAnthropic {
				history, err := portableAnthropicReplayCheckpoint(req.NativeState())
				if err != nil {
					return llmcontracts.AgentResult{}, llmcontracts.NewCategorizedError(llmcontracts.ErrorLocalCompactionFailed, "read Anthropic checkpoint for summary", err)
				}
				// Native state precedes the executions restored after its boundary.
				// Include its readable summary and continuation before clearing it.
				req.ChatHistory = append(history, req.ChatHistory...)
			} else {
				req.ChatHistory, replayErr = loadUncompactedHistory()
				if replayErr != nil {
					return llmcontracts.AgentResult{}, replayErr
				}
				originalReq = req
				originalReq.NativeCompactionStateJSON = ""
				originalReq.NativeCompactionStateRows = nil
			}
			req.NativeCompactionStateJSON = ""
			req.NativeCompactionStateRows = nil
		}
		compacted, compactErr := s.compactRequestHistoryWithLocalSummary(adapter, req)
		if compactErr != nil {
			applog.Infof("[agent-svc] proactive context compaction failed provider=%s model=%s tokens=%d trigger=%d failure_category=%s", req.Agent.Provider, req.Agent.Model, used, limits.TriggerLimit, contextFailureCategory(compactErr))
			return llmcontracts.AgentResult{}, compactErr
		}
		if err := s.persistCompactionCheckpoint(originalReq, compacted, historyCompactionSummary(compacted.ChatHistory), "local_summary"); err != nil {
			return llmcontracts.AgentResult{}, err
		}
		req = compacted
		budget = calculateRequestBudget(req)
		req.ForceNativeCompaction = false
		req.Agent.ForceNativeCompaction = false
		compactionStrategy = "local_summary"
		locallyCompactedBeforeProvider = true
		applog.Infof("[agent-svc] proactive local context compaction provider=%s model=%s tokens=%d trigger=%d history=%d compacted_history=%d", req.Agent.Provider, req.Agent.Model, used, limits.TriggerLimit, len(originalReq.ChatHistory), len(req.ChatHistory))
	}
	var externalized bool
	var prepErr error
	var cleanupArtifact func()
	req, externalized, cleanupArtifact, prepErr = s.preparePendingInputWithBudget(req, budget)
	if prepErr != nil {
		logContextFailureWithBudget(req, prepErr, budget)
		return llmcontracts.AgentResult{}, prepErr
	}
	defer cleanupArtifact()
	if externalized {
		budget = calculateRequestBudget(req)
	}
	nativeHistoryOnlyCompaction := providerSupportsNativeCompaction(req.Agent) && (req.ForceNativeCompaction || req.Agent.ForceNativeCompaction)
	if !nativeHistoryOnlyCompaction {
		if err := ensureRequestFitsWithBudget(req, budget, "provider request"); err != nil {
			logContextFailureWithBudget(req, err, budget)
			return llmcontracts.AgentResult{}, err
		}
	} else if pendingInputInfeasible(budget) {
		err := llmcontracts.NewCategorizedError(llmcontracts.ErrorPendingInputInfeasible, "native compaction continuation", fmt.Errorf("pending request remains infeasible after preprocessing"))
		logContextFailureWithBudget(req, err, budget)
		return llmcontracts.AgentResult{}, err
	}
	logContextDecisionWithBudget(originalHistory, req, compactionStrategy, externalized, nil, budget)
	res, err := adapter.Call(req)
	recordProviderRecovery(req, err)
	err = categorizeProviderError(err)
	if err != nil {
		logContextFailureWithBudget(req, err, budget)
	}
	if err == nil {
		s.persistNativeCompactionCheckpoint(req, res)
		return res, nil
	}
	// Preserve Anthropic's readable checkpoint when switching to a text
	// summary. OpenAI's opaque state instead requires the original transcript,
	// including when the checkpoint consumed every prior execution.
	if req.HasNativeState() && (nativeCompactionFailure(err) || recognizedContextLengthError(err)) {
		if req.Agent.Provider == models.ProviderAnthropic {
			checkpoint, err := portableAnthropicReplayCheckpoint(req.NativeState())
			if err != nil {
				return llmcontracts.AgentResult{}, err
			}
			req.ChatHistory = append(checkpoint, req.ChatHistory...)
		} else {
			req.ChatHistory, replayErr = loadUncompactedHistory()
			if replayErr != nil {
				return llmcontracts.AgentResult{}, replayErr
			}
		}
		req.NativeCompactionStateJSON = ""
		req.NativeCompactionStateRows = nil
	}
	req = restoreCurrentSteeringForRecovery(req)
	if locallyCompactedBeforeProvider && recognizedContextLengthError(err) {
		applog.Infof("[agent-svc] compacted provider retry exceeded context; failure_category=%s", contextFailureCategory(err))
		return res, err
	}
	if providerSupportsNativeCompaction(req.Agent) && (nativeCompactionFailure(err) || recognizedContextLengthError(err)) && len(req.ChatHistory) > 0 {
		fallback, fallbackErr := s.callNativeCompactionFallback(adapter, req, err)
		// A completed native attempt may be billed even when it produced no
		// usable checkpoint. Keep those charges without replacing the retry's
		// current-context size or native state.
		fallback.Usage = llmusage.AddBilled(fallback.Usage, res.Usage)
		return fallback, fallbackErr
	}
	if recognizedContextLengthError(err) && len(req.ChatHistory) > 0 {
		compacted, compactErr := s.compactRequestHistoryWithLocalSummary(adapter, req, err)
		if compactErr != nil {
			applog.Infof("[agent-svc] context compaction fallback failed; failure_category=%s", contextFailureCategory(compactErr))
			return llmcontracts.AgentResult{}, compactErr
		}
		if err := s.persistCompactionCheckpoint(req, compacted, historyCompactionSummary(compacted.ChatHistory), "local_summary"); err != nil {
			return llmcontracts.AgentResult{}, err
		}
		applog.Infof("[agent-svc] retrying provider call once after local context compaction provider=%s model=%s history=%d compacted_history=%d", req.Agent.Provider, req.Agent.Model, len(req.ChatHistory), len(compacted.ChatHistory))
		return s.callCompactedRetry(adapter, req, compacted, err)
	}
	return res, err
}

func applyNativeCompactionSupport(req llmcontracts.AgentRequest) llmcontracts.AgentRequest {
	if !providerSupportsNativeCompaction(req.Agent) || knownNativeCompactionUnsupported(req.Agent) {
		req.DisableNativeCompaction = true
		req.Agent.DisableNativeCompaction = true
	}
	return req
}

func (s *LLMService) callNativeCompactionFallback(adapter ProviderAdapter, req llmcontracts.AgentRequest, err error) (llmcontracts.AgentResult, error) {
	if nativeCompactionUnsupportedError(err) {
		knownUnsupportedNativeCompaction.Store(nativeCompactionSessionKey(req.Agent), true)
	}
	compactedReq := req
	compactedReq.DisableNativeCompaction = true
	compactedReq.Agent.DisableNativeCompaction = true
	compacted, compactErr := s.compactRequestHistoryWithLocalSummary(adapter, compactedReq, err)
	if compactErr != nil {
		applog.Infof("[agent-svc] native-to-local context compaction fallback failed; failure_category=%s", contextFailureCategory(compactErr))
		return llmcontracts.AgentResult{}, compactErr
	}
	if err := s.persistCompactionCheckpoint(req, compacted, historyCompactionSummary(compacted.ChatHistory), "local_summary"); err != nil {
		return llmcontracts.AgentResult{}, err
	}
	applog.Infof("[agent-svc] retrying provider call once after native-to-local context compaction provider=%s model=%s history=%d compacted_history=%d", req.Agent.Provider, req.Agent.Model, len(req.ChatHistory), len(compacted.ChatHistory))
	return s.callCompactedRetry(adapter, req, compacted, err)
}

func (s *LLMService) restoreCompactionCheckpoint(req llmcontracts.AgentRequest) llmcontracts.AgentRequest {
	req.RestoredCompactionSourceExecutionID = ""
	scope, ok := s.compactionScopeForRequest(req)
	if !ok || s == nil || s.execRepo == nil {
		return req
	}
	checkpoint, prepared, err := s.loadActiveCheckpoint(persistence.WithCheckpointRows(req.Ctx), scope.Type, scope.ID)
	if err != nil {
		applog.Infof("[agent-svc] restore context compaction checkpoint failed scope=%s:%s: %v", scope.Type, scope.ID, err)
		return req
	}
	if checkpoint == nil || (len(checkpoint.History) == 0 && !checkpoint.HasNativeState() && strings.TrimSpace(checkpoint.ProviderSessionStateJSON) == "") {
		return req
	}
	compatible := checkpoint.CompatibilityKey == providerCompatibilityKey(req.Agent) &&
		(checkpoint.ModelConfigID == "" || req.Agent.ID == "" || checkpoint.ModelConfigID == req.Agent.ID)
	if !compatible && checkpoint.HasNativeState() && checkpoint.Strategy != "anthropic_context_management" {
		return req
	}
	// Extend only as far as the saved boundary. Keep the original request intact
	// if a clear-context boundary invalidates this checkpoint.
	expanded, err := s.checkpointReplayHistory(req, scope, checkpoint)
	if err != nil {
		applog.Infof("[agent-svc] read checkpoint history range: %v", err)
		return req
	}
	if !s.checkpointWithinCurrentContext(expanded, scope, checkpoint) {
		return req
	}
	req = expanded
	// Readable history remains portable even when the row also holds reasoning
	// settings. Reject incompatible native compaction, but only clear session
	// settings in the restored copy; do not discard its readable history.
	if compatible && prepared != nil {
		req.Ctx = prepared.Context(req.Ctx)
	}
	if !compatible {
		if checkpoint.HasNativeState() {
			if checkpoint.Strategy != "anthropic_context_management" {
				return req
			}
			history, err := portableAnthropicReplayCheckpoint(checkpoint.NativeState())
			if err != nil {
				applog.Infof("[agent-svc] convert Anthropic checkpoint: %v", err)
				return req
			}
			checkpoint.History = normalizeProviderReplay(req.Agent.Provider, history, false)
			checkpoint.ProviderStateJSON = ""
			checkpoint.ProviderStateRows = nil
			checkpoint.ProviderSessionStateJSON = ""
			checkpoint.Strategy = "provider_recovery"
			checkpoint.ModelConfigID = req.Agent.ID
			checkpoint.CompatibilityKey = providerCompatibilityKey(req.Agent)
			if err := s.execRepo.UpsertChatCompactionCheckpoint(req.Ctx, *checkpoint); err != nil {
				applog.Infof("[agent-svc] persist converted Anthropic checkpoint: %v", err)
			}
		}
		checkpoint.ProviderSessionStateJSON = ""
	}
	if checkpoint.Strategy == "local_summary_inflight" {
		// In-flight summaries need the source continuation to distinguish a full
		// Responses snapshot from a delta or an explicitly empty continuation.
		// Load just that execution before selecting the replacement history.
		for i, execution := range req.ChatHistory {
			if execution.ID != checkpoint.SourceExecutionID {
				continue
			}
			source := req
			source.ChatHistory = []models.Execution{execution}
			loaded, err := s.loadProviderReplayHistory(source)
			if err != nil {
				applog.Infof("[agent-svc] restore checkpoint continuation failed: %v", err)
				return req
			}
			req.ChatHistory = append([]models.Execution(nil), req.ChatHistory...)
			req.ChatHistory[i] = loaded.ChatHistory[0]
			if req.ChatHistory[i].ReplayMessages == nil {
				// Nil means not yet hydrated to loadProviderReplayHistory. Preserve
				// an empty result so the post-restore load cannot reintroduce the
				// aggregate reasoning that restoration deliberately clears below.
				req.ChatHistory[i].ReplayMessages = []models.ExecutionReplayMessage{}
			}
			break
		}
	}
	restored := req
	if len(checkpoint.History) > 0 || checkpoint.HasNativeState() {
		restored.RestoredCompactionSourceExecutionID = checkpoint.SourceExecutionID
	}
	if checkpoint.Strategy == "local_summary_inflight" {
		for i, execution := range req.ChatHistory {
			if execution.ID != checkpoint.SourceExecutionID {
				continue
			}
			for _, replay := range execution.ReplayMessages {
				if replay.HasResponsesInput() {
					restored.ChatHistory = append([]models.Execution(nil), req.ChatHistory[i:]...)
					// This snapshot already contains the summary and continuation.
					// Do not let cross-provider conversion append older UI output.
					clearCompactedExecutionFallback(&restored.ChatHistory[0])
					restored.NativeCompactionStateJSON = ""
					restored.NativeCompactionStateRows = nil
					restored.ProviderSessionStateJSON = checkpoint.ProviderSessionStateJSON
					return restored
				}
			}
		}
	}
	if checkpoint.Strategy == "local_summary" || checkpoint.Strategy == "local_summary_inflight" {
		// Older checkpoints did not mark retained messages explicitly.
		// Keep source IDs on new records; ContextKind prevents hydration.
		for i := range checkpoint.History {
			execution := &checkpoint.History[i]
			if execution.ContextKind == "" {
				execution.ID = ""
				execution.ContextKind = "user"
			}
			if llmprompt.IsCompactionContext(execution.Output) {
				execution.PromptSent = execution.Output
				execution.Output = ""
				execution.ContextKind = "summary"
			}
		}
		checkpoint.History = restoreCompactedApplicationContext(req, checkpoint.History)
	}
	if len(checkpoint.History) > 0 || checkpoint.HasNativeState() {
		restored.ChatHistory = mergeCheckpointHistory(req.ChatHistory, checkpoint.History, checkpoint.SourceExecutionID)
		if checkpoint.Strategy == "local_summary_inflight" {
			for i, execution := range req.ChatHistory {
				if execution.ID == checkpoint.SourceExecutionID {
					// Responses snapshots above contain the complete replacement
					// history. Other providers save only the continuation after
					// recovery, which must follow the saved summary.
					start := i
					emptyContinuation := false
					if len(execution.ReplayMessages) == 1 {
						replay := execution.ReplayMessages[0]
						if replay.TranscriptJSON == "" && replay.Rows != nil {
							emptyContinuation = replay.Rows.Format == "array" && !replay.Rows.NullItems && len(replay.Rows.Items) == 0
						} else {
							emptyContinuation = strings.TrimSpace(replay.TranscriptJSON) == "[]"
						}
					}
					if emptyContinuation {
						// Explicitly empty continuation: do not fall back to the
						// execution's original prompt/output, already summarized.
						start++
					}
					continuation := append([]models.Execution(nil), req.ChatHistory[start:]...)
					if start == i {
						// Only structured replay describes work after compaction.
						// Aggregate UI fields still include the earlier work covered
						// by the summary. Suppress fallback to them in this copy.
						clearCompactedExecutionFallback(&continuation[0])
					}
					restored.ChatHistory = append(append([]models.Execution(nil), checkpoint.History...), continuation...)
					break
				}
			}
		}
	}
	restored.NativeCompactionStateJSON = checkpoint.ProviderStateJSON
	restored.NativeCompactionStateRows = checkpoint.ProviderStateRows
	restored.ProviderSessionStateJSON = checkpoint.ProviderSessionStateJSON
	return restored
}

// A saved checkpoint may precede a scheduled run's clear-context boundary.
// Inspect persisted history too: bounded followup history can omit that boundary.
func (s *LLMService) checkpointWithinCurrentContext(req llmcontracts.AgentRequest, scope compactionScope, checkpoint *models.ChatCompactionCheckpoint) bool {
	sourceID := checkpoint.SourceExecutionID
	if req.ExecID != "" {
		current, err := s.execRepo.GetByID(persistence.WithExecutionMetadata(req.Ctx), req.ExecID)
		if err != nil {
			applog.Infof("[agent-svc] read current context boundary: %v", err)
			return false
		}
		if current != nil && current.StartsNewContext {
			return sourceID == current.ID
		}
	}
	// Session-only rows contain no prior conversation to restore. Avoid paging
	// through the thread merely to validate transport/configuration bookkeeping.
	if len(checkpoint.History) == 0 && !checkpoint.HasNativeState() {
		return true
	}
	inspect := func(history []models.Execution) (bool, bool) {
		for i := len(history) - 1; i >= 0; i-- {
			if sourceID != "" && history[i].ID == sourceID {
				return true, true
			}
			if history[i].StartsNewContext {
				return false, true
			}
		}
		return false, false
	}
	if valid, found := inspect(req.ChatHistory); found {
		return valid
	}
	before := req.ExecID
	for {
		if scope.Type != "task" && scope.Type != "chat_project" {
			return true
		}
		history, err := s.replayHistoryPage(req, scope, "", before)
		if err != nil {
			applog.Infof("[agent-svc] read checkpoint context boundary: %v", err)
			return false
		}
		if valid, found := inspect(history); found {
			return valid
		}
		if len(history) < 100 || history[0].ID == before {
			return true
		}
		before = history[0].ID
	}
}

// Replay is authoritative after an in-turn summary. These aggregate fields
// describe the entire execution, including text produced before compaction.
// Only call on an outgoing copy; preserve the stored output for the UI.
func clearCompactedExecutionFallback(execution *models.Execution) {
	execution.PromptSent = ""
	execution.Output = ""
	execution.ReasoningContent = ""
	execution.ErrorMessage = ""
	execution.Status = models.ExecCompleted
}

func mergeCheckpointHistory(history, checkpoint []models.Execution, sourceExecutionID string) []models.Execution {
	merged := append([]models.Execution(nil), checkpoint...)
	if strings.TrimSpace(sourceExecutionID) == "" {
		return append(merged, history...)
	}
	for i, exec := range history {
		if exec.ID == sourceExecutionID {
			return append(merged, history[i+1:]...)
		}
	}
	return append(merged, history...)
}

func (s *LLMService) persistNativeCompactionCheckpoint(req llmcontracts.AgentRequest, res llmcontracts.AgentResult) {
	s.persistProviderSessionState(req, res.ProviderSessionStateJSON)
	providerStateJSON := strings.TrimSpace(res.NativeCompactionStateJSON)
	if providerStateJSON != "" {
		s.persistNativeProviderStateCheckpoint(req, res.NativeCompactionStrategy, providerStateJSON)
		return
	}
	summary := strings.TrimSpace(res.NativeCompactionSummary)
	if summary == "" || len(req.ChatHistory) == 0 {
		return
	}
	strategy := strings.TrimSpace(res.NativeCompactionStrategy)
	if strategy == "" {
		strategy = "native"
	}
	compacted := req
	compacted.ChatHistory = buildCompactedReplacementHistory(req.ChatHistory, summary)
	s.persistCompactionCheckpoint(req, compacted, summary, strategy)
}

func (s *LLMService) persistProviderSessionState(req llmcontracts.AgentRequest, stateJSON string) {
	stateJSON = strings.TrimSpace(stateJSON)
	if stateJSON == "" || s == nil || s.execRepo == nil {
		return
	}
	scope, ok := s.compactionScopeForRequest(req)
	if !ok {
		return
	}
	if err := s.execRepo.UpsertChatProviderSessionState(req.Ctx, models.ChatCompactionCheckpoint{
		ScopeType: scope.Type, ScopeID: scope.ID, ModelConfigID: req.Agent.ID,
		CompatibilityKey: providerCompatibilityKey(req.Agent), ProviderSessionStateJSON: stateJSON,
	}); err != nil {
		applog.Infof("[agent-svc] persist provider session state failed scope=%s:%s: %v", scope.Type, scope.ID, err)
	}
}

func (s *LLMService) persistNativeProviderStateCheckpoint(req llmcontracts.AgentRequest, strategy, providerStateJSON string) {
	if s == nil || s.execRepo == nil {
		return
	}
	scope, ok := s.compactionScopeForRequest(req)
	if !ok {
		return
	}
	sourceID := strings.TrimSpace(req.ExecID)
	if sourceID == "" && len(req.ChatHistory) > 0 {
		sourceID = req.ChatHistory[len(req.ChatHistory)-1].ID
	}
	if strings.TrimSpace(strategy) == "" {
		strategy = "native"
	}
	if err := s.execRepo.UpsertChatCompactionCheckpoint(req.Ctx, models.ChatCompactionCheckpoint{
		ScopeType: scope.Type, ScopeID: scope.ID, ModelConfigID: req.Agent.ID,
		CompatibilityKey:  providerCompatibilityKey(req.Agent),
		SourceExecutionID: sourceID, Strategy: strategy, ProviderStateJSON: providerStateJSON,
	}); err != nil {
		applog.Infof("[agent-svc] persist native context checkpoint failed scope=%s:%s: %v", scope.Type, scope.ID, err)
	}
}

func (s *LLMService) persistCompactionCheckpoint(originalReq, compactedReq llmcontracts.AgentRequest, summary, strategy string) error {
	if s == nil || s.execRepo == nil || len(compactedReq.ChatHistory) == 0 {
		return nil
	}
	scope, ok := s.compactionScopeForRequest(originalReq)
	if !ok {
		return nil
	}
	sourceID := ""
	if len(originalReq.ChatHistory) > 0 {
		sourceID = originalReq.ChatHistory[len(originalReq.ChatHistory)-1].ID
	}
	if sourceID == "" {
		sourceID = originalReq.RestoredCompactionSourceExecutionID
	}
	if sourceID == "" && originalReq.HasNativeState() {
		// A native checkpoint may cover every loaded execution. Carry its
		// boundary forward so the next followup does not replay covered turns.
		checkpoint, err := s.execRepo.GetChatCompactionCheckpoint(persistence.WithCheckpointRows(originalReq.Ctx), scope.Type, scope.ID)
		if err != nil {
			applog.Infof("[agent-svc] read native checkpoint boundary for summary: %v", err)
			return err
		}
		if checkpoint != nil && checkpoint.NativeState().FullTranscriptJSON() == originalReq.NativeState().FullTranscriptJSON() {
			sourceID = checkpoint.SourceExecutionID
		}
	}
	if strategy == "local_summary" && sourceID != "" && sourceID == originalReq.ExecID {
		strategy = "local_summary_inflight"
	}
	checkpoint := models.ChatCompactionCheckpoint{
		ScopeType:         scope.Type,
		ScopeID:           scope.ID,
		ModelConfigID:     originalReq.Agent.ID,
		CompatibilityKey:  providerCompatibilityKey(originalReq.Agent),
		SourceExecutionID: sourceID, History: compactedReq.ChatHistory,
		Summary:  strings.TrimSpace(summary),
		Strategy: strategy,
	}
	save := s.execRepo.UpsertChatCompactionCheckpoint
	if strategy == "local_summary_inflight" {
		save = s.execRepo.SaveInTurnCompactionCheckpoint
	}
	if err := save(originalReq.Ctx, checkpoint); err != nil {
		applog.Infof("[agent-svc] persist context compaction checkpoint failed scope=%s:%s: %v", scope.Type, scope.ID, err)
		return err
	}
	return nil
}

func (s *LLMService) compactionScopeForRequest(req llmcontracts.AgentRequest) (compactionScope, bool) {
	if scope, ok := parseCompactionTransportScope(req.TransportScope); ok {
		if scope.Type == "chat_project" {
			scope.ID = models.WorkspaceChatScope(req.Ctx, scope.ID)
		}
		return scope, true
	}
	if req.Followup && strings.TrimSpace(req.ExecID) != "" && s != nil && s.execRepo != nil {
		if exec, err := s.execRepo.GetByID(persistence.WithExecutionMetadata(req.Ctx), req.ExecID); err == nil && exec != nil && strings.TrimSpace(exec.TaskID) != "" {
			return compactionScope{Type: "task", ID: strings.TrimSpace(exec.TaskID)}, true
		}
	}
	if strings.TrimSpace(req.ProjectID) != "" && req.Operation == llmcontracts.OperationStreaming && !req.Followup {
		return compactionScope{Type: "chat_project", ID: models.WorkspaceChatScope(req.Ctx, strings.TrimSpace(req.ProjectID))}, true
	}
	return compactionScope{}, false
}

func parseCompactionTransportScope(scope string) (compactionScope, bool) {
	scope = strings.TrimSpace(scope)
	if strings.HasPrefix(scope, "task:") {
		id := strings.TrimSpace(strings.TrimPrefix(scope, "task:"))
		return compactionScope{Type: "task", ID: id}, id != ""
	}
	if strings.HasPrefix(scope, "chat:project:") {
		id := strings.TrimSpace(strings.TrimPrefix(scope, "chat:project:"))
		return compactionScope{Type: "chat_project", ID: id}, id != ""
	}
	return compactionScope{}, false
}

func shouldUseLocalSummaryBeforeProvider(req llmcontracts.AgentRequest) bool {
	if len(req.ChatHistory) == 0 && !req.HasNativeState() {
		return false
	}
	if !providerSupportsNativeCompaction(req.Agent) {
		return true
	}
	return req.DisableNativeCompaction || req.Agent.DisableNativeCompaction || knownNativeCompactionUnsupported(req.Agent)
}

func knownNativeCompactionUnsupported(agent models.LLMConfig) bool {
	_, ok := knownUnsupportedNativeCompaction.Load(nativeCompactionSessionKey(agent))
	return ok
}

func (s *LLMService) callCompactedRetry(adapter ProviderAdapter, originalReq, compactedReq llmcontracts.AgentRequest, trigger error) (llmcontracts.AgentResult, error) {
	compactedReq.ForceNativeCompaction = false
	compactedReq.Agent.ForceNativeCompaction = false
	budget := calculateRequestBudget(compactedReq)
	prepared, externalized, cleanupArtifact, prepErr := s.preparePendingInputWithBudget(compactedReq, budget)
	if prepErr != nil {
		logContextFailureWithBudget(compactedReq, prepErr, budget)
		return llmcontracts.AgentResult{}, prepErr
	}
	defer cleanupArtifact()
	if externalized {
		budget = calculateRequestBudget(prepared)
	}
	if err := ensureRequestFitsWithBudget(prepared, budget, "compacted retry"); err != nil {
		logContextFailureWithBudget(prepared, err, budget)
		return llmcontracts.AgentResult{}, err
	}
	logContextDecisionWithBudget(originalReq.ChatHistory, prepared, "local_summary_retry", externalized, trigger, budget)
	res, err := adapter.Call(prepared)
	recordProviderRecovery(prepared, err)
	err = categorizeProviderError(err)
	if err != nil {
		logContextFailureWithBudget(prepared, err, budget)
	}
	if err == nil {
		s.persistNativeCompactionCheckpoint(prepared, res)
		return res, nil
	}
	if !recognizedContextLengthError(err) {
		return res, err
	}
	applog.Infof("[agent-svc] compacted provider retry exceeded context; failure_category=%s", contextFailureCategory(err))
	return res, err
}

// Hydrate once at the budget boundary, never after history has been trimmed.
func (s *LLMService) loadProviderReplayHistory(req llmcontracts.AgentRequest) (llmcontracts.AgentRequest, error) {
	if (req.Agent.Provider != models.ProviderOpenAI && req.Agent.Provider != models.ProviderAnthropic && req.Agent.Provider != models.ProviderOpenAICompatible && req.Agent.Provider != models.ProviderOllama && req.Agent.Provider != models.ProviderGemini) || s == nil || s.execRepo == nil || len(req.ChatHistory) == 0 {
		return req, nil
	}
	ids := make([]string, 0, len(req.ChatHistory))
	for _, execution := range req.ChatHistory {
		if execution.ReplayMessages == nil && execution.ContextKind == "" {
			ids = append(ids, execution.ID)
		}
	}
	ctx := req.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	replays, err := s.execRepo.ReplayContinuationRowsByExecutionIDs(ctx, ids)
	if err != nil {
		return req, err
	}
	var reasoning map[string]string
	if req.Agent.Provider == models.ProviderOpenAICompatible || req.Agent.Provider == models.ProviderOllama {
		reasoning, err = s.execRepo.ReasoningContentByIDs(ctx, ids)
		if err != nil {
			return req, err
		}
	}
	req.ChatHistory = append([]models.Execution(nil), req.ChatHistory...)
	for i := range req.ChatHistory {
		if req.ChatHistory[i].ReplayMessages == nil && req.ChatHistory[i].ContextKind == "" {
			req.ChatHistory[i].ReplayMessages = replays[req.ChatHistory[i].ID]
			if reasoning != nil {
				req.ChatHistory[i].ReasoningContent = reasoning[req.ChatHistory[i].ID]
			}
		}
	}
	for i := range req.ChatHistory {
		e := &req.ChatHistory[i]
		if !e.ReplayMetadataOnly {
			continue
		}
		e.ReplayMetadataOnly = false
		// An explicit empty slice means selection discarded a covered execution.
		// Only genuinely absent replay requires legacy UI-text fallback.
		if e.ReplayMessages != nil {
			continue
		}
		full, err := s.execRepo.GetByID(req.Ctx, e.ID)
		if err != nil {
			return req, err
		}
		if full != nil {
			e.PromptSent, e.Output, e.ErrorMessage = full.PromptSent, full.Output, full.ErrorMessage
			e.ReasoningContent = full.ReasoningContent
		}
	}
	return req, nil
}

func (s *LLMService) compactRequestHistoryWithLocalSummary(adapter ProviderAdapter, req llmcontracts.AgentRequest, triggerErrors ...error) (compactedRequest llmcontracts.AgentRequest, compactErr error) {
	// This writer completes before the retry adapter seeds its transcript.
	if req.ExecID != "" && s != nil && s.execRepo != nil {
		writer := llmstream.NewStructuredWriterWithPublisher(req.ExecID, "", s.execRepo, req.Ctx, 500*time.Millisecond, s.executionStreamHub)
		finish := llmcontracts.BeginCompaction(llmstream.CompactionReporter(writer, nil))
		defer func() {
			finish(compactErr == nil)
			writer.Flush()
			compactErr = errors.Join(compactErr, writer.PersistenceError())
			writer.Stop()
		}()
	}
	req = restoreCurrentSteeringForRecovery(req)
	history := append([]models.Execution(nil), req.ChatHistory...)
	var trigger error
	if len(triggerErrors) > 0 {
		trigger = triggerErrors[0]
	}
	summaryBase := req
	summaryCtx := req.Ctx
	if summaryCtx == nil {
		summaryCtx = context.Background()
	}
	summaryCtx, cancelSummary := context.WithCancel(summaryCtx)
	summaryBase.Ctx = summaryCtx
	defer cancelSummary()
	summaryBase.TransportScope = fmt.Sprintf("compaction:%s:%d", req.ExecID, time.Now().UnixNano())
	summary, err := s.localSummaryCompaction(adapter, summaryBase, history, trigger)
	if err != nil {
		return llmcontracts.AgentRequest{}, err
	}
	compacted := req
	// Retain user messages from the original history, including messages removed
	// only to make the summarization request fit.
	compacted.ChatHistory = buildCompactedReplacementHistory(history, summary)
	compacted.NativeCompactionStateJSON = ""
	compacted.NativeCompactionStateRows = nil
	compacted.ForceNativeCompaction = false
	compacted.Agent.ForceNativeCompaction = false
	compacted.ChatHistory = restoreCompactedApplicationContext(compacted, compacted.ChatHistory, history)
	compacted.Ctx = llmcontracts.WithNativeCompactionStateJSON(compacted.Ctx, "")
	return compacted, nil
}

func (s *LLMService) localSummaryCompaction(adapter ProviderAdapter, req llmcontracts.AgentRequest, history []models.Execution, triggers ...error) (string, error) {
	var trigger error
	if len(triggers) > 0 {
		trigger = triggers[0]
	}
	// Render before changing operation or removing tool/agent metadata. Chat
	// and task calls have different system instructions; retain the original kind.
	original := prepareAgentRuntimeRequest(req)
	if original.Operation == llmcontracts.OperationStreaming && original.Agent.Provider != models.ProviderAnthropic && !requestUsesChatStreaming(original) {
		original.Operation = llmcontracts.OperationTask
	}
	if original.WorkDir == "" && original.Agent.Provider != models.ProviderAnthropic {
		original.WorkDir = "."
	}
	systemPrompt := providerSystemPrompt(original)
	summaryReq := req
	summaryReq.NativeCompactionStateJSON = ""
	summaryReq.NativeCompactionStateRows = nil
	summaryReq.ProviderSessionStateJSON = ""
	summaryReq.ContextTokenEstimate = 0
	summaryReq.Ctx = llmcontracts.WithoutRuntimeTools(withoutContextCompactionFallback(req.Ctx))
	summaryReq.Ctx = llmcontracts.WithInitialSteeringCommit(summaryReq.Ctx, nil)
	summaryReq.Ctx = llmcontracts.WithResponsesRecovery(summaryReq.Ctx, nil)
	summaryReq.Ctx = llmcontracts.WithoutHistoryContinuation(summaryReq.Ctx)
	// Only the working turn may receive or acknowledge live mail.
	summaryReq.Ctx = llmcontracts.WithMailboxInput(summaryReq.Ctx, llmcontracts.MailboxInput{})
	summaryReq.Ctx = llmcontracts.WithSteeringPendingCheck(summaryReq.Ctx, nil)
	summaryReq.Ctx = llmcontracts.WithLocalSteeringCallback(summaryReq.Ctx, func(context.Context) (llmcontracts.LocalSteeringInput, error) {
		return llmcontracts.LocalSteeringInput{}, nil
	})
	summaryReq.Ctx = llmcontracts.WithSteeringCallback(summaryReq.Ctx, func(context.Context) (string, error) { return "", nil })
	summaryReq.Ctx = llmcontracts.WithNativeCompactionStateJSON(summaryReq.Ctx, "")
	summaryReq.Ctx = llmcontracts.WithSummarySystemPrompt(summaryReq.Ctx, systemPrompt)
	summaryReq.Operation = llmcontracts.OperationDirect
	summaryReq.Message = localContextCompactionInstruction
	var inputErr error
	summaryReq.SummaryInput, inputErr = summaryHistoryInput(req.Agent.Provider, history)
	if inputErr != nil {
		return "", llmcontracts.NewCategorizedError(llmcontracts.ErrorLocalCompactionFailed, "summary history", inputErr)
	}
	summaryReq.Attachments = nil
	summaryReq.ExecID = ""
	summaryReq.Ctx = llmcontracts.WithTransportScope(summaryReq.Ctx, req.TransportScope)
	summaryReq.ChatHistory = nil
	// Already rendered into SummarySystemPrompt; avoid applying agent instructions twice.
	summaryReq.ChatSystemContext = ""
	summaryReq.ProjectInstructions = ""
	summaryReq.AgentDefinition = nil
	summaryReq.DisableTools = true
	summaryReq.RawDirectPrompt = true
	summaryReq.Followup = false
	summaryReq.DisableNativeCompaction = true
	summaryReq.ForceNativeCompaction = false
	summaryReq.NativeCompactionTokenThreshold = 0
	summaryReq.Agent.DisableNativeCompaction = true
	summaryReq.Agent.ForceNativeCompaction = false
	summaryReq.Agent.CompactionThreshold = 0
	for len(summaryReq.SummaryInput) > 0 {
		if err := summaryReq.Ctx.Err(); err != nil {
			return "", err
		}
		// Estimates are for observability only. Let the provider decide whether
		// the summary request fits before removing history.
		budget := calculateRequestBudget(summaryReq)
		logContextDecisionWithBudget(history, summaryReq, "textual_summary", false, trigger, budget)
		res, err := adapter.Call(summaryReq)
		err = categorizeProviderError(err)
		if err != nil {
			logContextFailureWithBudget(summaryReq, err, budget)
			if recognizedContextLengthError(err) {
				remaining := removeOldestSummaryMessage(summaryReq.SummaryInput)
				if len(remaining) == 0 {
					return "", llmcontracts.NewCategorizedError(llmcontracts.ErrorCompactionInputInfeasible, "summary request", err)
				}
				summaryReq.SummaryInput = remaining
				continue
			}
			if summaryReq.Ctx.Err() != nil {
				return "", summaryReq.Ctx.Err()
			}
			// Provider clients own transient retries. A returned failure ends
			// compaction; only context overflow retries with a smaller request.
			return "", llmcontracts.NewCategorizedError(llmcontracts.ErrorLocalCompactionFailed, "textual compaction", err)
		}
		summary := strings.TrimSpace(res.TextOnlyOutput)
		if summary == "" {
			summary = strings.TrimSpace(res.Output)
		}
		if summary == "" {
			return "", llmcontracts.NewCategorizedError(llmcontracts.ErrorLocalCompactionFailed, "textual compaction", fmt.Errorf("provider returned an empty summary"))
		}
		return summary, nil
	}
	return "", llmcontracts.NewCategorizedError(llmcontracts.ErrorCompactionInputInfeasible, "summary request", fmt.Errorf("no history remains to summarize"))
}

func buildCompactedReplacementHistory(history []models.Execution, summary string) []models.Execution {
	retained := retainedUserMessageHistory(history, retainedUserMessageTokenBudget)
	out := make([]models.Execution, 0, len(retained)+1)
	out = append(out, retained...)
	out = append(out, models.Execution{
		Status:      models.ExecCompleted,
		PromptSent:  compactedHistorySummaryPrefix + "\n\n" + strings.TrimSpace(summary),
		ContextKind: "summary",
	})
	return out
}

func retainedUserMessageHistory(history []models.Execution, tokenBudget int) []models.Execution {
	if tokenBudget <= 0 {
		return nil
	}
	// Decode Anthropic's saved messages through the same portable conversion
	// used for provider switches. The shared extractor can then retain user
	// text (including steering alongside tool results) with the same budget.
	history = llmopenai.UserMessageHistory(normalizeProviderReplay(models.ProviderOpenAI, history, false))
	retained := make([]models.Execution, 0, len(history))
	remaining := tokenBudget
	for i := len(history) - 1; i >= 0; i-- {
		content := strings.TrimSpace(history[i].PromptSent)
		if content == "" || llmprompt.IsApplicationContext(content) || llmprompt.IsCompactionContext(content) {
			continue
		}
		retainedMessage := history[i]
		retainedMessage.Output = ""
		retainedMessage.ErrorMessage = ""
		retainedMessage.ReasoningContent = ""
		retainedMessage.ReplayMessages = nil
		retainedMessage.Status = models.ExecCompleted
		retainedMessage.ContextKind = "user"
		tokens := estimatedUTF8Tokens(content)
		if tokens <= remaining {
			retainedMessage.PromptSent = content
			retained = append(retained, retainedMessage)
			remaining -= tokens
			continue
		}
		if remaining > 0 {
			retainedMessage.PromptSent = truncateMiddleByEstimatedTokens(content, remaining)
			retainedMessage.RetainedUserMessage = retainedUserTextFallback(retainedMessage.RetainedUserMessage, retainedMessage.PromptSent)
			retained = append(retained, retainedMessage)
		}
		break
	}
	for i, j := 0, len(retained)-1; i < j; i, j = i+1, j-1 {
		retained[i], retained[j] = retained[j], retained[i]
	}
	return retained
}

func estimatedUTF8Tokens(text string) int {
	return tokenestimate.FromText(text)
}

func truncateMiddleByEstimatedTokens(text string, tokenBudget int) string {
	byteBudget := tokenestimate.ByteBudget(tokenBudget)
	if byteBudget <= 0 || len([]byte(text)) <= byteBudget {
		return text
	}
	gap := "\n\n[Middle of user message omitted during context compaction]\n\n"
	if byteBudget <= len(gap)+8 {
		gap = "\n[omitted]\n"
	}
	return tokenestimate.TruncateMiddle(text, byteBudget, gap)
}

func takePrefixBytes(runes []rune, byteBudget int) string {
	var sb strings.Builder
	used := 0
	for _, r := range runes {
		b := len(string(r))
		if used+b > byteBudget {
			break
		}
		sb.WriteRune(r)
		used += b
	}
	return sb.String()
}

func takeSuffixBytes(runes []rune, byteBudget int) string {
	used := 0
	start := len(runes)
	for i := len(runes) - 1; i >= 0; i-- {
		b := len(string(runes[i]))
		if used+b > byteBudget {
			break
		}
		used += b
		start = i
	}
	return string(runes[start:])
}

func historyCompactionSummary(history []models.Execution) string {
	if len(history) == 0 {
		return ""
	}
	last := history[len(history)-1]
	text := last.PromptSent
	if !llmprompt.IsCompactionContext(text) {
		text = last.Output // Checkpoints written before summaries became user context.
	}
	return strings.TrimPrefix(strings.TrimSpace(text), compactedHistorySummaryPrefix)
}

func resolveAgentRuntime(ctx context.Context, ad *models.Agent) (raw *models.Agent, merged *models.Agent) {
	if ad == nil {
		return nil, nil
	}
	raw = ad
	merged = ad
	if len(ad.Plugins) == 0 {
		return raw, merged
	}
	runtime, err := resolvePluginRuntimeBundleFn(ctx, ad.Plugins)
	if err != nil {
		applog.Infof("[agent-svc] resolveAgentRuntime failed for %s: %v", ad.Name, err)
		return raw, merged
	}
	merged = agentplugins.MergeAgentWithRuntime(ad, runtime)
	return raw, merged
}

func prepareAgentRuntimeRequest(req llmcontracts.AgentRequest) llmcontracts.AgentRequest {
	if !req.ProviderRuntimeResolved {
		req = resolveProviderRequestForBudget(req)
	}
	if req.AgentDefinition == nil {
		return req
	}
	req.ChatSystemContext = ApplyAgentToSystemPrompt(req.ChatSystemContext, req.AgentDefinition)
	req.ProjectInstructions = ApplyAgentToSystemPrompt(req.ProjectInstructions, req.AgentDefinition)
	return req
}

type anthropicAdapterCaller interface {
	Call(context.Context, llmcontracts.AgentRequest, string, *llmstream.Writer) (llmcontracts.AgentResult, error)
}

type anthropicProviderAdapter struct {
	svc     *LLMService
	adapter anthropicAdapterCaller
}

func anthropicAdapterEnabled(agent models.LLMConfig) bool {
	return agent.IsOAuth() || agent.IsAnthropicAPIKey()
}

func unsupportedModelTransport(provider models.LLMProvider, authMethod models.AuthMethod) error {
	return fmt.Errorf("%s model auth method %q is no longer supported; reconfigure the model to use OAuth or an API key", provider, authMethod)
}

func unsupportedCatalogModel(agent models.LLMConfig) error {
	if agent.SupportedForConnection() {
		return nil
	}
	return fmt.Errorf("%s model %q is no longer supported for this connection; select a supported model in Models", agent.Provider, agent.Model)
}

func (a *anthropicProviderAdapter) callSupportedOperation(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
	if anthropicAdapterEnabled(req.Agent) {
		return a.adapter.Call(req.Ctx, req, req.WorkDir, nil)
	}
	return llmcontracts.AgentResult{}, unsupportedModelTransport(req.Agent.Provider, req.Agent.AuthMethod)
}

func (a *anthropicProviderAdapter) Call(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
	if err := unsupportedCatalogModel(req.Agent); err != nil {
		return llmcontracts.AgentResult{}, err
	}
	if !req.ProviderRuntimeResolved {
		req = resolveProviderRequestForBudget(req)
	}
	return callProviderOnce(func() (llmcontracts.AgentResult, error) {
		switch req.Operation {
		case llmcontracts.OperationDirect, llmcontracts.OperationStreaming, llmcontracts.OperationTask:
			return a.callSupportedOperation(req)
		default:
			return llmcontracts.AgentResult{}, fmt.Errorf("unsupported operation: %s", req.Operation)
		}
	})
}

type openAIProviderAdapter struct {
	svc     *LLMService
	adapter *llmopenai.Adapter
}

func (a *openAIProviderAdapter) Call(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
	// Task/direct adapters do not take ChatHistory. Supply the same recovered
	// conversation through their native input field without changing tool mode.
	if llmcontracts.HistoryContinuationFromContext(req.Ctx) && !requestUsesChatStreaming(req) && !req.RawDirectPrompt {
		items := llmopenai.TakeHistoryInputItems(req.Ctx, req.ChatHistory)
		req.Ctx = preparedhistory.WithTransfer(req.Ctx, items)
		req.NativeCompactionStateJSON = ""
		req.NativeCompactionStateRows = nil
	}
	req.Ctx = llmcontracts.WithNativeCompactionState(req.Ctx, req.NativeState())
	req.Ctx = llmcontracts.WithProviderSessionStateJSON(req.Ctx, req.ProviderSessionStateJSON)
	req = prepareAgentRuntimeRequest(req)
	if req.AgentDefinition != nil {
		if req.AgentDefinition.Model != "" && req.AgentDefinition.Model != "inherit" {
			req.Agent.Model = req.AgentDefinition.Model
		}
	}
	if err := unsupportedCatalogModel(req.Agent); err != nil {
		return llmcontracts.AgentResult{}, err
	}
	if spec, ok := models.LookupModel(models.ProviderOpenAI, req.Agent.Model); ok {
		req.Agent.Model = spec.ID
	}
	return callProviderOnce(func() (llmcontracts.AgentResult, error) {
		switch req.Operation {
		case llmcontracts.OperationDirect:
			if openAIDirectClientEnabled(req.Agent) {
				output, usage, err := a.adapter.CallDirect(req.Ctx, req.Message, req.Attachments, req.Agent, req.WorkDir, req.ProjectInstructions, req.DisableTools, req.RawDirectPrompt, req.LifecycleHookCall, req.SummaryInput)
				return canonicalResult(output, output, usage, err)
			}
			return llmcontracts.AgentResult{}, unsupportedModelTransport(req.Agent.Provider, req.Agent.AuthMethod)

		case llmcontracts.OperationStreaming:
			if openAIDirectClientEnabled(req.Agent) {
				if requestUsesChatStreaming(req) {
					output, usage, err := a.adapter.CallChatStreaming(req.Ctx, req.Message, req.Attachments, req.Agent, req.ExecID, req.ProjectID, req.TransportScope, req.ChatHistory, req.ChatSystemContext, req.Followup, req.ChatMode, req.WorkDir, req.AgentDefinition)
					return canonicalResult(output, output, usage, err)
				}
				output, textOnly, usage, err := a.adapter.CallStreaming(req.Ctx, req.Message, req.Attachments, req.Agent, req.ExecID, req.ProjectID, req.WorkDir, req.ProjectInstructions, req.AgentDefinition)
				return canonicalResult(output, textOnly, usage, err)
			}
			return llmcontracts.AgentResult{}, unsupportedModelTransport(req.Agent.Provider, req.Agent.AuthMethod)

		case llmcontracts.OperationTask:
			if openAIDirectClientEnabled(req.Agent) {
				output, textOnly, usage, err := a.adapter.CallStreaming(req.Ctx, req.Message, req.Attachments, req.Agent, req.ExecID, req.ProjectID, req.WorkDir, req.ProjectInstructions, req.AgentDefinition)
				return canonicalResult(output, textOnly, usage, err)
			}
			return llmcontracts.AgentResult{}, unsupportedModelTransport(req.Agent.Provider, req.Agent.AuthMethod)
		default:
			return llmcontracts.AgentResult{}, fmt.Errorf("unsupported operation: %s", req.Operation)
		}
	})
}

type openAICompatibleProviderAdapter struct {
	svc     *LLMService
	adapter *llmopenai_compatible.Adapter
}

func (a *openAICompatibleProviderAdapter) Call(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
	req = prepareAgentRuntimeRequest(req)
	if req.AgentDefinition != nil {
		if req.AgentDefinition.Model != "" && req.AgentDefinition.Model != "inherit" {
			req.Agent.Model = req.AgentDefinition.Model
		}
	}
	return callProviderOnce(func() (llmcontracts.AgentResult, error) {
		return a.adapter.Call(req.Ctx, req, req.WorkDir)
	})
}

type geminiProviderAdapter struct {
	adapter *llmgemini.Adapter
}

func (a *geminiProviderAdapter) Call(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
	req = prepareAgentRuntimeRequest(req)
	if req.AgentDefinition != nil && req.AgentDefinition.Model != "" && req.AgentDefinition.Model != "inherit" {
		req.Agent.Model = req.AgentDefinition.Model
	}
	if err := unsupportedCatalogModel(req.Agent); err != nil {
		return llmcontracts.AgentResult{}, err
	}
	return callProviderOnce(func() (llmcontracts.AgentResult, error) {
		return a.adapter.Call(req.Ctx, req, req.WorkDir)
	})
}

type ollamaProviderAdapter struct {
	svc     *LLMService
	adapter *llmollama.Adapter
}

func (a *ollamaProviderAdapter) Call(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
	req = prepareAgentRuntimeRequest(req)
	return callProviderOnce(func() (llmcontracts.AgentResult, error) {
		return a.adapter.Call(req.Ctx, req, req.WorkDir, nil)
	})
}

type mixtureProviderAdapter struct {
	svc *LLMService
}

func (a *mixtureProviderAdapter) Call(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
	cfg, err := llmmixture.ParseConfig(req.Agent.MixtureConfigJSON)
	if err != nil {
		return llmcontracts.AgentResult{}, err
	}
	aggregator, err := a.resolveMixtureSlot(req.Ctx, cfg.Aggregator)
	if err != nil {
		return llmcontracts.AgentResult{}, fmt.Errorf("mixture aggregator: %w", err)
	}
	if aggregator.Provider == models.ProviderMixture {
		return llmcontracts.AgentResult{}, fmt.Errorf("mixture aggregator cannot use provider %s", aggregator.Provider)
	}
	if !cfg.Enabled {
		aggReq := req
		aggReq.Agent = aggregator
		aggReq.Agent.Temperature = cfg.AggregatorTemperature
		return a.callAggregator(aggReq)
	}

	a.publishMixtureProgress(req, "running_references", 0, len(cfg.ReferenceModels), fmt.Sprintf("Running %d reference models...", len(cfg.ReferenceModels)))
	results := a.runMixtureReferences(req, cfg)
	completed := 0
	for _, result := range results {
		if result.Err == "" {
			completed++
		}
	}
	a.publishMixtureProgress(req, "references_complete", len(results), len(cfg.ReferenceModels), "Reference models complete")
	if err := contextErr(req.Ctx); err != nil {
		return llmcontracts.AgentResult{}, err
	}
	contextBlock := llmmixture.PrivateContext(results)
	aggReq := llmmixture.AppendPrivateContext(req, contextBlock)
	aggReq.Agent = aggregator
	aggReq.Agent.Temperature = cfg.AggregatorTemperature
	a.publishMixtureProgress(req, "aggregator_starting", len(results), len(cfg.ReferenceModels), "Aggregator starting...")
	// applog.Debugf("[mixture] aggregator input provider=%s model=%s message_len=%d message=%q chat_context_len=%d chat_context=%q project_instructions_len=%d project_instructions=%q",
	//	aggReq.Agent.Provider,
	//	aggReq.Agent.Model,
	//	len(aggReq.Message),
	//	aggReq.Message,
	//	len(aggReq.ChatSystemContext),
	//	aggReq.ChatSystemContext,
	//	len(aggReq.ProjectInstructions),
	//	aggReq.ProjectInstructions,
	// )
	res, err := a.callAggregator(aggReq)
	res.Usage = mergeMixtureUsage(results, res.Usage)
	return res, err
}

func (a *mixtureProviderAdapter) resolveMixtureSlot(ctx context.Context, slot llmmixture.ModelSlot) (models.LLMConfig, error) {
	id := strings.TrimSpace(slot.AgentConfigID)
	if id == "" {
		return models.LLMConfig{}, fmt.Errorf("model config id is required")
	}
	if a.svc == nil || a.svc.llmConfigRepo == nil {
		return models.LLMConfig{}, fmt.Errorf("model config repository is unavailable")
	}
	cfg, err := a.svc.llmConfigRepo.GetByID(ctx, id)
	if err != nil {
		return models.LLMConfig{}, err
	}
	if cfg == nil {
		return models.LLMConfig{}, fmt.Errorf("model config not found")
	}
	return *cfg, nil
}

func (a *mixtureProviderAdapter) runMixtureReferences(req llmcontracts.AgentRequest, cfg llmmixture.Config) []llmmixture.ReferenceResult {
	results := make([]llmmixture.ReferenceResult, len(cfg.ReferenceModels))
	if len(cfg.ReferenceModels) == 0 {
		return results
	}
	limit := cfg.MaxReferenceWorkers
	if limit <= 0 || limit > len(cfg.ReferenceModels) {
		limit = len(cfg.ReferenceModels)
	}
	sem := make(chan struct{}, limit)
	var wg sync.WaitGroup
	var finishedReferences atomic.Int64
	var progressMu sync.Mutex
	for i, slot := range cfg.ReferenceModels {
		i, slot := i, slot
		results[i] = llmmixture.ReferenceResult{
			Index:    i,
			Label:    llmmixture.SlotLabel(slot, ""),
			Provider: strings.TrimSpace(slot.Provider),
			Model:    strings.TrimSpace(slot.Model),
		}
		if err := contextErr(req.Ctx); err != nil {
			results[i].Err = err.Error()
			continue
		}
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer func() { <-sem }()
			results[i] = a.callMixtureReference(req, cfg, slot, i)
			progressMu.Lock()
			defer progressMu.Unlock()
			completed := int(finishedReferences.Add(1))
			a.publishMixtureProgress(req, "reference_complete", completed, len(cfg.ReferenceModels), fmt.Sprintf("Reference model %d complete", i+1))
		}()
	}
	wg.Wait()
	return results
}

func (a *mixtureProviderAdapter) callMixtureReference(req llmcontracts.AgentRequest, cfg llmmixture.Config, slot llmmixture.ModelSlot, index int) llmmixture.ReferenceResult {
	result := llmmixture.ReferenceResult{Index: index, Label: llmmixture.SlotLabel(slot, ""), Provider: strings.TrimSpace(slot.Provider), Model: strings.TrimSpace(slot.Model)}
	resolved, err := a.resolveMixtureSlot(req.Ctx, slot)
	if err != nil {
		result.Err = "model config not found"
		return result
	}
	result.Label = llmmixture.SlotLabel(slot, resolved.Name)
	result.Provider = string(resolved.Provider)
	result.Model = resolved.Model
	if resolved.Provider == models.ProviderMixture {
		result.Err = "recursive mixture model is not allowed"
		return result
	}
	adapter, ok := a.svc.adapterFor(resolved.Provider)
	if !ok {
		result.Err = fmt.Sprintf("no adapter for provider %s", resolved.Provider)
		return result
	}
	refCtx := llmcontracts.WithoutRuntimeTools(req.Ctx)
	refCtx, cancel := context.WithTimeout(refCtx, time.Duration(cfg.ReferenceTimeoutSeconds)*time.Second)
	defer cancel()
	refReq := req
	refReq.Ctx = refCtx
	refReq.Agent = resolved
	refReq.Agent.Temperature = cfg.ReferenceTemperature
	refReq.Operation = llmcontracts.OperationDirect
	refReq.DisableTools = true
	refReq.RawDirectPrompt = true
	refReq.ExecID = ""
	refReq.AgentDefinition = nil
	refReq.ProjectInstructions = ""
	refReq.ChatSystemContext = ""
	refReq.Attachments = nil
	refReq.Message = llmmixture.ReferencePrompt(req.Message, req.ChatHistory)
	res, err := a.svc.callProviderWithCompaction(adapter, refReq)
	if err != nil {
		result.Err = err.Error()
		if refCtx.Err() != nil {
			result.Err = refCtx.Err().Error()
		}
		return result
	}
	result.Output = res.TextOnlyOutput
	if result.Output == "" {
		result.Output = res.Output
	}
	// applog.Debugf("[mixture] reference %d output provider=%s model=%s len=%d output=%q",
	//	index+1, result.Provider, result.Model, len(result.Output), result.Output)
	result.Usage = res.Usage
	return result
}

func (a *mixtureProviderAdapter) callAggregator(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
	req.Ctx = llmcontracts.WithProviderAsyncToolsDisabled(req.Ctx)
	adapter, ok := a.svc.adapterFor(req.Agent.Provider)
	if !ok {
		return llmcontracts.AgentResult{}, fmt.Errorf("no adapter for mixture aggregator provider %s", req.Agent.Provider)
	}
	return a.svc.callProviderWithCompaction(adapter, req)
}

func (a *mixtureProviderAdapter) publishMixtureProgress(req llmcontracts.AgentRequest, phase string, completed, total int, message string) {
	if a == nil || a.svc == nil || a.svc.broadcaster == nil || strings.TrimSpace(req.ExecID) == "" {
		return
	}
	a.svc.broadcaster.Publish(events.TaskEvent{
		Type:                events.MixtureProgress,
		ProjectID:           req.ProjectID,
		ExecID:              req.ExecID,
		Phase:               phase,
		TotalReferences:     total,
		CompletedReferences: completed,
		Message:             message,
	})
}

func mergeMixtureUsage(results []llmmixture.ReferenceResult, aggregator llmcontracts.Usage) llmcontracts.Usage {
	merged := aggregator
	if merged.ProviderRaw == nil {
		merged.ProviderRaw = map[string]int{}
	}
	merged.ProviderRaw["aggregator_total_tokens"] = aggregator.TotalTokens
	for i, result := range results {
		merged.InputTokens += result.Usage.InputTokens
		merged.OutputTokens += result.Usage.OutputTokens
		merged.CachedInputTokens += result.Usage.CachedInputTokens
		merged.ReasoningTokens += result.Usage.ReasoningTokens
		merged.TotalTokens += result.Usage.TotalTokens
		merged.ProviderRaw[fmt.Sprintf("reference_%d_total_tokens", i+1)] = result.Usage.TotalTokens
	}
	return merged
}

func contextErr(ctx context.Context) error {
	if ctx == nil {
		return nil
	}
	return ctx.Err()
}

type testProviderAdapter struct {
	svc *LLMService
}

type agentRequestRecorder interface {
	RecordAgentRequest(req llmcontracts.AgentRequest)
}

func (a *testProviderAdapter) Call(req llmcontracts.AgentRequest) (llmcontracts.AgentResult, error) {
	if a.svc.llmCaller == nil {
		return llmcontracts.AgentResult{}, fmt.Errorf("test provider requires LLMCaller to be set via SetLLMCaller()")
	}
	if recorder, ok := a.svc.llmCaller.(agentRequestRecorder); ok {
		recorder.RecordAgentRequest(req)
	}
	output, textOnly, tokens, err := a.svc.llmCaller.CallModel(req.Ctx, req.Message, req.Attachments, req.Agent, req.ExecID, req.WorkDir)
	return canonicalResult(output, textOnly, llmusage.FromTotal(tokens), err)
}

var artifactReaderSchema = &toolschema.Schema{
	Type: "object",
	Properties: map[string]*toolschema.Schema{
		"offset": {
			Type:    "integer",
			Minimum: toolschema.Number("0"),
		},
		"limit": {
			Type:    "integer",
			Minimum: toolschema.Number("1"),
			Maximum: toolschema.Number("65536"),
		},
	},
	Required:             []string{"offset", "limit"},
	AdditionalProperties: toolschema.Pointer(false),
}

// Ambiguous case variants retain the legacy encoder's sorted-field semantics.
func hasOtherMessageField(fields map[string]json.RawMessage) bool {
	for key := range fields {
		if strings.EqualFold(key, "messages") {
			return true
		}
	}
	return false
}
