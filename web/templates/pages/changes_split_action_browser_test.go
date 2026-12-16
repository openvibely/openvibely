package pages

import (
	"bytes"
	"context"
	"encoding/json"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/components"
	"net/http"
	"strings"
	"testing"
)

func TestBrowserFunctional_ChangesSplitActionPreferencesAndOneClick(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixtureForTask(t, "", nil, &models.Task{ID: "layer-task", ProjectID: "remote-owner", WorktreeBranch: "task/layer", MergeStatus: models.MergeStatusPending})
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-split-action", func(b *composerFocusCDP) {
		b.waitFor("upstream default ready", `String(document.querySelector('[data-changes-primary]')?.textContent==='Create PR' && !document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]'))`, "true")
		b.waitFor("repository names without remote labels", `JSON.stringify(Array.from(document.querySelector('[data-changes-repo]').options,option=>({label:option.textContent,value:option.value})))`, `[{"label":"upstream/repo","value":"https://github.com/upstream/repo"},{"label":"me/repo","value":"https://github.com/me/repo"}]`)
		b.evaluate(`document.addEventListener('htmx:afterRequest',()=>fetch('/fixture-state').then(r=>r.json()).then(s=>window.actionState=s));'ok'`)
		b.click(`[data-changes-primary]`)
		b.waitFor("PR submitted once", `String(window.actionState?.actions.length===1&&window.actionState.actions[0].base==='main'&&window.actionState.actions[0].target_repo==='https://github.com/upstream/repo')`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.waitFor("settings open", `String(document.querySelector('#changes-split-settings').matches(':popover-open'))`, "true")
		b.click(`[data-changes-mode="local"]`)
		b.waitFor("local default saved", `String(document.querySelector('[data-changes-primary]').textContent==='Merge'&&!document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]'))`, "true")
		b.evaluate(`(()=>{const branch=document.querySelector('[data-changes-local-branch]');branch.value='develop';branch.dispatchEvent(new Event('change',{bubbles:true}));const method=document.querySelector('[data-changes-method]');method.value='squash';method.dispatchEvent(new Event('change',{bubbles:true}));return 'ok';})()`)
		b.waitFor("squash preference saved", `String(document.querySelector('[data-changes-primary]').textContent==='Squash merge'&&!document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]'))`, "true")
		b.clickMenuBackdrop(`[data-changes-settings-toggle]`)
		b.click(`[data-changes-primary]`)
		b.waitFor("local action dispatched once", `String(window.actionState?.actions.length===2&&window.actionState.actions[1].merge_type==='squash'&&window.actionState.actions[1].changes_target==='develop')`, "true")
		b.evaluate(`window.oldSplit=document.querySelector('[data-changes-split]');htmx.ajax('GET','/tasks/layer-task/changes',{target:'#changes-content',swap:'innerHTML'});'ok'`)
		b.waitFor("saved action restored after refresh", `String(document.querySelector('[data-changes-split]')!==window.oldSplit&&document.querySelector('[data-changes-primary]').textContent==='Squash merge'&&!document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]'))`, "true")
		for _, selector := range []string{"[data-changes-primary]", "[data-changes-settings-toggle]"} {
			raw := b.evaluate(`(()=>{const r=document.querySelector('` + selector + `').getBoundingClientRect();return JSON.stringify({x:r.x+r.width/2,y:r.y+r.height/2});})()`)
			var point struct {
				X float64 `json:"x"`
				Y float64 `json:"y"`
			}
			if err := json.Unmarshal([]byte(raw), &point); err != nil {
				t.Fatal(err)
			}
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point.X, "y": point.Y}, nil)
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": point.X, "y": point.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
			b.waitFor("split hit area stays fixed", `(()=>{const root=document.querySelector('.ov-changes-split');return String(getComputedStyle(root).transform==='none'&&Array.from(root.querySelectorAll('.btn')).every(el=>getComputedStyle(el).transform==='none'));})()`, "true")
			// Release outside to avoid performing the action during this visual check.
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 1, "y": 1, "buttons": 1}, nil)
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": 1, "y": 1, "button": "left", "buttons": 0, "clickCount": 1}, nil)
		}
		b.waitFor("button typography matches view controls", `(()=>{const a=getComputedStyle(document.querySelector('[data-changes-primary]')),v=getComputedStyle(document.querySelector('#diff-btn-inline'));return String(a.fontFamily===v.fontFamily&&a.fontSize===v.fontSize&&a.fontWeight===v.fontWeight&&a.height===v.height);})()`, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionPartialDiscovery(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-partial-discovery", func(b *composerFocusCDP) {
		b.waitFor("initial settings", `String(document.querySelector('[data-changes-primary]')?.matches(':disabled,[aria-disabled="true"]')===false)`, "true")
		b.evaluate(`(()=>{const original=window.fetch;window.fetch=async function(url,options){const response=await original(url,options);if(new URL(url,location.href).pathname.endsWith('/action-settings')&&(!options?.method||options.method==='GET')){const data=await response.json();data.repositories=data.repositories.filter(r=>!r.upstream);data.github_error='Upstream repository is unavailable';return new Response(JSON.stringify(data),{status:200,headers:{'Content-Type':'application/json'}});}return response;};window.oldSplit=document.querySelector('[data-changes-split]');htmx.ajax('GET','/tasks/layer-task/changes',{target:'#changes-content',swap:'innerHTML'});return 'ok';})()`)
		b.waitFor("unavailable upstream retained", `String(document.querySelector('[data-changes-split]')!==window.oldSplit&&document.querySelector('[data-changes-primary]')?.matches(':disabled,[aria-disabled="true"]')&&document.querySelector('[data-changes-repo] option:checked')?.textContent.includes('Unavailable'))`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.evaluate(`(()=>{const repo=document.querySelector('[data-changes-repo]');repo.value='https://github.com/me/repo';repo.dispatchEvent(new Event('change',{bubbles:true}));return 'ok';})()`)
		b.waitFor("fork action enabled despite warning", `String(!document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]')&&document.querySelector('[data-changes-primary]').textContent==='Create PR'&&!document.querySelector('[data-changes-error]').hidden)`, "true")
		b.waitFor("PR destination retained in tooltip and accessible label", `(()=>{const el=document.querySelector('[data-changes-primary]');return String((el.title||el.dataset.ovTooltip)==='me/repo:main'&&el.getAttribute('aria-label')==='Create PR (me/repo:main)');})()`, "true")
		b.clickMenuBackdrop(`[data-changes-settings-toggle]`)
		b.evaluate(`document.addEventListener('htmx:afterRequest',()=>fetch('/fixture-state').then(r=>r.json()).then(s=>window.partialActions=s));'ok'`)
		b.click(`[data-changes-primary]`)
		b.waitFor("fork PR submitted", `String(window.partialActions?.actions.length===1&&window.partialActions.actions[0].target_repo==='https://github.com/me/repo')`, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionRebaseTarget(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-rebase-target", func(b *composerFocusCDP) {
		b.waitFor("settings loaded", `String(document.querySelector('[data-changes-primary]')?.matches(':disabled,[aria-disabled="true"]')===false)`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.click(`[data-changes-mode="local"]`)
		b.waitFor("main has no rebase", `String(document.querySelector('[data-changes-method] option[value="rebase"]')?.disabled===true)`, "true")
		b.evaluate(`(()=>{const el=document.querySelector('[data-changes-local-branch]');el.value='develop';el.dispatchEvent(new Event('change'));return 'ok';})()`)
		b.waitFor("develop allows rebase", `String(document.querySelector('[data-changes-method] option[value="rebase"]')?.disabled===false)`, "true")
		b.evaluate(`(()=>{const el=document.querySelector('[data-changes-method]');el.value='rebase';el.dispatchEvent(new Event('change'));return 'ok';})()`)
		b.waitFor("rebase enabled", `String(document.querySelector('[data-changes-primary]').textContent==='Rebase'&&!document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]'))`, "true")
		b.evaluate(`(()=>{const el=document.querySelector('[data-changes-local-branch]');el.value='main';el.dispatchEvent(new Event('change'));return 'ok';})()`)
		b.waitFor("main disables saved rebase", `String(document.querySelector('[data-changes-method] option[value="rebase"]').disabled&&document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]'))`, "true")
		b.evaluate(`(()=>{const el=document.querySelector('[data-changes-local-branch]');el.value='develop';el.dispatchEvent(new Event('change'));return 'ok';})()`)
		b.waitFor("rebase restored", `String(!document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]'))`, "true")
		b.evaluate(`(()=>{const original=window.fetch;window.fetch=async function(url,options){const response=await original(url,options);if((new URL(url,location.href).pathname.endsWith('/action-local')&&new URL(url,location.href).searchParams.get('target')==='main'))await new Promise(resolve=>window.releaseMainEligibility=resolve);return response;};const el=document.querySelector('[data-changes-local-branch]');el.value='main';el.dispatchEvent(new Event('change'));return 'ok';})()`)
		b.waitFor("old request held", `String(typeof window.releaseMainEligibility==='function')`, "true")
		b.evaluate(`(()=>{const el=document.querySelector('[data-changes-local-branch]');el.value='develop';el.dispatchEvent(new Event('change'));return 'ok';})()`)
		b.waitFor("new selection checked", `String(!document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]'))`, "true")
		b.evaluate(`window.releaseMainEligibility();'ok'`)
		b.evaluate(`document.addEventListener('htmx:afterRequest',()=>fetch('/fixture-state').then(r=>r.json()).then(s=>window.actionState=s));'ok'`)
		b.clickMenuBackdrop(`[data-changes-settings-toggle]`)
		b.click(`[data-changes-primary]`)
		b.waitFor("rebase submitted to develop", `String(window.actionState?.actions.some(a=>a.changes_target==='develop'&&a.merge_type==='rebase'))`, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionMissingTarget(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-missing-target", func(b *composerFocusCDP) {
		b.waitFor("settings ready", `String(document.querySelector('[data-changes-primary]')?.matches(':disabled,[aria-disabled="true"]')===false)`, "true")
		b.evaluate(`(()=>{const original=window.fetch;window.fetch=async function(url,options){const response=await original(url,options);if(new URL(url,location.href).pathname.endsWith('/action-settings')&&(!options?.method||options.method==='GET')){const data=await response.json();data.preferences.mode='local';data.preferences.local_branch='deleted';return new Response(JSON.stringify(data),{status:200});}if((new URL(url,location.href).pathname.endsWith('/action-local')&&new URL(url,location.href).searchParams.get('target')==='deleted'))return new Response(JSON.stringify({message:'local target branch no longer exists'}),{status:400});return response;};window.oldSplit=document.querySelector('[data-changes-split]');htmx.ajax('GET','/tasks/layer-task/changes',{target:'#changes-content',swap:'innerHTML'});return 'ok';})()`)
		b.waitFor("missing target disabled action", `String(document.querySelector('[data-changes-split]')!==window.oldSplit&&document.querySelector('[data-changes-primary]').textContent==='Merge'&&document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]'))`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.waitFor("local controls accessible", `String(!document.querySelector('[data-changes-mode="local"]').disabled&&!document.querySelector('[data-changes-local-fields]').hidden)`, "true")
		b.evaluate(`(()=>{const el=document.querySelector('[data-changes-local-branch]');el.value='main';el.dispatchEvent(new Event('change'));return 'ok';})()`)
		b.waitFor("replacement eligible", `String(document.querySelector('[data-changes-primary]').textContent==='Merge'&&!document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]'))`, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionKeepsColorWhileSaving(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-stable-color", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(document.querySelector('[data-changes-primary]')?.getAttribute('aria-disabled')==='false')`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.waitFor("initial color settled", `String(document.querySelector('[data-changes-primary]').getAnimations().length===0)`, "true")
		b.evaluate(`(()=>{window.primaryColor=getComputedStyle(document.querySelector('[data-changes-primary]')).backgroundColor;window.heldRequests=[];const original=window.fetch;window.fetch=async function(url,options){const response=await original(url,options);if(String(url).includes('/action-local?')||(new URL(url,location.href).pathname.endsWith('/action-settings')&&options?.method==='POST'))await new Promise(resolve=>window.heldRequests.push(resolve));return response;};return 'ok';})()`)
		b.click(`[data-changes-mode="local"]`)
		b.waitFor("save and check held", `String(window.heldRequests.length===2)`, "true")
		b.waitFor("color stable while blocked", `(()=>{const el=document.querySelector('[data-changes-primary]');return !el.disabled&&el.getAttribute('aria-disabled')==='true'&&el.getAttribute('aria-busy')==='true'&&getComputedStyle(el).backgroundColor===window.primaryColor ? 'true' : JSON.stringify({disabled:el.disabled,aria:el.getAttribute('aria-disabled'),busy:el.getAttribute('aria-busy'),color:getComputedStyle(el).backgroundColor,before:window.primaryColor});})()`, "true")
		b.evaluate(`document.querySelector('[data-changes-primary]').click();fetch('/fixture-state').then(r=>r.json()).then(s=>window.blockedActionCount=s.actions.length);'ok'`)
		b.waitFor("pending action blocked", `String(window.blockedActionCount===0)`, "true")
		b.evaluate(`window.heldRequests.splice(0).forEach(resolve=>resolve());'ok'`)
		b.waitFor("local ready", `String(document.querySelector('[data-changes-primary]').getAttribute('aria-disabled')==='false')`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.click(`[data-changes-mode="pr"]`)
		b.waitFor("PR save held", `String(window.heldRequests.length===1)`, "true")
		b.waitFor("PR color stable", `(()=>{const el=document.querySelector('[data-changes-primary]');return String(!el.disabled&&el.getAttribute('aria-disabled')==='true'&&getComputedStyle(el).backgroundColor===window.primaryColor);})()`, "true")
		b.evaluate(`window.heldRequests.splice(0).forEach(resolve=>resolve());'ok'`)
		b.waitFor("PR ready", `String(document.querySelector('[data-changes-primary]').getAttribute('aria-disabled')==='false')`, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionBranchDropdown(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-branch-dropdown", func(b *composerFocusCDP) {
		b.waitFor("branches loaded", `(()=>{const el=document.querySelector('[data-changes-branch]');return String(el?.tagName==='SELECT'&&el.value==='main'&&Array.from(el.options).map(o=>o.value).join(',')==='main,develop');})()`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.evaluate(`(()=>{const el=document.querySelector('[data-changes-branch]');el.value='develop';el.dispatchEvent(new Event('change',{bubbles:true}));return 'ok';})()`)
		b.waitFor("selection saved", `String(document.querySelector('[data-changes-primary]').getAttribute('aria-disabled')==='false'&&document.querySelector('[data-changes-branch]').value==='develop')`, "true")
		b.evaluate(`window.oldSplit=document.querySelector('[data-changes-split]');htmx.ajax('GET','/tasks/layer-task/changes',{target:'#changes-content',swap:'innerHTML'});'ok'`)
		b.waitFor("saved selection and full list restored", `(()=>{const el=document.querySelector('[data-changes-branch]');return String(document.querySelector('[data-changes-split]')!==window.oldSplit&&el?.value==='develop'&&el.options.length===2&&Array.from(el.options).some(o=>o.value==='main'));})()`, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionRunningSettings(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, surface := range []string{"toolbar", "composer"} {
		t.Run(surface, func(t *testing.T) {
			server := worktreeActionsFixture(t, "", nil, models.StatusRunning)
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/", "changes-running-"+surface, func(b *composerFocusCDP) {
				if surface == "composer" {
					b.waitFor("workspace ready", `String(!!window.htmx&&!!document.querySelector('[data-changes-split]'))`, "true")
					b.evaluate(`htmx.ajax('GET','/tasks/layer-task/changes?composer_action=1',{target:'#changes-content',swap:'innerHTML'});'ok'`)
					b.waitFor("composer control loaded", `String(!!document.querySelector('[data-composer-action="true"]'))`, "true")
				}
				b.waitFor("settings enabled while action blocked", `String(document.querySelector('[data-changes-repo]')?.options.length>0&&!document.querySelector('[data-changes-settings-toggle]').disabled&&document.querySelector('[data-changes-primary]').disabled)`, "true")
				b.click(`[data-changes-settings-toggle]`)
				b.waitFor("settings open", `String(document.querySelector('[data-changes-settings-toggle]').getAttribute('aria-expanded')==='true')`, "true")
				b.click(`[data-changes-mode="local"]`)
				b.waitFor("local preferences saved during execution", `String(document.querySelector('[data-changes-primary]').textContent==='Merge'&&document.querySelector('[data-changes-save-state]').textContent==='Choices are remembered for this project.'&&document.querySelector('[data-changes-primary]').disabled&&!document.querySelector('[data-changes-settings-toggle]').disabled)`, "true")
				b.waitFor("disabled action explains why", `(()=>{const el=document.querySelector('[data-changes-primary]');return String((el.title||el.dataset.ovTooltip||'').includes('Wait for the task to finish'));})()`, "true")
				b.evaluate(`document.querySelector('[data-changes-primary]').click();fetch('/fixture-state').then(r=>r.json()).then(s=>window.runningActions=s.actions.length);'ok'`)
				b.waitFor("no mutations", `String(window.runningActions===0)`, "true")
			})
		})
	}
}

func TestBrowserFunctional_ChangesSplitActionWithoutNativePopover(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-legacy-popover", func(b *composerFocusCDP) {
		// Finish the initial navigation before installing the legacy-engine shim
		// and reloading; otherwise evaluation can race a replaced document.
		b.waitFor("initial fixture loaded", `String(document.readyState==='complete'&&!!document.querySelector('[data-changes-primary]'))`, "true")
		b.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `
			window.legacyErrors=[];
			window.addEventListener('error',event=>legacyErrors.push(event.error?.stack||event.message));
			window.addEventListener('unhandledrejection',event=>legacyErrors.push(String(event.reason)));
			HTMLElement.prototype.showPopover=undefined;
			HTMLElement.prototype.hidePopover=undefined;
			const matches=Element.prototype.matches;
			Element.prototype.matches=function(selector){
				if(selector.includes(':popover-open'))throw new SyntaxError('Unsupported popover selector');
				return matches.call(this,selector);
			};
			// Simulate an engine that has no UA rule hiding popover elements.
			document.addEventListener('DOMContentLoaded',()=>{
				const style=document.createElement('style');style.textContent='[popover]{display:block}';document.head.append(style);
			});
		`}, nil)
		b.reload()
		b.waitFor("legacy settings ready", `String(window.legacyErrors&&document.querySelector('[data-changes-primary]')?.getAttribute('aria-disabled')==='false')`, "true")
		b.waitFor("menu initially hidden", `String(document.querySelector('#changes-split-settings').hidden&&document.querySelector('#changes-split-settings').getClientRects().length===0)`, "true")
		b.waitFor("rail popovers initially hidden", `String(['rail-account-popup','rail-overflow'].every(id=>document.getElementById(id).getClientRects().length===0))`, "true")
		b.click(`#rail-more`)
		b.waitFor("rail fallback opens", `String(!document.getElementById('rail-overflow').hidden&&document.getElementById('rail-overflow').getClientRects().length>0&&document.getElementById('rail-more').getAttribute('aria-expanded')==='true')`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		b.waitFor("rail fallback closes and restores focus", `String(document.getElementById('rail-overflow').hidden&&document.activeElement===document.getElementById('rail-more'))`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.waitFor("fallback menu open", `String(!document.querySelector('#changes-split-settings').hidden&&document.querySelector('[data-changes-settings-toggle]').getAttribute('aria-expanded')==='true')`, "true")
		b.evaluate(`window.toggleChangesShortcut=()=>{const apple=/Mac|iPhone|iPad/.test(navigator.platform);document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{key:'D',code:'KeyD',shiftKey:true,metaKey:apple,ctrlKey:!apple,bubbles:true,cancelable:true}));};window.toggleChangesShortcut();'ok'`)
		b.waitFor("open fallback blocks workspace shortcut", `String(!document.querySelector('#tab-changes').classList.contains('hidden')&&!document.querySelector('#changes-split-settings').hidden)`, "true")
		b.click(`[data-changes-mode="local"]`)
		b.waitFor("fallback controls usable", `String(document.querySelector('[data-changes-primary]').textContent==='Merge'&&document.querySelector('[data-changes-primary]').getAttribute('aria-disabled')==='false')`, "true")
		b.clickMenuBackdrop(`[data-changes-settings-toggle]`)
		b.waitFor("outside click closes fallback", `String(document.querySelector('#changes-split-settings').hidden&&!document.querySelector('#changes-split-settings').hasAttribute('data-menu-open'))`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		b.waitFor("escape closes and restores focus", `String(document.querySelector('#changes-split-settings').hidden&&document.activeElement===document.querySelector('[data-changes-settings-toggle]'))`, "true")
		b.evaluate(`window.toggleChangesShortcut();'ok'`)
		b.waitFor("closed fallback releases workspace shortcut", `String(document.querySelector('#tab-changes').classList.contains('hidden'))`, "true")
		b.evaluate(`window.toggleChangesShortcut();'ok'`)
		b.waitFor("workspace shortcut returns to changes", `String(!document.querySelector('#tab-changes').classList.contains('hidden'))`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.evaluate(`window.oldSplit=document.querySelector('[data-changes-split]');htmx.ajax('GET','/tasks/layer-task/changes',{target:'#changes-content',swap:'innerHTML'});'ok'`)
		b.waitFor("swap closes menu and restores settings", `String(document.querySelector('[data-changes-split]')!==window.oldSplit&&document.querySelector('#changes-split-settings').hidden&&document.querySelector('[data-changes-primary]').getAttribute('aria-disabled')==='false')`, "true")
		b.waitFor("backdrop released", `String(!document.querySelector('#ov-menu-backdrop')||getComputedStyle(document.querySelector('#ov-menu-backdrop')).display==='none')`, "true")
		b.click(`#diff-btn-split`)
		b.waitFor("page still responds", `String(!document.querySelector('#diff-content-split').classList.contains('hidden'))`, "true")
		if got := b.evaluate(`JSON.stringify(window.legacyErrors)`); got != "[]" {
			t.Fatalf("legacy browser errors: %s", got)
		}
	})
}

func TestBrowserFunctional_ChangesSplitActionInitialLoadingDisabled(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-initial-loading", func(b *composerFocusCDP) {
		b.waitFor("initial ready", `String(document.querySelector('[data-changes-primary]')?.getAttribute('aria-disabled')==='false')`, "true")
		b.evaluate(`(()=>{const original=window.fetch;window.fetch=async function(url,options){const response=await original(url,options);if(new URL(url,location.href).pathname.endsWith('/action-settings')&&!options?.method)await new Promise(resolve=>window.releaseSettings=resolve);return response;};window.oldSplit=document.querySelector('[data-changes-split]');htmx.ajax('GET','/tasks/layer-task/changes',{target:'#changes-content',swap:'innerHTML'});return 'ok';})()`)
		b.waitFor("both halves disabled during loading", `(()=>{const el=document.querySelector('[data-changes-primary]');return String(document.querySelector('[data-changes-split]')!==window.oldSplit&&typeof window.releaseSettings==='function'&&el.textContent==='Loading…'&&el.disabled&&document.querySelector('[data-changes-settings-toggle]').disabled&&el.getAttribute('aria-disabled')==='true'&&el.getAttribute('aria-busy')==='true'&&getComputedStyle(el).backgroundColor===getComputedStyle(document.querySelector('[data-changes-settings-toggle]')).backgroundColor);})()`, "true")
		b.evaluate(`document.querySelector('[data-changes-primary]').click();fetch('/fixture-state').then(r=>r.json()).then(s=>window.initialActions=s.actions.length);'ok'`)
		b.waitFor("loading click blocked", `String(window.initialActions===0)`, "true")
		b.evaluate(`window.releaseSettings();'ok'`)
		b.waitFor("action ready", `String(!document.querySelector('[data-changes-settings-toggle]').disabled&&document.querySelector('[data-changes-primary]').getAttribute('aria-disabled')==='false'&&document.querySelector('[data-changes-primary]').getAttribute('aria-busy')==='false')`, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionLongTargetLabel(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-long-target", func(b *composerFocusCDP) {
		b.waitFor("settings ready", `String(document.querySelector('[data-changes-primary]')?.getAttribute('aria-disabled')==='false')`, "true")
		b.evaluate(`(()=>{window.longTarget='recovery/task-04114335-pre-goal-verification-20260730193258';const original=window.fetch;window.fetch=async function(url,options){const response=await original(url,options);if(new URL(url,location.href).pathname.endsWith('/action-settings')&&(!options?.method||options.method==='GET')){const data=await response.json();data.local_branches.push(window.longTarget);data.preferences={...data.preferences,mode:'local',method:'ff',local_branch:window.longTarget};return new Response(JSON.stringify(data),{status:200});}return response;};window.oldSplit=document.querySelector('[data-changes-split]');htmx.ajax('GET','/tasks/layer-task/changes',{target:'#changes-content',swap:'innerHTML'});return 'ok';})()`)
		b.waitFor("compact label with full destination", `(()=>{const el=document.querySelector('[data-changes-primary]');return String(document.querySelector('[data-changes-split]')!==window.oldSplit&&el?.textContent==='Fast-forward'&&(el.title||el.dataset.ovTooltip)==='Fast-forward '+window.longTarget&&el.getAttribute('aria-label')==='Fast-forward '+window.longTarget&&el.getAttribute('aria-disabled')==='false')==='true'?'true':JSON.stringify({html:el?.outerHTML,target:window.longTarget});})()`, "true")
		b.waitFor("translucent split button divider", `(()=>{const toggle=document.querySelector('[data-changes-settings-toggle]');const divider=getComputedStyle(toggle,'::before');return String(getComputedStyle(toggle).borderLeftWidth==='0px'&&divider.width==='1px'&&divider.backgroundColor==='rgba(17, 20, 24, 0.24)');})()`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.waitFor("full branch remains selectable", `String(document.querySelector('[data-changes-local-branch]').selectedOptions[0].textContent===window.longTarget)`, "true")
		b.clickMenuBackdrop(`[data-changes-settings-toggle]`)
		b.evaluate(`document.addEventListener('htmx:afterRequest',()=>fetch('/fixture-state').then(r=>r.json()).then(s=>window.longTargetActions=s.actions));'ok'`)
		b.click(`[data-changes-primary]`)
		b.waitFor("full target dispatched", `String(window.longTargetActions?.length===1&&window.longTargetActions[0].changes_target===window.longTarget&&window.longTargetActions[0].merge_type==='ff')`, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionRightEdge(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-right-edge", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(document.querySelector('[data-changes-primary]')?.getAttribute('aria-disabled')==='false')`, "true")
		raw := b.evaluate(`(()=>{const el=document.querySelector('[data-changes-settings-toggle]');el.scrollIntoView({block:'center'});const r=el.getBoundingClientRect();return JSON.stringify({x:r.right-1,y:r.top+r.height/2});})()`)
		var point struct {
			X float64 `json:"x"`
			Y float64 `json:"y"`
		}
		if err := json.Unmarshal([]byte(raw), &point); err != nil {
			t.Fatal(err)
		}
		for _, event := range []map[string]any{
			{"type": "mouseMoved", "x": point.X, "y": point.Y},
			{"type": "mousePressed", "x": point.X, "y": point.Y, "button": "left", "buttons": 1, "clickCount": 1},
			{"type": "mouseReleased", "x": point.X, "y": point.Y, "button": "left", "buttons": 0, "clickCount": 1},
		} {
			b.call("Input.dispatchMouseEvent", event, nil)
		}
		b.waitFor("right edge opens menu", `String(document.querySelector('#changes-split-settings').matches(':popover-open'))`, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionMergedLocalSettings(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixtureForTask(t, "", nil, &models.Task{ID: "layer-task", WorktreeBranch: "task/layer", MergeStatus: models.MergeStatusMerged})
	defer server.Close()
	for _, mode := range []string{"local", "pr"} {
		t.Run(mode, func(t *testing.T) {
			response, err := http.Post(server.URL+"/tasks/layer-task/worktree/action-settings", "application/json", strings.NewReader(`{"mode":"`+mode+`","repository":"https://github.com/upstream/repo","branch":"main","local_branch":"main","method":"ff"}`))
			if err != nil {
				t.Fatal(err)
			}
			response.Body.Close()
			if response.StatusCode != http.StatusNoContent {
				t.Fatalf("save preferences: %s", response.Status)
			}
			runComposerFocusCDP(t, chrome, server.URL+"/", "changes-merged-"+mode, func(b *composerFocusCDP) {
				b.waitFor("settings loaded", `String(document.querySelector('[data-changes-repo]')?.options.length===2)`, "true")
				if mode == "local" {
					b.waitFor("completed merge disables both halves", `String(document.querySelector('[data-changes-primary]').textContent==='Fast-forward'&&document.querySelector('[data-changes-primary]').disabled&&document.querySelector('[data-changes-settings-toggle]').disabled)`, "true")
					b.evaluate(`document.querySelector('[data-changes-settings-toggle]').click();document.querySelector('[data-changes-primary]').click();fetch('/fixture-state').then(r=>r.json()).then(s=>window.mergedActions=s.actions.length);'ok'`)
					b.waitFor("menu stays closed", `String(document.querySelector('[data-changes-settings-toggle]').getAttribute('aria-expanded')==='false')`, "true")
					b.waitFor("no repeated merge", `String(window.mergedActions===0)`, "true")
				} else {
					b.waitFor("PR actions remain available", `String(!document.querySelector('[data-changes-primary]').disabled&&!document.querySelector('[data-changes-settings-toggle]').disabled)`, "true")
					b.click(`[data-changes-settings-toggle]`)
					b.waitFor("PR settings open", `String(document.querySelector('[data-changes-settings-toggle]').getAttribute('aria-expanded')==='true')`, "true")
				}
			})
		})
	}
}

func TestBrowserFunctional_ChangesSplitActionComposer(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var activity bytes.Buffer
	if err := components.TaskChangeActivity("layer-task").Render(context.Background(), &activity); err != nil {
		t.Fatal(err)
	}
	server := worktreeActionsFixture(t, `<form hx-target="#composer-thread-sentinel" style="position:fixed;bottom:20px;left:20px;width:650px;z-index:90;background:#22272e;padding:16px"><div id="composer-thread-sentinel">Thread retained</div>`+activity.String()+`</form>`, nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-composer", func(b *composerFocusCDP) {
		b.waitFor("composer summary mounted", `String(!!document.querySelector('#task-change-activity'))`, "true")
		b.evaluate(`document.querySelector('#task-change-activity').hidden=false;'ok'`)
		b.waitFor("composer action ready", `String(document.querySelector('#composer-changes-action [data-changes-primary]')?.textContent==='Create PR')`, "true")
		b.waitFor("thread untouched by action fragment load", `document.querySelector("#composer-thread-sentinel").textContent`, "Thread retained")
		b.waitFor("unique menu IDs", `String(document.querySelectorAll('#changes-split-settings').length===1&&document.querySelectorAll('#composer-changes-split-settings').length===1)`, "true")
		b.waitFor("ghost appearance", `(()=>{const b=document.querySelector('#composer-changes-action [data-changes-primary]'),t=document.querySelector('#composer-changes-action [data-changes-settings-toggle]');return String(b.classList.contains('btn-ghost')&&getComputedStyle(b).fontSize==='12px'&&getComputedStyle(b).opacity==='0.5'&&getComputedStyle(t,'::before').display==='none'&&t.querySelector('polyline')!==null)})()`, "true")
		b.waitFor("model-selector spacing and split boundary", `(()=>{const a=document.querySelector('#composer-changes-action [data-changes-primary]'),t=document.querySelector('#composer-changes-action [data-changes-settings-toggle]'),r=document.createRange();r.selectNodeContents(a);const text=r.getBoundingClientRect(),arrow=t.querySelector('svg').getBoundingClientRect(),boundary=t.getBoundingClientRect();return String(Math.abs(arrow.left-text.right-10)<.1&&Math.abs(boundary.left-text.right-6)<.1&&Math.abs((arrow.left+arrow.right-boundary.left-boundary.right)/2)<.1)})()`, "true")
		b.evaluate(`window.taskWorkspace.openThread();'ok'`)
		b.click(`#composer-changes-action [data-changes-settings-toggle]`)
		b.waitFor("composer popup above trigger", `(()=>{const p=document.querySelector('#composer-changes-split-settings'),b=document.querySelector('#composer-changes-action [data-changes-settings-toggle]');return String(p.matches(':popover-open')&&p.getBoundingClientRect().bottom<=b.getBoundingClientRect().top)})()`, "true")
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 5, "y": 5}, nil)
		b.waitFor("open highlight persists", `(()=>{const a=document.querySelector('#composer-changes-action [data-changes-primary]'),b=document.querySelector('#composer-changes-action [data-changes-settings-toggle]');return String(!a.matches(':hover')&&!b.matches(':hover')&&b.getAttribute('aria-expanded')==='true'&&getComputedStyle(b).opacity==='1'&&getComputedStyle(a).backgroundColor!=='rgba(0, 0, 0, 0)'&&getComputedStyle(b).backgroundColor!==getComputedStyle(a).backgroundColor)})()`, "true")
		b.click(`#composer-changes-action [data-changes-mode="local"]`)
		b.waitFor("local action enabled", `String(document.querySelector('#composer-changes-action [data-changes-primary]').textContent==='Merge'&&!document.querySelector('#composer-changes-action [data-changes-primary]').disabled&&document.querySelector('#composer-changes-action [data-changes-primary]').getAttribute('aria-busy')==='false')`, "true")
		b.waitFor("preference save completed", `String(document.querySelector('#composer-changes-action [data-changes-save-state]').textContent==='Choices are remembered for this project.')`, "true")
		b.waitFor("hidden toolbar is not synchronized", `String(document.querySelector('[data-composer-action="false"] [data-changes-primary]').textContent==='Create PR')`, "true")
		b.evaluate(`window.taskWorkspace.openChanges();'ok'`)
		b.waitFor("Changes toolbar fetches preferences on visit", `String(document.querySelector('[data-composer-action="false"] [data-changes-primary]').textContent==='Merge')`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		// A native click only starts the request. Sample the fixture after the
		// merge response so a slow action cannot leave us checking a stale snapshot.
		b.evaluate(`document.addEventListener('htmx:afterRequest',event=>{if(event.detail.requestConfig?.path.split('?')[0].endsWith('/worktree/merge'))window.composerMergeCompleted=event.detail.successful;});'ok'`)
		b.click(`#composer-changes-action [data-changes-primary]`)
		b.waitFor("composer merge completed", `String(window.composerMergeCompleted===true)`, "true")
		b.evaluate(`fetch('/fixture-state').then(r=>r.json()).then(s=>window.composerActions=s.actions);'ok'`)
		b.waitFor("composer dispatches selected merge once", `String(window.composerActions?.length===1&&window.composerActions[0].merge_type==='merge'&&window.composerActions[0].changes_target==='main')`, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionLinkedPRPrecedence(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-linked-pr", func(b *composerFocusCDP) {
		b.waitFor("initial action ready", `String(document.querySelector('[data-changes-primary]')?.getAttribute('aria-disabled')==='false')`, "true")
		b.evaluate(`fetch('/tasks/layer-task/worktree/action-settings',{method:'POST',body:JSON.stringify({mode:'local',method:'ff',local_branch:'main'})}).then(r=>window.saved=r.ok);'ok'`)
		b.waitFor("project prefers fast-forward", `String(window.saved)`, "true")
		load := func(query string) {
			t.Helper()
			b.evaluate(`window.oldSplit=document.querySelector('[data-changes-split]');htmx.ajax('GET','/tasks/layer-task/changes?` + query + `',{target:'#changes-content',swap:'innerHTML'});'ok'`)
			b.waitFor("new settings loaded", `String(document.querySelector('[data-changes-split]')!==window.oldSplit && document.querySelector('[data-changes-settings-toggle]')?.disabled===false)`, "true")
		}
		const viewPR = `String(document.querySelector('[data-linked-pr-action]:not([hidden])[aria-disabled="false"]')?.textContent==='View PR #42' && document.querySelector('[data-changes-primary]').hidden && document.querySelector('[data-changes-mode="pr"]').getAttribute('aria-pressed')==='true')`
		const fastForward = `String(document.querySelector('[data-changes-primary]:not([hidden])[aria-disabled="false"]')?.textContent==='Fast-forward')`
		for _, surface := range []string{"composer_action=1", "composer_action=0"} {
			for _, state := range []string{"open", "closed", "merged"} {
				load(surface + "&pr_state=" + state)
				b.waitFor(state+" linked PR takes precedence", viewPR, "true")
			}
			load(surface)
			b.waitFor("viewing PR preserved project preference", fastForward, "true")
			load(surface + "&pr_state=open")
			b.evaluate(`document.querySelector('[data-changes-mode="local"]').click();'ok'`)
			b.waitFor("manual local action available", fastForward, "true")
			load(surface + "&pr_state=open")
			b.waitFor("revisiting restores PR", viewPR, "true")
		}
	})
}

func TestBrowserFunctional_ChangesSplitActionLinkedPRNavigation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	task := &models.Task{ID: "layer-task", Status: models.StatusCompleted, WorktreeBranch: "task/layer", MergeStatus: models.MergeStatusPending}
	pr := &models.TaskPullRequest{PRNumber: 42, PRURL: "https://github.com/upstream/repo/pull/42"}
	prefs := json.RawMessage(`{"mode":"local","method":"ff","local_branch":"main"}`)
	server := worktreeActionsFixtureWithPR(t, "", nil, task, pr, prefs)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "linked-pr-navigation", func(b *composerFocusCDP) {
		b.waitFor("linked composer ready", `String(document.querySelector('#composer-changes-action [data-linked-pr-action][aria-disabled="false"]')?.checkVisibility())`, "true")
		// Hold each settings response across multiple paints while the project prefers fast-forward.
		b.evaluate(`(()=>{
			const original=window.fetch;
			window.fetch=async (url,options)=>{
				const response=await original(url,options);
				if(!new URL(url,location.href).pathname.endsWith('/action-settings'))return response;
				await new Promise(resolve=>window.releaseSettings=resolve);
				return response;
			};
			window.badFrames=[];
			window.heldFrames=0;
			function sample(){
				const chat=!document.querySelector('#tab-chat').classList.contains('hidden');
				const host=document.querySelector(chat?'#composer-changes-action':'#changes-content');
				// The Changes toolbar is lazy-loaded on its first visit.
				if(chat || host.querySelector('[data-changes-split]')){
					const labels=Array.from(host.querySelectorAll('[data-linked-pr-action],[data-changes-primary]')).filter(el=>el.checkVisibility()).map(el=>el.textContent);
					if(labels.join()!=='View PR #42')badFrames.push([host.id,labels]);
					if(window.releaseSettings)heldFrames++;
				}
				window.labelFrame=requestAnimationFrame(sample);
			}
			sample();return 'ok';
		})()`)
		for _, step := range []struct{ button, host string }{{"[data-review-changes]", "#changes-content"}, {"#task-workspace-back", "#composer-changes-action"}} {
			b.click(step.button)
			b.waitFor("settings pending in "+step.host, `String(heldFrames>=3 && document.querySelector('`+step.host+` [data-linked-pr-action][aria-disabled="true"]')?.checkVisibility())`, "true")
			b.evaluate(`releaseSettings();window.releaseSettings=null;heldFrames=0;'ok'`)
			b.waitFor("settings applied in "+step.host, `String(document.querySelector('`+step.host+` [data-linked-pr-action][aria-disabled="false"]')?.checkVisibility())`, "true")
		}
		if got := b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>{cancelAnimationFrame(labelFrame);resolve(JSON.stringify(badFrames))}))`); got != "[]" {
			t.Fatalf("linked PR label changed during navigation: %s", got)
		}
	})
}

func TestBrowserFunctional_ChangesSplitActionManualUpdate(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-manual-update", func(b *composerFocusCDP) {
		b.waitFor("settings loaded", `String(document.querySelector('[data-changes-settings-toggle]')?.disabled===false)`, "true")
		b.evaluate(`window.pendingUpdate=true;window.savedModes=[];
			const originalFetch=window.fetch;
			window.fetch=async (url,opts)=>{
				if(!String(url).includes('/action-settings'))return originalFetch(url,opts);
				if(opts?.method==='POST'){
					const prefs=JSON.parse(opts.body);
					savedModes.push(prefs.mode);
					if(prefs.mode==='pr')return Response.json({message:'Deleted default branch'},{status:400});
					return originalFetch(url,opts);
				}
				const data=await (await originalFetch(url,opts)).json();
				data.preferences.branch='deleted';
				data.linked_pr={repository:'https://github.com/upstream/repo',branch:'main'};
				return Response.json(window.pendingUpdate?{...data,update_pr:42,update_head:'abc'}:data);
			};
			document.addEventListener('htmx:afterRequest',e=>{if(e.detail.requestConfig.path.includes('/pull-request'))window.sent=e.detail.requestConfig.parameters});
			htmx.ajax('GET','/tasks/layer-task/changes?pr_state=open',{target:'#changes-content',swap:'innerHTML'});'ok'`)
		b.waitFor("update offered", `String(document.querySelector('[data-changes-primary]:not([hidden]):enabled')?.textContent==='Update PR'&&document.querySelector('[data-linked-pr-action]').hidden)`, "true")
		// Wait past the PR control debounce and count requests, not just label changes.
		if got := b.evaluateAwait(`(async()=>{
			const previous=window.fetch;
			let reads=0;
			window.fetch=(url,opts)=>{
				if(String(url).includes('/action-settings')&&!opts?.method)reads++;
				return previous(url,opts);
			};
			window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_board_updated',task_id:'layer-task',task_name:'Renamed'}}));
			await new Promise(resolve=>setTimeout(resolve,600));
			window.fetch=previous;
			return String(reads);
		})()`); got != "0" {
			t.Fatalf("rename triggered %s PR settings requests", got)
		}
		b.click(`[data-changes-settings-toggle]`)
		b.waitFor("view still available", `String(document.querySelector('[data-update-view]').checkVisibility())`, "true")
		b.click(`[data-changes-mode="local"]`)
		b.waitFor("local choice saved", `String(savedModes.join()==='local' && document.querySelector('[data-changes-save-state]').textContent==='Choices are remembered for this project.')`, "true")
		b.click(`[data-changes-mode="pr"]`)
		b.waitFor("linked PR keeps its own destination", `String(document.querySelector('[data-changes-branch]').value==='main' && document.querySelector('[data-changes-primary][aria-disabled="false"]')?.textContent==='Update PR')`, "true")
		b.clickMenuBackdrop(`[data-changes-settings-toggle]`)
		b.click(`[data-changes-primary]`)
		b.waitFor("linked PR and local commit submitted", `String(window.sent?.update_pr==='42'&&window.sent?.update_head==='abc')`, "true")
		if got := b.evaluate(`savedModes.join()`); got != "local" {
			t.Fatalf("unexpected preference saves: %s", got)
		}
		b.evaluate(`window.pendingUpdate=false;window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_board_updated',task_id:'layer-task',pull_request_changed:true}}));'ok'`)
		b.waitFor("view restored", `String(document.querySelector('[data-linked-pr-action]:not([hidden])')?.textContent==='View PR #42'&&document.querySelector('[data-changes-primary]').hidden)`, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionLinkedPRLiveComposer(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	task := &models.Task{ID: "layer-task", Status: models.StatusCompleted, WorktreeBranch: "task/layer", MergeStatus: models.MergeStatusPending}
	pr := &models.TaskPullRequest{PRNumber: 42, PRURL: "https://github.com/upstream/repo/pull/42", PRState: "open"}
	server := worktreeActionsFixtureWithPR(t, "", nil, task, pr, json.RawMessage(`{"mode":"pr","local_branch":"main"}`))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "linked-pr-live", func(b *composerFocusCDP) {
		const view = `String(document.querySelector('#composer-changes-action [data-linked-pr-action][aria-disabled="false"]')?.checkVisibility())`
		b.waitFor("linked composer ready", view, "true")
		b.evaluate(`window.pendingUpdate=true;const originalFetch=window.fetch;window.fetch=async (url,opts)=>{
			const r=await originalFetch(url,opts);
			if(window.pendingUpdate && String(url).includes('/action-settings') && !opts?.method)return Response.json({...await r.json(),update_pr:42,update_head:'abc'});
			return r;
		};window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
		b.waitFor("missed update recovered on reconnect", `String(document.querySelector('#composer-changes-action [data-changes-primary]:not([hidden]):enabled')?.textContent==='Update PR')`, "true")
		b.evaluate(`window.pendingUpdate=false;window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_board_updated',task_id:'layer-task',pull_request_changed:true}}));'ok'`)
		b.waitFor("composer sees publication from another tab", view, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionLiveCreation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-live-create", func(b *composerFocusCDP) {
		b.waitFor("create ready", `String(document.querySelector('[data-changes-primary]:enabled')?.textContent==='Create PR')`, "true")
		b.evaluate(`const originalFetch=window.fetch;
			window.fetch=async (url,opts)=>{
				const target=new URL(url,location.href);
				if(target.searchParams.has('linked_action'))target.searchParams.set('pr_state','open');
				const response=await originalFetch(target,opts);
				if(window.replacement && target.pathname.endsWith('/action-settings') && !opts?.method){
					const data=await response.json();
					data.linked_pr={number:43,url:'https://github.com/upstream/repo/pull/43',repository:'https://github.com/upstream/repo',branch:'release'};
					if(window.unpublished)Object.assign(data,{update_pr:43,update_head:'def'});
					return Response.json(data);
				}
				return response;
			};
			document.addEventListener('htmx:afterRequest',e=>{if(e.detail.requestConfig.path.includes('/pull-request'))window.sent=e.detail.requestConfig.parameters});
			window.viewer=document.querySelector('#diff-viewer');
			window.notifyCreation=()=>window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_board_updated',task_id:'layer-task',pull_request_changed:true}}));
			notifyCreation();'ok'`)
		b.waitFor("linked toolbar without diff replacement", `String(viewer && viewer.isConnected && document.querySelector('[data-composer-action="false"] [data-linked-pr-action][aria-disabled="false"]')?.textContent==='View PR #42' && !document.querySelector('[data-changes-pr-transport]'))`, "true")
		checkReplacement := func() {
			t.Helper()
			b.evaluate(`window.replacement=true;notifyCreation();'ok'`)
			b.waitFor("replacement number, URL and destination", `String(Array.from(document.querySelectorAll('[data-linked-pr-action],[data-update-view]')).filter(a=>a.textContent==='View PR #43'&&a.href==='https://github.com/upstream/repo/pull/43').length===2 && document.querySelector('[data-changes-branch]').value==='release' && document.querySelector('[data-update-pr-transport]').dataset.updatePrTransport==='43')`, "true")
			b.evaluate(`window.unpublished=true;notifyCreation();'ok'`)
			b.waitFor("update offered for replacement", `String(document.querySelector('[data-changes-primary]:enabled')?.getAttribute('aria-label')==='Update PR (Publish changes to PR #43)')`, "true")
			b.evaluate(`window.sent=null;document.querySelector('[data-changes-primary]').click();'ok'`)
			b.waitFor("update submitted for replacement", `String(window.sent?.update_pr==='43'&&window.sent?.update_head==='def')`, "true")
			b.evaluate(`window.replacement=false;window.unpublished=false;'ok'`)
		}
		checkReplacement()
		b.evaluate(`htmx.ajax('GET','/tasks/layer-task/changes?composer_action=1',{target:'#changes-content',swap:'innerHTML'});'ok'`)
		b.waitFor("composer create ready", `String(document.querySelector('[data-composer-action="true"] [data-changes-primary]:enabled')?.textContent==='Create PR')`, "true")
		b.evaluate(`notifyCreation();'ok'`)
		b.waitFor("composer sees new PR", `String(document.querySelector('[data-composer-action="true"] [data-linked-pr-action][aria-disabled="false"]')?.textContent==='View PR #42' && !document.querySelector('[data-changes-pr-transport]'))`, "true")
		checkReplacement()
	})
}
