package service

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"net/url"
	"strconv"
	"strings"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/persistence"
)

// GitHubChannel contains only modal fields safe to return to the owner.
type GitHubChannel struct {
	OriginalDefault                                                            bool `json:"-"`
	ID, Name, Mode, API, AppID, AppSlug, Installation, AuthorName, AuthorEmail string
	Revision                                                                   int64
	Default, Selected, Enabled, Migrated, Private                              bool
}

type namedGitHub struct {
	project string
	persistence.GitHubCredential
	gitBinding
}
type namedGitHubKey struct{}

func selectedGitHub(ctx context.Context) *namedGitHub {
	v, _ := ctx.Value(namedGitHubKey{}).(*namedGitHub)
	return v
}

func (s *GitHubService) namedStore() nativeStore {
	if s == nil || s.channelRouter == nil || s.channelRouter.native == nil {
		return nil
	}
	return s.channelRouter.native.db
}

// DeleteNamedChannels uses account ownership, independent of the project open in Settings.
func (s *GitHubService) DeleteNamedChannels(ctx context.Context, accounts []channel.Connection) error {
	db := s.namedStore()
	if db == nil {
		return channel.ErrUnavailable
	}
	return db.RemoveNativeChannels(s.personalContext(ctx), "", accounts, nil, nil, false)
}

func (s *GitHubService) namedCredential(ctx context.Context, id string) (*namedGitHub, error) {
	db := s.namedStore()
	if db == nil {
		return nil, channel.ErrUnavailable
	}
	v, err := db.GitHubCredential(s.personalContext(ctx), id)
	if err != nil {
		return nil, channel.ErrUnavailable
	}
	n := &namedGitHub{GitHubCredential: v}
	if json.Unmarshal([]byte(v.Connection.Config), &n.gitBinding) != nil || n.Named != 1 {
		return nil, channel.ErrUnavailable
	}
	return n, nil
}

func (n *namedGitHub) fields() GitHubChannel {
	c := n.Connection
	mode := GitHubAuthModePAT
	if c.OwnerKind == "organization" {
		mode = GitHubAuthModeApp
	}
	return GitHubChannel{
		ID: c.ID, Name: c.DisplayName, Mode: mode, API: n.API, Revision: c.Revision,
		AppID: n.AppID, AppSlug: n.AppSlug, Installation: n.Installation,
		AuthorName: n.AuthorName, AuthorEmail: n.AuthorEmail, Default: n.Default, OriginalDefault: n.Default,
		Migrated: n.OriginalApp || n.OriginalPAT, Enabled: c.Enabled && n.Secret != "",
	}
}

// The placeholder is a project-scoped comparison value, never a credential ID.
func privateGitHubSelection(project, id string) string {
	return fmt.Sprintf("private:%x", sha256.Sum256([]byte(project+"\x00"+id)))
}

func (s *GitHubService) GitHubChannels(ctx context.Context, project string) []GitHubChannel {
	db := s.namedStore()
	if db == nil {
		return nil
	}
	ctx = s.personalContext(ctx)
	all, err := db.Desired(ctx)
	if err != nil {
		return nil
	}
	selected, _ := db.SelectedGitHub(ctx, project)
	var out []GitHubChannel
	if selected != "" {
		if owner, err := db.PrivateGitHubOwner(ctx, project, selected); err == nil {
			label := "Organization GitHub App"
			if owner != "" {
				label = "@" + owner + "'s GitHub connection"
			}
			out = append(out, GitHubChannel{ID: privateGitHubSelection(project, selected), Name: label, Selected: true, Private: true})
		}
	}
	for _, c := range all {
		if c.Provider != "github" || c.CredentialRef != "native:named" || db.CheckNativeOwner(ctx, "", c) != nil {
			continue
		}
		n, err := s.namedCredential(ctx, c.ID)
		if err != nil {
			continue
		}
		f := n.fields()
		f.Selected = selected == c.ID
		out = append(out, f)
	}
	return out
}

// NewProjectGitHubID is a form default only. Existing projects never consult it.
func NewProjectGitHubID(channels []GitHubChannel) string {
	var only string
	var count int
	for _, c := range channels {
		if !c.Enabled {
			continue
		}
		if c.Default {
			return c.ID
		}
		count++
		only = c.ID
	}
	if count == 1 {
		return only
	}
	return ""
}

