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
	return agentlibrary.SkillRoots{Global: organizationFileRoot(ctx, global), Project: organizationFileRoot(ctx, project)}
}

// organizationFileRoot keeps legacy files in place for the default organization.
func organizationFileRoot(ctx context.Context, root string) string {
	org, _ := persistence.MaintenanceOrg(ctx)
	if p, ok := models.PrincipalFromContext(ctx); ok {
		if p.UserID == "" {
			return ""
		}
		org = p.OrgID
	}
	if org == "" || root == "" {
		return ""
	}
	if org == models.DefaultOrgID {
		return root
	}
	// Encode IDs as one component, distinct even on case-insensitive filesystems.
	return filepath.Join(root, "organizations", hex.EncodeToString([]byte(org)))
}

// AgentReadRoots also exposes the shared global packages installed by builtinskills.
func AgentReadRoots(ctx context.Context, global, project, key string) agentlibrary.SkillRoots {
	roots := AgentFileRoots(ctx, global, project)
	if roots.Global != "" && isBuiltInSystemAgentKey(key) {
		roots.Global = global
	}
	return roots
}
