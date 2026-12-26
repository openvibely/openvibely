package handler

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service/authz"
	geminiclient "github.com/openvibely/openvibely/pkg/gemini_client"
)

// Setup sessions hold credentials in memory until the user creates a complete
// model configuration. The random capability is never sent to the OAuth provider.
type modelOAuthSetup struct {
	actorUserID string
	actorOrgID  string
	owner       *Handler
	targetID    string
	config      models.LLMConfig
	expires     time.Time
	failure     string
	progress    string
	preview     []models.DiscoveredModel
}

var modelOAuthSetups = struct {
	sync.Mutex
	sessions map[string]*modelOAuthSetup
}{sessions: make(map[string]*modelOAuthSetup)}

type modelOAuthSetupContextKey struct{}

const modelOAuthSetupHeader = "X-Model-OAuth-Setup"

func (h *Handler) modelOAuthSetupConfig(key string, connected bool, contexts ...context.Context) (*models.LLMConfig, error) {
	modelOAuthSetups.Lock()
	defer modelOAuthSetups.Unlock()
	session := modelOAuthSetups.sessions[key]
	if session == nil || session.owner != h || time.Now().After(session.expires) {
		return nil, echo.NewHTTPError(http.StatusBadRequest, "Sign-in session expired. Connect OAuth again.")
	}
	if h.projectAccessSvc != nil {
		if len(contexts) != 1 {
			return nil, authz.ErrDenied
		}
		ctx := h.projectRuntimePrincipalContext(contexts[0])
		actor, ok := models.PrincipalFromContext(ctx)
		if !ok || actor.UserID == "" || actor.UserID != session.actorUserID || actor.OrgID != session.actorOrgID {
			return nil, authz.ErrDenied
		}
		if err := h.requireOAuthActor(ctx, session.actorUserID); err != nil {
			return nil, err
		}
	}
	if connected && session.failure != "" {
		return nil, echo.NewHTTPError(http.StatusBadRequest, session.failure)
	}
	if connected && session.config.OAuthAccessToken == "" {
		return nil, echo.NewHTTPError(http.StatusConflict, "Complete OAuth sign-in first.")
	}
	config := session.config
	if config.PendingOAuthConnection != nil {
		draft := *config.PendingOAuthConnection
		config.PendingOAuthConnection = &draft
	}
	return &config, nil
}

