package pages

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
	"github.com/stretchr/testify/require"
)

// Real titlebar/sidebar controllers and real task templates. The backing HTTP
// fixture makes navigation/persistence deterministic; handler execution coverage
// is separate from this UI interaction regression.
func TestBrowserFunctional_WorkspaceTabDeletionDuringSwitch(t *testing.T) {
	for _, scenario := range []string{"delete-switch-success", "delete-switch-failure", "delete-switch-last", "delete-switch-last-failure"} {
		t.Run(scenario, func(t *testing.T) { runWorkspaceTabBar(t, scenario) })
	}
}

func TestBrowserFunctional_WorkspaceTabMoveDuringSwitch(t *testing.T) {
	for _, scenario := range []string{"external-switch-success", "external-switch-failure", "external-switch-retirement-success", "external-switch-retirement-failure", "external-switch-recovery-success", "external-switch-recovery-failure"} {
		t.Run(scenario, func(t *testing.T) { runWorkspaceTabBar(t, scenario) })
	}
}

func TestBrowserFunctional_WorkspaceTabProjectClose(t *testing.T) {
	for _, scenario := range []string{"close-project-task", "close-project-reload", "close-project-unrelated", "close-project-active", "close-project-unsaved", "close-project-background"} {
		t.Run(scenario, func(t *testing.T) { runWorkspaceTabBar(t, scenario) })
	}
}

func TestBrowserFunctional_WorkspaceTabParkedInspector(t *testing.T) {
	runWorkspaceTabBar(t, "parked-inspector")
}

func TestBrowserFunctional_WorkspaceTabSingleSidebar(t *testing.T) {
	runWorkspaceTabBar(t, "single-sidebar")
}

func TestBrowserFunctional_WorkspaceTabSplitSidebar(t *testing.T) {
	runWorkspaceTabBar(t, "split-sidebar")
}

func TestBrowserFunctional_WorkspaceTabSplitMention(t *testing.T) {
	runWorkspaceTabBar(t, "split-mention")
}

func TestBrowserFunctional_WorkspaceTabSplitMenu(t *testing.T) {
	runWorkspaceTabBar(t, "split-menu")
}

func TestBrowserFunctional_WorkspaceTabOffline(t *testing.T) {
	t.Run("restore", func(t *testing.T) { runWorkspaceTabBar(t, "offline") })
	t.Run("close", func(t *testing.T) { runWorkspaceTabBar(t, "offline-close") })
}

func TestBrowserFunctional_WorkspaceTabStructure(t *testing.T) {
	runWorkspaceTabBar(t, "structure")
}

func TestBrowserFunctional_WorkspaceTabRapidSwitch(t *testing.T) {
	for _, scenario := range []string{"rapid-task", "rapid-split", "rapid-cycle"} {
		t.Run(scenario, func(t *testing.T) { runWorkspaceTabBar(t, scenario) })
	}
}

func TestBrowserFunctional_WorkspaceTabFailedSwitch(t *testing.T) {
	runWorkspaceTabBar(t, "failed-switch")
}

func TestBrowserFunctional_WorkspaceTabComputerPermission(t *testing.T) {
	runWorkspaceTabBar(t, "computer-permission")
}

func TestBrowserFunctional_WorkspaceTabDropLeft(t *testing.T) {
	runWorkspaceTabBar(t, "drop-left")
}

func TestBrowserFunctional_WorkspaceTabBar(t *testing.T) { runWorkspaceTabBar(t, "") }

func TestBrowserFunctional_WorkspaceTabWebLaunch(t *testing.T) {
	for _, mode := range []string{"web-project", "web-search", "web-filter", "web-tab"} {
		t.Run(mode, func(t *testing.T) { runWorkspaceTabBar(t, mode) })
	}
}

func checkSplitLayout(t *testing.T, b *composerFocusCDP) {
	t.Helper()
	b.evaluate(`window.splitBar=document.querySelector('[data-task-split-divider]');
window.splitWidths=()=>Array.from(document.querySelectorAll('[data-task-pane]'),pane=>pane.querySelector('[name=message]').getBoundingClientRect().width);
window.equalSplit=()=>{const [a,b]=splitWidths();return a>300 && Math.abs(a-b)<2};
window.tabTextTop=el=>{const range=document.createRange();range.selectNodeContents(el);return range.getBoundingClientRect().top};'ready'`)
	b.waitFor("split labels align with project labels", `String(document.querySelectorAll('.workspace-paired-tab span').length===2 && [...document.querySelectorAll('.workspace-paired-tab span')].every(span=>Math.abs(tabTextTop(span)-tabTextTop(document.querySelector('[data-project-tab] > span')))<2))`, "true")
	b.waitFor("equal composers before Details", `String(equalSplit())`, "true")
	b.click(`[data-task-group-toggle]`)
	b.waitFor("Details reserves space only once", `String(document.documentElement.hasAttribute('data-shell-frame') && !!document.querySelector('[data-side-panel]:not([hidden])') && equalSplit())`, "true")
	// Check immediately, before a later auto-scroll can mask a one-frame jump.
	if result := b.evaluate(`(()=>{
 const left=splitBar.previousElementSibling,right=splitBar.nextElementSibling;
 const messages=taskPaneElement(right.querySelector('[data-task-pane]'),'task-thread-messages');
 const text=document.createElement('div');
 text.style.flex='none';text.textContent='A long conversation that wraps when Details is open. '.repeat(180);
 messages.prepend(text);
 messages.scrollTop=messages.scrollHeight;
 const gaps=[left,right].map(slot=>{
   slot.querySelector('[name=message]').focus();
   if(!slot.querySelector('[data-side-panel]:not([hidden])'))return 'wrong owner';
   return messages.scrollHeight-messages.clientHeight-messages.scrollTop;
 });
 text.remove();return gaps.join(',');
})()`); result != "0,0" {
		t.Fatalf("switching composers moved the right transcript away from the bottom: %s", result)
	}
	var center struct{ X, Y float64 }
	if err := json.Unmarshal([]byte(b.evaluate(`JSON.stringify((()=>{const r=splitBar.getBoundingClientRect();return {X:r.x+r.width/2,Y:r.y+r.height/2}})())`)), &center); err != nil {
		t.Fatal(err)
	}
	mouse := func(kind string, dx, buttons int) {
		b.call("Input.dispatchMouseEvent", map[string]any{"type": kind, "x": center.X + float64(dx), "y": center.Y, "button": "left", "buttons": buttons, "clickCount": 1}, nil)
	}
	mouse("mouseMoved", 0, 0)
	b.waitFor("divider appears on hover", `String(Number(getComputedStyle(splitBar,'::after').opacity)>0)`, "true")
	mouse("mousePressed", 0, 1)
	mouse("mouseMoved", 80, 1)
	mouse("mouseReleased", 80, 0)
	b.waitFor("drag widens left conversation", `String(splitWidths()[0]-splitWidths()[1]>140)`, "true")
	b.evaluate(`window.slotWidths=()=>[splitBar.previousElementSibling,splitBar.nextElementSibling].map(el=>el.getBoundingClientRect().width);
window.sendFits=()=>[splitBar.previousElementSibling,splitBar.nextElementSibling].every(slot=>{
 const button=slot.querySelector('.chat-send-button');
 const row=slot.querySelector('[data-composer-options]').parentElement;
 return button.getBoundingClientRect().right<=row.getBoundingClientRect().right+1;
});'ready'`)
	mouse("mousePressed", 80, 1)
	mouse("mouseMoved", 400, 1)
	mouse("mouseReleased", 400, 0)
	b.waitFor("drag stops at right minimum", `String(Math.abs(slotWidths()[1]-320)<1 && sendFits())`, "true")
	b.evaluate(`splitBar.dispatchEvent(new KeyboardEvent('keydown',{key:'Home'}));'left limit'`)
	b.waitFor("keyboard respects left minimum", `String(Math.abs(slotWidths()[0]-320)<1 && sendFits())`, "true")
	resize := func(width int) {
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 1000, "deviceScaleFactor": 1, "mobile": false}, nil)
	}
	resize(1280)
	b.waitFor("Details shrinks before either conversation", `String(document.querySelector('[data-side-panel]:not([hidden])').offsetWidth<420 && slotWidths().every(w=>w>=319.99) && sendFits())`, "true")
	resize(1100)
	b.waitFor("narrow workspace divides remaining width equally", `String(slotWidths()[0]<320 && Math.abs(slotWidths()[0]-slotWidths()[1])<1 && sendFits())`, "true")
	resize(1800)
	b.waitFor("wide workspace restores the chosen split", `String(slotWidths()[1]>slotWidths()[0] && document.querySelector('[data-side-panel]:not([hidden])').offsetWidth===420)`, "true")
	b.evaluate(`splitBar.dispatchEvent(new KeyboardEvent('keydown',{key:'End'}));'right limit'`)
	b.click(`[data-task-group-toggle]`)
	b.waitFor("closing Details preserves resize", `String(!document.querySelector('[data-side-panel]:not([hidden])') && splitWidths()[0]>splitWidths()[1])`, "true")
	b.evaluate(`splitBar.dispatchEvent(new MouseEvent('dblclick'));'reset'`)
	b.waitFor("double click restores equal widths", `String(equalSplit())`, "true")
}

func TestBrowserFunctional_WorkspaceTabDesktopLaunch(t *testing.T) {
	for _, mode := range []string{"desktop-split", "desktop-single", "desktop-project", "desktop-explicit-new", "web-new"} {
		t.Run(mode, func(t *testing.T) { runWorkspaceTabBar(t, mode) })
	}
}

func TestBrowserFunctional_WorkspaceTabSettingsUpdate(t *testing.T) {
	for _, mode := range []string{"settings-delete", "settings-move", "settings-delete-browser", "settings-move-browser", "settings-move-retained", "settings-last", "settings-from-analytics", "settings-from-startup"} {
		t.Run(mode, func(t *testing.T) { runWorkspaceTabBar(t, mode) })
	}
}

func TestBrowserFunctional_WorkspaceTabSettingsReturn(t *testing.T) {
	runWorkspaceTabBar(t, "settings")
}

func TestBrowserFunctional_WorkspaceTabSwarmDiffReload(t *testing.T) {
	runWorkspaceTabBar(t, "swarm-diff-reload")
}

func TestBrowserFunctional_WorkspaceTabChangesExplorer(t *testing.T) {
	runWorkspaceTabBar(t, "explorer")
}

func TestBrowserFunctional_WorkspaceTabLargeLayout(t *testing.T) { runWorkspaceTabBar(t, "large") }

func TestBrowserFunctional_WorkspaceTabTasksLink(t *testing.T) {
	runWorkspaceTabBar(t, "tasks-link")
}

func TestBrowserFunctional_WorkspaceTabNavigationHistory(t *testing.T) {
	runWorkspaceTabBar(t, "navigation")
}

func TestBrowserFunctional_WorkspaceTabNewTaskDrop(t *testing.T) {
	runWorkspaceTabBar(t, "new-task-drop")
}

func TestBrowserFunctional_WorkspaceTabDelayedTitle(t *testing.T) {
	for _, scenario := range []string{"delayed-title", "delayed-title-load"} {
		t.Run(scenario, func(t *testing.T) { runWorkspaceTabBar(t, scenario) })
	}
}

func TestBrowserFunctional_WorkspaceTabShortcutDuringSwitch(t *testing.T) {
	runWorkspaceTabBar(t, "shortcut-switch")
}

func TestBrowserFunctional_WorkspaceTabLastVisited(t *testing.T) {
	runWorkspaceTabBar(t, "last-visited")
}

func TestBrowserFunctional_WorkspaceTabEvictedPane(t *testing.T) {
	runWorkspaceTabBar(t, "evicted-pane")
}

func TestBrowserFunctional_WorkspaceTabLastVisitedFromProject(t *testing.T) {
	runWorkspaceTabBar(t, "project-visit")
}

func TestBrowserFunctional_WorkspaceTabKeyboardClose(t *testing.T) {
	for _, side := range []string{"left", "right"} {
		t.Run(side, func(t *testing.T) { runWorkspaceTabBar(t, "keyboard-"+side) })
	}
}

func TestBrowserFunctional_WorkspaceTabTaskMenu(t *testing.T) {
	for _, side := range []string{"left", "right"} {
		t.Run(side, func(t *testing.T) { runWorkspaceTabBar(t, "task-menu-"+side) })
	}
}

func TestBrowserFunctional_WorkspaceTabSidebarEdit(t *testing.T) {
	runWorkspaceTabBar(t, "sidebar-edit")
}

func TestBrowserFunctional_WorkspaceTabSidebarHover(t *testing.T) {
	runWorkspaceTabBar(t, "sidebar-hover")
}

func TestBrowserFunctional_WorkspaceTabSidebarDeletion(t *testing.T) {
	for _, origin := range []string{"schedule", "tasks"} {
		t.Run(origin, func(t *testing.T) { runWorkspaceTabBar(t, "sidebar-delete-"+origin) })
	}
}

func TestBrowserFunctional_WorkspaceTabDeletion(t *testing.T) {
	for _, side := range []string{"left", "right", "hidden", "history-project", "drag-tab", "drag-row", "drag-target"} {
		t.Run(side, func(t *testing.T) { runWorkspaceTabBar(t, side) })
	}
}

func TestBrowserFunctional_WorkspaceTabMoveBackClosed(t *testing.T) {
	for _, mode := range []string{"return-confirmed", "return-live"} {
		t.Run(mode, func(t *testing.T) { runWorkspaceTabBar(t, mode) })
	}
}

func TestBrowserFunctional_WorkspaceTabMoveDuringDrag(t *testing.T) {
	for _, mode := range []string{"drag-move-press", "drag-move-press-other", "drag-move-tab", "drag-move-row", "drag-move-target"} {
		t.Run(mode, func(t *testing.T) { runWorkspaceTabBar(t, mode) })
	}
}

func TestBrowserFunctional_WorkspaceTabPanelRetry(t *testing.T) {
	runWorkspaceTabBar(t, "panel-retry")
}

func TestBrowserFunctional_WorkspaceTabSidebarHandoff(t *testing.T) {
	for _, mode := range []string{"sidebar-handoff", "sidebar-handoff-delayed", "sidebar-handoff-navigated"} {
		t.Run(mode, func(t *testing.T) { runWorkspaceTabBar(t, mode) })
	}
}

func TestBrowserFunctional_WorkspaceTabHandoff(t *testing.T) { runWorkspaceTabBar(t, "handoff") }

func TestBrowserFunctional_WorkspaceTabMoveAlreadyOpen(t *testing.T) {
	for _, mode := range []string{"external-duplicate-retirement", "external-duplicate-reconnect", "external-duplicate-empty-retirement", "external-duplicate-empty-reconnect"} {
		t.Run(mode, func(t *testing.T) { runWorkspaceTabBar(t, mode) })
	}
}

func TestBrowserFunctional_WorkspaceTabExternalMove(t *testing.T) {
	for _, mode := range []string{"external-import", "external-roundtrip", "external-retirement", "external-reconnect", "external-inactive", "external-inactive-existing", "external-missed"} {
		t.Run(mode, func(t *testing.T) { runWorkspaceTabBar(t, mode) })
	}
}

func TestBrowserFunctional_WorkspaceTabFollowupResume(t *testing.T) {
	runWorkspaceTabBar(t, "split-stream")
}

func checkWorkspaceFollowupResume(b *composerFocusCDP) {
	// Keep the actual cache and pane lifecycle. Only replace the wire so we can
	// finish the reply at an exact point while its DOM is parked.
	b.evaluate(`window.replyStreams=[];
		window.openVibelyLive.execution=(id,offset)=>{
			const stream=Object.assign(new EventTarget(),{id,offset,close(){this.closed=true}});
			replyStreams.push(stream);
			return stream;
		};
		window.replyChunk=(text,done=false)=>{
			const stream=replyStreams[0];
			if(stream.closed) throw Error('stream closed while hidden');
			stream.offset+=new TextEncoder().encode(text).length;
			stream.onmessage({data:text});
			if(done) stream.dispatchEvent(new MessageEvent('done',{data:'completed'}));
			return 'sent';
		};
		window.replyText=()=>document.getElementById('streaming-message-followup')?.innerText.trim() ?? '';
		htmx.ajax('POST','/tasks/left/thread',{target:document.querySelector('[data-exec-id=exec-left]').parentElement,swap:'beforeend'});'sent'`)
	b.waitFor("follow-up subscribed", `replyStreams[0]?.id ?? ''`, "followup")
	b.evaluate(`replyChunk('first ✓')`)
	b.waitFor("partial reply", `replyText()`, "first ✓")
	away := func() {
		b.evaluate(`sessionStorage.setItem('openvibely.project-location.p2','/tasks?project_id=p2');document.querySelector('[data-project-tab=p2]').click();'switch'`)
		b.waitFor("thread parked", `String(!!document.querySelector('[data-task-list-row=other]') && !document.getElementById('chat-execution-followup'))`, "true")
	}
	away()
	b.evaluate(`replyChunk(' second')`)
	b.click(`[data-workspace-tab="task:left"]`)
	b.waitFor("replay missed bytes", `replyText()`, "first ✓ second")
	b.evaluate(`replyChunk(' third')`)
	b.waitFor("continue streaming", `replyText()`, "first ✓ second third")
	away()
	b.evaluate(`replyChunk(' final',true)`)
	b.click(`[data-workspace-tab="task:left"]`)
	b.waitFor("completed while away", `replyText()`, "first ✓ second third final")
	b.waitFor("terminal state without a second subscription", `String(replyStreams.length===1 && document.getElementById('chat-execution-followup')?.dataset.execStatus==='completed' && document.getElementById('streaming-dots-resume-followup')?.classList.contains('hidden'))`, "true")
}

// Start on the project so selecting a saved tab still creates real panes,
// history entries and subscriptions. Use the fixture's actual task identities.
func savedWorkspaceTaskTabs(t *testing.T, left, right models.Task, split bool) string {
	t.Helper()
	single := func(task models.Task) models.WorkspaceTab {
		return models.WorkspaceTab{
			ID: "task:" + task.ID, Kind: "task",
			Tasks: []models.WorkspaceTaskRef{{TaskID: task.ID, ProjectID: task.ProjectID, Title: task.Title}},
		}
	}
	first, second := single(left), single(right)
	if split {
		first.Kind, first.FocusedTaskID = "split", left.ID
		first.Tasks = append(first.Tasks, second.Tasks...)
	}
	state := models.WorkspaceTabs{Version: 1, Selected: "project:p1", Tabs: []models.WorkspaceTab{
		{ID: "project:p1", Kind: "project", ProjectID: "p1"},
		{ID: "project:p2", Kind: "project", ProjectID: "p2"},
		first,
	}}
	raw, err := json.Marshal(state)
	require.NoError(t, err)
	return string(raw)
}

