package pages

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_TaskDetailPropertyEditors(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "details-project", Name: "Details"}
	agents := []models.LLMConfig{{ID: "model-1", Name: "Example model"}, {ID: "model-2", Name: "Initial model", IsDefault: true}}
	var tag atomic.Value
	tag.Store("")
	var autoMerge atomic.Bool
	var priority atomic.Int32
	priority.Store(2)
	events := make(chan string, 8)
	var sequence atomic.Int32
	publishInspector := func(priority int, tag models.TaskTag) {
		events <- fmt.Sprintf(`{"type":"task_state","scope":"details-project","sequence":%d,"snapshot":true,"tasks":{"details-task":{"project_id":"details-project","priority":%d,"tag":%q,"tag_value":%q,"tag_class":%q,"title":"Task","category":"completed","status":"completed","status_label":"Completed"}}}`, sequence.Add(1), priority, components.TagLabel(tag), tag, components.TagBadgeClass(tag))
	}
	var liveSavedTask, rejectMention, rejectStale atomic.Bool
	server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks/sidebar" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		task := &models.Task{ID: "details-task", ProjectID: project.ID, Title: "Task", Prompt: "Original prompt", Status: models.StatusCompleted, Category: models.CategoryCompleted, Tag: models.TaskTag(tag.Load().(string)), Priority: int(priority.Load()), AutoMerge: autoMerge.Load(), MergeTargetBranch: "release", WorktreeBranch: "task/example"}
		var component templ.Component
		switch r.URL.Path {
		case "/events/ws":
			if !liveSavedTask.Load() {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			serveBrowserLiveSnapshots(w, r, events, false, true, nil)
			return
		case "/api/tasks/tags":
			fmt.Fprint(w, `["From Another Task", "feat", "ΟΣ"]`)
			return
		case "/tasks/new":
			if r.URL.Query().Get("model_options") == "1" {
				component = components.ComposerModelOptions(agents, "")
				break
			}
			if r.URL.Query().Get("agent_options") == "1" {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `[]`)
				return
			}
			component = NewTask([]models.Project{project}, &project, agents, nil)
		case "/tasks/details-task":
			if r.Header.Get("HX-Request") == "true" {
				component = TaskDetailContent(task, nil, nil, nil, agents, nil, nil, "details", nil)
			} else {
				component = TaskDetailPage([]models.Project{project}, task, nil, nil, nil, agents, nil, nil, "details", nil)
			}
		case "/breadcrumb-selectors/tasks":
			if r.FormValue("project_id") == "__repo_1234567890abcdef" {
				items := []models.BreadcrumbSelectorItem{{ID: "r-1234567890abcdef-t2", Name: "Remote task", ProjectID: "r-1234567890abcdef-peer"}}
				component = components.BreadcrumbSelectorResults("Task", "", items, false, true, r.FormValue("project_id"))
				break
			}
			if r.FormValue("project_id") != project.ID {
				http.Error(w, "missing project", http.StatusBadRequest)
				return
			}
			items := []models.BreadcrumbSelectorItem{{ID: "t1", Name: "Tab expansion"}}
			if r.FormValue("people") == "1" {
				component = components.MentionResults([]models.MentionPerson{{UserID: "person1", Username: "alice", DisplayName: "Alice"}}, items, false, project.ID)
			} else {
				component = components.BreadcrumbSelectorResults("Task", "", items, false, false, project.ID)
			}
		case "/api/tasks/git-branches":
			fmt.Fprint(w, `["task/example","release"]`)
			return
		case "/tasks/details-task/worktree":
			component = WorktreeInfoPanel(task)
		case "/tasks/details-task/detail-status":
			component = TaskDetailMetrics(task, models.TaskExecutionMetrics{}, agents, "")
		case "/tasks/details-task/details/property":
			if r.FormValue("field") == "tag" {
				normalized, err := models.NormalizeTaskTag(r.FormValue("value"))
				if err != nil {
					http.Error(w, err.Error(), 400)
					return
				}
				tag.Store(string(normalized))
				task.Tag = normalized
			} else if r.FormValue("field") == "priority" {
				priority.Store(4)
				task.Priority = 4
			} else if r.FormValue("field") == "git_auto_action" {
				autoMerge.Store(r.FormValue("value") == "merge")
				task.AutoMerge = autoMerge.Load()
				component = TaskAutoMergePanel(task)
			} else if r.FormValue("field") == "merge_target_branch" {
				task.MergeTargetBranch = r.FormValue("value")
				component = TaskAutoMergePanel(task)
			} else if r.FormValue("field") == "prompt" {
				if rejectStale.Swap(false) {
					if r.FormValue("original_prompt") != "Updated prompt" {
						t.Error("missing original prompt")
					}
					http.Error(w, "This task changed", http.StatusConflict)
					return
				}
				if rejectMention.Swap(false) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"message":"@alice is no longer available in this project. Remove the mention or select another person."}`)
					return
				}
				task.Prompt = strings.TrimSpace(r.FormValue("value"))
				component = TaskPromptPanel(task)
			} else {
				http.Error(w, "invalid field", 400)
				return
			}
			if component == nil {
				publishInspector(task.Priority, task.Tag)
				w.WriteHeader(http.StatusOK)
				return
			}
		case "/tasks/details-task/goal/pause":
			component = TaskGoalPanel(task.ID, &models.TaskGoal{Objective: "Saved goal", Status: models.TaskGoalStatusPaused})
		case "/tasks/details-task/goal/resume":
			component = TaskGoalPanel(task.ID, &models.TaskGoal{Objective: "Saved goal", Status: models.TaskGoalStatusActive})
		case "/tasks/details-task/goal/clear":
			component = TaskGoalPanel(task.ID, nil)
		case "/tasks/details-task/goal":
			component = TaskGoalPanel(task.ID, &models.TaskGoal{Objective: r.FormValue("goal"), Status: models.TaskGoalStatusActive})
		case "/tasks/details-task/thread":
			fmt.Fprint(w, `<div style="display:flex;flex-direction:column;flex:1;min-height:0"><form id="task-thread-form" style="margin-top:auto;padding:16px"><ov-editor name="message">Retained draft</ov-editor></form></div>`)
			return
		case "/tasks/details-task/changes/summary":
			fmt.Fprint(w, `{"files":0}`)
			return
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err := component.Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}), liveSavedTask.Load)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?tab=details", "detail-properties", func(b *composerFocusCDP) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1500, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("draft details", `String(document.getElementById('task-details-panel') && !document.getElementById('task-details-panel').hidden)`, "true")
		assertTabGutters := func() {
			for _, tab := range []string{"details", "schedules", "chaining", "attachments", "lifecycle", "details"} {
				b.click("#inspector-tab-" + tab)
				check := fmt.Sprintf(`(function(){var panel=document.getElementById('task-details-panel'),tab=document.getElementById('tab-%s'),content=tab.id==='tab-details'?tab.querySelector('[data-detail-property="priority"]').firstElementChild:tab.id==='tab-chaining'?tab.querySelector('[data-workspace-role="task-chain-panel"]'):tab.querySelector(':scope > :not([hidden])');return String(content.checkVisibility() && Math.abs(content.getBoundingClientRect().left-panel.getBoundingClientRect().left-25)<1)})()`, tab)
				b.waitFor("aligned "+tab+" content", check, "true")
				b.evaluate(`document.activeElement.blur(); window.dispatchEvent(new Event('blur')); 'blurred'`)
				b.waitFor("aligned "+tab+" after blur", check, "true")
				b.evaluate(`window.dispatchEvent(new Event('focus')); 'focused'`)
				b.waitFor("aligned "+tab+" after focus", check, "true")
			}
		}
		assertTabGutters()
		addVisible := `String(document.querySelector('[data-custom-tag]').checkVisibility())`
		setSearch := func(query string) {
			b.evaluate(fmt.Sprintf(`var search=document.querySelector('#task-property-picker .ov-menu-search input'); search.value=%q; search.dispatchEvent(new Event('input')); 'filtered'`, query))
		}
		tagArrow := `.task-tag-row label[for="task-tag-picker-trigger"]`
		b.waitFor("tag arrow aligns with priority arrow", `String(Math.abs(document.querySelector('.task-tag-row label').getBoundingClientRect().left - document.querySelector('[data-detail-property="priority"] > :last-child').getBoundingClientRect().left) < 1)`, "true")
		assertPickerFade := func() {
			t.Helper()
			b.waitFor("open picker fades its row background", `(()=>{
			 const row=document.querySelector('[data-detail-property][aria-expanded="true"]')?.closest('.inspector-property-row');
			 if(!row)return 'false';
			 const style=getComputedStyle(row);
			 return String(style.backgroundColor==='rgba(0, 0, 0, 0)' && (matchMedia('(prefers-reduced-motion: reduce)').matches || style.transitionDuration.startsWith('0.42s')));
			})()`, "true")
		}
		b.click(tagArrow)
		assertPickerFade()
		b.waitFor("existing draft refreshes tags from other tasks", `String(!!document.querySelector('[data-custom-option][data-value="From Another Task"]'))`, "true")
		b.evaluate(`document.documentElement.style.setProperty('--bc','0.8 0 0');'ready'`)
		b.wheel(`[data-custom-option][data-value="From Another Task"]`, 0)
		b.evaluate(`window.freshTagHover=getComputedStyle(document.querySelector('[data-custom-option][data-value="From Another Task"]')).backgroundColor;'saved'`)
		b.wheel(`[data-options="tag"] [data-value="feature"]`, 0)
		b.waitFor("async tags share hover styling", `String(window.freshTagHover===getComputedStyle(document.querySelector('[data-options="tag"] [data-value="feature"]')).backgroundColor && window.freshTagHover!=='rgba(0, 0, 0, 0)')`, "true")
		b.clickMenuBackdrop(`[data-detail-property="tag"]`)
		b.evaluate(`window.originalTagFetch=window.fetch; window.fetch=(url,...args)=>String(url).includes('/api/tasks/tags?') ? new Promise(resolve=>window.failTagRefresh=()=>resolve(new Response(null,{status:503}))) : window.originalTagFetch(url,...args); 'delayed'`)
		b.click(`[data-detail-property="tag"]`)
		previousOption := `String(!!document.querySelector('[data-custom-option][data-value="From Another Task"]'))`
		b.waitFor("old tags cleared before refresh completes", previousOption, "false")
		setSearch("feat")
		b.waitFor("loading spinner centered", `String((() => { const spinner = document.querySelector('[data-tag-loading] .loading-spinner'); const bounds = spinner.getBoundingClientRect(), row = spinner.parentElement.getBoundingClientRect(); return spinner.checkVisibility() && Math.abs(bounds.left + bounds.width / 2 - row.left - row.width / 2) < 1; })())`, "true")
		b.waitFor("partial Feature hidden during refresh", `String(document.querySelector('[data-options="tag"] [data-value="feature"]').checkVisibility())`, "false")
		b.waitFor("pending refresh hides Add", addVisible, "false")
		emptyVisible := `String(document.querySelector('#task-property-picker [data-picker-empty]').checkVisibility())`
		b.waitFor("loading tags suppresses No matches", emptyVisible, "false")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
		b.waitFor("Enter during refresh leaves draft tag empty", `document.querySelector('[data-draft-property="tag"]').value`, "")
		b.evaluate(`window.failTagRefresh(); window.fetch=window.originalTagFetch; 'failed'`)
		b.waitFor("refresh error shown", `document.querySelector('#task-property-picker [data-property-error]').textContent`, "Could not refresh project tags.")
		b.waitFor("failed refresh keeps stale options out", previousOption, "false")
		b.waitFor("failed refresh keeps Add hidden", addVisible, "false")
		b.clickMenuBackdrop(`[data-detail-property="tag"]`)
		b.click(`[data-detail-property="tag"]`)
		b.waitFor("reopen fetches fresh options", previousOption, "true")
		b.waitFor("empty search hides Add", addVisible, "false")
		for _, query := range []string{"ΟΣ", "ος", "οσ"} {
			setSearch(query)
			b.waitFor("sigma spelling matches existing tag", addVisible, "false")
			b.waitFor("sigma spelling highlights original tag", `document.querySelector('#task-property-picker [data-active]').dataset.value`, "ΟΣ")
		}
		setSearch("fea")
		b.waitFor("partial match offers Add", addVisible, "true")
		b.waitFor("Add is a regular button", `String(document.querySelector('[data-custom-tag]').hasAttribute('aria-pressed'))`, "false")
		b.waitFor("partial match keeps Feature", `String(document.querySelector('[data-options="tag"] [data-value="feature"]').checkVisibility())`, "true")
		setSearch(" FEATURE ")
		b.waitFor("exact match hides Add", addVisible, "false")
		setSearch(" FeAt ")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
		b.waitFor("Enter selects exact tag ahead of Feature", `document.querySelector('[data-draft-property="tag"]').value`, "feat")
		b.click(`[data-detail-property="tag"]`)
		b.waitFor("project tags loaded after reopening", previousOption, "true")
		b.waitFor("selected tag appears once", `String(document.querySelectorAll('[data-custom-option][data-value="feat"]').length)`, "1")
		setSearch("feat")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowUp"}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
		b.waitFor("arrow selection overrides exact tag", `document.querySelector('[data-draft-property="tag"]').value`, "feature")
		b.click(`[data-detail-property="tag"]`)
		setSearch("None")
		b.waitFor("None can be added", addVisible, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
		b.waitFor("None assigned as a tag", `document.querySelector('[data-draft-property="tag"]').value`, "None")
		b.click(`[data-detail-property="tag"]`)
		setSearch("NONE")
		b.waitFor("existing None tag is highlighted", `document.querySelector('#task-property-picker [data-active]')?.dataset.value || ''`, "None")
		setSearch(" Docs/Security ")
		b.waitFor("new tag can be added after refresh", addVisible, "true")
		b.waitFor("creation action suppresses No matches", emptyVisible, "false")
		b.waitFor("no divider below lone Add action", `getComputedStyle(document.querySelector('#task-property-picker .ov-menu-create-row')).borderBottomWidth`, "0px")

		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
		b.waitFor("draft custom tag", `document.querySelector('[data-draft-property="tag"]').value`, "Docs/Security")
		b.waitFor("draft custom tag uses primary badge", `document.querySelector('[data-tag-badge].badge-primary [data-property-label]')?.textContent`, "Docs/Security")
		b.waitFor("remove icon centered inside badge", `String((() => {
 const btn = document.querySelector('[data-remove-tag]'), box = btn.getBoundingClientRect(), icon = btn.querySelector('svg').getBoundingClientRect();
 return Math.abs(icon.left + icon.width/2 - box.left - box.width/2) < 1 && Math.abs(icon.top + icon.height/2 - box.top - box.height/2) < 1 && btn.parentElement.getBoundingClientRect().right - box.right >= 2;
})())`, "true")
		b.click(`[data-detail-property="tag"]`)
		b.waitFor("custom tag retained on reopen", `String(document.querySelector('.ov-menu-list [data-options="tag"] [data-value="Docs/Security"]').checkVisibility())`, "true")
		setSearch("docs/SECURITY")
		b.waitFor("case-insensitive custom match hides Add", addVisible, "false")
		b.waitFor("matched tag keeps capitalization", `document.querySelector('.ov-menu-list [data-value="Docs/Security"]:not([hidden])').textContent`, "Docs/Security")
		setSearch("")
		b.clickMenuBackdrop(`[data-detail-property="tag"]`)
		b.click(`[data-remove-tag]`)
		b.waitFor("draft tag cleared", `document.querySelector('[data-draft-property="tag"]').value`, "")
		b.waitFor("default model label matches composer", `String(document.querySelector('[data-detail-property="agent_id"] [data-property-label]').textContent.trim()==='Initial model' && document.getElementById('task-thread-form-agent-select').textContent.includes('Initial model') && document.getElementById('task-thread-form-agent-id').value==='model-2')`, "true")
		b.waitFor("property highlight clears panel edges", `(function(){var row=document.querySelector('[data-detail-property="priority"]').getBoundingClientRect(),panel=document.getElementById('task-details-panel').getBoundingClientRect();return String(row.left-panel.left>=12 && panel.right-row.right>=12)})()`, "true")
		b.waitFor("property highlight inset", `(function(){var row=document.querySelector('[data-detail-property="priority"]'),text=row.firstElementChild;return String(Math.abs(text.getBoundingClientRect().left-row.getBoundingClientRect().left-12)<1 && getComputedStyle(row).paddingRight==='12px')})()`, "true")
		b.clickRightEdge(`[data-detail-property="priority"]`)
		assertMenuConsumesOutsideClick(b, `!document.getElementById('task-property-picker').matches(':popover-open')`)
		b.click(`[data-detail-property="priority"]`)
		setSearch(".*")
		b.waitFor("no literal priority match", emptyVisible, "true")
		setSearch("urg")
		b.waitFor("priority results replace empty message", emptyVisible, "false")
		b.waitFor("priority search filters only priority options", `String(document.querySelector('[data-options="priority"] [data-value="2"]').hidden && !document.querySelector('[data-options="agent_id"] [data-value="model-1"]').hidden && document.querySelector('[data-custom-tag]').dataset.value !== 'urg')`, "true")
		setSearch("")
		b.click(`[data-options="priority"] [data-value="4"]`)
		b.waitFor("draft priority", `document.querySelector('[data-draft-property="priority"]').value`, "4")
		b.click(`[data-detail-property="agent_id"]`)
		b.waitFor("model picker open", `String(document.getElementById('task-property-picker').matches(':popover-open'))`, "true")
		b.waitFor("default selected in picker", `document.querySelector('#task-property-picker [data-active]').dataset.value`, "model-2")
		b.evaluate(`window.modelIdleBackground=getComputedStyle(document.querySelector('#task-property-picker [data-value="model-1"]')).backgroundColor;'saved'`)
		b.wheel(`#task-property-picker [data-options="agent_id"] [data-value="model-1"]`, 0)
		b.waitFor("CSS hover highlights option without changing keyboard choice", `String(getComputedStyle(document.querySelector('#task-property-picker [data-value="model-1"]')).backgroundColor!==window.modelIdleBackground && document.querySelector('#task-property-picker [data-active]').dataset.value==='model-2')`, "true")
		b.wheel(`#task-property-picker input[type="search"]`, 0)
		b.waitFor("moving to search clears hover", `String(getComputedStyle(document.querySelector('#task-property-picker [data-value="model-1"]')).backgroundColor===window.modelIdleBackground)`, "true")
		b.wheel(`#task-property-picker [data-options="agent_id"] [data-value="model-1"]`, 0)
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 1, "y": 1}, nil)
		b.waitFor("leaving picker clears hover but keeps selection", `String(getComputedStyle(document.querySelector('#task-property-picker [data-value="model-1"]')).backgroundColor===window.modelIdleBackground && document.querySelector('#task-property-picker [data-value="model-2"]').getAttribute('aria-pressed')==='true')`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowUp"}, nil)
		b.waitFor("keyboard focuses model", `document.activeElement.dataset.value`, "model-1")
		b.wheel(`#task-property-picker [data-options="agent_id"] [data-value="model-2"]`, 0)
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 1, "y": 1}, nil)
		b.waitFor("pointer preserves keyboard choice", `document.querySelector('#task-property-picker [data-active]').dataset.value`, "model-1")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
		b.waitFor("Enter selects focused model after pointer leaves", `document.getElementById('task-thread-form-agent-id').value`, "model-1")
		b.click(`[data-detail-property="agent_id"]`)
		b.click(`#task-property-picker [data-options="agent_id"] [data-value="model-2"]`)
		b.click(`[data-detail-property="agent_id"]`)

		b.evaluate(`(()=>{const group=document.querySelector('#task-property-picker [data-options="agent_id"]');for(let i=0;i<30;i++){const option=document.createElement('button');option.className='ov-menu-option w-full';option.dataset.value='scroll-test-'+i;option.textContent='Extra model '+i;group.appendChild(option);}return 'ready';})()`)
		b.wheel("#task-property-picker .ov-menu-scroll", 180)
		b.waitFor("model menu wheel scrolls", `String(document.querySelector('#task-property-picker .ov-menu-scroll').scrollTop>0)`, "true")
		setSearch("Extra model")
		if refreshed := b.evaluate(`(() => {
		 const picker=document.querySelector('#task-property-picker'), list=picker.querySelector('.ov-menu-scroll');
		 const models=Array.from(list.querySelectorAll('[data-options="agent_id"] button'), option=>({id:option.dataset.value,name:option.textContent}));
		 const focused=picker.querySelector('[data-value="scroll-test-6"]');
		 focused.focus(); list.scrollTop=130;
		 document.getElementById('task-detail-content')._taskDetailEditors.replaceModels(models);
		 return String(!focused.isConnected && document.activeElement.dataset.value==='scroll-test-6' && list.scrollTop===130 &&
		  picker.querySelector('input').value==='Extra model' && picker.querySelector('[data-value="model-2"][aria-pressed="true"]').hidden);
		})()`); refreshed != "true" {
			t.Fatal("model catalog refresh lost the query, scroll, focus or selection")
		}
		b.evaluate(`(()=>{const list=document.querySelector('#task-property-picker .ov-menu-scroll');list.scrollTop=0;const event=new WheelEvent('wheel',{deltaY:-100,bubbles:true,cancelable:true});list.dispatchEvent(event);if(!event.defaultPrevented||list.scrollTop!==0)throw Error('wheel escaped menu boundary');document.querySelectorAll('[data-value^="scroll-test-"]').forEach(option=>option.remove());return 'clean';})()`)

		b.clickMenuBackdrop(`[data-detail-property="agent_id"]`)
		b.waitFor("same row closes model picker", `String(document.getElementById('task-property-picker').matches(':popover-open'))`, "false")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "a"}, nil)
		b.waitFor("unrelated key does not outline closed row", `getComputedStyle(document.querySelector('[data-detail-property="agent_id"]')).outlineStyle`, "none")
		b.click(`[data-detail-property="agent_id"]`)
		b.typeText("Example")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowDown"}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowUp"}, nil)
		b.waitFor("keyboard option has hover styling without outline", `String(document.activeElement.hasAttribute('data-active') && getComputedStyle(document.activeElement).outlineStyle==='none')`, "true")
		b.waitFor("filtered model keyboard focus", `document.activeElement.dataset.value`, "model-1")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
		b.waitFor("keyboard selection closes picker", `String(document.getElementById('task-property-picker').matches(':popover-open'))`, "false")
		b.waitFor("composer synchronized", `document.getElementById('task-thread-form-agent-id').value`, "model-1")
		b.waitFor("no return focus outline", `getComputedStyle(document.activeElement).outlineStyle`, "none")
		b.click(`[data-detail-property="agent_id"]`)
		b.waitFor("current model highlighted on reopen", `document.querySelector('#task-property-picker [data-active]').dataset.value`, "model-1")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
		b.waitFor("immediate enter retains current model", `document.getElementById('task-thread-form-agent-id').value+':'+document.getElementById('task-property-picker').matches(':popover-open')`, "model-1:false")
		b.click(`[data-detail-editor="goal"]`)
		b.typeText("A draft goal")
		b.click(`#task-detail-text-editor [type="submit"]`)
		b.waitFor("draft goal", `document.querySelector('[data-draft-property="goal"]').value`, "A draft goal")
		// This fixture has no live permission response. Computer remains hidden
		// while pending and must not enter the keyboard tab order.
		b.waitFor("pending Computer tab remains hidden", `String(document.getElementById('task-detail-content').hasAttribute('data-computer-permission-pending') && document.getElementById('inspector-tab-computer').getClientRects().length===0)`, "true")
		b.evaluate(`document.getElementById('inspector-tab-details').focus(); 'focused'`)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowRight"}, nil)
		b.waitFor("keyboard-selected tab uses underline without focus box", `(function(){var tab=document.activeElement,s=getComputedStyle(tab);return String(tab.id==='inspector-tab-schedules' && tab.getAttribute('aria-selected')==='true' && s.outlineStyle==='none' && s.boxShadow==='none' && s.fontWeight==='400' && s.borderBottomColor===s.color)})()`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowLeft"}, nil)
		b.waitFor("details keyboard navigation retained", `document.activeElement.id`, "inspector-tab-details")
		b.click("#task-panel-divider")
		b.waitFor("thin tab baseline and stronger selected underline", `(function(){var row=document.querySelector('#task-details-panel [role="tablist"]'),active=getComputedStyle(row.querySelector('[aria-selected="true"]')),inactive=getComputedStyle(row.querySelector('[aria-selected="false"]'));return String(getComputedStyle(row).boxShadow.includes('0px -1px') && active.borderBottomWidth==='2px' && active.borderBottomColor===active.color && inactive.borderBottomColor==='rgba(0, 0, 0, 0)')})()`, "true")
		b.waitFor("muted resize hover line", `getComputedStyle(document.getElementById('task-panel-divider'),'::after').opacity`, "0.18")
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 10, "y": 10}, nil)
		b.waitFor("resize line fades after leaving", `getComputedStyle(document.getElementById('task-panel-divider'),'::after').opacity`, "0")
		b.evaluate(`document.getElementById('task-panel-divider').dispatchEvent(new PointerEvent('pointerdown',{button:0,pointerId:1})); 'drag'`)
		b.waitFor("resize line persists during drag", `getComputedStyle(document.getElementById('task-panel-divider'),'::after').opacity`, "0.18")
		b.evaluate(`document.getElementById('task-panel-divider').dispatchEvent(new PointerEvent('pointercancel')); 'cancel'`)
		b.waitFor("resize line clears on cancel", `getComputedStyle(document.getElementById('task-panel-divider'),'::after').opacity`, "0")

		b.evaluate(`var d=document.getElementById('task-panel-divider'); d.dispatchEvent(new KeyboardEvent('keydown',{key:'Tab',ctrlKey:true,bubbles:true})); d.dispatchEvent(new KeyboardEvent('keydown',{key:'Alt',altKey:true,bubbles:true})); d.blur(); window.dispatchEvent(new Event('blur')); window.dispatchEvent(new Event('focus')); d.focus(); 'returned'`)
		b.waitFor("pointer outline stays hidden on return", `getComputedStyle(document.getElementById('task-panel-divider')).outlineStyle`, "none")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowLeft"}, nil)
		b.waitFor("keyboard focus remains visible", `String(!document.getElementById('task-panel-divider').hasAttribute('data-pointer-focus'))`, "true")
		b.evaluate(`window.gutterNavigationSettled=false; window.openVibelyNavigate('/tasks/details-task?tab=details').then(function(){window.gutterNavigationSettled=true}); 'started'`)
		b.waitFor("in-app task navigation settled", `String(window.gutterNavigationSettled)`, "true")
		b.waitFor("saved details ready", `String(Boolean(document.querySelector('#task-detail-content[data-task-id="details-task"]') && document.querySelector('#task-thread-form ov-editor')))`, "true")
		assertHeaderActions := func() {
			b.waitFor("inline header actions present and aligned", `(function(){var view=document.getElementById('task-detail-view'),run=document.querySelector('#task-detail-actions [data-run-url]'),del=view.querySelector('[aria-label="Delete task"]');return String(Boolean(run && del && view.contains(run) && view.contains(del) && Math.abs(run.getBoundingClientRect().right-del.getBoundingClientRect().right)<1))})()`, "true")
		}
		assertTabGutters()
		liveSavedTask.Store(true)
		b.evaluate(`window.beforeGutterReload=true; 'marked'`)
		b.reload()
		b.waitFor("saved details after reload", `String(!window.beforeGutterReload && Boolean(document.querySelector('#task-detail-content[data-task-id="details-task"]') && document.querySelector('#task-thread-form ov-editor')))`, "true")
		assertTabGutters()
		assertHeaderActions()
		result := b.evaluateAwait(`(async()=>{
 const originalFetch=window.fetch,originalToast=window.showToast;const toasts=[];
 window.fetch=async()=>new Response(JSON.stringify({message:'Editor access required'}),{status:403,headers:{'X-OpenVibely-Permission-Denied':'true'}});window.showToast=m=>toasts.push(m);
 const row=document.querySelector('[data-detail-property="git_auto_action"]'),value=row.dataset.value;row.click();
 const option=document.querySelector('[data-options="git_auto_action"] [data-value="merge"]');option.click();
 if(row.dataset.value!=='merge'||option.disabled||document.querySelector('#task-property-picker').matches(':popover-open'))return 'selection was not immediate';
 for(let i=0;i<150&&row.dataset.value!==value;i++)await new Promise(r=>setTimeout(r,10));
 if(row.dataset.value!==value)return 'action changed';
 document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
 document.querySelector('[data-detail-editor="prompt"]').click();const dialog=document.getElementById('task-detail-text-editor');dialog.querySelector('ov-editor').value='Keep draft';dialog.querySelector('[type="submit"]').click();
 for(let i=0;i<100&&dialog.querySelector('[type="submit"]').disabled;i++)await new Promise(r=>setTimeout(r,10));
 const ok=toasts.length===2&&toasts.every(m=>m==='Editor access required')&&dialog.open&&dialog.querySelector('ov-editor').value==='Keep draft'&&!dialog.querySelector('[data-editor-error]').textContent;
 dialog.close();window.fetch=originalFetch;window.showToast=originalToast;return ok?'ok':JSON.stringify({toasts,open:dialog.open,draft:dialog.querySelector('ov-editor').value});})()`)
		if result != "ok" {
			t.Fatal(result)
		}
		for _, action := range []string{"merge", "off"} {
			b.evaluate(`document.querySelector('[data-detail-property="git_auto_action"]').click();document.querySelector('[data-options="git_auto_action"] [data-value="` + action + `"]').click();'select'`)
			b.waitFor("git action saved", `document.querySelector('[data-detail-property="git_auto_action"]').dataset.value`, action)
			if action == "off" {
				b.waitFor("target request held", `typeof window.releaseTarget`, "function")
				b.evaluate(`for(const edit of window.ovTaskPropertyEdits.values())edit.flush?.();'flush'`)
				if got := b.evaluate(`window.gitWrites.join(',')`); got != "merge_target_branch" {
					t.Fatalf("Auto saved before Target completed: %s", got)
				}
				b.evaluate(`window.releaseTarget();'released'`)
			}
			for deadline := time.Now().Add(3 * time.Second); autoMerge.Load() != (action == "merge") && time.Now().Before(deadline); {
				time.Sleep(10 * time.Millisecond)
			}
			if autoMerge.Load() != (action == "merge") {
				t.Fatal("Git action was not saved")
			}
			if action == "merge" {
				b.evaluate(`window.originalBranchFetch=window.fetch; window.branchSaves=0;
window.fetch=(url,...args)=>{
 if(String(url).includes('/api/tasks/git-branches?')) return new Promise(resolve=>window.loadBranches=()=>resolve(window.originalBranchFetch(url,...args)));
 if(String(url).includes('/details/property')) window.branchSaves++;
 return window.originalBranchFetch(url,...args);
};
document.querySelector('[data-detail-property="merge_target_branch"]').click();'open'`)
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
				if saves := b.evaluate(`String(window.branchSaves)`); saves != "0" {
					t.Fatalf("Enter submitted %s updates before branches loaded", saves)
				}
				b.evaluate(`window.fetch=window.originalBranchFetch; window.loadBranches(); 'loaded'`)
				b.waitFor("exclude task branch", `Array.from(document.querySelectorAll('[data-options="merge_target_branch"] button'), item=>item.dataset.value).join(',')`, ",release")
				b.waitFor("saved branch highlighted with search focused", `document.activeElement.tagName + ':' + Array.from(document.querySelectorAll('[data-options="merge_target_branch"] button[data-active]'), item=>item.dataset.value).join(',')`, "INPUT:release")
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
				b.waitFor("Enter preserves saved branch", `document.activeElement.dataset.detailProperty + ':' + document.activeElement.dataset.value`, "merge_target_branch:release")
				b.waitFor("saved branch selection persisted", `String(window.ovTaskPropertyEdits.size===0)`, "true")
				b.evaluate(`document.activeElement.click(); document.activeElement.value='default'; document.activeElement.dispatchEvent(new Event('input')); 'search'`)
				b.waitFor("branch load preserves search and filters saved branch", `document.activeElement.value + ':' + document.querySelector('[data-options="merge_target_branch"] [data-value="release"]')?.hidden`, "default:true")
				b.evaluate(`document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));'close'`)
				b.evaluate(`window.fetch=(url,...args)=>{
 if(String(url).includes('/api/tasks/git-branches?')) return Promise.resolve(new Response(null,{status:503}));
 if(String(url).includes('/details/property')) window.branchSaves++;
 return window.originalBranchFetch(url,...args);
};
document.querySelector('[data-detail-property="merge_target_branch"]').click();'open'`)
				b.waitFor("branch load failure shown", `document.querySelector('#task-property-picker [data-property-error]').textContent`, "Could not load local branches.")
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
				if saves := b.evaluate(`String(window.branchSaves)`); saves != "0" {
					t.Fatalf("Enter submitted %s updates after branch loading failed", saves)
				}
				b.evaluate(`document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
window.fetch=async()=>new Response(JSON.stringify(['main']));
document.querySelector('[data-detail-property="merge_target_branch"]').click();'open'`)
				b.waitFor("missing branch error toast", `String(Array.from(document.querySelectorAll('#toast-container .alert-error')).some(el=>el.textContent.includes('Saved branch “release” no longer exists.')))`, "true")
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
				b.waitFor("missing branch stays unselected", `String(!document.querySelector('#task-property-picker [data-active]') && document.querySelector('[data-detail-property="merge_target_branch"]').dataset.value==='release' && document.activeElement.matches('#task-property-picker input'))`, "true")
				b.evaluate(`window.fetch=window.originalBranchFetch;'restored'`)
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowDown"}, nil)
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter"}, nil)
				b.waitFor("explicit Default branch selection still works", `document.activeElement.dataset.detailProperty + ':' + document.activeElement.dataset.value`, "merge_target_branch:")
				b.waitFor("default branch selection persisted", `String(window.ovTaskPropertyEdits.size===0)`, "true")
				b.click(`[data-detail-property="merge_target_branch"]`)
				b.waitFor("release available", `String(!!document.querySelector('[data-options="merge_target_branch"] [data-value="release"]'))`, "true")
				b.evaluate(`window.gitWrites=[];
window.fetch=async(url,options)=>{
 if(String(url).includes('/details/property')){
  const field=options.body.get('field');window.gitWrites.push(field);
  if(field==='merge_target_branch')await new Promise(resolve=>window.releaseTarget=resolve);
 }
 return window.originalBranchFetch(url,options);
};'hold target'`)
				b.click(`[data-options="merge_target_branch"] [data-value="release"]`)
			} else {
				b.waitFor("Auto saved after Target", `window.gitWrites.join(',')`, "merge_target_branch,git_auto_action")
				b.evaluate(`window.fetch=window.originalBranchFetch;'restored'`)
				b.waitFor("Auto Off retains worktree target", `String(!window.ovTaskPropertyEdits.size && document.querySelector('[data-detail-property="merge_target_branch"]').dataset.value==='release')`, "true")
			}
		}

		for _, width := range []int{340, 420, 720} {
			b.evaluate(fmt.Sprintf(`document.getElementById('task-detail-content').style.setProperty('--side-panel-width','%dpx'); document.querySelector('#task-detail-view [data-property-label]').textContent='long-model-name-'.repeat(30); 'sized'`, width))

			b.waitFor("Details fits horizontally", `(function(){return String(['task-details-panel','task-inspector-body','tab-details','task-detail-view'].every(function(id){var el=document.getElementById(id);return el.scrollWidth<=el.clientWidth}) && Array.from(document.querySelectorAll('#task-detail-view .task-property-row')).every(function(row){if(row.closest('[hidden]'))return true;var r=row.getBoundingClientRect(),v=document.getElementById('task-detail-view').getBoundingClientRect();return r.left>=v.left && r.right<=v.right}))})()`, "true")
		}
		b.evaluate(`var content=document.getElementById('task-detail-view'),filler=document.createElement('div'); filler.style.height='2000px'; content.appendChild(filler); content.scrollTop=content.scrollHeight; 'scrolled'`)
		b.evaluate(`var content=document.getElementById('task-detail-view'); content.lastElementChild.remove(); content.scrollTop=0; 'restored'`)
		assertHeaderActions()
		b.waitFor("legacy Edit removed", `String(!document.querySelector('[data-task-detail-edit]'))`, "true")
		b.evaluate(`window.retainedThread=document.getElementById('task-thread-form'); 'saved'`)
		b.click(`[data-detail-property="priority"]`)
		assertPickerFade()
		b.click(`[data-options="priority"] [data-value="4"]`)
		b.waitFor("saved priority", `document.querySelector('[data-detail-property="priority"]').dataset.value`, "4")
		b.click(`[data-detail-property="tag"]`)
		b.typeText(" Docs/Security ")
		b.waitFor("new tag can be added after refresh", addVisible, "true")
		b.waitFor("no divider below lone Add action", `getComputedStyle(document.querySelector('#task-property-picker .ov-menu-create-row')).borderBottomWidth`, "0px")

		b.click(`[data-custom-tag]`)
		b.waitFor("saved custom tag", `document.querySelector('[data-detail-property="tag"]').dataset.value`, "Docs/Security")
		b.waitFor("custom tag uses primary badge", `document.querySelector('[data-tag-badge].badge-primary [data-property-label]').textContent`, "Docs/Security")
		b.waitFor("first tag persisted", `String(window.ovTaskPropertyEdits.size===0)`, "true")
		b.evaluate(`window.tagError='';window.savedToast=window.showToast;window.showToast=m=>window.tagError=m;'ready'`)
		b.click(tagArrow)
		setSearch(strings.Repeat("x", 65))
		b.waitFor("new tag can be added after refresh", addVisible, "true")
		b.waitFor("no divider below lone Add action", `getComputedStyle(document.querySelector('#task-property-picker .ov-menu-create-row')).borderBottomWidth`, "0px")

		b.click(`[data-custom-tag]`)
		b.waitFor("tag validation visible", `String(window.tagError.includes('64 characters'))`, "true")
		b.waitFor("rejected tag restored", `document.querySelector('[data-detail-property="tag"]').dataset.value`, "Docs/Security")
		b.evaluate(`window.showToast=window.savedToast;'ok'`)
		b.evaluate(`const originalRemoveFetch = window.fetch;
window.fetch = (url, ...args) => {
 if (!String(url).includes('/details/property')) return originalRemoveFetch(url, ...args);
 window.fetch = originalRemoveFetch;
 return Promise.resolve(new Response('Could not remove tag', {status: 500}));
}; 'ready'`)
		b.click(`[data-remove-tag]`)
		b.waitFor("failed removal shows error", `document.querySelector('[data-tag-remove-error]').textContent`, "Could not remove tag")
		publishInspector(3, "Docs/Security")
		b.waitFor("unrelated priority update", `document.querySelector('[data-detail-property="priority"]').dataset.value`, "3")
		b.waitFor("unchanged tag retains removal error", `document.querySelector('[data-tag-remove-error]').textContent`, "Could not remove tag")
		publishInspector(3, models.TagFeature)
		b.waitFor("replacement tag received", `document.querySelector('[data-detail-property="tag"]').dataset.value`, "feature")
		if message := b.evaluate(`document.querySelector('[data-tag-remove-error]').textContent`); message != "" {
			t.Fatalf("replacement tag retained previous removal error: %q", message)
		}
		b.waitFor("remove button ready for keyboard retry", `String(document.activeElement.matches('[data-remove-tag]:enabled'))`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "text": "\r", "windowsVirtualKeyCode": 13}, nil)
		b.waitFor("saved tag cleared", `document.querySelector('[data-detail-property="tag"]').dataset.value`, "")
		b.waitFor("cleared badge exposes No tag", `document.querySelector('[data-detail-property="tag"]').textContent.trim()`, "No tag")
		b.click(`[data-detail-property="tag"]`)
		b.waitFor("saved task can choose a tag again", `String(document.querySelector('[data-options="tag"] [data-value="bug"]').checkVisibility())`, "true")
		b.click(`[data-options="tag"] [data-value="bug"]`)
		b.waitFor("reassigned Bug uses red badge", `document.querySelector('[data-tag-badge].badge-error [data-property-label]')?.textContent || ''`, "Bug")
		// Error toasts move back over the inspector when the dialog closes.
		dismissToasts := func() {
			b.evaluate(`document.querySelectorAll('.toast-notification').forEach(toast=>window.dismissToast(toast));'dismissed'`)
			b.waitFor("inspector clear of notifications", `String(document.querySelectorAll('.toast-notification').length)`, "0")
		}
		dismissToasts()
		b.waitFor("mounted thread preserved", `String(window.retainedThread===document.getElementById('task-thread-form'))`, "true")
		b.click(`[data-detail-editor="prompt"]`)
		b.evaluate(`document.querySelector('#task-detail-text-editor ov-editor').value='Updated prompt'; 'edited'`)
		b.click(`#task-detail-text-editor [type="submit"]`)
		b.waitFor("prompt saved", `document.querySelector('[data-detail-editor="prompt"]').dataset.value`, "Updated prompt")
		b.click(`[data-detail-editor="prompt"]`)
		b.typeText(" @")
		b.waitFor("prompt people search", `String(!!document.querySelector('#task-mention-dialog[open] [data-mention-username="alice"]'))`, "true")
		b.click(`#task-mention-dialog [data-mention-username="alice"]`)
		b.waitFor("selected prompt user", `document.querySelector('#task-detail-text-editor [data-user-mention="person1"]')?.textContent`, "alice")
		b.typeText("@")
		b.waitFor("prompt task search", `String(!!document.querySelector('#task-mention-dialog[open] [data-searchable-selector-id="t1"]'))`, "true")
		b.click(`#task-mention-dialog [data-searchable-selector-id="t1"]`)
		b.typeText("today")
		const savedPrompt = "Updated prompt [alice](ov://user/person1) [Tab expansion](ov://task/t1) today"
		rejectMention.Store(true)
		b.click(`#task-detail-text-editor [type="submit"]`)
		b.waitFor("unavailable person warning", `document.querySelector('#task-detail-text-editor[open] [data-editor-error]')?.textContent`, "@alice is no longer available in this project. Remove the mention or select another person.")
		b.waitFor("rejected edit keeps both badges", `document.querySelector('#task-detail-text-editor[open] ov-editor')?.value`, savedPrompt)
		rejectStale.Store(true)
		b.click(`#task-detail-text-editor [type="submit"]`)
		b.waitFor("stale prompt warning", `document.querySelector('#task-detail-text-editor[open] [data-editor-error]')?.textContent.trim()`, "This task changed")
		b.waitFor("conflict keeps both badges", `document.querySelector('#task-detail-text-editor[open] ov-editor')?.value`, savedPrompt)
		b.click(`#task-detail-text-editor [type="submit"]`)
		b.waitFor("full prompt supports and retains people", `String(!!document.querySelector('#task-detail-edit [data-mention-people="true"] [data-user-mention="person1"]'))`, "true")
		b.waitFor("prompt keeps task ID", `document.querySelector('[data-detail-editor="prompt"]').dataset.value`, savedPrompt)
		dismissToasts()
		b.click(`[data-detail-editor="prompt"]`)
		b.waitFor("reopened prompt badge", `document.querySelector('#task-detail-text-editor .ov-mention-editor [data-task-mention="t1"]')?.textContent || ''`, "Tab expansion")
		b.evaluate(`window.openVibelySharedProjects.__repo_1234567890abcdef=['details-project','r-1234567890abcdef-peer'];'connected'`)
		b.typeText(" @")
		b.waitFor("remote prompt search", `String(!!document.querySelector('#task-mention-dialog[open] [data-searchable-selector-id="r-1234567890abcdef-t2"]'))`, "true")
		b.click(`#task-mention-dialog [data-searchable-selector-id="r-1234567890abcdef-t2"]`)
		b.evaluate(`window.openVibelySharedProjects.__repo_1234567890abcdef.pop();'disconnected'`)
		b.click(`#task-detail-text-editor [type="submit"]`)
		b.waitFor("unavailable mention keeps prompt open", `String(!!document.querySelector('#task-detail-text-editor[open] [data-task-mention="t2"]'))`, "true")
		b.evaluate(`window.openVibelySharedProjects.__repo_1234567890abcdef.push('r-1234567890abcdef-peer');'reconnected'`)
		b.click(`#task-detail-text-editor [type="submit"]`)
		const remotePrompt = savedPrompt + " [Remote task](ov://task/peer/r-1234567890abcdef-t2)"
		b.waitFor("prompt save qualifies only the remote task", `document.querySelector('[data-detail-editor="prompt"]').dataset.value`, remotePrompt)
		dismissToasts()
		b.waitFor("full edit form uses the same remote ID", `(() => {
 const input=document.querySelector('#task-detail-edit [name="prompt"]');
 const detail={elt:input.form,parameters:{prompt:input.value},verb:'put'};
 const valid=input.form.dispatchEvent(new CustomEvent('htmx:configRequest',{bubbles:true,cancelable:true,detail}));
 return valid ? detail.parameters.prompt.trim() : 'blocked';
})()`, remotePrompt)
		b.click(`[data-detail-editor="prompt"]`)
		b.waitFor("reopened remote badge", `document.querySelector('#task-detail-text-editor [data-task-mention="r-1234567890abcdef-t2"]')?.dataset.originProject || ''`, "peer")
		b.evaluate(`delete window.openVibelySharedProjects.__repo_1234567890abcdef;'restored'`)
		b.click(`#task-detail-text-editor [data-editor-cancel]`)
		b.waitFor("no prompt expander", `String(!document.querySelector('#task-prompt-panel details'))`, "true")
		b.click(`[data-detail-editor="goal"]`)
		b.typeText("Saved goal")
		b.click(`#task-detail-text-editor [type="submit"]`)
		b.waitFor("saved goal", `document.querySelector('[data-detail-editor="goal"]').dataset.value`, "Saved goal")
		for _, action := range []string{"pause", "resume"} {
			b.click(`[data-detail-editor="goal"]`)
			b.click(`#task-detail-text-editor [data-goal-action="` + action + `"]`)
			want := "paused"
			if action == "resume" {
				want = "active"
			}
			b.waitFor("goal action "+action, `document.querySelector('[data-detail-editor="goal"]').dataset.goalStatus`, want)
		}

		b.evaluate(`document.querySelector('[data-detail-editor="goal"]').dataset.goalStatus='blocked'; 'blocked'`)
		b.click(`[data-detail-editor="goal"]`)
		b.waitFor("blocked goal can resume", `String(!document.querySelector('#task-detail-text-editor [data-goal-action="resume"]').hidden)`, "true")
		b.click(`#task-detail-text-editor [data-goal-action="resume"]`)
		b.waitFor("blocked goal resumed", `document.querySelector('[data-detail-editor="goal"]').dataset.goalStatus`, "active")

		for _, field := range []string{"goal", "prompt"} {
			b.click(`[data-detail-editor="` + field + `"]`)
			b.evaluate(`document.querySelector('#task-detail-text-editor ov-editor').value='Discard this edit'; 'edited'`)
			b.click(`#task-detail-text-editor .modal-backdrop button`)
			b.waitFor("backdrop dismisses "+field, `String(document.getElementById('task-detail-text-editor').open)`, "false")
			b.click(`[data-detail-editor="` + field + `"]`)
			want := "Saved goal"
			if field == "prompt" {
				want = remotePrompt
			}
			b.waitFor("dismiss discarded "+field, `document.querySelector('#task-detail-text-editor ov-editor').value`, want)
			b.click(`#task-detail-text-editor [data-editor-cancel]`)
		}
		b.click(`[data-detail-editor="goal"]`)
		b.click(`#task-detail-text-editor [data-goal-action="clear"]`)
		b.waitFor("goal cleared", `document.querySelector('[data-detail-editor="goal"]').dataset.value`, "")
		b.click(`[data-detail-editor="goal"]`)
		b.typeText("Saved goal")
		b.click(`#task-detail-text-editor [type="submit"]`)
		b.waitFor("goal restored", `document.querySelector('[data-detail-editor="goal"]').dataset.value`, "Saved goal")
		b.click(`[data-detail-editor="goal"]`)
		b.evaluate(`document.querySelector('#task-detail-text-editor ov-editor').value=''; 'empty'`)
		b.click(`#task-detail-text-editor [type="submit"]`)
		b.waitFor("empty goal clears", `document.querySelector('[data-detail-editor="goal"]').dataset.value`, "")

	})
}

