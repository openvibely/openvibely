package models

import (
	"maps"
	"slices"
	"strings"
)

// PromptProfile identifies the provider system-prompt snapshot used by a model.
// Prompt contents stay in internal/llm/prompt; the catalog only selects them.
type PromptProfile string

const (
	PromptProfileCodexGPT63Astra PromptProfile = "codex/gpt-6.3-astra.md"
	PromptProfileCodexGPT62Astra PromptProfile = "codex/gpt-6.2-astra.md"
	PromptProfileCodexGPT62Sol   PromptProfile = "codex/gpt-6.2-sol.md"
	PromptProfileCodexGPT61Sol   PromptProfile = "codex/gpt-6.1-sol.md"
	PromptProfileCodexGPT61Terra PromptProfile = "codex/gpt-6.1-terra.md"
	PromptProfileCodexReserve    PromptProfile = "codex/gpt-reserve.md"
	PromptProfileCodexGPT6Astra  PromptProfile = "codex/gpt-6-astra.md"
	PromptProfileCodexGPT6Sol    PromptProfile = "codex/gpt-6-sol.md"
	PromptProfileCodexGPT6Luna   PromptProfile = "codex/gpt-6-luna.md"
	PromptProfileCodexGPT55      PromptProfile = "codex/gpt-5.5.md"
	PromptProfileClaudeOpus56    PromptProfile = "anthropic/claude-opus-5-6.md"
	PromptProfileClaudeCode      PromptProfile = "anthropic_system_prompt.md"
)

// ChatCompletionsReasoningMode describes legacy Chat Completions reasoning
// behavior. Most catalog models use the Responses API and leave this unset.
type ChatCompletionsReasoningMode string

const (
	ChatCompletionsReasoningNone         ChatCompletionsReasoningMode = ""
	ChatCompletionsReasoningWhenToolFree ChatCompletionsReasoningMode = "when_tool_free"
	ChatCompletionsReasoningRequired     ChatCompletionsReasoningMode = "required"
)

// ImageResizeProfile selects the limits applied to newly submitted images.
type ImageResizeProfile string

const (
	ImageResize6000 ImageResizeProfile = "6000px"
	ImageResize1568 ImageResizeProfile = "1568px"
	ImageResize2000 ImageResizeProfile = "2000px"
)

// ModelSpec is the single source of truth for bundled provider models. A routine model release should require only one entry here.
type ModelSpec struct {
	// PresetSlug scopes compatible-provider facts to the actual service.
	PresetSlug string
	// OAuthListed controls bootstrap visibility, not historical model support.
	OAuthListed           bool
	OAuthReasoningEfforts []string
	// CatalogContextWindow records provider capacity; ContextWindow is app policy.
	CatalogContextWindow      int
	MaxContextWindow          int
	InputModalities           []string
	ServiceTiers              []string
	SupportsThinking          *bool
	SupportsAdaptiveThinking  *bool
	CanDisableThinking        *bool
	SupportsStructuredOutputs *bool
	SupportsParallelTools     *bool
	Lifecycle                 string
	MinimumClientVersion      string
	EffortModels              map[string]string
	ManagedCapabilities       *ModelCapabilities

	Provider           LLMProvider
	ID                 string
	Label              string
	Default            bool
	VisionDefault      bool
	ImageResizeProfile ImageResizeProfile

	ReasoningEfforts       []string
	DefaultReasoningEffort string
	ContextWindow          int
	PromptProfile          PromptProfile

	SupportsFastMode           bool
	SupportsTemperature        bool
	SupportsWebSearch          bool
	SupportsResponsesWebSearch bool
	SupportsOAuth              bool
	OAuthOnly                  bool
	SupportsNativeCompaction   bool
	NativeCompactionStrategy   string
	RequiresAdaptiveThinking   bool
	UsesAdaptiveThinking       bool
	DefaultOutputTokens        int
	MaxOutputTokens            int

	Transport                    string
	ResponsesLiteWebsocket       bool
	RemoteCompactionV2           bool
	GPT6Workflow                 bool
	ChatCompletionsReasoningMode ChatCompletionsReasoningMode
}

const (
	standardOpenAIContext    = 272000
	standardAnthropicContext = 200000
	standardGeminiContext    = 1048576
	standardGeminiOutput     = 65536
	anthropicCompaction      = "compact_20260112"
)

