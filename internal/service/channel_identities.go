package service

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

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

// VerifyBotUser records only the organization identity. The editor may discard
// the draft. Project membership and Run as still require a permission save.
func (r *ChannelMessageRouter) VerifyBotUser(ctx context.Context, project string, lookup channel.BotUserLookup) error {
	if !r.ManagedBots() || !channel.IsBot(lookup.Provider) || len(lookup.Connections) == 0 || lookup.ID == "" || strings.TrimSpace(lookup.ID) != lookup.ID || !channel.UserIdentityField(lookup.Provider, lookup.Field, lookup.ID) {
		return channel.ErrInvalidPolicy
	}
	changes := []channel.Changes{{Provider: lookup.Provider, Version: lookup.Version}}
	rows, err := r.Permissions(ctx, project, changes, false)
	if err != nil {
		return err
	}
	s := rows[0]
	if s.Version != lookup.Version {
		return channel.ErrConflict
	}
	if !s.DirectMembers || !s.Fields[lookup.Field].List {
		return channel.ErrInvalidPolicy
	}
	allowed := map[string]int64{}
	for _, a := range s.Accounts {
		allowed[a.ID] = a.Revision
	}
	for _, id := range lookup.Connections {
		if _, ok := allowed[id]; !ok {
			return channel.ErrInvalidPolicy
		}
	}
	all, err := r.connections.Desired(ctx)
	if err != nil {
		return err
	}
	bots := map[string]channel.Connection{}
	for _, c := range all {
		if c.Enabled && c.Provider == lookup.Provider && c.CredentialRef == "channel_bots" && allowed[c.ID] == c.Revision {
			bots[c.ID] = c
		}
	}
	known := map[channel.IdentityKey]bool{}
	if !lookup.Refresh {
		known, err = r.connections.KnownChannelIdentities(ctx, project, lookup.Provider, []string{lookup.ID})
		if err != nil {
			return err
		}
	}
	profiles := map[channel.IdentityKey]channel.IdentityProfile{}
	ctx = channel.WithVerifiedIdentities(ctx, profiles)
	for _, id := range lookup.Connections {
		c, ok := bots[id]
		if !ok {
			return channel.ErrConflict
		}
		err := channel.VerifyBotMember(ctx, known, c, lookup.Field, lookup.ID, func(ctx context.Context, field, id string) error {
			return r.lookupBotMember(ctx, c, field, id)
		})
		if err != nil {
			return fmt.Errorf("%w. Check the user ID and the bot's access.", channel.ErrInvalidPolicy)
		}
	}
	if len(profiles) == 0 {
		return nil
	}
	// Recheck the actor, assignments and revisions after the provider call.
	_, err = r.connections.Permissions(ctx, project, changes, true)
	return err
}

func (r *ChannelMessageRouter) lookupBotMember(ctx context.Context, c channel.Connection, field, id string) error {
	// Prefer the running client so repeated additions do not reconnect the bot.
	origin := channel.Origin{Provider: c.Provider, ConnectionID: c.ID, Account: c.Account, Scope: c.Scope, Revision: c.Revision}
	used := false
	err := r.manager.WithBot(ctx, origin, func(ctx context.Context, rt channel.Runtime) error {
		bot, ok := rt.(*botRuntime)
		if !ok {
			return channel.ErrUnavailable
		}
		used = true
		return bot.ValidateMember(ctx, field, id)
	})
	if used {
		return err
	}
	settings, err := r.native.botConfig(ctx, c)
	if err != nil {
		return err
	}
	bot, err := r.native.verifiedBot(ctx, &c, settings)
	if err != nil {
		return err
	}
	defer bot.StopInstallation()
	return bot.ValidateMember(ctx, field, id)
}
