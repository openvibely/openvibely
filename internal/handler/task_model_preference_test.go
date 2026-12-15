package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

func TestTaskModelPreferenceInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	a := createAgent(t, repo, func(a *models.LLMConfig) {
		a.Provider = models.ProviderOpenAI
		a.Model = "gpt-6.1-sol"
		a.Name = "Picker test"
	})
	task := createTask(t, h, "default", "Existing task")
	effort := "medium"
	require.NoError(t, h.taskRepo.SetModelOverrides(t.Context(), task.ID, *a, &effort, nil))
	const setup = `
 const picker=document.getElementById('task-thread-form-agent-select');
 await wait(()=>picker?._ovModelState && !picker.disabled);
 await picker._ovModelState.ready;
 const writes=[], settings=[], original=window.fetch;
 window.fetch=async(url,opts)=>{
  const response=await original(url,opts);
  if(String(url).includes('/ui/preferences') && opts?.body && JSON.parse(opts.body).task_model)writes.push(response.status);
  if(String(url).includes('/conversation/model-settings') && opts?.method==='POST')settings.push(response.status);
  return response;
 };
 const select=async value=>{
  window._setChatCustomSelectValue(picker,value);
  picker.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}));
  await picker._ovModelState.ready;
  await wait(()=>writes.length || settings.length);
  assert(writes.every(status=>status<300),'preference failed '+writes);
 };
 `
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", setup+`
 await select('`+a.ID+`');
 assert(settings.length===1 && settings[0]===204 && !writes.length,'expected one task POST '+settings+' prefs '+writes);
 picker.click();
 const slider=document.querySelector('#conversation-model-picker input[type=range]');
 slider.value=2;
 slider.dispatchEvent(new Event('input'));
 slider.dispatchEvent(new Event('change'));
 await picker._ovModelState.pending;
 document.querySelector('.ov-mp-fast-toggle').click();
 await picker._ovModelState.pending;
 assert(settings.length===3 && !writes.length,'extra preference request');
 assert(picker.form.elements.reasoning_effort.value==='high','effort not updated locally');
 `)
	stored, err := h.taskRepo.TaskModelSettings(t.Context(), task.ID, a.ID)
	require.NoError(t, err)
	require.Equal(t, "high", stored.Effort)
	path := "/tasks/new?project_id=default"
	require.Contains(t, htmxGet(e, path).Body.String(), `data-task-model="`+a.ID+`" data-task-effort="medium" data-task-tier="priority"`)
	runTaskModelScenario(t, e, path, setup+`
 assert(picker.dataset.currentValue==='`+a.ID+`','new task did not inherit selection');
 assert(picker.form.elements.reasoning_effort.value==='medium' && picker.form.elements.service_tier.value==='priority','missing effort or fast mode');
 const draftKey='openvibely.new-task-composer.default';
 const message=document.getElementById('task-message-input');
 message.value='Draft';
 message.dispatchEvent(new Event('input',{bubbles:true}));
 const inherited=JSON.parse(sessionStorage.getItem(draftKey));
 assert(inherited.inheritModel && !('tier' in inherited),'inherited settings pinned');
 // Explicitly choose the current model, then reset Fast mode to the provider default.
 picker.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value:picker.dataset.currentValue}}));
 picker.click();
 document.querySelector('.ov-mp-speed-row .ov-mp-reset').click();
 const saved=sessionStorage.getItem(draftKey);
 assert(JSON.parse(saved).tier==='' && !JSON.parse(saved).inheritModel,'explicit reset lost');
 window.ovModelPicker.close();
 await select('default');
 picker._ovModelState.draftTier='priority';
 sessionStorage.setItem(draftKey,saved);
 document.body.dispatchEvent(new Event('htmx:historyRestore'));
 assert(picker.dataset.currentValue==='`+a.ID+`','draft lost model');
 assert(picker.form.elements.reasoning_effort.value==='medium' && picker.form.elements.service_tier.value==='','draft lost settings');
 assert(writes.length===1,'restoring a draft changed the preference');
 `)
	require.Contains(t, htmxGet(e, path).Body.String(), `data-task-model="default"`)
}

func TestTaskModelPreferenceScopeAndFallback(t *testing.T) {
	_, e, _, hidden, _, visible := providerTaskDraftFixture(t)
	save := func(server, id, user string) int {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/ui/preferences", strings.NewReader(`{"task_model":{"server":"`+server+`","agent_id":"`+id+`"}}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Preference-User-ID", user)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, signedIn(req))
		return rec.Code
	}
	check := func(id string) {
		t.Helper()
		rec := htmxGet(e, "/tasks/new?project_id=default&model_options=1&current_id="+hidden)
		require.Equal(t, http.StatusOK, rec.Code)
		require.Contains(t, rec.Body.String(), `data-task-model="`+id+`"`)
	}
	check("default")
	require.Equal(t, http.StatusConflict, save("local", visible, "changed-account"))
	require.Equal(t, http.StatusNoContent, save("local", visible, ""))
	const remote = "0123456789abcdef"
	require.Equal(t, http.StatusBadRequest, save(remote, visible, ""))
	require.Equal(t, http.StatusNoContent, save(remote, "r-"+remote+"-"+visible, ""))
	check(visible)
	for _, id := range []string{hidden, "removed"} {
		require.Equal(t, http.StatusNoContent, save("local", id, ""))
		check("default")
	}
}

type brokenTaskModelRead struct{ persistence.SettingsStore }

