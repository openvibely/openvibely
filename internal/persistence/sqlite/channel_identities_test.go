package sqlite

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestChannelIdentityIsolation(t *testing.T) {
	db := testutil.NewTestDB(t)
	store := NewChannelStore(db)
	_, err := db.Exec(`INSERT INTO organizations VALUES('second','Second');
 INSERT INTO org_memberships VALUES('second','local-owner','owner');
 INSERT INTO projects(id,name) VALUES('p2','Second');
 UPDATE project_organizations SET org_id='second' WHERE project_id='p2'`)
	require.NoError(t, err)
	setup := func(org, project string) context.Context {
		t.Helper()
		ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: org})
		for provider, scope := range map[string]string{"slack": "T1", "github": "github.com", "telegram": "telegram", "discord": "discord", "x": "app"} {
			id := org + provider
			c := channel.Connection{ID: id, Provider: provider, Account: id, Scope: scope, OwnerKind: "organization", OwnerID: org, Enabled: true, CredentialRef: "fixture"}
			require.NoError(t, store.Save(ctx, c, 0))
			require.NoError(t, store.Assign(ctx, project, id, true, false, 0))
		}
		return ctx
	}
	ctx := setup("default", "default")
	second := setup("second", "p2")
	save := func(key channel.IdentityKey, username string) {
		t.Helper()
		profiles := map[channel.IdentityKey]channel.IdentityProfile{key: {Username: username, DisplayName: "Test User"}}
		require.NoError(t, saveChannelIdentities(channel.WithVerifiedIdentities(ctx, profiles), db, key.Provider, models.BootstrapUserID))
	}
	get := func(ctx context.Context, project, provider string) map[channel.IdentityKey]bool {
		t.Helper()
		known, err := store.KnownChannelIdentities(ctx, project, provider, []string{"123", "U123"})
		require.NoError(t, err)
		return known
	}
	for _, key := range []channel.IdentityKey{{Provider: "slack", Scope: "T2", ID: "U123"}, {Provider: "github", Scope: "github.example.org", ID: "123"}} {
		save(key, "user")
		require.Empty(t, get(ctx, "default", key.Provider))
	}
	for _, key := range []channel.IdentityKey{{Provider: "telegram", ID: "123"}, {Provider: "discord", ID: "123"}, {Provider: "x", ID: "123"}, {Provider: "slack", Scope: "T1", ID: "U123"}, {Provider: "github", Scope: "github.com", ID: "123"}} {
		require.Empty(t, get(ctx, "default", key.Provider))
		save(key, "user")
		save(key, "newname")
		require.Equal(t, map[channel.IdentityKey]bool{key: true}, get(ctx, "default", key.Provider))
		require.Empty(t, get(second, "p2", key.Provider))
	}
	var total int
	require.NoError(t, db.QueryRow(`SELECT count(*) FROM channel_identities WHERE org_id='default' AND username='newname' AND display_name='Test User' AND verified_by=? AND verified_at IS NOT NULL`, models.BootstrapUserID).Scan(&total))
	require.Equal(t, 5, total)
}
