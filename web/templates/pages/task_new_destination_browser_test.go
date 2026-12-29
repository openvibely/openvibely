package pages

import (
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/remoteid"
	"github.com/openvibely/openvibely/web/static"
	templateui "github.com/openvibely/openvibely/web/templates"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_NewTaskAllProjectsDestinations(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projects := []models.Project{{ID: "local", Name: "openvibely"}, {ID: remoteid.ID("0123456789abcdef", "one"), Name: "openvibely"}, {ID: remoteid.ID("fedcba9876543210", "two"), Name: "openvibely"}, {ID: "other", Name: "Other project"}}
	var omitLocalModel, preferRemote atomic.Bool
	server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/tasks/new" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Query().Get("agent_options") != "" {
			fmt.Fprint(w, `[]`)
			return
		}
		if r.URL.Query().Get("model_options") != "" {
			id := "local-model"
			if server, remote := remoteid.ServerOf(r.URL.Query().Get("project_id")); remote {
				id = remoteid.ID(server, "model")
			}
			choices := []models.LLMConfig{{ID: id, Name: "Server model", Provider: models.ProviderTest, Model: "test", ProviderConnectionID: id + "-connection", DiscoveryVisible: true}}
			if id == "local-model" && omitLocalModel.Load() {
				choices = nil
			}
			if err := components.ComposerModelOptions(choices, "").Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), projects), true)
		ctx = templateui.WithServerDisplay(ctx, func(id string) templateui.ServerDisplay {
			if id == "0123456789abcdef" {
				return templateui.ServerDisplay{Name: "Server one", Icon: layout.ServerIcon("", "server")}
			}
			return templateui.ServerDisplay{Name: "Server two", Icon: layout.ServerIcon("", "server")}
		})
		ctx = layout.WithSharedProjects(ctx, []layout.SharedProject{{ID: "__repo_test", Name: "openvibely", Members: []layout.SharedMember{{ID: projects[0].ID}, {ID: projects[1].ID}, {ID: projects[2].ID}}}})
		if preferRemote.Load() {
			ctx = components.WithTaskServerPreference(ctx, "0123456789abcdef", "Server one")
		}
		project := models.AllProjectsOption()
		if err := NewTask(projects, &project, nil, nil).Render(ctx, w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id="+models.AllProjectsID, "all-project-destinations", func(b *composerFocusCDP) {
		// Startup can enable the picker before the destination catalog starts a
		// second model request. Settle both requests before interacting or reloading.
		// An unavailable saved model keeps Send pending but enables a new choice.
		waitForCatalog := func() {
			b.waitFor("destination and model catalogs settled", `String((()=>{const f=document.getElementById('task-thread-form');return f?.dataset.destinationCatalogPending==='false' && !f.querySelector('#task-thread-form-agent-select').disabled && (f.dataset.destinationModelsPending!=='true' || f.dataset.destinationModelChoiceRequired==='true')})())`, "true")
		}
		b.waitFor("ready", `document.readyState`, "complete")
		waitForCatalog()
		b.waitFor("default Local enables models without selecting a project", `String(!document.getElementById('task-thread-form-agent-select').disabled && !!document.querySelector('#task-thread-form-agent-select + ul li[data-value="local-model"]') && document.getElementById('new-task-project').value==='')`, "true")
		b.evaluate(`window.modelFavoriteURLs=[];const modelFetch=window.fetch;window.fetch=function(url,options){if(String(url).startsWith('/ui/model-favorites'))window.modelFavoriteURLs.push(String(url));return modelFetch.apply(this,arguments)}; 'tracking'`)
		b.waitFor("destination arrows match model spacing", `String((()=>{const model=document.querySelector('.chat-model-select');const gap=el=>el.querySelector('svg').getBoundingClientRect().left-el.querySelector('.chat-custom-select-label').getBoundingClientRect().right;return [...document.querySelectorAll('[data-composer-server],.chat-project-select')].every(el=>Math.abs(gap(el)-gap(model))<1)})())`, "true")
		b.click("#task-thread-form-agent-select")
		b.typeText("Server model")
		b.waitFor("initial local model visible", `String(!!document.querySelector('[data-model="local-model"]'))`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape"}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape"}, nil)
		b.waitFor("initial model menu closed", `String(document.getElementById('conversation-model-picker').hidden)`, "true")
		b.click("[data-composer-server]")
		b.waitFor("one entry per server", `Array.from(document.querySelectorAll('[data-composer-destination-picker] button[data-value]')).map(el=>el.textContent.trim()).join('|')`, "Local|Server one|Server two")
		b.waitFor("full width server rows with trailing icons", `String([...document.querySelectorAll('[data-composer-destination-picker] button[data-value]')].every(row=>{const icon=row.querySelector('[data-server-icon]');const r=row.getBoundingClientRect(),p=row.parentElement.getBoundingClientRect();return Math.abs(r.width-p.width)<1&&(row.dataset.value==='local' ? !icon : icon?.querySelector('svg')&&icon.getBoundingClientRect().left>row.firstElementChild.getBoundingClientRect().right)}))`, "true")
		b.typeText("LOCAL")
		b.waitFor("server search", `Array.from(document.querySelectorAll('[data-composer-destination-picker] button[data-value]:not([hidden])')).map(el=>el.textContent.trim()).join('|')`, "Local")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter"}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Enter", "code": "Enter"}, nil)
		b.waitFor("server selection closes menu", `String(!document.querySelector('[data-composer-destination-picker] [popover]').matches(':popover-open'))`, "true")
		b.click("#task-thread-form-project-select")
		b.waitFor("local projects only", `Array.from(document.querySelectorAll('[data-composer-destination-picker] button[data-value]')).map(el=>el.dataset.value).join('|')`, "local|other")
		b.waitFor("project rows fill menu", `String([...document.querySelectorAll('[data-composer-destination-picker] button[data-value]')].every(row=>Math.abs(row.getBoundingClientRect().width-row.parentElement.getBoundingClientRect().width)<1))`, "true")
		b.waitFor("project search reset", `document.querySelector('[data-composer-destination-picker] input').value`, "")
		b.typeText("other")
		b.waitFor("project search", `Array.from(document.querySelectorAll('[data-composer-destination-picker] button[data-value]:not([hidden])')).map(el=>el.dataset.value).join('|')`, "other")
		verifyCatalogRefresh := func() {
			t.Helper()
			b.pressMenuKey("ArrowDown", 40)
			b.waitFor("focus filtered project", `String(document.activeElement.dataset.value)`, "other")
			b.evaluate(`window.oldChoice=document.activeElement;window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'refresh'`)
			b.waitFor("refresh retains project search and focus", `String(!oldChoice.isConnected && document.activeElement.dataset.value==='other' && document.activeElement.closest('.inspector-picker')?.querySelector('input').value==='other')`, "true")
			waitForCatalog()
		}
		verifyCatalogRefresh()
		b.pressMenuKey("Enter", 13)
		b.waitFor("local destination", `document.getElementById('new-task-project').value`, "other")
		b.evaluate(`document.querySelector('[data-detail-property="destination_project"]').click();'open'`)
		b.typeText("other")
		verifyCatalogRefresh()
		b.pressMenuKey("Escape", 27)
		b.evaluate(`window.saveTaskServer=(id,dest)=>window.rememberedServer=id+":"+dest;window.oldOptions=window.ovModelPicker.taskCatalogOptions;window.ovModelPicker.taskCatalogOptions=()=>new Promise((_,reject)=>window.rejectSwitchedModels=reject);'pause switched models'`)
		b.click("[data-composer-server]")
		b.click(`[data-composer-destination-picker] button[data-value="0123456789abcdef"]`)
		b.waitFor("manual server remembered", `window.rememberedServer`, ":0123456789abcdef")
		b.waitFor("old project cleared", `document.getElementById('new-task-project').value`, "")
		b.waitFor("switched models requested", `typeof window.rejectSwitchedModels`, "function")
		b.waitFor("switch blocks Send", `String(document.querySelector('#task-thread-form button[type="submit"]').disabled)`, "true")
		b.waitFor("switch blocks model picker", `String(document.getElementById('task-thread-form-agent-select').disabled)`, "true")
		b.waitFor("unknown selection shimmers without placeholder text", `String((()=>{const btn=document.getElementById('task-thread-form-agent-select'),label=btn.querySelector('.chat-custom-select-label');return btn.getAttribute('aria-busy')==='true' && !label.textContent && getComputedStyle(label).backgroundImage.includes('linear-gradient')})())`, "true")
		b.evaluate(`window.previousTheme=document.documentElement.dataset.theme;document.documentElement.dataset.theme='light';'light'`)
		b.waitFor("light theme shimmer", `getComputedStyle(document.querySelector('#task-thread-form-agent-select')).getPropertyValue('--shimmer-low').trim()`, "20%")
		b.evaluate(`document.documentElement.dataset.theme=window.previousTheme;'restored'`)
		b.call("Emulation.setEmulatedMedia", map[string]any{"features": []map[string]string{{"name": "prefers-reduced-motion", "value": "reduce"}}}, nil)
		b.waitFor("static placeholder under reduced motion", `getComputedStyle(document.querySelector('#task-thread-form-agent-select .chat-custom-select-label')).animationName`, "none")
		b.evaluate(`window.rejectSwitchedModels(new Error('offline'));'failed switch'`)
		b.waitFor("switch failure shown", `document.querySelector('#task-thread-form-agent-select .chat-custom-select-label').textContent`, "Retry loading models")
		b.waitFor("failed switch still blocks Send", `String(document.querySelector('#task-thread-form button[type="submit"]').disabled)`, "true")
		b.waitFor("old server models removed", `String(!!document.querySelector('#task-thread-form-agent-select + ul li[data-value="local-model"]'))`, "false")
		b.evaluate(`window.ovModelPicker.taskCatalogOptions=window.oldOptions;window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'retry switched models'`)

		b.waitFor("server enables model before project", `String(!document.getElementById('task-thread-form-agent-select').disabled && !!document.querySelector('#task-thread-form-agent-select + ul li[data-value="r-0123456789abcdef-model"]'))`, "true")
		b.click("#task-thread-form-agent-select")
		b.typeText("Server model")
		b.waitFor("remote model menu ready", `String(!!document.querySelector('[data-model="r-0123456789abcdef-model"]'))`, "true")
		b.waitFor("local model removed from remote menu", `String(!!document.querySelector('#conversation-model-picker [data-model="local-model"]'))`, "false")
		b.evaluate(`const saveModel=window.saveTaskModel;window.saveTaskModel=async(cmd,...rest)=>{
          await saveModel(cmd,...rest);
          window.savedRemoteChoice=cmd.server_id+':'+cmd.model_save.agent_id;
        };'watch remote save'`)
		b.click(`[data-model="r-0123456789abcdef-model"]`)
		b.waitFor("remote choice saved before switching servers", `window.savedRemoteChoice || ""`, "0123456789abcdef:r-0123456789abcdef-model")
		b.waitFor("favorites belong to selected remote before project", `String(window.modelFavoriteURLs.some(url=>url.includes('project_id=r-0123456789abcdef-one')))`, "true")
		b.waitFor("model chosen without project", `document.getElementById('task-thread-form-agent-id').value+':'+document.getElementById('new-task-project').value`, "r-0123456789abcdef-model:")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape"}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape"}, nil)
		b.waitFor("remote model menu closes with Escape", `String(document.getElementById('conversation-model-picker').hidden)`, "true")
		b.waitFor("server change leaves project menu closed", `document.getElementById('task-thread-form-project-select').getAttribute('aria-expanded')`, "false")
		b.click("#task-thread-form-project-select")
		b.waitFor("remote projects only", `Array.from(document.querySelectorAll('[data-composer-destination-picker] button[data-value]')).map(el=>el.dataset.value).join('|')`, projects[1].ID)
		b.waitFor("project list omits redundant server icons", `String(document.querySelectorAll('[data-composer-destination-picker] [data-server-icon]').length===0)`, "true")
		b.click(`[data-composer-destination-picker] button[data-value="r-0123456789abcdef-one"]`)
		b.waitFor("remote destination", `document.getElementById('new-task-project').value`, projects[1].ID)
		b.waitFor("project preserves server model", `String(!document.getElementById('task-thread-form-agent-select').disabled)+':'+document.getElementById('task-thread-form-agent-id').value`, "true:r-0123456789abcdef-model")
		b.waitFor("server label", `document.querySelector('[data-composer-server] .chat-custom-select-label').textContent.trim()`, "Server one")
		b.waitFor("project label", `document.querySelector('#task-thread-form-project-select .chat-custom-select-label').textContent.trim()`, "openvibely")
		b.click("[data-composer-server]")
		b.click(`[data-composer-destination-picker] button[data-value="local"]`)
		b.waitFor("different server resets unavailable model", `String(!document.getElementById('task-thread-form-agent-select').disabled)+':'+document.getElementById('task-thread-form-agent-id').value+':'+document.getElementById('new-task-project').value`, "true:local-model:")
		b.waitFor("server comes first", `String(!!(document.querySelector('[data-composer-server]').compareDocumentPosition(document.querySelector('#task-thread-form-project-select')) & Node.DOCUMENT_POSITION_FOLLOWING))`, "true")
		b.click("#task-thread-form-agent-select")
		b.typeText("Server model")
		b.waitFor("local model visible", `String(!!document.querySelector('[data-model="local-model"]'))`, "true")
		b.click(`[data-model="local-model"]`)
		b.evaluate(`window.ovModelPicker.close(false); 'closed'`)
		b.waitFor("local model draft saved", `JSON.parse(sessionStorage.getItem('openvibely.new-task-composer.__all_projects__')).model`, "local-model")
		b.evaluate(`localStorage.removeItem("ov.composer.destination.__all_projects__"); "cleared old destination"`)
		preferRemote.Store(true)
		b.reload()
		waitForCatalog()
		b.waitFor("draft server wins over newer preference", `document.querySelector('[data-composer-server]').dataset.currentValue`, "local")
		preferRemote.Store(false)
		b.waitFor("models loaded after reload", `String(!document.getElementById('task-thread-form-agent-select').disabled && !!document.querySelector('#task-thread-form-agent-select + ul li[data-value="local-model"]'))`, "true")
		b.waitFor("restore model without project", `document.getElementById('task-thread-form-agent-id').value`, "local-model")
		omitLocalModel.Store(true)
		b.reload()
		waitForCatalog()
		b.waitFor("missing saved model requires a choice", `String(document.getElementById('task-thread-form')?.dataset.destinationModelChoiceRequired==='true')`, "true")
		b.waitFor("saved model retained", `document.getElementById('task-thread-form-agent-id').value`, "local-model")
		b.waitFor("missing model blocks Send", `String(document.querySelector('#task-thread-form button[type="submit"]').disabled)`, "true")
		b.waitFor("replacement picker enabled", `String(document.getElementById('task-thread-form-agent-select').disabled)`, "false")
		omitLocalModel.Store(false)
		b.click("#task-thread-form-agent-select")
		b.click(`#conversation-model-picker [data-model="auto"]`)
		b.waitFor("explicit Auto choice releases Send", `String(document.querySelector('#task-thread-form button[type="submit"]').disabled)`, "false")
		b.waitFor("Auto saved", `JSON.parse(sessionStorage.getItem('openvibely.new-task-composer.__all_projects__')).model`, "auto")
		b.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `document.addEventListener('openvibely:task-catalog',function hold(e){if(e.detail.server)return;document.removeEventListener('openvibely:task-catalog',hold);const original=window.watchTaskCatalog;const gate=new Promise(resolve=>window.releaseSavedModels=resolve);window.watchTaskCatalog=async request=>{const result=await original(request);if(request.server==='local')await gate;return result}},true);`}, nil)
		b.reload()
		b.waitFor("initial catalog delayed", `typeof window.releaseSavedModels`, "function")
		b.click("[data-composer-server]")
		b.click(`[data-composer-destination-picker] button[data-value="0123456789abcdef"]`)
		b.waitFor("server choice supersedes saved Auto", `String(!document.getElementById('task-thread-form-agent-select').disabled)+':'+document.getElementById('task-thread-form-agent-id').value`, "true:r-0123456789abcdef-model")
		b.evaluateAwait(`(async()=>{window.releaseSavedModels();await new Promise(resolve=>setTimeout(resolve,100));return 'released'})()`)
		b.waitFor("old response cannot restore saved Auto", `document.getElementById('task-thread-form-agent-id').value`, "r-0123456789abcdef-model")

	})
}

