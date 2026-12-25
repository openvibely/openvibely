package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestListWithWorktreesProjectAccess(t *testing.T) {
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO organizations VALUES ('second','Second');
 INSERT INTO users(id, username) VALUES ('owner','owner');
 INSERT INTO org_memberships VALUES ('second','owner','owner'),('second','local-owner','member');
 INSERT INTO projects(id,name) VALUES ('p2','Second');
 UPDATE project_organizations SET org_id='second', owner_user_id='owner' WHERE project_id='p2';
 INSERT INTO project_members VALUES ('p2','local-owner','viewer')`)
	require.NoError(t, err)
	repo := NewTaskRepo(db, nil)
	for project, org := range map[string]string{"default": "default", "p2": "second"} {
		task := &models.Task{ProjectID: project, Title: project, Category: models.CategoryActive, Status: models.StatusCompleted, Priority: 1, WorktreePath: "/tmp/" + project, WorktreeBranch: "task/" + project}
		require.NoError(t, repo.Create(persistence.WithMaintenanceOrg(t.Context(), org), task))
	}
	check := func(ctx context.Context, projects ...string) {
		t.Helper()
		tasks, err := repo.ListWithWorktrees(ctx)
		require.NoError(t, err)
		var got []string
		for _, task := range tasks {
			got = append(got, task.ProjectID)
		}
		require.ElementsMatch(t, projects, got)
	}
	viewer := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	check(t.Context())
	check(viewer, "p2")
	check(models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID}), "default")
	check(persistence.WithMaintenanceOrg(t.Context(), "second"), "p2")
	check(persistence.WithServerMaintenance(t.Context()), "default", "p2")
	_, err = db.Exec(`DELETE FROM project_members WHERE project_id='p2' AND user_id='local-owner'`)
	require.NoError(t, err)
	check(viewer)
	check(persistence.WithServerMaintenance(viewer))
}

func TestTaskRepoListWithWorktreesUsesCleanupProjection(t *testing.T) {
	if got, want := worktreeCleanupTaskSelectColumns, "id, project_id, status, swarm_role, swarm_status, worktree_path, worktree_branch, auto_merge_on_goal_achieved, git_auto_action, git_auto_trigger, git_auto_run, git_auto_error, merge_target_branch, merge_status"; got != want {
		t.Fatalf("cleanup projection changed: got %q, want %q", got, want)
	}

	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	withTarget := createWorktreeProjectionTask(t, ctx, repo, "with target", models.StatusCompleted, "/tmp/worktree-with-target", "task/with-target", "main", models.MergeStatusPending)
	withTarget.AutoMergeOnGoalAchieved = true
	if err := repo.Update(ctx, withTarget); err != nil {
		t.Fatalf("enable goal auto-merge fixture: %v", err)
	}
	withoutTarget := createWorktreeProjectionTask(t, ctx, repo, "without target", models.StatusFailed, "/tmp/worktree-without-target", "task/without-target", "", models.MergeStatusMerged)
	_ = createWorktreeProjectionTask(t, ctx, repo, "without worktree", models.StatusCompleted, "", "", "main", models.MergeStatusPending)

	tasks, err := repo.ListWithWorktrees(ctx)
	if err != nil {
		t.Fatalf("ListWithWorktrees: %v", err)
	}
	if len(tasks) != 2 {
		t.Fatalf("expected 2 tasks with worktrees, got %d", len(tasks))
	}

	got := map[string]models.Task{}
	for _, task := range tasks {
		got[task.ID] = task
		if task.Prompt != "" || task.ChainConfig != "" || task.SwarmConfig != "" {
			t.Fatalf("cleanup projection loaded unused payloads for task %s: prompt=%d chain=%d swarm=%d", task.ID, len(task.Prompt), len(task.ChainConfig), len(task.SwarmConfig))
		}
	}

	assertWorktreeCleanupTask(t, got[withTarget.ID], withTarget.ID, "default", models.StatusCompleted, "/tmp/worktree-with-target", "task/with-target", "main", models.MergeStatusPending)
	if !got[withTarget.ID].AutoMergeOnGoalAchieved {
		t.Fatal("cleanup projection omitted auto_merge_on_goal_achieved needed for durable reconciliation")
	}
	assertWorktreeCleanupTask(t, got[withoutTarget.ID], withoutTarget.ID, "default", models.StatusFailed, "/tmp/worktree-without-target", "task/without-target", "", models.MergeStatusMerged)
}

func BenchmarkTaskRepoListWithWorktreesCleanupProjection(b *testing.B) {
	fixtures := []struct {
		name      string
		taskCount int
		blobSize  int
	}{
		{name: "Large300x32KiBPromptAndConfig", taskCount: 300, blobSize: 32 * 1024},
	}

	for _, fixture := range fixtures {
		b.Run(fixture.name, func(b *testing.B) {
			db := newWorktreeCleanupBenchmarkDB(b, fixture.taskCount, fixture.blobSize)
			repo := NewTaskRepo(db, nil)

			b.Run("Repository", func(b *testing.B) {
				benchmarkListWithWorktreesCleanupProjection(b, repo)
			})
		})
	}
}

func projectionContainsColumn(projection, column string) bool {
	for _, selected := range strings.Split(projection, ",") {
		selected = strings.TrimSpace(selected)
		selected = strings.TrimPrefix(selected, "t.")
		if selected == column {
			return true
		}
	}
	return false
}

func createWorktreeProjectionTask(t *testing.T, ctx context.Context, repo *TaskRepo, title string, status models.TaskStatus, worktreePath, worktreeBranch, mergeTargetBranch string, mergeStatus models.MergeStatus) *models.Task {
	t.Helper()
	task := &models.Task{
		ProjectID:         "default",
		Title:             title,
		Category:          models.CategoryActive,
		Priority:          1,
		Status:            status,
		Prompt:            strings.Repeat("prompt", 1024),
		ChainConfig:       `{"enabled":true,"child_prompt_prefix":"` + strings.Repeat("chain", 256) + `"}`,
		SwarmConfig:       `{"planner_notes":"` + strings.Repeat("swarm", 256) + `"}`,
		WorktreePath:      worktreePath,
		WorktreeBranch:    worktreeBranch,
		MergeTargetBranch: mergeTargetBranch,
		MergeStatus:       mergeStatus,
	}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatalf("Create %q: %v", title, err)
	}
	return task
}

func assertWorktreeCleanupTask(t *testing.T, got models.Task, id, projectID string, status models.TaskStatus, worktreePath, worktreeBranch, mergeTargetBranch string, mergeStatus models.MergeStatus) {
	t.Helper()
	if got.ID != id || got.ProjectID != projectID || got.Status != status || got.WorktreePath != worktreePath || got.WorktreeBranch != worktreeBranch || got.MergeTargetBranch != mergeTargetBranch || got.MergeStatus != mergeStatus {
		t.Fatalf("unexpected cleanup task projection: got {id:%q project:%q status:%q path:%q branch:%q target:%q merge:%q}", got.ID, got.ProjectID, got.Status, got.WorktreePath, got.WorktreeBranch, got.MergeTargetBranch, got.MergeStatus)
	}
}

func benchmarkListWithWorktreesCleanupProjection(b *testing.B, repo *TaskRepo) {
	b.Helper()
	ctx := persistence.WithServerMaintenance(context.Background())
	var payloadBytes int64

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tasks, err := repo.ListWithWorktrees(ctx)
		if err != nil {
			b.Fatalf("list cleanup worktrees: %v", err)
		}
		payloadBytes = cleanupProjectionPayloadBytes(tasks)
	}
	b.StopTimer()
	b.ReportMetric(float64(payloadBytes), "payload_bytes/op")
}

func cleanupProjectionPayloadBytes(tasks []models.Task) int64 {
	var total int64
	for _, task := range tasks {
		total += int64(len(task.ID) + len(task.ProjectID) + len(task.Title) + len(task.Category) + len(task.Status) + len(task.Prompt) + len(task.Tag) + len(task.ChainConfig) + len(task.SwarmRole) + len(task.SwarmStatus) + len(task.SwarmConfig) + len(task.WorktreePath) + len(task.WorktreeBranch) + len(task.MergeTargetBranch) + len(task.MergeStatus) + len(task.BaseBranch) + len(task.BaseCommitSHA) + len(task.CreatedVia))
		if task.AgentID != nil {
			total += int64(len(*task.AgentID))
		}
		if task.AgentDefinitionID != nil {
			total += int64(len(*task.AgentDefinitionID))
		}
		if task.ParentTaskID != nil {
			total += int64(len(*task.ParentTaskID))
		}
	}
	return total
}

func newWorktreeCleanupBenchmarkDB(b *testing.B, taskCount, blobSize int) *sql.DB {
	b.Helper()
	db := testutil.NewTestDB(b)
	repo := NewTaskRepo(db, nil)
	ctx := context.Background()
	prompt := strings.Repeat("p", blobSize)
	chainConfig := `{"enabled":true,"child_prompt_prefix":"` + strings.Repeat("c", blobSize) + `"}`
	swarmConfig := `{"planner_notes":"` + strings.Repeat("s", blobSize) + `"}`

	for i := 0; i < taskCount; i++ {
		task := &models.Task{
			ProjectID:         "default",
			Title:             fmt.Sprintf("Benchmark worktree task %03d", i),
			Category:          models.CategoryActive,
			Priority:          (i % 4) + 1,
			Status:            models.StatusCompleted,
			Prompt:            prompt,
			Tag:               models.TagFeature,
			ChainConfig:       chainConfig,
			SwarmConfig:       swarmConfig,
			WorktreePath:      fmt.Sprintf("/tmp/openvibely-benchmark-worktree-%03d", i),
			WorktreeBranch:    fmt.Sprintf("task/benchmark-worktree-%03d", i),
			MergeTargetBranch: "main",
			MergeStatus:       models.MergeStatusPending,
		}
		if err := repo.Create(ctx, task); err != nil {
			db.Close()
			b.Fatalf("create benchmark task %d: %v", i, err)
		}
	}
	return db
}
