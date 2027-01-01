package pages

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/layout"
)

type taskDragCoordinates struct {
	phase          string
	startX, startY float64
	dropX, dropY   float64
}

func driveNativeTaskDrags(debugPort int, serverURL string, dragReady <-chan taskDragCoordinates) <-chan error {
	result := make(chan error, 1)
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		type debugTarget struct {
			URL                  string `json:"url"`
			WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
		}
		var target debugTarget
		for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline) && target.WebSocketDebuggerURL == ""; {
			resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", debugPort))
			if err == nil {
				var targets []debugTarget
				decodeErr := json.NewDecoder(resp.Body).Decode(&targets)
				_ = resp.Body.Close()
				if decodeErr == nil {
					for _, candidate := range targets {
						if strings.HasPrefix(candidate.URL, serverURL) && candidate.WebSocketDebuggerURL != "" {
							target = candidate
							break
						}
					}
				}
			}
			if target.WebSocketDebuggerURL == "" {
				time.Sleep(25 * time.Millisecond)
			}
		}
		if target.WebSocketDebuggerURL == "" {
			result <- fmt.Errorf("find Chrome debugging target for %s", serverURL)
			return
		}
		conn, _, err := websocket.Dial(ctx, target.WebSocketDebuggerURL, nil)
		if err != nil {
			result <- err
			return
		}
		defer conn.CloseNow()
		nextID := 0
		dispatch := func(params map[string]any) error {
			nextID++
			payload, err := json.Marshal(map[string]any{"id": nextID, "method": "Input.dispatchMouseEvent", "params": params})
			if err != nil {
				return err
			}
			if err = conn.Write(ctx, websocket.MessageText, payload); err != nil {
				return err
			}
			for {
				_, message, err := conn.Read(ctx)
				if err != nil {
					return err
				}
				var response struct {
					ID    int             `json:"id"`
					Error json.RawMessage `json:"error"`
				}
				if json.Unmarshal(message, &response) != nil || response.ID != nextID {
					continue
				}
				if len(response.Error) > 0 {
					return fmt.Errorf("CDP Input.dispatchMouseEvent: %s", response.Error)
				}
				return nil
			}
		}
		for _, expectedPhase := range []string{"success", "concurrent-old", "concurrent-new", "failure"} {
			var coordinates taskDragCoordinates
			select {
			case coordinates = <-dragReady:
			case <-ctx.Done():
				result <- ctx.Err()
				return
			}
			if coordinates.phase != expectedPhase {
				result <- fmt.Errorf("native drag phase = %q, want %q", coordinates.phase, expectedPhase)
				return
			}
			for _, params := range []map[string]any{
				{"type": "mouseMoved", "x": coordinates.startX, "y": coordinates.startY},
				{"type": "mousePressed", "x": coordinates.startX, "y": coordinates.startY, "button": "left", "buttons": 1, "clickCount": 1},
				{"type": "mouseMoved", "x": coordinates.dropX, "y": coordinates.dropY, "button": "left", "buttons": 1},
				{"type": "mouseReleased", "x": coordinates.dropX, "y": coordinates.dropY, "button": "left", "buttons": 0, "clickCount": 1},
			} {
				if err := dispatch(params); err != nil {
					result <- err
					return
				}
			}
		}
		result <- nil
	}()
	return result
}

