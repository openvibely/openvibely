package pages

import (
	"net/http"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserComponent_NewTaskComposerStableLayout(t *testing.T) {
	project := models.Project{ID: "layout-project", Name: "Layout"}
	task := &models.Task{ID: "existing", ProjectID: project.ID, Title: "Existing", Status: models.StatusCompleted}
	thread := components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30)
	loader, err := conversationLoader()
	if err != nil {
		t.Fatal(err)
	}
	// The replacement inspector registers itself with the production navigation controller.
	content := templ.Join(templ.Raw(loader), templ.Raw(`<div hidden>`), layout.TaskListHeaderControls(project.ID), layout.TaskListPanel(project.ID), templ.Raw(`</div>`), templ.Raw(`<main id="main-content" class="h-full overflow-hidden" style="max-width:960px"><div id="task-detail-content" data-task-id="existing" data-project-id="layout-project" class="h-full flex flex-col"><div id="task-workspaces" class="task-workspaces"><div id="tab-chat" class="task-tab-panel flex-1 flex flex-col min-h-0"><div id="thread-content" class="flex-1 flex flex-col min-h-0" data-task-id="existing">`), thread, templ.Raw(`</div></div></div></div></main>`))
	page := fragmentDocument(t, content, "panel-scroll.js", "retry.js", "live-transport.js", "thread-snapshots.js", "task-workspaces.js", "chat-input-requests.js", "chat-virtual-list.js", "thread-empty-stage.js", "model-provider-icons.js")
	server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html")
		switch r.URL.Path {
		case "/tasks/existing":
			w.Write(page)
		case "/tasks/new":
			// Picker requests must not insert another New Task page into the form.
			if r.URL.Query().Has("model_options") || r.URL.Query().Has("agent_options") {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if err := NewTaskContent(&project, nil, nil).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runFragmentCDP(t, chatNavigationChromePath(t), server.URL+"/tasks/existing", "new-task-layout", func(b *composerFocusCDP) {
		b.waitFor("existing task composer", `String(!!document.getElementById('task-message-input'))`, "true")
		b.evaluate(`document.documentElement.setAttribute('data-shell-frame', '');
   window.composerGap = () => document.getElementById('tab-chat').getBoundingClientRect().bottom -
    document.getElementById('task-thread-form').getBoundingClientRect().bottom;
   window.threadGap = composerGap();
   'measured'`)
		// Expose the intermediate HTMX layout that is visible on a slower machine.
		b.call("Emulation.setCPUThrottlingRate", map[string]any{"rate": 4}, nil)
		b.evaluate(`
   htmx.config.defaultSettleDelay = 1000;
   window.composerFrames = [];
   window.composerSamplingDone = false;
   // Start the sampling window when the new form appears, after navigation.
   var until;
   function sampleComposer() {
    var root = document.getElementById('task-detail-content');
    var form = document.getElementById('task-thread-form');
    if (form && root.dataset.taskId === '' && form.getBoundingClientRect().height > 0) {
     until ??= performance.now() + 4000;
     composerFrames.push({top: form.getBoundingClientRect().top,
      classes: document.getElementById('task-thread-messages').className});
    }
    if (!until || performance.now() < until) requestAnimationFrame(sampleComposer);
    else composerSamplingDone = true;
   }
   htmx.ajax('GET', '/tasks/new', {target: '#main-content', swap: 'innerHTML'});
   requestAnimationFrame(sampleComposer);
   'started'
  `)
		b.waitFor("composer sampled through swap and settle", `String(window.composerSamplingDone)`, "true")
		b.waitFor("intermediate and settled layouts observed", `String(composerFrames.some(f=>f.classes.includes('h-full')) && composerFrames.some(f=>f.classes.includes('flex-1')))`, "true")
		result := b.evaluate(`String(Math.max(...composerFrames.map(f=>f.top)) - Math.min(...composerFrames.map(f=>f.top)) <= 1)`)
		if result != "true" {
			t.Fatalf("New Task composer moved during navigation: %s", b.evaluate(`JSON.stringify(composerFrames.filter((f,i,a)=>i===0||f.top!==a[i-1].top))`))
		}
		if gap := b.evaluate(`String(Math.round(document.getElementById('task-detail-content').getBoundingClientRect().bottom - document.getElementById('task-workspaces').getBoundingClientRect().bottom))`); gap != "0" {
			t.Fatalf("New Task workspace leaves %s px unused below the composer layout", gap)
		}
		b.waitFor("visible new task input", `String(document.getElementById('task-message-input').checkVisibility())`, "true")
		// Pause at the first send before the server replaces New Task with the thread.
		b.evaluate(`var draftForm = document.getElementById('task-thread-form');
   htmx.trigger(draftForm, 'htmx:beforeRequest', {elt: draftForm}); 'sending'`)
		b.waitFor("task options hidden", `getComputedStyle(document.querySelector('[data-new-task-options]')).display`, "none")
		if delta := b.evaluate(`String(Math.round(threadGap - composerGap()))`); delta != "0" {
			t.Fatalf("pending composer bottom differs from thread by %s px", delta)
		}
	})
}
