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
	// An Editor can run the first two tasks. Missing sender provenance on the
	// last task must prevent the whole batch from being activated.
	for _, task := range []models.Task{
		{Title: "Ordinary", GitAutoAction: models.GitOff},
		{Title: "Merge", GitAutoAction: models.GitMerge},
		{Title: "Unverified sender", CreatedVia: models.TaskOriginTelegram},
	} {
		task.ProjectID, task.Prompt = "default", "review"
		task.Category, task.Status = models.CategoryBacklog, models.StatusPending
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
	id := moves[2].ID
	t.Run("direct Run leaves restricted tasks unchanged", func(t *testing.T) {
		before, err := env.Tasks.GetByID(owner, id)
		require.NoError(t, err)
		require.ErrorIs(t, tasks.RunTask(actor, id), authz.ErrDenied)
		after, err := env.Tasks.GetByID(owner, id)
		require.NoError(t, err)
		require.Equal(t, before, after)
		require.Zero(t, worker.QueueSize())
	})
	t.Run("direct Run rechecks access after follow-up lookup", func(t *testing.T) {
		task := models.Task{ProjectID: "default", Title: "Access changed", Prompt: "review", Category: models.CategoryCompleted, Status: models.StatusCompleted}
		require.NoError(t, env.Tasks.Create(owner, &task))
		runner := NewTaskService(env.Tasks, nil, worker)
		runner.SetQueuedTaskThreadFollowupHook(func(context.Context, string) (bool, error) {
			return false, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "viewer")
		})
		require.ErrorIs(t, runner.RunTask(actor, task.ID), authz.ErrDenied)
		got, err := env.Tasks.GetByID(owner, task.ID)
		require.NoError(t, err)
		require.Equal(t, models.CategoryCompleted, got.Category)
		require.Equal(t, models.StatusCompleted, got.Status)
		require.Zero(t, worker.QueueSize())
	})
	id = moves[1].ID
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "viewer"))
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
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, "default", user.UserID, "editor"))
	require.NoError(t, tasks.MoveTasksToActiveLane(actor, "default", moves[:1], models.StatusPending))
	hidden, err := env.Tasks.GetByID(owner, id)
	require.NoError(t, err)
	require.NotNil(t, hidden)
	require.NoError(t, tasks.QueueTaskFromDetails(actor, hidden))
	require.Equal(t, 2, worker.QueueSize())
}
