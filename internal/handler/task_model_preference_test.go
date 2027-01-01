package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/stretchr/testify/require"
)

func checkTaskCatalogPreference(t *testing.T, e *echo.Echo, a *models.LLMConfig, effort, tier string) {
	t.Helper()
	snapshot := taskCatalogSnapshot(t, e, "default", "")
	require.Equal(t, a.ID, snapshot["selected"])
	var options map[string]components.TaskModelPreference
	require.NoError(t, json.Unmarshal([]byte(snapshot["options"].(string)), &options))
	setting := options[a.ID+":"+a.Model]
	require.Equal(t, effort, setting.Effort)
	require.Equal(t, tier, setting.Tier)
}

func TestBrowserFunctional_TaskModelPreferenceInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, repo, func(a *models.LLMConfig) {
		a.Provider = models.ProviderOpenAI
		a.Model = "gpt-6.1-sol"
		a.Name = "Picker test"
	})
	task := createTask(t, h, "default", "Existing task")
	effort := "medium"
	require.NoError(t, h.taskRepo.SetModelOverrides(targetOwnerContext(t), task.ID, *a, &effort, nil))
	const setup = `
 const picker=document.getElementById('task-thread-form-agent-select');
 await wait(()=>picker?._ovModelState && !picker.disabled);
 await picker._ovModelState.ready;
 const writes=[], settings=[], reads=[], original=window.fetch;
 const save=window.saveTaskModel;
 window.saveTaskModel=async(cmd,...args)=>{
  await save(cmd,...args);
  (cmd.task_id?settings:writes).push(cmd);
 };
 window.fetch=(url,opts)=>{
  if(String(url).includes('/conversation/model-settings') || (String(url).includes('/ui/preferences') && opts?.body && JSON.parse(opts.body).task_model))reads.push(url);
  return original(url,opts);
 };
 const select=async value=>{
  window._setChatCustomSelectValue(picker,value);
  picker.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}));
  await picker._ovModelState.ready;
  await wait(()=>writes.length || settings.length);
  assert(!reads.length,'unexpected model HTTP request '+reads);
 };
 `
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", setup+`
 await select('`+a.ID+`');
 assert(settings.length===1 && settings[0].model_save.remember_model && !writes.length,'expected one task command '+settings+' prefs '+writes);
 picker.click();
 const slider=document.querySelector('#conversation-model-picker input[type=range]');
 slider.value=2;
 slider.dispatchEvent(new Event('input'));
 slider.dispatchEvent(new Event('change'));
 await picker._ovModelState.pending;
 document.querySelector('.ov-mp-fast-toggle').click();
 await picker._ovModelState.pending;
 assert(!reads.length,'unexpected model lookup '+reads);
 assert(settings.length===3 && !writes.length,'extra preference request');
 assert(picker.form.elements.reasoning_effort.value==='high','effort not updated locally');
 `)
	stored, err := h.taskRepo.TaskModelSettings(testOrgContext(t), task.ID, a.ID)
	require.NoError(t, err)
	require.Equal(t, "high", stored.Effort)
	path := "/tasks/new?project_id=default"
	checkTaskCatalogPreference(t, e, a, "high", "priority")
	runTaskModelScenario(t, e, path, setup+`
 assert(picker.dataset.currentValue==='`+a.ID+`','new task did not inherit selection');
 assert(picker.form.elements.reasoning_effort.value==='high' && picker.form.elements.service_tier.value==='priority','missing effort or fast mode');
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
 assert(JSON.parse(saved).modelOverrides[window.ovModelPicker.modelKey(picker,picker.dataset.currentValue)].tier==='' && !JSON.parse(saved).inheritModel,'explicit reset lost');
 window.ovModelPicker.close();
 await select('auto');
 await wait(()=>writes.some(cmd=>cmd.model_save.agent_id==='auto'));
 const beforeRestore=writes.length;
 sessionStorage.setItem(draftKey,saved);
 document.body.dispatchEvent(new Event('htmx:historyRestore'));
 assert(picker.dataset.currentValue==='`+a.ID+`','draft lost model');
 assert(picker.form.elements.reasoning_effort.value==='high' && picker.form.elements.service_tier.value==='','draft lost settings');
 assert(writes.length===beforeRestore,'restoring a draft changed the preference');
 `)
	require.Equal(t, "auto", taskCatalogSnapshot(t, e, "default", "")["selected"])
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
		require.Equal(t, id, taskCatalogSnapshot(t, e, "default", hidden)["selected"])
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
	e.GET("/events/ws", h.LiveWebSocket)
	h.settingsRepo = brokenTaskModelRead{h.settingsRepo}
	for _, path := range []string{"/tasks/new?project_id=default", "/tasks/new?project_id=default&model_options=1", "/conversation/model-options?server_id=local&task_draft=1"} {
		rec := htmxGet(e, path)
		require.Equal(t, http.StatusOK, rec.Code, path)
		require.NotContains(t, rec.Body.String(), `data-task-model=`)
	}
	require.Equal(t, "default", taskCatalogSnapshot(t, e, "default", "")["selected"])
}

func TestBrowserFunctional_TaskModelPreferenceOrderInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, repo, func(a *models.LLMConfig) { a.Provider = models.ProviderOpenAI; a.Model = "gpt-6.1-sol"; a.Name = "A" })
	b := createAgent(t, repo, func(a *models.LLMConfig) { a.Provider = models.ProviderOpenAI; a.Model = "gpt-5.5"; a.Name = "B" })
	task := createTask(t, h, "default", "Old")
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const picker=document.getElementById('task-thread-form-agent-select');
 await wait(()=>picker?._ovModelState && !picker.disabled);
 await picker._ovModelState.ready;
 let release; const saved=[], original=window.fetch;
 const save=window.saveTaskModel;
 window.saveTaskModel=async(cmd,...args)=>{
   if(cmd.task_id) await new Promise(done=>release=done);
   await save(cmd,...args);
   if(!cmd.task_id)saved.push(cmd.model_save.agent_id);
 };
 const select=(p,value)=>{window._setChatCustomSelectValue(p,value);p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}))};
 select(picker,'`+a.ID+`');await wait(()=>!!release);
 // A second client edits only B's reasoning while the first command is still in transit.
 const pushed=new Promise(done=>document.addEventListener('openvibely:task-catalog',function watch({detail}){
   if (!detail.models) {document.removeEventListener('openvibely:task-catalog',watch);done(detail);}
 }));
 const task_model={server:'local',agent_id:'`+b.ID+`',model_key:'`+b.ID+`:`+b.Model+`',update:'effort',reasoning_effort:'high'};
 const response=await original('/ui/preferences',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({task_model})});
 assert(response.ok,'second client save failed');
 assert((await pushed).selected==='default','reasoning changed the saved model');
 await htmx.ajax('GET','/tasks/new?project_id=default',{target:'#main-content',swap:'innerHTML'});
 const next=document.getElementById('task-thread-form-agent-select');await wait(()=>next!==picker&&next?._ovModelState&&!next.disabled);
 assert(next.dataset.currentValue==='`+a.ID+`','pending choice missing');
 select(next,'auto');select(next,'`+b.ID+`');
 await new Promise(done=>setTimeout(done,400));
 assert(!saved.length,'second command overtook first');
 release();await picker._ovModelState.ready;await wait(()=>saved.length);
 assert(saved.length===1 && saved[0]==='`+b.ID+`','incorrect final choice '+saved);
 `)
	stored, err := h.taskRepo.GetByID(testOrgContext(t), task.ID)
	require.NoError(t, err)
	require.Equal(t, &a.ID, stored.AgentID)
	require.Equal(t, b.ID, taskCatalogSnapshot(t, e, "default", "")["selected"])
}

func TestBrowserFunctional_TaskModelPreferenceCoalescedControlsInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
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
 const save=window.saveTaskModel, writes=[];
 window.saveTaskModel=(cmd,...args)=>{
   writes.push(cmd);
   return save(cmd,...args);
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
	stored, err := h.taskRepo.TaskModelSettings(testOrgContext(t), task.ID, a.ID)
	require.NoError(t, err)
	require.Equal(t, "high", stored.Effort)
	checkTaskCatalogPreference(t, e, a, "high", "")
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
	checkTaskCatalogPreference(t, e, a, "high", "")
}