func TestBrowserFunctional_TasksDefaultAndPersistedSortsAcrossLiveRefreshAndDragInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmxJS, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatalf("read pinned HTMX fixture: %v", err)
	}

	project := models.Project{ID: "project-tasks-browser", Name: "Tasks Browser"}
	base := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	completedOld := base.Add(10 * time.Minute)
	completedNew := base.Add(30 * time.Minute)
	var mu sync.Mutex
	var requestMu sync.Mutex
	var requestLog []string
	tasks := []models.Task{
		{ID: "backlog-old", ProjectID: project.ID, Title: "Alpha Backlog", Category: models.CategoryBacklog, Status: models.StatusPending, CreatedAt: base, UpdatedAt: base, DisplayOrder: 0},
		{ID: "backlog-new", ProjectID: project.ID, Title: "Zulu Backlog", Category: models.CategoryBacklog, Status: models.StatusPending, CreatedAt: base.Add(20 * time.Minute), UpdatedAt: base.Add(20 * time.Minute), DisplayOrder: 1},
		{ID: "completed-old", ProjectID: project.ID, Title: "Alpha Completed", Category: models.CategoryCompleted, Status: models.StatusCompleted, CreatedAt: base.Add(40 * time.Minute), UpdatedAt: base.Add(40 * time.Minute), CompletedAt: &completedOld, DisplayOrder: 0},
		{ID: "completed-legacy", ProjectID: project.ID, Title: "Mike Legacy Completed", Category: models.CategoryCompleted, Status: models.StatusCompleted, CreatedAt: base.Add(50 * time.Minute), UpdatedAt: base.Add(20 * time.Minute), CompletedAt: nil, DisplayOrder: 1},
		{ID: "completed-new", ProjectID: project.ID, Title: "Zulu Completed", Category: models.CategoryCompleted, Status: models.StatusCompleted, CreatedAt: base, UpdatedAt: base, CompletedAt: &completedNew, DisplayOrder: 2},
		{ID: "active-move", ProjectID: project.ID, Title: "Delta Moved", Category: models.CategoryActive, Status: models.StatusPending, CreatedAt: base.Add(5 * time.Minute), UpdatedAt: base.Add(5 * time.Minute), DisplayOrder: 0},
		{ID: "active-fail", ProjectID: project.ID, Title: "Echo Failed Move", Category: models.CategoryActive, Status: models.StatusPending, CreatedAt: base.Add(6 * time.Minute), UpdatedAt: base.Add(6 * time.Minute), DisplayOrder: 1},
		{ID: "active-concurrent-old", ProjectID: project.ID, Title: "Foxtrot Concurrent Old", Category: models.CategoryActive, Status: models.StatusPending, CreatedAt: base.Add(7 * time.Minute), UpdatedAt: base.Add(7 * time.Minute), DisplayOrder: 2},
		{ID: "active-concurrent-new", ProjectID: project.ID, Title: "Golf Concurrent New", Category: models.CategoryActive, Status: models.StatusPending, CreatedAt: base.Add(8 * time.Minute), UpdatedAt: base.Add(8 * time.Minute), DisplayOrder: 3},
	}
	clock := base.Add(40 * time.Minute)

	sortPreference := func(r *http.Request, name, fallback string) string {
		cookie, err := r.Cookie(name)
		if err != nil || cookie.Value == "" {
			return fallback
		}
		return cookie.Value
	}
	sortedTasks := func(backlogSort, completedSort string) []models.Task {
		mu.Lock()
		defer mu.Unlock()
		out := append([]models.Task(nil), tasks...)
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].Category != out[j].Category {
				return out[i].Category < out[j].Category
			}
			sortBy := ""
			switch out[i].Category {
			case models.CategoryBacklog:
				sortBy = backlogSort
			case models.CategoryCompleted:
				sortBy = completedSort
			}
			switch sortBy {
			case "title_asc":
				return strings.ToLower(out[i].Title) < strings.ToLower(out[j].Title)
			case "created_desc":
				return out[i].CreatedAt.After(out[j].CreatedAt)
			case "completed_desc":
				iTime, jTime := out[i].UpdatedAt, out[j].UpdatedAt
				if out[i].CompletedAt != nil {
					iTime = *out[i].CompletedAt
				}
				if out[j].CompletedAt != nil {
					jTime = *out[j].CompletedAt
				}
				return iTime.After(jTime)
			default:
				return out[i].DisplayOrder < out[j].DisplayOrder
			}
		})
		return out
	}
	renderBoardWithSorts := func(backlogSort, completedSort string) string {
		var out bytes.Buffer
		if err := components.KanbanBoard(sortedTasks(backlogSort, completedSort), project.ID, backlogSort, completedSort, nil, nil).Render(context.Background(), &out); err != nil {
			t.Fatalf("render task board: %v", err)
		}
		return out.String()
	}
	renderBoard := func(r *http.Request) string {
		backlogSort := sortPreference(r, "backlog_sort", "created_desc")
		completedSort := sortPreference(r, "completed_sort", "completed_desc")
		return renderBoardWithSorts(backlogSort, completedSort)
	}

	runner := `<script>
window.addEventListener('DOMContentLoaded', function() {
  function report(status, message) { return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method:'POST'}); }
  function fail(message) { throw new Error(message); }
  window.__taskMoveAlerts = [];
  window.alert = function(message) { window.__taskMoveAlerts.push(String(message)); };
  function waitFor(check, label) {
    var started = performance.now();
    return new Promise(function(resolve, reject) {
      function poll() {
        try { if (check()) return resolve(); } catch (error) { return reject(error); }
        if (performance.now() - started > 6000) return reject(new Error('timed out waiting for ' + label));
        setTimeout(poll, 10);
      }
      poll();
    });
  }
  function zone(category) { return document.querySelector('.category-drop-zone[data-category="' + category + '"]:not([data-drop-type="status"])'); }
  function ids(category) { return Array.from(zone(category).querySelectorAll(':scope > [data-task-id]')).map(function(card) { return card.dataset.taskId; }); }
  function taskState(id) {
    var card = document.getElementById('task-' + id);
    var icon = card && card.querySelector('[data-task-state-icon]');
    return icon && icon.dataset.taskState;
  }
  function assertStateIconBeforeTitle(id, expected) {
    var card = document.getElementById('task-' + id);
    var icon = card && card.querySelector('[data-task-state-icon]');
    var title = card && card.querySelector('[data-task-title]');
    if (!icon || !title || icon.nextElementSibling !== title) fail(id + ' state icon is not immediately before title');
    if (icon.dataset.taskState !== expected) fail(id + ': expected state ' + expected + ', got ' + icon.dataset.taskState);
    if (!icon.getAttribute('aria-label') || icon.getAttribute('role') !== 'img') fail(id + ' state icon is not accessible');
  }
  function assertOrder(category, expected, label) {
    var actual = ids(category);
    if (actual.join(',') !== expected.join(',')) fail(label + ': expected ' + expected.join(',') + ', got ' + actual.join(','));
  }
  function activeSort(category, key) {
    var link = document.querySelector('button[hx-post*="/tasks/' + category + '/sort"][hx-post*="sort=' + key + '"]');
    return link && link.getAttribute('aria-pressed') === 'true';
  }
  function clickSort(category, key) {
    htmx.process(document.getElementById('kanban-board'));
    var link = document.querySelector('button[hx-post*="/tasks/' + category + '/sort"][hx-post*="sort=' + key + '"]');
    if (!link) fail('missing ' + category + ' ' + key + ' sort control');
    link.click();
    return waitFor(function() { return activeSort(category, key); }, category + ' ' + key + ' sort');
  }
  window.addEventListener('error', function(event) { report('fail', String(event.error && event.error.stack || event.message)); });
  (async function() {
    await waitFor(function() { return window.htmx && document.getElementById('task-active-move'); }, 'Tasks hydration');
    htmx.process(document.body);
    assertOrder('backlog', ['backlog-new', 'backlog-old'], 'default Backlog creation order');
    assertOrder('completed', ['completed-new', 'completed-legacy', 'completed-old'], 'default Completed completion order');
    assertStateIconBeforeTitle('backlog-old', 'pending');
    assertStateIconBeforeTitle('active-move', 'queued');
    assertStateIconBeforeTitle('completed-old', 'completed');
    assertStateIconBeforeTitle('completed-new', 'completed');
    if (!activeSort('backlog', 'created_desc')) fail('Backlog default sort control is not active');
    if (!activeSort('completed', 'completed_desc')) fail('Completed default sort control is not active');

    await fetch('/browser-add?phase=default', {method:'POST'});
    window.dispatchEvent(new CustomEvent('sse-task-event', {detail:{type:'task_updated', project_id:'project-tasks-browser'}}));
    await waitFor(function() { return document.getElementById('task-backlog-live') && ids('backlog')[0] === 'backlog-live' && taskState('backlog-old') === 'failed' && taskState('completed-old') === 'merged' && taskState('completed-new') === 'goal-met'; }, 'default live refresh and state icon morph');
    assertOrder('backlog', ['backlog-live', 'backlog-new', 'backlog-old'], 'live Backlog creation order');
    assertOrder('completed', ['completed-live', 'completed-new', 'completed-legacy', 'completed-old'], 'live Completed completion order');
    assertStateIconBeforeTitle('backlog-old', 'failed');
    assertStateIconBeforeTitle('completed-old', 'merged');
    assertStateIconBeforeTitle('completed-new', 'goal-met');

	    function cardIn(category, id) { var target = zone(category); return !!(target && target.contains(document.getElementById('task-' + id))); }
	    var currentMovePhase = '';
		    var rollbackOrderingInjected = false;
		    var rollbackAuthoritativeSwapped = false;
		    var postMoveStaleProtected = false;
		    var postMoveStaleDiagnostic = '';
		    var successReconciliationAuthoritative = false;
		    var successReconciliationDiagnostic = '';
			    var delayedSuccessReconciliation = null;
			    var concurrentReconciliations = [];
			    var originalKanbanAjax = htmx.ajax.bind(htmx);
			    htmx.ajax = function(method, path, options) {
			      if (currentMovePhase === 'concurrent' && String(path).indexOf('refresh_source=move') >= 0) {
			        var xhr = {status:200, getResponseHeader:function() { return null; }};
			        document.dispatchEvent(new CustomEvent('htmx:beforeRequest', {detail:{elt:options.source, target:document.getElementById('kanban-board'), xhr:xhr, requestConfig:{path:String(path)}}}));
			        concurrentReconciliations.push({source:options.source, xhr:xhr, path:String(path)});
			        window.__concurrentReconciliationStarts++;
			        return Promise.resolve();
			      }
			      if (currentMovePhase === 'success' && !delayedSuccessReconciliation && String(path).indexOf('refresh_source=move') >= 0) {
			        fetch('/release-post-move-stale', {method:'POST'});
		        return new Promise(function(resolve, reject) {
		          delayedSuccessReconciliation = function() { originalKanbanAjax(method, path, options).then(resolve, reject); };
		        });
		      }
		      return originalKanbanAjax(method, path, options);
		    };
		    document.addEventListener('htmx:beforeSwap', function(event) {
		      var detail = event.detail || {}, requestConfig = detail.requestConfig || {};
		      if (currentMovePhase === 'success' && requestConfig.path.indexOf('refresh_source=move') >= 0) {
		        var authoritativeResponse = new DOMParser().parseFromString(detail.serverResponse || '', 'text/html');
		        var authoritativeCard = authoritativeResponse.getElementById('task-active-move');
		        var authoritativeZone = authoritativeCard && authoritativeCard.closest('.category-drop-zone[data-category="completed"]');
		        var authoritativeIDs = authoritativeZone && Array.from(authoritativeZone.querySelectorAll(':scope > [data-task-id]')).map(function(card) { return card.getAttribute('data-task-id'); });
		        successReconciliationAuthoritative = !!(authoritativeCard && authoritativeIDs && authoritativeIDs[0] === 'active-move' && !authoritativeCard.hasAttribute('data-kanban-move-generation'));
		        successReconciliationDiagnostic = 'order=' + (authoritativeIDs && authoritativeIDs.join(',')) + ', generation=' + (authoritativeCard && authoritativeCard.getAttribute('data-kanban-move-generation'));
		      }
		      if (requestConfig.path !== '/post-move-stale-board') return;
		      var response = new DOMParser().parseFromString(detail.serverResponse || '', 'text/html');
		      var responseCard = response.getElementById('task-active-move');
		      var responseZone = responseCard && responseCard.closest('.category-drop-zone[data-category="completed"]');
		      postMoveStaleProtected = !!responseZone;
		      postMoveStaleDiagnostic = 'card=' + !!responseCard + ', category=' + (responseCard && responseCard.getAttribute('data-task-category')) + ', generation=' + (responseCard && responseCard.getAttribute('data-kanban-move-generation')) + ', parent=' + (responseCard && responseCard.parentElement && responseCard.parentElement.outerHTML.slice(0, 200));
		      if (delayedSuccessReconciliation) {
		        var launchReconciliation = delayedSuccessReconciliation;
		        delayedSuccessReconciliation = null;
		        requestAnimationFrame(function() { requestAnimationFrame(launchReconciliation); });
		      }
		    });
		    document.body.addEventListener('htmx:afterSwap', function(event) {
		      var detail = event.detail || {}, requestConfig = detail.requestConfig || {};
		      if (currentMovePhase === 'failure' && requestConfig.path.indexOf('refresh_source=move') >= 0) rollbackAuthoritativeSwapped = true;
		    });
	    document.body.addEventListener('htmx:afterRequest', function(event) {
	      var detail = event.detail || {}, requestConfig = detail.requestConfig || {};
	      if (requestConfig.path !== '/failed-newer-refresh') return;
	      var source = document.createElement('span');
	      document.body.appendChild(source);
	      htmx.ajax('GET', '/aborted-newer-refresh', {source:source, target:'#kanban-board', swap:'outerHTML'});
	    });
		    document.body.addEventListener('htmx:beforeRequest', function(event) {
		      var detail = event.detail || {}, requestConfig = detail.requestConfig || {};
		      if (requestConfig.path === '/aborted-newer-refresh') {
		        setTimeout(function() { if (detail.xhr) detail.xhr.abort(); }, 10);
	        return;
	      }
	      if (currentMovePhase !== 'failure' || rollbackOrderingInjected || requestConfig.path.indexOf('refresh_source=move') < 0) return;
	      rollbackOrderingInjected = true;
	      setTimeout(function() {
	        var source = document.createElement('span');
	        document.body.appendChild(source);
	        htmx.ajax('GET', '/failed-newer-refresh', {source:source, target:'#kanban-board', swap:'outerHTML'});
	      }, 0);
	    });
	    async function nativeMove(id, phase, expectSuccess) {
	      currentMovePhase = phase;
	      var card = document.getElementById('task-' + id), completedZone = zone('completed');
	      var cardRect = card.getBoundingClientRect(), zoneRect = completedZone.getBoundingClientRect();
	      var startX = cardRect.left + 10, startY = cardRect.top + 10;
	      var dropX = zoneRect.left + zoneRect.width / 2, dropY = zoneRect.top + 10;
	      var released = false, observing = true, sourceFlash = false, sampledFrames = 0;
	      function sample() {
	        if (!released) return requestAnimationFrame(sample);
	        sampledFrames++;
	        if (expectSuccess && !cardIn('completed', id)) sourceFlash = true;
	        if (observing) requestAnimationFrame(sample);
	      }
		      document.addEventListener('pointerup', function onPointerUp() {
		        document.removeEventListener('pointerup', onPointerUp, true);
		        released = true;
		        requestAnimationFrame(sample);
		        if (expectSuccess) {
		          var staleSource = document.createElement('span');
		          document.body.appendChild(staleSource);
		          htmx.ajax('GET', '/post-move-stale-board', {source:staleSource, target:'#kanban-board', swap:'outerHTML'});
		        }
		        window.dispatchEvent(new CustomEvent('sse-task-event', {detail:{type:'task_updated', project_id:'project-tasks-browser'}}));
		      }, true);
		      await fetch('/browser-drag-ready?phase=' + phase + '&start_x=' + startX + '&start_y=' + startY + '&drop_x=' + dropX + '&drop_y=' + dropY, {method:'POST'});
	      await waitFor(function() { return released; }, phase + ' native pointer release');
	      if (expectSuccess) {
	        await waitFor(function() { var moved = document.getElementById('task-' + id); return cardIn('completed', id) && moved && !moved.hasAttribute('data-kanban-move-generation') && !(window.hasPendingKanbanMoves && window.hasPendingKanbanMoves()); }, phase + ' authoritative success');
		        observing = false;
		        if (!postMoveStaleProtected) fail('post-move pre-commit stale board response was not protected before paint: ' + postMoveStaleDiagnostic);
		        if (!successReconciliationAuthoritative) fail('matching reconciliation did not preserve authoritative ordering and attributes: ' + successReconciliationDiagnostic);
		        if (sourceFlash) fail(phase + ' flashed back into its source column during successful reconciliation');
		      } else {
	        await waitFor(function() { var moved = document.getElementById('task-' + id); return rollbackAuthoritativeSwapped && moved && moved.closest('.task-drop-zone[data-category="active"][data-status="pending"]') && !(window.hasPendingKanbanMoves && window.hasPendingKanbanMoves()); }, phase + ' authoritative rollback');
	        observing = false;
	        if (!rollbackOrderingInjected) fail('failed move did not exercise newer failed and aborted refresh ordering');
	      }
	      if (sampledFrames < 2) fail(phase + ' did not observe intermediate reconciliation frames');
	      currentMovePhase = '';
	    }

		    async function commitConcurrentReconciliation(record, responseHTML) {
		      var board = document.getElementById('kanban-board');
		      var beforeSwapDetail = {elt:record.source, target:board, xhr:record.xhr, requestConfig:{path:record.path}, serverResponse:responseHTML, shouldSwap:true};
		      document.dispatchEvent(new CustomEvent('htmx:beforeSwap', {detail:beforeSwapDetail}));
		      if (beforeSwapDetail.shouldSwap !== false) {
		        board.outerHTML = beforeSwapDetail.serverResponse;
		        document.dispatchEvent(new CustomEvent('htmx:afterSwap', {detail:{elt:record.source, target:document.getElementById('kanban-board'), xhr:record.xhr, requestConfig:{path:record.path}}}));
		      }
		      document.dispatchEvent(new CustomEvent('htmx:afterRequest', {detail:{elt:record.source, target:document.getElementById('kanban-board'), xhr:record.xhr, requestConfig:{path:record.path}, successful:true}}));
		    }

		    async function releaseConcurrentNativeMove(id, phase, expectedReconciliationCount) {
		      currentMovePhase = 'concurrent';
		      var card = document.getElementById('task-' + id), completedZone = zone('completed');
		      var cardRect = card.getBoundingClientRect(), zoneRect = completedZone.getBoundingClientRect();
		      var released = false;
		      document.addEventListener('pointerup', function onPointerUp() {
		        document.removeEventListener('pointerup', onPointerUp, true);
		        released = true;
		      }, true);
		      await fetch('/browser-drag-ready?phase=' + phase + '&start_x=' + (cardRect.left + 10) + '&start_y=' + (cardRect.top + 10) + '&drop_x=' + (zoneRect.left + zoneRect.width / 2) + '&drop_y=' + (zoneRect.top + 10), {method:'POST'});
		      await waitFor(function() { return released; }, phase + ' native pointer release');
		      await waitFor(function() { return window.__concurrentReconciliationStarts >= expectedReconciliationCount; }, phase + ' reconciliation start');
		    }

		    htmx.ajax('GET', '/stale-board', {target:'#kanban-board', swap:'outerHTML'});
		    await nativeMove('active-move', 'success', true);
		    assertOrder('completed', ['active-move', 'completed-live', 'completed-new', 'completed-legacy', 'completed-old'], 'dragged task completion order');
		    window.__concurrentReconciliationStarts = 0;
		    await releaseConcurrentNativeMove('active-concurrent-old', 'concurrent-old', 1);
		    await releaseConcurrentNativeMove('active-concurrent-new', 'concurrent-new', 2);
		    var concurrentAuthoritativeHTML = await fetch('/concurrent-authoritative-board').then(function(response) { return response.text(); });
		    await commitConcurrentReconciliation(concurrentReconciliations[1], concurrentAuthoritativeHTML);
		    await commitConcurrentReconciliation(concurrentReconciliations[0], concurrentAuthoritativeHTML);
		    await waitFor(function() { return !(window.hasPendingKanbanMoves && window.hasPendingKanbanMoves()); }, 'reverse-order concurrent reconciliations');
		    var concurrentOld = document.getElementById('task-active-concurrent-old');
		    var concurrentNew = document.getElementById('task-active-concurrent-new');
		    var concurrentCompleted = ids('completed');
		    if (concurrentCompleted[0] !== 'active-concurrent-new' || concurrentCompleted[1] !== 'active-concurrent-old') fail('reverse-order reconciliations lost authoritative ordering: ' + concurrentCompleted.join(','));
		    if (!concurrentOld || !concurrentNew || concurrentOld.getAttribute('data-task-category') !== 'completed' || concurrentNew.getAttribute('data-task-category') !== 'completed') fail('reverse-order reconciliations lost authoritative category state');
		    if (concurrentOld.hasAttribute('data-kanban-move-generation') || concurrentNew.hasAttribute('data-kanban-move-generation')) fail('reverse-order reconciliations retained optimistic markers');
		    currentMovePhase = '';
		    await nativeMove('active-fail', 'failure', false);
		    if (!window.__taskMoveAlerts || window.__taskMoveAlerts.indexOf('move rejected') < 0) fail('failed move did not preserve existing error feedback');
    await clickSort('backlog', 'title_asc');
    await clickSort('completed', 'title_asc');
    assertOrder('backlog', ['backlog-old', 'backlog-live', 'backlog-new'], 'explicit Backlog title order');
	    assertOrder('completed', ['completed-old', 'active-move', 'active-concurrent-old', 'active-concurrent-new', 'completed-legacy', 'completed-live', 'completed-new'], 'explicit Completed title order');
    await fetch('/browser-add?phase=persisted', {method:'POST'});
    window.dispatchEvent(new CustomEvent('sse-task-event', {detail:{type:'task_updated', project_id:'project-tasks-browser'}}));
    await waitFor(function() { return document.getElementById('task-backlog-persisted'); }, 'persisted live refresh');
    assertOrder('backlog', ['backlog-old', 'backlog-live', 'backlog-persisted', 'backlog-new'], 'persisted Backlog title order');
	    assertOrder('completed', ['completed-old', 'active-move', 'active-concurrent-old', 'active-concurrent-new', 'completed-legacy', 'completed-live', 'completed-persisted', 'completed-new'], 'persisted Completed title order');
	    if (!activeSort('backlog', 'title_asc') || !activeSort('completed', 'title_asc')) fail('explicit sorts were not preserved after live refresh');
    await report('pass', '');
  })().catch(function(error) { report('fail', String(error && error.stack || error)); });
});
</script>`

	browserResult := make(chan string, 8)
	dragReady := make(chan taskDragCoordinates, 2)
	postMoveStaleCaptured := make(chan struct{}, 1)
	releasePostMoveStale := make(chan struct{})
	moveRefreshes := 0
	newerRefreshStarted := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		requestMu.Lock()
		requestLog = append(requestLog, r.Method+" "+r.URL.RequestURI()+" HX="+r.Header.Get("HX-Request"))
		requestMu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch {
		case r.URL.Path == "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmxJS)
		case r.URL.Path == "/tasks" && r.Method == http.MethodGet:
			if r.Header.Get("HX-Request") == "true" {
				if r.URL.Query().Get("refresh_source") == "move" {
					requestMu.Lock()
					moveRefreshes++
					refreshNumber := moveRefreshes
					requestMu.Unlock()
					if refreshNumber == 2 {
						for range 2 {
							select {
							case <-newerRefreshStarted:
							case <-time.After(time.Second):
							}
						}
					}
				}
				_, _ = w.Write([]byte(renderBoard(r)))
				return
			}
			backlogSort := sortPreference(r, "backlog_sort", "created_desc")
			completedSort := sortPreference(r, "completed_sort", "completed_desc")
			var out bytes.Buffer
			if err := Tasks([]models.Project{project}, &project, sortedTasks(backlogSort, completedSort), nil, nil, backlogSort, completedSort).Render(context.Background(), &out); err != nil {
				t.Fatalf("render Tasks page: %v", err)
			}
			page := strings.Replace(out.String(), static.URL("vendor/htmx.min.js"), "/htmx-2.0.11.min.js", 1)
			page = strings.Replace(page, "</head>", runner+"</head>", 1)
			_, _ = w.Write([]byte(page))
		case strings.HasPrefix(r.URL.Path, "/tasks/") && strings.HasSuffix(r.URL.Path, "/sort") && r.Method == http.MethodPost:
			category := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/tasks/"), "/sort")
			sortBy := r.URL.Query().Get("sort")
			http.SetCookie(w, &http.Cookie{Name: category + "_sort", Value: sortBy, Path: "/"})
			backlogSort := sortPreference(r, "backlog_sort", "created_desc")
			completedSort := sortPreference(r, "completed_sort", "completed_desc")
			if category == "backlog" {
				backlogSort = sortBy
			} else {
				completedSort = sortBy
			}
			_, _ = w.Write([]byte(renderBoardWithSorts(backlogSort, completedSort)))
		case r.URL.Path == "/stale-board" && r.Method == http.MethodGet:
			stale := renderBoard(r)
			time.Sleep(250 * time.Millisecond)
			_, _ = w.Write([]byte(stale))
		case r.URL.Path == "/post-move-stale-board" && r.Method == http.MethodGet:
			stale := renderBoard(r)
			postMoveStaleCaptured <- struct{}{}
			<-releasePostMoveStale
			_, _ = w.Write([]byte(stale))
		case r.URL.Path == "/release-post-move-stale" && r.Method == http.MethodPost:
			close(releasePostMoveStale)
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/concurrent-authoritative-board" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(renderBoard(r)))
		case r.URL.Path == "/browser-drag-ready" && r.Method == http.MethodPost:
			parse := func(key string) float64 {
				value, _ := strconv.ParseFloat(r.URL.Query().Get(key), 64)
				return value
			}
			dragReady <- taskDragCoordinates{phase: r.URL.Query().Get("phase"), startX: parse("start_x"), startY: parse("start_y"), dropX: parse("drop_x"), dropY: parse("drop_y")}
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/tasks/active-move/category" && r.Method == http.MethodPatch:
			select {
			case <-postMoveStaleCaptured:
			case <-time.After(time.Second):
				t.Fatal("post-move stale board was not captured before persistence")
			}
			time.Sleep(100 * time.Millisecond)
			mu.Lock()
			clock = clock.Add(time.Minute)
			for i := range tasks {
				if tasks[i].ID == "active-move" {
					tasks[i].Category = models.CategoryCompleted
					tasks[i].CompletedAt = new(time.Time)
					*tasks[i].CompletedAt = clock
					tasks[i].UpdatedAt = clock
				}
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case (r.URL.Path == "/tasks/active-concurrent-old/category" || r.URL.Path == "/tasks/active-concurrent-new/category") && r.Method == http.MethodPatch:
			taskID := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/tasks/"), "/category")
			mu.Lock()
			clock = clock.Add(time.Minute)
			for i := range tasks {
				if tasks[i].ID == taskID {
					tasks[i].Category = models.CategoryCompleted
					tasks[i].CompletedAt = new(time.Time)
					*tasks[i].CompletedAt = clock
					tasks[i].UpdatedAt = clock
				}
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/tasks/active-fail/category" && r.Method == http.MethodPatch:
			time.Sleep(250 * time.Millisecond)
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte("move rejected"))
		case r.URL.Path == "/failed-newer-refresh" && r.Method == http.MethodGet:
			newerRefreshStarted <- struct{}{}
			time.Sleep(50 * time.Millisecond)
			w.WriteHeader(http.StatusInternalServerError)
		case r.URL.Path == "/aborted-newer-refresh" && r.Method == http.MethodGet:
			newerRefreshStarted <- struct{}{}
			<-r.Context().Done()
		case r.URL.Path == "/browser-add" && r.Method == http.MethodPost:
			mu.Lock()
			clock = clock.Add(time.Minute)
			created := clock
			if r.URL.Query().Get("phase") == "default" {
				for i := range tasks {
					switch tasks[i].ID {
					case "backlog-old":
						tasks[i].Status = models.StatusFailed
					case "completed-old":
						tasks[i].MergeStatus = models.MergeStatusMerged
						tasks[i].GoalMet = true
					case "completed-new":
						tasks[i].GoalMet = true
					}
				}
				tasks = append(tasks,
					models.Task{ID: "backlog-live", ProjectID: project.ID, Title: "Omega Backlog", Category: models.CategoryBacklog, Status: models.StatusPending, CreatedAt: created, UpdatedAt: created, DisplayOrder: 2},
					models.Task{ID: "completed-live", ProjectID: project.ID, Title: "Omega Completed", Category: models.CategoryCompleted, Status: models.StatusCompleted, CreatedAt: base, UpdatedAt: created, CompletedAt: &created, DisplayOrder: 3},
				)
			} else {
				tasks = append(tasks,
					models.Task{ID: "backlog-persisted", ProjectID: project.ID, Title: "Yankee Backlog", Category: models.CategoryBacklog, Status: models.StatusPending, CreatedAt: created, UpdatedAt: created, DisplayOrder: 3},
					models.Task{ID: "completed-persisted", ProjectID: project.ID, Title: "Yankee Completed", Category: models.CategoryCompleted, Status: models.StatusCompleted, CreatedAt: base, UpdatedAt: created, CompletedAt: &created, DisplayOrder: 5},
				)
			}
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/browser-result":
			browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	debugListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve Chrome debugging port: %v", err)
	}
	debugPort := debugListener.Addr().(*net.TCPAddr).Port
	_ = debugListener.Close()

	stderrPath := filepath.Join(t.TempDir(), "tasks-browser.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer",
		"--disable-dev-shm-usage", "--disable-background-networking", "--disable-background-timer-throttling",
		"--no-first-run", "--no-default-browser-check", "--window-size=1280,900", fmt.Sprintf("--remote-debugging-port=%d", debugPort),
		server.URL+"/tasks?project_id="+project.ID,
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome: %v", err)
	}
	inputErr := driveNativeTaskDrags(debugPort, server.URL, dragReady)
	var outcome string
	select {
	case outcome = <-browserResult:
	case err := <-inputErr:
		if err != nil {
			outcome = "fail:native Chromium input: " + err.Error()
		} else {
			select {
			case outcome = <-browserResult:
			case <-time.After(10 * time.Second):
				outcome = "fail:timed out after native Chromium input"
			}
		}
	case <-time.After(20 * time.Second):
		outcome = "fail:timed out waiting for browser result"
	}
	stopBrowserProcess(cmd)
	requestMu.Lock()
	requests := strings.Join(requestLog, "\n")
	requestMu.Unlock()
	if !strings.HasPrefix(outcome, "pass:") {
		stderr, _ := os.ReadFile(stderrPath)
		t.Fatalf("Tasks browser regression failed: %s\nRequests:\n%s\nChrome:\n%s", outcome, requests, strings.TrimSpace(string(stderr)))
	}
	if !strings.Contains(requests, "GET /post-move-stale-board") {
		t.Fatalf("Tasks browser regression did not start the post-move pre-commit stale board request; requests:\n%s", requests)
	}
	if !strings.Contains(requests, "POST /browser-drag-ready?phase=concurrent-old") || !strings.Contains(requests, "POST /browser-drag-ready?phase=concurrent-new") || !strings.Contains(requests, "GET /concurrent-authoritative-board") {
		t.Fatalf("Tasks browser regression did not exercise native concurrent moves and reverse reconciliation; requests:\n%s", requests)
	}
	if !strings.Contains(requests, "GET /failed-newer-refresh") || !strings.Contains(requests, "GET /aborted-newer-refresh") {
		t.Fatalf("Tasks browser regression did not start newer failed and aborted refreshes; requests:\n%s", requests)
	}
}

