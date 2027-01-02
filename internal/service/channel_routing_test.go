package service

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func (r *ChannelMessageRouter) deliverJob(ctx context.Context, id string, ticks <-chan time.Time) error {
	_, err := r.deliverJobResult(ctx, id, ticks)
	return err
}

func TestChannelReloadPreservesOtherOrganizations(t *testing.T) {
	env := teststores.New(t)
	_, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
	_, x, _, grant, _ := setupXGrant(t, env, base, project.ID, 2*time.Hour)
	require.NoError(t, env.Fixtures.SeedOrganizationOwner(t.Context(), "second", models.BootstrapUserID))
	second := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: "second", Role: "owner"})

	require.NoError(t, x.router.ReloadConnections(persistence.WithServerMaintenance(t.Context())))
	require.NoError(t, x.router.manager.Reconnect(grant.C.ID))
	visible, err := x.router.connections.Desired(second)
	require.NoError(t, err)
	require.Empty(t, visible)
	require.NoError(t, x.router.ReloadConnections(second))
	require.NoError(t, x.router.manager.Reconnect(grant.C.ID))
}

type channelFixture struct {
	channel.Connection
	started chan channel.Generation
	writes  chan channel.Action
}

func (f *channelFixture) Identity() (string, string) { return f.Scope, f.Account }
func (f *channelFixture) Run(ctx context.Context, g channel.Generation) error {
	f.started <- g
	<-ctx.Done()
	return ctx.Err()
}
func (f *channelFixture) Close() {}
func (f *channelFixture) DiscordDMRecipient(_ context.Context, id string) (string, error) {
	if id == "room" || id == "discord-room" {
		return "", nil
	}
	return "", channel.ErrUnavailable
}
func (f *channelFixture) Send(_ context.Context, a channel.Action) channel.Result {
	f.writes <- a
	return channel.Result{OK: true, MessageID: f.ID}
}

type deliveryTestStore struct {
	persistence.ChannelStore
	renew func(context.Context, string, string) error
}

func (s deliveryTestStore) RenewDelivery(ctx context.Context, id, token string) error {
	return s.renew(ctx, id, token)
}

type dispatchTestStore struct {
	persistence.ChannelStore
	beforeRenew func()
}

func (s dispatchTestStore) RenewDeliveryForDispatch(ctx context.Context, id, token string, o channel.Origin) error {
	s.beforeRenew()
	return s.ChannelStore.RenewDeliveryForDispatch(ctx, id, token, o)
}

type deliveryProvider struct {
	channelFixture
	afterWrite func(context.Context) channel.Result
}

func (p *deliveryProvider) Send(ctx context.Context, a channel.Action) channel.Result {
	result := p.channelFixture.Send(ctx, a)
	if p.afterWrite != nil {
		return p.afterWrite(ctx)
	}
	return result
}

type channelOrgAccess struct{ persistence.ProjectAccessStore }

func (channelOrgAccess) Role(ctx context.Context, user, project string) (string, error) {
	p, _ := models.PrincipalFromContext(ctx)
	if p.OrgID != "second" || user != models.BootstrapUserID || p.Role != "" || p.IsServerAdmin {
		return "", authz.ErrDenied
	}
	return "editor", nil
}