func TestBrowserFunctional_TaskModelPreferenceReopenDoesNotRetryInChrome(t *testing.T) {
	for _, newer := range []bool{false, true} {
		name := "first selection"
		if newer {
			name = "newer preference in another window"
		}
		t.Run(name, func(t *testing.T) {
			h, e, r := setupTestHandler(t)
			e.GET("/events/ws", h.LiveWebSocket)
			a := createAgent(t, r, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
			task := createTask(t, h, "default", "Test", backlog)
			expected := ""
			beforeReopen := ""
			if newer {
				other := createAgent(t, r, func(m *models.LLMConfig) {
					m.Provider = models.ProviderOpenAI
					m.Model = "gpt-6.2-sol"
					m.Name = "Second"
				})
				expected = other.ID
				beforeReopen = `const res=await fetch('/ui/preferences',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({task_model:{server:'local',agent_id:'` + other.ID + `',model_key:'` + other.ID + `:` + other.Model + `',update:'model'}})});assert(res.ok,'newer choice failed');`
			}
			runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const p=document.getElementById('task-thread-form-agent-select');
 await wait(()=>p?._ovModelState);
 await p._ovModelState.ready;
 let n=0;
 const save=window.saveTaskModel;
 window.saveTaskModel=async(...args)=>{
   if(++n===1)throw Error('failed');
   return save(...args);
 };
 const value='`+a.ID+`';
 window._setChatCustomSelectValue(p,value);
 p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}));
 await p._ovModelState.ready;
 assert(p._ovModelState.failedSave,'no failure');
 `+beforeReopen+`
 p.click();
 assert(p.getAttribute('aria-expanded')==='true','menu did not open');
 await p._ovModelState.ready;
 await new Promise(resolve=>setTimeout(resolve,400));
 assert(n===1,'menu retried the failed save');
 assert(p._ovModelState.failedSave && p._ovModelState.failedJob,'lost failed save before Send');
 await htmx.ajax('GET','/tasks/new?project_id=default',{target:'#main-content',swap:'innerHTML'});
 const next=document.getElementById('task-thread-form-agent-select');
 await wait(()=>next!==p && next?._ovModelState && !next.disabled);
 assert(next.dataset.currentValue===('`+expected+`'||'`+a.ID+`'),'new task inherited failed save');`)

			stored, err := h.taskRepo.GetByID(testOrgContext(t), task.ID)
			require.NoError(t, err)
			require.Equal(t, task.AgentID, stored.AgentID)
			pref, err := h.settingsRepo.Get(preferenceOwnerContext(t), taskModelKey(""))
			require.NoError(t, err)
			if newer {
				require.Contains(t, pref, expected)
			} else {
				require.Empty(t, pref)
			}
		})
	}
}

func TestTaskModelPreferenceNotificationsCoalesce(t *testing.T) {
	var hub taskPreferenceHub
	ctx := targetOwnerContext(t)
	user := persistence.PreferenceUser(ctx)
	updates, stop := hub.watch(ctx, "")
	defer stop()
	hub.notify(user, "other")
	hub.notify(user+"-other", "")
	require.Empty(t, updates)
	hub.notify(user, "")
	hub.notify(user, "")
	require.Len(t, updates, 1)
	<-updates
	hub.notify(user, "")
	require.Len(t, updates, 1)
}

func TestTaskModelPreferenceLiveCatalog(t *testing.T) {
	tc, srv := liveTestServer(t)
	h := tc.handler
	a := createAgent(t, h.llmConfigRepo, func(m *models.LLMConfig) {
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.1-sol"
		m.APIKey = "secret-picker-credential"
	})
	subscribe := func() *liveTestClient {
		client := dialLive(t, srv.URL)
		client.send(t, liveCommand{Op: "task_catalog", ID: "task_catalog"})
		return client
	}
	snapshot := func(c *liveTestClient) map[string]any {
		return c.next(t, "task_catalog", "task_catalog").Data.(map[string]any)
	}
	one, two := subscribe(), subscribe()
	for _, c := range []*liveTestClient{one, two} {
		data := snapshot(c)
		require.Contains(t, catalogJSON(t, data), a.ID)
		require.NotContains(t, catalogJSON(t, data), a.APIKey)
		require.Equal(t, "default", data["selected"])
	}
	ctx := targetOwnerContext(t)
	values := conversationModelRequest{AgentID: a.ID, Effort: "high", Tier: "priority", RememberModel: true, RememberEffort: true, RememberTier: true}.taskPreferences("", a.ID, a.Model)
	require.NoError(t, h.settingsRepo.SetMany(ctx, values))
	h.taskPreferences.notify(persistence.PreferenceUser(ctx), "")
	for _, c := range []*liveTestClient{one, two} {
		data := snapshot(c)
		require.NotContains(t, data, "html")
		require.Equal(t, a.ID, data["selected"])
		require.Contains(t, data["options"], "high")
		require.Contains(t, data["options"], "priority")
	}
	b := createAgent(t, h.llmConfigRepo, func(m *models.LLMConfig) { m.Name = "Added provider"; m.IsDefault = false })
	h.broadcastProviderCatalog()
	for _, c := range []*liveTestClient{one, two, subscribe()} {
		data := snapshot(c)
		require.Contains(t, catalogJSON(t, data), b.ID)
		require.Equal(t, a.ID, data["selected"])
		require.Contains(t, data["options"], "high")
	}
}

func TestBrowserFunctional_TaskModelPreferenceAcrossTasksInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, repo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
	b := createAgent(t, repo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-5.5"; m.Name = "Other" })
	task := createTask(t, h, "default", "Original", func(tk *models.Task) { tk.AgentID = &a.ID })
	effort, tier := "low", "default"
	require.NoError(t, h.taskRepo.SetModelOverrides(targetOwnerContext(t), task.ID, *a, &effort, &tier))
	runTaskModelScenario(t, e, "/tasks/new?project_id=default", `
 const picker=()=>document.getElementById('task-thread-form-agent-select');
 const first=picker();await wait(()=>first?._ovModelState && !first.disabled);
 const choose=(p,value)=>{window._setChatCustomSelectValue(p,value);p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}))};
 const a='`+a.ID+`',b='`+b.ID+`';
 const original=window.fetch,reads=[];
 window.fetch=(url,o)=>{if(String(url).includes('/conversation/model-settings') && o?.method!=='POST')reads.push(url);return original(url,o)};
 choose(first,a);first.click();
 const slider=document.querySelector('#conversation-model-picker input[type=range]');
 slider.value=2;slider.dispatchEvent(new Event('input'));slider.dispatchEvent(new Event('change'));
 document.querySelector('.ov-mp-fast-toggle').click();window.ovModelPicker.close();
 choose(first,b);assert(!first.form.elements.service_tier.value,'leaked Fast mode');
 choose(first,a);assert(first.form.elements.service_tier.value==='priority' && first.form.elements.reasoning_effort.value==='high','lost pending settings');
 await new Promise(done=>setTimeout(done,500));
 await htmx.ajax('GET','/tasks/`+task.ID+`?project_id=default',{target:'#main-content',swap:'innerHTML'});
 await wait(()=>picker()!==first && picker()?._ovModelState && !picker().disabled);
 const next=picker();await next._ovModelState.ready;
 assert(next.form.elements.reasoning_effort.value==='low' && next.form.elements.service_tier.value==='default','task lost saved controls');
 choose(next,b);choose(next,a);await next._ovModelState.ready;
 assert(!reads.length,'unexpected settings lookup '+reads);
 assert(next.form.elements.reasoning_effort.value==='high' && next.form.elements.service_tier.value==='priority','missing remembered controls');`)
	stored, err := h.taskRepo.TaskModelSettings(testOrgContext(t), task.ID, a.ID)
	require.NoError(t, err)
	require.Equal(t, "high", stored.Effort)
	require.Equal(t, "priority", stored.ServiceTier)
}

func TestBrowserFunctional_TaskModelPreferenceLiveDraftInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, repo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
	b := createAgent(t, repo, func(m *models.LLMConfig) {
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.2-sol"
		m.Name = "Second"
	})
	require.NoError(t, h.settingsRepo.SetMany(targetOwnerContext(t), conversationModelRequest{AgentID: a.ID, Effort: "high", Tier: "priority", RememberModel: true, RememberEffort: true, RememberTier: true}.taskPreferences("", a.ID, a.Model)))
	runTaskModelScenario(t, e, "/tasks/new?project_id=default", `
 const picker=()=>document.getElementById('task-thread-form-agent-select');
 const p=picker();
 await wait(()=>p?._ovModelState && !p.disabled && window.taskCatalogEnabled);
 const a='`+a.ID+`',b='`+b.ID+`';
 const check=(btn,id,effort,tier)=>{
   assert(btn.dataset.currentValue===id && btn.form.elements.agent_id.value===id,'wrong draft model '+btn.dataset.currentValue);
   assert(btn.form.elements.reasoning_effort.value===effort,'wrong draft reasoning');
   assert(btn.form.elements.service_tier.value===tier,'wrong draft tier');
 };
 const otherWindow=async (agent_id,model)=>{
   const updated=new Promise(done=>document.addEventListener('openvibely:task-catalog',done,{once:true}));
   const task_model={server:'local',agent_id,model_key:agent_id+':'+model,reasoning_effort:'low',service_tier:'default'};
   const r=await fetch('/ui/preferences',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({task_model})});assert(r.ok,'save '+r.status);
   await updated;
 };
 check(p,a,'high','priority');
 const message=document.getElementById('task-message-input');message.value='unfinished';message.dispatchEvent(new Event('input',{bubbles:true}));
 await otherWindow(a,'`+a.Model+`');
 check(p,a,'high','priority');
 const read=window.ovModelPicker.taskCatalogOptions;
 let release;
 window.ovModelPicker.taskCatalogOptions=async (...args)=>{
   const html=await read(...args);await new Promise(done=>release=done);return html;
 };
 p.form.dispatchEvent(new Event('composer-destination-catalog-updated'));
 await wait(()=>release && p.disabled);
 await otherWindow(b,'`+b.Model+`');
 window.ovModelPicker.taskCatalogOptions=read;
 release();await wait(()=>!p.disabled);
 check(p,a,'high','priority');
 await htmx.ajax('GET','/tasks/new?project_id=default',{target:'#main-content',swap:'innerHTML'});
 await wait(()=>picker()!==p && picker()?._ovModelState && !picker().disabled);
 check(picker(),a,'high','priority');
 assert(document.getElementById('task-message-input').value==='unfinished','draft text changed');
 // Switching models manually still loads the latest remembered settings for each.
 const choose=id=>{window._setChatCustomSelectValue(picker(),id);picker().dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value:id}}))};
 choose(b);check(picker(),b,'low','default');
 choose(a);check(picker(),a,'low','default');
 assert(!performance.getEntriesByType('resource').some(e=>/model_options=1|conversation\/model-options/.test(e.name)),'unexpected model GET');`)
}

func TestBrowserFunctional_TaskModelPreferenceFailedSaveSendInChrome(t *testing.T) {
	h, e, r := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, r, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
	b := createAgent(t, r, func(m *models.LLMConfig) {
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.2-sol"
		m.Name = "Second"
	})
	task := createTask(t, h, "default", "Existing", func(tk *models.Task) { tk.AgentID = &b.ID; tk.Status = models.StatusCompleted })
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const picker=()=>document.getElementById('task-thread-form-agent-select');
 const p=picker();await wait(()=>p?._ovModelState && !p.disabled);await p._ovModelState.ready;
 let release, writes=0;
 window.saveTaskModel=async()=>{writes++;await new Promise(r=>release=r);throw Error('failed')};
 const value='`+a.ID+`';window._setChatCustomSelectValue(p,value);
 p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}));
 p.click();document.querySelector('.ov-mp-fast-toggle').click();window.ovModelPicker.close();
 await wait(()=>!!release);
 await htmx.ajax('GET','/tasks/`+task.ID+`?project_id=default',{target:'#main-content',swap:'innerHTML'});
 // The picker initializes before HTMX binds submit on the swapped form.
 await wait(()=>picker()!==p && picker()?._ovModelState && !picker().closest('.htmx-settling'));
 const q=picker();await q._ovModelState.ready;
 assert(q.dataset.currentValue===value,'pending lost');
 release();await wait(()=>q._ovModelState.failedSave);
 const input=document.getElementById('task-message-input');input.value='Send after failure';input.dispatchEvent(new Event('input',{bubbles:true}));
 let result;
 q.form.addEventListener('htmx:afterRequest',ev=>{if(ev.detail.elt===q.form) result=ev.detail.xhr.status});
 q.form.requestSubmit();await wait(()=>result!==undefined);
 assert(result===200 && writes===1,'send status '+result+' saves '+writes);
 assert(!q._ovModelState.failedSave && !q._ovModelState.error,'failed save still active');`)
	saved, err := h.taskRepo.TaskModelSettings(testOrgContext(t), task.ID, "")
	require.NoError(t, err)
	require.Equal(t, a.ID, saved.Config.ID)
	require.Equal(t, "priority", saved.ServiceTier)
	executions, err := h.execRepo.ListByTaskChronological(testOrgContext(t), task.ID)
	require.NoError(t, err)
	require.NotEmpty(t, executions)
	require.Equal(t, a.ID, executions[len(executions)-1].AgentConfigID)
}

