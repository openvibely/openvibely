package openaiclient

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/openvibely/openvibely/pkg/agenttools"
	"image"
	_ "image/gif"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"math"
	"net/http"
	"reflect"
	"strings"
	"sync"

	llmrecovery "github.com/openvibely/openvibely/internal/llm/recovery"
	"github.com/openvibely/openvibely/internal/llm/requestjson"
	"github.com/openvibely/openvibely/internal/transcript"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/httpretry"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/llm/tokenestimate"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/pkg/attachment"
	"github.com/openvibely/openvibely/pkg/channelcontext"
	"github.com/openvibely/openvibely/pkg/executionenv"
)

// DefaultCompactionThreshold is the default approximate token count that
// triggers history compaction for OpenAI agentic turns.
const DefaultCompactionThreshold = 200000

const (
	openAICompactionInstructions = `You are compacting a coding-agent conversation so it can continue in a fresh context window.
Produce a concise working summary that preserves the current objective, relevant constraints, important tool calls and outputs, code changes, blockers, and the next useful step.
Preserve completed one-time setup actions (for example required project-guidance reads) as already done, and continue from the latest in-progress implementation state.
Do not restart the task from scratch.
Keep the summary actionable and specific. Omit chit-chat and duplication.
Return only the summary text.`
	openAIEffectiveContextPercent                      = 90
	openAIRemoteCompactionV2RetainedMessageTokenBudget = 64000
	openAIResizedImageBytesEstimate                    = 7373
	openAIOriginalImagePatchSize                       = 32
	openAIOriginalImageMaxPatches                      = 10000
	// Default token limit for tool output truncation.
	openAIToolOutputTokenLimitDefault = tokenestimate.DefaultToolOutputTokenLimit
	// OpenAI native web search tool type for the Responses API.
	openAIWebSearchToolType = "web_search"
)

// AgenticOptions configures an agentic send with tool use.
type AgenticOptions struct {
	requestTools    *requestjson.Field // prepared anew before each ordinary turn
	compactionTools *requestjson.Field // prepared immutable schemas, scoped to compaction only
	// responseText is owned by one sampling turn. The parser and failure recovery
	// share this builder instead of accumulating the same delivered text twice.
	responseText *strings.Builder

	Model           string
	MaxOutputTokens int
	ContextWindow   int
	System          string
	// CompactionPrompt overrides the instruction text used by standalone
	// /responses/compact. When empty, supported providers/models use
	// remote V2 compaction through a compaction_trigger.
	CompactionPrompt         string
	WorkDir                  string // working directory for tool execution
	MaxTurns                 int    // max agentic loop iterations (0 means no limit)
	OmitExecutionEnvironment bool   // Raw utility requests may omit coding environment context.
	DisableTools             bool   // when true, no tools are sent (chat orchestrator mode)
	// SkipDefaultTools suppresses built-in local tools while still allowing
	// ExtraTools (for example request-scoped runtime tools) to be sent.
	SkipDefaultTools bool
	ReasoningEffort  string
	ServiceTier      string
	ReasoningSummary string // reasoning summary mode (e.g. auto, concise, detailed, none)
	// AutoCompaction enables client-side history compaction for
	// OpenAI Responses API turns.
	AutoCompaction bool
	// CompactionTokenThreshold is the approximate token count that triggers
	// compaction. Defaults to DefaultCompactionThreshold when zero.
	CompactionTokenThreshold int
	// ToolOutputTokenLimit is the approximate maximum tool output token budget
	// to round-trip back to the model in function_call_output items.
	// When zero, openAIToolOutputTokenLimitDefault is used.
	ToolOutputTokenLimit int
	// ForceCompactionBeforeTurn forces the existing native
	// compaction pass over prior history before appending the current prompt.
	// Use this when a caller has already estimated that the full model-visible
	// request, including the pending prompt/attachments/system/tools, crosses
	// the compaction trigger.
	ForceCompactionBeforeTurn bool
	// InitialInputItems are provider-native Responses API items restored from a
	// durable compaction checkpoint. They are replayed unchanged before History.
	InitialInputItems []any

	// Attachments are files to include with the initial message.
	Attachments []*FileAttachment

	// ExtraTools are appended to the default local tools (for example MCP tools).
	ExtraTools []ToolDefinition
	// OnSteeringToolRefresh rebuilds the request's advertised tool view after
	// pending user input is accepted.
	OnSteeringToolRefresh func(ctx context.Context) (AgenticToolSnapshot, error)
	// ToolExecutor overrides tool execution. It should return (output, isError, err).
	// If nil, built-in local tool execution is used.
	ToolExecutor func(ctx context.Context, name string, input json.RawMessage) (string, bool, error)
	// ToolFilter can deny tool execution by name at runtime.
	ToolFilter func(name string) bool

	// EnableAsyncToolCalls persists and executes async-marked function tools before
	// sending their results in a later Responses turn with the original call_id.
	EnableAsyncToolCalls bool
	// InitialAsyncToolResults are completed durable async tool calls recovered from
	// a prior interrupted process. They are replayed before the current user turn
	// as a reconstructed function_call/function_call_output pair, then marked
	// delivered only after the provider accepts the next Responses request.
	InitialAsyncToolResults []AsyncToolResult
	OnAsyncToolCall         func(context.Context, AsyncToolCall) (AsyncToolCallRecord, error)
	OnAsyncToolResult       func(context.Context, AsyncToolCallRecord, string, bool) error
	OnAsyncToolDelivered    func(context.Context, AsyncToolCallRecord) error
	OnAsyncToolRejected     func(context.Context, AsyncToolCallRecord, error) error

	// WebSearchEnabled enables web search when the model supports it.
	// Responses Lite requests use the client-executed web.run tool for both
	// OAuth and API-key authentication.
	WebSearchEnabled    bool
	standaloneWebSearch func(ctx context.Context, input json.RawMessage) (WebSearchResult, bool, error)
	OnWebSearchResult   func(WebSearchResult)

	// PublishGeneratedImage enables the generate_image tool. The
	// callback must durably publish the temporary PNG and return artifact JSON.
	// Image generation also requires the request's publish_file permission.
	PublishGeneratedImage     func(context.Context, string) (string, error)
	standaloneImageGeneration func(context.Context, json.RawMessage) (string, bool, error)

	// Callbacks for real-time output
	OnText       func(text string)                              // called for each text delta
	OnThinking   func(text string)                              // called for reasoning/summary deltas
	OnToolUse    func(name string, input json.RawMessage)       // called when a tool is invoked
	OnToolResult func(name string, output string, isError bool) // called when a tool completes
	// OnToolBoundarySteering is called after local tool results are appended and before the next model request.
	OnToolBoundarySteering func(ctx context.Context) (string, error)
	Mailbox                llmcontracts.MailboxInput
	OnResponseBoundary     func()
	// OnLocalSteering claims structured input for an active turn.
	// It is preferred over OnToolBoundarySteering after sampling and tools finish.
	// Pending input is drained before the next model request.
	// This boundary is shared by HTTP, standard WebSocket, and Responses Lite.
	OnLocalSteering func(ctx context.Context) (LocalSteeringInput, error)
	// HasPendingSteering peeks without claiming input so compaction can finish
	// before the pending queue is drained.
	HasPendingSteering func(context.Context) (bool, error)
	// InitialInputCommit persists a prepared late steer before sampling and
	// continues recording its tool/results history throughout this invocation.
	InitialInputCommit func(context.Context, []any) error
	// OnHistory persists conversation state independently of steering.
	OnHistory func(context.Context, []any) error
	// OnHistoryChanged reports the first possibly changed item; the prefix is unchanged.
	OnHistoryChanged func(context.Context, []any, int) error
	// OnReplayChanged persists new items, or a replacement after a history rewrite.
	OnReplayChanged func(context.Context, ResponsesReplayUpdate) error
	// ContinueFromHistory resumes an already recorded prompt after compaction.
	ContinueFromHistory bool
	// LocalSteeringWakeup is retained for callers that also use it to interrupt
	// wait-style tools. Model sampling itself is not preempted by local steering.
	LocalSteeringWakeup <-chan struct{}
	// EnableAstraConfigurationUpdate allows gpt-6-astra to carry cache-preserving
	// reasoning-effort changes as Responses input items between turns.
	EnableAstraConfigurationUpdate bool
	RequestLevelReasoningEffort    string
	OnCompactionProgress           func(llmcontracts.CompactionProgress)
	OnCompaction                   func(summary string) // called when history is compacted
	// onCompactionUsage records billing usage separately from active context size.
	onCompactionUsage func(*agenticTurnResult)
}

// AgenticToolSnapshot is the tool-definition portion of a refreshed
// step context. Executors and filters remain live callbacks on AgenticOptions.
type AgenticToolSnapshot struct {
	ExtraTools       []ToolDefinition
	SkipDefaultTools bool
	ToolExecutor     func(ctx context.Context, name string, input json.RawMessage) (string, bool, error)
	ToolFilter       func(name string) bool
}

// AgenticResponse is the result of an agentic send.
type AgenticResponse struct {
	LastContextTokens   int    // Latest response input + output; never cumulative billing usage.
	Text                string // final text output (all turns concatenated)
	Model               string
	InputTokens         int
	OutputTokens        int
	TotalTokens         int
	CachedInputTokens   int
	ReasoningTokens     int
	StopReason          string
	ToolCalls           []ToolCall // log of all tool calls made
	WebSearchResults    []WebSearchResult
	Compacted           bool  // true if history was compacted during this call
	CompactedInputItems []any // provider-native continuation state after compaction
	// AstraReasoningStateJSON is durable provider session state for preserving
	// request-level effort and configuration-update history across cold starts.
	AstraReasoningStateJSON string
}

// AsyncToolCall is the durable identity OpenVibely stores before executing an
// async provider function tool.
type AsyncToolCall struct {
	ResponseID string
	CallID     string
	Name       string
	Arguments  json.RawMessage
}

// AsyncToolCallRecord is an opaque persisted async-call handle returned by the
// application layer and passed back for completion/delivery transitions.
type AsyncToolCallRecord struct {
	ID         string
	ResponseID string
	CallID     string
	Name       string
}

// AsyncToolResult is a completed durable async call recovered after process
// interruption. The client reconstructs the original function_call item from
// the stored identity/arguments and submits Output using the same call_id.
type AsyncToolResult struct {
	Record    AsyncToolCallRecord
	Arguments json.RawMessage
	Output    string
	IsError   bool
}

// LocalSteeringMessage preserves one queued user message and its attachments.
type LocalSteeringMessage struct {
	Text        string
	Attachments []*FileAttachment
}

// LocalSteeringInput is the ordered input drained at a local turn
// boundary. Messages is preferred; the other fields support single-input callers.
type LocalSteeringInput struct {
	Commit      func(context.Context, []any) error
	Text        string
	Attachments []*FileAttachment
	Messages    []LocalSteeringMessage
}

func (i LocalSteeringInput) empty() bool {
	if len(i.Messages) > 0 {
		for _, message := range i.Messages {
			if strings.TrimSpace(message.Text) != "" {
				return false
			}
			for _, attachment := range message.Attachments {
				if attachment != nil {
					return false
				}
			}
		}
		return true
	}
	if strings.TrimSpace(i.Text) != "" {
		return false
	}
	for _, attachment := range i.Attachments {
		if attachment != nil {
			return false
		}
	}
	return true
}

// agenticInputItem represents an item in the Responses API input array.
type agenticInputItem = map[string]any

// toolCallInfo tracks a pending tool call from the model's response.
type toolCallInfo struct {
	CallID    string
	Name      string
	Arguments string
}

