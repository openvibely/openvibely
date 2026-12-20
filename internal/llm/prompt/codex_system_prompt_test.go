package prompt

import (
	"crypto/sha256"
	"fmt"
	"github.com/openvibely/openvibely/internal/models"
	"strings"
	"sync"
	"testing"
)

func TestCodexPromptMatchesSnapshot(t *testing.T) {
	// Hashes of the actual cached templates, excluding surrounding whitespace.
	for model, want := range map[string]string{
		"gpt-6.3-astra":     "6e6fec53f844610a8e2283eb363f6796ac96ae04a6ac9cdbaab04edc1b968655",
		"gpt-6.2-astra":     "352874c1758867ea0bdc2dabd3362df33342ba24d46bac360b4ad7bc9f1a42f8",
		"gpt-6.2-sol":       "fe5b2de478b7122e403f936d5994a8bb08e104281c9604ac5cd3391f4886cea5",
		"gpt-6-astra":       "44f0750eeca334d50226166d28657e7013e00480a038fb03d0106023161c4dea",
		"gpt-6-sol":         "6e61d417b2c660f88f59b8be32933df8ed5e21240058ded907e8e3ecfbf2ea5a",
		"gpt-6-luna":        "49c4958e931333ee6a703ecb258a44ffb46f07f40e0a167a663de04dfdfa6ef1",
		"gpt-reserve":       "0972574f9d43b6c30321624b9ba5eec3a47db32251b7ba6d94807bf5295170e3",
		"gpt-5.6-sol":       "0972574f9d43b6c30321624b9ba5eec3a47db32251b7ba6d94807bf5295170e3",
		"gpt-5.6-terra":     "0972574f9d43b6c30321624b9ba5eec3a47db32251b7ba6d94807bf5295170e3",
		"gpt-6.1-sol":       "c2bbf87f723d3d917512961ab76bea218779383231587005b8d7ea61e6d5e50c",
		"gpt-6.1-terra":     "44f0750eeca334d50226166d28657e7013e00480a038fb03d0106023161c4dea",
		"gpt-5.6-luna":      "0972574f9d43b6c30321624b9ba5eec3a47db32251b7ba6d94807bf5295170e3",
		"gpt-5.5":           "3d7984a1671ad1c65f6bd7732f03b69eb96b616cd7fa7390eb5e5ca04d06cf49",
		"codex-auto-review": "0972574f9d43b6c30321624b9ba5eec3a47db32251b7ba6d94807bf5295170e3",
	} {
		if got := fmt.Sprintf("%x", sha256.Sum256([]byte(codexSnapshot(model)))); got != want {
			t.Errorf("%s: prompt differs from Codex snapshot: %s", model, got)
		}
	}
	if CodexSystemPrompt("unknown-model") != CodexSystemPrompt("gpt-reserve") {
		t.Fatal("unknown model must use reserve template")
	}
}

func TestEveryCatalogCodexPromptProfileIsEmbedded(t *testing.T) {
	seen := map[models.PromptProfile]bool{}
	for _, spec := range models.ProviderModels(models.ProviderOpenAI) {
		if seen[spec.PromptProfile] {
			continue
		}
		seen[spec.PromptProfile] = true
		if _, err := codexPrompts.ReadFile(string(spec.PromptProfile)); err != nil {
			t.Errorf("model %s prompt profile %q is not embedded: %v", spec.ID, spec.PromptProfile, err)
		}
	}
}

func TestCodexPromptContextAndModes(t *testing.T) {
	base := CodexSystemPrompt("gpt-6-astra")
	got := BuildCodexAgentSystemPrompt("gpt-6-astra", "PROJECT_CONTEXT", "/tmp/.worktrees/task_123")
	for _, want := range []string{base, "PROJECT_CONTEXT"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q", want)
		}
	}
	followup := BuildCodexChatSystemPrompt("gpt-6-astra", true, models.ChatModeOrchestrate, "FOLLOWUP_CONTEXT", false)
	if followup != base+taskFollowupConstraints+recurringTaskInstructions+"\nFOLLOWUP_CONTEXT" {
		t.Fatal("follow-up lost base or application context")
	}
	for _, mode := range []models.ChatMode{models.ChatModePlan, models.ChatModeOrchestrate} {
		if BuildCodexChatSystemPrompt("gpt-6-astra", false, mode, "CONTEXT", false) != BuildChatSystemPrompt(false, mode, "CONTEXT", false) {
			t.Fatalf("ordinary chat changed for %s", mode)
		}
	}
	if BuildAgentSystemPrompt("") != AgentSystemPrompt+recurringTaskInstructions {
		t.Fatal("other providers changed")
	}
}

func TestCodexPromptUsesOpenVibelyTools(t *testing.T) {
	for _, spec := range models.ProviderModels(models.ProviderOpenAI) {
		model := spec.ID
		prompt := CodexSystemPrompt(model)
		for _, unavailable := range []string{"apply_patch", "functions.exec", "exec_command", "request_user_input_async", "send_user_message_async", "multi_tool_use.parallel", "ALL_TOOLS", "skills.list", "skills.read", "skill://", "`cmd`", "codex_apps", "tool_search", "list_mcp_resources", "list_mcp_resource_templates", "ImageGen", "auto-review rejection"} {
			if strings.Contains(prompt, unavailable) {
				t.Errorf("%s references unavailable %s", model, unavailable)
			}
		}
	}
}

func TestGPT62RuntimeToolInstructions(t *testing.T) {
	for _, model := range []string{"gpt-6.2-astra", "gpt-6.2-sol"} {
		prompt := BuildCodexAgentSystemPrompt(model, "")
		for _, want := range []string{"skills_list", "skill_view", "view_handle as handle", "file_path", "the `command` argument", "tools attached to this request", "`generate_image`", "report the reason it gives"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("%s missing %q", model, want)
			}
		}
	}
}

func TestCodexPromptConcurrentCachePreservesContent(t *testing.T) {
	models := []string{"gpt-6-astra", "gpt-6.1-sol", "gpt-5.3-codex", "unknown-one", "unknown-two"}
	var wg sync.WaitGroup
	for _, model := range models {
		want := adaptCodexTools(codexSnapshot(model))
		for n := 0; n < 10; n++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if got := CodexSystemPrompt(model); got != want {
					t.Errorf("%s: cached prompt changed", model)
				}
			}()
		}
	}
	wg.Wait()
	count := 0
	adaptedCodexPrompts.entries.Range(func(key, value any) bool { count++; return true })
	entries, err := codexPrompts.ReadDir("codex")
	if err != nil {
		t.Fatal(err)
	}
	if count > len(entries) {
		t.Fatalf("cache has %d entries for %d bundled prompts", count, len(entries))
	}
}
