package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/update"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_SettingsNavigation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var workspaceRequests atomic.Int32
	var chatFailure atomic.Int32
	var failWorkspace atomic.Bool
	var failAppearance atomic.Bool
	var serverAttempts atomic.Int32
	var threadDeleted atomic.Bool
	var delayUpdateCheck atomic.Bool
	finishUpdateCheck := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		var content templ.Component
		switch r.URL.Path {
		case "/chat":
			if status := chatFailure.Swap(0); status != 0 {
				http.Error(w, "chat unavailable", int(status))
				return
			}
			content = ChatContent(nil, nil, r.URL.Query().Get("project_id"), nil, nil, nil, false, false, 30)
		case "/tasks/first-thread", "/tasks/second-thread":
			if threadDeleted.Load() {
				http.NotFound(w, r)
				return
			}
			content = templ.Raw(`<div id="task-thread-view" data-task-id="` + r.URL.Path[len("/tasks/"):] + `">Thread</div>`)
		case "/servers":
			if serverAttempts.Add(1) <= 2 {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			content = templ.Raw(`<div id="servers-container">Servers</div>`)
		case "/shortcuts":
			content = ShortcutsContent()
		case "/themes":
			if failAppearance.Swap(false) {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			content = ThemesContent(nil)
		case "/settings/account":
			content = AccountSettingsContent(models.Principal{Username: "alice"}, true)
		case "/providers", "/agents", "/skills", "/channels", "/organization":
			content = templ.Raw(`<div id="` + r.URL.Path[1:] + `-container">Configuration</div>`)
		case "/settings/server":
			content = ServerAdministrationContent("project", []models.ServerAccount{{UserID: "first", Username: "alice", IsServerAdmin: true, Usable: true}}, "first", true)
		case "/settings/updates":
			if r.Method == http.MethodPost {
				if r.FormValue("action") == "" {
					content = UpdateSettingsContent("project", update.CoordinatorSnapshot{AutomaticUpdates: r.FormValue("automatic_updates") == "true", AutomaticUpdatesSupported: true}, true, "")
					break
				}
				if r.FormValue("action") != "check" || r.FormValue("automatic_updates") != "" {
					t.Error("expected a standalone update check")
				}
				if delayUpdateCheck.Load() {
					select {
					case <-finishUpdateCheck:
						content = UpdateCheckResult(nil)
					case <-r.Context().Done():
						return
					}
				} else {
					content = UpdateCheckResult(&update.VerifiedRelease{Metadata: update.ReleaseMetadata{Version: "1.2.3"}})
				}
				break
			}
			content = UpdateSettingsContent("project", update.CoordinatorSnapshot{AutomaticUpdates: true, AutomaticUpdatesSupported: true}, false, "")
		case "/settings/computer":
			content = ComputerSettingsContent([]models.Project{{ID: "project", Name: "Project"}}, "project", models.ComputerSettings{Resources: models.DefaultComputerResources(), TimeZone: "UTC", IdleMinutes: 30}, true, false, "")
		case "/workers", "/settings/workers":
			content = WorkerSettingsContent(5, 1, 0, nil, nil)
		case "/tasks":
			workspaceRequests.Add(1)
			if failWorkspace.Load() {
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
			content = templ.Raw(`<div id="settings-workspace"><form id="draft" data-attachment-state-key="board"><textarea></textarea><input type="file"></form><a id="open-settings" href="/themes" hx-get="/themes" hx-target="#main-content" hx-push-url="true">Settings</a><div id="kanban-board" style="display:block;height:100px;overflow:auto"><div style="height:300px">
<div class="category-drop-zone" data-category="backlog" style="height:60px;overflow:auto"><div style="height:600px">Backlog</div></div>
<div class="task-drop-zone category-drop-zone" data-category="active" data-status="running" style="height:60px;overflow:auto"><div style="height:600px">Running</div></div>
<div class="task-drop-zone category-drop-zone" data-category="active" data-status="pending" style="height:60px;overflow:auto"><div style="height:600px">Queued</div></div>
</div></div></div>`)
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Header.Get("HX-Request") == "true" {
			// Navigating away can cancel an in-flight fragment response.
			if err := content.Render(r.Context(), w); err != nil && r.Context().Err() == nil {
				t.Error(err)
			}
			return
		}
		projects := []models.Project{{ID: "first", Name: "First"}, {ID: "second", Name: "Second"}}
		projectID := r.URL.Query().Get("project_id")
		if projectID == "" {
			projectID = "first"
		}
		if err := layout.Base("Settings", projects, projectID).Render(templ.WithChildren(models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, IsServerAdmin: true}), content), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id=first", "account-menu-project", func(b *composerFocusCDP) {
		b.waitFor("project selector ready", `String(document.readyState==='complete' && !!window.htmx)`, "true")
		b.evaluate(`const picker=document.getElementById('project-selector');picker.value='second';picker.dispatchEvent(new Event('change',{bubbles:true}));'switched'`)
		b.waitFor("second project", `String(location.search==="?project_id=second&ov_org=default" && !!document.getElementById("message-input") && !document.querySelector(".htmx-settling,.htmx-swapping"))`, "true")
		for _, path := range []string{"/settings/account", "/organization"} {
			b.evaluate(`document.querySelector('#sidebar-user-menu a[href^="` + path + `?"]').click();'opened'`)
			b.waitFor("avatar link to "+path, `location.pathname+location.search`, path+"?project_id=second&ov_org=default")
			b.waitFor("settings settled", `String(document.documentElement.classList.contains('appearance-settings') && !document.querySelector('.htmx-settling,.htmx-swapping'))`, "true")
			b.evaluate(`document.querySelector('[data-settings-back]').click();'back'`)
			b.waitFor("Back restores second project", `location.pathname+location.search`, "/chat?project_id=second&ov_org=default")
		}
	})
	for _, section := range []string{"layout", "chat"} {
		t.Run("retry-"+section, func(t *testing.T) {
			runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id=first", "settings-retry-"+section, func(b *composerFocusCDP) {
				b.waitFor("workspace ready", `String(document.readyState==='complete' && !!window.workspaceNavigation)`, "true")
				want := "/themes?project_id=first&ov_org=default#" + section
				failAppearance.Store(true)
				block := func(urls ...string) {
					b.call("Network.setBlockedURLs", map[string]any{"urls": append([]string{}, urls...)}, nil)
				}
				b.call("Network.enable", map[string]any{}, nil)
				if section == "chat" {
					block("*/themes?*")
				}
				b.evaluate(`localStorage.setItem('openvibely.lastSettingsSection','/themes#` + section + `');document.querySelector('[data-settings-entry]').click();'open'`)
				retry := func(message string) {
					b.waitFor("retry available", `String(!document.querySelector('.htmx-settling') && !!document.querySelector('[data-page-load-error] button:enabled'))`, "true")
					b.waitFor("failure status", `document.querySelector('[data-page-load-error] span').textContent`, message)
					if b.evaluate(`String(document.querySelector('#appearance-settings-nav [data-settings-back]').offsetWidth > 0)`) != "true" {
						t.Fatalf("Settings Back hidden after %s", message)
					}
					if got := b.evaluate(`location.pathname+location.search+location.hash`); got != want {
						t.Fatalf("%s destination = %q, want %q", message, got, want)
					}
					b.evaluate(`window.lastError=document.querySelector('[data-page-load-error]');lastError.querySelector('button').click();'retry'`)
					b.waitFor("error replaced", `String(!lastError.isConnected)`, "true")
				}
				b.waitFor("first error", `String(!!document.querySelector('[data-page-load-error]'))`, "true")
				depth := b.evaluate(`String(history.length)`)
				if section == "chat" {
					block()
					retry("Connection failed")
					retry("HTTP 503")
				} else {
					block("*/themes?*")
					retry("HTTP 503")
					block()
					retry("Connection failed")
				}
				b.waitFor("settings settled", `String(!!document.getElementById('themes-container') && !document.querySelector('.htmx-settling'))`, "true")
				if got := b.evaluate(`location.pathname+location.search+location.hash`); got != want {
					t.Fatalf("retried destination = %q, want %q", got, want)
				}
				b.waitFor("selected section", `document.querySelector('[data-settings-section]:not([hidden])').dataset.settingsSection`, section)
				b.waitFor("no duplicate history", `String(history.length)`, depth)
			})
		})
	}
	runComposerFocusCDP(t, chrome, server.URL+"/chat?project_id=first", "settings-chat-autosave", func(b *composerFocusCDP) {
		b.waitFor("chat ready", `String(document.readyState==='complete' && !!document.getElementById('message-input'))`, "true")
		b.evaluate(`window.draftInput=document.getElementById('message-input');draftInput.value='First draft';draftInput.dispatchEvent(new Event('input',{bubbles:true}));'typed'`)
		b.waitFor("initial draft saved", `String(sessionStorage.getItem('openvibely-chat-draft-first'))`, "First draft")
		returnToChat := func() {
			b.evaluate(`document.querySelector('[data-settings-entry]').click();'settings'`)
			b.waitFor("chat retained in settings", `String(!!draftInput.closest('#settings-retained-workspace') && !!document.getElementById('agents-container') && !document.querySelector('.htmx-settling'))`, "true")
			if got := b.evaluate(`window.beforeRefresh=document.getElementById('chat-page-root');document.querySelector('[data-settings-back]').click();String(!!draftInput.offsetWidth && !document.querySelector('#main-content[data-page-loading]'))`); got != "true" {
				t.Fatal("Chat was hidden while returning from Settings")
			}
		}
		chatFailure.Store(http.StatusServiceUnavailable)
		b.evaluate(`document.addEventListener('htmx:afterRequest', e => { if (e.detail.xhr.status === 503) window.refreshFailed = true });'watch'`)
		returnToChat()
		b.waitFor("temporary Chat failure", `String(!!window.refreshFailed && !document.querySelector('.htmx-swapping,.htmx-settling'))`, "true")
		if b.evaluate(`String(beforeRefresh.isConnected && !!draftInput.offsetWidth && draftInput.value==='First draft' && !document.querySelector('#main-content[data-page-loading]'))`) != "true" {
			t.Fatal("Temporary refresh failure displaced the restored Chat or draft")
		}
		returnToChat()
		b.waitFor("chat refresh completed", `String(!beforeRefresh.isConnected && !!document.getElementById('chat-page-root'))`, "true")
		b.waitFor("same composer on refreshed chat", `String(!document.getElementById('settings-retained-workspace') && document.getElementById('message-input')===draftInput && draftInput.value==='First draft' && !document.querySelector('.htmx-settling'))`, "true")
		b.evaluate(`draftInput.value='Revised draft';draftInput.dispatchEvent(new Event('input',{bubbles:true}));'edited'`)
		b.waitFor("edited draft autosaved after Settings", `String(sessionStorage.getItem('openvibely-chat-draft-first'))`, "Revised draft")
		b.reload()
		b.waitFor("latest draft restored after reload", `String(!window.draftInput && document.readyState==='complete' && document.getElementById('message-input')?.value==='Revised draft')`, "true")
		b.evaluate(`window.draftInput=document.getElementById('message-input');'ready'`)
		chatFailure.Store(http.StatusForbidden)
		returnToChat()
		b.waitFor("inaccessible Chat replaced", `document.querySelector('[data-page-load-error] span')?.textContent || ''`, "HTTP 403")
	})
	runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id=first", "settings-entry", func(b *composerFocusCDP) {
		b.waitFor("entry ready", `String(document.readyState === 'complete' && !!document.querySelector('[data-settings-entry]') && !!window.syncAppearanceSettings && !!window.htmx)`, "true")
		b.evaluate(`history.replaceState(history.state,'','/tasks?project_id=first');localStorage.removeItem('openvibely.lastSettingsSection');window.syncAppearanceSettings();document.querySelector('[data-settings-entry]').click();'open default'`)
		b.waitFor("first settings item", `location.pathname+location.search+"|"+!!document.getElementById('agents-container')`, "/agents?project_id=first&ov_org=default|true")
		b.waitFor("agents settled", `String(!document.querySelector('.htmx-settling, .htmx-swapping'))`, "true")
		b.evaluate(`document.querySelector('[data-settings-link="layout"]').click();'layout'`)
		b.waitFor("layout remembered", `localStorage.getItem('openvibely.lastSettingsSection')`, "/themes#layout")
		b.evaluate(`document.querySelector('[data-settings-back]').click();'back'`)
		b.waitFor("workspace restored", `String(!document.documentElement.classList.contains('appearance-settings'))`, "true")
		b.evaluate(`history.replaceState(history.state,'','/tasks?project_id=second');document.querySelector('[data-settings-entry]').click();'reopen in second project'`)
		b.waitFor("remembered section in current project", `String(location.pathname==='/themes' && location.search==='?project_id=second&ov_org=default' && location.hash==='#layout' && !!document.querySelector('[data-settings-section="layout"]') && !document.querySelector('[data-settings-section="layout"]').hidden)`, "true")
		b.waitFor("layout settled", `String(!document.querySelector('.htmx-settling, .htmx-swapping'))`, "true")
		b.evaluate(`document.querySelector('[data-settings-back]').click();'back again'`)
		b.waitFor("workspace again", `String(!document.documentElement.classList.contains('appearance-settings'))`, "true")
		b.evaluate(`localStorage.setItem('openvibely.lastSettingsSection','https://example.com/invalid');document.querySelector('[data-settings-entry]').click();'invalid saved section'`)
		b.waitFor("invalid destination falls back", `String(location.pathname==='/agents' && !!document.getElementById('agents-container'))`, "true")
		b.waitFor("fallback settled", `String(!document.querySelector('.htmx-settling, .htmx-swapping'))`, "true")
		b.evaluate(`window.openVibelyLive=window.openVibelyLive||{};window.openVibelyLive.workerCapacity=({listeners})=>{window.workerRefresh=listeners.worker_capacity;return {close(){delete window.workerRefresh;}}};document.querySelector('#appearance-settings-nav [data-nav-base="/workers"]').click();'workers'`)
		b.waitFor("workers remembered", `localStorage.getItem('openvibely.lastSettingsSection')`, "/workers")
		// Simulate another tab's selection through a separate same-origin document.
		b.evaluate(`window.otherSettings=document.createElement('iframe');document.body.appendChild(window.otherSettings);window.otherSettings.contentWindow.localStorage.setItem('openvibely.lastSettingsSection','/themes#layout');'other document selects layout'`)
		b.waitFor("other document remembers layout", `localStorage.getItem('openvibely.lastSettingsSection')`, "/themes#layout")
		b.waitFor("worker subscription", `typeof window.workerRefresh`, "function")
		b.evaluate(`window.otherSettings.remove();window.workerRefresh({data:document.getElementById('project-stats-tbody').outerHTML.replace('1 / 5 running','2 / 5 running')+document.getElementById('model-stats-tbody').outerHTML});'refresh worker stats'`)
		b.waitFor("worker refresh settles", `String(document.getElementById('global-row').textContent.includes('2 / 5 running'))`, "true")
		b.waitFor("live refresh preserves other document selection", `localStorage.getItem('openvibely.lastSettingsSection')`, "/themes#layout")
		b.evaluate(`document.querySelector('[data-settings-back]').click();'leave workers'`)
		b.waitFor("left workers", `String(!document.documentElement.classList.contains('appearance-settings'))`, "true")
		b.evaluate(`document.querySelector('[data-settings-entry]').click();'reopen latest section'`)
		b.waitFor("latest section reopened", `String(location.hash==='#layout' && !!document.getElementById('themes-container') && !document.querySelector('.htmx-settling, .htmx-swapping'))`, "true")
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-nav-base="/workers"]').click();'visit workers again'`)
		b.waitFor("explicit visit remembers workers again", `localStorage.getItem('openvibely.lastSettingsSection')`, "/workers")

	})
	const taskURL = "/tasks/first-thread?project_id=first&tab=chat"
	runComposerFocusCDP(t, chrome, server.URL+taskURL, "settings-task-preview", func(b *composerFocusCDP) {
		b.waitFor("task ready", `String(document.readyState==='complete' && !!window.workspaceNavigation)`, "true")
		b.evaluate(`window.thread=document.getElementById('task-thread-view');document.querySelector('[data-settings-entry]').click();'settings'`)
		b.waitFor("task retained", `String(!!thread.closest('#settings-retained-workspace') && !!document.getElementById('agents-container') && !document.querySelector('.htmx-settling'))`, "true")
		if got := b.evaluate(`document.querySelector('[data-settings-back]').click();String(!!thread.offsetWidth && !document.querySelector('#main-content[data-page-loading]'))`); got != "true" {
			t.Fatal("task was hidden while returning from Settings")
		}
		b.waitFor("task refresh completed", `String(!thread.isConnected && !!document.getElementById('task-thread-view'))`, "true")
	})
	runComposerFocusCDP(t, chrome, server.URL+taskURL, "settings-back-after-retry", func(b *composerFocusCDP) {
		b.waitFor("task ready", `String(document.readyState==='complete' && !!window.workspaceNavigation)`, "true")
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-nav-base="/servers"]').click();'open servers'`)
		for range 2 {
			b.waitFor("settings retry available", `String(!!document.querySelector('[data-page-load-error] button:not(:disabled)') && !document.querySelector('.htmx-settling,.htmx-swapping'))`, "true")
			b.evaluate(`document.querySelector('[data-page-load-error] button').click();'retry'`)
		}
		b.waitFor("settings loaded", `String(!!document.querySelector('#servers-container') && document.documentElement.classList.contains('appearance-settings'))`, "true")
		b.evaluate(`document.querySelector('[data-settings-back]').click();'back to task'`)
		b.waitFor("Back restores the original task after retries", `String(!document.querySelector('.htmx-settling,.htmx-swapping') && !!document.querySelector('#task-thread-view[data-task-id="first-thread"]'))+'|'+location.pathname+location.search`, "true|"+taskURL+"&ov_org=default")
		b.evaluate(`document.querySelector('[data-settings-entry]').click();'settings before deletion'`)
		b.waitFor("settings retained task", `String(!!document.querySelector('#settings-retained-workspace #task-thread-view') && document.documentElement.classList.contains('appearance-settings'))`, "true")
		threadDeleted.Store(true)
		b.evaluate(`window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_deleted',task_id:'first-thread',project_id:'first'}}));'deleted elsewhere'`)
		b.waitFor("deletion did not interrupt settings", `String(!!document.querySelector('#settings-retained-workspace') && !window.openVibelyNavigationSelectionURL())`, "true")
		b.evaluate(`document.querySelector('[data-settings-back]').click();'check deleted task'`)
		b.waitFor("Back opens the project board after deletion", `String(!document.querySelector('#task-thread-view') && !!document.querySelector('#kanban-board'))+'|'+location.pathname+location.search`, "true|/tasks?project_id=first&ov_org=default")
		threadDeleted.Store(false)
	})
	runComposerFocusCDP(t, chrome, server.URL+taskURL, "deletion-during-settings-navigation", func(b *composerFocusCDP) {
		b.waitFor("task ready", `String(document.readyState==='complete' && !!window.workspaceNavigation)`, "true")
		// Deliver the event in the same turn, before the Settings response can swap the task out.
		threadDeleted.Store(true)
		defer threadDeleted.Store(false)
		selection := b.evaluate(`(() => {
			document.querySelector('#appearance-settings-nav [data-nav-base="/agents"]').click();
			const pending = window.openVibelyNavigationSelectionURL();
			window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_deleted',task_id:'first-thread',project_id:'first'}}));
			return [pending, window.openVibelyNavigationSelectionURL()].map(url => url && new URL(url).pathname).join('|');
		})()`)
		if selection != "/agents|/agents" {
			t.Fatalf("pending destination before and after deletion = %q, want /agents|/agents", selection)
		}
		b.waitFor("Settings wins over deletion", `String(location.pathname==='/agents' && !!document.getElementById('agents-container') && !window.openVibelyNavigationSelectionURL())`, "true")
		b.waitFor("Back skips the task deleted during navigation", `document.querySelector('[data-settings-back]').getAttribute('href')`, "/tasks?project_id=first")
	})
	workspaceRequests.Store(0)
	runComposerFocusCDP(t, chrome, server.URL+"/tasks", "settings-navigation", func(b *composerFocusCDP) {
		// A swapped fragment can be visible before HTMX processes its links. Wait
		// for settlement before clicking again, otherwise a native navigation can
		// discard the workspace return state.
		waitFor := func(label, expression, want string) {
			b.waitFor(label, `(document.readyState === 'complete' && document.documentElement && document.getElementById('main-content') && !document.querySelector('#main-content.htmx-settling, #main-content.htmx-swapping, #settings-content.htmx-settling, #settings-content.htmx-swapping')) ? (`+expression+`) : 'loading'`, want)
		}
		waitFor("workspace ready", `String(document.readyState === 'complete' && !!window.htmx && !!window.syncAppearanceSettings)`, "true")
		b.evaluate(`const files=new DataTransfer();files.items.add(new File(['example'],'draft.txt'));document.querySelector('#draft input').files=files.files;'attachment selected'`)
		b.evaluate(`window.streamClosed=false;window._threadEventSources=[{close(){window.streamClosed=true}}];window._taskThreadStreamingActive=true;window.originalWorkspace=document.getElementById('settings-workspace');window.workspaceDraft=document.querySelector('#draft textarea');window.workspaceDraft.value='Unsent draft';document.getElementById('task-list-toggle').click();document.querySelector('[data-category=backlog]').scrollTop=120;document.querySelector('[data-status=running]').scrollTop=180;document.querySelector('[data-status=pending]').scrollTop=240;document.getElementById('kanban-board').scrollTop=80;document.getElementById('open-settings').click();'opened'`)
		waitFor("themes only", `String(document.documentElement.classList.contains('appearance-settings') && !document.documentElement.classList.contains('task-list-collapsed') && !document.querySelector('[data-settings-section="themes"]').hidden && document.querySelector('[data-settings-section="layout"]').hidden)`, "true")
		waitFor("title bar controls visible", `String(['#task-list-toggle', '#task-list-header .task-list-brand', '#task-list-search-toggle', '#task-list-new'].every(selector => { const el=document.querySelector(selector); return el && el.getBoundingClientRect().width>0 && getComputedStyle(el).visibility==='visible'; }))`, "true")
		waitFor("settings rows clear scrollbar", `(function(){var nav=document.getElementById('appearance-settings-nav'),row=nav.querySelector('.settings-back');return String(nav.getBoundingClientRect().right-row.getBoundingClientRect().right>=16 && nav.scrollWidth<=nav.clientWidth)})()`, "true")
		b.evaluate(`document.getElementById('task-list-toggle').click();'collapse settings'`)
		waitFor("settings can collapse temporarily", `String(document.documentElement.classList.contains('task-list-collapsed') && localStorage.getItem('openvibely.taskListCollapsed')==='true')`, "true")
		b.evaluate(`document.getElementById('task-list-toggle').click();'expand settings'`)
		waitFor("workspace stream preserved", `String(!window.streamClosed && window._taskThreadStreamingActive)`, "true")
		waitFor("workspace retained and hidden", `String(window.originalWorkspace.isConnected && window.originalWorkspace.closest('#settings-retained-workspace').hidden)`, "true")
		b.evaluate(`window.workspaceDraft.value='Updated while Settings is open';'live update'`)
		b.evaluate(`document.querySelector('[data-settings-link="layout"]').click();'layout'`)
		waitFor("layout previews", `String(!document.querySelector('[data-settings-section="layout"]').hidden && document.querySelector('[data-settings-section="themes"]').hidden && !!document.querySelector('[data-settings-section="layout"] .display-preview'))`, "true")
		b.evaluate(`document.querySelector('[data-settings-link="chat"]').click();'chat'`)
		waitFor("chat previews", `String(!document.querySelector('[data-settings-section="chat"]').hidden && !!document.querySelector('[data-settings-section="chat"] .display-preview'))`, "true")
		for _, route := range []string{"providers", "shortcuts", "channels", "skills", "agents"} {
			b.evaluate(`document.querySelector('#appearance-settings-nav [data-nav-base="/` + route + `"] ').click();'configuration'`)
			waitFor("settings navigation survives "+route, `String(!!document.getElementById('`+route+`-container') && document.documentElement.classList.contains('appearance-settings') && !document.documentElement.classList.contains('task-list-collapsed'))`, "true")
			waitFor("settings rail selected", `String(document.querySelector('.sidebar-aside [data-settings-entry]').getAttribute('aria-current')==='page')`, "true")
			if route == "shortcuts" {
				b.evaluate(`history.back();'back from shortcuts'`)
				waitFor("providers before shortcuts", `String(!!document.getElementById('providers-container'))`, "true")
				b.evaluate(`history.forward();'forward to shortcuts'`)
				waitFor("shortcuts restored", `String(!!document.getElementById('shortcuts-container'))`, "true")
				b.evaluate(`var shortcutSearch=document.querySelector('[data-shortcut-search]');shortcutSearch.value='steer';shortcutSearch.dispatchEvent(new Event('input'));'search restored page'`)
				waitFor("restored shortcuts search works", `Array.from(document.querySelectorAll('[data-shortcut-row]:not([hidden]) [data-shortcut-action]')).map(el=>el.textContent).join('|')`, "Steer the current turn")
			}
			if route == "providers" {
				b.evaluate(`history.back();'back within settings'`)
				waitFor("themes restored by browser back", `String(!!document.getElementById('themes-container'))`, "true")
				waitFor("workspace survives settings history", `String(window.originalWorkspace.isConnected && document.getElementById('settings-workspace')===window.originalWorkspace)`, "true")
				b.evaluate(`history.forward();'forward within settings'`)
				waitFor("providers restored by browser forward", `String(!!document.getElementById('providers-container') && window.originalWorkspace.isConnected)`, "true")

			}

		}
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-nav-base="/settings/server"]').click();'server administration'`)
		waitFor("admin stays in settings", `String(!!document.getElementById('server-admin-content') && document.documentElement.classList.contains('appearance-settings') && document.querySelector('#server-admin-content button').disabled)`, "true")
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-nav-base="/settings/updates"]').click();'app updates'`)
		waitFor("updates keep settings tree and default enabled", `String(!!document.getElementById('update-settings-content') && document.documentElement.classList.contains('appearance-settings') && document.querySelector('[name="automatic_updates"]').checked)`, "true")
		waitFor("unchanged preference disables save", `String(document.querySelector('#automatic-updates-form button').disabled)`, "true")
		b.evaluate(`document.getElementById('automatic-updates').click();document.querySelector('[hx-target="#update-check-result"]').click();'check for updates'`)
		waitFor("available version", `document.getElementById('update-check-result').textContent.trim()`, "OpenVibely 1.2.3 is available.")
		waitFor("check preserves unsaved preference and allows another check", `String(!document.getElementById('automatic-updates').checked && !document.querySelector('[hx-target="#update-check-result"]').disabled)`, "true")
		b.evaluate(`document.querySelector('#automatic-updates-form button').click();'save preference'`)
		// The success message appears before HTMX binds the replacement form.
		// Submitting during settlement navigates away and loses the pending check.
		waitFor("saved preference", `String(!document.querySelector('#automatic-updates-form:is(.htmx-added,.htmx-settling,.htmx-swapping)') && document.querySelector('#automatic-updates-form .settings-footer').textContent.includes('Update settings saved.') && document.querySelector('#automatic-updates-form button').disabled && !document.getElementById('automatic-updates').checked)`, "true")
		waitFor("save preserves the update result", `document.getElementById('update-check-result').textContent.trim()`, "OpenVibely 1.2.3 is available.")
		// The first save swaps the whole form. The inline script updates the
		// button immediately, before HTMX binds the new form during settlement.
		// A native second POST would navigate away from the pending check.
		waitFor("replacement updates form settled", `String(!!document.querySelector('#automatic-updates-form:not(.htmx-added):not(.htmx-settling)'))`, "true")
		delayUpdateCheck.Store(true)
		b.evaluate(`document.querySelector('[hx-target="#update-check-result"]').click();'check again'`)
		waitFor("check pending", `document.getElementById('update-check-result').textContent`, "Checking for updates…")
		b.evaluate(`document.getElementById('automatic-updates').click();'change preference'`)
		waitFor("editing clears the previous save confirmation", `String(!document.querySelector('#automatic-updates-form .settings-footer').innerText.includes('Update settings saved.') && !document.querySelector('#automatic-updates-form button').disabled)`, "true")
		b.evaluate(`document.querySelector('#automatic-updates-form button').click();'save during check'`)
		waitFor("preference saved during check", `String(document.getElementById('automatic-updates').defaultChecked && document.querySelector('#automatic-updates-form button').disabled && document.querySelector('#automatic-updates-form .settings-footer').innerText.includes('Update settings saved.'))`, "true")
		close(finishUpdateCheck)
		waitFor("check completes after save", `document.getElementById('update-check-result').textContent.trim()`, "OpenVibely is up to date.")
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-nav-base="/settings/computer"]').click();'computer settings'`)
		waitFor("computer keeps settings tree", `String(!!document.getElementById('computer-settings-content') && document.documentElement.classList.contains('appearance-settings') && document.getElementById('appearance-settings-nav').getBoundingClientRect().width > 0 && !document.documentElement.classList.contains('task-list-collapsed'))`, "true")
		waitFor("computer keeps retained workspace", `String(window.originalWorkspace.isConnected && window.originalWorkspace.closest('#settings-retained-workspace').hidden)`, "true")
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-nav-base="/workers"]').click();'limits'`)
		waitFor("worker limits editable", `String(document.documentElement.classList.contains('appearance-settings') && !!document.getElementById('limit-input-global') && document.getElementById('limit-input-global').getBoundingClientRect().width>0)`, "true")
		waitFor("workers only in settings with utilization visible", `String(!document.querySelector('.sidebar-aside [data-nav-base="/workers"]') && Array.from(document.querySelectorAll('#worker-settings-content th')).some(el=>el.textContent==='Running' && el.getBoundingClientRect().width>0))`, "true")
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-settings-link="layout"]').click();'appearance'`)
		waitFor("layout reachable from configuration", `String(!!document.querySelector('[data-settings-section="layout"]') && !document.querySelector('[data-settings-section="layout"]').hidden)`, "true")
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-settings-back]').click();'workspace'`)
		waitFor("workspace restored", `String(!!document.getElementById('settings-workspace') && !document.documentElement.classList.contains('appearance-settings') && document.documentElement.classList.contains('task-list-collapsed'))`, "true")
		waitFor("workspace refreshed and draft restored", `String(document.getElementById('settings-workspace')!==window.originalWorkspace && window.workspaceDraft.isConnected && window.workspaceDraft.value==='Updated while Settings is open')`, "true")
		waitFor("selected file retained", `document.querySelector('#draft input').files[0]?.name`, "draft.txt")
		if n := workspaceRequests.Load(); n != 2 {
			t.Fatalf("expected one fresh request on return: %d requests", n)
		}
		waitFor("independent board scroll restored", `JSON.stringify([document.getElementById('kanban-board').scrollTop,document.querySelector('[data-category=backlog]').scrollTop,document.querySelector('[data-status=running]').scrollTop,document.querySelector('[data-status=pending]').scrollTop])`, "[80,120,180,240]")
		b.evaluate(`document.getElementById('open-settings').click();'settings again'`)
		waitFor("settings reopened", `String(document.documentElement.classList.contains('appearance-settings'))`, "true")
		b.evaluate(`document.querySelector('[data-settings-link="chat"]').click();history.back();'back'`)
		waitFor("browser back exits settings", `String(!!document.getElementById('settings-workspace') && !document.documentElement.classList.contains('appearance-settings'))`, "true")
		b.evaluate(`history.forward();'forward to settings'`)
		waitFor("browser forward reopens settings", `String(document.documentElement.classList.contains('appearance-settings') && !!document.getElementById('themes-container'))`, "true")
		b.evaluate(`history.back();'back to retained workspace'`)
		waitFor("browser back refreshes workspace", `String(!document.documentElement.classList.contains('appearance-settings') && !!document.getElementById('settings-workspace') && window.workspaceDraft.isConnected)`, "true")
		b.evaluate(`document.getElementById('open-settings').click();'settings for search'`)
		waitFor("settings before search", `String(document.documentElement.classList.contains('appearance-settings'))`, "true")
		b.evaluate(`document.getElementById('task-list-search-toggle').click();var input=document.getElementById('task-list-search-input');input.value='themes';input.dispatchEvent(new Event('input'));'search settings'`)
		waitFor("search stays in settings and filters navigation", `String(document.documentElement.classList.contains('appearance-settings') && document.activeElement===document.getElementById('task-list-search-input') && document.querySelector('#appearance-settings-nav [data-settings-link="layout"]').hidden)`, "true")
		b.evaluate(`document.getElementById('task-list-search-input').dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));document.querySelector('#appearance-settings-nav [data-settings-back]').click();'back after search'`)
		waitFor("workspace restored after settings search", `String(!!document.getElementById('settings-workspace') && !document.documentElement.classList.contains('appearance-settings'))`, "true")

		if n := workspaceRequests.Load(); n != 5 {
			t.Fatalf("expected initial load and four returns: %d requests", n)
		}
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.evaluate(`document.getElementById('open-settings').click();'mobile settings'`)
		waitFor("mobile navigation visible", `String(!!document.querySelector('.settings-mobile-nav') && document.querySelector('.settings-mobile-nav').getBoundingClientRect().height > 0)`, "true")
		b.evaluate(`document.querySelector('.settings-mobile-nav [data-settings-link="layout"]').click();'mobile layout'`)
		waitFor("mobile layout preview visible", `String(document.querySelector('[data-settings-section="layout"] .display-preview').getBoundingClientRect().height > 0)`, "true")
		b.evaluate(`htmx.ajax('GET','/workers',{target:'#main-content',swap:'innerHTML'});'monitor'`)
		waitFor("workers remain in settings", `String(!!document.getElementById('worker-settings-content') && document.documentElement.classList.contains('appearance-settings') && !!document.getElementById('limit-input-global') && document.getElementById('limit-input-global').getBoundingClientRect().width>0)`, "true")

		// Project tabs share the shell, but each Settings return belongs to
		// the workspace in that project, including its filters and hash.
		b.evaluate(`htmx.ajax('GET','/tasks?project_id=first&category=backlog',{target:'#main-content',swap:'innerHTML'}).then(()=>history.replaceState(history.state,'','/tasks?project_id=first&category=backlog#board'));'first tab'`)
		waitFor("first project workspace", `String(location.search==='?project_id=first&category=backlog&ov_org=default' && !!document.getElementById('settings-workspace'))`, "true")
		b.evaluate(`window.workspaceNavigation.navigate('/themes?project_id=first',true);'first settings'`)
		waitFor("first project settings", `String(location.search==='?project_id=first&ov_org=default' && !!document.getElementById('settings-retained-workspace'))`, "true")
		b.evaluate(`htmx.ajax('GET','/tasks?project_id=second',{target:'#main-content',swap:'innerHTML'}).then(()=>history.replaceState(history.state,'','/tasks?project_id=second'));'second tab'`)
		waitFor("second project workspace", `String(location.search==='?project_id=second&ov_org=default' && !document.getElementById('themes-container') && !document.getElementById('settings-retained-workspace'))`, "true")
		b.evaluate(`window.workspaceNavigation.navigate('/themes?project_id=first',true);'return to first settings'`)
		// The Back link can still have the first project's URL from its previous visit.
		waitFor("first settings mounted again", `String(location.search==='?project_id=first&ov_org=default' && !!document.getElementById('themes-container'))`, "true")
		waitFor("first settings return destination", `document.querySelector('#appearance-settings-nav [data-settings-back]').getAttribute('href')`, "/tasks?project_id=first&category=backlog&ov_org=default#board")
		waitFor("second workspace is not retained by first settings", `String(!document.getElementById('settings-retained-workspace'))`, "true")
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-settings-back]').click();'return to first workspace'`)
		waitFor("first workspace and sidebar restored", `String(location.search==='?project_id=first&category=backlog&ov_org=default' && location.hash==='#board' && !document.documentElement.classList.contains('appearance-settings') && document.getElementById('task-list-groups').getAttribute('hx-get')==='/tasks/sidebar?project_id=first')`, "true")

		// Browser Back updates location before Settings loads. Ownership must
		// still describe the second project's mounted workspace at that point.
		b.evaluate(`window.workspaceNavigation.navigate('/themes?project_id=first',true);'settings before history navigation'`)
		waitFor("settings before switching projects", `String(location.search==='?project_id=first&ov_org=default' && !!document.getElementById('themes-container'))`, "true")
		b.evaluate(`var source=document.createElement('a');source.setAttribute('hx-push-url','true');document.body.appendChild(source);htmx.ajax('GET','/tasks?project_id=second',{source:source,target:'#main-content',swap:'innerHTML'}).finally(()=>source.remove());'switch project with history'`)
		waitFor("second project before browser back", `String(location.search==='?project_id=second&ov_org=default' && !!document.getElementById('settings-workspace') && !document.getElementById('themes-container'))`, "true")
		b.evaluate(`window.secondProjectWorkspace=document.getElementById('settings-workspace');history.back();'browser back to first settings'`)
		waitFor("first settings restored by history", `String(location.search==='?project_id=first&ov_org=default' && !!document.getElementById('themes-container'))`, "true")
		waitFor("history does not retain second project workspace", `String(!document.getElementById('settings-retained-workspace') && !window.secondProjectWorkspace.isConnected)`, "true")
		waitFor("history preserves first project return destination", `document.querySelector('#appearance-settings-nav [data-settings-back]').getAttribute('href')`, "/tasks?project_id=first&category=backlog&ov_org=default#board")
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-settings-back]').click();'return after browser back'`)
		waitFor("history return restores first workspace and sidebar", `String(location.search==='?project_id=first&category=backlog&ov_org=default' && location.hash==='#board' && !!document.getElementById('settings-workspace') && document.getElementById('settings-workspace')!==window.secondProjectWorkspace && !document.documentElement.classList.contains('appearance-settings') && document.getElementById('task-list-groups').getAttribute('hx-get')==='/tasks/sidebar?project_id=first')`, "true")

		// Revisit both threads so project switching uses the synchronous cached
		// preview before the network response commits its URL.
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1280, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		for _, thread := range []string{"first", "second", "first"} {
			url := "/tasks/" + thread + "-thread?project_id=" + thread
			b.evaluate(`window.openVibelyNavigate('` + url + `');'open thread'`)
			waitFor("thread ready", `String(location.pathname+location.search==='`+url+`&ov_org=default' && !!document.getElementById('task-thread-view'))`, "true")
		}
		b.evaluate(`window.workspaceNavigation.navigate('/themes?project_id=first',true);'settings from thread'`)
		waitFor("thread retained by settings", `String(location.pathname==='/themes' && !!document.getElementById('settings-retained-workspace'))`, "true")
		b.evaluate(`window.cachedProjectPreview=false;document.addEventListener('htmx:afterSwap',function(event){if(event.detail._ovCachedPreview)window.cachedProjectPreview=true;});window.openVibelyNavigate('/tasks/second-thread?project_id=second');'second thread tab'`)
		waitFor("second thread tab ready", `String(location.pathname==='/tasks/second-thread' && !document.getElementById('themes-container'))`, "true")
		waitFor("cached project preview used", `String(window.cachedProjectPreview)`, "true")
		b.evaluate(`window.openVibelyNavigate('/themes?project_id=first');'first settings tab'`)
		waitFor("settings tab restored", `String(location.pathname==='/themes' && !!document.getElementById('themes-container'))`, "true")
		waitFor("original thread return destination", `document.querySelector('#appearance-settings-nav [data-settings-back]').getAttribute('href')`, "/tasks/first-thread?project_id=first&ov_org=default")
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-settings-back]').click();'back to original thread'`)
		waitFor("original thread restored", `String(location.pathname==='/tasks/first-thread' && location.search==='?project_id=first&ov_org=default' && !!document.getElementById('task-thread-view') && !document.documentElement.classList.contains('appearance-settings'))`, "true")

		b.evaluate(`window.openVibelyNavigate('/tasks?project_id=first');'board'`)
		waitFor("board loaded", `String(!!document.getElementById('settings-workspace'))`, "true")
		b.evaluate(`document.getElementById('open-settings').click();'open settings before failure'`)
		waitFor("settings before failure", `String(!!document.getElementById('settings-retained-workspace'))`, "true")
		failWorkspace.Store(true)
		b.evaluate(`document.querySelector('[data-settings-back]').click();'return to unavailable workspace'`)
		waitFor("failed refresh replaces retained board", `String(!document.getElementById('settings-workspace') && !!document.querySelector('[data-page-load-error] button') && location.pathname==='/tasks')`, "true")
		failWorkspace.Store(false)
		b.evaluate(`document.querySelector('[data-page-load-error] button').click();'retry'`)
		waitFor("board retry", `String(!!document.getElementById('settings-workspace') && location.search==='?project_id=first&ov_org=default')`, "true")

		// Search on a direct Settings link does not need a workspace request.
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1280, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		failWorkspace.Store(true)
		b.call("Page.navigate", map[string]any{"url": server.URL + "/themes"}, nil)
		waitFor("direct settings ready", `String(!!window.syncAppearanceSettings && !!document.getElementById('themes-container') && !document.getElementById('settings-retained-workspace'))`, "true")
		before := workspaceRequests.Load()
		b.evaluate(`document.getElementById('task-list-search-toggle').click();'search direct settings'`)
		waitFor("direct settings search focused", `String(document.activeElement===document.getElementById('task-list-search-input') && document.documentElement.classList.contains('appearance-settings'))`, "true")
		if n := workspaceRequests.Load() - before; n != 0 {
			t.Fatalf("settings Search requested workspace %d times", n)
		}
	})
}

