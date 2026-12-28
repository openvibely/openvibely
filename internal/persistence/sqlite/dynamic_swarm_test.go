package sqlite

import (
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestSwarmLimitUsesProjectOrganization(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES ('second','Second');
		INSERT INTO org_memberships VALUES ('second','local-owner','owner');
		INSERT INTO projects(id,name) VALUES ('p2','Second');
		UPDATE project_organizations SET org_id='second' WHERE project_id='p2'`)
	require.NoError(t, err)
	settings := NewSettingsRepo(db)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(t.Context(), "second")
	require.NoError(t, settings.Set(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID), "swarm_max_workers", "6"))
	lead := &models.Task{ProjectID: "p2", Title: "Lead", Category: models.CategoryActive, Status: models.StatusRunning}
	require.NoError(t, repo.Create(ctx, lead))
	checkLimit := func(want int) {
		t.Helper()
		task, err := repo.GetTaskForSwarmInspection(ctx, lead.ProjectID, lead.ID, "")
		require.NoError(t, err)
		require.NotNil(t, task)
		require.Equal(t, want, task.SwarmLimit)
	}
	checkLimit(4)
	require.NoError(t, settings.Set(ctx, "swarm_max_workers", "1"))
	createWorker := func(title string) error {
		return repo.Create(ctx, &models.Task{ProjectID: lead.ProjectID, Title: title, Category: models.CategoryActive, Status: models.StatusPending, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm})
	}
	require.NoError(t, createWorker("First"))
	checkLimit(1)
	_, err = reserveSharedWorker(persistence.WithServerMaintenance(t.Context()), db, lead.ID, "")
	require.ErrorIs(t, err, errSwarmWorkerLimit)
	require.ErrorIs(t, createWorker("Second"), errSwarmWorkerLimit)
	require.NoError(t, settings.Set(ctx, "swarm_max_workers", "2"))
	require.NoError(t, createWorker("Second"))
	checkLimit(2)
}
