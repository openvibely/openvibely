package handler

import (
	"bytes"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/testutil/storefixture"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/agentlibrary"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestSkillWriteEventType(t *testing.T) {
	tests := []struct {
		name string
		res  *agentlibrary.ImportResult
		want string
	}{
		{name: "nil result", res: nil, want: models.SkillEventEdited},
		{name: "empty result", res: &agentlibrary.ImportResult{}, want: models.SkillEventEdited},
		{name: "updated only", res: &agentlibrary.ImportResult{Updated: []string{"existing"}}, want: models.SkillEventEdited},
		{name: "created result", res: &agentlibrary.ImportResult{Created: []string{"new"}}, want: models.SkillEventCreated},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.Equal(t, tt.want, skillWriteEventType(tt.res))
		})
	}
}

func TestCreateSkillRecordsCreatedThenEditedEvents(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	root := t.TempDir()
	h.SetAgentSkillRoot(root)
	project := createProject(t, h, "Skill Analytics Project")

	payload, err := json.Marshal(skillSaveRequest{
		Handle: "analytics_skill",
		Name:   "Analytics Skill",
		Scope:  "global",
		Body:   "Track this write.",
	})
	require.NoError(t, err)
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/skills?project_id="+project.ID, bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("HX-Request", "true")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	events := skillAnalyticsEventsForTest(t, db, "analytics_skill")
	require.Len(t, events, 2)
	require.Equal(t, models.SkillEventCreated, events[0].EventType)
	require.Equal(t, models.SkillEventEdited, events[1].EventType)
	for _, event := range events {
		require.Equal(t, project.ID, event.ProjectID)
		require.Equal(t, models.SkillScopeGlobal, event.SkillScope)
		require.Equal(t, models.SkillEventSourceManual, event.Source)
		require.Equal(t, models.SkillSurfaceTaskThread, event.Surface)
	}
}

func TestSharedSkillEditRecordsOnlyAccessibleProjectContext(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	root := t.TempDir()
	h.SetAgentSkillRoot(root)
	ctx := targetOwnerContext(t)
	website := createProject(t, h, "Website")
	require.NoError(t, stores.Fixtures.SeedOrganizationOwner(ctx, "other", models.BootstrapUserID))
	otherCtx := models.WithPrincipal(ctx, models.Principal{OrgID: "other", UserID: models.BootstrapUserID})
	billing := &models.Project{Name: "Billing"}
	require.NoError(t, stores.Projects.Create(otherCtx, billing))

	for _, tc := range []struct{ name, query, projectID string }{
		{"active_project", "?project_id=" + website.ID, website.ID},
		{"foreign_project", "?project_id=" + billing.ID, ""},
		{"no_project", "", ""},
		{"all_projects", "?project_id=" + models.AllProjectsID + "&skill_project_id=" + website.ID, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeStandaloneSkill(t, root, tc.name, "Shared skill", "Before edit", "global")
			payload, err := json.Marshal(skillSaveRequest{Handle: tc.name, Name: "Shared skill", Scope: "global", Body: "Updated shared skill body."})
			require.NoError(t, err)
			req := httptest.NewRequest(http.MethodPut, "/skills/"+tc.name+tc.query, bytes.NewReader(payload)).WithContext(ctx)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("HX-Request", "true")
			rec := httptest.NewRecorder()
			app.ServeHTTP(rec, req)
			require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			events := skillAnalyticsEventsForTest(t, stores, tc.name)
			require.Len(t, events, 1)
			require.Equal(t, models.SkillEventEdited, events[0].EventType)
			require.Equal(t, models.SkillScopeGlobal, events[0].SkillScope)
			require.Equal(t, tc.projectID, events[0].ProjectID)
		})
	}
}

func TestImportSkillPackageRecordsCreatedThenEditedEvents(t *testing.T) {
	h, e, _, db := setupTestHandlerWithStores(t)
	root := t.TempDir()
	h.SetAgentSkillRoot(root)
	project := createProject(t, h, "Imported Skill Analytics Project")

	for i := 0; i < 2; i++ {
		rec := submitSkillPackageImportForTest(t, e, project.ID, "imported_analytics_skill")
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	}

	events := skillAnalyticsEventsForTest(t, db, "imported_analytics_skill")
	require.Len(t, events, 2)
	require.Equal(t, models.SkillEventCreated, events[0].EventType)
	require.Equal(t, models.SkillEventEdited, events[1].EventType)
	require.Equal(t, project.ID, events[0].ProjectID)
	require.Equal(t, models.SkillScopeGlobal, events[0].SkillScope)
	require.Equal(t, models.SkillEventSourceManual, events[0].Source)
	require.Equal(t, models.SkillSurfaceTaskThread, events[0].Surface)
}

