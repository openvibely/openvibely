package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"

	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
)

func configureManagedInference(agent *models.LLMConfig) {
	managedinference.Configure(agent)
}

// ManagedInferenceAccount returns account metadata using server-held credentials.
func (h *Handler) ManagedInferenceAccount(c echo.Context) error {
	ctx := h.projectRuntimePrincipalContext(c.Request().Context())
	actor, _ := models.PrincipalFromContext(ctx)
	if err := h.requireOAuthActor(ctx, actor.UserID); err != nil {
		return projectAccessHTTPError(err)
	}
	_, token := managedinference.WorkspaceCredential()
	hosted := token != ""
	var agent *models.LLMConfig
	var err error
	if !hosted {
		if key := c.Request().Header.Get(modelOAuthSetupHeader); key != "" {
			agent, err = h.modelOAuthSetupConfig(key, true, ctx)
		} else if id := c.QueryParam("oauth_connection_id"); id != "" {
			agent, err = h.managedModelForConnection(ctx, id)
		} else if id := c.QueryParam("config_id"); id != "" {
			agent, err = h.llmConfigRepo.GetByID(ctx, id)
		}
		if err != nil {
			return err
		}
		if agent == nil {
			return c.JSON(200, map[string]any{"hosted": false, "connected": false})
		}
		if agent.PresetSlug != "openvibely" || agent.BaseURL != managedinference.Origin+"/inference/v1" {
			return echo.NewHTTPError(400, "Select an OpenVibely model.")
		}
	}
	account, err := h.managedInferenceBalance(ctx, agent)
	if err != nil {
		return err
	}
	account["hosted"], account["connected"] = hosted, true
	return c.JSON(200, account)
}

// Shared by the model settings page and the account usage scheduler.
func (h *Handler) managedInferenceBalance(ctx context.Context, agent *models.LLMConfig) (map[string]any, error) {
	return h.managedInferenceBalanceWithClient(ctx, agent, llmcustomauth.NewHTTPClient(10*time.Second, false))
}

func (h *Handler) managedInferenceBalanceWithClient(ctx context.Context, agent *models.LLMConfig, client *http.Client) (map[string]any, error) {
	if agent != nil && agent.IsManagedGuest() {
		return map[string]any{"guest": true, "connected": true}, nil
	}
	origin, token := managedinference.WorkspaceCredential()
	workspace := token != ""
	if !workspace {
		origin = managedinference.Origin
		if agent == nil || agent.PresetSlug != "openvibely" || agent.Provider != models.ProviderOpenAICompatible || agent.AuthMethod != models.AuthMethodOAuth || agent.BaseURL != origin+"/inference/v1" {
			return nil, fmt.Errorf("OpenVibely account is not connected")
		}
		if agent.OAuthNeedsReauth {
			return nil, llmcustomauth.ErrReauthenticationRequired
		}
		token = agent.OAuthAccessToken
	}
	if !workspace && agent.ID != "" && agent.OAuthExpiresAt > 0 && agent.OAuthExpiresAt <= time.Now().Add(time.Minute).UnixMilli() {
		if err := h.refreshCustomCompatibleOAuth(ctx, agent, client, token); err != nil {
			return nil, err
		}
		token = agent.OAuthAccessToken
	}
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, "GET", origin+"/inference/v1/balance", nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := client.Do(req)
		if err != nil {
			return nil, echo.NewHTTPError(502, "Unable to load model credit.")
		}
		if resp.StatusCode == 401 && attempt == 0 && !workspace && agent.ID != "" {
			resp.Body.Close()
			if err := h.refreshCustomCompatibleOAuth(ctx, agent, client, token); err != nil {
				return nil, err
			}
			token = agent.OAuthAccessToken
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			return nil, echo.NewHTTPError(resp.StatusCode, "Unable to load model credit. Check your subscription or reconnect.")
		}
		var account map[string]any
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&account); err != nil {
			return nil, err
		}
		if account == nil {
			return nil, fmt.Errorf("invalid model credit response")
		}
		if !workspace {
			accountID, _ := account["account_id"].(string)
			if err := h.saveManagedAccountID(ctx, agent, accountID); err != nil {
				return nil, err
			}
			email, _ := account["account_email"].(string)
			if err := h.saveManagedAccountEmail(ctx, agent, email); err != nil {
				return nil, err
			}
		}
		account["billing_url"] = origin + "/billing/inference"
		account["base_url"] = origin + "/inference/v1"
		return account, nil
	}
	return nil, echo.NewHTTPError(502, "Unable to load model credit.")
}
func (h *Handler) managedAccountUsage(ctx context.Context, cfg models.LLMConfig) (*models.AccountUsageResult, error) {
	if cfg.IsManagedGuest() {
		status := "Free guest access"
		if cfg.OAuthNeedsReauth {
			status = "Guest access revoked. Sign in to continue."
		} else if p, err := h.llmConfigRepo.GetProviderConnection(ctx, cfg.ProviderConnectionID); err != nil {
			return nil, err
		} else if p != nil && p.LastError != "" {
			status = p.LastError
		}
		return &models.AccountUsageResult{Provider: "openvibely", Guest: true, GuestProviderID: cfg.ProviderConnectionID, GuestStatus: status, AccountDisplayName: "Free guest", PlanType: "Free guest", FetchedAt: time.Now()}, nil
	}
	raw, err := h.managedInferenceBalance(ctx, &cfg)
	if err != nil {
		return nil, err
	}
	return service.ParseManagedAccountUsage(raw)
}

