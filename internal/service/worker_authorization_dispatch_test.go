package service

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestWorkerRejectsMissingIdentityBeforeClaimOrHooks(t *testing.T) {
	env := teststores.New(t)
	ctx := t.Context()
	task := models.Task{ProjectID: "default", Title: "No initiating user", Category: models.CategoryActive, Status: models.StatusPending, Priority: 2}
	require.NoError(t, env.Tasks.Create(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), &task))
	worker := NewWorkerService(nil, 1, env.Projects)
	worker.SetTaskRepo(env.Tasks)
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, env.ProjectAccess, false)
	var reachedClaim atomic.Bool
	worker.beforeOrdinaryTaskClaim = func(models.Task) { reachedClaim.Store(true) }
	worker.Start(ctx)
	defer worker.Stop()
	worker.Submit(task)
	require.Eventually(t, func() bool {
		worker.mu.Lock()
		defer worker.mu.Unlock()
		return !worker.pending[task.ID]
	}, 3*time.Second, 10*time.Millisecond)
	require.False(t, reachedClaim.Load(), "unidentified task reached the execution claim")
	saved, err := env.Tasks.GetByID(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), task.ID)
	require.NoError(t, err)
	require.Equal(t, models.StatusPending, saved.Status)
}

func TestWorkerRevokedBeforeOrdinaryClaim(t *testing.T) {
	env := teststores.New(t)
	ctx := t.Context()
	org := NewOrganizationService(env.Organizations, "secret")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "pending-worker", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
	task := models.Task{ProjectID: "default", Title: "Pending worker", Category: models.CategoryActive, Status: models.StatusPending}
	require.NoError(t, env.Tasks.Create(models.WithPrincipal(ctx, user.Principal), &task))
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "viewer"))
	worker := NewWorkerService(nil, 1, env.Projects)
	worker.SetTaskRepo(env.Tasks)
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, env.ProjectAccess, false)
	worker.Start(ctx)
	defer worker.Stop()
	worker.Submit(task)
	require.Eventually(t, func() bool {
		stored, err := env.Tasks.GetByID(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), task.ID)
		return err == nil && stored != nil && stored.Status == models.StatusCancelled && stored.Category == models.CategoryBacklog
	}, 3*time.Second, 10*time.Millisecond)
	count, err := env.Executions.CountByTask(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), task.ID)
	require.NoError(t, err)
	require.Zero(t, count)
}
