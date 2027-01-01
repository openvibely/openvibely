package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_ProjectTabsRegroupWhileServerModalOpen(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	for _, state := range []string{"open", "closed", "bulk-stop", "bulk-run", "bulk-merge-skipped", "bulk-results"} {
		t.Run(state, func(t *testing.T) {
			testProjectTabsRegroup(t, chrome, state)
		})
	}
}

func testProjectTabsRegroup(t *testing.T, chrome, state string) {
	b := events.NewBroadcaster()
	hub := &remote.Hub{OnTask: b.Publish}
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	env := wireTestHandler(t, remote.Wrap(stores.Stores, &remote.Router{Hub: hub}), testHandlerOptions{broadcaster: b})
	h, app := env.Handler, env.Echo
	h.SetRemote(hub, nil)
	t.Cleanup(hub.Shutdown)
	h.SetDesktopMode(true)
	peerEvents := events.NewBroadcaster()
	backend, _, owner := fakeRemoteOV(t, "secret", teststores.WithBroadcaster(peerEvents))
	owner.broadcaster = peerEvents
	const repo = "https://github.com/acme/foo.git"
	local := createProject(t, h, "Foo")
	setRepoURL(t, h, local.ID, repo)
	setup := func(task *models.Task) {
		if state == "bulk-run" {
			task.Category = models.CategoryBacklog
		} else if state == "bulk-merge-skipped" {
			task.Category = models.CategoryCompleted
			task.Status = models.StatusCompleted
			task.MergeStatus = models.MergeStatusMerged
		}
	}
	localTask := createTask(t, h, local.ID, "Local task", setup)
	remote := createProject(t, owner, "Foo")
	setRepoURL(t, owner, remote.ID, repo)
	remoteTask := createTask(t, owner, remote.ID, "Remote task", setup)
	var otherID string
	if state == "open" {
		otherID = createTask(t, owner, remote.ID, "Other task").ID
	}

	runner := `<script>
(async()=>{
 async function waitFor(predicate) {
   const deadline=Date.now()+20000;
   while(!predicate()) {
     if(Date.now()>deadline) throw Error('timeout: '+predicate);
     await new Promise(resolve=>setTimeout(resolve,50));
   }
 }
 try {
   // The live snapshot can arrive while the parser is still loading deferred
   // scripts. Wait for those scripts before invoking the board's click handlers.
   if(document.readyState==='loading') await new Promise(resolve=>document.addEventListener('DOMContentLoaded',resolve,{once:true}));
   const sel=document.getElementById('project-selector');
   const local=sel.value;
   const board=document.getElementById('kanban-board');
   const live=window.openVibelyTasks;
   const hasCard=title=>Array.from(board.querySelectorAll('.card[data-task-id]')).some(card=>
     card.dataset.taskTitle===title && live.tasks.get(card.dataset.taskId)?.title===title);
   await waitFor(()=>live.scope===local && hasCard('Local task'));
   if(hasCard('Remote task')) throw Error('remote task already present');
   const progress=board.querySelector('[data-kanban-category="active"] [data-kanban-progress]');
   if(location.hash==='#bulk-results'){
     board.querySelector('[data-kanban-action="cancel"]').click();
     await waitFor(()=>!window.kanbanBatchRunning && progress.textContent.includes('1 succeeded') &&
       board.querySelector('.card[data-task-status="cancelled"]'));
   }
   const dialog=document.createElement('dialog');
   dialog.id='server_modal';document.body.append(dialog);
   const open=location.hash==='#open';
   if(open) dialog.showModal();
   const response=await fetch('/connect',{method:'POST'});
   if(!response.ok) throw Error('server connection failed');
   const parseServers=html=>new DOMParser().parseFromString(html,'text/html').getElementById('servers-card-list');
   const saved=parseServers(await response.text());
   const expected=saved.querySelector('.server-card-icon svg');
   window.dispatchEvent(new CustomEvent('openvibely-servers-changed'));
   await waitFor(()=>live.scope!==local && live.scope===sel.value && hasCard('Remote task'));
   const card=board.querySelector('[data-task-title="Remote task"]');
   const rowSelector='.task-list-row[data-task-list-row="'+card.dataset.taskId+'"]';
   await waitFor(()=>document.querySelector(rowSelector+' .task-machine-badge svg'));
   const row=document.querySelector(rowSelector);
   function checkIcon(icon,name="Box"){
     if(!card.isConnected || !row.isConnected) throw Error('icon edit replaced a task');
     if(!icon.isEqualNode(card.querySelector('[data-tip="'+name+'"] svg'))) throw Error('wrong board server icon');
     if(!icon.isEqualNode(row.querySelector('.task-machine-badge svg'))) throw Error('wrong sidebar server icon');
   }
   checkIcon(expected);
   if(open){
     const auto=parseServers(await (await fetch('/auto?id='+saved.querySelector('[data-server-id]').dataset.serverId,{method:'POST'})).text());
     const autoIcon=auto.querySelector('.server-card-icon svg');
     if(autoIcon.isEqualNode(expected)) throw Error('Auto did not change the custom icon');
     auto.hidden=true;
     document.body.append(auto);
     const search=document.getElementById('task-list-search-input');
     const matches=()=>document.querySelectorAll('#task-list-groups [data-task-list-row]:not([hidden])').length;
     function filterBy(name){
       search.value=name;
       search.dispatchEvent(new Event('input',{bubbles:true}));
       return matches();
     }
     if(filterBy('Box')!==2) throw Error('missing original server search matches');
     row.dispatchEvent(new MouseEvent('mouseover',{bubbles:true}));
     const hoverTitle=()=>document.querySelector('.task-list-hovercard:not([hidden]) strong')?.textContent;
     const hoverSource=()=>document.querySelector('.task-list-hovercard:not([hidden]) .task-list-hovercard-meta-right span')?.textContent;
     await waitFor(()=>hoverTitle()==='Remote task' && hoverSource()==='Box');
     document.body.dispatchEvent(new CustomEvent('servers-saved',{bubbles:true}));
     if(matches()!==0) throw Error('active search retained old server matches');
     if(hoverSource() && hoverSource()!=='Mac Mini') throw Error('stale open hover source');
     function checkRename(){
       if(filterBy('Mac Mini')!==2 || filterBy('Box')!==0) throw Error('stale server search results');
       filterBy('');
       const badges=document.querySelectorAll('#kanban-board [data-task-machine], #task-list-groups [data-task-machine]');
       if(badges.length!==4 || Array.from(badges).some(b=>b.dataset.tip!=='Mac Mini' || b.getAttribute('aria-label')!=='Mac Mini'))
         throw Error('stale machine labels: '+Array.from(badges,b=>b.dataset.tip));
       checkIcon(autoIcon,'Mac Mini');
     }
     checkRename();
     document.getElementById('task-list-groups').dispatchEvent(new MouseEvent('mouseleave'));
     row.dispatchEvent(new MouseEvent('mouseover',{bubbles:true}));
     await waitFor(()=>hoverTitle()==='Remote task' && hoverSource()==='Mac Mini');
     auto.remove();
     await fetch('/edit-other',{method:'POST'});
     await waitFor(()=>hasCard('Edited task'));
     checkRename();
     const refreshed=new Promise(resolve=>window.addEventListener('openvibely-project-catalog-updated',resolve,{once:true}));
     window.dispatchEvent(new CustomEvent('openvibely-servers-changed'));
     await refreshed;
     checkRename();
   }
   const group=window.openVibelyProjectTab(local);
   if(sel.value!==group || !board.isConnected || !hasCard('Local task')) throw Error('board did not consolidate in place');
   if(dialog.open!==open || !dialog.isConnected) throw Error('modal state changed');
   if(document.getElementById('tasks-page').dataset.projectId!==group) throw Error('task scope stale');
   const add=document.querySelector('a[aria-label="Add Task"]');
   if(new URL(add.href).searchParams.get('project_id')!==group) throw Error('Add Task link retains old scope');
   if(new URL(add.getAttribute('hx-get'),location.href).searchParams.get('project_id')!==group) throw Error('Add Task request retains old scope');
   const tabs=Array.from(document.querySelectorAll('[data-project-tab]')).map(x=>x.dataset.projectTab);
   if(tabs.includes(local)||tabs.filter(id=>id===group).length!==1) throw Error('duplicate tabs: '+JSON.stringify(tabs));
   for(const element of board.querySelectorAll('[data-kanban-category], [data-drop-type]')) {
     if(element.dataset.projectId!==group) throw Error('column or drop zone retains old scope');
   }
   if(open) dialog.close();
   if(location.hash==='#bulk-results'){
     if(progress.textContent) throw Error('local result carried into consolidated board');
     board.querySelector('[data-kanban-action="cancel"]').click();
     await waitFor(()=>!window.kanbanBatchRunning && progress.textContent.includes('1 succeeded'));
     progress.querySelector('[aria-label="Dismiss results"]').click();
     if(progress.textContent) throw Error('failed to dismiss consolidated result');
     const disconnected=await fetch('/disconnect',{method:'POST'});
     if(!disconnected.ok) throw Error('failed to disconnect server');
     window.dispatchEvent(new CustomEvent('openvibely-servers-changed'));
     await waitFor(()=>live.scope===local && sel.value===local && !hasCard('Remote task') && hasCard('Local task'));
     if(!progress.isConnected || progress.textContent) throw Error('old batch result returned after disconnect');
     await fetch('/browser-result',{method:'POST',body:'pass'});
     return;
   }
   if(location.hash==='#bulk-merge-skipped'){
     const completed=board.querySelector('[data-kanban-category="completed"]');
     const merge=completed.querySelector('[data-kanban-action="merge"]');
     await waitFor(()=>!merge.disabled && completed.querySelectorAll('.card[data-task-merge="merged"]').length===2);
     let refreshes=0;
     document.body.addEventListener('htmx:beforeRequest',event=>{
       if(event.detail.target===board) refreshes++;
     });
     merge.click();
     await waitFor(()=>!window.kanbanBatchRunning);
     if(!completed.querySelector('[data-kanban-progress]').textContent.includes('2 skipped')) throw Error('expected both merges to be skipped');
     if(refreshes || !board.isConnected) throw Error('skipped merges refreshed the board');
     await fetch('/browser-result',{method:'POST',body:'pass'});
     return;
   }
   const stop=location.hash==='#bulk-stop';
   const run=location.hash==='#bulk-run';
   const action=run?'run':stop?'cancel':'delete';
   const category=run?'backlog':'active';
   const button=board.querySelector('[data-kanban-category="'+category+'"] [data-kanban-action="'+action+'"]');
   await waitFor(()=>button && !button.disabled);
   const transport=action==='delete' ? 'fetch' : 'openVibelyJSON';
   const statuses=[], original=window[transport];
   window[transport]=async (...args)=>{
     const response=await original(...args);
     if(action==='delete' ? args[1]?.method==='DELETE' : args[0]===action && args[1].includes('/'+action+'?')) statuses.push(response.status);
     return response;
   };
   button.click();
   if(action==='delete'){
     await waitFor(()=>document.getElementById('delete_all_tasks_confirm_modal').open);
     window.confirmDeleteAllTasks();
   }
   await waitFor(()=>!window.kanbanBatchRunning);
   window[transport]=original;
   if(statuses.join(',')!==(open?'204,204,204':'204,204')) throw Error('bulk '+action+' responses: '+statuses);
   if(run){
     await waitFor(()=>live.tasks.size===2 && Array.from(live.tasks.values()).every(t=>t.category==='active') &&
       board.querySelectorAll('[data-kanban-category="active"] .card[data-task-id]').length===2);
   }else if(stop){
     await waitFor(()=>live.tasks.size===2 && Array.from(live.tasks.values()).every(t=>t.status==='cancelled') &&
       board.querySelectorAll('.card[data-task-status="cancelled"]').length===2);
   }else{
     await waitFor(()=>!live.tasks.size && !board.querySelector('.card[data-task-id]'));
   }
   if(!board.isConnected) throw Error('bulk '+action+' replaced the board');
   await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)})}
})();
</script>`
	result := make(chan string, 1)
	var boardRefreshes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/events/ws":
			app.ServeHTTP(w, signedIn(r))
			return
		case "/disconnect":
			app.ServeHTTP(w, serversRequest(http.MethodPost, "/servers/"+savedServerID(t, h)+"/disconnect", nil))
			return
		case "/connect":
			app.ServeHTTP(w, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Box"}, "icon": {"rocket"}, "url": {backend.URL}, "username": {"alice"}, "password": {"secret"}}))
			return
		case "/edit-other":
			other, err := owner.taskRepo.GetByID(bootstrapRequest(r).Context(), otherID)
			if err != nil || other == nil {
				http.Error(w, "task missing", http.StatusNotFound)
				return
			}
			other.Title = "Edited task"
			if err := owner.taskRepo.Update(bootstrapRequest(r).Context(), other); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
			}
			return
		case "/auto":
			id := r.URL.Query().Get("id")
			app.ServeHTTP(w, serversRequest(http.MethodPost, "/servers/"+id, url.Values{"name": {"Mac Mini"}, "icon": {""}, "url": {backend.URL}, "username": {"alice"}}))
			return
		case "/browser-result":
			body, _ := io.ReadAll(io.LimitReader(r.Body, 8000))
			select {
			case result <- string(body):
			default:
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case "/tasks":
			if r.Header.Get("HX-Request") == "true" {
				boardRefreshes.Add(1)
			}
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, signedIn(r))
		for key, values := range rec.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = io.WriteString(w, strings.Replace(rec.Body.String(), "</body>", runner+"</body>", 1))
	}))
	defer server.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run", "--no-default-browser-check", "--window-size=1280,900", server.URL+"/tasks?project_id="+url.QueryEscape(local.ID)+"#"+state)
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	select {
	case outcome := <-result:
		require.Equal(t, "pass", outcome)
		require.Zero(t, boardRefreshes.Load(), "live regroup fetched board HTML")
		if state == "bulk-merge-skipped" {
			return
		}
		remaining, err := h.taskRepo.GetByID(testOrgContext(t), localTask.ID)
		require.NoError(t, err)
		if state == "bulk-run" {
			require.NotNil(t, remaining)
			require.Equal(t, models.CategoryActive, remaining.Category)
		} else if state == "bulk-stop" || state == "bulk-results" {
			require.NotNil(t, remaining)
			require.Equal(t, models.StatusCancelled, remaining.Status)
		} else {
			require.NotNil(t, remaining)
			require.NotNil(t, remaining.TrashedAt, "bulk delete missed the local task")
		}
		remaining, err = owner.taskRepo.GetByID(testOrgContext(t), remoteTask.ID)
		require.NoError(t, err)
		if state == "bulk-run" {
			require.NotNil(t, remaining)
			require.Equal(t, models.CategoryActive, remaining.Category)
		} else if state == "bulk-stop" || state == "bulk-results" {
			require.NotNil(t, remaining)
			require.Equal(t, models.StatusCancelled, remaining.Status)
		} else {
			require.NotNil(t, remaining)
			require.NotNil(t, remaining.TrashedAt, "bulk delete missed the remote task")
		}
	case <-time.After(50 * time.Second):
		t.Fatal("browser timed out")
	}
}