func TestBrowserFunctional_TaskMetadataBadgesAtMinimumPanelWidth(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	agentID := "long-agent"
	task := &models.Task{ID: "badge-task", Status: models.StatusRunning, Category: models.CategoryActive, Priority: 2, AgentDefinitionID: &agentID}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks/sidebar" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		fmt.Fprintf(w, `<!doctype html><html><head><link rel="stylesheet" href="%s"><link rel="stylesheet" href="%s"></head><body>`, static.URL("app.css"), static.URL("app-utilities.css"))
		// The polled fragment must retain its layout without panel-shell styles.
		fmt.Fprint(w, `<main style="width:340px;padding:12px">`)
		if err := TaskDetailMetrics(task, models.TaskExecutionMetrics{LatestDurationMs: 229000}, nil, "An exceptionally long agent label with several words").Render(r.Context(), w); err != nil {
			t.Error(err)
		}
		fmt.Fprint(w, `</main></body></html>`)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "task-metadata-badges", func(b *composerFocusCDP) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1500, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("metrics ready", `String(Boolean(document.getElementById('task-detail-metrics')) && document.styleSheets.length > 0)`, "true")
		b.waitFor("production styles loaded", `String(document.readyState==='complete' && getComputedStyle(document.getElementById('task-detail-metrics')).display==='grid')`, "true")
		for _, width := range []int{340, 420, 720} {
			b.evaluate(fmt.Sprintf(`document.querySelector('main').style.width='%dpx'; 'sized'`, width))
			b.waitFor("badge text inside borders", `(function(){var grid=document.getElementById('task-detail-metrics'),bounds=grid.getBoundingClientRect();return String(Array.from(grid.querySelectorAll('.badge')).every(function(badge){var box=badge.getBoundingClientRect(),range=document.createRange();range.selectNodeContents(badge);return box.left>=bounds.left && box.right<=bounds.right+1 && Array.from(range.getClientRects()).every(function(text){return text.top>=box.top-1 && text.bottom<=box.bottom+1 && text.right<=box.right+1;});}));})()`, "true")
		}
	})
}