// SendAgentic sends a message with tool use enabled, executing an agentic loop
// until the model finishes (no more tool calls) or MaxTurns is reached.
// Uses the OpenAI Responses API with function calling.
func (c *Client) SendAgentic(ctx context.Context, prompt string, opts *AgenticOptions) (_ *AgenticResponse, callErr error) {
	ctx = attachment.WithToolImages(ctx)
	if opts == nil {
		opts = &AgenticOptions{}
	}
	if opts.Model == "" {
		opts.Model = DefaultModel
	}
	if opts.MaxOutputTokens == 0 {
		opts.MaxOutputTokens = 16384
	}
	// MaxTurns=0 means no limit (matches Anthropic/OpenVibely behavior).
	if opts.MaxTurns == 0 {
		opts.MaxTurns = math.MaxInt32
	}
	if opts.WorkDir == "" {
		opts.WorkDir = "."
	}

	isChatGPTOAuth := strings.TrimSpace(c.auth.APIKey) == ""
	useStandaloneWebSearch := isResponsesLiteWebsocketModel(opts.Model) && opts.WebSearchEnabled && openAIModelSupportsWebSearch(opts.Model)
	if opts.ToolFilter != nil && !opts.ToolFilter(standaloneWebSearchToolName) {
		useStandaloneWebSearch = false
	}
	var standaloneSearchInput []any
	var imageGenerationInput []any
	var webSearchResults []WebSearchResult
	if useStandaloneWebSearch {
		optsCopy := *opts
		optsCopy.standaloneWebSearch = func(searchCtx context.Context, commands json.RawMessage) (WebSearchResult, bool, error) {
			return c.runStandaloneWebSearch(searchCtx, optsCopy.Model, standaloneSearchInput, commands, normalizedToolOutputTokenLimit(optsCopy.ToolOutputTokenLimit), isChatGPTOAuth)
		}
		opts = &optsCopy
	}

	if err := c.ensureValidToken(); err != nil {
		return nil, err
	}

	if opts.PublishGeneratedImage != nil {
		optsCopy := *opts
		optsCopy.standaloneImageGeneration = func(imageCtx context.Context, args json.RawMessage) (string, bool, error) {
			return c.runImageGenerationTool(imageCtx, &optsCopy, imageGenerationInput, args)
		}
		opts = &optsCopy
	}

	tools := agenticToolDefinitions(opts, useStandaloneWebSearch)

	finalReasoningEffort := normalizedAstraReasoningEffort(opts.Model, opts.ReasoningEffort)
	requestLevelReasoningEffort := ""
	astraConfigurationUpdateEffort := ""
	astraPostCompactionEffort := ""
	var astraConfigurationHistory []astraConfigurationUpdate
	if opts.EnableAstraConfigurationUpdate && isGPT6WorkflowModel(opts.Model) && (len(c.History) > 0 || len(opts.InitialInputItems) > 0) && c.responsesTransportState != nil {
		requestBaseline, configuredEffort, configurationHistory := c.responsesTransportState.astraReasoningState(opts.Model)
		if requestBaseline != "" && configuredEffort != "" && finalReasoningEffort != "" {
			// Keep the request-level effort pinned to the original prefix baseline.
			requestLevelReasoningEffort = requestBaseline
			astraConfigurationHistory = configurationHistory
		}
		if configuredEffort != "" && finalReasoningEffort != "" && configuredEffort != finalReasoningEffort {
			astraConfigurationUpdateEffort = finalReasoningEffort
		}
		if requestBaseline != "" && finalReasoningEffort != "" && requestBaseline != finalReasoningEffort {
			astraPostCompactionEffort = finalReasoningEffort
		}
	}
	if requestLevelReasoningEffort != "" {
		optsCopy := *opts
		optsCopy.RequestLevelReasoningEffort = requestLevelReasoningEffort
		opts = &optsCopy
	}

	// Build initial input items from prior history, replaying configuration
	// updates at their original turn boundary so the cacheable prefix is stable.
	inputItems := make([]any, 0, len(opts.InitialInputItems)+len(c.History)+len(astraConfigurationHistory)+2)
	inputItems = append(inputItems, opts.InitialInputItems...)
	configurationIndex := 0
	userHistoryIndex := 0
	for _, msg := range c.History {
		if len(msg.ResponsesInputItems) > 0 {
			if !msg.ResponsesInputAppend {
				inputItems = nil
			}
			inputItems = append(inputItems, msg.ResponsesInputItems...)
			continue
		}
		role := roleForMessage(msg.Role)
		if role == "user" && !strings.HasPrefix(msg.Content, executionenv.Marker+"\n") && !strings.HasPrefix(msg.Content, channelcontext.Marker+"\n") {
			for configurationIndex < len(astraConfigurationHistory) && astraConfigurationHistory[configurationIndex].UserHistoryIndex <= userHistoryIndex {
				if astraConfigurationHistory[configurationIndex].UserHistoryIndex == userHistoryIndex {
					inputItems = append(inputItems, astraConfigurationUpdateItem(astraConfigurationHistory[configurationIndex].Effort))
				}
				configurationIndex++
			}
			userHistoryIndex++
		}
		inputItems = append(inputItems, agenticInputItem{
			"type":    "message",
			"role":    role,
			"content": msg.Content,
		})
	}

	nativeMail := isChatGPTOAuth && isResponsesLiteWebsocketModel(opts.Model)
	convertMailboxHistory(inputItems, opts.Mailbox, nativeMail)
	channelUpdate := channelHistoryUpdate(ctx, inputItems)

	recoveryReady := false
	defer func() {
		// Before the first save/send boundary the service request still owns
		// the pending prompt and attachments. Do not replace it with history
		// that does not yet contain that input.
		if recoveryReady {
			callErr = llmrecovery.WithSnapshot(callErr, "responses_input", inputItems, requestjson.MarshalValue)
		}
	}()
	var exchange transcript.ExchangeTracker[any]
	// Restored checkpoint input is already durable, even when no exchanges
	// follow it yet. Establish a base only for a genuinely new conversation or
	// an explicit continuation; checkpoint follow-ups record their new exchange.
	if opts.ContinueFromHistory || (len(c.History) == 0 && len(opts.InitialInputItems) == 0) {
		exchange.ReplaceHistory(inputItems)
	}

	appendInput := func(items ...any) {
		inputItems = append(inputItems, items...)
		exchange.Append(items...)
	}
	// Context helpers preserve existing items. Appending context belongs to the
	// current exchange; inserting it among older items requires a replacement.
	// Compare only when a helper added items, not on ordinary replay saves.
	updateContext := func(next []any) {
		if len(next) != len(inputItems) {
			if len(next) > len(inputItems) && reflect.DeepEqual(next[:len(inputItems)], inputItems) {
				exchange.Append(next[len(inputItems):]...)
			} else {
				exchange.ReplaceHistory(next)
			}
		}
		inputItems = next
	}

	// A locally summarized or otherwise rewritten history may no longer contain
	// the saved update position. Re-establish the selected effort from the
	// request we actually reconstructed, not from the transport bookkeeping.
	if astraPostCompactionEffort != "" && latestConfigurationUpdateEffort(inputItems) != normalizeReasoningEffort(astraPostCompactionEffort) {
		astraConfigurationUpdateEffort = astraPostCompactionEffort
	}

	result := &AgenticResponse{Model: opts.Model}
	optsCopy := *opts
	optsCopy.onCompactionUsage = func(usage *agenticTurnResult) {
		result.InputTokens += usage.inputTokens
		result.OutputTokens += usage.outputTokens
		result.CachedInputTokens += usage.cachedInputTokens
		result.ReasoningTokens += usage.reasoningTokens
	}
	opts = &optsCopy
	compactionThreshold := normalizedCompactionThresholdForModel(opts.CompactionTokenThreshold, opts.Model)
	tokenLedger := &agenticSessionTokenLedger{}
	compactionGeneration := 0
	completedSampling := false
	toolOutputTokenLimit := normalizedToolOutputTokenLimit(opts.ToolOutputTokenLimit)
	compactIfNeeded := func(items []any, sessionTokenEstimate int, force bool) ([]any, error) {
		if !opts.AutoCompaction {
			return items, nil
		}
		transcriptEstimate := estimateInputItemsTokens(items)
		compactByTranscript := transcriptEstimate >= compactionThreshold
		compactBySession := sessionTokenEstimate >= compactionThreshold
		if !force && !compactByTranscript && !compactBySession {
			return items, nil
		}
		applog.Infof("[openai-client] compacting context force=%v transcript_tokens=%d session_tokens=%d threshold=%d items=%d",
			force, transcriptEstimate, sessionTokenEstimate, compactionThreshold, len(items))

		finishCompaction := llmcontracts.BeginCompaction(opts.OnCompactionProgress)
		compactedItems, summary, err := c.compactAgenticInputItems(ctx, items, tools, opts, isChatGPTOAuth)
		finishCompaction(err == nil)
		if err != nil {
			if completedSampling {
				// End the turn on mid-turn compaction failure. Retrying the
				// original request can repeat tools whose results exist only here.
				return items, llmcontracts.NewCategorizedError(llmcontracts.ErrorMidTurnCompactionFailed, "OpenAI mid-turn compaction", err)
			}
			return items, err
		}

		result.Compacted = true
		compactionGeneration++
		result.LastContextTokens = 0 // Pre-compaction usage no longer describes this context.

		if opts.OnCompaction != nil {
			opts.OnCompaction(strings.TrimSpace(summary))
		}
		if !opts.OmitExecutionEnvironment {
			compactedItems = ensureExecutionEnvironment(compactedItems, opts.WorkDir)
		}
		compactedItems = ensureAttachmentContext(ctx, compactedItems)
		// Explicit compaction retires prior configuration updates. Re-establish
		// the selected effort after the compaction item so the request-level
		// effort can remain pinned to the original cacheable baseline.
		if astraPostCompactionEffort != "" {
			compactedItems = append(compactedItems, astraConfigurationUpdateItem(astraPostCompactionEffort))
		}
		tokenLedger.reset()
		exchange.ReplaceHistory(compactedItems)
		return compactedItems, nil
	}

	beforeRecovered := len(inputItems)
	recoveredAsyncDeliveries := appendRecoveredAsyncToolResults(&inputItems, opts.InitialAsyncToolResults, toolOutputTokenLimit)
	exchange.Append(inputItems[beforeRecovered:]...)
	updateContext(repairInterruptedToolCalls(inputItems))
	if len(inputItems) > 0 {
		var err error
		sessionEstimate := 0
		if opts.ForceCompactionBeforeTurn {
			sessionEstimate = compactionThreshold
		}
		inputItems, err = compactIfNeeded(inputItems, sessionEstimate, false)
		if err != nil {
			return nil, fmt.Errorf("pre-turn compaction: %w", err)
		}
	}
	if !opts.OmitExecutionEnvironment {
		updateContext(ensureExecutionEnvironment(inputItems, opts.WorkDir))
	}
	updateContext(ensureAttachmentContext(ctx, inputItems))
	if astraConfigurationUpdateEffort != "" {
		// The update must immediately precede the next user message. Waiting until
		// after pre-turn compaction also avoids sending an update into compaction
		// without re-establishing it afterward.
		before := len(inputItems)
		next := upsertTrailingConfigurationUpdate(inputItems, astraConfigurationUpdateEffort)
		if len(next) == before {
			exchange.ReplaceHistory(next)
		} else {
			exchange.Append(next[before:]...)
		}
		inputItems = next
	}

	// A failed request may already have persisted its unacknowledged mail.
	// Check only restored history that survived compaction, before the new prompt.
	initialMail := llmcontracts.UnreplayedMail(inputItems, opts.Mailbox.Initial, func(raw any) string {
		item, _ := raw.(agenticInputItem)
		if item["type"] != "agent_message" && item["role"] != "user" {
			return ""
		}
		return openAIInputItemContentText(item["content"])
	})

	// Add current prompt with optional attachments
	if len(opts.Attachments) > 0 {
		content := make([]any, 0, 1+len(opts.Attachments))
		if prompt != "" {
			content = append(content, map[string]any{
				"type": "input_text",
				"text": prompt,
			})
		}
		for _, att := range opts.Attachments {
			block, err := att.toInputContent()
			if err != nil {
				return nil, fmt.Errorf("attachment %s: %w", att.FileName, err)
			}
			content = append(content, block)
		}
		appendInput(agenticInputItem{
			"type":    "message",
			"role":    "user",
			"content": content,
		})
	} else if !opts.ContinueFromHistory {
		appendInput(agenticInputItem{
			"type":    "message",
			"role":    "user",
			"content": prompt,
		})
	}

	appendMail := func(batch []llmcontracts.AgentMessage) {
		for _, m := range batch {
			appendInput(agentMailboxItem(m, nativeMail))
		}
	}
	appendMail(initialMail)

	var allText strings.Builder
	startRevisedAnswer := func() {
		allText.Reset()
		if opts.OnResponseBoundary != nil {
			opts.OnResponseBoundary()
		}
	}
	persistSteeringHistory := opts.InitialInputCommit
	firstChanged := 0
	persistedGeneration := compactionGeneration
	persistHistory := func(ctx context.Context, items []any) error {
		if compactionGeneration != persistedGeneration || firstChanged > len(items) {
			firstChanged = 0
		}
		if persistSteeringHistory != nil {
			if err := persistSteeringHistory(ctx, items); err != nil {
				return err
			}
		}
		if opts.OnReplayChanged != nil {
			update := ResponsesReplayUpdate{Items: exchange.Items(), FirstChanged: exchange.FirstChanged(), ReplacesHistory: exchange.ReplacesHistory()}
			if err := opts.OnReplayChanged(ctx, update); err != nil {
				return err
			}
		}
		if opts.OnHistoryChanged != nil {
			if err := opts.OnHistoryChanged(ctx, items, firstChanged); err != nil {
				return err
			}
		} else if opts.OnHistory != nil {
			if err := opts.OnHistory(ctx, items); err != nil {
				return err
			}
		}
		exchange.Committed()
		firstChanged = len(items)
		persistedGeneration = compactionGeneration
		return nil
	}
	pendingAsyncDeliveries := append([]AsyncToolCallRecord(nil), recoveredAsyncDeliveries...)
	for turn := 0; turn < opts.MaxTurns; turn++ {
		// Context helpers insert updates without editing existing messages.
		beforeContext := len(inputItems)
		updateContext(ensureAttachmentContext(ctx, inputItems))
		if !opts.OmitExecutionEnvironment {
			updateContext(ensureExecutionEnvironment(inputItems, opts.WorkDir))
		}
		if len(inputItems) != beforeContext {
			firstChanged = 0
		}
		if persistSteeringHistory != nil || opts.OnHistory != nil || opts.OnHistoryChanged != nil || opts.OnReplayChanged != nil {
			if err := persistHistory(ctx, inputItems); err != nil {
				return nil, err
			}
		}
		recoveryReady = true
		// Prepare once for this turn; filtering remains live for every attempt.
		opts.requestTools, _ = requestjson.Prepare("tools", tools)
		// Summary compaction sends first and trims only after provider overflow.
		_, summarizing := llmcontracts.SummarySystemPromptFromContext(ctx)
		if err := ensureOpenAIAgenticRequestFits(inputItems, tools, opts); err != nil && !summarizing {
			if turn == 0 || !opts.AutoCompaction {
				return nil, err
			}
			var compactErr error
			inputItems, compactErr = compactIfNeeded(inputItems, compactionThreshold, true)
			if compactErr != nil {
				return nil, fmt.Errorf("turn %d preflight compaction: %w", turn+1, compactErr)
			}
			if err := ensureOpenAIAgenticRequestFits(inputItems, tools, opts); err != nil {
				return nil, err
			}
		}
		var turnResult *agenticTurnResult
		localSteering := LocalSteeringInput{}
		overflowRecovered := false
		// Keep text actually delivered to the caller if this sampling attempt
		// fails before it can publish a completed assistant message.
		var partialText strings.Builder
		streamOpts := *opts
		streamOpts.responseText = &partialText
		if turn+1 >= opts.MaxTurns {
			streamOpts.Mailbox.Pending = nil
		}

		turnResult, err := doResponsesStreamTurn(ctx, c, opts.Model, httpretry.StreamTurnPolicy{
			RetryableError: func(err error) bool {
				return isRetryableResponsesTransportError(err)
			},
			Recover: func(err error) (bool, error) {
				if !opts.AutoCompaction || overflowRecovered || !isContextLengthExceededError(err) {
					return false, nil
				}
				compactedItems, compactErr := compactIfNeeded(inputItems, compactionThreshold, true)
				if compactErr != nil {
					return false, fmt.Errorf("turn %d overflow recovery compaction: %w", turn+1, compactErr)
				}
				inputItems = compactedItems
				overflowRecovered = true
				return true, nil
			},
			OnRetry: func(event httpretry.RetryEvent) {
				if httpretry.IsConnectionSetupFailure(event.Err) {
					applog.Infof("[openai-client] reconnecting agentic turn %d after connection error in %v: %v", turn+1, event.Delay, event.Err)
					return
				}
				applog.Infof("[openai-client] retrying agentic turn %d after stream/transport error, retry attempt %d/%d in %v: %v",
					turn+1, event.Attempt, event.MaxRetries, event.Delay, event.Err)
			},
		}, func(attemptCtx context.Context) (*agenticTurnResult, error) {
			return c.sendAgenticTurn(attemptCtx, inputItems, tools, &streamOpts, isChatGPTOAuth)
		})
		if err != nil {
			if text := partialText.String(); text != "" {
				appendInput(agenticInputItem{"type": "message", "role": "assistant", "content": text})
				if saveErr := persistHistory(context.WithoutCancel(ctx), inputItems); saveErr != nil {
					err = errors.Join(err, saveErr)
				}
			}
			providerErr := CategorizeProviderError(fmt.Errorf("turn %d: %w", turn+1, err))
			for _, record := range pendingAsyncDeliveries {
				if opts.OnAsyncToolRejected != nil {
					_ = opts.OnAsyncToolRejected(ctx, record, providerErr)
				}
			}
			return nil, providerErr
		}
		completedSampling = true
		if localSteering.empty() {
			for _, record := range pendingAsyncDeliveries {
				if opts.OnAsyncToolDelivered != nil {
					if err := opts.OnAsyncToolDelivered(ctx, record); err != nil {
						return nil, fmt.Errorf("turn %d mark async tool delivered: %w", turn+1, err)
					}
				}
			}
			pendingAsyncDeliveries = nil
		}

		result.InputTokens += turnResult.inputTokens
		result.LastContextTokens = 0
		if turnResult.inputTokens > 0 {
			result.LastContextTokens = turnResult.inputTokens + turnResult.outputTokens
		}
		result.OutputTokens += turnResult.outputTokens
		result.CachedInputTokens += turnResult.cachedInputTokens
		result.ReasoningTokens += turnResult.reasoningTokens
		result.StopReason = turnResult.stopReason
		if turnResult.model != "" {
			result.Model = turnResult.model
		}
		tokenLedger.observeTurn(turnResult)

		// Collect text from this turn
		allText.WriteString(turnResult.text)

		// Add the response output items to input for multi-turn. Stateless
		// requests use store=false, so reasoning items can only be replayed when
		// they carry their encrypted state rather than just a temporary rs_* ID.
		outputItems := turnResult.outputItems
		if isChatGPTOAuth || isResponsesLiteWebsocketModel(opts.Model) {
			outputItems = statelessOAuthOutputItems(outputItems)
		}
		appendInput(outputItems...)
		if persistSteeringHistory != nil || opts.OnHistory != nil || opts.OnHistoryChanged != nil || opts.OnReplayChanged != nil {
			if err := persistHistory(ctx, inputItems); err != nil {
				return nil, err
			}
		}
		if useStandaloneWebSearch {
			standaloneSearchInput = append([]any(nil), inputItems...)
		}
		if opts.PublishGeneratedImage != nil {
			imageGenerationInput = append([]any(nil), inputItems...)
		}

		// A completed response can race both steering and worker results.
		if len(turnResult.toolCalls) == 0 {
			claimSteering := true
			if opts.HasPendingSteering != nil {
				pending, checkErr := opts.HasPendingSteering(ctx)
				if checkErr != nil {
					return nil, fmt.Errorf("check pending steering: %w", checkErr)
				}
				claimSteering = pending
				if pending {
					inputItems, err = compactIfNeeded(inputItems, tokenLedger.projectedTokens(nil), false)
					if err != nil {
						return nil, fmt.Errorf("turn %d compaction: %w", turn+1, err)
					}
				}
			}
			if claimSteering {
				localSteering, err = claimLocalSteeringAtBoundary(ctx, opts, false)
				if err != nil {
					return nil, fmt.Errorf("turn %d claim local steering: %w", turn+1, err)
				}
			}
			if !localSteering.empty() {
				// Legacy standalone callers may not supply a non-consuming peek.
				if opts.HasPendingSteering == nil {
					inputItems, err = compactIfNeeded(inputItems, tokenLedger.projectedTokens(nil), false)
					if err != nil {
						return nil, fmt.Errorf("turn %d compaction: %w", turn+1, err)
					}
				}
				tools, err = refreshAgenticToolsAtSteeringBoundary(ctx, opts, tools, useStandaloneWebSearch)
				if err != nil {
					return nil, fmt.Errorf("turn %d refresh steering tools: %w", turn+1, err)
				}
				steeringItems, appendErr := appendLocalSteeringInput(nil, localSteering)
				if appendErr != nil {
					return nil, fmt.Errorf("turn %d append local steering: %w", turn+1, appendErr)
				}
				appendInput(steeringItems...)
				if localSteering.Commit != nil {
					if err := localSteering.Commit(ctx, inputItems); err != nil {
						return nil, fmt.Errorf("record consumed steering: %w", err)
					}
					persistSteeringHistory = localSteering.Commit
				}
				mail, mailErr := opts.Mailbox.Next(ctx)
				if mailErr != nil {
					return nil, mailErr
				}
				appendMail(mail)
				if len(mail) > 0 {
					startRevisedAnswer()
				}
				// A user follow-up does not consume the agentic tool-loop budget.
				turn--
				continue
			}
			more, err := opts.Mailbox.Continue(ctx, turn, opts.MaxTurns, appendMail)
			if err != nil {
				return nil, err
			}
			if more {
				startRevisedAnswer()
				continue
			}
			break
		}

		// Execute tools and add results. Async-marked runtime tools are persisted
		// before execution, then delivered in the next Responses turn with the
		// original call_id. Non-async tools keep the existing synchronous path.
		syncTasks := make([]openAIToolExecutionTask, 0, len(turnResult.toolCalls))
		asyncTasks := make([]openAIToolExecutionTask, 0, len(turnResult.toolCalls))
		for _, tc := range turnResult.toolCalls {
			inputJSON := json.RawMessage(tc.Arguments)
			if opts.OnToolUse != nil {
				opts.OnToolUse(tc.Name, inputJSON)
			}
			var inputMap map[string]interface{}
			_ = json.Unmarshal(inputJSON, &inputMap)
			task := openAIToolExecutionTask{call: tc, input: inputJSON, inputMap: inputMap}
			if shouldRunOpenAIToolAsync(opts, tools, tc.Name) {
				record, err := opts.OnAsyncToolCall(ctx, AsyncToolCall{ResponseID: turnResult.responseID, CallID: tc.CallID, Name: tc.Name, Arguments: inputJSON})
				if err != nil {
					return nil, fmt.Errorf("turn %d persist async tool call: %w", turn+1, err)
				}
				task.record = record
				asyncTasks = append(asyncTasks, task)
				continue
			}
			syncTasks = append(syncTasks, task)
		}

		localItemsAfterResponse := make([]any, 0, len(syncTasks)+len(asyncTasks))
		deliveryRecords := make([]AsyncToolCallRecord, 0, len(asyncTasks))
		var saveMu sync.Mutex
		var asyncResultErr error
		completed := func(exec openAIToolExecutionResult) {
			saveMu.Lock()
			defer saveMu.Unlock()
			if exec.webSearchResult != nil {
				searchResult := *exec.webSearchResult
				searchResult.CallID = exec.call.CallID
				webSearchResults = append(webSearchResults, searchResult)
				if opts.OnWebSearchResult != nil {
					opts.OnWebSearchResult(searchResult)
				}
			}
			if opts.OnToolResult != nil && !(exec.webSearchResult != nil && opts.OnWebSearchResult != nil) {
				opts.OnToolResult(exec.call.Name, agenttools.ImageResultSummary(exec.output), exec.isError)
			}

			result.ToolCalls = append(result.ToolCalls, ToolCall{
				Name:   exec.call.Name,
				Input:  exec.inputMap,
				Output: exec.output,
				Error:  exec.isError,
			})

			modelOutput := truncateToolOutputForModelInput(exec.output, toolOutputTokenLimit)
			if len(modelOutput) < len(exec.output) {
				applog.Infof("[openai-client] truncated tool output for model input tool=%s call_id=%s original_bytes=%d truncated_bytes=%d token_limit=%d",
					exec.call.Name, exec.call.CallID, len(exec.output), len(modelOutput), toolOutputTokenLimit)
			}
			toolResultItem := agenticInputItem{
				"type":    "function_call_output",
				"call_id": exec.call.CallID,
				"output":  agenttools.ResponsesImageOutput(modelOutput),
			}
			appendInput(toolResultItem)
			localItemsAfterResponse = append(localItemsAfterResponse, toolResultItem)
			if image, ok := attachment.TakeToolImage(ctx, exec.output); ok && !exec.isError {
				imageBlock := map[string]any{"type": "input_image", "detail": "auto", "image_url": "data:" + image.MediaType + ";base64," + base64.StdEncoding.EncodeToString(image.Data)}
				if exec.call.Name == imageGenerationToolName {
					toolResultItem["output"] = []any{
						map[string]any{"type": "input_text", "text": modelOutput}, imageBlock,
					}
				} else {
					item := agenticInputItem{"type": "message", "role": "user", "content": []any{
						map[string]any{"type": "input_text", "text": "Image returned by view_image: " + image.Name}, imageBlock,
					}}
					appendInput(item)
					localItemsAfterResponse = append(localItemsAfterResponse, item)
				}
			}
			if opts.PublishGeneratedImage != nil {
				imageGenerationInput = append([]any(nil), inputItems...)
			}
			if exec.record.ID != "" {
				if opts.OnAsyncToolResult != nil {
					if err := opts.OnAsyncToolResult(ctx, exec.record, exec.output, exec.isError); err != nil && asyncResultErr == nil {
						asyncResultErr = err
					}
				}
				deliveryRecords = append(deliveryRecords, exec.record)
			}
			if err := persistHistory(context.WithoutCancel(ctx), inputItems); err != nil {
				applog.Infof("[openai-client] intermediate tool transcript save failed; continuing with in-memory history: %v", err)
			}
		}
		executeOpenAIToolTasks(ctx, opts, syncTasks, completed)
		executeOpenAIToolTasks(ctx, opts, asyncTasks, completed)
		if asyncResultErr != nil {
			return nil, asyncResultErr
		}

		// Preserve completed tool results even when cancellation or compaction
		// prevents the next model request from starting.
		if persistSteeringHistory != nil || opts.OnHistory != nil || opts.OnHistoryChanged != nil || opts.OnReplayChanged != nil {
			if err := persistHistory(context.WithoutCancel(ctx), inputItems); err != nil {
				return nil, err
			}
		}
		generationBeforeCompaction := compactionGeneration
		compactedItems, err := compactIfNeeded(inputItems, tokenLedger.projectedTokens(localItemsAfterResponse), false)
		if err != nil {
			return nil, fmt.Errorf("turn %d compaction: %w", turn+1, err)
		}
		inputItems = compactedItems
		if compactionGeneration != generationBeforeCompaction {
			// Resume the required model/tool continuation after compaction
			// before draining pending user input.
			pendingAsyncDeliveries = append(pendingAsyncDeliveries, deliveryRecords...)
			// A mandatory post-compaction model/tool continuation is not a new
			// agent turn and must survive an explicit MaxTurns boundary.
			turn--
			continue
		}

		localSteering, err = claimLocalSteeringAtBoundary(ctx, opts, true)
		if err != nil {
			return nil, fmt.Errorf("turn %d claim local steering: %w", turn+1, err)
		}
		if !localSteering.empty() {
			tools, err = refreshAgenticToolsAtSteeringBoundary(ctx, opts, tools, useStandaloneWebSearch)
			if err != nil {
				return nil, fmt.Errorf("turn %d refresh steering tools: %w", turn+1, err)
			}
			pendingAsyncDeliveries = append(pendingAsyncDeliveries, deliveryRecords...)
			steeringItems, appendErr := appendLocalSteeringInput(nil, localSteering)
			if appendErr != nil {
				return nil, fmt.Errorf("turn %d append local steering: %w", turn+1, appendErr)
			}
			appendInput(steeringItems...)
			if localSteering.Commit != nil {
				if err := localSteering.Commit(ctx, inputItems); err != nil {
					return nil, fmt.Errorf("record consumed steering: %w", err)
				}
				persistSteeringHistory = localSteering.Commit
			}
			// Pending user input extends the active turn even at the tool-loop limit.
			turn--
		} else {
			pendingAsyncDeliveries = append([]AsyncToolCallRecord(nil), deliveryRecords...)
		}
		if _, err := opts.Mailbox.Continue(ctx, turn, opts.MaxTurns, appendMail); err != nil {
			return nil, err
		}
	}
	if persistSteeringHistory != nil || opts.OnHistory != nil || opts.OnHistoryChanged != nil || opts.OnReplayChanged != nil {
		if err := persistHistory(ctx, inputItems); err != nil {
			return nil, err
		}
	}
	result.Text = allText.String()
	if result.Compacted {
		result.CompactedInputItems = append([]any(nil), inputItems...)
	}

	// Update client history
	if !opts.OmitExecutionEnvironment {
		c.History = ensureHistoryEnvironment(c.History, opts.WorkDir)
	}
	c.History = append(c.History, channelUpdate...)
	c.History = append(c.History, Message{Role: "user", Content: prompt})
	c.History = append(c.History, Message{Role: "assistant", Content: result.Text})
	if c.responsesTransportState != nil && isGPT6WorkflowModel(opts.Model) && finalReasoningEffort != "" {
		c.responsesTransportState.commitAstraReasoningEffort(
			opts.Model,
			finalReasoningEffort,
			userHistoryIndex,
			astraConfigurationUpdateEffort != "",
			result.Compacted,
		)
		result.AstraReasoningStateJSON = c.responsesTransportState.astraReasoningStateJSON(opts.Model)
	}
	result.WebSearchResults = append([]WebSearchResult(nil), webSearchResults...)

	return result, nil
}

