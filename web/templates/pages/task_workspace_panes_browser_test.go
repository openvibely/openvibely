package pages

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_TaskWorkspacePanes(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/tasks/right/changes":
			ctx := r.Context()
			if r.Header.Get("X-Task-Pane") == "1" {
				ctx = components.WithTaskPane(ctx)
			}
			task := &models.Task{ID: "right", ProjectID: "project-right", WorktreeBranch: "task/right", MergeStatus: models.MergeStatusPending}
			diff := "diff --git a/file b/file\n--- a/file\n+++ b/file\n@@ -0,0 +1 @@\n+revision " + r.URL.Query().Get("revision") + "\n"
			if err := TaskChangesWorktreeContent(diff, task, nil, nil, nil, false, false).Render(ctx, w); err != nil {
				t.Error(err)
			}
			return
		case "/tasks/right/worktree/action-settings":
			io.WriteString(w, `{"preferences":{"mode":"local","method":"ff","local_branch":"main"},"local_branches":["main"]}`)
			return
		case "/tasks/right/worktree/action-local":
			io.WriteString(w, `{"merge_available":true}`)
			return
		case "/tasks/right/worktree/merge":
			if r.Method != http.MethodPost || r.FormValue("merge_type") != "ff" || r.FormValue("changes_target") != "main" || r.FormValue("project_id") != "project-right" {
				t.Errorf("unexpected merge request %s %v", r.Method, r.Form)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/tasks/right/thread" {
			task := &models.Task{ID: "right", ProjectID: "project-right", Status: models.StatusCompleted, Category: models.CategoryCompleted}
			executions := []models.Execution{{ID: "right", TaskID: "right", Status: models.ExecCompleted, PromptSent: "Prompt", Output: "Updated answer"}}
			if err := components.TaskThreadSocketView(task, executions, nil, nil, nil, false, 30, map[string]bool{}).Render(components.WithTaskPane(r.Context()), w); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Path == "/chat/input-requests" {
			id := r.URL.Query().Get("execution_id")
			project := r.URL.Query().Get("project_id")
			if project != "project-"+id {
				t.Errorf("execution %s requested from %s", id, project)
				w.WriteHeader(http.StatusForbidden)
				return
			}
			card := &events.ChatInputRequestEvent{ID: id, ExecID: id, ProjectID: project, Questions: []events.ChatInputRequestQuestion{{ID: "choice", Question: "Continue?", Options: []events.ChatInputRequestOption{{Label: "Yes"}, {Label: "No"}}}}}
			if id == "left" {
				card.Installation = []byte(`{"identity":{"skill":"sample"},"dependencies":[]}`)
			}
			if err := ChatInputRequestCard(card).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Path == "/tasks/poll-left" || r.URL.Path == "/tasks/poll-right" || r.URL.Path == "/tasks/left" || r.URL.Path == "/tasks/right" || r.URL.Path == "/tasks/wrong" || r.URL.Path == "/tasks/retry-right" {
			id := strings.TrimPrefix(r.URL.Path, "/tasks/")
			if r.URL.Query().Get("project_id") != "project-"+id || r.URL.Query().Get("task_pane") != "1" || r.Header.Get("HX-Request") != "true" {
				t.Error("pane request lost its explicit task owner or fragment mode")
				w.WriteHeader(400)
				return
			}
			task := &models.Task{ID: id, ProjectID: "project-" + id, Title: id, Status: models.StatusCompleted, Category: models.CategoryCompleted}
			if strings.HasPrefix(id, "poll-") {
				task.Status, task.Category = models.StatusQueued, models.CategoryActive
			}
			if id == "wrong" {
				task.ProjectID = "unexpected-owner"
			}
			thread := components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30)
			if err := TaskDetailContent(task, nil, nil, nil, nil, nil, nil, "chat", nil, thread).Render(components.WithTaskPane(r.Context()), w); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Path != "/" {
			w.WriteHeader(204)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		children := templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
			_, err := fmt.Fprint(w, `<div id="pane-host"></div>`)
			return err
		})
		ctx := templ.WithChildren(components.WithTaskPane(r.Context()), children)
		if err := layout.Base("Pane test", nil, "").Render(ctx, w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	t.Run("fast forward after Changes refresh", func(t *testing.T) {
		runComposerFocusCDP(t, chrome, server.URL, "pane-ff", func(b *composerFocusCDP) {
			b.waitFor("pane host loaded", `String(!!window.openVibelyTaskPaneHost && !!document.getElementById('pane-host'))`, "true")
			b.evaluate(`openVibelyTaskPaneHost.create(document.getElementById('pane-host')).show({kind:'split', tasks:[{task_id:'left',project_id:'project-left'},{task_id:'right',project_id:'project-right'}]});
window.rightPane=()=>document.querySelector('[data-task-workspace-root][data-task-id="right"]');'mount'`)
			b.waitFor("right task ready", `String(!!rightPane()?._taskPageAdapter)`, "true")
			b.evaluate(`window.taskWorkspaceFor(rightPane()).openChanges();window.content=taskPaneElement(rightPane(),'changes-content');window.ff=()=>content.querySelector('[data-changes-primary][aria-disabled="false"]');'open'`)
			b.waitFor("initial fast forward", `String(ff()?.textContent)`, "Fast-forward")
			b.evaluate(`window.oldFF=ff();content.setAttribute('hx-get',content.getAttribute('hx-get')+'&revision=2');rightPane()._taskPageAdapter.updateDiff();'refresh'`)
			b.waitFor("refreshed fast forward", `String(!oldFF.isConnected && !!ff())`, "true")
			b.evaluate(`window.merges=[];document.addEventListener('htmx:afterRequest',e=>{if(e.detail.requestConfig.verb==='post')merges.push(e.detail.requestConfig.path)});ff().click();'merge'`)
			b.waitFor("one merge for the right task", `JSON.stringify(merges)`, `["/tasks/right/worktree/merge?project_id=project-right"]`)
		})
	})
	t.Run("breadcrumb shortcut follows focus", func(t *testing.T) {
		runComposerFocusCDP(t, chrome, server.URL, "pane-shortcuts", func(b *composerFocusCDP) {
			b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1800, "height": 1000, "deviceScaleFactor": 1, "mobile": false}, nil)
			b.waitFor("pane host loaded", `String(!!window.openVibelyTaskPaneHost && !!document.getElementById('pane-host'))`, "true")
			b.evaluate(`openVibelyTaskPaneHost.create(document.getElementById('pane-host')).show({kind:'split', tasks:[{task_id:'left',project_id:'project-left'},{task_id:'right',project_id:'project-right'}]});
window.pane=id=>document.querySelector('[data-task-workspace-root][data-task-id="'+id+'"]');
window.trigger=id=>pane(id).querySelector('[data-breadcrumb-selector-button]');
window.togglePicker=()=>document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{
 key:'k',code:'KeyK',bubbles:true,cancelable:true,...(/Mac|iPhone|iPad/.test(navigator.platform)?{metaKey:true}:{ctrlKey:true})
}));'mount'`)
			b.waitFor("both triggers visible", `String(['left','right'].every(id=>pane(id) && trigger(id).getClientRects().length))`, "true")
			for _, id := range []string{"right", "left"} {
				b.evaluate(`window.targetID='` + id + `';window.composer=taskPaneElement(pane(targetID),'task-message-input');
composer.focus();'focus'`)
				b.waitFor(id+" composer focused", `String(document.activeElement===composer)`, "true")
				b.evaluate(`togglePicker();'open'`)
				if got := b.evaluate(`document.activeElement.closest('[data-task-workspace-root]')?.dataset.taskId`); got != id {
					t.Fatalf("shortcut from %s focused %s", id, got)
				}
				b.waitFor(id+" search focused alone", `String(document.querySelectorAll('dialog[open]').length===1 && document.activeElement===pane(targetID).querySelector('dialog[open] [data-searchable-selector-search]'))`, "true")
				b.waitFor(id+" search request", `String(performance.getEntriesByType('resource').some(entry=>{
 const url=new URL(entry.name);return url.pathname==='/breadcrumb-selectors/tasks' && url.searchParams.get('current_id')===targetID;
}))`, "true")
				b.evaluate(`togglePicker();'close'`)
				const closed = `String(!document.querySelector('dialog[open]') && document.activeElement===trigger(targetID))`
				b.waitFor(id+" trigger regains focus", closed, "true")
				b.evaluate(`trigger(targetID).click();'click'`)
				b.waitFor(id+" click opens picker", `String(!!pane(targetID).querySelector('dialog[open]'))`, "true")
				b.evaluate(`togglePicker();'close'`)
				b.waitFor(id+" shortcut closes clicked picker", closed, "true")
			}
			b.evaluate(`window.other=document.body.appendChild(document.createElement('dialog'));other.showModal();togglePicker();'modal'`)
			b.waitFor("unrelated modal stays open", `String(other.open && document.querySelectorAll('dialog[open]').length===1)`, "true")
		})
	})
	t.Run("questions follow pane ownership", func(t *testing.T) {
		runComposerFocusCDP(t, chrome, server.URL+"/?project_id=sidebar", "pane-questions", func(b *composerFocusCDP) {
			b.waitFor("host ready", `String(!!window.openVibelyTaskPaneHost && !!window.openVibelyLive && !!document.getElementById('pane-host'))`, "true")
			b.evaluate(`window.subs={};window.openVibelyLive.live=(project,id,options)=>{subs[id]=options.listeners;return {close(){}}};
window.host=openVibelyTaskPaneHost.create(document.getElementById('pane-host'));
host.show({tasks:['left','right'].map(id=>({task_id:id,project_id:'project-'+id}))});'mount'`)
			b.waitFor("both panes subscribed", `String(!!subs.left && !!subs.right)`, "true")
			b.evaluate(`for(const id of ['left','right']){
 const pair=document.createElement('div');pair.dataset.executionPair='true';pair.dataset.execId=id;
 document.querySelector('[data-task-thread-view][data-task-id="'+id+'"]').append(pair);
} 'added'`)
			const cards = `String(['left','right'].every(id=>document.querySelector('[data-exec-id="'+id+'"] #chat-input-request-'+id)?.dataset.projectId==='project-'+id))`
			b.waitFor("approval and question loaded independently", cards, "true")
			b.evaluate(`document.querySelectorAll('[data-chat-input-request-id]').forEach(card=>card.remove());
subs.left.skill_dependency_approval({data:JSON.stringify({type:'skill_dependency_approval',task_id:'left',project_id:'project-left',exec_id:'left'})});
subs.right.chat_user_input_requested({data:JSON.stringify({type:'chat_user_input_requested',project_id:'project-right',exec_id:'right'})});'sent'`)
			b.waitFor("live approval and execution-only question", cards, "true")
			b.evaluate(`window.questionChecks=[];
const pending={};
for(const id of ['left','right']){
 const card=document.getElementById('chat-input-request-'+id);
 pending[id]=card.outerHTML;
 card.closest('[data-execution-pair]').dataset.execStatus=id==='left'?'running':'queued';
 card.remove();
}
openVibelyLive.taskQuestions=true;
const snapshot=openVibelyLive.taskSnapshot;
openVibelyLive.taskSnapshot=(view,mode,options,signal)=>{
 if(mode!=='questions')return snapshot(view,mode,options,signal);
 questionChecks.push([view.dataset.projectId,view.dataset.taskId,options.exec_id].join('/'));
 return Promise.resolve({html:pending[options.exec_id]});
};
window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'reconnected'`)
			if got := b.evaluate(`questionChecks.sort().join(',')`); got != "project-left/left/left,project-right/right/right" {
				t.Fatalf("unexpected reconnect question snapshots: %q", got)
			}
			b.waitFor("missed approval and question restored after reconnect", cards, "true")
		})
	})
	t.Run("queued panes use live events without periodic polls", func(t *testing.T) {
		runComposerFocusCDP(t, chrome, server.URL, "task-pane-polling", func(b *composerFocusCDP) {
			b.waitFor("host ready", `String(!!window.openVibelyTaskPaneHost && !!document.getElementById('pane-host'))`, "true")
			b.evaluate(`window.host=openVibelyTaskPaneHost.create(document.getElementById('pane-host'));
window.pair={tasks:['poll-left','poll-right'].map(id=>({task_id:id,project_id:'project-'+id}))};
window.polls=[];
document.addEventListener('htmx:beforeSend',event=>{
 const el=event.detail.elt, slot=el.closest('[data-task-pane-slot]');
 if(slot && el.matches('[data-task-thread-view],[data-workspace-role="task-detail-metrics"]')) polls.push(slot.dataset.taskPaneSlot);
});
host.show(pair);'mount'`)
			b.waitFor("both queued panes mounted", `String(document.querySelectorAll('[data-task-thread-view][data-task-status=queued]').length)`, "2")
			b.evaluate(`host.show({tasks:[pair.tasks[0]]});polls.length=0;window.nextCycle=false;setTimeout(()=>window.nextCycle=true,3200);'wait a full interval'`)
			b.waitFor("full hidden interval", `String(nextCycle)`, "true")
			if got := b.evaluate(`JSON.stringify(polls)`); got != `[]` {
				t.Fatalf("unexpected periodic requests: %s", got)
			}
			b.evaluate(`host.show(pair);'resume'`)
			b.waitFor("neither pane reinstalls a polling timer", `String(document.querySelectorAll('[data-task-thread-view][hx-trigger*="every"],[data-workspace-role="task-detail-metrics"][hx-trigger*="every"]').length)`, "0")
		})
	})
	t.Run("incomplete pane retries once and damaged pane rebuilds", func(t *testing.T) {
		runComposerFocusCDP(t, chrome, server.URL, "pane-incomplete", func(b *composerFocusCDP) {
			b.waitFor("pane host", `String(!!window.openVibelyTaskPaneHost && !!document.getElementById('pane-host'))`, "true")
			b.evaluate(`window.host=openVibelyTaskPaneHost.create(document.getElementById('pane-host'));
window.showPane=id=>host.show({tasks:[{task_id:id,project_id:'project-'+id}]});
window.requests={left:0,right:0};const realFetch=window.fetch;
window.fetch=async (url,opts)=>{
 const result=await realFetch(url,opts), u=new URL(url,location.href);
 if(!u.searchParams.has('task_pane')) return result;
 const id=u.pathname.split('/').pop();
 if(++requests[id]>(id==='left'?1:2)) return result;
 // Finish the real download before the automatic retry aborts its request.
 const html=await result.text();
 if(id==='right' && requests[id]===1) return new Response('');
 const cut=id==='left'?html.indexOf('</ov-editor>',html.indexOf('name="message"'))+'</ov-editor>'.length:html.indexOf('data-task-thread-view');
 return new Response(html.slice(0,cut));
};showPane('left');'started'`)
			b.waitFor("automatic recovery", `String(requests.left===2 && !!document.querySelector('[data-task-pane-slot=left] form:has([name=message]) button[type=submit]'))`, "true")
			b.evaluate(`showPane('right');'started'`)
			b.waitFor("bounded retry", `String(requests.right===2 && !!document.querySelector('[data-task-pane-slot=right] [role=alert]'))`, "true")
			b.click(`[data-task-pane-slot=right] button`)
			b.waitFor("manual retry", `String(requests.right===3 && !!document.querySelector('[data-task-pane-slot=right] [name=message]'))`, "true")
			b.evaluate(`document.querySelector('[data-task-pane-slot=left] [name=message]').remove();showPane('left');'return'`)
			b.waitFor("restored editor after background refresh", `String(!!document.querySelector('[data-task-pane-slot=left]:not([aria-busy]) [name=message]')?.offsetWidth)`, "true")
		})
	})
	t.Run("late thread snapshot while workspace parked", func(t *testing.T) {
		runComposerFocusCDP(t, chrome, server.URL, "pane-parked", func(b *composerFocusCDP) {
			b.waitFor("pane host", `String(!!window.openVibelyTaskPaneHost && !!document.getElementById('pane-host'))`, "true")
			b.evaluate(`window.connections={};openVibelyLive.live=(project,id,handlers)=>{connections[id]=handlers;return {close(){delete connections[id]}}};
window.host=openVibelyTaskPaneHost.create(document.getElementById('pane-host'));
window.pair={tasks:[{task_id:'left',project_id:'project-left'},{task_id:'right',project_id:'project-right'}]};host.show(pair);'mount'`)
			b.waitFor("both panes", `String(!!connections.left && !!connections.right)`, "true")
			b.evaluate(`window.rightView=()=>document.querySelector('[data-task-pane-slot=right] [data-task-thread-view]');
window.editor=rightView().querySelector('[name=message]');editor.value='keep my draft';
window.replies=[];openVibelyLive.taskSnapshot=(view,mode)=>mode==='thread'?new Promise(resolve=>replies.push(resolve)):new Promise(()=>{});
connections.right.onopen();'start'`)
			b.waitFor("pending snapshot", `String(replies.length)`, "1")
			b.evaluateAwait(`(async()=>{const view=rightView(), res=await fetch('/tasks/right/thread');window.snapshotHTML=await res.text();
host.suspend();window.parked=parkThreadContent(document.getElementById('pane-host'));replies.shift()({html:snapshotHTML});await view._threadRequest;
parked.restore();host.show(pair);return 'restored'})()`)
			if got := b.evaluate(`String(editor.isConnected && rightView().contains(editor) && editor.value==='keep my draft')`); got != "true" {
				t.Fatal("late snapshot removed the retained editor")
			}
			b.evaluate(`connections.right.onopen();'connected'`)
			b.waitFor("fresh snapshot", `String(replies.length)`, "1")
			b.evaluate(`replies.shift()({html:snapshotHTML});'answered'`)
			b.waitFor("new answer with original editor", `String(rightView().innerText.includes('Updated answer') && rightView().contains(editor) && editor.value==='keep my draft')`, "true")
		})
	})
	t.Run("connection isolation", func(t *testing.T) {
		runComposerFocusCDP(t, chrome, server.URL, "task-pane-connections", func(b *composerFocusCDP) {
			b.waitFor("pane host loaded", `String(!!window.openVibelyTaskPaneHost && !!document.getElementById('pane-host'))`, "true")
			b.evaluate(`window.connections={};
openVibelyLive.live=(project,id,handlers)=>{connections[id]=handlers;return {close(){delete connections[id]}}};
window.host=openVibelyTaskPaneHost.create(document.getElementById('pane-host'));
window.pair={tasks:[{task_id:'left',project_id:'project-left'},{task_id:'right',project_id:'project-right'}]};
host.show(pair);'mount'`)
			b.waitFor("both subscriptions", `String(!!connections.left && !!connections.right)`, "true")
			b.evaluate(`window.refreshes=new Set();window.reconcileTaskThreadState=id=>refreshes.add(id);
window.addEventListener('sse-live-connected',()=>refreshes.add('global'));
connections.right.onopen();'right connected'`)
			b.waitFor("only right reconciles", `JSON.stringify([...refreshes])`, `["right"]`)
			b.evaluate(`host.show({tasks:[pair.tasks[0]]});host.show({tasks:[pair.tasks[1]]});
refreshes.clear();connections.right.onopen();'resume right'`)
			b.waitFor("cached left pane stays idle", `JSON.stringify([...refreshes])`, `["right"]`)
			b.evaluate(`host.show(pair);refreshes.clear();window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'socket reconnect'`)
			b.waitFor("real reconnect still reaches both", `JSON.stringify([...refreshes].sort())`, `["global","left","right"]`)
		})
	})
	runComposerFocusCDP(t, chrome, server.URL, "full-task-workspace-panes", func(b *composerFocusCDP) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1800, "height": 1000, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("pane host loaded", `String(typeof window.openVibelyTaskPaneHost?.create === 'function' && !!document.getElementById('pane-host'))`, "true")
		b.evaluate(`window.sharedToggle=()=>document.querySelector('[data-task-group-toggle]:not([hidden])');'toggle helper'`)
		// Hold the initially selected pane's HTTP response while the other pane
		// becomes interactive. Completing the request must respect later intent.
		for _, action := range []string{"unchanged", "composer", "toggle"} {
			// Each delayed-load case needs a cold pane, even after the prior host was destroyed.
			b.evaluate(`openVibelyThreadCache.pages.clear();'cold'`)
			b.evaluate(`localStorage.removeItem('task-inspector-open-left');localStorage.removeItem('task-inspector-open-right');window.originalFetch=window.fetch;window.leftResponseReady=false;window.leftGate=new Promise(resolve=>window.releaseLeft=resolve);window.fetch=async function(input,options){const response=await originalFetch(input,options);if(new URL(input,location.href).pathname==='/tasks/left'){leftResponseReady=true;await leftGate;}return response;};window.loadingHost=openVibelyTaskPaneHost.create(document.getElementById('pane-host'));loadingHost.show({id:'delayed-pair',tasks:[{task_id:'left',project_id:'project-left'},{task_id:'right',project_id:'project-right'}],focused_task_id:'left'},{left:'details',right:'chat'});
window.initialToggleTop=sharedToggle().getBoundingClientRect().top;
window.initialDividerOpacity=getComputedStyle(document.querySelector('[data-task-split-divider]'),'::after').opacity;'loading'`)
			if got := b.evaluate(`initialDividerOpacity`); got != "0" {
				t.Fatalf("divider opacity before either pane loads = %s, want 0", got)
			}
			b.waitFor("right ready while left response held", `String(leftResponseReady && !!document.querySelector('[data-task-id=right][data-task-workspace-root]') && !document.querySelector('[data-task-id=left][data-task-workspace-root]'))`, "true")
			if delta := b.evaluate(`String(sharedToggle().getBoundingClientRect().top-initialToggleTop)`); delta != "0" {
				t.Fatalf("Details toggle moved %spx when the first split header loaded", delta)
			}
			b.evaluate(`window.readyRight=document.querySelector('[data-task-id=right][data-task-workspace-root]');'ready'`)
			if got := b.evaluate(`String((()=>{
 const slot=document.querySelector('[data-task-pane-slot=left]'), loader=slot.querySelector('[role=status]');
 if(!loader || slot.textContent.trim() || readyRight.closest('[aria-busy=true]')) return false;
 const style=getComputedStyle(loader), ring=getComputedStyle(loader,'::after');
 return loader.offsetHeight===slot.clientHeight && style.justifyContent==='center' && style.alignItems==='center' &&
  ring.width==='20px' && ring.height==='20px' && ring.animationName==='ov-page-spin';
})())`); got != "true" {
				t.Fatal("expected only the loading pane to show the centered page spinner")
			}
			switch action {
			case "composer":
				b.evaluate(`taskPaneElement(readyRight,'task-message-input').dispatchEvent(new PointerEvent('pointerdown',{bubbles:true}));taskPaneElement(readyRight,'task-message-input').focus();'selected right'`)
			case "toggle":
				b.evaluate(`sharedToggle().click();'opened right'`)
			}
			if action != "unchanged" {
				b.waitFor("right title before releasing left", `document.title`, "right - OpenVibely")
			}
			b.evaluate(`releaseLeft();'released'`)
			b.waitFor("delayed left finished", `String(!!document.querySelector('[data-task-id=left][data-task-workspace-root]') && !document.querySelector('[data-task-pane-slot=left]').hasAttribute('aria-busy'))`, "true")
			if action == "unchanged" {
				b.waitFor("initial title follows delayed selection", `document.title`, "left - OpenVibely")
				b.waitFor("initial selection restores when user has not switched", `String(openVibelyTaskWorkspaces.current()===taskWorkspaceFor(document.querySelector('[data-task-id=left][data-task-workspace-root]')) && !taskPaneElement(document.querySelector('[data-task-id=left][data-task-workspace-root]'),'task-details-panel').hidden)`, "true")
			} else {
				b.waitFor("late response preserves right title "+action, `document.title`, "right - OpenVibely")
				b.waitFor("late response preserves selected right task "+action, `String(openVibelyTaskWorkspaces.current()===taskWorkspaceFor(readyRight) && taskPaneElement(document.querySelector('[data-task-id=left][data-task-workspace-root]'),'task-details-panel').hidden)`, "true")
				if action == "composer" {
					b.waitFor("typing focus and closed panel preserved", `String(document.activeElement===taskPaneElement(readyRight,'task-message-input') && taskPaneElement(readyRight,'task-details-panel').hidden)`, "true")
				} else {
					b.waitFor("right inspector stays open", `String(!taskPaneElement(readyRight,'task-details-panel').hidden)`, "true")
				}
			}
			b.evaluate(`window.fetch=originalFetch;loadingHost.destroy();localStorage.removeItem('task-inspector-open-left');localStorage.removeItem('task-inspector-open-right');'cleaned'`)
		}
		b.evaluate(`window.host=window.openVibelyTaskPaneHost.create(document.getElementById('pane-host'));window.pair={kind:'split',tasks:[{task_id:'left',project_id:'project-left'},{task_id:'right',project_id:'project-right'}],focused_task_id:'right'};host.show(pair);'loading'`)
		b.waitFor("both real workspaces register", `String(document.querySelectorAll('[data-task-pane][data-task-workspace-root]').length===2)`, "true")
		b.evaluate(`window.left=document.querySelector('[data-task-pane][data-task-id=left]');window.right=document.querySelector('[data-task-pane][data-task-id=right]');window.control=(root,role)=>window.taskPaneElement(root,role);'ready'`)
		b.waitFor("split rejects a second copy of the same task", `String(host.show({...pair,tasks:[pair.tasks[0],pair.tasks[0]]})===false && left.isConnected && right.isConnected)`, "true")
		b.waitFor("both independent transcript runtimes initialize", `String(!!document.getElementById('task-thread-runtime-left')?._transcript && !!document.getElementById('task-thread-runtime-right')?._transcript)`, "true")
		b.evaluate(`window.draftBoxes=[left,right].map(pane=>control(pane,'task-message-input'));
for (const box of draftBoxes) {box.value='first line\nsecond line';box.dispatchEvent(new Event('input',{bubbles:true}));}
window.draftHeights=draftBoxes.map(box=>box.clientHeight);
right.querySelector('[data-task-change-activity]').hidden=false;'show right summary'`)
		b.waitFor("right summary leaves both draft lines visible without resizing left", `String(draftBoxes[1].clientHeight<draftHeights[1] && draftBoxes[1].scrollHeight<=draftBoxes[1].clientHeight+1 && draftBoxes[0].clientHeight===draftHeights[0])`, "true")
		b.evaluate(`right.querySelector('[data-task-change-activity]').hidden=true;'hide right summary'`)
		b.waitFor("hiding summary restores draft height", `String(draftBoxes.every((box,i)=>box.clientHeight===draftHeights[i] && box.value==='first line\nsecond line'))`, "true")
		b.evaluate(`for(const box of draftBoxes){box.value='';box.dispatchEvent(new Event('input',{bubbles:true}));} 'clear drafts'`)
		b.evaluate(`for (const pane of [left,right]) control(pane,'tab-changes').classList.remove('hidden');
            window.dispatchEvent(new CustomEvent('task-merged',{detail:{task_id:'left',merge:{method:'ff',target_branch:'main',files:1,insertions:2,deletions:0}}}));'merged left'`)
		b.waitFor("merge refreshes only the merged task's visible diff", `JSON.stringify([left,right].map(pane=>control(pane,'changes-content')._diffRefreshState?.started || 0))`, "[1,0]")
		b.evaluate(`for (const pane of [left,right]) control(pane,'tab-changes').classList.add('hidden');'back to chat'`)
		b.evaluate(`control(left,'task-message-input').dispatchEvent(new PointerEvent('pointerdown',{bubbles:true}));control(left,'task-message-input').focus();'left selected'`)
		checkTogglePosition := func() {
			t.Helper()
			if got := b.evaluate(`JSON.stringify((()=>{
 const header=right.querySelector('[data-page-header]').getBoundingClientRect();
 const button=sharedToggle().getBoundingClientRect();
 return [Math.round(button.right-header.right),Math.round((button.top+button.bottom-header.top-header.bottom)/2)];
})())`); got != "[0,0]" {
				t.Fatalf("split details toggle offset from header right edge and vertical center = %s", got)
			}
		}
		checkTogglePosition()
		b.click(`[data-task-group-toggle]:not([hidden])`)
		b.waitFor("only right toggle controls the focused left inspector", `JSON.stringify([control(left,'task-details-opener').hidden && control(right,'task-details-opener').hidden, !sharedToggle().hidden, sharedToggle().getAttribute('aria-controls')===control(left,'task-details-panel').id, sharedToggle().getAttribute('aria-expanded')==='true', openVibelyTaskWorkspaces.current()===openVibelyTaskWorkspaces.get(left)])`, "[true,true,true,true,true]")
		b.waitFor("left inspector opens", `String(!control(left,'task-details-panel').hidden && control(right,'task-details-panel').hidden)`, "true")
		b.waitFor("shared inspector reserves space after both equal panes", `String(Math.abs(left.getBoundingClientRect().width-right.getBoundingClientRect().width)<2 && right.getBoundingClientRect().right<=control(left,'task-details-panel').getBoundingClientRect().left && control(left,'task-details-panel').dataset.overlay==='false')`, "true")
		checkTogglePosition()
		b.evaluate(`control(left,'task-panel-divider').dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowLeft',bubbles:true}));'resized'`)
		b.waitFor("shared inspector resizes", `String(control(left,'task-panel-divider').getAttribute('aria-valuenow')==='440')`, "true")
		b.evaluate(`control(right,'task-message-input').dispatchEvent(new PointerEvent('pointerdown',{bubbles:true}));control(right,'task-message-input').focus();'right switched'`)
		b.waitFor("focus switches the inspector without closing it", `JSON.stringify([control(left,'task-details-panel').hidden, !control(right,'task-details-panel').hidden, openVibelyTaskWorkspaces.current()===openVibelyTaskWorkspaces.get(right)])`, "[true,true,true]")
		b.waitFor("switching task keeps the shared panel width", `String(control(right,'task-panel-divider').getAttribute('aria-valuenow')==='440')`, "true")
		b.evaluate(`sharedToggle().click();control(left,'task-message-input').focus();'closed'`)
		b.waitFor("focus respects closed inspector", `String(control(left,'task-details-panel').hidden && control(right,'task-details-panel').hidden)`, "true")
		b.evaluate(`control(left,'task-message-input').value='left draft';control(right,'task-message-input').value='right draft';control(right,'task-message-input').focus();sharedToggle().click();right.querySelector('[data-tab=schedules]').click();'schedules'`)
		b.waitFor("inspector navigation stays within its owner", `String(!control(right,'tab-schedules').classList.contains('hidden') && control(left,'task-message-input').value==='left draft' && control(right,'task-message-input').value==='right draft')`, "true")
		b.evaluate(`window.originalLeft=left;window.splitHandle=document.querySelector('[data-task-split-divider]');
splitHandle.dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowLeft'}));
host.show({tasks:[pair.tasks[1]]});window.singleWithoutDivider=!splitHandle.isConnected;host.show(pair);'restored'`)
		b.waitFor("split divider uses crisp 1px core and 6px faded halo", `(() => {
			const line = getComputedStyle(splitHandle, '::after');
			const halo = getComputedStyle(splitHandle, '::before');
			return String(line.width === '1px' && halo.width === '6px' && line.maskImage.includes('18%') && line.maskImage.includes('82%') && halo.maskImage === line.maskImage);
		})()`, "true")
		b.waitFor("only the pair restores its resized divider", `String(singleWithoutDivider && splitHandle.isConnected && splitHandle.getAttribute('aria-valuenow')==='45' && left.offsetWidth<right.offsetWidth)`, "true")
		b.evaluate(`splitHandle.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter'}));'reset split'`)
		b.waitFor("selection restores the mounted draft without reloading", `String(document.querySelector('[data-task-pane][data-task-id=left]')===originalLeft && control(left,'task-message-input').value==='left draft')`, "true")
		b.evaluate(`host.show({tasks:[pair.tasks[0]]});if(control(left,'task-details-panel').hidden)control(left,'task-details-opener').click();'left preference'`)
		b.waitFor("single task toggle persists its own preference", `String(localStorage.getItem('task-inspector-open-left')==='true' && !control(left,'task-details-panel').hidden)`, "true")
		b.evaluate(`host.show({tasks:[pair.tasks[1]]});if(control(right,'task-details-panel').hidden)control(right,'task-details-opener').click();control(right,'task-details-opener').click();'right closed'`)
		b.waitFor("second task has an independent closed preference", `String(localStorage.getItem('task-inspector-open-right')==='false' && localStorage.getItem('task-inspector-open-left')==='true' && control(right,'task-details-panel').hidden)`, "true")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 600, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.evaluate(`host.show({tasks:[pair.tasks[0]]});'narrow left'`)
		b.waitFor("saved open inspector overlays narrow task", `String(!control(left,'task-details-panel').hidden && control(left,'task-details-panel').dataset.overlay==='true' && right.closest('[data-task-pane-slot]').inert)`, "true")
		b.evaluate(`host.show({tasks:[pair.tasks[1]]});control(right,'task-message-input').focus();'narrow right'`)
		b.waitFor("switch clears interaction block and restores closed preference", `String(control(left,'task-details-panel').hidden && control(right,'task-details-panel').hidden && !right.closest('[inert]') && !control(right,'task-message-input').closest('[inert]') && document.activeElement===control(right,'task-message-input'))`, "true")
		b.evaluate(`host.show({tasks:[pair.tasks[0]]});'return left'`)
		b.waitFor("return restores first task's open panel", `String(!control(left,'task-details-panel').hidden && control(right,'task-details-panel').hidden)`, "true")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1800, "height": 1000, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.evaluate(`host.show({...pair,focused_task_id:'left'});'pair shown'`)
		b.waitFor("pair inspector docks after widening", `String(control(left,'task-details-panel').dataset.overlay==='false' && !right.closest('[inert]'))`, "true")
		b.evaluate(`control(right,'task-message-input').dispatchEvent(new PointerEvent('pointerdown',{bubbles:true}));control(right,'task-message-input').focus();'pair focus'`)
		b.waitFor("split follows focus without overwriting task preferences", `String(control(left,'task-details-panel').hidden && !control(right,'task-details-panel').hidden && localStorage.getItem('task-inspector-open-left')==='true' && localStorage.getItem('task-inspector-open-right')==='false')`, "true")
		b.evaluate(`host.show({tasks:[pair.tasks[1]]});'leave split'`)
		b.waitFor("leaving split restores right task's saved closed state", `String(control(right,'task-details-panel').hidden)`, "true")
		b.evaluate(`host.show({...pair,focused_task_id:'left'});'left panel in split'`)
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 900, "height": 1000, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.evaluate(`window.dockedSplit=(owner)=>{
 const panel=control(owner,'task-details-panel');
 return !panel.hidden && panel.dataset.overlay==='false' && !sharedToggle().closest('[inert]') &&
  [left,right].every(root=>!control(root,'task-message-input').closest('[inert]') && root.getBoundingClientRect().width>0 && root.getBoundingClientRect().right<=panel.getBoundingClientRect().left+1) &&
  openVibelyTaskWorkspaces.current()===openVibelyTaskWorkspaces.get(owner);
};'check split'`)
		b.waitFor("narrow split keeps both conversations beside the panel", `String(dockedSplit(left))`, "true")
		b.evaluate(`host.show({...pair,focused_task_id:'right'});'select right from list'`)
		b.waitFor("selection transfers the open panel to the right", `String(dockedSplit(right) && control(left,'task-details-panel').hidden)`, "true")
		b.evaluate(`control(left,'task-message-input').focus();'focus left'`)
		b.waitFor("left composer stays interactive", `String(dockedSplit(left) && document.activeElement===control(left,'task-message-input'))`, "true")
		b.click(`[data-task-group-toggle]:not([hidden])`)
		b.waitFor("shared toggle closes left panel", `String(control(left,'task-details-panel').hidden && sharedToggle().getAttribute('aria-expanded')==='false')`, "true")
		b.evaluate(`sharedToggle().click();document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));'escape left panel'`)
		b.waitFor("Escape returns focus to shared toggle", `String(control(left,'task-details-panel').hidden && document.activeElement===sharedToggle())`, "true")
		b.evaluate(`host.show({...pair,focused_task_id:'right'});sharedToggle().click();'open right panel'`)
		b.waitFor("right panel docks before swap", `String(dockedSplit(right))`, "true")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 600, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.evaluate(`host.show({...pair,tasks:[...pair.tasks].reverse(),focused_task_id:'right'});'swap with panel open'`)
		b.waitFor("swap keeps panel beside both conversations", `String(dockedSplit(right) && control(left,'task-details-opener').hidden && control(right,'task-details-opener').hidden && !sharedToggle().hidden)`, "true")
		b.click(`[data-task-group-toggle]:not([hidden])`)
		b.waitFor("shared toggle closes panel after swap", `String(control(right,'task-details-panel').hidden)`, "true")
		b.click(`[data-task-group-toggle]:not([hidden])`)
		b.evaluate(`host.show({...pair,focused_task_id:'right'});'swap back with panel open'`)
		b.waitFor("swap back keeps shared toggle usable", `String(dockedSplit(right) && !sharedToggle().hidden)`, "true")
		b.click(`[data-task-group-toggle]:not([hidden])`)
		b.waitFor("closing after reverse swap releases both conversations", `String(control(right,'task-details-panel').hidden && !control(left,'task-message-input').closest('[inert]') && !control(right,'task-message-input').closest('[inert]'))`, "true")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 900, "height": 1000, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.evaluate(`localStorage.setItem('task-inspector-open-left','true');host.show({tasks:[pair.tasks[1]]});'restore single'`)
		b.waitFor("single view keeps its toggle", `String(!control(right,'task-details-opener').hidden && control(right,'task-details-opener').getAttribute('aria-controls')===control(right,'task-details-panel').id)`, "true")
		b.evaluate(`window.realFetch=window.fetch;window.failRight=true;window.fetch=(input,options)=>new URL(input,location.href).pathname==='/tasks/retry-right'&&failRight?Promise.reject(new Error('server unavailable')):realFetch(input,options);host.show({id:'failed-right',tasks:[pair.tasks[0],{task_id:'retry-right',project_id:'project-retry-right'}],focused_task_id:'left'});'right load fails'`)
		b.waitFor("right failure retains layout toggle", `String(!!document.querySelector('[data-task-pane-slot=retry-right] [role=alert]') && !!sharedToggle() && !sharedToggle().disabled && !sharedToggle().closest('[data-task-pane-slot]') && control(left,'task-details-opener').hidden)`, "true")
		b.evaluate(`window.persistentToggle=sharedToggle();if(!control(left,'task-details-panel').hidden)sharedToggle().click();'close before test'`)
		b.click(`[data-task-group-toggle]:not([hidden])`)
		b.waitFor("layout toggle opens loaded left task despite failed right", `String(!control(left,'task-details-panel').hidden && sharedToggle().getAttribute('aria-controls')===control(left,'task-details-panel').id)`, "true")
		b.click(`[data-task-group-toggle]:not([hidden])`)
		b.evaluate(`failRight=false;document.querySelector('[data-task-pane-slot=retry-right] button').click();'retry right'`)
		b.waitFor("retry loads right without replacing layout toggle", `String(!!document.querySelector('[data-task-pane][data-task-id=retry-right][data-task-workspace-root]') && sharedToggle()===persistentToggle)`, "true")
		b.evaluate(`window.retried=document.querySelector('[data-task-pane][data-task-id=retry-right]');control(retried,'task-message-input').dispatchEvent(new PointerEvent('pointerdown',{bubbles:true}));'select retried task'`)
		b.click(`[data-task-group-toggle]:not([hidden])`)
		b.waitFor("same toggle follows retried right task", `String(!control(retried,'task-details-panel').hidden && control(left,'task-details-panel').hidden && sharedToggle().getAttribute('aria-controls')===control(retried,'task-details-panel').id)`, "true")
		b.evaluate(`window.fetch=realFetch;localStorage.setItem('task-inspector-open-left','true');'restore fetch and preference'`)
		b.evaluate(`host.show({tasks:[{task_id:'wrong',project_id:'project-wrong'}]});'wrong owner'`)
		b.waitFor("owner mismatch never executes another task's runtime", `String(!!document.querySelector('[data-task-pane-slot=wrong] [role=alert]') && !document.getElementById('task-thread-runtime-wrong') && !document.querySelector('[data-task-pane][data-task-id=wrong]'))`, "true")
		b.evaluate(`host.show({tasks:[pair.tasks[1]]});host.retain(['right']);'closed left'`)
		b.waitFor("closing left parks its workspace", `String(!!left.closest('[data-retained-thread]') && !!window.openVibelyTaskWorkspaces.get(left))`, "true")
		b.evaluate(`host.clearInactive();'evict unpinned panes'`)
		b.waitFor("evicting left releases only its runtime", `String(!left.isConnected && !window.openVibelyTaskWorkspaces.get(left) && !!window.openVibelyTaskWorkspaces.get(right) && !!document.getElementById('task-thread-runtime-right')?._transcript && control(right,'task-message-input').value==='right draft')`, "true")
		b.evaluate(`htmx.swap(document.getElementById('main-content'),'<p>Another page</p>',{swapStyle:'innerHTML',settleDelay:0});'navigated'`)
		b.waitFor("navigation releases both controllers", `String(!window.openVibelyTaskWorkspaces.get(right) && !document.querySelector('[data-task-pane]'))`, "true")
		b.reload()
		b.waitFor("fresh page host loaded", `String(typeof window.openVibelyTaskPaneHost?.create === 'function' && !!document.getElementById('pane-host'))`, "true")
		b.evaluate(`window.host=window.openVibelyTaskPaneHost.create(document.getElementById('pane-host'));host.show({tasks:[{task_id:'right',project_id:'project-right'}]});'reload closed task'`)
		b.waitFor("reload restores closed task preference", `String(!!document.querySelector('[data-task-pane][data-task-id=right][data-task-workspace-root]') && window.taskPaneElement(document.querySelector('[data-task-pane][data-task-id=right]'),'task-details-panel').hidden)`, "true")
		b.evaluate(`host.show({tasks:[{task_id:'left',project_id:'project-left'}]});'reload open task'`)
		b.waitFor("reload restores open task preference", `String(!!document.querySelector('[data-task-pane][data-task-id=left][data-task-workspace-root]') && !window.taskPaneElement(document.querySelector('[data-task-pane][data-task-id=left]'),'task-details-panel').hidden)`, "true")

	})
}
