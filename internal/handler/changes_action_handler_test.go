package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

type changesGitHubProvider struct {
	*fakeGitHubService
	calls       int
	parentURL   string
	upstreamErr error
	sourceErr   error
}

func (p *changesGitHubProvider) RepositoryOptions(_ context.Context, repo *service.GitHubRepoRef) (*service.GitHubRepositoryOptions, error) {
	p.calls++
	if repo.Owner == "contributor" {
		if p.sourceErr != nil {
			return nil, p.sourceErr
		}
		url := p.parentURL
		if url == "" {
			url = "https://github.com/maintainer/original"
		}
		parent, _ := service.ParseGitHubRepoURL(url)
		return &service.GitHubRepositoryOptions{DefaultBranch: "main", Parent: &parent}, nil
	}
	if p.upstreamErr != nil {
		return nil, p.upstreamErr
	}
	return &service.GitHubRepositoryOptions{DefaultBranch: "trunk"}, nil
}
func (p *changesGitHubProvider) RepositoryBranches(_ context.Context, repo *service.GitHubRepoRef, page int) ([]string, bool, error) {
	p.calls++
	if page == 1 {
		return []string{"trunk", "release"}, true, nil
	}
	return []string{"next"}, false, nil
}

func TestChangesActionSettingsDefaultPersistAndScope(t *testing.T) {
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	h, e, _, _ := setupTestHandlerWithStores(t)
	project := &models.Project{Name: "Contribution", RepoPath: createHandlerTestGitRepo(t), RepoURL: "https://github.com/contributor/fork"}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	provider := &changesGitHubProvider{fakeGitHubService: &fakeGitHubService{resolveRepoFn: func(_ context.Context, raw, path string) (*service.GitHubRepoRef, error) {
		ref, err := service.ParseGitHubRepoURL(raw)
		return &ref, err
	}}}
	h.SetGitHubService(provider)
	tasks := []*models.Task{{ProjectID: project.ID, Title: "One", Category: models.CategoryActive, Status: models.StatusCompleted}, {ProjectID: project.ID, Title: "Two", Category: models.CategoryActive, Status: models.StatusCompleted}}
	for _, task := range tasks {
		if err := h.taskRepo.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	get := func(task *models.Task) changesActionOptions {
		t.Helper()
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/worktree/action-settings", nil)
		e.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("settings: %d %s", rec.Code, rec.Body.String())
		}
		var result changesActionOptions
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		return result
	}
	defaults := get(tasks[0])
	if defaults.Preferences.Mode != "pr" || defaults.Preferences.Repository != "https://github.com/maintainer/original" || defaults.Preferences.Branch != "trunk" {
		t.Fatalf("wrong fork defaults: %+v", defaults)
	}
	// The last created PR and Auto-PR settings are independent of the composer.
	require.NoError(t, h.taskRepo.UpdateDetailProperty(ctx, tasks[0].ID, "git_auto_action", models.GitCreatePR))
	require.NoError(t, h.taskRepo.UpdateDetailProperty(ctx, tasks[0].ID, "auto_pr_target", defaults.Preferences.Repository))
	require.NoError(t, h.taskRepo.UpdateDetailProperty(ctx, tasks[0].ID, "merge_target_branch", "main"))
	require.NoError(t, h.taskPullRequestRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: tasks[0].ID, PRNumber: 42, PRURL: defaults.Preferences.Repository + "/pull/42", PRState: "open", BaseBranch: "main"}))
	selected := defaults.Preferences
	selected.Repository = project.RepoURL
	selected.Branch = "release"
	raw, _ := json.Marshal(selected)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/tasks/"+tasks[0].ID+"/worktree/action-settings", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	e.ServeHTTP(rec, req)
	if rec.Code != 204 {
		t.Fatalf("save: %d %s", rec.Code, rec.Body.String())
	}
	if get(tasks[0]).Preferences != selected || get(tasks[1]).Preferences != defaults.Preferences {
		t.Fatal("saving must change only the selected task")
	}
	auto, err := h.taskRepo.GetByID(ctx, tasks[0].ID)
	require.NoError(t, err)
	require.Equal(t, defaults.Preferences.Repository, *auto.AutoPRTargetURL)
	require.Equal(t, "main", auto.MergeTargetBranch)
	require.NoError(t, h.taskRepo.UpdateDetailProperty(ctx, auto.ID, "merge_target_branch", "develop"))
	require.Equal(t, selected, get(auto).Preferences)
	latest, err := h.taskPullRequestRepo.GetByTaskID(ctx, auto.ID)
	require.NoError(t, err)
	require.Equal(t, 42, latest.PRNumber)
	require.Equal(t, "main", latest.BaseBranch)
	next := &models.Task{ProjectID: project.ID, Title: "Three", Category: models.CategoryBacklog, Status: models.StatusCompleted}
	if err := h.taskRepo.Create(ctx, next); err != nil {
		t.Fatal(err)
	}
	if get(next).Preferences != selected {
		t.Fatal("new task did not inherit saved choice")
	}
	task, _ := h.taskSvc.GetByID(ctx, tasks[1].ID)
	if task.MergeTargetBranch != "" {
		t.Fatal("saving preference retargeted another task")
	}
	// Selected-project ownership must be checked before discovery or preference writes.
	other := &models.Project{Name: "Other", RepoPath: createHandlerTestGitRepo(t)}
	if err := h.projectSvc.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := h.settingsRepo.Set(ctx, uiPreferenceSelectedProjectIDKey, other.ID); err != nil {
		t.Fatal(err)
	}
	calls := provider.calls
	rec = httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks/"+tasks[0].ID+"/worktree/action-settings", nil))
	if rec.Code != 404 || provider.calls != calls {
		t.Fatalf("foreign project read: status=%d calls=%d/%d", rec.Code, provider.calls, calls)
	}
}

