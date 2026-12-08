// Package managedinference contains OV's built-in hosted model connection.
package managedinference

import (
	"net/url"
	"os"
	"strings"

	"github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
)

const Origin = "https://openvibely.ai"

// Workspace credentials stay in the server process and are never saved in model forms.
func WorkspaceCredential() (string, string) {
	if !strings.EqualFold(strings.TrimSpace(os.Getenv("OPENVIBELY_HOSTED_SSO_ENABLED")), "true") {
		return "", ""
	}
	origin := strings.TrimRight(os.Getenv("OPENVIBELY_HOSTED_CONTROL_URL"), "/")
	token := os.Getenv("OPENVIBELY_HOSTED_AGENT_TOKEN")
	u, err := url.Parse(origin)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || token == "" {
		return "", ""
	}
	return origin, token
}

// Managed endpoints and credentials are configured by OV, never by browser input.
func Configure(agent *models.LLMConfig) {
	agent.PresetSlug = "openvibely"
	agent.AuthMethod = models.AuthMethodOAuth
	agent.BaseURL = "https://openvibely.ai/inference/v1"
	agent.ModelsURL = agent.BaseURL + "/models"
	agent.Transport = "chat_completions"
	agent.OAuthAuthorizeURL = "https://openvibely.ai/oauth/authorize"
	agent.OAuthTokenURL = "https://openvibely.ai/oauth/token"
	agent.OAuthClientID = "openvibely"
	agent.OAuthClientSecret = ""
	agent.OAuthScopes = "inference workspaces:connect"
	agent.APIKey = ""
	agent.AuthHeaderName = ""
	agent.AuthHeaderValuePrefix = ""
	agent.ExtraHeadersJSON = ""
	agent.ExtraBodyJSON = ""
	agent.CustomAuthConfigJSON = customauth.MarshalConfig(customauth.Config{
		Enabled: true, PKCE: true, StandardTokenFields: true,
		TokenRequestFormat: "form", RefreshRequestFormat: "form",
		RefreshURL: agent.OAuthTokenURL, RefreshIncludeGrantType: true, RefreshIncludeClient: true,
		AuthorizationMode: "bearer", CallbackParameter: "redirect_uri", LocalCallbackHost: "localhost", LocalCallbackPath: "/callback",
	})
	if origin, token := WorkspaceCredential(); token != "" {
		agent.AuthMethod = models.AuthMethodAPIKey
		agent.BaseURL = origin + "/inference/v1"
		agent.ModelsURL = agent.BaseURL + "/models"
		agent.CustomAuthConfigJSON = ""
	}
}
