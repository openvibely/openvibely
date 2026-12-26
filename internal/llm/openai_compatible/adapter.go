package openai_compatible

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/openvibely/openvibely/internal/llm/jsonview"
	"github.com/openvibely/openvibely/internal/llm/preparedhistory"
	"net/http"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/httpclient"
	llmattachment "github.com/openvibely/openvibely/internal/llm/attachment"
	"github.com/openvibely/openvibely/internal/llm/contextlimits"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	llmprompt "github.com/openvibely/openvibely/internal/llm/prompt"
	llmstream "github.com/openvibely/openvibely/internal/llm/stream"
	llmusage "github.com/openvibely/openvibely/internal/llm/usage"
	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	conversation "github.com/openvibely/openvibely/internal/transcript"
	openaiclient "github.com/openvibely/openvibely/pkg/openai_client"
)

var errMaxTokens = llmcontracts.NewCategorizedError(
	llmcontracts.ErrorOutputTokenLimitReached,
	"OpenAI-compatible response",
	fmt.Errorf("response truncated: max output tokens limit reached (output budget exhausted before task completed)"),
)

func compatibleResolvedLimits(agent models.LLMConfig) (contextWindow, maxOutput int) {
	resolved := contextlimits.Resolve(agent)
	return resolved.EffectiveInputWindow, resolved.EffectiveOutputCap
}

type Adapter struct {
	configRepo persistence.LLMConfigStore
	execRepo   persistence.ExecutionStore
	streamHub  llmstream.ExecutionStreamPublisher
}

func New(execRepo persistence.ExecutionStore, streamHub llmstream.ExecutionStreamPublisher) *Adapter {
	return NewWithConfigRepo(nil, execRepo, streamHub)
}

func NewWithConfigRepo(configRepo persistence.LLMConfigStore, execRepo persistence.ExecutionStore, streamHub llmstream.ExecutionStreamPublisher) *Adapter {
	return &Adapter{configRepo: configRepo, execRepo: execRepo, streamHub: streamHub}
}

func (a *Adapter) Call(ctx context.Context, req llmcontracts.AgentRequest, workDir string) (llmcontracts.AgentResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if req.Agent.GetTransport() != "chat_completions" {
		return llmcontracts.AgentResult{}, fmt.Errorf("openai-compatible model %q uses unsupported transport %q", req.Agent.Name, req.Agent.GetTransport())
	}
	if strings.TrimSpace(req.Agent.BaseURL) == "" {
		return llmcontracts.AgentResult{}, fmt.Errorf("OpenAI-compatible base URL not configured for model %q", req.Agent.Name)
	}

	if a.execRepo != nil && req.ExecID != "" {
		recorder, err := conversation.OpenExchangeRecorder(ctx, a.execRepo, models.ConversationOwner{ExecutionID: req.ExecID}, llmcontracts.HistoryContinuationFromContext(ctx))
		if err != nil {
			return llmcontracts.AgentResult{}, err
		}
		ctx = context.WithValue(ctx, conversationRecorderKey{}, recorder)
	}

	req.Ctx = ctx
	switch req.Operation {
	case llmcontracts.OperationDirect:
		output, usage, err := a.callDirect(ctx, req, workDir)
		return canonicalResult(output, output, usage, err)
	case llmcontracts.OperationStreaming, llmcontracts.OperationTask:
		if requestUsesChatStreaming(req) {
			output, textOnly, usage, err := a.callChatStreaming(ctx, req, workDir)
			return canonicalResult(output, textOnly, usage, err)
		}
		output, textOnly, usage, err := a.callTaskStreaming(ctx, req, workDir)
		return canonicalResult(output, textOnly, usage, err)
	default:
		return llmcontracts.AgentResult{}, fmt.Errorf("unsupported operation: %s", req.Operation)
	}
}

