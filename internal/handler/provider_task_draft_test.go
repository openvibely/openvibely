package handler

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/static"
	"github.com/stretchr/testify/require"
)

func providerTaskDraftFixture(t *testing.T) (*Handler, *echo.Echo, persistence.LLMConfigStore, string, string, string) {
	t.Helper()
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	ctx := targetOwnerContext(t)
	personal := &models.LLMConfig{Name: "Personal", Provider: models.ProviderOpenAI, Model: "gpt-5.6-luna", AuthMethod: models.AuthMethodAPIKey, APIKey: "personal-key", IsDefault: true}
	_, err := repo.CreateProviderConnection(ctx, personal, "Personal")
	require.NoError(t, err)
	work := &models.LLMConfig{Name: "Work", Provider: models.ProviderOpenAI, Model: personal.Model, AuthMethod: models.AuthMethodAPIKey, APIKey: "work-key"}
	p, err := repo.CreateProviderConnection(ctx, work, "Work")
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: work.Model, Visible: true}, {ID: "work-project-default", Visible: true}}, "live"))
	options, err := repo.ListPickerOptions(ctx)
	require.NoError(t, err)
	var projectDefault string
	for _, cfg := range options {
		if cfg.ProviderConnectionID == p.ID && cfg.Model == "work-project-default" {
			projectDefault = cfg.ID
		}
	}
	require.NotEmpty(t, projectDefault)
	project, err := h.projectRepo.GetByID(ctx, "default")
	require.NoError(t, err)
	project.DefaultAgentConfigID = &projectDefault
	require.NoError(t, h.projectRepo.Update(ctx, project))
	// Both Work models disappear; Personal still offers the same model as the draft.
	require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "replacement", Visible: true}}, "live"))
	return h, e, repo, work.ID, projectDefault, personal.ID
}

func TestTaskDraftOptionsRetainHiddenAccountAndProjectDefault(t *testing.T) {
	_, e, _, work, projectDefault, personal := providerTaskDraftFixture(t)
	for _, path := range []string{"/tasks/new?project_id=default", "/tasks/new?model_options=1&project_id=default&current_id=" + work} {
		response := htmxGet(e, path)
		require.Equal(t, http.StatusOK, response.Code, response.Body.String())
		if !strings.Contains(path, "model_options") {
			require.Contains(t, response.Body.String(), `data-project-default="`+projectDefault+`"`)
			require.NotContains(t, response.Body.String(), personal)
			continue
		}
		require.Contains(t, response.Body.String(), `data-picker-effective-id="`+projectDefault+`"`)
		require.Contains(t, response.Body.String(), `data-value="`+personal+`"`)
		if strings.Contains(path, "model_options") {
			require.Contains(t, response.Body.String(), `data-value="`+work+`"`)
		}
	}
	response := htmxGet(e, "/tasks/new?model_options=1&project_id=default&current_id="+remoteid.ID("0123456789abcdef", work))
	require.Equal(t, http.StatusBadRequest, response.Code)
}

