package sqlite

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestOrganizationAuthOffStartup(t *testing.T) {
	for _, tc := range []struct {
		name, change string
		allowed      bool
	}{
		{"local owner only", `INSERT INTO org_memberships VALUES('second','local-owner','owner')`, true},
		{"additional member", `INSERT INTO org_memberships VALUES('second','local-owner','owner'),('second','bob','member')`, false},
		{"different owner", `INSERT INTO org_memberships VALUES('second','bob','owner')`, false},
		{"missing owner", `INSERT INTO org_memberships VALUES('second','local-owner','member')`, false},
		{"empty organization", "", false},
		{"disabled owner", `INSERT INTO org_memberships VALUES('second','local-owner','owner'); UPDATE users SET disabled=1 WHERE id='local-owner'`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := testutil.NewTestDB(t)
			_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('bob','bob'); ` + tc.change)
			require.NoError(t, err)
			s := service.NewOrganizationService(NewOrganizationRepo(db), "secret")
			err = s.Bootstrap(t.Context(), "", "", false)
			if tc.allowed {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, "authentication cannot be disabled")
			}
			require.NoError(t, s.BootstrapAccounts(t.Context(), "", "", true))
		})
	}
}

func TestOrganizationMembershipScope(t *testing.T) {
	db := testutil.NewTestDB(t)
	r := NewOrganizationRepo(db)
	s := service.NewOrganizationService(r, "secret")
	ctx := t.Context()
	const alice = models.BootstrapUserID
	require.NoError(t, s.Bootstrap(ctx, "alice", "alice-password", true))
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username) VALUES('bob','bob');
 INSERT INTO org_memberships VALUES('second','bob','owner')`)
	require.NoError(t, err)
	bob := models.WithPrincipal(ctx, models.Principal{UserID: "bob", OrgID: "second"})
	other := models.WithPrincipal(ctx, models.Principal{UserID: alice, OrgID: "second", Role: "owner", IsServerAdmin: true})
	_, err = r.Members(other)
	require.ErrorIs(t, err, persistence.ErrOrgDenied)
	_, err = r.Organization(other)
	require.ErrorIs(t, err, persistence.ErrOrgDenied)
	require.ErrorIs(t, r.CreateSession(other, "invalid", alice, time.Now().Add(time.Hour).Unix(), nil), persistence.ErrOrgDenied)
	require.ErrorIs(t, r.ChangeMember(bob, "bob", "bob", "member", false), persistence.ErrLastOwner)
	require.NoError(t, r.RenameOrganization(bob, "bob", "Renamed"))
	org, err := r.Organization(ctx)
	require.NoError(t, err)
	require.NotEqual(t, "Renamed", org.Name)
	invite, err := s.Invite(bob, "bob", "member")
	require.NoError(t, err)
	invites, err := r.Invitations(bob)
	require.NoError(t, err)
	require.Len(t, invites, 1)
	require.ErrorIs(t, r.RevokeInvitation(ctx, alice, invites[0].ID), persistence.ErrNotFound)
	primaryWatch, secondWatch := s.WatchJoins(org.ID), s.WatchJoins("second")
	defer primaryWatch.Close()
	defer secondWatch.Close()
	primary, err := s.Login(ctx, "alice", "alice-password", time.Hour)
	require.NoError(t, err)
	joined, err := s.Accept(ctx, invite, "alice", "alice-password", "")
	require.NoError(t, err)
	require.Empty(t, primaryWatch.Drain())
	require.Len(t, secondWatch.Drain(), 1)
	require.ErrorIs(t, r.RevokeInvitation(bob, "bob", invites[0].ID), persistence.ErrInvitationAccepted)
	invites, err = r.Invitations(bob)
	require.NoError(t, err)
	require.True(t, invites[0].Used)
	require.False(t, invites[0].Revoked)
	require.Equal(t, alice, joined.UserID)
	require.Equal(t, "second", joined.OrgID)
	require.Equal(t, "member", joined.Role)
	require.True(t, joined.IsServerAdmin)
	require.ErrorIs(t, r.RenameOrganization(other, alice, "forged"), persistence.ErrOrgDenied)
	require.ErrorIs(t, r.RenameOrganization(other, "bob", "forged"), persistence.ErrOrgDenied)
	_, err = r.Invitations(other)
	require.ErrorIs(t, err, persistence.ErrOrgDenied)
	require.ErrorIs(t, r.ChangeMember(other, alice, "bob", "member", false), persistence.ErrOrgDenied)
	require.ErrorIs(t, r.ChangeMember(ctx, alice, "bob", "member", false), persistence.ErrNotFound)
	require.ErrorIs(t, requireCredentialActor(other, db), persistence.ErrProjectDenied)
	members, err := r.Members(other)
	require.NoError(t, err)
	require.Len(t, members, 2)
	secondary, err := s.Login(ctx, "alice", "alice-password", time.Hour)
	require.NoError(t, err)
	require.NoError(t, r.ChangeMember(bob, "bob", alice, "admin", false))
	current, err := s.Session(ctx, secondary)
	require.NoError(t, err)
	require.Equal(t, "admin", current.Role)
	require.Equal(t, "second", current.OrgID)
	current, err = s.Session(other, primary)
	require.NoError(t, err)
	require.Equal(t, "owner", current.Role)
	require.Equal(t, models.DefaultOrgID, current.OrgID)
	require.NoError(t, r.CreateInvitation(ctx, alice, "one", "hash-one", "member", time.Now().Unix()+60))
	require.NoError(t, r.CreateInvitation(other, alice, "two", "hash-two", "member", time.Now().Unix()+60))
	_, err = db.Exec(`INSERT INTO projects(id,name) VALUES('p2','Second');
 UPDATE project_organizations SET org_id='second',owner_user_id='bob' WHERE project_id='p2';
 INSERT INTO project_members VALUES('default','local-owner','editor'),('p2','local-owner','editor')`)
	require.NoError(t, err)
	role, err := NewProjectAccessRepo(db).Role(ctx, alice, "p2")
	require.NoError(t, err)
	require.Empty(t, role)
	require.NoError(t, r.ChangeMember(bob, "bob", alice, "", true))
	_, err = r.Members(other)
	require.ErrorIs(t, err, persistence.ErrOrgDenied)
	// Both tabs share one token. Only the removed membership stops working.
	for _, scope := range []context.Context{ctx, persistence.WithTabOrganization(ctx, models.DefaultOrgID)} {
		current, err = s.Session(scope, secondary)
		require.NoError(t, err)
		require.NotNil(t, current)
		require.Equal(t, models.DefaultOrgID, current.OrgID)
		require.Equal(t, "owner", current.Role)
	}
	current, err = s.Session(persistence.WithTabOrganization(ctx, "second"), secondary)
	require.NoError(t, err)
	require.Nil(t, current)
	var project string
	require.NoError(t, db.QueryRow(`SELECT group_concat(project_id) FROM project_members WHERE user_id=?`, alice).Scan(&project))
	require.Equal(t, "default", project)
	for _, tc := range []struct {
		id      string
		revoked bool
	}{{"one", false}, {"two", true}} {
		var revoked bool
		require.NoError(t, db.QueryRow(`SELECT revoked FROM org_invitations WHERE id=?`, tc.id).Scan(&revoked))
		require.Equal(t, tc.revoked, revoked)
	}
	invite, err = s.Invite(bob, "bob", "member")
	require.NoError(t, err)
	// A request authenticated before removal cannot rejoin with the old session
	// or substitute the same account's still-valid default session.
	for _, token := range []string{secondary, primary} {
		_, err = s.Accept(other, invite, "", "", token)
		require.ErrorIs(t, err, persistence.ErrOrgDenied)
	}
	removed, err := r.UserByID(other, alice)
	require.NoError(t, err)
	require.Nil(t, removed)
	joined, err = s.Accept(other, invite, "alice", "alice-password", "")
	require.NoError(t, err)
	current, err = s.Session(ctx, secondary)
	require.NoError(t, err)
	require.NotNil(t, current)
	require.Equal(t, models.DefaultOrgID, current.OrgID, "rejoining must not move the existing session")
	current, err = s.Session(ctx, primary)
	require.NoError(t, err)
	require.True(t, current.IsServerAdmin)
	secondary, err = s.Login(other, "alice", "alice-password", time.Hour)
	require.NoError(t, err)
	defaultWatch := s.WatchMembership(alice, models.DefaultOrgID)
	defer defaultWatch.Close()
	otherWatch := s.WatchMembership(alice, "second")
	defer otherWatch.Close()
	another, err := s.Login(other, "alice", "alice-password", time.Hour)
	require.NoError(t, err)
	require.NoError(t, s.Logout(ctx, another))
	// The same login can have live tabs in both organizations.
	require.Len(t, defaultWatch.Drain(), 1)
	require.Len(t, otherWatch.Drain(), 1)
	require.NoError(t, s.ChangePassword(other, joined.Principal, "localhost", secondary, "alice-password", "alice-updated-password"))
	require.Len(t, defaultWatch.Drain(), 1)
	require.Len(t, otherWatch.Drain(), 1)
	current, err = s.Session(ctx, primary)
	require.NoError(t, err)
	require.Nil(t, current)
	current, err = s.Session(ctx, secondary)
	require.NoError(t, err)
	require.Equal(t, "member", current.Role)
}

func TestOrganizationDemotionAndServerAdminUsability(t *testing.T) {
	db := testutil.NewTestDB(t)
	r := NewOrganizationRepo(db)
	ctx := t.Context()
	const alice = models.BootstrapUserID
	_, err := db.Exec(`UPDATE users SET password_hash='hash',is_server_admin=1 WHERE id='local-owner';
 INSERT INTO organizations VALUES('second','Second');
 INSERT INTO users(id,username,password_hash,is_server_admin) VALUES('bob','bob','hash',0),('carol','carol','hash',1);
 INSERT INTO org_memberships VALUES('default','bob','owner'),('second','bob','owner'),('second','local-owner','owner'),('second','carol','member')`)
	require.NoError(t, err)
	other := models.WithPrincipal(ctx, models.Principal{UserID: alice, OrgID: "second", Role: "owner"})
	bob := models.WithPrincipal(ctx, models.Principal{UserID: "bob", OrgID: "second", Role: "owner"})
	// Carol can sign in through her secondary membership.
	require.NoError(t, r.SetServerAdmin(ctx, alice, alice, false))
	carol := models.WithPrincipal(ctx, models.Principal{UserID: "carol", OrgID: "second"})
	require.ErrorIs(t, r.SetServerAdmin(carol, "carol", "carol", false), persistence.ErrLastServerAdmin)
	require.NoError(t, r.SetServerAdmin(carol, "carol", alice, true))
	require.ErrorIs(t, r.SetServerAdmin(bob, "bob", "bob", true), persistence.ErrOrgDenied)
	require.ErrorIs(t, r.SetServerAdmin(bob, alice, "bob", true), persistence.ErrOrgDenied)
	now := time.Now().Unix()
	require.NoError(t, r.CreateInvitation(ctx, alice, "a", "primary", "admin", now+60))
	require.NoError(t, r.CreateInvitation(other, alice, "b", "secondary", "admin", now+60))
	require.NoError(t, r.ChangeMember(bob, "bob", alice, "admin", false))
	require.ErrorIs(t, r.CreateInvitation(other, alice, "c", "forged", "admin", now+60), persistence.ErrOrgDenied)
	require.NoError(t, r.ChangeMember(bob, "bob", alice, "owner", false))
	_, err = r.AcceptInvitation(other, "secondary", now, models.Account{}, alice, "")
	require.ErrorIs(t, err, persistence.ErrInvitationInvalid)
	_, err = r.AcceptInvitation(ctx, "primary", now, models.Account{}, "bob", "")
	require.ErrorIs(t, err, persistence.ErrOrgDenied)
	joined, err := r.AcceptInvitation(ctx, "primary", now, models.Account{PasswordHash: "hash"}, "bob", "")
	require.NoError(t, err)
	require.Equal(t, "owner", joined.Role, "an invitation cannot overwrite an existing role")
	require.NoError(t, r.ChangeMember(bob, "bob", alice, "", true))
	_, err = r.ServerAccounts(other, alice)
	require.ErrorIs(t, err, persistence.ErrOrgDenied)
	admins, err := r.ServerAccounts(ctx, alice)
	require.NoError(t, err)
	require.NotEmpty(t, admins)
}

func TestOrganizationInvitationReadUsesAuthorizationSnapshot(t *testing.T) {
	reader, writer, counter := testutil.NewFileBackedSplitStatementCountingTestDB(t)
	repo := NewOrganizationRepo(reader)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	// Commit a demotion and a new invitation after authorization, before listing.
	changed := false
	counter.SetObserver(func(_ context.Context, query string) {
		if !strings.Contains(query, "FROM org_invitations") {
			return
		}
		counter.SetObserver(nil)
		_, err := writer.Exec(`UPDATE org_memberships SET role='member' WHERE user_id='local-owner';
 INSERT INTO org_invitations(id,org_id,token_hash,role,created_by,expires_at) VALUES('later','default','hash','member','local-owner',12345)`)
		require.NoError(t, err)
		changed = true
	})
	invites, err := repo.Invitations(ctx)
	require.NoError(t, err)
	require.True(t, changed)
	require.Empty(t, invites)
	_, err = repo.Invitations(ctx)
	require.ErrorIs(t, err, persistence.ErrOrgDenied)
}

func TestOrganizationSettingsAtomicSave(t *testing.T) {
	r := NewOrganizationRepo(testutil.NewTestDB(t))
	s := service.NewOrganizationService(r, "secret")
	ctx := t.Context()
	const alice = models.BootstrapUserID
	require.NoError(t, s.Bootstrap(ctx, "alice", "alice-password", true))
	org, err := r.Organization(ctx)
	require.NoError(t, err)
	token, err := s.Invite(ctx, alice, "member")
	require.NoError(t, err)
	bob, err := s.Accept(ctx, token, "bob", "long-password-value", "")
	require.NoError(t, err)
	require.NoError(t, r.ChangeMember(ctx, alice, bob.UserID, "admin", false))
	save := func(actor, id, before, after string) error {
		return r.SaveOrganizationSettings(ctx, actor, org.ID, org.Name, "Updated", map[string]persistence.OrgRoleEdit{id: {Before: before, After: after}})
	}
	require.ErrorIs(t, save(alice, bob.UserID, "member", "owner"), persistence.ErrOrgConflict)
	require.ErrorIs(t, save(bob.UserID, bob.UserID, "admin", "owner"), persistence.ErrOrgDenied)
	require.ErrorIs(t, save(alice, alice, "owner", "member"), persistence.ErrLastOwner)
	require.ErrorIs(t, r.SaveOrganizationSettings(ctx, alice, "other", org.Name, "Updated", nil), persistence.ErrOrgDenied)
	unchanged, err := r.Organization(ctx)
	require.NoError(t, err)
	require.Equal(t, org.Name, unchanged.Name)
	require.NoError(t, r.SaveOrganizationSettings(ctx, alice, org.ID, org.Name, "Updated", map[string]persistence.OrgRoleEdit{
		alice: {Before: "owner", After: "admin"}, bob.UserID: {Before: "admin", After: "owner"},
	}))
	require.ErrorIs(t, save(alice, bob.UserID, "owner", "member"), persistence.ErrOrgDenied)
	results := make(chan error, 2)
	for _, name := range []string{"First", "Second"} {
		go func() { results <- r.SaveOrganizationSettings(ctx, bob.UserID, org.ID, "Updated", name, nil) }()
	}
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	require.NoError(t, first)
	require.ErrorIs(t, second, persistence.ErrOrgConflict)
}