func TestChangesActionLocalDefaultAndInvalidTarget(t *testing.T) {
	ctx := targetOwnerContext(t)
	h, e, _, _ := setupTestHandlerWithStores(t)
	project := &models.Project{Name: "Local", RepoPath: createHandlerTestGitRepo(t)}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Local change", Category: models.CategoryActive, Status: models.StatusCompleted}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/worktree/action-settings", nil))
	var options changesActionOptions
	if err := json.Unmarshal(rec.Body.Bytes(), &options); err != nil {
		t.Fatal(err)
	}
	if options.Preferences.Mode != "local" || options.Preferences.Method != "merge" || len(options.LocalBranches) == 0 {
		t.Fatalf("wrong local defaults: %+v", options)
	}
	options.Preferences.LocalBranch = "does-not-exist"
	raw, _ := json.Marshal(options.Preferences)
	rec = httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/tasks/"+task.ID+"/worktree/action-settings", strings.NewReader(string(raw)))
	req.Header.Set("Content-Type", "application/json")
	e.ServeHTTP(rec, req)
	if rec.Code != 400 {
		t.Fatalf("invalid branch accepted: %d %s", rec.Code, rec.Body.String())
	}
	value, _ := h.settingsRepo.Get(ctx, persistence.TaskGitActionKey(task.ID))
	if value != "" {
		t.Fatal("invalid preference saved")
	}
}

func TestChangesActionForkRemainsAvailableWhenUpstreamFails(t *testing.T) {
	ctx := targetOwnerContext(t)
	h, e, _, _ := setupTestHandlerWithStores(t)
	project := &models.Project{Name: "Partial discovery", RepoPath: createHandlerTestGitRepo(t), RepoURL: "https://github.com/contributor/fork"}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Fork PR", Category: models.CategoryActive, Status: models.StatusCompleted}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	provider := &changesGitHubProvider{upstreamErr: errors.New("upstream access denied"), fakeGitHubService: &fakeGitHubService{resolveRepoFn: func(_ context.Context, raw, path string) (*service.GitHubRepoRef, error) {
		ref, err := service.ParseGitHubRepoURL(raw)
		return &ref, err
	}}}
	h.SetGitHubService(provider)
	endpoint := "/tasks/" + task.ID + "/worktree/"
	get := func() changesActionOptions {
		t.Helper()
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, endpoint+"action-settings", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("settings: %d %s", rec.Code, rec.Body.String())
		}
		var data changesActionOptions
		if err := json.Unmarshal(rec.Body.Bytes(), &data); err != nil {
			t.Fatal(err)
		}
		return data
	}
	data := get()
	if len(data.Repositories) != 1 || data.Repositories[0].URL != project.RepoURL || data.Preferences.Repository != project.RepoURL || data.GitHubError == "" {
		t.Fatalf("lost available fork or warning: %+v", data)
	}
	save := func(prefs changesActionPreferences) int {
		t.Helper()
		raw, _ := json.Marshal(prefs)
		req := httptest.NewRequest(http.MethodPost, endpoint+"action-settings", strings.NewReader(string(raw)))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := save(data.Preferences); code != http.StatusNoContent {
		t.Fatalf("fork preference blocked: %d", code)
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, endpoint+"action-branches?repository="+project.RepoURL, nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("fork branches blocked: %d %s", rec.Code, rec.Body.String())
	}
	// Existing upstream choices must not silently change to fork publication.
	upstream := data.Preferences
	upstream.Repository = "https://github.com/maintainer/original"
	upstream.Branch = "trunk"
	raw, _ := json.Marshal(upstream)
	if err := h.settingsRepo.Set(ctx, persistence.TaskGitActionKey(task.ID), string(raw)); err != nil {
		t.Fatal(err)
	}
	if got := get(); got.Preferences != upstream || len(got.Repositories) != 1 {
		t.Fatalf("saved upstream choice was redirected: %+v", got)
	}
	if code := save(upstream); code != http.StatusBadRequest {
		t.Fatalf("unavailable upstream accepted: %d", code)
	}
	provider.sourceErr = errors.New("fork access denied")
	if got := get(); len(got.Repositories) != 0 || got.GitHubError == "" {
		t.Fatalf("source failure was ignored: %+v", got)
	}
	if code := save(data.Preferences); code != http.StatusBadRequest {
		t.Fatalf("unavailable fork accepted: %d", code)
	}
}