func TestTaskModelPreferenceQueuedRecoveryKeepsLaterEdits(t *testing.T) {
	h, e, r := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	ctx := targetOwnerContext(t)
	first := createAgent(t, r, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
	other := createAgent(t, r, func(m *models.LLMConfig) {
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.2-sol"
		m.Name = "Other"
	})
	for _, edit := range []string{"model", "effort", "tier"} {
		t.Run(edit, func(t *testing.T) {
			current := first
			effort, tier := "low", "default"
			switch edit {
			case "model":
				current = other
			case "effort":
				effort = "high"
			case "tier":
				tier = "priority"
			}
			task := createTask(t, h, "default", "Queued recovery "+edit, func(task *models.Task) { task.Status = models.StatusRunning; task.AgentID = &current.ID })
			createExec(t, h, task.ID, current.ID, func(ex *models.Execution) { ex.Status = models.ExecRunning; ex.PromptSent = "active turn" })
			require.NoError(t, h.taskRepo.SetModelOverrides(ctx, task.ID, *current, &effort, &tier))
			assertCode(t, postForm(e, "/tasks/"+task.ID+"/thread", url.Values{
				"message": {"Older queued message"}, "model_selection_managed": {"1"},
				"agent_id": {first.ID}, "reasoning_effort": {"medium"}, "service_tier": {""},
				"previous_agent_id": {first.ID}, "previous_effort": {"low"}, "previous_tier": {"default"},
			}), http.StatusOK)
			saved, err := h.taskRepo.TaskModelSettings(ctx, task.ID, "")
			require.NoError(t, err)
			require.Equal(t, current.ID, saved.Config.ID)
			require.Equal(t, effort, saved.Effort)
			require.Equal(t, tier, saved.ServiceTier)
			inputs, err := h.threadInputRepo.ListPendingForTask(ctx, task.ID)
			require.NoError(t, err)
			require.Len(t, inputs, 1)
			require.Equal(t, first.ID, inputs[0].AgentConfigID)
		})
	}
}

type failingTaskModelRecovery struct{ persistence.TaskStore }

func (failingTaskModelRecovery) SaveTaskModel(context.Context, string, *models.LLMConfig, string, string, string, map[string]string, *models.TaskModelSnapshot) error {
	return errors.New("model settings unavailable")
}

func TestTaskModelPreferenceSendWhenRecoveryFails(t *testing.T) {
	h, e, r := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	agent := createAgent(t, r)
	task := createTask(t, h, "default", "Recovery failure", func(task *models.Task) { task.Status = models.StatusRunning; task.AgentID = &agent.ID })
	createExec(t, h, task.ID, agent.ID, func(ex *models.Execution) { ex.Status = models.ExecRunning; ex.PromptSent = "active turn" })
	h.taskRepo = failingTaskModelRecovery{h.taskRepo}
	res := postForm(e, "/tasks/"+task.ID+"/thread", url.Values{
		"message": {"Queue despite failure"}, "agent_id": {agent.ID}, "model_selection_managed": {"1"},
		"previous_agent_id": {agent.ID}, "reasoning_effort": {""}, "service_tier": {""},
	})
	assertCode(t, res, http.StatusOK)
	require.Equal(t, "1", res.Header().Get("X-Task-Model-Save-Failed"))
	inputs, err := h.threadInputRepo.ListPendingForTask(targetOwnerContext(t), task.ID)
	require.NoError(t, err)
	require.Len(t, inputs, 1)
}

func TestBrowserFunctional_TaskModelPreferenceOverlappingSavesInChrome(t *testing.T) {
	for _, edit := range []string{"model", "fast", "another window", "lost response"} {
		t.Run(edit, func(t *testing.T) {
			h, e, r := setupTestHandler(t)
			e.GET("/events/ws", h.LiveWebSocket)
			first := createAgent(t, r, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
			second := createAgent(t, r, func(m *models.LLMConfig) {
				m.Provider = models.ProviderOpenAI
				m.Model = "gpt-6.2-sol"
				m.Name = "Second"
			})
			task := createTask(t, h, "default", "Overlap", func(tk *models.Task) { tk.AgentID = &second.ID; tk.Status = models.StatusCompleted })
			runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const p=document.getElementById('task-thread-form-agent-select');
 await wait(()=>p?._ovModelState && !p.disabled);await p._ovModelState.ready;
 const orig=window.fetch, edit='`+edit+`';
 let release, writes=0;
 const endpoint='/conversation/model-settings?project_id=default&task_id=`+task.ID+`',save=window.saveTaskModel;
 window.saveTaskModel=async(...args)=>{
   if(++writes===1) {await new Promise(r=>release=r);return save(...args)}
   if(edit==='lost response') await save(args[0]);
   throw Error('failed');
 };
 const choose=value=>{window._setChatCustomSelectValue(p,value);p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}))};
 choose('`+first.ID+`'); await wait(()=>!!release);
 if(edit==='fast'){
  p.click();document.querySelector('.ov-mp-fast-toggle').click();window.ovModelPicker.close();
 }else choose('`+second.ID+`');
 release();await wait(()=>p._ovModelState.failedSave);
 if(edit==='another window'){
  const r=await orig(endpoint,{method:'POST',body:new URLSearchParams({agent_id:'`+first.ID+`',reasoning_effort:'high'})});
  assert(r.ok,'other window save failed');
 }
 const input=document.getElementById('task-message-input');input.value='Recover after overlap';input.dispatchEvent(new Event('input',{bubbles:true}));
 let result;
 p.form.addEventListener('htmx:afterRequest',ev=>{if(ev.detail.elt===p.form) result=ev.detail.xhr.status});
 p.form.requestSubmit();await wait(()=>result!==undefined);
 assert(result===200 && writes===2,'send status '+result+' saves '+writes);
 assert(!!p._ovModelState.failedSave===(edit==='another window'),'incorrect save confirmation');`)
			saved, err := h.taskRepo.TaskModelSettings(testOrgContext(t), task.ID, "")
			require.NoError(t, err)
			executions, err := h.execRepo.ListByTaskChronological(testOrgContext(t), task.ID)
			require.NoError(t, err)
			require.NotEmpty(t, executions)
			sent := executions[len(executions)-1].AgentConfigID
			switch edit {
			case "fast":
				require.Equal(t, first.ID, sent)
				require.Equal(t, first.ID, saved.Config.ID)
				require.Equal(t, "priority", saved.ServiceTier)
			case "model", "lost response":
				require.Equal(t, second.ID, sent)
				require.Equal(t, second.ID, saved.Config.ID)
			case "another window":
				require.Equal(t, second.ID, sent)
				require.Equal(t, first.ID, saved.Config.ID)
				require.Equal(t, "high", saved.Effort)
			}
		})
	}
}

func TestBrowserFunctional_TaskModelPreferenceLateSaveResponseInChrome(t *testing.T) {
	for _, edit := range []string{"model", "tier", "effort"} {
		t.Run(edit, func(t *testing.T) {
			h, e, r := setupTestHandler(t)
			e.GET("/events/ws", h.LiveWebSocket)
			a := createAgent(t, r, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
			b := createAgent(t, r, func(m *models.LLMConfig) {
				m.Name = "Second"
				m.Provider = models.ProviderOpenAI
				m.Model = "gpt-6.2-sol"
			})
			task := createTask(t, h, "default", "Delayed save", backlog)
			// Keep the same catalog subscription across navigation. A new snapshot
			// would mask an delayed completion overwriting the cached preference.
			runTaskModelScenario(t, e, "/tasks/new?project_id=default", `
 const picker=()=>document.getElementById('task-thread-form-agent-select');
 const navigate=async path=>{
   const before=picker();
   await htmx.ajax('GET',path+'?project_id=default',{target:'#main-content',swap:'innerHTML'});
   await wait(()=>picker()!==before && picker()?._ovModelState && !picker().disabled);
   await picker()._ovModelState.ready;
   return picker();
 };
 await wait(()=>picker()?._ovModelState && !picker().disabled);
 const p=await navigate('/tasks/`+task.ID+`');
 const edit='`+edit+`', a='`+a.ID+`', b='`+b.ID+`', key=a+':`+a.Model+`';
 let release,selected,options;
 document.addEventListener('openvibely:task-catalog',({detail})=>{
   selected=detail.selected;
   options=JSON.parse(detail.options)[key] || {};
 });
 const choose=()=>{
   window._setChatCustomSelectValue(p,a);
   p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value:a}}));
 };
 if(edit!=='model'){
   choose();await p._ovModelState.ready;await wait(()=>selected===a);
 }
 const original=window.fetch,save=window.saveTaskModel;
 window.saveTaskModel=async(...args)=>{
   await save(...args);
   await new Promise(resolve=>release=resolve);
 };
 if(edit==='model') choose();
 else {
   p.click();
   if(edit==='tier') document.querySelector('.ov-mp-fast-toggle').click();
   else {
     const slider=document.querySelector('#conversation-model-picker input[type=range]');
     slider.value=2;slider.dispatchEvent(new Event('input'));slider.dispatchEvent(new Event('change'));
   }
   window.ovModelPicker.close();
 }
 await wait(()=>release && selected===a && (edit==='model' || (edit==='tier' ? options.service_tier==='priority' : options.reasoning_effort==='high')));
 const openDraft=await navigate('/tasks/new');
 assert(openDraft.dataset.currentValue===a,'missing inherited choice');
 // Simulate a second client saving while the first response is in transit.
 const task_model={server:'local',agent_id:edit==='model'?b:a,model_key:key,update:edit,service_tier:'default',reasoning_effort:'low'};
 const response=await original('/ui/preferences',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({task_model})});
 assert(response.ok,'second client save failed');
 await wait(()=>edit==='model'?selected===b:edit==='tier'?options.service_tier==='default':options.reasoning_effort==='low');
 const checkOpen=()=>{
   assert(openDraft.dataset.currentValue===a,'open draft switched models');
   if(edit==='tier') assert(openDraft.form.elements.service_tier.value==='priority','open draft changed Fast mode');
   if(edit==='effort') assert(openDraft.form.elements.reasoning_effort.value==='high','open draft changed reasoning');
 };
 checkOpen();release();await p._ovModelState.pending;checkOpen();
 const next=await navigate('/tasks/new');
 assert(next.dataset.currentValue===task_model.agent_id,'late response reverted the model');
 if(edit==='tier') assert(next.form.elements.service_tier.value==='default','late response reverted Fast mode');
 if(edit==='effort') assert(next.form.elements.reasoning_effort.value==='low','late response reverted reasoning');`)
		})
	}
}

func TestBrowserFunctional_TaskModelPreferenceDelayedSocketInChrome(t *testing.T) {
	h, e, r := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, r, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
	task := createTask(t, h, "default", "Delayed socket", backlog)
	runTaskModelScenario(t, e, "/tasks/new?project_id=default", `
 const picker=()=>document.getElementById('task-thread-form-agent-select');
 const navigate=async path=>{
   const before=picker();
   await htmx.ajax('GET',path+'?project_id=default',{target:'#main-content',swap:'innerHTML'});
   await wait(()=>picker()!==before && picker()?._ovModelState && !picker().disabled);
   await picker()._ovModelState.ready;
   return picker();
 };
 await wait(()=>picker()?._ovModelState && !picker().disabled);
 const p=await navigate('/tasks/`+task.ID+`'),a='`+a.ID+`';
 // Hold only preference delivery. The real task command must already have succeeded.
 let held;
 const hold=e=>{if(!e.detail.models && e.detail.selected===a){held=e.detail;e.stopImmediatePropagation()}};
 document.addEventListener('openvibely:task-catalog',hold,true);
 window._setChatCustomSelectValue(p,a);
 p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value:a}}));
 p.click();
 const slider=document.querySelector('#conversation-model-picker input[type=range]');
 slider.value=2;slider.dispatchEvent(new Event('input'));slider.dispatchEvent(new Event('change'));
 document.querySelector('.ov-mp-fast-toggle').click();
 window.ovModelPicker.close();
 // A push during the debounce must not cancel unsent edits.
 document.dispatchEvent(new CustomEvent('openvibely:task-catalog',{detail:{server:'',user:document.documentElement.dataset.preferenceUserId,selected:'default',options:'{}'}}));
 await p._ovModelState.pending;await wait(()=>held);
 const draft=await navigate('/tasks/new');
 const check=btn=>{
   assert(btn.dataset.currentValue===a,'fresh draft lost saved model');
   assert(btn.form.elements.reasoning_effort.value==='high','fresh draft lost reasoning');
   assert(btn.form.elements.service_tier.value==='priority','fresh draft lost Fast mode');
 };
 check(draft);
 document.removeEventListener('openvibely:task-catalog',hold,true);
 // Simulate combined notifications. Only the second client's saved values reach the picker.
 const updated=new Promise(done=>document.addEventListener('openvibely:task-catalog',done,{once:true}));
 const task_model={server:'local',agent_id:'default',model_key:a+':`+a.Model+`',reasoning_effort:'low',service_tier:'default'};
 const res=await fetch('/ui/preferences',{method:'POST',headers:{'Content-Type':'application/json'},body:JSON.stringify({task_model})});
 assert(res.ok,'second client failed');await updated;check(draft);
 const next=await navigate('/tasks/new');
 assert(next.dataset.currentValue===a,'stale model after combined update');
 assert(next.form.elements.reasoning_effort.value==='low' && next.form.elements.service_tier.value==='default','stale controls after combined update');`)
}

func TestBrowserFunctional_TaskModelSocketEarlierUpdateInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, repo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
	b := createAgent(t, repo, func(m *models.LLMConfig) {
		m.Name = "Second"
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.2-sol"
	})
	task := createTask(t, h, "default", "Two quick choices", backlog)
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const picker=()=>document.getElementById('task-thread-form-agent-select');
 await wait(()=>picker()?._ovModelState && !picker().disabled);
 const p=picker(), a='`+a.ID+`',b='`+b.ID+`';await p._ovModelState.ready;
 const select=value=>{window._setChatCustomSelectValue(p,value);p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}))};
 let first,held,release,received;
 const hold=e=>{if(!e.detail.models && e.detail.selected===a){held=e.detail;e.stopImmediatePropagation()}};
 document.addEventListener('openvibely:task-catalog',hold,true);
 const send=WebSocket.prototype.send;
 WebSocket.prototype.send=function(data){
   const cmd=JSON.parse(data);
   if(cmd.op==='task_model_save'){
     if(!first)first=cmd.id;
     else {
       assert(cmd.id!==first && cmd.model_save.agent_id===b,'wrong command');
       release=()=>send.call(this,data);
       // A repeated reply must never settle the second save.
       this.dispatchEvent(new MessageEvent('message',{data:JSON.stringify({event:'task_model_saved',id:first,data:{ok:true}})}));
       return;
     }
   }
   return send.call(this,data);
 };
 select(a);await p._ovModelState.pending;await wait(()=>held);
 select(b);await wait(()=>release);
 p._ovModelState.pending.then(()=>received=true);
 document.removeEventListener('openvibely:task-catalog',hold,true);
 document.dispatchEvent(new CustomEvent('openvibely:task-catalog',{detail:held}));
 await htmx.ajax('GET','/tasks/new?project_id=default',{target:'#main-content',swap:'innerHTML'});
 await wait(()=>picker()!==p && picker()?._ovModelState && !picker().disabled);
 assert(!received,'earlier reply completed the current save');
 assert(picker().dataset.currentValue===b,'earlier catalog discarded pending choice');
 release();await wait(()=>received);`)
	stored, err := h.taskRepo.GetByID(testOrgContext(t), task.ID)
	require.NoError(t, err)
	require.Equal(t, &b.ID, stored.AgentID)
}

