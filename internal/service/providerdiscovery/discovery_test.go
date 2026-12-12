package providerdiscovery

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/httpretry"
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
func TestCodexGPT63DiscoveryRequiresCurrentClient(t *testing.T) {
	c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "/backend-api/codex/models", r.URL.Path)
		// Model availability is gated by the advertised client version. Keep
		// this independent of the production constant to catch regressions.
		if r.URL.Query().Get("client_version") != "0.177.1" {
			return response(`{"models":[{"slug":"gpt-6.2-astra","visibility":"list"}]}`), nil
		}
		return response(`{"models":[{"slug":"gpt-6.3-astra","display_name":"GPT-6.3 Astra","visibility":"list","minimal_client_version":"0.177.1","default_reasoning_level":"medium","supported_reasoning_levels":[{"effort":"low"},{"effort":"medium"},{"effort":"max"}]}]}`), nil
	})}}
	catalog, err := c.Fetch(t.Context(), models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "token"})
	require.NoError(t, err)
	require.Len(t, catalog, 1)
	require.Equal(t, "gpt-6.3-astra", catalog[0].ID)
	require.Equal(t, "GPT-6.3 Astra", catalog[0].Name)
	require.True(t, catalog[0].Visible)
	require.Equal(t, "0.177.1", catalog[0].MinimumClientVersion)
	require.Equal(t, "medium", catalog[0].DefaultEffort)
	require.Equal(t, []string{"low", "medium", "max"}, catalog[0].ReasoningEfforts)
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
func TestDiscoveryUsesModelIDForBlankNames(t *testing.T) {
	c := Client{HTTP: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		return response(`{"models":[
			{"slug":"missing-name","visibility":"list"},
			{"slug":"empty-name","display_name":"","visibility":"list"},
			{"slug":"whitespace-name","display_name":" \t\u00a0","visibility":"list"},
			{"slug":"named","display_name":"Model Name","visibility":"list"}
		]}`), nil
	})}}
	catalog, err := c.Fetch(t.Context(), models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "token", OAuthAccountID: "account"})
	require.NoError(t, err)
	names := make(map[string]string, len(catalog))
	for _, model := range catalog {
		names[model.ID] = model.Name
	}
	require.Equal(t, map[string]string{
		"missing-name":    "missing-name",
		"empty-name":      "empty-name",
		"whitespace-name": "whitespace-name",
		"named":           "Model Name",
	}, names)
}

func instantRetry(time.Duration) <-chan time.Time {
	ch := make(chan time.Time)
	close(ch)
	return ch
}

func TestDiscoveryRetriesTransientFailures(t *testing.T) {
	calls := 0
	c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		require.Equal(t, "Bearer token", r.Header.Get("Authorization"))
		switch calls {
		case 1:
			return nil, io.ErrUnexpectedEOF
		case 2:
			v := response("")
			v.StatusCode = http.StatusServiceUnavailable
			return v, nil
		}
		return response(`{"models":[{"slug":"gpt-6.3-astra","visibility":"list"}]}`), nil
	})}}
	catalog, err := c.Fetch(httpretry.WithRetryTimer(t.Context(), instantRetry), models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "token"})
	require.NoError(t, err)
	require.Len(t, catalog, 1)
	require.Equal(t, 3, calls)
}

func TestDiscoveryCancellationDuringBackoff(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	ctx = httpretry.WithRetryTimer(ctx, func(time.Duration) <-chan time.Time {
		cancel()
		return nil
	})
	calls := 0
	c := Client{HTTP: &http.Client{Transport: transportFunc(func(*http.Request) (*http.Response, error) {
		calls++
		return nil, io.EOF
	})}}
	_, err := c.Fetch(ctx, models.LLMConfig{Provider: models.ProviderOpenAI, APIKey: "key"})
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 1, calls)
}

