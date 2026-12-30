package handler

import (
	"context"
	"net/url"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestTaskDetailCategoryTransitions(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	locations := []models.TaskCategory{models.CategoryActive, models.CategoryBacklog, models.CategoryCompleted, models.CategoryScheduled, models.LocationArchive, models.LocationTrash}
	for i, from := range locations {
		for j, to := range locations {
			if from == to || (to == models.CategoryScheduled && from != models.LocationArchive && from != models.LocationTrash) {
				continue
			}
			t.Run(string(from)+"_to_"+string(to), func(t *testing.T) {
				task := createTask(t, h, "default", t.Name(), func(task *models.Task) {
					task.Category = from
					if from == models.LocationArchive || from == models.LocationTrash {
						task.Category = models.CategoryBacklog
					}
					if from == models.CategoryCompleted {
						task.Status = models.StatusCompleted
					}
				})
				enabled := (i+j)%2 == 0
				scheduled := from == models.CategoryScheduled || to == models.CategoryScheduled
				if scheduled {
					createSchedule(t, h, task.ID, time.Now().Add(time.Hour), func(s *models.Schedule) { s.Enabled = enabled })
				}
				if from == models.LocationArchive || from == models.LocationTrash {
					if err := h.taskSvc.ArchiveTask(ctx, task.ID); err != nil {
						t.Fatal(err)
					}
					if from == models.LocationTrash {
						if err := h.taskSvc.TrashTask(ctx, task.ID); err != nil {
							t.Fatal(err)
						}
					}
				}
				before := h.workerSvc.QueueSize()
				rec := htmxPatch(e, "/tasks/"+task.ID+"/details/property?project_id=default", url.Values{"field": {"category"}, "value": {string(to)}, "original_category": {string(from)}})
				if from == models.CategoryScheduled && to != models.LocationArchive && to != models.LocationTrash {
					assertCode(t, rec, 409)
					to = models.CategoryScheduled
				} else {
					assertCode(t, rec, 200)
				}
				got, err := h.taskRepo.GetByID(ctx, task.ID)
				if err != nil {
					t.Fatal(err)
				}
				if got.Location() != to {
					t.Fatalf("got %s, want %s", got.Location(), to)
				}
				if to == models.CategoryActive {
					require.Equal(t, models.StatusPending, got.Status)
					require.Equal(t, before+1, h.workerSvc.QueueSize())
					// Selecting Active again must not enqueue another run.
					assertCode(t, htmxPatch(e, "/tasks/"+task.ID+"/details/property?project_id=default", url.Values{"field": {"category"}, "value": {"active"}, "original_category": {"active"}}), 200)
					require.Equal(t, before+1, h.workerSvc.QueueSize())
				}
				if from == models.LocationArchive && to == models.LocationTrash && got.ArchivedAt == nil {
					t.Fatal("lost Archive restore destination")
				}
				if from == models.CategoryActive && got.Hidden() && (got.Category != models.CategoryBacklog || got.Status != models.StatusCancelled) {
					t.Fatal("active task was not stopped before hiding")
				}
				schedules, err := h.scheduleRepo.ListByTask(ctx, task.ID)
				if err != nil || (scheduled && (len(schedules) != 1 || schedules[0].Enabled != enabled)) || (!scheduled && len(schedules) != 0) {
					t.Fatalf("schedule changed: %v %v", schedules, err)
				}
			})
		}
	}
}

func TestTaskDetailCategoryStaleOrMissingSchedule(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	task := createTask(t, h, "default", "Hidden", func(task *models.Task) { task.Category = models.CategoryBacklog })
	if err := h.taskSvc.TrashTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	path := "/tasks/" + task.ID + "/details/property?project_id=default"
	patch := func(from, to string, status int) {
		t.Helper()
		assertCode(t, htmxPatch(e, path, url.Values{"field": {"category"}, "value": {to}, "original_category": {from}}), status)
	}
	patch("backlog", "active", 409)
	patch("trash", "scheduled", 400)
	patch("trash", "archive", 200)
	patch("archive", "archive", 200)
	assertCode(t, htmxPatch(e, path, url.Values{"field": {"priority"}, "value": {"4"}}), 200)
	got, err := h.taskRepo.GetByID(ctx, task.ID)
	if err != nil || got.Location() != models.LocationArchive || got.Category != models.CategoryBacklog || got.Priority != 4 {
		t.Fatalf("unexpected task %v, %v", got, err)
	}
	if err := h.taskSvc.RestoreTask(ctx, task.ID); err != nil {
		t.Fatal(err)
	}
	patch("backlog", "scheduled", 400)
}

func TestTaskDetailCategoryFullEdit(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	task := createTask(t, h, "default", "Full edit", func(task *models.Task) { task.Category = models.CategoryBacklog })
	path := "/tasks/" + task.ID
	form := url.Values{"title": {task.Title}, "prompt": {task.Prompt}, "category": {"archive"}, "priority": {"2"}}
	assertCode(t, htmxPut(e, path, form), 200)
	form.Set("settings_hash", persistence.TaskSettingsFingerprint(task, nil))
	form.Set("category", "active")
	assertCode(t, htmxPut(e, path, form), 409)
	form.Del("settings_hash")
	form.Set("category", "archive")
	form.Set("prompt", "Updated while archived")
	assertCode(t, htmxPut(e, path, form), 200)
	form.Set("category", "scheduled")
	assertCode(t, htmxPut(e, path, form), 400)
	got, err := h.taskRepo.GetByID(ctx, task.ID)
	if err != nil || got.Location() != models.LocationArchive || got.Prompt != form.Get("prompt") || got.Category != models.CategoryBacklog {
		t.Fatalf("unexpected task %v, %v", got, err)
	}
	form.Set("category", "completed")
	assertCode(t, htmxPut(e, path, form), 200)
	got, err = h.taskRepo.GetByID(ctx, task.ID)
	if err != nil || got.Location() != models.CategoryCompleted {
		t.Fatalf("unexpected task %v, %v", got, err)
	}
}

func TestTaskDetailCategoryLifecycleActivation(t *testing.T) {
	for _, kind := range []string{"failed", "cancelled", "queued", "planner"} {
		for _, loc := range []models.TaskCategory{models.CategoryBacklog, models.LocationArchive, models.LocationTrash} {
			t.Run(kind+"/"+string(loc), func(t *testing.T) {
				h, e, configs := setupTestHandler(t)
				ctx := targetOwnerContext(t)
				agent := createAgent(t, configs)
				var id string
				if kind == "planner" {
					parent, err := h.swarmSvc.CreateSwarmTask(ctx, service.CreateSwarmTaskRequest{ProjectID: "default", Title: "Deferred swarm", Prompt: "Make a plan", Category: models.CategoryBacklog, Priority: 2, AgentID: &agent.ID, MaxWorkers: 2})
					require.NoError(t, err)
					id = parent.ID
				} else {
					task := createTask(t, h, "default", t.Name(), func(tk *models.Task) {
						tk.Category = models.CategoryBacklog
						tk.Status = models.StatusCancelled
						tk.AgentID = &agent.ID
						tk.Prompt = "original"
						if kind == "failed" {
							tk.Status = models.StatusFailed
						}
					})
					id = task.ID
					if kind == "queued" {
						require.NoError(t, h.threadInputRepo.CreateQueued(ctx, &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: id, AgentConfigID: agent.ID, InputMode: models.ThreadInputModeQueued, Content: "next message"}))
					} else {
						createExec(t, h, id, agent.ID, func(ex *models.Execution) {
							ex.Status = models.ExecFailed
							if kind == "cancelled" {
								ex.Status = models.ExecCancelled
							}
							ex.PromptSent = "next message"
							ex.IsFollowup = true
						})
					}
				}
				if loc != models.CategoryBacklog {
					require.NoError(t, h.taskSvc.ArchiveTask(ctx, id))
				}
				if loc == models.LocationTrash {
					require.NoError(t, h.taskSvc.TrashTask(ctx, id))
				}
				rec := htmxPatch(e, "/tasks/"+id+"/details/property?project_id=default", url.Values{"field": {"category"}, "value": {"active"}, "original_category": {string(loc)}})
				assertCode(t, rec, 200)
				got, err := h.taskRepo.GetByID(ctx, id)
				require.NoError(t, err)
				require.Equal(t, models.CategoryActive, got.Location())
				if kind == "planner" {
					planner, err := h.taskRepo.FindSwarmChildByRole(ctx, id, models.SwarmRolePlanner)
					require.NoError(t, err)
					require.NotNil(t, planner)
					return
				}
				execs, err := h.execRepo.ListByTaskChronological(ctx, id)
				require.NoError(t, err)
				count := 2
				if kind == "queued" {
					count = 1
				}
				require.Len(t, execs, count)
				last := execs[count-1]
				require.True(t, last.IsFollowup)
				require.Equal(t, "next message", last.PromptSent)
			})
		}
	}
}

