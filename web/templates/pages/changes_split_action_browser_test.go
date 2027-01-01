package pages

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/templates/components"
)

// Keep the full task page for shell initialization, theme and rail behavior,
// composer integration, workspace navigation and end-to-end HTMX swaps.
func changesFragmentFixture(t *testing.T, task models.Task) *httptest.Server {
	t.Helper()
	task.ID, task.WorktreeBranch = "layer-task", "task/layer"
	if task.MergeStatus == "" {
		task.MergeStatus = models.MergeStatusPending
	}
	// The diff viewer binds input handlers to the enclosing tab after a swap.
	content := templ.Join(
		templ.Raw(`<div id="tab-changes" class="task-tab-panel flex-shrink-0"><div id="changes-content">`),
		changesSplitAction(&task, nil, false),
		templ.Raw(`</div></div>`),
	)
	return fragmentFixture(t, content, worktreeActionsHandler(t, "", nil, &task, nil, nil), "panel-scroll.js", "retry.js", "live-transport.js")
}

func TestBrowserComponent_ChangesSplitActionPush(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := changesFragmentFixture(t, models.Task{ProjectID: "remote-owner"})
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL+"/", "changes-push", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(document.querySelector('[data-changes-primary]')?.textContent==='Create PR')`, "true")
		b.evaluate(`window.reads=[];window.openVibelyJSON=async mode=>{reads.push(mode);throw Error(mode)};
 window.dispatchEvent(new CustomEvent('git-action-changed',{detail:{task_id:'layer-task',preferences:{mode:'pr',method:'merge',repository:'https://github.com/upstream/repo',branch:'feature'}}}));'ok'`)
		b.waitFor("pushed branch selected without another read", `JSON.stringify([document.querySelector('[data-changes-branch]').value,reads])`, `["feature",[]]`)
		b.evaluate(`window.openVibelyJSON=async mode=>{
 reads.push(mode);
 return new Response(JSON.stringify({merge_available:false,reason:'Target unavailable'}));
};
window.pushLocal=method=>window.dispatchEvent(new CustomEvent('git-action-changed',{detail:{task_id:'layer-task',preferences:{mode:'local',method,local_branch:'develop'}}}));
pushLocal('merge');'ok'`)
		b.waitFor("merge unavailable", `document.querySelector('[data-changes-error]').textContent`, "Target unavailable")
		b.evaluate(`pushLocal('squash');'ok'`)
		b.waitFor("method change preserves the warning without another read", `JSON.stringify([document.querySelector('[data-changes-primary]').textContent,document.querySelector('[data-changes-primary]').disabled,document.querySelector('[data-changes-error]').hidden,document.querySelector('[data-changes-error]').textContent,reads])`, `["Squash merge",true,false,"Target unavailable",["git_local"]]`)
	})
}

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
		b.evaluate(`window.releasedInside=0;document.querySelector('.ov-changes-split').addEventListener('click',()=>window.releasedInside++);'ok'`)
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
			b.waitFor("both halves press together", `(()=>{const root=document.querySelector('.ov-changes-split');return String(new DOMMatrix(getComputedStyle(root).transform).a===0.95&&Array.from(root.querySelectorAll('.btn')).every(el=>getComputedStyle(el).transform==='none'));})()`, "true")
			// Release outside to avoid performing the action during this visual check.
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 1, "y": 1, "buttons": 1}, nil)
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": 1, "y": 1, "button": "left", "buttons": 0, "clickCount": 1}, nil)
		}
		b.waitFor("release outside cancels both actions", `String(window.releasedInside)`, "0")
		b.waitFor("button typography matches view controls", `(()=>{const a=getComputedStyle(document.querySelector('[data-changes-primary]')),v=getComputedStyle(document.querySelector('#diff-btn-inline'));return String(a.fontFamily===v.fontFamily&&a.fontSize===v.fontSize&&a.fontWeight===v.fontWeight&&a.height===v.height);})()`, "true")
	})
}

func TestBrowserComponent_ChangesSplitActionPartialDiscovery(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := changesFragmentFixture(t, models.Task{})
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL+"/", "changes-partial-discovery", func(b *composerFocusCDP) {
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

func TestBrowserComponent_ChangesSplitActionRebaseTarget(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := changesFragmentFixture(t, models.Task{})
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL+"/", "changes-rebase-target", func(b *composerFocusCDP) {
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

func TestBrowserComponent_ChangesSplitActionMissingTarget(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := changesFragmentFixture(t, models.Task{})
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL+"/", "changes-missing-target", func(b *composerFocusCDP) {
		b.waitFor("settings ready", `String(document.querySelector('[data-changes-primary]')?.matches(':disabled,[aria-disabled="true"]')===false)`, "true")
		b.evaluate(`(()=>{const original=window.fetch;window.fetch=async function(url,options){const response=await original(url,options);if(new URL(url,location.href).pathname.endsWith('/action-settings')&&(!options?.method||options.method==='GET')){const data=await response.json();data.preferences.mode='local';data.preferences.local_branch='deleted';return new Response(JSON.stringify(data),{status:200});}if((new URL(url,location.href).pathname.endsWith('/action-local')&&new URL(url,location.href).searchParams.get('target')==='deleted'))return new Response(JSON.stringify({message:'local target branch no longer exists'}),{status:400});return response;};window.oldSplit=document.querySelector('[data-changes-split]');htmx.ajax('GET','/tasks/layer-task/changes',{target:'#changes-content',swap:'innerHTML'});return 'ok';})()`)
		b.waitFor("missing target disabled action", `String(document.querySelector('[data-changes-split]')!==window.oldSplit&&document.querySelector('[data-changes-primary]').textContent==='Merge'&&document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]'))`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.waitFor("local controls accessible", `String(!document.querySelector('[data-changes-mode="local"]').disabled&&!document.querySelector('[data-changes-local-fields]').hidden)`, "true")
		b.evaluate(`(()=>{const el=document.querySelector('[data-changes-local-branch]');el.value='main';el.dispatchEvent(new Event('change'));return 'ok';})()`)
		b.waitFor("replacement eligible", `String(document.querySelector('[data-changes-primary]').textContent==='Merge'&&!document.querySelector('[data-changes-primary]').matches(':disabled,[aria-disabled="true"]'))`, "true")
	})
}

