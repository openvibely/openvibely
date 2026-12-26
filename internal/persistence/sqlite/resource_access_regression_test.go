package sqlite

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/pageintegration"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestRepositoryAccessUsesStoredResourceOwner(t *testing.T) {
	db := testutil.NewTestDB(t)
	stores := NewStores(db, nil)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	_, err := db.Exec(`
		INSERT INTO organizations VALUES ('second','Second');
		INSERT INTO users(id,username) VALUES ('bob','bob');
		INSERT INTO org_memberships VALUES ('second','bob','owner');
		INSERT INTO tasks(id,title,project_id,category,prompt) VALUES ('report','Weekly report','default','active','generate report');
		INSERT INTO executions(id,task_id,status) VALUES ('run','report','running');
		INSERT INTO schedules(id,task_id,run_at,repeat_type,repeat_interval,enabled) VALUES ('schedule','report','2025-12-01 00:00:00','daily',1,1);
		INSERT INTO review_comments(id,task_id,file_path,line_number,comment_text) VALUES ('comment','report','report.md',2,'original');`)
	require.NoError(t, err)
	repo := NewExecutionRepo(db)
	require.NoError(t, repo.AppendOutput(owner, "run", "original"))
	usage := models.ChatContextUsage{SourceExecutionID: "run", ContextTokens: 123}
	require.NoError(t, repo.SaveChatContextUsage(owner, "task", "report", "model", usage))
	page := stores.PageConversations.ForPage(pageintegration.PageRef{ProjectID: "default", Kind: "plugin", InstanceID: "instance", PageID: "page"})
	require.NoError(t, page.BindTask(owner, "report"))
	require.NoError(t, page.SaveSnapshot(owner, "run", `{"original":true}`))
	computer := stores.Projects.Computers()
	require.NoError(t, computer.Configure(owner, "default", "local"))
	attachment := models.Attachment{TaskID: "report", ExecutionID: "run", FileName: "report.md", FilePath: "/test/report.md"}
	require.NoError(t, stores.Attachments.Create(owner, &attachment))
	desktop, err := computer.ForTask(owner, "default", "report")
	require.NoError(t, err)
	threadAttachment := models.ChatAttachment{ExecutionID: "run", FileName: "thread.md", FilePath: "/test/thread.md"}
	require.NoError(t, stores.ChatAttachments.Create(owner, &threadAttachment))
	require.NoError(t, stores.TaskGoals.CreateOrReplace(owner, &models.TaskGoal{TaskID: "report", GoalID: "goal", Objective: "Prepare the weekly report"}))

	for _, actor := range []struct {
		name string
		ctx  context.Context
	}{
		{"missing identity", t.Context()},
		{"other organization maintenance", persistence.WithMaintenanceOrg(t.Context(), "second")},
		{"other organization member", models.WithPrincipal(t.Context(), models.Principal{UserID: "bob", OrgID: "second"})},
	} {
		t.Run(actor.name, func(t *testing.T) {
			ctx := actor.ctx
			replay, err := repo.ReadOutputAfter(ctx, "run", 0)
			require.NoError(t, err)
			require.Nil(t, replay)
			require.ErrorIs(t, repo.AppendOutput(ctx, "run", "foreign"), persistence.ErrProjectDenied)
			require.ErrorIs(t, repo.FinalizeOutput(ctx, "run", "foreign"), persistence.ErrProjectDenied)
			storedUsage, err := repo.GetChatContextUsage(ctx, "task", "report", "model")
			require.NoError(t, err)
			require.Nil(t, storedUsage)
			require.ErrorIs(t, repo.SaveChatContextUsage(ctx, "task", "report", "model", usage), persistence.ErrProjectDenied)
			tasks, total, err := stores.Tasks.ListTasksForDiscovery(ctx, "default", persistence.TaskDiscoveryFilter{})
			require.NoError(t, err)
			require.Empty(t, tasks)
			require.Zero(t, total)
			byCategory, err := stores.Tasks.CountByProjectAndCategory(ctx, "default")
			require.NoError(t, err)
			require.Empty(t, byCategory)
			pending, err := stores.Tasks.CountPendingByProject(ctx)
			require.NoError(t, err)
			require.Empty(t, pending)
			counts, err := stores.Tasks.CountProjectStatus(ctx, "default")
			require.NoError(t, err)
			require.Zero(t, counts.ActiveTasks)
			schedule, err := stores.Schedules.ToggleEnabledForTask(ctx, "schedule", "report")
			require.NoError(t, err)
			require.Nil(t, schedule)
			require.Error(t, stores.ReviewComments.UpdateText(ctx, "comment", "foreign"))
			require.ErrorIs(t, stores.ChatInputRequests.Create(ctx, persistence.ChatInputRequestRecord{ID: "prompt", ExecutionID: "run", ProjectID: "default", QuestionsJSON: `[]`, ExpiresAt: time.Now().Add(time.Hour)}), persistence.ErrProjectDenied)
			_, err = page.Snapshot(ctx, "run")
			require.ErrorIs(t, err, sql.ErrNoRows)
			_, err = computer.Get(ctx, "default")
			require.ErrorIs(t, err, sql.ErrNoRows)
			attachments, err := stores.Attachments.ListByTask(ctx, "report")
			require.NoError(t, err)
			require.Empty(t, attachments)
			byExecution, err := stores.Attachments.ListByExecutionIDs(ctx, []string{"run"})
			require.NoError(t, err)
			require.Empty(t, byExecution)
			require.Error(t, stores.Attachments.Delete(ctx, attachment.ID))
			foreign := attachment
			require.ErrorIs(t, stores.Attachments.Create(ctx, &foreign), persistence.ErrProjectDenied)
			_, err = stores.Attachments.CleanupOrphanedFiles(ctx, t.TempDir())
			require.ErrorIs(t, err, persistence.ErrProjectDenied)
			threadFiles, err := desktop.ThreadAttachments(ctx, "default")
			require.NoError(t, err)
			require.Empty(t, threadFiles)
			threadFile, err := desktop.ThreadAttachment(ctx, "default", threadAttachment.ID)
			require.NoError(t, err)
			require.Nil(t, threadFile)
			goal, err := stores.TaskGoals.GetByTaskID(ctx, "report")
			require.NoError(t, err)
			require.Nil(t, goal)
			foreignThreadFile := threadAttachment
			_, err = desktop.CreateThreadAttachment(ctx, "default", &foreignThreadFile)
			require.ErrorIs(t, err, sql.ErrNoRows)
		})
	}
	replay, err := repo.ReadOutputAfter(owner, "run", 0)
	require.NoError(t, err)
	require.NotNil(t, replay)
	require.Equal(t, "original", replay.Output)
	schedule, err := stores.Schedules.GetByID(owner, "schedule")
	require.NoError(t, err)
	require.NotNil(t, schedule)
	require.True(t, schedule.Enabled)
	comments, err := stores.ReviewComments.ListByTask(owner, "report")
	require.NoError(t, err)
	require.Len(t, comments, 1)
	require.Equal(t, "original", comments[0].CommentText)
	files, err := stores.Attachments.ListByTask(owner, "report")
	require.NoError(t, err)
	require.Len(t, files, 1)
	require.Equal(t, attachment.ID, files[0].ID)
	goal, err := stores.TaskGoals.GetByTaskID(owner, "report")
	require.NoError(t, err)
	require.NotNil(t, goal)
	require.Equal(t, "Prepare the weekly report", goal.Objective)
}

