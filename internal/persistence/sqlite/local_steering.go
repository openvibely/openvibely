package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// CommitLocalSteering atomically records consumed steering and its native
// conversation history. Provider completion is not the acceptance boundary.
func (r *ThreadInputRepo) CommitLocalSteering(ctx context.Context, commit persistence.LocalSteeringCommit) error {
	execID, ids := commit.ExecutionID, commit.InputIDs
	raw, err := json.Marshal(struct {
		ResponsesInput []any `json:"responses_input"`
	}{commit.ResponsesHistory})
	if err != nil {
		return err
	}
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		// History-only commits also replace the execution's replay.
		if err := requireExecutionEdit(ctx, tx, execID); err != nil {
			return err
		}
		for _, id := range ids {
			if err := r.authorizeSteeringInput(ctx, tx, execID, id); err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `UPDATE thread_inputs SET input_status = 'applied', applied_at = COALESCE(applied_at, datetime('now')), updated_at = datetime('now') WHERE id = ? AND run_execution_id = ? AND edit_hold = 0 AND input_status IN ('pending', 'applied') AND input_mode = 'steering'`, id, execID)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if err := recordSteeringInput(ctx, tx, execID, id); err != nil {
				return err
			}
			if err := copyDiscordConsumedInput(ctx, tx, id, execID); err != nil {
				return err
			}
			if err := copyReviewerInput(ctx, tx, id, execID); err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("consume steering %s: %w", id, persistence.ErrInputNotPending)
			}
		}
		return replaceExecutionReplayMessages(ctx, tx, execID, []models.ExecutionReplayMessage{{TranscriptJSON: string(raw)}})
	})
}

// Steering changes a running execution without changing its principal. Keep the
// management check for another user's webhook or automation run.
func authorizeSteeringSender(ctx context.Context, tx sqlExecutor, executionID, userID, inputProjectID string, settings steeringReplies) error {
	var taskID, dispatchID, origin, executor string
	if err := tx.QueryRowContext(ctx, `SELECT e.task_id,COALESCE(e.dispatch_id,''),t.created_via,COALESCE(r.user_id,'')
		FROM executions e JOIN tasks t ON t.id=e.task_id LEFT JOIN execution_run_identities r ON r.execution_id=e.id
		WHERE e.id=?`, executionID).Scan(&taskID, &dispatchID, &origin, &executor); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return persistence.ErrProjectDenied
		}
		return err
	}
	projectID, err := authorizeExecutionActor(ctx, tx, taskID, userID)
	if err != nil {
		return err
	}
	if projectID != inputProjectID || executor == "" {
		return persistence.ErrProjectDenied
	}
	if executor != userID && (dispatchID != "" || origin == models.TaskOriginWebhook || persistence.IsAutomationTaskCreatedVia(origin)) {
		role, err := projectRole(ctx, tx, userID, projectID)
		if err != nil {
			return err
		}
		if role != "maintainer" && role != "owner" {
			return persistence.ErrProjectDenied
		}
	}
	if executor != userID {
		if err := checkSteeringPrivileges(ctx, tx, executionID, taskID, projectID, origin, executor, userID, settings); err != nil {
			return err
		}
	}
	if dispatchID != "" {
		// Shared tasks must belong to the same project as the invocation.
		var invocationProject string
		if err := tx.QueryRowContext(ctx, `SELECT i.project_id FROM automation_dispatch_outbox d JOIN automation_invocations i ON i.id=d.invocation_id WHERE d.id=?`, dispatchID).Scan(&invocationProject); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return persistence.ErrProjectDenied
			}
			return err
		}
		if invocationProject != projectID {
			return persistence.ErrProjectDenied
		}
		return requireAutomationExecution(ctx, tx, executionID)
	}
	return nil
}

// CheckSteeringDelivery is read-only: denial must not consume instructions or
// alter replay. It is called again at the transport boundary after preparation.
func (r *ThreadInputRepo) CheckSteeringDelivery(ctx context.Context, executionID string, inputIDs []string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var taskID, userID string
		if err := tx.QueryRowContext(ctx, `SELECT e.task_id,COALESCE(r.user_id,'') FROM executions e LEFT JOIN execution_run_identities r ON r.execution_id=e.id WHERE e.id=?`, executionID).Scan(&taskID, &userID); err != nil {
			return err
		}
		if err := checkExecutionGoal(ctx, tx, executionID, taskID); err != nil {
			return err
		}
		if userID != "" {
			if _, err := authorizeExecutionActor(ctx, tx, taskID, userID); err != nil {
				return err
			}
		}
		if err := checkSteeringParticipants(ctx, tx, executionID, r.steeringReplies); err != nil {
			return err
		}
		for _, id := range inputIDs {
			var eligible bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM thread_inputs WHERE id=? AND run_execution_id=? AND input_mode='steering' AND input_status IN ('pending','applied') AND edit_hold=0)`, id, executionID).Scan(&eligible); err != nil {
				return err
			}
			if !eligible {
				return persistence.ErrProjectDenied
			}
			if err := r.authorizeSteeringInput(ctx, tx, executionID, id); err != nil {
				return err
			}
		}
		return nil
	})
}
