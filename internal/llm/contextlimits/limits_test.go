package contextlimits

import (
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestResolveCapOnlyContextWindow(t *testing.T) {
	agent := models.LLMConfig{
		Provider:              models.ProviderOpenAICompatible,
		ProviderContextWindow: 32768,
		ContextWindow:         8192,
	}
	resolved := Resolve(agent)
	if resolved.EffectiveInputWindow != 8192 {
		t.Fatalf("effective input = %d, want 8192 cap", resolved.EffectiveInputWindow)
	}
	if resolved.ProviderInputWindow != 32768 {
		t.Fatalf("provider input = %d, want 32768", resolved.ProviderInputWindow)
	}
}

func TestResolveZeroCapUsesProviderWindow(t *testing.T) {
	agent := models.LLMConfig{
		Provider:              models.ProviderOpenAICompatible,
		ProviderContextWindow: 8192,
	}
	resolved := Resolve(agent)
	if resolved.EffectiveInputWindow != 8192 {
		t.Fatalf("effective input = %d, want 8192", resolved.EffectiveInputWindow)
	}
	if resolved.TriggerLimit != (8192*90)/100 {
		t.Fatalf("trigger = %d, want ~90%% of 8192", resolved.TriggerLimit)
	}
}

func TestResolveOutputCap(t *testing.T) {
	agent := models.LLMConfig{
		Provider:                models.ProviderOpenAICompatible,
		ProviderMaxOutputTokens: 8192,
		DefaultMaxTokens:        4096,
	}
	resolved := Resolve(agent)
	if resolved.EffectiveOutputCap != 4096 {
		t.Fatalf("effective output = %d, want 4096", resolved.EffectiveOutputCap)
	}
}

func TestSyncProviderFromCatalog(t *testing.T) {
	agent := models.LLMConfig{Provider: models.ProviderOpenAI, Model: "gpt-5.6-sol"}
	SyncProviderFromCatalog(&agent)
	if agent.ProviderContextWindow <= 0 {
		t.Fatal("expected catalog context window on agent")
	}
}

func TestHaiku55CatalogSyncKeepsEffectiveContextAt200K(t *testing.T) {
	agent := models.LLMConfig{
		Provider:              models.ProviderAnthropic,
		Model:                 "claude-haiku-5-5",
		ProviderContextWindow: 1000000,
		ContextWindow:         1000000,
	}
	SyncProviderFromCatalog(&agent)
	resolved := Resolve(agent)
	if resolved.ProviderInputWindow != 200000 || resolved.EffectiveInputWindow != 200000 {
		t.Fatalf("Haiku 5.5 resolved context = provider %d/effective %d, want 200000 each", resolved.ProviderInputWindow, resolved.EffectiveInputWindow)
	}
}

func TestResolveCompatibleManualWindowWithoutDiscovery(t *testing.T) {
	for _, window := range []int{8192, 262144, 1000000} {
		got := Resolve(models.LLMConfig{Provider: models.ProviderOpenAICompatible, ContextWindow: window})
		if got.EffectiveInputWindow != window {
			t.Fatalf("manual window %d resolved to %d", window, got.EffectiveInputWindow)
		}
	}
	got := Resolve(models.LLMConfig{Provider: models.ProviderOpenAICompatible, ContextWindow: 262144, ProviderContextWindow: 32768})
	if got.EffectiveInputWindow != 32768 {
		t.Fatalf("reported server limit must win: %+v", got)
	}
}

func TestResolveCompatibleOutputLeavesPromptRoom(t *testing.T) {
	for _, output := range []int{0, 16384, 1024} {
		got := Resolve(models.LLMConfig{Provider: models.ProviderOpenAICompatible, ProviderContextWindow: 8192, DefaultMaxTokens: output})
		want := 2048
		if output == 1024 {
			want = 1024
		}
		if got.EffectiveOutputCap != want {
			t.Fatalf("output %d: got %d, want %d", output, got.EffectiveOutputCap, want)
		}
	}
}

func TestResolveCompatiblePreservesOutputForLargerWindows(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		window, reported, configured, want int
	}{
		{"reported and configured", 131072, 65536, 65536, 65536},
		{"manual without discovery", 131072, 0, 65536, 65536},
		{"reported default", 131072, 65536, 0, 16384},
		{"reported ceiling", 131072, 32768, 65536, 32768},
		{"small window boundary", 32768, 16384, 16384, 16384},
		{"below boundary", 32767, 16384, 16384, 8191},
		{"default equals context", 65536, 65536, 0, 16384},
		{"default exceeds context", 65536, 131072, 0, 16384},
		{"saved oversized reservation", 65536, 65536, 65536, 16384},
		{"default below fallback", 65536, 4096, 0, 4096},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Resolve(models.LLMConfig{Provider: models.ProviderOpenAICompatible, ProviderContextWindow: tc.window, ProviderMaxOutputTokens: tc.reported, DefaultMaxTokens: tc.configured})
			if got.EffectiveOutputCap != tc.want {
				t.Fatalf("output = %d, want %d", got.EffectiveOutputCap, tc.want)
			}
		})
	}
}