// RestoreAstraReasoningState restores a durable Astra reasoning session into a
// cold transport. Existing live transport state remains authoritative.
func (c *Client) RestoreAstraReasoningState(model, stateJSON string) error {
	if c == nil || c.responsesTransportState == nil {
		return nil
	}
	return c.responsesTransportState.restoreAstraReasoningStateJSON(model, stateJSON)
}

type openAIToolExecutionTask struct {
	call     toolCallInfo
	input    json.RawMessage
	inputMap map[string]interface{}
	record   AsyncToolCallRecord
}

type openAIToolExecutionResult struct {
	call            toolCallInfo
	inputMap        map[string]interface{}
	output          string
	isError         bool
	record          AsyncToolCallRecord
	webSearchResult *WebSearchResult
}

func normalizeOpenAIFunctionCallArguments(raw any) string {
	args := strings.TrimSpace(stringFromAny(raw))
	if args == "" {
		return "{}"
	}
	return args
}

func shouldRunOpenAIToolAsync(opts *AgenticOptions, tools []ToolDefinition, name string) bool {
	if opts == nil || !opts.EnableAsyncToolCalls || opts.OnAsyncToolCall == nil || opts.OnAsyncToolResult == nil {
		return false
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return false
	}
	for _, tool := range tools {
		if strings.EqualFold(strings.TrimSpace(tool.Name), name) && tool.Async && strings.EqualFold(strings.TrimSpace(tool.Type), "function") {
			return true
		}
	}
	return false
}

func appendRecoveredAsyncToolResults(inputItems *[]any, results []AsyncToolResult, toolOutputTokenLimit int) []AsyncToolCallRecord {
	if len(results) == 0 || inputItems == nil {
		return nil
	}
	deliveries := make([]AsyncToolCallRecord, 0, len(results))
	for _, result := range results {
		record := result.Record
		callID := strings.TrimSpace(record.CallID)
		name := strings.TrimSpace(record.Name)
		if record.ID == "" || callID == "" || name == "" {
			continue
		}
		arguments := strings.TrimSpace(string(result.Arguments))
		if arguments == "" {
			arguments = "{}"
		}
		// A steering checkpoint may already contain this durable async call.
		// Reuse it instead of replaying a duplicate call_id on recovery.
		hasCall, hasOutput := false, false
		for _, raw := range *inputItems {
			item, ok := raw.(map[string]any)
			if !ok || stringFromAny(item["call_id"]) != callID {
				continue
			}
			hasCall = hasCall || item["type"] == "function_call"
			hasOutput = hasOutput || item["type"] == "function_call_output"
		}
		if !hasCall {
			*inputItems = append(*inputItems, agenticInputItem{
				"type": "function_call", "call_id": callID, "name": name, "arguments": arguments,
			})
		}
		if !hasOutput {
			*inputItems = append(*inputItems, agenticInputItem{
				"type": "function_call_output", "call_id": callID,
				"output": agenttools.ResponsesImageOutput(truncateToolOutputForModelInput(result.Output, toolOutputTokenLimit)),
			})
		}
		deliveries = append(deliveries, record)
	}
	return deliveries
}

func completedOpenAIFunctionCallArguments(raw any, streamedArgs string) string {
	args := strings.TrimSpace(stringFromAny(raw))
	if args != "" {
		return args
	}
	return normalizeOpenAIFunctionCallArguments(streamedArgs)
}

func openAIToolCallName(namespace, name string) string {
	namespace = strings.TrimSpace(namespace)
	name = strings.TrimSpace(name)
	if namespace == "" || name == "" {
		return name
	}
	return namespace + "." + name
}

