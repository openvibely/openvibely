package sqlite

import (
	"context"
	"database/sql"
	"errors"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func (r *TaskRepo) SetModelEffort(ctx context.Context, taskID string, agent models.LLMConfig, effort string) error {
	return r.SetModelOverrides(ctx, taskID, agent, &effort, nil)
}

// SetModelOverrides saves both controls atomically. Nil preserves the other
// control; an empty value resets only that control to the model default.
func (r *TaskRepo) SetModelOverrides(ctx context.Context, taskID string, agent models.LLMConfig, effort, tier *string) error {
	return withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireTaskEdit(ctx, tx, taskID, false); err != nil {
			return err
		}
		if err := requireTaskModelOrg(ctx, tx, taskID, agent.ID); err != nil {
			return err
		}
		_, err := tx.ExecContext(ctx, upsertTaskModelOverrides, taskID, agent.ID, agent.Model, effort, tier)
		return err
	})
}

func requireTaskModelOrg(ctx context.Context, tx sqlExecutor, taskID, modelID string) error {
	var valid bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM tasks t LEFT JOIN project_organizations p ON p.project_id=t.project_id
 JOIN agent_configs a ON a.org_id=CASE WHEN t.project_id='__all_projects__' THEN t.chat_org_id ELSE p.org_id END
 WHERE t.id=? AND a.id=?)`, taskID, modelID).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return persistence.ErrProjectDenied
	}
	return nil
}

const upsertTaskModelOverrides = `INSERT INTO task_model_overrides(task_id,agent_config_id,model,effort,service_tier)
 VALUES(?,?,?,?,?) ON CONFLICT(task_id,agent_config_id,model) DO UPDATE SET
 effort=COALESCE(excluded.effort,task_model_overrides.effort),
 service_tier=COALESCE(excluded.service_tier,task_model_overrides.service_tier)`

// SaveTaskModel commits a local selection and its optional personal defaults together.
func (r *TaskRepo) SaveTaskModel(ctx context.Context, taskID string, agent *models.LLMConfig, effort, tier, choice string, preferences map[string]string, previous *models.TaskModelSnapshot) error {
	changed := false
	err := withImmediateTx(ctx, r.db, func(tx sqlExecutor) error {
		if err := requireTaskEdit(ctx, tx, taskID, false); err != nil {
			return err
		}
		if agent != nil {
			if err := requireTaskModelOrg(ctx, tx, taskID, agent.ID); err != nil {
				return err
			}
		}
		if choice != "" && choice != models.TaskModelAuto && choice != models.TaskModelDefault {
			if err := requireTaskModelOrg(ctx, tx, taskID, choice); err != nil {
				return err
			}
		}
		if len(preferences) > 0 {
			if err := checkPreferenceUser(ctx, tx, persistence.PreferenceUser(ctx), preferences); err != nil {
				return err
			}
		}
		// Compare inside the write transaction. A queued send may still use its
		// captured model, but cannot revert a more recent picker edit.
		if previous != nil {
			current, err := taskModelSettings(ctx, tx, taskID, "")
			if err != nil {
				return err
			}
			if current == nil {
				return persistence.ErrTaskModelConflict
			}
			saved := models.TaskModelSnapshot{AgentID: current.Config.ID, Effort: current.Effort, ServiceTier: current.ServiceTier}
			if current.ModelSelection == models.TaskModelDefault {
				saved.AgentID = models.TaskModelDefault
			}
			requested := models.TaskModelSnapshot{}
			if agent != nil {
				requested = models.TaskModelSnapshot{AgentID: choice, Effort: effort, ServiceTier: tier}
			}
			if saved != *previous {
				// A lost response can leave the requested settings already committed.
				if saved == requested {
					return nil
				}
				return persistence.ErrTaskModelConflict
			}
			// Recovery may fill a missing preference but must preserve existing choices.
			for key, value := range preferences {
				if _, err := tx.ExecContext(ctx, `INSERT INTO user_preferences(user_id,key,value) VALUES(?,?,?) ON CONFLICT(user_id,key) DO NOTHING`, persistence.PreferenceUser(ctx), preferenceKey(ctx, key), value); err != nil {
					return err
				}
			}
			preferences = nil
			if saved.AgentID == requested.AgentID {
				choice = ""
			}
			if saved == requested {
				return nil
			}
		}
		var id *string
		if agent != nil {
			if _, err := tx.ExecContext(ctx, upsertTaskModelOverrides, taskID, agent.ID, agent.Model, effort, tier); err != nil {
				return err
			}
		}
		changed = agent != nil || choice != ""
		if choice != "" {
			mode := choice
			if choice != models.TaskModelAuto && choice != models.TaskModelDefault {
				mode, id = models.TaskModelExplicit, &choice
			}
			if _, err := tx.ExecContext(ctx, `UPDATE tasks SET agent_id = ?, model_selection = ?, updated_at = datetime('now') WHERE id = ?`, id, mode, taskID); err != nil {
				return err
			}
		}
		return setPreferences(ctx, tx, persistence.PreferenceUser(ctx), preferences)
	})
	if err == nil && changed {
		if choice != "" && previous == nil {
			r.invalidateBoardProperty(ctx, taskID, "agent_id")
		} else {
			r.invalidateBoard(ctx, taskID)
		}
	}
	return err
}

func (r *TaskRepo) ModelEffort(ctx context.Context, taskID string, agent models.LLMConfig) (string, error) {
	effort, _, err := modelOverrides(ctx, r.db, taskID, agent)
	return effort, err
}

type modelOverrideQuerier interface {
	QueryRowContext(context.Context, string, ...interface{}) *sql.Row
}

// Each field inherits independently. NULL inherits; explicit empty does not.
const taskOverrideJoins = `
 LEFT JOIN tasks parent ON parent.id=t.parent_task_id
     AND t.swarm_role='planner' AND parent.swarm_role='swarm_parent'
 LEFT JOIN task_model_overrides own ON own.task_id=t.id
     AND own.agent_config_id=a.id AND own.model=a.model
 LEFT JOIN task_model_overrides inherited ON inherited.task_id=parent.id
     AND inherited.agent_config_id=a.id AND inherited.model=a.model`

func validModelOverrides(agent models.LLMConfig, effort, tier string) (string, string) {
	if !models.ValidConversationEffort(agent, effort) {
		effort = ""
	}
	if !models.ValidServiceTier(agent, tier) {
		tier = ""
	}
	return effort, tier
}

func modelOverrides(ctx context.Context, db modelOverrideQuerier, taskID string, agent models.LLMConfig) (string, string, error) {
	var effort, tier string
	err := db.QueryRowContext(ctx, `SELECT COALESCE(own.effort,inherited.effort,''),
 COALESCE(own.service_tier,inherited.service_tier,'')
 FROM tasks t CROSS JOIN (SELECT ? AS id, ? AS model) a`+taskOverrideJoins+` WHERE t.id=? AND `+workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id"), agent.ID, agent.Model, taskID).Scan(&effort, &tier)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	effort, tier = validModelOverrides(agent, effort, tier)
	return effort, tier, nil
}

func (r *TaskRepo) ApplyModelEffort(ctx context.Context, taskID string, agent *models.LLMConfig) error {
	if agent == nil {
		return nil
	}
	effort, tier, err := modelOverrides(ctx, r.db, taskID, *agent)
	if err != nil {
		return err
	}
	if effort != "" {
		agent.ReasoningEffort = effort
	}
	if tier != "" {
		agent.ServiceTier = tier
	}
	return nil
}

// TaskModelSettings reads task, configuration defaults, and both overrides in
// one statement. The picker can request another configuration before selecting it.
func (r *TaskRepo) TaskModelSettings(ctx context.Context, taskID, selectedID string) (*models.TaskModelSettings, error) {
	return taskModelSettings(ctx, r.db, taskID, selectedID)
}

func taskModelSettings(ctx context.Context, db modelOverrideQuerier, taskID, selectedID string) (*models.TaskModelSettings, error) {
	var out models.TaskModelSettings
	err := db.QueryRowContext(ctx, `SELECT t.model_selection,t.project_id,COALESCE(a.id,''),COALESCE(a.provider,''),COALESCE(a.model,''),
 COALESCE(a.reasoning_effort,''),COALESCE(a.service_tier,''),
 COALESCE(a.preset_slug,''), COALESCE(a.model_capabilities_json,''), `+managedThinkingProjection("a.")+`,
 COALESCE(own.effort,inherited.effort,''),COALESCE(own.service_tier,inherited.service_tier,'')
 FROM tasks t
 LEFT JOIN projects p ON p.id=t.project_id
 LEFT JOIN agent_configs a ON a.id=CASE
 WHEN ?='' AND t.model_selection='auto' THEN NULL
 WHEN ?='default' THEN COALESCE(p.default_agent_config_id,
     (SELECT id FROM agent_configs ORDER BY is_default DESC,name ASC,id ASC LIMIT 1))
 WHEN ?='' THEN COALESCE(t.agent_id,p.default_agent_config_id,
     (SELECT id FROM agent_configs ORDER BY is_default DESC,name,id LIMIT 1)) ELSE ? END`+taskOverrideJoins+` WHERE t.id=? AND `+workspaceChatPredicate(ctx, "t.project_id", "t.chat_owner_user_id"), selectedID, selectedID, selectedID, selectedID, taskID).Scan(
		&out.ModelSelection, &out.ProjectID, &out.Config.ID, &out.Config.Provider, &out.Config.Model, &out.Config.ReasoningEffort, &out.Config.ServiceTier, &out.Config.PresetSlug, &out.Config.ModelCapabilitiesJSON, &out.Config.ExtraBodyJSON, &out.Effort, &out.ServiceTier)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out.Effort, out.ServiceTier = validModelOverrides(out.Config, out.Effort, out.ServiceTier)
	return &out, nil
}
