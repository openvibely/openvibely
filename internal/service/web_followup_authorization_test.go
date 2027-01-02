package service

import (
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestManagedWebFollowupRecoveryAndGit(t *testing.T) {
	env := teststores.New(t)
	ctx := t.Context()
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	bob := discordTestMember(t, env, "bob")
	actor := models.WithPrincipal(ctx, models.Principal{UserID: bob, OrgID: models.DefaultOrgID})
	c := channel.Connection{Provider: "discord", ID: "fixture-discord", Account: "42", Scope: "discord", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "channel_bots"}
	db := env.ChannelConnections
	require.NoError(t, db.Save(owner, c, 0))
	require.NoError(t, db.Assign(owner, "default", c.ID, true, false, 0))
	o, err := db.Resolve(owner, "default", c.Provider, c.ID)
	require.NoError(t, err)
	o.Principal, o.Sender, o.TargetKind, o.Conversation, o.AdmissionTarget = models.BootstrapUserID, "17", "channel", "99", "99"
	nativePolicy(t, owner, db, "default", c.Provider, channel.Edit{IDs: []string{c.ID}, Field: "inbound.sender", Op: "mode", Mode: "all", RunAs: o.Principal}, nativeMode("inbound.channel", "all"))
	task := models.Task{Title: "Managed task", ProjectID: o.Project, Category: models.CategoryActive, Status: models.StatusCompleted}
	require.NoError(t, env.Tasks.Create(persistence.WithFollowupOrigin(owner, o), &task))
	require.Equal(t, c.Provider, task.CreatedVia)
	worker := NewWorkerService(nil, 1, env.Projects)
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, env.ProjectAccess, false)
	_, err = worker.runPrincipalContext(ctx, task)
	require.NoError(t, err)
	nativePolicy(t, owner, db, "default", c.Provider, nativeMode("inbound.channel", "off"))
	_, err = worker.runPrincipalContext(ctx, task)
	require.ErrorIs(t, err, authz.ErrDenied)
	_, err = worker.authorizeSubmission(actor, task)
	require.ErrorIs(t, err, authz.ErrDenied)

	// A missing channel snapshot cannot turn an unrelated execution into web work.
	unknown := models.Execution{TaskID: task.ID, IsFollowup: true, Status: models.ExecCompleted}
	require.NoError(t, env.Executions.Create(actor, &unknown))
	_, err = worker.executionPrincipalContext(ctx, task, unknown.ID)
	require.ErrorIs(t, err, authz.ErrDenied)
	in := models.ThreadInput{TaskID: task.ID, Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, Source: models.TaskOriginWeb, Content: "from Bob"}
	run := models.Execution{TaskID: task.ID, IsFollowup: true, PromptSent: in.Content}
	started, err := env.Executions.CreateDirectTaskFollowupOrQueue(actor, &run, &in)
	require.NoError(t, err)
	require.True(t, started)
	recovered, err := worker.executionPrincipalContext(ctx, task, run.ID)
	require.NoError(t, err)
	p, ok := models.PrincipalFromContext(recovered)
	require.True(t, ok)
	require.Equal(t, bob, p.UserID)
	opts := githubIssueRuntimeOptions{TaskID: task.ID, ExecutionID: run.ID, WorkerSvc: worker, TaskRepo: env.Tasks, ProjectID: task.ProjectID}
	_, err = authorizeGitHubRuntime(recovered, opts, authz.Edit)
	require.NoError(t, err)
	_, err = authorizeGitHubRuntime(recovered, opts, authz.Manage)
	require.ErrorIs(t, err, authz.ErrDenied)
	_, err = authorizeGitHubRuntime(owner, opts, authz.Edit)
	require.ErrorIs(t, err, authz.ErrDenied)
	git := &GitHubService{}
	git.SetGitRunIdentities(env.RunIdentities)
	deferred, err := git.TaskGitContext(ctx, task.ID, run.ID)
	require.NoError(t, err)
	p, ok = models.PrincipalFromContext(deferred)
	require.True(t, ok)
	require.Equal(t, bob, p.UserID)
	_, err = git.TaskGitContext(owner, task.ID, run.ID)
	require.ErrorIs(t, err, authz.ErrDenied)
	require.NoError(t, env.ProjectAccess.SetMember(owner, models.BootstrapUserID, "default", bob, "viewer"))
	require.ErrorIs(t, checkTaskGitGrant(deferred), authz.ErrDenied)
	_, err = authorizeGitHubRuntime(recovered, opts, authz.Edit)
	require.ErrorIs(t, err, authz.ErrDenied)
	_, err = worker.executionPrincipalContext(ctx, task, run.ID)
	require.ErrorIs(t, err, authz.ErrDenied)
}