func (h *Handler) BeginModelOAuthSetup(c echo.Context) error {
	actorCtx := h.projectRuntimePrincipalContext(c.Request().Context())
	actor, _ := models.PrincipalFromContext(actorCtx)
	if err := h.requireOAuthActor(actorCtx, actor.UserID); err != nil {
		return projectAccessHTTPError(err)
	}

	c.Request().Body = http.MaxBytesReader(c.Response(), c.Request().Body, 1<<20)
	var providerConfig *models.LLMConfig
	if id := strings.TrimSpace(c.FormValue("provider_connection_id")); id != "" {
		p, err := h.llmConfigRepo.GetProviderConnection(c.Request().Context(), id)
		if err != nil {
			return err
		}
		if p == nil {
			return echo.NewHTTPError(http.StatusNotFound, "Provider not found")
		}
		providerConfig, err = h.llmConfigRepo.GetByID(c.Request().Context(), p.ConfigID)
		if err != nil {
			return err
		}
		if providerConfig == nil {
			return echo.NewHTTPError(http.StatusNotFound, "Provider not found")
		}
		// Direct reconnect has no account-type selector. Recover the saved type
		// before the temporary setup clears credentials; explicit choices win.
		if providerConfig.Provider == models.ProviderGemini && c.FormValue("gemini_account_type") == "" {
			accountType, err := h.savedGeminiAccountType(c.Request().Context(), providerConfig)
			if err != nil {
				return err
			}
			c.Request().Form.Set("gemini_account_type", accountType)
		}
	}
	provider, auth := resolveFormProviderAndAuth(c)
	if providerConfig != nil {
		provider, auth = providerConfig.Provider, providerConfig.AuthMethod
		if c.FormValue("auth_method") == "oauth" && (provider == models.ProviderOpenAI || provider == models.ProviderAnthropic || provider == models.ProviderGemini) {
			auth = models.AuthMethodOAuth
		}
	}
	if providerConfig == nil && provider == models.ProviderOpenAICompatible && c.FormValue("preset_slug") != "openvibely" {
		auth = models.AuthMethod(c.FormValue("custom_auth_method"))
	}
	if auth != models.AuthMethodOAuth || (provider != models.ProviderOpenAI && provider != models.ProviderAnthropic && provider != models.ProviderGemini && provider != models.ProviderOpenAICompatible) {
		return echo.NewHTTPError(http.StatusBadRequest, "Select an OAuth provider first.")
	}
	config := &models.LLMConfig{Provider: provider, AuthMethod: auth}
	mode := modelFormCreate
	targetID := strings.TrimSpace(c.FormValue("model_config_id"))
	if providerConfig != nil {
		targetID = providerConfig.ID
		*config = *providerConfig
		config.AuthMethod = auth
		clearOAuthCredentials(config)
		config.ID = ""
		config.OAuthConnectionID = ""
		mode = modelFormUpdate
	} else if targetID != "" {
		saved, err := h.llmConfigRepo.GetByID(c.Request().Context(), targetID)
		if err != nil {
			return err
		}
		if saved == nil {
			return echo.NewHTTPError(http.StatusNotFound, "Model not found")
		}
		if saved.Provider == provider && saved.AuthMethod == models.AuthMethodOAuth {
			*config = *saved
			clearOAuthCredentials(config)
			config.ID = ""
			config.OAuthConnectionID = ""
			mode = modelFormUpdate
		}
	}
	if providerConfig == nil {
		applyModelOAuthForm(c, config, mode)
	}
	if providerConfig == nil && provider == models.ProviderOpenAICompatible {
		if err := applyOpenAICompatibleForm(c, config); err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, err.Error())
		}
		if config.PresetSlug != "custom" && config.PresetSlug != "openvibely" {
			return echo.NewHTTPError(http.StatusBadRequest, "This sign-in is for custom OAuth endpoints.")
		}
	}
	if config.IsManagedGuest() {
		configureManagedInference(config)
	}
	if config.SupportsSharedOAuth() {
		revisions, err := h.llmConfigRepo.OAuthConnectionSnapshots(c.Request().Context(), provider)
		if err != nil {
			return err
		}
		draft := &models.PendingModelOAuth{OAuthConnection: models.OAuthConnection{Provider: provider}, ObservedCredentials: revisions}
		selected := strings.TrimSpace(c.FormValue("oauth_connection_id"))
		if providerConfig != nil {
			selected = providerConfig.OAuthConnectionID
		}
		if selected != "" && selected != "new" {
			connection, err := h.llmConfigRepo.GetOAuthConnectionByID(c.Request().Context(), selected)
			if err != nil {
				return err
			}
			if connection == nil || connection.Provider != provider {
				return echo.NewHTTPError(http.StatusBadRequest, "Select an account for this provider.")
			}
			draft.ID, draft.Revision = connection.ID, connection.Revision
		}
		config.PendingOAuthConnection = draft
		if providerConfig != nil {
			config.OAuthConnectionID = draft.ID
		}
	}
	keyBytes := make([]byte, 32)
	if _, err := rand.Read(keyBytes); err != nil {
		return err
	}
	key := base64.RawURLEncoding.EncodeToString(keyBytes)
	modelOAuthSetups.Lock()
	modelOAuthSetups.sessions[key] = &modelOAuthSetup{actorUserID: actor.UserID, actorOrgID: actor.OrgID, owner: h, targetID: targetID, config: *config, expires: time.Now().Add(oauthFlowLifetime)}
	modelOAuthSetups.Unlock()
	time.AfterFunc(oauthFlowLifetime, func() { removeModelOAuthSetup(key) })
	if err := h.initiateOAuthForConfig(c, config, key); err != nil {
		removeModelOAuthSetup(key)
		return err
	}
	return nil
}

func removeModelOAuthSetup(key string) {
	modelOAuthSetups.Lock()
	delete(modelOAuthSetups.sessions, key)
	modelOAuthSetups.Unlock()
	shutdownPreviousOAuthServer(key)
}

func (h *Handler) ModelOAuthSetupStatus(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	config, err := h.modelOAuthSetupConfig(c.Request().Header.Get(modelOAuthSetupHeader), false, c.Request().Context())
	if err != nil {
		return err
	}
	modelOAuthSetups.Lock()
	session := modelOAuthSetups.sessions[c.Request().Header.Get(modelOAuthSetupHeader)]
	failure, progress := "", ""
	if session != nil {
		failure, progress = session.failure, session.progress
	}
	modelOAuthSetups.Unlock()
	if failure != "" {
		return echo.NewHTTPError(http.StatusBadRequest, failure)
	}
	return c.JSON(http.StatusOK, map[string]any{"connected": config.OAuthAccessToken != "", "progress": progress})
}

func (h *Handler) attachModelOAuthSetup(c echo.Context, config *models.LLMConfig) (string, error) {
	return h.attachModelOAuthSetupOnOwner(c.Request().Context(), c, config)
}

