package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestPaneBootstrapHTTP(t *testing.T) {
	h, app, configs := setupTestHandler(t)
	agent := createAgent(t, configs)
	task := createTask(t, h, "default", `OV_THREAD <script>bad()</script>`, func(task *models.Task) {
		task.Category = models.CategoryCompleted
		task.Status = models.StatusCompleted
	})
	ctx := targetOwnerContext(t)
	for i := 0; i < 7; i++ {
		ex := createExec(t, h, task.ID, agent.ID, func(ex *models.Execution) {
			ex.Status = models.ExecCompleted
			ex.IsFollowup = i > 0
			ex.PromptSent = "follow up"
			ex.StartedAt = time.Unix(int64(i+1), 0)
		})
		require.NoError(t, h.execRepo.Complete(ctx, ex.ID, models.ExecCompleted, fmt.Sprint("reply-", i), "", 0, 0))
		if i == 6 {
			require.NoError(t, h.attachmentRepo.Create(ctx, &models.Attachment{TaskID: task.ID, ExecutionID: ex.ID, FileName: "message.pdf", FilePath: "/missing/message.pdf", MediaType: "application/pdf", FileSize: 1}))
		}
	}
	require.NoError(t, h.attachmentRepo.Create(ctx, &models.Attachment{TaskID: task.ID, FileName: "panel.pdf", FilePath: "/missing/panel.pdf", MediaType: "application/pdf", FileSize: 1}))
	modelsRead := &snapshotModelStore{LLMConfigStore: h.llmConfigRepo}
	h.llmConfigRepo = modelsRead
	projects := &snapshotProjectStore{ProjectStore: h.projectRepo}
	h.projectRepo = projects
	get := func(version, panel string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"?project_id=default&task_pane=1&limit=100", nil)
		req.Header.Set("HX-Request", "true")
		req.Header.Set("X-Task-Pane", "1")
		req.Header.Set("X-OV-Pane-Version", version)
		req.Header.Set("X-OV-Inspector", panel)
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		return rec
	}
	rec := get("2", "")
	assertCode(t, rec, 200)
	require.Zero(t, modelsRead.reads)
	require.Zero(t, projects.reads)
	var first taskSnapshot
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &first))
	require.NotNil(t, first.Pane)
	require.NotContains(t, rec.Body.String(), `"options":`)
	require.Equal(t, task.ID, first.Pane.Task)
	require.Equal(t, task.Title, first.Pane.Title)
	require.Empty(t, first.HTML)
	require.Len(t, first.Pane.Messages, 5)
	require.Contains(t, first.Pane.Header, `data-earlier-loader="true"`)
	require.Contains(t, first.Pane.Messages[4].RichPrompt, "message.pdf")
	require.NotContains(t, rec.Body.String(), "panel.pdf")
	require.Equal(t, "reply-2", first.Pane.Messages[0].Output)
	files := get("", "attachments")
	assertCode(t, files, 200)
	require.Contains(t, files.Body.String(), "panel.pdf")
	require.NotContains(t, files.Body.String(), `id="task-detail-edit--`)
	require.Zero(t, modelsRead.reads)
	assertCode(t, get("", "unknown"), 400)
}

func TestLiveWebSocketFirstTaskPane(t *testing.T) {
	tc, server := liveTestServer(t)
	task := tc.CreateTask("default").WithCategory(models.CategoryActive).WithStatus(models.StatusRunning).Build()
	agent, err := tc.llmConfigRepo.GetDefault(targetOwnerContext(t))
	require.NoError(t, err)
	ex := tc.CreateExecution(task.ID, agent.ID).WithPromptSent("stream").Build()
	require.NoError(t, tc.handler.threadInputRepo.CreateQueued(targetOwnerContext(t), &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: task.ID, RunExecutionID: ex.ID, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "queued-first-open"}))
	client := dialLive(t, server.URL)
	cmd := liveCommand{Op: "task_snapshot", Mode: "open", TaskPane: true, ID: "first", ProjectID: task.ProjectID, TaskID: task.ID}
	client.send(t, cmd)
	data := client.next(t, cmd.ID, "done").Data.(map[string]any)
	pane := data["pane"].(map[string]any)
	require.Equal(t, task.ID, pane["task"])
	require.NotContains(t, pane, "options")
	require.Empty(t, data["html"])
	require.Contains(t, pane["pending"], "queued-first-open")
	require.Equal(t, ex.ID, pane["messages"].([]any)[0].(map[string]any)["id"])
	require.NotEmpty(t, pane["stop"])
	cmd.ID = "again"
	client.send(t, cmd)
	require.NotContains(t, client.next(t, cmd.ID, "done").Data.(map[string]any)["pane"], "template")
	cmd.Mode = "inspector"
	cmd.Panel = "details"
	cmd.ID = "details"
	client.send(t, cmd)
	details := client.next(t, cmd.ID, "done").Data.(map[string]any)["html"]
	require.Contains(t, details, "task-detail-metrics--")
	require.NotContains(t, details, "data-task-project")
	cmd.WorkspaceID = models.AllProjectsID
	cmd.ID = "all-details"
	client.send(t, cmd)
	require.Contains(t, client.next(t, cmd.ID, "done").Data.(map[string]any)["html"], "data-task-project")
	cmd.ProjectID = tc.CreateProject().Build().ID
	for _, mode := range []string{"open", "inspector"} {
		cmd.Mode = mode
		cmd.ID = "wrong-" + mode
		client.send(t, cmd)
		client.next(t, cmd.ID, "error")
	}
}

func TestTaskPaneFirstOpenInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	bus := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(bus))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus, taskGoals: true})
	h := env.Handler
	h.SetDesktopMode(true)
	agent := createAgent(t, env.LLMConfigRepo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
	var ids []string
	for _, title := range []string{`First OV_TASK <b>`, "Second", "Delayed", "Fallback", "Retry"} {
		task := createTask(t, h, "default", title, func(task *models.Task) { task.Category = models.CategoryBacklog })
		if title == "Delayed" {
			require.NoError(t, h.taskRepo.UpdateAgentID(targetOwnerContext(t), task.ID, models.TaskModelDefault))
		}
		if title == "Fallback" {
			effort, tier := "high", "priority"
			require.NoError(t, h.taskRepo.SetModelOverrides(targetOwnerContext(t), task.ID, *agent, &effort, &tier))
		}
		if title == "Second" {
			ctx := targetOwnerContext(t)
			ex := createExec(t, h, task.ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecRunning; ex.PromptSent = "From the transcript" })
			require.NoError(t, h.execRepo.Complete(ctx, ex.ID, models.ExecCompleted, "Answer <b>literal</b>", "", 0, 0))
			require.NoError(t, h.attachmentRepo.Create(ctx, &models.Attachment{TaskID: task.ID, ExecutionID: ex.ID, FileName: "message.pdf", FilePath: "/missing/message.pdf", MediaType: "application/pdf", FileSize: 1}))
		}
		ids = append(ids, task.ID)
	}
	raw, _ := json.Marshal(ids)
	runner := `<script>addEventListener('load',async()=>{
 const [a,b,c,d,retryID]=` + string(raw) + `, wait=async fn=>{for(let i=0;i<400;i++){if(fn())return;await new Promise(r=>setTimeout(r,15))}throw Error('timeout '+fn)},assert=(ok,label)=>{if(!ok)throw Error(label)};
 const click=id=>document.querySelector('[data-task-list-row="'+id+'"]').click(),root=id=>document.querySelector('[data-task-pane-slot="'+id+'"]:not([hidden]) [data-task-pane]'),input=id=>root(id)?.querySelector('[name=message]');
 let result='pass';try{
 await wait(()=>window.openVibelyLive?.taskPanes && window.openVibelyTasks?.tasks.has(d));
 const template=document.getElementById('ov-task-pane-template').content;
 assert(template.querySelector('form.chat-input-container')&&!template.querySelector('script,style'),'prepared once at startup');
 const bind=window.ovBindTaskWorkspace;
 const watch=window.watchTaskCatalog;
 let resumeModels;
 window.watchTaskCatalog=(req,pane)=>pane?.dataset.taskId===a?new Promise(resolve=>resumeModels=()=>resolve(watch(req,pane))):watch(req,pane);
 const action={local_available:true,preferences:{mode:'local',method:'squash',local_branch:'main'}};
 let settings=0,fragments=0;
 const json=window.openVibelyJSON;
 window.openVibelyJSON=async(mode,path,opts,owner)=>{
  if(owner?.task_id===a){
   if(mode==='summary')return Response.json({files:1,insertions:2,deletions:0,review_comments:0,status:'completed',composer_action:action});
   if(mode==='git_settings'){settings++;return Response.json({preferences:action.preferences,local_branches:['main']});}
   if(mode==='git_local')return Response.json({merge_available:true});
  }
  return json(mode,path,opts,owner);
 };
 document.addEventListener('htmx:beforeRequest',e=>{if(e.detail.requestConfig.path.includes('composer_action=1'))fragments++});
 let dropped=false,reconnected=false;
 const send=WebSocket.prototype.send;
 WebSocket.prototype.send=function(payload){
  const cmd=JSON.parse(payload);
  if(!dropped && cmd.op==='task_snapshot' && cmd.mode==='open' && cmd.task_id===d){
   dropped=true;addEventListener('live-transport-connected',()=>reconnected=true,{once:true});this.close();return;
  }
  return send.call(this,payload);
 };
 const api=window.openVibelyLive,orig=api.paneSnapshot.bind(api),calls=[];let release;
 api.paneSnapshot=(ref,mode,options,signal)=>{
  calls.push([ref.task_id,mode,options]);if(ref.task_id===d&&mode==='inspector')return null;
  if(ref.task_id===retryID&&mode==='open')return null;
  const response=orig(ref,mode,options,signal);
  if(ref.task_id===c&&mode==='open')return response.then(data=>new Promise(resolve=>release=()=>resolve(data)));
  return response;
 };
 const shimmering=picker=>{
  const bar=getComputedStyle(picker,'::after');
  return picker.hasAttribute('data-picker-skeleton') && bar.backgroundImage.includes('gradient') &&
   Math.abs(parseFloat(bar.width)-picker.clientWidth)<1 && getComputedStyle(picker.querySelector('svg')).visibility==='hidden';
 };
 const opening=(id,title)=>{
  const slot=document.querySelector('[data-task-pane-slot="'+id+'"]:not([hidden])');
  const spinner=slot.querySelector('.task-pane-loading'), editor=slot.querySelector('[name=message]'), crumb=slot.querySelector('[data-breadcrumb-title]');
  assert(calls.some(([task,mode])=>task===id&&mode==='open'),'request not started');
  assert(crumb?.textContent===title&&crumb.getBoundingClientRect().height,'immediate title '+title);
  assert(editor?.disabled&&editor.closest('[inert]')&&editor.form.getBoundingClientRect().height&&!editor.form._chatInputInitialized,'visible inert composer');
  const model=editor.form.querySelector('.chat-model-select');
  if(id!==c){
   const assigned=openVibelyTasks.tasks.get(id).model;
   assert(assigned&&!model.hasAttribute('data-picker-skeleton')&&model.innerText.trim()===assigned,'missing assigned model '+assigned+' in '+model.outerHTML);
  }else assert(shimmering(model),'missing opening model shimmer '+title);
  assert(spinner?.getBoundingClientRect().height&&spinner.getBoundingClientRect().bottom<=editor.form.getBoundingClientRect().top+1,'spinner above composer');
  const box=spinner.getBoundingClientRect(), form=editor.form.getBoundingClientRect();
  const top=crumb.closest('[data-page-header]').getBoundingClientRect().bottom;
  assert(Math.abs(form.bottom-slot.getBoundingClientRect().bottom)<40,'loading composer not at bottom');
  assert(Math.abs((box.top+box.bottom-top-form.top)/2)<16,'spinner not centered in conversation');
  assert(!editor.form.hasAttribute('hx-post')&&!editor.form.dispatchEvent(new Event('submit',{bubbles:true,cancelable:true})),'premature send');
  return editor;
 };
 localStorage.setItem('task-inspector-width','460');
 click(a);const firstEditor=opening(a,'First OV_TASK <b>'),loadingBox=firstEditor.form.getBoundingClientRect();await wait(()=>input(a)?.closest('form')._chatInputInitialized);
 assert(!firstEditor.form.querySelector('[data-composer-server]').offsetWidth,'unexpected local-only picker');
 assert(firstEditor===input(a)&&!firstEditor.disabled&&!firstEditor.closest('[inert]')&&!root(a).querySelector('.task-pane-loading'),'first composer replaced');
 assert(Math.abs(firstEditor.form.getBoundingClientRect().bottom-loadingBox.bottom)<2,'composer moved after loading');
 assert(root(a).querySelector('ov-task-checklist').dataset.task===a,'checklist owner');
 const first=input(a).form, picker=first.querySelector('.chat-model-select');
 await wait(()=>resumeModels);
 assert(picker.disabled&&!picker.hasAttribute('data-picker-skeleton')&&picker.innerText.trim()===openVibelyTasks.tasks.get(a).model,'lost known model during catalog load '+picker.outerHTML);
 assert(first.dataset.modelCatalogPending==='true'&&first.querySelector('[id$="-primary-action"] button[type=submit]').disabled,'cold catalog send lock');
 resumeModels();window.watchTaskCatalog=watch;
 await wait(()=>picker._ovModels&&!first.dataset.modelCatalogPending);
 assert(!picker.disabled&&!picker.hasAttribute('data-picker-skeleton')&&getComputedStyle(picker.querySelector('svg')).visibility==='visible','model still loading');
 assert(first.elements.agent_id.value==='` + agent.ID + `'&&!picker.parentElement.querySelector('.chat-custom-select-options li[data-value="` + agent.ID + `"]'),'structured inherited selection');
 const git=()=>root(a).querySelector('[data-composer-changes-action] [data-changes-split]');
 await wait(()=>git());
 assert(!settings&&!fragments&&git().querySelector('[data-changes-primary]').textContent==='Squash merge','lazy Git action');
 const merge=git().querySelector('[data-merge-type=squash]');
 assert(merge.getAttribute('hx-post')==='/tasks/'+a+'/worktree/merge'&&root(a).querySelector(merge.getAttribute('hx-target')),'Git ownership');
 let attempted;
 const intercept=event=>{if(event.target===merge){attempted=event.detail;event.preventDefault()}};
 document.addEventListener('htmx:configRequest',intercept);
 git().querySelector('[data-changes-primary]').click();
 await wait(()=>attempted);
 document.removeEventListener('htmx:configRequest',intercept);
 assert(attempted.path.includes('/tasks/'+a+'/worktree/merge?project_id=default')&&attempted.parameters.merge_type==='squash'&&attempted.parameters.changes_target==='main','validated primary destination');
 git().querySelector('[data-changes-settings-toggle]').click();
 await wait(()=>settings===1&&git().querySelector('[data-changes-settings-toggle]').getAttribute('aria-expanded')==='true');
 git().querySelector('[data-changes-settings-toggle]').click();
 assert(root(a).querySelectorAll('[data-deferred-panel]').length===6,'eager panels');
 assert(root(a).querySelector('[data-breadcrumb-title]').textContent==='First OV_TASK <b>','title');
 const editor=input(a);editor.value='private draft';editor.dispatchEvent(new Event('input',{bubbles:true}));
 localStorage.setItem('task-inspector-open-'+b,'true');localStorage.setItem('task-inspector-tab-'+b,'schedules');
 click(b);const pendingB=opening(b,'Second'),before=pendingB.form.getBoundingClientRect();
 assert(pendingB.closest('[inert]').querySelector('[data-deferred-panel=schedules] [aria-label="Add schedule"]:disabled')?.offsetWidth,'saved Schedule layout');
 assert(!calls.some(([id,mode])=>id===b&&mode==='inspector'),'premature panel request');
 await wait(()=>input(b)&&root(b).querySelector('[id^=task-schedule-panel]'));
 const after=input(b).form.getBoundingClientRect();
 assert(Math.abs(before.left-after.left)<1&&Math.abs(before.width-after.width)<1,'saved panel shifted composer '+before.left+' -> '+after.left);
 assert(calls.some(([id,mode,opts])=>id===b&&mode==='open'&&!opts.pane_version)&&root(b).matches('[data-pane-clone]'),'template reuse');
 assert(bind===window.ovBindTaskWorkspace && !root(b).querySelector('[id^=task-thread-runtime-] script'),'shared runtime');
 const hasTranscript=()=>root(b)?.querySelector('[data-execution-pair]')?.innerHTML.includes('message.pdf');
 assert(hasTranscript(),'transcript attachment');
 assert(input(b).value!==editor.value && input(b).id!==editor.id,'composer isolation');
 const schedule=root(b).querySelector('[id^=task-schedule-panel]');root(b).querySelector('[data-tab=details]').click();
 const pendingDetails=root(b).querySelector('[data-deferred-panel=details]');
 assert(pendingDetails.querySelector('[inert] button:disabled').offsetWidth&&pendingDetails.textContent.includes('Priority'),'immediate Details');
 await wait(()=>root(b).querySelector('[id^=task-detail-metrics]'));
 root(b).querySelector('[data-tab=schedules]').click();assert(schedule.isConnected,'remounted schedule');
 localStorage.setItem('task-inspector-open-'+c,'true');
 click(c);const delayed=opening(c,'Delayed');assert(delayed.form.getBoundingClientRect().width===after.width,'pending Details width');await wait(()=>release);assert(opening(c,'Delayed')===delayed,'changed while waiting');click(a);release();await wait(()=>input(a));assert(input(a)===editor&&editor.value==='private draft','lost editor');
 assert(input(a).form.getBoundingClientRect().width===loadingBox.width,'abandoned panel kept space');
 const cache=openVibelyThreadCache,ref={project_id:'default',task_id:b};
 openVibelyTaskTabs.clearInactive();assert(!schedule.isConnected,'evict rendered');
 assert([...cache.pages.values()].some(page=>page.threadKey===cache.threadKey('default',b)),'missing html');
 click(b);assert(input(b)&&hasTranscript(),'synchronous HTML restore');click(a);openVibelyTaskTabs.clearInactive();
 cache.pages.clear();assert(cache.restorePane(ref),'missing memory '+JSON.stringify([...cache.prompts.keys()]));
 click(b);assert(input(b)&&hasTranscript()&&input(b).form.dataset.conversationTaskId===b,'synchronous memory restore');
 click(a);openVibelyTaskTabs.clearInactive();
 const intact=cache.restorePane(ref);
 assert(intact,'missing restorable conversation before partial run');
 cache.runs.set('partial',{key:'partial',project:'default',task:b,id:'partial',live:true,output:'suffix',time:Date.now(),views:new Set()});
 assert(!cache.restorePane(ref),'partial buffer used as history');
 cache.runs.delete('partial');
 assert(intact.current()&&cache.restorePane(ref),'original conversation unavailable after removing partial run');
 const fetchBefore=window.fetch;
 // An incomplete HTTP response automatically retries before the task is mounted.
 localStorage.setItem('task-inspector-open-'+retryID,'true');
 let attempts=0,resumeRetry;
 window.fetch=async(url,...args)=>{
  if(String(url).includes('/tasks/'+retryID+'?')&&String(url).includes('task_pane=1')){
   if(++attempts===1)return new Response('');
   await new Promise(resolve=>resumeRetry=resolve);
  }
  return fetchBefore(url,...args);
 };
 click(retryID);const initial=opening(retryID,'Retry').form.getBoundingClientRect();
 await wait(()=>resumeRetry);
 const retryBox=opening(retryID,'Retry').form.getBoundingClientRect();
 assert(retryBox.left===initial.left&&retryBox.width===initial.width,'automatic retry shifted composer');
 resumeRetry();await wait(()=>input(retryID)?.form._chatInputInitialized);
 const readyBox=input(retryID).form.getBoundingClientRect();
 assert(attempts===2&&readyBox.left===initial.left&&readyBox.width===initial.width,'retry completion shifted composer');
 let fallbackCatalog=false;
 window.fetch=(url,...args)=>{if(String(url).includes('/conversation/model-options?')&&String(url).includes('format=json'))fallbackCatalog=true;return fetchBefore(url,...args)};
 window.watchTaskCatalog=(req,pane)=>pane?.dataset.taskId===d?new Promise(()=>{}):watch(req,pane);
 click(d);const fallbackEditor=opening(d,'Fallback');await wait(()=>input(d)?.closest('form')._chatInputInitialized);assert(input(d)===fallbackEditor&&dropped&&!root(c)&&root(d).querySelector('[data-deferred-panel]'),'fallback');
 await wait(()=>reconnected&&fallbackCatalog&&!input(d).form.dataset.modelCatalogPending);
 window.fetch=fetchBefore;window.watchTaskCatalog=watch;
 assert(input(d).form.elements.reasoning_effort.value==='high'&&input(d).form.elements.service_tier.value==='priority','HTTP overrides');
 window.taskWorkspaceFor(root(d)).openPanel('attachments');await wait(()=>!root(d).querySelector('[data-deferred-panel=attachments]'));
 click(a);await wait(()=>input(a));assert(input(a).value==='private draft','fallback changed draft');
 const rect=root(a).getBoundingClientRect();
 openVibelyTaskTabs.drop({task_id:b,project_id:'default'},rect.right-60,rect.top+80,{task_id:a,project_id:'default'});
 await wait(()=>input(a)&&input(b));
 input(b).value='split draft';input(b).dispatchEvent(new Event('input',{bubbles:true}));
 assert(input(a).value==='private draft' && input(a).form!==input(b).form,'split composer ownership');
 assert(input(a).form.dataset.conversationTaskId===a && input(b).form.dataset.conversationTaskId===b,'split send targets');
 assert(!fragments,'unexpected composer action HTML');
 const split=window.ovChangesSplit;
 split.mountComposer(root(b),{files:1,composer_action:{...action,pr_number:31,pr_url:'https://example.com/pull/31',local_available:false,preferences:{mode:'pr'}}});
 const linked=root(b).querySelector('[data-composer-changes-action] [data-changes-split]');
 assert(linked.querySelector('a').textContent==='View PR #31'&&!linked.querySelector('[data-merge-type],[data-changes-pr-transport]')&&git().dataset.taskId===a,'linked PR isolation');
 split.mountComposer(root(b),{files:1,merge_status:'merged',composer_action:action});
 assert(!linked.isConnected&&root(b).querySelector('[data-composer-changes-action]').hidden,'merged controls');
 }catch(e){result=String(e.stack||e)+' '+location.href}await fetch('/browser-result',{method:'POST',body:result});
});</script>`
	runLiveBoardBrowser(t, chrome, env.Echo, "default", runner)
}

