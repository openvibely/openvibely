package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func postTaskLifecycle(t *testing.T, e *echo.Echo, task *models.Task, action string) {
	t.Helper()
	rec := htmxPost(e, "/tasks/"+task.ID+"/"+action, url.Values{"project_id": {task.ProjectID}})
	assertCode(t, rec, http.StatusNoContent)
}

// Check all four projections separately. A task in Trash can still carry its
// archive timestamp, but may only appear in the Trash view.
func checkTaskLocation(t *testing.T, e *echo.Echo, task *models.Task, location string) {
	t.Helper()
	for _, view := range []struct {
		path, marker string
		visible      bool
	}{
		{"/tasks?", `id="task-` + task.ID + `"`, location == "board"},
		{"/tasks/sidebar?", `data-task-list-row="` + task.ID + `"`, location == "board"},
		{"/tasks/archive?", `data-id="` + task.ID + `"`, location == "archive"},
		{"/tasks/archive?view=trash&", `data-id="` + task.ID + `"`, location == "trash"},
	} {
		rec := htmxGet(e, view.path+"project_id="+task.ProjectID)
		assertCode(t, rec, http.StatusOK)
		active, _, _ := strings.Cut(rec.Body.String(), "<template data-other-view")
		require.Equal(t, view.visible, strings.Contains(active, view.marker), "%s for %q in %s", view.path, task.Title, location)
	}
}

// Capture the same deletion timestamps the Trash page supplies at confirmation.
func taskPurgeForm(t *testing.T, h *Handler, tasks ...*models.Task) url.Values {
	t.Helper()
	form := url.Values{"project_id": {tasks[0].ProjectID}, "view": {"trash"}}
	for _, task := range tasks {
		saved, err := h.taskRepo.GetByID(targetOwnerContext(t), task.ID)
		require.NoError(t, err)
		require.NotNil(t, saved)
		require.NotNil(t, saved.TrashedAt)
		form.Add("task_id", task.ID)
		form.Set("trashed_at_"+task.ID, saved.TrashedAt.UTC().Format(time.RFC3339Nano))
	}
	return form
}

func TestTaskLifecycleDeleteRestoreAndPurge(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	task := createTask(t, h, "default", "Reversible deletion", func(task *models.Task) { task.Category = models.CategoryBacklog })
	file := filepath.Join(uploadsDir, "evidence.txt")
	require.NoError(t, os.WriteFile(file, []byte("evidence"), 0600))
	attachment := &models.Attachment{TaskID: task.ID, FileName: "evidence.txt", FilePath: file, MediaType: "text/plain"}
	require.NoError(t, h.attachmentRepo.Create(ctx, attachment))
	path := "/tasks/" + task.ID
	checkTaskLocation(t, e, task, "board")
	assertCode(t, htmxDelete(e, path), http.StatusOK)
	checkTaskLocation(t, e, task, "trash")
	assertCode(t, htmxGet(e, path+"/thread"), http.StatusOK)
	require.FileExists(t, file)
	stale := taskPurgeForm(t, h, task)
	postTaskLifecycle(t, e, task, "restore")
	checkTaskLocation(t, e, task, "board")
	// A stale purge confirmation cannot permanently delete a restored task.
	assertCode(t, htmxPost(e, path+"/purge", stale), http.StatusConflict)
	saved, err := h.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, saved)
	require.Equal(t, task.Category, saved.Category)
	require.FileExists(t, file)
	postTaskLifecycle(t, e, task, "trash")
	// A second deletion also invalidates the old confirmation, even though
	// the task is back in Trash by the time the first tab posts its request.
	assertCode(t, htmxPost(e, path+"/purge", stale), http.StatusConflict)
	checkTaskLocation(t, e, task, "trash")
	require.FileExists(t, file)
	assertCode(t, htmxPost(e, path+"/purge", taskPurgeForm(t, h, task)), http.StatusNoContent)
	checkTaskLocation(t, e, task, "purged")
	saved, err = h.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Nil(t, saved)
	require.NoFileExists(t, file)
}

