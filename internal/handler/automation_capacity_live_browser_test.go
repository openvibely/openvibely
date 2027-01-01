package handler

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/web/static"
	"github.com/openvibely/openvibely/web/templates/components"
	"github.com/openvibely/openvibely/web/templates/pages"
)

func bootstrapBrowserRequest(next echo.HandlerFunc) echo.HandlerFunc {
	return func(c echo.Context) error {
		c.SetRequest(bootstrapRequest(c.Request()))
		return next(c)
	}
}

func TestBrowserFunctional_AutomationClaimsRefreshCapacityQueuedBoardThroughLiveEventsInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping browser regression in short mode")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome/Chromium executable not found")
	}
	htmxJS, err := os.ReadFile(filepath.Join("..", "..", "web", "templates", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatalf("read pinned HTMX fixture: %v", err)
	}

	for _, trigger := range []string{"scheduled", "manual"} {
		t.Run(trigger, func(t *testing.T) {
			broadcaster := events.NewBroadcaster()
			stores := teststores.New(t, teststores.WithBroadcaster(broadcaster))
			tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true, broadcaster: broadcaster}), stores)
			ctx := testOrgContext(t)
			automationRepo := tc.stores.Automations

			project := models.Project{Name: "Automation " + trigger + " live board"}
			if err := tc.projectRepo.Create(ctx, &project); err != nil {
				t.Fatalf("create project: %v", err)
			}
			automationTask := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, project.ID, "Capacity queued "+trigger+" Automation", models.CategoryScheduled)
			due := time.Now().UTC().Add(-time.Minute)
			schedule := models.Schedule{TaskID: automationTask.ID, RunAt: due, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true, NextRun: &due}
			if err := tc.scheduleRepo.Create(ctx, &schedule); err != nil {
				t.Fatalf("create Automation schedule: %v", err)
			}
			definition, _, err := service.NewAutomationRegistrationService(automationRepo, service.NewAutomationAdapterRegistry()).Register(ctx, service.AutomationRegistrationRequest{
				ProjectID:  project.ID,
				AdapterKey: service.AutomationAdapterNativeSDLC,
				StableKey:  "native-sdlc/live-board-" + trigger,
				Resources: []models.AutomationResourceBinding{
					{NodeKey: "vision_suggestions", ResourceType: "task", ResourceID: automationTask.ID},
					{NodeKey: "vision_suggestions", ResourceType: "schedule", ResourceID: schedule.ID},
				},
			})
			if err != nil {
				t.Fatalf("register Automation: %v", err)
			}

			decoy := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, project.ID, "Project-scoped decoy", models.CategoryScheduled)
			ordinary := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, project.ID, "Ordinary future schedule", models.CategoryScheduled)
			failed := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, project.ID, "Terminal failed Automation", models.CategoryCompleted)
			if err := stores.Fixtures.SetTaskStatus(ctx, failed.ID, models.StatusFailed); err != nil {
				t.Fatalf("terminalize failed fixture: %v", err)
			}
			if err := stores.Fixtures.SetTaskCompletedAt(ctx, failed.ID, time.Now().UTC()); err != nil {
				t.Fatal(err)
			}
			cancelled := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, project.ID, "Terminal cancelled Automation", models.CategoryBacklog)
			if err := stores.Fixtures.SetTaskStatus(ctx, cancelled.ID, models.StatusCancelled); err != nil {
				t.Fatalf("terminalize cancelled fixture: %v", err)
			}

			createTask(t, tc.handler, project.ID, "First survivor", func(task *models.Task) {
				task.Category, task.ParentTaskID = models.CategoryBacklog, &cancelled.ID
			})
			sidebarTask := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, project.ID, "Second survivor", models.CategoryBacklog)

			var boardRefreshes atomic.Int32
			muxSidebar := func(w http.ResponseWriter, r *http.Request) {
				boardRefreshes.Add(1)
				w.WriteHeader(http.StatusNoContent)
			}
			browserResult := make(chan string, 4)
			runner := automationLiveBoardBrowserRunner(automationTask.ID, decoy.ID, ordinary.ID, failed.ID, cancelled.ID, trigger == "manual")
			e := echo.New()
			// Another tab can change the startup project before the menu action.
			if err := tc.handler.settingsRepo.Set(preferenceOwnerContext(t), uiPreferenceSelectedProjectIDKey, "default"); err != nil {
				t.Fatal(err)
			}
			e.Use(bootstrapBrowserRequest)
			e.GET("/events/ws", tc.handler.LiveWebSocket)
			mux := http.NewServeMux()
			mux.Handle(static.Prefix, static.Handler())
			mux.Handle("/events/ws", e)
			mux.HandleFunc("POST /purge-parent", func(w http.ResponseWriter, r *http.Request) {
				if err := tc.handler.taskSvc.PurgeTask(ctx, cancelled.ID); err != nil {
					http.Error(w, err.Error(), http.StatusConflict)
					return
				}
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("/htmx-2.0.11.min.js", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
				_, _ = w.Write(htmxJS)
			})
			mux.HandleFunc("/tasks/sidebar", muxSidebar)
			e.PATCH("/tasks/batch-category", tc.handler.BatchUpdateTaskCategory)
			mux.Handle("/tasks/batch-category", e)
			e.POST("/tasks/backlog/sort", tc.handler.SetBacklogSort)
			e.POST("/tasks/completed/sort", tc.handler.SetCompletedSort)
			mux.Handle("/tasks/backlog/sort", e)
			mux.Handle("/tasks/completed/sort", e)
			for _, action := range []string{"pin", "unpin", "archive"} {
				e.POST("/tasks/:taskId/"+action, tc.handler.taskLifecycle(action, false), tc.handler.taskProjectBoundary)
				mux.Handle("/tasks/"+failed.ID+"/"+action, e)
			}
			e.POST("/tasks/:taskId/cancel", tc.handler.CancelTask)
			mux.Handle("/tasks/"+failed.ID+"/cancel", e)
			e.DELETE("/tasks/:taskId", tc.handler.DeleteTask, tc.handler.taskProjectBoundary)
			mux.Handle("/tasks/"+cancelled.ID, e)
			mux.Handle("/tasks/"+sidebarTask.ID, e)
			var optionLoads atomic.Int32
			mux.HandleFunc("/tasks/"+failed.ID+"/card/merge-options", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprintf(w, `<li data-options-load="%d"><button>Create PR</button></li>`, optionLoads.Add(1))
			})
			mux.HandleFunc("/rename-view", func(w http.ResponseWriter, r *http.Request) {
				task, err := tc.taskRepo.GetByID(ctx, failed.ID)
				if err == nil {
					task.Title = "Renamed with menu open"
					err = tc.taskRepo.Update(ctx, task)
				}
				if err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				w.WriteHeader(204)
			})
			mux.HandleFunc("/merge-view", func(w http.ResponseWriter, r *http.Request) {
				if err := stores.Fixtures.SetTaskStatus(ctx, failed.ID, models.StatusCompleted); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				if err := tc.taskRepo.UpdateMergeStatus(ctx, failed.ID, models.MergeStatusMerged); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				broadcaster.Publish(events.TaskEvent{Type: events.TaskMerged, TaskID: failed.ID, ProjectID: project.ID, Status: "completed", Merge: &events.MergeNotification{ConfirmationKey: "once", Method: "ff", TargetBranch: "main", MergeRevision: 10}})
				w.WriteHeader(204)
			})
			mux.HandleFunc("/follow-up-view", func(w http.ResponseWriter, r *http.Request) {
				if err := stores.Fixtures.SetTaskStatus(ctx, failed.ID, models.StatusRunning); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				if err := tc.taskRepo.UpdateMergeStatus(ctx, failed.ID, models.MergeStatusPending); err != nil {
					http.Error(w, err.Error(), 500)
					return
				}
				w.WriteHeader(204)
			})
			mux.HandleFunc("/foreign-event", func(w http.ResponseWriter, _ *http.Request) {
				if err := stores.Fixtures.SetTaskCategory(ctx, decoy.ID, models.CategoryActive); err != nil {
					t.Fatalf("make decoy board-visible: %v", err)
				}
				broadcaster.Publish(events.TaskEvent{Type: events.TaskBoardUpdated, ProjectID: "foreign-project", TaskID: decoy.ID})
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("/claim", func(w http.ResponseWriter, _ *http.Request) {
				// Only the matching project event should reveal the decoy.
				broadcaster.Publish(events.TaskEvent{Type: events.TaskProjectionChanged, ProjectID: project.ID, TaskID: decoy.ID})
				now := time.Now().UTC()
				switch trigger {
				case "scheduled":
					stored, err := tc.scheduleRepo.GetByID(ctx, schedule.ID)
					if err != nil || stored == nil {
						t.Fatalf("load scheduled claim fixture: %#v, %v", stored, err)
					}
					if _, dispatch, err := automationRepo.ClaimScheduledOccurrence(ctx, *stored, now, stored.ComputeNextRun(now)); err != nil || dispatch == nil {
						t.Fatalf("claim scheduled occurrence: %#v, %v", dispatch, err)
					}
				case "manual":
					if _, dispatches, err := automationRepo.ClaimManualAutomationRun(ctx, project.ID, definition.Automation.ID, now); err != nil || len(dispatches) != 1 {
						t.Fatalf("claim manual run: %#v, %v", dispatches, err)
					}
				}
				w.WriteHeader(http.StatusNoContent)
			})
			mux.HandleFunc("/tasks", func(w http.ResponseWriter, r *http.Request) {
				tasks, err := tc.taskRepo.ListBoardByProjectWithCategorySorts(bootstrapRequest(r).Context(), project.ID, "", "created_desc", "completed_desc")
				if err != nil {
					t.Fatalf("list authoritative board: %v", err)
				}
				var out bytes.Buffer
				if r.Header.Get("HX-Request") != "" {
					boardRefreshes.Add(1)
					err = components.KanbanBoard(tasks, project.ID, "created_desc", "completed_desc", nil, nil).Render(r.Context(), &out)
				} else {
					err = pages.Tasks([]models.Project{project}, &project, tasks, nil, nil, "created_desc", "completed_desc").Render(r.Context(), &out)
				}
				if err != nil {
					t.Fatalf("render authoritative board: %v", err)
				}
				page := strings.Replace(out.String(), static.URL("vendor/htmx.min.js"), "/htmx-2.0.11.min.js", 1)
				if r.Header.Get("HX-Request") == "" {
					page = strings.Replace(page, "</head>", runner+"</head>", 1)
				}
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = w.Write([]byte(page))
			})
			mux.HandleFunc("/browser-result", func(w http.ResponseWriter, r *http.Request) {
				browserResult <- r.URL.Query().Get("status") + ":" + r.URL.Query().Get("message")
				w.WriteHeader(http.StatusNoContent)
			})

			server := httptest.NewServer(mux)
			defer server.Close()
			stderrPath := filepath.Join(t.TempDir(), "automation-live-board.stderr")
			stderrFile, err := os.Create(stderrPath)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(chrome,
				"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer", "--disable-dev-shm-usage",
				"--disable-background-networking", "--disable-background-timer-throttling", "--no-first-run", "--no-default-browser-check",
				"--window-size=1280,900", server.URL+"/tasks?project_id="+project.ID,
			)
			cmd.Stderr = stderrFile
			if err := startHandlerBrowserProcess(t, cmd); err != nil {
				_ = stderrFile.Close()
				t.Fatalf("start Chrome: %v", err)
			}
			var outcome string
			select {
			case outcome = <-browserResult:
			// A saturated hosted runner can spend close to 20 seconds starting
			// Chrome and establishing the shared SSE connection. The in-page
			// waits retain tighter behavioral deadlines once the browser is ready.
			case <-time.After(45 * time.Second):
				outcome = "fail:timed out waiting for browser result"
			}
			stopHandlerBrowserProcess(t, cmd)
			_ = stderrFile.Close()
			if !strings.HasPrefix(outcome, "pass:") {
				stderr, _ := os.ReadFile(stderrPath)
				t.Fatalf("%s live-board browser regression failed: %s\nChrome:\n%s", trigger, outcome, strings.TrimSpace(string(stderr)))
			}
			if boardRefreshes.Load() != 0 {
				t.Fatalf("authoritative board refreshes = %d, want no HTTP refresh with the task stream", boardRefreshes.Load())
			}
		})
	}
}