func TestLifecycleHistoryAndPullRequestsUseStoredResourceOwner(t *testing.T) {
	db := testutil.NewTestDB(t)
	lifecycle := NewLifecycleRepo(db)
	pullRequests := NewTaskPullRequestRepo(db)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	_, err := db.Exec(`
		INSERT INTO organizations VALUES ('second','Second');
		INSERT INTO users(id,username) VALUES ('viewer','viewer'), ('foreign','foreign');
		INSERT INTO org_memberships VALUES ('default','viewer','member'), ('second','foreign','owner');
		INSERT INTO project_members VALUES ('default','viewer','viewer');
		INSERT INTO tasks(id,title,project_id,category) VALUES ('task','Task','default','active');`)
	require.NoError(t, err)
	run := models.LifecycleExecution{TaskID: "task", TaskRunID: "run", When: models.LifecycleAfterComplete, Status: models.LifecycleExecCompleted, IdempotencyKey: "saved-key"}
	require.NoError(t, lifecycle.CreateExecution(owner, &run))
	require.NoError(t, lifecycle.AppendExecutionEvent(owner, &models.LifecycleExecutionEvent{LifecycleExecutionID: run.ID, EventType: "tool_result"}))
	issue := 3
	pr := models.TaskPullRequest{TaskID: "task", PRNumber: 2, PRState: "open", IssueNumber: &issue}
	require.NoError(t, pullRequests.Upsert(owner, &pr))
	require.NoError(t, pullRequests.SavePendingHead(owner, "task", "repo", "branch", "saved"))

	for _, ctx := range []context.Context{
		t.Context(), persistence.WithMaintenanceOrg(t.Context(), "second"),
		models.WithPrincipal(t.Context(), models.Principal{UserID: "foreign", OrgID: "second"}),
	} {
		runs, err := lifecycle.ListExecutionsForTask(ctx, "task")
		require.NoError(t, err)
		require.Empty(t, runs)
		page, err := lifecycle.ListExecutionsForTaskPage(ctx, "task", 10, "")
		require.NoError(t, err)
		require.Empty(t, page.Items)
		events, err := lifecycle.ListExecutionEvents(ctx, run.ID)
		require.NoError(t, err)
		require.Empty(t, events)
		_, err = lifecycle.FindExecutionByIdempotencyKey(ctx, run.IdempotencyKey)
		require.ErrorIs(t, err, persistence.ErrNotFound)
		freshness, err := lifecycle.TaskRunFreshness(ctx, "task", "run")
		require.NoError(t, err)
		require.Empty(t, freshness.LatestRunID)
		storedPR, err := pullRequests.GetByIssueNumber(ctx, issue)
		require.NoError(t, err)
		require.Nil(t, storedPR)
		storedPR, err = pullRequests.GetByTaskID(ctx, "task")
		require.NoError(t, err)
		require.Nil(t, storedPR)
		prs, err := pullRequests.ListOpenByProjectID(ctx, "default")
		require.NoError(t, err)
		require.Empty(t, prs)
		sha, err := pullRequests.GetPendingHead(ctx, "task", "repo", "branch")
		require.NoError(t, err)
		require.Empty(t, sha)
		require.ErrorIs(t, pullRequests.Upsert(ctx, &pr), persistence.ErrProjectDenied)
		require.Error(t, pullRequests.SetNeedsRepublish(ctx, "task", true))
		require.ErrorIs(t, pullRequests.SavePendingHead(ctx, "task", "repo", "branch", "foreign"), persistence.ErrProjectDenied)
	}

	viewer := models.WithPrincipal(t.Context(), models.Principal{UserID: "viewer"})
	page, err := lifecycle.ListExecutionsForTaskPage(viewer, "task", 10, "")
	require.NoError(t, err)
	require.Len(t, page.Items, 1)
	storedPR, err := pullRequests.GetByTaskID(viewer, "task")
	require.NoError(t, err)
	require.NotNil(t, storedPR)
	require.False(t, storedPR.NeedsRepublish)
	require.Error(t, pullRequests.SetNeedsRepublish(viewer, "task", true))
	sha, err := pullRequests.GetPendingHead(viewer, "task", "repo", "branch")
	require.NoError(t, err)
	require.Equal(t, "saved", sha)
}

