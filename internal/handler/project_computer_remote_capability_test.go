package handler

import (
	"reflect"
	"runtime"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

// nonLocalComputerProvisioner stands in for an owning server whose computer
// provider cannot import Chrome sign-ins.
type nonLocalComputerProvisioner struct{ handlerComputerProvisioner }

func (nonLocalComputerProvisioner) Provider() string { return "hosted" }

// The grants result is read through reflection so this file still compiles
// against the base commit, where the field does not exist.
func TestRemoteComputerGrantsReportOwnerChromeAvailability(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CHROME_USER_DATA_DIR", "")
	t.Setenv("CHROME_CONFIG_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	for _, tc := range []struct {
		name        string
		provisioner service.ComputerProvisioner
		provider    string
		want        bool
	}{
		{"local owner", handlerComputerProvisioner{}, "local", runtime.GOOS == "darwin" || runtime.GOOS == "linux"},
		{"unsupported provider", nonLocalComputerProvisioner{}, "hosted", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := teststores.New(t)
			project := &models.Project{Name: "Remote capability"}
			require.NoError(t, db.Projects.Create(targetOwnerContext(t), project))
			require.NoError(t, db.Projects.Computers().Configure(targetOwnerContext(t), project.ID, tc.provider))
			task := &models.Task{ProjectID: project.ID, Title: "Task", Status: models.StatusCompleted, Category: models.CategoryCompleted, Priority: 1}
			require.NoError(t, db.Tasks.Create(targetOwnerContext(t), task))
			svc := service.NewProjectComputerService(db.Projects, tc.provisioner)
			scoped, err := svc.ForTask(targetOwnerContext(t), project.ID, task.ID)
			require.NoError(t, err)
			require.NoError(t, scoped.SetEnabled(targetOwnerContext(t), project.ID, true))
			require.NoError(t, scoped.SetTaskEnabled(targetOwnerContext(t), project.ID, true))
			h := &Handler{projectRepo: db.Projects, computerSvc: svc}

			res, err := actComputerGrants(h, targetOwnerContext(t), computerGrantsArgs{ComputerArgs: ComputerArgs{ProjectID: project.ID, TaskID: task.ID}})
			require.NoError(t, err)
			field := reflect.ValueOf(res).FieldByName("ChromeAvailable")
			require.True(t, field.IsValid(), "grants result must report ChromeAvailable")
			require.Equal(t, tc.want, field.Bool())
		})
	}
}

func TestRemoteComputerChromeRejectsDisabledTask(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CHROME_USER_DATA_DIR", "")
	t.Setenv("CHROME_CONFIG_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	db := teststores.New(t)
	project := &models.Project{Name: "Remote disabled"}
	require.NoError(t, db.Projects.Create(targetOwnerContext(t), project))
	require.NoError(t, db.Projects.Computers().Configure(targetOwnerContext(t), project.ID, "local"))
	task := &models.Task{ProjectID: project.ID, Title: "Task", Status: models.StatusCompleted, Category: models.CategoryCompleted, Priority: 1}
	require.NoError(t, db.Tasks.Create(targetOwnerContext(t), task))
	svc := service.NewProjectComputerService(db.Projects, handlerComputerProvisioner{})
	scoped, err := svc.ForTask(targetOwnerContext(t), project.ID, task.ID)
	require.NoError(t, err)
	require.NoError(t, scoped.SetEnabled(targetOwnerContext(t), project.ID, true))
	require.NoError(t, scoped.SetTaskEnabled(targetOwnerContext(t), project.ID, false))
	h := &Handler{projectRepo: db.Projects, computerSvc: svc}

	_, err = actComputerChrome(h, targetOwnerContext(t), computerChromeArgs{ComputerArgs: ComputerArgs{ProjectID: project.ID, TaskID: task.ID}})
	require.Error(t, err)
	require.Contains(t, err.Error(), "No Chrome import awaiting approval")
}
