package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remoteid"
)

func readTaskMove(ctx context.Context, db sqlExecutor, taskID string) (*models.TaskMove, error) {
	var m models.TaskMove
	err := db.QueryRowContext(ctx, `SELECT id,task_id,destination,target_task_id,state FROM task_moves WHERE task_id=?`, taskID).Scan(&m.ID, &m.TaskID, &m.Destination, &m.TargetTaskID, &m.State)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err == nil {
		var lineage string
		if e := db.QueryRowContext(ctx, `SELECT lineage FROM task_handoff_lineage WHERE task_id=?`, taskID).Scan(&lineage); e == nil {
			err = json.Unmarshal([]byte(lineage), &m.Lineage)
		} else if !errors.Is(e, sql.ErrNoRows) {
			err = e
		}
	}
	return &m, err
}
func (r *TaskRepo) GetTaskMove(ctx context.Context, taskID string) (*models.TaskMove, error) {
	move, err := readTaskMove(ctx, r.db, taskID)
	if err != nil || move != nil {
		return move, err
	}
	receiving := &models.TaskMove{TaskID: taskID, State: "receiving"}
	err = r.db.QueryRowContext(ctx, `SELECT transfer_id FROM task_move_imports WHERE task_id=? AND ready=0`, taskID).Scan(&receiving.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return receiving, err
}

func (r *TaskRepo) BeginTaskMove(ctx context.Context, taskID, destination string) (*models.TaskMove, error) {
	var result *models.TaskMove
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var task models.Task
		err := tx.QueryRowContext(ctx, `SELECT project_id,status,swarm_role,parent_task_id,category,created_via,chain_config FROM tasks WHERE id=?`, taskID).Scan(&task.ProjectID, &task.Status, &task.SwarmRole, &task.ParentTaskID, &task.Category, &task.CreatedVia, &task.ChainConfig)
		if err != nil {
			return err
		}
		if err := requireProjectMutation(ctx, tx, task.ProjectID, false); err != nil {
			return err
		}
		previous, err := readTaskMove(ctx, tx, taskID)
		if err != nil {
			return err
		}
		if previous != nil {
			if previous.Destination != destination {
				return fmt.Errorf("A move to another server is already in progress")
			}
			result = previous
			return nil
		}
		if !models.IsTerminalStatus(task.Status) {
			return fmt.Errorf("Wait for this task to finish or stop it before switching servers")
		}
		if task.SwarmRole != "" || task.ParentTaskID != nil || task.Category == models.CategoryChat || task.Category == models.CategoryPageChat || task.CreatedVia != "" && task.CreatedVia != models.TaskOriginWeb {
			return fmt.Errorf("Only standalone tasks created in the app can switch servers")
		}
		chain, err := task.ParseChainConfig()
		if err != nil {
			return err
		}
		if chain.Enabled {
			return fmt.Errorf("Disable task chaining before switching servers")
		}
		var busy bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM executions WHERE task_id=? AND status IN ('running','queued')) OR EXISTS(SELECT 1 FROM thread_inputs WHERE task_id=? AND input_status='pending') OR EXISTS(SELECT 1 FROM tasks WHERE parent_task_id=?)`, taskID, taskID, taskID).Scan(&busy)
		if err != nil {
			return err
		}
		if busy {
			return fmt.Errorf("Finish queued messages and child tasks before switching servers")
		}
		var scheduled bool
		err = tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM schedules WHERE task_id=?) OR EXISTS(SELECT 1 FROM task_goals WHERE task_id=? AND status<>'cleared')`, taskID, taskID).Scan(&scheduled)
		if err != nil {
			return err
		}
		if scheduled {
			return fmt.Errorf("Remove schedules and clear the task goal before switching servers")
		}
		// Keep terminal sources out of active-lane maintenance before making the
		// row immutable. No scheduler may interpret the source as pending work.
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET category='completed' WHERE id=?`, taskID); err != nil {
			return err
		}
		result = &models.TaskMove{ID: persistence.NewID(), TaskID: taskID, Destination: destination, State: "preparing"}
		var lineage string
		if e := tx.QueryRowContext(ctx, `SELECT lineage FROM task_handoff_lineage WHERE task_id=?`, taskID).Scan(&lineage); e == nil {
			if e = json.Unmarshal([]byte(lineage), &result.Lineage); e != nil {
				return e
			}
		} else if !errors.Is(e, sql.ErrNoRows) {
			return e
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO task_moves(id,task_id,destination,state) VALUES(?,?,?,'preparing')`, result.ID, taskID, destination)
		return err
	})
	return result, err
}
func (r *TaskRepo) FinishTaskMove(ctx context.Context, taskID, transferID, target string) error {
	if target == "" {
		return fmt.Errorf("Destination task is missing")
	}
	result, err := execBoundSQLite(ctx, r.db, `UPDATE task_moves SET state='moved',target_task_id=? WHERE task_id=? AND id=? AND (target_task_id='' OR target_task_id=?)`, target, taskID, transferID, target)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n != 1 {
		return fmt.Errorf("Task transfer changed; reopen the task")
	}
	return err
}
func (r *TaskRepo) AbortTaskMove(ctx context.Context, taskID, transferID string) error {
	_, err := execBoundSQLite(ctx, r.db, `DELETE FROM task_moves WHERE task_id=? AND id=? AND state='preparing' AND target_task_id=''`, taskID, transferID)
	return err
}

