package sqlite

import (
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

func TestEmailDelegationDatabaseFailureIsRetryable(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	s := NewChannelStore(db)
	c := channel.Connection{ID: "fixture-mail", Provider: "email", Account: "team@example.org", Scope: "imap.example.org", CredentialRef: "channel_mailboxes", Enabled: true, OwnerKind: "organization", OwnerID: models.DefaultOrgID}
	require.NoError(t, s.Save(ctx, c, 0))
	require.NoError(t, s.Assign(ctx, "default", c.ID, true, false, 0))
	snap, err := s.Permissions(ctx, "default", []channel.Changes{{Provider: "email"}}, false)
	require.NoError(t, err)
	_, err = s.Permissions(ctx, "default", []channel.Changes{{Provider: "email", Version: snap[0].Version, Edits: []channel.Edit{{IDs: []string{c.ID}, Field: "inbound.sender", Op: "mode", Mode: "all", RunAs: models.BootstrapUserID}}}}, true)
	require.NoError(t, err)
	o, err := s.Resolve(ctx, "default", "email", c.ID)
	require.NoError(t, err)
	o.Principal, o.Sender, o.EmailVerified = models.BootstrapUserID, "sender@example.org", true
	o.TargetKind, o.AdmissionTarget, o.Conversation = "email", o.Sender, o.Sender
	actor := persistence.WithFollowupOrigin(ctx, o)
	task := &models.Task{Title: "Email retry", ProjectID: "default", Category: models.CategoryActive, Status: models.StatusCompleted}
	require.NoError(t, NewTaskRepo(db, nil).Create(actor, task))
	model := createThreadInputLLMConfig(t, ctx, db)
	in := models.ThreadInput{TaskID: task.ID, ProjectID: task.ProjectID, AgentConfigID: model.ID, Scope: models.ThreadInputScopeTask, Source: "email", ConnectionID: c.ID, EmailFrom: o.Sender, Content: "retry me"}
	inputs := NewThreadInputRepo(db)
	require.NoError(t, inputs.CreateQueued(actor, &in))
	identities := NewRunIdentityRepo(db)
	queued := persistence.WithFollowupCheck(ctx, persistence.FollowupCheck{InputID: in.ID})
	require.NoError(t, identities.RequireChannelTaskProvenance(queued, task.ID))
	require.NoError(t, identities.RequireChannelTaskProvenance(ctx, task.ID))
	_, err = db.Exec(`ALTER TABLE channel_permissions RENAME TO temporarily_unavailable`)
	require.NoError(t, err)
	err = identities.RequireChannelTaskProvenance(queued, task.ID)
	require.ErrorContains(t, err, "channel_permissions")
	require.NotErrorIs(t, err, persistence.ErrProjectDenied)
	err = identities.RequireChannelTaskProvenance(ctx, task.ID)
	require.ErrorContains(t, err, "channel_permissions")
	require.NotErrorIs(t, err, persistence.ErrProjectDenied)
	exec := models.Execution{TaskID: task.ID, AgentConfigID: model.ID, IsFollowup: true}
	err = inputs.ClaimQueuedForTaskExecution(ctx, in.ID, &exec)
	require.ErrorContains(t, err, "channel_permissions")
	require.NotErrorIs(t, err, persistence.ErrProjectDenied)
	pending, err := inputs.GetByID(ctx, in.ID)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputPending, pending.InputStatus)
	_, err = db.Exec(`ALTER TABLE temporarily_unavailable RENAME TO channel_permissions`)
	require.NoError(t, err)
	require.NoError(t, identities.RequireChannelTaskProvenance(ctx, task.ID))
	require.NoError(t, inputs.ClaimQueuedForTaskExecution(ctx, in.ID, &exec))
	require.NoError(t, identities.CheckExecutionGoal(ctx, exec.ID, task.ID))
	saved, err := savedWebFollowup(ctx, db, task.ID, exec.ID)
	require.NoError(t, err)
	require.False(t, saved)
	c.Enabled = false
	require.NoError(t, s.Save(ctx, c, o.Revision))
	require.ErrorIs(t, identities.CheckExecutionGoal(ctx, exec.ID, task.ID), persistence.ErrProjectDenied)
	require.ErrorIs(t, identities.RequireChannelTaskProvenance(persistence.WithFollowupCheck(ctx, persistence.FollowupCheck{ExecutionID: exec.ID, AllowWeb: true}), task.ID), persistence.ErrProjectDenied)
}

