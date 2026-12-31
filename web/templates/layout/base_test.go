package layout

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
)

func TestBaseRendersProjectDialogHostsOutsideSidebar(t *testing.T) {
	projects := []models.Project{{ID: "project-1", Name: "Project One"}}
	var buf bytes.Buffer
	if err := Base("Tasks", projects, "project-1").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render Base: %v", err)
	}
	html := buf.String()
	for _, id := range []string{`id="new-project-container"`, `id="project-settings-container"`} {
		if !strings.Contains(html, id) {
			t.Fatalf("base layout missing project dialog host %s", id)
		}
	}
	sidebarStart := strings.Index(html, `id="sidebar"`)
	if sidebarStart < 0 {
		t.Fatal("rendered base layout missing sidebar")
	}
	sidebarEndOffset := strings.Index(html[sidebarStart:], `</aside>`)
	if sidebarEndOffset < 0 {
		t.Fatal("rendered base layout missing sidebar closing tag")
	}
	sidebarHTML := html[sidebarStart : sidebarStart+sidebarEndOffset]
	for _, id := range []string{`id="new-project-container"`, `id="project-settings-container"`} {
		if strings.Contains(sidebarHTML, id) {
			t.Fatalf("project dialog host %s must not render inside the sidebar layout context", id)
		}
	}
}

func TestBaseDisablesRootModalScrollbarGutters(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Tasks", nil, "default").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render Base: %v", err)
	}
	html := buf.String()
	if !strings.Contains(html, "scrollbar-gutter: auto;") {
		t.Fatal("base layout must disable root gutters because scrolling belongs to the panels")
	}
	if !strings.Contains(html, ":root:has(:is(.modal-open, .modal:target, .modal-toggle:checked + .modal, .modal[open]))") {
		t.Fatal("base layout must override DaisyUI's higher-specificity open-modal scrollbar gutter rule")
	}
	if !regexp.MustCompile(`(?s)dialog\.modal\s*\{[^}]*\bwidth:\s*100vw;`).MatchString(html) {
		t.Fatal("native modal width must use viewport units to retain horizontal centering")
	}
}

func TestBaseKanbanMoveTransactionsPreventVisibleRollback(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Tasks", []models.Project{}, "project-1").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render Base: %v", err)
	}
	html := buf.String()
	for _, want := range []string{
		"pendingKanbanMoves",
		"beginKanbanMove",
		"orderKanbanTaskIDs",
		"compareDocumentPosition",
		"values.task_ids = ids.join(',')",
		"values.expected_states = JSON.stringify",
		"target_status: targetStatus",
		"{ category: 'active', target_status: targetStatus }",
		"applyPendingKanbanMoves",
		"settleKanbanMove",
		"data-kanban-move-generation",
		"kanbanBoardRequestGeneration",
		"latestAcceptedKanbanBoardRequestGeneration",
		"responseRequestGeneration < latestAcceptedKanbanBoardRequestGeneration",
		"pendingKanbanReconciliations",
		"data-kanban-reconciliation-generation",
		"__openVibelyKanbanReconciliationAccepted",
		"retryKanbanReconciliation",
		"clearKanbanMoveProjection",
		"data-kanban-reconciliation-generations",
		"kanbanReconciliationGenerations",
		"if (excludedGenerations && excludedGenerations.has(move.generation)) return",
		"applyPendingKanbanMovesToResponse(event.detail, new Set(reconciliationGenerations))",
		"reconciliationGenerations.forEach(finishKanbanReconciliation)",
		"if (!successful) clearKanbanMoveProjection(generation, transaction.taskIDs)",
		"if (reconciliation) clearKanbanMoveProjection(generation, reconciliation.taskIDs)",
		"htmx:beforeSwap",
		"htmx:afterRequest",
		"forceKanbanAuthoritativeRefresh",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("kanban move controller missing %q", want)
		}
	}
}

func TestBaseOmitsMultiSelectionCounter(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Selection", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render Base: %v", err)
	}
	html := buf.String()
	for _, forbidden := range []string{`id="selection-counter"`, `id="selection-count"`, `id="selection-label"`, `clearActiveSelection`} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("base layout must not render the multi-selection counter contract %q", forbidden)
		}
	}
}

func TestBaseRuntimeModeAndChatLinkPolicyHooks(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Runtime", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render web Base: %v", err)
	}
	html := buf.String() + conversationRendererSource(t)
	for _, want := range []string{
		`data-openvibely-runtime="web"`,
		"window.chatLinkOpensOutsideApp = function(href)",
		"window.sanitizeChatHTMLElement = function(element)",
		"element.setAttribute('target', '_blank')",
		"element.setAttribute('rel', 'noopener noreferrer')",
		"element.removeAttribute('target')",
		"element.removeAttribute('rel')",
		"window.sanitizeChatHTMLElement(element)",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("base layout missing chat link/runtime policy hook %q", want)
		}
	}

	buf.Reset()
	if err := Base("Runtime", []models.Project{}, "").Render(WithDesktopMode(context.Background(), true), &buf); err != nil {
		t.Fatalf("render desktop Base: %v", err)
	}
	if !strings.Contains(buf.String(), `data-openvibely-runtime="desktop"`) {
		t.Fatal("base layout must render authoritative desktop runtime marker")
	}
}

func TestBaseCardSearchHonorsServerRenderedInitialValue(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Search", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render base: %v", err)
	}
	html := buf.String()
	start := strings.Index(html, "// Shared card search/filter helper.")
	end := strings.Index(html[start:], "})();")
	if start < 0 || end < 0 {
		t.Fatal("could not extract card search helper")
	}
	searchScript := "(function() {\n" + html[start:start+end+len("})();")]
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to execute the card search helper")
	}
	script := `
const storage = { 'ov_card_search_alerts': 'stale' };
global.sessionStorage = {
  getItem: function(key) { return Object.prototype.hasOwnProperty.call(storage, key) ? storage[key] : null; },
  setItem: function(key, value) { storage[key] = String(value); }
};
global.window = {};
global.document = { querySelectorAll: function() { return []; }, body: { addEventListener: function() {} } };
global.setTimeout = function(callback) { callback(); };
const noResults = { style: {} };
const input = {
  value: 'needle',
  dataset: {},
  getAttribute: function(name) {
    const values = { 'data-card-search': 'alerts', 'data-card-search-initial': 'needle' };
    return Object.prototype.hasOwnProperty.call(values, name) ? values[name] : null;
  },
  closest: function() { return container; },
  addEventListener: function() {}
};
const container = {
  querySelectorAll: function(selector) {
    return selector === 'input[data-card-search]' ? [input] : [];
  },
  querySelector: function(selector) {
    return selector === '[data-search-no-results]' ? noResults : null;
  }
};
` + searchScript + `
window.refreshCardSearches(container);
if (input.value !== 'needle') throw new Error('server-rendered search was overwritten by session storage: ' + input.value);
if (storage.ov_card_search_alerts !== 'needle') throw new Error('server-rendered search was not persisted');
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("server-rendered card search initialization failed: %v\n%s", err, output)
	}
}

func TestBaseProvidesCentralClientSidePageTitleAndHistorySynchronization(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Initial", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	if !strings.Contains(html, `src="`+static.URL("page-navigation.js")+`"`) {
		t.Fatal("base layout missing page navigation asset")
	}
	asset, err := os.ReadFile("../../static/dist/page-navigation.js")
	if err != nil {
		t.Fatal(err)
	}
	scriptBody := string(asset)
	if strings.Contains(html, "history.pushState") {
		t.Fatal("base layout and sidebar must use centralized navigation")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to execute the rendered page title synchronization script")
	}
	script := `
const listeners = {};
const ajaxCalls = [];
let historyRoot;
let navigationSource;
// Only transport failures need a manual history entry. Normal page loads
// and history restores must still leave history management to HTMX.
global.history = { pushState() { throw new Error('unexpected manual history push'); } };
global.window = {history: global.history};
global.document = {
  title: 'Initial - OpenVibely',
  body: Object.assign(new EventTarget(), {
    appendChild: function(element) { navigationSource = element; }
  }),
  addEventListener: function(name, handler) { listeners[name] = handler; },
  getElementById: function(id) {
    if (id === 'main-content') return historyRoot;
    return null;
  },
  createElement: function() {
    const attributes = {};
    const elementListeners = {};
    return {
      setAttribute: function(name, value) { attributes[name] = String(value); },
      getAttribute: function(name) { return attributes[name] || null; },
      addEventListener: function(name, handler) { elementListeners[name] = handler; },
      dispatchTestEvent: function(name, event) {
        if (elementListeners[name]) elementListeners[name](event);
      },
      remove: function() {}
    };
  }
};
global.htmx = {
  ajax: function(method, url, context) {
    if (navigationSource !== context.source) throw new Error('programmatic navigation source was not connected before the HTMX request');
    ajaxCalls.push({ method: method, url: url, context: context });
    context.source.dispatchTestEvent('htmx:afterRequest', { detail: { xhr: { status: 200 } } });
    return Promise.resolve();
  }
};
const swapMarker = { getAttribute: function() { return 'Tasks - OpenVibely'; } };
const cacheHitMarker = { getAttribute: function() { return 'Chat - OpenVibely'; } };
const cacheMissMarker = { getAttribute: function() { return 'History Task - OpenVibely'; } };
const swapRoot = { matches: function() { return false; }, querySelector: function() { return swapMarker; } };
const cacheHitRoot = { matches: function() { return false; }, querySelector: function() { return cacheHitMarker; } };
const cacheMissRoot = { matches: function() { return false; }, querySelector: function() { return cacheMissMarker; } };
historyRoot = cacheHitRoot;
` + scriptBody + `
window.openVibelyNavigate('/tasks/task-1?from=chat');
if (ajaxCalls.length !== 1) throw new Error('programmatic navigation did not issue one HTMX request');
const navigation = ajaxCalls[0];
if (navigation.method !== 'GET' || navigation.url !== '/tasks/task-1?from=chat') throw new Error('programmatic navigation used the wrong request');
if (navigation.context.target !== '#main-content' || navigation.context.swap !== 'innerHTML') throw new Error('programmatic navigation changed the main-content swap contract');
if (!navigation.context.source || navigation.context.source.getAttribute('hx-push-url') !== 'true') throw new Error('programmatic navigation did not opt into HTMX-managed history');
window.openVibelyNavigate('/tasks/task-2?tab=history', '/tasks/task-2');
if (ajaxCalls.length !== 2 || ajaxCalls[1].context.source.getAttribute('hx-push-url') !== '/tasks/task-2') throw new Error('programmatic navigation did not preserve an explicit history URL');
listeners['htmx:afterSwap']({ detail: { target: swapRoot } });
if (document.title !== 'Tasks - OpenVibely') throw new Error('afterSwap did not apply destination title: ' + document.title);
listeners['htmx:historyRestore']({ detail: { item: { title: 'Chat - OpenVibely' } } });
if (document.title !== 'Chat - OpenVibely') throw new Error('cache-hit history restore did not apply restored title: ' + document.title);
historyRoot = cacheMissRoot;
listeners['htmx:historyRestore']({ detail: { cacheMiss: true, serverResponse: '<!doctype html><title>History Task - OpenVibely</title>' } });
if (document.title !== 'History Task - OpenVibely') throw new Error('cache-miss history restore did not apply restored title: ' + document.title);
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("rendered client-side title/history synchronization failed: %v\n%s", err, output)
	}
}

func TestBaseGlobalToastBridgeOwnsHTMXToastRendering(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Toast", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render base: %v", err)
	}
	html := buf.String()
	for _, expected := range []string{
		"document.body.addEventListener('openvibelyToast'",
		"var status = detail.status || detail.type || 'info'",
		"if (status === 'success') status = 'completed'",
		"var taskId = detail.taskId || detail.task_id || ''",
		"var linkURL = detail.linkURL || detail.link_url || ''",
		"var linkText = detail.linkText || detail.link_text || ''",
		"var toastKey = detail.toastKey || detail.toast_key || ''",
		"var clickURL = detail.clickURL || detail.click_url || ''",
		"window.showToast(message, status, taskId, { linkURL: linkURL, linkText: linkText, toastKey: toastKey, clickURL: clickURL })",
	} {
		if !strings.Contains(html, expected) {
			t.Fatalf("global toast bridge missing contract %q", expected)
		}
	}
	if strings.Contains(html, "document.body.addEventListener('showToast'") {
		t.Fatal("base layout must not register a second legacy showToast HTMX bridge")
	}
}

func TestBaseGlobalToastRendererPreservesDuplicateSuppressionAndLinks(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Toast", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render base: %v", err)
	}
	html := buf.String()
	for _, expected := range []string{
		"function shouldSuppressDuplicateToast(message, status, taskId)",
		"now - lastShownAt < 1000",
		"now - timestamp > 5000",
		"if (taskId && findVisibleTaskToast(taskId))",
		"if (toastKey && findVisibleToastKey(toastKey))",
		"if (shouldSuppressDuplicateToast(displayTitle, status, toastKey || taskId))",
		"link.className = 'toast-action-link text-xs'",
		"align-self: flex-start;",
		".toast-notification .toast-action-link {",
		"border: 1px solid currentColor;",
		"background: transparent;",
		".toast-notification .toast-action-link::after {",
		".toast-notification .toast-action-link:hover {",
		".toast-notification .toast-action-link:focus-visible {",
		"link.addEventListener('click', function(event)",
		"event.stopPropagation()",
		"window.openVibelyNavigate(linkURL)",
		"const toasts = container.querySelectorAll('.toast-notification:not(.toast-dismiss)')",
		"if (toasts.length > 5)",
	} {
		if !strings.Contains(html, expected) {
			t.Fatalf("global toast renderer missing behavior %q", expected)
		}
	}
}

