package service

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestActiveLaneChecksEntireSelectionBeforeActivation(t *testing.T) {
	env := teststores.New(t)
	ctx := t.Context()
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	org := NewOrganizationService(env.Organizations, "secret")
	invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
	require.NoError(t, err)
	user, err := org.Accept(ctx, invite, "lane-editor", "long-password-value", "")
	require.NoError(t, err)
	actor := models.WithPrincipal(ctx, user.Principal)
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
	worker := NewWorkerService(nil, 1, env.Projects)
	worker.SetAdmissionGate(func() bool { return false })
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, env.ProjectAccess, false)
	tasks := NewTaskService(env.Tasks, nil, worker)
	var moves []persistence.ActiveLaneTaskMove
	for _, action := range []string{models.GitOff, models.GitMerge} {
		task := models.Task{ProjectID: "default", Title: action, Prompt: "review", Category: models.CategoryBacklog, Status: models.StatusPending, GitAutoAction: action}
		require.NoError(t, env.Tasks.Create(owner, &task))
		moves = append(moves, persistence.ActiveLaneTaskMove{ID: task.ID, ExpectedStatus: task.Status, ExpectedCategory: task.Category})
	}
	for _, status := range []models.TaskStatus{models.StatusPending, models.StatusRunning} {
		require.ErrorIs(t, tasks.MoveTasksToActiveLane(actor, "default", moves, status), authz.ErrDenied)
		require.Zero(t, worker.QueueSize())
		for _, move := range moves {
			got, err := env.Tasks.GetByID(owner, move.ID)
			require.NoError(t, err)
			require.Equal(t, models.CategoryBacklog, got.Category)
			require.Equal(t, models.StatusPending, got.Status)
		}
	}
	id := moves[1].ID
	t.Run("direct Run leaves restricted tasks unchanged", func(t *testing.T) {
		before, err := env.Tasks.GetByID(owner, id)
		require.NoError(t, err)
		require.ErrorIs(t, tasks.RunTask(actor, id), authz.ErrDenied)
		after, err := env.Tasks.GetByID(owner, id)
		require.NoError(t, err)
		require.Equal(t, before, after)
		require.Zero(t, worker.QueueSize())
	})
	t.Run("direct Run rechecks settings after follow-up lookup", func(t *testing.T) {
		task := models.Task{ProjectID: "default", Title: "Settings changed", Prompt: "review", Category: models.CategoryCompleted, Status: models.StatusCompleted}
		require.NoError(t, env.Tasks.Create(owner, &task))
		runner := NewTaskService(env.Tasks, nil, worker)
		runner.SetQueuedTaskThreadFollowupHook(func(_ context.Context, id string) (bool, error) {
			return false, env.Tasks.UpdateAutoMerge(owner, id, true, "main")
		})
		require.ErrorIs(t, runner.RunTask(actor, task.ID), authz.ErrDenied)
		got, err := env.Tasks.GetByID(owner, task.ID)
		require.NoError(t, err)
		require.Equal(t, models.CategoryCompleted, got.Category)
		require.Equal(t, models.StatusCompleted, got.Status)
		require.Zero(t, worker.QueueSize())
	})
	for _, action := range []string{"archive", "trash"} {
		changed, err := env.Tasks.SetTaskVisibility(owner, "default", id, action)
		require.NoError(t, err)
		require.True(t, changed)
		before, err := env.Tasks.GetByID(owner, id)
		require.NoError(t, err)
		require.ErrorIs(t, tasks.QueueTaskFromDetails(actor, before), authz.ErrDenied)
		after, err := env.Tasks.GetByID(owner, id)
		require.NoError(t, err)
		require.Equal(t, before, after)
	}
	require.NoError(t, tasks.MoveTasksToActiveLane(actor, "default", moves[:1], models.StatusPending))
	hidden, err := env.Tasks.GetByID(owner, id)
	require.NoError(t, err)
	require.NotNil(t, hidden)
	require.NoError(t, tasks.QueueTaskFromDetails(owner, hidden))
	require.Equal(t, 2, worker.QueueSize())
}