func TestBrowserFunctional_BacklogExecuteAllSubmitsWithoutConfirmationInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmxJS, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatalf("read pinned HTMX fixture: %v", err)
	}

	project := models.Project{ID: "project-backlog-execute-browser", Name: "Backlog Execute Browser"}
	var stateMu sync.Mutex
	var requestMu sync.Mutex
	var requestLog []string
	tasks := []models.Task{
		{ID: "bulk-pending", ProjectID: project.ID, Title: "Pending bulk task", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 3},
		{ID: "bulk-failed", ProjectID: project.ID, Title: "Failed bulk task", Category: models.CategoryBacklog, Status: models.StatusFailed, Priority: 2},
	}
	boardTasks := func() []models.Task {
		stateMu.Lock()
		defer stateMu.Unlock()
		return append([]models.Task(nil), tasks...)
	}
	renderBoard := func() []byte {
		var out bytes.Buffer
		if err := components.KanbanBoard(boardTasks(), project.ID, "created_desc", "completed_desc", nil, nil).Render(context.Background(), &out); err != nil {
			t.Fatalf("render kanban board: %v", err)
		}
		return out.Bytes()
	}
	runner := `<script>
window.addEventListener('DOMContentLoaded', function() {
  var confirmationCalls = [];
  window.confirm = function(message) { confirmationCalls.push(String(message)); return true; };
  function report(status, message) { return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method:'POST'}); }
  function fail(message) { throw new Error(message); }
  function waitFor(check, label) {
    var started = performance.now();
    return new Promise(function(resolve, reject) {
      function poll() {
        try { if (check()) return resolve(); } catch (error) { return reject(error); }
        if (performance.now() - started > 6000) return reject(new Error('timed out waiting for ' + label));
        setTimeout(poll, 10);
      }
      poll();
    });
  }
  window.addEventListener('error', function(event) { report('fail', String(event.error && event.error.stack || event.message)); });
  (async function() {
    await waitFor(function() { return window.htmx && document.getElementById('kanban-board'); }, 'Tasks board');
    htmx.process(document.body);
    var backlog = document.querySelector('[data-kanban-menu-key="column-backlog"]');
    var trigger = backlog && backlog.querySelector('[data-kanban-menu-trigger]');
    if (!backlog || !trigger) fail('Backlog menu trigger is missing');
    trigger.click();
    await waitFor(function() { return backlog.getAttribute('data-kanban-menu-open') === 'true'; }, 'Backlog menu to open');

    var menu = backlog.querySelector('[data-kanban-menu-content]');
    var activate = Array.from(menu.querySelectorAll('button')).find(function(button) { return button.textContent.trim().indexOf('Activate All') === 0; });
    if (activate) fail('Backlog menu still contains Activate All');
    var execute = menu.querySelector('[data-kanban-action="run"]');
    if (!execute) fail('Backlog menu is missing Run');
    const fetchRun = window.fetch;
    window.fetch = async function(url, options) {
      const response = await fetchRun(url, options);
      if (String(url).includes('/run?')) {
        window.dispatchEvent(new CustomEvent('sse-task-event', {detail: {type: 'task_board_updated', project_id: document.getElementById('tasks-page').dataset.projectId}}));
      }
      return response;
    };
    execute.click();
    await waitFor(function() {
      var pending = document.getElementById('task-bulk-pending');
      var failed = document.getElementById('task-bulk-failed');
      return pending && failed && pending.closest('.category-drop-zone[data-category="active"]') && failed.closest('.category-drop-zone[data-category="active"]') && !document.querySelector('.category-drop-zone[data-category="backlog"] #task-bulk-pending');
    }, 'authoritative board refresh');
    await new Promise(resolve => setTimeout(resolve, 200));
    if (confirmationCalls.length !== 0) fail('Execute All opened a confirmation dialog');
    await report('pass', '');
  })().catch(function(error) { report('fail', String(error && error.stack || error)); });
});
</script>`

	browserResult := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		requestMu.Lock()
		requestLog = append(requestLog, r.Method+" "+r.URL.RequestURI()+" HX="+r.Header.Get("HX-Request"))
		requestMu.Unlock()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch {
		case r.URL.Path == "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmxJS)
		case r.URL.Path == "/tasks" && r.Method == http.MethodGet:
			if r.Header.Get("HX-Request") == "true" {
				_, _ = w.Write(renderBoard())
				return
			}
			var out bytes.Buffer
			if err := Tasks([]models.Project{project}, &project, boardTasks(), nil, nil, "created_desc", "completed_desc").Render(context.Background(), &out); err != nil {
				t.Fatalf("render Tasks page: %v", err)
			}
			page := strings.Replace(out.String(), static.URL("vendor/htmx.min.js"), "/htmx-2.0.11.min.js", 1)
			page = strings.Replace(page, "</head>", runner+"</head>", 1)
			_, _ = w.Write([]byte(page))
		case strings.HasSuffix(r.URL.Path, "/run") && r.Method == http.MethodPost:
			if r.URL.Query().Get("project_id") != project.ID {
				http.Error(w, "unexpected project", http.StatusBadRequest)
				return
			}
			stateMu.Lock()
			for i := range tasks {
				if r.URL.Path == "/tasks/"+tasks[i].ID+"/run" && tasks[i].ProjectID == project.ID && tasks[i].Category == models.CategoryBacklog && (tasks[i].Status == models.StatusPending || tasks[i].Status == models.StatusFailed || tasks[i].Status == models.StatusCancelled) {
					tasks[i].Category = models.CategoryActive
					tasks[i].Status = models.StatusPending
				}
			}
			stateMu.Unlock()
			_, _ = w.Write(renderBoard())
		case r.URL.Path == "/browser-result":
			browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stderrPath := filepath.Join(t.TempDir(), "backlog-execute-browser.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer",
		"--disable-dev-shm-usage", "--disable-background-networking", "--disable-background-timer-throttling",
		"--no-first-run", "--no-default-browser-check", "--window-size=1280,900",

		server.URL+"/tasks?project_id="+project.ID,
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome: %v", err)
	}
	var outcome string
	select {
	case outcome = <-browserResult:
	case <-time.After(20 * time.Second):
		outcome = "fail: timed out waiting for browser result"
	}
	stopBrowserProcess(cmd)
	if !strings.HasPrefix(outcome, "pass:") {
		stderr, _ := os.ReadFile(stderrPath)
		requestMu.Lock()
		requests := strings.Join(requestLog, "\n")
		requestMu.Unlock()
		t.Fatalf("Backlog Execute All browser regression failed: %s\nRequests:\n%s\nChrome:\n%s", outcome, requests, strings.TrimSpace(string(stderr)))
	}
	requestMu.Lock()
	defer requestMu.Unlock()
	var executeRequests []string
	downloads := 0
	for _, request := range requestLog {
		if strings.HasPrefix(request, "GET /tasks?") && strings.HasSuffix(request, " HX=true") {
			downloads++
		}
		if strings.Contains(request, "/run?project_id=") {
			executeRequests = append(executeRequests, request)
		}
	}
	if downloads != 1 {
		t.Fatalf("expected one coalesced board refresh, got %d: %v", downloads, requestLog)
	}
	if len(executeRequests) != 2 {
		t.Fatalf("expected two Run requests, got %d: %v", len(executeRequests), executeRequests)
	}
	if !strings.HasPrefix(executeRequests[0], "POST /tasks/bulk-pending/run?project_id="+project.ID+" ") {
		t.Fatalf("bulk Execute All request lost project scoping: %s", executeRequests[0])
	}
}

func TestBrowserFunctional_CapacityQueuedAutomationAndTerminalTasksAreVisibleInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmxJS, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatalf("read pinned HTMX fixture: %v", err)
	}

	project := models.Project{ID: "project-automation-capacity-browser", Name: "Automation Capacity Browser"}
	completedAt := time.Now().UTC()
	var stateMu sync.Mutex
	stage := 0
	liveEvents := make(chan string, 8)
	boardTasks := func() []models.Task {
		stateMu.Lock()
		defer stateMu.Unlock()
		tasks := []models.Task{
			{ID: "automation-future", ProjectID: project.ID, Title: "Future Automation", Category: models.CategoryScheduled, Status: models.StatusPending, CreatedVia: "automation:auto:future"},
			{ID: "ordinary-scheduled", ProjectID: project.ID, Title: "Ordinary Scheduled", Category: models.CategoryScheduled, Status: models.StatusPending},
			{ID: "terminal-cancelled", ProjectID: project.ID, Title: "Cancelled Automation", Category: models.CategoryBacklog, Status: models.StatusCancelled, CreatedVia: "automation:auto:worker"},
		}
		if stage == 1 {
			tasks = append(tasks, models.Task{ID: "automation-capacity", ProjectID: project.ID, Title: "Queued Automation", Category: models.CategoryScheduled, Status: models.StatusPending, AutomationCapacityQueued: true})
		} else if stage == 2 {
			tasks = append(tasks, models.Task{ID: "terminal-failed", ProjectID: project.ID, Title: "Failed Automation", Category: models.CategoryCompleted, Status: models.StatusFailed, CreatedVia: "automation:auto:worker", CompletedAt: &completedAt})
		}
		return tasks
	}
	runner := `<script>
window.addEventListener('DOMContentLoaded', function() {
  function report(status, message) { return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method:'POST'}); }
  function fail(message) { throw new Error(message); }
  function waitFor(check, label) {
    var started = performance.now();
    return new Promise(function(resolve, reject) {
      function poll() {
        try { if (check()) return resolve(); } catch (error) { return reject(error); }
        if (performance.now() - started > 8000) return reject(new Error('timed out waiting for ' + label));
        setTimeout(poll, 10);
      }
      poll();
    });
  }
  window.addEventListener('error', function(event) { report('fail', String(event.error && event.error.stack || event.message)); });
  (async function() {
    await waitFor(function() { return document.getElementById('kanban-board'); }, 'initial Tasks board');
    if (document.getElementById('task-automation-capacity')) fail('capacity task was visible before its occurrence was queued');
    if (document.getElementById('task-automation-future')) fail('future Automation schedule was incorrectly projected as queued');
    if (document.getElementById('task-ordinary-scheduled')) fail('ordinary scheduled task was incorrectly projected onto the board');

    var emptyQueue=document.querySelector('.kanban-queue');
    var emptyHeight=emptyQueue.getBoundingClientRect().height;
    if(emptyHeight!==0 || getComputedStyle(emptyQueue).display!=='none') fail('empty queue is not hidden: '+emptyHeight);
    var runningBefore=emptyQueue.previousElementSibling.getBoundingClientRect().height;

    await fetch('/claim', {method:'POST'});
    await new Promise(function(resolve) { setTimeout(resolve, 700); });
    if (document.getElementById('task-automation-capacity')) fail('foreign-project board event refreshed the selected project');
    await fetch('/publish-claim', {method:'POST'});
    await waitFor(function() { return document.getElementById('task-automation-capacity'); }, 'capacity-queued live projection');
    var pending = document.querySelector('.task-drop-zone[data-status="pending"][data-category="active"]');
    var queued = document.getElementById('task-automation-capacity');
    if (!pending || !pending.contains(queued)) fail('capacity-queued Automation is not in Active pending dropzone');
    if (queued.dataset.taskCategory !== 'scheduled' || queued.dataset.taskStatus !== 'pending') fail('queued Automation card lost its persisted category/status');

    var queueSection=pending.parentElement;
    var oneHeight=queueSection.getBoundingClientRect().height;
    if(oneHeight<=emptyHeight) fail('queue did not expand for its first task');
    if(queueSection.previousElementSibling.getBoundingClientRect().height>=runningBefore) fail('running area did not yield space to queue');
    var clones=[];
    for(var i=0;i<8;i++){var clone=queued.cloneNode(true);clone.removeAttribute('id');pending.appendChild(clone);clones.push(clone);}
    var maxHeight=queueSection.parentElement.getBoundingClientRect().height/2;
    if(queueSection.getBoundingClientRect().height>maxHeight+1) fail('queue exceeded half the column');
    if(pending.scrollHeight<=pending.clientHeight) fail('full queue does not scroll');
    clones.forEach(function(clone){clone.remove();});

    await fetch('/fail', {method:'POST'});
    await waitFor(function() {
      return !document.getElementById('task-automation-capacity') && document.getElementById('task-terminal-failed');
    }, 'terminal failed live projection');
    if(document.querySelector('.kanban-queue').getBoundingClientRect().height!==0) fail('queue did not hide after last task left');
    var completed = document.querySelector('.category-drop-zone[data-category="completed"]');
    var backlog = document.querySelector('.category-drop-zone[data-category="backlog"]');
    if (!completed || !completed.contains(document.getElementById('task-terminal-failed'))) fail('terminal failed Automation is not visible in Completed');
    if (!backlog || !backlog.contains(document.getElementById('task-terminal-cancelled'))) fail('terminal cancelled Automation is not visible in Backlog');
    await report('pass', '');
  })().catch(function(error) { report('fail', String(error && error.stack || error)); });
});
</script>`

	browserResult := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmxJS)
		case "/claim":
			stateMu.Lock()
			stage = 1
			stateMu.Unlock()
			liveEvents <- `event: task_board_updated
data: {"type":"task_board_updated","project_id":"foreign-project","task_id":"automation-capacity"}

`
			w.WriteHeader(http.StatusNoContent)
		case "/publish-claim":
			liveEvents <- `event: task_board_updated
data: {"type":"task_board_updated","project_id":"` + project.ID + `","task_id":"automation-capacity"}

`
			w.WriteHeader(http.StatusNoContent)
		case "/fail":
			stateMu.Lock()
			stage = 2
			stateMu.Unlock()
			liveEvents <- `event: task_board_updated
data: {"type":"task_board_updated","project_id":"` + project.ID + `","task_id":"automation-capacity"}

`
			w.WriteHeader(http.StatusNoContent)
		case "/events/ws":
			serveBrowserLiveFixture(w, r, liveEvents)

		case "/tasks":
			var out bytes.Buffer
			if r.Header.Get("HX-Request") != "" {
				if err := components.KanbanBoard(boardTasks(), project.ID, "created_desc", "completed_desc", nil, nil).Render(context.Background(), &out); err != nil {
					t.Fatalf("render Tasks board: %v", err)
				}
				_, _ = w.Write(out.Bytes())
				return
			}
			if err := Tasks([]models.Project{project}, &project, boardTasks(), nil, nil, "created_desc", "completed_desc").Render(context.Background(), &out); err != nil {
				t.Fatalf("render Tasks page: %v", err)
			}
			page := strings.Replace(out.String(), static.URL("vendor/htmx.min.js"), "/htmx-2.0.11.min.js", 1)
			page = strings.Replace(page, "</head>", runner+"</head>", 1)
			_, _ = w.Write([]byte(page))
		case "/browser-result":
			browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stderrPath := filepath.Join(t.TempDir(), "automation-capacity-browser.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer",
		"--disable-dev-shm-usage", "--disable-background-networking", "--disable-background-timer-throttling",
		"--no-first-run", "--no-default-browser-check", "--window-size=1280,900",
		server.URL+"/tasks?project_id="+project.ID,
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome: %v", err)
	}
	var outcome string
	select {
	case outcome = <-browserResult:
	case <-time.After(20 * time.Second):
		outcome = "fail:timed out waiting for browser result"
	}
	stopBrowserProcess(cmd)
	if !strings.HasPrefix(outcome, "pass:") {
		stderr, _ := os.ReadFile(stderrPath)
		t.Fatalf("Automation capacity browser regression failed: %s\nChrome:\n%s", outcome, strings.TrimSpace(string(stderr)))
	}
}

