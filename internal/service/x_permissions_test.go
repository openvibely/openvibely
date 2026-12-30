package service

import (
	"net/http"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestXPermissionSenderLifecycle(t *testing.T) {
	env := teststores.New(t)
	_, base, _, auth, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, api, g, token := setupXGrant(t, env, base, p.ID, time.Hour)
	r := x.router
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	second := g
	second.C.ID, second.C.Account, second.C.Revision = "second", "22", 0
	second.Token = x.seal(grantLabel(second.C), token)
	require.NoError(t, x.db.XCommit(ctx, p.ID, second, false, false))
	const field = "inbound.sender"
	read := func() channel.Snapshot {
		t.Helper()
		rows, err := r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "x"}}, false)
		require.NoError(t, err)
		return rows[0]
	}
	apply := func(s channel.Snapshot, save bool, es ...channel.Edit) error {
		t.Helper()
		_, err := r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "x", Version: s.Version, Edits: es}}, save)
		return err
	}
	check := func(user string, firstOn, secondOn bool) {
		t.Helper()
		v, err := auth.ResolveApplicationUser(ctx, p.ID, "77")
		if user == "" {
			require.ErrorIs(t, err, persistence.ErrProjectDenied)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, user, v)
		for id, expected := range map[string]bool{g.C.ID: firstOn, second.C.ID: secondOn} {
			active, err := x.db.XListening(ctx, id)
			require.NoError(t, err)
			require.Equal(t, expected, active, id)
		}
	}
	lookup := XManage{Operation: "lookup_member", Connection: g.C.ID, Revision: g.C.Revision, Field: field, Handle: "@jimbob"}
	out, err := x.Manage(ctx, p.ID, lookup)
	require.NoError(t, err)
	require.Equal(t, channel.Member{ID: "77"}, out)
	initial := read()
	require.True(t, initial.RequireRunAs)
	ids := []string{""}
	add := channel.Edit{IDs: ids, Field: field, Op: "add", Members: []channel.Member{{ID: "77", RunAs: models.BootstrapUserID}}}
	receive := channel.Edit{IDs: ids, Field: "inbound.account", Op: "mode", Mode: "all"}
	allow := channel.Edit{IDs: ids, Field: field, Op: "mode", Mode: "all"}
	require.ErrorIs(t, apply(initial, true, channel.Edit{IDs: ids, Field: field, Op: "add", Members: []channel.Member{{ID: "77"}}}), channel.ErrInvalidPolicy)
	require.ErrorIs(t, apply(initial, true, channel.Edit{IDs: []string{g.C.ID}, Field: "inbound.account", Op: "add", Members: []channel.Member{{ID: "22"}}}), channel.ErrInvalidPolicy)
	require.NoError(t, apply(initial, false, receive, allow, add))
	check("", false, false)
	require.Equal(t, initial.Version, read().Version)
	api.Hook = func(req *http.Request) (int, string) { return 200, `{"data":{"id":"99","username":"unexpected"}}` }
	require.Error(t, apply(initial, true, receive, allow, add))
	check("", false, false)
	require.Equal(t, initial.Version, read().Version)
	api.Hook = nil
	require.NoError(t, apply(initial, true, receive, allow, add))
	check(models.BootstrapUserID, true, true)
	require.ErrorIs(t, apply(initial, true, allow), channel.ErrConflict)
	out, err = x.Manage(ctx, p.ID, lookup)
	require.NoError(t, err)
	require.Equal(t, add.Members[0], out)
	now := time.Now().Unix()
	require.NoError(t, env.Organizations.CreateInvitation(ctx, models.BootstrapUserID, "invite", "invite-token", "admin", now+600))
	_, err = env.Organizations.AcceptInvitation(ctx, "invite-token", now, models.Account{UserID: "sarah", Username: "sarah", PasswordHash: "fixture"}, "", "")
	require.NoError(t, err)
	rebind := channel.Edit{IDs: []string{g.C.ID}, Field: field, Op: "replace", Members: []channel.Member{{ID: "77", RunAs: "sarah"}}}
	require.ErrorIs(t, apply(read(), true, rebind), channel.ErrInvalidPolicy)
	check(models.BootstrapUserID, true, true)
	rebind.IDs = append(rebind.IDs, second.C.ID)
	rebind.Confirm = true
	require.NoError(t, apply(read(), true, rebind))
	check("sarah", true, true)
	remove := channel.Edit{IDs: []string{g.C.ID}, Field: field, Op: "remove", Members: []channel.Member{{ID: "77"}}}
	require.NoError(t, apply(read(), true, remove))
	check("sarah", false, true)
	remove.IDs = []string{second.C.ID}
	require.NoError(t, apply(read(), true, remove))
	check("", false, false)
}

