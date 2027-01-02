package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
)

func (s *GitHubService) SetChannelMessageRouter(r *ChannelMessageRouter) { s.channelRouter = r }

// managedAutomationGitHub checks the same repository read grant as the inbox,
// without requesting an installation token or sending a GitHub request.
// Only an absent assignment may defer to the global configuration.
func managedAutomationGitHub(ctx context.Context, provider automationGitHubConnectionProvider, repo *GitHubRepoRef) (managed, configured bool) {
	s, ok := provider.(*GitHubService)
	if !ok || s.channelRouter == nil || s.channelRouter.native == nil || repo == nil {
		return false, false
	}
	host, err := githubRepositoryWebHost(repo)
	if err != nil {
		return true, false
	}
	ctx = s.personalContext(ctx)
	o, config, err := s.channelRouter.native.db.ResolveGitHub(ctx, repo.ProjectID, strings.ToLower(host), repo.ConnectionID)
	if err != nil {
		return true, false
	}
	if o.Assignment == 0 {
		return repo.ConnectionID != "", false
	}
	p, _ := models.PrincipalFromContext(ctx)
	o.Principal = p.UserID
	a := channel.Action{Origin: o, Operation: "read", Kind: "repository", Target: strings.ToLower(host + "/" + repo.FullName)}
	_, err = s.bindGitHub(ctx, a, repo, config)
	return true, err == nil
}

// A managed GitHub operation must use the selected installation's adapter. It
// must never borrow the singleton token, retry policy or default API host.
func (s *GitHubService) managedOperation(caller *context.Context, repo *GitHubRepoRef, op, method string, input, output any) (bool, error) {
	ctx := *caller
	r := s.channelRouter
	if r == nil || r.connections == nil || repo == nil {
		return false, nil
	}
	if repo.ProjectID == "" {
		return true, channel.ErrUnavailable
	}
	host, err := githubRepositoryWebHost(repo)
	if err != nil {
		return true, err
	}
	host = strings.ToLower(host)
	var o channel.Origin
	var config string
	if r.native != nil {
		ctx = s.personalContext(ctx)
		o, config, err = r.native.db.ResolveGitHub(ctx, repo.ProjectID, host, repo.ConnectionID)
	} else {
		o, err = r.connections.Resolve(ctx, repo.ProjectID, "github", repo.ConnectionID)
	}
	if err != nil {
		return true, err
	}
	if o.Assignment == 0 {
		if repo.ConnectionID != "" {
			return true, channel.ErrUnavailable
		}
		return false, nil
	}
	if !strings.EqualFold(host, o.Scope) || repo.Name == "" || repo.Owner == "" || !strings.EqualFold(repo.FullName, repo.Owner+"/"+repo.Name) {
		return true, channel.ErrUnavailable
	}
	p, _ := models.PrincipalFromContext(ctx)
	o.Principal = p.UserID
	if o.Principal == "" && r.authOff {
		o.Principal = models.BootstrapUserID
	}
	body, err := json.Marshal(input)
	if err != nil {
		return true, err
	}
	a := channel.Action{ExecutionID: steeredToolExecution(ctx), Origin: o, Operation: op, Kind: "repository", Target: strings.ToLower(host + "/" + repo.FullName), Subject: method, Body: string(body)}
	if err := checkTaskGitGrant(ctx); err != nil {
		return true, err
	}
	if config != "" {
		bound, err := s.bindGitHub(ctx, a, repo, config)
		if err != nil {
			return true, err
		}
		*caller = bound
		return false, nil
	}
	result := r.sendBound(ctx, a, nil)
	if result.PendingReview {
		return true, channel.ErrReview
	}
	if !result.OK {
		return true, channel.ErrUnavailable
	}
	if output != nil {
		return true, json.Unmarshal(result.Data, output)
	}
	return true, nil
}

