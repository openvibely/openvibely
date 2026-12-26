package handler

import (
	"context"

	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/storefixture"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
)

type apiProjectProjectionFixture struct {
	counter     storefixture.IOCounter
	projectRepo persistence.ProjectStore
	h           *Handler
	e           *echo.Echo
}

func TestAPIGetProjectsUsesCompactProjectionOnProductionFixtures(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping production-shaped API project fixture in short mode")
	}

	for _, projectCount := range []int{1, 50, 500} {
		t.Run(fmt.Sprintf("%d projects", projectCount), func(t *testing.T) {
			fixture := newAPIProjectProjectionFixture(t, projectCount)
			responseBytes, sqlStatements := fixture.queryMetrics(t, fixture.renderCompactHandler)
			if sqlStatements != 1 {
				t.Fatalf("compact SQL statements = %d, want one", sqlStatements)
			}
			if responseBytes == 0 || fixture.selectedRowBytes(t) == 0 {
				t.Fatal("compact projection returned an empty response")
			}
		})
	}
}

func BenchmarkAPIGetProjectsProjection(b *testing.B) {
	for _, projectCount := range []int{1, 50, 500} {
		fixture := newAPIProjectProjectionFixture(b, projectCount)
		for _, tc := range []struct {
			name   string
			render func(testing.TB) (string, error)
		}{
			{name: "compact API handler", render: fixture.renderCompactHandler},
		} {
			b.Run(fmt.Sprintf("%d_projects/%s", projectCount, tc.name), func(b *testing.B) {
				if _, err := tc.render(b); err != nil {
					b.Fatalf("warm render: %v", err)
				}
				selectedRowBytes := fixture.selectedRowBytes(b)
				responseBytes, sqlStatements := fixture.queryMetrics(b, tc.render)
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					if _, err := tc.render(b); err != nil {
						b.Fatalf("render: %v", err)
					}
				}
				b.StopTimer()
				b.ReportMetric(float64(selectedRowBytes), "selected_row_bytes")
				b.ReportMetric(float64(responseBytes), "json_response_bytes")
				b.ReportMetric(float64(sqlStatements), "sql_statements")
			})
		}
	}
}

func newAPIProjectProjectionFixture(tb testing.TB, projectCount int) *apiProjectProjectionFixture {
	tb.Helper()
	env := teststores.New(tb, teststores.WithIOCounting())
	counter := env.IO
	seedAPIProjectionProjects(tb, env, projectCount)
	repo := env.Projects
	projectSvc := service.NewProjectService(repo)
	return &apiProjectProjectionFixture{

		counter:     counter,
		projectRepo: repo,
		h:           &Handler{projectSvc: projectSvc},
		e:           echo.New(),
	}
}

func seedAPIProjectionProjects(tb testing.TB, env *teststores.Env, projectCount int) {
	tb.Helper()
	ctx := context.Background()
	if err := env.Fixtures.ClearProjects(ctx); err != nil {
		tb.Fatal(err)
	}
	largeDescription := strings.Repeat("production-shaped project description ", 4096)
	largePath := "/private/workspaces/" + strings.Repeat("nested-local-repository/", 64)
	largeURL := "https://github.example.test/openvibely/" + strings.Repeat("repository-configuration/", 64)
	var projects []models.Project
	for i := 0; i < projectCount; i++ {
		projects = append(projects, models.Project{ID: fmt.Sprintf("api-projection-project-%04d", i), Name: fmt.Sprintf("API Projection Project %04d", i), Description: largeDescription, RepoPath: largePath, RepoURL: largeURL, IsDefault: i == 0})
	}
	if err := env.Fixtures.SeedProjects(ctx, projects); err != nil {
		tb.Fatal(err)
	}
}

func (fixture *apiProjectProjectionFixture) renderCompactHandler(tb testing.TB) (string, error) {
	tb.Helper()
	rec := httptest.NewRecorder()
	ctx := fixture.e.NewContext(httptest.NewRequest(http.MethodGet, "/api/projects", nil), rec)
	if err := fixture.h.APIGetProjects(ctx); err != nil {
		return "", err
	}
	if rec.Code != http.StatusOK {
		return "", fmt.Errorf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	return rec.Body.String(), nil
}

func (fixture *apiProjectProjectionFixture) queryMetrics(tb testing.TB, render func(testing.TB) (string, error)) (int, int) {
	tb.Helper()
	fixture.counter.SetEnabled(true)
	fixture.counter.Reset()
	body, err := render(tb)
	fixture.counter.SetEnabled(false)
	if err != nil {
		tb.Fatalf("query-metric render: %v", err)
	}
	return len(body), fixture.counter.Snapshot().Requests
}

func (fixture *apiProjectProjectionFixture) selectedRowBytes(tb testing.TB) int {
	tb.Helper()
	fixture.counter.SetEnabled(false)
	projects, err := fixture.projectRepo.ListAPIProjects(context.Background())
	if err != nil {
		tb.Fatalf("compact project rows for byte metric: %v", err)
	}
	return compactProjectSelectedRowBytes(projects)
}

func compactProjectSelectedRowBytes(projects []models.ProjectAPIItem) int {
	var total int
	for _, project := range projects {
		total += len(project.ID) + len(project.Name) + len(project.RepoPath) + len(project.CreatedAt.Format(time.RFC3339))
	}
	return total
}
