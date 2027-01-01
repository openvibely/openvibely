package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func currentAutomationResourceRelation(ctx context.Context, q queryer, projectID, automationID, versionID, nodeKey, resourceType, resourceID string) (string, error) {
	var relation string
	if err := q.QueryRowContext(ctx, `SELECT resource.relation
		FROM automation_definition_resources resource
		JOIN automation_nodes node ON node.id = resource.node_id
			AND node.version_id = resource.version_id
			AND node.automation_id = resource.automation_id
			AND node.project_id = resource.project_id
		WHERE resource.project_id = ? AND resource.automation_id = ? AND resource.version_id = ?
		  AND node.node_key = ? AND resource.resource_type = ? AND resource.resource_id = ?`,
		projectID, automationID, versionID, nodeKey, resourceType, resourceID).Scan(&relation); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", nil
		}
		return "", fmt.Errorf("checking current Automation relation for %s node %q: %w", resourceType, nodeKey, err)
	}
	return relation, nil
}

func currentAutomationOwnsResource(ctx context.Context, q queryer, projectID, automationID, versionID, nodeKey, resourceType, resourceID string) (bool, error) {
	var owned int
	if err := q.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM automation_definition_resources resource
		JOIN automation_nodes node ON node.id = resource.node_id
			AND node.version_id = resource.version_id
			AND node.automation_id = resource.automation_id
			AND node.project_id = resource.project_id
		WHERE resource.project_id = ? AND resource.automation_id = ? AND resource.version_id = ?
		  AND node.node_key = ? AND resource.resource_type = ? AND resource.resource_id = ?
		  AND resource.relation = 'owned'
	)`, projectID, automationID, versionID, nodeKey, resourceType, resourceID).Scan(&owned); err != nil {
		return false, fmt.Errorf("checking current Automation ownership for %s node %q: %w", resourceType, nodeKey, err)
	}
	return owned == 1, nil
}

func reconcileExistingAutomationTask(ctx context.Context, q queryer, in persistence.AutomationSaveWrite, write persistence.AutomationSaveTask) (string, string, error) {
	relation, err := currentAutomationResourceRelation(ctx, q, in.ProjectID, in.AutomationID, in.ExpectedCurrentGraphID,
		write.NodeKey, "task", write.ExistingTaskID)
	if err != nil {
		return "", "", err
	}
	if relation == "" {
		return "", "", fmt.Errorf("task for node %q is not owned by this Automation", write.NodeKey)
	}
	if relation != "owned" && relation != "shared" {
		return "", "", fmt.Errorf("task for node %q has unsupported Automation relation %q", write.NodeKey, relation)
	}
	var projectID string
	if err := q.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id = ?`, write.ExistingTaskID).Scan(&projectID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", relation, nil
		}
		return "", "", fmt.Errorf("loading bound task for node %q: %w", write.NodeKey, err)
	}
	if projectID != in.ProjectID {
		return "", "", fmt.Errorf("task for node %q belongs to another project", write.NodeKey)
	}
	return write.ExistingTaskID, relation, nil
}

