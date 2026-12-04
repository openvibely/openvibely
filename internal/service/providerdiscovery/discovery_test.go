package providerdiscovery

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func response(body string) *http.Response {
	return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}
}

func TestCodexOAuthVersionAndHiddenModels(t *testing.T) {
	c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "chatgpt.com", r.URL.Host)
		require.Equal(t, CodexClientVersion, r.URL.Query().Get("client_version"))
		require.Equal(t, "Bearer token", r.Header.Get("Authorization"))
		require.Equal(t, "account", r.Header.Get("ChatGPT-Account-ID"))
		return response(`{"models":[{"slug":"future-model","display_name":"Future","visibility":"list","context_window":500000,"supported_reasoning_levels":[{"effort":"high"},{"effort":"ultra"}]},{"slug":"internal","visibility":"hide"}]}`), nil
	})}}
	catalog, err := c.Fetch(context.Background(), models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "token", OAuthAccountID: "account"})
	require.NoError(t, err)
	require.Len(t, catalog, 2)
	require.True(t, catalog[0].Visible)
	require.False(t, catalog[1].Visible)
	require.Equal(t, 500000, catalog[0].ContextWindow)
}
func TestAnthropicAuthAndPagination(t *testing.T) {
	for _, auth := range []models.AuthMethod{models.AuthMethodAPIKey, models.AuthMethodOAuth} {
		t.Run(string(auth), func(t *testing.T) {
			calls := 0
			c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, AnthropicVersion, r.Header.Get("anthropic-version"))
				if auth == models.AuthMethodOAuth {
					require.Equal(t, "Bearer token", r.Header.Get("Authorization"))
					require.Equal(t, "oauth-2025-04-20", r.Header.Get("anthropic-beta"))
				} else {
					require.Equal(t, "key", r.Header.Get("x-api-key"))
					require.Empty(t, r.Header.Get("Authorization"))
				}
				if calls == 1 {
					return response(`{"data":[{"id":"one","max_input_tokens":200000,"max_tokens":128000}],"has_more":true,"last_id":"one"}`), nil
				}
				require.Equal(t, "one", r.URL.Query().Get("after_id"))
				return response(`{"data":[{"id":"two"}],"has_more":false}`), nil
			})}}
			catalog, err := c.Fetch(context.Background(), models.LLMConfig{Provider: models.ProviderAnthropic, AuthMethod: auth, APIKey: "key", OAuthAccessToken: "token"})
			require.NoError(t, err)
			require.Len(t, catalog, 2)
			require.Equal(t, 2, calls)
		})
	}
}
func TestDiscoveryRejectsEmptyAndHTTPFailuresWithoutLeakingBody(t *testing.T) {
	for _, status := range []int{200, 401, 500, 302} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				v := response(`{"secret":"credential","models":[]}`)
				v.StatusCode = status
				return v, nil
			})}}
			_, err := c.Fetch(context.Background(), models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "credential"})
			require.Error(t, err)
			require.NotContains(t, err.Error(), "credential")
		})
	}
}
func TestGoogleAPIKeyFiltersUnsupportedGenerationMethods(t *testing.T) {
	c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "key", r.Header.Get("x-goog-api-key"))
		return response(`{"models":[{"name":"models/gemini-future","displayName":"Future","inputTokenLimit":1000000,"supportedGenerationMethods":["generateContent"]},{"name":"models/embedding","supportedGenerationMethods":["embedContent"]}]}`), nil
	})}}
	catalog, err := c.Fetch(context.Background(), models.LLMConfig{Provider: models.ProviderGemini, AuthMethod: models.AuthMethodAPIKey, APIKey: "key"})
	require.NoError(t, err)
	require.Len(t, catalog, 2)
	for _, m := range catalog {
		require.Equal(t, m.ID == "gemini-future", m.Visible)
	}
}

func TestGoogleOAuthGroupsEffortsAndExcludesInternalModels(t *testing.T) {
	c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodPost, r.Method)
		require.Contains(t, r.URL.Path, ":fetchAvailableModels")
		require.Equal(t, "Bearer token", r.Header.Get("Authorization"))
		require.NotEmpty(t, r.Header.Get("User-Agent"))
		return response(`{"models":{"gemini-next-low":{"maxTokens":1000000},"gemini-next-high":{"maxTokens":1000000},"gemini-pro-orchestrator":{},"tab_internal":{}},"groupedModels":{"gemini-next":{"displayName":"Gemini Next","supportedThinkingLevels":[{"thinkingSuffix":"low"},{"thinkingSuffix":"high"}]}},"agentModelSorts":[{"modelIds":["gemini-next-low","gemini-next-high","gemini-pro-orchestrator","tab_internal"]}]}`), nil
	})}}
	catalog, err := c.Fetch(t.Context(), models.LLMConfig{Provider: models.ProviderGemini, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "token"})
	require.NoError(t, err)
	var visible []models.DiscoveredModel
	for _, m := range catalog {
		if m.Visible {
			visible = append(visible, m)
		}
	}
	require.Len(t, visible, 1)
	require.Equal(t, "gemini-next", visible[0].ID)
	require.Equal(t, map[string]string{"low": "gemini-next-low", "high": "gemini-next-high"}, visible[0].EffortModels)
}