func (a *Adapter) client(ctx context.Context, agent models.LLMConfig) (*openaiclient.Client, func(*http.Request, []byte) error, error) {
	if agent.PresetSlug == "openvibely" && agent.AuthMethod == models.AuthMethodOAuth && agent.BaseURL != managedinference.Origin+"/inference/v1" {
		return nil, nil, fmt.Errorf("invalid OpenVibely model endpoint")
	}
	if agent.AuthMethod == models.AuthMethodOAuth {
		current, err := a.currentOAuthAgent(ctx, agent)
		if err != nil {
			return nil, nil, err
		}
		agent = current
	}
	cfg, err := llmcustomauth.ParseConfig(agent.CustomAuthConfigJSON)
	if err != nil {
		return nil, nil, err
	}
	state, err := llmcustomauth.ParseState(agent.CustomAuthStateJSON)
	if err != nil {
		return nil, nil, err
	}
	var client *openaiclient.Client
	switch agent.AuthMethod {
	case models.AuthMethodAPIKey:
		if agent.PresetSlug == "openvibely" {
			origin, token := managedinference.WorkspaceCredential()
			if token == "" || agent.BaseURL != origin+"/inference/v1" {
				return nil, nil, fmt.Errorf("managed workspace credentials unavailable")
			}
			agent.APIKey = token
		}
		client = openaiclient.NewWithCompatibleAPIKey(strings.TrimSpace(agent.APIKey), agent.BaseURL, agent.GetAuthHeaderName(), agent.GetAuthHeaderValuePrefix())
	case models.AuthMethodOAuth:
		if agent.IsManagedGuest() {
			agent, err = managedinference.EnsureGuest(ctx, a.configRepo, agent, llmcustomauth.NewHTTPClient(10*time.Second, false))
			if err != nil {
				return nil, nil, err
			}
			client = openaiclient.NewWithCompatibleOAuthToken(agent.OAuthAccessToken, "", agent.OAuthExpiresAt, agent.BaseURL)
			a.setGuestRecovery(client, agent, llmcustomauth.NewHTTPClient(10*time.Second, false))
			break
		}
		agent, err = a.ensureFreshOAuth(ctx, agent, false, "")
		if err != nil {
			return nil, nil, err
		}
		client = openaiclient.NewWithCompatibleOAuthToken(agent.OAuthAccessToken, agent.OAuthRefreshToken, agent.OAuthExpiresAt, agent.BaseURL)
		client.SetAuthHeader(cfg.AccessTokenHeader, "Bearer ")
		client.SetOAuthUnauthorizedHandler(func(refreshCtx context.Context, tokenUsed string) (openaiclient.OAuthTokens, bool, error) {
			refreshed, refreshErr := a.ensureFreshOAuth(refreshCtx, agent, true, tokenUsed)
			if refreshErr != nil {
				return openaiclient.OAuthTokens{}, false, refreshErr
			}
			return openaiclient.OAuthTokens{
				AccessToken: refreshed.OAuthAccessToken, RefreshToken: refreshed.OAuthRefreshToken, ExpiresAt: refreshed.OAuthExpiresAt,
			}, true, nil
		})
	default:
		return nil, nil, fmt.Errorf("OpenAI-compatible model %q uses unsupported auth_method=%q", agent.Name, agent.AuthMethod)
	}
	if agent.Provider == models.ProviderOllama {
		// Saved Ollama endpoints have always supported local HTTP servers.
		// Keep that connection policy without relaxing custom-provider policy.
		client.SetHTTPClient(httpclient.NewModel(nil))
	} else {
		requestPrivate := cfg.AllowPrivateEndpoints || presetUsesPrivateEndpoints(agent.PresetSlug)
		if _, err := llmcustomauth.ValidateEndpoint(agent.BaseURL, requestPrivate); err != nil {
			return nil, nil, fmt.Errorf("invalid custom provider base URL: %w", err)
		}
		httpClient := llmcustomauth.NewModelHTTPClient(requestPrivate)
		if agent.IsManagedGuest() {
			httpClient = managedinference.GuestHTTPClient(httpClient, a.configRepo, agent)
		}
		client.SetHTTPClient(httpClient)
	}
	finalize := func(req *http.Request, body []byte) error {
		if agent.AuthMethod == models.AuthMethodOAuth {
			if err := a.verifyOAuthRevision(req.Context(), agent); err != nil {
				return err
			}
		}
		if !cfg.Enabled {
			return nil
		}
		auth := client.CurrentAuth()
		token := auth.Token
		if token == "" {
			token = auth.APIKey
		}
		return llmcustomauth.PrepareRequest(req, body, cfg, state, token)
	}
	return client, finalize, nil
}

// Guests use the same bounded request retry as OAuth accounts, but only issue
// a replacement near expiration. Rejected tokens outside the renewal window
// are not replaced.
func (a *Adapter) setGuestRecovery(client *openaiclient.Client, agent models.LLMConfig, issuer *http.Client) {
	client.SetOAuthUnauthorizedHandler(func(ctx context.Context, tokenUsed string) (openaiclient.OAuthTokens, bool, error) {
		fresh, err := managedinference.EnsureGuest(ctx, a.configRepo, agent, issuer)
		if err != nil {
			return openaiclient.OAuthTokens{}, false, err
		}
		if fresh.OAuthAccessToken == tokenUsed {
			return openaiclient.OAuthTokens{}, false, nil
		}
		return openaiclient.OAuthTokens{AccessToken: fresh.OAuthAccessToken, ExpiresAt: fresh.OAuthExpiresAt}, true, nil
	})
}

func (a *Adapter) currentOAuthAgent(ctx context.Context, snapshot models.LLMConfig) (models.LLMConfig, error) {
	if a.configRepo == nil {
		return snapshot, fmt.Errorf("custom OAuth persistence is not configured")
	}
	current, err := a.configRepo.GetByID(ctx, snapshot.ID)
	if err != nil {
		return snapshot, err
	}
	if current == nil || current.Provider != models.ProviderOpenAICompatible || current.AuthMethod != models.AuthMethodOAuth {
		return snapshot, fmt.Errorf("custom OAuth model %q is no longer available", snapshot.Name)
	}
	if current.OAuthConfigRevision != snapshot.OAuthConfigRevision || current.OAuthConnectionID != snapshot.OAuthConnectionID {
		return snapshot, fmt.Errorf("custom OAuth configuration changed; reload the model before sending requests")
	}
	if current.OAuthNeedsReauth {
		return snapshot, llmcustomauth.ErrReauthenticationRequired
	}
	return *current, nil
}

func (a *Adapter) verifyOAuthRevision(ctx context.Context, expected models.LLMConfig) error {
	current, err := a.currentOAuthAgent(ctx, expected)
	if err != nil {
		return err
	}
	if current.BaseURL != expected.BaseURL || current.CustomAuthConfigJSON != expected.CustomAuthConfigJSON ||
		current.CustomAuthStateJSON != expected.CustomAuthStateJSON {
		return fmt.Errorf("custom OAuth configuration changed; reload the model before sending requests")
	}
	return nil
}

func presetUsesPrivateEndpoints(preset string) bool {
	switch strings.ToLower(strings.TrimSpace(preset)) {
	case "vllm", "lm_studio", "sglang", "litellm", "inferrs", "ds4":
		return true
	default:
		return false
	}
}

