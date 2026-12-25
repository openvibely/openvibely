package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/openvibely/openvibely/internal/models"
)

const swarmLimitSQL = `COALESCE((SELECT CAST(value AS INTEGER) FROM app_settings WHERE key='swarm_max_workers' AND CAST(value AS INTEGER) BETWEEN 1 AND 8),4)`

var errSwarmLeadCancelled = errors.New("swarm lead was cancelled")
var errSwarmWorkerLimit = errors.New("swarm worker limit reached, wait for an active worker to finish")

// Called under the same immediate transaction as insertion or reactivation.
func reserveSharedWorker(ctx context.Context, tx sqlExecutor, parent, except string) (int, error) {
	var used, limit, next int
	err := tx.QueryRowContext(ctx, `SELECT count(*) FILTER (WHERE id<>? AND (status IN ('running','queued') OR (status='pending' AND category='active'))),`+swarmLimitSQL+`,COALESCE(max(swarm_sequence),0)+1 FROM tasks WHERE parent_task_id=? AND swarm_role='worker' AND swarm_status='dynamic'`, except, parent).Scan(&used, &limit, &next)
	if err != nil {
		return 0, err
	}
	if used >= limit {
		return 0, errSwarmWorkerLimit
	}
	return next, nil
}

func promoteLead(ctx context.Context, tx sqlExecutor, t *models.Task) error {
	res, err := tx.ExecContext(ctx, `UPDATE tasks SET swarm_role='swarm_parent',swarm_status='dynamic',updated_at=datetime('now') WHERE id=? AND project_id=? AND category IN ('active','scheduled') AND status='running' AND (swarm_role='' OR (swarm_role='swarm_parent' AND swarm_status='dynamic'))`, *t.ParentTaskID, t.ProjectID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("only a running standalone task or lead can spawn workers")
	}
	t.SwarmSequence, err = reserveSharedWorker(ctx, tx, *t.ParentTaskID, "")
	return err
}

func checkSharedWorker(ctx context.Context, tx sqlExecutor, id string, starting bool) error {
	var parent, status string
	err := tx.QueryRowContext(ctx, `SELECT p.id,p.status FROM tasks c JOIN tasks p ON p.id=c.parent_task_id AND p.project_id=c.project_id WHERE c.id=? AND c.swarm_status='dynamic' AND c.swarm_role='worker'`, id).Scan(&parent, &status)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	if status == "cancelled" {
		return errSwarmLeadCancelled
	}
	if !starting {
		_, err = reserveSharedWorker(ctx, tx, parent, id)
	}
	return err
}