func TestManagedXFollowupRetry(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('bob','bob'); INSERT INTO org_memberships VALUES('default','bob','member'); INSERT INTO project_members VALUES('default','bob','editor')`)
	require.NoError(t, err)
	bob := models.WithPrincipal(t.Context(), models.Principal{UserID: "bob", OrgID: models.DefaultOrgID})
	s := NewChannelStore(db)
	c := channel.Connection{ID: "fixture-x", Scope: "fixture", Account: "42", OwnerID: models.DefaultOrgID, Config: `{"Intake":true,"AutomationConsent":true,"Scopes":["tweet.read"]}`}
	require.NoError(t, s.XCommit(ctx, "default", persistence.XGrant{C: c, App: []byte("fixture"), Token: []byte("fixture"), AppCap: 5, Cap: 3, Estimate: 1}, false, false))
	o, err := s.Resolve(ctx, "default", "x", c.ID)
	require.NoError(t, err)
	o.Principal, o.Sender, o.TargetKind, o.AdmissionTarget, o.Parent, o.Conversation = models.BootstrapUserID, "17", "account", c.Account, "111", "110"
	user := &models.XAuthorizedUser{ProjectID: o.Project, XUserID: o.Sender, ApplicationUserID: o.Principal}
	require.NoError(t, NewXAuthRepo(db).Create(ctx, user))
	require.NoError(t, s.RecordMember(ctx, o, "inbound.account", channel.Member{ID: o.Account}, false))
	require.NoError(t, s.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: o.Sender, RunAs: o.Principal}, false))
	snap, err := s.Permissions(ctx, o.Project, []channel.Changes{{Provider: "x"}}, false)
	require.NoError(t, err)
	_, err = s.Permissions(ctx, o.Project, []channel.Changes{{Provider: "x", Version: snap[0].Version, Edits: []channel.Edit{
		{IDs: []string{c.ID}, Field: "inbound.sender", Op: "mode", Mode: "all"},
		{IDs: []string{c.ID}, Field: "inbound.account", Op: "mode", Mode: "all"},
	}}}, true)
	require.NoError(t, err)
	task := models.Task{Title: "X follow-up", CreatedVia: "x", ProjectID: o.Project, Category: models.CategoryActive, Status: models.StatusCompleted}
	require.NoError(t, NewTaskRepo(db, nil).Create(ctx, &task))
	require.NoError(t, rememberChannel(ctx, db, "task", task.ID, o))
	execs := NewExecutionRepo(db)
	failed := models.Execution{TaskID: task.ID, IsFollowup: true, Status: models.ExecFailed, PromptSent: "from X"}
	require.NoError(t, execs.Create(ctx, &failed))
	require.NoError(t, rememberChannel(ctx, db, "execution", failed.ID, o))
	identities := NewRunIdentityRepo(db)
	require.NoError(t, identities.CheckExecutionGoal(ctx, failed.ID, task.ID))
	require.ErrorIs(t, identities.CheckExecutionGoal(bob, failed.ID, task.ID), persistence.ErrProjectDenied)
	model := createThreadInputLLMConfig(t, ctx, db)
	retry := models.ThreadInput{ProjectID: task.ProjectID, TaskID: task.ID, Scope: models.ThreadInputScopeTask, Source: models.TaskOriginWeb, AgentConfigID: model.ID, RetrySourceExecutionID: failed.ID, Content: failed.PromptSent}
	run := models.Execution{TaskID: task.ID, IsFollowup: true, AgentConfigID: model.ID}
	_, err = execs.CreateDirectTaskFollowupOrQueue(bob, &run, &retry)
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	inputs := NewThreadInputRepo(db)
	require.NoError(t, inputs.CreateQueued(ctx, &retry))
	require.NoError(t, requireInputProvenance(ctx, db, retry.ID))
	require.NoError(t, s.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: o.Sender, RunAs: o.Principal}, true))
	require.ErrorIs(t, identities.CheckExecutionGoal(ctx, failed.ID, task.ID), persistence.ErrProjectDenied)
	require.ErrorIs(t, inputs.ClaimQueuedForTaskExecution(ctx, retry.ID, &run), persistence.ErrProjectDenied)
}
