package handler

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	htmltemplate "html/template"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/httpclient"
	"github.com/openvibely/openvibely/internal/httpretry"
	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	geminiclient "github.com/openvibely/openvibely/pkg/gemini_client"
	"github.com/pkg/browser"
)

const (
	oauthAuthorizeURL   = "https://claude.ai/oauth/authorize"
	oauthTokenURL       = "https://platform.claude.com/v1/oauth/token"
	oauthClientID       = "9d1c250a-e61b-44d9-88ed-5944d1962f5e"
	oauthScope          = "user:profile user:inference user:sessions:claude_code user:mcp_servers"
	anthropicAPIVersion = "2024-11-21"

	openAIOAuthAuthorizeURL = "https://auth.openai.com/oauth/authorize"
	openAIOAuthTokenURL     = "https://auth.openai.com/oauth/token"
	// Built-in OAuth client ID for OpenAI subscription access.
	openAIOAuthClientID = "app_EMoamEEZ73f0CkXaXp7hrann"
	// Scopes supported by the OpenAI subscription OAuth client.
	openAIOAuthScope = "openid profile email offline_access api.connectors.read api.connectors.invoke"
	openAIOriginator = "codex_cli_rs"
	openAIOAuthPort  = 1455

	oauthRedirectModeAuto            = "auto"
	oauthRedirectModeHosted          = "hosted"
	oauthRedirectModeLocalhostManual = "localhost_manual"
	anthropicManualOAuthPort         = 53692
	oauthFlowLifetime                = 10 * time.Minute
	publicOAuthProviderError         = "Authorization was denied or cancelled. Please try again."
)

// oauthPendingFlow stores the PKCE verifier and model config ID for an in-progress OAuth flow.
type oauthPendingFlow struct {
	ActorUserID       string
	SetupID           string
	ConfigID          string
	ConnectionID      string
	Verifier          string
	State             string
	RedirectURI       string
	CreatedAt         time.Time
	Provider          models.LLMProvider
	ClientID          string // From model config (OpenAI) or hardcoded (Claude Max)
	ClientSecret      string // Only used for OpenAI OAuth
	TokenURL          string // From model config (OpenAI) or hardcoded (Claude Max)
	ProjectID         string
	CloudProject      string
	GeminiAccountType string
	CustomConfig      string
	ConfigRevision    int64
}

type oauthCompletionOutcome int

const (
	oauthCompletionSucceeded oauthCompletionOutcome = iota
	oauthCompletionInvalidState
	oauthCompletionExchangeFailed
)

type oauthCompletionResult struct {
	Outcome   oauthCompletionOutcome
	Flow      *oauthPendingFlow
	ExpiresAt int64
	Err       error
}

// oauthFlows tracks pending OAuth authorization flows (keyed by state).
var (
	oauthFlows   = make(map[string]*oauthPendingFlow)
	oauthFlowsMu sync.Mutex
)

// oauthRunningServer tracks a running OAuth callback server so it can be
// cancelled when a new flow is initiated for the same config.
type oauthRunningServer struct {
	ConfigID string
	ServerID string // unique per server instance, used to safely untrack
	Cancel   context.CancelFunc
}

// oauthServers tracks running callback servers keyed by config ID.
// When a new OAuth flow is initiated for a config that already has a running
// server, the old server is shut down first.
var (
	oauthServers   = make(map[string]*oauthRunningServer)
	oauthServersMu sync.Mutex

	// oauthServerTimeout controls how long a callback server waits before
	// auto-shutting down. Exported as a var so tests can shorten it.
	oauthServerTimeout = 10 * time.Minute

	// openOAuthURL is overrideable in tests so OAuthInitiate doesn't launch
	// a real browser during test runs.
	openOAuthURL = browser.OpenURL
)

func (h *Handler) modelsReturnURL(c echo.Context, projectID string) string {
	return modelsReturnURLFromRequest(c.Request(), projectID, h.buildAbsoluteURL(c, "/models"))
}

func modelsReturnURLFromRequest(r *http.Request, projectID string, fallback string) string {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return fallback
	}
	u, err := url.Parse(fallback)
	if err != nil {
		return fallback
	}
	q := u.Query()
	q.Set("project_id", projectID)
	u.RawQuery = q.Encode()
	return u.String()
}

// OAuthInitiate starts the OAuth flow for a model config.
// It starts a temporary HTTP listener on a random port for the callback,
// since Anthropic's OAuth only accepts redirect URIs matching http://localhost:<port>/callback.
// Supports both Claude Max and OpenAI OAuth flows.
// GET /models/:id/oauth/initiate
func (h *Handler) OAuthInitiate(c echo.Context) error {
	id := c.Param("id")
	applog.Infof("[handler] OAuthInitiate id=%s", id)

	agent, err := h.llmConfigRepo.GetByID(c.Request().Context(), id)
	if err != nil {
		applog.Infof("[handler] OAuthInitiate fetch error: %v", err)
		return err
	}
	if agent == nil {
		return echo.NewHTTPError(http.StatusNotFound, "model not found")
	}
	if !agent.IsOAuth() {
		return echo.NewHTTPError(http.StatusBadRequest, "OAuth is only available for OAuth-configured models")
	}

	return h.initiateOAuthForConfig(c, agent, "")
}

