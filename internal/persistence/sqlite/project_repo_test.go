package sqlite

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
)

func defaultProjectFixtureContext(ctx context.Context) context.Context {
	return persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID)
}

func TestProjectRepo_DeleteWithCleanupManifestRollsBackBeforeDeleteFailure(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	projectRepo := NewProjectRepo(db)
	project := &models.Project{Name: "Atomic project deletion"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO tasks (id, project_id, title, prompt) VALUES ('atomic-project-task', ?, 'Atomic task', 'test')`, project.ID); err != nil {
		t.Fatal(err)
	}

	injected := errors.New("injected pre-delete failure")
	manifest, deleted, err := projectRepo.DeleteWithCleanupManifest(ctx, project.ID, func(manifest persistence.TaskDeletionManifest) error {
		if len(manifest.TaskIDs) != 1 || manifest.TaskIDs[0] != "atomic-project-task" {
			t.Fatalf("captured task IDs = %v", manifest.TaskIDs)
		}
		return injected
	})
	if !errors.Is(err, injected) || deleted {
		t.Fatalf("DeleteWithCleanupManifest = manifest=%+v deleted=%v err=%v", manifest, deleted, err)
	}
	var projectCount, taskCount int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE id = ?`, project.ID).Scan(&projectCount); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE id = 'atomic-project-task'`).Scan(&taskCount); err != nil {
		t.Fatal(err)
	}
	if projectCount != 1 || taskCount != 1 {
		t.Fatalf("rollback retained project=%d task=%d, want 1/1", projectCount, taskCount)
	}

	manifest, deleted, err = projectRepo.DeleteWithCleanupManifest(ctx, project.ID, nil)
	if err != nil || !deleted || len(manifest.TaskIDs) != 1 {
		t.Fatalf("successful DeleteWithCleanupManifest = manifest=%+v deleted=%v err=%v", manifest, deleted, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM projects WHERE id = ?`, project.ID).Scan(&projectCount); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE id = 'atomic-project-task'`).Scan(&taskCount); err != nil {
		t.Fatal(err)
	}
	if projectCount != 0 || taskCount != 0 {
		t.Fatalf("successful deletion retained project=%d task=%d, want 0/0", projectCount, taskCount)
	}
}

func TestProjectRepo_ListRepoRootsUsesCompactUnorderedProjection(t *testing.T) {
	db, counter := testutil.NewStatementCountingTestDB(t)
	repo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())

	project := &models.Project{
		Name:        "Compact Root",
		Description: strings.Repeat("d", 16<<10),
		RepoPath:    "/repos/compact",
		RepoURL:     "https://example.test/" + strings.Repeat("u", 2<<10),
	}
	if err := repo.Create(defaultProjectFixtureContext(ctx), project); err != nil {
		t.Fatalf("Create: %v", err)
	}

	counter.Reset()
	counter.SetEnabled(true)
	roots, err := repo.ListRepoRoots(ctx)
	counter.SetEnabled(false)
	if err != nil {
		t.Fatalf("ListRepoRoots: %v", err)
	}
	if len(roots) == 0 {
		t.Fatal("expected repository roots")
	}
	var found bool
	for _, root := range roots {
		if root.ID == project.ID {
			found = true
			if root.RepoPath != project.RepoPath {
				t.Fatalf("RepoPath = %q, want %q", root.RepoPath, project.RepoPath)
			}
		}
	}
	if !found {
		t.Fatalf("project %q not returned", project.ID)
	}
	full, err := repo.GetByID(ctx, project.ID)
	if err != nil || full == nil {
		t.Fatalf("GetByID: project=%v err=%v", full, err)
	}
	if full.Description != project.Description || full.RepoURL != project.RepoURL {
		t.Fatal("full project read did not retain rich metadata")
	}

	statements := counter.Statements()
	if len(statements) != 1 {
		t.Fatalf("statements = %d, want 1: %v", len(statements), statements)
	}
	query := strings.ToLower(strings.Join(strings.Fields(statements[0]), " "))
	if query != "select id, repo_path from projects where id != '__all_projects__'" {
		t.Fatalf("unexpected compact query: %s", statements[0])
	}

	rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+statements[0])
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	var plan strings.Builder
	for rows.Next() {
		var id, parent, unused int
		var detail string
		if err := rows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("query plan rows: %v", err)
	}
	planText := strings.ToUpper(plan.String())
	if strings.Contains(planText, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("compact query uses temporary ORDER BY sort:\n%s", plan.String())
	}
	if !strings.Contains(planText, "COVERING INDEX IDX_PROJECTS_REPO_ROOTS") {
		t.Fatalf("compact query does not use repository-root covering index:\n%s", plan.String())
	}
}

func TestProjectRepo_ListRepoValidationProjectsUsesCompactUnorderedProjection(t *testing.T) {
	db, counter := testutil.NewStatementCountingTestDB(t)
	repo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())

	project := &models.Project{
		Name:        "Validation project",
		Description: strings.Repeat("description ", 1024),
		RepoPath:    "/repos/validation",
		RepoURL:     "https://example.test/" + strings.Repeat("url/", 256),
	}
	if err := repo.Create(defaultProjectFixtureContext(ctx), project); err != nil {
		t.Fatalf("Create: %v", err)
	}

	counter.Reset()
	counter.SetEnabled(true)
	rows, err := repo.ListRepoValidationProjects(ctx)
	counter.SetEnabled(false)
	if err != nil {
		t.Fatalf("ListRepoValidationProjects: %v", err)
	}
	var found *persistence.ProjectRepoValidationProject
	for i := range rows {
		if rows[i].ID == project.ID {
			found = &rows[i]
			break
		}
	}
	if found == nil {
		t.Fatalf("project %q not returned from validation projection", project.ID)
	}
	if found.Name != project.Name || found.RepoPath != project.RepoPath || found.RepoURL != project.RepoURL {
		t.Fatalf("validation row = %+v, want identity/repository fields from %+v", *found, *project)
	}

	statements := counter.Statements()
	if len(statements) != 1 {
		t.Fatalf("statements = %d, want 1: %v", len(statements), statements)
	}
	query := strings.ToLower(strings.Join(strings.Fields(statements[0]), " "))
	if query != "select id, name, repo_path, repo_url from projects where id != '__all_projects__'" {
		t.Fatalf("unexpected validation query: %s", statements[0])
	}

	planRows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+statements[0])
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer planRows.Close()
	var plan strings.Builder
	for planRows.Next() {
		var id, parent, unused int
		var detail string
		if err := planRows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	if err := planRows.Err(); err != nil {
		t.Fatalf("query plan rows: %v", err)
	}
	if strings.Contains(strings.ToUpper(plan.String()), "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("validation query uses temporary ORDER BY sort:\n%s", plan.String())
	}

	counter.Reset()
	full, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	for i := range full {
		if full[i].ID == project.ID {
			if full[i].Description != project.Description || full[i].RepoURL != project.RepoURL || full[i].RepoPath != project.RepoPath {
				t.Fatalf("full project row lost rich fields: %+v", full[i])
			}
			return
		}
	}
	t.Fatalf("project %q not returned from full List", project.ID)
}

func TestProjectRepo_GetIdentityByIDUsesCompactPrimaryKeyProjection(t *testing.T) {
	db, counter := testutil.NewStatementCountingTestDB(t)
	ctx := persistence.WithServerMaintenance(context.Background())
	repo := NewProjectRepo(db)
	project := &models.Project{
		Name:        "Compact identity project",
		Description: strings.Repeat("d", 16<<10),
		RepoPath:    strings.Repeat("p", 2<<10),
		RepoURL:     strings.Repeat("u", 2<<10),
	}
	if err := repo.Create(defaultProjectFixtureContext(ctx), project); err != nil {
		t.Fatalf("Create: %v", err)
	}

	counter.Reset()
	counter.SetEnabled(true)
	identity, err := repo.GetIdentityByID(ctx, project.ID)
	counter.SetEnabled(false)
	if err != nil {
		t.Fatalf("GetIdentityByID: %v", err)
	}
	if identity == nil || identity.ID != project.ID || identity.Name != project.Name {
		t.Fatalf("identity = %+v, want id/name from %+v", identity, project)
	}
	if statements := counter.Statements(); len(statements) != 1 {
		t.Fatalf("statements = %d, want one: %v", len(statements), statements)
	} else if query := strings.ToLower(strings.Join(strings.Fields(statements[0]), " ")); query != "select id, name from projects where id = ?" {
		t.Fatalf("unexpected identity query: %s", statements[0])
	}

	full, err := repo.GetByID(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if full == nil || full.Description != project.Description || full.RepoPath != project.RepoPath || full.RepoURL != project.RepoURL {
		t.Fatalf("full project = %+v, want rich metadata retained", full)
	}

	for _, id := range []string{project.ID, "missing-project-identity"} {
		rows, err := db.QueryContext(ctx, "EXPLAIN QUERY PLAN "+projectIdentityByIDQuery, id)
		if err != nil {
			t.Fatalf("EXPLAIN QUERY PLAN for %q: %v", id, err)
		}
		var plan strings.Builder
		for rows.Next() {
			var rowID, parent, unused int
			var detail string
			if err := rows.Scan(&rowID, &parent, &unused, &detail); err != nil {
				rows.Close()
				t.Fatalf("scan query plan for %q: %v", id, err)
			}
			plan.WriteString(detail)
			plan.WriteByte('\n')
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			t.Fatalf("query plan rows for %q: %v", id, err)
		}
		rows.Close()
		planText := strings.ToUpper(plan.String())
		if strings.Contains(planText, "SCAN PROJECTS") || strings.Contains(planText, "USE TEMP B-TREE") {
			t.Fatalf("identity query plan for %q is not a direct lookup:\n%s", id, plan.String())
		}
		if !strings.Contains(planText, "SEARCH PROJECTS") ||
			(!strings.Contains(planText, "USING INDEX SQLITE_AUTOINDEX_PROJECTS_1") && !strings.Contains(planText, "USING INTEGER PRIMARY KEY")) {
			t.Fatalf("identity query plan for %q does not prove primary-key lookup:\n%s", id, plan.String())
		}
	}

	missing, err := repo.GetIdentityByID(ctx, "missing-project-identity")
	if err != nil {
		t.Fatalf("GetIdentityByID missing: %v", err)
	}
	if missing != nil {
		t.Fatalf("missing identity = %+v, want nil", missing)
	}
}

func TestProjectRepo_CreateAndGetByID(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())

	p := &models.Project{
		Name:        "Test Project",
		Description: "A test project",
		RepoPath:    "/path/to/repo",
		RepoURL:     "https://github.example.com/acme/widgets",
	}

	if err := repo.Create(defaultProjectFixtureContext(ctx), p); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if p.ID == "" {
		t.Fatal("expected ID to be set after Create")
	}

	got, err := repo.GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got == nil {
		t.Fatal("expected project, got nil")
	}
	if got.Name != "Test Project" {
		t.Errorf("expected Name=Test Project, got %q", got.Name)
	}
	if got.DefaultAgentConfigID != nil {
		t.Errorf("expected DefaultAgentConfigID=nil, got %v", got.DefaultAgentConfigID)
	}
}

func TestProjectRepo_CreateWithDefaultAgent(t *testing.T) {
	db := testutil.NewTestDB(t)
	projectRepo := NewProjectRepo(db)
	agentRepo := NewLLMConfigRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create an agent
	agent := &models.LLMConfig{
		Name:     "Test Agent",
		Provider: models.ProviderAnthropic,
		Model:    "claude-sonnet-4-5-20250929",
	}
	if err := agentRepo.Create(ctx, agent); err != nil {
		t.Fatalf("Create agent: %v", err)
	}

	// Create project with default agent
	p := &models.Project{
		Name:                 "Project With Agent",
		Description:          "Has a default agent",
		DefaultAgentConfigID: &agent.ID,
	}
	if err := projectRepo.Create(ctx, p); err != nil {
		t.Fatalf("Create project: %v", err)
	}

	got, err := projectRepo.GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.DefaultAgentConfigID == nil {
		t.Fatal("expected DefaultAgentConfigID to be set")
	}
	if *got.DefaultAgentConfigID != agent.ID {
		t.Errorf("expected DefaultAgentConfigID=%s, got %s", agent.ID, *got.DefaultAgentConfigID)
	}
}

func TestProjectRepo_UpdateDefaultAgent(t *testing.T) {
	db := testutil.NewTestDB(t)
	projectRepo := NewProjectRepo(db)
	agentRepo := NewLLMConfigRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create two agents
	agent1 := &models.LLMConfig{
		Name:     "Agent 1",
		Provider: models.ProviderAnthropic,
		Model:    "claude-sonnet-4-5-20250929",
	}
	agent2 := &models.LLMConfig{
		Name:     "Agent 2",
		Provider: models.ProviderAnthropic,
		Model:    "claude-haiku-4-5-20251001",
		APIKey:   "sk-test",
	}
	agentRepo.Create(ctx, agent1)
	agentRepo.Create(ctx, agent2)

	// Create project without default agent
	p := &models.Project{
		Name: "Test Update",
	}
	projectRepo.Create(ctx, p)

	// Update to set default agent
	p.DefaultAgentConfigID = &agent1.ID
	if err := projectRepo.Update(ctx, p); err != nil {
		t.Fatalf("Update: %v", err)
	}

	got, _ := projectRepo.GetByID(ctx, p.ID)
	if got.DefaultAgentConfigID == nil || *got.DefaultAgentConfigID != agent1.ID {
		t.Errorf("expected DefaultAgentConfigID=%s, got %v", agent1.ID, got.DefaultAgentConfigID)
	}

	// Update to change default agent
	p.DefaultAgentConfigID = &agent2.ID
	if err := projectRepo.Update(ctx, p); err != nil {
		t.Fatalf("Update: %v", err)
	}

	got, _ = projectRepo.GetByID(ctx, p.ID)
	if got.DefaultAgentConfigID == nil || *got.DefaultAgentConfigID != agent2.ID {
		t.Errorf("expected DefaultAgentConfigID=%s, got %v", agent2.ID, got.DefaultAgentConfigID)
	}

	// Update to clear default agent
	p.DefaultAgentConfigID = nil
	if err := projectRepo.Update(ctx, p); err != nil {
		t.Fatalf("Update: %v", err)
	}

	got, _ = projectRepo.GetByID(ctx, p.ID)
	if got.DefaultAgentConfigID != nil {
		t.Errorf("expected DefaultAgentConfigID=nil, got %v", got.DefaultAgentConfigID)
	}
}

func TestProjectRepo_List_IncludesDefaultAgent(t *testing.T) {
	db := testutil.NewTestDB(t)
	projectRepo := NewProjectRepo(db)
	agentRepo := NewLLMConfigRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	agent := &models.LLMConfig{
		Name:     "Test Agent",
		Provider: models.ProviderAnthropic,
		Model:    "claude-sonnet-4-5-20250929",
	}
	agentRepo.Create(ctx, agent)

	// Create projects: one with default agent, one without
	p1 := &models.Project{
		Name:                 "With Agent",
		DefaultAgentConfigID: &agent.ID,
	}
	p2 := &models.Project{
		Name: "Without Agent",
	}
	projectRepo.Create(ctx, p1)
	projectRepo.Create(ctx, p2)

	projects, err := projectRepo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	// Find our created projects (seeded default project may also exist)
	var withAgent, withoutAgent *models.Project
	for i := range projects {
		switch projects[i].Name {
		case "With Agent":
			withAgent = &projects[i]
		case "Without Agent":
			withoutAgent = &projects[i]
		}
	}

	if withAgent == nil {
		t.Fatal("expected 'With Agent' project in list")
	}
	if withAgent.DefaultAgentConfigID == nil || *withAgent.DefaultAgentConfigID != agent.ID {
		t.Errorf("expected DefaultAgentConfigID=%s for 'With Agent', got %v", agent.ID, withAgent.DefaultAgentConfigID)
	}

	if withoutAgent == nil {
		t.Fatal("expected 'Without Agent' project in list")
	}
	if withoutAgent.DefaultAgentConfigID != nil {
		t.Errorf("expected DefaultAgentConfigID=nil for 'Without Agent', got %v", withoutAgent.DefaultAgentConfigID)
	}
}

func TestProjectRepo_CreatePreservesRepoPath(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())

	specifiedPath := "/Users/testuser/go/src/github.com/myorg/my-project"
	p := &models.Project{
		Name:        "Path Test Project",
		Description: "Testing repo_path preservation",
		RepoPath:    specifiedPath,
	}

	if err := repo.Create(defaultProjectFixtureContext(ctx), p); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if p.ID == "" {
		t.Fatal("expected ID to be set after Create")
	}
	// Verify repo_path is preserved in the returned struct
	if p.RepoPath != specifiedPath {
		t.Errorf("expected RepoPath=%q after Create, got %q", specifiedPath, p.RepoPath)
	}

	// Verify repo_path is correctly stored in the database
	got, err := repo.GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.RepoPath != specifiedPath {
		t.Errorf("expected RepoPath=%q from DB, got %q", specifiedPath, got.RepoPath)
	}
}

func TestProjectRepo_MaxWorkers(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())

	// Create project without max_workers (should be nil)
	p := &models.Project{
		Name: "No Limit Project",
	}
	if err := repo.Create(defaultProjectFixtureContext(ctx), p); err != nil {
		t.Fatalf("Create: %v", err)
	}

	got, err := repo.GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.MaxWorkers != nil {
		t.Errorf("expected MaxWorkers=nil, got %v", got.MaxWorkers)
	}

	// Create project with max_workers set
	maxW := 3
	p2 := &models.Project{
		Name:       "Limited Project",
		MaxWorkers: &maxW,
	}
	if err := repo.Create(defaultProjectFixtureContext(ctx), p2); err != nil {
		t.Fatalf("Create limited: %v", err)
	}

	got2, err := repo.GetByID(ctx, p2.ID)
	if err != nil {
		t.Fatalf("GetByID limited: %v", err)
	}
	if got2.MaxWorkers == nil {
		t.Fatal("expected MaxWorkers to be set")
	}
	if *got2.MaxWorkers != 3 {
		t.Errorf("expected MaxWorkers=3, got %d", *got2.MaxWorkers)
	}

	// Update max_workers
	newMax := 5
	p.MaxWorkers = &newMax
	if err := repo.Update(ctx, p); err != nil {
		t.Fatalf("Update: %v", err)
	}

	got, _ = repo.GetByID(ctx, p.ID)
	if got.MaxWorkers == nil || *got.MaxWorkers != 5 {
		t.Errorf("expected MaxWorkers=5, got %v", got.MaxWorkers)
	}

	// Clear max_workers
	p.MaxWorkers = nil
	if err := repo.Update(ctx, p); err != nil {
		t.Fatalf("Update clear: %v", err)
	}

	got, _ = repo.GetByID(ctx, p.ID)
	if got.MaxWorkers != nil {
		t.Errorf("expected MaxWorkers=nil after clear, got %v", got.MaxWorkers)
	}
}

func TestProjectRepo_List_IncludesMaxWorkers(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())

	maxW := 2
	p1 := &models.Project{
		Name:       "Limited",
		MaxWorkers: &maxW,
	}
	p2 := &models.Project{
		Name: "Unlimited",
	}
	repo.Create(defaultProjectFixtureContext(ctx), p1)
	repo.Create(defaultProjectFixtureContext(ctx), p2)

	projects, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}

	var limited, unlimited *models.Project
	for i := range projects {
		switch projects[i].Name {
		case "Limited":
			limited = &projects[i]
		case "Unlimited":
			unlimited = &projects[i]
		}
	}

	if limited == nil {
		t.Fatal("expected 'Limited' project in list")
	}
	if limited.MaxWorkers == nil || *limited.MaxWorkers != 2 {
		t.Errorf("expected MaxWorkers=2 for 'Limited', got %v", limited.MaxWorkers)
	}

	if unlimited == nil {
		t.Fatal("expected 'Unlimited' project in list")
	}
	if unlimited.MaxWorkers != nil {
		t.Errorf("expected MaxWorkers=nil for 'Unlimited', got %v", unlimited.MaxWorkers)
	}
}

func TestProjectRepo_MaxWorkersAllowsHighValuesAndRejectsNegative(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())

	high := 100
	project := &models.Project{Name: "High Limit", MaxWorkers: &high}
	if err := repo.Create(defaultProjectFixtureContext(ctx), project); err != nil {
		t.Fatalf("Create high-limit project: %v", err)
	}
	got, err := repo.GetByID(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetByID high-limit project: %v", err)
	}
	if got.MaxWorkers == nil || *got.MaxWorkers != high {
		t.Fatalf("high project MaxWorkers = %v, want %d", got.MaxWorkers, high)
	}

	negative := -1
	project.MaxWorkers = &negative
	if err := repo.Update(ctx, project); err == nil {
		t.Fatal("Update with negative project limit succeeded")
	}
	got, err = repo.GetByID(ctx, project.ID)
	if err != nil {
		t.Fatalf("GetByID after rejected update: %v", err)
	}
	if got.MaxWorkers == nil || *got.MaxWorkers != high {
		t.Fatalf("rejected negative update changed MaxWorkers to %v", got.MaxWorkers)
	}
}

func TestProjectRepo_DefaultAgentFKConstraint(t *testing.T) {
	db := testutil.NewTestDB(t)
	projectRepo := NewProjectRepo(db)
	agentRepo := NewLLMConfigRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create an agent and a project using it as default
	agent := &models.LLMConfig{
		Name:     "FK Test Agent",
		Provider: models.ProviderAnthropic,
		Model:    "claude-sonnet-4-5-20250929",
	}
	agentRepo.Create(ctx, agent)

	p := &models.Project{
		Name:                 "FK Test Project",
		DefaultAgentConfigID: &agent.ID,
	}
	projectRepo.Create(ctx, p)

	// Delete the agent - ON DELETE SET NULL should clear the FK
	agentRepo.Delete(ctx, agent.ID)

	got, err := projectRepo.GetByID(ctx, p.ID)
	if err != nil {
		t.Fatalf("GetByID after agent delete: %v", err)
	}
	if got.DefaultAgentConfigID != nil {
		t.Errorf("expected DefaultAgentConfigID=nil after agent deleted (ON DELETE SET NULL), got %v", got.DefaultAgentConfigID)
	}
}

func TestProjectManagedPermissionsProjection(t *testing.T) {
	ctx := persistence.WithServerMaintenance(context.Background())
	db := testutil.NewTestDB(t)
	repo := NewProjectRepo(db)
	p := &models.Project{Name: "permissions projection", Description: strings.Repeat("unused", 10000)}
	if err := repo.Create(defaultProjectFixtureContext(ctx), p); err != nil {
		t.Fatal(err)
	}
	for _, grants := range []models.SkillMemoryPermissions{models.NewProjectPermissions(), {}, {ReadSkills: true, AllowGlobalSkillWrites: true}} {
		p.SkillMemoryPermissions = &grants
		if err := repo.Update(ctx, p); err != nil {
			t.Fatal(err)
		}
		got, err := repo.GetManagedPermissions(ctx, p.ID)
		if err != nil || got != grants {
			t.Fatalf("permissions=%+v err=%v want=%+v", got, err, grants)
		}
	}
	got, err := repo.GetManagedPermissions(ctx, "missing")
	if err != nil || got != (models.SkillMemoryPermissions{}) {
		t.Fatalf("missing project granted access: %+v %v", got, err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := repo.GetManagedPermissions(cancelled, p.ID); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancel=%v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE projects SET skill_memory_permissions='invalid' WHERE id=?`, p.ID); err != nil {
		t.Fatal(err)
	}
	if grants, err := repo.GetManagedPermissions(ctx, p.ID); err == nil || grants != (models.SkillMemoryPermissions{}) {
		t.Fatalf("invalid grants=%+v err=%v", grants, err)
	}
}
