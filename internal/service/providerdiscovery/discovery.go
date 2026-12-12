// Package providerdiscovery fetches credential-scoped catalogs. A failed or
// malformed response is never an authoritative empty catalog.
package providerdiscovery

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/httpretry"
	customauth "github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
	gemini "github.com/openvibely/openvibely/pkg/gemini_client"
)

// These protocol versions are maintained with the integration, not fetched
// from releases at runtime: a new client version can advertise new protocols.
// GPT-6.3 Astra discovery requires Codex 0.177.1 or later:
// https://help.openai.com/en/articles/11165333-chatgpt-enterprise-and-edu-models-and-limits
const CodexClientVersion = "0.177.1"
const AnthropicVersion = "2023-06-01"
const maxResponseBytes = 16 << 20
const maxPages = 50

// Client must enforce endpoint policy for local/custom providers. Built-in
// endpoints are fixed here; redirects are rejected to avoid forwarding tokens.
type Client struct {
	HTTP         *http.Client
	prepare      func(*http.Request, []byte) error
	customConfig *customauth.Config
}

func (c Client) request(ctx context.Context, method, endpoint string, headers http.Header, payload any, target any) error {
	var exactBody []byte
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		exactBody = raw
	}
	client := http.Client{Timeout: 25 * time.Second}
	if c.HTTP != nil {
		client = *c.HTTP
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	// Gemini's fetchAvailableModels is a read-only lookup despite using POST.
	policy := httpretry.DefaultPolicy()
	policy.AllowReplay = method == http.MethodPost && strings.HasSuffix(endpoint, ":fetchAvailableModels")
	var buildErr error
	resp, err := httpretry.Do(ctx, &client, func() (*http.Request, error) {
		// Rebuild the body and timestamped custom signatures for each attempt.
		req, err := http.NewRequestWithContext(ctx, method, endpoint, bytes.NewReader(exactBody))
		if err != nil {
			buildErr = fmt.Errorf("invalid discovery endpoint")
			return nil, buildErr
		}
		req.Header = headers.Clone()
		req.Header.Set("Accept", "application/json")
		if payload != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		if c.prepare != nil {
			if err := c.prepare(req, exactBody); err != nil {
				buildErr = fmt.Errorf("invalid custom discovery authentication")
				return nil, buildErr
			}
		}
		return req, nil
	}, policy)
	if buildErr != nil {
		return buildErr
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return fmt.Errorf("provider discovery request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("provider discovery returned HTTP %d", resp.StatusCode)
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return fmt.Errorf("could not read provider catalog")
	}
	if len(raw) > maxResponseBytes {
		return fmt.Errorf("provider catalog exceeds size limit")
	}
	if json.Unmarshal(raw, target) != nil {
		return fmt.Errorf("provider returned an invalid model catalog")
	}
	return nil
}

func (c Client) Fetch(ctx context.Context, cfg models.LLMConfig) ([]models.DiscoveredModel, error) {
	headers := http.Header{}
	if cfg.AuthMethod == models.AuthMethodOAuth {
		if cfg.OAuthAccessToken == "" || cfg.OAuthNeedsReauth {
			return nil, fmt.Errorf("reconnect this provider to refresh models")
		}
		headers.Set("Authorization", "Bearer "+cfg.OAuthAccessToken)
	}
	var result []models.DiscoveredModel
	var err error
	switch cfg.Provider {
	case models.ProviderAnthropic:
		if cfg.AuthMethod != models.AuthMethodOAuth {
			if cfg.APIKey == "" {
				return nil, fmt.Errorf("API key is required")
			}
			headers.Set("x-api-key", cfg.APIKey)
		} else {
			headers.Set("anthropic-beta", "oauth-2025-04-20")
		}
		headers.Set("anthropic-version", AnthropicVersion)
		result, err = c.anthropic(ctx, headers)
	case models.ProviderOpenAI:
		if cfg.AuthMethod == models.AuthMethodOAuth {
			if cfg.OAuthAccountID != "" {
				headers.Set("ChatGPT-Account-ID", cfg.OAuthAccountID)
			}
			result, err = c.codex(ctx, headers)
		} else {
			if cfg.APIKey == "" {
				return nil, fmt.Errorf("API key is required")
			}
			headers.Set("Authorization", "Bearer "+cfg.APIKey)
			result, err = c.compatible(ctx, "https://api.openai.com/v1/models", headers, false)
			for i := range result {
				m := &result[i]
				id := strings.ToLower(m.ID)
				m.Visible = strings.HasPrefix(id, "gpt-") || strings.HasPrefix(id, "chatgpt-") || strings.HasPrefix(id, "codex-") || strings.HasPrefix(id, "o1") || strings.HasPrefix(id, "o3") || strings.HasPrefix(id, "o4")
				for _, unsupported := range []string{"embedding", "audio", "realtime", "transcribe", "tts", "image", "search", "instruct"} {
					if strings.Contains(id, unsupported) {
						m.Visible = false
					}
				}
				if spec, ok := models.LookupModel(cfg.Provider, m.ID); ok {
					m.Visible = !spec.OAuthOnly
					m.ContextWindow = spec.ContextWindow
					m.MaxOutputTokens = spec.MaxOutputTokens
					m.ReasoningEfforts = spec.ReasoningEfforts
					m.DefaultEffort = spec.DefaultReasoningEffort
					m.SupportsTemperature = boolPtr(spec.SupportsTemperature)
				}
			}

		}
	case models.ProviderGemini:
		if cfg.AuthMethod == models.AuthMethodOAuth {
			headers.Set("User-Agent", gemini.OAuthUserAgent(cfg.OAuthRefreshToken))
			result, err = c.googleOAuth(ctx, cfg, headers)
		} else {
			if cfg.APIKey == "" {
				return nil, fmt.Errorf("API key is required")
			}
			headers.Set("x-goog-api-key", cfg.APIKey)
			result, err = c.googleAPI(ctx, headers)
		}
	case models.ProviderOllama:
		if cfg.APIKey != "" {
			headers.Set("Authorization", "Bearer "+cfg.APIKey)
		}
		base := strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(cfg.OllamaBaseURL), "/"), "/v1")
		if base == "" {
			base = "http://localhost:11434"
		}
		var data struct {
			Models []struct {
				Name  string `json:"name"`
				Model string `json:"model"`
			} `json:"models"`
		}
		err = c.request(ctx, http.MethodGet, base+"/api/tags", headers, nil, &data)
		if err != nil {
			break
		}
		// Only an allocated server window is a usable request limit. A model's
		// theoretical capacity from /api/show need not be allocated by Ollama.
		var active struct {
			Models []struct {
				Name          string `json:"name"`
				Model         string `json:"model"`
				ContextLength int    `json:"context_length"`
			} `json:"models"`
		}
		windows := map[string]int{}
		if activeErr := c.request(ctx, http.MethodGet, base+"/api/ps", headers, nil, &active); activeErr != nil {
			return nil, fmt.Errorf("Ollama context discovery failed: %w", activeErr)
		}
		for _, m := range active.Models {
			if m.ContextLength > 0 {
				for _, name := range []string{m.Name, m.Model} {
					if name != "" {
						windows[canonicalOllamaModel(name)] = m.ContextLength
					}
				}
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		for _, m := range data.Models {
			id := m.Model
			if id == "" {
				id = m.Name
			}
			result = append(result, models.DiscoveredModel{ID: id, Name: m.Name, Visible: true, ContextWindow: windows[canonicalOllamaModel(id)]})
		}
	case models.ProviderOpenAICompatible:
		var extra map[string]string
		if strings.TrimSpace(cfg.ExtraHeadersJSON) != "" && json.Unmarshal([]byte(cfg.ExtraHeadersJSON), &extra) != nil {
			return nil, fmt.Errorf("invalid discovery extra headers")
		}
		for name, value := range extra {
			headers.Set(name, value)
		}
		auth, parseErr := customauth.ParseConfig(cfg.CustomAuthConfigJSON)
		if parseErr != nil {
			return nil, fmt.Errorf("invalid custom discovery configuration")
		}
		c.customConfig = &auth
		if cfg.AuthMethod == models.AuthMethodOAuth && cfg.CustomAuthConfigJSON != "" {
			state, err := customauth.ParseState(cfg.CustomAuthStateJSON)
			if err != nil {
				return nil, fmt.Errorf("invalid custom discovery state")
			}
			headers.Del("Authorization")
			c.prepare = func(req *http.Request, body []byte) error {
				return customauth.PrepareRequest(req, body, auth, state, cfg.OAuthAccessToken)
			}
		}
		if cfg.AuthMethod != models.AuthMethodOAuth && cfg.APIKey != "" {
			name := cfg.AuthHeaderName
			if name == "" {
				name = "Authorization"
			}
			prefix := cfg.AuthHeaderValuePrefix
			if cfg.AuthHeaderName == "" && prefix == "" {
				prefix = "Bearer "
			}
			headers.Set(name, prefix+cfg.APIKey)
		}
		endpoint := cfg.ModelsURL
		if endpoint == "" {
			endpoint = strings.TrimRight(cfg.BaseURL, "/") + "/models"
		}
		result, err = c.compatible(ctx, endpoint, headers, cfg.PresetSlug == "openvibely")
	default:
		return nil, fmt.Errorf("provider does not support model discovery")
	}
	if err != nil {
		return nil, err
	}
	if len(result) == 0 {
		if cfg.IsManagedGuest() {
			return nil, fmt.Errorf("no free models are available right now; sign in or connect another provider")
		}
		return nil, fmt.Errorf("provider returned no usable models; keeping the previous catalog")
	}
	seen := map[string]bool{}
	out := make([]models.DiscoveredModel, 0, len(result))
	for _, m := range result {
		if cfg.IsManagedGuest() && (!m.IsFree || m.SupportsTools == nil || !*m.SupportsTools) {
			continue
		}
		m.ID = strings.TrimSpace(m.ID)
		if m.ID == "" || len(m.ID) > 256 || strings.ContainsAny(m.ID, "\r\n\x00") || seen[m.ID] {
			continue
		}
		seen[m.ID] = true
		if strings.TrimSpace(m.Name) == "" {
			m.Name = m.ID
		}
		out = append(out, m)
	}
	visible := 0
	for _, m := range out {
		if m.Visible {
			visible++
		}
	}
	if visible == 0 {
		if cfg.IsManagedGuest() {
			return nil, fmt.Errorf("no free models with tool support are available; sign in or connect another provider")
		}
		return nil, fmt.Errorf("provider returned no selectable models; keeping the previous catalog")
	}
	if !cfg.IsManagedGuest() {
		sort.SliceStable(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	}
	return out, nil
}

func canonicalOllamaModel(name string) string {
	name = strings.TrimSpace(name)
	if name != "" && !strings.Contains(name[strings.LastIndex(name, "/")+1:], ":") {
		name += ":latest"
	}
	return name
}

func boolPtr(v bool) *bool { return &v }
func nextURL(base, key, value string) string {
	u, _ := url.Parse(base)
	q := u.Query()
	q.Set(key, value)
	u.RawQuery = q.Encode()
	return u.String()
}

type support struct {
	Supported bool `json:"supported"`
}
type anthropicModel struct {
	ID           string `json:"id"`
	Name         string `json:"display_name"`
	Input        int    `json:"max_input_tokens"`
	Output       int    `json:"max_tokens"`
	Lifecycle    string `json:"lifecycle"`
	Capabilities *struct {
		Effort   map[string]json.RawMessage `json:"effort"`
		Thinking *struct {
			Supported bool               `json:"supported"`
			Types     map[string]support `json:"types"`
		} `json:"thinking"`
		Image      support                    `json:"image_input"`
		PDF        support                    `json:"pdf_input"`
		Structured *support                   `json:"structured_outputs"`
		Tools      map[string]json.RawMessage `json:"server_tools"`
		Context    map[string]json.RawMessage `json:"context_management"`
	} `json:"capabilities"`
}

func nestedSupport(values map[string]json.RawMessage, key string) *bool {
	raw, ok := values[key]
	if !ok {
		return nil
	}
	var v support
	if json.Unmarshal(raw, &v) != nil {
		return nil
	}
	return boolPtr(v.Supported)
}
func (c Client) anthropic(ctx context.Context, h http.Header) ([]models.DiscoveredModel, error) {
	base := "https://api.anthropic.com/v1/models?limit=1000"
	endpoint := base
	seen := map[string]bool{}
	var out []models.DiscoveredModel
	for page := 0; page < maxPages; page++ {
		var d struct {
			Data []anthropicModel `json:"data"`
			More bool             `json:"has_more"`
			Last string           `json:"last_id"`
		}
		if err := c.request(ctx, http.MethodGet, endpoint, h, nil, &d); err != nil {
			return nil, err
		}
		for _, a := range d.Data {
			m := models.DiscoveredModel{ID: a.ID, Name: a.Name, Visible: a.Lifecycle != "retired", ContextWindow: a.Input, MaxOutputTokens: a.Output, Lifecycle: a.Lifecycle}
			if caps := a.Capabilities; caps != nil {
				if caps.Effort != nil {
					m.ReasoningEfforts = []string{}
				}
				for _, level := range []string{"low", "medium", "high", "xhigh", "max"} {
					if s := nestedSupport(caps.Effort, level); s != nil && *s {
						m.ReasoningEfforts = append(m.ReasoningEfforts, level)
					}
				}
				m.InputModalities = []string{"text"}
				if caps.Image.Supported {
					m.InputModalities = append(m.InputModalities, "image")
				}
				if caps.PDF.Supported {
					m.InputModalities = append(m.InputModalities, "pdf")
				}
				if caps.Thinking != nil {
					m.SupportsThinking = boolPtr(caps.Thinking.Supported)
					if t, ok := caps.Thinking.Types["adaptive"]; ok {
						m.SupportsAdaptiveThinking = boolPtr(t.Supported)
					}
					if t, ok := caps.Thinking.Types["disabled"]; ok {
						m.CanDisableThinking = boolPtr(t.Supported)
					}
				}
				if caps.Structured != nil {
					m.SupportsStructuredOutputs = boolPtr(caps.Structured.Supported)
				}
				m.SupportsSearch = nestedSupport(caps.Tools, "web_search")
				m.SupportsCompaction = nestedSupport(caps.Context, "compact_20260112")
			}
			out = append(out, m)
		}
		if !d.More {
			return out, nil
		}
		if d.Last == "" || seen[d.Last] {
			return nil, fmt.Errorf("provider returned invalid pagination")
		}
		seen[d.Last] = true
		endpoint = nextURL(base, "after_id", d.Last)
	}
	return nil, fmt.Errorf("provider catalog exceeded pagination limit")
}

func (c Client) codex(ctx context.Context, h http.Header) ([]models.DiscoveredModel, error) {
	var d struct {
		Models []struct {
			ID          string `json:"slug"`
			Name        string `json:"display_name"`
			Description string `json:"description"`
			Visibility  string `json:"visibility"`
			Context     int    `json:"context_window"`
			MaxContext  int    `json:"max_context_window"`
			Default     string `json:"default_reasoning_level"`
			Efforts     []struct {
				Effort string `json:"effort"`
			} `json:"supported_reasoning_levels"`
			Inputs []string `json:"input_modalities"`
			Tiers  []struct {
				ID string `json:"id"`
			} `json:"service_tiers"`
			Search   *bool  `json:"supports_search_tool"`
			Parallel *bool  `json:"supports_parallel_tool_calls"`
			Minimum  string `json:"minimal_client_version"`
		} `json:"models"`
	}
	if err := c.request(ctx, http.MethodGet, "https://chatgpt.com/backend-api/codex/models?client_version="+CodexClientVersion, h, nil, &d); err != nil {
		return nil, err
	}
	var out []models.DiscoveredModel
	for _, a := range d.Models {
		m := models.DiscoveredModel{ID: a.ID, Name: a.Name, Description: a.Description, Visible: a.Visibility == "list", ContextWindow: a.Context, MaxContextWindow: a.MaxContext, DefaultEffort: a.Default, InputModalities: a.Inputs, SupportsSearch: a.Search, SupportsParallelTools: a.Parallel, MinimumClientVersion: a.Minimum}
		if a.Efforts != nil {
			m.ReasoningEfforts = []string{}
		}
		for _, e := range a.Efforts {
			m.ReasoningEfforts = append(m.ReasoningEfforts, e.Effort)
		}
		if a.Tiers != nil {
			m.ServiceTiers = []string{}
		}
		for _, t := range a.Tiers {
			m.ServiceTiers = append(m.ServiceTiers, t.ID)
		}
		out = append(out, m)
	}
	return out, nil
}

func (c Client) compatible(ctx context.Context, endpoint string, h http.Header, managed bool) ([]models.DiscoveredModel, error) {
	var d struct {
		Data []struct {
			IsFree        bool                            `json:"is_free"`
			SupportsTools *bool                           `json:"supports_tools"`
			ID            string                          `json:"id"`
			Name          string                          `json:"name"`
			Context       int                             `json:"context_length"`
			MaxOutput     int                             `json:"max_output_tokens"`
			Capabilities  *models.ModelCapabilities       `json:"capabilities"`
			Reasoning     *models.ReasoningCapabilities   `json:"reasoning"`
			Temperature   *models.TemperatureCapabilities `json:"temperature"`
		} `json:"data"`
	}
	var raw json.RawMessage
	if err := c.request(ctx, http.MethodGet, endpoint, h, nil, &raw); err != nil {
		return nil, err
	}
	if c.customConfig != nil {
		var payload any
		if err := json.Unmarshal(raw, &payload); err != nil {
			return nil, err
		}
		entries := customauth.ExtractModels(payload, *c.customConfig)
		data := make([]map[string]any, 0, len(entries))
		for _, entry := range entries {
			metadata := entry.Metadata
			if metadata == nil {
				metadata = map[string]any{}
			}
			metadata["id"] = entry.ID
			data = append(data, metadata)
		}
		raw, _ = json.Marshal(map[string]any{"data": data})
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return nil, fmt.Errorf("invalid compatible model catalog")
	}
	var out []models.DiscoveredModel
	for _, a := range d.Data {
		m := models.DiscoveredModel{ID: a.ID, Name: a.Name, Visible: true, ContextWindow: a.Context, MaxOutputTokens: a.MaxOutput, IsFree: a.IsFree, SupportsTools: a.SupportsTools}
		// Managed inference exposes these fields directly on the model. Keep
		// accepting the nested form for existing compatible endpoints.
		if managed && (a.Reasoning != nil || a.Temperature != nil) {
			if a.Capabilities == nil {
				a.Capabilities = &models.ModelCapabilities{}
			}
			if a.Reasoning != nil {
				a.Capabilities.Reasoning = a.Reasoning
			}
			if a.Temperature != nil {
				a.Capabilities.Temperature = a.Temperature
			}
		}
		if a.Capabilities != nil {
			a.Capabilities.ModelID = a.ID
			m.ManagedCapabilities = a.Capabilities
			if r := a.Capabilities.Reasoning; r != nil {
				m.ReasoningEfforts = r.SupportedEfforts
				m.DefaultEffort = r.DefaultEffort
				m.SupportsThinking = boolPtr(r.Supported)
				m.CanDisableThinking = boolPtr(r.CanDisable)
			}
			if t := a.Capabilities.Temperature; t != nil {
				m.SupportsTemperature = boolPtr(t.Supported)
			}
		}
		out = append(out, m)
	}
	return out, nil
}

func (c Client) googleAPI(ctx context.Context, h http.Header) ([]models.DiscoveredModel, error) {
	base := "https://generativelanguage.googleapis.com/v1beta/models?pageSize=1000"
	endpoint := base
	seen := map[string]bool{}
	var out []models.DiscoveredModel
	for page := 0; page < maxPages; page++ {
		var d struct {
			Next   string `json:"nextPageToken"`
			Models []struct {
				Name        string   `json:"name"`
				Display     string   `json:"displayName"`
				Description string   `json:"description"`
				Input       int      `json:"inputTokenLimit"`
				Output      int      `json:"outputTokenLimit"`
				Methods     []string `json:"supportedGenerationMethods"`
				Thinking    *bool    `json:"thinking"`
				Temperature *float64 `json:"temperature"`
			} `json:"models"`
		}
		if err := c.request(ctx, http.MethodGet, endpoint, h, nil, &d); err != nil {
			return nil, err
		}
		for _, a := range d.Models {
			visible := false
			for _, method := range a.Methods {
				if method == "generateContent" {
					visible = true
				}
			}
			m := models.DiscoveredModel{ID: strings.TrimPrefix(a.Name, "models/"), Name: a.Display, Description: a.Description, Visible: visible, ContextWindow: a.Input, MaxOutputTokens: a.Output, SupportsThinking: a.Thinking}
			if a.Temperature != nil {
				m.SupportsTemperature = boolPtr(true)
			}
			out = append(out, m)
		}
		if d.Next == "" {
			return out, nil
		}
		if seen[d.Next] {
			return nil, fmt.Errorf("provider returned invalid pagination")
		}
		seen[d.Next] = true
		endpoint = nextURL(base, "pageToken", d.Next)
	}
	return nil, fmt.Errorf("provider catalog exceeded pagination limit")
}

func (c Client) googleOAuth(ctx context.Context, cfg models.LLMConfig, h http.Header) ([]models.DiscoveredModel, error) {
	var d struct {
		Models map[string]struct {
			Name     string          `json:"displayName"`
			Input    int             `json:"maxTokens"`
			Output   int             `json:"maxOutputTokens"`
			Images   *bool           `json:"supportsImages"`
			Video    *bool           `json:"supportsVideo"`
			Thinking *bool           `json:"supportsThinking"`
			Adaptive *bool           `json:"supportsAdaptiveThinking"`
			MIME     map[string]bool `json:"supportedMimeTypes"`
		} `json:"models"`
		Groups  json.RawMessage `json:"groupedModels"`
		Sorts   json.RawMessage `json:"agentModelSorts"`
		Default string          `json:"defaultAgentModelId"`
	}
	if err := c.request(ctx, http.MethodPost, gemini.OAuthBaseURL(cfg.OAuthRefreshToken)+":fetchAvailableModels", h, map[string]string{"project": cfg.OAuthAccountID}, &d); err != nil {
		return nil, err
	}
	// Only IDs explicitly present in the agent-picker metadata may be offered;
	// the raw map also includes tab completion, image and orchestration models.
	visible := map[string]bool{}
	if d.Default != "" {
		visible[d.Default] = true
	}
	var visit func(any)
	visit = func(v any) {
		switch x := v.(type) {
		case string:
			if _, ok := d.Models[x]; ok {
				visible[x] = true
			}
		case []any:
			for _, item := range x {
				visit(item)
			}
		case map[string]any:
			for k, item := range x {
				if _, ok := d.Models[k]; ok {
					visible[k] = true
				}
				visit(item)
			}
		}
	}
	for _, raw := range []json.RawMessage{d.Groups, d.Sorts} {
		var v any
		if json.Unmarshal(raw, &v) == nil {
			visit(v)
		}
	}
	var out []models.DiscoveredModel
	for id, a := range d.Models {
		m := models.DiscoveredModel{ID: id, Name: a.Name, Visible: visible[id] && !strings.Contains(id, "orchestrator") && !strings.HasPrefix(id, "tab_") && !strings.Contains(id, "worker"), ContextWindow: a.Input, MaxOutputTokens: a.Output, SupportsThinking: a.Thinking, SupportsAdaptiveThinking: a.Adaptive, InputModalities: []string{"text"}}
		if a.Images != nil && *a.Images {
			m.InputModalities = append(m.InputModalities, "image")
		}
		if a.Video != nil && *a.Video {
			m.InputModalities = append(m.InputModalities, "video")
		}
		if a.MIME["application/pdf"] {
			m.InputModalities = append(m.InputModalities, "pdf")
		}
		out = append(out, m)
	}

	var groups map[string]struct {
		Name   string `json:"displayName"`
		Levels []struct {
			Suffix string `json:"thinkingSuffix"`
		} `json:"supportedThinkingLevels"`
	}
	if json.Unmarshal(d.Groups, &groups) == nil {
		for id, group := range groups {
			var combined models.DiscoveredModel
			variants := map[string]string{}
			var efforts []string
			for _, level := range group.Levels {
				rawID := id + "-" + level.Suffix
				for i := range out {
					if out[i].ID == rawID && out[i].Visible {
						if combined.ID == "" || level.Suffix == "medium" {
							combined = out[i]
						}
						variants[level.Suffix] = rawID
						efforts = append(efforts, level.Suffix)
						out[i].Visible = false
					}
				}
			}
			if len(efforts) > 0 {
				combined.ID = id
				combined.Name = group.Name
				combined.Visible = true
				combined.EffortModels = variants
				combined.ReasoningEfforts = efforts
				combined.DefaultEffort = efforts[0]
				if variants["medium"] != "" {
					combined.DefaultEffort = "medium"
				}
				for effort, variant := range variants {
					if variant == d.Default {
						combined.DefaultEffort = effort
						break
					}
				}
				out = append(out, combined)
			}
		}
	}
	return out, nil
}