func (h *Handler) initiateOAuthForConfig(c echo.Context, agent *models.LLMConfig, setupID string) error {
	actorCtx := h.projectRuntimePrincipalContext(c.Request().Context())
	actor, _ := models.PrincipalFromContext(actorCtx)
	if err := h.requireOAuthActor(actorCtx, actor.UserID); err != nil {
		return projectAccessHTTPError(err)
	}
	id := agent.ID

	redirectMode := resolveOAuthRedirectMode()
	publicBaseURL := h.configuredAppBaseURL()
	if redirectMode == oauthRedirectModeHosted && publicBaseURL == "" {
		return echo.NewHTTPError(http.StatusBadRequest, "OAUTH_REDIRECT_MODE=hosted requires APP_BASE_URL")
	}
	usePublicCallback := shouldUsePublicOAuthCallback(redirectMode, publicBaseURL)
	if agent.PresetSlug == "openvibely" {
		usePublicCallback = false
	}
	geminiClient := geminiclient.BuiltInOAuthClient()
	geminiAccountType := ""
	if agent.Provider == models.ProviderGemini {
		switch c.FormValue("gemini_account_type") {
		case "", "personal":
			geminiAccountType = "personal"
		case "business":
			geminiAccountType = "business"
			geminiClient = geminiclient.BusinessOAuthClient()
		default:
			return echo.NewHTTPError(http.StatusBadRequest, "Select a personal or business Google account")
		}
		if hosted, ok := geminiclient.HostedOAuthClient(); ok && usePublicCallback {
			geminiClient = hosted
		} else {
			// The built-in installed-app client only accepts loopback redirect URIs.
			usePublicCallback = false
		}
	}
	useLocalManualMode := isLocalManualOAuthMode(redirectMode)

	// Resolve OAuth endpoints and credentials based on provider + callback mode.
	var authURL, clientID, clientSecret, tokenEndpoint, scope string
	var customOAuthConfig llmcustomauth.Config
	if agent.Provider == models.ProviderOpenAICompatible {
		cfg, cfgErr := llmcustomauth.ParseConfig(agent.CustomAuthConfigJSON)
		if cfgErr != nil {
			return echo.NewHTTPError(http.StatusBadRequest, cfgErr.Error())
		}
		if validateErr := llmcustomauth.ValidateAuthorizationParameters(cfg); validateErr != nil {
			return echo.NewHTTPError(http.StatusBadRequest, validateErr.Error())
		}
		if validateErr := llmcustomauth.ValidateHeaders(cfg); validateErr != nil {
			return echo.NewHTTPError(http.StatusBadRequest, validateErr.Error())
		}
		authURL = strings.TrimSpace(agent.OAuthAuthorizeURL)
		tokenEndpoint = strings.TrimSpace(agent.OAuthTokenURL)
		clientID = strings.TrimSpace(agent.OAuthClientID)
		clientSecret = strings.TrimSpace(agent.OAuthClientSecret)
		scope = strings.TrimSpace(agent.OAuthScopes)
		customOAuthConfig = cfg
		if authURL == "" || tokenEndpoint == "" {
			return echo.NewHTTPError(http.StatusBadRequest, "custom OAuth authorize and token URLs are required")
		}
		if _, validateErr := llmcustomauth.ValidateEndpoint(authURL, cfg.AllowPrivateEndpoints); validateErr != nil {
			return echo.NewHTTPError(http.StatusBadRequest, "invalid custom OAuth authorize URL: "+validateErr.Error())
		}
		if _, validateErr := llmcustomauth.ValidateEndpoint(tokenEndpoint, cfg.AllowPrivateEndpoints); validateErr != nil {
			return echo.NewHTTPError(http.StatusBadRequest, "invalid custom OAuth token URL: "+validateErr.Error())
		}
	} else if agent.Provider == models.ProviderGemini {
		clientID = geminiClient.ID
		clientSecret = geminiClient.Secret
		tokenEndpoint = geminiclient.OAuthTokenURL
		scope = geminiclient.OAuthScopesForClient(clientID)
		if geminiAccountType == "business" {
			scope = geminiclient.BusinessOAuthScopes
		}
	} else if agent.Provider == models.ProviderOpenAI {
		if usePublicCallback {
			// Hosted mode prefers explicit hosted OAuth settings, but falls back to
			// built-in OAuth defaults to avoid hard-failing configured deployments.
			authURL = firstNonEmpty(strings.TrimSpace(agent.OAuthAuthorizeURL), strings.TrimSpace(os.Getenv("OPENAI_OAUTH_AUTHORIZE_URL")), openAIOAuthAuthorizeURL)
			tokenEndpoint = firstNonEmpty(strings.TrimSpace(agent.OAuthTokenURL), strings.TrimSpace(os.Getenv("OPENAI_OAUTH_TOKEN_URL")), openAIOAuthTokenURL)
			clientID = firstNonEmpty(strings.TrimSpace(agent.OAuthClientID), strings.TrimSpace(os.Getenv("OPENAI_OAUTH_CLIENT_ID")), openAIOAuthClientID)
			clientSecret = firstNonEmpty(strings.TrimSpace(agent.OAuthClientSecret), strings.TrimSpace(os.Getenv("OPENAI_OAUTH_CLIENT_SECRET")))
			scope = firstNonEmpty(strings.TrimSpace(agent.OAuthScopes), strings.TrimSpace(os.Getenv("OPENAI_OAUTH_SCOPES")), openAIOAuthScope)
		} else {
			// Local/localhost-manual mode uses localhost:1455/auth/callback.
			authURL = openAIOAuthAuthorizeURL
			clientID = openAIOAuthClientID
			clientSecret = ""
			tokenEndpoint = openAIOAuthTokenURL
			scope = openAIOAuthScope
		}
	} else {
		if usePublicCallback {
			// Hosted mode prefers explicit Anthropic OAuth settings, but falls back to
			// built-in defaults so APP_BASE_URL alone does not hard-break OAuth start.
			authURL = firstNonEmpty(strings.TrimSpace(os.Getenv("ANTHROPIC_OAUTH_AUTHORIZE_URL")), oauthAuthorizeURL)
			tokenEndpoint = firstNonEmpty(strings.TrimSpace(os.Getenv("ANTHROPIC_OAUTH_TOKEN_URL")), oauthTokenURL)
			clientID = firstNonEmpty(strings.TrimSpace(os.Getenv("ANTHROPIC_OAUTH_CLIENT_ID")), oauthClientID)
			clientSecret = firstNonEmpty(strings.TrimSpace(os.Getenv("ANTHROPIC_OAUTH_CLIENT_SECRET")))
			scope = firstNonEmpty(strings.TrimSpace(os.Getenv("ANTHROPIC_OAUTH_SCOPES")), oauthScope)
		} else {
			// Local/localhost-manual mode uses built-in Claude Max client defaults.
			authURL = oauthAuthorizeURL
			clientID = oauthClientID
			clientSecret = ""
			tokenEndpoint = oauthTokenURL
			scope = oauthScope
		}
	}

	// Generate PKCE verifier and challenge
	verifier, challenge, err := generatePKCE()
	if err != nil {
		applog.Infof("[handler] OAuthInitiate PKCE error: %v", err)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to generate PKCE")
	}

	// Generate state
	stateBytes := make([]byte, 32)
	if _, err := rand.Read(stateBytes); err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to generate state")
	}
	state := base64.RawURLEncoding.EncodeToString(stateBytes)

	if agent.Provider == models.ProviderOpenAICompatible && setupID == "" && agent.OAuthConnectionID == "" {
		revision, advanced, revisionErr := h.llmConfigRepo.AdvanceCustomOAuthRevision(c.Request().Context(), agent.ID)
		if revisionErr != nil {
			return revisionErr
		}
		if !advanced {
			return echo.NewHTTPError(http.StatusConflict, "custom OAuth configuration changed; reload and try again")
		}
		agent.OAuthConfigRevision = revision
	}

	// Cancel any previous callback server for this credential owner before starting a new one.
	oauthOwnerID := id
	if setupID != "" {
		oauthOwnerID = setupID
	}
	if agent.OAuthConnectionID != "" {
		oauthOwnerID = agent.OAuthConnectionID
	}
	shutdownPreviousOAuthServer(oauthOwnerID)

	modelsURL := h.modelsReturnURL(c, c.QueryParam("project_id"))
	if agent.ProviderConnectionID != "" {
		modelsURL = modelsReturnURLFromRequest(c.Request(), c.QueryParam("project_id"), h.buildAbsoluteURL(c, "/providers"))
	}
	// Redirect paths must match what the OAuth providers accept for their
	// registered client IDs:
	//   Anthropic: /callback   (matches http://localhost:<port>/callback pattern)
	//   OpenAI:    /auth/callback (http://localhost:1455/auth/callback)
	redirectPath := "/callback"
	if agent.Provider == models.ProviderOpenAI {
		redirectPath = "/auth/callback"
	} else if agent.Provider == models.ProviderGemini {
		redirectPath = "/auth/callback"
		if usePublicCallback {
			redirectPath = "/oauth2callback"
		}
	}
	localCallbackHost := "localhost"
	localCallbackPath := redirectPath
	if agent.Provider == models.ProviderOpenAICompatible {
		var callbackErr error
		localCallbackHost, localCallbackPath, callbackErr = normalizeCustomOAuthLocalCallback(customOAuthConfig)
		if callbackErr != nil {
			return echo.NewHTTPError(http.StatusBadRequest, callbackErr.Error())
		}
	}

	redirectURI := ""
	if usePublicCallback {
		redirectURI = strings.TrimRight(publicBaseURL, "/") + redirectPath
	} else {
		localPath := localCallbackPath
		if agent.Provider == models.ProviderOpenAI {
			localPath = "/auth/callback"
		}

		if useLocalManualMode {
			port := anthropicManualOAuthPort
			if agent.Provider == models.ProviderOpenAI {
				port = openAIOAuthPort
			}
			redirectURI = fmt.Sprintf("http://%s:%d%s", localCallbackHost, port, localPath)
		} else {
			// Start local callback listener.
			// Anthropic supports dynamic localhost ports; OpenAI/Codex uses fixed localhost:1455.
			listener, err := startOAuthCallbackListener(agent.Provider)
			if err != nil {
				applog.Infof("[handler] OAuthInitiate listener error: %v", err)
				if agent.Provider == models.ProviderOpenAI {
					return echo.NewHTTPError(http.StatusConflict, fmt.Sprintf("failed to start callback listener on localhost:%d (it may already be in use)", openAIOAuthPort))
				}
				return echo.NewHTTPError(http.StatusInternalServerError, "failed to start callback listener")
			}
			port := listener.Addr().(*net.TCPAddr).Port
			redirectURI = fmt.Sprintf("http://%s:%d%s", localCallbackHost, port, localPath)

			// Start temporary callback server in background with timeout context.
			// The server auto-shuts down after handling one request, on timeout, or
			// when a new OAuth flow is initiated for the same config.
			serverCtx, serverCancel := context.WithTimeout(context.Background(), oauthServerTimeout)
			serverID := state // reuse the unique state token as server ID
			oauthServersMu.Lock()
			oauthServers[oauthOwnerID] = &oauthRunningServer{ConfigID: oauthOwnerID, ServerID: serverID, Cancel: serverCancel}
			oauthServersMu.Unlock()
			go func() {
				h.startOAuthCallbackServer(serverCtx, serverCancel, listener, modelsURL, oauthOwnerID, localPath)
				// Clean up tracking after the server exits.
				untrackOAuthServer(oauthOwnerID, serverID)
			}()
		}
	}

	// Store flow details
	oauthFlowsMu.Lock()
	// Clean up expired flows and invalidate any prior attempt for this config.
	for k, v := range oauthFlows {
		flowOwnerID := v.ConfigID
		if v.SetupID != "" {
			flowOwnerID = v.SetupID
		}
		if v.ConnectionID != "" {
			flowOwnerID = v.ConnectionID
		}
		if oauthFlowExpired(v, time.Now()) || flowOwnerID == oauthOwnerID {
			delete(oauthFlows, k)
		}
	}
	oauthFlows[state] = &oauthPendingFlow{
		ActorUserID:       actor.UserID,
		SetupID:           setupID,
		ConfigID:          id,
		ConnectionID:      agent.OAuthConnectionID,
		Verifier:          verifier,
		State:             state,
		RedirectURI:       redirectURI,
		CreatedAt:         time.Now(),
		Provider:          agent.Provider,
		ClientID:          clientID,
		ClientSecret:      clientSecret,
		TokenURL:          tokenEndpoint,
		ProjectID:         c.QueryParam("project_id"),
		CloudProject:      strings.TrimSpace(c.FormValue("gemini_cloud_project")),
		GeminiAccountType: geminiAccountType,
		CustomConfig:      agent.CustomAuthConfigJSON,
		ConfigRevision:    agent.OAuthConfigRevision,
	}
	oauthFlowsMu.Unlock()

	portForLog := 0
	if u, parseErr := url.Parse(redirectURI); parseErr == nil {
		portForLog = parsePortOrDefault(u, agent.Provider)
	}

	// Build the authorization URL
	var authURLFull string
	if agent.Provider == models.ProviderOpenAICompatible {
		cfg, _ := llmcustomauth.ParseConfig(agent.CustomAuthConfigJSON)
		u, parseErr := url.Parse(authURL)
		if parseErr != nil {
			return echo.NewHTTPError(http.StatusBadRequest, "invalid custom OAuth authorize URL")
		}
		q := u.Query()
		q.Set(cfg.CallbackParameter, redirectURI)
		q.Set("state", state)
		if clientID != "" {
			q.Set("client_id", clientID)
		}
		if scope != "" {
			q.Set("scope", scope)
		}
		if cfg.StandardTokenFields || cfg.PKCE {
			q.Set("response_type", "code")
		}
		if cfg.PKCE {
			q.Set("code_challenge", challenge)
			q.Set("code_challenge_method", "S256")
		}
		for key, value := range cfg.AuthorizationParameters {
			if strings.TrimSpace(key) != "" {
				q.Set(key, value)
			}
		}
		u.RawQuery = q.Encode()
		authURLFull = u.String()
	} else if agent.Provider == models.ProviderGemini {
		authURLFull = geminiclient.AuthorizationURL(clientID, redirectURI, state, challenge, scope)
	} else {
		authURLFull = authURL +
			"?response_type=code" +
			"&client_id=" + url.QueryEscape(clientID) +
			"&redirect_uri=" + url.QueryEscape(redirectURI) +
			"&code_challenge=" + url.QueryEscape(challenge) +
			"&code_challenge_method=S256" +
			"&state=" + url.QueryEscape(state)
		if scope != "" {
			authURLFull += "&scope=" + url.QueryEscape(scope)
		}
	}
	// Anthropic-specific parameter (for Anthropic OAuth, not OpenAI)
	if agent.Provider == models.ProviderAnthropic {
		authURLFull += "&code=true"
	} else if agent.Provider == models.ProviderOpenAI {
		authURLFull += "&id_token_add_organizations=true"
		authURLFull += "&codex_cli_simplified_flow=true"
		authURLFull += "&originator=" + url.QueryEscape(openAIOriginator)
	}

	if setupID != "" || c.Request().Header.Get("Accept") == "application/json" {
		if h.desktopMode {
			if err := openOAuthURL(authURLFull); err != nil {
				return echo.NewHTTPError(http.StatusBadGateway, "failed to open system browser")
			}
		}
		c.Response().Header().Set("Cache-Control", "no-store")
		return c.JSON(http.StatusOK, map[string]any{"session_id": setupID, "authorization_url": authURLFull, "opened": h.desktopMode, "manual_callback": useLocalManualMode, "connection_id": agent.OAuthConnectionID, "revision": fmt.Sprint(agent.OAuthConfigRevision)})
	}

	applog.Infof("[handler] OAuthInitiate redirecting to OAuth for config=%s provider=%s callback=%s port=%d public_callback=%t", id, agent.Provider, redirectURI, portForLog, usePublicCallback)

	if h.desktopMode && c.QueryParam("external") == "1" {
		if err := openOAuthURL(authURLFull); err != nil {
			applog.Infof("[handler] OAuthInitiate external browser open failed: %v", err)
			return echo.NewHTTPError(http.StatusBadGateway, "failed to open system browser")
		}
		return c.HTML(http.StatusOK, fmt.Sprintf(`<html><body>
			<h2>OAuth Opened</h2>
			<p>Your system browser has been opened for OAuth authorization.</p>
			<p>After authorizing, return to this app.</p>
			<p><a href="%s">Return to Models</a></p>
		</body></html>`, htmltemplate.HTMLEscapeString(modelsURL)))
	}

	return c.Redirect(http.StatusTemporaryRedirect, authURLFull)
}