func TestBrowserFunctional_AllProjectsDefaultServer(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, tc := range []struct {
		name      string
		local     bool
		remotes   int
		want      string
		preferred string
	}{
		{"local enabled", true, 2, "local", ""},
		{"remembered remote", true, 2, "0123456789abcdef", "0123456789abcdef"},
		{"remembered remote offline", true, 1, "local", "fedcba9876543210"},
		{"one remote with several projects", false, 1, "0123456789abcdef", ""},
		{"multiple remotes", false, 2, "", ""},
		{"no destinations", false, 0, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			projects := []models.Project{{ID: "local-project", Name: "Local project"}}
			if tc.remotes > 0 {
				projects = append(projects, models.Project{ID: remoteid.ID("0123456789abcdef", "one"), Name: "One"}, models.Project{ID: remoteid.ID("0123456789abcdef", "two"), Name: "Two"})
			}
			if tc.remotes > 1 {
				projects = append(projects, models.Project{ID: remoteid.ID("fedcba9876543210", "three"), Name: "Three"})
			}
			server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path != "/tasks/new" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.URL.Query().Get("model_options") == "1" {
					if err := components.ComposerModelOptions(nil, "").Render(r.Context(), w); err != nil {
						t.Error(err)
					}
					return
				}
				if r.URL.Query().Get("agent_options") == "1" {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprint(w, `[]`)
					return
				}
				ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), projects), tc.local)
				ctx = components.WithTaskServerPreference(ctx, tc.preferred, "Cloud")
				all := models.AllProjectsOption()
				view := NewTask(projects, &all, nil, nil)
				if r.Header.Get("HX-Request") == "true" {
					view = NewTaskContent(&all, nil, nil)
				}
				if err := view.Render(ctx, w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id="+models.AllProjectsID, "default-server", func(b *composerFocusCDP) {
				b.waitFor("ready", `document.readyState`, "complete")
				b.waitFor("default server", `document.querySelector('[data-composer-server]').dataset.currentValue || ''`, tc.want)
				b.waitFor("destination catalog settled", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
				b.waitFor("project requires selection", `document.getElementById('new-task-project').value`, "")
			})
		})
	}
}