func TestChannelDeliveryLease(t *testing.T) {
	ctx, env, _, _, _, _, _, _, router, _, _, _, _ := setupChannelMessageRouterTest(t)
	require.NoError(t, env.Fixtures.SeedOrganizationOwner(ctx, "second", models.BootstrapUserID))
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: "second"})
	project := &models.Project{Name: "Delivery project"}
	require.NoError(t, env.Projects.Create(ctx, project))
	store := env.ChannelConnections
	manager := channel.NewManager(1, store)
	defer manager.Shutdown(ctx)
	started := make(chan channel.Generation, 1)
	writes := make(chan channel.Action, 4)
	provider := &deliveryProvider{}
	manager.Register("x", func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
		provider.channelFixture = channelFixture{c, started, writes}
		return provider, nil
	})
	router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	router.ConfigureConnections(store, manager, func(context.Context, channel.Action) error { return nil })
	c := channel.Connection{ID: "bot", Provider: "x", Scope: "fixture", Account: "42", OwnerKind: "organization", OwnerID: "second", Enabled: true, CredentialRef: "original"}
	require.NoError(t, store.Save(ctx, c, 0))
	require.NoError(t, store.Assign(ctx, project.ID, c.ID, true, false, 0))
	require.NoError(t, router.ReloadConnections(ctx))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture failed to start")
	}
	o, err := store.Resolve(ctx, project.ID, c.Provider, c.ID)
	require.NoError(t, err)
	o.Principal = models.BootstrapUserID
	job := channel.Action{Origin: o, Operation: "send", Kind: "account", Target: "me"}
	t.Run("organization follows the sender without reviewer privileges", func(t *testing.T) {
		r := *router
		r.SetProjectAuthorization(NewProjectAccessService(channelOrgAccess{env.ProjectAccess}), false)
		for _, user := range []string{o.Principal, "reviewer"} {
			scoped := models.WithPrincipal(ctx, models.Principal{UserID: user, OrgID: "second", Role: "owner", IsServerAdmin: true})
			require.True(t, r.sendBound(scoped, job, nil).OK)
			<-writes
		}
		require.True(t, r.dispatchDelivery(context.Background(), job, nil).OK)
		<-writes
		wrong := models.WithPrincipal(ctx, models.Principal{UserID: o.Principal, OrgID: "first"})
		require.True(t, r.sendBound(wrong, job, nil).Blocked)
		require.Empty(t, writes)
	})
	checkState := func(t *testing.T, id, want string) {
		t.Helper()
		state, err := env.Fixtures.ChannelDeliveryState(ctx, id)
		require.NoError(t, err)
		require.Equal(t, want, state)
	}
	t.Run("background delivery rechecks saved sender", func(t *testing.T) {
		org := NewOrganizationService(env.Organizations, "secret")
		invite, err := org.Invite(ctx, models.BootstrapUserID, "member")
		require.NoError(t, err)
		user, err := org.Accept(ctx, invite, "delivery-sender", "long-password-value", "")
		require.NoError(t, err)
		require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, user.UserID, "editor"))
		sender := models.WithPrincipal(ctx, user.Principal)
		a := job
		a.Origin.Principal = user.UserID
		require.NoError(t, store.Queue(sender, "authorized", a, time.Now()))
		require.NoError(t, router.DeliverJob(t.Context(), "authorized"))
		checkState(t, "authorized", "sent")
		require.Len(t, writes, 1)
		require.Equal(t, user.UserID, (<-writes).Origin.Principal)

		require.NoError(t, store.Queue(sender, "downgraded", a, time.Now()))
		require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, user.UserID, "viewer"))
		require.NoError(t, router.DeliverJob(t.Context(), "downgraded"))
		checkState(t, "downgraded", "blocked")
		require.Empty(t, writes)
	})
	t.Run("quarantined during rate limit", func(t *testing.T) {
		const id = "expired"
		require.NoError(t, store.Queue(ctx, id, job, time.Now()))
		manager.SetLimit("x", func(context.Context, channel.Connection, string) error {
			require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, id, 301))
			_, _, err := store.Claim(ctx, id)
			require.ErrorIs(t, err, channel.ErrUnavailable)
			checkState(t, id, "unknown")
			return nil
		})
		require.ErrorIs(t, router.DeliverJob(ctx, id), channel.ErrConflict)
		require.Empty(t, writes)
		checkState(t, id, "unknown")
	})
	t.Run("denied at dispatch", func(t *testing.T) {
		const id = "denied"
		require.NoError(t, store.Queue(ctx, id, job, time.Now()))
		allowed := true
		r := *router
		r.policy = func(context.Context, channel.Action) error {
			if !allowed {
				return authz.ErrDenied
			}
			return nil
		}
		manager.SetLimit("x", func(context.Context, channel.Connection, string) error {
			allowed = false
			return nil
		})
		require.NoError(t, r.DeliverJob(ctx, id))
		checkState(t, id, "blocked")
		require.Empty(t, writes)
		require.ErrorIs(t, r.DeliverJob(ctx, id), channel.ErrUnavailable)
	})
	t.Run("renew through a wait longer than five minutes", func(t *testing.T) {
		const id = "healthy"
		require.NoError(t, store.Queue(ctx, id, job, time.Now()))
		ticks := make(chan time.Time, 1)
		renewed := make(chan error, 1)
		r := *router
		r.connections = deliveryTestStore{store, func(ctx context.Context, id, token string) error {
			err := store.RenewDelivery(ctx, id, token)
			renewed <- err
			return err
		}}
		manager.SetLimit("x", func(context.Context, channel.Connection, string) error {
			for range 16 {
				require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, id, 20))
				ticks <- time.Now()
				select {
				case err := <-renewed:
					require.NoError(t, err)
				case <-time.After(3 * time.Second):
					t.Fatal("heartbeat did not renew")
				}
				_, _, err := store.Claim(ctx, id)
				require.ErrorIs(t, err, channel.ErrUnavailable)
				checkState(t, id, "sending")
			}
			return nil
		})
		require.NoError(t, r.deliverJob(ctx, id, ticks))
		checkState(t, id, "sent")
		require.Len(t, writes, 1)
		<-writes
	})
	t.Run("failed heartbeat cancels wait", func(t *testing.T) {
		const id = "failed"
		require.NoError(t, store.Queue(ctx, id, job, time.Now()))
		ticks := make(chan time.Time, 1)
		r := *router
		failure := errors.New("fixture renewal failure")
		r.connections = deliveryTestStore{store, func(context.Context, string, string) error { return failure }}
		manager.SetLimit("x", func(wait context.Context, _ channel.Connection, _ string) error {
			ticks <- time.Now()
			<-wait.Done()
			return wait.Err()
		})
		bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		require.ErrorIs(t, r.deliverJob(bounded, id, ticks), failure)
		require.Empty(t, writes)
		require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, id, 61))
		require.NoError(t, router.RunDeliveryPass(ctx))
		checkState(t, id, "unknown")
	})
	t.Run("transient rate limit keeps retry", func(t *testing.T) {
		const id = "limited"
		require.NoError(t, store.Queue(ctx, id, job, time.Now()))
		manager.SetLimit("x", func(context.Context, channel.Connection, string) error {
			return channel.RetryAfter{Delay: 15 * time.Minute}
		})
		require.NoError(t, router.DeliverJob(ctx, id))
		checkState(t, id, "retry")
		require.ErrorIs(t, router.DeliverJob(ctx, id), channel.ErrUnavailable)
		require.Empty(t, writes)
	})
	t.Run("unconfirmed provider response", func(t *testing.T) {
		const id = "unconfirmed"
		require.NoError(t, store.Queue(ctx, id, job, time.Now()))
		manager.SetLimit("x", nil)
		provider.afterWrite = func(context.Context) channel.Result { return channel.Result{} }
		defer func() { provider.afterWrite = nil }()
		require.NoError(t, router.DeliverJob(ctx, id))
		checkState(t, id, "unknown")
		require.NoError(t, router.RunDeliveryPass(ctx))
		require.ErrorIs(t, router.DeliverJob(ctx, id), channel.ErrUnavailable)
		require.Len(t, writes, 1)
		<-writes
	})
	t.Run("shutdown joins renewal during uncertain write", func(t *testing.T) {
		const id = "interrupted"
		require.NoError(t, store.Queue(ctx, id, job, time.Now()))
		manager.SetLimit("x", nil)
		worker, shutdown := context.WithTimeout(ctx, 3*time.Second)
		defer shutdown()
		ticks := make(chan time.Time, 1)
		stopped := make(chan struct{})
		r := *router
		r.connections = deliveryTestStore{store, func(ctx context.Context, id, token string) error {
			defer close(stopped)
			shutdown()
			<-ctx.Done()
			return ctx.Err()
		}}
		provider.afterWrite = func(ctx context.Context) channel.Result {
			ticks <- time.Now()
			<-ctx.Done()
			return channel.Result{}
		}
		defer func() { provider.afterWrite = nil }()
		require.ErrorIs(t, r.deliverJob(worker, id, ticks), context.Canceled)
		select {
		case <-stopped:
		default:
			t.Fatal("worker returned before renewal stopped")
		}
		require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, id, 61))
		for range 2 {
			require.NoError(t, router.RunDeliveryPass(ctx))
			checkState(t, id, "unknown")
		}
		require.Len(t, writes, 1)
		<-writes
	})
	t.Run("assignment revoked during rate limit", func(t *testing.T) {
		const id = "revoked"
		require.NoError(t, store.Queue(ctx, id, job, time.Now()))
		manager.SetLimit("x", func(context.Context, channel.Connection, string) error {
			return store.Assign(ctx, project.ID, c.ID, false, false, 1)
		})
		require.NoError(t, router.DeliverJob(ctx, id))
		checkState(t, id, "blocked")
		require.Empty(t, writes)
	})
	for _, restore := range []bool{false, true} {
		name := "revoked before final renewal"
		if restore {
			name = "revoked and restored before final renewal"
		}
		t.Run(name, func(t *testing.T) {
			manager.SetLimit("x", nil)
			setAccess := func(active bool) {
				t.Helper()
				grant, err := store.Assignment(ctx, project.ID, c.ID)
				require.NoError(t, err)
				require.NoError(t, store.Assign(ctx, project.ID, c.ID, active, false, grant.Revision))
			}
			setAccess(true)
			a := job
			o, err := store.Resolve(ctx, project.ID, c.Provider, c.ID)
			require.NoError(t, err)
			o.Principal = job.Origin.Principal
			a.Origin = o
			require.NoError(t, store.Queue(ctx, name, a, time.Now()))
			r := *router
			r.connections = dispatchTestStore{store, func() {
				// Simulate a competing writer committing before renewal acquires the database.
				setAccess(false)
				if restore {
					setAccess(true)
				}
			}}
			require.NoError(t, r.deliverJob(ctx, name, nil))
			checkState(t, name, "blocked")
			require.Empty(t, writes)
			require.ErrorIs(t, router.DeliverJob(ctx, name), channel.ErrUnavailable)
		})
	}
}

