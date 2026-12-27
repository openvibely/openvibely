package sqlite

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestInsightsResultWritesRecheckActorAndAuditAtomically(t *testing.T) {
	cases := []struct {
		table, action string
		write         func(context.Context, *InsightsRepo) error
	}{
		{"insights", "insight.created", func(ctx context.Context, r *InsightsRepo) error {
			return r.CreateInsight(ctx, &models.Insight{ProjectID: "default", Type: models.InsightBugPattern, Severity: models.InsightSeverityHigh, Status: models.InsightStatusNew, Title: "private generated text"})
		}},
		{"insight_reports", "insight.report_created", func(ctx context.Context, r *InsightsRepo) error {
			return r.CreateReport(ctx, &models.InsightReport{ProjectID: "default", ReportDate: "2026-10-30", Summary: "private generated text"})
		}},
	}
	for _, tc := range cases {
		t.Run(tc.table, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			repo := NewInsightsRepo(db)
			_, err := db.Exec(`INSERT INTO users(id,username) VALUES('analyst','analyst'); INSERT INTO org_memberships VALUES('default','analyst','member'); INSERT INTO project_members VALUES('default','analyst','editor')`)
			require.NoError(t, err)
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: "analyst", Role: "owner"})
			// Simulate access revoked while model work was in flight; stale claims must not grant access.
			_, err = db.Exec(`DELETE FROM org_memberships WHERE user_id='analyst'`)
			require.NoError(t, err)
			require.ErrorIs(t, tc.write(ctx, repo), persistence.ErrProjectDenied)
			count := func() int {
				var n int
				require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM `+tc.table).Scan(&n))
				return n
			}
			require.Zero(t, count())
			_, err = db.Exec(`INSERT INTO org_memberships VALUES('default','analyst','member')`)
			require.NoError(t, err)
			_, err = db.Exec(`UPDATE project_members SET role='viewer' WHERE project_id='default' AND user_id='analyst'`)
			require.NoError(t, err)
			require.ErrorIs(t, tc.write(ctx, repo), persistence.ErrProjectDenied)
			require.Zero(t, count(), "downgraded editor cannot save a model result")
			_, err = db.Exec(`UPDATE project_members SET role='editor' WHERE project_id='default' AND user_id='analyst'`)
			require.NoError(t, err)
			_, err = db.Exec(`CREATE TRIGGER fail_result_audit BEFORE INSERT ON project_audit_events BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
			require.NoError(t, err)
			require.ErrorContains(t, tc.write(ctx, repo), "audit unavailable")
			require.Zero(t, count(), "audit failure must roll back the generated result")
			_, err = db.Exec(`DROP TRIGGER fail_result_audit`)
			require.NoError(t, err)
			require.NoError(t, tc.write(ctx, repo))
			require.Equal(t, 1, count())
			var actor, details, target string
			require.NoError(t, db.QueryRow(`SELECT actor_user_id,details,target_id FROM project_audit_events WHERE action=?`, tc.action).Scan(&actor, &details, &target))
			require.Equal(t, "analyst", actor)
			require.Equal(t, `{}`, details)
			require.NotEmpty(t, target)
		})
	}
}

func TestInsightsMutationsRecheckAccessAndRollbackAuditFailure(t *testing.T) {
	for _, operation := range []string{"status", "delete"} {
		t.Run(operation, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			repo := NewInsightsRepo(db)
			ctx := persistence.WithServerMaintenance(t.Context())
			insight := &models.Insight{ProjectID: "default", Type: models.InsightBugPattern, Severity: models.InsightSeverityHigh, Status: models.InsightStatusNew, Title: "original"}
			require.NoError(t, repo.CreateInsight(ctx, insight))
			_, err := db.Exec(`INSERT INTO users(id,username) VALUES('editor','editor'); INSERT INTO org_memberships VALUES('default','editor','member'); INSERT INTO project_members VALUES('default','editor','editor')`)
			require.NoError(t, err)
			actor := models.WithPrincipal(ctx, models.Principal{UserID: "editor", Role: "owner"})
			mutate := func() error {
				switch operation {
				case "status":
					return repo.UpdateStatus(actor, "default", insight.ID, models.InsightStatusResolved)
				default:
					return repo.DeleteInsight(actor, "default", insight.ID)
				}
			}
			unchanged := func() {
				got, err := repo.GetInsight(ctx, "default", insight.ID)
				require.NoError(t, err)
				require.Equal(t, insight, got)
			}
			_, err = db.Exec(`UPDATE project_members SET role='viewer' WHERE project_id='default' AND user_id='editor'`)
			require.NoError(t, err)
			require.ErrorIs(t, mutate(), persistence.ErrProjectDenied)
			unchanged()
			_, err = db.Exec(`UPDATE project_members SET role='editor' WHERE project_id='default' AND user_id='editor'; DELETE FROM org_memberships WHERE user_id='editor'`)
			require.NoError(t, err)
			require.ErrorIs(t, mutate(), persistence.ErrProjectDenied)
			unchanged()
			_, err = db.Exec(`INSERT INTO org_memberships VALUES('default','editor','member'); CREATE TRIGGER fail_mutation_audit BEFORE INSERT ON project_audit_events BEGIN SELECT RAISE(ABORT,'audit unavailable'); END`)
			require.NoError(t, err)
			require.ErrorContains(t, mutate(), "audit unavailable")
			unchanged()
			_, err = db.Exec(`DROP TRIGGER fail_mutation_audit`)
			require.NoError(t, err)
			require.NoError(t, mutate())
			var count int
			require.NoError(t, db.QueryRow(`SELECT COUNT(*) FROM project_audit_events WHERE actor_user_id='editor'`).Scan(&count))
			require.Equal(t, 1, count)
		})
	}
}