// Persist identity only for the credential generation that supplied it.
func (h *Handler) saveManagedAccountID(ctx context.Context, agent *models.LLMConfig, accountID string) error {
	if agent == nil || agent.PresetSlug != "openvibely" || agent.AuthMethod != models.AuthMethodOAuth || accountID == "" {
		return nil
	}
	if agent.ID != "" {
		var updated bool
		var err error
		if agent.OAuthConnectionID != "" {
			updated, err = h.llmConfigRepo.UpdateLinkedOAuthConnectionAccountIDIfRevision(ctx, agent.ID, agent.OAuthConnectionID, agent.OAuthConfigRevision, models.ProviderOpenAICompatible, accountID)
		} else {
			updated, err = h.llmConfigRepo.UpdateOAuthAccountIDIfRevision(ctx, agent.ID, agent.OAuthConfigRevision, models.ProviderOpenAICompatible, accountID)
		}
		if err != nil {
			return err
		}
		if !updated {
			return fmt.Errorf("OpenVibely connection changed while loading account identity")
		}
	}
	agent.OAuthAccountID = accountID
	return nil
}

func (h *Handler) saveManagedAccountEmail(ctx context.Context, agent *models.LLMConfig, email string) error {
	email = strings.TrimSpace(email)
	if agent == nil || agent.PresetSlug != "openvibely" || agent.AuthMethod != models.AuthMethodOAuth || agent.ID == "" || agent.OAuthConnectionID == "" {
		return nil
	}
	principal := managedPrincipalHash(agent.OAuthAccountID)
	if principal == "" {
		return nil
	}
	connection, err := h.llmConfigRepo.GetOAuthConnectionByID(ctx, agent.OAuthConnectionID)
	if err != nil || connection == nil {
		return err
	}
	if email == "" {
		email = connection.ProviderDisplayName
	}
	if email == connection.ProviderDisplayName && connection.PrincipalHash == principal && connection.PrincipalVerified {
		agent.OAuthProviderDisplayName = email
		return nil
	}
	updated, err := h.llmConfigRepo.UpdateLinkedOAuthConnectionProfileIfRevision(ctx, agent.ID, agent.OAuthConnectionID, agent.OAuthConfigRevision, models.ProviderOpenAICompatible, agent.OAuthAccountID, email, principal)
	if err != nil {
		return err
	}
	if !updated {
		return fmt.Errorf("OpenVibely connection changed while loading account identity")
	}
	agent.OAuthProviderDisplayName = email
	return nil
}

// Resolve a selected shared account through a saved model so refresh retains
// its credential owner and revision guards.
func (h *Handler) managedModelForConnection(ctx context.Context, id string) (*models.LLMConfig, error) {
	connection, err := h.llmConfigRepo.GetOAuthConnectionByID(ctx, id)
	if err != nil {
		return nil, err
	}
	if connection == nil || connection.Provider != models.ProviderOpenAICompatible {
		return nil, echo.NewHTTPError(400, "Select an OpenVibely account.")
	}
	configs, err := h.llmConfigRepo.List(ctx)
	if err != nil {
		return nil, err
	}
	for _, cfg := range configs {
		if cfg.OAuthConnectionID == id && cfg.SupportsSharedOAuth() && cfg.AuthMethod == models.AuthMethodOAuth {
			return &cfg, nil
		}
	}
	cfg := &models.LLMConfig{Provider: models.ProviderOpenAICompatible}
	configureManagedInference(cfg)
	cfg.OAuthConnectionID, cfg.OAuthConfigRevision = connection.ID, connection.Revision
	cfg.OAuthAccessToken, cfg.OAuthRefreshToken, cfg.OAuthExpiresAt = connection.AccessToken, connection.RefreshToken, connection.ExpiresAt
	cfg.OAuthAccountID = connection.AccountID
	cfg.OAuthNeedsReauth = connection.NeedsReauth
	return cfg, nil
}
