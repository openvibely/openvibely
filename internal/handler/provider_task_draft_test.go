package handler

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os/exec"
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
	ctx := context.Background()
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
		require.Contains(t, response.Body.String(), `data-picker-effective-id="`+projectDefault+`"`)
		require.Contains(t, response.Body.String(), `data-value="`+personal+`"`)
		if strings.Contains(path, "model_options") {
			require.Contains(t, response.Body.String(), `data-value="`+work+`"`)
		}
	}
	response := htmxGet(e, "/tasks/new?model_options=1&project_id=default&current_id="+remoteid.ID("0123456789abcdef", work))
	require.Equal(t, http.StatusBadRequest, response.Code)
}

func TestTaskDraftRetiredAccountInChrome(t *testing.T) {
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
 let refreshed=0;const original=window.fetch;window.fetch=async(...args)=>{const response=await original(...args);if(String(args[0]).includes('model_options=1'))refreshed++;return response;};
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
 window.fetch=async(...args)=>String(args[0]).includes('model_options=1')?await new Promise(resolve=>finishLookup=resolve):original(...args);
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>!!finishLookup);
 assert(picker.disabled,'model picker not disabled during reload');
 assert(form.querySelector('[id$="-primary-action"] button[type="submit"]').disabled,'Send not disabled during reload');
 assert(document.querySelector('[data-detail-property="agent_id"]').disabled,'Details picker not disabled during reload');
 finishLookup(new Response('unavailable',{status:503}));
 await wait(()=>form.dataset.destinationModelsPending==='false');
 assert(!picker.disabled && input.value==='` + work + `','failed lookup lost Work selection');
 // If the saved ID cannot be resolved at all, sending must await an explicit choice.
 window.fetch=async(...args)=>{if(String(args[0]).includes('model_options=1')){const url=new URL(args[0],location.href);url.searchParams.delete('current_id');return original(url.pathname+url.search);}return original(...args);};
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>form.dataset.destinationModelChoiceRequired==='true');
 assert(input.value==='` + work + `','missing model silently replaced');
 assert(form.dataset.destinationModelsPending==='true','send not blocked');
 const send=form.querySelector('[id$="-primary-action"] button[type="submit"]');
 finishLookup=null;
 window.fetch=async(...args)=>String(args[0]).includes('model_options=1')?await new Promise(resolve=>finishLookup=resolve):original(...args);
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>!!finishLookup);
 finishLookup(new Response('unavailable',{status:503}));
 await wait(()=>!picker.disabled);
 assert(send.disabled && form.dataset.destinationModelsPending==='true','failed retry enabled Send for a missing model');
 assert(input.value==='` + work + `','failed retry replaced the missing model');
 window.fetch=original;
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>!picker.disabled && !send.disabled);
 assert(input.value==='` + work + `' && !form.dataset.destinationModelChoiceRequired,'successful retry did not restore Work');
 // Restore a different draft while the composer still remembers Work.
 const savedModel='` + personal + `';
 sessionStorage.setItem('openvibely.new-task-composer.default',JSON.stringify({message:'Personal draft',model:savedModel}));
 window.fetch=async(...args)=>{
  const response=await original(...args);
  if(!String(args[0]).includes('model_options=1'))return response;
  const catalog=document.createElement('div');
  catalog.innerHTML=await response.text();
  catalog.querySelector('li[data-value="'+savedModel+'"]')?.remove();
  return new Response(catalog.innerHTML);
 };
 // Personal must also be absent from the rendered options for draft restoration
 // to look it up on the server.
 picker.parentElement.querySelector('li[data-value="'+savedModel+'"]').remove();
 document.body.dispatchEvent(new Event('htmx:historyRestore'));
 await wait(()=>form.dataset.destinationModelChoiceRequired==='true');
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 await wait(()=>!picker.disabled);
 assert(input.value===savedModel && send.disabled,'returning from Settings changed the missing draft selection');
 assert(picker.querySelector('.chat-custom-select-label').textContent.includes('Saved model unavailable'),'missing model warning lost');
 window.fetch=original;
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 await wait(()=>!picker.disabled && !send.disabled);
 assert(input.value===savedModel && picker.dataset.currentValue===savedModel,'returning from Settings did not restore the available draft model');
 // An older response still lists Personal after it was removed in Settings.
 const lookups=[];
 window.fetch=(url,...args)=>String(url).includes('model_options=1')
  ? new Promise(resolve=>lookups.push(resolve)) : original(url,...args);
 const beforeRemoval=picker.parentElement.querySelector('.chat-custom-select-options').innerHTML;
 const afterRemoval=document.createElement('div');
 afterRemoval.innerHTML=beforeRemoval;
 afterRemoval.querySelector('li[data-value="'+savedModel+'"]').remove();
 form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 assert(lookups.length===2,'Settings return reused an older lookup');
 assert(send.disabled,'Send unlocked before the fresh response');
 lookups[1](new Response(afterRemoval.innerHTML));
 await wait(()=>!picker.disabled && form.dataset.destinationModelChoiceRequired==='true');
 lookups[0](new Response(beforeRemoval));
 await new Promise(resolve=>setTimeout(resolve,0));
 assert(send.disabled && input.value===savedModel,'older response unlocked Send or replaced the saved model');
 assert(!picker.parentElement.querySelector('li[data-value="'+savedModel+'"]'),'older response restored the removed menu option');
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 lookups[2](new Response(beforeRemoval));
 await wait(()=>!send.disabled && !picker.disabled);
 const details=document.querySelector('[data-detail-property="agent_id"]');
 const detailsLabel=details.querySelector('[data-property-label]');
 const selectedLabel=picker.querySelector('.chat-custom-select-label').textContent;
 assert(details.dataset.value===savedModel && detailsLabel.textContent===selectedLabel && selectedLabel!=='Default','unexpected initial Details model');
 window._setChatCustomSelectValue(picker,'default');
 picker.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value:'default'}}));
 assert(details.dataset.value==='default','could not prepare a different Details selection');
 sessionStorage.setItem('openvibely.new-task-composer.default',JSON.stringify({message:'Personal draft',model:savedModel}));
 document.body.dispatchEvent(new Event('htmx:historyRestore'));
 assert(picker.dataset.currentValue===savedModel && details.dataset.value===savedModel && detailsLabel.textContent===selectedLabel,'restoring a listed model left Details on the previous choice');
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 assert(details.dataset.value===savedModel && detailsLabel.textContent===selectedLabel,'pending Settings refresh replaced the Details model');
 lookups[3](new Response('unavailable',{status:503}));
 await wait(()=>picker.querySelector('.chat-custom-select-label').textContent==='Models unavailable');
 assert(send.disabled && form.dataset.destinationModelsPending==='true','failed Settings refresh enabled Send using cached models');
 assert(input.value===savedModel && details.dataset.value===savedModel && detailsLabel.textContent===selectedLabel,'failed Settings refresh changed the model shown in Details');