func TestCreateAgentOwnedSkillRecordsCreatedEvent(t *testing.T) {
	db := teststores.New(t)
	agentRepo := db.Agents
	lifecycleRepo := db.Lifecycle
	projectRepo := db.Projects
	skillAnalyticsRepo := db.SkillAnalytics
	agent := &models.Agent{Name: "Reviewer", Key: "reviewer", Scope: models.AgentScopeProject, Enabled: true}
	require.NoError(t, agentRepo.Create(targetOwnerContext(t), agent))
	project := &models.Project{Name: "Agent Skill Analytics Project", RepoPath: t.TempDir()}
	require.NoError(t, projectRepo.Create(targetOwnerContext(t), project))

	h := &Handler{
		agentRepo:          agentRepo,
		lifecycleRepo:      lifecycleRepo,
		projectRepo:        projectRepo,
		skillAnalyticsRepo: skillAnalyticsRepo,
		agentSkillRoot:     t.TempDir(),
	}
	body, err := json.Marshal(agentSkillSaveRequest{
		Handle: "owned_analytics_skill",
		Scope:  "project",
		Body:   "Track the owning agent.",
	})
	require.NoError(t, err)
	rec := performAgentSkillsRequest(t, h.CreateAgentOwnedSkill, http.MethodPost, "/agents/"+agent.ID+"/skills?project_id="+project.ID, body, agent.ID, "")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	events := skillAnalyticsEventsForTest(t, db, "owned_analytics_skill")
	require.Len(t, events, 1)
	require.Equal(t, project.ID, events[0].ProjectID)
	require.Equal(t, agent.ID, events[0].AgentID)
	require.Equal(t, models.SkillScopeAgentOwned, events[0].SkillScope)
	require.Equal(t, models.SkillEventCreated, events[0].EventType)
	require.Equal(t, models.SkillEventSourceManual, events[0].Source)
	require.Equal(t, models.SkillSurfaceTaskThread, events[0].Surface)
}

func TestEditedAgentOwnedSkillFlowsKeepEditedEvents(t *testing.T) {
	db := teststores.New(t)
	projectRepo := db.Projects
	project := &models.Project{Name: "Edited Agent Skill Analytics Project", RepoPath: t.TempDir()}
	require.NoError(t, projectRepo.Create(targetOwnerContext(t), project))
	agentRepo := db.Agents
	agent := &models.Agent{
		Name:      "Reviewer",
		Key:       "reviewer",
		Scope:     models.AgentScopeProject,
		ProjectID: project.ID,
		Enabled:   true,
	}
	require.NoError(t, agentRepo.Create(targetOwnerContext(t), agent))
	lifecycleRepo := db.Lifecycle
	h := &Handler{
		agentRepo:          agentRepo,
		lifecycleRepo:      lifecycleRepo,
		projectRepo:        projectRepo,
		skillAnalyticsRepo: db.SkillAnalytics,
		agentSkillRoot:     t.TempDir(),
	}
	projectRoot := filepath.Join(project.RepoPath, ".openvibely")
	writeAgentOwnedSkillForTest(t, projectRoot, agent.Key, "edited_owned_skill", "Edited Owned Skill", "Original body")

	updateBody, err := json.Marshal(agentSkillSaveRequest{
		Handle: "edited_owned_skill",
		Scope:  "project",
		Body:   "Updated body.",
	})
	require.NoError(t, err)
	rec := performAgentSkillsRequest(t, h.UpdateAgentOwnedSkill, http.MethodPut, "/agents/"+agent.ID+"/skills/edited_owned_skill?project_id="+project.ID, updateBody, agent.ID, "edited_owned_skill")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	rec = performAgentSkillsRequest(t, h.ArchiveAgentOwnedSkill, http.MethodPost, "/agents/"+agent.ID+"/skills/edited_owned_skill/archive?project_id="+project.ID, []byte(`{"reason":"merged"}`), agent.ID, "edited_owned_skill")
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	events := skillAnalyticsEventsForTest(t, db, "edited_owned_skill")
	require.Len(t, events, 2)
	for _, event := range events {
		require.Equal(t, project.ID, event.ProjectID)
		require.Equal(t, agent.ID, event.AgentID)
		require.Equal(t, models.SkillScopeAgentOwned, event.SkillScope)
		require.Equal(t, models.SkillEventEdited, event.EventType)
		require.Equal(t, models.SkillEventSourceManual, event.Source)
		require.Equal(t, models.SkillSurfaceTaskThread, event.Surface)
	}
}