func TestTaskModelSocketRejectsInvalidScope(t *testing.T) {
	tc, srv := liveTestServer(t)
	h := tc.handler
	task := createTask(t, h, "default", "Scope", backlog)
	a := createAgent(t, h.llmConfigRepo)
	client := dialLive(t, srv.URL)
	s := &liveModelSave{User: models.BootstrapUserID, RememberModel: true}
	s.AgentID = a.ID
	cmd := liveCommand{Op: "task_model_save", ProjectID: "default", TaskID: task.ID, ModelSave: s}
	check := func(id string, ok bool) {
		t.Helper()
		cmd.ID = id
		client.send(t, cmd)
		require.Equal(t, ok, client.next(t, id, "task_model_saved").Data.(map[string]any)["ok"])
	}
	s.User = "other-user"
	check("wrong-user", false)
	s.User = models.BootstrapUserID
	cmd.ProjectID = "other-project"
	check("wrong-project", false)
	cmd.ProjectID = "default"
	s.AgentID = "r-1234567890abcdef-foreign"
	check("wrong-server", false)
	s.AgentID = a.ID
	check("valid", true)
}

func TestBrowserFunctional_TaskModelSocketDisconnectInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, repo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
	task := createTask(t, h, "default", "Lost connection", backlog)
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const p=document.getElementById('task-thread-form-agent-select');
 await wait(()=>p?._ovModelState && !p.disabled);await p._ovModelState.ready;
 let saves=0,connected=false;
 window.addEventListener('live-transport-connected',()=>connected=true,{once:true});
 const send=WebSocket.prototype.send;
 WebSocket.prototype.send=function(data){
   if(JSON.parse(data).op==='task_model_save' && ++saves===1){this.close();return}
   return send.call(this,data);
 };
 const select=value=>{window._setChatCustomSelectValue(p,value);p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}))};
 select('`+a.ID+`');
 await wait(()=>p._ovModelState.failedSave);
 await wait(()=>connected && !p.disabled);
 await new Promise(done=>setTimeout(done,400));
 assert(saves===1,'reconnected socket retried a lost save');
 select('`+a.ID+`');await p._ovModelState.pending;
 assert(saves===2 && !p._ovModelState.failedSave,'new edit after reconnect failed');`)
	stored, err := h.taskRepo.GetByID(testOrgContext(t), task.ID)
	require.NoError(t, err)
	require.Equal(t, &a.ID, stored.AgentID)
}

func TestBrowserFunctional_TaskModelPreferenceDelayedModelOnlyInChrome(t *testing.T) {
	for _, kind := range []string{"task", "draft"} {
		t.Run(kind, func(t *testing.T) {
			h, e, r := setupTestHandler(t)
			e.GET("/events/ws", h.LiveWebSocket)
			a := createAgent(t, r, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
			b := createAgent(t, r, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-5.5"; m.Name = "Other" })
			task := createTask(t, h, "default", "Delayed selection", func(tk *models.Task) { tk.AgentID = &b.ID })
			path := "/tasks/new"
			if kind == "task" {
				path = "/tasks/" + task.ID
			}
			key := a.ID + ":" + a.Model
			opt := taskOptionKey("", key)
			require.NoError(t, h.settingsRepo.SetMany(targetOwnerContext(t), map[string]string{opt + ".effort": "medium"}))
			runTaskModelScenario(t, e, path+"?project_id=default", `
 const p=document.getElementById('task-thread-form-agent-select');
 await wait(()=>p?._ovModelState && !p.disabled);await p._ovModelState.ready;
 const value='`+a.ID+`',key='`+key+`',save=window.saveTaskModel;
 let release,done,updated,changed;
 window.saveTaskModel=async(cmd,...args)=>{
   assert(cmd.model_save.remember_model && !cmd.model_save.remember_effort,'expected model-only change');
   await new Promise(resolve=>release=resolve);await save(cmd,...args);done=true;
 };
 const select=value=>{window._setChatCustomSelectValue(p,value);p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}))};
 select(value);await wait(()=>release);
 assert(p.form.elements.reasoning_effort.value==='medium','expected initial reasoning');
 // Another client saves new controls before the original model selection reaches the server.
 document.addEventListener('openvibely:task-catalog',ev=>{
   if(JSON.parse(ev.detail.options)[key]?.reasoning_effort==='high') updated=true;
 });
 const sock=new WebSocket('ws://'+location.host+'/events/ws');
 sock.onmessage=ev=>{if(JSON.parse(ev.data).event==='ready') sock.send(JSON.stringify({id:'controls',op:'task_model_save',model_save:{
   user:document.documentElement.dataset.preferenceUserId,agent_id:value,model_key:key,
   remember_effort:true,reasoning_effort:'high',remember_tier:true,service_tier:'priority'
 }}))};
 await wait(()=>updated);sock.close();
 // Check the acknowledgment itself before a later catalog could repair the cache.
 document.addEventListener('openvibely:task-catalog',ev=>{
   if(!ev.detail.models && ev.detail.selected===value) changed=true;
   ev.stopImmediatePropagation();
 },true);
 release();await wait(()=>done && changed);
 select('`+b.ID+`');select(value);
 assert(p.form.elements.reasoning_effort.value==='high','model acknowledgment replaced newer reasoning');
 assert(p.form.elements.service_tier.value==='priority','model acknowledgment replaced newer Fast mode');`)
			if kind == "task" {
				stored, err := h.taskRepo.TaskModelSettings(testOrgContext(t), task.ID, "")
				require.NoError(t, err)
				require.Equal(t, a.ID, stored.Config.ID)
				require.Equal(t, "medium", stored.Effort)
			}
			prefs, err := h.settingsRepo.GetMany(targetOwnerContext(t), []string{opt + ".effort", opt + ".tier"})
			require.NoError(t, err)
			require.Equal(t, "high", prefs[opt+".effort"])
			require.Equal(t, "priority", prefs[opt+".tier"])
		})
	}
}

func TestTaskModelPreferenceAutoSendRecovery(t *testing.T) {
	h, e, r := setupTestHandler(t)
	first := createAgent(t, r, func(m *models.LLMConfig) {
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.1-sol"
		m.IsDefault = true
	})
	other := createAgent(t, r, func(m *models.LLMConfig) {
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.2-sol"
		m.Name = "Other"
	})
	for _, tc := range []struct {
		name                string
		assigned            *string
		previous, selection string
		want                *string
		conflict            bool
	}{
		{"clear assignment", &first.ID, first.ID, "auto", nil, false},
		{"already cleared", nil, first.ID, "auto", nil, false},
		{"leave newer model", &other.ID, first.ID, "auto", &other.ID, true},
		{"switch from Auto", nil, "auto", other.ID, &other.ID, false},
		{"leave newer Auto", nil, first.ID, other.ID, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := createTask(t, h, "default", tc.name, func(tk *models.Task) {
				tk.Status = models.StatusRunning
				tk.AgentID = tc.assigned
				if tc.assigned == nil {
					tk.ModelSelection = models.TaskModelAuto
				}
			})
			createExec(t, h, task.ID, first.ID, func(ex *models.Execution) { ex.Status = models.ExecRunning; ex.PromptSent = "active turn" })
			res := postForm(e, "/tasks/"+task.ID+"/thread", url.Values{"message": {"Check Auto"}, "model_selection_managed": {"1"}, "agent_id": {tc.selection}, "reasoning_effort": {""}, "service_tier": {""}, "previous_agent_id": {tc.previous}})
			assertCode(t, res, http.StatusOK)
			require.Equal(t, tc.conflict, res.Header().Get("X-Task-Model-Save-Failed") == "1")
			saved, err := h.taskRepo.GetByID(targetOwnerContext(t), task.ID)
			require.NoError(t, err)
			require.Equal(t, tc.want, saved.AgentID)
		})
	}
}

func TestBrowserFunctional_TaskModelDefaultOnReopen(t *testing.T) {
	for _, mode := range []string{"backlog", "scheduled", "active"} {
		t.Run(mode, func(t *testing.T) {
			h, e, r := setupTestHandler(t)
			e.GET("/events/ws", h.LiveWebSocket)
			createAgent(t, r, func(a *models.LLMConfig) {
				a.Provider = models.ProviderOpenAI
				a.Model = "gpt-6.1-sol"
				a.IsDefault = true
			})
			a := createAgent(t, r, func(a *models.LLMConfig) {
				a.Name = "Project model"
				a.Provider = models.ProviderOpenAI
				a.Model = "gpt-6.2-sol"
				a.IsDefault = false
			})
			p := createProject(t, h, "Project default")
			p.DefaultAgentConfigID = &a.ID
			require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), p))
			form := url.Values{"message": {"Future work"}, "category": {"backlog"}, "agent_id": {"default"}, "reasoning_effort": {"high"}, "service_tier": {"priority"}}
			if mode == "scheduled" {
				form.Set("add_schedule", "on")
				form.Set("run_at", "2035-01-02T09:30")
				form.Set("repeat_type", "once")
			}
			if mode == "active" {
				form.Set("category", "active")
			}
			response := htmxPost(e, "/tasks?project_id="+p.ID+"&from=new&thread=1", form)
			require.Equal(t, http.StatusOK, response.Code)
			id := response.Header().Get("X-Created-Task-ID")
			require.NotEmpty(t, id)
			task, err := h.taskRepo.GetByID(targetOwnerContext(t), id)
			require.NoError(t, err)
			saved, err := h.taskRepo.TaskModelSettings(targetOwnerContext(t), id, "")
			require.NoError(t, err)
			require.Equal(t, &a.ID, task.AgentID)
			require.Equal(t, models.TaskModelExplicit, task.ModelSelection)
			require.Equal(t, a.ID, saved.Config.ID)
			require.Equal(t, "high", saved.Effort)
			require.Equal(t, "priority", saved.ServiceTier)
			runTaskModelScenario(t, e, "/tasks/"+id+"?project_id="+p.ID, `
 const b=document.getElementById('task-thread-form-agent-select');
 await wait(()=>b?._ovModelState && !b.disabled);
 await b._ovModelState.ready;
 const data=new FormData(b.form),fields=['agent_id','reasoning_effort','service_tier'].map(k=>data.get(k));
 assert(fields[0]==='`+a.ID+`' && b.dataset.savedAgent===fields[0] && fields[1]==='high'&&fields[2]==='priority','reopened='+JSON.stringify(fields));`)
		})
	}
}

func TestBrowserFunctional_TaskModelDefaultStaysPinned(t *testing.T) {
	h, e, r := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, r, func(m *models.LLMConfig) {
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.1-sol"
		m.IsDefault = true
	})
	b := createAgent(t, r, func(m *models.LLMConfig) {
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.2-sol"
		m.Name = "Replacement"
		m.IsDefault = false
	})
	task := createTask(t, h, "default", "Follow default", func(tk *models.Task) { tk.AgentID = &a.ID; tk.Status = models.StatusCompleted })
	path := "/tasks/" + task.ID + "?project_id=default"
	setup := `const p=document.getElementById('task-thread-form-agent-select');await wait(()=>p?._ovModelState && !p.disabled);await p._ovModelState.ready;
 const select=async(value)=>{window._setChatCustomSelectValue(p,value);p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}));await p._ovModelState.pending;};`
	runTaskModelScenario(t, e, path, setup+`assert(p.dataset.savedAgent==='`+a.ID+`','missing initial model');`)
	ctx := testOrgContext(t)
	check := func(mode, model string) {
		t.Helper()
		stored, err := h.taskRepo.GetByID(ctx, task.ID)
		require.NoError(t, err)
		require.Equal(t, mode, stored.ModelSelection)
		saved, err := h.taskRepo.TaskModelSettings(ctx, task.ID, "")
		require.NoError(t, err)
		require.Equal(t, model, saved.Config.ID)
	}
	check("explicit", a.ID)
	require.NoError(t, r.SetDefault(ctx, b.ID))
	check("explicit", a.ID)
	runTaskModelScenario(t, e, path, setup+`assert(p.dataset.currentValue==='`+a.ID+`','existing task switched models');await select('`+b.ID+`');`)
	require.NoError(t, r.SetDefault(ctx, a.ID))
	check("explicit", b.ID)
	runTaskModelScenario(t, e, path, setup+`await select('auto');`)
	require.NoError(t, r.SetDefault(ctx, b.ID))
	check("auto", "")
}

func TestTaskModelDefaultRecoveryAndQueuedSend(t *testing.T) {
	h, e, r := setupTestHandler(t)
	a := createAgent(t, r, func(m *models.LLMConfig) {
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.1-sol"
		m.IsDefault = true
	})
	b := createAgent(t, r, func(m *models.LLMConfig) {
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.2-sol"
		m.Name = "Replacement"
		m.IsDefault = false
	})
	ctx := targetOwnerContext(t)
	task := createTask(t, h, "default", "Recovery to Default", func(tk *models.Task) { tk.AgentID = &a.ID; tk.Status = models.StatusRunning })
	createExec(t, h, task.ID, a.ID, func(ex *models.Execution) { ex.Status = models.ExecRunning; ex.PromptSent = "active turn" })
	send := func(previous string) {
		t.Helper()
		res := postForm(e, "/tasks/"+task.ID+"/thread", url.Values{"message": {"Use default"}, "model_selection_managed": {"1"}, "agent_id": {"default"}, "reasoning_effort": {"high"}, "service_tier": {"priority"}, "previous_agent_id": {previous}})
		assertCode(t, res, http.StatusOK)
		require.Empty(t, res.Header().Get("X-Task-Model-Save-Failed"))
	}
	send(a.ID)
	stored, err := h.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, &a.ID, stored.AgentID)
	require.Equal(t, models.TaskModelExplicit, stored.ModelSelection)
	require.NoError(t, r.SetDefault(ctx, b.ID))
	send("")
	queued, err := h.threadInputRepo.ListPendingForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, queued, 2)
	require.Equal(t, a.ID, queued[0].AgentConfigID)
	require.Equal(t, b.ID, queued[1].AgentConfigID)
}

func TestBrowserFunctional_TaskModelProjectLabelInChrome(t *testing.T) {
	h, e, r := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, r, func(a *models.LLMConfig) {
		a.Provider, a.Model, a.IsDefault = models.ProviderOpenAI, "gpt-6.1-sol", true
	})
	b := createAgent(t, r, func(b *models.LLMConfig) {
		b.Name, b.Provider, b.Model, b.IsDefault = "Project model", models.ProviderOpenAI, "gpt-6.2-sol", false
	})
	project := createProject(t, h, "Another project")
	project.DefaultAgentConfigID = &b.ID
	require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), project))
	runTaskModelScenario(t, e, "/tasks/new?project_id=default", `
 const picker=()=>document.getElementById('task-thread-form-agent-select');
 const label=()=>picker().querySelector('.chat-custom-select-label').textContent.trim();
 await wait(()=>picker()?._ovModelState && !picker().disabled && picker().dataset.currentValue==='`+a.ID+`');
 const first=label();
 const read=window.ovModelPicker.taskCatalogOptions;
 const navigate=async(project,expectedLabel,expectedID)=>{
   const previous=picker();
   let release;
   const hold=new Promise(resolve=>release=resolve);
   window.ovModelPicker.taskCatalogOptions=async(...args)=>{await hold;return read(...args)};
   await htmx.ajax('GET','/tasks/new?project_id='+project,{target:'#main-content',swap:'innerHTML'});
   await wait(()=>picker() && picker()!==previous && picker().disabled && picker().form.dataset.destinationModelsPending==='true');
   assert(label()===expectedLabel,'loading '+project+' showed '+label()+' expected '+expectedLabel);
   assert(picker().hasAttribute('data-picker-skeleton')===!expectedLabel,'wrong shimmer state');
   release();
   await wait(()=>!picker().disabled && picker().dataset.currentValue===expectedID);
 };
 await navigate('default',first,'`+a.ID+`');
 await navigate('`+project.ID+`','','`+b.ID+`');
 assert(label() && label()!==first,'destination label did not change');
 `)
}

func TestBrowserFunctional_TaskModelUnsupportedFallback(t *testing.T) {
	h, e, r := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	ctx := targetOwnerContext(t)
	old := createAgent(t, r, func(m *models.LLMConfig) {
		m.Name = "A retired model"
		m.Model = "gpt-5.2-codex"
		m.Provider = models.ProviderOpenAI
		m.IsDefault = false
	})
	require.False(t, old.SupportedForConnection())
	all, err := r.List(ctx)
	require.NoError(t, err)
	for _, m := range all {
		if m.ID != old.ID {
			require.NoError(t, r.Delete(ctx, m.ID))
		}
	}
	const path = "/tasks?project_id=default&from=new&thread=1"
	t.Run("unassigned", func(t *testing.T) {
		runTaskModelScenario(t, e, "/tasks/new?project_id=default", `const p=document.getElementById('task-thread-form-agent-select');await wait(()=>p?._ovModelState && !p.disabled);
 const f=new FormData(p.form);assert(f.get('agent_id')==='' && p.innerText.includes('No model available'), 'expected no model, got '+p.innerText);
 f.set('message','Unassigned backlog');f.set('category','backlog');const resp=await fetch(p.form.getAttribute('hx-post'),{method:'POST',headers:{'HX-Request':'true'},body:new URLSearchParams(f)});assert(resp.headers.get('X-Created-Task-ID'),'missing task');`)
		tasks, err := h.taskRepo.ListByProject(ctx, "default", "backlog")
		require.NoError(t, err)
		require.Len(t, tasks, 1)
		require.Nil(t, tasks[0].AgentID)
		require.NotEqual(t, models.TaskModelAuto, tasks[0].ModelSelection)
	})
	t.Run("toast", func(t *testing.T) {
		resp := htmxPost(e, path, url.Values{"message": {"Run now"}, "category": {"active"}})
		require.Equal(t, http.StatusNoContent, resp.Code)
		require.Contains(t, resp.Header().Get("HX-Trigger"), noModelsConfiguredMessage)
	})
	t.Run("scheduled", func(t *testing.T) {
		resp := htmxPost(e, path, url.Values{"message": {"Future work"}, "category": {"backlog"}, "add_schedule": {"on"}, "run_at": {"2035-01-02T09:30"}, "repeat_type": {"once"}, "agent_id": {"default"}})
		id := resp.Header().Get("X-Created-Task-ID")
		require.NotEmpty(t, id)
		task, err := h.taskRepo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Nil(t, task.AgentID)
	})
	good := createAgent(t, r, func(m *models.LLMConfig) {
		m.Name = "Valid"
		m.IsDefault = false
		m.Model = "gpt-6.1-sol"
		m.Provider = models.ProviderOpenAI
	})
	require.True(t, good.SupportedForConnection())
	available, err := r.HasAny(ctx)
	require.NoError(t, err)
	require.True(t, available)
	p := createProject(t, h, "Stale project default")
	p.DefaultAgentConfigID = &old.ID
	require.NoError(t, h.projectRepo.Update(ctx, p))
	resolved, err := h.selectTaskAgent(ctx, p.ID, "default", "", false)
	require.NoError(t, err)
	require.Equal(t, good.ID, resolved.ID)
	runTaskModelScenario(t, e, "/tasks/new?project_id="+p.ID, `const p=document.getElementById('task-thread-form-agent-select');await wait(()=>p?._ovModelState && !p.disabled);assert(new FormData(p.form).get('agent_id')==='`+good.ID+`','expected supported fallback, got '+p.innerText);`)
}

func TestBrowserFunctional_InspectorModelSelectionInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, repo)
	b := createAgent(t, repo, func(m *models.LLMConfig) { m.Name = "Second model"; m.Model = "second" })
	task := createTask(t, h, "default", "Immediate model", func(tk *models.Task) { tk.AgentID = &a.ID; tk.Category = models.CategoryBacklog })
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const first='`+a.ID+`',second='`+b.ID+`';
 const picker=document.getElementById('task-thread-form-agent-select');
 const row=document.querySelector('[data-detail-property="agent_id"]');
 await wait(()=>picker?._ovModelState && !picker.disabled);
 await picker._ovModelState.ready;
 const original=window.saveTaskModel, writes=[];
 window.saveTaskModel=(cmd,...args)=>new Promise((resolve,reject)=>writes.push({cmd,reject,accept:()=>resolve(original(cmd,...args))}));
 const select=id=>{
  row.click();document.querySelector('#task-property-picker [data-options="agent_id"] [data-value="'+id+'"]').click();
  assert(picker.dataset.currentValue===id&&row.dataset.value===id&&picker.form.elements.agent_id.value===id,'model mismatch '+picker.dataset.currentValue+' '+row.dataset.value);
 };
 select(second);select(first);select(second);
 await wait(()=>writes.length);
 assert(writes.length===1&&writes[0].cmd.model_save.agent_id===second,'coalescing failed');
 writes[0].accept();await wait(()=>!window.ovTaskPropertyEdits.size);
 select(first);await wait(()=>writes.length===2);
 writes[1].reject(new Error('rejected'));
 await wait(()=>!window.ovTaskPropertyEdits.size);
 assert(picker.dataset.currentValue===second&&row.dataset.value===second&&!picker._ovModelState.failedSave,'failed to restore saved model');
 `)
	saved, err := h.taskRepo.GetByID(testOrgContext(t), task.ID)
	require.NoError(t, err)
	require.Equal(t, b.ID, *saved.AgentID)
}