func TestBrowserFunctional_ThemeAwarePrimaryAndSecondaryActionColorsInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	var page bytes.Buffer
	if err := layout.Base("Primary action color", nil, "").Render(context.Background(), &page); err != nil {
		t.Fatalf("render base layout: %v", err)
	}

	var automationActions bytes.Buffer
	automation := models.AutomationLiveGraph{Automation: models.Automation{
		ID:             "secondary-action-automation",
		Name:           "Secondary action automation",
		LifecycleState: models.AutomationActive,
	}}
	if err := AutomationLiveContent(automation, "secondary-action-project", true).Render(context.Background(), &automationActions); err != nil {
		t.Fatalf("render Automation actions: %v", err)
	}
	var taskActions bytes.Buffer
	task := models.TaskDetailActionMetadata{ID: "secondary-action-task", Status: models.StatusPending}
	if err := TaskDetailActions(&task).Render(context.Background(), &taskActions); err != nil {
		t.Fatalf("render Task actions: %v", err)
	}

	renderedLayout := page.String()
	headEnd := strings.Index(renderedLayout, "</head>")
	if headEnd < 0 {
		t.Fatal("rendered base layout is missing its head")
	}
	var inlineStyles strings.Builder
	remainingHead := renderedLayout[:headEnd]
	for {
		styleStart := strings.Index(remainingHead, "<style")
		if styleStart < 0 {
			break
		}
		styleEnd := strings.Index(remainingHead[styleStart:], "</style>")
		if styleEnd < 0 {
			t.Fatal("rendered base layout has an unterminated style element")
		}
		styleEnd += styleStart + len("</style>")
		inlineStyles.WriteString(remainingHead[styleStart:styleEnd])
		remainingHead = remainingHead[styleEnd:]
	}
	if inlineStyles.Len() == 0 {
		t.Fatal("rendered base layout is missing inline theme styles")
	}
	importedCSS := `<style>
	[data-color-theme="vscode-test"][data-theme="dark"] { --p: 0.7 0.12 190; --ov-button-bg: oklch(0.7 0.12 190); --ov-button-hover-bg: rgb(4, 5, 6); --ov-focus: rgb(4, 5, 6); }
	[data-automation-live-edit] { position:fixed; left:20px; width:140px; transform:none; transition:none; z-index:2147483647; }
	[data-automation-live-edit] { top:120px; }
	</style>`
	fixture := `<button class="btn btn-primary chat-send-button" style="position:fixed;left:20px;top:20px;width:100px;transform:none;transition:none;z-index:2147483647" data-test-send>Send</button><span class="task-state-running" style="position:fixed;left:20px;top:80px;z-index:2147483647" data-test-running>Running</span>` + automationActions.String() + taskActions.String()
	html := `<!doctype html><html data-theme="dark" data-color-theme="openvibely-dark"><head><meta charset="utf-8"><link rel="stylesheet" href="` + static.URL("app.css") + `"><link rel="stylesheet" href="` + static.URL("app-utilities.css") + `">` + inlineStyles.String() + importedCSS + `</head><body>` + fixture + `<button class="btn btn-ghost btn-sm" data-reference-ghost style="position:fixed;left:200px;top:120px;transition:none;z-index:2147483647">Reference</button></body></html>`

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, assetReq *http.Request) {
		if static.ServeAsset(w, assetReq) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(html))
	}))
	defer server.Close()

	debugListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve Chrome debugging port: %v", err)
	}
	debugPort := debugListener.Addr().(*net.TCPAddr).Port
	_ = debugListener.Close()

	stderrPath := filepath.Join(t.TempDir(), "primary-action-color-browser.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer",
		"--disable-dev-shm-usage", "--disable-background-networking", "--no-first-run", "--no-default-browser-check",
		fmt.Sprintf("--remote-debugging-port=%d", debugPort),
		server.URL,
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome: %v", err)
	}
	defer stopBrowserProcess(cmd)

	type debugTarget struct {
		URL                  string `json:"url"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	var target debugTarget
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, requestErr := http.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", debugPort))
		if requestErr == nil {
			var targets []debugTarget
			decodeErr := json.NewDecoder(resp.Body).Decode(&targets)
			_ = resp.Body.Close()
			if decodeErr == nil {
				for _, candidate := range targets {
					if strings.TrimRight(candidate.URL, "/") == strings.TrimRight(server.URL, "/") && candidate.WebSocketDebuggerURL != "" {
						target = candidate
						break
					}
				}
			}
		}
		if target.WebSocketDebuggerURL != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if target.WebSocketDebuggerURL == "" {
		t.Fatalf("find Chrome debugging target for %s", server.URL)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, target.WebSocketDebuggerURL, nil)
	if err != nil {
		t.Fatalf("connect to Chrome debugging target: %v", err)
	}
	defer conn.CloseNow()

	nextID := 0
	call := func(tb testing.TB, method string, params any, result any) {
		tb.Helper()
		nextID++
		request, marshalErr := json.Marshal(map[string]any{"id": nextID, "method": method, "params": params})
		if marshalErr != nil {
			tb.Fatalf("marshal CDP %s request: %v", method, marshalErr)
		}
		if writeErr := conn.Write(ctx, websocket.MessageText, request); writeErr != nil {
			tb.Fatalf("write CDP %s request: %v", method, writeErr)
		}
		for {
			_, message, readErr := conn.Read(ctx)
			if readErr != nil {
				tb.Fatalf("read CDP %s response: %v", method, readErr)
			}
			var response struct {
				ID     int             `json:"id"`
				Result json.RawMessage `json:"result"`
				Error  json.RawMessage `json:"error"`
			}
			if unmarshalErr := json.Unmarshal(message, &response); unmarshalErr != nil || response.ID != nextID {
				continue
			}
			if len(response.Error) > 0 {
				tb.Fatalf("CDP %s error: %s", method, response.Error)
			}
			if result != nil && len(response.Result) > 0 {
				if unmarshalErr := json.Unmarshal(response.Result, result); unmarshalErr != nil {
					tb.Fatalf("decode CDP %s result: %v", method, unmarshalErr)
				}
			}
			return
		}
	}

	evaluate := func(tb testing.TB, expression string) string {
		tb.Helper()
		var response struct {
			Result struct {
				Type        string          `json:"type"`
				Value       json.RawMessage `json:"value"`
				Description string          `json:"description"`
			} `json:"result"`
			ExceptionDetails json.RawMessage `json:"exceptionDetails"`
		}
		call(tb, "Runtime.evaluate", map[string]any{"expression": expression, "returnByValue": true}, &response)
		if len(response.ExceptionDetails) > 0 {
			tb.Fatalf("evaluate JavaScript %q: %s", expression, response.ExceptionDetails)
		}
		if response.Result.Type != "string" || len(response.Result.Value) == 0 {
			tb.Fatalf("evaluate JavaScript %q returned type %q without a string value: %s", expression, response.Result.Type, response.Result.Description)
		}
		var value string
		if err := json.Unmarshal(response.Result.Value, &value); err != nil {
			tb.Fatalf("decode JavaScript result for %q: %v", expression, err)
		}
		return value
	}
	movePointer := func(tb testing.TB, x, y float64) {
		tb.Helper()
		call(tb, "Input.dispatchMouseEvent", map[string]any{"type": "mouseMoved", "x": x, "y": y}, nil)
	}

	// The target reports the command-line URL before it commits, so a slow runner can attach while
	// the tab is still on about:blank; navigate through this session so the fixture loads here.
	call(t, "Page.navigate", map[string]any{"url": server.URL}, nil)
	pageReadyDeadline := time.Now().Add(10 * time.Second)
	pageState := ""
	for time.Now().Before(pageReadyDeadline) {
		pageState = evaluate(t, `document.readyState + ':' + Boolean(document.querySelector('[data-test-send]')) + ':' + Boolean(document.querySelector('[data-test-running]')) + ':' + Boolean(document.querySelector('[data-automation-live-edit]'))`)
		if pageState == "complete:true:true:true" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if pageState != "complete:true:true:true" {
		t.Fatalf("Chrome page did not finish loading the action-color fixture; final state %q", pageState)
	}
	// Let Chrome serialize the imported theme's 10% darker hover color.
	importedHover := evaluate(t, `(() => {
		const sample = document.createElement('span');
		sample.style.backgroundColor = 'color-mix(in srgb, rgb(4, 5, 6) 90%, black)';
		document.body.append(sample);
		const color = getComputedStyle(sample).backgroundColor;
		sample.remove();
		return color;
	})()`)
	type themeCase struct {
		name      string
		mode      string
		id        string
		wantHover string
	}
	for _, tc := range []themeCase{
		{name: "native dark", mode: "dark", id: "openvibely-dark", wantHover: "rgb(100, 111, 228)"},
		{name: "native light", mode: "light", id: "openvibely-light", wantHover: "rgb(79, 60, 184)"},
		{name: "imported", mode: "dark", id: "vscode-test", wantHover: importedHover},
	} {
		t.Run(tc.name, func(t *testing.T) {
			movePointer(t, 1000, 1000)
			evaluate(t, fmt.Sprintf(`document.documentElement.setAttribute('data-theme', %q); document.documentElement.setAttribute('data-color-theme', %q); document.documentElement.setAttribute('data-ov-theme-layer', %q); ''`, tc.mode, tc.id, themeLayer(tc.id)))
			time.Sleep(400 * time.Millisecond)
			var normal struct {
				Send    string     `json:"send"`
				Running string     `json:"running"`
				Center  [2]float64 `json:"center"`
			}
			if err := json.Unmarshal([]byte(evaluate(t, `JSON.stringify((function(){var b=document.querySelector('[data-test-send]'),r=b.getBoundingClientRect();return {send:getComputedStyle(b).backgroundColor,running:getComputedStyle(document.querySelector('[data-test-running]')).color,center:[r.left+r.width/2,r.top+r.height/2]};})())`)), &normal); err != nil {
				t.Fatalf("decode normal colors: %v", err)
			}
			if normal.Send != normal.Running {
				t.Fatalf("normal Send/running colors differ: %s vs %s", normal.Send, normal.Running)
			}

			movePointer(t, normal.Center[0], normal.Center[1])
			time.Sleep(400 * time.Millisecond)
			var hovered struct {
				Send    string `json:"send"`
				Running string `json:"running"`
				Hovered bool   `json:"hovered"`
				Hit     string `json:"hit"`
			}
			if err := json.Unmarshal([]byte(evaluate(t, fmt.Sprintf(`JSON.stringify({send:getComputedStyle(document.querySelector('[data-test-send]')).backgroundColor,running:getComputedStyle(document.querySelector('[data-test-running]')).color,hovered:document.querySelector('[data-test-send]').matches(':hover'),hit:(document.elementFromPoint(%f,%f)||{}).outerHTML||''})`, normal.Center[0], normal.Center[1]))), &hovered); err != nil {
				t.Fatalf("decode hovered colors: %v", err)
			}
			if !hovered.Hovered {
				t.Fatalf("Chrome pointer did not activate the Send button :hover state at %.1f,%.1f; hit %s", normal.Center[0], normal.Center[1], hovered.Hit)
			}
			if hovered.Send != tc.wantHover {
				t.Fatalf("hover Send color = %s, want %s", hovered.Send, tc.wantHover)
			}
			if hovered.Send == normal.Send {
				t.Fatalf("hover did not change Send color from %s", normal.Send)
			}
			if hovered.Running != normal.Running {
				t.Fatalf("hover changed running icon color from %s to %s", normal.Running, hovered.Running)
			}
		})
	}

	secondaryCases := []struct {
		name string
		mode string
		id   string
	}{
		{name: "native dark exact", mode: "dark", id: "openvibely-dark"},
		{name: "native dark server-rendered", mode: "dark"},
		{name: "native light exact", mode: "light", id: "openvibely-light"},
		{name: "native light server-rendered", mode: "light"},
		{name: "imported", mode: "dark", id: "vscode-test"},
	}
	secondarySelectors := []struct {
		name     string
		selector string
	}{
		{name: "Automation Edit", selector: "[data-automation-live-edit]"},
	}
	for _, tc := range secondaryCases {
		for _, control := range secondarySelectors {
			t.Run(tc.name+" "+control.name, func(t *testing.T) {
				movePointer(t, 1000, 1000)
				if tc.id == "" {
					evaluate(t, fmt.Sprintf(`document.documentElement.setAttribute('data-theme', %q); document.documentElement.removeAttribute('data-color-theme'); document.documentElement.setAttribute('data-ov-theme-layer', 'native'); var b=document.querySelector(%q); b.disabled=false; ''`, tc.mode, control.selector))
				} else {
					evaluate(t, fmt.Sprintf(`document.documentElement.setAttribute('data-theme', %q); document.documentElement.setAttribute('data-color-theme', %q); document.documentElement.setAttribute('data-ov-theme-layer', %q); var b=document.querySelector(%q); b.disabled=false; ''`, tc.mode, tc.id, themeLayer(tc.id), control.selector))
				}
				time.Sleep(100 * time.Millisecond)
				var normal struct {
					Background string     `json:"background"`
					Border     string     `json:"border"`
					Center     [2]float64 `json:"center"`
				}
				if err := json.Unmarshal([]byte(evaluate(t, fmt.Sprintf(`JSON.stringify((function(){var b=document.querySelector(%q),s=getComputedStyle(b),r=b.getBoundingClientRect();return {background:s.backgroundColor,border:s.borderColor,center:[r.left+r.width/2,r.top+r.height/2]};})())`, control.selector))), &normal); err != nil {
					t.Fatalf("decode normal secondary-action styles: %v", err)
				}
				movePointer(t, normal.Center[0], normal.Center[1])
				time.Sleep(100 * time.Millisecond)
				var hovered struct {
					Background string `json:"background"`
					Border     string `json:"border"`
					Color      string `json:"color"`
					Hovered    bool   `json:"hovered"`
				}
				if err := json.Unmarshal([]byte(evaluate(t, fmt.Sprintf(`JSON.stringify((function(){var b=document.querySelector(%q),s=getComputedStyle(b);return {background:s.backgroundColor,border:s.borderColor,color:s.color,hovered:b.matches(':hover')};})())`, control.selector))), &hovered); err != nil {
					t.Fatalf("decode hovered secondary-action styles: %v", err)
				}
				if !hovered.Hovered {
					t.Fatal("Chrome pointer did not activate the secondary action :hover state")
				}
				// Edit now uses the shared ghost-button style, rather than the old
				// filled secondary action. Compare against a real ghost control.
				if evaluate(t, fmt.Sprintf(`String(document.querySelector(%q).classList.contains('btn-ghost'))`, control.selector)) != "true" {
					t.Fatal("Automation Edit must use the ghost-button style")
				}
				movePointer(t, 220, 132)
				time.Sleep(100 * time.Millisecond)
				var reference struct {
					Background string `json:"background"`
					Border     string `json:"border"`
					Color      string `json:"color"`
					Hovered    bool   `json:"hovered"`
				}
				if err := json.Unmarshal([]byte(evaluate(t, `JSON.stringify((function(){var b=document.querySelector('[data-reference-ghost]'),s=getComputedStyle(b);return {background:s.backgroundColor,border:s.borderColor,color:s.color,hovered:b.matches(':hover')};})())`)), &reference); err != nil {
					t.Fatal(err)
				}
				if !reference.Hovered || hovered.Background != reference.Background || hovered.Border != reference.Border || hovered.Color != reference.Color {
					t.Fatalf("Edit hover styles = %+v, want ghost styles %+v", hovered, reference)
				}
				evaluate(t, fmt.Sprintf(`document.querySelector(%q).disabled=true; ''`, control.selector))
				movePointer(t, 1000, 1000)
				disabledNormal := evaluate(t, fmt.Sprintf(`getComputedStyle(document.querySelector(%q)).backgroundColor`, control.selector))
				movePointer(t, normal.Center[0], normal.Center[1])
				time.Sleep(100 * time.Millisecond)
				disabledHover := evaluate(t, fmt.Sprintf(`getComputedStyle(document.querySelector(%q)).backgroundColor`, control.selector))
				if disabledHover != disabledNormal {
					t.Fatalf("disabled hover changed background from %s to %s", disabledNormal, disabledHover)
				}
			})
		}
	}
}

func TestBrowserFunctional_TaskCardStateIconStaysVisibleWithLongTitleAtMobileWidthInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	task := models.Task{
		ID:          "mobile-merged",
		ProjectID:   "default",
		Title:       strings.Repeat("LongUnbrokenTaskTitle", 12),
		Category:    models.CategoryCompleted,
		Status:      models.StatusCompleted,
		MergeStatus: models.MergeStatusMerged,
	}
	var card bytes.Buffer
	if err := components.TaskCard(task, "default", "completed", nil, nil).Render(context.Background(), &card); err != nil {
		t.Fatalf("render task card: %v", err)
	}

	fixture := `<!doctype html><html><head><meta name="viewport" content="width=device-width,initial-scale=1"><style>
	* { box-sizing: border-box; }
	body { margin: 0; padding: 8px; width: 100%; overflow-x: hidden; font: 16px/1.375 sans-serif; }
	.card { position: relative; width: 100%; max-width: 100%; border: 1px solid #bbb; }
	.card-body { padding: 16px; padding-top: 56px; }
	.flex { display: flex; }
	.inline-flex { display: inline-flex; }
	.items-start { align-items: flex-start; }
	.items-center { align-items: center; }
	.justify-center { justify-content: center; }
	.flex-1 { flex: 1 1 0%; }
	.min-w-0 { min-width: 0; }
	.max-w-full { max-width: 100%; }
	.shrink-0 { flex-shrink: 0; }
	.gap-2 { gap: 8px; }
	.h-5 { height: 20px; }
	.w-5 { width: 20px; }
	.h-4 { height: 16px; }
	.w-4 { width: 16px; }
	.break-words { overflow-wrap: anywhere; word-break: break-word; }
	.absolute { position: absolute; }
	.dropdown, button { display: none; }
	</style></head><body>` + card.String() + `<script>
	(function() {
	  function report(status, message) { return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method:'POST'}); }
	  try {
	    var card = document.getElementById('task-mobile-merged');
	    var link = card && card.querySelector('a.task-card-title-link');
	    var icon = card && card.querySelector('[data-task-state-icon]');
	    var title = card && card.querySelector('[data-task-title]');
	    if (!card || !link || !icon || !title) throw new Error('missing mobile task title state markup');
	    var cardRect = card.getBoundingClientRect(), iconRect = icon.getBoundingClientRect(), titleRect = title.getBoundingClientRect();
	    if (icon.dataset.taskState !== 'merged') throw new Error('merged state icon was not preserved');
	    if (icon.nextElementSibling !== title) throw new Error('state icon is not immediately before mobile title');
	    if (Math.abs(iconRect.width - 20) > 0.5 || Math.abs(iconRect.height - 20) > 0.5) throw new Error('state icon shrank at mobile width: ' + iconRect.width + 'x' + iconRect.height);
	    if (iconRect.left >= titleRect.left) throw new Error('state icon is not positioned before title');
	    if (titleRect.height <= 30) throw new Error('long mobile title did not wrap');
	    if (card.scrollWidth > card.clientWidth + 1 || titleRect.right > cardRect.right + 1) throw new Error('long mobile title overflowed task card');
	    report('pass', '');
	  } catch (error) { report('fail', String(error && error.stack || error)); }
	})();
	</script></body></html>`

	browserResult := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/":
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(fixture))
		case "/browser-result":
			browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stderrPath := filepath.Join(t.TempDir(), "task-state-mobile-browser.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer",
		"--disable-dev-shm-usage", "--disable-background-networking", "--disable-background-timer-throttling",
		"--no-first-run", "--no-default-browser-check", "--window-size=390,700",
		server.URL,
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome: %v", err)
	}
	var outcome string
	select {
	case outcome = <-browserResult:
	case <-time.After(15 * time.Second):
		outcome = "fail:timed out waiting for browser result"
	}
	stopBrowserProcess(cmd)
	if !strings.HasPrefix(outcome, "pass:") {
		stderr, _ := os.ReadFile(stderrPath)
		t.Fatalf("Task state mobile browser regression failed: %s\nChrome:\n%s", outcome, strings.TrimSpace(string(stderr)))
	}
}

func TestTasksRendersDirectTaskCardMergeActionsWithoutConfirmation(t *testing.T) {
	project := models.Project{ID: "project-merge", Name: "Merge Project"}
	var out bytes.Buffer
	if err := Tasks([]models.Project{project}, &project, nil, nil, nil, "", "").Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	body := out.String()
	for _, forbidden := range []string{
		`id="task_card_merge_confirm_modal"`,
		`openTaskCardMergeConfirm`,
		`confirmTaskCardMerge`,
		`id="task_card_action_status"`,
		`data-task-card-action-spinner`,
		`data-task-card-action-status-label`,
	} {
		if strings.Contains(body, forbidden) {
			t.Fatalf("direct task-card actions must omit unwanted interaction contract %q", forbidden)
		}
	}
	if !strings.Contains(body, `function runTaskCardAction(button)`) {
		t.Fatal("direct task-card action runner missing")
	}
	for _, required := range []string{
		`function setTaskCardActionBusy(taskID, busy)`,
		`function taskCardActionResponseHasToast(xhr)`,
		`'HX-Trigger-After-Swap'`,
		`'HX-Trigger-After-Settle'`,
		`function showTaskCardActionFallbackFailure(request, xhr)`,
		`window.showToast(label + ' could not be completed. Review the latest task state and try again.'`,
		`button.hasAttribute('data-task-card-merge-action') ? '#task-' + CSS.escape(taskID) : '#kanban-board'`,
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("direct task-card action safeguard missing %q", required)
		}
	}

}

func TestTasksMergeOptionLoaderSupportsKeyboardDeduplicationAndRetry(t *testing.T) {
	project := models.Project{ID: "project-merge-loader", Name: "Merge Loader Project"}
	var out bytes.Buffer
	if err := Tasks([]models.Project{project}, &project, nil, nil, nil, "", "").Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	body := out.String()
	for _, required := range []string{
		`const taskCardMergeOptionRequests = new Map()`,
		`taskCardMergeOptionRequests.get(refreshURL)`,
		`function loadTaskCardMergeOptions(dropdown, label)`,
		`function setTaskCardMergeOptionsStatus(options, mode, dropdown, label)`,
		`function reconnectTaskCardMergeOptions(root)`,
		`options.hasAttribute('data-task-card-merge-options-loading')`,
		`'HX-Current-URL': window.location.href`,
		`response.headers.get('HX-Redirect')`,
		`window.location.assign(redirectURL)`,
		`options.classList.add('htmx-request')`,
		`setTaskCardMergeOptionsStatus(options, 'loading', dropdown, label)`,
		`options.outerHTML = html`,
		`if (button?.matches('[data-task-card-menu-trigger]')) loadTaskCardMergeOptions(dropdown, button);`,
		`setTaskCardMergeOptionsStatus(options, 'error', dropdown, label)`,
		`loadTaskCardMergeOptions(openDropdown, openDropdown.querySelector('[data-kanban-menu-trigger]'))`,
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("task-card merge loader safeguard missing %q", required)
		}
	}
	if strings.Contains(body, `const refreshURL = options && options.getAttribute('hx-get')`) {
		t.Fatal("task-card merge loader retained the duplicate declarative request path")
	}
}

func TestBrowserFunctional_TaskCardMergeOptionLoaderDeduplicatesRetriesAndRedirects(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmxJS, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatal(err)
	}
	project := models.Project{ID: "project-merge-loader-browser", Name: "Merge Loader Browser"}
	task := models.Task{ID: "merge-loader-browser-task", ProjectID: project.ID, Title: "Merge Loader", Category: models.CategoryCompleted, Status: models.StatusCompleted, WorktreeBranch: "task/merge-loader", MergeTargetBranch: "main"}
	var mu sync.Mutex
	mode := "hold"
	optionGets := 0
	releaseFirst := make(chan struct{}, 1)
	result := make(chan string, 1)
	runner := `<script>window.addEventListener('DOMContentLoaded',function(){
		function fail(message){throw new Error(message)}
		function waitFor(fn,label){return new Promise(function(resolve,reject){var end=Date.now()+5000;(function poll(){if(fn())return resolve();if(Date.now()>end)return reject(new Error('timeout '+label));setTimeout(poll,20)})()})}
		(async function(){
			var card=document.getElementById('task-merge-loader-browser-task');var trigger=card.querySelector('[data-task-card-menu-trigger]');trigger.focus();if(trigger.getAttribute('aria-expanded')==='true')fail('focus alone opened task menu');trigger.click();
			await waitFor(function(){var options=card.querySelector('[data-task-card-merge-options]');return options&&options.getAttribute('aria-busy')==='true'},'keyboard loader start');
			var options=card.querySelector('[data-task-card-merge-options]');var rows=options.querySelectorAll('button:disabled:not(.hidden)');
			if(!Array.from(rows).every(b=>b.querySelector('.loading-spinner.loading-xs')))fail('missing Git spinners');
			if(Array.from(rows,b=>b.textContent.trim()).join(',')!=='Local merge,GitHub')fail('expected disabled Git rows while loading');
			if(document.activeElement!==trigger)fail('merge option loading moved focus from the menu trigger');await htmx.ajax('GET','/board-refresh',{target:'#kanban-board',swap:'outerHTML'});
			await waitFor(function(){var current=document.querySelector('[data-task-card-merge-options]');return current&&current.getAttribute('aria-busy')==='true'},'automatic replacement loader start');
			if((await fetch('/option-count').then(function(r){return r.text()})).trim()!=='1')fail('board refresh duplicated the in-flight Git request');
			var pendingRows=document.querySelectorAll('[data-task-card-merge-options] > button:disabled:not(.hidden)');
			function heights(buttons){return Array.from(buttons,b=>b.getBoundingClientRect().height).join(',')}
			var pendingHeights=heights(pendingRows);
			await fetch('/release-first',{method:'POST'});await waitFor(function(){return !!document.querySelector('[data-task-card-local-submenu]')},'shared request hydration');
			if(pendingHeights!==heights(document.querySelectorAll('[data-task-card-local-submenu] > button,[data-task-card-github-submenu] > button')))fail('Git menu row heights changed after loading');
			card=document.getElementById('task-merge-loader-browser-task');trigger=card.querySelector('[data-task-card-menu-trigger]');if(document.activeElement!==trigger)fail('shared request hydration lost trigger focus');await htmx.ajax('GET','/board-refresh',{target:'#kanban-board',swap:'outerHTML'});
			await waitFor(function(){return !!document.querySelector('[data-task-card-local-submenu]')},'settled request replacement hydration');if((await fetch('/option-count').then(function(r){return r.text()})).trim()!=='2')fail('settled request replacement did not start a fresh Git request');
			var dropdown=document.querySelector('[data-kanban-menu-key="task-merge-loader-browser-task"]');if(window.closeKanbanMenu)window.closeKanbanMenu(dropdown,false);
			await fetch('/set-mode?mode=fail',{method:'POST'});await htmx.ajax('GET','/board-refresh',{target:'#kanban-board',swap:'outerHTML'});card=document.getElementById('task-merge-loader-browser-task');trigger=card.querySelector('[data-task-card-menu-trigger]');trigger.focus();if(trigger.getAttribute('aria-expanded')==='true')fail('focus alone opened task menu');trigger.click();
			await waitFor(function(){var retry=card.querySelector('[data-task-card-merge-options-retry]');return retry&&!retry.classList.contains('hidden')},'visible retry');
			await fetch('/set-mode?mode=auth',{method:'POST'});card.querySelector('[data-task-card-merge-options-retry]').click();
			await waitFor(function(){var current=card.querySelector('[data-task-card-merge-options]');var retry=current.querySelector('[data-task-card-merge-options-retry]');return current.getAttribute('aria-busy')==='true'&&retry.classList.contains('hidden')&&current.querySelectorAll('button:disabled:not(.hidden)').length===2},'visible retry progress');
		})().catch(function(error){fetch('/browser-result?status=fail&message='+encodeURIComponent(String(error&&error.stack||error)),{method:'POST'})})
	});</script>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write(htmxJS)
		case "/tasks":
			var out bytes.Buffer
			if err := Tasks([]models.Project{project}, &project, []models.Task{task}, nil, nil, "", "").Render(r.Context(), &out); err != nil {
				t.Fatal(err)
			}
			page := strings.Replace(out.String(), static.URL("vendor/htmx.min.js"), "/htmx-2.0.11.min.js", 1)
			page = strings.Replace(page, "</head>", runner+"</head>", 1)
			_, _ = w.Write([]byte(page))
		case "/board-refresh":
			_ = components.KanbanBoard([]models.Task{task}, project.ID, "", "", nil, nil).Render(r.Context(), w)
		case "/tasks/merge-loader-browser-task/card/merge-options":
			mu.Lock()
			optionGets++
			requestMode := mode
			mu.Unlock()
			if requestMode == "hold" {
				select {
				case <-releaseFirst:
				case <-r.Context().Done():
					return
				}
			}
			if requestMode == "fail" {
				http.Error(w, "merge options unavailable", http.StatusInternalServerError)
				return
			}
			if requestMode == "auth" {
				if !strings.HasSuffix(r.Header.Get("HX-Current-URL"), "/tasks?project_id="+project.ID) {
					http.Error(w, "missing current page URL", http.StatusBadRequest)
					return
				}
				w.Header().Set("HX-Redirect", "/login-marker")
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			_ = components.TaskCardMergeOptions(&task, project.ID, true, true, nil, true).Render(r.Context(), w)
		case "/release-first":
			mu.Lock()
			mode = "success"
			mu.Unlock()
			select {
			case releaseFirst <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		case "/set-mode":
			mu.Lock()
			mode = r.URL.Query().Get("mode")
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/option-count":
			mu.Lock()
			count := optionGets
			mu.Unlock()
			_, _ = fmt.Fprintf(w, "%d", count)
		case "/login-marker":
			result <- "pass:redirect"
			_, _ = w.Write([]byte("login"))
		case "/browser-result":
			result <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--disable-background-networking", server.URL+"/tasks?project_id="+project.ID)
	stderrPath := filepath.Join(t.TempDir(), "merge-loader-browser.stderr")
	stderr, _ := os.Create(stderrPath)
	defer stderr.Close()
	cmd.Stderr = stderr
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatal(err)
	}
	defer stopBrowserProcess(cmd)
	select {
	case outcome := <-result:
		if outcome != "pass:redirect" {
			logData, _ := os.ReadFile(stderrPath)
			t.Fatalf("task-card merge loader browser regression: %s\n%s", outcome, logData)
		}
	case <-time.After(20 * time.Second):
		logData, _ := os.ReadFile(stderrPath)
		t.Fatalf("task-card merge loader browser regression timed out\n%s", logData)
	}
}

func TestTaskCardActionsOwnDirectRequestMetadata(t *testing.T) {
	task := models.Task{ID: "task-direct", ProjectID: "project-merge", Title: "Direct", WorktreeBranch: "task/direct", MergeTargetBranch: "main"}
	var out bytes.Buffer
	if err := components.TaskCardMergeOptions(&task, task.ProjectID, true, true, nil, true).Render(context.Background(), &out); err != nil {
		t.Fatal(err)
	}
	body := out.String()
	for _, required := range []string{
		`data-target-branch="main"`,
		`data-merge-endpoint="merge"`,
		`data-merge-endpoint="rebase"`,
		`data-merge-endpoint="pull-request"`,
		`data-merge-type="merge"`,
		`data-merge-type="ff"`,
		`data-merge-type="rebase"`,
		`data-merge-type="squash"`,
		`data-merge-type="pr"`,
		`data-project-id="project-merge"`,
	} {
		if !strings.Contains(body, required) {
			t.Fatalf("direct task-card action metadata missing %q: %s", required, body)
		}
	}
	if got := strings.Count(body, `onclick="runTaskCardAction(this)"`); got != 5 {
		t.Fatalf("direct action hook count = %d, want 5 actions", got)
	}
}

func TestBrowserFunctional_TaskCardMergeMenuDirectActionNon2xxRetryAndCardRefreshInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmxJS, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatal(err)
	}
	project := models.Project{ID: "project-card-merge-browser", Name: "Card Merge Browser"}
	task := models.Task{ID: "merge-browser-task", ProjectID: project.ID, Title: "Merge Browser Task", Category: models.CategoryCompleted, Status: models.StatusCompleted, WorktreeBranch: "task/merge-browser", MergeTargetBranch: "main", MergeStatus: models.MergeStatusPending}
	var posts int
	var optionGets int
	var dirtyWorktree bool
	var lockedWorktree bool
	var delayNextBoardRefresh bool
	var boardRefreshStarted bool
	var releaseBoardRefresh = make(chan struct{}, 1)
	var mu sync.Mutex
	result := make(chan string, 5)
	menuStates := func() map[string]components.TaskCardMergeMenuState {
		mu.Lock()
		defer mu.Unlock()
		return map[string]components.TaskCardMergeMenuState{
			task.ID: {
				LocalEligible:       task.MergeStatus != models.MergeStatusMerged && !lockedWorktree,
				FastForwardEligible: task.MergeStatus != models.MergeStatusMerged && !dirtyWorktree && !lockedWorktree,
				RebaseEligible:      task.MergeStatus != models.MergeStatusMerged && !dirtyWorktree && !lockedWorktree,
				PullEligible:        !lockedWorktree,
				TargetBranch:        "main",
			}}
	}
	fixtureCSS := `<style>
		body{position:relative;transform:translateX(16px)}#kanban-board{display:grid;grid-template-columns:1fr;height:420px;overflow-y:auto}.kanban-column{min-width:0}.card{position:relative;min-height:120px}.dropdown{position:relative}.card>.dropdown{position:absolute}.dropdown-content{display:none;position:absolute;right:0;top:100%;width:210px;background:white;border:1px solid #333;z-index:100}.dropdown:focus-within>.dropdown-content{display:block}[data-kanban-menu-open="true"]>.dropdown-content{display:block}[data-task-card-local-submenu]>ul,[data-task-card-github-submenu]>ul{display:none;position:absolute;right:0;width:224px;background:white;border:1px solid #333;z-index:110}[data-menu-submenu-panel]{box-sizing:content-box;margin-left:16px}[data-task-card-local-submenu]:hover>ul,[data-task-card-local-submenu]:focus-within>ul,[data-task-card-github-submenu]:hover>ul,[data-task-card-github-submenu]:focus-within>ul{display:block!important}.modal{display:none}.modal[open]{display:grid;position:fixed;inset:0;z-index:999;background:rgba(0,0,0,.2)}.modal-box{margin:auto;background:white;padding:16px;max-width:340px}.hidden{display:none!important}.task-selected{outline:3px solid blue}.btn{min-height:32px}</style>`
	runner := `<script>window.addEventListener('DOMContentLoaded',function(){
		var nativeRequestAnimationFrame=window.requestAnimationFrame.bind(window),heldPositionFrames=[],nativeTabObserved=false;window.requestAnimationFrame=function(callback){if(callback&&callback.name==='settlePosition'){heldPositionFrames.push(callback);return -heldPositionFrames.length}return nativeRequestAnimationFrame(callback)};function releasePositionFrames(){window.requestAnimationFrame=nativeRequestAnimationFrame;var held=heldPositionFrames.splice(0);held.forEach(function(callback){nativeRequestAnimationFrame(callback)})}document.addEventListener('keydown',function(event){if(event.key==='Tab')nativeTabObserved=true},true);
		function report(s,m){return fetch('/browser-result?status='+encodeURIComponent(s)+'&message='+encodeURIComponent(m||''),{method:'POST'})}function fail(m){throw new Error(m)}function waitFor(fn,label){return new Promise(function(resolve,reject){var end=Date.now()+4000;(function poll(){if(fn())return resolve();if(Date.now()>end)return reject(new Error('timeout '+label));setTimeout(poll,20)})()})}function frame(){return new Promise(function(r){requestAnimationFrame(function(){requestAnimationFrame(r)})})}function clickTrigger(el){el.dispatchEvent(new MouseEvent('mousedown',{bubbles:true,cancelable:true,detail:1}));el.dispatchEvent(new MouseEvent('click',{bubbles:true,cancelable:true,detail:1}))}
		(async function(){
			await frame();
			var card=document.getElementById('task-merge-browser-task');
			handleTaskSelect({currentTarget:card,target:card,metaKey:true,ctrlKey:false,preventDefault:function(){},stopPropagation:function(){}});
			if(!card.classList.contains('task-selected'))fail('card selection was not established');
			var trigger=card.querySelector('[data-task-card-menu-trigger]'),menu=card.querySelector('[data-kanban-menu-content]'),dropdown=menu.closest('[data-kanban-menu-key]'),nativeOpenWrites=0,nativePositioningWrites=0;new MutationObserver(function(records){records.forEach(function(record){if(record.attributeName==='data-kanban-menu-open')nativeOpenWrites++;if(record.attributeName==='data-kanban-menu-positioning')nativePositioningWrites++})}).observe(dropdown,{attributes:true,attributeFilter:['data-kanban-menu-open','data-kanban-menu-positioning']});
			// Selection and font layout can still move the trigger between native press and release.
			await document.fonts.ready;
			await frame();
			await Promise.allSettled(document.getAnimations().filter(a=>isFinite(a.effect.getComputedTiming().endTime)).map(a=>a.finished));
			trigger.scrollIntoView({block:'center',inline:'center',behavior:'instant'});await frame();var menuHTML=menu.innerHTML,triggerRect=trigger.getBoundingClientRect(),triggerX=triggerRect.left+triggerRect.width/2,triggerY=triggerRect.top+triggerRect.height/2,triggerHit=document.elementFromPoint(triggerX,triggerY);if(!trigger.contains(triggerHit)&&trigger!==triggerHit)fail('kebab trigger is not hit-testable at its center: '+(triggerHit&&triggerHit.outerHTML||'none')+' rect='+JSON.stringify({left:triggerRect.left,top:triggerRect.top,right:triggerRect.right,bottom:triggerRect.bottom}));
			trigger.addEventListener('mousedown',function(){setTimeout(function(){if(dropdown.getAttribute('data-kanban-menu-open')==='true'||dropdown.getAttribute('data-kanban-menu-positioning')==='true')fail('held native mousedown opened the kebab before click');report('release-ready','')},150)},{once:true});await report('trigger-ready',JSON.stringify({x:triggerX,y:triggerY}));await waitFor(function(){return document.activeElement===trigger&&dropdown.getAttribute('data-kanban-menu-open')==='true'&&dropdown.getAttribute('data-kanban-menu-positioning')==='true'&&getComputedStyle(menu).visibility==='hidden'},'browser-generated kebab activation during hidden positioning');await new Promise(function(resolve){setTimeout(resolve,0)});if(nativeOpenWrites!==1||nativePositioningWrites!==1)fail('one native kebab click restarted menu opening: openWrites='+nativeOpenWrites+' positioningWrites='+nativePositioningWrites);await report('tab-ready','');await waitFor(function(){return nativeTabObserved},'browser-generated Tab dispatch');if(document.activeElement!==trigger)fail('native Tab transferred focus before menu geometry stabilized');if(dropdown.getAttribute('data-kanban-menu-positioning')!=='true'||getComputedStyle(menu).visibility!=='hidden')fail('native Tab revealed menu before geometry stabilized');releasePositionFrames();var firstKeyboardVisibleRect=null;for(var keyboardRevealFrame=0;keyboardRevealFrame<12&&!firstKeyboardVisibleRect;keyboardRevealFrame++){if(dropdown.getAttribute('data-kanban-menu-positioning')!=='true'&&getComputedStyle(menu).visibility!=='hidden'){var keyboardVisibleRect=menu.getBoundingClientRect();firstKeyboardVisibleRect={left:keyboardVisibleRect.left,top:keyboardVisibleRect.top,right:keyboardVisibleRect.right,bottom:keyboardVisibleRect.bottom};break}await new Promise(function(resolve){nativeRequestAnimationFrame(resolve)})}if(!firstKeyboardVisibleRect)fail('native Tab did not reveal menu after stable geometry');if(!menu.contains(document.activeElement)||document.activeElement===menu)fail('native Tab did not transfer focus after stable geometry');if(dropdown.getAttribute('data-kanban-menu-open')!=='true')fail('native Tab closed the first-open menu');await frame();var menuRectBefore=menu.getBoundingClientRect();if(Math.abs(firstKeyboardVisibleRect.left-menuRectBefore.left)>1||Math.abs(firstKeyboardVisibleRect.top-menuRectBefore.top)>1||Math.abs(firstKeyboardVisibleRect.right-menuRectBefore.right)>1||Math.abs(firstKeyboardVisibleRect.bottom-menuRectBefore.bottom)>1)fail('native Tab first-visible menu jumped from '+JSON.stringify(firstKeyboardVisibleRect)+' to '+JSON.stringify({left:menuRectBefore.left,top:menuRectBefore.top,right:menuRectBefore.right,bottom:menuRectBefore.bottom}));var menuWidth=menuRectBefore.width,menuHeight=menuRectBefore.height;
			if(menu.innerHTML!==menuHTML)fail('opening the kebab changed its pre-rendered contents');
			if(menuWidth<190)fail('kebab was too narrow: '+menuWidth);
			if(parseInt(await fetch('/option-count').then(function(r){return r.text()}),10)!==0)fail('opening the kebab fetched merge options');
			if(menu.querySelector('details')||menu.querySelector('summary'))fail('kebab contains an expand/collapse control');
			var local=menu.querySelector('[data-task-card-local-submenu]'),localTrigger=local.querySelector(':scope > button'),localPanel=local.querySelector(':scope > ul');
				localTrigger.scrollIntoView({block:'center'});await frame();var localTriggerClicked=false;localTrigger.addEventListener('click',function(event){if(event.isTrusted)localTriggerClicked=true},{once:true});var localTriggerClickRect=localTrigger.getBoundingClientRect();await report('local-ready',JSON.stringify({x:localTriggerClickRect.left+localTriggerClickRect.width/2,y:localTriggerClickRect.top+localTriggerClickRect.height/2}));await waitFor(function(){return localTriggerClicked&&!!document.querySelector('[data-menu-submenu-portaled="true"]')},'browser-generated Local submenu activation');await frame();
				if(localPanel.parentElement!==local)fail('opening Local submenu moved its source panel out of the main menu');var portaledLocalPanel=document.querySelector('[data-menu-submenu-portaled="true"]');if(!portaledLocalPanel)fail('Local submenu did not create a portaled interaction panel');localPanel=portaledLocalPanel;
				if(getComputedStyle(localPanel).display==='none')fail('Local submenu did not open on hover');				var menuRectAfter=menu.getBoundingClientRect();if(Math.abs(menuRectAfter.width-menuWidth)>1||Math.abs(menuRectAfter.height-menuHeight)>1)fail('opening Local submenu resized the main menu from '+menuWidth+'x'+menuHeight+' to '+menuRectAfter.width+'x'+menuRectAfter.height);var localRect=localPanel.getBoundingClientRect(),menuRect=menuRectAfter,localTriggerRect=localTrigger.getBoundingClientRect();if(localRect.left<0||localRect.right>window.innerWidth+1)fail('Local submenu escaped viewport');
				var horizontalOverlap=Math.min(localRect.right,menuRect.right)-Math.max(localRect.left,menuRect.left);if(horizontalOverlap>5)fail('Local submenu covers the main menu: overlap='+horizontalOverlap+' local='+JSON.stringify({left:localRect.left,right:localRect.right})+' menu='+JSON.stringify({left:menuRect.left,right:menuRect.right}));
				if(localRect.top>localTriggerRect.bottom+1||localRect.bottom<localTriggerRect.top-1)fail('Local submenu has no continuous pointer corridor from its parent row; local='+JSON.stringify({top:localRect.top,bottom:localRect.bottom})+' trigger='+JSON.stringify({top:localTriggerRect.top,bottom:localTriggerRect.bottom}));
				var merge=localPanel.querySelector('[data-merge-type="merge"]'),rebase=localPanel.querySelector('[data-merge-type="rebase"]');
				if(!merge||merge.disabled||!rebase||rebase.disabled)fail('eligible Local actions were not precomputed');
				var plainItem=menu.querySelector(':scope > li:not([data-task-card-local-submenu]):not([data-task-card-github-submenu]):not([data-task-card-merge-options])');
				if(!plainItem)fail('task menu has no regular action for submenu dismissal');
				plainItem.dispatchEvent(new MouseEvent('mouseenter',{clientX:menuRect.left+20,clientY:plainItem.getBoundingClientRect().top+12}));
				if(document.querySelector('[data-menu-submenu-portaled="true"]'))fail('hovering a regular task action left the submenu open');
				if(dropdown.getAttribute('data-kanban-menu-open')!=='true')fail('hovering a regular task action closed the primary menu');
				positionMenuSubmenu(local);localPanel=document.querySelector('[data-menu-submenu-portaled="true"]');localRect=localPanel.getBoundingClientRect();
				var hoverGithub=menu.querySelector('[data-task-card-github-submenu]'),hoverGithubRect=hoverGithub.getBoundingClientRect(),opensRight=localRect.left>=menuRect.right-8;
				var hoverOriginX=opensRight?menuRect.left+20:menuRect.right-20,hoverTargetX=opensRight?menuRect.right-12:menuRect.left+12;
				// Sideways drift must not delay dismissal or switching.
				hoverMenuSubmenu({clientX:hoverOriginX,clientY:localTriggerRect.top+12},local);
				plainItem.dispatchEvent(new MouseEvent('mouseenter',{clientX:hoverTargetX,clientY:localRect.top+12}));
				plainItem.dispatchEvent(new MouseEvent('mouseleave'));
				if(document.querySelector('[data-menu-submenu-portaled="true"]'))fail('diagonal hover over a regular action left the submenu open');
				if(dropdown.getAttribute('data-kanban-menu-open')!=='true')fail('diagonal hover over a regular action closed the primary menu');
				hoverMenuSubmenu({clientX:hoverOriginX,clientY:localTriggerRect.top+12},local);
				hoverMenuSubmenu({clientX:hoverTargetX,clientY:hoverGithubRect.top+12},hoverGithub);
                if(!document.querySelector('[data-menu-submenu-portaled="true"] [data-task-card-pr-action]'))fail('hovering GitHub did not switch immediately');
                hoverGithub.dispatchEvent(new MouseEvent('mouseleave'));
                var githubHoverPanel=document.querySelector('[data-menu-submenu-portaled="true"]');
                githubHoverPanel.dispatchEvent(new MouseEvent('mouseenter'));
                if(!githubHoverPanel.isConnected)fail('entering expanded panel closed it');
				positionMenuSubmenu(local);localPanel=document.querySelector('[data-menu-submenu-portaled="true"]');
				localTrigger.focus();localTrigger.dispatchEvent(new KeyboardEvent('keydown',{key:'ArrowRight',bubbles:true,cancelable:true}));if(!localPanel.contains(document.activeElement))fail('keyboard could not enter portaled Local submenu');
				var focusedLocalAction=document.activeElement;focusedLocalAction.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true,cancelable:true}));await frame();if(menu.closest('[data-kanban-menu-key]').getAttribute('data-kanban-menu-open')==='true'||document.querySelector('[data-menu-submenu-portaled="true"]'))fail('Escape inside portaled submenu did not close its owning menu');if(document.activeElement!==trigger)fail('Escape inside portaled submenu did not restore trigger focus');
				clickTrigger(trigger);await waitFor(function(){var dropdown=menu.closest('[data-kanban-menu-key]');return dropdown.getAttribute('data-kanban-menu-open')==='true'&&dropdown.getAttribute('data-kanban-menu-positioning')!=='true'},'stable GitHub menu reveal');var github=menu.querySelector('[data-task-card-github-submenu]'),githubTrigger=github.querySelector(':scope > button'),githubPanel=github.querySelector(':scope > ul');
				githubTrigger.focus();githubTrigger.click();githubPanel=Array.from(document.querySelectorAll('[data-menu-submenu-portaled="true"]')).find(function(panel){return !!panel.querySelector('[data-task-card-pr-action]')});if(!githubPanel||getComputedStyle(githubPanel).display==='none'||githubPanel.querySelector('[data-task-card-pr-action]').disabled)fail('eligible GitHub submenu was not precomputed');
				document.body.dispatchEvent(new PointerEvent('pointerdown',{bubbles:true,cancelable:true,pointerId:2,pointerType:'mouse',isPrimary:true}));document.body.click();await frame();if(menu.closest('[data-kanban-menu-key]').getAttribute('data-kanban-menu-open')==='true'||document.querySelector('[data-menu-submenu-portaled="true"]'))fail('outside click did not dismiss the owning menu');clickTrigger(trigger);await frame();			var boardBefore=document.getElementById('kanban-board');window.dispatchEvent(new CustomEvent('sse-task-event',{detail:{type:'task_updated',project_id:'project-card-merge-browser'}}));await new Promise(function(r){setTimeout(r,700)});
			if(document.getElementById('kanban-board')!==boardBefore)fail('SSE replaced board while kebab was open');
			clickTrigger(trigger);await waitFor(function(){return document.getElementById('kanban-board')!==boardBefore},'deferred board refresh after close');
			card=document.getElementById('task-merge-browser-task');trigger=card.querySelector('[data-task-card-menu-trigger]');menu=card.querySelector('[data-kanban-menu-content]');
			await fetch('/dirty-worktree',{method:'POST'});var dirtyBoard=document.getElementById('kanban-board');var refresher=document.createElement('button');refresher.setAttribute('hx-get','/board-refresh');refresher.setAttribute('hx-trigger','refresh');refresher.setAttribute('hx-target','#kanban-board');refresher.setAttribute('hx-swap','outerHTML');document.body.appendChild(refresher);htmx.process(refresher);htmx.trigger(refresher,'refresh');await waitFor(function(){return document.getElementById('kanban-board')!==dirtyBoard},'dirty board refresh');
			card=document.getElementById('task-merge-browser-task');trigger=card.querySelector('[data-task-card-menu-trigger]');clickTrigger(trigger);await frame();localPanel=card.querySelector('[data-task-card-local-submenu] > ul');merge=localPanel.querySelector('[data-merge-type="merge"]');var fastForward=localPanel.querySelector('[data-merge-type="ff"]');rebase=localPanel.querySelector('[data-merge-type="rebase"]');if(merge.disabled||!fastForward.disabled||!rebase.disabled)fail('dirty precomputed state did not disable Fast-forward and Rebase');
			clickTrigger(trigger);await fetch('/clean-worktree',{method:'POST'});dirtyBoard=document.getElementById('kanban-board');htmx.trigger(refresher,'refresh');await waitFor(function(){return document.getElementById('kanban-board')!==dirtyBoard},'clean board refresh');
				card=document.getElementById('task-merge-browser-task');trigger=card.querySelector('[data-task-card-menu-trigger]');clickTrigger(trigger);await frame();var actionLocal=card.querySelector('[data-task-card-local-submenu]');actionLocal.dispatchEvent(new MouseEvent('mouseenter',{bubbles:false}));await frame();var fastForwardRetry=document.querySelector('[data-menu-submenu-portaled="true"] [data-merge-type="ff"]');if(!fastForwardRetry)fail('Fast-forward action was not portaled for pointer interaction');var oldBoard=document.getElementById('kanban-board'),oldCard=card,actionRect=fastForwardRetry.getBoundingClientRect();await report('click-ready',JSON.stringify({x:actionRect.left+actionRect.width/2,y:actionRect.top+actionRect.height/2}));await waitFor(function(){return !!window._taskCardActionRequest},'browser-generated Fast-forward activation');if(document.getElementById('task_card_action_status'))fail('direct action rendered an unwanted status indicator');if(oldCard.getAttribute('aria-busy')!=='true')fail('direct action did not expose card busy state');fastForwardRetry.click();await waitFor(function(){return !window._taskCardActionRequest},'non-2xx Fast-forward completion');if(document.getElementById('kanban-board')!==oldBoard)fail('non-2xx Fast-forward unexpectedly replaced board');if(document.getElementById('task-merge-browser-task')!==oldCard)fail('non-2xx Fast-forward unexpectedly replaced card');await waitFor(function(){return document.activeElement===trigger},'non-2xx Fast-forward trigger focus restoration');if(oldCard.hasAttribute('aria-busy'))fail('non-2xx Fast-forward left card busy state active');if(dropdown.getAttribute('data-kanban-menu-open')==='true'||dropdown.getAttribute('data-kanban-menu-positioning')==='true')fail('non-2xx Fast-forward reopened the task menu');if(document.querySelector('[data-menu-submenu-portaled="true"]'))fail('non-2xx Fast-forward left an orphaned submenu portal');var count=(await fetch('/post-count').then(function(r){return r.text()})).trim();if(count!=='1')fail('duplicate direct fast-forward was not blocked, posts='+count);var failureToast=Array.from(document.querySelectorAll('.toast-notification:not(.toast-dismiss)')).find(function(toast){return toast.textContent.includes('Fast-forward only could not be completed')});if(!failureToast)fail('bare non-2xx Fast-forward did not show generic error feedback');if(document.getElementById('new_task_modal'))fail('obsolete New Task modal remains');oldBoard=document.getElementById('kanban-board');card=document.getElementById('task-merge-browser-task');oldCard=card;fastForwardRetry=card.querySelector('[data-merge-type="ff"]');fastForwardRetry.click();await waitFor(function(){return document.getElementById('task-merge-browser-task')!==oldCard},'successful merge card refresh');if(document.getElementById('kanban-board')!==oldBoard)fail('successful merge replaced the whole board');			card=document.getElementById('task-merge-browser-task');trigger=card.querySelector('[data-task-card-menu-trigger]');clickTrigger(trigger);await frame();var mergedLocal=card.querySelector('[data-task-card-local-submenu] > ul');if(Array.from(mergedLocal.querySelectorAll('[data-task-card-merge-action]')).some(function(action){return !action.disabled}))fail('merged card retained an enabled Local action');if(card.querySelector('[data-kanban-menu-content]').innerHTML.includes('unavailable'))fail('disabled submenus use unavailable copy');			count=(await fetch('/post-count').then(function(r){return r.text()})).trim();if(count!=='2')fail('retry did not issue exactly one additional request, posts='+count);
			await report('pass','');
		})().catch(function(e){report('fail',String(e&&e.stack||e))})});</script>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		switch r.URL.Path {
		case "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript")
			_, _ = w.Write(htmxJS)
		case "/tasks":
			if r.Header.Get("HX-Request") == "true" {
				mu.Lock()
				delay := delayNextBoardRefresh
				if delay {
					delayNextBoardRefresh = false
					boardRefreshStarted = true
				}
				mu.Unlock()
				if delay {
					select {
					case <-releaseBoardRefresh:
					case <-r.Context().Done():
						return
					}
				}
				_ = components.KanbanBoard([]models.Task{task}, project.ID, "", "", nil, nil, menuStates()).Render(r.Context(), w)
				return
			}
			var out bytes.Buffer
			if err := Tasks([]models.Project{project}, &project, []models.Task{task}, nil, nil, "", "", menuStates()).Render(context.Background(), &out); err != nil {
				t.Fatal(err)
			}
			page := strings.Replace(out.String(), static.URL("vendor/htmx.min.js"), "/htmx-2.0.11.min.js", 1)
			page = strings.Replace(page, "</head>", fixtureCSS+runner+"</head>", 1)
			_, _ = w.Write([]byte(page))
		case "/arm-delayed-board-refresh":
			mu.Lock()
			delayNextBoardRefresh = true
			boardRefreshStarted = false
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/board-refresh-started":
			mu.Lock()
			started := boardRefreshStarted
			mu.Unlock()
			_, _ = fmt.Fprintf(w, "%t", started)
		case "/release-board-refresh":
			select {
			case releaseBoardRefresh <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
		case "/tasks/merge-browser-task/card/merge-options":
			mu.Lock()
			optionGets++
			rebaseAvailable := !dirtyWorktree && !lockedWorktree
			locked := lockedWorktree
			mu.Unlock()
			eligible := task.MergeStatus != models.MergeStatusMerged && !locked
			_ = components.TaskCardMergeOptions(&task, project.ID, eligible, rebaseAvailable, nil, !locked).Render(r.Context(), w)
		case "/dirty-worktree":
			mu.Lock()
			dirtyWorktree = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/lock-worktree":
			mu.Lock()
			lockedWorktree = true
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/clean-worktree":
			mu.Lock()
			dirtyWorktree = false
			lockedWorktree = false
			mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
		case "/option-count":
			mu.Lock()
			defer mu.Unlock()
			_, _ = fmt.Fprintf(w, "%d", optionGets)
		case "/board-refresh", "/navigate", "/tasks/merge-browser-task":
			_ = components.KanbanBoard([]models.Task{task}, project.ID, "", "", nil, nil, menuStates()).Render(r.Context(), w)
		case "/tasks/merge-browser-task/worktree/merge":
			mu.Lock()
			posts++
			n := posts
			mu.Unlock()
			if n == 1 {
				time.Sleep(150 * time.Millisecond)
				http.Error(w, "task action no longer eligible", http.StatusConflict)
				return
			}
			mu.Lock()
			task.MergeStatus = models.MergeStatusMerged
			mu.Unlock()
			_ = components.TaskCard(task, project.ID, string(task.Category), nil, nil, menuStates()).Render(r.Context(), w)
		case "/post-count":
			mu.Lock()
			defer mu.Unlock()
			_, _ = fmt.Fprintf(w, "%d", posts)
		case "/browser-result":
			result <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	defer func() {
		select {
		case releaseBoardRefresh <- struct{}{}:
		default:
		}
	}()
	debugListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("reserve Chrome debugging port: %v", err)
	}
	debugPort := debugListener.Addr().(*net.TCPAddr).Port
	_ = debugListener.Close()

	stderrPath := filepath.Join(t.TempDir(), "task-card-merge-browser.stderr")
	stderr, _ := os.Create(stderrPath)
	defer stderr.Close()
	// The side-by-side assertions need room for both panels (210px + 224px) and gutters.
	// At 390px the submenu intentionally replaces its parent in headless shell.
	cmd := exec.Command(chrome, "--headless=new", "--no-sandbox", "--disable-gpu", "--disable-dev-shm-usage", "--disable-background-networking", fmt.Sprintf("--remote-debugging-port=%d", debugPort), "--window-size=500,760", server.URL+"/tasks?project_id="+project.ID)
	cmd.Stderr = stderr
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatal(err)
	}
	defer stopBrowserProcess(cmd)

	readClickPoint := func(stage string) (point struct {
		X float64 `json:"x"`
		Y float64 `json:"y"`
	}) {
		t.Helper()
		var ready string
		select {
		case ready = <-result:
		case <-time.After(15 * time.Second):
			ready = "fail:timeout waiting for browser click coordinates"
		}
		prefix := stage + ":"
		if !strings.HasPrefix(ready, prefix) {
			data, _ := os.ReadFile(stderrPath)
			t.Fatalf("task card merge browser did not reach %s native click boundary: %s\n%s", stage, ready, data)
		}
		if err := json.Unmarshal([]byte(strings.TrimPrefix(ready, prefix)), &point); err != nil {
			t.Fatalf("decode %s native click coordinates from %q: %v", stage, ready, err)
		}
		return point
	}
	point := readClickPoint("trigger-ready")

	type debugTarget struct {
		URL                  string `json:"url"`
		WebSocketDebuggerURL string `json:"webSocketDebuggerUrl"`
	}
	var target debugTarget
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		resp, requestErr := http.Get(fmt.Sprintf("http://127.0.0.1:%d/json/list", debugPort))
		if requestErr == nil {
			var targets []debugTarget
			decodeErr := json.NewDecoder(resp.Body).Decode(&targets)
			_ = resp.Body.Close()
			if decodeErr == nil {
				for _, candidate := range targets {
					if strings.HasPrefix(candidate.URL, server.URL+"/tasks") && candidate.WebSocketDebuggerURL != "" {
						target = candidate
						break
					}
				}
			}
		}
		if target.WebSocketDebuggerURL != "" {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	if target.WebSocketDebuggerURL == "" {
		t.Fatalf("find Chrome debugging target for %s", server.URL)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	conn, _, err := websocket.Dial(ctx, target.WebSocketDebuggerURL, nil)
	if err != nil {
		t.Fatalf("connect to Chrome debugging target: %v", err)
	}
	defer conn.CloseNow()
	nextID := 0
	dispatchCommand := func(method string, params map[string]any) {
		t.Helper()
		nextID++
		request, err := json.Marshal(map[string]any{"id": nextID, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		if err := conn.Write(ctx, websocket.MessageText, request); err != nil {
			t.Fatal(err)
		}
		for {
			_, message, err := conn.Read(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var response struct {
				ID    int             `json:"id"`
				Error json.RawMessage `json:"error"`
			}
			if err := json.Unmarshal(message, &response); err != nil || response.ID != nextID {
				continue
			}
			if len(response.Error) > 0 {
				t.Fatalf("CDP %s error: %s", method, response.Error)
			}
			return
		}
	}
	dispatchMouse := func(eventType string, extra map[string]any) {
		t.Helper()
		params := map[string]any{"type": eventType, "x": point.X, "y": point.Y, "button": "left", "clickCount": 1}
		for key, value := range extra {
			params[key] = value
		}
		dispatchCommand("Input.dispatchMouseEvent", params)
	}
	clickPoint := func() {
		dispatchMouse("mouseMoved", map[string]any{"button": "none", "clickCount": 0})
		dispatchMouse("mousePressed", map[string]any{})
		dispatchMouse("mouseReleased", map[string]any{})
	}
	dispatchMouse("mouseMoved", map[string]any{"button": "none", "clickCount": 0})
	dispatchMouse("mousePressed", map[string]any{})
	var releaseReady string
	select {
	case releaseReady = <-result:
	case <-time.After(15 * time.Second):
		releaseReady = "fail:timeout waiting for held-mousedown release boundary"
	}
	if releaseReady != "release-ready:" {
		data, _ := os.ReadFile(stderrPath)
		t.Fatalf("task card merge browser did not preserve closed state during native mousedown: %s\n%s", releaseReady, data)
	}
	dispatchMouse("mouseReleased", map[string]any{})
	var tabReady string
	select {
	case tabReady = <-result:
	case <-time.After(15 * time.Second):
		tabReady = "fail:timeout waiting for hidden-positioning Tab boundary"
	}
	if tabReady != "tab-ready:" {
		data, _ := os.ReadFile(stderrPath)
		t.Fatalf("task card merge browser did not reach native Tab boundary: %s\n%s", tabReady, data)
	}
	dispatchCommand("Input.dispatchKeyEvent", map[string]any{"type": "keyDown", "key": "Tab", "code": "Tab", "windowsVirtualKeyCode": 9, "nativeVirtualKeyCode": 9})
	dispatchCommand("Input.dispatchKeyEvent", map[string]any{"type": "keyUp", "key": "Tab", "code": "Tab", "windowsVirtualKeyCode": 9, "nativeVirtualKeyCode": 9})
	point = readClickPoint("local-ready")
	clickPoint()
	point = readClickPoint("click-ready")
	clickPoint()

	var outcome string
	select {
	case outcome = <-result:
	case <-time.After(15 * time.Second):
		outcome = "fail:timeout"
	}
	if !strings.HasPrefix(outcome, "pass:") {
		data, _ := os.ReadFile(stderrPath)
		mu.Lock()
		state := fmt.Sprintf("option_gets=%d posts=%d board_refresh_started=%t", optionGets, posts, boardRefreshStarted)
		mu.Unlock()
		t.Fatalf("task card merge browser regression failed: %s (%s)\n%s", outcome, state, data)
	}
}

func TestBrowserFunctional_TaskAndAutomationCardKebabMenuRowHeightParityAndDropZoneGeometryInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmxJS, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatalf("read pinned HTMX fixture: %v", err)
	}

	project := models.Project{ID: "project-task-menu-browser", Name: "Task Menu Browser"}
	automationCards := []models.AutomationCard{{
		Automation: models.Automation{ID: "automation-menu-height-reference", Name: "Automation Menu Height Reference", LifecycleState: models.AutomationActive},
	}}
	base := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	tasks := make([]models.Task, 0, 7)
	for i := 0; i < 7; i++ {
		id := "edge-task-" + strconv.Itoa(i)
		title := "Edge Task " + strconv.Itoa(i)
		if i == 6 {
			id = "edge-last"
			title = "Bottom Edge Task"
		}
		tasks = append(tasks, models.Task{
			ID:           id,
			ProjectID:    project.ID,
			Title:        title,
			Category:     models.CategoryBacklog,
			Status:       models.StatusPending,
			CreatedAt:    base.Add(time.Duration(i) * time.Minute),
			UpdatedAt:    base.Add(time.Duration(i) * time.Minute),
			DisplayOrder: i,
		})
	}

	fixtureCSS := `<style>
	#kanban-board { display: grid; grid-template-columns: repeat(3, minmax(0, 260px)); gap: 16px; height: 300px; overflow: hidden; align-items: stretch; }
	.kanban-column { min-width: 0; height: 300px; display: flex; flex-direction: column; padding: 8px; border: 1px solid #ddd; border-radius: 8px; }
	.category-drop-zone, .task-drop-zone { position: relative; min-height: 0; flex: 1 1 auto; overflow-y: auto; padding: 4px; border: 1px dashed transparent; }
	.card { position: relative; height: 92px; margin-bottom: 8px; background: white; border: 1px solid #bbb; border-radius: 8px; }
	.card.overflow-visible, .overflow-visible { overflow: visible !important; }
	.card.overflow-hidden, .overflow-hidden { overflow: hidden !important; }
	.card-body { padding: 12px; padding-top: 48px; }
	.dropdown { position: relative; display: inline-block; }
	.card > .dropdown { position: absolute; top: 8px; right: 32px; z-index: 30; }
		.dropdown-content { display: none; position: absolute; top: 100%; right: 0; width: 208px; min-height: 120px; padding: 4px; transform: translateX(16px); background: white; border: 1px solid #333; border-radius: 6px; z-index: 100; }
		.dropdown:focus-within > .dropdown-content { display: block; }
		.dropdown.dropdown-top > .dropdown-content { top: auto; bottom: 100%; }
		[data-task-card-menu-trigger] + [data-kanban-menu-content] { overflow: visible; }
		[data-task-card-local-submenu] > ul, [data-task-card-github-submenu] > ul { display: none; position: absolute; right: 0; top: 100%; width: 224px; height: 220px; padding: 4px; background: white; border: 1px solid #333; z-index: 110; }
		[data-task-card-local-submenu] > ul { top: var(--task-card-local-submenu-top, 100%); max-height: var(--task-card-submenu-max-height, none); }
		[data-task-card-github-submenu] > ul { top: var(--task-card-github-submenu-top, 100%); max-height: var(--task-card-submenu-max-height, none); }
		[data-task-card-local-submenu]:focus-within > ul, [data-task-card-github-submenu]:focus-within > ul { display: block; }
	.btn { display: inline-flex; align-items: center; justify-content: center; width: 24px; height: 24px; }
	</style>`
	runner := `<script>
	window.addEventListener('DOMContentLoaded', function() {
	  function report(status, message) { return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method:'POST'}); }
	  function fail(message) { throw new Error(message); }
	  function frame() { return new Promise(function(resolve) { requestAnimationFrame(function() { requestAnimationFrame(resolve); }); }); }
	  window.addEventListener('error', function(event) { report('fail', String(event.error && event.error.stack || event.message)); });
	  (async function() {
	    var card = document.getElementById('task-edge-last');
	    if (!card) fail('missing bottom-edge task card');
	    var zone = card.closest('.category-drop-zone');
	    if (!zone) fail('missing task drop zone');
	    zone.scrollTop = zone.scrollHeight;
	    await frame();
		    var dropdown = card.querySelector('.dropdown');
		    var label = dropdown && dropdown.querySelector(':scope > button');
		    var menu = dropdown && dropdown.querySelector('.dropdown-content');
		    if (!dropdown || !label || !menu) fail('missing task card dropdown controls');
		    if (!card.classList.contains('overflow-visible')) fail('task card root does not opt out of overflow clipping');
		    label.focus();
		    label.click();
		    if (dropdown.getAttribute('data-kanban-menu-positioning') === 'true' && getComputedStyle(menu).visibility !== 'hidden') fail('first-open positioning phase painted a transparent menu layer');
		    var firstVisibleRect = null;
		    var firstVisibleMotion = null;
			    for (var revealFrame = 0; revealFrame < 12 && !firstVisibleRect; revealFrame++) {
			      if (dropdown.getAttribute('data-kanban-menu-positioning') !== 'true' && getComputedStyle(menu).visibility !== 'hidden' && parseFloat(getComputedStyle(menu).opacity) > 0) {
			        var visibleRect = menu.getBoundingClientRect();
			        var visibleStyle = getComputedStyle(menu);
			        firstVisibleRect = {left:visibleRect.left, top:visibleRect.top, right:visibleRect.right, bottom:visibleRect.bottom};
			        firstVisibleMotion = {animationName:visibleStyle.animationName, animationDuration:visibleStyle.animationDuration, transitionProperty:visibleStyle.transitionProperty, transitionDuration:visibleStyle.transitionDuration, activeAnimations:menu.getAnimations().filter(function(animation) { return animation.playState === 'running' || animation.playState === 'pending'; }).length};
			        break;
			      }
			      await new Promise(function(resolve) { requestAnimationFrame(resolve); });
			    }
		    await frame();
		    var zoneRect = zone.getBoundingClientRect();
		    var cardRect = card.getBoundingClientRect();
		    var menuRect = menu.getBoundingClientRect();
			    if (!firstVisibleRect) fail('menu open event did not expose initial geometry');
			    if (!firstVisibleMotion || firstVisibleMotion.animationName !== 'none' || firstVisibleMotion.activeAnimations !== 0 || firstVisibleMotion.transitionDuration.split(',').some(function(duration) { return parseFloat(duration) > 0; })) fail('first-open menu retained slide/fade motion: '+JSON.stringify(firstVisibleMotion));
			    if (Math.abs(firstVisibleRect.left-menuRect.left)>1 || Math.abs(firstVisibleRect.top-menuRect.top)>1) fail('first-open menu jumped from '+JSON.stringify(firstVisibleRect)+' to '+JSON.stringify({left:menuRect.left,top:menuRect.top,right:menuRect.right,bottom:menuRect.bottom}));
	    var visibleBottom = Math.min(window.innerHeight, zoneRect.bottom);
	    if (!dropdown.classList.contains('dropdown-top')) fail('bottom-edge dropdown did not switch to dropdown-top');
	    if (menuRect.bottom > visibleBottom + 1) fail('menu bottom is clipped by visible scroll boundary: menu=' + JSON.stringify({top:menuRect.top,bottom:menuRect.bottom}) + ' zone=' + JSON.stringify({top:zoneRect.top,bottom:zoneRect.bottom}));
	    if (menuRect.top >= cardRect.top) fail('menu did not render outside the card above its top edge');
		    var hitY = Math.min(menuRect.bottom - 8, cardRect.top - 8, zoneRect.bottom - 8);
		    if (hitY <= Math.max(menuRect.top, zoneRect.top)) fail('menu has no visible area outside the card');
		    var hit = document.elementFromPoint(menuRect.left + 12, hitY);
		    if (!hit || !menu.contains(hit)) fail('menu is not hit-testable outside the card bounds; geometry=' + JSON.stringify({menu:{left:menuRect.left,top:menuRect.top,right:menuRect.right,bottom:menuRect.bottom},zone:{left:zoneRect.left,top:zoneRect.top,right:zoneRect.right,bottom:zoneRect.bottom},card:{left:cardRect.left,top:cardRect.top,right:cardRect.right,bottom:cardRect.bottom},hitY:hitY}) + ' hit=' + (hit && hit.outerHTML));
		    // A menu taller than the visible column must scroll without moving its rows outside the popup.
		    var extraRow = document.createElement('li');
		    extraRow.style.minHeight = zoneRect.height + 'px';
		    menu.appendChild(extraRow);
		    if (menu.getBoundingClientRect().bottom > visibleBottom + 1) fail('tall menu escaped the visible scroll boundary');
		    menu.scrollTop = menu.scrollHeight;
		    if (!menu.scrollTop || getComputedStyle(menu).overflowY !== 'auto') fail('tall menu cannot scroll to the last action');
		    extraRow.remove();
		    menu.scrollTop = 0;
		    var local = menu.querySelector('[data-task-card-local-submenu]');
		    var localTrigger = local && local.querySelector(':scope > button');
		    var localPanel = local && local.querySelector(':scope > ul');
		    if (!localTrigger || !localPanel) fail('missing Local submenu controls');
		    localTrigger.focus();localTrigger.click();
		    await frame();
		    localPanel = document.querySelector('[data-menu-submenu-portaled="true"]');
		    if (!localPanel) fail('Local submenu did not create a portaled interaction panel');
		    var localRect = localPanel.getBoundingClientRect();
		    if (localRect.top < zoneRect.top - 1 || localRect.bottom > zoneRect.bottom + 1) fail('Local submenu is clipped by the task scroll boundary: submenu=' + JSON.stringify({top:localRect.top,bottom:localRect.bottom}) + ' zone=' + JSON.stringify({top:zoneRect.top,bottom:zoneRect.bottom}));
			    var localAction = localPanel.querySelector('[data-task-card-merge-action]:not([disabled])');
			    if (!localAction) fail('missing enabled Local action for hit test');
			    var actionRect = localAction.getBoundingClientRect();
			    var localHit = document.elementFromPoint(actionRect.left + actionRect.width / 2, actionRect.top + actionRect.height / 2);
			    if (!localHit || !localAction.contains(localHit)) fail('Local submenu action is not hit-testable inside the task scroll boundary; submenu=' + JSON.stringify({left:localRect.left,top:localRect.top,right:localRect.right,bottom:localRect.bottom}) + ' action=' + JSON.stringify({left:actionRect.left,top:actionRect.top,right:actionRect.right,bottom:actionRect.bottom}) + ' columnZ=' + getComputedStyle(card.closest('.kanban-column')).zIndex + ' columnOpen=' + card.closest('.kanban-column').getAttribute('data-kanban-menu-column-open') + ' panelZ=' + getComputedStyle(localPanel).zIndex + ' hit=' + (localHit && localHit.outerHTML));
			    var taskEdit = menu.querySelector(':scope > li > a[hx-get]');
			    var github = menu.querySelector('[data-task-card-github-submenu]');
			    var githubTrigger = github && github.querySelector(':scope > button');
			    if (!taskEdit || !githubTrigger) fail('missing task menu rows for automation height parity');
			    var taskHeights = {edit:taskEdit.getBoundingClientRect().height,local:localTrigger.getBoundingClientRect().height,github:githubTrigger.getBoundingClientRect().height,merge:localAction.getBoundingClientRect().height};
			    githubTrigger.focus();githubTrigger.click();
			    await frame();
			    var githubPanel = Array.from(document.querySelectorAll('[data-menu-submenu-portaled="true"]')).find(function(panel){return !!panel.querySelector('[data-task-card-pr-action]')});
			    var prAction = githubPanel && githubPanel.querySelector('[data-task-card-pr-action]');
			    if (!prAction) fail('missing task PR action for automation height parity');
			    taskHeights.pr = prAction.getBoundingClientRect().height;
			    var automationEdit = document.querySelector('[data-automation-card-edit="automation-menu-height-reference"]');
			    var automationDropdown = automationEdit && automationEdit.closest('.dropdown');
			    var automationTrigger = automationDropdown && automationDropdown.querySelector(':scope > button');
			    if (!automationEdit || !automationTrigger) fail('missing rendered automation menu reference action');
			    document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
			    automationTrigger.focus();
			    automationTrigger.click();
			    await frame();
				    var automationHeight = automationEdit.getBoundingClientRect().height;
				    Object.keys(taskHeights).forEach(function(key){if(Math.abs(taskHeights[key]-automationHeight)>1)fail('task '+key+' row height '+taskHeights[key]+' does not match automation row height '+automationHeight)});
				    for (var columnKey of ['column-backlog','column-completed']) {
				      var columnDropdown = document.querySelector('[data-kanban-menu-key="'+columnKey+'"]');
				      var columnTrigger = columnDropdown && columnDropdown.querySelector(':scope > [data-kanban-menu-trigger]');
				      var columnMenu = columnDropdown && columnDropdown.querySelector(':scope > [data-kanban-menu-content]');
				      if (!columnTrigger || !columnMenu) fail('missing '+columnKey+' drop-zone menu');
				      document.activeElement.dispatchEvent(new KeyboardEvent('keydown',{key:'Escape',bubbles:true}));
				      columnTrigger.focus();
				      if(columnTrigger.getAttribute('aria-expanded')==='true')fail('focus alone opened '+columnKey);
				      columnTrigger.click();
				      if(columnTrigger.getAttribute('aria-expanded')!=='true')fail('click did not open '+columnKey);
				      await frame();
				      var columnActions = Array.from(columnMenu.querySelectorAll(':scope > li > button'));
				      if (!columnActions.length) fail('missing '+columnKey+' drop-zone actions');
				      columnActions.forEach(function(action){var height=action.getBoundingClientRect().height;if(Math.abs(height-automationHeight)>1)fail(columnKey+' row "'+action.textContent.trim()+'" height '+height+' does not match automation row height '+automationHeight)});
				    }
				    await report('pass', '');		  })().catch(function(error) { report('fail', String(error && error.stack || error)); });	});
	</script>`

	browserResult := make(chan string, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmxJS)
		case "/tasks":
			var out bytes.Buffer
			menuStates := map[string]components.TaskCardMergeMenuState{
				"edge-last": {LocalEligible: true, FastForwardEligible: true, RebaseEligible: true, PullEligible: true, TargetBranch: "main"},
			}
			if err := Tasks([]models.Project{project}, &project, tasks, nil, nil, "created_asc", "completed_desc", menuStates).Render(context.Background(), &out); err != nil {
				t.Fatalf("render Tasks page: %v", err)
			}
			var automationOut bytes.Buffer
			if err := AutomationsContent(automationCards, project.ID).Render(context.Background(), &automationOut); err != nil {
				t.Fatalf("render Automation menu height reference: %v", err)
			}
			page := strings.Replace(out.String(), static.URL("vendor/htmx.min.js"), "/htmx-2.0.11.min.js", 1)
			page = strings.Replace(page, "</body>", automationOut.String()+"</body>", 1)
			page = strings.Replace(page, "</head>", fixtureCSS+runner+"</head>", 1)
			_, _ = w.Write([]byte(page))
		case "/browser-result":
			browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stderrPath := filepath.Join(t.TempDir(), "tasks-menu-browser.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer",
		"--disable-dev-shm-usage", "--disable-background-networking", "--disable-background-timer-throttling",
		"--no-first-run", "--no-default-browser-check", "--window-size=900,520",
		server.URL+"/tasks?project_id="+project.ID,
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome: %v", err)
	}
	var outcome string
	select {
	case outcome = <-browserResult:
	case <-time.After(15 * time.Second):
		outcome = "fail:timed out waiting for browser result"
	}
	stopBrowserProcess(cmd)
	if !strings.HasPrefix(outcome, "pass:") {
		stderr, _ := os.ReadFile(stderrPath)
		t.Fatalf("Task card menu browser regression failed: %s\nChrome:\n%s", outcome, strings.TrimSpace(string(stderr)))
	}
}
func TestBrowserFunctional_TaskBoardDeleteAllConfirmationFlowInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmxJS, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatalf("read pinned HTMX fixture: %v", err)
	}

	project := models.Project{ID: "project-task-delete-modal", Name: "Task Delete Modal"}
	otherProject := models.Project{ID: "project-task-delete-foreign", Name: "Foreign Project"}
	base := time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC)
	initialTasks := []models.Task{
		{ID: "completed-one", ProjectID: project.ID, Title: "Completed One", Category: models.CategoryCompleted, Status: models.StatusCompleted, CreatedAt: base, UpdatedAt: base},
		{ID: "completed-two", ProjectID: project.ID, Title: "Completed Two", Category: models.CategoryCompleted, Status: models.StatusCompleted, CreatedAt: base.Add(time.Minute), UpdatedAt: base.Add(time.Minute)},
		{ID: "backlog-one", ProjectID: project.ID, Title: "Backlog One", Category: models.CategoryBacklog, Status: models.StatusPending, CreatedAt: base, UpdatedAt: base},
		{ID: "foreign-completed", ProjectID: otherProject.ID, Title: "Foreign Completed", Category: models.CategoryCompleted, Status: models.StatusCompleted, CreatedAt: base, UpdatedAt: base},
		{ID: "foreign-backlog", ProjectID: otherProject.ID, Title: "Foreign Backlog", Category: models.CategoryBacklog, Status: models.StatusPending, CreatedAt: base, UpdatedAt: base},
	}
	var mu sync.Mutex
	tasks := append([]models.Task(nil), initialTasks...)
	failNextCompletedDelete := true
	deleteRequests := 0

	projectTasks := func() []models.Task {
		mu.Lock()
		defer mu.Unlock()
		out := make([]models.Task, 0, len(tasks))
		for _, task := range tasks {
			if task.ProjectID == project.ID {
				out = append(out, task)
			}
		}
		return out
	}
	renderBoard := func() string {
		var out bytes.Buffer
		if err := components.KanbanBoard(projectTasks(), project.ID, "created_desc", "completed_desc", nil, nil).Render(context.Background(), &out); err != nil {
			t.Fatalf("render delete-all board: %v", err)
		}
		return out.String()
	}
	renderPage := func() string {
		var out bytes.Buffer
		if err := Tasks([]models.Project{project}, &project, projectTasks(), nil, nil, "created_desc", "completed_desc").Render(context.Background(), &out); err != nil {
			t.Fatalf("render delete-all page: %v", err)
		}
		return out.String()
	}
	state := func() string {
		mu.Lock()
		defer mu.Unlock()
		counts := map[string]int{}
		for _, task := range tasks {
			key := task.ProjectID + "-" + string(task.Category)
			counts[key]++
		}
		return "project-completed=" + strconv.Itoa(counts[project.ID+"-completed"]) +
			";project-backlog=" + strconv.Itoa(counts[project.ID+"-backlog"]) +
			";foreign-completed=" + strconv.Itoa(counts[otherProject.ID+"-completed"]) +
			";foreign-backlog=" + strconv.Itoa(counts[otherProject.ID+"-backlog"]) +
			";requests=" + strconv.Itoa(deleteRequests)
	}

	fixtureCSS := `<style>
.dropdown { position: relative; }
.dropdown-content { display: none; }
.dropdown:focus-within > .dropdown-content { display: block; }
dialog:not([open]) { display: none; }
.modal-action { display: flex; gap: 8px; }
</style>`
	runner := `<script>
window.addEventListener('DOMContentLoaded', function() {
  function report(status, message) { return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method:'POST'}); }
  function fail(message) { throw new Error(message); }
  function waitFor(check, label) {
    var started = performance.now();
    return new Promise(function(resolve, reject) {
      function poll() {
        try { if (check()) return resolve(); } catch (error) { return reject(error); }
        if (performance.now() - started > 8000) return reject(new Error('timed out waiting for ' + label));
        setTimeout(poll, 10);
      }
      poll();
    });
  }
  function currentState() { return fetch('/browser-state').then(function(response) { return response.text(); }); }
  function action(category) {
    return document.querySelector('button[data-kanban-action="delete"][data-column="' + category + '"]');
  }
  function openAction(category) {
    var button = action(category);
    if (!button) fail('missing ' + category + ' Delete All action');
    var dropdown = button.closest('.dropdown');
    var menuTrigger = dropdown && dropdown.querySelector(':scope > button');
    if (!menuTrigger) fail('missing ' + category + ' dropzone menu trigger');
    menuTrigger.focus();
    menuTrigger.click();
    button.focus();
    button.click();
    return button;
  }
  function modalCancel(modal) { return modal.querySelector('.modal-action button:not(.btn-error)'); }
  function modalConfirm(modal) { return modal.querySelector('.modal-action button.btn-error'); }
  function assertDropzoneMenuClosed(button, label) {
    var dropdown = button && button.closest('.dropdown');
    var menu = dropdown && dropdown.querySelector('.dropdown-content');
    if (!dropdown || !menu) fail('missing ' + label + ' dropzone menu');
    if (menu.getClientRects().length) fail(label + ' confirmation reopened the dropzone menu');
    if (dropdown.contains(document.activeElement)) fail(label + ' confirmation restored focus into the closed dropzone menu');
  }
  window.addEventListener('error', function(event) { report('fail', String(event.error && event.error.stack || event.message)); });
  (async function() {
    await waitFor(function() { return window.htmx && action('completed') && action('backlog'); }, 'task-board delete controls');
    htmx.process(document.body);
    var modal = document.getElementById('delete_all_tasks_confirm_modal');
    if (!modal) fail('missing shared delete-all confirmation modal');
    if (window.innerWidth <= 500) {
      var modalRect = modal.getBoundingClientRect();
      if (Math.abs(modalRect.width - window.innerWidth) > 1) fail('mobile confirmation modal is not viewport width: ' + modalRect.width + ' vs ' + window.innerWidth);
    }
    var initialState = await currentState();
    var completedAction = openAction('completed');
    await waitFor(function() { return modal.open; }, 'completed confirmation modal');
    if (modal.querySelector('#delete_all_tasks_confirm_name').textContent !== '2 tasks') fail('completed confirmation name was not rendered');
    var cancel = modalCancel(modal);
    var confirm = modalConfirm(modal);
    if (!cancel || !confirm) fail('shared confirmation modal is missing semantic actions');
    if (document.activeElement !== cancel) fail('opening confirmation did not focus Cancel');
    if ((await currentState()) !== initialState) fail('opening confirmation deleted tasks before explicit confirmation');
    cancel.click();
    await waitFor(function() { return !modal.open; }, 'cancel close');
    await new Promise(function(resolve) { setTimeout(resolve, 50); });
    var completedMenuTrigger = completedAction.closest('.dropdown').querySelector(':scope > button');
    if (document.activeElement !== completedMenuTrigger) fail('cancel focus restoration active=' + (document.activeElement && document.activeElement.outerHTML || 'none'));
    if ((await currentState()) !== initialState) fail('cancelling confirmation changed task state');

    completedAction = openAction('completed');
    await waitFor(function() { return modal.open; }, 'Escape confirmation modal');
    cancel = modalCancel(modal);
    cancel.dispatchEvent(new KeyboardEvent('keydown', {bubbles:true, cancelable:true, key:'Escape'}));
    completedMenuTrigger = completedAction.closest('.dropdown').querySelector(':scope > button');
    await waitFor(function() { return !modal.open && document.activeElement === completedMenuTrigger; }, 'Escape close and focus restoration');
    if ((await currentState()) !== initialState) fail('Escape cancellation changed task state');

    completedAction = openAction('completed');
    await waitFor(function() { return modal.open; }, 'failed completed confirmation modal');
    confirm = modalConfirm(modal);
    confirm.focus();
    confirm.click();
    confirm.click();
    await new Promise(function(resolve) { setTimeout(resolve, 50); });
    assertDropzoneMenuClosed(completedAction, 'failed delete');
    await waitFor(function() { return !window.kanbanBatchRunning; }, 'failed delete request completion');
    if (modal.open) fail('failed delete request left confirmation modal open');
    if (document.getElementById('task-completed-one') === null) fail('failed delete request removed a task');
    var failedState = await currentState();
    if (failedState !== 'project-completed=2;project-backlog=1;foreign-completed=1;foreign-backlog=1;requests=2') fail('failed delete state was unexpected: ' + failedState);

    completedAction = openAction('completed');
    await waitFor(function() { return modal.open; }, 'retry completed confirmation modal');
    confirm = modalConfirm(modal);
    confirm.focus();
    confirm.click();
    confirm.click();
    await waitFor(function() { return !document.getElementById('task-completed-one') && document.querySelector('[data-category="completed"] .text-center'); }, 'successful completed board refresh');
    var completedState = await currentState();
    if (completedState !== 'project-completed=0;project-backlog=1;foreign-completed=1;foreign-backlog=1;requests=4') fail('successful completed delete state was unexpected: ' + completedState);

    var backlogAction = openAction('backlog');
    await waitFor(function() { return modal.open; }, 'backlog confirmation modal');
    if (modal.querySelector('#delete_all_tasks_confirm_name').textContent !== '1 tasks') fail('backlog confirmation name was not rendered');
    modalCancel(modal).click();
    var backlogMenuTrigger = backlogAction.closest('.dropdown').querySelector(':scope > button');
    await waitFor(function() { return !modal.open && document.activeElement === backlogMenuTrigger; }, 'backlog cancel focus restoration');
    backlogAction = openAction('backlog');
    await waitFor(function() { return modal.open; }, 'backlog confirmation retry');
    confirm = modalConfirm(modal);
    confirm.focus();
    confirm.click();
    confirm.click();
    await waitFor(function() { return !document.getElementById('task-backlog-one') && document.querySelector('[data-category="backlog"] .text-center'); }, 'successful backlog board refresh');
    var finalState = await currentState();
    if (finalState !== 'project-completed=0;project-backlog=0;foreign-completed=1;foreign-backlog=1;requests=5') fail('successful backlog delete state was unexpected: ' + finalState);
    await report('pass', 'delete-all confirmation flow');
  })().catch(function(error) { report('fail', String(error && error.stack || error)); });
});
</script>`

	browserResult := make(chan string, 4)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch {
		case r.URL.Path == "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmxJS)
		case r.URL.Path == "/tasks" && r.Method == http.MethodGet:
			if r.Header.Get("HX-Request") == "true" {
				_, _ = w.Write([]byte(renderBoard()))
				return
			}
			page := strings.Replace(renderPage(), static.URL("vendor/htmx.min.js"), "/htmx-2.0.11.min.js", 1)
			page = strings.Replace(page, "</head>", fixtureCSS+runner+"</head>", 1)
			_, _ = w.Write([]byte(page))
		case strings.HasPrefix(r.URL.Path, "/tasks/") && r.Method == http.MethodDelete:
			mu.Lock()
			deleteRequests++
			taskID := strings.TrimPrefix(r.URL.Path, "/tasks/")
			if r.URL.Query().Get("project_id") != project.ID {
				mu.Unlock()
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte("wrong project"))
				return
			}
			if strings.HasPrefix(taskID, "completed") && failNextCompletedDelete {
				if deleteRequests == 2 {
					failNextCompletedDelete = false
				}
				mu.Unlock()
				time.Sleep(150 * time.Millisecond)
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("delete failed"))
				return
			}
			remaining := tasks[:0]
			for _, task := range tasks {
				if task.ProjectID != project.ID || task.ID != taskID {
					remaining = append(remaining, task)
				}
			}
			tasks = remaining
			mu.Unlock()
			_, _ = w.Write([]byte(renderBoard()))
		case r.URL.Path == "/browser-state":
			_, _ = w.Write([]byte(state()))
		case r.URL.Path == "/browser-result":
			browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stderrPath := filepath.Join(t.TempDir(), "tasks-delete-all-browser.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer",
		"--disable-dev-shm-usage", "--disable-background-networking", "--disable-background-timer-throttling",
		"--no-first-run", "--no-default-browser-check", "--window-size=1280,900",
		server.URL+"/tasks?project_id="+project.ID,
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome: %v", err)
	}
	var outcome string
	select {
	case outcome = <-browserResult:
	case <-time.After(30 * time.Second):
		outcome = "fail:timed out waiting for browser result"
	}
	stopBrowserProcess(cmd)
	if !strings.HasPrefix(outcome, "pass:") {
		stderr, _ := os.ReadFile(stderrPath)
		mu.Lock()
		requestCount := deleteRequests
		mu.Unlock()
		t.Fatalf("Task-board delete-all browser regression failed: %s (delete requests=%d)\nChrome:\n%s", outcome, requestCount, strings.TrimSpace(string(stderr)))
	}
}

func TestBrowserFunctional_TaskBoardDeleteAllConfirmationResponsiveInChrome(t *testing.T) {
	chrome := chatNavigationChromePath(t)
	htmxJS, err := os.ReadFile(filepath.Join("..", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatalf("read pinned HTMX fixture: %v", err)
	}

	project := models.Project{ID: "project-task-delete-mobile", Name: "Task Delete Mobile"}
	tasks := []models.Task{{
		ID:        "mobile-completed",
		ProjectID: project.ID,
		Title:     "Mobile Completed",
		Category:  models.CategoryCompleted,
		Status:    models.StatusCompleted,
		CreatedAt: time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC),
		UpdatedAt: time.Date(2026, time.January, 1, 12, 0, 0, 0, time.UTC),
	}}
	var browserResult = make(chan string, 2)
	fixtureCSS := `<style>
