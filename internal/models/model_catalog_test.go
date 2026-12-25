package models

import "testing"

func TestModelCatalogEntriesAreCompleteAndUnique(t *testing.T) {
	seen := map[string]bool{}
	defaults := map[LLMProvider]int{}
	visionDefaults := map[LLMProvider]int{}
	for _, provider := range []LLMProvider{ProviderOpenAI, ProviderAnthropic} {
		for _, spec := range ProviderModels(provider) {
			key := string(provider) + "/" + spec.ID
			if seen[key] {
				t.Errorf("duplicate model %s", key)
			}
			seen[key] = true
			if spec.Default {
				defaults[provider]++
			}
			if spec.VisionDefault {
				visionDefaults[provider]++
			}
			if spec.Label == "" {
				t.Errorf("%s has no label", key)
			}
			if spec.ContextWindow <= 0 {
				t.Errorf("%s has invalid context window %d", key, spec.ContextWindow)
			}
			if spec.PromptProfile == "" {
				t.Errorf("%s has no prompt profile", key)
			}
			for _, effort := range spec.ReasoningEfforts {
				if got := NormalizeModelEffort(provider, spec.ID, effort); got != effort {
					t.Errorf("NormalizeModelEffort(%s, %q) = %q", key, effort, got)
				}
			}
		}
		if defaults[provider] != 1 {
			t.Errorf("%s has %d default models, want 1", provider, defaults[provider])
		}
	}
	if visionDefaults[ProviderAnthropic] != 1 {
		t.Errorf("Anthropic has %d vision defaults, want 1", visionDefaults[ProviderAnthropic])
	}
}

func TestClaudeSonnet55CatalogPolicy(t *testing.T) {
	spec, ok := LookupModel(ProviderAnthropic, "claude-sonnet-5-5")
	if !ok {
		t.Fatal("claude-sonnet-5-5 missing from Anthropic catalog")
	}
	wantEfforts := []string{"low", "medium", "high", "xhigh", "max"}
	if len(spec.ReasoningEfforts) != len(wantEfforts) {
		t.Fatalf("Sonnet 5.5 efforts = %v, want %v", spec.ReasoningEfforts, wantEfforts)
	}
	for i, want := range wantEfforts {
		if spec.ReasoningEfforts[i] != want {
			t.Fatalf("Sonnet 5.5 efforts = %v, want %v", spec.ReasoningEfforts, wantEfforts)
		}
	}
	if spec.ContextWindow != 200000 {
		t.Fatalf("Sonnet 5.5 context window = %d, want OpenVibely's 200000-token budget", spec.ContextWindow)
	}
	if !spec.RequiresAdaptiveThinking || !spec.UsesAdaptiveThinking {
		t.Fatalf("Sonnet 5.5 thinking capabilities = (required %v, adaptive %v), want both true", spec.RequiresAdaptiveThinking, spec.UsesAdaptiveThinking)
	}
	if spec.DefaultOutputTokens != 64000 || spec.MaxOutputTokens != 128000 {
		t.Fatalf("Sonnet 5.5 output tokens = (%d, %d), want default 64000 and max 128000", spec.DefaultOutputTokens, spec.MaxOutputTokens)
	}
	defaultModel, ok := DefaultModel(ProviderAnthropic)
	if !ok || defaultModel.ID != spec.ID {
		t.Fatalf("Anthropic default = %q, want claude-sonnet-5-5", defaultModel.ID)
	}
	if vision, ok := VisionDefaultModel(ProviderAnthropic); !ok || vision.ID != spec.ID {
		t.Fatalf("Anthropic vision default = %q, want %s", vision.ID, spec.ID)
	}
}

func TestClaudeOpus56CatalogPolicy(t *testing.T) {
	spec, ok := LookupModel(ProviderAnthropic, "claude-opus-5-6")
	if !ok || !spec.OAuthListed || !spec.SupportsOAuth || spec.OAuthOnly || spec.PromptProfile != PromptProfileClaudeOpus56 {
		t.Fatalf("unexpected Opus 5.6 catalog entry: %+v", spec)
	}
	if spec.DefaultOutputTokens != 128000 || spec.MaxOutputTokens != 128000 || spec.DefaultReasoningEffort != "medium" || !spec.RequiresAdaptiveThinking || spec.SupportsFastMode {
		t.Fatalf("unexpected Opus 5.6 request settings: %+v", spec)
	}
	providerModels := ProviderModels(ProviderAnthropic)
	if len(providerModels) == 0 || providerModels[0].ID != "claude-opus-5-6" {
		t.Fatalf("first Anthropic model = %v, want version/name-sorted first option claude-opus-5-6", providerModels)
	}
}

