package handler

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
)

func TestBrowserFunctional_TaskLifecycleNavigationInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping browser regression in short mode")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome/Chromium executable not found")
	}
	t.Run("http", func(t *testing.T) { testTaskLifecycleNavigation(t, chrome, nil) })
	t.Run("live", func(t *testing.T) { testTaskLifecycleNavigation(t, chrome, events.NewBroadcaster()) })
	t.Run("archive-live-changes", func(t *testing.T) { testArchiveLiveChanges(t, chrome) })
}

func testTaskLifecycleNavigation(t *testing.T, chrome string, b *events.Broadcaster) {
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b})
	h, e := env.Handler, env.Echo
	project := createProject(t, h, "Lifecycle navigation")
	active := createTask(t, h, project.ID, "Current document")
	completed := func(task *models.Task) {
		task.Category = models.CategoryCompleted
		task.Status = models.StatusCompleted
	}
	match := createTask(t, h, project.ID, "Orchid notes", completed)
	other := createTask(t, h, project.ID, "Daisy notes", completed)
	trashed := createTask(t, h, project.ID, "Orchid draft", completed)
	postTaskLifecycle(t, e, match, "archive")
	postTaskLifecycle(t, e, other, "archive")
	postTaskLifecycle(t, e, trashed, "trash")
	busy := createTask(t, h, project.ID, "Busy draft", completed)
	postTaskLifecycle(t, e, busy, "trash")
	release, ok := h.reserveTaskDeletion(busy.ID)
	if !ok {
		t.Fatal("could not reserve busy task")
	}
	defer release()
	runner := fmt.Sprintf(`<script>
window.addEventListener('DOMContentLoaded', async () => {
 const active=%q, match=%q, other=%q, trashed=%q;
 const requests=[];
 document.addEventListener('htmx:afterRequest',e=>requests.push([e.detail.requestConfig.path,e.detail.xhr.status,e.detail.xhr.status>=400?e.detail.xhr.responseText.slice(0,200):'']));
 window.addEventListener('error',event=>requests.push(event.message));
 const query=selector=>document.querySelector(selector);
 const inSidebar=id=>query('#task-list-panel [data-task-list-row="'+id+'"]');
 const group=name=>query('#task-list-panel [data-task-list-group="'+name+'"]');
 const card=id=>query('#kanban-board #task-'+id);
 const archive=selector=>query('#main-content [data-task-archive] '+selector);
 const row=id=>archive('tr[data-id="'+id+'"]');
 const visible=element=>!!element?.getClientRects().length;
 const check=(ok,label)=>{if(!ok)throw Error(label)};
 const search=(input,text)=>{input.value=text;input.dispatchEvent(new Event('input',{bubbles:true}))};
 const until=async(test,label)=>{
   for(let n=0;n<250;n++) { if(test())return; await new Promise(resolve=>setTimeout(resolve,20)) }
   throw Error('Timed out waiting for '+label)
 };
 const report=body=>fetch('/browser-result',{method:'POST',body});
 try {
   await until(()=>inSidebar(active)&&card(active),'board and sidebar');
   check(!card(match)&&!card(other)&&!card(trashed),'hidden tasks on board');
   check(!group('Archive')&&!group('Pinned')&&!inSidebar(trashed),'initial sidebar state');
   query('#task-list-search-toggle').click();
   search(query('#task-list-search-input'),'oRcHiD');
   await until(()=>!visible(inSidebar(active)),'sidebar search');
   check(!group('Archive')&&!inSidebar(match),'sidebar search exposed an archived task');
   check(!visible(inSidebar(other))&&!inSidebar(trashed),'sidebar search returned unrelated tasks');
   query('#task-list-search-clear').click();
   await until(()=>!group('Archive')&&visible(inSidebar(active)),'sidebar collapse after search');
   inSidebar(active).dispatchEvent(new MouseEvent('mouseover',{bubbles:true}));
   const star=()=>query('.task-list-hovercard button[data-toggle-pin]');
   await until(()=>visible(star()),'preview pin control');
   const preview=star().closest('.task-list-hovercard');
   check(Math.abs(preview.getBoundingClientRect().left-query('#task-list-panel').getBoundingClientRect().right)<1,'preview alignment');
   check(getComputedStyle(preview).pointerEvents!=='none','preview does not accept pointer events');
   star().click();
   await until(()=>group('Pinned')?.open&&group('Pinned').contains(inSidebar(active)),'pinning from preview');
   check(document.querySelectorAll('[data-task-list-row="'+active+'"]').length===1,'duplicate pinned row');
   check(visible(card(active)),'pinned task disappeared from board');
   const board=query('[data-tasks-view]');
   const live=!!window.openVibelyTasks?.sequence;
   // A late pin refresh could otherwise mask a missing restore invalidation.
   if(!window.openVibelyTasks?.enabled)await until(()=>requests.some(([path,status])=>path.includes('refresh_source=sse')&&status===200),'pin board refresh');
   let htmlRows;
   const state=window.openVibelyTasks;
   const connection=Object.getOwnPropertyDescriptor(state,'connected');
   document.addEventListener('htmx:beforeSwap',e=>{
     if(htmlRows!==undefined || !e.detail.requestConfig.path.startsWith('/tasks/archive?'))return;
     htmlRows=e.detail.xhr.responseText.includes(match);
     // Simulate losing the socket after the request opted into a rowless response.
     if(live) Object.defineProperty(state,'connected',{value:false,configurable:true});
   });
   board.querySelector('a[aria-label="Archive"]').click();
   check(!query('#main-content[data-page-loading]'),'board hidden by spinner');
   await until(()=>visible(row(match))&&visible(row(other)),'archive shortcut');
   check(!visible(row(trashed))&&!visible(row(active)),'archive showed another location');
   await until(()=>!query('#main-content.htmx-settling'),'archive controls ready');
   check(board.isConnected&&!visible(board),'board was not retained');
   check(htmlRows===!live,'unexpected Archive row source');
   const originalShell=query('[data-archive-shell]');
   const tabRequests=()=>requests.filter(([path])=>path.startsWith('/tasks/archive?')).length;
   const checkMenu=id=>{
     const records=archive('.archive-records'), more=row(id).querySelector('[data-more]');
     const rightEdge=records.getBoundingClientRect().left+records.clientWidth;
     check(rightEdge-more.getBoundingClientRect().right>=16,'row menu overlaps overlay scrollbar');
     more.click();
     const menu=archive('#archive-menu');
     check(visible(menu)&&menu.offsetWidth<185,'menu should fit its actions');
     for(const button of menu.querySelectorAll('button')) check(button.offsetWidth===button.parentElement.clientWidth,'menu action width');
     menu.hidePopover();
   };
   checkMenu(match);
   const filters=archive('[data-filters]'),panel=archive('#archive-filters'),dateFilter=archive('#archive-date');
   filters.click();
   check(!visible(archive('[data-reset-filters]')),'clear hidden without filters');
   dateFilter.focus();
   dateFilter.value='-30';
   dateFilter.dispatchEvent(new Event('change',{bubbles:true}));
   check(visible(panel)&&visible(archive('[data-reset-filters]'))&&!visible(row(match)),'filter selection');
   archive('.archive-library').click();
   check(!visible(panel)&&dateFilter.value==='-30'&&!visible(row(match)),'outside click closes filters and keeps selection');
   filters.click();
   archive('[data-reset-filters]').click();
   check(!visible(panel)&&visible(row(match)),'reset filters');
   const beforeTabs=tabRequests();
   archive('[data-view="Trash"]').click();
   check(visible(row(trashed))&&location.search.includes('view=trash'),'instant Trash switch');
   if(live) Object.defineProperty(state,'connected',connection);
   checkMenu(trashed);
   const expires=archive('#archive-expires'), emptyTrash=archive('[data-act=purge]');
   archive('[data-filters]').click();
   check(!visible(archive('[data-reset-filters]')),'clear hidden in Trash');
   expires.value='1';
   expires.dispatchEvent(new Event('change',{bubbles:true}));
   check(!visible(row(trashed))&&emptyTrash.disabled,'filtered Trash cannot be emptied');
   archive('[data-reset-filters]').click();
   check(visible(row(trashed))&&!emptyTrash.disabled,'reset Trash filters');
   history.back();
   await until(()=>visible(row(match))&&!location.search.includes('view=trash'),'back to Archive');
   history.forward();
   await until(()=>visible(row(trashed)),'forward to Trash');
   archive('[data-view="Archive"]').click();
   check(visible(row(match))&&tabRequests()===beforeTabs,'local Archive switch');
   const byTitle=archive('[data-sort="task"]');
   byTitle.click();
   check(archive('tbody tr')===row(other),'ascending title order');
   byTitle.click();
   check(archive('tbody tr')===row(match),'descending title order');
   archive('[data-kanban-search-toggle]').click();
   search(archive('[data-kanban-search-input]'),'Orchid');
   await until(()=>visible(row(match))&&!visible(row(other)),'archive search');
   row(match).querySelector('[data-check]').click();
   await until(()=>visible(archive('[data-act="restore"]')),'selection controls');
   archive('[data-act="restore"]').click();
   // Detach the submitting form before the Restore response arrives.
   archive('[data-view="Trash"]').click();
   check(visible(row(trashed)),'trash navigation');
   await until(()=>group('Completed')?.contains(inSidebar(match))&&card(match),'restore in sidebar and retained board');
   await until(()=>archive('[data-view="Archive"] span')?.textContent==='1','updated archive count in Trash');
   check(!visible(row(match))&&!visible(row(other)),'trash showed another location');
   await until(()=>!query('#main-content.htmx-settling'),'trash controls ready');
   archive('[data-check=all]').click();
   archive('[data-act=purge]').click();
   check(visible(archive('dialog[open] [data-confirm-purge]'))&&visible(row(trashed)),'confirmation before purge');
   archive('[data-confirm-purge]').click();
   archive('[data-view=Archive]').click();
   if(window.openVibelyTasks?.enabled) {
     check(archive('[data-kanban-search-input]').value==='Orchid'&&!visible(row(other)),'restore lost search');
     search(archive('[data-kanban-search-input]'),'');
   }
   check(visible(row(other)),'return to Archive before purge response');
   await until(()=>document.body.innerText.includes('1 task permanently deleted. 1 task could not be deleted.'),'partial deletion toast');
   await until(()=>archive('[data-view=Trash] span')?.textContent==='1','updated Trash count');
   archive('[data-view=Trash]').click();
   check(!row(trashed)&&archive('tbody').textContent.includes('Busy draft'),'only busy task remains');
   if(window.openVibelyTasks?.enabled) {
     check(tabRequests()===beforeTabs && originalShell.isConnected,'live changes fetched Archive HTML');
     check(!window.openVibelyTasks.tasks.has(trashed),'purged task retained');
   }
   query('[data-nav-base="/tasks"]').click();
   await until(()=>visible(card(match))&&visible(card(active)),'restored task on board');
   check(board===query('[data-tasks-view]'),'board replaced on return');
   check(sessionStorage.getItem('htmx-current-path-for-history')===location.pathname+location.search,'stale archive history key');
   check(!card(other)&&!card(trashed),'board after restore');
   query('#rail-more').click();
   const shortcut=query('#rail-overflow [data-nav-base="/tasks/archive"]');
   check(visible(shortcut)&&shortcut.href===board.querySelector('a[aria-label="Archive"]').href,'project archive link in More');
   shortcut.click();
   await until(()=>visible(row(other))&&!visible(query('#rail-overflow')),'open Archive from More');
   check(!location.search.includes('view=trash'),'More opened Trash instead of Archive');
   await report('pass');
 } catch(error) {
   await report(String(error)+' at '+location.href+' '+JSON.stringify(requests)+'\n'+document.body.innerText.slice(0,1500));
 }
});
</script>`, active.ID, match.ID, other.ID, trashed.ID)
	app := http.Handler(e)
	if b == nil {
		app = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/events/ws" {
				http.Error(w, "offline", http.StatusServiceUnavailable)
				return
			}
			e.ServeHTTP(w, r)
		})
	}
	runLiveBoardBrowser(t, chrome, app, project.ID, runner)
}

