package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_SharedTabDropsOfflineMachineTasksInChrome(t *testing.T) {
	for _, page := range []string{"draft", "existing", "remote", "archive", "schedule"} {
		t.Run(page, func(t *testing.T) { testSharedTabOffline(t, page) })
	}
}

func TestBrowserFunctional_SharedTabDeletedTaskOnReconnectInChrome(t *testing.T) {
	for _, page := range []string{"delete-local", "delete-remote", "delete-local-settings", "delete-remote-settings"} {
		t.Run(page, func(t *testing.T) { testSharedTabOffline(t, page) })
	}
}

func TestBrowserFunctional_SharedTabDeletedTaskOnReconcileInChrome(t *testing.T) {
	for _, page := range []string{"delete-local-loss", "delete-remote-loss", "delete-local-loss-settings", "delete-remote-loss-settings", "delete-remote-peer-loss", "delete-remote-peer-loss-settings"} {
		t.Run(page, func(t *testing.T) { testSharedTabOffline(t, page) })
	}
}

func testSharedTabOffline(t *testing.T, page string) {
	t.Helper()
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	h, e := setupHubHandler(t)
	h.broadcaster = events.NewBroadcaster()
	backend, _, owner := fakeRemoteOV(t, "secret")
	peerLoss := strings.Contains(page, "-peer-loss")
	var otherID string
	if peerLoss {
		// Separate the peer feed from storage so the deletion has no ordinary event.
		owner.broadcaster = events.NewBroadcaster()
		h.remoteHub().OnTask = h.broadcaster.Publish
		otherID = createProject(t, owner, "Other").ID
	}
	box := newSwitchableRemote(t, backend.URL)
	const repo = "https://github.com/acme/foo.git"
	localProject := createProject(t, h, "Foo")
	setRepoURL(t, h, localProject.ID, repo)
	opened := createTask(t, h, localProject.ID, "Local shared task")
	remoteProject := createProject(t, owner, "Foo")
	setRepoURL(t, owner, remoteProject.ID, repo)
	remoteTask := createTask(t, owner, remoteProject.ID, "Remote shared task")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Box"}, "url": {box.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	savedBoxID := savedServerID(t, h)
	remoteID := remoteid.ID(savedBoxID, remoteProject.ID)
	backend2, _, owner2 := fakeRemoteOV(t, "secret")
	box2 := newSwitchableRemote(t, backend2.URL)
	project2 := createProject(t, owner2, "Foo")
	setRepoURL(t, owner2, project2.ID, repo)
	createTask(t, owner2, project2.ID, "Second remote task")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Box2"}, "url": {box2.URL}, "username": {"alice"}, "password": {"secret"}}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	ctx := preferenceOwnerContext(t)
	require.Eventually(t, func() bool { return len(h.sharedProjects(ctx, h.remoteServerGroups(ctx))) == 1 }, 5*time.Second, 50*time.Millisecond)
	sharedID := h.sharedProjects(ctx, h.remoteServerGroups(ctx))[0].ID

	runner := `<script>
 (async function(){
 if (window.__offlineRunner) return; window.__offlineRunner = true;
 function wait(predicate,ms){return new Promise((resolve,reject)=>{let deadline=Date.now()+(ms||15000);(function poll(){if(predicate())return resolve();if(Date.now()>deadline)return reject(Error('timeout: '+predicate));setTimeout(poll,50)})();})}
 const text=()=>document.getElementById('task-list-groups').textContent;
 const detail=location.pathname==='/tasks/new' ? null : document.getElementById('task-detail-content');
 const originalURL=location.href;
 function checkProjectLinks(scope){
   function check(link,path){
     for(const attr of ['href','hx-get']){
       const url=new URL(link.getAttribute(attr),location.href);
       if(url.pathname!==path || url.searchParams.get('project_id')!==scope) throw Error('Expected '+path+' for '+scope+', got '+attr+'='+url);
     }
   }
   for(const path of ['/tasks','/tasks/new','/tasks/archive','/schedule','/automations','/analytics']){
     check(document.querySelector('a[data-nav-base="'+path+'"]'),path);
   }
   check(document.querySelector(detail?'#task-back-btn':'a[data-workspace-list-return]'),'/tasks');
 }
 function checkOpenTask(){
   if(location.href!==originalURL || document.getElementById('task-detail-content')!==detail) throw Error('open task replaced');
   if(window._taskSSE?.command.task_id!==detail.dataset.taskId) throw Error('task subscription lost');
 }
 try {
 await wait(()=>text().includes('Remote shared task') && text().includes('Local shared task') && text().includes('Second remote task'));
 const draft=document.querySelector('[name="message"]');
 draft.value='keep this draft';
 if (!detail) {
   history.replaceState({},'', '/tasks/new?project_id=` + remoteID + `');
   const marker=document.createElement('span');marker.id='no-reload-marker';document.body.appendChild(marker);
   window.dispatchEvent(new Event('openvibely-servers-changed'));
   await wait(()=>new URL(location.href).searchParams.get('project_id') === '` + sharedID + `');
 }
 const viewingRemote = detail?.dataset.projectId === '` + remoteID + `';
 if(viewingRemote) checkOpenTask();
 await fetch('/box?offline=1',{method:'POST'});
 await wait(()=>!text().includes('Remote shared task'),25000);
 if(!text().includes('Local shared task') || !text().includes('Second remote task')) throw Error('reachable tasks gone');
 if(new URL(location.href).searchParams.get('project_id') !== '` + sharedID + `') throw Error('group URL lost');
 await fetch('/box2?offline=1',{method:'POST'});
 await wait(()=>!text().includes('Second remote task') && window.openVibelyTasks.scope === '` + localProject.ID + `',25000);
 if(detail){
   if(viewingRemote){
     await wait(()=>document.querySelector('[data-server-waiting]'));
     if(window._taskSSE?.command.task_id) throw Error('offline task resubscribed');
     if(!text().includes('Local shared task')) throw Error('local task gone while reconnecting');
   } else checkOpenTask();
   await fetch('/create-local',{method:'POST'});
   await wait(()=>text().includes('Fresh local task'));
 } else {
   if(new URL(location.href).searchParams.get('project_id') !== '` + localProject.ID + `') throw Error('local URL lost');
   if(!text().includes('Local shared task')) throw Error('local task gone');
   const refreshed=await fetch(location.href).then(r=>r.text());
   const refreshedDoc=new DOMParser().parseFromString(refreshed,'text/html');
   if(!refreshedDoc.querySelector('#task-thread-form')) throw Error('refresh lost local workspace');
   const refreshedSidebar=await fetch('/tasks/sidebar'+location.search,{headers:{'HX-Request':'true'}}).then(r=>r.text());
   if(!refreshedSidebar.includes('Local shared task')) throw Error('refreshed sidebar lost local task');
   if(document.querySelector('[name="message"]') !== draft || draft.value !== 'keep this draft') throw Error('draft replaced');
   if(!document.getElementById('no-reload-marker')) throw Error('page reloaded');
 }
 if(!viewingRemote) checkProjectLinks('` + localProject.ID + `');
 await fetch('/box?offline=0',{method:'POST'});
 await wait(()=>text().includes('Remote shared task') && new URL(location.href).searchParams.get('project_id') === '` + sharedID + `',40000);
 await fetch('/box2?offline=0',{method:'POST'});
 await wait(()=>text().includes('Second remote task'),40000);
 if(viewingRemote){
   await wait(()=>document.getElementById('task-detail-content')?.dataset.taskId === detail.dataset.taskId && window._taskSSE?.command.task_id === detail.dataset.taskId,30000);
 } else {
   if(document.querySelector('[name="message"]') !== draft || draft.value !== 'keep this draft') throw Error('draft replaced on reconnect');
   checkProjectLinks('` + sharedID + `');
   if(detail) checkOpenTask();
   else if(!document.getElementById('no-reload-marker')) throw Error('page reloaded');
 }
 await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)+' url='+location.href})}
 })();</script>`
	if page == "schedule" {
		runner = `<script>
 window.addEventListener('load',async()=>{
   const link=document.querySelector('#task-back-btn');
   const rail=document.querySelector('a[data-nav-base="/schedule"]');
   const report=body=>fetch('/browser-result',{method:'POST',body});
   if(link.href!==rail.href || link.getAttribute('hx-get')!==rail.getAttribute('hx-get')){
     const response=await fetch(link.href);
     return report(response.status+' '+link.href+' expected '+rail.href);
   }
   link.click();
   for(let i=0;i<160;i++){
     if(document.querySelector('#schedule-content')?.dataset.projectId==='` + sharedID + `')return report('pass');
     await new Promise(resolve=>setTimeout(resolve,50));
   }
   report('Schedule did not open from '+link.href);
 });</script>`
	}
	if page == "archive" {
		local := createTask(t, h, localProject.ID, "Stored local")
		remote := createTask(t, owner, remoteProject.ID, "Stored remote")
		require.NoError(t, h.taskSvc.ArchiveTask(ctx, local.ID))
		require.NoError(t, owner.taskSvc.ArchiveTask(ctx, remote.ID))
		require.NoError(t, owner.taskSvc.TrashTask(ctx, remoteTask.ID))
		runner = `<script>(async()=>{
 const wait=async fn=>{for(let i=0;i<800;i++){if(fn())return;await new Promise(r=>setTimeout(r,50))}throw Error('timeout '+fn)};
 const shell=document.querySelector('[data-archive-shell]');
 const q=selector=>shell.querySelector(selector);
 const local=()=>q('tr[data-id="` + local.ID + `"]');
 const remote=()=>q('tr[data-id="` + remoteid.ID(savedBoxID, remote.ID) + `"]');
 const count=()=>q('[data-view=Trash] span').textContent;
 try {
   await wait(()=>window.openVibelyTasks?.sequence && remote() && count()==='1');
   if(!remote().querySelector('[data-col=server] svg'))throw Error('missing machine icon');
   const input=q('[data-kanban-search-input]');
   input.value='Stored';input.dispatchEvent(new Event('input'));
   local().querySelector('input').click();
   await fetch('/box?offline=1',{method:'POST'});
   await wait(()=>!remote() && count()==='0');
   await fetch('/box2?offline=1',{method:'POST'});
   await wait(()=>shell.dataset.archiveShell==='` + localProject.ID + `' && local()?.querySelector('a').href.includes(shell.dataset.archiveShell));
   await fetch('/box?offline=0',{method:'POST'});
   await wait(()=>shell.dataset.archiveShell==='` + sharedID + `' && remote() && count()==='1');
   if(!shell.isConnected || !local().querySelector('input').checked || input.value!=='Stored')throw Error('lost view state');
   q('[data-view=Trash]').click();
   if(!q('tr[data-trashed-at]')?.textContent.includes('Remote shared task'))throw Error('missing remote trash');
   await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)+' url='+location.href+' '+shell.innerText})}
 })();</script>`
	}
	head := "<head>"
	deleting := strings.HasPrefix(page, "delete-")
	if deleting {
		// Capture the browser socket to simulate a disconnect or a missed notification.
		head = `<head><script>window.WebSocket=class extends WebSocket {
            send(data){
                const command=JSON.parse(data);
                if(command.op==='live') {
                    window.liveSocket=this;
                    // Allow any pending fallback request to finish before the new snapshot.
                    if(!command.task_id && location.pathname==='/servers')return setTimeout(()=>super.send(data),200);
                }
                super.send(data);
            }
        };</script>`
		runner = `<script>(async()=>{
            const wait=async predicate=>{const end=Date.now()+15000;while(!predicate()){
                if(Date.now()>end) throw Error('timeout: '+predicate);await new Promise(r=>setTimeout(r,50));
            }};
            const text=()=>document.getElementById('task-list-groups').textContent;
            try {
                const loss=` + strconv.FormatBool(strings.Contains(page, "-loss")) + `;
                const peerLoss=` + strconv.FormatBool(peerLoss) + `;
                const settings=` + strconv.FormatBool(strings.HasSuffix(page, "-settings")) + `;
                if(settings && location.pathname==='/tasks')throw Error('unexpected page reload');
                if(location.pathname!=='/tasks') {
                    await wait(()=>window._taskSSE?.command.task_project_id && text().includes('Second remote task'));
                    const deletedID=window._taskSSE?.command.task_id;
                    let draft;
                    if(settings){
                        await wait(()=>document.readyState==='complete' && !document.querySelector('.htmx-settling'));
                        document.querySelector('#appearance-settings-nav [data-nav-base="/servers"]').click();
                        await wait(()=>location.pathname==='/servers' && document.querySelector('#settings-retained-workspace #task-detail-content') && window.openServerModal && !document.querySelector('.htmx-settling'));
                        window.openServerModal();
                        draft=document.querySelector('#server_name');
                        draft.value='Draft machine';
                        draft.dispatchEvent(new Event('input',{bubbles:true}));
                    }
                    const socket=liveSocket;
                    if(loss && !peerLoss){
                        // Keep the connection and project updates, but lose the deletion event.
                        const receive=socket.onmessage;
                        socket.onmessage=event=>{
                            if(JSON.parse(event.data).event!=='task_deleted')receive.call(socket,event);
                        };
                    }else if(!loss){
                        await new Promise(resolve=>{socket.addEventListener('close',resolve,{once:true});socket.close()});
                    }
                    if(!(await fetch('/erase',{method:'POST'})).ok)throw Error('delete failed');
                    if(loss){
                        if(socket!==liveSocket || socket.readyState!==WebSocket.OPEN)throw Error('socket disconnected');
                        await fetch('/overflow',{method:'POST'});
                    }
                    if(!settings){
                        await wait(()=>location.pathname==='/tasks');
                        return; // The new document checks its project subscription.
                    }
                    await wait(()=>!window._taskSSE && window._sidebarSSE?.command.task_id==='' && window.openVibelyTasks.sequence &&
                        !window.openVibelyTasks.tasks.has(deletedID) && text().includes('Second remote task') &&
                        !document.querySelector('#settings-retained-workspace #task-detail-content'));
                    await fetch('/create-local',{method:'POST'});
                    await wait(()=>Array.from(window.openVibelyTasks.tasks.values()).some(task=>task.title==='Fresh local task'));
                    await wait(()=>text().includes('Fresh local task'));
                    if(location.pathname!=='/servers'||!draft.isConnected||draft.value!=='Draft machine'||!draft.closest('dialog').open)throw Error('lost Settings draft');
                    draft.closest('dialog').close();
                    document.querySelector('[data-settings-back]').click();
                    await wait(()=>location.pathname==='/tasks' && document.querySelector('#kanban-board'));
                }
                if(new URL(location.href).searchParams.get('project_id')!=='` + sharedID + `')throw Error('wrong scope');
                await wait(()=>text().includes('Second remote task') && document.querySelector('#kanban-board'));
                if(window._taskSSE?.command.task_id)throw Error('deleted task still subscribed');
                if(!settings)await fetch('/create-local',{method:'POST'});
                await wait(()=>text().includes('Fresh local task'));
                await fetch('/browser-result',{method:'POST',body:'pass'});
            }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)+' url='+location.href})}
        })();</script>`
	}
	result := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/browser-result":
			body, _ := io.ReadAll(io.LimitReader(r.Body, 8000))
			select {
			case result <- string(body):
			default:
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case "/erase":
			target, id := h, opened.ID
			if strings.HasPrefix(page, "delete-remote") {
				target, id = owner, remoteTask.ID
			}
			var err error
			if peerLoss {
				err = target.taskRepo.Delete(ctx, id)
			} else {
				_, err = actDeleteTask(target, ctx, TaskRef{TaskID: id})
				if err == nil {
					err = target.taskSvc.PurgeTask(ctx, id)
				}
			}
			if err != nil {
				http.Error(w, err.Error(), 500)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case "/overflow":
			if peerLoss {
				// Overflow only the peer socket. Unrelated file events cannot refresh this board.
				for range 5000 {
					owner.broadcaster.Publish(events.TaskEvent{Type: events.TaskFilesChanged, ProjectID: otherID})
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			// Exercise both halves of recovery: the server supplies the snapshot
			// and the browser revalidates its thread on the reconciliation signal.
			for i := 0; i < 2000; i++ {
				h.broadcaster.Publish(events.TaskEvent{Type: events.TaskProjectionChanged, TaskID: opened.ID, ProjectID: localProject.ID})
			}
			w.WriteHeader(http.StatusNoContent)
			return
		case "/create-local":
			fresh := createTask(t, h, localProject.ID, "Fresh local task")
			h.broadcaster.Publish(events.TaskEvent{Type: events.TaskProjectionChanged, TaskID: fresh.ID, ProjectID: localProject.ID})
			w.WriteHeader(http.StatusNoContent)
			return
		case "/box2":
			box2.setOffline(r.URL.Query().Get("offline") == "1")
			w.WriteHeader(http.StatusNoContent)
			return
		case "/box":
			box.setOffline(r.URL.Query().Get("offline") == "1")
			w.WriteHeader(http.StatusNoContent)
			return
		case "/events/ws":
			e.ServeHTTP(w, signedIn(r))
			return
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, signedIn(r))
		for key, values := range rec.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = io.WriteString(w, strings.Replace(strings.Replace(rec.Body.String(), "<head>", head, 1), "</body>", runner+"</body>", 1))
	}))
	defer server.Close()
	path := "/tasks/new?project_id="
	if page == "archive" {
		path = "/tasks/archive?project_id="
	} else if page == "schedule" {
		path = "/tasks/" + remoteid.ID(savedBoxID, remoteTask.ID) + "?tab=chat&from=schedule&project_id="
	} else if page == "remote" || strings.HasPrefix(page, "delete-remote") {
		path = "/tasks/" + remoteid.ID(savedBoxID, remoteTask.ID) + "?from=tasks&project_id="
	} else if page == "existing" || strings.HasPrefix(page, "delete-local") {
		path = "/tasks/" + opened.ID + "?from=tasks&project_id="
	}
	withLivePage(t, liveBrowser, chrome, server.URL+path+url.QueryEscape(sharedID), func() {
		select {
		case outcome := <-result:
			require.Equal(t, "pass", outcome)
		case <-time.After(150 * time.Second):
			t.Fatal("browser timed out")
		}
	})
}