func (r *TaskRepo) ImportTaskMove(ctx context.Context, snapshot models.TaskMoveSnapshot) (*models.TaskMoveImport, error) {
	result := &models.TaskMoveImport{}
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireProjectMutation(ctx, tx, snapshot.Task.ProjectID, false); err != nil {
			return err
		}
		err := tx.QueryRowContext(ctx, `SELECT task_id,ready FROM task_move_imports WHERE transfer_id=?`, snapshot.TransferID).Scan(&result.TaskID, &result.Ready)
		if err == nil {
			var project string
			if err := tx.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id=?`, result.TaskID).Scan(&project); err != nil {
				return err
			}
			if project != snapshot.Task.ProjectID {
				return persistence.ErrProjectDenied
			}
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		original := snapshot.Task
		if !remoteid.IsEntityID(original.ID) {
			return fmt.Errorf("Invalid handoff task identity")
		}
		existing, err := getTaskWithExecutor(ctx, tx, `SELECT `+taskSelectColumns+` FROM tasks WHERE id=?`, original.ID)
		if err != nil {
			return err
		}
		task := &models.Task{ProjectID: original.ProjectID, Title: original.Title, Prompt: original.Prompt, Tag: original.Tag, Priority: original.Priority, Category: models.CategoryBacklog, Status: models.StatusBlocked, CreatedVia: models.TaskOriginWeb, MergeTargetBranch: original.MergeTargetBranch, BaseCommitSHA: original.BaseCommitSHA, BaseBranch: original.BaseBranch}
		if existing != nil {
			if existing.ProjectID != original.ProjectID {
				return persistence.ErrProjectDenied
			}
			departed, err := readTaskMove(ctx, tx, original.ID)
			if err != nil {
				return err
			}
			if departed == nil || !slices.Contains(snapshot.Lineage, departed.ID) {
				return fmt.Errorf("This server already owns this task, or the handoff is stale")
			}
			// Release the inactive replica only inside the receiving transaction.
			// The receiving receipt below prevents execution until checkout restore finishes.
			if _, err = tx.ExecContext(ctx, `DELETE FROM task_moves WHERE task_id=?`, original.ID); err != nil {
				return err
			}
			task.ID = original.ID
			task.WorktreePath, task.WorktreeBranch = existing.WorktreePath, existing.WorktreeBranch
			if _, err = tx.ExecContext(ctx, `DELETE FROM task_attachments WHERE task_id=?`, task.ID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM chat_attachments WHERE execution_id IN (SELECT id FROM executions WHERE task_id=?)`, task.ID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `DELETE FROM executions WHERE task_id=?`, task.ID); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE tasks SET title=?,prompt=?,tag=?,priority=?,status='blocked',category='backlog',agent_id=NULL,model_selection='default',agent_definition_id=NULL,auto_merge=0,auto_merge_on_goal_achieved=0,git_auto_action='off',git_auto_trigger='completion',auto_pr_target_url=NULL,merge_target_branch=?,base_branch=?,base_commit_sha=? WHERE id=?`, task.Title, task.Prompt, task.Tag, task.Priority, task.MergeTargetBranch, task.BaseBranch, task.BaseCommitSHA, task.ID); err != nil {
				return err
			}
		} else if err := r.createWithID(ctx, tx, task, original.ID); err != nil {
			return err
		}
		if !original.CreatedAt.IsZero() {
			if _, err = tx.ExecContext(ctx, `UPDATE tasks SET created_at=? WHERE id=?`, original.CreatedAt, task.ID); err != nil {
				return err
			}
		}
		result.TaskID = task.ID
		if _, err = tx.ExecContext(ctx, `INSERT INTO task_move_imports(transfer_id,task_id) VALUES(?,?)`, snapshot.TransferID, task.ID); err != nil {
			return err
		}
		if !slices.Contains(snapshot.Lineage, snapshot.TransferID) {
			snapshot.Lineage = append(snapshot.Lineage, snapshot.TransferID)
		}
		lineage, err := json.Marshal(snapshot.Lineage)
		if err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO task_handoff_lineage(task_id,lineage) VALUES(?,?) ON CONFLICT(task_id) DO UPDATE SET lineage=excluded.lineage`, task.ID, string(lineage)); err != nil {
			return err
		}

		executionIDs := map[string]string{}
		for _, turn := range snapshot.Executions {
			source := turn.Execution
			if source.Status == models.ExecRunning || source.Status == models.ExecQueued {
				return fmt.Errorf("Cannot import an active execution")
			}
			e := &models.Execution{TaskID: task.ID, Status: source.Status, PromptSent: source.PromptSent, IsFollowup: source.IsFollowup, StartsNewContext: source.StartsNewContext, AuthorName: source.AuthorName}
			if err := createExecutionWithExecutor(ctx, tx, e); err != nil {
				return err
			}
			executionIDs[source.ID] = e.ID
			if _, err := tx.ExecContext(ctx, `UPDATE executions SET error_message=?,tokens_used=?,duration_ms=?,started_at=?,completed_at=? WHERE id=?`, source.ErrorMessage, source.TokensUsed, source.DurationMs, source.StartedAt, source.CompletedAt, e.ID); err != nil {
				return err
			}
			if err := finalizeDisplayOutput(ctx, tx, e.ID, source.Output); err != nil {
				return err
			}
			if len(turn.Replay) > 0 {
				if err := replaceExecutionReplayMessages(ctx, tx, e.ID, turn.Replay); err != nil {
					return err
				}
			}
		}
		// Persist the link in the same transaction as the imported task. A failed
		// import must not acknowledge a handoff without its PR metadata.
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_pull_requests WHERE task_id=?`, task.ID); err != nil {
			return err
		}
		if pr := snapshot.PullRequest; pr != nil {
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_pull_requests
                (task_id, pr_number, pr_url, pr_state, published_head_sha, reused_review_id, needs_republish, issue_number, issue_url, head_repo_url, base_branch)
                VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
				task.ID, pr.PRNumber, pr.PRURL, pr.PRState, pr.PublishedHeadSHA, pr.ReusedReviewID, pr.NeedsRepublish, pr.IssueNumber, pr.IssueURL, pr.HeadRepoURL, pr.BaseBranch); err != nil {
				return err
			}
			if !pr.CreatedAt.IsZero() && !pr.UpdatedAt.IsZero() {
				if _, err := tx.ExecContext(ctx, `UPDATE task_pull_requests SET created_at=?,updated_at=? WHERE task_id=?`, pr.CreatedAt, pr.UpdatedAt, task.ID); err != nil {
					return err
				}
			}
		}
		if snapshot.Checklist != nil {
			if err := putChecklist(ctx, tx, task.ID, *snapshot.Checklist); err != nil {
				return err
			}
		}
		for _, att := range snapshot.Attachments {
			att.TaskID = task.ID
			if att.ExecutionID != "" {
				id, ok := executionIDs[att.ExecutionID]
				if !ok {
					return fmt.Errorf("Attachment message is missing")
				}
				att.ExecutionID = id
			}
			if err := createAttachmentWithExecutor(ctx, tx, &att); err != nil {
				return err
			}
		}
		return nil
	})
	return result, err
}
func (r *TaskRepo) FinishTaskMoveImport(ctx context.Context, taskID, transferID, worktreePath, branch string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var ready bool
		if err := tx.QueryRowContext(ctx, `SELECT ready FROM task_move_imports WHERE task_id=? AND transfer_id=?`, taskID, transferID).Scan(&ready); err != nil {
			return err
		}
		if ready {
			return nil
		}
		mergeStatus := models.MergeStatusNone
		if worktreePath != "" && branch != "" {
			mergeStatus = models.MergeStatusPending
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET worktree_path=?,worktree_branch=?,status='completed',category='completed',merge_status=? WHERE id=?`, worktreePath, branch, mergeStatus, taskID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, `UPDATE task_move_imports SET ready=1 WHERE task_id=? AND transfer_id=?`, taskID, transferID)
		return err
	})
}

