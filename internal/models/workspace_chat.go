package models

import "context"

func WorkspaceChatScope(ctx context.Context, projectID string) string {
	if projectID == AllProjectsID {
		if p, ok := PrincipalFromContext(ctx); ok {
			// Preserve existing checkpoints for the default organization.
			if p.OrgID != "" && p.OrgID != DefaultOrgID {
				return projectID + ":org:" + p.OrgID + ":user:" + p.UserID
			}
			return projectID + ":user:" + p.UserID
		}
	}
	return projectID
}
