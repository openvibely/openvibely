package sqlite

import (
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestServerAdminUpgrade(t *testing.T) {
	for _, change := range []string{"", `DELETE FROM org_memberships WHERE user_id='local-owner'`, `UPDATE users SET disabled=1 WHERE id='local-owner'`, `UPDATE users SET password_hash='' WHERE id='local-owner'`} {
		t.Run(change, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			r := NewOrganizationRepo(db)
			ctx := t.Context()
			_, err := db.Exec(`UPDATE users SET password_hash='old'; INSERT INTO users(id,username,password_hash) VALUES('second','bob','hash'); INSERT INTO org_memberships VALUES('default','second','owner');` + change)
			require.NoError(t, err)
			require.NoError(t, r.InitializeServerAdmin(ctx, false))
			first, err := r.UserByUsername(ctx, "local")
			require.NoError(t, err)
			require.Equal(t, change == "", first.IsServerAdmin)
			second, err := r.UserByID(ctx, "second")
			require.NoError(t, err)
			require.Equal(t, change != "", second.IsServerAdmin)
			if change == "" {
				require.NoError(t, r.SetServerAdmin(ctx, first.UserID, second.UserID, true))
				require.NoError(t, r.SetServerAdmin(ctx, first.UserID, first.UserID, false))
				require.NoError(t, r.InitializeServerAdmin(ctx, false))
				firstMember, err := r.UserByID(ctx, first.UserID)
				require.NoError(t, err)
				require.False(t, firstMember.IsServerAdmin)
				require.Equal(t, "owner", firstMember.Role)
				require.ErrorIs(t, r.SetServerAdmin(ctx, first.UserID, first.UserID, true), persistence.ErrOrgDenied)
			}
		})
	}
}

func TestLastUsableServerAdmin(t *testing.T) {
	db := testutil.NewTestDB(t)
	r := NewOrganizationRepo(db)
	ctx := t.Context()
	_, err := db.Exec(`UPDATE users SET password_hash='old';
 INSERT INTO users(id,username,password_hash,disabled,is_server_admin) VALUES('second','bob','hash',0,0),('disabled','disabled','hash',1,1),('removed','removed','hash',0,1),('empty','empty','',0,1);
 INSERT INTO org_memberships VALUES('default','second','member'),('default','disabled','member'),('default','empty','member')`)
	require.NoError(t, err)
	require.NoError(t, r.InitializeServerAdmin(ctx, false))
	const owner = models.BootstrapUserID
	for _, id := range []string{"disabled", "removed", "empty", "missing"} {
		require.ErrorIs(t, r.SetServerAdmin(ctx, owner, id, true), persistence.ErrNotFound)
	}
	require.ErrorIs(t, r.SetServerAdmin(ctx, owner, owner, false), persistence.ErrLastServerAdmin)
	require.NoError(t, r.SetServerAdmin(ctx, owner, "second", true))
	require.NoError(t, r.SetServerAdmin(ctx, owner, owner, false))
	require.ErrorIs(t, r.ChangeMember(ctx, owner, "second", "", true), persistence.ErrLastServerAdmin)
	require.ErrorIs(t, r.SetServerAdmin(ctx, "second", "second", false), persistence.ErrLastServerAdmin)
}
