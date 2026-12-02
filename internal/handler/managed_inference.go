package handler

import (
	"encoding/json"
	"io"
	"net/http"
	"time"

	"github.com/labstack/echo/v4"

	llmcustomauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
)

// Managed endpoints and credentials are configured by OV, never by browser input.
func configureManagedInference(agent *models.LLMConfig) {
	agent.PresetSlug = "openvibely"
	agent.AuthMethod = models.AuthMethodOAuth
	agent.BaseURL = "https://openvibely.ai/inference/v1"
	agent.ModelsURL = agent.BaseURL + "/models"
	agent.Transport = "chat_completions"
	agent.OAuthAuthorizeURL = "https://openvibely.ai/oauth/authorize"
	agent.OAuthTokenURL = "https://openvibely.ai/oauth/token"
	agent.OAuthClientID = "openvibely"
	agent.OAuthClientSecret = ""
	agent.OAuthScopes = "inference"
	agent.APIKey = ""
	agent.AuthHeaderName = ""
	agent.AuthHeaderValuePrefix = ""
	agent.ExtraHeadersJSON = ""
	agent.ExtraBodyJSON = ""
	agent.CustomAuthConfigJSON = llmcustomauth.MarshalConfig(llmcustomauth.Config{
		Enabled: true, PKCE: true, StandardTokenFields: true,
		TokenRequestFormat: "form", RefreshRequestFormat: "form",
		RefreshURL: agent.OAuthTokenURL, RefreshIncludeGrantType: true, RefreshIncludeClient: true,
		AuthorizationMode: "bearer", CallbackParameter: "redirect_uri", LocalCallbackHost: "localhost", LocalCallbackPath: "/callback",
	})
	if origin, token := managedinference.WorkspaceCredential(); token != "" {
		agent.AuthMethod = models.AuthMethodAPIKey
		agent.BaseURL = origin + "/inference/v1"
		agent.ModelsURL = agent.BaseURL + "/models"
		agent.CustomAuthConfigJSON = ""
	}
}

// ManagedInferenceAccount returns account metadata using server-held credentials.
func (h *Handler) ManagedInferenceAccount(c echo.Context) error {
	ctx := h.projectRuntimePrincipalContext(c.Request().Context())
	actor, _ := models.PrincipalFromContext(ctx)
	if err := h.requireOAuthActor(ctx, actor.UserID); err != nil {
		return projectAccessHTTPError(err)
	}
	origin, token := managedinference.WorkspaceCredential()
	hosted := token != ""
	if origin == "" {
		origin = managedinference.Origin
	}
	var agent *models.LLMConfig
	var err error
	if !hosted {
		if key := c.Request().Header.Get(modelOAuthSetupHeader); key != "" {
			agent, err = h.modelOAuthSetupConfig(key, true, ctx)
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
		token = agent.OAuthAccessToken
	}
	client := llmcustomauth.NewHTTPClient(10*time.Second, false)
	if agent != nil && agent.ID != "" && agent.OAuthExpiresAt <= time.Now().Add(time.Minute).UnixMilli() {
		if err := h.refreshCustomCompatibleOAuth(ctx, agent, client, token); err != nil {
			return err
		}
		token = agent.OAuthAccessToken
	}
	req, err := http.NewRequestWithContext(ctx, "GET", origin+"/inference/v1/balance", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := client.Do(req)
	if err != nil {
		return echo.NewHTTPError(502, "Unable to load model credit.")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return echo.NewHTTPError(resp.StatusCode, "Unable to load model credit. Check your subscription or reconnect.")
	}
	var account map[string]any
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&account); err != nil {
		return err
	}
	if account == nil {
		return echo.NewHTTPError(502, "Invalid model credit response.")
	}
	account["hosted"], account["connected"] = hosted, true
	// Payment navigation stays on the same trusted control plane.
	account["billing_url"] = origin + "/billing/inference"
	account["base_url"] = origin + "/inference/v1"
	return c.JSON(200, account)
}