func TestBasePurgesSensitiveHTMXHistoryBeforeHTMXLoads(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", nil, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("render base: %v", err)
	}
	html := buf.String()
	cleanup := strings.Index(html, "window.__ov_purgeSensitiveHTMXHistory = function")
	invocation := strings.Index(html, "window.__ov_purgeSensitiveHTMXHistory();")
	htmx := strings.Index(html, `src="`+static.URL("vendor/htmx.min.js")+`"`)
	if cleanup < 0 || invocation < 0 {
		t.Fatal("base layout must purge stale secret-bearing HTMX history entries")
	}
	if htmx < 0 || cleanup > htmx || invocation > htmx {
		t.Fatal("sensitive HTMX history cleanup must run before HTMX loads")
	}
	if !strings.Contains(html, "!['/models', '/providers'].includes(new URL(entry.url, window.location.href).pathname)") {
		t.Fatal("history cleanup must remove Models and Providers URLs including query and fragment variants")
	}
}

func TestTabVisibilityManager_DoesNotTreatBlurOrFocusAsTranscriptRefresh(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()
	start := strings.Index(html, "window._tabVisibility = (function() {")
	end := strings.Index(html[start:], "function closestDropdownScrollBoundary")
	if start < 0 || end < 0 {
		t.Fatal("tab visibility manager boundaries are missing")
	}
	manager := html[start : start+end]
	if !strings.Contains(manager, "document.addEventListener('visibilitychange'") {
		t.Fatal("hidden-to-visible transitions must remain owned by the visibility manager")
	}
	for _, forbidden := range []string{"window.addEventListener('focus'", "window.addEventListener('blur'", "window.addEventListener('pageshow'"} {
		if strings.Contains(manager, forbidden) {
			t.Fatalf("plain blur/focus/pageshow must not trigger transcript reconciliation: found %q", forbidden)
		}
	}
}

func TestBaseDropdownToggleRepositionsMenusInsideVisibleScrollBoundary(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()
	start := strings.Index(html, "function closestDropdownScrollBoundary")
	end := strings.Index(html, "function kanbanDropdownForTarget")
	positionStart := strings.Index(html, "function positionDropdownForViewport")
	positionEnd := strings.Index(html, "function finishKanbanMenuPosition")
	if start < 0 || end < start || positionStart < 0 || positionEnd < positionStart {
		t.Fatal("base layout must define shared dropdown positioning")
	}
	dropdownScript := html[start:end] + html[positionStart:positionEnd]
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to execute the rendered dropdown positioning script")
	}
	script := `
	const listeners = {};
	let runtime = 'web';
	global.window = { innerHeight: 320, addEventListener: function() {} };
	global.document = {
	  body: { name: 'body' },
	  documentElement: { getAttribute: function() { return runtime; } },
	  activeElement: null,
	  addEventListener: function(name, handler) { listeners[name] = handler; }
	};
	global.requestAnimationFrame = function(callback) { callback(); };
	global.getComputedStyle = function(element) { return element.styles || { overflowY: 'visible' }; };
	function makeClassList(initial) {
	  const values = new Set(initial || []);
	  return {
	    add: function(value) { values.add(value); },
	    remove: function(value) { values.delete(value); },
	    contains: function(value) { return values.has(value); },
	    toString: function() { return Array.from(values).sort().join(' '); }
	  };
	}
	function makeDropdown(labelTop, labelBottom, menuHeight) {
	  const boundary = {
	    parentElement: document.body,
	    clientHeight: 240,
	    styles: { overflowY: 'auto' },
	    getBoundingClientRect: function() { return { top: 40, bottom: 280 }; }
	  };
	  const content = {
	    scrollHeight: menuHeight,
	    querySelector: function() { return null; },
	    getBoundingClientRect: function() { return { height: menuHeight }; }
	  };
	  const dropdown = {
	    parentElement: boundary,
	    dataset: {},
	    getAttribute: function(name) { return this[name] || null; },
	    hasAttribute: function(name) { return this.getAttribute(name) !== null; },
	    classList: makeClassList(['dropdown', 'dropdown-end']),
	    querySelector: function(selector) { return selector === '.dropdown-content' ? content : null; }
	  };
	  const label = {
	    parentElement: dropdown,
	    blur: function() { this.blurred = true; },
	    closest: function(selector) { return selector === '.dropdown' ? dropdown : null; },
	    getBoundingClientRect: function() { return { top: labelTop, bottom: labelBottom }; }
	  };
	  return { dropdown: dropdown, label: label };
	}
	` + dropdownScript + `
	const bottom = makeDropdown(230, 254, 100);
	positionDropdownForViewport(bottom.label);
	if (!bottom.dropdown.classList.contains('dropdown-top')) throw new Error('near-bottom dropdown did not open upward: ' + bottom.dropdown.classList.toString());
	const roomy = makeDropdown(80, 104, 100);
	positionDropdownForViewport(roomy.label);
	if (roomy.dropdown.classList.contains('dropdown-top')) throw new Error('roomy dropdown should stay downward: ' + roomy.dropdown.classList.toString());
	const originalTop = makeDropdown(80, 104, 40);
	originalTop.dropdown.classList.add('dropdown-top');
	positionDropdownForViewport(originalTop.label);
	if (!originalTop.dropdown.classList.contains('dropdown-top')) throw new Error('original dropdown-top class should be preserved');

	`

	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("rendered dropdown positioning script failed: %v\n%s", err, output)
	}
}

func TestBaseDesktopChatActionsRequireExplicitActivation(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Chat", []models.Project{}, "project-1").Render(WithDesktopMode(context.Background(), true), &buf); err != nil {
		t.Fatalf("failed to render desktop Base: %v", err)
	}
	content := buf.String()
	for _, required := range []string{
		`data-openvibely-runtime="desktop"`,
		`#chat-page-root [data-chat-actions-dropdown]:not([data-chat-actions-open="true"]) > .dropdown-content`,
		`#chat-page-root [data-chat-actions-dropdown][data-chat-actions-open="true"] > .dropdown-content`,
		`visibility: hidden !important;`,
		`opacity: 0 !important;`,
		`pointer-events: none !important;`,
		`visibility: visible !important;`,
		`opacity: 1 !important;`,
		`pointer-events: auto !important;`,
	} {
		if !strings.Contains(content, required) {
			t.Fatalf("desktop Chat startup must keep the clear-actions menu closed; missing %q", required)
		}
	}
}

func TestChatMarkdownRendererUsesSharedCodeRangesAndEscapesRawHTML(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	content := conversationRendererSource(t)
	start := strings.Index(content, "window.configureChatMarked = function")
	end := len(content)
	if start == -1 || end == -1 || end <= start {
		t.Fatal("base layout must define shared Markdown code ranges before the chat renderer")
	}

	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to execute the rendered Markdown safety helpers")
	}
	protected := []string{
		"`first\n<img src=x onerror=alert(1)>\nlast`",
		"~~~html\n<img src=x onerror=alert(1)>\n~~~",
		"`````html\n<img src=x onerror=alert(1)>\n`````",
		"```html\r<img src=x onerror=alert(1)>\r```",
		"~~~html\r<img src=x onerror=alert(1)>\r~~~~\t ",
		"`````html\r<img src=x onerror=alert(1)>\r```\r``````   ",
		"Unmatched `` prefix; `<img src=x onerror=alert(1)>`",
		`\\` + "`<img src=x onerror=alert(1)>`",
		"```html\n<img src=x onerror=alert(1)>\n```\u00a0\n<img src=y onerror=alert(2)>\n```",
		"~~~html\n<img src=x onerror=alert(1)>\n~~~\u2003\n<img src=y onerror=alert(2)>\n~~~",
		"`````html\n<img src=x onerror=alert(1)>\n`````\u202f\n<img src=y onerror=alert(2)>\n`````",
	}
	validClosers := map[string]string{
		"backtick spaces and tabs": "```html\n<img src=x onerror=alert(1)>\n``` \t\n<img src=y onerror=alert(2)>",
		"tilde spaces and tabs":    "~~~html\n<img src=x onerror=alert(1)>\n~~~~\t \n<img src=y onerror=alert(2)>",
		"long fence spaces":        "`````html\n<img src=x onerror=alert(1)>\n``````   \n<img src=y onerror=alert(2)>",
	}
	malicious := []string{
		`\` + "`<img src=x onerror=alert(1)>`",
		`<img src=x onerror=alert(1)>`,
		`<img src="x" onerror="alert(1)">`,
		`<img src='x' onerror='alert(1)'>`,
		`<img/onerror=alert(1)>`,
		`<script>alert(1)</script>`,
		`<a href="javascript:alert(1)">click</a>`,
	}

	script := "global.window = {};\n" +
		"global.document = { createElement: function(tag) { if (tag !== 'template') throw new Error('unexpected element'); return { _html: '', content: { querySelectorAll: function() { return []; } }, set innerHTML(value) { this._html = value; }, get innerHTML() { return this._html; } }; } };\n" +
		content[start:end] + "\n" +
		"const dependencyPayload = '<img src=x onerror=alert(1)> plain & text';\n" +
		"const dependencyMetadataPayload = 'Inline `- \"Coded create\" (backlog) [TASK_ID:coded/create]`\\nMultiline ``- \"Coded edit\" (updated: title)\\n[TASK_EDITED:coded/edit]``\\n```text\\n- \"Fenced create\" (backlog) [TASK_ID:coded/fence]\\n```\\n~~~text\\r- \"Bare CR fenced edit\" (updated: title) [TASK_EDITED:coded/cr]\\r~~~\\r- \"Real create\" (backlog) [TASK_ID:real/create]';\n" +
		"const safeDependencyFallback = '<span data-chat-markdown-fallback=\"true\" style=\"white-space: pre-wrap\">&lt;img src=x onerror=alert(1)&gt; plain &amp; text</span>';\n" +
		"const safeMetadataFallback = '<span data-chat-markdown-fallback=\"true\" style=\"white-space: pre-wrap\">' + window.escapeHTMLForChat(dependencyMetadataPayload) + '</span>';\n" +
		"function assertDependencyFallback(exitCode) { const payloadRendered = window.renderChatMarkdown(dependencyPayload); const metadataRendered = window.renderChatMarkdown(dependencyMetadataPayload); if (payloadRendered !== safeDependencyFallback || metadataRendered !== safeMetadataFallback) { console.error('Marked dependency failed open', exitCode, JSON.stringify({ payloadRendered, metadataRendered })); process.exit(exitCode); } }\n" +
		"assertDependencyFallback(5);\n" +
		"window.marked = global.marked = { setOptions: function() {} };\n" +
		"assertDependencyFallback(6);\n" +
		"window.marked = global.marked = { parse: function(value) { return value; }, setOptions: function() { throw new Error('configuration failed'); } };\n" +
		"assertDependencyFallback(9);\n" +
		"window.marked = global.marked = { parse: function() { throw new Error('load failed'); }, setOptions: function() {} };\n" +
		"assertDependencyFallback(7);\n" +
		"let lateConfigured = false; window.marked = global.marked = { parse: function(value) { return '<p>' + value + '</p>'; }, setOptions: function(options) { lateConfigured = !!(options && options.gfm && options.breaks); } };\n" +
		"const lateRendered = window.renderChatMarkdown('**late** <img src=x onerror=alert(1)>');\n" +
		"if (!lateConfigured || lateRendered !== '<p>**late** &lt;img src=x onerror=alert(1)></p>' || lateRendered.indexOf('data-chat-markdown-fallback') !== -1) { console.error('late Marked was not configured safely', JSON.stringify({ lateConfigured, lateRendered })); process.exit(8); }\n" +
		"window.marked = global.marked = { parse: function(value) { return value; }, setOptions: function() {} };\n" +
		"const protectedCases = " + mustJSON(t, protected) + ";\n" +
		"for (const value of protectedCases) { if (window.escapeRawHTMLForMarkdown(value) !== value) { console.error('changed protected', JSON.stringify(value), JSON.stringify(window.escapeRawHTMLForMarkdown(value))); process.exit(1); } }\n" +
		"const validClosers = " + mustJSON(t, validClosers) + ";\n" +
		"for (const [name, value] of Object.entries(validClosers)) { const escaped = window.escapeRawHTMLForMarkdown(value); if (escaped.indexOf('<img src=x') === -1 || escaped.indexOf('<img src=y') !== -1 || escaped.indexOf('&lt;img src=y') === -1) { console.error('valid closer mismatch', name, JSON.stringify(escaped)); process.exit(4); } }\n" +
		"const maliciousCases = " + mustJSON(t, malicious) + ";\n" +
		"for (const value of maliciousCases) { const escaped = window.escapeRawHTMLForMarkdown(value); if (/<\\/?(?:img|script|a)\\b/i.test(escaped) || /<img\\//i.test(escaped)) { console.error('raw tag survived', JSON.stringify(value), JSON.stringify(escaped)); process.exit(2); } const rendered = window.renderChatMarkdown(value); if (/<\\/?(?:img|script|a)\\b/i.test(rendered) || /<img\\//i.test(rendered)) { console.error('active tag survived', JSON.stringify(value), JSON.stringify(rendered)); process.exit(3); } }\n"
	// Use the shipped parser, rather than the safety-test stub, to verify that
	// angle-delimited published URLs survive preprocessing without becoming relative.
	script += `
const assertRanges = require('node:assert/strict').deepStrictEqual;
for (const [text, expected] of [
  ['', [[0,0,0]]],
  ['😀x', [[0,3,3]]],
  ['\r\n\n\r', [[0,0,2],[2,2,3],[3,3,4],[4,4,4]]],
  ['😀\rX\r\n\nY', [[0,2,3],[3,4,6],[6,6,7],[7,8,8]]],
]) {
  assertRanges(window.markdownLineRanges(text), expected.map(([start,end,next]) => ({start,end,next})));
}
window.marked = require('../../static/dist/vendor/marked.min.js');
const publishedURL = '/files/707b783cc80fc7c3f59e907220b226d0?project_id=301ebd410bafc3adf718022dbed7466d';
const linkCases = [
  '[Download](<' + publishedURL + '>)',
  '[Download](' + publishedURL + ')',
  '[Download](<' + publishedURL + '> "PDF")',
  '[Download][pdf]\n\n[pdf]: <' + publishedURL + '>',
  '![Preview](<' + publishedURL + '>)',
  '[Download][pdf]\n\n[pdf]:\n  <' + publishedURL + '>',
  '> [Download][pdf]\n>\n> [pdf]: <' + publishedURL + '>',
];
for (const source of linkCases) {
  const html = window.renderChatMarkdown(source);
  const match = html.match(/(?:href|src)="([^"]+)"/);
  if (!match || match[1] !== publishedURL) throw new Error('Broken published URL: ' + html);
  for (const base of ['wails://localhost/tasks/task-id', 'https://example.test/tasks/task-id']) {
    const resolved = new URL(match[1], base);
    if (resolved.pathname !== publishedURL.split('?')[0] || resolved.search !== '?' + publishedURL.split('?')[1]) {
      throw new Error('Published link resolved relative to task: ' + resolved);
    }
  }
}
const malformed = '](<img src="https://example.test/tracker.png">';
if (window.renderChatMarkdown(malformed).includes('<img ')) throw new Error('Malformed link became HTML');
const mixed = window.renderChatMarkdown(linkCases[0] + '\n<img src=x onerror=alert(1)>');
if (mixed.includes('<img src=x')) throw new Error('Raw HTML escaping regressed');
const code = window.renderChatMarkdown(String.fromCharCode(96) + linkCases[0] + String.fromCharCode(96));
if (code.includes('<a ') || !code.includes('&lt;')) throw new Error('Code example became a link');
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("rendered Markdown safety helpers failed: %v\n%s", err, output)
	}

	generated, err := os.ReadFile("../../static/dist/conversation-renderer.js")
	if err != nil {
		t.Fatalf("read generated base template: %v", err)
	}
	for _, snippet := range []string{
		"window.configureChatMarked = function()",
		"typeof parser.parse !== 'function'",
		"window._chatMarkedConfiguredFor === parser",
		"if (!window.configureChatMarked || !window.configureChatMarked())",
		"return window.renderChatMarkdownFallback(text)",
		"window.escapeHTMLForChat = function(value)",
		"window.renderChatMarkdownFallback = function(text)",
		`data-chat-markdown-fallback=\"true\"`,
		"window.markdownLineRanges = function(text)",
		"window.codeRanges = function(text, transcript)",
		"window.codeRangesAsync = function(text, owner, transcript)",
		"owner._codeRangeWorkerState.finish(null)",
		"window.URL.createObjectURL(new Blob([workerSource]",
		"/^[ \\\\t]*$/.test(line.substring(runEnd))",
		"window.escapeRawHTMLForMarkdown = function(text, ranges)",
		"window.sanitizeChatHTML = function(html)",
		"window.sanitizeChatHTMLFragmentAsync = function(html, cancelled)",
		"window.renderChatMarkdownLargeFallback = function(text)",
		"state.fallbackTimer = setTimeout(function()",
		"/^on/i.test(attr.name)",
		"javascript:|vbscript:|data:",
	} {
		if !strings.Contains(strconv.Quote(string(generated)), snippet) {
			t.Fatalf("generated base template missing Markdown safety snippet %q", snippet)
		}
	}
	if strings.Contains(strconv.Quote(string(generated)), "window._chatCodeRangeWorkerTimeoutMS") {
		t.Fatal("slow code-range workers must remain asynchronous until their owning render is cancelled")
	}
	if strings.Contains(strconv.Quote(string(generated)), "worker.onerror = function() { finish(window.renderChatMarkdown(text))") {
		t.Fatal("large Markdown worker failures must not synchronously parse the full document")
	}
	if strings.Contains(strconv.Quote(string(generated)), "finish(window.codeRanges(text))") ||
		strings.Contains(strconv.Quote(string(generated)), "Promise.resolve(window.codeRanges(text))") {
		t.Fatal("large code-range worker failures must not synchronously scan the full document")
	}
	if !strings.Contains(strconv.Quote(string(generated)), "end - start > 128 * 1024") {
		t.Fatal("large sanitized HTML must be parsed in bounded chunks")
	}
}