func TestChannelWorkSurvivesConnectionEdits(t *testing.T) {
	ctx, env, _, _, _, _, _, project, router, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	store := env.ChannelConnections
	manager := channel.NewManager(1, store)
	defer manager.Shutdown(ctx)
	started := make(chan channel.Generation, 1)
	writes := make(chan channel.Action, 4)
	manager.Register("x", func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
		return &channelFixture{c, started, writes}, nil
	})
	router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	router.ConfigureConnections(store, manager, func(context.Context, channel.Action) error { return nil })
	c := channel.Connection{ID: "bot", Provider: "x", Scope: "fixture", Account: "42", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "original"}
	require.NoError(t, store.Save(ctx, c, 0))
	require.NoError(t, store.Assign(ctx, project.ID, c.ID, true, false, 0))
	reload := func() channel.Generation {
		t.Helper()
		require.NoError(t, router.ReloadConnections(ctx))
		select {
		case g := <-started:
			return g
		case <-time.After(5 * time.Second):
			t.Fatal("fixture failed to start")
			return channel.Generation{}
		}
	}
	g := reload()
	o, err := store.Inbound(ctx, c.ID, "conversation", "")
	require.NoError(t, err)
	o.Principal, o.Sender, o.TargetKind, o.Parent = models.BootstrapUserID, "sender", "account", "post"
	e := channel.Event{Origin: o, Lease: g.Lease, Kind: "mention", ID: "event", WorkKind: "execution"}
	accepted, err := store.Accept(ctx, e, func(persistence.Tx) (string, error) { return "run", nil })
	require.NoError(t, err)
	require.True(t, accepted)
	job := channel.Action{Origin: o, Operation: "send", Kind: "account", Target: "me", Body: "queued"}
	require.NoError(t, store.Queue(ctx, "job", job, time.Now()))
	work := router.ForWork("task", "run")
	// Default selection changes should not invalidate work already bound to this account.
	readAssignment := func() channel.Assignment {
		t.Helper()
		a, err := store.Assignment(ctx, project.ID, c.ID)
		require.NoError(t, err)
		return a
	}
	_, err = store.Assignment(context.Background(), project.ID, c.ID)
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	initial := readAssignment()
	require.NoError(t, store.Assign(ctx, project.ID, c.ID, true, true, initial.Revision))
	require.ErrorIs(t, store.Assign(ctx, project.ID, c.ID, true, false, initial.Revision), channel.ErrConflict)
	current := readAssignment()
	require.True(t, current.Default)
	require.Greater(t, current.Revision, initial.Revision)
	// The edit lands after authorization, while waiting for the final lease renewal.
	r := *router
	r.connections = dispatchTestStore{store, func() {
		c.DisplayName = "renamed"
		require.NoError(t, store.Save(ctx, c, 1))
	}}
	require.NoError(t, r.DeliverJob(ctx, "job"))
	require.Empty(t, writes)
	state, err := env.Fixtures.ChannelDeliveryState(ctx, "job")
	require.NoError(t, err)
	require.Equal(t, "retry", state)
	require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, "job", 62))
	reload()
	req := SendMessageRequest{Target: "x:me", Message: "update"}
	result := work.Send(ctx, project.ID, req)
	require.True(t, result.OK, result.Error)
	require.Len(t, writes, 1)
	require.EqualValues(t, 2, (<-writes).Origin.Revision)
	c.CredentialRef = "rotated"
	require.NoError(t, store.Save(ctx, c, 2))
	require.False(t, work.Send(ctx, project.ID, req).OK)
	reload()
	require.NoError(t, store.Assign(ctx, project.ID, c.ID, true, false, current.Revision))
	require.NoError(t, router.DeliverJob(ctx, "job"))
	require.Len(t, writes, 1)
	require.EqualValues(t, 3, (<-writes).Origin.Revision)
	require.ErrorIs(t, router.DeliverJob(ctx, "job"), channel.ErrUnavailable)
	require.Empty(t, writes)
	require.True(t, work.HandleReply(ctx, &models.Task{ProjectID: project.ID}, ChannelReplyContext{}, "done", ""))
	require.Len(t, writes, 1)
	reply := <-writes
	require.Equal(t, "post", reply.Thread)
	require.Equal(t, "conversation", reply.Target)
	o.Revision = 3
	require.Equal(t, o, reply.Origin)
	require.NoError(t, store.Assign(ctx, project.ID, c.ID, false, false, readAssignment().Revision))
	revoked := readAssignment()
	require.False(t, revoked.Active)
	require.NoError(t, store.Assign(ctx, project.ID, c.ID, true, false, revoked.Revision))
	require.False(t, work.Send(ctx, project.ID, req).OK)
	require.Empty(t, writes)
}