func TestManagedChannelFollowupRecoveryAndGit(t *testing.T) {
	env := teststores.New(t)
	ctx := t.Context()
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	bob := discordTestMember(t, env, "bob")
	actor := models.WithPrincipal(ctx, models.Principal{UserID: bob, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	bind := func(id, user string) channel.Origin {
		c := channel.Connection{Provider: "discord", ID: "fixture-" + id, Account: id, Scope: "discord", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "channel_bots"}
		require.NoError(t, db.Save(owner, c, 0))
		require.NoError(t, db.Assign(owner, "default", c.ID, true, false, 0))
		o, err := db.Resolve(owner, "default", c.Provider, c.ID)
		require.NoError(t, err)
		o.Principal, o.Sender, o.TargetKind, o.Conversation, o.AdmissionTarget = user, "17"+id, "channel", "99", "99"
		nativePolicy(t, owner, db, "default", c.Provider, channel.Edit{IDs: []string{c.ID}, Field: "inbound.sender", Op: "mode", Mode: "all", RunAs: user}, channel.Edit{IDs: []string{c.ID}, Field: "inbound.channel", Op: "mode", Mode: "all"})
		return o
	}
	original, caller := bind("42", models.BootstrapUserID), bind("43", bob)
	task := models.Task{Title: "Managed task", ProjectID: original.Project, Category: models.CategoryActive, Status: models.StatusCompleted}
	require.NoError(t, env.Tasks.Create(persistence.WithFollowupOrigin(owner, original), &task))
	in := models.ThreadInput{TaskID: task.ID, Scope: models.ThreadInputScopeTask, ProjectID: task.ProjectID, Source: caller.Provider, ConnectionID: caller.ConnectionID, DiscordUserID: caller.Sender, Content: "from Bob"}
	run := models.Execution{TaskID: task.ID, IsFollowup: true, PromptSent: in.Content}
	started, err := env.Executions.CreateDirectTaskFollowupOrQueue(persistence.WithFollowupOrigin(actor, caller), &run, &in)
	require.NoError(t, err)
	require.True(t, started)
	worker := NewWorkerService(nil, 1, env.Projects)
	worker.SetRunAuthorization(env.RunIdentities, env.Organizations, env.ProjectAccess, false)
	recovered, err := worker.executionPrincipalContext(ctx, task, run.ID)
	require.NoError(t, err)
	p, ok := models.PrincipalFromContext(recovered)
	require.True(t, ok)
	require.Equal(t, bob, p.UserID)
	opts := githubIssueRuntimeOptions{TaskID: task.ID, ExecutionID: run.ID, WorkerSvc: worker, TaskRepo: env.Tasks, ProjectID: task.ProjectID}
	_, err = authorizeGitHubRuntime(recovered, opts, authz.Edit)
	require.NoError(t, err)
	_, err = authorizeGitHubRuntime(owner, opts, authz.Edit)
	require.ErrorIs(t, err, authz.ErrDenied)
	nativePolicy(t, owner, db, "default", caller.Provider, channel.Edit{IDs: []string{caller.ConnectionID}, Field: "inbound.channel", Op: "mode", Mode: "off"})
	_, err = worker.executionPrincipalContext(ctx, task, run.ID)
	require.ErrorIs(t, err, authz.ErrDenied)
	_, err = authorizeGitHubRuntime(recovered, opts, authz.Edit)
	require.ErrorIs(t, err, authz.ErrDenied)
}