func (a *Adapter) ensureFreshOAuth(ctx context.Context, agent models.LLMConfig, force bool, tokenUsed string) (models.LLMConfig, error) {
	if agent.IsManagedGuest() {
		return managedinference.EnsureGuest(ctx, a.configRepo, agent, llmcustomauth.NewHTTPClient(10*time.Second, false))
	}
	if agent.OAuthNeedsReauth {
		return agent, llmcustomauth.ErrReauthenticationRequired
	}
	if a.configRepo == nil {
		return agent, fmt.Errorf("custom OAuth persistence is not configured")
	}
	if !force && agent.OAuthAccessToken != "" &&
		(agent.OAuthExpiresAt == 0 || agent.OAuthExpiresAt > time.Now().Add(5*time.Minute).UnixMilli()) {
		return agent, nil
	}
	expected := agent
	tokens, err := llmcustomauth.CoordinatedRefreshDistributed(
		ctx,
		fmt.Sprintf("%s:%s:%s:%d", agent.Provider, agent.ID, agent.OAuthConnectionID, agent.OAuthConfigRevision),
		a.configRepo,
		agent.ID,
		func() (llmcustomauth.TokenSet, bool, error) {
			current, loadErr := a.configRepo.GetByID(ctx, agent.ID)
			if loadErr != nil {
				return llmcustomauth.TokenSet{}, false, loadErr
			}
			if current == nil {
				return llmcustomauth.TokenSet{}, false, fmt.Errorf("custom OAuth model %q no longer exists", agent.Name)
			}
			if current.OAuthConnectionID != expected.OAuthConnectionID || current.OAuthConfigRevision != expected.OAuthConfigRevision || current.AuthMethod != expected.AuthMethod || current.Provider != expected.Provider {
				return llmcustomauth.TokenSet{}, false, fmt.Errorf("custom OAuth configuration changed during token refresh")
			}
			if current.OAuthNeedsReauth {
				return llmcustomauth.TokenSet{}, false, llmcustomauth.ErrReauthenticationRequired
			}
			if tokenUsed != "" && current.OAuthAccessToken != "" && current.OAuthAccessToken != tokenUsed {
				return customTokenSet(*current), true, nil
			}
			if !force && current.OAuthAccessToken != "" &&
				(current.OAuthExpiresAt == 0 || current.OAuthExpiresAt > time.Now().Add(5*time.Minute).UnixMilli()) {
				return customTokenSet(*current), true, nil
			}
			return llmcustomauth.TokenSet{}, false, nil
		},
		func() (llmcustomauth.TokenSet, error) {
			current, loadErr := a.configRepo.GetByID(ctx, agent.ID)
			if loadErr != nil {
				return llmcustomauth.TokenSet{}, loadErr
			}
			if current == nil {
				return llmcustomauth.TokenSet{}, fmt.Errorf("custom OAuth model %q no longer exists", agent.Name)
			}
			if current.OAuthConnectionID != expected.OAuthConnectionID || current.OAuthConfigRevision != expected.OAuthConfigRevision || current.AuthMethod != expected.AuthMethod || current.Provider != expected.Provider {
				return llmcustomauth.TokenSet{}, fmt.Errorf("custom OAuth configuration changed during token refresh")
			}
			agent = *current
			if agent.OAuthNeedsReauth {
				return llmcustomauth.TokenSet{}, llmcustomauth.ErrReauthenticationRequired
			}
			if tokenUsed != "" && agent.OAuthAccessToken != "" && agent.OAuthAccessToken != tokenUsed {
				return customTokenSet(agent), nil
			}
			if !force && agent.OAuthAccessToken != "" &&
				(agent.OAuthExpiresAt == 0 || agent.OAuthExpiresAt > time.Now().Add(5*time.Minute).UnixMilli()) {
				return customTokenSet(agent), nil
			}
			if agent.OAuthRefreshToken == "" {
				applog.Infof("[provider-oauth] refresh unavailable config=%s connection=%s revision=%d reason=missing_refresh_token", agent.ID, agent.OAuthConnectionID, agent.OAuthConfigRevision)
				if agent.OAuthAccessToken == "" {
					return llmcustomauth.TokenSet{}, fmt.Errorf("custom OAuth model %q is not connected", agent.Name)
				}
				return llmcustomauth.TokenSet{}, fmt.Errorf("custom OAuth token for model %q cannot be refreshed; reconnect the model", agent.Name)
			}
			cfg, parseErr := llmcustomauth.ParseConfig(agent.CustomAuthConfigJSON)
			if parseErr != nil {
				return llmcustomauth.TokenSet{}, parseErr
			}
			refreshClient := llmcustomauth.NewHTTPClient(httpclient.OAuthTimeout, cfg.AllowPrivateEndpoints)
			refreshed, refreshErr := llmcustomauth.RefreshForConfig(ctx, refreshClient, cfg, agent, "inference")
			if refreshErr != nil {
				return llmcustomauth.TokenSet{}, llmcustomauth.PersistRefreshFailure(ctx, a.configRepo, agent, refreshErr)
			}
			var updated bool
			var persistErr error
			if agent.OAuthConnectionID != "" {
				updated, persistErr = a.configRepo.UpdateLinkedOAuthConnectionTokensIfRevision(ctx, agent.ID, agent.OAuthConnectionID, agent.OAuthConfigRevision, agent.Provider, refreshed.AccessToken, refreshed.RefreshToken, refreshed.ExpiresAt)
			} else {
				updated, persistErr = a.configRepo.UpdateCustomOAuthTokensIfRevision(ctx, agent.ID, agent.OAuthConfigRevision, refreshed.AccessToken, refreshed.RefreshToken, refreshed.ExpiresAt)
			}
			applog.Infof("[provider-oauth] persist refresh source=inference config=%s connection=%s revision=%d applied=%t persistence_failed=%t", agent.ID, agent.OAuthConnectionID, agent.OAuthConfigRevision, updated, persistErr != nil)
			if persistErr != nil {
				return llmcustomauth.TokenSet{}, persistErr
			}
			if !updated {
				return llmcustomauth.TokenSet{}, fmt.Errorf("custom OAuth configuration changed during token refresh")
			}
			if err := llmcustomauth.PersistWorkspace(ctx, a.configRepo, agent, refreshed); err != nil {
				return llmcustomauth.TokenSet{}, err
			}
			return refreshed, nil
		},
	)
	if err != nil {
		return agent, err
	}
	if _, err := a.currentOAuthAgent(ctx, expected); err != nil {
		return agent, err
	}
	agent.OAuthAccessToken = tokens.AccessToken
	agent.OAuthRefreshToken = tokens.RefreshToken
	agent.OAuthExpiresAt = tokens.ExpiresAt
	return agent, nil
}