func TestBrowserFunctional_TaskDraftRetiredAccountInChrome(t *testing.T) {
	_, e, _, work, projectDefault, personal := providerTaskDraftFixture(t)
	scenario := `
 if(!sessionStorage.getItem('provider-draft-seeded')){
  sessionStorage.setItem('provider-draft-seeded','1');
  sessionStorage.setItem('openvibely.new-task-composer.default',JSON.stringify({message:'Keep my Work draft',model:'` + work + `'}));
  location.reload();return;
 }
 await wait(()=>document.getElementById('task-thread-form-agent-id')?.value==='` + work + `' && document.getElementById('task-thread-form').dataset.destinationModelsPending==='false');
 const form=document.getElementById('task-thread-form'),picker=document.getElementById('task-thread-form-agent-select'),input=document.getElementById('task-thread-form-agent-id');
 assert(document.getElementById('task-message-input').value==='Keep my Work draft','lost draft text');
 assert(picker.parentElement.querySelector('li[data-value="default"]').dataset.pickerEffectiveId==='` + projectDefault + `','hidden project default replaced by global default');
 assert(input.value!=='` + personal + `','selected Personal');
 // Keep startup's destination refresh out of the controlled model lookups below.
 await wait(()=>form.dataset.destinationCatalogPending==='false' && !picker.disabled);
 let refreshed=0;const original=window.ovModelPicker.taskCatalogOptions;
 window.ovModelPicker.taskCatalogOptions=async(...args)=>{refreshed++;return original(...args)};
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>refreshed>0 && form.dataset.destinationModelsPending==='false');
 assert(input.value==='` + work + `','background refresh changed account');
 assert(picker.dataset.currentValue==='` + work + `','picker lost Work identity');
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 await wait(()=>refreshed>1 && form.dataset.destinationModelsPending==='false');
 const detailChoices=document.querySelector('#task-property-picker [data-options="agent_id"]');
 assert(!detailChoices.querySelector('[data-value="` + work + `"]') && !detailChoices.querySelector('[data-value="` + projectDefault + `"]'),'Details offered a hidden model');
 assert(detailChoices.querySelector('[data-value="` + personal + `"]'),'Details omitted the visible model');
 assert(input.value==='` + work + `' && document.querySelector('[data-detail-property="agent_id"]').dataset.value===input.value,'Settings refresh replaced the saved hidden model');
 // Same-server reconnect reloads lock both pickers and Send, then recover
 // the original account on failure without throwing away the cached options.
 let finishLookup;
 window.ovModelPicker.taskCatalogOptions=()=>new Promise((_,reject)=>finishLookup=reject);
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>!!finishLookup);
 assert(picker.disabled,'model picker not disabled during reload');
 assert(form.querySelector('[id$="-primary-action"] button[type="submit"]').disabled,'Send not disabled during reload');
 assert(document.querySelector('[data-detail-property="agent_id"]').disabled,'Details picker not disabled during reload');
 finishLookup(Error('unavailable'));
 await wait(()=>form.dataset.destinationModelsPending==='false');
 assert(!picker.disabled && input.value==='` + work + `','failed lookup lost Work selection');
 // If the saved ID cannot be resolved at all, sending must await an explicit choice.
 const without=id=>async(...args)=>{
  const catalog=document.createElement('div');
  catalog.innerHTML=await original(...args);
  catalog.querySelector('li[data-value="'+id+'"]')?.remove();
  return catalog.innerHTML;
 };
 window.ovModelPicker.taskCatalogOptions=without(input.value);
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>form.dataset.destinationModelChoiceRequired==='true');
 assert(input.value==='` + work + `','missing model silently replaced');
 assert(form.dataset.destinationModelsPending==='true','send not blocked');
 const send=form.querySelector('[id$="-primary-action"] button[type="submit"]');
 finishLookup=null;
 window.ovModelPicker.taskCatalogOptions=()=>new Promise((_,reject)=>finishLookup=reject);
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>!!finishLookup);
 finishLookup(Error('unavailable'));
 await wait(()=>!picker.disabled);
 assert(send.disabled && form.dataset.destinationModelsPending==='true','failed retry enabled Send for a missing model');
 assert(input.value==='` + work + `','failed retry replaced the missing model');
 window.ovModelPicker.taskCatalogOptions=original;
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>!picker.disabled && !send.disabled);
 assert(input.value==='` + work + `' && !form.dataset.destinationModelChoiceRequired,'successful retry did not restore Work');
 // Restore a different draft while the composer still remembers Work.
 const savedModel='` + personal + `';
 sessionStorage.setItem('openvibely.new-task-composer.default',JSON.stringify({message:'Personal draft',model:savedModel}));
 window.ovModelPicker.taskCatalogOptions=without(savedModel);
 // Personal must also be absent from the rendered options for draft restoration
 // to look it up on the server.
 picker.parentElement.querySelector('li[data-value="'+savedModel+'"]').remove();
 document.body.dispatchEvent(new Event('htmx:historyRestore'));
 await wait(()=>form.dataset.destinationModelChoiceRequired==='true');
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 await wait(()=>!picker.disabled);
 assert(input.value===savedModel && send.disabled,'returning from Settings changed the missing draft selection');
 assert(picker.querySelector('.chat-custom-select-label').textContent.includes('Saved model unavailable'),'missing model warning lost');
 window.ovModelPicker.taskCatalogOptions=original;
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 await wait(()=>!picker.disabled && !send.disabled);
 assert(input.value===savedModel && picker.dataset.currentValue===savedModel,'returning from Settings did not restore the available draft model');
 // An older response still lists Personal after it was removed in Settings.
 const lookups=[];
 window.ovModelPicker.taskCatalogOptions=()=>new Promise((resolve,reject)=>lookups.push(value=>value instanceof Error?reject(value):resolve(value)));
 const beforeRemoval=picker.parentElement.querySelector('.chat-custom-select-options').innerHTML;
 const afterRemoval=document.createElement('div');
 afterRemoval.innerHTML=beforeRemoval;
 afterRemoval.querySelector('li[data-value="'+savedModel+'"]').remove();
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 assert(lookups.length===2,'Settings return reused an older lookup');
 assert(send.disabled,'Send unlocked before the fresh response');
 lookups[1](afterRemoval.innerHTML);
 await wait(()=>!picker.disabled && form.dataset.destinationModelChoiceRequired==='true');
 lookups[0](beforeRemoval);
 await new Promise(resolve=>setTimeout(resolve,0));
 assert(send.disabled && input.value===savedModel,'older response unlocked Send or replaced the saved model');
 assert(!picker.parentElement.querySelector('li[data-value="'+savedModel+'"]'),'older response restored the removed menu option');
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 lookups[2](beforeRemoval);
 await wait(()=>!send.disabled && !picker.disabled);
 const details=document.querySelector('[data-detail-property="agent_id"]');
 const detailsLabel=details.querySelector('[data-property-label]');
 const selectedLabel=picker.querySelector('.chat-custom-select-label').textContent;
 assert(details.dataset.value===savedModel && detailsLabel.textContent===selectedLabel && selectedLabel!=='Default','unexpected initial Details model');
 window._setChatCustomSelectValue(picker,'auto');
 picker.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value:'auto'}}));
 assert(details.dataset.value==='','could not prepare a different Details selection');
 sessionStorage.setItem('openvibely.new-task-composer.default',JSON.stringify({message:'Personal draft',model:savedModel}));
 document.body.dispatchEvent(new Event('htmx:historyRestore'));
 assert(picker.dataset.currentValue===savedModel && details.dataset.value===savedModel && detailsLabel.textContent===selectedLabel,'restoring a listed model left Details on the previous choice');
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 assert(details.dataset.value===savedModel && detailsLabel.textContent===selectedLabel,'pending Settings refresh replaced the Details model');
 lookups[3](Error('unavailable'));
 await wait(()=>picker.querySelector('.chat-custom-select-label').textContent==='Retry loading models');
 assert(send.disabled && form.dataset.destinationModelsPending==='true','failed Settings refresh enabled Send using cached models');
 assert(input.value===savedModel && details.dataset.value===savedModel && detailsLabel.textContent===selectedLabel,'failed Settings refresh changed the model shown in Details');
`
	runTaskModelScenario(t, e, "/tasks/new?project_id=default", scenario)
}