// ClaimTaskMoveFollowup consumes the initial follow-up once, including after a lost reply.
func (r *TaskRepo) ClaimTaskMoveFollowup(ctx context.Context, taskID, transferID string) (bool, error) {
	result, err := execBoundSQLite(ctx, r.db, `UPDATE task_move_imports SET followup_started=1 WHERE task_id=? AND transfer_id=? AND ready=1 AND followup_started=0`, taskID, transferID)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n == 1, err
}

// RetireTaskMove removes the source only after the destination has confirmed
// receipt. Keep its worktree on disk; ordinary cleanup may remove it later.
func (r *TaskRepo) RetireTaskMove(ctx context.Context, taskID, transferID string) error {
	var previews deletedTaskPreviews
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		var project string
		if err := tx.QueryRowContext(ctx, `SELECT t.project_id FROM tasks t JOIN task_moves m ON m.task_id=t.id WHERE t.id=? AND m.id=? AND m.state='moved'`, taskID, transferID).Scan(&project); err != nil {
			return err
		}
		if err := requireProjectMutation(ctx, tx, project, false); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_moves WHERE task_id=? AND id=?`, taskID, transferID); err != nil {
			return err
		}
		return previews.deleteTasks(ctx, tx, []string{taskID})
	})
	if err == nil {
		r.afterCommit(previews)
	}
	return err
}

// AcknowledgeTaskMoveImport discards the retry receipt once the source confirms
// that it has relinquished the task. The active task itself remains untouched.
func (r *TaskRepo) AcknowledgeTaskMoveImport(ctx context.Context, taskID, transferID string) error {
	_, err := execBoundSQLite(ctx, r.db, `DELETE FROM task_move_imports WHERE task_id=? AND transfer_id=? AND ready=1`, taskID, transferID)
	return err
}
