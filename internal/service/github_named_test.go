package service

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/pem"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/pkg/gitidentity"
	"github.com/stretchr/testify/require"
)

func TestGitHubNamedChannels(t *testing.T) {
	ctx, env, _, _, _, _, _, p, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	r.ConfigureConnections(db, nil, db.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	g := personalServiceForTest(t)
	g.SetChannelMessageRouter(r)
	r.OpenNative(nil, g, "")
	var token string
	g.httpClient = &http.Client{Transport: githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		token = strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")
		body := `{"login":"alice"}`
		code := 200
		switch req.URL.Path {
		case "/user/emails":
			body = `[]`
		case "/repos/acme/repo":
			body = `{"full_name":"acme/repo","private":true}`
			if token == "one" {
				code = 404
			}
		case "/repos/acme/repo/issues/3":
			body = `{"number":3,"title":"fixture"}`
		}
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	for _, name := range []string{"one", "two", "three"} {
		require.NoError(t, g.SaveGitHubChannel(ctx, GitHubChannel{Name: name, Mode: "pat", Default: name == "two"}, name, false))
	}
	list := func() map[string]GitHubChannel {
		all := map[string]GitHubChannel{}
		for _, f := range g.GitHubChannels(ctx, p.ID) {
			all[f.Name] = f
		}
		return all
	}
	all := list()
	require.Len(t, all, 3)
	require.True(t, all["two"].Default)
	t.Run("local checkout", func(t *testing.T) {
		t.Setenv("GIT_ALLOW_PROTOCOL", "file")
		remote := createTestGitRepo(t)
		local := &models.Project{Name: "existing checkout", RepoPath: cloneTestGitRepo(t, remote)}
		path := local.RepoPath
		_, err := g.SelectLocalGitHubChannel(ctx, "", path, all["two"].ID, "")
		require.Error(t, err, "a filesystem remote must not be interpreted as a GitHub repository")
		const origin = "git@github.com:acme/repo.git"
		runGitTest(t, path, "remote", "set-url", "origin", origin)
		// Only the explicit HTTPS fetch URL can reach this simulated remote.
		runGitTest(t, path, "config", "url."+remote+".insteadOf", "https://github.com/acme/repo.git")
		create, err := g.SelectLocalGitHubChannel(ctx, "", path, all["three"].ID, "")
		require.NoError(t, err)
		require.Equal(t, "three", token)
		require.NoError(t, env.Projects.Create(create, local))
		nativePolicy(t, ctx, db, local.ID, "github", nativeMode("actions.read", "allow"), nativeList("", "outbound.repository", "github.com/acme/repo"))
		_, err = g.SelectLocalGitHubChannel(ctx, local.ID, path, all["one"].ID, all["three"].ID)
		require.ErrorContains(t, err, "cannot access")
		clear, err := g.SelectLocalGitHubChannel(ctx, local.ID, path, "", all["three"].ID)
		require.NoError(t, err)
		change, err := g.SelectLocalGitHubChannel(ctx, local.ID, path, all["two"].ID, all["three"].ID)
		require.NoError(t, err)
		require.NoError(t, env.Projects.UpdateSettings(change, local))
		require.Error(t, env.Projects.UpdateSettings(clear, local))
		repo, err := ResolveGitHubToolRepository(ctx, g, local.ID, "", local)
		require.NoError(t, err)
		require.Equal(t, all["two"].ID, repo.ConnectionID)
		_, err = g.GetIssue(ctx, repo, 3)
		require.NoError(t, err)
		require.Equal(t, "two", token)
		managed, configured := managedAutomationGitHub(ctx, g, repo)
		require.True(t, managed && configured)
		gitCtx := g.ProjectGitContext(ctx, local.ID)
		identity, err := gitidentity.Resolve(gitCtx)
		require.NoError(t, err)
		require.Equal(t, "two", identity.Token)
		ws := NewWorktreeService(env.Tasks, env.Projects, env.Settings)
		ws.syncCredentials = g
		options, err := ws.RepositorySyncOptions(ctx, local)
		require.NoError(t, err)
		writeAndCommitTestFile(t, remote, "change", "remote", "change")
		_, err = ws.SyncRepository(ctx, local, options.Settings)
		require.NoError(t, err)
		require.Equal(t, gitRevParseTest(t, remote, "HEAD"), gitRevParseTest(t, path, "HEAD"))
		require.Equal(t, origin, strings.TrimSpace(runGitTest(t, path, "remote", "get-url", "origin")))
		clear, err = g.SelectLocalGitHubChannel(ctx, local.ID, path, "", all["two"].ID)
		require.NoError(t, err)
		require.NoError(t, env.Projects.UpdateSettings(clear, local))
		_, err = gitidentity.Resolve(gitCtx)
		require.Error(t, err)
		unbound, err := g.projectCredential(ctx, local.ID)
		require.NoError(t, err)
		require.Nil(t, selectedGitHub(unbound))
		// None is also a selection. Check it again if a token is assigned during the save.
		move := *local
		move.RepoPath = t.TempDir()
		noToken, err := g.SelectLocalGitHubChannel(ctx, local.ID, move.RepoPath, "", "")
		require.NoError(t, err)
		require.NoError(t, env.Projects.UpdateSettings(noToken, local))
		rebind, err := g.SelectLocalGitHubChannel(ctx, local.ID, path, all["two"].ID, "")
		require.NoError(t, err)
		require.NoError(t, env.Projects.UpdateSettings(rebind, local))
		_, err = g.projectCredential(noToken, local.ID)
		require.ErrorIs(t, err, channel.ErrConflict)
		require.ErrorIs(t, env.Projects.UpdateSettings(noToken, &move), channel.ErrConflict)
		current, err := env.Projects.GetByID(ctx, local.ID)
		require.NoError(t, err)
		require.Equal(t, path, current.RepoPath)
	})
	p.RepoURL = "https://github.com/acme/repo"
	_, err := g.SelectGitHubChannel(ctx, p.ID, p.RepoURL, all["one"].ID, "")
	require.Error(t, err)
	_, err = g.SelectGitHubChannel(ctx, p.ID, "https://enterprise.example.org/acme/repo", all["two"].ID, "")
	require.Error(t, err)
	create, err := g.SelectGitHubChannel(ctx, "", p.RepoURL, all["two"].ID, "")
	require.NoError(t, err)
	newProject := &models.Project{Name: "private", RepoURL: p.RepoURL}
	require.NoError(t, env.Projects.Create(create, newProject))
	selectCtx, err := g.SelectGitHubChannel(ctx, p.ID, p.RepoURL, all["three"].ID, "")
	require.NoError(t, err)
	require.Equal(t, "three", token)
	require.NoError(t, env.Projects.Update(selectCtx, p))
	t.Run("private selection replacement", func(t *testing.T) {
		uid := discordTestMember(t, env, "sarah")
		other := models.WithPrincipal(ctx, models.Principal{UserID: uid, OrgID: models.DefaultOrgID})
		require.NoError(t, g.SaveGitHubChannel(other, GitHubChannel{Name: "Sarah work", Mode: "pat"}, "sarah-token", false))
		choices := g.GitHubChannels(other, p.ID)
		require.Len(t, choices, 1)
		own := choices[0].ID
		require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, uid, "maintainer"))
		choices = g.GitHubChannels(other, p.ID)
		require.Len(t, choices, 2)
		var original string
		for _, opt := range choices {
			if opt.Selected {
				require.Contains(t, opt.Name, "@local")
				require.NotContains(t, opt.Name, "three")
				require.False(t, opt.Enabled)
				original = opt.ID
			}
		}
		require.NotEmpty(t, original)
		require.NotEqual(t, all["three"].ID, original)
		_, err := g.projectCredential(other, p.ID)
		require.Error(t, err)
		_, err = g.SelectGitHubChannel(other, p.ID, p.RepoURL, original, original)
		require.Error(t, err)
		replace, err := g.SelectGitHubChannel(other, p.ID, p.RepoURL, own, original)
		require.NoError(t, err)
		require.Equal(t, "sarah-token", token)
		require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, uid, "editor"))
		_, err = g.SelectGitHubChannel(other, p.ID, p.RepoURL, own, original)
		require.Error(t, err)
		require.Error(t, env.Projects.UpdateSettings(replace, p))
		require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, uid, "maintainer"))
		require.NoError(t, env.Projects.UpdateSettings(replace, p))
		_, err = g.SelectGitHubChannel(other, p.ID, p.RepoURL, own, original)
		require.ErrorContains(t, err, "Reopen Project Settings")
		var placeholder string
		for _, opt := range g.GitHubChannels(ctx, p.ID) {
			if opt.Selected {
				require.Equal(t, "@sarah's GitHub connection", opt.Name)
				placeholder = opt.ID
			}
		}
		restore, err := g.SelectGitHubChannel(ctx, p.ID, p.RepoURL, all["three"].ID, placeholder)
		require.NoError(t, err)
		require.NoError(t, env.Projects.UpdateSettings(restore, p))
	})
	g.projectRepoRoot = t.TempDir()
	g.runGit = func(ctx context.Context, dir string, env []string, args ...string) ([]byte, error) {
		require.Equal(t, "clone", args[0])
		require.Equal(t, gitHubTokenEnvForURL("three", p.RepoURL), env)
		return nil, nil
	}
	_, _, err = g.CloneProjectRepo(ctx, p.ID, p.RepoURL)
	require.NoError(t, err)
	staleDefault := all["two"]
	first := all["one"]
	first.Default = true
	require.NoError(t, g.SaveGitHubChannel(ctx, first, "", false))
	all = list()
	require.False(t, all["two"].Default)
	require.True(t, all["one"].Default)
	// A rename from a form opened before the switch must not switch it back.
	staleDefault.Name = "renamed"
	require.NoError(t, g.SaveGitHubChannel(ctx, staleDefault, "", false))
	require.True(t, list()["one"].Default)
	restored := list()["renamed"]
	require.False(t, restored.Default)
	restored.Name = "two"
	require.NoError(t, g.SaveGitHubChannel(ctx, restored, "", false))
	first = list()["one"]
	first.Default = false
	require.NoError(t, g.SaveGitHubChannel(ctx, first, "", false))
	all = list()
	require.False(t, all["one"].Default)
	require.True(t, all["three"].Selected)
	for project, want := range map[string]string{newProject.ID: "two", p.ID: "three"} {
		bound, err := g.projectCredential(ctx, project)
		require.NoError(t, err)
		identity, err := gitidentity.Resolve(g.GitContext(bound))
		require.NoError(t, err)
		require.Equal(t, want, identity.Token)
	}
	nativePolicy(t, ctx, db, p.ID, "github", nativeMode("actions.read", "allow"), nativeList("", "outbound.repository", "github.com/acme/repo"))
	repo, err := ResolveGitHubToolRepository(ctx, g, p.ID, "", p)
	require.NoError(t, err)
	require.Equal(t, all["three"].ID, repo.ConnectionID)
	_, err = g.GetIssue(ctx, repo, 3)
	require.NoError(t, err)
	require.Equal(t, "three", token)
	other, err := ResolveGitHubToolRepository(ctx, g, p.ID, "https://github.com/acme/other", p)
	require.NoError(t, err)
	_, err = g.GetIssue(ctx, other, 3)
	require.Error(t, err)
	_, err = g.projectCredential(models.WithPrincipal(ctx, models.Principal{UserID: "bob", OrgID: models.DefaultOrgID}), p.ID)
	require.Error(t, err)
	oldGit := g.ProjectGitContext(ctx, p.ID)
	stale, err := g.SelectGitHubChannel(ctx, p.ID, p.RepoURL, all["three"].ID, all["three"].ID)
	require.NoError(t, err)
	change, err := g.SelectGitHubChannel(ctx, p.ID, p.RepoURL, all["two"].ID, all["three"].ID)
	require.NoError(t, err)
	require.NoError(t, env.Projects.UpdateSettings(change, p))
	require.Error(t, env.Projects.UpdateSettings(stale, p))
	// A dialog opened before the change must not overwrite it on submit.
	_, err = g.SelectGitHubChannel(ctx, p.ID, p.RepoURL, all["three"].ID, all["three"].ID)
	require.ErrorContains(t, err, "Reopen Project Settings")
	_, err = g.SelectGitHubChannel(ctx, p.ID, p.RepoURL, all["three"].ID, "")
	require.ErrorContains(t, err, "Reopen Project Settings")
	require.True(t, list()["two"].Selected)
	_, err = gitidentity.Resolve(oldGit)
	require.Error(t, err)
	_, err = g.GetIssue(ctx, repo, 3)
	require.Error(t, err)
	require.NoError(t, g.SaveGitHubChannel(ctx, all["two"], "", true))
	_, err = g.projectCredential(ctx, p.ID)
	require.Error(t, err)
	_, err = g.GetIssue(ctx, repo, 3)
	require.Error(t, err)
}