func TestBrowserFunctional_InspectorIgnoresHandoffModelInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, repo)
	b := createAgent(t, repo, func(m *models.LLMConfig) { m.Name = "Second model"; m.Model = "second" })
	task := createTask(t, h, "default", "Handoff model", func(tk *models.Task) { tk.AgentID = &a.ID; tk.Category = models.CategoryBacklog })
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const first='`+a.ID+`',second='`+b.ID+`';
 const picker=document.getElementById('task-thread-form-agent-select');
 const row=document.querySelector('[data-detail-property="agent_id"]');
 await wait(()=>picker?._ovModelState && !picker.disabled);
 await picker._ovModelState.ready;
 const originalProject=picker.form.dataset.modelProject;
 const savedLabel=row.querySelector('[data-property-label]').textContent;
 // Simulate switching destinations with both models available on each server.
 picker.form.dataset.handoffDestination='true';
 picker.form.dataset.modelProject='r-oldmac-__all_projects__';
 window.ovModelPicker.applyHandoffModel(picker,'oldmac');
 picker.click();
 const target=()=>document.querySelector('[data-model="'+second+'"]');
 await wait(()=>target());target().click();
 assert(picker.dataset.currentValue===second,'not selected');
 assert(row.dataset.value===first && row.querySelector('[data-property-label]').textContent===savedLabel,'handoff draft changed Details');
 window.ovModelPicker.close();
 picker.form.dataset.handoffDestination='false';picker.form.dataset.modelProject=originalProject;
 window._setChatCustomSelectValue(picker,picker.dataset.savedAgent||'default');
 await window.ovModelPicker.restore(picker);
 assert(picker.dataset.currentValue===first,'composer did not restore');
 assert(row.dataset.value===first,'Details did not match the restored composer');
 `)
	saved, err := h.taskRepo.GetByID(testOrgContext(t), task.ID)
	require.NoError(t, err)
	require.Equal(t, a.ID, *saved.AgentID)
}

func TestBrowserFunctional_InspectorComposerRollbackInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, repo)
	b := createAgent(t, repo, func(m *models.LLMConfig) { m.Name = "Second model"; m.Model = "second" })
	task := createTask(t, h, "default", "Composer rollback", func(tk *models.Task) { tk.AgentID = &a.ID; tk.Category = models.CategoryBacklog })
	// Initial HTML and the live task feed can label the same model differently.
	labels, err := json.Marshal([]string{a.Name, a.Model})
	require.NoError(t, err)
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const first='`+a.ID+`',second='`+b.ID+`';
 const picker=document.getElementById('task-thread-form-agent-select');
 const row=document.querySelector('[data-detail-property="agent_id"]');
 await wait(()=>picker?._ovModelState && !picker.disabled);
 await picker._ovModelState.ready;
 const savedLabels=`+string(labels)+`;
 const writes=[];
 window.saveTaskModel=()=>new Promise((resolve,reject)=>writes.push({resolve,reject}));
 async function choose(id) {
  picker.click();
  const option=()=>document.querySelector('[data-model="'+id+'"]');
  await wait(()=>option());option().click();window.ovModelPicker.close();
  assert(row.dataset.value===id,'Details did not follow composer');
 }
 await choose(second);await wait(()=>writes.length===1);
 writes[0].reject(new Error('rejected'));
 await wait(()=>picker._ovModelState.failedSave && !window.ovTaskPropertyEdits.size);
 assert(row.dataset.value===first,'Details kept rejected model');
 const label=row.querySelector('[data-property-label]').textContent;
 assert(savedLabels.includes(label),'Unexpected restored model label '+label);
 assert(picker.dataset.currentValue===second && picker._ovModelState.failedJob,'lost composer retry');
 await choose(first);await wait(()=>writes.length===2);
 await choose(second);
 writes[1].reject(new Error('late failure'));
 await wait(()=>writes.length===3);
 assert(row.dataset.value===second,'old failure replaced newer model');
 writes[2].reject(new Error('rejected'));
 await wait(()=>picker._ovModelState.failedSave && !window.ovTaskPropertyEdits.size);
 assert(row.dataset.value===first,'latest rejection did not restore confirmed model');
 `)
	saved, err := h.taskRepo.GetByID(testOrgContext(t), task.ID)
	require.NoError(t, err)
	require.Equal(t, a.ID, *saved.AgentID)
}

