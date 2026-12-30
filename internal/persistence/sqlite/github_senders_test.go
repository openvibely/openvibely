package sqlite

import (
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestGitHubSenderUpgradeAndFeedback(t *testing.T) {
	db := testutil.NewTestDB(t)
	s := NewChannelStore(db)
	owner := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	owner = models.WithRequiredReviewerIdentity(owner)
	auth := NewGitHubAuthRepo(db)
	c := channel.Connection{ID: "named", OwnerKind: "user", OwnerID: models.BootstrapUserID, Provider: "github", Account: "pat:1", Scope: "github.com", Config: `{"API":"https://api.github.com","Named":1}`, Enabled: true}
	require.NoError(t, s.SaveGitHubCredential(owner, persistence.GitHubCredential{Connection: c, Default: true, Secret: "synthetic"}))
	require.NoError(t, s.Assign(owner, "default", c.ID, true, true, 0))
	for _, login := range []string{"reviewer", "unmapped"} {
		require.NoError(t, auth.UpsertAuthorizedActor(owner, &models.GitHubAuthorizedActor{GitHubLogin: login}))
	}
	bindTestGitHubReviewer(t, db, "default", "reviewer", models.BootstrapUserID)
	checkAssignee := func(login string, wantID int64, wantHost string, wantOK bool) {
		t.Helper()
		id, host, ok, err := auth.ResolveInboxAssignee(owner, "default", login)
		require.NoError(t, err)
		require.Equal(t, wantOK, ok)
		require.Equal(t, wantID, id)
		require.Equal(t, wantHost, host)
	}
	checkAssignee("@Reviewer", 123, "github.com", true)
	checkAssignee("unmapped", 0, "", true)
	checkAssignee("another", 0, "", false)
	legacyID := int64(456)
	require.NoError(t, auth.UpsertAuthorizedActor(owner, &models.GitHubAuthorizedActor{GitHubLogin: "unmapped", GitHubUserID: &legacyID}))
	checkAssignee("unmapped", legacyID, "", true)
	version := ""
	save := func(edits ...channel.Edit) channel.Snapshot {
		t.Helper()
		rows, err := s.Permissions(owner, "default", []channel.Changes{{Provider: "github", Version: version, Edits: edits}}, len(edits) > 0)
		require.NoError(t, err)
		version = rows[0].Version
		return rows[0]
	}
	row := save()
	require.Equal(t, []channel.Member{{ID: "@reviewer", GitHubID: 123, GitHubScope: "github.com", RunAs: models.BootstrapUserID}, {ID: "@unmapped"}}, row.Defaults[githubSenderField].Members)
	mode := func(m string) {
		t.Helper()
		save(channel.Edit{IDs: []string{c.ID}, Field: githubSenderField, Op: "mode", Mode: m})
	}
	task := createThreadInputTask(t, owner, db, "default")
	agent := createThreadInputLLMConfig(t, owner, db)
	source := &models.Execution{TaskID: task.ID, Status: models.ExecCompleted}
	require.NoError(t, NewExecutionRepo(db).Create(owner, source))
	admission := models.WithGitHubFeedbackExecution(owner, models.GitHubFeedbackExecution{TaskID: task.ID, ExecutionID: source.ID, RequireIdentity: true})
	pr := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 42, PRURL: "https://github.com/example/repo/pull/42"}
	require.NoError(t, NewTaskPullRequestRepo(db).Upsert(owner, pr))
	f := &models.GitHubPRFeedbackForwarded{TaskPullRequestID: pr.ID, TaskID: task.ID, RepoFullName: "example/repo", PRNumber: 42, FeedbackKind: "review", GitHubID: "review", AuthorLogin: "reviewer", AuthorUserID: 123, ProviderHost: "github.com", CreatedAt: time.Now()}
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, Content: "revise", AgentConfigID: agent.ID}
	repo := NewGitHubPRFeedbackRepo(db)
	mode("all")
	checkAssignee("unmapped", legacyID, "", true)
	checkAssignee("reviewer", 123, "github.com", true)
	checkAssignee("another", 0, "", true)
	for _, login := range []string{"unmapped", "another"} {
		f.AuthorLogin = login
		_, err := repo.RecordForwardedAndQueue(admission, f, input)
		require.ErrorIs(t, err, persistence.ErrProjectDenied)
	}
	f.AuthorLogin = "reviewer"
	f.AuthorUserID = 124
	_, err := repo.RecordForwardedAndQueue(admission, f, input)
	require.ErrorIs(t, err, persistence.ErrGitHubReviewerMismatch)
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	f.AuthorUserID = 123
	f.ProviderHost = "different.example"
	_, err = repo.RecordForwardedAndQueue(admission, f, input)
	require.ErrorIs(t, err, persistence.ErrGitHubReviewerMismatch)
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	f.ProviderHost = "github.com"
	recorded, err := repo.RecordForwardedAndQueue(admission, f, input)
	require.NoError(t, err)
	require.True(t, recorded)
	require.NoError(t, NewTaskRepo(db, nil).UpdateStatus(owner, task.ID, models.StatusCompleted))
	execution := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, IsFollowup: true}
	inputs := NewThreadInputRepo(db)
	mode("off")
	checkAssignee("reviewer", 0, "", false)
	require.ErrorIs(t, inputs.ClaimQueuedForTaskExecution(owner, input.ID, execution), persistence.ErrProjectDenied)
	mode("list")
	execution.ID = ""
	require.NoError(t, inputs.ClaimQueuedForTaskExecution(owner, input.ID, execution))
	require.NoError(t, NewRunIdentityRepo(db).CheckExecutionGoal(owner, execution.ID, task.ID))
	save(channel.Edit{IDs: []string{""}, Field: githubSenderField, Op: "remove", Members: []channel.Member{{ID: "reviewer"}, {ID: "unmapped"}}})
	require.ErrorIs(t, NewRunIdentityRepo(db).CheckExecutionGoal(owner, execution.ID, task.ID), persistence.ErrProjectDenied)
	allowed, err := auth.IsProjectActorAuthorized(owner, "default", "reviewer")
	require.NoError(t, err)
	require.False(t, allowed)
	other := createThreadInputProject(t, t.Context(), db).ID
	allowed, err = auth.IsProjectActorAuthorized(owner, other, "reviewer")
	require.NoError(t, err)
	require.True(t, allowed)
	_, err = auth.ResolveReviewerIdentity(owner, other, "github.com", 123, "reviewer")
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	forged := channel.Edit{Field: githubSenderField, IDs: []string{c.ID}, Op: "add", Members: row.Defaults[githubSenderField].Members[:1]}
	_, err = s.Permissions(owner, "default", []channel.Changes{{Provider: "github", Version: version, Edits: []channel.Edit{forged}}}, true)
	require.ErrorIs(t, err, channel.ErrInvalidPolicy)
}