func executeOpenAIToolTasks(ctx context.Context, opts *AgenticOptions, tasks []openAIToolExecutionTask, onComplete ...func(openAIToolExecutionResult)) []openAIToolExecutionResult {
	if len(tasks) == 0 {
		return nil
	}

	results := make([]openAIToolExecutionResult, len(tasks))
	notify := func(r openAIToolExecutionResult) {
		for _, f := range onComplete {
			f(r)
		}
	}
	runOne := func(i int) {
		task := tasks[i]
		output, isError, webSearchResult := runOpenAIToolTask(llmcontracts.WithToolCallID(ctx, task.call.CallID), opts, task.call.Name, task.input)
		if webSearchResult != nil {
			webSearchResult.CallID = task.call.CallID
			webSearchResult.Commands = append(json.RawMessage(nil), task.input...)
		}
		results[i] = openAIToolExecutionResult{
			call:            task.call,
			inputMap:        task.inputMap,
			output:          output,
			isError:         isError,
			record:          task.record,
			webSearchResult: webSearchResult,
		}
		notify(results[i])
	}
	if requestIndex := exclusiveRequestUserInputTask(tasks); requestIndex >= 0 {
		for i, task := range tasks {
			if i == requestIndex {
				runOne(i)
				continue
			}
			results[i] = openAIToolExecutionResult{
				call: task.call, inputMap: task.inputMap,
				output: "tool call rejected: request_user_input must complete in its own model turn", isError: true,
			}
			notify(results[i])
		}
		return results
	}

	if len(tasks) > 1 && allOpenAIToolsReadOnly(tasks) {
		var wg sync.WaitGroup
		wg.Add(len(tasks))
		for i := range tasks {
			go func(idx int) {
				defer wg.Done()
				runOne(idx)
			}(i)
		}
		wg.Wait()
		return results
	}

	for i := range tasks {
		runOne(i)
	}
	return results
}

func exclusiveRequestUserInputTask(tasks []openAIToolExecutionTask) int {
	if len(tasks) < 2 {
		return -1
	}
	for i, task := range tasks {
		if task.call.Name == "request_user_input" {
			return i
		}
	}
	return -1
}

func runOpenAIToolTask(ctx context.Context, opts *AgenticOptions, name string, input json.RawMessage) (string, bool, *WebSearchResult) {
	applog.Debugf("[openai-client] executing tool %s", name)
	if opts != nil && opts.LocalSteeringWakeup != nil {
		// Wait-style runtime tools can observe a turn-local notification
		// to stop waiting when new user input arrives. Ordinary tools
		// are not cancelled and remain responsible for their normal completion.
		ctx = llmcontracts.WithMidTurnSteeringWakeup(ctx, opts.LocalSteeringWakeup)
	}
	input, validationErr := normalizeToolArguments(opts, name, input)
	if validationErr != nil {
		return validationErr.Error(), true, nil
	}
	output := ""
	isError := false
	var err error
	var webSearchResult *WebSearchResult
	if !openAIToolAllowed(opts, name) {
		isError = true
		output = fmt.Sprintf("tool %s is not allowed by this agent", name)
	} else if name == standaloneWebSearchToolName && opts.standaloneWebSearch != nil {
		searchResult, searchIsError, searchErr := opts.standaloneWebSearch(ctx, input)
		output, isError, err = searchResult.Output, searchIsError, searchErr
		if err == nil && !isError {
			webSearchResult = &searchResult
		}
		if err != nil {
			isError = true
			output = err.Error()
		}
	} else if name == imageGenerationToolName && opts.standaloneImageGeneration != nil {
		output, isError, err = opts.standaloneImageGeneration(ctx, input)
		if err != nil {
			isError = true
			output = err.Error()
		}
	} else if opts.ToolExecutor != nil {
		output, isError, err = opts.ToolExecutor(ctx, name, input)
		if err != nil {
			isError = true
			output = err.Error()
		}
	} else {
		output, err = ExecuteTool(ctx, opts.WorkDir, name, input)
		if err != nil {
			isError = true
			output = err.Error()
		}
	}
	return output, isError, webSearchResult
}

func allOpenAIToolsReadOnly(tasks []openAIToolExecutionTask) bool {
	for _, task := range tasks {
		switch task.call.Name {
		case "read_file", "list_files", "grep_search", standaloneWebSearchToolName:
			continue
		default:
			return false
		}
	}
	return true
}

func isContextLengthExceededError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, ErrContextLengthExceeded) {
		return true
	}

	msg := strings.ToLower(strings.TrimSpace(err.Error()))
	if msg == "" {
		return false
	}
	return strings.Contains(msg, "context_length_exceeded") ||
		strings.Contains(msg, "context length") ||
		strings.Contains(msg, "context window") ||
		strings.Contains(msg, "maximum context") ||
		strings.Contains(msg, "prompt is too long") ||
		strings.Contains(msg, "input too long")
}

func estimateInputItemsTokens(inputItems []any) int {
	if len(inputItems) == 0 {
		return 0
	}
	total := 0
	for _, item := range inputItems {
		total += estimateAgenticInputItemTokens(item)
	}
	return total
}

func estimateAgenticInputItemTokens(item any) int {
	bytes := estimateAgenticResponseItemModelVisibleBytes(item)
	if bytes > 0 {
		return approxOpenAITokensFromByteCount(bytes)
	}
	text := openAIInputItemsTranscript([]any{item})
	if text == "" {
		return 0
	}
	return approxOpenAITokenCount(text)
}

func estimateAgenticResponseItemModelVisibleBytes(item any) int {
	if itemMap, ok := item.(map[string]any); ok {
		switch strings.TrimSpace(stringFromAny(itemMap["type"])) {
		case "reasoning", "context_compaction":
			if encryptedContent := stringFromAny(itemMap["encrypted_content"]); encryptedContent != "" {
				return estimateOpenAIReasoningLength(len(encryptedContent))
			}
		case "compaction":
			encryptedContent := stringFromAny(itemMap["encrypted_content"])
			return estimateOpenAIReasoningLength(len(encryptedContent))
		}
	}

	serialized, imagePayloadBytes, imageReplacementBytes, optimizedImageAdjustment, err := marshalAgenticItemAndImageAdjustment(item)
	if err != nil {
		return 0
	}
	if !optimizedImageAdjustment {
		imagePayloadBytes, imageReplacementBytes = agenticImageDataURLEstimateAdjustment(item)
	}
	raw := serialized
	audioPayloadBytes, audioReplacementBytes := agenticAudioDataURLEstimateAdjustment(item)
	encryptedPayloadBytes, encryptedReplacementBytes := agenticEncryptedFunctionOutputEstimateAdjustment(item)
	raw = raw - imagePayloadBytes + imageReplacementBytes - audioPayloadBytes + audioReplacementBytes
	raw = raw - encryptedPayloadBytes + encryptedReplacementBytes
	if raw < 0 {
		return 0
	}
	return raw
}

func marshalAgenticItemAndImageAdjustment(item any) (int, int, int, bool, error) {
	marshalFallback := func() (int, int, int, bool, error) {
		size, err := requestjson.Size(item)
		return size, 0, 0, false, err
	}
	itemMap, ok := item.(map[string]any)
	if !ok {
		return marshalFallback()
	}
	message := false
	switch strings.ToLower(strings.TrimSpace(stringFromAny(itemMap["type"]))) {
	case "message":
		if _, ok := itemMap["content"].([]any); !ok {
			return marshalFallback()
		}
		message = true
	case "function_call", "function_call_output":
		// Arguments and tool output can be large strings too. Count their JSON
		// size without constructing a serialized copy solely for token budgeting.
	default:
		return marshalFallback()
	}

	serialized, removedImageURLBytes, imagePayloadBytes, imageReplacementBytes, optimized, ok := agenticJSONSizeReplacingImageURLs(item, 0)
	if !ok || (optimized && !message) {
		return marshalFallback()
	}
	// A successful count is useful even without an image. Previously ordinary
	// text was scanned here and then marshaled again, discarding the count.
	return serialized + removedImageURLBytes, imagePayloadBytes, imageReplacementBytes, optimized, nil
}

// agenticJSONSizeReplacingImageURLs counts the JSON bytes for decoded Responses
// values without allocating a serialized copy of an image data URL. Unsupported
// Go value types and excessive nesting return ok=false so encoding/json remains
// the compatibility fallback.
func agenticJSONSizeReplacingImageURLs(value any, depth int) (size, removedURLBytes, payloadBytes, replacementBytes int, optimized, ok bool) {
	if depth >= 10000 {
		return 0, 0, 0, 0, false, false
	}
	switch typed := value.(type) {
	case nil:
		return len("null"), 0, 0, 0, false, true
	case bool:
		if typed {
			return len("true"), 0, 0, 0, false, true
		}
		return len("false"), 0, 0, 0, false, true
	case string:
		return agenticJSONEncodedStringSize(typed), 0, 0, 0, false, true
	case float64:
		floatSize, floatOK := requestjson.FloatSize(typed, 64)
		return floatSize, 0, 0, 0, false, floatOK
	case float32:
		floatSize, floatOK := requestjson.FloatSize(float64(typed), 32)
		return floatSize, 0, 0, 0, false, floatOK
	case int:
		return requestjson.IntegerSize(int64(typed)), 0, 0, 0, false, true
	case int8:
		return requestjson.IntegerSize(int64(typed)), 0, 0, 0, false, true
	case int16:
		return requestjson.IntegerSize(int64(typed)), 0, 0, 0, false, true
	case int32:
		return requestjson.IntegerSize(int64(typed)), 0, 0, 0, false, true
	case int64:
		return requestjson.IntegerSize(typed), 0, 0, 0, false, true
	case uint:
		return requestjson.UnsignedIntegerSize(uint64(typed)), 0, 0, 0, false, true
	case uint8:
		return requestjson.UnsignedIntegerSize(uint64(typed)), 0, 0, 0, false, true
	case uint16:
		return requestjson.UnsignedIntegerSize(uint64(typed)), 0, 0, 0, false, true
	case uint32:
		return requestjson.UnsignedIntegerSize(uint64(typed)), 0, 0, 0, false, true
	case uint64:
		return requestjson.UnsignedIntegerSize(typed), 0, 0, 0, false, true
	case []any:
		if typed == nil {
			return len("null"), 0, 0, 0, false, true
		}
		size = 2
		for index, element := range typed {
			if index > 0 {
				size++
			}
			elementSize, elementRemoved, elementPayload, elementReplacement, elementOptimized, elementOK := agenticJSONSizeReplacingImageURLs(element, depth+1)
			if !elementOK {
				return 0, 0, 0, 0, false, false
			}
			size += elementSize
			removedURLBytes += elementRemoved
			payloadBytes += elementPayload
			replacementBytes += elementReplacement
			optimized = optimized || elementOptimized
		}
		return size, removedURLBytes, payloadBytes, replacementBytes, optimized, true
	case map[string]any:
		if typed == nil {
			return len("null"), 0, 0, 0, false, true
		}
		replacedURLKey := ""
		replacedURL := ""
		replacedPayload := ""
		isImage := strings.EqualFold(strings.TrimSpace(stringFromAny(typed["type"])), "input_image")
		if isImage {
			urlKey := "image_url"
			imageURL, hasURL := typed[urlKey].(string)
			if !hasURL || strings.TrimSpace(imageURL) == "" {
				urlKey = "url"
				imageURL, hasURL = typed[urlKey].(string)
			}
			if hasURL && strings.TrimSpace(imageURL) != "" {
				trimmedURL := strings.TrimSpace(imageURL)
				payload, isDataURL := parseAgenticBase64DataURL(trimmedURL, "image/")
				if isDataURL {
					if imageURL != trimmedURL || !agenticImageURLNeedsNoJSONEscaping(trimmedURL, payload) {
						return 0, 0, 0, 0, false, false
					}
					replacedURLKey = urlKey
					replacedURL = imageURL
					replacedPayload = payload
				}
			}
		}

		size = 2
		first := true
		for key, element := range typed {
			if !first {
				size++
			}
			first = false
			size += agenticJSONEncodedStringSize(key) + 1
			if key == replacedURLKey {
				size += 2 // The replaced URL is the JSON string "".
				removedURLBytes += len(replacedURL)
				payloadBytes += len(replacedPayload)
				optimized = true
				if strings.EqualFold(strings.TrimSpace(stringFromAny(typed["detail"])), "original") {
					replacementBytes += estimateAgenticOriginalImageBytesFromValidatedPayload(replacedPayload)
				} else {
					replacementBytes += openAIResizedImageBytesEstimate
				}
				continue
			}
			elementSize, elementRemoved, elementPayload, elementReplacement, elementOptimized, elementOK := agenticJSONSizeReplacingImageURLs(element, depth+1)
			if !elementOK {
				return 0, 0, 0, 0, false, false
			}
			size += elementSize
			removedURLBytes += elementRemoved
			payloadBytes += elementPayload
			replacementBytes += elementReplacement
			optimized = optimized || elementOptimized
		}
		return size, removedURLBytes, payloadBytes, replacementBytes, optimized, true
	default:
		return 0, 0, 0, 0, false, false
	}
}

func agenticJSONEncodedStringSize(value string) int { return requestjson.StringSize(value) }

func agenticImageURLNeedsNoJSONEscaping(value, payload string) bool {
	commaIndex := strings.IndexByte(value, ',')
	if commaIndex < 0 || !agenticCanonicalBase64Payload(payload) {
		return false
	}
	metadata := value[:commaIndex+1]
	for index := 0; index < len(metadata); index++ {
		char := metadata[index]
		if char < 0x20 || char >= 0x7f || char == '"' || char == '\\' || char == '<' || char == '>' || char == '&' {
			return false
		}
	}
	return true
}

var agenticBase64PayloadAlphabet = func() [256]bool {
	const symbols = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/"
	var alphabet [256]bool
	for index := 0; index < len(symbols); index++ {
		alphabet[symbols[index]] = true
	}
	return alphabet
}()

func agenticCanonicalBase64Payload(payload string) bool {
	if len(payload)%4 != 0 {
		return false
	}
	padding := 0
	if len(payload) > 0 && payload[len(payload)-1] == '=' {
		padding = 1
		if len(payload) > 1 && payload[len(payload)-2] == '=' {
			padding = 2
		}
	}
	for index := 0; index < len(payload)-padding; index++ {
		if !agenticBase64PayloadAlphabet[payload[index]] {
			return false
		}
	}
	return true
}

func estimateOpenAIReasoningLength(encodedLen int) int {
	if encodedLen <= 0 {
		return 0
	}
	estimated := encodedLen*3/4 - 650
	if estimated < 0 {
		return 0
	}
	return estimated
}

func estimateOpenAIEncryptedFunctionOutputLength(encodedLen int) int {
	if encodedLen <= 0 {
		return 0
	}
	return (encodedLen*9 + 15) / 16
}

func agenticImageDataURLEstimateAdjustment(item any) (int, int) {
	payloadBytes := 0
	replacementBytes := 0
	forEachAgenticContentBlock(item, func(block map[string]any) {
		if strings.TrimSpace(stringFromAny(block["type"])) != "input_image" {
			return
		}
		imageURL := firstNonEmpty(stringFromAny(block["image_url"]), stringFromAny(block["url"]))
		payload, ok := parseAgenticBase64DataURL(imageURL, "image/")
		if !ok {
			return
		}
		payloadBytes += len(payload)
		if strings.EqualFold(strings.TrimSpace(stringFromAny(block["detail"])), "original") {
			replacementBytes += estimateAgenticOriginalImageBytes(imageURL)
			return
		}
		replacementBytes += openAIResizedImageBytesEstimate
	})
	return payloadBytes, replacementBytes
}

