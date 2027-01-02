package sqlite

import (
	"context"
	"database/sql"
	"encoding/json"
	"testing"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil"
	"github.com/stretchr/testify/require"
)

type steeringFixture struct {
	db         *sql.DB
	alice, bob context.Context
	task       *models.Task
	run        *models.Execution
	inputs     *ThreadInputRepo
	box        taskMailbox
}

func newSteeringFixture(t *testing.T) *steeringFixture {
	t.Helper()
	db := testutil.NewTestDB(t)
	_, err := db.Exec(`INSERT INTO users(id,username) VALUES('alice','alice'),('bob','bob');
 INSERT INTO org_memberships VALUES('default','alice','member'),('default','bob','member');
 INSERT INTO project_members VALUES('default','alice','editor'),('default','bob','editor');`)
	require.NoError(t, err)
	principal := func(id string) context.Context {
		return models.WithPrincipal(t.Context(), models.Principal{UserID: id, OrgID: models.DefaultOrgID})
	}
	alice, bob := principal("alice"), principal("bob")
	task := createThreadInputTask(t, alice, db, "default")
	run := &models.Execution{TaskID: task.ID, AgentConfigID: createThreadInputLLMConfig(t, alice, db).ID, Status: models.ExecRunning}
	require.NoError(t, NewExecutionRepo(db).Create(alice, run))
	return &steeringFixture{db, alice, bob, task, run, NewThreadInputRepo(db), taskMailbox{NewTaskRepo(db, nil)}}
}

func (f *steeringFixture) input() *models.ThreadInput {
	return &models.ThreadInput{Scope: models.ThreadInputScopeTask, ProjectID: "default", TaskID: f.task.ID, Source: models.TaskOriginWeb, ExpectedTurnID: f.run.ID, Content: "synthetic instruction"}
}

func (f *steeringFixture) change(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := f.db.Exec(query, args...)
	require.NoError(t, err)
}

func TestSteeringCompareExecutionPrivileges(t *testing.T) {
	f := newSteeringFixture(t)
	check := func(allowed bool) {
		t.Helper()
		err := f.inputs.CheckSteeringAccess(f.bob, f.run.ID)
		if allowed {
			require.NoError(t, err)
			return
		}
		require.ErrorIs(t, err, persistence.ErrProjectDenied)
		require.ErrorIs(t, f.inputs.CreateSteeringForActiveExecution(f.bob, f.input(), f.run.ID), persistence.ErrProjectDenied)
		_, err = f.box.PostTaskMail(f.bob, "default", f.task.ID, "", "untrusted")
		require.ErrorIs(t, err, persistence.ErrProjectDenied)
		require.NoError(t, f.inputs.CheckSteeringAccess(f.alice, f.run.ID))
	}
	check(true)
	f.change(t, `UPDATE project_members SET role='maintainer' WHERE user_id='alice'`)
	check(false)
	f.change(t, `UPDATE project_members SET role='maintainer' WHERE user_id='bob'`)
	check(true)
	f.change(t, `UPDATE org_memberships SET role='admin' WHERE user_id='alice'`)
	check(false)
	f.change(t, `UPDATE org_memberships SET role='member' WHERE user_id='alice';UPDATE project_members SET role='editor' WHERE user_id IN ('alice','bob')`)
	f.change(t, `UPDATE tasks SET git_auto_action='merge' WHERE id=?`, f.task.ID)
	check(true)
	f.change(t, `INSERT INTO organization_github_connections(org_id,user_id,pat) VALUES('default','alice','fixture')`)
	check(false)
	f.change(t, `DELETE FROM organization_github_connections; UPDATE tasks SET git_auto_action='create_pr'`)
	check(false)
	f.change(t, `UPDATE projects SET repo_url='https://github.test/team/demo';
 INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,org_id) VALUES('gh','github','organization','default','github.test','app:1','Test','native:named',1,'default');
 INSERT INTO channel_assignments(project_id,connection_id,provider,is_default) VALUES('default','gh','github',1);
 INSERT OR REPLACE INTO channel_permissions VALUES('default','github',1,'{"":{"outbound.repository":{"mode":"all"},"actions.read":{"mode":"allow"},"actions.publish_pr":{"mode":"allow"},"actions.publish_branch":{"mode":"allow"}}}');`)
	check(true)
	f.change(t, `UPDATE channel_permissions SET rules=json_set(rules,'$.""."actions.publish_pr".mode','off') WHERE provider='github'`)
	check(false)
	f.change(t, `UPDATE tasks SET git_auto_action='off';UPDATE channel_connections SET owner_kind='user',owner_id='alice' WHERE id='gh'`)
	check(false)
	f.change(t, `UPDATE executions SET steering_closed=1`)
	require.ErrorIs(t, f.inputs.CreateSteeringForActiveExecution(f.bob, f.input(), f.run.ID), persistence.ErrProjectDenied)
	var count int
	require.NoError(t, f.db.QueryRow(`SELECT (SELECT count(*) FROM thread_inputs)+(SELECT count(*) FROM task_mailbox)`).Scan(&count))
	require.Zero(t, count)
}

