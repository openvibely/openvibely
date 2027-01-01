package pages

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/automationfixture"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_AutomationNodeSidePanel(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "panel-project", Name: "Panel"}
	candidate := models.AutomationDraftCandidate{SchemaVersion: 1, Name: "Panel automation", AutomationType: "custom", AdapterKey: "custom",
		Nodes: []models.AutomationDraftNode{
			{Key: "first", Name: "Review", Type: models.AutomationNodeTrigger, Role: "fixed_schedule", Config: map[string]any{"prompt": "Review the code", "priority": 2, "category": "scheduled", "run_at": "09:00", "repeat_type": "daily", "repeat_interval": 1, "enabled": true, "clear_context_on_start": true}, Position: &models.AutomationDraftPoint{X: 0, Y: 0}},
			{Key: "second", Name: "Implement", Type: models.AutomationNodeAgentTask, Role: "task", Config: map[string]any{"prompt": "Implement the change", "priority": 2, "category": "backlog"}, Position: &models.AutomationDraftPoint{X: 260, Y: 0}},
		}, Edges: []models.AutomationDraftEdge{{Key: "handoff", From: "first", To: "second"}},
	}
	saved := make(chan models.AutomationDraftCandidate, 1)
	var rejectNextSave atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path == "/automations/yaml/parse" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"valid":true}`)
			return
		}
		if r.URL.Path == "/tasks/sidebar" || r.URL.Path == "/ui/preferences" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if r.URL.Path == "/preview" {
			config, _ := json.Marshal(candidate.Nodes[0].Config)
			graph := models.AutomationLiveGraph{Automation: models.Automation{ID: "panel-live", Name: candidate.Name}, Nodes: []models.AutomationLiveNode{{AutomationNode: models.AutomationNode{ID: "live-first", NodeKey: "first", Name: "Review", NodeType: models.AutomationNodeAgentTask, ConfigJSON: string(config)}, DisplayState: "idle"}}}
			graph.ScheduleBaseline = map[string]models.AutomationScheduleBaseline{"first": {NextRun: "2026-12-22T19:28", RepeatType: models.RepeatDaily, RepeatInterval: 2}}
			if r.URL.Query().Has("finished") {
				graph.ScheduleBaseline["first"] = models.AutomationScheduleBaseline{RunAt: "2020-01-02T09:00", RepeatType: models.RepeatOnce, RepeatInterval: 1}
			}
			if r.Header.Get("HX-Request") == "true" {
				if err := AutomationLiveContent(graph, project.ID, false).Render(r.Context(), w); err != nil {
					t.Error(err)
				}
			} else if err := AutomationLive([]models.Project{project}, project.ID, graph, false).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Path != "/edit" && r.URL.Path != "/automations/builder" {
			http.NotFound(w, r)
			return
		}
		current := candidate
		if r.URL.Query().Get("linked") == "true" {
			current.Nodes = append([]models.AutomationDraftNode(nil), candidate.Nodes...)
			current.Nodes[0].Config = map[string]any{"prompt": "Review the code", "priority": 2, "category": "scheduled", "run_at": "2020-01-02T09:00", "repeat_type": "hours", "repeat_interval": 3, "enabled": true, "clear_context_on_start": false}
			current.ScheduleBaseline = map[string]models.AutomationScheduleBaseline{"first": {RunAt: "2020-01-02T09:00", NextRun: "2040-04-05T12:00", NextRunExact: time.Date(2040, 4, 5, 12, 0, 50, 0, time.Local).Format(time.RFC3339Nano), RepeatType: models.RepeatHours, RepeatInterval: 3}}
		}
		page := models.AutomationBuilderPage{Source: "blank"}
		if r.Method == http.MethodPost {
			var err error
			current, err = service.DecodeAutomationDraftYAML([]byte(r.FormValue("automation_yaml")))
			if err != nil {
				http.Error(w, err.Error(), 400)
				return
			}
			if r.FormValue("save_changes") == "true" {
				if rejectNextSave.Swap(false) {
					page.SelectedNodeKey = r.FormValue("selected_node")
					page.Error = "Validation rejected this save"
				} else {
					saved <- current
					w.WriteHeader(http.StatusNoContent)
					return
				}
			}
			if r.FormValue("builder_action") == "create_node" {
				current.Nodes = append(current.Nodes, models.AutomationDraftNode{Key: "new_task", Name: r.FormValue("node_name"), Type: models.AutomationNodeAgentTask, Role: "task", Config: map[string]any{"prompt": "New prompt", "category": "backlog", "priority": 2}, Position: &models.AutomationDraftPoint{X: 520, Y: 0}})
				page.SelectedNodeKey = "new_task"
				page.FocusNode = true
			}
		}
		page.Result.Candidate = current
		page.YAML, _ = service.EncodeAutomationDraftYAML(current)
		if r.Header.Get("HX-Request") == "true" {
			if err := AutomationBuilderContent(page, project.ID).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
		} else {
			if err := AutomationBuilder([]models.Project{project}, project.ID, page).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/edit?project_id="+project.ID, "automation-node-panel", func(b *composerFocusCDP) {
		// htmx binds forms on DOMContentLoaded; earlier Graph clicks fall back to a native navigating POST.
		b.waitFor("builder ready", `String(document.readyState==='complete'&&typeof document.getElementById('automation-builder')?.hasUnsavedAutomationChanges==='function')`, "true")
		zone := b.evaluate(`Intl.DateTimeFormat().resolvedOptions().timeZone`)
		b.click("[data-automation-builder-save]")
		select {
		case draft := <-saved:
			if got := draft.Nodes[0].Config["timezone"]; got != zone {
				t.Fatalf("saving without opening the schedule editor sent timezone %v, want %q", got, zone)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("initial Save request did not reach server")
		}
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1500, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("footer layout", `String((function(){var f=document.querySelector('[data-automation-footer]').getBoundingClientRect(),add=document.querySelector('[data-automation-add-node-open]').getBoundingClientRect(),zoom=document.querySelector('[data-automation-graph-tool]').getBoundingClientRect(),save=document.querySelector('[data-automation-builder-save]').getBoundingClientRect();return Math.abs((add.left+add.right)/2-(f.left+f.right)/2)<2&&zoom.right<add.left&&save.left>add.right&&Math.abs((zoom.top+zoom.bottom)/2-(save.top+save.bottom)/2)<2&&!document.querySelector('[data-automation-builder-toolbar]');})())`, "true")

		b.evaluate(`window.auditSidebarCollapsed=document.documentElement.classList.contains('task-list-collapsed');document.documentElement.classList.add('task-list-collapsed');'ok'`)
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 375, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("narrow footer controls do not overlap", `String((function(){var add=document.querySelector('[data-automation-add-node-open]').getBoundingClientRect(),zoom=document.querySelector('[data-automation-graph-tool]').getBoundingClientRect(),save=document.querySelector('[data-automation-builder-save]').getBoundingClientRect();return add.bottom<=zoom.top&&add.bottom<=save.top&&zoom.right<save.left&&save.right<=375;})())`, "true")
		b.evaluate(`if(!window.auditSidebarCollapsed)document.documentElement.classList.remove('task-list-collapsed');'ok'`)
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1500, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.evaluate(`document.querySelector('[data-automation-view-yaml]').click();var y=document.querySelector('[data-automation-yaml-editor]');window.originalTestYAML=y.value;y.value=y.value.replace('Review the code','YAML-only prompt');y.dispatchEvent(new Event('input',{bubbles:true}));document.querySelector('#automation-details-opener').click();document.querySelector('[data-automation-name]').dispatchEvent(new Event('input',{bubbles:true}));'ok'`)
		b.waitFor("YAML draft protected from graph controls", `String(document.querySelector('#automation-details-opener').disabled&&document.querySelector('[data-automation-name]').readOnly&&document.getElementById('automation-node-panel').hidden&&document.querySelector('[data-automation-yaml-editor]').value.includes('YAML-only prompt'))`, "true")
		b.evaluate(`var y=document.querySelector('[data-automation-yaml-editor]');y.value=window.originalTestYAML;y.dispatchEvent(new Event('input',{bubbles:true}));document.querySelector('[data-automation-view-graph]').click();'ok'`)
		b.waitFor("graph editing restored", `String(!document.querySelector('#automation-details-opener').disabled&&!document.querySelector('[data-automation-name]').readOnly&&document.querySelector('[data-automation-yaml-panel]').hidden)`, "true")

		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 800, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.evaluate(`var bar=document.createElement('div');bar.id='desktop-project-titlebar';bar.dataset.testTitlebar='';document.body.prepend(bar);document.querySelector('[data-node-key="first"]').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true}));'ok'`)
		b.waitFor("narrow docked canvas footer", `String((function(){var add=document.querySelector('[data-automation-add-node-open]').getBoundingClientRect(),zoom=document.querySelector('[data-automation-graph-tool]').getBoundingClientRect(),save=document.querySelector('[data-automation-builder-save]').getBoundingClientRect(),footer=document.querySelector('[data-automation-footer]').getBoundingClientRect();return document.getElementById('automation-node-panel').dataset.overlay==='false'&&footer.width<400&&add.bottom<=zoom.top&&zoom.right<save.left&&save.right<=footer.right;})())`, "true")
		b.evaluate(`document.querySelector('#automation-details-opener').click();document.querySelector('[data-test-titlebar]').remove();'ok'`)
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1500, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)

		b.waitFor("initially closed", `String(document.getElementById('automation-node-panel').hidden)`, "true")
		b.evaluate(`document.querySelector('[data-node-key="first"]').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));'opened'`)
		b.waitFor("first node docked", `String(!document.getElementById('automation-node-panel').hidden && document.getElementById('automation-node-panel').dataset.overlay==='false' && !document.querySelector('[data-automation-node-detail="first"]').hidden && document.querySelector('[data-automation-node-detail="second"]').hidden)`, "true")
		b.waitFor("task-matching tab to heading spacing", `String(Math.round(document.querySelector('[data-automation-node-detail="first"] [data-inspector-type-heading]').getBoundingClientRect().top-document.querySelector('#automation-node-panel [role="tablist"]').getBoundingClientRect().bottom))`, "28")
		b.waitFor("graph alongside panel", `String(document.querySelector('[data-automation-graph-panel]').getBoundingClientRect().right <= document.getElementById('automation-node-panel').getBoundingClientRect().left)`, "true")
		b.waitFor("selection alone is not dirty", `String(document.getElementById('automation-builder').hasUnsavedAutomationChanges())`, "false")
		b.click("#automation-details-opener")
		b.waitFor("toggle collapses inspector", `String(document.getElementById('automation-node-panel').hidden && document.getElementById('automation-details-opener').getAttribute('aria-expanded')==='false')`, "true")
		b.click("#automation-details-opener")
		b.waitFor("toggle restores last node", `String(!document.getElementById('automation-node-panel').hidden && !document.querySelector('[data-automation-node-detail="first"]').hidden && document.getElementById('automation-details-opener').getAttribute('aria-expanded')==='true')`, "true")
		b.click(`[data-automation-node-detail="first"] [data-inspector-text="prompt"]`)
		b.evaluate(`var editor=document.querySelector('[data-inspector-editor-field="prompt"]');editor.value='Discard this prompt';editor.dispatchEvent(new Event('input',{bubbles:true}));'typed'`)
		b.click(`[data-inspector-cancel]`)
		b.waitFor("cancel leaves draft pristine", `String(!document.getElementById('automation-builder').hasUnsavedAutomationChanges() && document.querySelector('[name="node_first_prompt"]').value==='Review the code')`, "true")
		b.click(`[data-automation-node-detail="first"] [data-inspector-text="prompt"]`)
		b.evaluate(`document.querySelector('[data-inspector-editor-field="prompt"]').value='Preserve this edited prompt';'typed'`)
		b.click(`[data-inspector-editor-form] button[type="submit"]`)
		b.waitFor("prompt applied to draft", `document.querySelector('[name="node_first_prompt"]').value`, "Preserve this edited prompt")
		b.click(`[data-automation-node-detail="first"] [data-inspector-property="priority"]`)
		b.evaluate(`var search=document.querySelector('#automation-property-picker input');search.value='Urgent';search.dispatchEvent(new Event('input',{bubbles:true}));search.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));'chosen'`)
		b.waitFor("searchable picker updates priority", `document.querySelector('[name="node_first_priority"]').value`, "4")
		b.click(`#automation-inspector-tab-schedule`)
		b.waitFor("schedule summary replaces inline form", `String(document.querySelector('[data-automation-node-detail="first"] [data-summary-title]').textContent==='Every day' && document.querySelector('[name="node_first_run_at"]').getClientRects().length===0)`, "true")
		b.waitFor("clock-only start time", `document.querySelector('[data-automation-node-detail="first"] [data-summary-timing]').textContent`, "Starts: 9:00 AM")
		b.waitFor("single-digit hour matches padded time", `(() => {
			const card = document.querySelector('[data-automation-node-detail="first"] [data-inspector-schedule]').cloneNode(true);
			window.renderScheduleSummary(card, 'daily', 1, '9:00', '', false);
			return card.querySelector('[data-summary-timing]').textContent;
		})()`, "Starts: 9:00 AM")
		b.call("Emulation.setTimezoneOverride", map[string]any{"timezoneId": "America/New_York"}, nil)
		b.evaluate(`window.realNow=Date.now;Date.now=()=>Date.parse('2040-01-02T15:00:00Z');document.querySelector('[name=node_first_timezone]').value='America/Los_Angeles';'ready'`)
		b.click(`[data-automation-node-detail="first"] [data-inspector-schedule-open]`)
		b.waitFor("9 AM is still upcoming in Los Angeles", `document.querySelector('#automation-schedule-editor [name=run_at]').value`, "2040-01-02T09:00")
		b.evaluate(`var zoneField=document.querySelector('#automation-schedule-editor [name=timezone]');zoneField.value='America/New_York';zoneField.dispatchEvent(new Event('change',{bubbles:true}));'changed'`)
		b.waitFor("9 AM has passed in New York", `document.querySelector('#automation-schedule-editor [name=run_at]').value`, "2040-01-03T09:00")
		b.evaluate(`Date.now=()=>Date.parse('2040-01-03T02:00:00Z');zoneField.value='Asia/Tokyo';zoneField.dispatchEvent(new Event('change',{bubbles:true}));'changed'`)
		b.waitFor("Tokyo has already passed 9 AM on the next calendar day", `document.querySelector('#automation-schedule-editor [name=run_at]').value`, "2040-01-04T09:00")
		b.evaluate(`document.querySelector('#automation-schedule-editor [name=run_at]').value='2040-01-08T09:00';zoneField.value='America/Los_Angeles';zoneField.dispatchEvent(new Event('change',{bubbles:true}));'changed'`)
		b.waitFor("explicit date survives a timezone change", `document.querySelector('#automation-schedule-editor [name=run_at]').value`, "2040-01-08T09:00")
		b.click(`[data-schedule-cancel]`)
		b.evaluate(`Date.now=window.realNow;document.querySelector('[name=node_first_timezone]').value=` + fmt.Sprintf("%q", zone) + `; 'reset'`)
		b.call("Emulation.setTimezoneOverride", map[string]any{"timezoneId": ""}, nil)
		b.click(`[data-automation-node-detail="first"] [data-inspector-schedule-open]`)
		b.waitFor("legacy time opens in shared date picker", `String(document.querySelector('[data-schedule-editor][open] [data-run-at-picker]').value.endsWith('09:00 AM') && !!document.querySelector('[data-schedule-editor] option[value=seconds]'))`, "true")
		b.click(`[data-schedule-editor] [data-run-at-picker]`)
		b.waitFor("calendar opens in Schedule node", `String(document.querySelector('#automation-schedule-editor .schedule-datetime-popup').matches(':popover-open'))`, "true")
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape"}, nil)
		b.waitFor("escaping calendar leaves schedule open", `String(document.querySelector('#automation-schedule-editor').open && !document.querySelector('#automation-schedule-editor .schedule-datetime-popup').matches(':popover-open'))`, "true")
		b.evaluate(`var repeat=document.querySelector('[data-schedule-editor] [name="repeat_type"]');repeat.value='once';repeat.dispatchEvent(new Event('change',{bubbles:true}));'changed'`)
		b.waitFor("once hides interval", `String(document.querySelector('[data-schedule-editor] [name="repeat_interval"]').disabled)`, "true")
		b.click(`[data-schedule-cancel]`)
		b.waitFor("schedule cancellation preserves draft", `document.querySelector('[name="node_first_repeat_type"]').value`, "daily")
		b.click(`[data-automation-node-detail="first"] [data-inspector-schedule-open]`)
		b.click(`[data-schedule-save]`)
		b.waitFor("unchanged Apply preserves clock-only value", `document.querySelector('[name="node_first_run_at"]').value`, "09:00")
		b.click(`[data-automation-node-detail="first"] [data-inspector-schedule-open]`)
		b.evaluate(`document.querySelector('[data-schedule-editor] [name="timezone"]').value='Asia/Tokyo';'selected'`)
		b.evaluate(`document.querySelector('[data-schedule-editor] [name="run_at"]').value='2040-03-04T10:30';window.refreshScheduleDateTimes(document.querySelector('#automation-schedule-editor'));document.querySelector('[data-schedule-editor] input[type=checkbox]').checked=false;'edited'`)
		b.click(`[data-schedule-save]`)
		b.waitFor("schedule draft updated", `String(document.querySelector('[name="node_first_run_at"]').value==='2040-03-04T10:30' && !document.querySelector('[name="node_first_clear_context_on_start"]').checked)`, "true")
		b.waitFor("Starts: Mar 4, 2040 at 10:30 AM", `document.querySelector('[data-automation-node-detail="first"] [data-summary-timing]').textContent`, "Starts: Mar 4, 2040 at 10:30 AM")

		b.click(`[data-node-key="second"] rect`)
		b.waitFor("task falls back to Details", `String(document.querySelector('#automation-inspector-tab-schedule').hidden && document.querySelector('#automation-inspector-tab-details').getAttribute('aria-selected')==='true')`, "true")
		b.click("#automation-inspector-tab-connections")
		b.click(`[data-automation-edge-detail="handoff"] [data-inspector-property="label"]`)
		b.evaluate(`document.querySelector('[data-inspector-editor-field="label"]').value='Reviewed';'edited'`)
		b.click(`[data-inspector-editor-form] button[type="submit"]`)
		b.waitFor("connection row reflects applied label", `document.querySelector('[data-automation-edge-detail="handoff"] [data-property-label]').textContent`, "Reviewed")
		b.click(`[data-inspector-connection-group] [data-inspector-open-node]`)

		b.waitFor("connections tab retained across nodes", `document.querySelector('#automation-inspector-tab-connections').getAttribute('aria-selected')`, "true")
		b.evaluate(`document.querySelector('[data-node-key="second"]').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));'selected'`)
		b.click("#automation-inspector-tab-details")
		b.waitFor("switch selected node", `String(!document.querySelector('[data-automation-node-detail="second"]').hidden && document.querySelector('[data-automation-node-detail="first"]').hidden)`, "true")
		b.evaluate(`window.failedRequestDone=false;htmx.ajax('GET','/missing',{target:'#automation-builder'}).catch(function(){}).finally(function(){window.failedRequestDone=true;});'requested'`)
		b.waitFor("failed request completed", `String(window.failedRequestDone)`, "true")
		b.click("#automation-node-divider")
		b.evaluate(`document.getElementById('automation-node-divider').dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowLeft',bubbles:true,cancelable:true}));'resized'`)
		b.waitFor("shared keyboard resize", `localStorage.getItem('automation-inspector-width')`, "440")
		b.evaluate(`document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true,cancelable:true}));'closed'`)
		b.waitFor("focus returned", `document.activeElement.dataset.nodeKey`, "second")
		b.click(`[data-node-key="second"] rect`)
		rejectNextSave.Store(true)
		b.evaluate(`window.previousBuilder=document.getElementById('automation-builder');window.validationSettled=false;document.addEventListener('htmx:afterSettle',function(){window.validationSettled=true;},{once:true});'remembered'`)
		b.click("[data-automation-builder-save]")
		b.waitFor("validation rerender restores selected panel", `String(document.getElementById('automation-builder') !== window.previousBuilder && document.getElementById('automation-builder').dataset.selectedNode==='second' && !document.getElementById('automation-node-panel').hidden)`, "true")
		b.waitFor("validation rerender preserves edits", `document.querySelector('[name="node_first_prompt"]').value`, "Preserve this edited prompt")
		b.waitFor("settled response keeps header outside inspector", `String(window.validationSettled && document.getElementById('automation-details-opener').getBoundingClientRect().right <= document.getElementById('automation-node-panel').getBoundingClientRect().left)`, "true")
		b.click("[data-automation-node-close]")
		b.click("[data-automation-builder-actions] > button")
		b.evaluate(`var reference=document.createElement('div');reference.id='menu-color-reference';reference.className='ov-menu';reference.style.cssText='position:fixed;left:-1000px';reference.innerHTML='<a data-breadcrumb-selector-option aria-selected="true">Selected</a><a data-breadcrumb-selector-option data-selector-active>Hover</a>';document.body.appendChild(reference);'ready'`)
		var menuPoint struct{ X, Y float64 }
		fmt.Sscan(b.evaluate(`(function(){var r=document.querySelector('[data-automation-view-yaml]').getBoundingClientRect();return (r.left+r.width/2)+' '+(r.top+r.height/2)})()`), &menuPoint.X, &menuPoint.Y)
		b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": menuPoint.X, "y": menuPoint.Y}, nil)
		b.waitFor("view menu matches breadcrumb selection and hover colors", `String(getComputedStyle(document.querySelector('[data-automation-view-graph]')).backgroundColor===getComputedStyle(document.querySelector('#menu-color-reference [aria-selected]')).backgroundColor && getComputedStyle(document.querySelector('[data-automation-view-yaml]')).backgroundColor===getComputedStyle(document.querySelector('#menu-color-reference [data-selector-active]')).backgroundColor)`, "true")
		b.evaluate(`document.getElementById('menu-color-reference').remove();'removed'`)
		b.click("[data-automation-view-yaml]")
		b.waitFor("view choice closes kebab", `String(document.querySelector("[data-automation-builder-actions]").hasAttribute("data-menu-dismissed"))`, "true")
		b.waitFor("YAML retains save and hides graph tools", `String(document.querySelector('[data-automation-graph-tool]').hidden&&document.querySelector('[data-automation-node-tool]').hidden&&document.querySelector('[data-automation-builder-save]').getBoundingClientRect().width>0)`, "true")
		b.click("[data-automation-builder-actions] > button")
		b.click("[data-automation-view-graph]")
		// A YAML preview can replace the builder before the graph tools return.
		b.waitFor("graph tools restored after YAML preview", `String((() => {
			const button = document.querySelector('[data-automation-add-node-open]');
			const rect = button?.getBoundingClientRect();
			return rect?.width > 0 && rect.height > 0 && !document.querySelector('.htmx-swapping, .htmx-settling');
		})())`, "true")
		b.click("[data-automation-add-node-open]")
		b.evaluate(`document.querySelector('[name="node_kind"]').value='task';document.querySelector('[name="node_name"]').value='Validate work';'named'`)
		b.click("[data-automation-create-node]")
		b.waitFor("new node panel auto opens", `String(!document.getElementById('automation-node-panel').hidden && document.getElementById('automation-builder').dataset.selectedNode==='new_task')`, "true")
		b.waitFor("new node focuses panel without repeating name dialog", `String(document.activeElement.getAttribute('role')==='tab' && !document.getElementById('automation-property-editor').open && document.querySelector('[name="node_new_task_name"]').value==='Validate work')`, "true")
		b.waitFor("edits survive add node", `document.querySelector('[name="node_first_prompt"]').value`, "Preserve this edited prompt")
		b.click("[data-automation-node-close]")
		b.click("[data-automation-builder-save]")
		select {
		case result := <-saved:
			if got := result.Nodes[0].Config["timezone"]; got != "Asia/Tokyo" {
				t.Fatalf("draft reload lost explicitly selected timezone: %v", got)
			}
			if len(result.Nodes) != 3 || result.Nodes[0].Config["prompt"] != "Preserve this edited prompt" || fmt.Sprint(result.Nodes[0].Config["priority"]) != "4" || result.Nodes[0].Config["run_at"] != "2040-03-04T10:30" || result.Nodes[0].Config["clear_context_on_start"] != false || result.Edges[0].Label != "Reviewed" {
				t.Fatalf("save lost edits: %#v", result)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Save request did not reach server")
		}
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 520, "height": 800, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.evaluate(`document.querySelector('[data-node-key="second"]').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));'opened'`)
		b.waitFor("mobile overlay", `String(document.getElementById('automation-node-panel').dataset.overlay==='true' && document.querySelector('[data-automation-graph-panel]').inert)`, "true")
		b.click(`[data-automation-node-detail="second"] [data-inspector-text="prompt"]`)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
		b.waitFor("dialog Escape keeps inspector open", `String(!document.getElementById('automation-property-editor').open && !document.getElementById('automation-node-panel').hidden)`, "true")

		b.evaluate(`document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true,cancelable:true}));'closed'`)
		b.waitFor("Escape restores graph focus", `String(document.getElementById('automation-node-panel').hidden && !document.querySelector('[data-automation-graph-panel]').inert && document.activeElement.dataset.nodeKey==='second')`, "true")
		b.call("Page.navigate", map[string]any{"url": server.URL + "/preview?project_id=" + project.ID}, nil)
		// Node markup arrives before the script that installs its keyboard handler.
		b.waitFor("preview ready", `String(document.readyState==='complete' && !!document.querySelector('[data-automation-live-node]'))`, "true")
		b.evaluate(`document.querySelector('[data-automation-live-node]').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));'opened'`)
		b.waitFor("preview is read-only", `String(!document.getElementById('automation-node-panel').hidden && !document.getElementById('automation-node-panel').querySelector('input,textarea,select') && document.getElementById('automation-node-panel').textContent.includes('Review the code'))`, "true")
		b.click("#automation-inspector-tab-schedule")
		b.waitFor("preview schedule summary read only", `String(document.querySelector('[data-automation-live-node-detail="first"] [data-inspector-schedule-open]').disabled && !document.getElementById('automation-node-panel').querySelector('input,textarea,select'))`, "true")
		b.waitFor("Every 2 days", `document.querySelector('[data-automation-live-node-detail="first"] [data-summary-title]').textContent`, "Every 2 days")
		b.waitFor("Next: Dec 22, 2026 at 7:28 PM", `document.querySelector('[data-automation-live-node-detail="first"] [data-summary-timing]').textContent`, "Next: Dec 22, 2026 at 7:28 PM")
		b.click("#automation-inspector-tab-details")
		b.evaluate(`window.rejectedPreview=document.getElementById('automation-live');window.rejectedRefreshDone=false;htmx.ajax('GET','/preview',{target:'#automation-live',swap:'outerHTML'}).finally(function(){window.rejectedRefreshDone=true;});'requested'`)
		b.waitFor("stale refresh rejected", `String(window.rejectedRefreshDone && document.getElementById('automation-live')===window.rejectedPreview)`, "true")
		b.evaluate(`document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true,cancelable:true}));'closed'`)
		b.waitFor("rejected refresh leaves Escape working", `String(document.getElementById('automation-node-panel').hidden && !document.querySelector('[data-automation-graph-panel]').inert)`, "true")
		b.evaluate(`document.querySelector('[data-automation-live-node]').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));'opened'`)
		b.evaluate(`window.previousPreview = document.getElementById('automation-live'); window.openVibelyAutomationLiveRefresh('GET', '/preview?project_id=panel-project'); 'refreshing'`)
		b.waitFor("preview refresh preserves selected node", `String(document.getElementById('automation-live') !== window.previousPreview && !document.getElementById('automation-node-panel').hidden && document.querySelector('[data-automation-live-node-detail="first"]').hidden === false)`, "true")

		b.call("Page.navigate", map[string]any{"url": server.URL + "/preview?finished=true&project_id=" + project.ID}, nil)
		b.waitFor("finished schedule loaded", `String(document.readyState==='complete' && !!document.querySelector('[data-automation-live-node-detail="first"][data-next-run=""]'))`, "true")
		b.evaluate(`document.querySelector('[data-automation-live-node]').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));'opened'`)
		b.click("#automation-inspector-tab-schedule")
		b.waitFor("finished one-time schedule", `document.querySelector('[data-automation-live-node-detail="first"] [data-summary-timing]').textContent`, "No upcoming run")

		b.call("Page.navigate", map[string]any{"url": server.URL + "/edit?linked=true&project_id=" + project.ID}, nil)
		b.waitFor("linked schedule loaded", `String(document.readyState==='complete' && !!document.querySelector('[data-next-run="2040-04-05T12:00"]'))`, "true")
		b.waitFor("linked server-local schedule retains its timezone", `document.querySelector('[name="node_first_timezone"]').value`, "")
		b.evaluate(`document.querySelector('[data-node-key="first"]').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));'opened'`)
		b.click("#automation-inspector-tab-schedule")
		b.click(`[data-automation-node-detail="first"] [data-inspector-schedule-open]`)
		b.waitFor("linked picker shows next run and current context", `String(document.querySelector('#automation-schedule-editor [name=run_at]').value==='2040-04-05T12:00' && !document.querySelector('#automation-schedule-editor input[type=checkbox]').checked)`, "true")
		b.waitFor("Next: Apr 5, 2040 at 12:00 PM", `document.querySelector('[data-automation-node-detail="first"] [data-summary-timing]').textContent`, "Next: Apr 5, 2040 at 12:00 PM")
		b.click(`[data-schedule-save]`)
		b.waitFor("unchanged Apply preserves recurring start", `document.querySelector('[name="node_first_run_at"]').value`, "2020-01-02T09:00")
		b.click(`[data-automation-node-detail="first"] [data-inspector-schedule-open]`)
		b.evaluate(`window.realNow=Date.now; Date.now=()=>Date.parse('2040-04-05T12:00:35'); document.querySelector('#automation-schedule-editor [name=repeat_interval]').value='4'; 'edited'`)
		b.click(`[data-schedule-save]`)
		b.evaluate(`Date.now=window.realNow; 'restored'`)
		b.waitFor("interval edit accepts upcoming seconds in this minute", `String(!document.querySelector('#automation-schedule-editor').open && document.querySelector('[name="node_first_repeat_interval"]').value==='4')`, "true")
		b.click(`[data-automation-node-detail="first"] [data-inspector-schedule-open]`)
		b.evaluate(`Date.now=()=>Date.parse('2040-04-05T12:01:35'); document.querySelector('#automation-schedule-editor [name=repeat_interval]').value='5'; 'edited'`)
		b.click(`[data-schedule-save]`)
		b.evaluate(`Date.now=window.realNow; 'restored'`)
		b.waitFor("elapsed run allows interval edit without changing start", `String(!document.querySelector('#automation-schedule-editor').open && document.querySelector('[name="node_first_repeat_interval"]').value==='5' && document.querySelector('[name="node_first_run_at"]').value==='2020-01-02T09:00')`, "true")
		b.waitFor("repeat edit leaves the start untouched", `String(!JSON.parse(document.querySelector('[name=schedule_baseline]').value).first.StartEdited)`, "true")
		b.click(`[data-automation-node-detail="first"] [data-inspector-schedule-open]`)
		b.evaluate(`document.querySelector('#automation-schedule-editor [name=run_at]').value='2040-04-05T09:00';'edited'`)
		b.click(`[data-schedule-save]`)
		b.waitFor("explicit time choice recorded for save", `String(Array.from(document.querySelectorAll('[name=schedule_baseline]')).every(el=>JSON.parse(el.value).first.StartEdited))`, "true")

	})
}