// With login disabled there is no Run as binding to recheck. The GitHub
// account that authored the comment must still match the current sender.
func TestQueuedGitHubFeedbackRechecksAccountWithoutRunAs(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	s := NewChannelStore(db)
	c := channel.Connection{ID: "named", OwnerKind: "user", OwnerID: models.BootstrapUserID, Provider: "github", Account: "pat:1", Scope: "github.com", Config: `{"API":"https://api.github.com","Named":1}`, Enabled: true}
	require.NoError(t, s.SaveGitHubCredential(ctx, persistence.GitHubCredential{Connection: c, Default: true, Secret: "synthetic"}))
	require.NoError(t, s.Assign(ctx, "default", c.ID, true, true, 0))
	setReviewer := func(uid int64) {
		t.Helper()
		rows, err := s.Permissions(ctx, "default", []channel.Changes{{Provider: "github"}}, false)
		require.NoError(t, err)
		lookup := channel.GitHubLookup{Connection: c.ID, Revision: rows[0].Accounts[0].Revision, Login: "reviewer"}
		verified := channel.WithGitHubLookups(ctx, map[channel.GitHubLookup]int64{lookup: uid})
		_, err = s.Permissions(verified, "default", []channel.Changes{{Provider: "github", Version: rows[0].Version, Edits: []channel.Edit{
			{Field: githubSenderField, IDs: []string{c.ID}, Op: "replace", Members: []channel.Member{{ID: "@reviewer"}}, Confirm: true},
			{Field: githubSenderField, IDs: []string{c.ID}, Op: "mode", Mode: "list"},
		}}}, true)
		require.NoError(t, err)
	}
	setReviewer(123)
	task := createThreadInputTask(t, ctx, db, "default")
	agent := createThreadInputLLMConfig(t, ctx, db)
	pr := &models.TaskPullRequest{TaskID: task.ID, PRNumber: 42, PRURL: "https://github.com/example/repo/pull/42"}
	require.NoError(t, NewTaskPullRequestRepo(db).Upsert(ctx, pr))
	feedback := &models.GitHubPRFeedbackForwarded{TaskPullRequestID: pr.ID, TaskID: task.ID, RepoFullName: "example/repo", PRNumber: 42, FeedbackKind: "review", GitHubID: "review", AuthorLogin: "Reviewer", AuthorUserID: 123, ProviderHost: "GitHub.com", CreatedAt: time.Now()}
	input := &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: task.ID, Content: "revise", AgentConfigID: agent.ID}
	recorded, err := NewGitHubPRFeedbackRepo(db).RecordForwardedAndQueue(ctx, feedback, input)
	require.NoError(t, err)
	require.True(t, recorded)
	require.NoError(t, NewTaskRepo(db, nil).UpdateStatus(ctx, task.ID, models.StatusCompleted))
	_, err = db.Exec(`DELETE FROM task_pull_requests WHERE id=?`, pr.ID)
	require.NoError(t, err)
	inputs := NewThreadInputRepo(db)
	execution := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, IsFollowup: true}
	setReviewer(456)
	require.ErrorIs(t, inputs.ClaimQueuedForTaskExecution(ctx, input.ID, execution), persistence.ErrProjectDenied)
	setReviewer(123)
	execution.ID = ""
	require.NoError(t, inputs.ClaimQueuedForTaskExecution(ctx, input.ID, execution))
	checks := NewRunIdentityRepo(db)
	require.NoError(t, checks.CheckExecutionGoal(ctx, execution.ID, task.ID))
	setReviewer(456)
	require.ErrorIs(t, checks.CheckExecutionGoal(ctx, execution.ID, task.ID), persistence.ErrProjectDenied)
}