func TestChannelManagedIsolationAndReplay(t *testing.T) {
	ctx, env, _, _, _, _, _, first, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, Role: "owner"})
	second := &models.Project{Name: "Second"}
	require.NoError(t, env.Projects.Create(testOrgContext(t), second))
	s := env.ChannelConnections
	m := channel.NewManager(2, s)
	defer m.Shutdown(ctx)
	writes := make(chan channel.Action, 20)
	started := map[string]chan channel.Generation{"a": make(chan channel.Generation, 1), "b": make(chan channel.Generation, 1)}
	m.Register("x", func(ctx context.Context, c channel.Connection) (channel.Runtime, error) {
		return &channelFixture{c, started[c.ID], writes}, nil
	})
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	r.ConfigureConnections(s, m, func(ctx context.Context, a channel.Action) error {
		if a.Origin.Principal != models.BootstrapUserID || a.Body == "deny" {
			return authz.ErrDenied
		}
		return nil
	})
	for id, p := range map[string]string{"a": first.ID, "b": second.ID} {
		c := channel.Connection{ID: id, Account: "account" + id, Provider: "x", Scope: "fixture", OwnerKind: "organization", OwnerID: "default", CredentialRef: "ref-" + id, Enabled: true}
		require.ErrorIs(t, s.Save(context.Background(), c, 0), persistence.ErrProjectDenied)
		require.NoError(t, s.Save(ctx, c, 0))
		require.NoError(t, s.Assign(ctx, p, id, true, false, 0))
	}
	all, err := s.Desired(ctx)
	require.NoError(t, err)
	require.NoError(t, m.Reload(all))
	verify := func(ctx context.Context, o channel.Origin) (models.Principal, error) {
		if o.Sender != "allowed" {
			return models.Principal{}, authz.ErrDenied
		}
		return models.Principal{UserID: models.BootstrapUserID, Role: "owner"}, nil
	}
	for id, p := range map[string]string{"a": first.ID, "b": second.ID} {
		var g channel.Generation
		select {
		case g = <-started[id]:
		case <-time.After(5 * time.Second):
			t.Fatal("start")
		}
		e := channel.Event{Origin: channel.Origin{Provider: "x", ConnectionID: id, Scope: "fixture", Account: "account" + id, Sender: "denied", Conversation: "conversation", Parent: "post"}, Lease: g.Lease, Kind: "mention", ID: "same", TargetKind: "account", Checkpoint: "cursor" + id, WorkKind: "task"}
		task := &models.Task{ProjectID: p, Title: "fixture", Category: models.CategoryBacklog, Status: models.StatusPending, CreatedVia: "x"}
		calls := 0
		work := func(ctx context.Context, tx persistence.Tx, o channel.Origin) (string, error) {
			calls++
			if err := env.Tasks.CreateInTx(ctx, tx, task); err != nil {
				return "", err
			}
			return task.ID, nil
		}
		_, err = r.Receive(ctx, e, verify, work)
		require.ErrorIs(t, err, authz.ErrDenied)
		e.Origin.Sender = "allowed"
		accepted, err := r.Receive(ctx, e, verify, work)
		require.NoError(t, err)
		require.True(t, accepted)
		accepted, err = r.Receive(ctx, e, verify, work)
		require.NoError(t, err)
		require.False(t, accepted)
		require.Equal(t, 1, calls)
		cursor, _, err := s.Checkpoint(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "cursor"+id, cursor)
		require.NoError(t, env.Executions.Create(ctx, &models.Execution{ID: "execution" + id, TaskID: task.ID, Status: models.ExecCompleted}))
		require.True(t, r.ForWork(task.ID, "execution"+id).HandleReply(ctx, task, ChannelReplyContext{}, "answer", ""))
		require.Len(t, writes, 1)
		reply := <-writes
		require.Equal(t, id, reply.Origin.ConnectionID)
		require.Equal(t, "post", reply.Thread)
		require.Equal(t, p, reply.Origin.Project)
		require.True(t, r.ForWork(task.ID, "execution"+id).HandleReply(ctx, task, ChannelReplyContext{}, "again", ""))
		require.Empty(t, writes)
		result := r.Send(ctx, p, SendMessageRequest{Target: "x:me", Message: "post"})
		require.True(t, result.OK, result.Error)
		require.Equal(t, id, result.MessageID)
		require.Equal(t, id, (<-writes).Origin.ConnectionID)
		require.False(t, r.Send(ctx, p, SendMessageRequest{Target: "x:me", Message: "deny"}).OK)
		require.Empty(t, writes)
	}
	require.False(t, r.Send(ctx, second.ID, SendMessageRequest{Target: "x:me", ConnectionID: "a", Message: "wrong"}).OK)
	require.NoError(t, s.Assign(ctx, first.ID, "b", true, false, 0))
	_, err = s.Inbound(ctx, "b", "unbound", "")
	require.ErrorIs(t, err, channel.ErrUnavailable)
	require.Error(t, s.Bind(ctx, first.ID, "b", "conversation", "conversation"))
	require.NoError(t, s.Bind(ctx, first.ID, "b", "route", "room"))
	o, err := s.Inbound(ctx, "b", "conversation", "room")
	require.NoError(t, err)
	require.Equal(t, second.ID, o.Project)
	_, err = s.Resolve(ctx, first.ID, "x", "")
	require.ErrorIs(t, err, channel.ErrUnavailable)
	require.NoError(t, s.Assign(ctx, first.ID, "b", true, true, 1))
	o, err = s.Resolve(ctx, first.ID, "x", "")
	require.NoError(t, err)
	require.Equal(t, "b", o.ConnectionID)
	req := SendMessageRequest{Target: "x:me", Message: "send"}
	require.True(t, r.Send(ctx, first.ID, req).OK)
	require.Equal(t, "b", (<-writes).Origin.ConnectionID)
	req.ConnectionID = "a"
	require.True(t, r.Send(ctx, first.ID, req).OK)
	require.Equal(t, "a", (<-writes).Origin.ConnectionID)
	o, err = s.Resolve(ctx, first.ID, "x", "a")
	require.NoError(t, err)
	o.Principal = models.BootstrapUserID
	a := channel.Action{Origin: o, Operation: "send", Kind: "account", Target: "me", Body: "job"}
	require.NoError(t, s.Queue(ctx, "job", a, time.Now()))
	_, claim, err := s.Claim(ctx, "job")
	require.NoError(t, err)
	require.NoError(t, s.Finish(ctx, "job", claim, channel.Result{SafeToRetry: true}, time.Now()))
	require.NoError(t, s.Assign(ctx, first.ID, "a", false, false, 1))
	require.NoError(t, r.DeliverJob(ctx, "job"))
	require.Error(t, r.DeliverJob(ctx, "job"))
	require.Empty(t, writes)
	require.False(t, r.Send(ctx, first.ID, req).OK)
	require.NoError(t, s.Assign(ctx, first.ID, "a", true, false, 2))
	m.Stop("a")
	require.False(t, r.Send(ctx, first.ID, req).OK)
	require.Empty(t, writes)
	req.ConnectionID = "b"
	require.True(t, r.Send(ctx, first.ID, req).OK)
	require.Equal(t, "b", (<-writes).Origin.ConnectionID)
}