func customTokenSet(agent models.LLMConfig) llmcustomauth.TokenSet {
	return llmcustomauth.TokenSet{
		AccessToken: agent.OAuthAccessToken, RefreshToken: agent.OAuthRefreshToken, ExpiresAt: agent.OAuthExpiresAt,
	}
}

func (a *Adapter) callDirect(ctx context.Context, req llmcontracts.AgentRequest, workDir string) (string, llmcontracts.Usage, error) {
	client, finalizeRequest, err := a.client(ctx, req.Agent)
	if err != nil {
		return "", llmusage.FromTotal(0), err
	}
	if llmcontracts.HistoryContinuationFromContext(ctx) {
		history, err := a.prepareClientHistory(ctx, req.Agent, req.ChatHistory)
		if err != nil {
			return "", llmusage.FromTotal(0), err
		}
		client.SetPreparedCompletionsHistory(history[0])
	}
	if req.SummaryInput != nil {
		history, err := openaiclient.PrepareCompletionsHistory(models.ExecutionReplayMessage{Rows: &models.ReplayRows{Format: "array", Items: req.SummaryInput}})
		if err != nil {
			return "", llmusage.FromTotal(0), fmt.Errorf("decode summary history: %w", err)
		}
		client.SetPreparedCompletionsHistory(history)
	}

	extraHeaders, extraBody, err := compatibleRequestExtras(req.Agent)
	if err != nil {
		return "", llmusage.FromTotal(0), err
	}
	prompt := appendAttachmentSummary(req.Message, req.Attachments)
	attachments, err := convertAttachmentsContext(ctx, req.Attachments)
	if err != nil {
		return "", llmusage.FromTotal(0), err
	}
	systemPrompt := ""
	switch {
	case req.RawDirectPrompt:
		// Message is already fully composed; send it untouched.
	case req.LifecycleHookCall:
		// Lifecycle hooks are structured JSON steps, not coding turns. Keep the
		// hook agent's own prompt — the provider wrapper folded the agent
		// definition into ProjectInstructions — and drop the shared
		// coding-agent framing it has no use for.
		systemPrompt = req.ProjectInstructions
	default:
		systemPrompt = llmprompt.BuildCompatibleAgentSystemPromptWithTools(req.Agent.Model, req.ProjectInstructions, PromptToolNames(req), effectiveWorkDir(workDir))
	}
	if preserved, ok := llmcontracts.SummarySystemPromptFromContext(ctx); ok {
		systemPrompt = preserved
	}

	contextWindow, maxOutput := compatibleResolvedLimits(req.Agent)
	resp, err := client.SendCompletions(ctx, prompt, &openaiclient.CompletionsOptions{
		ManagedInference:         req.Agent.PresetSlug == "openvibely",
		OnText:                   llmcontracts.TextStreamFromContext(ctx),
		OnReplayChanged:          a.replayChangesSaver(ctx, req.ExecID),
		Mailbox:                  llmcontracts.MailboxFromContext(ctx),
		OnToolBoundarySteering:   llmcontracts.SteeringCallbackFromContext(ctx),
		ContinueFromHistory:      llmcontracts.HistoryContinuationFromContext(ctx),
		Model:                    strings.TrimSpace(req.Agent.Model),
		ContextWindow:            contextWindow,
		MaxOutputTokens:          maxOutput,
		Temperature:              compatibleTemperature(req.Agent),
		System:                   systemPrompt,
		WorkDir:                  effectiveWorkDir(workDir),
		OmitExecutionEnvironment: req.RawDirectPrompt || req.LifecycleHookCall,
		DisableTools:             req.DisableTools,
		SkipDefaultTools:         taskSkipDefaultTools(ctx, req.AgentDefinition),
		Attachments:              attachments,
		ExtraTools:               runtimeTools(ctx),
		ExtraHeaders:             extraHeaders,
		FinalizeRequest:          finalizeRequest,
		ExtraBody:                extraBody,
		ToolExecutor:             toolExecutor(ctx, workDir),
		ToolFilter:               toolFilter(ctx, true, models.ChatModeOrchestrate, req.AgentDefinition),
	})
	err = a.persistReasoningContent(ctx, req.ExecID, req.Agent, client, err)
	if err != nil {
		return "", llmusage.FromTotal(0), fmt.Errorf("openai-compatible chat completions: %w", err)
	}
	return resp.Text, usageFromResponse(resp), stopError(resp.StopReason)
}