func TestTaskLifecycleArchiveRoundTripAndDeleteAll(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	completed := func(task *models.Task) {
		task.Category = models.CategoryCompleted
		task.Status = models.StatusCompleted
	}
	archived := createTask(t, h, "default", "Archived report", completed)
	ordinary := createTask(t, h, "default", "Visible report", completed)
	postTaskLifecycle(t, e, archived, "archive")
	checkTaskLocation(t, e, archived, "archive")
	assertCode(t, htmxDelete(e, "/tasks/completed?project_id=default"), http.StatusOK)
	checkTaskLocation(t, e, ordinary, "trash")
	checkTaskLocation(t, e, archived, "archive")
	postTaskLifecycle(t, e, archived, "trash")
	checkTaskLocation(t, e, archived, "trash")
	postTaskLifecycle(t, e, archived, "restore")
	checkTaskLocation(t, e, archived, "archive")
	postTaskLifecycle(t, e, archived, "restore")
	checkTaskLocation(t, e, archived, "board")
	saved, err := h.taskRepo.GetByID(targetOwnerContext(t), archived.ID)
	require.NoError(t, err)
	require.NotNil(t, saved)
	require.Equal(t, archived.Category, saved.Category)
	require.Equal(t, archived.Status, saved.Status)
}

func TestTaskLifecycleFollowUp(t *testing.T) {
	for _, location := range []string{"archive", "trash"} {
		t.Run(location, func(t *testing.T) {
			h, e, configs := setupTestHandler(t)
			agent := createAgent(t, configs)
			task := createTask(t, h, "default", "Continue research", func(task *models.Task) {
				task.Category = models.CategoryCompleted
				task.Status = models.StatusCompleted
				task.AgentID = &agent.ID
			})
			postTaskLifecycle(t, e, task, "archive")
			if location == "trash" {
				postTaskLifecycle(t, e, task, "trash")
			}
			path := "/tasks/" + task.ID + "/thread"
			assertCode(t, htmxPost(e, path, url.Values{"message": {"  "}}), http.StatusBadRequest)
			checkTaskLocation(t, e, task, location)
			assertCode(t, htmxPost(e, path, url.Values{"message": {"Please continue"}}), http.StatusOK)
			checkTaskLocation(t, e, task, "board")
			saved, err := h.taskRepo.GetByID(targetOwnerContext(t), task.ID)
			require.NoError(t, err)
			require.NotNil(t, saved)
			require.Equal(t, models.CategoryActive, saved.Category)
		})
	}
}