func TestChangesActionLocalRebaseEligibilityUsesSelectedTarget(t *testing.T) {
	ctx := targetOwnerContext(t)
	h, e, _, _ := setupTestHandlerWithStores(t)
	path := createHandlerTestGitRepo(t)
	git := func(args ...string) {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-C", path}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
	}
	git("branch", "-M", "main")
	git("checkout", "-b", "develop")
	git("commit", "--allow-empty", "-m", "Develop change")
	git("checkout", "main")
	worktree := filepath.Join(t.TempDir(), "task")
	git("worktree", "add", "-b", "task/rebase", worktree, "main")
	out, err := exec.Command("git", "-C", worktree, "commit", "--allow-empty", "-m", "Task change").CombinedOutput()
	if err != nil {
		t.Fatalf("task commit: %s: %v", out, err)
	}
	project := &models.Project{Name: "Eligibility", RepoPath: path}
	if err := h.projectSvc.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{ProjectID: project.ID, Title: "Task", Category: models.CategoryActive, Status: models.StatusCompleted, WorktreePath: worktree, WorktreeBranch: "task/rebase", MergeTargetBranch: "main"}
	if err := h.taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		branch    string
		available bool
	}{{"main", false}, {"develop", true}, {"main", false}} {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/worktree/action-local?target="+tt.branch, nil))
		if rec.Code != 200 {
			t.Fatalf("eligibility: %d %s", rec.Code, rec.Body.String())
		}
		var result struct {
			Available bool `json:"rebase_available"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil {
			t.Fatal(err)
		}
		if result.Available != tt.available {
			t.Fatalf("%s availability = %v", tt.branch, result.Available)
		}
	}
	saved, err := h.taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.MergeTargetBranch != "main" {
		t.Fatal("eligibility check changed the task target")
	}
	// Simulate deleting the task's original target after project defaults changed.
	git("branch", "old-target", "main")
	if err := h.taskRepo.UpdateMergeTargetBranch(ctx, task.ID, "old-target"); err != nil {
		t.Fatal(err)
	}
	task.MergeTargetBranch = "old-target"
	git("branch", "-D", "old-target")
	state := h.resolveTaskChangesWorktreeState(ctx, task)
	if state.LocalMergeUnavailable {
		t.Fatal("missing old target must allow choosing a replacement")
	}
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tasks/"+task.ID+"/worktree/action-local?target=main", nil))
	var eligibility struct {
		Merge bool `json:"merge_available"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &eligibility); err != nil {
		t.Fatal(err)
	}
	if rec.Code != 200 || !eligibility.Merge {
		t.Fatalf("replacement target unavailable: %d %s", rec.Code, rec.Body.String())
	}
	saved, err = h.taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if saved.MergeTargetBranch != "old-target" {
		t.Fatal("preview persisted replacement target")
	}
	task.Status = models.StatusRunning
	if !h.resolveTaskChangesWorktreeState(ctx, task).LocalMergeUnavailable {
		t.Fatal("running task must stay unavailable")
	}
}

