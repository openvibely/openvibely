package modeldefaults

import (
	"context"
	"database/sql"

	"github.com/openvibely/openvibely/internal/models"
)

// ForTask resolves a project default, global default, or visible fallback in
// that order. A saved configuration can outlive support for its model or auth.
func ForTask(ctx context.Context, db interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, projectID string) (*string, error) {
	rows, err := db.QueryContext(ctx, `SELECT a.id, a.provider, a.model, a.auth_method, a.provider_connection_id, a.discovered_model_json
		FROM agent_configs a LEFT JOIN projects p ON p.id = ?
		WHERE a.model != 'pending-discovery' AND
			(a.id = p.default_agent_config_id OR a.is_default = 1 OR a.discovery_visible = 1)
		ORDER BY (a.id = p.default_agent_config_id) DESC, a.is_default DESC, a.name, a.id`, projectID)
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