func TestBrowserFunctional_InspectorModelRollbackAfterReopenInChrome(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, repo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
	b := createAgent(t, repo, func(m *models.LLMConfig) {
		m.Name = "Second model"
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.2-sol"
	})
	task := createTask(t, h, "default", "Immediate model", func(tk *models.Task) { tk.AgentID = &a.ID; tk.Status = models.StatusCompleted })
	effort, tier := "high", "priority"
	require.NoError(t, h.taskRepo.SetModelOverrides(targetOwnerContext(t), task.ID, *a, &effort, &tier))
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const first='`+a.ID+`',second='`+b.ID+`';
 const picker=document.getElementById('task-thread-form-agent-select');
 const row=document.querySelector('[data-detail-property="agent_id"]');
 await wait(()=>picker?._ovModelState && !picker.disabled);
 await picker._ovModelState.ready;
 let rejectSave,writes=0;
 window.saveTaskModel=()=>new Promise((_,reject)=>{writes++;rejectSave=reject});
 row.click();document.querySelector('#task-property-picker [data-options="agent_id"] [data-value="'+second+'"]').click();
 await wait(()=>rejectSave);
 await htmx.ajax('GET','/tasks/`+task.ID+`?project_id=default',{target:'#main-content',swap:'innerHTML'});
 const next=()=>document.getElementById('task-thread-form-agent-select');
 await wait(()=>next()!==picker && next()?._ovModelState && !next().closest('.htmx-settling'));
 const q=next();await q._ovModelState.ready;
 assert(q.dataset.currentValue===second,'pending lost');
 rejectSave(new Error('rejected'));
 await wait(()=>!window.ovTaskPropertyEdits.size);

 assert(document.querySelector('[data-detail-property="agent_id"]').dataset.value===first,'Details stale');
 assert(q.dataset.currentValue===first && !q._ovModelState.failedSave,'reopened composer retained rejected selection');
 assert(q.form.elements.reasoning_effort.value==='high' && q.form.elements.service_tier.value==='priority','settings lost');
 const input=document.getElementById('task-message-input');input.value='Send after failure';input.dispatchEvent(new Event('input',{bubbles:true}));
 let result;
 q.form.addEventListener('htmx:afterRequest',ev=>{if(ev.detail.elt===q.form) result=ev.detail.xhr.status});
 q.form.requestSubmit();await wait(()=>result!==undefined);
 assert(result===200 && writes===1,'send status '+result);
 `)
	saved, err := h.taskRepo.TaskModelSettings(testOrgContext(t), task.ID, "")
	require.NoError(t, err)
	require.Equal(t, a.ID, saved.Config.ID)
	executions, err := h.execRepo.ListByTaskChronological(testOrgContext(t), task.ID)
	require.NoError(t, err)
	require.NotEmpty(t, executions)
	require.Equal(t, a.ID, executions[len(executions)-1].AgentConfigID)
}

func TestBrowserFunctional_InheritedTaskModelInChrome(t *testing.T) {
	for _, scope := range []string{"global", "project"} {
		t.Run(scope, func(t *testing.T) {
			h, e, r := setupTestHandler(t)
			e.GET("/events/ws", h.LiveWebSocket)
			a := createAgent(t, r, func(m *models.LLMConfig) {
				m.Provider = models.ProviderOpenAI
				m.Model = "gpt-6.1-sol"
				m.IsDefault = true
			})
			p := createProject(t, h, "Inherited")
			if scope == "project" {
				a = createAgent(t, r, func(m *models.LLMConfig) {
					m.Provider = models.ProviderOpenAI
					m.Model = "gpt-6.2-sol"
					m.Name = "Project model"
					m.IsDefault = false
				})
				p.DefaultAgentConfigID = &a.ID
				require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), p))
			}
			task := createTask(t, h, p.ID, "Use project default", func(tk *models.Task) { tk.Status = models.StatusCompleted })
			require.NoError(t, h.taskRepo.UpdateAgentID(targetOwnerContext(t), task.ID, models.TaskModelDefault))
			effort, tier := "high", "priority"
			require.NoError(t, h.taskRepo.SetModelOverrides(targetOwnerContext(t), task.ID, *a, &effort, &tier))
			runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id="+p.ID, `
 const b=document.getElementById('task-thread-form-agent-select'), id='`+a.ID+`';
 await wait(()=>b?._ovModelState && !b.disabled && !b.closest('.htmx-settling'));
 const label=()=>b.querySelector('.chat-custom-select-label').textContent;
 const expected=b.parentElement.querySelector('li[data-value="'+id+'"]').dataset.pickerDisplayName;
 const check=()=>{
  const f=new FormData(b.form);
  assert(label()===expected && f.get('agent_id')===id && b.dataset.savedAgent==='default','inherited model '+label()+' '+f.get('agent_id'));
  assert(f.get('reasoning_effort')==='high' && f.get('service_tier')==='priority','missing task controls');
  assert(!b.form.dataset.modelCatalogPending && !b._ovModelState.catalogError,'Send blocked');
 };
 check();
 window.ovModelPicker.applyTaskModel(b,'default','Default','high','priority');
 check();
 const watch=window.watchTaskCatalog;let release;
 window.watchTaskCatalog=async(...args)=>{await new Promise(resolve=>release=resolve);return watch(...args)};
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 await wait(()=>!!release);
 assert(label()===expected,'label changed during refresh');release();await wait(()=>!b.disabled);check();
 window.watchTaskCatalog=async()=>{throw Error('catalog refresh failed')};
 document.dispatchEvent(new CustomEvent('openvibely:workspace-restored'));
 await b._ovModelState.catalogReady;check();
 let retries=0;
 window.watchTaskCatalog=(...args)=>{retries++;return watch(...args)};
 b.click();await wait(()=>retries===1&&!b.disabled&&!b._ovModelsStale);check();window.ovModelPicker.close();
 window.watchTaskCatalog=watch;
 const failSave='`+scope+`'==='global';
 if(failSave) window.saveTaskModel=async()=>{throw Error('test failed control save')};
 b.click();document.querySelector('.ov-mp-fast-toggle').click();window.ovModelPicker.close();
 await b._ovModelState.pending.catch(()=>{});
 assert(!!b._ovModelState.failedSave===failSave,'unexpected autosave result');
 assert(b.dataset.savedAgent==='default' && b.form.elements.service_tier.value==='default','Fast mode pinned the inherited model');
 const input=document.getElementById('task-message-input');input.value='Follow up';input.dispatchEvent(new Event('input',{bubbles:true}));
 let status;b.form.addEventListener('htmx:afterRequest',ev=>{if(ev.detail.elt===b.form)status=ev.detail.xhr.status});
 b.form.requestSubmit();await wait(()=>status!==undefined);assert(status===200,'send '+status);`)
			saved, err := h.taskRepo.GetByID(targetOwnerContext(t), task.ID)
			require.NoError(t, err)
			require.Nil(t, saved.AgentID)
			require.Equal(t, models.TaskModelDefault, saved.ModelSelection)
			controls, err := h.taskRepo.TaskModelSettings(testOrgContext(t), task.ID, a.ID)
			require.NoError(t, err)
			require.Equal(t, "default", controls.ServiceTier)
			runs, err := h.execRepo.ListByTaskChronological(targetOwnerContext(t), task.ID)
			require.NoError(t, err)
			require.NotEmpty(t, runs)
			require.Equal(t, a.ID, runs[len(runs)-1].AgentConfigID)
		})
	}
}

func TestBrowserFunctional_TaskModelControlsAfterFailedSelectionInChrome(t *testing.T) {
	for _, edit := range []string{"fast", "reasoning", "overlap", "send recovery"} {
		t.Run(edit, func(t *testing.T) {
			h, e, r := setupTestHandler(t)
			e.GET("/events/ws", h.LiveWebSocket)
			a := createAgent(t, r, func(m *models.LLMConfig) {
				m.Provider = models.ProviderOpenAI
				m.Model = "gpt-6.1-sol"
				m.IsDefault = true
			})
			b := createAgent(t, r, func(m *models.LLMConfig) {
				m.Name = "Second"
				m.Provider = models.ProviderOpenAI
				m.Model = "gpt-6.2-sol"
				m.IsDefault = false
			})
			task := createTask(t, h, "default", "Inherited", func(tk *models.Task) { tk.Status = models.StatusCompleted })
			ctx := targetOwnerContext(t)
			require.NoError(t, h.taskRepo.UpdateAgentID(ctx, task.ID, models.TaskModelDefault))
			runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const p=document.getElementById('task-thread-form-agent-select'), edit='`+edit+`';
 await wait(()=>p?._ovModelState && !p.disabled);
 assert(p.dataset.currentValue==='`+a.ID+`','wrong initial model');
 const value='`+b.ID+`', save=window.saveTaskModel;
 let release, writes=0;
 window.saveTaskModel=async(...args)=>{
   if(++writes===1){await new Promise(r=>release=r);throw Error('offline')}
   if(edit==='send recovery')throw Error('still offline');
   return save(...args);
 };
 window._setChatCustomSelectValue(p,value);
 p.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}));
 await wait(()=>!!release);
 if(edit!=='overlap'){release();await wait(()=>p._ovModelState.failedSave)}
 p.click();
 if(edit==='reasoning'){
   const slider=document.querySelector('#conversation-model-picker input[type=range]');
   slider.value=2;slider.dispatchEvent(new Event('input'));slider.dispatchEvent(new Event('change'));
 }else document.querySelector('.ov-mp-fast-toggle').click();
 window.ovModelPicker.close();
 if(edit==='overlap')release();
 await p._ovModelState.pending.catch(()=>{});
 if(edit==='send recovery'){
   assert(p._ovModelState.failedSave,'lost save failure');
   const input=document.getElementById('task-message-input');input.value='Recover';input.dispatchEvent(new Event('input',{bubbles:true}));
   p.form.requestSubmit();await wait(()=>!p._ovModelState.failedSave);
 }
 assert(writes===2 && !p._ovModelState.failedSave,'unexpected writes or failed recovery');`)
			stored, err := h.taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, b.ID, stored.ModelChoice())
			original, err := h.taskRepo.TaskModelSettings(ctx, task.ID, a.ID)
			require.NoError(t, err)
			require.Empty(t, original.ServiceTier)
			require.Empty(t, original.Effort)
			selected, err := h.taskRepo.TaskModelSettings(ctx, task.ID, b.ID)
			require.NoError(t, err)
			if edit == "reasoning" {
				require.Equal(t, "high", selected.Effort)
			} else {
				require.Equal(t, "priority", selected.ServiceTier)
			}
		})
	}
}