func TestBrowserComponent_ChangesSplitActionKeepsColorWhileSaving(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := changesFragmentFixture(t, models.Task{})
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL+"/", "changes-stable-color", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(document.querySelector('[data-changes-primary]')?.getAttribute('aria-disabled')==='false')`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.waitFor("initial color settled", `String(document.querySelector('[data-changes-primary]').getAnimations().length===0)`, "true")
		b.evaluate(`(()=>{window.primaryColor=getComputedStyle(document.querySelector('[data-changes-primary]')).backgroundColor;window.heldRequests=[];const original=window.fetch;window.fetch=async function(url,options){const response=await original(url,options);if(String(url).includes('/action-local?')||(new URL(url,location.href).pathname.endsWith('/action-settings')&&options?.method==='POST'))await new Promise(resolve=>window.heldRequests.push(resolve));return response;};return 'ok';})()`)
		b.click(`[data-changes-mode="local"]`)
		b.waitFor("save and check held", `String(window.heldRequests.length===2)`, "true")
		b.waitFor("silent save", `String(!document.querySelector('[data-changes-save-state]'))`, "true")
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

func TestBrowserComponent_ChangesSplitActionSaveRecovery(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := changesFragmentFixture(t, models.Task{})
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL+"/", "git-save-recovery", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(document.querySelector('[data-changes-primary]')?.getAttribute('aria-disabled')==='false')`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.evaluate(`(()=>{
		 const original=window.fetch, method=document.querySelector('[data-changes-method]');
		 window.edits=[];window.errors=[];window.showToast=(message,status)=>errors.push(status);
		 window.fetch=async(url,options)=>{
		  if(String(url).includes('/action-settings')&&options?.method==='POST'){
		   edits.push(JSON.parse(options.body).method);
		   if(edits.length===1)return new Response('{}',{status:500});
		   if(edits.length===2)await new Promise(resolve=>window.releaseSave=resolve);
		  }
		  return original(url,options);
		 };
		 window.edit=value=>{method.value=value;method.dispatchEvent(new Event('change'));};
		 document.querySelector('[data-changes-mode="local"]').click();edit('ff');edit('squash');return 'ok';
		})()`)
		b.waitFor("one toast and latest preference only", `String(errors.join()==='failed'&&edits.join()==='squash'&&document.querySelector('[data-changes-primary]').disabled&&document.querySelector('[data-changes-error]').hidden)`, "true")
		b.evaluate(`edit('ff');'ok'`)
		b.waitFor("next edit retries", `String(!!window.releaseSave)`, "true")
		b.evaluate(`edit('merge');releaseSave();'ok'`)
		b.waitFor("newest edit wins", `String(edits.join()==='squash,ff,merge'&&errors.length===1&&document.querySelector('[data-changes-primary]').textContent==='Merge'&&document.querySelector('[data-changes-primary]').getAttribute('aria-disabled')==='false')`, "true")
	})
}