func TestBrowserFunctional_NewTaskWorkspace(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "draft-project", Name: "Draft"}
	var unexpected atomic.Int32
	var sends atomic.Int32
	server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tasks/git-targets" {
			fmt.Fprint(w, `{"repositories":[{"url":"https://github.com/contributor/fork","name":"contributor/fork"},{"url":"https://github.com/maintainer/original","name":"maintainer/original","upstream":true,"default_branch":"trunk"}],"project_default":"https://github.com/contributor/fork","default_branch":"main"}`)
			return
		}
		if r.URL.Path == "/api/tasks/git-branches" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `["main","release"]`)
			return
		}
		if r.URL.Path == "/tasks/sidebar" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		var view templ.Component
		switch r.URL.Path {
		case "/ui/project-catalog":
			fmt.Fprint(w, `<select data-project-catalog-servers></select>`)
			return
		case "/ui/preferences":
			w.WriteHeader(http.StatusNoContent)
			return
		case "/test/running-thread":
			task := &models.Task{ID: "created-2", ProjectID: project.ID, Title: "Created task", Status: models.StatusRunning}
			runs := []models.Execution{{ID: "running", TaskID: task.ID, Status: models.ExecRunning}}
			view = components.TaskThreadSocketView(task, runs, nil, nil, nil, false, 30, map[string]bool{})
		case "/tasks":
			if r.Method == http.MethodPost {
				if err := r.ParseForm(); err != nil {
					t.Error(err)
				}
				if r.FormValue("message") == "[alice](ov://user/gone)" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"message":"@alice is no longer available in this project. Remove the mention or select another person."}`)
					return
				}
				if r.FormValue("message") == "[Gone](ov://task/missing)" {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					fmt.Fprint(w, `{"message":"Task unavailable in this project"}`)
					return
				}
				if r.FormValue("message") != "Implement this feature" || r.FormValue("title") != "" {
					t.Errorf("unexpected first message: %v", r.Form)
				}
				if sends.Load() == 0 && (r.FormValue("add_schedule") != "on" || r.FormValue("run_at") != "2035-01-02T09:30" || r.FormValue("repeat_type") != "weekly") {
					t.Errorf("missing draft schedule settings: %v", r.Form)
				}
				createdID := fmt.Sprintf("created-%d", sends.Add(1))
				w.Header().Set("X-Created-Task-ID", createdID)
				w.Header().Set("HX-Retarget", "#main-content")
				w.Header().Set("HX-Reswap", "innerHTML")
				w.Header().Set("HX-Push-Url", "/tasks/"+createdID+"?project_id="+project.ID)
				task := &models.Task{ID: createdID, ProjectID: project.ID, Title: "Created task", Status: models.StatusCompleted}
				fmt.Fprint(w, `<div id="created-thread">`)
				if err := components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30).Render(r.Context(), w); err != nil {
					t.Error(err)
				}
				fmt.Fprint(w, `</div>`)

				return
			}
			if r.Header.Get("HX-Request") == "true" {
				view = TasksContent(&project, nil, nil, nil, "", "")
			} else {
				view = Tasks([]models.Project{project}, &project, nil, nil, nil, "", "")
			}
		case "/breadcrumb-selectors/tasks":
			_, _ = w.Write([]byte(`<div role="listbox"><a role="option" href="/tasks/existing">Existing task</a></div>`))
			return
		case "/tasks/new":
			if r.URL.Query().Get("model_options") == "1" {
				view = components.ComposerModelOptions(nil, "")
				break
			}
			if r.URL.Query().Get("agent_options") == "1" {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `[]`)
				return
			}
			if r.Header.Get("HX-Request") == "true" {
				view = NewTaskContent(&project, nil, nil)
			} else {
				view = NewTask([]models.Project{project}, &project, nil, nil)
			}
		default:
			// Saved tasks load their composer actions. Only IDs actually created
			// by this fixture may make these requests; drafts must still fail.
			for id := int32(1); id <= sends.Load(); id++ {
				if r.Method == http.MethodGet && r.URL.Path == fmt.Sprintf("/tasks/created-%d/changes", id) && r.URL.Query().Get("composer_action") == "1" {
					w.WriteHeader(http.StatusOK)
					return
				}
			}
			if strings.HasPrefix(r.URL.Path, "/tasks/") {
				unexpected.Add(1)
				t.Logf("unexpected task request: %s %s", r.Method, r.URL.RequestURI())
			}
			http.NotFound(w, r)
			return
		}
		if err := view.Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id="+project.ID, "new-task-workspace", func(b *composerFocusCDP) {
		// The new-task link is parsed before the sidebar and before htmx initializes.
		b.waitFor("board ready", `String(document.readyState==='complete' && Boolean(document.querySelector('a[hx-get^="/tasks/new"]')))`, "true")
		b.evaluate(`window.originalSidebar=document.getElementById('sidebar'); 'saved'`)
		b.evaluate(`sessionStorage.setItem('openvibely.new-task-composer.draft-project', JSON.stringify({message:'Review [One](ov://task/t1)'})); 'saved'`)
		b.click(`a[hx-get^="/tasks/new"]`)
		b.waitFor("new workspace navigation", `location.pathname+':'+String(Boolean(document.querySelector('#task-detail-content [name="message"]')))`, "/tasks/new:true")
		b.waitFor("no creation dialog", `String(document.querySelector('dialog[open]')===null)`, "true")
		b.waitFor("initial composer settled", `String(!document.querySelector('.htmx-settling, .htmx-swapping, .htmx-request'))`, "true")
		for _, choice := range []string{"merge", "create_pr", "off"} {
			button := choice
			if choice == "off" {
				button = "create_pr"
			}
			b.click(`[data-quick-git="` + button + `"]`)
			b.waitFor("composer and Git settings agree", `String(new FormData(document.querySelector('#task-thread-form')).get('git_auto_action')==='`+choice+`' && document.querySelector('[data-detail-property="git_auto_action"]').dataset.value==='`+choice+`' && [...document.querySelectorAll('[data-quick-git]')].every(el=>el.getAttribute('aria-pressed')===String(el.dataset.quickGit==='`+choice+`')))`, "true")
		}
		b.click(`[data-quick-git="create_pr"]`)
		for _, mode := range []string{"dynamic", "off"} {
			b.evaluate(`document.querySelector('[name="swarm_mode"]').click();'toggled'`)
			b.waitFor("delegation "+mode+" preserves Create PR", `(() => {
				const form = new FormData(document.querySelector('#task-thread-form'));
				const action = document.querySelector('[data-detail-property="git_auto_action"]');
				const createPR = document.querySelector('[data-quick-git="create_pr"]');
				return String((form.get('swarm_mode') ?? 'off') === '`+mode+`' && form.get('git_auto_action') === 'create_pr'
					&& !action.disabled && action.dataset.value === 'create_pr'
					&& !createPR.disabled && createPR.getAttribute('aria-pressed') === 'true');
			})()`, "true")
		}
		b.waitFor("inherited PR destination shows concrete names", `Array.from(document.querySelectorAll('[data-detail-property=auto_pr_target] [data-property-label],[data-detail-property=merge_target_branch] [data-property-label]'), b=>b.textContent).join(' ')`, "contributor/fork main")
		b.evaluate(`const loadJSON=window.openVibelyJSON;
			window.openVibelyJSON=(mode,...args)=>mode==='git_targets'
				? new Promise(resolve=>window.releaseRepos=()=>resolve(Response.json({repositories:[]})))
				: loadJSON(mode,...args);
			document.querySelector('[data-detail-property="auto_pr_target"]').click();
			window.openVibelyJSON=loadJSON; 'opened'`)
		b.typeText("maintainer")
		b.pressMenuKey("ArrowDown", 40)
		b.waitFor("focus upstream before refresh", `String(document.activeElement.dataset.value)`, "upstream")
		b.evaluate(`releaseRepos(); 'released'`)
		b.waitFor("disabled upstream returns focus to filtered search", `String(document.activeElement.matches('.inspector-picker input') && document.activeElement.value==='maintainer')`, "true")
		b.pressMenuKey("Escape", 27)
		for _, field := range []struct{ name, value string }{{"git_auto_trigger", "goal_achieved"}, {"auto_pr_target", "upstream"}, {"merge_target_branch", "release"}} {
			b.evaluate(`document.querySelector('[data-detail-property="` + field.name + `"]').click();'open'`)
			option := `[data-options="` + field.name + `"] [data-value="` + field.value + `"]`
			b.waitFor("Git option available", `String(!!document.querySelector('`+option+`')?.getClientRects().length)`, "true")
			if field.name == "auto_pr_target" {
				b.waitFor("upstream option uses the composer name", `document.querySelector('`+option+`').textContent`, "maintainer/original")
			}
			if field.name == "merge_target_branch" {
				b.waitFor("different fork and upstream defaults are visible", `String(document.querySelector('[data-pr-target-note]:not([hidden])')?.textContent.includes('trunk'))`, "true")
				b.waitFor("only Default branch is highlighted", `Array.from(document.querySelectorAll('[data-options="merge_target_branch"] button[data-active]'), item => item.textContent).join(',')`, "Default branch · main")
			}
			b.evaluate(`document.querySelector('` + option + `').click();'choose'`)
			want := field.value
			if field.name == "auto_pr_target" {
				want = "upstream:maintainer/original"
			}
			b.waitFor("Git selection submitted", `new FormData(document.querySelector('#task-thread-form')).get('`+field.name+`')`, want)
		}
		b.waitFor("explicit PR destination shows names", `Array.from(document.querySelectorAll('[data-detail-property=auto_pr_target] [data-property-label],[data-detail-property=merge_target_branch] [data-property-label]'), b=>b.textContent).join(' ')`, "maintainer/original release")
		b.click(`[data-quick-git="create_pr"]`)
		b.waitFor("Auto Off clears draft repository", `new FormData(document.querySelector('#task-thread-form')).get('auto_pr_target')`, "inherit")
		b.waitFor("Auto Off clears draft target", `new FormData(document.querySelector('#task-thread-form')).get('merge_target_branch')`, "")
		b.waitFor("restored draft shows the task badge", `document.querySelector('#task-thread-form .ov-mention-editor [data-task-mention="t1"]')?.textContent || ''`, "One")
		b.waitFor("restored draft keeps the task reference", `document.getElementById('task-message-input').value`, "Review [One](ov://task/t1)")
		b.evaluate(`var draftInput=document.getElementById('task-message-input'); draftInput.value=''; draftInput.dispatchEvent(new Event('input',{bubbles:true})); 'reset'`)
		b.waitFor("new task keeps plain and command arrows available for editing", `String((function(){var input=document.getElementById('task-message-input'),mac=/Mac|iPhone|iPad/.test(navigator.platform);return [false,true].every(function(command){return ['ArrowLeft','ArrowRight'].every(function(code){var event=new KeyboardEvent('keydown',{key:code,code:code,metaKey:command&&mac,ctrlKey:command&&!mac,bubbles:true,cancelable:true});input.dispatchEvent(event);return !event.defaultPrevented})})})())`, "true")
		b.waitFor("creation targets full workspace", `document.getElementById('task-thread-form').getAttribute('hx-target')`, "#main-content")
		b.evaluate(`window.creationErrors=[];window.originalCreationToast=window.showToast;window.showToast=function(message,...args){window.creationErrors.push(message);window.originalCreationToast(message,...args)};'ready'`)
		b.evaluate(`(function(){var form=document.getElementById('task-thread-form');form.dispatchEvent(new CustomEvent('htmx:afterRequest',{detail:{elt:form,successful:false,xhr:{status:500,responseText:'<html><script>internal page source</script></html>',getResponseHeader:function(){return 'text/html';}}}}));return 'done';})()`)
		b.waitFor("HTML errors show a readable toast", `window.creationErrors.at(-1)`, "Unable to create the task. Please try again.")
		b.evaluate(`(function(){var form=document.getElementById('task-thread-form');form.dispatchEvent(new CustomEvent('htmx:afterRequest',{detail:{elt:form,successful:false,xhr:{status:400,responseText:'{"message":"A message is required"}',getResponseHeader:function(){return 'application/json';}}}}));return 'done';})()`)
		b.waitFor("validation errors show their reason in a toast", `window.creationErrors.at(-1)`, "A message is required")
		b.waitFor("no inline creation error", `String(document.getElementById('new-task-error')===null)`, "true")
		b.evaluate(`(function(){var form=document.getElementById('task-thread-form');form.dispatchEvent(new CustomEvent('htmx:afterRequest',{detail:{elt:form,successful:false,xhr:{status:503,responseText:'{"message":"Local services are disabled. Enable Run Local services in Servers settings or choose a remote server."}',getResponseHeader:function(name){return name==='Content-Type'?'application/json':null;}}}}));return 'done';})()`)
		b.waitFor("disabled services toast describes recovery", `window.creationErrors.at(-1)`, "Local services are disabled. Enable Run Local services in Servers settings or choose a remote server.")
		b.evaluate(`(function(){var form=document.getElementById('task-thread-form');for(var status of [204,403])form.dispatchEvent(new CustomEvent('htmx:afterRequest',{detail:{elt:form,xhr:{status:status,responseText:'',getResponseHeader:function(name){return name==='HX-Trigger'?' {"openvibelyToast":{"message":"Already handled","status":"failed"}}':null;}}}}));return 'done';})()`)
		b.waitFor("model guards and server toasts do not produce duplicate errors", `String(window.creationErrors.length)`, "3")
		b.waitFor("descriptive failure toast rendered", `String(Array.from(document.querySelectorAll('.toast-notification')).some(toast=>toast.textContent.includes('Local services are disabled. Enable Run Local services')))`, "true")
		b.evaluate(`document.querySelectorAll('.toast-notification').forEach(toast=>window.dismissToast(toast));'dismissed'`)
		b.waitFor("failure toasts dismissed", `String(document.querySelectorAll('.toast-notification').length)`, "0")

		b.click(`input[name="title"]`)
		b.typeText("New task draft")
		b.click(`[name="message"]`)
		b.typeText("Implement this feature")
		b.click("#task-details-opener")
		b.waitFor("draft inspector", `document.getElementById('task-details-opener').getAttribute('aria-expanded')`, "true")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1100, "height": 760, "deviceScaleFactor": 1, "mobile": false}, nil)
		// Allow subpixel flex-layout rounding while retaining the intended 8px gap.
		b.waitFor("breadcrumb and panel toggle do not overlap", `(function(){var caret=document.getElementById('task-resource-selector-button').getBoundingClientRect(),toggle=document.getElementById('task-details-opener').getBoundingClientRect();return caret.right+8<=toggle.left+0.5 ? 'true' : JSON.stringify({caret:caret.toJSON(),toggle:toggle.toJSON(),header:document.querySelector('#task-detail-content > [data-page-header]').getBoundingClientRect().toJSON()})})()`, "true")

		b.click(`[data-tab="schedules"]`)
		b.click(`[aria-label="Add schedule"]`)
		b.evaluate(`document.querySelector('dialog [name="run_at"]').value='2035-01-02T09:30'; window.refreshScheduleDateTimes(document.querySelector('dialog')); document.querySelector('dialog select[name="repeat_type"]').value='weekly'; document.querySelector('dialog select[name="repeat_type"]').dispatchEvent(new Event('change')); 'configured'`)
		b.click(`[data-schedule-save]`)
		b.waitFor("pending schedule card", `String(!document.querySelector('[data-draft-schedule-card]').hidden && !document.querySelector('[data-schedule-editor]').open)`, "true")
		b.click(`[data-tab="attachments"]`)
		b.waitFor("draft attachments", `String(document.getElementById('new-task-files').getClientRects().length>0)`, "true")
		b.click("#task-details-opener")
		b.waitFor("draft retained", `document.querySelector('[name="message"]').value`, "Implement this feature")
		b.click("#task-resource-selector-button")
		b.waitFor("task breadcrumb results", `String(document.querySelector('#task-resource-selector-dialog').textContent.includes('Existing task'))`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape"}, nil)
		b.evaluate(`document.querySelector('input[name="title"]').value=''`)
		b.click("#task-message-input")
		// Catalog and model fetches settle independently of the HTMX page swap.
		b.waitFor("composer destination ready", `(function(){var data=document.getElementById('task-thread-form').dataset;return String(data.destinationCatalogPending==='false' && data.destinationModelsPending==='false');})()`, "true")
		b.evaluate(`window.creationErrors=[];var m=document.getElementById('task-message-input');m.value='[Gone](ov://task/missing)';m.dispatchEvent(new Event('input',{bubbles:true}));window.ovTaskMentions.focus(m,m.value.length);'ready'`)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13}, nil)
		b.waitFor("one mention warning", `window.creationErrors.join('|')`, "A mentioned task is unavailable in this project. Remove it or select another task.")
		b.waitFor("rejected draft retained", `document.getElementById('task-message-input').value`, "[Gone](ov://task/missing)")
		b.evaluate(`window.creationErrors=[];m.value='[alice](ov://user/gone)';m.dispatchEvent(new Event('input',{bubbles:true}));window.ovTaskMentions.focus(m,m.value.length);'ready'`)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13}, nil)
		b.waitFor("one unavailable person warning", `window.creationErrors.join('|')`, "@alice is no longer available in this project. Remove the mention or select another person.")
		b.waitFor("rejected person badge retained", `document.getElementById('task-message-input').value`, "[alice](ov://user/gone)")
		b.evaluate(`m.value='Implement this feature';m.dispatchEvent(new Event('input',{bubbles:true}));m.focus();'ready'`)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13}, nil)
		b.waitFor("first message navigation", `location.pathname`, "/tasks/created-1")
		b.waitFor("app shell retained after first send", `String(Boolean(window.originalSidebar && window.originalSidebar.isConnected && document.getElementById('sidebar')===window.originalSidebar && window.originalSidebar.getClientRects().length && document.querySelector('#main-content #created-thread')))`, "true")
		for attempt := 1; attempt <= 3; attempt++ {
			b.waitFor("accepted composer cleared", `document.getElementById('task-message-input').value`, "")
			b.waitFor("follow-up composer focused", `document.activeElement.id`, "task-message-input")
			if attempt == 2 {
				// Exercise HTMX's detach/reinsert fallback on engines without moveBefore.
				b.evaluateAwait(`fetch('/test/running-thread').then(r=>r.text()).then(html=>{
					const move = Element.prototype.moveBefore;
					try {
						delete Element.prototype.moveBefore;
						window.applyTaskThreadSnapshot(document.getElementById('task-thread-view'),html,'morph:outerHTML');
					} finally { if (move) Element.prototype.moveBefore = move; }
					return 'updated';
				})`)
				b.waitFor("task started", `document.getElementById('task-thread-view').dataset.taskStatus`, string(models.StatusRunning))
				b.waitFor("running snapshot retains composer focus", `document.activeElement.id`, "task-message-input")
			}
			b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowUp", "code": "ArrowUp", "windowsVirtualKeyCode": 38}, nil)
			b.waitFor("initial message recalled", `document.getElementById('task-message-input').value`, "Implement this feature")
			if attempt == 3 {
				break
			}
			b.click(`#sidebar [data-nav-base="/tasks"]`)
			b.waitFor("board return", `location.pathname`, "/tasks")
			b.waitFor("board settled", `String(!document.querySelector('.htmx-settling, .htmx-swapping, .htmx-request'))`, "true")
			b.click(`a[hx-get^="/tasks/new"]`)
			b.waitFor("second new workspace", `location.pathname`, "/tasks/new")
			b.waitFor("new composer settled", `String(!document.querySelector('.htmx-settling, .htmx-swapping, .htmx-request') && !!document.getElementById('task-message-input'))`, "true")
			b.waitFor("new task never restores the previous message", `document.getElementById('task-message-input').value`, "")
			b.click("#task-message-input")
			b.typeText("Implement this feature")
			// Catalog and model fetches settle independently of the HTMX page swap.
			b.waitFor("composer destination ready", `(function(){var data=document.getElementById('task-thread-form').dataset;return String(data.destinationCatalogPending==='false' && data.destinationModelsPending==='false');})()`, "true")
			if attempt == 1 {
				b.click(`#task-thread-form .chat-send-button`)
			} else {
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13}, nil)
			}
			b.waitFor("next message navigation", `location.pathname`, fmt.Sprintf("/tasks/created-%d", attempt+1))
		}
	})
	if sends.Load() != 3 {
		t.Fatalf("expected three first-message sends, got %d", sends.Load())
	}
	if unexpected.Load() != 0 {
		t.Fatalf("unsaved task made %d persisted-task requests", unexpected.Load())
	}
}