func TestBrowserFunctional_AllProjectsServerAvailability(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, remotes := range []int{1, 2} {
		t.Run(fmt.Sprint(remotes), func(t *testing.T) {
			projects := []models.Project{{ID: "local-project", Name: "Local project"}, {ID: remoteid.ID("0123456789abcdef", "one"), Name: "One"}}
			if remotes == 2 {
				projects = append(projects, models.Project{ID: remoteid.ID("fedcba9876543210", "two"), Name: "Two"})
			}
			server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path != "/tasks/new" || r.URL.Query().Get("model_options") != "" || r.URL.Query().Get("agent_options") != "" {
					w.WriteHeader(204)
					return
				}
				ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), projects), true)
				all := models.AllProjectsOption()
				if err := NewTask(projects, &all, nil, nil).Render(ctx, w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id="+models.AllProjectsID, "server-availability", func(b *composerFocusCDP) {
				b.waitFor("ready", `document.readyState`, "complete")
				b.waitFor("initial catalog", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
				b.waitFor("Local default", `document.querySelector('[data-composer-server]').dataset.currentValue`, "local")
				b.evaluate(`var originalFetch=window.fetch;window.fetch=async function(url,opts){var response=await originalFetch(url,opts);if(String(url).startsWith('/tasks/new?project_id=')){var doc=new DOMParser().parseFromString(await response.text(),'text/html');doc.querySelector('[data-project-input]').dataset.localEnabled='false';doc.querySelectorAll('li[data-destination-server="local"], [data-composer-server] + ul li[data-value="local"]').forEach(el=>el.remove());return new Response(doc.documentElement.outerHTML,{status:200});}return response;};window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'disabled'`)
				want := "0123456789abcdef"
				if remotes == 2 {
					want = ""
				}
				b.waitFor("server recovered", `document.querySelector('[data-composer-server]').dataset.currentValue`, want)
				b.waitFor("project stays unselected", `document.getElementById('new-task-project').value`, "")
				if remotes == 1 {
					b.click("#task-thread-form-project-select")
					b.waitFor("remote projects available", `Array.from(document.querySelectorAll('[data-composer-destination-picker] button[data-value]')).map(el=>el.dataset.value).join('|')`, projects[1].ID)
				}
			})
		})
	}
}

