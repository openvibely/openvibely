package sqlite

import (
	"context"
	"fmt"
	"time"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func pinOwner(ctx context.Context) string {
	if p, ok := models.PrincipalFromContext(ctx); ok {
		return p.UserID
	}
	return models.BootstrapUserID
}

func viewerPinColumn(ctx context.Context, id string) string {
	return `, EXISTS(SELECT 1 FROM task_pins pin WHERE pin.task_id=` + id + ` AND pin.user_id=` + textLiteral(pinOwner(ctx)) + `)`
}

func (r *TaskRepo) ListHiddenTasks(ctx context.Context, projectID string, trash bool) ([]models.Task, error) {
	where := aggregateProjectPredicate(ctx, "project_id", projectID, false) + ` AND category NOT IN ('chat','page_chat')`
	var args []any
	if projectID != "" && !models.IsAggregateProject(projectID) {
		where += ` AND project_id=?`
		args = append(args, projectID)
	}
	if trash {
		where += ` AND trashed_at IS NOT NULL ORDER BY trashed_at DESC,id`
	} else {
		where += ` AND trashed_at IS NULL AND archived_at IS NOT NULL ORDER BY archived_at DESC,id`
	}
	rows, err := r.db.QueryContext(ctx, `SELECT `+viewerTaskColumns(ctx)+` FROM tasks WHERE `+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []models.Task
	for rows.Next() {
		var task models.Task
		if err := rows.Scan(viewerTaskFields(&task)...); err != nil {
			return nil, err
		}
		tasks = append(tasks, task)
	}
	return tasks, rows.Err()
}

func (r *TaskRepo) visibilityChanged(ctx context.Context, projectID, taskID string) {
	if r.broadcaster != nil {
		r.broadcaster.Publish(events.TaskEvent{ActorUserID: models.ActorUserID(ctx), Type: events.TaskBoardUpdated, ProjectID: projectID, TaskID: taskID})
	}
}

func (r *TaskRepo) SetTaskPinned(ctx context.Context, projectID, taskID string, pinned bool) error {
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var allowed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks WHERE id=? AND project_id=? AND category NOT IN ('chat','page_chat') AND archived_at IS NULL AND trashed_at IS NULL AND `+accessibleProjectPredicate(ctx, "project_id", false)+`)`, taskID, projectID).Scan(&allowed); err != nil {
			return err
		}
		if !allowed {
			return persistence.ErrProjectDenied
		}
		query := `DELETE FROM task_pins WHERE task_id=? AND user_id=?`
		if pinned {
			query = `INSERT INTO task_pins(task_id,user_id) VALUES(?,?) ON CONFLICT DO NOTHING`
		}
		_, err := tx.ExecContext(ctx, query, taskID, pinOwner(ctx))
		return err
	})
	if err == nil {
		r.visibilityChanged(ctx, projectID, taskID)
	}
	return err
}

func sameVisibilityTime(a, b *time.Time) bool { return a == b || (a != nil && b != nil && a.Equal(*b)) }

func matchesVisibilitySelection(ctx context.Context, task *models.Task) bool {
	observed, ok := persistence.TaskVisibilitySelection(ctx)
	return !ok || (observed.ID == task.ID && observed.ProjectID == task.ProjectID &&
		observed.Category == task.Category && observed.Status == task.Status && observed.UpdatedAt.Equal(task.UpdatedAt) &&
		sameVisibilityTime(observed.ArchivedAt, task.ArchivedAt) && sameVisibilityTime(observed.TrashedAt, task.TrashedAt))
}

// Restore only an explicit Details selection, inside the owner's admission transaction.
func restoreActiveSelection(ctx context.Context, tx sqlExecutor, id string) (bool, error) {
	if _, guarded := persistence.ActiveLaneExpectedState(ctx, id); !guarded {
		return false, nil
	}
	observed, ok := persistence.TaskVisibilitySelection(ctx)
	if !ok || !observed.Hidden() {
		return false, nil
	}
	task, err := getTaskWithExecutor(ctx, tx, `SELECT `+taskSelectColumns+` FROM tasks WHERE id=?
 AND NOT EXISTS (SELECT 1 FROM task_moves WHERE task_id=tasks.id)
 AND NOT EXISTS (SELECT 1 FROM task_move_imports WHERE task_id=tasks.id AND ready=0)`, id)
	if err != nil {
		return false, err
	}
	if task == nil || !matchesVisibilitySelection(ctx, task) {
		return false, persistence.ErrActiveLaneTaskChanged
	}
	return reactivateHiddenTask(ctx, tx, id)
}

func (r *TaskRepo) SetTaskVisibility(ctx context.Context, projectID, taskID, action string) (bool, error) {
	changed := false
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		task, err := getTaskWithExecutor(ctx, tx, `SELECT `+taskSelectColumns+` FROM tasks WHERE id=? AND project_id=? AND category NOT IN ('chat','page_chat') AND `+accessibleProjectPredicate(ctx, "project_id", true), taskID, projectID)
		if err != nil {
			return err
		}
		if task == nil {
			return persistence.ErrProjectDenied
		}
		if !matchesVisibilitySelection(ctx, task) {
			return nil
		}
		if err := authorizeSlackTaskMutation(ctx, tx, taskID); err != nil {
			return err
		}
		if (action == "archive" || action == "trash") && (task.Status == models.StatusRunning || task.Status == models.StatusQueued) {
			return nil
		}
		var update string
		var destination models.TaskCategory
		switch action {
		case "move:archive":
			if task.TrashedAt == nil {
				return nil
			}
			update = `trashed_at=NULL, archived_at=COALESCE(archived_at,?)`
		case "move:active", "move:completed", "move:backlog", "move:scheduled":
			if !task.Hidden() {
				return nil
			}
			destination = models.TaskCategory(action[len("move:"):])
		case "archive":
			if task.Hidden() {
				return nil
			}
			update = `archived_at=?`
		case "trash":
			if task.TrashedAt != nil {
				return nil
			}
			update = `trashed_at=?`
			if transfer, state, ok := persistence.TaskDeletionTransfer(ctx, taskID); ok && transfer != "" {
				if err := releaseSelectedTransfer(ctx, tx, taskID, transfer, state); err != nil {
					return err
				}
			}
		case "restore", "reactivate":
			if !task.Hidden() {
				return nil
			}
			update = `trashed_at=NULL`
		default:
			return fmt.Errorf("unknown task visibility action %q", action)
		}
		var moving bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM task_moves WHERE task_id=?) OR EXISTS(SELECT 1 FROM task_move_imports WHERE task_id=? AND ready=0)`, taskID, taskID).Scan(&moving); err != nil {
			return err
		}
		if moving {
			return persistence.ErrTaskMoveChanged
		}
		if destination != "" {
			if err := authorizeSwarmWrite(ctx, tx, taskID); err != nil {
				return err
			}
			changed, err = reactivateHiddenTask(ctx, tx, taskID)
			if err != nil || !changed {
				return err
			}
			if destination == models.CategoryActive {
				_, err = moveTasksToActiveLaneTx(ctx, tx, projectID, []persistence.ActiveLaneTaskMove{{ID: taskID, ExpectedCategory: task.Category, ExpectedStatus: task.Status}}, models.StatusPending)
				return err
			}
			return updateCategoryTx(ctx, tx, task, destination)
		}
		if action == "reactivate" || (action == "restore" && (task.TrashedAt == nil || task.ArchivedAt == nil)) {
			changed, err = reactivateHiddenTask(ctx, tx, taskID)
			return err
		}
		var args []any
		if action != "restore" {
			args = append(args, time.Now().UTC().Format("2006-01-02 15:04:05.000000000"))
			if _, err := tx.ExecContext(ctx, `DELETE FROM task_pins WHERE task_id=?`, taskID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `DELETE FROM schedule_dispatch_admissions WHERE task_id=? OR schedule_id IN (SELECT id FROM schedules WHERE task_id=?)`, taskID, taskID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE tasks SET `+update+`,updated_at=CURRENT_TIMESTAMP WHERE id=?`, append(args, taskID)...)
		changed = err == nil
		return err
	})
	if err != nil {
		return false, err
	}
	if changed {
		r.visibilityChanged(ctx, projectID, taskID)
	}
	return changed, nil
}

// Called only from authorized mutations. A failed follow-up must roll back
// both visibility and any advancement of overdue schedule occurrences.
func reactivateHiddenTask(ctx context.Context, tx sqlExecutor, taskID string) (bool, error) {
	result, err := tx.ExecContext(ctx, `UPDATE tasks SET archived_at=NULL,trashed_at=NULL,updated_at=CURRENT_TIMESTAMP,
     restored_active=(category='active' AND status IN ('failed','cancelled'))
     WHERE id=? AND (archived_at IS NOT NULL OR trashed_at IS NOT NULL)`, taskID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	if err := resumeTaskSchedules(ctx, tx, taskID, time.Now().UTC()); err != nil {
		return false, err
	}
	return true, nil
}

// Reuse this predicate for discovery and the write so a new pin, schedule,
// edit or execution between the two prevents automatic archival.
const autoArchiveEligible = `category='completed' AND status='completed'
 AND archived_at IS NULL AND trashed_at IS NULL
 AND max(julianday(updated_at),julianday(coalesce(completed_at,updated_at)))<=julianday(?)
 AND (merge_status='merged' OR (coalesce(merge_status,'')='' AND coalesce(worktree_branch,'')='' AND coalesce(worktree_path,'')=''))
 AND coalesce(git_auto_run,'')=''
 AND NOT EXISTS(SELECT 1 FROM task_pull_requests pr WHERE pr.task_id=tasks.id AND lower(trim(pr.pr_state))='open')
 AND NOT EXISTS(SELECT 1 FROM task_pins p WHERE p.task_id=tasks.id)
 AND NOT EXISTS(SELECT 1 FROM schedules s WHERE s.task_id=tasks.id)
 AND NOT EXISTS(SELECT 1 FROM schedule_dispatch_admissions a WHERE a.task_id=tasks.id)
 AND NOT EXISTS(SELECT 1 FROM automation_task_run_reservations r WHERE r.task_id=tasks.id)
 AND NOT EXISTS(SELECT 1 FROM executions e WHERE e.task_id=tasks.id AND e.status IN ('running','queued'))
 AND NOT EXISTS(SELECT 1 FROM thread_inputs i WHERE i.task_id=tasks.id AND i.input_status='pending')
 AND NOT EXISTS(SELECT 1 FROM task_moves m WHERE m.task_id=tasks.id)
 AND NOT EXISTS(SELECT 1 FROM task_move_imports m WHERE m.task_id=tasks.id AND m.ready=0)`

func (r *TaskRepo) ListAutoArchiveCandidates(ctx context.Context, cutoff time.Time) ([]models.Task, error) {
	return r.retentionCandidates(ctx, autoArchiveEligible, cutoff)
}

func (r *TaskRepo) ListExpiredTrash(ctx context.Context, cutoff time.Time) ([]models.Task, error) {
	return r.retentionCandidates(ctx, `trashed_at IS NOT NULL AND julianday(trashed_at)<=julianday(?)`, cutoff)
}

func (r *TaskRepo) retentionCandidates(ctx context.Context, where string, cutoff time.Time) ([]models.Task, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT id,project_id FROM tasks WHERE `+where+` AND `+accessibleProjectPredicate(ctx, "project_id", true)+` ORDER BY id`, cutoff.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var tasks []models.Task
	for rows.Next() {
		var t models.Task
		if err := rows.Scan(&t.ID, &t.ProjectID); err != nil {
			return nil, err
		}
		tasks = append(tasks, t)
	}
	return tasks, rows.Err()
}

func (r *TaskRepo) AutoArchiveTask(ctx context.Context, projectID, taskID string, cutoff time.Time) (bool, error) {
	result, err := execBoundSQLite(ctx, r.db, `UPDATE tasks SET archived_at=CURRENT_TIMESTAMP,updated_at=CURRENT_TIMESTAMP WHERE id=? AND project_id=? AND `+autoArchiveEligible+` AND `+accessibleProjectPredicate(ctx, "project_id", true), taskID, projectID, cutoff.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	if err != nil || n == 0 {
		return false, err
	}
	r.visibilityChanged(ctx, projectID, taskID)
	return true, nil
}

func (r *TaskRepo) DeleteWithCleanupManifestIfTrashed(ctx context.Context, projectID, taskID string, cutoff time.Time, beforeDelete func(persistence.TaskDeletionManifest) error) (persistence.TaskDeletionManifest, bool, error) {
	return r.deleteWithCleanupManifest(ctx, taskID, projectID, "", &cutoff, beforeDelete)
}