func TestDeferredInspectorTabsInChrome(t *testing.T) {
	chrome := handlerTestChromePath(t)
	bus := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(bus))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus, taskGoals: true})
	h := env.Handler
	h.SetDesktopMode(true)
	createAgent(t, env.LLMConfigRepo)
	first := createTask(t, h, "default", "First inspector", func(task *models.Task) { task.Prompt = "Private inspector prompt" })
	second := createTask(t, h, "default", "Other inspector")
	require.NoError(t, h.attachmentRepo.Create(targetOwnerContext(t), &models.Attachment{TaskID: first.ID, FileName: "private.pdf", FilePath: "/missing/private.pdf", MediaType: "application/pdf", FileSize: 1}))
	runner := `<script>addEventListener('load',async()=>{
 const a='` + first.ID + `',b='` + second.ID + `';
 const wait=async fn=>{for(let i=0;i<400;i++){if(fn())return;await new Promise(r=>setTimeout(r,15))}throw Error('timeout '+fn)};
 const assert=(ok,label)=>{if(!ok)throw Error(label)};
 const row=id=>document.querySelector('[data-task-list-row="'+id+'"]');
 const root=id=>document.querySelector('[data-task-pane-slot="'+id+'"]:not([hidden]) [data-task-pane]');
 let result='pass';try{
 await wait(()=>window.openVibelyLive?.taskPanes && row(a) && row(b));
 const names=['details','computer','schedules','chaining','attachments','lifecycle'];
 const pane=document.getElementById('ov-task-pane-template').content;
 assert(!pane.querySelector('[data-deferred-panel] > *,template[id^="ov-inspector-"]'),'eager pane children');
 for(const name of names){
  const templates=document.querySelectorAll('template#ov-inspector-'+name);
  assert(templates.length===1,'global template '+name);
  const content=templates[0].content;
  assert(!content.querySelector('script,style,form,dialog,select,a,[id],[name],[src],[data-task-id],[data-project-id],:enabled'),'active template '+name);
  assert(![...content.querySelectorAll('*')].some(el=>el.getAttributeNames().some(attr=>/^(hx-|on)/.test(attr))),'actions '+name);
 }
 const live=openVibelyLive,snapshot=live.paneSnapshot.bind(live),originalFetch=window.fetch;
 const calls=[],held={},fallback=[];
 let permission,connections=0;
 live.computer=(project,task,params,{listeners})=>{
  if(task)connections++;
  else permission=enabled=>listeners.computer_status({data:JSON.stringify({project_id:project,enabled})});
  return {close(){}};
 };
 // Hold actual server HTML after the read. A failed Workflow read also exercises HTTP and explicit retry.
 live.paneSnapshot=async(ref,mode,options,signal)=>{
  if(mode!=='inspector')return snapshot(ref,mode,options,signal);
  const name=options.panel;
  calls.push(ref.task_id+':'+name);
  if(ref.task_id!==a)return snapshot(ref,mode,options,signal);
  if(name==='chaining'&&!fallback.length)return null;
  const reply=await snapshot(ref,mode,options,signal);
  return new Promise(resolve=>held[name]=()=>{delete held[name];resolve(reply)});
 };
 window.fetch=(url,options)=>{
  const name=options?.headers?.['X-OV-Inspector'];
  if(name){fallback.push(name);return Promise.resolve(new Response('',{status:503}))}
  return originalFetch(url,options);
 };
 row(a).click();await wait(()=>root(a)?.querySelector('[name=message]')?.form._chatInputInitialized);
 const owner=root(a),ws=taskWorkspaceFor(owner),section=name=>taskPaneElement(owner,'tab-'+name);
 const select=name=>owner.querySelector('[data-tab='+name+']').click();
 const check=(name,label)=>{
  const target=section(name),control=target.querySelector('[inert] button:disabled');
  assert(target.getAttribute('aria-busy')==='true'&&target.querySelector('[role=status]')&&control?.offsetHeight&&target.textContent.includes(label),'missing layout '+name);
  assert(!target.textContent.includes('Private inspector')&&!target.querySelector(':enabled,[data-workspace-role]'),'premature data '+name);
  if(name!=='details'&&name!=='computer'){
   const spinner=target.querySelector('.task-pane-loading[role=status]');
   const box=spinner.getBoundingClientRect(),body=target.parentElement.getBoundingClientRect();
   const header=target.firstElementChild,top=header.getBoundingClientRect().bottom+parseFloat(getComputedStyle(header).marginBottom);
   const bottom=body.bottom-parseFloat(getComputedStyle(target.parentElement).paddingBottom);
   assert(spinner.querySelector('.sr-only')&&getComputedStyle(spinner,'::after').width==='20px','missing spinner '+name);
   assert(Math.abs(box.left+box.right-body.left-body.right)<2&&Math.abs(box.top+box.bottom-top-bottom)<2,'off-center spinner '+name);
  }
  control.click();assert(!owner.querySelector('dialog[open]'),'inert action '+name);
 };
 const finish=async(name,selector)=>{
  await wait(()=>held[name]);held[name]();await wait(()=>!section(name).dataset.deferredPanel);
  assert(!section(name).hasAttribute('aria-busy')&&section(name).querySelector(selector),'real '+name);
 };
 assert(!calls.length&&!owner.querySelector('[data-deferred-panel] > *'),'eager inspector');
 ws.openPanel('details');check('details','Priority');
 assert(owner.querySelectorAll('[data-deferred-panel] > [inert]').length===1,'cloned extra tabs');
 select('schedules');check('schedules','Schedule');select('details');select('schedules');
 await finish('details','[data-detail-editor=prompt][data-value="Private inspector prompt"]');
 assert(!section('details').offsetHeight&&section('schedules').offsetHeight,'late details stole selection');
 await finish('schedules','[data-schedule-open]');
 ws.openPanel('computer');
 assert(section('computer').inert&&!calls.includes(a+':computer')&&!connections,'permission bypass');
 const placeholder=section('computer').querySelector('.toggle-skeleton');
 assert(!section('computer').querySelector('input')&&getComputedStyle(placeholder).backgroundImage.includes('gradient'),'expected neutral Computer shimmer');
 const bounds=placeholder.getBoundingClientRect();
 const status=owner.querySelector('[data-computer-permission-status][role=status]');
 assert(status?.textContent&&!status.closest('[inert],[hidden]'),'inaccessible Computer permission status');
 select('schedules');assert(!status.textContent,'permission status left on another tab');
 ws.openPanel('computer');assert(status.textContent,'missing permission status on revisit');
 permission(true);assert(!status.textContent,'permission status left after grant');
 check('computer','Run tools in');await wait(()=>held.computer);
 const stale=held.computer;permission(false);stale();await Promise.resolve();
 assert(!section('computer').offsetHeight&&!section('computer').querySelector('[data-computer-task]')&&!connections,'revoked viewer');
 permission(true);select('computer');check('computer','Chrome permissions');
 await finish('computer','[data-computer-task="'+a+'"]');
 const toggle=section('computer').querySelector('[data-task-computer-toggle]').getBoundingClientRect();
 assert(bounds.width===toggle.width&&bounds.height===toggle.height&&!section('computer').querySelector('.toggle-skeleton'),'Computer toggle size changed');
 select('chaining');check('chaining','Follow-up task');
 await wait(()=>section('chaining').textContent.includes('Retry'));
 section('chaining').querySelector('button').click();check('chaining','Follow-up task');
 await finish('chaining','[data-chain-open]');
 select('attachments');check('attachments','Attachments');await finish('attachments','[data-task-files="'+a+'"]');
 assert(section('attachments').textContent.includes('private.pdf'),'missing file');
 const files=section('attachments');
 select('lifecycle');check('lifecycle','Lifecycle');await wait(()=>held.lifecycle);
 localStorage.setItem('task-inspector-open-'+b,'true');localStorage.setItem('task-inspector-tab-'+b,'attachments');
 row(b).click();await wait(()=>root(b)?.querySelector('[data-task-files]'));
 assert(!root(b).textContent.includes('private.pdf')&&!root(b).textContent.includes('Private inspector prompt'),'leaked task data');
 // Deliver A's response while B owns the inspector. Wait for the read to settle before switching back.
 const other=root(b),otherFiles=taskPaneElement(other,'tab-attachments'),pending=section('lifecycle');
 held.lifecycle();await wait(()=>!pending.hasAttribute('aria-busy'));
 assert(root(b)===other&&otherFiles.offsetWidth&&other.querySelector('[data-tab=attachments][aria-selected=true]'),'late Lifecycle changed B selection');
 assert(otherFiles.querySelector('[data-task-files="'+b+'"]')&&!other.querySelector('[data-lifecycle-scrollport]'),'late Lifecycle changed B content');
 assert(section('lifecycle')===pending&&pending.dataset.deferredPanel==='lifecycle','parked task accepted late Lifecycle');
 // A retries once on return. Keep that read in flight through another round trip.
 row(a).click();await wait(()=>root(a)===owner&&held.lifecycle);
 check('lifecycle','Lifecycle');row(b).click();await wait(()=>root(b)===other&&otherFiles.offsetWidth);
 row(a).click();await wait(()=>root(a)===owner&&section('lifecycle').offsetWidth);
 check('lifecycle','Lifecycle');await finish('lifecycle','[data-lifecycle-scrollport][data-task-id="'+a+'"]');
 ws.closePanel();ws.openPanel('attachments');assert(section('attachments')===files,'recreated Files');
 assert(calls.join()===['details','schedules','computer','computer','chaining','chaining','attachments','lifecycle'].map(name=>a+':'+name).concat(b+':attachments',a+':lifecycle').join()&&fallback.join()==='chaining','unexpected requests '+calls+' fallback '+fallback);
 }catch(e){result=String(e)+' '+e.stack}await fetch('/browser-result',{method:'POST',body:result});
});</script>`
	runLiveBoardBrowser(t, chrome, env.Echo, "default", runner)
}