func TestBrowserFunctional_ProjectTabServerAvailability(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, tc := range []struct {
		name       string
		remotes    int
		remembered bool
	}{{"one", 1, false}, {"two", 2, false}, {"remembered", 2, true}} {
		remotes := tc.remotes
		t.Run(tc.name, func(t *testing.T) {
			projects := []models.Project{{ID: "local-project", Name: "Local project"}, {ID: remoteid.ID("0123456789abcdef", "one"), Name: "One"}}
			if remotes == 2 {
				projects = append(projects, models.Project{ID: remoteid.ID("fedcba9876543210", "two"), Name: "Two"})
			}
			server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path != "/tasks/new" || r.URL.Query().Get("model_options") != "" || r.URL.Query().Get("agent_options") != "" {
					w.WriteHeader(204)
					return
				}
				ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), projects), true)
				if tc.remembered {
					ctx = components.WithTaskServerPreference(ctx, "0123456789abcdef", "Cloud")
				}
				all := models.Project{ID: "__repo_1234567890abcdef", Name: "Project"}
				if err := NewTask(projects, &all, nil, nil).Render(ctx, w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id=__repo_1234567890abcdef", "server-availability", func(b *composerFocusCDP) {
				b.waitFor("ready", `document.readyState`, "complete")
				b.waitFor("initial catalog", `document.getElementById('task-thread-form').dataset.destinationCatalogPending`, "false")
				if tc.remembered {
					b.waitFor("preferred server copy", `document.getElementById("new-task-project").value`, projects[1].ID)
					return
				}
				b.waitFor("Local default", `document.getElementById("new-task-project").value`, "local-project")
				b.evaluate(`var originalFetch=window.fetch;window.fetch=async function(url,opts){var response=await originalFetch(url,opts);if(String(url).startsWith('/tasks/new?project_id=')){var doc=new DOMParser().parseFromString(await response.text(),'text/html');doc.querySelector('[data-project-input]').dataset.localEnabled='false';doc.querySelectorAll('li[data-destination-server="local"], [data-composer-server] + ul li[data-value="local"]').forEach(el=>el.remove());return new Response(doc.documentElement.outerHTML,{status:200});}return response;};window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'disabled'`)
				want := ""
				if remotes == 1 {
					want = projects[1].ID
				}
				b.waitFor("project server recovered", `document.getElementById('new-task-project').value`, want)
				b.waitFor("destination available", `document.getElementById('task-thread-form').dataset.destinationOffline`, "false")

			})
		})
	}
}