func TestGitHubNamedEnterpriseApp(t *testing.T) {
	ctx, env, _, _, _, _, _, p, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	r.ConfigureConnections(db, nil, db.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	g := personalServiceForTest(t)
	g.settingsRepo = env.Settings
	g.SetChannelMessageRouter(r)
	r.OpenNative(nil, g, "")
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	t.Run("failed saves", func(t *testing.T) {
		calls := 0
		g.httpClient = &http.Client{Transport: githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
			calls++
			return botLimitedResponse("300", `{"message":"private provider detail"}`), nil
		})}
		for _, mode := range []string{"pat", "app"} {
			f := GitHubChannel{Name: "Company", Mode: mode}
			token := "private-token"
			if mode == "app" {
				f.AppID, f.AppSlug, f.Installation = "7", "company", "55"
				token = privateKey
			}
			err := g.SaveGitHubChannel(ctx, f, token, false)
			require.ErrorIs(t, err, channel.RetryAfter{Delay: 5 * time.Minute})
			require.NotContains(t, err.Error(), "private")
		}
		require.Equal(t, 2, calls)
		require.Empty(t, g.GitHubChannels(ctx, p.ID))
	})
	g.httpClient = &http.Client{Transport: githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "git.example.org", req.URL.Host)
		body := `{"account":{"login":"company"}}`
		switch req.URL.Path {
		case "/api/v3/user":
			body = `{"login":"sarah"}`
		case "/api/v3/user/emails":
			body = `[]`
		case "/api/v3/users/sarah":
			require.Equal(t, "Bearer sarah-token", req.Header.Get("Authorization"))
			body = `{"login":"sarah","id":678}`
		case "/api/v3/users/lee":
			require.Equal(t, "Bearer installation-55", req.Header.Get("Authorization"))
			body = `{"login":"lee","id":345}`
		case "/api/v3/app/installations/55":
		case "/api/v3/app/installations/55/access_tokens":
			body = `{"token":"installation-55"}`
		case "/api/v3/repos/acme/repo":
			require.Contains(t, []string{"Bearer installation-55", "Bearer sarah-token"}, req.Header.Get("Authorization"))
			body = `{"full_name":"acme/repo"}`
		case "/api/v3/repos/acme/repo/issues/3":
			require.Equal(t, "Bearer installation-55", req.Header.Get("Authorization"))
			body = `{"number":3,"full_name":"acme/repo"}`
		default:
			t.Fatalf("unexpected request %s", req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	require.NoError(t, g.SaveGitHubChannel(ctx, GitHubChannel{Name: "Company", Mode: "app", AppID: "7", AppSlug: "company", Installation: "55", API: "https://git.example.org/api/v3"}, privateKey, false))
	all := g.GitHubChannels(ctx, p.ID)
	require.Len(t, all, 1)
	p.RepoURL = "https://git.example.org/acme/repo"
	selectCtx, err := g.SelectGitHubChannel(ctx, p.ID, p.RepoURL, all[0].ID, "")
	require.NoError(t, err)
	require.NoError(t, env.Projects.Update(selectCtx, p))
	nativePolicy(t, ctx, db, p.ID, "github", nativeMode("actions.read", "allow"), nativeList("", "outbound.repository", "git.example.org/acme/repo"))
	repo, err := ResolveGitHubToolRepository(ctx, g, p.ID, p.RepoURL, p)
	require.NoError(t, err)
	require.Equal(t, all[0].API, repo.APIBaseURL)
	_, err = g.GetIssue(ctx, repo, 3)
	require.NoError(t, err)
	status, err := ProjectGitHubStatus(ctx, g, p.ID)
	require.NoError(t, err)
	require.Equal(t, "55", status.InstallationID)
	managed, configured := managedAutomationGitHub(ctx, g, repo)
	require.True(t, managed && configured)

	t.Run("Enterprise senders use the selected installation", func(t *testing.T) {
		read, err := r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "github"}}, false)
		require.NoError(t, err)
		edit := channel.Edit{Field: "inbound.sender", IDs: []string{""}, Op: "add", Members: []channel.Member{{ID: "lee", RunAs: models.BootstrapUserID}}}
		mode := channel.Edit{Field: edit.Field, IDs: edit.IDs, Op: "mode", Mode: "list"}
		_, err = r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "github", Version: read[0].Version, Edits: []channel.Edit{edit, mode}}}, true)
		require.NoError(t, err)
		uid, err := env.GitHubAuth.ResolveReviewerIdentity(ctx, p.ID, "git.example.org", 345, "lee")
		require.NoError(t, err)
		require.Equal(t, models.BootstrapUserID, uid)
		_, err = env.GitHubAuth.ResolveReviewerIdentity(ctx, p.ID, "github.com", 345, "lee")
		require.Error(t, err)
	})

	t.Run("maintainer replaces organization app", func(t *testing.T) {
		uid := discordTestMember(t, env, "sarah")
		other := models.WithPrincipal(ctx, models.Principal{UserID: uid, OrgID: models.DefaultOrgID})
		require.NoError(t, g.SaveGitHubChannel(other, GitHubChannel{Name: "Sarah", Mode: "pat", API: all[0].API}, "sarah-token", false))
		choices := g.GitHubChannels(other, p.ID)
		require.Len(t, choices, 1)
		own := choices[0].ID
		require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, uid, "maintainer"))
		choices = g.GitHubChannels(other, p.ID)
		require.Len(t, choices, 2)
		var original string
		for _, c := range choices {
			if c.Selected {
				original = c.ID
				require.Equal(t, GitHubChannel{ID: original, Name: "Organization GitHub App", Private: true, Selected: true}, c)
			}
		}
		require.NotEmpty(t, original)
		require.NotEqual(t, all[0].ID, original)
		admin := g.GitHubChannels(ctx, p.ID)
		require.Len(t, admin, 1)
		require.True(t, admin[0].Enabled && admin[0].Selected)
		_, err := g.SelectGitHubChannel(other, p.ID, p.RepoURL, original, original)
		require.Error(t, err)
		_, err = r.Permissions(other, p.ID, []channel.Changes{{Provider: "github"}}, false)
		require.Error(t, err, "maintainers cannot manage the organization App")
		// A default list can retain verified identities even while its mode is Off.
		const field = "inbound.sender"
		defaults, err := r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "github"}}, false)
		require.NoError(t, err)
		_, err = r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "github", Version: defaults[0].Version, Edits: []channel.Edit{
			{Field: field, IDs: []string{""}, Op: "add", Members: []channel.Member{{ID: "lee", RunAs: models.BootstrapUserID}}},
			{Field: field, IDs: []string{""}, Op: "mode", Mode: "off"},
		}}}, true)
		require.NoError(t, err)
		change, err := g.SelectGitHubChannel(other, p.ID, p.RepoURL, own, original)
		require.NoError(t, err)
		require.NoError(t, env.Projects.UpdateSettings(change, p))
		selected, err := g.namedStore().SelectedGitHub(other, p.ID)
		require.NoError(t, err)
		require.Equal(t, own, selected)
		read, err := r.Permissions(other, p.ID, []channel.Changes{{Provider: "github"}}, false)
		require.NoError(t, err)
		require.Contains(t, read[0].Fields, field)
		apply := func(save bool, edits ...channel.Edit) ([]channel.Snapshot, error) {
			return r.Permissions(other, p.ID, []channel.Changes{{Provider: "github", Version: read[0].Version, Edits: edits}}, save)
		}
		lookup := channel.BotUserLookup{Provider: "github", Field: field, Version: read[0].Version, Connections: []string{""}, ID: "@sarah"}
		_, err = r.VerifyGitHubSender(other, p.ID, lookup)
		require.ErrorIs(t, err, persistence.ErrProjectDenied)
		lookup.Connections = []string{own}
		verified, err := r.VerifyGitHubSender(other, p.ID, lookup)
		require.NoError(t, err)
		verified.RunAs = uid
		add := channel.Edit{Field: field, IDs: lookup.Connections, Op: "add", Members: []channel.Member{verified}}
		mode := channel.Edit{Field: field, IDs: add.IDs, Op: "mode", Mode: "list"}
		_, err = apply(true, mode)
		require.ErrorIs(t, err, persistence.ErrProjectDenied, "cannot enable a disabled delegation to someone else")
		remove := channel.Edit{Field: field, IDs: add.IDs, Op: "remove", Members: []channel.Member{{ID: "lee"}}}
		preview, err := apply(false, remove, add, mode)
		require.NoError(t, err)
		require.Contains(t, preview[0].Accounts[0].Values[field].Members, channel.Member{ID: "@sarah", GitHubID: 678, GitHubScope: "git.example.org", RunAs: uid})
		for _, target := range []string{"", all[0].ID} {
			_, err = apply(true, add, channel.Edit{Field: field, IDs: []string{target}, Op: "mode", Mode: "all"})
			require.Error(t, err, "private edits cannot change project defaults or the App")
		}
		for _, op := range []string{"add", "replace"} {
			_, err = apply(true, channel.Edit{Field: field, IDs: add.IDs, Op: op, Members: []channel.Member{{ID: "sarah", GitHubID: verified.GitHubID, GitHubScope: verified.GitHubScope, RunAs: models.BootstrapUserID}}})
			require.ErrorIs(t, err, persistence.ErrProjectDenied, "maintainers cannot delegate to another user")
		}
		allowed, err := env.GitHubAuth.IsProjectActorAuthorized(other, p.ID, "sarah")
		require.NoError(t, err)
		require.False(t, allowed)
		saved, err := apply(true, remove, add, mode)
		require.NoError(t, err)
		require.Equal(t, read[0].Defaults[field], saved[0].Defaults[field])
		user, err := env.GitHubAuth.ResolveReviewerIdentity(other, p.ID, "git.example.org", 678, "sarah")
		require.NoError(t, err)
		require.Equal(t, uid, user)
		read = saved
		_, err = apply(false, channel.Edit{Field: field, IDs: add.IDs, Op: "reset_list"})
		require.ErrorIs(t, err, persistence.ErrProjectDenied, "reset must not activate the dormant default mapping")
		mode.Mode = "off"
		require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, uid, "editor"))
		_, err = apply(true, mode)
		require.Error(t, err, "losing project management access must block pending saves")
		require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, uid, "maintainer"))
		_, err = g.SelectGitHubChannel(other, p.ID, p.RepoURL, own, original)
		require.ErrorContains(t, err, "Reopen Project Settings")
	})
}

func TestGitHubNamedNewProjectDefault(t *testing.T) {
	channels := []GitHubChannel{{ID: "one", Enabled: true}, {ID: "two", Enabled: true}}
	require.Empty(t, NewProjectGitHubID(channels))
	channels[1].Default = true
	require.Equal(t, "two", NewProjectGitHubID(channels))
	channels[1].Enabled = false
	require.Equal(t, "one", NewProjectGitHubID(channels))
	channels[0].Enabled = false
	require.Empty(t, NewProjectGitHubID(channels))
}
