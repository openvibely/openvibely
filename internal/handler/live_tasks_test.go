package handler

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type countingBoardStore struct {
	persistence.TaskStore
	lists, singles atomic.Int32
}

func (r *countingBoardStore) ListBoardByProjectWithCategorySorts(ctx context.Context, project, category, backlog, completed string) ([]models.Task, error) {
	r.lists.Add(1)
	return r.TaskStore.ListBoardByProjectWithCategorySorts(ctx, project, category, backlog, completed)
}
func (r *countingBoardStore) GetBoardTaskForProject(ctx context.Context, project, id string) (*models.Task, error) {
	r.singles.Add(1)
	return r.TaskStore.GetBoardTaskForProject(ctx, project, id)
}

func watchTaskState(t *testing.T, h *Handler, project string) (*liveTestClient, func() taskPatch) {
	e := echo.New()
	// Match the authenticated request context used by aggregate remote reads.
	e.GET("/events/ws", func(c echo.Context) error {
		r := c.Request()
		c.SetRequest(r.WithContext(models.WithPrincipal(r.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})))
		return h.LiveWebSocket(c)
	})
	server := httptest.NewServer(e)
	t.Cleanup(server.Close)
	client := dialLive(t, server.URL)
	client.send(t, liveCommand{Op: "live", ID: "view", ProjectID: project, TaskState: true})
	var seq uint64
	return client, func() taskPatch {
		t.Helper()
		f := client.next(t, "view", "task_state")
		b, err := json.Marshal(f.Data)
		require.NoError(t, err)
		var wire struct {
			Tasks map[string]map[string]json.RawMessage `json:"tasks"`
		}
		require.NoError(t, json.Unmarshal(b, &wire))
		for _, fields := range wire.Tasks {
			require.NotContains(t, fields, "row")
			require.NotContains(t, fields, "card")
		}
		var patch taskPatch
		require.NoError(t, json.Unmarshal(b, &patch))
		seq++
		require.Equal(t, seq, patch.Sequence)
		require.Equal(t, project, patch.Scope)
		return patch
	}
}

func TestLiveTasksPaneInspectorModelOverrides(t *testing.T) {
	bus := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(bus))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus})
	model := createAgent(t, env.LLMConfigRepo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
	task := createTask(t, env.Handler, "default", "Inspector model", func(tk *models.Task) { tk.AgentID = &model.ID; tk.Status = models.StatusCompleted })
	effort, tier := "high", "priority"
	require.NoError(t, env.Handler.taskRepo.SetModelOverrides(targetOwnerContext(t), task.ID, *model, &effort, &tier))

	client, next := watchTaskState(t, env.Handler, "default")
	next()
	client.send(t, liveCommand{ID: "pane", Op: "live", TaskPane: true, TaskID: task.ID, ProjectID: "default"})
	fields := client.next(t, "pane", "task_inspector").Data.(map[string]any)
	require.Equal(t, model.ID, fields["model_id"])
	require.Equal(t, effort, fields["reasoning_effort"])
	require.Equal(t, tier, fields["service_tier"])
}

func TestLiveTasksPaneInspectorSettings(t *testing.T) {
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b}), stores)
	task := createAutomationLiveBoardTask(t, targetOwnerContext(t), tc.taskRepo, "default", "Inspector", models.CategoryBacklog)
	client, next := watchTaskState(t, tc.handler, "default")
	next()
	client.send(t, liveCommand{ID: "pane", Op: "live", TaskPane: true, TaskID: task.ID, ProjectID: "default"})
	client.next(t, "pane", "task_inspector")

	task.Prompt = "Revised prompt"
	task.GitAutoAction, task.GitAutoTrigger, task.MergeTargetBranch = models.GitCreatePR, models.GitGoal, "release"
	actor := models.WithUserAction(models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID}))
	require.NoError(t, tc.taskRepo.Update(actor, task))
	fields := client.next(t, "pane", "task_inspector").Data.(map[string]any)
	require.Equal(t, models.BootstrapUserID, fields["actor_user_id"])
	require.Equal(t, task.Prompt, fields["prompt"])
	require.Equal(t, false, fields["prompt_preview"])
	require.Equal(t, models.GitCreatePR, fields["git_auto_action"])
	require.Equal(t, models.GitGoal, fields["git_auto_trigger"])
	require.Equal(t, "release", fields["merge_target_branch"])
	require.Equal(t, "inherit", fields["auto_pr_target"])
	require.NoError(t, tc.taskRepo.UpdateDetailProperty(actor, task.ID, "auto_pr_target", ""))
	fields = client.next(t, "pane", "task_inspector").Data.(map[string]any)
	require.Equal(t, "project", fields["auto_pr_target"])
	for _, parent := range []string{"https://github.com/team/original", "https://github.com/team/renamed"} {
		require.NoError(t, tc.taskRepo.UpdateDetailProperty(actor, task.ID, "auto_pr_target", parent))
		fields = client.next(t, "pane", "task_inspector").Data.(map[string]any)
		require.Equal(t, "upstream", fields["auto_pr_target"])
		require.Equal(t, parent, fields["auto_pr_target_url"])
	}

	task.Prompt = "Review [Tab expansion](ov://task/task_123)"
	task.GitAutoAction, task.GitAutoTrigger, task.MergeTargetBranch = models.GitOff, models.GitCompletion, ""
	require.NoError(t, tc.taskRepo.Update(targetOwnerContext(t), task))
	fields = client.next(t, "pane", "task_inspector").Data.(map[string]any)
	require.NotContains(t, fields, "actor_user_id")
	require.Equal(t, "Review @Tab expansion", fields["prompt"])
	require.Equal(t, true, fields["prompt_preview"])
	require.Equal(t, models.GitOff, fields["git_auto_action"])
	require.Equal(t, "", fields["merge_target_branch"])
}