func TestBrowserFunctional_InheritedTaskModelLiveDefaultInChrome(t *testing.T) {
	for _, scope := range []string{"global", "project"} {
		t.Run(scope, func(t *testing.T) {
			h, e, r := setupTestHandler(t)
			e.GET("/events/ws", h.LiveWebSocket)
			a := createAgent(t, r, func(m *models.LLMConfig) {
				m.Provider = models.ProviderOpenAI
				m.Model = "gpt-6.1-sol"
				m.IsDefault = true
			})
			b := createAgent(t, r, func(m *models.LLMConfig) {
				m.Name = "Second"
				m.Provider = models.ProviderOpenAI
				m.Model = "gpt-6.2-sol"
				m.IsDefault = false
			})
			p := createProject(t, h, "Inherited")
			task := createTask(t, h, p.ID, "Inherited", func(tk *models.Task) { tk.Status = models.StatusCompleted })
			ctx := targetOwnerContext(t)
			require.NoError(t, h.taskRepo.UpdateAgentID(ctx, task.ID, "default"))
			effort, tier := "high", "default"
			require.NoError(t, h.taskRepo.SetModelOverrides(ctx, task.ID, *b, &effort, &tier))
			e.POST("/test/change", func(c echo.Context) error {
				if scope == "global" {
					if err := r.SetDefault(ctx, b.ID); err != nil {
						return err
					}
					h.broadcastProviderCatalog()
				} else {
					result, err := actUpdateProject(h, c.Request().Context(), projectEditArgs{
						ProjectID: p.ID, AgentID: b.ID, Values: map[string]string{"name": p.Name, "repo_path": p.RepoPath},
					})
					if err != nil {
						return err
					}
					if result.Code != 0 {
						return c.String(result.Code, result.Message)
					}
				}
				return c.String(200, "ok")
			})
			runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id="+p.ID, `
 const p=document.getElementById('task-thread-form-agent-select');await wait(()=>p?._ovModelState && !p.disabled);
 assert(p.dataset.currentValue==='`+a.ID+`','wrong initial');
 // Hold the inherited Fast mode edit until the new default has arrived.
 const save=window.saveTaskModel;
 let release;
 window.saveTaskModel=async(...args)=>{await new Promise(resolve=>release=resolve);return save(...args)};
 p.click();document.querySelector('.ov-mp-fast-toggle').click();window.ovModelPicker.close();
 await wait(()=>!!release);
 const label=()=>p.querySelector('.chat-custom-select-label').textContent;
 const before=label(), after=p.parentElement.querySelector('li[data-value="`+b.ID+`"]').dataset.pickerDisplayName;
 const labels=[];const observer=new MutationObserver(()=>labels.push(label()));
 observer.observe(p,{subtree:true,childList:true,characterData:true});
 const resp=await fetch('/test/change',{method:'POST'});assert(resp.ok,await resp.text());
 await wait(()=>p.dataset.currentValue==='`+b.ID+`');
 release();await p._ovModelState.pending;
 observer.disconnect();
 assert(label()===after && labels.every(v=>v===before || v===after),'unexpected labels '+labels);
 const f=new FormData(p.form);
 assert(p.dataset.savedAgent==='default' && f.get('agent_id')==='`+b.ID+`','wrong inherited selection');
 assert(f.get('reasoning_effort')==='high' && f.get('service_tier')==='default','missing task controls');
 assert(p.dataset.savedEffort==='high' && p.dataset.savedTier==='default','old save replaced new recovery settings');
 const input=document.getElementById('task-message-input');input.value='Follow up';input.dispatchEvent(new Event('input',{bubbles:true}));
 let status;p.form.addEventListener('htmx:afterRequest',ev=>{if(ev.detail.elt===p.form)status=ev.detail.xhr.status});
 p.form.requestSubmit();await wait(()=>status!==undefined);assert(status===200,'send '+status);`)
			original, err := h.taskRepo.TaskModelSettings(ctx, task.ID, a.ID)
			require.NoError(t, err)
			require.Equal(t, "priority", original.ServiceTier)
			replacement, err := h.taskRepo.TaskModelSettings(ctx, task.ID, b.ID)
			require.NoError(t, err)
			require.Equal(t, "high", replacement.Effort)
			require.Equal(t, "default", replacement.ServiceTier)
			runs, err := h.execRepo.ListByTaskChronological(ctx, task.ID)
			require.NoError(t, err)
			require.NotEmpty(t, runs)
			require.Equal(t, b.ID, runs[len(runs)-1].AgentConfigID)
			stored, err := h.taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.TaskModelDefault, stored.ModelChoice())
		})
	}
}
