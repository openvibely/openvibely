package channel

import (
	"context"
	"strings"
)

// IdentityKey is relative to the current organization. Scope comes from the
// installation, never from a sender or a permissions request.
type IdentityKey struct {
	Provider, Scope, ID string
}

func ExternalIdentity(provider, scope, id string) IdentityKey {
	if provider != "slack" && provider != "github" {
		scope = ""
	}
	return IdentityKey{provider, scope, id}
}

// BotLabel leaves the user-defined name intact when verification supplies no handle.
func BotLabel(name, username string) string {
	username = strings.TrimPrefix(strings.TrimSpace(username), "@")
	if username == "" {
		return name
	}
	if name == "" || strings.EqualFold(strings.TrimPrefix(name, "@"), username) {
		return "@" + username
	}
	return name + " (@" + username + ")"
}

type IdentityProfile struct {
	Username, DisplayName string
}

// Adapter observations can be saved before a permission edit. They contain
// no project assignment, Run as mapping or authorization to send messages.
type verifiedIdentitiesKey struct{}
type destinationNamesKey struct{}

// Destination names follow the exact same installation, field and ID as the
// successful check. They never enter the directory of reusable user identities.
func DestinationNames(ctx context.Context) map[BotProof]string {
	names, _ := ctx.Value(destinationNamesKey{}).(map[BotProof]string)
	return names
}

func WithVerifiedIdentities(ctx context.Context, profiles map[IdentityKey]IdentityProfile) context.Context {
	ctx = context.WithValue(ctx, destinationNamesKey{}, map[BotProof]string{})
	return context.WithValue(ctx, verifiedIdentitiesKey{}, profiles)
}

func VerifiedIdentities(ctx context.Context) map[IdentityKey]IdentityProfile {
	profiles, _ := ctx.Value(verifiedIdentitiesKey{}).(map[IdentityKey]IdentityProfile)
	return profiles
}

// Only permanent user IDs can reuse a directory lookup. A channel, DM
// conversation, group, OAuth subject or repository has its own access checks.
func UserIdentityField(provider, field, id string) bool {
	switch field {
	case "inbound.sender", "inbound.user", "outbound.user":
		return provider != "slack" || !strings.HasPrefix(id, "D")
	case "outbound.public":
		return provider == "x"
	}
	return false
}

// Adapters can supply optional names from the same response that established
// the ID. The caller records a profile only after validation succeeds.
type profileKey struct{}

func CaptureProfile(ctx context.Context, username, name string) {
	if profile, ok := ctx.Value(profileKey{}).(*IdentityProfile); ok {
		profile.Username, profile.DisplayName = username, name
	}
}

func WithIdentityProfile(ctx context.Context, profile *IdentityProfile) context.Context {
	return context.WithValue(ctx, profileKey{}, profile)
}

// VerifyBotMember reuses a person across grants, but never a conversation
// or a destination check. The caller still records a grant-specific proof.
func VerifyBotMember(ctx context.Context, known map[IdentityKey]bool, c Connection, field, id string, validate func(context.Context, string, string) error) error {
	if !UserIdentityField(c.Provider, field, id) {
		var profile IdentityProfile
		if err := validate(WithIdentityProfile(ctx, &profile), field, id); err != nil {
			return err
		}
		if names := DestinationNames(ctx); names != nil && (strings.HasSuffix(field, ".channel") || strings.HasSuffix(field, ".chat") && strings.HasPrefix(id, "-")) {
			names[BotProof{Connection: c.ID, Field: field, ID: id, Revision: c.Revision}] = strings.TrimSpace(profile.DisplayName)
		}
		return nil
	}
	if id == c.Account {
		return ErrInvalidPolicy
	}
	key := ExternalIdentity(c.Provider, c.Scope, id)
	if known[key] {
		return nil
	}
	var profile IdentityProfile
	if err := validate(WithIdentityProfile(ctx, &profile), field, id); err != nil {
		return err
	}
	known[key] = true
	VerifiedIdentities(ctx)[key] = profile
	return nil
}

// BotUserLookup checks one user or destination for the selected installations.
// The server derives the identity scope from each installation.
type BotUserLookup struct {
	Draft       string   `json:"draft,omitempty"`
	Provider    string   `json:"provider"`
	Version     string   `json:"version"`
	Connections []string `json:"connections"`
	Field       string   `json:"field"`
	ID          string   `json:"id"`
	Refresh     bool     `json:"refresh"`
}