func TestLiveTasksInspectorSave(t *testing.T) {
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b}), stores)
	task := createAutomationLiveBoardTask(t, targetOwnerContext(t), tc.taskRepo, "default", "Inspector", models.CategoryBacklog)
	_, next := watchTaskState(t, tc.handler, "default")
	require.Contains(t, next().Tasks, task.ID)
	req := httptest.NewRequest(http.MethodPatch, "/tasks/"+task.ID+"/details/property?project_id=default", strings.NewReader("field=priority&value=4"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	tc.echo.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Empty(t, rec.Body.String())
	require.Equal(t, 4, next().Tasks[task.ID].Priority)
}

func TestLiveTasksSnapshotAndMutations(t *testing.T) {
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	reads := &countingBoardStore{TaskStore: stores.Stores.Tasks}
	stores.Stores.Tasks = reads
	tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true, broadcaster: b}), stores)
	ctx := targetOwnerContext(t)
	repo := tc.taskRepo
	other := createAutomationLiveBoardTask(t, ctx, repo, "default", "Unchanged", models.CategoryBacklog)
	client, next := watchTaskState(t, tc.handler, "default")
	first := next()
	require.True(t, first.Snapshot)
	require.Len(t, first.Tasks, 1)
	require.Contains(t, first.Tasks[other.ID].Title, "Unchanged")
	require.Equal(t, models.CategoryBacklog, first.Tasks[other.ID].Category)
	task := createAutomationLiveBoardTask(t, ctx, repo, "default", "Added", models.CategoryBacklog)
	added := next()
	require.False(t, added.Snapshot)
	require.Len(t, added.Tasks, 1)
	require.Equal(t, "Added", added.Tasks[task.ID].Title)
	before := reads.singles.Load()
	task.Title = "Renamed"
	actor := models.WithUserAction(models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}))
	require.NoError(t, repo.Update(actor, task))
	edit := next()
	require.Equal(t, models.BootstrapUserID, edit.Tasks[task.ID].ActorUserID)
	require.Equal(t, before+1, reads.singles.Load())
	require.Equal(t, int32(1), reads.lists.Load())
	require.Len(t, edit.Tasks, 1)
	require.Greater(t, edit.Tasks[task.ID].Revision, added.Tasks[task.ID].Revision)
	require.Contains(t, edit.Tasks[task.ID].Title, "Renamed")
	require.Equal(t, models.CategoryBacklog, edit.Tasks[task.ID].Category)
	require.NoError(t, repo.ReorderTaskRelative(ctx, task.ID, other.ID, true, "default"))
	moved := next()
	require.Empty(t, moved.Tasks)
	require.NotEmpty(t, moved.Positions)
	// Restoring the same principal for a worker must not inherit a human action.
	worker := models.WithPrincipal(actor, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	require.NoError(t, repo.UpdateCategory(worker, task.ID, models.CategoryActive))
	active := next()
	require.Empty(t, active.Tasks)
	require.Equal(t, models.CategoryActive, active.Positions[task.ID].Category)
	require.Equal(t, "Queued", active.Positions[task.ID].StatusLabel)
	require.Empty(t, active.Positions[task.ID].ActorUserID)
	require.NoError(t, repo.Delete(ctx, task.ID))
	removed := next()
	require.Equal(t, []string{task.ID}, removed.Removed)
	require.Equal(t, int32(1), reads.lists.Load())
	client.send(t, liveCommand{ID: "view", Op: "refresh_tasks", ProjectID: "different"})
	snapshot := next()
	require.True(t, snapshot.Snapshot)
	require.Len(t, snapshot.Tasks, 1)
	require.Contains(t, snapshot.Tasks, other.ID)
}