func TestXPermissionSenderLoginDisabled(t *testing.T) {
	env := teststores.New(t)
	_, base, _, auth, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, _, g, _ := setupXGrant(t, env, base, p.ID, time.Hour)
	x.router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), true)
	x.router.OpenNative(nil, nil, "")
	changes := []channel.Changes{{Provider: "x"}}
	rows, err := x.router.Permissions(ctx, p.ID, changes, false)
	require.NoError(t, err)
	require.False(t, rows[0].RequireRunAs)
	changes[0].Version = rows[0].Version
	changes[0].Edits = []channel.Edit{{IDs: []string{g.C.ID}, Field: "inbound.sender", Op: "add", Members: []channel.Member{{ID: "77"}}}}
	_, err = x.router.Permissions(ctx, p.ID, changes, true)
	require.NoError(t, err)
	user, err := auth.ResolveApplicationUser(ctx, p.ID, "77")
	require.NoError(t, err)
	require.Equal(t, models.BootstrapUserID, user)
}

func TestXPermissionsExistingAllowAllSender(t *testing.T) {
	env := teststores.New(t)
	_, base, _, auth, p, _ := setupXServiceTestWithStores(t, env)
	ctx, x, _, g, _ := setupXGrant(t, env, base, p.ID, time.Hour)
	x.router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: p.ID, XUserID: "77", Username: "jimbob", ApplicationUserID: models.BootstrapUserID}))
	_, err := x.Manage(ctx, p.ID, XManage{Operation: "verify", Connection: g.C.ID, Revision: g.C.Revision, Field: "inbound.sender", Handle: "@jimbob"})
	require.NoError(t, err)
	changes := []channel.Changes{{Provider: "x"}}
	rows, err := x.router.Permissions(ctx, p.ID, changes, false)
	require.NoError(t, err)
	changes[0].Version = rows[0].Version
	for _, key := range []string{"inbound.account", "inbound.sender"} {
		changes[0].Edits = append(changes[0].Edits, channel.Edit{IDs: []string{g.C.ID}, Field: key, Op: "mode", Mode: "all"})
	}
	rows, err = x.router.Permissions(ctx, p.ID, changes, true)
	require.NoError(t, err)
	require.Equal(t, []channel.Member{{ID: "77", RunAs: models.BootstrapUserID}}, rows[0].Accounts[0].Values["inbound.sender"].Members)
	require.Empty(t, rows[0].Defaults["inbound.sender"].Members)
	changes[0].Version = rows[0].Version
	changes[0].Edits = []channel.Edit{{IDs: []string{g.C.ID}, Field: "inbound.sender", Op: "remove", Members: []channel.Member{{ID: "77"}}}}
	rows, err = x.router.Permissions(ctx, p.ID, changes, false)
	require.NoError(t, err)
	require.Equal(t, 1, rows[0].ChangedAccounts)
	listening, err := x.db.XListening(ctx, g.C.ID)
	require.NoError(t, err)
	require.True(t, listening)
	_, err = x.router.Permissions(ctx, p.ID, changes, true)
	require.NoError(t, err)
	listening, err = x.db.XListening(ctx, g.C.ID)
	require.NoError(t, err)
	require.False(t, listening)
}