func (a *Adapter) callTaskStreaming(ctx context.Context, req llmcontracts.AgentRequest, workDir string) (string, string, llmcontracts.Usage, error) {
	client, finalizeRequest, err := a.client(ctx, req.Agent)
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}
	if llmcontracts.HistoryContinuationFromContext(ctx) {
		history, err := a.prepareClientHistory(ctx, req.Agent, req.ChatHistory)
		if err != nil {
			return "", "", llmusage.FromTotal(0), err
		}
		client.SetPreparedCompletionsHistory(history[0])
	}

	extraHeaders, extraBody, err := compatibleRequestExtras(req.Agent)
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}
	fullPrompt := llmprompt.BuildAttachmentInstructions(req.Attachments) +
		req.Message

	attachments, err := convertAttachmentsContext(ctx, req.Attachments)
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}

	sw := llmstream.NewStructuredWriterWithPublisher(req.ExecID, "", a.execRepo, ctx, 500*time.Millisecond, a.streamHub)
	defer sw.Stop()

	contextWindow, maxOutput := compatibleResolvedLimits(req.Agent)
	resp, err := client.SendCompletions(ctx, fullPrompt, &openaiclient.CompletionsOptions{
		ManagedInference:         req.Agent.PresetSlug == "openvibely",
		OnReplayChanged:          a.replayChangesSaver(ctx, req.ExecID),
		Mailbox:                  llmcontracts.MailboxFromContext(ctx),
		OnResponseBoundary:       sw.ResponseBoundary,
		OnToolBoundarySteering:   llmcontracts.SteeringCallbackFromContext(ctx),
		ContinueFromHistory:      llmcontracts.HistoryContinuationFromContext(ctx),
		Model:                    strings.TrimSpace(req.Agent.Model),
		ContextWindow:            contextWindow,
		MaxOutputTokens:          maxOutput,
		Temperature:              compatibleTemperature(req.Agent),
		System:                   llmprompt.BuildCompatibleAgentSystemPromptWithTools(req.Agent.Model, req.ProjectInstructions, PromptToolNames(req), effectiveWorkDir(workDir)) + llmprompt.BuildTaskStatusInstructions(),
		WorkDir:                  effectiveWorkDir(workDir),
		OmitExecutionEnvironment: req.RawDirectPrompt || req.LifecycleHookCall,
		DisableTools:             req.DisableTools,
		SkipDefaultTools:         taskSkipDefaultTools(ctx, req.AgentDefinition),
		Attachments:              attachments,
		ExtraTools:               runtimeTools(ctx),
		ExtraHeaders:             extraHeaders,
		FinalizeRequest:          finalizeRequest,
		ExtraBody:                extraBody,
		ToolExecutor:             toolExecutor(ctx, workDir),
		ToolFilter:               toolFilter(ctx, true, models.ChatModeOrchestrate, req.AgentDefinition),
		OnText:                   streamText(sw),
		OnToolUse:                streamToolUse(sw),
		OnToolResult:             streamToolResult(sw),
	})
	err = a.persistReasoningContent(ctx, req.ExecID, req.Agent, client, err)
	if err != nil {
		sw.Flush()
		err = errors.Join(err, sw.PersistenceError())
		return "", "", llmusage.FromTotal(0), fmt.Errorf("openai-compatible chat completions: %w", err)
	}
	sw.Flush()
	output, outputErr := sw.Result()
	if outputErr != nil {
		return "", "", llmcontracts.Usage{}, outputErr
	}
	return output, sw.TextString(), usageFromResponse(resp), stopError(resp.StopReason)
}

func (a *Adapter) callChatStreaming(ctx context.Context, req llmcontracts.AgentRequest, workDir string) (string, string, llmcontracts.Usage, error) {
	client, finalizeRequest, err := a.client(ctx, req.Agent)
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}
	extraHeaders, extraBody, err := compatibleRequestExtras(req.Agent)
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}
	history, err := a.prepareClientHistory(ctx, req.Agent, req.ChatHistory)
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}
	client.SetPreparedCompletionsHistory(history[0])
	rt := llmcontracts.RuntimeToolsFromContext(ctx)
	systemPrompt := llmprompt.BuildCompatibleChatSystemPrompt(req.Agent.Model, req.Followup, req.ChatMode, req.ChatSystemContext, false, PromptToolNames(req)...)
	if req.ChatMode == models.ChatModeOrchestrate && !req.Followup {
		systemPrompt = llmprompt.ApplyChatActionToolMode(systemPrompt, rt.DefinitionNames())
	}

	attachments, err := convertAttachmentsContext(ctx, req.Attachments)
	if err != nil {
		return "", "", llmusage.FromTotal(0), err
	}

	sw := llmstream.NewStructuredWriterWithPublisher(req.ExecID, "", a.execRepo, ctx, 500*time.Millisecond, a.streamHub)
	defer sw.Stop()

	disableTools := req.DisableTools || (!req.Followup && req.ChatMode != models.ChatModePlan && llmcontracts.RuntimeToolsFromContext(ctx) == nil)
	contextWindow, maxOutput := compatibleResolvedLimits(req.Agent)
	resp, err := client.SendCompletions(ctx, req.Message, &openaiclient.CompletionsOptions{
		ManagedInference:       req.Agent.PresetSlug == "openvibely",
		OnReplayChanged:        a.replayChangesSaver(ctx, req.ExecID),
		Mailbox:                llmcontracts.MailboxFromContext(ctx),
		OnResponseBoundary:     sw.ResponseBoundary,
		OnToolBoundarySteering: llmcontracts.SteeringCallbackFromContext(ctx),
		ContinueFromHistory:    llmcontracts.HistoryContinuationFromContext(ctx),
		Model:                  strings.TrimSpace(req.Agent.Model),
		ContextWindow:          contextWindow,
		MaxOutputTokens:        maxOutput,
		Temperature:            compatibleTemperature(req.Agent),
		System:                 systemPrompt,
		WorkDir:                effectiveWorkDir(workDir),
		DisableTools:           disableTools,
		SkipDefaultTools:       chatSkipDefaultTools(ctx, req.Followup, req.ChatMode, req.AgentDefinition),
		Attachments:            attachments,
		ExtraTools:             runtimeTools(ctx),
		ExtraHeaders:           extraHeaders,
		FinalizeRequest:        finalizeRequest,
		ExtraBody:              extraBody,
		ToolExecutor:           toolExecutor(ctx, workDir),
		ToolFilter:             toolFilter(ctx, req.Followup, req.ChatMode, req.AgentDefinition),
		OnText:                 streamText(sw),
		OnToolUse:              streamToolUse(sw),
		OnToolResult:           streamToolResult(sw),
	})
	err = a.persistReasoningContent(ctx, req.ExecID, req.Agent, client, err)
	if err != nil {
		sw.Flush()
		err = errors.Join(err, sw.PersistenceError())
		return "", "", llmusage.FromTotal(0), fmt.Errorf("openai-compatible chat completions: %w", err)
	}
	sw.Flush()
	output, outputErr := sw.Result()
	if outputErr != nil {
		return "", "", llmcontracts.Usage{}, outputErr
	}
	return output, sw.TextString(), usageFromResponse(resp), stopError(resp.StopReason)
}

func compatibleTemperature(agent models.LLMConfig) float64 {
	if agent.PresetSlug == "openvibely" {
		var extras map[string]interface{}
		_ = json.Unmarshal([]byte(agent.ExtraBodyJSON), &extras)
		if supported, known := extras["_ov_temperature_supported"].(bool); known && !supported {
			return openaiclient.OmittedTemperature()
		}
		// Preserve existing configurations before their first metadata refresh.
		// Hosted strips temperature when unsupported by the selected model.
		return agent.Temperature
	}
	// Kimi models use model-defined fixed temperatures. Detect the model rather
	// than the preset so manually configured Moonshot endpoints behave correctly.
	if isKimiModel(agent.Model) {
		return openaiclient.OmittedTemperature()
	}
	return agent.Temperature
}

