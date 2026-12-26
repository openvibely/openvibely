package components

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
)

func TestBreadcrumbSelectorCaretOnlyUsesRealTriggerDimensions(t *testing.T) {
	var out bytes.Buffer
	if err := BreadcrumbSelector(models.BreadcrumbSelector{
		ID: "automation-resource-selector", Kind: "Automation", CurrentID: "automation-1",
		CurrentName: "Editable Automation", SearchURL: "/breadcrumb-selectors/automations", CaretOnly: true,
	}).Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	body := out.String()
	buttonMatch := regexp.MustCompile(`<button[^>]*class="([^"]*)"[^>]*data-breadcrumb-selector-caret-only`).FindStringSubmatch(body)
	if len(buttonMatch) != 2 {
		t.Fatalf("caret-only selector button not found: %s", body)
	}
	classes := buttonMatch[1]
	if !strings.Contains(classes, `h-8 w-7 justify-center px-0`) {
		t.Fatalf("caret-only selector is missing its explicit trigger dimensions: %q", classes)
	}
	if strings.Contains(classes, `max-w-full gap-1 px-1 text-2xl`) {
		t.Fatal("caret-only selector rendered the normal constrained trigger classes")
	}
}

func TestBreadcrumbSelectorRendersAccessibleBoundedDialog(t *testing.T) {
	var out bytes.Buffer
	err := BreadcrumbSelector(models.BreadcrumbSelector{
		ID:          "task-resource-selector",
		Kind:        "Task",
		CurrentID:   "task-1",
		CurrentName: "A very long current task title",
		SearchURL:   "/breadcrumb-selectors/tasks?project_id=project-1&current_id=task-1",
		ContextName: "tab", ContextValue: "changes",
		OriginName: "from", OriginValue: "schedule"}).Render(context.Background(), &out)
	if err != nil {
		t.Fatal(err)
	}
	body := out.String()
	for _, want := range []string{
		`data-breadcrumb-selector`, `aria-expanded="false"`, `aria-haspopup="dialog"`,
		`role="dialog"`, `aria-modal="true"`, `aria-label="Select Task"`, `Search Tasks`, `type="text"`,
		`hx-trigger="input changed delay:200ms, search"`, `hx-sync="this:replace"`,
		`hx-include="closest [data-breadcrumb-selector]"`, `name="tab" value="changes"`,
		`name="from" value="schedule" data-breadcrumb-selector-origin`, `max-w-[calc(100vw-1rem)]`, `overflow-hidden`, `data-breadcrumb-selector-status`,
		`data-searchable-selector-search-shell`, `class="ov-menu-search"`,
		`class="w-full"`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in selector markup", want)
		}
	}
	for _, forbidden := range []string{`type="search"`, `data-searchable-selector-header`, `data-searchable-selector-close`, `aria-labelledby="task-resource-selector-heading"`, `class="modal p-4"`, `class="input input-bordered`, `min-h-8 items-center border-t`, `1 result.`, `2 results.`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("selector markup should not contain %q", forbidden)
		}
	}
	if !strings.Contains(body, `[data-breadcrumb-selector] [data-breadcrumb-selector-button]:focus-visible { outline:none; }`) {
		t.Error("breadcrumb selector trigger must not show the primary focus ring")
	}
}