func TestTaskDetailCategoryRetryRejectsChangedSelection(t *testing.T) {
	h, _, configs := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	agent := createAgent(t, configs)
	task := createTask(t, h, "default", t.Name(), func(task *models.Task) {
		task.Category = models.CategoryBacklog
		task.Status = models.StatusFailed
		task.AgentID = &agent.ID
	})
	createExec(t, h, task.ID, agent.ID, func(ex *models.Execution) {
		ex.Status = models.ExecFailed
		ex.IsFollowup = true
		ex.PromptSent = "retry this"
	})
	require.NoError(t, h.taskSvc.ArchiveTask(ctx, task.ID))
	h.taskSvc.SetFailedTaskThreadFollowupRetryHook(func(retryCtx context.Context, id string) (bool, error) {
		// Simulate a concurrent writer outside this handler's transfer reservation.
		changed, err := h.taskRepo.SetTaskVisibility(ctx, "default", id, "trash")
		require.NoError(t, err)
		require.True(t, changed)
		return h.RetryLatestFailedTaskThreadFollowup(retryCtx, id)
	})
	archived, err := h.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.NotNil(t, archived)
	err = h.taskSvc.QueueTaskFromDetails(ctx, archived)
	require.ErrorIs(t, err, persistence.ErrActiveLaneTaskChanged)
	got, err := h.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.LocationTrash, got.Location())
	require.NotNil(t, got.ArchivedAt)
	execs, err := h.execRepo.ListByTaskChronological(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, execs, 1)
}

