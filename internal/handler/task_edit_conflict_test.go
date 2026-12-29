package handler

import (
	"net/http"
	"net/url"
	"regexp"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

func TestTaskEditConflict(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	p := createProject(t, h, "Editing")
	task := createTask(t, h, p.ID, "Shared task", backlog)
	path := "/tasks/" + task.ID
	project := "?project_id=" + p.ID
	hash := func() string {
		r := htmxGet(e, path+project+"&tab=details")
		require.Equal(t, 200, r.Code)
		m := regexp.MustCompile(`name="settings_hash" value="([a-f0-9]{64})"`).FindStringSubmatch(r.Body.String())
		require.Len(t, m, 2)
		return m[1]
	}
	form := url.Values{"title": {task.Title}, "prompt": {task.Prompt}, "priority": {"3"}, "category": {"backlog"}, "settings_hash": {hash()}}
	property := path + "/details/property" + project
	r := htmxPatch(e, property, url.Values{"field": {"priority"}, "value": {"4"}})
	require.Less(t, r.Code, 300, r.Body.String())
	r = htmxPut(e, path+project, form)
	require.Equal(t, http.StatusConflict, r.Code)
	require.Equal(t, "none", r.Header().Get("HX-Reswap"))
	require.Equal(t, "true", r.Header().Get("X-Task-Edit-Conflict"))
	require.Contains(t, r.Header().Get("HX-Trigger"), "This task changed")
	form.Set("settings_hash", hash())
	edit := func(value string) int {
		return htmxPatch(e, property, url.Values{"field": {"prompt"}, "value": {value}, "original_prompt": {task.Prompt}}).Code
	}
	require.Less(t, edit("Alice's edit"), 300)
	require.Equal(t, http.StatusConflict, edit("Bob's draft"))
	require.Equal(t, http.StatusConflict, htmxPut(e, path+project, form).Code)
	got, err := h.taskRepo.GetByID(targetOwnerContext(t), task.ID)
	require.NoError(t, err)
	require.Equal(t, "Alice's edit", got.Prompt)
	require.Equal(t, 4, got.Priority)
	form.Set("settings_hash", hash())
	form.Set("prompt", "Fresh draft")
	require.NoError(t, h.taskRepo.UpdateStatus(targetOwnerContext(t), task.ID, models.StatusFailed))
	r = htmxPut(e, path+project, form)
	require.Less(t, r.Code, 400, r.Body.String())
	got, err = h.taskRepo.GetByID(targetOwnerContext(t), task.ID)
	require.NoError(t, err)
	require.Equal(t, "Fresh draft", got.Prompt)
	require.Equal(t, models.StatusFailed, got.Status)
}

func TestRemoteTaskEditConflict(t *testing.T) {
	e := newActionEnv(t)
	task, ref := e.task(t, "Shared task", backlog)
	base := persistence.TaskSettingsFingerprint(e.reload(t, task.ID), nil)
	args := updateTaskArgs{SettingsHash: base, TaskRef: ref, Title: "Renamed", Prompt: "First change", Priority: "3", Category: models.CategoryBacklog}
	_, res := runAction[struct{}](t, e.h, e.ctx, "task.update.checked", args)
	requireOK(t, res)
	args.Prompt = "Stale"
	_, res = runAction[struct{}](t, e.h, e.ctx, "task.update.checked", args)
	require.Equal(t, "status:409", res.Code)
	_, res = runAction[*models.Task](t, e.h, e.ctx, "task.property.checked", taskPropertyArgs{TaskRef: ref, Field: "prompt", Value: "Stale", OriginalPrompt: &task.Prompt})
	require.Equal(t, "status:409", res.Code)
	require.Equal(t, "First change", e.reload(t, task.ID).Prompt)
}

func TestTaskEditConcurrentSaves(t *testing.T) {
	e := newActionEnv(t)
	task, _ := e.task(t, "Concurrent", backlog)
	original := e.reload(t, task.ID)
	ctx := persistence.WithTaskEditBase(e.ctx, task.ID, persistence.TaskSettingsFingerprint(original, nil))
	results := make(chan error, 2)
	for _, prompt := range []string{"Alice", "Bob"} {
		draft := *original
		draft.Prompt = prompt
		go func() { results <- e.h.taskRepo.Update(ctx, &draft) }()
	}
	a, b := <-results, <-results
	if a != nil {
		a, b = b, a
	}
	require.NoError(t, a)
	require.ErrorIs(t, b, persistence.ErrTaskEditConflict)
}

func TestTaskEditGoalConflict(t *testing.T) {
	e := newActionEnv(t)
	task, ref := e.task(t, "Goal conflict", backlog)
	original := e.reload(t, task.ID)
	args := updateTaskArgs{TaskRef: ref, SettingsHash: persistence.TaskSettingsFingerprint(original, nil), Title: original.Title, Prompt: original.Prompt, Category: original.Category, Priority: "3", Goal: goalEdit{Present: true, Text: "Stale objective"}}
	goal, res := runAction[*models.TaskGoal](t, e.h, e.ctx, "task.goal", taskGoalArgs{TaskRef: ref, Op: "set", Goal: "New objective"})
	requireOK(t, res)
	_, res = runAction[struct{}](t, e.h, e.ctx, "task.update.checked", args)
	require.Equal(t, "status:409", res.Code)
	require.Equal(t, "New objective", e.h.loadTaskGoal(e.ctx, task.ID).Objective)
	args.SettingsHash = persistence.TaskSettingsFingerprint(e.reload(t, task.ID), goal)
	args.Goal.Text = "Updated objective"
	_, res = runAction[struct{}](t, e.h, e.ctx, "task.update.checked", args)
	requireOK(t, res)
	require.Equal(t, "Updated objective", e.h.loadTaskGoal(e.ctx, task.ID).Objective)
}

func TestTaskEditAutoPRRepository(t *testing.T) {
	h, e, _, stores := setupTestHandlerWithStores(t)
	p := createProject(t, h, "Edit repository")
	task := createTask(t, h, p.ID, "Fork task", backlog)
	read := func() *models.Task {
		current, err := h.taskRepo.GetByID(targetOwnerContext(t), task.ID)
		require.NoError(t, err)
		return current
	}
	path := "/tasks/" + task.ID + "?project_id=" + p.ID
	form := url.Values{"title": {task.Title}, "prompt": {task.Prompt}, "priority": {"3"}, "category": {"backlog"}, "settings_hash": {persistence.TaskSettingsFingerprint(read(), nil)}, "git_auto_action": {"create_pr"}, "auto_pr_target": {"project"}}
	res := htmxPut(e, path, form)
	require.Equal(t, http.StatusOK, res.Code, res.Body.String())
	require.NotNil(t, read().AutoPRTargetURL)
	require.Empty(t, *read().AutoPRTargetURL)
	form.Set("auto_pr_target", "inherit")
	require.Equal(t, http.StatusConflict, htmxPut(e, path, form).Code)
	form.Set("settings_hash", persistence.TaskSettingsFingerprint(read(), nil))
	require.Equal(t, http.StatusOK, htmxPut(e, path, form).Code)
	require.Nil(t, read().AutoPRTargetURL)
	require.NoError(t, stores.Stores.TaskPullRequests.Upsert(targetOwnerContext(t), &models.TaskPullRequest{TaskID: task.ID, PRNumber: 7, PRURL: "https://github.com/team/repo/pull/7", PRState: "open"}))
	form.Set("settings_hash", persistence.TaskSettingsFingerprint(read(), nil))
	form.Set("auto_pr_target", "project")
	require.Equal(t, http.StatusOK, htmxPut(e, path, form).Code)
	require.Empty(t, *read().AutoPRTargetURL)
}