func TestLiveTasksModelChangeUpdatesOnlyAffectedCard(t *testing.T) {
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true, broadcaster: b}), stores)
	original := createAgent(t, tc.llmConfigRepo, func(a *models.LLMConfig) { a.Model = "original_model" })
	selected := createAgent(t, tc.llmConfigRepo, func(a *models.LLMConfig) {
		a.Name = "Selected model"
		a.Provider = models.ProviderOpenAI
		a.Model = "gpt-6.1-sol"
	})
	task := createTask(t, tc.handler, "default", "Change model", func(task *models.Task) { task.AgentID = &original.ID })
	createAutomationLiveBoardTask(t, targetOwnerContext(t), tc.taskRepo, "default", "Unchanged", models.CategoryBacklog)
	_, next := watchTaskState(t, tc.handler, "default")
	initial := next()
	require.Len(t, initial.Tasks, 2)
	require.Contains(t, initial.Tasks[task.ID].Model, original.Model)

	req := httptest.NewRequest(http.MethodPost, "/conversation/model-settings?project_id=default&task_id="+task.ID, strings.NewReader(`{"agent_id":"`+selected.ID+`"}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	tc.echo.ServeHTTP(rec, req)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())

	patch := next()
	require.False(t, patch.Snapshot)
	require.Len(t, patch.Tasks, 1)
	require.Equal(t, selected.ID, patch.Tasks[task.ID].ModelID)
	require.Contains(t, patch.Tasks[task.ID].Model, selected.Model)
	require.NotContains(t, patch.Tasks[task.ID].Model, original.Model)
}

func TestLiveTasksParentDeletionDetachesOnlyDirectChildren(t *testing.T) {
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	reads := &countingBoardStore{TaskStore: stores.Stores.Tasks}
	stores.Stores.Tasks = reads
	tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true, broadcaster: b}), stores)
	makeTask := func(title string, parent *string) *models.Task {
		return createTask(t, tc.handler, "default", title, func(task *models.Task) {
			task.Category, task.Status, task.ParentTaskID = models.CategoryCompleted, models.StatusCompleted, parent
		})
	}
	parent := makeTask("Parent", nil)
	child := makeTask("Child", &parent.ID)
	grandchild := makeTask("Grandchild", &child.ID)
	_, next := watchTaskState(t, tc.handler, "default")
	first := next()
	require.Equal(t, parent.ID, first.Tasks[child.ID].Parent)
	require.Equal(t, child.ID, first.Tasks[grandchild.ID].Parent)
	_, deleted, err := tc.taskRepo.DeleteWithCleanupManifest(targetOwnerContext(t), parent.ID, nil)
	require.NoError(t, err)
	require.True(t, deleted)
	patch := next()
	require.False(t, patch.Snapshot)
	require.Equal(t, []string{parent.ID}, patch.Removed)
	require.Len(t, patch.Tasks, 1)
	require.Contains(t, patch.Tasks, child.ID)
	require.Empty(t, patch.Tasks[child.ID].Parent)
	require.Equal(t, int32(1), reads.lists.Load())
}

func TestLiveTasksDisablingChainRemovesBlockedChild(t *testing.T) {
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	reads := &countingBoardStore{TaskStore: stores.Stores.Tasks}
	stores.Stores.Tasks = reads
	tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true, broadcaster: b}), stores)
	ctx := targetOwnerContext(t)
	parent := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, "default", "Parent", models.CategoryBacklog)
	path := "/tasks/" + parent.ID + "/chain"
	resp := tc.HTTP().Put(path).WithForm(url.Values{
		"chain_enabled": {"true"}, "chain_trigger": {"on_completion"},
		"chain_child_model": {"inherit"}, "chain_child_category": {"backlog"},
	}).Execute()
	require.Equal(t, http.StatusOK, resp.Code)
	child, err := tc.taskRepo.FindBlockedChildByParent(ctx, parent.ID)
	require.NoError(t, err)
	require.NotNil(t, child)
	resp = tc.HTTP().Put("/tasks/" + child.ID + "/chain").WithForm(url.Values{
		"chain_enabled": {"true"}, "chain_trigger": {"on_completion"},
		"chain_child_model": {"inherit"}, "chain_child_category": {"backlog"},
	}).Execute()
	require.Equal(t, http.StatusOK, resp.Code)
	grandchild, err := tc.taskRepo.FindBlockedChildByParent(ctx, child.ID)
	require.NoError(t, err)
	require.NotNil(t, grandchild)
	retained := createTask(t, tc.handler, "default", "Already completed", func(task *models.Task) {
		task.Category, task.Status, task.ParentTaskID = models.CategoryCompleted, models.StatusCompleted, &child.ID
	})
	_, next := watchTaskState(t, tc.handler, "default")
	first := next()
	require.Equal(t, parent.ID, first.Tasks[child.ID].Parent)
	require.Equal(t, child.ID, first.Tasks[grandchild.ID].Parent)
	before := reads.lists.Load()

	resp = tc.HTTP().Put(path).WithForm(url.Values{"chain_enabled": {"false"}}).Execute()
	require.Equal(t, http.StatusOK, resp.Code)
	patch := next()
	require.False(t, patch.Snapshot)
	if len(patch.Removed) == 0 {
		// The parent update can be delivered before the child deletion commits.
		require.Contains(t, patch.Tasks, parent.ID)
		patch = next()
		require.False(t, patch.Snapshot)
	}
	require.ElementsMatch(t, []string{child.ID, grandchild.ID}, patch.Removed)
	require.Contains(t, patch.Tasks, retained.ID)
	require.Empty(t, patch.Tasks[retained.ID].Parent)
	require.Equal(t, before, reads.lists.Load())
}

func TestLiveBoardDeleteSkipsBoardRead(t *testing.T) {
	for _, target := range []string{"kanban-board", "task-list-groups"} {
		t.Run(target, func(t *testing.T) {
			b := events.NewBroadcaster()
			stores := teststores.New(t, teststores.WithBroadcaster(b))
			reads := &countingBoardStore{TaskStore: stores.Stores.Tasks}
			stores.Stores.Tasks = reads
			tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true, broadcaster: b}), stores)
			task := createAutomationLiveBoardTask(t, targetOwnerContext(t), tc.taskRepo, "default", "Delete me", models.CategoryBacklog)
			_, next := watchTaskState(t, tc.handler, "default")
			require.Contains(t, next().Tasks, task.ID)
			before := reads.lists.Load()
			req := httptest.NewRequest(http.MethodDelete, "/tasks/"+task.ID, nil)
			req.Header.Set("HX-Request", "true")
			req.Header.Set("HX-Target", target)
			req.Header.Set("X-OpenVibely-Live-Board", "1")
			rec := httptest.NewRecorder()
			tc.echo.ServeHTTP(rec, req)
			require.Equal(t, http.StatusNoContent, rec.Code)
			require.Empty(t, rec.Body.String())
			require.Contains(t, rec.Header().Get("HX-Trigger"), task.ID)
			patch := next()
			require.False(t, patch.Snapshot)
			require.Equal(t, []string{task.ID}, patch.Removed)
			require.Empty(t, patch.Tasks)
			require.Equal(t, before, reads.lists.Load())
		})
	}
}

func TestLiveBoardCancelSkipsBoardRead(t *testing.T) {
	for _, target := range []string{"kanban-board", "task-list-groups"} {
		t.Run(target, func(t *testing.T) {
			b := events.NewBroadcaster()
			stores := teststores.New(t, teststores.WithBroadcaster(b))
			reads := &countingBoardStore{TaskStore: stores.Stores.Tasks}
			stores.Stores.Tasks = reads
			tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true, broadcaster: b}), stores)
			ctx := targetOwnerContext(t)
			task := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, "default", "Cancel me", models.CategoryActive)
			require.NoError(t, stores.Fixtures.SetTaskStatus(ctx, task.ID, models.StatusRunning))
			_, next := watchTaskState(t, tc.handler, "default")
			require.Equal(t, models.StatusRunning, next().Tasks[task.ID].Status)
			before := reads.lists.Load()
			req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/cancel", nil)
			req.Header.Set("HX-Request", "true")
			req.Header.Set("HX-Target", target)
			req.Header.Set("X-OpenVibely-Live-Board", "1")
			rec := httptest.NewRecorder()
			tc.echo.ServeHTTP(rec, req)
			require.Equal(t, http.StatusNoContent, rec.Code)
			require.Empty(t, rec.Body.String())
			patch := next()
			require.False(t, patch.Snapshot)
			require.Len(t, patch.Tasks, 1)
			require.Equal(t, models.StatusCancelled, patch.Tasks[task.ID].Status)
			require.Equal(t, before, reads.lists.Load())
		})
	}
}

func TestLiveTaskMovesSkipBoardRead(t *testing.T) {
	for _, target := range []string{"kanban-board", "task-list-groups"} {
		for _, op := range []string{"category", "reorder", "batch-category", "status"} {
			if target == "task-list-groups" && (op == "batch-category" || op == "status") {
				continue
			}
			t.Run(target+"/"+op, func(t *testing.T) {
				b := events.NewBroadcaster()
				stores := teststores.New(t, teststores.WithBroadcaster(b))
				reads := &countingBoardStore{TaskStore: stores.Stores.Tasks}
				stores.Stores.Tasks = reads
				tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{taskGoals: true, broadcaster: b}), stores)
				ctx := targetOwnerContext(t)
				first := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, "default", "First", models.CategoryBacklog)
				category := models.CategoryBacklog
				if op == "status" {
					category = models.CategoryActive
				}
				moved := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, "default", "Moved", category)
				if op == "status" {
					require.NoError(t, stores.Fixtures.SetTaskStatus(ctx, moved.ID, models.StatusRunning))
				}
				_, next := watchTaskState(t, tc.handler, "default")
				require.Len(t, next().Tasks, 2)
				before := reads.lists.Load()
				path := "/tasks/" + moved.ID + "/" + op
				form := url.Values{"category": {"completed"}}
				switch op {
				case "status":
					form = url.Values{"status": {"pending"}}
				case "reorder":
					form = url.Values{"before_task_id": {first.ID}}
				case "batch-category":
					path = "/tasks/batch-category"
					form.Set("task_ids", moved.ID+","+first.ID)
					form.Set("project_id", "default")
				}
				req := httptest.NewRequest(http.MethodPatch, path+"?project_id=default", strings.NewReader(form.Encode()))
				req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
				req.Header.Set("HX-Request", "true")
				req.Header.Set("HX-Target", target)
				req.Header.Set("X-OpenVibely-Live-Board", "1")
				rec := httptest.NewRecorder()
				tc.echo.ServeHTTP(rec, req)
				require.Equal(t, http.StatusNoContent, rec.Code)
				require.Empty(t, rec.Body.String())
				patch := next()
				require.False(t, patch.Snapshot)
				if op == "status" {
					require.Contains(t, patch.Tasks, moved.ID)
				} else {
					require.Contains(t, patch.Positions, moved.ID)
				}
				require.Equal(t, before, reads.lists.Load())
			})
		}
	}
}

func TestLiveBoardSortOnlySavesPreference(t *testing.T) {
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	reads := &countingBoardStore{TaskStore: stores.Stores.Tasks}
	stores.Stores.Tasks = reads
	tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b}), stores)
	for _, lane := range []string{"backlog", "completed"} {
		t.Run(lane, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/tasks/"+lane+"/sort?project_id=default&sort=title_asc", nil)
			req.Header.Set("HX-Request", "true")
			req.Header.Set("HX-Target", "kanban-board")
			req.Header.Set("X-OpenVibely-Live-Board", "1")
			rec := httptest.NewRecorder()
			tc.echo.ServeHTTP(rec, req)
			require.Equal(t, http.StatusNoContent, rec.Code)
			require.Empty(t, rec.Body.String())
			reload := httptest.NewRequest(http.MethodGet, "/tasks", nil)
			for _, cookie := range rec.Result().Cookies() {
				reload.AddCookie(cookie)
			}
			require.Equal(t, "title_asc", getSortPreference(tc.echo.NewContext(reload, httptest.NewRecorder()), lane+"_sort"))
			require.Zero(t, reads.lists.Load())
			require.Zero(t, reads.singles.Load())
		})
	}
}

func TestLiveBoardNavigationRequiresMatchingSnapshot(t *testing.T) {
	stores := teststores.New(t)
	reads := &countingBoardStore{TaskStore: stores.Stores.Tasks}
	stores.Stores.Tasks = reads
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{})
	task := createTask(t, env.Handler, "default", "Board navigation")
	for _, test := range []struct {
		name, scope string
		full        bool
	}{
		{"existing snapshot", "default", false},
		{"another project", "other", true},
		{"no live state", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/tasks?project_id=default", nil)
			req.Header.Set("HX-Request", "true")
			req.Header.Set("HX-Target", "main-content")
			req.Header.Set("X-OpenVibely-Live-Project", test.scope)
			rec := httptest.NewRecorder()
			before := reads.lists.Load()
			env.Echo.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code)
			require.Contains(t, rec.Body.String(), `id="kanban-board"`)
			require.Equal(t, test.full, strings.Contains(rec.Body.String(), task.ID))
			require.Equal(t, test.full, reads.lists.Load() > before)
		})
	}
}

func TestBrowserFunctional_LiveTasksComposerSettingsInChrome(t *testing.T) {
	for _, scenario := range []string{"switch and reset", "controls only", "pending local edit", "Details and Send recovery"} {
		t.Run(scenario, func(t *testing.T) {
			bus := events.NewBroadcaster()
			stores := teststores.New(t, teststores.WithBroadcaster(bus))
			env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus})
			h, e := env.Handler, env.Echo
			e.GET("/events/ws", h.LiveWebSocket)
			a := createAgent(t, env.LLMConfigRepo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
			b := createAgent(t, env.LLMConfigRepo, func(m *models.LLMConfig) {
				m.Provider = models.ProviderOpenAI
				m.Model = "gpt-6.2-sol"
				m.Name = "Other"
			})
			task := createTask(t, h, "default", "Live composer", func(tk *models.Task) {
				tk.AgentID = &b.ID
				tk.Status = models.StatusCompleted
				if scenario == "controls only" {
					tk.AgentID = &a.ID
				}
			})
			runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const scenario='`+scenario+`', taskID='`+task.ID+`', value='`+a.ID+`';
 const p=document.getElementById('task-thread-form-agent-select');
 await wait(()=>p?._ovModelState && !p.disabled && window.openVibelyTasks?.tasks.has(taskID));
 await p._ovModelState.ready;
 const input=document.getElementById('task-message-input');
 input.value='Check';input.dispatchEvent(new Event('input',{bubbles:true}));
 const check=(model,effort,tier)=>{
   const data=new FormData(p.form);
   assert(data.get('agent_id')===model && data.get('reasoning_effort')===effort && data.get('service_tier')===tier,'wrong composer settings');
   assert(input.value==='Check','lost local text');
 };
 if(scenario==='Details and Send recovery'){
   const res=await fetch('/tasks/'+taskID+'/details/property?project_id=default',{method:'PATCH',body:new URLSearchParams({field:'agent_id',value})});
   assert(res.ok,'Details failed');await wait(()=>p.dataset.currentValue===value);
   window.saveTaskModel=async()=>{throw Error('offline')};
   p.click();document.querySelector('.ov-mp-fast-toggle').click();window.ovModelPicker.close();
   await wait(()=>p._ovModelState.failedSave);
   let status;
   p.form.addEventListener('htmx:afterRequest',e=>{if(e.detail.elt===p.form)status=e.detail.xhr.status});
   p.form.requestSubmit();await wait(()=>status!==undefined);
   assert(status===200 && !p._ovModelState.failedSave,'Send did not recover the edit');
 }else{
   const sock=new WebSocket('ws://'+location.host+'/events/ws');
   await wait(()=>sock.readyState===WebSocket.OPEN);
   const update=async(id,effort,tier)=>{
     const applied=new Promise(resolve=>{
       function listen(e){if(e.detail.tasks[taskID]?.model_id!==value)return;
         window.removeEventListener('live-task-state',listen);resolve();}
       window.addEventListener('live-task-state',listen);
     });
     sock.send(JSON.stringify({id,op:'task_model_save',task_id:taskID,project_id:'default',model_save:{
       user:document.documentElement.dataset.preferenceUserId,agent_id:value,model_key:value+':`+a.Model+`',
       reasoning_effort:effort,service_tier:tier,remember_effort:true,remember_tier:true,remember_model:scenario!=='controls only'
     }}));
     await applied;
   };
   if(scenario==='pending local edit'){
     let release;
     const save=window.saveTaskModel;
     window.saveTaskModel=async(...args)=>{await new Promise(r=>release=r);await save(...args)};
     p.click();document.querySelector('.ov-mp-fast-toggle').click();window.ovModelPicker.close();
     await wait(()=>release);await update('other','high','priority');
     check('`+b.ID+`','','priority');release();await p._ovModelState.pending;
   }else{
     await update('other','high','priority');check(value,'high','priority');
     if(scenario==='switch and reset'){await update('reset','','');check(value,'','');}
   }
   sock.close();
 }`)
			if scenario == "Details and Send recovery" {
				saved, err := h.taskRepo.TaskModelSettings(testOrgContext(t), task.ID, "")
				require.NoError(t, err)
				require.NotNil(t, saved)
				require.Equal(t, a.ID, saved.Config.ID)
				require.Equal(t, "priority", saved.ServiceTier)
			}
		})
	}
}