func TestBrowserFunctional_AutomationPublicationDestination(t *testing.T) {
	t.Run("publish", func(t *testing.T) { testPublicationInboxPanel(t, false) })
	t.Run("reconnect to implementation", func(t *testing.T) { testPublicationInboxPanel(t, true) })
}

func testPublicationInboxPanel(t *testing.T, implementation bool) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "publish-project", Name: "Publish"}
	candidate := automationfixture.Publication()
	for _, node := range candidate.Nodes {
		if node.Role == "publish_to_channel" {
			node.Config["destination"] = "unavailable"
		}
		if node.Role == "native_inbox" {
			delete(node.Config, "prompt")
			node.Config["model_config_id"] = "default"
		}
	}
	page := models.AutomationBuilderPage{Source: "blank", OutboundTargets: []models.ChannelTarget{
		{ID: "saved-id", ProjectID: project.ID, Platform: "email", Name: "newsletter", TargetID: "news@example.org"},
		{ID: "unavailable", ProjectID: project.ID, ConnectionID: "x-internal", ConnectionName: "engineering", Platform: "x", TargetKind: "account", TargetID: "me", Warning: models.ConnectionWarning{Status: "Reconnect required", Unavailable: true}},
		{ID: "support-room", ProjectID: project.ID, ConnectionID: "slack-internal-2", ConnectionName: "Support", BotUsername: "support_bot", DestinationName: "engineering", Platform: "slack", TargetKind: "channel", TargetID: "C12345678"},
		{ID: "slack-room", ProjectID: project.ID, ConnectionID: "slack-internal-1", ConnectionName: "Support", BotUsername: "engineering_bot", DestinationName: "engineering", Platform: "slack", TargetKind: "channel", TargetID: "C12345678", Warning: models.ConnectionWarning{Status: "Rate limited"}},
		{ID: "discord-room", ProjectID: project.ID, Platform: "discord", TargetKind: "channel", TargetID: "111"},
	}}
	candidate, err := service.NewAutomationDraftService(nil, nil).NormalizeCandidate(candidate)
	if err != nil {
		t.Fatal(err)
	}
	if implementation {
		for i, node := range candidate.Nodes {
			if node.Role == "publish_to_channel" {
				candidate.Nodes[i] = models.AutomationDraftNode{Key: node.Key, Name: "Implementation", Type: models.AutomationNodeAgentTask, Role: "implementation", Config: map[string]any{}}
			}
		}
		candidate, err = service.NewAutomationDraftService(nil, nil).NormalizeCandidate(candidate)
		if err != nil {
			t.Fatal(err)
		}
	}
	page.Result.Candidate = candidate
	page.YAML, _ = service.EncodeAutomationDraftYAML(candidate)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/edit" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if err := AutomationBuilder([]models.Project{project}, project.ID, page).Render(r.Context(), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/edit?project_id="+project.ID, "publication-picker", func(b *composerFocusCDP) {
		b.waitFor("builder ready", `String(document.readyState==='complete'&&typeof document.getElementById('automation-builder')?.hasUnsavedAutomationChanges==='function')`, "true")
		if !implementation && b.evaluate(`String(document.querySelector('[data-node-key="inbox"]').textContent.includes('Model:'))`) != "false" {
			t.Fatal("native publication inbox unexpectedly displays a model label")
		}
		b.evaluate(`document.querySelector('[data-node-key="inbox"]').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));'opened'`)
		b.waitFor("inbox inspector", `String(!!document.querySelector('[data-automation-node-detail="inbox"] [data-inspector-property="name"]'))`, "true")
		hasPrompt := b.evaluate(`String(!!document.querySelector('[data-automation-node-detail="inbox"] [data-inspector-text="prompt"]'))`)
		if hasPrompt != fmt.Sprint(implementation) {
			t.Fatalf("prompt visibility = %s, want %t", hasPrompt, implementation)
		}
		if implementation {
			b.click(`[data-automation-node-detail="inbox"] [data-inspector-text="prompt"]`)
			b.evaluate(`document.querySelector('[data-inspector-editor-field="prompt"]').value='Process approved requests';'typed'`)
			b.click(`[data-inspector-editor-form] button[type="submit"]`)
			b.waitFor("prompt saved in draft", `JSON.parse(document.querySelector('[data-candidate-json]').value).nodes.find(n=>n.key==='inbox').config.prompt`, "Process approved requests")
			return
		}
		if b.evaluate(`String(!!document.querySelector('[data-automation-node-detail="inbox"] [data-inspector-property="model_config_id"], [name="node_inbox_model_config_id"]'))`) != "false" {
			t.Fatal("native publication inbox unexpectedly offers a model selector")
		}
		b.evaluate(`document.querySelector('[data-node-key="publish"]').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));'opened'`)
		b.click(`[data-automation-node-detail="publish"] [data-inspector-property="destination"]`)
		b.waitFor("existing destination retained", `String(document.querySelector('[name="node_publish_destination"]').value==='unavailable' && document.querySelector('[data-inspector-property="destination"] .text-error')?.textContent==='Reconnect required')`, "true")
		b.waitFor("saved account name", `String(document.querySelector('#automation-property-picker button[data-value="unavailable"]')?.textContent.includes('X · @engineering'))`, "true")
		b.waitFor("distinct senders for the same channel", `String(['slack-room','support-room'].every((id,i)=>document.querySelector('#automation-property-picker button[data-value="'+id+'"]')?.textContent.includes('Slack · Support (@'+['engineering_bot','support_bot'][i]+') · #engineering (C12345678)')))`, "true")
		b.waitFor("unavailable choice disabled", `String(document.querySelector('#automation-property-picker button[data-value="unavailable"]:disabled .text-error')?.textContent==='Reconnect required')`, "true")
		b.waitFor("temporary choice available", `String(document.querySelector('#automation-property-picker button[data-value="slack-room"]:enabled .text-warning')?.textContent==='Rate limited')`, "true")
		b.evaluate(`var search=document.querySelector('#automation-property-picker input');search.value='Reconnect required';search.dispatchEvent(new Event('input',{bubbles:true}));search.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));'checked'`)
		b.waitFor("search does not replace saved destination", `JSON.parse(document.querySelector('[data-candidate-json]').value).nodes.find(n=>n.key==='publish').config.destination`, "unavailable")
		b.evaluate(`var search=document.querySelector('#automation-property-picker input');search.value='news@example.org';search.dispatchEvent(new Event('input',{bubbles:true}));search.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true,cancelable:true}));'chosen'`)
		b.waitFor("saved outbound target", `document.querySelector('[name="node_publish_destination"]').value`, "saved-id")
		b.waitFor("fixed target saved", `String(document.querySelector('[data-candidate-json]').value.includes('saved-id'))`, "true")
		const threadRow = `[data-automation-node-detail="publish"] [data-inspector-property="thread_id"]`
		const hidden = `String(document.querySelector('` + threadRow + `').hidden)`
		const publishConfig = `JSON.parse(document.querySelector('[data-candidate-json]').value).nodes.find(n=>n.key==='publish').config`
		b.waitFor("no thread for email", hidden, "true")
		for _, tc := range []struct{ id, value string }{{"slack-room", "https://team.slack.com/archives/C12345678/p1734567890123456"}, {"discord-room", "222"}} {
			b.click(`[data-automation-node-detail="publish"] [data-inspector-property="destination"]`)
			b.evaluate(`document.querySelector('#automation-property-picker button[data-value="unavailable"]').click();'checked'`)
			b.waitFor("cannot switch to a broken connection", `String(`+publishConfig+`.destination!=='unavailable')`, "true")
			b.click(`#automation-property-picker button[data-value="` + tc.id + `"]`)
			b.waitFor("channel thread field", hidden, "false")
			b.waitFor("no previous thread", `String(!`+publishConfig+`.thread_id)`, "true")
			b.click(threadRow)
			b.evaluate(`document.querySelector('[data-inspector-editor-field="thread_id"]').value='` + tc.value + `';'typed'`)
			b.click(`[data-inspector-editor-form] button[type="submit"]`)
			b.waitFor("thread saved in draft", publishConfig+`.thread_id`, tc.value)
		}
		b.click(`[data-automation-node-detail="publish"] [data-inspector-property="destination_mode"]`)
		b.click(`#automation-property-picker button[data-value="matching"]`)
		b.waitFor("matching hides thread field", hidden, "true")
		b.waitFor("fixed picker hidden", `String(document.querySelector('[data-automation-node-detail="publish"] [data-inspector-property="destination"]').hidden)`, "true")
		b.evaluate(`document.querySelector('[data-automation-view-yaml]').click();'yaml'`)
		b.waitFor("matching replaces fixed target in YAML", `String((v=>v.includes('matching')&&!v.includes('discord-room')&&!v.includes('thread_id'))(document.querySelector('[data-automation-yaml-editor]').value))`, "true")
	})
}

