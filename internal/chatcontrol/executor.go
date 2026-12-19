package chatcontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"

	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
)

// RuntimeActionHandler executes a chat action for a given input payload.
type RuntimeActionHandler func(ctx context.Context, input json.RawMessage) (string, error)

// BuildRuntimeToolExecutor creates a runtime-tools executor with centralized
// policy gating and handler dispatch.
func BuildRuntimeToolExecutor(mode models.ChatMode, surface Surface, handlers map[string]RuntimeActionHandler) llmcontracts.RuntimeToolExecutor {
	return buildRuntimeToolExecutor(mode, surface, handlers, false, nil)
}

// BuildRuntimeToolExecutorForActions creates an executor for a partial runtime
// bundle. Calls for actions outside allowedActions fall through so later
// composite executors can handle them.
func BuildRuntimeToolExecutorForActions(mode models.ChatMode, surface Surface, handlers map[string]RuntimeActionHandler, allowedActions map[string]bool) llmcontracts.RuntimeToolExecutor {
	return buildRuntimeToolExecutor(mode, surface, handlers, false, allowedActions)
}

// BuildLifecycleRuntimeToolExecutor creates an executor for protected lifecycle agents.
// It allows lifecycle-only actions that are intentionally hidden from ordinary chat turns.
func BuildLifecycleRuntimeToolExecutor(mode models.ChatMode, surface Surface, handlers map[string]RuntimeActionHandler) llmcontracts.RuntimeToolExecutor {
	return buildRuntimeToolExecutor(mode, surface, handlers, true, nil)
}

func isExternalRuntimeTool(name string) bool {
	return strings.EqualFold(strings.TrimSpace(name), "memory_view")
}