func TestBrowserFunctional_LiveTasksComposerAutoSurvivesPriorityAndReopen(t *testing.T) {
	bus := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(bus))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus})
	h, e := env.Handler, env.Echo
	e.GET("/events/ws", h.LiveWebSocket)
	a := createAgent(t, env.LLMConfigRepo, func(m *models.LLMConfig) {
		m.Provider = models.ProviderOpenAI
		m.Model = "gpt-6.1-sol"
		m.IsDefault = true
	})
	task := createTask(t, h, "default", "Auto composer", func(tk *models.Task) { tk.AgentID = &a.ID; tk.Status = models.StatusCompleted })
	path := "/tasks/" + task.ID + "?project_id=default"
	setup := `
 const taskID='` + task.ID + `', p=document.getElementById('task-thread-form-agent-select');
 await wait(()=>p?._ovModelState && !p.disabled && window.openVibelyTasks?.tasks.has(taskID));
 await p._ovModelState.ready;
 const checkAuto=()=>{
   assert(p.dataset.currentValue==='auto' && p.dataset.savedAgent==='auto','Auto not retained');
   assert(new FormData(p.form).get('agent_id')==='auto','Send would use a fixed model');
 };`
	runTaskModelScenario(t, e, path, setup+`
 assert(p.dataset.currentValue==='`+a.ID+`','missing initial assignment');
 p.click();document.getElementById('ov-mp-tab-pins').click();
 document.querySelector('.ov-mp-pick[data-model="auto"]').click();window.ovModelPicker.close();
 await p._ovModelState.pending;
 const res=await fetch('/tasks/'+taskID+'/details/property?project_id=default',{method:'PATCH',body:new URLSearchParams({field:'priority',value:'4'})});
 assert(res.ok,'priority change failed');
 await wait(()=>window.openVibelyTasks.tasks.get(taskID)?.priority===4);
 checkAuto();`)
	saved, err := h.taskRepo.GetByID(testOrgContext(t), task.ID)
	require.NoError(t, err)
	require.Nil(t, saved.AgentID)
	runTaskModelScenario(t, e, path, setup+`checkAuto();`)
}