func TestBrowserFunctional_TaskDraftRestoredDuringFailedModelRefreshInChrome(t *testing.T) {
	_, e, _, _, _, personal := providerTaskDraftFixture(t)
	scenario := `
 const form=document.getElementById('task-thread-form'), picker=document.getElementById('task-thread-form-agent-select');
 const input=form.querySelector('[name="agent_id"]'), send=form.querySelector('[id$="-primary-action"] button[type="submit"]');
 const details=document.querySelector('[data-detail-property="agent_id"]');
 // Send also waits for the independently loaded destination catalog. Settle
 // startup before isolating failure of the model refresh below.
 await wait(()=>!picker.disabled && form.dataset.destinationModelsPending==='false' && form.dataset.destinationCatalogPending==='false');
 const original=window.ovModelPicker.taskCatalogOptions;
 for(const [model,available] of [['` + personal + `',true],['missing-model',false]]){
  let finishLookup;
  // Only intercept the lookup started by this dispatch. Startup and history
  // restoration may independently refresh the catalog.
  window.ovModelPicker.taskCatalogOptions=()=>new Promise((_,reject)=>finishLookup=reject);
  try { form.dispatchEvent(new Event('composer-destination-catalog-updated')); }
  finally { window.ovModelPicker.taskCatalogOptions=original; }
  assert(!!finishLookup,'expected the test refresh to start a model lookup');
  sessionStorage.setItem('openvibely.new-task-composer.default',JSON.stringify({message:'Draft for '+model,model}));
  document.body.dispatchEvent(new Event('htmx:historyRestore'));
  assert(input.value===model && send.disabled,'draft was not restored during the refresh');
  finishLookup(Error('unavailable'));
  await wait(()=>!picker.disabled && form.dataset.destinationCatalogPending==='false' && form.dataset.modelCatalogPending!=='true');
  assert(input.value===model && picker.dataset.currentValue===model && details.dataset.value===model,'failed refresh replaced the restored model');
  const option=Array.from(picker.parentElement.querySelectorAll('li[data-value]')).find(item=>item.dataset.value===model);
  const label=available ? option.dataset.pickerDisplayName : 'Saved model unavailable — choose a model';
  assert(picker.querySelector('.chat-custom-select-label').textContent===label && details.querySelector('[data-property-label]').textContent===label,'incorrect restored model label');
  assert(send.disabled===!available && form.dataset.destinationModelsPending===String(!available),'incorrect Send state after restoring the draft');
 }
`
	runTaskModelScenario(t, e, "/tasks/new?project_id=default", scenario)
}

func TestBrowserFunctional_TaskDetailsPreservesHiddenSelectionWithoutOfferingItInChrome(t *testing.T) {
	h, e, _, hidden, _, personal := providerTaskDraftFixture(t)
	task := createTask(t, h, "default", "Hidden model", func(task *models.Task) { task.AgentID = &hidden })
	scenario := `
 const picker=document.getElementById('task-thread-form-agent-select'),form=picker.closest('form');
 await wait(()=>!!picker._ovModelState);
 await picker._ovModelState.ready;
 assert(picker.dataset.currentValue==='` + hidden + `' && form.querySelector('[name="agent_id"]').value==='` + hidden + `','opening the task replaced its hidden model');
 window.taskWorkspace.openPanel('details');
 const row=()=>document.querySelector('#tab-details [data-detail-property="agent_id"]');
 const menu=document.querySelector('#task-property-picker [data-options="agent_id"]');
 assert(row().dataset.value==='` + hidden + `','Details lost the saved hidden selection');
 row().click();
 assert(!menu.querySelector('[data-value="` + hidden + `"]'),'Details offers hidden model on initial load');
 assert(menu.querySelector('[data-value="` + personal + `"]'),'Details omitted visible model');
 menu.querySelector('[data-value="` + personal + `"]').click();
 await wait(()=>picker.dataset.currentValue==='` + personal + `');
 await picker._ovModelState.ready;
 row().click();
 assert(!menu.querySelector('[data-value="` + hidden + `"]'),'Details offers hidden model after switching to Personal');
 assert(menu.querySelector('[data-value=""]') && !menu.querySelector('[data-value="default"]'),'Details should offer Auto and named models');
 `
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", scenario)
}