func TestInsightsCombinedReportIsolation(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewInsightsRepo(db)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	_, err := db.Exec(`INSERT INTO organizations VALUES ('second','Second');
		INSERT INTO org_memberships VALUES ('second','local-owner','owner');
		INSERT INTO users(id,username) VALUES ('report-viewer','report-viewer');
		INSERT INTO org_memberships VALUES ('default','report-viewer','member');
		INSERT INTO project_members VALUES ('default','report-viewer','viewer');
		INSERT INTO insight_reports (project_id, report_date, summary) VALUES ('__all_projects__', '2026-10-29', 'Legacy summary');`)
	require.NoError(t, err)
	other := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	viewer := models.WithPrincipal(t.Context(), models.Principal{UserID: "report-viewer"})
	original := models.InsightReport{ProjectID: models.AllProjectsID, ReportDate: "2026-10-30", Summary: "First organization"}
	require.NoError(t, repo.CreateReport(models.WithScopeProjects(owner, []string{"default"}), &original))
	otherReport := models.InsightReport{ProjectID: models.AllProjectsID, ReportDate: "2026-10-30", Summary: "Second organization"}
	require.NoError(t, repo.CreateReport(other, &otherReport))
	reports, err := repo.ListReports(owner, models.AllProjectsID, 10)
	require.NoError(t, err)
	require.Len(t, reports, 2)
	reports, err = repo.ListReports(other, models.AllProjectsID, 10)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	require.Equal(t, otherReport.ID, reports[0].ID)
	reports, err = repo.ListReports(viewer, models.AllProjectsID, 10)
	require.NoError(t, err)
	require.Len(t, reports, 1)
	require.Equal(t, original.ID, reports[0].ID)
	insight := models.Insight{
		ProjectID: models.AllProjectsID, Type: models.InsightBugPattern,
		Severity: models.InsightSeverityHigh, Status: models.InsightStatusNew, Title: "First organization's insight",
	}
	require.NoError(t, repo.CreateInsight(models.WithScopeProjects(owner, []string{"default"}), &insight))
	otherInsight := models.Insight{
		ProjectID: models.AllProjectsID, Type: insight.Type,
		Severity: insight.Severity, Status: insight.Status, Title: "Second organization's insight",
	}
	require.NoError(t, repo.CreateInsight(other, &otherInsight))
	for _, ctx := range []context.Context{other, persistence.WithMaintenanceOrg(t.Context(), "second"), t.Context()} {
		got, err := repo.GetInsight(ctx, models.AllProjectsID, insight.ID)
		require.NoError(t, err)
		require.Nil(t, got)
		exists, err := repo.ExistingInsight(ctx, models.AllProjectsID, insight.Title, insight.Type)
		require.NoError(t, err)
		require.False(t, exists)
		require.ErrorIs(t, repo.UpdateStatus(ctx, models.AllProjectsID, insight.ID, models.InsightStatusResolved), persistence.ErrInsightNotFound)
		require.ErrorIs(t, repo.DeleteInsight(ctx, models.AllProjectsID, insight.ID), persistence.ErrInsightNotFound)
	}
	visible, err := repo.ListByType(other, models.AllProjectsID, insight.Type, 10)
	require.NoError(t, err)
	require.Len(t, visible, 1)
	require.Equal(t, otherInsight.ID, visible[0].ID)
	got, err := repo.GetInsight(viewer, models.AllProjectsID, insight.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Error(t, repo.UpdateStatus(viewer, models.AllProjectsID, insight.ID, models.InsightStatusResolved))
	require.Error(t, repo.DeleteInsight(viewer, models.AllProjectsID, insight.ID))
	got, err = repo.GetInsight(owner, models.AllProjectsID, insight.ID)
	require.NoError(t, err)
	require.NotNil(t, got)
	require.Equal(t, models.InsightStatusNew, got.Status)
	require.NoError(t, repo.UpdateStatus(owner, models.AllProjectsID, insight.ID, models.InsightStatusResolved))
	_, err = db.Exec(`DELETE FROM project_members WHERE user_id='report-viewer'`)
	require.NoError(t, err)
	got, err = repo.GetInsight(viewer, models.AllProjectsID, insight.ID)
	require.NoError(t, err)
	require.Nil(t, got)
	reports, err = repo.ListReports(viewer, models.AllProjectsID, 10)
	require.NoError(t, err)
	require.Empty(t, reports)
	reports, err = repo.ListReports(t.Context(), models.AllProjectsID, 10)
	require.NoError(t, err)
	require.Empty(t, reports)
	require.ErrorIs(t, repo.CreateReport(t.Context(), &original), persistence.ErrProjectDenied)
}