func TestChannelLegacyAuthorizationCompatibility(t *testing.T) {
	ctx, env, _, _, _, auth, _, p, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	require.NoError(t, auth.Create(ctx, &models.EmailAuthorizedSender{ProjectID: p.ID, EmailAddress: "inbox@example.org", AddedBy: "fixture"}))
	m := channel.NewManager(2, env.ChannelConnections)
	defer m.Shutdown(ctx)
	r.ConfigureConnections(env.ChannelConnections, m, env.ChannelConnections.Authorize)
	access := NewProjectAccessService(env.ProjectAccess)
	r.SetProjectAuthorization(access, false)
	req := SendMessageRequest{Target: "email:inbox@example.org", Message: "fixture"}
	require.Equal(t, "project not found", r.Send(ctx, p.ID, req).Error)
	actor := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	// An authorized recipient never substitutes for a mailbox assignment.
	unassigned := func(ctx context.Context) {
		t.Helper()
		result := r.Send(ctx, p.ID, req)
		require.False(t, result.OK)
		require.Contains(t, result.Error, "assigned Email mailbox")
	}
	unassigned(actor)
	req.ConnectionID = "removed"
	require.False(t, r.Send(actor, p.ID, req).OK)
	r.SetProjectAuthorization(access, true)
	req.ConnectionID = ""
	unassigned(ctx)
	req.Target = "email:other@example.org"
	require.False(t, r.Send(ctx, p.ID, req).OK)
}