func TestBrowserFunctional_TaskDetailsReplacesUnavailableModelInChrome(t *testing.T) {
	h, e, _, _, _, personal := providerTaskDraftFixture(t)
	task := createTask(t, h, "default", "Replace model", func(task *models.Task) { task.AgentID = &personal })
	scenario := `
 await wait(()=>document.getElementById('task-thread-form-agent-select')?._ovModelState);
 const picker=document.getElementById('task-thread-form-agent-select'),form=picker.closest('form');
 await picker._ovModelState.ready;
 const original=window.fetch;
 let finishPromptSave;
 window.fetch=async(url,...args)=>{
  if(String(url).includes('/details/property') && args[0]?.body?.get('field')==='prompt'){
   await new Promise(resolve=>finishPromptSave=resolve);
   return original(url,...args);
  }
  if(String(url).includes('/details/property'))throw Error('unexpected HTTP model save');
  return original(url,...args);
 };
 const removeModel=()=>{
  const catalog=document.createElement('div');
  catalog.innerHTML=picker.parentElement.querySelector('.chat-custom-select-options').innerHTML;
  catalog.querySelector('li[data-value="` + personal + `"]').remove();
  const added=document.createElement('li');
  added.dataset.value='new-model';
  added.dataset.pickerName='New model';
  catalog.appendChild(added);
  document.dispatchEvent(new CustomEvent('openvibely:task-catalog',{detail:{server:'',user:document.documentElement.dataset.preferenceUserId,options:'{}',selected:'default',current_id:'` + personal + `',html:catalog.innerHTML}}));
 };
 window.taskWorkspace.openPanel('details');
 document.querySelector('[data-detail-editor="prompt"]').click();
 const dialog=document.getElementById('task-detail-text-editor');
 dialog.querySelector('ov-editor').value='Updated prompt';
 dialog.querySelector('[type="submit"]').click();
 await wait(()=>!!finishPromptSave && !picker.disabled);
 removeModel();
 await wait(()=>form.dataset.modelCatalogPending==='true' && !!picker._ovModelState.catalogError);
 finishPromptSave();
 await wait(()=>!dialog.open);
 document.querySelector('#tab-details [data-detail-property="agent_id"]').click();
 const menu=document.getElementById('task-property-picker');
 const detailOptions=menu.querySelector('[data-options="agent_id"]');
 assert(!detailOptions.querySelector('[data-value="` + personal + `"]'),'Details still offers the removed model');
 assert(detailOptions.querySelector('[data-value="new-model"]')?.textContent==='New model','Details omitted the new model');
 assert(detailOptions.querySelector('[data-value=""]')?.textContent==='Auto','Details lost Auto');
 assert(!detailOptions.querySelector('button:disabled'),'prompt save left model choices disabled');
 detailOptions.querySelector('[data-value="new-model"]').click();
 await wait(()=>Array.from(document.querySelectorAll('.toast-notification.alert-error .toast-message-container span')).some(span=>span.textContent==='Could not save model settings. Try again.'));
 assert(picker.dataset.currentValue==='` + personal + `' && form.dataset.modelCatalogPending==='true','failed save changed selection or unblocked Send');
 document.querySelector('#tab-details [data-detail-property="agent_id"]').click();
 detailOptions.querySelector('button[data-value=""]').click();
 await wait(()=>picker.dataset.currentValue==='auto');
 await picker._ovModelState.ready;
 assert(!picker._ovModelState.catalogError && form.dataset.modelCatalogPending!=='true','saved replacement left Send blocked');
`
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", scenario)
}

func runTaskModelScenario(t *testing.T, e *echo.Echo, path, scenario string) {
	t.Helper()
	if testing.Short() {
		t.Skip("browser test")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome unavailable")
	}
	result := make(chan string, 1)
	runner := `<script>(async()=>{
 const wait=fn=>new Promise((resolve,reject)=>{const end=Date.now()+15000;(function poll(){if(fn())return resolve();if(Date.now()>end)return reject(Error('timeout '+fn));setTimeout(poll,25)})();});
 const assert=(ok,msg)=>{if(!ok)throw Error(msg)};
 try {
` + scenario + `
 await fetch('/browser-result',{method:'POST',body:'pass'});
 }catch(e){await fetch('/browser-result',{method:'POST',body:String(e.stack||e)});}
 })();</script>`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/events/ws" {
			e.ServeHTTP(w, signedIn(r))
			return
		}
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
		e.ServeHTTP(rec, signedIn(r))
		for key, values := range rec.Header() {
			for _, value := range values {
				w.Header().Add(key, value)
			}
		}
		w.WriteHeader(rec.Code)
		_, _ = io.WriteString(w, strings.Replace(rec.Body.String(), "</body>", runner+"</body>", 1))
	}))
	defer srv.Close()
	withLivePage(t, modelBrowser, chrome, srv.URL+path, func() {
		select {
		case outcome := <-result:
			require.Equal(t, "pass", outcome)
		case <-time.After(45 * time.Second):
			t.Fatal("browser timed out")
		}
	})
}