`
	runTaskModelScenario(t, e, "/tasks/new?project_id=default", scenario)
}

func TestTaskDraftRestoredDuringFailedModelRefreshInChrome(t *testing.T) {
	_, e, _, _, _, personal := providerTaskDraftFixture(t)
	scenario := `
 const form=document.getElementById('task-thread-form'), picker=document.getElementById('task-thread-form-agent-select');
 const input=form.querySelector('[name="agent_id"]'), send=form.querySelector('[id$="-primary-action"] button[type="submit"]');
 const details=document.querySelector('[data-detail-property="agent_id"]');
 // Send also waits for the independently loaded destination catalog. Settle
 // startup before isolating failure of the model refresh below.
 await wait(()=>!picker.disabled && form.dataset.destinationModelsPending==='false' && form.dataset.destinationCatalogPending==='false');
 const original=window.fetch;
 for(const [model,available] of [['` + personal + `',true],['missing-model',false]]){
  let finishLookup;
  // Only intercept the lookup started by this dispatch. Startup and history
  // restoration may independently refresh the catalog.
  window.fetch=(url,...args)=>{
   if(!String(url).includes('model_options=1'))return original(url,...args);
   return new Promise(resolve=>finishLookup=resolve);
  };
  try { form.dispatchEvent(new Event('composer-destination-catalog-updated')); }
  finally { window.fetch=original; }
  assert(!!finishLookup,'expected the test refresh to start a model lookup');
  sessionStorage.setItem('openvibely.new-task-composer.default',JSON.stringify({message:'Draft for '+model,model}));
  document.body.dispatchEvent(new Event('htmx:historyRestore'));
  assert(input.value===model && send.disabled,'draft was not restored during the refresh');
  finishLookup(new Response('unavailable',{status:503}));
  await wait(()=>!picker.disabled);
  assert(input.value===model && picker.dataset.currentValue===model && details.dataset.value===model,'failed refresh replaced the restored model');
  const option=Array.from(picker.parentElement.querySelectorAll('li[data-value]')).find(item=>item.dataset.value===model);
  const label=available ? option.dataset.pickerDisplayName : 'Saved model unavailable — choose a model';
  assert(picker.querySelector('.chat-custom-select-label').textContent===label && details.querySelector('[data-property-label]').textContent===label,'incorrect restored model label');
  assert(send.disabled===!available && form.dataset.destinationModelsPending===String(!available),'incorrect Send state after restoring the draft');
 }
