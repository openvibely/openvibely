package service

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/pkg/gitidentity"
	"github.com/stretchr/testify/require"
)

func TestChannelProviderGitHubSelection(t *testing.T) {
	ctx, env, _, _, _, _, _, existing, router, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	router.ConfigureConnections(db, nil, db.Authorize)
	router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	g := personalServiceForTest(t)
	g.SetChannelMessageRouter(router)
	router.OpenNative(nil, g, "")
	const repoURL = "https://github.com/acme/tools"
	var calls []string
	g.httpClient = &http.Client{Transport: githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "api.github.com", req.URL.Host)
		key := req.Method + " " + req.URL.Path
		calls = append(calls, key+" "+req.Header.Get("Authorization"))
		var body string
		switch key {
		case "GET /user":
			body = `{"login":"alice"}`
		case "GET /user/emails":
			body = `[]`
		case "GET /repos/acme/tools":
			body = `{"full_name":"Acme/Tools","html_url":"https://github.com/Acme/Tools"}`
		case "GET /repos/acme/old":
			body = `{"full_name":"other/transferred","html_url":"https://github.com/other/transferred"}`
		case "GET /repos/acme/name":
			body = `{"full_name":"other/transferred"}`
		case "GET /repos/acme/host":
			body = `{"html_url":"https://git.example.org/acme/host"}`
		case "GET /repos/acme/tools/issues/5":
			body = `{"number":5,"title":"Fixture"}`
		case "POST /repos/acme/tools/pulls":
			body = `{"number":9,"state":"open"}`
		default:
			t.Fatalf("unexpected provider request %q", key)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	for _, name := range []string{"release", "dev"} {
		require.NoError(t, g.SaveGitHubChannel(ctx, GitHubChannel{Name: name, Mode: "pat", Default: name == "dev"}, name, false))
	}
	choices := g.GitHubChannels(ctx, "")
	require.Len(t, choices, 2)
	accounts := map[string]GitHubChannel{}
	for _, c := range choices {
		accounts[c.Name] = c
	}
	dev, release := accounts["dev"], accounts["release"]
	require.Equal(t, dev.ID, NewProjectGitHubID(choices))
	for _, tc := range []struct{ name, repo string }{
		{"canonical repository mismatch", "old"},
		{"full_name mismatch", "name"},
		{"html_url host mismatch", "host"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls = nil
			_, err := g.SelectGitHubChannel(ctx, "", "https://github.com/acme/"+tc.repo, release.ID, "")
			require.Equal(t, []string{"GET /repos/acme/" + tc.repo + " Bearer release"}, calls)
			require.Error(t, err, "the returned repository differs from the requested project URL")
		})
	}
	t.Run("explicit replacement after deletion", func(t *testing.T) {
		require.NoError(t, g.SaveGitHubChannel(ctx, GitHubChannel{Name: "retiring", Mode: "pat"}, "old", false))
		var old GitHubChannel
		for _, c := range g.GitHubChannels(ctx, "") {
			if c.Name == "retiring" {
				old = c
			}
		}
		require.NotEmpty(t, old.ID)
		project := &models.Project{Name: "Replacement", RepoURL: repoURL}
		create, err := g.SelectGitHubChannel(ctx, "", repoURL, old.ID, "")
		require.NoError(t, err)
		require.NoError(t, env.Projects.Create(create, project))
		require.NoError(t, router.DeleteNativeChannels(ctx, project.ID, []channel.Connection{{ID: old.ID, Revision: old.Revision}}, nil, nil, false))

		calls = nil
		for _, option := range g.GitHubChannels(ctx, project.ID) {
			require.False(t, option.Selected)
		}
		_, err = gitidentity.Resolve(g.ProjectGitContext(ctx, project.ID))
		require.ErrorIs(t, err, channel.ErrUnavailable, "do not fall back to the default token")
		_, err = g.SelectGitHubChannel(ctx, project.ID, repoURL, "", "")
		require.ErrorIs(t, err, channel.ErrUnavailable, "no implicit replacement")
		_, err = g.SelectGitHubChannel(ctx, project.ID, repoURL, release.ID, old.ID)
		require.ErrorContains(t, err, "Reopen Project Settings", "a form opened before deletion is stale")
		require.Empty(t, calls)

		edit, err := g.SelectGitHubChannel(ctx, project.ID, repoURL, release.ID, "")
		require.NoError(t, err)
		require.Equal(t, []string{"GET /repos/acme/tools Bearer release"}, calls)
		require.NoError(t, env.Projects.UpdateSettings(edit, project))
		identity, err := gitidentity.Resolve(g.ProjectGitContext(ctx, project.ID))
		require.NoError(t, err)
		require.Equal(t, "release", identity.Token)
		require.ErrorIs(t, env.Projects.UpdateSettings(edit, project), channel.ErrConflict, "reject a replayed edit")
	})
	t.Run("local checkout after deletion", func(t *testing.T) {
		t.Setenv("GIT_ALLOW_PROTOCOL", "file")
		path := createTestGitRepo(t)
		runGitTest(t, path, "remote", "add", "origin", repoURL)
		project := &models.Project{Name: "Local checkout", RepoPath: path}
		require.NoError(t, env.Projects.Create(ctx, project))
		resolve := func() (gitidentity.Identity, error) {
			return gitidentity.Resolve(g.ProjectGitContext(ctx, project.ID))
		}
		identity, err := resolve()
		require.NoError(t, err)
		require.Equal(t, "owner-token", identity.Token, "never assigned")

		require.NoError(t, g.SaveGitHubChannel(ctx, GitHubChannel{Name: "local", Mode: "pat"}, "work", false))
		var work GitHubChannel
		for _, c := range g.GitHubChannels(ctx, "") {
			if c.Name == "local" {
				work = c
			}
		}
		require.NotEmpty(t, work.ID)
		selectLocal := func(id, previous string) {
			t.Helper()
			edit, err := g.SelectLocalGitHubChannel(ctx, project.ID, path, id, previous)
			require.NoError(t, err)
			require.NoError(t, env.Projects.UpdateSettings(edit, project))
		}
		selectLocal(work.ID, "")
		identity, err = resolve()
		require.NoError(t, err)
		require.Equal(t, "work", identity.Token)
		require.NoError(t, router.DeleteNativeChannels(ctx, project.ID, []channel.Connection{{ID: work.ID, Revision: work.Revision}}, nil, nil, false))
		identity, err = resolve()
		require.Empty(t, identity.Token, "deletion must not switch to the personal credential")
		require.ErrorIs(t, err, channel.ErrUnavailable)
		selectLocal(release.ID, "")
		identity, err = resolve()
		require.NoError(t, err)
		require.Equal(t, "release", identity.Token)
		selectLocal("", release.ID)
		identity, err = resolve()
		require.NoError(t, err)
		require.Equal(t, "owner-token", identity.Token, "explicit None")
	})
	t.Run("same owner PAT rotation and default change", func(t *testing.T) {
		created := &models.Project{Name: "Release", RepoURL: repoURL}
		create, err := g.SelectGitHubChannel(ctx, "", repoURL, release.ID, "")
		require.NoError(t, err)
		require.NoError(t, env.Projects.Create(create, created))
		existing.RepoURL = repoURL
		edit, err := g.SelectGitHubChannel(ctx, existing.ID, repoURL, dev.ID, "")
		require.NoError(t, err)
		require.NoError(t, env.Projects.Update(edit, existing))
		for _, project := range []*models.Project{created, existing} {
			nativePolicy(t, ctx, db, project.ID, "github", nativeMode("actions.read", "allow"), nativeMode("actions.publish_pr", "allow"), nativeList("", "outbound.repository", "github.com/acme/tools"))
		}
		check := func(project *models.Project, id, token string) {
			t.Helper()
			calls = nil
			identity, err := gitidentity.Resolve(g.ProjectGitContext(ctx, project.ID))
			require.NoError(t, err)
			require.Equal(t, token, identity.Token)
			repo, err := resolveAutomationProjectGitHubRepository(ctx, g, project)
			require.NoError(t, err)
			require.Equal(t, id, repo.ConnectionID)
			managed, configured := managedAutomationGitHub(ctx, g, repo)
			require.True(t, managed && configured)
			_, err = g.GetIssue(ctx, repo, 5)
			require.NoError(t, err)
			_, err = g.CreatePullRequest(ctx, repo, GitHubCreatePullRequestRequest{Title: "Fixture", Head: "topic", Base: "main"})
			require.NoError(t, err)
			require.Equal(t, []string{"GET /repos/acme/tools/issues/5 Bearer " + token, "POST /repos/acme/tools/pulls Bearer " + token}, calls)
		}
		check(created, release.ID, "release")
		check(existing, dev.ID, "dev")
		old := g.ProjectGitContext(ctx, created.ID)
		release.Default = true
		require.NoError(t, g.SaveGitHubChannel(ctx, release, "rotated", false))
		require.Equal(t, release.ID, NewProjectGitHubID(g.GitHubChannels(ctx, "")))
		_, err = gitidentity.Resolve(old)
		require.Error(t, err)
		check(created, release.ID, "rotated")
		check(existing, dev.ID, "dev")
	})
}