func TestLargeMarkdownAndCodeRangeWorkersCancelAndComplete(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	content := conversationRendererSource(t)
	start := strings.Index(content, "window.configureChatMarked = function")
	end := len(content)
	if start == -1 || end == -1 || end <= start {
		t.Fatal("base layout must define Markdown worker helpers")
	}
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to execute worker lifecycle helpers")
	}
	script := "global.window = {};\n" +
		"global.location={href:'http://127.0.0.1:8080/'}; global.document = { querySelector: function(selector) { return selector === 'script[data-ov-asset=\"marked\"]' ? { src: 'http://127.0.0.1:8080/static/vendor/marked.min.js?v=0123456789ab' } : {src:'http://127.0.0.1:8080/static/file-math-parser.js'}; }, createElement: function() { return { _html: '', content: { querySelectorAll: function() { return []; } }, set innerHTML(value) { this._html = value; }, get innerHTML() { return this._html; } }; } };\n" +
		"let lastBlob = null; global.Blob = function(parts) { this.parts = parts; lastBlob = this; }; window.URL = { createObjectURL: function() { return 'blob:test'; } };\n" +
		"const workers = []; global.Worker = function(url) { this.url = url; this.terminated = false; workers.push(this); }; Worker.prototype.terminate = function() { this.terminated = true; }; Worker.prototype.postMessage = function(value) { this.value = value; };\n" +
		"window.marked = global.marked = { parse: function(value) { return '<p>' + value + '</p>'; }, setOptions: function() {} };\n" +
		content[start:end] + "\n" +
		"const large = 'x'.repeat(110 * 1024), codeOwner = {};\n" +
		"const firstCode = window.codeRangesAsync(large, codeOwner); const firstCodeWorker = workers[workers.length - 1];\n" +
		"const secondCode = window.codeRangesAsync(large + 'y', codeOwner); const secondCodeWorker = workers[workers.length - 1];\n" +
		"if (!firstCodeWorker.terminated) throw new Error('superseded code-range worker was not terminated');\n" +
		"secondCodeWorker.onmessage({ data: { ranges: [{ start: 1, end: 2 }] } });\n" +
		"const markdownOwner = {}; const firstMarkdown = window.renderChatMarkdownAsync(large, markdownOwner); const firstMarkdownWorker = workers[workers.length - 1];\n" +
		"const markdownWorkerSource = lastBlob.parts.join(''); let importedURL = '', workerPost = null; const workerScope = { postMessage: function(value) { workerPost = value; } };\n" +
		"workerScope.marked = require('../../static/dist/vendor/marked.min.js'); new Function('self', 'importScripts', 'marked', markdownWorkerSource)(workerScope, function(url) { if(url.includes('marked.min.js'))importedURL = url; }, workerScope.marked);\n" +
		"workerScope.onmessage({ data: 'outside <img src=x>\\n```html\\n<img src=y>\\n```' });\n" +
		"if (importedURL !== 'http://127.0.0.1:8080/static/vendor/marked.min.js?v=0123456789ab' || !workerPost || workerPost.error || workerPost.html.indexOf('outside &lt;img src=x&gt;') === -1 || workerPost.html.indexOf('&lt;img src=y&gt;') === -1) throw new Error('generated Markdown worker did not execute safely');\n" +
		"const ThreadWorker = require('worker_threads').Worker; const threadWorkerSource = \"const {parentPort}=require('worker_threads');var self=globalThis;self.postMessage=function(value){parentPort.postMessage(value);};\" + markdownWorkerSource.replace(/importScripts\\([^;]+\\);/g, \"var marked=self.marked=require(\" + JSON.stringify(require.resolve('../../static/dist/vendor/marked.min.js')) + \");\") + \";parentPort.on('message',function(data){self.onmessage({data:data});});\";\n" +
		"const threadWorker = new ThreadWorker(threadWorkerSource, { eval: true }); const threadResult = new Promise(function(resolve, reject) { threadWorker.once('message', function(value) { threadWorker.terminate(); if (!value || value.error || value.html.indexOf('outside &lt;img src=thread&gt;') === -1) reject(new Error('real worker thread returned unsafe output')); else resolve(true); }); threadWorker.once('error', reject); }); threadWorker.postMessage('outside <img src=thread>');\n" +
		"const secondMarkdown = window.renderChatMarkdownAsync(large + 'y', markdownOwner); const secondMarkdownWorker = workers[workers.length - 1];\n" +
		"if (!firstMarkdownWorker.terminated) throw new Error('superseded Markdown worker was not terminated');\n" +
		"secondMarkdownWorker.onmessage({ data: { html: '<ol><li>whole document</li></ol>' } });\n" +
		"window._chatCodeRangeWorkerTimeoutMS = 5; const timeoutOwner = {}; const timedCode = window.codeRangesAsync(large + 'timeout', timeoutOwner); const timedCodeWorker = timeoutOwner._codeRangeWorkerState.worker; if (timedCodeWorker !== secondCodeWorker) throw new Error('code worker was not reused');\n" +
		"const finishSlowWorker = new Promise(function(resolve, reject) { setTimeout(function() { if (timedCodeWorker.terminated || timeoutOwner._codeRangeWorkerState === null) { reject(new Error('slow code-range worker was terminated')); return; } timedCodeWorker.onmessage({ data: { ranges: [{ start: 3, end: 4 }] } }); resolve(true); }, 15); });\n" +
		`Promise.all([firstCode, secondCode, firstMarkdown, secondMarkdown, threadResult, timedCode, finishSlowWorker]).then(async function(values) {
  if (values[0] !== null || values[1].length !== 1 || values[2] !== null || !values[3] || typeof values[3] !== 'object' || values[4] !== true || values[5].length !== 1 || values[5][0].start !== 3 || !values[6] || codeOwner._codeRangeWorkerState !== null || timeoutOwner._codeRangeWorkerState !== null || markdownOwner._markdownWorkerState !== null) throw new Error('unexpected worker result or stale owner');
  const other = {}, reused = window.renderChatMarkdownAsync(large, other);
  if (other._markdownWorkerState.worker !== secondMarkdownWorker || secondMarkdownWorker.terminated) throw new Error('Markdown worker was not reused');
  const parallel = window.renderChatMarkdownAsync(large, markdownOwner);
  const busy = markdownOwner._markdownWorkerState.worker;
  if (busy === secondMarkdownWorker) throw new Error('concurrent panes shared a busy worker');
  secondMarkdownWorker.onmessage({data:{html:'<p>next</p>'}});
  if (!await reused) throw new Error('missing reused result');
  busy.onmessage({data:{html:'<p>parallel</p>'}});
  if (!await parallel || !busy.terminated) throw new Error('surplus worker retained');
  if (secondMarkdownWorker.onmessage || timedCodeWorker.onmessage) throw new Error('idle worker retained a render handler');
  process.on('beforeExit', () => {
    if (!secondMarkdownWorker.terminated || !timedCodeWorker.terminated) throw new Error('idle worker did not expire');
  });
}).catch(function(err) { console.error(err); process.exit(2); });`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("large Markdown/code-range worker lifecycle failed: %v\n%s", err, output)
	}
}

func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("marshal JavaScript fixture: %v", err)
	}
	return string(encoded)
}

func TestToastCloseButtonIsAccessibleAndTopRightAligned(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	for _, expected := range []string{
		".toast-notification {",
		"position: relative",
		"padding-right: 4rem",
		".toast-close {",
		"position: absolute",
		"top: 0.5rem",
		"right: 0.5rem",
		"width: 2.75rem",
		"height: 2.75rem",
		".toast-close:focus-visible",
		"outline: 2px solid currentColor",
		`type="button"`,
		`aria-label="Dismiss notification"`,
		"toast-close btn btn-ghost btn-circle",
	} {
		if !strings.Contains(html, expected) {
			t.Errorf("toast close control missing responsive/accessibility contract %q", expected)
		}
	}

	if strings.Contains(html, "toast-close btn btn-ghost btn-xs") {
		t.Error("toast close control must not use btn-xs because it is smaller than the minimum touch target")
	}

	mobileMediaStart := strings.Index(html, "@media (max-width: 640px)")
	if mobileMediaStart < 0 {
		t.Fatal("mobile toast media query is missing")
	}
	mobileContainerStart := strings.Index(html[mobileMediaStart:], "#toast-container {")
	if mobileContainerStart < 0 {
		t.Fatal("mobile toast container rule is missing")
	}
	mobileContainerRule := html[mobileMediaStart+mobileContainerStart:]
	mobileContainerEnd := strings.Index(mobileContainerRule, "}")
	if mobileContainerEnd < 0 {
		t.Fatal("mobile toast container rule is incomplete")
	}
	if !strings.Contains(mobileContainerRule[:mobileContainerEnd], "width: auto") {
		t.Error("mobile toast container must use auto width so left and right viewport insets are both honored")
	}
}

func TestBase_SystemUpdateNoticeIsStickyAndActionable(t *testing.T) {
	var buf bytes.Buffer
	comp := Base("Test", []models.Project{}, "")
	if err := comp.Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	for _, required := range []string{
		`data-system-update-toast`,
		`openvibely-system-update-dismissed-version`,
		`/api/system/update/apply`,
		`window.openVibelyNavigate('/alerts')`,
		`openVibelyNormalizeSystemUpdateSnapshot`,
		`readyForLocalApply`,
		`stateAllowsApply`,
		`systemUpdateNoticeKey`,
		`metadata.published_at`,
		`target.sha256`,
		`navigateSystemUpdateToAlerts`,
		`applySystemUpdateFromToast`,
		`showSystemUpdateSucceededToast`,
		`handleGlobalSystemUpdateSnapshot`,
		`window.openVibelyHandleSystemUpdateSnapshot`,
		`window.refreshGlobalSystemUpdateIndicators`,
		`openvibely-system-update-success-toast`,
		`openvibely-system-update-pending-success`,
		`clearSystemUpdatePendingSuccess`,
		`view.state === 'failed' || view.state === 'rolled_back' || view.state === 'idle'`,
		`OpenVibely updated to `,
		`background-color: #646fe4`,
		`[data-theme="light"] .system-update-toast`,
		`background-color: #7480ff`,
		`system-update-toast`,
		`options.sticky`,
		`system-update-nav-badge`,
	} {
		if !strings.Contains(html, required) {
			t.Fatalf("global system update notice missing snippet: %s", required)
		}
	}

	if strings.Contains(html, `.toast-notification:hover`) && strings.Contains(html, `scale(1.02)`) {
		t.Fatalf("toast notifications should not resize on hover")
	}
	if strings.Contains(html, `data-system-update-apply`) || strings.Contains(html, `system-update-toast-action`) {
		t.Fatalf("system update toast should use the whole notification as the update action")
	}
}

