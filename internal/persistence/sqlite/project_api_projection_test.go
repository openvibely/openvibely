package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestProjectRepo_ListAPIProjectsUsesCompactProjection(t *testing.T) {
	db, counter := testutil.NewStatementCountingTestDB(t)
	repo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())

	description := strings.Repeat("description-", 4096)
	repoPath := "/workspace/" + strings.Repeat("repository/", 64)
	repoURL := "https://github.example.test/" + strings.Repeat("repository/", 64)
	seedSelectorProject(t, db, "api-compact", "API Compact", false, description, repoPath, repoURL)
	if _, err := db.ExecContext(ctx, `UPDATE projects SET created_at = ?, updated_at = ? WHERE id = ?`,
		"2024-01-02 03:04:05", "2024-01-03 04:05:06", "api-compact"); err != nil {
		t.Fatalf("set project timestamps: %v", err)
	}

	counter.SetEnabled(true)
	counter.Reset()
	projects, err := repo.ListAPIProjects(ctx)
	if err != nil {
		t.Fatalf("ListAPIProjects: %v", err)
	}
	statements := counter.Statements()
	if len(statements) != 1 {
		t.Fatalf("ListAPIProjects statements = %d, want 1: %#v", len(statements), statements)
	}
	query := strings.ToLower(strings.Join(strings.Fields(statements[0]), " "))
	if query != "select id, name, repo_path, repo_url, created_at from projects where id != '__all_projects__' order by is_default desc, name asc" {
		t.Fatalf("ListAPIProjects query = %q", query)
	}

	var compactFound bool
	for _, project := range projects {
		if project.ID != "api-compact" {
			continue
		}
		compactFound = true
		if project.Name != "API Compact" || project.RepoPath != repoPath {
			t.Fatalf("compact project identity/path = %+v", project)
		}
		if got := project.CreatedAt.Format("2006-01-02T15:04:05Z07:00"); got != "2024-01-02T03:04:05Z" {
			t.Fatalf("compact project created_at = %q", got)
		}
	}
	if !compactFound {
		t.Fatal("compact API projection did not return api-compact")
	}

	full, err := repo.GetByID(ctx, "api-compact")
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if full == nil || full.Description != description || full.RepoPath != repoPath || full.RepoURL != repoURL {
		t.Fatalf("full project read lost omitted fields: %+v", full)
	}
}

func TestProjectRepo_ListAPIProjectsOrderingMatchesFullList(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())
	if _, err := db.ExecContext(ctx, `UPDATE projects SET is_default = 0`); err != nil {
		t.Fatalf("clear default project flag: %v", err)
	}
	seedSelectorProject(t, db, "api-default", "Zebra Default", true, "", "/default/path", "")
	seedSelectorProject(t, db, "api-alpha", "Alpha", false, "", "/alpha/path", "")
	seedSelectorProject(t, db, "api-same-b", "Same", false, "", "/same-b/path", "")
	seedSelectorProject(t, db, "api-same-a", "Same", false, "", "/same-a/path", "")

	full, err := repo.List(ctx)
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	compact, err := repo.ListAPIProjects(ctx)
	if err != nil {
		t.Fatalf("ListAPIProjects: %v", err)
	}
	if len(full) != len(compact) {
		t.Fatalf("full rows = %d, compact rows = %d", len(full), len(compact))
	}
	for i := range full {
		if full[i].ID != compact[i].ID || full[i].Name != compact[i].Name || full[i].RepoPath != compact[i].RepoPath || !full[i].CreatedAt.Equal(compact[i].CreatedAt) {
			t.Fatalf("ordering/values differ at %d: full=%+v compact=%+v", i, full[i], compact[i])
		}
	}
	if compact[0].ID != "api-default" {
		t.Fatalf("default project was not first: %q", compact[0].ID)
	}
	for i := 2; i < len(compact); i++ {
		if compact[i-1].Name > compact[i].Name {
			t.Fatalf("non-default names are not ascending at %d: %q > %q", i, compact[i-1].Name, compact[i].Name)
		}
	}
}

func TestProjectRepo_ListAPIProjectsQueryPlanUsesSelectorOrderIndex(t *testing.T) {
	db := testutil.NewTestDB(t)
	rows, err := db.QueryContext(context.Background(), `EXPLAIN QUERY PLAN `+projectAPIProjectsQuery)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()

	var plan strings.Builder
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		plan.WriteString(detail)
		plan.WriteByte('\n')
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("query plan rows: %v", err)
	}
	planText := plan.String()
	if !strings.Contains(planText, "idx_projects_selector_order") {
		t.Fatalf("API project query did not use selector-order index: %s", planText)
	}
	if strings.Contains(planText, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("API project query uses a temporary order B-tree: %s", planText)
	}
}

func TestProjectRepo_ListAPIProjectsEmpty(t *testing.T) {
	db := testutil.NewTestDB(t)
	if _, err := db.ExecContext(context.Background(), `DELETE FROM projects`); err != nil {
		t.Fatalf("delete projects: %v", err)
	}
	projects, err := NewProjectRepo(db).ListAPIProjects(context.Background())
	if err != nil {
		t.Fatalf("ListAPIProjects: %v", err)
	}
	if len(projects) != 0 {
		t.Fatalf("ListAPIProjects returned %d rows for an empty workspace", len(projects))
	}
}

func TestProjectRepo_ListAPIProjectsScopedRefreshPreservesIdentities(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewProjectRepo(db)
	ctx := defaultProjectFixtureContext(t.Context())
	scoped := models.WithScopeProjects(ctx, []string{"selected"})
	seedSelectorProject(t, db, "selected", "Selected", false, "", "", "https://example.com/selected")
	// A directory without a remote resolves asynchronously to a known empty key.
	path := t.TempDir()
	seedSelectorProject(t, db, "other", "Other", false, "", path, "")
	changes, stop := repo.SubscribeRepositoryChanges()
	defer stop()
	list := func(ctx context.Context) map[string]models.ProjectAPIItem {
		t.Helper()
		projects, err := repo.ListAPIProjects(ctx)
		require.NoError(t, err)
		byID := make(map[string]models.ProjectAPIItem)
		for _, p := range projects {
			byID[p.ID] = p
		}
		return byID
	}
	require.True(t, list(ctx)["other"].RepoPending)
	select {
	case <-changes:
	case <-time.After(time.Second):
		t.Fatal("repository lookup did not finish")
	}
	warm := list(ctx)
	require.Contains(t, warm, "other")
	require.False(t, warm["other"].RepoPending)
	for range 5 {
		visible := list(scoped)
		require.Len(t, visible, 1)
		require.Contains(t, visible, "selected")
		require.Equal(t, warm, list(ctx))
	}

	selected, err := repo.GetByID(ctx, "selected")
	require.NoError(t, err)
	selected.RepoURL, selected.RepoPath = "", path
	require.NoError(t, repo.UpdateSettings(ctx, selected))
	shared := list(ctx)
	require.Empty(t, shared["selected"].RepoKey)
	require.False(t, shared["selected"].RepoPending)
	require.Equal(t, warm["other"], shared["other"])

	require.NoError(t, repo.Delete(ctx, "other"))
	remaining := list(ctx)
	require.NotContains(t, remaining, "other")
	require.Equal(t, shared["selected"], remaining["selected"])
	_, pending := repo.identities.State("other", "", path, false)
	require.True(t, pending, "deleted project must lose its resolved state")
}
