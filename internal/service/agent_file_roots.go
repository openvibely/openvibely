package service

import (
	"context"
	"encoding/hex"
	"path/filepath"

	"github.com/openvibely/openvibely/internal/agentlibrary"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// AgentFileRoots scopes mutable agent packages, including those in shared checkouts.
// The original organization keeps its existing paths. Standalone skills use separate roots.
func AgentFileRoots(ctx context.Context, global, project string) agentlibrary.SkillRoots {
	org, _ := persistence.MaintenanceOrg(ctx)
	if p, ok := models.PrincipalFromContext(ctx); ok {
		if p.UserID == "" {
			return agentlibrary.SkillRoots{}
		}
		org = p.OrgID
	}
	if org == "" {
		return agentlibrary.SkillRoots{}
	}
	scoped := func(root string) string {
		if root == "" || org == models.DefaultOrgID {
			return root
		}
		// Encode IDs as one component, distinct even on case-insensitive filesystems.
		return filepath.Join(root, "organizations", hex.EncodeToString([]byte(org)))
	}
	return agentlibrary.SkillRoots{Global: scoped(global), Project: scoped(project)}
}

// AgentReadRoots also exposes the shared global packages installed by builtinskills.
func AgentReadRoots(ctx context.Context, global, project, key string) agentlibrary.SkillRoots {
	roots := AgentFileRoots(ctx, global, project)
	if roots.Global != "" && isBuiltInSystemAgentKey(key) {
		roots.Global = global
	}
	return roots
}
