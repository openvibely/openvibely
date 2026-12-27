package modeldefaults

import (
	"context"
	"database/sql"

	"github.com/openvibely/openvibely/internal/models"
)

type queryer interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func ForProjectTask(ctx context.Context, db queryer, projectID string) (*string, error) {
	return resolve(ctx, db, projectID, true, true)
}

// ForTask retains the pre-organization schema for migration 251.
func ForTask(ctx context.Context, db queryer, projectID string) (*string, error) {
	return resolve(ctx, db, projectID, true, false)
}

// ForReplacement only considers configured defaults after a model is deleted.
func ForReplacement(ctx context.Context, db queryer, projectID string) (*string, error) {
	return resolve(ctx, db, projectID, false, true)
}

func resolve(ctx context.Context, db queryer, projectID string, allowVisible, scoped bool) (*string, error) {
	join := ""
	if scoped {
		join = " JOIN project_organizations po ON po.project_id=p.id AND po.org_id=a.org_id "
	}
	rows, err := db.QueryContext(ctx, `SELECT a.id, a.provider, a.model, a.auth_method, a.provider_connection_id, a.discovered_model_json
		FROM agent_configs a LEFT JOIN projects p ON p.id = ?
		`+join+` WHERE a.model != 'pending-discovery' AND
			(a.id = p.default_agent_config_id OR a.is_default = 1 OR (? AND a.discovery_visible = 1))
		ORDER BY (a.id = p.default_agent_config_id) DESC, a.is_default DESC, a.name, a.id`, projectID, allowVisible)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var cfg models.LLMConfig
		if err := rows.Scan(&cfg.ID, &cfg.Provider, &cfg.Model, &cfg.AuthMethod, &cfg.ProviderConnectionID, &cfg.DiscoveredModelJSON); err != nil {
			return nil, err
		}
		if cfg.SupportedForConnection() {
			return &cfg.ID, rows.Close()
		}
	}
	return nil, rows.Err()
}