func TestDiscoveryRejectsEmptyAndHTTPFailuresWithoutLeakingBody(t *testing.T) {
	for _, status := range []int{200, 401, 429, 500, 302} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			calls := 0
			c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				v := response(`{"secret":"credential","models":[]}`)
				v.StatusCode = status
				return v, nil
			})}}
			_, err := c.Fetch(httpretry.WithRetryTimer(t.Context(), instantRetry), models.LLMConfig{Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "credential"})
			want := 1
			if status == 500 {
				want += httpretry.DefaultMaxRetries
			}
			require.Equal(t, want, calls)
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
	calls := 0
	c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodPost, r.Method)
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		require.JSONEq(t, `{"project":"test-project"}`, string(body))
		calls++
		if calls == 1 {
			return nil, io.EOF
		}
		require.Contains(t, r.URL.Path, ":fetchAvailableModels")
		require.Equal(t, "Bearer token", r.Header.Get("Authorization"))
		require.NotEmpty(t, r.Header.Get("User-Agent"))
		return response(`{"models":{"gemini-next-low":{"maxTokens":1000000},"gemini-next-high":{"maxTokens":1000000},"gemini-pro-orchestrator":{},"tab_internal":{}},"groupedModels":{"gemini-next":{"displayName":"Gemini Next","supportedThinkingLevels":[{"thinkingSuffix":"low"},{"thinkingSuffix":"high"}]}},"agentModelSorts":[{"modelIds":["gemini-next-low","gemini-next-high","gemini-pro-orchestrator","tab_internal"]}]}`), nil
	})}}
	catalog, err := c.Fetch(httpretry.WithRetryTimer(t.Context(), instantRetry), models.LLMConfig{Provider: models.ProviderGemini, OAuthAccountID: "test-project", AuthMethod: models.AuthMethodOAuth, OAuthAccessToken: "token"})
	require.NoError(t, err)
	require.Equal(t, 2, calls)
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

func TestCompatibleDiscoveryPreservesCustomAuthentication(t *testing.T) {
	for _, oauth := range []bool{false, true} {
		t.Run(fmt.Sprint(oauth), func(t *testing.T) {
			cfg := models.LLMConfig{Provider: models.ProviderOpenAICompatible, BaseURL: "https://local.example/v1", AuthMethod: models.AuthMethodAPIKey, APIKey: "key", AuthHeaderName: "X-Key", ExtraHeadersJSON: `{"X-Team-ID":"team"}`}
			if oauth {
				cfg.AuthMethod = models.AuthMethodOAuth
				cfg.OAuthAccessToken = "token"
				cfg.CustomAuthConfigJSON = `{"access_token_header":"X-Token","authorization_mode":"raw","signing_secret":"secret","timestamp_header":"X-Time","signature_header":"X-Sign","models_array_path":"result.models","model_id_field":"slug"}`
				cfg.CustomAuthStateJSON = `{"instance_id":"instance","team_id":"team"}`
			}
			calls := 0
			c := Client{HTTP: &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
				calls++
				require.Equal(t, "/v1/models", r.URL.Path)
				require.Equal(t, "team", r.Header.Get("X-Team-ID"))
				if !oauth {
					require.Equal(t, "key", r.Header.Get("X-Key"))
					return response(`{"data":[{"id":"local-model","context_length":8192}]}`), nil
				}
				require.Empty(t, r.Header.Get("Authorization"))
				require.Equal(t, "token", r.Header.Get("X-Token"))
				timestamp := r.Header.Get("X-Time")
				require.NotEmpty(t, timestamp)
				bodyHash := sha256.Sum256(nil)
				mac := hmac.New(sha256.New, []byte("secret"))
				fmt.Fprintf(mac, "GET\n/v1/models\n%s\n%x", timestamp, bodyHash)
				require.Equal(t, hex.EncodeToString(mac.Sum(nil)), r.Header.Get("X-Sign"))
				if calls == 1 {
					return nil, io.EOF
				}
				return response(`{"result":{"models":[{"slug":"local-model","context_length":8192}]}}`), nil
			})}}
			catalog, err := c.Fetch(httpretry.WithRetryTimer(t.Context(), instantRetry), cfg)
			if oauth {
				require.Equal(t, 2, calls)
			}
			require.NoError(t, err)
			require.Len(t, catalog, 1)
			require.Equal(t, "local-model", catalog[0].ID)
			require.Equal(t, 8192, catalog[0].ContextWindow)
		})
	}
}
