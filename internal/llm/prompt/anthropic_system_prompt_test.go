package prompt

import (
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
)

func TestAnthropicAgentSystemPrompt(t *testing.T) {
	got := BuildAnthropicAgentSystemPrompt("claude-sonnet-5", "PROJECT_CONTEXT", "/tmp/.worktrees/task_123")
	for _, want := range []string{
		AnthropicAgentSystemPrompt,
		"check with the user before proceeding",
		"If you notice that you wrote insecure code, immediately fix it.",
		"Don't implement until the user agrees.",
		"start the dev server and use the feature in a browser",
		"read_file, edit_file, write_file, list_files, grep_search",
		"PROJECT_CONTEXT",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing instruction %q", want)
		}
	}
	for _, unwanted := range []string{"After editing ANY code file", "If you notice insecure code, fix it immediately.", "/help", "TodoWrite", "Claude Code is available"} {
		if strings.Contains(got, unwanted) {
			t.Errorf("unexpected legacy or CLI-only instruction %q", unwanted)
		}
	}
	if got := BuildAgentSystemPrompt(""); got != AgentSystemPrompt+recurringTaskInstructions {
		t.Fatal("provider-neutral base prompt changed")
	}
}

func TestEveryCatalogAnthropicPromptProfileIsEmbedded(t *testing.T) {
	for _, spec := range models.ProviderModels(models.ProviderAnthropic) {
		data, err := anthropicPrompts.ReadFile(string(spec.PromptProfile))
		if err != nil {
			t.Errorf("%s prompt profile %q: %v", spec.ID, spec.PromptProfile, err)
			continue
		}
		got := BuildAnthropicAgentSystemPrompt(spec.ID, "")
		if !strings.Contains(got, string(data)) {
			t.Errorf("%s does not use its catalog prompt", spec.ID)
		}
	}
}

func TestAnthropicChatSystemPrompt(t *testing.T) {
	got := BuildAnthropicChatSystemPrompt("claude-sonnet-5", true, models.ChatModeOrchestrate, "FOLLOWUP_CONTEXT", false)
	want := AnthropicAgentSystemPrompt + taskFollowupConstraints + recurringTaskInstructions + "\nFOLLOWUP_CONTEXT"
	if got != want {
		t.Fatal("follow-up must use Anthropic base and preserve application constraints and context")
	}
	for _, mode := range []models.ChatMode{models.ChatModePlan, models.ChatModeOrchestrate} {
		for _, restrict := range []bool{false, true} {
			got := BuildAnthropicChatSystemPrompt("claude-sonnet-5", false, mode, "CHAT_CONTEXT", restrict)
			want := BuildChatSystemPrompt(false, mode, "CHAT_CONTEXT", restrict)
			if got != want {
				t.Fatalf("non-coding chat changed for mode %s", mode)
			}
		}
	}
}

func TestOpus56PromptProfile(t *testing.T) {
	const model = "claude-opus-5-6"
	snapshot := anthropicSnapshot(model)
	data, err := anthropicPrompts.ReadFile(string(models.PromptProfileClaudeOpus56))
	if err != nil {
		t.Fatal(err)
	}
	if snapshot != string(data) {
		t.Fatal("expected the standalone Opus 5.6 prompt profile")
	}
	for _, want := range []string{"read_file, edit_file, write_file, list_files, grep_search", "shell", "The training of Opus 5.6 included measures", "# Context management"} {
		if !strings.Contains(snapshot, want) {
			t.Errorf("missing Opus 5.6 instruction %q", want)
		}
	}
	for _, unwanted := range []string{"in a terminal", "permission mode", "Hooks may", "<pasted_content>", "# Session-specific guidance", "via Skill", "# Memory", ".claude/projects", "# Environment", "/fast"} {
		if strings.Contains(snapshot, unwanted) {
			t.Errorf("unexpected Claude Code instruction %q", unwanted)
		}
	}
	for _, other := range []string{"claude-opus-5-5", "claude-sonnet-5-5", "unknown"} {
		if anthropicSnapshot(other) != AnthropicAgentSystemPrompt {
			t.Errorf("unexpected prompt for %s", other)
		}
	}
	if got := BuildAnthropicChatSystemPrompt(model, true, models.ChatModeOrchestrate, "FOLLOWUP_CONTEXT", false); got != snapshot+taskFollowupConstraints+recurringTaskInstructions+"\nFOLLOWUP_CONTEXT" {
		t.Error("Opus 5.6 follow-up lost its profile or application instructions")
	}
}
