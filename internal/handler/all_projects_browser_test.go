package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

func TestBrowserFunctional_AllProjectsNavigationInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	b := events.NewBroadcaster()
	h, app, _, stores := setupTestHandlerWithStores(t, teststores.WithBroadcaster(b))
	h.insightsSvc = service.NewInsightsService(stores.Insights, stores.Tasks, stores.Projects, stores.LLMConfigs)
	h.broadcaster = b
	h.SetAutomationServices(service.NewAutomationGraphService(stores.Automations), nil)
	h.usageAnalyticsSvc = service.NewUsageAnalyticsService(stores.Usage, stores.LLMConfigs)
	project := createProject(t, h, "Second browser project")
	h.SetAgentRepo(stores.Agents)
	scopedAgent := createRichTaskUIAgent(t, stores.Agents, "Destination project agent")
	scopedAgent.Scope = models.AgentScopeProject
	scopedAgent.ProjectID = project.ID
	require.NoError(t, stores.Agents.Update(testOrgContext(t), scopedAgent))
	createRichTaskUIAgent(t, stores.Agents, "Shared draft agent")

	task := models.Task{ProjectID: project.ID, Title: "Cross project browser task", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, stores.Tasks.Create(testOrgContext(t), &task))
	other := models.Task{ProjectID: "default", Title: "Other project task", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, stores.Tasks.Create(testOrgContext(t), &other))
	registry := service.NewAutomationAdapterRegistry()
	drafts := service.NewAutomationDraftService(stores.Automations, registry)
	validator := service.NewAutomationSaveValidator(registry, drafts)
	compiler := service.NewAutomationCompiler(stores.Automations, h.taskSvc, stores.Tasks, stores.Schedules, validator)
	h.SetAutomationBuilderServices(drafts, nil, validator, compiler, nil, nil)
	seed, err := drafts.BlankCandidate(service.AutomationAdapterCustom)
	require.NoError(t, err)
	seed.Name = "Browser automation"
	seed.Nodes = []models.AutomationDraftNode{{Key: "task", Name: "Task", Type: models.AutomationNodeAgentTask, Role: "task", Config: map[string]any{"prompt": "Review changes", "category": "backlog", "priority": 2}}}
	_, err = compiler.Save(testOrgContext(t), service.AutomationSaveRequest{ProjectID: project.ID, Source: "manual", CreatedVia: "web", Candidate: seed})
	require.NoError(t, err)

	runner := `<script>
 (async function(){
 function wait(predicate){return new Promise((resolve,reject)=>{let deadline=Date.now()+15000;(function poll(){if(predicate() && !document.querySelector('.htmx-request, .htmx-settling, .htmx-swapping'))return resolve();if(Date.now()>deadline)return reject(Error('timeout: '+predicate));setTimeout(poll,30)})();})}
 function assert(ok,msg){if(!ok)throw Error(msg)}
 let liveReady=false;window.addEventListener('sse-live-connected',()=>liveReady=true);
 async function liveRefresh(target,type){await wait(()=>liveReady);const marker=document.createElement('span');marker.textContent='stale';document.querySelector(target).append(marker);await fetch('/browser-publish?project=` + project.ID + `&type='+type,{method:'POST'});await wait(()=>!marker.isConnected);}
 let outcome='pass';
 try {
 await wait(()=>window.openVibelyNavigate && document.getElementById('kanban-board'));
 async function navigate(path, selector){window.openVibelyNavigate(path+'?project_id=__all_projects__');await wait(()=>location.pathname===path && document.querySelector(selector));assert(document.getElementById('project-selector').value==='__all_projects__','lost workspace: '+path);assert(!document.getElementById('all-projects-results'),'custom page rendered');}
 await navigate('/tasks','#kanban-board');
 await wait(()=>window.openVibelyTasks?.sequence && window.openVibelyTasks.scope==='__all_projects__');
 const board=document.getElementById('kanban-board');
 const targetCard=()=>board.querySelector('.card[data-task-id="` + task.ID + `"]');
 const otherCard=board.querySelector('.card[data-task-id="` + other.ID + `"]');
 assert(targetCard()?.innerText.includes('Cross project browser task'),'missing second project');
 assert(otherCard?.innerText.includes('Other project task'),'missing default');
 const taskLink=()=>targetCard().querySelector('.task-card-title-link');
 taskLink().focus();
 assert(document.activeElement===taskLink(),'could not focus task title before rename');
 const renamedTitle=targetCard().dataset.taskTitle+' renamed';
 const rename=await fetch('/browser-rename',{method:'POST'});
 assert(rename.ok,'task rename failed');
 await wait(()=>targetCard()?.dataset.taskTitle===renamedTitle && targetCard().innerText.includes(renamedTitle));
 assert(board.isConnected && board.contains(otherCard),'rename replaced the board or unrelated card');
 const card=targetCard();
 assert(document.activeElement===taskLink(),'live rename lost focus on the task title');
 for(const button of [card.querySelector('[hx-post$="/run"]'),card.querySelector('[hx-delete]')]) {
  const config=await new Promise((resolve,reject)=>{
   const timer=setTimeout(()=>reject(Error('No task-card request')),3000);
   const capture=e=>{e.preventDefault();clearTimeout(timer);document.body.removeEventListener('htmx:beforeRequest',capture);resolve(e.detail.requestConfig)};
   document.body.addEventListener('htmx:beforeRequest',capture);button.click();
  });
  const scope=new URL(config.path,location.href).searchParams.get('project_id')||config.parameters.project_id;
  assert(scope==='__all_projects__','task-card mutation missing workspace: '+config.path+' params='+JSON.stringify(config.parameters));
 }
 assert(card,'native task card missing');
 assert(document.activeElement===taskLink(),'task title lost focus before navigation');
 document.activeElement.click();
 const taskPane=()=>document.querySelector('#main-content [data-task-pane-slot]:not([hidden]) [data-task-pane][data-task-id="` + task.ID + `"]');
 await wait(()=>location.pathname==='/tasks/` + task.ID + `' && taskPane());
 assert(document.getElementById('project-selector').value==='__all_projects__','task switched workspace');
 const results=document.createElement('div');
 results.textContent='"Created task" (backlog) [TASK_ID:` + task.ID + `]\n"Edited task" (updated: title) [TASK_EDITED:` + task.ID + `]';
 document.body.appendChild(results);
 // Details mounts before the thread that installs the task-link helpers.
 await wait(()=>window.convertTaskLinksInMessage && window.convertTaskEditLinksInMessage);
 window.convertTaskLinksInMessage(results);window.convertTaskEditLinksInMessage(results);
 const resultLinks=results.querySelectorAll('a');
 assert(resultLinks.length===2,'task result links missing');
 for(const resultLink of resultLinks){
  assert(new URL(resultLink.href).searchParams.get('project_id')==='__all_projects__','native task result link lost scope');
  const response=await fetch(resultLink.href);
  assert(response.ok,'native task result URL failed');
 }
 // Route Start Task to the PATCH fixture so both viewports see the same backlog task.
 const originalJSON=window.openVibelyJSON;
 window.openVibelyJSON=(mode,path,options,ids)=>mode==='category' ? fetch(path,options) : originalJSON(mode,path,options,ids);
 results.querySelector('button').click();
 window.openVibelyJSON=originalJSON;
 await wait(()=>results.querySelector('button').textContent.includes('Started'));
 results.remove();

 function assertProjectRow(row) {
  assert(row.matches('[data-workspace-role=task-detail-metrics] > [data-details-section=task] > .inspector-property-row'),'project must be in the Task section of the property grid');
  const header=row.previousElementSibling;
  assert(header?.matches('.inspector-section-header') && header.querySelector(':scope > h3')?.textContent==='Task','project must follow Task heading');
 }
 // Exercise the live inspector on desktop and its HTTP fallback on mobile.
 const live=window.openVibelyLive;
 const snapshot=live.paneSnapshot;
 const fallback=window.innerWidth<600;
 let detailsTransport='';
 live.paneSnapshot=async function(ref,mode,options,signal){
  if(mode!=='inspector'||options.panel!=='details')return snapshot.call(this,ref,mode,options,signal);
  if(fallback){detailsTransport='http';return null;}
  const reply=await snapshot.call(this,ref,mode,options,signal);
  if(reply?.html)detailsTransport='ws';
  return reply;
 };
 window.taskWorkspaceFor(taskPane()).openPanel('details');
 const pendingDetails=taskPane().querySelector('[data-deferred-panel=details]');
 const pendingRow=pendingDetails.querySelector('[inert] button:disabled').getBoundingClientRect();
 assert(pendingRow.width&&pendingRow.left>=0&&pendingRow.right<=innerWidth&&!pendingDetails.textContent.includes('` + project.Name + `'),'Details layout before reply');
 await wait(()=>taskPane().querySelector('[data-workspace-role=task-detail-metrics]'));
 live.paneSnapshot=snapshot;
 assert(detailsTransport===(fallback?'http':'ws'),'unexpected Details transport');
 const owner=taskPane().querySelector('[data-workspace-role=task-detail-metrics] [data-task-project]');
 assert(owner && owner.textContent.includes('` + project.Name + `'),'task owner missing from Details');
 assertProjectRow(owner);

 await navigate('/upcoming','#upcoming-container');
 await navigate('/history','#history-container');
 await navigate('/schedule','#schedule-content');
 const scheduleProject=document.querySelector('#new_scheduled_task_modal [name=destination_project]');
 assert(scheduleProject,'inline schedule project missing');
 scheduleProject.value='` + project.ID + `';scheduleProject.dispatchEvent(new Event('change',{bubbles:true}));
 const scheduleAgent=document.querySelector('#new_scheduled_task_modal [name=agent_definition_id] option[value="` + scopedAgent.ID + `"]');
 assert(scheduleAgent && !scheduleAgent.disabled && !scheduleAgent.hidden,'destination schedule agent missing');

 await navigate('/alerts','#alerts-container');
 assert(!document.querySelector('a[data-nav-base="/insights"]'),'removed Grades link is present');
 assert(!document.querySelector('a[data-nav-base="/personality"]'),'removed Personality link is present');
 await navigate('/analytics','#analytics-data');
 await navigate('/automations','#automations-container');
 assert(document.querySelector('[data-card-list-toolbar]'),'native toolbar missing');
 assert(document.getElementById('automations-container').innerText.includes('Browser automation'),'missing automation');
 await liveRefresh('#automations-card-list','automation_definition_updated');
 document.querySelector('[data-automation-url]').click();
 await wait(()=>document.getElementById('automation-live') || document.getElementById('automation-builder'));
 assert(document.getElementById('project-selector').value==='__all_projects__','automation switched workspace');
 await navigate('/tasks/new','#new-task-project');
 assert(document.getElementById('new-task-project'),'inline destination missing');
 const projectRow=document.getElementById('new-task-project').closest('.inspector-property-row');
 assert(projectRow?.closest('[data-workspace-role=task-detail-metrics]')?.id==='task-detail-metrics','project selector must share the task property grid');
 assertProjectRow(projectRow);
 window.taskWorkspace.openPanel('details');
 assert(projectRow.tagName==='BUTTON','project must use property button');
 const arrow=projectRow.querySelector('[aria-hidden="true"]');
 assert(!arrow.classList.contains('opacity-60'),'project arrow must match other rows');
 arrow.click();
 const projectOption=document.querySelector('#task-property-picker [data-options="destination_project"] button[data-value="` + project.ID + `"]');
 await wait(()=>projectOption.getClientRects().length>0);
 const originalModelFetch=window.fetch;
 let requestedModelProject='';
 const taskOptions=window.ovModelPicker.taskCatalogOptions;
 window.ovModelPicker.taskCatalogOptions=async(btn,project)=>{
  requestedModelProject=project;
  return '<li data-value="auto">Auto</li><li data-value="default" data-picker-effective-id="destination-model">Default</li><li data-value="destination-model" data-picker-name="Destination model" data-picker-model="destination-model" data-picker-provider="openai">Destination model</li>';
 };
 window.fetch=function(input,options){
  const url=new URL(String(input),location.href);
  if(url.searchParams.get('agent_options')==='1') {
   return Promise.resolve(new Response(JSON.stringify([{id:'destination-agent',name:'Destination agent',scope:'global',project:''}]),{status:200}));
  }
  assert(!url.searchParams.has('model_options'),'unexpected model HTTP request');
  return originalModelFetch(input,options);
 };
 const chainForm=document.querySelector('[data-chain-form]');
 const chainModels=chainForm.elements.chain_child_agent_id;
 chainModels.add(new Option('Old server model','old-server-model'));
 chainModels.value='old-server-model';
 chainForm.elements.chain_child_model.value='old-provider-model';
 chainForm.elements.chain_enabled.value='true';
 chainForm.dispatchEvent(new Event('submit',{bubbles:true,cancelable:true}));
 assert(document.querySelector('[data-chain-draft="chain_child_agent_id"]').value==='old-server-model','chain setup failed');
 document.getElementById('task-thread-form-agent-id').value='old-server-model';
 document.getElementById('task-thread-form-agent-select').dataset.currentValue='old-server-model';
 document.getElementById('task-detail-content')._explicitModel=true;
 const agentInput=document.querySelector('[data-draft-property="agent_definition_id"]');
 agentInput.value='old-server-agent';
 projectOption.click();
 await wait(()=>document.querySelector('[data-options="agent_definition_id"] [data-value="destination-agent"]'));
 assert(agentInput.value==='','old agent would be submitted');
 const agentMenu=document.querySelector('[data-options="agent_definition_id"]');
 assert(agentMenu.children.length===2,'old agents retained');
 assert(!document.querySelector('[data-detail-property="agent_definition_id"]').disabled,'agent picker still disabled');
 await wait(()=>!document.getElementById('task-thread-form-agent-select').disabled && document.querySelector('li[data-value="destination-model"]'));
 assert(requestedModelProject==='` + project.ID + `','model request used wrong project');
 assert(chainModels.options.length===2 && chainModels.options[1].value==='destination-model','chain models were not refreshed');
 assert(chainModels.value==='' && !chainModels.disabled,'chain model was not reset');
 assert(document.querySelector('[data-chain-draft="chain_child_agent_id"]').value==='','old chain model would be submitted');
 assert(document.querySelector('[data-chain-draft="chain_child_model"]').value==='','old chain override would be submitted');
 assert(document.querySelector('[data-chain-draft="chain_enabled"]').value==='true','destination change removed chaining');
 assert(document.querySelector('[data-chain-model]').textContent==='Model: Use default model','chain label stayed stale');
 // Opening the editor must not restore the old selection from its internal state.
 document.querySelector('[data-chain-open]').click();
 assert(chainModels.value==='' && chainForm.elements.chain_child_model.value==='','chain editor restored stale values');
 document.getElementById('task-chain-editor').close();

 assert(document.getElementById('task-thread-form-agent-id').value==='old-server-model','missing same-server selection was silently replaced');
 assert(document.getElementById('task-thread-form').dataset.destinationModelChoiceRequired==='true','missing model did not require a choice');
 const detailModelRow=document.querySelector('[data-detail-property="agent_id"]');
 assert(detailModelRow.dataset.value==='old-server-model' && detailModelRow.textContent.includes('Saved model unavailable'),'Details did not identify the unavailable model');
 const detailModels=document.querySelector('#task-property-picker [data-options="agent_id"]');
 assert(detailModels.querySelectorAll('button').length===2,'Details retained old server options');
 assert(detailModels.querySelector('[data-value="destination-model"]'),'destination model missing from Details');
 detailModelRow.click();
 await wait(()=>detailModels.querySelector('[data-value="destination-model"]').getClientRects().length>0);
 detailModels.querySelector('[data-value="destination-model"]').click();
 assert(document.getElementById('task-thread-form-agent-id').value==='destination-model','Details did not update composer model');
 assert(document.getElementById('task-thread-form-agent-select').dataset.currentValue==='destination-model','composer label retained old model');
 assert(document.getElementById('task-thread-form').dataset.destinationModelsPending==='false','explicit choice did not unblock submission');

 await wait(()=>document.getElementById('new-task-project').value==='` + project.ID + `');
 assert(projectRow.querySelector('[data-property-label]').textContent.trim()==='Second browser project · Local','project label did not update: '+JSON.stringify(projectRow.querySelector('[data-property-label]').textContent));
 assert(new FormData(document.getElementById('task-thread-form')).get('destination_project')==='` + project.ID + `','destination not submitted');
 assert(document.getElementById('project-selector').value==='__all_projects__','project picker switched tabs');
 // The composer project picker mirrors the Details choice.
 const composerProject=document.getElementById('task-thread-form-project-select');
 assert(composerProject,'composer project picker missing');
 assert(composerProject.textContent.trim()==='Second browser project','composer picker did not follow Details');
 window.dispatchEvent(new Event('openvibely-project-catalog-updated'));
 await wait(()=>document.getElementById('task-thread-form').dataset.destinationCatalogPending==='false');
 assert(projectRow.querySelector('[data-property-label]').textContent.trim()==='Second browser project · Local','catalog refresh lost Details server label');
 assert(composerProject.textContent.trim()==='Second browser project','catalog refresh changed composer project label');
 // A blocked Send opens the composer picker and resumes once the project is chosen, exactly once.
 const draftForm=document.getElementById('task-thread-form');
 const destination=document.getElementById('new-task-project');
 destination.value='';destination.dispatchEvent(new Event('change',{bubbles:true}));
 // Changing the destination refreshes server models asynchronously. Wait until
 // Send is enabled before exercising its missing-project picker behavior.
 await wait(()=>draftForm.dataset.destinationModelsPending==='false' && !draftForm.querySelector('button[type="submit"]').disabled);
 assert(composerProject.textContent.trim()==='Project','composer picker kept cleared project');
 const message=document.getElementById('task-message-input');
 message.value='Run after choosing the project';message.dispatchEvent(new Event('input',{bubbles:true}));
 let resumedRequests=[];
 const captureSend=function(event){
  if(event.detail.elt!==draftForm)return;
  event.preventDefault();
  resumedRequests.push(event.detail.requestConfig.parameters);
 };
 draftForm.addEventListener('htmx:beforeRequest',captureSend);
 const composerOption=()=>document.querySelector('[data-composer-destination-picker] button[data-value="` + project.ID + `"]');
 message.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));
 await wait(()=>composerOption() && composerOption().getClientRects().length>0);
 assert(resumedRequests.length===0,'request sent before choosing owner');
 composerOption().click();
 await wait(()=>resumedRequests.length===1);
 assert(resumedRequests[0].destination_project==='` + project.ID + `','resumed send lost project');
 assert(resumedRequests[0].category==='active','resumed send lost Active category');
 assert(resumedRequests[0].message==='Run after choosing the project','resumed send lost message');
 assert(projectRow.querySelector('[data-property-label]').textContent.trim()==='Second browser project · Local','Details did not follow composer picker');
 destination.dispatchEvent(new Event('change',{bubbles:true}));
 await new Promise(resolve=>setTimeout(resolve,80));
 assert(resumedRequests.length===1,'selection sent twice');
 // Closing the picker cancels the pending Send, not the draft.
 destination.value='';destination.dispatchEvent(new Event('change',{bubbles:true}));
 // Changing the destination refreshes server models asynchronously. Wait until
 // Send is enabled before exercising its missing-project picker behavior.
 await wait(()=>draftForm.dataset.destinationModelsPending==='false' && !draftForm.querySelector('button[type="submit"]').disabled);
 message.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));
 await wait(()=>composerOption() && composerOption().getClientRects().length>0);
 document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true,cancelable:true}));
 await wait(()=>composerProject.getAttribute('aria-expanded')==='false');
 assert(message.value==='Run after choosing the project','cancel lost the draft');
 composerProject.click();
 await wait(()=>composerOption() && composerOption().getClientRects().length>0);
 composerOption().click();
 await new Promise(resolve=>setTimeout(resolve,80));
 assert(resumedRequests.length===1,'cancelled send resumed on later selection');
 draftForm.removeEventListener('htmx:beforeRequest',captureSend);
 window.fetch=originalModelFetch;
 window.ovModelPicker.taskCatalogOptions=taskOptions;

 for (const scope of ['` + project.ID + `','__all_projects__']) {
  window.openVibelyNavigate('/tasks/` + task.ID + `?project_id='+scope);
  await wait(()=>document.getElementById('project-selector').value===scope && location.pathname==='/tasks/` + task.ID + `');
  for (const action of ['merge','rebase','abort','resolve']) {
   const detail={path:'/tasks/` + task.ID + `/worktree/'+action,verb:'post',parameters:{}};
   document.body.dispatchEvent(new CustomEvent('htmx:configRequest',{bubbles:true,detail:detail}));
   assert(new URL(detail.path,location.href).searchParams.get('project_id')===scope,'worktree action missing scope: '+scope+' '+action);
  }
 }
 }catch(e){outcome=String(e.stack||e)+' url='+location.href}
 // Closing Chrome after receipt can abort the response. Report only once per viewport.
 await fetch('/browser-result',{method:'POST',body:outcome});
 })();</script>`
	result := make(chan string, 1)
	startTaskScope := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/events/ws" {
			app.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodPatch && r.URL.Path == "/tasks/"+task.ID+"/category" {
			select {
			case startTaskScope <- r.URL.Query().Get("project_id"):
			default:
				t.Error("unexpected additional Start Task request")
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/browser-rename" {
			current, err := stores.Tasks.GetByID(bootstrapRequest(r).Context(), task.ID)
			if err != nil || current == nil {
				http.Error(w, "task lookup failed", http.StatusInternalServerError)
				return
			}
			current.Title += " renamed"
			if err := stores.Tasks.Update(bootstrapRequest(r).Context(), current); err != nil {
				http.Error(w, err.Error(), http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/browser-publish" {
			h.broadcaster.Publish(events.TaskEvent{Type: events.TaskEventType(r.URL.Query().Get("type")), ProjectID: r.URL.Query().Get("project")})
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/browser-result" {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 8000))
			select {
			case result <- string(body):
			default:
			}
			w.WriteHeader(204)
			return
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, r)
		for key, values := range rec.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = io.WriteString(w, strings.Replace(rec.Body.String(), "</body>", runner+"</body>", 1))
	}))
	defer server.Close()
	for _, size := range []string{"1280,900", "390,844"} {
		t.Run(size, func(t *testing.T) {
			cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run", "--no-default-browser-check", "--window-size="+size, server.URL+"/tasks?project_id=default")
			require.NoError(t, startHandlerBrowserProcess(t, cmd))
			defer stopHandlerBrowserProcess(t, cmd)
			select {
			case outcome := <-result:
				require.Equal(t, "pass", outcome)
				select {
				case scope := <-startTaskScope:
					require.Equal(t, "__all_projects__", scope, "Start Task lost scope")
				default:
					t.Fatal("Start Task did not send the expected category PATCH")
				}
			case <-time.After(50 * time.Second):
				t.Fatal("browser timed out")
			}
		})
	}
}