func TestBrowserFunctional_TaskDraftLiveCatalogRetainsExplicitModelInChrome(t *testing.T) {
	h, e, repo, work, _, personal := providerTaskDraftFixture(t)
	ctx := targetOwnerContext(t)
	cfg, err := repo.GetByID(ctx, work)
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, cfg.ProviderConnectionID, []models.DiscoveredModel{{ID: cfg.Model, Visible: true}}, "live"))
	e.POST("/test/discovery", func(c echo.Context) error {
		if err := repo.SaveProviderCatalog(ctx, cfg.ProviderConnectionID, []models.DiscoveredModel{{ID: "replacement", Visible: true}}, "live"); err != nil {
			return err
		}
		h.broadcastProviderCatalog()
		return c.NoContent(http.StatusNoContent)
	})
	e.POST("/test/delete", func(c echo.Context) error {
		if err := repo.DeleteProviderConnection(ctx, cfg.ProviderConnectionID); err != nil {
			return err
		}
		h.broadcastProviderCatalog()
		return c.NoContent(http.StatusNoContent)
	})
	runTaskModelScenario(t, e, "/tasks/new?project_id=default", `
 const p=document.getElementById('task-thread-form-agent-select');
 await wait(()=>p?._ovModelState && !p.disabled);
 const send=p.form.querySelector('[id$="-primary-action"] button[type="submit"]');
 const work='`+work+`',personal='`+personal+`';
 const choose=value=>{window._setChatCustomSelectValue(p,value);p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}))};
 const saved=new Promise(done=>document.addEventListener('openvibely:task-catalog',e=>{if(e.detail.selected===work)done()}));
 choose(work);await saved;
 // Startup destination discovery also locks Send. Isolate the provider refresh below.
 await wait(()=>p.form.dataset.destinationCatalogPending==='false' && !p.disabled);
 assert(!send.disabled,'Send blocked before discovery');
 const label=p.querySelector('.chat-custom-select-label').textContent;
 const disabled=new MutationObserver(()=>{disabled.changed=true});
 disabled.observe(send,{attributes:true,attributeFilter:['disabled']});
 assert((await fetch('/test/discovery',{method:'POST'})).ok,'discovery failed');
 const option=()=>p.parentElement.querySelector('li[data-value="'+work+'"]');
 await wait(()=>p._ovModelState.catalogError || option()?.dataset.pickerHidden==='true');
 disabled.disconnect();
 assert(!disabled.changed && !send.disabled && !p._ovModelState.catalogError,'discovery blocked Send');
 assert(p.form.elements.agent_id.value===work && p.querySelector('.chat-custom-select-label').textContent===label,'changed provider account or label');
 assert(!document.querySelector('#task-property-picker [data-options="agent_id"] [data-value="'+work+'"]'),'hidden account offered in Details');
 const child=document.querySelector('#task-chain-panel select[name=chain_child_agent_id]');
 assert(child && ![...child.options].some(o=>o.value===work),'hidden account offered for child task');
 assert((await fetch('/test/delete',{method:'POST'})).ok,'delete failed');
 await wait(()=>p._ovModelState.catalogError && send.disabled);
 assert(!option() && p.form.elements.agent_id.value===work,'silently replaced deleted model');
 choose(personal);
 assert(!send.disabled && !p._ovModelState.catalogError,'replacement did not unlock Send');
 assert(!performance.getEntriesByType('resource').some(e=>/model_options=1|conversation\/model-options/.test(e.name)),'unexpected catalog GET');`)
}

func TestBrowserFunctional_TaskDraftLiveCatalogRetainsFollowUpModelInChrome(t *testing.T) {
	for _, scenario := range []string{"same parent", "different parent", "editor only", "during refresh"} {
		t.Run(scenario, func(t *testing.T) {
			h, e, repo, work, _, personal := providerTaskDraftFixture(t)
			ctx := targetOwnerContext(t)
			cfg, err := repo.GetByID(ctx, work)
			require.NoError(t, err)
			require.NoError(t, repo.SaveProviderCatalog(ctx, cfg.ProviderConnectionID, []models.DiscoveredModel{{ID: cfg.Model, Visible: true}}, "live"))
			e.POST("/test/discovery", func(c echo.Context) error {
				if err := repo.SaveProviderCatalog(ctx, cfg.ProviderConnectionID, []models.DiscoveredModel{{ID: "replacement", Visible: true}}, "live"); err != nil {
					return err
				}
				h.broadcastProviderCatalog()
				return c.NoContent(http.StatusNoContent)
			})
			parentID, savedID := personal, work
			switch scenario {
			case "same parent":
				parentID = work
			case "editor only":
				savedID = personal
			}
			runTaskModelScenario(t, e, "/tasks/new?project_id=default", `
 const p=document.getElementById('task-thread-form-agent-select');
 await wait(()=>p?._ovModelState && !p.disabled);
 const parentID='`+parentID+`', savedID='`+savedID+`', work='`+work+`';
 window._setChatCustomSelectValue(p,parentID);
 p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value:parentID}}));
 const panel=document.querySelector('#task-chain-panel'), form=panel.querySelector('[data-chain-form]');
 const child=form.elements.chain_child_agent_id, override=form.elements.chain_child_model;
 panel.querySelector('[data-chain-add]').click();
 child.value=savedID; override.value='saved'; form.requestSubmit();
 panel.querySelector('[data-chain-card] [data-chain-open]').click();
 child.value=work; override.value='editing';
 if ('`+scenario+`'==='during refresh') {
   // Hold the initial lookup until discovery removes a previously visible child.
   const watch=window.watchTaskCatalog;
   let initial;
   window.watchTaskCatalog=async (...args)=>{
     window.watchTaskCatalog=watch;
     initial=watch(...args);
     await new Promise(done=>document.addEventListener('openvibely:task-catalog',function changed({detail}){
       if (!JSON.stringify(detail.models || []).includes('replacement')) return;
       document.removeEventListener('openvibely:task-catalog',changed);
       done();
     }));
     return initial;
   };
   p.form.dispatchEvent(new Event('composer-destination-catalog-updated'));
   assert(p.disabled,'destination did not refresh');
   // Ensure the first snapshot predates discovery even on a slow runner.
   const before=await initial;
   assert(!JSON.stringify(before.models).includes('replacement'),'initial catalog already refreshed');
 }
 assert((await fetch('/test/discovery',{method:'POST'})).ok,'discovery failed');
 await wait(()=>![...child.options].some(o=>o.value===work && !o.hidden));
 const data=new FormData(p.form);
 assert(data.get('chain_child_agent_id')===savedID && data.get('chain_child_model')==='saved','lost submitted follow-up');
 assert(child.value===work && override.value==='editing','lost editor values');
 assert(p.form.elements.agent_id.value===parentID,'parent changed');
 form.requestSubmit();
 const edited=new FormData(p.form);
 assert(edited.get('chain_child_agent_id')===work && edited.get('chain_child_model')==='editing','edited follow-up not saved');
 `)
		})
	}
}