func TestBrowserFunctional_AllProjectsHidesSoleServer(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, local := range []bool{true, false} {
		name := "Local"
		serverID := "local"
		projectID := "local-one"
		otherProjectID := "local-two"
		if !local {
			name = "Remote"
			serverID = "0123456789abcdef"
			projectID = remoteid.ID(serverID, "one")
			otherProjectID = remoteid.ID(serverID, "two")
		}
		t.Run(name, func(t *testing.T) {
			var multiple atomic.Bool
			server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path != "/tasks/new" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.URL.Query().Get("model_options") != "" {
					fmt.Fprint(w, `<li data-value="auto">Auto</li><li data-value="default">Default</li>`)
					return
				}
				if r.URL.Query().Get("agent_options") != "" {
					fmt.Fprint(w, `[]`)
					return
				}
				projects := []models.Project{{ID: projectID, Name: "One"}, {ID: otherProjectID, Name: "Two"}}
				if multiple.Load() {
					projects = append(projects, models.Project{ID: remoteid.ID("fedcba9876543210", "three"), Name: "Three"})
				}
				ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), projects), local)
				project := models.AllProjectsOption()
				if err := NewTask(projects, &project, nil, nil).Render(ctx, w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id="+models.AllProjectsID, "sole-server-"+name, func(b *composerFocusCDP) {
				b.waitFor("catalog ready", `document.querySelector('#task-thread-form')?.dataset.destinationCatalogPending || ''`, "false")
				b.waitFor("sole server selected", `document.querySelector('[data-composer-server]').dataset.currentValue`, serverID)
				b.waitFor("server picker hidden", `String(document.querySelector('[data-composer-server]').getClientRects().length === 0)`, "true")
				b.waitFor("project choice still visible", `String(document.querySelector('#task-thread-form-project-select').getClientRects().length > 0)`, "true")
				b.waitFor("model picker enabled", `String(!document.querySelector('#task-thread-form-agent-select').disabled)`, "true")
				b.waitFor("project not chosen automatically", `document.getElementById('new-task-project').value`, "")
				b.click("#task-thread-form-project-select")
				b.waitFor("both projects selectable", `String(document.querySelectorAll('[data-composer-destination-picker] button[data-value]').length)`, "2")
				b.click(fmt.Sprintf(`[data-composer-destination-picker] button[data-value="%s"]`, projectID))
				b.waitFor("project selected", `document.getElementById('new-task-project').value`, projectID)
				multiple.Store(true)
				b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'updated'`)
				b.waitFor("second server reveals picker", `String(document.querySelector('[data-composer-server]').getClientRects().length > 0)`, "true")
				multiple.Store(false)
				b.evaluate(`window.dispatchEvent(new Event('openvibely-project-catalog-updated'));'updated'`)
				b.waitFor("sole server hidden again", `String(document.querySelector('[data-composer-server]').getClientRects().length === 0)`, "true")
				b.waitFor("project preserved", `document.getElementById('new-task-project').value`, projectID)
			})
		})
	}
}

func TestBrowserFunctional_NewTaskRemoteStartupRejectsLocalModels(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	projects := []models.Project{{ID: remoteid.ID("0123456789abcdef", "one"), Name: "Remote project"}}
	localModels := []models.LLMConfig{{ID: "local-model", Name: "Local model", Provider: models.ProviderTest, Model: "test"}}
	var available atomic.Bool
	server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/tasks/new" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Query().Get("model_options") == "1" {
			if !available.Load() {
				http.Error(w, "Unavailable", http.StatusServiceUnavailable)
				return
			}
			fmt.Fprint(w, `<li data-value="auto">Auto</li><li data-value="default" data-picker-effective-id="remote-model">Default</li><li data-value="remote-model">Remote model</li>`)
			return
		}
		if r.URL.Query().Get("agent_options") == "1" {
			fmt.Fprint(w, "[]")
			return
		}
		ctx := templateui.WithLocalComposerEnabled(templateui.WithProjectNames(r.Context(), projects), false)
		all := models.AllProjectsOption()
		if err := NewTask(projects, &all, localModels, nil).Render(ctx, w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id="+models.AllProjectsID, "remote-startup-models", func(b *composerFocusCDP) {
		b.waitFor("ready", `document.readyState`, "complete")
		b.waitFor("remote auto-selected", `document.querySelector('[data-composer-server]').dataset.currentValue`, "0123456789abcdef")
		b.waitFor("failed remote load", `document.querySelector('#task-thread-form-agent-select .chat-custom-select-label').textContent`, "Retry loading models")
		b.waitFor("local models removed", `String(!document.querySelector('#task-thread-form-agent-select').parentElement.querySelector('li[data-value="local-model"]'))`, "true")
		b.waitFor("retry available", `String(document.getElementById('task-thread-form-agent-select').disabled)`, "false")
		b.waitFor("send blocked", `String(document.querySelector('#task-thread-form [id$="-primary-action"] button[type="submit"]').disabled)`, "true")
		available.Store(true)
		b.click("#task-thread-form-agent-select")
		b.waitFor("remote models loaded", `String(!!document.querySelector('#task-thread-form-agent-select').parentElement.querySelector('li[data-value="remote-model"]'))`, "true")
		b.waitFor("picker recovered", `String(document.getElementById('task-thread-form-agent-select').disabled)`, "false")
	})
}