`
	runTaskModelScenario(t, e, "/tasks/new?project_id=default", scenario)
}

func TestTaskDetailsPreservesHiddenSelectionWithoutOfferingItInChrome(t *testing.T) {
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
 menu.querySelector('[data-value="default"]').click();
 await wait(()=>picker.dataset.currentValue==='default');
 await picker._ovModelState.ready;
 row().click();
 assert(!menu.querySelector('[data-value="` + hidden + `"]'),'Details offers hidden model after switching to Default');
 assert(menu.querySelector('[data-value=""]') && menu.querySelector('[data-value="default"]'),'Details lost Auto or Default');
 `
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", scenario)
}

func TestTaskDetailsReplacesUnavailableModelInChrome(t *testing.T) {
	h, e, _, _, _, personal := providerTaskDraftFixture(t)
	task := createTask(t, h, "default", "Replace model", func(task *models.Task) { task.AgentID = &personal })
	scenario := `
 await wait(()=>document.getElementById('task-thread-form-agent-select')?._ovModelState);
 const picker=document.getElementById('task-thread-form-agent-select'),form=picker.closest('form');
 await picker._ovModelState.ready;
 const original=window.fetch;
 let rejectSave=true, finishPromptSave;
 window.fetch=async(url,...args)=>{
  if(String(url).includes('/details/property') && args[0]?.body?.get('field')==='prompt'){
   await new Promise(resolve=>finishPromptSave=resolve);
   return original(url,...args);
  }
  if(rejectSave && String(url).includes('/details/property'))return new Response('Save failed',{status:503});
  const response=await original(url,...args);
  if(!String(url).includes('/conversation/model-options?'))return response;
  const catalog=document.createElement('div');
  catalog.innerHTML=await response.text();
  catalog.querySelector('li[data-value="` + personal + `"]').remove();
  const added=document.createElement('li');
  added.dataset.value='new-model';
  added.dataset.pickerName='New model';
  catalog.appendChild(added);
  return new Response(catalog.innerHTML);
 };
 window.taskWorkspace.openPanel('details');
 document.querySelector('[data-detail-editor="prompt"]').click();
 const dialog=document.getElementById('task-detail-text-editor');
 dialog.querySelector('textarea').value='Updated prompt';
 dialog.querySelector('[type="submit"]').click();
 await wait(()=>!!finishPromptSave);
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 await wait(()=>form.dataset.modelCatalogPending==='true' && !!picker._ovModelState.catalogError);
 finishPromptSave();
 await wait(()=>!dialog.open);
 document.querySelector('#tab-details [data-detail-property="agent_id"]').click();
 const menu=document.getElementById('task-property-picker');
 const detailOptions=menu.querySelector('[data-options="agent_id"]');
 assert(!detailOptions.querySelector('[data-value="` + personal + `"]'),'Details still offers the removed model');
 assert(detailOptions.querySelector('[data-value="new-model"]')?.textContent==='New model','Details omitted the new model');
 assert(detailOptions.querySelector('[data-value=""]')?.textContent==='Auto','Details lost Auto');
 const replacement=menu.querySelector('[data-options="agent_id"] button[data-value="default"]');
 assert(!detailOptions.querySelector('button:disabled'),'prompt save left model choices disabled');
 replacement.click();
 await wait(()=>menu.querySelector('[data-property-error]').textContent==='Save failed');
 assert(picker.dataset.currentValue==='` + personal + `' && form.dataset.modelCatalogPending==='true','failed save changed selection or unblocked Send');
 rejectSave=false;
 replacement.click();
 await wait(()=>picker.dataset.currentValue==='default');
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
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--no-first-run", "--user-data-dir="+t.TempDir(), srv.URL+path)
	require.NoError(t, startHandlerBrowserProcess(t, cmd))
	defer stopHandlerBrowserProcess(t, cmd)
	select {
	case outcome := <-result:
		require.Equal(t, "pass", outcome)
	case <-time.After(45 * time.Second):
		t.Fatal("browser timed out")
	}
}
