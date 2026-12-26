package handler

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

// The owning server's remote profile lookup must accept an enabled task with
// no agent handoff, as the local profile handler does.
func TestRemoteComputerChromeProfilesWithoutHandoff(t *testing.T) {
	if runtime.GOOS != "darwin" && runtime.GOOS != "linux" {
		t.Skip("Chrome import requires local macOS or Linux")
	}
	// Never enumerate the developer's real browser profiles.
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CHROME_USER_DATA_DIR", "")
	t.Setenv("CHROME_CONFIG_HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	profileRoot := filepath.Join(home, "Library/Application Support/Google/Chrome")
	if runtime.GOOS == "linux" {
		profileRoot = filepath.Join(home, ".config/google-chrome")
	}
	require.NoError(t, os.MkdirAll(filepath.Join(profileRoot, "Default"), 0700))
	db := teststores.New(t)
	project := &models.Project{Name: "Remote manual import"}
	require.NoError(t, db.Projects.Create(targetOwnerContext(t), project))
	require.NoError(t, db.Projects.Computers().Configure(targetOwnerContext(t), project.ID, "local"))
	task := &models.Task{ProjectID: project.ID, Title: "Task", Status: models.StatusCompleted, Category: models.CategoryCompleted, Priority: 1}
	require.NoError(t, db.Tasks.Create(targetOwnerContext(t), task))
	svc := service.NewProjectComputerService(db.Projects, handlerComputerProvisioner{})
	scoped, err := svc.ForTask(targetOwnerContext(t), project.ID, task.ID)
	require.NoError(t, err)
	require.NoError(t, scoped.SetEnabled(targetOwnerContext(t), project.ID, true))
	require.NoError(t, scoped.SetTaskEnabled(targetOwnerContext(t), project.ID, true))
	h := &Handler{projectRepo: db.Projects, computerSvc: svc}

	_, err = actComputerChrome(h, targetOwnerContext(t), computerChromeArgs{ComputerArgs: ComputerArgs{ProjectID: project.ID, TaskID: task.ID}})
	require.NoError(t, err)
}
