package handler

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os/exec"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/pages"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_LiveWebSocketBrowserCachedProjectNavigation(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	t.Run("running_fragment", func(t *testing.T) { testCachedProjectNavigation(t, chrome, false) })
	t.Run("completed_fragment", func(t *testing.T) { testCachedProjectNavigation(t, chrome, true) })
}

func testCachedProjectNavigation(t *testing.T, chrome string, completedFragment bool) {
	tc := NewStoreTestContext(t)
	tc.handler.SetExecutionStreamHub(events.NewExecutionStreamHub())
	ctx := testOrgContext(t)
	first := createRunningChatStreamExecution(t, tc, "partial")
	secondProject := models.Project{Name: "Project B"}
	require.NoError(t, tc.projectRepo.Create(ctx, &secondProject))
	secondTask := createTask(t, tc.handler, secondProject.ID, "Project B chat", func(task *models.Task) {
		task.Category = models.CategoryChat
		task.Status = models.StatusRunning
	})
	second := createExec(t, tc.handler, secondTask.ID, first.AgentConfigID, func(execution *models.Execution) {
		execution.Status = models.ExecRunning
	})
	require.NoError(t, tc.execRepo.FinalizeOutput(ctx, second.ID, "partial"))
	second.Output = "partial"
	projects := []models.Project{{ID: "default", Name: "Project A"}, secondProject}
	render := func(projectID string, execution *models.Execution, full bool) string {
		var out bytes.Buffer
		history := []models.Execution{*execution}
		if full {
			require.NoError(t, pages.Chat(projects, projectID, nil, history, nil, nil, nil, false, false, 30).Render(ctx, &out))
		} else {
			require.NoError(t, pages.ChatContent(nil, history, projectID, nil, nil, nil, false, false, 30).Render(ctx, &out))
		}
		return out.String()
	}
	initial := render("default", first, true)
	// A refresh can return a stale running row or the already completed reply.
	refresh := *first
	if completedFragment {
		refresh.Status, refresh.Output = models.ExecCompleted, "partial live"
	}
	firstFragment, secondFragment := render("default", &refresh, false), render(secondProject.ID, second, false)
	initial = strings.Replace(initial, "<head>", `<head><script>
window.testSockets=[];window.testCommands=[];window.testErrors=[];window.testSSE=0;
const BrowserSocket=window.WebSocket;
window.WebSocket=class extends BrowserSocket {
 constructor(...args){super(...args);testSockets.push(this);this.addEventListener('message',event=>{const frame=JSON.parse(event.data);if(frame.event==='error')testErrors.push(frame);});}
 send(raw){const command=JSON.parse(raw);testCommands.push(command);super.send(raw);}
};
window.EventSource=function(){testSSE++;throw Error('SSE connection created');};
</script>`, 1)
	initial = strings.Replace(initial, "</body>", fmt.Sprintf(`<script>
window.addEventListener('load',async()=>{
 const first=%q,second=%q,secondProject=%q;
 const wait=async(fn)=>{for(let n=0;n<500;n++){if(fn())return;await new Promise(r=>setTimeout(r,10));}throw Error('timed out: '+fn);};
 // Completed replies drop the streaming element ID. Both forms retain the execution pair.
 const raw=id=>document.getElementById('chat-execution-'+id)?.querySelector('.chat-stream-content[data-raw-content]')?.dataset.rawContent||'';
 const assert=(value,message)=>{if(!value)throw Error(message);};
 try{
  await wait(()=>testCommands.some(c=>c.op==='execution'&&c.exec_id===first));
  await wait(()=>testCommands.some(c=>c.op==='execution_discovery')&&testCommands.some(c=>c.op==='execution'&&c.exec_id===second));
  const socket=testSockets[0];
  const selector=document.getElementById('project-selector');
  selector.value=secondProject;selector.dispatchEvent(new Event('change'));
  await wait(()=>new URLSearchParams(location.search).get('project_id')===secondProject&&testCommands.some(c=>c.op==='execution'&&c.exec_id===second));
  await fetch('/test/output',{method:'POST'});
  await wait(()=>openVibelyThreadCache.source(JSON.stringify(['default',first]))?.terminal);
  const background=openVibelyThreadCache.source(JSON.stringify(['default',first]));
  assert(background.output==='partial live'&&background.views.size===0,'background completion retained a page listener or lost output');
  const before=testCommands.length;
  selector.value='default';selector.dispatchEvent(new Event('change'));
  await wait(()=>document.getElementById('chat-page-root')?.dataset.projectId==='default'&&raw(first)==='partial live');
  assert(document.getElementById('chat-page-root').dataset.projectId==='default','cached view did not restore project A');
  assert(new URLSearchParams(location.search).get('project_id')===secondProject,'HTTP refresh committed before the cached-view assertion');
  assert(!testCommands.slice(before).some(c=>c.op==='execution'&&c.exec_id===first),'completed snapshot reopened an output subscription');
  await wait(()=>raw(first)==='partial live');
  assert(testErrors.length===0,'subscription rejected: '+JSON.stringify(testErrors));
  assert(testSockets.length===1&&socket.readyState===1&&testSSE===0,'cached project switch replaced the shared socket');
  await fetch('/test/release',{method:'POST'});
  await wait(()=>new URLSearchParams(location.search).get('project_id')==='default'&&raw(first)==='partial live');
  assert(testErrors.length===0&&testSockets.length===1,'authoritative refresh broke the subscription');
  await fetch('/test/result?result=pass');
 }catch(error){await fetch('/test/result?result='+encodeURIComponent(error.stack+' '+JSON.stringify({url:location.search,project:document.getElementById('chat-page-root')?.dataset.projectId,output:raw(first),errors:testErrors})));}
});
</script></body>`, first.ID, second.ID, secondProject.ID), 1)

	refreshRelease := make(chan struct{})
	var releaseOnce sync.Once
	release := func() { releaseOnce.Do(func() { close(refreshRelease) }) }
	result := make(chan string, 1)
	e := echo.New()
	e.Use(tc.handler.AuthMiddleware())
	e.GET("/events/ws", tc.handler.LiveWebSocket)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/events/running-executions":
			t.Error("unexpected HTTP execution discovery")
			http.NotFound(w, r)
		case "/events/ws":
			e.ServeHTTP(w, bootstrapRequest(r))
		case "/test/output":
			require.NoError(t, tc.execRepo.Complete(bootstrapRequest(r).Context(), first.ID, models.ExecCompleted, "partial live", "", 0, 0))
			tc.handler.executionStreamHub.CloseTerminal(first.ID, models.ExecCompleted, "")
			w.WriteHeader(http.StatusNoContent)
		case "/test/release":
			release()
			w.WriteHeader(http.StatusNoContent)
		case "/test/result":
			result <- r.URL.Query().Get("result")
			w.WriteHeader(http.StatusNoContent)
		case "/chat":
			w.Header().Set("Content-Type", "text/html")
			if r.Header.Get("HX-Request") != "true" {
				fmt.Fprint(w, initial)
			} else if r.URL.Query().Get("project_id") == secondProject.ID {
				fmt.Fprint(w, secondFragment)
			} else {
				select {
				case <-refreshRelease:
					fmt.Fprint(w, firstFragment)
				case <-r.Context().Done():
				}
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	defer release()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", server.URL+"/chat?project_id=default")
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	select {
	case got := <-result:
		require.Equal(t, "pass", got)
	case <-time.After(30 * time.Second):
		t.Fatal("cached project navigation browser regression timed out")
	}
}

func TestBrowserFunctional_LiveWebSocketBrowserTaskLossSingleSnapshot(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	reads := &countingBoardStore{TaskStore: stores.Stores.Tasks}
	stores.Stores.Tasks = reads
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b})
	h, app := env.Handler, env.Echo
	h.SetDesktopMode(true)
	project := createProject(t, h, "Navigation")
	task := createTask(t, h, project.ID, "Original", func(t *models.Task) { t.Category = models.CategoryBacklog })
	for i := 0; i < 19; i++ {
		createTask(t, h, project.ID, fmt.Sprintf("Task %d", i))
	}
	runner := `<script>
(async()=>{
 const wait=async predicate=>{const deadline=Date.now()+10000;while(!predicate()){
   if(Date.now()>deadline)throw Error('timeout: '+predicate);
   await new Promise(r=>setTimeout(r,25));
 }};
 try {
   const state=window.openVibelyTasks;
   await wait(()=>state.sequence && state.tasks.size===20);
   let snapshots=0, loss=0, records=0;
   window.addEventListener('live-task-state',e=>{
     if(e.detail.snapshot) snapshots++;
     records+=Object.keys(e.detail.tasks).length;
   });
   window.addEventListener('sse-live-connected',e=>{if(e.detail?.reconciliation) loss++;});
   await fetch('/reset-reads',{method:'POST'});
   await wait(()=>loss && snapshots);
   await new Promise(r=>setTimeout(r,300));
   if(snapshots!==1 || records!==20 || state.tasks.get('` + task.ID + `')?.title!=='Renamed')
     throw Error(JSON.stringify({snapshots,records,loss}));
   await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)})}
})();</script>`
	app.POST("/reset-reads", func(c echo.Context) error {
		reads.lists.Store(0)
		task.Title = "Renamed"
		if err := h.taskRepo.Update(c.Request().Context(), task); err != nil {
			return err
		}
		// Overflow the project subscriber before the pending rename is flushed.
		for i := 0; i < 2000; i++ {
			b.Publish(events.TaskEvent{ProjectID: project.ID, TaskID: task.ID, Type: events.TaskProjectionChanged})
		}
		return c.NoContent(http.StatusNoContent)
	})
	runLiveBoardBrowser(t, chrome, app, project.ID, runner)
	require.Equal(t, int32(1), reads.lists.Load())
}