func TestTaskLifecyclePersonalPinsAndPermissions(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	h := tc.handler
	ctx := targetOwnerContext(t)
	h.SetProjectAccessService(service.NewProjectAccessService(tc.stores.ProjectAccess))
	invite, err := h.organizationSvc.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	bob, err := h.organizationSvc.Accept(ctx, invite, "bob", "bob-password-long", "")
	require.NoError(t, err)
	login := func(name string) *http.Cookie {
		return orgCookie(t, orgRequest(e, http.MethodPost, "/login", url.Values{"username": {name}, "password": {name + "-password-long"}}, nil))
	}
	owner, viewer := login("alice"), login("bob")
	require.NoError(t, tc.stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", bob.UserID, "viewer"))
	task := createTask(t, h, "default", "Shared document")
	post := func(cookie *http.Cookie, taskID, action string, want int) {
		t.Helper()
		rec := orgRequest(e, http.MethodPost, "/tasks/"+taskID+"/"+action, url.Values{"project_id": {"default"}}, cookie)
		assertCode(t, rec, want)
	}
	pinned := func(cookie *http.Cookie, want bool) {
		t.Helper()
		rec := orgRequest(e, http.MethodGet, "/tasks/sidebar?project_id=default", nil, cookie)
		assertCode(t, rec, http.StatusOK)
		body := rec.Body.String()
		require.Equal(t, 1, strings.Count(body, `data-task-list-row="`+task.ID+`"`))
		require.Equal(t, want, strings.Contains(body, `data-task-list-group="Pinned"`))
	}
	post(viewer, task.ID, "pin", http.StatusNoContent)
	pinned(viewer, true)
	pinned(owner, false)
	post(owner, task.ID, "pin", http.StatusNoContent)
	post(viewer, task.ID, "unpin", http.StatusNoContent)
	pinned(owner, true)
	pinned(viewer, false)
	post(viewer, task.ID, "pin", http.StatusNoContent)
	for _, action := range []string{"archive", "trash", "restore", "purge"} {
		post(viewer, task.ID, action, http.StatusForbidden)
	}
	post(owner, task.ID, "archive", http.StatusNoContent)
	post(owner, task.ID, "restore", http.StatusNoContent)
	pinned(owner, false)
	pinned(viewer, false)

	private := createProject(t, h, "Owner only")
	policy, err := tc.stores.ProjectAccess.Get(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), private.ID)
	require.NoError(t, err)
	policy.Visibility = "private"
	require.NoError(t, tc.stores.ProjectAccess.Update(ctx, models.BootstrapUserID, *policy))
	secret := createTask(t, h, private.ID, "Private document")
	for _, action := range []string{"pin", "unpin", "archive", "trash", "restore", "purge"} {
		post(viewer, secret.ID, action, http.StatusNotFound)
	}
	checkAllProjects := func(page string, visible bool) {
		t.Helper()
		path := page + "?project_id=" + models.AllProjectsID
		ownerView := orgRequest(e, http.MethodGet, path, nil, owner)
		assertCode(t, ownerView, http.StatusOK)
		require.Equal(t, visible, strings.Contains(ownerView.Body.String(), secret.Title), page)
		require.Equal(t, visible, strings.Contains(ownerView.Body.String(), task.Title), page)
		viewerView := orgRequest(e, http.MethodGet, path, nil, viewer)
		assertCode(t, viewerView, http.StatusOK)
		require.Equal(t, visible, strings.Contains(viewerView.Body.String(), task.Title), page)
		assertNotContains(t, viewerView, secret.Title)
	}
	checkAllProjects("/tasks/sidebar", true)
	assertCode(t, orgRequest(e, http.MethodPost, "/tasks/"+secret.ID+"/archive", url.Values{"project_id": {private.ID}}, owner), http.StatusNoContent)
	archive := orgRequest(e, http.MethodGet, "/tasks/archive?project_id="+private.ID, nil, viewer)
	assertCode(t, archive, http.StatusNotFound)
	assertNotContains(t, archive, secret.Title)
	post(owner, task.ID, "archive", http.StatusNoContent)
	checkAllProjects("/tasks/archive", true)
	checkAllProjects("/tasks/sidebar", false)
	form := url.Values{"project_id": {models.AllProjectsID}, "task_id": {task.ID}, "view": {"archive"}}
	assertCode(t, orgRequest(e, http.MethodPost, "/tasks/archive/trash", form, viewer), http.StatusForbidden)
}

func TestTaskLifecycleBulkProjectBoundary(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	other := createProject(t, h, "Other workspace")
	first := createTask(t, h, "default", "First task")
	second := createTask(t, h, "default", "Second task")
	foreign := createTask(t, h, other.ID, "Another project")
	for _, task := range []*models.Task{first, second, foreign} {
		postTaskLifecycle(t, e, task, "archive")
	}
	bulk := func(action, view string, ids ...string) int {
		return htmxPost(e, "/tasks/archive/"+action, url.Values{"project_id": {"default"}, "task_id": ids, "view": {view}}).Code
	}
	require.Equal(t, 4, bulk("trash", "archive", first.ID, foreign.ID)/100)
	checkTaskLocation(t, e, foreign, "archive")
	checkTaskLocation(t, e, first, "archive")
	require.Equal(t, http.StatusOK, bulk("trash", "archive", first.ID, second.ID))
	checkTaskLocation(t, e, first, "trash")
	checkTaskLocation(t, e, second, "trash")
	stale := taskPurgeForm(t, h, second, first)
	require.Equal(t, http.StatusOK, bulk("restore", "trash", first.ID))
	postTaskLifecycle(t, e, first, "trash")
	assertCode(t, htmxPost(e, "/tasks/archive/purge", stale), http.StatusConflict)
	checkTaskLocation(t, e, second, "trash")
	require.Equal(t, http.StatusOK, bulk("restore", "trash", first.ID))
	assertCode(t, htmxPost(e, "/tasks/archive/purge", taskPurgeForm(t, h, second)), http.StatusOK)
	checkTaskLocation(t, e, first, "archive")
	checkTaskLocation(t, e, second, "purged")
	checkTaskLocation(t, e, foreign, "archive")
}