type transientPaneCatalogStore struct {
	persistence.LLMConfigStore
	failNext atomic.Bool
}

func (s *transientPaneCatalogStore) ListPickerOptions(ctx context.Context) ([]models.LLMConfig, error) {
	if s.failNext.Swap(false) {
		return nil, fmt.Errorf("transient catalog failure")
	}
	return s.LLMConfigStore.ListPickerOptions(ctx)
}

func TestTaskPaneCatalogRetryInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome not installed")
	}
	for _, role := range []models.SwarmRole{models.SwarmRoleParent, models.SwarmRoleNone} {
		t.Run(fmt.Sprintf("swarm=%t", role != models.SwarmRoleNone), func(t *testing.T) {
			bus := events.NewBroadcaster()
			stores := teststores.New(t, teststores.WithBroadcaster(bus))
			env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus})
			h := env.Handler
			h.SetDesktopMode(true)
			agent := createAgent(t, env.LLMConfigRepo)
			task := createTask(t, h, "default", "Retry catalog", func(task *models.Task) {
				task.Category, task.SwarmRole = models.CategoryBacklog, role
			})
			catalog := &transientPaneCatalogStore{LLMConfigStore: h.llmConfigRepo}
			h.llmConfigRepo = catalog
			// Arm only after startup so the pane receives a real task_catalog error frame.
			app := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/fail-next-catalog" {
					catalog.failNext.Store(true)
					return
				}
				env.Echo.ServeHTTP(w, r)
			})
			runner := `<script>addEventListener('load',async()=>{
 const id='` + task.ID + `', model='` + agent.ID + `', remember=` + fmt.Sprint(role == models.SwarmRoleNone) + `;
 const wait=async fn=>{for(let i=0;i<400;i++){if(fn())return;await new Promise(r=>setTimeout(r,15))}throw Error('timeout '+fn)};
 let result='pass';try{
  await wait(()=>window.taskCatalogEnabled && window.openVibelyTasks?.tasks.has(id));
  const pane=()=>document.querySelector('[data-task-pane-slot="'+id+'"] [data-task-pane]');
  const frames=[];
  document.addEventListener('openvibely:task-catalog',({detail})=>{if(detail.pane===pane())frames.push(detail)});
  await fetch('/fail-next-catalog',{method:'POST'});
  document.querySelector('[data-task-list-row="'+id+'"]').click();
  await wait(()=>pane()?.querySelector('.chat-model-select')?._ovModelState?.catalogError);
  const picker=pane().querySelector('.chat-model-select'), form=picker.form;
  const send=form.querySelector('[id$="-primary-action"] button[type=submit]');
  const input=form.querySelector('[name=message]');
  input.value='Unsent draft';input.dispatchEvent(new Event('input',{bubbles:true}));
  if(!frames[0]?.error || !send.disabled || form.dataset.modelCatalogPending!=='true')throw Error('missing catalog error or send lock');
  if(!picker._ovRetryModels || picker.disabled || picker.hasAttribute('data-picker-skeleton'))throw Error('catalog retry unavailable');
  picker.click();
  if(!picker.disabled || !picker.hasAttribute('data-picker-skeleton'))throw Error('missing retry shimmer');
  await wait(()=>frames.some(f=>f.models?.some(m=>m.id===model)) && !form.dataset.modelCatalogPending && !send.disabled);
  if(picker._ovModelState.catalogError || form.elements.agent_id.value!==model || input.value!=='Unsent draft')throw Error('incorrect recovered composer');
  if(picker.hasAttribute('data-remember-task-model')!==remember)throw Error('preference scope changed');
 }catch(e){result=String(e.stack||e)}await fetch('/browser-result',{method:'POST',body:result});
});</script>`
			runLiveBoardBrowser(t, chrome, app, "default", runner)
		})
	}
}