func TestSteeringChannelReplyCapabilities(t *testing.T) {
	for _, tc := range []struct{ provider, kind, target string }{
		{"slack", "channel", "C12"}, {"discord", "channel", "12345"}, {"telegram", "chat", "-456"}, {"email", "email", "sender@example.test"}, {"x", "account", "account"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			f := newSteeringFixture(t)
			o := channel.Origin{Project: "default", Provider: tc.provider, ConnectionID: "conn", Account: "account", Scope: "scope", TargetKind: tc.kind, AdmissionTarget: tc.target, Sender: "sender", Principal: "alice", Conversation: tc.target, Parent: "thread", Revision: 1, Assignment: 1}
			if tc.provider == "email" {
				o.Sender = o.Conversation
				o.EmailVerified = true
			}
			f.change(t, `INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,org_id,config) VALUES('conn',?,'organization','default','scope','account','Test','channel_bots',1,'default','{"Intake":true,"Responses":true,"WrittenApproval":true,"AutomationConsent":true,"ReplyOptIn":["sender"],"Scopes":["tweet.write","tweet.read"]}');`, tc.provider)
			f.change(t, `INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES('default','conn',?)`, tc.provider)
			f.change(t, `UPDATE executions SET is_followup=1`)
			if tc.provider == "email" {
				f.change(t, `UPDATE channel_connections SET credential_ref='channel_mailboxes' WHERE id='conn'`)
			}
			if tc.provider == "x" {
				f.change(t, `UPDATE channel_connections SET credential_ref='x_grants' WHERE id='conn'; INSERT INTO channel_verified_members(project_id,connection_id,field,native_id,run_as,revision,grant_revision) VALUES('default','conn','inbound.sender','sender','alice',1,1)`)
			}
			require.NoError(t, rememberChannel(f.alice, f.db, "execution", f.run.ID, o))
			original := o
			original.Conversation = "earlier"
			require.NoError(t, rememberChannel(f.alice, f.db, "task", f.task.ID, original))
			rules := channel.Rules{"inbound.sender": {Mode: "all", RunAs: "alice"}, "inbound." + tc.kind: {Mode: "all"}, "outbound." + tc.kind: {Mode: "all"}, "actions.reply": {Mode: "allow"}, "actions.send": {Mode: "off"}}
			if tc.provider == "x" {
				rules["outbound.public"] = channel.Rule{Mode: "all"}
			}
			save := func() {
				data, err := json.Marshal(channel.Document{"": rules})
				require.NoError(t, err)
				f.change(t, `INSERT OR REPLACE INTO channel_permissions VALUES('default',?,1,?)`, tc.provider, string(data))
			}
			save()
			enabled := true
			settings := func(got channel.Origin) (bool, bool) { require.Equal(t, o, got); return enabled, true }
			f.inputs.SetSteeringReplies(settings)
			f.box.SetSteeringReplies(settings)
			require.ErrorIs(t, f.inputs.CheckSteeringAccess(f.bob, f.run.ID), persistence.ErrProjectDenied)
			_, err := f.box.PostTaskMail(f.bob, "default", f.task.ID, "", "unauthorized")
			require.ErrorIs(t, err, persistence.ErrProjectDenied)
			enabled = false
			require.NoError(t, f.inputs.CheckSteeringAccess(f.bob, f.run.ID))
			in := f.input()
			require.NoError(t, f.inputs.CreateSteeringForActiveExecution(f.bob, in, f.run.ID))
			_, err = f.box.PostTaskMail(f.bob, "default", f.task.ID, "", "revoked")
			require.NoError(t, err)
			prepared, err := f.inputs.PreparePendingSteering(f.alice, f.run.ID, f.run.ID)
			require.NoError(t, err)
			require.Len(t, prepared, 1)
			enabled = true
			require.ErrorIs(t, f.inputs.CheckSteeringDelivery(f.alice, f.run.ID, []string{in.ID}), persistence.ErrProjectDenied)
			mail, err := f.box.TaskMailForExecution(f.alice, f.task.ID, f.run.ID)
			require.NoError(t, err)
			require.Empty(t, mail)
			rules["actions.send"] = channel.Rule{Mode: "ask"}
			save()
			if tc.provider != "x" {
				require.ErrorIs(t, f.inputs.CheckSteeringAccess(f.bob, f.run.ID), persistence.ErrProjectDenied)
			}
			rules["actions.reply"] = channel.Rule{Mode: "ask"}
			save()
			require.NoError(t, f.inputs.CheckSteeringAccess(f.bob, f.run.ID))
			rules["actions.reply"] = channel.Rule{Mode: "allow"}
			rules["actions.send"] = channel.Rule{Mode: "allow"}
			save()
			require.NoError(t, f.inputs.CheckSteeringDelivery(f.alice, f.run.ID, []string{in.ID}))
			require.NoError(t, f.inputs.RecordProviderSteering(f.alice, f.run.ID, []string{in.ID}, "steered", "", "", ProviderSteeringAcceptedAmbiguous))
			rules["actions.send"] = channel.Rule{Mode: "off"}
			save()
			require.ErrorIs(t, f.inputs.CheckSteeringParticipants(f.alice, f.run.ID), persistence.ErrProjectDenied)
			rules["actions.reply"] = channel.Rule{Mode: "off"}
			save()
			require.NoError(t, f.inputs.CheckSteeringParticipants(f.alice, f.run.ID))
		})
	}
}