func TestScheduledCategoryRunningRestore(t *testing.T) {
	for _, dest := range []string{"archive", "trash"} {
		t.Run(dest, func(t *testing.T) {
			h, e, configs := setupTestHandler(t)
			ctx := targetOwnerContext(t)
			task := createTask(t, h, "default", t.Name(), func(task *models.Task) { task.Category = models.CategoryBacklog; task.Status = models.StatusRunning })
			schedule := createSchedule(t, h, task.ID, time.Now().Add(time.Hour), func(s *models.Schedule) { s.RepeatType = models.RepeatDaily })
			createExec(t, h, task.ID, createAgent(t, configs).ID)
			patch := func(from, to string, status int) {
				t.Helper()
				assertCode(t, htmxPatch(e, "/tasks/"+task.ID+"/details/property?project_id=default", url.Values{"field": {"category"}, "original_category": {from}, "value": {to}}), status)
			}
			patch("scheduled", "active", 409)
			patch("scheduled", dest, 200)
			patch(dest, "backlog", 409)
			require.NoError(t, h.taskSvc.RestoreTask(ctx, task.ID))
			restored, err := h.taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.CategoryScheduled, restored.Location())
			require.Equal(t, models.StatusCancelled, restored.Status)
			saved, err := h.scheduleRepo.GetByID(ctx, schedule.ID)
			require.NoError(t, err)
			require.True(t, saved.Enabled)
			require.NoError(t, h.scheduleRepo.Delete(ctx, schedule.ID))
			got, err := h.taskRepo.GetByID(ctx, task.ID)
			require.NoError(t, err)
			require.Equal(t, models.CategoryBacklog, got.Location())
			require.Equal(t, models.StatusCancelled, got.Status)
		})
	}
}

func TestScheduledCategoryFullEditRejectsActivation(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	task := createTask(t, h, "default", t.Name(), func(task *models.Task) {
		task.Category = models.CategoryCompleted
		task.Status = models.StatusCompleted
	})
	form := url.Values{"title": {task.Title}, "prompt": {task.Prompt}, "category": {"active"}, "priority": {"2"}}
	schedule := createSchedule(t, h, task.ID, time.Now().Add(time.Hour), func(s *models.Schedule) { s.Enabled = false })
	assertCode(t, htmxPut(e, "/tasks/"+task.ID, form), 409)
	stored, err := h.taskRepo.GetByID(ctx, task.ID)
	require.NoError(t, err)
	require.Equal(t, models.CategoryScheduled, stored.Category)
	require.Equal(t, models.StatusCompleted, stored.Status)
	require.Zero(t, h.workerSvc.QueueSize())
	paused, err := h.scheduleRepo.GetByID(ctx, schedule.ID)
	require.NoError(t, err)
	require.False(t, paused.Enabled)
	require.Nil(t, paused.LastRun)
}