func TestTaskPaneLiveModelBeforeDetailsInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := handlerTestChromePath(t)
	for _, role := range []models.SwarmRole{models.SwarmRoleParent, models.SwarmRoleWorker, models.SwarmRoleNone} {
		t.Run("role="+string(role), func(t *testing.T) {
			bus := events.NewBroadcaster()
			stores := teststores.New(t, teststores.WithBroadcaster(bus))
			env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus})
			env.Handler.SetDesktopMode(true)
			first := createAgent(t, env.LLMConfigRepo)
			other := createAgent(t, env.LLMConfigRepo, func(m *models.LLMConfig) { m.Name = "Other model"; m.Model = "alternate"; m.IsDefault = false })
			task := createTask(t, env.Handler, "default", "Live selection", func(task *models.Task) {
				task.Category, task.SwarmRole, task.AgentID = models.CategoryBacklog, role, &first.ID
			})
			second := createTask(t, env.Handler, "default", "Other task", func(task *models.Task) { task.Category = models.CategoryBacklog })
			previewTask := func(title string, agent *string) string {
				return createTask(t, env.Handler, "default", title, func(task *models.Task) {
					task.Category, task.SwarmRole, task.AgentID = models.CategoryBacklog, role, agent
				}).ID
			}
			htmlTask := previewTask("HTML preview", &other.ID)
			memoryTask := previewTask("Memory preview", &other.ID)
			inheritedTask := previewTask("Inherited selection", nil)
			runner := `<script>addEventListener('load',async()=>{
 let id='` + task.ID + `';
 const initial='` + first.ID + `',next='` + other.ID + `',swarm=` + fmt.Sprint(role != models.SwarmRoleNone) + `;
 const wait=async fn=>{for(let i=0;i<250;i++){if(fn())return;await new Promise(r=>setTimeout(r,15))}throw Error('timeout '+fn)};
 const edit=async(field,value)=>{
  const res=await fetch('/tasks/'+id+'/details/property?project_id=default',{method:'PATCH',body:new URLSearchParams({field,value})});
  if(!res.ok)throw Error('property edit '+res.status);
 };
 let result='pass';try{
  await wait(()=>window.openVibelyTasks?.tasks.has(id));
  const click=i=>document.querySelector('[data-task-list-row="'+i+'"]').click();
  const second='` + second.ID + `';
  const live=window.openVibelyLive,open=live.paneSnapshot.bind(live);
  let release;
  const holdSnapshot=live.paneSnapshot=async(...args)=>{
   const reply=await open(...args);
   if(args[0].task_id===id&&args[1]==='open')await new Promise(resolve=>release=resolve);
   return reply;
  };
  click(id);await wait(()=>release);
  await edit('agent_id',next);
  await wait(()=>openVibelyTasks.tasks.get(id).model_id===next);
  release();
  const pane=()=>document.querySelector('[data-task-pane][data-task-id="'+id+'"]');
  const ready=()=>pane()?.querySelector('.chat-model-select')?._ovModels&&!pane().querySelector('form.chat-input-container').dataset.modelCatalogPending;
  const checkSend=async expected=>{
   const form=pane().querySelector('form.chat-input-container'),input=form.querySelector('[name=message]');
   input.value='Draft';input.dispatchEvent(new Event('input',{bubbles:true}));
   let submitted;
   form.addEventListener('htmx:configRequest',e=>{if(e.target===form){e.preventDefault();submitted=e.detail.parameters.agent_id}},{once:true});
   form.requestSubmit();await wait(()=>submitted);
   if(submitted!==expected)throw Error('stale submitted model '+submitted+' expected '+expected);
  };
  await wait(ready);await checkSend(next);
  click(second);await wait(()=>document.querySelector('[data-task-pane][data-task-id="'+second+'"]'));
  openVibelyTaskTabs.clearInactive();if(pane())throw Error('expected eviction');
  await edit('agent_id',initial);
  await wait(()=>openVibelyTasks.tasks.get(id).model_id===initial);
  release=null;click(id);if(!pane())throw Error('missing cached preview');
  await wait(()=>release);release();
  await wait(()=>ready()&&pane().closest('[data-task-pane-slot]').getAttribute('aria-busy')!=='true');
  await checkSend(initial);
  if(swarm){
   // A new local choice after the preview mounts wins over the pending snapshot.
   click(second);await wait(()=>document.querySelector('[data-task-pane][data-task-id="'+second+'"]'));
   openVibelyTaskTabs.clearInactive();release=null;click(id);
   await wait(()=>release&&ready());
   const local=pane().querySelector('.chat-model-select');
   window._setChatCustomSelectValue(local,next);local.form.elements.agent_id.value=next;
   release();await wait(()=>pane().closest('[data-task-pane-slot]').getAttribute('aria-busy')!=='true');
   await checkSend(next);
   window._setChatCustomSelectValue(local,initial);local.form.elements.agent_id.value=initial;
  }
  // A live edit can reach the cached composer after the server captured the refresh.
  click(second);await wait(()=>document.querySelector('[data-task-pane][data-task-id="'+second+'"]'));
  openVibelyTaskTabs.clearInactive();release=null;click(id);
  if(!pane())throw Error('missing cached preview for live edit');
  await wait(()=>release&&ready());
  const picker=pane().querySelector('.chat-model-select'),field=picker.form.elements.agent_id;
  await edit('agent_id',next);
  await wait(()=>openVibelyTasks.tasks.get(id).model_id===next&&field.value===next);
  release();await wait(()=>pane().closest('[data-task-pane-slot]').getAttribute('aria-busy')!=='true');
  await checkSend(next);
  live.paneSnapshot=open;
  await edit('agent_id',initial);
  await wait(()=>field.value===initial);
  if(field.value!==initial||!pane().querySelector('[data-deferred-panel=details]'))throw Error('unexpected initial pane');
  await edit('agent_id',next);
  await wait(()=>openVibelyTasks.tasks.get(id).model_id===next);
  await wait(()=>field.value===next&&picker.dataset.currentValue===next);
  if(picker.hasAttribute('data-remember-task-model')===swarm)throw Error('preference scope changed');
  if(swarm){
   // Simulate an unsaved local choice while another window edits the task tag.
   window._setChatCustomSelectValue(picker,initial);field.value=initial;
   await edit('tag','bug');
   await wait(()=>openVibelyTasks.tasks.get(id).tag_value==='bug');
   if(field.value!==initial||picker.dataset.currentValue!==initial)throw Error('unrelated update reset local selection');
   await edit('agent_id','');
   await wait(()=>field.value==='auto'&&picker.dataset.currentValue==='auto');
  }
  // An explicit Auto change must reach Send before a delayed refresh returns.
  const settled=()=>ready()&&pane().closest('[data-task-pane-slot]').getAttribute('aria-busy')!=='true';
  id='` + inheritedTask + `';click(id);await wait(settled);await checkSend(initial);
  for(const [source,task] of [['html','` + htmlTask + `'],['memory','` + memoryTask + `']]){
   id=task;click(id);await wait(settled);await checkSend(next);
   click(second);await wait(()=>document.querySelector('[data-task-pane-slot="'+second+'"]:not([hidden]) [data-task-pane]'));
   openVibelyTaskTabs.clearInactive();if(pane())throw Error('expected eviction');
   await edit('agent_id','');await wait(()=>!openVibelyTasks.tasks.get(id).model_id);
   const cache=openVibelyThreadCache;
   if(source==='memory')cache.pages.clear();
   else if(![...cache.pages.values()].some(page=>page.threadKey===cache.threadKey('default',id)))throw Error('missing HTML record');
   release=null;live.paneSnapshot=holdSnapshot;click(id);
   if(!pane())throw Error('missing '+source+' preview');
   await wait(()=>release&&ready());await checkSend('auto');
   release();await wait(settled);await checkSend('auto');live.paneSnapshot=open;
  }
 }catch(e){result=String(e.stack||e)}await fetch('/browser-result',{method:'POST',body:result});
});</script>`
			runLiveBoardBrowser(t, chrome, env.Echo, "default", runner)
		})
	}
}

func TestTaskPaneLiveModelControlsInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser regression")
	}
	chrome := handlerTestChromePath(t)
	for _, role := range []models.SwarmRole{models.SwarmRoleParent, models.SwarmRoleWorker, models.SwarmRoleNone} {
		t.Run("role="+string(role), func(t *testing.T) {
			bus := events.NewBroadcaster()
			stores := teststores.New(t, teststores.WithBroadcaster(bus))
			env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus})
			env.Handler.SetDesktopMode(true)
			first := createAgent(t, env.LLMConfigRepo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
			other := createAgent(t, env.LLMConfigRepo, func(m *models.LLMConfig) {
				m.Provider = models.ProviderOpenAI
				m.Model = "gpt-6.2-sol"
				m.Name = "Other"
				m.IsDefault = false
			})
			task := createTask(t, env.Handler, "default", "Live controls", func(task *models.Task) {
				task.Category, task.SwarmRole, task.AgentID = models.CategoryBacklog, role, &first.ID
			})
			runner := `<script>addEventListener('load',async()=>{
 const id='` + task.ID + `',first='` + first.ID + `',other='` + other.ID + `';
 const wait=async fn=>{for(let i=0;i<250;i++){if(fn())return;await new Promise(r=>setTimeout(r,15))}throw Error('timeout '+fn)};
 const sock=new WebSocket('ws://'+location.host+'/events/ws');
 let result='pass';try{
  const board=()=>window.openVibelyTasks?.tasks.get(id);
  await wait(()=>board()&&sock.readyState===1);
  document.querySelector('[data-task-list-row="'+id+'"]').click();
  const pane=()=>document.querySelector('[data-task-pane][data-task-id="'+id+'"]');
  await wait(()=>pane()?.querySelector('.chat-model-select')?._ovModels&&!pane().querySelector('form.chat-input-container').dataset.modelCatalogPending);
  const picker=pane().querySelector('.chat-model-select'),form=picker.form;
  await picker._ovModelState.ready;
  const input=form.querySelector('[name=message]');input.value='Draft';input.dispatchEvent(new Event('input',{bubbles:true}));
  // Save from a separate connection and inspect the actual outgoing Send parameters.
  async function update(name,model,effort,tier){
   sock.send(JSON.stringify({id:name,op:'task_model_save',task_id:id,project_id:'default',model_save:{
    user:document.documentElement.dataset.preferenceUserId,agent_id:model,reasoning_effort:effort,service_tier:tier}}));
   await wait(()=>board().model_id===model&&(board().reasoning_effort||'')===effort&&(board().service_tier||'')===tier);
  }
  async function change(name,model,effort,tier){
   await update(name,model,effort,tier);
   let sent;
   form.addEventListener('htmx:configRequest',e=>{if(e.target===form){e.preventDefault();sent=e.detail.parameters}},{once:true});
   form.requestSubmit();await wait(()=>sent);
   if(sent.agent_id!==model||sent.reasoning_effort!==effort||sent.service_tier!==tier)throw Error(name+' sent '+[sent.agent_id,sent.reasoning_effort,sent.service_tier]);
   if(input.value!=='Draft')throw Error('lost draft');
  }
  await change('controls',first,'high','priority');
  await change('switch',other,'medium','priority');
  window.taskWorkspaceFor(pane()).openPanel('details');
  await wait(()=>pane().querySelector('[data-workspace-role=task-detail-metrics]'));
  await change('reset',other,'','');
  await change('mounted',first,'high','priority');
  if(!picker.hasAttribute('data-remember-task-model')){
   // Delay the local speed edit while the other window publishes different settings.
   const http=window.openVibelyHTTP;
   let release;
   window.openVibelyHTTP=async(url,opts)=>{
    if(opts?.method==='POST'&&String(url).includes('model-settings'))await new Promise(resolve=>release=resolve);
    return http(url,opts);
   };
   picker.click();document.querySelector('.ov-mp-fast-toggle').click();window.ovModelPicker.close();
   await wait(()=>release);
   await update('competing',first,'medium','priority');
   if(form.elements.reasoning_effort.value!=='high'||form.elements.service_tier.value!=='default')throw Error('lost pending edit');
   release();await picker._ovModelState.pending;window.openVibelyHTTP=http;
   await wait(()=>board().service_tier==='default');
   await change('after-save',first,'medium','priority');
  }
 }catch(e){result=String(e.stack||e)}sock.close();await fetch('/browser-result',{method:'POST',body:result});
});</script>`
			runLiveBoardBrowser(t, chrome, env.Echo, "default", runner)
		})
	}
}