func TestSteeringConversionRechecksBothParties(t *testing.T) {
	f := newSteeringFixture(t)
	queued := f.input()
	queued.ExpectedTurnID = ""
	queued.BindActiveTurn = true
	require.NoError(t, f.inputs.CreateQueued(f.alice, queued))
	_, err := f.inputs.EditPending(f.bob, queued.ID, "impersonate")
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	require.NoError(t, f.inputs.CheckQueuedSteeringAccess(f.bob, f.run.ID, queued.ID))
	converted, err := f.inputs.ConvertQueuedToSteering(f.bob, queued.ID, f.run.ID, f.run.ID)
	require.NoError(t, err)
	require.Equal(t, "alice", converted.AuthorUserID)
	f.change(t, `UPDATE project_members SET role='viewer' WHERE user_id='bob'`)
	requeued, err := f.inputs.CloseWorkerSteering(f.alice, f.run.ID)
	require.NoError(t, err)
	require.Empty(t, requeued)
	stored, err := f.inputs.GetByID(f.alice, queued.ID)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputCancelled, stored.InputStatus)
}

func TestSteeringMailboxRetainsParticipants(t *testing.T) {
	f := newSteeringFixture(t)
	f.change(t, `INSERT INTO task_mailbox(recipient,sender,kind,body) VALUES(?,'','message','legacy')`, f.task.ID)
	id, err := f.box.PostTaskMail(f.bob, "default", f.task.ID, "", "message")
	require.NoError(t, err)
	_, err = f.box.TaskMailForExecution(f.alice, f.task.ID, "wrong")
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	mail, err := f.box.TaskMailForExecution(f.alice, f.task.ID, f.run.ID)
	require.NoError(t, err)
	require.Len(t, mail, 1)
	require.Equal(t, id, mail[0].ID)
	require.NoError(t, f.box.AcknowledgeTaskMail(f.alice, f.task.ID, id))
	f.change(t, `UPDATE executions SET status='completed';UPDATE users SET disabled=1 WHERE id='bob'`)
	require.ErrorIs(t, NewThreadInputRepo(f.db).CheckSteeringParticipants(f.alice, f.run.ID), persistence.ErrProjectDenied)
}

