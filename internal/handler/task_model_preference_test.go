package handler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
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
	const setup = `
 const picker=document.getElementById('task-thread-form-agent-select');
 await wait(()=>picker?._ovModelState && !picker.disabled);
 await picker._ovModelState.ready;
 const writes=[], original=window.fetch;
 window.fetch=async(url,opts)=>{
  const response=await original(url,opts);
  if(String(url).includes('/ui/preferences') && opts?.body && JSON.parse(opts.body).task_model)writes.push(response.status);
  return response;
 };
 const select=async value=>{
  window._setChatCustomSelectValue(picker,value);
  picker.dispatchEvent(new CustomEvent('chat-select-change',{bubbles:true,detail:{value}}));
  await picker._ovModelState.ready;
  await wait(()=>writes.length);
  assert(writes.every(status=>status<300),'preference failed '+writes);
 };
 `
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", setup+`
 await select('`+a.ID+`');
 picker.click();
 const slider=document.querySelector('#conversation-model-picker input[type=range]');
 slider.value=2;
 slider.dispatchEvent(new Event('input'));
 slider.dispatchEvent(new Event('change'));
 await wait(()=>writes.length===2);
 document.querySelector('.ov-mp-fast-toggle').click();
 await wait(()=>writes.length===3);
 `)
	path := "/tasks/new?project_id=default"
	require.Contains(t, htmxGet(e, path).Body.String(), `data-task-model="`+a.ID+`" data-task-effort="high" data-task-tier="priority"`)
	runTaskModelScenario(t, e, path, setup+`
 assert(picker.dataset.currentValue==='`+a.ID+`','new task did not inherit selection');
 assert(picker.form.elements.reasoning_effort.value==='high' && picker.form.elements.service_tier.value==='priority','missing effort or fast mode');
 const draftKey='openvibely.new-task-composer.default';
 const message=document.getElementById('task-message-input');
 message.value='Draft';
 message.dispatchEvent(new Event('input',{bubbles:true}));
 const saved=sessionStorage.getItem(draftKey);
 await select('default');
 sessionStorage.setItem(draftKey,saved);
 document.body.dispatchEvent(new Event('htmx:historyRestore'));
 assert(picker.dataset.currentValue==='`+a.ID+`','draft lost model');
 assert(picker.form.elements.reasoning_effort.value==='high' && picker.form.elements.service_tier.value==='priority','draft lost settings');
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