func TestBrowserFunctional_LiveTasksDeletedModelReplacementInChrome(t *testing.T) {
	bus := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(bus))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus})
	h, e := env.Handler, env.Echo
	e.GET("/events/ws", h.LiveWebSocket)
	replacement := createAgent(t, env.LLMConfigRepo, func(m *models.LLMConfig) { m.Provider = models.ProviderOpenAI; m.Model = "gpt-6.1-sol" })
	old := createAgent(t, env.LLMConfigRepo, func(m *models.LLMConfig) { m.Name = "Retired"; m.IsDefault = false })
	task := createTask(t, h, "default", "Live replacement", func(tk *models.Task) { tk.AgentID = &old.ID; tk.Status = models.StatusCompleted })
	effort, tier := "high", "priority"
	require.NoError(t, h.taskRepo.SetModelOverrides(targetOwnerContext(t), task.ID, *replacement, &effort, &tier))
	runTaskModelScenario(t, e, "/tasks/"+task.ID+"?project_id=default", `
 const p=document.getElementById('task-thread-form-agent-select');
 await wait(()=>p?._ovModelState && !p.disabled && window.openVibelyTasks?.tasks.has('`+task.ID+`'));
 assert(p.dataset.currentValue==='`+old.ID+`','wrong initial model');
 const res=await fetch('/models/`+old.ID+`',{method:'DELETE',headers:{'HX-Request':'true'}});
 assert(res.ok,'delete failed '+res.status);
 await wait(()=>p.dataset.currentValue==='`+replacement.ID+`' && p.form.dataset.modelCatalogPending!=='true');
 const data=new FormData(p.form);
 assert(data.get('agent_id')==='`+replacement.ID+`','wrong replacement');
 assert(data.get('reasoning_effort')==='high' && data.get('service_tier')==='priority','missing settings');`)
}