// startOAuthCallbackServer runs a temporary HTTP server that handles the OAuth callback
// on a localhost port. It shuts down after handling one request, when the context expires
// (timeout or cancellation from a new flow for the same config), or on /cancel.
func (h *Handler) startOAuthCallbackServer(ctx context.Context, cancel context.CancelFunc, listener net.Listener, modelsURL string, configID string, callbackPaths ...string) {
	mux := http.NewServeMux()
	srv := &http.Server{Handler: mux}

	// shutdownOnce ensures we only trigger shutdown once regardless of which
	// path fires first (callback, cancel endpoint, or context timeout).
	var shutdownOnce sync.Once
	shutdown := func(reason string) {
		shutdownOnce.Do(func() {
			applog.Infof("[handler] OAuth callback server shutting down config=%s reason=%s", configID, reason)
			cancel()
			srv.Shutdown(context.Background())
		})
	}

	handleCallback := func(w http.ResponseWriter, r *http.Request) {
		h.handleOAuthCallbackResponse(w, r, modelsURL, func() {
			shutdown("callback_handled")
		})
	}

	mux.HandleFunc("/callback", handleCallback)
	// OpenAI/Codex flow uses this callback path.
	mux.HandleFunc("/auth/callback", handleCallback)
	for _, callbackPath := range callbackPaths {
		if callbackPath != "" && callbackPath != "/callback" && callbackPath != "/auth/callback" {
			mux.HandleFunc(callbackPath, handleCallback)
		}
	}
	// Allow replacing an existing pending flow on localhost:1455.
	mux.HandleFunc("/cancel", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "cancelled")
		go shutdown("cancel_endpoint")
	})

	// Wait for context expiry (timeout or cancellation) and shut down the server.
	go func() {
		<-ctx.Done()
		shutdown("context_done")
	}()

	applog.Infof("[handler] OAuth callback server started config=%s addr=%s timeout=%s", configID, listener.Addr().String(), oauthServerTimeout)
	if err := srv.Serve(listener); err != nil && err != http.ErrServerClosed {
		applog.Infof("[handler] OAuth callback server error: %v", err)
	}
	applog.Infof("[handler] OAuth callback server stopped config=%s", configID)
}