func TestHostedOutputBudget(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		window, reported, configured, want int
	}{
		{"automatic", 1048576, 65536, 0, 65536},
		{"user limit", 1048576, 65536, 32768, 32768},
		{"hosted ceiling", 1048576, 8192, 65536, 8192},
		{"unknown limit", 1048576, 0, 0, 16384},
		{"output equals context", 65536, 65536, 0, 16384},
		{"small window", 8192, 65536, 0, 2048},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Resolve(models.LLMConfig{
				Provider: models.ProviderOpenAICompatible, PresetSlug: "openvibely",
				ProviderContextWindow: tc.window, ProviderMaxOutputTokens: tc.reported,
				DefaultMaxTokens: tc.configured,
			})
			if got.EffectiveOutputCap != tc.want {
				t.Fatalf("output = %d, want %d", got.EffectiveOutputCap, tc.want)
			}
		})
	}
}

func TestOllamaUsesDiscoveredAllocation(t *testing.T) {
	for _, tc := range []struct {
		name                     string
		discovered, manual, want int
	}{
		{"discovered", 65536, 0, 65536},
		{"manual cap", 65536, 32768, 32768},
		{"allocation ceiling", 8192, 65536, 8192},
		{"manual without discovery", 0, 65536, 65536},
		{"unknown", 0, 0, DefaultOllamaContextWindow},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Resolve(models.LLMConfig{Provider: models.ProviderOllama, ProviderContextWindow: tc.discovered, ContextWindow: tc.manual})
			if got.EffectiveInputWindow != tc.want {
				t.Fatalf("input window = %d, want %d", got.EffectiveInputWindow, tc.want)
			}
		})
	}
}

func TestGPTSolTerraCatalogContextBudget(t *testing.T) {
	for _, model := range []string{"gpt-6.1-terra", "gpt-6.1-sol", "gpt-6.2-sol"} {
		t.Run(model, func(t *testing.T) {
			for _, cap := range []int{0, 200000, 872000} {
				agent := models.LLMConfig{Provider: models.ProviderOpenAI, Model: model, ProviderContextWindow: 272000, ContextWindow: cap}
				SyncProviderFromCatalog(&agent)
				got := Resolve(agent)
				want := 500000
				if cap > 0 && cap < want {
					want = cap
				}
				if got.ProviderInputWindow != 500000 || got.EffectiveInputWindow != want {
					t.Fatalf("cap %d: provider/effective = %d/%d, want 500000/%d", cap, got.ProviderInputWindow, got.EffectiveInputWindow, want)
				}
				if got.TriggerLimit != want*90/100 || got.EffectiveHardLimit != want*95/100 {
					t.Fatalf("cap %d: unexpected compaction budgets: %+v", cap, got)
				}
			}
		})
	}
}