func TestLiveTasksMentionPreview(t *testing.T) {
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b}), stores)
	ctx := targetOwnerContext(t)
	task := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, "default", "Mention preview", models.CategoryBacklog)
	prefix := strings.Repeat("界", 280)
	const link = "[Tab expansion](ov://task/task_123)"
	task.Prompt = prefix + link + " after the mention"
	require.NoError(t, tc.taskRepo.Update(ctx, task))
	_, next := watchTaskState(t, tc.handler, "default")
	preview := next().Tasks[task.ID]
	require.Equal(t, prefix+"@Tab expansion after", preview.Prompt)
	require.True(t, preview.PreviewOnly)

	// A short formatted preview must also fetch the original prompt before editing.
	task.Prompt = "Review " + link
	require.NoError(t, tc.taskRepo.Update(ctx, task))
	preview = next().Tasks[task.ID]
	require.Equal(t, "Review @Tab expansion", preview.Prompt)
	require.True(t, preview.PreviewOnly)
	stored, err := tc.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, task.Prompt, stored.Prompt)
}

func TestBrowserFunctional_BlockedSwarmGroupingInChrome(t *testing.T) {
	for _, category := range []models.TaskCategory{models.CategoryActive, models.CategoryBacklog} {
		t.Run(string(category), func(t *testing.T) {
			testBlockedSwarmGrouping(t, category)
		})
	}
}

