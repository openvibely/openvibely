package sqlite

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/persistence/sqlite/database"
	"github.com/openvibely/openvibely/internal/testutil"
)

func TestTaskRepo_ActiveMergeConflictOwnerIsProjectScoped(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)
	first := &models.Task{ProjectID: "default", Title: "First conflict owner", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	second := &models.Task{ProjectID: "default", Title: "Second conflict owner", Category: models.CategoryCompleted, Status: models.StatusCompleted}
	if err := repo.Create(ctx, first); err != nil {
		t.Fatal(err)
	}
	if err := repo.Create(ctx, second); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetActiveMergeConflictOwner(ctx, "default", first.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetActiveMergeConflictOwner(ctx, "default", second.ID); err != nil {
		t.Fatal(err)
	}
	if err := repo.ClearActiveMergeConflictOwner(ctx, first.ID); err != nil {
		t.Fatal(err)
	}
	owner, err := repo.ActiveMergeConflictOwner(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	if owner != second.ID {
		t.Fatalf("active conflict owner = %q, want %q", owner, second.ID)
	}
	if err := repo.ClearActiveMergeConflictOwner(ctx, second.ID); err != nil {
		t.Fatal(err)
	}
	owner, err = repo.ActiveMergeConflictOwner(ctx, "default")
	if err != nil {
		t.Fatal(err)
	}
	if owner != "" {
		t.Fatalf("active conflict owner after clear = %q, want empty", owner)
	}
}

func TestTaskRepo_DeleteLeadRemovesOnlySharedWorkers(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	db := testutil.NewTestDB(t)
	tasks := NewTaskRepo(db, nil)
	schedules := NewScheduleRepo(db)
	lead := &models.Task{ProjectID: "default", Title: "Lead", Category: models.CategoryActive, Status: models.StatusRunning}
	worker := &models.Task{ProjectID: lead.ProjectID, Title: "Worker", Category: models.CategoryCompleted, Status: models.StatusCompleted, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	chain := &models.Task{ProjectID: lead.ProjectID, Title: "Follow-up", Category: models.CategoryScheduled, Status: models.StatusPending, ParentTaskID: &lead.ID}
	for _, task := range []*models.Task{lead, worker, chain} {
		if err := tasks.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	if err := tasks.UpdateStatus(ctx, lead.ID, models.StatusCompleted); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC().Truncate(time.Second)
	for _, task := range []*models.Task{worker, chain} {
		if err := schedules.Create(ctx, &models.Schedule{TaskID: task.ID, RunAt: now, RepeatType: models.RepeatDaily, RepeatInterval: 1, Enabled: true}); err != nil {
			t.Fatal(err)
		}
	}
	due, err := schedules.ListDue(ctx, now)
	if err != nil || len(due) != 2 {
		t.Fatalf("due before deletion: %v err=%v", due, err)
	}
	exec := &models.Execution{TaskID: worker.ID, Status: models.ExecCompleted, PromptSent: "test"}
	if err := NewExecutionRepo(db).Create(ctx, exec); err != nil {
		t.Fatal(err)
	}
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: worker.ProjectID, TaskID: worker.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "follow-up", AttachmentSessionID: strings.Repeat("a", 32)}
	if err := NewThreadInputRepo(db).CreateQueued(ctx, queued); err != nil {
		t.Fatal(err)
	}
	manifest, deleted, err := tasks.DeleteWithCleanupManifest(ctx, lead.ID, nil)
	if err != nil || !deleted {
		t.Fatalf("deleted=%v err=%v", deleted, err)
	}
	if !slices.Contains(manifest.TaskIDs, worker.ID) || !slices.Contains(manifest.PendingUploadSessionIDs, queued.AttachmentSessionID) {
		t.Errorf("missing worker cleanup: %+v", manifest)
	}
	for _, query := range []string{"SELECT count(*) FROM tasks WHERE id=?", "SELECT count(*) FROM thread_inputs WHERE task_id=?", "SELECT count(*) FROM executions WHERE task_id=?", "SELECT count(*) FROM schedules WHERE task_id=?"} {
		var n int
		if err := db.QueryRow(query, worker.ID).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s: count=%d err=%v", query, n, err)
		}
	}
	for _, schedule := range due {
		if schedule.TaskID == worker.ID {
			if claimed, err := schedules.ClaimCalendarOccurrence(ctx, schedule, now, nil); err != nil || claimed {
				t.Fatalf("stale worker occurrence claimed=%v err=%v", claimed, err)
			}
		} else if stored, err := schedules.ListByTask(ctx, chain.ID); err != nil || len(stored) != 1 || !stored[0].Enabled {
			t.Errorf("chained task schedule: %+v err=%v", stored, err)
		}
	}
}

func TestTaskRepo_DeleteLeadIsAtomic(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	tasks := NewTaskRepo(testutil.NewTestDB(t), nil)
	lead := &models.Task{ProjectID: "default", Title: "Lead", Category: models.CategoryActive, Status: models.StatusRunning}
	active := &models.Task{ProjectID: lead.ProjectID, Title: "Active", Category: models.CategoryActive, Status: models.StatusRunning, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	finished := &models.Task{ProjectID: lead.ProjectID, Title: "Finished", Category: models.CategoryCompleted, Status: models.StatusCompleted, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	all := []*models.Task{lead, active, finished}
	for _, task := range all {
		if err := tasks.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	rejected := errors.New("cleanup rejected")
	_, deleted, err := tasks.DeleteWithCleanupManifest(ctx, lead.ID, func(m persistence.TaskDeletionManifest) error {
		if len(m.TaskIDs) != len(all) {
			t.Fatalf("incomplete deletion set: %v", m.TaskIDs)
		}
		return rejected
	})
	if deleted || !errors.Is(err, rejected) {
		t.Fatalf("expected rollback, deleted=%v err=%v", deleted, err)
	}
	for _, task := range all {
		if got, err := tasks.GetByID(ctx, task.ID); err != nil || got == nil {
			t.Fatalf("missing %s after rollback: %v", task.Title, err)
		} else if got.Status != task.Status {
			t.Fatalf("%s status after rollback = %s, want %s", task.Title, got.Status, task.Status)
		}
	}
	if _, deleted, err := tasks.DeleteWithCleanupManifestIfObserved(ctx, lead, nil); err != nil || !deleted {
		t.Fatalf("observed delete=%v err=%v", deleted, err)
	}
	for _, task := range all {
		if got, err := tasks.GetByID(ctx, task.ID); err != nil || got != nil {
			t.Fatalf("expected %s deleted, got=%v err=%v", task.Title, got, err)
		}
	}
}

func TestTaskMailboxAcknowledgementUsesDedicatedWriter(t *testing.T) {
	connections, err := database.NewReadWrite(poolTestPath(t, "task-mailbox.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer connections.Close()
	defer RegisterDedicatedWriter(connections.Reader, connections.Writer)()

	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	project := createThreadInputProject(t, ctx, connections.Writer)
	lead := createThreadInputTask(t, ctx, connections.Writer, project.ID)
	repo := NewTaskRepo(connections.Reader, nil)
	worker := &models.Task{ProjectID: project.ID, Title: "Worker", Category: models.CategoryActive, Status: models.StatusRunning}
	if err := repo.Create(ctx, worker); err != nil {
		t.Fatal(err)
	}
	box := repo.TaskMailbox()
	first, err := box.PostTaskMail(ctx, project.ID, lead.ID, worker.ID, "first")
	if err != nil {
		t.Fatal(err)
	}
	second, err := box.PostTaskMail(ctx, project.ID, lead.ID, worker.ID, "second")
	if err != nil {
		t.Fatal(err)
	}
	if err := box.AcknowledgeTaskMail(ctx, lead.ID, first); err != nil {
		t.Fatal(err)
	}
	pending, err := box.TaskMail(ctx, lead.ID, 0, true)
	if err != nil || len(pending) != 1 || pending[0].ID != second {
		t.Fatalf("expected only the later message, got %+v, err=%v", pending, err)
	}
}

func TestTaskRepo_DeleteSharedWorker(t *testing.T) {
	for _, status := range []models.TaskStatus{models.StatusRunning, models.StatusQueued, models.StatusPending, models.StatusCompleted} {
		t.Run(string(status), func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			tasks := NewTaskRepo(testutil.NewTestDB(t), nil)
			lead := &models.Task{ProjectID: "default", Title: "Lead", Status: models.StatusRunning, Category: models.CategoryActive}
			worker := &models.Task{ProjectID: lead.ProjectID, Title: "Worker", Status: status, Category: models.CategoryActive, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
			for _, task := range []*models.Task{lead, worker} {
				if err := tasks.Create(ctx, task); err != nil {
					t.Fatal(err)
				}
			}
			var deleted bool
			var err error
			if status == models.StatusRunning {
				stale := *worker
				stale.Status = models.StatusPending
				if _, removed, err := tasks.DeleteWithCleanupManifestIfObserved(ctx, &stale, nil); err != nil || removed {
					t.Fatalf("stale deletion: removed=%v err=%v", removed, err)
				}
				_, deleted, err = tasks.DeleteWithCleanupManifest(ctx, worker.ID, nil)
			} else {
				_, deleted, err = tasks.DeleteWithCleanupManifestIfObserved(ctx, worker, nil)
			}
			if err != nil || !deleted {
				t.Fatalf("deleted=%v err=%v", deleted, err)
			}
			current, err := tasks.GetByID(ctx, lead.ID)
			if err != nil {
				t.Fatal(err)
			}
			mail, err := tasks.TaskMailbox().TaskMail(ctx, lead.ID, 0, true)
			if err != nil {
				t.Fatal(err)
			}
			if status == models.StatusCompleted {
				if current.HoldSharedGit() || len(mail) != 0 {
					t.Fatalf("completed worker treated as cancelled: %s %+v", current.SwarmConfig, mail)
				}
			} else if !current.HoldSharedGit() || len(mail) != 1 || mail[0].Kind != "cancelled" || mail[0].Sender != worker.ID {
				t.Fatalf("expected Git hold and cancellation notice, got %s %+v", current.SwarmConfig, mail)
			}
		})
	}
}

func TestTaskRepo_ReplacementWorkerGitHold(t *testing.T) {
	for _, busy := range []bool{false, true} {
		t.Run(fmt.Sprintf("otherWorkerActive=%t", busy), func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			tasks := NewTaskRepo(testutil.NewTestDB(t), nil)
			lead := models.Task{ProjectID: "default", Title: "Lead", Status: models.StatusRunning, Category: models.CategoryActive}
			if err := tasks.Create(ctx, &lead); err != nil {
				t.Fatal(err)
			}
			spawn := func(title string) string {
				t.Helper()
				worker := models.Task{ProjectID: lead.ProjectID, Title: title, Status: models.StatusPending, Category: models.CategoryActive,
					ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
				if err := tasks.Create(ctx, &worker); err != nil {
					t.Fatal(err)
				}
				return worker.ID
			}
			set := func(id string, status models.TaskStatus) {
				t.Helper()
				if err := tasks.UpdateStatus(ctx, id, status); err != nil {
					t.Fatal(err)
				}
			}
			checkHold := func(want bool) {
				t.Helper()
				current, err := tasks.GetByID(ctx, lead.ID)
				if err != nil {
					t.Fatal(err)
				}
				if current.HoldSharedGit() != want {
					t.Fatalf("want Git hold %t, got %s", want, current.SwarmConfig)
				}
			}
			first := spawn("Backend")
			set(first, models.StatusRunning)
			var other string
			if busy {
				other = spawn("Frontend")
				set(other, models.StatusRunning)
			}
			set(first, models.StatusFailed)
			checkHold(true)
			replacement := spawn("Replacement")
			checkHold(busy)
			set(replacement, models.StatusRunning)
			if busy {
				set(other, models.StatusCompleted)
			}
			set(replacement, models.StatusCompleted)
			checkHold(busy)
		})
	}
}

func TestTaskRepo_WorkerRetryIgnoresRunningChainedTask(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	tasks := NewTaskRepo(testutil.NewTestDB(t), nil)
	lead := &models.Task{ProjectID: "default", Title: "Lead", Status: models.StatusRunning, Category: models.CategoryActive}
	worker := &models.Task{ProjectID: lead.ProjectID, Title: "Worker", Status: models.StatusRunning, Category: models.CategoryActive, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	chain := &models.Task{ProjectID: lead.ProjectID, Title: "Run tests", Status: models.StatusRunning, Category: models.CategoryActive, ParentTaskID: &lead.ID}
	for _, task := range []*models.Task{lead, worker, chain} {
		if err := tasks.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	for _, status := range []models.TaskStatus{models.StatusFailed, models.StatusRunning, models.StatusCompleted} {
		if err := tasks.UpdateStatus(ctx, worker.ID, status); err != nil {
			t.Fatal(err)
		}
		current, err := tasks.GetByID(ctx, lead.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.HoldSharedGit() != (status == models.StatusFailed) {
			t.Fatalf("unexpected Git hold after worker %s with running chained task: %s", status, current.SwarmConfig)
		}
	}
}

func TestTaskRepo_StaleSettingsPreserveWorkerBatchOutcome(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	tasks := NewTaskRepo(testutil.NewTestDB(t), nil)
	lead := &models.Task{ProjectID: "default", Title: "Lead", Status: models.StatusRunning, Category: models.CategoryActive}
	if err := tasks.Create(ctx, lead); err != nil {
		t.Fatal(err)
	}
	worker := &models.Task{ProjectID: lead.ProjectID, Title: "Worker", Status: models.StatusRunning, Category: models.CategoryActive, ParentTaskID: &lead.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	if err := tasks.Create(ctx, worker); err != nil {
		t.Fatal(err)
	}
	for _, status := range []models.TaskStatus{models.StatusFailed, models.StatusRunning} {
		stale, err := tasks.GetByID(ctx, lead.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := tasks.UpdateStatus(ctx, worker.ID, status); err != nil {
			t.Fatal(err)
		}
		stale.Prompt = "Updated during " + string(status)
		if err := tasks.UpdatePreservingTitle(ctx, stale); err != nil {
			t.Fatal(err)
		}
		current, err := tasks.GetByID(ctx, lead.ID)
		if err != nil {
			t.Fatal(err)
		}
		if current.HoldSharedGit() != (status == models.StatusFailed) || current.Prompt != stale.Prompt {
			t.Fatalf("after worker %s, got prompt %q and config %s", status, current.Prompt, current.SwarmConfig)
		}
	}
}

func TestTaskRepo_SwarmUpdatesPreserveNewerStopRevision(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	tasks := NewTaskRepo(db, nil)
	execs := NewExecutionRepo(db)
	parent := &models.Task{ProjectID: "default", Title: "Revision parent", Status: models.StatusRunning, Category: models.CategoryActive, SwarmRole: models.SwarmRoleParent, SwarmConfig: `{"generation":1}`}
	if err := tasks.Create(ctx, parent); err != nil {
		t.Fatal(err)
	}
	parentID := parent.ID
	child := &models.Task{ProjectID: "default", Title: "Revision reviewer", Status: models.StatusCompleted, Category: models.CategoryCompleted, ParentTaskID: &parentID, SwarmRole: models.SwarmRoleReviewer}
	if err := tasks.Create(ctx, child); err != nil {
		t.Fatal(err)
	}
	stale, err := tasks.GetByID(ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := execs.Create(ctx, &models.Execution{TaskID: child.ID, IsFollowup: true, Status: models.ExecQueued}); err != nil {
		t.Fatal(err)
	}
	if err := tasks.UpdateSwarmFields(ctx, parent.ID, parent.SwarmRole, "needs_review", stale.SwarmConfig, 0); err != nil {
		t.Fatal(err)
	}
	if err := tasks.Update(ctx, stale); err != nil {
		t.Fatal(err)
	}
	current, err := tasks.GetByID(ctx, parent.ID)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := models.ParseSwarmConfig(current.SwarmConfig)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StopRevision != 1 {
		t.Fatalf("Stop revision after stale updates = %d, want 1", cfg.StopRevision)
	}
}

func TestTaskRepo_ListChatContextByProjectUsesBoundedProjection(t *testing.T) {
	db, counter := testutil.NewStatementCountingTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	longPrompt := strings.Repeat("prompt-payload", 4096)
	longSwarm := strings.Repeat("swarm-payload", 4096)
	root := &models.Task{
		ProjectID:   "default",
		Title:       "Root context task",
		Category:    models.CategoryBacklog,
		Priority:    3,
		Status:      models.StatusPending,
		Prompt:      longPrompt,
		Tag:         "feature",
		ChainConfig: `{"enabled":true,"trigger":"on_completion","child_title":"Child context task"}`,
	}
	if err := repo.Create(ctx, root); err != nil {
		t.Fatalf("create root task: %v", err)
	}
	child := &models.Task{
		ProjectID:    "default",
		Title:        "Child context task",
		Category:     models.CategoryBacklog,
		Priority:     2,
		Status:       models.StatusRunning,
		Prompt:       "child prompt",
		ParentTaskID: &root.ID,
	}
	if err := repo.Create(ctx, child); err != nil {
		t.Fatalf("create child task: %v", err)
	}
	chat := &models.Task{
		ProjectID: "default",
		Title:     "Hidden chat context task",
		Category:  models.CategoryChat,
		Priority:  2,
		Status:    models.StatusPending,
		Prompt:    "must not appear",
	}
	if err := repo.Create(ctx, chat); err != nil {
		t.Fatalf("create chat task: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET swarm_config = ?, worktree_path = ?, merge_target_branch = ?, lineage_depth = ? WHERE id = ?`, longSwarm, "/private/worktree", "main", 7, root.ID); err != nil {
		t.Fatalf("seed full-only task fields: %v", err)
	}

	counter.Reset()
	counter.SetEnabled(true)
	rows, err := repo.ListChatContextByProject(ctx, "default")
	counter.SetEnabled(false)
	if err != nil {
		t.Fatalf("ListChatContextByProject: %v", err)
	}
	if len(rows) != 2 {
		t.Fatalf("compact context rows = %d, want 2 non-chat tasks", len(rows))
	}
	if rows[0].ID != root.ID || rows[1].ID != child.ID {
		t.Fatalf("compact context order = [%s, %s], want [%s, %s]", rows[0].ID, rows[1].ID, root.ID, child.ID)
	}
	if len(rows[0].PromptPreview) != 501 || rows[0].PromptPreview != longPrompt[:501] {
		t.Fatalf("prompt preview length/content = %d/%q, want first 501 bytes", len(rows[0].PromptPreview), rows[0].PromptPreview[:min(20, len(rows[0].PromptPreview))])
	}
	if rows[0].ChainConfig == "" || rows[1].ParentTaskID == nil || *rows[1].ParentTaskID != root.ID {
		t.Fatalf("compact context row omitted required chain/parent fields: %#v", rows)
	}
	statements := counter.Statements()
	if len(statements) != 1 {
		t.Fatalf("compact context statements = %#v, want exactly one query", statements)
	}
	normalized := strings.ToLower(strings.Join(strings.Fields(statements[0]), " "))
	if !strings.Contains(normalized, "substr(t.prompt, 1, 501)") {
		t.Fatalf("compact context query did not bound prompt: %s", statements[0])
	}
	for _, forbidden := range []string{"swarm_config", "worktree_path", "merge_target_branch", "lineage_depth", "task_goals", "completed_at"} {
		if strings.Contains(normalized, forbidden) {
			t.Fatalf("compact context query selected full-only column %q: %s", forbidden, statements[0])
		}
	}
	if !strings.Contains(normalized, "category != 'chat'") || !strings.Contains(normalized, "order by t.display_order asc, t.created_at asc") {
		t.Fatalf("compact context query lost chat filtering or stable order: %s", statements[0])
	}

	full, err := repo.GetByID(ctx, root.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if full.Prompt != longPrompt || full.SwarmConfig != longSwarm || full.WorktreePath != "/private/worktree" || full.MergeTargetBranch != "main" || full.LineageDepth != 7 {
		t.Fatalf("full task detail changed after compact read: prompt=%d swarm=%d worktree=%q merge=%q lineage=%d", len(full.Prompt), len(full.SwarmConfig), full.WorktreePath, full.MergeTargetBranch, full.LineageDepth)
	}
}

func TestTaskRepo_BreadcrumbSelectorIsProjectScopedAndBounded(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	tasks := NewTaskRepo(db, nil)
	projects := NewProjectRepo(db)
	foreignProject := &models.Project{Name: "Foreign selector project", RepoPath: t.TempDir()}
	if err := projects.Create(ctx, foreignProject); err != nil {
		t.Fatal(err)
	}

	var currentID string
	for i := 0; i < 25; i++ {
		task := &models.Task{ProjectID: "default", Title: fmt.Sprintf("Selector task %02d", i), Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}
		if err := tasks.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
		currentID = task.ID
	}
	chatTask := &models.Task{ProjectID: "default", Title: "Selector task internal chat", Category: models.CategoryChat, Priority: 2, Status: models.StatusPending}
	if err := tasks.Create(ctx, chatTask); err != nil {
		t.Fatal(err)
	}
	foreign := &models.Task{ProjectID: foreignProject.ID, Title: "Selector task foreign secret", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}
	if err := tasks.Create(ctx, foreign); err != nil {
		t.Fatal(err)
	}

	items, err := tasks.ListBreadcrumbSelector(ctx, "default", "task 24", currentID, false, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != currentID {
		t.Fatalf("search matching current task must return it selected, got %#v", items)
	}

	items, err = tasks.ListBreadcrumbSelector(ctx, "default", "selector", currentID, false, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 20 {
		t.Fatalf("got %d items, want bounded 20", len(items))
	}
	for _, item := range items {
		if item.ID == foreign.ID || item.ID == chatTask.ID || strings.Contains(item.Name, "foreign secret") || strings.Contains(item.Name, "internal chat") {
			t.Fatalf("ineligible task leaked: %#v", item)
		}
	}

	items, err = tasks.ListBreadcrumbSelector(ctx, "default", "no title matches this", currentID, false, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("active search must not retain the current task, got %#v", items)
	}

	items, err = tasks.ListBreadcrumbSelector(ctx, "default", "", currentID, false, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 20 || items[0].ID != currentID {
		t.Fatalf("unfiltered selector must retain current-first ordering, got %#v", items)
	}

	items, err = tasks.ListBreadcrumbSelector(ctx, "default", "", currentID, false, 21)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 21 || items[0].ID != currentID {
		t.Fatalf("selector boundary must return the requested look-ahead page with current first, got %#v", items)
	}
}

func TestTaskRepo_BreadcrumbSelectorPrioritizesRunningTasks(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)

	current := &models.Task{ProjectID: "default", Title: "Selected current", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}
	runningOld := &models.Task{ProjectID: "default", Title: "deploy running old", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusRunning}
	runningNew := &models.Task{ProjectID: "default", Title: "deploy running new", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusRunning}
	exactPending := &models.Task{ProjectID: "default", Title: "deploy", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}
	recentPending := &models.Task{ProjectID: "default", Title: "recent pending", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}
	fixtures := []struct {
		task      *models.Task
		updatedAt string
	}{
		{current, "2026-01-01 00:00:00"},
		{runningOld, "2026-01-02 00:00:00"},
		{runningNew, "2026-01-03 00:00:00"},
		{exactPending, "2026-01-04 00:00:00"},
		{recentPending, "2026-01-05 00:00:00"},
	}
	for _, fixture := range fixtures {
		if err := repo.Create(ctx, fixture.task); err != nil {
			t.Fatalf("create %q: %v", fixture.task.Title, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE id = ?`, fixture.updatedAt, fixture.task.ID); err != nil {
			t.Fatalf("set timestamp for %q: %v", fixture.task.Title, err)
		}
	}

	items, err := repo.ListBreadcrumbSelector(ctx, "default", "", current.ID, false, 20)
	if err != nil {
		t.Fatalf("ListBreadcrumbSelector empty: %v", err)
	}
	wantEmpty := []string{runningNew.ID, runningOld.ID, current.ID, recentPending.ID, exactPending.ID}
	gotEmpty := make([]string, len(items))
	for i, item := range items {
		gotEmpty[i] = item.ID
		if item.ID == runningNew.ID && item.Status != models.StatusRunning {
			t.Fatalf("running selector item status = %q, want running", item.Status)
		}
	}
	if !slices.Equal(gotEmpty, wantEmpty) {
		t.Fatalf("empty running order = %v, want %v", gotEmpty, wantEmpty)
	}

	items, err = repo.ListBreadcrumbSelector(ctx, "default", "deploy", current.ID, false, 20)
	if err != nil {
		t.Fatalf("ListBreadcrumbSelector search: %v", err)
	}
	wantSearch := []string{runningNew.ID, runningOld.ID, exactPending.ID}
	gotSearch := make([]string, len(items))
	for i, item := range items {
		gotSearch[i] = item.ID
	}
	if !slices.Equal(gotSearch, wantSearch) {
		t.Fatalf("search running order = %v, want running matches before other matches and no nonmatching current %v", gotSearch, wantSearch)
	}
}

func TestTaskRepo_BreadcrumbSelectorSearchRetainsMatchingCurrentWithinMatchesBucket(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)

	current := &models.Task{ProjectID: "default", Title: "deploy current selected", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}
	if err := repo.Create(ctx, current); err != nil {
		t.Fatalf("create current: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET updated_at = '2020-01-01 00:00:00' WHERE id = ?`, current.ID); err != nil {
		t.Fatalf("set current timestamp: %v", err)
	}

	newestRunningIDs := make([]string, 0, 19)
	for i := 0; i < 20; i++ {
		task := &models.Task{ProjectID: "default", Title: fmt.Sprintf("deploy running %02d", i), Category: models.CategoryActive, Priority: 2, Status: models.StatusRunning}
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("create running %d: %v", i, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE id = ?`, fmt.Sprintf("2026-01-%02d 00:00:00", i+1), task.ID); err != nil {
			t.Fatalf("set running timestamp %d: %v", i, err)
		}
		if i > 0 {
			newestRunningIDs = append([]string{task.ID}, newestRunningIDs...)
		}
	}

	items, err := repo.ListBreadcrumbSelector(ctx, "default", "deploy", current.ID, false, 20)
	if err != nil {
		t.Fatalf("ListBreadcrumbSelector search: %v", err)
	}
	got := make([]string, len(items))
	for i, item := range items {
		got[i] = item.ID
	}
	want := append(newestRunningIDs, current.ID)
	if !slices.Equal(got, want) {
		t.Fatalf("search result order = %v, want running bucket plus matching current at top of matches bucket %v", got, want)
	}
}

func TestTaskRepo_BreadcrumbSelectorProjectsTaskStateMetadata(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)
	goals := NewTaskGoalRepo(db)

	merged := &models.Task{ProjectID: "default", Title: "selector merged state", Category: models.CategoryCompleted, Priority: 2, Status: models.StatusCompleted}
	goalMet := &models.Task{ProjectID: "default", Title: "selector goal state", Category: models.CategoryCompleted, Priority: 2, Status: models.StatusCompleted}
	for _, task := range []*models.Task{merged, goalMet} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("create %q: %v", task.Title, err)
		}
	}
	if err := repo.UpdateMergeStatus(ctx, merged.ID, models.MergeStatusMerged); err != nil {
		t.Fatalf("mark merged: %v", err)
	}
	if err := goals.CreateOrReplace(ctx, &models.TaskGoal{TaskID: goalMet.ID, GoalID: "goal-met", Objective: "finish", Status: models.TaskGoalStatusAchieved}); err != nil {
		t.Fatalf("create achieved goal: %v", err)
	}

	items, err := repo.ListBreadcrumbSelector(ctx, "default", "selector", "", false, 20)
	if err != nil {
		t.Fatalf("ListBreadcrumbSelector: %v", err)
	}
	byID := make(map[string]models.BreadcrumbSelectorItem, len(items))
	for _, item := range items {
		byID[item.ID] = item
	}
	if got := byID[merged.ID]; got.MergeStatus != models.MergeStatusMerged || got.GoalMet {
		t.Fatalf("merged projection = merge:%q goal:%t, want merged/false", got.MergeStatus, got.GoalMet)
	}
	if got := byID[goalMet.ID]; got.MergeStatus != "" || !got.GoalMet {
		t.Fatalf("goal projection = merge:%q goal:%t, want empty/true", got.MergeStatus, got.GoalMet)
	}
}

func TestTaskRepo_BreadcrumbSelectorScheduleScopeRequiresScheduleRow(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	tasks := NewTaskRepo(db, nil)
	schedules := NewScheduleRepo(db)

	stale := &models.Task{ProjectID: "default", Title: "Stale scheduled selector task", Category: models.CategoryScheduled, Priority: 2, Status: models.StatusCompleted}
	if err := tasks.Create(ctx, stale); err != nil {
		t.Fatal(err)
	}
	live := &models.Task{ProjectID: "default", Title: "Live scheduled selector task", Category: models.CategoryActive, Priority: 2, Status: models.StatusPending}
	if err := tasks.Create(ctx, live); err != nil {
		t.Fatal(err)
	}
	runAt := time.Now().UTC().Add(time.Hour)
	if err := schedules.Create(ctx, &models.Schedule{TaskID: live.ID, RunAt: runAt, RepeatType: models.RepeatOnce, RepeatInterval: 1, Enabled: true, NextRun: &runAt}); err != nil {
		t.Fatal(err)
	}
	ordinary := &models.Task{ProjectID: "default", Title: "Ordinary selector task", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}
	if err := tasks.Create(ctx, ordinary); err != nil {
		t.Fatal(err)
	}

	items, err := tasks.ListBreadcrumbSelector(ctx, "default", "", live.ID, true, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != live.ID {
		t.Fatalf("Unfiltered schedule-scoped selector = %#v, want only task with a live schedule row", items)
	}

	items, err = tasks.ListBreadcrumbSelector(ctx, "default", "selector", live.ID, true, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].ID != live.ID {
		t.Fatalf("search matching current scheduled task must return it: %#v", items)
	}
	items, err = tasks.ListBreadcrumbSelector(ctx, "default", "missing", live.ID, true, 20)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("nonmatching schedule search retained current task: %#v", items)
	}
}

func TestTaskRepo_BreadcrumbSelectorRelevanceAndTieBreakers(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)

	current := &models.Task{ProjectID: "default", Title: "Please deploy current", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}
	exact := &models.Task{ProjectID: "default", Title: "deploy", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}
	prefix := &models.Task{ProjectID: "default", Title: "deploy staging", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}
	contains := &models.Task{ProjectID: "default", Title: "can deploy", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}
	for _, task := range []*models.Task{current, exact, prefix, contains} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("create %q: %v", task.Title, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE tasks SET updated_at = '2026-01-01 00:00:00' WHERE id = ?`, task.ID); err != nil {
			t.Fatalf("set timestamp for %q: %v", task.Title, err)
		}
	}

	items, err := repo.ListBreadcrumbSelector(ctx, "default", "deploy", current.ID, false, 20)
	if err != nil {
		t.Fatalf("ListBreadcrumbSelector relevance: %v", err)
	}
	want := []string{current.ID, exact.ID, prefix.ID, contains.ID}
	if len(items) != len(want) {
		t.Fatalf("relevance result count = %d, want %d: %#v", len(items), len(want), items)
	}
	for i, wantID := range want {
		if items[i].ID != wantID {
			t.Fatalf("relevance item %d = %q, want %q; items=%#v", i, items[i].ID, wantID, items)
		}
	}

	items, err = repo.ListBreadcrumbSelector(ctx, "default", "", "", false, 20)
	if err != nil {
		t.Fatalf("ListBreadcrumbSelector tie-breaker: %v", err)
	}
	gotIDs := make([]string, len(items))
	for i, item := range items {
		gotIDs[i] = item.ID
	}
	wantIDs := []string{current.ID, exact.ID, prefix.ID, contains.ID}
	sort.Strings(wantIDs)
	if !slices.Equal(gotIDs, wantIDs) {
		t.Fatalf("empty-search tie-breaker order = %v, want %v", gotIDs, wantIDs)
	}

	if _, err := db.ExecContext(ctx, `UPDATE tasks SET updated_at = '2027-01-01 00:00:00' WHERE id = ?`, exact.ID); err != nil {
		t.Fatalf("update indexed task: %v", err)
	}
	items, err = repo.ListBreadcrumbSelector(ctx, "default", "", "", false, 20)
	if err != nil {
		t.Fatalf("ListBreadcrumbSelector after update: %v", err)
	}
	if len(items) == 0 || items[0].ID != exact.ID {
		t.Fatalf("updated task order = %#v, want updated task %q first", items, exact.ID)
	}
	if err := repo.Delete(ctx, exact.ID); err != nil {
		t.Fatalf("delete indexed task: %v", err)
	}
	items, err = repo.ListBreadcrumbSelector(ctx, "default", "", "", false, 20)
	if err != nil {
		t.Fatalf("ListBreadcrumbSelector after delete: %v", err)
	}
	for _, item := range items {
		if item.ID == exact.ID {
			t.Fatalf("deleted task remained in selector results: %#v", items)
		}
	}
}

func TestTaskRepo_BreadcrumbSelectorRelevanceTieBreakersByBucket(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)

	type fixture struct {
		task      *models.Task
		updatedAt string
	}
	fixtures := []fixture{
		{task: &models.Task{ProjectID: "default", Title: "current deploy", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}, updatedAt: "2020-01-01 00:00:00"},
		{task: &models.Task{ProjectID: "default", Title: "deploy", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}, updatedAt: "2026-01-04 00:00:00"},
		{task: &models.Task{ProjectID: "default", Title: "Deploy", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}, updatedAt: "2026-01-03 00:00:00"},
		{task: &models.Task{ProjectID: "default", Title: "DEPLOY", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}, updatedAt: "2026-01-03 00:00:00"},
		{task: &models.Task{ProjectID: "default", Title: "deploy staging", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}, updatedAt: "2026-01-02 00:00:00"},
		{task: &models.Task{ProjectID: "default", Title: "Deploy production", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}, updatedAt: "2026-01-01 00:00:00"},
		{task: &models.Task{ProjectID: "default", Title: "DEPLOY canary", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}, updatedAt: "2026-01-01 00:00:00"},
		{task: &models.Task{ProjectID: "default", Title: "can deploy", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}, updatedAt: "2025-12-31 00:00:00"},
		{task: &models.Task{ProjectID: "default", Title: "CAN deploy", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}, updatedAt: "2025-12-30 00:00:00"},
		{task: &models.Task{ProjectID: "default", Title: "release deploy", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusPending}, updatedAt: "2025-12-30 00:00:00"},
	}
	for i := range fixtures {
		if err := repo.Create(ctx, fixtures[i].task); err != nil {
			t.Fatalf("create relevance fixture %d: %v", i, err)
		}
		if _, err := db.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE id = ?`, fixtures[i].updatedAt, fixtures[i].task.ID); err != nil {
			t.Fatalf("set relevance timestamp %d: %v", i, err)
		}
	}

	sortIDs := func(tasks ...*models.Task) []string {
		ids := make([]string, 0, len(tasks))
		for _, task := range tasks {
			ids = append(ids, task.ID)
		}
		sort.Strings(ids)
		return ids
	}
	exactTie := sortIDs(fixtures[2].task, fixtures[3].task)
	prefixTie := sortIDs(fixtures[5].task, fixtures[6].task)
	containsTie := sortIDs(fixtures[8].task, fixtures[9].task)
	want := append([]string{fixtures[0].task.ID, fixtures[1].task.ID}, exactTie...)
	want = append(want, fixtures[4].task.ID)
	want = append(want, prefixTie...)
	want = append(want, fixtures[7].task.ID)
	want = append(want, containsTie...)

	items, err := repo.ListBreadcrumbSelector(ctx, "default", "deploy", fixtures[0].task.ID, false, 20)
	if err != nil {
		t.Fatalf("ListBreadcrumbSelector relevance tie breakers: %v", err)
	}
	got := make([]string, len(items))
	for i, item := range items {
		got[i] = item.ID
	}
	if !slices.Equal(got, want) {
		t.Fatalf("relevance order = %v, want current/exact/prefix/contains buckets with updated_at DESC, id ASC ties = %v", got, want)
	}
}

func TestTaskRepo_BreadcrumbSelectorEmptySearchUsesDiscoveryOrderIndex(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := context.Background()
	repo := NewTaskRepo(db, nil)

	planRows, err := db.QueryContext(ctx, `EXPLAIN QUERY PLAN `+breadcrumbSelectorRecencyQuery, "default", false, "missing-current", 20)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer planRows.Close()
	var details []string
	for planRows.Next() {
		var id, parent, unused int
		var detail string
		if err := planRows.Scan(&id, &parent, &unused, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		details = append(details, detail)
	}
	if err := planRows.Err(); err != nil {
		t.Fatalf("iterate query plan: %v", err)
	}
	plan := strings.Join(details, "\n")
	if !strings.Contains(plan, "idx_tasks_discovery_order") || strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("empty-search recency plan = %s, want discovery-order index without temporary sort", plan)
	}

	items, err := repo.ListBreadcrumbSelector(ctx, "default", "", "", false, 20)
	if err != nil {
		t.Fatalf("ListBreadcrumbSelector: %v", err)
	}
	if len(items) > 20 {
		t.Fatalf("empty-search result count = %d, want at most 20", len(items))
	}
}

func TestTaskRepo_GetDetailActionMetadataUsesCompactProjection(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Large Detail Actions Task",
		Category:  models.CategoryActive,
		Priority:  3,
		Prompt:    strings.Repeat("prompt-payload", 4096),
		Status:    models.StatusRunning,
	}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatalf("Create: %v", err)
	}
	largeChainConfig := strings.Repeat("chain-payload", 4096)
	largeSwarmConfig := strings.Repeat("swarm-payload", 4096)
	if _, err := db.ExecContext(ctx, `UPDATE tasks
		SET chain_config = ?, swarm_config = ?, worktree_path = ?, merge_status = ?, base_branch = ?
		WHERE id = ?`, largeChainConfig, largeSwarmConfig, "/private/worktree", models.MergeStatusPending, "main", task.ID); err != nil {
		t.Fatalf("seed large task detail fields: %v", err)
	}

	got, err := repo.GetDetailActionMetadata(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetDetailActionMetadata: %v", err)
	}
	if got == nil || got.ID != task.ID || got.Status != task.Status {
		t.Fatalf("compact detail action metadata = %+v, want id=%q status=%q", got, task.ID, task.Status)
	}

	full, err := repo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if full.Prompt != task.Prompt || full.ChainConfig != largeChainConfig || full.SwarmConfig != largeSwarmConfig || full.WorktreePath != "/private/worktree" || full.MergeStatus != models.MergeStatusPending || full.BaseBranch != "main" {
		t.Fatalf("full task hydration did not preserve detail fields: prompt=%d chain=%d swarm=%d worktree=%q merge=%q base=%q", len(full.Prompt), len(full.ChainConfig), len(full.SwarmConfig), full.WorktreePath, full.MergeStatus, full.BaseBranch)
	}
}

func TestTaskRepo_GetDetailActionMetadataQueryPlanUsesTaskID(t *testing.T) {
	db := testutil.NewTestDB(t)
	rows, err := db.Query(`EXPLAIN QUERY PLAN SELECT `+taskDetailActionMetadataColumns+` FROM tasks WHERE id = ?`, "task-id")
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()

	var details []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate query plan: %v", err)
	}
	plan := strings.Join(details, "\n")
	if !strings.Contains(plan, "SEARCH tasks") || !strings.Contains(plan, "id=?") || strings.Contains(plan, "SCAN tasks") || strings.Contains(plan, "USE TEMP B-TREE") {
		t.Fatalf("detail action metadata query plan = %s, want indexed tasks.id lookup without scan or sort", plan)
	}
}

const (
	taskDetailActionPromptBytes = 4 * 1024 * 1024
	taskDetailActionConfigBytes = 1 * 1024 * 1024
)

type taskDetailActionMetadataFixture struct {
	connections *database.Connections
	repo        *TaskRepo
	taskID      string
}

func newTaskDetailActionMetadataFixture(tb testing.TB) *taskDetailActionMetadataFixture {
	tb.Helper()
	connections, err := database.NewReadWrite(filepath.Join(tb.TempDir(), "task-detail-actions-projection.db"))
	if err != nil {
		tb.Fatalf("open production-topology database: %v", err)
	}
	tb.Cleanup(func() {
		if err := connections.Close(); err != nil {
			tb.Errorf("close production-topology database: %v", err)
		}
	})
	if connections.Reader == connections.Writer || connections.Reader.Stats().MaxOpenConnections != 1 || connections.Writer.Stats().MaxOpenConnections != 1 {
		tb.Fatalf("task detail action fixture must use production 1W + 1R topology: reader=%p writer=%p reader_max=%d writer_max=%d",
			connections.Reader, connections.Writer, connections.Reader.Stats().MaxOpenConnections, connections.Writer.Stats().MaxOpenConnections)
	}
	unregister := RegisterDedicatedWriter(connections.Reader, connections.Writer)
	tb.Cleanup(unregister)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Detail Actions Production Projection",
		Category:  models.CategoryActive,
		Priority:  2,
		Prompt:    strings.Repeat("p", taskDetailActionPromptBytes),
		Status:    models.StatusCompleted,
	}
	repo := NewTaskRepo(connections.Reader, nil)
	if err := repo.Create(context.Background(), task); err != nil {
		tb.Fatalf("create production-shaped task: %v", err)
	}
	if _, err := connections.Writer.ExecContext(context.Background(), `UPDATE tasks SET chain_config = ?, swarm_config = ? WHERE id = ?`, strings.Repeat("c", taskDetailActionConfigBytes), strings.Repeat("s", taskDetailActionConfigBytes), task.ID); err != nil {
		tb.Fatalf("seed production-shaped task configs: %v", err)
	}

	return &taskDetailActionMetadataFixture{connections: connections, repo: repo, taskID: task.ID}
}

func (fixture *taskDetailActionMetadataFixture) getDetailActionMetadata() error {
	_, err := fixture.repo.GetDetailActionMetadata(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), fixture.taskID)
	return err
}

func BenchmarkTaskRepo_GetDetailActionMetadataProjection(b *testing.B) {
	fixture := newTaskDetailActionMetadataFixture(b)
	b.Run("detail_action_metadata", func(b *testing.B) {
		b.ReportAllocs()
		b.ReportMetric(0, "task_text_bytes_scanned/op")
		for i := 0; i < b.N; i++ {
			if err := fixture.getDetailActionMetadata(); err != nil {
				b.Fatalf("load task metadata: %v", err)
			}
		}
	})
}

func TestTaskRepo_GetThreadRenderMetadataUsesCompactProjection(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Large Thread Metadata Task",
		Category:  models.CategoryActive,
		Priority:  3,
		Prompt:    strings.Repeat("prompt-payload", 4096),
		Status:    models.StatusRunning,
	}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatalf("Create: %v", err)
	}
	largeChainConfig := strings.Repeat("chain-payload", 4096)
	largeSwarmConfig := strings.Repeat("swarm-payload", 4096)
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET chain_config = ?, swarm_config = ? WHERE id = ?`, largeChainConfig, largeSwarmConfig, task.ID); err != nil {
		t.Fatalf("seed large task configs: %v", err)
	}

	got, err := repo.GetThreadRenderMetadata(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetThreadRenderMetadata: %v", err)
	}
	if got == nil {
		t.Fatal("expected task metadata, got nil")
	}
	if got.ID != task.ID || got.ProjectID != task.ProjectID || got.Category != task.Category || got.Status != task.Status {
		t.Fatalf("unexpected compact metadata: %+v", got)
	}
	if got.Title != "" || got.Priority != 0 || got.Prompt != "" || got.ChainConfig != "" || got.SwarmConfig != "" {
		t.Fatalf("compact metadata carried omitted full-detail fields: title=%q priority=%d prompt=%d chain=%d swarm=%d",
			got.Title, got.Priority, len(got.Prompt), len(got.ChainConfig), len(got.SwarmConfig))
	}

	full, err := repo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if len(full.Prompt) != len(task.Prompt) || full.ChainConfig != largeChainConfig || full.SwarmConfig != largeSwarmConfig {
		t.Fatalf("full task hydration did not preserve payloads: prompt=%d chain=%d swarm=%d", len(full.Prompt), len(full.ChainConfig), len(full.SwarmConfig))
	}
}

func TestTaskRepo_GetThreadRenderMetadataQueryPlanUsesTaskID(t *testing.T) {
	db := testutil.NewTestDB(t)
	rows, err := db.Query(`EXPLAIN QUERY PLAN SELECT `+taskThreadRenderMetadataColumns+` FROM tasks WHERE id = ?`, "task-id")
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate query plan: %v", err)
	}
	plan := strings.Join(details, "\n")
	if !strings.Contains(plan, "SEARCH tasks") || !strings.Contains(plan, "id=?") {
		t.Fatalf("thread metadata query plan = %s, want indexed tasks.id lookup", plan)
	}
}

func BenchmarkTaskRepo_GetThreadRenderMetadataProjection(b *testing.B) {
	db := testutil.NewTestDB(b)
	repo := NewTaskRepo(db, nil)
	ctx := context.Background()
	task := &models.Task{ProjectID: "default", Title: "Thread Metadata Benchmark", Category: models.CategoryActive, Priority: 2, Prompt: strings.Repeat("prompt", 128*1024), Status: models.StatusRunning}
	if err := repo.Create(ctx, task); err != nil {
		b.Fatalf("Create: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET chain_config = ?, swarm_config = ? WHERE id = ?`, strings.Repeat("chain", 128*1024), strings.Repeat("swarm", 128*1024), task.ID); err != nil {
		b.Fatalf("seed large configs: %v", err)
	}
	b.ReportMetric(0, "task_payload_bytes_scanned/op")
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := repo.GetThreadRenderMetadata(ctx, task.ID); err != nil {
			b.Fatalf("projection: %v", err)
		}
	}
}

func TestTaskRepo_CreateAndGetByID(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Test Task",
		Category:  models.CategoryActive,
		Priority:  1,
		Prompt:    "Do something",
		Status:    models.StatusPending,
	}

	if err := repo.Create(ctx, task); err != nil {
		t.Fatalf("Create: %v", err)
	}
	if task.ID == "" {
		t.Fatal("expected ID to be set")
	}

	got, err := repo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got == nil {
		t.Fatal("expected task, got nil")
	}
	if got.Title != "Test Task" {
		t.Errorf("expected Title=Test Task, got %q", got.Title)
	}
	if got.Category != models.CategoryActive {
		t.Errorf("expected Category=active, got %q", got.Category)
	}
	if got.Status != models.StatusPending {
		t.Errorf("expected Status=pending, got %q", got.Status)
	}
}

func TestTaskRepo_ListByProject(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active 1", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active 2", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Backlog 1", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"})

	all, err := repo.ListByProject(ctx, "default", "")
	if err != nil {
		t.Fatalf("ListByProject all: %v", err)
	}
	if len(all) != 3 {
		t.Errorf("expected 3 tasks, got %d", len(all))
	}

	active, err := repo.ListByProject(ctx, "default", "active")
	if err != nil {
		t.Fatalf("ListByProject active: %v", err)
	}
	if len(active) != 2 {
		t.Errorf("expected 2 active tasks, got %d", len(active))
	}

	backlog, _ := repo.ListByProject(ctx, "default", "backlog")
	if len(backlog) != 1 {
		t.Errorf("expected 1 backlog task, got %d", len(backlog))
	}
}

func TestTaskRepo_ListByProject_SetsHasGoalForActiveGoal(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	goalRepo := NewTaskGoalRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	withGoal := &models.Task{ProjectID: "default", Title: "With Goal", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	withoutGoal := &models.Task{ProjectID: "default", Title: "Without Goal", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	if err := repo.Create(ctx, withGoal); err != nil {
		t.Fatalf("create with goal task: %v", err)
	}
	if err := repo.Create(ctx, withoutGoal); err != nil {
		t.Fatalf("create without goal task: %v", err)
	}
	if err := goalRepo.CreateOrReplace(ctx, &models.TaskGoal{TaskID: withGoal.ID, GoalID: "goal-1", Objective: "finish", Status: models.TaskGoalStatusActive}); err != nil {
		t.Fatalf("create goal: %v", err)
	}

	tasks, err := repo.ListByProject(ctx, "default", "backlog")
	if err != nil {
		t.Fatalf("ListByProject: %v", err)
	}
	var seenWithGoal, seenWithoutGoal bool
	for _, task := range tasks {
		switch task.ID {
		case withGoal.ID:
			seenWithGoal = task.HasGoal
		case withoutGoal.ID:
			seenWithoutGoal = task.HasGoal
		}
	}
	if !seenWithGoal {
		t.Fatalf("expected task with active goal to have HasGoal=true")
	}
	if seenWithoutGoal {
		t.Fatalf("expected task without goal to have HasGoal=false")
	}

	if err := goalRepo.Clear(ctx, withGoal.ID, "done"); err != nil {
		t.Fatalf("clear goal: %v", err)
	}
	tasks, err = repo.ListByProject(ctx, "default", "backlog")
	if err != nil {
		t.Fatalf("ListByProject after clear: %v", err)
	}
	for _, task := range tasks {
		if task.ID == withGoal.ID && task.HasGoal {
			t.Fatalf("expected cleared goal to hide HasGoal badge")
		}
	}
}

func TestTaskRepo_ListBoardByProject_ProjectsGoalMetState(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	goalRepo := NewTaskGoalRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	activeGoal := &models.Task{ProjectID: "default", Title: "Active Goal", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p"}
	metGoal := &models.Task{ProjectID: "default", Title: "Met Goal", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p"}
	withoutGoal := &models.Task{ProjectID: "default", Title: "Without Goal", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p"}
	for _, task := range []*models.Task{activeGoal, metGoal, withoutGoal} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("create task %q: %v", task.Title, err)
		}
	}
	if err := goalRepo.CreateOrReplace(ctx, &models.TaskGoal{TaskID: activeGoal.ID, GoalID: "goal-active", Objective: "finish", Status: models.TaskGoalStatusActive}); err != nil {
		t.Fatalf("create active goal: %v", err)
	}
	if err := goalRepo.CreateOrReplace(ctx, &models.TaskGoal{TaskID: metGoal.ID, GoalID: "goal-met", Objective: "finish", Status: models.TaskGoalStatusAchieved}); err != nil {
		t.Fatalf("create met goal: %v", err)
	}

	tasks, err := repo.ListBoardByProjectWithCategorySorts(ctx, "default", "completed", "", "")
	if err != nil {
		t.Fatalf("ListBoardByProjectWithCategorySorts: %v", err)
	}
	byID := make(map[string]models.Task, len(tasks))
	for _, task := range tasks {
		byID[task.ID] = task
	}
	if got := byID[activeGoal.ID]; !got.HasGoal || got.GoalMet {
		t.Fatalf("active goal projection = HasGoal %t GoalMet %t, want true/false", got.HasGoal, got.GoalMet)
	}
	if got := byID[metGoal.ID]; !got.HasGoal || !got.GoalMet {
		t.Fatalf("met goal projection = HasGoal %t GoalMet %t, want true/true", got.HasGoal, got.GoalMet)
	}
	if got := byID[withoutGoal.ID]; got.HasGoal || got.GoalMet {
		t.Fatalf("missing goal projection = HasGoal %t GoalMet %t, want false/false", got.HasGoal, got.GoalMet)
	}
}

func TestTaskRepo_ListByProject_OrderingFIFO(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create tasks with the same priority to test FIFO ordering by created_at
	task1 := &models.Task{ProjectID: "default", Title: "First Task", Category: models.CategoryActive, Priority: 1, Status: models.StatusPending, Prompt: "p"}
	task2 := &models.Task{ProjectID: "default", Title: "Second Task", Category: models.CategoryActive, Priority: 1, Status: models.StatusPending, Prompt: "p"}
	task3 := &models.Task{ProjectID: "default", Title: "Third Task", Category: models.CategoryActive, Priority: 1, Status: models.StatusPending, Prompt: "p"}

	repo.Create(ctx, task1)
	repo.Create(ctx, task2)
	repo.Create(ctx, task3)

	tasks, err := repo.ListByProject(ctx, "default", "active")
	if err != nil {
		t.Fatalf("ListByProject: %v", err)
	}
	if len(tasks) != 3 {
		t.Fatalf("expected 3 tasks, got %d", len(tasks))
	}

	if tasks[0].Title != "First Task" {
		t.Errorf("expected first task to be 'First Task', got %q", tasks[0].Title)
	}
	if tasks[1].Title != "Second Task" {
		t.Errorf("expected second task to be 'Second Task', got %q", tasks[1].Title)
	}
	if tasks[2].Title != "Third Task" {
		t.Errorf("expected third task to be 'Third Task', got %q", tasks[2].Title)
	}

	if tasks[0].CreatedAt.After(tasks[1].CreatedAt) {
		t.Error("expected tasks[0].CreatedAt <= tasks[1].CreatedAt")
	}
	if tasks[1].CreatedAt.After(tasks[2].CreatedAt) {
		t.Error("expected tasks[1].CreatedAt <= tasks[2].CreatedAt")
	}
}

func TestTaskRepo_ListActivePendingAdmissionsUsesCompactProjection(t *testing.T) {
	db, counter := testutil.NewStatementCountingTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	largePrompt := strings.Repeat("prompt payload ", 4096)
	largeChainConfig := strings.Repeat("chain payload ", 2048)
	largeSwarmConfig := strings.Repeat("swarm payload ", 2048)
	task := &models.Task{
		ProjectID:         "default",
		Title:             "Compact active admission",
		Category:          models.CategoryActive,
		Priority:          4,
		Status:            models.StatusPending,
		Prompt:            largePrompt,
		ChainConfig:       largeChainConfig,
		SwarmRole:         models.SwarmRoleParent,
		SwarmConfig:       largeSwarmConfig,
		WorktreePath:      "/tmp/compact-admission-worktree",
		WorktreeBranch:    "task/compact-admission",
		MergeTargetBranch: "main",
	}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}

	counter.Reset()
	counter.SetEnabled(true)
	admissions, err := repo.ListActivePendingAdmissions(ctx)
	counter.SetEnabled(false)
	if err != nil {
		t.Fatalf("ListActivePendingAdmissions: %v", err)
	}
	if len(admissions) != 1 {
		t.Fatalf("expected one admission, got %d", len(admissions))
	}
	admission := admissions[0]
	if admission.ID != task.ID || admission.ProjectID != task.ProjectID || admission.Title != task.Title || admission.Category != task.Category || admission.Priority != task.Priority || admission.Status != task.Status || admission.SwarmRole != task.SwarmRole {
		t.Fatalf("unexpected admission fields: %#v", admission)
	}

	statements := counter.Statements()
	if len(statements) != 1 {
		t.Fatalf("expected one admission query, got %d: %#v", len(statements), statements)
	}
	query := strings.ToLower(statements[0])
	const expectedProjection = "select id, project_id, title, category, priority, status, agent_id, agent_definition_id, parent_task_id, swarm_role"
	if !strings.Contains(query, expectedProjection) {
		t.Fatalf("admission query did not use the compact projection: %s", statements[0])
	}
	projection := strings.SplitN(query, " from ", 2)[0]
	for _, forbidden := range []string{"prompt", "chain_config", "swarm_config", "worktree_path", "worktree_branch", "merge_target_branch", "created_at", "updated_at", "completed_at"} {
		if strings.Contains(projection, forbidden) {
			t.Fatalf("admission query selected execution/detail column %q: %s", forbidden, statements[0])
		}
	}

	full, err := repo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if full == nil || full.Prompt != largePrompt || full.ChainConfig != largeChainConfig || full.SwarmConfig != largeSwarmConfig || full.WorktreePath != task.WorktreePath {
		t.Fatalf("authoritative task read did not preserve full payload: %#v", full)
	}
}

func TestTaskRepo_ListActivePendingAdmissionsEmptyResult(t *testing.T) {
	db, counter := testutil.NewStatementCountingTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := context.Background()

	counter.Reset()
	counter.SetEnabled(true)
	admissions, err := repo.ListActivePendingAdmissions(ctx)
	counter.SetEnabled(false)
	if err != nil {
		t.Fatalf("ListActivePendingAdmissions: %v", err)
	}
	if len(admissions) != 0 {
		t.Fatalf("expected no active pending admissions, got %#v", admissions)
	}
	if statements := counter.Statements(); len(statements) != 1 {
		t.Fatalf("expected one bounded empty-result query, got %d: %#v", len(statements), statements)
	}
}

func TestTaskRepo_ListActivePendingAdmissionsPreservesEligibilityAndOrder(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	inputRepo := NewThreadInputRepo(db)
	execRepo := NewExecutionRepo(db)
	projectRepo := NewProjectRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	foreignProject := &models.Project{Name: "Foreign admission project", RepoPath: t.TempDir()}
	if err := projectRepo.Create(ctx, foreignProject); err != nil {
		t.Fatalf("create foreign project: %v", err)
	}

	first := &models.Task{ProjectID: "default", Title: "highest priority", Category: models.CategoryActive, Priority: 4, Status: models.StatusPending, Prompt: "first"}
	second := &models.Task{ProjectID: "default", Title: "same priority earlier display", Category: models.CategoryActive, Priority: 3, Status: models.StatusPending, Prompt: "second"}
	third := &models.Task{ProjectID: "default", Title: "same priority later display", Category: models.CategoryActive, Priority: 3, Status: models.StatusPending, Prompt: "third"}
	for _, task := range []*models.Task{first, second, third} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("create eligible task %q: %v", task.Title, err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET display_order = CASE title WHEN ? THEN 2 WHEN ? THEN 1 ELSE display_order END WHERE id IN (?, ?)`, second.Title, third.Title, second.ID, third.ID); err != nil {
		t.Fatalf("set display order: %v", err)
	}
	foreign := &models.Task{ProjectID: foreignProject.ID, Title: "foreign project eligible", Category: models.CategoryActive, Priority: 5, Status: models.StatusPending, Prompt: "foreign"}
	if err := repo.Create(ctx, foreign); err != nil {
		t.Fatalf("create foreign eligible task: %v", err)
	}
	createdEarlier := &models.Task{ProjectID: "default", Title: "same priority earlier created", Category: models.CategoryActive, Priority: 2, Status: models.StatusPending, Prompt: "earlier"}
	createdLater := &models.Task{ProjectID: "default", Title: "same priority later created", Category: models.CategoryActive, Priority: 2, Status: models.StatusPending, Prompt: "later"}
	for _, task := range []*models.Task{createdEarlier, createdLater} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("create created-at ordering task %q: %v", task.Title, err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET created_at = CASE title WHEN ? THEN ? WHEN ? THEN ? ELSE created_at END WHERE id IN (?, ?)`,
		createdEarlier.Title, "2020-01-01 00:00:00", createdLater.Title, "2021-01-01 00:00:00", createdEarlier.ID, createdLater.ID); err != nil {
		t.Fatalf("set created-at ordering: %v", err)
	}

	backlog := &models.Task{ProjectID: "default", Title: "backlog", Category: models.CategoryBacklog, Priority: 4, Status: models.StatusPending, Prompt: "excluded"}
	running := &models.Task{ProjectID: "default", Title: "running", Category: models.CategoryActive, Priority: 4, Status: models.StatusRunning, Prompt: "excluded"}
	queuedExecution := &models.Task{ProjectID: "default", Title: "queued execution", Category: models.CategoryActive, Priority: 4, Status: models.StatusPending, Prompt: "excluded"}
	runningExecution := &models.Task{ProjectID: "default", Title: "running execution", Category: models.CategoryActive, Priority: 4, Status: models.StatusPending, Prompt: "excluded"}
	pendingInput := &models.Task{ProjectID: "default", Title: "pending input", Category: models.CategoryActive, Priority: 4, Status: models.StatusPending, Prompt: "excluded"}
	for _, task := range []*models.Task{backlog, running, queuedExecution, runningExecution, pendingInput} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("create excluded task %q: %v", task.Title, err)
		}
	}
	queuedExec := &models.Execution{TaskID: queuedExecution.ID, Status: models.ExecQueued, PromptSent: "queued"}
	if err := execRepo.Create(ctx, queuedExec); err != nil {
		t.Fatalf("create queued execution: %v", err)
	}
	runningExec := &models.Execution{TaskID: runningExecution.ID, Status: models.ExecRunning, PromptSent: "running"}
	if err := execRepo.Create(ctx, runningExec); err != nil {
		t.Fatalf("create running execution: %v", err)
	}
	prior := &models.Execution{TaskID: pendingInput.ID, Status: models.ExecCompleted, PromptSent: "prior"}
	if err := execRepo.Create(ctx, prior); err != nil {
		t.Fatalf("create prior execution: %v", err)
	}
	queuedInput := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: pendingInput.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "follow-up"}
	if err := inputRepo.CreateQueued(ctx, queuedInput); err != nil {
		t.Fatalf("create pending input: %v", err)
	}

	reserved := &models.Task{ProjectID: "default", Title: "reserved", Category: models.CategoryActive, Priority: 4, Status: models.StatusPending, Prompt: "excluded"}
	if err := repo.Create(ctx, reserved); err != nil {
		t.Fatalf("create reserved task: %v", err)
	}
	reservationStatements := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO automations (id, project_id, stable_key, name) VALUES ('admission-projection-auto', 'default', 'admission-projection-auto', 'Admission projection')`, nil},
		{`INSERT INTO automation_versions (id, project_id, automation_id, version, adapter_key) VALUES ('admission-projection-version', 'default', 'admission-projection-auto', 1, 'test')`, nil},
		{`INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role) VALUES ('admission-projection-node', 'default', 'admission-projection-auto', 'admission-projection-version', 'trigger', 'Trigger', 'trigger', 'trigger')`, nil},
		{`INSERT INTO automation_invocations (id, project_id, automation_id, version_id, trigger_node_id, trigger_resource_type, trigger_resource_id, occurrence_key) VALUES ('admission-projection-invocation', 'default', 'admission-projection-auto', 'admission-projection-version', 'admission-projection-node', 'schedule', 'fixture', 'fixture')`, nil},
		{`INSERT INTO automation_dispatch_outbox (id, invocation_id, task_id) VALUES ('admission-projection-dispatch', 'admission-projection-invocation', ?)`, []any{reserved.ID}},
		{`INSERT INTO automation_task_run_reservations (task_id, dispatch_id, project_id) VALUES (?, 'admission-projection-dispatch', 'default')`, []any{reserved.ID}},
	}
	for _, statement := range reservationStatements {
		if _, err := db.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatalf("create reservation fixture: %v", err)
		}
	}

	admissions, err := repo.ListActivePendingAdmissions(ctx)
	if err != nil {
		t.Fatalf("ListActivePendingAdmissions: %v", err)
	}
	if len(admissions) != 6 {
		t.Fatalf("expected six eligible admissions, got %d: %#v", len(admissions), admissions)
	}
	gotTitles := []string{admissions[0].Title, admissions[1].Title, admissions[2].Title, admissions[3].Title, admissions[4].Title, admissions[5].Title}
	wantTitles := []string{foreign.Title, first.Title, third.Title, second.Title, createdEarlier.Title, createdLater.Title}
	for i := range wantTitles {
		if gotTitles[i] != wantTitles[i] {
			t.Errorf("admission %d: got %q, want %q (all=%#v)", i, gotTitles[i], wantTitles[i], gotTitles)
		}
	}
}

const (
	activeAdmissionOrderIndexName = "idx_tasks_active_pending_admission_order"
)

type activeAdmissionProductionFixture struct {
	writer  *sql.DB
	counter *testutil.SQLStatementCounter
	repo    *TaskRepo
}

func TestTaskRepo_ListActivePendingAdmissionsQueryPlanUsesOrderIndex(t *testing.T) {
	reader, writer, _ := testutil.NewFileBackedSplitStatementCountingTestDB(t)
	unregister := RegisterDedicatedWriter(reader, writer)
	t.Cleanup(unregister)

	rows, err := reader.QueryContext(context.Background(), "EXPLAIN QUERY PLAN "+activeTaskAdmissionQuery)
	if err != nil {
		t.Fatalf("EXPLAIN QUERY PLAN: %v", err)
	}
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		if err := rows.Scan(&id, &parent, &notUsed, &detail); err != nil {
			t.Fatalf("scan query plan: %v", err)
		}
		details = append(details, detail)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate query plan: %v", err)
	}
	plan := strings.Join(details, "\n")
	if !strings.Contains(plan, activeAdmissionOrderIndexName) || strings.Contains(plan, "USE TEMP B-TREE FOR ORDER BY") {
		t.Fatalf("active admission query plan = %s, want %s without temporary order B-tree", plan, activeAdmissionOrderIndexName)
	}
}

func TestTaskRepo_ListActivePendingAdmissionsLargeBacklogHasEmptyResult(t *testing.T) {
	fixture := newActiveAdmissionProductionFixture(t, 10000, false)
	ctx := context.Background()
	if _, err := fixture.writer.ExecContext(ctx, `UPDATE tasks SET category = 'backlog' WHERE id LIKE 'scheduler-admission-%'`); err != nil {
		t.Fatalf("remove active candidates: %v", err)
	}

	admissions, err := fixture.repo.ListActivePendingAdmissions(ctx)
	if err != nil {
		t.Fatalf("ListActivePendingAdmissions: %v", err)
	}
	if len(admissions) != 0 {
		t.Fatalf("large backlog admissions = %#v, want empty result", admissions)
	}
}

func BenchmarkTaskRepo_ListActivePendingAdmissionsProduction(b *testing.B) {
	for _, size := range []int{20, 1000, 10000, 50000} {
		for _, mixed := range []bool{false, true} {
			fixtureName := "one_eligible"
			if mixed {
				fixtureName = "mixed_eligibility"
			}
			b.Run(fmt.Sprintf("%s/%d/order_covering", fixtureName, size), func(b *testing.B) {
				fixture := newActiveAdmissionProductionFixture(b, size, mixed)
				load := func() ([]persistence.ActiveTaskAdmission, error) {
					return fixture.repo.ListActivePendingAdmissions(context.Background())
				}
				wantRows := 1
				if mixed {
					wantRows = size/4 - size/8
				}
				for range 2 {
					admissions, err := load()
					if err != nil || len(admissions) != wantRows {
						b.Fatalf("warm admission query returned %d rows with error %v, want %d", len(admissions), err, wantRows)
					}
				}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					admissions, err := load()
					if err != nil {
						b.Fatalf("admission query: %v", err)
					}
					if len(admissions) != wantRows {
						b.Fatalf("admission rows = %d, want %d", len(admissions), wantRows)
					}
				}
				b.StopTimer()
				b.ReportMetric(float64(wantRows), "returned_rows/op")
				b.ReportMetric(1, "sql_statements/op")
			})
		}
	}
}

func newActiveAdmissionProductionFixture(tb testing.TB, total int, mixed bool) *activeAdmissionProductionFixture {
	tb.Helper()
	reader, writer, counter := testutil.NewFileBackedSplitStatementCountingTestDB(tb)
	unregister := RegisterDedicatedWriter(reader, writer)
	tb.Cleanup(unregister)

	mixedValue := 0
	if mixed {
		mixedValue = 1
	}
	_, err := writer.ExecContext(context.Background(), `WITH RECURSIVE task_numbers(n) AS (
			SELECT 1
			UNION ALL
			SELECT n + 1 FROM task_numbers WHERE n < ?
		)
		INSERT INTO tasks (id, project_id, title, category, priority, status, prompt, display_order, created_at, updated_at)
		SELECT printf('scheduler-admission-%d', n), 'default', printf('Scheduler admission %d', n),
			CASE WHEN ? = 1
				THEN CASE WHEN n % 4 = 0 THEN 'active' ELSE 'backlog' END
				ELSE CASE WHEN n = 1 THEN 'active' ELSE 'backlog' END END,
			CASE WHEN ? = 1 THEN n % 5 ELSE 1 END,
			CASE WHEN ? = 1 AND n % 8 = 0 THEN 'running' ELSE 'pending' END,
			'', n,
			datetime('2020-01-01', printf('+%d seconds', n)),
			datetime('2020-01-01', printf('+%d seconds', n))
		FROM task_numbers`, total, mixedValue, mixedValue, mixedValue)
	if err != nil {
		tb.Fatalf("seed %d-task admission fixture: %v", total, err)
	}
	return &activeAdmissionProductionFixture{
		writer:  writer,
		counter: counter,
		repo:    NewTaskRepo(reader, nil),
	}
}

// TestTaskRepo_ListByCategory_WithChainConfig verifies ListByCategory correctly
// scans parent_task_id and chain_config columns.
func TestTaskRepo_ListByCategory_WithChainConfig(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID:   "default",
		Title:       "Chained Backlog Task",
		Category:    models.CategoryBacklog,
		Status:      models.StatusPending,
		Prompt:      "test",
		ChainConfig: `{"enabled":true,"trigger":"on_completion"}`,
	}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatalf("Create: %v", err)
	}

	tasks, err := repo.ListByCategory(ctx, models.CategoryBacklog)
	if err != nil {
		t.Fatalf("ListByCategory: %v", err)
	}
	if len(tasks) != 1 {
		t.Fatalf("expected 1 task, got %d", len(tasks))
	}
	if tasks[0].ChainConfig != `{"enabled":true,"trigger":"on_completion"}` {
		t.Errorf("expected ChainConfig preserved, got %q", tasks[0].ChainConfig)
	}
}

func TestTaskRepo_MoveTasksToActiveLaneRejectsStaleLifecycleState(t *testing.T) {
	ctx := persistence.WithServerMaintenance(context.Background())
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	first := &models.Task{ProjectID: "default", Title: "Stale first card", Category: models.CategoryBacklog, Status: models.StatusPending}
	second := &models.Task{ProjectID: "default", Title: "Stale second card", Category: models.CategoryBacklog, Status: models.StatusPending}
	for _, task := range []*models.Task{first, second} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.UpdateStatus(ctx, second.ID, models.StatusCompleted); err != nil {
		t.Fatal(err)
	}

	_, err := repo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{
		{ID: first.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending},
		{ID: second.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending},
	}, models.StatusRunning)
	if !errors.Is(err, persistence.ErrActiveLaneTaskChanged) {
		t.Fatalf("MoveTasksToActiveLane error = %v, want ErrActiveLaneTaskChanged", err)
	}
	loaded, loadErr := repo.GetByID(ctx, first.ID)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if loaded.Category != models.CategoryBacklog || loaded.Status != models.StatusPending {
		t.Fatalf("first task changed despite stale second task: %#v", loaded)
	}
}

func TestTaskRepo_MoveTasksToActiveLaneRejectsGroupedLifecycleOwnedTask(t *testing.T) {
	ctx := persistence.WithServerMaintenance(context.Background())
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ordinary := &models.Task{ProjectID: "default", Title: "Ordinary grouped card", Category: models.CategoryBacklog, Status: models.StatusPending}
	parent := &models.Task{ProjectID: "default", Title: "Swarm parent grouped card", Category: models.CategoryBacklog, Status: models.StatusPending, SwarmRole: models.SwarmRoleParent}
	for _, task := range []*models.Task{ordinary, parent} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	}

	_, err := repo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{
		{ID: ordinary.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending},
		{ID: parent.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending},
	}, models.StatusRunning)
	if !errors.Is(err, persistence.ErrActiveLaneLifecycleOwned) {
		t.Fatalf("MoveTasksToActiveLane error = %v, want ErrActiveLaneLifecycleOwned", err)
	}
	loaded, loadErr := repo.GetByID(ctx, ordinary.ID)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if loaded.Category != models.CategoryBacklog || loaded.Status != models.StatusPending {
		t.Fatalf("ordinary task changed despite lifecycle-owned group member: %#v", loaded)
	}
}

func TestTaskRepo_MoveTasksToActiveLaneRunningDestinationNoOp(t *testing.T) {
	ctx := persistence.WithServerMaintenance(context.Background())
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	task := &models.Task{ProjectID: "default", Title: "Already running destination card", Category: models.CategoryActive, Status: models.StatusRunning, DisplayOrder: 4}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	if _, err := execBoundSQLite(ctx, db, `UPDATE tasks SET display_order = 4 WHERE id = ?`, task.ID); err != nil {
		t.Fatal(err)
	}

	moved, err := repo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryActive, ExpectedStatus: models.StatusRunning}}, models.StatusRunning)
	if err != nil {
		t.Fatal(err)
	}
	if len(moved) != 0 {
		t.Fatalf("already-running destination card returned as newly moved: %#v", moved)
	}
	var reservations int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM executions WHERE task_id = ? AND status = 'queued' AND is_followup = 0`, task.ID).Scan(&reservations); err != nil {
		t.Fatal(err)
	}
	if reservations != 0 {
		t.Fatalf("already-running destination card created %d reservations", reservations)
	}
	loaded, loadErr := repo.GetByID(ctx, task.ID)
	if loadErr != nil {
		t.Fatal(loadErr)
	}
	if loaded.DisplayOrder != 4 {
		t.Fatalf("already-running destination card reordered to %d", loaded.DisplayOrder)
	}
}

func TestTaskRepo_MoveTasksToActiveLaneRollsBackLaterFailure(t *testing.T) {
	ctx := persistence.WithServerMaintenance(context.Background())
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	tail := &models.Task{ProjectID: "default", Title: "Existing active tail", Category: models.CategoryActive, Status: models.StatusPending, DisplayOrder: 7}
	first := &models.Task{ProjectID: "default", Title: "First batch move", Category: models.CategoryBacklog, Status: models.StatusPending, DisplayOrder: 2}
	second := &models.Task{ProjectID: "default", Title: "Second batch move", Category: models.CategoryBacklog, Status: models.StatusPending, DisplayOrder: 3}
	for _, task := range []*models.Task{tail, first, second} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	for _, item := range []struct {
		task  *models.Task
		order int
	}{{tail, 7}, {first, 2}, {second, 3}} {
		if _, err := execBoundSQLite(ctx, db, `UPDATE tasks SET display_order = ? WHERE id = ?`, item.order, item.task.ID); err != nil {
			t.Fatal(err)
		}
		item.task.DisplayOrder = item.order
	}
	if _, err := execBoundSQLite(ctx, db, `CREATE TRIGGER fail_second_active_lane_move BEFORE UPDATE ON tasks
		WHEN OLD.id = '`+second.ID+`' AND NEW.category = 'active'
		BEGIN SELECT RAISE(FAIL, 'forced later move failure'); END`); err != nil {
		t.Fatal(err)
	}

	_, err := repo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{
		{ID: first.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending},
		{ID: second.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending},
	}, models.StatusRunning)
	if err == nil || !strings.Contains(err.Error(), "forced later move failure") {
		t.Fatalf("MoveTasksToActiveLane error = %v", err)
	}
	for _, expected := range []*models.Task{first, second} {
		loaded, loadErr := repo.GetByID(ctx, expected.ID)
		if loadErr != nil {
			t.Fatal(loadErr)
		}
		if loaded.Category != expected.Category || loaded.Status != expected.Status || loaded.DisplayOrder != expected.DisplayOrder {
			t.Fatalf("task %s after rollback = category %s status %s order %d, want %s %s %d", expected.ID, loaded.Category, loaded.Status, loaded.DisplayOrder, expected.Category, expected.Status, expected.DisplayOrder)
		}
	}
	var reservations int
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM executions WHERE task_id IN (?, ?) AND status = 'queued' AND is_followup = 0`, first.ID, second.ID).Scan(&reservations); err != nil {
		t.Fatal(err)
	}
	if reservations != 0 {
		t.Fatalf("rollback left %d durable execution reservations", reservations)
	}
}

func TestTaskRepo_MoveTasksToActiveLaneAppendsSubmittedOrder(t *testing.T) {
	ctx := persistence.WithServerMaintenance(context.Background())
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	tail := &models.Task{ProjectID: "default", Title: "Active tail for batch", Category: models.CategoryActive, Status: models.StatusRunning}
	first := &models.Task{ProjectID: "default", Title: "First submitted batch card", Category: models.CategoryBacklog, Status: models.StatusPending}
	second := &models.Task{ProjectID: "default", Title: "Second submitted batch card", Category: models.CategoryBacklog, Status: models.StatusPending}
	for _, task := range []*models.Task{tail, first, second} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	}

	moved, err := repo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{
		{ID: second.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending},
		{ID: first.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending},
	}, models.StatusRunning)
	if err != nil {
		t.Fatal(err)
	}
	if len(moved) != 2 || moved[0].Task.ID != second.ID || moved[1].Task.ID != first.ID {
		t.Fatalf("moved order = %#v", moved)
	}
	if moved[0].Task.Status != models.StatusRunning || moved[0].Task.DisplayOrder <= tail.DisplayOrder || moved[1].Task.DisplayOrder != moved[0].Task.DisplayOrder+1 {
		t.Fatalf("moved state = %#v", moved)
	}
	for _, admission := range moved {
		if admission.ExecutionID == "" {
			t.Fatalf("running admission has no durable execution owner: %#v", admission)
		}
		var status models.ExecutionStatus
		var followup bool
		if err := db.QueryRowContext(ctx, `SELECT status, is_followup FROM executions WHERE id = ? AND task_id = ?`, admission.ExecutionID, admission.Task.ID).Scan(&status, &followup); err != nil {
			t.Fatal(err)
		}
		if status != models.ExecQueued || followup {
			t.Fatalf("reservation %s = status %s followup %v", admission.ExecutionID, status, followup)
		}
	}
}

func TestTaskRepo_MoveTasksToActiveLaneReservationOwnsLaterFollowup(t *testing.T) {
	ctx := persistence.WithServerMaintenance(context.Background())
	db := testutil.NewTestDB(t)
	taskRepo := NewTaskRepo(db, nil)
	execRepo := NewExecutionRepo(db)
	task := &models.Task{ProjectID: "default", Title: "Reserved before later followup", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "original"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	admissions, err := taskRepo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending}}, models.StatusRunning)
	if err != nil || len(admissions) != 1 || admissions[0].ExecutionID == "" {
		t.Fatalf("reserved lane move = %#v, %v", admissions, err)
	}
	followup := &models.Execution{TaskID: task.ID, Status: models.ExecQueued, PromptSent: "later", IsFollowup: true}
	input := &models.ThreadInput{Content: "later"}
	started, err := execRepo.CreateDirectTaskFollowupOrQueue(ctx, followup, input)
	if err != nil {
		t.Fatal(err)
	}
	if started {
		t.Fatal("later followup started ahead of durable lane reservation")
	}
	pending, err := NewThreadInputRepo(db).FindOldestQueuedForTask(ctx, task.ID)
	if err != nil || pending == nil || pending.Content != "later" {
		t.Fatalf("queued later followup = %#v, %v", pending, err)
	}
	claim, admitted, err := taskRepo.ClaimReservedTaskForDispatch(ctx, task.ID, admissions[0].ExecutionID)
	if err != nil || !admitted || claim == nil {
		t.Fatalf("claim with later followup = %#v admitted=%v err=%v", claim, admitted, err)
	}
	var reservedStatus models.ExecutionStatus
	if err := db.QueryRowContext(ctx, `SELECT status FROM executions WHERE id = ?`, admissions[0].ExecutionID).Scan(&reservedStatus); err != nil {
		t.Fatal(err)
	}
	if reservedStatus != models.ExecRunning {
		t.Fatalf("reserved execution status = %s, want running", reservedStatus)
	}
	pending, err = NewThreadInputRepo(db).FindOldestQueuedForTask(ctx, task.ID)
	if err != nil || pending == nil {
		t.Fatalf("later followup lost during reserved claim: %#v, %v", pending, err)
	}
}

func TestTaskRepo_ClaimReservedTaskRefreshesAuthoritativeExecutionMetadata(t *testing.T) {
	ctx := persistence.WithServerMaintenance(context.Background())
	db := testutil.NewTestDB(t)
	taskRepo := NewTaskRepo(db, nil)
	modelRepo := NewLLMConfigRepo(db)
	firstModel := &models.LLMConfig{Name: "Reserved original model", Provider: models.ProviderTest, Model: "original-model"}
	secondModel := &models.LLMConfig{Name: "Reserved current model", Provider: models.ProviderTest, Model: "current-model"}
	if err := modelRepo.Create(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), firstModel); err != nil {
		t.Fatal(err)
	}
	if err := modelRepo.Create(persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID), secondModel); err != nil {
		t.Fatal(err)
	}
	task := &models.Task{ProjectID: "default", Title: "Reserved metadata refresh", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "original prompt", AgentID: &firstModel.ID}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	admissions, err := taskRepo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending}}, models.StatusRunning)
	if err != nil || len(admissions) != 1 {
		t.Fatalf("lane reservation = %#v, %v", admissions, err)
	}
	current, err := taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	current.Prompt = "current prompt"
	current.AgentID = &secondModel.ID
	if err := taskRepo.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	claim, admitted, err := taskRepo.ClaimReservedTaskForDispatch(ctx, task.ID, admissions[0].ExecutionID)
	if err != nil || !admitted || claim == nil {
		t.Fatalf("claim = %#v admitted=%v err=%v", claim, admitted, err)
	}
	var prompt, agentID string
	if err := db.QueryRowContext(ctx, `SELECT prompt_sent, COALESCE(agent_config_id, '') FROM executions WHERE id = ?`, admissions[0].ExecutionID).Scan(&prompt, &agentID); err != nil {
		t.Fatal(err)
	}
	if prompt != current.Prompt || agentID != secondModel.ID {
		t.Fatalf("reserved execution metadata = prompt %q agent %q, want %q %q", prompt, agentID, current.Prompt, secondModel.ID)
	}
}

func TestTaskRepo_ResetOrphanedRunningPreservesDurableActiveLaneReservation(t *testing.T) {
	ctx := persistence.WithServerMaintenance(context.Background())
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	task := &models.Task{ProjectID: "default", Title: "Reserved across restart", Category: models.CategoryBacklog, Status: models.StatusPending}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	admissions, err := repo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending}}, models.StatusRunning)
	if err != nil || len(admissions) != 1 {
		t.Fatalf("lane reservation = %#v, %v", admissions, err)
	}
	reset, err := repo.ResetOrphanedRunning(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if reset != 0 {
		t.Fatalf("reset %d durably reserved tasks", reset)
	}
	loaded, err := repo.GetByID(ctx, task.ID)
	if err != nil || loaded.Status != models.StatusRunning {
		t.Fatalf("reserved task after restart reset = %#v, %v", loaded, err)
	}
	queued, err := repo.ListReservedActiveLaneAdmissions(ctx)
	if err != nil || len(queued) != 1 || queued[0].ExecutionID != admissions[0].ExecutionID {
		t.Fatalf("restart admissions = %#v, %v", queued, err)
	}
}

func TestTaskRepo_UpdateStatusAppendsActiveTaskToDestinationLane(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	firstRunning := &models.Task{ProjectID: "default", Title: "First Running", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "p"}
	moving := &models.Task{ProjectID: "default", Title: "Moving", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	lastRunning := &models.Task{ProjectID: "default", Title: "Last Running", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "p"}
	for _, task := range []*models.Task{firstRunning, moving, lastRunning} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("Create(%s): %v", task.Title, err)
		}
	}

	if err := repo.UpdateStatus(ctx, moving.ID, models.StatusRunning); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}

	tasks, err := repo.ListByProjectWithCategorySorts(ctx, "default", string(models.CategoryActive), "", "")
	if err != nil {
		t.Fatalf("ListByProjectWithCategorySorts: %v", err)
	}
	var running []string
	for _, task := range tasks {
		if task.Status == models.StatusRunning {
			running = append(running, task.ID)
		}
	}
	want := []string{firstRunning.ID, lastRunning.ID, moving.ID}
	if !reflect.DeepEqual(running, want) {
		t.Fatalf("running lane order = %v, want %v", running, want)
	}
}

func TestTaskRepo_UpdateCategoryAppendsTaskToActiveOrder(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	first := &models.Task{ProjectID: "default", Title: "First Active", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	moving := &models.Task{ProjectID: "default", Title: "Moving From Backlog", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	last := &models.Task{ProjectID: "default", Title: "Last Active", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	for _, task := range []*models.Task{first, moving, last} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("Create(%s): %v", task.Title, err)
		}
	}

	if err := repo.UpdateCategory(ctx, moving.ID, models.CategoryActive); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}

	tasks, err := repo.ListByProjectWithCategorySorts(ctx, "default", string(models.CategoryActive), "", "")
	if err != nil {
		t.Fatalf("ListByProjectWithCategorySorts: %v", err)
	}
	got := make([]string, 0, len(tasks))
	for _, task := range tasks {
		got = append(got, task.ID)
	}
	want := []string{first.ID, last.ID, moving.ID}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("active order = %v, want %v", got, want)
	}
}

func TestTaskRepo_ClaimTaskAppendsToActiveRunningLane(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	moving := &models.Task{ProjectID: "default", Title: "Claim Moving", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	running := &models.Task{ProjectID: "default", Title: "Claim Existing Scheduled Running", Category: models.CategoryScheduled, Status: models.StatusRunning, Prompt: "p"}
	for _, task := range []*models.Task{moving, running} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("Create(%s): %v", task.Title, err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET display_order = 50 WHERE id = ?`, running.ID); err != nil {
		t.Fatalf("seed scheduled running display order: %v", err)
	}
	running.DisplayOrder = 50

	claimed, err := repo.ClaimTask(ctx, moving.ID)
	if err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	if !claimed {
		t.Fatal("ClaimTask returned false")
	}
	loaded, err := repo.GetByID(ctx, moving.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if loaded.DisplayOrder <= running.DisplayOrder {
		t.Fatalf("claimed display order = %d, want greater than existing running order %d", loaded.DisplayOrder, running.DisplayOrder)
	}
}

func TestTaskRepo_RestoreBoardStatePreservesRollbackPosition(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	first := &models.Task{ProjectID: "default", Title: "Rollback First", Category: models.CategoryBacklog, Status: models.StatusFailed, Prompt: "p"}
	moving := &models.Task{ProjectID: "default", Title: "Rollback Moving", Category: models.CategoryBacklog, Status: models.StatusFailed, Prompt: "p"}
	last := &models.Task{ProjectID: "default", Title: "Rollback Last", Category: models.CategoryBacklog, Status: models.StatusFailed, Prompt: "p"}
	for _, task := range []*models.Task{first, moving, last} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("Create(%s): %v", task.Title, err)
		}
	}
	original := *moving
	if err := repo.UpdateCategory(ctx, moving.ID, models.CategoryActive); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}
	if err := repo.UpdateStatus(ctx, moving.ID, models.StatusPending); err != nil {
		t.Fatalf("UpdateStatus: %v", err)
	}
	if err := repo.RestoreBoardState(ctx, original); err != nil {
		t.Fatalf("RestoreBoardState: %v", err)
	}

	loaded, err := repo.GetByID(ctx, moving.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if loaded.Category != original.Category || loaded.Status != original.Status || loaded.DisplayOrder != original.DisplayOrder {
		t.Fatalf("restored board state = category %s status %s order %d, want category %s status %s order %d", loaded.Category, loaded.Status, loaded.DisplayOrder, original.Category, original.Status, original.DisplayOrder)
	}
}

func TestTaskRepo_UpdateCategory(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{ProjectID: "default", Title: "Category Test", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	repo.Create(ctx, task)

	if err := repo.UpdateCategory(ctx, task.ID, models.CategoryBacklog); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}

	got, _ := repo.GetByID(ctx, task.ID)
	if got.Category != models.CategoryBacklog {
		t.Errorf("expected Category=backlog, got %q", got.Category)
	}
}

func TestTaskRepo_UpdateCategoryCompletionPreservesNewRun(t *testing.T) {
	repo := NewTaskRepo(testutil.NewTestDB(t), nil)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Follow-up", Category: models.CategoryActive, Status: models.StatusCompleted, Prompt: "p"}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	completion := persistence.WithTaskVisibilitySelection(ctx, task)
	if err := repo.UpdateStatus(ctx, task.ID, models.StatusPending); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateCategory(completion, task.ID, models.CategoryCompleted); !errors.Is(err, persistence.ErrTaskEditConflict) {
		t.Fatalf("expected stale completion to be rejected, got %v", err)
	}
}

func TestTaskRepo_CountByProjectAndCategory(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "A1", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "A2", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "B1", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"})

	counts, err := repo.CountByProjectAndCategory(ctx, "default")
	if err != nil {
		t.Fatalf("CountByProjectAndCategory: %v", err)
	}
	if counts["active"] != 2 {
		t.Errorf("expected active=2, got %d", counts["active"])
	}
	if counts["backlog"] != 1 {
		t.Errorf("expected backlog=1, got %d", counts["backlog"])
	}
}

func TestTaskRepo_CountPendingByProject(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	projectRepo := NewProjectRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	project2 := &models.Project{Name: "Project2", RepoPath: "/tmp/test2"}
	if err := projectRepo.Create(ctx, project2); err != nil {
		t.Fatalf("Create project2: %v", err)
	}

	// Create active pending/queued tasks for default project (should be counted as queue)
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "P1", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "P1b", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Q1", Category: models.CategoryActive, Status: models.StatusQueued, Prompt: "p"})

	// Create backlog+pending task (should NOT be counted - not in active queue)
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "P2", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"})

	// Create a running task for default project (should not be counted)
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "R1", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "p"})

	repo.Create(ctx, &models.Task{ProjectID: project2.ID, Title: "P3", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})

	// Create completed task for project2 (should not be counted)
	repo.Create(ctx, &models.Task{ProjectID: project2.ID, Title: "C1", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p"})

	// Create scheduled+pending task for project2 (should NOT be counted - not in active queue)
	repo.Create(ctx, &models.Task{ProjectID: project2.ID, Title: "S1", Category: models.CategoryScheduled, Status: models.StatusPending, Prompt: "p"})

	counts, err := repo.CountPendingByProject(ctx)
	if err != nil {
		t.Fatalf("CountPendingByProject: %v", err)
	}

	// Should count only active pending/queued tasks for default project (3, not backlog/running)
	if counts["default"] != 3 {
		t.Errorf("expected default=3, got %d", counts["default"])
	}

	// Should count 1 active+pending task for project2 (not scheduled or completed)
	if counts[project2.ID] != 1 {
		t.Errorf("expected project2=1, got %d", counts[project2.ID])
	}

	// Should not include projects with no active+pending tasks in the map
	if len(counts) != 2 {
		t.Errorf("expected 2 projects in map, got %d", len(counts))
	}

	for projectID, want := range map[string]int{"default": 3, project2.ID: 1, "missing": 0} {
		got, err := repo.CountPendingForProject(ctx, projectID)
		if err != nil || got != want {
			t.Errorf("CountPendingForProject(%s) = %d, %v; want %d", projectID, got, err, want)
		}
	}
}

func TestTaskRepo_Delete(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{ProjectID: "default", Title: "ToDelete", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	repo.Create(ctx, task)

	if err := repo.Delete(ctx, task.ID); err != nil {
		t.Fatalf("Delete: %v", err)
	}

	got, _ := repo.GetByID(ctx, task.ID)
	if got != nil {
		t.Error("expected nil after delete")
	}
}

func TestTaskRepo_DeleteWithCleanupManifest_TerminalizesRetainedSwarmChildren(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	parent := &models.Task{ProjectID: "default", Title: "Swarm", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p", SwarmRole: models.SwarmRoleParent, SwarmStatus: "current"}
	if err := repo.Create(ctx, parent); err != nil {
		t.Fatalf("Create parent: %v", err)
	}
	planner := &models.Task{ProjectID: "default", Title: "Swarm · Planner", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p", ParentTaskID: &parent.ID, SwarmRole: models.SwarmRolePlanner, SwarmStatus: "planned"}
	worker := &models.Task{ProjectID: "default", Title: "Swarm · Worker", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "p", ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleWorker, SwarmStatus: "running"}
	reviewer := &models.Task{ProjectID: "default", Title: "Swarm · Reviewer", Category: models.CategoryActive, Status: models.StatusBlocked, Prompt: "p", ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleReviewer, SwarmStatus: "pending"}
	merger := &models.Task{ProjectID: "default", Title: "Swarm · Merger", Category: models.CategoryActive, Status: models.StatusBlocked, Prompt: "p", ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleMerger, SwarmStatus: "pending"}
	integrator := &models.Task{ProjectID: "default", Title: "Swarm · Integrator", Category: models.CategoryActive, Status: models.StatusBlocked, Prompt: "p", ParentTaskID: &parent.ID, SwarmRole: models.SwarmRoleLegacyIntegrator, SwarmStatus: "pending"}
	for _, child := range []*models.Task{planner, worker, reviewer, merger, integrator} {
		if err := repo.Create(ctx, child); err != nil {
			t.Fatalf("Create child %s: %v", child.SwarmRole, err)
		}
	}

	_, deleted, err := repo.DeleteWithCleanupManifest(ctx, parent.ID, nil)
	if err != nil {
		t.Fatalf("DeleteWithCleanupManifest: %v", err)
	}
	if !deleted {
		t.Fatal("expected swarm parent deletion")
	}

	for _, child := range []*models.Task{planner, worker, reviewer, merger, integrator} {
		got, err := repo.GetByID(ctx, child.ID)
		if err != nil || got == nil {
			t.Fatalf("retained child %s: task=%v err=%v", child.SwarmRole, got, err)
		}
		if got.ParentTaskID != nil {
			t.Errorf("child %s parent = %v, want nil after parent deletion", child.SwarmRole, *got.ParentTaskID)
		}
		if child == planner {
			if got.Status != models.StatusCompleted || got.SwarmStatus != "planned" || got.Category != models.CategoryCompleted {
				t.Errorf("completed planner changed during parent deletion: category=%s status=%s swarm_status=%s", got.Category, got.Status, got.SwarmStatus)
			}
			continue
		}
		if got.Status != models.StatusCancelled || got.SwarmStatus != "cancelled" || got.Category != models.CategoryCompleted {
			t.Errorf("unfinished child %s not terminalized: category=%s status=%s swarm_status=%s", child.SwarmRole, got.Category, got.Status, got.SwarmStatus)
		}
	}
}

func TestTaskRepo_GetByID_NotFound(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := context.Background()

	got, err := repo.GetByID(ctx, "nonexistent")
	if err != nil {
		t.Fatalf("should not error: %v", err)
	}
	if got != nil {
		t.Error("expected nil for nonexistent")
	}
}

func TestTaskRepo_FinalizeExecutionCancellationPreservesNewFollowup(t *testing.T) {
	db := testutil.NewTestDB(t)
	taskRepo := NewTaskRepo(db, nil)
	execRepo := NewExecutionRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{ProjectID: "default", Title: "cancel followed immediately", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "original"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("Create task: %v", err)
	}
	cancelled := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "original"}
	if err := execRepo.Create(ctx, cancelled); err != nil {
		t.Fatalf("Create cancelled execution: %v", err)
	}
	if err := execRepo.Complete(ctx, cancelled.ID, models.ExecCancelled, "", "cancelled", 0, 0); err != nil {
		t.Fatalf("Complete cancelled execution: %v", err)
	}
	if err := taskRepo.UpdateStatus(ctx, task.ID, models.StatusCancelled); err != nil {
		t.Fatalf("mark task cancelled: %v", err)
	}
	if err := taskRepo.UpdateCategory(ctx, task.ID, models.CategoryBacklog); err != nil {
		t.Fatalf("move cancelled task to backlog: %v", err)
	}

	followup := &models.Execution{TaskID: task.ID, Status: models.ExecQueued, PromptSent: "continue", IsFollowup: true}
	queued := &models.ThreadInput{Content: followup.PromptSent}
	started, err := execRepo.CreateDirectTaskFollowupOrQueue(ctx, followup, queued)
	if err != nil || !started {
		t.Fatalf("CreateDirectTaskFollowupOrQueue: started=%v err=%v", started, err)
	}

	finalized, err := taskRepo.FinalizeExecutionCancellation(ctx, task.ID, cancelled.ID)
	if err != nil {
		t.Fatalf("FinalizeExecutionCancellation: %v", err)
	}
	if finalized {
		t.Fatal("cancelled execution must not overwrite its successor")
	}
	got, err := taskRepo.GetByID(ctx, task.ID)
	if err != nil || got == nil {
		t.Fatalf("GetByID: task=%#v err=%v", got, err)
	}
	if got.Status != models.StatusQueued || got.Category != models.CategoryActive {
		t.Fatalf("successor state overwritten: status=%s category=%s", got.Status, got.Category)
	}
}

func TestTaskRepo_MoveCancelledToBacklogIfStillCancelledPreservesReactivatedFollowup(t *testing.T) {
	db := testutil.NewTestDB(t)
	taskRepo := NewTaskRepo(db, nil)
	execRepo := NewExecutionRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Stop transition follow-up", Category: models.CategoryActive, Status: models.StatusCancelled, Prompt: "original"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("Create task: %v", err)
	}
	followup := &models.Execution{TaskID: task.ID, PromptSent: "continue", IsFollowup: true}
	started, err := execRepo.CreateDirectTaskFollowupOrQueue(ctx, followup, &models.ThreadInput{Content: followup.PromptSent})
	if err != nil || !started {
		t.Fatalf("CreateDirectTaskFollowupOrQueue: started=%v err=%v", started, err)
	}
	moved, err := taskRepo.MoveCancelledToBacklogIfStillCancelled(ctx, task.ID)
	if err != nil {
		t.Fatalf("MoveCancelledToBacklogIfStillCancelled: %v", err)
	}
	if moved {
		t.Fatal("stop transition moved reactivated follow-up to Backlog")
	}
	stored, err := taskRepo.GetByID(ctx, task.ID)
	if err != nil || stored == nil {
		t.Fatalf("GetByID: task=%#v err=%v", stored, err)
	}
	if stored.Category != models.CategoryActive || stored.Status != models.StatusQueued {
		t.Fatalf("reactivated task state = %s/%s", stored.Category, stored.Status)
	}
}

func TestTaskRepo_FinalizeExecutionCancellationPreservesNewerTerminalFollowup(t *testing.T) {
	db := testutil.NewTestDB(t)
	taskRepo := NewTaskRepo(db, nil)
	execRepo := NewExecutionRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{ProjectID: "default", Title: "cancel followed by fast completion", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "original"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("Create task: %v", err)
	}
	cancelled := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "original"}
	if err := execRepo.Create(ctx, cancelled); err != nil {
		t.Fatalf("Create cancelled execution: %v", err)
	}
	if err := execRepo.Complete(ctx, cancelled.ID, models.ExecCancelled, "", "cancelled", 0, 0); err != nil {
		t.Fatalf("Complete cancelled execution: %v", err)
	}
	if err := taskRepo.UpdateStatus(ctx, task.ID, models.StatusCancelled); err != nil {
		t.Fatalf("mark task cancelled: %v", err)
	}
	if err := taskRepo.UpdateCategory(ctx, task.ID, models.CategoryBacklog); err != nil {
		t.Fatalf("move cancelled task to backlog: %v", err)
	}

	followup := &models.Execution{TaskID: task.ID, Status: models.ExecQueued, PromptSent: "quick follow-up", IsFollowup: true}
	started, err := execRepo.CreateDirectTaskFollowupOrQueue(ctx, followup, &models.ThreadInput{Content: followup.PromptSent})
	if err != nil || !started {
		t.Fatalf("CreateDirectTaskFollowupOrQueue: started=%v err=%v", started, err)
	}
	if err := execRepo.Complete(ctx, followup.ID, models.ExecCompleted, "done", "", 0, 1); err != nil {
		t.Fatalf("Complete follow-up: %v", err)
	}
	if err := taskRepo.UpdateStatus(ctx, task.ID, models.StatusCompleted); err != nil {
		t.Fatalf("complete task: %v", err)
	}
	if err := taskRepo.UpdateCategory(ctx, task.ID, models.CategoryCompleted); err != nil {
		t.Fatalf("move completed task: %v", err)
	}

	finalized, err := taskRepo.FinalizeExecutionCancellation(ctx, task.ID, cancelled.ID)
	if err != nil {
		t.Fatalf("FinalizeExecutionCancellation: %v", err)
	}
	if finalized {
		t.Fatal("cancelled execution must not overwrite a terminal successor")
	}
	got, err := taskRepo.GetByID(ctx, task.ID)
	if err != nil || got == nil {
		t.Fatalf("GetByID: task=%#v err=%v", got, err)
	}
	if got.Status != models.StatusCompleted || got.Category != models.CategoryCompleted {
		t.Fatalf("terminal successor state overwritten: status=%s category=%s", got.Status, got.Category)
	}
}

func TestTaskRepo_FinalizeExecutionCancellationWithoutSuccessorMovesToBacklog(t *testing.T) {
	db := testutil.NewTestDB(t)
	taskRepo := NewTaskRepo(db, nil)
	execRepo := NewExecutionRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{ProjectID: "default", Title: "cancel without successor", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "original"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatalf("Create task: %v", err)
	}
	cancelled := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "original"}
	if err := execRepo.Create(ctx, cancelled); err != nil {
		t.Fatalf("Create execution: %v", err)
	}
	if err := execRepo.Complete(ctx, cancelled.ID, models.ExecCancelled, "", "cancelled", 0, 0); err != nil {
		t.Fatalf("Complete execution: %v", err)
	}

	finalized, err := taskRepo.FinalizeExecutionCancellation(ctx, task.ID, cancelled.ID)
	if err != nil || !finalized {
		t.Fatalf("FinalizeExecutionCancellation: finalized=%v err=%v", finalized, err)
	}
	got, err := taskRepo.GetByID(ctx, task.ID)
	if err != nil || got == nil {
		t.Fatalf("GetByID: task=%#v err=%v", got, err)
	}
	if got.Status != models.StatusCancelled || got.Category != models.CategoryBacklog {
		t.Fatalf("terminal state = status=%s category=%s", got.Status, got.Category)
	}
}

func TestTaskRepo_ClaimTask_PendingSucceeds(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{ProjectID: "default", Title: "Claim Test", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	repo.Create(ctx, task)

	claimed, err := repo.ClaimTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	if !claimed {
		t.Error("expected claim to succeed for pending task")
	}

	got, _ := repo.GetByID(ctx, task.ID)
	if got.Status != models.StatusRunning {
		t.Errorf("expected status=running after claim, got %q", got.Status)
	}
}

func TestTaskRepo_ClaimTask_CompletedFails(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{ProjectID: "default", Title: "Completed Claim", Category: models.CategoryActive, Status: models.StatusCompleted, Prompt: "p"}
	repo.Create(ctx, task)

	claimed, err := repo.ClaimTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	if claimed {
		t.Error("expected claim to fail for completed task")
	}
}

func TestTaskRepo_ClaimTask_DoubleClaimFails(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{ProjectID: "default", Title: "Double Claim", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	repo.Create(ctx, task)

	claimed1, _ := repo.ClaimTask(ctx, task.ID)
	if !claimed1 {
		t.Fatal("expected first claim to succeed")
	}

	// Second claim fails (task is now running)
	claimed2, err := repo.ClaimTask(ctx, task.ID)
	if err != nil {
		t.Fatalf("ClaimTask: %v", err)
	}
	if claimed2 {
		t.Error("expected second claim to fail (task already claimed)")
	}
}

func TestTaskRepo_MoveCompletedActiveToCompleted(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	projectB := &models.Project{Name: "Move completed repo project B"}
	if err := NewProjectRepo(db).Create(defaultProjectFixtureContext(ctx), projectB); err != nil {
		t.Fatalf("Create project B: %v", err)
	}

	completedActive1 := &models.Task{ProjectID: "default", Title: "Completed Active 1", Category: models.CategoryActive, Status: models.StatusCompleted, Prompt: "p"}
	completedActive2 := &models.Task{ProjectID: "default", Title: "Completed Active 2", Category: models.CategoryActive, Status: models.StatusCompleted, Prompt: "p"}
	pendingActive := &models.Task{ProjectID: "default", Title: "Pending Active", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	completedBacklog := &models.Task{ProjectID: "default", Title: "Completed Backlog", Category: models.CategoryBacklog, Status: models.StatusCompleted, Prompt: "p"}
	alreadyCompleted := &models.Task{ProjectID: "default", Title: "Already Completed", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p"}
	foreignCompletedActive := &models.Task{ProjectID: projectB.ID, Title: "Foreign Completed Active", Category: models.CategoryActive, Status: models.StatusCompleted, Prompt: "p"}

	repo.Create(ctx, completedActive1)
	repo.Create(ctx, completedActive2)
	repo.Create(ctx, pendingActive)
	repo.Create(ctx, completedBacklog)
	repo.Create(ctx, alreadyCompleted)
	repo.Create(ctx, foreignCompletedActive)

	count, err := repo.MoveCompletedActiveToCompleted(ctx, "default")
	if err != nil {
		t.Fatalf("MoveCompletedActiveToCompleted: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 tasks moved, got %d", count)
	}

	task1, _ := repo.GetByID(ctx, completedActive1.ID)
	if task1.Category != models.CategoryCompleted {
		t.Errorf("expected task1 category=completed, got %q", task1.Category)
	}

	task2, _ := repo.GetByID(ctx, completedActive2.ID)
	if task2.Category != models.CategoryCompleted {
		t.Errorf("expected task2 category=completed, got %q", task2.Category)
	}

	pendingTask, _ := repo.GetByID(ctx, pendingActive.ID)
	if pendingTask.Category != models.CategoryActive {
		t.Errorf("expected pending task still in active, got %q", pendingTask.Category)
	}

	backlogTask, _ := repo.GetByID(ctx, completedBacklog.ID)
	if backlogTask.Category != models.CategoryBacklog {
		t.Errorf("expected backlog task still in backlog, got %q", backlogTask.Category)
	}

	completedTask, _ := repo.GetByID(ctx, alreadyCompleted.ID)
	if completedTask.Category != models.CategoryCompleted {
		t.Errorf("expected completed task still in completed, got %q", completedTask.Category)
	}

	foreignTask, _ := repo.GetByID(ctx, foreignCompletedActive.ID)
	if foreignTask.Category != models.CategoryActive {
		t.Errorf("expected foreign task still in active, got %q", foreignTask.Category)
	}
}

func TestTaskRepo_MoveCompletedActiveToCompleted_NoCompletedTasks(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := context.Background()

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Pending Active", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Running Active", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "p"})

	count, err := repo.MoveCompletedActiveToCompleted(ctx, "default")
	if err != nil {
		t.Fatalf("MoveCompletedActiveToCompleted: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 tasks moved, got %d", count)
	}
}

func TestTaskRepo_Create_DuplicateTitle(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task1 := &models.Task{
		ProjectID: "default",
		Title:     "Duplicate Task",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	if err := repo.Create(ctx, task1); err != nil {
		t.Fatalf("Create first task: %v", err)
	}

	task2 := &models.Task{
		ProjectID: "default",
		Title:     "Duplicate Task",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	err := repo.Create(ctx, task2)
	if err != persistence.ErrDuplicateTask {
		t.Errorf("expected ErrDuplicateTask, got %v", err)
	}
}

func TestTaskRepo_Create_SameTitleDifferentProjects(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	projectRepo := NewProjectRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	project2 := &models.Project{
		Name: "Project 2",
	}
	if err := projectRepo.Create(ctx, project2); err != nil {
		t.Fatalf("Create project: %v", err)
	}

	task1 := &models.Task{
		ProjectID: "default",
		Title:     "Same Title",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	if err := repo.Create(ctx, task1); err != nil {
		t.Fatalf("Create first task: %v", err)
	}

	// Create task with same title in second project - should succeed
	task2 := &models.Task{
		ProjectID: project2.ID,
		Title:     "Same Title",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	if err := repo.Create(ctx, task2); err != nil {
		t.Errorf("expected no error for same title in different project, got %v", err)
	}
}

func TestTaskRepo_Update_DuplicateTitle(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task1 := &models.Task{
		ProjectID: "default",
		Title:     "Task 1",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	repo.Create(ctx, task1)

	task2 := &models.Task{
		ProjectID: "default",
		Title:     "Task 2",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	repo.Create(ctx, task2)

	task2.Title = "Task 1"
	err := repo.Update(ctx, task2)
	if err != persistence.ErrDuplicateTask {
		t.Errorf("expected ErrDuplicateTask, got %v", err)
	}
}

func TestTaskRepo_Update_SameTitleAllowed(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task := &models.Task{
		ProjectID: "default",
		Title:     "Original Title",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	repo.Create(ctx, task)

	// Update other fields but keep the same title - should succeed
	task.Priority = 5
	if err := repo.Update(ctx, task); err != nil {
		t.Errorf("expected no error when updating task with same title, got %v", err)
	}

	got, _ := repo.GetByID(ctx, task.ID)
	if got.Priority != 5 {
		t.Errorf("expected priority=5, got %d", got.Priority)
	}
}

func TestTaskRepo_DeleteAllCompleted(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	projectRepo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())

	project1 := &models.Project{Name: "Test Project 1"}
	project2 := &models.Project{Name: "Test Project 2"}
	if err := projectRepo.Create(defaultProjectFixtureContext(ctx), project1); err != nil {
		t.Fatalf("failed to create project1: %v", err)
	}
	if err := projectRepo.Create(defaultProjectFixtureContext(ctx), project2); err != nil {
		t.Fatalf("failed to create project2: %v", err)
	}

	completedTask1 := &models.Task{ProjectID: project1.ID, Title: "Completed 1", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p"}
	completedTask2 := &models.Task{ProjectID: project1.ID, Title: "Completed 2", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p"}
	activeTask := &models.Task{ProjectID: project1.ID, Title: "Active Task", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	backlogTask := &models.Task{ProjectID: project1.ID, Title: "Backlog Task", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}

	// Create completed task in a different project (should NOT be deleted)
	completedTaskProject2 := &models.Task{ProjectID: project2.ID, Title: "Completed Other Project", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p"}

	repo.Create(ctx, completedTask1)
	repo.Create(ctx, completedTask2)
	repo.Create(ctx, activeTask)
	repo.Create(ctx, backlogTask)
	repo.Create(ctx, completedTaskProject2)

	count, err := repo.DeleteAllCompleted(ctx, project1.ID)
	if err != nil {
		t.Fatalf("DeleteAllCompleted: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 tasks deleted, got %d", count)
	}

	task1, _ := repo.GetByID(ctx, completedTask1.ID)
	if task1 != nil {
		t.Error("expected completed task 1 to be deleted")
	}

	task2, _ := repo.GetByID(ctx, completedTask2.ID)
	if task2 != nil {
		t.Error("expected completed task 2 to be deleted")
	}

	activeTaskResult, _ := repo.GetByID(ctx, activeTask.ID)
	if activeTaskResult == nil {
		t.Error("expected active task to still exist")
	}

	backlogTaskResult, _ := repo.GetByID(ctx, backlogTask.ID)
	if backlogTaskResult == nil {
		t.Error("expected backlog task to still exist")
	}

	taskProject2, _ := repo.GetByID(ctx, completedTaskProject2.ID)
	if taskProject2 == nil {
		t.Error("expected completed task from project2 to still exist")
	}
}

func TestTaskRepo_DeleteAllCompleted_NoCompletedTasks(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := context.Background()

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active Task", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Backlog Task", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"})

	count, err := repo.DeleteAllCompleted(ctx, "default")
	if err != nil {
		t.Fatalf("DeleteAllCompleted: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 tasks deleted, got %d", count)
	}
}

func TestTaskRepo_DeleteAllBacklog(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	projectRepo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())

	project1 := &models.Project{Name: "Test Project 1"}
	project2 := &models.Project{Name: "Test Project 2"}
	if err := projectRepo.Create(defaultProjectFixtureContext(ctx), project1); err != nil {
		t.Fatalf("failed to create project1: %v", err)
	}
	if err := projectRepo.Create(defaultProjectFixtureContext(ctx), project2); err != nil {
		t.Fatalf("failed to create project2: %v", err)
	}

	backlogTask1 := &models.Task{
		ProjectID: project1.ID,
		Title:     "Backlog Task 1",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	backlogTask2 := &models.Task{
		ProjectID: project1.ID,
		Title:     "Backlog Task 2",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	if err := repo.Create(ctx, backlogTask1); err != nil {
		t.Fatalf("failed to create backlog task 1: %v", err)
	}
	if err := repo.Create(ctx, backlogTask2); err != nil {
		t.Fatalf("failed to create backlog task 2: %v", err)
	}

	// Create a backlog task for project2 (should not be deleted)
	backlogTask3 := &models.Task{
		ProjectID: project2.ID,
		Title:     "Backlog Task 3",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	if err := repo.Create(ctx, backlogTask3); err != nil {
		t.Fatalf("failed to create backlog task 3: %v", err)
	}

	// Create tasks in other categories for project1 (should not be deleted)
	activeTask := &models.Task{
		ProjectID: project1.ID,
		Title:     "Active Task",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	if err := repo.Create(ctx, activeTask); err != nil {
		t.Fatalf("failed to create active task: %v", err)
	}

	count, err := repo.DeleteAllBacklog(ctx, project1.ID)
	if err != nil {
		t.Fatalf("DeleteAllBacklog: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 tasks deleted, got %d", count)
	}

	task, _ := repo.GetByID(ctx, backlogTask1.ID)
	if task != nil {
		t.Error("expected backlog task 1 from project1 to be deleted")
	}
	task, _ = repo.GetByID(ctx, backlogTask2.ID)
	if task != nil {
		t.Error("expected backlog task 2 from project1 to be deleted")
	}

	task, _ = repo.GetByID(ctx, backlogTask3.ID)
	if task == nil {
		t.Error("expected backlog task from project2 to still exist")
	}

	task, _ = repo.GetByID(ctx, activeTask.ID)
	if task == nil {
		t.Error("expected active task from project1 to still exist")
	}
}

func TestTaskRepo_DeleteAllBacklog_NoBacklogTasks(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := context.Background()

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active Task", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Completed Task", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p"})

	count, err := repo.DeleteAllBacklog(ctx, "default")
	if err != nil {
		t.Fatalf("DeleteAllBacklog: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 tasks deleted, got %d", count)
	}
}

func TestTaskRepo_ActivateAllBacklog(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	projectRepo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())

	project1 := &models.Project{Name: "Test Project 1"}
	project2 := &models.Project{Name: "Test Project 2"}
	if err := projectRepo.Create(defaultProjectFixtureContext(ctx), project1); err != nil {
		t.Fatalf("failed to create project1: %v", err)
	}
	if err := projectRepo.Create(defaultProjectFixtureContext(ctx), project2); err != nil {
		t.Fatalf("failed to create project2: %v", err)
	}

	activeTail := &models.Task{ProjectID: project1.ID, Title: "Existing Active Tail", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	if err := repo.Create(ctx, activeTail); err != nil {
		t.Fatalf("failed to create active tail: %v", err)
	}

	backlogTask1 := &models.Task{
		ProjectID: project1.ID,
		Title:     "Backlog Task 1",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	backlogTask2 := &models.Task{
		ProjectID: project1.ID,
		Title:     "Backlog Task 2",
		Category:  models.CategoryBacklog,
		Status:    models.StatusCompleted, // Test that status is reset to pending
		Prompt:    "p",
	}
	if err := repo.Create(ctx, backlogTask1); err != nil {
		t.Fatalf("failed to create backlog task 1: %v", err)
	}
	if err := repo.Create(ctx, backlogTask2); err != nil {
		t.Fatalf("failed to create backlog task 2: %v", err)
	}

	// Create a backlog task for project2 (should not be activated)
	backlogTask3 := &models.Task{
		ProjectID: project2.ID,
		Title:     "Backlog Task 3",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    "p",
	}
	if err := repo.Create(ctx, backlogTask3); err != nil {
		t.Fatalf("failed to create backlog task 3: %v", err)
	}

	count, err := repo.ActivateAllBacklog(ctx, project1.ID)
	if err != nil {
		t.Fatalf("ActivateAllBacklog: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 tasks activated, got %d", count)
	}

	loadedTask1, _ := repo.GetByID(ctx, backlogTask1.ID)
	if loadedTask1 == nil {
		t.Fatal("expected backlog task 1 from project1 to exist")
	}
	if loadedTask1.Category != models.CategoryActive {
		t.Errorf("expected task 1 category to be active, got %s", loadedTask1.Category)
	}
	if loadedTask1.Status != models.StatusPending {
		t.Errorf("expected task 1 status to be pending, got %s", loadedTask1.Status)
	}

	loadedTask2, _ := repo.GetByID(ctx, backlogTask2.ID)
	if loadedTask2 == nil {
		t.Fatal("expected backlog task 2 from project1 to exist")
	}
	if loadedTask2.Category != models.CategoryActive {
		t.Errorf("expected task 2 category to be active, got %s", loadedTask2.Category)
	}
	if loadedTask2.Status != models.StatusPending {
		t.Errorf("expected task 2 status to be pending (reset from completed), got %s", loadedTask2.Status)
	}
	if loadedTask1.DisplayOrder <= activeTail.DisplayOrder || loadedTask2.DisplayOrder <= loadedTask1.DisplayOrder {
		t.Fatalf("activated order = tail:%d first:%d second:%d, want existing tail then backlog source order", activeTail.DisplayOrder, loadedTask1.DisplayOrder, loadedTask2.DisplayOrder)
	}
	ordered, err := repo.ListByProject(ctx, project1.ID, string(models.CategoryActive))
	if err != nil {
		t.Fatalf("list active tasks after activation: %v", err)
	}
	if len(ordered) != 3 || ordered[0].ID != activeTail.ID || ordered[1].ID != backlogTask1.ID || ordered[2].ID != backlogTask2.ID {
		t.Fatalf("active order after reload = %#v, want existing tail then activated tasks", ordered)
	}

	task, _ := repo.GetByID(ctx, backlogTask3.ID)
	if task == nil {
		t.Fatal("expected backlog task from project2 to exist")
	}
	if task.Category != models.CategoryBacklog {
		t.Errorf("expected task 3 category to still be backlog, got %s", task.Category)
	}
}

func TestTaskRepo_ActivateAllBacklog_NoBacklogTasks(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := context.Background()

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active Task", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Completed Task", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p"})

	count, err := repo.ActivateAllBacklog(ctx, "default")
	if err != nil {
		t.Fatalf("ActivateAllBacklog: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 tasks activated, got %d", count)
	}
}

func TestTaskRepo_ActivateAllBacklog_SkipsBlockedTasks(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	// Create a parent task (needed for foreign key on parent_task_id)
	parentTask := &models.Task{ProjectID: "default", Title: "Parent Task", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "p"}
	if err := repo.Create(ctx, parentTask); err != nil {
		t.Fatalf("Create parent task: %v", err)
	}

	normalTask := &models.Task{ProjectID: "default", Title: "Normal Backlog", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	blockedTask := &models.Task{ProjectID: "default", Title: "Blocked Child", Category: models.CategoryBacklog, Status: models.StatusBlocked, Prompt: "waiting", ParentTaskID: &parentTask.ID}
	if err := repo.Create(ctx, normalTask); err != nil {
		t.Fatalf("Create normal task: %v", err)
	}
	if err := repo.Create(ctx, blockedTask); err != nil {
		t.Fatalf("Create blocked task: %v", err)
	}

	count, err := repo.ActivateAllBacklog(ctx, "default")
	if err != nil {
		t.Fatalf("ActivateAllBacklog: %v", err)
	}
	// Only the normal task should be activated; blocked task stays in backlog
	if count != 1 {
		t.Errorf("expected 1 task activated (skipping blocked), got %d", count)
	}

	bt, _ := repo.GetByID(ctx, blockedTask.ID)
	if bt == nil {
		t.Fatal("blocked task not found after ActivateAllBacklog")
	}
	if bt.Category != models.CategoryBacklog {
		t.Errorf("expected blocked child category=backlog, got %s", bt.Category)
	}
	if bt.Status != models.StatusBlocked {
		t.Errorf("expected blocked child status=blocked, got %s", bt.Status)
	}
}

func TestTaskRepo_ReorderTask_MoveDown(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	task0 := &models.Task{ProjectID: "default", Title: "Task 0", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task1 := &models.Task{ProjectID: "default", Title: "Task 1", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task2 := &models.Task{ProjectID: "default", Title: "Task 2", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task3 := &models.Task{ProjectID: "default", Title: "Task 3", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}

	repo.Create(ctx, task0)
	repo.Create(ctx, task1)
	repo.Create(ctx, task2)
	repo.Create(ctx, task3)

	if err := repo.ReorderTask(ctx, task1.ID, 3); err != nil {
		t.Fatalf("ReorderTask: %v", err)
	}

	tasks, _ := repo.ListByProject(ctx, "default", "backlog")
	if len(tasks) != 4 {
		t.Fatalf("expected 4 tasks, got %d", len(tasks))
	}

	expectedOrder := []string{"Task 0", "Task 2", "Task 3", "Task 1"}
	for i, task := range tasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
		if task.DisplayOrder != i {
			t.Errorf("%s: expected DisplayOrder=%d, got %d", task.Title, i, task.DisplayOrder)
		}
	}
}

func TestTaskRepo_ReorderTask_MoveUp(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	task0 := &models.Task{ProjectID: "default", Title: "Task 0", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task1 := &models.Task{ProjectID: "default", Title: "Task 1", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task2 := &models.Task{ProjectID: "default", Title: "Task 2", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task3 := &models.Task{ProjectID: "default", Title: "Task 3", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}

	repo.Create(ctx, task0)
	repo.Create(ctx, task1)
	repo.Create(ctx, task2)
	repo.Create(ctx, task3)

	if err := repo.ReorderTask(ctx, task3.ID, 1); err != nil {
		t.Fatalf("ReorderTask: %v", err)
	}

	tasks, _ := repo.ListByProject(ctx, "default", "backlog")
	if len(tasks) != 4 {
		t.Fatalf("expected 4 tasks, got %d", len(tasks))
	}

	expectedOrder := []string{"Task 0", "Task 3", "Task 1", "Task 2"}
	for i, task := range tasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
		if task.DisplayOrder != i {
			t.Errorf("%s: expected DisplayOrder=%d, got %d", task.Title, i, task.DisplayOrder)
		}
	}
}

func TestTaskRepo_ReorderTask_MoveToFirst(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	task0 := &models.Task{ProjectID: "default", Title: "Task 0", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task1 := &models.Task{ProjectID: "default", Title: "Task 1", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task2 := &models.Task{ProjectID: "default", Title: "Task 2", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}

	repo.Create(ctx, task0)
	repo.Create(ctx, task1)
	repo.Create(ctx, task2)

	if err := repo.ReorderTask(ctx, task2.ID, 0); err != nil {
		t.Fatalf("ReorderTask: %v", err)
	}

	tasks, _ := repo.ListByProject(ctx, "default", "backlog")
	expectedOrder := []string{"Task 2", "Task 0", "Task 1"}
	for i, task := range tasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
	}
}

func TestTaskRepo_ReorderTask_MoveToLast(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	task0 := &models.Task{ProjectID: "default", Title: "Task 0", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task1 := &models.Task{ProjectID: "default", Title: "Task 1", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task2 := &models.Task{ProjectID: "default", Title: "Task 2", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}

	repo.Create(ctx, task0)
	repo.Create(ctx, task1)
	repo.Create(ctx, task2)

	if err := repo.ReorderTask(ctx, task0.ID, 2); err != nil {
		t.Fatalf("ReorderTask: %v", err)
	}

	tasks, _ := repo.ListByProject(ctx, "default", "backlog")
	expectedOrder := []string{"Task 1", "Task 2", "Task 0"}
	for i, task := range tasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
	}
}

func TestTaskRepo_ReorderTask_LastTaskToEnd(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	task0 := &models.Task{ProjectID: "default", Title: "Task 0", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task1 := &models.Task{ProjectID: "default", Title: "Task 1", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task2 := &models.Task{ProjectID: "default", Title: "Task 2", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task3 := &models.Task{ProjectID: "default", Title: "Task 3", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}

	repo.Create(ctx, task0)
	repo.Create(ctx, task1)
	repo.Create(ctx, task2)
	repo.Create(ctx, task3)

	// Move the last task (Task 3 at position 3) to position 3 (same position)
	// This simulates dragging the last task to the end of the dropzone
	// With the bug, this would create a gap (position 4), but should stay at position 3
	if err := repo.ReorderTask(ctx, task3.ID, 3); err != nil {
		t.Fatalf("ReorderTask: %v", err)
	}

	tasks, _ := repo.ListByProject(ctx, "default", "backlog")
	if len(tasks) != 4 {
		t.Fatalf("expected 4 tasks, got %d", len(tasks))
	}

	expectedOrder := []string{"Task 0", "Task 1", "Task 2", "Task 3"}
	for i, task := range tasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
		if task.DisplayOrder != i {
			t.Errorf("%s: expected DisplayOrder=%d, got %d (gap detected!)", task.Title, i, task.DisplayOrder)
		}
	}
}

func TestTaskRepo_ReorderTask_NoChange(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	task0 := &models.Task{ProjectID: "default", Title: "Task 0", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task1 := &models.Task{ProjectID: "default", Title: "Task 1", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}

	repo.Create(ctx, task0)
	repo.Create(ctx, task1)

	if err := repo.ReorderTask(ctx, task0.ID, 0); err != nil {
		t.Fatalf("ReorderTask: %v", err)
	}

	tasks, _ := repo.ListByProject(ctx, "default", "backlog")
	if tasks[0].Title != "Task 0" || tasks[1].Title != "Task 1" {
		t.Error("expected order to remain unchanged")
	}
}

func TestTaskRepo_ReorderTask_OnlyCategoryTasks(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	backlog0 := &models.Task{ProjectID: "default", Title: "Backlog 0", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	backlog1 := &models.Task{ProjectID: "default", Title: "Backlog 1", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	active0 := &models.Task{ProjectID: "default", Title: "Active 0", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	active1 := &models.Task{ProjectID: "default", Title: "Active 1", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}

	repo.Create(ctx, backlog0)
	repo.Create(ctx, backlog1)
	repo.Create(ctx, active0)
	repo.Create(ctx, active1)

	if err := repo.ReorderTask(ctx, backlog1.ID, 0); err != nil {
		t.Fatalf("ReorderTask: %v", err)
	}

	backlogTasks, _ := repo.ListByProject(ctx, "default", "backlog")
	if len(backlogTasks) != 2 {
		t.Fatalf("expected 2 backlog tasks, got %d", len(backlogTasks))
	}
	if backlogTasks[0].Title != "Backlog 1" {
		t.Errorf("expected Backlog 1 first, got %q", backlogTasks[0].Title)
	}

	activeTasks, _ := repo.ListByProject(ctx, "default", "active")
	if len(activeTasks) != 2 {
		t.Fatalf("expected 2 active tasks, got %d", len(activeTasks))
	}
	if activeTasks[0].Title != "Active 0" || activeTasks[1].Title != "Active 1" {
		t.Error("active tasks should not be affected by backlog reorder")
	}
}

func TestTaskRepo_ReorderTask_NonexistentTask(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := context.Background()

	err := repo.ReorderTask(ctx, "nonexistent-id", 0)
	if err == nil {
		t.Error("expected error for nonexistent task")
	}
}

func TestTaskRepo_Create_AssignsDisplayOrder(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task0 := &models.Task{ProjectID: "default", Title: "Task 0", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task1 := &models.Task{ProjectID: "default", Title: "Task 1", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	task2 := &models.Task{ProjectID: "default", Title: "Task 2", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}

	repo.Create(ctx, task0)
	repo.Create(ctx, task1)
	repo.Create(ctx, task2)

	got0, _ := repo.GetByID(ctx, task0.ID)
	if got0.DisplayOrder != 0 {
		t.Errorf("task0: expected DisplayOrder=0, got %d", got0.DisplayOrder)
	}

	got1, _ := repo.GetByID(ctx, task1.ID)
	if got1.DisplayOrder != 1 {
		t.Errorf("task1: expected DisplayOrder=1, got %d", got1.DisplayOrder)
	}

	// task2 is in a different category, should also start at 0
	got2, _ := repo.GetByID(ctx, task2.ID)
	if got2.DisplayOrder != 0 {
		t.Errorf("task2: expected DisplayOrder=0 (different category), got %d", got2.DisplayOrder)
	}
}

func TestTaskRepo_UpdateCategory_AssignsNewDisplayOrder(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	backlog0 := &models.Task{ProjectID: "default", Title: "Backlog 0", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	backlog1 := &models.Task{ProjectID: "default", Title: "Backlog 1", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"}
	active0 := &models.Task{ProjectID: "default", Title: "Active 0", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}

	repo.Create(ctx, backlog0)
	repo.Create(ctx, backlog1)
	repo.Create(ctx, active0)

	// Move backlog1 to active - should get display_order = 1 (after active0)
	if err := repo.UpdateCategory(ctx, backlog1.ID, models.CategoryActive); err != nil {
		t.Fatalf("UpdateCategory: %v", err)
	}

	got, _ := repo.GetByID(ctx, backlog1.ID)
	if got.DisplayOrder != 1 {
		t.Errorf("expected DisplayOrder=1 after moving to active, got %d", got.DisplayOrder)
	}

	activeTasks, _ := repo.ListByProject(ctx, "default", "active")
	if len(activeTasks) != 2 {
		t.Fatalf("expected 2 active tasks, got %d", len(activeTasks))
	}
	if activeTasks[0].Title != "Active 0" || activeTasks[1].Title != "Backlog 1" {
		t.Error("tasks not in expected order after category change")
	}
}

func TestTaskRepo_TaskTags(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	featureTask := &models.Task{
		ProjectID: "default",
		Title:     "Feature Task",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "Implement feature",
		Tag:       models.TagFeature,
	}
	if err := repo.Create(ctx, featureTask); err != nil {
		t.Fatalf("Create feature task: %v", err)
	}

	bugTask := &models.Task{
		ProjectID: "default",
		Title:     "Bug Task",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "Fix bug",
		Tag:       models.TagBug,
	}
	if err := repo.Create(ctx, bugTask); err != nil {
		t.Fatalf("Create bug task: %v", err)
	}

	noTagTask := &models.Task{
		ProjectID: "default",
		Title:     "No Tag Task",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "Do something",
		Tag:       models.TagNone,
	}
	if err := repo.Create(ctx, noTagTask); err != nil {
		t.Fatalf("Create no tag task: %v", err)
	}

	gotFeature, err := repo.GetByID(ctx, featureTask.ID)
	if err != nil {
		t.Fatalf("GetByID feature: %v", err)
	}
	if gotFeature.Tag != models.TagFeature {
		t.Errorf("expected Tag=feature, got %q", gotFeature.Tag)
	}

	gotBug, err := repo.GetByID(ctx, bugTask.ID)
	if err != nil {
		t.Fatalf("GetByID bug: %v", err)
	}
	if gotBug.Tag != models.TagBug {
		t.Errorf("expected Tag=bug, got %q", gotBug.Tag)
	}

	gotNoTag, err := repo.GetByID(ctx, noTagTask.ID)
	if err != nil {
		t.Fatalf("GetByID no tag: %v", err)
	}
	if gotNoTag.Tag != models.TagNone {
		t.Errorf("expected Tag='', got %q", gotNoTag.Tag)
	}

	featureTask.Tag = models.TagBug
	if err := repo.Update(ctx, featureTask); err != nil {
		t.Fatalf("Update tag: %v", err)
	}

	gotUpdated, err := repo.GetByID(ctx, featureTask.ID)
	if err != nil {
		t.Fatalf("GetByID after update: %v", err)
	}
	if gotUpdated.Tag != models.TagBug {
		t.Errorf("expected Tag=bug after update, got %q", gotUpdated.Tag)
	}

	allTasks, err := repo.ListByProject(ctx, "default", "")
	if err != nil {
		t.Fatalf("ListByProject: %v", err)
	}
	if len(allTasks) != 3 {
		t.Fatalf("expected 3 tasks, got %d", len(allTasks))
	}

	bugCount := 0
	featureCount := 0
	noTagCount := 0
	for _, task := range allTasks {
		switch task.Tag {
		case models.TagBug:
			bugCount++
		case models.TagFeature:
			featureCount++
		case models.TagNone:
			noTagCount++
		}
	}
	if bugCount != 2 {
		t.Errorf("expected 2 bug tasks, got %d", bugCount)
	}
	if featureCount != 0 {
		t.Errorf("expected 0 feature tasks, got %d", featureCount)
	}
	if noTagCount != 1 {
		t.Errorf("expected 1 no-tag task, got %d", noTagCount)
	}
}

// TestTaskRepo_ReorderTask_NonContiguousPositions tests reordering when display_order values have gaps
// This simulates the scenario in the Active column where Running/Queued tasks have non-contiguous positions
func TestTaskRepo_ReorderTask_NonContiguousPositions(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	task0 := &models.Task{ProjectID: "default", Title: "Task 0", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	task1 := &models.Task{ProjectID: "default", Title: "Task 1", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	task2 := &models.Task{ProjectID: "default", Title: "Task 2", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	task3 := &models.Task{ProjectID: "default", Title: "Task 3", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	task4 := &models.Task{ProjectID: "default", Title: "Task 4", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}

	repo.Create(ctx, task0) // display_order = 0
	repo.Create(ctx, task1) // display_order = 1
	repo.Create(ctx, task2) // display_order = 2
	repo.Create(ctx, task3) // display_order = 3
	repo.Create(ctx, task4) // display_order = 4

	// Delete task2 to create a gap (display_order will be: 0, 1, 3, 4)
	repo.Delete(ctx, task2.ID)

	// Now simulate dragging task0 to the end (position after task4)
	// The frontend fix should send position = task4.display_order + 1 = 5
	if err := repo.ReorderTask(ctx, task0.ID, 5); err != nil {
		t.Fatalf("ReorderTask: %v", err)
	}

	tasks, _ := repo.ListByProject(ctx, "default", "active")
	expectedOrder := []string{"Task 1", "Task 3", "Task 4", "Task 0"}
	if len(tasks) != len(expectedOrder) {
		t.Fatalf("expected %d tasks, got %d", len(expectedOrder), len(tasks))
	}
	for i, task := range tasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
	}
}

// TestTaskRepo_ReorderTask_SubZoneScenario tests the specific bug where tasks in a sub-zone
// (like Queued in Active column) couldn't be reordered to the end properly
func TestTaskRepo_ReorderTask_SubZoneScenario(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	// Simulate Running tasks (display_order 0, 1) and Queued tasks (display_order 2, 3, 4)
	running0 := &models.Task{ProjectID: "default", Title: "Running 0", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	running1 := &models.Task{ProjectID: "default", Title: "Running 1", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	queued0 := &models.Task{ProjectID: "default", Title: "Queued 0", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	queued1 := &models.Task{ProjectID: "default", Title: "Queued 1", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	queued2 := &models.Task{ProjectID: "default", Title: "Queued 2", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}

	repo.Create(ctx, running0) // display_order = 0
	repo.Create(ctx, running1) // display_order = 1
	repo.Create(ctx, queued0)  // display_order = 2
	repo.Create(ctx, queued1)  // display_order = 3
	repo.Create(ctx, queued2)  // display_order = 4

	// Drag Queued 0 (position 2) to the end of the Queued sub-zone
	// The frontend fix should send position = queued2.display_order + 1 = 5
	// Previously, it would send taskCards.length = 2 (only counting queued1 and queued2 after filtering)
	// which would result in no change since oldPosition=2, newPosition=2
	if err := repo.ReorderTask(ctx, queued0.ID, 5); err != nil {
		t.Fatalf("ReorderTask: %v", err)
	}

	tasks, _ := repo.ListByProject(ctx, "default", "active")
	expectedOrder := []string{"Running 0", "Running 1", "Queued 1", "Queued 2", "Queued 0"}
	if len(tasks) != len(expectedOrder) {
		t.Fatalf("expected %d tasks, got %d", len(expectedOrder), len(tasks))
	}
	for i, task := range tasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
	}
}

func TestTaskRepo_DeleteAllChat(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	execRepo := NewExecutionRepo(db)
	projectRepo := NewProjectRepo(db)
	agentRepo := NewLLMConfigRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	project1 := &models.Project{Name: "Test Project 1"}
	project2 := &models.Project{Name: "Test Project 2"}
	if err := projectRepo.Create(ctx, project1); err != nil {
		t.Fatalf("failed to create project1: %v", err)
	}
	if err := projectRepo.Create(ctx, project2); err != nil {
		t.Fatalf("failed to create project2: %v", err)
	}

	agent := &models.LLMConfig{
		Name:      "Test Agent",
		Provider:  models.ProviderAnthropic,
		Model:     "claude-3-sonnet-20240229",
		APIKey:    "test-key",
		IsDefault: true,
	}
	if err := agentRepo.Create(ctx, agent); err != nil {
		t.Fatalf("failed to create agent: %v", err)
	}

	chatTask1 := &models.Task{ProjectID: project1.ID, Title: "Chat 1", Category: models.CategoryChat, Status: models.StatusCompleted, Prompt: "hello"}
	chatTask2 := &models.Task{ProjectID: project1.ID, Title: "Chat 2", Category: models.CategoryChat, Status: models.StatusCompleted, Prompt: "world"}
	// Create non-chat task in project1 (should NOT be deleted)
	activeTask := &models.Task{ProjectID: project1.ID, Title: "Active Task", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"}
	// Create chat task in project2 (should NOT be deleted)
	chatTaskProject2 := &models.Task{ProjectID: project2.ID, Title: "Chat Other", Category: models.CategoryChat, Status: models.StatusCompleted, Prompt: "other"}

	repo.Create(ctx, chatTask1)
	repo.Create(ctx, chatTask2)
	repo.Create(ctx, activeTask)
	repo.Create(ctx, chatTaskProject2)

	// Create executions for chat tasks (should be cascade-deleted)
	exec1 := &models.Execution{TaskID: chatTask1.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: "hello"}
	exec2 := &models.Execution{TaskID: chatTask2.ID, AgentConfigID: agent.ID, Status: models.ExecCompleted, PromptSent: "world"}
	execRepo.Create(ctx, exec1)
	execRepo.Create(ctx, exec2)

	count, err := repo.DeleteAllChat(ctx, project1.ID)
	if err != nil {
		t.Fatalf("DeleteAllChat: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 tasks deleted, got %d", count)
	}

	task1, _ := repo.GetByID(ctx, chatTask1.ID)
	if task1 != nil {
		t.Error("expected chat task 1 to be deleted")
	}
	task2, _ := repo.GetByID(ctx, chatTask2.ID)
	if task2 != nil {
		t.Error("expected chat task 2 to be deleted")
	}

	e1, _ := execRepo.GetByID(ctx, exec1.ID)
	if e1 != nil {
		t.Error("expected execution 1 to be cascade-deleted")
	}
	e2, _ := execRepo.GetByID(ctx, exec2.ID)
	if e2 != nil {
		t.Error("expected execution 2 to be cascade-deleted")
	}

	activeResult, _ := repo.GetByID(ctx, activeTask.ID)
	if activeResult == nil {
		t.Error("expected active task to still exist")
	}

	otherResult, _ := repo.GetByID(ctx, chatTaskProject2.ID)
	if otherResult == nil {
		t.Error("expected chat task from project2 to still exist")
	}
}

func TestTaskRepo_DeleteAllChat_NoChatTasks(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active Task", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})

	count, err := repo.DeleteAllChat(ctx, "default")
	if err != nil {
		t.Fatalf("DeleteAllChat: %v", err)
	}
	if count != 0 {
		t.Errorf("expected 0 tasks deleted, got %d", count)
	}
}

func TestTaskRepo_ListByProjectWithSort_TitleAsc(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Zebra Task", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Apple Task", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Mango Task", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})

	// Create active task to ensure it's not affected
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active Task", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})

	tasks, err := repo.ListByProjectWithSort(ctx, "default", "", "title_asc")
	if err != nil {
		t.Fatalf("ListByProjectWithSort: %v", err)
	}

	var backlogTasks []models.Task
	for _, task := range tasks {
		if task.Category == models.CategoryBacklog {
			backlogTasks = append(backlogTasks, task)
		}
	}

	if len(backlogTasks) != 3 {
		t.Fatalf("expected 3 backlog tasks, got %d", len(backlogTasks))
	}

	expectedOrder := []string{"Apple Task", "Mango Task", "Zebra Task"}
	for i, task := range backlogTasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
	}
}

func TestTaskRepo_ListByProjectWithSort_TitleDesc(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Zebra Task", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Apple Task", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Mango Task", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})

	tasks, err := repo.ListByProjectWithSort(ctx, "default", "", "title_desc")
	if err != nil {
		t.Fatalf("ListByProjectWithSort: %v", err)
	}

	var backlogTasks []models.Task
	for _, task := range tasks {
		if task.Category == models.CategoryBacklog {
			backlogTasks = append(backlogTasks, task)
		}
	}

	expectedOrder := []string{"Zebra Task", "Mango Task", "Apple Task"}
	for i, task := range backlogTasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
	}
}

func TestTaskRepo_ListByProjectWithSort_PriorityDesc(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create tasks with different priorities
	task1 := &models.Task{ProjectID: "default", Title: "Low Priority", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 1}
	task2 := &models.Task{ProjectID: "default", Title: "High Priority", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 3}
	task3 := &models.Task{ProjectID: "default", Title: "Urgent Priority", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 4}
	task4 := &models.Task{ProjectID: "default", Title: "Normal Priority", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2}

	repo.Create(ctx, task1)
	repo.Create(ctx, task2)
	repo.Create(ctx, task3)
	repo.Create(ctx, task4)

	tasks, err := repo.ListByProjectWithSort(ctx, "default", "", "priority_desc")
	if err != nil {
		t.Fatalf("ListByProjectWithSort: %v", err)
	}

	var backlogTasks []models.Task
	for _, task := range tasks {
		if task.Category == models.CategoryBacklog {
			backlogTasks = append(backlogTasks, task)
		}
	}

	if len(backlogTasks) != 4 {
		t.Fatalf("expected 4 backlog tasks, got %d", len(backlogTasks))
	}

	expectedPriorities := []int{4, 3, 2, 1}
	for i, task := range backlogTasks {
		if task.Priority != expectedPriorities[i] {
			t.Errorf("position %d: expected priority %d, got %d", i, expectedPriorities[i], task.Priority)
		}
	}
}

func TestTaskRepo_ListByProjectWithSort_PriorityAsc(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task1 := &models.Task{ProjectID: "default", Title: "Low Priority", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 1}
	task2 := &models.Task{ProjectID: "default", Title: "High Priority", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 3}
	task3 := &models.Task{ProjectID: "default", Title: "Urgent Priority", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 4}

	repo.Create(ctx, task1)
	repo.Create(ctx, task2)
	repo.Create(ctx, task3)

	tasks, err := repo.ListByProjectWithSort(ctx, "default", "", "priority_asc")
	if err != nil {
		t.Fatalf("ListByProjectWithSort: %v", err)
	}

	var backlogTasks []models.Task
	for _, task := range tasks {
		if task.Category == models.CategoryBacklog {
			backlogTasks = append(backlogTasks, task)
		}
	}

	expectedPriorities := []int{1, 3, 4}
	for i, task := range backlogTasks {
		if task.Priority != expectedPriorities[i] {
			t.Errorf("position %d: expected priority %d, got %d", i, expectedPriorities[i], task.Priority)
		}
	}
}

func TestTaskRepo_ListByProjectWithSort_CreatedDesc(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create tasks in sequence
	task1 := &models.Task{ProjectID: "default", Title: "First", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2}
	task2 := &models.Task{ProjectID: "default", Title: "Second", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2}
	task3 := &models.Task{ProjectID: "default", Title: "Third", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2}

	repo.Create(ctx, task1)
	repo.Create(ctx, task2)
	repo.Create(ctx, task3)

	tasks, err := repo.ListByProjectWithSort(ctx, "default", "", "created_desc")
	if err != nil {
		t.Fatalf("ListByProjectWithSort: %v", err)
	}

	var backlogTasks []models.Task
	for _, task := range tasks {
		if task.Category == models.CategoryBacklog {
			backlogTasks = append(backlogTasks, task)
		}
	}

	expectedOrder := []string{"Third", "Second", "First"}
	for i, task := range backlogTasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
	}
}

func TestTaskRepo_ListByProjectWithSort_CreatedAsc(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	task1 := &models.Task{ProjectID: "default", Title: "First", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2}
	task2 := &models.Task{ProjectID: "default", Title: "Second", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2}
	task3 := &models.Task{ProjectID: "default", Title: "Third", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2}

	repo.Create(ctx, task1)
	repo.Create(ctx, task2)
	repo.Create(ctx, task3)

	tasks, err := repo.ListByProjectWithSort(ctx, "default", "", "created_asc")
	if err != nil {
		t.Fatalf("ListByProjectWithSort: %v", err)
	}

	var backlogTasks []models.Task
	for _, task := range tasks {
		if task.Category == models.CategoryBacklog {
			backlogTasks = append(backlogTasks, task)
		}
	}

	expectedOrder := []string{"First", "Second", "Third"}
	for i, task := range backlogTasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
	}
}

func TestTaskRepo_ListByProjectWithSort_OnlyBacklogCategory(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Backlog Z", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Backlog A", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active Z", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active A", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p", Priority: 2})

	// Fetch with sorting (should only affect backlog)
	tasks, err := repo.ListByProjectWithSort(ctx, "default", "", "title_asc")
	if err != nil {
		t.Fatalf("ListByProjectWithSort: %v", err)
	}

	var backlogTasks, activeTasks []models.Task
	for _, task := range tasks {
		if task.Category == models.CategoryBacklog {
			backlogTasks = append(backlogTasks, task)
		} else if task.Category == models.CategoryActive {
			activeTasks = append(activeTasks, task)
		}
	}

	// Backlog should be sorted by title
	if len(backlogTasks) != 2 {
		t.Fatalf("expected 2 backlog tasks, got %d", len(backlogTasks))
	}
	if backlogTasks[0].Title != "Backlog A" || backlogTasks[1].Title != "Backlog Z" {
		t.Errorf("backlog tasks not sorted correctly: got %q, %q", backlogTasks[0].Title, backlogTasks[1].Title)
	}

	// Active tasks should maintain default order (display_order, created_at)
	if len(activeTasks) != 2 {
		t.Fatalf("expected 2 active tasks, got %d", len(activeTasks))
	}
	// Active tasks are created in order Z, A so they should appear in that order (by display_order)
	if activeTasks[0].Title != "Active Z" || activeTasks[1].Title != "Active A" {
		t.Errorf("active tasks affected by backlog sort: got %q, %q", activeTasks[0].Title, activeTasks[1].Title)
	}
}

func TestTaskRepo_ListByProjectWithSort_CaseInsensitive(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create tasks with different case
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "apple", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Banana", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "CHERRY", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})

	tasks, err := repo.ListByProjectWithSort(ctx, "default", "", "title_asc")
	if err != nil {
		t.Fatalf("ListByProjectWithSort: %v", err)
	}

	var backlogTasks []models.Task
	for _, task := range tasks {
		if task.Category == models.CategoryBacklog {
			backlogTasks = append(backlogTasks, task)
		}
	}

	// Should be sorted case-insensitively
	expectedOrder := []string{"apple", "Banana", "CHERRY"}
	for i, task := range backlogTasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
	}
}

func TestTaskRepo_ListByProjectWithSort_BacklogCategoryFilter(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Zebra", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Apple", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active Task", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p", Priority: 2})

	// Fetch only backlog category with sorting
	tasks, err := repo.ListByProjectWithSort(ctx, "default", "backlog", "title_asc")
	if err != nil {
		t.Fatalf("ListByProjectWithSort: %v", err)
	}

	if len(tasks) != 2 {
		t.Fatalf("expected 2 tasks (backlog only), got %d", len(tasks))
	}

	expectedOrder := []string{"Apple", "Zebra"}
	for i, task := range tasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
		if task.Category != models.CategoryBacklog {
			t.Errorf("expected only backlog tasks, got %s", task.Category)
		}
	}
}

func TestTaskRepo_ListBoardByProjectWithCategorySorts_ProjectsUnicodePromptPreview(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	fullPrompt := strings.Repeat("a", 299) + "界" + "🙂full prompt tail"
	task := &models.Task{
		ProjectID: "default",
		Title:     "Unicode preview",
		Category:  models.CategoryBacklog,
		Status:    models.StatusPending,
		Prompt:    fullPrompt,
		Priority:  2,
	}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatalf("Create: %v", err)
	}

	boardTasks, err := repo.ListBoardByProjectWithCategorySorts(ctx, "default", "", "", "")
	if err != nil {
		t.Fatalf("ListBoardByProjectWithCategorySorts: %v", err)
	}
	if len(boardTasks) != 1 {
		t.Fatalf("expected 1 board task, got %d", len(boardTasks))
	}
	wantPreview := strings.Repeat("a", 299) + "界"
	if boardTasks[0].Prompt != wantPreview {
		t.Fatalf("board prompt = %q, want 300-code-point preview %q", boardTasks[0].Prompt, wantPreview)
	}
	if got := utf8.RuneCountInString(boardTasks[0].Prompt); got != BoardPromptPreviewCodePoints {
		t.Fatalf("board prompt has %d code points, want %d", got, BoardPromptPreviewCodePoints)
	}

	fullTasks, err := repo.ListByProjectWithCategorySorts(ctx, "default", "", "", "")
	if err != nil {
		t.Fatalf("ListByProjectWithCategorySorts: %v", err)
	}
	if len(fullTasks) != 1 || fullTasks[0].Prompt != fullPrompt {
		t.Fatalf("ordinary list did not retain full prompt")
	}
	got, err := repo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.Prompt != fullPrompt {
		t.Fatalf("GetByID prompt was truncated")
	}
}

func TestTaskRepo_ListBoardByProjectWithCategorySorts_ProjectsFailedAndMergedState(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	failed := &models.Task{ProjectID: "default", Title: "Failed board task", Category: models.CategoryBacklog, Status: models.StatusFailed, Prompt: strings.Repeat("f", BoardPromptPreviewCodePoints+25), Priority: 2}
	merged := &models.Task{ProjectID: "default", Title: "Merged board task", Category: models.CategoryCompleted, Status: models.StatusCompleted, MergeStatus: models.MergeStatusMerged, Prompt: strings.Repeat("m", BoardPromptPreviewCodePoints+25), Priority: 2}
	for _, task := range []*models.Task{failed, merged} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("Create %q: %v", task.Title, err)
		}
	}

	boardTasks, err := repo.ListBoardByProjectWithCategorySorts(ctx, "default", "", "", "")
	if err != nil {
		t.Fatalf("ListBoardByProjectWithCategorySorts: %v", err)
	}
	byID := make(map[string]models.Task, len(boardTasks))
	for _, task := range boardTasks {
		byID[task.ID] = task
	}
	if got := byID[failed.ID]; got.Status != models.StatusFailed {
		t.Fatalf("failed board status = %q, want %q", got.Status, models.StatusFailed)
	}
	if got := byID[merged.ID]; got.Status != models.StatusCompleted || got.MergeStatus != models.MergeStatusMerged {
		t.Fatalf("merged board state = status %q merge %q, want completed/merged", got.Status, got.MergeStatus)
	}
	for _, task := range boardTasks {
		if len([]rune(task.Prompt)) > BoardPromptPreviewCodePoints {
			t.Fatalf("board state projection hydrated an unbounded prompt for %q", task.Title)
		}
	}
}

func TestTaskRepo_ListBoardByProjectWithCategorySorts_PreservesOrderingAndMetadata(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	tasks := []*models.Task{
		{
			ProjectID:               "default",
			Title:                   "Zulu backlog",
			Category:                models.CategoryBacklog,
			Status:                  models.StatusPending,
			Prompt:                  strings.Repeat("z", BoardPromptPreviewCodePoints+50),
			Priority:                4,
			Tag:                     models.TagBug,
			ChainConfig:             `{"enabled":true,"trigger":"on_completion"}`,
			SwarmRole:               models.SwarmRoleParent,
			SwarmStatus:             "planning",
			SwarmConfig:             `{"mode":"autonomous","max_workers":2,"merger_enabled":true}`,
			SwarmSequence:           3,
			WorktreePath:            "/tmp/worktree",
			WorktreeBranch:          "task/branch",
			AutoMerge:               true,
			AutoMergeOnGoalAchieved: true,
			MergeTargetBranch:       "main", MergeStatus: models.MergeStatusPending,
			BaseBranch:     "main",
			BaseCommitSHA:  strings.Repeat("a", 40),
			LineageDepth:   2,
			CreatedVia:     models.TaskOriginSlack,
			TelegramChatID: 42,
		},
		{ProjectID: "default", Title: "Alpha backlog", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "short backlog", Priority: 1},
		{ProjectID: "default", Title: "Zulu completed", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "short completed", Priority: 2},
		{ProjectID: "default", Title: "Alpha completed", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "another completed", Priority: 3},
	}
	for i, task := range tasks {
		if i == 0 {
			goal := &models.TaskGoal{Objective: "preserve goal badge"}
			if err := repo.CreateWithGoal(ctx, task, goal); err != nil {
				t.Fatalf("CreateWithGoal: %v", err)
			}
			continue
		}
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("Create task %d: %v", i, err)
		}
	}

	fullTasks, err := repo.ListByProjectWithCategorySorts(ctx, "default", "", "title_desc", "title_asc")
	if err != nil {
		t.Fatalf("ListByProjectWithCategorySorts: %v", err)
	}
	boardTasks, err := repo.ListBoardByProjectWithCategorySorts(ctx, "default", "", "title_desc", "title_asc")
	if err != nil {
		t.Fatalf("ListBoardByProjectWithCategorySorts: %v", err)
	}
	if len(boardTasks) != len(fullTasks) {
		t.Fatalf("board task count = %d, want %d", len(boardTasks), len(fullTasks))
	}
	for i := range fullTasks {
		if boardTasks[i].ID != fullTasks[i].ID {
			t.Fatalf("board task %d ID = %q, want ordered ID %q", i, boardTasks[i].ID, fullTasks[i].ID)
		}
		projected := boardTasks[i]
		if projected.BoardRevision == 0 || projected.BoardRevision != boardTasks[0].BoardRevision {
			t.Fatal("expected one owner revision per board read")
		}
		projected.BoardRevision = 0
		projected.Prompt = fullTasks[i].Prompt
		if !reflect.DeepEqual(projected, fullTasks[i]) {
			t.Fatalf("board task %q metadata differs from full list\nboard: %#v\nfull: %#v", boardTasks[i].ID, projected, fullTasks[i])
		}
	}
}

func TestTaskRepo_ListByProjectWithCategorySorts_CompletedTitleAsc(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Zulu Done", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Alpha Done", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Mike Done", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active Task", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p", Priority: 2})

	tasks, err := repo.ListByProjectWithCategorySorts(ctx, "default", "", "", "title_asc")
	if err != nil {
		t.Fatalf("ListByProjectWithCategorySorts: %v", err)
	}

	var completedTasks []models.Task
	for _, task := range tasks {
		if task.Category == models.CategoryCompleted {
			completedTasks = append(completedTasks, task)
		}
	}

	if len(completedTasks) != 3 {
		t.Fatalf("expected 3 completed tasks, got %d", len(completedTasks))
	}

	expectedOrder := []string{"Alpha Done", "Mike Done", "Zulu Done"}
	for i, task := range completedTasks {
		if task.Title != expectedOrder[i] {
			t.Errorf("position %d: expected %q, got %q", i, expectedOrder[i], task.Title)
		}
	}
}

func TestTaskRepo_ListByProjectWithCategorySorts_BacklogAndCompletedIndependent(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Backlog Z", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 1})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Backlog A", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p", Priority: 4})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Completed Z", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Completed A", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p", Priority: 3})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active Z", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p", Priority: 2})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Active A", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p", Priority: 2})

	tasks, err := repo.ListByProjectWithCategorySorts(ctx, "default", "", "priority_desc", "title_asc")
	if err != nil {
		t.Fatalf("ListByProjectWithCategorySorts: %v", err)
	}

	var backlogTasks, completedTasks, activeTasks []models.Task
	for _, task := range tasks {
		switch task.Category {
		case models.CategoryBacklog:
			backlogTasks = append(backlogTasks, task)
		case models.CategoryCompleted:
			completedTasks = append(completedTasks, task)
		case models.CategoryActive:
			activeTasks = append(activeTasks, task)
		}
	}

	if len(backlogTasks) != 2 || len(completedTasks) != 2 || len(activeTasks) != 2 {
		t.Fatalf("unexpected category counts: backlog=%d completed=%d active=%d", len(backlogTasks), len(completedTasks), len(activeTasks))
	}

	if backlogTasks[0].Title != "Backlog A" || backlogTasks[1].Title != "Backlog Z" {
		t.Errorf("backlog sort mismatch: got %q, %q", backlogTasks[0].Title, backlogTasks[1].Title)
	}
	if completedTasks[0].Title != "Completed A" || completedTasks[1].Title != "Completed Z" {
		t.Errorf("completed sort mismatch: got %q, %q", completedTasks[0].Title, completedTasks[1].Title)
	}
	// Active tasks should remain in default display_order sequence.
	if activeTasks[0].Title != "Active Z" || activeTasks[1].Title != "Active A" {
		t.Errorf("active tasks affected by category sorts: got %q, %q", activeTasks[0].Title, activeTasks[1].Title)
	}
}

func TestTaskRepo_CountRunningByProject(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Running 1", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Running 2", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Pending 1", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})

	projRepo := NewProjectRepo(db)
	p2 := &models.Project{Name: "Project 2"}
	projRepo.Create(ctx, p2)
	repo.Create(ctx, &models.Task{ProjectID: p2.ID, Title: "P2 Running", Category: models.CategoryActive, Status: models.StatusRunning, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: p2.ID, Title: "P2 Completed", Category: models.CategoryCompleted, Status: models.StatusCompleted, Prompt: "p"})

	count, err := repo.CountRunningByProject(ctx, "default")
	if err != nil {
		t.Fatalf("CountRunningByProject: %v", err)
	}
	if count != 2 {
		t.Errorf("expected 2 running tasks for default project, got %d", count)
	}

	count, err = repo.CountRunningByProject(ctx, p2.ID)
	if err != nil {
		t.Fatalf("CountRunningByProject p2: %v", err)
	}
	if count != 1 {
		t.Errorf("expected 1 running task for project 2, got %d", count)
	}

	total, err := repo.CountRunningTotal(ctx)
	if err != nil {
		t.Fatalf("CountRunningTotal: %v", err)
	}
	if total != 3 {
		t.Errorf("expected 3 total running tasks, got %d", total)
	}
}

func TestTaskRepo_SearchByTitle(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Fix login bug", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Add authentication", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Login page redesign", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"})
	// Chat tasks should be excluded
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Chat about login", Category: models.CategoryChat, Status: models.StatusPending, Prompt: "p"})

	// Search for "login" - should find 2 non-chat tasks
	results, err := repo.SearchByTitle(ctx, "default", "login")
	if err != nil {
		t.Fatalf("SearchByTitle: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results for 'login', got %d", len(results))
	}
	// Results should not include chat task
	for _, r := range results {
		if r.Category == models.CategoryChat {
			t.Errorf("expected no chat tasks in results, got category=%s title=%q", r.Category, r.Title)
		}
	}

	authResults, err := repo.SearchByTitle(ctx, "default", "auth")
	if err != nil {
		t.Fatalf("SearchByTitle auth: %v", err)
	}
	if len(authResults) != 1 {
		t.Fatalf("expected 1 result for 'auth', got %d", len(authResults))
	}
	if authResults[0].Title != "Add authentication" {
		t.Errorf("expected 'Add authentication', got %q", authResults[0].Title)
	}

	noResults, err := repo.SearchByTitle(ctx, "default", "nonexistent")
	if err != nil {
		t.Fatalf("SearchByTitle nonexistent: %v", err)
	}
	if len(noResults) != 0 {
		t.Errorf("expected 0 results for 'nonexistent', got %d", len(noResults))
	}
}

func TestTaskRepo_SearchByTitle_ExactMatchFirst(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create tasks where one has an exact title match
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Fix something with login", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "login", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "p"})
	repo.Create(ctx, &models.Task{ProjectID: "default", Title: "Login page fixes", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "p"})

	results, err := repo.SearchByTitle(ctx, "default", "login")
	if err != nil {
		t.Fatalf("SearchByTitle: %v", err)
	}
	if len(results) < 2 {
		t.Fatalf("expected at least 2 results, got %d", len(results))
	}
	// Exact match should be first (case-insensitive)
	if results[0].Title != "login" {
		t.Errorf("expected exact match 'login' first, got %q", results[0].Title)
	}
}

func TestTaskRepo_ListStaleQueuedTasks(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	// Create a stale queued task (active + queued, old updated_at)
	staleTask := &models.Task{
		ProjectID: "default",
		Title:     "Stale Queued",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "test",
	}
	if err := repo.Create(ctx, staleTask); err != nil {
		t.Fatalf("Create stale task: %v", err)
	}
	if err := repo.UpdateStatus(ctx, staleTask.ID, models.StatusQueued); err != nil {
		t.Fatalf("UpdateStatus stale task: %v", err)
	}
	_, err := db.ExecContext(ctx,
		`UPDATE tasks SET updated_at = datetime('now', '-15 minutes') WHERE id = ?`, staleTask.ID)
	if err != nil {
		t.Fatalf("Set stale updated_at: %v", err)
	}

	// Create a recent queued task (should NOT be found)
	recentTask := &models.Task{
		ProjectID: "default",
		Title:     "Recent Queued",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "test",
	}
	if err := repo.Create(ctx, recentTask); err != nil {
		t.Fatalf("Create recent task: %v", err)
	}
	if err := repo.UpdateStatus(ctx, recentTask.ID, models.StatusQueued); err != nil {
		t.Fatalf("UpdateStatus recent task: %v", err)
	}

	// Create a pending task (should NOT be found — wrong status)
	pendingTask := &models.Task{
		ProjectID: "default",
		Title:     "Pending Task",
		Category:  models.CategoryActive,
		Status:    models.StatusPending,
		Prompt:    "test",
	}
	if err := repo.Create(ctx, pendingTask); err != nil {
		t.Fatalf("Create pending task: %v", err)
	}

	staleTasks, err := repo.ListStaleQueuedTasks(ctx, 10*time.Minute)
	if err != nil {
		t.Fatalf("ListStaleQueuedTasks: %v", err)
	}

	if len(staleTasks) != 1 {
		t.Fatalf("expected 1 stale queued task, got %d", len(staleTasks))
	}
	if staleTasks[0].ID != staleTask.ID {
		t.Errorf("expected stale task ID=%s, got %s", staleTask.ID, staleTasks[0].ID)
	}
}

func TestTaskRepo_AdmissionOwnershipExcludesSchedulerRecoveryAndClaim(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	taskRepo := NewTaskRepo(db, nil)
	execRepo := NewExecutionRepo(db)
	inputRepo := NewThreadInputRepo(db)

	withRunningFollowup := &models.Task{ProjectID: "default", Title: "running follow-up", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "original"}
	if err := taskRepo.Create(ctx, withRunningFollowup); err != nil {
		t.Fatal(err)
	}
	if err := taskRepo.UpdateStatus(ctx, withRunningFollowup.ID, models.StatusQueued); err != nil {
		t.Fatal(err)
	}
	active := &models.Execution{TaskID: withRunningFollowup.ID, Status: models.ExecRunning, PromptSent: "follow-up", IsFollowup: true}
	if err := execRepo.Create(ctx, active); err != nil {
		t.Fatal(err)
	}

	withPendingInput := &models.Task{ProjectID: "default", Title: "pending input", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "original"}
	if err := taskRepo.Create(ctx, withPendingInput); err != nil {
		t.Fatal(err)
	}
	prior := &models.Execution{TaskID: withPendingInput.ID, Status: models.ExecCompleted, PromptSent: "prior turn"}
	if err := execRepo.Create(ctx, prior); err != nil {
		t.Fatal(err)
	}
	if err := taskRepo.UpdateStatus(ctx, withPendingInput.ID, models.StatusQueued); err != nil {
		t.Fatal(err)
	}
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: withPendingInput.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "queued follow-up"}
	if err := inputRepo.CreateQueued(ctx, queued); err != nil {
		t.Fatal(err)
	}

	withReservation := &models.Task{ProjectID: "default", Title: "reserved run", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "original"}
	if err := taskRepo.Create(ctx, withReservation); err != nil {
		t.Fatal(err)
	}
	if err := taskRepo.UpdateStatus(ctx, withReservation.ID, models.StatusQueued); err != nil {
		t.Fatal(err)
	}
	reservationFixture := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO automations (id, project_id, stable_key, name) VALUES ('admission-auto', 'default', 'admission-auto', 'Admission')`, nil},
		{`INSERT INTO automation_versions (id, project_id, automation_id, version, adapter_key) VALUES ('admission-version', 'default', 'admission-auto', 1, 'test')`, nil},
		{`INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role) VALUES ('admission-node', 'default', 'admission-auto', 'admission-version', 'trigger', 'Trigger', 'trigger', 'trigger')`, nil},
		{`INSERT INTO automation_invocations (id, project_id, automation_id, version_id, trigger_node_id, trigger_resource_type, trigger_resource_id, occurrence_key) VALUES ('admission-invocation', 'default', 'admission-auto', 'admission-version', 'admission-node', 'schedule', 'fixture', 'fixture')`, nil},
		{`INSERT INTO automation_dispatch_outbox (id, invocation_id, task_id) VALUES ('admission-dispatch', 'admission-invocation', ?)`, []any{withReservation.ID}},
		{`INSERT INTO automation_task_run_reservations (task_id, dispatch_id, project_id) VALUES (?, 'admission-dispatch', 'default')`, []any{withReservation.ID}},
	}
	for _, statement := range reservationFixture {
		if _, err := db.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatalf("create reservation fixture: %v", err)
		}
	}

	if _, err := db.ExecContext(ctx, `UPDATE tasks SET updated_at = datetime('now', '-15 minutes') WHERE id IN (?, ?, ?)`, withRunningFollowup.ID, withPendingInput.ID, withReservation.ID); err != nil {
		t.Fatal(err)
	}
	stale, err := taskRepo.ListStaleQueuedTasks(ctx, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(stale) != 0 {
		t.Fatalf("admission-owned tasks must not be stale-recovery candidates: %#v", stale)
	}

	if err := taskRepo.UpdateStatus(ctx, withRunningFollowup.ID, models.StatusPending); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := taskRepo.ClaimTaskForDispatch(ctx, withRunningFollowup.ID); err != nil || claimed {
		t.Fatalf("atomic dispatch claim must reject a running follow-up: claimed=%v err=%v", claimed, err)
	}
	if err := taskRepo.UpdateStatus(ctx, withPendingInput.ID, models.StatusPending); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := taskRepo.ClaimTaskForDispatch(ctx, withPendingInput.ID); err != nil || claimed {
		t.Fatalf("atomic dispatch claim must reject a pending FIFO input: claimed=%v err=%v", claimed, err)
	}
	if err := taskRepo.UpdateStatus(ctx, withReservation.ID, models.StatusPending); err != nil {
		t.Fatal(err)
	}
	if _, claimed, err := taskRepo.ClaimTaskForDispatch(ctx, withReservation.ID); err != nil || claimed {
		t.Fatalf("atomic dispatch claim must reject an Automation reservation: claimed=%v err=%v", claimed, err)
	}
}

func TestTaskRepo_FirstTurnQueuedInputStillAllowsSchedulerAndAtomicDispatch(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	taskRepo := NewTaskRepo(db, nil)
	inputRepo := NewThreadInputRepo(db)
	task := &models.Task{ProjectID: "default", Title: "first turn with queued follow-up", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "original prompt"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	queued := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, TaskID: task.ID, InputMode: models.ThreadInputModeQueued, InputStatus: models.ThreadInputPending, Content: "follow-up"}
	if err := inputRepo.CreateQueued(ctx, queued); err != nil {
		t.Fatal(err)
	}

	listed, err := taskRepo.ListActivePendingAdmissions(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != task.ID {
		t.Fatalf("scheduler must retain a fresh first turn with queued follow-ups: %#v", listed)
	}
	claim, claimed, err := taskRepo.ClaimTaskForDispatch(ctx, task.ID)
	if err != nil || !claimed {
		t.Fatalf("atomic dispatch must claim the original first turn: claim=%#v claimed=%v err=%v", claim, claimed, err)
	}
	pending, err := inputRepo.ListPendingForTask(ctx, task.ID)
	if err != nil || len(pending) != 1 || pending[0].ID != queued.ID {
		t.Fatalf("dispatch claim must preserve queued FIFO input: %#v err=%v", pending, err)
	}
}

func TestTaskRepo_ReclaimStaleQueuedTaskRejectsOwnerAddedAfterListing(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	taskRepo := NewTaskRepo(db, nil)
	task := &models.Task{ProjectID: "default", Title: "stale snapshot race", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "original"}
	if err := taskRepo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := taskRepo.UpdateStatus(ctx, task.ID, models.StatusQueued); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET updated_at = datetime('now', '-15 minutes') WHERE id = ?`, task.ID); err != nil {
		t.Fatal(err)
	}
	stale, err := taskRepo.ListStaleQueuedTasks(ctx, 10*time.Minute)
	if err != nil || len(stale) != 1 || stale[0].ID != task.ID {
		t.Fatalf("expected ownerless stale snapshot: %#v err=%v", stale, err)
	}

	active := &models.Execution{TaskID: task.ID, Status: models.ExecRunning, PromptSent: "follow-up admitted after listing", IsFollowup: true}
	if err := NewExecutionRepo(db).Create(ctx, active); err != nil {
		t.Fatal(err)
	}
	reclaimed, err := taskRepo.ReclaimStaleQueuedTask(ctx, task.ID, 10*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if reclaimed {
		t.Fatal("stale reclaim must lose when ownership appears after listing")
	}
	stored, err := taskRepo.GetByID(ctx, task.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != models.StatusQueued {
		t.Fatalf("owner-added race changed task status to %s", stored.Status)
	}
}

func TestTaskRepo_ListTaskReferencesUsesCompactProjection(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	task := &models.Task{
		ProjectID:      "default",
		Title:          "Compact reference task",
		ModelSelection: models.TaskModelAuto,
		Category:       models.CategoryActive,
		Priority:       4,
		Status:         models.StatusPending,
		Prompt:         strings.Repeat("p", 64*1024),
		ChainConfig:    `{"enabled":true,"payload":"` + strings.Repeat("c", 16*1024) + `"}`,
		SwarmConfig:    `{"payload":"` + strings.Repeat("s", 16*1024) + `"}`,
	}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatalf("create task: %v", err)
	}
	if err := NewTaskGoalRepo(db).CreateOrReplace(ctx, &models.TaskGoal{
		TaskID: task.ID, GoalID: "compact-reference-goal", Objective: "finish", Status: models.TaskGoalStatusActive,
	}); err != nil {
		t.Fatalf("create goal: %v", err)
	}

	references, err := repo.ListTaskReferences(ctx, "default")
	if err != nil {
		t.Fatalf("ListTaskReferences: %v", err)
	}
	if len(references) != 1 {
		t.Fatalf("reference count = %d, want 1", len(references))
	}
	got := references[0]
	if got.ID != task.ID || got.ProjectID != "default" || got.Title != task.Title || got.Category != task.Category || got.Priority != task.Priority || got.Status != task.Status {
		t.Fatalf("reference identity fields changed: %+v", got)
	}
	if got.Prompt != strings.Repeat("p", BoardPromptPreviewCodePoints) {
		t.Fatalf("prompt length = %d, want %d", len(got.Prompt), BoardPromptPreviewCodePoints)
	}
	if !got.ChainEnabled || !got.HasGoal {
		t.Fatalf("derived metadata = chain:%t goal:%t, want both true", got.ChainEnabled, got.HasGoal)
	}
	if got.AgentID != nil || got.AgentDefinitionID != nil || got.ParentTaskID != nil || got.AutomationCapacityQueued {
		t.Fatalf("unexpected optional metadata: %+v", got)
	}

	empty, err := repo.ListTaskReferences(ctx, "missing-project")
	if err != nil {
		t.Fatalf("empty ListTaskReferences: %v", err)
	}
	if empty == nil || len(empty) != 0 {
		t.Fatalf("empty references = %#v, want non-nil empty slice", empty)
	}
}

func TestTaskRepo_ListTaskReferencesHandlesMalformedChainConfigAndRunnableSwarmChild(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	projectRepo := NewProjectRepo(db)
	ctx := persistence.WithServerMaintenance(context.Background())

	foreignProject := &models.Project{Name: "Foreign task reference project", RepoPath: t.TempDir()}
	if err := projectRepo.Create(defaultProjectFixtureContext(ctx), foreignProject); err != nil {
		t.Fatalf("create foreign project: %v", err)
	}

	parent := &models.Task{
		ProjectID: "default", Title: "Blocked swarm parent", Category: models.CategoryActive,
		Status: models.StatusBlocked, SwarmRole: models.SwarmRoleParent, ChainConfig: `{"enabled":true}`,
	}
	if err := repo.Create(ctx, parent); err != nil {
		t.Fatalf("create parent: %v", err)
	}
	parentID := parent.ID
	child := &models.Task{
		ProjectID: "default", Title: "Runnable swarm child", Category: models.CategoryActive,
		Status: models.StatusPending, SwarmRole: models.SwarmRoleWorker, ParentTaskID: &parentID,
	}
	if err := repo.Create(ctx, child); err != nil {
		t.Fatalf("create child: %v", err)
	}

	ordinaryParent := &models.Task{
		ProjectID: "default", Title: "Blocked ordinary parent", Category: models.CategoryActive,
		Status: models.StatusBlocked, SwarmRole: models.SwarmRoleParent,
	}
	if err := repo.Create(ctx, ordinaryParent); err != nil {
		t.Fatalf("create ordinary parent: %v", err)
	}
	ordinaryParentID := ordinaryParent.ID
	if err := repo.Create(ctx, &models.Task{
		ProjectID: "default", Title: "Runnable chained child", Category: models.CategoryActive,
		Status: models.StatusPending, ParentTaskID: &ordinaryParentID,
	}); err != nil {
		t.Fatalf("create ordinary child: %v", err)
	}

	foreignParent := &models.Task{
		ProjectID: "default", Title: "Blocked scoped parent", Category: models.CategoryActive,
		Status: models.StatusBlocked, SwarmRole: models.SwarmRoleParent,
	}
	if err := repo.Create(ctx, foreignParent); err != nil {
		t.Fatalf("create scoped parent: %v", err)
	}
	foreignParentID := foreignParent.ID
	if err := repo.Create(ctx, &models.Task{
		ProjectID: foreignProject.ID, Title: "Foreign runnable swarm child", Category: models.CategoryActive,
		Status: models.StatusPending, SwarmRole: models.SwarmRoleWorker, ParentTaskID: &foreignParentID,
	}); err != nil {
		t.Fatalf("create foreign child: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET chain_config = ? WHERE id = ?`, "{invalid", parent.ID); err != nil {
		t.Fatalf("store malformed chain config: %v", err)
	}

	references, err := repo.ListTaskReferences(ctx, "default")
	if err != nil {
		t.Fatalf("ListTaskReferences: %v", err)
	}
	byID := make(map[string]persistence.TaskReference, len(references))
	for _, reference := range references {
		byID[reference.ID] = reference
	}
	for _, test := range []struct {
		name              string
		id                string
		wantRunnableChild bool
		wantChainEnabled  bool
	}{
		{name: "same-project swarm child", id: parent.ID, wantRunnableChild: true},
		{name: "ordinary chained child", id: ordinaryParent.ID},
		{name: "foreign-project swarm child", id: foreignParent.ID},
	} {
		reference, ok := byID[test.id]
		if !ok {
			t.Fatalf("%s: parent reference missing", test.name)
		}
		if reference.HasRunnableSwarmChild != test.wantRunnableChild {
			t.Errorf("%s: HasRunnableSwarmChild = %t, want %t", test.name, reference.HasRunnableSwarmChild, test.wantRunnableChild)
		}
		if reference.ChainEnabled != test.wantChainEnabled {
			t.Errorf("%s: ChainEnabled = %t, want %t", test.name, reference.ChainEnabled, test.wantChainEnabled)
		}
	}
}

func TestTaskRepo_ListTasksForDiscovery_UsesCompactProjection(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	parent := &models.Task{
		ProjectID: "default",
		Title:     "Discovery parent",
		Category:  models.CategoryActive,
		Priority:  2,
		Status:    models.StatusRunning,
		Prompt:    "parent prompt",
	}
	if err := repo.Create(ctx, parent); err != nil {
		t.Fatalf("create parent: %v", err)
	}

	largePrompt := strings.Repeat("p", 64*1024)
	largeChainConfig := `{"payload":"` + strings.Repeat("c", 16*1024) + `"}`
	largeSwarmConfig := `{"payload":"` + strings.Repeat("s", 16*1024) + `"}`
	child := &models.Task{
		ProjectID:    "default",
		Title:        "Discovery compact worker",
		Category:     models.CategoryActive,
		Priority:     4,
		Status:       models.StatusRunning,
		Prompt:       largePrompt,
		ParentTaskID: &parent.ID,
		ChainConfig:  largeChainConfig,
		SwarmRole:    models.SwarmRoleWorker,
		SwarmConfig:  largeSwarmConfig,
	}
	if err := repo.Create(ctx, child); err != nil {
		t.Fatalf("create child: %v", err)
	}

	tasks, total, err := repo.ListTasksForDiscovery(ctx, "default", persistence.TaskDiscoveryFilter{Query: child.Title})
	if err != nil {
		t.Fatalf("ListTasksForDiscovery: %v", err)
	}
	if total != 1 || len(tasks) != 1 {
		t.Fatalf("expected one compact discovery result, got total=%d len=%d", total, len(tasks))
	}
	got := tasks[0]
	if got.ID != child.ID || got.Title != child.Title || got.Category != child.Category || got.Status != child.Status || got.Priority != child.Priority || got.UpdatedAt.IsZero() {
		t.Fatalf("discovery fields changed: %+v", got)
	}
	if got.ParentTaskID == nil || *got.ParentTaskID != parent.ID || got.SwarmRole != models.SwarmRoleWorker {
		t.Fatalf("optional discovery fields changed: %+v", got)
	}
	if got.Prompt != "" || got.ChainConfig != "" || got.SwarmConfig != "" {
		t.Fatalf("discovery materialized unreturned payloads: prompt=%d chain_config=%d swarm_config=%d", len(got.Prompt), len(got.ChainConfig), len(got.SwarmConfig))
	}
}

func TestTaskRepo_ListTasksForDiscovery(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	projectRepo := NewProjectRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	project2 := &models.Project{Name: "Discovery Project 2"}
	if err := projectRepo.Create(ctx, project2); err != nil {
		t.Fatalf("Create project2: %v", err)
	}

	mk := func(projectID, title string, category models.TaskCategory, status models.TaskStatus) *models.Task {
		task := &models.Task{ProjectID: projectID, Title: title, Category: category, Status: status, Prompt: "p"}
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("Create %q: %v", title, err)
		}
		if err := repo.UpdateStatus(ctx, task.ID, status); err != nil {
			t.Fatalf("UpdateStatus %q: %v", title, err)
		}
		return task
	}

	exact := mk("default", "Deploy pipeline", models.CategoryActive, models.StatusPending)
	mk("default", "Deploy pipeline docs", models.CategoryBacklog, models.StatusPending)
	mk("default", "Refactor deploy hooks", models.CategoryActive, models.StatusRunning)
	mk("default", "Unrelated cleanup", models.CategoryCompleted, models.StatusCompleted)
	// Internal chat row must never appear in discovery.
	mk("default", "Deploy pipeline chat", models.CategoryChat, models.StatusCompleted)
	// Other project row must never appear.
	mk(project2.ID, "Deploy pipeline elsewhere", models.CategoryActive, models.StatusPending)

	// Partial title matching: substring "deploy" matches three non-chat rows in
	// this project (chat + other-project rows excluded).
	partial, partialTotal, err := repo.ListTasksForDiscovery(ctx, "default", persistence.TaskDiscoveryFilter{Query: "deploy"})
	if err != nil {
		t.Fatalf("ListTasksForDiscovery partial query: %v", err)
	}
	if partialTotal != 3 || len(partial) != 3 {
		t.Fatalf("expected 3 partial matches, got total=%d len=%d", partialTotal, len(partial))
	}
	prefixTitles := map[string]bool{
		"Deploy pipeline":      false,
		"Deploy pipeline docs": false,
	}
	for _, task := range partial[:2] {
		if _, ok := prefixTitles[task.Title]; !ok {
			t.Fatalf("title relevance ordering changed: prefix result %q was not expected", task.Title)
		}
		prefixTitles[task.Title] = true
	}
	if !prefixTitles["Deploy pipeline"] || !prefixTitles["Deploy pipeline docs"] || partial[2].Title != "Refactor deploy hooks" {
		t.Fatalf("title relevance ordering changed: %#v", partial)
	}
	for _, task := range partial {
		if task.Category == models.CategoryChat {
			t.Fatalf("chat row leaked into discovery: %q", task.Title)
		}
	}

	// Exact title query ranks the exact match ahead of prefix/contains matches.
	tasks, total, err := repo.ListTasksForDiscovery(ctx, "default", persistence.TaskDiscoveryFilter{Query: "Deploy pipeline"})
	if err != nil {
		t.Fatalf("ListTasksForDiscovery exact query: %v", err)
	}
	if total != 2 {
		t.Fatalf("expected 2 matches for 'Deploy pipeline', got %d", total)
	}
	if len(tasks) == 0 || tasks[0].ID != exact.ID {
		t.Fatalf("expected exact title match first, got %+v", tasks)
	}

	activeTasks, activeTotal, err := repo.ListTasksForDiscovery(ctx, "default", persistence.TaskDiscoveryFilter{Category: string(models.CategoryActive)})
	if err != nil {
		t.Fatalf("ListTasksForDiscovery category: %v", err)
	}
	if activeTotal != 2 || len(activeTasks) != 2 {
		t.Fatalf("expected 2 active tasks, got total=%d len=%d", activeTotal, len(activeTasks))
	}
	for _, task := range activeTasks {
		if task.Category != models.CategoryActive {
			t.Fatalf("unexpected category %q", task.Category)
		}
	}

	runningTasks, runningTotal, err := repo.ListTasksForDiscovery(ctx, "default", persistence.TaskDiscoveryFilter{Status: string(models.StatusRunning)})
	if err != nil {
		t.Fatalf("ListTasksForDiscovery status: %v", err)
	}
	if runningTotal != 1 || len(runningTasks) != 1 || runningTasks[0].Title != "Refactor deploy hooks" {
		t.Fatalf("expected single running task, got total=%d len=%d", runningTotal, len(runningTasks))
	}

	// Deterministic ordering without query: updated_at DESC, id ASC.
	all, allTotal, err := repo.ListTasksForDiscovery(ctx, "default", persistence.TaskDiscoveryFilter{})
	if err != nil {
		t.Fatalf("ListTasksForDiscovery all: %v", err)
	}
	if allTotal != 4 {
		t.Fatalf("expected 4 non-chat tasks, got %d", allTotal)
	}
	for i := 1; i < len(all); i++ {
		prev, cur := all[i-1], all[i]
		if cur.UpdatedAt.After(prev.UpdatedAt) {
			t.Fatalf("results not ordered by updated_at DESC at index %d", i)
		}
		if cur.UpdatedAt.Equal(prev.UpdatedAt) && cur.ID < prev.ID {
			t.Fatalf("ties not ordered by id ASC at index %d", i)
		}
	}

	// Result bounds + pagination.
	page1, page1Total, err := repo.ListTasksForDiscovery(ctx, "default", persistence.TaskDiscoveryFilter{Limit: 2, Offset: 0})
	if err != nil {
		t.Fatalf("ListTasksForDiscovery page1: %v", err)
	}
	if page1Total != 4 || len(page1) != 2 {
		t.Fatalf("expected page1 total=4 len=2, got total=%d len=%d", page1Total, len(page1))
	}
	page2, _, err := repo.ListTasksForDiscovery(ctx, "default", persistence.TaskDiscoveryFilter{Limit: 2, Offset: 2})
	if err != nil {
		t.Fatalf("ListTasksForDiscovery page2: %v", err)
	}
	if len(page2) != 2 {
		t.Fatalf("expected page2 len=2, got %d", len(page2))
	}
	seen := map[string]bool{}
	for _, task := range append(append([]models.Task{}, page1...), page2...) {
		if seen[task.ID] {
			t.Fatalf("pagination returned duplicate task %q", task.ID)
		}
		seen[task.ID] = true
	}
}

func TestTaskRepo_ListTasksForDiscoveryOrdersIdenticalTimestampsByID(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	projectRepo := NewProjectRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	project := &models.Project{Name: "Identical timestamp discovery project"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}

	var expectedIDs []string
	for _, title := range []string{"Tie task A", "Tie task B", "Tie task C"} {
		task := &models.Task{
			ProjectID: project.ID,
			Title:     title,
			Category:  models.CategoryActive,
			Status:    models.StatusPending,
			Prompt:    "p",
		}
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("create %q: %v", title, err)
		}
		expectedIDs = append(expectedIDs, task.ID)
	}
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE project_id = ?`, time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC), project.ID); err != nil {
		t.Fatalf("set identical timestamps: %v", err)
	}

	got, total, err := repo.ListTasksForDiscovery(ctx, project.ID, persistence.TaskDiscoveryFilter{Limit: 20})
	if err != nil {
		t.Fatalf("ListTasksForDiscovery: %v", err)
	}
	if total != len(expectedIDs) || len(got) != len(expectedIDs) {
		t.Fatalf("discovery result size = total %d len %d, want %d", total, len(got), len(expectedIDs))
	}

	sort.Strings(expectedIDs)
	for i, task := range got {
		if task.ID != expectedIDs[i] {
			t.Fatalf("identical-timestamp result %d has ID %q, want ascending ID %q; result=%#v", i, task.ID, expectedIDs[i], got)
		}
		if !task.UpdatedAt.Equal(time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC)) {
			t.Fatalf("identical-timestamp result %d has updated_at %s", i, task.UpdatedAt)
		}
	}
}

func TestTaskRepo_ListTasksForDiscoveryOrdersIdenticalTimestampsWithinTitleRelevance(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	projectRepo := NewProjectRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	project := &models.Project{Name: "Title relevance tie discovery project"}
	if err := projectRepo.Create(ctx, project); err != nil {
		t.Fatalf("create project: %v", err)
	}

	create := func(title string) string {
		t.Helper()
		task := &models.Task{
			ProjectID: project.ID,
			Title:     title,
			Category:  models.CategoryActive,
			Status:    models.StatusPending,
			Prompt:    "p",
		}
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("create %q: %v", title, err)
		}
		return task.ID
	}

	exactID := create("Deploy")
	prefixIDs := []string{create("Deploy alpha"), create("Deploy beta")}
	containsIDs := []string{create("Refactor deploy"), create("Cleanup deploy")}
	tieTime := time.Date(2024, time.January, 2, 3, 4, 5, 0, time.UTC)
	if _, err := db.ExecContext(ctx, `UPDATE tasks SET updated_at = ? WHERE project_id = ?`, tieTime, project.ID); err != nil {
		t.Fatalf("set identical title relevance timestamps: %v", err)
	}

	got, total, err := repo.ListTasksForDiscovery(ctx, project.ID, persistence.TaskDiscoveryFilter{Query: "deploy", Limit: 20})
	if err != nil {
		t.Fatalf("ListTasksForDiscovery: %v", err)
	}
	if total != 5 || len(got) != 5 {
		t.Fatalf("title relevance result size = total %d len %d, want 5", total, len(got))
	}

	sort.Strings(prefixIDs)
	sort.Strings(containsIDs)
	expectedIDs := append([]string{exactID}, prefixIDs...)
	expectedIDs = append(expectedIDs, containsIDs...)
	for i, task := range got {
		if task.ID != expectedIDs[i] {
			t.Fatalf("title relevance result %d has ID %q, want %q; result=%#v", i, task.ID, expectedIDs[i], got)
		}
		if !task.UpdatedAt.Equal(tieTime) {
			t.Fatalf("title relevance result %d has updated_at %s", i, task.UpdatedAt)
		}
	}
}

func TestTaskRepo_ListWithSchedulesByProject_UsesCalendarProjection(t *testing.T) {
	if got, want := scheduleCalendarTaskSelectColumns, "t.id, t.project_id, t.title, t.category, t.status"; got != want {
		t.Fatalf("calendar projection changed: got %q, want %q", got, want)
	}

	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	scheduleRepo := NewScheduleRepo(db)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)

	largePrompt := strings.Repeat("p", 64*1024)
	largeChainConfig := `{"payload":"` + strings.Repeat("c", 16*1024) + `"}`
	largeSwarmConfig := `{"payload":"` + strings.Repeat("s", 16*1024) + `"}`
	scheduledWithSchedule := &models.Task{
		ProjectID:     "default",
		Title:         "Calendar bounded scheduled task",
		Category:      models.CategoryActive,
		Priority:      4,
		Status:        models.StatusPending,
		Prompt:        largePrompt,
		ChainConfig:   largeChainConfig,
		SwarmConfig:   largeSwarmConfig,
		SwarmRole:     models.SwarmRoleWorker,
		SwarmSequence: 7,
	}
	if err := repo.Create(ctx, scheduledWithSchedule); err != nil {
		t.Fatalf("create scheduled task: %v", err)
	}

	runAt := time.Date(2026, 8, 9, 14, 30, 0, 0, time.UTC)
	nextRun := runAt.Add(48 * time.Hour)
	lastRun := runAt.Add(-48 * time.Hour)
	schedule := &models.Schedule{
		TaskID:              scheduledWithSchedule.ID,
		RunAt:               runAt,
		RepeatType:          models.RepeatDaily,
		RepeatInterval:      2,
		Enabled:             false,
		ClearContextOnStart: true,
		NextRun:             &nextRun,
	}
	if err := scheduleRepo.Create(ctx, schedule); err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE schedules SET last_run = ? WHERE id = ?`, lastRun, schedule.ID); err != nil {
		t.Fatalf("set schedule last_run: %v", err)
	}
	insertAutomationScheduleOwner(t, ctx, db, "default", schedule.ID, "Automation Node Override")

	scheduledWithoutSchedule := &models.Task{
		ProjectID:   "default",
		Title:       "Calendar scheduled category without schedule",
		Category:    models.CategoryScheduled,
		Priority:    1,
		Status:      models.StatusPending,
		Prompt:      largePrompt,
		ChainConfig: largeChainConfig,
		SwarmConfig: largeSwarmConfig,
	}
	if err := repo.Create(ctx, scheduledWithoutSchedule); err != nil {
		t.Fatalf("create scheduled category task: %v", err)
	}

	results, err := repo.ListWithSchedulesByProject(ctx, "default")
	if err != nil {
		t.Fatalf("ListWithSchedulesByProject: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected two calendar rows, got %d: %#v", len(results), results)
	}

	byID := make(map[string]persistence.TaskWithSchedule, len(results))
	for _, result := range results {
		byID[result.Task.ID] = result
		if result.Task.Prompt != "" || result.Task.ChainConfig != "" || result.Task.SwarmConfig != "" {
			t.Fatalf("calendar projection materialized unused payloads for task %s: prompt=%d chain_config=%d swarm_config=%d", result.Task.ID, len(result.Task.Prompt), len(result.Task.ChainConfig), len(result.Task.SwarmConfig))
		}
	}

	withSchedule := byID[scheduledWithSchedule.ID]
	if withSchedule.Task.ProjectID != "default" || withSchedule.Task.Title != scheduledWithSchedule.Title || withSchedule.Task.Category != models.CategoryScheduled || withSchedule.Task.Status != models.StatusPending {
		t.Fatalf("calendar task fields changed: %+v", withSchedule.Task)
	}
	if withSchedule.AutomationScheduleName != "Automation Node Override" {
		t.Fatalf("expected automation schedule name override, got %q", withSchedule.AutomationScheduleName)
	}
	if withSchedule.Schedule == nil {
		t.Fatal("expected schedule metadata")
	}
	if withSchedule.Schedule.ID != schedule.ID || withSchedule.Schedule.TaskID != scheduledWithSchedule.ID || !withSchedule.Schedule.RunAt.Equal(runAt) {
		t.Fatalf("schedule identity/time fields changed: %+v", withSchedule.Schedule)
	}
	if withSchedule.Schedule.RepeatType != models.RepeatDaily || withSchedule.Schedule.RepeatInterval != 2 || withSchedule.Schedule.Enabled || !withSchedule.Schedule.ClearContextOnStart {
		t.Fatalf("schedule repeat/enabled fields changed: %+v", withSchedule.Schedule)
	}
	if withSchedule.Schedule.NextRun == nil || !withSchedule.Schedule.NextRun.Equal(nextRun) {
		t.Fatalf("schedule next_run changed: %+v", withSchedule.Schedule.NextRun)
	}
	if withSchedule.Schedule.LastRun == nil || !withSchedule.Schedule.LastRun.Equal(lastRun) {
		t.Fatalf("schedule last_run changed: %+v", withSchedule.Schedule.LastRun)
	}

	withoutSchedule := byID[scheduledWithoutSchedule.ID]
	if withoutSchedule.Task.Title != scheduledWithoutSchedule.Title || withoutSchedule.Schedule != nil || withoutSchedule.AutomationScheduleName != "" {
		t.Fatalf("scheduled category row without schedule changed: %+v", withoutSchedule)
	}
}

func TestTaskRepoCoveragePriorityTagsWorktreeOriginsAndDescendants(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithServerMaintenance(context.Background())

	parent := &models.Task{ProjectID: "default", Title: "Coverage parent", Category: models.CategoryBacklog, Status: models.StatusBlocked, Prompt: "parent", Priority: 5, SwarmRole: models.SwarmRoleParent, Tag: models.TagFeature}
	high := &models.Task{ProjectID: "default", Title: "Coverage high", Category: models.CategoryBacklog, Status: models.StatusPending, Prompt: "high", Priority: 5, Tag: models.TagBug}
	low := &models.Task{ProjectID: "default", Title: "Coverage low", Category: models.CategoryBacklog, Status: models.StatusFailed, Prompt: "low", Priority: 1, Tag: models.TagFeature}
	active := &models.Task{ProjectID: "default", Title: "Coverage active", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "active", Priority: 3, Tag: models.TagFeature}
	chatRunning := &models.Task{ProjectID: "default", Title: "Coverage chat running", Category: models.CategoryChat, Status: models.StatusRunning, Prompt: "chat"}
	chatDone := &models.Task{ProjectID: "default", Title: "Coverage chat done", Category: models.CategoryChat, Status: models.StatusCompleted, Prompt: "chat done"}
	for _, task := range []*models.Task{parent, high, low, active, chatRunning, chatDone} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("create %s: %v", task.Title, err)
		}
	}
	child := &models.Task{ProjectID: "default", Title: "Coverage child", Category: models.CategoryActive, Status: models.StatusPending, Prompt: "child", ParentTaskID: &parent.ID}
	grandchild := &models.Task{ProjectID: "default", Title: "Coverage grandchild", Category: models.CategoryActive, Status: models.StatusCompleted, Prompt: "grandchild", ParentTaskID: &child.ID}
	for _, task := range []*models.Task{child, grandchild} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatalf("create descendant %s: %v", task.Title, err)
		}
	}

	backlog, err := repo.ListBacklogByPriority(ctx, "default", 0)
	if err != nil {
		t.Fatalf("ListBacklogByPriority all: %v", err)
	}
	if len(backlog) != 3 || backlog[0].Priority < backlog[1].Priority {
		t.Fatalf("unexpected backlog priority list: %#v", backlog)
	}
	priorityFive, err := repo.ListBacklogByPriority(ctx, "default", 5)
	if err != nil {
		t.Fatalf("ListBacklogByPriority priority: %v", err)
	}
	if len(priorityFive) != 2 {
		t.Fatalf("expected two priority-five backlog tasks, got %#v", priorityFive)
	}
	counts, err := repo.CountBacklogByPriority(ctx, "default")
	if err != nil {
		t.Fatalf("CountBacklogByPriority: %v", err)
	}
	if counts[5] != 2 || counts[1] != 1 {
		t.Fatalf("priority counts = %#v", counts)
	}

	tagged, err := repo.ListByTags(ctx, []models.TaskTag{models.TagFeature}, "default", models.CategoryBacklog, 2, "")
	if err != nil {
		t.Fatalf("ListByTags: %v", err)
	}
	if len(tagged) != 1 || tagged[0].ID != parent.ID {
		t.Fatalf("expected only feature backlog task with priority >=2, got %#v", tagged)
	}
	activeTagged, err := repo.ListByTags(ctx, nil, "default", models.CategoryActive, 0, models.StatusPending)
	if err != nil {
		t.Fatalf("ListByTags status/category: %v", err)
	}
	if len(activeTagged) != 2 {
		t.Fatalf("expected active pending tasks, got %#v", activeTagged)
	}

	runningChatIDs, err := repo.ListRunningChatTaskIDs(ctx, "default")
	if err != nil {
		t.Fatalf("ListRunningChatTaskIDs: %v", err)
	}
	if !reflect.DeepEqual(runningChatIDs, []string{chatRunning.ID}) {
		t.Fatalf("running chat IDs = %#v", runningChatIDs)
	}

	if err := repo.UpdateSwarmFields(ctx, child.ID, models.SwarmRoleWorker, "blocked", `{"role":"worker"}`, 7); err != nil {
		t.Fatalf("UpdateSwarmFields: %v", err)
	}
	defaultAgentID := defaultAgentConfigID(t, ctx, db)
	if err := repo.UpdateAgentID(ctx, child.ID, defaultAgentID); err != nil {
		t.Fatalf("UpdateAgentID set: %v", err)
	}
	if err := repo.UpdateAgentID(ctx, child.ID, ""); err != nil {
		t.Fatalf("UpdateAgentID clear: %v", err)
	}
	if err := repo.UpdateWorktreeInfo(ctx, child.ID, "/tmp/worktree", "task/branch"); err != nil {
		t.Fatalf("UpdateWorktreeInfo: %v", err)
	}
	if err := repo.UpdateMergeStatus(ctx, child.ID, models.MergeStatusMerged); err != nil {
		t.Fatalf("UpdateMergeStatus: %v", err)
	}
	if err := repo.UpdateAutoMerge(ctx, child.ID, true, "main"); err != nil {
		t.Fatalf("UpdateAutoMerge: %v", err)
	}
	if err := repo.UpdateLineage(ctx, child.ID, "main", strings.Repeat("a", 40), 2); err != nil {
		t.Fatalf("UpdateLineage: %v", err)
	}
	if err := repo.UpdateTelegramOrigin(ctx, child.ID, 123); err != nil {
		t.Fatalf("UpdateTelegramOrigin: %v", err)
	}
	if err := repo.UpdateSlackOrigin(ctx, child.ID); err != nil {
		t.Fatalf("UpdateSlackOrigin: %v", err)
	}
	if err := repo.UpdateEmailOrigin(ctx, child.ID); err != nil {
		t.Fatalf("UpdateEmailOrigin: %v", err)
	}
	if err := repo.UpdateDiscordOrigin(ctx, child.ID); err != nil {
		t.Fatalf("UpdateDiscordOrigin: %v", err)
	}

	updated, err := repo.GetByID(ctx, child.ID)
	if err != nil {
		t.Fatalf("GetByID updated child: %v", err)
	}
	if updated.AgentID != nil || updated.WorktreePath != "/tmp/worktree" || updated.WorktreeBranch != "task/branch" ||
		updated.MergeStatus != models.MergeStatusMerged || !updated.AutoMerge || updated.MergeTargetBranch != "main" ||
		updated.BaseBranch != "main" || updated.LineageDepth != 2 || updated.CreatedVia != models.TaskOriginDiscord {
		t.Fatalf("updated child = %#v", updated)
	}
	if err := repo.ClearWorktreeInfo(ctx, child.ID); err != nil {
		t.Fatalf("ClearWorktreeInfo: %v", err)
	}
	cleared, err := repo.GetByID(ctx, child.ID)
	if err != nil {
		t.Fatalf("GetByID cleared child: %v", err)
	}
	if cleared.WorktreePath != "" || cleared.WorktreeBranch != "" {
		t.Fatalf("worktree info not cleared: %#v", cleared)
	}

	hasActiveDescendant, err := repo.HasNonTerminalDescendants(ctx, parent.ID)
	if err != nil {
		t.Fatalf("HasNonTerminalDescendants active: %v", err)
	}
	if !hasActiveDescendant {
		t.Fatal("expected active descendant")
	}
	if err := repo.UpdateStatus(ctx, child.ID, models.StatusCompleted); err != nil {
		t.Fatalf("complete child: %v", err)
	}
	hasActiveDescendant, err = repo.HasNonTerminalDescendants(ctx, parent.ID)
	if err != nil {
		t.Fatalf("HasNonTerminalDescendants terminal: %v", err)
	}
	if hasActiveDescendant {
		t.Fatal("expected only terminal descendants")
	}

	foundChild, err := repo.FindBlockedChildByParent(ctx, parent.ID)
	if err != nil {
		t.Fatalf("FindBlockedChildByParent before blocked: %v", err)
	}
	if foundChild != nil {
		t.Fatalf("completed child should not be returned as blocked: %#v", foundChild)
	}
	if err := repo.UpdateStatus(ctx, child.ID, models.StatusBlocked); err != nil {
		t.Fatalf("block child: %v", err)
	}
	foundChild, err = repo.FindBlockedChildByParent(ctx, parent.ID)
	if err != nil {
		t.Fatalf("FindBlockedChildByParent: %v", err)
	}
	if foundChild == nil || foundChild.ID != child.ID {
		t.Fatalf("blocked child = %#v", foundChild)
	}
	if err := repo.DeleteBlockedChildrenByParent(ctx, parent.ID); err != nil {
		t.Fatalf("DeleteBlockedChildrenByParent: %v", err)
	}
	foundChild, err = repo.FindBlockedChildByParent(ctx, parent.ID)
	if err != nil {
		t.Fatalf("FindBlockedChildByParent after delete: %v", err)
	}
	if foundChild == nil || foundChild.ID != child.ID || foundChild.SwarmRole != models.SwarmRoleWorker {
		t.Fatalf("chain removal should preserve the blocked swarm worker: %#v", foundChild)
	}
}

func insertAutomationScheduleOwner(t *testing.T, ctx context.Context, db *sql.DB, projectID, scheduleID, nodeName string) {
	t.Helper()
	automationID := "calendar-automation-" + scheduleID
	versionID := "calendar-version-" + scheduleID
	nodeID := "calendar-node-" + scheduleID
	if _, err := db.ExecContext(ctx, `INSERT INTO automations (id, project_id, stable_key, name, lifecycle_state) VALUES (?, ?, ?, ?, 'active')`, automationID, projectID, automationID, "Calendar Automation"); err != nil {
		t.Fatalf("insert automation: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO automation_versions (id, project_id, automation_id, version, state, source, adapter_key) VALUES (?, ?, ?, 1, 'published', 'manual', 'calendar-test')`, versionID, projectID, automationID); err != nil {
		t.Fatalf("insert automation version: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO automation_nodes (id, project_id, automation_id, version_id, node_key, name, node_type, role, config_json) VALUES (?, ?, ?, ?, 'schedule-trigger', ?, 'trigger', 'schedule', '{}')`, nodeID, projectID, automationID, versionID, nodeName); err != nil {
		t.Fatalf("insert automation node: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO automation_trigger_owners (schedule_id, project_id, automation_id, version_id, node_id, ownership_state) VALUES (?, ?, ?, ?, ?, 'active')`, scheduleID, projectID, automationID, versionID, nodeID); err != nil {
		t.Fatalf("insert automation schedule owner: %v", err)
	}
}

func TestTaskRepo_SearchByTitle_LiteralMetacharacters(t *testing.T) {
	for _, tt := range []struct {
		name, query, nonliteral string
	}{
		{"percent", "100% rollout", "100 day rollout"},
		{"underscore", "QA_plan", "QA plan"},
		{"backslash", "docs\\guide", "docsguide"},
		{"combined", "docs\\_100%", "docs\\X100 days"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			repo := NewTaskRepo(db, nil)
			ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
			foreign := &models.Project{Name: "Other project"}
			if err := NewProjectRepo(db).Create(ctx, foreign); err != nil {
				t.Fatal(err)
			}
			exact := strings.ToUpper(tt.query)
			prefixOlder := tt.query + " older"
			prefixNewer := tt.query + " newer"
			// This starts like a wildcard match but only contains the literal query.
			contains := tt.nonliteral + " then " + tt.query
			tasks := []models.Task{
				{ProjectID: "default", Title: exact, Category: models.CategoryBacklog},
				{ProjectID: "default", Title: prefixOlder, Category: models.CategoryBacklog},
				{ProjectID: "default", Title: prefixNewer, Category: models.CategoryActive},
				{ProjectID: "default", Title: contains, Category: models.CategoryBacklog},
				{ProjectID: "default", Title: tt.nonliteral, Category: models.CategoryBacklog},
				{ProjectID: foreign.ID, Title: tt.query, Category: models.CategoryBacklog},
				{ProjectID: "default", Title: tt.query, Category: models.CategoryChat},
			}
			for i := range tasks {
				tasks[i].Status = models.StatusPending
				tasks[i].Prompt = "test"
				if err := repo.Create(ctx, &tasks[i]); err != nil {
					t.Fatal(err)
				}
				if _, err := db.ExecContext(ctx, "UPDATE tasks SET updated_at = ? WHERE id = ?",
					fmt.Sprintf("2025-01-%02d 12:00:00", i+1), tasks[i].ID); err != nil {
					t.Fatal(err)
				}
			}

			results, err := repo.SearchByTitle(ctx, "default", tt.query)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, task := range results {
				got = append(got, task.Title)
				if task.ProjectID != "default" || task.Category == models.CategoryChat {
					t.Errorf("unexpected task in title search: %+v", task)
				}
			}
			want := []string{exact, prefixNewer, prefixOlder, contains}
			if !slices.Equal(got, want) {
				t.Errorf("SearchByTitle(%q) titles = %q, want %q", tt.query, got, want)
			}
		})
	}
}

func TestTaskRepo_BoardReservedExecutionWaitsForWorkerAdmission(t *testing.T) {
	ctx := persistence.WithServerMaintenance(context.Background())
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	task := &models.Task{ProjectID: "default", Title: "Waiting for worker", Category: models.CategoryBacklog, Status: models.StatusPending}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	admissions, err := repo.MoveTasksToActiveLane(ctx, "default", []persistence.ActiveLaneTaskMove{{ID: task.ID, ExpectedCategory: models.CategoryBacklog, ExpectedStatus: models.StatusPending}}, models.StatusRunning)
	if err != nil {
		t.Fatal(err)
	}
	check := func(want bool) {
		t.Helper()
		tasks, err := repo.ListBoardByProjectWithCategorySorts(ctx, "default", "", "", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(tasks) != 1 || tasks[0].WorkerCapacityQueued != want {
			t.Fatalf("board tasks = %+v, want capacity queued %v", tasks, want)
		}
		if tasks[0].Status != models.StatusRunning {
			t.Fatal("board must preserve durable status for stale-move checks")
		}
	}
	check(true)
	_, claimed, err := repo.ClaimReservedTaskForDispatch(ctx, task.ID, admissions[0].ExecutionID)
	if err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	check(false)
}

func TestTaskRepo_ObservedDeletionSkipsCleanupAfterStatusChange(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Scheduled", Category: models.CategoryScheduled, Status: models.StatusRunning, Prompt: "p"}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	if err := repo.UpdateStatus(ctx, task.ID, models.StatusCompleted); err != nil {
		t.Fatal(err)
	}
	called := false
	_, deleted, err := repo.DeleteWithCleanupManifestIfObserved(ctx, task, func(persistence.TaskDeletionManifest) error { called = true; return nil })
	if err != nil || deleted || called {
		t.Fatalf("stale deletion: deleted=%v cleanup=%v err=%v", deleted, called, err)
	}
	current, err := repo.GetByID(ctx, task.ID)
	if err != nil || current == nil {
		t.Fatalf("task missing: %v", err)
	}
	_, deleted, err = repo.DeleteWithCleanupManifestIfObserved(ctx, current, func(persistence.TaskDeletionManifest) error { called = true; return nil })
	if err != nil || !deleted || !called {
		t.Fatalf("current deletion: deleted=%v cleanup=%v err=%v", deleted, called, err)
	}
}

func TestDeleteBlockedChildrenAfterSwarmPromotion(t *testing.T) {
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := NewTaskRepo(testutil.NewTestDB(t), nil)
	lead := &models.Task{ProjectID: "default", Title: "Lead", Category: models.CategoryActive, Status: models.StatusRunning}
	if err := repo.Create(ctx, lead); err != nil {
		t.Fatal(err)
	}
	followup := &models.Task{ProjectID: lead.ProjectID, ParentTaskID: &lead.ID, Title: "Follow-up", Category: models.CategoryBacklog, Status: models.StatusBlocked}
	started := &models.Task{ProjectID: lead.ProjectID, ParentTaskID: &lead.ID, Title: "Started", Category: models.CategoryActive, Status: models.StatusRunning}
	worker := &models.Task{ProjectID: lead.ProjectID, ParentTaskID: &lead.ID, Title: "Worker", Category: models.CategoryActive, Status: models.StatusRunning, SwarmRole: models.SwarmRoleWorker, SwarmStatus: models.DynamicSwarm}
	for _, task := range []*models.Task{followup, started, worker} {
		if err := repo.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
	}
	if err := repo.DeleteBlockedChildrenByParent(ctx, lead.ID); err != nil {
		t.Fatal(err)
	}
	if child, err := repo.GetByID(ctx, followup.ID); err != nil || child != nil {
		t.Fatalf("blocked follow-up was not removed: %v", err)
	}
	for _, task := range []*models.Task{started, worker} {
		child, err := repo.GetByID(ctx, task.ID)
		if err != nil || child == nil || child.ParentTaskID == nil || *child.ParentTaskID != lead.ID {
			t.Errorf("lost or detached %s: %v", task.Title, err)
		}
	}
}

func TestDeleteBlockedChildrenStopsAtProtectedTasks(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	b := events.NewBroadcaster()
	repo := NewTaskRepo(db, b)
	add := func(title string, parent *string, status models.TaskStatus, role models.SwarmRole) string {
		t.Helper()
		task := &models.Task{ProjectID: "default", Title: title, Category: models.CategoryBacklog, Status: status, ParentTaskID: parent, SwarmRole: role}
		if err := repo.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
		return task.ID
	}
	root := add("root", nil, models.StatusPending, "")
	child := add("child", &root, models.StatusBlocked, "")
	grandchild := add("grandchild", &child, models.StatusBlocked, "")
	reviewer := add("reviewer", &root, models.StatusBlocked, models.SwarmRoleReviewer)
	running := add("running", &child, models.StatusRunning, "")
	completed := add("completed", &child, models.StatusCompleted, "")
	waiting := add("waiting", &completed, models.StatusBlocked, "")
	prior := add("prior", &child, models.StatusBlocked, "")
	if err := NewExecutionRepo(db).Create(ctx, &models.Execution{TaskID: prior, Status: models.ExecCompleted, PromptSent: "prior"}); err != nil {
		t.Fatal(err)
	}
	updates, err := b.SubscribeTaskView("default")
	if err != nil {
		t.Fatal(err)
	}
	defer b.Unsubscribe(updates)
	if err := repo.DeleteBlockedChildrenByParent(ctx, root); err != nil {
		t.Fatal(err)
	}
	want := map[string]events.TaskEventType{
		child: events.TaskDeleted, grandchild: events.TaskDeleted,
		running: events.TaskProjectionChanged, completed: events.TaskProjectionChanged, prior: events.TaskProjectionChanged,
	}
	deletedNames := map[string]string{child: "child", grandchild: "grandchild"}
	for len(updates) > 0 {
		ev := <-updates
		if ev.Type != want[ev.TaskID] || ev.ProjectID != "default" {
			t.Errorf("unexpected chain event %s for %s in %s", ev.Type, ev.TaskID, ev.ProjectID)
		}
		if ev.Type == events.TaskDeleted && ev.TaskName != deletedNames[ev.TaskID] {
			t.Errorf("wrong deleted task name %q", ev.TaskName)
		}
		delete(want, ev.TaskID)
	}
	if len(want) > 0 {
		t.Errorf("missing chain events: %v", want)
	}
	for id, wantParent := range map[string]string{root: "", reviewer: root, running: "", completed: "", waiting: completed, prior: ""} {
		task, err := repo.GetByID(ctx, id)
		if err != nil || task == nil {
			t.Errorf("lost protected task %s: %v", id, err)
			continue
		}
		if wantParent == "" && task.ParentTaskID != nil || wantParent != "" && (task.ParentTaskID == nil || *task.ParentTaskID != wantParent) {
			t.Errorf("wrong parent for %s", id)
		}
	}
	for _, id := range []string{child, grandchild} {
		var count int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM tasks WHERE id = ?`, id).Scan(&count); err != nil || count != 0 {
			t.Errorf("waiting task %s left behind: %v", id, err)
		}
	}
}

func TestTaskRepo_CreateSkipsUnsupportedModels(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	repo := NewTaskRepo(db, nil)
	check := func(title, setup, want string) {
		t.Helper()
		if _, err := db.Exec(setup); err != nil {
			t.Fatal(err)
		}
		task := &models.Task{ProjectID: "default", Title: title, Category: models.CategoryBacklog, Status: models.StatusPending}
		if err := repo.Create(ctx, task); err != nil {
			t.Fatal(err)
		}
		stored, err := repo.GetByID(ctx, task.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got := stored.ModelChoice(); got != want {
			t.Errorf("%s: got %q, want %q", title, got, want)
		}
	}
	check("unsupported only", `DELETE FROM agent_configs; INSERT INTO agent_configs(id,name,provider,model) VALUES ('old','A','openai','retired-model')`, models.TaskModelDefault)
	check("supported fallback", `INSERT INTO agent_configs(id,name,provider,model) VALUES ('ok','B','test','ok')`, "ok")
	check("stale project default", `UPDATE projects SET default_agent_config_id='old' WHERE id='default'`, "ok")
}

func TestGoalProgressForFailedAttempt(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewTaskRepo(db, nil)
	ctx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	task := &models.Task{ProjectID: "default", Title: "Tests and guide", Category: models.CategoryBacklog, Priority: 2, Status: models.StatusFailed}
	if err := repo.Create(ctx, task); err != nil {
		t.Fatal(err)
	}
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := db.Exec(query, args...); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string) {
		t.Helper()
		for name, read := range map[string]func(context.Context, string) (*models.Task, error){
			"thread": repo.GetByID,
			"poll":   repo.GetThreadRenderMetadata,
			"board": func(ctx context.Context, id string) (*models.Task, error) {
				return repo.GetBoardTaskForProject(ctx, "default", id)
			},
		} {
			got, err := read(ctx, task.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || got.GoalProgress != want || got.Status != models.StatusFailed || got.Category != models.CategoryBacklog {
				t.Fatalf("%s: wanted failed backlog with progress %q, got %+v", name, want, got)
			}
		}
	}
	exec(`INSERT INTO lifecycle_executions(id,task_id,when_slot,skill_key,status) VALUES('evaluation',?,'after_complete','evaluate_task_goal','running')`, task.ID)
	check("")
	exec(`INSERT INTO task_goals(task_id,goal_id,objective,status) VALUES(?,'goal','Pass tests','paused')`, task.ID)
	check("")
	exec(`UPDATE task_goals SET status='active' WHERE goal_id='goal'`)
	check("evaluating")
	exec(`INSERT INTO thread_inputs(id,scope,project_id,task_id,input_mode,input_status,content,queue_position) VALUES('reply','task_thread','default',?,'queued','pending','retry',1)`, task.ID)
	check("evaluating")
	exec(`UPDATE thread_inputs SET source='system_agent',origin_agent='goal',goal_id='goal' WHERE id='reply'`)
	check("queued")
	exec(`UPDATE lifecycle_executions SET status='completed' WHERE id='evaluation'`)
	check("queued")
	exec(`UPDATE thread_inputs SET input_status='applied' WHERE id='reply'`)
	exec(`INSERT INTO executions(id,task_id,status) VALUES('next',?,'queued')`, task.ID)
	exec(`INSERT INTO execution_run_identities(execution_id,user_id,goal_id,goal_continuation) VALUES('next','owner','goal',1)`)
	check("queued")
	exec(`UPDATE executions SET status='running' WHERE id='next'`)
	check("running")
	exec(`UPDATE executions SET status='failed' WHERE id='next'`)
	check("")
}
