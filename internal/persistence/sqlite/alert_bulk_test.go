package sqlite

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestAlertRepo_BulkSelection(t *testing.T) {
	for _, operation := range []string{"read", "delete"} {
		for _, selection := range []string{"valid", "empty", "missing", "foreign", "duplicate", "view_only", "all_projects_valid"} {
			t.Run(operation+"/"+selection, func(t *testing.T) {
				db := testutil.NewTestDB(t)
				ctx := persistence.WithServerMaintenance(t.Context())
				repo := NewAlertRepo(db)
				projects := NewProjectRepo(db)
				access := NewProjectAccessRepo(db)
				_, err := db.Exec(`INSERT INTO users(id,username) VALUES('reader','reader'); INSERT INTO org_memberships VALUES('default','reader','member')`)
				require.NoError(t, err)
				reader := models.WithPrincipal(ctx, models.Principal{UserID: "reader"})
				createProject := func(name, role string) string {
					p := &models.Project{Name: name}
					require.NoError(t, projects.Create(defaultProjectFixtureContext(ctx), p))
					policy, err := access.Get(ctx, p.ID)
					require.NoError(t, err)
					policy.Visibility = "private"
					require.NoError(t, access.Update(ctx, models.BootstrapUserID, *policy))
					require.NoError(t, access.SetMember(ctx, models.BootstrapUserID, p.ID, "reader", role))
					return p.ID
				}
				own := createProject("Own", "editor")
				other := createProject("Other", "editor")
				viewOnly := createProject("View only", "viewer")
				var before []*models.Alert
				for i, projectID := range []string{own, own, own, other, viewOnly} {
					a := &models.Alert{ProjectID: projectID, Title: "Alert", Type: models.AlertTaskFailed, Severity: models.SeverityError}
					require.NoError(t, repo.Create(ctx, a))
					if i == 2 {
						require.NoError(t, repo.MarkRead(ctx, projectID, a.ID))
					}
					snapshot, err := repo.GetByIDForProject(ctx, projectID, a.ID)
					require.NoError(t, err)
					before = append(before, snapshot)
				}
				projectID := own
				ids := []string{before[0].ID, before[1].ID}
				switch selection {
				case "empty":
					ids = nil
				case "missing":
					ids[1] = "missing-alert"
				case "foreign":
					ids[1] = before[3].ID
				case "duplicate":
					ids[1] = ids[0]
				case "view_only":
					projectID = models.AllProjectsID
					ids[1] = before[4].ID
				case "all_projects_valid":
					projectID = models.AllProjectsID
					ids[1] = before[3].ID
				}
				var mutate func(context.Context, string, []string) error = repo.MarkReadBulk
				if operation == "delete" {
					mutate = repo.DeleteBulk
				}
				err = mutate(reader, projectID, ids)
				success := selection == "valid" || selection == "all_projects_valid" || (operation == "read" && selection == "view_only")
				if success {
					require.NoError(t, err)
				} else if selection == "empty" {
					require.EqualError(t, err, "at least one alert is required")
				} else {
					require.ErrorIs(t, err, persistence.ErrAlertNotFound)
				}
				for _, original := range before {
					got, err := repo.GetByIDForProject(ctx, original.ProjectID, original.ID)
					selected := success && (original.ID == ids[0] || original.ID == ids[1])
					if selected && operation == "delete" {
						require.ErrorIs(t, err, persistence.ErrAlertNotFound)
						continue
					}
					require.NoError(t, err)
					if selected {
						personal, err := repo.GetByIDForProject(reader, original.ProjectID, original.ID)
						require.NoError(t, err)
						require.True(t, personal.IsRead)
					}
					require.Equal(t, original, got)
				}
			})
		}
	}
}