func TestBrowserComponent_ChangesSplitActionBranchDropdown(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := changesFragmentFixture(t, models.Task{})
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL+"/", "changes-branch-dropdown", func(b *composerFocusCDP) {
		b.waitFor("selected branch only", `String(document.querySelector('[data-changes-branch]')?.options.length===1)`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.click(`#changes-target-repo`)
		b.waitFor("repository choices", `String(document.querySelectorAll('.ov-changes-options:popover-open [data-options] button').length)`, "2")
		b.click(`.ov-changes-options button[aria-pressed="true"]`)
		b.click(`#changes-target-branch`)
		b.waitFor("branch menu matches trigger", `String(document.querySelector('.ov-changes-options:popover-open button[value="develop"]')!=null&&document.querySelector('.ov-changes-options').offsetWidth===document.querySelector('#changes-target-branch').offsetWidth)`, "true")
		b.waitFor("search divider spans the menu", `(()=>{
		 const menu=document.querySelector('.ov-changes-options:popover-open');
		 const search=menu.querySelector('.ov-menu-search');
		 return String(search.offsetLeft===0&&search.offsetWidth===menu.clientWidth);
		})()`, "true")
		b.click(`.ov-changes-options button[value="develop"]`)
		b.waitFor("selection saved", `String(document.querySelector('[data-changes-primary]').getAttribute('aria-disabled')==='false'&&document.querySelector('[data-changes-branch]').value==='develop')`, "true")
		b.evaluate(`window.oldSplit=document.querySelector('[data-changes-split]');htmx.ajax('GET','/tasks/layer-task/changes',{target:'#changes-content',swap:'innerHTML'});'ok'`)
		b.waitFor("saved selection restored", `String(document.querySelector('[data-changes-split]')!==window.oldSplit&&document.querySelector('#changes-target-branch [data-property-label]')?.textContent==='develop')`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.click(`#changes-target-branch`)
		b.waitFor("full list restored", `String(document.querySelector('[data-changes-branch]').options.length===2&&!!document.querySelector('.ov-changes-options button[value="main"]'))`, "true")
	})
}

func TestBrowserComponent_ChangesSplitActionBranchSearch(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := changesFragmentFixture(t, models.Task{})
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL+"/", "changes-branch-search", func(b *composerFocusCDP) {
		b.waitFor("settings ready", `String(!!document.querySelector('[data-changes-settings-toggle]:enabled'))`, "true")
		b.evaluate(`window.openVibelyJSON=async(mode,path,options)=>{
			if(mode!=='git_branches')return fetch(path,options);
			if(new URL(path,location.href).searchParams.get('page')==='1'){
				return Response.json({branches:['main','topic.one-more','Topic.one','topicXone'],has_more:true});
			}
			await new Promise(resolve=>window.releaseBranches=resolve);
			return Response.json({branches:['Topic.one','topic.one'],has_more:false});
		};window.branchMenu=document.querySelector('#changes-split-settings .ov-changes-options');
		window.branchSearch=branchMenu.querySelector('input');window.branchList=branchMenu.querySelector('[data-options]');'ready'`)
		b.click(`[data-changes-settings-toggle]`)
		b.click(`#changes-target-branch`)
		b.waitFor("search focused while paging", `String(document.activeElement===branchSearch && !!window.releaseBranches)`, "true")
		b.pressMenuKey("Tab", 9)
		b.waitFor("Tab enters the results", `String(document.activeElement===branchList.firstElementChild)`, "true")
		for _, event := range []string{"keyDown", "keyUp"} {
			b.call("Input.dispatchKeyEvent", map[string]any{"type": event, "key": "Tab", "code": "Tab", "windowsVirtualKeyCode": 9, "modifiers": 8}, nil)
		}
		b.waitFor("Shift+Tab returns to branch search", `String(document.activeElement===branchSearch)`, "true")
		b.typeText("topic.one")
		b.waitFor("literal matches without a case-sensitive exact match", `String(branchList.childElementCount===2 && !branchList.querySelector('[data-active]'))`, "true")
		b.pressMenuKey("Enter", 13)
		b.waitFor("Enter waits for remaining pages", `String(document.activeElement===branchSearch && document.querySelector('[data-changes-branch]').value==='main')`, "true")
		b.pressMenuKey("ArrowUp", 38)
		b.waitFor("wrap to last available branch", `document.activeElement.value`, "Topic.one")
		b.evaluate(`releaseBranches();'released'`)
		b.waitFor("next page preserves focus and query without duplicates", `String(branchList.childElementCount===3 && document.activeElement.value==='Topic.one' && branchSearch.value==='topic.one')`, "true")
		b.pressMenuKey("ArrowDown", 40)
		b.waitFor("new result is keyboard accessible", `String(document.activeElement===branchList.lastElementChild)`, "true")
		b.pressMenuKey("ArrowDown", 40)
		b.waitFor("wrap to search restores exact highlight", `String(document.activeElement===branchSearch && branchList.querySelector('[data-active]')?.value==='topic.one')`, "true")
		b.pressMenuKey("Enter", 13)
		b.waitFor("exact branch selected", `String(document.activeElement.id==='changes-target-branch' && document.querySelector('[data-changes-branch]').value==='topic.one')`, "true")
		b.click(`#changes-target-repo`)
		b.waitFor("repository picker clears hidden search and focuses selection", `String(!branchSearch.value && !branchSearch.checkVisibility() && document.activeElement===branchList.querySelector('[aria-pressed="true"]'))`, "true")
		b.pressMenuKey("ArrowUp", 38)
		b.waitFor("hidden search skipped on wrap", `String(document.activeElement===branchList.lastElementChild)`, "true")
		b.pressMenuKey("Tab", 9)
		b.waitFor("Tab out closes options", `String(branchMenu.hidden && !branchMenu.contains(document.activeElement))`, "true")
		b.click(`#changes-target-repo`)
		b.pressMenuKey("Escape", 27)
		b.waitFor("Escape returns to parent menu", `String(document.activeElement.id==='changes-target-repo' && branchMenu.hidden && document.querySelector('#changes-split-settings').matches(':popover-open'))`, "true")
	})
}

