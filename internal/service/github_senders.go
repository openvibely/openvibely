package service

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/persistence"
)

var githubSenderLogin = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*(?:\[bot\])?$`)

// Resolve outside the database transaction. The store verifies ownership,
// policy version and connection revision again when applying the edits.
func (r *ChannelMessageRouter) validateGitHubSenders(ctx context.Context, project string, change channel.Changes) (context.Context, error) {
	var snap *channel.Snapshot
	var accounts []channel.Connection
	proofs := map[channel.GitHubLookup]int64{}
	for _, e := range change.Edits {
		if e.Field != "inbound.sender" || (e.Op != "add" && e.Op != "replace") || len(e.Members) == 0 {
			continue
		}
		if snap == nil {
			if r.native == nil || r.native.github == nil {
				return ctx, channel.ErrUnavailable
			}
			rows, err := r.connections.Permissions(ctx, project, []channel.Changes{{Provider: "github"}}, false)
			if err != nil {
				return ctx, err
			}
			snap = &rows[0]
			if change.Version != snap.Version {
				return ctx, channel.ErrConflict
			}
			if _, ok := snap.Fields[e.Field]; !ok {
				return ctx, persistence.ErrProjectDenied
			}
			accounts, err = r.connections.Desired(ctx)
			if err != nil {
				return ctx, err
			}
		}
		for _, id := range e.IDs {
			if id == "" && (!snap.CanEditDefaults || snap.OwnSendersOnly) {
				return ctx, persistence.ErrProjectDenied
			}
			for _, a := range snap.Accounts {
				if id != "" && id != a.ID {
					continue
				}
				idx := slices.IndexFunc(accounts, func(c channel.Connection) bool {
					return c.ID == a.ID && c.Revision == a.Revision && c.Provider == "github" && c.Enabled
				})
				if idx < 0 {
					return ctx, channel.ErrConflict
				}
				for _, m := range e.Members {
					// An ID-only edit must match a saved identity on this host in the
					// permissions transaction. Never interpret a numeric login as an ID.
					if m.ID == "" && m.GitHubID > 0 && m.GitHubScope == a.Scope && !snap.OwnSendersOnly {
						continue
					}
					login := persistence.NormalizeGitHubLogin(m.ID)
					if !githubSenderLogin.MatchString(login) {
						return ctx, channel.ErrInvalidPolicy
					}
					key := channel.GitHubLookup{Connection: a.ID, Revision: a.Revision, Login: login}
					if proofs[key] != 0 {
						continue
					}
					// A login is mutable. Even a previewed numeric ID is only a
					// precondition, never evidence that this login still owns it.
					var profile channel.IdentityProfile
					uid, err := r.native.github.lookupSender(channel.WithIdentityProfile(ctx, &profile), accounts[idx], login)
					if err != nil {
						return ctx, fmt.Errorf("%w. Could not verify @%s on GitHub. Check the username and connection.", channel.ErrInvalidPolicy, login)
					}
					proofs[key] = uid
					identity := channel.ExternalIdentity("github", a.Scope, strconv.FormatInt(uid, 10))
					channel.VerifiedIdentities(ctx)[identity] = profile
				}
			}
		}
	}
	return channel.WithGitHubLookups(ctx, proofs), nil
}

func (s *GitHubService) lookupSender(ctx context.Context, c channel.Connection, login string) (int64, error) {
	var b gitBinding
	if json.Unmarshal([]byte(c.Config), &b) != nil || b.API == "" {
		return 0, channel.ErrUnavailable
	}
	var token string
	switch c.CredentialRef {
	case "native:named":
		n, err := s.namedCredential(ctx, c.ID)
		if err != nil || n.Connection.Revision != c.Revision || !n.fields().Enabled || n.gitBinding != b {
			return 0, channel.ErrConflict
		}
		ctx = context.WithValue(ctx, namedGitHubKey{}, n)
		if n.Installation == "" {
			token = n.Secret
		}
	case "native:personal":
		if s.channelRouter.native.personalGitHubStatus(ctx, c) != "" {
			return 0, channel.ErrUnavailable
		}
		grant, err := s.PersonalConnection(ctx)
		if err != nil || grant == nil || grant.Revision != b.Revision {
			return 0, channel.ErrUnavailable
		}
		token = grant.PAT
	case "native:app":
		if !s.localAppIdentity(ctx).matches(b, c.Account) {
			return 0, channel.ErrUnavailable
		}
		cfg, err := s.getAppConfig(ctx)
		if err != nil || cfg.AppID != b.AppID {
			return 0, channel.ErrUnavailable
		}
		ctx = context.WithValue(ctx, namedGitHubKey{}, &namedGitHub{gitBinding: b, GitHubCredential: persistence.GitHubCredential{Connection: c, Secret: cfg.AppPrivateKey, AppSlug: cfg.AppSlug}})
	default:
		return 0, channel.ErrUnavailable
	}
	if b.Installation != "" {
		var err error
		token, err = s.createInstallationAccessToken(ctx, b.API)
		if err != nil {
			return 0, err
		}
	}
	if token == "" {
		return 0, channel.ErrUnavailable
	}
	req, err := s.newGitHubJSONRequest(ctx, http.MethodGet, b.API+"/users/"+login, token, nil)
	if err != nil {
		return 0, err
	}
	var user struct {
		ID          int64
		Login, Name string
	}
	if err = s.doGitHubJSON(req, &user); err != nil || user.ID <= 0 || persistence.NormalizeGitHubLogin(user.Login) != login {
		return 0, channel.ErrInvalidPolicy
	}
	channel.CaptureProfile(ctx, user.Login, user.Name)
	return user.ID, nil
}
