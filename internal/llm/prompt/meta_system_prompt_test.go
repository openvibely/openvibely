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
	for _, model := range []string{"", "deepseek-v4", "gpt-6-astra", "claude-sonnet-5", "amuse-model", "muse", "vendor/not-muse-ember", "muse-vendor/other-model"} {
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
