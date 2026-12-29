package handler

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestTaskDetailPropertyIsScopedAndPreservesOtherFields(t *testing.T) {
	h, e, _ := setupTestHandler(t)
	p := createProject(t, h, "Details")
	other := createProject(t, h, "Other")
	task := createTask(t, h, p.ID, "Task", func(task *models.Task) {
		task.Status = models.StatusRunning
		task.Category = models.CategoryActive
		task.WorktreeBranch = "task/example"
	})
	options, err := h.llmConfigRepo.ListBadgeOptions(targetOwnerContext(t))
	if err != nil || len(options) == 0 {
		t.Fatalf("fixture models: %v", err)
	}
	for _, test := range []struct {
		field, value, project string
		status                int
	}{
		{"auto_pr_target", "project", p.ID, 400},
		{"git_auto_action", "create_pr", p.ID, 200},
		{"auto_pr_target", "project", other.ID, 404},
		{"git_auto_trigger", "goal_achieved", p.ID, 200},
		{"merge_target_branch", "release/v1", p.ID, 200},
		{"git_auto_trigger", "either", p.ID, 400},
		{"git_auto_action", "draft", p.ID, 400},
		{"git_auto_action", "off", other.ID, 404},
		{"merge_target_branch", "../invalid", p.ID, 400},
		{"merge_target_branch", "task/example", p.ID, 400},
		{"merge_target_branch", "refs/heads/task/example", p.ID, 400},
		{"auto_merge", "true", p.ID, 200},
		{"auto_merge_on_goal_achieved", "true", p.ID, 200},
		{"auto_merge", "false", p.ID, 200},
		{"auto_merge", "true", p.ID, 200},
		{"auto_merge", "invalid", p.ID, 400},
		{"auto_merge", "false", other.ID, 404},
		{"priority", "4", p.ID, 200}, {"tag", "bug", p.ID, 200},
		{"tag", " Docs/Security ", p.ID, 200},
		{"tag", "foreign", other.ID, 404},
		{"tag", strings.Repeat("x", 65), p.ID, 400},
		{"tag", "bad\ntag", p.ID, 400},
		{"priority", "99", p.ID, 400}, {"status", "running", p.ID, 400},
		{"agent_id", "missing", p.ID, 400}, {"prompt", "", p.ID, 400},
		{"agent_id", "default", p.ID, 200},
		{"agent_id", options[0].ID, p.ID, 200}, {"agent_id", "", p.ID, 200},
		{"agent_definition_id", "missing", p.ID, 400},
		{"priority", "1", "", 400},
		{"category", "scheduled", p.ID, 400},
		{"priority", "1", other.ID, 404},
	} {
		body := url.Values{"field": {test.field}, "value": {test.value}}
		req := httptest.NewRequest(http.MethodPatch, "/tasks/"+task.ID+"/details/property?project_id="+test.project, strings.NewReader(body.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if test.status == http.StatusOK && !strings.HasPrefix(test.field, "auto_merge") && !strings.HasPrefix(test.field, "git_auto_") && test.field != "merge_target_branch" && rec.Body.Len() != 0 {
			t.Fatalf("%s returned inspector content", test.field)
		}
		if rec.Code != test.status {
			t.Fatalf("%s: got %d: %s", test.field, rec.Code, rec.Body.String())
		}
	}
	got, err := h.taskRepo.GetByID(targetOwnerContext(t), task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.GitAutoAction != models.GitMerge || got.GitAutoTrigger != models.GitCompletion || got.MergeTargetBranch != "release/v1" || !got.AutoMerge || !got.AutoMergeOnGoalAchieved || got.Priority != 4 || got.Tag != "Docs/Security" || got.Title != task.Title || got.Prompt != task.Prompt || got.Status != task.Status {
		t.Fatalf("unexpected task changes: %+v", got)
	}
}

func TestTaskAutoOffPreservesExistingWorktreeTarget(t *testing.T) {
	for _, editor := range []string{"details", "form"} {
		for _, existing := range []bool{false, true} {
			name := "new"
			wantTarget := ""
			if existing {
				name, wantTarget = "existing", "develop"
			}
			t.Run(editor+"/"+name, func(t *testing.T) {
				h, e, _ := setupTestHandler(t)
				task := createTask(t, h, "default", "Task", func(task *models.Task) {
					task.Category = models.CategoryBacklog
					task.GitAutoAction = models.GitCreatePR
					task.MergeTargetBranch = "develop"
					if existing {
						task.WorktreeBranch = "task/example"
						task.WorktreePath = ".worktrees/example"
					}
				})
				if editor == "form" {
					form := url.Values{"title": {task.Title}, "category": {"backlog"}, "priority": {"2"}, "prompt": {"Task prompt"}, "git_auto_action": {models.GitOff}, "merge_target_branch": {""}}
					assertCode(t, htmxPut(e, "/tasks/"+task.ID, form), http.StatusOK)
				} else {
					body := url.Values{"field": {"git_auto_action"}, "value": {models.GitOff}}
					req := httptest.NewRequest(http.MethodPatch, "/tasks/"+task.ID+"/details/property?project_id=default", strings.NewReader(body.Encode()))
					req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					rec := httptest.NewRecorder()
					e.ServeHTTP(rec, req)
					assertCode(t, rec, http.StatusOK)
				}
				got, err := h.taskRepo.GetByID(targetOwnerContext(t), task.ID)
				if err != nil || got.GitAutoAction != models.GitOff || got.MergeTargetBranch != wantTarget || got.WorktreeBranch != task.WorktreeBranch || got.WorktreePath != task.WorktreePath {
					t.Fatalf("after Auto Off: %+v, %v", got, err)
				}
			})
		}
	}
}

func TestTaskDefaultSelectionUsesProjectModel(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	ctx := targetOwnerContext(t)
	global := createAgent(t, repo, func(a *models.LLMConfig) { a.IsDefault = true })
	projectModel := createAgent(t, repo, func(a *models.LLMConfig) { a.IsDefault = false; a.Name = "Project model" })
	project := createProject(t, h, "Project default")
	project.DefaultAgentConfigID = &projectModel.ID
	if err := h.projectRepo.Update(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := createTask(t, h, project.ID, "Default selection")
	form := url.Values{"field": {"agent_id"}, "value": {"default"}}
	req := httptest.NewRequest(http.MethodPatch, "/tasks/"+task.ID+"/details/property?project_id="+project.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	stored, err := h.taskRepo.GetByID(ctx, task.ID)
	if err != nil || stored.AgentID == nil || *stored.AgentID != projectModel.ID || stored.ModelSelection != models.TaskModelExplicit {
		t.Fatalf("project default not assigned: %v %v", stored, err)
	}
	form = url.Values{"message": {"Use the project model"}, "agent_id": {"default"}}
	req = httptest.NewRequest(http.MethodPost, "/tasks?project_id="+project.ID+"&from=new&thread=1", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	stored, err = h.taskRepo.GetByID(ctx, rec.Header().Get("X-Created-Task-ID"))
	if err != nil || stored == nil || stored.AgentID == nil || *stored.AgentID != projectModel.ID || stored.ModelSelection != models.TaskModelExplicit {
		t.Fatalf("first send default not assigned: %v %v", stored, err)
	}
	selected, err := h.selectTaskAgent(ctx, project.ID, global.ID, "", false)
	if err != nil || selected.ID != global.ID {
		t.Fatal("explicit model overridden", err)
	}
	project.DefaultAgentConfigID = nil
	if err := h.projectRepo.Update(ctx, project); err != nil {
		t.Fatal(err)
	}
	selected, err = h.selectTaskAgent(ctx, project.ID, "default", "", false)
	if err != nil || selected.ID != global.ID {
		t.Fatal("global fallback failed", err)
	}
}

func TestSwarmDetailModelSelection(t *testing.T) {
	h, e, repo := setupTestHandler(t)
	model := createAgent(t, repo, func(a *models.LLMConfig) { a.Name = "Swarm selected model" })
	project := createProject(t, h, "Swarm models")
	task := createTask(t, h, project.ID, "Swarm parent", func(task *models.Task) { task.SwarmRole = models.SwarmRoleParent })
	form := url.Values{"field": {"agent_id"}, "value": {model.ID}}
	req := httptest.NewRequest(http.MethodPatch, "/tasks/"+task.ID+"/details/property?project_id="+project.ID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatal(rec.Code, rec.Body.String())
	}
	got, err := h.taskRepo.GetByID(targetOwnerContext(t), task.ID)
	if err != nil || got.AgentID == nil || *got.AgentID != model.ID {
		t.Fatalf("model not saved: %+v %v", got, err)
	}
}

func TestTaskDetailAutoPRTarget(t *testing.T) {
	ctx := targetOwnerContext(t)
	h, e, _, db := setupTestHandlerWithStores(t)
	h.SetTaskPullRequestRepo(db.Stores.TaskPullRequests)
	p := createProject(t, h, "Task fork")
	p.RepoURL = "https://github.com/contributor/fork"
	require.NoError(t, h.projectSvc.UpdateSettings(ctx, p))
	provider := &changesGitHubProvider{fakeGitHubService: &fakeGitHubService{resolveRepoFn: func(_ context.Context, raw, path string) (*service.GitHubRepoRef, error) {
		require.Equal(t, p.RepoURL, raw)
		ref, err := service.ParseGitHubRepoURL(raw)
		return &ref, err
	}}}
	h.SetGitHubService(provider)
	request := func(method, path string, values url.Values, status int) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(values.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, status, rec.Code, rec.Body.String())
		return rec
	}
	form := url.Values{"category": {"backlog"}, "message": {"Fix the login flow"}, "git_auto_action": {"create_pr"}, "auto_pr_target": {"upstream:team/previous"}, "merge_target_branch": {"main"}}
	request("POST", "/tasks?from=new&thread=1&project_id="+p.ID, form, http.StatusBadRequest)
	form.Set("auto_pr_target", "upstream:maintainer/original")
	rec := request("POST", "/tasks?from=new&thread=1&project_id="+p.ID, form, http.StatusOK)
	id := rec.Header().Get("X-Created-Task-ID")
	require.NotEmpty(t, id)
	read := func() *models.Task {
		t.Helper()
		task, err := h.taskRepo.GetByID(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "main", task.MergeTargetBranch)
		return task
	}
	const upstream = "https://github.com/maintainer/original"
	require.Equal(t, upstream, *read().AutoPRTargetURL)
	change := func(choice string, status int) {
		t.Helper()
		rec := request("PATCH", "/tasks/"+id+"/details/property?project_id="+p.ID, url.Values{"field": {"auto_pr_target"}, "value": {choice}}, status)
		if status == 200 {
			require.Contains(t, rec.Body.String(), `data-detail-property="auto_pr_target" data-value="`+strings.Split(choice, ":")[0]+`"`)
		}
	}
	provider.parentURL = "https://github.com/team/renamed"
	change("upstream:maintainer/original", 400)
	require.Equal(t, upstream, *read().AutoPRTargetURL)
	change("upstream:team/renamed", 200)
	require.Equal(t, provider.parentURL, *read().AutoPRTargetURL)
	provider.parentURL = upstream
	// The full edit form can also replace an upstream without changing its role.
	current := read()
	edit := url.Values{"title": {current.Title}, "prompt": {current.Prompt}, "priority": {"3"}, "category": {"backlog"}, "settings_hash": {persistence.TaskSettingsFingerprint(current, nil)}, "git_auto_action": {"create_pr"}, "auto_pr_target": {"upstream:maintainer/original"}, "merge_target_branch": {"main"}}
	request("PUT", "/tasks/"+id+"?project_id="+p.ID, edit, http.StatusOK)
	require.Equal(t, upstream, *read().AutoPRTargetURL)
	change("project", 200)
	require.Equal(t, "", *read().AutoPRTargetURL)
	change("inherit", 200)
	require.Nil(t, read().AutoPRTargetURL)
	change(upstream, 400)
	require.Nil(t, read().AutoPRTargetURL)
	change("upstream", 200)
	require.Equal(t, upstream, *read().AutoPRTargetURL)
	require.NoError(t, db.Stores.TaskPullRequests.Upsert(ctx, &models.TaskPullRequest{TaskID: id, PRNumber: 44, PRURL: upstream + "/pull/44", PRState: "closed"}))
	change("project", 200)
	require.Empty(t, *read().AutoPRTargetURL)
	board, err := h.taskRepo.GetBoardTaskForProject(ctx, p.ID, id)
	require.NoError(t, err)
	require.False(t, board.HasOpenPullRequest)
	require.Equal(t, "project", board.AutoPRTarget())
	detail, err := h.loadTaskDetailContentData(ctx, id)
	require.NoError(t, err)
	require.Equal(t, "project", detail.task.AutoPRTarget())

	// A late edit must not race the branch push after Git finalization begins.
	active := createTask(t, h, p.ID, "Publishing", func(task *models.Task) {
		task.Status, task.Category, task.GitAutoAction = models.StatusRunning, models.CategoryActive, models.GitCreatePR
	})
	exec := &models.Execution{TaskID: active.ID, Status: models.ExecRunning, PromptSent: "test"}
	require.NoError(t, db.Stores.Executions.Create(ctx, exec))
	require.NoError(t, h.taskRepo.BeginGitAction(ctx, active.ID, exec.ID, "", 0, 1, false))
	require.ErrorIs(t, h.taskRepo.UpdateDetailProperty(ctx, active.ID, "auto_pr_target", ""), models.ErrAutoPRTargetLocked)
	require.ErrorIs(t, h.taskRepo.UpdateDetailProperty(ctx, active.ID, "merge_target_branch", "release"), models.ErrAutoPRTargetLocked)
}
