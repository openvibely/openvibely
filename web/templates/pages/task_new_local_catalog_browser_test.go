package pages

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_NewTaskLocalCatalogTabMapping(t *testing.T) {
	testNewTaskLocalCatalog(t, false)
}

func TestBrowserFunctional_NewTaskModelsRecoverWithUnchangedDestination(t *testing.T) {
	testNewTaskLocalCatalog(t, true)
}

func testNewTaskLocalCatalog(t *testing.T, initiallyEmpty bool) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "local-docs", Name: "openvibely-docs"}
	agents := []models.LLMConfig{{ID: "local-model", Name: "Local model", Provider: models.ProviderOpenAI, Model: "gpt-5.5", ReasoningEffort: "medium"}}
	for i := 0; i < 30; i++ {
		agents = append(agents, models.LLMConfig{ID: fmt.Sprintf("extra-%d", i), Name: fmt.Sprintf("Local model %02d", i), Provider: models.ProviderTest, Model: "test"})
	}
	var refreshed, discovered atomic.Bool
	var sends atomic.Int32
	var catalogReady atomic.Bool
	catalogReady.Store(!initiallyEmpty)
	server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/tasks" && r.Method == http.MethodPost {
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			if got := r.FormValue("destination_project"); got != project.ID {
				t.Errorf("destination = %q, want %q", got, project.ID)
			}
			if got := r.FormValue("agent_id"); got != "local-model" {
				t.Errorf("model = %q", got)
			}
			if got := r.FormValue("message"); got != "Test local task" {
				t.Errorf("message = %q", got)
			}
			sends.Add(1)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path != "/tasks/new" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Query().Get("agent_options") != "" {
			fmt.Fprint(w, "[]")
			return
		}
		availableModels := agents
		if !catalogReady.Load() {
			availableModels = nil
		}
		if r.URL.Query().Get("model_options") != "" {
			if refreshed.Load() && len(availableModels) > 0 {
				availableModels = append([]models.LLMConfig(nil), availableModels...)
				availableModels[0].Model = "gpt-5.6-terra"
			}
			if discovered.Load() {
				availableModels = append([]models.LLMConfig{{ID: "discovered", Name: "New model", Provider: models.ProviderOpenAI, Model: "gpt-6.3-astra"}}, availableModels...)
			}
			if err := components.ComposerModelOptions(availableModels, "").Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), []models.Project{project}), true)
		ctx = layout.WithSharedProjects(ctx, []layout.SharedProject{{ID: "__repo_1234567890abcdef", Name: project.Name, Members: []layout.SharedMember{{ID: project.ID}}}})
		if err := NewTask([]models.Project{project}, &project, availableModels, nil).Render(ctx, w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id="+project.ID, "local-catalog", func(b *composerFocusCDP) {
		b.waitFor("ready", `document.readyState`, "complete")
		if gap := b.evaluate(`String(Math.round(document.getElementById('task-detail-content').getBoundingClientRect().bottom - document.getElementById('task-workspaces').getBoundingClientRect().bottom))`); gap != "0" {
			t.Fatalf("New Task workspace leaves %s px unused below the composer layout", gap)
		}
		b.waitFor("initial catalog", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
		b.waitFor("local destination", `document.getElementById('new-task-project').value`, project.ID)
		b.waitFor("initial model request finished", `String(document.getElementById('task-thread-form-agent-select').disabled)`, "false")
		if initiallyEmpty {
			b.waitFor("startup models absent", `String(!!document.querySelector('#task-thread-form-agent-select').parentElement.querySelector('li[data-value="local-model"]'))`, "false")
		}
		catalogReady.Store(true)
		if initiallyEmpty {
			// Reconnect must resubscribe without a destination change.
			server.socket.Load().CloseNow()
			b.waitFor("catalog after reconnect", `String(!!document.querySelector('#task-thread-form-agent-select + ul li[data-value="local-model"]'))`, "true")
		}
		b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'updated'`)
		b.waitFor("catalog refreshed", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
		b.waitFor("local destination retained after tab mapping", `document.getElementById('new-task-project').value`, project.ID)
		b.waitFor("model picker enabled", `String(document.getElementById('task-thread-form-agent-select').disabled)`, "false")
		b.click("#task-thread-form-agent-select")
		b.typeText("Local model")
		b.waitFor("local model selectable", `String(!!document.querySelector('[data-model="local-model"]'))`, "true")
		b.click(`[data-model="local-model"]`)
		b.waitFor("local model selected", `document.getElementById('task-thread-form-agent-id').value`, "local-model")
		b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'updated'`)
		b.waitFor("selected catalog refreshed", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
		b.waitFor("selected models refreshed", `document.getElementById('task-thread-form').dataset.destinationModelsPending`, "false")
		b.waitFor("selected model preserved", `document.getElementById('task-thread-form-agent-id').value`, "local-model")
		// Configure a follow-up, then exercise the real background-refresh path.
		b.evaluate(`window.ovModelPicker.close(false);var chain=document.querySelector('#task-chain-panel [data-chain-form]');chain.elements.chain_enabled.value='true';chain.elements.chain_child_agent_id.value='local-model';chain.elements.chain_child_model.value='custom-model';chain.requestSubmit();'configured'`)
		checkChain := func(label, model, override string) {
			b.waitFor(label+" model", `document.querySelector('[data-chain-draft="chain_child_agent_id"]').value`, model)
			b.waitFor(label+" override", `document.querySelector('[data-chain-draft="chain_child_model"]').value`, override)
		}
		checkChain("configured", "local-model", "custom-model")
		discovered.Store(true)
		if err := server.push.Load().(func() error)(); err != nil {
			t.Fatal(err)
		}
		b.waitFor("new model in detail picker", `String(!!document.querySelector('#task-property-picker [data-options="agent_id"] [data-value="discovered"]'))`, "true")
		b.waitFor("draft selection after discovery", `document.getElementById('task-thread-form-agent-id').value`, "local-model")
		checkChain("after discovery", "local-model", "custom-model")
		b.evaluate(`window.originalOptions=window.ovModelPicker.taskCatalogOptions;window.ovModelPicker.taskCatalogOptions=()=>new Promise((resolve,reject)=>window.rejectModelRefresh=reject);window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'refreshing'`)
		b.waitFor("model refresh in flight", `String(typeof window.rejectModelRefresh)`, "function")
		checkChain("while loading", "local-model", "custom-model")
		checkPicker := func(label, disabled string) {
			b.waitFor(label+" picker disabled", `String(document.getElementById('task-thread-form-agent-select').disabled)`, disabled)
			b.waitFor(label+" selection retained", `document.getElementById('task-thread-form-agent-id').value`, "local-model")
			b.waitFor(label+" options retained", `String(!!document.getElementById('task-thread-form-agent-select').parentElement.querySelector('li[data-value="local-model"]'))`, "true")
			b.waitFor(label+" Send disabled", `String(document.querySelector('#task-thread-form button[type="submit"]').disabled)`, disabled)
		}
		b.waitFor("background catalog complete", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
		checkPicker("while loading", "true")
		b.waitFor("known model label remains visible while busy", `document.querySelector('#task-thread-form-agent-select[aria-busy="true"]:not([data-picker-skeleton]) .chat-custom-select-label')?.textContent`, "gpt-5.5")
		b.evaluate(`window.rejectModelRefresh(new Error('temporary failure'));'failed'`)
		checkPicker("after failure", "false")
		checkChain("after failure", "local-model", "custom-model")
		b.evaluate(`document.getElementById('task-message-input').value='Test local task';'draft'`)
		refreshed.Store(true)
		b.evaluate(`window.ovModelPicker.taskCatalogOptions=async(...args)=>{await new Promise(resolve=>window.releaseModelRefresh=resolve);return window.originalOptions(...args)};document.dispatchEvent(new CustomEvent('openvibely:provider-models-updated'));'retry'`)
		b.waitFor("successful refresh held", `typeof window.releaseModelRefresh`, "function")
		checkPicker("while retrying", "true")
		b.waitFor("model menu closed during refresh", `String(document.getElementById('conversation-model-picker').hidden)`, "true")
		if err := server.push.Load().(func() error)(); err != nil {
			t.Fatal(err)
		}
		b.evaluate(`window.ovModelPicker.taskCatalogOptions=window.originalOptions;window.releaseModelRefresh();'released'`)
		checkPicker("after retry", "false")
		b.waitFor("provider update preserves draft", `document.getElementById('task-message-input').value`, "Test local task")
		b.waitFor("updated model label", `document.querySelector('#task-thread-form-agent-select .chat-custom-select-label').textContent`, "gpt-5.6-terra")
		b.click("#task-thread-form-agent-select")
		b.typeText("Local")
		b.waitFor("search has scrollable results", `String(document.querySelector('#conversation-model-picker .ov-mp-list').scrollHeight>document.querySelector('#conversation-model-picker .ov-mp-list').clientHeight)`, "true")
		b.evaluate(`var modelList=document.querySelector('#conversation-model-picker .ov-mp-list');modelList.scrollTop=120;window.modelScrollBefore=modelList.scrollTop;window.ovModelPicker.changed(document.getElementById('task-thread-form-agent-select'));'rerendered'`)
		b.waitFor("menu stays open", `String(!document.getElementById('conversation-model-picker').hidden)`, "true")
		b.waitFor("search retained", `document.querySelector('#conversation-model-picker input').value`, "Local")
		b.waitFor("search focus retained", `String(document.activeElement===document.querySelector('#conversation-model-picker input'))`, "true")
		b.waitFor("search scroll retained", `String(window.modelScrollBefore>0 && Math.abs(document.querySelector('#conversation-model-picker .ov-mp-list').scrollTop-window.modelScrollBefore)<1)`, "true")
		// Preference changes redraw the open menu without closing it.
		b.evaluate(`window.oldEffortSlider=document.querySelector('#conversation-model-picker input[type="range"]');window.effortBefore=window.oldEffortSlider.value;window.oldEffortSlider.focus();window.ovModelPicker.changed(document.getElementById('task-thread-form-agent-select'));'rerendered'`)
		b.waitFor("effort control rebuilt", `String(window.oldEffortSlider.isConnected)`, "false")
		b.waitFor("effort focus retained", `document.activeElement.getAttribute('aria-label') || ''`, "Reasoning effort")
		b.waitFor("effort value retained", `String(document.activeElement.value===window.effortBefore)`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowRight", "code": "ArrowRight", "windowsVirtualKeyCode": 39}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "ArrowRight", "code": "ArrowRight", "windowsVirtualKeyCode": 39}, nil)
		b.waitFor("arrow adjusts effort after refresh", `String(Number(document.querySelector('#conversation-model-picker input[type="range"]').value)>Number(window.effortBefore))`, "true")
		b.waitFor("effort remains focused after adjustment", `document.activeElement.getAttribute('aria-label') || ''`, "Reasoning effort")
		b.evaluate(`var effortPicker=document.getElementById('task-thread-form-agent-select');effortPicker.parentElement.querySelector('li[data-value="local-model"]').dataset.pickerFast='true';window.ovModelPicker.changed(effortPicker);document.querySelector('#conversation-model-picker .ov-mp-fast-toggle').focus();window.ovModelPicker.changed(effortPicker);'refresh fast control'`)
		b.waitFor("fast control focus retained", `String(document.activeElement.matches('.ov-mp-fast-toggle'))`, "true")
		b.evaluate(`document.querySelector('#conversation-model-picker input[type="range"]').focus();effortPicker.parentElement.querySelector('li[data-value="local-model"]').dataset.pickerEfforts='';window.ovModelPicker.changed(effortPicker);'effort unavailable'`)
		b.waitFor("missing effort control returns focus to search", `String(document.activeElement===document.querySelector('#conversation-model-picker input'))`, "true")
		// Redraw with keyboard focus on a model rather than in search.
		b.evaluate(`window.focusedModelBefore=document.querySelector('#conversation-model-picker [data-model="local-model"]');window.focusedModelBefore.focus({preventScroll:true});window.ovModelPicker.changed(effortPicker);'rerendered'`)
		// Retain the old node to prove the list was rebuilt before checking focus.
		b.waitFor("keyboard refresh rendered", `String(window.focusedModelBefore.isConnected)`, "false")
		b.waitFor("model keyboard focus retained", `document.activeElement.dataset.model`, "local-model")
		b.waitFor("keyboard refresh preserves scroll", `String(Math.abs(document.querySelector('#conversation-model-picker .ov-mp-list').scrollTop-window.modelScrollBefore)<1)`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowDown", "code": "ArrowDown"}, nil)
		b.waitFor("next arrow continues from focused model", `document.activeElement.dataset.model`, "extra-0")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowUp", "code": "ArrowUp"}, nil)
		b.waitFor("previous arrow returns to model", `document.activeElement.dataset.model`, "local-model")
		b.evaluate(`window.keyboardPickedModel='';document.getElementById('task-thread-form-agent-select').addEventListener('chat-select-change',event=>window.keyboardPickedModel=event.detail.value,{once:true});'track selection'`)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "text": "\r", "windowsVirtualKeyCode": 13}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13}, nil)
		b.waitFor("Enter selects focused model", `window.keyboardPickedModel`, "local-model")
		b.evaluate(`document.querySelector('#conversation-model-picker [data-model="extra-0"]').focus({preventScroll:true});var picker=document.getElementById('task-thread-form-agent-select');picker.parentElement.querySelector('li[data-value="extra-0"]').remove();window.ovModelPicker.changed(picker);'model removed'`)
		b.waitFor("removed focused model returns focus to search", `String(document.activeElement===document.querySelector('#conversation-model-picker input'))`, "true")

		b.evaluate(`window.fetch=window.originalModelFetch;window.ovModelPicker.close(false);'restored'`)
		b.waitFor("retry catalog complete", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
		b.waitFor("retry models complete", `document.getElementById('task-thread-form').dataset.destinationModelsPending`, "false")
		checkChain("after success", "local-model", "custom-model")
		// The chain listener must also preserve unsaved editor changes and reset
		// only when its model disappears or the destination server changes.
		b.evaluate(`chain.elements.chain_child_model.value='unsaved-override';document.getElementById('task-chain-panel').dispatchEvent(new CustomEvent('draft-destination-models',{detail:{preserve:true,loading:false,models:[{id:'local-model',name:'Local model'}]}}));'editor refreshed'`)
		b.waitFor("unsaved override retained", `chain.elements.chain_child_model.value`, "unsaved-override")
		checkChain("saved values unchanged", "local-model", "custom-model")
		b.evaluate(`document.getElementById('task-chain-panel').dispatchEvent(new CustomEvent('draft-destination-models',{detail:{preserve:true,loading:false,models:[]}}));'removed'`)
		checkChain("removed model reset", "", "")
		b.evaluate(`var panel=document.getElementById('task-chain-panel');panel.dispatchEvent(new CustomEvent('draft-destination-models',{detail:{preserve:true,loading:false,models:[{id:'local-model',name:'Local model'}]}}));chain.elements.chain_child_agent_id.value='local-model';chain.elements.chain_child_model.value='custom-model';chain.requestSubmit();panel.dispatchEvent(new CustomEvent('draft-destination-models',{detail:{preserve:false,loading:true,models:[]}}));'server changed'`)
		checkChain("different server reset", "", "")
		b.evaluate(`window.ovModelPicker.close(false);document.getElementById('task-message-input').value='Test local task';window.localSendFinished=false;document.getElementById('task-thread-form').addEventListener('htmx:afterRequest',function(e){if(e.detail.elt===this)window.localSendFinished=true});'ready'`)
		b.click(`#task-thread-form button[type="submit"]`)
		b.waitFor("send completes without destination prompt", `String(window.localSendFinished)`, "true")
		b.waitFor("destination menu stays closed", `document.getElementById('task-thread-form-project-select').getAttribute('aria-expanded')`, "false")
		if got := sends.Load(); got != 1 {
			t.Fatalf("submitted %d tasks, want 1", got)
		}
	})
}