func TestBrowserFunctional_AutomationRunNowSupersedesFailedLiveStateAcrossRefreshAndReloadInChrome(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping browser regression in short mode")
	}
	chrome := findChromeForBrowserTest(t)
	if chrome == "" {
		t.Skip("Chrome/Chromium executable not found")
	}
	htmxJS, err := os.ReadFile(filepath.Join("..", "..", "web", "templates", "components", "testdata", "htmx-2.0.11.min.js"))
	if err != nil {
		t.Fatalf("read pinned HTMX fixture: %v", err)
	}

	broadcaster := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(broadcaster))
	tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true, broadcaster: broadcaster}), stores)
	ctx := testOrgContext(t)
	project := tc.CreateProject().WithName("Automation failed Run now freshness").Build()
	automationRepo := tc.stores.Automations
	registration := service.NewAutomationRegistrationService(automationRepo, service.NewAutomationAdapterRegistry())
	lifecycle := service.NewAutomationLifecycleService(automationRepo, tc.scheduleRepo)
	tc.handler.SetAutomationServices(service.NewAutomationGraphService(automationRepo), registration)
	tc.handler.SetAutomationBuilderServices(nil, nil, nil, nil, nil, lifecycle)

	task := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, project.ID, "Previously failed scheduled task", models.CategoryScheduled)
	runAt := time.Now().UTC().Add(time.Hour)
	schedule := models.Schedule{TaskID: task.ID, RunAt: runAt, NextRun: &runAt, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}
	if err := tc.scheduleRepo.Create(ctx, &schedule); err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	definition, _, err := registration.Register(ctx, service.AutomationRegistrationRequest{
		ProjectID: project.ID, AdapterKey: service.AutomationAdapterNativeSDLC, StableKey: "native-sdlc/failed-run-now-live",
		Resources: []models.AutomationResourceBinding{
			{NodeKey: "vision_suggestions", ResourceType: "task", ResourceID: task.ID},
			{NodeKey: "vision_suggestions", ResourceType: "schedule", ResourceID: schedule.ID},
		},
	})
	if err != nil {
		t.Fatalf("register Automation: %v", err)
	}
	triggerNode := automationNodeByKeyHandler(definition.Nodes, "vision_suggestions")
	if triggerNode == nil {
		t.Fatal("vision_suggestions trigger node not found")
	}
	completedAt := time.Now().UTC()
	if err := stores.Fixtures.SeedAutomationInvocation(ctx, models.AutomationInvocation{ID: "browser-previous-failure", ProjectID: project.ID, AutomationID: definition.Automation.ID, VersionID: definition.Version.ID, TriggerNodeID: triggerNode.ID, TriggerResourceType: "manual", TriggerResourceID: schedule.ID, OccurrenceKey: "manual:browser-previous-failure", Status: "failed", CompletedAt: &completedAt}); err != nil {
		t.Fatal(err)
	}

	if _, _, err := automationRepo.RecordProjectionEvent(ctx, persistence.AutomationProjectionEvent{
		Context: models.AutomationContext{ProjectID: project.ID},
		Binding: models.AutomationBinding{AutomationID: definition.Automation.ID, VersionID: definition.Version.ID,
			NodeID: triggerNode.ID, InvocationID: "browser-previous-failure"},
		ActivityKey: "browser-previous-failure:task", ActivityType: "task_execution", ActivityStatus: models.AutomationActivityFailed,
		Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: task.ID}},
	}); err != nil {
		t.Fatalf("record prior failed projection: %v", err)
	}
	if err := stores.Fixtures.SetTaskStatus(ctx, task.ID, models.StatusFailed); err != nil {
		t.Fatalf("fail scheduled task: %v", err)
	}
	failedGraph, err := service.NewAutomationGraphService(automationRepo).GetLive(ctx, project.ID, definition.Automation.ID, time.Now().UTC())
	if err != nil || failedGraph == nil {
		t.Fatalf("load failed Live snapshot: %#v, %v", failedGraph, err)
	}
	var stale bytes.Buffer
	if err := pages.AutomationLiveContent(*failedGraph, project.ID, true).Render(ctx, &stale); err != nil {
		t.Fatalf("render stale Live snapshot: %v", err)
	}

	browserResult := make(chan string, 1)
	tc.echo.GET("/stale-live", func(c echo.Context) error {
		time.Sleep(500 * time.Millisecond)
		return c.HTML(http.StatusOK, stale.String())
	})
	tc.echo.POST("/terminal-failure", func(c echo.Context) error {
		invocationID, err := stores.Fixtures.FailLatestActiveAutomationInvocation(c.Request().Context(), project.ID, definition.Automation.ID)
		if err != nil {
			return err
		}

		if _, _, err := automationRepo.RecordProjectionEvent(c.Request().Context(), persistence.AutomationProjectionEvent{
			Context: models.AutomationContext{ProjectID: project.ID},
			Binding: models.AutomationBinding{AutomationID: definition.Automation.ID, VersionID: definition.Version.ID,
				NodeID: triggerNode.ID, InvocationID: invocationID},
			ActivityKey: "browser-current-failure:task", ActivityType: "task_execution", ActivityStatus: models.AutomationActivityFailed,
			Resources: []models.AutomationActivityResource{{ResourceType: "task", ResourceID: task.ID}},
		}); err != nil {
			return err
		}
		return c.NoContent(http.StatusNoContent)
	})
	tc.echo.POST("/browser-result", func(c echo.Context) error {
		browserResult <- c.QueryParam("status") + ":" + c.QueryParam("message")
		return c.NoContent(http.StatusNoContent)
	})

	var sseConnections atomic.Int32
	var firstSSEMu sync.Mutex
	var firstSSECancel context.CancelFunc
	liveEcho := echo.New()
	liveEcho.Use(bootstrapBrowserRequest)
	liveEcho.GET("/events/ws", func(c echo.Context) error {
		connection := sseConnections.Add(1)
		if connection == 1 {
			streamCtx, cancel := context.WithCancel(c.Request().Context())
			firstSSEMu.Lock()
			firstSSECancel = cancel
			firstSSEMu.Unlock()
			c.SetRequest(c.Request().WithContext(streamCtx))
		}
		return tc.handler.LiveWebSocket(c)
	})

	mux := http.NewServeMux()
	mux.Handle(static.Prefix, static.Handler())
	mux.Handle("/events/ws", liveEcho)
	mux.HandleFunc("/disconnect-live", func(w http.ResponseWriter, _ *http.Request) {
		firstSSEMu.Lock()
		cancel := firstSSECancel
		firstSSEMu.Unlock()
		if cancel == nil {
			http.Error(w, "initial SSE stream is not connected", http.StatusConflict)
			return
		}
		cancel()
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/htmx-2.0.11.min.js", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		_, _ = w.Write(htmxJS)
	})
	mux.HandleFunc("/browser-fixture", func(w http.ResponseWriter, r *http.Request) {
		var out bytes.Buffer
		if err := pages.AutomationLive([]models.Project{*project}, project.ID, *failedGraph, true).Render(r.Context(), &out); err != nil {
			t.Fatalf("render Automation Live fixture: %v", err)
		}
		page := strings.Replace(out.String(), static.URL("vendor/htmx.min.js"), "/htmx-2.0.11.min.js", 1)
		page = strings.Replace(page, "</head>", automationRunNowFreshnessBrowserRunner(definition.Automation.ID)+"</head>", 1)
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = w.Write([]byte(page))
	})
	mux.Handle("/", tc.echo)

	server := httptest.NewServer(mux)
	defer server.Close()
	stderrPath := filepath.Join(t.TempDir(), "automation-run-now-freshness.stderr")
	stderrFile, err := os.Create(stderrPath)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(chrome,
		"--headless=new", "--no-sandbox", "--disable-gpu", "--disable-software-rasterizer", "--disable-dev-shm-usage",
		"--disable-background-networking", "--disable-background-timer-throttling", "--no-first-run", "--no-default-browser-check",
		"--window-size=1280,900", server.URL+"/browser-fixture")
	cmd.Stderr = stderrFile
	if err := startHandlerBrowserProcess(t, cmd); err != nil {
		_ = stderrFile.Close()
		t.Fatalf("start Chrome: %v", err)
	}
	var outcome string
	select {
	case outcome = <-browserResult:
	case <-time.After(20 * time.Second):
		outcome = "fail:timed out waiting for browser result"
	}
	stopHandlerBrowserProcess(t, cmd)
	_ = stderrFile.Close()
	if !strings.HasPrefix(outcome, "pass:") {
		stderr, _ := os.ReadFile(stderrPath)
		t.Fatalf("Run now freshness browser regression failed: %s\nChrome:\n%s", outcome, strings.TrimSpace(string(stderr)))
	}
	if got := sseConnections.Load(); got < 2 {
		t.Fatalf("shared WebSocket connections = %d, want at least 2 to prove WebSocket reconnection", got)
	}
}