func agenticAudioDataURLEstimateAdjustment(item any) (int, int) {
	payloadBytes := 0
	replacementBytes := 0
	forEachAgenticContentBlock(item, func(block map[string]any) {
		if strings.TrimSpace(stringFromAny(block["type"])) != "input_audio" {
			return
		}
		audioURL := firstNonEmpty(stringFromAny(block["audio_url"]), stringFromAny(block["url"]))
		payload, ok := parseAgenticBase64DataURL(audioURL, "audio/")
		if !ok {
			return
		}
		payloadBytes += len(payload)
		replacementBytes += approxOpenAIBytesForTokens(approxOpenAITokenCount(audioURL))
	})
	return payloadBytes, replacementBytes
}

func agenticEncryptedFunctionOutputEstimateAdjustment(item any) (int, int) {
	payloadBytes := 0
	replacementBytes := 0
	itemMap, ok := item.(map[string]any)
	if !ok {
		return 0, 0
	}
	itemType := strings.ToLower(strings.TrimSpace(stringFromAny(itemMap["type"])))
	switch itemType {
	case "function_call_output", "custom_tool_call_output", "agent_message":
	default:
		return 0, 0
	}
	forEachAgenticContentBlock(itemMap, func(block map[string]any) {
		if strings.TrimSpace(stringFromAny(block["type"])) != "encrypted_content" {
			return
		}
		encryptedContent := stringFromAny(block["encrypted_content"])
		if encryptedContent == "" {
			return
		}
		payloadBytes += len(encryptedContent)
		replacementBytes += estimateOpenAIEncryptedFunctionOutputLength(len(encryptedContent))
	})
	return payloadBytes, replacementBytes
}

func forEachAgenticContentBlock(value any, visit func(map[string]any)) {
	// Responses retains its existing recursive envelope policy and payload-only
	// accounting; the shared walker handles both Go block-array types.
	_ = tokenestimate.VisitContentBlocks(value, func(block tokenestimate.ContentBlock) ([]any, error) {
		fields, ok := block.DecodedObject()
		if !ok {
			return nil, nil
		}
		visit(fields)
		children := make([]any, 0, len(fields))
		for _, nested := range fields {
			switch nested.(type) {
			case []any, []map[string]any, map[string]any:
				children = append(children, nested)
			}
		}
		return children, nil
	})
}

func parseAgenticBase64DataURL(url string, mediaTypePrefix string) (string, bool) {
	if len(url) < len("data:") || !strings.EqualFold(url[:len("data:")], "data:") {
		return "", false
	}
	commaIndex := strings.IndexByte(url, ',')
	if commaIndex < 0 {
		return "", false
	}
	metadata := url[len("data:"):commaIndex]
	payload := url[commaIndex+1:]
	metadataEnd := strings.IndexByte(metadata, ';')
	mediaType := metadata
	parameters := ""
	if metadataEnd >= 0 {
		mediaType = metadata[:metadataEnd]
		parameters = metadata[metadataEnd+1:]
	}
	if len(mediaType) < len(mediaTypePrefix) || !strings.EqualFold(mediaType[:len(mediaTypePrefix)], mediaTypePrefix) {
		return "", false
	}
	hasBase64Marker := false
	for {
		parameterEnd := strings.IndexByte(parameters, ';')
		parameter := parameters
		if parameterEnd >= 0 {
			parameter = parameters[:parameterEnd]
		}
		if strings.EqualFold(parameter, "base64") {
			hasBase64Marker = true
			break
		}
		if parameterEnd < 0 {
			break
		}
		parameters = parameters[parameterEnd+1:]
	}
	if !hasBase64Marker {
		return "", false
	}
	return payload, true
}

func estimateAgenticOriginalImageBytes(imageURL string) int {
	payload, ok := parseAgenticBase64DataURL(imageURL, "image/")
	if !ok {
		return openAIResizedImageBytesEstimate
	}
	if agenticCanonicalBase64Payload(payload) {
		return estimateAgenticOriginalImageBytesFromValidatedURL(imageURL)
	}
	decoded, err := base64.StdEncoding.DecodeString(payload)
	if err != nil {
		return openAIResizedImageBytesEstimate
	}
	return estimateAgenticOriginalImageBytesFromDecoded(decoded)
}

func estimateAgenticOriginalImageBytesFromValidatedURL(imageURL string) int {
	payload, ok := parseAgenticBase64DataURL(imageURL, "image/")
	if !ok {
		return openAIResizedImageBytesEstimate
	}
	return estimateAgenticOriginalImageBytesFromValidatedPayload(payload)
}

func estimateAgenticOriginalImageBytesFromValidatedPayload(payload string) int {
	config, _, err := image.DecodeConfig(base64.NewDecoder(base64.StdEncoding, strings.NewReader(payload)))
	if err != nil || config.Width <= 0 || config.Height <= 0 {
		return openAIResizedImageBytesEstimate
	}
	return estimateAgenticOriginalImageBytesFromConfig(config)
}

func estimateAgenticOriginalImageBytesFromDecoded(decoded []byte) int {
	config, _, err := image.DecodeConfig(bytes.NewReader(decoded))
	if err != nil || config.Width <= 0 || config.Height <= 0 {
		return openAIResizedImageBytesEstimate
	}
	return estimateAgenticOriginalImageBytesFromConfig(config)
}

func estimateAgenticOriginalImageBytesFromConfig(config image.Config) int {
	patchesWide := (config.Width + openAIOriginalImagePatchSize - 1) / openAIOriginalImagePatchSize
	patchesHigh := (config.Height + openAIOriginalImagePatchSize - 1) / openAIOriginalImagePatchSize
	patchCount := patchesWide * patchesHigh
	if patchCount > openAIOriginalImageMaxPatches {
		patchCount = openAIOriginalImageMaxPatches
	}
	return approxOpenAIBytesForTokens(patchCount)
}

func approxOpenAITokenCount(text string) int {
	return tokenestimate.FromText(text)
}

func approxOpenAITokensFromByteCount(bytes int) int {
	return tokenestimate.FromByteCount(bytes)
}

func approxOpenAIBytesForTokens(tokens int) int {
	return tokenestimate.ByteBudget(tokens)
}

func normalizedCompactionThresholdForModel(threshold int, model string) int {
	limit := openAIAutoCompactionTokenLimit(model)
	if threshold <= 0 {
		return limit
	}
	if limit > 0 && threshold > limit {
		return limit
	}
	return threshold
}

func normalizedToolOutputTokenLimit(limit int) int {
	if limit <= 0 {
		return openAIToolOutputTokenLimitDefault
	}
	return limit
}

func truncateToolOutputForModelInput(output string, tokenLimit int) string {
	if _, ok := agenttools.DecodeImageResult(output); ok {
		return output
	}
	return tokenestimate.ToolOutputForModelInput(output, tokenLimit)
}

func openAIAutoCompactionTokenLimit(model string) int {
	contextWindow, ok := openAIModelContextWindow(model)
	if !ok || contextWindow <= 0 {
		return DefaultCompactionThreshold
	}
	return (contextWindow * openAIEffectiveContextPercent) / 100
}

func openAIModelContextWindow(model string) (int, bool) {
	if spec, ok := models.LookupModel(models.ProviderOpenAI, model); ok && spec.ContextWindow > 0 {
		return spec.ContextWindow, true
	}
	return 0, false
}