func TestBrowserFunctional_AutomationIncompleteYAMLPreview(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "test-project", Name: "Test"}
	drafts := service.NewAutomationDraftService(nil, nil)
	raw, err := service.EncodeAutomationDraftYAML(automationfixture.Publication())
	if err != nil {
		t.Fatal(err)
	}
	pasted, _ := json.Marshal(raw)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		if r.URL.Path != "/automations/builder" {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		ctx := layout.WithWorkspaceProject(r.Context(), models.AllProjectsID)
		page := models.AutomationBuilderPage{Source: "blank", Projects: []models.Project{project}, InitialView: r.FormValue("initial_view")}
		owner := models.AllProjectsID
		c, err := drafts.BlankCandidate("")
		if r.Method == http.MethodPost {
			owner = r.FormValue("destination_project")
			c, err = service.DecodeAutomationDraftYAML([]byte(r.FormValue("automation_yaml")))
			if err == nil {
				c, err = drafts.NormalizeCandidate(c)
			}
			page.Result.ValidationErrors = drafts.ValidateCandidate(c)
			if r.FormValue("save_changes") == "true" {
				t.Error("preview attempted to save")
			}
		}
		if err != nil {
			t.Error(err)
			http.Error(w, err.Error(), 400)
			return
		}
		page.Result.Candidate = c
		page.YAML, _ = service.EncodeAutomationDraftYAML(c)
		if r.Header.Get("HX-Request") == "true" {
			err = AutomationBuilderContent(page, owner).Render(ctx, w)
		} else {
			err = AutomationBuilder([]models.Project{project}, owner, page).Render(ctx, w)
		}
		if err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+"/automations/builder?project_id="+models.AllProjectsID, "incomplete-yaml", func(b *composerFocusCDP) {
		b.waitFor("ready", `String(document.readyState==='complete' && !!document.querySelector('#automation-builder')?.hasUnsavedAutomationChanges)`, "true")
		b.evaluate(`document.querySelector('[data-automation-view-yaml]').click();
 var y=document.querySelector('[data-automation-yaml-editor]');
 y.value=` + string(pasted) + `;
 y.dispatchEvent(new Event('input',{bubbles:true}));
 var p=document.querySelector('#automation-destination-project');
 p.value='test-project';
 p.dispatchEvent(new Event('change',{bubbles:true}));'ok'`)
		b.waitFor("project change retains YAML", `String(!document.querySelector(".htmx-settling") && !!document.querySelector('[data-node-key="publish"]') && !document.querySelector('[data-automation-yaml-panel]').hidden)`, "true")
		b.evaluate(`document.querySelector('[data-automation-view-graph]').click();'graph'`)
		b.waitFor("graph despite missing destination", `String(!document.querySelector('.htmx-settling') && !!document.querySelector('[data-node-key="publish"]') && !document.querySelector('[data-automation-graph-panel]').hidden)`, "true")
		b.evaluate(`document.querySelector('[data-node-key="draft"]').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true}));'opened'`)
		b.click(`[data-automation-node-detail="draft"] [data-inspector-text="prompt"]`)
		b.evaluate(`document.querySelector('[data-inspector-editor-field="prompt"]').value='Keep this draft edit';'typed'`)
		b.click(`[data-inspector-editor-form] button[type="submit"]`)
		b.evaluate(`document.querySelector('[data-node-key="publish"]').dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true}));'opened'`)
		b.waitFor("switch nodes while incomplete", `String(!document.querySelector('[data-automation-node-detail="publish"]').hidden)`, "true")
		b.click("#automation-details-opener")
		b.evaluate(`document.querySelector('[data-automation-view-yaml]').click();'yaml'`)
		b.waitFor("node edit in YAML", `String(document.querySelector('[data-automation-yaml-editor]').value.includes('Keep this draft edit'))`, "true")
		b.evaluate(`document.querySelector('[data-automation-view-graph]').click();'graph'`)
		b.waitFor("node edit after returning to graph", `String(!document.querySelector('[data-automation-graph-panel]').hidden && document.querySelector('[name="node_draft_prompt"]').value==='Keep this draft edit')`, "true")
	})
}