func (s *GitHubService) SaveGitHubChannel(ctx context.Context, f GitHubChannel, secret string, disconnect bool) error {
	db := s.namedStore()
	if db == nil {
		return channel.ErrUnavailable
	}
	ctx = s.personalContext(ctx)
	owner := personalHealthOwner(ctx)
	c := channel.Connection{ID: persistence.NewID(), Provider: "github", Enabled: true, OwnerKind: "user", OwnerID: owner.user, CredentialRef: "native:named"}
	if f.Mode == GitHubAuthModeApp {
		c.OwnerKind = "organization"
		c.OwnerID = owner.org
	} else if f.Mode != GitHubAuthModePAT {
		return channel.ErrUnavailable
	}
	if err := db.CheckNativeOwner(ctx, "", c); err != nil {
		return err
	}
	api, err := personalGitHubAPIEndpoint(f.API)
	if err != nil {
		return err
	}
	u, _ := url.Parse(api)
	c.Scope = strings.ToLower(u.Host)
	if c.Scope == "api.github.com" {
		c.Scope = "github.com"
	}
	c.DisplayName = strings.TrimSpace(f.Name)
	if c.DisplayName == "" || len(c.DisplayName) > 120 {
		return errors.New("Enter a connection name of up to 120 characters")
	}
	n := &namedGitHub{GitHubCredential: persistence.GitHubCredential{Connection: c, Secret: strings.TrimSpace(secret), Default: f.Default}, gitBinding: gitBinding{API: api, Named: 1}}
	if f.ID != "" {
		old, err := s.namedCredential(ctx, f.ID)
		if err != nil || old.Connection.Revision != f.Revision || old.Connection.OwnerKind != c.OwnerKind {
			return channel.ErrConflict
		}
		if disconnect {
			old.Secret = ""
			old.Default = false
			old.Connection.Enabled = false
			return db.SaveGitHubCredential(ctx, old.GitHubCredential)
		}
		if old.API != api || old.Installation != f.Installation || old.AppID != f.AppID {
			return errors.New("Add a new channel to change the GitHub server or installation")
		}
		n.Connection.ID = f.ID
		n.Connection.Revision = f.Revision
		n.KeepDefault = f.Default == f.OriginalDefault
		n.Login = old.Login
		n.OriginalRevision = old.OriginalRevision
		n.OriginalPAT = old.OriginalPAT
		n.OriginalApp = old.OriginalApp
		n.Connection.Account = old.Connection.Account
		if n.Secret == "" {
			n.Secret = old.Secret
		}
	} else if f.Revision != 0 || disconnect {
		return channel.ErrConflict
	}
	if n.Secret == "" {
		return errors.New("Enter GitHub credentials")
	}
	checkCtx := withManualConnectionTest(ctx)
	if f.Mode == GitHubAuthModeApp {
		id, err := strconv.ParseUint(f.Installation, 10, 63)
		if err != nil || id == 0 || strconv.FormatUint(id, 10) != f.Installation || f.AppID == "" || f.AppSlug == "" {
			return errors.New("Enter the App ID, slug and installation ID")
		}
		n.AppID = f.AppID
		n.AppSlug = f.AppSlug
		n.Installation = f.Installation
		n.Connection.Account = "app:" + f.Installation
		n.Login, _, err = s.fetchInstallationAccountMetadataAt(context.WithValue(checkCtx, namedGitHubKey{}, n), api, f.Installation)
		if err != nil {
			if failure := githubTestError(err); failure != channel.ErrUnavailable {
				return failure
			}
		}
		if err != nil || n.Login == "" {
			return errors.New("Could not verify the GitHub App installation")
		}
	} else {
		if strings.ContainsAny(f.AuthorName+f.AuthorEmail, "\r\n\x00<>") {
			return errors.New("Invalid commit identity")
		}
		if f.AuthorEmail != "" {
			a, err := mail.ParseAddress(f.AuthorEmail)
			if err != nil || a.Address != f.AuthorEmail {
				return errors.New("Invalid commit email")
			}
		}
		identity, err := s.LookupPersonalGitHubIdentity(checkCtx, n.Secret, api)
		var retry channel.RetryAfter
		if errors.As(err, &retry) || err == channel.ErrAuthentication || err == ErrConnectionTestNetwork || err == ErrConnectionTestTemporary {
			return err
		}
		if err != nil || identity.Login == "" {
			return errors.New("Could not verify the GitHub token")
		}
		if n.Login != "" && !strings.EqualFold(n.Login, identity.Login) {
			return errors.New("Add a new channel to use a different GitHub account")
		}
		n.Login = identity.Login
		n.AuthorName = f.AuthorName
		n.AuthorEmail = f.AuthorEmail
		if n.Connection.Account == "" {
			n.Connection.Account = "token:" + n.Connection.ID
		}
	}
	raw, _ := json.Marshal(n.gitBinding)
	n.Connection.Config = string(raw)
	if err := db.SaveGitHubCredential(ctx, n.GitHubCredential); err != nil {
		return err
	}
	owner.connection = n.Connection.ID
	s.recordPersonalHealth(personalGitHubHealth{owner: owner, revision: f.Revision + 1}, "")
	return nil
}