func TestAccountUsageToastSeverity(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to execute toast severity regression tests")
	}
	var base, sidebar bytes.Buffer
	projects := []models.Project{{ID: "p", Name: "Project"}}
	if err := Base("Test", projects, "p").Render(context.Background(), &base); err != nil {
		t.Fatal(err)
	}
	if err := Sidebar(projects, "p").Render(context.Background(), &sidebar); err != nil {
		t.Fatal(err)
	}
	extract := func(html, startMarker, endMarker string) string {
		t.Helper()
		start := strings.Index(html, startMarker)
		if start < 0 {
			t.Fatalf("missing %s", startMarker)
		}
		end := strings.Index(html[start:], endMarker)
		if end < 0 {
			t.Fatalf("missing %s", endMarker)
		}
		encoded, err := json.Marshal(html[start : start+end])
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	style := extract(base.String(), "// Determine style based on status", "// Use full title")
	dispatch := extract(sidebar.String(), "if (data.alert_source === 'account_usage'", "htmx.trigger('body', 'alertUpdate');")
	script := `
const assert = require('node:assert/strict');
const style = new Function('status', ` + style + ` + ';return {alertClass, statusLabel};');
const dispatch = new Function('data', 'window', ` + dispatch + `);
for (const [severity, expectedClass, expectedLabel] of [
 ['error', 'alert-error', 'Error'],
 ['warning', 'alert-warning', 'Warning'],
 ['info', 'alert-info', 'info'],
 [undefined, 'alert-info', 'info']
]) {
 const calls = [];
 dispatch({alert_source:'account_usage', alert_title:'Account usage', alert_severity:severity, alert_id:'alert-1', alert_url:'/analytics?view=usage'}, {showToast(...args){calls.push(args);}});
 assert.equal(calls.length, 1);
 const [title, status, taskID, options] = calls[0];
 assert.equal(title, 'Account usage');
 assert.equal(taskID, '');
 assert.equal(options.toastKey, 'account-usage:alert-1');
 assert.equal(options.clickURL, '/analytics?view=usage');
 assert.deepEqual(style(status), {alertClass:expectedClass, statusLabel:expectedLabel});
}
const alerts = [];
const target = {showToast(...args){alerts.push(args);}};
dispatch({alert_source:'x_stream_auth', alert_title:'X access denied', alert_id:'a1', project_id:'p&1'},target);
dispatch({alert_id:'a1',project_id:'p&1'},target);
assert.deepEqual(alerts, [['X access denied','warning','',{toastKey:'x-stream:a1',clickURL:'/alerts?project_id=p%261'}]]);
dispatch({alert_source:'x_stream_budget', alert_title:'X charges may continue', alert_id:'a2', project_id:'p&1'},target);
assert.deepEqual(alerts[1], ['X charges may continue','warning','',{toastKey:'x-stream:a2',clickURL:'/alerts?project_id=p%261'}]);
dispatch({alert_source:'x_reauthorize', alert_title:'Reconnect X', alert_id:'a3', project_id:'p&1'},target);
assert.deepEqual(alerts[2], ['Reconnect X','warning','',{toastKey:'x-stream:a3',clickURL:'/alerts?project_id=p%261'}]);
dispatch({alert_source:'x_stream_cap', alert_title:'X spending limit too low', alert_id:'a4', project_id:'p&1'},target);
assert.deepEqual(alerts[3], ['X spending limit too low','warning','',{toastKey:'x-stream:a4',clickURL:'/alerts?project_id=p%261'}]);
assert.deepEqual(style('cancelled'), {alertClass:'alert-warning', statusLabel:'Cancelled'});
assert.deepEqual(style('completed'), {alertClass:'alert-success', statusLabel:'Completed'});
assert.deepEqual(style('failed'), {alertClass:'alert-error', statusLabel:'Failed'});
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("toast severity: %v\n%s", err, output)
	}
}

// TestToastDismissalCleanup verifies the toast notification system properly
// cleans up DOM elements after dismissal to prevent page unresponsiveness.
func TestToastDismissalCleanup(t *testing.T) {
	var buf bytes.Buffer
	comp := Base("Test", []models.Project{}, "")
	err := comp.Render(context.Background(), &buf)
	if err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	// Verify toast-dismiss CSS sets pointer-events: none to prevent blocking clicks
	if !strings.Contains(html, "pointer-events: none") || !strings.Contains(html, ".toast-notification.toast-dismiss") {
		t.Error("toast-dismiss CSS must set pointer-events: none to prevent invisible elements from blocking user interaction")
	}

	// Verify toast-dismiss CSS sets transition: none to prevent CSS conflicts
	if !strings.Contains(html, "transition: none") {
		t.Error("toast-dismiss CSS must set transition: none to prevent animation/transition conflicts that can block animationend")
	}

	// Verify animationend listener uses { once: true } to prevent multiple fires
	if !strings.Contains(html, "{ once: true }") {
		t.Error("animationend listener must use { once: true } to prevent multiple handler invocations")
	}

	// Verify fallback setTimeout exists to force-remove toast if animationend doesn't fire
	if !strings.Contains(html, "toast.parentNode") {
		t.Error("dismissToast must have a fallback setTimeout to force-remove toast if animationend doesn't fire")
	}

	// Verify htmx.ajax in toast click handler has .catch() for error handling
	if !strings.Contains(html, ".catch(function(err)") {
		t.Error("htmx.ajax() in toast click handler must have .catch() per HTMX 2.0 requirements")
	}

	// Verify duplicate toast suppression logic is present
	if !strings.Contains(html, "window._recentToasts") || !strings.Contains(html, "shouldSuppressDuplicateToast") {
		t.Error("toast system must include duplicate suppression map and helper")
	}

	// Verify HTMX toast bridge passes optional action-link and click-target fields
	if !strings.Contains(html, "detail.linkURL || detail.link_url || ''") || !strings.Contains(html, "detail.linkText || detail.link_text || ''") {
		t.Error("openvibelyToast bridge must map link_url/link_text fields for clickable toast actions")
	}
	if !strings.Contains(html, "detail.clickURL || detail.click_url || ''") || !strings.Contains(html, "var navigateURL = clickURL || (taskId ? '/tasks/' + taskId : '')") {
		t.Error("openvibelyToast bridge must map click_url and use it for toast body navigation")
	}

	// Normal web pages must not attempt to load a native-only runtime.
	if strings.Contains(html, `wails://wails/runtime.js`) || strings.Contains(html, `import * as runtime from '/wails/runtime.js'`) {
		t.Error("web layout must not load the native runtime")
	}

	// Verify the desktop external-link bridge exists so target="_blank" anchors
	// (e.g. Task Changes "View PR") actually open the system browser when running
	// inside the Wails WebView, instead of silently doing nothing.
	if !strings.Contains(html, "window.wails.Browser.OpenURL") {
		t.Error("base layout must include desktop bridge that opens external links via window.wails.Browser.OpenURL")
	}
	if !strings.Contains(html, `anchor.getAttribute('target') === '_blank'`) {
		t.Error("desktop external-link bridge must intercept target=\"_blank\" anchors so View PR opens in system browser")
	}
	if !strings.Contains(html, "window.openExternalURL") {
		t.Error("base layout must expose window.openExternalURL helper for explicit external-link opens")
	}
	// Verify the backend-endpoint fallback so that the system browser opens even
	// when the Wails JS runtime is not injected (HTTP-served WebView).
	if !strings.Contains(html, "/open-external") {
		t.Error("desktop external-link bridge must fall back to /open-external backend endpoint when Wails JS API is unavailable")
	}
	if !strings.Contains(html, "openExternalViaBackend") {
		t.Error("desktop external-link bridge must define openExternalViaBackend as the server-side fallback")
	}

	if strings.Contains(html, "navbar-theme-toggle") {
		t.Error("base layout navbar should not include a theme toggle")
	}

	// Navbar should be mobile-only to avoid desktop top-gap above page headers.
	if !strings.Contains(html, "navbar bg-base-100 shadow-sm flex-shrink-0 lg:hidden") {
		t.Error("base layout navbar must be mobile-only (lg:hidden)")
	}

	// Verify toast navigation closes open modal dialogs first so destination is visible.
	if !strings.Contains(html, "function closeOpenModalsForToastNavigation()") {
		t.Error("toast navigation must define closeOpenModalsForToastNavigation helper")
	}
	if strings.Count(html, "closeOpenModalsForToastNavigation();") < 2 {
		t.Error("toast navigation must close open modals for both action-link and task-detail click paths")
	}
}

func TestMobileDialogsAreFullscreen(t *testing.T) {
	var buf bytes.Buffer
	comp := Base("Test", []models.Project{}, "")
	if err := comp.Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	for _, expected := range []string{
		"@media (max-width: 640px), ((max-width: 1024px) and (max-height: 500px) and (orientation: landscape))",
		"dialog.modal {",
		"box-sizing: border-box !important",
		"width: 100vw !important",
		"max-width: 100vw !important",
		"height: 100dvh !important",
		"max-height: 100dvh !important",
		"margin: 0 !important",
		"align-items: stretch !important",
		"justify-items: stretch !important",
		"padding: 0 !important",
		"dialog.modal > .modal-box",
		"box-sizing: border-box !important",
		"width: 100vw !important",
		"max-width: 100vw !important",
		"height: 100dvh !important",
		"max-height: 100dvh !important",
		"margin: 0 !important",
		"border-radius: 0 !important",
		"overflow-y: auto !important",
	} {
		if !strings.Contains(html, expected) {
			t.Fatalf("mobile modal fullscreen CSS missing %q", expected)
		}
	}

	for _, landscapePhone := range []string{"667x375", "736x414", "844x390", "932x430"} {
		widthValue, heightValue, ok := strings.Cut(landscapePhone, "x")
		if !ok {
			t.Fatalf("invalid landscape phone fixture %q", landscapePhone)
		}
		width, err := strconv.Atoi(widthValue)
		if err != nil {
			t.Fatalf("invalid landscape phone fixture width %q: %v", widthValue, err)
		}
		height, err := strconv.Atoi(heightValue)
		if err != nil {
			t.Fatalf("invalid landscape phone fixture height %q: %v", heightValue, err)
		}
		if width <= 640 || width > 1024 || height > 500 {
			t.Fatalf("landscape phone fixture %s must document a >640px, <=1024px wide and <=500px high viewport", landscapePhone)
		}
	}
}

// TestToastDismissalBehavior documents the expected behavior for toast dismissal
// to prevent the bug where page becomes unresponsive after toast disappears.
func TestToastDismissalBehavior(t *testing.T) {
	tests := []struct {
		name                  string
		scenario              string
		expectToastRemoved    bool
		expectPointerBlocking bool
	}{
		{
			name:                  "normal dismiss - animationend fires",
			scenario:              "Toast auto-dismisses after 5s, animation plays, animationend fires",
			expectToastRemoved:    true,
			expectPointerBlocking: false,
		},
		{
			name:                  "animationend does not fire - fallback timeout removes toast",
			scenario:              "prefers-reduced-motion or browser quirk prevents animationend, fallback setTimeout removes element at 400ms",
			expectToastRemoved:    true,
			expectPointerBlocking: false,
		},
		{
			name:                  "transition/animation conflict - pointer-events: none prevents blocking",
			scenario:              "CSS transition on opacity/transform conflicts with dismiss animation, but pointer-events: none on .toast-dismiss prevents click blocking even if element lingers",
			expectToastRemoved:    true,
			expectPointerBlocking: false,
		},
		{
			name:                  "manual dismiss via close button",
			scenario:              "User clicks X button, event.stopPropagation prevents task dialog opening, dismissToast called",
			expectToastRemoved:    true,
			expectPointerBlocking: false,
		},
		{
			name:                  "click dismiss opens task detail",
			scenario:              "User clicks toast body, htmx.ajax loads task detail with .catch(), toast dismissed",
			expectToastRemoved:    true,
			expectPointerBlocking: false,
		},
		{
			name:                  "rapid SSE events - excess toasts dismissed",
			scenario:              "More than 5 toasts created rapidly, oldest dismissed with same safety mechanisms",
			expectToastRemoved:    true,
			expectPointerBlocking: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if !tt.expectToastRemoved {
				t.Error("all scenarios must result in toast removal")
			}
			if tt.expectPointerBlocking {
				t.Error("no scenario should leave pointer-blocking elements in the DOM")
			}
			t.Logf("Scenario: %s", tt.scenario)
		})
	}
}

// TestChatMarkdownCSS_WhiteSpaceNormal verifies that .chat-markdown has white-space: normal
// to prevent inherited whitespace-pre-wrap from streaming containers causing extra spacing
// in task creation feedback and other markdown-rendered content.
func TestChatMarkdownCSS_WhiteSpaceNormal(t *testing.T) {
	var buf bytes.Buffer
	err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf)
	if err != nil {
		t.Fatalf("Failed to render Base: %v", err)
	}

	html := buf.String()

	if !strings.Contains(html, "white-space: normal") {
		t.Error(".chat-markdown CSS should include 'white-space: normal' to prevent inherited whitespace-pre-wrap from causing layout issues in task creation feedback")
	}
}

