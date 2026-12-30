package service

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestSchedulerTaskRetention(t *testing.T) {
	env := teststores.New(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	create := func(title string) string {
		t.Helper()
		task := &models.Task{ProjectID: "default", Title: title, Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: title}
		require.NoError(t, env.Tasks.Create(ctx, task))
		return task.ID
	}
	read := func(id string) *models.Task {
		t.Helper()
		task, err := env.Tasks.GetByID(ctx, id)
		require.NoError(t, err)
		return task
	}
	completed := create("Completed")
	// GitHub reports both draft and ready-for-review PRs as open.
	require.NoError(t, env.TaskPullRequests.Upsert(ctx, &models.TaskPullRequest{
		TaskID: completed, PRNumber: 42, PRURL: "https://github.com/example/repo/pull/42", PRState: "open",
	}))
	pinned := create("Pinned")
	require.NoError(t, env.Tasks.SetTaskPinned(ctx, "default", pinned, true))
	trash := create("Expired")
	changed, err := env.Tasks.SetTaskVisibility(ctx, "default", trash, "trash")
	require.NoError(t, err)
	require.True(t, changed)
	now := time.Now().UTC()
	scheduler := NewSchedulerService(env.Schedules, env.Tasks, nil)
	scheduler.SetTaskService(NewTaskService(env.Tasks, nil, nil))
	check := func(after time.Duration) {
		scheduler.now = func() time.Time { return now.Add(after) }
		scheduler.checkTaskRetention(context.Background())
	}
	check(7*24*time.Hour - time.Minute)
	require.False(t, read(completed).Hidden())
	// The initial pass must run at startup, before the first hourly tick.
	scheduler.now = func() time.Time { return now.Add(7*24*time.Hour + time.Minute) }
	func() {
		scheduler.Start(context.Background())
		defer scheduler.Stop()
		require.Eventually(t, func() bool {
			task, err := env.Tasks.GetByID(ctx, completed)
			return err == nil && task != nil && task.ArchivedAt != nil
		}, 5*time.Second, 10*time.Millisecond)
	}()
	pr, err := env.TaskPullRequests.GetByTaskID(ctx, completed)
	require.NoError(t, err)
	require.NotNil(t, pr)
	require.Equal(t, "open", pr.PRState)
	check(14*24*time.Hour - time.Minute)
	require.NotNil(t, read(trash).TrashedAt)
	check(14*24*time.Hour + time.Minute)
	require.Nil(t, read(trash))
	require.NotNil(t, read(completed).ArchivedAt)
	require.False(t, read(pinned).Hidden())
}

type retentionScanStore struct {
	persistence.TaskStore
	scans  int
	cancel context.CancelFunc
}

func (s *retentionScanStore) ListAutoArchiveCandidates(ctx context.Context, cutoff time.Time) ([]models.Task, error) {
	s.scans++
	if s.scans == 2 {
		s.cancel()
	}
	return nil, nil
}

func (s *retentionScanStore) ListExpiredTrash(ctx context.Context, cutoff time.Time) ([]models.Task, error) {
	return nil, nil
}

func TestTaskRetentionLoopRepeatsAndStops(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	store := &retentionScanStore{cancel: cancel}
	scheduler := NewSchedulerService(nil, store, nil)
	scheduler.SetTaskService(NewTaskService(store, nil, nil))
	scheduler.runTaskRetention(ctx, time.Millisecond)
	require.Equal(t, 2, store.scans)
}

func TestAutoArchiveChecksRetainedWorktree(t *testing.T) {
	ctx := context.Background()
	dir := createTestGitRepo(t)
	task := &models.Task{WorktreePath: dir, WorktreeBranch: "retained", MergeTargetBranch: GetDefaultBranch(dir), MergeStatus: models.MergeStatusMerged}
	cmd := exec.Command("git", "checkout", "-b", task.WorktreeBranch)
	cmd.Dir = dir
	require.NoError(t, cmd.Run())
	require.True(t, readyForAutoArchive(ctx, task))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "new.txt"), []byte("additional work"), 0600))
	require.False(t, readyForAutoArchive(ctx, task))
	require.NoError(t, CommitWorktreeChanges(dir, "additional commit"))
	require.False(t, readyForAutoArchive(ctx, task))
}