func runWorkspaceTabBar(t *testing.T, deletedSide string) {
	taskMenu := strings.HasPrefix(deletedSide, "task-menu-")
	resumeFollowup := deletedSide == "split-stream"
	splitMenu := deletedSide == "split-menu"
	if resumeFollowup || splitMenu {
		deletedSide = "split-sidebar"
	}
	chrome := chatNavigationChromePath(t)
	var mu sync.Mutex
	saved := ""
	startURL := "/tasks?project_id=p1"
	if deletedSide == "new-task-drop" {
		startURL = "/tasks/new?project_id=p1"
	}
	fromSettings := strings.HasPrefix(deletedSide, "settings-from-")
	if fromSettings {
		startURL = "/analytics?project_id=p1"
		if deletedSide == "settings-from-startup" {
			startURL = "/themes?project_id=p1"
		}
		saved = `{"version":1,"selected":"project:p1","tabs":[{"id":"project:p1","kind":"project","project_id":"p1"},{"id":"task:left","kind":"task","tasks":[{"task_id":"left","project_id":"p1"}]}]}`
	}
	desktop := strings.HasPrefix(deletedSide, "desktop-")
	launch := desktop || strings.HasPrefix(deletedSide, "web-")
	if launch {
		switch deletedSide {
		case "web-project":
			startURL = "/tasks?project_id=p1"
		case "web-search":
			startURL = "/tasks?search=Review"
		case "web-filter":
			startURL = "/tasks?project_id=p1&filter_project=p1&search=Review"
		case "web-tab":
			startURL = "/tasks?project_id=p1&workspace_tab=task%3Aleft&workspace_task=right"
		case "desktop-explicit-new":
			startURL = "/tasks/new?project_id=p1"
		default:
			startURL = "/tasks/new"
		}
		selected := "task:left"
		if deletedSide == "desktop-project" || deletedSide == "web-tab" {
			selected = "project:p1"
		}
		tab := models.WorkspaceTab{ID: "task:left", Kind: "task", Tasks: []models.WorkspaceTaskRef{{TaskID: "left", ProjectID: "p1"}}}
		if deletedSide != "desktop-single" {
			tab.Kind = "split"
			tab.Tasks = append(tab.Tasks, models.WorkspaceTaskRef{TaskID: "right", ProjectID: "p2"})
			tab.FocusedTaskID = "right"
		}
		raw, err := json.Marshal(models.WorkspaceTabs{Version: 1, Selected: selected, Tabs: []models.WorkspaceTab{{ID: "project:p1", Kind: "project", ProjectID: "p1"}, tab}})
		if err != nil {
			t.Fatal(err)
		}
		saved = string(raw)
	}
	if deletedSide == "large" {
		state := models.WorkspaceTabs{Version: 1, Selected: "project:p1"}
		for _, id := range []string{"p1", "p2"} {
			state.Tabs = append(state.Tabs, models.WorkspaceTab{ID: "project:" + id, Kind: "project", ProjectID: id})
		}
		// Exceed both the task presence batch size and the browser keepalive byte budget.
		for i := 0; i < 130; i++ {
			id := fmt.Sprintf("saved-%d", i)
			ref := models.WorkspaceTaskRef{TaskID: id, ProjectID: "p2", Title: strings.Repeat("界", 160)}
			if i == 127 {
				ref.TaskID = "right"
			} else if i == 128 {
				ref.TaskID = "third"
			}
			state.Tabs = append(state.Tabs, models.WorkspaceTab{ID: "task:" + ref.TaskID, Kind: "task", Tasks: []models.WorkspaceTaskRef{ref}})
		}
		raw, err := json.Marshal(state)
		if err != nil {
			t.Fatal(err)
		}
		saved = string(raw)
	}
	holdThird := false
	retired := false
	releaseChanges := make(chan struct{})
	thirdStarted, thirdCanceled := make(chan struct{}), make(chan struct{})
	tasks := []models.Task{{ID: "left", ProjectID: "p1", Title: "Left conversation", Status: models.StatusCompleted, Category: models.CategoryActive}, {ID: "right", ProjectID: "p2", Title: "Right conversation", Status: models.StatusCompleted, Category: models.CategoryActive}, {ID: "third", ProjectID: "p2", Title: "Third conversation", Status: models.StatusCompleted, Category: models.CategoryActive}}
	if deletedSide == "parked-inspector" || deletedSide == "evicted-pane" || deletedSide == "project-visit" {
		tasks[0].Prompt = "An earlier prompt"
		tasks[2].ProjectID = "p1"
	}
	if deletedSide == "structure" || deletedSide == "swarm-diff-reload" || deletedSide == "rapid-task" || deletedSide == "parked-inspector" || deletedSide == "single-sidebar" || deletedSide == "project-visit" || deletedSide == "evicted-pane" {
		saved = `{"version":1,"selected":"project:p1","tabs":[{"id":"project:p1","kind":"project","project_id":"p1"},{"id":"project:p2","kind":"project","project_id":"p2"},{"id":"task:left","kind":"task","tasks":[{"task_id":"left","project_id":"p1"}]},{"id":"task:right","kind":"task","tasks":[{"task_id":"right","project_id":"p2"}]}]}`
	}
	if taskMenu {
		tasks[1].ProjectID, tasks[2].ProjectID = "p1", "p1"
	}
	if deletedSide == "split-sidebar" || deletedSide == "rapid-split" {
		tasks[1].ProjectID, tasks[2].ProjectID = "p1", "p1"
		saved = `{"version":1,"selected":"project:p1","tabs":[{"id":"project:p1","kind":"project","project_id":"p1"},{"id":"project:p2","kind":"project","project_id":"p2"},{"id":"task:left","kind":"split","focused_task_id":"right","tasks":[{"task_id":"left","project_id":"p1"},{"task_id":"right","project_id":"p1"}]}]}`
	}
	external := strings.HasPrefix(deletedSide, "external-")
	settingsMove := strings.HasPrefix(deletedSide, "settings-move")
	notifyMove := make(chan struct{})
	if external || settingsMove {
		tasks[1].ID = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	}
	rightID := tasks[1].ID
	movedID := "r-bbbbbbbbbbbbbbbb-" + rightID
	moveDuringDrag := strings.HasPrefix(deletedSide, "drag-move-")
	moving := tasks[1]
	if deletedSide == "drag-move-target" {
		moving = tasks[0]
	}
	remoteID, remoteProject := "r-bbbbbbbbbbbbbbbb-"+moving.ID, "r-bbbbbbbbbbbbbbbb-"+moving.ProjectID
	projects := []models.Project{{ID: "p1", Name: "Project one"}, {ID: "p2", Name: "Project two"}}
	pinned := []string{"p1", "p2"}
	currentProject := "p1"
	if deletedSide == "split-mention" {
		currentProject = "__repo_1234567890abcdef"
		startURL = "/tasks?project_id=" + currentProject
		pinned = []string{currentProject}
		tasks[0].Prompt = "Ask [Right conversation](ov://task/right)"
		tasks[1].ProjectID = "p1"
		saved = fmt.Sprintf(`{"version":1,"selected":"project:%[1]s","tabs":[{"id":"project:%[1]s","kind":"project","project_id":"%[1]s"},{"id":"task:left","kind":"split","focused_task_id":"left","tasks":[{"task_id":"left","project_id":"p1"},{"task_id":"right","project_id":"p1"}]}]}`, currentProject)
	}
	sidebarDeletion := strings.HasPrefix(deletedSide, "sidebar-delete-")
	sidebarHandoff := strings.HasPrefix(deletedSide, "sidebar-handoff")
	var catalogReady bool
	offline := deletedSide == "offline" || deletedSide == "offline-close"
	if offline {
		pinned = append(pinned, remoteProject)
		tasks[1].ProjectID, tasks[2].ProjectID = remoteProject, remoteProject
		for _, id := range []string{"four", "five"} {
			tasks = append(tasks, models.Task{ID: id, ProjectID: remoteProject, Title: id, Category: models.CategoryActive, Status: models.StatusCompleted})
		}
		startURL = "/tasks?project_id=p1&workspace_tab=pair&workspace_task=right"
		saved = fmt.Sprintf(`{"version":1,"selected":"pair","tabs":[
			{"id":"project:p1","kind":"project","project_id":"p1"},
			{"id":"single","kind":"task","tasks":[{"task_id":"third","project_id":%[1]q}]},
			{"id":"pair","kind":"split","focused_task_id":"right","tasks":[{"task_id":"right","project_id":%[1]q},{"task_id":"left","project_id":"p1"}]},
			{"id":"both","kind":"split","tasks":[{"task_id":"four","project_id":%[1]q},{"task_id":"five","project_id":%[1]q}]},
			{"id":"project:p2","kind":"project","project_id":"p2"},
			{"id":"remote","kind":"project","project_id":%[1]q}]}`, remoteProject)
		if deletedSide == "offline-close" {
			saved = fmt.Sprintf(`{"version":1,"selected":"pair","tabs":[
				{"id":"project:p1","kind":"project","project_id":"p1"},
				{"id":"pair","kind":"split","focused_task_id":"right","tasks":[{"task_id":"right","project_id":%[1]q},{"task_id":"left","project_id":"p1"}]},
				{"id":"single","kind":"task","tasks":[{"task_id":"third","project_id":%[1]q}]},
				{"id":"remote","kind":"project","project_id":%[1]q},
				{"id":"both","kind":"split","tasks":[{"task_id":"four","project_id":%[1]q},{"task_id":"five","project_id":%[1]q}]},
				{"id":"project:p2","kind":"project","project_id":"p2"}]}`, remoteProject)
		}
	}
	if sidebarHandoff {
		tasks[1].ProjectID = "p1"
		if deletedSide == "sidebar-handoff" {
			projects = append(projects, models.Project{ID: remoteProject, Name: "Remote project"})
		}
	}
	if deletedSide == "close-project-unrelated" {
		projects = append(projects, models.Project{ID: "p3", Name: "Project three"})
		pinned = append(pinned, "p3")
	}
	deleteDuringSwitch := strings.HasPrefix(deletedSide, "delete-switch-")
	moveDuringSwitch := strings.HasPrefix(deletedSide, "external-switch-")
	shortcutDuringSwitch := deletedSide == "shortcut-switch"
	// Only replace prerequisite drags. The other scenarios also exercise
	// single-tab history, accessibility and the transition to a split.
	seedLeft := deleteDuringSwitch || moveDuringSwitch
	seedSplit := seedLeft && !strings.HasPrefix(deletedSide, "delete-switch-last")
	if seedLeft {
		saved = savedWorkspaceTaskTabs(t, tasks[0], tasks[1], seedSplit)
	}
	if deletedSide == "rapid-cycle" {
		startURL = "/analytics?project_id=p1"
		for _, id := range []string{"four", "five"} {
			tasks = append(tasks, models.Task{ID: id, ProjectID: "p1", Title: id, Status: models.StatusCompleted, Category: models.CategoryActive})
		}
		saved = `{"version":1,"selected":"project:p1","tabs":[
            {"id":"project:p1","kind":"project","project_id":"p1"},
            {"id":"task:left","kind":"task","tasks":[{"task_id":"left","project_id":"p1"}]},
            {"id":"task:four","kind":"task","tasks":[{"task_id":"four","project_id":"p1"}]},
            {"id":"task:right","kind":"split","tasks":[{"task_id":"right","project_id":"p2"},{"task_id":"third","project_id":"p2"}]},
            {"id":"project:p2","kind":"project","project_id":"p2"},
            {"id":"task:five","kind":"task","tasks":[{"task_id":"five","project_id":"p1"}]}]}`
	}
	rapidSwitch := strings.HasPrefix(deletedSide, "rapid-")
	releaseSwitch := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (rapidSwitch || deleteDuringSwitch || moveDuringSwitch || shortcutDuringSwitch) && r.URL.Path == "/tasks" && r.URL.Query().Get("project_id") == "p2" {
			select {
			case <-releaseSwitch:
			case <-r.Context().Done():
				return
			case <-time.After(10 * time.Second):
				http.Error(w, "switch timed out", 504)
				return
			}
			if strings.HasSuffix(deletedSide, "-failure") {
				http.Error(w, "Project unavailable", 503)
				return
			}
		}
		if deletedSide == "failed-switch" && r.URL.Path == "/tasks" && r.URL.Query().Get("project_id") == "p2" {
			http.Error(w, "Project unavailable", 503)
			return
		}
		if resumeFollowup && r.Method == http.MethodPost && r.URL.Path == "/tasks/left/thread" {
			if err := components.TaskThreadFollowupResponse("Question", "followup", nil, "p1", models.Execution{ID: "followup", TaskID: "left", Status: models.ExecRunning}).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if settingsMove && r.URL.Path == "/events/ws" {
			conn, err := websocket.Accept(w, r, nil)
			if err != nil {
				return
			}
			defer conn.CloseNow()
			ctx := r.Context()
			if wsjson.Write(ctx, conn, map[string]string{"event": "ready"}) != nil {
				return
			}
			for {
				var cmd struct {
					ID   string `json:"id"`
					Op   string `json:"op"`
					Task string `json:"task_id"`
				}
				if wsjson.Read(ctx, conn, &cmd) != nil {
					return
				}
				if cmd.Op != "live" || cmd.Task != rightID {
					continue
				}
				select {
				case <-notifyMove:
				case <-ctx.Done():
					return
				case <-time.After(30 * time.Second):
					return
				}
				data := map[string]any{"type": "task_board_updated", "project_id": "p2", "task_id": rightID, "task_moved": true}
				if wsjson.Write(ctx, conn, map[string]any{"event": "task_board_updated", "id": cmd.ID, "data": data}) != nil {
					return
				}
			}
		}
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		if offline && r.URL.Query().Get("task_pane") == "1" && r.URL.Query().Get("project_id") == remoteProject {
			mu.Lock()
			ready := catalogReady
			mu.Unlock()
			if !ready {
				if err := layout.ServerWaitingContent("Remote").Render(r.Context(), w); err != nil {
					t.Error(err)
				}
				return
			}
		}
		if offline && r.URL.Path == "/tasks/presence" && r.URL.Query().Get("project_id") == remoteProject {
			mu.Lock()
			missing := retired
			mu.Unlock()
			if missing {
				fmt.Fprint(w, `{"missing":["third"]}`)
			} else {
				fmt.Fprint(w, `{"missing":[]}`)
			}
			return
		}
		if (sidebarHandoff || offline) && r.URL.Path == "/ui/project-catalog" {
			mu.Lock()
			ready := catalogReady
			mu.Unlock()
			catalog := projects
			if ready {
				catalog = append(catalog, models.Project{ID: remoteProject, Name: "Remote project"})
			}
			if err := layout.ProjectCatalog(catalog, r.URL.Query().Get("current")).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Path == "/ui/preferences" {
			var data struct {
				Workspace json.RawMessage `json:"workspace_tabs"`
				Pinned    []string        `json:"pinned_project_ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&data); err != nil {
				t.Error(err)
			}
			mu.Lock()
			if data.Pinned != nil {
				pinned = data.Pinned
			}
			if len(data.Workspace) > 0 {
				saved = string(data.Workspace)
			}
			mu.Unlock()
			w.WriteHeader(204)
			return
		}
		if r.URL.Path == "/breadcrumb-selectors/tasks" && deletedSide == "last-visited" {
			for _, id := range []string{"left", "right", "third"} {
				fmt.Fprintf(w, `<a data-breadcrumb-selector-option href="/tasks/%s?project_id=p1"></a>`, id)
			}
			return
		}
		if r.URL.Path == "/tasks/sidebar" {
			project, rows := "p1", tasks
			if sidebarHandoff && r.URL.Query().Get("project_id") == remoteProject {
				project = remoteProject
				rows = []models.Task{tasks[1]}
				rows[0].ID, rows[0].ProjectID = movedID, remoteProject
			}
			if (deletedSide == "split-sidebar" || deletedSide == "single-sidebar") && r.URL.Query().Get("project_id") == "p2" {
				project = "p2"
				rows = []models.Task{{ID: "other", ProjectID: "p2", Title: "Other project", Category: models.CategoryActive, Status: models.StatusCompleted}}
			}
			var menus map[string]templ.Component
			if deletedSide == "sidebar-edit" || taskMenu {
				menus = map[string]templ.Component{}
				for _, row := range rows {
					menus[row.ID] = components.TaskListMenuItems(row)
				}
			}
			if err := layout.TaskListPanelContent(project, layout.TaskListGroups(rows), menus).Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if r.URL.Path == "/tasks/third" && r.Header.Get("HX-Request") == "true" {
			mu.Lock()
			hold := holdThird
			holdThird = false
			mu.Unlock()
			if hold {
				close(thirdStarted)
				select {
				case <-r.Context().Done():
					close(thirdCanceled)
				case <-time.After(5 * time.Second):
					t.Error("project navigation was not canceled")
				}
				return
			}
		}
		var task *models.Task
		for i := range tasks {
			changesPath := "/tasks/" + tasks[i].ID + "/changes"
			if (deletedSide == "swarm-diff-reload" || deletedSide == "project-visit" || deletedSide == "explorer" || deletedSide == "settings" || deletedSide == "settings-move-retained") && (r.URL.Path == changesPath || r.URL.Path == changesPath+"/file") {
				id := tasks[i].ID
				if deletedSide == "project-visit" && id == "third" && r.URL.Path == changesPath {
					select {
					case <-releaseChanges:
					case <-r.Context().Done():
						return
					}
				}
				diff := fmt.Sprintf("diff --git a/%[1]s.go b/%[1]s.go\n--- a/%[1]s.go\n+++ b/%[1]s.go\n@@ -0,0 +1,100 @@\n%s", id, strings.Repeat("+added\n", 100))
				var changes templ.Component = TaskChangesContent(diff, id, nil)
				if r.URL.Path == changesPath+"/file" {
					file := components.ParseDiffOutput(diff)[0]
					view := r.URL.Query().Get("view")
					changes = components.DiffChunk(components.DiffFileChunks(file, view), 0, view, id, nil, 0, components.DiffFileRevision(file, nil))
				}
				if err := changes.Render(components.WithTaskPane(r.Context()), w); err != nil {
					t.Error(err)
				}
				return
			}
			if r.URL.Path == "/tasks/"+tasks[i].ID || (deletedSide == "evicted-pane" && tasks[i].ID == "third" && r.URL.Path == "/tasks/third/thread") {
				task = &tasks[i]
			}
		}
		if deletedSide == "evicted-pane" && r.URL.Query().Has("waiting") {
			if err := layout.ServerWaitingContent("Remote Mac").Render(r.Context(), w); err != nil {
				t.Error(err)
			}
			return
		}
		if deletedSide == "evicted-pane" && r.URL.Query().Has("truncated") {
			w.Header().Set("Content-Length", "50000")
			w.WriteHeader(http.StatusOK)
			fmt.Fprint(w, "<div>")
			w.(http.Flusher).Flush()
			time.Sleep(100 * time.Millisecond)
			return
		}
		if moveDuringDrag && r.URL.Path == "/tasks/"+remoteID {
			moved := moving
			moved.ID, moved.ProjectID = remoteID, remoteProject
			task = &moved
		}
		if deletedSide == "handoff" || sidebarHandoff || external || settingsMove {
			moved := tasks[1]
			moved.ID, moved.ProjectID = movedID, "r-bbbbbbbbbbbbbbbb-p2"
			mu.Lock()
			isRetired := retired
			mu.Unlock()
			if (isRetired && (moveDuringSwitch || strings.HasPrefix(deletedSide, "external-inactive")) || strings.HasSuffix(deletedSide, "-reconnect") && r.Header.Get("X-Test-Reconnect") == "1") && r.URL.Path == "/tasks/presence" && r.URL.Query().Get("project_id") == "p2" {
				fmt.Fprintf(w, `{"missing":[],"moved":{%q:{"task_id":%q,"project_id":%q}}}`, rightID, movedID, moved.ProjectID)
				return
			}
			if (strings.HasSuffix(deletedSide, "-retirement") || (settingsMove || moveDuringSwitch) && isRetired) && r.URL.Path == "/tasks/"+rightID+"/detail-status" || isRetired && r.URL.Path == "/tasks/"+rightID {
				w.Header().Set("X-Task-Location", "/tasks/"+movedID+"?tab=chat")
				w.Header().Set("X-Task-Location-Source", rightID)
				w.Header().Set("X-Task-Handoff-Project", moved.ProjectID)
				w.Header().Set("HX-Reswap", "none")
				return
			}
			if r.URL.Path == "/tasks/right/thread" && r.Method == http.MethodPost {
				w.Header().Set("X-Task-Handoff-URL", "/tasks/"+moved.ID+"?tab=chat")
				w.Header().Set("X-Task-Handoff-Project", moved.ProjectID)
				w.Header().Set("X-Task-Handoff-Accepted", "true")
				w.Header().Set("HX-Reswap", "none")
				return
			}
			if r.URL.Path == "/tasks/"+moved.ID {
				if r.URL.Query().Get("project_id") != moved.ProjectID {
					t.Error("wrong project for moved task")
				}
				task = &moved
			}
		}
		if r.Method == http.MethodDelete && task != nil {
			if r.Header.Get("X-Task-Pane") != "1" {
				t.Error("pane deletion missing pane header")
			}
			trigger, _ := json.Marshal(map[string]any{"taskDeleted": map[string]string{"type": "task_deleted", "task_id": task.ID, "project_id": task.ProjectID}})
			w.Header().Set("HX-Trigger", string(trigger))
			w.WriteHeader(http.StatusOK)
			return
		}
		var content templ.Component = templ.ComponentFunc(func(ctx context.Context, w io.Writer) error {
			_, err := fmt.Fprint(w, `<div data-project-page>Project task board</div>`)
			if err == nil && deletedSide == "project-visit" && r.URL.Path == "/tasks" {
				if err := historyExecutionCard(models.HistoryExecution{ProjectID: "p1", Execution: models.Execution{TaskID: "third", Status: models.ExecCompleted}, TaskTitle: "Third"}, "p1").Render(ctx, w); err != nil {
					return err
				}
				if err := upcomingTaskCard(models.UpcomingTask{Task: models.Task{ID: "third", ProjectID: "p1", Title: "Third", Category: models.CategoryActive}}, "p1").Render(ctx, w); err != nil {
					return err
				}
				taskURL := automationLiveNodeTaskURL(models.AutomationLiveNode{ID: "n", NodeType: models.AutomationNodeAgentTask}, []models.AutomationResourceSummary{{NodeID: "n", ResourceType: "task", ResourceID: "third"}}, "p1", "origin", "Build & review")
				if _, err := fmt.Fprintf(w, `<a href="%[1]s" hx-get="%[1]s" hx-target="#main-content" hx-push-url="true" onclick="event.preventDefault();event.stopImmediatePropagation();window.openVibelyNavigate(this.getAttribute('href'));return false;" data-automation-node-task>Open task</a>`, html.EscapeString(taskURL)); err != nil {
					return err
				}
				// Saved Logs URLs still open Chat after removal of the swarm row's Logs link.
				fmt.Fprint(w, `<a href="/tasks/third?tab=thread&amp;from=tasks" hx-get="/tasks/third?tab=thread&amp;from=tasks" hx-target="#main-content" hx-push-url="true">Saved Logs link</a>`)
				return components.SwarmDetails(models.Task{SwarmChildren: []models.Task{{
					ID: "third", Title: "Third", ProjectID: "p1", Status: models.StatusCompleted, WorktreeBranch: "worker",
				}}}).Render(ctx, w)
			}
			return err
		})
		ctx := r.Context()
		if task != nil {
			if r.URL.Query().Get("task_pane") == "1" {
				ctx = components.WithTaskPane(ctx)
			}
			var executions []models.Execution
			if deletedSide == "evicted-pane" || deletedSide == "project-visit" || deletedSide == "split-sidebar" || deletedSide == "split-mention" {
				executions = []models.Execution{{ID: "exec-" + task.ID, TaskID: task.ID, Status: models.ExecCompleted, PromptSent: "Prompt", Output: "Answer for " + task.ID, StartedAt: time.Unix(1, 0)}}
			}
			var goal *models.TaskGoal
			var schedules []models.Schedule
			if deletedSide == "evicted-pane" && task.ID == "third" {
				paneTask := *task
				task = &paneTask
				task.Prompt = "Original prompt"
				goal = &models.TaskGoal{TaskID: task.ID, GoalID: "g", Objective: "Original goal", Status: models.TaskGoalStatusActive}
				if r.URL.Query().Has("updated") || r.URL.Path == "/tasks/third/thread" {
					if r.URL.Query().Has("chain") {
						task.ChainConfig = `{"enabled":true,"trigger":"on_planning_complete"}`
						task.Prompt = "Revised prompt"
						task.GitAutoAction = models.GitMerge
					}
					goal.Objective, goal.Status = "Updated goal", models.TaskGoalStatusPaused
					schedules = []models.Schedule{{ID: "weekly", TaskID: task.ID, RepeatType: "weekly", RepeatInterval: 1, RunAt: time.Unix(1, 0)}}
					executions[0].ID = "new-answer"
					// Keep the transcript scrollable even when a refresh rebuilds its rows.
					executions[0].Output = "Updated answer" + strings.Repeat("\n\nA long paragraph in the same conversation.", 70)
				}
				if r.URL.Path == "/tasks/third/thread" {
					if err := components.TaskThreadSocketView(task, executions, nil, nil, nil, false, 5, map[string]bool{}).Render(ctx, w); err != nil {
						t.Error(err)
					}
					return
				}
				for i := 1; i <= 6; i++ {
					earlier := executions[0]
					earlier.ID = fmt.Sprintf("earlier-%d", i)
					earlier.Output = fmt.Sprintf("Earlier answer %d", i)
					executions = append([]models.Execution{earlier}, executions...)
				}
			}
			if deletedSide == "split-sidebar" {
				executions[0].Output = strings.Repeat("Long paragraph.\n\n", 60) + executions[0].Output
			}
			if deletedSide == "project-visit" && task.ID == "left" {
				// Enough rows to virtualize the prompt above the visible answer.
				executions[0].Output = strings.Repeat("Earlier answer.\n\n[Using tool: shell | echo example]\n[Tool shell done]\nresult\n[/Tool]\n", 60) + strings.Repeat("Long response paragraph.\n\n", 70) + executions[0].Output
			}
			thread := components.TaskThreadView(task, executions, nil, nil, nil, nil, false, 30)
			content = TaskDetailContent(task, goal, nil, schedules, nil, nil, nil, "chat", nil, thread)
		} else if offline && r.URL.Path == "/automations/auto1/builder" {
			page := models.AutomationBuilderPage{AutomationID: "auto1", Source: "blank", YAML: "schema_version: 1\nname: Original\n"}
			page.Result.Candidate = models.AutomationDraftCandidate{SchemaVersion: 1, Name: "Original", AutomationType: "custom", AdapterKey: "custom"}
			content = AutomationBuilderContent(page, remoteProject)
		} else if r.URL.Path == "/tasks/new" {
			ctx = layout.WithDesktopMode(ctx, desktop)
			content = NewTaskContent(&projects[0], nil, nil, projects...)
		} else if r.URL.Path == "/alerts" && deletedSide == "project-visit" {
			id := "third"
			content = AlertsContent([]models.AlertSummary{{ID: "linked", ProjectID: "p1", TaskID: &id, Title: "Follow up", Type: models.AlertTaskNeedsFollowup, Severity: models.SeverityWarning}}, "p1", 1)
		} else if r.URL.Path == "/themes" {
			content = ThemesContent(nil)
		} else if r.URL.Path != "/schedule" && r.URL.Path != "/tasks" && r.URL.Path != "/analytics" && r.URL.Path != "/" {
			w.WriteHeader(204)
			return
		}
		if r.Header.Get("HX-Request") == "true" {
			// Navigation can abort an obsolete HTMX response while it is being written.
			if err := content.Render(ctx, w); err != nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
				t.Error(err)
			}
			return
		}
		mu.Lock()
		state, pinnedIDs := saved, pinned
		mu.Unlock()
		prefs := layout.UIPreferences{PinnedProjectIDs: pinnedIDs, WorkspaceTabs: state}
		if offline {
			prefs.WorkspaceAvailability = &layout.WorkspaceAvailability{LocalProjects: []models.ProjectAPIItem{{ID: "p1"}, {ID: "p2"}}, WaitingServers: []string{"bbbbbbbbbbbbbbbb"}}
		}
		ctx = layout.WithUIPreferences(ctx, prefs)
		if (external || settingsMove || deletedSide == "handoff") && strings.Contains(state, remoteProject) {
			// Reload after a successful move includes the connected destination.
			ctx = layout.WithRemoteServers(ctx, []layout.RemoteServer{{ID: "bbbbbbbbbbbbbbbb", Name: "Remote", Projects: []layout.RemoteProject{{ID: remoteProject, Name: "Remote project"}}}})
		}
		if deletedSide == "split-mention" {
			ctx = layout.WithSharedProjects(ctx, []layout.SharedProject{{ID: currentProject, Name: "Project one", Members: []layout.SharedMember{
				{ID: "p1", Name: "Project one", Machine: "Local"}, {ID: "r-1234567890abcdef-p1", Name: "Project one", Machine: "Remote"},
			}}})
		}
		if err := layout.Base("Workspace tabs", projects, currentProject).Render(templ.WithChildren(ctx, content), w); err != nil {
			t.Error(err)
		}
	}))
	defer server.Close()
	runComposerFocusCDP(t, chrome, server.URL+startURL, "workspace-tab-bar", func(b *composerFocusCDP) {
		resize := func(width int) {
			b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": width, "height": 1000, "deviceScaleFactor": 1, "mobile": false}, nil)
		}
		resize(1800)
		b.waitFor("sidebar and typed strip ready", fmt.Sprintf(`String(!!window.openVibelyTaskTabs && document.querySelectorAll('[data-task-list-row]').length===%d)`, len(tasks)), "true")
		if offline {
			refresh := func(connected bool) {
				mu.Lock()
				catalogReady = connected
				mu.Unlock()
				b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed'));'refresh'`)
			}
			b.evaluate(`sessionStorage.setItem('openvibely.project-location.p1','/tasks?project_id=p1');
				window.strip=()=>Array.from(document.querySelectorAll('#desktop-project-titlebar [role=tab]'), t=>t.dataset.workspaceTab||t.dataset.projectTab).join(',');
				window.panes=()=>Array.from(document.querySelectorAll('[data-task-pane-slot]:not([hidden]) [data-task-pane]'), p=>p.dataset.taskId).join(',');'watch'`)
			if deletedSide == "offline-close" {
				b.evaluate(`sessionStorage.setItem('openvibely.project-location.p2','/tasks?project_id=p2');'ready'`)
				refresh(true)
				b.waitFor("remote tasks available", `strip()`, "p1,pair,single,"+remoteProject+",both,p2")
				b.click(`[data-workspace-tab=single]`)
				b.waitFor("remote task active", `panes()`, "third")
				refresh(false)
				b.waitFor("hidden project and split to the right", `strip()`, "p1,pair,single,p2")
				b.click(`[data-close-workspace-task=third]`)
				b.waitFor("skip hidden neighbors to the right", `strip()+'|'+openVibelyTaskTabs.snapshot().selected+'|'+location.search`, "p1,pair,p2|project:p2|?project_id=p2")
				refresh(true)
				b.waitFor("restore skipped tabs in place", `strip()`, "p1,pair,"+remoteProject+",both,p2")
				b.click(`[data-workspace-tab=both]`)
				b.waitFor("remote split active", `panes()`, "four,five")
				b.evaluate(`document.querySelector('[data-close-project=p2]').click();'close'`)
				refresh(false)
				b.waitFor("no visible tab to the right", `strip()`, "p1,pair,both")
				b.click(`[data-close-workspace-task=four]`)
				b.waitFor("keep remaining side selected", `panes()`, "five")
				b.click(`[data-close-workspace-task=five]`)
				b.waitFor("go left to the visible side of the mixed split", `strip()+'|'+new URL(location.href).searchParams.get('workspace_task')`, "p1,pair|left")
				return
			}
			const local = "p1,pair,p2"
			const connected = "p1,single,pair,both,p2,r-bbbbbbbbbbbbbbbb-p2"
			b.waitFor("offline owners hidden at launch", `strip()`, local)
			b.waitFor("offline focused pane offers retry beside local editor", `String(panes()==='left' && !!document.querySelector('[data-task-pane-slot=right] [role=alert]') && !!document.querySelector('.workspace-paired-tab[aria-selected=true]') && new URL(location.href).searchParams.get('workspace_task')==='right')`, "true")
			b.evaluate(`window.draft=document.querySelector('[data-task-pane-slot=left] [name=message]');draft.value='keep this draft';'ready'`)
			refresh(true)
			b.waitFor("restore saved order", `strip()`, connected)
			b.waitFor("restore pair", `panes()`, "right,left")
			b.evaluate(`window.remoteDraft=document.querySelector('[data-task-pane-slot=right] [name=message]');remoteDraft.focus();remoteDraft.value='keep remote';'focus'`)
			refresh(false)
			b.waitFor("hide inactive remote tasks again", `strip()`, local)
			require.Equal(t, "true", b.evaluate(`String(panes()==='right,left' && draft.offsetWidth>0 && draft.value==='keep this draft' && remoteDraft.offsetWidth>0 && remoteDraft.value==='keep remote' && !!document.querySelector('.workspace-paired-tab[aria-selected=true]'))`))
			refresh(true)
			b.waitFor("restore inactive remote tasks", `strip()`, connected)
			b.click(`[data-workspace-tab=single]`)
			b.waitFor("single remote selected", `panes()`, "third")
			b.evaluate(`window.singleEditor=document.querySelector('[data-task-pane-slot=third] [name=message]');window.singleURL=location.href;'ready'`)
			refresh(false)
			b.waitFor("keep active remote task and hide inactive offline sides", `strip()`, "p1,single,pair,p2")
			require.Equal(t, "true", b.evaluate(`String(singleEditor.offsetWidth>0 && location.href===singleURL && !!document.querySelector('[data-workspace-tab=single][aria-selected=true]') && !document.querySelector('.workspace-paired-tab'))`))
			b.click(`[data-project-tab=p1]`)
			b.waitFor("hide remote task once inactive", `String(!!document.querySelector('[data-project-page]') && strip()==='p1,pair,p2' && openVibelyTaskTabs.snapshot().selected==='project:p1')`, "true")
			b.click(`[data-workspace-tab=pair]`)
			b.waitFor("selecting remaining side focuses local editor and shows both drafts", `String(panes()==='right,left' && draft.value==='keep this draft' && remoteDraft.value==='keep remote' && new URL(location.href).searchParams.get('workspace_task')==='left' && !!document.querySelector('.workspace-paired-tab[aria-selected=true]'))`, "true")
			b.click(`[data-project-tab=p1]`)
			b.waitFor("mixed split hides offline side again", `String(!!document.querySelector('[data-project-page]') && !document.querySelector('.workspace-paired-tab'))`, "true")
			refresh(true)
			b.waitFor("return without stealing selection", `String(!!document.querySelector('[data-project-page]') && strip()==='`+connected+`')`, "true")
			b.evaluate(`sessionStorage.setItem('openvibely.project-location.` + remoteProject + `','/automations/auto1/builder?project_id=` + remoteProject + `');'ready'`)
			b.click(`[data-project-tab="` + remoteProject + `"]`)
			b.waitFor("remote editor open", `String(!!document.querySelector('#automation-builder')?.hasUnsavedAutomationChanges && !openVibelyNavigationSelectionURL())`, "true")
			b.evaluate(`window.editor=document.getElementById('automation-builder');window.editorURL=location.href;
				const field=editor.querySelector('[data-automation-name]');field.value='Unsaved';field.dispatchEvent(new Event('input',{bubbles:true}));'edited'`)
			require.Equal(t, "true", b.evaluate(`String(editor.hasUnsavedAutomationChanges())`))
			edited := `String(editor.isConnected && editor.querySelector('[data-automation-name]').value==='Unsaved' && location.href===editorURL && !!document.querySelector('[data-project-tab="` + remoteProject + `"][aria-selected=true]'))`
			refresh(false)
			b.waitFor("only active remote project remains", `strip()`, local+","+remoteProject)
			require.Equal(t, "true", b.evaluate(edited))
			// The active project's subscription stays open while a background task is deleted offline.
			require.Equal(t, "true", b.evaluate(`String(openVibelyTaskTabs.hasTask('third'))`))
			mu.Lock()
			retired = true
			mu.Unlock()
			const afterDeletion = "p1,pair,both,p2,r-bbbbbbbbbbbbbbbb-p2"
			refresh(true)
			b.waitFor("only surviving remote tasks return", `strip()`, afterDeletion)
			require.Equal(t, "false", b.evaluate(`String(openVibelyTaskTabs.hasTask('third'))`))
			require.Equal(t, "true", b.evaluate(edited))
			refresh(false)
			b.waitFor("remote project still selected", `strip()`, local+","+remoteProject)
			b.evaluate(`document.body.dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowRight',metaKey:true,shiftKey:true,bubbles:true,cancelable:true}));'next'`)
			b.waitFor("leaving prompts before discarding", `String(document.getElementById('app_confirm_modal').open)`, "true")
			b.click(`#app_confirm_modal [data-confirm-accept]`)
			b.waitFor("offline project hidden once inactive", `String(strip()==='p1,pair,p2' && location.search==='?project_id=p1' && !!document.querySelector('[data-project-tab=p1][aria-selected=true]'))`, "true")
			refresh(true)
			b.waitFor("reconnected project stays in the background", `String(strip()==='`+afterDeletion+`' && openVibelyTaskTabs.snapshot().selected==='project:p1')`, "true")
			// Leave just one local project. Explicitly closing the offline project must unpin it.
			b.evaluate(`document.querySelector('[data-close-project=p2]').click();'close'`)
			b.click(`[data-project-tab="` + remoteProject + `"]`)
			b.waitFor("remote project active", `String(!!document.querySelector('[data-project-tab="`+remoteProject+`"][aria-selected=true]') && !openVibelyNavigationSelectionURL())`, "true")
			refresh(false)
			b.waitFor("active offline project and one local project", `strip()`, "p1,pair,"+remoteProject)
			b.click(`[data-close-project="` + remoteProject + `"]`)
			b.waitFor("local project active after close", `String(location.search==='?project_id=p1' && !openVibelyNavigationSelectionURL())`, "true")
			refresh(true)
			b.waitFor("remote tasks return without the closed project tab", `strip()`, "p1,pair,both")
			require.Equal(t, "true", b.evaluate(`String(document.querySelector('[data-close-project=p1]').disabled)`))
			b.click(`[data-workspace-tab=both]`)
			b.waitFor("both remote conversations loaded", `panes()`, "four,five")
			refresh(false)
			b.waitFor("fully offline split remains selected", `String(panes()==='four,five' && strip()==='p1,pair,both' && !!document.querySelector('[data-workspace-tab=both][aria-selected=true]') && !openVibelyTaskTabs.liveProjects().has('`+remoteProject+`'))`, "true")
			b.reload()
			b.waitFor("offline reload keeps both retry panes selected", `String(typeof strip==='undefined' && !!document.querySelector('[data-workspace-tab=both][aria-selected=true]') && document.querySelectorAll('[data-task-pane-slot] [role=alert]').length===2)`, "true")
			b.click(`[data-project-tab=p1]`)
			b.waitFor("fully offline split hides once inactive", `String(!!document.querySelector('[data-project-tab=p1][aria-selected=true]') && !document.querySelector('[data-workspace-tab=both]'))`, "true")
			refresh(true)
			b.waitFor("inactive split returns without stealing focus", `String(!!document.querySelector('[data-workspace-tab=both].workspace-paired-tab[aria-selected=false]') && !!document.querySelector('[data-project-tab=p1][aria-selected=true]'))`, "true")
			return
		}
		if deletedSide == "split-mention" {
			b.click(`[data-workspace-tab="task:left"]`)
			b.waitFor("shared project split with a task mention", `String(document.getElementById('project-selector').value==='`+currentProject+`' && document.querySelectorAll('[data-task-pane]').length===2 && document.querySelector('[data-task-thread-view] [data-task-mention=right]')?.checkVisibility({visibilityProperty:true}))`, "true")
			require.Equal(t, "false", b.evaluate(`String(openVibelyTaskTabs.openTaskLink('/tasks/right?project_id=p2'))`))
			b.evaluate(`window.originalPanes=[...document.querySelectorAll('[data-task-pane]')];'ready'`)
			// Cold transcripts mount their links before hydration reveals them.
			const mention = `[data-task-thread-view] [data-task-mention=right]`
			b.waitFor("visible mention after transcript hydration", `String(document.querySelector('`+mention+`')?.checkVisibility({visibilityProperty:true}))`, "true")
			b.click(mention)
			b.waitFor("mention focuses the other pane", `new URLSearchParams(location.search).get('workspace_task') || location.pathname`, "right")
			require.Equal(t, "true", b.evaluate(`String(openVibelyTaskTabs.snapshot().selected==='task:left' && originalPanes.every(p=>p.offsetWidth>0) &&
				openVibelyTaskWorkspaces.current()===taskWorkspaceFor(originalPanes.find(p=>p.dataset.taskId==='right')) &&
				new URLSearchParams(location.search).get('project_id')==='`+currentProject+`')`))
			// Opening a link in a new tab uses its href without running click handlers.
			require.Equal(t, "true", b.evaluate(`originalPanes.every(p => {
				const link = p.querySelector('[id^=task-back-btn]');
				const rail = document.querySelector('a[data-nav-base="/tasks"]');
				return link.href === rail.href && link.getAttribute('hx-get') === rail.getAttribute('hx-get');
			}).toString()`))
			b.click(`[data-task-pane][data-task-id=right] [id^=task-back-btn]`)
			b.waitFor("Tasks breadcrumb opens the board", `String(!!document.querySelector('[data-project-page]') && !location.search.includes('workspace_tab'))`, "true")
			require.Equal(t, currentProject, b.evaluate(`new URLSearchParams(location.search).get('project_id')`))
			return
		}
		if rapidSwitch || deletedSide == "failed-switch" {
			b.evaluate(`window.switchErrors=[];window.showToast=message=>switchErrors.push(message);'watch'`)
		}
		if deletedSide == "rapid-cycle" {
			// Interrupt the project request while p1's Analytics page is still displayed.
			b.evaluate(`sessionStorage.setItem('openvibely.project-location.p2','/tasks?project_id=p2');
                window.stepTab=key=>document.body.dispatchEvent(new KeyboardEvent('keydown',{key,metaKey:true,shiftKey:true,bubbles:true,cancelable:true}));
                document.querySelector('[data-project-tab=p2]').click();'switch'`)
			b.waitFor("second project loading", `String(openVibelyNavigationSelectionURL()?.includes('project_id=p2'))`, "true")
			b.evaluate(`stepTab('ArrowLeft');'interrupt'`)
			b.waitFor("split selected", `String(openVibelyTaskTabs.snapshot().selected==='task:right' && !!document.querySelector('[data-task-pane][data-task-id=right]') && !window.openVibelyProtectedProjectID)`, "true")
			const focusedComposer = `document.activeElement.matches('[name=message]') ? document.activeElement.closest('[data-task-pane-slot]')?.dataset.taskPaneSlot : ''`
			b.waitFor("initial split composer focus", focusedComposer, "right")
			close(releaseSwitch)
			for _, id := range []string{"project:p2", "task:five", "project:p1", "task:left", "task:four", "task:right"} {
				b.evaluate(`stepTab('ArrowRight');'next'`)
				b.waitFor("keyboard reaches "+id, `openVibelyTaskTabs.snapshot().selected`, id)
				if id == "project:p2" {
					b.waitFor("second project board", `location.pathname+location.search`, "/tasks?project_id=p2")
				}
				if id == "project:p1" {
					b.waitFor("first project remembers Analytics", `location.pathname+location.search`, "/analytics?project_id=p1")
				}
			}
			b.waitFor("return to cached split composer", focusedComposer, "right")
			b.click(`[data-workspace-tab="task:left"]`)
			b.waitFor("single task composer focus", focusedComposer, "left")
			b.click(`[data-workspace-tab="task:right"]`)
			b.waitFor("click back to cached split composer", focusedComposer, "right")
			// The last selection can still be uploading when Chrome is torn down.
			b.waitFor("final project preferences acknowledged", `String(!Object.keys(localStorage).some(key => key.includes(".project-preference-outbox.")))`, "true")
			require.Equal(t, "[]", b.evaluate(`JSON.stringify(switchErrors)`))
			return
		}
		if rapidSwitch {
			b.evaluate(`sessionStorage.setItem('openvibely.project-location.p2','/tasks?project_id=p2');
                window.nextTab=()=>document.body.dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowRight',metaKey:true,shiftKey:true,bubbles:true,cancelable:true}));
                document.querySelector('#project-selector').addEventListener('change',e=>e.detail.navigation.then(ok=>window.switched=String(ok)),{once:true});
                nextTab();'switch'`)
			b.waitFor("project request in flight", `String(openVibelyNavigationSelectionURL()?.includes('project_id=p2'))`, "true")
			b.evaluate(`nextTab();'move on'`)
			b.waitFor("project switch superseded", `String(window.switched)`, "false")
			close(releaseSwitch)
			b.waitFor("task tab owns navigation", `String(openVibelyTaskTabs.snapshot().selected==='task:left' && document.querySelector('#project-selector').value==='p1' && !window.openVibelyProtectedProjectID && !!document.querySelector('[data-task-pane][data-task-id=left]'))`, "true")
			require.Equal(t, "[]", b.evaluate(`JSON.stringify(switchErrors)`))
			return
		}
		if taskMenu {
			const menu = `[data-task-list-context-menu] `
			open := func(id string) {
				b.evaluate(`document.querySelector('[data-task-list-row=` + id + `]').dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,cancelable:true,clientX:100,clientY:140}));'open'`)
				b.waitFor("menu visible", `String(document.activeElement.matches('`+menu+`> ul'))`, "true")
			}
			side := strings.TrimPrefix(deletedSide, "task-menu-")
			if side == "left" {
				open("left")
				b.click(menu + `[data-tab-action=open]`)
				b.waitFor("task tab selected", `window.openVibelyTaskTabs.snapshot().selected`, "task:left")
			} else {
				b.click(`[data-task-list-row=left]`)
				b.waitFor("ordinary task in project", `location.pathname`, "/tasks/left")
			}
			b.waitFor("foreground conversation", `window.openVibelyTaskTabs.currentConversation()?.task_id || ''`, "left")
			open("right")
			b.click(menu + `[data-tab-group=split] > button`)
			b.click(`[data-menu-submenu-portaled=true] [data-tab-action=` + side + `]`)
			const order = `Array.from(document.querySelectorAll('[data-task-pane-slot]:not([hidden])'),el=>el.dataset.taskPaneSlot).join(',')`
			initial, swapped := "left,right", "right,left"
			if side == "left" {
				initial, swapped = swapped, initial
			}
			b.waitFor("split placement", order, initial)
			open("third")
			require.Equal(t, "false", b.evaluate(`String(!!document.querySelector('`+menu+`[data-tab-group=split]'))`))
			before := b.evaluate(`location.href`)
			b.click(menu + `[data-tab-action=background]`)
			b.waitFor("background tab added", `String(window.openVibelyTaskTabs.hasTask('third'))`, "true")
			require.Equal(t, before, b.evaluate(`location.href`))
			require.Equal(t, initial, b.evaluate(order))
			open("left")
			b.click(menu + `[data-tab-action=swap]`)
			b.waitFor("swapped", order, swapped)
			open("right")
			b.click(menu + `[data-tab-action=separate]`)
			b.waitFor("separated tabs and background task", `String(window.openVibelyTaskTabs.snapshot().tabs.filter(tab=>tab.kind==='task').length)`, "3")
			return
		}
		if deletedSide == "swarm-diff-reload" {
			const tree = `String(!!document.querySelector('[data-explorer-path="left.go"]'))`
			b.evaluate(`openVibelyTaskTabs.openTaskLink('/tasks/left?tab=changes&from=swarm-diff');'swarm diff'`)
			b.waitFor("pinned swarm diff", tree, "true")
			b.waitFor("initial board destination", `String(history.state.taskOrigin?.params.includes('from=swarm-diff'))`, "true")
			b.evaluate(`taskWorkspace.openThread();'thread'`)
			b.evaluate(`taskWorkspace.openChanges();'reopen'`)
			b.waitFor("thread diff", tree, "true")
			b.reload()
			b.waitFor("restored pinned diff", tree, "true")
			b.click(`#changes-explorer-host .explorer-back`)
			b.waitFor("back to pinned worker thread", `String(new URLSearchParams(location.search).get('workspace_task')==='left' && document.querySelector('[data-task-pane-slot=left] [id^=tab-chat]')?.checkVisibility())`, "true")
			return
		}
		if deletedSide == "parked-inspector" {
			const thirdOpen = `String(!!document.querySelector('[data-task-pane-slot=third] [data-side-panel]')?.offsetWidth)`
			b.click(`[data-task-list-row=third]`)
			b.waitFor("sidebar task ready", `String(!!document.querySelector('[data-task-pane-slot=third] [data-side-panel-root]'))`, "true")
			b.click(`[data-task-pane-slot=third] [id^=task-details-opener]`)
			b.waitFor("sidebar details open", thirdOpen, "true")
			b.evaluateAwait(`window.openVibelyNavigate('/tasks?project_id=p1').then(()=>'done')`)
			b.waitFor("task list", `String(!!document.querySelector('[data-project-page]'))`, "true")
			b.click(`[data-task-list-row=left]`)
			b.waitFor("pinned task ready", `String(!!document.querySelector('[data-task-pane-slot=left] [data-side-panel-root]'))`, "true")
			// Allow resize observers on the parked task to run after each layout change.
			padding := func() string {
				return b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve(getComputedStyle(document.querySelector('[data-task-pane-group]')).paddingRight))))`)
			}
			require.Equal(t, "0px", padding())
			const toggle = `[data-task-pane-slot=left] [id^=task-details-opener]`
			b.click(toggle)
			require.NotEqual(t, "0px", padding())
			b.click(toggle)
			require.Equal(t, "0px", padding())
			b.click(`[data-task-list-row=third]`)
			b.waitFor("sidebar details restored", thirdOpen, "true")
			require.NotEqual(t, "0px", padding())
			return
		}
		if deletedSide == "sidebar-edit" {
			b.click(`[data-task-list-row=third]`)
			b.waitFor("third task", `location.pathname`, "/tasks/third")
			b.evaluate(`document.querySelector('[data-task-list-row=left]').dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,cancelable:true,clientX:100,clientY:140}));'open'`)
			const edit = `[data-task-list-context-menu] a[href*="tab=details"]`
			b.waitFor("Edit visible", `String(!!document.querySelector('`+edit+`')?.offsetWidth)`, "true")
			b.click(edit)
			b.waitFor("left task details", `String(location.pathname === '/tasks/left' && !!document.querySelector('[data-task-pane-slot=left] [data-side-panel]:not([hidden])'))`, "true")
			require.Equal(t, "false", b.evaluate(`String(document.querySelector('[data-task-list-context-menu]').hasAttribute('data-kanban-menu-open'))`))
			b.waitFor("menu backdrop released", `String(!!document.querySelector('#ov-menu-backdrop')?.offsetWidth)`, "false")
			return
		}
		if deletedSide == "sidebar-hover" {
			const hidden = `String(document.querySelector('.task-list-hovercard').hidden)`
			// A quick click must dismiss the preview even if the pointer stays put.
			b.click(`[data-task-list-row=left]`)
			b.waitFor("left task", `location.pathname`, "/tasks/left")
			require.Equal(t, "true", b.evaluateAwait(`new Promise(resolve => setTimeout(() => resolve(`+hidden+`), 650))`))

			const editor = `[data-task-pane-slot=left] [name=message]`
			b.waitFor("first sidebar task focus", `String(document.activeElement === document.querySelector('`+editor+`'))`, "true")
			b.typeText("hello")
			b.waitFor("sidebar task typing", `document.querySelector('`+editor+`').value`, "hello")

			b.click(`[data-task-list-row=left]`)
			b.waitFor("reselected sidebar task focus", `String(document.activeElement === document.querySelector('`+editor+`'))`, "true")

			// Let the next preview open before clicking the same spot.
			var center struct{ X, Y float64 }
			require.NoError(t, json.Unmarshal([]byte(b.evaluate(`(() => {const r = document.querySelector('[data-task-list-row=third]').getBoundingClientRect(); return JSON.stringify({X:r.left+r.width/2, Y:r.top+r.height/2})})()`)), &center))
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": center.X, "y": center.Y}, nil)
			b.waitFor("visible task preview", hidden, "false")
			b.click(`[data-task-list-row=third]`)
			b.waitFor("third task", `location.pathname`, "/tasks/third")
			require.Equal(t, "true", b.evaluate(hidden))
			return
		}
		// Revisit the earlier sidebar entry after its task has moved or been deleted.
		checkSidebarHistory := func(other, destination string) {
			for _, step := range []struct{ direction, id string }{
				{"back", other}, {"back", destination}, {"forward", other}, {"forward", destination},
			} {
				b.evaluate(`history.` + step.direction + `(); 'navigate'`)
				if step.id == "" {
					b.waitFor("deleted task returns to list", `String(location.pathname+location.search==='/tasks?project_id=p1' &&
						!!document.querySelector('[data-project-page]') &&
						!document.querySelector('[data-task-list-row][aria-current], [data-task-pane-slot]:not([hidden])'))`, "true")
					continue
				}
				project := "p1"
				if step.id == movedID {
					project = remoteProject
				}
				b.waitFor("history selects "+step.id, `String(location.pathname==='/tasks/`+step.id+`' &&
					new URLSearchParams(location.search).get('project_id')==='`+project+`' &&
					document.querySelector('#project-selector').value==='`+project+`' &&
					!!document.querySelector('[data-task-list-row="`+step.id+`"][aria-current]') &&
					!!document.querySelector('[data-task-pane-slot]:not([hidden]) form[hx-post^="/tasks/`+step.id+`/thread"] [name=message]')?.offsetWidth)`, "true")
			}
		}
		if sidebarDeletion {
			b.click(`[data-task-list-row=left]`)
			b.waitFor("sidebar task", `String(!!document.querySelector('[data-task-pane-slot=left] [data-task-pane]'))`, "true")
			// Reuse the mounted pane, so the current origin must win over its initial URL.
			b.evaluate(`openVibelyNavigate('/tasks/left?tab=chat&from=schedule&project_id=p1');'schedule'`)
			b.waitFor("schedule origin", `String(location.search.includes('from=schedule'))`, "true")
			if deletedSide == "sidebar-delete-tasks" {
				b.click(`[data-task-list-row=third]`)
				b.waitFor("intervening task", `location.pathname`, "/tasks/third")
				b.click(`[data-task-list-row=left]`)
				b.waitFor("sidebar origin", `String(location.search.includes('from=tasks'))`, "true")
			}
			b.evaluate(`taskPaneElement(document.querySelector('[data-task-pane][data-task-id=left]'),'delete-task-confirm-button').click();'delete'`)
			b.waitFor("return to list", `String(!!document.querySelector('[data-project-page]') && location.pathname !== '/tasks/left')`, "true")
			require.Equal(t, "/"+strings.TrimPrefix(deletedSide, "sidebar-delete-")+"?project_id=p1", b.evaluate(`location.pathname+location.search`))
			if deletedSide == "sidebar-delete-tasks" {
				checkSidebarHistory("third", "")
			}
			return
		}
		if deletedSide == "panel-retry" {
			b.click(`[data-task-list-row=left]`)
			b.waitFor("goal panel", `String(!!document.querySelector('[data-task-pane-slot=left] [id^=task-goal-panel]'))`, "true")
			b.evaluate(`window.panelReads=[];
                const snapshot=openVibelyLive.taskSnapshot;
                openVibelyLive.taskSnapshot=function(root,name,...args){
                    if(root.dataset.taskId!=='left' || !['goal','chain','schedule','reviews'].includes(name)) return snapshot.call(this,root,name,...args);
                    panelReads.push(name);
                    if(name!=='goal') return Promise.resolve({html:''});
                    if(panelReads.length===1) return Promise.reject(new Error('retries exhausted'));
                    const goal=taskPaneElement(root,'task-goal-panel').cloneNode(true);
                    goal.dataset.refreshed='yes';
                    return Promise.resolve({html:goal.outerHTML});
                };
                window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_goal_updated',task_id:'left',project_id:'p1'}}));'updated'`)
			for i := 0; i < 2; i++ {
				b.click(`[data-task-list-row=third]`)
				b.waitFor("other conversation", `String(!!document.querySelector('[data-task-pane-slot=third] [name=message]')?.offsetWidth)`, "true")
				require.Equal(t, fmt.Sprint(i+1), b.evaluate(`String(panelReads.length)`))
				b.click(`[data-task-list-row=left]`)
				b.waitFor("returned conversation", `String(!!document.querySelector('[data-task-pane-slot=left] [name=message]')?.offsetWidth)`, "true")
				require.Equal(t, "goal,goal", b.evaluate(`panelReads.join(',')`))
				b.waitFor("goal recovered", `String(!!document.querySelector('[data-task-pane-slot=left] [data-refreshed=yes]'))`, "true")
			}
			return
		}
		if sidebarHandoff {
			if deletedSide == "sidebar-handoff" {
				b.click(`[data-task-list-row=right]`)
				b.waitFor("original task", `location.pathname`, "/tasks/right")
				b.click(`[data-task-list-row=left]`)
				b.waitFor("intervening task", `location.pathname`, "/tasks/left")
			}
			b.click(`[data-task-list-row=right]`)
			b.waitFor("sidebar pane", `String(!!document.querySelector('[data-task-pane-slot=right] [name=message]')?.offsetWidth)`, "true")
			b.evaluate(`const form=document.querySelector('[data-task-server-switch][data-task-id=right]').closest('form');
htmx.ajax('POST','/tasks/right/thread',{source:form,target:form,swap:'none'});'move'`)
			b.waitFor("destination pane", `String(!!document.querySelector('[data-task-pane-slot="`+movedID+`"] [name=message]')?.offsetWidth)`, "true")
			require.Equal(t, remoteProject, b.evaluate(`new URLSearchParams(location.search).get('project_id')`))
			if deletedSide != "sidebar-handoff" {
				require.Equal(t, "p1", b.evaluate(`document.querySelector('#project-selector').value`))
				if deletedSide == "sidebar-handoff-navigated" {
					b.click(`[data-task-list-row=left]`)
					b.waitFor("different task", `location.pathname`, "/tasks/left")
				}
				mu.Lock()
				catalogReady = true
				mu.Unlock()
				b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed'));'refresh'`)
				b.waitFor("destination in catalog", `String(!!document.querySelector('#project-selector option[value="`+remoteProject+`"]'))`, "true")
				if deletedSide == "sidebar-handoff-navigated" {
					require.Equal(t, "p1", b.evaluate(`document.querySelector('#project-selector').value`))
					require.Equal(t, "/tasks/left", b.evaluate(`location.pathname`))
					return
				}
			}
			require.Equal(t, remoteProject, b.evaluate(`document.querySelector('#project-selector').value`))
			b.waitFor("destination sidebar", `String(!!document.querySelector('[data-task-list-row="`+movedID+`"]'))`, "true")
			if deletedSide == "sidebar-handoff" {
				checkSidebarHistory("left", movedID)
			}
			return
		}
		if deletedSide == "evicted-pane" {
			b.click(`[data-task-list-row=third]`)
			b.evaluate(`window.thirdPane=()=>document.querySelector('[data-task-pane-slot=third] [data-task-pane]');'ready'`)
			b.waitFor("initial pane", `String(!!thirdPane()?.querySelector('[name=message]')?.offsetWidth)`, "true")
			b.evaluate(`window.oldEditor=thirdPane().querySelector('[name=message]');oldEditor.focus();'edit'`)
			b.typeText("draft")
			b.click(`[data-workspace-tab="task:left"]`)
			b.waitFor("pinned sibling", `String(!!document.querySelector('[data-task-pane-slot=left] [name=message]')?.offsetWidth)`, "true")
			b.evaluate(`clearRenderedThreads();const realFetch=window.fetch;
                window.fetch=(input,options)=>{
                    const url=new URL(input,location.href);
                    if(url.pathname==='/tasks/third' && url.searchParams.has('task_pane')){
                        url.searchParams.set('updated','1');
                        if(window.updateChain) url.searchParams.set('chain','1');
                        window.paneRequests=(window.paneRequests||0)+1;
                        window.paneSignal=options.signal;
                        return new Promise(resolve=>window.resumePane=status=>{
                            if(status==='empty') return resolve(new Response(''));
                            if(status==='partial') return resolve(realFetch(url,options).then(async response=>{
                                const html=await response.text();
                                const end='</ov-editor>';
                                return new Response(html.slice(0,html.indexOf(end,html.indexOf('name="message"'))+end.length));
                            }));
                            if(status==='truncated' || status==='waiting') url.searchParams.set(status,'1');
                            resolve(status===503 ? new Response(null,{status}) : realFetch(url,options));
                        });
                    }
                    return realFetch(input,options);
                };'hold'`)
			require.Equal(t, "false", b.evaluate(`String(oldEditor.isConnected)`))
			b.click(`[data-task-list-row=third]`)
			b.waitFor("background request", `typeof window.resumePane`, "function")
			require.Equal(t, "draft", b.evaluate(`window.rebuilt=thirdPane()?.querySelector('[name=message]');rebuilt?.value || 'missing'`))
			b.waitFor("cached output before network", `String(thirdPane().querySelector('[data-chat-transcript]').innerText.includes('Answer for third'))`, "true")
			require.Equal(t, "5", b.evaluate(`String(thirdPane().querySelectorAll('[data-chat-transcript] > [data-execution-pair]').length)`))
			require.Equal(t, "true", b.evaluate(`String(thirdPane().querySelector('[data-earlier-loader]')?.getAttribute('hx-get').includes('before=earlier-4'))`))
			b.evaluate(`rebuilt.focus();rebuilt.setSelectionRange(5,5);'edit'`)
			b.typeText("!")
			require.Equal(t, "Original goal", b.evaluate(`window.goalButton=()=>thirdPane().querySelector('[data-detail-editor=goal]');goalButton().dataset.value`))
			// Leaving during the refresh cancels it. Returning must retry in place.
			b.click(`[data-workspace-tab="task:left"]`)
			require.Equal(t, "true", b.evaluate(`resumePane();delete window.resumePane;String(paneSignal.aborted)`))
			b.click(`[data-task-list-row=third]`)
			b.waitFor("rebuilt editor returns", `String(!!rebuilt.offsetWidth)`, "true")
			require.Equal(t, "2", b.evaluate(`String(paneRequests)`))
			require.Equal(t, "draft!", b.evaluate(`rebuilt.value`))
			// Both an unavailable server and a broken body after successful headers must preserve the editor.
			for i, failure := range []string{"503", "'truncated'"} {
				b.evaluate(`resumePane(` + failure + `);'unavailable'`)
				b.waitFor("failed refresh settled", `String(!document.querySelector('[data-task-pane-slot=third]').hasAttribute('aria-busy'))`, "true")
				require.Equal(t, "true", b.evaluate(`String(rebuilt.offsetWidth>0 && rebuilt.value==='draft!' && thirdPane().querySelector('[data-chat-transcript]').innerText.includes('Answer for third'))`))
				require.Equal(t, fmt.Sprint(2+i), b.evaluate(`String(paneRequests)`))
				b.click(`[data-workspace-tab="task:left"]`)
				b.click(`[data-task-list-row=third]`)
				b.waitFor("retry keeps editor", `String(rebuilt.offsetWidth>0 && rebuilt.value==='draft!')`, "true")
				require.Equal(t, fmt.Sprint(3+i), b.evaluate(`String(paneRequests)`))
			}
			b.evaluate(`resumePane('empty');'empty'`)
			b.waitFor("empty response handled", `String(paneRequests===5 || !rebuilt.isConnected)`, "true")
			require.Equal(t, "5", b.evaluate(`String(paneRequests)`))
			b.evaluate(`resumePane('empty');'empty again'`)
			b.waitFor("empty retry settled", `String(!document.querySelector('[data-task-pane-slot=third]').hasAttribute('aria-busy'))`, "true")
			require.Equal(t, "5", b.evaluate(`String(paneRequests)`))
			require.Equal(t, "true", b.evaluate(`String(rebuilt.offsetWidth>0 && rebuilt.value==='draft!' && thirdPane().querySelector('[data-chat-transcript]').innerText.includes('Answer for third'))`))
			b.click(`[data-workspace-tab="task:left"]`)
			b.click(`[data-task-list-row=third]`)
			b.waitFor("next visit retries empty refresh", `String(paneRequests)`, "6")
			b.evaluate(`resumePane('waiting');'offline'`)
			b.waitFor("server waiting response settled", `String(!document.querySelector('[data-task-pane-slot=third]').hasAttribute('aria-busy'))`, "true")
			require.Equal(t, "true", b.evaluate(`String(rebuilt.offsetWidth>0 && rebuilt.value==='draft!' && thirdPane().querySelector('[data-chat-transcript]').innerText.includes('Answer for third'))`))
			b.evaluate(`window.dispatchEvent(new Event('openvibely-servers-changed'));'reconnected'`)
			b.waitFor("reconnect refreshes in place", `String(paneRequests)`, "7")
			b.evaluate(`resumePane('partial');'incomplete'`)
			b.waitFor("incomplete refresh retries", `String(paneRequests)`, "8")
			require.Equal(t, "true", b.evaluate(`String(rebuilt.offsetWidth>0 && rebuilt.value==='draft!')`))
			require.Equal(t, "Original goal", b.evaluate(`goalButton().dataset.value`))
			b.evaluate(`window.originalChain=thirdPane().querySelector('[data-workspace-role=task-chain-panel]');
                thirdPane().querySelector('[data-schedule-open]').click();'open'`)
			b.waitFor("schedule editor open", `String(!!thirdPane().querySelector('[data-task-schedule-panel] dialog[open]'))`, "true")
			b.evaluate(`window.scheduleEditor=thirdPane().querySelector('[data-task-schedule-panel] dialog[open]');'ready'`)
			b.evaluate(`const snapshot=openVibelyLive.taskSnapshot;
                openVibelyLive.taskSnapshot=(view,mode,...args)=>mode==='thread' && view.dataset.taskId==='third'
                    ? realFetch('/tasks/third/thread?task_pane=1').then(async response=>({html:await response.text()}))
                    : snapshot.call(openVibelyLive,view,mode,...args);
                resumePane();'resume'`)
			b.waitFor("refreshed answer", `String(thirdPane()?.querySelector('[data-chat-transcript]')?.innerText.includes('Updated answer'))`, "true")
			require.Equal(t, "Updated goal:paused", b.evaluate(`goalButton().dataset.value+':'+goalButton().dataset.goalStatus`))
			require.Equal(t, "true", b.evaluate(`String(scheduleEditor.isConnected && scheduleEditor.open && originalChain.isConnected)`))
			b.evaluate(`scheduleEditor.close();'close'`)
			b.waitFor("new schedule after closing editor", `String(!!thirdPane().querySelector('[data-task-schedule-panel] [aria-label="Schedule enabled"]'))`, "true")
			require.Equal(t, "true", b.evaluate(`String(rebuilt.offsetWidth>0 && rebuilt.value==='draft!' && window._taskThreadDrafts['task-thread-draft-third']==='draft!')`))
			b.click(`[data-workspace-tab="task:left"]`)
			b.click(`[data-task-list-row=third]`)
			b.waitFor("refreshed pane returns", `String(!!rebuilt.offsetWidth)`, "true")
			require.Equal(t, "8", b.evaluate(`String(paneRequests)`))
			b.click(`[data-workspace-tab="task:left"]`)
			// A panel-only change must apply even when the transcript revision stays the same.
			b.evaluate(`clearRenderedThreads();delete window.resumePane;window.updateChain=true;'evict'`)
			b.click(`[data-task-list-row=third]`)
			b.waitFor("second background request", `typeof window.resumePane`, "function")
			require.Equal(t, "true", b.evaluate(`window.savedGoal=goalButton();window.savedThread=thirdPane().querySelector('[data-chat-transcript]');
                String(thirdPane().querySelector('[data-chain-card]').hidden)`))
			b.evaluate(`window.editPrompt=()=>thirdPane().querySelector('[data-detail-editor=prompt]').click();
                editPrompt();window.promptEditor=thirdPane().querySelector('dialog[open] ov-editor');
                promptEditor.value='Unsaved edit';resumePane();'resume'`)
			b.waitFor("new follow-up", `String(!!thirdPane().querySelector('[data-chain-card]:not([hidden]) [data-chain-toggle]:checked'))`, "true")
			require.Equal(t, "Unsaved edit", b.evaluate(`promptEditor.closest('dialog').open && promptEditor.value`))
			require.Equal(t, models.GitMerge, b.evaluate(`thirdPane().querySelector('[data-detail-property=git_auto_action]').dataset.value`))
			require.Equal(t, "Revised prompt", b.evaluate(`promptEditor.closest('dialog').close();editPrompt();promptEditor.value`))
			// A retained pane outside the active board gets inspector events directly.
			b.evaluate(`promptEditor.value='Still editing';thirdPane().dispatchEvent(new CustomEvent('task-pane-inspector',{detail:{
                task_id:'third',project_id:'p1',priority:4,status:'completed',category:'completed',
                prompt_preview:false,prompt:'Updated outside board',auto_merge:false,auto_merge_on_goal_achieved:false,
                git_auto_action:'create_pr',git_auto_trigger:'goal_achieved',merge_target_branch:'release'
            }}));'updated'`)
			require.Equal(t, "Still editing", b.evaluate(`promptEditor.closest('dialog').open && promptEditor.value`))
			require.Equal(t, "create_pr|goal_achieved|release", b.evaluate(`['git_auto_action','git_auto_trigger','merge_target_branch'].map(name=>thirdPane().querySelector('[data-detail-property='+name+']').dataset.value).join('|')`))
			require.Equal(t, "Updated outside board", b.evaluate(`promptEditor.closest('dialog').close();editPrompt();promptEditor.value`))
			b.evaluate(`promptEditor.closest('dialog').close();'closed'`)
			require.Equal(t, "true", b.evaluate(`String(savedGoal===goalButton() && savedThread.isConnected)`))
			b.click(`[data-workspace-tab="task:left"]`)
			// A newly discovered execution invalidates the snapshot while its refresh is in flight.
			b.evaluate(`clearRenderedThreads();delete window.resumePane;window.updateChain=false;'evict'`)
			b.click(`[data-task-list-row=third]`)
			b.waitFor("cached follow-up", `String(!!thirdPane()?.querySelector('[data-chain-card]:not([hidden]) [data-chain-toggle]:checked'))`, "true")
			b.evaluate(`window.retryEditor=thirdPane().querySelector('[name=message]');
                openVibelyThreadCache.execution('new-run','p1','',retryEditor).close();resumePane();'invalidate'`)
			b.waitFor("invalidated refresh settled", `String(!retryEditor.closest('[data-task-pane-slot]').hasAttribute('aria-busy'))`, "true")
			require.Equal(t, "10", b.evaluate(`String(paneRequests)`))
			b.evaluate(`window.retryTranscript=thirdPane().querySelector('[data-chat-transcript]');'ready'`)
			b.waitFor("retry transcript rendered and scrollable", `String(!retryTranscript.hasAttribute('data-transcript-hydrating') && retryTranscript.scrollTop>120)`, "true")
			b.evaluate(`retryTranscript.dispatchEvent(new WheelEvent('wheel',{deltaY:-100}));retryTranscript.scrollTop=120;'read'`)
			b.click(`[data-workspace-tab="task:left"]`)
			b.click(`[data-task-list-row=third]`)
			require.Equal(t, "11", b.evaluate(`String(paneRequests)`))
			// A newer board event owns prompt and merge settings even when an older refresh arrives last.
			b.evaluate(`window.dispatchEvent(new CustomEvent('live-task-state',{detail:{tasks:{third:{
                task_id:'third',project_id:'p1',title:'Third',priority:2,status:'completed',category:'completed',
                prompt_preview:false,prompt:'Live prompt',auto_merge:false,auto_merge_on_goal_achieved:false,
                git_auto_action:'create_pr',git_auto_trigger:'goal_achieved',merge_target_branch:'feature'
            }}}}));resumePane();'retry'`)
			b.waitFor("follow-up cleared in place", `String(thirdPane().querySelector('[data-chain-card]').hidden && retryEditor.offsetWidth>0 && retryEditor.value==='draft!')`, "true")
			require.Equal(t, "Live prompt", b.evaluate(`thirdPane().querySelector('[data-detail-editor=prompt]').dataset.value`))
			require.Equal(t, models.GitGoal, b.evaluate(`thirdPane().querySelector('[data-detail-property=git_auto_trigger]').dataset.value`))
			require.Equal(t, "120", b.evaluate(`String(retryTranscript.scrollTop)`))
			b.click(`[data-workspace-tab="task:left"]`)
			b.evaluate(`openVibelyThreadCache.clear();delete window.resumePane;'clear'`)
			b.click(`[data-task-list-row=third]`)
			b.waitFor("cold request", `typeof window.resumePane`, "function")
			require.Equal(t, "true", b.evaluate(`String(!thirdPane() && !!document.querySelector('[data-task-pane-slot=third] .task-pane-loading'))`))
			b.evaluate(`resumePane();'resume'`)
			b.waitFor("cold reply", `String(thirdPane()?.querySelector('[name=message]')?.value==='draft!')`, "true")
			return
		}
		if deletedSide == "project-visit" {
			b.click(`[data-task-list-row=third]`)
			ordinary := `String(!!document.querySelector('[data-task-pane-slot=third]:not([hidden]) [data-task-pane]') && !document.querySelector('.htmx-settling'))`
			tab := `String(!!document.querySelector('[data-task-pane][data-task-id=left] [name=message]')?.offsetWidth && !document.querySelector('.htmx-settling'))`
			b.waitFor("ordinary task", ordinary, "true")
			// A task tab from another project changes the sidebar scope before we return.
			b.evaluate(`window.projectEditor=document.querySelector('[data-task-pane-slot=third] [name=message]');'saved'`)
			b.click(`[data-workspace-tab="task:right"]`)
			b.waitFor("other project's task tab", `String(location.search.includes('workspace_tab=') && document.querySelector('#project-selector').value==='p2')`, "true")
			b.click(`[data-project-tab=p1]`)
			b.waitFor("project tab restored", `openVibelyTaskTabs.snapshot().selected`, "project:p1")
			require.Equal(t, "/tasks/third", b.evaluate(`location.pathname`))
			b.waitFor("original editor restored", `String(!!projectEditor.offsetWidth && document.querySelector('#project-selector').value==='p1')`, "true")
			b.waitFor("project tab restores sidebar focus", `String(document.activeElement === projectEditor)`, "true")
			b.waitFor("initial sidebar transcript ready", `String(document.querySelector('[data-task-pane-slot=third]:not([hidden]) [data-chat-transcript]:not([data-transcript-hydrating])')?.innerText.includes('Answer for third'))`, "true")
			b.click(`[data-workspace-tab="task:left"]`)
			b.waitFor("task tab", tab, "true")
			b.waitFor("tab transcript ready", `String(document.querySelector('[data-task-pane-slot=left] [data-chat-transcript]:not([data-transcript-hydrating])')?.innerText.includes('Answer for left'))`, "true")
			// Capture the settled picker, then start observing and switch tabs in the same browser turn.
			b.waitFor("tab model picker ready", `String((()=>{
                const picker=document.querySelector('[data-task-pane-slot=left]:not([aria-busy=true]) .chat-model-select');
                return !!picker && !picker.matches('[aria-busy=true],[data-picker-skeleton]') && !picker.getAnimations().length;
            })())`, "true")
			last := `(()=>{const mac=/Mac|iPhone|iPad/.test(navigator.platform);return String(!document.body.dispatchEvent(new KeyboardEvent('keydown',{code:'KeyL',shiftKey:true,metaKey:mac,ctrlKey:!mac,bubbles:true,cancelable:true})))})()`
			watch := `window.answerTop=root=>{
                const walker=document.createTreeWalker(root,NodeFilter.SHOW_TEXT);
                while(walker.nextNode()){
                    if(!walker.currentNode.data.includes('Answer for left')) continue;
                    const range=document.createRange();range.selectNodeContents(walker.currentNode);
                    if(range.getBoundingClientRect().height) return range.getBoundingClientRect().top;
                }
            };
            const live=document.querySelector('[data-task-pane-slot=left]');
            const fade=host=>getComputedStyle(host,'::after').backgroundImage;
            const gradient=fade(live.querySelector('[data-chat-transcript]').parentElement);
            const hint=live.querySelector('[name=message]').placeholder;
            const picker=live.querySelector('.chat-model-select');
            const label=picker.innerText.trim(), opacity=getComputedStyle(picker).opacity;
            const server=live.querySelector('[data-composer-server]');
            server.parentElement.hidden=false;
            server.querySelector('.chat-custom-select-label').textContent='Local';
            live.querySelector('[data-task-change-activity]').hidden=false;
            const action=live.querySelector('[data-composer-changes-action]');
            action.innerHTML='<div class="ov-changes-split flex"><button data-changes-primary class="btn btn-ghost btn-xs h-6 min-h-0 text-xs font-normal opacity-50 px-2" style="padding-right:6px;border-right-width:0;white-space:nowrap">Fast-forward</button><button style="width:18px"></button></div>';
            const textBounds=node=>{const r=document.createRange();r.selectNodeContents(node);return r.getBoundingClientRect()};
            const git=textBounds(action.querySelector('[data-changes-primary]'));
            const icons=['label[aria-label="Attach files"] path','.stt-mic-icon path'].map(s=>live.querySelector(s).getAttribute('d'));
            window.answerPositions={before:answerTop(document.querySelector('[data-task-pane-slot=left] [data-chat-transcript]'))};
            window.previewChecks={};new MutationObserver(()=>{
                const pane=document.querySelector('[data-task-pane-slot=left]:not([hidden])');
                if(pane){
                    answerPositions.preview ??= answerTop(pane);
                    const transcript=pane.querySelector('[data-chat-transcript]')?.parentElement;
                    if(!transcript || gradient==='none' || fade(transcript)!==gradient) previewChecks.fadeMissing=true;
                    if(!pane.querySelector('svg rect + line')) previewChecks.panelMissing=true;
                    if(!pane.innerText.includes('Local')) previewChecks.serverMissing=true;
                    const button=pane.querySelector('[data-changes-primary]');
                    const saved=button && textBounds(button);
                    if(!saved || ['left','top','width','height'].some(k=>Math.abs(git[k]-saved[k])>0.1)) previewChecks.gitMoved={git,saved};
                    if(pane.querySelector('[name=message]')?.placeholder!==hint) previewChecks.hintMissing=true;
                    if(picker.innerText.trim()!==label || getComputedStyle(picker).opacity!==opacity) previewChecks.modelChanged=true;
                    if(!icons.every(d=>Array.from(pane.querySelectorAll('svg path')).some(path=>path.getAttribute('d')===d))) previewChecks.iconMissing=true;
                }
                if(pane===live && pane.innerText.includes('Answer for left') && pane.querySelector('textarea'))previewChecks.left=true;
                if(document.querySelector('[data-task-pane-slot=third]:not([hidden]) [data-task-thread-view]')?.textContent.includes('Answer for third')) previewChecks.third=true;
                if(document.querySelector('.task-pane-loading')) previewChecks.spinner=true;
            }).observe(document.body,{childList:true,subtree:true});`
			if b.evaluate(watch+last) != "true" {
				t.Fatal("task tab forgot the ordinary task")
			}
			b.waitFor("return to ordinary task", ordinary, "true")
			b.waitFor("project refresh settled", `String(location.pathname==='/tasks/third' && !document.querySelector('[data-thread-refresh-preview]'))`, "true")
			b.evaluate(last)
			b.waitFor("return to existing task tab", tab, "true")
			if got := b.evaluate(`JSON.stringify(previewChecks)`); got != `{"third":true,"left":true}` {
				t.Fatalf("cached project and tab previews: %s", got)
			}
			b.waitFor("tab transcript restored", `String(!document.querySelector('[data-thread-refresh-preview]') && !!document.querySelector('[data-task-pane-slot=left] [data-chat-transcript]:not([data-transcript-hydrating])'))`, "true")
			if got := b.evaluate(`(()=>{
                const {before,preview}=answerPositions;
                const after=answerTop(document.querySelector('[data-task-pane-slot=left] [data-chat-transcript]'));
                return Math.abs(before-preview)<1 && Math.abs(after-preview)<1 ? 'aligned' : JSON.stringify({before,preview,after});
            })()`); got != "aligned" {
				t.Fatalf("tab answer moved: %s", got)
			}
			b.evaluate(`window.originalPane=document.querySelector('[data-task-pane][data-task-id=left]');'saved'`)
			b.click(`[data-workspace-tab="task:right"]`)
			b.waitFor("second tab", `String(!!document.querySelector('[data-task-pane][data-task-id=right]')?.offsetWidth)`, "true")
			b.click(`[data-workspace-tab="task:left"]`)
			b.waitFor("retained live pane", `String(originalPane.isConnected && !!originalPane.offsetWidth)`, "true")
			// Cross the project/tab boundary again before either refresh can finish.
			if got := b.evaluate(`(()=>{
                document.querySelector('[data-task-list-row=right]').hidden=true;
                const mac=/Mac|iPhone|iPad/.test(navigator.platform);
                return ['ArrowDown','ArrowUp','ArrowDown','ArrowUp'].map(code=>{
                    document.body.dispatchEvent(new KeyboardEvent('keydown',{code,key:code,shiftKey:true,metaKey:mac,ctrlKey:!mac,bubbles:true,cancelable:true}));
                    const id=code==='ArrowDown'?'third':'left';
                    return document.querySelector('#main-content')?.innerText.includes('Answer for '+id) ? id : 'missing';
                }).join(',');
            })()`); got != "third,left,third,left" {
				t.Fatalf("rapid shortcut previews: %s", got)
			}
			b.waitFor("final tab after shortcuts", tab, "true")
			// A tab already hidden when the workspace leaves the document cannot
			// be measured again until it is selected.
			b.evaluateAwait(`(async()=>{
                window.reading=originalPane.querySelector('[data-chat-transcript]');
                reading.dispatchEvent(new WheelEvent('wheel',{deltaY:-280,bubbles:true}));
                reading.scrollTop-=280;
                await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
                window.readingTop=reading.scrollTop;
                return 'saved';
            })()`)
			b.waitFor("reading above bottom", `String(readingTop>0 && reading.scrollHeight-reading.clientHeight-readingTop>250)`, "true")
			right := `String(!!document.querySelector('[data-task-pane][data-task-id=right]')?.offsetWidth && !document.querySelector('.htmx-settling'))`
			b.evaluate(`window.startElapsed=id=>{
                const root=document.querySelector('[data-task-pane-slot='+id+'] [data-task-workspace-root]');
                root.dispatchEvent(new CustomEvent('task-timing',{detail:{task_id:id,status:'running',started:1,elapsed_ms:5000}}));
                return root.querySelector('[data-execution-elapsed-ms]');
            };window.leftElapsed=startElapsed('left');'started'`)
			b.click(`[data-workspace-tab="task:right"]`)
			b.waitFor("right tab before sidebar", right, "true")
			b.evaluate(`window.rightElapsed=startElapsed('right');'started'`)
			b.click(`[data-task-list-row=third]`)
			b.waitFor("sidebar with left tab hidden", ordinary, "true")
			// A pinned tab remains in the document while hidden. Defer its board
			// update and the debounced Git summary until the tab is selected.
			b.evaluate(`window.leftPriority=originalPane.querySelector('[data-detail-property=priority]');
                window.oldPriority=leftPriority.dataset.value;
                window.leftSummaries=0;
                window.originalJSON=window.openVibelyJSON;
                window.openVibelyJSON=(kind,path,...args)=>{
                    if(kind==='summary' && path.startsWith('/tasks/left/')) leftSummaries++;
                    return originalJSON(kind,path,...args);
                };
                const leftUpdate={id:'left',project_id:'p1',title:'Left conversation',category:'active',status:'completed',priority:4};
                openVibelyTasks.tasks.set('left',leftUpdate);
                window.dispatchEvent(new CustomEvent('live-task-state',{detail:{tasks:{left:leftUpdate}}}));'updated'`)
			if got := b.evaluateAwait(`(async()=>{
                const times=()=>[leftElapsed.textContent,rightElapsed.textContent].join(',');
                const before=times();
                window.pausedLeft=leftElapsed.textContent;
                await new Promise(resolve=>setTimeout(resolve,1100));
                return times()===before ? 'paused' : before+' -> '+times();
            })()`); got != "paused" {
				t.Fatalf("hidden elapsed timers advanced: %s", got)
			}
			b.click(`[data-workspace-tab="task:right"]`)
			b.waitFor("right tab after sidebar", right, "true")
			require.Equal(t, "true,0", b.evaluate(`[oldPriority!=='4' && leftPriority.dataset.value===oldPriority,leftSummaries].join(',')`))
			if got := b.evaluate(`String(leftElapsed.textContent===pausedLeft && parseInt(rightElapsed.textContent)>=6)`); got != "true" {
				t.Fatal("only the visible tab should catch up after sidebar navigation")
			}
			b.click(`[data-workspace-tab="task:left"]`)
			b.waitFor("left tab selected again", tab, "true")
			require.Equal(t, "4", b.evaluate(`leftPriority.dataset.value`))
			b.waitFor("Git summary on return", `String(leftSummaries>0)`, "true")
			b.evaluate(`window.openVibelyJSON=originalJSON;'restored'`)
			if got := b.evaluate(`String(parseInt(leftElapsed.textContent)>=6)`); got != "true" {
				t.Fatal("background tab timer did not catch up on selection")
			}
			if got := b.evaluateAwait(`(async()=>{
                await new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(resolve)));
                return reading.clientHeight && Math.abs(reading.scrollTop-readingTop)<=2 ? 'restored' : JSON.stringify([readingTop,reading.scrollTop]);
            })()`); got != "restored" {
				t.Fatalf("background tab lost reading position [before, after]: %s", got)
			}
			// Closing a parked pane must deliver normal HTMX cleanup without
			// disposing its sibling or the active sidebar conversation.
			b.evaluate(`window.parkedRoot=id=>document.querySelector('[data-task-pane-slot='+id+'] [data-task-workspace-root]');
                window.leftRoot=parkedRoot('left');window.rightRoot=parkedRoot('right');
                window.leftCleanups=0;
                document.addEventListener('htmx:beforeCleanupElement',event=>{if(event.target===leftRoot)leftCleanups++});'watch'`)
			b.click(`[data-task-list-row=third]`)
			b.waitFor("both tab controllers parked", `String(location.pathname==='/tasks/third' && !document.querySelector('.htmx-settling') && !!leftRoot.closest('[hidden]') && !!taskWorkspaceFor(leftRoot) && !!taskWorkspaceFor(rightRoot))`, "true")
			b.evaluate(`window.sidebarRoot=parkedRoot('third');window.sidebarController=taskWorkspaceFor(sidebarRoot);'saved'`)
			b.evaluate(`document.querySelector('[data-close-workspace-task=left]').click();'closed'`)
			b.waitFor("closed tab becomes unpinned", `String(!!leftRoot.closest('[data-retained-thread]') && !openVibelyTaskTabs.hasTask('left'))`, "true")
			b.evaluate(`clearRenderedThreads();'evict'`)
			if got := b.evaluate(`JSON.stringify([leftCleanups,!!taskWorkspaceFor(leftRoot),!!taskWorkspaceFor(rightRoot),sidebarRoot.isConnected && !!sidebarController && taskWorkspaceFor(sidebarRoot)===sidebarController])`); got != `[1,false,true,true]` {
				t.Fatalf("hidden tab cleanup [events, closed, sibling, sidebar]: %s", got)
			}
			b.evaluate(`document.querySelector('[data-close-workspace-task=right]').click();clearRenderedThreads();'closed'`)
			b.waitFor("last parked controller released", `String(!rightRoot.isConnected && !taskWorkspaceFor(rightRoot) && sidebarRoot.isConnected && taskWorkspaceFor(sidebarRoot)===sidebarController)`, "true")
			// Promote an ordinary conversation, edit it, then close the tab while
			// viewing another task. The original editor must own the latest draft.
			b.evaluate(`window.editor=sidebarRoot.querySelector('[name=message]');editor.focus();'ready'`)
			b.typeText("hello")
			// Finish the initial diff request while the sidebar pane is parked.
			// There is no live reconnect in this fixture to reload the missing diff.
			b.evaluate(`window.diffRequests=0;window.diffFinished=false;
                sidebarRoot.addEventListener('htmx:beforeRequest',e=>{
                    if(e.detail.requestConfig.path.split('?')[0]!=='/tasks/third/changes') return;
                    diffRequests++;
                    e.detail.xhr.addEventListener('loadend',()=>{diffFinished=true});
                });sidebarController.openChanges();'open'`)
			b.waitFor("initial diff request", `String(diffRequests)`, "1")
			visitLeft := func() {
				b.evaluate(`document.querySelector('[data-task-list-row=left]').click();'left'`)
				b.waitFor("away from Changes", tab, "true")
			}
			returnToChanges := func(want string) {
				b.click(`[data-task-list-row=third]`)
				b.waitFor("restored Changes", `String(sidebarController.changesView.offsetWidth>0)`, "true")
				if got := b.evaluate(`String(diffRequests)`); got != want {
					t.Fatalf("Changes requests on return: got %s, want %s", got, want)
				}
			}
			visitLeft()
			returnToChanges("1") // The original request is still in flight.
			visitLeft()
			close(releaseChanges)
			b.waitFor("parked diff response finished", `String(diffFinished)`, "true")
			returnToChanges("2")
			b.waitFor("missing diff loaded", `String(sidebarController.changesView.innerText.includes('third.go'))`, "true")
			visitLeft()
			returnToChanges("2") // The loaded diff is retained.
			b.evaluate(`sidebarController.openThread();'chat'`)
			b.evaluate(`sidebarController.openChanges();const r=document.querySelector('#desktop-project-titlebar').getBoundingClientRect();openVibelyTaskTabs.drop({task_id:'third',project_id:'p1'},r.x+20,r.y+10);'pin'`)
			b.waitFor("promotion retains Changes", `String(openVibelyTaskTabs.hasTask('third') && sidebarController.changesView.offsetWidth>0)`, "true")
			b.evaluate(`sidebarController.openThread();'chat'`)
			b.waitFor("promotion reuses editor", `String(openVibelyTaskTabs.hasTask('third') && editor.isConnected && editor.offsetWidth>0 && editor.value==='hello')`, "true")
			b.evaluate(`(()=>{const r=document.querySelector('#desktop-project-titlebar').getBoundingClientRect();openVibelyTaskTabs.drop({task_id:'right',project_id:'p2'},r.x+20,r.y+10);return 'pin'})()`)
			b.click(`[data-workspace-tab="task:right"]`)
			b.waitFor("other project after promotion", `document.querySelector('#project-selector').value`, "p2")
			b.click(`[data-project-tab=p1]`)
			b.waitFor("cross-project return skips promoted task", `String(location.pathname==='/tasks' && !!document.querySelector('[data-project-page]') && editor.isConnected)`, "true")
			b.click(`[data-workspace-tab="task:third"]`)
			b.waitFor("promoted task still owns editor", `String(editor.offsetWidth>0 && editor.value==='hello')`, "true")
			b.evaluate(`document.querySelector("[data-close-workspace-task=right]").click();"closed"`)
			b.click(`[data-project-tab=p1]`)
			b.waitFor("project does not duplicate a promoted task", `String(location.pathname==='/tasks' && !!document.querySelector('[data-project-page]') && editor.isConnected)`, "true")
			b.click(`[data-automation-node-task]`)
			b.waitFor("automation reuses pinned pane", `String(location.search.includes('workspace_tab=') && editor.offsetWidth>0 && editor.value==='hello' && sidebarRoot.querySelector('[data-automation-url-base]').textContent.trim()==='Build & review')`, "true")
			b.click(`[data-project-tab=p1]`)
			b.waitFor("return to project list", `String(!!document.querySelector('[data-project-page]') && !document.querySelector('.htmx-settling'))`, "true")
			b.evaluate(`openVibelyNavigate('/tasks/third');'direct link'`)
			b.waitFor("project returns to original pinned draft", `String(location.search.includes('workspace_tab=') && editor.offsetWidth>0 && editor.value==='hello' && taskWorkspaceFor(sidebarRoot)===sidebarController)`, "true")
			// Revisit from Automations before changing the project's last sidebar task.
			b.click(`[data-project-tab=p1]`)
			b.waitFor("automation link ready", `String(!!document.querySelector('[data-automation-node-task]') && !document.querySelector('.htmx-settling'))`, "true")
			b.click(`[data-automation-node-task]`)
			b.waitFor("automation origin restored", `String(editor.offsetWidth>0 && sidebarRoot.querySelector('[data-automation-url-base]').textContent.trim()==='Build & review')`, "true")
			b.click(`[data-task-list-row=left]`)
			b.waitFor("leave automation task", tab, "true")
			b.click(`[data-task-list-row=third]`)
			b.waitFor("sidebar resets pinned breadcrumb", `String(editor.offsetWidth>0 && sidebarRoot.querySelector('[data-automation-url-base]').textContent.trim()==='Tasks')`, "true")
			b.evaluate(`history.back();'back'`)
			b.waitFor("back to left", tab, "true")
			b.evaluate(`history.back();'back'`)
			b.waitFor("back to automation task", `String(editor.offsetWidth>0)`, "true")
			require.Equal(t, "Build & review", b.evaluate(`sidebarRoot.querySelector('[data-automation-url-base]').textContent.trim()`))
			require.Equal(t, "/automations/origin?project_id=p1", b.evaluate(`sidebarRoot.querySelector('[data-automation-url-base]').getAttribute('hx-get')`))
			b.evaluate(`history.forward();'forward'`)
			b.waitFor("forward to left", tab, "true")
			b.evaluate(`history.forward();'forward'`)
			b.waitFor("forward to sidebar task", `String(editor.offsetWidth>0 && sidebarRoot.querySelector('[data-automation-url-base]').textContent.trim()==='Tasks')`, "true")
			b.evaluate(`editor.focus();editor.setSelectionRange(5,5);'edit'`)
			b.typeText("world")
			b.click(`[data-task-list-row=left]`)
			b.waitFor("other sidebar task", tab, "true")
			b.evaluate(`document.querySelector('[data-close-workspace-task=third]').click();
                window.goalsRead=0;const snapshot=openVibelyLive.taskSnapshot;
                openVibelyLive.taskSnapshot=function(root,name,...args){if(root===sidebarRoot && name==='goal'){goalsRead++;return Promise.resolve({html:''})}return snapshot.call(this,root,name,...args)};
                for(const type of ['task_goal_updated','task_board_updated'])window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type,task_id:'third',project_id:'p1',task_name:'Updated third'}}));'unpin'`)
			require.Equal(t, "0", b.evaluate(`String(goalsRead)`))
			// Go back past left → third → left to the automation visit after closing its tab.
			b.evaluate(`history.go(-3);'back'`)
			b.waitFor("automation visit returns as sidebar task", `String(location.pathname==='/tasks/third' && editor.offsetWidth>0 && !openVibelyTaskTabs.hasTask('third'))`, "true")
			require.Equal(t, "Build & review", b.evaluate(`sidebarRoot.querySelector('[data-automation-url-base]').textContent.trim()`))
			require.Equal(t, "/automations/origin?project_id=p1", b.evaluate(`sidebarRoot.querySelector('[data-automation-url-base]').getAttribute('hx-get')`))
			b.waitFor("unpinned pane applies missed changes", `String(goalsRead===1 && sidebarRoot.querySelector('[id^=task-breadcrumb-title]').textContent==='Updated third')`, "true")
			b.waitFor("same unpinned editor and draft", `String(!openVibelyTaskTabs.hasTask('third') && location.pathname==='/tasks/third' && !location.search.includes('workspace_tab') && editor.offsetWidth>0 && editor.value==='helloworld' && document.activeElement===editor && taskWorkspaceFor(sidebarRoot)===sidebarController)`, "true")
			// Multiple reconnects while parked should cause one refresh per panel on return.
			b.click(`[data-task-list-row=left]`)
			b.waitFor("sidebar pane parked", tab, "true")
			b.evaluate(`window.panelReads=[];
                openVibelyLive.taskSnapshot=function(root,name,...args){
                    if(root!==sidebarRoot || !['goal','chain','schedule','reviews'].includes(name)) return snapshot.call(this,root,name,...args);
                    panelReads.push(name);
                    return Promise.resolve({html:name==='reviews'?'<div data-comment-count="0"></div>':''});
                };
                for(let i=0;i<2;i++) window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'reconnected'`)
			require.Equal(t, "0", b.evaluate(`String(panelReads.length)`))
			b.click(`[data-task-list-row=third]`)
			b.waitFor("sidebar draft after reconnect", `String(editor.offsetWidth>0 && editor.value==='helloworld')`, "true")
			require.Equal(t, "chain,goal,reviews,schedule", b.evaluate(`openVibelyLive.taskSnapshot=snapshot;panelReads.sort().join(',')`))
			// Following a mention from another task must edit the retained draft.
			b.click(`[data-task-list-row=left]`)
			b.waitFor("mention source", tab, "true")
			b.evaluate(`window.mention=document.createElement('button');mention.dataset.taskMention='third';mention.dataset.originProject='p1';parkedRoot('left').append(mention);mention.click();'mention'`)
			b.waitFor("mention opens original editor", `String(location.pathname==='/tasks/third' && editor.offsetWidth>0 && taskWorkspaceFor(sidebarRoot)===sidebarController && !openVibelyTaskTabs.hasTask('third'))`, "true")
			b.evaluate(`sidebarRoot.append(mention);mention.click();'repeat'`)
			b.evaluate(`editor.focus();editor.setSelectionRange(10,10);'edit'`)
			b.typeText("!")
			b.click(`[data-task-list-row=left]`)
			b.waitFor("leave mentioned task", tab, "true")
			// A parked inspector skips board updates but must catch up before the first paint.
			require.Equal(t, "true", b.evaluate(`(()=>{
                const priority=sidebarRoot.querySelector('[data-detail-property=priority]');
                const before=priority.dataset.value;
                const task={id:'third',project_id:'p1',title:'Updated third',category:'active',status:'completed',priority:4};
                openVibelyTasks.tasks.set('third',task);
                window.dispatchEvent(new CustomEvent('live-task-state',{detail:{tasks:{third:task}}}));
                return String(before!=='4' && priority.dataset.value===before);
            })()`))
			require.Equal(t, "4", b.evaluate(`document.querySelector('[data-task-list-row=third]').click();sidebarRoot.querySelector('[data-detail-property=priority]').dataset.value`))
			b.waitFor("sidebar sees mention edit", `String(editor.offsetWidth>0 && editor.value==='helloworld!')`, "true")
			b.evaluate(`editor.focus();editor.setSelectionRange(11,11);'edit'`)
			b.typeText("?")
			b.waitFor("next edit preserves draft", `String(window._taskThreadDrafts['task-thread-draft-third']==='helloworld!?')`, "true")
			// History should change the remembered view without adding a new entry.
			b.evaluate(`sidebarController.openChanges();history.back();'back'`)
			b.waitFor("Back shows Chat", `String(editor.offsetWidth>0 && !location.search.includes('tab=changes'))`, "true")
			require.Equal(t, "chat", b.evaluate(`sessionStorage.getItem('task-pane-view-p1:third')`))
			b.evaluate(`history.forward();'forward'`)
			b.waitFor("Forward shows Changes", `String(sidebarController.changesView.offsetWidth>0 && location.search.includes('tab=changes'))`, "true")
			require.Equal(t, "changes", b.evaluate(`sessionStorage.getItem('task-pane-view-p1:third')`))
			b.evaluate(`history.back();'back'`)
			b.waitFor("Back restores editor", `String(editor.offsetWidth>0)`, "true")
			b.click(`[data-task-list-row=left]`)
			b.waitFor("leave restored Chat", tab, "true")
			b.click(`[data-task-list-row=third]`)
			b.waitFor("sidebar remembers Chat after Back", `String(editor.offsetWidth>0 && editor.value==='helloworld!?')`, "true")
			// A bare sidebar URL must restore the view of that visit, even after a later diff link.
			b.click(`[data-task-list-row=left]`)
			b.waitFor("intermediate task", tab, "true")
			b.evaluate(`openVibelyNavigate('/tasks/third?tab=changes&project_id=p1');'diff'`)
			b.waitFor("later visit to Changes", `String(sidebarController.changesView.offsetWidth>0)`, "true")
			b.evaluate(`history.back();'back'`)
			b.waitFor("Back through intermediate task", tab, "true")
			b.evaluate(`history.back();'back'`)
			b.waitFor("original visit", `String(location.pathname==='/tasks/third' && !!sidebarRoot.offsetWidth)`, "true")
			require.Equal(t, "true", b.evaluate(`String(editor.offsetWidth>0)`))
			b.evaluate(`history.forward();'forward'`)
			b.waitFor("Forward through intermediate task", tab, "true")
			b.evaluate(`history.forward();'forward'`)
			b.waitFor("Forward restores diff", `String(sidebarController.changesView.offsetWidth>0)`, "true")
			// Revisiting via the sidebar remembers Changes without adding a tab query parameter.
			b.evaluate(`document.querySelector('[data-task-list-row=left]').click();"clicked"`)
			b.waitFor("leave Changes", tab, "true")
			b.evaluate(`document.querySelector('[data-task-list-row=third]').click();"clicked"`)
			b.waitFor("bare sidebar visit in Changes", `String(sidebarController.changesView.offsetWidth>0 && !new URLSearchParams(location.search).has('tab') && history.state?.sidebarTask?.view==='changes')`, "true")
			b.evaluate(`sidebarController.openThread();history.back();'back'`)
			b.waitFor("Back to bare sidebar URL", `String(!new URLSearchParams(location.search).has('tab'))`, "true")
			require.Equal(t, "true", b.evaluate(`String(sidebarController.changesView.offsetWidth>0 && sessionStorage.getItem('task-pane-view-p1:third')==='changes')`))
			b.evaluate(`history.forward();'forward'`)
			b.waitFor("Forward returns to Chat with draft", `String(editor.offsetWidth>0 && editor.value==='helloworld!?' && location.search.includes('tab=chat'))`, "true")
			// Both child links must reuse the same pane, even when Logs switches from Changes to Chat.
			openChildLink := func(view string) {
				b.click(`a[data-nav-base="/tasks"]`)
				b.waitFor("swarm board", `String(!!document.querySelector('[data-project-page]') && !document.querySelector('.htmx-settling'))`, "true")
				b.click(`#main-content details summary`)
				b.click(`#main-content a[href*="tab=` + view + `"]`)
			}
			openChildLink("changes")
			b.waitFor("diff link reuses existing pane", `String(sidebarController.changesView.offsetWidth>0 && taskWorkspaceFor(sidebarRoot)===sidebarController)`, "true")
			openChildLink("thread")
			b.waitFor("Logs returns to original editor", `String(editor.offsetWidth>0 && editor.value==='helloworld!?' && taskWorkspaceFor(sidebarRoot)===sidebarController)`, "true")
			b.evaluate(`editor.focus();editor.setSelectionRange(12,12);'edit'`)
			b.typeText("X")
			b.click(`[data-task-list-row=left]`)
			b.waitFor("leave child task", tab, "true")
			b.click(`[data-task-list-row=third]`)
			b.waitFor("sidebar keeps Logs edit", `String(editor.offsetWidth>0 && editor.value==='helloworld!?X')`, "true")
			b.evaluate(`window.pinTask=id=>{const r=document.querySelector('#desktop-project-titlebar').getBoundingClientRect();return openVibelyTaskTabs.drop({task_id:id,project_id:'p1'},r.x+20,r.y+10)};
                pinTask('left');window.pinnedRoot=parkedRoot('left');pinTask('third');document.querySelector('[data-close-workspace-task=third]').click();'close selected'`)
			b.waitFor("selected tab demoted behind pinned sibling", `String(!!pinnedRoot?.offsetWidth && !openVibelyTaskTabs.hasTask('third') && !!editor.closest('[data-retained-thread]'))`, "true")
			b.click(`[data-task-list-row=third]`)
			b.waitFor("selected close kept original draft", `String(editor.offsetWidth>0 && editor.value==='helloworld!?X')`, "true")
			draft := "helloworld!?X"
			for _, card := range []string{`[onclick*="openHistoryTaskDialog"]`, `[data-upcoming-task-id=third]`, `[data-automation-node-task]`} {
				b.click(`a[data-nav-base="/tasks"]`)
				b.waitFor("cards rendered", `String(!!document.querySelector('[data-project-page]') && !document.querySelector('.htmx-settling'))`, "true")
				b.click(card)
				b.waitFor("card opened", `String(location.pathname==='/tasks/third' && !document.querySelector('.htmx-settling'))`, "true")
				require.Equal(t, "true", b.evaluate(`String(editor.offsetWidth>0 && taskWorkspaceFor(sidebarRoot)===sidebarController)`), card)
				if strings.Contains(card, "automation") {
					require.Equal(t, "true", b.evaluate(`window.backLink=()=>sidebarRoot.querySelector('[data-automation-url-base]');String(backLink().textContent.trim()==='Build & review' && backLink().getAttribute('hx-get')==='/automations/origin?project_id=p1' && !sidebarRoot.querySelector('[data-automations-url]').hidden && sidebarRoot.querySelector('[name=automation_id]')?.value==='origin')`))
				}
				if strings.Contains(card, "upcoming") {
					require.Equal(t, "true", b.evaluate(`String(sidebarController.isPanelOpen())`))
				}
				b.evaluate(`editor.focus();editor.setSelectionRange(100,100);'edit'`)
				b.typeText("!")
				draft += "!"
				b.click(`[data-task-list-row=left]`)
				b.waitFor("leave card task", tab, "true")
				b.click(`[data-task-list-row=third]`)
				b.waitFor("return to card draft", `String(editor.offsetWidth>0)`, "true")
				if strings.Contains(card, "automation") {
					require.Equal(t, "true", b.evaluate(`String(backLink().textContent.trim()==='Tasks' && sidebarRoot.querySelector('[data-automations-url]').hidden && !sidebarRoot.querySelector('[name=automation_id]'))`))
					b.evaluate(`editor.focus();editor.setSelectionRange(100,100);'edit'`)
					b.typeText("B")
					draft += "B"
				}
				require.Equal(t, draft, b.evaluate(`editor.value`))
			}
			// Alerts must return to the same composer, including after a subsequent sidebar edit.
			b.evaluate(`openVibelyNavigate('/alerts');'alerts'`)
			b.waitFor("linked alert", `String(!!document.querySelector('[data-alert-id=linked]') && !document.querySelector('.htmx-settling'))`, "true")
			b.evaluate(`document.querySelector('[data-alert-id=linked]').click();'open'`)
			b.waitFor("alert destination", `String(location.pathname==='/tasks/third' && new URLSearchParams(location.search).get('from')==='alerts' && !document.querySelector('.htmx-settling'))`, "true")
			require.Equal(t, "true", b.evaluate(`String(editor.offsetWidth>0 && taskWorkspaceFor(sidebarRoot)===sidebarController)`))
			b.evaluate(`editor.focus();editor.setSelectionRange(editor.value.length,editor.value.length);'edit'`)
			b.typeText("!")
			b.click(`[data-task-list-row=left]`)
			b.waitFor("leave alert task", tab, "true")
			b.click(`[data-task-list-row=third]`)
			b.waitFor("return to alert draft", `String(editor.offsetWidth>0)`, "true")
			b.evaluate(`editor.focus();editor.setSelectionRange(editor.value.length,editor.value.length);'edit'`)
			b.typeText("?")
			require.Equal(t, draft+"!?", b.evaluate(`window._taskThreadDrafts['task-thread-draft-third']`))

			// Back from another project must resume the retained editor, not a standalone copy.
			b.evaluate(`window.savedTranscript=sidebarRoot.querySelector('[data-chat-transcript]');
                savedTranscript.insertAdjacentHTML('afterbegin','<div style="height:3000px;flex:none"></div>');'extend'`)
			b.waitFor("third transcript scrollable", `String(savedTranscript.scrollTop>120)`, "true")
			b.evaluate(`savedTranscript.dispatchEvent(new WheelEvent('wheel',{deltaY:-100}));savedTranscript.scrollTop=120;'read'`)
			b.waitFor("reading third", `String(savedTranscript.scrollTop===120 && resolveScrollTracker('scrollTracker_task-thread-messages',savedTranscript).userScrolledUp)`, "true")
			// Back and project-tab clicks both restore the project's last sidebar task.
			expectedDraft := draft + "!?"
			projectReturn := `document.querySelector('[data-project-tab=p1]').click();'return'`
			for _, visit := range []struct {
				restore, first, second string
				pinned                 bool
			}{
				{`history.back();'back'`, "A", "B", false},
				{projectReturn, "C", "D", false},
				{projectReturn, "E", "F", true},
			} {
				if visit.pinned {
					// The remembered sidebar URL still points to this task after promotion.
					b.evaluate(`pinTask('third');'pin'`)
					b.waitFor("pinned before leaving project", `String(openVibelyTaskTabs.hasTask('third') && editor.offsetWidth>0)`, "true")
				}
				b.evaluate(`sessionStorage.setItem('openvibely.project-location.p2','/tasks?project_id=p2');document.querySelector('[data-project-tab=p2]').click();'switch'`)
				b.waitFor("other project", `String(location.search==='?project_id=p2' && !!document.querySelector('[data-project-page]'))`, "true")
				b.evaluate(visit.restore)
				b.waitFor("original project restored", `String(new URLSearchParams(location.search).get('project_id')==='p1' && document.querySelector('#project-selector').value==='p1' && !!document.querySelector('[data-task-list-row=third]') && !document.querySelector('.htmx-settling'))`, "true")
				if visit.pinned {
					require.Equal(t, "project:p1", b.evaluate(`openVibelyTaskTabs.snapshot().selected`))
					require.Equal(t, "true", b.evaluate(`String(location.pathname==='/tasks' && !!document.querySelector('[data-project-page]'))`))
					b.click(`[data-workspace-tab="task:third"]`)
					b.waitFor("pinned task restores its editor", `String(editor.offsetWidth>0 && location.search.includes('workspace_task=third'))`, "true")
				} else {
					require.Equal(t, "/tasks/third", b.evaluate(`location.pathname`))
				}
				require.Equal(t, "true", b.evaluate(`String(editor.offsetWidth>0 && taskWorkspaceFor(sidebarRoot)===sidebarController)`))
				require.Equal(t, "120", b.evaluate(`String(savedTranscript.scrollTop)`))
				b.evaluate(`editor.focus();editor.setSelectionRange(editor.value.length,editor.value.length);'edit'`)
				b.typeText(visit.first)
				b.click(`[data-task-list-row=left]`)
				b.waitFor("leave after project return", tab, "true")
				b.click(`[data-task-list-row=third]`)
				b.waitFor("return after project return", `String(editor.offsetWidth>0)`, "true")
				b.evaluate(`editor.focus();editor.setSelectionRange(editor.value.length,editor.value.length);'edit'`)
				b.typeText(visit.second)
				expectedDraft += visit.first + visit.second
				require.Equal(t, expectedDraft, b.evaluate(`window._taskThreadDrafts['task-thread-draft-third']`))
			}
			b.click(`[data-task-list-row=left]`)
			b.evaluate(`document.querySelector('[data-close-workspace-task=third]').click();'unpin'`)
			b.waitFor("unpinned draft inactive", `String(!!editor.closest('[data-retained-thread]'))`, "true")
			b.evaluate(`const now=Date.now;try {Date.now=()=>now()+31*60000;openVibelyTaskTabs.activate(openVibelyTaskTabs.snapshot().selected,'left')}finally{Date.now=now};'expire'`)
			b.waitFor("expiry cleans unpinned controller only", `String(!editor.isConnected && !taskWorkspaceFor(sidebarRoot) && pinnedRoot.offsetWidth>0 && !!taskWorkspaceFor(pinnedRoot))`, "true")
			return
		}
		if deletedSide == "single-sidebar" {
			confirmTab := func(selector string) {
				b.evaluate(`window.editorProject=document.getElementById('project-selector').value;window.editor=document.createElement('div');editor.dataset.automationYamlBuilder='';editor.hasUnsavedAutomationChanges=()=>true;document.getElementById('main-content').appendChild(editor);'ready'`)
				b.click(selector)
				b.waitFor("tab discard dialog", `String(document.getElementById('app_confirm_modal').open)`, "true")
				b.cancelAppConfirmation()
				b.waitFor("cancel keeps editor and project", `String(editor.isConnected && !!document.querySelector('[data-project-tab][aria-selected=true]') && document.getElementById('project-selector').value===editorProject)`, "true")
				b.click(selector)
				b.click(`#app_confirm_modal [data-confirm-accept]`)
			}
			b.evaluate(`sessionStorage.setItem('openvibely.project-location.p2','/tasks?project_id=p2');'ready'`)
			confirmTab(`[data-project-tab=p2]`)
			other := `String(!!document.querySelector('[data-project-page]') && !!document.querySelector('[data-task-list-row=other]'))`
			b.waitFor("project two list", other, "true")
			confirmTab(`[data-workspace-tab="task:left"]`)
			b.waitFor("single task selected", `String(!!document.querySelector('[data-workspace-tab="task:left"][aria-selected=true]'))`, "true")
			if got := b.evaluate(`document.querySelector('#project-selector').value`); got != "p1" {
				t.Fatalf("single task sidebar still on %s", got)
			}
			b.waitFor("task owner rows restored", `String(location.search.includes('project_id=p1') && !!document.querySelector('[data-task-list-row=left]') && !document.querySelector('[data-task-list-row=other]'))`, "true")
			b.click(`[data-project-tab=p2]`)
			b.waitFor("return to project two", other, "true")
			b.click(`[data-workspace-tab="task:left"]`)
			b.waitFor("left sidebar before closing", `String(!!document.querySelector('[data-task-list-row=left]') && !!document.querySelector('[data-task-pane][data-task-id=left]')?.offsetWidth)`, "true")
			b.click(`[data-close-workspace-task=left]`)
			b.waitFor("next task selected", `String(!!document.querySelector('[data-workspace-tab="task:right"][aria-selected=true]') && !!document.querySelector('[data-task-pane][data-task-id=right]')?.offsetWidth)`, "true")
			if got := b.evaluate(`document.querySelector('#project-selector').value`); got != "p2" {
				t.Fatalf("after closing left, right task sidebar still on %s", got)
			}
			b.waitFor("next task owner rows restored", `String(location.search.includes('project_id=p2') && !!document.querySelector('[data-task-list-row=other]') && !document.querySelector('[data-task-list-row=left]'))`, "true")
			// A sidebar click must wait for the app dialog before HTMX or the pane host navigates.
			b.evaluate(`window.builder=document.createElement('div');builder.dataset.automationYamlBuilder='';builder.hasUnsavedAutomationChanges=()=>true;document.body.appendChild(builder);'ready'`)
			b.click(`[data-task-list-row=other]`)
			b.waitFor("sidebar discard dialog", `String(document.getElementById('app_confirm_modal').open)`, "true")
			b.cancelAppConfirmation()
			b.waitFor("cancel keeps current tab", `String(!document.getElementById('app_confirm_modal').open && !!document.querySelector('[data-workspace-tab="task:right"][aria-selected=true]'))`, "true")
			b.click(`[data-task-list-row=other]`)
			b.click(`#app_confirm_modal [data-confirm-accept]`)
			b.waitFor("confirmed sidebar destination", `location.pathname`, "/tasks/other")
			return
		}
		if splitMenu {
			before := b.evaluate(`JSON.stringify(openVibelyTaskTabs.snapshot())`)
			for _, modifiers := range []int{0, 8} {
				b.evaluate(`document.querySelector('.workspace-paired-tab').focus();'focused'`)
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "F10", "code": "F10", "windowsVirtualKeyCode": 121, "modifiers": 8}, nil)
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "F10", "code": "F10", "windowsVirtualKeyCode": 121, "modifiers": 8}, nil)
				b.waitFor("keyboard opens split menu", `String(!!document.activeElement.closest('[data-menu-open]') && document.querySelector('.workspace-paired-tab').getAttribute('aria-expanded')==='true')`, "true")
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Tab", "code": "Tab", "windowsVirtualKeyCode": 9, "modifiers": modifiers}, nil)
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Tab", "code": "Tab", "windowsVirtualKeyCode": 9, "modifiers": modifiers}, nil)
				b.waitFor("Tab dismisses split menu", `String(!document.querySelector('[data-menu-open]') && document.querySelector('.workspace-paired-tab').getAttribute('aria-expanded')==='false' && !document.activeElement.closest('[role=menu]'))`, "true")
				require.Equal(t, before, b.evaluate(`JSON.stringify(openVibelyTaskTabs.snapshot())`))
			}
			b.evaluate(`window.editor=document.createElement('div');editor.dataset.automationYamlBuilder='';editor.hasUnsavedAutomationChanges=()=>true;document.getElementById('main-content').appendChild(editor);'ready'`)
			choose := func(label string) {
				t.Helper()
				b.evaluate(`(()=>{const tab=document.querySelector('.workspace-paired-tab');const r=tab.getBoundingClientRect();tab.dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,cancelable:true,clientX:r.x+30,clientY:r.bottom}));return 'menu'})()`)
				b.evaluate(`document.querySelector('[data-menu-open] button:nth-child(2)').dispatchEvent(new PointerEvent('pointerenter'));'stationary'`)
				require.Equal(t, "Swap sides", b.evaluate(`document.activeElement.textContent`))
				b.evaluate(`Array.from(document.querySelectorAll('[data-menu-open] [role=menuitem]')).find(item=>item.textContent==='` + label + `').id='split-action';'ready'`)
				b.click(`#split-action`)
				b.waitFor("discard dialog", `String(document.getElementById('app_confirm_modal').open)`, "true")
			}
			for _, action := range []string{"Separate tabs", "Swap sides"} {
				choose(action)
				b.cancelAppConfirmation()
				require.Equal(t, "true", b.evaluate(`String(editor.isConnected && openVibelyTaskTabs.snapshot().selected==='project:p1' && openVibelyTaskTabs.snapshot().tabs.find(t=>t.kind==='split')?.tasks[0].task_id==='left')`))
			}
			choose("Swap sides")
			b.click(`#app_confirm_modal [data-confirm-accept]`)
			b.waitFor("one split with reversed panes", `String(!editor.isConnected && document.querySelectorAll('[data-workspace-tab]').length===1 && !!document.querySelector('.workspace-paired-tab[aria-selected=true]') && Array.from(document.querySelectorAll('[data-task-pane-slot]:not([hidden])'),p=>p.dataset.taskPaneSlot).join(',')==='right,left')`, "true")
			return
		}
		if deletedSide == "split-sidebar" {
			b.evaluate(`window.sidebarRow=id=>document.querySelector('[data-task-list-row='+id+']');
window.pairHighlighted=()=>{const color=id=>getComputedStyle(sidebarRow(id)).backgroundColor;return color('left')===color('right') && color('left')!==color('third')};'ready'`)
			for _, id := range []string{"left", "right"} {
				var center struct{ X, Y float64 }
				require.NoError(t, json.Unmarshal([]byte(b.evaluate(`(()=>{const r=sidebarRow('`+id+`').getBoundingClientRect();return JSON.stringify({X:r.left+r.width/2,Y:r.top+r.height/2})})()`)), &center))
				b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": center.X, "y": center.Y}, nil)
				b.waitFor("hover highlights both from "+id, `String(sidebarRow('`+id+`').matches(':hover') && pairHighlighted())`, "true")
			}
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": 0, "y": 0}, nil)
			b.waitFor("leaving clears both highlights", `String(['left','right'].every(id=>getComputedStyle(sidebarRow(id)).backgroundColor===getComputedStyle(sidebarRow('third')).backgroundColor))`, "true")
			b.click(`[data-workspace-tab="task:left"]`)
			b.waitFor("split in project one", `String(document.querySelectorAll('[data-task-pane]').length===2)`, "true")
			if resumeFollowup {
				checkWorkspaceFollowupResume(b)
				return
			}
			b.evaluate(`sessionStorage.setItem('openvibely.project-location.p2','/tasks?project_id=p2');document.querySelector('[data-project-tab=p2]').click();'switch'`)
			b.waitFor("project two list", `String(!!document.querySelector('[data-project-page]') && !!document.querySelector('[data-task-list-row=other]'))`, "true")
			b.evaluate(`document.querySelector('[data-close-project=p1]').click();'close background project'`)
			b.waitFor("project one closed", `String(!document.querySelector('[data-project-tab=p1]'))`, "true")
			b.click(`[data-workspace-tab="task:left"]`)
			b.waitFor("split restored", `String(document.querySelectorAll('[data-task-pane]').length===2)`, "true")
			if got := b.evaluate(`document.querySelector('#project-selector').value`); got != "p1" {
				t.Fatalf("split sidebar still on %s", got)
			}
			b.waitFor("split project rows restored", `String(location.search.includes('project_id=p1') && !!document.querySelector('[data-task-list-row=right]') && !document.querySelector('[data-task-list-row=other]'))`, "true")
			assertClosed := func() {
				t.Helper()
				if b.evaluate(`String(!!document.querySelector('[data-project-tab=p1]') || openVibelyTaskTabs.snapshot().tabs.some(t=>t.id==='project:p1'))`) != "false" {
					t.Fatal("restoring the split sidebar reopened project one")
				}
			}
			b.waitFor("both split rows selected after sidebar restore", `String(pairHighlighted() && sidebarRow('right').matches('[aria-current=page]') && !sidebarRow('left').hasAttribute('aria-current'))`, "true")
			assertClosed()
			b.evaluate(`history.back();'back'`)
			b.waitFor("back restores project two", `String(!!document.querySelector('[data-project-page]') && !!document.querySelector('[data-task-list-row=other]'))`, "true")
			b.evaluate(`history.forward();'forward'`)
			b.waitFor("forward restores the split and its list", `String(document.querySelectorAll('[data-task-pane]').length===2 && !!document.querySelector('[data-task-list-row=right]') && !document.querySelector('[data-task-list-row=other]'))`, "true")
			assertClosed()
			b.waitFor("both transcripts rendered", `String(['left','right'].every(id=>document.querySelector('[data-task-pane-slot='+id+'] [data-chat-transcript]:not([data-transcript-hydrating])')?.innerText.includes('Answer for '+id)) && !document.querySelector('[data-thread-refresh-preview]'))`, "true")
			b.waitFor("passage actions ready", `String(!!customElements.get('ov-task-checklist'))`, "true")
			hoverAnswer := func(id string) {
				t.Helper()
				b.evaluate(`document.querySelector('[data-task-pane-slot=` + id + `] .chat-bubble-assistant-msg .chat-markdown p:last-child').dispatchEvent(new PointerEvent('pointermove',{bubbles:true,pointerType:'mouse'}));'hover'`)
				b.waitFor("sparkle over "+id+" answer", `String(!!document.querySelector('.ov-spark'))`, "true")
			}
			hoverAnswer("right")
			b.evaluate(`window.splitPreviews={};
                const left=document.querySelector('[data-task-pane-slot=left]');
                left.querySelector('[data-task-change-activity]').hidden=false;
                left.querySelector('[data-change-files]').textContent='37 files';
                left.querySelector('[data-composer-changes-action]').innerHTML='<div><button data-changes-primary>Fast-forward</button></div>';
                left.querySelector('[name=message]').value='private draft';
                new MutationObserver(()=>{
                    for(const slot of document.querySelectorAll('[data-task-pane-slot]:not([hidden])')){
                        const pane=slot.querySelector('[data-chat-transcript]'), id=slot.dataset.taskPaneSlot;
                        if(pane && id==='left' && !splitPreviews.left){
                            pane.dispatchEvent(new WheelEvent('wheel',{deltaY:-99,bubbles:true}));
                            pane.scrollTop-=99;
                            resolveScrollTracker('scrollTracker_'+pane.id,pane).flushPendingScrollIntent();
                        }
                        if(id==='third')continue;
                        if(slot.querySelector('.task-pane-loading'))splitPreviews.spinner=true;
                        if(pane && pane.innerText.includes('Answer for '+id) && (id!=='left' ||
                            (slot===left && slot.querySelector('[name=message]').value==='private draft'))) splitPreviews[id]=true;
                    }
                }).observe(document.body,{childList:true,subtree:true});'watch'`)
			for _, page := range []struct{ name, link, content string }{
				{"ordinary task", "[data-task-list-row=third]", "[data-task-pane-slot=third]:not([hidden]) [data-task-pane]"},
				{"Tasks list", `a[data-nav-base="/tasks"]`, "[data-project-page]"},
				{"Analytics", `a[data-nav-base="/analytics"]`, "[data-project-page]"},
			} {
				b.evaluate(fmt.Sprintf(`document.querySelector(%q).click();'open project page'`, page.link))
				b.waitFor(page.name+" selects its reopened project", fmt.Sprintf(`String(!!document.querySelector(%q) && !!document.querySelector('[data-project-tab=p1][aria-selected=true]') && openVibelyTaskTabs.snapshot().selected==='project:p1')`, page.content), "true")
				if page.name == "ordinary task" {
					require.Equal(t, "false", b.evaluate(`String(!!document.querySelector('.ov-spark'))`))
					b.waitFor("third answer rendered", `String(document.querySelector('[data-task-pane-slot=third] [data-chat-transcript]:not([data-transcript-hydrating])')?.innerText.includes('Answer for third'))`, "true")
					hoverAnswer("third")
				}
				b.evaluate(`document.body.dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowLeft',metaKey:true,shiftKey:true,bubbles:true}));'previous tab'`)
				b.waitFor("keyboard returns to intact split", `String(!!document.querySelector('[data-workspace-tab="task:left"][aria-selected=true]') && document.querySelectorAll('[data-task-pane]').length===2)`, "true")
				if page.name == "ordinary task" {
					require.Equal(t, "false", b.evaluate(`String(!!document.querySelector('.ov-spark'))`), "sparkle followed keyboard switch")
					if got := b.evaluate(`JSON.stringify(splitPreviews)`); got != `{"left":true,"right":true}` {
						t.Fatalf("split previews: %s", got)
					}
					b.waitFor("split preview handoff", `String(!document.querySelector('[data-thread-refresh-preview],[data-transcript-hydrating]'))`, "true")
					const positions = `JSON.stringify(Array.from(document.querySelectorAll('[data-task-pane-slot]:not([hidden]) [data-chat-transcript]'), m=>Math.round(m.scrollHeight-m.scrollTop-m.clientHeight)))`
					require.Equal(t, "[99,0]", b.evaluate(positions))
					const widths = `JSON.stringify(['left','right'].map(id=>document.querySelector('[data-task-pane-slot='+id+']').offsetWidth))`
					for i, want := range []string{"[0,99]", "[99,0]"} {
						key := []string{"End", "ArrowRight"}[i]
						before := b.evaluate(widths)
						b.evaluate(`document.querySelector('[data-task-split-divider]').dispatchEvent(new KeyboardEvent('keydown',{key:'` + key + `'}));'resize'`)
						resized := b.evaluate(widths)
						require.NotEqual(t, before, resized)
						b.evaluate(`document.querySelector('.workspace-paired-tab').dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,cancelable:true}));'menu'`)
						b.click(`[data-menu-open] button:first-child`)
						require.Equal(t, resized, b.evaluate(widths), "Swap sides should preserve each task's width")
						require.Equal(t, want, b.evaluate(positions), "Swap sides should preserve each transcript's reading position")
					}
				}
				b.evaluate(`document.querySelector('[data-close-project=p1]').click();'close project again'`)
				b.waitFor("project closed again", `String(!document.querySelector('[data-project-tab=p1]'))`, "true")
			}
			require.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return len(pinned) == 1 && pinned[0] == "p2" && strings.Contains(saved, `"selected":"task:left"`) && !strings.Contains(saved, `"id":"project:p1"`)
			}, 5*time.Second, 20*time.Millisecond, "split should stay selected with only project two pinned")
			b.evaluate(`window.beforeSplitReload=true;'ready'`)
			b.reload()
			b.waitFor("split and sidebar after refresh", `String(!window.beforeSplitReload && document.querySelectorAll('[data-task-pane]').length===2 && !!document.querySelector('[data-task-list-row=right]'))`, "true")
			assertClosed()
			b.evaluate(`document.querySelector('[data-project-selector-option][data-project-id=p1]').click();'reopen project'`)
			b.waitFor("explicit project selection reopens tab", `String(!!document.querySelector('[data-project-tab=p1]'))`, "true")
			return
		}
		if fromSettings {
			expected := "/analytics"
			b.evaluate(`localStorage.setItem('openvibely.lastSettingsSection','/themes#themes');'ready'`)
			if deletedSide == "settings-from-startup" {
				expected = "/tasks"
			} else {
				b.evaluate(`document.querySelector('[data-settings-entry]').click();'settings'`)
			}
			b.waitFor("Settings before tab selection", `String(location.pathname==='/themes' && !!document.querySelector('#themes-container') && !document.querySelector('.htmx-settling'))`, "true")
			b.evaluate(`document.querySelector('[data-workspace-tab]').click();'select'`)
			b.waitFor("task from Settings", `String(!!document.querySelector('[data-task-pane][data-task-id=left]') && !document.querySelector('#themes-container') && !document.querySelector('.htmx-settling'))`, "true")
			b.evaluate(`document.querySelector('[data-settings-entry]').click();'settings again'`)
			b.waitFor("Settings over last task", `String(location.pathname==='/themes' && !!document.querySelector('#settings-content #themes-container') && !document.querySelector('.htmx-settling'))`, "true")
			b.evaluate(`window.settingsAddress=location.href;openVibelyTaskTabs.deleteTask({task_id:'left',project_id:'p1'});'deleted'`)
			b.waitFor("delete stays in Settings", `String(location.href===settingsAddress && !document.querySelector('[data-workspace-tab]'))`, "true")
			if destination := b.evaluate(`new URL(document.querySelector('[data-settings-back]').href).pathname`); destination != expected {
				t.Fatalf("Settings Back points to %s, want %s", destination, expected)
			}
			b.evaluate(`document.querySelector('[data-settings-back]').click();'back'`)
			b.waitFor("return to project page", `String(document.querySelector('[data-project-page]') && location.pathname+location.search)`, expected+"?project_id=p1")
			return
		}
		if launch {
			switch deletedSide {
			case "web-project", "web-search", "web-filter":
				b.waitFor("explicit Tasks links keep their list and filters", `String(!!document.querySelector('[data-project-page]') && !!document.querySelector('[data-workspace-tab]') && openVibelyTaskTabs.snapshot().selected==='project:p1' && !new URLSearchParams(location.search).has('workspace_tab') && [...new URLSearchParams(`+fmt.Sprintf("%q", strings.TrimPrefix(startURL, "/tasks?"))+`)].every(([key,value])=>new URLSearchParams(location.search).get(key)===value))`, "true")
			case "desktop-split", "web-tab":
				b.waitFor("restore selected split and focus", `String(document.querySelectorAll('[data-task-pane]').length===2 && new URLSearchParams(location.search).get('workspace_task')==='right')`, "true")
				if deletedSide == "desktop-split" {
					checkSplitLayout(t, b)
				}
			case "desktop-single":
				b.waitFor("restore selected task", `String(!!document.querySelector('[data-task-pane][data-task-id=left]') && new URLSearchParams(location.search).get('workspace_task')==='left')`, "true")
			default:
				b.waitFor("keep New Task and saved tabs", `String(location.pathname==='/tasks/new' && !!document.querySelector('[aria-label="Task title"]') && !!document.querySelector('[data-workspace-tab]') && openVibelyTaskTabs.snapshot().selected==='project:p1')`, "true")
			}
			return
		}
		if deletedSide == "large" {
			b.waitFor("large saved layout", `String(document.querySelectorAll('[data-workspace-tab]').length)`, "130")
			b.evaluate(`window.batches=[];const send=window.fetch;
window.fetch=(url,options)=>{
 if(String(url).startsWith('/tasks/presence?')){
  const ids=new URL(url,location.origin).searchParams.getAll('task_id');batches.push(ids.length);
  return Promise.resolve(Response.json({missing:ids.filter(id=>id==='saved-129')}));
 }
 return send(url,options).then(response=>{if(url==='/ui/preferences' && response.ok && JSON.parse(options.body).workspace_tabs?.tabs.length===131)window.largeSaved=true;return response});
};openVibelyTaskTabs.revalidateProject('p2');'check'`)
			b.waitFor("both batches checked and updated layout saved", `String(window.largeSaved && batches.join(',')==='128,2' && !document.querySelector('[data-close-workspace-task="saved-129"]'))`, "true")
			b.reload()
			b.waitFor("large layout restored after reload", `String(typeof batches==='undefined' && document.querySelectorAll('[data-workspace-tab]').length===129)`, "true")
			b.waitFor("sidebar ready after reload", `String(!!document.querySelector('[data-task-list-row=right]'))`, "true")
			b.evaluate(`window.strip=document.getElementById('desktop-project-tabs');
window.tabOrder=()=>Array.from(strip.querySelectorAll('[data-workspace-tab]'),t=>t.dataset.workspaceTab).join(',');
window.originalOrder=tabOrder();
window.tabVisible=id=>{
 const tab=strip.querySelector('[data-workspace-tab="task:'+id+'"]');
 const box=strip.getBoundingClientRect(), rect=tab.getBoundingClientRect();
 return rect.left>=box.left-1 && rect.right<=box.right+1;
};strip.scrollLeft=0;'ready'`)
			b.waitFor("sidebar target starts offscreen", `String(!tabVisible('right'))`, "true")
			b.evaluate(`document.querySelector('[data-task-list-row=right]').click();'select'`)
			b.waitFor("sidebar reveals selected tab", `String(openVibelyTaskTabs.snapshot().selected==='task:right' && tabVisible('right'))`, "true")
			b.evaluate(`strip.scrollLeft=0;document.body.dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowRight',metaKey:true,shiftKey:true,bubbles:true}));'next'`)
			b.waitFor("shortcut reveals next tab without reordering", `String(openVibelyTaskTabs.snapshot().selected==='task:third' && tabVisible('third') && tabOrder()===originalOrder)`, "true")
			b.evaluate(`window.wideStripWidth=strip.clientWidth;'ready'`)
			resize(1100)
			b.waitFor("shrinking keeps the selected tab visible", `String(strip.clientWidth < wideStripWidth && tabVisible('third'))`, "true")
			b.evaluate(`strip.scrollLeft=0;'scroll away'`)
			resize(1800)
			require.Equal(t, "true", b.evaluateAwait(`new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve(String(strip.clientWidth === wideStripWidth && strip.scrollLeft === 0)))))`))
			return
		}
		point := func(selector string) (p struct{ X, Y float64 }) {
			t.Helper()
			err := json.Unmarshal([]byte(b.evaluate(`JSON.stringify((()=>{const r=document.querySelector(`+fmt.Sprintf("%q", selector)+`).getBoundingClientRect();return {X:r.x+Math.min(60,r.width/2),Y:r.y+Math.min(18,r.height/2)}})())`)), &p)
			if err != nil {
				t.Fatal(err)
			}
			return
		}
		drag := func(source, target string, cancel ...bool) {
			t.Helper()
			from, to := point(source), point(target)
			if target == "#main-content" && deletedSide != "drop-left" {
				if err := json.Unmarshal([]byte(b.evaluate(`String(document.querySelector('#main-content').getBoundingClientRect().right-60)`)), &to.X); err != nil {
					t.Fatal(err)
				}
			}
			beforeSelection := b.evaluate(`window.openVibelyTaskTabs.snapshot().selected`)
			beforeConversation := b.evaluate(`JSON.stringify(window.openVibelyTaskTabs.currentConversation())`)
			floating := b.evaluate(`String(!!document.querySelector(`+fmt.Sprintf("%q", source)+`)?.dataset.workspaceTab && !!window.openVibelyTaskTabs.task(document.querySelector(`+fmt.Sprintf("%q", source)+`).dataset.workspaceTab))`) == "true"
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": from.X, "y": from.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
			if got := b.evaluate(`window.openVibelyTaskTabs.snapshot().selected`); got != beforeSelection {
				t.Fatalf("press switched tabs: %s -> %s", beforeSelection, got)
			}
			// Deliberate dwell: splitting must not depend on beating activation/loading.
			time.Sleep(150 * time.Millisecond)
			for i := 1; i <= 12; i++ {
				f := float64(i) / 12
				b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": from.X + (to.X-from.X)*f, "y": from.Y + (to.Y-from.Y)*f, "buttons": 1}, nil)
			}
			if deletedSide == "new-task-drop" && b.evaluate(`String(!!document.querySelector('[data-task-split-preview]'))`) == "true" {
				t.Fatal("New Task offered a split with an unsaved task")
			}
			if floating && target == "#main-content" {
				b.waitFor("floating tab and split preview", `String(!!document.querySelector('[data-task-tab-drag-ghost]') && !!document.querySelector('[data-task-split-preview]'))`, "true")
				if got := b.evaluate(`String((()=>{
 const root=document.documentElement, style=root.getAttribute('data-tab-style');
 const ghost=document.querySelector('[data-task-tab-drag-ghost]');
 try {
  return ['attached','detached'].every(mode=>{
   root.setAttribute('data-tab-style',mode);
   return getComputedStyle(ghost,'::after').content==='none';
  });
 } finally {
  if(style===null) root.removeAttribute('data-tab-style'); else root.setAttribute('data-tab-style',style);
 }
})())`); got != "true" {
					t.Fatal("floating task tab carried the tab strip separator")
				}
				if got := b.evaluate(`JSON.stringify(window.openVibelyTaskTabs.currentConversation())`); got != beforeConversation {
					t.Fatalf("drag replaced destination: %s -> %s", beforeConversation, got)
				}
				b.evaluate(`window.previewMatches=side=>{
 const preview=document.querySelector('[data-task-split-preview='+side+']');
 if (!preview) return false;
 const main=document.getElementById('main-content'), area=main.getBoundingClientRect();
 const rect=preview.getBoundingClientRect(), frame=getComputedStyle(preview.parentElement), style=getComputedStyle(main);
 return Math.abs(rect.left-area.left-(side==='left'?0:area.width/2))<1 && Math.abs(rect.width-area.width/2)<1 &&
  Math.abs(rect.top-area.top)<1 && Math.abs(rect.bottom-area.bottom)<1 && getComputedStyle(preview).borderRadius==='0px' &&
  frame.clipPath===style.clipPath && frame.borderRadius===style.borderRadius;
};'preview helper'`)
				b.waitFor("right half follows workspace corners", `String(previewMatches('right'))`, "true")
				b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": point(target).X, "y": to.Y, "buttons": 1}, nil)
				b.waitFor("left half follows workspace corners", `String(previewMatches('left'))`, "true")
				// Returning to the strip resumes horizontal dragging, then leaving
				// again must recreate the preview without selecting the source.
				b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": from.X, "y": from.Y, "buttons": 1}, nil)
				b.waitFor("floating preview removed inside bar", `String(!document.querySelector('[data-task-tab-drag-ghost]') && !document.querySelector('[data-task-split-preview]'))`, "true")
				b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": to.X, "y": to.Y, "buttons": 1}, nil)
				time.Sleep(150 * time.Millisecond)
			}
			if strings.Contains(source, "data-task-list-row") {
				if got := b.evaluate(`String((()=>{const row=document.querySelector(` + fmt.Sprintf("%q", source) + `); const e=new Event('dragstart',{bubbles:true,cancelable:true});row.dispatchEvent(e);return e.defaultPrevented})())`); got != "true" {
					t.Fatal("browser link drag was not blocked after the row left the list")
				}
			}
			if strings.HasPrefix(deletedSide, "drag-") && strings.Contains(source, "right") && target == "#main-content" {
				b.waitFor("split preview before removal", `String(!!document.querySelector('[data-task-split-preview]'))`, "true")
				if moveDuringDrag {
					if got := b.evaluate(fmt.Sprintf(`String(openVibelyTaskTabs.moveTask(%q,%q,%q))`, moving.ID, remoteID, remoteProject)); got != "true" {
						t.Fatal("move failed")
					}
				} else {
					id := "right"
					if deletedSide == "drag-target" {
						id = "left"
					}

					b.evaluate(fmt.Sprintf(`window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_deleted',task_id:%q}}));'deleted'`, id))
				}
				b.waitFor("removal cancels drag before release", `String(!document.querySelector('[data-task-tab-drag-ghost],[data-task-split-preview],.task-list-dragging'))`, "true")
			}
			if len(cancel) > 0 && cancel[0] {
				b.call("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Escape", "code": "Escape", "windowsVirtualKeyCode": 27}, nil)
			}
			b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": to.X, "y": to.Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
		}
		if deletedSide == "structure" {
			const buttons = `Array.from(document.querySelectorAll('#desktop-project-tabs [role=tab]'))`
			b.evaluate(`window.restoredButtons=` + buttons + `;'captured'`)
			checkSelection := func(active string) {
				t.Helper()
				require.Equal(t, "true", b.evaluate(`String(`+buttons+`.length===4 && `+buttons+`.every((button,i)=>button===restoredButtons[i]))`), "tab buttons replaced on activation of %s", active)
				require.Equal(t, "true", b.evaluate(fmt.Sprintf(`String(restoredButtons.every(button=>{
 const selected=(button.dataset.workspaceTab || 'project:'+button.dataset.projectTab)===%q;
 return button.getAttribute('aria-selected')===String(selected) && button.tabIndex===(selected?0:-1);
}))`, active)), "selection and keyboard focus for %s", active)
			}
			checkSelection("project:p1")
			b.click(`[data-workspace-tab="task:right"]`)
			b.waitFor("right task active", `String(!!document.querySelector('[data-task-pane-slot=right]:not([hidden]) [data-task-pane]'))`, "true")
			checkSelection("task:right")
			const rightEditor = `document.querySelector('[data-task-pane-slot=right] [name=message]')`
			b.waitFor("first open of saved tab focuses composer", `String(document.activeElement === `+rightEditor+`)`, "true")
			b.typeText("hello")
			b.waitFor("typing without clicking the composer", rightEditor+`.value`, "hello")
			b.click(`[data-workspace-tab="task:left"]`)
			b.waitFor("left task active", `String(!!document.querySelector('[data-task-pane-slot=left]:not([hidden]) [data-task-pane]'))`, "true")
			checkSelection("task:left")

			const labels = buttons + `.map(button=>button.innerText.trim().replace(/\s+/g,' ')).join('|')`
			drag(`[data-workspace-tab="task:left"]`, `[data-project-tab=p1]`)
			b.waitFor("reordered tabs", labels, "Left conversation|Project one|Project two|Right conversation")
			drag(`[data-workspace-tab="task:right"]`, `#main-content`)
			b.waitFor("paired labels in pane order", labels, "Left conversation Right conversation|Project one|Project two")
			b.evaluate(`document.querySelector('[data-close-workspace-task=right]').click();'closed right'`)
			const remaining = "Left conversation|Project one|Project two"
			b.waitFor("remaining task keeps its position", labels, remaining)
			want := b.evaluate(`JSON.stringify(openVibelyTaskTabs.snapshot())`)
			require.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return saved == want
			}, 5*time.Second, 20*time.Millisecond)
			oldDocument := b.evaluate(`String(performance.timeOrigin)`)
			b.reload()
			b.waitFor("new document loaded", `String(performance.timeOrigin!==`+oldDocument+` && document.readyState==='complete')`, "true")
			b.waitFor("saved order restored", labels, remaining)
			return
		}
		if strings.HasPrefix(deletedSide, "delayed-title") {
			initialLoad := deletedSide == "delayed-title-load"
			b.evaluate(fmt.Sprintf(`const live=openVibelyLive.live, originalFetch=window.fetch;
openVibelyLive.live=(project,task,handlers)=>{
 if(project==='p2'&&!task&&handlers.listeners?.task_board_updated)window.ownerEvents=handlers.listeners;
 return live(project,task,handlers);
};
window.fetch=(url,...args)=>{
 if(%t && new URL(url,location.href).pathname==='/tasks/right'){
  window.fetch=originalFetch;
  return originalFetch(url,...args).then(response=>new Promise(resolve=>window.releasePane=()=>resolve(response)));
 }
 if(new URL(url,location.href).pathname!=='/tasks/right/changes/summary')return originalFetch(url,...args);
 window.fetch=originalFetch;
 return new Promise(resolve=>window.releaseSummary=()=>resolve({ok:true,json:()=>({title:'Right conversation',get review_comments(){window.summaryApplied=true;return 0}})}));
};'hold response'`, initialLoad))
			drag(`[data-task-list-row=right]`, `#main-content`)
			b.waitFor("title response pending", `String(!!(window.releaseSummary || window.releasePane) && !!window.ownerEvents)`, "true")
			drag(`[data-task-list-row=left]`, `#desktop-project-titlebar`)
			b.waitFor("right inactive", `String(!!document.querySelector('[data-task-pane-slot=right][hidden]') && !!document.querySelector('[data-task-pane][data-task-id=left]')?.offsetWidth)`, "true")
			b.evaluate(`ownerEvents.task_board_updated({data:JSON.stringify({type:'task_board_updated',project_id:'p2',task_id:'right',task_name:'New title'})});'renamed'`)
			const title = `document.querySelector('[data-workspace-tab="task:right"]').textContent`
			b.waitFor("inactive rename", title, "New title")
			if initialLoad {
				b.evaluate(`releasePane();'released'`)
				b.waitFor("initial pane loaded", `String(!!document.querySelector('[data-task-pane-slot=right]:not([aria-busy]) [data-task-pane]'))`, "true")
			} else {
				b.evaluate(`releaseSummary();'released'`)
				b.waitFor("summary processed", `String(window.summaryApplied)`, "true")
			}
			if got := b.evaluate(title); got != "New title" {
				t.Fatalf("late response overwrote tab title with %q", got)
			}
			b.waitFor("cached and saved titles match", `String(document.querySelector('[data-task-pane-slot=right] [data-openvibely-page-title]').dataset.openvibelyPageTitle==='New title - OpenVibely' && JSON.parse(document.documentElement.dataset.workspaceTabs).tabs.find(t=>t.id==='task:right').tasks[0].title==='New title' && openVibelyTaskTabs.snapshot().selected==='task:left')`, "true")
			return
		}
		if strings.HasPrefix(deletedSide, "external-inactive") || deletedSide == "external-missed" {
			b.evaluate(`const live=openVibelyLive.live;openVibelyLive.live=(project,task,handlers)=>{
 if(project==='p2'&&!task&&handlers.listeners?.task_board_updated)window.ownerEvents=handlers.listeners;
 return live(project,task,handlers);
};'capture owner subscription'`)
			drag(`[data-task-list-row="`+rightID+`"]`, `#main-content`)
			b.waitFor("source task loaded", `String(!!window.ownerEvents && !!document.querySelector('[data-task-pane]'))`, "true")
			b.waitFor("composer ready", `String(!!document.querySelector('[data-task-pane] [name=message]')?._taskDraftSyncBound)`, "true")
			b.evaluate(`window.sourceKey='task-thread-draft-` + rightID + `';
const input=document.querySelector('[data-task-pane] [name=message]');
window.pasteKey=input.form.dataset.attachmentStateKey+'-pasted-text';
input.value='unsent draft';input.dispatchEvent(new Event('input',{bubbles:true}));
const clipboard=new DataTransfer();clipboard.setData('text/plain','unsent draft'.repeat(700));
input.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:clipboard}));'draft'`)
			b.waitFor("draft saved before leaving", `String(_taskThreadDrafts[sourceKey]==='unsent draft' && !!sessionStorage.getItem(pasteKey))`, "true")
			if deletedSide == "external-inactive-existing" {
				b.evaluate(`_taskThreadDrafts['task-thread-draft-` + movedID + `']='destination draft';
sessionStorage.setItem('openvibely-task-thread-attachments-` + movedID + `-pasted-text',JSON.stringify([{id:'kept',text:'destination draft'.repeat(700)}]));'existing'`)
			}

			b.evaluate(`document.querySelector('a[data-nav-base="/tasks"]').click();'leave task'`)
			b.waitFor("saved task has no mounted composer", `String(!!document.querySelector('[data-project-page]') && !document.querySelector('[data-task-pane]'))`, "true")
			mu.Lock()
			retired = true
			mu.Unlock()
			if strings.HasPrefix(deletedSide, "external-inactive") {
				b.evaluate(`ownerEvents.task_board_updated({data:JSON.stringify({task_id:'` + rightID + `',project_id:'p2',task_moved:true,type:'task_board_updated'})});'move'`)
				b.waitFor("inactive tab follows move without opening", `String(!!document.querySelector('[data-close-workspace-task="`+movedID+`"]') && !!document.querySelector('[data-project-page]') && !document.querySelector('[data-task-pane]'))`, "true")
			} else {
				b.reload()
				b.waitFor("saved tab still points to source after missed event", `String(typeof ownerEvents==='undefined' && !!document.querySelector('[data-close-workspace-task="`+rightID+`"]') && !document.querySelector('[data-task-pane]'))`, "true")
			}
			b.evaluate(`document.querySelector('[data-workspace-tab]').click();'open saved tab'`)
			b.waitFor("saved tab opens on new owner", `String(!!document.getElementById('task-thread-runtime-`+movedID+`')?._transcript && !!document.querySelector('[data-close-workspace-task="`+movedID+`"]') && document.querySelectorAll('[data-workspace-tab]').length===1)`, "true")
			want := "unsent draft"
			if deletedSide == "external-inactive-existing" {
				want = "destination draft"
			}
			b.waitFor("moved draft text", `document.querySelector('[data-task-pane] [name=message]')?.value`, want)
			b.waitFor("moved pasted text", `String(document.querySelector('[data-task-pane] .ov-paste-title')?.textContent.startsWith('`+want+`'))`, "true")
			if deletedSide == "external-inactive" && b.evaluate(`String(!Object.hasOwn(_taskThreadDrafts,sourceKey) && !sessionStorage.getItem('openvibely-'+sourceKey) && !_ovPasteDrafts[pasteKey] && !sessionStorage.getItem(pasteKey))`) != "true" {
				t.Fatal("transferred draft still stored under old task ID")
			}
			return
		}
		if deletedSide == "new-task-drop" {
			b.waitFor("New Task ready", `String(!!window.taskWorkspaceFor(document.querySelector('#task-detail-content[data-task-id=""]')))`, "true")
			drag(`[data-task-list-row=left]`, `#main-content`)
			b.waitFor("drop on New Task opens a single task tab", `String(openVibelyTaskTabs.snapshot().selected==='task:left' && !!document.querySelector('[data-task-pane][data-task-id=left]') && !document.querySelector('.workspace-paired-tab'))`, "true")
			return
		}
		delayNextTask := func() {
			t.Helper()
			b.evaluate(`(()=>{
				const original=window.fetch;
				window.recentSignal=null;
				window.fetch=(url,opts)=>{
					if(new URL(url,location.href).pathname!=='/breadcrumb-selectors/tasks') return original(url,opts);
					window.fetch=original;
					window.recentSignal=opts.signal;
					return new Promise(resolve=>window.finishRecent=()=>resolve(new Response('<a data-breadcrumb-selector-option href="/tasks/left"></a><a data-breadcrumb-selector-option href="/tasks/right"></a>')));
				};
				const input=document.querySelector('[data-task-pane][data-task-id=left] [name=message]');
				input.focus();
				const mac=/Mac|iPhone|iPad/.test(navigator.platform);
				input.dispatchEvent(new KeyboardEvent('keydown',{code:'Period',shiftKey:true,metaKey:mac,ctrlKey:!mac,bubbles:true,cancelable:true}));
			})();'pending'`)
			b.waitFor("shortcut lookup started", `String(window.recentSignal?.aborted===false)`, "true")
		}
		if seedLeft {
			b.click(`[data-workspace-tab="task:left"]`)
			b.waitFor("left conversation active", `String(new URLSearchParams(location.search).get('workspace_task')==='left' && !!document.querySelector('[data-task-pane][data-task-id=left]') && !!document.getElementById('task-thread-runtime-left')?._transcript && !document.querySelector('.htmx-settling'))`, "true")
			if seedSplit {
				// A real focus change establishes the previous conversation for
				// the last-visited shortcut after a move.
				b.waitFor("restored split mounted", `String(document.querySelectorAll('[data-task-pane]').length===2 && !document.querySelector('.htmx-settling') && !!document.getElementById('task-thread-runtime-`+rightID+`')?._transcript)`, "true")
				b.evaluate(`document.querySelector('[data-task-list-row="` + rightID + `"]').click();'select right'`)
				b.waitFor("right conversation active", `new URLSearchParams(location.search).get('workspace_task')`, rightID)
			}
		}
		if deleteDuringSwitch || moveDuringSwitch || shortcutDuringSwitch {
			recoverMove := strings.HasPrefix(deletedSide, "external-switch-recovery-")
			if shortcutDuringSwitch {
				// The pending shortcut depends on focus history from the real drops.
				drag(`[data-task-list-row=left]`, `#main-content`)
				b.waitFor("first task mounted", `String(!!document.querySelector('[data-task-pane][data-task-id=left]') && !document.querySelector('.htmx-settling'))`, "true")
				drag(`[data-task-list-row="`+rightID+`"]`, `#main-content`)
				b.waitFor("split mounted", `String(document.querySelectorAll('[data-task-pane]').length===2 && !document.querySelector('.htmx-settling'))`, "true")
				delayNextTask()
			}
			if recoverMove {
				b.evaluate(`window.oldTask='` + rightID + `';window.newTask='` + movedID + `';
const bar=document.getElementById('desktop-project-tabs').getBoundingClientRect();
openVibelyTaskTabs.drop({task_id:newTask,project_id:'r-bbbbbbbbbbbbbbbb-p2'},bar.left+10,bar.top+10);'open destination'`)
				b.waitFor("destination mounted", `String(!!document.getElementById('task-thread-runtime-'+newTask)?._transcript)`, "true")
				b.evaluate(`window.destination=document.querySelector('[data-task-pane][data-task-id="'+newTask+'"]');document.querySelector('[data-task-list-row="'+oldTask+'"]').click();'select source'`)
				b.waitFor("source selected", `new URLSearchParams(location.search).get('workspace_task')`, rightID)
			}
			b.evaluate(`window.switched='pending';sessionStorage.setItem('openvibely.project-location.p2','/tasks?project_id=p2');document.querySelector('#project-selector').addEventListener('change',e=>e.detail.navigation.then(ok=>window.switched=String(ok)),{once:true});document.querySelector('[data-project-tab=p2]').click();'switch'`)
			b.waitFor("project navigation started", `String(openVibelyNavigationSelectionURL()?.includes('project_id=p2'))`, "true")
			if shortcutDuringSwitch {
				b.evaluate(`finishRecent();'released'`)
				b.waitFor("shortcut lookup settled", `String(recentSignal.aborted)`, "true")
				pending := b.evaluate(`String(!!openVibelyNavigationSelectionURL()?.includes('project_id=p2') && location.search.includes('workspace_task=left'))`)
				close(releaseSwitch)
				if pending != "true" {
					t.Fatal("late shortcut interrupted the pending project switch")
				}
				b.waitFor("project switch completes after shortcut", `String(switched==='true' && location.search==='?project_id=p2' && !!document.querySelector('[data-project-page]'))`, "true")
				return
			}
			if moveDuringSwitch {
				mu.Lock()
				retired = true
				mu.Unlock()
				if recoverMove {
					b.evaluate(`openVibelyTaskTabs.revalidateProject('p2');'recover'`)
					b.waitFor("recovery retires source", `String(!openVibelyTaskTabs.hasTask(oldTask) && openVibelyTaskTabs.hasTask(newTask))`, "true")
					pending := b.evaluate(`String(!!openVibelyNavigationSelectionURL()?.includes('project_id=p2'))`)
					close(releaseSwitch)
					if pending != "true" {
						t.Fatal("move recovery interrupted the pending switch")
					}
					if strings.HasSuffix(deletedSide, "-failure") {
						b.waitFor("failed switch reveals existing destination", `String(switched==='false' && destination.offsetWidth>0 && new URLSearchParams(location.search).get('workspace_task')===newTask && openVibelyTaskTabs.hasTask('left'))`, "true")
					} else {
						b.waitFor("switch wins over recovery", `String(switched==='true' && location.search==='?project_id=p2' && !!document.querySelector('[data-project-page]'))`, "true")
					}
					return
				}
				id, project := movedID, remoteProject
				if strings.Contains(deletedSide, "retirement") {
					id, project = rightID, "p2"
				}
				b.evaluate(`window.partner=document.querySelector('[data-task-pane][data-task-id=left]');
 const input=document.querySelector('[data-task-pane][data-task-id="` + rightID + `"] [name=message]');
 input.value='keep draft';input.dispatchEvent(new Event('input',{bubbles:true}));
 window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{task_moved:true,task_id:'` + id + `',project_id:'` + project + `'}}));'move'`)
				close(releaseSwitch)
				b.waitFor("saved tab follows move", `String(openVibelyTaskTabs.hasTask('`+movedID+`') && !openVibelyTaskTabs.hasTask('`+rightID+`'))`, "true")
				if strings.HasSuffix(deletedSide, "-failure") {
					b.waitFor("only moved conversation reloads", `String(switched==='false' && partner.isConnected && location.search.includes('project_id=p1') && document.querySelector('[data-task-pane][data-task-id="`+movedID+`"] [name=message]')?.value==='keep draft')`, "true")
				} else {
					b.waitFor("switch wins over move", `String(switched==='true' && location.search==='?project_id=p2' && !!document.querySelector('[data-project-page]') && !document.querySelector('[data-task-pane]'))`, "true")
				}
				// The switch can finish before the queued workspace save reaches the server.
				require.Eventually(t, func() bool {
					mu.Lock()
					defer mu.Unlock()
					return strings.Contains(saved, `"task_id":"`+movedID+`"`) && !strings.Contains(saved, `"task_id":"`+rightID+`"`)
				}, 5*time.Second, 20*time.Millisecond, "persist moved task before closing the browser")
				return
			}
			pending := b.evaluate(`openVibelyTaskTabs.deleteTask({task_id:'left',project_id:'p1'}); String(!!openVibelyNavigationSelectionURL()?.includes('project_id=p2') && !openVibelyTaskTabs.hasTask('left'))`)
			close(releaseSwitch)
			if pending != "true" {
				t.Fatal("deletion interrupted the pending switch")
			}
			if deletedSide == "delete-switch-last-failure" {
				b.waitFor("failed switch after last deletion returns to original list", `String(switched==='false' && location.search==='?project_id=p1' && !!document.querySelector('[data-project-page]') && !document.querySelector('[data-workspace-tab]'))`, "true")
			} else if deletedSide == "delete-switch-failure" {
				b.waitFor("failed switch shows surviving task", `String(switched==='false' && document.querySelector('#project-selector').value==='p1' && location.search.includes('project_id=p1') && location.search.includes('workspace_task=right') && document.querySelectorAll('[data-task-pane]').length===1 && !!document.querySelector('[data-task-pane][data-task-id=right]'))`, "true")
			} else {
				b.waitFor("switch completes after deletion", `String(switched==='true' && location.search==='?project_id=p2' && !!document.querySelector('[data-project-page]') && !openVibelyTaskTabs.hasTask('left'))`, "true")
			}
			return
		}
		if deletedSide == "computer-permission" {
			b.evaluate(`const computer=openVibelyLive.computer;
window.permissionsByStream=new Map();
openVibelyLive.computer=(project,task,...args)=>{
 const stream=computer(project,task,...args);
 if (!task) {
  permissionsByStream.set(stream,project);
  const close=stream.close.bind(stream);
  stream.close=()=>{permissionsByStream.delete(stream);close()};
 }
 return stream;
};'track permission streams'`)
			const active = `Array.from(permissionsByStream.values()).sort().join(',')`
			drag(`[data-task-list-row=left]`, `#main-content`)
			b.waitFor("single permission stream", active, "p1")
			drag(`[data-task-list-row=right]`, `#main-content`)
			b.waitFor("both visible panes subscribed", active, "p1,p2")
			drag(`[data-task-list-row=third]`, `#desktop-project-titlebar`)
			b.waitFor("third task visible", `String(!!document.querySelector('[data-task-pane][data-task-id=third]')?.offsetWidth)`, "true")
			b.waitFor("inactive split unsubscribed", active, "p2")
			b.evaluate(`document.dispatchEvent(new Event('computer-setting-changed'));'settings changed'`)
			b.waitFor("settings refresh skips inactive panes", active, "p2")
			b.evaluate(`document.querySelector('[data-task-list-row=left]').click();'restore split'`)
			b.waitFor("cached split resubscribed", active, "p1,p2")
			b.evaluate(`document.querySelector('a[data-nav-base="/tasks"]').click();'leave workspace'`)
			b.waitFor("permission streams closed", `String(permissionsByStream.size)`, "0")
			return
		}
		if strings.HasPrefix(deletedSide, "close-project-") {
			closing, selected := "p1", "project:p1"
			switch deletedSide {
			case "close-project-task", "close-project-reload", "close-project-unrelated":
				drag(`[data-task-list-row=left]`, `#main-content`)
				b.waitFor("task selected", `String(!!document.querySelector('[data-task-pane][data-task-id=left]') && !document.querySelector('.htmx-settling'))`, "true")
				b.evaluate(`window.originalPane=document.querySelector('[data-task-pane]');'ready'`)
				selected = "task:left"
			case "close-project-active", "close-project-unsaved":
				selected = "project:p2"
			case "close-project-background":
				closing = "p2"
			}
			b.evaluate(`window.oldURL=location.href;sessionStorage.setItem('openvibely.project-location.p2','/tasks?project_id=p2');'ready'`)
			if deletedSide == "close-project-unsaved" || deletedSide == "close-project-background" {
				b.evaluate(`window.editor=document.createElement('div');editor.dataset.automationYamlBuilder='';editor.hasUnsavedAutomationChanges=()=>true;document.getElementById('main-content').appendChild(editor);'ready'`)
			}
			if deletedSide == "close-project-unsaved" {
				b.evaluate(`document.querySelector('[data-close-project=p1]').click();'close'`)
				b.waitFor("discard dialog before closing", `String(document.getElementById('app_confirm_modal').open)`, "true")
				b.cancelAppConfirmation()
				b.waitFor("cancel keeps editor and enables close", `String(editor.isConnected && location.href===oldURL && openVibelyTaskTabs.snapshot().selected==='project:p1' && !!document.querySelector('[data-close-project=p1]:enabled'))`, "true")
			}
			b.evaluate(`document.querySelector('[data-close-project=` + closing + `]').click();'close'`)
			if deletedSide == "close-project-unsaved" {
				b.waitFor("discard dialog on retry", `String(document.getElementById('app_confirm_modal').open)`, "true")
				b.click(`#app_confirm_modal [data-confirm-accept]`)
			}
			b.waitFor("project removed", `String(!document.querySelector('[data-project-tab=`+closing+`]') && !openVibelyTaskTabs.snapshot().tabs.some(t=>t.project_id==='`+closing+`'))`, "true")
			if actual := b.evaluate(`openVibelyTaskTabs.snapshot().selected`); actual != selected {
				t.Fatalf("selected %s, want %s", actual, selected)
			}
			if selected == "project:p2" {
				b.waitFor("next project visible", `String(location.search==='?project_id=p2' && !!document.querySelector('[data-project-page]'))`, "true")
			} else if b.evaluate(`String(location.href===oldURL && (!window.originalPane || originalPane.isConnected))`) != "true" {
				t.Fatal("closing a background project navigated away")
			}
			if selected == "task:left" {
				if deletedSide == "close-project-reload" {
					require.Eventually(t, func() bool {
						mu.Lock()
						defer mu.Unlock()
						return len(pinned) == 1 && pinned[0] == "p2" && strings.Contains(saved, `"selected":"task:left"`) && !strings.Contains(saved, `"id":"project:p1"`)
					}, 5*time.Second, 20*time.Millisecond, "closed project was not saved")
					b.reload()
					b.waitFor("task restored after reload", `String(!window.originalPane && !!document.querySelector('[data-task-pane][data-task-id=left]') && openVibelyTaskTabs.snapshot().selected==='task:left')`, "true")
					if b.evaluate(`Array.from(document.querySelectorAll('[data-project-tab]'),t=>t.dataset.projectTab).join(',')`) != "p2" {
						t.Fatal("refresh reopened the closed sidebar project")
					}
				}
				remaining := "p2"
				if deletedSide == "close-project-unrelated" {
					remaining = "p3"
					b.evaluate(`document.querySelector('[data-close-project=p2]').click();'close second'`)
					if b.evaluate(`String(originalPane.isConnected && location.href===oldURL && Array.from(document.querySelectorAll('[data-project-tab]'),el=>el.dataset.projectTab).join(',')==='p3')`) != "true" {
						t.Fatal("closing the second project should leave only project three and the active task")
					}
				}
				b.evaluate(`sessionStorage.setItem('openvibely.project-location.` + remaining + `','/tasks?project_id=` + remaining + `');document.querySelector('[data-close-workspace-task=left]').click();'close task'`)
				b.waitFor("remaining project selected", `String(location.search==='?project_id=`+remaining+`' && !!document.querySelector('[data-project-page]') && document.querySelector('#project-selector').value==='`+remaining+`' && document.querySelector('[data-project-tab][aria-selected=true]')?.dataset.projectTab==='`+remaining+`' && openVibelyTaskTabs.snapshot().selected==='project:`+remaining+`' && openVibelyTaskTabs.snapshot().tabs.length===1)`, "true")
			}
			return
		}
		if deletedSide == "failed-switch" {
			drag(`[data-task-list-row=left]`, `#main-content`)
			b.waitFor("task selected", `String(!!document.querySelector('[data-task-pane][data-task-id=left]') && !document.querySelector('.htmx-settling'))`, "true")
			b.evaluate(`window.originalPane=document.querySelector('[data-task-pane]');window.oldURL=location.href;window.switched='pending';sessionStorage.setItem('openvibely.project-location.p2','/tasks?project_id=p2');document.querySelector('#project-selector').addEventListener('change',e=>e.detail.navigation.then(ok=>window.switched=String(ok)),{once:true});document.querySelector('[data-project-tab=p2]').click();'switch'`)
			b.waitFor("switch failed", `String(window.switched)`, "false")
			require.Contains(t, b.evaluate(`JSON.stringify(switchErrors)`), "Could not switch projects")
			b.waitFor("failed switch retains active task", `String(originalPane.isConnected && location.href===oldURL && document.querySelector('#project-selector').value==='p1' && openVibelyTaskTabs.snapshot().selected==='task:left' && !!document.querySelector('[data-workspace-tab][aria-selected=true]'))`, "true")
			b.evaluate(`document.querySelector('[data-project-tab=p1]').click();'return'`)
			b.waitFor("original project remains clickable", `String(!!document.querySelector('[data-project-page]') && openVibelyTaskTabs.snapshot().selected==='project:p1' && !!document.querySelector('[data-workspace-tab]'))`, "true")
			return
		}
		if deletedSide == "tasks-link" {
			const tasksSelected = `String(document.querySelector('a[data-nav-base="/tasks"]').getAttribute("aria-current") === "page")`
			drag(`[data-task-list-row=left]`, `#main-content`)
			for _, count := range []string{"1", "2"} {
				if count == "2" {
					drag(`[data-task-list-row=right]`, `#main-content`)
				}
				b.waitFor("task panes mounted", `String(document.querySelectorAll('[data-task-pane]').length)`, count)
				b.waitFor("Tasks deselected in task view", tasksSelected, "false")
				b.evaluate(`document.querySelector('a[data-nav-base="/tasks"]').click();'return to list'`)
				b.waitFor("Tasks opens the list", `String(!!document.querySelector('[data-project-page]') && !location.search.includes('workspace_tab') && !document.querySelector('[data-task-pane]'))`, "true")
				b.waitFor("Tasks selected on the board", tasksSelected, "true")
				b.waitFor("task tabs retained", `String(document.querySelectorAll('[data-close-workspace-task]').length)`, count)
				b.evaluate(`document.querySelector('[data-workspace-tab]').click();'reopen tab'`)
				b.waitFor("reopened conversations", `String(document.querySelectorAll('[data-task-pane]').length)`, count)
				b.waitFor("Tasks deselected after reopening", tasksSelected, "false")
			}
			// Simulate a location saved by an older version for the other project.
			b.evaluate(`sessionStorage.setItem('openvibely.project-location.p2','/tasks?project_id=p2&workspace_tab=task:left&workspace_task=left&task_project=p1');document.querySelector('[data-project-tab=p2]').click();'switch project'`)
			b.waitFor("ignore legacy task-tab location", `String(location.pathname+location.search==='/tasks?project_id=p2' && !!document.querySelector('[data-project-page]'))`, "true")
			b.evaluate(`document.querySelector('[data-project-tab=p1]').click();'return to first project'`)
			b.waitFor("project retains its original list URL", `String(location.pathname+location.search==='/tasks?project_id=p1' && !!document.querySelector('[data-project-page]'))`, "true")
			beforeReload := b.evaluate(`String(performance.timeOrigin)`)
			b.reload()
			b.waitFor("reload keeps list and saved pair", `String(performance.timeOrigin!==`+beforeReload+` && document.readyState==='complete' && !!document.querySelector('[data-project-page]') && !document.querySelector('[data-task-pane]') && !!document.querySelector('.workspace-paired-tab'))`, "true")
			return
		}
		if deletedSide == "history-project" {
			// The task belongs to p2, but its history entry was viewed from p1.
			drag(`[data-task-list-row=right]`, `#main-content`)
			b.waitFor("task viewed from first project", `String(new URLSearchParams(location.search).get('project_id')==='p1' && !!document.querySelector('[data-task-pane][data-task-id=right]'))`, "true")
			b.evaluate(`sessionStorage.setItem('openvibely.project-location.p2','/tasks?project_id=p2');document.querySelector('[data-project-tab=p2]').click();'switch'`)
			b.waitFor("second project list", `String(location.search==='?project_id=p2' && document.querySelector('#project-selector').value==='p2' && !!document.querySelector('[data-project-page]') && !document.querySelector('.htmx-settling'))`, "true")
			b.evaluate(`openVibelyTaskTabs.deleteTask({task_id:'right',project_id:'p2'});history.back();'back'`)
			b.waitFor("deleted task returns to the original browsing project", `String(location.pathname+location.search==='/tasks?project_id=p1' && document.querySelector('#project-selector').value==='p1' && openVibelyTaskTabs.snapshot().selected==='project:p1' && !!document.querySelector('[data-project-page]') && !document.querySelector('[data-workspace-tab]'))`, "true")
			return
		}
		if deletedSide == "navigation" {
			// Before HTMX binds the sidebar links, clicking A loads a new document and Back replaces the CDP context.
			b.waitFor("sidebar links settled", `String(!!document.querySelector('#task-list-groups:not(.htmx-settling) [data-task-list-row=left]'))`, "true")
			b.evaluate(`document.querySelector('[data-task-list-row=left]').click();'visit task A'`)
			b.waitFor("ordinary task A", `String(!!document.querySelector('[data-task-pane-slot=left]:not([hidden]) [data-task-pane]') && location.pathname==='/tasks/left' && !!document.querySelector('[data-task-list-row=right]'))`, "true")
			b.evaluate(`window.entryCount=history.length;'count'`)
			drag(`[data-task-list-row=right]`, `#main-content`)
			b.waitFor("pair from ordinary task", `String(document.querySelectorAll('[data-task-pane]').length===2)`, "true")
			b.evaluate(`document.querySelector('[data-close-workspace-task=right]').click();'close B'`)
			b.waitFor("layout changes replace current entry", `String(history.length===entryCount && !history.state?.workspaceTabs && document.querySelectorAll('[data-task-pane]').length===1)`, "true")
			b.evaluate(`history.back();'back to list'`)
			b.waitFor("Back returns to list without reopening B", `String(location.pathname==='/tasks' && !!document.querySelector('[data-project-page]') && !document.querySelector('[data-close-workspace-task=right]') && !!document.querySelector('[data-close-workspace-task=left]'))`, "true")
			b.evaluate(`history.forward();'forward to A'`)
			b.waitFor("Forward keeps B closed", `String(!!document.querySelector('[data-task-pane][data-task-id=left]') && !document.querySelector('[data-close-workspace-task=right]'))`, "true")
			b.waitFor("sidebar after Forward", `String(!!document.querySelector('[data-task-list-row=right]'))`, "true")
			drag(`[data-task-list-row=right]`, `#desktop-project-titlebar`)
			b.waitFor("B loaded separately", `String(!!document.querySelector('[data-task-pane][data-task-id=right]'))`, "true")
			// Use a separate pointer gesture so the drag's synthetic click guard has cleared.
			b.click(`[data-task-list-row=left]`)
			b.waitFor("A active", `window.openVibelyTaskTabs.snapshot().selected`, "task:left")
			b.evaluate(`document.querySelector('[data-close-workspace-task=right]').click();history.back();'visit closed B'`)
			b.waitFor("Back visits B without recreating its tab", `String(location.pathname==='/tasks/right' && !!document.querySelector('[data-task-pane-slot=right]:not([hidden]) [data-task-pane]') && !document.querySelector('[data-close-workspace-task=right]') && !!document.querySelector('[data-close-workspace-task=left]'))`, "true")
			b.evaluate(`history.forward();'forward to open A'`)
			b.waitFor("Forward survives ordinary B visit", `String(!!document.querySelector('[data-task-pane][data-task-id=left]') && !document.querySelector('[data-close-workspace-task=right]'))`, "true")
			return
		}
		drag(`[data-task-list-row=left]`, `#main-content`)
		b.waitFor("drop on board explicitly opens a task tab", `String(document.querySelectorAll('[data-workspace-tab]').length===1 && !!document.querySelector('[data-task-pane][data-task-id=left]'))`, "true")
		b.waitFor("single task controller ready", `String(!!window.taskWorkspaceFor(document.querySelector('[data-task-pane]')))`, "true")
		if deletedSide == "drop-left" {
			drag(`[data-task-list-row=right]`, `#main-content`)
			b.waitFor("sidebar drop opens on the left", `String([...document.querySelectorAll('[data-task-pane-slot]:not([hidden])')].map(el=>el.dataset.taskPaneSlot).join(',')==='right,left' && openVibelyTaskTabs.snapshot().tabs.some(t=>t.kind==='split' && t.focused_task_id==='right' && t.tasks[0].task_id==='right'))`, "true")
			require.Eventually(t, func() bool {
				mu.Lock()
				defer mu.Unlock()
				return strings.Contains(saved, `"split"`) && strings.Index(saved, `"task_id":"right"`) < strings.Index(saved, `"task_id":"left"`)
			}, 5*time.Second, 20*time.Millisecond, "left drop order saved")
			b.evaluate(`window.beforeDropReload=true;'ready'`)
			b.reload()
			b.waitFor("left drop order restored", `String(!window.beforeDropReload && [...document.querySelectorAll('[data-task-pane-slot]:not([hidden])')].map(el=>el.dataset.taskPaneSlot).join(',')==='right,left')`, "true")
			return
		}
		if strings.HasPrefix(deletedSide, "return-") {
			drag(`[data-task-list-row=right]`, `#desktop-project-tabs`)
			b.waitFor("right loaded", `String(!!document.querySelector('[data-task-pane][data-task-id=right]'))`, "true")
			b.evaluate(`document.querySelector('[data-task-list-row=left]').click();'select left'`)
			b.waitFor("left selected", `openVibelyTaskTabs.snapshot().selected`, "task:left")
			b.evaluate(`openVibelyTaskTabs.moveTask('right','` + remoteID + `','` + remoteProject + `');document.querySelector('[data-close-workspace-task="` + remoteID + `"]').click();'closed'`)
			b.waitFor("closed remote tab", `String(openVibelyTaskTabs.movedTask('right')?.task_id==='`+remoteID+`' && !document.querySelector('[data-close-workspace-task="`+remoteID+`"]'))`, "true")
			b.evaluate(`sessionStorage.setItem('openvibely-task-thread-draft-` + remoteID + `','edited while remote');'stored'`)
			if deletedSide == "return-live" {
				b.evaluate(`window.dispatchEvent(new CustomEvent('live-task-state',{detail:{tasks:{right:{project_id:'p2'}}}}));'returned'`)
			} else {
				b.evaluate(`openVibelyTaskTabs.moveTask('` + remoteID + `','right','p2');'returned'`)
			}
			if got := b.evaluate(`String(!openVibelyTaskTabs.movedTask('right') && openVibelyTaskTabs.movedTask('` + remoteID + `')?.task_id==='right' && document.querySelectorAll('[data-workspace-tab]').length===1)`); got != "true" {
				t.Fatalf("unexpected saved moves after returning with tab closed: %s", b.evaluate(`sessionStorage.getItem('workspace-task-moves')`))
			}
			b.reload()
			b.waitFor("left restored", `String(!!window.openVibelyTaskTabs?.currentConversation() && !!document.querySelector('[data-task-list-row=right]'))`, "true")
			drag(`[data-task-list-row=right]`, `#main-content`)
			b.waitFor("returned task can split after reload", `String(!!document.querySelector('.workspace-paired-tab') && !!document.querySelector('[data-task-pane][data-task-id=right]'))`, "true")
			b.waitFor("closed task draft follows the return", `document.querySelector('[data-task-pane][data-task-id=right] [name=message]')?.value || ''`, "edited while remote")
			return
		}
		if deletedSide == "last-visited" {
			b.evaluate(`window.inputFor=id=>taskPaneElement(document.querySelector('[data-task-pane][data-task-id="'+id+'"]'),'task-message-input');window.firstInput=inputFor('left');'ready'`)
			shortcut := func(code, from, to string) {
				t.Helper()
				b.evaluate(`(()=>{const input=inputFor('` + from + `');input.focus();const mac=/Mac|iPhone|iPad/.test(navigator.platform);input.dispatchEvent(new KeyboardEvent('keydown',{code:'` + code + `',shiftKey:true,metaKey:mac,ctrlKey:!mac,bubbles:true,cancelable:true}));})();'shortcut'`)
				b.waitFor(code+" from "+from+" to "+to, `String(new URLSearchParams(location.search).get('workspace_task')==='`+to+`' && document.activeElement===inputFor('`+to+`') && inputFor('left')===firstInput)`, "true")
				wantTitle := strings.ToUpper(to[:1]) + to[1:] + " conversation - OpenVibely"
				if got := b.evaluate(`document.title`); got != wantTitle {
					t.Fatalf("browser title after switching to %s = %q, want %q", to, got, wantTitle)
				}
			}
			drag(`[data-task-list-row=third]`, `#desktop-project-titlebar`)
			b.waitFor("second task open", `String(!!document.querySelector('[data-task-pane][data-task-id=third]')?.offsetWidth)`, "true")
			b.evaluate(`document.querySelector('[data-task-list-row=left]').click();'return'`)
			b.waitFor("cached left selected", `String(!!firstInput.offsetWidth)`, "true")
			shortcut("KeyL", "left", "third")
			b.waitFor("last visited follows third's project", `document.querySelector('#project-selector').value`, "p2")
			shortcut("KeyL", "third", "left")
			b.waitFor("last visited returns to left's project", `document.querySelector('#project-selector').value`, "p1")
			drag(`[data-task-list-row=right]`, `#main-content`)
			b.waitFor("paired right active", `String(!!document.querySelector('[data-task-pane][data-task-id=right]')?.offsetWidth && new URLSearchParams(location.search).get('workspace_task')==='right')`, "true")
			shortcut("KeyL", "left", "right")
			shortcut("KeyL", "right", "left")
			for _, other := range []string{"right", "third"} {
				// Delay the shortcut response until the user has left and returned to left.
				delayNextTask()
				b.evaluate(`openVibelyTaskTabs.activateVisited('` + other + `');'leave'`)
				b.waitFor("left lost selection", `new URLSearchParams(location.search).get('workspace_task')`, other)
				b.evaluate(`openVibelyTaskTabs.activateVisited('left');'return'`)
				b.waitFor("left regained selection", `new URLSearchParams(location.search).get('workspace_task')`, "left")
				if got := b.evaluate(`finishRecent();String(recentSignal.aborted)`); got != "true" {
					t.Fatalf("pending shortcut survived selection of %s", other)
				}
				if got := b.evaluate(`new URLSearchParams(location.search).get('workspace_task')`); got != "left" {
					t.Fatalf("late shortcut selected %s", got)
				}
			}
			shortcut("Period", "left", "right")
			shortcut("Period", "right", "third")
			shortcut("Comma", "third", "right")
			shortcut("Comma", "right", "left")
			b.waitFor("pair remains open", `String(!!inputFor('right').offsetWidth && !!firstInput.offsetWidth && document.querySelectorAll('[data-workspace-tab]').length===2)`, "true")
			if got := b.evaluate(`inputFor('right').focus();document.title`); got != "Right conversation - OpenVibely" {
				t.Fatalf("browser title immediately after focusing right composer = %q", got)
			}
			return
		}
		if strings.HasPrefix(deletedSide, "drag-") {
			source := `[data-task-list-row=right]`
			if deletedSide != "drag-row" {
				drag(source, `#desktop-project-tabs`)
				b.waitFor("right loaded", `String(!!document.querySelector('[data-task-pane][data-task-id=right]'))`, "true")
				b.evaluate(`document.querySelector('[data-task-list-row=left]').click();'select left'`)
				b.waitFor("left selected", `openVibelyTaskTabs.snapshot().selected`, "task:left")
				if deletedSide != "drag-move-row" {
					source = `[data-workspace-tab="task:right"]`
				}
			}
			if deletedSide == "drag-move-press-other" {
				source = `[data-workspace-tab="task:left"]`
			}
			if strings.HasPrefix(deletedSide, "drag-move-press") {
				from := point(source)
				b.call("Input.dispatchMouseEvent", map[string]any{"type": "mousePressed", "x": from.X, "y": from.Y, "button": "left", "buttons": 1, "clickCount": 1}, nil)
				if got := b.evaluate(fmt.Sprintf(`String(openVibelyTaskTabs.moveTask(%q,%q,%q))`, moving.ID, remoteID, remoteProject)); got != "true" {
					t.Fatal("move failed")
				}
				b.call("Input.dispatchMouseEvent", map[string]any{"type": "mouseReleased", "x": from.X, "y": from.Y, "button": "left", "buttons": 0, "clickCount": 1}, nil)
				if got := b.evaluate(`document.querySelector('[data-close-workspace-task="` + remoteID + `"]')?.click();openVibelyTaskTabs.snapshot().tabs.flatMap(t=>t.tasks||[]).map(r=>r.task_id).join(',')`); got != "left" {
					t.Fatalf("close after move left tasks %q", got)
				}
				return
			}
			drag(source, "#main-content")
			if moveDuringDrag {
				if got := b.evaluate(`String((()=>{const r=document.querySelector('#main-content').getBoundingClientRect();return openVibelyTaskTabs.drop({task_id:'right',project_id:'p2'},r.left+60,r.top+18,{task_id:'left',project_id:'p1'})})())`); got != "false" {
					t.Fatal("accepted a stale drop")
				}
				expected := "left," + remoteID
				if moving.ID == "left" {
					expected = remoteID + ",right"
				}
				b.waitFor("two separate tabs with updated identity", `openVibelyTaskTabs.snapshot().tabs.filter(t=>t.kind==='task').map(t=>t.tasks[0].task_id).join(',')`, expected)
				b.waitFor("updated tab controls", `Array.from(document.querySelectorAll('#desktop-project-tabs [data-close-workspace-task]'),e=>e.dataset.closeWorkspaceTask).join(',')`, expected)
				return
			}
			survivor := "left"
			if deletedSide == "drag-target" {
				survivor = "right"
			}
			b.waitFor("only survivor remains", `openVibelyTaskTabs.snapshot().tabs.flatMap(t=>t.tasks||[]).map(r=>r.task_id).join(',')`, survivor)
			return
		}
		b.evaluate(`window.renameTask=(task,title)=>window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_board_updated',task_id:task,task_name:title}}));window.originalTabButton=document.querySelector('[data-workspace-tab="task:left"]');renameTask('left','Renamed single task');'rename single'`)
		b.waitFor("single tab title and accessible controls update in place", `String(originalTabButton===document.querySelector('[data-workspace-tab="task:left"]') && originalTabButton.textContent==='Renamed single task' && originalTabButton.getAttribute('aria-label')==='Renamed single task' && originalTabButton.dataset.ovTooltip===document.querySelector('[data-project-tab]').dataset.ovTooltip && !originalTabButton.querySelector('[title],[data-ov-tooltip]') && document.querySelector('[data-close-workspace-task=left]').getAttribute('aria-label')==='Close task tab: Renamed single task')`, "true")
		b.evaluate(`window.taskWorkspaceFor(document.querySelector('[data-task-pane]')).openChanges();history.back();'single back'`)
		b.waitFor("single task Back restores conversation", `String(window.taskPaneElement(document.querySelector('[data-task-pane]'),'tab-changes').classList.contains('hidden'))`, "true")
		b.evaluate(`history.forward();'single forward'`)
		b.waitFor("single task Forward restores Changes", `String(!window.taskPaneElement(document.querySelector('[data-task-pane]'),'tab-changes').classList.contains('hidden'))`, "true")
		checkReviewDraft := func() {
			b.waitFor("review line ready", `String(!!document.querySelector('[data-task-pane][data-task-id=left] tr.diff-review-line') && !document.querySelector('.htmx-settling'))`, "true")
			b.evaluate(`localStorage.setItem('openvibely.lastSettingsSection','/themes#themes');
openInlineCommentForm(document.querySelector('[data-task-pane][data-task-id=left] tr.diff-review-line'));
window.reviewInput=document.querySelector('[data-task-pane][data-task-id=left] .review-comment-form textarea');
reviewInput.value='Unsaved review';'draft'`)
			for _, back := range []string{`document.querySelector('[data-settings-back]').click()`, `history.back()`} {
				b.evaluate(`window.returnURL=location.href;document.querySelector('[data-settings-entry]').click();'settings'`)
				b.waitFor("Settings over review", `String(!!document.querySelector('#settings-content #themes-container') && !document.querySelector('.htmx-settling'))`, "true")
				b.evaluate(`window.historyFetch=null;document.addEventListener('htmx:historyCacheMiss',e=>window.historyFetch=e.detail.xhr,{once:true});` + back + `;'back'`)
				b.waitFor("review retained via "+back, `String(location.href===returnURL && !document.querySelector('#settings-content, #settings-retained-workspace') && (!historyFetch || historyFetch.readyState===0 || historyFetch.readyState===4) && reviewInput===document.querySelector('[data-task-pane][data-task-id=left] .review-comment-form textarea') && reviewInput.value==='Unsaved review')`, "true")
			}
			b.evaluate(`reviewInput.closest('.review-comment-form').querySelector('.review-cancel-btn').click();'cancel'`)
		}
		checkChangesScroll := func(expected string) {
			b.evaluate(`window.diffPanels=()=>Array.from(document.querySelectorAll('[data-task-pane]'),pane=>taskPaneElement(pane,'tab-changes'));
window.diffOffsets=[` + expected + `];'positions'`)
			for _, back := range []string{`document.querySelector('[data-settings-back]').click()`, `history.back()`} {
				b.waitFor("long diffs ready", `String(diffPanels().length===diffOffsets.length && diffPanels().every(panel=>panel.querySelector('tr.diff-review-line') && panel.scrollHeight-panel.clientHeight>900) && !document.querySelector('.htmx-settling'))`, "true")
				b.evaluate(`diffPanels().forEach((panel,i)=>panel.scrollTop=diffOffsets[i]);document.querySelector('[data-settings-entry]').click();'settings'`)
				b.waitFor("Settings over scrolled diffs", `String(!!document.querySelector('#settings-content #themes-container') && !document.querySelector('.htmx-settling'))`, "true")
				b.evaluate(back + `;'back'`)
				b.waitFor("independent diff positions via "+back, `String(!document.querySelector('#settings-content') && diffPanels().map(panel=>panel.querySelector('tr.diff-review-line') && panel.scrollTop))`, expected)
			}
		}
		if deletedSide == "settings" {
			checkReviewDraft()
			checkChangesScroll("620")
		}
		if deletedSide == "explorer" {
			b.waitFor("single tab shows its file tree", `String(!!document.querySelector('[data-explorer-path="left.go"]'))`, "true")
		}
		b.evaluate(`window.taskWorkspaceFor(document.querySelector('[data-task-pane]')).openThread();'single conversation'`)
		b.evaluate(`document.querySelector('[data-task-list-row=third]').click();'ordinary navigation'`)
		b.waitFor("unopened sidebar task remains in project", `String(!!document.querySelector('[data-task-pane-slot=third]:not([hidden]) [data-task-pane]') && document.querySelectorAll('[data-workspace-tab]').length===1)`, "true")
		b.evaluate(`document.querySelector('[data-task-list-row=left]').click();'existing task'`)
		b.waitFor("sidebar activates existing task tab", `String(!!document.querySelector('[data-workspace-tab][aria-selected=true]') && !!document.querySelector('[data-task-pane][data-task-id=left]'))`, "true")
		drag(`[data-task-list-row="`+rightID+`"]`, `#main-content`)
		b.waitFor("drop into conversation creates one paired tab", `String(document.querySelectorAll('[data-workspace-tab]').length===1 && document.querySelectorAll('[data-close-workspace-task]').length===2 && document.querySelectorAll('[data-task-pane]').length===2)`, "true")
		b.waitFor("both actual conversation runtimes", `String(!!document.getElementById('task-thread-runtime-left')?._transcript && !!document.getElementById('task-thread-runtime-`+rightID+`')?._transcript)`, "true")
		if strings.HasPrefix(deletedSide, "external-duplicate-") {
			b.evaluate(`window.oldTask='` + rightID + `';window.newTask='` + movedID + `';
const bar=document.getElementById('desktop-project-tabs').getBoundingClientRect();
openVibelyTaskTabs.drop({task_id:newTask, project_id:'r-bbbbbbbbbbbbbbbb-p2'},bar.left+10,bar.top+10);'open destination'`)
			b.waitFor("destination loaded alongside cached source pair", `String(!!document.getElementById('task-thread-runtime-'+newTask)?._transcript && document.querySelectorAll('[data-task-pane]').length===3)`, "true")
			b.evaluate(`window.draftInput=id=>document.querySelector('[data-task-pane][data-task-id="'+id+'"] [name=message]');
window.destinationInput=draftInput(newTask);
window.fillDraft=(input,text)=>{
 input.value=text;input.dispatchEvent(new Event('input',{bubbles:true}));
 const clipboard=new DataTransfer();clipboard.setData('text/plain',text.repeat(700));
 input.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:clipboard}));
};
fillDraft(draftInput(oldTask),'source draft');window.expectedDraft='source draft';'draft'`)
			if !strings.Contains(deletedSide, "-empty-") {
				b.evaluate(`expectedDraft='keep destination draft';fillDraft(destinationInput,expectedDraft);'draft'`)
			}
			b.waitFor("source pasted text ready", `String(!!draftInput(oldTask).form.querySelector('.ov-paste-title'))`, "true")
			if strings.HasSuffix(deletedSide, "-retirement") {
				b.evaluate(`document.querySelector('[data-task-list-row="'+oldTask+'"]').click();'select source'`)
				b.waitFor("old task selected", `new URLSearchParams(location.search).get('workspace_task')`, rightID)
				b.evaluate(`window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_board_updated',task_moved:true,task_id:oldTask,project_id:'p2'}}));'retire'`)
			} else {
				b.evaluate(`const originalFetch=window.fetch;window.fetch=(url,opts)=>originalFetch(url,{...opts,headers:{...opts?.headers,'X-Test-Reconnect':'1'}});openVibelyTaskTabs.revalidateProject('p2').finally(()=>window.fetch=originalFetch);'reconnect'`)
			}
			b.waitFor("source removed, partner and destination retained", `String(openVibelyTaskTabs.snapshot().tabs.flatMap(t=>t.tasks||[]).map(r=>r.task_id).join(',')==='left,'+newTask && !document.querySelector('[data-task-pane][data-task-id="'+oldTask+'"]') && destinationInput.offsetWidth>0 && new URLSearchParams(location.search).get('workspace_task')===newTask && openVibelyTaskTabs.movedTask(oldTask)?.task_id===newTask)`, "true")
			b.waitFor("destination text and pasted attachment in composer and storage", `String(destinationInput.value===expectedDraft && window._taskThreadDrafts['task-thread-draft-'+newTask]===expectedDraft && destinationInput.form.querySelectorAll('.ov-paste-title').length===1 && destinationInput.form.querySelector('.ov-paste-title').textContent.startsWith(expectedDraft) && JSON.parse(sessionStorage.getItem(destinationInput.form.dataset.attachmentStateKey+'-pasted-text'))?.[0]?.text===expectedDraft.repeat(700))`, "true")
			b.reload()
			b.waitFor("only destination and partner restore", `String(typeof oldTask==='undefined' && !!document.getElementById('task-thread-runtime-`+movedID+`')?._transcript && document.querySelectorAll('[data-workspace-tab]').length===2 && !!document.querySelector('[data-close-workspace-task=left]'))`, "true")
			return
		}
		if strings.HasPrefix(deletedSide, "settings-") {
			if deletedSide == "settings-move-retained" {
				b.evaluate(`taskWorkspaceFor(document.querySelector('[data-task-pane][data-task-id=left]')).openChanges();'left changes'`)
				b.waitFor("review line", `String(!!document.querySelector('[data-task-id=left] tr.diff-review-line'))`, "true")
				b.evaluate(`openInlineCommentForm(document.querySelector('[data-task-id=left] tr.diff-review-line'));window.reviewInput=document.querySelector('.review-comment-form textarea');reviewInput.value='keep review'`)
				b.waitFor("review editor focused", `String(document.activeElement===reviewInput)`, "true")
			}
			b.evaluate(`localStorage.setItem('openvibely.lastSettingsSection','/themes#themes');document.querySelector('[data-task-list-row="` + rightID + `"]').click();'focus right'`)
			b.waitFor("right selected", `new URLSearchParams(location.search).get('workspace_task')`, rightID)
			b.evaluate(`document.querySelector('[data-settings-entry]').click();'settings'`)
			b.waitFor("Settings loaded", `String(location.pathname==='/themes' && !!document.querySelector('#settings-content #themes-container') && !document.querySelector('.htmx-settling'))`, "true")
			b.evaluate(`window.settingsAddress=location.href;'saved'`)
			expected := "left"
			if settingsMove {
				expected = movedID
				b.evaluate(`window.addEventListener('sse-task-event',e=>{if(e.detail.task_moved && e.detail.task_id==='` + rightID + `')window.receivedMove=true});window.movedLoads=0;const fetchTask=window.fetch;window.fetch=(url,...args)=>{if(new URL(url,location.href).pathname==='/tasks/` + movedID + `') movedLoads++;return fetchTask(url,...args)};'watch destination'`)
				mu.Lock()
				retired = true
				mu.Unlock()
				close(notifyMove)
				b.waitFor("pane receives WebSocket move", `String(!!window.receivedMove)`, "true")
			} else {
				b.evaluate(`openVibelyTaskTabs.deleteTask({task_id:'right',project_id:'p2'});'deleted'`)
			}
			b.waitFor("only the return URL changes", `String(location.href===settingsAddress && !!document.querySelector('#settings-content #themes-container') && new URL(document.querySelector('[data-settings-back]').href).searchParams.get('workspace_task')==='`+expected+`')`, "true")
			if settingsMove {
				if b.evaluate(`String(movedLoads)`) != "0" {
					t.Fatal("loaded destination behind Settings")
				}
			}
			if deletedSide == "settings-last" {
				b.evaluate(`openVibelyTaskTabs.deleteTask({task_id:'left',project_id:'p1'});'deleted last'`)
				b.waitFor("last removal stays in settings", `String(location.href===settingsAddress && !new URL(document.querySelector('[data-settings-back]').href).searchParams.has('workspace_tab') && !!document.querySelector('#settings-content #themes-container'))`, "true")
				before := b.evaluate(`String(performance.timeOrigin)`)
				b.reload()
				b.waitFor("refresh after deletion keeps Settings", `String(performance.timeOrigin!==`+before+` && location.pathname==='/themes' && !!document.querySelector('#themes-container') && !document.querySelector('[data-workspace-tab]'))`, "true")
				return
			}
			if strings.HasSuffix(deletedSide, "-browser") {
				b.evaluate(`history.back();'back'`)
			} else {
				b.evaluate(`document.querySelector('[data-settings-back]').click();'back'`)
			}
			b.waitFor("updated conversation visible", `String(!document.querySelector('#settings-content,[data-task-pane][data-task-id="`+rightID+`"]') && new URLSearchParams(location.search).get('workspace_task')==='`+expected+`' && !!document.querySelector('[data-task-pane][data-task-id=`+expected+`]')?.offsetWidth && !!document.querySelector('[data-task-pane][data-task-id=left]')?.offsetWidth)`, "true")
			if deletedSide == "settings-move-retained" {
				b.waitFor("other pane review stays mounted", `String(reviewInput.isConnected && reviewInput.value==='keep review')`, "true")
			}
			return
		}
		if deletedSide == "settings" {
			b.evaluate(`localStorage.setItem('openvibely.lastSettingsSection','/themes#themes');
window.leftTask=()=>document.querySelector('[data-task-pane][data-task-id=left]');
window.rightTask=()=>document.querySelector('[data-task-pane][data-task-id=right]');
window.beforeSettings=rightTask();const draft=taskPaneElement(rightTask(),'task-message-input');draft.value='keep draft';draft.dispatchEvent(new Event('input',{bubbles:true}));
taskWorkspaceFor(leftTask()).openChanges();'left changes'`)
			for _, back := range []string{`document.querySelector('[data-settings-back]').click()`, `history.back()`} {
				b.waitFor("split before Settings", `String(!!document.querySelector('[data-workspace-tab-host] [data-task-pane][data-task-id=right]') && !taskPaneElement(leftTask(),'tab-changes').classList.contains('hidden') && !document.querySelector('.htmx-settling'))`, "true")
				b.evaluate(`window.returnURL=location.href;document.querySelector('[data-settings-entry]').click();'settings'`)
				b.waitFor("Settings over split", `String(!!document.querySelector('#settings-content #themes-container') && !document.querySelector('.htmx-settling'))`, "true")
				b.evaluate(back + `;'back'`)
				b.waitFor("split restored via "+back, `String(location.href===returnURL && !document.querySelector('#settings-content, #settings-retained-workspace') && document.querySelectorAll('[data-workspace-tab-host] [data-task-workspace-root]').length===2 && !taskPaneElement(leftTask(),'tab-changes').classList.contains('hidden') && taskPaneElement(rightTask(),'tab-changes').classList.contains('hidden'))`, "true")
				if got := b.evaluate(`String(beforeSettings===rightTask())`); got != "true" {
					t.Fatal("Settings replaced the live task pane")
				}
				b.waitFor("draft survives Settings", `taskPaneElement(rightTask(),'task-message-input')?.value`, "keep draft")
			}
			checkReviewDraft()
			b.evaluate(`taskWorkspaceFor(rightTask()).openChanges();'both changes'`)
			checkChangesScroll("350,900")
			b.evaluate(`taskWorkspaceFor(rightTask()).openThread();'conversation'`)
			b.waitFor("task list visible", `String(!!document.querySelector('[data-task-list-row=third]')?.offsetWidth)`, "true")
			drag(`[data-task-list-row=third]`, `#desktop-project-titlebar`)
			b.waitFor("third tab loaded", `String(!!document.querySelector('[data-task-pane][data-task-id=third]')?.offsetWidth)`, "true")
			b.evaluate(`window.retainedRight=rightTask();window.beforeSettingsTabs=JSON.stringify(openVibelyTaskTabs.snapshot().tabs.map(t=>t.id));'saved'`)
			for _, target := range []string{"right", "third"} {
				b.evaluate(`document.querySelector('[data-settings-entry]').click();'settings'`)
				b.waitFor("Settings over task tabs", `String(!!document.querySelector('#settings-content #themes-container') && !document.querySelector('.htmx-settling'))`, "true")
				b.evaluate(`document.querySelector('[data-close-workspace-task=` + target + `]').parentElement.querySelector('[data-workspace-tab]').click();'select tab'`)
				b.waitFor("tab leaves Settings for "+target, `String(!document.querySelector('#settings-content, #settings-retained-workspace') && !!document.querySelector('[data-task-pane][data-task-id=`+target+`]')?.offsetWidth && new URLSearchParams(location.search).has('workspace_tab') && retainedRight===rightTask() && taskPaneElement(rightTask(),'task-message-input').value==='keep draft' && JSON.stringify(openVibelyTaskTabs.snapshot().tabs.map(t=>t.id))===beforeSettingsTabs)`, "true")
			}
			b.evaluate(`document.querySelector('.workspace-paired-tab').click();'select split'`)
			b.waitFor("split active before closing background tab", `String(!!rightTask()?.offsetWidth)`, "true")
			b.evaluate(`document.querySelector('[data-settings-entry]').click();'settings'`)
			b.waitFor("Settings over retained split", `String(!!document.querySelector('#settings-content #themes-container') && !document.querySelector('.htmx-settling'))`, "true")
			b.evaluate(`window.settingsAddress=location.href;document.querySelector('[data-close-workspace-task=third]').click();'close inactive tab'`)
			b.waitFor("inactive close preserves Settings address and split", `String(location.href===settingsAddress && !!document.querySelector('#settings-content #themes-container') && !document.querySelector('[data-close-workspace-task=third], [data-task-pane][data-task-id=third]') && retainedRight===rightTask() && taskPaneElement(rightTask(),'task-message-input').value==='keep draft')`, "true")
			before := b.evaluate(`String(performance.timeOrigin)`)
			b.reload()
			b.waitFor("refresh stays in Settings with only the split saved", `String(performance.timeOrigin!==`+before+` && location.pathname==='/themes' && !!document.querySelector('#themes-container') && !!document.querySelector('.workspace-paired-tab') && !document.querySelector('[data-close-workspace-task=third]'))`, "true")
			return
		}
		if deletedSide == "explorer" {
			b.evaluate(`window.selectPane=id=>{const pane=document.querySelector('[data-task-pane][data-task-id='+id+']');pane.dispatchEvent(new PointerEvent('pointerdown',{bubbles:true}));return taskWorkspaceFor(pane)};
window.treeFiles=()=>Array.from(document.querySelectorAll('[data-explorer-path]'),el=>el.dataset.explorerPath).join(',');
selectPane('left').openChanges();'left changes'`)
			b.waitFor("left file tree", `treeFiles()`, "left.go")
			b.evaluate(`selectPane('right');'right conversation'`)
			b.waitFor("conversation restores task list", `String(!treeFiles() && document.getElementById('task-list-panel').getAttribute('aria-label')==='Tasks')`, "true")
			b.evaluate(`selectPane('right').openChanges();'right changes'`)
			b.waitFor("right file tree", `treeFiles()`, "right.go")
			b.evaluate(`selectPane('left');'return to left'`)
			b.waitFor("focus switches trees with both Changes views open", `treeFiles()`, "left.go")
			return
		}
		if deletedSide == "handoff" || external {
			b.evaluate(`window.leftPane=document.querySelector('[data-task-pane][data-task-id=left]');
window.leftInput=taskPaneElement(leftPane,'task-message-input');leftInput.value='draft stays';leftInput.dispatchEvent(new Event('input',{bubbles:true}));
window.leftScroll=taskPaneElement(leftPane,'task-thread-messages');leftScroll.insertAdjacentHTML('afterbegin','<div style="height:3000px;flex:none"></div>');'prepare transcript'`)
			b.waitFor("transcript initially pinned", `String(leftScroll.scrollTop>120)`, "true")
			b.evaluate(`leftScroll.dispatchEvent(new WheelEvent('wheel',{deltaY:-100}));leftScroll.scrollTop=120;'scroll up'`)
			b.waitFor("partner scrolled up", `String(leftScroll.scrollTop===120 && resolveScrollTracker('scrollTracker_task-thread-messages',leftScroll).userScrolledUp)`, "true")
			b.evaluate(`history.pushState({...history.state},'',location.href+'#before-move');
window.oldTask='` + rightID + `';window.newTask='` + movedID + `';'ready'`)
			if external {
				b.evaluate(`const input=document.querySelector('[data-task-server-switch][data-task-id="'+oldTask+'"]').closest('form').querySelector('[name=message]');
input.value='external draft';input.dispatchEvent(new Event('input',{bubbles:true}));
if (` + fmt.Sprint(deletedSide == "external-roundtrip") + `) {
 const clipboard=new DataTransfer();clipboard.setData('text/plain','original log '.repeat(600));
 input.dispatchEvent(new ClipboardEvent('paste',{bubbles:true,cancelable:true,clipboardData:clipboard}));
}
if (` + fmt.Sprint(deletedSide == "external-reconnect") + `) {
 const originalFetch=window.fetch;
 window.fetch=(url,opts)=>originalFetch(url,{...opts,headers:{...opts?.headers,'X-Test-Reconnect':'1'}});
 openVibelyTaskTabs.revalidateProject('p2').finally(()=>window.fetch=originalFetch);
} else {
const imported=` + fmt.Sprint(deletedSide == "external-import" || deletedSide == "external-roundtrip") + `;
window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_board_updated',task_moved:true,task_id:imported?newTask:oldTask,project_id:imported?'r-bbbbbbbbbbbbbbbb-p2':'p2'}}));}
'external move'`)
			} else {
				b.evaluate(`const form=document.querySelector('[data-task-server-switch][data-task-id=right]').closest('form');
htmx.ajax('POST','/tasks/right/thread',{source:form,target:form,swap:'none'});'move'`)
			}
			movedPair := `!!document.getElementById('task-thread-runtime-` + movedID + `')?._transcript && !!document.getElementById('task-thread-runtime-left')?._transcript && !document.querySelector('[data-task-pane][data-task-id="` + rightID + `"]') && openVibelyTaskTabs.snapshot().tabs.some(t=>t.kind==='split' && t.tasks[1].project_id==='r-bbbbbbbbbbbbbbbb-p2' && t.focused_task_id===t.tasks[1].task_id)`
			b.waitFor("only moved pane replaced", `String(`+movedPair+`)`, "true")
			if external {
				b.waitFor("moved draft follows its own task", `document.querySelector('[data-task-pane][data-task-id="'+newTask+'"] [name=message]')?.value`, "external draft")
			}
			b.waitFor("partner keeps its draft and scroll", `JSON.stringify([leftPane.isConnected,leftInput.isConnected,leftInput.value,leftScroll.scrollTop])`, `[true,true,"draft stays",120]`)
			b.waitFor("live events routed to new owner", `String(openVibelyTaskPaneHost.handlesLiveEvent({task_id:newTask,project_id:'r-bbbbbbbbbbbbbbbb-p2'},'task_board_updated') && !openVibelyTaskPaneHost.handlesLiveEvent({task_id:oldTask},'task_board_updated'))`, "true")
			b.evaluate(`window.addEventListener('openvibely-task-tabs-restored',()=>window.moveRestored=true,{once:true});history.back();'back before move'`)
			b.waitFor("old history points to moved task", `String(window.moveRestored && `+movedPair+`)`, "true")
			b.evaluate(`window.movedInput=taskPaneElement(document.querySelector('[data-task-pane][data-task-id="'+newTask+'"]'),'task-message-input');
window.lastVisited=input=>{input.focus();const mac=/Mac|iPhone|iPad/.test(navigator.platform);input.dispatchEvent(new KeyboardEvent('keydown',{code:'KeyL',shiftKey:true,metaKey:mac,ctrlKey:!mac,bubbles:true,cancelable:true}));};
lastVisited(movedInput);'previous task'`)
			b.waitFor("move does not count as another visit", `String(document.activeElement===leftInput && new URLSearchParams(location.search).get('workspace_task')==='left')`, "true")
			b.evaluate(`lastVisited(leftInput);'back to moved task'`)
			b.waitFor("shortcut returns to the new server", `String(document.activeElement===movedInput && `+movedPair+`)`, "true")
			b.reload()
			b.waitFor("moved pair restored", `String(typeof leftPane==='undefined' && `+movedPair+`)`, "true")
			if deletedSide == "external-roundtrip" {
				b.evaluate(`const reply=document.querySelector('[data-task-pane][data-task-id="` + movedID + `"] [name=message]');
reply.form.querySelector('[aria-label="Edit pasted text"]').click();
const dialog=document.querySelector('dialog[open]');
dialog.querySelector('textarea').value='updated log';
Array.from(dialog.querySelectorAll('button')).find(button=>button.textContent==='Save').click();
reply.value='edited on second server';reply.dispatchEvent(new Event('input',{bubbles:true}));
document.querySelector('a[data-nav-base="/tasks"]').click();'leave'`)
				b.waitFor("composer unmounted before return", `String(!!document.querySelector('[data-project-page]') && !document.querySelector('[data-task-pane]'))`, "true")
				b.evaluate(`openVibelyTaskTabs.moveTask('` + movedID + `','` + rightID + `','p2');'returned'`)
				b.waitFor("latest draft follows return move", `sessionStorage.getItem('openvibely-task-thread-draft-`+rightID+`') || ''`, "edited on second server")
				require.Equal(t, "true", b.evaluate(`String(!sessionStorage.getItem('openvibely-task-thread-draft-`+movedID+`'))`))
				require.Equal(t, "updated log", b.evaluate(`JSON.parse(sessionStorage.getItem('openvibely-task-thread-attachments-`+rightID+`-pasted-text'))?.[0]?.text.slice(0,20)`))
				require.Equal(t, "true", b.evaluate(`String(!sessionStorage.getItem('openvibely-task-thread-attachments-`+movedID+`-pasted-text'))`))
				require.Eventually(t, func() bool {
					mu.Lock()
					defer mu.Unlock()
					return strings.Contains(saved, `"task_id":"`+rightID+`"`) && !strings.Contains(saved, `"task_id":"`+movedID+`"`)
				}, 5*time.Second, 20*time.Millisecond, "returned task saved on original server")
			}
			return
		}
		if side, ok := strings.CutPrefix(deletedSide, "keyboard-"); ok {
			b.evaluate(`taskPaneElement(document.querySelector('[data-task-pane][data-task-id=` + side + `]'),'task-message-input').focus();'focus composer'`)
			b.waitFor("selected split member", `openVibelyTaskTabs.snapshot().tabs.find(t=>t.kind==='split')?.focused_task_id`, side)
			b.evaluate(`document.querySelector('.workspace-paired-tab').focus();'focus split tab'`)
			for _, action := range []string{"keyDown", "keyUp"} {
				b.call("Input.dispatchKeyEvent", map[string]any{"type": action, "key": "Delete", "code": "Delete", "windowsVirtualKeyCode": 46}, nil)
			}
			if got := b.evaluate(`String(document.querySelectorAll('[data-task-pane]').length===1 && !document.querySelector('[data-task-pane][data-task-id=` + side + `]') && !!document.querySelector('[data-task-list-row=` + side + `]'))`); got != "true" {
				t.Fatalf("Delete did not close only the %s pane", side)
			}
			return
		}
		if deletedSide == "hidden" {
			drag(`[data-task-list-row=third]`, `#desktop-project-tabs`)
			b.waitFor("third task is selected", `String(!!document.querySelector('[data-task-pane][data-task-id=third][data-task-workspace-root]'))`, "true")
			resize(1023)
			b.waitFor("selector moved to sidebar", `String(!!document.querySelector('#web-project-selector-home + [data-project-selector]'))`, "true")
			b.evaluate(`window.thirdRoot=document.querySelector('[data-task-pane][data-task-id=third]');window.taskPaneElement(document.querySelector('[data-task-pane][data-task-id=left]'),'delete-task-confirm-button').click();'delete hidden member'`)
			b.waitFor("hidden deletion does not change the selected task", `String(thirdRoot.isConnected && !thirdRoot.closest('[hidden]') && !document.querySelector('[data-task-pane][data-task-id=left]') && !!document.querySelector('[data-task-pane][data-task-id=right]') && window.openVibelyTaskTabs.snapshot().tabs.find(t=>t.id===window.openVibelyTaskTabs.snapshot().selected).tasks[0].task_id==='third')`, "true")
			b.waitFor("narrow strip redraws after deletion", `String(Array.from(document.querySelectorAll('#desktop-project-tabs [data-close-workspace-task]'),el=>el.dataset.closeWorkspaceTask))`, "right,third")
			b.evaluate(`openVibelyProjectTabsRender();'render'`)
			b.waitFor("project redraw leaves selector in sidebar", `String(!!document.querySelector('#web-project-selector-home + [data-project-selector]'))`, "true")
			resize(1800)
			b.waitFor("selector returns after tabs", `String(!!document.querySelector('#desktop-project-tabs + [data-project-selector]') && document.querySelectorAll('#desktop-project-tabs [data-workspace-tab]').length===2)`, "true")
			b.reload()
			b.waitFor("hidden deletion persists without stealing selection", `String(!!document.querySelector('[data-task-pane][data-task-id=third]') && !window.openVibelyTaskTabs.snapshot().tabs.some(t=>t.tasks?.some(r=>r.task_id==='left')))`, "true")
			return
		}
		if deletedSide != "" {
			survivor := "right"
			if deletedSide == "right" {
				survivor = "left"
			}
			b.evaluate(fmt.Sprintf(`window.survivorID=%q;window.deletedID=%q;window.survivorRoot=document.querySelector('[data-task-pane][data-task-id='+survivorID+']');window.taskPaneElement(survivorRoot,'task-message-input').value='surviving draft';history.replaceState({...history.state,beforeTaskDeletion:true},'');history.pushState({...history.state,beforeTaskDeletion:false},'',location.href+'#before-delete');window.taskPaneElement(document.querySelector('[data-task-pane][data-task-id='+deletedID+']'),'delete-task-confirm-button').click();'delete member'`, survivor, deletedSide))
			b.waitFor("deletion keeps the other mounted conversation", `String(document.querySelectorAll('[data-task-pane]').length===1 && survivorRoot.isConnected && !!window.taskWorkspaceFor(survivorRoot) && window.taskPaneElement(survivorRoot,'task-message-input').value==='surviving draft' && !window.openVibelyTaskTabs.snapshot().tabs.some(t=>t.tasks?.some(r=>r.task_id===deletedID)))`, "true")
			b.evaluate(`history.back();'back past deletion'`)
			b.waitFor("old history cannot restore a deleted member", `String(history.state?.beforeTaskDeletion===true && !location.hash && document.querySelectorAll('[data-task-pane]').length===1 && survivorRoot.isConnected && !window.openVibelyTaskTabs.snapshot().tabs.some(t=>t.tasks?.some(r=>r.task_id===deletedID)))`, "true")
			b.reload()
			b.waitFor("reload retains only surviving tab", `String(typeof window.openVibelyTaskTabs?.snapshot==='function' && document.querySelectorAll('[data-task-pane]').length===1 && !window.openVibelyTaskTabs.snapshot().tabs.some(t=>t.tasks?.some(r=>r.task_id===`+fmt.Sprintf("%q", deletedSide)+`)))`, "true")
			b.evaluate(`window.lastTask=document.querySelector('[data-task-pane]');window.taskPaneElement(lastTask,'delete-task-confirm-button').click();'delete last tab'`)
			b.waitFor("deleting last task returns to project", `(!document.querySelector('[data-task-pane]') && window.openVibelyTaskTabs.snapshot().tabs.every(t=>t.kind==='project') && !new URLSearchParams(location.search).has('workspace_tab')) ? 'true' : JSON.stringify({tabs:window.openVibelyTaskTabs.snapshot(),url:location.href,panes:document.querySelectorAll('[data-task-pane]').length,main:document.getElementById('main-content').innerHTML.slice(0,200)})`, "true")
			b.reload()
			b.waitFor("reload cannot restore deleted tabs", `String(typeof window.openVibelyTaskTabs?.snapshot==='function' && window.openVibelyTaskTabs.snapshot().tabs.every(t=>t.kind==='project') && !document.querySelector('[data-task-pane]'))`, "true")
			return
		}
		b.evaluate(`window.paneRoot=id=>document.querySelector('[data-task-pane][data-task-id='+id+']');window.paneView=id=>window.taskWorkspaceFor(paneRoot(id));window.paneElement=(id,role)=>window.taskPaneElement(paneRoot(id),role);paneView('left').openChanges();'left changes'`)
		b.waitFor("left changes records pane history", `String(new URLSearchParams(location.search).get('pane_views')?.includes('changes') && !paneElement('left','tab-changes').classList.contains('hidden'))`, "true")
		b.evaluate(`paneView('right').openChanges();'right changes'`)
		b.evaluate(`history.back();'back one pane'`)
		b.waitFor("back restores only the changed pane", `String(!paneElement('left','tab-changes').classList.contains('hidden') && paneElement('right','tab-changes').classList.contains('hidden'))`, "true")
		b.evaluate(`history.forward();'forward pane'`)
		b.waitFor("forward restores both Changes views", `String(!paneElement('left','tab-changes').classList.contains('hidden') && !paneElement('right','tab-changes').classList.contains('hidden'))`, "true")
		b.evaluate(`paneView('right').openThread();paneView('right').openPanel('schedules');paneView('right').openPanel('attachments');history.back();'back section'`)
		b.waitFor("back restores inspector section", `String(!paneElement('right','tab-schedules').classList.contains('hidden') && !paneElement('right','task-details-panel').hidden && !paneElement('left','tab-changes').classList.contains('hidden'))`, "true")
		b.reload()
		b.waitFor("reload mounts both pane histories", `String(typeof window.paneRoot==='undefined' && typeof window.taskPaneElement==='function' && document.querySelectorAll('[data-task-pane][data-task-workspace-root]').length===2)`, "true")
		b.evaluate(`window.paneRoot=id=>document.querySelector('[data-task-pane][data-task-id='+id+']');window.paneView=id=>window.taskWorkspaceFor(paneRoot(id));window.paneElement=(id,role)=>window.taskPaneElement(paneRoot(id),role);'restored helpers'`)
		b.waitFor("reload restores Changes and inspector independently", `String(!paneElement('left','tab-changes').classList.contains('hidden') && paneElement('right','tab-changes').classList.contains('hidden') && !paneElement('right','tab-schedules').classList.contains('hidden') && !paneElement('right','task-details-panel').hidden)`, "true")
		b.evaluate(`paneView('right').closePanel();paneView('left').openThread();'return to conversations'`)
		if path := os.Getenv("OV_WORKSPACE_SCREENSHOT"); path != "" {
			b.conn.SetReadLimit(16 << 20)
			var image struct {
				Data string `json:"data"`
			}
			b.call("Page.captureScreenshot", map[string]any{"format": "png"}, &image)
			data, err := base64.StdEncoding.DecodeString(image.Data)
			if err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(path, data, 0600); err != nil {
				t.Fatal(err)
			}
		}
		if got := b.evaluate(`window.openVibelyTaskTabs.snapshot().tabs.find(t=>t.kind==='split').tasks.map(t=>t.project_id).join(',')`); got != "p1,p2" {
			t.Fatal("lost task owners", got)
		}
		b.waitFor("sidebar reloaded", `String(document.querySelectorAll('[data-task-list-row]').length===3)`, "true")
		// WebKit resets nested scroll positions when an existing slot is reinserted.
		if moved := b.evaluate(`(()=>{
			const observer = new MutationObserver(()=>{});
			observer.observe(document.querySelector('[data-task-pane-group]'), {childList:true});
			document.querySelector('[data-task-list-row=left]').click();
			const removed = observer.takeRecords().flatMap(record=>Array.from(record.removedNodes));
			observer.disconnect();
			return removed.filter(node=>node.matches?.('[data-task-pane-slot]')).map(node=>node.dataset.taskPaneSlot).join(',');
		})()`); moved != "" {
			t.Fatalf("sidebar focus detached split panes: %s", moved)
		}
		b.waitFor("sidebar focuses a paired task without losing its tab URL", `String(new URLSearchParams(location.search).has('workspace_tab') && window.openVibelyTaskTabs.snapshot().tabs.find(t=>t.kind==='split').focused_task_id==='left')`, "true")
		b.evaluate(`window.taskListStep=(id,code)=>{const apple=/Mac|iPhone|iPad/.test(navigator.platform);paneElement(id,'task-message-input').dispatchEvent(new KeyboardEvent('keydown',{code,key:code,bubbles:true,cancelable:true,shiftKey:true,metaKey:apple,ctrlKey:!apple}));};'keyboard helper'`)
		b.evaluate(`paneElement('right','task-message-input').dispatchEvent(new FocusEvent('focusin',{bubbles:true}));'focus composer'`)
		b.waitFor("composer focus updates task-list highlight", `String(document.querySelector('[data-task-list-row=right]').getAttribute('aria-current')==='page')`, "true")
		b.evaluate(`paneElement('left','task-message-input').dispatchEvent(new PointerEvent('pointerdown',{bubbles:true}));'focus left composer'`)
		b.waitFor("focused task highlighted", `String(document.querySelector('[data-task-list-row=left]').getAttribute('aria-current')==='page')`, "true")
		require.Equal(t, "false", b.evaluate(`String(!!document.querySelector('[data-split-selected]'))`), "mixed-project split should only highlight the focused task")
		b.evaluate(`taskListStep('left','ArrowDown');'next'`)
		b.waitFor("composer shortcut selects existing paired member", `String(openVibelyTaskTabs.snapshot().tabs.find(t=>t.kind==='split').focused_task_id==='right' && document.querySelector('[data-task-list-row=right]').getAttribute('aria-current')==='page')`, "true")
		b.evaluate(`taskListStep('right','ArrowUp');'previous'`)
		b.waitFor("other composer shortcut returns to left", `String(openVibelyTaskTabs.snapshot().tabs.find(t=>t.kind==='split').focused_task_id==='left')`, "true")
		// An owner from another project need not occur in the browsing list.
		b.evaluate(`document.querySelector('[data-task-list-row=right]').click();window.absentRow=document.querySelector('[data-task-list-row=right]');window.rowParent=absentRow.parentNode;window.rowNext=absentRow.nextSibling;absentRow.remove();window.dispatchEvent(new Event('openvibely-task-tab-selection'));'other project'`)
		b.waitFor("absent focused task has no highlighted row", `String(!document.querySelector('[data-task-list-row][aria-current=page]'))`, "true")
		b.evaluate(`taskListStep('right','ArrowDown');'first'`)
		b.waitFor("absent focus starts at first task", `String(openVibelyTaskTabs.snapshot().tabs.find(t=>t.kind==='split').focused_task_id==='left')`, "true")
		b.evaluate(`openVibelyTaskTabs.activate(openVibelyTaskTabs.snapshot().selected,'right');'last setup'`)
		b.evaluate(`taskListStep('right','ArrowUp');'last'`)
		b.waitFor("absent focus starts at last task using normal navigation", `String(location.pathname==='/tasks/third' && !!document.querySelector('[data-task-pane-slot=third]:not([hidden]) [data-task-pane]') && new URLSearchParams(location.search).get('project_id')==='p1')`, "true")
		b.evaluate(`rowParent.insertBefore(absentRow,rowNext);document.querySelector('[data-task-list-row=left]').click();'restore list'`)
		b.evaluate(`window.pairBeforeRename=openVibelyTaskTabs.snapshot();pairBeforeRename.tabs.find(t=>t.kind==='split').tasks[1].title='Renamed <review>';window.pairButton=document.querySelector('[data-workspace-tab="task:left"]');window.leftLabel=pairButton.firstElementChild.textContent;window.closeBeforeRename=document.querySelector('[data-close-workspace-task=right]');window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_board_updated',task_id:'right',task_name:'Renamed <review>'}}));'rename pair member'`)
		b.waitFor("split rename updates only its member without replacing controls", `String(pairButton===document.querySelector('[data-workspace-tab="task:left"]') && pairButton.children[0].textContent===leftLabel && pairButton.children[1].textContent==='Renamed <review>' && pairButton.dataset.ovTooltip===document.querySelector('[data-project-tab]').dataset.ovTooltip && !pairButton.querySelector('[title],[data-ov-tooltip]') && !pairButton.querySelector('review') && pairButton.getAttribute('aria-label')===leftLabel+' / Renamed <review>' && closeBeforeRename===document.querySelector('[data-close-workspace-task=right]') && closeBeforeRename.getAttribute('aria-label')==='Close task tab: Renamed <review>' && JSON.stringify(pairBeforeRename)===JSON.stringify(openVibelyTaskTabs.snapshot()))`, "true")
		b.evaluate(`window.taskPaneElement(document.querySelector('[data-task-id=left][data-task-pane]'),'task-message-input').value='keep left';window.taskPaneElement(document.querySelector('[data-task-id=right][data-task-pane]'),'task-message-input').value='keep right';'drafts'`)
		b.evaluate(`document.querySelector('[data-close-workspace-task=right]').click();'closed right'`)
		b.waitFor("closing one side leaves the other draft", `String(document.querySelectorAll('[data-task-pane]').length===1 && window.taskPaneElement(document.querySelector('[data-task-pane]'),'task-message-input').value==='keep left')`, "true")
		// Open another explicit tab, select left, then drag right into the page. The
		// pointer press must keep left visible; releasing into it combines the tasks.
		b.evaluate(`window.builder=document.createElement('div');builder.dataset.automationYamlBuilder='';builder.hasUnsavedAutomationChanges=()=>true;document.body.appendChild(builder);'ready'`)
		beforeDrop := b.evaluate(`JSON.stringify(openVibelyTaskTabs.snapshot())`)
		drag(`[data-task-list-row=right]`, `#desktop-project-tabs`)
		b.waitFor("drop discard dialog", `String(document.getElementById('app_confirm_modal').open)`, "true")
		b.cancelAppConfirmation()
		if got := b.evaluate(`JSON.stringify(openVibelyTaskTabs.snapshot())`); got != beforeDrop {
			t.Fatalf("cancelled drop changed tabs: %s", got)
		}
		drag(`[data-task-list-row=right]`, `#desktop-project-tabs`)
		b.click(`#app_confirm_modal [data-confirm-accept]`)
		b.waitFor("confirmed drop selects right", `openVibelyTaskTabs.snapshot().selected`, "task:right")
		b.evaluate(`builder.remove();'removed'`)
		b.waitFor("second explicit tab", `String(document.querySelectorAll('[data-workspace-tab]').length===2 && !!document.getElementById('task-thread-runtime-right')?._transcript)`, "true")
		b.evaluate(`setTimeout(()=>document.querySelector('[data-task-list-row=left]').click(),0);'left selected'`)
		b.waitFor("left selected before drag", `String(window.openVibelyTaskTabs.snapshot().tabs.find(t=>t.id===window.openVibelyTaskTabs.snapshot().selected).tasks[0].task_id==='left')`, "true")
		beforeCancelledSplit := b.evaluate(`JSON.stringify(window.openVibelyTaskTabs.snapshot())`)
		b.evaluate(`window.savedLayout=document.documentElement.dataset.layout;document.documentElement.dataset.layout='unified';'joined'`)
		drag(`[data-workspace-tab="task:right"]`, `#main-content`, true)
		if got := b.evaluate(`JSON.stringify(window.openVibelyTaskTabs.snapshot())`); got != beforeCancelledSplit {
			t.Fatalf("cancelled floating drag changed tabs: %s", got)
		}
		b.waitFor("floating cancellation cleanup", `String(!document.querySelector('[data-task-tab-drag-ghost]') && !document.querySelector('[data-task-split-preview]'))`, "true")
		b.evaluate(`document.documentElement.dataset.layout='floating';'floating'`)
		drag(`[data-workspace-tab="task:right"]`, `#main-content`)
		b.evaluate(`if(savedLayout)document.documentElement.dataset.layout=savedLayout;else delete document.documentElement.dataset.layout;'restored'`)
		b.waitFor("tab drag preserves the pre-press conversation destination", `String(window.openVibelyTaskTabs.snapshot().tabs.some(t=>t.kind==='split' && t.tasks.map(r=>r.task_id).join(',')==='left,right'))`, "true")
		drag(`[data-workspace-tab="task:left"]`, `[data-project-tab=p1]`)
		b.waitFor("paired tab reorders through the existing pointer loop", `String(window.openVibelyTaskTabs.snapshot().tabs[0].kind==='split')`, "true")
		order := b.evaluate(`JSON.stringify(window.openVibelyTaskTabs.snapshot().tabs.map(t=>t.id))`)
		drag(`[data-workspace-tab="task:left"]`, `[data-project-tab=p2]`, true)
		if got := b.evaluate(`JSON.stringify(window.openVibelyTaskTabs.snapshot().tabs.map(t=>t.id))`); got != order {
			t.Fatalf("Escape changed tab order: %s != %s", got, order)
		}
		b.waitFor("workspace saved", `String(!document.querySelector('[data-task-pane][aria-busy=true]') && new URLSearchParams(location.search).has('workspace_tab'))`, "true")
		oldDocument := b.evaluate(`String(performance.timeOrigin)`)
		b.reload()
		b.waitFor("new document loaded", `String(performance.timeOrigin!==`+oldDocument+` && document.readyState==='complete')`, "true")
		b.waitFor("reload restores paired selection", `String(document.querySelectorAll('[data-task-pane]').length===2 && document.querySelectorAll('[data-workspace-tab][aria-selected=true]').length===1 && !!document.querySelector('[data-task-list-row=third]') && !document.querySelector('.htmx-settling'))`, "true")
		if got := b.evaluate(`window.openVibelyTaskTabs.snapshot().tabs[0].kind`); got != "split" {
			t.Fatal("reload lost paired tab order", got)
		}
		b.evaluate(`document.querySelector('[data-task-list-row=third]').click();'project thread'`)
		b.waitFor("project navigation after pair", `String(!!document.querySelector('[data-task-pane-slot=third]:not([hidden]) [data-task-pane]'))`, "true")
		b.evaluate(`history.back();'back'`)
		b.waitFor("Back restores the real paired view", `String(document.querySelectorAll('[data-task-pane]').length===2 && !!document.querySelector('[data-workspace-tab][aria-selected=true]'))`, "true")
		b.evaluate(`history.forward();'forward'`)
		b.waitFor("Forward restores ordinary project thread and sidebar", `String(!!document.querySelector('[data-task-pane-slot=third]:not([hidden]) [data-task-pane]') && !!document.querySelector('[data-task-list-row=left]'))`, "true")
		b.evaluate(`document.querySelector('[data-task-list-row=left]').click();'pair selected'`)
		b.waitFor("pair ready for menu", `String(document.querySelectorAll('[data-task-pane]').length===2)`, "true")
		menuAction := func(label string) {
			t.Helper()
			b.evaluate(`(()=>{const button=document.querySelector('[data-workspace-tab][aria-selected=true]');const r=button.getBoundingClientRect();button.dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,cancelable:true,clientX:r.x+30,clientY:r.bottom}));return 'menu'})()`)
			b.evaluate(`(()=>{const item=Array.from(document.querySelectorAll('[data-menu-open] [role=menuitem]')).find(el=>el.textContent===` + fmt.Sprintf("%q", label) + `);if(!item)throw Error('missing menu action');item.click();return 'action'})()`)
		}
		b.evaluate(`window.beforeLayoutEdit=history.length;'count visits'`)
		menuAction("Swap sides")
		b.waitFor("swap exchanges pane order", `String(window.openVibelyTaskTabs.snapshot().tabs.find(t=>t.kind==='split').tasks[0].task_id==='right')`, "true")
		menuAction("Separate tabs")
		b.waitFor("separate restores two task tabs", `String(document.querySelectorAll('[data-workspace-tab]').length===2 && !window.openVibelyTaskTabs.snapshot().tabs.some(t=>t.kind==='split'))`, "true")
		b.evaluate(`window.separateOrder=JSON.stringify(openVibelyTaskTabs.snapshot().tabs.map(t=>t.id));if(history.length!==beforeLayoutEdit)throw Error('layout added visits');history.back();'back after separating'`)
		b.waitFor("Back visits third task without undoing separation", `String(!!document.querySelector('[data-task-pane-slot=third]:not([hidden]) [data-task-pane]') && document.querySelectorAll('[data-workspace-tab]').length===2)`, "true")
		b.evaluate(`history.forward();'forward after separating'`)
		b.waitFor("Forward keeps separate order", `String(!!document.querySelector('[data-task-pane][data-task-id=left]') && JSON.stringify(openVibelyTaskTabs.snapshot().tabs.map(t=>t.id))===separateOrder && !!document.querySelector('[data-task-list-row=right]'))`, "true")
		b.evaluate(`document.querySelector('[data-task-list-row=right]').click();'load right again'`)
		b.waitFor("right mounted", `String(!!document.querySelector('[data-task-pane][data-task-id=right]'))`, "true")
		b.evaluate(`window.paneControl=(id,role)=>window.taskPaneElement(document.querySelector('[data-task-pane][data-task-id='+id+']'),role);document.querySelector('[data-task-list-row=left]').click();if(paneControl('left','task-details-panel').hidden)paneControl('left','task-details-opener').click();document.querySelector('[data-task-list-row=right]').click();'independent inspectors'`)
		b.waitFor("sidebar tab selection does not inherit the previous task's open panel", `String(paneControl('right','task-details-panel').hidden && localStorage.getItem('task-inspector-open-left')==='true')`, "true")
		b.evaluate(`(()=>{const id=window.openVibelyTaskTabs.snapshot().tabs.find(t=>t.tasks?.[0].task_id==='left').id;document.querySelector('[data-workspace-tab="'+id+'"]').dispatchEvent(new PointerEvent('pointerdown',{bubbles:true,button:0,isPrimary:true}));document.dispatchEvent(new PointerEvent('pointerup',{bubbles:true}));return 'return to left tab'})()`)
		b.waitFor("titlebar restores task-specific open preference", `String(!paneControl('left','task-details-panel').hidden && paneControl('right','task-details-panel').hidden)`, "true")
		b.evaluate(`paneControl('left','task-details-opener').click();'close before drag'`)
		b.evaluate(`setTimeout(()=>document.querySelector('[data-task-list-row=left]').click(),0);'left selected'`)
		rightTab := b.evaluate(`window.openVibelyTaskTabs.snapshot().tabs.find(t=>t.tasks?.[0].task_id==='right').id`)
		drag(`[data-workspace-tab="`+rightTab+`"]`, `#main-content`)
		b.waitFor("separated tabs combine again", `String(window.openVibelyTaskTabs.snapshot().tabs.some(t=>t.kind==='split'))`, "true")
		b.evaluate(`setTimeout(()=>window.readyForNavigationRace=true,0);'finish drag click suppression'`)
		b.waitFor("drag gesture settled", `String(!!window.readyForNavigationRace)`, "true")
		mu.Lock()
		holdThird = true
		mu.Unlock()
		b.evaluate(`clearRenderedThreads();document.querySelector('[data-task-list-row=third]').click();'delayed project navigation'`)
		select {
		case <-thirdStarted:
		case <-time.After(3 * time.Second):
			t.Fatal("delayed navigation did not start")
		}
		b.evaluate(`document.querySelector('[data-task-list-row=left]').click();'return to pair before response'`)
		// Wait for the intentional abort instead of racing it with a response write.
		select {
		case <-thirdCanceled:
		case <-time.After(3 * time.Second):
			t.Fatal("tab selection did not cancel the delayed project request")
		}
		b.waitFor("explicit tab supersedes delayed page navigation", `String(document.querySelectorAll('[data-task-pane]').length===2 && !document.querySelector('#main-content[data-page-loading]') && !!document.querySelector('[data-workspace-tab][aria-selected=true]'))`, "true")
		oldDocument = b.evaluate(`String(performance.timeOrigin)`)
		b.call("Page.navigate", map[string]any{"url": server.URL + "/tasks"}, nil)
		b.waitFor("startup restores saved selected pair without explicit tab URL", `String(performance.timeOrigin!==`+oldDocument+` && document.readyState==='complete' && document.querySelectorAll('[data-task-pane]').length===2 && new URLSearchParams(location.search).has('workspace_tab'))`, "true")
		b.evaluate(`window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_board_updated',task_id:'right',task_name:'Saved <review>'}}));'rename before switching'`)
		b.waitFor("sidebar ready for third task", `String(!!document.querySelector('[data-task-list-row=third]'))`, "true")
		drag(`[data-task-list-row=third]`, `#desktop-project-titlebar`)
		b.waitFor("single tab active", `String(!!document.querySelector('[data-task-pane][data-task-id=third]'))`, "true")
		oldDocument = b.evaluate(`String(performance.timeOrigin)`)
		b.reload()
		b.waitFor("inactive pair restores both titles without loading either task", `String(performance.timeOrigin!==`+oldDocument+` && !!document.querySelector('[data-task-pane][data-task-id=third]') && !!document.querySelector('[data-task-list-row=left]') && document.querySelectorAll('[data-task-pane]').length===1 && document.querySelector('.workspace-paired-tab')?.getAttribute('aria-label')==='Left conversation / Saved <review>')`, "true")
		// A reconnect snapshot can be the only record of a rename while offline.
		b.evaluate(`window.dispatchEvent(new CustomEvent('live-task-state',{detail:{snapshot:true,scope:'p1',tasks:{left:{project_id:'p1',title:'Renamed offline'}}}}));'reconnected'`)
		b.waitFor("snapshot updates only the matching inactive title", `String(document.querySelector('.workspace-paired-tab')?.getAttribute('aria-label')==='Renamed offline / Saved <review>' && JSON.parse(document.documentElement.dataset.workspaceTabs).tabs.find(t=>t.kind==='split').tasks[0].title==='Renamed offline' && document.querySelector('[data-workspace-tab="task:third"][aria-selected=true]') && document.querySelectorAll('[data-task-pane]').length===1)`, "true")
		b.evaluate(`window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_board_updated',task_id:'third',task_name:'Saved single'}}));document.querySelector('[data-task-list-row=left]').click();'activate pair'`)
		b.waitFor("pair selected after rename", `String(!!document.querySelector('.workspace-paired-tab[aria-selected=true]'))`, "true")
		oldDocument = b.evaluate(`String(performance.timeOrigin)`)
		b.reload()
		b.waitFor("inactive single restores renamed title", `String(performance.timeOrigin!==`+oldDocument+` && document.querySelector('[data-workspace-tab="task:third"]')?.textContent==='Saved single' && !document.querySelector('[data-task-pane][data-task-id=third]'))`, "true")
	})
	mu.Lock()
	defer mu.Unlock()
	if launch {
		if deletedSide == "desktop-split" || deletedSide == "desktop-single" {
			if !strings.Contains(saved, `"selected":"task:left"`) {
				t.Fatal("launch replaced saved task selection", saved)
			}
		}
		return
	}
	if offline {
		require.NotContains(t, saved, `"task_id":"third"`)
		if deletedSide == "offline-close" {
			require.Contains(t, saved, `"id":"remote"`)
			require.NotContains(t, saved, `"id":"both"`)
			return
		}
		require.Equal(t, 2, strings.Count(saved, `"kind":"split"`))
		return
	}
	if deletedSide == "structure" || rapidSwitch || taskMenu || deletedSide == "swarm-diff-reload" || deletedSide == "evicted-pane" || deletedSide == "project-visit" || deletedSide == "single-sidebar" || sidebarHandoff || sidebarDeletion || deletedSide == "sidebar-edit" || deletedSide == "sidebar-hover" || deletedSide == "panel-retry" || shortcutDuringSwitch || strings.HasPrefix(deletedSide, "delayed-title") || deletedSide == "new-task-drop" || deletedSide == "last-visited" || deletedSide == "navigation" || strings.HasPrefix(deletedSide, "settings-") {
		return
	}
	if deletedSide == "handoff" || external {
		if deletedSide == "external-roundtrip" {
			movedID, rightID = rightID, movedID
		}
		if !strings.Contains(saved, `"task_id":"`+movedID+`"`) || strings.Contains(saved, `"task_id":"`+rightID+`"`) {
			t.Fatal("incorrect handoff state", saved)
		}
		return
	}
	if deletedSide != "" && deletedSide != "drop-left" && deletedSide != "split-sidebar" && deletedSide != "split-mention" && !strings.HasPrefix(deletedSide, "return-") && deletedSide != "tasks-link" && deletedSide != "computer-permission" && deletedSide != "explorer" && deletedSide != "settings" {
		if deletedSide == "hidden" {
			deletedSide = "left"
		}
		deletedSide = strings.TrimPrefix(deletedSide, "keyboard-")
		if strings.Contains(saved, `"task_id":"`+deletedSide+`"`) || strings.Contains(saved, `"split"`) {
			t.Fatal("deleted member persisted", saved)
		}
		return
	}
	if !strings.Contains(saved, `"split"`) {
		t.Fatal("pair not persisted", saved)
	}
}
