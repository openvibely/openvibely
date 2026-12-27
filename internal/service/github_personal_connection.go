package service

import (
	"context"
	"fmt"
	"net/http"
	"net/mail"
	"net/url"
	"strings"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/pkg/gitidentity"
)

func (s *GitHubService) SetPersonalConnections(store persistence.GitHubConnectionStore) {
	s.personalConnections = store
	runner := s.runGit
	s.runGit = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		return runner(s.GitContext(ctx), dir, env, args...)
	}
}
func (s *GitHubService) personalContext(ctx context.Context) context.Context {
	if _, ok := models.PrincipalFromContext(ctx); !ok && s.credentialAuthOff {
		return models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	}
	return ctx
}
func (s *GitHubService) PersonalConnection(ctx context.Context) (*models.GitHubConnection, error) {
	if n := selectedGitHub(ctx); n != nil {
		live, err := s.namedCredential(ctx, n.Connection.ID)
		if err != nil || live.Connection.Revision != n.Connection.Revision || !live.Connection.Enabled || live.Installation != "" || live.Secret != n.Secret {
			return nil, persistence.ErrProjectDenied
		}
		return &models.GitHubConnection{PAT: live.Secret, Login: live.Login, AuthorName: live.AuthorName, AuthorEmail: live.AuthorEmail, Revision: live.Connection.Revision, APIEndpoint: live.API}, nil
	}
	if s.personalConnections == nil {
		return nil, fmt.Errorf("personal GitHub connections are not configured")
	}
	return s.personalConnections.GetOwn(s.personalContext(ctx))
}
func (s *GitHubService) SavePersonalConnection(ctx context.Context, c models.GitHubConnection, revision int64) (bool, error) {
	c.AuthorName = strings.TrimSpace(c.AuthorName)
	c.AuthorEmail = strings.TrimSpace(c.AuthorEmail)
	if strings.ContainsAny(c.AuthorName, "\r\n\x00<>") {
		return false, fmt.Errorf("commit author name must not contain control characters or angle brackets")
	}
	address, err := mail.ParseAddress(c.AuthorEmail)
	if c.AuthorEmail != "" && (err != nil || address.Address != c.AuthorEmail || strings.ContainsAny(c.AuthorEmail, "\r\n\x00")) {
		return false, fmt.Errorf("a valid commit email is required")
	}
	c.APIEndpoint, err = personalGitHubAPIEndpoint(c.APIEndpoint)
	if err != nil {
		return false, err
	}
	c.PAT = strings.TrimSpace(c.PAT)
	if c.PAT == "" {
		return false, fmt.Errorf("GitHub personal access token is required")
	}
	if s.personalConnections == nil {
		return false, fmt.Errorf("personal GitHub connections are not configured")
	}
	return s.personalConnections.SaveOwn(s.personalContext(ctx), c, revision)
}
func (s *GitHubService) DeletePersonalConnection(ctx context.Context, revision int64) (bool, error) {
	if s.personalConnections == nil {
		return false, fmt.Errorf("personal GitHub connections are not configured")
	}
	return s.personalConnections.DeleteOwn(s.personalContext(ctx), revision)
}
func personalGitHubAPIEndpoint(raw string) (string, error) {
	raw = strings.TrimRight(strings.TrimSpace(raw), "/")
	if raw == "" {
		return "https://api.github.com", nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("GitHub API endpoint must be an HTTPS URL without credentials, query, or fragment")
	}
	return raw, nil
}