func (c *Client) compactAgenticInputItems(ctx context.Context, inputItems []any, tools []ToolDefinition, opts *AgenticOptions, isChatGPTOAuth bool) ([]any, string, error) {
	if len(inputItems) == 0 {
		return nil, "", fmt.Errorf("cannot compact empty conversation transcript")
	}

	spec, _ := models.LookupModel(models.ProviderOpenAI, opts.Model)
	useRemoteV2 := strings.TrimSpace(opts.CompactionPrompt) == "" &&
		(isChatGPTOAuth || isResponsesLiteWebsocketModel(opts.Model) || spec.RemoteCompactionV2)
	instructions := compactionInstructions(opts)
	if useRemoteV2 {
		instructions = openAICompactionV2Instructions(opts, isChatGPTOAuth)
	}

	preparedTools, err := requestjson.Prepare("tools", tools)
	if err != nil {
		return nil, "", err
	}
	overhead := approxOpenAITokenCount(instructions)
	if len(tools) > 0 {
		overhead += approxOpenAITokensFromByteCount(len(preparedTools.JSON()))
	}
	trimmedInput, err := trimCompactionInputWithOverhead(inputItems, overhead, opts.Model, opts.ContextWindow)
	if err != nil {
		return nil, "", err
	}
	if len(trimmedInput) == 0 {
		return nil, "", fmt.Errorf("compaction input is empty after trimming")
	}

	if useRemoteV2 {
		compactionOpts := *opts
		compactionOpts.compactionTools = preparedTools
		return c.compactAgenticInputItemsViaResponsesV2(ctx, trimmedInput, tools, &compactionOpts)
	}

	payload := map[string]any{
		"model":               opts.Model,
		"input":               trimmedInput,
		"instructions":        instructions,
		"parallel_tool_calls": len(tools) > 0,
	}
	reasoningPayload := map[string]any{}
	if effort := normalizeReasoningEffort(opts.ReasoningEffort); effort != "" {
		reasoningPayload["effort"] = effort
	}
	if summary := normalizeReasoningSummary(opts.ReasoningSummary); summary != "" {
		reasoningPayload["summary"] = summary
	}
	if len(reasoningPayload) > 0 {
		payload["reasoning"] = reasoningPayload
	}
	delete(payload, "input")
	preparedInput, err := requestjson.PrepareItems("input", trimmedInput)
	if err != nil {
		return nil, "", err
	}
	body, err := preparedInput.Marshal(requestjson.Metadata{Value: payload, Fields: map[string]*requestjson.Field{"tools": preparedTools}})
	if err != nil {
		return nil, "", fmt.Errorf("marshal compaction request: %w", err)
	}
	endpoint, err := c.responsesCompactEndpoint(isChatGPTOAuth)
	if err != nil {
		return nil, "", err
	}
	buildReq := func() (*http.Request, error) {
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		c.applyAuthHeaders(httpReq, isChatGPTOAuth)
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "application/json")
		return httpReq, nil
	}
	resp, err := c.doWithOAuthRecovery(ctx, endpoint, isChatGPTOAuth, buildReq)
	if err != nil {
		return nil, "", CategorizeCompactionError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(resp.Body)
		apiErr := parseAPIError(resp.StatusCode, errBody)
		return nil, "", CategorizeCompactionError(fmt.Errorf("POST %q (compaction): %w", endpoint, apiErr))
	}
	var compacted struct {
		Output []any `json:"output"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&compacted); err != nil {
		return nil, "", fmt.Errorf("decode compaction response: %w", err)
	}
	if len(compacted.Output) == 0 {
		return nil, "", fmt.Errorf("compaction returned empty history")
	}
	return append([]any(nil), compacted.Output...), extractCompactionSummaryFromOutputItems(compacted.Output), nil
}

func (c *Client) compactAgenticInputItemsViaResponsesV2(ctx context.Context, inputItems []any, tools []ToolDefinition, opts *AgenticOptions) ([]any, string, error) {
	compactionInput := append([]any(nil), inputItems...)
	compactionInput = append(compactionInput, agenticInputItem{"type": "compaction_trigger"})

	// Use the normal model-session transport, including WebSocket connection
	// reuse, incremental input tracking, OAuth recovery, and HTTP fallback.
	compactionOpts := *opts
	compactionOpts.System = openAICompactionV2Instructions(opts, strings.TrimSpace(c.auth.APIKey) == "")
	compactionOpts.WebSearchEnabled = false
	compactionOpts.OnText = nil
	compactionOpts.OnThinking = nil
	compactionOpts.OnToolUse = nil
	compactionOpts.OnToolResult = nil
	// Compaction must not consume user steering intended for the next model turn.
	compactionOpts.Mailbox = llmcontracts.MailboxInput{}
	compactionOpts.OnToolBoundarySteering = nil
	compactionOpts.OnLocalSteering = nil
	compactionOpts.LocalSteeringWakeup = nil
	isOAuth := strings.TrimSpace(c.auth.APIKey) == ""
	result, err := doResponsesStreamTurn(ctx, c, opts.Model, httpretry.StreamTurnPolicy{
		RetryableError: isRetryableResponsesTransportError,
	}, func(attemptCtx context.Context) (*agenticTurnResult, error) {
		return c.sendAgenticTurn(attemptCtx, compactionInput, tools, &compactionOpts, isOAuth)
	})
	if err != nil {
		return nil, "", CategorizeCompactionError(fmt.Errorf("compaction response: %w", err))
	}
	compactionItems := make([]any, 0, 1)
	for _, raw := range result.outputItems {
		item, ok := raw.(map[string]any)
		if ok && strings.EqualFold(strings.TrimSpace(stringFromAny(item["type"])), "compaction") {
			compactionItems = append(compactionItems, item)
		}
	}
	if len(compactionItems) != 1 {
		return nil, "", fmt.Errorf("compaction response returned %d compaction items, want 1", len(compactionItems))
	}
	if opts.onCompactionUsage != nil {
		opts.onCompactionUsage(result)
	}
	return buildAgenticRemoteCompactionV2History(inputItems, compactionItems[0]), extractCompactionSummaryFromOutputItems(compactionItems), nil
}

func buildAgenticRemoteCompactionV2History(inputItems []any, compactionItem any) []any {
	retained := make([]any, 0, len(inputItems)+1)
	remaining := openAIRemoteCompactionV2RetainedMessageTokenBudget

	for i := len(inputItems) - 1; i >= 0 && remaining > 0; i-- {
		item, ok := inputItems[i].(map[string]any)
		if !ok || !isRetainedForOpenAIRemoteCompactionV2(item) {
			continue
		}
		tokens := retainedMessageTokenCountForOpenAIRemoteCompactionV2(item)
		if tokens <= 0 {
			tokens = 1
		}
		if tokens > remaining {
			truncated, ok := truncateRetainedMessageForOpenAIRemoteCompactionV2(item, remaining)
			if !ok {
				break // Do not backfill with older messages past an oversized boundary.
			}
			retained = append(retained, truncated)
			break
		}
		retained = append(retained, cloneAgenticMap(item))
		remaining -= tokens
	}

	for i, j := 0, len(retained)-1; i < j; i, j = i+1, j-1 {
		retained[i], retained[j] = retained[j], retained[i]
	}
	retained = append(retained, compactionItem)
	return retained
}

func isRetainedForOpenAIRemoteCompactionV2(item map[string]any) bool {
	itemType := strings.ToLower(strings.TrimSpace(stringFromAny(item["type"])))
	switch strings.ToLower(strings.TrimSpace(stringFromAny(item["role"]))) {
	case "user", "developer", "system":
		return itemType == "message"
	case "assistant":
		if itemType != "message" {
			return false
		}
		text := openAIInputItemContentText(item["content"])
		return !strings.HasPrefix(text, "Message Type: FINAL_ANSWER\n")
	default:
		if itemType != "agent_message" {
			return false
		}
		text := openAIInputItemContentText(item["content"])
		return !strings.HasPrefix(text, "Message Type: FINAL_ANSWER\n") &&
			estimateAgenticInputItemTokens(item) <= openAIToolOutputTokenLimitDefault
	}
}

func retainedMessageTokenCountForOpenAIRemoteCompactionV2(item map[string]any) int {
	if strings.EqualFold(strings.TrimSpace(stringFromAny(item["type"])), "message") {
		switch content := item["content"].(type) {
		case string:
			return approxOpenAITokenCount(content)
		case []any:
			total := 0
			for _, block := range content {
				total += retainedContentTokenCountForOpenAIRemoteCompactionV2(block)
			}
			return total
		}
	}
	return estimateAgenticInputItemTokens(item)
}

func retainedContentTokenCountForOpenAIRemoteCompactionV2(raw any) int {
	if block, ok := raw.(map[string]any); ok {
		switch strings.TrimSpace(stringFromAny(block["type"])) {
		case "input_text", "output_text":
			return approxOpenAITokenCount(firstNonEmpty(stringFromAny(block["text"]), stringFromAny(block["content"])))
		case "input_image":
			// Reuse the context estimator's resized/original image costs. URL-only
			// images also pay the fallback cost; their short URL is not their size.
			imageBytes := openAIResizedImageBytesEstimate
			if strings.EqualFold(strings.TrimSpace(stringFromAny(block["detail"])), "original") {
				imageBytes = estimateAgenticOriginalImageBytes(firstNonEmpty(stringFromAny(block["image_url"]), stringFromAny(block["url"])))
			}
			return approxOpenAITokensFromByteCount(imageBytes)
		}
	}
	return estimateAgenticInputItemTokens(raw)
}

func truncateRetainedMessageForOpenAIRemoteCompactionV2(item map[string]any, tokenBudget int) (map[string]any, bool) {
	if tokenBudget <= 0 {
		return nil, false
	}
	cloned := cloneAgenticMap(item)
	switch content := cloned["content"].(type) {
	case string:
		truncated := truncateTextToOpenAITokenBudget(strings.TrimSpace(content), tokenBudget)
		if truncated == "" {
			return nil, false
		}
		cloned["content"] = truncated
		return cloned, true
	case []any:
		remaining := tokenBudget
		out := make([]any, 0, len(content))
		// Retain the newest suffix, keeping images whole and charging them to
		// the same budget as text. Never modify the original replay blocks.
		for i := len(content) - 1; i >= 0 && remaining > 0; i-- {
			raw := content[i]
			tokens := retainedContentTokenCountForOpenAIRemoteCompactionV2(raw)
			if tokens <= remaining {
				out = append(out, raw)
				remaining -= tokens
				continue
			}
			if block, ok := raw.(map[string]any); ok {
				switch strings.TrimSpace(stringFromAny(block["type"])) {
				case "input_text", "output_text":
					text := firstNonEmpty(stringFromAny(block["text"]), stringFromAny(block["content"]))
					truncated := truncateTextToOpenAITokenBudget(text, remaining)
					if truncated != "" {
						block = cloneAgenticMap(block)
						if _, ok := block["text"]; ok {
							block["text"] = truncated
						} else {
							block["content"] = truncated
						}
						out = append(out, block)
					}
				}
			}
			break
		}
		if len(out) == 0 {
			return nil, false
		}
		for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
			out[i], out[j] = out[j], out[i]
		}
		cloned["content"] = out
		return cloned, true
	default:
		return nil, false
	}
}

func cloneAgenticMap(item map[string]any) map[string]any {
	cloned := make(map[string]any, len(item))
	for key, value := range item {
		cloned[key] = value
	}
	return cloned
}

func truncateTextToOpenAITokenBudget(text string, maxTokens int) string {
	text = strings.TrimSpace(text)
	if maxTokens <= 0 || text == "" {
		return ""
	}
	maxBytes := tokenestimate.ByteBudget(maxTokens)
	if len(text) <= maxBytes {
		return text
	}
	return strings.TrimSpace(tokenestimate.TruncateMiddleWithMarker(text, maxBytes, func(removedBytes, removedRunes int) string {
		return openAITruncationMarker(true, openAIRemovedUnits(true, removedBytes, removedRunes))
	}))
}

func openAITruncationMarker(useTokens bool, removedCount int) string {
	if useTokens {
		return fmt.Sprintf("…%d tokens truncated…", removedCount)
	}
	return fmt.Sprintf("…%d chars truncated…", removedCount)
}

func openAIRemovedUnits(useTokens bool, removedBytes, removedChars int) int {
	if useTokens {
		return approxOpenAITokensFromByteCount(removedBytes)
	}
	return removedChars
}

func openAICompactionV2Instructions(opts *AgenticOptions, isChatGPTOAuth bool) string {
	if opts != nil {
		if system := strings.TrimSpace(opts.System); system != "" {
			return system
		}
	}
	if isChatGPTOAuth {
		return "You are a helpful assistant."
	}
	return ""
}

func compactionInstructions(opts *AgenticOptions) string {
	if opts != nil {
		if prompt := strings.TrimSpace(opts.CompactionPrompt); prompt != "" {
			return prompt
		}
	}
	return openAICompactionInstructions
}

func trimCompactionInputWithOverhead(inputItems []any, overhead int, model string, configuredContextWindow ...int) ([]any, error) {
	contextWindow := 0
	if len(configuredContextWindow) > 0 {
		contextWindow = configuredContextWindow[0]
	}
	if contextWindow <= 0 {
		contextWindow, _ = openAIModelContextWindow(model)
	}
	if contextWindow <= 0 {
		contextWindow = DefaultCompactionThreshold
	}
	if len(inputItems) == 0 {
		return append([]any(nil), inputItems...), nil
	}
	safetyMargin := max(1024, contextWindow/50)
	// This estimate guides best-effort trimming, not admission. The provider
	// decides whether the remaining protected content fits its actual budget.
	safeInputBudget := max(0, contextWindow-16384-safetyMargin)

	itemTokens := make([]int, len(inputItems))
	totalTokens := overhead
	for i, item := range inputItems {
		itemTokens[i] = estimateAgenticInputItemTokens(item)
		totalTokens += itemTokens[i]
	}

	objectiveIndex := compactionObjectiveIndex(inputItems)
	recentIndex := compactionRecentContextIndex(inputItems)
	protected := make([]bool, len(inputItems))
	protected[objectiveIndex] = true
	if recentIndex >= 0 {
		protected[recentIndex] = true
	}
	groups, groupByIndex := indexCompactionTrimGroups(inputItems, protected)
	generatedCandidates, fallbackCandidates := compactionTrimCandidateOrder(inputItems, groupByIndex, protected)
	removedGroups := make([]bool, len(groups))
	removedItems := make([]bool, len(inputItems))
	generatedCursor, fallbackCursor := 0, 0
	removedCount := 0

	for totalTokens+32 > safeInputBudget {
		groupIndex := nextCompactionTrimGroup(groups, removedGroups, generatedCandidates, &generatedCursor)
		if groupIndex < 0 {
			groupIndex = nextCompactionTrimGroup(groups, removedGroups, fallbackCandidates, &fallbackCursor)
		}
		if groupIndex >= 0 {
			group := groups[groupIndex]
			removedGroups[groupIndex] = true
			for _, index := range group.indexes {
				removedItems[index] = true
				removedCount++
				totalTokens -= itemTokens[index]
			}
			continue
		}

		// Every removable group is gone. Keep protected messages intact and
		// let the provider decide whether the compaction request fits.
		break
	}

	trimmed := make([]any, 0, len(inputItems)-removedCount)
	for i, item := range inputItems {
		if removedItems[i] {
			continue
		}
		trimmed = append(trimmed, item)
	}
	return trimmed, nil
}

type compactionTrimGroup struct {
	indexes   []int
	protected bool
}

func indexCompactionTrimGroups(items []any, protected []bool) ([]compactionTrimGroup, []int) {
	groups := make([]compactionTrimGroup, 0, len(items))
	groupByIndex := make([]int, len(items))
	toolGroupsByCallID := make(map[string]int)
	for i, raw := range items {
		item, ok := raw.(map[string]any)
		itemType := ""
		callID := ""
		if ok {
			itemType = strings.ToLower(strings.TrimSpace(stringFromAny(item["type"])))
			if isCompactionToolPairType(itemType) {
				callID = strings.TrimSpace(stringFromAny(item["call_id"]))
			}
		}

		groupIndex := -1
		if callID != "" {
			if existingGroup, exists := toolGroupsByCallID[callID]; exists {
				groupIndex = existingGroup
			}
		}
		if groupIndex < 0 {
			groupIndex = len(groups)
			groups = append(groups, compactionTrimGroup{})
			if callID != "" {
				toolGroupsByCallID[callID] = groupIndex
			}
		}
		groups[groupIndex].indexes = append(groups[groupIndex].indexes, i)
		groups[groupIndex].protected = groups[groupIndex].protected || protected[i]
		groupByIndex[i] = groupIndex
	}
	return groups, groupByIndex
}

func isCompactionToolPairType(itemType string) bool {
	switch itemType {
	case "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output":
		return true
	default:
		return false
	}
}

func compactionTrimCandidateOrder(items []any, groupByIndex []int, protected []bool) (generated, fallback []int) {
	groupCount := 0
	for _, groupIndex := range groupByIndex {
		if groupIndex+1 > groupCount {
			groupCount = groupIndex + 1
		}
	}
	seenGenerated := make([]bool, groupCount)
	seenFallback := make([]bool, groupCount)
	for i, raw := range items {
		if protected[i] {
			continue
		}
		groupIndex := groupByIndex[i]
		if !seenFallback[groupIndex] {
			seenFallback[groupIndex] = true
			fallback = append(fallback, groupIndex)
		}
		item, ok := raw.(map[string]any)
		if !ok || isCodexGeneratedInputItem(item) {
			if !seenGenerated[groupIndex] {
				seenGenerated[groupIndex] = true
				generated = append(generated, groupIndex)
			}
		}
	}
	return generated, fallback
}

func nextCompactionTrimGroup(groups []compactionTrimGroup, removed []bool, candidates []int, cursor *int) int {
	for *cursor < len(candidates) {
		groupIndex := candidates[*cursor]
		(*cursor)++
		if removed[groupIndex] || groups[groupIndex].protected {
			continue
		}
		return groupIndex
	}
	return -1
}

func compactionRequestFixedTokenOverhead(tools []ToolDefinition, instructions string) int {
	total := 0
	if instructions != "" {
		total += approxOpenAITokenCount(instructions)
	}
	if len(tools) > 0 {
		if encoded, err := json.Marshal(tools); err == nil {
			total += approxOpenAITokensFromByteCount(len(encoded))
		}
	}
	return total
}

func compactionObjectiveIndex(items []any) int {
	firstMessage := -1
	for i, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		itemType := strings.ToLower(strings.TrimSpace(stringFromAny(item["type"])))
		if itemType != "message" {
			continue
		}
		if firstMessage < 0 {
			firstMessage = i
		}
		role := strings.ToLower(strings.TrimSpace(stringFromAny(item["role"])))
		if role == "user" {
			return i
		}
	}
	if firstMessage >= 0 {
		return firstMessage
	}
	return 0
}

func compactionRecentContextIndex(items []any) int {
	for i := len(items) - 1; i >= 0; i-- {
		item, ok := items[i].(map[string]any)
		if !ok {
			continue
		}
		if !isCodexGeneratedInputItem(item) {
			return i
		}
	}
	if len(items) == 0 {
		return -1
	}
	return len(items) - 1
}

func ensureOpenAIAgenticRequestFits(inputItems []any, tools []ToolDefinition, opts *AgenticOptions) error {
	if opts == nil {
		return nil
	}
	window := opts.ContextWindow
	if window <= 0 {
		var ok bool
		window, ok = openAIModelContextWindow(opts.Model)
		if !ok || window <= 0 {
			window = 200000
		}
	}
	reserved := opts.MaxOutputTokens
	if reserved <= 0 {
		reserved = 16384
	}
	safety := max(1024, window/50)
	safe := window - reserved - safety
	var tokens int
	if opts.requestTools != nil {
		tokens = estimateInputItemsTokens(inputItems) + approxOpenAITokenCount(opts.System) + 32
		if len(tools) > 0 {
			tokens += approxOpenAITokensFromByteCount(len(opts.requestTools.JSON()))
		}
	} else {
		tokens = estimateCompactionRequestTokens(inputItems, tools, opts.System) + 32
	}
	if tokens <= safe {
		return nil
	}
	return llmcontracts.NewCategorizedError(llmcontracts.ErrorContextWindowExceeded, "OpenAI Responses preflight", fmt.Errorf("complete request requires %d input tokens; safe limit is %d", tokens, safe))
}

func estimateCompactionRequestTokens(inputItems []any, tools []ToolDefinition, instructions string) int {
	return estimateInputItemsTokens(inputItems) + compactionRequestFixedTokenOverhead(tools, instructions)
}

func isCodexGeneratedInputItem(item map[string]any) bool {
	itemType := strings.ToLower(strings.TrimSpace(stringFromAny(item["type"])))
	switch itemType {
	case "function_call",
		"function_call_output",
		"custom_tool_call",
		"custom_tool_call_output",
		"tool_search_call",
		"tool_search_output",
		"web_search_call",
		"image_generation_call":
		return true
	case "message":
		return strings.EqualFold(strings.TrimSpace(stringFromAny(item["role"])), "developer")
	default:
		return false
	}
}

func extractCompactionSummaryFromOutputItems(items []any) string {
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		itemType := strings.ToLower(strings.TrimSpace(stringFromAny(item["type"])))
		if itemType != "compaction" {
			continue
		}
		content := strings.TrimSpace(firstNonEmpty(
			stringFromAny(item["summary"]),
			stringFromAny(item["content"]),
		))
		if content != "" {
			return content
		}
	}

	return ""
}

func openAIInputItemsTranscript(inputItems []any) string {
	var sb strings.Builder
	for _, raw := range inputItems {
		item, ok := raw.(map[string]any)
		if !ok {
			continue
		}

		switch strings.TrimSpace(stringFromAny(item["type"])) {
		case "message":
			role := firstNonEmpty(stringFromAny(item["role"]), "user")
			text := openAIInputItemContentText(item["content"])
			if strings.TrimSpace(text) == "" {
				continue
			}
			fmt.Fprintf(&sb, "%s:\n%s\n\n", strings.ToUpper(role), strings.TrimSpace(text))
		case "function_call":
			name := firstNonEmpty(stringFromAny(item["name"]), "tool")
			args := strings.TrimSpace(stringFromAny(item["arguments"]))
			if args == "" {
				args = "{}"
			}
			fmt.Fprintf(&sb, "TOOL_CALL %s:\n%s\n\n", name, args)
		case "function_call_output":
			output := openAIExtractToolOutputText(item["output"])
			if output == "" {
				output = "(no output)"
			}
			fmt.Fprintf(&sb, "TOOL_RESULT %s:\n%s\n\n", firstNonEmpty(stringFromAny(item["call_id"]), "call"), output)
		default:
			blob, err := json.Marshal(item)
			if err != nil {
				continue
			}
			fmt.Fprintf(&sb, "EVENT:\n%s\n\n", string(blob))
		}
	}
	return strings.TrimSpace(sb.String())
}

func openAIInputItemContentText(raw any) string {
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case []any:
		parts := make([]string, 0, len(v))
		for _, item := range v {
			block, ok := item.(map[string]any)
			if !ok {
				continue
			}
			switch strings.TrimSpace(stringFromAny(block["type"])) {
			case "input_text", "output_text":
				if text := strings.TrimSpace(firstNonEmpty(stringFromAny(block["text"]), stringFromAny(block["content"]))); text != "" {
					parts = append(parts, text)
				}
			case "input_image":
				parts = append(parts, "[image attachment]")
			default:
				if text := strings.TrimSpace(firstNonEmpty(stringFromAny(block["text"]), stringFromAny(block["content"]))); text != "" {
					parts = append(parts, text)
				}
			}
		}
		return strings.TrimSpace(strings.Join(parts, "\n"))
	default:
		return ""
	}
}

// agenticTurnResult holds the parsed result of a single API turn.
type agenticTurnResult struct {
	text              string
	outputItems       []any
	toolCalls         []toolCallInfo
	responseID        string
	stopReason        string
	model             string
	inputTokens       int
	outputTokens      int
	cachedInputTokens int
	reasoningTokens   int
}

// agenticSessionTokenLedger keeps a running estimate of immediate next-turn
// token pressure. It tracks the most recent observed turn footprint and adds
// locally appended items after that turn (for example tool outputs).
type agenticSessionTokenLedger struct {
	lastObservedTotalTokens int
	hasObservedTotalTokens  bool
}

func (l *agenticSessionTokenLedger) observeTurn(result *agenticTurnResult) {
	if result == nil {
		return
	}
	observedTotal := result.inputTokens + result.outputTokens
	if observedTotal <= 0 {
		return
	}
	l.lastObservedTotalTokens = observedTotal
	l.hasObservedTotalTokens = true
}

func (l *agenticSessionTokenLedger) projectedTokens(localItemsAfterResponse []any) int {
	localEstimate := estimateInputItemsTokens(localItemsAfterResponse)
	if !l.hasObservedTotalTokens {
		return localEstimate
	}
	return l.lastObservedTotalTokens + localEstimate
}

func (l *agenticSessionTokenLedger) reset() {
	l.lastObservedTotalTokens = 0
	l.hasObservedTotalTokens = false
}

func normalizedAstraReasoningEffort(model, value string) string {
	if !isGPT6WorkflowModel(model) {
		return ""
	}
	if effort := normalizeReasoningEffort(value); effort != "" {
		return effort
	}
	return responsesLiteDefaultReasoningEffort(model)
}

func astraConfigurationUpdateItem(effort string) agenticInputItem {
	return agenticInputItem{
		"type":      "configuration_update",
		"reasoning": map[string]any{"effort": effort},
	}
}

func latestConfigurationUpdateEffort(items []any) string {
	for i := len(items) - 1; i >= 0; i-- {
		item, ok := items[i].(map[string]any)
		if !ok || !strings.EqualFold(strings.TrimSpace(stringFromAny(item["type"])), "configuration_update") {
			continue
		}
		reasoning, _ := item["reasoning"].(map[string]any)
		return normalizeReasoningEffort(stringFromAny(reasoning["effort"]))
	}
	return ""
}

func upsertTrailingConfigurationUpdate(items []any, effort string) []any {
	update := astraConfigurationUpdateItem(effort)
	if len(items) == 0 {
		return append(items, update)
	}
	item, ok := items[len(items)-1].(map[string]any)
	if ok && strings.EqualFold(strings.TrimSpace(stringFromAny(item["type"])), "configuration_update") {
		items[len(items)-1] = update
		return items
	}
	return append(items, update)
}

func statelessOAuthOutputItems(items []any) []any {
	filtered := make([]any, 0, len(items))
	for _, raw := range items {
		item, ok := raw.(map[string]any)
		if ok && strings.EqualFold(strings.TrimSpace(stringFromAny(item["type"])), "reasoning") &&
			strings.TrimSpace(stringFromAny(item["encrypted_content"])) == "" {
			continue
		}
		filtered = append(filtered, raw)
	}
	return filtered
}

// The destination model determines the wire format, including when two
// Responses models share a provider. Replace entries in the request slice
// only, since the original maps may belong to a saved checkpoint.
func convertMailboxHistory(items []any, box llmcontracts.MailboxInput, native bool) {
	for i, raw := range items {
		item, ok := raw.(agenticInputItem)
		if !ok {
			continue
		}
		if !native {
			if item["type"] == "agent_message" {
				items[i] = agentMailboxItem(llmcontracts.AgentMessage{Text: openAIInputItemContentText(item["content"])}, false)
			}
			continue
		}
		if box.Recipient == "" || item["type"] != "message" || item["role"] != "user" {
			continue
		}
		text, ok := item["content"].(string)
		if !ok {
			blocks, _ := item["content"].([]any)
			if len(blocks) != 1 {
				continue
			}
			part, _ := blocks[0].(map[string]any)
			if part["type"] != "input_text" {
				continue
			}
			text, _ = part["text"].(string)
		}
		if author := models.TaskMailSender(text); author != "" && !box.UserQuotes[text] {
			items[i] = agentMailboxItem(llmcontracts.AgentMessage{Author: author, Recipient: box.Recipient, Text: text}, true)
		}
	}
}

func agentMailboxItem(m llmcontracts.AgentMessage, native bool) agenticInputItem {
	if !native || m.Author == "" {
		return agenticInputItem{"type": "message", "role": "user", "content": m.Text}
	}
	return agenticInputItem{"type": "agent_message", "author": m.Author, "recipient": m.Recipient, "content": []any{map[string]any{"type": "input_text", "text": m.Text}}}
}

func appendLocalSteeringInput(inputItems []any, steering LocalSteeringInput) ([]any, error) {
	messages := steering.Messages
	if len(messages) == 0 {
		messages = []LocalSteeringMessage{{Text: steering.Text, Attachments: steering.Attachments}}
	}
	for _, message := range messages {
		var err error
		inputItems, err = appendLocalSteeringMessage(inputItems, message)
		if err != nil {
			return inputItems, err
		}
	}
	return inputItems, nil
}

func appendLocalSteeringMessage(inputItems []any, message LocalSteeringMessage) ([]any, error) {
	text := strings.TrimSpace(message.Text)
	if len(message.Attachments) == 0 {
		if text == "" {
			return inputItems, nil
		}
		return append(inputItems, agenticInputItem{
			"type": "message", "role": "user", "content": text,
		}), nil
	}

	content := make([]any, 0, len(message.Attachments)+1)
	if text != "" {
		content = append(content, map[string]any{"type": "input_text", "text": text})
	}
	for _, attachment := range message.Attachments {
		if attachment == nil {
			continue
		}
		block, err := attachment.toInputContent()
		if err != nil {
			return inputItems, fmt.Errorf("attachment %s: %w", attachment.FileName, err)
		}
		content = append(content, block)
	}
	if len(content) == 0 {
		return inputItems, nil
	}
	return append(inputItems, agenticInputItem{
		"type": "message", "role": "user", "content": content,
	}), nil
}

func claimLocalSteeringAtBoundary(ctx context.Context, opts *AgenticOptions, includeLegacyToolBoundary bool) (LocalSteeringInput, error) {
	if opts == nil {
		return LocalSteeringInput{}, nil
	}
	if opts.OnLocalSteering != nil {
		steering, err := opts.OnLocalSteering(ctx)
		steering.Text = strings.TrimSpace(steering.Text)
		return steering, err
	}
	if includeLegacyToolBoundary && opts.OnToolBoundarySteering != nil {
		text, err := opts.OnToolBoundarySteering(ctx)
		return LocalSteeringInput{Text: strings.TrimSpace(text)}, err
	}
	return LocalSteeringInput{}, nil
}

func agenticToolDefinitions(opts *AgenticOptions, includeStandaloneWebSearch bool) []ToolDefinition {
	if opts == nil {
		return nil
	}
	var tools []ToolDefinition
	if !opts.DisableTools {
		if !opts.SkipDefaultTools {
			tools = DefaultTools()
		}
		tools = append(tools, opts.ExtraTools...)
		// Retain candidates; filter immediately before each request.
	}
	if includeStandaloneWebSearch {
		tools = append(tools, standaloneWebSearchTool())
	}
	if opts.PublishGeneratedImage != nil && !opts.DisableTools && !opts.SkipDefaultTools {
		tools = append(tools, imageGenerationTool())
	}
	return prepareStrictTools(tools)
}

func refreshAgenticToolsAtSteeringBoundary(ctx context.Context, opts *AgenticOptions, current []ToolDefinition, includeStandaloneWebSearch bool) ([]ToolDefinition, error) {
	if opts == nil || opts.OnSteeringToolRefresh == nil {
		return current, nil
	}
	snapshot, err := opts.OnSteeringToolRefresh(ctx)
	if err != nil {
		return current, err
	}
	opts.ExtraTools = append([]ToolDefinition(nil), snapshot.ExtraTools...)
	opts.SkipDefaultTools = snapshot.SkipDefaultTools
	opts.ToolExecutor = snapshot.ToolExecutor
	opts.ToolFilter = snapshot.ToolFilter
	return agenticToolDefinitions(opts, includeStandaloneWebSearch), nil
}

// sendAgenticTurn sends a single request and returns parsed results.
func (c *Client) sendAgenticTurn(ctx context.Context, inputItems []any, tools []ToolDefinition, opts *AgenticOptions, isChatGPTOAuth bool) (*agenticTurnResult, error) {
	policy := httpretry.DefaultPolicy()
	policy.MaxRetries = 0
	policy.AllowReplay = true
	policy.RetryableError = isRetryableResponsesTransportError
	policy.OnRetry = func(event httpretry.RetryEvent) {
		applog.Infof("[openai-client] stream error before output, retry attempt %d/%d in %v: %v", event.Attempt, event.MaxRetries, event.Delay, event.Err)
	}
	result, err := httpretry.DoStream(ctx, policy, func(attemptCtx context.Context) (*agenticTurnResult, bool, error) {
		attemptOpts := *opts
		observed := false
		attemptOpts.OnText = func(text string) {
			observed = true
			if opts.OnText != nil {
				opts.OnText(text)
			}
		}
		attemptOpts.OnThinking = func(text string) {
			observed = true
			if opts.OnThinking != nil {
				opts.OnThinking(text)
			}
		}
		attemptOpts.OnToolUse = func(name string, input json.RawMessage) {
			observed = true
			if opts.OnToolUse != nil {
				opts.OnToolUse(name, input)
			}
		}
		attemptOpts.OnToolResult = func(name, output string, isError bool) {
			observed = true
			if opts.OnToolResult != nil {
				opts.OnToolResult(name, output, isError)
			}
		}
		result, err := c.sendAgenticTurnOnce(attemptCtx, inputItems, tools, &attemptOpts, isChatGPTOAuth)
		return result, observed, err
	})
	return result, err
}

func (c *Client) sendAgenticTurnOnce(ctx context.Context, inputItems []any, tools []ToolDefinition, opts *AgenticOptions, isChatGPTOAuth bool) (*agenticTurnResult, error) {
	var preparedRequestTools *requestjson.Field
	if opts.requestTools != nil {
		indices := make([]int, 0, len(tools))
		filtered := make([]ToolDefinition, 0, len(tools))
		for i, tool := range tools {
			if openAIToolAllowed(opts, strings.TrimSpace(tool.Name)) {
				indices = append(indices, i)
				filtered = append(filtered, tool)
			}
		}
		preparedRequestTools, _ = opts.requestTools.Select(indices, nil)
		tools = filtered
	} else {
		tools = filterToolDefinitions(append([]ToolDefinition(nil), tools...), func(name string) bool { return openAIToolAllowed(opts, name) })
	}
	payload := map[string]any{
		"prompt_cache_key": c.sessionID,
		"model":            opts.Model,
		"input":            inputItems,
		"stream":           true,
	}

	applyServiceTier(payload, opts.Model, opts.ServiceTier)
	applyDefaultResponsesTextVerbosity(payload, opts.Model)

	if !isChatGPTOAuth {
		payload["max_output_tokens"] = opts.MaxOutputTokens
	}

	if isChatGPTOAuth {
		payload["store"] = false
		payload["include"] = []string{"reasoning.encrypted_content"}
	}

	system := strings.TrimSpace(opts.System)
	if system == "" && isChatGPTOAuth {
		system = "You are a helpful assistant."
	}
	if system != "" {
		payload["instructions"] = system
	}

	reasoningPayload := map[string]any{}
	reasoningEffort := opts.ReasoningEffort
	if strings.TrimSpace(opts.RequestLevelReasoningEffort) != "" {
		reasoningEffort = opts.RequestLevelReasoningEffort
	}
	if effort := normalizeReasoningEffort(reasoningEffort); effort != "" {
		reasoningPayload["effort"] = effort
	}
	if summary := normalizeReasoningSummary(opts.ReasoningSummary); summary != "" {
		reasoningPayload["summary"] = summary
	}
	if len(reasoningPayload) > 0 {
		payload["reasoning"] = reasoningPayload
	}

	if len(tools) > 0 {
		payload["tools"] = tools
	}

	// Standard Responses requests use OpenAI's hosted web_search. Responses Lite
	// requests already carry the client-executed web.run namespace in tools.
	if opts.WebSearchEnabled && openAIModelSupportsWebSearch(opts.Model) && !isResponsesLiteWebsocketModel(opts.Model) &&
		(opts.ToolFilter == nil || opts.ToolFilter(openAIWebSearchToolType)) {
		existing, _ := payload["tools"].([]ToolDefinition)
		rawTools := make([]any, 0, len(existing)+1)
		for _, t := range existing {
			rawTools = append(rawTools, t)
		}
		rawTools = append(rawTools, map[string]any{"type": openAIWebSearchToolType})
		payload["tools"] = rawTools
	}

	// Enable automatic context truncation so the model can keep working when
	// the conversation grows beyond the context window. Without this (default
	// is "disabled"), the model fills context with tool results (file reads)
	// and then silently stops making tool calls — appearing to "complete"
	// without doing any work.
	// Only supported on the direct API (api.openai.com), not the ChatGPT OAuth endpoint.
	if !isChatGPTOAuth {
		payload["truncation"] = "auto"
	}

	if preparedRequestTools != nil {
		// Native tools are small request-specific additions. Reuse the prepared
		// prefix without caching the permission decision above.
		if combined, ok := payload["tools"].([]any); ok && len(combined) >= len(tools) {
			indices := make([]int, len(tools))
			for i := range indices {
				indices[i] = i
			}
			if selected, err := preparedRequestTools.Select(indices, combined[len(tools):]); err == nil {
				payload["tools"] = json.RawMessage(selected.JSON())
			}
		} else if len(tools) > 0 {
			payload["tools"] = json.RawMessage(preparedRequestTools.JSON())
		}
	}
	if opts.compactionTools != nil && !opts.WebSearchEnabled && len(tools) > 0 {
		payload["tools"] = json.RawMessage(opts.compactionTools.JSON())
	}

	if c.supportsResponsesWebsockets {
		useResponsesLite := isResponsesLiteWebsocketModel(opts.Model)
		wsPayload := buildStandardResponsesWebsocketPayload(payload)
		if useResponsesLite {
			wsPayload = buildResponsesLiteWebsocketPayload(payload, system, c.sessionID)
		}
		openStream := func(useWebsocket bool) (*responsesEventIterator, error) {
			if err := llmcontracts.CheckBeforeModelSend(ctx); err != nil {
				return nil, err
			}
			if useWebsocket {
				wsOptions := responsesWebsocketStreamOptions{Model: opts.Model}
				return c.openResponsesWebsocketStream(ctx, wsPayload, isChatGPTOAuth, wsOptions)
			}
			return c.openResponsesHTTPStream(ctx, wsPayload, isChatGPTOAuth, useResponsesLite)
		}
		useWebsocket := !c.responsesTransportState.websocketDisabled.Load()
		body, wsErr := openStream(useWebsocket)
		if useWebsocket && shouldFallbackResponsesWebsocket(ctx, wsErr) {
			c.responsesTransportState.disableWebsocket()
			return nil, wsErr
		}
		if wsErr != nil {
			return nil, wsErr
		}
		onText := func(text string) {
			if opts.OnText != nil {
				opts.OnText(text)
			}
		}
		onThinking := func(text string) {
			if opts.OnThinking != nil {
				opts.OnThinking(text)
			}
		}
		onToolUse := func(name string, input json.RawMessage) {
			if opts.OnToolUse != nil {
				opts.OnToolUse(name, input)
			}
		}
		onToolResult := func(name, output string, isError bool) {
			if opts.OnToolResult != nil {
				opts.OnToolResult(name, output, isError)
			}
		}
		result, wsErr := c.parseAgenticEvents(ctx, body, onText, onThinking, onToolUse, onToolResult, opts.responseText, opts.Mailbox.Pending)
		body.Close()
		if wsErr != nil && useWebsocket && shouldFallbackResponsesWebsocket(ctx, wsErr) {
			c.responsesTransportState.disableWebsocket()
		}
		if wsErr != nil {
			return result, httpretry.NewStreamError(wsErr)
		}
		return result, nil
	}

	body, err := requestjson.MarshalArrayField(payload, "input")
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	endpoint, err := c.responsesEndpoint(isChatGPTOAuth)
	if err != nil {
		return nil, err
	}

	buildReq := func() (*http.Request, error) {
		if err := llmcontracts.CheckBeforeModelSend(ctx); err != nil {
			return nil, err
		}
		httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		c.applyAuthHeaders(httpReq, isChatGPTOAuth)
		httpReq.Header.Set("Content-Type", "application/json")
		httpReq.Header.Set("Accept", "text/event-stream")
		return httpReq, nil
	}

	resp, err := c.doWithOAuthRecovery(ctx, endpoint, isChatGPTOAuth, buildReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	for k, v := range resp.Header {
		kl := strings.ToLower(k)
		if strings.Contains(kl, "ratelimit") || strings.Contains(kl, "rate-limit") || strings.Contains(kl, "retry") || strings.Contains(kl, "x-openai") || strings.Contains(kl, "x-request") {
			applog.Debugf("[openai-headers] %s: %v", k, v)
		}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(resp.Body)
		trimmed := strings.TrimSpace(string(errBody))
		if trimmed == "" {
			return nil, httpretry.NewResponseError(resp, fmt.Errorf("POST %q: %d %s", endpoint, resp.StatusCode, http.StatusText(resp.StatusCode)))
		}
		return nil, httpretry.NewResponseError(resp, fmt.Errorf("POST %q: %d %s %s", endpoint, resp.StatusCode, http.StatusText(resp.StatusCode), trimmed))
	}

	result, err := c.parseAgenticEvents(ctx, newResponsesEventIterator(resp.Body), opts.OnText, opts.OnThinking, opts.OnToolUse, opts.OnToolResult, opts.responseText, opts.Mailbox.Pending)
	if err != nil {
		return result, httpretry.NewStreamError(err)
	}
	return result, nil
}

func (c *Client) parseAgenticEvents(ctx context.Context, scanner *responsesEventIterator, onText func(string), onThinking func(string), onToolUse func(string, json.RawMessage), onToolResult func(string, string, bool), textBuilder *strings.Builder, pending func(context.Context) bool) (*agenticTurnResult, error) {
	result := &agenticTurnResult{}
	if textBuilder == nil {
		textBuilder = &strings.Builder{}
	}
	textStart := textBuilder.Len()
	var completed map[string]any
	var activeID string
	sawThinking := false
	toolStarted := false

	// Track function calls being built incrementally
	type fnCallState struct {
		callID    string
		namespace string
		name      string
		args      strings.Builder
	}
	fnCalls := make(map[int]*fnCallState)
	// bool value indicates whether the emitted tool-use had display detail.
	providerNativeToolUseEmitted := make(map[string]bool)

	emitter := newOpenAITextStreamEmitter(func(text string) {
		textBuilder.WriteString(text)
		if onText != nil {
			onText(text)
		}
	})

	var header struct {
		Type string `json:"type"`
	}
	var text struct {
		Delta string `json:"delta"`
	}
	for scanner.Scan() {
		event := scanner.event
		data := event.data
		typ := strings.TrimSpace(event.typ)
		if !event.websocket {
			header.Type = ""
			if err := json.Unmarshal(data, &header); err != nil {
				continue
			}
			typ = strings.TrimSpace(firstNonEmpty(header.Type, typ))
		}
		if typ == "response.output_text.delta" {
			text.Delta = ""
			if json.Unmarshal(data, &text) == nil && text.Delta != "" {
				emitter.Write(text.Delta)
			}
			continue
		}
		if typ == "response.function_call_arguments.delta" || typ == "response.reasoning_text.delta" || typ == "response.reasoning_summary_text.delta" {
			var delta struct {
				Delta string  `json:"delta"`
				Index float64 `json:"output_index"`
			}
			if json.Unmarshal(data, &delta) == nil {
				if typ == "response.function_call_arguments.delta" {
					emitter.FlushBoundary()
					if fc := fnCalls[int(delta.Index)]; fc != nil && delta.Delta != "" {
						fc.args.WriteString(delta.Delta)
					}
				} else if onThinking != nil && delta.Delta != "" {
					onThinking(delta.Delta)
					sawThinking = true
				}
				continue
			}
		}
		ev := decodeResponsesComplexEvent(data)
		if ev == nil {
			continue
		}
		switch typ {
		case "response.created", "response.in_progress":
			activeID = responseIDFromEvent(ev)
		case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
			if onThinking != nil {
				delta := stringFromAny(ev["delta"])
				if delta != "" {
					onThinking(delta)
					sawThinking = true
				}
			}
		case "response.reasoning_summary_part.added":
			if onThinking != nil {
				onThinking("\n\n")
				sawThinking = true
			}

		case "response.function_call_arguments.delta":
			emitter.FlushBoundary()
			// Incremental function call argument building
			idx := intFromAny(ev["output_index"])
			delta := stringFromAny(ev["delta"])
			if fc := fnCalls[idx]; fc != nil && delta != "" {
				fc.args.WriteString(delta)
			}

		case "response.output_item.added":
			// A new output item is being streamed
			if item, ok := ev["item"].(map[string]any); ok {
				itemType := stringFromAny(item["type"])
				idx := intFromAny(ev["output_index"])
				if itemType != "reasoning" && itemType != "message" {
					toolStarted = true
				}
				if itemType == "function_call" {
					emitter.FlushBoundary()
					fnCalls[idx] = &fnCallState{
						callID:    stringFromAny(item["call_id"]),
						namespace: stringFromAny(item["namespace"]),
						name:      stringFromAny(item["name"]),
					}
				} else if isProviderNativeOutputItem(itemType) {
					emitter.FlushBoundary()
					// Provider-native tool items can carry query/url details on
					// the .added event and only status on .done; surface use details
					// as soon as we see them.
					if evt, ok := providerNativeToolEventFromOutputItem(item); ok {
						if !evt.hasDisplayDetail {
							// Wait for .done when .added is detail-less so we don't
							// lock in an empty secondary label.
							continue
						}
						key := providerNativeOutputItemKey(item, idx)
						if onToolUse != nil {
							if _, seen := providerNativeToolUseEmitted[key]; !seen {
								onToolUse(evt.name, evt.input)
								providerNativeToolUseEmitted[key] = evt.hasDisplayDetail
							}
						}
					}
				}
			}

		case "response.output_item.done":
			if item, ok := ev["item"].(map[string]any); ok {
				itemType := stringFromAny(item["type"])
				switch itemType {
				case "function_call":
					emitter.FlushBoundary()
					callID := stringFromAny(item["call_id"])
					namespace := stringFromAny(item["namespace"])
					name := stringFromAny(item["name"])
					fc := fnCalls[intFromAny(ev["output_index"])]
					if fc == nil && callID != "" {
						for _, candidate := range fnCalls {
							if candidate != nil && candidate.callID == callID {
								fc = candidate
								break
							}
						}
					}
					streamedArgs := ""
					if fc != nil {
						streamedArgs = fc.args.String()
						if callID == "" {
							callID = fc.callID
						}
						if name == "" {
							name = fc.name
						}
						if namespace == "" {
							namespace = fc.namespace
						}
					}
					name = openAIToolCallName(namespace, name)
					args := completedOpenAIFunctionCallArguments(item["arguments"], streamedArgs)
					if name != "" {
						result.toolCalls = append(result.toolCalls, toolCallInfo{
							CallID:    callID,
							Name:      name,
							Arguments: args,
						})
						// Add to output items for round-tripping. OpenAI expects
						// function_call input items to carry arguments as a JSON string;
						// an empty object is valid, but an omitted field can make the
						// next turn replay invalid.
						item["arguments"] = args
						result.outputItems = append(result.outputItems, item)
					}
				case "message":
					// Text message items are handled via deltas
					result.outputItems = append(result.outputItems, item)
				case "reasoning":
					result.outputItems = append(result.outputItems, item)
					if onThinking != nil {
						if text := openAIReasoningTextFromItem(item); text != "" {
							onThinking(text)
							sawThinking = true
						}
					}
				case "compaction":
					result.outputItems = append(result.outputItems, item)
				default:
					// Provider-native output items (web_search_call, etc.) are
					// round-tripped but not locally executed.
					if isProviderNativeOutputItem(itemType) {
						result.outputItems = append(result.outputItems, item)
						if evt, ok := providerNativeToolEventFromOutputItem(item); ok {
							key := providerNativeOutputItemKey(item, intFromAny(ev["output_index"]))
							if onToolUse != nil {
								emittedWithDetail, seen := providerNativeToolUseEmitted[key]
								if !seen || (!emittedWithDetail && evt.hasDisplayDetail) {
									onToolUse(evt.name, evt.input)
									providerNativeToolUseEmitted[key] = evt.hasDisplayDetail
								}
							}
							if onToolResult != nil && evt.hasResult {
								onToolResult(evt.name, evt.output, evt.isError)
							}
						}
					}
				}
				// Only interrupt between complete non-final items, before any tool starts.
				if itemType != "reasoning" && itemType != "message" {
					toolStarted = true
				}
				phase := stringFromAny(item["phase"])
				eligible := itemType == "reasoning" || (itemType == "message" && item["role"] == "assistant" && (phase == "commentary" || phase == "partial_answer"))
				if eligible && !toolStarted && scanner.interrupt != nil && activeID != "" && pending != nil && pending(ctx) {
					emitter.Flush()
					result.text = textBuilder.String()[textStart:]
					result.stopReason = "mailbox"
					// Only usage survives the interruption. If the server rejects it or
					// disconnects, continue with mail without replaying this request.
					if scanner.interrupt(activeID) {
						if scanner.Scan() {
							terminal := decodeResponsesComplexEvent(scanner.event.data)
							response, _ := terminal["response"].(map[string]any)
							result.recordUsage(response)
						}
						if ctx.Err() != nil {
							return result, ctx.Err()
						}
					}
					return result, nil
				}
			}

		case "response.failed", "response.incomplete", "response.error", "error":
			return nil, responsesStreamTerminalError(typ, ev)

		case "response.completed":
			if m, ok := ev["response"].(map[string]any); ok {
				completed = m
			}
		}
	}
	emitter.Flush()
	result.text = textBuilder.String()[textStart:]
	if err := scanner.Err(); err != nil {
		return result, err
	}
	if completed == nil {
		return result, io.ErrUnexpectedEOF
	}

	if completed != nil {
		if result.text == "" {
			extracted := extractOutputText(completed)
			result.text = extracted
			// Some Responses turns only include text in response.completed.output
			// without prior output_text deltas. Emit the recovered text so
			// streaming UIs receive the final assistant content.
			if extracted != "" && onText != nil {
				onText(extracted)
			}
		}
		if !sawThinking && onThinking != nil {
			// Some responses omit reasoning deltas and only include reasoning in
			// response.completed.output. Surface that as thinking fallback.
			if fallback := extractReasoningText(completed); fallback != "" {
				onThinking(fallback)
				sawThinking = true
			}
		}
		result.responseID = stringFromAny(completed["id"])
		result.model = stringFromAny(completed["model"])
		result.recordUsage(completed)
		result.stopReason = responseStopReasonMap(completed)
	}
	if result.stopReason == "" {
		result.stopReason = "completed"
	}

	return result, nil
}

func (r *agenticTurnResult) recordUsage(response map[string]any) {
	r.inputTokens, r.outputTokens = extractUsage(response)
	r.cachedInputTokens = extractCachedInputTokens(response)
	r.reasoningTokens = extractReasoningTokens(response)
}

type providerNativeToolEvent struct {
	name             string
	input            json.RawMessage
	output           string
	hasResult        bool
	isError          bool
	hasDisplayDetail bool
}

func providerNativeToolEventFromOutputItem(item map[string]any) (providerNativeToolEvent, bool) {
	itemType := strings.ToLower(strings.TrimSpace(stringFromAny(item["type"])))
	switch itemType {
	case "web_search_call", "tool_search_call":
		input := map[string]any{}
		query := strings.TrimSpace(openAIExtractWebSearchQuery(item))
		if query != "" {
			input["query"] = query
		}
		url := strings.TrimSpace(openAIExtractWebSearchURL(item))
		if url != "" {
			input["url"] = url
		}
		pattern := strings.TrimSpace(stringFromAny(item["pattern"]))

		var sourceCount int
		if action, ok := item["action"].(map[string]any); ok {
			actionType := strings.TrimSpace(stringFromAny(action["type"]))
			if actionType != "" {
				input["action"] = actionType
			}
			if url := strings.TrimSpace(stringFromAny(action["url"])); url != "" {
				input["url"] = url
			}
			if p := strings.TrimSpace(stringFromAny(action["pattern"])); p != "" {
				pattern = p
				input["pattern"] = p
			}
			if sources, ok := action["sources"].([]any); ok {
				sourceCount = len(sources)
			}
		}
		if pattern != "" {
			input["pattern"] = pattern
		}

		inputJSON := json.RawMessage(`{}`)
		if len(input) > 0 {
			if b, err := json.Marshal(input); err == nil {
				inputJSON = b
			}
		}

		status := strings.ToLower(strings.TrimSpace(stringFromAny(item["status"])))
		if status == "" {
			status = "completed"
		}
		isError := strings.Contains(status, "error") || strings.Contains(status, "fail")
		output := "status: " + status
		if sourceCount > 0 {
			output += fmt.Sprintf(", sources: %d", sourceCount)
		}

		return providerNativeToolEvent{
			name:             "web_search",
			input:            inputJSON,
			output:           output,
			hasResult:        true,
			isError:          isError,
			hasDisplayDetail: query != "" || url != "" || pattern != "",
		}, true
	default:
		return providerNativeToolEvent{}, false
	}
}

func providerNativeOutputItemKey(item map[string]any, outputIndex int) string {
	if id := strings.TrimSpace(stringFromAny(item["id"])); id != "" {
		return id
	}
	typ := strings.ToLower(strings.TrimSpace(stringFromAny(item["type"])))
	if outputIndex >= 0 {
		return fmt.Sprintf("%s:%d", typ, outputIndex)
	}
	return typ
}

// openAIModelSupportsWebSearch returns true if the model supports the native
// web_search tool according to the model catalog.
func openAIModelSupportsWebSearch(model string) bool {
	spec, ok := models.LookupModel(models.ProviderOpenAI, model)
	return ok && spec.SupportsWebSearch
}

// isProviderNativeOutputItem returns true if the output item type is a
// provider-executed tool result that should be round-tripped in the
// conversation but not locally executed.
func isProviderNativeOutputItem(itemType string) bool {
	switch strings.ToLower(strings.TrimSpace(itemType)) {
	case "web_search_call", "tool_search_call":
		return true
	default:
		return false
	}
}