func TestBrowserFunctional_LiveWebSocketBrowserTaskNavigationKeepsProjectStream(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	reads := &countingBoardStore{TaskStore: stores.Stores.Tasks}
	stores.Stores.Tasks = reads
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b})
	h, app := env.Handler, env.Echo
	h.SetDesktopMode(true)
	project := createProject(t, h, "Navigation")
	other := createProject(t, h, "Other")
	createTask(t, h, other.ID, "Other task")
	for i := 0; i < 20; i++ {
		createTask(t, h, project.ID, fmt.Sprintf("Task %d", i))
	}
	runner := `<script>
(async()=>{
 const wait=async predicate=>{const deadline=Date.now()+10000;while(!predicate()){
   if(Date.now()>deadline)throw Error('timeout: '+predicate);
   await new Promise(r=>setTimeout(r,25));
 }};
 try {
   const state=window.openVibelyTasks;
   await wait(()=>state.sequence && state.tasks.size===20);
   const selector=document.getElementById('project-selector');
   const first=state.scope, second='` + other.ID + `';
   const active=()=>document.querySelector('#task-list-groups [data-task-list-group="Active"]');
   const closed=id=>JSON.parse(localStorage.getItem('openvibely.taskListGroups')||'{}')[id+':Active']?.closed;
   async function switchProject(id,title){
     selector.value=id;
     const change=new CustomEvent('change',{bubbles:true,detail:{}});
     selector.dispatchEvent(change);
     await change.detail.navigation;
     await wait(()=>state.scope===id && state.sequence && active()?.textContent.includes(title));
   }
   await wait(()=>active()?.open);
   active().querySelector('summary').click();
   await wait(()=>closed(first)===true);
   await switchProject(second,'Other task');
   if(!active().open) throw Error('second project inherited a collapsed Active group');
   active().querySelector('summary').click();
   await wait(()=>closed(second)===true);
   active().querySelector('summary').click();
   await wait(()=>closed(second)===false);
   await switchProject(first,'Task 0');
   if(active().open || !closed(first)) throw Error('first project lost its collapsed Active group');
   active().querySelector('summary').click();
   await wait(()=>closed(first)===false);
   await fetch('/reset-reads',{method:'POST'});
   const project=window._sidebarSSE;
   const epoch=state.epoch;
   const live=window.openVibelyLive.live;
   const subscriptions=[];
   window.openVibelyLive.live=function(...args){
     const source=live.apply(this,args);
     if(source.command.task_pane) subscriptions.push(source);
     return source;
   };
   const activePanes=()=>subscriptions.filter(source=>source.readyState!==2);
   let received=0;
   window.addEventListener('live-task-state',e=>{received+=Object.keys(e.detail.tasks).length;});
   for(const id of Array.from(state.tasks.keys()).slice(0,2)){
     document.querySelector('.task-list-row[data-task-list-row="'+id+'"]').click();
     const pane=()=>document.querySelector('#main-content [data-task-pane-slot]:not([hidden]) [data-task-pane]');
     await wait(()=>pane()?.dataset.taskId===id && activePanes().length===1 && activePanes()[0].command.project_id===state.scope);
     await wait(()=>pane()?.querySelector('form.chat-input-container')?._chatInputInitialized && window.ovModelPicker && window.cleanAssistantMessages);
     if(project!==window._sidebarSSE) throw Error('project stream restarted on task navigation');
     if(activePanes()[0].command.task_id!==id) throw Error('wrong task subscription');
   }
   await window.openVibelyNavigate('/tasks?project_id='+encodeURIComponent(state.scope));
   await wait(()=>state.isLiveView(document.querySelector('#kanban-board')) && !window._taskSSE && !activePanes().length);
   if(document.querySelectorAll('#kanban-board .card[data-task-id]').length!==20) throw Error('missing cards on return');
   if(project!==window._sidebarSSE || epoch!==state.epoch || received) throw Error('project restarted or received '+received+' task records');
   await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)})}
})();</script>`
	app.POST("/reset-reads", func(c echo.Context) error {
		reads.lists.Store(0)
		return c.NoContent(http.StatusNoContent)
	})
	runLiveBoardBrowser(t, chrome, app, project.ID, runner)
	require.Zero(t, reads.lists.Load(), "navigation reloaded the board")
}

func TestBrowserFunctional_LiveWebSocketBrowserDynamicSwarmPromotion(t *testing.T) {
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
	h, app := env.Handler, env.Echo
	parent := createTask(t, h, "default", "Release", func(task *models.Task) {
		task.Status = models.StatusRunning
	})
	app.POST("/test/spawn", func(c echo.Context) error {
		return h.taskRepo.Create(c.Request().Context(), &models.Task{ProjectID: parent.ProjectID, Title: "First worker", Prompt: "implement", Priority: 2, Category: models.CategoryActive, Status: models.StatusRunning, ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm})
	})
	runner := `<script>window.addEventListener('load',async()=>{
 const root=()=>document.querySelector('#main-content [data-swarm-workflow]');
 const wait=async fn=>{for(let i=0;i<240;i++){if(fn())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout '+fn+' '+root()?.innerText)};
 try {
 await wait(()=>window.openVibelyTasks?.sequence && document.querySelector('[data-worker-placeholder]'));
 if(document.querySelector('#task-details-panel').hidden)document.querySelector('#task-details-opener').click();
 document.querySelector('#inspector-tab-chaining').click();
 if(!(await fetch('/test/spawn',{method:'POST'})).ok)throw Error('creating worker');
 await wait(()=>root()?.innerText.includes('First worker') && root().innerText.includes('Worker · In progress'));
 await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)})}
});</script>`
	runLiveProjectBrowser(t, chrome, app, "/tasks/"+parent.ID, parent.ProjectID, runner)
}