func TestProjectTabTaskPaneInChrome(t *testing.T) {
	chrome := handlerTestChromePath(t)
	bus := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(bus))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus})
	h := env.Handler
	h.SetDesktopMode(true)
	createAgent(t, env.LLMConfigRepo)
	left, right := createProject(t, h, "Left"), createProject(t, h, "Right")
	a := createTask(t, h, left.ID, "First")
	b := createTask(t, h, right.ID, "Second")
	ctx := preferenceOwnerContext(t)
	require.NoError(t, h.settingsRepo.Set(ctx, uiPreferencePinnedProjectIDsKey, `["`+left.ID+`","`+right.ID+`"]`))
	require.NoError(t, h.settingsRepo.Set(ctx, "ui.project_locations", `{"`+right.ID+`":"/tasks/`+b.ID+`?project_id=`+right.ID+`&ov_org=default"}`))
	runner := `<script>addEventListener('load',async()=>{
 const a='` + a.ID + `',b='` + b.ID + `',left='` + left.ID + `',right='` + right.ID + `';
 const wait=async fn=>{for(let i=0;i<400;i++){if(fn())return;await new Promise(r=>setTimeout(r,15))}throw Error('timeout '+fn)},assert=(ok,label)=>{if(!ok)throw Error(label)};
 const slot=id=>document.querySelector('[data-task-pane-slot="'+id+'"]:not([hidden])'), editor=id=>slot(id)?.querySelector('[name=message]');
 const arrow=key=>document.body.dispatchEvent(new KeyboardEvent('keydown',{key,metaKey:true,shiftKey:true,bubbles:true,cancelable:true}));
 let result='pass';try{
 await wait(()=>window.openVibelyLive?.taskPanes && document.querySelector('[data-task-list-row="'+a+'"]')&&document.querySelector('[data-project-tab="'+right+'"]'));
 let pages=0;
 document.addEventListener('htmx:beforeRequest',e=>{if(e.detail.target?.id==='main-content')pages++});
 // A cold project switch must roll back if both transports fail.
 const live=window.openVibelyLive, snapshot=live.paneSnapshot, fetchTask=window.fetch, toast=window.showToast;
 let failures=0, alerts=0, release;
 live.paneSnapshot=()=>Promise.reject(Error('offline'));
 window.showToast=(text,type)=>{if(type==='failed')alerts++};
 window.fetch=(url,...args)=>{
   if(new URL(url.url||url,location.href).pathname!=='/tasks/'+b)return fetchTask(url,...args);
   failures++;
   const failed=new Response('temporarily unavailable',{status:503});
   return failures===1?Promise.resolve(failed):new Promise(resolve=>{release=()=>resolve(failed)});
 };
 // Returning to a board must keep its live DOM and search without a history GET.
 const board=document.getElementById('kanban-board'),search=document.querySelector('[data-kanban-search-input]');
 search.value='First';search.dispatchEvent(new Event('input',{bubbles:true}));
 arrow('ArrowRight');
 assert(editor(b)?.disabled&&!document.getElementById('kanban-board'),'board switch did not show pending pane');
 await wait(()=>failures===1&&location.pathname==='/tasks'&&document.getElementById('kanban-board'));
 assert(document.getElementById('kanban-board')===board&&search.isConnected&&search.value==='First','board or search replaced');
 assert(!pages&&alerts===1&&document.getElementById('project-selector').value===left,'board project rollback');
 await wait(()=>document.querySelector('[data-task-list-row="'+a+'"]'));
 failures=alerts=0;
 document.querySelector('[data-task-list-row="'+a+'"]').click();
 await wait(()=>editor(a)?.form._chatInputInitialized);
 const first=editor(a);first.value='left draft';first.dispatchEvent(new Event('input',{bubbles:true}));
 arrow('ArrowRight');
 await wait(()=>failures===1&&location.pathname==='/tasks/'+a&&editor(a)===first);
 assert(document.getElementById('project-selector').value===left&&first.value==='left draft'&&alerts===1&&!pages,'failed project rollback');
 await wait(()=>document.querySelector('[data-task-list-row="'+a+'"]'));
 // A late failure must not navigate back again after a manual switch.
 arrow('ArrowRight');
 await wait(()=>release);
 arrow('ArrowLeft');
 assert(editor(a)===first,'manual return lost editor');
 release();
 await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
 assert(alerts===1&&editor(a)===first&&location.pathname==='/tasks/'+a,'stale failure interrupted navigation');
 live.paneSnapshot=snapshot;window.fetch=fetchTask;window.showToast=toast;
 arrow('ArrowRight');
 assert(editor(b)?.disabled && slot(b).querySelector('.task-pane-loading')&&!document.querySelector('[data-page-loading]'),'cold project tab hid composer '+location.href+' pages='+pages);
 const second=editor(b);
 await wait(()=>second.form._chatInputInitialized&&document.querySelector('[data-task-list-row="'+b+'"]'));
 assert(second.form.dataset.conversationTaskId===b&&second.form.getAttribute('hx-post')==='/tasks/'+b+'/thread?project_id='+right,'wrong owner');
 arrow('ArrowLeft');
 assert(editor(a)===first&&first.value==='left draft','shortcut lost retained draft');
 await wait(()=>document.querySelector('[data-task-list-row="'+a+'"]'));
 document.querySelector('[data-project-tab="'+right+'"]').click();
 assert(editor(b)===second&&!pages&&location.pathname==='/tasks/'+b,'click did not reuse pane');
 assert(!openVibelyTaskTabs.restoreSidebarPage('/tasks/'+b+'?project_id='+right+'&ov_org=other',true),'foreign organization');
 assert(!openVibelyTaskTabs.restoreSidebarPage('/tasks/new?project_id='+right,true),'new task');
 assert(!openVibelyTaskTabs.restoreSidebarPage('/tasks/'+b+'?project_id='+left,true),'wrong scope');
 const missing='/tasks/'+'0'.repeat(32)+'?project_id='+right;
 let fallback;
 document.addEventListener('htmx:beforeRequest',e=>{if(e.detail.target?.id==='main-content'){fallback=e.detail.requestConfig.path;e.preventDefault()}});
 await openVibelyNavigateProject(missing);
 await wait(()=>fallback);
 assert(fallback==='/chat?project_id='+right,'missing task fallback '+fallback);
 }catch(e){result=String(e.stack||e)+' '+location.href}await fetch('/browser-result',{method:'POST',body:result});
});</script>`
	var historyLoads atomic.Int32
	runLiveBoardBrowser(t, chrome, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks" && r.Header.Get("HX-History-Restore-Request") == "true" {
			historyLoads.Add(1)
		}
		env.Echo.ServeHTTP(w, r)
	}), left.ID, runner)
	require.Zero(t, historyLoads.Load(), "failed switch refetched the board")
}

func TestOfflineTaskDestinationPreviewInChrome(t *testing.T) {
	chrome := handlerTestChromePath(t)
	hub := &remote.Hub{}
	t.Cleanup(hub.Shutdown)
	stores := remote.Wrap(teststores.New(t).Stores, &remote.Router{Hub: hub})
	env := wireTestHandler(t, stores, testHandlerOptions{})
	h := env.Handler
	h.SetDesktopMode(true)
	h.SetRemote(hub, nil)
	srv, _, _ := fakeRemoteOV(t, "secret")
	sid, _ := signInTwoUsers(t, h, env.Echo, srv.URL)
	hub.Shutdown()
	agent := createAgent(t, env.LLMConfigRepo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "local-specific" })
	task := createTask(t, h, "default", "Offline destination", func(task *models.Task) { task.AgentID = &agent.ID })
	ctx := preferenceOwnerContext(t)
	require.NoError(t, h.settingsRepo.Set(ctx, taskServerKey(ctx, task.ID), sid))
	runner := `<script>addEventListener('load',async()=>{
 const id='` + task.ID + `', wait=async fn=>{for(let i=0;i<400;i++){if(fn())return;await new Promise(r=>setTimeout(r,15))}throw Error('timeout '+fn)};
 let result='pass';try{
  await wait(()=>window.openVibelyLive?.taskPanes && openVibelyTasks.tasks.get(id)?.model==='local-specific');
  document.querySelector('[data-task-list-row="'+id+'"]').click();
  const slot=document.querySelector('[data-task-pane-slot="'+id+'"]');
  if(!slot.querySelector('[inert] .chat-model-select[data-picker-skeleton]'))throw Error('local model flashed for offline destination');
  await wait(()=>slot.querySelector('[data-composer-server]')?.dataset.currentValue==='` + sid + `' && slot.querySelector('.chat-model-select')?.innerText.trim()==='Server offline');
 }catch(e){result=String(e)}await fetch('/browser-result',{method:'POST',body:result});
});</script>`
	runLiveBoardBrowser(t, chrome, env.Echo, "default", runner)
}

func TestSharedProjectTaskPaneInChrome(t *testing.T) {
	t.Run("local", func(t *testing.T) { testSharedProjectTaskPane(t, false) })
	t.Run("remote", func(t *testing.T) { testSharedProjectTaskPane(t, true) })
}

