package sqlite

import (
	"context"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Checkpoint identifiers are supplied by the caller. Verify the stored task or
// project grant, or the exact personal workspace key and current membership.
func checkpointAccess(ctx context.Context, kind, id string, edit bool) string {
	switch kind {
	case "task", "task_thread":
		return `EXISTS (SELECT 1 FROM tasks t WHERE t.id=` + textLiteral(id) + ` AND ` + scopedChatTaskPredicate(ctx, "t.project_id", "t.chat_owner_user_id", edit) + `)`
	case "chat_project":
		if id == models.AllProjectsID || strings.HasPrefix(id, models.AllProjectsID+":") {
			p, ok := models.PrincipalFromContext(ctx)
			if !ok || p.UserID == "" || id != models.WorkspaceChatScope(ctx, models.AllProjectsID) {
				return "0"
			}
			return memberOrgSQL(ctx) + ` IS NOT NULL`
		}
		return `EXISTS (SELECT 1 FROM projects p WHERE p.id=` + textLiteral(id) + ` AND ` + accessibleProjectPredicate(ctx, "p.id", edit) + `)`
	default:
		return "0"
	}
}

func requireCheckpointEdit(ctx context.Context, tx sqlExecutor, kind, id string) error {
	var allowed bool
	if err := tx.QueryRowContext(ctx, `SELECT `+checkpointAccess(ctx, kind, id, true)).Scan(&allowed); err != nil {
		return err
	}
	if !allowed {
		return persistence.ErrProjectDenied
	}
	return nil
}

// Only borrow replay rows or retire an in-flight replay from this conversation.
func checkpointSourceTask(ctx context.Context, c models.ChatCompactionCheckpoint) string {
	if c.ScopeType != "chat_project" {
		return `t.id=` + textLiteral(c.ScopeID)
	}
	if c.ScopeID == models.WorkspaceChatScope(ctx, models.AllProjectsID) {
		p, ok := models.PrincipalFromContext(ctx)
		if !ok {
			return "0"
		}
		return `t.category='chat' AND t.project_id='__all_projects__' AND t.chat_org_id=` + memberOrgSQL(ctx) + ` AND t.chat_owner_user_id=` + textLiteral(p.UserID)
	}
	return `t.category='chat' AND t.project_id=` + textLiteral(c.ScopeID)
}
