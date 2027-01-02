package service

import (
	"context"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func TestChannelPermissionsPausedDefault(t *testing.T) {
	_, env, _, _, _, _, _, project, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	s := env.ChannelConnections
	m := channel.NewManager(4, s)
	defer m.Shutdown(ctx)
	r.ConfigureConnections(s, m, s.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	r.OpenNative(nil, nil, "")
	started := make(chan channel.Generation, 4)
	writes := make(chan channel.Action, 10)
	for _, provider := range []string{"x", "email"} {
		m.Register(provider, func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
			return &channelFixture{c, started, writes}, nil
		})
		for _, id := range []string{"11", "22"} {
			c := channel.Connection{ID: provider + id, Provider: provider, Scope: "simulated", Account: id, OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "fixture"}
			if provider == "x" {
				c.Config = `{"AutomationConsent":true,"Scopes":["tweet.write"]}`
				grant := persistence.XGrant{C: c, App: []byte("app"), Token: []byte("fixture"), AppCap: 5, Cap: 3, Estimate: 1}
				x := s.(persistence.XStore)
				require.NoError(t, x.XCommit(ctx, project.ID, grant, id == "11", false))
				if id == "11" {
					require.NoError(t, x.XSwitch(ctx, project.ID, c.ID, 1, "disable"))
				}
			} else {
				c.Account += "@example.org"
				c.CredentialRef = "channel_mailboxes"
				a := channel.Assignment{Active: true, Default: id == "11"}
				require.NoError(t, r.native.db.SaveMailbox(ctx, project.ID, c, a, []byte("fixture"), false, ""))
				if a.Default {
					c.Enabled, c.Revision, a.Revision = false, 1, 1
					require.NoError(t, r.native.db.SaveMailbox(ctx, project.ID, c, a, []byte("fixture"), false, ""))
				}
			}
		}
		kind := map[string]string{"email": "email", "x": "account"}[provider]
		setChannelPermissionModes(t, ctx, r, project.ID, provider, map[string]string{"actions.send": "allow", "outbound." + kind: "all"})
	}
	require.NoError(t, r.ReloadConnections(ctx))
	for range 2 {
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("missing simulated runtime")
		}
	}
	for provider, target := range map[string]string{"x": "x:me", "email": "email:news@example.org"} {
		t.Run(provider, func(t *testing.T) {
			send := func(id string) SendMessageResult {
				return r.Send(ctx, project.ID, SendMessageRequest{ConnectionID: id, Target: target, Message: "paused default"})
			}
			require.True(t, send(provider+"22").OK)
			require.Len(t, writes, 1)
			require.Equal(t, provider+"22", (<-writes).Origin.ConnectionID)
			require.False(t, send(provider+"11").OK)
			require.Empty(t, writes)
			result := send("")
			if len(writes) != 0 {
				t.Fatalf("paused default %s11 sent via %s instead: %+v", provider, (<-writes).Origin.ConnectionID, result)
			}
			require.False(t, result.OK)
		})
	}
}

func setChannelPermissionModes(t *testing.T, ctx context.Context, r *ChannelMessageRouter, project, provider string, modes map[string]string) {
	t.Helper()
	changes := []channel.Changes{{Provider: provider}}
	view, err := r.Permissions(ctx, project, changes, false)
	require.NoError(t, err)
	changes[0].Version = view[0].Version
	for field, mode := range modes {
		changes[0].Edits = append(changes[0].Edits, channel.Edit{IDs: []string{""}, Field: field, Op: "mode", Mode: mode})
	}
	_, err = r.Permissions(ctx, project, changes, true)
	require.NoError(t, err)
}

