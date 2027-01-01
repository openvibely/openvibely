package pages

import (
	"errors"
	"fmt"
	"github.com/a-h/templ"
	"github.com/openvibely/openvibely/web/templates/layout"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
)

func TestBrowserFunctional_ChangesExplorer(t *testing.T) {
	runChangesExplorerBrowser(t, false)
}

func TestBrowserFunctional_SavedChangesExplorer(t *testing.T) {
	runChangesExplorerBrowser(t, true)
}

func runChangesExplorerBrowser(t *testing.T, saved bool) {
	chrome := chatNavigationChromePath(t)
	project := models.Project{ID: "explorer-project", Name: "Explorer"}
	task := &models.Task{ID: "explorer-task", ProjectID: project.ID, Title: "Explore changes", WorktreeBranch: "task/explorer", Status: models.StatusCompleted, Category: models.CategoryCompleted}
	if saved {
		task.WorktreeBranch = ""
		task.MergeStatus = models.MergeStatusMerged
	}
	// Keep both inline bodies taller than the 2,000px scroll assertions.
	// Every refresh also carries these hunks through the 350-file scenarios.
	const lines = 72
	diff := ""
	for _, path := range []string{"src/first.go", "src/nested/second.go"} {
		diff += fmt.Sprintf("diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -1,%d +1,%d @@\n", path, path, path, path, lines, lines)
		for line := 0; line < lines; line++ {
			diff += fmt.Sprintf("-old %d\n+%s line %d\n", line, path, line)
		}
	}
	var returnFailures atomic.Int32
	var cleared atomic.Bool
	var edited atomic.Bool
	var explorerDiff atomic.Pointer[string]
	var metadataChanged atomic.Bool
	fileBlock := func(name string) string {
		return fmt.Sprintf("diff --git a/%[1]s b/%[1]s\n--- a/%[1]s\n+++ b/%[1]s\n@@ -0,0 +1 @@\n+extra file %[1]s\n", name)
	}
	largeDiff := diff
	for i := 0; i < 350; i++ {
		largeDiff += fileBlock(fmt.Sprintf("zextra%03d.txt", i))
	}
	renamedDiff := strings.ReplaceAll(largeDiff, "zextra010.txt", "zextra010a.txt")
	removedDiff := strings.Replace(renamedDiff, fileBlock("zextra328.txt"), "", 1)
	boundaryDiff := renamedDiff
	for i := 0; i < 99; i++ {
		boundaryDiff += fileBlock(fmt.Sprintf("inserted%03d.txt", i))
	}
	expandedDiff := boundaryDiff
	for i := 99; i < 125; i++ {
		expandedDiff += fileBlock(fmt.Sprintf("inserted%03d.txt", i))
	}
	currentDiff := func() string {
		if cleared.Load() {
			return ""
		}
		if snapshot := explorerDiff.Load(); snapshot != nil {
			return *snapshot
		}
		if edited.Load() {
			return strings.ReplaceAll(diff, "+src/nested/second.go line 0", "+updated second file")
		}
		return diff
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/tasks":
			content := templ.Raw(`<a id="open-explorer-task" href="/tasks/explorer-task" hx-get="/tasks/explorer-task" hx-target="#main-content" hx-push-url="true">Task</a>`)
			content = templ.Join(content, components.SwarmDetails(models.Task{SwarmChildren: []models.Task{*task}}))
			if r.Header.Get("HX-Request") == "true" {
				if err := content.Render(r.Context(), w); err != nil {
					t.Error(err)
				}
				return
			}
			if err := layout.Base("Tasks", []models.Project{project}, project.ID).Render(templ.WithChildren(r.Context(), content), w); err != nil {
				t.Error(err)
			}
		case "/providers":
			fmt.Fprint(w, `<div id="providers-container">Providers</div>`)
		case "/themes":
			if err := ThemesContent(nil).Render(r.Context(), w); err != nil && r.Context().Err() == nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
				t.Error(err)
			}
		case "/tasks/explorer-task":
			if returnFailures.Load() > 0 {
				returnFailures.Add(-1)
				http.Error(w, "Unavailable", http.StatusServiceUnavailable)
				return
			}
			if r.Header.Get("HX-Request") == "true" {
				tab := r.URL.Query().Get("tab")
				if tab == "" {
					tab = "chat"
				}
				if err := TaskDetailContent(task, nil, nil, nil, nil, nil, nil, tab, nil).Render(r.Context(), w); err != nil {
					t.Error(err)
				}
				return
			}
			err := TaskDetailPage([]models.Project{project}, task, nil, nil, nil, nil, nil, nil, "chat", nil).Render(r.Context(), w)
			if err != nil {
				t.Error(err)
			}
		case "/tasks/explorer-task/worktree/action-settings":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"preferences":{"mode":"pr","repository":"https://github.com/example/repo","branch":"main","local_branch":"main","method":"merge"},"repositories":[{"url":"https://github.com/example/repo","name":"example/repo","default_branch":"main"}],"local_branches":["main"]}`)
		case "/tasks/explorer-task/worktree/action-branches":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"branches":["main"],"has_more":false}`)
		case "/tasks/explorer-task/worktree/action-local":
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"merge_available":true,"rebase_available":true}`)
		case "/tasks/explorer-task/thread":
			if err := components.TaskThreadView(task, nil, nil, nil, nil, nil, false, 30).Render(r.Context(), w); err != nil && r.Context().Err() == nil {
				t.Error(err)
			}
		case "/tasks/explorer-task/changes":
			current := currentDiff()
			responseTask := *task
			var pr *models.TaskPullRequest
			if metadataChanged.Load() {
				responseTask.MergeTargetBranch = "release"
				responseTask.MergeStatus = models.MergeStatusConflict
				pr = &models.TaskPullRequest{PRNumber: 42, PRURL: "https://github.com/example/repo/pull/42"}
			}
			content := TaskChangesWorktreeContent(current, &responseTask, nil, nil, pr, false, false)
			if saved {
				content = TaskChangesContent(current, task.ID, nil)
			}
			if err := content.Render(r.Context(), w); err != nil && r.Context().Err() == nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
				t.Error(err)
			}
		case "/tasks/explorer-task/changes/file":
			index, _ := strconv.Atoi(r.URL.Query().Get("file_index"))
			files := components.ParseDiffOutput(currentDiff())
			if index < 0 || index >= len(files) {
				http.Error(w, "changed", 409)
				return
			}
			view := r.URL.Query().Get("view")
			chunk, _ := strconv.Atoi(r.URL.Query().Get("chunk"))
			chunks := components.DiffFileChunks(files[index], view)
			if chunk < 0 || chunk >= len(chunks) {
				http.Error(w, "invalid chunk", 400)
				return
			}
			if err := components.DiffChunk(chunks, index, view, task.ID, nil, chunk, components.DiffFileRevision(files[index], nil)).Render(r.Context(), w); err != nil && r.Context().Err() == nil && !errors.Is(err, syscall.EPIPE) && !errors.Is(err, syscall.ECONNRESET) {
				t.Error(err)
			}
		case "/tasks/explorer-task/changes/summary":
			fmt.Fprint(w, `{"files":2,"insertions":2,"deletions":2}`)
		default:
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer server.Close()
	if !saved {
		openSwarmDiff := func(b *composerFocusCDP) {
			b.waitFor("swarm board ready", `String(document.readyState==='complete' && !!document.querySelector('details.task-card-swarm summary') && !!window.htmx)`, "true")
			b.click(`details.task-card-swarm summary`)
			b.click(`details.task-card-swarm a[href*="tab=changes"]`)
		}
		runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id="+project.ID, "swarm-diff-return", func(b *composerFocusCDP) {
			openSwarmDiff(b)
			b.waitFor("swarm changes", `String(!!document.querySelector('#changes-explorer-host [data-explorer-path]'))`, "true")
			b.click(`#changes-explorer-host .explorer-back`)
			b.waitFor("return to project board", `String(location.pathname==='/tasks' && new URLSearchParams(location.search).get('project_id')==='explorer-project' && !!document.querySelector('#open-explorer-task'))`, "true")
		})
		runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id="+project.ID, "swarm-diff-history", func(b *composerFocusCDP) {
			openSwarmDiff(b)
			b.waitFor("swarm diff", `String(!!document.querySelector('#changes-explorer-host [data-explorer-path]'))`, "true")
			b.click(`#task-breadcrumb-title`)
			const tab = `new URLSearchParams(location.search).get('tab')`
			b.waitFor("worker thread", tab, "chat")
			b.evaluate(`window.taskWorkspace.openChanges();'reopen'`)
			b.waitFor("thread diff", tab, "changes")
			b.navigateHistory(-1)
			b.waitFor("previous thread", tab, "chat")
			b.navigateHistory(-1)
			b.waitFor("original swarm diff", tab, "changes")
			b.click(`#changes-explorer-host .explorer-back`)
			b.waitFor("return to board after browser Back", `String(location.pathname==='/tasks' && !!document.querySelector('#open-explorer-task'))`, "true")
		})
		runComposerFocusCDP(t, chrome, server.URL+"/tasks/explorer-task?tab=changes&from=swarm-diff&project_id="+project.ID, "swarm-diff-reload", func(b *composerFocusCDP) {
			b.waitFor("swarm diff loaded", `String(!!document.querySelector('#changes-explorer-host [data-explorer-path]'))`, "true")
			b.click(`#task-breadcrumb-title`)
			b.waitFor("worker thread", `new URLSearchParams(location.search).get('tab')`, "chat")
			b.evaluate(`window.taskWorkspace.openChanges();'reopen'`)
			b.waitFor("thread diff URL", `String(new URLSearchParams(location.search).get('tab')==='changes' && !new URLSearchParams(location.search).has('from'))`, "true")
			b.reload()
			b.waitFor("reloaded diff", `String(!!document.querySelector('#changes-explorer-host [data-explorer-path]'))`, "true")
			b.click(`#changes-explorer-host .explorer-back`)
			b.waitFor("return to worker thread", `String(location.pathname==='/tasks/explorer-task' && document.getElementById('task-message-input')?.checkVisibility())`, "true")
		})
	}
	runComposerFocusCDP(t, chrome, server.URL+"/tasks?project_id="+project.ID, "changes-explorer", func(b *composerFocusCDP) {
		b.waitFor("board ready", `String(document.readyState==='complete' && !!window.htmx)`, "true")
		b.evaluate(`document.getElementById('open-explorer-task').click();'task'`)
		b.waitFor("workspace ready", `String(document.readyState==='complete' && !!window.taskWorkspace && !!document.getElementById('task-message-input'))`, "true")
		b.evaluate(`document.getElementById('task-message-input').value='Keep this draft';window.changesLoads=0;document.addEventListener('htmx:beforeSend',e=>{if(e.detail.target&&e.detail.target.id==='changes-content')window.changesLoads++;});document.addEventListener('htmx:afterRequest',e=>{if(e.detail.target&&e.detail.target.id==='changes-content')window.changesLoads--;});'track changes loads'`)
		waitChangesLoaded := func(name string) {
			b.waitFor(name+" settled", `String(window.changesLoads===0 && !!document.querySelector('#changes-content #diff-viewer') && !document.getElementById('changes-content')._diffRefreshState?.pending && !document.querySelector('#changes-content.htmx-swapping, #changes-content.htmx-settling'))`, "true")
		}
		b.evaluate(`document.getElementById('task-list-toggle').click();window.taskWorkspace.openChanges();'open'`)
		b.waitFor("tree replaces collapsed task list", `String(document.documentElement.classList.contains('changes-explorer-active') && !document.documentElement.classList.contains('task-list-collapsed') && document.querySelectorAll('#changes-explorer-host [data-explorer-path]').length===2)`, "true")
		b.waitFor("explorer rows clear scrollbar", `(function(){var host=document.getElementById('changes-explorer-host'),rows=Array.from(host.querySelectorAll('.task-list-row,.explorer-back'));return String(rows.length>0 && rows.every(function(row){return host.getBoundingClientRect().right-row.getBoundingClientRect().right>=16}) && host.scrollWidth<=host.clientWidth)})()`, "true")
		b.waitFor("automatically expanded toggle state", `JSON.stringify([document.getElementById('task-list-toggle').getAttribute('aria-expanded'),document.getElementById('task-list-toggle').getAttribute('aria-label')])`, `["true","Collapse task list"]`)
		b.waitFor("explorer controls visible in sidebar", `String(document.querySelector('#changes-explorer-host .explorer-back').getBoundingClientRect().height>0 && document.querySelector('#changes-explorer-host [data-explorer-path]').getBoundingClientRect().height>0)`, "true")
		b.evaluate(`document.getElementById('task-list-toggle').click();'collapse explorer'`)
		b.waitFor("explorer temporarily collapsed", `String(document.documentElement.classList.contains('task-list-collapsed'))`, "true")
		b.evaluate(`document.getElementById('task-list-toggle').click();'expand explorer'`)
		b.waitFor("explorer toggle preserves task preference", `JSON.stringify([document.documentElement.classList.contains('task-list-collapsed'),localStorage.getItem('openvibely.taskListCollapsed')])`, `[false,"true"]`)
		b.waitFor("titlebar controls remain visible", `String(['.task-list-brand','#task-list-search-toggle','#task-list-new'].every(function(selector){var el=document.querySelector(selector);return el.getBoundingClientRect().height>0 && getComputedStyle(el).visibility==='visible';}))`, "true")
		b.evaluate(`document.getElementById('task-list-search-toggle').click();'search files'`)
		b.waitFor("file search stays in changes", `String(document.documentElement.classList.contains('changes-explorer-active') && document.activeElement===document.getElementById('task-list-search-input'))`, "true")
		b.evaluate(`var input=document.getElementById('task-list-search-input');input.value='second';input.dispatchEvent(new Event('input'));'filter files'`)
		b.waitFor("menu search filters files", `String(document.querySelectorAll('[data-explorer-path]').length===1 && !!document.querySelector('[data-explorer-path="src/nested/second.go"]'))`, "true")
		b.evaluate(`document.getElementById('task-list-search-clear').click();document.getElementById('task-list-search-toggle').click();'close search'`)

		waitChangesLoaded("changes reload")
		b.waitFor("changes use shared card-free layout", `String(!!document.querySelector('#changes-content .task-changes-view') && !document.querySelector('#changes-content .card-body') && !document.querySelector('#changes-content > .card'))`, "true")
		b.waitFor("all inline file cards remain visible", `String(!!document.querySelector('#diff-file-0 .diff-line-content') && ['diff-file-0','diff-file-1'].every(id=>document.getElementById(id).getBoundingClientRect().height>0))`, "true")
		// Load the offscreen target before measuring the selection scroll. A short
		// placeholder otherwise clamps that scroll inside the first file.
		b.evaluate(`document.getElementById('tab-changes').scrollTop=document.getElementById('tab-changes').scrollHeight;'load second file'`)
		b.waitFor("second file loaded", `String(!!document.querySelector('#diff-file-1 .diff-line-content'))`, "true")
		b.evaluate(`document.getElementById('tab-changes').scrollTop=0;'prepare selection scroll'`)
		b.waitFor("first file selected before scroll", `String(document.querySelector('[data-explorer-path="src/first.go"]').getAttribute('aria-current')==='page')`, "true")
		b.evaluate(`document.querySelector('[data-folder="src/nested/"]').open=false;var scroller=document.getElementById('tab-changes');scroller.scrollTop+=document.getElementById('diff-file-1').getBoundingClientRect().top-scroller.getBoundingClientRect().top;'scroll to second file'`)
		b.waitFor("scroll selects file and opens folder", `String(document.querySelector('[data-explorer-path="src/nested/second.go"]').getAttribute('aria-current')==='page' && document.querySelector('[data-folder="src/nested/"]').open)`, "true")
		b.evaluate(`document.getElementById('tab-changes').scrollTop=0;'scroll back to first'`)
		b.waitFor("scroll back selects first file", `String(document.querySelector('[data-explorer-path="src/first.go"]').getAttribute('aria-current')==='page' && !document.querySelector('[data-explorer-path="src/nested/second.go"]').hasAttribute('aria-current'))`, "true")
		b.evaluate(`window.retainedDiffBody=document.getElementById('diff-body-0');window.beforeDiffRevision=document.getElementById('diff-viewer').dataset.diffRevision;'capture body'`)
		b.evaluate(`window.retainedDiffViewer=document.getElementById('diff-viewer');window.taskWorkspace.openThread();window.taskWorkspace.openChanges();'reopen unchanged changes'`)
		waitChangesLoaded("unchanged reopen")
		b.waitFor("unchanged reopen preserves viewer and loaded body", `String(document.getElementById('diff-viewer')===window.retainedDiffViewer && document.getElementById('diff-body-0')===window.retainedDiffBody)`, "true")
		// Background snapshots must retain the same DOM as well.
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff();'refresh unchanged snapshot'`)
		waitChangesLoaded("unchanged live refresh")
		b.waitFor("unchanged live refresh preserves viewer", `String(document.getElementById('diff-viewer')===window.retainedDiffViewer)`, "true")
		if !saved {
			b.evaluate(`document.getElementById('tab-changes').scrollTop=300;window.metadataCardTop=document.getElementById('diff-file-0').getBoundingClientRect().top;window.taskWorkspace.openThread();'leave changes'`)
			metadataChanged.Store(true)
			b.evaluate(`window.taskWorkspace.openChanges();'reopen with changed metadata'`)
			waitChangesLoaded("metadata refresh")
			b.waitFor("PR and conflict controls update without replacing diff", `String(document.getElementById('diff-viewer')===window.retainedDiffViewer && document.getElementById('diff-body-0')===window.retainedDiffBody && document.querySelector('#changes-actions-menu a').textContent.includes('View PR #42') && document.querySelector('#changes-actions-menu').textContent.includes('Abort Merge') && !document.querySelector('#changes-actions-menu').textContent.includes('Create PR') && !!document.querySelector('[data-merge-conflict-guidance]') && document.querySelector('[data-changes-region="context"]').textContent.includes('release') && Math.abs(document.getElementById('diff-file-0').getBoundingClientRect().top-window.metadataCardTop)<2)`, "true")
			b.evaluate(`document.querySelector('[popovertarget="changes-actions-menu"]').click();'open refreshed actions'`)
			b.waitFor("refreshed actions still work", `String(document.getElementById('changes-actions-menu').matches(':popover-open'))`, "true")
			metadataChanged.Store(false)
			b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff();'restore metadata'`)
			waitChangesLoaded("metadata restored")
			b.waitFor("removed conflict guidance and restored PR action", `String(!document.querySelector('[data-merge-conflict-guidance]') && document.querySelector('[data-changes-primary]')?.textContent.includes('Create PR') && !document.querySelector('#changes-actions-menu') && document.getElementById('diff-viewer')===window.retainedDiffViewer && document.getElementById('diff-body-0')===window.retainedDiffBody)`, "true")
			b.evaluate(`document.getElementById('tab-changes').scrollTop=0;'restore scroll'`)
		}
		b.evaluate(`openInlineCommentForm(document.querySelector('#diff-file-0 tr.diff-review-line'));document.querySelector('.review-comment-form textarea').value='Keep review draft';'open draft'`)
		edited.Store(true)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('final');document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('final');'final update during draft'`)
		b.waitFor("final update retained without disturbing draft", `String(document.getElementById('changes-content')._diffRefreshState.dirty && !document.getElementById('changes-content')._diffRefreshState.pending && document.getElementById('diff-viewer').dataset.diffRevision===window.beforeDiffRevision && document.querySelector('.review-comment-form textarea').value==='Keep review draft')`, "true")
		for _, back := range []string{"Settings Back", "browser Back"} {
			b.evaluate(`localStorage.setItem('openvibely.lastSettingsSection','/themes#themes');document.querySelector('.sidebar-aside [data-settings-entry]').click();'settings during review'`)
			b.waitFor("settings during review", `String(!!document.getElementById('themes-container') && !document.querySelector('.htmx-settling'))`, "true")
			if back == "Settings Back" {
				b.click(`#appearance-settings-nav [data-settings-back]`)
			} else {
				b.evaluate(`history.back();'return to review'`)
			}
			b.waitFor(back+" returns to review", `String(location.pathname==='/tasks/explorer-task' && !document.getElementById('settings-content') && !!document.querySelector('#diff-file-0 tr.diff-review-line') && !document.querySelector('.htmx-settling'))`, "true")
			b.waitFor(back+" preserves inline comment", `document.querySelector('#diff-file-0 .review-comment-form textarea')?.value || ''`, "Keep review draft")
		}
		b.evaluate(`document.querySelector('.review-cancel-btn').click();'cancel draft'`)
		b.waitFor("final update resumes after cancel", `String(document.getElementById('diff-viewer').dataset.diffRevision!==window.beforeDiffRevision && !document.getElementById('changes-content')._diffRefreshState.cleanup)`, "true")
		b.waitFor("unchanged body preserved", `String(document.getElementById('diff-body-0')===window.retainedDiffBody)`, "true")
		// Hold a response while a draft opens, then save it without another live event.
		b.evaluate(`window.beforeDiffRevision=document.getElementById('diff-viewer').dataset.diffRevision;window.originalDiffFetch=window.fetch;window.fetch=function(url,opts){if(url.split('?')[0]==='/tasks/explorer-task/changes'){window.fetch=window.originalDiffFetch;return window.originalDiffFetch(url,opts).then(resp=>new Promise(resolve=>{window.releaseDiffResponse=()=>resolve(resp);}));}return window.originalDiffFetch(url,opts);};'hold next response'`)
		edited.Store(false)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('final');'request final diff'`)
		b.waitFor("response held", `String(typeof window.releaseDiffResponse==='function')`, "true")
		b.evaluate(`openInlineCommentForm(document.querySelector('#diff-file-0 tr.diff-review-line'));document.querySelector('.review-comment-form textarea').value='Save review draft';window.releaseDiffResponse();'draft opened during fetch'`)
		b.waitFor("response deferred until save", `String(document.getElementById('changes-content')._diffRefreshState.dirty && !document.getElementById('changes-content')._diffRefreshState.pending && document.getElementById('diff-viewer').dataset.diffRevision===window.beforeDiffRevision)`, "true")
		b.evaluate(`document.querySelector('.review-submit-btn').click();'save draft'`)
		b.waitFor("final update resumes after save", `String(!document.querySelector('.review-comment-form') && document.getElementById('diff-viewer').dataset.diffRevision!==window.beforeDiffRevision && !document.getElementById('changes-content')._diffRefreshState.cleanup)`, "true")
		// A final event during an ordinary in-flight refresh must also be replayed.
		b.evaluate(`window.beforeDiffRevision=document.getElementById('diff-viewer').dataset.diffRevision;delete window.releaseDiffResponse;window.fetch=function(url,opts){if(url.split('?')[0]==='/tasks/explorer-task/changes'){window.fetch=window.originalDiffFetch;return window.originalDiffFetch(url,opts).then(resp=>new Promise(resolve=>{window.releaseDiffResponse=()=>resolve(resp);}));}return window.originalDiffFetch(url,opts);};document.getElementById('task-detail-content')._taskPageAdapter.updateDiff();'hold unchanged response'`)
		b.waitFor("unchanged response held", `String(typeof window.releaseDiffResponse==='function')`, "true")
		edited.Store(true)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('final');window.releaseDiffResponse();'final event during fetch'`)
		b.waitFor("in-flight final event resumes", `String(document.getElementById('diff-viewer').dataset.diffRevision!==window.beforeDiffRevision && !document.getElementById('changes-content')._diffRefreshState.pending)`, "true")

		b.evaluate(`toggleAllDiffFiles(false);document.querySelector('[data-explorer-path="src/nested/second.go"]').click();'expand and navigate'`)
		b.waitFor("second lazy diff loaded", `String(document.getElementById('diff-file-0').getBoundingClientRect().height>0 && document.getElementById('diff-file-1').getBoundingClientRect().height>0 && !!document.querySelector('#diff-file-1 .diff-line-content') && document.getElementById('diff-file-1').getBoundingClientRect().height>2000)`, "true")
		b.evaluate(`document.getElementById('tab-changes').scrollTop=900;'scroll'`)
		b.waitFor("long diff scrolled", `String(document.getElementById('tab-changes').scrollTop>500)`, "true")
		b.waitFor("toolbar and file header stack while scrolling", `String((()=>{const bar=document.querySelector('[data-diff-toolbar]'), scroll=document.getElementById('tab-changes'), header=document.querySelector('#diff-file-1 .diff-file-header');return (Math.abs(bar.getBoundingClientRect().top-scroll.getBoundingClientRect().top)<2 && Math.abs(header.getBoundingClientRect().top-bar.getBoundingClientRect().bottom)<2) || JSON.stringify({bar:bar.getBoundingClientRect().toJSON(),scroll:scroll.getBoundingClientRect().toJSON(),header:header.getBoundingClientRect().toJSON(),offset:getComputedStyle(header).top,position:getComputedStyle(bar).position})})())`, "true")
		if !saved {
			b.waitFor("action settings ready", `String(document.querySelector('[data-changes-settings-toggle]')?.disabled===false)`, "true")
			b.evaluate(`document.querySelector('[data-changes-settings-toggle]').click();'settings'`)
			b.waitFor("action settings open while scrolled", `String(document.getElementById('changes-split-settings').matches(':popover-open'))`, "true")
			assertMenuConsumesOutsideClick(b, `!document.getElementById('changes-split-settings').matches(':popover-open')`)
		}
		b.evaluate(`document.getElementById('tab-changes').style.maxWidth='360px';'narrow changes'`)
		b.waitFor("wrapped toolbar updates sticky offset", `String((()=>{const bar=document.querySelector('[data-diff-toolbar]'),header=document.querySelector('#diff-file-1 .diff-file-header');return bar.getBoundingClientRect().height>60 && Math.abs(header.getBoundingClientRect().top-bar.getBoundingClientRect().bottom)<2})())`, "true")
		b.evaluate(`document.getElementById('tab-changes').style.maxWidth='';'restore changes width'`)
		b.waitFor("toolbar returns to one row", `String((()=>{const height=document.querySelector('[data-diff-toolbar]').getBoundingClientRect().height;return height<60 && parseFloat(document.getElementById('diff-viewer').style.getPropertyValue('--diff-toolbar-height'))===Math.ceil(height)})())`, "true")
		b.evaluate(`document.querySelector('[data-diff-toolbar]').style.height='68.25px';'fractional toolbar height'`)
		b.waitFor("fractional toolbar offset stored", `String(parseFloat(document.getElementById('diff-viewer').style.getPropertyValue('--diff-toolbar-height'))===Math.ceil(document.querySelector('[data-diff-toolbar]').getBoundingClientRect().height))`, "true")
		b.evaluate(`document.querySelector('[data-explorer-path="src/first.go"]').click();'select loaded file'`)
		b.waitFor("loaded file starts at header", `String(!document.getElementById('diff-file-0').hidden && Math.abs(document.getElementById('diff-file-0').getBoundingClientRect().top-document.getElementById('tab-changes').getBoundingClientRect().top-parseFloat(document.getElementById('diff-viewer').style.getPropertyValue('--diff-toolbar-height')))<0.51)`, "true")
		// Wait for the lazy chunks before scrolling inside the retained card.
		b.waitFor("first file expansion finished", `String((()=>{const body=document.getElementById('diff-body-0');return body.style.maxHeight==='' && body.getBoundingClientRect().height>2000})())`, "true")
		b.evaluate(`document.getElementById('tab-changes').scrollTop+=500;'scroll inside first file'`)
		b.waitFor("first header pinned", `String((()=>{const card=document.getElementById('diff-file-0'),header=card.querySelector('.diff-file-header'),scroller=document.getElementById('tab-changes'),offset=parseFloat(document.getElementById('diff-viewer').style.getPropertyValue('--diff-toolbar-height'));return card.getBoundingClientRect().top<scroller.getBoundingClientRect().top && Math.abs(header.getBoundingClientRect().top-scroller.getBoundingClientRect().top-offset)<0.51})())`, "true")
		if result := b.evaluate(`(() => {
			const header = document.querySelector('#diff-file-0 .diff-file-header');
			const body = document.getElementById('diff-body-0');
			window.collapseHeaderTop = header.getBoundingClientRect().top;
			header.click();
			if (body.offsetHeight !== 0) return 'body still moving after collapse';
			header.click();
			if (body.style.maxHeight || body.offsetHeight < 2000) return 'reopened body clipped';
			header.click();
			return body.offsetHeight === 0 ? 'settled' : 'second collapse still moving';
		})()`); result != "settled" {
			t.Fatal(result)
		}
		b.waitFor("collapsed header stays in place", `String(document.querySelector('#diff-file-0 .diff-file-header').hasAttribute('data-collapsed') && document.getElementById('diff-body-0').getBoundingClientRect().height<1 && Math.abs(document.querySelector('#diff-file-0 .diff-file-header').getBoundingClientRect().top-window.collapseHeaderTop)<1 || JSON.stringify({before:window.collapseHeaderTop,after:document.querySelector('#diff-file-0 .diff-file-header').getBoundingClientRect().top,height:document.getElementById('diff-body-0').getBoundingClientRect().height,scroll:document.getElementById('tab-changes').scrollTop}))`, "true")
		b.evaluate(`document.querySelector('[data-explorer-path="src/nested/second.go"]').click();'second'`)
		b.evaluate(`switchDiffView('split',false);'split'`)
		b.waitFor("split selection preserved", `String(['diff-file-split-0','diff-file-split-1'].every(id=>document.getElementById(id).getBoundingClientRect().height>0) && document.getElementById('diff-file-split-1').textContent.includes('second'))`, "true")
		b.evaluate(`document.querySelector('[data-explorer-path="src/nested/second.go"]').click();'navigate split file'`)
		b.waitFor("split file navigation reaches header without hiding other files", `String((()=>{const card=document.getElementById('diff-file-split-1'),scroller=document.getElementById('tab-changes'),offset=parseFloat(document.getElementById('diff-viewer').style.getPropertyValue('--diff-toolbar-height'));return (Math.abs(card.getBoundingClientRect().top-scroller.getBoundingClientRect().top-offset)<2 && document.getElementById('diff-file-split-0').getBoundingClientRect().height>0) || JSON.stringify({card:card.getBoundingClientRect().top,scroll:scroller.getBoundingClientRect().top,offset:offset,height:card.getBoundingClientRect().height,scrollTop:scroller.scrollTop})})())`, "true")
		b.evaluate(`var search=document.querySelector('.explorer-search');search.value='second';search.dispatchEvent(new Event('input'));'filter'`)
		b.waitFor("filtered nested tree", `String(document.querySelectorAll('[data-explorer-path]').length===1 && document.querySelectorAll('.changes-explorer details').length===2)`, "true")
		b.waitFor("filter only affects explorer", `String(['diff-file-split-0','diff-file-split-1'].every(id=>document.getElementById(id).getBoundingClientRect().height>0))`, "true")
		b.evaluate(`search.value='missing';search.dispatchEvent(new Event('input'));'empty'`)
		b.waitFor("empty search", `String(!document.querySelector('.explorer-empty').hidden && !document.querySelector('[data-explorer-path]'))`, "true")
		b.evaluate(`document.querySelector('.explorer-back').click();'back'`)
		b.waitFor("workspace and draft restored", `String(!document.documentElement.classList.contains('appearance-settings') && document.documentElement.classList.contains('task-list-collapsed') && document.getElementById('task-message-input').value==='Keep this draft')`, "true")
		b.evaluate(`window.taskWorkspace.openChanges();'reopen'`)
		b.waitFor("changes reopened", `String(!!document.querySelector('#tab-changes #diff-viewer') && !document.querySelector('#changes-content.htmx-settling'))`, "true")

		b.evaluate(`window.historyComposer=document.getElementById('task-message-input');window.historyComposer.value='Unsent history draft';window.historyComposer.dispatchEvent(new Event('input',{bubbles:true}));history.back();'thread via browser back'`)
		b.waitFor("thread via history", `String(!document.documentElement.classList.contains('changes-explorer-active') && document.getElementById('task-message-input')===window.historyComposer)`, "true")
		b.evaluate(`history.forward();'changes via history'`)
		b.waitFor("changes via history", `String(document.documentElement.classList.contains('changes-explorer-active') && document.getElementById('task-message-input')===window.historyComposer && window.historyComposer.value==='Unsent history draft')`, "true")
		waitChangesLoaded("before Settings")
		// Undo the temporary split layout and toolbar sizing so the same line
		// has the same pixel offset in the freshly rendered inline diff.
		b.evaluate(`document.querySelector('[data-diff-toolbar]').style.height='';switchDiffView('inline',false);toggleAllDiffFiles(true);document.getElementById('tab-changes').scrollTop=0;'reset layout'`)
		b.waitFor("inline diff ready", `String(document.getElementById('diff-body-0').style.maxHeight==='' && document.getElementById('diff-body-0').getBoundingClientRect().height>2000 && document.querySelector('[data-diff-toolbar]').getBoundingClientRect().height<60)`, "true")
		b.evaluate(`document.getElementById('tab-changes').scrollTop=900;'scroll into diff'`)
		b.waitFor("scrolled into diff", `String(document.querySelector('#diff-file-0 tr.diff-review-line') && document.getElementById('tab-changes').scrollTop)`, "900")
		b.evaluate(`window.retainedTaskComposer=document.getElementById('task-message-input');window.retainedTaskWorkspace=window.taskWorkspace;document.getElementById('task-list-toggle').click();localStorage.setItem('openvibely.lastSettingsSection','/themes#themes');document.querySelector('.sidebar-aside [data-settings-entry]').click();'settings from collapsed explorer'`)
		b.waitFor("settings ready", `String(!!document.getElementById('themes-container') && !document.querySelector('#main-content.htmx-settling'))`, "true")
		b.waitFor("settings expands navigation without changing saved preference", `String(!document.documentElement.classList.contains('task-list-collapsed') && document.querySelector('#appearance-settings-nav [data-settings-back]').getBoundingClientRect().height>0 && localStorage.getItem('openvibely.taskListCollapsed')==='true')`, "true")

		b.evaluate(`window.settingsShortcutURL=location.href;window.settingsShortcutHistory=history.length;window.hiddenInspectorState=document.getElementById('task-details-panel').hidden;window.hiddenChangesState=document.getElementById('tab-changes').className;window.taskShortcutsIgnored=['KeyB','KeyD','ArrowUp','ArrowDown','KeyL'].every(code=>{var mac=/Mac|iPhone|iPad/.test(navigator.platform);var e=new KeyboardEvent('keydown',{code:code,key:code,metaKey:mac,ctrlKey:!mac,shiftKey:true,bubbles:true,cancelable:true});document.body.dispatchEvent(e);return !e.defaultPrevented;});'shortcuts in settings'`)
		b.waitFor("hidden task shortcuts ignored in settings", `String(window.taskShortcutsIgnored && location.href===window.settingsShortcutURL && history.length===window.settingsShortcutHistory && document.getElementById('task-details-panel').hidden===window.hiddenInspectorState && document.getElementById('tab-changes').className===window.hiddenChangesState)`, "true")

		b.evaluate(`document.querySelector('#appearance-settings-nav [data-nav-base="/providers"]').click();'providers'`)
		b.waitFor("providers ready", `String(!!document.getElementById('providers-container') && !document.querySelector('#settings-content.htmx-settling'))`, "true")
		b.evaluate(`history.back();'back within settings'`)
		b.waitFor("themes after back", `String(!!document.getElementById('themes-container') && !document.querySelector('#settings-content.htmx-settling'))`, "true")
		b.waitFor("changes task retained after settings history", `String(window.retainedTaskComposer.isConnected && document.getElementById('task-message-input')===window.retainedTaskComposer && window.retainedTaskComposer.value==='Unsent history draft')`, "true")
		b.waitFor("return URL retains task and changes view", `(function(){var u=new URL(document.querySelector('#appearance-settings-nav [data-settings-back]').href);return u.pathname+'?tab='+u.searchParams.get('tab');})()`, "/tasks/explorer-task?tab=changes")
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-settings-back]').click();'return'`)
		b.waitFor("returned to changes", `String(location.pathname==='/tasks/explorer-task' && document.documentElement.classList.contains('changes-explorer-active') && !!document.querySelector('#tab-changes #diff-viewer') && !document.querySelector('#main-content.htmx-settling'))`, "true")
		b.waitFor("diff scroll after Settings", `String(document.querySelector('#diff-file-0 tr.diff-review-line') && document.getElementById('tab-changes').scrollTop)`, "900")
		b.waitFor("fresh task with draft after Settings", `String(window.taskWorkspace!==window.retainedTaskWorkspace && document.getElementById('task-message-input')?.value==='Unsent history draft')`, "true")

		// A connection failure on the way into Settings removes the original diff.
		b.call("Network.enable", map[string]any{}, nil)
		b.call("Network.setBlockedURLs", map[string]any{"urls": []string{"*/themes?*"}}, nil)
		b.evaluate(`document.querySelector('.sidebar-aside [data-settings-entry]').click();'open Settings offline'`)
		b.waitFor("failed Settings entry", `String(!document.querySelector('.htmx-settling') && !!document.querySelector('[data-page-load-error] button:enabled'))`, "true")
		b.call("Network.setBlockedURLs", map[string]any{"urls": []string{}}, nil)
		b.evaluate(`document.querySelector('[data-page-load-error] button').click();'retry Settings'`)
		b.waitFor("Settings after failed entry", `String(!!document.getElementById('themes-container') && !document.querySelector('.htmx-settling'))`, "true")
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-settings-back]').click();'back'`)
		waitChangesLoaded("after Settings entry retry")
		b.waitFor("scroll after Settings entry retry", `String(document.getElementById('tab-changes').scrollTop)`, "900")
		b.waitFor("draft after Settings entry retry", `document.getElementById('task-message-input')?.value || ''`, "Unsent history draft")

		// Failed returns replace the retained workspace with a new error panel each time.
		b.evaluate(`document.querySelector('.sidebar-aside [data-settings-entry]').click();'settings again'`)
		b.waitFor("settings before failed return", `String(!!document.getElementById('settings-content') && !document.querySelector('.htmx-settling'))`, "true")
		returnFailures.Store(2)
		b.evaluate(`document.querySelector('#appearance-settings-nav [data-settings-back]').click();'return'`)
		for attempt := range 3 {
			b.waitFor("failed Changes return", `String(!document.querySelector('.htmx-settling') && !!document.querySelector('[data-page-load-error] button:enabled'))`, "true")
			if attempt == 0 {
				b.call("Network.enable", map[string]any{}, nil)
				b.call("Network.setBlockedURLs", map[string]any{"urls": []string{"*/tasks/explorer-task*"}}, nil)
			} else if attempt == 1 {
				b.waitFor("dropped Changes request", `document.querySelector('[data-page-load-error] span')?.textContent || ''`, "Connection failed")
				b.call("Network.setBlockedURLs", map[string]any{"urls": []string{}}, nil)
			}
			b.evaluate(`window.previousError=document.querySelector('[data-page-load-error]');window.previousError.querySelector('button').click();'retry'`)
			b.waitFor("retry replaced error", `String(!window.previousError.isConnected)`, "true")
		}
		waitChangesLoaded("after Settings retries")
		b.waitFor("diff scroll after Settings retries", `String(document.querySelector('#diff-file-0 tr.diff-review-line') && document.getElementById('tab-changes').scrollTop)`, "900")
		b.waitFor("draft after Settings retries", `document.getElementById('task-message-input')?.value || ''`, "Unsent history draft")

		// Revisit Settings through browser history instead of using the error's Retry button.
		b.evaluate(`document.querySelector('.sidebar-aside [data-settings-entry]').click();'settings'`)
		b.waitFor("Settings before history recovery", `String(!!document.getElementById('themes-container') && !document.querySelector('.htmx-settling'))`, "true")
		returnFailures.Store(1)
		b.click(`#appearance-settings-nav [data-settings-back]`)
		b.waitFor("failed return before history", `String(!!document.querySelector('[data-page-load-error]') && !document.querySelector('.htmx-settling'))`, "true")
		b.evaluate(`history.back();'back to Settings'`)
		b.waitFor("Settings via history", `String(!!document.getElementById('themes-container') && !document.querySelector('.htmx-settling'))`, "true")
		b.click(`#appearance-settings-nav [data-settings-back]`)
		waitChangesLoaded("after history recovery")
		b.waitFor("diff scroll after history recovery", `String(document.getElementById('tab-changes').scrollTop)`, "900")
		b.waitFor("draft after history recovery", `document.getElementById('task-message-input')?.value || ''`, "Unsent history draft")
		b.evaluate(`document.querySelector('.explorer-back').click();'thread'`)
		b.waitFor("original collapse state after settings round trip", `String(document.documentElement.classList.contains('task-list-collapsed') && !document.documentElement.classList.contains('changes-explorer-active'))`, "true")
		b.waitFor("restored collapsed toggle state", `JSON.stringify([document.getElementById('task-list-toggle').getAttribute('aria-expanded'),document.getElementById('task-list-toggle').getAttribute('aria-label')])`, `["false","Expand task list"]`)
		b.evaluate(`document.getElementById('task-list-toggle').click();window.taskWorkspace.openChanges();'changes from expanded workspace'`)
		b.waitFor("changes opens from expanded workspace", `String(document.documentElement.classList.contains('changes-explorer-active') && !document.documentElement.classList.contains('task-list-collapsed'))`, "true")
		b.evaluate(`document.getElementById('task-list-toggle').click();window.syncAppearanceSettings();'temporarily collapse'`)
		b.waitFor("ordinary synchronization respects temporary collapse", `String(document.documentElement.classList.contains('task-list-collapsed') && localStorage.getItem('openvibely.taskListCollapsed')==='false')`, "true")
		b.evaluate(`window.taskWorkspace.openThread();'thread again'`)
		b.waitFor("expanded workspace is restored", `String(!document.documentElement.classList.contains('task-list-collapsed') && !document.documentElement.classList.contains('changes-explorer-active'))`, "true")
		b.waitFor("restored expanded toggle state", `JSON.stringify([document.getElementById('task-list-toggle').getAttribute('aria-expanded'),document.getElementById('task-list-toggle').getAttribute('aria-label')])`, `["true","Collapse task list"]`)
		b.evaluate(`window.taskWorkspace.openChanges();'changes'`)
		waitChangesLoaded("changes")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 390, "height": 844, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("mobile explorer", `String(!!document.querySelector('#changes-explorer-mobile .changes-explorer') && document.getElementById('changes-explorer-mobile').getBoundingClientRect().height>0)`, "true")
		b.evaluate(`search=document.querySelector('.explorer-search');search.value='';search.dispatchEvent(new Event('input'));'clear filter'`)
		b.waitFor("files before refresh", `String(document.querySelectorAll('[data-explorer-path]').length===2)`, "true")
		cleared.Store(true)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'refresh empty'`)
		b.waitFor("live refresh clears explorer", `String(!document.querySelector('#tab-changes #diff-viewer') && document.querySelectorAll('[data-explorer-path]').length===0 && document.querySelector('.explorer-empty').textContent==='No changed files.')`, "true")
		cleared.Store(false)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'refresh files'`)
		b.waitFor("live refresh repopulates explorer", `String(document.querySelectorAll('[data-explorer-path]').length===2 && !document.getElementById('diff-file-0').hidden && !document.getElementById('diff-file-1').hidden)`, "true")
		explorerDiff.Store(&largeDiff)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'many files'`)
		b.waitFor("explorer first page", `String(document.querySelector('#diff-viewer').dataset.fileCount==='352' && document.querySelectorAll('[data-explorer-path]').length===100)`, "true")
		b.waitFor("distant files remain lightweight", `String(document.querySelectorAll('#diff-viewer .diff-file-card').length<30 && document.querySelectorAll('#diff-viewer .diff-file-slot').length>300)`, "true")
		b.evaluate(`var mobileHost=document.getElementById('changes-explorer-mobile');
			var firstFile=()=>mobileHost.querySelector('[data-explorer-path="src/first.go"]');
			var fileOffset=()=>firstFile().getBoundingClientRect().top-mobileHost.getBoundingClientRect().top;
			firstFile().focus();mobileHost.scrollTop+=fileOffset();var initialOffset=fileOffset();'place focused file at top'`)
		explorerDiff.Store(&boundaryDiff)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'move focused file to the last slot on page one'`)
		b.waitFor("page boundary keeps focused file at the same height", `String(document.querySelector('#diff-viewer').dataset.fileCount==='451' && document.activeElement===firstFile() && Math.abs(fileOffset()-initialOffset)<1)`, "true")
		explorerDiff.Store(&largeDiff)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'remove files before the page boundary'`)
		b.waitFor("return from page boundary preserves focus", `String(document.querySelector('#diff-viewer').dataset.fileCount==='352' && document.activeElement===firstFile() && Math.abs(fileOffset()-initialOffset)<1)`, "true")
		b.evaluate(`window.setChangesExplorerSearch('');mobileHost.scrollTop=0;'restore first page'`)
		b.evaluate(`var folderRow=()=>document.querySelector('[data-folder="src/"] > summary');
			var folderOffset=()=>folderRow().getBoundingClientRect().top-document.getElementById('changes-explorer-mobile').getBoundingClientRect().top;
			folderRow().focus();var originalOffset=folderOffset();'focus first folder'`)
		explorerDiff.Store(&expandedDiff)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'insert 125 files before the focused folder'`)
		b.waitFor("folder keeps focus and position beyond the first page", `String(document.querySelector('#diff-viewer').dataset.fileCount==='477' && document.activeElement===folderRow() && Math.abs(folderOffset()-originalOffset)<1)`, "true")
		explorerDiff.Store(&largeDiff)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'return folder to first page'`)
		b.waitFor("folder keeps focus and position on return", `String(document.querySelector('#diff-viewer').dataset.fileCount==='352' && document.activeElement===folderRow() && Math.abs(folderOffset()-originalOffset)<1)`, "true")
		// Focus the last row before the rebuilt tree's pending selection reveal runs.
		b.evaluate(`window.setChangesExplorerSearch('');var explorerHost=document.querySelector('.changes-explorer').parentElement;var focusedFile=document.querySelectorAll('[data-explorer-path]')[99];var originalFolder=document.querySelector('.changes-explorer details');focusedFile.focus();'focus last file to scroll to next page'`)
		b.waitFor("mobile explorer loads next page on scroll", `JSON.stringify([document.querySelectorAll('[data-explorer-path]').length,explorerHost.scrollTop>0,document.activeElement===focusedFile])`, `[200,true,true]`)
		b.waitFor("pagination preserves keyboard focus and existing folders", `String(document.activeElement===focusedFile && focusedFile.isConnected && document.querySelector('.changes-explorer details')===originalFolder)`, "true")
		explorerDiff.Store(&renamedDiff)
		b.evaluate(`var mobileTop=explorerHost.scrollTop;document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'refresh while browsing the file tree'`)
		b.waitFor("changed tree restores focus by path", `String(!!document.querySelector('[data-explorer-path="zextra010a.txt"]') && document.activeElement.dataset.explorerPath===focusedFile.dataset.explorerPath)`, "true")
		b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('refresh settled'))))`)
		b.waitFor("refresh keeps focused row and scroll position", `String(document.activeElement.dataset.explorerPath===focusedFile.dataset.explorerPath && explorerHost.scrollTop===mobileTop)`, "true")
		b.call("Emulation.setDeviceMetricsOverride", map[string]any{"width": 1440, "height": 900, "deviceScaleFactor": 1, "mobile": false}, nil)
		b.waitFor("desktop explorer after resize", `String(!!document.querySelector('#changes-explorer-host .changes-explorer'))`, "true")
		b.evaluate(`explorerHost=document.querySelector('.changes-explorer').parentElement;focusedFile=document.querySelectorAll('[data-explorer-path]')[199];focusedFile.focus();'focus last desktop file to load next page'`)
		b.waitFor("desktop explorer loads next page on scroll", `String(document.querySelectorAll('[data-explorer-path]').length===300 && explorerHost.scrollTop>0)`, "true")
		b.waitFor("desktop pagination preserves keyboard focus", `String(document.activeElement===focusedFile && focusedFile.isConnected)`, "true")
		b.evaluate(`var panel=document.querySelector('#diff-content-inline:not(.hidden),#diff-content-split:not(.hidden)');var card=panel.querySelector('[id$="-330"]');var scroller=document.getElementById('tab-changes');var treeTop=explorerHost.scrollTop;scroller.scrollTop+=card.getBoundingClientRect().top-scroller.getBoundingClientRect().top-parseFloat(document.getElementById('diff-viewer').style.getPropertyValue('--diff-toolbar-height'));'scroll to unlisted file'`)
		b.waitFor("diff highlight updates without moving the focused explorer", `String(document.querySelector('[aria-current="page"][data-explorer-path="zextra328.txt"]') && explorerHost.scrollTop===treeTop && document.activeElement===focusedFile)`, "true")
		b.evaluate(`scroller.dispatchEvent(new WheelEvent('wheel',{deltaY:100}));'resume diff navigation'`)
		b.waitFor("scroll reveals current file beyond pagination", `String((()=>{var row=document.querySelector('[data-explorer-path="zextra328.txt"]');if(!row || row.getAttribute('aria-current')!=='page')return false;var rect=row.getBoundingClientRect(),host=explorerHost.getBoundingClientRect();return rect.top>=host.top-1 && rect.bottom<=host.bottom+1})())`, "true")
		b.evaluate(`var anchorRow=()=>document.querySelector('[data-explorer-path="zextra328.txt"]');anchorRow().focus();var anchorOffset=()=>anchorRow().getBoundingClientRect().top-explorerHost.getBoundingClientRect().top;var beforeOffset=anchorOffset(),beforeTop=explorerHost.scrollTop;'focus visible file'`)
		explorerDiff.Store(&expandedDiff)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'insert 125 files before focus'`)
		b.waitFor("insertions keep focused file in place across pages", `String(document.querySelector('#diff-viewer').dataset.fileCount==='477' && document.activeElement===anchorRow() && explorerHost.scrollTop>beforeTop && Math.abs(anchorOffset()-beforeOffset)<1)`, "true")
		explorerDiff.Store(&renamedDiff)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'remove inserted files'`)
		b.waitFor("removals keep focused file in place", `String(document.querySelector('#diff-viewer').dataset.fileCount==='352' && document.activeElement===anchorRow() && Math.abs(anchorOffset()-beforeOffset)<1 && Math.abs(explorerHost.scrollTop-beforeTop)<1)`, "true")
		explorerDiff.Store(&removedDiff)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'remove focused file'`)
		b.waitFor("missing focused file falls back to scroll offset", `String(!anchorRow() && Math.abs(explorerHost.scrollTop-beforeTop)<1)`, "true")
		explorerDiff.Store(&renamedDiff)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'restore file'`)
		b.waitFor("restored file available", `String(!!anchorRow())`, "true")
		b.evaluate(`scroller=document.getElementById('tab-changes');scroller.dispatchEvent(new WheelEvent('wheel',{deltaY:100}));anchorRow().click();'resume navigation'`)

		b.evaluate(`window.setChangesExplorerSearch('no-matching-file');'filter out current file'`)
		b.waitFor("search can exclude current file", `String(!document.querySelector('[data-explorer-path]') && window.getChangesExplorerSearch()==='no-matching-file')`, "true")
		b.evaluate(`window.setChangesExplorerSearch('');'clear search without scrolling diff'`)
		b.waitFor("clearing search restores current row beyond first page", `String((()=>{var row=document.querySelector('[data-explorer-path="zextra328.txt"]');if(!row || row.getAttribute('aria-current')!=='page')return false;var rect=row.getBoundingClientRect(),host=explorerHost.getBoundingClientRect();return rect.top>=host.top-1 && rect.bottom<=host.bottom+1})())`, "true")
		b.evaluate(`explorerHost.scrollTop=explorerHost.scrollHeight;'scroll final page'`)
		b.waitFor("explorer loads final partial page", `String(document.querySelectorAll('[data-explorer-path]').length===352)`, "true")
		b.evaluate(`var input=document.querySelector('.explorer-search');input.value='extra349';input.dispatchEvent(new Event('input'));'search unloaded file'`)
		b.waitFor("search beyond old limit", `String(document.querySelectorAll('[data-explorer-path]').length===1 && !!document.querySelector('[data-explorer-path="zextra349.txt"]'))`, "true")
		// Refreshes retain previously visited cards. Measure only the jump from
		// index 330 to 351, including any prefetch around the destination.
		b.waitFor("previous file loads settled", `String(!document.querySelector('#diff-viewer .diff-file-slot[aria-busy="true"]'))`, "true")
		if got := b.evaluate(`var loadedCards=()=>Array.from(document.querySelectorAll('#diff-viewer .diff-file-card'),card=>card.id);
			var beforeJump=new Set(loadedCards());
			var destinationID=document.querySelector('#diff-content-split:not(.hidden)')?'diff-file-split-351':'diff-file-351';
			(()=>{
				const target=document.getElementById(destinationID);
				if (!target?.matches('.diff-file-slot[data-diff-lazy-url]:not([aria-busy="true"])')) return target?.className || 'missing';
				document.querySelector('[data-explorer-path="zextra349.txt"]').click();
				return 'clicked';
			})()`); got != "clicked" {
			t.Fatalf("expected unloaded file 351 before navigation, got %q", got)
		}
		b.waitFor("distant file loads", `String(!!document.querySelector('#'+destinationID+'.diff-file-card .diff-line-content') && !document.querySelector('#diff-viewer .diff-file-slot[aria-busy="true"]'))`, "true")
		if got := b.evaluate(`(()=>{
			const added=loadedCards().filter(id=>!beforeJump.has(id));
			return added.length<21 && added.every(id=>Number(id.split('-').pop())>=300) ? 'ok' : JSON.stringify(added);
		})()`); got != "ok" {
			t.Fatalf("unexpected cards loaded by jump to file 351: %s", got)
		}
		for _, mode := range []string{"split", "inline"} {
			b.evaluate(fmt.Sprintf(`switchDiffView(%q,false);window.setChangesExplorerSearch('extra349');var result=document.querySelector('[data-explorer-path="zextra349.txt"]');result.focus();result.dispatchEvent(new KeyboardEvent('keydown',{key:'Enter',bubbles:true}));result.click();'navigate short final file'`, mode))
			b.waitFor(mode+" final file loaded", `String(!!document.querySelector('#diff-content-`+mode+` [id$="-351"] .diff-line-content'))`, "true")
			b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('scroll tracking settled'))))`)
			b.waitFor(mode+" bottom-limited navigation keeps highlight", `String((()=>{var row=document.querySelector('[data-explorer-path="zextra349.txt"]'),scroller=document.getElementById('tab-changes'),card=document.querySelector('#diff-content-`+mode+` [id$="-351"]');return row.getAttribute('aria-current')==='page' && scroller.scrollHeight-scroller.clientHeight-scroller.scrollTop<=1 && card.getBoundingClientRect().top>scroller.getBoundingClientRect().top+parseFloat(document.getElementById('diff-viewer').style.getPropertyValue('--diff-toolbar-height'))})())`, "true")
			if mode == "split" {
				b.evaluate(`window.setChangesExplorerSearch('');'clear sidebar search'`)
			} else {
				b.evaluate(`input.value='';input.dispatchEvent(new Event('input'));'clear explorer search'`)
			}
			b.waitFor(mode+" clearing search reveals the selected result", `String((()=>{
				var row=document.querySelector('[data-explorer-path="zextra349.txt"][aria-current="page"]');
				if(!row || document.querySelectorAll('[data-explorer-path]').length!==352) return false;
				var rect=row.getBoundingClientRect(),host=explorerHost.getBoundingClientRect();
				return rect.top>=host.top-1 && rect.bottom<=host.bottom+1;
			})())`, "true")
			b.evaluate(`document.getElementById('tab-changes').scrollTop-=200;'scroll away from final file'`)
			b.waitFor(mode+" scrolling away resumes tracking", `String(!!document.querySelector('[data-explorer-path][aria-current="page"]') && document.querySelector('[data-explorer-path][aria-current="page"]').dataset.explorerPath!=='zextra349.txt')`, "true")
			b.evaluate(`scroller=document.getElementById('tab-changes');scroller.dispatchEvent(new WheelEvent('wheel',{deltaY:200}));scroller.scrollTop=scroller.scrollHeight;'scroll to bottom without clicking'`)
			b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('scroll settled'))))`)
			b.waitFor(mode+" scrolling to bottom selects the short final file", `String(scroller.scrollHeight-scroller.clientHeight-scroller.scrollTop<=1 && document.querySelector('[data-explorer-path="zextra349.txt"]')?.getAttribute('aria-current')==='page')`, "true")
			b.evaluate(`document.querySelector('[data-explorer-path="zextra348.txt"]').click();scroller.dispatchEvent(new WheelEvent('wheel',{deltaY:20}));window.refreshChangesExplorerPosition();'wheel at bottom without moving the diff'`)
			b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('selection settled'))))`)
			b.waitFor(mode+" explicit selection at bottom takes precedence", `String(document.querySelector('[data-explorer-path="zextra348.txt"]')?.getAttribute('aria-current')==='page')`, "true")
			// Deliver blocked input just before the refresh adjusts scrollTop for a new file above.
			above := *explorerDiff.Load() + fileBlock("inserted.txt")
			explorerDiff.Store(&above)
			blocked := `new WheelEvent('wheel',{deltaY:20})`
			if saved {
				blocked = `new KeyboardEvent('keydown',{key:'PageDown'})`
			}
			b.evaluate(`var captureBeforeInsert=window._captureDiffScroll, bottomBeforeInsert=null;
				window._captureDiffScroll=function(){
					window._captureDiffScroll=captureBeforeInsert;
					bottomBeforeInsert=scroller.scrollTop;
					scroller.dispatchEvent(` + blocked + `);
					return captureBeforeInsert();
				};
				document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'insert above at bottom'`)
			b.waitFor(mode+" refresh adjusts bottom offset", `String(bottomBeforeInsert!==null && scroller.scrollTop>bottomBeforeInsert && document.querySelector('#diff-viewer').dataset.fileCount==='353')`, "true")
			b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('insert settled'))))`)
			if got := b.evaluate(`document.querySelector('[data-explorer-path][aria-current="page"]')?.dataset.explorerPath`); got != "zextra348.txt" {
				t.Fatalf("%s blocked input during refresh changed selection to %q", mode, got)
			}
			if mode == "split" {
				explorerDiff.Store(&largeDiff)
			} else {
				explorerDiff.Store(&renamedDiff)
			}
			b.evaluate(`var oldViewer=document.getElementById('diff-viewer');document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'refresh an unrelated file'`)
			b.waitFor(mode+" viewer replaced", `String(!!document.getElementById('diff-viewer') && oldViewer!==document.getElementById('diff-viewer'))`, "true")
			b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('refresh settled'))))`)
			b.waitFor(mode+" refresh preserves explicit selection", `String(document.querySelector('[data-explorer-path="zextra348.txt"]')?.getAttribute('aria-current')==='page')`, "true")
			original := explorerDiff.Load()
			appended := *original + fileBlock("zextra350.txt")
			explorerDiff.Store(&appended)
			b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'append file below selection'`)
			b.waitFor(mode+" appended file increases scroll range", `String(!!document.querySelector('[data-explorer-path="zextra350.txt"]') && scroller.scrollHeight-scroller.clientHeight-scroller.scrollTop>1)`, "true")
			b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('append settled'))))`)
			if got := b.evaluate(`document.querySelector('[data-explorer-path][aria-current="page"]')?.dataset.explorerPath`); got != "zextra348.txt" {
				t.Fatalf("%s append changed explicit selection to %q", mode, got)
			}
			b.evaluate(`scroller.dispatchEvent(new WheelEvent('wheel',{deltaY:-20}));scroller.scrollTop-=20;'scroll while clicked file remains visible'`)
			b.waitFor(mode+" scrolling clears explicit selection", `String(document.querySelector('[data-explorer-path="zextra348.txt"]')?.getAttribute('aria-current')!=='page')`, "true")
			// Scroll after layout restoration but before the explorer measures the new range.
			b.evaluate(`document.querySelector('[data-explorer-path="zextra348.txt"]').click();'select again'`)
			b.waitFor(mode+" selected before overlapping scroll", `String(document.querySelector('[data-explorer-path="zextra348.txt"]')?.getAttribute('aria-current')==='page' && scroller.scrollHeight-scroller.clientHeight-scroller.scrollTop<=1)`, "true")
			explorerDiff.Store(original)
			// Exercise each input type across the four task/layout combinations.
			inputEvent := `new WheelEvent('wheel',{deltaY:-20})`
			switch {
			case saved && mode == "split":
				inputEvent = `new PointerEvent('pointerdown')`
			case saved:
				inputEvent = `new TouchEvent('touchmove',{touches:[new Touch({identifier:1,target:scroller,clientY:120})]})`
			case mode == "inline":
				inputEvent = `new KeyboardEvent('keydown',{key:'ArrowUp'})`
			}
			b.evaluate(`var movedDuringRefresh=false;
				document.addEventListener('changes-explorer-ready',function onRefresh(){
					if(document.getElementById('diff-viewer')?.dataset.fileCount!=='352') return;
					document.removeEventListener('changes-explorer-ready',onRefresh);
					queueMicrotask(()=>requestAnimationFrame(()=>{
						const before=scroller.scrollTop;
						const input=` + inputEvent + `;
						if (input.type==='touchmove') {
							scroller.dispatchEvent(new TouchEvent('touchstart',{touches:[new Touch({identifier:1,target:scroller,clientY:100})]}));
						}
						scroller.dispatchEvent(input);
						scroller.scrollTop-=20;
						movedDuringRefresh=scroller.scrollTop<before;
					}));
				});
				document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'remove appended file'`)
			b.waitFor(mode+" scrolled during refresh", `String(movedDuringRefresh)`, "true")
			b.evaluateAwait(`new Promise(resolve=>requestAnimationFrame(()=>requestAnimationFrame(()=>resolve('scroll settled'))))`)
			if got := b.evaluate(`document.querySelector('[data-explorer-path][aria-current="page"]')?.dataset.explorerPath || ''`); got == "zextra348.txt" || got == "zextra349.txt" || got == "" {
				t.Fatalf("%s scroll during refresh did not resume tracking: %q", mode, got)
			}
			b.evaluate(`scroller.scrollTop=scroller.scrollHeight;'return to bottom'`)
			b.waitFor(mode+" returning to bottom follows the last file", `String(document.querySelector('[data-explorer-path="zextra349.txt"]')?.getAttribute('aria-current')==='page')`, "true")
		}
		// Reuse identical paths to check that the click belongs only to the original task.
		b.evaluate(`document.querySelector('[data-explorer-path="zextra348.txt"]').click();
			var content=document.getElementById('changes-content'),originalTask=content.dataset.taskId;
			content.dataset.taskId='other-task';window.syncChangesExplorer(true);'change explorer task'`)
		b.waitFor("task change clears explicit selection", `String(document.querySelector('[data-explorer-path="zextra349.txt"]')?.getAttribute('aria-current')==='page')`, "true")
		b.evaluate(`content.dataset.taskId=originalTask;window.syncChangesExplorer(true);'restore task'`)
		b.waitFor("original task follows bottom", `String(document.querySelector('[data-explorer-path="zextra349.txt"]')?.getAttribute('aria-current')==='page')`, "true")
		b.evaluate(`document.querySelector('[data-explorer-path="zextra348.txt"]').click();'select file before removal'`)
		withoutClicked := strings.Replace(renamedDiff, fileBlock("zextra348.txt"), "", 1)
		explorerDiff.Store(&withoutClicked)
		b.evaluate(`document.getElementById('task-detail-content')._taskPageAdapter.updateDiff('');'remove explicitly selected file'`)
		b.waitFor("deleted selection falls back to last file", `String(!document.querySelector('[data-explorer-path="zextra348.txt"]') && document.querySelector('[data-explorer-path="zextra349.txt"]')?.getAttribute('aria-current')==='page')`, "true")
		if got := b.evaluate(`(() => {
            const rects = Element.prototype.getClientRects;
            let measured = 0;
            Element.prototype.getClientRects = function() {
                if (this.id.startsWith('diff-file-')) measured++;
                return rects.call(this);
            };
            try { toggleAllDiffFiles(false); } finally { Element.prototype.getClientRects = rects; }
            switchDiffView('inline',false);
            return measured <= 2 ? 'bounded' : String(measured);
        })()`); got != "bounded" {
			t.Fatalf("collapse all measured %s file cards, expected at most one per layout", got)
		}
		b.waitFor("unvisited files remain collapsed", `String(document.getElementById('diff-file-200').hasAttribute('data-collapsed') && !document.querySelector('#diff-file-200 .diff-line-content'))`, "true")

	})
}
