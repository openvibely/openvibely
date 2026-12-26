package service

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/storefixture"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
)

type validationProjectionFixture struct {
	counter     storefixture.IOCounter
	projectRepo persistence.ProjectStore
	projectSvc  *ProjectService
}

func TestValidateRepoPathsUsesCompactProductionProjection(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping file-backed startup validation fixture in short mode")
	}

	for _, projectCount := range []int{1, 50, 500} {
		t.Run(fmt.Sprintf("%d projects", projectCount), func(t *testing.T) {
			fixture := newValidationProjectionFixture(t, projectCount)
			loadStatements := fixture.countProjectLoadStatements(t)
			if loadStatements != 1 {
				t.Fatalf("compact project-load SQL statements = %d, want one", loadStatements)
			}
			validationStatements := fixture.countCompleteValidationStatements(t)
			if validationStatements != 1 {
				t.Fatalf("compact validation SQL statements = %d, want one", validationStatements)
			}
			if fixture.selectedBytes(t) == 0 {
				t.Fatal("compact project load selected no data")
			}
		})
	}
}

func BenchmarkValidateRepoPathsProjectionFileBacked(b *testing.B) {
	for _, projectCount := range []int{1, 50, 500} {
		fixture := newValidationProjectionFixture(b, projectCount)
		b.Run(fmt.Sprintf("%d_projects/project_load", projectCount), func(b *testing.B) {
			fixture.counter.SetEnabled(false)
			if _, err := fixture.projectRepo.ListRepoValidationProjects(context.Background()); err != nil {
				b.Fatalf("warm compact project load: %v", err)
			}
			fixture.counter.Reset()
			fixture.counter.SetEnabled(true)
			if _, err := fixture.projectRepo.ListRepoValidationProjects(context.Background()); err != nil {
				b.Fatalf("count compact project load: %v", err)
			}
			statementCount := fixture.counter.Snapshot().Requests
			fixture.counter.SetEnabled(false)
			selectedBytes := validationCompactSelectedBytes(b, fixture.projectRepo)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if _, err := fixture.projectRepo.ListRepoValidationProjects(context.Background()); err != nil {
					b.Fatalf("compact project load: %v", err)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(selectedBytes), "selected_scanned_bytes/op")
			b.ReportMetric(float64(statementCount), "sql_statements/op")
		})

		b.Run(fmt.Sprintf("%d_projects/complete_validation", projectCount), func(b *testing.B) {
			fixture.counter.SetEnabled(false)
			if got := fixture.projectSvc.ValidateRepoPaths(context.Background()); len(got) != 0 {
				b.Fatalf("warm validation warnings = %v", got)
			}
			fixture.counter.Reset()
			fixture.counter.SetEnabled(true)
			if got := fixture.projectSvc.ValidateRepoPaths(context.Background()); len(got) != 0 {
				b.Fatalf("count validation warnings = %v", got)
			}
			statementCount := fixture.counter.Snapshot().Requests
			fixture.counter.SetEnabled(false)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if got := fixture.projectSvc.ValidateRepoPaths(context.Background()); len(got) != 0 {
					b.Fatalf("validation warnings = %v", got)
				}
			}
			b.StopTimer()
			b.ReportMetric(float64(statementCount), "sql_statements/op")
		})
	}
}

func newValidationProjectionFixture(tb testing.TB, projectCount int) *validationProjectionFixture {
	tb.Helper()
	env := teststores.New(tb, teststores.WithProductionTopology(), teststores.WithIOCounting())

	repoPath := filepath.Join(tb.TempDir(), "existing-repository")
	if err := os.MkdirAll(repoPath, 0o755); err != nil {
		tb.Fatalf("create existing repository path: %v", err)
	}
	seedValidationProjectionProjects(tb, env, projectCount, repoPath)
	repo := env.Projects
	return &validationProjectionFixture{
		counter:     env.IO,
		projectRepo: repo,
		projectSvc:  NewProjectService(repo),
	}
}

func seedValidationProjectionProjects(tb testing.TB, env *teststores.Env, projectCount int, repoPath string) {
	tb.Helper()
	ctx := context.Background()
	if err := env.Fixtures.RemoveAllProjects(ctx); err != nil {
		tb.Fatal(err)
	}
	var projects []models.Project
	largeDescription := strings.Repeat("production-shaped project description ", 16<<10/len("production-shaped project description "))
	largeURL := "https://github.example.test/openvibely/" + strings.Repeat("repository-configuration/", 80)
	for i := 0; i < projectCount; i++ {
		p := models.Project{ID: fmt.Sprintf("validation-projection-project-%04d", i), Name: fmt.Sprintf("Validation Project %04d", i), Description: largeDescription, RepoPath: repoPath, RepoURL: largeURL, IsDefault: i == 0}
		projects = append(projects, p)
	}
	if err := env.Fixtures.SeedProjects(ctx, projects); err != nil {
		tb.Fatal(err)
	}
}

func (fixture *validationProjectionFixture) countProjectLoadStatements(tb testing.TB) int {
	tb.Helper()
	fixture.counter.Reset()
	fixture.counter.SetEnabled(true)
	if _, err := fixture.projectRepo.ListRepoValidationProjects(context.Background()); err != nil {
		tb.Fatalf("count compact project load: %v", err)
	}
	fixture.counter.SetEnabled(false)
	return fixture.counter.Snapshot().Requests
}

func (fixture *validationProjectionFixture) countCompleteValidationStatements(tb testing.TB) int {
	tb.Helper()
	fixture.counter.Reset()
	fixture.counter.SetEnabled(true)
	if got := fixture.projectSvc.ValidateRepoPaths(context.Background()); len(got) != 0 {
		tb.Fatalf("compact validation warnings = %v", got)
	}
	fixture.counter.SetEnabled(false)
	return fixture.counter.Snapshot().Requests
}

func (fixture *validationProjectionFixture) selectedBytes(tb testing.TB) int {
	tb.Helper()
	fixture.counter.SetEnabled(false)
	return validationCompactSelectedBytes(tb, fixture.projectRepo)
}

func validationCompactSelectedBytes(tb testing.TB, repo persistence.ProjectStore) int {
	tb.Helper()
	projects, err := repo.ListRepoValidationProjects(context.Background())
	if err != nil {
		tb.Fatalf("compact project rows for selected-byte metric: %v", err)
	}
	var total int
	for _, project := range projects {
		total += len(project.ID) + len(project.Name) + len(project.RepoPath) + len(project.RepoURL)
	}
	return total
}
