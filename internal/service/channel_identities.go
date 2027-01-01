package service

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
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

// Destinations belong to a single installation, not the organization directory.
// Add and list resets cache successful checks for the current draft. Stale or
// missing checks require provider validation again before granting access.
type destinationCheck struct {
	org, actor, project, provider, version, draft string
	proof                                         channel.BotProof
}

func validDestinationDraft(draft string) bool {
	return draft != "" && len(draft) <= 128
}

func draftDestination(ctx context.Context, project string, change channel.Changes, proof channel.BotProof) destinationCheck {
	p, _ := models.PrincipalFromContext(ctx)
	return destinationCheck{p.OrgID, p.UserID, project, change.Provider, change.Version, change.Draft, proof}
}

type checkedDestination struct {
	expires time.Time
	name    string
}

type destinationChecks struct {
	mu      sync.Mutex
	entries map[destinationCheck]checkedDestination
}

func (c *destinationChecks) valid(ctx context.Context, key destinationCheck) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if !time.Now().Before(entry.expires) {
		return false
	}
	if names := channel.DestinationNames(ctx); names != nil && entry.name != "" {
		names[key.proof] = entry.name
	}
	return true
}

func (c *destinationChecks) record(ctx context.Context, keys []destinationCheck, verified bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !verified {
		for _, key := range keys {
			delete(c.entries, key)
		}
		return
	}
	if c.entries == nil {
		c.entries = make(map[destinationCheck]checkedDestination)
	}
	const maxChecks = 10000
	now := time.Now()
	// Bound memory for abandoned drafts without starting a cleanup worker.
	if len(c.entries)+len(keys) > maxChecks {
		maps.DeleteFunc(c.entries, func(_ destinationCheck, entry checkedDestination) bool { return !now.Before(entry.expires) })
		for key := range c.entries {
			if len(c.entries)+len(keys) <= maxChecks {
				break
			}
			delete(c.entries, key)
		}
	}
	for _, key := range keys {
		c.entries[key] = checkedDestination{expires: now.Add(15 * time.Minute), name: channel.DestinationNames(ctx)[key.proof]}
	}
}

// VerifyBotMember verifies a single Add for the editor's selected installations.
func (r *ChannelMessageRouter) VerifyBotMember(ctx context.Context, project string, lookup channel.BotUserLookup) (string, error) {
	if !r.ManagedBots() || !channel.IsBot(lookup.Provider) || len(lookup.Connections) == 0 || lookup.ID == "" || strings.TrimSpace(lookup.ID) != lookup.ID {
		return "", channel.ErrInvalidPolicy
	}
	user := channel.UserIdentityField(lookup.Provider, lookup.Field, lookup.ID)
	if !user && !validDestinationDraft(lookup.Draft) {
		return "", channel.ErrInvalidPolicy
	}
	changes := []channel.Changes{{Provider: lookup.Provider, Version: lookup.Version, Draft: lookup.Draft}}
	rows, err := r.Permissions(ctx, project, changes, false)
	if err != nil {
		return "", err
	}
	s := rows[0]
	if s.Version != lookup.Version {
		return "", channel.ErrConflict
	}
	if !s.DirectMembers || !s.Fields[lookup.Field].List {
		return "", channel.ErrInvalidPolicy
	}
	allowed := map[string]int64{}
	for _, a := range s.Accounts {
		allowed[a.ID] = a.Revision
	}
	for _, id := range lookup.Connections {
		if _, ok := allowed[id]; !ok {
			return "", channel.ErrInvalidPolicy
		}
	}
	all, err := r.connections.Desired(ctx)
	if err != nil {
		return "", err
	}
	bots := map[string]channel.Connection{}
	for _, c := range all {
		if c.Enabled && c.Provider == lookup.Provider && c.CredentialRef == "channel_bots" && allowed[c.ID] == c.Revision {
			bots[c.ID] = c
		}
	}
	known := map[channel.IdentityKey]bool{}
	if user && !lookup.Refresh {
		known, err = r.connections.KnownChannelIdentities(ctx, project, lookup.Provider, []string{lookup.ID})
		if err != nil {
			return "", err
		}
	}
	var destinations []destinationCheck
	if !user {
		for _, id := range lookup.Connections {
			proof := channel.BotProof{Connection: id, Revision: allowed[id], Field: lookup.Field, ID: lookup.ID}
			destinations = append(destinations, draftDestination(ctx, project, changes[0], proof))
		}
		r.native.destinations.record(ctx, destinations, false)
	}
	profiles := map[channel.IdentityKey]channel.IdentityProfile{}
	ctx = channel.WithVerifiedIdentities(ctx, profiles)
	for _, id := range lookup.Connections {
		c, ok := bots[id]
		if !ok {
			return "", channel.ErrConflict
		}
		err := channel.VerifyBotMember(ctx, known, c, lookup.Field, lookup.ID, func(ctx context.Context, field, id string) error {
			return r.lookupBotMember(ctx, c, field, id)
		})
		if err != nil {
			if !user {
				return "", fmt.Errorf("%w. Check the destination ID and the bot's access.", channel.ErrInvalidPolicy)
			}
			return "", fmt.Errorf("%w. Check the user ID and the bot's access.", channel.ErrInvalidPolicy)
		}
	}
	if user && len(profiles) == 0 {
		return "", nil
	}
	// Recheck the actor, assignments and revisions after the provider call.
	_, err = r.connections.Permissions(ctx, project, changes, true)
	if err == nil && !user {
		r.native.destinations.record(ctx, destinations, true)
		// A bulk edit can span different workspaces. Show a name only when unambiguous.
		name := channel.DestinationNames(ctx)[destinations[0].proof]
		for _, d := range destinations[1:] {
			if channel.DestinationNames(ctx)[d.proof] != name {
				return "", nil
			}
		}
		return name, nil
	}
	return "", err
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