func TestBrowserFunctional_LiveWebSocketBrowserSwarmWorkflow(t *testing.T) {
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
	h, app := env.Handler, env.Echo
	parent := createTask(t, h, "default", "Release", func(task *models.Task) {
		task.Status, task.SwarmRole = models.StatusBlocked, models.SwarmRoleParent
	})
	worker := createTask(t, h, "default", "Build", func(task *models.Task) {
		task.ParentTaskID, task.SwarmRole = &parent.ID, models.SwarmRoleWorker
	})
	createTask(t, h, parent.ProjectID, "Chained lead", func(task *models.Task) {
		task.ParentTaskID, task.SwarmRole = &parent.ID, models.SwarmRoleParent
		task.SwarmStatus, task.Status = models.DynamicSwarm, models.StatusRunning
	})
	app.POST("/test/add-merger", func(c echo.Context) error {
		return h.taskSvc.Create(c.Request().Context(), &models.Task{
			ProjectID: parent.ProjectID, Title: "Merge", Prompt: "Merge", Category: models.CategoryActive,
			ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleMerger, Status: models.StatusBlocked, SwarmSequence: 1000,
		})
	})
	app.POST("/test/worker/:status", func(c echo.Context) error {
		return h.taskRepo.UpdateStatus(c.Request().Context(), worker.ID, models.TaskStatus(c.Param("status")))
	})
	runner := `<script>window.addEventListener('load',async()=>{
 const root=()=>document.querySelector('#main-content [data-swarm-workflow]');
 const wait=async fn=>{for(let i=0;i<240;i++){if(fn())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout '+fn+' '+root()?.innerText)};
 const change=async status=>{if(!(await fetch('/test/worker/'+status,{method:'POST'})).ok)throw Error('worker update')};
 try {
  await wait(()=>window.openVibelyTasks?.sequence && root());
  if(document.querySelector('#task-details-panel').hidden)document.querySelector('#task-details-opener').click();
  document.querySelector('#inspector-tab-chaining').click();
  await wait(()=>root().offsetWidth && root().innerText.includes('Worker · Queued'));
  if(root().innerText.includes('Chained lead'))throw Error('chained lead shown in swarm workflow');
  const editor=document.querySelector('#task-chain-panel');
  if(!(await fetch('/test/add-merger',{method:'POST'})).ok)throw Error('creating merger');
  await wait(()=>root().innerText.includes('Merger · Waiting'));
  await change('running');
  await wait(()=>root().innerText.includes('Worker · In progress') && root().innerText.includes('1 running · 1 waiting'));
  if(editor!==document.querySelector('#task-chain-panel'))throw Error('replaced follow-up editor');
  const links=root().querySelectorAll('a.inspector-summary');
  if(links.length!==2 || links[1].querySelector('[data-summary-title]').textContent!=='Merge' || !links[1].querySelector('.inspector-chevron'))throw Error('wrong inspector rows');
  const heading=root().querySelector('h3').getBoundingClientRect(), title=links[1].querySelector('[data-summary-title]').getBoundingClientRect();
  if(Math.abs(heading.left-title.left)>1 || root().scrollWidth>root().clientWidth+12)throw Error('inspector alignment');
  // The initial standalone task and the reusable pane must reserve the same docked panel gap.
  const parentBox=document.querySelector('#main-content form.chat-input-container').getBoundingClientRect();
  const checkPosition=form=>{
   const box=form.getBoundingClientRect();
   if(Math.abs(box.left-parentBox.left)>0.5 || Math.abs(box.width-parentBox.width)>0.5)throw Error('Workflow composer moved '+parentBox.left+'/'+parentBox.width+' to '+box.left+'/'+box.width);
  };
  links[1].click();
  const loading=document.querySelector('[data-task-pane-slot]:not([hidden]) .task-pane-loading');
  const composer=loading?.closest('[data-task-pane-slot]').querySelector('[name=message]');
  if(!composer?.disabled || !composer.form.offsetHeight)throw Error('missing Workflow loading composer');
  checkPosition(composer.form);
  await wait(()=>root()?.innerText.includes('Swarm parent · In progress') && root().offsetWidth);
  if(!composer.form.offsetHeight)throw Error('replaced Workflow composer');
  checkPosition(composer.form);
  await change('completed');
  await wait(()=>root().innerText.includes('Swarm parent · Waiting'));
  root().querySelector('a').click();
  await wait(()=>root()?.innerText.includes('Worker · Completed') && root().offsetWidth);
  await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)})}
});</script>`
	runLiveProjectBrowser(t, chrome, app, "/tasks/"+parent.ID, parent.ProjectID, runner)
}

func TestBrowserFunctional_LiveWebSocketBrowserDynamicSwarmBoard(t *testing.T) {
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
	h, app := env.Handler, env.Echo
	h.SetDesktopMode(true)
	project := createProject(t, h, "Swarm")
	completed := createTask(t, h, project.ID, "Completed swarm", func(task *models.Task) {
		task.Status = models.StatusRunning
		task.SwarmRole, task.SwarmStatus = models.SwarmRoleParent, models.DynamicSwarm
	})
	createTask(t, h, project.ID, "Completed worker", func(task *models.Task) {
		task.Status, task.Category = models.StatusCompleted, models.CategoryCompleted
		task.ParentTaskID, task.SwarmRole, task.SwarmStatus = &completed.ID, models.SwarmRoleWorker, models.DynamicSwarm
	})
	completed.Status, completed.Category = models.StatusCompleted, models.CategoryCompleted
	require.NoError(t, h.taskRepo.Update(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), completed))
	createTask(t, h, project.ID, "Another completed task", func(task *models.Task) {
		task.Status, task.Category = models.StatusCompleted, models.CategoryCompleted
	})
	parent := createTask(t, h, project.ID, "Lead", func(task *models.Task) {
		task.Status, task.SwarmRole, task.SwarmStatus = models.StatusRunning, models.SwarmRoleParent, models.DynamicSwarm
	})
	followup := createTask(t, h, project.ID, "Chained lead", func(task *models.Task) {
		task.ParentTaskID, task.SwarmRole = &parent.ID, models.SwarmRoleParent
		task.Status, task.SwarmStatus = models.StatusRunning, models.DynamicSwarm
	})
	createTask(t, h, project.ID, "Review", func(task *models.Task) {
		task.ParentTaskID, task.SwarmRole = &followup.ID, models.SwarmRoleWorker
		task.Status, task.SwarmStatus = models.StatusRunning, models.DynamicSwarm
	})
	child := createTask(t, h, project.ID, "Worker", func(task *models.Task) {
		task.Status = models.StatusRunning
		task.ParentTaskID = &parent.ID
		task.SwarmRole = models.SwarmRoleWorker
		task.SwarmStatus = models.DynamicSwarm
	})
	app.POST("/test/done", func(c echo.Context) error {
		return h.taskRepo.UpdateStatus(c.Request().Context(), child.ID, models.StatusCompleted)
	})
	runner := `<script>(async()=>{
 const details=(id='` + parent.ID + `')=>document.querySelector('#kanban-board .card[data-task-id="'+id+'"] details');
 const wait=async text=>{for(let i=0;i<240;i++){if(window.openVibelyTasks?.sequence && details()?.textContent.includes(text))return;await new Promise(r=>setTimeout(r,25))}throw Error('missing '+text+' '+details()?.textContent)};
 try {
 await wait('1 worker · 0/1 done · 1 running');
 details().querySelector('summary').click();
 await fetch('/test/done',{method:'POST'});
 await wait('1 worker · 1/1 done');
 if(details().textContent.includes('0 running') || details().textContent.includes('0 waiting'))throw Error('unexpected zero counts '+details().textContent);
 if(!details('` + followup.ID + `')?.textContent.includes('1 worker · 0/1 done · 1 running'))throw Error('wrong chained swarm progress');
 if(!details().open || document.querySelectorAll('#kanban-board .card').length!==4)throw Error('lost grouping');
 if(document.querySelectorAll('[data-kanban-category="completed"] .card[data-task-id]').length!==2 || !details('` + completed.ID + `')?.querySelector('[data-task-state-icon][data-task-state="completed"]'))throw Error('missing completed cards or worker status');
 const links=details().querySelectorAll('a');
 if(links.length!==1 || !links[0].href.includes('/tasks/` + child.ID + `?'))throw Error('expected only the worker conversation link');
 const worker='` + child.ID + `', lead='` + parent.ID + `';
 const slot=id=>document.querySelector('[data-task-pane-slot="'+id+'"]:not([hidden])');
 const until=async fn=>{for(let i=0;i<240;i++){if(fn())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout '+fn)};
 const open=async(link,id)=>{
  link.click();
  const editor=slot(id)?.querySelector('[name=message]');
  if(!editor?.disabled || !editor.form.offsetHeight || !slot(id).querySelector('.task-pane-loading'))throw Error('missing loading composer '+id);
  await until(()=>slot(id)?.querySelector('[data-task-pane]') && !slot(id).querySelector('.task-pane-loading'));
  if(slot(id).querySelector('[name=message]')!==editor)throw Error('replaced composer');
  return editor;
 };
 const workflow=id=>slot(id)?.querySelector('[data-swarm-workflow] a.inspector-summary');
 const editor=await open(links[0],worker);
 window.taskWorkspaceFor(slot(worker).querySelector('[data-task-pane]')).openPanel('chaining');
 await until(()=>workflow(worker)?.offsetWidth);
 await open(workflow(worker),lead);
 await until(()=>workflow(lead)?.offsetWidth);
 workflow(lead).click();
 if(slot(worker)?.querySelector('[name=message]')!==editor || !editor.form.offsetHeight)throw Error('lost retained worker composer');
 await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)})}
})();</script>`
	runLiveBoardBrowser(t, chrome, app, project.ID, runner)
}

