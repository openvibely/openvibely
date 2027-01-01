package pages

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_SidebarProjectSelectorSearchAndSwitchInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projects := []models.Project{
		{ID: "default", Name: "Default", IsDefault: true},
		{ID: "payments-api", Name: "Payments API"},
		{ID: "payments-web", Name: "Payments Web"},
		{ID: "payments-web-copy", Name: "Payments Web"},
		{ID: "swarm-workspace", Name: "Swarm Workspace"},
	}
	for i := 0; i < 24; i++ {
		projects = append(projects, models.Project{ID: fmt.Sprintf("project-%02d", i), Name: fmt.Sprintf("Project %02d", i)})
	}

	var rendered bytes.Buffer
	if err := layout.Sidebar(projects, "default").Render(context.Background(), &rendered); err != nil {
		t.Fatalf("render Sidebar: %v", err)
	}
	sidebarHTML := rendered.String()
	scriptPattern := regexp.MustCompile(`(?s)<script>(.*?)</script>`)
	var selectorScripts strings.Builder
	for _, match := range scriptPattern.FindAllStringSubmatch(sidebarHTML, -1) {
		body := match[1]
		if strings.Contains(body, "window.ovMenuController") || strings.Contains(body, "window.openVibelySearchableSelectorInstalled") || strings.Contains(body, "function persistSelectedProject") {
			selectorScripts.WriteString("<script>")
			selectorScripts.WriteString(body)
			selectorScripts.WriteString("</script>")
		}
	}
	if !strings.Contains(selectorScripts.String(), "window.openVibelySearchableSelectorInstalled") || !strings.Contains(selectorScripts.String(), "function persistSelectedProject") {
		t.Fatal("could not isolate the production project selector scripts")
	}
	var breadcrumbRendered bytes.Buffer
	if err := components.BreadcrumbSelector(models.BreadcrumbSelector{
		ID: "task-selector", Kind: "Task", CurrentID: "task-current", CurrentName: "Current Task", SearchURL: "/tasks/select",
	}).Render(context.Background(), &breadcrumbRendered); err != nil {
		t.Fatalf("render BreadcrumbSelector: %v", err)
	}
	var breadcrumbResults bytes.Buffer
	if err := components.BreadcrumbSelectorResults("Task", "task-current", []models.BreadcrumbSelectorItem{{ID: "task-current", Name: "Current Task", URL: "/tasks/task-current"}}, false, false, "project-1").Render(context.Background(), &breadcrumbResults); err != nil {
		t.Fatalf("render BreadcrumbSelectorResults: %v", err)
	}
	breadcrumbHTML := scriptPattern.ReplaceAllString(breadcrumbRendered.String(), "") + `<div data-parity-breadcrumb-results>` + breadcrumbResults.String() + `</div>`

	markup := scriptPattern.ReplaceAllString(sidebarHTML, "")

	runner := `<script>
window.addEventListener('DOMContentLoaded', function() {
  function report(status, message) {
    return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method: 'POST'});
  }
  function fail(message) { throw new Error(message); }
  function key(target, value) {
    target.dispatchEvent(new KeyboardEvent('keydown', {key: value, bubbles: true, cancelable: true}));
  }
  function visibleOptions() {
    return Array.prototype.slice.call(document.querySelectorAll('[data-project-selector-option]')).filter(function(option) { return option.getClientRects().length > 0; });
  }
  function typeSearch(input, value) {
    input.focus();
    input.select();
    if (!document.execCommand('insertText', false, value)) fail('browser text insertion was not supported');
  }
  function clearSearch(input) {
    input.value = '';
    input.dispatchEvent(new Event('input', {bubbles: true}));
  }
  function wait(ms) { return new Promise(function(resolve) { setTimeout(resolve, ms); }); }
  function closed(dialog) { return new Promise(function(resolve) { dialog.addEventListener('close', resolve, {once: true}); }); }
  (async function() {
    var root = document.querySelector('[data-project-selector]');
    var trigger = document.getElementById('project-selector-trigger');
    var dialog = document.getElementById('project-selector-dialog');
    var search = document.getElementById('project-selector-search');
    var select = document.getElementById('project-selector');
    var noMatch = document.querySelector('[data-project-selector-no-match]');
    var main = document.createElement('main');
    main.id = 'main-content';
    document.body.appendChild(main);
    if (!root || !trigger || !dialog || !search || !select || !noMatch) fail('project selector fixture is incomplete');
    if (typeof search.oninput !== 'function' || typeof search.onsearch !== 'function') fail('project search is not directly wired like the breadcrumb search input');
    if (search.type !== 'text') fail('project selector search exposes a browser clear affordance');
    if (document.querySelector('[data-project-selector-clear]')) fail('project selector renders a custom clear control');
    var taskDialog = document.querySelector('[data-breadcrumb-selector-dialog]');
    var taskPanel = taskDialog && taskDialog.firstElementChild;
    var projectPanel = dialog.firstElementChild;
    var taskSearch = taskDialog && taskDialog.querySelector('[data-breadcrumb-selector-search]');
    var taskResults = taskDialog && taskDialog.querySelector('[data-breadcrumb-selector-results]');
    var taskMenu = document.querySelector('[data-parity-breadcrumb-results] [role="listbox"]');
    var taskOption = document.querySelector('[data-parity-breadcrumb-results] [data-breadcrumb-selector-option]');
    var projectMenu = dialog.querySelector('[role="listbox"]');
    var projectOption = dialog.querySelector('[data-project-selector-option]');
    function assertSameClasses(projectNode, taskNode, label) {
      if (!projectNode || !taskNode || projectNode.className !== taskNode.className) fail('project selector ' + label + ' styling differs from the task selector');
    }
    assertSameClasses(dialog, taskDialog, 'dialog');
    assertSameClasses(projectPanel, taskPanel, 'panel');
    if (dialog.querySelector('[data-searchable-selector-header], [data-searchable-selector-close]') || taskDialog.querySelector('[data-searchable-selector-header], [data-searchable-selector-close]')) fail('shared selectors must begin with search and render no header or close button');
    assertSameClasses(search, taskSearch, 'search');
    assertSameClasses(dialog.querySelector('[data-project-selector-results]'), taskResults, 'results');
    assertSameClasses(projectMenu, taskMenu, 'menu');
    assertSameClasses(projectOption, taskOption, 'option');
    if (projectPanel.parentElement !== dialog) fail('project selector panel is not directly attached to its dialog like the task selector');
    if (trigger.textContent.trim() !== 'Default') fail('current project label is not rendered');
    ['select', 'select-bordered', 'select-sm', 'w-full', 'sidebar-project-select'].forEach(function(className) {
      if (!trigger.classList.contains(className)) fail('collapsed selector lost its prior visual class: ' + className);
    });
    if (!trigger.querySelector(':scope > svg.project-selector-plus') || trigger.querySelectorAll(':scope > svg').length !== 1) fail('collapsed selector lost its project opener icon');
    if (trigger.hasAttribute('data-project-selector-caret') || trigger.classList.contains('bg-none')) fail('collapsed selector replaced the original select arrow');
    if (document.querySelectorAll('[data-project-selector-option]').length !== 29) fail('all identity-only project options are not rendered');

    // Check left alignment with room to spare, then reopen at the production width.
    dialog.style.width = trigger.getBoundingClientRect().width + 'px';
    trigger.focus();
    if (document.activeElement !== trigger) fail('project selector trigger could not receive focus: active=' + (document.activeElement && document.activeElement.outerHTML));
    key(trigger, 'Enter');
    if (!dialog.open) fail('Enter did not open the project selector');
    if (Math.abs(dialog.getBoundingClientRect().left - trigger.getBoundingClientRect().left) > 2) fail('selector popup is not aligned underneath its trigger');
    if (document.activeElement !== search) fail('opening the selector did not focus search');
    if (document.querySelector('[data-selector-active]').getAttribute('aria-selected') !== 'true') fail('current project is not the initial keyboard selection');
    trigger.setAttribute('data-pointer-over', '');
    key(search, 'Enter');
    if (dialog.open || document.getElementById('project-selector').value !== 'default') fail('immediate Enter did not keep the current project');
    if (trigger.hasAttribute('data-pointer-over') || getComputedStyle(trigger).outlineStyle !== 'none') fail('project trigger retained its selection highlight');
    dialog.style.width = '';
    key(trigger, 'Enter');
    var triggerRect = trigger.getBoundingClientRect();
    var dialogRect = dialog.getBoundingClientRect();
    if (dialogRect.right > window.innerWidth + 1 || dialogRect.left < -1) fail('selector is not contained on the mobile viewport');
    var attachedBelow = Math.abs(dialogRect.top - (triggerRect.bottom + 4));
    var attachedAbove = Math.abs(dialogRect.bottom - (triggerRect.top - 4));
    if (Math.min(attachedBelow, attachedAbove) > 2) fail('selector popup is not attached to its trigger');
    var expectedLeft = Math.min(triggerRect.left, window.innerWidth - dialogRect.width - 8);
    if (Math.abs(dialogRect.left - expectedLeft) > 2) fail('selector popup did not respect the viewport margin');
    if (visibleOptions().length !== 29) fail('initial project options are not all visible');

    if (!window.staleSearchableSelectorSignal || !window.staleSearchableSelectorSignal.aborted) fail('shared selector upgrade did not abort the stale controller');
    window.staleSearchableSelectorEvents = 0;
    typeSearch(search, 'default');
    var currentFiltered = visibleOptions();
    if (currentFiltered.length !== 1 || currentFiltered[0].dataset.projectId !== 'default') fail('searching for the current project did not show it as the sole match');
    if (currentFiltered[0].getAttribute('aria-selected') !== 'true' || currentFiltered[0].querySelector('.ov-menu-check') !== null) fail('matching current project was not shown as selected');

    typeSearch(search, 'swarm');
    if (window.staleSearchableSelectorEvents !== 0) fail('stale searchable selector listener remained active after controller upgrade');
    var swarmFiltered = visibleOptions();
    if (swarmFiltered.length !== 1 || swarmFiltered[0].dataset.projectId !== 'swarm-workspace') fail('typing a project name did not show only the matching non-current project');
    clearSearch(search);
    if (visibleOptions().length !== 29) fail('clearing the project-name search did not restore all projects');

    typeSearch(search, '  pAyMeNtS wEb  ');
    var filtered = visibleOptions();
    if (filtered.length !== 2) fail('trimmed case-insensitive search did not show only duplicate matches');
    if (filtered.some(function(option) { return option.dataset.projectId === 'default'; })) fail('current project remained visible while searching');
    if (filtered.filter(function(option) { return option.dataset.projectName === 'Payments Web'; }).length !== 2) fail('duplicate project names were not independently searchable');

    typeSearch(search, '  does-not-exist  ');
    if (visibleOptions().length !== 0) fail('no-match filtering retained a project');
    if (noMatch.hidden || noMatch.textContent.indexOf('No projects match') === -1) fail('no-match state is not clear');
    clearSearch(search);
    if (search.value !== '' || !noMatch.hidden || visibleOptions().length !== 29) fail('clearing search did not restore all projects: value=' + JSON.stringify(search.value) + ', noMatchHidden=' + noMatch.hidden + ', visible=' + visibleOptions().length + ', hidden=' + Array.prototype.slice.call(document.querySelectorAll('[data-project-selector-option]')).map(function(option) { return option.dataset.projectId + ':' + option.hidden; }).join(','));

    var replacementSearch = search.cloneNode(true);
    search.replaceWith(replacementSearch);
    search = replacementSearch;
    typeSearch(search, 'payments api');
    if (visibleOptions().length !== 1 || visibleOptions()[0].dataset.projectId !== 'payments-api') fail('typing in the live replacement project search did not filter results');
    clearSearch(search);
    if (visibleOptions().length !== 29) fail('clearing after live search replacement did not restore results');

    root.style.position = 'fixed';
    root.style.left = '16px';
    root.style.top = '0';
    root.style.width = '224px';
    var rootRect = root.getBoundingClientRect();
    var unconstrainedTriggerRect = trigger.getBoundingClientRect();
    var triggerOffset = unconstrainedTriggerRect.top - rootRect.top;
    // Equal room above and below still prefers below, just as it does when
    // the trigger is slightly above the midpoint in this constrained viewport.
    for (var midpointOffset of [-1, 0]) {
      root.style.top = ((window.innerHeight - unconstrainedTriggerRect.height) / 2 - triggerOffset + midpointOffset) + 'px';
      window.dispatchEvent(new Event('resize'));
      await wait(0);
      triggerRect = trigger.getBoundingClientRect();
      dialogRect = dialog.getBoundingClientRect();
      if (midpointOffset === 0 && triggerRect.top !== window.innerHeight - triggerRect.bottom) fail('midpoint fixture must have equal room on both sides');
      if (Math.abs(dialogRect.top - (triggerRect.bottom + 4)) > 2) fail('midpoint selector must prefer below its trigger: ' + JSON.stringify({offset:midpointOffset,trigger:triggerRect,dialog:dialogRect,style:dialog.getAttribute('style'),viewport:innerHeight}));
    }
    var desiredTriggerTop = window.innerHeight - 24 - unconstrainedTriggerRect.height;
    root.style.top = Math.max(8, desiredTriggerTop - triggerOffset) + 'px';
    window.dispatchEvent(new Event('resize'));
    await wait(0);
    triggerRect = trigger.getBoundingClientRect();
    dialogRect = dialog.getBoundingClientRect();
    var panel = dialog.firstElementChild;
    var results = document.querySelector('[data-project-selector-results]');
    if (dialogRect.bottom > triggerRect.top - 2) fail('constrained selector did not open upward above its trigger: '+JSON.stringify({trigger:triggerRect,dialog:dialogRect,style:dialog.getAttribute('style'),viewport:[innerWidth,innerHeight]}));
    if (dialogRect.top < 7 || dialogRect.height > triggerRect.top - 10) fail('upward selector escaped its available viewport height');
    if (!panel || !results) fail('constrained selector sizing fixture is incomplete');
    if (panel.getBoundingClientRect().height > dialogRect.height + 1) fail('shared selector panel exceeded the dialog dynamic max height');
    if (getComputedStyle(results).overflowY !== 'auto') fail('selector results pane is not the constrained popup scroll owner');
    if (results.scrollHeight <= results.clientHeight) fail('large constrained project results are not scrollable');
    results.scrollTop = 48;
    if (results.scrollTop <= 0) fail('constrained project results pane did not accept scrolling');

    typeSearch(search, '  pAyMeNtS wEb  ');
    await wait(0);
    dialogRect = dialog.getBoundingClientRect();
    if (Math.abs(dialogRect.bottom - (triggerRect.top - 4)) > 2) fail('filtered upward selector detached from its trigger');
    if (visibleOptions().length !== 2) fail('filtering after upward placement did not update project results');
    clearSearch(search);
    await wait(0);
    dialogRect = dialog.getBoundingClientRect();
    if (Math.abs(dialogRect.bottom - (triggerRect.top - 4)) > 2) fail('cleared upward selector detached from its trigger');
    if (visibleOptions().length !== 29) fail('clearing after upward placement did not restore project results');

    key(search, 'Escape');
    trigger.click();
    key(search, 'ArrowDown');
    if (document.activeElement.dataset.projectId !== 'payments-api') fail('ArrowDown did not advance from the current project');
    if (!document.activeElement.hasAttribute('data-selector-active') || getComputedStyle(document.activeElement).outlineStyle !== 'none') fail('keyboard result did not use hover highlight');
    key(document.activeElement, 'ArrowUp');
    if (document.activeElement.dataset.projectId !== 'default') fail('ArrowDown did not move through project results');
    key(document.activeElement, 'Escape');
    if (dialog.open || document.activeElement !== trigger) fail('Escape did not close the selector and restore trigger focus');

    var navigations = [];
    var preferences = 0;
    // Exercise the production project switch helper while simulating a successful page load.
    window.openVibelyNavigate = function(url) { navigations.push(url); history.pushState({}, '', url); return Promise.resolve(); };
    window.fetch = (function(originalFetch) {
      return function(url, options) {
        if (String(url) === '/ui/preferences') { preferences++; return Promise.resolve({ok: true, status: 204}); }
        return originalFetch(url, options);
      };
    })(window.fetch.bind(window));

    trigger.click();
    var unsaved = document.createElement('dialog');
    unsaved.id = 'unsaved-dialog';
    unsaved.setAttribute('open', '');
    document.body.appendChild(unsaved);
    window.confirm = function() { throw new Error('native confirm must not be used'); };
    var confirmation = document.getElementById('app_confirm_modal');
    document.querySelector('[data-project-id="payments-api"]').click();
    if (!confirmation.open) fail('app confirmation missing');
    var cancelled = closed(confirmation);
    confirmation.querySelector('[autofocus]').click();
    await cancelled;
    await wait(30);
    if (select.value !== 'default' || trigger.textContent.trim() !== 'Default' || navigations.length !== 0 || preferences !== 0) fail('cancelled unsaved project switch changed state');
    if (!unsaved.hasAttribute('open')) fail('cancelled project switch closed the unsaved dialog');
    unsaved.remove();

    history.replaceState({}, '', '/analytics?project_id=default&view=models&range=7d&agent=old-project-agent');
    trigger.click();
    var confirmed = document.createElement('dialog');
    confirmed.id = 'confirmed-dialog';
    confirmed.setAttribute('open', '');
    document.body.appendChild(confirmed);
    key(search, 'ArrowDown');
    key(document.activeElement, 'Enter');
    if (!confirmation.open) fail('app confirmation missing for project switch');
    var accepted = closed(confirmation);
    confirmation.querySelector('[data-confirm-accept]').click();
    await accepted;
    await wait(30);
    // Closing the app dialog restores keyboard focus, so a focus outline is expected here.
    if (select.value !== 'payments-api' || trigger.textContent.trim() !== 'Payments API') fail('confirmed project switch did not update the selected project');
    if (confirmed.hasAttribute('open') || navigations[navigations.length - 1] !== '/analytics?project_id=payments-api&view=models&range=7d' || preferences !== 1) fail('confirmed project switch must retain the analytics tab and period, but clear project-specific filters');
    var retarget = window.sidebarSSERetargets && window.sidebarSSERetargets[window.sidebarSSERetargets.length - 1];
    if (!retarget || retarget[0] !== 'payments-api' || retarget[1] !== '') fail('confirmed project switch did not retarget scoped live events');

    history.replaceState({}, '', '/channels?project_id=payments-api');
    trigger.click();
    document.querySelector('[data-project-id="payments-web"]').click();
    await wait(0);
    if (navigations[navigations.length - 1] !== '/channels?project_id=payments-web') fail('integration page switch did not preserve its route family');

    trigger.click();
    if (!dialog.open) fail('selector did not reopen after navigation');
    document.dispatchEvent(new CustomEvent('htmx:beforeSwap', {bubbles: true, detail: {target: main}}));
    if (dialog.open) fail('main-content HTMX swap retained an open selector');
    history.replaceState({}, '', '/analytics?project_id=payments-web-copy');
    select.value = 'payments-web';
    document.dispatchEvent(new CustomEvent('htmx:afterSwap', {bubbles: true, detail: {target: main}}));
    if (select.value !== 'payments-web-copy' || trigger.textContent.trim() !== 'Payments Web') fail('HTMX route synchronization did not update the project selector');

    window.openVibelySearchableSelectorController.abort.abort();
    search.value = 'swarm';
    search.dispatchEvent(new InputEvent('input', {bubbles: true, inputType: 'insertText', data: 'swarm'}));
    var directlyFiltered = Array.prototype.slice.call(document.querySelectorAll('[data-project-selector-option]')).filter(function(option) { return !option.hidden && !option.classList.contains('hidden'); });
    if (directlyFiltered.length !== 1 || directlyFiltered[0].dataset.projectId !== 'swarm-workspace') fail('project search depended on the delegated document listener instead of its direct shared-component input hook');

    document.body.setAttribute('data-test-result', 'pass');
    await report('pass', '');
  })().catch(async function(error) {
    document.body.setAttribute('data-test-result', 'fail');
    document.body.setAttribute('data-test-error', String(error && error.stack || error));
    await report('fail', String(error && error.stack || error));
  });
});
</script>`

	var confirmation bytes.Buffer
	if err := layout.ConfirmationDialog().Render(context.Background(), &confirmation); err != nil {
		t.Fatal(err)
	}
	var helpers bytes.Buffer
	if err := layout.AggregateProjectHelpers().Render(context.Background(), &helpers); err != nil {
		t.Fatal(err)
	}
	page := `<!doctype html><html data-preference-user-id="local-owner"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width, initial-scale=1">` +
		`<style>dialog[open]{display:block;position:fixed;box-sizing:border-box;width:448px;max-width:calc(100vw - 16px);max-height:calc(100vh - 16px);margin:0;padding:0;overflow:hidden} .modal-box{box-sizing:border-box;width:91.666667%;max-width:32rem;max-height:calc(100vh - 5em);overflow-y:auto} [class~="max-h-[inherit]"]{max-height:inherit}.sr-only{position:absolute;width:1px;height:1px;padding:0;margin:-1px;overflow:hidden;clip:rect(0,0,0,0);white-space:nowrap;border:0}.flex{display:flex}.hidden{display:none!important}.flex-1{flex:1 1 0%}.flex-col{flex-direction:column}.min-h-0{min-height:0}.w-full{width:100%}.max-w-none{max-width:none}.min-w-0{min-width:0}.overflow-hidden{overflow:hidden}.overflow-y-auto{overflow-y:auto}.truncate{overflow:hidden;text-overflow:ellipsis;white-space:nowrap}.sidebar-aside{width:256px}.sidebar-inner{padding:16px}.sidebar-project-select{box-sizing:border-box;height:32px}</style>` +
		`<script src="` + static.URL("page-navigation.js") + `"></script>` +
		`<script>(function(){var staleAbort=new AbortController();window.staleSearchableSelectorSignal=staleAbort.signal;window.openVibelySearchableSelectorInstalled=true;window.openVibelySearchableSelectorVersion=1;window.openVibelySearchableSelectorController={version:1,abort:staleAbort};window.staleSearchableSelectorEvents=0;document.addEventListener('input',function(event){if(event.target.matches&&event.target.matches('[data-searchable-selector-search]'))window.staleSearchableSelectorEvents++;},{signal:staleAbort.signal});window.openVibelyLive={live:function(project,task){window.sidebarSSERetargets=(window.sidebarSSERetargets||[]).concat([[project,task]]);return {command:{project_id:project,task_id:task},close:function(){}}}};window._tabVisibility={dispatchSSEEvent:function(){},registerSSE:function(){return {close:function(){}}},retargetSSE:function(name,url){window.sidebarSSERetargets=(window.sidebarSSERetargets||[]).concat([[name,url]])}};window.htmx={process:function(){},trigger:function(){},ajax:function(){return Promise.resolve();}};})();</script></head><body>` +
		markup + `<script>(function(){var search=document.querySelector('[data-project-selector-search]');var legacy=document.createElement('button');legacy.type='button';legacy.setAttribute('data-project-selector-clear','');legacy.textContent='✕';search.parentElement.appendChild(legacy);})();</script>` + breadcrumbHTML + helpers.String() + selectorScripts.String() + confirmation.String() + runner + `</body></html>`

	browserResult := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/browser-result" {
			browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/ui/preferences" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(page))
	}))
	defer server.Close()

	stderrPath := filepath.Join(t.TempDir(), "sidebar-project-selector-browser.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()

	// --test-type suppresses the --no-sandbox warning infobar, which can appear mid-test and resize the viewport.
	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--test-type", "--disable-gpu", "--disable-software-rasterizer",
		"--disable-dev-shm-usage", "--disable-background-networking", "--disable-background-timer-throttling",
		"--no-first-run", "--no-default-browser-check", "--window-size=390,360",
		server.URL+"/analytics?project_id=default",
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome project selector fixture: %v", err)
	}
	var outcome string
	select {
	case outcome = <-browserResult:
	case <-time.After(30 * time.Second):
		outcome = "fail:timed out waiting for browser result"
	}
	stopBrowserProcess(cmd)
	if !strings.HasPrefix(outcome, "pass:") {
		stderr, _ := os.ReadFile(stderrPath)
		if len(stderr) > 8000 {
			stderr = stderr[len(stderr)-8000:]
		}
		t.Fatalf("project selector browser regression failed: %s\nChrome stderr tail:\n%s", outcome, stderr)
	}
}
