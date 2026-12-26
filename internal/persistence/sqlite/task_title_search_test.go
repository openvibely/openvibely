package sqlite

import (
	"context"
	"fmt"
	"github.com/openvibely/openvibely/internal/persistence"
	"slices"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil"
)

// Regression for #1953: an older Unicode exact match must survive filtering and
// rank ahead of newer prefixes, even when there are more prefixes than the limit.
func TestTaskRepo_SearchByTitle_Unicode(t *testing.T) {
	for _, tt := range []struct {
		name, exact, query, prefix string
	}{
		{"accented", "Écrire le rapport", "écrire le rapport", "écrire le rapport annuel"},
		{"Cyrillic", "План", "план", "план работы"},
		{"fold expansion", "Straße", "STRASSE", "strasse plan"},
	} {
		for _, prefixCount := range []int{0, 1, 12} {
			t.Run(fmt.Sprintf("%s/%d prefixes", tt.name, prefixCount), func(t *testing.T) {
				db := testutil.NewTestDB(t)
				repo := NewTaskRepo(db, nil)
				ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
				foreign := &models.Project{Name: "Other project"}
				if err := NewProjectRepo(db).Create(ctx, foreign); err != nil {
					t.Fatal(err)
				}
				create := func(title, project string, category models.TaskCategory, day int) models.Task {
					t.Helper()
					task := models.Task{Title: title, ProjectID: project, Category: category, Status: models.StatusPending, Prompt: "test"}
					if err := repo.Create(ctx, &task); err != nil {
						t.Fatal(err)
					}
					if _, err := db.ExecContext(ctx, "UPDATE tasks SET updated_at = ? WHERE id = ?",
						fmt.Sprintf("2025-01-%02d 12:00:00", day), task.ID); err != nil {
						t.Fatal(err)
					}
					return task
				}
				exact := create(tt.exact, "default", models.CategoryBacklog, 1)
				want := []string{exact.ID}
				var prefixes []string
				for i := 0; i < prefixCount; i++ {
					title := tt.prefix
					if i > 0 {
						title += fmt.Sprintf(" %d", i)
					}
					prefix := create(title, "default", models.CategoryBacklog, i+2)
					prefixes = append(prefixes, prefix.ID)
				}
				slices.Reverse(prefixes)
				want = append(want, prefixes...)
				if prefixCount > 0 {
					// A newer contains match still ranks below every prefix.
					contains := create("Review "+tt.exact, "default", models.CategoryBacklog, 20)
					want = append(want, contains.ID)
				}
				want = want[:min(10, len(want))]
				create(tt.exact, foreign.ID, models.CategoryBacklog, 21)
				create(tt.query+" chat", "default", models.CategoryChat, 22)
				create(tt.query+" page chat", "default", models.CategoryPageChat, 23)
				for _, query := range []string{tt.exact, tt.query} {
					results, err := repo.SearchByTitle(ctx, "default", query)
					if err != nil {
						t.Fatal(err)
					}
					var got []string
					for _, task := range results {
						got = append(got, task.ID)
					}
					if !slices.Equal(got, want) {
						t.Fatalf("SearchByTitle(%q) IDs = %v, want %v", query, got, want)
					}
					if results[0].Title != tt.exact {
						t.Errorf("display title = %q, want %q", results[0].Title, tt.exact)
					}
				}
			})
		}
	}
}
