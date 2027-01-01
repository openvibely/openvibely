package sqlite_test

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestAutomationChainedTaskVisibility(t *testing.T) {
	for _, tc := range []struct {
		name    string
		actions []string
		paused  bool
	}{
		{"archive", []string{"archive"}, false},
		{"trash", []string{"trash"}, false},
		{"trash from archive", []string{"archive", "trash"}, false},
		{"paused", []string{"trash"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			stores := sqlite.NewStores(db, nil)
			f := seedTaskDiscoveryAutomationChainFixture(t, db, "visibility-")
			for _, action := range tc.actions {
				changed, err := stores.Tasks.SetTaskVisibility(ctx, "default", f.child.ID, action)
				require.NoError(t, err)
				require.True(t, changed)
			}
			if tc.paused {
				require.NoError(t, stores.Automations.SetAutomationLifecycle(ctx, "default", f.automationID, models.AutomationPaused))
			}
			child, err := stores.Tasks.GetByID(ctx, f.child.ID)
			require.NoError(t, err)
			_, _, admitted, err := stores.Tasks.ActivateAutomationChainedTask(ctx, f.parent, child, f.event)
			require.NoError(t, err)
			require.Equal(t, !tc.paused, admitted)
			saved, err := stores.Tasks.GetByID(ctx, child.ID)
			require.NoError(t, err)
			require.Equal(t, tc.paused, saved.Hidden())
			require.Equal(t, tc.paused, child.Hidden())
			confirmed, err := stores.Tasks.ConfirmAutomationChainedTaskAdmission(ctx, child.ProjectID, f.event.Binding, child.ID)
			require.NoError(t, err)
			require.Equal(t, !tc.paused, confirmed)
			if tc.paused {
				return
			}
			require.Equal(t, models.CategoryActive, saved.Category)
			require.Equal(t, models.StatusPending, saved.Status)
			claimed, err := stores.Tasks.ClaimTask(ctx, child.ID)
			require.NoError(t, err)
			require.True(t, claimed)
		})
	}
}