func (h *Handler) attachModelOAuthSetupOnOwner(ctx context.Context, c ownerForm, config *models.LLMConfig) (string, error) {
	key := strings.TrimSpace(c.FormValue("oauth_setup_session"))
	if key == "" {
		return "", nil
	}
	signedIn, err := h.modelOAuthSetupConfig(key, true, ctx)
	if err != nil {
		return "", err
	}
	modelOAuthSetups.Lock()
	session := modelOAuthSetups.sessions[key]
	matchesTarget := session != nil && session.targetID == config.ID
	modelOAuthSetups.Unlock()
	if !matchesTarget {
		return "", echo.NewHTTPError(http.StatusConflict, "Sign-in belongs to a different model configuration.")
	}
	if config.Provider != signedIn.Provider || config.AuthMethod != models.AuthMethodOAuth ||
		oauthSecurityConfigChanged(*signedIn, *config) || signedIn.ExtraHeadersJSON != config.ExtraHeadersJSON {
		return "", echo.NewHTTPError(http.StatusConflict, "Connection settings changed. Connect OAuth again before saving the model.")
	}
	if config.SupportsSharedOAuth() {
		draft := signedIn.PendingOAuthConnection
		if draft == nil || draft.ID != config.OAuthConnectionID {
			return "", echo.NewHTTPError(http.StatusConflict, "Account selection changed. Connect OAuth again.")
		}
		copy := *draft
		config.PendingOAuthConnection = &copy
		config.OAuthConfigRevision = draft.Revision
	}
	config.OAuthAccountID = signedIn.OAuthAccountID
	config.OAuthAccessToken = signedIn.OAuthAccessToken
	config.OAuthRefreshToken = signedIn.OAuthRefreshToken
	config.OAuthExpiresAt = signedIn.OAuthExpiresAt
	config.CustomAuthStateJSON = signedIn.CustomAuthStateJSON
	config.OAuthNeedsReauth = false
	return key, nil
}

func (h *Handler) finishModelOAuthSetup(key, access, refresh string, expires int64, state string, identity ...string) error {
	modelOAuthSetups.Lock()
	defer modelOAuthSetups.Unlock()
	session := modelOAuthSetups.sessions[key]
	if session == nil || session.owner != h || time.Now().After(session.expires) {
		return fmt.Errorf("sign-in session expired; connect OAuth again")
	}
	if err := h.requireOAuthActor(models.WithPrincipal(context.Background(), models.Principal{UserID: session.actorUserID, OrgID: session.actorOrgID}), session.actorUserID); err != nil {
		return err
	}
	session.progress = ""
	session.preview = nil
	session.config.OAuthAccessToken = access
	session.config.OAuthRefreshToken = refresh
	session.config.OAuthExpiresAt = expires
	session.config.CustomAuthStateJSON = state
	if len(identity) > 0 {
		session.config.OAuthAccountID = identity[0]
	}
	if draft := session.config.PendingOAuthConnection; draft != nil {
		draft.AccessToken, draft.RefreshToken, draft.ExpiresAt = access, refresh, expires
		draft.AccountID = session.config.OAuthAccountID
		if len(identity) == 3 {
			draft.ProviderDisplayName, draft.PrincipalHash = identity[1], identity[2]
		}
	}
	return nil
}

func (h *Handler) CancelModelOAuthSetup(c echo.Context) error {
	key := c.Request().Header.Get(modelOAuthSetupHeader)
	if _, err := h.modelOAuthSetupConfig(key, false, c.Request().Context()); err != nil {
		return err
	}
	removeModelOAuthSetup(key)
	return c.NoContent(http.StatusNoContent)
}

func failModelOAuthSetup(key string) {
	failModelOAuthSetupWith(key, "Sign-in failed or was cancelled. Connect OAuth again.")
}

func failModelOAuthSetupWith(key, message string) {
	if key == "" {
		return
	}
	modelOAuthSetups.Lock()
	defer modelOAuthSetups.Unlock()
	if session := modelOAuthSetups.sessions[key]; session != nil {
		session.failure, session.progress = message, ""
	}
}

func setModelOAuthSetupProgress(key, message string) {
	modelOAuthSetups.Lock()
	defer modelOAuthSetups.Unlock()
	if session := modelOAuthSetups.sessions[key]; session != nil {
		session.progress = message
	}
}

func (h *Handler) savedGeminiAccountType(ctx context.Context, cfg *models.LLMConfig) (string, error) {
	switch geminiclient.OAuthAuthMethod(cfg.OAuthRefreshToken) {
	case "gcp":
		return "business", nil
	case "consumer":
		return "personal", nil
	}
	if cfg.OAuthConnectionID != "" {
		connection, err := h.llmConfigRepo.GetOAuthConnectionByID(ctx, cfg.OAuthConnectionID)
		if err != nil {
			return "", err
		}
		if connection != nil && connection.AccountType == "business" {
			return "business", nil
		}
	}
	return "personal", nil
}