// OAuthCallback handles OAuth provider callbacks for both hosted and localhost flows.
// GET /models/oauth/callback
func (h *Handler) OAuthCallback(c echo.Context) error {
	h.handleOAuthCallbackResponse(c.Response().Writer, c.Request(), h.buildAbsoluteURL(c, "/models"), nil)
	return nil
}

// OAuthManualComplete finishes an OAuth flow by accepting a pasted localhost callback URL
// and replaying code/state through the same server-side completion logic.
// POST /models/oauth/manual-complete
func (h *Handler) OAuthManualComplete(c echo.Context) error {
	var req struct {
		CallbackURL string `json:"callback_url"`
	}
	if err := c.Bind(&req); err != nil {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "invalid JSON payload"})
	}
	callbackURL := strings.TrimSpace(req.CallbackURL)
	if callbackURL == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "callback_url is required"})
	}

	u, err := url.Parse(callbackURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "callback_url must be an absolute URL"})
	}

	values := u.Query()
	state := values.Get("state")
	if state == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "callback_url must include code and state"})
	}

	if oauthErr := values.Get("error"); oauthErr != "" {
		if _, ok := takeOAuthFlow(state); !ok {
			return c.JSON(http.StatusBadRequest, map[string]string{"error": "oauth session expired or invalid state"})
		}
		return c.JSON(http.StatusBadRequest, map[string]string{"error": publicOAuthProviderError})
	}

	code := values.Get("code")
	if code == "" {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "callback_url must include code and state"})
	}

	result := h.completeOAuthFlow(state, code)
	if result.Outcome == oauthCompletionInvalidState {
		return c.JSON(http.StatusBadRequest, map[string]string{"error": "oauth session expired or invalid state"})
	}
	if result.Outcome == oauthCompletionExchangeFailed {
		applog.Infof("[handler] OAuthManualComplete exchange/save error: %v", result.Err)
		return c.JSON(http.StatusBadGateway, map[string]string{"error": publicOAuthExchangeError(result.Err)})
	}
	applog.Infof("[handler] OAuthManualComplete success config=%s provider=%s expires=%s", result.Flow.ConfigID, result.Flow.Provider, time.UnixMilli(result.ExpiresAt).Format(time.RFC3339))
	return c.JSON(http.StatusOK, map[string]string{"status": "connected"})
}

