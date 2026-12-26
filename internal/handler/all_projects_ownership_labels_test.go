package handler

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/stretchr/testify/require"
)

func TestAllProjectsLibraryOwnership(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.SetAgentRepo(stores.Agents)
	h.SetAgentSkillRoot(t.TempDir())
	writeStandaloneSkill(t, h.agentSkillRoot, "shared-review", "Shared review", "shared", "global")
	projects := []*models.Project{createProject(t, h, "Ownership Alpha"), createProject(t, h, "Ownership Beta")}
	for _, p := range projects {
		p.RepoPath = t.TempDir()
		require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), p))
		writeStandaloneSkill(t, filepath.Join(p.RepoPath, ".openvibely"), "same-review", "Same review", p.Name, "project")
		agent := &models.Agent{Name: p.Name + " agent", Key: p.ID + "-agent", Scope: models.AgentScopeProject, ProjectID: p.ID, Enabled: true, SelectableAsPrimary: true, Model: "inherit", SystemPrompt: "Review"}
		require.NoError(t, stores.Agents.Create(targetOwnerContext(t), agent))
	}
	get := func(path string) string {
		t.Helper()
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		require.Equal(t, 200, rec.Code, rec.Body.String())
		return rec.Body.String()
	}
	for _, route := range []string{"/agents", "/skills"} {
		body := get(route + "?project_id=" + models.AllProjectsID)
		for _, p := range projects {
			require.Contains(t, body, `data-project-label>`+p.Name+`</span>`)
		}
	}
	body := get("/skills?project_id=" + models.AllProjectsID)
	require.Equal(t, 1, strings.Count(body, `data-card-select-id=":global:shared-review"`))
	for _, p := range projects {
		require.Contains(t, body, `data-card-select-id="`+p.ID+`:project:same-review"`)
	}
	// A scoped mutation must change only its owner, and return the combined list.
	req := httptest.NewRequest(http.MethodPost, "/skills/same-review/enabled?project_id="+models.AllProjectsID+"&skill_project_id="+url.QueryEscape(projects[0].ID), strings.NewReader(`{"scope":"project","enabled":false}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	for _, p := range projects {
		require.Contains(t, rec.Body.String(), `data-skill-project="`+p.ID+`"`)
	}
	untouched, err := os.ReadFile(filepath.Join(projects[1].RepoPath, ".openvibely", "skills", "same-review", "SKILL.md"))
	require.NoError(t, err)
	require.NotContains(t, string(untouched), "enabled: false")
	// Project views must still exclude the other project's Agent.
	isolated := get("/agents?project_id=" + projects[0].ID)
	require.Contains(t, isolated, projects[0].Name+" agent")
	require.NotContains(t, isolated, projects[1].Name+" agent")
}

func TestAllProjectsChannelOwnershipLabels(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.SetWebhookRepo(stores.Webhooks)
	h.SetChannelTargetRepo(stores.ChannelTargets)
	projects := []*models.Project{createProject(t, h, "Channel Alpha"), createProject(t, h, "Channel Beta")}
	for _, p := range projects {
		wh := &models.WebhookEndpoint{ProjectID: p.ID, Name: "Same webhook", Enabled: true, DefaultPriority: 2}
		require.NoError(t, stores.Webhooks.Create(t.Context(), wh))
		require.NoError(t, stores.Fixtures.SeedChannelTarget(t.Context(), models.ChannelTarget{ID: persistence.NewID(), ProjectID: p.ID, Platform: "slack", Name: p.Name + " target", TargetID: "C123"}))
	}
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/channels?project_id="+models.AllProjectsID, nil))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	for _, p := range projects {
		require.Contains(t, rec.Body.String(), `data-webhook-project="`+p.ID+`"`)
		require.Contains(t, rec.Body.String(), `data-project-label>`+p.Name+`</span>`)
	}
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/channels/outbound-targets?project_id="+models.AllProjectsID, nil))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	for _, p := range projects {
		require.Contains(t, rec.Body.String(), strings.ToLower(p.Name)+" target")
		require.Contains(t, rec.Body.String(), `data-project-label>`+p.Name+`</span>`)
	}

}

func TestAllProjectsOutboundTargetsRequireOwner(t *testing.T) {
	h, app, _, _ := setupTestHandlerWithStores(t)
	req := httptest.NewRequest(http.MethodPost, "/", strings.NewReader(""))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	err := h.saveOutboundTargetsDraft(app.NewContext(req, httptest.NewRecorder()), models.AllProjectsID)
	require.ErrorContains(t, err, "Choose a project")
}

func TestAllProjectsAuthorizedUsersShareOneGlobalMapping(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	projects := []*models.Project{createProject(t, h, "Authorization Alpha"), createProject(t, h, "Authorization Beta")}
	for _, p := range projects {
		form := url.Values{"project_id": {p.ID}, "return_project_id": {models.AllProjectsID}, "slack_user_id": {"U0AQYLJR14Y"}, "display_name": {p.Name}}
		req := httptest.NewRequest(http.MethodPost, "/channels/slack/authorized-users", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		require.Equal(t, 200, rec.Code, rec.Body.String())
	}
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/channels/slack/authorized-users?project_id="+models.AllProjectsID, nil))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	for _, p := range projects {
		require.NotContains(t, rec.Body.String(), `data-project-label`)
		users, err := stores.SlackAuth.ListByProject(t.Context(), p.ID)
		require.NoError(t, err)
		require.Len(t, users, 1)
	}
	users, err := stores.SlackAuth.ListByProject(t.Context(), projects[0].ID)
	require.NoError(t, err)
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodDelete, "/channels/slack/authorized-users/"+users[0].ID+"?project_id="+projects[0].ID+"&return_project_id="+models.AllProjectsID, nil))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.NotContains(t, rec.Body.String(), `data-project-label`)
	remaining, err := stores.SlackAuth.ListByProject(t.Context(), projects[1].ID)
	require.NoError(t, err)
	require.Empty(t, remaining)
}

func TestAllProjectsAgentEditorPreservesOwner(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.SetAgentRepo(stores.Agents)
	p := createProject(t, h, "Audit owner")
	a := &models.Agent{Name: "Audit scoped", Scope: models.AgentScopeProject, ProjectID: p.ID, Enabled: true, SelectableAsPrimary: true, Model: "inherit", SystemPrompt: "Review"}
	require.NoError(t, stores.Agents.Create(targetOwnerContext(t), a))
	for _, scope := range []string{p.ID, models.AllProjectsID} {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agents/"+a.ID+"/json?project_id="+scope, nil))
		require.Equal(t, 200, rec.Code, "scope=%s response=%s", scope, rec.Body.String())
	}
	form := url.Values{"name": {a.Name}, "system_prompt": {"Updated prompt"}, "model": {"inherit"}, "scope": {"project"}}
	req := httptest.NewRequest(http.MethodPut, "/agents/"+a.ID+"?project_id="+models.AllProjectsID, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	saved, err := stores.Agents.GetByID(targetOwnerContext(t), a.ID)
	require.NoError(t, err)
	require.Equal(t, p.ID, saved.ProjectID)
	require.Equal(t, "Updated prompt", saved.SystemPrompt)
	require.Contains(t, rec.Body.String(), `data-project-label>`+p.Name+`</span>`)
	other := createProject(t, h, "Other owner")
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agents/"+a.ID+"/json?project_id="+other.ID, nil))
	require.Equal(t, 404, rec.Code)

}

func TestAllProjectsSkillEventOwner(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.skillAnalyticsRepo = stores.SkillAnalytics
	h.SetAgentSkillRoot(t.TempDir())
	p := createProject(t, h, "Audit skill owner")
	p.RepoPath = t.TempDir()
	require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), p))
	writeStandaloneSkill(t, filepath.Join(p.RepoPath, ".openvibely"), "audit-skill", "Audit skill", "audit", "project")
	req := httptest.NewRequest(http.MethodPost, "/skills/audit-skill/enabled?project_id="+models.AllProjectsID+"&skill_project_id="+p.ID, strings.NewReader(`{"scope":"project","enabled":false}`))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	events := skillAnalyticsEventsForTest(t, stores, "audit-skill")
	require.Len(t, events, 1)
	require.Equal(t, p.ID, events[0].ProjectID)
}

func TestAllProjectsAgentSkillsPreserveOwner(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.SetAgentRepo(stores.Agents)
	h.SetAgentSkillRoot(t.TempDir())
	owner := createProject(t, h, "Skills owner")
	other := createProject(t, h, "Other skills")
	for _, p := range []*models.Project{owner, other} {
		p.RepoPath = t.TempDir()
		require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), p))
		writeAgentOwnedSkillForTest(t, filepath.Join(p.RepoPath, ".openvibely"), "reviewer", "review", "Review", p.Name+" body")
	}
	a := &models.Agent{Name: "Reviewer", Key: "reviewer", ProjectID: owner.ID, Scope: models.AgentScopeProject, Enabled: true, Model: "inherit", SystemPrompt: "Review"}
	require.NoError(t, stores.Agents.Create(targetOwnerContext(t), a))
	route := "/agents/" + a.ID + "/skills"
	rec := httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route+"?project_id="+models.AllProjectsID, nil))
	require.Equal(t, 200, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), owner.Name+" body")
	require.NotContains(t, rec.Body.String(), other.Name+" body")
	req := httptest.NewRequest(http.MethodPut, route+"/review?project_id="+models.AllProjectsID, strings.NewReader(`{"handle":"review","name":"Review","scope":"project","body":"Updated through All projects"}`))
	req.Header.Set("Content-Type", "application/json")
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, req)
	require.Equal(t, 200, rec.Code, rec.Body.String())
	content, err := os.ReadFile(filepath.Join(owner.RepoPath, ".openvibely", "agents", "reviewer", "skills", "review", "SKILL.md"))
	require.NoError(t, err)
	require.Contains(t, string(content), "Updated through All projects")
	untouched, err := os.ReadFile(filepath.Join(other.RepoPath, ".openvibely", "agents", "reviewer", "skills", "review", "SKILL.md"))
	require.NoError(t, err)
	require.Contains(t, string(untouched), other.Name+" body")
	rec = httptest.NewRecorder()
	app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, route+"?project_id="+other.ID, nil))
	require.Equal(t, 404, rec.Code)
}

// A local declaration sync failure must not hide persisted Agents or other projects.
func TestAllProjectsAgentsUnreadableDeclarations(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.SetAgentRepo(stores.Agents)
	root := t.TempDir()
	h.SetAgentSkillRoot(root)
	maintenance := service.NewAgentLibraryMaintenanceService(nil, nil, stores.Agents)
	maintenance.SetAgentsRootPath(root)
	h.SetAgentLibraryMaintenanceService(maintenance)
	projects := []*models.Project{createProject(t, h, "Unreadable declarations"), createProject(t, h, "Healthy declarations")}
	for _, p := range projects {
		p.RepoPath = t.TempDir()
		require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), p))
		require.NoError(t, stores.Agents.Create(targetOwnerContext(t), &models.Agent{
			Name: p.Name + " agent", Key: p.ID + "-agent", Scope: models.AgentScopeProject,
			ProjectID: p.ID, Enabled: true, SelectableAsPrimary: true, Model: "inherit", SystemPrompt: "Review",
		}))
	}
	agentsDir := filepath.Join(projects[0].RepoPath, ".openvibely", "agents")
	require.NoError(t, os.MkdirAll(agentsDir, 0700))
	require.NoError(t, os.Chmod(agentsDir, 0000))
	t.Cleanup(func() { _ = os.Chmod(agentsDir, 0700) })
	if _, err := os.ReadDir(agentsDir); err == nil {
		t.Skip("filesystem permissions do not prevent reading the directory")
	}
	for _, id := range []string{projects[0].ID, models.AllProjectsID} {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/agents?project_id="+id, nil))
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.Contains(t, rec.Body.String(), projects[0].Name+" agent")
		if id == models.AllProjectsID {
			require.Contains(t, rec.Body.String(), projects[1].Name+" agent")
		}
	}
}

func TestAllProjectsCreateAgentOwner(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.SetAgentRepo(stores.Agents)
	owner := createProject(t, h, "Selected owner")
	for _, tc := range []struct {
		name, owner string
		status      int
	}{
		{"missing", "", 400}, {"unknown", "missing-project", 400},
		{"virtual", models.AllProjectsID, 400}, {"selected", owner.ID, 200},
	} {
		t.Run(tc.name, func(t *testing.T) {
			form := url.Values{"name": {"Project Agent"}, "key": {"selected-owner-" + tc.name}, "system_prompt": {"Review"}, "model": {"inherit"}, "scope": {"project"}, "agent_project_id": {tc.owner}}
			req := httptest.NewRequest(http.MethodPost, "/agents?project_id="+models.AllProjectsID, strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			require.Equal(t, tc.status, rec.Code, rec.Body.String())
			if tc.status == 200 {
				saved, err := stores.Agents.GetByKey(targetOwnerContext(t), "selected-owner-"+tc.name)
				require.NoError(t, err)
				require.Equal(t, owner.ID, saved.ProjectID)
				require.Contains(t, rec.Body.String(), `data-project-label>`+owner.Name+`</span>`)
			}
		})
	}
}

func TestAllProjectsSkillsSavedSelection(t *testing.T) {
	h, app, _, _ := setupTestHandlerWithStores(t)
	h.SetAgentSkillRoot(t.TempDir())
	p := createProject(t, h, "Skill owning project")
	p.RepoPath = t.TempDir()
	require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), p))
	writeStandaloneSkill(t, filepath.Join(p.RepoPath, ".openvibely"), "owner-skill", "Owner skill", "Owner-only fixture", "project")
	require.NoError(t, h.settingsRepo.Set(targetOwnerContext(t), uiPreferenceSelectedProjectIDKey, models.AllProjectsID))
	explicit := httptest.NewRecorder()
	app.ServeHTTP(explicit, httptest.NewRequest(http.MethodGet, "/skills?project_id="+models.AllProjectsID, nil))
	require.Equal(t, 200, explicit.Code)
	require.Contains(t, explicit.Body.String(), "Owner-only fixture")
	implicit := httptest.NewRecorder()
	app.ServeHTTP(implicit, httptest.NewRequest(http.MethodGet, "/skills", nil))
	require.Equal(t, 200, implicit.Code)
	require.Contains(t, implicit.Body.String(), "Owner-only fixture", "Saved All projects selection should load the same skills")
}

func TestAllProjectsSavedAgentAndChannelSelection(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.SetAgentRepo(stores.Agents)
	h.SetWebhookRepo(stores.Webhooks)
	p := createProject(t, h, "Library owner")
	agent := &models.Agent{Name: "Hidden owner Agent", Scope: models.AgentScopeProject, ProjectID: p.ID, Key: "audit-hidden-owner", Model: "inherit", Enabled: true, SelectableAsPrimary: true, SystemPrompt: "test"}
	require.NoError(t, stores.Agents.Create(targetOwnerContext(t), agent))
	wh := &models.WebhookEndpoint{ProjectID: p.ID, Name: "Hidden owner webhook", Enabled: true, DefaultPriority: 2}
	require.NoError(t, stores.Webhooks.Create(targetOwnerContext(t), wh))
	require.NoError(t, h.settingsRepo.Set(targetOwnerContext(t), uiPreferenceSelectedProjectIDKey, models.AllProjectsID))
	for route, marker := range map[string]string{"/agents": "Hidden owner Agent", "/channels": "Hidden owner webhook"} {
		t.Run(route, func(t *testing.T) {
			explicit := httptest.NewRecorder()
			app.ServeHTTP(explicit, httptest.NewRequest(http.MethodGet, route+"?project_id="+models.AllProjectsID, nil))
			require.Contains(t, explicit.Body.String(), marker)
			implicit := httptest.NewRecorder()
			app.ServeHTTP(implicit, httptest.NewRequest(http.MethodGet, route, nil))
			require.Contains(t, implicit.Body.String(), marker)
		})
	}
}

func TestAllProjectsTaskCardMutationScope(t *testing.T) {
	for _, action := range []string{"run", "delete"} {
		t.Run(action, func(t *testing.T) {
			h, app, _, stores := setupTestHandlerWithStores(t)
			p := createProject(t, h, "Card owner")
			require.NoError(t, stores.LLMConfigs.Create(targetOwnerContext(t), &models.LLMConfig{Name: "Audit", Provider: models.ProviderTest, Model: "test", APIKey: "test", MaxTokens: 1024, IsDefault: true}))
			task := &models.Task{ProjectID: p.ID, Title: "Card action target", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
			other := &models.Task{ProjectID: "default", Title: "Other project must remain visible", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
			require.NoError(t, stores.Tasks.Create(targetOwnerContext(t), task))
			require.NoError(t, stores.Tasks.Create(targetOwnerContext(t), other))
			require.NoError(t, h.settingsRepo.Set(targetOwnerContext(t), uiPreferenceSelectedProjectIDKey, models.AllProjectsID))
			method, path := http.MethodPost, "/tasks/"+task.ID+"/run"
			if action == "delete" {
				method, path = http.MethodDelete, "/tasks/"+task.ID
			}
			req := httptest.NewRequest(method, path+"?project_id="+models.AllProjectsID, nil)
			req.Header.Set("HX-Request", "true")
			req.Header.Set("HX-Current-URL", "http://example.com/tasks?project_id="+models.AllProjectsID)
			req.Header.Set("HX-Target", "kanban-board")
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			if action == "run" {
				require.Equal(t, http.StatusNoContent, rec.Code)
				require.Contains(t, rec.Header().Get("HX-Trigger"), "Task queued to run now")
				updated, err := stores.Tasks.GetByID(targetOwnerContext(t), task.ID)
				require.NoError(t, err)
				require.Equal(t, models.CategoryActive, updated.Category)
			} else {
				require.Equal(t, 200, rec.Code)
				require.Contains(t, rec.Body.String(), other.Title)
			}
		})
	}
}

func TestAllProjectsAgentGenerationOwnerConfiguration(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.SetAgentRepo(stores.Agents)
	h.llmSvc = nil
	p := createProject(t, h, "Chosen owner")
	p.RepoPath = t.TempDir()
	require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), p))
	require.NoError(t, os.MkdirAll(filepath.Join(p.RepoPath, ".claude"), 0755))
	require.NoError(t, os.WriteFile(filepath.Join(p.RepoPath, ".claude", "settings.json"), []byte(`{"mcpServers":{"owner-browser":{"command":"owner-browser","args":[]}}}`), 0600))
	require.NoError(t, h.settingsRepo.Set(targetOwnerContext(t), uiPreferenceSelectedProjectIDKey, models.AllProjectsID))
	for _, explicit := range []bool{true, false} {
		route := "/agents/generate?project_id=" + models.AllProjectsID
		if explicit {
			route = "/agents/generate?project_id=" + p.ID
		}
		form := url.Values{"description": {"browser screenshots"}}
		req := httptest.NewRequest(http.MethodPost, route, strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, req)
		require.Equal(t, 200, rec.Code)
		if explicit {
			require.Contains(t, rec.Body.String(), "owner-browser")
		} else {
			require.NotContains(t, rec.Body.String(), "owner-browser")
		}
	}
}

func TestAllProjectsChatTaskResultActions(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	p := createProject(t, h, "Chat target owner")
	require.NoError(t, stores.LLMConfigs.Create(targetOwnerContext(t), &models.LLMConfig{Name: "Audit", Provider: models.ProviderTest, Model: "test", APIKey: "test", MaxTokens: 1024, IsDefault: true}))
	task := &models.Task{ProjectID: p.ID, Title: "Chat result task", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, stores.Tasks.Create(targetOwnerContext(t), task))
	require.NoError(t, h.settingsRepo.Set(targetOwnerContext(t), uiPreferenceSelectedProjectIDKey, models.AllProjectsID))
	for _, scope := range []string{models.AllProjectsID, p.ID} {
		t.Run("open-link-scope="+scope, func(t *testing.T) {
			path := "/tasks/" + task.ID
			if scope != "" {
				path += "?project_id=" + scope
			}
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			require.Equal(t, 200, rec.Code, "body=%s", rec.Body.String())
		})
	}
	for _, scope := range []string{models.AllProjectsID, p.ID} {
		t.Run("scope="+scope, func(t *testing.T) {
			path := "/tasks/" + task.ID + "/category"
			if scope != "" {
				path += "?project_id=" + scope
			}
			req := httptest.NewRequest(http.MethodPatch, path, strings.NewReader("category=active"))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			require.Less(t, rec.Code, 300, "body=%s", rec.Body.String())
		})
	}
}

func TestAllProjectsSkillsUnreadableProject(t *testing.T) {
	h, app, _, _ := setupTestHandlerWithStores(t)
	h.SetAgentSkillRoot(t.TempDir())
	writeStandaloneSkill(t, h.agentSkillRoot, "global-ok", "Global available", "global", "global")
	p := createProject(t, h, "Broken skills index")
	p.RepoPath = t.TempDir()
	require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), p))
	root := filepath.Join(p.RepoPath, ".openvibely")
	writeStandaloneSkill(t, root, "broken-skill", "Unavailable skill", "project", "project")
	index := filepath.Join(root, "skills", "SKILLS.md")
	require.NoError(t, os.Chmod(index, 0000))
	t.Cleanup(func() { _ = os.Chmod(index, 0600) })
	if _, err := os.ReadFile(index); err == nil {
		t.Skip("permissions not enforced")
	}
	good := createProject(t, h, "Healthy skills")
	good.RepoPath = t.TempDir()
	require.NoError(t, h.projectRepo.Update(targetOwnerContext(t), good))
	writeStandaloneSkill(t, filepath.Join(good.RepoPath, ".openvibely"), "healthy", "Healthy available", "project", "project")
	for _, id := range []string{good.ID, models.AllProjectsID} {
		rec := httptest.NewRecorder()
		app.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/skills?project_id="+id, nil))
		require.Equal(t, 200, rec.Code, "scope=%s body=%s", id, rec.Body.String())
		require.Contains(t, rec.Body.String(), "Healthy available")
		require.Contains(t, rec.Body.String(), "Global available")
		require.NotContains(t, rec.Body.String(), "Unavailable skill")
	}
}