func TestActiveExecutionLookupScopesStaleRecovery(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewExecutionRepo(db)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID})
	_, err := db.Exec(`
		INSERT INTO organizations VALUES ('second','Second');
		INSERT INTO users(id,username) VALUES ('viewer','viewer');
		INSERT INTO org_memberships VALUES ('default','viewer','member');
		INSERT INTO project_members VALUES ('default','viewer','viewer');
		INSERT INTO tasks(id,title,project_id,category,status) VALUES
			('active','Active','default','active','running'), ('stale','Stale','default','backlog','failed');
		INSERT INTO executions(id,task_id,status) VALUES ('live-run','active','running'), ('stale-run','stale','running');`)
	require.NoError(t, err)
	for _, ctx := range []context.Context{t.Context(), persistence.WithMaintenanceOrg(t.Context(), "second")} {
		active, err := repo.FindActiveTaskExecution(ctx, "active", "")
		require.NoError(t, err)
		require.Nil(t, active)
		hasActive, err := repo.HasActiveTaskThreadExecution(ctx, "active", "")
		require.NoError(t, err)
		require.False(t, hasActive)
		recovered, err := repo.RecoverStaleRunningTaskExecutions(ctx)
		require.NoError(t, err)
		require.Zero(t, recovered)
	}
	viewer := models.WithPrincipal(t.Context(), models.Principal{UserID: "viewer"})
	active, err := repo.FindActiveTaskThreadExecution(viewer, "active", "")
	require.NoError(t, err)
	require.NotNil(t, active)
	require.Equal(t, "live-run", active.ID)
	stored, err := repo.GetByID(viewer, "stale-run")
	require.NoError(t, err)
	require.NotNil(t, stored)
	require.Equal(t, models.ExecRunning, stored.Status)
	recovered, err := repo.RecoverStaleRunningTaskExecutions(owner)
	require.NoError(t, err)
	require.EqualValues(t, 1, recovered)
	stored, err = repo.GetByID(owner, "stale-run")
	require.NoError(t, err)
	require.Equal(t, models.ExecFailed, stored.Status)
}