// LookupPersonalGitHubIdentity never saves a supplied token. A missing email
// permission leaves the editable email field empty instead of inventing one.
func (s *GitHubService) LookupPersonalGitHubIdentity(ctx context.Context, token, endpoint string) (*models.GitHubConnection, error) {
	if _, err := s.PersonalConnection(ctx); err != nil {
		return nil, err
	}
	base, err := personalGitHubAPIEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	token = strings.TrimSpace(token)
	if token == "" {
		return nil, fmt.Errorf("GitHub personal access token is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base+"/user", nil)
	if err != nil {
		return nil, err
	}
	s.applyGitHubHeaders(req, token)
	var profile struct {
		Login string `json:"login"`
		Name  string `json:"name"`
		Email string `json:"email"`
	}
	if err := s.doGitHubJSON(req, &profile); err != nil {
		return nil, fmt.Errorf("could not look up GitHub identity; check the token and endpoint")
	}
	result := &models.GitHubConnection{Login: profile.Login, AuthorName: profile.Name, AuthorEmail: profile.Email, APIEndpoint: base}
	if result.AuthorName == "" {
		result.AuthorName = profile.Login
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodGet, base+"/user/emails", nil)
	if err != nil {
		return result, nil
	}
	s.applyGitHubHeaders(req, token)
	var emails []struct {
		Email    string `json:"email"`
		Primary  bool   `json:"primary"`
		Verified bool   `json:"verified"`
	}
	if s.doGitHubJSON(req, &emails) == nil {
		for _, email := range emails {
			if email.Primary && email.Verified {
				result.AuthorEmail = email.Email
				break
			}
		}
	}
	return result, nil
}

// ProjectGitContext defers a missing credential error until Git actually needs it.
func (s *GitHubService) ProjectGitContext(ctx context.Context, project string) context.Context {
	selected, err := s.projectCredential(ctx, project)
	if err != nil {
		return gitidentity.WithResolver(ctx, func(context.Context) (gitidentity.Identity, error) { return gitidentity.Identity{}, err })
	}
	return s.GitContext(selected)
}

// GitContext installs a lazy resolver so queued operations use their restored
// principal, never the user who happened to construct the service.
func (s *GitHubService) GitContext(ctx context.Context) context.Context {
	if s.personalConnections == nil {
		return ctx
	}
	appCfg, configErr := s.getAppConfig(ctx)
	mode, modeErr := s.resolveAuthMode(ctx, appCfg)
	if selectedGitHub(ctx) == nil && configErr == nil && modeErr == nil && mode == GitHubAuthModeApp {
		return ctx
	}
	ctx = gitidentity.WithRuntime(ctx, s.gitRuntime)
	return gitidentity.WithResolver(ctx, func(operation context.Context) (gitidentity.Identity, error) {
		if configErr != nil {
			return gitidentity.Identity{}, configErr
		}
		if modeErr != nil {
			return gitidentity.Identity{}, modeErr
		}
		if err := checkTaskGitGrant(operation); err != nil {
			return gitidentity.Identity{}, err
		}
		n := selectedGitHub(operation)
		if n != nil && n.project != "" {
			current, err := s.namedStore().SelectedGitHub(operation, n.project)
			if err != nil || current != n.Connection.ID {
				return gitidentity.Identity{}, persistence.ErrProjectDenied
			}
		}
		if n != nil && n.Installation != "" {
			live, err := s.namedCredential(operation, n.Connection.ID)
			if err != nil || !live.fields().Enabled || live.Connection.Revision != n.Connection.Revision {
				return gitidentity.Identity{}, persistence.ErrProjectDenied
			}
			token, err := s.createInstallationAccessToken(operation, n.API)
			if err != nil {
				return gitidentity.Identity{}, err
			}
			return gitidentity.Identity{Token: token, Host: n.Connection.Scope, Scope: n.Connection.ID}, nil
		}
		c, err := s.PersonalConnection(operation)
		if err != nil {
			return gitidentity.Identity{}, err
		}
		base, err := personalGitHubAPIEndpoint(c.APIEndpoint)
		if err != nil {
			return gitidentity.Identity{}, err
		}
		u, err := url.Parse(base)
		if err != nil {
			return gitidentity.Identity{}, err
		}
		host := u.Host
		if host == "api.github.com" {
			host = "github.com"
		}
		principal, _ := models.PrincipalFromContext(s.personalContext(operation))
		scope := principal.UserID
		if n := selectedGitHub(operation); n != nil {
			scope += "/" + n.Connection.ID
		}
		if principal.OrgID != "" && principal.OrgID != models.DefaultOrgID {
			scope = principal.OrgID + "/" + scope
		}
		return gitidentity.Identity{Name: c.AuthorName, Email: c.AuthorEmail, Token: c.PAT, Host: host, Scope: scope}, nil
	})
}

func (s *GitHubService) SetGitRunIdentities(store persistence.RunIdentityStore) {
	s.gitRunIdentities = store
}

type gitGrantKey struct{}

// TaskGitContext binds this check to the original task and execution. Repeat it
// at credential use, including retries with an already issued token.
func checkTaskGitGrant(ctx context.Context) error {
	if check, ok := ctx.Value(gitGrantKey{}).(func(context.Context) error); ok {
		return check(ctx)
	}
	return nil
}

func (s *GitHubService) TaskGitContext(ctx context.Context, taskID, executionID string) (context.Context, error) {
	authorize := func(ctx context.Context) (context.Context, error) {
		if store, ok := s.gitRunIdentities.(interface {
			RequireGitTask(context.Context, string, string) error
		}); ok {
			check := func(c context.Context) error { return store.RequireGitTask(c, taskID, executionID) }
			if err := check(ctx); err != nil {
				return ctx, err
			}
			ctx = context.WithValue(ctx, gitGrantKey{}, check)
		}
		if db := s.namedStore(); db != nil && taskID != "" {
			project, err := db.GitHubTaskProject(ctx, taskID)
			if err != nil {
				return ctx, err
			}
			if project != "" {
				ctx, err = s.projectCredential(ctx, project)
				if err != nil {
					return ctx, err
				}
			}
		}
		return s.GitContext(ctx), nil
	}
	if _, ok := models.PrincipalFromContext(ctx); ok {
		return authorize(ctx)
	}
	if s.gitRunIdentities == nil {
		return authorize(ctx)
	}
	var user string
	var err error
	if executionID != "" {
		var found bool
		user, found, err = s.gitRunIdentities.ExecutionUser(ctx, executionID)
		if err != nil {
			return ctx, err
		}
		if found && user == "" {
			return ctx, persistence.ErrProjectDenied
		}
	}
	if user == "" {
		user, err = s.gitRunIdentities.TaskUser(ctx, taskID)
		if err != nil {
			return ctx, err
		}
	}
	if user == "" && s.credentialAuthOff {
		user = models.BootstrapUserID
	}
	if user == "" {
		return ctx, persistence.ErrProjectDenied
	}
	ctx, err = resourceActor(ctx, s.gitRunIdentities, "task", taskID, "", user)
	if err != nil {
		return ctx, err
	}
	return authorize(ctx)
}

// UsesPersonalPAT distinguishes personal lifecycle actions from shared App actions.
func (s *GitHubService) UsesPersonalPAT(ctx context.Context) (bool, error) {
	if s.personalConnections == nil {
		return false, nil
	}
	cfg, err := s.getAppConfig(ctx)
	if err != nil {
		return false, err
	}
	mode, err := s.resolveAuthMode(ctx, cfg)
	return mode == GitHubAuthModePAT, err
}

func personalGitHubStatusProvider(s *GitHubService) automationGitHubConnectionProvider {
	if s == nil {
		return nil
	}
	return s
}

type personalGitHubOwner struct {
	org, user, connection string
}

// Match the organization used by the personal credential store.
func personalHealthOwner(ctx context.Context) personalGitHubOwner {
	p, _ := models.PrincipalFromContext(ctx)
	org := p.OrgID
	if org == "" {
		var ok bool
		if org, ok = persistence.MaintenanceOrg(ctx); !ok {
			org = models.DefaultOrgID
		}
	}
	owner := personalGitHubOwner{org: org, user: p.UserID}
	if n := selectedGitHub(ctx); n != nil {
		owner.connection = n.Connection.ID
	}
	return owner
}

// Keep only the latest observation per owner. The stored grant revision makes
// old responses inapplicable immediately after a credential change.
type personalGitHubHealth struct {
	owner    personalGitHubOwner
	revision int64
	status   string
}

func (s *GitHubService) personalStatus(ctx context.Context, grant *models.GitHubConnection) string {
	if grant == nil || grant.PAT == "" {
		return "Disconnected"
	}
	owner := personalHealthOwner(s.personalContext(ctx))
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	h, ok := s.personalHealth[owner]
	if !ok || h.revision != grant.Revision {
		return "Unverified"
	}
	return h.status
}

func (s *GitHubService) personalRequestHealth(req *http.Request) personalGitHubHealth {
	ctx := s.personalContext(req.Context())
	if s.personalConnections == nil {
		return personalGitHubHealth{}
	}
	owner := personalHealthOwner(ctx)
	if bound, ok := ctx.Value(githubBoundKey{}).(githubBound); ok {
		if owner.user != bound.action.Origin.Principal || bound.token == "" || req.Header.Get("Authorization") != "Bearer "+bound.token {
			return personalGitHubHealth{}
		}
		return personalGitHubHealth{owner: owner, revision: bound.revision}
	}
	// The settings lookup can test a different token or enterprise server.
	if owner.user == "" || selectedGitHub(ctx) != nil && selectedGitHub(ctx).Installation != "" {
		return personalGitHubHealth{}
	}
	grant, err := s.PersonalConnection(ctx)
	if err != nil || grant == nil || grant.PAT == "" || req.Header.Get("Authorization") != "Bearer "+grant.PAT {
		return personalGitHubHealth{}
	}
	api, err := personalGitHubAPIEndpoint(grant.APIEndpoint)
	if err != nil || !strings.HasPrefix(req.URL.String(), api+"/") {
		return personalGitHubHealth{}
	}
	return personalGitHubHealth{owner: owner, revision: grant.Revision}
}

func (s *GitHubService) recordPersonalHealth(h personalGitHubHealth, status string) {
	if h.owner.user == "" {
		return
	}
	s.healthMu.Lock()
	defer s.healthMu.Unlock()
	if s.personalHealth == nil {
		s.personalHealth = make(map[personalGitHubOwner]personalGitHubHealth)
	}
	if s.personalHealth[h.owner].revision > h.revision {
		return
	}
	h.status = status
	s.personalHealth[h.owner] = h
}