func workspacePanelSnapshot(mode any, task *models.Task) templ.Component {
	switch mode {
	case "goal":
		return TaskGoalPanel(task.ID, nil)
	case "schedule":
		return TaskSchedulePanel(task, nil)
	case "chain":
		return TaskChainPanel(task, nil)
	case "reviews":
		return components.ReviewCommentList(nil, task.ID, task.ProjectID)
	}
	return nil
}

func TestBrowserFunctional_TaskWorkspacePanelAndDiff(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "workspace-project", Name: "Workspace"}
	task := &models.Task{ID: "workspace-task", ProjectID: project.ID, Title: "Workspace", Status: models.StatusCompleted, Category: models.CategoryCompleted}
	render := func(c templ.Component) string {
		t.Helper()
		var out bytes.Buffer
		if err := c.Render(context.Background(), &out); err != nil {
			t.Fatal(err)
		}
		return out.String()
	}
	var summaryRequests, diffRequests, threadRequests atomic.Int32
	var recoveredDiff atomic.Bool
	var summaryRequestsBeforeBurst int32
	var files atomic.Int32
	var summaryStatus atomic.Value
	summaryStatus.Store("completed")
	fileEvents := make(chan string, 30)
	executions := []models.Execution{}
	for i := 0; i < 20; i++ {
		executions = append(executions, models.Execution{ID: fmt.Sprintf("execution-%d", i), TaskID: task.ID, Status: models.ExecCompleted, DurationMs: 12000, PromptSent: strings.Repeat("Reading history ", 20), StartedAt: time.Unix(int64(i+1), 0)})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks/sidebar" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/ui/project-catalog":
			fmt.Fprint(w, `<select data-project-catalog-servers></select>`)
		case "/chat/input-requests":
			// Completed executions have no pending question cards.
		case "/tasks/workspace-task/detail-status":
			fmt.Fprint(w, render(TaskDetailMetrics(task, models.TaskExecutionMetrics{}, nil, "")))
		case "/ui/preferences":
			w.WriteHeader(http.StatusNoContent)
		case "/events/ws":
			serveBrowserLiveSnapshots(w, r, fileEvents, true, false, func(cmd map[string]any) any {
				if cmd["mode"] == "questions" {
					return map[string]any{"html": ""}
				}
				if panel := workspacePanelSnapshot(cmd["mode"], task); panel != nil {
					return map[string]any{"html": render(panel)}
				}
				if cmd["mode"] == "queue" {
					return map[string]any{"html": render(components.ChatComposerQueuedInputRowsForTask(nil, components.TaskQueuedSteerEndpoint, task.ID))}
				}
				return map[string]any{"html": render(components.TaskThreadSocketView(task, executions, nil, nil, nil, false, 30, map[string]bool{}))}
			})

		case "/tasks/workspace-task":
			tab := r.URL.Query().Get("tab")
			if tab == "" {
				tab = "chat"
			}
			if r.Header.Get("HX-Request") == "true" {
				fmt.Fprint(w, render(TaskDetailContent(task, nil, nil, nil, nil, nil, nil, tab, nil)))
			} else {
				fmt.Fprint(w, render(TaskDetailPage([]models.Project{project}, task, nil, nil, nil, nil, nil, nil, tab, nil)))
			}
		case "/tasks/workspace-task/thread":
			threadRequests.Add(1)
			fmt.Fprint(w, render(components.TaskThreadView(task, executions, nil, nil, nil, nil, false, 30)))
		case "/test/pending-inputs":
			fmt.Fprint(w, render(components.ChatComposerQueuedInputRowsForTask([]models.ThreadInput{
				{ID: "queued-review", TaskID: task.ID, InputMode: models.ThreadInputModeQueued, Content: "Check the light theme"},
				{ID: "steered-review", TaskID: task.ID, InputMode: models.ThreadInputModeSteering, Content: "Keep the accent color"},
			}, func(models.ThreadInput) string { return "/test/steer" }, task.ID)))
		case "/tasks/workspace-task/changes/summary":
			summaryRequests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			status := summaryStatus.Load().(string)
			// A distinct rendered value proves that this status's summary was applied.
			comments := map[string]int{"queued": 1, "running": 2, "completed": 0}[status]
			fmt.Fprintf(w, `{"files":%d,"insertions":51,"deletions":12,"status":%q,"duration":"12m 41s","review_comments":%d}`, files.Load(), status, comments)
		case "/tasks/workspace-task/changes":
			if r.URL.Query().Get("composer_action") == "1" {
				fmt.Fprint(w, render(ComposerChangesAction(task, nil, true, false)))
				return
			}
			diffRequests.Add(1)
			if recoveredDiff.Load() {
				fmt.Fprint(w, `<div id="diff-viewer">Recovered full diff</div>`)
			} else {
				fmt.Fprint(w, `<div id="diff-viewer">Authoritative full diff</div>`)
			}
		case "/auth/me":
			fmt.Fprint(w, `{"authenticated":false}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/workspace-task?from=alerts", "task-workspace", func(b *composerFocusCDP) {
		b.waitFor("thread mounted", `String(Boolean(document.getElementById('task-message-input')))`, "true")
		b.waitFor("no empty activity row", `String(document.getElementById('task-change-activity').hidden)`, "true")
		for _, status := range []string{"queued", "running", "completed"} {
			summaryStatus.Store(status)
			fileEvents <- `{"type":"file_modified","task_id":"workspace-task","project_id":"workspace-project"}`
			comments := map[string]string{"queued": "1 comment", "running": "2 comments", "completed": ""}[status]
			b.waitFor(status+" summary applied", `document.querySelector('[data-change-comments]').textContent`, comments)
			b.waitFor("empty task stays hidden while "+status, `String(document.getElementById('task-change-activity').checkVisibility())`, "false")
		}
		for _, step := range []struct {
			status  string
			files   int32
			visible bool
		}{
			{"completed", 3, true}, // Earlier runs have changes available to review.
			{"queued", 3, true},
			{"running", 3, true},   // The server includes saved changes during a rerun.
			{"completed", 3, true}, // Task-wide changes remain after a no-op rerun.
			{"running", 3, true},
			{"completed", 0, false}, // Hide only once the task-wide summary is empty at rest.
			{"queued", 0, false},    // A later empty run must not resurrect the control.
			{"completed", 0, false},
		} {
			files.Store(step.files)
			summaryStatus.Store(step.status)
			fileEvents <- `{"type":"file_modified","task_id":"workspace-task","project_id":"workspace-project"}`
			comments := map[string]string{"queued": "1 comment", "running": "2 comments", "completed": ""}[step.status]
			b.waitFor("rerun summary applied", `document.querySelector('[data-change-files]').textContent + ':' + document.querySelector('[data-change-comments]').textContent`, fmt.Sprintf("%d files:%s", step.files, comments))
			b.waitFor("rerun diff visibility", `String(document.getElementById('task-change-activity').checkVisibility())`, fmt.Sprint(step.visible))
		}
		b.waitFor("panel closed", `String(document.getElementById('task-details-panel').hidden)`, "true")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1500, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.click("#task-details-opener")
		b.waitFor("panel opened", `document.getElementById('task-details-opener').getAttribute('aria-expanded')`, "true")
		b.waitFor("shared tab to heading spacing", `String(Math.round(document.querySelector('#task-detail-metrics h3').getBoundingClientRect().top-document.querySelector('#task-details-panel [role="tablist"]').getBoundingClientRect().bottom))`, "28")
		b.evaluate(`window.openVibelyDisplay.set('chrome','current'); 'ready'`)
		b.waitFor("inspector below project titlebar with shell inset", `(function(){var r=document.getElementById('task-details-panel').getBoundingClientRect();return [Math.round(r.top-document.getElementById('desktop-project-titlebar').getBoundingClientRect().bottom),Math.round(innerWidth-r.right),Math.round(innerHeight-r.bottom)].join(':')})()`, "0:10:10")
		b.waitFor("task divider fades span the panel below the project tabs", `(function(){
			const panel = document.getElementById('task-details-panel');
			const handle = document.getElementById('task-panel-divider');
			const line = getComputedStyle(handle, '::after');
			const halo = getComputedStyle(handle, '::before');
			const border = getComputedStyle(panel, '::before');
			return String(handle.getBoundingClientRect().top === document.getElementById('desktop-project-titlebar').getBoundingClientRect().bottom &&
				handle.offsetHeight === panel.offsetHeight && line.width === '1px' && halo.width === '6px' && border.borderLeftWidth === '1px' &&
				line.maskImage === border.maskImage && halo.maskImage === border.maskImage && line.maskImage.includes('18%') && line.maskImage.includes('82%'));
		})()`, "true")
		b.waitFor("task outer shell cannot rubber-band away from fixed inspector", `(function(){return String([document.documentElement,document.body,document.getElementById('main-content')].every(function(el){return getComputedStyle(el).overscrollBehaviorY==='none'}))})()`, "true")
		b.waitFor("single toggle and no panel heading", `String(document.querySelector('#task-details-panel h2')===null && document.querySelector('#task-details-panel [aria-label="Collapse details panel"]')===null && document.querySelector('#task-details-opener line').getAttribute('x1')==='15')`, "true")
		b.waitFor("symmetric thread gutters", `(function(){var chat=document.getElementById('tab-chat').getBoundingClientRect(),main=document.getElementById('main-content').getBoundingClientRect(),panel=document.getElementById('task-details-panel').getBoundingClientRect();return String(Math.abs((panel.left-chat.right)-(chat.left-main.left))<1)})()`, "true")
		b.waitFor("reference tab vertical spacing", `(function(){var row=getComputedStyle(document.querySelector('#task-details-panel [role="tablist"]')),tab=getComputedStyle(document.getElementById('inspector-tab-details'));return [row.marginTop,row.marginBottom,tab.paddingTop,tab.paddingBottom,tab.lineHeight,tab.fontWeight].join(':')})()`, "8px:16px:6px:6px:20px:400")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1100, "height": 760, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("desktop windowed panel below titlebar and docked", `(function(){var p=document.getElementById('task-details-panel'),r=p.getBoundingClientRect(),chat=document.getElementById('tab-chat').getBoundingClientRect();return String(r.top===document.getElementById('desktop-project-titlebar').getBoundingClientRect().bottom && r.bottom===innerHeight-10 && p.dataset.overlay==='false' && chat.right<r.left)})()`, "true")
		titlebarBottom := b.evaluate(`String(document.getElementById('desktop-project-titlebar').getBoundingClientRect().bottom)`)
		resizedBottom := b.evaluate(`(function(){var bar=document.getElementById('desktop-project-titlebar'),rect=bar.getBoundingClientRect();bar.style.height=(rect.height+8)+'px';return String(rect.bottom+8)})()`)
		b.waitFor("desktop titlebar height tracked", `String(document.getElementById('task-details-panel').getBoundingClientRect().top)`, resizedBottom)
		b.evaluate(`document.getElementById('desktop-project-titlebar').style.height=''; 'restored'`)
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1500, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("titlebar offset restored", `String(document.getElementById('task-details-panel').getBoundingClientRect().top)`, titlebarBottom)
		b.evaluate(`window.failedPanelRequestDone=false;htmx.ajax('GET','/missing',{target:'#task-detail-content'}).catch(function(){}).finally(function(){window.failedPanelRequestDone=true;});'requested'`)
		b.waitFor("failed task request completed", `String(window.failedPanelRequestDone)`, "true")
		b.click("#task-panel-divider")
		key := func(key string) {
			b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": key}, nil)
			b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": key}, nil)
		}
		key("ArrowLeft")
		b.waitFor("keyboard resize persisted", `localStorage.getItem('task-inspector-width')`, "440")
		var x, y float64
		if _, err := fmt.Sscanf(b.evaluate(`(function(){var r=document.getElementById('task-panel-divider').getBoundingClientRect();return (r.left+r.width/2)+' '+(r.top+20)})()`), "%f %f", &x, &y); err != nil {
			t.Fatal(err)
		}
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": x, "y": y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
		b.waitFor("pointer resize has no outline", `getComputedStyle(document.getElementById('task-panel-divider')).outlineStyle`, "none")
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x - 60, "y": y, "button": "left", "buttons": 1}, nil)
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": x - 60, "y": y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
		b.waitFor("pointer resize persisted", `localStorage.getItem('task-inspector-width')`, "500")
		for _, kind := range []string{"mousePressed", "mouseReleased"} {
			b.call("Input.dispatchMouseEvent", map[string]any{"type": kind, "x": x - 60, "y": y, "button": "left", "clickCount": 2}, nil)
		}
		b.waitFor("double click reset", `localStorage.getItem('task-inspector-width')`, "420")
		b.click(`[data-tab="schedules"]`)
		key("ArrowRight")
		b.waitFor("keyboard tab navigation", `document.activeElement.getAttribute('data-tab')+':'+document.activeElement.getAttribute('aria-selected')`, "chaining:true")
		b.click("#task-details-opener")
		b.click("#task-details-opener")
		b.waitFor("tab remembered", `document.querySelector('#task-details-panel [aria-selected="true"]').dataset.tab`, "chaining")
		b.click("#task-details-opener")
		b.click("#task-message-input")
		b.typeText("Keep this draft")
		shortcut := func() {
			b.evaluate(`(function(){var apple=/Mac|iPhone|iPad/.test(navigator.platform);document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{key:'D',code:'KeyD',metaKey:apple,ctrlKey:!apple,shiftKey:true,bubbles:true,cancelable:true}));return 'sent';})()`)
		}
		shortcut()
		b.waitFor("shortcut opens changes from composer", `new URL(location.href).searchParams.get('tab')`, "changes")
		shortcut()
		b.waitFor("shortcut returns to thread", `String(document.getElementById('tab-changes').classList.contains('hidden') && document.activeElement===document.getElementById('task-message-input') && document.getElementById('task-message-input').value==='Keep this draft')`, "true")
		b.wheel("#task-thread-messages", -650)
		b.evaluate(`window.savedThread=document.getElementById('task-thread-view');window.savedComposer=document.getElementById('task-message-input');window.savedScroll=document.getElementById('task-thread-messages').scrollTop;window.savedSources=window._threadEventSources; 'saved'`)
		summaryRequestsBeforeBurst = summaryRequests.Load()
		files.Store(3)
		for i := 0; i < 20; i++ {
			fileEvents <- `{"type":"file_modified","task_id":"workspace-task","project_id":"workspace-project"}`
		}
		b.waitFor("live summary", `document.getElementById('task-change-activity').hidden+':'+document.querySelector('[data-change-summary]').textContent.includes('3 files')`, "false:true")
		b.waitFor("no completed status label", `String(document.querySelector('[data-task-terminal-status]')===null)`, "true")
		b.waitFor("summary first inside composer", `String(document.querySelector('#task-thread-form > .contents > #task-change-activity') !== null && document.getElementById('task-change-activity').getBoundingClientRect().bottom <= document.getElementById('pending-thread-inputs').getBoundingClientRect().top)`, "true")
		b.evaluate(`htmx.ajax('GET', '/test/pending-inputs', {target:'#pending-thread-inputs',swap:'outerHTML'}); 'loading'`)
		b.waitFor("changes stay above queued and steered rows after live replacement", `(function(){var bar=document.getElementById('task-change-activity'),rows=document.querySelectorAll('#pending-thread-inputs [data-thread-input-id]');return String(rows.length===2 && Array.from(rows).every(function(row){return bar.getBoundingClientRect().bottom<=row.getBoundingClientRect().top}) && document.querySelectorAll('#task-change-activity').length===1)})()`, "true")
		b.evaluate(`window.savedScroll=document.getElementById('task-thread-messages').scrollTop; 'saved'`)
		b.click("[data-review-changes]")
		b.waitFor("one click full diff", `String(document.getElementById('diff-viewer')&&document.getElementById('diff-viewer').textContent)`, "Authoritative full diff")
		recoveredDiff.Store(true)
		b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true,reconciliation:true}})); 'recover'`)
		b.waitFor("missed file event refreshes open diff", `document.getElementById('diff-viewer').textContent`, "Recovered full diff")
		recoveredDiff.Store(false)

		b.waitFor("changes breadcrumb and separate task menu", `String(!document.getElementById('task-breadcrumb-changes').hidden && !document.getElementById('task-breadcrumb-title').disabled && document.getElementById('task-resource-selector-button').hasAttribute('data-breadcrumb-selector-caret-only') && document.getElementById('task-workspace-back').getAttribute('aria-label')==='Back to thread')`, "true")
		b.waitFor("return controls advertise diff toggle shortcut", `String(['task-workspace-back','task-breadcrumb-title'].every(function(id){var el=document.getElementById(id),apple=/Mac|iPhone|iPad/.test(navigator.platform);return (el.dataset.ovTooltip||el.title)==='Back to thread ('+(apple?'⌘⇧D':'Ctrl+Shift+D')+')' && el.getAttribute('aria-keyshortcuts')===(apple?'Meta+Shift+D':'Control+Shift+D')}))`, "true")
		b.waitFor("context retained", `new URLSearchParams(location.search).get('from')+':'+new URLSearchParams(location.search).get('tab')`, "alerts:changes")
		b.waitFor("thread retained", `(window.savedThread===document.getElementById('task-thread-view'))+':'+(window.savedSources===window._threadEventSources)`, "true:true")
		b.evaluate(`var added=document.createElement('div');added.style.height='400px';added.textContent='New message while reviewing changes';document.getElementById('task-thread-messages').appendChild(added); 'appended'`)
		b.click("#task-details-opener")
		b.waitFor("diff inspector docked without covering changes", `(function(){var p=document.getElementById('task-details-panel'),diff=document.getElementById('tab-changes');return String(p.dataset.overlay==='false' && !diff.inert && diff.getBoundingClientRect().right<p.getBoundingClientRect().left)})()`, "true")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1100, "height": 760, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("windowed desktop diff inspector docked below titlebar", `(function(){var p=document.getElementById('task-details-panel'),r=p.getBoundingClientRect(),diff=document.getElementById('tab-changes');return String(r.top===document.getElementById('desktop-project-titlebar').getBoundingClientRect().bottom && p.dataset.overlay==='false' && !diff.inert && diff.getBoundingClientRect().right<r.left)})()`, "true")
		b.click("#task-details-opener")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1500, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("back control ready after resize", `String((()=>{const e=document.getElementById("task-workspace-back"),r=e.getBoundingClientRect();return e.contains(document.elementFromPoint(r.x+r.width/2,r.y+r.height/2))})())`, "true")
		b.click("#task-workspace-back")
		b.waitFor("draft and exact scroll restored", `(window.savedComposer===document.getElementById('task-message-input'))+':'+document.getElementById('task-message-input').value+':'+(document.getElementById('task-thread-messages').scrollTop===window.savedScroll)`, "true:Keep this draft:true")
		b.navigateHistory(-1)
		b.waitFor("Back restores diff in place", `document.getElementById('tab-changes').classList.contains('hidden')+':'+(window.savedThread===document.getElementById('task-thread-view'))`, "false:true")
		b.navigateHistory(1)
		b.waitFor("Forward restores thread in place", `document.getElementById('tab-chat').classList.contains('hidden')+':'+(window.savedThread===document.getElementById('task-thread-view'))`, "false:true")
		b.click(".task-change-summary")
		b.waitFor("toolbar review opens changes", `String(!document.getElementById('tab-changes').classList.contains('hidden'))`, "true")
		b.click("#task-breadcrumb-title")
		b.waitFor("breadcrumb returns to thread without opening menu", `String(document.getElementById('task-breadcrumb-changes').hidden && document.getElementById('task-breadcrumb-title').disabled && !document.querySelector('#task-resource-selector-dialog').open && !document.getElementById('tab-chat').classList.contains('hidden'))`, "true")
		// A pinned thread must follow content received while Changes was visible.
		for _, returnControl := range []string{"#task-workspace-back", "#task-breadcrumb-title", "history"} {
			b.evaluate(`window.resolveScrollTracker('scrollTracker_task-thread-messages', document.getElementById('task-thread-messages')).returnToLatest(false); 'pinned'`)
			b.click(".task-change-summary")
			b.evaluate(`var added=document.createElement('div');added.style.height='400px';added.textContent='Incoming message';document.getElementById('task-thread-messages').appendChild(added); 'appended'`)
			if returnControl == "history" {
				b.navigateHistory(-1)
			} else {
				b.click(returnControl)
			}
			b.waitFor("return follows latest via "+returnControl, `(function(){var m=document.getElementById('task-thread-messages');return String(!document.getElementById('tab-chat').classList.contains('hidden') && Math.abs(m.scrollHeight-m.clientHeight-m.scrollTop)<=2 && !window.resolveScrollTracker('scrollTracker_task-thread-messages', document.getElementById('task-thread-messages')).userScrolledUp)})()`, "true")
		}
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": true}, nil)
		b.waitFor("mobile changes controls contained in composer", `(function(){var form=document.getElementById('task-thread-form').getBoundingClientRect();return String(Array.from(document.querySelectorAll('#task-change-activity button, #task-thread-form-primary-action button')).every(function(el){var r=el.getBoundingClientRect();return r.width>0 && r.left>=form.left && r.right<=form.right && r.bottom<=form.bottom}))})()`, "true")
		b.click("#task-details-opener")
		b.waitFor("mobile full screen sheet", `(function(){var p=document.getElementById('task-details-panel'),r=p.getBoundingClientRect();return p.dataset.overlay+':'+Math.round(r.width)+':'+Math.round(r.left)})()`, "true:390:0")
		b.click("#task-details-opener")
		b.waitFor("same mobile toggle closes and retains right-panel icon", `document.getElementById('task-details-panel').hidden+':'+document.querySelector('#task-details-opener line').getAttribute('x1')`, "true:15")
		b.click("#task-details-opener")
		key("Escape")
		b.waitFor("Escape restores opener focus", `document.getElementById('task-details-panel').hidden+':'+document.activeElement.id`, "true:task-details-opener")
	})
	// Only the initial lazy load uses HTTP. Reconnect uses the socket.
	if threadRequests.Load() != 1 {
		t.Errorf("unexpected thread refreshes: %d requests", threadRequests.Load())
	}
	// The burst may cause one refresh plus one coalesced follow-up if events
	// arrive during the request. Earlier status transitions are independent.
	// Reconciliation also refreshes the summary once.
	if requests := summaryRequests.Load() - summaryRequestsBeforeBurst; requests > 3 {
		t.Errorf("file invalidations not debounced: %d", requests)
	}
	if diffRequests.Load() == 0 {
		t.Fatal("full diff never loaded")
	}
	summaryStatus.Store("running")
	files.Store(3)
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/workspace-task?tab=chat", "task-workspace-rerun-reload", func(b *composerFocusCDP) {
		visible := `String(!!document.getElementById('task-change-activity') && document.getElementById('task-change-activity').checkVisibility())`
		b.waitFor("saved changes visible on direct running-task visit", visible, "true")
		b.evaluate(`window.beforeDiffReload = true; 'ready'`)
		b.reload()
		b.waitFor("new document loaded", `String(!window.beforeDiffReload && !!document.getElementById('task-message-input'))`, "true")
		b.waitFor("saved changes visible after reload", visible, "true")
		b.click("[data-review-changes]")
		b.waitFor("saved changes open after reload", `String(!!document.getElementById('diff-viewer'))`, "true")
	})
	summaryStatus.Store("completed")
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/workspace-task?tab=changes", "task-workspace-deep-links", func(b *composerFocusCDP) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 600, "height": 760, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("direct diff lazy load", `String(document.getElementById('diff-viewer')&&document.getElementById('diff-viewer').textContent)`, "Authoritative full diff")
		b.waitFor("background thread mounted", `String(Boolean(document.getElementById('task-message-input')))`, "true")
		for _, tab := range []string{"chat", "thread", "history", "details", "computer", "schedules", "chaining", "attachments", "lifecycle"} {
			b.call("Page.navigate", map[string]any{"url": server.URL + "/tasks/workspace-task?from=automation&automation_id=origin&automation_name=Source&tab=" + tab}, nil)
			b.waitFor("deep link "+tab, `String(document.readyState!=='loading'&&document.getElementById('task-detail-content').dataset.initialTab)`, tab)
			wantPanel := "false"
			if tab == "chat" || tab == "thread" || tab == "history" {
				wantPanel = "true"
			}
			b.waitFor("surface "+tab, `document.getElementById('task-details-panel').hidden+':'+document.getElementById('tab-chat').classList.contains('hidden')`, wantPanel+":false")
			if wantPanel == "false" {
				b.waitFor("selected inspector "+tab, `String(document.querySelector('#task-details-panel [aria-selected="true"]')&&document.querySelector('#task-details-panel [aria-selected="true"]').dataset.tab)`, tab)
				if tab == "details" {
					b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape"}, nil)
					b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape"}, nil)
					b.waitFor("direct overlay Escape", `document.getElementById('task-details-panel').hidden+':'+document.activeElement.id`, "true:task-details-opener")
				}
			}
		}
	})
}