func TestChannelPermissionsReviewDispatch(t *testing.T) {
	env := teststores.New(t)
	_, base, _, auth, p, other := setupXServiceTestWithStores(t, env)
	ctx, x, _, grant, _ := setupXGrant(t, env, base, p.ID, time.Hour)
	s := x.db
	grant.C.Config = `{"AutomationConsent":true,"Intake":true,"Responses":true,"WrittenApproval":true,"ReplyOptIn":["77"],"Scopes":["tweet.read","tweet.write"]}`
	require.NoError(t, s.XCommit(ctx, p.ID, grant, false, false))
	id := grant.C.ID
	o, err := s.Resolve(ctx, p.ID, "x", id)
	require.NoError(t, err)
	// Verification resolves the handle to an ID without changing the access list.
	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: p.ID, XUserID: "77", Username: "jimbob", ApplicationUserID: models.BootstrapUserID}))
	member, err := x.Manage(ctx, p.ID, XManage{Connection: id, Revision: o.Revision, Operation: "verify", Handle: "@jimbob", Field: "inbound.sender"})
	require.NoError(t, err)
	require.Equal(t, channel.Member{ID: "77", RunAs: models.BootstrapUserID}, member)
	m := channel.NewManager(1, s)
	defer m.Shutdown(ctx)
	started := make(chan channel.Generation, 1)
	writes := make(chan channel.Action, 16)
	m.Register("x", func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
		return &channelFixture{c, started, writes}, nil
	})
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.ConfigureConnections(s, m, s.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	require.NoError(t, r.ReloadConnections(ctx))
	var lease string
	select {
	case g := <-started:
		lease = g.Lease
	case <-time.After(5 * time.Second):
		t.Fatal("missing simulated runtime")
	}
	set := func(modes map[string]string) { t.Helper(); setChannelPermissionModes(t, ctx, r, p.ID, "x", modes) }
	pending := func(count int) string {
		t.Helper()
		alerts, err := env.Alerts.ListByProject(ctx, p.ID, 20)
		require.NoError(t, err)
		var ids []string
		for _, a := range alerts {
			if a.DecisionState == models.AlertDecisionPending {
				ids = append(ids, a.ID)
			}
		}
		require.Len(t, ids, count)
		require.Empty(t, writes)
		if count == 0 {
			return ""
		}
		return ids[0]
	}
	decide := func(alert, state string) {
		t.Helper()
		handled, err := r.ReviewChannelAction(ctx, p.ID, alert, state)
		require.NoError(t, err)
		require.True(t, handled)
		_, err = r.ReviewChannelAction(ctx, p.ID, alert, "approved")
		require.Error(t, err)
	}
	expect := func(operation, body string) channel.Action {
		t.Helper()
		require.Len(t, writes, 1)
		a := <-writes
		require.Equal(t, operation, a.Operation)
		require.Equal(t, body, a.Body)
		require.Equal(t, p.ID, a.Origin.Project)
		require.Equal(t, id, a.Origin.ConnectionID)
		return a
	}
	set(map[string]string{"outbound.account": "all", "inbound.account": "all", "inbound.sender": "list", "actions.reply": "ask"})
	o.TargetKind, o.AdmissionTarget, o.Conversation, o.Parent, o.Sender, o.Principal = "account", o.Account, "900", "901", "77", models.BootstrapUserID
	event := channel.Event{Origin: o, Lease: lease, ID: o.Parent, Checkpoint: o.Parent, Kind: "mention", TargetKind: "account", WorkKind: "task"}
	task := &models.Task{ProjectID: p.ID, Title: "mention", Category: models.CategoryBacklog, CreatedVia: "x", Status: models.StatusPending}
	work := func(tx persistence.Tx) (string, error) {
		err := env.Tasks.CreateInTx(ctx, tx, task)
		return task.ID, err
	}
	_, err = s.Accept(ctx, event, work)
	require.ErrorIs(t, err, channel.ErrUnavailable)
	changes := []channel.Changes{{Provider: "x"}}
	view, err := r.Permissions(ctx, p.ID, changes, false)
	require.NoError(t, err)
	require.Empty(t, view[0].Defaults["inbound.sender"].Members)
	changes[0].Version = view[0].Version
	changes[0].Edits = []channel.Edit{{IDs: []string{""}, Field: "inbound.sender", Op: "add", Members: []channel.Member{{ID: "77"}}}}
	_, err = r.Permissions(ctx, p.ID, changes, true)
	require.NoError(t, err)
	ok, err := s.Accept(ctx, event, work)
	require.NoError(t, err)
	require.True(t, ok)
	for _, id := range []string{"denied-destination", "approved-reply", "revoked-sender"} {
		require.NoError(t, env.Executions.Create(ctx, &models.Execution{ID: id, TaskID: task.ID, Status: models.ExecCompleted}))
	}
	automatic := func(run string) {
		t.Helper()
		bound := r.ForWork(task.ID, run)
		require.True(t, bound.HandleReply(ctx, &models.Task{ProjectID: p.ID}, ChannelReplyContext{Source: "x", ConnectionID: id}, run, ""))
	}
	automatic("denied-destination")
	pending(0)
	set(map[string]string{"outbound.public": "all"})
	require.Contains(t, r.ForWork(task.ID, "approved-reply").ChannelContext(ctx, p.ID), `"automatic_reply":true`)
	for _, problem := range []string{"", "failed", "cancelled"} {
		manual := &models.Execution{TaskID: task.ID, Status: models.ExecCompleted, IsFollowup: true}
		require.NoError(t, env.Executions.Create(ctx, manual))
		bound := r.ForWork(task.ID, manual.ID)
		require.Contains(t, bound.ChannelContext(ctx, p.ID), `"execution_source":"web"`)
		require.Contains(t, bound.ChannelContext(ctx, p.ID), `"automatic_reply":false`)
		require.True(t, bound.HandleReply(ctx, task, ChannelReplyContext{}, "internal", problem))
		_, lookupErr := env.Fixtures.ChannelDeliveryState(ctx, "reply:"+manual.ID)
		require.Error(t, lookupErr)
		pending(0)
	}
	automatic("approved-reply")
	alert := pending(1)
	_, err = r.ReviewChannelAction(ctx, other.ID, alert, "approved")
	require.Error(t, err)
	require.Equal(t, alert, pending(1))
	decide(alert, "approved")
	reply := expect("reply", "approved-reply")
	require.Equal(t, o.Parent, reply.Thread)
	require.Equal(t, o.Conversation, reply.Target)
	automatic("approved-reply")
	pending(0)
	set(map[string]string{"inbound.sender": "off"})
	automatic("revoked-sender")
	pending(0)
	// Original posts have independent action and destination gates.
	scheduled := *r
	scheduled.scheduledRun = true
	send := func(router *ChannelMessageRouter, body string) SendMessageResult {
		return router.Send(ctx, p.ID, SendMessageRequest{ConnectionID: id, Target: "x:me", Message: body})
	}
	for _, router := range []*ChannelMessageRouter{r, &scheduled} {
		require.False(t, send(router, "off").OK)
	}
	pending(0)
	set(map[string]string{"actions.send": "ask"})
	denied := send(&scheduled, "reject")
	require.True(t, denied.Queued)
	decide(pending(1), "rejected")
	require.ErrorIs(t, r.DeliverJob(ctx, denied.DeliveryID), channel.ErrUnavailable)
	pending(0)
	job := send(&scheduled, "scheduled")
	require.True(t, job.Queued)
	decide(pending(1), "approved")
	expect("send", "scheduled")
	require.ErrorIs(t, r.DeliverJob(ctx, job.DeliveryID), channel.ErrUnavailable)
	pending(0)
	require.Equal(t, channel.ErrReview.Error(), send(r, "exact").Error)
	alert = pending(1)
	review, handled, err := s.Review(ctx, p.ID, alert, "approved")
	require.NoError(t, err)
	require.True(t, handled)
	approved := persistence.WithChannelReview(ctx, alert)
	changed := review.Action
	changed.Body = "changed"
	require.True(t, r.sendBound(approved, changed, nil).Blocked)
	require.Empty(t, writes)
	require.True(t, r.sendBound(approved, review.Action, nil).OK)
	require.True(t, r.sendBound(approved, review.Action, nil).Blocked)
	expect("send", "exact")
	require.NoError(t, s.FinishReview(ctx, alert, channel.Result{OK: true}))
	require.Equal(t, channel.ErrReview.Error(), send(r, "policy change").Error)
	alert = pending(1)
	set(map[string]string{"actions.send": "allow"})
	_, err = r.ReviewChannelAction(ctx, p.ID, alert, "approved")
	require.Error(t, err)
	pending(0)
	for _, router := range []*ChannelMessageRouter{r, &scheduled} {
		require.True(t, send(router, "allowed").OK)
		expect("send", "allowed")
	}
	// Revoke the destination during the final wait, after the human decision.
	set(map[string]string{"actions.send": "ask"})
	require.Equal(t, channel.ErrReview.Error(), send(r, "revoke").Error)
	waited := false
	m.SetLimit("x", func(context.Context, channel.Connection, string) error {
		waited = true
		set(map[string]string{"outbound.account": "list"})
		return nil
	})
	decide(pending(1), "approved")
	require.True(t, waited)
	pending(0)

	// A reviewer cannot donate their own project access to a scheduled sender.
	m.SetLimit("x", nil)
	set(map[string]string{"outbound.account": "all"})
	now := time.Now().Unix()
	require.NoError(t, env.Organizations.CreateInvitation(ctx, models.BootstrapUserID, "invite", "fixture-invite", "member", now+600))
	_, err = env.Organizations.AcceptInvitation(ctx, "fixture-invite", now, models.Account{UserID: "editor", Username: "editor", PasswordHash: "fixture"}, "", "")
	require.NoError(t, err)
	role := func(value string) error {
		return env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, "editor", value)
	}
	require.NoError(t, role("editor"))
	editor := models.WithPrincipal(t.Context(), models.Principal{UserID: "editor", OrgID: models.DefaultOrgID})
	job = scheduled.Send(editor, p.ID, SendMessageRequest{ConnectionID: id, Target: "x:me", Message: "membership revoked"})
	require.True(t, job.Queued, job.Error)
	alert = pending(1)
	_, err = r.ReviewChannelAction(editor, p.ID, alert, "approved")
	require.Error(t, err)
	require.Equal(t, alert, pending(1))
	waited = false
	m.SetLimit("x", func(context.Context, channel.Connection, string) error {
		waited = true
		require.NoError(t, role(""))
		return nil
	})
	decide(alert, "approved")
	require.True(t, waited)
	pending(0)
	m.SetLimit("x", nil)
	require.NoError(t, role("editor"))
	require.ErrorIs(t, r.DeliverJob(ctx, job.DeliveryID), channel.ErrUnavailable)
	pending(0)
}
