package teststores_test

import (
	"path/filepath"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestMigratedBackendIsPrivateAndSurvivesRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.db")
	project := models.Project{Name: "Persist across restart"}
	t.Run("initialize", func(t *testing.T) {
		db := teststores.NewMigratedBackend(t, path, nil)
		require.NoError(t, db.Stores().Projects.Create(t.Context(), &project))
	})
	reopened := teststores.OpenBackend(t, path, nil)
	got, err := reopened.Stores().Projects.GetByID(t.Context(), project.ID)
	require.NoError(t, err)
	require.Equal(t, project.Name, got.Name)
	other := teststores.NewMigratedBackend(t, filepath.Join(t.TempDir(), "other.db"), nil)
	missing, err := other.Stores().Projects.GetByID(t.Context(), project.ID)
	require.NoError(t, err)
	require.Nil(t, missing)
}