func TestBrowserFunctional_LiveWebSocketBrowserSwarmExpansion(t *testing.T) {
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
	h, app := env.Handler, env.Echo
	h.SetDesktopMode(true)
	project := createProject(t, h, "Swarm")
	parent := createTask(t, h, project.ID, "Swarm", func(task *models.Task) {
		task.SwarmRole = models.SwarmRoleParent
		task.Status = models.StatusBlocked
		task.Category = models.CategoryBacklog
	})
	worker := createTask(t, h, project.ID, "Worker", func(task *models.Task) {
		task.SwarmRole = models.SwarmRoleWorker
		task.ParentTaskID = &parent.ID
		task.Category = models.CategoryBacklog
	})
	createTask(t, h, project.ID, "Reviewer", func(task *models.Task) {
		task.SwarmRole = models.SwarmRoleReviewer
		task.SwarmSequence = 900
		task.ParentTaskID = &parent.ID
		task.Status = models.StatusBlocked
	})
	app.POST("/test/worker", func(c echo.Context) error {
		ctx := c.Request().Context()
		if title := c.QueryParam("title"); title != "" {
			worker.Title = title
			return h.taskRepo.Update(ctx, worker)
		}
		return h.taskRepo.UpdateStatus(ctx, worker.ID, models.StatusRunning)
	})
	runner := `<script>
(async()=>{
 const details=()=>document.querySelector('#kanban-board .card details');
 async function waitFor(text){
   for(let i=0;i<400;i++){
     if(window.openVibelyTasks?.sequence && details()?.textContent.includes(text)) return;
     await new Promise(resolve=>setTimeout(resolve,25));
   }
   throw Error('missing swarm update: '+text);
 }
 try {
   function checkIcons(expected) {
     const selectors=['#kanban-board .card'];
     // The sidebar loads with the first live snapshot.
     if(window.openVibelyTasks?.sequence) selectors.push('#task-list-groups .task-list-row');
     for (const selector of selectors) {
       const icon=document.querySelector(selector+' [data-task-state-icon]');
       if(icon?.dataset.taskState!==expected) throw Error(selector+' expected '+expected+', got '+icon?.dataset.taskState);
     }
   }
   const initial=details();
   checkIcons('queued');
   function checkFocus(stage,selector='summary') {
     if(document.activeElement!==details().querySelector(selector)) throw Error(stage+' lost focus on '+selector);
   }
   initial.querySelector('summary').focus();
   checkFocus('initial render');
   initial.querySelector('summary').click();
   if(!initial.open || window.openVibelyTasks?.sequence) throw Error('expected expanded server-rendered list');
   await fetch('/test/allow-snapshot',{method:'POST'});
   await waitFor('Worker');
   checkIcons('queued');
   if(initial.isConnected || !details().open) throw Error('initial snapshot collapsed the list');
   checkFocus('snapshot');
   await fetch('/test/worker?title=Renamed',{method:'POST'});
   await waitFor('Renamed');
   if(!details().open) throw Error('worker rename collapsed the list');
   checkFocus('rename');
   await fetch('/test/worker',{method:'POST'});
   await waitFor('1 running · 1 blocked');
   checkIcons('running');
   if(!details().open) throw Error('worker start collapsed the list');
   checkFocus('start');
   details().querySelector('summary').click();
   await fetch('/test/worker?title=Changed',{method:'POST'});
   await waitFor('Changed');
   if(details().open) throw Error('worker update reopened a closed list');
   checkFocus('closed list');
   details().querySelector('summary').click();
   details().querySelector('a').focus();
   checkFocus('before link update','a');
   await fetch('/test/worker?title=Final',{method:'POST'});
   await waitFor('Final');
   checkFocus('worker link update','a');
   await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)})}
})();</script>`
	// Let the user expand the HTTP card before the first live snapshot arrives.
	ready := make(chan struct{})
	gated := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/test/allow-snapshot":
			close(ready)
			w.WriteHeader(http.StatusNoContent)
			return
		case "/events/ws":
			select {
			case <-ready:
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Second):
				http.Error(w, "snapshot gate timed out", http.StatusRequestTimeout)
				return
			}
		}
		app.ServeHTTP(w, r)
	})
	runLiveBoardBrowser(t, chrome, gated, project.ID, runner)
}

func runLiveBoardBrowser(t *testing.T, chrome string, app http.Handler, projectID, runner string) {
	t.Helper()
	runLiveProjectBrowser(t, chrome, app, "/tasks", projectID, runner)
}

func runLiveProjectBrowser(t *testing.T, chrome string, app http.Handler, path, projectID, runner string) {
	t.Helper()
	runLiveBrowser(t, chrome, path+"?project_id="+projectID, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != path || r.Header.Get("HX-Request") == "true" {
			app.ServeHTTP(w, signedIn(r))
			return
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, signedIn(r))
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		body := rec.Body.String()
		if strings.Contains(runner, "window.releaseUIAck") {
			body = strings.Replace(body, "<head>", "<head>"+delayUIAck, 1)
		}
		_, _ = io.WriteString(w, strings.Replace(body, "</body>", runner+"</body>", 1))
	}))
}

func runLiveBrowser(t *testing.T, chrome, target string, app http.Handler, checkpoints ...string) {
	t.Helper()
	result := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/browser-result" {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 8000))
			result <- string(body)
			return
		}
		app.ServeHTTP(w, r)
	}))
	defer server.Close()
	withLivePage(t, liveBrowser, chrome, server.URL+target, func() {
		// Require each document to finish its checks before the next reload.
		for _, want := range append(checkpoints, "pass") {
			select {
			case got := <-result:
				require.Equal(t, want, got)
			case <-time.After(45 * time.Second):
				t.Fatalf("browser timed out waiting for %q", want)
			}
		}
	})
}

// Hold the originating browser's save response until a newer change has
// arrived over the live feed. Other clients' writes pass through normally.
func delayLiveSave(app http.Handler) http.Handler {
	release := make(chan int)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/release-save" {
			select {
			case status := <-release:
				fmt.Fprint(w, status)
			case <-time.After(5 * time.Second):
				http.Error(w, "missing live save", 500)
			}
			return
		}
		if r.Header.Get("X-OpenVibely-Live-Save") == "" {
			app.ServeHTTP(w, r)
			return
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, r)
		if rec.Code < 400 {
			select {
			case release <- rec.Code:
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Second):
				http.Error(w, "save was never released", 500)
				return
			}
		}
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		if rec.Body.Len() > 0 {
			_, _ = w.Write(rec.Body.Bytes())
		}
	})
}

// Hold only successful save acknowledgments. Live state events and reads keep flowing.
const delayUIAck = `<script>(()=>{
 const replies=[];
 window.WebSocket=class extends WebSocket {
  saves=new Set();
  send(data){
   const cmd=JSON.parse(data);
   if(cmd.op==='ui' && ['chat_edit','chat_clear','chat_steer','chat_queued_steer','page_message','task_message'].includes(cmd.mode))this.saves.add(cmd.id);
   super.send(data);
  }
  set onmessage(receive){super.onmessage=e=>{
   const f=JSON.parse(e.data);
   if(f.event==='ui_result'&&this.saves.delete(f.id)&&f.data.status===204)replies.push(()=>receive.call(this,e));
   else receive.call(this,e);
  }}
 };
 window.releaseUIAck=async()=>{
  for(let i=0;i<100&&!replies.length;i++)await new Promise(r=>setTimeout(r,20));
  if(!replies.length)throw Error('missing WebSocket save acknowledgment');
  replies.shift()();
 };
})();</script>`