func TestBrowserFunctional_AutomationImport(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	raw, err := service.EncodeAutomationDraftYAML(automationfixture.Publication())
	if err != nil {
		t.Fatal(err)
	}
	text, _ := json.Marshal(raw)
	const remote = "r-0123456789abcdef-project"
	for _, tc := range []struct {
		name, destination string
		desktop           bool
	}{
		{"desktop", "project", true}, {"hosted", "project", false}, {"connected", remote, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				if r.URL.Path == "/ui/preferences" {
					w.WriteHeader(http.StatusNoContent)
					return
				}
				if r.URL.Path == "/automations/yaml/parse" && posts.Load() == 1 {
					if r.URL.Query().Get("project_id") != tc.destination {
						t.Errorf("wrong parse destination %s", r.URL)
					}
					fmt.Fprint(w, `{"valid":true}`)
					return
				}
				if r.Method == http.MethodPost {
					posts.Add(1)
					if r.URL.Path != "/automations/builder" || r.URL.Query().Get("project_id") != tc.destination || r.FormValue("project_id") != tc.destination || r.FormValue("automation_yaml") != raw || r.FormValue("save_changes") != "" || r.MultipartForm != nil {
						t.Errorf("unexpected preview %s %v", r.URL, r.PostForm)
					}
					candidate, err := service.DecodeAutomationDraftYAML([]byte(r.FormValue("automation_yaml")))
					if err == nil {
						candidate, err = service.NewAutomationDraftService(nil, nil).NormalizeCandidate(candidate)
					}
					if err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					page := models.AutomationBuilderPage{Source: "blank", YAML: raw, UnsavedChanges: true, Result: models.AutomationDraftResult{Candidate: candidate}}
					if err := AutomationBuilderContent(page, tc.destination).Render(r.Context(), w); err != nil {
						t.Error(err)
					}
					return
				}
				if r.URL.Path != "/automations" {
					w.WriteHeader(204)
					return
				}
				ctx := layout.WithDesktopMode(r.Context(), tc.desktop)
				ctx = layout.WithRemoteServers(ctx, []layout.RemoteServer{{ID: "0123456789abcdef", Name: "Office", Projects: []layout.RemoteProject{{ID: remote, Name: "Demo"}}}})
				if err := Automations([]models.Project{{ID: "project", Name: "Demo"}}, "project", nil).Render(ctx, w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+"/automations?project_id=project", "import-"+tc.name, func(b *composerFocusCDP) {
				b.waitFor("portfolio", `String(document.readyState==='complete' && !!document.querySelector('[data-automation-new-import]'))`, "true")
				b.evaluate(`document.querySelector('[data-automation-new-import]').click(); var modal=document.querySelector('#automation-import-modal'), f=modal.querySelector('form'), p=f.elements.project_id, file=f.querySelector('input[type=file]');'open'`)
				b.waitFor("current project", `String(modal.open && p.value==='project' && p.selectedOptions[0].text.includes(location.host))`, "true")
				b.waitFor("file only", `String(!f.querySelector('textarea') && file.required && f.querySelector('[type=submit]').disabled)`, "true")
				b.evaluate(`function choose(name,text){var transfer=new DataTransfer();transfer.items.add(new File([text],name));file.files=transfer.files;file.dispatchEvent(new Event('change'));} 'ready'`)
				if tc.name == "hosted" {
					b.evaluate(`choose('large.yaml','é'.repeat(32769));'oversized'`)
					b.waitFor("byte limit", `String(!f.querySelector('[role=alert]').hidden && f.querySelector('[type=submit]').disabled)`, "true")
					b.click(`#automation-import-modal .modal-action button[type=button]`)
					b.waitFor("cancel clears file", `String(!modal.open && !file.files.length)`, "true")
					b.evaluate(`document.querySelector('[data-automation-new-import]').click();'reopened'`)
				}
				if tc.destination == remote {
					b.evaluate(`p.value='` + remote + `';'selected'`)
					b.waitFor("server name", `p.selectedOptions[0].text`, "Demo · Office")
				}
				b.evaluate(`choose('private.yml',` + string(text) + `);'loaded'`)
				b.waitFor("file ready", `String(!f.querySelector('[type=submit]').disabled)`, "true")
				if posts.Load() != 0 {
					t.Fatal("sent before Import")
				}
				b.click(`#automation-import-modal button[type=submit]`)
				b.waitFor("builder preview", `String(!!document.querySelector('[data-node-key="publish"]') && !document.querySelector('[data-automation-graph-panel]').hidden)`, "true")
				if posts.Load() != 1 {
					t.Fatalf("got %d POSTs", posts.Load())
				}
			})
		})
	}
}