func TestBrowserFunctional_TaskChangesStickyHeadersStayInsideWorkspace(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "sticky-project", Name: "Sticky"}
	task := &models.Task{ID: "sticky-task", ProjectID: project.ID, Title: "Sticky headers", Status: models.StatusCompleted, Category: models.CategoryCompleted}
	diff := "diff --git a/example.go b/example.go\n--- a/example.go\n+++ b/example.go\n@@ -1,100 +1,100 @@\n" + strings.Repeat(" unchanged line\n", 100)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks/sidebar" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/tasks/sticky-task":
			_ = TaskDetailPage([]models.Project{project}, task, nil, nil, nil, nil, nil, nil, "changes", nil).Render(r.Context(), w)
		case "/tasks/sticky-task/changes":
			_ = components.DiffViewer(diff, task.ID, nil, "inline").Render(r.Context(), w)
		case "/tasks/sticky-task/changes/file":
			_ = components.DiffChunk([]components.DiffFile{components.ParseDiffOutput(diff)[0]}, 0, "inline", task.ID, nil, 0, components.DiffCodeRevision(components.ParseDiffOutput(diff)[0])).Render(r.Context(), w)
		case "/tasks/sticky-task/changes/summary":
			fmt.Fprint(w, `{"files":1}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/sticky-task?tab=changes", "sticky-diff", func(b *composerFocusCDP) {
		b.waitFor("diff loaded", `String(!!document.querySelector('.diff-file-header'))`, "true")
		b.waitFor("Changes scrollbar reaches page edge with content clearance", `(function(){var s=document.getElementById('tab-changes'),m=document.getElementById('main-content'),r=s.getBoundingClientRect(),content=document.getElementById('changes-content').getBoundingClientRect();return String(Math.abs(r.right-m.getBoundingClientRect().right)<2 && r.right-content.right>=24 && m.scrollHeight<=m.clientHeight+1)})()`, "true")
		b.waitFor("scroll diff workspace", `(function(){var s=document.getElementById('tab-changes');s.scrollTop=300;return String(s.scrollTop>0)})()`, "true")
		b.waitFor("whole pinned header visible", `(function(){var s=document.getElementById('tab-changes').getBoundingClientRect(),h=document.querySelector('.diff-file-header'),r=h.getBoundingClientRect();return String(Math.abs(r.top-s.top)<1 && r.bottom<=s.bottom && h.dataset.stuck==='1')})()`, "true")
		b.waitFor("reset scrolling", `(function(){document.getElementById('tab-changes').scrollTop=0;return 'done'})()`, "done")
		b.waitFor("rounded header restored", `String(!document.querySelector('.diff-file-header').hasAttribute('data-stuck'))`, "true")
	})
}

func TestBrowserFunctional_TaskPanelOpenPreferenceAcrossProjects(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/events/ws" {
			serveBrowserLiveFixtureWithComputer(w, r, nil, true)
			return
		}
		if r.URL.Path == "/tasks/sidebar" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if static.ServeAsset(w, r) {
			return
		}
		if strings.HasSuffix(r.URL.Path, "/thread") || strings.HasSuffix(r.URL.Path, "/changes/summary") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if !strings.HasPrefix(r.URL.Path, "/tasks/") || strings.Contains(strings.TrimPrefix(r.URL.Path, "/tasks/"), "/") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		project := models.Project{ID: r.URL.Query().Get("project_id"), Name: "Project"}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/tasks/new" {
			if err := NewTask([]models.Project{project}, &project, nil, nil).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		task := &models.Task{ID: strings.TrimPrefix(r.URL.Path, "/tasks/"), ProjectID: project.ID, Title: "Task", Status: models.StatusCompleted, Category: models.CategoryCompleted}
		tab := r.URL.Query().Get("tab")
		if tab == "" {
			tab = "chat"
		}
		if r.Header.Get("HX-Request") == "true" {
			if err := TaskDetailContent(task, nil, nil, nil, nil, nil, nil, tab, nil).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if err := TaskDetailPage([]models.Project{project}, task, nil, nil, nil, nil, nil, nil, tab, nil).Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/one?project_id=one", "panel-preference", func(b *composerFocusCDP) {
		b.waitFor("workspace initialized", `String(document.readyState==='complete' && typeof window.taskWorkspace?.togglePanel==='function')`, "true")
		b.waitFor("initially closed", `String(document.getElementById('task-details-opener')?.getAttribute('aria-expanded'))`, "false")
		b.click("#task-details-opener")
		b.waitFor("open preference saved", `localStorage.getItem('task-inspector-open-one')`, "true")
		softNavigate := func(path, open, tab string) {
			b.evaluate(`window.panelSwapSettled=false; window.openVibelyNavigate('` + path + `').then(function(){setTimeout(function(){window.panelSwapSettled=true},100)}); 'started'`)
			b.waitFor("task navigation settled", `String(window.panelSwapSettled)`, "true")
			b.waitFor("task-specific panel state", `String(document.getElementById('task-details-opener').getAttribute('aria-expanded'))`, open)
			if tab != "" {
				b.waitFor("task-specific selected tab", `document.querySelector('#task-details-panel [aria-selected="true"]')?.dataset.tab`, tab)
			}
		}
		b.click(`[data-tab="attachments"]`)
		softNavigate("/tasks/other?project_id=one", "false", "")
		b.click("#task-details-opener")
		b.click(`[data-tab="chaining"]`)
		softNavigate("/tasks/one?project_id=one", "true", "attachments")
		softNavigate("/tasks/other?project_id=one", "true", "chaining")
		b.click("#task-details-opener")
		softNavigate("/tasks/one?project_id=one", "true", "attachments")
		navigate := func(path, expected string) {
			// Page.navigate returns before the new document finishes initializing.
			// Its parsed controls can already match the expected panel state while
			// their taskWorkspace click handler is still unavailable. Mark the old
			// document as well so same-URL reloads cannot satisfy the readiness wait.
			b.evaluate(`window.panelNavigationPending = true; 'marked'`)
			b.call("Page.navigate", map[string]any{"url": server.URL + path}, nil)
			b.waitFor("navigation ready", `!window.panelNavigationPending && document.readyState==='complete' && typeof window.taskWorkspace?.togglePanel==='function' ? location.pathname + location.search + ':' + (document.getElementById('task-detail-content')?.dataset.projectId || '') : 'initializing'`, path+":"+strings.Split(strings.Split(path, "project_id=")[1], "&")[0])
			b.waitFor("restored panel", `String(document.getElementById('task-details-opener')?.getAttribute('aria-expanded'))`, expected)
		}
		for _, path := range []string{"/tasks/other?project_id=one&tab=details", "/tasks/two?project_id=two&tab=details", "/tasks/one?project_id=one&tab=details"} {
			b.evaluate(`window.panelSwapSettled = false; window.openVibelyNavigate('` + path + `').then(function(){setTimeout(function(){window.panelSwapSettled=true},100)}); 'started'`)
			b.waitFor("task swap settled", `String(window.panelSwapSettled)`, "true")
			b.waitFor("Details content visible after task/project swap", `String(!document.getElementById('task-details-panel').hidden && !document.getElementById('tab-details').classList.contains('hidden') && document.querySelector('[data-detail-property=priority]').checkVisibility() && document.getElementById('task-detail-view').getBoundingClientRect().height > 100)`, "true")
		}
		navigate("/tasks/two?project_id=two", "false")
		navigate("/tasks/new?project_id=three", "false")
		b.click("#task-details-opener")
		b.waitFor("new task panel opened manually", `String(document.getElementById('task-details-opener').getAttribute('aria-expanded'))`, "true")
		navigate("/tasks/two?project_id=two", "false")
		b.evaluate(`localStorage.setItem('task-inspector-open-new-three','true'); localStorage.setItem('task-inspector-open','true'); 'seeded'`)
		navigate("/tasks/new?project_id=three", "false")
		navigate("/tasks/one?project_id=one", "true")
		b.click("#task-details-opener")
		b.waitFor("closed preference saved", `localStorage.getItem('task-inspector-open-one')`, "false")
		navigate("/tasks/one?project_id=one", "false")
		navigate("/tasks/two?project_id=two&tab=details", "true")
		b.click("#task-details-opener")
		navigate("/tasks/one?project_id=one", "false")
		b.click("#task-details-opener")
		navigate("/tasks/two?project_id=two", "false")
		navigate("/tasks/one?project_id=one", "true")
		b.click("#task-details-opener")
		navigate("/tasks/one?project_id=one", "false")
		b.click("#task-details-opener")
		b.waitFor("computer tab available", `String(!document.querySelector('[data-tab="computer"]').hidden)`, "true")
		b.click(`[data-tab="computer"]`)
		navigate("/tasks/two?project_id=two", "false")
		navigate("/tasks/one?project_id=one", "true")
		b.waitFor("computer selection restored", `document.querySelector('#task-details-panel [aria-selected="true"]')?.dataset.tab`, "computer")
		b.click("#task-details-opener")
		softNavigate("/tasks/two?project_id=two", "false", "")
		softNavigate("/tasks/one?project_id=one", "false", "")
		b.waitFor("computer allowed while panel is closed", `String(!document.querySelector('[data-tab="computer"]').hidden)`, "true")
		b.waitFor("closed panel keeps Computer preference", `localStorage.getItem('task-inspector-tab-one')`, "computer")
		b.click("#task-details-opener")
		b.waitFor("reopened panel selects Computer", `document.querySelector('#task-details-panel [aria-selected="true"]')?.dataset.tab`, "computer")
		navigate("/tasks/two?project_id=two", "false")
		b.call("Page.addScriptToEvaluateOnNewDocument", map[string]any{"source": `window.panelTabWrites=[]; const originalSetItem=Storage.prototype.setItem; Storage.prototype.setItem=function(key,value){if(key==='task-inspector-tab-one')window.panelTabWrites.push(value);return originalSetItem.call(this,key,value);};`}, nil)
		navigate("/tasks/one?project_id=one&tab=changes", "true")
		b.waitFor("computer selection restored alongside Changes", `document.querySelector('#task-details-panel [aria-selected="true"]')?.dataset.tab`, "computer")
		b.waitFor("Changes remains visible", `String(!document.getElementById('tab-changes').classList.contains('hidden'))`, "true")
		b.waitFor("computer preference preserved", `localStorage.getItem('task-inspector-tab-one')`, "computer")
		b.waitFor("temporary Details never overwrites preference", `String(!window.panelTabWrites.includes('details'))`, "true")
		navigate("/tasks/one?project_id=one&tab=details", "true")
		b.waitFor("explicit Details link overrides saved Computer tab", `localStorage.getItem('task-inspector-tab-one')`, "details")
	})
}

func TestBrowserFunctional_TaskScheduleModal(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "schedule-project", Name: "Schedules"}
	task := &models.Task{ID: "schedule-task", ProjectID: project.ID, Title: "Schedule task", Category: models.CategoryBacklog, Status: models.StatusPending}
	var enabled, clear, removed atomic.Bool
	enabled.Store(true)
	clear.Store(true)
	var interval atomic.Int32
	interval.Store(30)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks/sidebar" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if static.ServeAsset(w, r) {
			return
		}
		if r.Method != http.MethodGet && !strings.HasPrefix(r.URL.Path, "/schedules/") && r.URL.Path != "/tasks/schedule-task/schedule" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.Method == http.MethodPut {
			if r.FormValue("original_timezone") != "America/New_York" || r.FormValue("original_repeat_type") != "minutes" || r.FormValue("original_repeat_interval") != "30" || r.FormValue("original_clear_context_on_start") != "true" {
				t.Error("schedule update lost the original picker values")
			}
			interval.Store(45)
			clear.Store(false)
			if r.FormValue("repeat_interval") != "45" || r.FormValue("schedule_agent_definition_present") != "" {
				t.Error("invalid schedule update")
			}
		}
		if r.Method == http.MethodPost {
			if r.URL.Path == "/tasks/schedule-task/schedule" {
				removed.Store(false)
				enabled.Store(true)
			} else {
				enabled.Store(!enabled.Load())
			}
		}
		if r.Method == http.MethodDelete {
			removed.Store(true)
		}
		schedules := []models.Schedule{{ID: "saved", TaskID: task.ID, Timezone: "America/New_York", RepeatType: models.RepeatMinutes, RepeatInterval: int(interval.Load()), Enabled: enabled.Load(), ClearContextOnStart: clear.Load(), RunAt: time.Date(2035, 1, 2, 9, 30, 0, 0, time.Local)}}
		if removed.Load() {
			schedules = nil
		}
		w.Header().Set("Content-Type", "text/html")
		if r.Method != http.MethodGet {
			_ = TaskSchedulePanel(task, schedules).Render(r.Context(), w)
			return
		}
		if r.URL.Path == "/tasks/schedule-task" {
			_ = TaskDetailPage([]models.Project{project}, task, nil, nil, schedules, nil, nil, nil, "schedules", nil).Render(r.Context(), w)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/schedule-task?tab=schedules", "schedule-modal", func(b *composerFocusCDP) {
		b.waitFor("schedule card", `String(!!document.getElementById('schedule-card-saved'))`, "true")
		b.waitFor("schedule highlight clears panel edges", `(function(){var row=document.querySelector('.inspector-summary').getBoundingClientRect(),panel=document.getElementById('task-details-panel').getBoundingClientRect();return String(row.left-panel.left>=12 && panel.right-row.right>=12)})()`, "true")
		b.waitFor("schedule text shares heading gutter", `(function(){var heading=document.querySelector('#task-schedule-panel h3').getBoundingClientRect(),text=document.querySelector('.inspector-summary .font-semibold').getBoundingClientRect();return String(Math.abs(heading.left-text.left)<1)})()`, "true")
		b.waitFor("schedule arrow centered", `(function(){var button=document.querySelector('.inspector-summary').getBoundingClientRect(),arrow=document.querySelector('.inspector-summary > [aria-hidden]').getBoundingClientRect();return String(Math.abs((button.top+button.bottom-arrow.top-arrow.bottom)/2)<1)})()`, "true")
		b.click("#inspector-tab-details")
		b.evaluate(`window.detailsHeading=document.querySelector('#task-detail-metrics h3').getBoundingClientRect().top; window.detailsRow=document.querySelector('.task-property-row').getBoundingClientRect().top; 'measured'`)
		b.click("#inspector-tab-schedules")
		b.waitFor("schedule vertical alignment matches Details", `(function(){return String(Math.abs(document.querySelector('#task-schedule-panel h3').getBoundingClientRect().top-window.detailsHeading)<1 && Math.abs(document.querySelector('.inspector-summary').getBoundingClientRect().top-window.detailsRow)<1)})()`, "true")
		b.waitFor("saved schedule title matches empty schedule spacing", `String(Math.abs(
			document.querySelector('#task-schedule-panel [data-summary-title]').getBoundingClientRect().top -
			document.querySelector('#task-schedule-panel h3').getBoundingClientRect().bottom - 12
		) < 1)`, "true")

		b.click(`[data-schedule-open="task-schedule-saved"]`)
		b.waitFor("schedule modal open", `String(document.getElementById('task-schedule-saved').open)`, "true")
		b.evaluate(`(() => {
			const modal = document.getElementById('task-schedule-saved');
			modal.dataset.ovThemeLayer = 'custom';
			modal.style.setProperty('--ov-focus', 'rgb(110, 120, 255)');
			return 'styled';
		})()`)
		checkPickerBorder := func(selector string) {
			b.waitFor(selector+" highlighted while open", `(() => {
				const field = document.querySelector('#task-schedule-saved `+selector+`');
				return String(field.ariaExpanded === 'true' && getComputedStyle(field).borderTopColor === 'rgb(110, 120, 255)');
			})()`, "true")
		}
		b.click(`#task-schedule-saved [data-zone-picker]`)
		checkPickerBorder("[data-zone-picker]")
		b.waitFor("timezone menu aligns with both button edges", `(() => {
			const button = document.querySelector('#task-schedule-saved [data-zone-picker]');
			const menu = document.getElementById(button.getAttribute('aria-controls'));
			const a = button.getBoundingClientRect(), b = menu.getBoundingClientRect();
			return String(b.width > 0 && Math.abs(a.left-b.left)<1 && Math.abs(a.right-b.right)<1);
		})()`, "true")
		b.typeText("missing-zone")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter", "text": "\r", "windowsVirtualKeyCode": 13}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Enter", "code": "Enter", "windowsVirtualKeyCode": 13}, nil)
		b.waitFor("empty timezone search stays editable after Enter", `String(document.activeElement.matches('#task-schedule-saved .inspector-picker:popover-open input') && document.activeElement.value === 'missing-zone')`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape"}, nil)
		b.waitFor("timezone menu closes", `String(!document.querySelector('#task-schedule-saved .inspector-picker:popover-open'))`, "true")
		b.click(`[data-run-at-picker]`)
		checkPickerBorder("[data-run-at-picker]")
		b.waitFor("custom picker in task schedule modal", `String(document.querySelector('.schedule-datetime-popup').matches(':popover-open') && document.querySelectorAll('[data-time-column]').length===3)`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape"}, nil)
		b.waitFor("done keeps task schedule modal open", `String(document.getElementById('task-schedule-saved').open && !document.querySelector('.schedule-datetime-popup').matches(':popover-open'))`, "true")
		b.click(`#task-schedule-saved [data-repeat-picker]`)
		checkPickerBorder("[data-repeat-picker]")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape"}, nil)
		b.waitFor("Escape restores keyboard focus", `String(document.activeElement.matches('#task-schedule-saved [data-repeat-picker][aria-expanded="false"]:focus-visible'))`, "true")
		b.evaluate(`document.querySelector('[data-schedule-editor] [name="repeat_interval"]').value='99'`)
		b.click(`[data-schedule-cancel]`)
		b.click(`[data-schedule-open="task-schedule-saved"]`)
		b.waitFor("cancel discards edits", `document.querySelector('[data-schedule-editor] [name="repeat_interval"]').value`, "30")
		b.evaluate(`document.querySelector('[data-schedule-editor] [name="repeat_interval"]').value='45'; document.querySelector('[data-schedule-editor] input[type="checkbox"]').checked=false; 'configured'`)
		b.click(`[data-schedule-save]`)
		b.waitFor("schedule saved", `String(document.getElementById('schedule-card-saved').textContent.includes('45') && document.getElementById('schedule-card-saved').textContent.includes('Continue previous context') && !document.querySelector('dialog[open]'))`, "true")
		b.evaluate(`window.scheduleLayoutReady=false; requestAnimationFrame(function(){requestAnimationFrame(function(){window.scheduleLayoutReady=true;})}); 'waiting'`)
		b.waitFor("schedule layout settled", `String(window.scheduleLayoutReady)`, "true")
		b.click(`[aria-label="Schedule enabled"]`)
		b.waitFor("schedule paused", `String(document.getElementById('schedule-card-saved').textContent.includes('Paused'))`, "true")
		b.waitFor("schedule card ready after pause", `(function(){var b=document.querySelector('[data-schedule-open="task-schedule-saved"]'),r=b.getBoundingClientRect();return String(b.contains(document.elementFromPoint(r.x+r.width/2,r.y+r.height/2)))})()`, "true")
		b.click(`[data-schedule-open="task-schedule-saved"]`)

		b.waitFor("schedule delete ready", `(function(){var b=document.querySelector('[data-schedule-editor] [hx-delete]'),r=b.getBoundingClientRect();return String(document.elementFromPoint(r.x+r.width/2,r.y+r.height/2)===b)})()`, "true")
		b.click(`[data-schedule-editor] [hx-delete]`)
		b.waitFor("standard delete confirmation", `String(document.querySelector('[data-destructive-confirm-dialog]').open && !!document.getElementById('schedule-card-saved'))`, "true")
		b.click(`[data-destructive-confirm-dialog] .modal-action .btn:not(.btn-error)`)
		b.waitFor("cancel keeps schedule", `String(!document.querySelector('[data-destructive-confirm-dialog]').open && !!document.getElementById('schedule-card-saved'))`, "true")
		b.click(`[data-schedule-editor] [hx-delete]`)
		b.click(`[data-destructive-confirm-dialog] .btn-error`)
		b.waitFor("empty schedule restored", `JSON.stringify({add:!!document.querySelector('[aria-label="Add schedule"]'),card:!!document.getElementById('schedule-card-saved'),root:!!document.getElementById('task-schedule-panel')})`, `{"add":true,"card":false,"root":true}`)

		b.evaluate(`window.scheduleThread=document.getElementById('tab-chat'); 'retained'`)
		b.click(`[aria-label="Add schedule"]`)
		b.waitFor("once hides interval", `String(document.querySelector('[data-schedule-interval]').hidden)`, "true")
		b.evaluate(`var form=document.querySelector('[data-schedule-editor-form]'); form.elements.run_at.value='2020-01-02T12:47'; window.refreshScheduleDateTimes(form); form.elements.repeat_type.value='weekly'; form.elements.repeat_type.dispatchEvent(new Event('change')); form.requestSubmit(); 'attempted'`)
		b.waitFor("past start stays in editor", `String(document.querySelector('[data-schedule-editor]').open && document.querySelector('[data-run-at-picker]').validationMessage.includes('future') && !document.getElementById('schedule-card-saved'))`, "true")
		b.evaluate(`var input=document.querySelector('[data-schedule-editor-form] [name=run_at]'); input.value='2035-01-02T09:30'; input.dispatchEvent(new Event('input')); window.refreshScheduleDateTimes(input.form); 'configured'`)
		b.click(`[data-schedule-save]`)
		b.waitFor("schedule added again", `String(!!document.getElementById('schedule-card-saved') && !document.querySelector('[aria-label="Add schedule"]'))`, "true")
		b.waitFor("thread stays mounted", `String(window.scheduleThread===document.getElementById('tab-chat') && window.scheduleThread.isConnected)`, "true")

	})
}

