package sqlite

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestCheckpointOwnership(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewExecutionRepo(db)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('editor','editor');
 INSERT INTO org_memberships VALUES('second','editor','member'),('second','local-owner','owner'),('default','editor','member');
 INSERT INTO projects(id,name) VALUES('p2','Second');
 UPDATE project_organizations SET org_id='second',owner_user_id='local-owner' WHERE project_id='p2';
 INSERT INTO project_members VALUES('p2','editor','editor');
 INSERT INTO tasks(id,project_id,title) VALUES('t2','p2','Second'),('other','default','Other');
 INSERT INTO executions(id,task_id,status) VALUES('foreign','other','running')`)
	require.NoError(t, err)
	editor := models.WithPrincipal(t.Context(), models.Principal{UserID: "editor", OrgID: "second"})
	wrong := models.WithPrincipal(t.Context(), models.Principal{UserID: "editor", OrgID: models.DefaultOrgID})
	admin := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	for _, cp := range []models.ChatCompactionCheckpoint{
		{ScopeType: "task", ScopeID: "t2"}, {ScopeType: "chat_project", ScopeID: "p2"},
		{ScopeType: "chat_project", ScopeID: models.WorkspaceChatScope(editor, models.AllProjectsID)},
	} {
		t.Run(cp.ScopeID, func(t *testing.T) {
			cp.Summary = "saved"
			cp.ProviderSessionStateJSON = `{"value":1}`
			cp.History = []models.Execution{{Output: "secret"}}
			require.NoError(t, repo.UpsertChatCompactionCheckpoint(editor, cp))
			require.NoError(t, repo.UpsertChatProviderSessionState(editor, cp))
			_, revision, err := repo.GetChatCompactionCheckpointIfChanged(editor, cp.ScopeType, cp.ScopeID, "")
			require.NoError(t, err)
			require.NotEmpty(t, revision)
			replacement := cp
			replacement.Summary = "changed"
			replacement.ProviderSessionStateJSON = "changed"
			deny := func(ctx context.Context) {
				t.Helper()
				direct, err := repo.GetChatCompactionCheckpoint(ctx, cp.ScopeType, cp.ScopeID)
				require.NoError(t, err)
				require.Nil(t, direct)
				got, v, err := repo.GetChatCompactionCheckpointIfChanged(ctx, cp.ScopeType, cp.ScopeID, revision)
				require.NoError(t, err)
				require.Nil(t, got)
				require.Empty(t, v)
				require.ErrorIs(t, repo.UpsertChatCompactionCheckpoint(ctx, replacement), persistence.ErrProjectDenied)
				require.ErrorIs(t, repo.UpsertChatProviderSessionState(ctx, replacement), persistence.ErrProjectDenied)
				owner := models.ConversationOwner{ScopeType: cp.ScopeType, ScopeID: cp.ScopeID}
				rows, err := repo.ReadConversationHeads(ctx, owner, "", 0)
				require.NoError(t, err)
				require.Empty(t, rows)
				_, err = repo.AppendConversationChanges(ctx, owner, []models.ConversationChange{conversationChange("bad", "bad", `{}`)})
				require.ErrorIs(t, err, persistence.ErrProjectDenied)
			}
			deny(t.Context())
			deny(wrong)
			_, err = db.Exec(`UPDATE users SET disabled=1 WHERE id='editor'`)
			require.NoError(t, err)
			deny(editor)
			_, err = db.Exec(`UPDATE users SET disabled=0 WHERE id='editor'`)
			require.NoError(t, err)
			deny(persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID))
			if cp.ScopeID == models.WorkspaceChatScope(editor, models.AllProjectsID) {
				deny(admin)
			} else {
				_, err = db.Exec(`UPDATE project_members SET role='viewer' WHERE project_id='p2'`)
				require.NoError(t, err)
				got, err := repo.GetChatCompactionCheckpoint(editor, cp.ScopeType, cp.ScopeID)
				require.NoError(t, err)
				require.NotNil(t, got)
				require.ErrorIs(t, repo.UpsertChatCompactionCheckpoint(editor, replacement), persistence.ErrProjectDenied)
				_, err = db.Exec(`UPDATE project_members SET role='editor' WHERE project_id='p2'`)
				require.NoError(t, err)
			}
			replacement.Strategy = "local_summary_inflight"
			replacement.SourceExecutionID = "foreign"
			require.ErrorIs(t, repo.SaveInTurnCompactionCheckpoint(editor, replacement), persistence.ErrProjectDenied)
			_, err = db.Exec(`DELETE FROM org_memberships WHERE user_id='editor' AND org_id='second'`)
			require.NoError(t, err)
			deny(editor)
			_, err = db.Exec(`INSERT INTO org_memberships VALUES('second','editor','member')`)
			require.NoError(t, err)
			saved, err := repo.GetChatCompactionCheckpoint(editor, cp.ScopeType, cp.ScopeID)
			require.NoError(t, err)
			require.NotNil(t, saved)
			require.Equal(t, cp.Summary, saved.Summary)
			require.Equal(t, cp.ProviderSessionStateJSON, saved.ProviderSessionStateJSON)
		})
	}
}