func isKimiModel(model string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(model)), "kimi-")
}

func (a *Adapter) persistReasoningContent(ctx context.Context, execID string, agent models.LLMConfig, client *openaiclient.Client, callErr error) error {
	if client != nil {
		callErr = client.ConversationError(callErr)
	}
	if a.execRepo == nil || strings.TrimSpace(execID) == "" || client == nil {
		return callErr
	}
	transcript := client.LastCompletionsTranscript()
	if len(transcript) == 0 {
		if !llmcontracts.HistoryContinuationFromContext(ctx) {
			return callErr
		}
		// A summary already replaced this execution's earlier exchanges.
		// Persist an explicit empty continuation even if the first request
		// failed, instead of leaving its pre-compaction replay in storage.
		transcript = []openaiclient.CompletionsHistoryMessage{}
	}
	var reasoning strings.Builder
	for _, message := range transcript {
		if message.Role == "assistant" {
			reasoning.WriteString(message.ReasoningContent)
		}
	}
	err := a.conversationRecorder(ctx, execID).Save(context.WithoutCancel(ctx), conversation.ReplayHeader{Format: "array", ReasoningContent: reasoning.String()}, conversation.Values(transcript))
	if err != nil {
		var encoding *persistence.ReplayEncodingError
		if errors.As(err, &encoding) {
			if callErr != nil {
				return callErr
			}
			return fmt.Errorf("marshal reasoning replay transcript: %w", encoding.Err)
		}
		if callErr != nil {
			applog.Infof("[openai-compatible] preserve reasoning replay after call error execution=%s: %v", execID, err)
			return callErr
		}
		return fmt.Errorf("persist reasoning replay: %w", err)
	}
	return callErr
}

func compatibleRequestExtras(agent models.LLMConfig) (map[string]string, map[string]interface{}, error) {
	headers, err := parseStringMapJSON(agent.ExtraHeadersJSON)
	if err != nil {
		return nil, nil, fmt.Errorf("parse extra headers JSON: %w", err)
	}
	body, err := parseObjectJSON(agent.ExtraBodyJSON)
	if err != nil {
		return nil, nil, fmt.Errorf("parse extra body JSON: %w", err)
	}
	if agent.PresetSlug == "openvibely" {
		// Managed capabilities are supplied by Hosted. Bypass all model-name overrides.
		delete(body, "_ov_temperature_supported")
		delete(body, "temperature")
		if body == nil {
			body = make(map[string]interface{})
		}
		reasoning, _ := body["reasoning"].(map[string]interface{})
		if reasoning == nil {
			reasoning = make(map[string]interface{})
		}
		if caps := agent.ManagedCapabilities(); caps != nil && len(models.ConversationEfforts(agent)) == 0 {
			// Saved conversation overrides must not re-enable effort after thinking is disabled.
			delete(reasoning, "effort")
		} else if effort := strings.TrimSpace(agent.ReasoningEffort); effort != "" {
			reasoning["effort"] = effort
		}
		if len(reasoning) > 0 {
			body["reasoning"] = reasoning
		}
		return headers, body, nil
	}
	if models.IsGigaChat4(agent.Model) {
		if body == nil {
			body = make(map[string]interface{})
		}
		delete(body, "reasoning_effort")
		effort := strings.ToLower(strings.TrimSpace(agent.ReasoningEffort))
		if effort == "instant" || effort == "reasoning" {
			kwargs, _ := body["chat_template_kwargs"].(map[string]interface{})
			if kwargs == nil {
				kwargs = make(map[string]interface{})
			}
			kwargs["reasoning"] = effort == "reasoning"
			body["chat_template_kwargs"] = kwargs
		}
	}
	if effort := compatibleReasoningEffort(agent); effort != "" {
		if body == nil {
			body = make(map[string]interface{})
		}
		body["reasoning_effort"] = effort
	}
	if openaiclient.IsQwen4Max(agent.Model) {
		delete(body, "thinking_budget")
	}
	if strings.EqualFold(strings.TrimSpace(agent.Model), "kimi-k2.6") {
		if body == nil {
			body = make(map[string]interface{})
		}
		thinking, _ := body["thinking"].(map[string]interface{})
		if thinking == nil {
			thinking = make(map[string]interface{})
		}
		thinkingType, _ := thinking["type"].(string)
		if _, exists := thinking["type"]; !exists {
			thinking["type"] = "enabled"
			thinkingType = "enabled"
		}
		if !strings.EqualFold(strings.TrimSpace(thinkingType), "disabled") {
			if _, exists := thinking["keep"]; !exists {
				thinking["keep"] = "all"
			}
		}
		body["thinking"] = thinking
	}
	if isKimiModel(agent.Model) {
		for key := range body {
			if strings.EqualFold(strings.TrimSpace(key), "temperature") {
				delete(body, key)
			}
		}
	}
	return headers, body, nil
}

func compatibleReasoningEffort(agent models.LLMConfig) string {
	model := strings.ToLower(strings.TrimSpace(agent.Model))
	effort := strings.ToLower(strings.TrimSpace(agent.ReasoningEffort))
	switch model {
	case "step-5":
		if agent.PresetSlug == "stepfun" && agent.Model == "step-5" {
			switch effort {
			case "low", "medium", "high", "xhigh", "max":
				return effort
			}
		}
	case "qwen4-max":
		switch effort {
		case "low", "high", "xhigh":
			return effort
		}
		return "high"
	case "mistral-large-4", "mistral-large-4-0":
		if agent.PresetSlug == "mistral" {
			switch effort {
			case "low", "medium", "high":
				return effort
			}
		}
	case "kimi-k3":
		switch effort {
		case "low", "high", "max":
			return effort
		}
	case "glm-5.2":
		switch effort {
		case "none", "minimal", "low", "medium", "high", "xhigh", "max":
			return effort
		}
	}
	return ""
}