func TestBrowserFunctional_BreadcrumbStationaryPointerDistinguishesSelection(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	task := &models.Task{ID: "hover-task", ProjectID: "hover-project", Title: "Current task", Category: models.CategoryBacklog}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks/sidebar" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if r.URL.Path == "/breadcrumb-selectors/tasks" {
			_ = components.BreadcrumbSelectorResults("Task", task.ID, []models.BreadcrumbSelectorItem{{ID: task.ID, Name: "Current task", URL: "/tasks/hover-task"}, {ID: "other", Name: "Other task", URL: "/tasks/other"}}, false, false, task.ProjectID).Render(r.Context(), w)
			return
		}
		if r.URL.Path == "/tasks/new" {
			project := models.Project{ID: "hover-project", Name: "Project"}
			_ = NewTaskContent(&project, nil, nil).Render(r.Context(), w)
			return
		}
		if r.URL.Path != "/tasks/hover-task" {
			return
		}
		_ = TaskDetailPage([]models.Project{{ID: task.ProjectID, Name: "Project"}}, task, nil, nil, nil, nil, nil, nil, "details", nil).Render(r.Context(), w)
	}))
	defer server.Close()
	// Native colors and focus styling differ in incognito windows.
	runDedicatedComposerFocusCDP(t, chrome, server.URL+"/tasks/hover-task", "breadcrumb-pointer", func(b *composerFocusCDP) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1500, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		// Stylesheets and the sidebar move the breadcrumb until the page finishes loading.
		b.waitFor("breadcrumb", `String(document.readyState==='complete' && !!document.querySelector('[data-breadcrumb-selector-button]'))`, "true")
		b.evaluate(`document.querySelector('[data-breadcrumb-selector-button]').focus(); 'focused'`)
		b.waitFor("breadcrumb trigger has no primary focus ring", `getComputedStyle(document.querySelector('[data-breadcrumb-selector-button]')).outlineStyle`, "none")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter"}, nil)
		b.waitFor("results", `String(document.querySelectorAll('[data-breadcrumb-selector-option]').length)`, "2")
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 10, "y": 10}, nil)
		b.waitFor("open breadcrumb trigger stays highlighted away from pointer", `String(document.querySelector('[data-breadcrumb-selector-button]').getAttribute('aria-expanded')==='true' && getComputedStyle(document.querySelector('[data-breadcrumb-selector-button]')).backgroundColor!=='rgba(0, 0, 0, 0)')`, "true")
		var point struct{ X, Y float64 }
		b.call("Runtime.evaluate", map[string]any{"expression": `window.hoverPoint=(function(){var r=document.querySelectorAll('[data-breadcrumb-selector-option]')[1].getBoundingClientRect();return {x:r.left+30,y:r.top+r.height/2}})()`}, nil)
		// Keep the pointer where the second result will appear, then reopen by keyboard.
		fmt.Sscan(b.evaluate(`String(hoverPoint.x)+' '+String(hoverPoint.y)`), &point.X, &point.Y)
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point.X, "y": point.Y}, nil)
		b.evaluate(`document.querySelector('[data-breadcrumb-selector-dialog]').close(); document.querySelector('[data-breadcrumb-selector-button]').focus(); 'closed'`)
		b.waitFor("closed breadcrumb trigger clears highlight", `String(document.querySelector('[data-breadcrumb-selector-button]').getAttribute('aria-expanded')==='false' && getComputedStyle(document.querySelector('[data-breadcrumb-selector-button]')).backgroundColor==='rgba(0, 0, 0, 0)')`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter"}, nil)
		b.waitFor("keyboard reopened", `String(document.querySelector('[data-breadcrumb-selector-dialog]').open)`, "true")
		b.waitFor("stationary pointer remains over second option", `String(document.querySelectorAll('[data-breadcrumb-selector-option]')[1].matches(':hover'))`, "true")
		// Selection remains visible while a different option is hovered.
		b.waitFor("distinct selection and hover under stationary pointer", `(function(){var options=document.querySelectorAll('[data-breadcrumb-selector-option]');var selected=options[0],hovered=options[1];var selectionColor=getComputedStyle(selected).backgroundColor,hoverColor=getComputedStyle(hovered).backgroundColor;return String(selected.getAttribute('aria-selected')==='true' && hovered.getAttribute('aria-selected')!=='true' && selectionColor!=='rgba(0, 0, 0, 0)' && hoverColor!=='rgba(0, 0, 0, 0)' && selectionColor!==hoverColor && document.querySelectorAll('[data-breadcrumb-selector-option][data-selector-active]').length===1)})()`, "true")
		fmt.Sscan(b.evaluate(`(function(){var r=document.querySelectorAll('[data-breadcrumb-selector-option]')[1].getBoundingClientRect();return (r.left+32)+' '+(r.top+r.height/2)})()`), &point.X, &point.Y)
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point.X, "y": point.Y}, nil)
		b.waitFor("pointer updates active item", `String(document.querySelectorAll('[data-breadcrumb-selector-option]')[1].hasAttribute('data-selector-active'))`, "true")
		// Click the trigger through the modal backdrop, then reopen at a different x.
		fmt.Sscan(b.evaluate(`(function(){var r=document.querySelector('[data-breadcrumb-selector-button]').getBoundingClientRect();window.savedMenuLeft=document.querySelector('[data-breadcrumb-selector-dialog]').getBoundingClientRect().left;return (r.left+3)+' '+(r.top+r.height/2)})()`), &point.X, &point.Y)
		clickTrigger := func(x float64) {
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": point.Y}, nil)
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": x, "y": point.Y, "button": "left", "clickCount": 1}, nil)
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": x, "y": point.Y, "button": "left", "clickCount": 1}, nil)
		}
		clickTrigger(point.X)
		b.waitFor("trigger click closes menu and retains hover", `String(!document.querySelector('[data-breadcrumb-selector-dialog]').open && document.querySelector('[data-breadcrumb-selector-button]').hasAttribute('data-pointer-over') && getComputedStyle(document.querySelector('[data-breadcrumb-selector-button]')).backgroundColor!=='rgba(0, 0, 0, 0)')`, "true")
		clickTrigger(point.X + 20)
		b.waitFor("menu anchor stays fixed across click positions", `String(document.querySelector('[data-breadcrumb-selector-dialog]').open && Math.abs(document.querySelector('[data-breadcrumb-selector-dialog]').getBoundingClientRect().left-window.savedMenuLeft)<1)`, "true")
		clickTrigger(point.X + 20)
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 10, "y": 10}, nil)
		b.waitFor("hover clears after leaving closed trigger", `String(!document.querySelector('[data-breadcrumb-selector-dialog]').open && !document.querySelector('[data-breadcrumb-selector-button]').hasAttribute('data-pointer-over') && getComputedStyle(document.querySelector('[data-breadcrumb-selector-button]')).backgroundColor==='rgba(0, 0, 0, 0)')`, "true")

		b.click("[data-breadcrumb-selector-button]")
		b.waitFor("create task action available", `String(document.querySelector('#task-resource-selector-dialog [data-searchable-selector-action]').getAttribute('href')==='/tasks/new?project_id=hover-project')`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "ArrowUp", "code": "ArrowUp"}, nil)
		b.waitFor("create task is keyboard reachable", `String(document.activeElement.hasAttribute('data-searchable-selector-action'))`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Enter", "code": "Enter"}, nil)
		b.waitFor("create opens task composer in current project", `String(location.pathname==='/tasks/new' && new URLSearchParams(location.search).get('project_id')==='hover-project' && !!document.querySelector('input[aria-label="Task title"]') && !document.querySelector('dialog[open]'))`, "true")

	})
}

