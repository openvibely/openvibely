package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type WorkerRepo struct {
	db *sql.DB
}

func NewWorkerRepo(db *sql.DB) *WorkerRepo {
	return &WorkerRepo{db: db}
}

func (r *WorkerRepo) GetMaxWorkers(ctx context.Context) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx,
		`SELECT max_workers FROM worker_settings WHERE id = 'singleton'`).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("getting max workers: %w", err)
	}
	return n, nil
}

func (r *WorkerRepo) SetMaxWorkers(ctx context.Context, n int) error {
	if err := models.ValidateGlobalWorkerLimit(n); err != nil {
		return err
	}
	if p, ok := models.PrincipalFromContext(ctx); ok {
		return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
			if err := requireProjectWorkerAdmin(ctx, tx, p.UserID); err != nil {
				return err
			}
			if _, err := memberRole(ctx, tx, p.UserID); err != nil {
				return persistence.ErrProjectDenied
			}
			_, err := tx.ExecContext(ctx, `UPDATE worker_settings SET max_workers=?,updated_at=datetime('now') WHERE id='singleton'`, n)
			return err
		})
	}
	_, err := execBoundSQLite(ctx, r.db,
		`UPDATE worker_settings SET max_workers = ?, updated_at = datetime('now') WHERE id = 'singleton'`, n)
	if err != nil {
		return fmt.Errorf("setting max workers: %w", err)
	}
	return nil
}

// CountQueuedWork returns pending/queued tasks plus pending queued thread inputs.
func (r *WorkerRepo) CountQueuedWork(ctx context.Context) (int, error) {
	var total int
	err := r.db.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM tasks WHERE status IN ('pending','queued') AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")+`) +
		(SELECT COUNT(*) FROM thread_inputs WHERE input_status = 'pending' AND input_mode = 'queued' AND `+workspaceChatPredicate(ctx, "project_id", "chat_owner_user_id")+`)`).Scan(&total)
	if err != nil {
		return 0, fmt.Errorf("counting queued work: %w", err)
	}
	return total, nil
}