func automationRunNowFreshnessBrowserRunner(automationID string) string {
	return fmt.Sprintf(`<script>
		window._automationRunNowSSEConnections = 0;
		window.addEventListener('sse-live-connected', function() { window._automationRunNowSSEConnections++; });
		document.addEventListener('DOMContentLoaded', function() {
	  function report(status, message) { return fetch('/browser-result?status=' + encodeURIComponent(status) + '&message=' + encodeURIComponent(message || ''), {method:'POST'}); }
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
	  function stateNode(state) { return document.querySelector('.automation-graph-node--' + state); }
	  (async function() {
		    await waitFor(function() { return document.getElementById('automation-live') && window.openVibelyAutomationLiveRefresh; }, 'initial Automation Live');
		    await waitFor(function() { return window._automationRunNowSSEConnections >= 1; }, 'initial shared SSE connection');
	    var phase = sessionStorage.getItem('automation-run-now-freshness');
	    if (!phase) {
	      if (!stateNode('failed')) throw new Error('initial failed scheduled task was not rendered');
	      window.openVibelyAutomationLiveRefresh('GET', '/stale-live');
	      document.querySelector('[data-automation-live-run-now="%s"]').click();
	      await waitFor(function() { return stateNode('running') && !stateNode('failed'); }, 'authoritative running state after Run now');
	      await window.openVibelyAutomationLiveRefresh('GET');
	      if (!stateNode('running') || stateNode('failed')) throw new Error('subsequent refresh restored stale failure');
	      await new Promise(function(resolve) { setTimeout(resolve, 650); });
	      if (!stateNode('running') || stateNode('failed')) throw new Error('delayed pre-dispatch response won the refresh race');
	      var staleResponse = await fetch('/stale-live');
	      var staleDocument = new DOMParser().parseFromString(await staleResponse.text(), 'text/html');
	      document.getElementById('automation-live').replaceWith(staleDocument.getElementById('automation-live'));
		      if (!stateNode('failed') || stateNode('running')) throw new Error('failed to restore disconnected stale snapshot');
		      var disconnectResponse = await fetch('/disconnect-live', {method:'POST'});
		      if (!disconnectResponse.ok) throw new Error('failed to disconnect production shared WebSocket: ' + disconnectResponse.status);
		      await waitFor(function() { return window._automationRunNowSSEConnections >= 2; }, 'native shared SSE reconnection');
		      await waitFor(function() { return stateNode('running') && !stateNode('failed'); }, 'authoritative running state after SSE reconnect');
	      sessionStorage.setItem('automation-run-now-freshness', 'reloaded');
	      location.reload();
	      return;
	    }
	    if (phase !== 'reloaded') throw new Error('unexpected browser phase ' + phase);
	    await waitFor(function() { return stateNode('running') && !stateNode('failed'); }, 'running state after hard reload');
	    await fetch('/terminal-failure', {method:'POST'});
	    await window.openVibelyAutomationLiveRefresh('GET');
	    await waitFor(function() { return stateNode('failed') && !stateNode('running'); }, 'new terminal failure state');
	    sessionStorage.removeItem('automation-run-now-freshness');
	    await report('pass', '');
	  })().catch(function(error) { report('fail', String(error && error.stack || error)); });
	});
	</script>`, automationID)
}