func (s brokenTaskModelRead) GetMany(ctx context.Context, keys []string) (map[string]string, error) {
	for _, key := range keys {
		if key == taskModelKey("local") {
			return nil, errors.New("preference read failure")
		}
	}
	return s.SettingsStore.GetMany(ctx, keys)
}
func TestTaskModelPreferenceReadFailure(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	h.settingsRepo = brokenTaskModelRead{h.settingsRepo}
	for _, path := range []string{"/tasks/new?project_id=default", "/tasks/new?project_id=default&model_options=1", "/conversation/model-options?server_id=local&task_draft=1"} {
		rec := htmxGet(e, path)
		require.Equal(t, http.StatusOK, rec.Code, path)
		require.Contains(t, rec.Body.String(), `data-task-model="default"`, path)
	}
}

func TestTaskModelPreferenceOrderInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	a := createAgent(t, repo, func(a *models.LLMConfig) { a.Provider = models.ProviderOpenAI; a.Model = "gpt-6.1-sol"; a.Name = "A" })
	b := createAgent(t, repo, func(a *models.LLMConfig) { a.Provider = models.ProviderOpenAI; a.Model = "gpt-5.5"; a.Name = "B" })
	task := createTask(t, h, "default", "Old")
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const picker=document.getElementById('task-thread-form-agent-select');
 await wait(()=>picker?._ovModelState && !picker.disabled);
 await picker._ovModelState.ready;
 let release; const saved=[], original=window.fetch;
 window.fetch=async(url,opts)=>{
   if(String(url).includes('/conversation/model-settings')&&opts?.method==='POST')await new Promise(done=>release=done);
   const r=await original(url,opts);
   if(String(url).includes('/ui/preferences')&&opts?.body&&JSON.parse(opts.body).task_model)saved.push(JSON.parse(opts.body).task_model.agent_id);
   return r;
 };
 const select=(p,value)=>{window._setChatCustomSelectValue(p,value);p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}))};
 select(picker,'`+a.ID+`');await wait(()=>!!release);
 await htmx.ajax('GET','/tasks/new?project_id=default',{target:'#main-content',swap:'innerHTML'});
 const next=document.getElementById('task-thread-form-agent-select');await wait(()=>next!==picker&&next?._ovModelState&&!next.disabled);
 assert(next.dataset.currentValue==='`+a.ID+`','pending choice missing');
 select(next,'default');select(next,'`+b.ID+`');
 await new Promise(done=>setTimeout(done,400));
 assert(!saved.length,'second POST overtook first');
 release();await picker._ovModelState.ready;await wait(()=>saved.length);
 assert(saved.length===1 && saved[0]==='`+b.ID+`','incorrect final choice '+saved);
 `)
	stored, err := h.taskRepo.GetByID(t.Context(), task.ID)
	require.NoError(t, err)
	require.Equal(t, &a.ID, stored.AgentID)
	require.Contains(t, htmxGet(e, "/tasks/new?project_id=default").Body.String(), `data-task-model="`+b.ID+`"`)
}

func TestTaskModelPreferenceCoalescedControlsInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	a := createAgent(t, repo, func(a *models.LLMConfig) { a.Provider = models.ProviderOpenAI; a.Model = "gpt-6.1-sol" })
	b := createAgent(t, repo, func(a *models.LLMConfig) {
		a.Provider = models.ProviderOpenAI
		a.Model = "gpt-6.3-astra"
		a.Name = "Other"
	})
	task := createTask(t, h, "default", "Task", func(tk *models.Task) { tk.AgentID = &b.ID })
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const p=document.getElementById('task-thread-form-agent-select');
 await wait(()=>p?._ovModelState && !p.disabled);
 await p._ovModelState.ready;
 const original=window.fetch, writes=[];
 window.fetch=(url,opts)=>{
   if(String(url).includes('/conversation/model-settings')&&opts?.method==='POST')writes.push(opts.body);
   return original(url,opts);
 };
 const value='`+a.ID+`';
 window._setChatCustomSelectValue(p,value);
 p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}));
 await wait(()=>!p._ovModelState.loading);
 p.click();
 const slider=document.querySelector('#conversation-model-picker input[type=range]');
 slider.value=2;
 slider.dispatchEvent(new Event('input'));
 slider.dispatchEvent(new Event('change'));
 await p._ovModelState.pending;
 assert(writes.length===1,'slider edit should share pending model save');
 `)
	stored, err := h.taskRepo.TaskModelSettings(t.Context(), task.ID, a.ID)
	require.NoError(t, err)
	require.Equal(t, "high", stored.Effort)
	path := "/tasks/new?project_id=default"
	require.Contains(t, htmxGet(e, path).Body.String(), `data-task-model="`+a.ID+`" data-task-effort=""`)
	other := createTask(t, h, "default", "Other", func(tk *models.Task) { tk.AgentID = &b.ID })
	endpoint := "/conversation/model-settings?project_id=default&task_id=" + other.ID
	for _, user := range []string{"stale-account", ""} {
		req := httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(`{"remember_tier":true,"agent_id":"`+b.ID+`","service_tier":"priority","reasoning_effort":"medium"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Preference-User-ID", user)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, signedIn(req))
		if user != "" {
			require.Equal(t, http.StatusConflict, rec.Code)
		} else {
			require.Equal(t, http.StatusNoContent, rec.Code)
		}
	}
	require.Contains(t, htmxGet(e, path).Body.String(), `data-task-model="`+a.ID+`" data-task-effort="" data-task-tier="priority"`)
}