func TestBrowserFunctional_SettingsBackReloadsWaitingWorkspace(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	const taskURL = "/tasks/waiting?project_id=first&tab=chat"
	for _, tc := range []struct {
		kind          string
		readyOnReturn bool
	}{{"server", true}, {"server", false}, {"repository", true}, {"repository", false}} {
		kind := tc.kind
		name := kind + "-ready"
		if !tc.readyOnReturn {
			name = kind + "-waiting"
		}
		t.Run(name, func(t *testing.T) {
			var ready atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				var content templ.Component
				switch r.URL.Path {
				case "/tasks/waiting":
					if ready.Load() {
						content = templ.Raw(`<div id="connected">Connected</div>`)
					} else if kind == "repository" {
						content = layout.RepositoryWaitingContent()
					} else {
						content = layout.ServerWaitingContent("Oldmac")
					}
				case "/servers":
					content = templ.Raw(`<div id="servers-container">Servers</div>`)
				default:
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.Header.Get("HX-Request") != "true" {
					if err := layout.Base("Waiting", []models.Project{{ID: "first", Name: "First"}}, "first").Render(templ.WithChildren(r.Context(), content), w); err != nil {
						t.Error(err)
					}
				} else if err := content.Render(r.Context(), w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+taskURL, "settings-waiting-"+name, func(b *composerFocusCDP) {
				b.waitFor("waiting workspace", `String(document.readyState==='complete' && !!document.querySelector('[data-`+kind+`-waiting]'))`, "true")
				b.evaluate(`window.oldWait=document.querySelector('[data-` + kind + `-waiting]');document.querySelector('#appearance-settings-nav [data-nav-base="/servers"]').click();'open settings'`)
				b.waitFor("settings settled", `String(!!document.querySelector('#servers-container') && document.documentElement.classList.contains('appearance-settings'))`, "true")
				ready.Store(tc.readyOnReturn)
				b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed'));document.querySelector('[data-settings-back]').click();'back'`)
				if !tc.readyOnReturn {
					b.waitFor("fresh offline listener", `String(!window.oldWait.isConnected && !!document.querySelector('[data-`+kind+`-waiting]') && !window.openVibelyNavigationSelectionURL())`, "true")
					ready.Store(true)
					b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed'));'reconnected'`)
				}
				b.waitFor("original destination ready", `String(!!document.querySelector('#connected'))+'|'+location.pathname+location.search`, "true|"+taskURL)
			})
		})
	}
}

// Outside clicks dismiss the shared picker before navigation handlers run.
// Opening Settings from the avatar menu must leave retained composers usable.
func TestBrowserFunctional_SettingsClosesConversationModelPicker(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		var content templ.Component
		switch r.URL.Path {
		case "/tasks/sidebar":
			content = templ.Raw(`<div id="picker-sidebar-ready"></div>`)
		case "/conversation/model-options":
			if err := components.ComposerModelOptions([]models.LLMConfig{
				{ID: "model", Name: "Test model", Provider: models.ProviderOpenAI, Model: "test"},
			}, "model").Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		case "/agents":
			content = templ.Raw(`<div id="agents-container">Agents</div>`)
		case "/providers":
			content = templ.Raw(`<div id="providers-container">Providers</div>`)
		case "/chat", "/tasks/picker-thread":
			content = components.ChatInputForm(components.ChatInputFormConfig{
				FormID: "picker-form", InputID: "picker-message", TargetID: "messages",
				PostEndpoint: "/chat/send", ProjectID: "project", ShowModelSelector: true, ShowModeSelector: true,
				Agents:          []models.LLMConfig{{ID: "model", Name: "Test model", Provider: models.ProviderOpenAI, Model: "test"}},
				SelectedAgentID: "model",
			})
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Header.Get("HX-Request") == "true" {
			if err := content.Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if err := layout.Base("Picker navigation", []models.Project{{ID: "project", Name: "Project"}}, "project").Render(templ.WithChildren(r.Context(), content), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	for _, route := range []string{"/chat", "/tasks/picker-thread"} {
		t.Run(route, func(t *testing.T) {
			runComposerFocusCDP(t, chrome, server.URL+route, "settings-picker", func(b *composerFocusCDP) {
				b.waitFor("picker ready", `String(document.readyState==='complete' && !!window.ovModelPicker && !!window.workspaceNavigation && !!document.querySelector('.chat-model-select'))`, "true")
				b.waitFor("shared selector chevron spacing", `String(Array.from(document.querySelectorAll('.chat-model-select,.chat-mode-select')).every(b=>{const label=b.querySelector('.chat-custom-select-label').getBoundingClientRect(),arrow=b.querySelector('svg').getBoundingClientRect(),rect=b.getBoundingClientRect();return Math.abs(arrow.left-label.right-10)<.1&&Math.abs(rect.right-arrow.right-4)<.1}))`, "true")
				// Let the delayed sidebar fallback finish before counting HTMX requests during dismissal.
				b.waitFor("sidebar loaded", `String(!!document.querySelector('#task-list-groups #picker-sidebar-ready'))`, "true")
				b.evaluate(`window.originalPickerButton=document.querySelector('.chat-model-select');window.ovModelPicker.open(window.originalPickerButton);'opened'`)
				b.waitFor("picker visible", `String(!document.getElementById('conversation-model-picker').hidden)`, "true")
				b.click(`#conversation-model-picker .ov-mp-provider`)
				b.waitFor("provider tab active", `String(document.querySelector('#conversation-model-picker .ov-mp-provider')?.getAttribute('aria-selected')==='true')`, "true")
				b.evaluate(`window.pickerNavigationRequests=0;document.addEventListener('htmx:beforeRequest',()=>window.pickerNavigationRequests++);window.pickerOriginalURL=location.href;'watch navigation'`)
				b.clickMenuBackdrop(`#sidebar-user-menu-trigger`)
				b.waitFor("first click only dismisses", `String(document.getElementById('conversation-model-picker').hidden && window.originalPickerButton.getAttribute('aria-expanded')==='false' && location.href===window.pickerOriginalURL && !document.getElementById('settings-retained-workspace') && window.pickerNavigationRequests===0 && !window._sidebarNavigating)`, "true")
				b.click(`#sidebar-user-menu-trigger`)
				b.click(`#sidebar-user-menu [data-settings-entry]`)
				b.waitFor("workspace hidden in settings", `String(!!document.getElementById('agents-container') && !!window.originalPickerButton.closest('#settings-retained-workspace'))`, "true")
				b.waitFor("picker dismissed", `String(document.getElementById('conversation-model-picker').hidden && window.originalPickerButton.getAttribute('aria-expanded')==='false')`, "true")
				// Restoring starts an asynchronous catalog refresh that disables the picker.
				b.evaluate(`window.returnToPicker=async()=>{
                    await new Promise(resolve=>{
                        document.addEventListener('openvibely:workspace-restored',resolve,{once:true});
                        document.querySelector('#appearance-settings-nav [data-settings-back]').click();
                    });
                    await window.originalPickerButton._ovModelState.catalogReady;
                };'ready'`)
				b.evaluateAwait(`(async()=>{await window.returnToPicker();window.ovModelPicker.open(window.originalPickerButton);return 'reopened';})()`)
				b.waitFor("retained picker usable", `String(window.originalPickerButton.isConnected && !document.getElementById('conversation-model-picker').hidden)`, "true")
				b.click(`#conversation-model-picker .ov-mp-rail-action`)
				b.waitFor("manage providers gear dismisses picker and navigates to providers", `String(document.getElementById('conversation-model-picker').hidden && !!document.getElementById('providers-container') && !!window.originalPickerButton.closest('#settings-retained-workspace'))`, "true")
				b.evaluateAwait(`(async()=>{await window.returnToPicker();window.ovModelPicker.open(window.originalPickerButton);return 'reopened-after-providers';})()`)
				b.waitFor("picker reopens after returning from providers", `String(window.originalPickerButton.isConnected && !document.getElementById('conversation-model-picker').hidden)`, "true")
				// Every shared menu consumes dismissal before Settings' capture handler.
				windowClose := `window.ovModelPicker.close(false);`
				for _, menu := range []struct{ name, open, closed string }{
					{"mode", `window._openChatCustomSelectPanel(document.querySelector('.chat-mode-select'))`, `document.getElementById('chat-custom-select-panel').style.display==='none'`},
					{"tab", `document.querySelector('[data-project-tab="project"]').dispatchEvent(new KeyboardEvent('keydown',{key:'ContextMenu',bubbles:true,cancelable:true}))`, `!document.getElementById('project-tab-menu').matches(':popover-open')`},
					{"generic", `document.body.insertAdjacentHTML('beforeend','<div id="dismiss-test" data-menu-dropdown class="dropdown dropdown-open" style="position:fixed;left:300px;top:200px"><label tabindex="0">Actions</label><ul data-menu-content class="dropdown-content menu"><li><button>Action</button></li></ul></div>')`, `document.getElementById('dismiss-test').hasAttribute('data-menu-dismissed')`},
					{"task context", `document.querySelector('[data-task-list-context-menu]').setAttribute('data-kanban-menu-open','true')`, `document.querySelector('[data-task-list-context-menu]').getAttribute('data-kanban-menu-open')!=='true'`},
				} {
					b.evaluate(windowClose + menu.open + `;'opened'`)
					b.waitFor(menu.name+" open", `String(!(`+menu.closed+`))`, "true")
					b.evaluate(`window.pickerNavigationRequests=0;window.pickerOriginalURL=location.href;'reset'`)
					b.clickMenuBackdrop(`#sidebar-user-menu-trigger`)
					b.waitFor(menu.name+" first click only dismisses", `String((`+menu.closed+`) && location.href===window.pickerOriginalURL && window.pickerNavigationRequests===0 && !document.getElementById('settings-retained-workspace'))`, "true")
					b.click(`#sidebar-user-menu-trigger`)
					b.click(`#sidebar-user-menu [data-settings-entry]`)
					b.waitFor(menu.name+" Settings navigates", `String(!!document.getElementById('settings-retained-workspace'))`, "true")
					b.evaluateAwait(`(async()=>{await window.returnToPicker();document.getElementById('dismiss-test')?.remove();return 'restored';})()`)
				}

				// The same lifecycle must work without Settings or HTMX events.
				for _, hide := range []string{"owner.hidden=true", "owner.inert=true", "owner.style.display='none'", "owner.remove()"} {
					b.evaluate(`window.pickerOwner=window.originalPickerButton.closest('form');window.pickerParent=window.pickerOwner.parentElement;window.ovModelPicker.open(window.originalPickerButton);'opened'`)
					b.waitFor("generic picker open", `String(!document.getElementById('conversation-model-picker').hidden)`, "true")
					b.evaluate(`(function(){const owner=window.pickerOwner;` + hide + `;return 'hidden';})()`)
					b.waitFor("unavailable owner dismisses picker and backdrop", `String(document.getElementById('conversation-model-picker').hidden && window.originalPickerButton.getAttribute('aria-expanded')==='false' && !document.querySelector('#ov-menu-backdrop:popover-open'))`, "true")
					b.evaluate(`window.ovModelPicker.open(window.originalPickerButton);'attempt reopen'`)
					b.waitFor("hidden owner cannot reopen picker", `String(document.getElementById('conversation-model-picker').hidden)`, "true")
					b.evaluate(`window.pickerOwner.hidden=false;window.pickerOwner.inert=false;window.pickerOwner.style.display='';if(!window.pickerOwner.isConnected)window.pickerParent.append(window.pickerOwner);'restored'`)
				}

			})
		})
	}
}

// Exercise real pointer input: neither document navigation handlers nor the
// underlying control should receive the dismissal gesture.
func assertMenuConsumesOutsideClick(b *composerFocusCDP, closed string) {
	b.evaluate(`window.menuOutsidePresses=0;window.menuOutsideClicks=0;window.menuOutsideAbort=new AbortController();document.addEventListener('pointerdown',()=>window.menuOutsidePresses++,{capture:true,signal:window.menuOutsideAbort.signal});document.addEventListener('click',()=>window.menuOutsideClicks++,{capture:true,signal:window.menuOutsideAbort.signal});var probe=document.createElement('button');probe.id='menu-outside-probe';probe.type='button';probe.textContent='Outside';probe.style='position:fixed;top:4px;left:4px;z-index:2147483647;cursor:pointer';(document.querySelector('dialog:modal')||document.body).append(probe);'ready'`)
	b.clickMenuBackdrop(`#menu-outside-probe`)
	b.waitFor("first outside click only dismisses", `String((`+closed+`) && window.menuOutsidePresses===0 && window.menuOutsideClicks===0)`, "true")
	b.click(`#menu-outside-probe`)
	b.waitFor("second outside click acts normally", `String(window.menuOutsidePresses===1 && window.menuOutsideClicks===1 && document.getElementById("menu-outside-probe").matches(":hover") && getComputedStyle(document.getElementById("menu-outside-probe")).cursor==="pointer")`, "true")
	b.evaluate(`window.menuOutsideAbort.abort();document.getElementById('menu-outside-probe').remove();'removed'`)
}

func TestBrowserFunctional_ChatProjectPickerConsumesOutsideClick(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		requests := []*events.ChatInputRequestEvent{{ID: "projects", ProjectID: "project", Questions: []events.ChatInputRequestQuestion{{
			ID: "scope", Kind: "projects", Question: "Choose projects",
			Options:  []events.ChatInputRequestOption{{Label: "Specific projects"}},
			Projects: []events.ChatInputProject{{ID: "project", Name: "Project"}, {ID: "team", Name: "[Team]"}},
		}}}}
		if r.URL.Path == "/chat/input-requests" {
			if err := ChatInputRequestCards(requests).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Path != "/chat" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err := Chat([]models.Project{{ID: "project", Name: "Project"}}, "project", nil, nil, nil, nil, requests, false, false, 20).Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/chat", "chat-project-dismissal", func(b *composerFocusCDP) {
		b.waitFor("initial chat loaded", `document.readyState`, "complete")
		b.evaluate(`localStorage.setItem('chat-mode-project', 'plan'); 'ready'`)
		b.reload()
		b.waitFor("chat initialized", `String(!!window._chatInputRequestClickBound && !!document.querySelector('[data-project-picker]') && !document.querySelector('#chat-messages[data-transcript-hydrating]'))`, "true")
		b.waitFor("fixed Orchestrate mode", `String(!document.querySelector('#chat-form [id$="-mode-select"]') && window.currentChatModeValue() === 'orchestrate' && new FormData(document.getElementById('chat-form')).get('chat_mode') === 'orchestrate')`, "true")
		b.click(`[data-option-label="Specific projects"]`)
		b.click(`[data-project-search]`)
		b.waitFor("project results visible", `String(document.querySelector('[data-project-results]').checkVisibility())`, "true")
		b.evaluate(`window.projectOutsideClicks=0;var probe=document.createElement('button');probe.id='project-outside-probe';probe.textContent='Outside';probe.style='position:fixed;top:4px;left:4px;z-index:2147483647';probe.onclick=()=>window.projectOutsideClicks++;document.body.append(probe);'ready'`)
		b.clickMenuBackdrop(`#project-outside-probe`)
		b.waitFor("single outside click hides results without moving focus", `String(document.querySelector('[data-project-results]').classList.contains('hidden') && document.activeElement.matches('[data-project-search]') && window.projectOutsideClicks===0)`, "true")
		b.click(`[data-project-search]`)
		b.waitFor("still-focused search reopens results", `String(document.querySelector('[data-project-results]').checkVisibility())`, "true")
		b.evaluate(`document.getElementById('project-outside-probe').remove();'removed'`)
		assertMenuConsumesOutsideClick(b, `document.querySelector('[data-project-results]').classList.contains('hidden')`)
		b.click(`[data-project-search]`)
		b.click(`[data-project-choice="project"]`)
		b.waitFor("project selection still works", `document.querySelector('[data-project-choice="project"]').getAttribute('aria-pressed')`, "true")
		for _, target := range []string{"[data-project-search]", "[data-project-choice]", "[data-project-remove]"} {
			b.click(`[data-project-search]`)
			b.evaluate(`document.querySelector('` + target + `').focus();'focused'`)
			b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
			b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
			b.waitFor("Escape releases picker and preserves selection from "+target, `String(!document.querySelector('[data-project-results]').checkVisibility() && !document.querySelector('#ov-menu-backdrop:popover-open') && document.activeElement.matches('[data-project-search]') && document.querySelector('[data-project-choice="project"]').getAttribute('aria-pressed')==='true')`, "true")
		}
		// Real Tab navigation must reach Submit after Escape, without reopening
		// the results or requiring an outside pointer click.
		for i := 0; i < 5; i++ {
			if b.evaluate(`String(document.activeElement.matches('[data-chat-input-nav="submit"]'))`) == "true" {
				break
			}
			b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Tab", "code": "Tab", "windowsVirtualKeyCode": 9}, nil)
			b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Tab", "code": "Tab", "windowsVirtualKeyCode": 9}, nil)
		}
		b.waitFor("keyboard reaches Submit after dismissal", `String(document.activeElement.matches('[data-chat-input-nav="submit"]') && !document.activeElement.disabled && !document.querySelector('[data-project-results]').checkVisibility())`, "true")
		b.click(`[data-project-search]`)
		b.waitFor("project search reopens after Escape", `String(document.querySelector('[data-project-results]').checkVisibility())`, "true")
		b.pressMenuKey("ArrowUp", 38)
		b.waitFor("up from search goes to last project", `document.activeElement.dataset.projectChoice`, "team")
		b.pressMenuKey("ArrowDown", 40)
		b.waitFor("down wraps past chips to first project", `document.activeElement.dataset.projectChoice`, "project")
		b.pressMenuKey("Escape", 27)
		b.typeText("[t")
		b.waitFor("typing reopens with an intact literal query", `String(document.activeElement.value === '[t' && document.querySelector('[data-project-choice="team"]').checkVisibility() && !document.querySelector('[data-project-choice="project"]').checkVisibility())`, "true")
		b.pressMenuKey("Enter", 13)
		b.waitFor("Enter adds the filtered project without clearing the search or prior selection", `String(document.activeElement.value === '[t' && document.querySelectorAll('[data-project-remove]').length === 2)`, "true")
		b.typeText(".")
		b.pressMenuKey("Enter", 13)
		b.waitFor("no matches leaves both selections intact", `String(document.querySelector('[data-project-empty]').checkVisibility() && document.querySelectorAll('[data-project-remove]').length === 2)`, "true")
		b.pressMenuKey("Escape", 27)
		b.waitFor("Escape clears the focused search and keeps both projects", `String(document.activeElement.matches('[data-project-search]') && document.activeElement.value === '' && !document.querySelector('[data-project-results]').checkVisibility() && document.querySelectorAll('[data-project-remove]').length === 2)`, "true")
		b.typeText("proj")
		b.waitFor("typing after Escape starts a fresh search", `String(document.activeElement.value === 'proj' && document.querySelector('[data-project-choice="project"]').checkVisibility() && !document.querySelector('[data-project-choice="team"]').checkVisibility())`, "true")
		b.pressMenuKey("Escape", 27)
		b.click(`[data-project-search]`)
		b.waitFor("explicit reopen resets search and retains both choices", `String(document.activeElement.value === '' && document.querySelectorAll('[data-project-choice][aria-pressed="true"]:not([hidden])').length === 2)`, "true")
	})
}

func TestBrowserFunctional_UnmarkedDropdownsConsumeOutsideClick(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		var content templ.Component
		switch r.URL.Path {
		case "/fixture/skills":
			content = SkillsContent(nil, true)
		case "/fixture/channels":
			content = SettingsContent(ChannelsSettingsView{})
		case "/fixture/automations":
			content = AutomationsContent(nil, "project")
		case "/fixture/chat":
			content = ChatContent(nil, nil, "project", nil, nil, nil, false, false, 20)
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err := layout.Base("Dropdowns", []models.Project{{ID: "project", Name: "Project"}}, "project").Render(templ.WithChildren(r.Context(), content), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	for _, tc := range []struct{ name, route, setup, trigger, panel string }{
		{"skills", "skills", "", `[aria-label="Add Skill"]`, `[aria-label="Add Skill"] + ul`},
		{"channels", "channels", "", `[aria-label="Add Channel"]`, `[aria-label="Add Channel"] + ul`},
		{"automations", "automations", "", `[aria-label="New Automation"]`, `[data-automation-new-menu]`},
		{"chat", "chat", "", `[aria-controls="chat-actions-menu"]`, `#chat-actions-menu`},
		{"filters", "skills", "", `[data-card-filters-button]`, `[data-card-filters-popover]`},
		{"user", "skills", `document.getElementById('sidebar-toggle').checked=true`, `#sidebar-user-menu-trigger`, `#sidebar-user-menu`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runComposerFocusCDP(t, chrome, server.URL+"/fixture/"+tc.route, "dropdown-"+tc.name, func(b *composerFocusCDP) {
				b.waitFor("page ready", `String(document.readyState==='complete' && typeof handleDropdownToggle==='function')`, "true")
				if tc.name == "user" {
					// Exercise the expanded sidebar on a narrow viewport.
					b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 900, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
					b.waitFor("expanded sidebar layout", `String(!document.documentElement.hasAttribute('data-shell-frame'))`, "true")
				}
				if tc.setup != "" {
					b.evaluate(tc.setup + `;'setup'`)
				}
				b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('ready'))))`)

				visible := `(()=>{const panel=document.querySelector('` + tc.panel + `');return panel.getClientRects().length>0 && getComputedStyle(panel).visibility==='visible' && getComputedStyle(panel).opacity!=='0'})()`
				// Focus and release must leave the menu closed until click.
				b.evaluate(`window.openingMenuTrigger=document.querySelector('` + tc.trigger + `'); openingMenuTrigger.scrollIntoView(); openingMenuTrigger.dispatchEvent(new PointerEvent('pointerdown',{bubbles:true,button:0,buttons:1})); openingMenuTrigger.dispatchEvent(new MouseEvent('mousedown',{bubbles:true,button:0,buttons:1})); openingMenuTrigger.focus(); openingMenuTrigger.dispatchEvent(new PointerEvent('pointerup',{bubbles:true,button:0})); 'released'`)
				b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('painted'))))`)
				b.waitFor("focus does not open menu", `String(!`+visible+`)`, "true")
				b.waitFor("opening click is not intercepted", `String((()=>{const r=openingMenuTrigger.getBoundingClientRect();const hit=document.elementFromPoint(r.x+r.width/2,r.y+r.height/2);return openingMenuTrigger.contains(hit) || JSON.stringify({rect:r,hit:hit&&hit.outerHTML.slice(0,400),backdrop:!!document.querySelector('#ov-menu-backdrop')?.getClientRects().length});})())`, "true")
				b.evaluate(`(()=>{const r=openingMenuTrigger.getBoundingClientRect();document.elementFromPoint(r.x+r.width/2,r.y+r.height/2).dispatchEvent(new MouseEvent('click',{bubbles:true,cancelable:true}));return 'clicked';})()`)
				b.waitFor("menu open", `String(`+visible+`)`, "true")
				assertMenuConsumesOutsideClick(b, `!`+visible)
				b.click(tc.trigger)
				b.waitFor("menu reopens", `String(`+visible+`)`, "true")
				assertMenuConsumesOutsideClick(b, `!`+visible)
				b.click(tc.trigger)
				b.waitFor("menu opens for keyboard dismissal", `String(`+visible+`)`, "true")
				b.evaluate(`document.querySelector('` + tc.panel + `').querySelector('button, input, select, a[href], [tabindex="0"]').focus();'focused item'`)
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape"}, nil)
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape"}, nil)
				b.waitFor("Escape closes menu and restores trigger focus", `String(!`+visible+` && document.activeElement===document.querySelector('`+tc.trigger+`'))`, "true")
				b.click(tc.trigger)
				b.waitFor("menu reopens after Escape", `String(`+visible+`)`, "true")

			})
		})
	}
}

