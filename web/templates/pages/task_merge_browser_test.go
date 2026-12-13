package pages

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

func TestBrowserFunctional_LiveTaskMerge(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	for _, scenario := range []string{"auto-cleanup", "merge-during-create", "merge-during-replace", "merge-during-newer-summary", "merge-during-sidebar-summary", "merge-during-changes-summary", "merge-during-older-summary", "reconnect-worktree-create", "reconnect-worktree-cleanup", "late-card-menu", "late-card-menu-closed", "card-response-first", "details-response-first", "local-response-first", "local-missed-event", "remote-event-first", "remote-late-ack", "remote-recovered-late-ack", "remote-stale-event", "connecting-stale-header", "remote-followup-before-ack", "connecting-followup-before-ack", "remote-ack-during-summary", "connecting-current-header", "remote-current-event", "connecting-event-first", "connecting-response-first", "peer", "peer-squash", "peer-conflict", "selected-merge-reconnect", "selected-followup-reconnect", "selected-conflict", "selected-conflict-late", "selected-conflict-reconnect", "selected-conflict-reconnect-late", "empty-status", "empty-status-no-path", "reconnect", "reconnect-target", "reconnect-stats", "reconnect-pending-target", "reconnect-new-changes", "reconnect-sidebar-merged", "reconnect-sidebar-late", "reconnect-sidebar-running", "sidebar-running-open", "late-action", "late-changes", "late-changes-reconnect"} {
		t.Run(scenario, func(t *testing.T) {
			const serverID = "0123456789abcdef"
			project := models.Project{ID: "project", Name: "Demo"}
			id := "example"
			target := "main"
			localSuccess := scenario == "local-response-first" || scenario == "local-missed-event"
			selectedConflict := strings.HasPrefix(scenario, "selected-conflict")
			selectedDiff := strings.HasPrefix(scenario, "selected-")
			changesSummary := scenario == "merge-during-changes-summary"
			lateChanges := strings.HasPrefix(scenario, "late-changes")
			mergeDuringReconnect := strings.HasPrefix(scenario, "merge-during-")
			if mergeDuringReconnect {
				target = "develop"
			}
			if scenario == "peer" || lateChanges || scenario == "reconnect-target" {
				target = "develop"
			}
			connecting := strings.HasPrefix(scenario, "connecting-")
			staleNotification := scenario == "remote-stale-event" || scenario == "connecting-stale-header"
			currentNotification := scenario == "connecting-current-header" || scenario == "remote-current-event"
			followupBeforeAck := strings.HasSuffix(scenario, "-followup-before-ack")
			ackDuringSummary := scenario == "remote-ack-during-summary"
			recoverBeforeAck := followupBeforeAck || ackDuringSummary || scenario == "remote-recovered-late-ack" || staleNotification || currentNotification
			remote := connecting || scenario == "remote-event-first" || scenario == "remote-late-ack" || recoverBeforeAck
			liveHeader := "1"
			if connecting {
				liveHeader = "0"
				target = "café/日本語-🚀"
			}
			want := "Merged locally into " + target
			if remote {
				id = "r-" + serverID + "-" + id
				project.ID = "r-" + serverID + "-project"
				want = "Merged into " + target + " on Oldmac"
			}
			base := "/tasks/" + id
			const diff = "diff --git a/test b/test\n--- a/test\n+++ b/test\n@@ -1 +1 @@\n-a\n+b\n"
			events := make(chan string, 8)
			branch, path := "task/example", ""
			if scenario == "peer-conflict" || scenario == "empty-status" || scenario == "reconnect-worktree-create" {
				path = "/tmp/task-example"
			}
			if mergeDuringReconnect {
				branch, path = "task/new", "/tmp/new"
				if changesSummary {
					branch, path = "task/example", "/tmp/task-example"
				}
			}
			event := fmt.Sprintf(`{"type":"task_merged","task_id":%q,"project_id":%q,"status":"completed","merge":{"method":"ff","target_branch":%q,"files":2,"insertions":3,"deletions":0,"token":"one"}}`, id, project.ID, target)
			if followupBeforeAck || staleNotification || currentNotification || strings.HasSuffix(scenario, "-summary") {
				event = strings.Replace(event, `"token":"one"`, `"token":"one","merge_revision":1000001`, 1)
			}
			// Keep one legacy owner case without worktree identity.
			if scenario == "auto-cleanup" {
				event = strings.NewReplacer(`"method":"ff"`, `"method":"merge"`, `"token":"one"`, `"token":"one","has_worktree":false,"worktree_branch":"","worktree_path":"","worktree_summary":""`).Replace(event)
			} else if scenario != "empty-status-no-path" {
				event = strings.Replace(event, `"token":"one"`, fmt.Sprintf(`"token":"one","has_worktree":true,"worktree_branch":%q,"worktree_path":%q,"worktree_summary":""`, branch, path), 1)
			}
			openRunning := scenario == "sidebar-running-open"
			overlap := scenario == "merge-during-sidebar-summary"
			runningSidebar := scenario == "reconnect-sidebar-running" || overlap
			lateSidebar := runningSidebar || scenario == "reconnect-sidebar-late"
			sidebarSummary := overlap || scenario == "merge-during-newer-summary" || scenario == "merge-during-older-summary"
			showSidebar := openRunning || sidebarSummary || lateSidebar || scenario == "reconnect-new-changes" || scenario == "reconnect-sidebar-merged"
			var holdSidebar, runningFollowup atomic.Bool
			var gets, posts, menuGets, panelGets atomic.Int32
			var merged, holdSummary, holdAction, targetChanged, worktreeChanged atomic.Bool
			var summaryTitle atomic.Value // string, set after the simulated offline edit
			sidebarStarted, releaseSidebar := make(chan struct{}), make(chan struct{})
			actionStarted := make(chan struct{})
			release := make(chan struct{})
			releaseSummary := release
			if followupBeforeAck || ackDuringSummary {
				releaseSummary = make(chan struct{})
			}
			mergeStarted, finishMerge := make(chan struct{}), make(chan struct{})
			handshake := make(chan struct{})
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if static.ServeAsset(w, r) {
					return
				}
				ctx := r.Context()
				projects := []models.Project{project}
				if remote {
					ctx = layout.WithRemoteServers(ctx, []layout.RemoteServer{{Name: "Oldmac", ID: serverID, Projects: []layout.RemoteProject{{ID: project.ID, Name: project.Name, ServerID: serverID}}}})
					projects = nil
				}
				task := &models.Task{ID: id, ProjectID: project.ID, Title: "Draft", Status: models.StatusCompleted, Category: models.CategoryCompleted, WorktreeBranch: "task/example", MergeStatus: models.MergeStatusPending}
				if scenario == "auto-cleanup" {
					task.WorktreePath = "/tmp/task-example"
					if merged.Load() {
						task.WorktreeBranch, task.WorktreePath = "", ""
					}
				}
				if mergeDuringReconnect {
					task.WorktreePath = "/tmp/task-example"
					if changesSummary {
						task.MergeTargetBranch = target
					}
					if scenario == "merge-during-create" && !worktreeChanged.Load() {
						task.WorktreeBranch, task.WorktreePath = "", ""
					}
				}
				if scenario == "reconnect-target" || scenario == "reconnect-stats" {
					task.MergeStatus = models.MergeStatusMerged
					task.MergeTargetBranch = "main"
				}
				if strings.HasPrefix(scenario, "empty-status") {
					task.MergeStatus = ""
					if scenario == "empty-status" {
						task.WorktreePath = "/tmp/task-example"
					}
				}
				if scenario == "peer-conflict" || selectedConflict {
					task.MergeStatus = models.MergeStatusConflict
					task.WorktreePath = "/tmp/task-example"
				}
				if scenario == "local-missed-event" && posts.Load() > 0 {
					task.MergeTargetBranch = "main"
				}
				if scenario == "peer" || scenario == "reconnect-pending-target" {
					task.MergeTargetBranch = "main"
					if targetChanged.Load() {
						task.MergeTargetBranch = "develop"
					}
				}
				if merged.Load() {
					task.MergeTargetBranch = target
					task.MergeStatus = models.MergeStatusMerged
				}
				if strings.HasPrefix(scenario, "reconnect-worktree-") {
					task.MergeStatus = models.MergeStatusMerged
					task.WorktreePath = "/tmp/task-example"
					if scenario == "reconnect-worktree-create" && worktreeChanged.Load() && !merged.Load() {
						task.MergeStatus = models.MergeStatusPending
						task.MergeTargetBranch = "main"
					}
					if (scenario == "reconnect-worktree-create") != worktreeChanged.Load() {
						task.WorktreePath, task.WorktreeBranch = "", ""
					}
				}
				var stats []service.WorktreeFileStat
				if (scenario == "peer" || scenario == "reconnect-stats") && !merged.Load() {
					stats = []service.WorktreeFileStat{{Path: "example.txt", Status: "added"}}
				}
				var component templ.Component
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				switch r.URL.Path {
				case "/tasks/sidebar":
					if !showSidebar {
						w.WriteHeader(http.StatusNoContent)
						return
					}
					hold := holdSidebar.Swap(false)
					if (openRunning && !merged.Load()) || (runningSidebar && (hold || runningFollowup.Load())) {
						task.Status = models.StatusRunning
						task.MergeStatus = models.MergeStatusPending
					}
					if hold {
						task.Title = "Renamed"
						close(sidebarStarted)
						select {
						case <-releaseSidebar:
						case <-ctx.Done():
							return
						case <-time.After(6 * time.Second):
							t.Error("sidebar response never released")
						}
					}
					task.UpdatedAt = time.Now()
					menus := map[string]templ.Component{id: components.TaskListMenuItems(*task)}
					component = layout.TaskListPanelContent(project.ID, layout.TaskListGroups([]models.Task{*task}), menus)
				case "/events/ws":
					if connecting {
						select {
						case <-handshake:
						case <-ctx.Done():
							return
						case <-time.After(8 * time.Second):
							t.Error("merge request never arrived")
							return
						}
					}
					serveBrowserLiveFixture(w, r, events)
					return
				case base:
					component = TaskDetailPage(projects, task, nil, nil, nil, nil, nil, nil, "chat", nil)
				case base + "/card/merge-options":
					menuGets.Add(1)
					eligible := !merged.Load()
					component = components.TaskCardMergeSubmenus(task, project.ID, components.TaskCardMergeMenuState{LocalEligible: eligible, FastForwardEligible: eligible, PullEligible: true})
					if holdAction.Swap(false) {
						close(actionStarted)
						select {
						case <-ctx.Done():
							return
						case <-time.After(6 * time.Second):
							t.Error("stale menu request was never canceled")
							return
						}
					}
				case "/card":
					if strings.HasPrefix(scenario, "late-card-menu") {
						component = components.TaskCard(*task, project.ID, "completed", nil, nil)
						break
					}
					component = components.TaskCard(*task, project.ID, "completed", nil, nil, map[string]components.TaskCardMergeMenuState{id: {LocalEligible: true, FastForwardEligible: true, RebaseEligible: true, PullEligible: true}})
				case base + "/thread":
					component = components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30)
				case base + "/changes/summary":
					gets.Add(1)
					comments := 1
					// Hold one response, but retain the edit for subsequent refreshes.
					hold := holdSummary.Swap(false)
					if hold {
						summaryTitle.Store("Renamed offline")
					}
					if title, ok := summaryTitle.Load().(string); ok {
						task.Title, comments = title, 3
					}
					if hold {
						close(actionStarted)
						select {
						case <-releaseSummary:
						case <-ctx.Done():
							return
						case <-time.After(6 * time.Second):
							t.Error("summary never released")
						}
					}
					revision := 0
					if worktreeChanged.Load() {
						switch scenario {
						case "merge-during-newer-summary", "merge-during-sidebar-summary", "merge-during-changes-summary":
							revision = 1000002
						case "merge-during-older-summary":
							revision = 1000000
						}
					}
					if (staleNotification || currentNotification || followupBeforeAck || ackDuringSummary) && posts.Load() > 0 {
						revision = 1000002
						if task.MergeStatus == models.MergeStatusPending {
							revision++
						}
					}
					confirmation := ""
					if currentNotification && task.MergeStatus == models.MergeStatusMerged {
						confirmation = "one"
					}
					fmt.Fprintf(w, `{"merge_confirmation":%q,"merge_revision":%d,"title":%q,"review_comments":%d,"has_worktree":%t,"worktree_branch":%q,"worktree_path":%q,"worktree_summary":%q,"files":1,"insertions":1,"deletions":0,"status":"completed","merge_status":"%s","target_branch":%q,"action_revision":"completed:%s:%s:%s"}`, confirmation, revision, task.Title, comments, task.WorktreeBranch != "" || task.WorktreePath != "", task.WorktreeBranch, task.WorktreePath, WorktreeFileSummary(stats), task.MergeStatus, task.MergeTargetBranch, task.MergeStatus, task.WorktreeBranch, task.WorktreePath)
					return
				case base + "/changes/file":
					file := components.ParseDiffOutput(diff)[0]
					component = components.DiffChunk(components.DiffFileChunks(file, "inline"), 0, "inline", task.ID, nil, 0, components.DiffFileRevision(file, nil))
				case base + "/changes":
					gets.Add(1)
					component = ComposerChangesAction(task, nil, false, false)
					if (lateChanges || selectedDiff || changesSummary) && r.URL.Query().Get("composer_action") == "" {
						component = TaskChangesWorktreeContentWithView(diff, task, nil, nil, nil, task.MergeStatus == models.MergeStatusMerged, task.MergeStatus == models.MergeStatusConflict, false, "inline")
						// Allow the live refresh to complete before this response body.
						w.Header().Set("Cache-Control", "no-store")
						w.(http.Flusher).Flush()
					}
					if ((!lateChanges && !selectedDiff) || r.URL.Query().Get("composer_action") == "") && holdAction.Swap(false) {
						close(actionStarted)
						select {
						case <-release:
						case <-ctx.Done():
							return
						case <-time.After(6 * time.Second):
							t.Error("action response was never released")
						}
					}
				case base + "/worktree":
					if panelGets.Add(1) == 2 && (scenario == "reconnect-target" || scenario == "reconnect-stats") {
						close(actionStarted)
						select {
						case <-release:
						case <-ctx.Done():
							return
						case <-time.After(6 * time.Second):
							t.Error("worktree response was never released")
						}
					}
					component = WorktreeInfoPanel(task, stats)
				case base + "/worktree/action-settings":
					fmt.Fprintf(w, `{"preferences":{"mode":"local","method":"ff","local_branch":%q},"local_branches":[%q]}`, target, target)
					return
				case base + "/worktree/action-local":
					fmt.Fprintf(w, `{"target":%q,"merge_available":true}`, target)
					return
				case base + "/worktree/merge":
					if r.Method != "POST" || r.Header.Get("X-OpenVibely-Live-Merge") != liveHeader || r.FormValue("merge_type") != "ff" {
						t.Errorf("unexpected request: %v", r.Header)
					}
					if posts.Add(1) == 1 && (scenario == "card-response-first" || scenario == "details-response-first" || localSuccess) {
						close(mergeStarted)
						select {
						case <-finishMerge:
						case <-time.After(5 * time.Second):
							t.Error("merge request never released")
						}
						if !localSuccess {
							http.Error(w, "merge unavailable", http.StatusConflict)
							return
						}
					}
					merged.Store(true)
					w.Header().Set("X-OpenVibely-Merge-Token", "one")
					if followupBeforeAck || ackDuringSummary {
						w.Header().Set("X-OpenVibely-Merge-Revision", "1000001")
					}
					if connecting {
						close(handshake)
						headerEvent := strings.Replace(event, target, `caf\u00e9/\u65e5\u672c\u8a9e-\ud83d\ude80`, 1)
						w.Header().Set("HX-Trigger", `{"openvibelyMerge":`+headerEvent+`}`)
					}
					if remote && scenario != "connecting-response-first" {
						if recoverBeforeAck {
							close(mergeStarted)
						} else {
							events <- event
						}
						select {
						case <-release:
						case <-time.After(6 * time.Second):
							t.Error("no update before response")
						}
					}
					w.WriteHeader(204)
					return
				default:
					w.WriteHeader(204)
					return
				}
				if err := component.Render(ctx, w); err != nil {
					t.Error(err)
				}
			}))
			defer server.Close()
			runComposerFocusCDP(t, chrome, server.URL+base, "live-merge", func(b *composerFocusCDP) {
				const changesReady = `String(!!document.querySelector('#changes-content [data-changes-primary]:enabled[aria-busy="false"]'))`
				if selectedDiff {
					b.waitFor("connected", `String(!!window._sidebarSSE)`, "true")
					b.evaluate(`window.taskWorkspace.openChanges();'ok'`)
					b.waitFor("loaded diff", `String(!!document.querySelector('#diff-file-0 .diff-line-content'))`, "true")
					const recovery = `String(document.querySelectorAll('[data-merge-conflict-guidance], #changes-actions-menu [hx-post$="/resolve"], #changes-actions-menu [hx-post$="/abort"]').length)`
					if selectedConflict {
						b.waitFor("conflict controls", recovery, "3")
					} else {
						b.waitFor("merge ready", changesReady, "true")
					}
					if strings.HasSuffix(scenario, "-late") {
						holdAction.Store(true)
						b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
						select {
						case <-actionStarted:
						case <-time.After(4 * time.Second):
							t.Fatal("background diff refresh did not start")
						}
					}
					selected := b.evaluate(`window.selectedToolbar = document.querySelector('#changes-content [data-changes-split]');getSelection().selectAllChildren(document.querySelector('#diff-file-0 .diff-line-content'));getSelection().toString()`)
					if selected == "" {
						t.Fatal("no code selected")
					}
					merged.Store(true)
					if strings.Contains(scenario, "-reconnect") {
						// The merge happened offline. Only the reconnect summary reports it.
						b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
					} else {
						events <- event
					}
					b.waitFor("merge applied", `document.querySelector('#worktree-info-panel')?.dataset.mergeStatus || ''`, "merged")
					if strings.HasSuffix(scenario, "-late") {
						b.waitFor("conflict controls removed", recovery, "0")
						close(release)
						b.waitFor("background diff settled", `String(document.querySelector('#changes-content')._diffRefreshState.pending)`, "false")
					}
					if got := b.evaluate(recovery); got != "0" {
						t.Errorf("obsolete conflict controls remaining: %s", got)
					}
					if got := b.evaluate(`getSelection().toString()`); got != selected {
						t.Errorf("selection changed from %q to %q", selected, got)
					}
					if selectedConflict {
						b.waitFor("PR action preserved", `String(!!document.querySelector('#changes-actions-menu [hx-post$="/pull-request"]:enabled'))`, "true")
					} else {
						if got := b.evaluate(`String(!!document.querySelector('#changes-content [data-changes-primary]:disabled[aria-disabled="true"]'))`); got != "true" {
							t.Fatal("Changes merge action still available after reconnect")
						}
					}
					if scenario == "selected-followup-reconnect" {
						// The toolbar changed locally while the diff and its original metadata stayed pending.
						merged.Store(false)
						b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
						b.waitFor("follow-up pending", `document.querySelector('#worktree-info-panel').dataset.mergeStatus`, "pending")
						b.evaluate(`getSelection().removeAllRanges();'ok'`)
						b.waitFor("follow-up merge action", changesReady, "true")
						return
					}
					b.evaluate(`getSelection().removeAllRanges();'ok'`)
					b.waitFor("deferred toolbar refresh", `String(!window.selectedToolbar?.isConnected && document.querySelector('#changes-content [data-changes-split]')?.dataset.taskMerged === "true")`, "true")
					return
				}
				if lateChanges {
					b.waitFor("connected composer", `String(!!window._sidebarSSE && !!document.querySelector('#composer-changes-action [data-changes-primary]:enabled'))`, "true")
					holdAction.Store(true)
					b.evaluate(`document.addEventListener('htmx:afterRequest',e=>{if(e.detail.target.id==='changes-content')window.changesReturned=true});window.taskWorkspace.openChanges();'ok'`)
					select {
					case <-actionStarted:
					case <-time.After(4 * time.Second):
						t.Fatal("initial Changes request not received")
					}
					merged.Store(true)
					if scenario == "late-changes-reconnect" {
						b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
					} else {
						events <- event
					}
					const state = `document.querySelector('#changes-content [data-changes-split]')?.dataset.taskMerged+'|'+document.querySelector('#changes-content [data-changes-region=context] code:last-child')?.textContent`
					b.waitFor("live Changes state", state, "true|develop")
					close(release)
					b.waitFor("initial Changes response", `String(window.changesReturned)`, "true")
					if got := b.evaluate(state); got != "true|develop" {
						t.Errorf("late Changes response restored %q", got)
					}
					// A subsequent explicit refresh must still be able to replace the toolbar.
					b.evaluate(`document.querySelector('#changes-content [data-changes-split]').dataset.previousToolbar='true';htmx.trigger(document.body,'refreshChanges');'ok'`)
					b.waitFor("fresh Changes response", `String(!!document.querySelector('#changes-content [data-changes-split]:not([data-previous-toolbar])'))`, "true")
					return
				}
				if mergeDuringReconnect {
					const summaries = `performance.getEntriesByType('resource').filter(e=>new URL(e.name).pathname.endsWith('/changes/summary')).length`
					b.waitFor("initial summary", `String(!!window._sidebarSSE && `+summaries+` > 0)`, "true")
					b.evaluate(`window.taskWorkspace.openPanel('details');'ok'`)
					const metadata = `document.querySelector('#task-breadcrumb-title').textContent+'|'+document.querySelector('[data-change-comments]')?.textContent`
					b.waitFor("initial metadata", metadata, "Draft|1 comment")
					b.waitFor("initial panel", `String(!!document.querySelector('#worktree-info-panel'))`, fmt.Sprint(scenario != "merge-during-create"))
					if changesSummary {
						b.evaluate(`window.taskWorkspace.openChanges();'ok'`)
						b.waitFor("initial Changes action", changesReady, "true")
						b.evaluate(`window.originalDiff=document.querySelector('#diff-viewer');'ok'`)
					}
					before := panelGets.Load()
					worktreeChanged.Store(true)
					holdSummary.Store(true)
					const sidebarIcon = `document.querySelector('[data-task-list-row="example"] [data-task-state-icon]')`
					if sidebarSummary {
						b.waitFor("initial sidebar", `String(`+sidebarIcon+`?.dataset.taskState)`, "completed")
						holdSidebar.Store(overlap)
						b.evaluate(`window.sidebarRequests=0;document.getElementById('task-list-groups').addEventListener('htmx:afterRequest',()=>window.sidebarRequests++);'ok'`)
					}
					b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
					select {
					case <-actionStarted:
					case <-time.After(4 * time.Second):
						t.Fatal("reconnect summary not requested")
					}
					if overlap {
						select {
						case <-sidebarStarted:
						case <-time.After(3 * time.Second):
							t.Fatal("reconnect sidebar refresh did not start")
						}
					} else if sidebarSummary {
						b.waitFor("sidebar before merge", `String(window.sidebarRequests)`, "1")
						b.evaluate(`window.originalRow = document.querySelector('[data-task-list-row="example"]');'ok'`)
					}
					events <- event
					b.waitFor("merge applied", `document.querySelector('[data-change-files]')?.textContent || ""`, "2 files")
					if sidebarSummary {
						b.waitFor("merge sidebar", sidebarIcon+`?.dataset.taskState`, "merged")
					}
					wantMetadata := "Renamed offline|3 comments"
					if scenario == "merge-during-replace" {
						summaryTitle.Store("Newer title")
						b.evaluate(`window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_board_updated',task_id:'example',task_name:'Newer title'}}));'ok'`)
						wantMetadata = "Newer title|3 comments"
					}
					close(release)
					b.waitFor("late summary", `String(`+summaries+` >= 2)`, "true")
					b.waitFor("reconnected metadata", metadata, wantMetadata)
					if overlap {
						b.waitFor("pending summary before sidebar", `String(`+sidebarIcon+`?.dataset.taskState)`, "completed")
						close(releaseSidebar)
						b.waitFor("delayed sidebar title", `document.querySelector('[data-task-list-row="example"] .task-list-title')?.textContent`, "Renamed")
						const state = `(() => {
                        const row = document.querySelector('[data-task-list-row="example"]');
                        const menu = row.nextElementSibling.content;
                        return [row.dataset.taskStatus, row.querySelector('[data-task-state-icon]').dataset.taskState,
                            !!menu.querySelector('a[hx-get*="tab=details"]'), !!menu.querySelector('[hx-post$="/cancel"]')].join('|');
                    })()`
						if got := b.evaluate(state); got != "completed|completed|true|false" {
							t.Errorf("delayed sidebar status|icon|edit|cancel = %s", got)
						}
						runningFollowup.Store(true)
						b.evaluate(`htmx.trigger(document.body,'taskListRefresh');'ok'`)
						b.waitFor("fresh running sidebar", state, "running|running|false|true")
						return
					}
					if sidebarSummary {
						want := "merged"
						if scenario == "merge-during-newer-summary" {
							want = "completed"
						}
						if got := b.evaluate(sidebarIcon + `?.dataset.taskState`); got != want {
							t.Fatalf("sidebar after summary = %s, want %s", got, want)
						}
						if want == "completed" {
							b.evaluate(`window.updatedIcon = ` + sidebarIcon + `;htmx.trigger(document.body,'taskListRefresh');'ok'`)
							b.waitFor("unchanged follow-up sidebar", `String(window.sidebarRequests)`, "2")
							if b.evaluate(`String(originalRow.isConnected && updatedIcon.isConnected)`) != "true" {
								t.Error("unchanged refresh replaced the follow-up row or icon")
							}
						}
					}
					if scenario == "merge-during-newer-summary" || changesSummary {
						// The event arrived first, but the summary already reflects a follow-up.
						if got := b.evaluate(`document.querySelector('#worktree-info-panel').dataset.mergeStatus+'|'+document.querySelectorAll('#merge-dropdown button:enabled').length`); got != "pending|3" {
							t.Fatalf("newer summary did not restore pending actions: %s", got)
						}
						if changesSummary {
							b.waitFor("follow-up Changes action", changesReady, "true")
							if b.evaluate(`String(window.originalDiff.isConnected)`) != "true" {
								t.Fatal("unchanged diff replaced")
							}
							return
						}
						b.waitFor("follow-up composer action", `String(!!document.querySelector('#composer-changes-action [data-changes-primary]:enabled[aria-busy="false"]'))`, "true")
						return
					}
					if got := b.evaluate(`document.querySelector('[data-change-files]').textContent`); got != "2 files" {
						t.Errorf("late summary overwrote merged file count: %s", got)
					}
					b.waitFor("merged worktree", `Array.from(document.querySelectorAll('#worktree-info-panel[data-merge-status=merged] code'),el=>el.textContent).join('|')`, "task/new|develop|/tmp/new")
					b.waitFor("merge controls", `String(!!document.querySelector('#worktree-info-panel [data-worktree-cleanup]:not([hidden])') && !document.querySelector('#merge-dropdown'))`, "true")
					if panelGets.Load() != before {
						t.Error("merge fetched extra panel HTML")
					}
					return
				}
				if strings.HasPrefix(scenario, "reconnect-worktree-") {
					create := scenario == "reconnect-worktree-create"
					const present = `String(!!document.querySelector('#worktree-info-panel [data-worktree-cleanup]:not([hidden])'))`
					b.waitFor("initial summary", `String(!!window._sidebarSSE && performance.getEntriesByType('resource').some(e=>new URL(e.name).pathname.endsWith('/changes/summary')))`, "true")
					b.evaluate(`window.taskWorkspace.openPanel('details');'ok'`)
					b.waitFor("initial worktree", present, fmt.Sprint(!create))
					if !create {
						b.waitFor("initial panel request", `String(performance.getEntriesByType('resource').some(e=>new URL(e.name).pathname.endsWith('/worktree')))`, "true")
					}
					before := panelGets.Load()
					worktreeChanged.Store(true)
					b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
					b.waitFor("reconnected worktree", present, fmt.Sprint(create))
					if create {
						b.waitFor("new worktree content", `Array.from(document.querySelectorAll('#worktree-info-panel code'),el=>el.textContent).join('|')`, "task/example|main|/tmp/task-example")
						b.evaluate(`document.querySelector('#worktree-info-panel details').open=true;document.querySelector('#merge-dropdown [data-merge-type="ff"]').click();'ok'`)
						b.waitFor("new merge controls acknowledged", `String(document.querySelectorAll('#merge-dropdown button:disabled').length)`, "3")
						if posts.Load() != 1 {
							t.Fatalf("expected one merge request, got %d", posts.Load())
						}
						events <- event
						b.waitFor("new worktree merged", `document.querySelector('#worktree-info-panel summary .badge')?.textContent.trim()`, "Merged")
					} else if got := b.evaluate(`String(!!document.querySelector('#worktree-info-panel'))`); got != "false" {
						t.Error("stale panel after cleanup")
					}
					if extra := panelGets.Load() - before; extra != 0 {
						t.Errorf("reconnect made %d extra panel requests", extra)
					}
					return
				}
				if scenario == "reconnect-target" || scenario == "reconnect-stats" || scenario == "reconnect-pending-target" {
					b.waitFor("initial summary and worktree", `String(!!window._sidebarSSE && ['/changes/summary', '/worktree'].every(path => performance.getEntriesByType('resource').some(entry => new URL(entry.name).pathname.endsWith(path))))`, "true")
					b.evaluate(`window.taskWorkspace.openPanel('details');document.querySelector('#worktree-info-panel details').open=true;'ok'`)
					if scenario == "reconnect-pending-target" {
						const label = `document.querySelector('#merge-dropdown [role="button"]').textContent.trim()`
						b.waitFor("original merge dropdown", label, "Merge to main")
						before := panelGets.Load()
						targetChanged.Store(true)
						b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
						b.waitFor("updated target", `document.querySelector('[data-worktree-target]').textContent`, "develop")
						if got := b.evaluate(label); got != "Merge to develop" {
							t.Errorf("dropdown = %q, want Merge to develop", got)
						}
						if extra := panelGets.Load() - before; extra != 0 {
							t.Errorf("target-only change made %d extra panel requests", extra)
						}
						return
					}
					const state = `(() => {const panel=document.querySelector('#worktree-info-panel');return [panel.dataset.mergeStatus,panel.querySelector('[data-worktree-target]').textContent,panel.querySelector('details').open].join('|')})()`
					b.waitFor("original target", state, "merged|main|true")
					const stats = `(() => {const el=document.querySelector('[data-worktree-file-summary]');return el.hidden ? 'hidden' : el.textContent})()`
					if scenario == "reconnect-stats" {
						b.waitFor("initial file stats", stats, "1 file(s) changed (+1)")
					}
					// Hold the initial panel state until the reconnect summary arrives.
					b.evaluate(`const wrapper=document.querySelector('#worktree-info-wrapper');
                        const oldPanel=wrapper.querySelector('#worktree-info-panel');
                        wrapper.addEventListener('htmx:afterRequest',()=>window.panelReturned=true,{once:true});
                        htmx.trigger(wrapper,'worktree-info-refresh');'ok'`)
					select {
					case <-actionStarted:
					case <-time.After(3 * time.Second):
						t.Fatal("worktree request never started")
					}
					before := panelGets.Load()
					merged.Store(true)
					b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
					want := "merged|" + target + "|true"
					if scenario == "reconnect-stats" {
						b.waitFor("cleared file stats", stats, "hidden")
					} else {
						b.waitFor("updated target", state, want)
					}
					close(release)
					b.waitFor("old panel response finished", `String(window.panelReturned)`, "true")
					if scenario == "reconnect-stats" {
						if got := b.evaluate(stats); got != "hidden" {
							t.Errorf("late response restored file stats: %s", got)
						}
						b.waitFor("saved review preserved", `document.querySelector('[data-change-files]')?.textContent || ''`, "1 file")
					}
					if got := b.evaluate(state); got != want {
						t.Fatalf("late panel response changed target: %s", got)
					}
					if extra := panelGets.Load() - before; extra != 0 {
						t.Errorf("target-only change made %d extra panel requests", extra)
					}
					b.evaluate(`htmx.trigger(wrapper,'worktree-info-refresh');'ok'`)
					b.waitFor("fresh panel accepted", `String(!oldPanel.isConnected)`, "true")
					b.waitFor("fresh target", state, want)
					return
				}
				if scenario == "peer-conflict" {
					b.waitFor("live worktree ready", `String(!!window._sidebarSSE && !!window.taskWorkspace && !!document.querySelector('#worktree-info-panel details'))`, "true")
					b.evaluate(`window.taskWorkspace.openPanel('details');document.querySelector('#worktree-info-panel details').open=true;'ok'`)
					const actions = `Array.from(document.querySelectorAll('#worktree-info-panel button'), button=>button.textContent.trim()).join('|')`
					b.waitFor("conflict actions", actions, "AI Resolve Conflicts|Abort Merge|Cleanup Worktree")
					merged.Store(true)
					events <- event
					b.waitFor("merged badge", `document.querySelector('#worktree-info-panel summary .badge').textContent.trim()`, "Merged")
					if got := b.evaluate(actions); got != "Cleanup Worktree" || b.evaluate(`String(!!document.querySelector('#worktree-info-panel button:enabled'))`) != "true" {
						t.Errorf("actions after merge = %q, want only Cleanup Worktree", got)
					}
					return
				}
				b.waitFor("live action ready", `String(!!window._sidebarSSE && !!document.querySelector('#composer-changes-action [data-changes-primary]:enabled[aria-busy="false"]'))`, "true")
				b.evaluate(`window.mergeToasts=[];const originalToast=window.showToast;window.showToast=(message,...args)=>{mergeToasts.push(message);originalToast(message,...args)};document.querySelector('#task-message-input').value='keep draft';document.addEventListener('htmx:afterRequest',e=>{if(e.detail.requestConfig.path.includes('/worktree/merge'))window.mergeHTTP=e.detail.xhr.status});'ok'`)
				time.Sleep(650 * time.Millisecond)
				if scenario == "auto-cleanup" {
					b.evaluate(`window.taskWorkspace.openPanel('details');document.querySelector('#worktree-info-panel details').open=true;'ok'`)
					b.waitFor("cleanup available", `String(!!document.querySelector('#worktree-info-panel [data-worktree-cleanup]:enabled:not([hidden])'))`, "true")
					before := panelGets.Load()
					merged.Store(true)
					events <- event
					b.waitFor("automatic merge toast", `mergeToasts.join('|')`, want)
					if got := b.evaluate(`String(!!document.querySelector('#worktree-info-panel'))`); got != "false" {
						t.Error("deleted worktree panel still present after automatic merge")
					}
					if panelGets.Load() != before {
						t.Error("automatic cleanup fetched Worktree HTML")
					}
					return
				}
				if strings.HasPrefix(scenario, "empty-status") {
					b.evaluate(`window.taskWorkspace.openPanel('details');document.querySelector('#worktree-info-panel details').open=true;'ok'`)
					const state = `(() => {
                        const panel=document.querySelector('#worktree-info-panel');
                        const badge=panel.querySelector('summary .badge');
                        const cleanup=panel.querySelector('button[hx-post$="/cleanup"]');
                        return [panel.dataset.mergeStatus, badge?.getClientRects().length ? badge.textContent.trim() : '',
                            cleanup?.getClientRects().length && !cleanup.disabled ? 'cleanup' : '', !!panel.querySelector('#merge-dropdown')].join('|');
                    })()`
					b.waitFor("initial controls", state, "|||true")
					beforePanels := panelGets.Load()
					merged.Store(true)
					events <- event
					b.waitFor("merge dropdown removed", `String(!document.querySelector('#merge-dropdown'))`, "true")
					want := "merged|Merged||false"
					if scenario == "empty-status" {
						want = "merged|Merged|cleanup|false"
					}
					if got := b.evaluate(state); got != want {
						t.Errorf("merged controls = %q, want %q", got, want)
					}
					if panelGets.Load() != beforePanels {
						t.Error("merge reloaded worktree panel")
					}
					return
				}
				if scenario == "peer-squash" {
					b.waitFor("empty worktree summary", `String(!!window._sidebarSSE && !!document.querySelector('[data-worktree-file-summary][hidden]'))`, "true")
					merged.Store(true)
					events <- strings.NewReplacer(`"method":"ff"`, `"method":"squash"`, `"worktree_summary":""`, `"worktree_summary":"1 file(s) changed (+1)"`).Replace(event)
					b.waitFor("live squash summary", `document.querySelector('[data-worktree-file-summary]:not([hidden])')?.textContent || ""`, "1 file(s) changed (+1)")
					b.waitFor("saved review count", `document.querySelector('[data-change-files]')?.textContent || ""`, "2 files")
					return
				}
				before := gets.Load()
				checkCardActions := func(wantEnabled int) {
					t.Helper()
					got := b.evaluate(`document.querySelectorAll('#task-example [data-task-card-merge-action]:enabled').length + '|' + !!document.querySelector('#task-example [data-task-card-pr-action]:enabled')`)
					if got != fmt.Sprintf("%d|true", wantEnabled) {
						t.Errorf("enabled local actions and Create PR = %s, want %d|true", got, wantEnabled)
					}
				}
				if strings.HasPrefix(scenario, "late-card-menu") {
					holdAction.Store(true)
					b.evaluate(`fetch('/card').then(r=>r.text()).then(html=>document.body.insertAdjacentHTML('beforeend','<div id="kanban-board">'+html+'</div>'));'ok'`)
					b.waitFor("card ready", `String(!!document.querySelector('#task-example [data-task-card-menu-trigger]'))`, "true")
					b.evaluate(`const menuTrigger=document.querySelector('#task-example [data-task-card-menu-trigger]');menuTrigger.click();'ok'`)
					select {
					case <-actionStarted:
					case <-time.After(3 * time.Second):
						t.Fatal("no menu request")
					}
					closed := scenario == "late-card-menu-closed"
					if closed {
						b.evaluate(`window.closeKanbanMenu(null,false);'ok'`)
					}
					merged.Store(true)
					events <- event
					b.waitFor("merged card", `document.querySelector('#task-example').dataset.taskMerge`, "merged")
					b.waitFor("menu no longer loading", `String(!document.querySelector('#task-example [data-task-card-merge-options-loading]'))`, "true")
					if b.evaluate(`String(!!document.querySelector('#task-example [data-merge-endpoint="merge"]:enabled'))`) == "true" {
						t.Fatal("late menu response restored enabled merge actions")
					}
					if closed {
						if n := menuGets.Load(); n != 1 {
							t.Fatalf("closed menu made %d requests, want 1", n)
						}
						b.evaluate(`menuTrigger.click();'ok'`)
					}
					b.waitFor("fresh options accepted", `String(!!document.querySelector('#task-example [data-kanban-menu-open="true"] [data-merge-type="ff"]:disabled'))`, "true")
					checkCardActions(0)
					if n := menuGets.Load(); n != 2 {
						t.Fatalf("menu made %d requests, want 2", n)
					}
					return
				}
				checkComposerLocked := func() {
					t.Helper()
					if got := b.evaluate(`(() => {
						const button = document.querySelector('#composer-changes-action [data-changes-primary]');
						button.click();
						return String(button.disabled && button.getAttribute('aria-disabled') === 'true');
					})()`); got != "true" {
						t.Error("composer allowed another merge before the broadcast")
					}
				}
				checkPendingMerge := func() {
					t.Helper()
					select {
					case <-mergeStarted:
					case <-time.After(3 * time.Second):
						t.Fatal("merge never started")
					}
					if scenario == "local-missed-event" {
						// A reconnect while the POST is pending must not unlock or rebuild the menu.
						b.evaluate(`window.lockedPanel=document.querySelector('#worktree-info-panel');
                            window.lockedPanel.querySelector('details').open=true;
                            window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
						b.waitFor("summary applied during merge", `document.querySelector('[data-worktree-target]').textContent`, "main")
						if b.evaluate(`String(window.lockedPanel.isConnected)`) != "true" {
							t.Error("replaced panel during merge")
						}
					}
					checkComposerLocked()
					if got := b.evaluate(`String(document.querySelectorAll('#merge-dropdown button:enabled').length)`); got != "0" {
						t.Errorf("%s worktree actions still enabled during merge", got)
					}
					if scenario == "card-response-first" {
						checkCardActions(0)
					}
					close(finishMerge)
				}
				if scenario == "details-response-first" {
					holdAction.Store(true)
					b.evaluate(`const host=document.getElementById('composer-changes-action');
                        host.addEventListener('htmx:afterRequest',e=>{if(e.target===host)window.actionReturned=true});'ok'`)
					b.evaluate(`window.taskWorkspace.openPanel('details');document.querySelector('#worktree-info-panel details').open=true;'ok'`)
					const ff = `document.querySelector('#merge-dropdown [data-merge-type="ff"]')`
					for _, status := range []string{"409", "204"} {
						if got := b.evaluate(`String(document.querySelectorAll('#merge-dropdown button:enabled').length)`); got != "3" {
							t.Fatalf("expected all three worktree merge actions before request, got %s", got)
						}
						b.evaluate(ff + `.click();'ok'`)
						if status == "409" {
							checkPendingMerge()
						}
						b.waitFor("worktree merge response", `String(window.mergeHTTP)`, status)
						// The failure refreshes composer eligibility. Hold that response past the retry.
						if status == "409" {
							select {
							case <-actionStarted:
							case <-time.After(3 * time.Second):
								t.Fatal("action request never started")
							}
						}
					}
					if got := b.evaluate(ff + `.click();String(document.querySelectorAll('#merge-dropdown button:disabled').length)`); got != "3" {
						t.Errorf("disabled worktree merge actions after 204 = %s, want 3", got)
					}
					close(release)
					b.waitFor("old response finished", `String(window.actionReturned)`, "true")
					b.evaluate(`window.taskWorkspace.closePanel();'ok'`)
					checkComposerLocked()
					events <- event
					b.waitFor("merged worktree menu removed", `String(!document.querySelector('#merge-dropdown'))`, "true")
					if n := posts.Load(); n != 2 {
						t.Errorf("expected one failure and one retry, got %d requests", n)
					}
					return
				}
				if scenario == "card-response-first" {
					b.evaluate(`fetch('/card').then(r=>r.text()).then(html=>document.body.insertAdjacentHTML('beforeend','<div id="kanban-board">'+html+'</div>'));'ok'`)
					b.waitFor("card ready", `String(!!document.querySelector('#task-example [data-task-card-menu-trigger]'))`, "true")
					const ff = `[data-menu-submenu-portaled] [data-task-id="example"][data-merge-type="ff"]`
					openMenu := func() {
						b.evaluate(`document.querySelector('#task-example [data-task-card-menu-trigger]').click();'ok'`)
						b.waitFor("card menu open", `String(!!document.querySelector('[data-kanban-menu-open="true"]'))`, "true")
						b.evaluate(`positionMenuSubmenu(document.querySelector('[data-task-card-local-submenu]'));'ok'`)
						b.waitFor("visible fast-forward", `String(!!document.querySelector('`+ff+`')?.offsetWidth)`, "true")
					}
					for _, status := range []string{"409", "204"} {
						checkCardActions(4)
						openMenu()
						b.evaluate(`document.querySelector('` + ff + `').click();'ok'`)
						if status == "409" {
							checkPendingMerge()
						}
						b.waitFor("card merge response", `String(window.mergeHTTP)`, status)
					}
					checkCardActions(0)
					// Reopen the menu before delivering the successful merge event.
					checkComposerLocked()
					openMenu()
					if got := b.evaluate(`document.querySelector('` + ff + `').click();String(!document.querySelector('#task-example [data-merge-endpoint="merge"]:enabled'))`); got != "true" {
						t.Error("card still allows a second merge after 204")
					}
					events <- event
					b.waitFor("merged card", `document.querySelector('#task-example').dataset.taskMerge`, "merged")
					if posts.Load() != 2 {
						t.Errorf("expected one failure and one retry, got %d requests", posts.Load())
					}
					return
				}
				if scenario == "late-action" {
					holdAction.Store(true)
					b.evaluate(`const host=document.getElementById('composer-changes-action');
                        host.addEventListener('htmx:afterRequest',()=>window.actionReturned=true,{once:true});
                        htmx.trigger(host,'composer-actions-refresh');'ok'`)
					select {
					case <-actionStarted:
					case <-time.After(3 * time.Second):
						t.Fatal("action request never started")
					}
					merged.Store(true)
					events <- event
					b.waitFor("broadcast removed action", `String(!host.querySelector('[data-changes-primary]'))`, "true")
					close(release)
					b.waitFor("old response finished", `String(window.actionReturned)`, "true")
					if b.evaluate(`String(!!host.querySelector('[data-changes-primary]'))`) != "false" {
						t.Fatal("pre-merge response restored the action")
					}
					// New changes make the task mergeable again.
					merged.Store(false)
					b.evaluate(`htmx.trigger(host,'composer-actions-refresh');'ok'`)
					b.waitFor("fresh action accepted", `String(!!host.querySelector('[data-changes-primary]:enabled[aria-busy="false"]'))`, "true")
					if gets.Load() != before+2 || posts.Load() != 0 {
						t.Errorf("unexpected traffic: %d GETs, %d POSTs", gets.Load()-before, posts.Load())
					}
					return
				}
				if strings.HasPrefix(scenario, "reconnect") {
					b.evaluate(`window.taskWorkspace.openPanel('details');document.querySelector('#worktree-info-panel details').open=true;'ok'`)
				}
				checkWorktree := func(want string) {
					t.Helper()
					b.waitFor("worktree status and available actions", `(() => {const panel=document.querySelector('#worktree-info-panel');return [panel.querySelector('details').open,panel.querySelector('summary .badge')?.textContent.trim(),panel.querySelectorAll('#merge-dropdown button:enabled').length].join('|')})()`, want)
				}
				if showSidebar {
					const icon = `document.querySelector('[data-task-list-row="example"] [data-task-state-icon]')`
					const openMenu = `document.querySelector('[data-task-list-row="example"]').dispatchEvent(new MouseEvent('contextmenu',{bubbles:true,clientX:90,clientY:120}));'ok'`
					const menuState = `(() => {
                        const menu = document.querySelector('[data-task-list-context-menu]');
                        const edit = menu.querySelector('a[hx-get="/tasks/example?tab=details&from=tasks"]');
                        return [menu.dataset.kanbanMenuOpen, !!menu.querySelector('[hx-post$="/cancel"]:enabled'), !!edit, !!menu.querySelector('[hx-delete="/tasks/example"]')].join('|');
                    })()`
					if openRunning {
						b.waitFor("initial running icon", `String(`+icon+`?.dataset.taskState)`, "running")
						b.evaluate(openMenu)
						b.waitFor("running menu", menuState, "true|true|false|true")
					} else {
						b.waitFor("initial sidebar icon", `String(`+icon+`?.dataset.taskState)`, "completed")
					}
					if lateSidebar {
						holdSidebar.Store(true)
						b.evaluate(`htmx.trigger(document.getElementById('task-list-groups'),'taskListRefresh');'ok'`)
						select {
						case <-sidebarStarted:
						case <-time.After(3 * time.Second):
							t.Fatal("sidebar refresh did not start")
						}
					}
					b.evaluate(`window.originalRow = document.querySelector('[data-task-list-row="example"]');'ok'`)
					merged.Store(true)
					events <- event
					b.waitFor("broadcast removed action", `String(!document.querySelector('#composer-changes-action [data-changes-primary]'))`, "true")
					b.waitFor("merged sidebar icon", icon+`?.dataset.taskState`, "merged")
					if lateSidebar {
						close(releaseSidebar)
						b.waitFor("sidebar title update", `document.querySelector('[data-task-list-row="example"] .task-list-title')?.textContent`, "Renamed")
						if got := b.evaluate(icon + `?.dataset.taskState`); got != "merged" {
							t.Errorf("late sidebar response restored %q instead of merged", got)
						}
					}
					if openRunning || runningSidebar {
						if !openRunning {
							b.evaluate(openMenu)
						}
						if got := b.evaluate(menuState); got != "true|false|true|true" {
							t.Errorf("merged menu open|cancel|edit|delete = %s", got)
						}
						b.evaluate(`document.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));'ok'`)
					}
					if runningSidebar {
						if got := b.evaluate(icon + `.closest('[data-task-list-row]').dataset.taskStatus`); got != "completed" {
							t.Errorf("late sidebar restored execution status %q", got)
						}
						runningFollowup.Store(true)
						b.evaluate(`htmx.trigger(document.body,'taskListRefresh');'ok'`)
						b.waitFor("later running follow-up", icon+`?.dataset.taskState`, "running")
						b.evaluate(openMenu)
						b.waitFor("running follow-up menu", menuState, "true|true|false|true")
						return
					}
					if openRunning || scenario == "reconnect-sidebar-merged" {
						b.evaluate(`window.mergedIcon = ` + icon + `;
                            document.getElementById('task-list-groups').addEventListener('htmx:afterRequest', () => window.sidebarRefreshed = true, {once:true});
                            window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
						b.waitFor("unchanged sidebar response", `String(window.sidebarRefreshed)`, "true")
						if b.evaluate(`String(originalRow.isConnected && mergedIcon.isConnected)`) != "true" {
							t.Error("unchanged sidebar refresh replaced the merged task row or icon")
						}
						return
					}
					// A follow-up finished while disconnected, returning the task to its pre-merge revision.
					merged.Store(false)
					b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
					b.waitFor("merge action restored after follow-up", `String(!!document.querySelector('#composer-changes-action [data-changes-primary]:enabled[aria-busy="false"]'))`, "true")
					checkWorktree("true|Pending Merge|3")
					b.waitFor("follow-up sidebar icon", icon+`?.dataset.taskState`, "completed")
					if got := b.evaluate(`mergeToasts.length+'|'+document.querySelector('#task-message-input').value`); got != "1|keep draft" {
						t.Errorf("unexpected reconnect: %s", got)
					}
					return
				}
				if scenario == "reconnect" {
					merged.Store(true)
					b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
					b.waitFor("missed merge reconciled", `String(!document.querySelector('#composer-changes-action [data-changes-primary]'))`, "true")
					checkWorktree("true|Merged|0")
					if got := b.evaluate(`mergeToasts.length+'|'+document.querySelector('#task-message-input').value`); got != "0|keep draft" {
						t.Errorf("unexpected reconnect: %s", got)
					}
					return
				}
				if scenario == "local-response-first" {
					b.evaluate(`originalToast('Draft', 'completed', 'example');'ok'`)
					b.waitFor("completion toast", `String(!!document.querySelector('.toast-notification[data-task-id="example"]'))`, "true")
				}
				const displayedTarget = `Array.from(document.querySelectorAll("#worktree-info-panel code"),el=>el.textContent).join("|")`
				var expectedPosts int32
				if scenario == "peer" {
					b.evaluate(`fetch('/card').then(r=>r.text()).then(html=>document.body.insertAdjacentHTML('beforeend',html));'ok'`)
					b.waitFor("original worktree branches", displayedTarget, "task/example|main")
					b.waitFor("initial file stats", `String(document.querySelector('#worktree-info-panel').textContent.includes('1 file(s) changed'))`, "true")
					b.waitFor("mergeable card", `String(!!document.querySelector('#task-example [data-merge-endpoint="merge"]:enabled'))`, "true")
					checkCardActions(4)
				} else {
					expectedPosts = 1
					b.click(`#composer-changes-action [data-changes-primary]`)
				}
				if localSuccess {
					checkPendingMerge()
					b.waitFor("204 before event", `String(window.mergeHTTP)`, "204")
					checkComposerLocked()
					if got := b.evaluate(`String(document.querySelectorAll('#merge-dropdown button:disabled').length)`); got != "3" {
						t.Errorf("disabled worktree merge actions after composer success = %s, want 3", got)
					}
				}
				if scenario == "local-missed-event" {
					// The 204 arrived but the broadcast was missed. A follow-up has already
					// brought the task back to Pending on the same worktree.
					beforePanels := panelGets.Load()
					merged.Store(false)
					b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
					b.waitFor("composer ready after missed merge", `String(!!document.querySelector('#composer-changes-action [data-changes-primary]:enabled[aria-busy="false"]'))`, "true")
					checkWorktree("true|Pending Merge|3")
					if panelGets.Load() != beforePanels {
						t.Error("recovery fetched Worktree HTML")
					}
					return
				}
				if !remote {
					merged.Store(true)
					events <- event
				}
				if recoverBeforeAck {
					// The reconnect summary is the only confirmation before new work arrives.
					select {
					case <-mergeStarted:
					case <-time.After(3 * time.Second):
						t.Fatal("remote merge never started")
					}
					if followupBeforeAck || ackDuringSummary {
						// The broadcast was missed. Reconnect sees either this merge or a later follow-up.
						merged.Store(!followupBeforeAck)
						holdSummary.Store(true)
						b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
						select {
						case <-actionStarted:
						case <-time.After(3 * time.Second):
							t.Fatal("missing summary")
						}
						const actions = `document.querySelector('#worktree-info-panel').dataset.mergeStatus+'|'+document.querySelectorAll('#merge-dropdown button:enabled').length`
						if ackDuringSummary {
							close(release)
							b.waitFor("ack before summary", `String(window.mergeHTTP)`, "204")
						}
						close(releaseSummary)
						b.waitFor("summary delivered", `document.querySelector('[data-change-comments]').textContent`, "3 comments")
						if ackDuringSummary {
							if got := b.evaluate(actions); got != "merged|0" {
								t.Fatalf("merged summary ignored: %s", got)
							}
							return
						}
						if got := b.evaluate(actions); got != "pending|0" {
							t.Errorf("unlocked before response: %s", got)
						}
						close(release)
						b.waitFor("ack after follow-up", `String(window.mergeHTTP)`, "204")
						if got := b.evaluate(actions); got != "pending|3" {
							t.Fatalf("follow-up actions after stale 204: %s", got)
						}
						b.waitFor("follow-up composer", `String(!!document.querySelector('#composer-changes-action [data-changes-primary]:enabled[aria-busy="false"]'))`, "true")
						return
					}
					b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
					b.waitFor("merged summary", `document.querySelector('#worktree-info-panel').dataset.mergeStatus`, "merged")
				} else {
					b.waitFor("merge toast", `document.querySelector('[data-toast-key^="merge:"] .toast-message-container span:last-child')?.textContent || ""`, want)
				}
				if currentNotification {
					close(release)
					b.waitFor("HTTP confirmation", `String(window.mergeHTTP)`, "204")
					if !connecting {
						events <- event
					}
					// Replay the current merge and an unrelated older merge to the same target.
					events <- event
					events <- strings.NewReplacer(`"token":"one"`, `"token":"old"`, `"merge_revision":1000001`, `"merge_revision":999999`).Replace(event)
					events <- strings.ReplaceAll(event, id, "other-task")
					b.waitFor("socket drained", `String(!!document.querySelector('[data-toast-key="merge:other-task:one"]'))`, "true")
					if got := b.evaluate(`mergeToasts.join('|')`); got != want+"|"+want {
						t.Errorf("current and other task toasts = %q", got)
					}
					if got := b.evaluate(`document.querySelector('[data-change-files]').textContent`); got != "1 file" {
						t.Errorf("confirmation replaced summary: %s", got)
					}
					return
				}
				if scenario == "remote-late-ack" || recoverBeforeAck {
					// A follow-up can become mergeable before the original POST returns.
					merged.Store(false)
					b.evaluate(`window.dispatchEvent(new CustomEvent('sse-live-connected',{detail:{reconnected:true}}));'ok'`)
					const actions = `document.querySelector('#worktree-info-panel').dataset.mergeStatus+'|'+document.querySelectorAll('#merge-dropdown button:enabled').length`
					b.waitFor("new merge available", actions, "pending|3")
					close(release)
					b.waitFor("delayed confirmation", `String(window.mergeHTTP)`, "204")
					if staleNotification {
						if !connecting {
							events <- event
						}
						// A later event on the same socket proves the delayed notification has been processed.
						events <- strings.ReplaceAll(strings.Replace(event, `"token":"one"`, `"token":"other"`, 1), id, "other-task")
						b.waitFor("other task delivered", `String(!!document.querySelector('[data-toast-key="merge:other-task:other"]'))`, "true")
						if got := b.evaluate(actions + `+'|'+mergeToasts.length`); got != "pending|3|1" {
							t.Fatalf("stale notification changed actions or showed a toast: %s", got)
						}
					}
					b.waitFor("composer ready", `String(!!document.querySelector('#composer-changes-action [data-changes-primary]:enabled[aria-busy="false"]'))`, "true")
					if got := b.evaluate(actions); got != "pending|3" {
						t.Errorf("late confirmation changed worktree actions to %s", got)
					}
					if staleNotification {
						merged.Store(true)
						events <- strings.NewReplacer(`"token":"one"`, `"token":"next"`, `"merge_revision":1000001`, `"merge_revision":1000004`).Replace(event)
						b.waitFor("newer merge delivered", actions+`+'|'+mergeToasts.length`, "merged|0|2")
					}
					return
				}
				if scenario == "connecting-response-first" {
					b.waitFor("HTTP confirmation before broadcast", `String(window.mergeHTTP)`, "204")
				} else if remote {
					close(release)
					b.waitFor("204 after event", `String(window.mergeHTTP)`, "204")
				}
				events <- event
				b.waitFor("no stale merge action", `String(!document.querySelector('#composer-changes-action [data-changes-primary]'))`, "true")
				b.waitFor("summary applied", `document.querySelector('[data-change-files]').textContent`, "2 files")
				time.Sleep(500 * time.Millisecond)
				if got := b.evaluate(`mergeToasts.join(',')+'|'+document.querySelector('#task-message-input').value`); got != want+"|keep draft" {
					t.Errorf("toast and draft: %s", got)
				}
				if scenario == "peer" {
					if b.evaluate(`String(document.querySelector('#worktree-info-panel').textContent.includes('file(s) changed'))`) != "false" {
						t.Error("worktree still displays pre-merge file stats")
					}
					if got := b.evaluate(displayedTarget); got != "task/example|develop" {
						t.Errorf("worktree branches after peer merge = %q, want task/example|develop", got)
					}
					b.waitFor("merged card", `String(!!document.querySelector('#task-example[data-task-merge="merged"] [data-task-state="merged"]') && !document.querySelector('#task-example [data-merge-endpoint="merge"]:enabled'))`, "true")
					checkCardActions(0)
				}
				if scenario == "local-response-first" {
					if got := b.evaluate(`Array.from(document.querySelectorAll('.toast-notification .toast-message-container span:last-child'), el=>el.textContent).join('|')`); got != "Draft|"+want {
						t.Errorf("visible toasts after duplicate event: %s", got)
					}
				}
				if scenario == "peer" || connecting {
					// A different merge with the same message must have its own toast.
					events <- strings.Replace(event, `"token":"one"`, `"token":"two"`, 1)
					b.waitFor("independent merge toast", `String(document.querySelectorAll('[data-toast-key^="merge:"]').length)`, "2")
				}
				if (!connecting && gets.Load() != before) || posts.Load() != expectedPosts {
					t.Errorf("extra GETs %d, merge POSTs %d", gets.Load()-before, posts.Load())
				}
				if !strings.Contains(b.evaluate(`location.pathname`), id) {
					t.Error("navigated away")
				}
			})
		})
	}
}