// GitHub has no listener. Carry the selected credential and exact action through
// the existing provider implementation, including retries and Git pushes.
type githubBoundKey struct{}
type githubBound struct {
	action                   channel.Action
	revision                 int64
	api, installation, token string
}

func (s *GitHubService) installationID(ctx context.Context) (string, error) {
	if b, ok := ctx.Value(githubBoundKey{}).(githubBound); ok {
		return b.installation, nil
	}
	if n := selectedGitHub(ctx); n != nil {
		return n.Installation, nil
	}
	return s.settingsRepo.Get(ctx, githubSettingInstallationID)
}

// Read the effective settings once per card list, without contacting GitHub.
type githubAppIdentity struct {
	appID, api string
}

func (s *GitHubService) localAppIdentity(ctx context.Context) *githubAppIdentity {
	if s == nil || s.settingsRepo == nil {
		return &githubAppIdentity{}
	}
	cfg, err := s.getAppConfig(ctx)
	if err != nil || !cfg.isConfigured() {
		return &githubAppIdentity{}
	}
	identity := &githubAppIdentity{appID: cfg.AppID}
	if endpoint, err := s.settingsRepo.Get(ctx, GitHubSettingAPIEndpoint); err == nil {
		identity.api, _ = personalGitHubAPIEndpoint(endpoint)
	}
	return identity
}

func (id *githubAppIdentity) matches(b gitBinding, account string) bool {
	return id.appID != "" && id.appID == b.AppID && id.api != "" && id.api == b.API && b.Installation != "" && account == "app:"+b.Installation
}

func (s *GitHubService) bindGitHub(ctx context.Context, a channel.Action, repo *GitHubRepoRef, config string) (context.Context, error) {
	var b gitBinding
	o := a.Origin
	if json.Unmarshal([]byte(config), &b) != nil || b.API != githubAPIBaseURLForRepo(repo, s.apiBaseURL) || !channel.ValidRepository(o.Scope, a.Target) {
		return ctx, channel.ErrUnavailable
	}
	expected := "https://" + a.Target
	if !strings.EqualFold(repo.HTMLURL, expected) || repo.CloneURL != "" && !strings.EqualFold(repo.CloneURL, expected+".git") {
		return ctx, channel.ErrUnavailable
	}
	bound := githubBound{action: a, api: b.API, installation: b.Installation}
	if b.Named == 1 {
		n, err := s.namedCredential(ctx, o.ConnectionID)
		if err != nil || !n.fields().Enabled || n.Connection.Revision != o.Revision || n.gitBinding != b {
			return ctx, channel.ErrUnavailable
		}
		ctx = context.WithValue(ctx, namedGitHubKey{}, n)
		if b.Installation == "" {
			bound.token = n.Secret
			bound.revision = n.Connection.Revision
		}
	} else if b.Installation != "" {
		if !s.localAppIdentity(ctx).matches(b, o.Account) {
			return ctx, channel.ErrUnavailable
		}
	} else {
		grant, err := s.PersonalConnection(ctx)
		if err != nil || grant == nil || grant.PAT == "" || grant.Revision != b.Revision || grant.Login != "" && !strings.EqualFold(grant.Login, b.Login) || o.Account != "pat:"+o.Principal+":"+strings.ToLower(b.Login) {
			return ctx, channel.ErrUnavailable
		}
		api, err := personalGitHubAPIEndpoint(grant.APIEndpoint)
		if err != nil || api != b.API {
			return ctx, channel.ErrUnavailable
		}
		bound.token = grant.PAT
		bound.revision = grant.Revision
	}
	r := s.channelRouter
	if r.policy == nil || r.authorizeDelivery(ctx, a) != nil {
		return ctx, channel.ErrUnavailable
	}
	if err := r.policy(ctx, a); err != nil {
		return ctx, err
	}
	return context.WithValue(ctx, githubBoundKey{}, bound), nil
}
func (s *GitHubService) checkBoundRequest(ctx context.Context, u *url.URL) error {
	b, ok := ctx.Value(githubBoundKey{}).(githubBound)
	if !ok {
		return nil
	}
	if u != nil {
		base, _ := url.Parse(b.api)
		if u.Scheme != base.Scheme || !strings.EqualFold(u.Host, base.Host) || u.User != nil || !strings.HasPrefix(u.Path, base.Path+"/") {
			return channel.ErrUnavailable
		}
		path := strings.TrimPrefix(u.Path, base.Path)
		if strings.Contains(path+"/", "/../") || strings.Contains(path+"/", "/./") {
			return channel.ErrUnavailable
		}
		if strings.HasPrefix(path, "/repos/") {
			parts := strings.Split(path, "/")
			if len(parts) < 4 || !strings.EqualFold(b.action.Origin.Scope+"/"+parts[2]+"/"+parts[3], b.action.Target) {
				return channel.ErrUnavailable
			}
		} else if path != "/user" && (b.installation == "" || path != "/app/installations/"+b.installation && path != "/app/installations/"+b.installation+"/access_tokens") {
			return channel.ErrUnavailable
		}
	}
	if b.token != "" {
		grant, err := s.PersonalConnection(ctx)
		if err != nil || grant == nil || grant.PAT != b.token {
			return channel.ErrUnavailable
		}
	}
	return s.channelRouter.native.db.GitHubCurrent(ctx, b.action)
}