const releaseLiveSave = `
 const releaseSave=async()=>{
   const status=await (await fetch('/release-save')).text();
   if(status!=='204')throw Error('expected live save acknowledgment, got '+status);
 };
`

func liveChatWithPendingEdits(t *testing.T) (string, *TestContext, *models.Execution, *models.ThreadInput, *models.ThreadInput) {
	t.Helper()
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
	tc := testContextFromHandler(t, env, stores)
	tc.handler.SetChatBroadcaster(events.NewChatBroadcaster())
	tc.handler.SetExecutionStreamHub(events.NewExecutionStreamHub())
	first := createChatStreamExecution(t, tc, models.ExecCompleted, models.StatusCompleted, "visible-reply", "")
	active := createRunningChatStreamExecution(t, tc, "partial")
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: "default", RunExecutionID: active.ID, AgentConfigID: active.AgentConfigID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "queued follow-up"}
	require.NoError(t, tc.handler.threadInputRepo.CreateQueued(targetOwnerContext(t), queued))
	steering := &models.ThreadInput{Scope: models.ThreadInputScopeChat, ProjectID: "default", RunExecutionID: active.ID, AgentConfigID: active.AgentConfigID, InputMode: models.ThreadInputModeSteering, InputStatus: models.ThreadInputPending, TurnID: active.ID, ExpectedTurnID: active.ID, Content: "pending steering"}
	require.NoError(t, tc.handler.threadInputRepo.CreateSteeringForActiveExecution(targetOwnerContext(t), steering, active.ID))
	return chrome, tc, first, queued, steering
}

func TestBrowserFunctional_LiveWebSocketBrowserChatMessageAuthor(t *testing.T) {
	for _, test := range []struct {
		enabled        bool
		source, author string
	}{
		{true, "web", "alice"},
		{false, "web", "alice"},
		{true, "slack", "alice · Slack (Alice S)"},
		{false, "slack", "alice · Slack (Alice S)"},
	} {
		enabled := test.enabled
		t.Run(fmt.Sprintf("%s/auth=%t", test.source, enabled), func(t *testing.T) {
			chrome, tc, first, _, _ := liveChatWithPendingEdits(t)
			if enabled {
				cfg := auth.Config{Enabled: true, Username: "viewer", Password: "password", SessionSecret: "chat-author-test"}.Normalized()
				tc.handler.SetAuthConfig(cfg)
				token, err := cfg.SignToken(time.Now())
				require.NoError(t, err)
				tc.echo.Pre(func(next echo.HandlerFunc) echo.HandlerFunc {
					return func(c echo.Context) error {
						c.Request().AddCookie(&http.Cookie{Name: cfg.CookieName, Value: token})
						return next(c)
					}
				})
			}
			tc.echo.POST("/teammate-message", func(c echo.Context) error {
				ctx := c.Request().Context()
				task := &models.Task{ProjectID: "default", Title: "Teammate", Prompt: "Teammate message", Category: models.CategoryChat, Status: models.StatusRunning}
				if err := tc.taskRepo.Create(ctx, task); err != nil {
					return err
				}
				x := &models.Execution{TaskID: task.ID, AgentConfigID: first.AgentConfigID, Status: models.ExecRunning, PromptSent: task.Prompt, AuthorUserID: models.BootstrapUserID, AuthorName: test.author}
				if err := tc.execRepo.Create(ctx, x); err != nil {
					return err
				}
				tc.handler.publishChatEvent(events.ChatEvent{Type: events.ChatNewMessage, ProjectID: task.ProjectID, TaskID: task.ID, ExecID: x.ID, Source: test.source, Message: x.PromptSent, AuthorName: x.AuthorName})
				return c.NoContent(http.StatusNoContent)
			})
			runner := fmt.Sprintf(`<script>window.addEventListener('load',async()=>{
 const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout '+fn)};
 let result='pass';
 try {
  await wait(()=>window._sidebarSSE?.taskQueue && window._chatLiveEventHandlers);
  let received=false, bubble, id;
  window.addEventListener('sse-chat-live-event',({detail})=>{
   if(detail.type!=='chat_new_message' || detail.message!=='Teammate message') return;
   // Inspect the live insert before a history refresh can replace it.
   id='chat-execution-'+detail.exec_id;
   bubble=document.getElementById(id)?.querySelector('.chat-bubble-user-msg');
   received=true;
  });
  await fetch('/teammate-message',{method:'POST'});
  await wait(()=>received);
  if(bubble?.querySelector('.chat-bubble-inner')?.textContent!=='Teammate message') throw Error('missing live message');
  const enabled=%t, author=%q, source=%q;
  const label=bubble.querySelector('.chat-message-author');
  if(enabled){
   if(label?.textContent!==author || !label.offsetHeight || getComputedStyle(label).opacity!=='0.75') throw Error('incorrect author or styling: '+bubble.outerHTML);
  }else if(label || bubble.textContent!==(source==='web' ? '' : source)+'Teammate message') throw Error('unexpected user label: '+bubble.outerHTML);
  const html=await (await fetch(location.href)).text();
  const saved=new DOMParser().parseFromString(html,'text/html').getElementById(id)?.querySelector('.chat-bubble-user-msg');
  if(!saved || (enabled ? saved.querySelector('.chat-message-author')?.textContent.trim()!==author : saved.textContent.trim()!=='Teammate message')) throw Error('incorrect saved bubble: '+saved?.outerHTML);
 }catch(e){result=String(e)}
 await fetch('/browser-result',{method:'POST',body:result});
 });</script>`, enabled, test.author, test.source)
			runLiveProjectBrowser(t, chrome, tc.echo, "/chat", "default", runner)
		})
	}
}

func TestBrowserFunctional_LiveWebSocketBrowserChatSteering(t *testing.T) {
	chrome, tc, _, queued, _ := liveChatWithPendingEdits(t)
	runner := `<script>window.addEventListener('load',async()=>{` + `const releaseSave=window.releaseUIAck;` + `
 const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout '+fn)};
 const find=s=>document.querySelector(s), codes=[];let result='pass';
 try{
  const row='#thread-input-` + queued.ID + `';
  await wait(()=>window._sidebarSSE?.taskQueue && find(row) && find("#chat-form")._captureChatSubmission && find("#chat-form-primary-action")?.dataset.activeTurnId);
  document.body.addEventListener('htmx:beforeRequest',e=>{const xhr=e.detail.xhr;if(e.detail.requestConfig.path.includes('/steer')) xhr.addEventListener('loadend',()=>codes.push(xhr.status))});
  // Focusing the editor can trigger a fresh steering access check. Wait for
  // both permission and destination readiness immediately before the shortcut.
  const form=find('#chat-form'), input=form.querySelector('[name=message]');
  input.focus();input.value='direct steer';input.dispatchEvent(new Event('input',{bubbles:true}));
  await wait(()=>form.dataset.steeringAccess==='allowed' && !form._composerSendBlocked());
  input.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',ctrlKey:true,metaKey:true,bubbles:true,cancelable:true}));
  await wait(()=>find('#pending-thread-inputs').textContent.includes('direct steer'));
  await releaseSave();await wait(()=>codes.length===1 && input.value==='');
  await wait(()=>find(row+' [hx-post*="/steer"]:enabled'));
  find(row+' [hx-post*="/steer"]').click();
  await wait(()=>find(row)?.dataset.inputMode==='steering');
  await releaseSave();await wait(()=>codes.length===2);
  if(codes.join()!=='204,204')throw Error('steering responses '+codes);
  if(document.querySelectorAll('#pending-thread-inputs [data-input-mode=steering]').length!==3)throw Error('unexpected steering row count');
 }catch(e){result=String(e)+' codes='+codes}
 await fetch('/browser-result',{method:'POST',body:result});
 });</script>`
	runLiveProjectBrowser(t, chrome, tc.echo, "/chat", "default", runner)
}

