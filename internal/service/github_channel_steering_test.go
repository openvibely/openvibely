package service

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestGitHubReviewRechecksSteeringParticipants(t *testing.T) {
	env := teststores.New(t)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	bob := discordTestMember(t, env, "bob")
	participant := models.WithPrincipal(t.Context(), models.Principal{UserID: bob, OrgID: models.DefaultOrgID})
	task := &models.Task{ProjectID: "default", Title: "Review issue", Category: models.CategoryActive, Status: models.StatusRunning, Priority: 2}
	require.NoError(t, env.Tasks.Create(owner, task))
	run := &models.Execution{TaskID: task.ID, Status: models.ExecRunning}
	require.NoError(t, env.Executions.Create(owner, run))
	_, err := PostTaskMessage(participant, env.Tasks, task.ProjectID, task.ID, "", "Comment on the issue")
	require.NoError(t, err)
	llm := &LLMService{taskRepo: env.Tasks, threadInputRepo: env.ThreadInputs}
	turn, err := llm.WithTaskMailbox(owner, task.ID, run.ID)
	require.NoError(t, err)
	require.Positive(t, pendingMailID(turn))
	require.NoError(t, AcknowledgeTaskMail(turn))

	db := env.ChannelConnections
	manager := channel.NewManager(1, db)
	defer manager.Shutdown(owner)
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.ConfigureConnections(db, manager, db.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	r.SetSteeringInputs(env.ThreadInputs)
	// Use a shared App because a private PAT precludes cross-user steering.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	require.NoError(t, env.Settings.SetMany(owner, map[string]string{GitHubSettingAppID: "1", GitHubSettingAppSlug: "fixture", GitHubSettingAppPrivateKey: string(keyPEM)}))
	g := NewGitHubService(env.Settings, "", "", "", "")
	g.SetChannelMessageRouter(r)
	r.OpenNative(nil, g, "")
	var writes []string
	g.httpClient = &http.Client{Transport: githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{}`
		switch req.URL.Path {
		case "/app/installations/11":
			body = `{"account":{"login":"org"}}`
		case "/app/installations/11/access_tokens":
			body = `{"token":"simulated"}`
		case "/repos/acme/repo/issues/3/comments":
			require.Equal(t, http.MethodPost, req.Method)
			var comment struct{ Body string }
			require.NoError(t, json.NewDecoder(req.Body).Decode(&comment))
			writes = append(writes, comment.Body)
		default:
			t.Fatalf("unexpected simulated GitHub request %s", req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	require.NoError(t, r.ManageNative(owner, task.ProjectID, NativeChange{Provider: "github", Operation: "save", Installation: "11", Assignment: channel.Assignment{Active: true}}))
	nativePolicy(t, owner, db, task.ProjectID, "github", nativeMode("actions.comment", "ask"), nativeList("", "outbound.repository", "github.com/acme/repo"))
	repo, err := ParseGitHubRepoURL("https://github.com/acme/repo")
	require.NoError(t, err)
	repo.ProjectID = task.ProjectID
	tools := GuardSteeredTools(&llmcontracts.RuntimeTools{Executor: func(ctx context.Context, _ string, input json.RawMessage) (string, bool, bool, error) {
		var text string
		require.NoError(t, json.Unmarshal(input, &text))
		return "", true, false, g.CommentOnIssue(ctx, &repo, 3, text)
	}}, env.ThreadInputs, run.ID)
	request := func(text string) string {
		t.Helper()
		input, err := json.Marshal(text)
		require.NoError(t, err)
		_, _, _, err = tools.Executor(turn, "github_comment_on_issue", input)
		require.ErrorIs(t, err, channel.ErrReview)
		alerts, err := env.Alerts.ListByProject(owner, task.ProjectID, 10)
		require.NoError(t, err)
		for _, alert := range alerts {
			if alert.DecisionState == models.AlertDecisionPending && strings.Contains(alert.Body, text) {
				require.Contains(t, alert.Body, `"ExecutionID": "`+run.ID+`"`)
				return alert.ID
			}
		}
		t.Fatal("missing pending GitHub review")
		return ""
	}
	allowed, revoked := request("permitted comment"), request("revoked comment")
	require.Empty(t, writes)
	require.NoError(t, env.Executions.Complete(owner, run.ID, models.ExecCompleted, "done", "", 0, 0))
	reviewer := context.WithValue(owner, steeredToolKey{}, "different-turn")
	_, err = r.ReviewChannelAction(reviewer, task.ProjectID, allowed, "approved")
	require.NoError(t, err)
	require.Equal(t, []string{"permitted comment"}, writes)
	require.NoError(t, env.ProjectAccess.SetMember(owner, models.BootstrapUserID, task.ProjectID, bob, "viewer"))
	handled, err := r.ReviewChannelAction(reviewer, task.ProjectID, revoked, "approved")
	require.NoError(t, err)
	require.True(t, handled)
	alert, err := env.Alerts.GetByIDForProject(owner, task.ProjectID, revoked)
	require.NoError(t, err)
	require.Contains(t, alert.Message, "blocked")
	require.Equal(t, []string{"permitted comment"}, writes)
}