func TestChannelBackgroundCompletion(t *testing.T) {
	discord, env, _, projects, tasks, _, threads := newDiscordServiceForTest(t)
	ctx := testOrgContext(t)
	project := models.Project{Name: "Background replies"}
	require.NoError(t, projects.Create(ctx, &project))
	task := models.Task{ProjectID: project.ID, Title: "Fixture", Category: models.CategoryActive, Status: models.StatusCompleted, CreatedVia: models.TaskOriginDiscord}
	require.NoError(t, tasks.Create(ctx, &task))
	require.NoError(t, threads.Upsert(ctx, &models.DiscordTaskContext{TaskID: task.ID, DiscordChannelID: "legacy", DiscordMessageID: "old", DiscordUserID: "user"}))
	legacy := 0
	discord.sendMessageFunc = func(_, _, _ string) (string, error) {
		legacy++
		return "fixture", nil
	}
	store := env.ChannelConnections
	manager := channel.NewManager(1, store)
	defer manager.Shutdown(ctx)
	started := make(chan channel.Generation, 1)
	writes := make(chan channel.Action, 5)
	manager.Register("discord", func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
		return &channelFixture{c, started, writes}, nil
	})
	router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	router.ConfigureConnections(store, manager, func(context.Context, channel.Action) error { return nil })
	worker := &LLMService{channelMessageRouter: router, discordSvc: discord}
	worker.notifyBackgroundCompletion(ctx, task, &models.Execution{ID: "legacy", Status: models.ExecCompleted, Output: "done"})
	worker.notifyBackgroundCompletion(ctx, task, &models.Execution{ID: "legacy-cancel", Status: models.ExecCancelled, ErrorMessage: "cancelled"})
	require.Equal(t, 1, legacy)

	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	c := channel.Connection{ID: "bot", Provider: "discord", Account: "42", Scope: "fixture", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
	require.NoError(t, store.Save(owner, c, 0))
	require.NoError(t, store.Assign(owner, project.ID, c.ID, true, false, 0))
	require.NoError(t, router.ReloadConnections(persistence.WithServerMaintenance(ctx)))
	var generation channel.Generation
	select {
	case generation = <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("fixture failed to start")
	}
	o, err := store.Inbound(ctx, c.ID, "room", "")
	require.NoError(t, err)
	o.Principal, o.Sender, o.TargetKind, o.Parent = models.BootstrapUserID, "user", "channel", "parent"
	for _, exec := range []*models.Execution{
		{ID: "success", Status: models.ExecCompleted, Output: "done"},
		{ID: "failure", Status: models.ExecFailed, ErrorMessage: "failed"},
		{ID: "cancel", Status: models.ExecCancelled, ErrorMessage: "cancelled"},
		{ID: "offline", Status: models.ExecCompleted, Output: "blocked"},
	} {
		e := channel.Event{Origin: o, Lease: generation.Lease, ID: exec.ID, Kind: "message", WorkKind: "execution"}
		accepted, err := store.Accept(ctx, e, func(persistence.Tx) (string, error) { return exec.ID, nil })
		require.NoError(t, err)
		require.True(t, accepted)
		if exec.ID == "offline" {
			manager.Stop(c.ID)
		}
		worker.notifyBackgroundCompletion(ctx, task, exec)
		if exec.ID != "offline" {
			require.Len(t, writes, 1)
			a := <-writes
			require.Equal(t, c.ID, a.Origin.ConnectionID)
			require.Equal(t, "parent", a.Thread)
			require.Equal(t, exec.Output+exec.ErrorMessage, a.Body)
		}
		require.Empty(t, writes)
		require.Equal(t, 1, legacy)
	}
}