func TestTaskDiscoveryAndCommitStatsRespectProjectOwnership(t *testing.T) {
	db := testutil.NewTestDB(t)
	tasks := NewTaskRepo(db, nil)
	stats := NewTaskCommitStatRepo(db)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	_, err := db.Exec(`
		INSERT INTO organizations VALUES ('second','Second');
		INSERT INTO org_memberships VALUES ('second','local-owner','owner');
		INSERT INTO projects(id,name) VALUES ('foreign-project','Foreign project');
		UPDATE project_organizations SET org_id='second' WHERE project_id='foreign-project';
		INSERT INTO tasks(id,title,project_id,category,status) VALUES
			('parent','Parent','default','active','running'), ('foreign','Foreign','foreign-project','active','running');
		INSERT INTO tasks(id,title,project_id,category,status,parent_task_id,swarm_role) VALUES
			('worker','Worker','default','active','running','parent','worker'),
			('chain','Chain','default','backlog','blocked','parent',''),
			('foreign-child','Foreign child','foreign-project','active','running','parent','worker');
		INSERT INTO executions(id,task_id,status) VALUES ('run','parent','running'), ('wrong-run','foreign','running');`)
	require.NoError(t, err)
	stat := models.TaskCommitStat{ProjectID: "default", TaskID: "parent", CommitSHA: "commit", Subject: "original", ProducedAt: time.Now(), ChangedFilesJSON: "[]"}
	require.NoError(t, stats.UpsertProducedCommitStat(owner, &stat))
	for _, ctx := range []context.Context{
		t.Context(), persistence.WithMaintenanceOrg(t.Context(), "second"),
		models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"}),
	} {
		children, err := tasks.ListSwarmChildren(ctx, "parent")
		require.NoError(t, err)
		require.Empty(t, children)
		child, err := tasks.FindChainChildByParent(ctx, "parent")
		require.NoError(t, err)
		require.Nil(t, child)
		active, err := tasks.HasNonTerminalDescendants(ctx, "parent")
		require.NoError(t, err)
		require.False(t, active)
		count, err := tasks.CountRunningByProject(ctx, "default")
		require.NoError(t, err)
		require.Zero(t, count)
		reusable, err := tasks.ListAutomationReusableTasks(ctx, "default", 10)
		require.NoError(t, err)
		require.Empty(t, reusable)
		changed := stat
		changed.Subject = "denied"
		require.ErrorIs(t, stats.UpsertProducedCommitStat(ctx, &changed), persistence.ErrProjectDenied)
	}
	children, err := tasks.ListSwarmChildren(owner, "parent")
	require.NoError(t, err)
	require.Len(t, children, 1)
	require.Equal(t, "worker", children[0].ID)
	wrong := "wrong-run"
	stat.ExecutionID = &wrong
	require.ErrorIs(t, stats.UpsertProducedCommitStat(owner, &stat), persistence.ErrProjectDenied)
	stored, err := stats.ListProducedCommitStats(owner, "default", time.Time{})
	require.NoError(t, err)
	require.Len(t, stored, 1)
	require.Equal(t, "original", stored[0].Subject)
	require.Nil(t, stored[0].ExecutionID)
}