const delayDraftDestinationRefresh = `
 if(scenario==='destination'){
   // Let the catalog update while the destination picker is loading.
   const read=window.ovModelPicker.taskCatalogOptions;
   window.ovModelPicker.taskCatalogOptions=async (...args)=>{
     window.ovModelPicker.taskCatalogOptions=read;
     await new Promise(done=>document.addEventListener('openvibely:task-catalog',done,{once:true}));
     return read(...args);
   };
   p.form.dispatchEvent(new Event('composer-destination-catalog-updated'));
   assert(p.disabled,'destination did not refresh');
 }
`

func TestBrowserFunctional_TaskDraftDefaultFallbackSettingsInChrome(t *testing.T) {
	for _, scenario := range []string{"live", "destination", "draft override"} {
		t.Run(scenario, func(t *testing.T) {
			t.Run("fallback", func(t *testing.T) { testDraftDefaultFallback(t, scenario) })
			t.Run("resolution", func(t *testing.T) { testDraftDefaultResolution(t, scenario) })
		})
	}
}

// Inspect the outgoing Send after the composer has applied any overrides.
const checkDraftSend = `
 const sendDraft=async data=>{
   // The live catalog can update the picker before the startup destination
   // request finishes. Submit once the composer can accept the draft.
   const form=p.form;
   await wait(()=>form['htmx-internal-data'] && !p.disabled && !form._composerSendBlocked());
   const input=document.getElementById('task-message-input');
   input.value='Check draft settings';input.dispatchEvent(new Event('input',{bubbles:true}));
   let sent;
   form.addEventListener('htmx:beforeRequest',event=>{
     if(event.detail.elt!==form)return;
     event.preventDefault();sent=event.detail.requestConfig.parameters;
   });
   form.requestSubmit();
   await wait(()=>sent);
   for(const key of ['agent_id','reasoning_effort','service_tier']){
     assert((sent[key]||'')===(data.get(key)||''),'Send changed '+key);
   }
 };
`

func testDraftDefaultFallback(t *testing.T, scenario string) {
	h, e, repo, work, _, _ := providerTaskDraftFixture(t)
	ctx := targetOwnerContext(t)
	cfg, err := repo.GetByID(ctx, work)
	require.NoError(t, err)
	require.NoError(t, repo.SaveProviderCatalog(ctx, cfg.ProviderConnectionID, []models.DiscoveredModel{{ID: cfg.Model, Visible: true}}, "live"))
	fallback := createAgent(t, repo, func(m *models.LLMConfig) {
		m.Name = "Project default"
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.1-sol"
	})
	project, err := h.projectRepo.GetByID(ctx, "default")
	require.NoError(t, err)
	project.DefaultAgentConfigID = &fallback.ID
	require.NoError(t, h.projectRepo.Update(ctx, project))
	controls := conversationModelRequest{AgentID: fallback.ID, Tier: "priority", Effort: "high", RememberTier: true, RememberEffort: true}
	require.NoError(t, h.settingsRepo.SetMany(ctx, controls.taskPreferences("", fallback.ID, fallback.Model)))
	selection := conversationModelRequest{AgentID: work, RememberModel: true}
	require.NoError(t, h.settingsRepo.SetMany(ctx, selection.taskPreferences("", work, cfg.Model)))
	e.POST("/test/discovery", func(c echo.Context) error {
		if err := repo.SaveProviderCatalog(ctx, cfg.ProviderConnectionID, []models.DiscoveredModel{{ID: "replacement", Visible: true}}, "live"); err != nil {
			return err
		}
		h.broadcastProviderCatalog()
		return c.NoContent(http.StatusNoContent)
	})
	runTaskModelScenario(t, e, "/tasks/new?project_id=default", checkDraftSend+`
 const p=document.getElementById('task-thread-form-agent-select'), scenario='`+scenario+`';
 await wait(()=>p?._ovModelState && !p.disabled);
 assert(p.dataset.currentValue==='`+work+`','missing inherited model');
 const key=window.ovModelPicker.modelKey(p,'default');
 assert(key==='`+fallback.ID+`:`+fallback.Model+`','wrong project default');
 if(scenario==='draft override'){
   p.closest('#task-detail-content')._modelOverrides={[key]:{tier:'default'}};
 }
`+delayDraftDestinationRefresh+`
 assert((await fetch('/test/discovery',{method:'POST'})).ok,'discovery failed');
 await wait(()=>!p.disabled && p.dataset.currentValue==='`+fallback.ID+`');
 const data=new FormData(p.form);
 assert(data.get('agent_id')==='`+fallback.ID+`','did not submit resolved model');
 assert(data.get('reasoning_effort')==='high','lost remembered effort');
 assert(data.get('service_tier')===(scenario==='draft override'?'default':'priority'),'wrong Fast mode');
 await sendDraft(data);`)
}

