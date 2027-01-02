package pages

import (
	"net/http"
	"testing"
)

func TestBrowserComponent_MemoryCuratorHookTogglePreservesContract(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	// The hook renderer and serializer are private to the AgentsContent script.
	server := fragmentFixture(t, AgentsContent(nil, nil), http.NotFoundHandler())
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL, "memory-hook-toggle", func(browser *composerFocusCDP) {
		browser.waitFor("hook renderer", `typeof buildLifecycleHookRow`, "function")
		result := browser.evaluate(`(function() {
 lifecycleProtectedAgent = true;
 lifecycleHooksState = [{id:'recall',when:'route_task',skill_key:'recall_memory',blocking:false,enabled:true,output_contract:'selected_memories'}];
 renderLifecycleHooks();
 const row = document.querySelector('#lifecycle_hooks_list [data-hook-idx]');
 const enabled = row.querySelector('[data-hook-field="enabled"]');
 const contract = row.querySelector('[data-hook-field="output_contract"]');
 if (enabled.disabled || !contract.disabled || contract.value !== 'selected_memories') return 'invalid controls';
 for (const value of [false, true]) {
 enabled.click();
 if (enabled.checked !== value) return "toggle failed";
 const saved = collectLifecycleHooksFromDOM()[0];
 if (saved.enabled !== value || saved.output_contract !== 'selected_memories' || saved.skill_key !== 'recall_memory') return 'invalid payload';
 }
 return 'ok';
 })()`)
		if result != "ok" {
			t.Fatalf("Memory Curator toggle: %s", result)
		}
	})
}
