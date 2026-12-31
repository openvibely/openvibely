package sqlite

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestOrganizationAlertMembershipAndLifecycle(t *testing.T) {
	db := testutil.NewTestDB(t)
	repo := NewAlertRepo(db)
	p := createTestProject(t, NewProjectRepo(db))
	exec := func(q string, args ...any) { t.Helper(); _, err := db.Exec(q, args...); require.NoError(t, err) }
	exec(`INSERT INTO users(id,username) VALUES('admin','admin'),('owner','owner'),('viewer','viewer'),('maintainer','maintainer'),('editor','editor'),('other','other');
 INSERT INTO organizations VALUES ('another','Another');
 INSERT INTO org_memberships VALUES ('another','admin','owner'),('default','admin','admin'),('default','owner','member'),('default','viewer','member'),('default','editor','member'),('default','maintainer','member'),('default','other','member');
 INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled) VALUES('support','telegram','organization','default','tg','12','Support','channel_bots',1);
 INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES('default','support','telegram')`)
	exec(`UPDATE project_organizations SET owner_user_id='owner' WHERE project_id=?`, p.ID)
	exec(`INSERT INTO project_members(project_id,user_id,role) VALUES(?,'editor','editor'),(?,'viewer','viewer'),(?,'maintainer','maintainer')`, p.ID, p.ID, p.ID)
	actor := func(id string) context.Context {
		return models.WithPrincipal(t.Context(), models.Principal{UserID: id, OrgID: "default"})
	}
	admin, viewer := actor("admin"), actor("viewer")
	c := channel.Connection{ID: "support", OwnerID: "default", Provider: "telegram", Revision: 1}
	set := func(failed, want bool) {
		t.Helper()
		changed, err := repo.SetConnectionAlert(persistence.WithServerMaintenance(t.Context()), c, "channel_auth", "Telegram failure", "Check credentials", failed)
		require.NoError(t, err)
		require.Equal(t, want, changed)
	}
	list := func(ctx context.Context, project string, n int) []models.AlertSummary {
		t.Helper()
		rows, err := repo.ListSummariesByProject(ctx, project, 10)
		require.NoError(t, err)
		require.Len(t, rows, n)
		return rows
	}
	count := func(ctx context.Context, project string, n int) {
		t.Helper()
		got, err := repo.CountUnread(ctx, project)
		require.NoError(t, err)
		require.Equal(t, n, got)
	}
	all := models.AllProjectsID
	set(true, true)
	set(true, false)
	a := list(admin, all, 1)[0]
	require.Equal(t, models.AlertScopeOrganization, a.Scope)
	require.Empty(t, a.ProjectID)
	list(actor(models.BootstrapUserID), p.ID, 1)
	list(viewer, all, 0)
	foreign := models.WithPrincipal(t.Context(), models.Principal{UserID: "admin", OrgID: "another", Role: "owner"})
	list(foreign, all, 0)
	count(foreign, all, 0)
	exec(`INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES(?,'support','telegram')`, p.ID)
	for _, user := range []string{"owner", "viewer", "editor", "maintainer", "admin", models.BootstrapUserID} {
		ctx := actor(user)
		require.Equal(t, a.ID, list(ctx, all, 1)[0].ID)
		count(ctx, all, 1)
		count(ctx, p.ID, 1)
		row, err := repo.GetByIDForProject(ctx, p.ID, a.ID)
		require.NoError(t, err)
		require.Equal(t, a.ID, row.ID)
	}
	list(actor("other"), all, 0)
	require.NoError(t, repo.MarkRead(viewer, all, a.ID))
	count(viewer, p.ID, 0)
	count(admin, all, 1)
	require.NoError(t, repo.MarkAllRead(admin, p.ID))
	count(admin, all, 0)
	require.NoError(t, repo.DeleteAll(admin, p.ID))
	list(admin, all, 1)
	_, err := repo.GetByIDForProject(foreign, all, a.ID)
	require.ErrorIs(t, err, persistence.ErrAlertNotFound)
	exec(`UPDATE channel_assignments SET active=0 WHERE connection_id='support'`)
	list(viewer, p.ID, 0)
	count(actor("editor"), all, 0)
	require.Equal(t, a.ID, list(admin, all, 1)[0].ID)
	require.ErrorIs(t, repo.MarkRead(viewer, all, a.ID), persistence.ErrAlertNotFound)
	exec(`UPDATE channel_assignments SET active=1 WHERE project_id=?`, p.ID)
	require.True(t, list(viewer, p.ID, 1)[0].IsRead)
	exec(`DELETE FROM project_members WHERE user_id='viewer'`)
	list(viewer, all, 0)
	exec(`UPDATE channel_connections SET revision=2 WHERE id='support'`)
	set(false, false)
	list(admin, all, 1)
	c.Revision++
	set(false, true)
	list(admin, all, 0)
	set(true, true)
	count(admin, all, 1)
	require.NotEqual(t, a.ID, list(admin, all, 1)[0].ID)
	exec(`UPDATE channel_connections SET credential_ref='native:deleted',enabled=0 WHERE id='support'`)
	list(admin, all, 0)
	set(true, false)
}