func TestTaskLifecycleStoppedPendingTaskRestoresToBacklog(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	task := createTask(t, h, "default", "Restore stopped work", func(t *models.Task) { t.Category = models.CategoryActive; t.Status = models.StatusPending })
	postTaskLifecycle(t, e, task, "archive")
	checkTaskLocation(t, e, task, "archive")
	postTaskLifecycle(t, e, task, "restore")
	checkTaskLocation(t, e, task, "board")
	ctx := targetOwnerContext(t)
	_, err := h.taskSvc.ListTaskReferences(ctx, task.ProjectID)
	require.NoError(t, err)
	saved, err := h.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryBacklog, saved.Category)
	require.Equal(t, models.StatusCancelled, saved.Status)
}

func TestTaskLifecycleStaleBoardMovesPreserveRestoreCategory(t *testing.T) {
	for _, action := range []string{"archive", "trash"} {
		t.Run(action, func(t *testing.T) {
			h, e, _ := setupTestHandler(t)
			backlog := func(task *models.Task) { task.Category = models.CategoryBacklog }
			visible := createTask(t, h, "default", "Still visible", backlog)
			hidden := createTask(t, h, "default", "Hidden in another tab", backlog)
			postTaskLifecycle(t, e, hidden, action)
			for _, category := range []string{"completed", "active", "scheduled"} {
				form := url.Values{"project_id": {"default"}, "category": {category}}
				assertCode(t, htmxPatch(e, "/tasks/"+hidden.ID+"/category", form), http.StatusConflict)
				form.Set("task_ids", visible.ID+","+hidden.ID)
				assertCode(t, htmxPatch(e, "/tasks/batch-category", form), http.StatusConflict)
			}
			postTaskLifecycle(t, e, hidden, "restore")
			for _, id := range []string{visible.ID, hidden.ID} {
				saved, err := h.taskRepo.GetByID(targetOwnerContext(t), id)
				require.NoError(t, err)
				require.NotNil(t, saved)
				require.Equal(t, models.CategoryBacklog, saved.Category)
				require.False(t, saved.Hidden())
			}
		})
	}
}

func TestTaskLifecycleBulkPurgePartialToast(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	first := createTask(t, h, "default", "First")
	middle := createTask(t, h, "default", "Busy")
	last := createTask(t, h, "default", "Last")
	for _, task := range []*models.Task{first, middle, last} {
		postTaskLifecycle(t, e, task, "trash")
	}
	release, ok := h.reserveTaskDeletion(middle.ID)
	require.True(t, ok)
	defer release()
	rec := htmxPost(e, "/tasks/archive/purge", taskPurgeForm(t, h, first, middle, last))
	assertCode(t, rec, http.StatusOK)
	require.JSONEq(t, `{"taskUpdated":{"target":"body","project_id":"default"},"openvibelyToast":{"target":"body","status":"failed","message":"2 tasks permanently deleted. 1 task could not be deleted."}}`, rec.Header().Get("HX-Trigger"))
	require.Contains(t, rec.Body.String(), `data-id="`+middle.ID+`"`)
	checkTaskLocation(t, e, first, "purged")
	checkTaskLocation(t, e, middle, "trash")
	checkTaskLocation(t, e, last, "purged")
}

func TestTaskLifecycleBulkPurgeCleanupToast(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	task := createTask(t, h, "default", "Cleanup failure")
	// A nonempty directory cannot be removed as an attachment file.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "keep"), []byte("data"), 0600))
	require.NoError(t, h.attachmentRepo.Create(targetOwnerContext(t), &models.Attachment{TaskID: task.ID, FileName: "a.txt", FilePath: dir, MediaType: "text/plain"}))
	postTaskLifecycle(t, e, task, "trash")
	rec := htmxPost(e, "/tasks/archive/purge", taskPurgeForm(t, h, task))
	assertCode(t, rec, http.StatusOK)
	require.Contains(t, rec.Header().Get("HX-Trigger"), "1 task permanently deleted. Cleanup failed for 1 task.")
	checkTaskLocation(t, e, task, "purged")
}