func TestBrowserFunctional_AutomationViewSelectionRestoresMenuFocus(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	graph := models.AutomationLiveGraph{Automation: models.Automation{ID: "focus", Name: "Focus", LifecycleState: models.AutomationActive}, Version: models.AutomationVersion{ID: "saved"}, YAML: "schema_version: 1\nname: Focus\n"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/fixture" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err := layout.Base("Selection focus", nil, "project").Render(templ.WithChildren(r.Context(), AutomationLiveContent(graph, "project", true)), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/fixture", "automation-selection-focus", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(document.readyState==='complete' && !!document.querySelector('[data-automation-view-yaml]'))`, "true")
		for _, view := range []string{"yaml", "graph", "yaml"} {
			b.click(`[data-automation-live-menu] > button`)
			b.waitFor("menu reopened", `String(getComputedStyle(document.querySelector('[data-automation-live-menu] > ul')).visibility==='visible')`, "true")
			b.click(`[data-automation-view-` + view + `]`)
			b.waitFor("view selected", `document.querySelector('[data-automation-view-`+view+`]').getAttribute('aria-pressed')`, "true")
			b.waitFor("selection closes menu and restores focus", `String(document.activeElement===document.querySelector('[data-automation-live-menu] > button') && getComputedStyle(document.querySelector('[data-automation-live-menu] > ul')).visibility==='hidden')`, "true")
		}
	})
}

func TestBrowserFunctional_SettingsRefreshesConversationModels(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		projectID := r.URL.Query().Get("project_id")
		var content templ.Component
		switch r.URL.Path {
		case "/agents":
			content = templ.Raw(`<div id="agents-container">Agents</div>`)
		case "/providers":
			content = templ.Raw(`<div id="providers-container">Providers</div>`)
		case "/ui/model-favorites":
			w.Header().Set("Content-Type", "application/json")
			w.Write([]byte(`{}`))
			return
		case "/conversation/model-settings":
			if r.Method == http.MethodPost {
				w.WriteHeader(http.StatusNoContent)
			} else {
				w.Header().Set("Content-Type", "application/json")
				w.Write([]byte(`{"agent_id":"model","reasoning_effort":"","service_tier":""}`))
			}
			return
		case "/conversation/model-options":
			if r.URL.Query().Get("server_id") != "local" || (projectID != "project" && projectID != "") {
				t.Errorf("unexpected model catalog request: %s", r.URL)
			}
			content = components.ComposerModelOptions([]models.LLMConfig{
				{ID: "model", Name: "Test model", Provider: models.ProviderOpenAI, Model: "test"},
				{ID: "added", Name: "Added in Settings", Provider: models.ProviderOpenAI, Model: "added"},
			}, "model")
		case "/chat", "/tasks/picker-thread":
			content = components.ChatInputForm(components.ChatInputFormConfig{
				FormID: "picker-form", InputID: "picker-message", TargetID: "messages",
				PostEndpoint: "/chat/send", ProjectID: projectID, ShowModelSelector: true, ShowModeSelector: true,
				Agents:          []models.LLMConfig{{ID: "model", Name: "Test model", Provider: models.ProviderOpenAI, Model: "test"}},
				SelectedAgentID: "model",
			})
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/tasks/picker-thread" {
			content = templ.Join(templ.Raw(`<div id="task-thread-view" data-task-id="picker-thread" data-project-id="project">`), content, templ.Raw(`</div>`))
		}
		if r.Header.Get("HX-Request") == "true" || r.URL.Path == "/conversation/model-options" {
			if err := content.Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if err := layout.Base("Picker navigation", []models.Project{{ID: "project", Name: "Project"}}, projectID).Render(templ.WithChildren(r.Context(), content), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	for _, route := range []string{"/chat?project_id=project", "/tasks/picker-thread?project_id=project", "/chat?project_id=__all_projects__"} {
		t.Run(route, func(t *testing.T) {
			runComposerFocusCDP(t, chrome, server.URL+route, "settings-model-refresh", func(b *composerFocusCDP) {
				b.waitFor("composer ready", `String(document.readyState==='complete' && !!window.ovModelPicker && !!window.workspaceNavigation && !!document.querySelector('.chat-model-select'))`, "true")
				b.evaluate(`window.originalPicker=document.querySelector('.chat-model-select');document.getElementById('picker-message').value='Unsent draft';document.querySelector('[data-settings-entry]').click();'settings'`)
				b.waitFor("settings retains composer", `String(!!document.getElementById('agents-container') && !!window.originalPicker.closest('#settings-retained-workspace') && !document.querySelector('.htmx-settling,.htmx-swapping'))`, "true")
				b.evaluate(`document.querySelector('#appearance-settings-nav [data-nav-base="/providers"]').click();'providers'`)
				b.waitFor("providers settled", `String(!!document.getElementById('providers-container') && !document.querySelector('.htmx-settling,.htmx-swapping'))`, "true")
				b.waitFor("original model list is retained", `String(!window.originalPicker.parentElement.querySelector('li[data-value="added"]'))`, "true")
				b.evaluate(`document.querySelector('[data-settings-back]').click();'back'`)
				b.waitFor("model catalog refreshed", `String(!document.getElementById('settings-retained-workspace') && !!window.originalPicker.parentElement.querySelector('li[data-value="added"]'))`, "true")
				b.evaluate(`window.ovModelPicker.open(window.originalPicker);'open models'`)
				b.waitFor("new model visible in menu", `String(!document.getElementById('conversation-model-picker').hidden && document.querySelector('#conversation-model-picker [data-model="added"] .ov-mp-name')?.textContent==='added')`, "true")
				b.waitFor("draft and selection preserved", `String(document.querySelector('.chat-model-select')===window.originalPicker && window.originalPicker.dataset.currentValue==='model' && document.getElementById('picker-message').value==='Unsent draft')`, "true")
				b.evaluate(`document.querySelector('#conversation-model-picker [data-model="added"]').click();'choose added model'`)
				b.waitFor("new model can be selected", `document.querySelector('#picker-form [name="agent_id"]').value`, "added")

			})
		})
	}
}

func TestBrowserFunctional_SettingsAutomationDraft(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "first", Name: "First"}
	const editURL = "/automations/auto1/builder?project_id=first"
	const listURL = "/automations?project_id=first"
	var revision atomic.Int32
	var failSettings atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		var content templ.Component
		switch r.URL.Path {
		case "/agents":
			if failSettings.Swap(false) {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			content = templ.Raw(`<div id="agents-container">Agents</div>`)
		case "/automations":
			content = AutomationsContent(nil, project.ID)
		case "/automations/builder", "/automations/auto1/builder":
			page := models.AutomationBuilderPage{Source: "blank", UnsavedChanges: r.Method == http.MethodPost, YAML: "schema_version: 1\nname: Original\n"}
			page.Result.Candidate = models.AutomationDraftCandidate{SchemaVersion: 1, Name: "Original", AutomationType: "custom", AdapterKey: "custom", Nodes: []models.AutomationDraftNode{{Key: "first", Name: "First", Type: models.AutomationNodeAgentTask, Role: "task", Config: map[string]any{"prompt": "Details prompt"}}}}
			if r.URL.Path == "/automations/auto1/builder" {
				page.AutomationID = "auto1"
			}
			if revision.Load() > 0 {
				page.Result.Candidate.Name = "Updated on server"
			}
			content = AutomationBuilderContent(page, project.ID)
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Header.Get("HX-Request") == "true" {
			if err := content.Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if err := layout.Base("Automations", []models.Project{project}, project.ID).Render(templ.WithChildren(r.Context(), content), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	for _, scenario := range []string{"yaml", "name", "new", "blank", "unchanged", "retry"} {
		t.Run(scenario, func(t *testing.T) {
			revision.Store(0)
			url := editURL
			if scenario == "new" {
				url = listURL
			} else if scenario == "blank" {
				url = "/automations/builder?project_id=first"
			}
			runComposerFocusCDP(t, chrome, server.URL+url, "settings-automation-"+scenario, func(b *composerFocusCDP) {
				b.waitFor("ready", `String(document.readyState==='complete' && !!window.workspaceNavigation)`, "true")
				if scenario == "new" {
					b.evaluate(`document.querySelector('[data-automation-new-custom]').click();'new'`)
				}
				b.waitFor("builder", `String(!!document.querySelector('#automation-builder')?.hasUnsavedAutomationChanges && !document.querySelector('.htmx-settling'))`, "true")
				b.evaluate(`window.originalBuilder=document.getElementById('automation-builder');'ready'`)
				switch scenario {
				case "yaml", "retry":
					b.evaluate(`document.querySelector('[data-automation-view-yaml]').click();var field=document.querySelector('[data-automation-yaml-editor]');field.value+='\n# unsaved';field.dispatchEvent(new Event('input',{bubbles:true}));'edited'`)
				case "name":
					b.evaluate(`var field=document.querySelector('[data-automation-name]');field.value='Edited name';field.dispatchEvent(new Event('input',{bubbles:true}));'renamed'`)
				}
				if got := b.evaluate(`String(originalBuilder.hasUnsavedAutomationChanges())`); got != strconv.FormatBool(scenario != "unchanged" && scenario != "blank") {
					t.Fatalf("unexpected initial dirty state %s", got)
				}
				if scenario == "retry" {
					failSettings.Store(true)
					b.call("Network.enable", map[string]any{}, nil)
					b.call("Network.setBlockedURLs", map[string]any{"urls": []string{"*/agents?*"}}, nil)
				}
				b.evaluate(`document.querySelector('[data-settings-entry]').click();'settings'`)
				if scenario == "retry" {
					b.waitFor("connection failure", `document.querySelector('[data-page-load-error] span')?.textContent || ''`, "Connection failed")
					b.call("Network.setBlockedURLs", map[string]any{"urls": []string{}}, nil)
					for _, message := range []string{"Connection failed", "HTTP 503"} {
						b.waitFor("ready to retry", `!document.querySelector('.htmx-settling,.htmx-swapping') && document.querySelector('[data-page-load-error] button:enabled') ? document.querySelector('[data-page-load-error] span').textContent : ''`, message)
						b.evaluate(`document.querySelector('[data-page-load-error] button').click();'retry'`)
					}
				}
				b.waitFor("Settings", `String(!!document.querySelector('#agents-container')&&!document.querySelector('.htmx-settling'))`, "true")
				revision.Store(1)
				if scenario == "name" {
					b.evaluate(`history.back();'browser back'`)
				} else {
					b.evaluate(`document.querySelector('[data-settings-back]').click();'back'`)
				}
				b.waitFor("return to automation", `!document.getElementById('settings-retained-workspace')&&!document.querySelector('.htmx-settling,.htmx-swapping') ? location.pathname+location.search : ''`, url)
				if scenario == "unchanged" {
					b.waitFor("fresh saved automation", `document.querySelector('[data-automation-name]')?.value`, "Updated on server")
					return
				}
				if got := b.evaluate(`String(originalBuilder===document.getElementById('automation-builder') && originalBuilder.offsetHeight>0)`); got != "true" {
					t.Fatal("lost unsaved automation on return from Settings")
				}
				if scenario == "yaml" || scenario == "retry" {
					b.waitFor("YAML draft", `String(field.offsetHeight>0 && field.value.endsWith('# unsaved'))`, "true")
				}
				if scenario == "name" {
					b.waitFor("name draft", `field.value`, "Edited name")
				}
			})
		})
	}
}

func TestBrowserFunctional_SettingsNewTaskDraft(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "first", Name: "First"}
	var failSettings atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		var content templ.Component
		switch r.URL.Path {
		case "/agents":
			if failSettings.Swap(false) {
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
				return
			}
			content = templ.Raw(`<div id="agents-container">Agents</div>`)
		case "/servers":
			w.Header().Set("HX-Reswap", "none")
			http.Error(w, "denied", http.StatusForbidden)
			return
		case "/skills":
			http.NotFound(w, r)
			return
		case "/tasks/new":
			if r.URL.Query().Has("model_options") || r.URL.Query().Has("agent_options") {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			content = NewTaskContent(&project, nil, nil, project)
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Header.Get("HX-Request") != "true" {
			content = NewTask([]models.Project{project}, &project, nil, nil)
		}
		if err := content.Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	for _, scenario := range []string{"back", "browser-back", "retry", "denied"} {
		t.Run(scenario, func(t *testing.T) {
			runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?project_id=first", "settings-new-task-"+scenario, func(b *composerFocusCDP) {
				b.waitFor("ready", `String(document.readyState==='complete' && !!window.workspaceNavigation)`, "true")
				b.evaluate(`if(!document.querySelector('[data-detail-editor="goal"]').offsetHeight) document.querySelector('#task-details-opener').click();'open'`)
				b.click(`[data-detail-editor="goal"]`)
				b.typeText("A draft goal")
				b.click(`#task-detail-text-editor[open] [type="submit"]`)
				b.click(`[data-detail-property="category"]`)
				b.click(`#task-property-picker:popover-open [data-options="category"] [data-value="backlog"]`)
				b.evaluate(`const files=new DataTransfer();
					files.items.add(new File(['example'],'draft.txt',{type:'text/plain'}));
					const file=document.getElementById('task-thread-form-file-input');
					file.files=files.files;file.dispatchEvent(new Event('change',{bubbles:true}));
					const msg=document.getElementById('task-message-input');
					msg.value='draft text';msg.dispatchEvent(new Event('input',{bubbles:true}));'ready'`)
				// Verify the values Send would submit, including controls outside the form.
				const draft = `(()=>{const data=new FormData(document.getElementById('task-thread-form'));
					return JSON.stringify([data.get('category'),data.get('goal'),data.get('message'),document.getElementById('main-content').innerText.includes('draft.txt')])})()`
				const want = `["backlog","A draft goal","draft text",true]`
				b.waitFor("draft before Settings", draft, want)
				failSettings.Store(scenario == "retry")
				b.evaluate(`document.querySelector('[data-settings-entry]').click();'settings'`)
				if scenario == "retry" {
					b.waitFor("Settings unavailable", `!document.querySelector('.htmx-settling,.htmx-swapping') && document.querySelector('[data-page-load-error] button:enabled') ? document.querySelector('[data-page-load-error] span').textContent : ''`, "HTTP 503")
					b.evaluate(`document.querySelector('[data-page-load-error] button').click();'retry'`)
				}
				b.waitFor("Settings", `String(!!document.querySelector('#agents-container')&&!document.querySelector('.htmx-settling'))`, "true")
				if scenario == "denied" {
					for _, failure := range []struct{ route, status string }{{"/servers", "HTTP 403"}, {"/skills", "HTTP 404"}} {
						b.click(`#appearance-settings-nav [data-nav-base="` + failure.route + `"]`)
						b.waitFor("Settings error", `document.querySelector('.htmx-settling,.htmx-swapping') ? '' : document.querySelector('[data-page-load-error] span')?.textContent || ''`, failure.status)
						if b.evaluate(`String(document.querySelector('#appearance-settings-nav [data-settings-back]').offsetWidth > 0 && !document.querySelector('[data-page-load-error] button'))`) != "true" {
							t.Fatalf("expected visible Settings Back and no retry after %s", failure.status)
						}
					}
					b.click(`#appearance-settings-nav [data-settings-back]`)
				} else if scenario == "browser-back" {
					b.evaluate(`history.back();'back'`)
				} else {
					b.evaluate(`document.querySelector('[data-settings-back]').click();'back'`)
				}
				b.waitFor("New Task", `String(location.pathname==='/tasks/new' && !document.querySelector('#settings-retained-workspace,.htmx-settling,.htmx-swapping') && !!document.getElementById('task-thread-form'))`, "true")
				if got := b.evaluate(draft); got != want {
					t.Fatalf("New Task draft after Settings = %s, want %s", got, want)
				}
			})
		})
	}
}