func skillAnalyticsEventsForTest(t testing.TB, env *teststores.Env, handle string) []models.SkillAnalyticsEvent {
	t.Helper()
	events, err := env.Fixtures.SkillEvents(t.Context(), storefixture.SkillEventFilter{SkillHandle: handle})
	require.NoError(t, err)
	return events
}

func submitSkillPackageImportForTest(t *testing.T, e *echo.Echo, projectID, handle string) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	require.NoError(t, writer.WriteField("scope", "global"))
	addMultipartFile(t, writer, "files", "SKILL.md", `---
kind: openvibely.agent_skill
version: 1
skill:
    key: `+handle+`
    name: Imported Analytics Skill
---

Imported analytics body.
`)
	require.NoError(t, writer.WriteField("paths", handle+"/SKILL.md"))
	require.NoError(t, writer.Close())

	req := httptest.NewRequest(http.MethodPost, "/skills/import?project_id="+projectID, &body)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)
	return rec
}

func TestStandaloneSkillsIndependentAcrossOrganizations(t *testing.T) {
	h, app, _, stores := setupTestHandlerWithStores(t)
	h.SetAgentSkillRoot(t.TempDir())
	require.NoError(t, stores.Fixtures.SeedOrganizationOwner(t.Context(), "second", models.BootstrapUserID))
	checkout := t.TempDir()
	project := func(org, repo, name string) echo.Context {
		ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: org, Role: "owner"})
		p := &models.Project{Name: name, RepoPath: repo}
		require.NoError(t, stores.Projects.Create(ctx, p))
		return app.NewContext(httptest.NewRequest("GET", "/skills?project_id="+p.ID, nil).WithContext(ctx), httptest.NewRecorder())
	}
	a, b := project(models.DefaultOrgID, checkout, "First"), project("second", checkout, "Second")
	other := project("second", t.TempDir(), "Separate checkout")
	save := func(c echo.Context, body string) {
		for _, scope := range []string{"global", "project"} {
			_, err := h.writeStandaloneSkillFromDialog(c, skillSaveRequest{Handle: "custom_" + scope, Name: "Custom skill", Scope: scope, Body: body}, false)
			require.NoError(t, err)
		}
	}
	check := func(c echo.Context, want ...string) {
		t.Helper()
		cards, err := h.listStandaloneSkills(c)
		require.NoError(t, err)
		var listed, analytics []string
		for _, card := range cards {
			listed = append(listed, card.Handle)
		}
		for _, skill := range h.enabledSkillsForAnalytics(c) {
			analytics = append(analytics, skill.Handle)
		}
		require.ElementsMatch(t, want, listed)
		require.ElementsMatch(t, want, analytics)
	}
	save(a, "First instructions")
	check(a, "custom_global", "custom_project")
	check(b)
	check(other)
	save(b, "Second instructions")
	check(b, "custom_global", "custom_project")
	check(other, "custom_global")
	for _, scope := range []string{"global", "project"} {
		args := skillOperationArgs{Operation: "detail", Scope: scope, Handle: "custom_" + scope, ProjectID: b.QueryParam("project_id")}
		got, err := h.executeSkillOperation(b.Request().Context(), args)
		require.NoError(t, err)
		require.Contains(t, got.Detail.Content, "Second instructions")
		args.Operation = "delete"
		_, err = h.executeSkillOperation(b.Request().Context(), args)
		require.NoError(t, err)
		args.Operation = "detail"
		args.ProjectID = a.QueryParam("project_id")
		got, err = h.executeSkillOperation(a.Request().Context(), args)
		require.NoError(t, err)
		require.Contains(t, got.Detail.Content, "First instructions")
	}
	check(b)
	check(a, "custom_global", "custom_project")
}