func TestTaskLifecycleStopBeforeHiding(t *testing.T) {
	for _, action := range []string{"archive", "trash"} {
		t.Run(action, func(t *testing.T) {
			h, e, configs := setupTestHandler(t)
			agent := createAgent(t, configs)
			ctx := targetOwnerContext(t)
			task := createTask(t, h, "default", "Running", func(task *models.Task) {
				task.Category = models.CategoryActive
				task.Status = models.StatusRunning
				task.AgentID = &agent.ID
			})
			run := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, Status: models.ExecRunning, PromptSent: "run"}
			require.NoError(t, h.execRepo.Create(ctx, run))
			postTaskLifecycle(t, e, task, action)
			hidden, err := h.taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.True(t, hidden.Hidden())
			require.Equal(t, models.CategoryBacklog, hidden.Category)
			require.Equal(t, models.StatusCancelled, hidden.Status)
			// A delayed worker completion must leave the same restore destination.
			h.completeWithCancellation(ctx, run.ID, task.ID, "", 0, 0, 0)
			postTaskLifecycle(t, e, task, "restore")
			checkTaskLocation(t, e, task, "board")
			saved, err := h.taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.CategoryBacklog, saved.Category)
			require.Equal(t, models.StatusCancelled, saved.Status)

			idle := createTask(t, h, "default", "Idle", func(task *models.Task) {
				task.Category = models.CategoryScheduled
				task.Status = models.StatusPending
			})
			postTaskLifecycle(t, e, idle, action)
			postTaskLifecycle(t, e, idle, "restore")
			saved, err = h.taskRepo.GetByID(ctx, idle.ID)
			require.NoError(t, err)
			require.False(t, saved.Hidden())
			require.Equal(t, models.CategoryScheduled, saved.Category)
			require.Equal(t, models.StatusPending, saved.Status)
		})
	}
}

// Inject a follow-up after schedule creation reads the task, before it writes.
type followupAfterTaskRead struct {
	persistence.TaskStore
	submit func()
}

func (r *followupAfterTaskRead) GetByID(ctx context.Context, id string) (*models.Task, error) {
	task, err := r.TaskStore.GetByID(ctx, id)
	if err == nil && r.submit != nil {
		submit := r.submit
		r.submit = nil
		submit()
	}
	return task, err
}

func TestTaskLifecycleScheduleQueuedFollowup(t *testing.T) {
	testScheduleQueuedFollowup(t, "before")
	testScheduleQueuedFollowup(t, "during")
}

