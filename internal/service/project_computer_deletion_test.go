package service

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestComputerUnusedProjectDeletionWithoutDocker(t *testing.T) {
	for _, attempted := range []bool{false, true} {
		t.Run(map[bool]string{false: "never started", true: "Docker unavailable at first start"}[attempted], func(t *testing.T) {
			db := teststores.New(t)
			project := &models.Project{Name: "Unused computer"}
			require.NoError(t, db.Projects.Create(testOrgContext(t), project))
			calls := 0
			provisioner := &LocalComputerProvisioner{run: func(context.Context, io.Reader, ...string) ([]byte, error) {
				calls++
				return nil, errors.New("Docker unavailable")
			}}
			computer := NewProjectComputerService(db.Projects, provisioner)
			task := &models.Task{ProjectID: project.ID, Title: "Ordinary task", Category: models.CategoryCompleted, Status: models.StatusCompleted, Priority: 1}
			require.NoError(t, db.Tasks.Create(testOrgContext(t), task))
			require.Nil(t, computer.RuntimeTools(testOrgContext(t), project.ID, task.ID))
			if attempted {
				require.Error(t, computer.Start(testOrgContext(t), project.ID))
			}
			state, err := computer.Get(testOrgContext(t), project.ID)
			require.NoError(t, err)
			require.False(t, state.CleanupRequired)
			calls = 0
			projects := NewProjectService(db.Projects)
			projects.SetProjectComputerService(computer)
			projects.SetTaskService(NewTaskService(db.Tasks, nil, nil))
			require.NoError(t, projects.Delete(testOrgContext(t), project.ID))
			require.Zero(t, calls, "deletion must not contact Docker")
			found, err := db.Projects.GetByID(testOrgContext(t), project.ID)
			require.NoError(t, err)
			require.Nil(t, found)
		})
	}
}