// Deferred scripts execute with readyState=interactive before HTMX's
// DOMContentLoaded handler has bound the selector's search listener.
func TestBrowserFunctional_BreadcrumbOpensBeforeHTMXInitialization(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	selector := renderTerminalBrowserComponent(t, components.BreadcrumbSelector(models.BreadcrumbSelector{
		ID: "startup-selector", Kind: "Task", CurrentID: "one", CurrentName: "Current", SearchURL: "/results",
	}))
	page := `<!doctype html><html><head><script src="` + static.URL("vendor/htmx.min.js") + `"></script><script defer src="/open.js"></script></head><body>` + selector + `</body></html>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/tasks/sidebar" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = fmt.Fprint(w, page)
		case "/open.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = fmt.Fprint(w, `window.selectorOpenState=document.readyState;document.querySelector('[data-breadcrumb-selector-button]').click();`)
		case "/results":
			_ = components.BreadcrumbSelectorResults("Task", "one", []models.BreadcrumbSelectorItem{{ID: "one", Name: "Current", URL: "/tasks/one"}}, false, false, "project-1").Render(r.Context(), w)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL, "breadcrumb-startup", func(b *composerFocusCDP) {
		b.waitFor("opened before DOMContentLoaded", `String(window.selectorOpenState)`, "interactive")
		b.waitFor("initial search results", `String(document.querySelectorAll('[data-breadcrumb-selector-option]').length)`, "1")
	})
}

func composerNavigationServer(t *testing.T, merged, failAction *atomic.Bool) *httptest.Server {
	project := models.Project{ID: "action-project", Name: "Actions"}
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		if len(parts) < 2 || parts[0] != "tasks" || (parts[1] != "ready" && parts[1] != "merged" && parts[1] != "other") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		task := &models.Task{ID: parts[1], ProjectID: project.ID, Title: parts[1], Status: models.StatusCompleted, Category: models.CategoryCompleted, WorktreeBranch: "task/" + parts[1]}
		if task.ID == "merged" || merged.Load() {
			task.MergeStatus = models.MergeStatusMerged
		}
		var component templ.Component
		switch {
		case strings.HasSuffix(r.URL.Path, "/worktree/action-settings"):
			fmt.Fprint(w, `{"preferences":{"mode":"pr","repository":"repo","branch":"main"},"repositories":[{"url":"repo","name":"Repo"}],"local_branches":[]}`)
			return
		case strings.HasSuffix(r.URL.Path, "/activity"):
			component = components.TaskChangeActivity(task.ID)
		case strings.HasSuffix(r.URL.Path, "/workspace-controller"):
			component = TaskWorkspaceScript()
		case strings.HasSuffix(r.URL.Path, "/changes/summary"):
			fmt.Fprint(w, `{"files":2,"insertions":7,"deletions":3,"review_comments":1,"status":"completed"}`)
			return
		case strings.HasSuffix(r.URL.Path, "/changes"):
			if failAction.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			component = ComposerChangesAction(task, nil, true, false)
		case strings.HasSuffix(r.URL.Path, "/thread"):
			component = components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30)
		case len(parts) == 2:
			if r.Header.Get("HX-Request") == "true" {
				component = TaskDetailContent(task, nil, nil, nil, nil, nil, nil, "chat", nil)
			} else {
				component = TaskDetailPage([]models.Project{project}, task, nil, nil, nil, nil, nil, nil, "chat", nil)
			}
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err := component.Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}))
}

func TestBrowserFunctional_ComposerActionDropdowns(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var merged, failAction atomic.Bool
	server := composerNavigationServer(t, &merged, &failAction)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/ready", "composer-action-dropdowns", func(b *composerFocusCDP) {
		const toggle = "#composer-changes-action [data-changes-settings-toggle]"
		b.waitFor("settings ready", `String(!!document.querySelector('`+toggle+`:enabled'))`, "true")
		b.click(toggle)
		const openMenus = `JSON.stringify(Array.from(document.querySelectorAll('#composer-changes-split-settings:popover-open, #composer-changes-split-settings [data-changes-picker][aria-expanded="true"]'), el=>el.id))`
		b.click("#composer-changes-target-branch")
		// A background response with no content leaves the composer in place.
		b.evaluateAwait(`htmx.ajax('GET','/tasks/ready/no-content',{target:'#thread-content'}).then(()=>'done')`)
		b.waitFor("branch picker stays open", openMenus, `["composer-changes-split-settings","composer-changes-target-branch"]`)
		b.click("#composer-changes-target-repo")
		b.waitFor("switching fields keeps settings open", openMenus, `["composer-changes-split-settings","composer-changes-target-repo"]`)
		b.click("#composer-changes-target-repo")
		b.waitFor("only repository picker closes", openMenus, `["composer-changes-split-settings"]`)
	})
}

func TestBrowserFunctional_ComposerActionTaskNavigation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var merged, failAction atomic.Bool
	server := composerNavigationServer(t, &merged, &failAction)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/merged", "composer-action-navigation", func(b *composerFocusCDP) {
		b.waitFor("merged composer loaded", `String(!!document.getElementById('composer-changes-action') && document.getElementById('composer-changes-action')?.textContent.trim()==='')`, "true")
		b.evaluate(`(()=>{
			const original=window.fetch;
			window.holdSettings=()=>{window.gate=new Promise(resolve=>window.releaseSettings=resolve);};
			window.fetch=async (url,opts)=>{
				if(new URL(url,location.href).pathname.endsWith('/action-settings'))await window.gate;
				return original(url,opts);
			};
			window.action=()=>document.querySelector('#composer-changes-action [data-changes-primary]');
			holdSettings();return 'ok';
		})()`)
		failAction.Store(true)
		b.evaluate(`htmx.ajax('GET','/tasks/other/activity',{target:'#thread-content',swap:'innerHTML'}); 'swapped'`)
		b.waitFor("fragment failure stops shimmer", `String(document.querySelector('#composer-changes-action > button:disabled[aria-busy="false"]')?.textContent==='Action unavailable')`, "true")
		failAction.Store(false)
		// Fragment swaps must not preserve the previous task's activity just
		// because the inner control IDs match.
		b.evaluate(`htmx.ajax('GET','/tasks/ready/activity',{target:'#thread-content',swap:'innerHTML'}); 'swapped'`)
		b.waitFor("fragment uses new task action URL", `String(document.querySelector('#composer-changes-action [data-changes-split]')?.dataset.taskId==='ready')`, "true")
		b.evaluate(`htmx.ajax('GET','/tasks/merged/activity',{target:'#thread-content',swap:'innerHTML'}); 'swapped'`)
		b.waitFor("merged fragment cannot retain ready action", `String(document.querySelector('#task-change-activity')?.dataset.taskId==='merged' && document.getElementById('composer-changes-action')?.textContent.trim()==='')`, "true")
		// Await each navigation: a cached preview satisfies the waits before the
		// authoritative response replaces #main-content and any injected fixture.
		b.evaluateAwait(`window.openVibelyNavigate('/tasks/ready').then(() => 'navigated')`)
		b.waitFor("unmerged action belongs to destination", `String(document.querySelector('#composer-changes-action [data-changes-split]')?.dataset.taskId==='ready')`, "true")
		b.waitFor("unknown action uses model shimmer", `String(action()?.disabled && action().textContent.trim()==='' && getComputedStyle(action().parentElement,'::after').backgroundImage.includes('gradient'))`, "true")
		const chevronVisibility = `(()=>{
			const icon=document.querySelector('#composer-changes-action button:not([hidden]) + button svg');
			return icon?.getBoundingClientRect().width ? getComputedStyle(icon).visibility : 'missing';
		})()`
		b.waitFor("shimmer reserves space for hidden chevron", chevronVisibility, "hidden")
		b.waitFor("Git menu waits for options", `String(!!action().nextElementSibling.matches(':disabled[aria-busy="true"]'))`, "true")
		b.evaluate(`releaseSettings();'ok'`)
		b.waitFor("first label ready", `String(action()?.textContent==='Create PR'&&!action().disabled)`, "true")
		b.waitFor("loaded label shows chevron", chevronVisibility, "visible")
		b.evaluate(`holdSettings();window.previousAction=action();htmx.trigger(document.querySelector('#composer-changes-action'),'composer-actions-refresh');'ok'`)
		b.waitFor("same task keeps disabled label while refreshing", `String(action()!==previousAction && action()?.disabled && action().textContent==='Create PR' && action().getAttribute('aria-busy')==='true')`, "true")
		b.waitFor("cached action keeps chevron while disabled", chevronVisibility, "visible")
		b.evaluate(`releaseSettings();'ok'`)
		b.waitFor("refreshed label enabled", `String(action()?.disabled===false)`, "true")
		b.evaluate(`holdSettings();'ok'`)
		b.evaluateAwait(`window.openVibelyNavigate('/tasks/other').then(() => 'navigated')`)
		b.waitFor("other task has no cached action", `String(!!document.querySelector('[data-task-id="other"] [data-changes-primary]:disabled .composer-action-skeleton'))`, "true")
		b.evaluateAwait(`window.openVibelyNavigate('/tasks/merged').then(() => 'navigated')`)
		b.waitFor("merged action stays absent on navigation", `String(document.querySelector('#task-change-activity')?.dataset.taskId==='merged' && document.getElementById('composer-changes-action')?.textContent.trim()==='')`, "true")
		// Hold the fragment so the cached placeholder can be measured before replacement.
		b.evaluate(`window.holdAction=e=>{if(e.target.matches('[data-composer-changes-action]'))e.preventDefault()};document.addEventListener('htmx:beforeRequest',holdAction);'ok'`)
		b.evaluateAwait(`window.openVibelyNavigate('/tasks/ready').then(() => 'navigated')`)
		b.waitFor("cached label and disabled chevron before fragment", `String(document.querySelector('#composer-changes-action > button:disabled')?.textContent==='Create PR' && !!document.querySelector('#composer-changes-action > button:disabled svg'))`, "true")
		b.waitFor("cached label shows chevron immediately", chevronVisibility, "visible")
		b.evaluate(`(()=>{
			window.actionPositions=()=>{
				const host=document.querySelector('#composer-changes-action');
				const label=host.querySelector('button:not([hidden])');
				const range=document.createRange();range.selectNodeContents(label);
				return [range.getBoundingClientRect().left,label.nextElementSibling.querySelector('svg').getBoundingClientRect().left];
			};
			window.cachedPositions=actionPositions();
			document.removeEventListener('htmx:beforeRequest',holdAction);
			htmx.trigger(document.querySelector('#composer-changes-action'),'composer-actions-refresh');return 'ok';
		})()`)
		b.waitFor("ready again", `String(document.querySelector('#composer-changes-action [data-changes-split]')?.dataset.taskId==='ready')`, "true")
		b.waitFor("reopened task shows cached label", `String(action()?.disabled && action().textContent==='Create PR')`, "true")
		b.evaluate(`releaseSettings();'ok'`)
		b.waitFor("reopened task revalidated", `String(action()?.disabled===false)`, "true")
		b.waitFor("label and chevron stay aligned", `JSON.stringify(actionPositions())`, b.evaluate(`JSON.stringify(cachedPositions)`))
		merged.Store(true)
		// Restart the workspace controller around a retained composer, as on a
		// cached view visit. No HTMX load event is fired for the retained host.
		b.evaluate(`var holder=document.createElement('div');holder.id='controller-fixture';document.getElementById('task-detail-content').appendChild(holder);htmx.ajax('GET','/tasks/ready/workspace-controller',{target:holder,swap:'innerHTML'}); 'revisited'`)
		b.waitFor("preserved action revalidated on first summary", `String(document.getElementById('composer-changes-action')?.textContent.trim()==='')`, "true")
		merged.Store(false)
		b.evaluate(`htmx.ajax('GET','/tasks/ready/workspace-controller',{target:'#controller-fixture',swap:'innerHTML'}); 'revisited'`)
		b.waitFor("retained empty action appears when task is ready", `String(document.querySelector('#composer-changes-action [data-changes-split]')?.dataset.taskId==='ready')`, "true")
	})
}

func TestBrowserFunctional_ComposerEmptyActionNavigation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var merged, failAction atomic.Bool
	merged.Store(true)
	server := composerNavigationServer(t, &merged, &failAction)
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/ready", "composer-empty-action", func(b *composerFocusCDP) {
		const empty = `String(document.querySelector('#composer-changes-action')?.childElementCount===0)`
		b.waitFor("no action returned", empty, "true")
		b.evaluateAwait(`window.openVibelyNavigate('/tasks/other').then(()=>'ready')`)
		b.waitFor("other task also has no action", empty, "true")
		b.evaluate(`window.holdAction=e=>{if(e.target.matches('[data-composer-changes-action]'))e.preventDefault()};document.addEventListener('htmx:beforeRequest',holdAction);'ok'`)
		b.evaluateAwait(`window.openVibelyNavigate('/tasks/ready').then(()=>'ready')`)
		b.waitFor("cached diff visible", `String(document.querySelector('[data-task-change-activity][data-task-id="ready"]')?.hidden===false)`, "true")
		b.waitFor("no shimmer or chevron before refresh", `String(!Array.from(document.querySelectorAll('#composer-changes-action button')).some(b=>b.getClientRects().length))`, "true")
		failAction.Store(true)
		b.evaluate(`document.removeEventListener('htmx:beforeRequest',holdAction);htmx.trigger(document.querySelector('#composer-changes-action'),'composer-actions-refresh');'ok'`)
		b.waitFor("refresh failure remains visible", `String(!!document.querySelector('#composer-changes-action > button[aria-busy="false"]')?.getClientRects().length)`, "true")
		failAction.Store(false)
		merged.Store(false)
		b.evaluate(`htmx.trigger(document.querySelector('#composer-changes-action'),'composer-actions-refresh');'ok'`)
		b.waitFor("newly available action appears", `String(!!document.querySelector('#composer-changes-action [data-changes-primary]:enabled')?.getClientRects().length)`, "true")
	})
}

func TestBrowserFunctional_ComposerDiffSummaryNavigation(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	server := composerNavigationServer(t, new(atomic.Bool), new(atomic.Bool))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/ready", "composer-summary-navigation", func(b *composerFocusCDP) {
		b.evaluate(`(()=>{
			window.counts=()=>{
				const bar=document.querySelector('[data-task-change-activity]');
				if(!bar)return 'missing';
				if(bar.hidden)return 'hidden';
				return ['files','additions','deletions','comments'].map(key=>bar.querySelector('[data-change-'+key+']').textContent).join(' ');
			};
			const original=window.fetch;
			window.fetch=async (url,opts)=>{
				if(!window.summaryGate||!String(url).includes('/changes/summary'))return original(url,opts);
				const value=await window.summaryGate;
				return Response.json({...value,status:'completed'});
			};return 'ok';
		})()`)
		const saved = "2 files +7 −3 1 comment"
		b.waitFor("initial counts", `counts()`, saved)
		visit := func(id, expected string) {
			t.Helper()
			b.evaluate(`window.summaryGate=new Promise(resolve=>window.finishSummary=resolve);'ok'`)
			b.evaluateAwait(`window.openVibelyNavigate('/tasks/` + id + `').then(()=>'ready')`)
			b.waitFor("destination composer", `String(document.querySelector('[data-task-change-activity]')?.dataset.taskId)`, id)
			b.waitFor("counts before response", `counts()`, expected)
		}
		visit("other", "hidden")
		visit("ready", saved)
		b.evaluate(`finishSummary({files:3,insertions:10,deletions:2,review_comments:2});'ok'`)
		b.waitFor("updated counts", `counts()`, "3 files +10 −2 2 comments")
		visit("other", "hidden")
		visit("ready", "3 files +10 −2 2 comments")
		b.evaluate(`finishSummary({files:0,insertions:0,deletions:0,review_comments:0});'ok'`)
		b.waitFor("cleared counts", `counts()`, "hidden")
		visit("other", "hidden")
		visit("ready", "hidden")
	})
}

func TestBrowserFunctional_TaskWorkspaceLiveRefresh(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "live-project", Name: "Live"}
	started := time.Now().Add(2 * time.Minute) // Simulate a remote owner with a faster clock.
	var finished, followup, failNext, modelChanged atomic.Bool
	choices := []models.LLMConfig{{ID: "model-a", Name: "Model A"}, {ID: "model-b", Name: "Model B"}}
	var snapshots, connections, priority, startRequests atomic.Int32
	priority.Store(2)
	events := make(chan string, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		task := &models.Task{ID: "live-task", ProjectID: project.ID, Title: "Live task", Status: models.StatusRunning, Category: models.CategoryActive, Priority: int(priority.Load())}
		task.AgentID = &choices[0].ID
		metrics := models.TaskExecutionMetrics{LatestStartedAt: &started, MeasuredAt: started.Add(10 * time.Second)}
		if finished.Load() {
			task.Status = models.StatusCompleted
			metrics.LatestDurationMs = 42000
		}
		var c templ.Component
		switch r.URL.Path {
		case "/events/ws":
			connections.Add(1)
			serveBrowserLiveSnapshots(w, r, events, false, true, func(cmd map[string]any) any {
				if cmd["mode"] == "questions" {
					return map[string]any{"html": ""}
				}
				if cmd["task_id"] != task.ID || cmd["project_id"] != project.ID {
					t.Errorf("invalid scope %v", cmd)
				}
				var body bytes.Buffer
				current := *task
				if modelChanged.Load() {
					current.AgentID = &choices[1].ID
				}
				if finished.Load() {
					current.Status = models.StatusCompleted
				}
				if panel := workspacePanelSnapshot(cmd["mode"], &current); panel != nil {
					if err := panel.Render(r.Context(), &body); err != nil {
						t.Error(err)
					}
					return map[string]any{"html": body.String()}
				}
				var fragment templ.Component
				var runs []models.Execution
				if followup.Load() {
					startRequests.Add(1)
					current.Status = models.StatusRunning
					runs = []models.Execution{{ID: "followup", TaskID: task.ID, Status: models.ExecRunning, PromptSent: "follow up", IsFollowup: true, StartedAt: started}}
				}
				switch cmd["mode"] {
				case "thread":
					snapshots.Add(1)
					if failNext.Swap(false) {
						return nil
					}
					fragment = components.TaskThreadSocketView(&current, runs, nil, nil, nil, false, 30, map[string]bool{})
				case "execution", "revision":
					if cmd["exec_id"] != "followup" || len(runs) == 0 {
						t.Errorf("unexpected execution %v", cmd)
						return nil
					}
					state := map[string]any{
						"status": current.Status, "category": current.Category, "model": current.AgentID,
						"revision":       components.TaskThreadRevision(&current, runs),
						"pairs":          []string{components.ChatExecutionRevision(runs[0])},
						"expectedStatus": runs[0].Status, "outputHash": "cbf29ce484222325", // FNV-1a of empty output
					}
					if cmd["mode"] == "revision" {
						return map[string]any{"state": state}
					}
					// Keep the start in flight longer than the status-change debounce.
					time.Sleep(150 * time.Millisecond)
					if err := components.TaskExecutionStart(&current, runs, 0, false, nil).Render(r.Context(), &body); err != nil {
						t.Error(err)
					}
					return map[string]any{"html": body.String(), "state": state}
				case "composer":
					fragment = components.ChatComposerActionButtonOOB("task-thread-form-primary-action", "/tasks/live-task/cancel", true, "followup")
				case "queue":
					fragment = components.ChatComposerQueuedInputRowsForTask(nil, components.TaskQueuedSteerEndpoint, task.ID)
				default:
					t.Errorf("unexpected snapshot %v", cmd)
					return nil
				}
				if err := fragment.Render(r.Context(), &body); err != nil {
					t.Error(err)
				}
				return map[string]any{"html": body.String()}
			}, func(text string) bool { return text == "disconnect" })
			return
		case "/tasks/live-task":
			thread := components.TaskThreadView(task, nil, choices, nil, nil, nil, false, 30)
			c = TaskDetailPage([]models.Project{project}, task, nil, &metrics, nil, choices, nil, nil, "details", nil, thread)
		case "/tasks/live-task/changes/summary":
			fmt.Fprintf(w, `{"status":%q}`, task.Status)
			return
		default:
			if strings.HasPrefix(r.URL.Path, "/tasks/live-task/thread") || strings.HasPrefix(r.URL.Path, "/tasks/live-task/detail-") {
				t.Errorf("unexpected HTTP request %s", r.URL)
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := c.Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/live-task?tab=details&project_id=live-project", "live-refresh", func(b *composerFocusCDP) {
		b.waitFor("mounted task", `String(!!document.querySelector('[data-execution-elapsed-ms]') && !!window.reconcileTaskThreadState)`, "true")
		b.evaluate(`window.realNow=Date.now; Date.now=()=>window.realNow()-120000; window.initialTime=document.querySelector('[data-execution-elapsed-ms]').textContent; var draft=window.savedDraft=document.querySelector('#task-message-input');draft.value='retain me';draft.dispatchEvent(new Event('input',{bubbles:true}));'ready'`)
		assertQuiet := func() {
			q := snapshots.Load()
			time.Sleep(3400 * time.Millisecond)
			if snapshots.Load() != q {
				t.Fatalf("unexpected timer snapshots: %d -> %d", q, snapshots.Load())
			}
		}
		assertQuiet()
		b.waitFor("owner elapsed time advances despite browser clock skew", `String(parseInt(window.initialTime)>=10 && parseInt(document.querySelector('[data-execution-elapsed-ms]').textContent)>parseInt(window.initialTime))`, "true")
		b.evaluate(`document.querySelector('[data-detail-property="priority"]').click();'open'`)
		b.waitFor("property picker", `String(document.querySelector('#task-property-picker').matches(':popover-open'))`, "true")
		priority.Store(4)
		events <- `{"type":"task_state","scope":"live-project","sequence":1,"snapshot":true,"tasks":{"live-task":{"project_id":"live-project","priority":4,"model_id":"model-a","model":"Model A","title":"Live task","category":"active","status":"running","status_label":"Running"}}}`
		b.waitFor("received remote priority", `String(window.openVibelyTasks.tasks.get('live-task')?.priority)`, "4")
		time.Sleep(150 * time.Millisecond)
		if got := b.evaluate(`document.querySelector('[data-detail-property="priority"]').dataset.value`); got != "2" {
			t.Fatalf("picker was replaced during edit: %s", got)
		}
		b.evaluate(`document.querySelector('#task-property-picker').hidePopover();'close'`)
		b.waitFor("live priority", `document.querySelector('[data-detail-property="priority"]').dataset.value`, "4")
		// The preserved composer must submit the incoming model without replaying a local picker save.
		const submittedModel = `new FormData(document.querySelector('#task-thread-form')).get('agent_id')`
		b.waitFor("original model", submittedModel, "model-a")
		b.evaluate(`window.modelRequests=performance.getEntriesByType('resource').filter(r=>r.name.includes('/conversation/model-settings')).length; 'ready'`)
		modelChanged.Store(true)
		events <- `{"type":"task_state","scope":"live-project","sequence":2,"tasks":{"live-task":{"project_id":"live-project","priority":4,"model_id":"model-b","model":"Model B","title":"Live task","category":"active","status":"running","status_label":"Running"}}}`
		b.waitFor("model in conversation", `document.querySelector('#task-thread-view').dataset.taskAgent`, "model-b")
		b.waitFor("model in inspector", `document.querySelector('[data-detail-property="agent_id"]').dataset.value`, "model-b")
		b.waitFor("visible model", `document.querySelector('#task-thread-form-agent-select .chat-custom-select-label').textContent.trim()`, "Model B")
		b.waitFor("model submitted with draft", submittedModel, "model-b")
		b.waitFor("draft preserved on model change", `String(document.querySelector('#task-message-input')===window.savedDraft && window.savedDraft.value==='retain me')`, "true")
		if got := b.evaluate(`String(performance.getEntriesByType('resource').filter(r=>r.name.includes('/conversation/model-settings')).length-window.modelRequests)`); got != "0" {
			t.Fatalf("remote model change triggered %s settings requests", got)
		}
		events <- `{"type":"task_thread_input_queued","task_id":"live-task","project_id":"live-project","pending_input_id":"edited","message":"Original queue"}`
		b.waitFor("initial pending input", `String(document.querySelector('#pending-thread-inputs')?.textContent.includes('Original queue'))`, "true")
		events <- `{"type":"task_thread_input_edited","message":"Updated queue","task_id":"live-task","project_id":"live-project","pending_input_id":"edited"}`
		b.waitFor("edited pending input", `String(document.querySelector('#pending-thread-inputs')?.textContent.includes('Updated queue'))`, "true")
		// Hold the running button response until a newer thread snapshot renders Send.
		b.evaluate(`(() => {
            const live = window.openVibelyLive, request = live.taskSnapshot;
            live.taskSnapshot = async (...args) => {
                const result = await request(...args);
                if (args[1] === 'composer') {
                    live.taskSnapshot = request;
                    await new Promise(resolve => window.releaseStop = resolve);
                }
                return result;
            };
            window.refreshTaskComposerAction('live-task').then(() => window.stopHandled = true);
            return 'requested';
        })()`)
		b.waitFor("held Stop response", `typeof window.releaseStop`, "function")
		// Only the HTTP fallback defers a refresh during uploads. Restore socket
		// snapshots before removing the attachment so the resumed request can retry.
		b.evaluate(`window.uploadSession=document.getElementById('task-thread-form-session-id');
window.uploadSession.value='pending-upload';
window.savedSnapshot=window.taskThreadSnapshot;
window.taskThreadSnapshot=(view,mode,...args)=>mode==='thread'?null:window.savedSnapshot(view,mode,...args);'attached'`)
		before := snapshots.Load()
		finished.Store(true)
		events <- `{"type":"task_status_changed","task_id":"live-task","project_id":"live-project","status":"completed"}`
		events <- `{"type":"task_timing","task_id":"live-task","status":"completed","duration":42000,"duration_label":"42s","status_label":"Completed"}`
		b.waitFor("run enabled", `String(!!document.querySelector('#task-detail-actions [hx-post]') && !document.querySelector('#task-detail-actions [hx-post]').disabled)`, "true")
		b.waitFor("final duration", `String(document.querySelector('#task-detail-metrics').textContent.includes('42s'))`, "true")
		b.waitFor("refresh deferred for upload", `String(!!window.uploadSession._threadResume)`, "true")
		if snapshots.Load() != before {
			t.Error("thread refreshed during attachment upload")
		}
		failNext.Store(true)
		b.evaluate(`window.taskThreadSnapshot=window.savedSnapshot;window.uploadSession.value='';'removed'`)
		b.waitFor("completed thread", `document.querySelector('#task-thread-view').dataset.taskStatus`, "completed")
		if snapshots.Load() != before+2 || connections.Load() != 1 {
			t.Fatal("expected one failed snapshot and one retry on the same socket")
		}
		const composerRunning = `document.querySelector('#task-thread-form-primary-action')?.dataset.composerRunning`
		b.waitFor("completion restores Send", composerRunning, "false")
		b.evaluate(`window.releaseStop(); 'released'`)
		b.waitFor("delayed response handled", `String(window.stopHandled)`, "true")
		if got := b.evaluate(composerRunning); got != "false" {
			t.Fatalf("stale Stop response replaced Send after completion: running=%s", got)
		}
		before = snapshots.Load()
		events <- "disconnect"
		deadline := time.Now().Add(8 * time.Second)
		for time.Now().Before(deadline) && (connections.Load() < 2 || snapshots.Load() <= before) {
			time.Sleep(50 * time.Millisecond)
		}
		if connections.Load() < 2 || snapshots.Load() <= before {
			t.Fatal("no thread snapshot on socket reconnect")
		}
		b.waitFor("unsent draft", `String(document.querySelector('#task-message-input')===window.savedDraft && window.savedDraft.value==='retain me')`, "true")
		b.waitFor("composer stopped", `document.querySelector('#task-thread-form-primary-action')?.dataset.composerRunning`, "false")
		assertQuiet()
		// A reopened failure comes from the server, while a live failure uses an ID.
		var failure bytes.Buffer
		if err := components.TaskThreadStatusIndicator(&models.Task{Status: models.StatusFailed}, nil).Render(context.Background(), &failure); err != nil {
			t.Fatal(err)
		}
		const terminalCount = `String(document.querySelectorAll('#task-thread-messages [data-task-terminal-status], #task-thread-messages #task-thread-terminal-status').length)`
		b.evaluate(fmt.Sprintf(`document.querySelector('#task-thread-messages').insertAdjacentHTML('beforeend', %q); 'ready'`, failure.String()+`<div id="task-thread-terminal-status">Task failed</div>`))
		b.waitFor("both failure indicators mounted", terminalCount, "2")
		followup.Store(true)
		events <- `{"type":"task_status_changed","task_id":"live-task","project_id":"live-project","status":"running"}`
		events <- `{"type":"task_thread_execution_started","task_id":"live-task","project_id":"live-project","exec_id":"followup"}`
		events <- fmt.Sprintf(`{"type":"task_timing","task_id":"live-task","status":"running","status_label":"Running","started":%d,"elapsed_ms":26000}`, started.UnixMilli())
		b.waitFor("follow-up appears once", `String(document.querySelectorAll('#chat-execution-followup').length)`, "1")
		b.waitFor("composer started", `document.querySelector('#task-thread-form-primary-action')?.dataset.activeTurnId`, "followup")
		b.waitFor("new run and local clock", `String(document.querySelector('#task-detail-actions button').disabled && !!document.querySelector('[data-execution-elapsed-ms]'))`, "true")
		b.waitFor("socket elapsed ignores browser clock skew", `String(document.querySelector('[data-execution-elapsed-ms]').textContent.startsWith('26s'))`, "true")
		b.evaluate(`Date.now=window.realNow; 'restored'`)
		b.waitFor("clock correction does not jump elapsed time", `String(document.querySelector('[data-execution-elapsed-ms]').textContent==='27s')`, "true")
		if count := b.evaluate(terminalCount); count != "0" {
			t.Fatalf("follow-up left %s stale failure indicators", count)
		}
		b.waitFor("follow-up keeps draft", `document.querySelector('#task-message-input').value`, "retain me")
		b.waitFor("start updates conversation revision", `document.querySelector('#task-thread-view').dataset.taskStatus`, "running")
		events <- `{"type":"task_thread_input_applied","task_id":"live-task","project_id":"live-project","exec_id":"followup"}`
		time.Sleep(250 * time.Millisecond)
		if count := startRequests.Load(); count != 1 {
			t.Fatalf("expected one combined execution start request, got %d", count)
		}
		before = snapshots.Load()
		b.evaluate(`window.startRevision=document.querySelector('#task-thread-view').dataset.threadRevision;
            document.querySelector('#chat-execution-followup').removeAttribute('data-execution-revision');
            window.syncTaskThreadTranscriptRevision('followup').then(ok => window.checkedRevision=ok); 'checking'`)
		b.waitFor("compact check validates streamed output", `String(window.checkedRevision)`, "true")
		b.waitFor("start supplied correct revision", `String(window.startRevision === document.querySelector('#task-thread-view').dataset.threadRevision)`, "true")
		if snapshots.Load() != before {
			t.Fatal("revision check downloaded the conversation")
		}

	})
}

func TestBrowserFunctional_TaskThreadRepairsIncompleteOutput(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "repair-project", Name: "Repair"}
	task := models.Task{ID: "repair-task", ProjectID: project.ID, Title: "Repair", Status: models.StatusCompleted, Category: models.CategoryActive}
	runs := []models.Execution{
		{ID: "previous", TaskID: task.ID, PromptSent: "previous", Status: models.ExecCompleted, Output: "unchanged"},
		{ID: "latest", TaskID: task.ID, IsFollowup: true, PromptSent: "follow up", Status: models.ExecCompleted, Output: "partial and final output"},
	}
	hash := fnv.New64a()
	hash.Write([]byte(runs[1].Output))
	state := map[string]any{"status": task.Status, "category": task.Category, "revision": components.TaskThreadRevision(&task, runs), "pairs": []string{components.ChatExecutionRevision(runs[0]), components.ChatExecutionRevision(runs[1])}, "expectedStatus": runs[1].Status, "outputHash": fmt.Sprintf("%x", hash.Sum64())}
	var repairs atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/events/ws":
			serveBrowserLiveSnapshots(w, r, nil, false, true, func(cmd map[string]any) any {
				if cmd["mode"] == "questions" {
					return map[string]any{"html": ""}
				}
				if cmd["mode"] == "revision" {
					return map[string]any{"state": state}
				}
				if cmd["mode"] != "thread" {
					t.Errorf("unexpected request %v", cmd)
					return nil
				}
				repairs.Add(1)
				ids, _ := cmd["preserved"].(string)
				if ids != "previous" {
					t.Errorf("expected only previous to be preserved, got %q", ids)
				}
				preserved := map[string]bool{}
				for _, id := range strings.Split(ids, ",") {
					preserved[id] = true
				}
				var body bytes.Buffer
				if err := components.TaskThreadSocketView(&task, runs, nil, nil, nil, false, 30, preserved).Render(r.Context(), &body); err != nil {
					t.Error(err)
				}
				return map[string]any{"html": body.String()}
			})
		case "/tasks/repair-task":
			initial := task
			initial.Status = models.StatusRunning
			visible := append([]models.Execution(nil), runs...)
			visible[1].Status = models.ExecRunning
			visible[1].Output = "partial"
			thread := components.TaskThreadView(&initial, visible, nil, nil, nil, nil, false, 30)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			if err := TaskDetailPage([]models.Project{project}, &initial, nil, nil, nil, nil, nil, nil, "details", nil, thread).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/repair-task?project_id=repair-project", "repair-output", func(b *composerFocusCDP) {
		b.waitFor("active stream", `String(document.readyState==='complete' && openVibelyThreadController.hasStreams(document.getElementById('chat-execution-latest')))`, "true")
		b.waitFor("partial stream", `String(document.querySelector('#chat-execution-latest [data-raw-content]')?.dataset.rawContent)`, "partial")
		b.evaluate(`window.previousPair=document.getElementById('chat-execution-previous');
 document.getElementById('task-thread-form-session-id').value='pending-upload';
 window.draft=document.getElementById('task-message-input');draft.value='unsent';draft.dispatchEvent(new Event('input',{bubbles:true}));
 window.applyChatExecutionTerminalStatus(document.getElementById('chat-execution-latest'),'completed');
 window.syncTaskThreadTranscriptRevision('latest').then(ok=>window.matched=ok); 'checking'`)
		b.waitFor("detected incomplete output", `String(window.matched)`, "false")
		b.waitFor("only intact output can be preserved", `window.taskThreadPreservedExecutionIDs()`, "previous")
		b.waitFor("partial output remains while deferred", `String(document.querySelector('#chat-execution-latest [data-raw-content]')?.dataset.rawContent)`, "partial")
		b.evaluate(`document.getElementById('task-thread-form-session-id').value='';openVibelyThreadController.detachWithin(document.getElementById('chat-execution-latest'));'removed'`)
		b.waitFor("completed thread", `document.getElementById('task-thread-view').dataset.taskStatus`, "completed")
		b.waitFor("repaired visible output", `String(document.querySelector('#chat-execution-latest').textContent.includes('partial and final output'))`, "true")
		b.waitFor("unchanged message and draft", `String(previousPair===document.getElementById('chat-execution-previous') && draft===document.getElementById('task-message-input') && draft.value==='unsent')`, "true")
		b.waitFor("repaired row can be preserved again", `window.taskThreadPreservedExecutionIDs()`, "previous,latest")
		if repairs.Load() != 1 {
			t.Errorf("got %d recovery snapshots", repairs.Load())
		}
	})
}

func TestBrowserFunctional_TaskInspectorDeferredTagDuringPrioritySave(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "details-project", Name: "Details"}
	task := models.Task{ID: "details-task", ProjectID: project.ID, Title: "Task", Priority: 2, Status: models.StatusRunning, Category: models.CategoryActive}
	started := time.Now().Add(-10 * time.Second)
	events := make(chan string, 3)
	var saves atomic.Int32
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		var c templ.Component
		switch r.URL.Path {
		case "/events/ws":
			serveBrowserLiveSnapshots(w, r, events, false, true, nil)
			return
		case "/tasks/details-task":
			thread := components.TaskThreadView(&task, nil, nil, nil, nil, nil, false, 5)
			c = TaskDetailPage([]models.Project{project}, &task, nil, &models.TaskExecutionMetrics{LatestStartedAt: &started}, nil, nil, nil, nil, "details", nil, thread)
		case "/tasks/details-task/details/property":
			if saves.Add(1) == 1 {
				http.Error(w, "save failed", http.StatusInternalServerError)
				return
			}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(http.StatusOK)
			return
		default:
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if err := c.Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/details-task?project_id=details-project", "inspector-deferred", func(b *composerFocusCDP) {
		b.waitFor("mounted task", `String(!!window.taskWorkspace && !!document.querySelector('[data-detail-property="priority"]'))`, "true")
		open := func() {
			b.evaluate(`document.querySelector('[data-detail-property="priority"]').click();'open'`)
			b.waitFor("priority picker", `String(document.querySelector('#task-property-picker').matches(':popover-open'))`, "true")
		}
		const save = `document.querySelector('[data-options="priority"] [data-value="3"]').click();'sent'`
		const tag = `document.querySelector('[data-detail-property="tag"]').dataset.value`
		open()
		events <- `{"type":"task_state","scope":"details-project","sequence":1,"snapshot":true,"tasks":{"details-task":{"project_id":"details-project","priority":2,"tag":"Bug","tag_value":"bug","title":"Task","category":"active","status":"running","status_label":"In Progress"}}}`
		b.waitFor("remote tag received", `String(window.openVibelyTasks.tasks.get('details-task')?.tag)`, "Bug")
		b.evaluate(`window.saveErrors=[];window.showToast=message=>saveErrors.push(message);` + save)
		b.waitFor("save failed", `String(saveErrors.some(message=>message.includes('save failed')))`, "true")
		b.waitFor("rejected priority restored", `document.querySelector('[data-detail-property="priority"]').dataset.value`, "2")
		b.waitFor("deferred tag after failure", tag, "bug")
		// The execution can finish before the priority acknowledgment arrives.
		open()
		b.evaluate(save)
		deadline := time.Now().Add(3 * time.Second)
		for saves.Load() < 2 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		if saves.Load() != 2 {
			t.Fatal("second save did not start")
		}
		events <- `{"type":"task_state","scope":"details-project","sequence":2,"tasks":{"details-task":{"project_id":"details-project","priority":3,"tag":"Feature","tag_value":"feature","title":"Task","category":"completed","status":"completed","status_label":"Completed"}}}`
		b.waitFor("newer tag received", `String(window.openVibelyTasks.tasks.get('details-task')?.tag)`, "Feature")
		events <- `{"type":"task_timing","task_id":"details-task","status":"completed","duration":42000,"duration_label":"42s","status_label":"Completed"}`
		b.waitFor("completed before save returns", `document.querySelector('[data-time-value]').textContent`, "42s")
		b.evaluate(`window.savedInspector=document.querySelector('#task-detail-metrics'); 'ready'`)
		close(release)
		b.waitFor("newer tag after success", tag, "feature")
		b.waitFor("saved priority", `document.querySelector('[data-detail-property="priority"]').dataset.value`, "3")
		b.waitFor("completion survives acknowledgment", `String(window.savedInspector===document.querySelector('#task-detail-metrics') && window.savedInspector.dataset.taskStatus==='completed' && window.savedInspector.querySelector('[data-time-value]').textContent==='42s' && !document.querySelector('#task-property-picker').matches(':popover-open'))`, "true")
	})
}

func TestBrowserFunctional_TaskPanelHoverDivider(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "divider-project", Name: "Divider"}
	server := taskCatalogServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/tasks/new" || r.URL.Query().Has("agent_options") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.Header().Set("Content-Type", "text/html")
		ctx := layout.WithDesktopMode(r.Context(), true)
		if err := NewTask([]models.Project{project}, &project, nil, nil).Render(ctx, w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/new?tab=details", "task-panel-divider", func(b *composerFocusCDP) {
		b.waitFor("task panel ready", `String(document.readyState === 'complete' && document.getElementById('task-details-panel')?.offsetWidth > 0)`, "true")
		for _, theme := range []string{"dark", "light"} {
			b.evaluate(fmt.Sprintf(`window.applyOpenVibelyTheme(%q, false); 'ok'`, "openvibely-"+theme))
			b.waitFor("theme applied", `document.documentElement.dataset.theme`, theme)
			// Hover inside the panel, away from the resize handle.
			var point struct{ X, Y float64 }
			if err := json.Unmarshal([]byte(b.evaluate(`JSON.stringify((() => {
				const r = document.getElementById('task-details-panel').getBoundingClientRect();
				return {X:r.left+r.width/2, Y:r.top+r.height/2};
			})())`)), &point); err != nil {
				t.Fatal(err)
			}
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point.X, "y": point.Y}, nil)
			b.waitFor("task panel hover reveals divider "+theme, `(() => {
				const panel = document.getElementById('task-details-panel');
				const line = getComputedStyle(panel, '::before');
				return String(panel.matches(':hover') && line.borderLeftWidth === '1px' && line.borderLeftColor !== getComputedStyle(panel).backgroundColor);
			})()`, "true")
		}
	})
}

func TestBrowserFunctional_EmptyTaskDetails(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	task := &models.Task{ID: "empty", ProjectID: "project", Title: "Backlog task", Prompt: "Saved prompt", Status: models.StatusPending, Category: models.CategoryBacklog}
	var runs atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/tasks/empty":
			thread := components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30)
			if err := TaskDetailPage(nil, task, nil, nil, nil, nil, nil, nil, "chat", nil, thread).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		case "/tasks/empty/run":
			runs.Add(1)
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/tasks/empty?project_id=project", "empty-task", func(b *composerFocusCDP) {
		b.waitFor("collapsed details", `String(document.readyState==='complete' && document.querySelector('#task-details-panel')?.hidden)`, "true")
		b.evaluate(`if(!document.querySelector('.sidebar-aside.sidebar-collapsed')) document.getElementById('sidebar-collapse-btn').click(); 'collapse'`)
		b.waitFor("collapsed sidebar", `String(!!document.querySelector('.sidebar-aside.sidebar-collapsed'))`, "true")
		b.evaluate(`document.querySelector('[data-chat-empty-state] button').focus(); 'focus'`)
		for _, event := range []string{"keyDown", "keyUp"} {
			b.call("Input.dispatchKeyEvent", map[string]any{"type": event, "key": "Enter", "code": "Enter", "text": "\r", "windowsVirtualKeyCode": 13}, nil)
		}
		b.waitFor("Details tab focused", `String(document.activeElement.dataset.tab)`, "details")
		b.click(`[data-detail-editor="prompt"]`)
		b.waitFor("saved prompt visible", `document.querySelector('#task-detail-text-editor[open] ov-editor')?.value || ''`, task.Prompt)
		b.pressMenuKey("Escape", 27)
		b.waitFor("prompt closed", `String(document.querySelector('#task-detail-text-editor').open)`, "false")
		b.waitFor("visible Run label", `document.querySelector('#task-detail-actions button:enabled').innerText.trim()`, "Run")
		if runs.Load() != 0 {
			t.Fatal("opening Details ran the task")
		}
		b.evaluate(`document.querySelector('#task-detail-actions button').focus(); 'focus'`)
		b.pressMenuKey(" ", 32)
		b.waitFor("run request", `String(performance.getEntriesByType('resource').some(e=>e.name.includes('/tasks/empty/run')))`, "true")
		if runs.Load() != 1 {
			t.Fatalf("got %d runs", runs.Load())
		}
	})
}