func TestBrowserComponent_ChangesSplitActionRunningSettings(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, surface := range []string{"toolbar", "composer"} {
		t.Run(surface, func(t *testing.T) {
			server := changesFragmentFixture(t, models.Task{Status: models.StatusRunning})
			defer server.Close()
			runFragmentCDP(t, chrome, server.URL+"/", "changes-running-"+surface, func(b *composerFocusCDP) {
				if surface == "composer" {
					b.waitFor("workspace ready", `String(!!window.htmx&&!!document.querySelector('[data-changes-split]'))`, "true")
					b.evaluate(`htmx.ajax('GET','/tasks/layer-task/changes?composer_action=1',{target:'#changes-content',swap:'innerHTML'});'ok'`)
					b.waitFor("composer control loaded", `String(!!document.querySelector('[data-composer-action="true"]'))`, "true")
				}
				b.waitFor("settings enabled while action blocked", `String(document.querySelector('[data-changes-repo]')?.options.length>0&&!document.querySelector('[data-changes-settings-toggle]').disabled&&document.querySelector('[data-changes-primary]').disabled)`, "true")
				b.click(`[data-changes-settings-toggle]`)
				b.waitFor("settings open", `String(document.querySelector('[data-changes-settings-toggle]').getAttribute('aria-expanded')==='true')`, "true")
				b.click(`[data-changes-mode="local"]`)
				b.waitFor("local preferences saved during execution", `String(document.querySelector('[data-changes-primary]').textContent==='Merge'&&document.querySelector('[data-changes-primary]').getAttribute('aria-busy')==='false'&&document.querySelector('[data-changes-primary]').disabled&&!document.querySelector('[data-changes-settings-toggle]').disabled)`, "true")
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
		// Returning to Changes revalidates settings before enabling the menu.
		b.waitFor("returned changes settings ready", `String(document.querySelector('[data-changes-settings-toggle]')?.disabled===false)`, "true")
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

func TestBrowserComponent_ChangesSplitActionInitialLoadingDisabled(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := changesFragmentFixture(t, models.Task{})
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL+"/", "changes-initial-loading", func(b *composerFocusCDP) {
		b.waitFor("initial ready", `String(document.querySelector('[data-changes-primary]')?.getAttribute('aria-disabled')==='false')`, "true")
		b.evaluate(`(()=>{const original=window.fetch;window.fetch=async function(url,options){const response=await original(url,options);if(new URL(url,location.href).pathname.endsWith('/action-settings')&&!options?.method)await new Promise(resolve=>window.releaseSettings=resolve);return response;};window.oldSplit=document.querySelector('[data-changes-split]');htmx.ajax('GET','/tasks/layer-task/changes',{target:'#changes-content',swap:'innerHTML'});return 'ok';})()`)
		b.waitFor("disabled action with shimmer and hidden chevron", `(()=>{
 const el=document.querySelector('[data-changes-primary]'), toggle=document.querySelector('[data-changes-settings-toggle]');
 const shimmer=el.querySelector('.composer-action-skeleton');
 return String(document.querySelector('[data-changes-split]')!==window.oldSplit&&typeof window.releaseSettings==='function'&&
  shimmer?.matches('[role="status"][aria-label="Loading Git action"]')&&getComputedStyle(shimmer).visibility==='visible'&&
  shimmer.getBoundingClientRect().width>0&&getComputedStyle(el.parentElement,'::after').backgroundImage.includes('gradient')&&
  Math.abs(parseFloat(getComputedStyle(el.parentElement,'::after').width)-el.parentElement.clientWidth)<1&&
  getComputedStyle(toggle.querySelector('svg')).visibility==='hidden'&&el.disabled&&toggle.disabled&&
  el.getAttribute('aria-disabled')==='true'&&el.getAttribute('aria-busy')==='true'&&
  getComputedStyle(el).backgroundColor===getComputedStyle(toggle).backgroundColor);
})()`, "true")
		b.evaluate(`document.querySelector('[data-changes-primary]').click();fetch('/fixture-state').then(r=>r.json()).then(s=>window.initialActions=s.actions.length);'ok'`)
		b.waitFor("loading click blocked", `String(window.initialActions===0)`, "true")
		b.evaluate(`window.releaseSettings();'ok'`)
		b.waitFor("action ready", `String(!document.querySelector('[data-changes-settings-toggle]').disabled&&document.querySelector('[data-changes-primary]').getAttribute('aria-disabled')==='false'&&document.querySelector('[data-changes-primary]').getAttribute('aria-busy')==='false')`, "true")
		b.waitFor("action label and chevron visible", `String(!!document.querySelector('[data-changes-primary]').textContent.trim()&&getComputedStyle(document.querySelector('[data-changes-settings-toggle] svg')).visibility==='visible')`, "true")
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
		b.evaluate(`window.applyOpenVibelyTheme('openvibely-dark', false); 'ready'`)
		b.waitFor("translucent split button divider", `(()=>{const toggle=document.querySelector('[data-changes-settings-toggle]');const divider=getComputedStyle(toggle,'::before');return String(getComputedStyle(toggle).borderLeftWidth==='0px'&&divider.width==='1px'&&divider.backgroundColor==='rgba(17, 20, 24, 0.24)');})()`, "true")
		b.click(`[data-changes-settings-toggle]`)
		b.waitFor("long branch fits the row with the full name available", `(()=>{
		 const value=document.querySelector('#changes-local-branch [data-property-label]');
		 return String(value.scrollWidth>value.clientWidth&&getComputedStyle(value).textOverflow==='ellipsis'&&(value.title||value.dataset.ovTooltip)===window.longTarget);
		})()`, "true")
		b.waitFor("full branch remains selectable", `String(document.querySelector('[data-changes-local-branch]').selectedOptions[0].textContent===window.longTarget)`, "true")
		b.clickMenuBackdrop(`[data-changes-settings-toggle]`)
		b.evaluate(`document.addEventListener('htmx:afterRequest',()=>fetch('/fixture-state').then(r=>r.json()).then(s=>window.longTargetActions=s.actions));'ok'`)
		b.click(`[data-changes-primary]`)
		b.waitFor("full target dispatched", `String(window.longTargetActions?.length===1&&window.longTargetActions[0].changes_target===window.longTarget&&window.longTargetActions[0].merge_type==='ff')`, "true")
	})
}

func TestBrowserFunctional_ChangesSplitActionMotion(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := worktreeActionsFixture(t, "", nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "changes-motion", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(document.querySelector('[data-changes-primary]')?.getAttribute('aria-disabled')==='false')`, "true")
		b.evaluate(`window.splitButton=document.querySelector('[data-composer-action="false"] .ov-changes-split');
 splitButton.addEventListener('click',e=>{
 const btn=e.target.closest('.btn');
 const pop=splitButton.getAnimations().find(a=>a.animationName==='button-pop');
 const fade=btn.getAnimations().find(a=>['filter','opacity'].includes(a.transitionProperty));
 window.motion=[pop?.effect.getTiming().duration||0,fade?.effect.getTiming().duration||0].join();
 });'ok'`)
		for _, tc := range []struct{ theme, motion, selector string }{
			{"openvibely-dark", "reduce", "[data-changes-settings-toggle]"},
			{"openvibely-dark", "no-preference", "[data-changes-settings-toggle]"},
			{"github-light", "no-preference", "[data-changes-settings-toggle]"},
			{"openvibely-light", "no-preference", "[data-changes-primary]"},
		} {
			b.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": tc.motion}}}, nil)
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 1, "y": 1}, nil)
			raw := b.evaluate(`(()=>{window.applyOpenVibelyTheme('` + tc.theme + `',false);window.motion='';window.targetButton=splitButton.querySelector('` + tc.selector + `');const r=targetButton.getBoundingClientRect();return JSON.stringify([r.x+r.width/2,r.y+r.height/2]);})()`)
			var point [2]float64
			if err := json.Unmarshal([]byte(raw), &point); err != nil {
				t.Fatal(err)
			}
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point[0], "y": point[1]}, nil)
			b.waitFor(tc.theme+" hover", `String((getComputedStyle(targetButton).filter!=='none'||getComputedStyle(targetButton).opacity!=='1')&&!targetButton.getAnimations().length)`, "true")
			b.click(tc.selector)
			want := "250,420"
			if tc.motion == "reduce" {
				want = "0,0"
			}
			b.waitFor(tc.theme+" click motion", `window.motion`, want)
			if tc.selector == "[data-changes-settings-toggle]" {
				b.waitFor("solid resting color", `(()=>{const s=getComputedStyle(targetButton);return String(s.opacity==='1'&&s.filter==='none'&&s.backgroundColor!=='rgba(0, 0, 0, 0)'&&s.backgroundColor===getComputedStyle(splitButton.querySelector('[data-changes-primary]')).backgroundColor)})()`, "true")
				b.clickMenuBackdrop(tc.selector)
			}
		}
	})
}

func TestBrowserComponent_ChangesSplitActionRightEdge(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := changesFragmentFixture(t, models.Task{})
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL+"/", "changes-right-edge", func(b *composerFocusCDP) {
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
			if event["type"] == "mousePressed" {
				b.waitFor("held at outer edge", `String(new DOMMatrix(getComputedStyle(document.querySelector('.ov-changes-split')).transform).a===0.95)`, "true")
			}
		}
		b.waitFor("right edge opens menu", `String(document.querySelector('#changes-split-settings').matches(':popover-open'))`, "true")
	})
}

func TestBrowserComponent_ChangesSplitActionMergedLocalSettings(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := changesFragmentFixture(t, models.Task{MergeStatus: models.MergeStatusMerged})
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
			runFragmentCDP(t, chrome, server.URL+"/", "changes-merged-"+mode, func(b *composerFocusCDP) {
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
	server := worktreeActionsFixture(t, `<form hx-target="#composer-thread-sentinel" style="position:fixed;bottom:45px;left:20px;width:650px;z-index:90;background:#22272e;padding:16px"><div id="composer-thread-sentinel">Thread retained</div>`+activity.String()+`</form>`, nil)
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
		setMotion := func(value string) {
			b.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": value}}}, nil)
		}
		pressGit := func(selector string) {
			t.Helper()
			raw := b.evaluate(`(()=>{const r=document.querySelector('#composer-changes-action ` + selector + `').getBoundingClientRect();return JSON.stringify([r.x+r.width/2,r.y+r.height/2]);})()`)
			var point [2]float64
			if err := json.Unmarshal([]byte(raw), &point); err != nil {
				t.Fatal(err)
			}
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point[0], "y": point[1]}, nil)
			b.waitFor("independent hover on "+selector, `(()=>{
			 const btn=document.querySelector('#composer-changes-action `+selector+`');
			 const other=btn.parentElement.querySelector('.btn:not(:hover)');
			 return String(btn.matches(':hover')&&getComputedStyle(btn).opacity==='1'&&getComputedStyle(btn).backgroundColor!=='rgba(0, 0, 0, 0)'&&getComputedStyle(btn).backgroundColor!==getComputedStyle(other).backgroundColor);
			})()`, "true")
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": point[0], "y": point[1], "button": "left", "buttons": 1, "clickCount": 1}, nil)
			b.waitFor("composer press scales the entire split", `String(new DOMMatrix(getComputedStyle(document.querySelector('#composer-changes-action .ov-changes-split')).transform).a===0.95)`, "true")
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": point[0], "y": point[1], "button": "left", "buttons": 0, "clickCount": 1}, nil)
		}
		setMotion("reduce")
		b.evaluate(`window.gitBounces=[];
		 document.querySelector('#composer-changes-action .ov-changes-split').addEventListener('click',e=>{
		  const button=e.target.closest('.btn');
		  const pop=e.currentTarget.getAnimations().find(a=>a.animationName==='button-pop');
		  const fade=button.getAnimations().some(a=>a.transitionProperty==='background-color'&&a.effect.getTiming().duration===420&&getComputedStyle(button).transitionTimingFunction.includes('ease-in-out'));
		  if(pop||fade)window.gitBounces.push(pop?.effect.getTiming().duration===250&&fade?(button.hasAttribute('data-changes-primary')?'primary':'settings'):'unexpected');
		 });'ok'`)
		b.click(`#composer-changes-action [data-changes-settings-toggle]`)
		b.waitFor("reduced motion opens settings without bounce", `String(document.querySelector('#composer-changes-split-settings').matches(':popover-open') && !window.gitBounces.length)`, "true")
		b.clickMenuBackdrop(`#composer-changes-action [data-changes-settings-toggle]`)
		setMotion("no-preference")
		pressGit(`[data-changes-settings-toggle]`)
		b.waitFor("settings bounces the whole split", `window.gitBounces.join()`, "settings")
		b.waitFor("settings background fades while the arrow stays visible", `(()=>{
		 const toggle=document.querySelector('#composer-changes-action [data-changes-settings-toggle]');
		 return String(toggle.matches('[aria-expanded="true"]')&&getComputedStyle(toggle).opacity==='1'&&
		  [...toggle.parentElement.querySelectorAll('.btn')].every(b=>getComputedStyle(b).backgroundColor==='rgba(0, 0, 0, 0)'));
		})()`, "true")
		b.waitFor("no preference reminder", `String(!document.querySelector('#composer-changes-action [data-changes-save-state]'))`, "true")
		b.evaluate(`window.popupAligned=()=>{
		 const panel=document.querySelector('#composer-changes-split-settings');
		 const trigger=document.querySelector('#composer-changes-action .ov-changes-split').getBoundingClientRect();
		 const popup=panel.getBoundingClientRect();
		 return panel.matches(':popover-open')&&popup.bottom<=trigger.top&&Math.abs(popup.right-trigger.right)<1;
		};'ok'`)
		b.waitFor("composer popup aligns with the right edge of the full Git button", `String(popupAligned())`, "true")
		b.evaluate(`document.querySelector('#composer-changes-action').closest('form').style.left='calc(100% - 650px)';window.dispatchEvent(new Event('resize'));'ok'`)
		b.waitFor("composer popup stays aligned near the right viewport edge", `String(popupAligned())`, "true")
		// The lower fields have less than 140px below them. They must still open down.
		checkDropdown := func(field string) {
			b.clickRightEdge("#composer-changes-" + field)
			b.waitFor(field+" opens below its button", `(()=>{
			 const panel=document.querySelector('#composer-changes-split-settings');
			 const button=panel.querySelector('[data-changes-picker][aria-expanded="true"]').getBoundingClientRect();
			 const menu=panel.querySelector('.ov-changes-options:popover-open').getBoundingClientRect();
			 const lower=panel.querySelector('#composer-changes-target-branch[aria-expanded="true"],#composer-changes-merge-method[aria-expanded="true"]');
			 return String((!lower||innerHeight-button.bottom<140)&&menu.top>=button.bottom&&menu.height>0&&menu.bottom<=innerHeight&&menu.width===button.width);
			})()`, "true")
			b.waitFor("row highlight fades while options stay open", `(()=>{
			 const row=document.querySelector('#composer-changes-`+field+`');
			 return String(row.ariaExpanded==='true'&&getComputedStyle(row).backgroundColor==='rgba(0, 0, 0, 0)'&&getComputedStyle(row).opacity==='1');
			})()`, "true")
			b.click("#composer-changes-" + field + " > span:first-child")
			b.waitFor("clicking the row label closes only its options", `String(document.querySelector('#composer-changes-split-settings:popover-open .ov-changes-options').hidden)`, "true")
		}
		checkDropdown("target-repo")
		checkDropdown("target-branch")
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 5, "y": 5}, nil)
		b.evaluate(`window.popupTop=()=>document.querySelector('#composer-changes-split-settings').getBoundingClientRect().top;
		window.prTop=popupTop();
		window.openVibelyJSON=async(mode,path,options)=>{
			if(mode==='git_save')window.savedPicker=JSON.parse(options.body).picker_id;
			return fetch(path,options);
		};'ok'`)
		b.evaluate(`document.querySelector('#composer-changes-pr-tab').focus();'ok'`)
		for _, event := range []string{"keyDown", "keyUp"} {
			b.call("Input.dispatchKeyEvent", map[string]any{"type": event, "key": "ArrowRight", "code": "ArrowRight", "windowsVirtualKeyCode": 39}, nil)
		}
		b.waitFor("keyboard selects and underlines Local merge", `(()=>{
		 const tab=document.querySelector('#composer-changes-local-tab');
		 const style=getComputedStyle(tab);
		 return String(document.activeElement===tab&&tab.getAttribute('aria-selected')==='true'&&style.borderBottomWidth==='2px'&&style.borderBottomColor===style.color);
		})()`, "true")
		b.waitFor("local action enabled", `String(document.querySelector('#composer-changes-action [data-changes-primary]').textContent==='Merge'&&!document.querySelector('#composer-changes-action [data-changes-primary]').disabled&&document.querySelector('#composer-changes-action [data-changes-primary]').getAttribute('aria-busy')==='false')`, "true")
		b.waitFor("switching to local keeps the popup in place", `String(popupTop()===prTop&&popupAligned())`, "true")
		checkDropdown("local-branch")
		checkDropdown("merge-method")
		b.waitFor("hidden toolbar is not synchronized", `String(document.querySelector('[data-composer-action="false"] [data-changes-primary]').textContent==='Create PR')`, "true")
		// A save acknowledgment can arrive before the notification on the same socket.
		b.evaluate(`window.dispatchEvent(new CustomEvent('git-action-changed',{detail:{task_id:'layer-task',picker_id:window.savedPicker}}));'ok'`)
		b.waitFor("own save keeps composer menu open", `String(!!window.savedPicker && document.querySelector('#composer-changes-split-settings').matches(':popover-open'))`, "true")
		b.waitFor("other picker receives update", `document.querySelector('[data-composer-action="false"] [data-changes-primary]').textContent`, "Merge")
		b.evaluate(`window.taskWorkspace.openChanges();'ok'`)
		b.waitFor("Changes toolbar fetches preferences on visit", `String(document.querySelector('[data-composer-action="false"] [data-changes-primary]').textContent==='Merge')`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		// A native click only starts the request. Sample the fixture after the
		// merge response so a slow action cannot leave us checking a stale snapshot.
		b.evaluate(`document.addEventListener('htmx:afterRequest',event=>{if(event.detail.requestConfig?.path.split('?')[0].endsWith('/worktree/merge'))window.composerMergeCompleted=event.detail.successful;});'ok'`)
		pressGit(`[data-changes-primary]`)
		b.waitFor("primary bounces the whole split", `window.gitBounces.join()`, "settings,primary")
		b.waitFor("composer merge completed", `String(window.composerMergeCompleted===true)`, "true")
		b.evaluate(`fetch('/fixture-state').then(r=>r.json()).then(s=>window.composerActions=s.actions);'ok'`)
		b.waitFor("composer dispatches selected merge once", `String(window.composerActions?.length===1&&window.composerActions[0].merge_type==='merge'&&window.composerActions[0].changes_target==='main')`, "true")
	})
}

func TestBrowserComponent_ChangesSplitActionLinkedPRPrecedence(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := changesFragmentFixture(t, models.Task{})
	defer server.Close()
	runFragmentCDP(t, chrome, server.URL+"/", "changes-linked-pr", func(b *composerFocusCDP) {
		b.waitFor("initial action ready", `String(document.querySelector('[data-changes-primary]')?.getAttribute('aria-disabled')==='false')`, "true")
		b.evaluate(`fetch('/tasks/layer-task/worktree/action-settings',{method:'POST',body:JSON.stringify({mode:'local',method:'ff',local_branch:'main'})}).then(r=>window.saved=r.ok);'ok'`)
		b.waitFor("project prefers fast-forward", `String(window.saved)`, "true")
		load := func(query string) {
			t.Helper()
			b.evaluate(`window.oldSplit=document.querySelector('[data-changes-split]');htmx.ajax('GET','/tasks/layer-task/changes?` + query + `',{target:'#changes-content',swap:'innerHTML'});'ok'`)
			b.waitFor("new settings loaded", `String(document.querySelector('[data-changes-split]')!==window.oldSplit && document.querySelector('[data-changes-settings-toggle]')?.disabled===false)`, "true")
		}
		const viewPR = `String(document.querySelector('[data-linked-pr-action]:not([hidden])[aria-disabled="false"]')?.textContent==='View PR #42' && document.querySelector('[data-changes-primary]').hidden && document.querySelector('[data-changes-mode="pr"]').getAttribute('aria-selected')==='true')`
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

func TestBrowserFunctional_ChangesSplitActionLinkedPRNewTarget(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	task := &models.Task{ID: "layer-task", Status: models.StatusCompleted, WorktreeBranch: "task/layer", MergeStatus: models.MergeStatusPending}
	pr := &models.TaskPullRequest{PRNumber: 42, PRURL: "https://github.com/upstream/repo/pull/42", PRState: "open", BaseBranch: "main"}
	server := worktreeActionsFixtureWithPR(t, "", nil, task, pr, nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "linked-pr-target", func(b *composerFocusCDP) {
		b.waitFor("latest PR visible", `String(document.querySelector('#composer-changes-action [data-linked-pr-action][aria-disabled="false"]')?.checkVisibility())`, "true")
		b.click(`#composer-changes-action [data-changes-settings-toggle]`)
		b.click(`#composer-changes-target-repo`)
		b.click(`.ov-changes-options:popover-open button[value="https://github.com/me/repo"]`)
		b.click(`#composer-changes-target-branch`)
		b.waitFor("branches available after linking", `String(!!document.querySelector('.ov-changes-options:popover-open button[value="develop"]'))`, "true")
		b.click(`.ov-changes-options:popover-open button[value="develop"]`)
		b.clickMenuBackdrop(`#composer-changes-action [data-changes-settings-toggle]`)
		b.waitFor("create action for the selected destination", `String(document.querySelector('#composer-changes-action [data-changes-primary][aria-disabled="false"]:not([hidden])')?.textContent==='Create PR')`, "true")
		b.evaluate(`document.addEventListener('htmx:afterRequest',()=>fetch('/fixture-state').then(r=>r.json()).then(s=>window.actionState=s));'ok'`)
		b.click(`#composer-changes-action [data-changes-primary]`)
		b.waitFor("manual PR sent to fork", `String(window.actionState?.actions.length===1&&window.actionState.actions[0].base==='develop'&&window.actionState.actions[0].target_repo==='https://github.com/me/repo')`, "true")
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
			window.pendingSettings=0;
			window.fetch=async (url,options)=>{
				const gate=window.settingsGate;
				const response=await original(url,options);
				if(!new URL(url,location.href).pathname.endsWith('/action-settings'))return response;
				window.pendingSettings++;
				await gate;
				window.pendingSettings--;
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
					if(window.pendingSettings)heldFrames++;
				}
				window.labelFrame=requestAnimationFrame(sample);
			}
			sample();return 'ok';
		})()`)
		for _, step := range []struct{ button, host string }{{"[data-review-changes]", "#changes-content"}, {"#task-workspace-back", "#composer-changes-action"}} {
			// Every request started during this step shares a release barrier. A
			// concurrent composer refresh must not overwrite the Changes resolver.
			b.evaluate(`window.settingsGate=new Promise(resolve=>window.releaseSettings=resolve);heldFrames=0;'ok'`)
			b.click(step.button)
			b.waitFor("settings pending in "+step.host, `String(heldFrames>=3 && document.querySelector('`+step.host+` [data-linked-pr-action][aria-disabled="true"]')?.checkVisibility())`, "true")
			if step.host == "#changes-content" {
				b.evaluate(`htmx.trigger(document.querySelector('#composer-changes-action'),'composer-actions-refresh');'ok'`)
				b.waitFor("overlapping composer and Changes settings", `String(window.pendingSettings>=2)`, "true")
			}
			b.evaluate(`releaseSettings();'ok'`)
			b.waitFor("settings applied in "+step.host, `String(document.querySelector('`+step.host+` [data-linked-pr-action][aria-disabled="false"]')?.checkVisibility())`, "true")
		}
		if got := b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>{cancelAnimationFrame(labelFrame);resolve(JSON.stringify(badFrames))}))`); got != "[]" {
			t.Fatalf("linked PR label changed during navigation: %s", got)
		}
	})
}

func TestBrowserFunctional_ChangesSplitActionBackgroundValidation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var activity bytes.Buffer
	if err := components.TaskChangeActivity("layer-task").Render(context.Background(), &activity); err != nil {
		t.Fatal(err)
	}
	server := worktreeActionsFixture(t, activity.String(), nil)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/", "git-validation", func(b *composerFocusCDP) {
		b.waitFor("mounted", `String(!!document.querySelector('#task-change-activity'))`, "true")
		b.evaluate(`window.gitHost=document.querySelector('#composer-changes-action'); document.querySelector('#task-change-activity').hidden=false;
		window.gitButton=()=>gitHost.querySelector('[data-changes-primary]');
		window.gitStyle=()=>JSON.stringify([...gitHost.querySelectorAll('.ov-changes-split > .btn')].map(btn=>{const s=getComputedStyle(btn);return [s.color,s.backgroundColor,s.opacity]}));'ok'`)
		b.waitFor("ready", `String(gitButton()?.disabled===false && gitButton().textContent==='Create PR')`, "true")
		b.evaluateAwait(`Promise.all(gitHost.getAnimations({subtree:true}).map(a=>a.finished)).then(()=>'settled')`)
		b.evaluate(`window.resting=gitStyle();window.gitCalls=[];window.openVibelyJSON=async(mode,path,options,ids)=>{
		gitCalls.push(mode);if(mode==='git_settings'&&!window.releaseGit)await new Promise(r=>window.releaseGit=r);return fetch(path,options)};
		htmx.trigger(gitHost,'composer-actions-refresh');'ok'`)
		b.waitFor("disabled pending fresh settings", `String(!!window.releaseGit && gitButton()?.disabled && gitButton().textContent==='Create PR' && gitHost.querySelector('[data-changes-settings-toggle]').disabled)`, "true")
		b.evaluateAwait(`new Promise(resolve=>setTimeout(()=>resolve('settled'),350))`)
		b.waitFor("same resting appearance", `gitStyle()===resting?'true':gitStyle()+' vs '+resting`, "true")
		b.evaluate(`releaseGit();'ok'`)
		b.waitFor("revalidated", `String(!gitButton().disabled && gitCalls.includes('git_local') && !gitCalls.includes('git_branches'))`, "true")
		b.evaluate(`gitCalls.length=0;window.dispatchEvent(new CustomEvent('git-action-changed',{detail:{task_id:'layer-task'}}));'ok'`)
		b.waitFor("other window save refreshes", `String(gitCalls.includes('git_settings')&&!gitButton().disabled)`, "true")
		b.evaluate(`gitCalls.length=0;window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
		b.waitFor("reconnect only reads", `String(gitCalls.includes('git_settings')&&!gitCalls.includes('git_save')&&!gitButton().disabled)`, "true")
	})
}