func TestBrowserFunctional_BreadcrumbSelectorKeyboardFocusAndContainmentInChrome(t *testing.T) {
	chrome := testChromePath(t)
	var selector bytes.Buffer
	if err := BreadcrumbSelector(models.BreadcrumbSelector{ID: "browser-selector", Kind: "Task", CurrentID: "one", CurrentName: "Current", SearchURL: "/results"}).Render(context.Background(), &selector); err != nil {
		t.Fatal(err)
	}
	var results bytes.Buffer
	if err := BreadcrumbSelectorResults("Task", "one", []models.BreadcrumbSelectorItem{{ID: "one", Name: "Current", URL: "/tasks/one"}, {ID: "two", Name: "Other", URL: "/tasks/two"}}, false, false, "project-1").Render(context.Background(), &results); err != nil {
		t.Fatal(err)
	}
	runner := `<script>
	window.openVibelyNavigate = function(url) { window.__selectedURL = url; return Promise.resolve(); };
	window.addEventListener('DOMContentLoaded', function() {
	  (async function() {
	    function waitFor(check) { return new Promise(function(resolve, reject) { var started=Date.now(); (function poll(){ if(check()) return resolve(); if(Date.now()-started>5000) return reject(new Error('timeout')); setTimeout(poll,20); })(); }); }
	    var button=document.querySelector('[data-breadcrumb-selector-button]'); button.focus(); button.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true}));
	    var dialog=document.querySelector('[data-breadcrumb-selector-dialog]'), input=document.querySelector('[data-breadcrumb-selector-search]');
	    if(!dialog.open || button.getAttribute('aria-expanded')!=='true' || document.activeElement!==input) throw new Error('keyboard open or search focus failed');
	    await waitFor(function(){ return document.querySelectorAll('[data-breadcrumb-selector-option]').length===2; });
	    input.dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowDown',bubbles:true}));
	    if(!document.activeElement.matches('[data-breadcrumb-selector-option]')) throw new Error('ArrowDown did not focus an option');
	    document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true,cancelable:true}));
		    if(dialog.open || document.activeElement!==button || button.getAttribute('aria-expanded')!=='false') throw new Error('Escape did not close and restore focus');
		    var clickX=button.getBoundingClientRect().left+24;
		    button.dispatchEvent(new MouseEvent('click',{bubbles:true,cancelable:true,clientX:clickX,clientY:button.getBoundingClientRect().top+8}));
		    await waitFor(function(){ return dialog.open; });
		    var box=dialog.getBoundingClientRect(), triggerBox=button.getBoundingClientRect();
		    if(box.left < 7 || box.right > innerWidth-7 || box.bottom > innerHeight-7) throw new Error('selector escaped viewport: '+JSON.stringify(box));
		    if(Math.abs(box.top-triggerBox.bottom-4) > 2) throw new Error('selector is not anchored below trigger: '+JSON.stringify({box:box,trigger:triggerBox}));
		    if(Math.abs(box.left-triggerBox.left) > 2) throw new Error('selector left edge is not anchored to trigger: '+JSON.stringify({box:box,clickX:clickX}));
		    document.documentElement.setAttribute('data-theme','light');
		    var themeBox=dialog, lightStyle=getComputedStyle(themeBox);
		    var light=[lightStyle.backgroundColor,lightStyle.borderColor,lightStyle.color].join('|');
		    document.documentElement.setAttribute('data-theme','dark');
		    var darkStyle=getComputedStyle(themeBox), dark=[darkStyle.backgroundColor,darkStyle.borderColor,darkStyle.color].join('|');
		    if(light===dark) throw new Error('semantic colors did not respond to dark theme');
		    document.documentElement.setAttribute('data-theme','imported-contrast');
		    var contrastStyle=getComputedStyle(themeBox);
		    if(contrastStyle.backgroundColor!=='rgb(0, 0, 0)' || contrastStyle.color!=='rgb(255, 255, 255)' || contrastStyle.borderColor!=='rgb(255, 255, 255)') throw new Error('imported high-contrast variables were not honored: '+[contrastStyle.backgroundColor,contrastStyle.color,contrastStyle.borderColor].join('|'));
		    if(!dialog.matches('.ov-menu')) throw new Error('shared menu styling missing');	    document.body.setAttribute('data-test-result','pass');
	  })().catch(function(error){ var message=String(error.stack||error); document.body.setAttribute('data-test-result','fail'); document.body.setAttribute('data-test-error',message); document.body.appendChild(document.createTextNode(' BREADCRUMB_TEST_ERROR: '+message)); });
	});
	</script>`
	page := `<!doctype html><html data-theme="light"><head><meta name="viewport" content="width=device-width"><style>dialog{border:0;background:transparent;box-sizing:border-box}.fixed{position:fixed}.m-0{margin:0}.w-\[28rem\]{width:28rem}.max-w-\[calc\(100vw-1rem\)\]{max-width:calc(100vw - 1rem)}.max-h-\[min\(32rem\,calc\(100dvh-1rem\)\)\]{max-height:min(32rem,calc(100dvh - 1rem))}.bg-base-100{background-color:var(--fixture-base)}.border-base-300{border:1px solid var(--fixture-border)}.text-base-content{color:var(--fixture-content)}[data-theme="light"]{--ov-menu-surface:rgb(255,255,255);--ov-border-subtle:rgb(210,210,210);--ov-text-primary:rgb(20,20,20)}[data-theme="dark"]{--ov-menu-surface:rgb(24,24,27);--ov-border-subtle:rgb(82,82,91);--ov-text-primary:rgb(244,244,245)}[data-theme="imported-contrast"]{--ov-menu-surface:rgb(0,0,0);--ov-border-subtle:rgb(255,255,255);--ov-text-primary:rgb(255,255,255)}</style><script src="/htmx.js"></script></head><body data-test-result="pending">` + selector.String() + runner + `</body></html>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/":
			_, _ = fmt.Fprint(w, page)
		case "/htmx.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write(htmx2011)
		case "/results":
			_, _ = fmt.Fprint(w, results.String())
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	runHeadlessChromeFixture(t, chrome, server.URL+"/", "breadcrumb selector keyboard", 900, 20*time.Second)
}

func TestBrowserFunctional_BreadcrumbSelectorKeepsOpenResultsStableOnTaskSSEInChrome(t *testing.T) {
	chrome := testChromePath(t)
	var selector bytes.Buffer
	if err := BreadcrumbSelector(models.BreadcrumbSelector{ID: "live-selector", Kind: "Task", CurrentID: "one", CurrentName: "Current", SearchURL: "/results"}).Render(context.Background(), &selector); err != nil {
		t.Fatal(err)
	}
	renderResults := func(name string) string {
		t.Helper()
		var out bytes.Buffer
		if err := BreadcrumbSelectorResults("Task", "one", []models.BreadcrumbSelectorItem{{ID: "one", Name: name, URL: "/tasks/one", Status: models.StatusPending, Category: models.CategoryActive}, {ID: "two", Name: "Other task", URL: "/tasks/two"}}, false, false, "project-1").Render(context.Background(), &out); err != nil {
			t.Fatalf("render selector results: %v", err)
		}
		return out.String()
	}
	beforeResults := renderResults("Before SSE")
	afterResults := renderResults("After SSE")
	runner := `<script>
	window.addEventListener('DOMContentLoaded', function() {
	  (async function() {
	    function waitFor(check) { return new Promise(function(resolve, reject) { var started=Date.now(); (function poll(){ if(check()) return resolve(); if(Date.now()-started>5000) return reject(new Error('timeout')); setTimeout(poll,20); })(); }); }
	    var button=document.querySelector('[data-breadcrumb-selector-button]');
	    button.click();
	    var dialog=document.querySelector('[data-breadcrumb-selector-dialog]');
	    await waitFor(function(){ return dialog.open && document.querySelector('[data-breadcrumb-selector-results]').textContent.indexOf('Before SSE') !== -1; });
	    var results=document.querySelector('[data-breadcrumb-selector-results]');
	    var hovered=results.querySelectorAll('[data-breadcrumb-selector-option]')[1];
	    hovered.dispatchEvent(new PointerEvent('pointermove', {bubbles:true, pointerType:'mouse'}));
	    if(!hovered.hasAttribute('data-selector-active')) throw new Error('hover did not highlight other task');
	    document.documentElement.style.setProperty('--bc','0.8 0 0');
	    document.documentElement.style.setProperty('--shell-row-selected','rgb(40, 45, 55)');
	    var selected=results.querySelector('[aria-selected="true"]');
	    if(results.querySelector('.ov-menu-check')) throw new Error('obsolete checkmark spacing');
	    if(!selected || getComputedStyle(selected).backgroundColor!=='rgb(40, 45, 55)' || getComputedStyle(hovered).backgroundColor===getComputedStyle(selected).backgroundColor) throw new Error('selection must use task-list color and differ from hover');

	    var replacements=0;
	    var observer=new MutationObserver(function(){ replacements++; });
	    observer.observe(results, {childList:true});
	    for(var i=0;i<4;i++) {
	      window.dispatchEvent(new CustomEvent('sse-task-event', { detail: { type: 'task_status_changed', task_id: 'one', project_id: 'project-live' } }));
	      await new Promise(function(resolve){ setTimeout(resolve,250); });
	    }
	    if(replacements || !hovered.isConnected || !hovered.hasAttribute('data-selector-active')) throw new Error('task events replaced or moved the hovered result');
	    hovered.focus();
	    window.dispatchEvent(new CustomEvent('sse-task-event', { detail: { type: 'task_status_changed', task_id: 'one', project_id: 'project-live' } }));
	    await new Promise(function(resolve){ setTimeout(resolve,300); });
	    if(document.activeElement!==hovered || replacements) throw new Error('task event disturbed keyboard selection');
	    observer.disconnect();
	    var input=document.querySelector('[data-breadcrumb-selector-search]');
	    var destination='';
	    window.openVibelyNavigate=url=>{ destination=url; };
	    input.focus();
	    input.value='Other';
	    input.dispatchEvent(new Event('input', {bubbles:true}));
	    input.dispatchEvent(new KeyboardEvent('keydown', {key:'Enter', bubbles:true, cancelable:true}));
	    if(dialog.open || destination!=='/tasks/two') throw new Error('Enter did not select preview before the server response');
	    input.value='';
	    button.click();
	    await waitFor(function(){ return dialog.open && results.textContent.indexOf('After SSE') !== -1; });
	    var beforeSearch=results.firstElementChild;
	    function filter(q) {
	      input.value=q;
	      input.dispatchEvent(new Event('input', {bubbles:true}));
	      return Array.from(results.querySelectorAll('[data-breadcrumb-selector-option]'), row=>row.dataset.searchableSelectorId).join(',');
	    }
	    if(filter('other')!=='two' || !results.querySelector('[data-selector-active][href="/tasks/two"]')) throw new Error('matching option unavailable before debounce');
	    if(filter('')!=='one,two' || !results.querySelector('[aria-current="true"]')) throw new Error('clear did not restore order');
	    if(filter('nobody')!=='') throw new Error('unmatched task is still selectable');
	    if(filter('SSE')!=='one') throw new Error('current task missing');
	    if(filter('_')!=='one,two') throw new Error('unsupported query narrowed locally');
	    input.value='Other';
	    input.dispatchEvent(new Event('input', {bubbles:true}));
	    await waitFor(function(){ return results.firstElementChild!==beforeSearch; });
	    if(results.querySelector('[data-breadcrumb-selector-option]') || !results.querySelector('[data-breadcrumb-selector-empty]')) throw new Error('stale task remained after server removal');
	    document.body.setAttribute('data-test-result','pass');
	  })().catch(function(error){ var message=String(error.stack||error); document.body.setAttribute('data-test-result','fail'); document.body.setAttribute('data-test-error',message); document.body.appendChild(document.createTextNode(' BREADCRUMB_SSE_TEST_ERROR: '+message)); });
	});
	</script>`
	page := `<!doctype html><html><head><meta name="viewport" content="width=device-width"><style>dialog{border:0;background:transparent;box-sizing:border-box}.fixed{position:fixed}.m-0{margin:0}.w-\[28rem\]{width:28rem}.max-w-\[calc\(100vw-1rem\)\]{max-width:calc(100vw - 1rem)}.max-h-\[min\(32rem\,calc\(100dvh-1rem\)\)\]{max-height:min(32rem,calc(100dvh - 1rem))}</style><script src="/htmx.js"></script></head><body data-test-result="pending">` + selector.String() + runner + `</body></html>`
	var resultRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/":
			_, _ = fmt.Fprint(w, page)
		case "/htmx.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write(htmx2011)
		case "/results":
			if r.URL.Query().Get("search") == "Other" {
				_ = BreadcrumbSelectorResults("Task", "one", nil, false, true, "project-1").Render(r.Context(), w)
			} else if resultRequests.Add(1) == 1 {
				_, _ = fmt.Fprint(w, beforeResults)
			} else {
				_, _ = fmt.Fprint(w, afterResults)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	runHeadlessChromeFixture(t, chrome, server.URL+"/", "breadcrumb selector stable SSE results", 8000, 20*time.Second)
}

func TestBrowserFunctional_BreadcrumbSelectorLongTitleClampsInsideNarrowViewportInChrome(t *testing.T) {
	chrome := testChromePath(t)
	var selector bytes.Buffer
	if err := BreadcrumbSelector(models.BreadcrumbSelector{
		ID:          "narrow-selector",
		Kind:        "Task",
		CurrentID:   "one",
		CurrentName: "A very long current task title that must truncate beside the breadcrumb caret",
		SearchURL:   "/results",
	}).Render(context.Background(), &selector); err != nil {
		t.Fatal(err)
	}

	runner := `<script>
	window.addEventListener('DOMContentLoaded', function() {
	  try {
	    var button=document.querySelector('[data-breadcrumb-selector-button]');
	    var caret=button.querySelector('[data-breadcrumb-selector-caret]');
	    button.click();
	    var dialog=document.querySelector('[data-breadcrumb-selector-dialog]');
	    var box=dialog.getBoundingClientRect(), triggerBox=button.getBoundingClientRect(), caretBox=caret.getBoundingClientRect();
	    if(innerWidth > 390) throw new Error('fixture is not using a narrow viewport: '+innerWidth);
	    if(!dialog.open) throw new Error('selector did not open');
	    if(box.left < 7 || box.right > innerWidth-7 || box.bottom > innerHeight-7) throw new Error('clamped selector escaped narrow viewport: '+JSON.stringify({box:box,viewport:[innerWidth,innerHeight]}));
	    if(Math.abs(box.top-triggerBox.bottom-4) > 2) throw new Error('clamped selector is not below trigger: '+JSON.stringify({box:box,trigger:triggerBox}));
	    if(Math.abs(box.left-caretBox.left) < 8) throw new Error('long-title selector was not clamped away from overflowing caret anchor: '+JSON.stringify({box:box,caret:caretBox}));
	    if(button.scrollWidth <= button.clientWidth) throw new Error('long breadcrumb title did not exercise truncation');
	    document.body.setAttribute('data-test-result','pass');
	  } catch(error) {
	    var message=String(error.stack||error);
	    document.body.setAttribute('data-test-result','fail');
	    document.body.setAttribute('data-test-error',message);
	    document.body.appendChild(document.createTextNode(' BREADCRUMB_NARROW_TEST_ERROR: '+message));
	  }
	});
	</script>`
	page := `<!doctype html><html><head><meta name="viewport" content="width=device-width"><style>html,body{margin:0;width:100%;overflow:hidden}body{font-family:sans-serif}.fixture{box-sizing:border-box;display:flex;justify-content:flex-end;padding:16px 8px 0 110px;width:100%}.fixture>[data-breadcrumb-selector]{min-width:0}.fixture button{max-width:100%;overflow:hidden}.fixture button span{overflow:hidden;text-overflow:ellipsis;white-space:nowrap}dialog{border:1px solid #ccc;background:#fff;box-sizing:border-box}.fixed{position:fixed}.m-0{margin:0}.w-\[28rem\]{width:28rem}.max-w-\[calc\(100vw-1rem\)\]{max-width:calc(100vw - 1rem)}.max-h-\[min\(32rem\,calc\(100dvh-1rem\)\)\]{max-height:min(32rem,calc(100dvh - 1rem))}</style></head><body data-test-result="pending"><div class="fixture">` + selector.String() + `</div>` + runner + `</body></html>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		_, _ = fmt.Fprint(w, page)
	}))
	defer server.Close()
	runHeadlessChromeCDPFixture(t, chrome, server.URL+"/", "mobile breadcrumb", 375, 667, 10*time.Second)
}