func parseStringMapJSON(raw string) (map[string]string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, err
	}
	return m, nil
}

func parseObjectJSON(raw string) (map[string]interface{}, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	var m map[string]interface{}
	if err := json.Unmarshal([]byte(raw), &m); err != nil {
		return nil, err
	}
	return m, nil
}

func runtimeTools(ctx context.Context) []openaiclient.ToolDefinition {
	rt := llmcontracts.RuntimeToolsFromContext(ctx)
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
		})
	}
	return out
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
	case "web_search", "web_search_preview":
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

func taskSkipDefaultTools(ctx context.Context, agentDef *models.Agent) bool {
	return agentSkipDefaultTools(agentDef) || llmcontracts.RuntimeSkipDefaultTools(llmcontracts.RuntimeToolsFromContext(ctx))
}

func toolExecutor(ctx context.Context, workDir string) func(context.Context, string, json.RawMessage) (string, bool, error) {
	rt := llmcontracts.RuntimeToolsFromContext(ctx)
	return func(execCtx context.Context, name string, input json.RawMessage) (string, bool, error) {
		if rt != nil && rt.Executor != nil {
			if output, handled, isError, err := rt.Executor(execCtx, name, input); handled || err != nil {
				return output, isError, err
			}
		}
		out, err := openaiclient.ExecuteTool(execCtx, effectiveWorkDir(workDir), name, input)
		return out, err != nil, err
	}
}

func chatSkipDefaultTools(ctx context.Context, isTaskFollowup bool, chatMode models.ChatMode, agentDef *models.Agent) bool {
	if agentSkipDefaultTools(agentDef) {
		return true
	}
	if isTaskFollowup || chatMode == models.ChatModePlan {
		return llmcontracts.RuntimeSkipDefaultTools(llmcontracts.RuntimeToolsFromContext(ctx))
	}
	return true
}

func toolFilter(ctx context.Context, isTaskFollowup bool, chatMode models.ChatMode, agentDef *models.Agent) func(string) bool {
	base := func(name string) bool {
		return agentAllowsBuiltInTool(agentDef, name)
	}
	return llmcontracts.ComposeRuntimeToolFilter(base, llmcontracts.RuntimeToolsFromContext(ctx), llmcontracts.RuntimeToolPolicyOptions{
		IsTaskFollowup:     isTaskFollowup,
		ChatMode:           chatMode,
		AllowsReadOnlyTool: llmcontracts.DefaultPlanModeAllowsReadOnlyTool,
	})
}

func buildClientHistory(chatHistory []models.Execution) []openaiclient.CompletionsHistoryMessage {
	messages := make([]openaiclient.CompletionsHistoryMessage, 0, len(chatHistory)*2)
	for _, exec := range chatHistory {
		replay := exec.ReplayMessages
		if len(replay) > 0 {
			for _, turn := range replay {
				transcript, decodeErr := openaiclient.DecodeCompletionsHistory(turn)
				if decodeErr == nil && len(transcript) > 0 {
					messages = append(messages, transcript...)
					continue
				}
				if turn.UserContent != "" {
					messages = append(messages, openaiclient.CompletionsHistoryMessage{Role: "user", Content: turn.UserContent})
				}
				if turn.AssistantContent != "" || turn.ReasoningContent != "" {
					reasoningContent := turn.ReasoningContent
					messages = append(messages, openaiclient.CompletionsHistoryMessage{
						Role:             "assistant",
						Content:          turn.AssistantContent,
						ReasoningContent: reasoningContent,
					})
				}
			}
			continue
		}
		if exec.PromptSent != "" {
			messages = append(messages, openaiclient.CompletionsHistoryMessage{Role: "user", Content: exec.PromptSent})
		}
		if replay := llmprompt.ReplayAssistantContent(exec); replay != "" {
			reasoningContent := exec.ReasoningContent
			messages = append(messages, openaiclient.CompletionsHistoryMessage{
				Role:             "assistant",
				Content:          replay,
				ReasoningContent: reasoningContent,
			})
		}
	}
	return messages
}

// SummaryHistory uses the same structured replay as a continuing conversation.
func SummaryHistory(history []models.Execution) []openaiclient.CompletionsHistoryMessage {
	return buildClientHistory(history)
}

func (a *Adapter) prepareClientHistory(ctx context.Context, agent models.LLMConfig, chatHistory []models.Execution) ([]openaiclient.PreparedCompletionsHistory, error) {
	// The service hydrates history before budgeting and compaction. Never reload
	// from storage here: that would restore content deliberately discarded there.
	return preparedhistory.Take(ctx, chatHistory, func(history []models.Execution) []openaiclient.PreparedCompletionsHistory {
		return buildPreparedClientHistoryContext(ctx, history)
	}), nil
}

func convertAttachmentsContext(ctx context.Context, attachments []models.Attachment) ([]*openaiclient.FileAttachment, error) {
	inputs, err := llmattachment.ModelInputs(ctx, attachments)
	if err != nil {
		return nil, err
	}
	out := make([]*openaiclient.FileAttachment, 0, len(inputs))
	for _, input := range inputs {
		out = append(out, &openaiclient.FileAttachment{FileName: input.Name, MediaType: input.MediaType, Data: input.Data})
	}
	return out, nil
}
func convertAttachments(attachments []models.Attachment) ([]*openaiclient.FileAttachment, error) {
	return convertAttachmentsContext(context.Background(), attachments)
}

func appendAttachmentSummary(prompt string, attachments []models.Attachment) string {
	if len(attachments) == 0 {
		return prompt
	}
	var b strings.Builder
	b.WriteString(prompt)
	b.WriteString("\n\nAttached files:\n")
	for _, att := range attachments {
		b.WriteString(fmt.Sprintf("- %s (absolute path: %s)\n", att.FileName, llmprompt.AttachmentAbsPath(att)))
	}
	return b.String()
}