func TestChannelFollowupKeepsCallerOrigin(t *testing.T) {
	ctx, env, _, _, _, _, _, project, router, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	store := env.ChannelConnections
	manager := channel.NewManager(2, store)
	defer manager.Shutdown(ctx)
	started := map[string]chan channel.Generation{"slack": make(chan channel.Generation, 1), "discord": make(chan channel.Generation, 1)}
	writes := make(chan channel.Action, 2)
	factory := func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
		return &channelFixture{c, started[c.ID], writes}, nil
	}
	router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	router.ConfigureConnections(store, manager, func(context.Context, channel.Action) error { return nil })
	for _, provider := range []string{"slack", "discord"} {
		manager.Register(provider, factory)
		c := channel.Connection{ID: provider, Provider: provider, Account: provider + "bot", Scope: "fixture", OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
		require.NoError(t, store.Save(ctx, c, 0))
		require.NoError(t, store.Assign(ctx, project.ID, c.ID, true, false, 0))
	}
	require.NoError(t, router.ReloadConnections(ctx))
	agent := &models.LLMConfig{Name: "Followup", Provider: models.ProviderTest, Model: "test"}
	require.NoError(t, env.LLMConfigs.Create(ctx, agent))
	task := &models.Task{ProjectID: project.ID, Title: "Followup", Category: models.CategoryBacklog, Status: models.StatusPending, AgentID: &agent.ID, CreatedVia: models.TaskOriginSlack}
	require.NoError(t, env.Tasks.Create(ctx, task))
	origin := func(provider string) channel.Origin {
		o, err := store.Inbound(ctx, provider, provider+"-room", "")
		require.NoError(t, err)
		o.Principal, o.Sender, o.TargetKind, o.Parent = models.BootstrapUserID, "sender", "channel", provider+"-parent"
		return o
	}
	original, caller := origin("slack"), origin("discord")
	caller.Principal = discordTestMember(t, env, "bob")
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project.ID, caller.Principal, "editor"))
	for _, o := range []channel.Origin{original, caller} {
		var g channel.Generation
		select {
		case g = <-started[o.ConnectionID]:
		case <-time.After(5 * time.Second):
			t.Fatal("startup timed out")
		}
		kind, id := "task", task.ID
		if o.Provider == "discord" {
			kind, id = "execution", "caller"
		}
		ok, err := store.Accept(ctx, channel.Event{Origin: o, Lease: g.Lease, Kind: "message", ID: o.Parent, WorkKind: kind}, func(persistence.Tx) (string, error) { return id, nil })
		require.NoError(t, err)
		require.True(t, ok)
	}
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: caller.Principal, OrgID: models.DefaultOrgID})
	var run ChannelTaskRunRequest
	opts := channelThreadActionHandlerOptions{
		ProjectID: project.ID, Platform: "discord", Source: "discord",
		TaskRepo: env.Tasks, ExecRepo: env.Executions, ThreadInputRepo: env.ThreadInputs, LLMConfigRepo: env.LLMConfigs,
		ChannelMessageRouter: router.ForWork("source", "caller"),
		ReplyContext:         ChannelReplyContext{Source: "discord", ConnectionID: "discord"},
		ChannelTaskRunner:    func(_ context.Context, req ChannelTaskRunRequest) { run = req },
	}
	request := SendToTaskRequest{TaskID: task.ID, Message: "continue"}
	result, err := runChannelSendToTaskAction(ctx, opts, request)
	require.NoError(t, err)
	require.Contains(t, result, "Sent message")
	got, err := store.Origin(ctx, "execution", run.ExecID)
	require.NoError(t, err)
	require.Equal(t, caller, got)
	require.True(t, router.ForWork(task.ID, run.ExecID).HandleReply(ctx, task, run.ReplyContext, "done", ""))
	require.Len(t, writes, 1)
	reply := <-writes
	require.Equal(t, caller.Conversation, reply.Target)
	require.Equal(t, caller.Parent, reply.Thread)
	require.Equal(t, caller.ConnectionID, reply.Origin.ConnectionID)
	got, err = store.Origin(ctx, "task", task.ID)
	require.NoError(t, err)
	require.Equal(t, original, got)

	t.Run("forward Discord turn from Slack task", func(t *testing.T) {
		require.NoError(t, env.Executions.MarkRunning(ctx, run.ExecID))
		next := &models.Task{ProjectID: project.ID, Title: "Documentation", Category: models.CategoryBacklog, Status: models.StatusPending, AgentID: &agent.ID}
		require.NoError(t, env.Tasks.Create(ctx, next))
		// The bot builds the tools with only the task ID. The active run is
		// supplied by the executor when the model actually calls send_to_task.
		forward := opts
		forward.Surface = chatcontrol.SurfaceDiscord
		forward.ChannelMessageRouter = router.ForWork(task.ID)
		var nextRun ChannelTaskRunRequest
		forward.ChannelTaskRunner = func(_ context.Context, req ChannelTaskRunRequest) { nextRun = req }
		tools := GuardSteeredTools(buildFullChannelActionToolRuntime(forward.Surface, buildChannelThreadActionHandlers(forward)), env.ThreadInputs, run.ExecID)
		send := func(mode TaskDeliveryMode, expected string) {
			t.Helper()
			data, err := json.Marshal(SendToTaskRequest{TaskID: next.ID, Mode: mode, Message: "Document the changes"})
			require.NoError(t, err)
			out, handled, failed, err := tools.Executor(ctx, "send_to_task", data)
			require.NoError(t, err)
			require.True(t, handled)
			require.False(t, failed)
			require.Contains(t, out, expected)
			require.Empty(t, forward.ChannelMessageRouter.execution)
		}
		send(DeliveryQueue, "Sent message")
		origin, err := store.Origin(ctx, "execution", nextRun.ExecID)
		require.NoError(t, err)
		require.Equal(t, caller, origin)
		require.NoError(t, env.Executions.MarkRunning(ctx, nextRun.ExecID))
		send(DeliveryQueue, "Queued message")
		send(DeliverySteer, "Steering accepted")
		pending, err := env.ThreadInputs.ListPendingForTask(ctx, next.ID)
		require.NoError(t, err)
		require.Len(t, pending, 2)
		for _, in := range pending {
			origin, err := store.Origin(ctx, "input", in.ID)
			require.NoError(t, err)
			require.Equal(t, caller, origin)
			require.Equal(t, caller.Principal, in.AuthorUserID)
		}
	})

	require.NoError(t, env.Executions.Complete(ctx, run.ExecID, models.ExecFailed, "", "failure", 0, 0))
	require.NoError(t, env.Tasks.UpdateStatus(ctx, task.ID, models.StatusFailed))
	retry := &models.Execution{TaskID: task.ID, AgentConfigID: agent.ID, IsFollowup: true}
	input := &models.ThreadInput{RetrySourceExecutionID: run.ExecID, ConnectionID: original.ConnectionID, Source: models.TaskOriginWeb}
	admitted, err := env.Executions.CreateDirectTaskFollowupOrQueue(ctx, retry, input)
	require.ErrorIs(t, err, persistence.ErrProjectDenied)
	require.False(t, admitted)
	input.ConnectionID = ""
	retry.ID = ""
	admitted, err = env.Executions.CreateDirectTaskFollowupOrQueue(ctx, retry, input)
	require.NoError(t, err)
	require.True(t, admitted)
	got, err = store.Origin(ctx, "execution", retry.ID)
	require.NoError(t, err)
	require.Equal(t, caller, got)

	// If admission finds a busy task the same caller must follow the queued input.
	result, err = runChannelSendToTaskAction(ctx, opts, request)
	require.NoError(t, err)
	require.Contains(t, result, "Queued message")
	pending, err := env.ThreadInputs.ListPendingForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	got, err = store.Origin(ctx, "input", pending[0].ID)
	require.NoError(t, err)
	require.Equal(t, caller, got)
	request.Mode = DeliverySteer
	// A queued execution has no active turn yet. The steer should queue exactly once.
	result, err = runChannelSendToTaskAction(ctx, opts, request)
	require.NoError(t, err)
	require.Contains(t, result, "mode=queue")
	pending, err = env.ThreadInputs.ListPendingForTask(ctx, task.ID)
	require.NoError(t, err)
	require.Len(t, pending, 2)
	require.NoError(t, env.Executions.MarkRunning(ctx, retry.ID))
	result, err = runChannelSendToTaskAction(ctx, opts, request)
	require.NoError(t, err)
	steers, err := env.ThreadInputs.PreparePendingSteering(ctx, retry.ID, retry.ID)
	require.NoError(t, err)
	require.Len(t, steers, 1)
	require.Contains(t, result, steers[0].ID)
	got, err = store.Origin(ctx, "input", steers[0].ID)
	require.NoError(t, err)
	require.Equal(t, caller, got)
}