func TestBrowserFunctional_TaskDetailCategoryPickerInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b})
	for _, scheduled := range []bool{false, true} {
		t.Run(fmt.Sprintf("schedule=%t", scheduled), func(t *testing.T) {
			task := createTask(t, env.Handler, "default", t.Name(), func(tk *models.Task) { tk.Category = models.CategoryBacklog })
			if scheduled {
				createSchedule(t, env.Handler, task.ID, time.Now().Add(time.Hour), func(s *models.Schedule) { s.Enabled = false })
			}
			runner := fmt.Sprintf(`<script>window.addEventListener('load',async()=>{
 const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout '+fn)};
 const row=document.querySelector('[data-detail-property="category"]');
 const id=document.getElementById('task-detail-content').dataset.taskId;
 const entry=()=>window.openVibelyTasks.tasks.get(id);
 const choose=value=>{
 row.click();
 const menu=document.querySelector('[data-options=category]');
 const values=Array.from(menu.querySelectorAll('[data-value]'),option=>option.dataset.value).join(' ');
 if(values!==(%t?'scheduled archive trash':'active backlog completed archive trash'))throw Error('unexpected options '+values);
 menu.querySelector('[data-value="'+value+'"]').click();
 if(row.dataset.value!==value)throw Error('did not select '+value);
 };
 let result='pass';
 try {
 await wait(()=>window._sidebarSSE?.taskQueue && entry());
 choose('archive'); await wait(()=>entry()?.archived_at && row.dataset.value==='archive');
 choose('trash'); await wait(()=>entry()?.trashed_at && row.dataset.value==='trash');
 choose('archive'); await wait(()=>entry()?.archived_at && row.dataset.value==='archive');
 const target=%t?'scheduled':'completed';
 choose(target); await wait(()=>entry()?.category===target && !entry().archived_at && row.dataset.value===target);
 }catch(e){result=String(e)+' current '+row?.dataset.value}
 await fetch('/browser-result',{method:'POST',body:result});
 });</script>`, scheduled, scheduled)
			runLiveProjectBrowser(t, chrome, env.Echo, "/tasks/"+task.ID, task.ProjectID, runner)
		})
	}
}