func testDraftDefaultResolution(t *testing.T, scenario string) {
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, repo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
	b := createAgent(t, repo, func(m *models.LLMConfig) {
		m.Name = "Second"
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.2-sol"
	})
	ctx := targetOwnerContext(t)
	require.NoError(t, repo.SetDefault(ctx, a.ID))
	controls := conversationModelRequest{AgentID: b.ID, Tier: "priority", Effort: "high", RememberTier: true, RememberEffort: true}
	require.NoError(t, h.settingsRepo.SetMany(ctx, controls.taskPreferences("", b.ID, b.Model)))
	e.POST("/test/default", func(c echo.Context) error {
		if err := repo.SetDefault(ctx, b.ID); err != nil {
			return err
		}
		h.broadcastProviderCatalog()
		return c.NoContent(http.StatusNoContent)
	})
	runTaskModelScenario(t, e, "/tasks/new?project_id=default", checkDraftSend+`
 const p=document.getElementById('task-thread-form-agent-select'), scenario='`+scenario+`';
 await wait(()=>p?._ovModelState && !p.disabled);
 const key=()=>window.ovModelPicker.modelKey(p,'default'), next='`+b.ID+`:`+b.Model+`';
 assert(p.dataset.currentValue==='`+a.ID+`' && key()==='`+a.ID+`:`+a.Model+`','wrong initial Default');
 if(scenario==='draft override') p.closest('#task-detail-content')._modelOverrides={[next]:{tier:'default'}};
`+delayDraftDestinationRefresh+`
 assert((await fetch('/test/default',{method:'POST'})).ok,'default change failed');
 await wait(()=>!p.disabled && key()===next);
 const data=new FormData(p.form);
 assert(data.get('agent_id')==='`+a.ID+`','open draft switched models');
 assert(!data.get('reasoning_effort') && !data.get('service_tier'),'open draft inherited another model controls');
 await sendDraft(data);`)
	runTaskModelScenario(t, e, "/tasks/new?project_id=default", `
 const p=document.getElementById('task-thread-form-agent-select');
 await wait(()=>p?._ovModelState && !p.disabled);
 const data=new FormData(p.form);
 assert(data.get('agent_id')==='`+b.ID+`','new draft did not use new default');
 assert(data.get('reasoning_effort')==='high','missing remembered reasoning');
 assert(data.get('service_tier')==='priority','wrong Fast mode');
 sessionStorage.setItem('openvibely.new-task-composer.default',JSON.stringify({message:'Legacy draft',model:'default'}));
 document.body.dispatchEvent(new Event('htmx:historyRestore'));
 await wait(()=>document.getElementById('task-message-input').value==='Legacy draft' && !p.disabled);
 assert(new FormData(p.form).get('agent_id')==='`+b.ID+`','legacy draft retained Default');
 p.click();
 await wait(()=>document.querySelector('#ov-mp-tab-pins'));
 document.querySelector('#ov-mp-tab-pins').click();
 await wait(()=>document.querySelector('#conversation-model-picker [data-model="auto"]'));
 assert(!document.querySelector('#conversation-model-picker [data-model="default"]'),'Default still selectable');`)
}

func TestBrowserFunctional_TaskDraftProjectDestinationModelInChrome(t *testing.T) {
	for _, scenario := range []string{"automatic", "manual"} {
		t.Run(scenario, func(t *testing.T) {
			h, e, repo := setupTestHandler(t)
			e.GET("/events/ws", h.LiveWebSocket)
			ctx := targetOwnerContext(t)
			model := func(name, id string) *models.LLMConfig {
				return createAgent(t, repo, func(m *models.LLMConfig) { m.Name = name; m.Provider = models.ProviderOpenAI; m.Model = id })
			}
			global := model("Global", "gpt-6.1-sol")
			target := model("Project", "gpt-6.2-sol")
			manual := model("Manual", "gpt-6-sol")
			require.NoError(t, repo.SetDefault(ctx, global.ID))
			project := createProject(t, h, "Destination")
			project.DefaultAgentConfigID = &target.ID
			require.NoError(t, h.projectRepo.Update(ctx, project))
			controls := conversationModelRequest{AgentID: target.ID, Tier: "priority", Effort: "high", RememberTier: true, RememberEffort: true}
			require.NoError(t, h.settingsRepo.SetMany(ctx, controls.taskPreferences("", target.ID, target.Model)))
			runTaskModelScenario(t, e, "/tasks/new?project_id=__all_projects__", `
 const p=document.getElementById('task-thread-form-agent-select'),dest=document.getElementById('new-task-project');
 const manual='`+scenario+`'==='manual', project='`+project.ID+`';
 await wait(()=>p?._ovModelState && !p.disabled);
 assert(p.dataset.currentValue==='`+global.ID+`','expected global model');
 window.taskWorkspace.openPanel('details');
 if(manual){
   document.querySelector('#tab-details [data-detail-property="agent_id"]').click();
   document.querySelector('#task-property-picker [data-options="agent_id"] [data-value="`+manual.ID+`"]').click();
   await wait(()=>p.dataset.currentValue==='`+manual.ID+`');
 }
 dest.closest('.inspector-property-row').click();
 const item=document.querySelector('#task-property-picker [data-options="destination_project"] button[data-value="'+project+'"]');
 await wait(()=>item?.getClientRects().length>0);
 const read=window.ovModelPicker.taskCatalogOptions;
 let release;
 const hold=new Promise(resolve=>release=resolve);
 window.ovModelPicker.taskCatalogOptions=async()=>{await hold;throw Error('catalog unavailable')};
 item.click();
 await wait(()=>dest.value===project && p.disabled);
 const label=p.querySelector('.chat-custom-select-label');
 const send=p.form.querySelector('[id$="-primary-action"] button[type="submit"]');
 assert(send.disabled,'Send enabled while loading');
 assert(manual ? !!label.textContent.trim() : !label.textContent.trim() && p.hasAttribute('data-picker-skeleton'),'wrong pending label '+label.textContent);
 release();
 if(!manual){
   await wait(()=>p.dataset.catalogFailed==='true');
   assert(send.disabled && p.form.dataset.destinationModelsPending==='true','stale destination can be submitted');
   assert(label.textContent==='Retry loading models','missing catalog error');
 }else{
   await wait(()=>!p.disabled);
   assert(p.dataset.currentValue==='`+manual.ID+`','lost manual choice');
 }
 window.ovModelPicker.taskCatalogOptions=read;
 if(manual)p.form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 else p.click();
 await wait(()=>dest.value===project && !p.disabled && window.ovModelPicker.modelKey(p,'default')==='`+target.ID+`:`+target.Model+`');
 await wait(()=>p.form.dataset.destinationCatalogPending==='false' && p.form.dataset.modelCatalogPending!=='true' && p.form.dataset.destinationAttachmentsPending!=='true');
 assert(!send.disabled,'Send still disabled after recovery');
 const data=new FormData(p.form);
 assert(data.get('agent_id')===(manual?'`+manual.ID+`':'`+target.ID+`'),'wrong destination model '+data.get('agent_id'));
 assert((data.get('reasoning_effort')||'')===(manual?'':'high'),'wrong reasoning');
 assert((data.get('service_tier')||'')===(manual?'':'priority'),'wrong Fast mode');`)
		})
	}
}