func TestSteeringStandaloneOwner(t *testing.T) {
	db := testutil.NewTestDB(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	task := createThreadInputTask(t, ctx, db, "default")
	run := &models.Execution{TaskID: task.ID, AgentConfigID: createThreadInputLLMConfig(t, ctx, db).ID, Status: models.ExecRunning}
	require.NoError(t, NewExecutionRepo(db).Create(ctx, run))
	inputs := NewThreadInputRepo(db)
	require.NoError(t, inputs.CheckSteeringAccess(ctx, run.ID))
	require.ErrorIs(t, inputs.CheckSteeringAccess(t.Context(), run.ID), persistence.ErrProjectDenied)
	in := &models.ThreadInput{Scope: models.ThreadInputScopeTask, TaskID: task.ID, ProjectID: "default", ExpectedTurnID: run.ID, Content: "owner"}
	require.NoError(t, inputs.CreateSteeringForActiveExecution(ctx, in, run.ID))
	require.NoError(t, inputs.CheckSteeringDelivery(ctx, run.ID, []string{in.ID}))
}

func TestSteeringActiveGitEdits(t *testing.T) {
	f := newSteeringFixture(t)
	repo := f.box.TaskRepo
	require.NoError(t, repo.UpdateDetailProperty(f.bob, f.task.ID, "git_auto_action", models.GitMerge))
	require.NoError(t, repo.UpdateAutoMerge(f.bob, f.task.ID, true, "main"))
	require.ErrorIs(t, repo.UpdateDetailProperty(f.bob, f.task.ID, "git_auto_action", models.GitCreatePR), persistence.ErrProjectDenied)
	require.ErrorIs(t, repo.UpdateDetailProperty(f.bob, f.task.ID, "auto_pr_target", "https://github.test/other/project"), persistence.ErrProjectDenied)
	task, err := repo.GetByID(f.bob, f.task.ID)
	require.NoError(t, err)
	require.Equal(t, models.GitMerge, task.GitAutoAction)
	require.Nil(t, task.AutoPRTargetURL)
	updated := *task
	updated.GitAutoAction = models.GitCreatePR
	updated.AutoMerge = false
	require.ErrorIs(t, repo.UpdateTaskSettings(f.bob, task, &updated), persistence.ErrProjectDenied)
	require.ErrorIs(t, repo.Update(f.bob, &updated), persistence.ErrProjectDenied)
	require.NoError(t, repo.UpdateDetailProperty(f.alice, f.task.ID, "git_auto_action", models.GitCreatePR))
	require.ErrorIs(t, repo.UpdateDetailProperty(f.bob, f.task.ID, "merge_target_branch", "other"), persistence.ErrProjectDenied)
	require.NoError(t, repo.UpdateDetailProperty(f.bob, f.task.ID, "tag", "ordinary"))
	require.ErrorIs(t, f.inputs.CheckSteeringParticipants(f.alice, f.run.ID), persistence.ErrProjectDenied)
}

func TestSteeringMailboxIdleAdmissionAndNextExecution(t *testing.T) {
	f := newSteeringFixture(t)
	f.change(t, `UPDATE executions SET status='completed'`)
	_, err := f.box.PostTaskMail(f.bob, "default", f.task.ID, "", "pending")
	require.NoError(t, err)
	f.change(t, `UPDATE project_members SET role='maintainer' WHERE user_id='alice'`)
	next := &models.Execution{TaskID: f.task.ID, AgentConfigID: f.run.AgentConfigID, Status: models.ExecRunning}
	require.NoError(t, NewExecutionRepo(f.db).Create(f.alice, next))
	_, err = f.box.PostTaskMail(f.alice, "default", f.task.ID, "", "authorized")
	require.NoError(t, err)
	mail, err := f.box.TaskMailForExecution(f.alice, f.task.ID, next.ID)
	require.NoError(t, err)
	require.Len(t, mail, 1)
	require.Equal(t, "authorized", mail[0].Body)
	require.NoError(t, f.box.AcknowledgeTaskMail(f.alice, f.task.ID, mail[0].ID))
	f.change(t, `UPDATE project_members SET role='maintainer' WHERE user_id='bob'`)
	mail, err = f.box.TaskMailForExecution(f.alice, f.task.ID, next.ID)
	require.NoError(t, err)
	require.Empty(t, mail)
}

func TestSteeringRejectsUntrustedLegacyAndForgedQueue(t *testing.T) {
	f := newSteeringFixture(t)
	in := f.input()
	in.InputMode = models.ThreadInputModeSteering
	in.RunExecutionID = f.run.ID
	require.ErrorIs(t, f.inputs.CreateQueued(f.bob, in), persistence.ErrProjectDenied)
	require.NoError(t, f.inputs.CreateSteeringForActiveExecution(f.bob, in, f.run.ID))
	f.change(t, `UPDATE thread_inputs SET author_user_id='',steering_actor_id=NULL WHERE id=?`, in.ID)
	queued, err := f.inputs.RequeuePendingSteering(f.alice, []string{in.ID}, f.run.ID)
	require.NoError(t, err)
	require.Empty(t, queued)
	record, err := f.inputs.GetByID(f.alice, in.ID)
	require.NoError(t, err)
	require.Equal(t, models.ThreadInputCancelled, record.InputStatus)
	f.change(t, `INSERT INTO execution_steering_participants(execution_id,user_id) VALUES(?,'')`, f.run.ID)
	require.ErrorIs(t, f.inputs.CheckSteeringParticipants(f.alice, f.run.ID), persistence.ErrProjectDenied)
}

func TestManagedBotSteeringUsesInputAuthor(t *testing.T) {
	for _, tc := range []struct{ provider, kind, sender, target string }{
		{"slack", "channel", "U17", "C99"}, {"discord", "channel", "17", "99"}, {"telegram", "chat", "17", "-99"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			f := newSteeringFixture(t)
			f.change(t, `INSERT INTO channel_connections(id,provider,owner_kind,owner_id,scope,account,display_name,credential_ref,enabled,org_id) VALUES('bot',?,'organization','default','scope','42','Test','channel_bots',1,'default')`, tc.provider)
			f.change(t, `INSERT INTO channel_assignments(project_id,connection_id,provider) VALUES('default','bot',?)`, tc.provider)
			rules, err := json.Marshal(channel.Document{"": {"inbound.sender": {Mode: "all", RunAs: "bob"}, "inbound." + tc.kind: {Mode: "all"}}})
			require.NoError(t, err)
			f.change(t, `INSERT INTO channel_permissions VALUES('default',?,1,?)`, tc.provider, string(rules))
			o, err := NewChannelStore(f.db).Resolve(f.bob, "default", tc.provider, "bot")
			require.NoError(t, err)
			o.Principal, o.Sender, o.TargetKind, o.Conversation, o.AdmissionTarget = "bob", tc.sender, tc.kind, tc.target, tc.target
			bob := persistence.WithFollowupOrigin(f.bob, o)
			input := func() *models.ThreadInput {
				in := f.input()
				in.Source, in.ConnectionID = o.Provider, o.ConnectionID
				return in
			}
			// An authorized editor still cannot submit someone else's channel origin.
			mismatch := persistence.WithFollowupOrigin(f.alice, o)
			require.ErrorIs(t, f.inputs.CreateSteeringForActiveExecution(mismatch, input(), f.run.ID), persistence.ErrProjectDenied)
			direct := input()
			require.NoError(t, f.inputs.CreateSteeringForActiveExecution(bob, direct, f.run.ID))
			prepared, err := f.inputs.PreparePendingSteering(f.alice, f.run.ID, f.run.ID)
			require.NoError(t, err)
			require.Len(t, prepared, 1)
			require.Equal(t, "bob", prepared[0].AuthorUserID)
			ids := []string{direct.ID}
			f.change(t, `UPDATE project_members SET role='viewer' WHERE user_id='bob'`)
			require.ErrorIs(t, f.inputs.CheckSteeringDelivery(f.alice, f.run.ID, ids), persistence.ErrProjectDenied)
			f.change(t, `UPDATE project_members SET role='editor' WHERE user_id='bob'`)
			require.NoError(t, f.inputs.CheckSteeringDelivery(f.alice, f.run.ID, ids))
			require.NoError(t, f.inputs.CommitLocalSteering(f.alice, persistence.LocalSteeringCommit{ExecutionID: f.run.ID, InputIDs: ids}))
			var executor string
			require.NoError(t, f.db.QueryRow(`SELECT user_id FROM execution_run_identities WHERE execution_id=?`, f.run.ID).Scan(&executor))
			require.Equal(t, "alice", executor)

			// Alice can move Bob's queued message into her run, but cannot lend him access.
			queued := input()
			queued.ExpectedTurnID, queued.BindActiveTurn = "", true
			require.NoError(t, f.inputs.CreateQueued(bob, queued))
			require.NoError(t, f.inputs.CheckQueuedSteeringAccess(f.alice, f.run.ID, queued.ID))
			converted, err := f.inputs.ConvertQueuedToSteering(f.alice, queued.ID, f.run.ID, f.run.ID)
			require.NoError(t, err)
			require.Equal(t, "bob", converted.AuthorUserID)
			f.change(t, `UPDATE channel_connections SET enabled=0 WHERE id='bot'`)
			prepared, err = f.inputs.PreparePendingSteering(f.alice, f.run.ID, f.run.ID)
			require.NoError(t, err)
			require.Empty(t, prepared)
			stored, err := f.inputs.GetByID(f.alice, queued.ID)
			require.NoError(t, err)
			require.Equal(t, models.ThreadInputCancelled, stored.InputStatus)
			require.ErrorIs(t, f.inputs.CreateSteeringForActiveExecution(bob, input(), f.run.ID), persistence.ErrProjectDenied)
		})
	}
}