.dropdown { position: relative; }
.dropdown-content { display: none; }
.dropdown:focus-within > .dropdown-content { display: block; }
dialog:not([open]) { display: none; }
.modal-action { display: flex; gap: 8px; }
</style>`
	runner := `<script>
window.addEventListener('DOMContentLoaded', function() {
  function report(status, message) { return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method:'POST'}); }
  function fail(message) { throw new Error(message); }
  function waitFor(check, label) {
    var started = performance.now();
    return new Promise(function(resolve, reject) {
      function poll() {
        try { if (check()) return resolve(); } catch (error) { return reject(error); }
        if (performance.now() - started > 8000) return reject(new Error('timed out waiting for ' + label));
        setTimeout(poll, 10);
      }
      poll();
    });
  }
  (async function() {
    await waitFor(function() { return window.htmx && document.querySelector('button[data-kanban-action="delete"][data-column="completed"]'); }, 'mobile task-board delete control');
    htmx.process(document.body);
    if (window.innerWidth > 500) fail('mobile regression ran at desktop width: ' + window.innerWidth);
    var modal = document.getElementById('delete_all_tasks_confirm_modal');
    var action = document.querySelector('button[data-kanban-action="delete"][data-column="completed"]');
    var menuTrigger = action && action.closest('.dropdown').querySelector(':scope > button');
    if (!modal || !action || !menuTrigger) fail('mobile confirmation controls are missing');
    menuTrigger.focus();
    menuTrigger.click();
    action.focus();
    action.click();
    await waitFor(function() { return modal.open; }, 'mobile confirmation modal');
    var modalRect = modal.getBoundingClientRect();
    var modalBox = modal.querySelector('.modal-box');
    var modalBoxRect = modalBox.getBoundingClientRect();
    var renderedViewportWidth = document.body.getBoundingClientRect().width;
    if (Math.abs(modalRect.width - renderedViewportWidth) > 1 || Math.abs(modalBoxRect.width - renderedViewportWidth) > 1) fail('mobile confirmation is not rendered viewport width: dialog=' + modalRect.width + ' box=' + modalBoxRect.width + ' viewport=' + renderedViewportWidth);
    var cancel = modal.querySelector('.modal-action button:not(.btn-error)');
    if (!cancel || document.activeElement !== cancel) fail('mobile confirmation did not focus Cancel');
    cancel.click();
    await waitFor(function() { return !modal.open && document.activeElement === menuTrigger; }, 'mobile cancellation focus restoration');
    await report('pass', 'mobile delete-all confirmation');
  })().catch(function(error) { report('fail', String(error && error.stack || error)); });
});
</script>`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if static.ServeAsset(w, r) {
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		switch r.URL.Path {
		case "/htmx-2.0.11.min.js":
			w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
			_, _ = w.Write(htmxJS)
		case "/tasks":
			var out bytes.Buffer
			if err := Tasks([]models.Project{project}, &project, tasks, nil, nil, "created_desc", "completed_desc").Render(context.Background(), &out); err != nil {
				t.Fatalf("render mobile delete-all page: %v", err)
			}
			page := strings.Replace(out.String(), static.URL("vendor/htmx.min.js"), "/htmx-2.0.11.min.js", 1)
			page = strings.Replace(page, "</head>", fixtureCSS+runner+"</head>", 1)
			_, _ = w.Write([]byte(page))
		case "/browser-result":
			browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	stderrPath := filepath.Join(t.TempDir(), "tasks-delete-all-mobile-browser.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	defer stderrFile.Close()
	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer",
		"--disable-dev-shm-usage", "--disable-background-networking", "--disable-background-timer-throttling",
		"--no-first-run", "--no-default-browser-check", "--window-size=375,667",
		server.URL+"/tasks?project_id="+project.ID,
	)
	cmd.Stderr = stderrFile
	if err := startBrowserProcess(t, cmd); err != nil {
		t.Fatalf("start Chrome: %v", err)
	}
	var outcome string
	select {
	case outcome = <-browserResult:
	case <-time.After(30 * time.Second):
		outcome = "fail: timed out waiting for browser result"
	}
	stopBrowserProcess(cmd)
	if !strings.HasPrefix(outcome, "pass:") {
		stderr, _ := os.ReadFile(stderrPath)
		t.Fatalf("Task-board delete-all mobile browser regression failed: %s\nChrome:\n%s", outcome, strings.TrimSpace(string(stderr)))
	}
}

func themeLayer(id string) string {
	if id == "openvibely-dark" || id == "openvibely-light" {
		return "native"
	}
	return "custom"
}
