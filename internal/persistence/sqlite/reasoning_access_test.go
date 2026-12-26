package sqlite

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestReasoningAccess(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewExecutionRepo(db)
	_, err := db.Exec(`INSERT INTO organizations VALUES ('second','Second');
 INSERT INTO users(id,username) VALUES ('member','member');
 INSERT INTO org_memberships VALUES ('second','local-owner','owner'),('second','member','member');
 INSERT INTO projects(id,name) VALUES ('p2','Second');
 UPDATE project_organizations SET org_id='second' WHERE project_id='p2';
 INSERT INTO project_members VALUES ('p2','member','viewer');
 INSERT INTO tasks(id,title,project_id,category,chat_org_id,chat_owner_user_id) VALUES
 ('a','a','default','active','default',''),('b','b','p2','active','second',''),('c','c','__all_projects__','chat','second','member');
 INSERT INTO executions(id,task_id,status,reasoning_content) VALUES ('ea','a','completed','A'),('eb','b','completed','B'),('ec','c','completed','C')`)
	require.NoError(t, err)
	ctx := t.Context()
	member := models.WithPrincipal(ctx, models.Principal{UserID: "member", OrgID: "second"})
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	org := persistence.WithMaintenanceOrg(ctx, "second")
	server := persistence.WithServerMaintenance(ctx)
	read := func(c context.Context, want map[string]string) {
		t.Helper()
		got, err := repo.ReasoningContentByIDs(c, []string{"ea", "eb", "ec", "unknown"})
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
	deny := func(c context.Context, id string) {
		t.Helper()
		require.ErrorIs(t, repo.ReplaceReasoningReplay(c, id, "denied", nil), persistence.ErrProjectDenied)
	}
	read(ctx, map[string]string{})
	deny(ctx, "eb")
	read(member, map[string]string{"eb": "B", "ec": "C"})
	deny(member, "eb")
	read(owner, map[string]string{"eb": "B"})
	deny(owner, "ea")
	deny(owner, "ec")
	read(org, map[string]string{"eb": "B", "ec": "C"})
	deny(org, "ea")
	require.NoError(t, repo.ReplaceReasoningReplay(member, "ec", "personal", nil))
	_, err = db.Exec(`UPDATE project_members SET role='editor' WHERE user_id='member'`)
	require.NoError(t, err)
	replay := []models.ExecutionReplayMessage{{TranscriptJSON: `[{"role":"assistant","content":"saved"}]`}}
	require.NoError(t, repo.ReplaceReasoningReplay(member, "eb", "edited", replay))
	_, err = db.Exec(`DELETE FROM project_members WHERE user_id='member'`)
	require.NoError(t, err)
	read(member, map[string]string{"ec": "personal"})
	deny(member, "eb")
	_, err = db.Exec(`UPDATE users SET disabled=1 WHERE id='member'`)
	require.NoError(t, err)
	read(member, map[string]string{})
	deny(member, "ec")
	read(server, map[string]string{"ea": "A", "eb": "edited", "ec": "personal"})
	for _, denied := range []context.Context{ctx, member, persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID)} {
		for _, readReplay := range []func(context.Context, []string) (map[string][]models.ExecutionReplayMessage, error){repo.ReplayRowsByExecutionIDs, repo.ReplayMessagesByExecutionIDs, repo.ReplayContinuationRowsByExecutionIDs} {
			hidden, err := readReplay(denied, []string{"eb"})
			require.NoError(t, err)
			require.Empty(t, hidden)
		}
	}
	rows, err := repo.ReplayRowsByExecutionIDs(owner, []string{"eb"})
	require.NoError(t, err)
	require.Len(t, rows["eb"], 1)
	require.JSONEq(t, replay[0].TranscriptJSON, rows["eb"][0].FullTranscriptJSON())
}