func streamText(sw *llmstream.Writer) func(string) {
	return func(text string) {
		llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventTextDelta, Text: text}, false)
	}
}

func streamToolUse(sw *llmstream.Writer) func(string, json.RawMessage) {
	return func(name string, input json.RawMessage) {
		llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventToolUse, ToolName: name, Secondary: toolSecondaryInfo(name, input)}, false)
	}
}

func streamToolResult(sw *llmstream.Writer) func(string, string, bool) {
	return func(name string, output string, isError bool) {
		llmstream.WriteEvent(sw, llmstream.Event{Type: llmstream.EventToolResult, ToolName: name, Output: output, IsError: isError}, false)
	}
}

func usageFromResponse(resp *openaiclient.AgenticResponse) llmcontracts.Usage {
	if resp == nil {
		return llmusage.FromTotal(0)
	}
	usage := llmusage.FromOpenAIWithTotal(resp.InputTokens, resp.OutputTokens, resp.CachedInputTokens, resp.ReasoningTokens, resp.TotalTokens)
	usage.LastContextTokens = resp.LastContextTokens
	return usage
}

func canonicalResult(output, textOnly string, usage llmcontracts.Usage, err error) (llmcontracts.AgentResult, error) {
	res := llmcontracts.AgentResult{Output: output, TextOnlyOutput: textOnly, Usage: usage}
	if err != nil && strings.HasPrefix(err.Error(), "response truncated: max") {
		res.StopReason = "max_tokens"
	}
	return res, err
}

func stopError(reason string) error {
	if reason == "length" || reason == "max_output_tokens" {
		return errMaxTokens
	}
	return nil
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

func effectiveWorkDir(workDir string) string {
	if strings.TrimSpace(workDir) == "" {
		return "."
	}
	return workDir
}

func toolSecondaryInfo(name string, input json.RawMessage) string {
	m, err := jsonview.ToolDisplayFields(input)
	if err != nil {
		return ""
	}
	get := func(key string) string {
		v, _ := m[key].(string)
		return strings.TrimSpace(v)
	}
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "read_file", "write_file", "edit_file":
		return get("file_path")
	case "bash", "shell":
		return get("command")
	case "grep_search":
		return get("pattern")
	case "list_files":
		if path := get("path"); path != "" {
			return path
		}
		return get("pattern")
	default:
		if command := get("command"); command != "" {
			return command
		}
		return get("file_path")
	}
}

func (a *Adapter) replayChangesSaver(ctx context.Context, execID string) func(context.Context, []openaiclient.CompletionsHistoryMessage, int) error {
	recorder := a.conversationRecorder(ctx, execID)
	return func(ctx context.Context, transcript []openaiclient.CompletionsHistoryMessage, firstChanged int) error {
		if a.execRepo == nil || execID == "" {
			return nil
		}
		var reasoning strings.Builder
		for _, m := range transcript {
			if m.Role == "assistant" {
				reasoning.WriteString(m.ReasoningContent)
			}
		}
		err := recorder.SaveChanged(ctx, conversation.ReplayHeader{Format: "array", ReasoningContent: reasoning.String()}, conversation.Values(transcript), firstChanged)
		return err
	}
}

type conversationRecorderKey struct{}

func (a *Adapter) conversationRecorder(ctx context.Context, execID string) *conversation.ExchangeRecorder {
	if recorder, ok := ctx.Value(conversationRecorderKey{}).(*conversation.ExchangeRecorder); ok {
		return recorder
	}
	if a.execRepo == nil || execID == "" {
		return nil
	}
	return conversation.NewExchangeRecorder(a.execRepo, models.ConversationOwner{ExecutionID: execID})
}

func buildPreparedClientHistory(history []models.Execution) []openaiclient.PreparedCompletionsHistory {
	return buildPreparedClientHistoryContext(context.Background(), history)
}

func buildPreparedClientHistoryContext(ctx context.Context, history []models.Execution) []openaiclient.PreparedCompletionsHistory {
	result, start, count := preparedhistory.ReadCheckpointHistory(ctx, history, func(saved []models.Execution) openaiclient.PreparedCompletionsHistory {
		return buildPreparedClientHistoryUncached(saved)
	})
	return []openaiclient.PreparedCompletionsHistory{buildPreparedClientHistoryUncached(history[:start]).Append(result).Append(buildPreparedClientHistoryUncached(history[start+count:]))}
}

func buildPreparedClientHistoryUncached(history []models.Execution) openaiclient.PreparedCompletionsHistory {
	var result openaiclient.PreparedCompletionsHistory
	for _, exec := range history {
		if len(exec.ReplayMessages) == 0 {
			result = result.Append(openaiclient.PreparedCompletionsMessages(buildClientHistory([]models.Execution{exec})))
			continue
		}
		for _, replay := range exec.ReplayMessages {
			prepared, err := openaiclient.PrepareCompletionsHistory(replay)
			if err != nil || prepared.Empty() {
				copy := exec
				copy.ReplayMessages = []models.ExecutionReplayMessage{replay}
				prepared = openaiclient.PreparedCompletionsMessages(buildClientHistory([]models.Execution{copy}))
			}
			result = result.Append(prepared)
		}
	}
	return result
}

// SummaryHistoryRows uses the same immutable projection as continuing requests.
func SummaryHistoryRows(history []models.Execution) ([]json.RawMessage, error) {
	prepared := buildPreparedClientHistory(history)
	if len(prepared) == 0 {
		return nil, nil
	}
	return prepared[0].SnapshotRows()
}

// VisitSummaryHistory inspects prepared immutable messages without serializing
// tool results merely to select user context. Visitors must not mutate messages.
func VisitSummaryHistory(history []models.Execution, visit func(openaiclient.CompletionsHistoryMessage)) {
	for _, prepared := range buildPreparedClientHistory(history) {
		prepared.Visit(func(m openaiclient.CompletionsHistoryMessage, _ any) { visit(m) })
	}
}