func testSharedProjectTaskPane(t *testing.T, onRemote bool) {
	chrome := handlerTestChromePath(t)
	bus := events.NewBroadcaster()
	hub := &remote.Hub{}
	t.Cleanup(hub.Shutdown)
	stores := remote.Wrap(teststores.New(t, teststores.WithBroadcaster(bus)).Stores, &remote.Router{Hub: hub})
	env := wireTestHandler(t, stores, testHandlerOptions{broadcaster: bus})
	h := env.Handler
	h.SetDesktopMode(true)
	h.SetRemote(hub, nil)
	srv, _, owner := fakeRemoteOV(t, "secret")
	other := createProject(t, h, "Other")
	local := createProject(t, h, "Shared")
	cloud := createProject(t, owner, "Shared")
	const repo = "https://github.com/acme/shared.git"
	setRepoURL(t, h, local.ID, repo)
	setRepoURL(t, owner, cloud.ID, repo)
	sid, _ := signInTwoUsers(t, h, env.Echo, srv.URL)

	ctx := preferenceOwnerContext(t)
	require.Eventually(t, func() bool { return len(h.sharedProjects(ctx, h.remoteServerGroups(ctx))) == 1 }, 5*time.Second, 50*time.Millisecond)
	scope := h.sharedProjects(ctx, h.remoteServerGroups(ctx))[0].ID
	a := createTask(t, h, other.ID, "First")
	agent := createAgent(t, env.LLMConfigRepo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "local-specific" })
	preferred := createTask(t, h, other.ID, "Saved destination", func(task *models.Task) { task.AgentID = &agent.ID })
	require.NoError(t, h.settingsRepo.Set(ctx, taskServerKey(ctx, preferred.ID), sid))
	taskHost, projectID := h, local.ID
	if onRemote {
		taskHost, projectID = owner, cloud.ID
	}
	newSwarm := func(name string) (*models.Task, *models.Task) {
		lead := createTask(t, taskHost, projectID, name+" lead", func(task *models.Task) {
			task.Status, task.SwarmRole, task.SwarmStatus = models.StatusRunning, models.SwarmRoleParent, models.DynamicSwarm
		})
		worker := createTask(t, taskHost, projectID, name+" worker", func(task *models.Task) {
			task.ParentTaskID, task.SwarmRole, task.SwarmStatus = &lead.ID, models.SwarmRoleWorker, models.DynamicSwarm
		})
		if onRemote {
			remote.Tag(sid, lead)
			remote.Tag(sid, worker)
		}
		return lead, worker
	}
	lead, worker := newSwarm("Sidebar")
	pinned, child := newSwarm("Pinned")
	require.NoError(t, h.settingsRepo.Set(ctx, uiPreferencePinnedProjectIDsKey, `["`+other.ID+`","`+scope+`"]`))
	require.NoError(t, h.settingsRepo.Set(ctx, "ui.project_locations", `{"`+scope+`":"/tasks/`+lead.ID+`?project_id=`+scope+`&ov_org=default"}`))
	runner := `<script>addEventListener('load',async()=>{
 const a='` + a.ID + `',lead='` + lead.ID + `',worker='` + worker.ID + `',owner='` + lead.ProjectID + `',scope='` + scope + `';
 const wait=async fn=>{for(let i=0;i<400;i++){if(fn())return;await new Promise(r=>setTimeout(r,15))}throw Error('timeout '+fn)},assert=(ok,label)=>{if(!ok)throw Error(label)};
 const row=id=>document.querySelector('[data-task-list-row="'+id+'"]'),slot=id=>document.querySelector('[data-task-pane-slot="'+id+'"]:not([hidden])');
 const editor=id=>slot(id)?.querySelector('[name=message]'),link=id=>slot(id)?.querySelector('[data-swarm-workflow] a.inspector-summary');
 const arrow=key=>document.body.dispatchEvent(new KeyboardEvent('keydown',{key,metaKey:true,shiftKey:true,bubbles:true,cancelable:true}));
 const tab=()=>document.querySelector('[data-project-tab="'+scope+'"]');
 let pages=0,result='pass';try{
 await wait(()=>window.openVibelyLive?.taskPanes && row(a) && tab());
 document.addEventListener('htmx:beforeRequest',e=>{if(e.detail.target?.id==='main-content')pages++});
 const opened=async(id,label)=>{
  const input=editor(id);
  assert(input?.form.offsetHeight&&!pages&&!document.querySelector('[data-page-loading]'),label+' hid composer');
  const modelLeft=()=>input.form.querySelector('.chat-model-select').getBoundingClientRect().left-input.form.getBoundingClientRect().left;
  const initial=modelLeft();
  await wait(()=>input.form._chatInputInitialized);
  assert(Math.abs(initial-modelLeft())<1,label+' shifted model '+initial+' to '+modelLeft());
  assert(editor(id)===input && input.form.getAttribute('hx-post')==='/tasks/'+id+'/thread?project_id='+owner,label+' wrong owner');
  assert(new URL(location.href).searchParams.get('project_id')===scope,label+' lost workspace');
  assert(new URL(location.href).searchParams.get('task_project')===owner,label+' lost saved owner');
  return input;
 };
 row(a).click();
 const localForm=editor(a).form, server=localForm.querySelector('[data-composer-server]');
 const left=()=>localForm.querySelector('.chat-model-select').getBoundingClientRect().left-localForm.getBoundingClientRect().left;
 const loadingLeft=left();
 assert(server.offsetWidth && server.hasAttribute('data-picker-skeleton'),'missing Local server placeholder');
 await wait(()=>localForm._chatInputInitialized && server.dataset.currentValue==='local');
 assert(Math.abs(loadingLeft-left())<1,'Local task model moved '+loadingLeft+' to '+left());
 // Reopen without a pane snapshot, keeping only the sidebar and its known destination.
 const preferred='` + preferred.ID + `', destination='` + sid + `';
 const picker=()=>editor(preferred)?.form.querySelector('[data-composer-server]');
 await wait(()=>openVibelyTasks.tasks.get(preferred)?.model==='local-specific');
 const model=()=>editor(preferred).form.querySelector('.chat-model-select');
 row(preferred).click();
 assert(picker().hasAttribute('data-picker-skeleton') && model().hasAttribute('data-picker-skeleton'),'owner model shown before destination confirmed');
 await wait(()=>picker()?.dataset.currentValue===destination);
 const savedLabel=picker().innerText;
 const preferredLeft=()=>picker().form.querySelector('.chat-model-select').getBoundingClientRect().left-picker().form.getBoundingClientRect().left;
 const savedLeft=preferredLeft();
 row(a).click();await wait(()=>editor(a));openVibelyTaskTabs.clearInactive();
 openVibelyThreadCache.pages.clear();openVibelyThreadCache.invalidatePane();
 row(preferred).click();
 assert(!picker()?.hasAttribute('data-picker-skeleton') && picker().closest('[inert]') && picker().innerText===savedLabel,'lost saved server label: '+picker()?.innerText+' expected '+savedLabel);
 assert(model().hasAttribute('data-picker-skeleton'),'owner model shown for remembered remote destination');
 assert(Math.abs(savedLeft-preferredLeft())<1,'saved server shifted model');
 await wait(()=>picker()?.dataset.currentValue===destination);
 row(a).click();await wait(()=>editor(a));
 arrow('ArrowRight');const first=await opened(lead,'cold project');
 await wait(()=>openVibelyTasks.scope===scope&&openVibelyTasks.tasks.has(worker));
 const live=openVibelyLive,read=live.paneSnapshot;
 let releaseWorkflow,workflowReads=0;
 live.paneSnapshot=async function(ref,mode,options,signal){
  const reply=await read.call(this,ref,mode,options,signal);
  if(ref.task_id!==lead||mode!=='inspector'||options.panel!=='chaining')return reply;
  workflowReads++;
  return new Promise(resolve=>releaseWorkflow=()=>resolve(reply));
 };
 window.taskWorkspaceFor(slot(lead).querySelector('[data-task-pane]')).openPanel('chaining');
 const pending=slot(lead).querySelector('[data-deferred-panel=chaining]');
 assert(pending?.querySelector('[inert] button:disabled')?.offsetHeight&&!link(lead),'premature workflow data');
 await wait(()=>releaseWorkflow);
 assert(pending.offsetHeight&&workflowReads===1,'workflow replaced while pending');
 live.paneSnapshot=read;releaseWorkflow();
 await wait(()=>link(lead)?.offsetWidth);
 const leadBox=first.form.getBoundingClientRect();
 link(lead).click();const pendingBox=editor(worker).form.getBoundingClientRect();
 assert(Math.abs(leadBox.left-pendingBox.left)<1&&Math.abs(leadBox.width-pendingBox.width)<1,'Workflow link shifted loading composer');
 await opened(worker,'Workflow worker');
 await wait(()=>link(worker)?.offsetWidth);
 link(worker).click();assert(await opened(lead,'Workflow lead')===first,'lost lead editor');
 arrow('ArrowLeft');await wait(()=>editor(a)&&row(a));
 openVibelyTaskTabs.clearInactive();assert(!openVibelyTaskTabs.ownsPane(lead),'lead still retained');
 tab().click();await opened(lead,'evicted project');
 // Open a separate swarm directly in a task tab, without a previously mounted sidebar pane.
 const pinned='` + pinned.ID + `',child='` + child.ID + `';
 await wait(()=>openVibelyTasks.scope===scope&&openVibelyTasks.tasks.has(child));
 const area=document.getElementById('main-content').getBoundingClientRect();
 assert(openVibelyTaskTabs.drop({task_id:pinned,project_id:owner},area.x+40,area.y+40,null),'open dedicated tab');
 const pinnedEditor=await opened(pinned,'dedicated lead');
 window.taskWorkspaceFor(slot(pinned).querySelector('[data-task-pane]')).openPanel('chaining');
 await wait(()=>link(pinned)?.offsetWidth);
 // Return to the retained tab before the live list catches up with the project switch.
 const dedicated=openVibelyTaskTabs.snapshot().selected,other='` + other.ID + `';
 document.querySelector('[data-project-tab="'+other+'"]').click();
 await wait(()=>editor(a)&&row(a)&&openVibelyTasks.scope===other);
 openVibelyTaskTabs.activate(dedicated);
 assert(link(pinned)?.offsetWidth&&!openVibelyTasks.tasks.has(child),'expected visible Workflow before worker data');
 link(pinned).click();await opened(child,'dedicated Workflow worker');
 await wait(()=>link(child)?.offsetWidth);
 link(child).click();assert(await opened(pinned,'return to dedicated lead')===pinnedEditor,'lost dedicated editor');
 }catch(e){result=String(e)+' '+String(e.stack||'')}await fetch('/browser-result',{method:'POST',body:result});
});</script>`
	runLiveBoardBrowser(t, chrome, env.Echo, other.ID, runner)
}
