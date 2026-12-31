package service

import (
	"context"
	"maps"
	"slices"

	"github.com/openvibely/openvibely/internal/channel"
)

// Load candidates once per provider, including lists restored through Defaults.
// Changing Run as or moving an ID between lists does not refresh its identity.
func (r *ChannelMessageRouter) knownMembers(ctx context.Context, project string, s channel.Snapshot, edits []channel.Edit) (map[channel.IdentityKey]bool, error) {
	ids := map[string]bool{}
	for _, e := range edits {
		for _, m := range e.Members {
			if channel.UserIdentityField(s.Provider, e.Field, m.ID) {
				ids[m.ID] = true
			}
		}
		if e.Op == "defaults" || e.Op == "reset_list" {
			for _, m := range s.Defaults[e.Field].Members {
				if channel.UserIdentityField(s.Provider, e.Field, m.ID) {
					ids[m.ID] = true
				}
			}
		}
		if s.Provider == "x" && (e.Field == "inbound.account" || e.Field == "inbound.sender") {
			for _, m := range s.Defaults["inbound.sender"].Members {
				ids[m.ID] = true
			}
		}
	}
	known, err := r.connections.KnownChannelIdentities(ctx, project, s.Provider, slices.Collect(maps.Keys(ids)))
	if err != nil {
		return nil, err
	}
	for _, e := range edits {
		for _, id := range e.RefreshIDs {
			for _, a := range s.Accounts {
				delete(known, channel.ExternalIdentity(s.Provider, a.Scope, id))
			}
		}
	}
	return known, nil
}