func runHeadlessChromeCDPFixture(t *testing.T, chrome, targetURL, name string, width, height int, timeout time.Duration) {
	t.Helper()
	debugListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve Chrome debugging port: %v", err)
	}
	debugPort := debugListener.Addr().(*net.TCPAddr).Port
	_ = debugListener.Close()

	stderrPath := filepath.Join(t.TempDir(), "breadcrumb-mobile.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatalf("create Chrome stderr: %v", err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer",
		"--disable-dev-shm-usage", "--disable-background-networking", "--no-first-run", "--no-default-browser-check",
		fmt.Sprintf("--remote-debugging-port=%d", debugPort),
		"about:blank",
	)
	cmd.Stderr = stderrFile
	configureTestBrowserProcess(cmd)
	if err := startTestBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome %s fixture: %v", name, err)
	}
	defer stopTestBrowserProcess(cmd)

	type debugTarget struct {
		Type                 string `json:"type"`
		URL                  string `json:"url"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	var target debugTarget
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		resp, requestErr := http.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", debugPort))
		if requestErr == nil {
			var targets []debugTarget
			decodeErr := json.NewDecoder(resp.Body).Decode(&targets)
			_ = resp.Body.Close()
			if decodeErr == nil {
				for _, candidate := range targets {
					if candidate.Type == "page" && candidate.URL == "about:blank" && candidate.WebSocketDebuggerURL != "" {
						target = candidate
						break
					}
				}
			}
		}
		if target.WebSocketDebuggerURL != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if target.WebSocketDebuggerURL == "" {
		t.Fatalf("find Chrome debugging target for %s fixture", name)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, target.WebSocketDebuggerURL, nil)
	if err != nil {
		t.Fatalf("connect to Chrome debugging target for %s fixture: %v", name, err)
	}
	defer conn.CloseNow()

	nextID := 0
	call := func(method string, params any, result any) bool {
		t.Helper()
		nextID++
		request, marshalErr := json.Marshal(map[string]any{"id": nextID, "method": method, "params": params})
		if marshalErr != nil {
			t.Fatalf("marshal CDP %s request: %v", method, marshalErr)
		}
		if err := conn.Write(ctx, websocket.MessageText, request); err != nil {
			t.Fatalf("write CDP %s request: %v", method, err)
		}
		for {
			_, message, readErr := conn.Read(ctx)
			if readErr != nil {
				t.Fatalf("read CDP %s response: %v", method, readErr)
			}
			var response struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if json.Unmarshal(message, &response) != nil || response.ID != nextID {
				continue
			}
			if len(response.Error) > 0 {
				// Reloading fixtures can invalidate the execution context between
				// polling requests. Let the next poll inspect the new document.
				var protocolError struct {
					Code    int    `json:"code"`
					Message string `json:"message"`
				}
				if method == "Runtime.evaluate" && json.Unmarshal(response.Error, &protocolError) == nil && protocolError.Code == -32000 {
					switch protocolError.Message {
					case "Inspected target navigated or closed", "Execution context was destroyed.", "Cannot find context with specified id":
						return false
					}
				}
				t.Fatalf("CDP %s error: %s", method, response.Error)
			}
			if result != nil && len(response.Result) > 0 {
				if err := json.Unmarshal(response.Result, result); err != nil {
					t.Fatalf("decode CDP %s result: %v", method, err)
				}
			}
			return true
		}
	}

	call("Emulation.setDeviceMetricsOverride", map[string]any{
		"width": width, "height": height, "deviceScaleFactor": 1, "mobile": true,
	}, nil)
	call("Page.navigate", map[string]any{"url": targetURL}, nil)

	result := "pending"
	for deadline := time.Now().Add(timeout); time.Now().Before(deadline); {
		var response struct {
			Result struct {
				Value string `json:"value"`
			} `json:"result"`
		}
		if !call("Runtime.evaluate", map[string]any{
			"expression":    `document.body ? (document.body.getAttribute('data-test-result') || 'pending') + ':' + (document.body.getAttribute('data-test-error') || '') + ' | url=' + location.href + ' ready=' + document.readyState + ' width=' + innerWidth + ' tail=' + document.body.innerText.slice(-500) : 'pending: | url=' + location.href + ' ready=' + document.readyState`,
			"returnByValue": true,
		}, &response) {
			time.Sleep(25 * time.Millisecond)
			continue
		}
		result = response.Result.Value
		if strings.HasPrefix(result, "pass:") {
			return
		}
		if strings.HasPrefix(result, "fail:") {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	stderr, _ := os.ReadFile(stderrPath)
	if len(stderr) > 5000 {
		stderr = stderr[len(stderr)-5000:]
	}
	t.Fatalf("real %s fixture failed: %s\nChrome stderr tail:\n%s", name, result, stderr)
}

func TestBreadcrumbSelectorResultsMarksCurrentAndUsesAuthoritativeURLs(t *testing.T) {
	var out bytes.Buffer
	err := BreadcrumbSelectorResults("Task", "task-1", []models.BreadcrumbSelectorItem{
		{ID: "task-1", Name: "Current", URL: "/tasks/task-1?project_id=project-1&tab=changes", Status: models.StatusPending, Category: models.CategoryActive},
		{ID: "task-2", Name: "Other", URL: "/tasks/task-2?project_id=project-1&tab=changes", Status: models.StatusRunning, Category: models.CategoryActive},
		{ID: "task-3", Name: "Merged", URL: "/tasks/task-3?project_id=project-1&tab=changes", Status: models.StatusCompleted, Category: models.CategoryCompleted, MergeStatus: models.MergeStatusMerged},
		{ID: "task-4", Name: "Merge Failed", URL: "/tasks/task-4?project_id=project-1&tab=changes", Status: models.StatusCompleted, Category: models.CategoryCompleted, MergeStatus: models.MergeStatusFailed},
		{ID: "task-pr", Name: "Review", URL: "/tasks/task-pr", Status: models.StatusCompleted, HasOpenPullRequest: true},
		{ID: "task-5", Name: "Merge Conflict", URL: "/tasks/task-5?project_id=project-1&tab=changes", Status: models.StatusCompleted, Category: models.CategoryCompleted, MergeStatus: models.MergeStatusConflict},
	}, false, false, "project-1").Render(context.Background(), &out)
	if err != nil {
		t.Fatal(err)
	}
	body := out.String()
	for _, want := range []string{`role="listbox"`, `aria-selected="true"`, `aria-current="true"`, `data-breadcrumb-selector-option`, `data-task-state-icon`, `data-task-state="pr-open"`, `Task state: Pull request open`, `data-task-state="queued"`, `data-task-state="running"`, `data-task-state="merged"`, `data-task-state="merge-failed"`, `data-task-state="merge-conflict"`, `Task state: In Progress`, `Task state: Merged`, `Task state: Merge failed`, `Task state: Merge conflict`, `ov-menu-option`, `w-full max-w-full`, `overflow-hidden`, `class="min-w-0 flex-1 truncate"`, `/tasks/task-2?project_id=project-1&amp;tab=changes`} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in results markup", want)
		}
	}
	for _, forbidden := range []string{`text-warning`, `break-words`} {
		if strings.Contains(body, forbidden) {
			t.Errorf("breadcrumb selector results should not contain %q", forbidden)
		}
	}
}

func TestBreadcrumbPreviewOnlyForCompleteLists(t *testing.T) {
	for _, tc := range []struct {
		kind, project         string
		more, active, preview bool
	}{
		{"Task", "p", false, false, true},
		{"Task", "p", true, false, false},
		{"Task", "p", false, true, false},
		{"Task", models.AllProjectsID, false, false, false},
		{"Automation", "p", false, false, true},
		{"Automation", "p", true, false, false},
		{"Automation", "p", false, true, false},
		{"Automation", "p", true, true, false},
		{"Automation", models.AllProjectsID, false, true, false},
		{"Automation", models.AllProjectsID, false, false, false},
		{"Custom page", "p", false, false, true},
		{"Custom page", "p", true, false, false},
		{"Custom page", "p", false, true, false},
		{"Custom page", "p", true, true, false},
		{"Custom page", models.AllProjectsID, false, true, false},
		{"Custom page", models.AllProjectsID, false, false, false},
	} {
		var out bytes.Buffer
		if err := BreadcrumbSelectorResults(tc.kind, "", []models.BreadcrumbSelectorItem{{ID: "1", Name: "one"}}, tc.more, tc.active, tc.project).Render(context.Background(), &out); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(out.String(), "data-complete-resource-search") != (tc.active && !tc.more && tc.project == "p" && tc.kind != "Task") {
			t.Errorf("unexpected refinement marker for %+v", tc)
		}
		if strings.Contains(out.String(), "data-complete-task-list") != (tc.preview && tc.kind == "Task") ||
			strings.Contains(out.String(), "data-complete-automation-list") != (tc.preview && tc.kind == "Automation") ||
			strings.Contains(out.String(), "data-complete-page-list") != (tc.preview && tc.kind == "Custom page") {
			t.Errorf("unexpected preview marker for %+v", tc)
		}
	}
}

func TestBrowserFunctional_BreadcrumbAutomationPreview(t *testing.T) {
	testUngroupedBreadcrumbPreview(t, "Automation", "/automations/")
}

func TestBrowserFunctional_BreadcrumbCustomPagePreview(t *testing.T) {
	testUngroupedBreadcrumbPreview(t, "Custom page", "/p/")
}

func testUngroupedBreadcrumbPreview(t *testing.T, kind, prefix string) {
	chrome := testChromePath(t)
	var selector bytes.Buffer
	if err := BreadcrumbSelector(models.BreadcrumbSelector{ID: "automation-selector", Kind: kind, CurrentID: "today", CurrentName: "Daily", SearchURL: "/results"}).Render(t.Context(), &selector); err != nil {
		t.Fatal(err)
	}
	items := []models.BreadcrumbSelectorItem{
		{ID: "today", Name: "Daily", URL: prefix + "today"},
		{ID: "post", Name: "Post build", URL: prefix + "post"},
		{ID: "docs", Name: "Build docs", URL: prefix + "docs"},
		{ID: "build", Name: "Build", URL: prefix + "build"},
	}
	runner := `<script>
	window.openVibelyNavigate = url => { window.selected = url; };
	document.addEventListener('htmx:afterSettle', function(event) {
		const results = document.querySelector('[data-breadcrumb-selector-results]');
		const input = document.querySelector('[data-breadcrumb-selector-search]');
		function filter(value) {
			input.value = value;
			input.dispatchEvent(new Event('input', {bubbles:true}));
			return Array.from(results.querySelectorAll('[role=option]'), e => e.dataset.searchableSelectorId).join(',');
		}
		try {
			if (results.querySelector('[data-breadcrumb-selector-empty]')) {
				if (results.querySelector('[role=option]')) throw Error('removed item still visible');
				document.body.dataset.testResult='pass';
				return;
			}
			if (results.querySelector('[data-complete-resource-search]')) {
				if (filter('uild d') !== 'docs') throw Error('settled refinement failed');
				if (filter('ui') !== 'post,docs,build') throw Error('widening revived earlier rows');
				if (filter('uild_') !== 'post,docs,build') throw Error('wildcard narrowed locally');
				if (filter('Post') !== 'post,docs,build') throw Error('unrelated query used a partial list');
				return;
			}
			if (filter('BUILD') !== 'build,docs,post') throw Error('wrong order');
			if (filter('') !== 'today,post,docs,build') throw Error('clear did not restore list');
			if (!window.selected) {
				filter('Build docs');
				input.dispatchEvent(new KeyboardEvent('keydown', {key:'Enter', bubbles:true, cancelable:true}));
				if (window.selected !== '` + prefix + `docs') throw Error('Enter selected wrong item');
				document.querySelector('[data-breadcrumb-selector-button]').click();
			} else {
				if (filter('uild') !== 'post,docs,build') throw Error('missing preview');
			}
		} catch (e) {
			document.body.dataset.testResult='fail';
			document.body.dataset.testError=e.message;
		}
	});
	window.addEventListener('DOMContentLoaded', () => document.querySelector('[data-breadcrumb-selector-button]').click());
	</script>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/":
			fmt.Fprint(w, `<!doctype html><script src="/htmx.js"></script><body data-test-result="pending">`+selector.String()+runner+`</body>`)
		case "/htmx.js":
			w.Header().Set("Content-Type", "text/javascript")
			w.Write(htmx2011)
		case "/results":
			list := items
			if r.URL.Query().Get("search") == "uild" {
				list = items[1:]
			} else if r.URL.Query().Get("search") == "Post" {
				list = nil
			}
			_ = BreadcrumbSelectorResults(kind, "today", list, false, r.URL.Query().Get("search") != "", "project-1").Render(r.Context(), w)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	runHeadlessChromeFixture(t, chrome, server.URL+"/", kind+" preview", 3500, 20*time.Second)
}