func TestBrowserFunctional_DeletedTaskModelInChrome(t *testing.T) {
	for _, scenario := range []string{"project", "global", "no replacement"} {
		t.Run(scenario, func(t *testing.T) {
			h, e, repo := setupTestHandler(t)
			e.GET("/events/ws", h.LiveWebSocket)
			ctx := targetOwnerContext(t)
			project := createProject(t, h, "Replacement")
			gone := createAgent(t, repo)
			task := createTask(t, h, project.ID, "Deleted model", func(m *models.Task) { m.AgentID = &gone.ID; m.Category = models.CategoryBacklog })
			want := ""
			if scenario == "no replacement" {
				configs, err := repo.List(ctx)
				require.NoError(t, err)
				for _, cfg := range configs {
					if cfg.ID != gone.ID {
						require.NoError(t, repo.Delete(ctx, cfg.ID))
					}
				}
			} else {
				local := createAgent(t, repo, func(m *models.LLMConfig) {
					m.Name = "Local"
					m.Model = "gpt-6.1-sol"
					m.Provider = models.ProviderOpenAI
				})
				global := createAgent(t, repo, func(m *models.LLMConfig) {
					m.Name = "Global"
					m.Model = "gpt-6.2-sol"
					m.Provider = models.ProviderOpenAI
				})
				project.DefaultAgentConfigID = &gone.ID
				want = global.ID
				if scenario == "project" {
					project.DefaultAgentConfigID = &local.ID
					want = local.ID
				}
				require.NoError(t, h.projectRepo.Update(ctx, project))
			}
			require.NoError(t, repo.Delete(ctx, gone.ID))
			stored, err := h.taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			if want == "" {
				require.Nil(t, stored.AgentID)
				e.POST("/test/add-replacement", func(c echo.Context) error {
					cfg := &models.LLMConfig{Name: "New replacement", Provider: models.ProviderOpenAI, Model: "gpt-6.2-sol", IsDefault: true}
					if err := repo.Create(c.Request().Context(), cfg); err != nil {
						return err
					}
					h.broadcastProviderCatalog()
					return c.String(http.StatusOK, cfg.ID)
				})
			} else {
				require.Equal(t, want, stored.ModelChoice())
			}
			runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id="+project.ID, `
 const p=document.getElementById('task-thread-form-agent-select'),want='`+want+`';
 await wait(()=>p?._ovModelState && !p.disabled);
 await p._ovModelState.ready;
 if(want){
   assert(new FormData(p.form).get('agent_id')===want,'wrong replacement '+p.dataset.currentValue);
   assert(!p.innerText.includes('Default'),'placeholder after model deletion');
 }else{
   const send=p.form.querySelector('[id$="-primary-action"] button[type="submit"]');
   assert(send?.disabled && p.form.dataset.modelCatalogPending==='true','send unlocked '+p.innerText);
   assert(p.innerText.includes('choose a model'),'missing replacement prompt '+p.innerText);
   const response=await fetch('/test/add-replacement',{method:'POST'});
   assert(response.ok,'failed to create replacement');
   const id=await response.text();
   await wait(()=>p.parentElement.querySelector('li[data-value="'+id+'"]'));
   assert(!send.disabled && p.dataset.currentValue===id && p.dataset.savedAgent==='default','new global default did not restore inheritance');
   // An explicit choice of that same model must still pin it.
   window._setChatCustomSelectValue(p,id);
   p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value:id}}));
   await p._ovModelState.pending;
   assert(p.dataset.savedAgent===id && !send.disabled && !p._ovModelState.catalogError,'replacement left Send blocked');
 }`)
		})
	}
}