func TestGitActionInheritancePerUser(t *testing.T) {
	h, _, _, stores := setupTestHandlerWithStores(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	project := &models.Project{Name: "Local", RepoPath: createHandlerTestGitRepo(t)}
	require.NoError(t, h.projectSvc.Create(ctx, project))
	task := createTask(t, h, project.ID, "First")
	org := service.NewOrganizationService(stores.Organizations, "secret")
	invitation, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invitation, "other", "long-test-password", "")
	require.NoError(t, err)
	require.NoError(t, stores.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, user.UserID, "editor"))
	other := models.WithPrincipal(ctx, user.Principal)
	prefs := changesActionPreferences{Mode: "local", Method: "ff", LocalBranch: "main"}
	_, err = actChangesSettings(h, other, changesSettingsArgs{TaskID: task.ID, Prefs: prefs})
	require.NoError(t, err)
	mine := createTask(t, h, project.ID, "Mine")
	got, err := h.changesActionSettings(ctx, mine.ID)
	require.NoError(t, err)
	require.Equal(t, "merge", got.Preferences.Method)
	inherited := &models.Task{Title: "Inherited", ProjectID: project.ID, Category: models.CategoryBacklog, Status: models.StatusPending}
	require.NoError(t, h.taskRepo.Create(other, inherited))
	prefs.Method = "squash"
	_, err = actChangesSettings(h, other, changesSettingsArgs{TaskID: task.ID, Prefs: prefs})
	require.NoError(t, err)
	got, err = h.changesActionSettings(ctx, inherited.ID)
	require.NoError(t, err)
	require.Equal(t, "ff", got.Preferences.Method)
}

func TestLocalChangesBranchesIgnoresMatchingTag(t *testing.T) {
	dir := createHandlerTestGitRepo(t)
	runGit(t, dir, "branch", "release")
	runGit(t, dir, "tag", "release")
	branches, err := service.LocalChangesBranches(t.Context(), dir)
	require.NoError(t, err)
	require.ElementsMatch(t, []string{"main", "release"}, branches)
}

func TestGitTargets(t *testing.T) {
	ctx := targetOwnerContext(t)
	h, e, _, _ := setupTestHandlerWithStores(t)
	p := &models.Project{Name: "Contribution", RepoPath: createHandlerTestGitRepo(t), RepoURL: "https://github.com/contributor/fork", AutoPRTargetURL: "https://github.com/maintainer/original"}
	require.NoError(t, h.projectSvc.Create(ctx, p))
	provider := &changesGitHubProvider{fakeGitHubService: &fakeGitHubService{resolveRepoFn: func(_ context.Context, raw, path string) (*service.GitHubRepoRef, error) {
		ref, err := service.ParseGitHubRepoURL(raw)
		return &ref, err
	}}}
	h.SetGitHubService(provider)
	get := func(taskID string) gitTargets {
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/tasks/git-targets?project_id="+p.ID+"&task_id="+taskID, nil))
		require.Equal(t, 200, rec.Code, rec.Body.String())
		var targets gitTargets
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &targets))
		return targets
	}
	// New databases seed the target with main. Clear it to exercise both fallbacks.
	require.NoError(t, h.settingsRepo.Set(ctx, "worktree_merge_target", ""))
	targets := get("")
	require.Len(t, targets.Repositories, 2)
	require.Equal(t, "maintainer/original", targets.Repositories[0].Name)
	require.Equal(t, "contributor/fork", targets.Repositories[1].Name)
	require.Equal(t, p.AutoPRTargetURL, targets.ProjectDefault)
	require.Equal(t, service.GetDefaultBranch(p.RepoPath), targets.DefaultBranch)
	p.RepositorySync = models.RepositorySync{Mode: models.SyncFastForward, Remote: "origin", Trigger: models.SyncBeforeTask, Branch: "develop"}
	require.NoError(t, h.projectRepo.UpdateSettings(ctx, p))
	require.Equal(t, "develop", get("").DefaultBranch)
	require.NoError(t, h.settingsRepo.Set(ctx, "worktree_merge_target", "release"))
	require.Equal(t, "release", get("").DefaultBranch)
	task := &models.Task{ProjectID: p.ID, Title: "Linked", Category: models.CategoryActive, Status: models.StatusCompleted}
	require.NoError(t, h.taskRepo.Create(ctx, task))
	require.NoError(t, h.taskPullRequestRepo.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 4, PRURL: p.RepoURL + "/pull/4", PRState: "open", BaseBranch: "release"}))
	provider.sourceErr = errors.New("offline")
	linked := get(task.ID)
	require.True(t, linked.Unavailable)
	require.NotNil(t, linked.LinkedPR)
	require.Equal(t, p.RepoURL, linked.LinkedPR.Repository)
	require.Equal(t, "release", linked.LinkedPR.Branch)
	_, err := actGitTargets(h, ctx, TaskRef{ProjectID: "different", TaskID: task.ID})
	require.Error(t, err)
}