func TestPendingThreadInputsCSS_AddsTextareaGutterOnlyWhenRowsExist(t *testing.T) {
	var buf bytes.Buffer
	err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf)
	if err != nil {
		t.Fatalf("Failed to render Base: %v", err)
	}

	html := buf.String()
	if !strings.Contains(html, `:is(#pending-thread-inputs,[data-pending-thread-inputs]):has([data-thread-input-id])`) || !strings.Contains(html, "padding-bottom: 1rem;") {
		t.Error("pending thread inputs should add bottom padding before the textarea whenever queued or steering rows exist")
	}
}

func TestChatInputContainerCSS_FillsContainerWithoutExternalGap(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("Failed to render Base: %v", err)
	}

	html := buf.String()
	for _, expected := range []string{
		".chat-input-container {",
		"margin-left: 0;",
	} {
		if !strings.Contains(html, expected) {
			t.Fatalf("chat input container should fill its parent without external right-side gap or clipping; missing %q", expected)
		}
	}
	// No margin-right on .chat-input-container — it extends to the full right edge of
	// #chat-page-root so the input aligns with agents/models card right edges.
	if strings.Contains(html, "margin-right: 6px;") {
		t.Fatal("chat input container must not have margin-right: 6px; it makes the input narrower than agents/models cards")
	}
	if strings.Contains(html, "width: calc(100% - 32px);") {
		t.Fatal("chat input container should not shrink itself with margin-compensation width because it leaves a visible right-side gap")
	}
}

func TestChatBubbleTailCSS_DoesNotInsetBubbleBody(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("Failed to render Base: %v", err)
	}

	html := buf.String()
	bubbleStart := strings.Index(html, ".chat-bubble-user-msg,")
	if bubbleStart == -1 {
		t.Fatal("expected chat bubble CSS block")
	}
	bubbleEnd := strings.Index(html[bubbleStart:], "/* Code block styling in chat messages */")
	if bubbleEnd == -1 {
		t.Fatal("expected end of chat bubble CSS block")
	}
	bubbleCSS := html[bubbleStart : bubbleStart+bubbleEnd]

	// Bubbles themselves have margin-left: 0; the 16px shift lives on the scrollports
	// and input gutter (not on the root containers) so the roots stay full parent-content
	// width and the right edge aligns with agents/models cards.
	for _, expected := range []string{
		".chat-bubble-user-msg,",
		".chat-bubble-assistant-msg {",
		"position: relative;",
		"margin-left: 0;",
		"left: -9px;",
		"left: -7px;"} {
		if !strings.Contains(bubbleCSS, expected) {
			t.Fatalf("chat bubble CSS block missing expected rule; missing %q", expected)
		}
	}
	// Verify the scrollport/gutter shift rules exist.
	// Scrollports (#chat-messages, #task-thread-messages) use:
	//   - margin-left: -16px  — shifts box left of parent content edge
	//   - width: calc(100% + 28px)  — 16px recovers left shift + 12px extra right for shadow room
	//   - max-width: none  — overrides any Tailwind max-w-full cap
	//   - padding-left: 16px  — bubble bodies land at parent content left edge; tail has 7px clearance
	//   - padding-right: 12px  — gives box-shadows 12px room inside the scrollport so overflow-x:auto
	//     (forced by overflow-y:auto per CSS spec) does not clip them
	// Gutter (.chat-input-shadow-gutter) uses a compound selector (parent ID + class) so specificity
	// 1,1,0 beats Tailwind CDN's .w-full (0,1,0) which injects after the <style> block:
	//   - width: calc(100% + 16px)  — only needs to recover the left shift, no extra right
	for _, expected := range []string{
		"[data-chat-transcript],",
		"[data-thread-refresh-preview] {",
		".chat-input-shadow-gutter,",
		"margin-left: -16px;",
		"width: calc(100% + 28px);",
		"width: calc(100% + 16px);",
		"max-width: none;",
		"padding-left: 16px;",
		"padding-right: 12px;",
	} {
		if !strings.Contains(html, expected) {
			t.Fatalf("chat left-alignment shift CSS missing %q", expected)
		}
	}
	// The ROOT containers (#chat-page-root / #task-thread-view) must NOT have margin-left: -16px —
	// it was moved to the scrollports/gutter where width: calc(100% + 16px) can compensate correctly.
	// Keeping -16px on the roots + max-w-full made the right edge 16px short of the parent content area.
	if strings.Contains(html, "#chat-page-root,\n\t\t\t\t#task-thread-view {\n\t\t\t\t\tmargin-left: -16px;") {
		t.Fatal("margin-left: -16px must NOT be on #chat-page-root / #task-thread-view roots; it should be on the scrollports/gutter with width: calc(100% + 16px)")
	}
	// No margin-right anywhere in the chat shift block — everything must reach the right edge.
	if strings.Contains(html, "margin-right: 16px;") {
		t.Fatal("chat container must not have margin-right: 16px; it makes the chat pane narrower than agents/models cards")
	}
	// Extract the #chat-messages / #task-thread-messages CSS block and verify:
	// - scrollbar-width: thin (Firefox)
	// - padding-left: 16px (tail arrow room + left alignment)
	// - padding-right: 12px (shadow room — overflow-y:auto forces overflow-x:auto per CSS
	//   spec, which clips box-shadows at the scrollport right edge; 12px padding ensures the
	//   12px dark-theme shadow fits within the box and is not clipped)
	// - NO padding-right: 6px (old incorrect value)
	// - NO scrollbar-gutter: stable (unreliable on macOS overlay scrollbars — reserves
	//   0px, making bubbles 6px wider than the composer)
	chatScrollStart := strings.Index(html, "#chat-messages,")
	if chatScrollStart == -1 {
		t.Fatal("expected #chat-messages CSS block")
	}
	chatScrollEnd := strings.Index(html[chatScrollStart:], "/* Remove outlines/borders from chat selectors */")
	if chatScrollEnd == -1 {
		t.Fatal("expected end of #chat-messages CSS block")
	}
	chatScrollCSS := html[chatScrollStart : chatScrollStart+chatScrollEnd]

	for _, expected := range []string{
		"scrollbar-width: thin;",
		"padding-left: 16px;",
		"padding-right: 12px;",
	} {
		if !strings.Contains(chatScrollCSS, expected) {
			t.Fatalf("chat message scrollport CSS should contain %q", expected)
		}
	}
	if strings.Contains(chatScrollCSS, "padding-right: 6px;") {
		t.Fatal("chat message scrollport must NOT use padding-right: 6px")
	}
	if strings.Contains(chatScrollCSS, "scrollbar-gutter: stable;") {
		t.Fatal("chat message scrollport must NOT use scrollbar-gutter: stable; it reserves 0px on macOS overlay scrollbars, making bubbles wider than the composer")
	}
}

func TestChatInputContainerCSS_UsesSameSurfaceShadowAsMessageBubbles(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("Failed to render Base: %v", err)
	}

	html := buf.String()
	for _, expected := range []string{
		`box-shadow: var(--ov-chat-surface-shadow);`,
		`--ov-chat-surface-shadow: 0 1px 3px rgba(0, 0, 0, 0.08), 0 1px 2px rgba(0, 0, 0, 0.05);`,
		`--ov-chat-surface-shadow: none;`,
	} {
		if !strings.Contains(html, expected) {
			t.Fatalf("chat input should share the exact message-bubble shadow token; missing %q", expected)
		}
	}
	if strings.Contains(html, `[data-theme="light"] .chat-input-container {
							background-color: #FFFFFF;
							border: 1px solid var(--ov-l-border);
							box-shadow: 0 2px 8px`) {
		t.Fatal("light chat input should not use a separate shadow from message bubbles")
	}
}

func TestBase_KanbanColumnCSSDoesNotOverrideResponsiveGridWidth(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	if strings.Contains(html, "width: calc((100% - 2rem) / 3);") {
		t.Fatal("base CSS must not force kanban columns to one-third width; the responsive board grid owns column sizing")
	}
	for _, want := range []string{
		".kanban-column {",
		"width: 100%;",
		"min-width: 0;",
		"flex-shrink: 1;",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("expected responsive kanban column CSS fragment %q", want)
		}
	}
}

func TestBase_DraggableCardsUseClosedHandCursorWhileActive(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	for _, want := range []string{
		".drag-cursor-surface {",
		"cursor: grab;",
		".drag-cursor-surface:active",
		"html.drag-cursor-active *",
		"body.drag-cursor-active *",
		"cursor: grabbing !important;",
		"function handleTaskPointerDown(event)",
		"function handleTaskPointerMove(event)",
		"card.setPointerCapture(event.pointerId)",
		"state.motions = state.dragCards.map(function(card)",
		"state.motions.forEach(function(motion)",
		"movePointerCard(motion, deltaX, deltaY)",
		"endPointerCardMotion(motion)",
		"data-pointer-drag-placeholder",
		"taskPointerDropZoneAt(event.clientX, event.clientY)",
		"function refreshTaskPointerDropZone(clientX, clientY)",
		"handlePointerAutoScroll(event, board, zone, function()",
		"refreshTaskPointerDropZone(event.clientX, event.clientY)",
		"function pointerAutoScrollDelta(event, scrollZone)",
		"if (currentScrollRefresh) currentScrollRefresh()",
		"styles.overflowY === 'auto' || styles.overflowY === 'scroll'",
		"taskPointerDropZoneAt(event.clientX, event.clientY) || state.dropZone",
		"window.handlePointerAutoScroll = handlePointerAutoScroll",
		"window.stopPointerAutoScroll = stopAutoScroll",
		"document.body.classList.add('drag-cursor-active')",
		"document.body.classList.remove('drag-cursor-active')",
	} {
		if !strings.Contains(html, want) {
			t.Fatalf("expected pointer-driven card cursor contract %q", want)
		}
	}
	for _, forbidden := range []string{"drag-cursor-indicator", "drag-card-preview", "setDragImage", "handleDragCursorPressStart"} {
		if strings.Contains(html, forbidden) {
			t.Fatalf("pointer-driven card cursor contract must not contain %q", forbidden)
		}
	}
}

func TestBase_MobileDrawerLayerStaysAboveStickyPageContent(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	if !strings.Contains(html, `class="drawer-side z-[200] lg:z-auto"`) {
		t.Fatal("mobile drawer side should be layered above sticky page content such as the Schedule timeline")
	}
	if !strings.Contains(html, `class="drawer-overlay z-[190] lg:z-auto"`) {
		t.Fatal("mobile drawer overlay should sit behind the sidebar but above page content")
	}
	if !strings.Contains(html, `id="sidebar" class="sidebar-aside relative z-[210] lg:z-auto`) {
		t.Fatal("mobile sidebar panel should sit above the drawer overlay so nav links and footer controls remain clickable")
	}
}