func TestBrowserFunctional_LiveWebSocketBrowserChatSaveOverlap(t *testing.T) {
	chrome, tc, _, queued, steering := liveChatWithPendingEdits(t)
	tc.echo.POST("/later", func(c echo.Context) error {
		ctx := c.Request().Context()
		task := &models.Task{ProjectID: "default", Title: "Later", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: "stream"}
		if err := tc.taskRepo.Create(ctx, task); err != nil {
			return err
		}
		x := &models.Execution{TaskID: task.ID, AgentConfigID: queued.AgentConfigID, Status: models.ExecRunning, PromptSent: "stream"}
		if err := tc.execRepo.Create(ctx, x); err != nil {
			return err
		}
		tc.handler.publishChatEvent(events.ChatEvent{Type: events.ChatNewMessage, ProjectID: "default", TaskID: x.TaskID, ExecID: x.ID, Message: "stream", Source: "web"})
		return c.String(200, x.ID)
	})
	runner := `<script>window.addEventListener('load',async()=>{` + `const releaseSave=window.releaseUIAck;` + `
 const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout '+fn)};
 const find=s=>document.querySelector(s);let result='pass';
 try{
  await wait(()=>window._sidebarSSE?.taskQueue && find('#pending-thread-inputs')?.textContent.includes('queued follow-up'));
  for(const id of ['` + queued.ID + `','` + steering.ID + `']){
   const preview=()=>document.getElementById('thread-input-'+id)?.querySelector('[data-pending-input-content]');
   await window.editPendingThreadInput(preview());await wait(()=>find('#pending-input-editor ov-editor'));
   find('#pending-input-editor ov-editor').value='FirstEdit';
   find('#pending-input-editor [type=submit]').click();
   await wait(()=>preview()?.textContent==='FirstEdit');
   const post=async(action,body)=>{
    const response=await fetch('/thread-inputs/'+id+'/'+action+'?project_id=default',{method:'POST',body:new URLSearchParams({...body,edit_token:'seconduser'})});
    if(!response.ok)throw Error(action+' '+response.status);
   };
   await post('edit-hold',{});
   await post('edit',{content:'SecondEdit',resume:'true'});
   await wait(()=>preview()?.textContent==='SecondEdit');
   await releaseSave();await wait(()=>!find('#pending-input-editor'));
   if(preview()?.textContent!=='SecondEdit')throw Error('late response reverted '+id);
  }
  const done=new Promise(resolve=>find('[hx-delete^="/chat/history"]').addEventListener('htmx:afterRequest',resolve,{once:true}));
  find('[hx-delete^="/chat/history"]').click();
  await wait(()=>find('#clear_chat_confirm_modal').open);
  find('#clear_chat_confirm_modal').close('confirm');
  await wait(()=>find('#chat-messages [data-chat-empty-state]'));
  const id=await(await fetch('/later',{method:'POST'})).text();
  const visible=()=>!!find('[data-exec-id="'+id+'"]')||!!document.getElementById('chat-execution-'+id);
  await wait(visible);await releaseSave();await done;
  if(!visible())throw Error('late clear removed new message');
 }catch(e){result=String(e)}
 await fetch('/browser-result',{method:'POST',body:result});
 });</script>`
	runLiveProjectBrowser(t, chrome, tc.echo, "/chat", "default", runner)
}