func TestQwen4MaxLimits(t *testing.T) {
	for _, budget := range []int{0, 8192, 262144, 9999999} {
		agent := models.LLMConfig{Provider: models.ProviderOpenAICompatible, Model: "qwen4-max", DefaultMaxTokens: budget, ProviderContextWindow: 2000000, ProviderMaxOutputTokens: 9999999}
		got := Resolve(agent)
		want := budget
		if want == 0 {
			want = 16384
		}
		if want > 262144 {
			want = 262144
		}
		if got.EffectiveInputWindow != 1000000 || got.EffectiveOutputCap != want {
			t.Fatalf("budget %d: %+v", budget, got)
		}
	}
	agent := models.LLMConfig{Provider: models.ProviderOpenAICompatible, Model: "qwen4-max", ContextWindow: 32000, DefaultMaxTokens: 9999999}
	got := Resolve(agent)
	if got.EffectiveInputWindow != 32000 || got.EffectiveOutputCap >= 32000 {
		t.Fatalf("manual lower cap: %+v", got)
	}
}

func TestManagedQwen4MaxUsesReportedLimits(t *testing.T) {
	for _, tc := range []struct {
		name          string
		input, output int
	}{
		{"above native limits", 1500000, 300000},
		{"current hosted limits", 1000000, 8192},
	} {
		t.Run(tc.name, func(t *testing.T) {
			agent := models.LLMConfig{
				Provider:                models.ProviderOpenAICompatible,
				PresetSlug:              "openvibely",
				Model:                   "qwen4-max",
				ProviderContextWindow:   tc.input,
				ProviderMaxOutputTokens: tc.output,
				DefaultMaxTokens:        tc.output,
			}
			got := Resolve(agent)
			if got.ProviderInputWindow != tc.input || got.EffectiveInputWindow != tc.input || got.ProviderOutputWindow != tc.output || got.EffectiveOutputCap != tc.output {
				t.Fatalf("reported limits overridden: %+v", got)
			}
			agent.ContextWindow = 64000
			agent.DefaultMaxTokens = 4096
			got = Resolve(agent)
			if got.EffectiveInputWindow != 64000 || got.EffectiveOutputCap != 4096 {
				t.Fatalf("manual lower limits ignored: %+v", got)
			}
		})
	}
}

func TestGigaChat4ContextLimits(t *testing.T) {
	for _, model := range []string{"ai-sage/GigaChat4-37B-A4B", "ai-sage/GigaChat4-708B-A41B"} {
		for _, cap := range []int{0, 65536, 2097152} {
			agent := models.LLMConfig{Provider: models.ProviderOpenAICompatible, Model: model, ContextWindow: cap}
			got := Resolve(agent)
			want := 1048576
			if cap > 0 && cap < want {
				want = cap
			}
			if got.ProviderInputWindow != 1048576 || got.EffectiveInputWindow != want {
				t.Fatalf("%s cap %d: %+v", model, cap, got)
			}
			if got.ProviderOutputWindow != DefaultReservedOutputTokens || got.EffectiveOutputCap != DefaultReservedOutputTokens {
				t.Fatalf("inferred output limit: %+v", got)
			}
			SyncProviderFromCatalog(&agent)
			if agent.ProviderMaxOutputTokens != 0 {
				t.Fatal("inferred provider output maximum")
			}
			agent.ProviderMaxOutputTokens = 32768
			agent.DefaultMaxTokens = 24576
			if got := Resolve(agent); got.EffectiveOutputCap != 24576 {
				t.Fatalf("configured output cap ignored: %+v", got)
			}
			agent.ProviderContextWindow = 32768
			if got := Resolve(agent); got.EffectiveInputWindow != 32768 {
				t.Fatalf("server limit ignored: %+v", got)
			}
		}
	}
	for _, model := range []string{"custom-gigachat", "GigaChat4-37B-A4B", "ai-sage/GigaChat4-other"} {
		if got := Resolve(models.LLMConfig{Provider: models.ProviderOpenAICompatible, Model: model}); got.EffectiveInputWindow != DefaultOpenAICompatibleContextWindow {
			t.Fatalf("alias received special context: %+v", got)
		}
	}
}