func normalizedActionSet(actions map[string]bool) map[string]bool {
	if len(actions) == 0 {
		return nil
	}
	out := make(map[string]bool, len(actions))
	for action, allowed := range actions {
		name := strings.ToLower(strings.TrimSpace(action))
		if name == "" || !allowed {
			continue
		}
		out[name] = true
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

type discoveryScopeKey struct{}

// WithDiscoveryScope limits duplicate empty searches to the same reachable copies.
func WithDiscoveryScope(ctx context.Context, projects []string) context.Context {
	return context.WithValue(ctx, discoveryScopeKey{}, strings.Join(projects, "\x00"))
}

func buildRuntimeToolExecutor(mode models.ChatMode, surface Surface, handlers map[string]RuntimeActionHandler, includeLifecycleOnly bool, allowedActions map[string]bool) llmcontracts.RuntimeToolExecutor {
	allowed := normalizedActionSet(allowedActions)
	var cacheMu sync.Mutex
	var cachedScope string
	emptyListTasks := make(map[string]string)
	return func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
		toolName := strings.ToLower(strings.TrimSpace(name))
		if toolName == "" {
			return "", false, false, nil
		}
		if allowed != nil && !allowed[toolName] {
			return "", false, false, nil
		}

		if actionErr := isAllowed(toolName, mode, surface, includeLifecycleOnly); actionErr != nil {
			// If the tool is not in the chatcontrol registry at all, return
			// handled=false so the provider's base executor can handle it
			// (e.g. grep_search, read_file, list_files are provider-native
			// file tools, not chatcontrol actions).
			if actionErr.Code == "unknown_action" {
				return "", false, false, nil
			}
			LogGating(toolName, mode, surface, false)
			return actionErr.Message, true, true, nil
		}
		LogGating(toolName, mode, surface, true)

		handler, ok := handlers[toolName]
		if !ok {
			msg := fmt.Sprintf("{\"code\":\"handler_missing\",\"action\":%q,\"surface\":%q,\"message\":\"Action is registered but no runtime handler is wired for this surface.\"}", toolName, surface)
			return msg, true, true, nil
		}

		var listTasksInputKey string
		var searchCache map[string]string
		if toolName == "list_tasks" {
			listTasksInputKey = canonicalListTasksRuntimeInput(input)
			scope, _ := ctx.Value(discoveryScopeKey{}).(string)
			cacheMu.Lock()
			if scope != cachedScope {
				emptyListTasks = make(map[string]string)
				cachedScope = scope
			}
			// In-flight searches can only populate the cache they started with.
			searchCache = emptyListTasks
			previousOutput, ok := searchCache[listTasksInputKey]
			cacheMu.Unlock()
			if ok {
				return markDuplicateNoopDiscovery(previousOutput), true, false, nil
			}
		}

		output, err := handler(ctx, input)
		if err != nil {
			return "", true, true, err
		}
		if toolName == "list_tasks" {
			empty := isEmptyExhaustedDiscoveryOutput(output)
			cacheMu.Lock()
			if empty {
				searchCache[listTasksInputKey] = output
			} else {
				delete(searchCache, listTasksInputKey)
			}
			cacheMu.Unlock()
		} else if def := Get(toolName); def != nil && def.Access == AccessWrite {
			cacheMu.Lock()
			emptyListTasks = make(map[string]string)
			cacheMu.Unlock()
		}
		return output, true, false, nil
	}
}

func canonicalListTasksRuntimeInput(input json.RawMessage) string {
	payload := strings.TrimSpace(string(input))
	if payload == "" {
		payload = "{}"
	}
	var request struct {
		ProjectID   string `json:"project_id,omitempty"`
		Query       string `json:"query"`
		Category    string `json:"category"`
		Status      string `json:"status"`
		MergeStatus string `json:"merge_status"`
		Limit       int    `json:"limit"`
		Offset      int    `json:"offset"`
	}
	if err := json.Unmarshal([]byte(payload), &request); err != nil {
		return payload
	}
	limit := request.Limit
	if limit <= 0 {
		limit = 20
	}
	if limit > 50 {
		limit = 50
	}
	offset := request.Offset
	if offset < 0 {
		offset = 0
	}
	encoded, err := json.Marshal(struct {
		ProjectID   string `json:"project_id,omitempty"`
		Query       string `json:"query"`
		Category    string `json:"category"`
		Status      string `json:"status"`
		MergeStatus string `json:"merge_status"`
		Limit       int    `json:"limit"`
		Offset      int    `json:"offset"`
	}{
		ProjectID:   strings.TrimSpace(request.ProjectID),
		Query:       strings.TrimSpace(request.Query),
		Category:    strings.ToLower(strings.TrimSpace(request.Category)),
		Status:      strings.ToLower(strings.TrimSpace(request.Status)),
		MergeStatus: strings.ToLower(strings.TrimSpace(request.MergeStatus)),
		Limit:       limit,
		Offset:      offset,
	})
	if err != nil {
		return payload
	}
	return string(encoded)
}

func isEmptyExhaustedDiscoveryOutput(output string) bool {
	var result struct {
		UnavailableServers []string        `json:"unavailable_servers"`
		OK                 bool            `json:"ok"`
		Tasks              json.RawMessage `json:"tasks"`
		Total              int             `json:"total"`
		HasMore            bool            `json:"has_more"`
	}
	if err := json.Unmarshal([]byte(output), &result); err != nil || !result.OK || result.Total != 0 || result.HasMore || len(result.UnavailableServers) > 0 {
		return false
	}
	var tasks []json.RawMessage
	return json.Unmarshal(result.Tasks, &tasks) == nil && len(tasks) == 0
}

func markDuplicateNoopDiscovery(output string) string {
	var result map[string]any
	if err := json.Unmarshal([]byte(output), &result); err != nil {
		return output
	}
	result["duplicate_noop"] = true
	result["note"] = "Identical list_tasks parameters already returned no tasks with total=0 and has_more=false in this run; do not repeat this no-op discovery or try alternate lifecycle filters for the same query."
	encoded, err := json.Marshal(result)
	if err != nil {
		return output
	}
	return string(encoded)
}

// ValidateHandlerCoverage verifies that all runtime tool definitions for the
// context have registered handlers. Used by tests to prevent drift.
func ValidateHandlerCoverage(mode models.ChatMode, surface Surface, includeThreadTools bool, handlers map[string]RuntimeActionHandler) error {
	defs := ToolDefsForContext(mode, surface, includeThreadTools)
	missing := make([]string, 0)
	for _, d := range defs {
		if isExternalRuntimeTool(d.Name) {
			continue
		}
		if _, ok := handlers[d.Name]; !ok {
			missing = append(missing, d.Name)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return fmt.Errorf("missing runtime handlers for %s/%s: %s", surface, mode, strings.Join(missing, ", "))
}