func TestBrowserFunctional_LiveWebSocketBrowserClearChatAcrossTabs(t *testing.T) {
	chrome, tc, first, queued, steering := liveChatWithPendingEdits(t)
	out := make(chan string, 1)
	ready := make(chan struct{}, 1)
	script := `<script>window.addEventListener('load',async()=>{
 const check=(value,msg)=>{if(!value)throw Error(msg)};
 const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout '+fn)};
 const reply=()=>document.getElementById('chat-execution-` + first.ID + `');
 const queue=()=>document.getElementById('pending-thread-inputs');
 let result='pass';
 try {
  await wait(()=>window._sidebarSSE?.taskQueue && reply() && queue()?.textContent.includes('queued follow-up'));
  const draft=document.getElementById('message-input');
  const session=document.querySelector('#chat-form [name=attachment_session_id]');
  draft.value='unsent';draft.dispatchEvent(new Event('input',{bubbles:true}));
  session.value='pending-upload';
  window.dispatchEvent(new CustomEvent('sse-chat-live-event',{detail:{type:'chat_history_cleared',project_id:'other'}}));
  check(reply(),'other project cleared this chat');
  const preview=id=>document.getElementById('thread-input-'+id)?.querySelector('[data-pending-input-content]');
  const queued=preview('` + queued.ID + `'), steering=preview('` + steering.ID + `');
  check(queued && steering,'missing pending rows');
  await fetch('/ready');
  await wait(()=>queued.textContent==='revised queue' && steering.textContent==='revised steering');
  check(queued.isConnected && steering.isConnected,'pending rows replaced');
  check(queued.dataset.pendingInputOriginal==='revised queue' && steering.dataset.pendingInputOriginal==='revised steering','stale editor text');
  await fetch('/ready');
  await wait(()=>document.querySelector('#chat-messages [data-chat-empty-state]'));
  check(!reply()&&!queue()?.children.length,'stale messages');
  check(document.querySelector('#chat-form-primary-action .chat-send-button'),'missing Send');
  check(draft.isConnected&&draft.value==='unsent','draft lost');
  check(session.isConnected&&session.value==='pending-upload','attachment session lost');
 } catch(e){result=String(e)}
 await fetch('/result?value='+encodeURIComponent(result));
});</script></body>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/ready":
			ready <- struct{}{}
			w.WriteHeader(204)
		case "/result":
			out <- r.URL.Query().Get("value")
			w.WriteHeader(204)
		case "/chat":
			rec := httptest.NewRecorder()
			tc.echo.ServeHTTP(rec, r)
			w.Header().Set("Content-Type", "text/html")
			fmt.Fprint(w, strings.Replace(rec.Body.String(), "</body>", script, 1))
		default:
			tc.echo.ServeHTTP(w, r)
		}
	}))
	defer server.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--user-data-dir="+t.TempDir(), server.URL+"/chat?project_id=default")
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	select {
	case <-ready:
	case res := <-out:
		t.Fatal(res)
	case <-time.After(10 * time.Second):
		t.Fatal("startup timeout")
	}
	for id, content := range map[string]string{queued.ID: "revised queue", steering.ID: "revised steering"} {
		rec := htmxPost(tc.echo, "/thread-inputs/"+id+"/edit", url.Values{"content": {content}, "resume": {"true"}})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}
	select {
	case <-ready:
	case res := <-out:
		t.Fatal(res)
	case <-time.After(8 * time.Second):
		t.Fatal("pending edits did not arrive")
	}
	rec := htmxDelete(tc.echo, "/chat/history?project_id=default")
	require.Equal(t, 200, rec.Code)
	require.NotContains(t, rec.Body.String(), "visible-reply")
	select {
	case res := <-out:
		require.Equal(t, "pass", res)
	case <-time.After(8 * time.Second):
		t.Fatal("no browser result")
	}
}

func TestBrowserFunctional_LiveWebSocketBrowserInspectorRemoteEdits(t *testing.T) {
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
	env.Handler.SetAgentRepo(stores.Agents)
	agent := createRichTaskUIAgent(t, stores.Agents, "Inspector runner")
	task := createTask(t, env.Handler, "default", "Remote inspector edits", func(tk *models.Task) { tk.Category = models.CategoryBacklog })
	path := "/tasks/" + task.ID
	// Use a separate HTTP client so the browser only sees the task feed.
	env.Echo.POST("/remote-edit", func(c echo.Context) error {
		rec := htmxPatch(env.Echo, path+"/details/property?project_id=default", url.Values{"field": {c.FormValue("field")}, "value": {c.FormValue("value")}})
		return c.NoContent(rec.Code)
	})
	runner := `<script>window.addEventListener('load',async()=>{
 const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout '+fn)};
 const edit=async(field,value)=>{if(!(await fetch('/remote-edit',{method:'POST',body:new URLSearchParams({field,value})})).ok)throw Error('failed '+field)};
 const prompt=document.querySelector('#task-prompt-panel button');
 const dialog=document.getElementById('task-detail-text-editor'), text=dialog.querySelector('ov-editor');
 let result='pass';
 try {
  await wait(()=>window._sidebarSSE?.taskQueue);
  const priority=document.querySelector('[data-detail-property="priority"]');
  priority.click();
  document.querySelector('[data-options="priority"] button[data-value="4"]').click();
  if(priority.dataset.value!=='4')throw Error('priority did not change immediately');
  const chooseProperty=(field,value)=>{
   const row=document.querySelector('[data-detail-property="'+field+'"]');
   row.click();
   const option=document.querySelector('[data-options="'+field+'"] button[data-value="'+value+'"]');
   if(!option)throw Error('missing '+field+' option '+value);
   option.click();
   if(row.dataset.value!==value)throw Error('delayed '+field);
  };
  chooseProperty('agent_definition_id','` + agent.ID + `');
  chooseProperty('category','active');
  chooseProperty('git_auto_action','merge');
  chooseProperty('git_auto_trigger','goal_achieved');
  const feed=()=>window.openVibelyTasks.tasks.get(document.getElementById('task-detail-content').dataset.taskId);
  await wait(()=>feed()?.agent_id==='` + agent.ID + `' && feed().category==='active');
  await wait(()=>feed()?.priority===4&&feed().git_auto_trigger==='goal_achieved'&&feed().git_auto_action==='merge');
  chooseProperty('git_auto_trigger','completion');chooseProperty('git_auto_action','off');
  await wait(()=>feed()?.git_auto_action==='off'&&feed().git_auto_trigger==='completion');
  prompt.click(); text.value='unsaved draft';
  await edit('prompt','Remote prompt');
  await wait(()=>prompt.dataset.value==='Remote prompt');
  if(!dialog.open||text.value!=='unsaved draft')throw Error('lost draft');
  dialog.close(); prompt.click();
  await wait(()=>dialog.open&&text.value==='Remote prompt'); dialog.close();
  const action=document.querySelector('[data-detail-property="git_auto_action"]');
  const trigger=document.querySelector('[data-detail-property="git_auto_trigger"]');
  const settings=document.querySelector('[data-git-settings]');
  for(const [field,when] of [['auto_merge','completion'],['auto_merge_on_goal_achieved','goal_achieved']]){
   await edit(field,true);
   await wait(()=>action.dataset.value==='merge'&&trigger.dataset.value===when&&!settings.hidden);
   await edit(field,false);
   await wait(()=>action.dataset.value==='off'&&trigger.dataset.value==='completion'&&settings.hidden);
  }
  for(const [field,value,label] of [
   ['git_auto_action','merge','Auto-merge'],
   ['git_auto_trigger','goal_achieved','Goal achieved'],
   ['git_auto_trigger','completion','Successful completion'],
   ['git_auto_action','create_pr','Create PR'],
   ['git_auto_action','off','Off']
  ]){
   const row=document.querySelector('[data-detail-property="'+field+'"]');
   if(!row)throw Error('missing Git property '+field);
   await edit(field,value);
   await wait(()=>row.dataset.value===value&&row.querySelector('[data-property-label]').textContent===label);
  }
  const prefix='🙂'.repeat(300);
  for(const suffix of ['first','second']){
   await edit('prompt',prefix+suffix);
   await wait(()=>window.openVibelyTasks.tasks.get(document.getElementById('task-detail-content').dataset.taskId)?.prompt===prefix);
   prompt.click(); await wait(()=>dialog.open&&text.value===prefix+suffix); dialog.close();
  }
 }catch(e){result=String(e)}
 await fetch('/browser-result',{method:'POST',body:result});
});</script>`
	app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == path+"/details/property" || r.URL.Path == "/api/system/update" || r.URL.Path == "/api/system/health" {
			t.Errorf("unexpected HTTP request: %s", r.URL.Path)
		}
		env.Echo.ServeHTTP(w, r)
	})
	runLiveProjectBrowser(t, chrome, app, path, task.ProjectID, runner)
}

func TestBrowserFunctional_LiveWebSocketBrowserTaskPanels(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b, taskGoals: true})
	task := createTask(t, env.Handler, "default", "Live task panels", func(tk *models.Task) { tk.Category = models.CategoryBacklog })
	app := env.Echo
	path := "/tasks/" + task.ID
	query := "?project_id=default&from=task-panel"
	// Simulate the other computer. Only return the status to the viewing browser.
	app.POST("/other/:action", func(c echo.Context) error {
		var rec *httptest.ResponseRecorder
		switch c.Param("action") {
		case "goal":
			rec = htmxPost(app, path+"/goal"+query, url.Values{"goal": {"Verify all tests"}})
		case "pause", "clear":
			rec = htmxPost(app, path+"/goal/"+c.Param("action")+query, nil)
		case "tool-enable", "tool-disable":
			chain := &models.ChainConfiguration{Enabled: c.Param("action") == "tool-enable", Trigger: "on_completion", ChildTitle: "Tool child"}
			summary := service.ExecuteTaskEdits(c.Request().Context(), []service.TaskEditRequest{{ID: task.ID, Chain: chain}}, task.ProjectID, env.Handler.taskSvc, nil, "")
			if !strings.Contains(summary, "[TASK_EDITED:"+task.ID+"]") {
				return c.NoContent(500)
			}
			return c.NoContent(200)
		case "chain", "disable":
			rec = htmxPut(app, path+"/chain"+query, url.Values{"chain_enabled": {fmt.Sprint(c.Param("action") == "chain")}, "chain_trigger": {"on_completion"}, "chain_child_category": {"backlog"}})
		case "schedule":
			rec = htmxPost(app, path+"/schedule"+query, url.Values{"run_at": {futureScheduleFormTime().Format("2006-01-02T15:04")}, "repeat_type": {"weekly"}, "repeat_interval": {"1"}})
		case "toggle", "delete":
			rows, err := env.ScheduleRepo.ListByTask(c.Request().Context(), task.ID)
			if err != nil || len(rows) != 1 {
				return c.NoContent(500)
			}
			endpoint := "/schedules/" + rows[0].ID
			if c.Param("action") == "toggle" {
				rec = htmxPost(app, endpoint+"/toggle"+query, nil)
			} else {
				rec = htmxDelete(app, endpoint+query)
			}
		default:
			return c.NoContent(404)
		}
		return c.NoContent(rec.Code)
	})
	runner := `<script>window.addEventListener('load',async()=>{
 const wait=async fn=>{for(let i=0;i<200;i++){if(fn())return;await new Promise(r=>setTimeout(r,25))}throw Error('timeout '+fn)};
 const edit=async action=>{if(!(await fetch('/other/'+action,{method:'POST'})).ok)throw Error('failed '+action)};
 const find=s=>document.querySelector(s), goal=()=>find('#task-goal-panel button'),chain=()=>find('[data-chain-toggle]'),schedule=()=>find('#task-schedule-panel [aria-label="Schedule enabled"]');
 let result='pass';
 try {
  await wait(()=>window._sidebarSSE?.taskQueue);
  ` + releaseLiveSave + `
  goal().click();const first=find('#task-detail-text-editor');
  const invalid='x'.repeat(2001);
  first.querySelector('ov-editor').value=invalid;first.querySelector('[type=submit]').click();
  await wait(()=>first.querySelector('[data-editor-error]').textContent);
  if(!first.open||first.querySelector('ov-editor').value!==invalid)throw Error('rejection lost goal draft');
  first.querySelector('ov-editor').value='First goal';first.querySelector('[type=submit]').click();
  await wait(()=>goal().dataset.value==='First goal');
  await edit('goal'); await wait(()=>goal().dataset.value==='Verify all tests');
  await releaseSave();await wait(()=>!first.open);
  if(goal().dataset.value!=='Verify all tests')throw Error('late save reverted goal');
  goal().click();const dialog=find('#task-detail-text-editor'),text=dialog.querySelector('ov-editor');text.value='draft';
  await edit('pause');await wait(()=>goal().dataset.goalStatus==='paused');
  if(!dialog.open||text.value!=='draft')throw Error('lost draft');dialog.close();
  await edit('clear');await wait(()=>goal().dataset.value==='');
  await edit('chain');await wait(()=>chain().checked);
  find('[data-chain-card] [data-chain-open]').click();const editor=find('#task-chain-editor');
  if(!editor.open)throw Error('inactive follow-up editor');
  await edit('disable');await edit('schedule');await wait(()=>schedule()?.checked);
  if(!editor.open||!editor.isConnected)throw Error('lost follow-up editor');editor.close();
  await wait(()=>!chain().checked);
  await edit('tool-enable');await wait(()=>chain().checked);
  await edit('tool-disable');await wait(()=>!chain().checked);
  // Simulate stale controls left by a disconnect, with no new change event.
  goal().dataset.value='outdated';chain().checked=true;schedule().checked=false;
  window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));
  await wait(()=>goal().dataset.value===''&&!chain().checked&&schedule()?.checked);
  await edit('toggle');await wait(()=>schedule()?.checked===false);
  await edit('delete');await wait(()=>!schedule()&&find('#task-schedule-panel [data-schedule-empty]'));
 }catch(e){result=String(e)}
 await fetch('/browser-result',{method:'POST',body:result});
});</script>`
	runLiveProjectBrowser(t, chrome, delayLiveSave(app), path, task.ProjectID, runner)
}

func TestBrowserFunctional_LiveWebSocketBrowserReviewComments(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	h, app, repo, exec, _, id := setupReviewHandler(t)
	ctx := testOrgContext(t)
	task, err := h.taskRepo.GetByID(ctx, id)
	require.NoError(t, err)
	path := "/tasks/" + id
	query := "?project_id=" + task.ProjectID
	ex := &models.Execution{TaskID: id, Status: models.ExecCompleted}
	require.NoError(t, exec.Create(ctx, ex))
	require.NoError(t, exec.UpdateDiffOutput(ctx, ex.ID, "diff --git a/main.go b/main.go\n--- a/main.go\n+++ b/main.go\n@@ -1 +1,2 @@\n-old\n+new\n+more\n"))
	comment := &models.ReviewComment{TaskID: id, FilePath: "main.go", LineNumber: 1, LineType: "new", CommentText: "PriorText", ReviewedBy: "user"}
	require.NoError(t, repo.Create(ctx, comment))
	// Only the other client receives the mutation response HTML.
	app.POST("/other/:op", func(c echo.Context) error {
		var rec *httptest.ResponseRecorder
		switch c.Param("op") {
		case "add":
			rec = htmxPost(app, path+"/reviews"+query, url.Values{"file_path": {"main.go"}, "line_number": {"2"}, "line_type": {"new"}, "comment_text": {"AddedText"}})
		case "edit", "again":
			rec = htmxPatch(app, "/reviews/"+comment.ID+query, url.Values{"comment_text": {"RevisedText" + c.Param("op")}})
		case "delete":
			rec = htmxDelete(app, "/reviews/"+comment.ID+query)
		default:
			return c.NoContent(404)
		}
		return c.NoContent(rec.Code)
	})
	runner := `<script>window.addEventListener('load',async()=>{
 const pause=ms=>new Promise(r=>setTimeout(r,ms));
 const wait=async f=>{for(let i=0;i<100;i++){if(f())return;await pause(50)}throw Error('timeout '+f)};
 const find=s=>document.querySelector(s), view=()=>find('#diff-viewer')?.innerText||'';
 const count=n=>find('[data-change-comments]')?.textContent.startsWith(n+' ')&&find('[data-review-comment-count]')?.textContent===String(n);
 const change=async k=>{let r=await fetch('/other/'+k,{method:'POST'});if(!r.ok)throw Error(k+r.status)};
 let result='pass';
 try {
  await wait(()=>window._sidebarSSE?.taskQueue&&find('[data-change-comments]')?.textContent.includes('1 comment'));
  find('[data-review-changes]').click();
  await wait(()=>view().includes('PriorText'));
  await change('edit');await wait(()=>view().includes('RevisedText')&&!view().includes('PriorText'));
  find('#diff-viewer .review-comment-text').click();
  const first=find('.review-comment-textarea');first.value='draft';
  await change('again');await wait(()=>first.closest('tr')?.dataset.originalText==='RevisedTextagain');
  if(first.value!=='draft')throw Error('edit overwritten');
  find('.review-cancel-btn').click();await wait(()=>view().includes('RevisedTextagain'));
  find('#diff-viewer .review-comment-text').click();
  const draft=find('.review-comment-textarea');draft.value='unsaved draft';
  await change('add');await wait(()=>count(2)&&view().includes('AddedText'));
  await change('delete');await wait(()=>count(1));
  if(!draft.isConnected||draft.value!=='unsaved draft')throw Error('lost draft');
  find('.review-cancel-btn').click();
  if(view().includes('RevisedText')||!view().includes('AddedText'))throw Error('cancel restored a deleted comment');
 }catch(e){result=String(e)+' '+view().slice(0,300)}
 await fetch('/browser-result',{method:'POST',body:result});
});</script>`
	runLiveProjectBrowser(t, chrome, app, path, task.ProjectID, runner)
}

func TestBrowserFunctional_LiveWebSocketBrowserAgentChanges(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	t.Setenv("HOME", t.TempDir())
	b := events.NewBroadcaster()
	s := teststores.New(t, teststores.WithBroadcaster(b))
	env := wireTestHandler(t, s.Stores, testHandlerOptions{broadcaster: b})
	env.Handler.SetAgentRepo(s.Agents)
	runner := `<script>window.addEventListener('load',async()=>{
 let result='pass';
 const wait=async (label, predicate)=>{
   for(let i=0;i<120;i++) { if(predicate())return; await new Promise(r=>setTimeout(r,50)); }
   throw Error('timeout waiting for '+label);
 };
 const card=()=>document.querySelector('#agents-card-list [data-agent-name="LiveAmber"][data-agent-description]');
 // Submit without applying the response, as if another browser made the change.
 const mutate=async(method,path,description)=>{
   const body=new URLSearchParams({name:'LiveAmber',description,model:'inherit',system_prompt:'Test',tools_json:'["Read"]',plugins_json:'[]',skills_json:'[]',mcp_servers_json:'[]'});
   const response=await fetch('/agents'+path+'?project_id=default',{method,headers:{'HX-Request':'true'},body});
   if(!response.ok)throw Error(method+' '+response.status+' '+(await response.text()).slice(0,180));
 };
 try{
   await wait('live connection',()=>window._sidebarSSE?.taskQueue);
   const modal=document.getElementById('agent_modal'), draft=document.getElementById('agent_description');
   ` + releaseLiveSave + `
   openNewAgentModal();
   document.getElementById('agent_name').value='FirstAgent';
   document.getElementById('agent_system_prompt').value='Review my code';
   draft.value='Review';
   await wait('form ready',()=>canSubmitAgentForm());
   document.getElementById('agent_form').requestSubmit();
   await wait('first agent',()=>document.querySelector('[data-agent-name="FirstAgent"]'));
   await mutate('POST','','Initial');
   await wait('creation',()=>card()?.dataset.agentDescription==='Initial');
   await releaseSave();await wait('editor closed',()=>!modal.open);
   if(!card())throw Error('late save removed newer agent');
   openNewAgentModal();draft.value='Unsaved edit';
   const path='/'+card().dataset.agentId;
   await mutate('PUT',path,'Updated');
   await wait('edit',()=>card()?.dataset.agentDescription==='Updated');
   await mutate('DELETE',path,'');
   await wait('deletion',()=>!card());
   if(!modal.open||!draft.isConnected||draft.value!=='Unsaved edit')throw Error('lost agent draft');
   if(!canSubmitAgentForm())throw Error('previous close disabled the reopened form');
 }catch(e){result=String(e)}
 await fetch('/browser-result',{method:'POST',body:result});
});</script>`
	runLiveProjectBrowser(t, chrome, delayLiveSave(env.Echo), "/agents", "default", runner)
}