func testBlockedSwarmGrouping(t *testing.T, category models.TaskCategory) {
	bus := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(bus))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus})
	env.Echo.GET("/events/ws", env.Handler.LiveWebSocket)
	parent := createTask(t, env.Handler, "default", "Blocked swarm", func(task *models.Task) {
		task.Category, task.Status, task.SwarmRole = category, models.StatusBlocked, models.SwarmRoleParent
	})
	child := createTask(t, env.Handler, "default", "Merger", func(task *models.Task) {
		task.ParentTaskID, task.SwarmRole = &parent.ID, models.SwarmRoleMerger
		task.Status, task.Category = models.StatusFailed, models.CategoryCompleted
	})
	runTaskModelScenario(t, env.Echo, "/tasks?project_id=default", `
 const id='`+parent.ID+`', child='`+child.ID+`';
 await wait(()=>window.openVibelyTasks?.tasks.has(child));
 const store=window.openVibelyTasks;
 const check=async group=>{
   await wait(()=>document.querySelector('[data-task-list-group="'+group+'"] [data-task-list-row="'+id+'"]') &&
      document.querySelector('[data-kanban-category="'+group.toLowerCase()+'"] [data-task-id="'+id+'"]'));
   assert(store.tasks.get(id).category==='`+string(category)+`','saved category changed');
 };
 await check('Backlog');
 for (const status of ['pending','queued','running','failed']) {
   store.accept({scope:store.scope,sequence:store.sequence+1,tasks:{[child]:{...store.tasks.get(child),status}}});
   await check(status==='failed'?'Backlog':'Active');
 }
 `)
}

func TestLiveTasksPriorityBatching(t *testing.T) {
	bus := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(bus))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus})
	task := createAutomationLiveBoardTask(t, targetOwnerContext(t), stores.Stores.Tasks, "default", "Priority", models.CategoryBacklog)
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(targetOwnerContext(t))
		defer cancel()
		updates, err := bus.SubscribeTaskView("default")
		require.NoError(t, err)
		defer bus.Unsubscribe(updates)
		cmd := liveCommand{TaskState: true, ProjectID: "default", updates: updates}
		start := time.Now()
		frames := 0
		env.Handler.streamTasks(ctx, cmd, func(frame liveFrame) bool {
			frames++
			patch := frame.Data.(taskPatch)
			switch frames {
			case 1:
				require.True(t, patch.Snapshot)
				require.NoError(t, stores.Stores.Tasks.UpdateDetailProperty(ctx, task.ID, "priority", "3"))
			case 2:
				require.Zero(t, time.Since(start))
				require.Equal(t, 3, patch.Tasks[task.ID].Priority)
				for _, value := range []string{"4", "2"} {
					require.NoError(t, stores.Stores.Tasks.UpdateDetailProperty(ctx, task.ID, "priority", value))
				}
			case 3:
				require.Equal(t, 65*time.Millisecond, time.Since(start))
				require.Equal(t, 2, patch.Tasks[task.ID].Priority)
				return false
			}
			return true
		})
		require.Equal(t, 3, frames)
	})
}

func TestLiveTasksMixedActorBatch(t *testing.T) {
	tc := NewStoreTestContext(t)
	ctx, cancel := context.WithCancel(targetOwnerContext(t))
	defer cancel()
	task := createAutomationLiveBoardTask(t, ctx, tc.taskRepo, "default", "Original", models.CategoryBacklog)
	cmd := liveCommand{TaskState: true, ProjectID: "default", updates: make(chan events.TaskEvent, 2)}
	frames := 0
	tc.handler.streamTasks(ctx, cmd, func(frame liveFrame) bool {
		patch := frame.Data.(taskPatch)
		frames++
		if frames == 1 {
			require.True(t, patch.Snapshot)
			// Both changes are waiting before the board drains its update queue.
			task.Title = "Edited"
			require.NoError(t, tc.taskRepo.Update(ctx, task))
			for _, id := range []string{"alice", "bob"} {
				cmd.updates <- events.TaskEvent{Type: events.TaskProjectionChanged, ProjectID: "default", TaskID: task.ID, ActorUserID: id}
			}
			return true
		}
		require.False(t, patch.Snapshot)
		require.Equal(t, "Edited", patch.Tasks[task.ID].Title)
		require.Empty(t, patch.Tasks[task.ID].ActorUserID)
		return false
	})
	require.Equal(t, 2, frames)
}

func TestLiveTasksBulkMoveActor(t *testing.T) {
	bus := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(bus))
	env := wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: bus})
	var ids []string
	for _, title := range []string{"First", "Second"} {
		task := createTask(t, env.Handler, "default", title, func(tk *models.Task) { tk.Category = models.CategoryActive; tk.Status = models.StatusCompleted })
		ids = append(ids, task.ID)
	}
	other := createTask(t, env.Handler, "default", "Untouched", func(tk *models.Task) { tk.Category = models.CategoryBacklog })
	_, next := watchTaskState(t, env.Handler, "default")
	next()
	ctx := models.WithUserAction(models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID}))
	n, err := env.Handler.taskSvc.MoveCompletedActiveToCompleted(ctx, "default")
	require.NoError(t, err)
	require.Equal(t, len(ids), n)
	p := next()
	require.False(t, p.Snapshot)
	for _, id := range ids {
		require.Equal(t, models.CategoryCompleted, p.Positions[id].Category)
		require.Equal(t, models.BootstrapUserID, p.Positions[id].ActorUserID)
	}
	require.Empty(t, p.Positions[other.ID].ActorUserID)
	require.Empty(t, p.Tasks[other.ID].ActorUserID)
}