var modelCatalog = []ModelSpec{
	// OpenAI models.
	// Ultra effort requires automatic
	// delegation; expose the reasoning levels supported by our current workflow.
	// GPT-6.3 uses its own cached Codex prompt and the Astra transport. Keep the
	// Codex context budget and only expose modes implemented by this client.
	// https://learn.chatgpt.com/docs/models
	// https://developers.openai.com/api/docs/models/gpt-6.3-astra
	{Provider: ProviderOpenAI, ID: "gpt-6.3-astra", ImageResizeProfile: ImageResize6000, Label: "GPT-6.3 Astra", ReasoningEfforts: efforts("low", "medium", "high", "xhigh", "max"), DefaultReasoningEffort: "medium", ContextWindow: 272000, PromptProfile: PromptProfileCodexGPT63Astra, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, Transport: "responses_websocket_http_fallback", SupportsFastMode: true, ResponsesLiteWebsocket: true, GPT6Workflow: true, ChatCompletionsReasoningMode: ChatCompletionsReasoningRequired, OAuthListed: true, MaxContextWindow: 872000, InputModalities: []string{"text", "image"}, ServiceTiers: []string{"priority"}, MinimumClientVersion: "0.177.1", OAuthReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsParallelTools: catalogBool(true)},
	{Provider: ProviderOpenAI, ID: "gpt-6.2-astra", ImageResizeProfile: ImageResize6000, Label: "GPT-6.2-Astra", Default: true, ReasoningEfforts: efforts("low", "medium", "high", "xhigh", "max"), DefaultReasoningEffort: "low", ContextWindow: 272000, PromptProfile: PromptProfileCodexGPT62Astra, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, Transport: "responses_websocket_http_fallback", SupportsFastMode: true, ResponsesLiteWebsocket: true, GPT6Workflow: true, ChatCompletionsReasoningMode: ChatCompletionsReasoningRequired, OAuthListed: true, MaxContextWindow: 872000, InputModalities: []string{"text", "image"}, ServiceTiers: []string{"priority"}, MinimumClientVersion: "0.166.0", OAuthReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsParallelTools: catalogBool(true)},
	{Provider: ProviderOpenAI, ID: "gpt-6.2-sol", ImageResizeProfile: ImageResize6000, Label: "GPT-6.2-Sol", ReasoningEfforts: efforts("low", "medium", "high", "xhigh", "max"), DefaultReasoningEffort: "low", ContextWindow: 500000, PromptProfile: PromptProfileCodexGPT62Sol, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, Transport: "responses_websocket_http_fallback", SupportsFastMode: true, ResponsesLiteWebsocket: true, GPT6Workflow: true, ChatCompletionsReasoningMode: ChatCompletionsReasoningRequired, OAuthListed: true, MaxContextWindow: 872000, InputModalities: []string{"text", "image"}, ServiceTiers: []string{"priority"}, MinimumClientVersion: "0.166.0", OAuthReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsParallelTools: catalogBool(true)},
	{Provider: ProviderOpenAI, ID: "gpt-6-astra", ImageResizeProfile: ImageResize6000, Label: "GPT-6-Astra", ReasoningEfforts: efforts("low", "medium", "high", "xhigh", "max"), DefaultReasoningEffort: "medium", ContextWindow: 272000, PromptProfile: PromptProfileCodexGPT6Astra, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, Transport: "responses_websocket_http_fallback", SupportsFastMode: true, ResponsesLiteWebsocket: true, GPT6Workflow: true, OAuthListed: true, MaxContextWindow: 872000, InputModalities: []string{"text", "image"}, ServiceTiers: []string{"priority"}, MinimumClientVersion: "0.153.0", OAuthReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsParallelTools: catalogBool(true)},
	// Sol 6.1 defaults to low effort and 500K context.
	{Provider: ProviderOpenAI, ID: "gpt-6.1-sol", ImageResizeProfile: ImageResize6000, Label: "GPT-6.1-Sol", ReasoningEfforts: efforts("low", "medium", "high", "xhigh", "max"), DefaultReasoningEffort: "low", ContextWindow: 500000, PromptProfile: PromptProfileCodexGPT61Sol, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, Transport: "responses_websocket_http_fallback", SupportsFastMode: true, ResponsesLiteWebsocket: true, GPT6Workflow: true, ChatCompletionsReasoningMode: ChatCompletionsReasoningRequired, OAuthListed: true, MaxContextWindow: 872000, InputModalities: []string{"text", "image"}, ServiceTiers: []string{"priority"}, MinimumClientVersion: "0.153.0", OAuthReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsParallelTools: catalogBool(true)},
	// Terra 6.1 uses low effort,
	// a 500K default context, and its own prompt. Keep API-supported none effort.
	{Provider: ProviderOpenAI, ID: "gpt-6.1-terra", ImageResizeProfile: ImageResize6000, Label: "GPT-6.1 Terra", ReasoningEfforts: efforts("none", "low", "medium", "high", "xhigh", "max"), DefaultReasoningEffort: "low", ContextWindow: 500000, PromptProfile: PromptProfileCodexGPT61Terra, SupportsTemperature: true, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, Transport: "responses_websocket_http_fallback", SupportsFastMode: true, ResponsesLiteWebsocket: true, GPT6Workflow: true, OAuthListed: true, MaxContextWindow: 872000, InputModalities: []string{"text", "image"}, ServiceTiers: []string{"priority"}, MinimumClientVersion: "0.153.0", OAuthReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsParallelTools: catalogBool(true)},
	{Provider: ProviderOpenAI, ID: "gpt-6-sol", ImageResizeProfile: ImageResize6000, Label: "GPT-6-Sol", ReasoningEfforts: efforts("none", "low", "medium", "high", "xhigh", "max"), DefaultReasoningEffort: "medium", ContextWindow: 272000, PromptProfile: PromptProfileCodexGPT6Sol, SupportsTemperature: true, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, Transport: "responses_websocket_http_fallback", SupportsFastMode: true, ResponsesLiteWebsocket: true, GPT6Workflow: true, ChatCompletionsReasoningMode: ChatCompletionsReasoningWhenToolFree, OAuthListed: true, MaxContextWindow: 872000, InputModalities: []string{"text", "image"}, ServiceTiers: []string{"priority"}, MinimumClientVersion: "0.155.0", OAuthReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsParallelTools: catalogBool(true)},
	{Provider: ProviderOpenAI, ID: "gpt-6-luna", ImageResizeProfile: ImageResize6000, Label: "GPT-6-Luna", ReasoningEfforts: efforts("none", "low", "medium", "high", "xhigh", "max"), DefaultReasoningEffort: "medium", ContextWindow: 272000, PromptProfile: PromptProfileCodexGPT6Luna, SupportsTemperature: true, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, Transport: "responses_websocket_http_fallback", SupportsFastMode: true, ResponsesLiteWebsocket: true, GPT6Workflow: true, ChatCompletionsReasoningMode: ChatCompletionsReasoningWhenToolFree, OAuthListed: true, MaxContextWindow: 872000, InputModalities: []string{"text", "image"}, ServiceTiers: []string{"priority"}, MinimumClientVersion: "0.155.0", OAuthReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsParallelTools: catalogBool(true)},
	{Provider: ProviderOpenAI, ID: "gpt-5.6-sol", ImageResizeProfile: ImageResize6000, Label: "gpt-5.6-sol", ReasoningEfforts: efforts("none", "low", "medium", "high", "xhigh", "max"), DefaultReasoningEffort: "low", ContextWindow: standardOpenAIContext, PromptProfile: PromptProfileCodexReserve, SupportsTemperature: true, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, Transport: "responses_websocket_http_fallback", SupportsFastMode: true, ResponsesLiteWebsocket: true},
	{Provider: ProviderOpenAI, ID: "gpt-5.6-terra", ImageResizeProfile: ImageResize6000, Label: "gpt-5.6-terra", ReasoningEfforts: efforts("none", "low", "medium", "high", "xhigh", "max"), DefaultReasoningEffort: "medium", ContextWindow: standardOpenAIContext, PromptProfile: PromptProfileCodexReserve, SupportsTemperature: true, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, Transport: "responses_websocket_http_fallback", SupportsFastMode: true, ResponsesLiteWebsocket: true},
	{Provider: ProviderOpenAI, ID: "gpt-5.6-luna", ImageResizeProfile: ImageResize6000, Label: "GPT-5.6-Luna", ReasoningEfforts: efforts("none", "low", "medium", "high", "xhigh", "max"), DefaultReasoningEffort: "medium", ContextWindow: 272000, PromptProfile: PromptProfileCodexReserve, SupportsTemperature: true, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, Transport: "responses_websocket_http_fallback", SupportsFastMode: true, ResponsesLiteWebsocket: true, OAuthListed: true, MaxContextWindow: 872000, InputModalities: []string{"text", "image"}, ServiceTiers: []string{"priority"}, MinimumClientVersion: "0.144.0", OAuthReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsParallelTools: catalogBool(true)},
	{Provider: ProviderOpenAI, ID: "gpt-5.5", ImageResizeProfile: ImageResize6000, Label: "gpt-5.5", ReasoningEfforts: efforts("low", "medium", "high", "xhigh"), DefaultReasoningEffort: "medium", ContextWindow: standardOpenAIContext, PromptProfile: PromptProfileCodexGPT55, SupportsTemperature: true, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsNativeCompaction: true, Transport: "responses_http", RemoteCompactionV2: true},
	{Provider: ProviderOpenAI, ID: "gpt-5.5-pro", ImageResizeProfile: ImageResize6000, Label: "gpt-5.5-pro", ReasoningEfforts: efforts("low", "medium", "high", "xhigh"), DefaultReasoningEffort: "medium", ContextWindow: standardOpenAIContext, PromptProfile: PromptProfileCodexReserve, SupportsTemperature: true, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsNativeCompaction: true, Transport: "responses_http", RemoteCompactionV2: true},
	{Provider: ProviderOpenAI, ID: "gpt-5.4", ImageResizeProfile: ImageResize6000, Label: "gpt-5.4", ReasoningEfforts: efforts("low", "medium", "high", "xhigh"), DefaultReasoningEffort: "medium", ContextWindow: standardOpenAIContext, PromptProfile: PromptProfileCodexReserve, SupportsTemperature: true, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsNativeCompaction: true, Transport: "responses_http"},
	{Provider: ProviderOpenAI, ID: "gpt-5.4-mini", ImageResizeProfile: ImageResize6000, Label: "gpt-5.4-mini", ReasoningEfforts: efforts("low", "medium", "high", "xhigh"), DefaultReasoningEffort: "medium", ContextWindow: standardOpenAIContext, PromptProfile: PromptProfileCodexReserve, SupportsTemperature: true, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsNativeCompaction: true, Transport: "responses_http"},
	{Provider: ProviderOpenAI, ID: "gpt-5.3-codex", ImageResizeProfile: ImageResize6000, Label: "gpt-5.3-codex", ReasoningEfforts: efforts("low", "medium", "high", "xhigh"), DefaultReasoningEffort: "high", ContextWindow: standardOpenAIContext, PromptProfile: PromptProfileCodexReserve, SupportsTemperature: true, SupportsWebSearch: true, SupportsResponsesWebSearch: true, SupportsNativeCompaction: true, Transport: "responses_http"},

	// Anthropic models. ContextWindow is always the
	// standard window; opt-in 1M context remains a separate request setting.
	{Provider: ProviderAnthropic, ID: "claude-opus-5-6", ImageResizeProfile: ImageResize2000, Label: "Claude Opus 5.6", DefaultReasoningEffort: "medium", ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeOpus56, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, RequiresAdaptiveThinking: true, UsesAdaptiveThinking: true, DefaultOutputTokens: 128000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(false), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-haiku-5-5", ImageResizeProfile: ImageResize2000, Label: "Claude Haiku 5.5", ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultReasoningEffort: "medium", ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsOAuth: true, RequiresAdaptiveThinking: true, UsesAdaptiveThinking: true, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, SupportsWebSearch: true, SupportsNativeCompaction: true, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", NativeCompactionStrategy: anthropicCompaction, SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(true), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-opus-5-5", ImageResizeProfile: ImageResize2000, Label: "Claude Opus 5.5", ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsFastMode: true, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, RequiresAdaptiveThinking: true, UsesAdaptiveThinking: true, DefaultOutputTokens: 128000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(false), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-sonnet-5-5", ImageResizeProfile: ImageResize2000, Label: "Claude Sonnet 5.5", Default: true, VisionDefault: true, ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, RequiresAdaptiveThinking: true, UsesAdaptiveThinking: true, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(false), SupportsStructuredOutputs: catalogBool(true)},
	// Fable and Mythos 5.2 use medium effort, fast mode, and 128k default output.
	{Provider: ProviderAnthropic, ID: "claude-fable-5-2", ImageResizeProfile: ImageResize2000, Label: "Claude Fable 5.2", ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultReasoningEffort: "medium", ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsFastMode: true, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, RequiresAdaptiveThinking: true, UsesAdaptiveThinking: true, DefaultOutputTokens: 128000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(false), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-mythos-5-2", ImageResizeProfile: ImageResize2000, Label: "Claude Mythos 5.2", ReasoningEfforts: efforts("low", "medium", "high", "xhigh", "max"), DefaultReasoningEffort: "medium", ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsFastMode: true, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, RequiresAdaptiveThinking: true, UsesAdaptiveThinking: true, DefaultOutputTokens: 128000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http"},
	{Provider: ProviderAnthropic, ID: "claude-fable-5-1", ImageResizeProfile: ImageResize2000, Label: "Claude Fable 5.1", ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, RequiresAdaptiveThinking: true, UsesAdaptiveThinking: true, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(false), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-mythos-5-1", ImageResizeProfile: ImageResize2000, Label: "Claude Mythos 5.1", ReasoningEfforts: efforts("low", "medium", "high", "xhigh", "max"), ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, RequiresAdaptiveThinking: true, UsesAdaptiveThinking: true, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http"},
	{Provider: ProviderAnthropic, ID: "claude-fable-5", ImageResizeProfile: ImageResize2000, Label: "Claude Fable 5", ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, RequiresAdaptiveThinking: true, UsesAdaptiveThinking: true, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(false), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-mythos-5", ImageResizeProfile: ImageResize2000, Label: "Claude Mythos 5", ReasoningEfforts: efforts("low", "medium", "high", "xhigh", "max"), ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, RequiresAdaptiveThinking: true, UsesAdaptiveThinking: true, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http"},
	{Provider: ProviderAnthropic, ID: "claude-opus-5", ImageResizeProfile: ImageResize2000, Label: "Claude Opus 5", ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsFastMode: true, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, RequiresAdaptiveThinking: true, UsesAdaptiveThinking: true, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(true), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-sonnet-5", ImageResizeProfile: ImageResize2000, Label: "Claude Sonnet 5", ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, RequiresAdaptiveThinking: true, UsesAdaptiveThinking: true, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(true), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-opus-4-8", ImageResizeProfile: ImageResize2000, Label: "Claude Opus 4.8", ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsFastMode: true, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, UsesAdaptiveThinking: true, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(true), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-opus-4-7", ImageResizeProfile: ImageResize2000, Label: "Claude Opus 4.7", ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, UsesAdaptiveThinking: true, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(true), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-opus-4-6", ImageResizeProfile: ImageResize1568, Label: "Claude Opus 4.6", ReasoningEfforts: []string{"low", "medium", "high", "max"}, ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsTemperature: true, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, UsesAdaptiveThinking: true, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(true), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-sonnet-4-6", ImageResizeProfile: ImageResize1568, Label: "Claude Sonnet 4.6", ReasoningEfforts: []string{"low", "medium", "high", "max"}, ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsTemperature: true, SupportsWebSearch: true, SupportsOAuth: true, SupportsNativeCompaction: true, NativeCompactionStrategy: anthropicCompaction, DefaultOutputTokens: 32000, MaxOutputTokens: 128000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 1000000, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true), CanDisableThinking: catalogBool(true), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-haiku-4-5-20251001", ImageResizeProfile: ImageResize1568, Label: "Claude Haiku 4.5", ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsTemperature: true, SupportsWebSearch: true, SupportsOAuth: true, DefaultOutputTokens: 32000, MaxOutputTokens: 64000, Transport: "anthropic_messages_http", OAuthListed: true, CatalogContextWindow: 200000, SupportsNativeCompaction: false, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "active", ReasoningEfforts: []string{}, SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(false), CanDisableThinking: catalogBool(true), SupportsStructuredOutputs: catalogBool(true)},
	{Provider: ProviderAnthropic, ID: "claude-opus-4-5-20251101", ImageResizeProfile: ImageResize1568, Label: "Claude Opus 4.5", ContextWindow: standardAnthropicContext, PromptProfile: PromptProfileClaudeCode, SupportsOAuth: true, Transport: "anthropic_messages_http", SupportsTemperature: true, DefaultOutputTokens: 32000, OAuthListed: true, CatalogContextWindow: 200000, MaxOutputTokens: 64000, SupportsWebSearch: true, SupportsNativeCompaction: false, InputModalities: []string{"text", "image", "pdf"}, Lifecycle: "deprecated", ReasoningEfforts: []string{"low", "medium", "high"}, SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(false), CanDisableThinking: catalogBool(true), SupportsStructuredOutputs: catalogBool(true)},
	// Google Gemini models. Gemini 4 ignores sampling parameters; Code Assist sign-in for it is unverified.
	{Provider: ProviderGemini, ID: "claude-sonnet-5-5-low", Label: "Claude Sonnet 5.5 (Low)", SupportsOAuth: true, OAuthOnly: true, ImageResizeProfile: ImageResize2000, ContextWindow: 1000000, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, ID: "claude-sonnet-5-5-medium", Label: "Claude Sonnet 5.5 (Medium)", SupportsOAuth: true, OAuthOnly: true, ImageResizeProfile: ImageResize2000, ContextWindow: 1000000, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, ID: "claude-sonnet-5-5-high", Label: "Claude Sonnet 5.5 (High)", SupportsOAuth: true, OAuthOnly: true, ImageResizeProfile: ImageResize2000, ContextWindow: 1000000, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, ID: "claude-opus-5-5-low", Label: "Claude Opus 5.5 (Low)", SupportsOAuth: true, OAuthOnly: true, ImageResizeProfile: ImageResize2000, ContextWindow: 1000000, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, ID: "claude-opus-5-5-medium", Label: "Claude Opus 5.5 (Medium)", SupportsOAuth: true, OAuthOnly: true, ImageResizeProfile: ImageResize2000, ContextWindow: 1000000, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, ID: "claude-opus-5-5-high", Label: "Claude Opus 5.5 (High)", SupportsOAuth: true, OAuthOnly: true, ImageResizeProfile: ImageResize2000, ContextWindow: 1000000, DefaultOutputTokens: 64000, MaxOutputTokens: 128000, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, ID: "gpt-oss-120b-medium", Label: "GPT-OSS 120B (Medium)", SupportsOAuth: true, OAuthOnly: true, ContextWindow: 131072, DefaultOutputTokens: 32768, MaxOutputTokens: 32768, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, SupportsWebSearch: true, ID: "gemini-4-carbon", ImageResizeProfile: ImageResize2000, Label: "Gemini 4 Carbon", SupportsOAuth: true, ReasoningEfforts: []string{"low", "medium", "high"}, DefaultReasoningEffort: "medium", ContextWindow: 1048576, DefaultOutputTokens: standardGeminiOutput, MaxOutputTokens: 262144, Transport: "gemini_generate_content", OAuthListed: true, InputModalities: []string{"text", "image", "video", "pdf"}, EffortModels: map[string]string{"high": "gemini-4-carbon-high", "low": "gemini-4-carbon-low", "medium": "gemini-4-carbon-medium"}, SupportsThinking: catalogBool(true)},
	{Provider: ProviderGemini, SupportsWebSearch: true, ID: "gemini-4-neon", ImageResizeProfile: ImageResize2000, Label: "Gemini 4 Neon", SupportsOAuth: true, ReasoningEfforts: []string{"low", "medium", "high", "xhigh"}, DefaultReasoningEffort: "high", ContextWindow: 1048576, DefaultOutputTokens: standardGeminiOutput, MaxOutputTokens: 262144, Transport: "gemini_generate_content", OAuthListed: true, InputModalities: []string{"text", "image", "video", "pdf"}, EffortModels: map[string]string{"high": "gemini-4-neon-high", "low": "gemini-4-neon-low", "medium": "gemini-4-neon-medium", "xhigh": "gemini-4-neon-xhigh"}, SupportsThinking: catalogBool(true), Default: true, VisionDefault: true},
	{Provider: ProviderGemini, SupportsWebSearch: true, ID: "gemini-4-hydrogen", ImageResizeProfile: ImageResize2000, Label: "Gemini 4 Hydrogen", SupportsOAuth: true, ReasoningEfforts: []string{"low", "medium", "high", "xhigh"}, DefaultReasoningEffort: "medium", ContextWindow: 1048576, DefaultOutputTokens: standardGeminiOutput, MaxOutputTokens: 262144, Transport: "gemini_generate_content", OAuthListed: true, InputModalities: []string{"text", "image", "video", "pdf"}, EffortModels: map[string]string{"high": "gemini-4-hydrogen-high", "low": "gemini-4-hydrogen-low", "medium": "gemini-4-hydrogen-medium", "xhigh": "gemini-4-hydrogen-xhigh"}, SupportsThinking: catalogBool(true)},
	{Provider: ProviderGemini, SupportsWebSearch: true, ID: "gemini-4-argon", ImageResizeProfile: ImageResize2000, Label: "Gemini 4 Argon", SupportsOAuth: true, ReasoningEfforts: efforts("low", "medium", "high"), DefaultReasoningEffort: "medium", ContextWindow: standardGeminiContext, DefaultOutputTokens: standardGeminiOutput, MaxOutputTokens: standardGeminiOutput, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, SupportsWebSearch: true, ID: "gemini-3.8-flash", ImageResizeProfile: ImageResize2000, Label: "Gemini 3.8 Flash", ContextWindow: standardGeminiContext, SupportsTemperature: true, SupportsOAuth: true, DefaultOutputTokens: standardGeminiOutput, MaxOutputTokens: standardGeminiOutput, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, SupportsWebSearch: true, ID: "gemini-3.6-flash", ImageResizeProfile: ImageResize2000, Label: "Gemini 3.6 Flash", ContextWindow: standardGeminiContext, SupportsTemperature: true, SupportsOAuth: true, DefaultOutputTokens: standardGeminiOutput, MaxOutputTokens: standardGeminiOutput, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, SupportsWebSearch: true, ID: "gemini-3.5-flash", ImageResizeProfile: ImageResize2000, Label: "Gemini 3.5 Flash", ContextWindow: standardGeminiContext, SupportsTemperature: true, SupportsOAuth: true, DefaultOutputTokens: standardGeminiOutput, MaxOutputTokens: standardGeminiOutput, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, SupportsWebSearch: true, ID: "gemini-3-flash", ImageResizeProfile: ImageResize2000, Label: "Gemini 3 Flash", ContextWindow: 1048576, SupportsTemperature: true, SupportsOAuth: true, DefaultOutputTokens: standardGeminiOutput, MaxOutputTokens: 65536, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, SupportsWebSearch: true, ID: "gemini-3.5-flash-lite", ImageResizeProfile: ImageResize2000, Label: "Gemini 3.5 Flash-Lite", ContextWindow: 1048576, SupportsTemperature: true, SupportsOAuth: true, DefaultOutputTokens: standardGeminiOutput, MaxOutputTokens: 65535, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, SupportsWebSearch: true, ID: "gemini-3.1-flash-lite", ImageResizeProfile: ImageResize2000, Label: "Gemini 3.1 Flash-Lite", ContextWindow: 1048576, SupportsTemperature: true, SupportsOAuth: true, DefaultOutputTokens: standardGeminiOutput, MaxOutputTokens: 65535, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, SupportsWebSearch: true, ID: "gemini-3.1-pro-preview", ImageResizeProfile: ImageResize2000, Label: "Gemini 3.1 Pro Preview", ContextWindow: standardGeminiContext, SupportsTemperature: true, SupportsOAuth: true, DefaultOutputTokens: standardGeminiOutput, MaxOutputTokens: standardGeminiOutput, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, SupportsWebSearch: true, ID: "gemini-3-flash-preview", ImageResizeProfile: ImageResize2000, Label: "Gemini 3 Flash Preview", ContextWindow: standardGeminiContext, SupportsTemperature: true, SupportsOAuth: true, DefaultOutputTokens: standardGeminiOutput, MaxOutputTokens: standardGeminiOutput, Transport: "gemini_generate_content"},
	{Provider: ProviderGemini, ID: "claude-opus-5-5", Label: "Claude Opus 5.5", SupportsOAuth: true, OAuthOnly: true, Transport: "gemini_generate_content", ImageResizeProfile: ImageResize2000, OAuthListed: true, ContextWindow: 1000000, MaxOutputTokens: 128000, DefaultReasoningEffort: "medium", InputModalities: []string{"text", "image"}, EffortModels: map[string]string{"high": "claude-opus-5-5-high", "low": "claude-opus-5-5-low", "medium": "claude-opus-5-5-medium"}, ReasoningEfforts: []string{"low", "medium", "high"}, SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true)},
	{Provider: ProviderGemini, ID: "claude-sonnet-5-5", Label: "Claude Sonnet 5.5", SupportsOAuth: true, OAuthOnly: true, Transport: "gemini_generate_content", ImageResizeProfile: ImageResize2000, OAuthListed: true, ContextWindow: 1000000, MaxOutputTokens: 128000, DefaultReasoningEffort: "medium", InputModalities: []string{"text", "image"}, EffortModels: map[string]string{"high": "claude-sonnet-5-5-high", "low": "claude-sonnet-5-5-low", "medium": "claude-sonnet-5-5-medium"}, ReasoningEfforts: []string{"low", "medium", "high"}, SupportsThinking: catalogBool(true), SupportsAdaptiveThinking: catalogBool(true)},
	{Provider: ProviderOpenAICompatible, ID: "beam-contributor", Label: "beam-contributor", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1048576, MaxOutputTokens: 8192, DefaultReasoningEffort: "medium", SupportsTemperature: true, ReasoningEfforts: []string{"minimal", "low", "medium", "high", "xhigh", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(false), ManagedCapabilities: &ModelCapabilities{ModelID: "beam-contributor", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: false, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"minimal", "low", "medium", "high", "xhigh", "max"}, DefaultEffort: "medium", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "claude-haiku-5.5", Label: "claude-haiku-5.5", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1000000, MaxOutputTokens: 8192, DefaultReasoningEffort: "medium", SupportsTemperature: false, ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(true), ManagedCapabilities: &ModelCapabilities{ModelID: "claude-haiku-5.5", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: true, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "medium", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: false, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "claude-opus-5.5", Label: "claude-opus-5.5", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1000000, MaxOutputTokens: 8192, DefaultReasoningEffort: "medium", SupportsTemperature: false, ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(false), ManagedCapabilities: &ModelCapabilities{ModelID: "claude-opus-5.5", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: false, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "medium", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: false, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "deepseek-v4-pro", Label: "deepseek-v4-pro", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1000000, MaxOutputTokens: 8192, DefaultReasoningEffort: "high", SupportsTemperature: true, ReasoningEfforts: []string{"high", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(true), ManagedCapabilities: &ModelCapabilities{ModelID: "deepseek-v4-pro", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: true, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"high", "max"}, DefaultEffort: "high", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "deepseek-v4.1-flash-1017", Label: "deepseek-v4.1-flash-1017", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1048576, MaxOutputTokens: 8192, DefaultReasoningEffort: "high", SupportsTemperature: true, ReasoningEfforts: []string{"low", "high", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(true), ManagedCapabilities: &ModelCapabilities{ModelID: "deepseek-v4.1-flash-1017", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: true, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "high", "max"}, DefaultEffort: "high", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "ergo-1.0", Label: "ergo-1.0", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1048576, MaxOutputTokens: 8192, DefaultReasoningEffort: "medium", SupportsTemperature: true, ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(false), ManagedCapabilities: &ModelCapabilities{ModelID: "ergo-1.0", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: false, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "medium", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "gemini-4-neon", Label: "gemini-4-neon", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1048576, MaxOutputTokens: 8192, DefaultReasoningEffort: "medium", SupportsTemperature: false, ReasoningEfforts: []string{"low", "medium", "high", "xhigh"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(false), ManagedCapabilities: &ModelCapabilities{ModelID: "gemini-4-neon", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: false, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "medium", "high", "xhigh"}, DefaultEffort: "medium", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: false, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "glm-5.3", Label: "glm-5.3", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1000000, MaxOutputTokens: 8192, DefaultReasoningEffort: "high", SupportsTemperature: true, ReasoningEfforts: []string{"low", "high", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(false), ManagedCapabilities: &ModelCapabilities{ModelID: "glm-5.3", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: false, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "high", "max"}, DefaultEffort: "high", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "glm-5.3-flash", Label: "glm-5.3-flash", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1048576, MaxOutputTokens: 8192, DefaultReasoningEffort: "high", SupportsTemperature: true, ReasoningEfforts: []string{"low", "high", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(false), ManagedCapabilities: &ModelCapabilities{ModelID: "glm-5.3-flash", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: false, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "high", "max"}, DefaultEffort: "high", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "gpt-6-luna", Label: "gpt-6-luna", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1050000, MaxOutputTokens: 8192, DefaultReasoningEffort: "medium", SupportsTemperature: true, ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(true), ManagedCapabilities: &ModelCapabilities{ModelID: "gpt-6-luna", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: true, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "medium", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: true}}},
	{Provider: ProviderOpenAICompatible, ID: "gpt-6.2-sol", Label: "gpt-6.2-sol", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1050000, MaxOutputTokens: 8192, DefaultReasoningEffort: "medium", SupportsTemperature: false, ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(false), ManagedCapabilities: &ModelCapabilities{ModelID: "gpt-6.2-sol", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: false, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "medium", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: false, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "kimi-k3.1-pro", Label: "kimi-k3.1-pro", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1048576, MaxOutputTokens: 8192, DefaultReasoningEffort: "high", SupportsTemperature: true, ReasoningEfforts: []string{"low", "high", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(false), ManagedCapabilities: &ModelCapabilities{ModelID: "kimi-k3.1-pro", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: false, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "high", "max"}, DefaultEffort: "high", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "minimax-m3", Label: "minimax-m3", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 200000, MaxOutputTokens: 8192, SupportsTemperature: true, ReasoningEfforts: []string{}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(true), ManagedCapabilities: &ModelCapabilities{ModelID: "minimax-m3", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: true, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{}, DefaultEffort: "", EffortRequiresThinking: false}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "minimax-m3.1-flash", Label: "minimax-m3.1-flash", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1000000, MaxOutputTokens: 8192, DefaultReasoningEffort: "medium", SupportsTemperature: true, ReasoningEfforts: []string{"low", "medium", "high", "xhigh", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(false), ManagedCapabilities: &ModelCapabilities{ModelID: "minimax-m3.1-flash", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: false, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "medium", "high", "xhigh", "max"}, DefaultEffort: "medium", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "muse-spark-1.3-contributor", Label: "muse-spark-1.3-contributor", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1048576, MaxOutputTokens: 8192, DefaultReasoningEffort: "medium", SupportsTemperature: true, ReasoningEfforts: []string{"minimal", "low", "medium", "high", "xhigh"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(false), ManagedCapabilities: &ModelCapabilities{ModelID: "muse-spark-1.3-contributor", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: false, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"minimal", "low", "medium", "high", "xhigh"}, DefaultEffort: "medium", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "muse-wonder-1.0", Label: "muse-wonder-1.0", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1048576, MaxOutputTokens: 8192, DefaultReasoningEffort: "medium", SupportsTemperature: true, ReasoningEfforts: []string{"minimal", "low", "medium", "high", "xhigh", "max"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(false), ManagedCapabilities: &ModelCapabilities{ModelID: "muse-wonder-1.0", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: false, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"minimal", "low", "medium", "high", "xhigh", "max"}, DefaultEffort: "medium", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "qwen3.8-flash", Label: "qwen3.8-flash", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1000000, MaxOutputTokens: 8192, DefaultReasoningEffort: "medium", SupportsTemperature: true, ReasoningEfforts: []string{"low", "medium", "xhigh"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(true), ManagedCapabilities: &ModelCapabilities{ModelID: "qwen3.8-flash", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: true, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "medium", "xhigh"}, DefaultEffort: "medium", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
	{Provider: ProviderOpenAICompatible, ID: "qwen4-max", Label: "qwen4-max", PresetSlug: "openvibely", SupportsOAuth: true, Transport: "chat_completions", OAuthListed: true, ContextWindow: 1000000, MaxOutputTokens: 8192, DefaultReasoningEffort: "high", SupportsTemperature: true, ReasoningEfforts: []string{"low", "high", "xhigh"}, SupportsThinking: catalogBool(true), CanDisableThinking: catalogBool(true), ManagedCapabilities: &ModelCapabilities{ModelID: "qwen4-max", Reasoning: &ReasoningCapabilities{Supported: true, CanDisable: true, DefaultEnabled: catalogBool(true), SupportedEfforts: []string{"low", "high", "xhigh"}, DefaultEffort: "high", EffortRequiresThinking: true}, Temperature: &TemperatureCapabilities{Supported: true, RequiresThinkingDisabled: false}}},
}

func efforts(values ...string) []string { return values }

// LookupModel finds an exact supported catalog model.
func LookupModel(provider LLMProvider, id string) (ModelSpec, bool) {
	normalized := strings.ToLower(strings.TrimSpace(id))
	for i := range modelCatalog {
		spec := modelCatalog[i]
		if spec.Provider == provider && spec.PresetSlug == "" && normalized == spec.ID {
			return cloneModelSpec(spec), true
		}
	}
	return ModelSpec{}, false
}

// DefaultModel returns the provider's catalog-owned fallback model.
func DefaultModel(provider LLMProvider) (ModelSpec, bool) {
	return catalogModelByRole(provider, func(spec ModelSpec) bool { return spec.Default })
}

// VisionDefaultModel returns the provider's catalog-owned vision fallback.
func VisionDefaultModel(provider LLMProvider) (ModelSpec, bool) {
	return catalogModelByRole(provider, func(spec ModelSpec) bool { return spec.VisionDefault })
}

func catalogModelByRole(provider LLMProvider, matches func(ModelSpec) bool) (ModelSpec, bool) {
	for _, spec := range modelCatalog {
		if spec.Provider == provider && matches(spec) {
			return cloneModelSpec(spec), true
		}
	}
	return ModelSpec{}, false
}

// ProviderModels returns supported built-in choices in display order.
func ProviderModels(provider LLMProvider) []ModelSpec {
	result := make([]ModelSpec, 0)
	for _, spec := range modelCatalog {
		if spec.Provider == provider {
			result = append(result, cloneModelSpec(spec))
		}
	}
	return result
}

// BuiltInModelSupported reports whether an OpenAI or Anthropic model is in the
// current catalog. Other providers manage their own model identifiers.
func BuiltInModelSupported(provider LLMProvider, id string) bool {
	switch provider {
	case ProviderOpenAI, ProviderAnthropic, ProviderGemini:
		_, ok := LookupModel(provider, id)
		return ok
	default:
		return true
	}
}

// BuiltInModelSupportedForAuth additionally checks availability for ChatGPT sign-in.
func BuiltInModelSupportedForAuth(provider LLMProvider, id string, auth AuthMethod) bool {
	if !BuiltInModelSupported(provider, id) {
		return false
	}
	if spec, ok := LookupModel(provider, id); ok && spec.OAuthOnly && auth != AuthMethodOAuth {
		return false
	}
	if (provider == ProviderOpenAI || provider == ProviderAnthropic || provider == ProviderGemini) && auth == AuthMethodOAuth {
		spec, _ := LookupModel(provider, id)
		return spec.SupportsOAuth
	}
	return true
}

// NormalizeModelEffort returns value when the selected model supports it.
func NormalizeModelEffort(provider LLMProvider, id, value string) string {
	effort := strings.ToLower(strings.TrimSpace(value))
	spec, ok := LookupModel(provider, id)
	if !ok {
		return ""
	}
	for _, supported := range spec.ReasoningEfforts {
		if effort == supported {
			return effort
		}
	}
	return ""
}

func cloneModelSpec(spec ModelSpec) ModelSpec {
	spec.ReasoningEfforts = slices.Clone(spec.ReasoningEfforts)
	spec.OAuthReasoningEfforts = slices.Clone(spec.OAuthReasoningEfforts)
	spec.InputModalities = slices.Clone(spec.InputModalities)
	spec.ServiceTiers = slices.Clone(spec.ServiceTiers)
	spec.EffortModels = maps.Clone(spec.EffortModels)
	cloneBool := func(p *bool) *bool {
		if p == nil {
			return nil
		}
		return catalogBool(*p)
	}
	spec.SupportsThinking = cloneBool(spec.SupportsThinking)
	spec.SupportsAdaptiveThinking = cloneBool(spec.SupportsAdaptiveThinking)
	spec.CanDisableThinking = cloneBool(spec.CanDisableThinking)
	spec.SupportsStructuredOutputs = cloneBool(spec.SupportsStructuredOutputs)
	spec.SupportsParallelTools = cloneBool(spec.SupportsParallelTools)
	if spec.ManagedCapabilities != nil {
		caps := *spec.ManagedCapabilities
		if caps.Reasoning != nil {
			r := *caps.Reasoning
			r.SupportedEfforts = slices.Clone(r.SupportedEfforts)
			r.DefaultEnabled = cloneBool(r.DefaultEnabled)
			caps.Reasoning = &r
		}
		if caps.Temperature != nil {
			temp := *caps.Temperature
			caps.Temperature = &temp
		}
		spec.ManagedCapabilities = &caps
	}
	return spec
}

// ModelSupportsFastMode is catalog-owned; arbitrary compatible models do not inherit it.
func ModelSupportsFastMode(provider LLMProvider, model string) bool {
	spec, ok := LookupModel(provider, model)
	return ok && spec.SupportsFastMode
}

func ValidServiceTier(agent LLMConfig, tier string) bool {
	return tier == "" || (agent.SupportsFastMode() && (tier == "priority" || tier == "default"))
}

func (a LLMConfig) EffectiveServiceTier() string {
	if ValidServiceTier(a, a.ServiceTier) {
		return a.ServiceTier
	}
	return ""
}

func catalogBool(v bool) *bool { return &v }
