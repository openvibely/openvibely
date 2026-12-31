package service

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestGitHubSenderPreviewSaveAndInheritance(t *testing.T) {
	ctx, env, _, _, _, _, _, p, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	r.ConfigureConnections(db, nil, db.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	g := personalServiceForTest(t)
	g.SetChannelMessageRouter(r)
	r.OpenNative(nil, g, "")
	answer := `{"login":"Jim","id":256}`
	lookups := 0
	g.httpClient = &http.Client{Transport: githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body, code := `{"login":"owner"}`, 200
		switch req.URL.Path {
		case "/user":
		case "/user/emails":
			body = `[]`
		case "/users/jim", "/users/renamed":
			lookups++
			require.Contains(t, []string{"Bearer synthetic", "Bearer second"}, req.Header.Get("Authorization"))
			body = answer
		case "/users/missing":
			code = 404
		default:
			t.Fatalf("unexpected request %s", req.URL.Path)
		}
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	require.NoError(t, g.SaveGitHubChannel(ctx, GitHubChannel{Name: "eng", Mode: "pat"}, "synthetic", false))
	c := g.GitHubChannels(ctx, p.ID)[0]
	require.NoError(t, db.Assign(ctx, p.ID, c.ID, true, true, 0))
	require.NoError(t, env.GitHubAuth.UpsertAuthorizedActor(ctx, &models.GitHubAuthorizedActor{GitHubLogin: "alice", DisplayName: "Alice"}))
	const key = "inbound.sender"
	version := ""
	edit := func(save bool, edits ...channel.Edit) (channel.Snapshot, error) {
		rows, err := r.Permissions(ctx, p.ID, []channel.Changes{{Provider: "github", Version: version, Edits: edits}}, save)
		if err != nil {
			return channel.Snapshot{}, err
		}
		return rows[0], nil
	}
	apply := func(save bool, edits ...channel.Edit) channel.Snapshot {
		t.Helper()
		row, err := edit(save, edits...)
		require.NoError(t, err)
		version = row.Version
		return row
	}
	row := apply(false)
	require.True(t, row.RequireRunAs)
	require.Len(t, row.Accounts, 1)
	require.Equal(t, []channel.Member{{ID: "@alice"}}, row.Defaults[key].Members)
	add := channel.Edit{Field: key, Op: "add", IDs: []string{""}, Members: []channel.Member{{ID: "@Jim", RunAs: models.BootstrapUserID}}}
	preview := apply(false, add)
	require.Equal(t, int64(256), preview.Defaults[key].Members[1].GitHubID)
	require.Equal(t, row.Version, preview.Version)
	require.Equal(t, row.Defaults, apply(false).Defaults)
	add.Members[0].GitHubID = 256
	answer = `{"login":"jim","id":257}`
	_, err := edit(true, add)
	require.ErrorIs(t, err, channel.ErrConflict)
	answer = `{"login":"other","id":256}`
	_, err = edit(true, add)
	require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	answer = `{"login":"jim","id":256}`
	missing := channel.Edit{Field: key, Op: "add", IDs: []string{c.ID}, Members: []channel.Member{{ID: "missing"}}}
	_, err = edit(true, add, missing)
	require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	require.Equal(t, row.Version, apply(false).Version)
	known, err := db.KnownChannelIdentities(ctx, p.ID, "github", []string{"256", "257"})
	require.NoError(t, err)
	require.Empty(t, known, "previews and failed edits must not populate the directory")
	// Add verifies one login without granting access. A cancelled draft leaves
	// the identity available, and entering the login again rechecks it live.
	lookup := channel.BotUserLookup{Provider: "github", Version: version, Field: key, Connections: add.IDs, ID: "@Jim"}
	before := lookups
	verified, err := r.VerifyGitHubSender(ctx, p.ID, lookup)
	require.NoError(t, err)
	require.Equal(t, channel.Member{ID: "@jim", GitHubID: 256, GitHubScope: "github.com"}, verified)
	require.Equal(t, row.Defaults, apply(false).Defaults)
	require.Equal(t, row.Version, version)
	known, err = db.KnownChannelIdentities(ctx, p.ID, "github", []string{"256"})
	require.NoError(t, err)
	require.True(t, known[channel.ExternalIdentity("github", "github.com", "256")])
	pinned := func(m channel.Member) channel.Edit {
		m.RunAs = models.BootstrapUserID
		return channel.Edit{Field: key, Op: "add", IDs: add.IDs, Members: []channel.Member{m}}
	}
	for _, invalid := range []channel.Member{
		{ID: "@alice", GitHubID: 256, GitHubScope: "github.com"},
		{ID: "@jim", GitHubID: 257, GitHubScope: "github.com"},
		{ID: "@jim", GitHubID: 256, GitHubScope: "enterprise.example.org"},
	} {
		_, err = edit(true, pinned(invalid))
		require.Error(t, err)
	}
	require.Equal(t, before+1, lookups)
	lookup.ID = "renamed"
	answer = `{"login":"renamed","id":256}`
	_, err = r.VerifyGitHubSender(ctx, p.ID, lookup)
	require.NoError(t, err)
	_, err = edit(true, pinned(verified))
	require.ErrorIs(t, err, channel.ErrConflict, "the saved login changed after Add")
	lookup.ID = "jim"
	answer = `{"login":"Jim","id":256}`
	verified, err = r.VerifyGitHubSender(ctx, p.ID, lookup)
	require.NoError(t, err)
	answer = `{"login":"Jim","id":257}`
	apply(false, pinned(verified))
	saved := apply(true, pinned(verified))
	require.Equal(t, before+3, lookups, "only explicit Adds look up usernames")
	require.Contains(t, saved.Defaults[key].Members, pinned(verified).Members[0])
	known, err = db.KnownChannelIdentities(ctx, p.ID, "github", []string{"256", "257"})
	require.NoError(t, err)
	require.Equal(t, map[channel.IdentityKey]bool{channel.ExternalIdentity("github", "github.com", "256"): true}, known)
	require.Equal(t, saved.Version, apply(false).Version)
	require.True(t, saved.Accounts[0].Values[key].InheritsList)
	// An explicit permanent-ID reference works across projects even if live
	// login lookup is unavailable. The new project still needs its own mapping.
	other := &models.Project{Name: "Project 2"}
	require.NoError(t, env.Projects.Create(ctx, other))
	require.NoError(t, db.Assign(ctx, other.ID, c.ID, true, true, 0))
	otherRow := nativePolicy(t, ctx, db, other.ID, "github")
	answer = `{}`
	bind := func(id int64, host string) error {
		_, err := r.Permissions(ctx, other.ID, []channel.Changes{{Provider: "github", Version: otherRow.Version, Edits: []channel.Edit{{Field: key, Op: "add", IDs: []string{c.ID}, Members: []channel.Member{{GitHubID: id, GitHubScope: host, RunAs: models.BootstrapUserID}}}}}}, true)
		return err
	}
	require.Error(t, bind(256, "enterprise.example.org"))
	require.Error(t, bind(257, "github.com"))
	require.NoError(t, bind(256, "github.com"))
	require.Contains(t, nativePolicy(t, ctx, db, other.ID, "github").Accounts[0].Values[key].Members, channel.Member{ID: "@jim", GitHubID: 256, GitHubScope: "github.com", RunAs: models.BootstrapUserID})
	answer = `{"login":"jim","id":256}`
	assignees, err := env.GitHubAuth.ListAuthorizedInboxAssignees(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, assignees, 2)
	require.Equal(t, "Alice", assignees[0].DisplayName)
	require.Equal(t, "jim", assignees[1].GitHubLogin)
	check := func(login string, want bool) {
		t.Helper()
		ok, err := env.GitHubAuth.IsProjectActorAuthorized(ctx, p.ID, login)
		require.NoError(t, err)
		require.Equal(t, want, ok)
	}
	check("@JIM", true)
	t.Run("PR feedback skips mismatched identities without blocking later comments", func(t *testing.T) {
		// No authenticated reviewer mapping is required, but the saved ID still applies.
		task := &models.Task{ProjectID: p.ID, Title: "Review changes", Category: models.CategoryActive, Status: models.StatusPending}
		require.NoError(t, env.Tasks.Create(ctx, task))
		require.NoError(t, env.TaskPullRequests.Upsert(ctx, &models.TaskPullRequest{TaskID: task.ID, PRNumber: 42, PRURL: "https://github.com/acme/app/pull/42", PRState: "open"}))
		provider := &fakePRFeedbackProvider{items: []GitHubPullRequestFeedback{
			{ID: "wrong", Kind: "issue_comment", AuthorLogin: "jim", AuthorUserID: 257, Body: "Wrong account"},
			{ID: "missing", Kind: "review", AuthorLogin: "Jim", Body: "No ID"},
			{ID: "valid", Kind: "review_comment", AuthorLogin: "JIM", AuthorUserID: 256, Body: "Correct account"},
			{ID: "later", Kind: "issue_comment", AuthorLogin: "alice", AuthorUserID: 7, Body: "Another reviewer"},
		}}
		forwarder := NewGitHubPRFeedbackForwarder(provider, env.TaskPullRequests, env.GitHubPRFeedback, env.GitHubAuth)
		repo := &GitHubRepoRef{Owner: "acme", Name: "app", FullName: "acme/app"}
		result, err := forwarder.ForwardAuthorizedFeedback(ctx, p.ID, repo)
		require.NoError(t, err)
		require.Equal(t, 2, result.SkippedUnauthorized)
		require.Len(t, result.Forwarded, 2)
		require.Equal(t, "valid", result.Forwarded[0].GitHubID)
		require.Equal(t, "later", result.Forwarded[1].GitHubID)
		retry, err := forwarder.ForwardAuthorizedFeedback(ctx, p.ID, repo)
		require.NoError(t, err)
		require.Equal(t, 2, retry.SkippedUnauthorized)
		require.Equal(t, 2, retry.SkippedDuplicate)
		pending, err := env.ThreadInputs.ListPendingForTask(ctx, task.ID)
		require.NoError(t, err)
		require.Len(t, pending, 2)
	})
	t.Run("assigned issue scans require the saved sender ID", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case req.URL.Path == "/repos/acme/app/issues" && req.URL.Query().Get("assignee") == "Jim":
				_, _ = io.WriteString(w, `[
					{"number":1,"assignees":[{"login":"jim","id":257},{"login":"other","id":256}]},
					{"number":2,"assignees":[{"login":"jim"}]},
					{"number":3,"assignees":[]},
					{"number":4,"assignees":[{"login":"alice","id":7},{"login":"JiM","id":256}]}
				]`)
			case strings.HasSuffix(req.URL.Path, "/timeline"):
				_, _ = io.WriteString(w, `[{"source":{"issue":{"number":42,"html_url":"https://github.com/acme/app/pull/42","pull_request":{}}}}]`)
			default:
				t.Errorf("unexpected GitHub request %s", req.URL)
				http.NotFound(w, req)
			}
		}))
		defer server.Close()
		handlers := buildGitHubIssueRuntimeHandlers(githubIssueRuntimeOptions{
			ProjectID: p.ID, ProjectRepo: env.Projects, GitHubAuthRepo: env.GitHubAuth, GitHub: newPATGitHubService(t, server.URL),
		})
		core := NewGitHubIssueActionCore(nil, env.GitHubAuth, p.ID, nil, func(context.Context, string) (*GitHubRepoRef, error) {
			return &GitHubRepoRef{HTMLURL: "https://git.example.org/acme/app"}, nil
		})
		_, _, err := core.listAssignedIssues(ctx, GitHubIssueActionRequest{Assignee: "jim"})
		require.ErrorContains(t, err, "not authorized for this server")
		for _, tool := range []string{"github_list_assigned_issues", "github_list_assigned_issues_with_prs"} {
			t.Run(tool, func(t *testing.T) {
				out, err := handlers[tool](ctx, json.RawMessage(`{"assignee":"@Jim","repo_url":"https://github.com/acme/app","limit":1}`))
				require.NoError(t, err)
				var result struct {
					Total  int
					Issues []GitHubIssue
					Items  []GitHubIssueWithPullRequest
				}
				require.NoError(t, json.Unmarshal([]byte(out), &result))
				require.Equal(t, 1, result.Total, out)
				if tool == "github_list_assigned_issues" {
					require.Len(t, result.Issues, 1)
					require.Equal(t, 4, result.Issues[0].Number)
				} else {
					require.Len(t, result.Items, 1)
					require.Equal(t, 4, result.Items[0].Issue.Number)
				}
			})
		}
	})
	check("other", false)
	change := channel.Edit{Field: key, Op: "mode", IDs: []string{c.ID}, Mode: "off"}
	apply(true, change)
	check("jim", false)
	check("alice", false)
	change.Mode = "all"
	apply(true, change)
	check("other", true)
	change.Mode = ""
	change.Op = "defaults"
	apply(true, change)
	check("jim", true)
	check("other", false)
	change.Op = "remove"
	change.Members = []channel.Member{{ID: "alice"}}
	apply(true, change)
	check("alice", false)
	change.Op = "reset_list"
	change.Members = nil
	apply(true, change)
	check("alice", true)
	// A second assignment changes the expected version. An explicit bulk
	// replacement must be confirmed and validate against both credentials.
	require.NoError(t, g.SaveGitHubChannel(ctx, GitHubChannel{Name: "QA", Mode: "pat"}, "second", false))
	var second string
	for _, account := range g.GitHubChannels(ctx, p.ID) {
		if account.Name == "QA" {
			second = account.ID
		}
	}
	require.NotEmpty(t, second)
	require.NoError(t, db.Assign(ctx, p.ID, second, true, false, 0))
	_, err = edit(true, add)
	require.ErrorIs(t, err, channel.ErrConflict)
	require.Len(t, apply(false).Accounts, 2)
	bulk := add
	bulk.IDs = []string{c.ID, second}
	bulk.Op = "replace"
	_, err = edit(true, bulk)
	require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	bulk.Confirm = true
	result := apply(true, bulk)
	for _, account := range result.Accounts {
		require.Equal(t, 1, account.Values[key].Count)
		require.False(t, account.Values[key].InheritsList)
	}
	check("alice", false)
	apply(true, channel.Edit{IDs: bulk.IDs, Field: key, Op: "defaults"})
	check("alice", true)
	r.native.db.SetEmailAuthOff(true)
	require.False(t, apply(false).RequireRunAs)
	_, err = edit(true, add)
	require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	add.Members[0].RunAs = ""
	add.Op = "replace"
	apply(true, add)
	check("jim", true)
	check("alice", false)
	_, err = env.GitHubAuth.ResolveReviewerIdentity(ctx, p.ID, "github.com", 256, "jim")
	require.Error(t, err)
}