// Replay only typed, reviewable operations. Re-entering managedOperation
// reconstructs the exact review payload and consumes it before the first write.
func (n *NativeAccounts) reviewGitHub(ctx context.Context, a channel.Action) channel.Result {
	denied := channel.Result{Blocked: true}
	o := a.Origin
	repo, err := ParseGitHubRepoURL("https://" + a.Target)
	if err != nil {
		return denied
	}
	repo.ProjectID = o.Project
	repo.ConnectionID = o.ConnectionID
	live, config, err := n.db.ResolveGitHub(ctx, o.Project, o.Scope, o.ConnectionID)
	var b gitBinding
	if err != nil || !o.Matches(live) || json.Unmarshal([]byte(config), &b) != nil {
		return denied
	}
	repo.APIBaseURL = b.API
	// Recheck participants from the originating turn, even if the approver
	// is acting from a different execution. Older reviews have no turn ID.
	ctx = context.WithValue(ctx, steeredToolKey{}, a.ExecutionID)
	raw := []byte(a.Body)
	g := n.github
	var result any
	switch a.Subject {
	case "CreateIssue":
		var req GitHubCreateIssueRequest
		if json.Unmarshal(raw, &req) != nil {
			return denied
		}
		result, err = g.CreateIssue(ctx, &repo, req)
	case "CloseIssue":
		var number int
		if json.Unmarshal(raw, &number) != nil {
			return denied
		}
		err = g.CloseIssue(ctx, &repo, number)
	case "EnsureIssueLabels":
		var labels []string
		if json.Unmarshal(raw, &labels) != nil {
			return denied
		}
		err = g.EnsureIssueLabels(ctx, &repo, labels)
	case "CommentOnIssue", "AddLabelsToIssue":
		var values []json.RawMessage
		var number int
		if json.Unmarshal(raw, &values) != nil || len(values) != 2 || json.Unmarshal(values[0], &number) != nil {
			return denied
		}
		if a.Subject == "CommentOnIssue" {
			var text string
			if json.Unmarshal(values[1], &text) != nil {
				return denied
			}
			err = g.CommentOnIssue(ctx, &repo, number, text)
		} else {
			var labels []string
			if json.Unmarshal(values[1], &labels) != nil {
				return denied
			}
			err = g.AddLabelsToIssue(ctx, &repo, number, labels)
		}
	default:
		return denied
	}
	if err != nil {
		return channel.Result{Blocked: errors.Is(err, channel.ErrUnavailable)}
	}
	data, _ := json.Marshal(result)
	return channel.Result{OK: true, Data: data}
}