func TestSharedBoardRefreshAfterDelayedMembershipReload(t *testing.T) {
	stores := teststores.New(t)
	reads := &countingBoardStore{TaskStore: stores.Stores.Tasks}
	stores.Stores.Tasks = reads
	h := wireTestHandler(t, stores.Stores, testHandlerOptions{}).Handler
	local := createProject(t, h, "Foo")
	setRepoURL(t, h, local.ID, "https://github.com/acme/foo.git")
	shared := models.SharedProjectID("github.com/acme/foo")

	// Hold each reload until the immediate board read has already started.
	load := liveMembers
	defer func() { liveMembers = load }()
	connected := make(chan bool)
	var calls atomic.Int32
	liveMembers = func(ctx context.Context, handler *Handler, id string) map[string]bool {
		members := load(ctx, handler, id)
		if calls.Add(1) > 1 {
			select {
			case online := <-connected:
				if online {
					members["remote-copy"] = true
				}
			case <-ctx.Done():
			}
		}
		return members
	}
	_, next := watchTaskState(t, h, shared)
	require.True(t, next().Snapshot)
	for _, tc := range []struct {
		name   string
		online bool
		want   int32
	}{
		{"unchanged", false, 1},
		{"reconnect", true, 2},
		{"still connected", true, 1},
		{"disconnect", false, 2},
	} {
		before := reads.lists.Load()
		h.remoteSessions.serverChanged(models.BootstrapUserID, "box")
		require.Eventually(t, func() bool { return reads.lists.Load() > before }, 2*time.Second, 5*time.Millisecond, "immediate read")
		select {
		case connected <- tc.online:
		case <-time.After(2 * time.Second):
			t.Fatal("membership reload did not start")
		}
		count := func() int32 { return reads.lists.Load() - before }
		if tc.want == 2 {
			require.Eventually(t, func() bool { return count() == 2 }, 2*time.Second, 5*time.Millisecond, tc.name)
		}
		require.Never(t, func() bool { return count() > tc.want }, 150*time.Millisecond, 5*time.Millisecond, tc.name)
		t.Logf("%s: %d board reads", tc.name, count())
	}
}

func TestLiveTasksPaneInspectorLocation(t *testing.T) {
	b := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(b))
	tc := testContextFromHandler(t, wireTestHandler(t, stores.Stores, testHandlerOptions{broadcaster: b}), stores)
	task := createTask(t, tc.handler, "default", "Inspector location", func(tk *models.Task) { tk.Category = models.CategoryBacklog })
	client, next := watchTaskState(t, tc.handler, "default")
	next()
	client.send(t, liveCommand{ID: "pane", Op: "live", TaskPane: true, TaskID: task.ID, ProjectID: "default"})
	client.next(t, "pane", "task_inspector")
	ctx := targetOwnerContext(t)
	require.NoError(t, tc.handler.taskSvc.ArchiveTask(ctx, task.ID))
	fields := client.next(t, "pane", "task_inspector").Data.(map[string]any)
	require.NotZero(t, fields["archived_at"])
	require.NoError(t, tc.handler.taskSvc.TrashTask(ctx, task.ID))
	fields = client.next(t, "pane", "task_inspector").Data.(map[string]any)
	require.NotZero(t, fields["trashed_at"])
}

func TestLiveTasksFailedGoalEvaluation(t *testing.T) {
	bus := events.NewBroadcaster()
	stores := teststores.New(t, teststores.WithBroadcaster(bus)).Stores
	h := wireTestHandler(t, stores, testHandlerOptions{taskGoals: true, broadcaster: bus}).Handler
	ctx := targetOwnerContext(t)
	task := createTask(t, h, "default", "Tests and guide", func(task *models.Task) {
		task.Category = models.CategoryBacklog
		task.Status = models.StatusFailed
	})
	require.NoError(t, stores.TaskGoals.CreateOrReplace(ctx, &models.TaskGoal{TaskID: task.ID, GoalID: "goal", Objective: "Pass tests"}))
	_, next := watchTaskState(t, h, task.ProjectID)
	require.Empty(t, next().Tasks[task.ID].GoalProgress)
	hook := &models.LifecycleExecution{TaskID: task.ID, When: models.LifecycleAfterComplete, SkillKey: "evaluate_task_goal", Status: models.LifecycleExecRunning}
	require.NoError(t, stores.Lifecycle.CreateExecution(ctx, hook))
	change := events.TaskEvent{Type: events.TaskLifecycleExecutionChanged, TaskID: task.ID, ProjectID: task.ProjectID, ExecID: hook.ID}
	bus.Publish(change)
	card := next().Tasks[task.ID]
	require.Equal(t, models.StatusFailed, card.Status)
	require.Equal(t, models.CategoryBacklog, card.Category)
	require.Contains(t, card.GoalProgress, "may resume automatically")
	snapshot, err := h.readTaskSnapshot(ctx, liveCommand{Mode: "open", TaskPane: true, ProjectID: task.ProjectID, TaskID: task.ID})
	require.NoError(t, err)
	require.NotNil(t, snapshot.Pane)
	require.Contains(t, snapshot.Pane.Indicator, "Attempt failed")
	require.Equal(t, card.GoalProgress, snapshot.Pane.GoalProgress)
	hook.Status = models.LifecycleExecCompleted
	require.NoError(t, stores.Lifecycle.UpdateExecution(ctx, hook))
	bus.Publish(change)
	card = next().Tasks[task.ID]
	require.Equal(t, models.StatusFailed, card.Status)
	require.Empty(t, card.GoalProgress)
}
