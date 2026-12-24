package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// PrepareSwarmSuccessor commits readiness, board placement and the audit as one
// unit. Submission remains outside the transaction and rechecks authorization.
func (r *TaskRepo) PrepareSwarmSuccessor(ctx context.Context, parentID, sourceID string, target *models.Task) error {
	if target == nil {
		return persistence.ErrProjectDenied
	}
	var before *models.Task
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := authorizeSwarmWrite(ctx, tx, target.ID); err != nil {
			return err
		}
		parent, err := getTaskWithExecutor(ctx, tx, `SELECT `+taskSelectColumns+` FROM tasks WHERE id=?`, parentID)
		if err != nil {
			return err
		}
		source, err := getTaskWithExecutor(ctx, tx, `SELECT `+taskSelectColumns+` FROM tasks WHERE id=?`, sourceID)
		if err != nil {
			return err
		}
		before, err = getTaskWithExecutor(ctx, tx, `SELECT `+taskSelectColumns+` FROM tasks WHERE id=?`, target.ID)
		if err != nil {
			return err
		}
		if parent == nil || parent.Status == models.StatusCancelled || source == nil || before == nil || source.ParentTaskID == nil || before.ParentTaskID == nil ||
			*source.ParentTaskID != parentID || *before.ParentTaskID != parentID || source.ID == before.ID ||
			source.ProjectID != parent.ProjectID || before.ProjectID != parent.ProjectID || target.ProjectID != before.ProjectID ||
			source.Status != models.StatusCompleted || before.Status != target.Status || before.Category != target.Category || before.SwarmRole != target.SwarmRole ||
			(before.SwarmRole != models.SwarmRoleReviewer && before.SwarmRole != models.SwarmRoleMerger && before.SwarmRole != models.SwarmRoleLegacyIntegrator) ||
			before.Status == models.StatusRunning || before.Status == models.StatusPending || before.Status == models.StatusQueued {
			return persistence.ErrProjectDenied
		}
		// A required role run takes priority over messages left by an older run.
		var active bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM executions WHERE task_id=? AND status IN ('queued','running'))`, target.ID).Scan(&active); err != nil {
			return err
		}
		if active {
			return persistence.ErrProjectDenied
		}
		if err := checkSwarmReadiness(ctx, tx, parent, target.SwarmRole, target.SwarmConfig); err != nil {
			return err
		}
		var order int
		if err := tx.QueryRowContext(ctx, activeBoardTailOrderQuery, parent.ProjectID).Scan(&order); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET swarm_status='ready',swarm_config=?,swarm_sequence=?,category='active',status='pending',display_order=?,completed_at=NULL,updated_at=datetime('now') WHERE id=?`, defaultJSON(target.SwarmConfig), target.SwarmSequence, order, target.ID); err != nil {
			return err
		}
		return auditSwarmWrite(ctx, tx, target.ID, "swarm.successor_prepared")
	})
	if err != nil {
		return err
	}
	if r.broadcaster != nil {
		if before.Category != models.CategoryActive {
			r.broadcaster.Publish(events.TaskEvent{Type: events.TaskCategoryChanged, TaskID: target.ID, TaskName: before.Title, ProjectID: before.ProjectID, Category: string(models.CategoryActive), OldCategory: string(before.Category)})
		}
		r.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, TaskID: target.ID, TaskName: before.Title, ProjectID: before.ProjectID, Status: string(models.StatusPending), OldStatus: string(before.Status), Category: string(models.CategoryActive)})
	}
	return nil
}

// Recheck under the same write lock as the successor claim. Queue promotion
// replaces a pending input with an execution in a single transaction.
func checkSwarmReadiness(ctx context.Context, tx sqlExecutor, parent *models.Task, role models.SwarmRole, targetConfig string) error {
	cfg, err := models.ParseSwarmConfig(parent.SwarmConfig)
	if err != nil || cfg.Generation == 0 {
		return err
	}
	target, err := models.ParseSwarmConfig(targetConfig)
	if err != nil {
		return err
	}
	if target.RerunGeneration != cfg.Generation {
		return persistence.ErrSwarmNotReady
	}
	return checkSwarmDependencies(ctx, tx, parent.ID, cfg, role)
}

func checkSwarmDependencies(ctx context.Context, tx sqlExecutor, parentID string, cfg models.SwarmConfig, role models.SwarmRole) error {
	children, err := listSwarmChildren(ctx, tx, parentID)
	if err != nil {
		return err
	}
	if !persistence.SwarmWorkersReady(children, cfg.Generation) {
		return persistence.ErrSwarmNotReady
	}
	if role != models.SwarmRoleReviewer && !persistence.SwarmReviewReady(children, cfg) {
		return persistence.ErrSwarmNotReady
	}
	return nil
}