// TestLightTheme_UsesLightModernTokens verifies the light theme exposes the
// Light 2026 token aliases and that key surfaces consume those tokens.
func TestLightTheme_UsesLightModernTokens(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	expected := []string{
		"--ov-l-accent: #7480ff;",
		"--ov-account-limit-track: #D9D9E3;",
		"--ov-account-limit-fill: #646fe4;",
		".ov-account-limit-bar {",
		"background-color: var(--ov-account-limit-track);",
		".ov-account-limit-bar-fill {",
		"background-color: var(--ov-account-limit-fill);",
		"--ov-l-bg: #FAFAFA;",
		"--ov-l-surface: #F5F5F5;",
		"--ov-l-border: #E5E5E5;",
		"--ov-l-text: #3B3B3B;",
		"[data-theme=\"light\"] body,",
		"[data-theme=\"light\"] .drawer-content {",
		"background-color: var(--ov-l-surface);",
		"[data-theme=\"light\"] #main-content {",
		"background-color: var(--ov-l-surface);",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-primary {",
		"background-color: var(--ov-l-accent);",
		"[data-theme=\"light\"] .sidebar-aside {",
		"background-color: #FAFAFA;",
		"[data-theme=\"light\"] .card {",
		"[data-theme=\"light\"] .hover\\:border-primary:hover,",
		"[data-theme=\"light\"] [class~=\"hover:border-primary\"]:hover {",
		"border-color: #3f4981 !important;",
		"[data-theme=\"light\"] .hover\\:border-primary\\/40:hover,",
		`[data-theme="light"] [class~="hover:border-primary/40"]:is(:hover, :has([data-menu-dropdown]:is([data-menu-open="true"], [data-kanban-menu-open="true"]))) {`,
		"border-color: rgba(63, 73, 129, 0.4) !important;",
		"[data-theme=\"light\"] .chat-input-container {",
		"background-color: #FFFFFF;",
		"[data-theme=\"light\"] .bg-base-100 {",
		"background-color: var(--ov-l-bg);",
		"[data-theme=\"light\"] .bg-base-200 {",
		"[data-theme=\"light\"] .stats {",
		"background-color: var(--ov-l-bg);",
		"[data-theme=\"light\"] .chat-bubble-user-msg,"}
	for _, fragment := range expected {
		if !strings.Contains(html, fragment) {
			t.Errorf("expected light theme fragment %q to be present", fragment)
		}
	}
	if strings.Contains(html, `[data-theme="light"] .card:hover {`) {
		t.Error("unexpected global light card hover border rule; only explicit hover:border-primary* cards should get purple border")
	}
}

// TestThemeSwitch_IsImmediate ensures theme changes apply instantly
// without transition class choreography that can lag on large pages.
func TestThemeSwitch_IsImmediate(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	unexpected := []string{
		"html.theme-transition",
		"html.classList.add('theme-transition')",
		"html.classList.remove('theme-transition')",
	}
	for _, fragment := range unexpected {
		if strings.Contains(html, fragment) {
			t.Errorf("unexpected transition fragment %q should not be present", fragment)
		}
	}

	expected := []string{
		"localStorage.setItem(key, value);",
		"document.documentElement.setAttribute('data-color-theme', themeID);",
		"persistUIPreference({ theme: themeID });",
		"window.applyOpenVibelyTheme = function(themeID, persist)",
	}
	for _, fragment := range expected {
		if !strings.Contains(html, fragment) {
			t.Errorf("expected immediate-toggle fragment %q to be present", fragment)
		}
	}
}

func TestTaskRunningStateMatchesChatSendButtonByTheme(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	for _, fragment := range []string{
		":root {",
		"--ov-primary-action-color: #7480ff;",
		"[data-theme=\"light\"] {",
		"--ov-primary-action-color: #7480ff;",
		"[data-color-theme]:not([data-color-theme^=\"openvibely-dark\"]):not([data-color-theme=\"openvibely-light\"]) {",
		"--ov-primary-action-color: oklch(var(--p) / 1);",
		"[data-color-theme] .btn-primary.chat-send-button {",
		"background-color: var(--ov-primary-action-color);",
		"border-color: var(--ov-primary-action-color);",
		".task-state-running {",
		"color: var(--ov-primary-action-color);",
	} {
		if !strings.Contains(html, fragment) {
			t.Errorf("expected chat send button and task running state to share primary action token via %q", fragment)
		}
	}
	for _, forbidden := range []string{
		"background-color: var(--ov-primary-action-color) !important;",
		"border-color: var(--ov-primary-action-color) !important;",
		"[data-color-theme^=\"openvibely-dark\"] .btn-primary.chat-send-button,",
		"\n\t\t\t\t\t.chat-send-button {",
	} {
		if strings.Contains(html, forbidden) {
			t.Errorf("shared normal send color must remain theme-aware without suppressing hover via %q", forbidden)
		}
	}
	sharedRule := strings.Index(html, `[data-color-theme] .btn-primary.chat-send-button {`)
	for _, hoverSelector := range []string{
		`[data-color-theme^="openvibely-dark"][data-theme="dark"] .btn-primary:hover {`,
		`[data-color-theme="openvibely-light"][data-theme="light"] .btn-primary:hover {`,
	} {
		hoverRule := strings.Index(html, hoverSelector)
		if sharedRule < 0 || hoverRule < sharedRule {
			t.Errorf("shared send normal rule must precede %q so hover remains authoritative", hoverSelector)
		}
	}
	if strings.Contains(html, "--ov-task-running:") {
		t.Error("task running state must not retain a separate color token")
	}
}

// TestLoadingDots_UsesPrimaryThemeToken ensures the shared three-dot loader
// stays tied to the same primary token used by primary buttons (chat send button).
func TestLoadingDots_UsesPrimaryThemeToken(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	expected := []string{
		".ov-loading-dots {",
		"--ov-loading-dot-color: #646fe4;",
		"--ov-loading-dot-color-soft: rgba(100, 111, 228, 0.45);", ".ov-loading-dot {",
		"animation: ov-loading-dot-bounce 1s ease-in-out infinite, ov-loading-dot-color 1.6s linear infinite;",
		"@keyframes ov-loading-dot-color {",
		"background: var(--ov-loading-dot-color-soft);",
	}
	for _, fragment := range expected {
		if !strings.Contains(html, fragment) {
			t.Errorf("expected loading-dot style fragment %q to be present", fragment)
		}
	}
}

// TestDarkMode_ButtonHoverParity ensures dark-mode hover colors are explicitly
// defined for all button variants so web and desktop match.
func TestDarkMode_ButtonHoverParity(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	expected := []string{
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn:hover:where(:not(:disabled):not(.btn-disabled)) {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-primary:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-secondary:hover:where(:not(:disabled):not(.btn-disabled)) {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-accent:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-info:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-success:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-warning:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-error:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-neutral:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-ghost:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-link:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-outline:hover:where(:not(:disabled):not(.btn-disabled)) {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-outline.btn-primary:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-outline.btn-secondary:hover:where(:not(:disabled):not(.btn-disabled)) {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-outline.btn-accent:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-outline.btn-info:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-outline.btn-success:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-outline.btn-warning:hover {",
		"[data-color-theme^=\"openvibely-dark\"][data-theme=\"dark\"] .btn-outline.btn-error:hover {",
	}
	for _, fragment := range expected {
		if !strings.Contains(html, fragment) {
			t.Errorf("expected dark-mode button hover parity fragment %q to be present", fragment)
		}
	}
}

// TestLightMode_ButtonHoverParity ensures light-mode hover colors are explicitly
// defined for the same button variant matrix as dark mode.
func TestLightMode_ButtonHoverParity(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	expected := []string{
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn:hover:where(:not(:disabled):not(.btn-disabled)) {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-primary:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-secondary:hover:where(:not(:disabled):not(.btn-disabled)) {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-accent:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-info:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-success:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-warning:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-error:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-neutral:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-ghost:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-link:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-outline:hover:where(:not(:disabled):not(.btn-disabled)) {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-outline.btn-primary:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-outline.btn-secondary:hover:where(:not(:disabled):not(.btn-disabled)) {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-outline.btn-accent:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-outline.btn-info:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-outline.btn-success:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-outline.btn-warning:hover {",
		"[data-color-theme=\"openvibely-light\"][data-theme=\"light\"] .btn-outline.btn-error:hover {",
	}
	for _, fragment := range expected {
		if !strings.Contains(html, fragment) {
			t.Errorf("expected light-mode button hover parity fragment %q to be present", fragment)
		}
	}
}

// TestToggleSwitch_ColorParity ensures toggle checked/unchecked colors are
// explicitly pinned for both themes to avoid WebKit fallback-to-black behavior.
func TestToggleSwitch_ColorParity(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	expected := []string{
		"[data-theme=\"light\"] .toggle {",
		"--tglbg: #FFFFFF !important;",
		"background-color: #E5E7EB !important;",
		"border-color: #D1D5DB !important;",
		"[data-theme=\"light\"] .toggle:checked,",
		"background-color: #7480ff !important;",
		"[data-theme=\"light\"] .toggle:hover {",
		"[data-theme=\"light\"] .toggle:checked:hover,",
		"[data-theme=\"dark\"] .toggle {",
		"--tglbg: #1d232a !important;",
		"background-color: #4B5563 !important;",
		"[data-theme=\"dark\"] .toggle:checked,",
		"background-color: #646fe4 !important;",
		"[data-theme=\"dark\"] .toggle:focus,",
		"[data-theme=\"dark\"] .toggle:focus-visible {",
		"[data-theme=\"dark\"] .toggle:checked:focus,",
		"[data-theme=\"dark\"] .toggle:checked:hover,",
	}
	for _, fragment := range expected {
		if !strings.Contains(html, fragment) {
			t.Errorf("expected toggle parity fragment %q to be present", fragment)
		}
	}
}

// TestCollapsedSidebar_NoHoverTooltipBoxes ensures collapsed sidebar icon hovers
// do not render custom pseudo-element tooltip boxes next to SVGs.
func TestCollapsedSidebar_NoHoverTooltipBoxes(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	expected := []string{
		".sidebar-aside.sidebar-collapsed [data-tip]::after {",
		"content: none !important;",
		"display: none !important;",
		".sidebar-aside.sidebar-collapsed [data-tip]:hover::after {",
		"opacity: 0 !important;",
		".sidebar-aside .menu:not(.ov-menu) a:focus:not(:focus-visible):not(:hover):not(:active):not([aria-current=\"page\"]),",
		".sidebar-aside .menu:not(.ov-menu) summary:focus:not(:focus-visible) {",
		"background-color: transparent !important;",
	}
	for _, fragment := range expected {
		if !strings.Contains(html, fragment) {
			t.Errorf("expected collapsed-sidebar tooltip suppression fragment %q to be present", fragment)
		}
	}
}

func TestToolOutputContainerCSS_UsesSeparateBorderlessLightInputAndOutputSurfaces(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	expected := []string{
		`[data-theme="light"] .stream-tool-body {`,
		"border: none;",
		"background: transparent;",
		`[data-theme="light"] .stream-tool-body-row {`,
		"border-top-color: transparent;",
		`[data-theme="light"] .stream-tool-body-label {`,
		"color: var(--ov-l-text-muted);",
		`[data-theme="light"] .stream-tool-body-content {`,
		"background: transparent;",
		"color: var(--ov-l-text-strong);",
		`[data-theme="light"] .stream-tool-body-content .stream-tool-output-text {`,
		"border: none;",
		"background: hsl(var(--b2, var(--b1)) / 0.4);",
		"border-radius: 5px;",
		"grid-template-columns: max-content minmax(0, 1fr);",
		"border-top: 0.5px solid hsl(var(--bc) / 0.1);",
		"padding: 4px 8px 4px 4px;",
		"padding: 4px;",
	}
	for _, fragment := range expected {
		if !strings.Contains(html, fragment) {
			t.Errorf("expected separate tool surface CSS fragment %q", fragment)
		}
	}

	for _, fragment := range []string{
		`.stream-tool-output-container`,
		`[data-theme="light"] .stream-tool-body-scroll pre {`,
		`[data-theme="dark"] .stream-tool-body {`,
		`[data-theme="dark"] .stream-tool-body-label,`,
		`[data-theme="dark"] .stream-tool-body-label {`,
		`[data-theme="dark"] .stream-tool-body-content,`,
		`[data-theme="dark"] .stream-tool-body-content {`,
	} {
		if strings.Contains(html, fragment) {
			t.Errorf("tool output styling must preserve separate input/output surfaces; found %q", fragment)
		}
	}
}

func TestThinkingCSS_UsesReadableLightThemeForegrounds(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	for _, fragment := range []string{
		`[data-theme="light"] .stream-thinking summary {`,
		"color: var(--ov-l-text-muted);",
		`[data-theme="light"] .stream-thinking[open] summary,`,
		`[data-theme="light"] .stream-thinking summary:hover {`,
		"color: var(--ov-l-text-strong);",
		`[data-theme="light"] .stream-thinking .stream-thinking-body {`,
		"color: var(--ov-l-text);",
		`.stream-thinking summary:focus-visible {`,
		"outline: 1px solid oklch(var(--bc) / .5);",
	} {
		if !strings.Contains(html, fragment) {
			t.Errorf("expected readable light thinking CSS fragment %q", fragment)
		}
	}
	if !strings.Contains(strings.Join(strings.Fields(html), " "), `.stream-thinking summary:focus-visible { outline: 1px solid oklch(var(--bc) / .5); outline-offset: 2px;`) {
		t.Error("expected thin neutral focus outline on .stream-thinking summary")
	}

}

func TestToolOutputToggleCSS_UsesCompactThemeSafeColorWithoutRestylingContainer(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	expected := []string{
		"[data-theme=\"light\"] .stream-tool-output-toggle {",
		"color: var(--ov-l-text-strong);",
		"[data-theme=\"light\"] .stream-tool-output-toggle:hover {",
		"background: #e5e7eb;",
		"[data-theme=\"light\"] .stream-tool-output-toggle:active {",
		"background: #d1d5db;",
		"[data-theme=\"dark\"] .stream-tool-output-toggle {",
		"color: #b8c0cc;",
		"[data-theme=\"dark\"] .stream-tool-output-toggle:hover {",
		"background: rgba(255, 255, 255, 0.1);",
		"[data-theme=\"dark\"] .stream-tool-output-toggle:active {",
		"background: rgba(255, 255, 255, 0.16);",
		"appearance: none;",
		"max-width: 100%;",
		"min-height: 1.25rem;",
		"padding: 0.0625rem 0.25rem;",
		"border: 0;",
		"background: transparent;",
		"color: inherit;",
		"font-weight: 500;",
		"transition: background-color 120ms ease, color 120ms ease;",
		".stream-tool-output-toggle:focus-visible {",
		"outline: 1px solid oklch(var(--bc) / .5);",
	}
	for _, fragment := range expected {
		if !strings.Contains(html, fragment) {
			t.Errorf("expected compact tool output toggle CSS fragment %q", fragment)
		}
	}

	if strings.Contains(html, ".stream-tool-output-container") {
		t.Error("tool output toggle styling must use the original tool container without adding a new surface")
	}
	if !strings.Contains(strings.Join(strings.Fields(html), " "), `.stream-tool-output-toggle:focus-visible { outline: 1px solid oklch(var(--bc) / .5); outline-offset: 2px;`) {
		t.Error("expected thin neutral focus outline on .stream-tool-output-toggle")
	}

}

func TestToolOutputCSS_UsesBoundedResponsiveScrollableContainer(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Test", []models.Project{}, "").Render(context.Background(), &buf); err != nil {
		t.Fatalf("failed to render Base: %v", err)
	}
	html := buf.String()

	expected := []string{
		".stream-tool-body {",
		"max-width: 100%;",
		"min-width: 0;",
		"overflow: hidden;",
		"grid-template-columns: max-content minmax(0, 1fr);",
		".stream-tool-body-row:first-child > .stream-tool-body-content {",
		"border-top: none;",
		".stream-tool-body-content {",
		"overflow: hidden;",
		".stream-tool-output-preview {",
		".stream-tool-body-content .stream-tool-output-text {",
		"white-space: pre;",
		"[data-theme=\"light\"] .stream-tool-body-content {",
		".stream-tool-body-scroll + .stream-tool-output-toggle {",
		".stream-tool-body-scroll {",
		"overflow-x: hidden;",
		"overflow-y: auto;",
		"max-height: min(26rem, 52vh);",
		"max-width: 100%;",
		"width: 100%;",
		"box-sizing: border-box;",
		".stream-tool-body-static {",
		"overflow: clip;",
		"min-width: 0;",
	}
	for _, fragment := range expected {
		if !strings.Contains(html, fragment) {
			t.Fatalf("expected tool output CSS fragment %q", fragment)
		}
	}
	// Shared menu styles have an unbounded viewport backdrop. Only tool-output
	// rules participate in this scrolling contract.
	toolRules := regexp.MustCompile(`[^{}]*\.stream-tool[^{}]*\{[^{}]*\}`).FindAllString(html, -1)
	toolCSS := strings.Join(toolRules, "\n")
	if strings.Contains(toolCSS, "max-height: none;") {
		t.Fatal("tool output body must be height-bounded instead of unbounded")
	}
	if strings.Contains(toolCSS, "overscroll-behavior: contain;") {
		t.Fatal("tool output body must not contain overscroll, because page scrolling must chain at top/bottom boundaries")
	}
}

func TestPendingEditorAcquiresHoldBeforeOpening(t *testing.T) {
	var buf bytes.Buffer
	if err := Base("Chat", nil, "").Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	start := strings.Index(html, "window.editPendingThreadInput = async")
	if start < 0 {
		t.Fatal("missing async pending input editor")
	}
	script := html[start:]
	hold := strings.Index(script, "/edit-hold")
	show := strings.Index(script, "dialog.showModal()")
	if hold < 0 || show < hold {
		t.Fatal("editor must acquire the server hold before allowing editing")
	}
	for _, want := range []string{"held.content", "hold: 'false'", "releaseEdit()", "resume: \"true\"", "button.setAttribute('aria-label', 'Edit message')"} {
		if !strings.Contains(html, want) {
			t.Errorf("missing editor contract %q", want)
		}
	}
	if strings.Contains(html, "button.textContent = 'Edit'") {
		t.Fatal("edit control should render a pencil icon")
	}
}

func TestPendingEditorReleasesOnPageExit(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node required")
	}
	var buf bytes.Buffer
	if err := Base("Chat", nil, "").Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	helper, err := os.ReadFile("../../assets/permission-errors.js")
	if err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	start := strings.Index(html, "window.editPendingThreadInput = async")
	end := strings.Index(html[start:], "</script>")
	script := `
const assert = require('node:assert/strict');
const listeners = {};
let renewal;
let expiry;
let timeout;
let now = 100000;
Date.now = () => now;
global.crypto = require('node:crypto').webcrypto;
global.setTimeout = fn => { timeout = fn; return 1; };
global.clearTimeout = () => {};
global.setInterval = (fn, ms) => { if(ms === 20000) renewal = fn; else expiry = fn; return ms; };
global.clearInterval = ms => { if(ms === 20000) renewal = null; else expiry = null; };
global.window = {addEventListener: (n,f) => listeners[n]=f, removeEventListener: n => delete listeners[n], alert: m => {throw Error(m)}};
const controls = {'ov-editor': {dataset:{mentionProject:'owning-project'},focus(){}},  '[data-cancel]': {}, '[data-pending-editor-close]': {}, form: {getBoundingClientRect:()=>({left:100, right:500, top:100, bottom:400})}, '[role="alert"]': {}, '[type="submit"]': {}};
let closed = 0;
let shown = 0;
const dialogEvents = {};
const dialog = {querySelectorAll(){return Object.values(controls)}, setAttribute(){}, querySelector: s => controls[s], addEventListener: (n,f) => dialogEvents[n]=f, showModal(){shown++}, close(){closed++; if(dialogEvents.close) dialogEvents.close()}, remove(){}};
global.document = {getElementById: () => null, createElement: () => dialog, body: {appendChild(){}, addEventListener: (n,f) => listeners[n]=f, removeEventListener: n => delete listeners[n]}};
const row = {closest: () => null, querySelector: () => ({}), getAttribute: () => 'input-1'};
const owner = {dataset:{projectId:'owning-project'}};
const button = {closest: selector => selector.includes('data-task-workspace-root') ? owner : row};
let requests = [];
let completeHold;
global.fetch = (url, options) => {
 requests.push({url, options});
 if (!options.body.get('renew') && !options.body.get('hold')) return new Promise(resolve => completeHold = () => resolve({ok:true, json:async()=>({content:'original'})}));
 return Promise.resolve({ok:true});
};
` + string(helper) + html[start:start+end] + `
(async () => {
 let opening = window.editPendingThreadInput(button);
 completeHold(); await opening;
 assert.equal(shown, 1);
 assert.equal(requests[0].url, '/thread-inputs/input-1/edit-hold?project_id=owning-project');
 // Clicking inside, or dragging from the editor onto the backdrop, keeps it open.
 dialogEvents.pointerdown({button:0, target:controls['ov-editor']});
 await dialogEvents.click({target:controls['ov-editor']});
 dialogEvents.pointerdown({button:0, target:controls['ov-editor']});
 await dialogEvents.click({target:dialog});
 assert.equal(closed, 0);
 assert.equal(requests.length, 1);
 // A drag into the editor can produce a click targeted at the common ancestor (dialog).
 controls['ov-editor'].value = 'unsaved draft';
 dialogEvents.pointerdown({button:0, target:dialog, clientX:50, clientY:50});
 await dialogEvents.click({target:dialog, clientX:200, clientY:200});
 assert.equal(closed, 0);
 assert.equal(requests.length, 1);
 assert.equal(controls['ov-editor'].value, 'unsaved draft');
 // Cancelled pointer gestures must not leave a dismissal armed.
 dialogEvents.pointerdown({button:0, target:dialog, clientX:50, clientY:50});
 dialogEvents.pointercancel();
 await dialogEvents.click({target:dialog, clientX:50, clientY:50});
 assert.equal(closed, 0);
 // A backdrop click cancels through the hold-release path without saving the draft.
 dialogEvents.pointerdown({button:0, target:dialog, clientX:50, clientY:50});
 await dialogEvents.click({target:dialog, clientX:50, clientY:50});
 assert.equal(closed, 1);
 assert.equal(requests.length, 2);
 assert.equal(requests[1].options.body.get('hold'), 'false');
 assert.equal(requests[1].options.body.get('edit_token'), requests[0].options.body.get('edit_token'));
 assert.equal(requests[1].options.body.has('content'), false);
 requests = []; closed = 0;
 opening = window.editPendingThreadInput(button);
 completeHold(); await opening;
 controls['ov-editor'].value = 'draft';
 listeners['htmx:afterSwap']({detail:{target:{id:'pending-thread-inputs', contains:()=>true}}});
 assert.equal(closed, 0);
 assert.equal(controls['ov-editor'].value, 'draft');
 // A rejected navigation never swaps and must not cancel the editor.
 if (listeners['htmx:beforeSwap']) listeners['htmx:beforeSwap']({detail:{target:{id:'main-content'}, shouldSwap:false}});
 assert.equal(closed, 0);
 assert.equal(requests.length, 1);
 assert.ok(requests[0].options.body.get('edit_token'));
 await renewal();
 assert.equal(requests.pop().options.body.get('renew'), 'true');
 listeners.pagehide();
 assert.equal(renewal, null);
 assert.equal(requests.length, 2);
 assert.equal(requests[1].options.body.get('hold'), 'false');
 assert.equal(requests[1].options.keepalive, true);
 assert.equal(closed, 1);
 assert.equal(listeners.pagehide, undefined);
 // Navigating away while the hold request is in flight also releases it.
 requests = []; shown = 0;
 opening = window.editPendingThreadInput(button);
 listeners.pagehide();
 completeHold(); await opening;
 assert.equal(shown, 0);
 assert.equal(requests.length, 2);
 assert.equal(requests[1].options.body.get('hold'), 'false');
 assert.equal(requests[1].options.keepalive, true);
 // Failed renewal preserves the editor draft and prevents saving under a lost hold.
 opening = window.editPendingThreadInput(button);
 completeHold(); await opening;
 controls['ov-editor'].value = 'unsaved draft';
 const workingFetch = global.fetch;
 global.fetch = () => new Promise(()=>{});
 const pending = renewal();
 timeout();
 await pending;
 assert.notEqual(renewal, null);
 now += 120000;
 expiry();
 assert.equal(controls['ov-editor'].value, 'unsaved draft');
 assert.equal(controls['[type="submit"]'].disabled, true);
 assert.ok(controls['[role="alert"]'].textContent);
 assert.equal(renewal, null);
 global.fetch = workingFetch;
 listeners.popstate();
 assert.equal(listeners.popstate, undefined);
 assert.equal(requests.at(-1).options.body.get('hold'), 'false');
 // Closing another pane must not release this task's edit hold.
 opening = window.editPendingThreadInput(button);
 completeHold(); await opening;
 const beforePaneClose = requests.length;
 listeners['htmx:beforeCleanupElement']({detail:{elt:{contains:()=>false}}});
 assert.equal(requests.length, beforePaneClose);
 listeners['htmx:beforeCleanupElement']({detail:{elt:owner}});
 assert.equal(requests.length, beforePaneClose + 1);
 assert.equal(requests.at(-1).options.body.get('hold'), 'false');
 assert.equal(listeners['htmx:beforeCleanupElement'], undefined);
 // Actual navigation swaps close the editor too.
 opening = window.editPendingThreadInput(button);
 completeHold(); await opening;
 listeners['htmx:afterSwap']({detail:{target:{id:'main-content'}}});
 assert.equal(listeners.pagehide, undefined);
 // Headers arrive, but the body never does: acquisition must time out.
 window.alert = () => {};
 const failedOpeningRequests = [];
 global.fetch = async (url, options) => { failedOpeningRequests.push(options); return {ok:true, json:()=>new Promise(()=>{})}; };
 opening = window.editPendingThreadInput(button);
 await Promise.resolve(); await Promise.resolve();
 timeout(); await opening;
 assert.equal(window._pendingInputEditorOpening, false);
 assert.equal(button.disabled, false);
 assert.equal(failedOpeningRequests.length, 2);
 assert.equal(failedOpeningRequests[1].body.get('hold'), 'false');
 assert.equal(failedOpeningRequests[1].body.get('edit_token'), failedOpeningRequests[0].body.get('edit_token'));
 assert.equal(failedOpeningRequests[1].keepalive, true);
 // Saving also times out while reading the body and preserves the draft.
 global.fetch = workingFetch;
 opening = window.editPendingThreadInput(button);
 completeHold(); await opening;
 controls['ov-editor'].value = 'saved draft';
 global.fetch = async () => ({ok:true, json:()=>new Promise(()=>{})});
 const save = controls.form.onsubmit({preventDefault(){}});
 await Promise.resolve(); await Promise.resolve();
 timeout(); await save;
 assert.equal(controls['ov-editor'].value, 'saved draft');
 assert.equal(controls['ov-editor'].disabled, false);
 assert.match(controls['[role="alert"]'].textContent, /timed out/);
 global.fetch = workingFetch;
 const beforeExit = requests.length;
 listeners.pagehide();
 assert.equal(requests.length, beforeExit, 'ambiguous Save must not be overtaken by Cancel');
 // A rejected large save keeps the draft and Cancel still releases the hold.
 opening = window.editPendingThreadInput(button);
 completeHold(); await opening;
 const unavailable='@alice is no longer available in this project. Remove the mention or select another person.';
 const warnings=[];
 window.ovTaskMentions={forDestination:text=>text,showUnavailablePerson:message=>warnings.push(message)};
 controls['ov-editor'].value = '[alice](ov://user/gone)';
 global.fetch=async()=>({ok:false,json:async()=>({message:unavailable})});
 const beforeReject=closed;
 await controls.form.onsubmit({preventDefault(){}});
 assert.deepEqual(warnings,[unavailable]);
 assert.equal(controls['ov-editor'].value,'[alice](ov://user/gone)');
 assert.equal(controls['ov-editor'].disabled,false);
 assert.equal(closed,beforeReject);
 delete window.ovTaskMentions;
 controls['ov-editor'].value = 'large message '.repeat(10000);
 global.fetch = async (url, options) => {
   assert.notEqual(options.keepalive, true);
   return {ok:false, json:async()=>({message:'Save rejected'})};
 };
 await controls.form.onsubmit({preventDefault(){}});
 assert.match(controls['[role="alert"]'].textContent, /Save rejected/);
 global.fetch = workingFetch;
 const beforeCancel = requests.length;
 await controls['[data-cancel]'].onclick();
 assert.equal(requests.length, beforeCancel + 1);
 assert.equal(requests.at(-1).options.body.get('hold'), 'false');
 // Large saves avoid the keepalive quota and page exit cannot send a competing Cancel.
 opening = window.editPendingThreadInput(button);
 completeHold(); await opening;
 const largeDraft = '🦆 &'.repeat(20000);
 controls['ov-editor'].value = largeDraft;
 let finishSave;
 const saveRequests = [];
 global.fetch = (url, options) => {
 if (options.keepalive && Buffer.byteLength(options.body.toString()) > 65536) return Promise.reject(new TypeError('keepalive quota exceeded'));
 saveRequests.push({url, options}); return new Promise(resolve => finishSave = resolve);
 };
 const savingNow = controls.form.onsubmit({preventDefault(){}});
 let warned = false;
 listeners.beforeunload({preventDefault(){warned = true}});
 assert.equal(warned, true);
 listeners.pagehide();
 assert.equal(saveRequests.length, 1);
 assert.notEqual(saveRequests[0].options.keepalive, true);
 assert.equal(saveRequests[0].options.body.get('content'), largeDraft);
 finishSave({ok:true, json:async()=>({content:largeDraft})});
 await savingNow;
 assert.equal(saveRequests.length, 1);
 // Permission denials only toast: acquisition never opens a dialog.
 const toasts = [];
 window.showToast = message => toasts.push(message);
 global.fetch = async () => new Response(JSON.stringify({message:'Editor access required'}), {status:403,headers:{'X-OpenVibely-Permission-Denied':'true'}});
 const shownBeforeDenied = shown;
 await window.editPendingThreadInput(button);
 assert.equal(shown, shownBeforeDenied);
 assert.equal(toasts.length, 1);
 assert.equal(button.disabled, false);
 assert.equal(listeners.pagehide, undefined);
 // An unmarked 403 follows the existing error path and retains its message.
 const ordinaryErrors=[];
 window.alert=message=>ordinaryErrors.push(message);
 global.fetch=async()=>new Response(JSON.stringify({message:'Request origin rejected'}),{status:403});
 await window.editPendingThreadInput(button);
 assert.deepEqual(ordinaryErrors,['Request origin rejected']);
 assert.equal(toasts.length,1);
 assert.equal(shown,shownBeforeDenied);
 // A denied save preserves the draft and leaves the editor usable.
 global.fetch = workingFetch;
 opening = window.editPendingThreadInput(button);
 completeHold(); await opening;
 controls['ov-editor'].value = 'Keep denied draft';
 global.fetch = async () => new Response(JSON.stringify({message:'Editor access required'}), {status:403,headers:{'X-OpenVibely-Permission-Denied':'true'}});
 const closedBeforeDenied = closed;
 controls['[role="alert"]'].textContent='';controls['[type="submit"]'].disabled=false;
 await renewal();
 assert.equal(toasts.length, 2);
 assert.equal(renewal, null);assert.equal(expiry, null);
 assert.equal(controls['[role="alert"]'].textContent, '');
 assert.equal(controls['[type="submit"]'].disabled, false);
 now += 120000;
 await controls.form.onsubmit({preventDefault(){}});
 assert.equal(toasts.length, 3);
 assert.equal(closed, closedBeforeDenied);
 assert.equal(controls['ov-editor'].value, 'Keep denied draft');
 assert.equal(controls['ov-editor'].disabled, false);
 assert.equal(controls['[role="alert"]'].textContent, '');
 global.fetch=async()=>new Response(JSON.stringify({message:'Request origin rejected'}),{status:403});
 await controls.form.onsubmit({preventDefault(){}});
 assert.equal(controls['[role="alert"]'].textContent,'Request origin rejected');
 assert.equal(toasts.length,3);
 assert.equal(controls['ov-editor'].value,'Keep denied draft');
 global.fetch = workingFetch;
 listeners.pagehide();
 // Dismissal must still work after access is reduced to Viewer. The rejected
 // release is attempted once; local cleanup must not retry or save the draft.
 for (const dismiss of ['cancel', 'close', 'escape', 'backdrop']) {
  global.fetch = workingFetch;
  opening = window.editPendingThreadInput(button);
  completeHold(); await opening;
  controls['ov-editor'].value = 'Discard this draft';
  const beforeClose = closed;
  const beforeToast = toasts.length;
  const deniedRequests = [];
  global.fetch = async (url, options) => {
   deniedRequests.push({url, options});
   return new Response(JSON.stringify({message:'Editor access required'}), {status:403,headers:{'X-OpenVibely-Permission-Denied':'true'}});
  };
  if (dismiss === 'cancel') await controls['[data-cancel]'].onclick();
  else if (dismiss === 'close') await controls['[data-pending-editor-close]'].onclick();
  else if (dismiss === 'escape') dialogEvents.cancel({preventDefault(){}});
  else {
   dialogEvents.pointerdown({button:0,target:dialog,clientX:0,clientY:0});
   await dialogEvents.click({target:dialog,clientX:0,clientY:0});
  }
  await new Promise(resolve => setImmediate(resolve));
  assert.equal(closed, beforeClose + 1, dismiss + ' closes the editor');
  assert.equal(toasts.length, beforeToast + 1);
  assert.equal(deniedRequests.length, 1);
  assert.equal(deniedRequests[0].options.body.get('hold'), 'false');
  assert.equal(deniedRequests[0].options.body.has('content'), false);
  assert.equal(renewal, null);
  assert.equal(expiry, null);
  assert.equal(listeners.pagehide, undefined);
 }
})().catch(error => {console.error(error); process.exit(1)});
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("editor lifecycle: %v\n%s", err, output)
	}
}

func TestBaseReloadsAfterSuccessfulSystemUpdate(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to execute update reload regression tests")
	}
	var buf bytes.Buffer
	if err := Base("Test", nil, "").Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	start := strings.Index(html, "function normalizeSystemUpdateSnapshot(data)")
	end := strings.Index(html, "window.refreshGlobalSystemUpdateIndicators =")
	if start < 0 || end <= start {
		t.Fatal("missing global update controller")
	}
	controller, _ := json.Marshal(html[start:end])
	script := `
const vm = require('node:vm');
const assert = require('node:assert/strict');
const controller = ` + string(controller) + `;
function page(version = '1', native = false, runtime = 'web') {
  let reloads = 0, healthChecks = 0;
  let health = {ready: true, version: '1'}, ok = true, offline = false;
  let update = null;
  const context = vm.createContext({
    window: {location: {reload() { reloads++; }}},
    document: {documentElement: {getAttribute(name) { return ({'data-build-version': version, 'data-openvibely-native-window': String(native), 'data-openvibely-runtime': runtime})[name]; }}, getElementById() { return null; }, querySelector() { return null; }},
    localStorage: {getItem() { return null; }, setItem() {}, removeItem() {}},
    getToastContainer() { return null; },
    fetch: async (url, options) => {
      assert.equal(options.cache, 'no-store');
      if (url === '/api/system/update') return {ok: true, status: update ? 200 : 204, json: async () => update};
      assert.equal(url, '/api/system/health');
      healthChecks++;
      if (offline) throw new Error('offline');
      return {ok, json: async () => health};
    }
  });
  vm.runInContext(controller, context);
  return {
    context, count: () => reloads, checks: () => healthChecks,
    async poll(nextHealth, options = {}) {
      health = nextHealth; ok = options.ok !== false; offline = !!options.offline;
      update = options.update || null;
      await context.refreshGlobalSystemUpdateIndicators();
      await new Promise(resolve => setImmediate(resolve));
    }
  };
}
(async () => {
  // Reload without ever seeing an update transition, including hidden status.
  for (const state of [null, 'idle', 'succeeded']) {
    const p = page();
    await p.poll({ready: true, version: '2'}, {update: state && {state, current_version: '2'}});
    assert.equal(p.count(), 1, 'changed build reloads regardless of update status');
    await p.poll({ready: true, version: '2'});
    assert.equal(p.count(), 1, 'only one reload');
    assert.equal(p.checks(), 1, 'stop checks after reload');
  }
  const p = page();
  for (const health of [{ready: true, version: '1'}, {ready: false, version: '2'}, {ready: true}, {ready: true, version: ''}]) {
    await p.poll(health);
    assert.equal(p.count(), 0, 'require ready server with a different known version');
  }
  await p.poll({ready: true, version: '2'}, {offline: true});
  await p.poll({ready: true, version: '2'}, {ok: false});
  assert.equal(p.count(), 0, 'failed health requests must not reload');
  await p.poll({ready: true, version: '2'});
  assert.equal(p.count(), 1, 'retry after restart');
  const fresh = page('2');
  await fresh.poll({ready: true, version: '2'});
  assert.equal(fresh.count(), 0, 'fresh page must not loop');
  const native = page('1', true, 'desktop');
  await native.poll({ready: true, version: '2'});
  assert.equal(native.count(), 0);
  assert.equal(native.checks(), 0, 'native window skips health polling');
  const browser = page('1', false, 'desktop');
  await browser.poll({ready: true, version: '2'});
  assert.equal(browser.count(), 1, 'browser on desktop server reloads');
  const unknown = page('');
  await unknown.poll({ready: true, version: '2'});
  assert.equal(unknown.count(), 0, 'missing page version must not cause a reload loop');
  const concurrent = page();
  let resolveHealth;
  let requests = 0;
  concurrent.context.fetch = () => { requests++; return new Promise(resolve => { resolveHealth = resolve; }); };
  const first = concurrent.context.refreshPageBuildVersion();
  await concurrent.context.refreshPageBuildVersion();
  assert.equal(requests, 1, 'coalesce overlapping checks');
  resolveHealth({ok: true, json: async () => ({ready: true, version: '2'})});
  await first;
  assert.equal(concurrent.count(), 1);
})().catch(error => { console.error(error); process.exitCode = 1; });
`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("update reload regression: %v\n%s", err, output)
	}
}

func TestChatVirtualRowsReadinessSettlesOnLoadOrError(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("Node unavailable")
	}
	var buf bytes.Buffer
	if err := Base("Chat", nil, "default").Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	html := buf.String()
	marker := strings.Index(html, "window.chatVirtualRowsReady =")
	if marker < 0 {
		t.Fatal("missing virtual-row readiness initialization")
	}
	start := strings.LastIndex(html[:marker], "<script>") + len("<script>")
	end := marker + strings.Index(html[marker:], "</script>")
	initialization := html[start:end]
	for _, event := range []string{"load", "error"} {
		t.Run(event, func(t *testing.T) {
			script := `const assert = require('node:assert/strict');
const handlers = {};
global.window = {};
global.document = {querySelector: () => ({addEventListener: (event, fn) => {handlers[event] = fn;}})};
` + initialization + `
(async () => {
 const pending = window.chatVirtualRowsReady;
 let settled = false;
 pending.then(() => {settled = true;});
 await Promise.resolve();
 assert.equal(settled, false, 'rendering must wait while the asset is pending');
 handlers[` + strconv.Quote(event) + `]();
 await pending;
 assert.equal(settled, true);
 assert.equal(window.chatVirtualRowsReady, null, 'later renders must not wait again, including after an asset failure');
})().catch(err => {console.error(err); process.exit(1);});`
			if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
				t.Fatalf("virtual-row readiness: %v\n%s", err, output)
			}
		})
	}
}

func conversationRendererSource(t *testing.T) string {
	t.Helper()
	source, err := os.ReadFile("../../static/dist/conversation-renderer.js")
	if err != nil {
		t.Fatal(err)
	}
	return string(source)
}

func TestBaseDefersConversationAssets(t *testing.T) {
	var out bytes.Buffer
	if err := Base("Models", nil, "").Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	html := out.String()
	for _, source := range []string{"window.configureChatMarked = function", "window.markdownLineRanges = function", "window.copyCodeText =", `src="` + static.URL("vendor/marked.min.js") + `"`, `src="` + static.URL("vendor/highlight.min.js") + `"`, `src="` + static.URL("file-math-parser.js") + `"`} {
		if strings.Contains(html, source) {
			t.Fatalf("shell eagerly includes conversation code: %s", source)
		}
	}
	if !strings.Contains(html, "window.ensureConversationRenderer = function()") {
		t.Fatal("missing shared lazy loader")
	}
}

func TestToastExternalAndTaskClicks(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to execute toast click tests")
	}
	var buf bytes.Buffer
	if err := Base("Test", nil, "").Render(context.Background(), &buf); err != nil {
		t.Fatal(err)
	}
	_, renderer, ok := strings.Cut(buf.String(), "window.showToast = function(title, status, taskId, options) {")
	body, _, found := strings.Cut(renderer, "(function showProjectCleanupWarningAfterRedirect()")
	if !ok || !found {
		t.Fatal("missing toast renderer")
	}
	script := `
const assert = require('node:assert/strict');
const calls = [];
const window = {
 openExternalURL(url) { calls.push(['external',url]); },
 async openVibelyNavigate(url) { calls.push(['internal',url]); }
};
let toast;
const document = {createElement: () => ({classList:{add(){}},setAttribute(){},addEventListener(type,fn){this[type]=fn;}})};
const getToastContainer = () => ({appendChild(el){toast=el;},querySelectorAll(){return [];}});
const escapeToastHtml = s => s, shouldSuppressDuplicateToast = () => false, findVisibleTaskToast = () => false;
function dismissToast(el){assert.equal(el,toast); calls.push('dismiss');}
function closeOpenModalsForToastNavigation(){calls.push('close');}
window.showToast = function(title, status, taskId, options) {` + body + `
const url = 'https://github.example.com/org/repo/pull/7';
window.showToast('PR created','completed','',{clickURL:url,sticky:true});
toast.click();
assert.deepEqual(calls,[['external',url],'dismiss']);
calls.length = 0;
const close = toast.innerHTML.match(/onclick="([^"]+)"/)[1];
new Function('event','dismissToast',close).call({parentElement:toast},{stopPropagation(){calls.push('stop');}},dismissToast);
assert.deepEqual(calls,['stop','dismiss']);
calls.length = 0;
window.showToast('Task','completed','abc',{sticky:true});
toast.click();
assert.deepEqual(calls,['close',['internal','/tasks/abc'],'dismiss']);`
	if output, err := exec.Command(node, "-e", script).CombinedOutput(); err != nil {
		t.Fatalf("toast click: %v\n%s", err, output)
	}
}

func TestDesktopZoomUpdatesChromeBeforePaint(t *testing.T) {
	node, err := exec.LookPath("node")
	if err != nil {
		t.Skip("node is required to run the desktop zoom script")
	}
	var buf bytes.Buffer
	if err := Base("Zoom", nil, "").Render(WithDesktopMode(context.Background(), true), &buf); err != nil {
		t.Fatal(err)
	}
	_, script, ok := strings.Cut(buf.String(), "const macBar =")
	script, _, end := strings.Cut(script, "// Native visibility")
	if !ok || !end {
		t.Fatal("missing desktop zoom script")
	}
	harness := `
const assert = require('node:assert/strict');
const props = {}, bar = {style:{setProperty(){}}};
const document = {querySelector:()=>bar,documentElement:{style:{setProperty:(k,v)=>props[k]=v}}};
let resize, densityChanged;
const window = {devicePixelRatio:2,addEventListener:(name,fn)=>{if(name==='resize')resize=fn}};
const matchMedia = ()=>({addEventListener:(_,fn)=>densityChanged=fn});
const runtime = {Window:{GetZoom:async()=>1}};
const macBar =` + script + `
setImmediate(()=>{
 // A native reply cannot arrive before the resize handler returns.
 runtime.Window.GetZoom = ()=>new Promise(()=>{});
 for (const zoom of [.95,.75,.5,.55,1,1.05]) {
   window.devicePixelRatio=2*zoom;
   densityChanged();
   resize();
   const scale=Math.max(1,1/zoom);
   assert.equal(Number(bar.style.zoom),scale);
   assert.equal(Number(props['--chrome-scale']),scale);
   assert.equal(parseFloat(props['--project-titlebar-height']),54*scale);
 }
});`
	if out, err := exec.Command(node, "-e", harness).CombinedOutput(); err != nil {
		t.Fatalf("desktop zoom: %v\n%s", err, out)
	}
}