func TestClaudeHaiku55CatalogPolicy(t *testing.T) {
	spec, ok := LookupModel(ProviderAnthropic, "claude-haiku-5-5")
	if !ok {
		t.Fatal("claude-haiku-5-5 missing from Anthropic catalog")
	}
	wantEfforts := []string{"low", "medium", "high", "xhigh", "max"}
	if len(spec.ReasoningEfforts) != len(wantEfforts) {
		t.Fatalf("Haiku 5.5 efforts = %v, want %v", spec.ReasoningEfforts, wantEfforts)
	}
	for i, want := range wantEfforts {
		if spec.ReasoningEfforts[i] != want {
			t.Fatalf("Haiku 5.5 efforts = %v, want %v", spec.ReasoningEfforts, wantEfforts)
		}
	}
	if spec.DefaultReasoningEffort != "medium" {
		t.Fatalf("Haiku 5.5 default effort = %q, want medium", spec.DefaultReasoningEffort)
	}
	if spec.ContextWindow != standardAnthropicContext {
		t.Fatalf("Haiku 5.5 context window = %d, want OpenVibely's %d-token budget", spec.ContextWindow, standardAnthropicContext)
	}
	if !spec.RequiresAdaptiveThinking || !spec.UsesAdaptiveThinking {
		t.Fatalf("Haiku 5.5 thinking capabilities = (required %v, adaptive %v), want both true", spec.RequiresAdaptiveThinking, spec.UsesAdaptiveThinking)
	}
	if spec.DefaultOutputTokens != 64000 || spec.MaxOutputTokens != 128000 {
		t.Fatalf("Haiku 5.5 output tokens = (%d, %d), want default 64000 and max 128000", spec.DefaultOutputTokens, spec.MaxOutputTokens)
	}
	if spec.SupportsTemperature || ModelSupportsTemperature(ProviderAnthropic, spec.ID) {
		t.Fatal("Haiku 5.5 must not support configurable temperature")
	}
	if !spec.SupportsOAuth || !BuiltInModelSupportedForAuth(ProviderAnthropic, spec.ID, AuthMethodOAuth) {
		t.Fatal("Haiku 5.5 must be available for OAuth")
	}
	if !BuiltInModelSupportedForAuth(ProviderAnthropic, spec.ID, AuthMethodAPIKey) {
		t.Fatal("Haiku 5.5 must remain available to Anthropic API-key configurations")
	}
}

func TestRetiredBuiltInModelsAreUnsupported(t *testing.T) {
	for _, tc := range []struct {
		provider LLMProvider
		model    string
	}{
		{ProviderOpenAI, "gpt-5.2-codex"},
		{ProviderOpenAI, "gpt-5-codex-mini"},
		{ProviderAnthropic, "claude-opus-4-5"},
		{ProviderAnthropic, "claude-sonnet-4-5-20250929"},
	} {
		if BuiltInModelSupported(tc.provider, tc.model) {
			t.Errorf("%s/%s remains supported", tc.provider, tc.model)
		}
	}
	if !BuiltInModelSupported(ProviderOpenAICompatible, "gpt-5.2-codex") {
		t.Error("OpenAI-compatible custom model IDs must remain unrestricted")
	}
}

func TestLookupModelRejectsSettingsEncodedInModelID(t *testing.T) {
	if _, found := LookupModel(ProviderAnthropic, "claude-opus-5-5[1m]"); found {
		t.Error("context setting encoded in model ID must not inherit support")
	}
	if _, found := LookupModel(ProviderAnthropic, "claude-opus-5-5-retired"); found {
		t.Error("uncataloged model suffix must not inherit support")
	}
}