func (s *GitHubService) projectCredential(ctx context.Context, project string) (context.Context, error) {
	db := s.namedStore()
	if db == nil {
		return ctx, nil
	}
	ctx = s.personalContext(ctx)
	choice := persistence.ProjectGitHubChoice(ctx)
	if choice.ID == "" {
		id, err := db.SelectedGitHub(ctx, project)
		if err != nil || id == "" {
			return ctx, err
		}
		if choice.Project != "" && choice.Project == project && choice.Previous == "" {
			return ctx, channel.ErrConflict
		}
		choice.ID = id
	}
	n, err := s.namedCredential(ctx, choice.ID)
	if err != nil || !n.Connection.Enabled || n.Secret == "" || choice.Revision != 0 && choice.Revision != n.Connection.Revision {
		return ctx, channel.ErrUnavailable
	}
	if choice.Revision == 0 {
		n.project = project
	}
	return context.WithValue(ctx, namedGitHubKey{}, n), nil
}

// localGitHubRemote resolves a checkout without treating a filesystem remote
// as the owner/repo shorthand accepted by the GitHub tools.
func (s *GitHubService) localGitHubRemote(ctx context.Context, path, remote string) (*GitHubRepoRef, error) {
	if s == nil || path == "" {
		return nil, errors.New("Select a local Git checkout before choosing a GitHub connection.")
	}
	if remote == "" {
		remotes, err := repositoryRemotes(ctx, path, s.runGit)
		if err != nil {
			return nil, errors.New("Choose a local checkout with a GitHub remote or leave GitHub Connection empty.")
		}
		remote = remotes[0]
	}
	out, err := s.runGit(ctx, path, nil, "remote", "get-url", remote)
	raw := strings.TrimSpace(string(out))
	if err != nil || !(strings.HasPrefix(raw, "https://") || strings.HasPrefix(raw, "git@") || strings.HasPrefix(raw, "ssh://")) {
		return nil, errors.New("The selected GitHub connection requires an HTTPS or SSH GitHub remote.")
	}
	repo, err := ParseGitHubRepoURL(raw)
	return &repo, err
}

// SelectLocalGitHubChannel validates against the checkout without converting it
// to a managed clone. An explicit empty selection releases the previous grant.
func (s *GitHubService) SelectLocalGitHubChannel(ctx context.Context, project, path, id, originalID string) (context.Context, error) {
	if id != "" {
		repo, err := s.localGitHubRemote(ctx, path, "")
		if err != nil {
			return ctx, err
		}
		return s.SelectGitHubChannel(ctx, project, repo.HTMLURL, id, originalID)
	}
	if originalID == "" {
		return s.SelectGitHubChannel(ctx, project, "", "", "")
	}
	previous, err := s.checkGitHubSelection(ctx, project, id, originalID)
	if err != nil {
		return ctx, err
	}
	if previous != originalID {
		// A manager may detach a private selection without opening the credential.
		return persistence.WithGitHubChoice(ctx, persistence.GitHubChoice{Project: project, Previous: previous}), nil
	}
	n, err := s.namedCredential(ctx, originalID)
	if err != nil {
		return ctx, err
	}
	if err := s.namedStore().CheckNativeOwner(s.personalContext(ctx), project, n.Connection); err != nil {
		return ctx, err
	}
	return persistence.WithGitHubChoice(ctx, persistence.GitHubChoice{Project: project, Previous: originalID}), nil
}

func (s *GitHubService) checkGitHubSelection(ctx context.Context, project, id, originalID string) (string, error) {
	db := s.namedStore()
	if db == nil {
		return "", channel.ErrUnavailable
	}
	ctx = s.personalContext(ctx)
	selection := db.SelectedGitHub
	if id != "" {
		selection = db.GitHubSelectionForReplacement
	}
	current, err := selection(ctx, project)
	if err != nil {
		return "", err
	}
	if current == originalID {
		return current, nil
	}
	if current != "" && originalID == privateGitHubSelection(project, current) {
		if _, err := db.PrivateGitHubOwner(ctx, project, current); err == nil {
			return current, nil
		}
	}
	return "", errors.New("The GitHub connection has changed. Reopen Project Settings and try again.")
}