func TestChannelSharedDestinationUsesOriginatingAccount(t *testing.T) {
	ctx, env, _, _, _, _, _, project, router, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID})
	store := env.ChannelConnections
	manager := channel.NewManager(2, store)
	defer manager.Shutdown(ctx)
	started := map[string]chan channel.Generation{"sales": make(chan channel.Generation, 1), "support": make(chan channel.Generation, 1)}
	writes := make(chan channel.Action, 8)
	manager.Register("slack", func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
		return &channelFixture{c, started[c.ID], writes}, nil
	})
	router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	router.ConfigureConnections(store, manager, func(context.Context, channel.Action) error { return nil })
	for id := range started {
		c := channel.Connection{ID: id, Provider: "slack", Scope: "team", Account: id, OwnerKind: "organization", OwnerID: "default", Enabled: true, CredentialRef: "fixture"}
		require.NoError(t, store.Save(ctx, c, 0))
		require.NoError(t, store.Assign(ctx, project.ID, id, true, false, 0))
	}
	require.NoError(t, router.ReloadConnections(ctx))
	req := SendMessageRequest{Target: "slack:C123", Message: "fixture"}
	require.False(t, router.Send(ctx, project.ID, req).OK)
	for id, ready := range started {
		var g channel.Generation
		select {
		case g = <-ready:
		case <-time.After(5 * time.Second):
			t.Fatal("fixture startup timed out")
		}
		o, err := store.Inbound(ctx, id, "C123", "")
		require.NoError(t, err)
		o.Sender, o.Principal = "sender", models.BootstrapUserID
		taskID := "task-" + id
		accepted, err := store.Accept(ctx, channel.Event{Origin: o, Lease: g.Lease, Kind: "message", ID: "event", WorkKind: "task"}, func(persistence.Tx) (string, error) { return taskID, nil })
		require.NoError(t, err)
		require.True(t, accepted)
		result := router.ForWork(taskID).Send(ctx, project.ID, req)
		require.True(t, result.OK, result.Error)
		require.Equal(t, id, result.MessageID)
		require.Len(t, writes, 1)
		require.Equal(t, id, (<-writes).Origin.ConnectionID)
	}
	req.ConnectionID = "support"
	require.False(t, router.ForWork("task-sales").Send(ctx, project.ID, req).OK)
	require.Empty(t, writes)
}

func TestChannelDeliveryRetryDue(t *testing.T) {
	now := time.Unix(100, 0)
	result := channel.Result{SafeToRetry: true}
	require.Equal(t, now.Add(time.Minute), deliveryRetryDue(now, result))
	result.RetryAfter = 15 * time.Minute
	require.Equal(t, now.Add(15*time.Minute), deliveryRetryDue(now, result))
	result.RetryAfter = 5 * time.Second
	require.Equal(t, now.Add(6*time.Second), deliveryRetryDue(now.Add(time.Millisecond), result))
	result.MessageID = "partial"
	require.Zero(t, deliveryRetryDue(now, result))
	require.Zero(t, deliveryRetryDue(now, channel.Result{RetryAfter: time.Minute}))
}