func TestBuiltInModelSupportedForAuth(t *testing.T) {
	for _, spec := range ProviderModels(ProviderOpenAI) {
		if !BuiltInModelSupportedForAuth(spec.Provider, spec.ID, AuthMethodAPIKey) {
			t.Errorf("API key rejected for %s", spec.ID)
		}
		if got := BuiltInModelSupportedForAuth(spec.Provider, spec.ID, AuthMethodOAuth); got != spec.SupportsOAuth {
			t.Errorf("OAuth support for %s = %v", spec.ID, got)
		}
	}
	for _, model := range []string{"gpt-5.5", "gpt-5.5-pro", "gpt-5.4", "gpt-5.4-mini", "gpt-5.3-codex"} {
		if BuiltInModelSupportedForAuth(ProviderOpenAI, model, AuthMethodOAuth) {
			t.Errorf("%s must not be offered for ChatGPT sign-in", model)
		}
	}
	if !BuiltInModelSupportedForAuth(ProviderOpenAICompatible, "custom", AuthMethodOAuth) {
		t.Fatal("custom provider OAuth was restricted")
	}
}

func TestProviderModelsReturnsDefensiveEffortCopies(t *testing.T) {
	models := ProviderModels(ProviderOpenAI)
	if len(models) == 0 || len(models[0].ReasoningEfforts) == 0 {
		t.Fatal("OpenAI catalog unexpectedly empty")
	}
	models[0].ReasoningEfforts[0] = "mutated"
	again := ProviderModels(ProviderOpenAI)
	if again[0].ReasoningEfforts[0] == "mutated" {
		t.Fatal("ProviderModels exposed mutable catalog storage")
	}
}

func TestAnthropicChoicesOrderedByVersionThenName(t *testing.T) {
	want := []string{"claude-opus-5-6", "claude-haiku-5-5", "claude-opus-5-5", "claude-sonnet-5-5", "claude-fable-5-2", "claude-mythos-5-2", "claude-fable-5-1", "claude-mythos-5-1", "claude-fable-5", "claude-mythos-5", "claude-opus-5", "claude-sonnet-5", "claude-opus-4-8", "claude-opus-4-7", "claude-opus-4-6", "claude-sonnet-4-6", "claude-haiku-4-5-20251001", "claude-opus-4-5-20251101"}
	got := ProviderModels(ProviderAnthropic)
	if len(got) != len(want) {
		t.Fatalf("choices = %d, want %d", len(got), len(want))
	}
	for i, id := range want {
		if got[i].ID != id {
			t.Errorf("choice %d = %s, want %s", i, got[i].ID, id)
		}
	}
}

func TestClaudeFable52CatalogPolicy(t *testing.T) {
	spec, ok := LookupModel(ProviderAnthropic, "claude-fable-5-2")
	if !ok {
		t.Fatal("Fable 5.2 missing from catalog")
	}
	if spec.DefaultReasoningEffort != "medium" || spec.DefaultOutputTokens != 128000 || spec.MaxOutputTokens != 128000 {
		t.Fatalf("unexpected Fable 5.2 defaults: %+v", spec)
	}
	if !spec.SupportsFastMode || !spec.SupportsOAuth || !spec.SupportsNativeCompaction || !spec.RequiresAdaptiveThinking || !spec.UsesAdaptiveThinking || spec.SupportsTemperature {
		t.Fatalf("unexpected Fable 5.2 capabilities: %+v", spec)
	}
	if spec.ContextWindow != standardAnthropicContext {
		t.Fatalf("context budget = %d", spec.ContextWindow)
	}
}

func TestClaudeMythos52CatalogPolicy(t *testing.T) {
	spec, ok := LookupModel(ProviderAnthropic, "claude-mythos-5-2")
	if !ok {
		t.Fatal("Mythos 5.2 missing from catalog")
	}
	if spec.DefaultReasoningEffort != "medium" || spec.DefaultOutputTokens != 128000 || spec.MaxOutputTokens != 128000 {
		t.Fatalf("unexpected Mythos 5.2 defaults: %+v", spec)
	}
	if !spec.SupportsFastMode || !spec.SupportsOAuth || !spec.SupportsNativeCompaction || !spec.RequiresAdaptiveThinking || !spec.UsesAdaptiveThinking || spec.SupportsTemperature {
		t.Fatalf("unexpected Mythos 5.2 capabilities: %+v", spec)
	}
	if spec.ContextWindow != standardAnthropicContext {
		t.Fatalf("context budget = %d", spec.ContextWindow)
	}
}