func reconcileExistingAutomationSchedule(ctx context.Context, q queryer, in persistence.AutomationSaveWrite, write persistence.AutomationSaveSchedule, taskID string) (string, error) {
	owned, err := currentAutomationOwnsResource(ctx, q, in.ProjectID, in.AutomationID, in.ExpectedCurrentGraphID,
		write.NodeKey, "schedule", write.ExistingScheduleID)
	if err != nil {
		return "", err
	}
	if !owned {
		return "", fmt.Errorf("schedule for node %q is not owned by this Automation", write.NodeKey)
	}

	var ownerAutomationID, ownerProjectID string
	ownerErr := q.QueryRowContext(ctx, `SELECT automation_id, project_id FROM automation_trigger_owners WHERE schedule_id = ?`, write.ExistingScheduleID).
		Scan(&ownerAutomationID, &ownerProjectID)
	if ownerErr != nil && !errors.Is(ownerErr, sql.ErrNoRows) {
		return "", fmt.Errorf("loading schedule ownership for node %q: %w", write.NodeKey, ownerErr)
	}
	if ownerErr == nil && (ownerAutomationID != in.AutomationID || ownerProjectID != in.ProjectID) {
		return "", fmt.Errorf("schedule for node %q is not owned by this Automation", write.NodeKey)
	}

	var scheduleTaskID, scheduleProjectID string
	scheduleErr := q.QueryRowContext(ctx, `SELECT s.task_id, t.project_id FROM schedules s JOIN tasks t ON t.id = s.task_id WHERE s.id = ?`, write.ExistingScheduleID).
		Scan(&scheduleTaskID, &scheduleProjectID)
	if scheduleErr != nil {
		if !errors.Is(scheduleErr, sql.ErrNoRows) {
			return "", fmt.Errorf("loading schedule for node %q: %w", write.NodeKey, scheduleErr)
		}
		var scheduleExists int
		if err := q.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM schedules WHERE id = ?)`, write.ExistingScheduleID).Scan(&scheduleExists); err != nil {
			return "", fmt.Errorf("checking schedule for node %q: %w", write.NodeKey, err)
		}
		if scheduleExists == 0 {
			return "", nil
		}
		return "", fmt.Errorf("schedule for node %q has no valid project task", write.NodeKey)
	}
	if scheduleProjectID != in.ProjectID {
		return "", fmt.Errorf("schedule for node %q belongs to another project", write.NodeKey)
	}
	if scheduleTaskID != taskID {
		return "", fmt.Errorf("schedule for node %q must target the task bound to that same node", write.NodeKey)
	}
	if ownerErr != nil {
		return "", fmt.Errorf("schedule for node %q is not owned by this Automation", write.NodeKey)
	}
	return write.ExistingScheduleID, nil
}

func (r *AutomationRepo) SaveCurrentGraph(ctx context.Context, in persistence.AutomationSaveWrite) (*models.AutomationDefinition, []models.Task, error) {
	if r == nil || r.db == nil {
		return nil, nil, errors.New("automation repository is unavailable")
	}
	if in.ProjectID == "" || in.AutomationID == "" || in.GraphID == "" {
		return nil, nil, errors.New("automation Save identity is incomplete")
	}
	if in.StableKey == "" {
		in.StableKey = "automation/" + in.AutomationID
	}
	if in.Source == "" {
		in.Source = "manual"
	}
	if in.CreatedVia == "" {
		in.CreatedVia = "web"
	}
	for _, schedule := range in.Schedules {
		if schedule.ExistingScheduleID != "" && schedule.PreserveTiming {
			continue
		}
		if err := models.ValidateScheduleRepeatInterval(schedule.RepeatInterval); err != nil {
			return nil, nil, fmt.Errorf("invalid repeat interval for schedule node %q: %w", schedule.NodeKey, err)
		}
	}

	conn, finishImmediate, err := beginImmediateConn(ctx, r.db)
	if err != nil {
		return nil, nil, err
	}
	defer finishImmediate()
	if err := authorizeDiscordProject(ctx, conn, in.ProjectID); err != nil {
		return nil, nil, err
	}
	actor, identified := models.PrincipalFromContext(ctx)
	editorPublish := false
	if identified {
		role, err := projectRole(ctx, conn, actor.UserID, in.ProjectID)
		if err != nil {
			return nil, nil, err
		}
		editorPublish = role == "editor"
		if !canEditProject(role) {
			return nil, nil, persistence.ErrProjectDenied
		}
	}

	if in.ConfirmationTokenID != "" {
		candidateJSON, err := json.Marshal(in.Candidate)
		if err != nil {
			return nil, nil, fmt.Errorf("encoding confirmed Automation graph: %w", err)
		}
		result, err := conn.ExecContext(ctx, `UPDATE automation_chat_confirmation_receipts
			SET confirming_user_input_id = ?, confirmation_method = 'command', consumed_at = CURRENT_TIMESTAMP
			WHERE token_id = ? AND project_id = ? AND principal_id = ? AND thread_id = ?
			  AND automation_name = ? AND source = ? AND candidate_json = ?
			  AND consumed_at IS NULL AND expires_at > CURRENT_TIMESTAMP
			  AND EXISTS (SELECT 1 FROM automation_chat_confirmation_inputs i
				WHERE i.input_id = ? AND i.token_id = automation_chat_confirmation_receipts.token_id
				  AND i.project_id = automation_chat_confirmation_receipts.project_id
				  AND i.principal_id = automation_chat_confirmation_receipts.principal_id
				  AND i.thread_id = automation_chat_confirmation_receipts.thread_id
				  AND i.confirmation_method = 'command')`, in.ConfirmingUserInputID, in.ConfirmationTokenID,
			in.ProjectID, in.ConfirmationPrincipal, in.ConfirmationThreadID, in.Candidate.Name, in.Source,
			string(candidateJSON), in.ConfirmingUserInputID)
		if err != nil {
			return nil, nil, fmt.Errorf("consuming Automation confirmation: %w", err)
		}
		if affected, _ := result.RowsAffected(); affected != 1 {
			return nil, nil, errors.New("Automation confirmation is expired, already used, or does not match this Save")
		}
	}

	var automation models.Automation
	err = scanAutomation(conn.QueryRowContext(ctx, `SELECT id, project_id, stable_key, name, description, automation_type,
		lifecycle_state, health_state, health_reason, health_evaluated_at, published_version_id, template_revision,
		created_via, created_at, updated_at, archived_at FROM automations WHERE project_id = ? AND id = ?`, in.ProjectID, in.AutomationID), &automation)
	newAutomation := errors.Is(err, sql.ErrNoRows)
	if err != nil && !newAutomation {
		return nil, nil, err
	}
	if newAutomation {
		if in.ExpectedCurrentGraphID != "" {
			return nil, nil, errors.New("automation changed before Save")
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO automations
			(id, project_id, stable_key, name, description, automation_type, lifecycle_state, template_revision, created_via)
			VALUES (?, ?, ?, ?, ?, ?, 'active', ?, ?)`, in.AutomationID, in.ProjectID, in.StableKey,
			in.Candidate.Name, in.Candidate.Description, in.Candidate.AutomationType, in.TemplateRevision, in.CreatedVia); err != nil {
			return nil, nil, fmt.Errorf("creating Automation: %w", err)
		}
		automation = models.Automation{ID: in.AutomationID, ProjectID: in.ProjectID, StableKey: in.StableKey,
			Name: in.Candidate.Name, Description: in.Candidate.Description, AutomationType: in.Candidate.AutomationType,
			LifecycleState: models.AutomationActive, TemplateRevision: in.TemplateRevision, CreatedVia: in.CreatedVia}
	} else {
		currentGraphID := ""
		if automation.PublishedVersionID != nil {
			currentGraphID = *automation.PublishedVersionID
		}
		if currentGraphID != in.ExpectedCurrentGraphID {
			return nil, nil, errors.New("automation changed before Save; reopen it and save again")
		}
		if currentGraphID == "" {
			return nil, nil, errors.New("automation has no current saved graph")
		}
		var adapterKey string
		if err := conn.QueryRowContext(ctx, `SELECT adapter_key FROM automation_versions WHERE id = ? AND automation_id = ? AND project_id = ?`,
			currentGraphID, in.AutomationID, in.ProjectID).Scan(&adapterKey); err != nil {
			return nil, nil, err
		}
		if adapterKey != in.Candidate.AdapterKey {
			return nil, nil, fmt.Errorf("saved automation adapter cannot change from %q to %q", adapterKey, in.Candidate.AdapterKey)
		}
	}

	graphSequence := 1
	if in.ExpectedCurrentGraphID != "" {
		if err := conn.QueryRowContext(ctx, `SELECT COALESCE(MAX(version), 0) + 1
			FROM automation_versions WHERE project_id = ? AND automation_id = ?`, in.ProjectID, in.AutomationID).Scan(&graphSequence); err != nil {
			return nil, nil, fmt.Errorf("selecting current Automation graph sequence: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO automation_versions
		(id, project_id, automation_id, version, state, source, adapter_key, schema_version, published_at)
		VALUES (?, ?, ?, ?, 'published', ?, ?, ?, CURRENT_TIMESTAMP)`, in.GraphID, in.ProjectID, in.AutomationID,
		graphSequence, in.Source, in.Candidate.AdapterKey, in.Candidate.SchemaVersion); err != nil {
		return nil, nil, fmt.Errorf("creating current Automation graph: %w", err)
	}
	nodeIDs, err := writeAutomationGraph(ctx, conn, AutomationGraphWrite{ProjectID: in.ProjectID, AutomationID: in.AutomationID,
		GraphID: in.GraphID, Candidate: in.Candidate})
	if err != nil {
		return nil, nil, err
	}

	taskRepo := NewTaskRepo(r.db, nil)
	taskIDs := make(map[string]string, len(in.Tasks))
	createdTasks := make(map[string]bool)
	taskRelations := make(map[string]string, len(in.Tasks))
	for _, write := range in.Tasks {
		taskRelation := "owned"
		if write.ExistingTaskID != "" {
			reconciledTaskID, reconciledRelation, err := reconcileExistingAutomationTask(ctx, conn, in, write)
			if err != nil {
				return nil, nil, err
			}
			write.ExistingTaskID = reconciledTaskID
			if reconciledRelation != "" {
				taskRelation = reconciledRelation
			}
			if write.ExistingTaskID == "" && taskRelation == "shared" {
				return nil, nil, fmt.Errorf("shared task for node %q is unavailable", write.NodeKey)
			}
		}
		taskRelations[write.NodeKey] = taskRelation
		restoreMaintainedTask := in.ExpectedCurrentGraphID != "" &&
			(in.Candidate.AdapterKey == "native_sdlc" || in.Candidate.AdapterKey == "github_sdlc")
		if write.ExistingTaskID == "" && restoreMaintainedTask {
			createdVia := persistence.AutomationCompilerTaskCreatedVia(in.AutomationID, write.NodeKey)
			rows, err := conn.QueryContext(ctx, `SELECT id FROM tasks WHERE project_id = ? AND created_via = ? ORDER BY id LIMIT 2`, in.ProjectID, createdVia)
			if err != nil {
				return nil, nil, fmt.Errorf("finding preserved task for node %q: %w", write.NodeKey, err)
			}
			var preservedTaskIDs []string
			for rows.Next() {
				var taskID string
				if err := rows.Scan(&taskID); err != nil {
					rows.Close()
					return nil, nil, fmt.Errorf("scanning preserved task for node %q: %w", write.NodeKey, err)
				}
				preservedTaskIDs = append(preservedTaskIDs, taskID)
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return nil, nil, fmt.Errorf("reading preserved tasks for node %q: %w", write.NodeKey, err)
			}
			if err := rows.Close(); err != nil {
				return nil, nil, fmt.Errorf("closing preserved task lookup for node %q: %w", write.NodeKey, err)
			}
			if len(preservedTaskIDs) > 1 {
				return nil, nil, fmt.Errorf("more than one preserved task exists for node %q", write.NodeKey)
			}
			if len(preservedTaskIDs) == 1 {
				var bindings, schedules int
				if err := conn.QueryRowContext(ctx, `SELECT
					(SELECT COUNT(*) FROM automation_definition_resources WHERE resource_type = 'task' AND resource_id = ?),
					(SELECT COUNT(*) FROM schedules WHERE task_id = ?)`, preservedTaskIDs[0], preservedTaskIDs[0]).Scan(&bindings, &schedules); err != nil {
					return nil, nil, fmt.Errorf("checking preserved task ownership for node %q: %w", write.NodeKey, err)
				}
				if bindings != 0 || schedules != 0 {
					return nil, nil, fmt.Errorf("preserved task for node %q is still bound to another resource", write.NodeKey)
				}
				write.ExistingTaskID = preservedTaskIDs[0]
			}
		}
		if write.ExistingTaskID != "" {
			var projectID string
			if err := conn.QueryRowContext(ctx, `SELECT project_id FROM tasks WHERE id = ?`, write.ExistingTaskID).Scan(&projectID); err != nil {
				return nil, nil, fmt.Errorf("loading bound task for node %q: %w", write.NodeKey, err)
			}
			if projectID != in.ProjectID {
				return nil, nil, fmt.Errorf("task for node %q belongs to another project", write.NodeKey)
			}
			taskIDs[write.NodeKey] = write.ExistingTaskID
			continue
		}
		task := &models.Task{ProjectID: in.ProjectID, Title: write.Title, Prompt: write.Prompt, Category: models.CategoryBacklog,
			Priority: write.Priority, Status: models.StatusPending, AgentID: write.AgentID, AgentDefinitionID: write.AgentDefinitionID,
			CreatedVia: persistence.AutomationCompilerTaskCreatedVia(in.AutomationID, write.NodeKey)}
		if err := taskRepo.createWithExecutor(ctx, conn, task); err != nil {
			return nil, nil, fmt.Errorf("creating task for node %q: %w", write.NodeKey, err)
		}
		taskIDs[write.NodeKey] = task.ID
		createdTasks[task.ID] = true
	}

	var runnable []models.Task
	var restoredIDs []string
	for _, write := range in.Tasks {
		taskID := taskIDs[write.NodeKey]
		category := write.Category
		if automation.LifecycleState != models.AutomationActive && category == models.CategoryActive {
			category = models.CategoryBacklog
		}
		parentID := (*string)(nil)
		chainConfig := "{}"
		status := models.StatusPending
		if write.ApplyTopology {
			if write.ParentNodeKey != "" {
				id := taskIDs[write.ParentNodeKey]
				if id == "" {
					return nil, nil, fmt.Errorf("task node %q has no saved parent", write.NodeKey)
				}
				parentID = &id
				status = models.StatusBlocked
			}
			if write.ChildNodeKey != "" {
				childID := taskIDs[write.ChildNodeKey]
				if childID == "" {
					return nil, nil, fmt.Errorf("task node %q has no saved child", write.NodeKey)
				}
				encoded, err := json.Marshal(models.ChainConfiguration{Enabled: true, Trigger: "on_completion", ChildTaskID: childID,
					ChildAutomationNodeKey: write.ChildNodeKey, ChildTitle: write.ChildTitle, ChildPromptPrefix: write.ChildPromptPrefix,
					ChildCategory: string(write.ChildCategory)})
				if err != nil {
					return nil, nil, err
				}
				chainConfig = string(encoded)
			}
		}
		taskRelation := taskRelations[write.NodeKey]
		if taskRelation == "" {
			taskRelation = "owned"
		}
		if taskRelation == "shared" && write.ApplyTopology {
			return nil, nil, fmt.Errorf("shared task for node %q cannot use custom topology", write.NodeKey)
		}
		if taskRelation != "shared" {
			query := `UPDATE tasks SET title = ?, title_explicitly_set = 1, prompt = ?, category = ?, priority = ?, agent_id = ?, updated_at = CURRENT_TIMESTAMP`
			args := []any{write.Title, write.Prompt, category, write.Priority, write.AgentID}
			// New tasks already assigned and checked the agent in the INSERT.
			var guard string
			var guardArgs []any
			if !createdTasks[taskID] {
				query += `, agent_definition_id = ?`
				args = append(args, write.AgentDefinitionID)
				guard, guardArgs = taskAgentGuard(ctx, write.AgentDefinitionID, in.ProjectID)
			}
			if write.ApplyTopology {
				query += `, parent_task_id = ?, chain_config = ?, status = CASE WHEN status IN ('running','queued') THEN status ELSE ? END`
				args = append(args, parentID, chainConfig, status)
			}
			query += ` WHERE id = ? AND project_id = ?`
			args = append(args, taskID, in.ProjectID)
			if guard != "" {
				query += ` AND ` + guard
				args = append(args, guardArgs...)
			}
			result, err := conn.ExecContext(ctx, query, args...)
			if err != nil {
				if strings.Contains(err.Error(), "UNIQUE constraint failed: tasks.project_id, tasks.title") {
					return nil, nil, persistence.ErrDuplicateTask
				}
				return nil, nil, fmt.Errorf("saving task for node %q: %w", write.NodeKey, err)
			}
			if affected, _ := result.RowsAffected(); affected != 1 {
				if guard != "" {
					return nil, nil, persistence.ErrProjectDenied
				}
				return nil, nil, fmt.Errorf("task for node %q is unavailable", write.NodeKey)
			}
			if strings.TrimSpace(write.Goal) != "" {
				if err := setTaskGoalWithExecutor(ctx, conn, taskID, write.Goal, "set by Automation configuration"); err != nil {
					return nil, nil, fmt.Errorf("saving goal for task node %q: %w", write.NodeKey, err)
				}
			} else if write.ClearGoalMatch != "" {
				if _, err := conn.ExecContext(ctx, `UPDATE task_goals
                    SET status='cleared', reason=?, updated_at=datetime('now')
                    WHERE task_id=? AND objective=? AND status IN ('active','paused','blocked')`, inboxGoalClearedReason, taskID, write.ClearGoalMatch); err != nil {
					return nil, nil, fmt.Errorf("clearing previous goal for inbox %q: %w", write.NodeKey, err)
				}
			}
			// SubmitSavedAutomationTask recovers its principal from the owned task.
			// Publishing a new version must not borrow the previous publisher's identity.
			if editorPublish && !createdTasks[taskID] {
				if err := bindPublishedTask(ctx, conn, in.ProjectID, taskID, actor.UserID); err != nil {
					return nil, nil, err
				}
			}
		}
		if nodeID := nodeIDs[write.NodeKey]; nodeID != "" {
			if _, err := conn.ExecContext(ctx, `INSERT INTO automation_definition_resources
				(project_id, automation_id, version_id, node_id, resource_type, resource_id, relation)
				VALUES (?, ?, ?, ?, 'task', ?, ?)`, in.ProjectID, in.AutomationID, in.GraphID, nodeID, taskID, taskRelation); err != nil {
				return nil, nil, err
			}
		}
		if taskRelation == "shared" {
			continue
		}
		var storedCategory models.TaskCategory
		var storedStatus models.TaskStatus
		var storedParentID sql.NullString
		if err := conn.QueryRowContext(ctx, `SELECT category, status, parent_task_id FROM tasks WHERE id = ? AND project_id = ?`, taskID, in.ProjectID).
			Scan(&storedCategory, &storedStatus, &storedParentID); err != nil {
			return nil, nil, fmt.Errorf("loading saved task for node %q: %w", write.NodeKey, err)
		}
		if automation.LifecycleState == models.AutomationActive && storedCategory == models.CategoryActive && storedStatus == models.StatusPending && !storedParentID.Valid {
			restored, err := reactivateHiddenTask(ctx, conn, taskID)
			if err != nil {
				return nil, nil, fmt.Errorf("restoring runnable task for node %q: %w", write.NodeKey, err)
			}
			if restored {
				restoredIDs = append(restoredIDs, taskID)
			}
			runnable = append(runnable, models.Task{ID: taskID, ProjectID: in.ProjectID, Title: write.Title, Prompt: write.Prompt,
				Category: storedCategory, Priority: write.Priority, Status: storedStatus, AgentID: write.AgentID, AgentDefinitionID: write.AgentDefinitionID,
				ChainConfig: chainConfig, CreatedVia: persistence.AutomationCompilerTaskCreatedVia(in.AutomationID, write.NodeKey)})
		}
	}

	for _, write := range in.Schedules {
		taskID := taskIDs[write.TaskNodeKey]
		if taskID == "" {
			return nil, nil, fmt.Errorf("schedule node %q has no saved task", write.NodeKey)
		}
		enabled := automation.LifecycleState == models.AutomationActive && write.Enabled
		scheduleID := write.ExistingScheduleID
		if scheduleID != "" {
			scheduleID, err = reconcileExistingAutomationSchedule(ctx, conn, in, write, taskID)
			if err != nil {
				return nil, nil, err
			}
		}
		newSchedule := scheduleID == ""
		if newSchedule {
			nextRun := write.RunAt
			if err := conn.QueryRowContext(ctx, `INSERT INTO schedules
				(id, task_id, run_at, timezone, local_time, monthly_day, repeat_type, repeat_interval, enabled, clear_context_on_start, next_run)
				VALUES (lower(hex(randomblob(16))), ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
				RETURNING id`, taskID, write.RunAt, write.Timezone, write.LocalTime, write.MonthlyDay, write.RepeatType, write.RepeatInterval, enabled, write.ClearContextOnStart, nextRun).Scan(&scheduleID); err != nil {
				return nil, nil, fmt.Errorf("creating schedule for node %q: %w", write.NodeKey, err)
			}
		} else {
			if write.PreserveTiming {
				result, err := conn.ExecContext(ctx, `UPDATE schedules SET task_id = ?, enabled = ?, clear_context_on_start = CASE WHEN ? THEN clear_context_on_start ELSE ? END, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND task_id = ?`,
					taskID, enabled, write.PreserveContext, write.ClearContextOnStart, scheduleID, taskID)
				if err != nil {
					return nil, nil, fmt.Errorf("updating schedule for node %q: %w", write.NodeKey, err)
				}
				if affected, _ := result.RowsAffected(); affected != 1 {
					return nil, nil, fmt.Errorf("schedule for node %q no longer targets the task bound to that same node", write.NodeKey)
				}
			} else {
				updated := models.Schedule{ID: scheduleID, Timezone: write.Timezone, LocalTime: write.LocalTime, MonthlyDay: write.MonthlyDay, RunAt: write.RunAt,
					RepeatType: write.RepeatType, RepeatInterval: write.RepeatInterval, OccurrenceMoves: write.OccurrenceMoves}
				if err := updateScheduleSkips(ctx, conn, updated); err != nil {
					return nil, nil, err
				}
				next := write.RunAt
				if write.NextRun != nil {
					next = *write.NextRun
				}
				result, err := conn.ExecContext(ctx, `UPDATE schedules SET task_id = ?, run_at = ?, timezone = ?, local_time = ?, monthly_day = ?, repeat_type = ?, repeat_interval = ?, enabled = ?,
					clear_context_on_start = CASE WHEN ? THEN clear_context_on_start ELSE ? END, next_run = ?, updated_at = CURRENT_TIMESTAMP WHERE id = ? AND task_id = ?`, taskID, write.RunAt, write.Timezone, write.LocalTime, write.MonthlyDay, write.RepeatType,
					write.RepeatInterval, enabled, write.PreserveContext, write.ClearContextOnStart, next, scheduleID, taskID)
				if err != nil {
					return nil, nil, fmt.Errorf("updating schedule for node %q: %w", write.NodeKey, err)
				}
				if affected, _ := result.RowsAffected(); affected != 1 {
					return nil, nil, fmt.Errorf("schedule for node %q no longer targets the task bound to that same node", write.NodeKey)
				}
				if err := restoreScheduleMoves(ctx, conn, scheduleID, write.RunAt, write.OccurrenceMoves); err != nil {
					return nil, nil, err
				}
			}
		}
		// Keep the configured identity on administrative edits. An Editor may only
		// publish work that runs with their own permissions.
		if identified && (newSchedule || editorPublish) {
			if err := authorizeSlackTaskMutation(ctx, conn, taskID); err != nil {
				return nil, nil, err
			}
			if err := bindPublishedSchedule(ctx, conn, scheduleID, actor.UserID); err != nil {
				return nil, nil, err
			}
		}
		nodeID := nodeIDs[write.NodeKey]
		if nodeID == "" {
			return nil, nil, fmt.Errorf("schedule node %q is unavailable", write.NodeKey)
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO automation_definition_resources
			(project_id, automation_id, version_id, node_id, resource_type, resource_id, relation)
			VALUES (?, ?, ?, ?, 'schedule', ?, 'owned')`, in.ProjectID, in.AutomationID, in.GraphID, nodeID, scheduleID); err != nil {
			return nil, nil, err
		}
		ownershipState := "active"
		if automation.LifecycleState == models.AutomationPaused {
			ownershipState = "paused"
		} else if automation.LifecycleState == models.AutomationArchived {
			ownershipState = "archived"
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO automation_trigger_owners
			(schedule_id, project_id, automation_id, version_id, node_id, ownership_state)
			VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT(schedule_id) DO UPDATE SET version_id = excluded.version_id,
			node_id = excluded.node_id, ownership_state = excluded.ownership_state, updated_at = CURRENT_TIMESTAMP`, scheduleID,
			in.ProjectID, in.AutomationID, in.GraphID, nodeID, ownershipState); err != nil {
			return nil, nil, err
		}
	}

	if err := deleteObsoleteOwnedAutomationSchedules(ctx, conn, in.ProjectID, in.AutomationID, in.GraphID); err != nil {
		return nil, nil, err
	}

	if _, err := conn.ExecContext(ctx, `UPDATE automations SET name = ?, description = ?, automation_type = ?, lifecycle_state = ?,
		template_revision = ?, published_version_id = ?, archived_at = CASE WHEN ? = 'archived' THEN archived_at ELSE NULL END, updated_at = CURRENT_TIMESTAMP
		WHERE id = ? AND project_id = ?`, in.Candidate.Name, in.Candidate.Description, in.Candidate.AutomationType,
		automation.LifecycleState, in.TemplateRevision, in.GraphID, automation.LifecycleState, in.AutomationID, in.ProjectID); err != nil {
		return nil, nil, err
	}
	if in.ExpectedCurrentGraphID != "" {
		if err := backfillLegacyGitHubIssueTaskOrigins(ctx, conn, in.ProjectID, in.AutomationID, in.ExpectedCurrentGraphID); err != nil {
			return nil, nil, err
		}
		if err := archiveAutomationLaunchAuthority(ctx, conn, in.ProjectID, in.AutomationID, in.GraphID); err != nil {
			return nil, nil, err
		}
		reviews, err := carryPublicationReviews(ctx, conn, in, nodeIDs, taskIDs)
		if err != nil {
			return nil, nil, fmt.Errorf("carrying publication reviews: %w", err)
		}
		if _, err := conn.ExecContext(ctx, `DELETE FROM automation_versions WHERE id <> ? AND automation_id = ? AND project_id = ?`,
			in.GraphID, in.AutomationID, in.ProjectID); err != nil {
			return nil, nil, err
		}
		// Old work items cascade on graph deletion. Restore their live positions
		// without claiming the alert or starting a new execution.
		for _, review := range reviews {
			a := review.alert
			ac := models.AutomationContext{ProjectID: in.ProjectID, Bindings: []models.AutomationBinding{review.producer}}
			if err := recordAlertCreatedProjection(ctx, conn, a, ac); err != nil {
				return nil, nil, err
			}
			if a.DecisionState == models.AlertDecisionApproved {
				if err := recordAlertDecisionProjection(ctx, conn, in.ProjectID, a.ID, a.DecisionState, a.Publication.Revision); err != nil {
					return nil, nil, err
				}
			}
		}
		if _, err := conn.ExecContext(ctx, `UPDATE automation_versions SET version = 1 WHERE id = ? AND automation_id = ? AND project_id = ?`,
			in.GraphID, in.AutomationID, in.ProjectID); err != nil {
			return nil, nil, err
		}
	}

	if err := scanAutomation(conn.QueryRowContext(ctx, `SELECT id, project_id, stable_key, name, description, automation_type,
		lifecycle_state, health_state, health_reason, health_evaluated_at, published_version_id, template_revision,
		created_via, created_at, updated_at, archived_at FROM automations WHERE project_id = ? AND id = ?`, in.ProjectID, in.AutomationID), &automation); err != nil {
		return nil, nil, err
	}
	definition, err := r.loadDefinition(ctx, conn, automation, in.GraphID)
	if err != nil {
		return nil, nil, err
	}
	if identified {
		if _, err := conn.ExecContext(ctx, `INSERT INTO automation_version_publishers(version_id,user_id) VALUES(?,?)`, in.GraphID, actor.UserID); err != nil {
			return nil, nil, err
		}
		details, err := json.Marshal(map[string]string{"graph_id": in.GraphID})
		if err != nil {
			return nil, nil, err
		}
		if err := projectAudit(ctx, conn, in.ProjectID, actor.UserID, "automation.published", in.AutomationID, string(details)); err != nil {
			return nil, nil, err
		}
	}
	if err := snapshotSlackPublisher(ctx, conn, in.GraphID); err != nil {
		return nil, nil, err
	}
	if err := snapshotDiscordPublisher(ctx, conn, in.GraphID); err != nil {
		return nil, nil, err
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return nil, nil, err
	}

	if len(restoredIDs) > 0 {
		notifier := NewTaskRepo(r.db, r.broadcaster)
		for _, id := range restoredIDs {
			notifier.visibilityChanged(ctx, in.ProjectID, id)
		}
	}
	r.PublishInvalidation(events.AutomationDefinitionUpdated, in.ProjectID, models.AutomationBinding{AutomationID: in.AutomationID, VersionID: in.GraphID})
	return definition, runnable, nil
}

func backfillLegacyGitHubIssueTaskOrigins(ctx context.Context, exec sqlExecutor, projectID, automationID, versionID string) error {
	if _, err := exec.ExecContext(ctx, `INSERT INTO automation_github_issue_task_provenance
		(project_id, automation_id, task_id, issue_resource_id, implementation_node_key, created_from_version_id, created_from_node_id)
		SELECT activity.project_id, activity.automation_id, task_resource.resource_id, issue_resource.resource_id,
			node.node_key, activity.version_id, activity.node_id
		FROM automation_activities activity
		JOIN automation_nodes node ON node.id = activity.node_id
			AND node.version_id = activity.version_id AND node.automation_id = activity.automation_id
			AND node.project_id = activity.project_id
		JOIN automation_activity_resources task_resource ON task_resource.activity_id = activity.id
			AND task_resource.resource_type = 'task' AND task_resource.relation = 'child'
		JOIN tasks task ON task.id = task_resource.resource_id AND task.project_id = activity.project_id
		JOIN automation_activity_resources issue_resource ON issue_resource.activity_id = activity.id
			AND issue_resource.resource_type = 'github_issue'
		WHERE activity.project_id = ? AND activity.automation_id = ? AND activity.version_id = ?
			AND activity.activity_type = 'create_task' AND activity.work_item_id IS NOT NULL
			AND activity.activity_key = 'work-item:' || activity.work_item_id || ':implementation-task'
			AND node.node_type = 'agent_task' AND node.role IN ('task', 'implementation')
		ON CONFLICT(project_id, task_id) DO NOTHING`, projectID, automationID, versionID); err != nil {
		return fmt.Errorf("backfilling Automation GitHub issue task provenance: %w", err)
	}
	_, err := exec.ExecContext(ctx, `UPDATE tasks
		SET created_via = (
			SELECT 'automation:' || activity.automation_id || ':' || node.node_key
			FROM automation_activity_resources resource
			JOIN automation_activities activity ON activity.id = resource.activity_id
			JOIN automation_nodes node ON node.id = activity.node_id
				AND node.version_id = activity.version_id AND node.automation_id = activity.automation_id
				AND node.project_id = activity.project_id
			WHERE resource.resource_type = 'task' AND resource.resource_id = tasks.id AND resource.relation = 'child'
				AND activity.project_id = ? AND activity.automation_id = ? AND activity.version_id = ?
				AND activity.activity_type = 'create_task' AND activity.work_item_id IS NOT NULL
				AND activity.activity_key = 'work-item:' || activity.work_item_id || ':implementation-task'
				AND node.node_type = 'agent_task' AND node.role IN ('task', 'implementation')
			ORDER BY activity.started_at, activity.id LIMIT 1)
		WHERE project_id = ? AND trim(COALESCE(created_via, '')) = ''
			AND EXISTS (
				SELECT 1 FROM automation_activity_resources resource
				JOIN automation_activities activity ON activity.id = resource.activity_id
				JOIN automation_nodes node ON node.id = activity.node_id
					AND node.version_id = activity.version_id AND node.automation_id = activity.automation_id
					AND node.project_id = activity.project_id
				WHERE resource.resource_type = 'task' AND resource.resource_id = tasks.id AND resource.relation = 'child'
					AND activity.project_id = ? AND activity.automation_id = ? AND activity.version_id = ?
					AND activity.activity_type = 'create_task' AND activity.work_item_id IS NOT NULL
					AND activity.activity_key = 'work-item:' || activity.work_item_id || ':implementation-task'
					AND node.node_type = 'agent_task' AND node.role IN ('task', 'implementation'))`,
		projectID, automationID, versionID, projectID, projectID, automationID, versionID)
	if err != nil {
		return fmt.Errorf("backfilling legacy Automation GitHub issue task origins: %w", err)
	}
	return nil
}

// Keep the channel evidence for future runs tied to the publisher of this version.
func bindPublishedTask(ctx context.Context, tx sqlExecutor, projectID, taskID, userID string) error {
	if err := authorizeSlackTaskMutation(ctx, tx, taskID); err != nil {
		return err
	}
	if err := authorizeTelegramTask(ctx, tx, models.Task{ProjectID: projectID}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM telegram_task_provenance WHERE task_id=?`, taskID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM discord_task_provenance WHERE task_id=?`, taskID); err != nil {
		return err
	}
	if err := saveTelegramTaskProvenance(ctx, tx, taskID); err != nil {
		return err
	}
	if err := saveDiscordTaskProvenance(ctx, tx, taskID); err != nil {
		return err
	}
	if err := saveTaskRunIdentity(ctx, tx, projectID, taskID, userID); err != nil {
		return err
	}
	// Unchanged goals keep their progress, but continuations must use the new publisher.
	goal, err := scanTaskGoal(tx.QueryRowContext(ctx, `UPDATE task_goals
		SET run_as_user_id=?, updated_at=datetime('now')
		WHERE task_id=? AND run_as_user_id<>? AND status IN ('active','paused','blocked')
		RETURNING `+taskGoalSelectColumns, userID, taskID, userID))
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	return auditTaskGoalIdentity(ctx, tx, goal)
}

// Store the schedule executor and its channel evidence together.
func bindPublishedSchedule(ctx context.Context, tx sqlExecutor, scheduleID, userID string) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO schedule_run_identities(schedule_id,user_id) VALUES(?,?)
        ON CONFLICT(schedule_id) DO UPDATE SET user_id=excluded.user_id`, scheduleID, userID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM slack_schedule_provenance WHERE schedule_id=?`, scheduleID); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM discord_schedule_provenance WHERE schedule_id=?`, scheduleID); err != nil {
		return err
	}
	if err := snapshotSlackSchedule(ctx, tx, scheduleID); err != nil {
		return err
	}
	return snapshotDiscordSchedule(ctx, tx, scheduleID)
}