// SelectGitHubChannel validates a new selection before the project transaction.
// The write checks the credential revision again, including after a reclone.
func (s *GitHubService) SelectGitHubChannel(ctx context.Context, project, repoURL, id, originalID string) (context.Context, error) {
	if id == "" {
		if project == "" || s.namedStore() == nil {
			return ctx, nil
		}
		if _, err := s.checkGitHubSelection(ctx, project, id, ""); err != nil {
			return ctx, err
		}
		// Carry the expected absence of a selection into the project transaction.
		return persistence.WithGitHubChoice(ctx, persistence.GitHubChoice{Project: project}), nil
	}
	n, err := s.namedCredential(ctx, id)
	if err != nil || !n.fields().Enabled {
		return ctx, channel.ErrUnavailable
	}
	if err = s.namedStore().CheckNativeOwner(s.personalContext(ctx), project, n.Connection); err != nil {
		return ctx, err
	}
	previous, err := s.checkGitHubSelection(ctx, project, id, originalID)
	if err != nil {
		return ctx, err
	}
	ctx = persistence.WithGitHubChoice(ctx, persistence.GitHubChoice{ID: id, Revision: n.Connection.Revision, Project: project, Previous: previous})
	ctx = context.WithValue(ctx, namedGitHubKey{}, n)
	if repoURL != "" {
		repo, err := ParseGitHubRepoURL(repoURL)
		if err != nil {
			return ctx, err
		}
		if err = n.configure(&repo); err != nil {
			return ctx, err
		}
		token, err := s.createOperationAccessToken(ctx, n.API)
		if err != nil {
			return ctx, channel.ErrUnavailable
		}
		details, err := s.publicationRepository(ctx, token, &repo)
		if err != nil {
			return ctx, errors.New("The selected GitHub connection cannot access this repository")
		}
		// A successful lookup must not silently select a different repository.
		if details.FullName != "" && !strings.EqualFold(details.FullName, repo.FullName) {
			return ctx, errors.New("The GitHub repository name has changed. Check the project URL")
		}
		if details.URL != "" {
			canonical, err := SameHostGitHubRepo(details.URL, &repo)
			if err != nil || !strings.EqualFold(canonical.FullName, repo.FullName) {
				return ctx, errors.New("The GitHub repository URL has changed. Check the project URL")
			}
		}
	}
	return ctx, nil
}

func (n *namedGitHub) configure(repo *GitHubRepoRef) error {
	host, err := githubRepositoryWebHost(repo)
	if err != nil || !strings.EqualFold(host, n.Connection.Scope) {
		return errors.New("The selected GitHub connection is for a different server")
	}
	return ConfigureGitHubRepoEndpoint(repo, n.API)
}

func ConfigureProjectGitHub(ctx context.Context, provider interface{ GlobalAPIEndpoint(context.Context) string }, repo *GitHubRepoRef) error {
	if s, ok := provider.(*GitHubService); ok && s.namedStore() != nil && repo.ProjectID != "" {
		var err error
		ctx, err = s.projectCredential(ctx, repo.ProjectID)
		if err != nil {
			return err
		}
		if n := selectedGitHub(ctx); n != nil {
			repo.ConnectionID = n.Connection.ID
			return n.configure(repo)
		}
	}
	return ConfigureGitHubRepoEndpoint(repo, provider.GlobalAPIEndpoint(ctx))
}

// ProjectGitHubStatus reports the saved choice without testing credentials or contacting GitHub.
func ProjectGitHubStatus(ctx context.Context, provider automationGitHubConnectionProvider, project string) (GitHubConnectionStatus, error) {
	if s, ok := provider.(*GitHubService); ok && project != "" {
		var err error
		ctx, err = s.projectCredential(ctx, project)
		if err != nil {
			return GitHubConnectionStatus{}, nil
		}
		if n := selectedGitHub(ctx); n != nil && n.Installation != "" {
			return GitHubConnectionStatus{Configured: true, Connected: true, AuthMode: GitHubAuthModeApp, AppConfigured: true, InstallationID: n.Installation, AccountLogin: n.Login}, nil
		}
	}
	return provider.GetConnectionStatus(ctx)
}