func TestComputerProvisionedProjectDeletionRetainsRecordsWhenDockerUnavailable(t *testing.T) {
	db := teststores.New(t)
	project := &models.Project{Name: "Provisioned computer"}
	require.NoError(t, db.Projects.Create(testOrgContext(t), project))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{}`) }))
	defer server.Close()
	computer := NewProjectComputerService(db.Projects, &fakeComputerProvisioner{connection: ComputerConnection{Endpoint: server.URL}})
	if err := computer.SetEnabled(testOrgContext(t), project.ID, true); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, computer.Start(testOrgContext(t), project.ID))
	state, err := computer.Get(testOrgContext(t), project.ID)
	require.NoError(t, err)
	require.True(t, state.CleanupRequired)
	// Recreate the service to verify cleanup intent survives application restart.
	calls := 0
	computer = NewProjectComputerService(db.Projects, &LocalComputerProvisioner{run: func(context.Context, io.Reader, ...string) ([]byte, error) {
		calls++
		return nil, errors.New("Docker unavailable")
	}})
	projects := NewProjectService(db.Projects)
	projects.SetProjectComputerService(computer)
	projects.SetTaskService(NewTaskService(db.Tasks, nil, nil))
	require.ErrorContains(t, projects.Delete(testOrgContext(t), project.ID), "start Docker and retry")
	require.Positive(t, calls)
	found, err := db.Projects.GetByID(testOrgContext(t), project.ID)
	require.NoError(t, err)
	require.NotNil(t, found)
	state, err = computer.Get(testOrgContext(t), project.ID)
	require.NoError(t, err)
	require.True(t, state.CleanupRequired)
}

type partialComputerProvisioner struct{ fakeComputerProvisioner }

func (p *partialComputerProvisioner) Start(context.Context, string) (ComputerConnection, error) {
	return ComputerConnection{}, errors.New("failed after creating resources")
}

func TestComputerFailedProvisioningPreservesCleanupIntent(t *testing.T) {
	db := teststores.New(t)
	project := &models.Project{Name: "Partial computer"}
	require.NoError(t, db.Projects.Create(testOrgContext(t), project))
	computer := NewProjectComputerService(db.Projects, &partialComputerProvisioner{})
	require.NoError(t, computer.SetEnabled(testOrgContext(t), project.ID, true))
	require.Error(t, computer.Start(testOrgContext(t), project.ID))
	state, err := computer.Get(testOrgContext(t), project.ID)
	require.NoError(t, err)
	require.True(t, state.CleanupRequired)
}

func TestComputerStartWaitsForProjectDeletion(t *testing.T) {
	for _, failDelete := range []bool{false, true} {
		t.Run(map[bool]string{false: "deleted", true: "deletion rolled back"}[failDelete], func(t *testing.T) {
			db := teststores.New(t)
			project := &models.Project{Name: "Concurrent deletion"}
			require.NoError(t, db.Projects.Create(testOrgContext(t), project))
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `{}`) }))
			defer server.Close()
			computer := NewProjectComputerService(db.Projects, &fakeComputerProvisioner{connection: ComputerConnection{Endpoint: server.URL}})
			require.NoError(t, db.Projects.Computers().Configure(testOrgContext(t), project.ID, "local"))
			if err := db.Projects.Computers().SetEnabled(testOrgContext(t), project.ID, true); err != nil {
				t.Fatal(err)
			}
			projects := NewProjectService(db.Projects)
			projects.SetProjectComputerService(computer)
			projects.SetTaskService(NewTaskService(db.Tasks, nil, nil))
			deleting := make(chan struct{})
			finishDelete := make(chan struct{})
			projects.beforeRelationalDeleteForTest = func() {
				close(deleting)
				<-finishDelete
				if failDelete {
					// Change the deletion manifest, forcing its transaction to abort.
					task := &models.Task{ProjectID: project.ID, Title: "New task", Status: models.StatusCompleted, Category: models.CategoryCompleted, Priority: 1}
					require.NoError(t, db.Tasks.Create(testOrgContext(t), task))
				}
			}
			deleteDone := make(chan error, 1)
			go func() { deleteDone <- projects.Delete(testOrgContext(t), project.ID) }()
			<-deleting
			// Deletion must own the SAME lock used by all scoped computer services.
			lock := computer.lifecycle(project.ID)
			if lock.TryLock() {
				lock.Unlock()
				close(finishDelete)
				t.Fatal("deletion did not hold lifecycle lock")
			}
			startDone := make(chan error, 1)
			go func() { startDone <- computer.Start(testOrgContext(t), project.ID) }()
			close(finishDelete)
			deleteErr := <-deleteDone
			startErr := <-startDone
			if failDelete {
				require.Error(t, deleteErr)
				require.NoError(t, startErr)
			} else {
				require.NoError(t, deleteErr)
				require.Error(t, startErr)
			}
		})
	}
}

func TestComputerCleanupFailurePreservesProjectForRetry(t *testing.T) {
	db := teststores.New(t)
	project := &models.Project{Name: "Retry cleanup"}
	require.NoError(t, db.Projects.Create(testOrgContext(t), project))
	attempts := 0
	p := &removingComputerProvisioner{removed: func(context.Context, string) error {
		attempts++
		if attempts == 1 {
			return errors.New("volume is in use")
		}
		return nil
	}}
	computer := NewProjectComputerService(db.Projects, p)
	require.NoError(t, db.Projects.Computers().Configure(testOrgContext(t), project.ID, "local"))
	if err := db.Projects.Computers().SetEnabled(testOrgContext(t), project.ID, true); err != nil {
		t.Fatal(err)
	}
	require.NoError(t, db.Projects.Computers().MarkCleanupRequired(testOrgContext(t), project.ID))
	projects := NewProjectService(db.Projects)
	projects.SetProjectComputerService(computer)
	require.ErrorContains(t, projects.Delete(testOrgContext(t), project.ID), "retry project deletion")
	found, err := db.Projects.GetByID(testOrgContext(t), project.ID)
	require.NoError(t, err)
	require.NotNil(t, found)
	state, err := computer.Get(testOrgContext(t), project.ID)
	require.NoError(t, err)
	require.True(t, state.CleanupRequired)
	require.NoError(t, projects.Delete(testOrgContext(t), project.ID))
	found, err = db.Projects.GetByID(testOrgContext(t), project.ID)
	require.NoError(t, err)
	require.Nil(t, found)
	require.Equal(t, 2, attempts)
}

func TestComputerVolumeRemovalRetriesWithoutContainer(t *testing.T) {
	name := computerContainerName("project")
	container, volume := true, true
	attempts := 0
	p := &LocalComputerProvisioner{run: func(ctx context.Context, in io.Reader, args ...string) ([]byte, error) {
		switch args[0] {
		case "container":
			if container {
				return []byte(name), nil
			}
		case "inspect":
			return []byte(fmt.Sprintf(`[{"Config":{"Labels":{"openvibely.project":"project"}},"State":{"Running":false},"Mounts":[{"Name":%q,"Destination":"/home/ubuntu","Type":"volume"}]}]`, name+"-home")), nil
		case "rm":
			container = false
		case "volume":
			if args[1] == "ls" && volume {
				return []byte(name + "-home"), nil
			}
			if args[1] == "rm" {
				require.Equal(t, name+"-home", args[2])
				attempts++
				if attempts == 1 {
					return nil, errors.New("volume removal failed")
				}
				volume = false
			}
		}
		return nil, nil
	}}
	require.Error(t, p.RemoveProject(t.Context(), "project"))
	require.False(t, container)
	require.True(t, volume)
	require.NoError(t, p.RemoveProject(t.Context(), "project"))
	require.False(t, volume)
	require.NoError(t, p.RemoveProject(t.Context(), "project"))
	require.Equal(t, 2, attempts)
}

func TestComputerCleanupAllowsUnrelatedDatabaseWrites(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprint(fail), func(t *testing.T) {
			db := teststores.New(t)
			project := &models.Project{Name: "Deleting computer"}
			require.NoError(t, db.Projects.Create(testOrgContext(t), project))
			entered, release := make(chan struct{}), make(chan struct{})
			p := &removingComputerProvisioner{removed: func(ctx context.Context, id string) error {
				close(entered)
				select {
				case <-release:
				case <-ctx.Done():
					return ctx.Err()
				}
				if fail {
					return errors.New("volume removal failed")
				}
				return nil
			}}
			computer := NewProjectComputerService(db.Projects, p)
			require.NoError(t, db.Projects.Computers().Configure(testOrgContext(t), project.ID, "local"))
			if err := db.Projects.Computers().SetEnabled(testOrgContext(t), project.ID, true); err != nil {
				t.Fatal(err)
			}
			require.NoError(t, db.Projects.Computers().MarkCleanupRequired(testOrgContext(t), project.ID))
			projects := NewProjectService(db.Projects)
			projects.SetProjectComputerService(computer)
			done := make(chan error, 1)
			go func() { done <- projects.Delete(testOrgContext(t), project.ID) }()
			<-entered
			// Bound the write so a regression releases the blocked deletion cleanly.
			ctx, cancel := context.WithTimeout(testOrgContext(t), time.Second)
			writeErr := db.Projects.Create(ctx, &models.Project{Name: "Unrelated project"})
			cancel()
			gate := computer.lifecycle(project.ID)
			locked := !gate.TryLock()
			if !locked {
				gate.Unlock()
			}
			close(release)
			deleteErr := <-done
			require.NoError(t, writeErr, "Docker cleanup must not hold the database transaction")
			require.True(t, locked, "cleanup must retain the computer lifecycle lock")
			found, err := db.Projects.GetByID(testOrgContext(t), project.ID)
			require.NoError(t, err)
			if fail {
				require.ErrorContains(t, deleteErr, "retry project deletion")
				require.NotNil(t, found)
			} else {
				require.NoError(t, deleteErr)
				require.Nil(t, found)
			}
		})
	}
}
