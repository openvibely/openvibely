package prompt

import (
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestCompatibleMusePromptSelection(t *testing.T) {
	for _, model := range []string{"muse-ember-1.1", "meta/muse-ember-1.1:free", "router/meta/muse-spark-1.3-contributor", " MUSE-WONDER-1.0 ", "muse-glimmer:latest"} {
		t.Run(model, func(t *testing.T) {
			got := BuildCompatibleAgentSystemPrompt(model, "PROJECT_CONTEXT")
			if !strings.Contains(got, MetaAgentSystemPrompt) || !strings.Contains(got, "PROJECT_CONTEXT") || !strings.Contains(got, recurringTaskInstructions) {
				t.Fatal("Muse task lost its prompt or application context")
			}
			got = BuildCompatibleChatSystemPrompt(model, true, models.ChatModeOrchestrate, "FOLLOWUP_CONTEXT", false)
			if got != MetaAgentSystemPrompt+taskFollowupConstraints+recurringTaskInstructions+"\nFOLLOWUP_CONTEXT" {
				t.Fatal("Muse follow-up lost its prompt or constraints")
			}
		})
	}
	for _, model := range []string{"", "deepseek-v4", "amuse-model", "muse", "vendor/not-muse-ember", "muse-vendor/other-model"} {
		if got := BuildCompatibleAgentSystemPrompt(model, "CONTEXT"); got != BuildAgentSystemPrompt("CONTEXT") {
			t.Errorf("non-Muse model %q changed", model)
		}
		if got := BuildCompatibleChatSystemPrompt(model, true, models.ChatModeOrchestrate, "CONTEXT", false); got != BuildChatSystemPrompt(true, models.ChatModeOrchestrate, "CONTEXT", false) {
			t.Errorf("non-Muse follow-up %q changed", model)
		}
	}
	for _, mode := range []models.ChatMode{models.ChatModePlan, models.ChatModeOrchestrate} {
		for _, restrict := range []bool{false, true} {
			if got := BuildCompatibleChatSystemPrompt("muse-ember-1.1", false, mode, "CONTEXT", restrict); got != BuildChatSystemPrompt(false, mode, "CONTEXT", restrict) {
				t.Fatalf("non-coding mode %s changed", mode)
			}
		}
	}
}

func TestMetaPromptUsesOVRuntime(t *testing.T) {
	for _, want := range []string{"powered by a Meta Muse model", "A progress update is not a final answer", "keep working on the open task in the same turn", "old_string", "new_string", "use process", "list_files", "Work in the provided task worktree"} {
		if !strings.Contains(MetaAgentSystemPrompt, want) {
			t.Errorf("missing %q", want)
		}
	}
	for _, unwanted := range []string{"{{", "muse.", "write_todos", "automatically delivered", "will wake you", "setsid", "narrow terminal", "displayed on a CLI"} {
		if strings.Contains(MetaAgentSystemPrompt, unwanted) {
			t.Errorf("unsupported runtime assumption %q", unwanted)
		}
	}
}

func TestCompatibleSupportedModelPrompts(t *testing.T) {
	cases := []struct{ model, family string }{
		{"beam-contributor", "generic"}, {"deepseek-v4-pro", "generic"},
		{"deepseek-v4.1-flash-1017", "generic"}, {"minimax-m3", "generic"},
		{"minimax-m3.1-flash", "generic"}, {"muse-spark-1.3-contributor", "muse"},
		{"muse-wonder-1.0", "muse"}, {"qwen4-max", "generic"},
		{"qwen3.8-flash", "generic"}, {"glm-5.3", "generic"},
		{"glm-5.3-flash", "generic"}, {"gemini-4-neon", "google"},
		{"kimi-k3.1-pro", "generic"}, {"ergo-1.0", "generic"},
		{"claude-opus-5.5", "anthropic"}, {"claude-haiku-5.5", "anthropic"},
		{"gpt-6.2-sol", "codex"}, {"gpt-6-luna", "codex"},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			base := AgentSystemPrompt
			switch tc.family {
			case "muse":
				base = MetaAgentSystemPrompt
			case "codex":
				base = CodexSystemPrompt(tc.model)
			case "anthropic":
				base = anthropicSnapshot(tc.model)
			case "google":
				base = GoogleBasePrompt(tc.model, true, nil)
			}
			followupBase := base
			for _, model := range []string{tc.model, "router/vendor/" + tc.model + ":free"} {
				if got := BuildCompatibleAgentSystemPrompt(model, "PROJECT"); got != buildAgentSystemPrompt(base, "PROJECT") {
					t.Fatalf("task prompt mismatch for %s", model)
				}
				if got := BuildCompatibleChatSystemPrompt(model, true, models.ChatModeOrchestrate, "CONTEXT", false); got != buildChatSystemPrompt(followupBase, true, models.ChatModeOrchestrate, "CONTEXT", false) {
					t.Fatalf("follow-up mismatch for %s", model)
				}
				for _, mode := range []models.ChatMode{models.ChatModePlan, models.ChatModeOrchestrate} {
					if got := BuildCompatibleChatSystemPrompt(model, false, mode, "CONTEXT", false); got != BuildChatSystemPrompt(false, mode, "CONTEXT", false) {
						t.Fatalf("ordinary chat changed for %s", model)
					}
				}
			}
		})
	}
}

func TestCompatibleGeminiFollowupMatchesNativePrompt(t *testing.T) {
	for _, model := range []string{"gemini-4-neon", "gemini-4-hydrogen", "gemini-4-argon", "gemini-4-carbon", "gemini-3.8-flash"} {
		t.Run(model, func(t *testing.T) {
			want := BuildGoogleChatSystemPrompt(GoogleBasePrompt(model, true, nil), true, models.ChatModeOrchestrate, "CONTEXT", false)
			got := BuildCompatibleChatSystemPrompt(model, true, models.ChatModeOrchestrate, "CONTEXT", false)
			if got != want {
				t.Fatal("compatible Gemini follow-up differs from native autonomous prompt")
			}
			if !strings.Contains(got, "Work autonomously on the assigned task") {
				t.Fatal("follow-up lost autonomous guidance")
			}
		})
	}
}

func TestCompatibleHydrogenToolGuidanceMatchesNative(t *testing.T) {
	for _, tools := range [][]string{nil, {"shell"}, {"read_file", "shell"}, {"read_file", "code_search"}} {
		base := GoogleBasePrompt("gemini-4-hydrogen", true, tools)
		if got, want := BuildCompatibleAgentSystemPromptWithTools("gemini-4-hydrogen", "PROJECT", tools), BuildGoogleAgentSystemPrompt(base, "PROJECT"); got != want {
			t.Fatalf("task differs from native prompt for tools %v", tools)
		}
		if got, want := BuildCompatibleChatSystemPrompt("gemini-4-hydrogen", true, models.ChatModeOrchestrate, "CONTEXT", false, tools...), BuildGoogleChatSystemPrompt(base, true, models.ChatModeOrchestrate, "CONTEXT", false); got != want {
			t.Fatalf("follow-up differs from native prompt for tools %v", tools)
		}
	}
}
