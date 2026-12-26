package service

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

type issueReviewFixture struct {
	channelFixture
	create func(channel.Action) channel.Result
}

func (f *issueReviewFixture) Send(_ context.Context, a channel.Action) channel.Result {
	return f.create(a)
}

func TestAutomationGitHubIssueCreationChannelReview(t *testing.T) {
	for _, modes := range [][2]string{{"ask", "allow"}, {"allow", "ask"}, {"ask", "ask"}, {"allow", "allow"}} {
		t.Run("create_"+modes[0]+"_labels_"+modes[1], func(t *testing.T) {
			testIssueCreationReview(t, modes[0], modes[1])
		})
	}
}

func testIssueCreationReview(t *testing.T, createMode, labelMode string) {
	gh := &GitHubService{}
	f, causal, create := newAutomationGitHubIssueDedupHarness(t, gh)
	actor := models.Principal{UserID: models.BootstrapUserID}
	ctx := models.WithPrincipal(t.Context(), actor)
	project := f.project.ID
	store := f.stores.ChannelConnections
	r := NewChannelMessageRouter(f.stores.ChannelTargets, f.stores.Settings)
	gh.SetChannelMessageRouter(r)
	m := channel.NewManager(1, store)
	defer m.Shutdown(ctx)
	r.ConfigureConnections(store, m, store.Authorize)
	r.SetIssueAutomations(f.repo)
	c := channel.Connection{ID: "gh", Provider: "github", Scope: "github.com", Account: "42", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
	require.NoError(t, store.Save(ctx, c, 0))
	require.NoError(t, store.Assign(ctx, project, c.ID, true, false, 0))
	started := make(chan channel.Generation, 1)
	fingerprint := githubIssueDedupFingerprint("Example")
	writes := 0
	var failure *channel.Result
	attempts := 0
	m.Register("github", func(context.Context, channel.Connection) (channel.Runtime, error) {
		return &issueReviewFixture{channelFixture{c, started, nil}, func(a channel.Action) channel.Result {
			if a.Subject == "GetIssue" {
				return channel.Result{OK: true, Data: []byte(`{"Number":42,"Labels":["bug"]}`)}
			}
			require.Equal(t, "CreateIssue", a.Subject)
			require.Contains(t, a.Body, `"Labels":["bug"]`)
			require.Contains(t, a.Body, `"EnsureLabels":true`)
			require.Equal(t, "dispatched", f.issueClaim(t, fingerprint).MutationState)
			attempts++
			if failure != nil {
				return *failure
			}
			writes++
			return channel.Result{OK: true, Data: []byte(`{"Number":42,"Labels":["bug"]}`)}
		}}, nil
	})
	require.NoError(t, r.ReloadConnections(ctx))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture did not start")
	}
	change := channel.Changes{Provider: "github"}
	view, err := store.Permissions(ctx, project, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = view[0].Version
	for field, mode := range map[string]string{"actions.read": "allow", "actions.labels": labelMode, "actions.create_issue": createMode, "outbound.repository": "all"} {
		change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: field, Op: "mode", Mode: mode})
	}
	_, err = store.Permissions(ctx, project, []channel.Changes{change}, true)
	require.NoError(t, err)
	input := json.RawMessage(`{"title":"Example","body":"body"}`)
	request := func(occurrence string) string {
		t.Helper()
		_, err := create(models.WithPrincipal(causal(occurrence), actor), input)
		require.ErrorIs(t, err, channel.ErrReview)
		require.Zero(t, writes)
		claims, err := f.stores.Fixtures.GitHubIssueClaims(ctx, project, "example/runtime", fingerprint)
		require.NoError(t, err)
		require.Empty(t, claims)
		alerts, err := f.stores.Alerts.ListByProject(ctx, project, 20)
		require.NoError(t, err)
		for _, a := range alerts {
			if a.Title == "Review github create_issue" && a.DecisionState == models.AlertDecisionPending {
				return a.ID
			}
		}
		t.Fatal("missing review")
		return ""
	}
	for i, tc := range []struct {
		name   string
		result channel.Result
		retry  bool
	}{
		{"unknown", channel.Result{}, false},
		{"receipt", channel.Result{SafeToRetry: true, MessageID: "42"}, false},
		{"issue response", channel.Result{SafeToRetry: true, Data: []byte(`{"Number":42}`)}, false},
		{"blocked", channel.Result{Blocked: true}, true},
		{"retryable", channel.Result{SafeToRetry: true}, true},
	} {
		fingerprint = githubIssueDedupFingerprint(tc.name)
		input = json.RawMessage(`{"title":"` + tc.name + `","body":"body"}`)
		failure = &tc.result
		if createMode == "allow" && labelMode == "allow" {
			_, err = create(models.WithPrincipal(causal(tc.name), actor), input)
			require.Error(t, err)
		} else {
			_, err = r.ReviewChannelAction(ctx, project, request(tc.name), "approved")
			require.NoError(t, err)
		}
		claims, err := f.stores.Fixtures.GitHubIssueClaims(ctx, project, "example/runtime", fingerprint)
		require.NoError(t, err)
		require.Equal(t, i+1, attempts, tc.name)
		if tc.retry {
			require.Empty(t, claims, tc.name)
		} else {
			require.Len(t, claims, 1, tc.name)
			require.Equal(t, "dispatched", f.issueClaim(t, fingerprint).MutationState)
		}
	}
	// Retry the same title after a confirmed failure.
	failure = nil
	if createMode == "allow" && labelMode == "allow" {
		_, err = create(models.WithPrincipal(causal("retry"), actor), input)
		require.NoError(t, err)
		require.Equal(t, 1, writes)
		return
	}
	_, err = r.ReviewChannelAction(ctx, project, request("first"), "rejected")
	require.NoError(t, err)
	id := request("retry")
	_, err = r.ReviewChannelAction(ctx, project, id, "approved")
	require.NoError(t, err)
	require.Equal(t, 1, writes)
	claim := f.issueClaim(t, fingerprint)
	require.Equal(t, "completed", claim.MutationState)
	require.Equal(t, 42, *claim.IssueNumber)
	assertAutomationGitHubIssueProjection(t, f, 42, claim.OwnerToken)
	_, err = r.ReviewChannelAction(ctx, project, id, "approved")
	require.Error(t, err)
	require.Equal(t, 1, writes)
	output, err := create(models.WithPrincipal(causal("after-approval"), actor), input)
	require.NoError(t, err)
	require.Contains(t, output, `"reused":true`)
	require.Equal(t, 1, writes)
}