func createAutomationLiveBoardTask(t *testing.T, ctx context.Context, repo persistence.TaskStore, projectID, title string, category models.TaskCategory) *models.Task {
	t.Helper()
	task := &models.Task{ProjectID: projectID, Title: title, Category: category, Status: models.StatusPending, Priority: 2, Prompt: title}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatalf("create task %q: %v", title, err)
	}
	return task
}

func automationLiveBoardBrowserRunner(automationTaskID, decoyID, ordinaryID, failedID, cancelledID string, useCardMenu bool) string {
	return fmt.Sprintf(`<script>
(function() {
  var NativeWebSocket = window.WebSocket;
  window._taskBoardNamedFrames = 0;
  window.WebSocket = class extends NativeWebSocket {
    send(data) {
      if (JSON.parse(data).op === 'refresh_tasks') this.refreshes = (this.refreshes || 0) + 1;
      super.send(data);
    }
    constructor(url, protocols) {
      super(url, protocols);
      window.boardSocket = this;
      this.addEventListener('message', function(event) { if (JSON.parse(event.data).event === 'task_board_updated') window._taskBoardNamedFrames++; });
    }
  };
  var liveReady = new Promise(function(resolve) { window.addEventListener('sse-live-connected', resolve, {once:true}); });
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
      await Promise.race([liveReady, new Promise(function(_, reject) { setTimeout(function() { reject(new Error('live WebSocket did not connect')); }, 5000); })]);
      await waitFor(function() { return window.openVibelyTasks?.sequence > 0; }, 'initial task snapshot');
      if (document.getElementById('task-%s')) fail('capacity task was visible before repository claim');
      if (document.getElementById('task-%s')) fail('project-scoping decoy was initially visible');
      if (document.getElementById('task-%s')) fail('ordinary scheduled task was projected onto the board');
      var completed = document.querySelector('.category-drop-zone[data-category="completed"]');
      var backlog = document.querySelector('.category-drop-zone[data-category="backlog"]');
      if (!completed || !completed.contains(document.getElementById('task-%s'))) fail('terminal failed Automation is not visible in Completed');
      if (!backlog || !backlog.contains(document.getElementById('task-%s'))) fail('terminal cancelled Automation is not visible in Backlog');

      const store = window.openVibelyTasks;
      const originalCard = backlog.querySelector('[data-task-id]');
      const originalRow = document.querySelector('[data-task-list-row]');
      if (!originalRow || !originalCard) fail('missing sidebar or board snapshot');
      const sortBoard = async (zone, choice) => {
        const board = document.getElementById('kanban-board');
        const epoch = store.epoch;
        const refreshes = window.boardSocket.refreshes;
        const lane = zone.dataset.category;
        const button = board.querySelector('[hx-post*="/'+lane+'/sort"][hx-post*="sort='+choice+'"]');
        const cards = Array.from(zone.querySelectorAll('.card[data-task-id]'));
        const title = el => store.tasks.get(el.dataset.taskId).title;
        cards.sort((a,b) => title(a).localeCompare(title(b)) * (choice === 'title_asc' ? 1 : -1));
        let status;
        button.addEventListener('htmx:afterRequest', event => {status = event.detail.xhr.status;}, {once:true});
        button.click();
        await waitFor(() => status, lane+' sort acknowledgement');
        if (status !== 204) fail(lane+' sort returned '+status);
        await waitFor(() => button.getAttribute('aria-pressed') === 'true' && store.sorts[lane] === choice, lane+' sort selection');
        if (window.boardSocket.refreshes !== refreshes) fail(lane+' sort requested a snapshot');
        const rowIDs = Array.from(document.querySelectorAll('[data-task-list-row]'), row => row.dataset.taskListRow);
        const visibleIDs = cards.map(card => card.dataset.taskId).filter(id => rowIDs.includes(id));
        if (visibleIDs.length < 2 || rowIDs.indexOf(visibleIDs[0]) > rowIDs.indexOf(visibleIDs[1])) fail(lane+' sidebar order');
        if (!board.isConnected || epoch !== store.epoch || cards.length < 2 ||
            cards.some((card,i) => card !== zone.querySelectorAll('.card[data-task-id]')[i])) fail(lane+' sort replaced or misordered cards');
      };
      await sortBoard(backlog, 'title_asc');
      await sortBoard(backlog, 'title_desc');
      const stale = {scope:store.scope, sequence:store.sequence, snapshot:true, tasks:{}};
      await fetch('/foreign-event', {method:'POST'});
      await new Promise(function(resolve) { setTimeout(resolve, 700); });
      if (document.getElementById('task-%s')) fail('foreign-project task_board_updated refreshed the selected project');
      var namedFramesBeforeClaim = window._taskBoardNamedFrames;

      await fetch('/claim', {method:'POST'});
      await waitFor(function() { return document.getElementById('task-%s') && document.getElementById('task-%s'); }, 'repository claim board refresh');
      var pending = document.querySelector('.task-drop-zone[data-status="pending"][data-category="active"]');
      var queued = document.getElementById('task-%s');
      store.accept(stale);
      if (!store.tasks.has(queued.dataset.taskId)) fail('old snapshot erased newer task');
      if (!originalRow.isConnected || !originalCard.isConnected) fail('unchanged task was remounted');
      if (!document.querySelector('[data-task-list-row="' + queued.dataset.taskId + '"]')?.closest('.task-list-group')) fail('missing sidebar row');
      if (!pending || !pending.contains(queued)) fail('capacity-queued Automation is not in Active pending dropzone');
      if (queued.dataset.taskCategory !== 'scheduled' || queued.dataset.taskStatus !== 'pending') fail('capacity-queued card lost persisted category/status');
      if (window._taskBoardNamedFrames <= namedFramesBeforeClaim) fail('repository claim task_board_updated frame did not reach the production WebSocket');
      const id = document.querySelector('.category-drop-zone[data-category="completed"] [data-task-id]').dataset.taskId;
      const row = () => document.querySelector('[data-task-list-row="'+id+'"]');
      const icon = () => row()?.querySelector('[data-task-state-icon]')?.dataset.taskState;
      let mergeCount = 0;
      window.addEventListener('task-merged', () => mergeCount++);
      await fetch('/merge-view', {method:'POST'});
      await waitFor(() => mergeCount === 1 && icon() === 'merged' && document.getElementById('task-'+id)?.dataset.taskMerge === 'merged', 'merged row and card');
      row().dispatchEvent(new MouseEvent('contextmenu', {bubbles:true, clientX:90, clientY:120}));
      const menu = document.querySelector('[data-task-list-context-menu]');
      await waitFor(() => menu?.dataset.kanbanMenuOpen === 'true' && menu.querySelector('a[hx-get*="tab=details"]'), 'merged task menu');
      await waitFor(() => menu.querySelector('[data-options-load]'), 'initial Git actions');
      const initialLoad = menu.querySelector('[data-options-load]').dataset.optionsLoad;
      await fetch('/rename-view', {method:'POST'});
      await waitFor(() => row()?.textContent.includes('Renamed with menu open'), 'live sidebar rename');
      await waitFor(() => menu.dataset.kanbanMenuOpen === 'true' &&
          Number(menu.querySelector('[data-options-load]')?.dataset.optionsLoad) > Number(initialLoad), 'reload Git actions in open menu');
      const mergedSequence = store.sequence;
      await fetch('/follow-up-view', {method:'POST'});
      await waitFor(() => icon() === 'running' && store.sequence > mergedSequence, 'follow-up after merge');
      await waitFor(() => menu.dataset.kanbanMenuOpen === 'true' && menu.querySelector('[hx-post$="/cancel"]:enabled'), 'follow-up menu');
      document.dispatchEvent(new KeyboardEvent('keydown', {key:'Escape', bubbles:true}));
      const reconnected = new Promise(resolve => window.addEventListener('live-task-state', event => {
          if (event.detail.snapshot) resolve();
      }));
      window.boardSocket.close();
      await reconnected;
      if (store.sorts.backlog !== 'title_desc') fail('lost sort on reconnect');
      if (mergeCount !== 1 || icon() !== 'running') fail('reconnect replayed stale merge');

      const cards = document.querySelectorAll('.category-drop-zone[data-category="backlog"] .card[data-task-id]');
      for (const card of cards) card.dispatchEvent(new MouseEvent('click', {bubbles:true, cancelable:true, ctrlKey:true}));
      const selection = window.kanbanSelection;
      if (selection.size !== 3) fail('expected three selected backlog cards');
      const removed = '%s';
      const survivors = Array.from(selection).filter(id => id !== removed);
      const child = survivors.find(id => store.tasks.get(id)?.parent === removed);
      const childRow = () => document.querySelector('[data-task-list-row="'+child+'"]');
      const chained = () => document.getElementById('task-'+child)?.textContent.includes('Chained');
      if (!child || childRow() || !chained()) fail('expected a chained child hidden from the sidebar');
      const boardBeforeDelete = document.getElementById('kanban-board');
      // Exercise both menu surfaces across the two browser runs.
      const useCardMenu = %t;
      const openCardMenu = taskID => {
        const card = document.getElementById('task-'+taskID);
        card.querySelector('[data-task-card-menu-trigger]').click();
        return card.querySelector('[data-kanban-menu-content]');
      };
      const deleteButton = useCardMenu ? openCardMenu(removed).querySelector('button[hx-delete]') :
        document.getElementById('task-'+removed).querySelector('button[aria-label="Delete task"]');
      let deleteStatus;
      deleteButton.addEventListener('htmx:afterRequest', event => { deleteStatus = event.detail.xhr.status; }, {once:true});
      deleteButton.click();
      await waitFor(() => deleteStatus, 'board delete response');
      if (deleteStatus !== 204) fail('expected live delete acknowledgement, got '+deleteStatus);
      await waitFor(() => !store.tasks.has(removed) && !document.getElementById('task-'+removed), 'selected task deletion');
      // Delete moves the parent to Trash. Only permanent deletion detaches its child.
      if (store.tasks.get(child)?.parent !== removed || !chained()) fail('Trash detached the child');
      const purge = await fetch('/purge-parent', {method:'POST'});
      if (!purge.ok) fail('purge parent: '+await purge.text());
      await waitFor(() => childRow() && !chained(), 'detached child in sidebar and board');
      if (!boardBeforeDelete.isConnected) fail('delete replaced the entire board');
      if (selection.size !== 2 || !survivors.every(id => selection.has(id) && document.getElementById('task-'+id)?.classList.contains('task-selected'))) fail('selection after deletion: '+Array.from(selection));
      let moveStatus;
      document.addEventListener('htmx:afterRequest', event => {
        if (event.detail.requestConfig.path.startsWith('/tasks/batch-category')) moveStatus = event.detail.xhr.status;
      });
      if (!window.beginKanbanMove(Array.from(selection), {category:'completed'}, 'PATCH', '/tasks/batch-category',
          {task_ids:survivors.join(','),category:'completed',project_id:store.scope}, 'batch move failed')) fail('batch move did not start');
      await waitFor(() => moveStatus, 'batch move response');
      if (moveStatus !== 204) fail('expected live batch move acknowledgement, got '+moveStatus);
      await waitFor(() => !window.hasPendingKanbanMoves() && survivors.every(id => {
        const card = document.getElementById('task-'+id);
        return card?.closest('.category-drop-zone')?.dataset.category === 'completed' && !card.hasAttribute('data-kanban-move-generation');
      }), 'remaining selected cards moved');
      if (!boardBeforeDelete.isConnected) fail('batch move replaced the entire board');

      await sortBoard(completed, 'title_asc');
      const sidebarID = survivors.find(id => id !== child);
      const sidebarRow = () => document.querySelector('[data-task-list-row="'+sidebarID+'"]');
      await waitFor(sidebarRow, 'sidebar task after move');
      sidebarRow().dispatchEvent(new MouseEvent('contextmenu', {bubbles:true, clientX:90, clientY:120}));
      const sidebarDelete = () => menu.querySelector('[hx-delete="/tasks/'+sidebarID+'"]');
      await waitFor(sidebarDelete, 'sidebar delete button');
      let sidebarStatus;
      sidebarDelete().addEventListener('htmx:afterRequest', event => { sidebarStatus = event.detail.xhr.status; }, {once:true});
      sidebarDelete().click();
      await waitFor(() => sidebarStatus, 'sidebar delete response');
      if (sidebarStatus !== 204) fail('expected live sidebar delete acknowledgement, got '+sidebarStatus);
      await waitFor(() => !store.tasks.has(sidebarID) && !sidebarRow() && !document.getElementById('task-'+sidebarID), 'sidebar and board removal');
      if (!boardBeforeDelete.isConnected || !childRow()) fail('sidebar delete disturbed remaining tasks');

      const cancel = async (root, source) => {
        const button = root.querySelector('[hx-post="/tasks/'+id+'/cancel"]');
        if (!button) fail('missing '+source+' cancel');
        let status;
        button.addEventListener('htmx:afterRequest', event => { status = event.detail.xhr.status; }, {once:true});
        button.click();
        const dialog = document.getElementById('app_confirm_modal');
        await waitFor(() => dialog.open, source+' cancel confirmation');
        dialog.close('confirm');
        await waitFor(() => status, source+' cancel response');
        if (status !== 204) fail(source+' cancel returned '+status);
        await waitFor(() => row()?.dataset.taskStatus === 'cancelled' && document.getElementById('task-'+id)?.dataset.taskStatus === 'cancelled', source+' cancelled row and card');
        if (!boardBeforeDelete.isConnected) fail(source+' cancel replaced board');
      };
      await cancel(document.getElementById('task-'+id), 'board');
      await fetch('/follow-up-view', {method:'POST'});
      await waitFor(() => icon() === 'running', 'new running follow-up');
      row().dispatchEvent(new MouseEvent('contextmenu', {bubbles:true, clientX:90, clientY:120}));
      await waitFor(() => menu.dataset.kanbanMenuOpen === 'true' && menu.querySelector('[hx-post$="/cancel"]'), 'sidebar cancel action');
      await cancel(menu, 'sidebar');
      for (const label of ['Pin', 'Unpin', 'Archive']) {
        const action = label.toLowerCase();
        if (!useCardMenu) row().dispatchEvent(new MouseEvent('contextmenu', {bubbles:true, clientX:90, clientY:120}));
        const popup = useCardMenu ? openCardMenu(id) : menu;
        const button = popup.querySelector('[hx-post^="/tasks/'+id+'/'+action+'?"]');
        if (button?.textContent.trim() !== label) fail('expected '+label+' with explicit project');
        let status;
        button.addEventListener('htmx:afterRequest', event => { status = event.detail.xhr.status; }, {once:true});
        button.click();
        await waitFor(() => status, 'menu '+action+' response');
        if (status !== 204) fail('menu '+action+' returned '+status);
        if (action !== 'archive') {
          await waitFor(() => row() && !!row().closest('[data-task-list-group="Pinned"]') === (action === 'pin'), 'sidebar row after '+action);
        }
      }
      await waitFor(() => !row() && !document.getElementById('task-'+id), 'archived task removed from sidebar and board');
      await report('pass', '');
    })().catch(function(error) { report('fail', String(error && error.stack || error)); });
  });
})();
	</script>`, automationTaskID, decoyID, ordinaryID, failedID, cancelledID, decoyID, automationTaskID, decoyID, automationTaskID, cancelledID, useCardMenu)
}