func (h *Handler) handleOAuthCallbackResponse(w http.ResponseWriter, r *http.Request, modelsURL string, onDone func()) {
	if onDone != nil {
		defer func() {
			go onDone()
		}()
	}

	state := r.URL.Query().Get("state")
	code := r.URL.Query().Get("code")

	var flow *oauthPendingFlow
	ok := false
	if state != "" && (r.URL.Query().Get("error") != "" || code == "") {
		flow, ok = takeOAuthFlow(state)
		if ok {
			failModelOAuthSetup(flow.SetupID)
			modelsURL = modelsReturnURLFromRequest(r, flow.ProjectID, modelsURL)
		}
	}

	if oauthErr := r.URL.Query().Get("error"); oauthErr != "" {
		if !ok {
			h.renderOAuthCallbackError(w, "Session Expired", "The OAuth session has expired. Please try again.", modelsURL)
			return
		}
		applog.Infof("[handler] OAuthCallback provider rejected authorization provider=%s", flow.Provider)
		h.renderOAuthCallbackError(w, "OAuth Failed", publicOAuthProviderError, modelsURL)
		return
	}

	if state == "" || code == "" {
		h.renderOAuthCallbackError(w, "Invalid Callback", "Missing state or code parameter.", modelsURL)
		return
	}

	result := h.completeOAuthFlow(state, code)
	if result.Flow != nil {
		modelsURL = modelsReturnURLFromRequest(r, result.Flow.ProjectID, modelsURL)
	}
	if result.Outcome == oauthCompletionInvalidState {
		h.renderOAuthCallbackError(w, "Session Expired", "The OAuth session has expired. Please try again.", modelsURL)
		return
	}
	if result.Outcome == oauthCompletionExchangeFailed {
		applog.Infof("[handler] OAuthCallback exchange/save error: %v", result.Err)
		h.renderOAuthCallbackError(w, "Token Exchange Failed", publicOAuthExchangeError(result.Err), modelsURL)
		return
	}

	if result.Flow.SetupID != "" {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><body><h2>Signed in</h2><p>Return to the model setup window to select a model and finish creating it.</p></body></html>`)
		return
	}
	applog.Infof("[handler] OAuthCallback success config=%s provider=%s expires=%s", result.Flow.ConfigID, result.Flow.Provider, time.UnixMilli(result.ExpiresAt).Format(time.RFC3339))
	if h.desktopMode {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprint(w, `<html><body><h2>OAuth Connected</h2><p>OAuth was connected successfully. Return to the OpenVibely desktop app.</p></body></html>`)
		return
	}
	http.Redirect(w, r, modelsURL, http.StatusTemporaryRedirect)
}

func (h *Handler) renderOAuthCallbackError(w http.ResponseWriter, title, message, modelsURL string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	fmt.Fprintf(w, `<html><body><h2>%s</h2><p>%s</p>`, htmltemplate.HTMLEscapeString(title), htmltemplate.HTMLEscapeString(message))
	if h.desktopMode {
		fmt.Fprint(w, `<p>Return to the OpenVibely desktop app to try again.</p>`)
	} else {
		fmt.Fprintf(w, `<p><a href="%s">Return to Models</a></p>`, htmltemplate.HTMLEscapeString(modelsURL))
	}
	fmt.Fprint(w, `</body></html>`)
}

func (h *Handler) completeOAuthFlow(state, code string) oauthCompletionResult {
	flow, ok := takeOAuthFlow(state)
	if !ok {
		return oauthCompletionResult{Outcome: oauthCompletionInvalidState}
	}

	expiresAt, err := h.exchangeOAuthCodeAndSaveTokens(flow, code, state)
	if err != nil {
		failModelOAuthSetup(flow.SetupID)
		return oauthCompletionResult{
			Outcome: oauthCompletionExchangeFailed,
			Flow:    flow,
			Err:     err,
		}
	}

	if flow.SetupID == "" {
		ctx := oauthActorContext(context.Background(), flow.ActorUserID)
		if cfg, err := h.llmConfigRepo.GetByID(ctx, flow.ConfigID); err == nil && cfg != nil && cfg.ProviderConnectionID != "" {
			if p, err := h.llmConfigRepo.GetProviderConnection(ctx, cfg.ProviderConnectionID); err == nil && p != nil {
				h.refreshProviderLater(ctx, *p, true)
			}
		}
	}
	return oauthCompletionResult{
		Outcome:   oauthCompletionSucceeded,
		Flow:      flow,
		ExpiresAt: expiresAt,
	}
}

func (h *Handler) exchangeOAuthCodeAndSaveTokens(flow *oauthPendingFlow, code, state string) (int64, error) {
	return h.exchangeOAuthCodeAndSaveTokensContext(context.Background(), flow, code, state)
}

func (h *Handler) exchangeOAuthCodeAndSaveTokensContext(ctx context.Context, flow *oauthPendingFlow, code, state string) (int64, error) {
	if err := h.requireOAuthActor(ctx, flow.ActorUserID); err != nil {
		return 0, err
	}
	if flow.SetupID != "" {
		if _, err := h.modelOAuthSetupConfig(flow.SetupID, false, models.WithPrincipal(ctx, models.Principal{UserID: flow.ActorUserID})); err != nil {
			return 0, err
		}
	}
	if flow.Provider == models.ProviderOpenAICompatible {
		return h.exchangeCustomOAuthCodeAndSaveTokens(flow, code)
	}
	if flow.Provider == models.ProviderGemini {
		return h.exchangeGeminiOAuthCodeAndSaveTokens(ctx, flow, code)
	}
	tokenBody, contentType := buildTokenExchangeBody(flow, code, state)
	tokenReq, err := http.NewRequestWithContext(ctx, "POST", flow.TokenURL, bytes.NewReader(tokenBody))
	if err != nil {
		return 0, err
	}
	tokenReq.Header.Set("Content-Type", contentType)
	if flow.Provider == models.ProviderAnthropic {
		tokenReq.Header.Set("anthropic-version", anthropicAPIVersion)
	}

	tokenResp, err := httpretry.DoRequest(httpclient.New(httpclient.OAuthTimeout), tokenReq)
	if err != nil {
		return 0, err
	}
	defer tokenResp.Body.Close()

	if tokenResp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(tokenResp.Body, 1<<20))
		return 0, fmt.Errorf("provider returned status %d", tokenResp.StatusCode)
	}

	var tokenResult struct {
		IDToken      string `json:"id_token"`
		AccessToken  string `json:"access_token"`
		RefreshToken string `json:"refresh_token"`
		ExpiresIn    int64  `json:"expires_in"`
	}
	if err := json.NewDecoder(tokenResp.Body).Decode(&tokenResult); err != nil {
		return 0, err
	}
	if strings.TrimSpace(tokenResult.AccessToken) == "" {
		return 0, fmt.Errorf("OAuth token response did not include a usable access token")
	}

	expiresAt := resolveOAuthExpiryAt(tokenResult.ExpiresIn)
	accountID := ""
	profileDisplayName := ""
	principalHash := ""
	if flow.Provider == models.ProviderOpenAI {
		identityCtx, cancelIdentity := context.WithTimeout(ctx, 10*time.Second)
		identity, identityErr := h.resolveConsistentOpenAIOAuthIdentity(identityCtx, tokenResult.IDToken, tokenResult.AccessToken)
		cancelIdentity()
		if identityErr != nil {
			return 0, identityErr
		}
		accountID = identity.AccountID
		profileDisplayName = identity.DisplayName
		principalHash = identity.PrincipalHash
	} else if flow.Provider == models.ProviderAnthropic && h.oauthIdentityResolver != nil {
		profileCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		profile, profileErr := h.oauthIdentityResolver(profileCtx, tokenResult.AccessToken)
		cancel()
		if profileErr != nil {
			applog.Infof("[handler] Anthropic OAuth profile unavailable after authorization")
		} else {
			accountID = profile.AccountID
			profileDisplayName = profile.DisplayName
			principalHash = profile.PrincipalHash
		}
	}

	if err := h.requireOAuthActor(ctx, flow.ActorUserID); err != nil {
		return 0, err
	}
	if flow.SetupID != "" {
		return expiresAt, h.finishModelOAuthSetup(flow.SetupID, tokenResult.AccessToken, tokenResult.RefreshToken, expiresAt, "", accountID, profileDisplayName, principalHash)
	}
	bgCtx := oauthActorContext(context.Background(), flow.ActorUserID)
	var updated bool
	if flow.ConnectionID != "" {
		updated, err = h.llmConfigRepo.ReplaceLinkedOAuthConnectionWithProfileIfRevision(
			bgCtx, flow.ConfigID, flow.ConnectionID, flow.ConfigRevision, flow.Provider,
			tokenResult.AccessToken, tokenResult.RefreshToken, expiresAt, accountID,
			profileDisplayName, principalHash,
		)
	} else {
		updated, err = h.llmConfigRepo.UpdateStandardOAuthConnectionIfRevision(
			bgCtx, flow.ConfigID, flow.ConfigRevision, flow.Provider,
			tokenResult.AccessToken, tokenResult.RefreshToken, expiresAt, accountID,
		)
	}
	if err != nil {
		return 0, err
	}
	if !updated {
		return 0, fmt.Errorf("OAuth configuration changed while authorization was in progress; reconnect using the current configuration")
	}

	h.syncAccountUsage()
	return expiresAt, nil
}

func (h *Handler) exchangeGeminiOAuthCodeAndSaveTokens(ctx context.Context, flow *oauthPendingFlow, code string) (int64, error) {
	tokens, err := geminiclient.ExchangeCode(ctx, geminiclient.OAuthClient{ID: flow.ClientID, Secret: flow.ClientSecret, AccountType: flow.GeminiAccountType}, code, flow.RedirectURI, flow.Verifier)
	if err != nil {
		return 0, err
	}
	if flow.SetupID != "" {

		setModelOAuthSetupProgress(flow.SetupID, "Finishing Google account setup. This can take a minute.")
		go func() {
			if _, err := h.finishGeminiOAuth(context.Background(), flow, tokens); err != nil {
				applog.Infof("[handler] Gemini account setup failed: %v", err)
				failModelOAuthSetupWith(flow.SetupID, "Google account setup failed: "+err.Error())
			}
		}()
		return tokens.ExpiresAt, nil
	}
	return h.finishGeminiOAuth(ctx, flow, tokens)
}

func (h *Handler) finishGeminiOAuth(ctx context.Context, flow *oauthPendingFlow, tokens *geminiclient.Tokens) (int64, error) {
	setupCtx, cancelSetup := context.WithTimeout(ctx, 90*time.Second)
	setup := func(ctx context.Context, token, project string) (string, error) {
		return geminiclient.SetupGoogleAccountWithCredential(ctx, token, project, tokens.RefreshToken)
	}

	project, err := setup(setupCtx, tokens.AccessToken, firstNonEmpty(flow.CloudProject, strings.TrimSpace(os.Getenv("GOOGLE_CLOUD_PROJECT"))))
	cancelSetup()
	if err != nil {
		return 0, err
	}
	infoCtx, cancelInfo := context.WithTimeout(ctx, 10*time.Second)
	user, infoErr := geminiclient.FetchUserInfo(infoCtx, tokens.AccessToken)
	cancelInfo()
	if infoErr != nil {
		applog.Infof("[handler] Gemini OAuth profile unavailable after authorization")
	}
	email, principalHash := user.Email, geminiclient.PrincipalHash(project, user.ID)
	if err := h.requireOAuthActor(ctx, flow.ActorUserID); err != nil {
		return 0, err
	}
	if flow.SetupID != "" {
		return tokens.ExpiresAt, h.finishModelOAuthSetup(flow.SetupID, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt, "", project, email, principalHash)
	}
	bgCtx := oauthActorContext(context.Background(), flow.ActorUserID)
	var updated bool
	if flow.ConnectionID != "" {
		updated, err = h.llmConfigRepo.ReplaceLinkedOAuthConnectionWithProfileIfRevision(
			bgCtx, flow.ConfigID, flow.ConnectionID, flow.ConfigRevision, flow.Provider,
			tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt, project, email, principalHash,
		)
	} else {
		updated, err = h.llmConfigRepo.UpdateStandardOAuthConnectionIfRevision(
			bgCtx, flow.ConfigID, flow.ConfigRevision, flow.Provider,
			tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt, project,
		)
	}
	if err != nil {
		return 0, err
	}
	if !updated {
		return 0, fmt.Errorf("OAuth configuration changed while authorization was in progress; reconnect using the current configuration")
	}
	h.syncAccountUsage()
	return tokens.ExpiresAt, nil
}

func (h *Handler) exchangeCustomOAuthCodeAndSaveTokens(flow *oauthPendingFlow, code string) (int64, error) {
	if err := h.requireOAuthActor(context.Background(), flow.ActorUserID); err != nil {
		return 0, err
	}
	if err := h.ensureCustomOAuthFlowCurrent(context.Background(), flow); err != nil {
		return 0, err
	}
	cfg, err := llmcustomauth.ParseConfig(flow.CustomConfig)
	if err != nil {
		return 0, err
	}
	if err := llmcustomauth.ValidateHeaders(cfg); err != nil {
		return 0, err
	}
	fields := map[string]string{"code": code}
	if cfg.StandardTokenFields || cfg.PKCE {
		fields["grant_type"] = "authorization_code"
		fields["redirect_uri"] = flow.RedirectURI
	}
	if flow.ClientID != "" {
		fields["client_id"] = flow.ClientID
	}
	if flow.ClientSecret != "" {
		fields["client_secret"] = flow.ClientSecret
	}
	if cfg.PKCE {
		fields["code_verifier"] = flow.Verifier
	}
	tokenBody, contentType, err := llmcustomauth.EncodeTokenExchange(cfg, fields)
	if err != nil {
		return 0, err
	}
	req, err := http.NewRequest(http.MethodPost, flow.TokenURL, bytes.NewReader(tokenBody))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", contentType)
	if cfg.UserAgent != "" {
		req.Header.Set("User-Agent", cfg.UserAgent)
	}
	for name, value := range cfg.TokenHeaders {
		if strings.TrimSpace(name) != "" {
			req.Header.Set(name, value)
		}
	}
	if _, err := llmcustomauth.ValidateEndpoint(flow.TokenURL, cfg.AllowPrivateEndpoints); err != nil {
		return 0, fmt.Errorf("invalid custom OAuth token URL: %w", err)
	}
	customHTTPClient := llmcustomauth.NewHTTPClient(httpclient.OAuthTimeout, cfg.AllowPrivateEndpoints)
	if h.managedAccountClient != nil && flow.TokenURL == managedinference.Origin+"/oauth/token" {
		customHTTPClient = h.managedAccountClient
	}
	resp, err := httpretry.DoRequest(customHTTPClient, req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		detail := customOAuthErrorDetail(resp.Body)
		fieldNames := customOAuthFieldNames(fields)
		if detail != "" {
			return 0, fmt.Errorf("custom OAuth token exchange returned %d %s: %s (request fields: %s)", resp.StatusCode, http.StatusText(resp.StatusCode), detail, fieldNames)
		}
		return 0, fmt.Errorf("custom OAuth token exchange returned %d %s (request fields: %s)", resp.StatusCode, http.StatusText(resp.StatusCode), fieldNames)
	}
	tokens, err := llmcustomauth.DecodeTokenResponse(resp.Body, cfg, "")
	if err != nil {
		return 0, err
	}
	customState := llmcustomauth.State{}
	if cfg.ProfileURL != "" {
		if err := h.ensureCustomOAuthFlowCurrent(context.Background(), flow); err != nil {
			return 0, err
		}
		if _, err := llmcustomauth.ValidateEndpoint(cfg.ProfileURL, cfg.AllowPrivateEndpoints); err != nil {
			return 0, fmt.Errorf("invalid custom OAuth profile URL: %w", err)
		}
		profileReq, reqErr := http.NewRequest(http.MethodGet, cfg.ProfileURL, nil)
		if reqErr != nil {
			return 0, reqErr
		}
		if err := llmcustomauth.PrepareRequest(profileReq, nil, cfg, customState, tokens.AccessToken); err != nil {
			return 0, err
		}
		profileResp, reqErr := httpretry.DoRequest(customHTTPClient, profileReq)
		if reqErr != nil {
			return 0, reqErr
		}
		defer profileResp.Body.Close()
		if profileResp.StatusCode < 200 || profileResp.StatusCode >= 300 {
			_, _ = io.Copy(io.Discard, io.LimitReader(profileResp.Body, 1<<20))
			return 0, fmt.Errorf("custom OAuth profile request returned %d %s", profileResp.StatusCode, http.StatusText(profileResp.StatusCode))
		}
		var payload any
		if err := llmcustomauth.DecodeMetadataJSON(profileResp.Body, &payload, "custom OAuth profile"); err != nil {
			return 0, err
		}
		customState = llmcustomauth.ExtractState(payload, cfg)
		if strings.TrimSpace(cfg.ProfileInstancePath) != "" && strings.TrimSpace(customState.InstanceID) == "" {
			return 0, fmt.Errorf("custom OAuth profile did not include required instance metadata at %q", cfg.ProfileInstancePath)
		}
		if strings.TrimSpace(cfg.ProfileTeamPath) != "" && strings.TrimSpace(customState.TeamID) == "" {
			return 0, fmt.Errorf("custom OAuth profile did not include required team metadata at %q", cfg.ProfileTeamPath)
		}
	}
	if err := llmcustomauth.ValidateRequestHeaderValues(cfg, customState, tokens.AccessToken); err != nil {
		return 0, err
	}
	if err := h.requireOAuthActor(context.Background(), flow.ActorUserID); err != nil {
		return 0, err
	}
	if flow.TokenURL == "https://openvibely.ai/oauth/token" && tokens.WorkspacePresent {
		if !llmcustomauth.ValidWorkspace(tokens.Workspace) {
			return 0, fmt.Errorf("invalid hosted workspace destination")
		}
		customState.Workspace = tokens.Workspace
		customState.WorkspaceActor = flow.ActorUserID
	}
	if flow.SetupID != "" {
		return tokens.ExpiresAt, h.finishModelOAuthSetup(flow.SetupID, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt, llmcustomauth.MarshalState(customState), managedOAuthAccountID(flow.TokenURL, tokens.AccountID), managedOAuthAccountID(flow.TokenURL, tokens.AccountEmail), managedPrincipalHash(managedOAuthAccountID(flow.TokenURL, tokens.AccountID)))
	}

	if flow.ConnectionID != "" {
		updated, err := h.llmConfigRepo.ReplaceLinkedOAuthConnectionWithProfileIfRevision(
			oauthActorContext(context.Background(), flow.ActorUserID), flow.ConfigID, flow.ConnectionID, flow.ConfigRevision, flow.Provider,
			tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt, managedOAuthAccountID(flow.TokenURL, tokens.AccountID), managedOAuthAccountID(flow.TokenURL, tokens.AccountEmail), managedPrincipalHash(managedOAuthAccountID(flow.TokenURL, tokens.AccountID)))
		if err != nil {
			return 0, err
		}
		if !updated {
			return 0, fmt.Errorf("OpenVibely connection changed while authorization was in progress; reconnect")
		}
		if tokens.WorkspacePresent && flow.TokenURL == "https://openvibely.ai/oauth/token" {
			ctx := oauthActorContext(context.Background(), flow.ActorUserID)
			current, err := h.llmConfigRepo.GetByID(ctx, flow.ConfigID)
			if err != nil {
				return 0, err
			}
			if current != nil {
				current.CustomAuthStateJSON = llmcustomauth.MarshalState(customState)
				if err := llmcustomauth.PersistWorkspace(ctx, h.llmConfigRepo, *current, tokens); err != nil {
					return 0, err
				}
			}
		}
		h.syncAccountUsage()
		return tokens.ExpiresAt, nil
	}

	updated, err := h.llmConfigRepo.UpdateCustomOAuthConnectionIfRevision(
		oauthActorContext(context.Background(), flow.ActorUserID), flow.ConfigID, flow.ConfigRevision,
		tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt, llmcustomauth.MarshalState(customState),
	)
	if err != nil {
		return 0, err
	}
	if !updated {
		return 0, fmt.Errorf("custom OAuth configuration changed while authorization was in progress; reconnect using the current configuration")
	}
	if accountID := managedOAuthAccountID(flow.TokenURL, tokens.AccountID); accountID != "" {
		updated, err := h.llmConfigRepo.UpdateOAuthAccountIDIfRevision(oauthActorContext(context.Background(), flow.ActorUserID), flow.ConfigID, flow.ConfigRevision, models.ProviderOpenAICompatible, accountID)
		if err != nil {
			return 0, err
		}
		if !updated {
			return 0, fmt.Errorf("OpenVibely connection changed while saving account identity")
		}
	}
	h.syncAccountUsage()
	return tokens.ExpiresAt, nil
}

func customOAuthErrorDetail(body io.Reader) string {
	data, err := io.ReadAll(io.LimitReader(body, 64<<10))
	if err != nil || len(data) == 0 {
		return ""
	}
	var payload map[string]any
	if json.Unmarshal(data, &payload) != nil {
		return ""
	}
	for _, key := range []string{"error_description", "message", "error"} {
		if value, ok := payload[key].(string); ok {
			return sanitizeCustomOAuthErrorDetail(value)
		}
	}
	if detail := customOAuthValidationErrors(payload["errors"]); detail != "" {
		return detail
	}
	switch detail := payload["detail"].(type) {
	case string:
		return sanitizeCustomOAuthErrorDetail(detail)
	case []any:
		messages := make([]string, 0, len(detail))
		for _, item := range detail {
			entry, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if message, ok := entry["msg"].(string); ok {
				messages = append(messages, message)
			}
		}
		return sanitizeCustomOAuthErrorDetail(strings.Join(messages, "; "))
	}
	return ""
}

func customOAuthValidationErrors(raw any) string {
	entries, ok := raw.([]any)
	if !ok {
		return ""
	}
	messages := make([]string, 0, len(entries))
	for _, item := range entries {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		message, _ := entry["message"].(string)
		location, _ := entry["location"].(string)
		if message == "" {
			continue
		}
		if location != "" {
			message = location + ": " + message
		}
		messages = append(messages, message)
	}
	return sanitizeCustomOAuthErrorDetail(strings.Join(messages, "; "))
}

func customOAuthFieldNames(fields map[string]string) string {
	names := make([]string, 0, 6)
	for _, name := range []string{"code", "grant_type", "redirect_uri", "client_id", "client_secret", "code_verifier"} {
		if _, ok := fields[name]; ok {
			names = append(names, name)
		}
	}
	return strings.Join(names, ", ")
}

func sanitizeCustomOAuthErrorDetail(value string) string {
	value = strings.Join(strings.Fields(value), " ")
	const maxLength = 512
	if len(value) > maxLength {
		value = value[:maxLength] + "…"
	}
	return value
}

func publicOAuthExchangeError(err error) string {
	if err == nil {
		return "Could not complete OAuth exchange."
	}
	message := err.Error()
	if strings.HasPrefix(message, "custom OAuth token exchange returned ") {
		return message
	}
	return "Could not complete OAuth exchange."
}

func (h *Handler) ensureCustomOAuthFlowCurrent(ctx context.Context, flow *oauthPendingFlow) error {
	if flow == nil {
		return fmt.Errorf("custom OAuth authorization flow is missing")
	}
	if flow.SetupID != "" {
		_, err := h.modelOAuthSetupConfig(flow.SetupID, false, models.WithPrincipal(ctx, models.Principal{UserID: flow.ActorUserID}))
		return err
	}

	current, err := h.llmConfigRepo.GetByID(ctx, flow.ConfigID)
	if err != nil {
		return err
	}
	if current == nil || current.Provider != models.ProviderOpenAICompatible ||
		current.AuthMethod != models.AuthMethodOAuth ||
		current.OAuthConfigRevision != flow.ConfigRevision || current.OAuthConnectionID != flow.ConnectionID {
		return fmt.Errorf("custom OAuth configuration changed while authorization was in progress; reconnect using the current configuration")
	}
	return nil
}

func takeOAuthFlow(state string) (*oauthPendingFlow, bool) {
	oauthFlowsMu.Lock()
	defer oauthFlowsMu.Unlock()
	flow, ok := oauthFlows[state]
	if ok {
		delete(oauthFlows, state)
	}
	if !ok || oauthFlowExpired(flow, time.Now()) {
		return nil, false
	}
	return flow, true
}

func oauthFlowExpired(flow *oauthPendingFlow, now time.Time) bool {
	return flow == nil || flow.CreatedAt.IsZero() || now.Sub(flow.CreatedAt) > oauthFlowLifetime
}

// OAuthStatus returns the OAuth status for a model config.
// GET /models/:id/oauth/status
func (h *Handler) OAuthStatus(c echo.Context) error {
	id := c.Param("id")
	agent, err := h.llmConfigRepo.GetByID(c.Request().Context(), id)
	if err != nil {
		return err
	}
	if agent == nil {
		return echo.NewHTTPError(http.StatusNotFound, "model not found")
	}

	status := "not_configured"
	if agent.IsOAuth() {
		if agent.HasValidOAuthToken() {
			status = "connected"
		} else if agent.OAuthAccessToken != "" {
			status = "expired"
		} else {
			status = "not_connected"
		}
	}

	c.Response().Header().Set("Cache-Control", "no-store")
	return c.JSON(http.StatusOK, map[string]string{
		"connection_id": agent.OAuthConnectionID,
		"revision":      fmt.Sprint(agent.OAuthConfigRevision),
		"status":        status,
	})
}

func (h *Handler) resolveConsistentOpenAIOAuthIdentity(ctx context.Context, idToken, accessToken string) (service.OpenAIOAuthIdentity, error) {
	if h.openAIIdentityResolver == nil {
		return service.OpenAIOAuthIdentity{}, nil
	}
	resolve := func(token string) (service.OpenAIOAuthIdentity, bool) {
		if strings.TrimSpace(token) == "" {
			return service.OpenAIOAuthIdentity{}, false
		}
		identity, err := h.openAIIdentityResolver(ctx, token)
		return identity, err == nil && identity.PrincipalHash != ""
	}
	idIdentity, idOK := resolve(idToken)
	accessIdentity, accessOK := resolve(accessToken)
	if idOK && accessOK && idIdentity.PrincipalHash != accessIdentity.PrincipalHash {
		return service.OpenAIOAuthIdentity{}, fmt.Errorf("OpenAI OAuth identity claims were inconsistent")
	}
	if idOK {
		if idIdentity.DisplayName == "" && accessOK {
			idIdentity.DisplayName = accessIdentity.DisplayName
		}
		return idIdentity, nil
	}
	if accessOK {
		return accessIdentity, nil
	}
	return service.OpenAIOAuthIdentity{}, nil
}

// buildTokenExchangeBody constructs the token exchange request body and content type.
// Anthropic expects JSON; OpenAI (Codex-compatible) expects application/x-www-form-urlencoded.
func buildTokenExchangeBody(flow *oauthPendingFlow, code, state string) ([]byte, string) {
	if flow.Provider == models.ProviderOpenAI {
		values := url.Values{}
		values.Set("grant_type", "authorization_code")
		values.Set("code", code)
		values.Set("redirect_uri", flow.RedirectURI)
		values.Set("client_id", flow.ClientID)
		values.Set("code_verifier", flow.Verifier)
		// Optional for backwards compatibility with custom OpenAI OAuth apps.
		if flow.ClientSecret != "" {
			values.Set("client_secret", flow.ClientSecret)
		}
		return []byte(values.Encode()), "application/x-www-form-urlencoded"
	}

	body := map[string]any{
		"grant_type":    "authorization_code",
		"client_id":     flow.ClientID,
		"code":          code,
		"redirect_uri":  flow.RedirectURI,
		"code_verifier": flow.Verifier,
		"state":         state,
	}
	if flow.ClientSecret != "" {
		body["client_secret"] = flow.ClientSecret
	}
	data, _ := json.Marshal(body)
	return data, "application/json"
}

func generatePKCE() (verifier, challenge string, err error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", "", err
	}
	verifier = base64.RawURLEncoding.EncodeToString(b)
	h := sha256.Sum256([]byte(verifier))
	challenge = base64.RawURLEncoding.EncodeToString(h[:])
	return verifier, challenge, nil
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func normalizeCustomOAuthLocalCallback(cfg llmcustomauth.Config) (string, string, error) {
	host := strings.ToLower(strings.TrimSpace(cfg.LocalCallbackHost))
	if host == "" {
		host = "localhost"
	}
	if host != "localhost" && host != "127.0.0.1" {
		return "", "", fmt.Errorf("local callback host must be localhost or 127.0.0.1")
	}

	path := strings.TrimSpace(cfg.LocalCallbackPath)
	if path == "" {
		path = "/callback"
	}
	parsed, err := url.Parse(path)
	if err != nil || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") ||
		parsed.IsAbs() || parsed.Host != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", "", fmt.Errorf("local callback path must be an absolute path without a query or fragment")
	}
	if path == "/" {
		return "", "", fmt.Errorf("local callback path must not be the server root")
	}
	for _, char := range path {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') ||
			(char >= '0' && char <= '9') || strings.ContainsRune("/-._~", char) {
			continue
		}
		return "", "", fmt.Errorf("local callback path contains unsupported characters")
	}
	return host, path, nil
}

func resolveOAuthRedirectMode() string {
	mode := strings.ToLower(strings.TrimSpace(os.Getenv("OAUTH_REDIRECT_MODE")))
	switch mode {
	case "", oauthRedirectModeAuto:
		return oauthRedirectModeAuto
	case oauthRedirectModeHosted:
		return oauthRedirectModeHosted
	case oauthRedirectModeLocalhostManual:
		return oauthRedirectModeLocalhostManual
	default:
		applog.Infof("[handler] invalid OAUTH_REDIRECT_MODE=%q; defaulting to %s", mode, oauthRedirectModeAuto)
		return oauthRedirectModeAuto
	}
}

func shouldUsePublicOAuthCallback(redirectMode, publicBaseURL string) bool {
	if redirectMode == oauthRedirectModeLocalhostManual {
		return false
	}
	return publicBaseURL != ""
}

func isLocalManualOAuthMode(redirectMode string) bool {
	return redirectMode == oauthRedirectModeLocalhostManual
}

func resolveOAuthExpiryAt(expiresInSeconds int64) int64 {
	if expiresInSeconds > 0 {
		return time.Now().UnixMilli() + expiresInSeconds*1000
	}
	// Some providers may omit expires_in; keep token usable for connection status.
	const fallbackLifetime = 24 * time.Hour
	return time.Now().Add(fallbackLifetime).UnixMilli()
}

func startOAuthCallbackListener(provider models.LLMProvider) (net.Listener, error) {
	if provider != models.ProviderOpenAI {
		return net.Listen("tcp", "127.0.0.1:0")
	}

	addr := fmt.Sprintf("127.0.0.1:%d", openAIOAuthPort)
	listener, err := net.Listen("tcp", addr)
	if err == nil {
		return listener, nil
	}
	// OpenAI/Codex flow uses a fixed port. If it is occupied, try to cancel
	// the previous local login server and retry.
	if !errors.Is(err, syscall.EADDRINUSE) {
		return nil, err
	}
	_ = cancelOpenAIOAuthCallbackServer()
	for attempt := 0; attempt < 10; attempt++ {
		time.Sleep(200 * time.Millisecond)
		listener, err = net.Listen("tcp", addr)
		if err == nil {
			return listener, nil
		}
	}
	return nil, err
}

// shutdownPreviousOAuthServer cancels any running callback server for the given
// config ID. This prevents orphaned servers when the user re-initiates OAuth.
func shutdownPreviousOAuthServer(configID string) {
	oauthServersMu.Lock()
	prev, ok := oauthServers[configID]
	if ok {
		delete(oauthServers, configID)
	}
	oauthServersMu.Unlock()
	if ok {
		applog.Infof("[handler] Cancelling previous OAuth callback server for config=%s", configID)
		prev.Cancel()
	}
}

// untrackOAuthServer removes the server from tracking if the serverID
// still matches (i.e., it hasn't been replaced by a newer flow).
func untrackOAuthServer(configID, serverID string) {
	oauthServersMu.Lock()
	defer oauthServersMu.Unlock()
	if entry, ok := oauthServers[configID]; ok {
		// Only remove if the serverID matches — a newer flow may have replaced us.
		if entry.ServerID == serverID {
			delete(oauthServers, configID)
		}
	}
}

func cancelOpenAIOAuthCallbackServer() error {
	client := httpclient.New(httpclient.LocalOAuthProbeTimeout)
	resp, err := client.Get(fmt.Sprintf("http://127.0.0.1:%d/cancel", openAIOAuthPort))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return nil
}

func parsePortOrDefault(u *url.URL, provider models.LLMProvider) int {
	if u == nil {
		if provider == models.ProviderOpenAI {
			return openAIOAuthPort
		}
		return 80
	}
	if p := u.Port(); p != "" {
		if parsed, err := net.LookupPort("tcp", p); err == nil {
			return parsed
		}
	}
	if u.Scheme == "https" {
		return 443
	}
	return 80
}

func managedPrincipalHash(accountID string) string {
	accountID = strings.TrimSpace(accountID)
	if accountID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("openvibely\x00" + accountID))
	return hex.EncodeToString(sum[:])
}

func managedOAuthAccountID(tokenURL, accountID string) string {
	if tokenURL == managedinference.Origin+"/oauth/token" {
		return accountID
	}
	return ""
}