func testScheduleQueuedFollowup(t *testing.T, timing string) {
	for _, action := range []string{"stop", "archive", "trash"} {
		t.Run(timing+"/"+action, func(t *testing.T) {
			h, e, _ := setupTestHandler(t)
			ctx := targetOwnerContext(t)
			task := createTask(t, h, "default", "Queued follow-up", func(task *models.Task) {
				task.Category = models.CategoryCompleted
				task.Status = models.StatusCompleted
			})
			run := &models.Execution{TaskID: task.ID, PromptSent: "follow up", IsFollowup: true}
			submit := func() {
				started, err := h.execRepo.CreateDirectTaskFollowupOrQueue(ctx, run, &models.ThreadInput{Content: run.PromptSent})
				require.NoError(t, err)
				require.True(t, started)
			}
			repo := h.taskRepo
			if timing == "before" {
				submit()
			} else {
				repo = &followupAfterTaskRead{TaskStore: repo, submit: submit}
			}
			schedules := service.NewScheduleActionService(repo, h.scheduleRepo, h.workerSvc)
			result, err := schedules.CreateAbsoluteForTask(ctx, service.CreateAbsoluteScheduleForTaskRequest{TaskID: task.ID, ProjectID: task.ProjectID, RunAt: time.Now().Add(time.Hour), RepeatType: models.RepeatDaily, RepeatInterval: 1})
			require.NoError(t, err)
			require.Empty(t, result.Warnings)
			card, err := h.taskSvc.BoardTask(ctx, task.ProjectID, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.CategoryScheduled, card.Category)
			require.Equal(t, models.StatusQueued, card.Status)
			checkTaskLocation(t, e, task, "board")
			if action == "stop" {
				_, err := actCancelTask(h, ctx, cancelTaskArgs{TaskRef: TaskRef{TaskID: task.ID, ProjectID: task.ProjectID}})
				require.NoError(t, err)
			} else {
				postTaskLifecycle(t, e, task, action)
				checkTaskLocation(t, e, task, action)
			}
			saved, err := h.execRepo.GetByID(ctx, run.ID)
			require.NoError(t, err)
			require.Equal(t, models.ExecCancelled, saved.Status)
			schedule, err := h.scheduleRepo.GetByID(ctx, result.Schedule.ID)
			require.NoError(t, err)
			require.True(t, schedule.Enabled)
			require.True(t, schedule.NextRun.Equal(*result.Schedule.NextRun))
		})
	}
}

func TestTaskLifecycleRemoteArchiveProjectLabels(t *testing.T) {
	hub := &remote.Hub{}
	t.Cleanup(hub.Shutdown)
	local := teststores.New(t)
	env := wireTestHandler(t, remote.Wrap(local.Stores, &remote.Router{Hub: hub}), testHandlerOptions{})
	env.Handler.SetRemote(hub, nil)
	srv, _, owner := fakeRemoteOV(t, "secret")
	p := createProject(t, owner, "Website")
	for _, action := range []string{"archive", "trash"} {
		task := createTask(t, owner, p.ID, "Remote "+action, backlog)
		_, err := owner.taskRepo.SetTaskVisibility(targetOwnerContext(t), p.ID, task.ID, action)
		require.NoError(t, err)
	}
	rec := httptest.NewRecorder()
	env.Echo.ServeHTTP(rec, serversRequest(http.MethodPost, "/servers", url.Values{"name": {"Mac Mini"}, "url": {srv.URL}, "username": {"alice"}, "password": {"secret"}}))
	assertCode(t, rec, http.StatusOK)
	// Initial rendering uses the current catalog. Late arrivals are handled by the browser.
	require.Eventually(t, func() bool {
		for _, group := range env.Handler.remoteServerGroups(targetOwnerContext(t)) {
			for _, project := range group.Projects {
				if project.Name == p.Name {
					return true
				}
			}
		}
		return false
	}, 5*time.Second, 20*time.Millisecond)
	check := func(req *http.Request) {
		t.Helper()
		rec := httptest.NewRecorder()
		env.Echo.ServeHTTP(rec, req)
		assertCode(t, rec, http.StatusOK)

		require.Equal(t, 2, strings.Count(rec.Body.String(), `data-label="Project">Website</td>`))
		require.Equal(t, 2, strings.Count(rec.Body.String(), `data-label="Server">Mac Mini</td>`))
	}
	check(serversRequest(http.MethodGet, "/tasks/archive?project_id="+models.AllProjectsID, nil))
	patch, err := env.Handler.readTaskChanges(targetOwnerContext(t), models.AllProjectsID, taskSortPreferences{}, nil, nil)
	require.NoError(t, err)
	require.Len(t, patch.Tasks, 2)
	for _, task := range patch.Tasks {
		require.Equal(t, "Website", task.ProjectName)
		require.Equal(t, "Mac Mini", task.ServerLabel)
		require.NotEmpty(t, task.ArchivedExact+task.TrashedExact)
	}
	task := createTask(t, env.Handler, "default", "Local report", backlog)
	postTaskLifecycle(t, env.Echo, task, "archive")
	check(serversRequest(http.MethodPost, "/tasks/archive/restore", url.Values{"project_id": {models.AllProjectsID}, "task_id": {task.ID}, "view": {"archive"}}))
}