func (b *composerFocusCDP) pressMenuKey(key string, code int) {
	b.t.Helper()
	for _, event := range []string{"keyDown", "keyUp"} {
		b.call("Input.dispatchKeyEvent", map[string]any{"type": event, "key": key, "code": key, "windowsVirtualKeyCode": code}, nil)
	}
}

func TestBrowserFunctional_AccountOrganizationMenu(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var extraMemberships atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/auth/me":
			w.Header().Set("Content-Type", "application/json")
			extra := ""
			if count := extraMemberships.Load(); count > 0 {
				extra = `,{"id":"acme","name":"Acme Corp","role":"member"}`
				for i := int32(2); i <= count; i++ {
					extra += fmt.Sprintf(`,{"id":"team-%d","name":"Team.%d","role":"member"}`, i, i)
				}
			}
			w.Write([]byte(`{"authenticated":true,"username":"alice","org_id":"default","org_name":"My Organization","org_menu":{"memberships":[{"id":"default","name":"My Organization","role":"owner"}` + extra + `]}}`))
		case "/fixture/account":
			projects := []models.Project{{ID: "p1", Name: "Alpha"}, {ID: "p2", Name: "Beta"}}
			if err := layout.Base("Account", projects, "p1").Render(templ.WithChildren(r.Context(), SkillsContent(nil, true)), w); err != nil {
				t.Error(err)
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/fixture/account", "account-org-menu", func(b *composerFocusCDP) {
		press := b.pressMenuKey
		refresh := func(extra int32) {
			t.Helper()
			extraMemberships.Store(extra)
			b.evaluateAwait(`window.refreshAccount().then(()=>'refreshed')`)
			// A transport disconnect can supersede this request before it renders.
			b.waitFor("updated memberships", `String(orgList.children.length)`, strconv.Itoa(int(extra)+1))
		}
		b.waitFor("membership loaded", `String(document.querySelectorAll('#account-org-list .ov-menu-row').length)`, "1")
		b.evaluate(`window.orgSearch=document.querySelector('#account-org-search');window.orgList=document.querySelector('#account-org-list');'ready'`)
		b.click("#sidebar-user-menu-trigger")
		b.waitFor("disabled create action and no search", `String(!orgSearch.getClientRects().length && document.activeElement !== orgSearch && document.querySelector('#account-org-create:disabled').getClientRects().length>0)`, "true")
		press("ArrowUp", 38)
		b.waitFor("up reaches the last action without search", `document.activeElement.id`, "sidebar-logout-label")
		press("ArrowDown", 40)
		b.waitFor("down wraps to the first organization", `document.activeElement.dataset.orgId`, "default")
		press("Escape", 27)
		b.waitFor("escape restores avatar focus", `document.activeElement.id`, "sidebar-user-menu-trigger")
		refresh(1)
		b.click("#sidebar-user-menu-trigger")
		b.typeText(" AcME ")
		b.waitFor("matching organization only", `document.querySelector('#account-org-list').innerText.includes('My Organization')?'unfiltered':document.querySelector('#account-org-list .ov-menu-row:not([hidden]) .account-menu-organization')?.textContent`, "Acme Corp")
		press("ArrowUp", 38)
		b.waitFor("only the matching organization receives focus", `document.activeElement.dataset.orgId`, "acme")
		press("ArrowDown", 40)
		b.waitFor("filtered navigation wraps within matches", `document.activeElement.dataset.orgId`, "acme")
		b.evaluate(`orgSearch.focus();orgSearch.value='missing';orgSearch.dispatchEvent(new Event('input'));'filtered'`)
		b.waitFor("empty results", `String(!document.querySelector('#account-org-empty').hidden)`, "true")
		press("ArrowDown", 40)
		b.waitFor("empty search keeps focus", `document.activeElement.id`, "account-org-search")
		b.evaluate(`document.querySelector('#sidebar-user-menu-trigger').click();document.querySelector('#sidebar-user-menu-trigger').click();'reopened'`)
		b.waitFor("search reset", `String(orgSearch.value==='' && document.querySelectorAll('#account-org-list .ov-menu-row:not([hidden])').length===2)`, "true")
		refresh(40)
		b.typeText(" TeAm. ")
		press("ArrowUp", 38)
		b.waitFor("last match scrolled into view", `String(document.activeElement.dataset.orgId==='team-40' && orgList.scrollTop>0)`, "true")
		b.evaluate(`window.orgScroll=orgList.scrollTop;'saved'`)
		refresh(41)
		b.waitFor("refresh preserves query, focus and scroll", `String(orgSearch.value===' TeAm. ' && orgList.scrollTop===orgScroll && document.activeElement.dataset.orgId==='team-40' && orgList.querySelectorAll('button:not([hidden])').length===40)`, "true")
		refresh(1)
		b.waitFor("removed organization returns focus to the filtered search", `String(document.activeElement===orgSearch && orgSearch.value===' TeAm. ' && !document.querySelector('#account-org-empty').hidden)`, "true")
		b.evaluate(`window.orgMenuClicks=0;document.querySelector('#sidebar-user-menu').addEventListener('click',()=>orgMenuClicks++,true);'ready'`)
		press("Enter", 13)
		b.waitFor("empty search cannot activate an account action", `String(orgMenuClicks===0 && document.activeElement===orgSearch)`, "true")
		refresh(0)
		b.waitFor("hidden search clears its filter and returns focus to the menu", `String(orgSearch.hidden && !orgSearch.value && document.activeElement.id==='sidebar-user-menu' && orgList.querySelector('[data-org-id="default"]').checkVisibility())`, "true")
		press("Enter", 13)
		b.waitFor("fallback does not activate an action", `String(orgMenuClicks)`, "0")
		press("Escape", 27)
		refresh(1)
		background := func(selector string) string {
			return `getComputedStyle(document.querySelector('` + selector + `')).backgroundColor`
		}
		hover := func(selector string) {
			t.Helper()
			var x, y float64
			point := b.evaluate(`(() => {
				const r = document.querySelector('` + selector + `').getBoundingClientRect();
				return [r.left+r.width/2, r.top+r.height/2].join(' ');
			})()`)
			if _, err := fmt.Sscan(point, &x, &y); err != nil {
				t.Fatal(err)
			}
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": y}, nil)
			b.waitFor("hover "+selector, `String(document.querySelector('`+selector+`').matches(':hover'))`, "true")
		}
		for _, view := range []struct {
			width int
			theme string
		}{{1280, "indigo"}, {1280, "dark"}, {900, "light"}} {
			b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": view.width, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
			b.evaluate(`window.openVibelyThemes.apply('openvibely-` + view.theme + `');document.getElementById('sidebar-toggle').checked=true;'ready'`)
			b.waitFor("avatar menu layout", `String(document.documentElement.hasAttribute('data-shell-frame'))`, strconv.FormatBool(view.width > 1024))
			b.evaluate(`document.getElementById('project-selector-trigger').click();'opened'`)
			b.waitFor("project picker open", `String(document.getElementById('project-selector-dialog').open)`, "true")
			const searchStyle = `(() => {
				const input = document.activeElement;
				const style = getComputedStyle(input);
				const row = getComputedStyle(input.closest('.ov-menu-search'));
				return [style.borderBottom, style.outlineStyle, style.boxShadow, row.borderBottom].join('|');
			})()`
			b.waitFor("project search focused", `document.activeElement.id`, "project-selector-search")
			focusedSearch := b.evaluate(searchStyle)
			const otherProject = `[data-project-selector-option][data-project-id="p2"]`
			press("ArrowDown", 40)
			b.waitFor("project keyboard highlight without title bar outline in "+view.theme, `String(document.activeElement.matches('`+otherProject+`:focus-visible') && getComputedStyle(document.activeElement).outlineStyle === 'none')`, "true")
			hover(otherProject)
			selected := b.evaluate(background(`[data-project-selector-option][aria-selected="true"]`))
			hovered := b.evaluate(background(otherProject))
			b.evaluate(`document.getElementById('project-selector-dialog').close();'closed'`)

			b.click("#sidebar-user-menu-trigger")
			b.waitFor("organization search focused on open in "+view.theme, `document.activeElement.id`, "account-org-search")
			b.click("#account-org-search")
			b.waitFor("clicked search matches project picker in "+view.theme, searchStyle, focusedSearch)
			b.waitFor("avatar dividers match search in "+view.theme, `(() => {
				const divider = getComputedStyle(orgSearch.closest('.ov-menu-search')).borderBottom;
				const style = selector => getComputedStyle(document.querySelector(selector));
				return String(style('.account-menu-profile').borderBottom === divider &&
					style('#account-menu-membership').borderBottom === divider &&
					style('#sidebar-user-menu li:has(> #account-org-create)').borderTop === divider &&
					style('.account-menu-logout').borderTop === divider);
			})()`, "true")
			const currentOrg = `#account-org-list [data-org-id="default"][aria-current="true"]`
			const otherOrg = `#account-org-list [data-org-id="acme"][aria-current="false"]`
			b.waitFor("no organization checkmark in "+view.theme, `getComputedStyle(document.querySelector('`+currentOrg+`'), '::after').content`, "none")
			b.waitFor("selection matches project picker in "+view.theme, background(currentOrg), selected)
			press("Tab", 9)
			b.waitFor("Tab reaches Acme before the active My Organization in "+view.theme, `document.activeElement.dataset.orgId`, "acme")
			press("Tab", 9)
			b.waitFor("Tab visibly focuses the selected organization in "+view.theme, `String(document.activeElement.matches('`+currentOrg+`:focus-visible') && getComputedStyle(document.activeElement).backgroundImage !== 'none')`, "true")
			b.click("#account-org-search")
			idle := b.evaluate(background(otherOrg))
			if idle == hovered || selected == hovered || idle == selected {
				t.Fatalf("%s needs distinct row colors, got idle %s, hover %s, selection %s", view.theme, idle, hovered, selected)
			}
			hover(otherOrg)
			b.waitFor("hover matches project picker in "+view.theme, background(otherOrg), hovered)
			hover(currentOrg)
			b.waitFor("hover clears on exit in "+view.theme, background(otherOrg), idle)
			b.waitFor("hover preserves selection in "+view.theme, background(currentOrg), selected)
			b.waitFor("matching action icons in "+view.theme, `String(['[data-settings-entry]', '[data-nav-base="/organization"]'].every(selector=>{
				const icon=document.querySelector('#sidebar-user-menu '+selector+' svg').getBoundingClientRect();
				return icon.width===16 && icon.height===16;
			}))`, "true")
			press("ArrowUp", 38)
			b.waitFor("arrow moves to the organization before the current one in "+view.theme, `document.activeElement.dataset.orgId`, "acme")
			b.waitFor("keyboard highlight matches hover in "+view.theme, background(otherOrg), hovered)
			press("ArrowDown", 40)
			b.waitFor("arrow returns to current organization", `document.activeElement.dataset.orgId`, "default")
			press("ArrowDown", 40)
			b.waitFor("account actions follow organizations", `document.activeElement.dataset.navBase`, "/settings/account")
			press("Tab", 9)
			b.waitFor("Settings follows Personal account", `String(document.activeElement.matches('[data-settings-entry]'))`, "true")
			press("ArrowDown", 40)
			b.waitFor("arrow skips disabled create action", `document.activeElement.dataset.navBase`, "/organization")
			press("Escape", 27)
			b.waitFor("menu dismissed", `String(!document.querySelector('#sidebar-user-menu').matches(':popover-open'))`, "true")
		}
	})
}