func testArchiveLiveChanges(t *testing.T, chrome string) {
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b})
	a := createTask(t, env.Handler, "default", "First", backlog)
	other := createTask(t, env.Handler, "default", "Other", backlog)
	postTaskLifecycle(t, env.Echo, a, "archive")
	runner := fmt.Sprintf(`<script>window.addEventListener('load',async()=>{
 const wait=async fn=>{for(let i=0;i<250;i++){if(fn())return;await new Promise(r=>setTimeout(r,20))}throw Error('timeout '+fn)};
 const shell=document.querySelector('[data-archive-shell]'), state=window.openVibelyTasks;
 const q=s=>shell.querySelector(s), row=id=>q('tr[data-id="'+id+'"]');
 const first=%q, other=%q;
 // Use fetch to simulate another client. No HTMX triggers run in this window.
 const mutate=async action=>{
   const res=await fetch('/tasks/'+other+'/'+action,{method:'POST',body:new URLSearchParams({project_id:'default'})});
   if(res.status!==204) throw Error(action+' '+res.status);
 };
 let result='pass';
 try {
   await wait(()=>state.sequence && row(first));
   const retained=row(first);
   retained.querySelector('input').click();
   await mutate('archive');
   await wait(()=>row(other));
   await mutate('trash');
   await wait(()=>!row(other) && q('[data-view=Trash] span').textContent==='1');
   if(row(first)!==retained || !retained.querySelector('input').checked)throw Error('replaced selected row');
   q('[data-view=Trash]').click();
   if(row(other).querySelector('[data-expires]').textContent!=='14 days')throw Error('expiration');
   row(other).querySelector('input').click();
   q('[data-act=purge]').click();
   const token=row(other).dataset.trashedAt;
   await mutate('restore');
   await wait(()=>!row(other));
   await mutate('trash');
   await wait(()=>row(other) && row(other).dataset.trashedAt!==token);
   let status;
   shell.addEventListener('htmx:afterRequest',e=>status=e.detail.xhr.status,{once:true});
   q('[data-confirm-purge]').click();
   await wait(()=>status===409);
   if(row(other).querySelector('input').checked)throw Error('selection followed a different Trash entry');
   const epoch=state.epoch;
   document.dispatchEvent(new Event('visibilitychange'));
   await wait(()=>state.epoch!==epoch);
   if(!shell.isConnected || !row(other))throw Error('stale confirmation deleted a new Trash entry');
   if(performance.getEntriesByType('resource').some(r=>new URL(r.name).pathname==='/tasks/archive'))throw Error('archive fetched HTML');
 }catch(e){result=String(e)+' '+shell.innerText}
 await fetch('/browser-result',{method:'POST',body:result});
 });</script>`, a.ID, other.ID)
	runLiveProjectBrowser(t, chrome, env.Echo, "/tasks/archive", "default", runner)
}