// Direct and promoted messages bypass pool dispatch. Check dependencies at
// admission and again when a queued execution gets capacity.
func checkSwarmFollowup(ctx context.Context, tx sqlExecutor, taskID string, starting bool) error {
	if err := checkSharedWorker(ctx, tx, taskID, starting); err != nil {
		return err
	}
	var parentID, raw, childRaw string
	var status models.TaskStatus
	var role models.SwarmRole
	err := tx.QueryRowContext(ctx, `SELECT p.id, p.swarm_config, c.swarm_role, c.status, c.swarm_config
		FROM tasks c JOIN tasks p ON p.id = c.parent_task_id
		WHERE c.id = ? AND c.swarm_role IN ('reviewer','merger','integrator')`, taskID).Scan(&parentID, &raw, &role, &status, &childRaw)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if status == models.StatusCancelled {
		return persistence.ErrSwarmRoleStopped
	}
	if role == models.SwarmRoleReviewer {
		if err := checkReviewerMerger(ctx, tx, taskID); err != nil {
			return err
		}
	}
	cfg, err := models.ParseSwarmConfig(raw)
	if err != nil || cfg.Generation == 0 {
		return err
	}
	if !starting {
		// Queue drains can race the completion callback that schedules a fresh run.
		child, err := models.ParseSwarmConfig(childRaw)
		if err != nil {
			return err
		}
		if status == models.StatusPending || status == models.StatusBlocked || persistence.SwarmRoleNeedsFreshRun(status, child.RerunGeneration, cfg.Generation) {
			return persistence.ErrSwarmNotReady
		}
	}
	// Keep an admitted follow-up on its original assignment. If a worker
	// revised it during the capacity wait, completion schedules a fresh role run.
	return checkSwarmDependencies(ctx, tx, parentID, cfg, role)
}

// The pool may wait for capacity after scheduling. Recheck in the transaction
// that claims the slot, so queue promotion cannot race this decision.
func recheckSwarmDispatch(ctx context.Context, tx sqlExecutor, task *models.Task) error {
	if task.Status != models.StatusPending || task.ParentTaskID == nil {
		return nil
	}
	if task.SharedWorker() {
		return checkSharedWorker(ctx, tx, task.ID, true)
	}
	switch task.SwarmRole {
	case models.SwarmRoleReviewer, models.SwarmRoleMerger, models.SwarmRoleLegacyIntegrator:
	default:
		return nil
	}
	var raw string
	var status models.TaskStatus
	if err := tx.QueryRowContext(ctx, `SELECT status,swarm_config FROM tasks WHERE id=? AND project_id=? AND swarm_role='swarm_parent'`, *task.ParentTaskID, task.ProjectID).Scan(&status, &raw); err != nil {
		return err
	}
	parent, err := models.ParseSwarmConfig(raw)
	if err != nil || parent.Generation == 0 {
		return err
	}
	cfg, err := models.ParseSwarmConfig(task.SwarmConfig)
	if err != nil {
		return err
	}
	err = checkSwarmDependencies(ctx, tx, *task.ParentTaskID, parent, task.SwarmRole)
	if err != nil && !errors.Is(err, persistence.ErrSwarmNotReady) {
		return err
	}
	if err != nil || status == models.StatusCancelled || cfg.RerunGeneration > parent.Generation {
		task.Status = models.StatusBlocked
		task.SwarmStatus = "pending"
		// A deferred manual review must remain eligible when the queue drains.
		if task.SwarmRole == models.SwarmRoleReviewer {
			cfg.ReviewedGeneration = min(cfg.ReviewedGeneration, parent.Generation-1)
		}
	} else if cfg.RerunGeneration < parent.Generation {
		// The newer work already finished while this task was pending. There may
		// be no further completion callback to schedule another attempt.
		cfg.RerunGeneration = parent.Generation
	} else {
		return nil
	}
	task.SwarmConfig, err = cfg.JSON()
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `UPDATE tasks SET status=?,swarm_status=?,swarm_config=?,updated_at=datetime('now') WHERE id=?`, task.Status, task.SwarmStatus, task.SwarmConfig, task.ID)
	return err
}

func (r *TaskRepo) publishBlockedSwarmTask(task *models.Task) {
	if r.broadcaster != nil {
		r.broadcaster.Publish(events.TaskEvent{Type: events.TaskStatusChanged, TaskID: task.ID, TaskName: task.Title, ProjectID: task.ProjectID, Status: string(models.StatusBlocked), OldStatus: string(models.StatusPending), Category: string(task.Category)})
	}
}