func TestBrowserFunctional_AllProjectsDesktopRestoresSavedLocationInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.insightsSvc = service.NewInsightsService(stores.Insights, stores.Tasks, stores.Projects, stores.LLMConfigs)
	h.SetDesktopMode(true)
	h.usageAnalyticsSvc = service.NewUsageAnalyticsService(stores.Usage, stores.LLMConfigs)
	require.NoError(t, h.settingsRepo.Set(preferenceOwnerContext(t), uiPreferenceSelectedProjectIDKey, models.AllProjectsID))
	require.NoError(t, h.settingsRepo.Set(preferenceOwnerContext(t), "ui.project_locations", `{"__all_projects__":"/analytics?project_id=__all_projects__&range=7d#usage"}`))
	runner := `<script>
 (async()=>{try{
 const deadline=Date.now()+12000;
 // Analytics restores URL filters after Chart.js loads; the active view button marks that.
 while(!document.querySelector('#analytics-data') || !document.querySelector('[data-analytics-view].btn-primary') || document.querySelector('.htmx-request,.htmx-settling')){if(Date.now()>deadline)throw Error('restore timeout: '+location.href);await new Promise(r=>setTimeout(r,30));}
 if(location.pathname+location.search+location.hash!=='/analytics?project_id=__all_projects__&range=7d&ov_org=default#usage')throw Error('wrong location '+location.href);
 if(document.getElementById('project-selector').value!=='__all_projects__')throw Error('wrong project');
 if(document.getElementById('dateRange').value!=='7')throw Error('lost range');
 await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)})}})();
 </script>`
	result := make(chan string, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/browser-result" {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 8000))
			select {
			case result <- string(body):
			default:
			}
			w.WriteHeader(204)
			return
		}
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, r)
		for key, values := range rec.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = io.WriteString(w, strings.Replace(rec.Body.String(), "</body>", runner+"</body>", 1))
	}))
	defer server.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run", "--window-size=1280,900", server.URL+"/chat")
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	select {
	case outcome := <-result:
		require.Equal(t, "pass", outcome)
	case <-time.After(30 * time.Second):
		t.Fatal("desktop restoration timed out")
	}
}
