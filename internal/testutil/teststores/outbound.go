package teststores

import (
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

// PermitOutbound creates an assigned connection and returns the destinations
// discovered from its verified outbound access list, in the requested order.
func PermitOutbound(t *testing.T, env *Env, project, provider, kind string, addresses ...string) []models.ChannelTarget {
	t.Helper()
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	db := env.ChannelConnections
	var id string
	if provider == "email" {
		id = AssignMailbox(t, db, project)
	} else {
		id = persistence.NewID()
		c := channel.Connection{ID: id, Provider: provider, Scope: "fixture", Account: "42" + kind, OwnerKind: "organization", OwnerID: models.DefaultOrgID, CredentialRef: "fixture", Enabled: true}
		require.NoError(t, db.Save(ctx, c, 0))
		require.NoError(t, db.Assign(ctx, project, id, true, false, 0))
	}
	o, err := db.Resolve(ctx, project, provider, id)
	require.NoError(t, err)
	field := "outbound." + kind
	members := make([]channel.Member, len(addresses))
	for i, address := range addresses {
		members[i] = channel.Member{ID: address}
		if provider != "email" {
			require.NoError(t, db.RecordMember(ctx, o, field, members[i], false))
		}
	}
	view, err := db.Permissions(ctx, project, []channel.Changes{{Provider: provider}}, false)
	require.NoError(t, err)
	edits := []channel.Edit{{IDs: []string{id}, Field: "actions.send", Op: "mode", Mode: "allow"}, {IDs: []string{id}, Field: field, Op: "add", Members: members}}
	if kind == "user" {
		edits = append(edits, channel.Edit{IDs: []string{id}, Field: "actions.dm", Op: "mode", Mode: "allow"})
	}
	_, err = db.Permissions(ctx, project, []channel.Changes{{Provider: provider, Version: view[0].Version, Edits: edits}}, true)
	require.NoError(t, err)
	list, err := env.ChannelTargets.ListByProject(ctx, project)
	require.NoError(t, err)
	byID := map[string]models.ChannelTarget{}
	for _, dest := range list {
		if dest.ConnectionID == id {
			key := dest.TargetID
			if dest.ThreadID != "" {
				key += ":" + dest.ThreadID
			}
			byID[key] = dest
		}
	}
	out := make([]models.ChannelTarget, len(addresses))
	for i, address := range addresses {
		require.Contains(t, byID, address)
		out[i] = byID[address]
	}
	return out
}
