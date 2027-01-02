package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

func setTestMessageRule(t *testing.T, ctx context.Context, store any, project, id, dest string) {
	t.Helper()
	db := store.(projectChannels)
	rows, err := db.ProjectChannels(ctx, project, nil, false)
	require.NoError(t, err)
	for _, a := range rows {
		if a.ID == id {
			a.Routes = []models.ChannelRule{{Destination: dest, Priority: 3, Title: "From {{message}}", Prompt: "Handle {{message}}", Defaults: models.WebhookTaskDefaults{Category: models.CategoryBacklog}}}
			_, err = db.ProjectChannels(ctx, project, []models.ChannelAccess{a}, true)
			require.NoError(t, err)
			return
		}
	}
	t.Fatal("missing account")
}

func TestChannelAccessEmailTaskTitles(t *testing.T) {
	h, ctx, p, cfg := newMailboxPollFixture(t)
	db := h.env.ChannelConnections
	nativePolicy(t, ctx, db, h.project.ID, "email", nativeMode("inbound.sender", "all"))
	routes := db.(projectChannels)
	rows, err := routes.ProjectChannels(ctx, h.project.ID, nil, true)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	rows[0].Routes = []models.ChannelRule{{Destination: "task", Priority: 2, Defaults: models.WebhookTaskDefaults{Category: models.CategoryBacklog}}}
	_, err = routes.ProjectChannels(ctx, h.project.ID, rows, true)
	require.NoError(t, err)

	const sender = "newmail@example.com"
	client := newFakeEmailIMAPClient(
		testIMAPMessageWithBody(1, "Login broken", sender, "Cannot sign in"),
		testIMAPMessageWithBody(2, "Checkout failed", sender, "Cannot pay"),
		testIMAPMessageWithBody(3, "", sender, "No subject"),
	)
	h.svc.connectIMAP = func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) { return client, nil }
	require.NoError(t, h.svc.pollOnce(context.WithValue(ctx, mailboxKey{}, p), cfg))
	tasks, err := h.taskRepo.ListByProject(ctx, h.project.ID, "")
	require.NoError(t, err)
	require.Len(t, tasks, 3)
	prompts := map[string]string{}
	for _, task := range tasks {
		prompts[task.Title] = task.Prompt
	}
	require.Equal(t, "[Email from: newmail@example.com]\n[Subject: Login broken]\n\nCannot sign in", prompts["Login broken"])
	require.Contains(t, prompts["Checkout failed"], "Cannot pay")
	require.Contains(t, prompts["[Email from: newmail@example.com]"], "No subject")
}

func TestChannelAccessMessageRules(t *testing.T) {
	t.Run("mailbox", func(t *testing.T) {
		h, ctx, p, cfg := newMailboxPollFixture(t)
		db := h.env.ChannelConnections
		nativePolicy(t, ctx, db, h.project.ID, "email", nativeMode("inbound.sender", "all"))
		setTestMessageRule(t, ctx, db, h.project.ID, p.c.ID, "task")
		client := newFakeEmailIMAPClient(testIMAPMessageWithBody(1, "shared", "newmail@example.com", "received request"))
		h.svc.connectIMAP = func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) { return client, nil }
		require.NoError(t, h.svc.pollOnce(context.WithValue(ctx, mailboxKey{}, p), cfg))
		require.Equal(t, []uint32{1}, client.seenIDs())
		tasks, err := h.taskRepo.ListByProject(ctx, h.project.ID, "")
		require.NoError(t, err)
		require.Len(t, tasks, 1)
		require.Equal(t, models.CategoryBacklog, tasks[0].Category)
		require.Equal(t, "From [Email from: newmail@example.com]\n[Subject: shared]\n\nreceived request", tasks[0].Title)
		require.Contains(t, tasks[0].Prompt, "received request")
	})
	t.Run("mentions", func(t *testing.T) {
		ctx, r, _, g := setupXPoll(t)
		o, err := r.db.Inbound(ctx, g.C.ID, "99", g.C.Account)
		require.NoError(t, err)
		r.base.taskSvc = NewTaskService(r.base.taskRepo, nil, nil)
		r.lease = "poll"
		for _, run := range []struct{ id, dest string }{{"100", "off"}, {"101", "task"}} {
			setTestMessageRule(t, ctx, r.db, o.Project, g.C.ID, run.dest)
			require.NoError(t, r.stageMention(ctx, xActivity{Payload: XTweet{ID: run.id, AuthorID: "77", Text: "hello"}}))
			require.NoError(t, r.processNextMention(ctx))
			m, err := r.db.XNextMention(ctx, g.C.ID, "poll")
			require.NoError(t, err)
			require.Zero(t, m.Seq)
		}
		tasks, err := r.base.taskRepo.ListByProject(ctx, o.Project, "")
		require.NoError(t, err)
		require.Len(t, tasks, 1)
		require.Equal(t, "Handle hello", tasks[0].Prompt)
	})
}

func toggleProjectAccess(t *testing.T, ctx context.Context, r *ChannelMessageRouter, project, id string, active bool) string {
	t.Helper()
	rows, _, err := r.ProjectChannels(ctx, project, nil, false)
	require.NoError(t, err)
	for _, a := range rows {
		if a.ID == id {
			require.NotEqual(t, active, a.Active)
			a.Active, a.Default = active, false
			_, warning, err := r.ProjectChannels(ctx, project, []models.ChannelAccess{a}, false)
			require.NoError(t, err)
			return warning
		}
	}
	t.Fatal("missing account", id)
	return ""
}

type routeFailureStore struct {
	persistence.TaskStore
	project string
	failure error
}

func (s *routeFailureStore) CreateWithGoalAndCallback(ctx context.Context, task *models.Task, goal *models.TaskGoal, after func(persistence.Tx) error) error {
	if task.ProjectID == s.project && s.failure != nil {
		err := s.failure
		s.failure = nil
		return fmt.Errorf("creating routed task: %w", err)
	}
	return s.TaskStore.CreateWithGoalAndCallback(ctx, task, goal, after)
}

func TestEmailTaskRouteRejection(t *testing.T) {
	for _, mode := range []string{"single", "shared", "shared with timeout"} {
		t.Run(mode, func(t *testing.T) {
			h, ctx, p, cfg := newMailboxPollFixture(t)
			h.svc.SetAlertService(NewAlertService(h.env.Alerts, nil))
			db, project := h.env.ChannelConnections, h.project.ID
			nativePolicy(t, ctx, db, project, "email", nativeMode("inbound.sender", "all"))
			routes := db.(projectChannels)
			rows, err := routes.ProjectChannels(ctx, project, nil, true)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			rows[0].Routes = []models.ChannelRule{{Destination: "task", Agent: "removed-agent", Priority: 2, Defaults: models.WebhookTaskDefaults{Category: models.CategoryBacklog}}}
			_, err = routes.ProjectChannels(ctx, project, rows, true)
			require.NoError(t, err)
			other := &models.Project{Name: "Other"}
			if mode != "single" {
				require.NoError(t, h.env.Projects.Create(ctx, other))
				require.NoError(t, db.Assign(ctx, other.ID, p.c.ID, true, false, 0))
				nativePolicy(t, ctx, db, other.ID, "email", nativeMode("inbound.sender", "all"))
				setTestMessageRule(t, ctx, db, other.ID, p.c.ID, "task")
			}
			if mode == "shared with timeout" {
				store := &routeFailureStore{TaskStore: h.taskRepo, project: other.ID, failure: context.DeadlineExceeded}
				h.svc.taskSvc = NewTaskService(store, nil, nil)
			}
			const sender = "private@example.com"
			client := newFakeEmailIMAPClient(testIMAPMessageWithBody(1, "private subject", sender, "private body"))
			h.svc.connectIMAP = func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) { return client, nil }
			poll := func() {
				t.Helper()
				require.NoError(t, h.svc.pollOnce(context.WithValue(ctx, mailboxKey{}, p), cfg))
			}
			checkTasks := func(id string, n int) {
				t.Helper()
				tasks, err := h.taskRepo.ListByProject(ctx, id, "")
				require.NoError(t, err)
				require.Len(t, tasks, n)
			}
			poll()
			checkTasks(project, 0)
			if mode == "shared with timeout" {
				checkTasks(other.ID, 0)
				require.Empty(t, client.seenIDs())
			}
			// Fixing the rule must only affect new mail, even while another project retries.
			setTestMessageRule(t, ctx, db, project, p.c.ID, "task")
			poll()
			poll()
			checkTasks(project, 0)
			if mode == "single" {
				require.Empty(t, client.seenIDs())
				require.Equal(t, 1, client.fullBodyFetches)
			} else {
				checkTasks(other.ID, 1)
				require.Equal(t, []uint32{1}, client.seenIDs())
				alerts, err := h.env.Alerts.ListByProject(ctx, other.ID, 10)
				require.NoError(t, err)
				require.Empty(t, alerts)
			}
			alerts, err := h.env.Alerts.ListByProject(ctx, project, 10)
			require.NoError(t, err)
			require.Len(t, alerts, 1)
			require.Equal(t, "email", alerts[0].Source)
			require.Contains(t, alerts[0].Message, "Routing")
			require.NotContains(t, fmt.Sprint(alerts[0]), "private")
			client.setMessage(testIMAPMessageWithBody(2, "new request", sender, "fresh message"))
			poll()
			checkTasks(project, 1)
		})
	}
}

func TestXTaskRouteFailure(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure error
		retry   bool
	}{
		{"denied", persistence.ErrProjectDenied, false},
		{"invalid", ErrTaskPromptRequired, false},
		{"timeout", context.DeadlineExceeded, true},
		{"database", fmt.Errorf("database is busy"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, r, _, g := setupXPoll(t)
			o, err := r.db.Inbound(ctx, g.C.ID, "99", g.C.Account)
			require.NoError(t, err)
			store := &routeFailureStore{TaskStore: r.base.taskRepo, project: o.Project, failure: tc.failure}
			r.base.taskSvc = NewTaskService(store, nil, nil)
			r.lease = "poll"
			setTestMessageRule(t, ctx, r.db, o.Project, g.C.ID, "task")
			stage := func(id string) {
				require.NoError(t, r.stageMention(ctx, xActivity{Payload: XTweet{ID: id, AuthorID: "77", Text: "event " + id}}))
			}
			stage("100")
			stage("101")
			err = r.processNextMention(ctx)
			if tc.retry {
				require.ErrorIs(t, err, tc.failure)
				m, err := r.db.XNextMention(ctx, g.C.ID, r.lease)
				require.NoError(t, err)
				require.Equal(t, "100", m.ID)
				require.NoError(t, r.processNextMention(ctx))
			} else {
				require.NoError(t, err)
			}
			m, err := r.db.XNextMention(ctx, g.C.ID, r.lease)
			require.NoError(t, err)
			require.Equal(t, "101", m.ID)
			require.NoError(t, r.processNextMention(ctx))
			stage("101")
			m, err = r.db.XNextMention(ctx, g.C.ID, r.lease)
			require.NoError(t, err)
			require.Zero(t, m.Seq)
			tasks, err := r.base.taskRepo.ListByProject(ctx, o.Project, "")
			require.NoError(t, err)
			var got []string
			for _, task := range tasks {
				got = append(got, task.Prompt)
			}
			want := []string{"Handle event 101"}
			if tc.retry {
				want = append(want, "Handle event 100")
			}
			require.ElementsMatch(t, want, got)
		})
	}
}

func TestBotTaskRouteFailure(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			env, ctx, _, c, msg, r := inboundAccessFixture(t, provider)
			const project = "default"
			now := time.Now().Add(time.Minute)
			r.inboundNow = func() time.Time { return now }
			store := &routeFailureStore{TaskStore: env.Tasks, project: project}
			svc := NewTaskService(store, nil, nil)
			process := func() bool {
				return r.processInbound(t.Context(), c.ID, msg.lease, func(ctx context.Context, e channel.Event, body []byte) bool {
					return runChannelChatIngress(ctx, channelChatIngressOptions{
						Router: r, Platform: provider, Source: provider, ProjectID: project, Message: string(body), TaskSvc: svc, LLMConfigRepo: env.LLMConfigs,
					})
				})
			}
			emit := func(id string) {
				msg.id, msg.payload = id, []byte(id)
				require.True(t, r.receiveInstallation(ctx, msg))
			}
			// An agent removed since the rule was saved must not stall the conversation.
			accounts, _, err := r.ProjectChannels(ctx, project, nil, true)
			require.NoError(t, err)
			require.Len(t, accounts, 1)
			accounts[0].Routes = []models.ChannelRule{{Destination: "task", Agent: "removed-agent", Priority: 2, Defaults: models.WebhookTaskDefaults{Category: models.CategoryBacklog}}}
			_, _, err = r.ProjectChannels(ctx, project, accounts, true)
			require.NoError(t, err)
			emit("first")
			emit("second")
			require.True(t, process())
			rows, err := r.InboundMessages(ctx, project)
			require.NoError(t, err)
			require.Len(t, rows, 2)
			require.Equal(t, "failed", rows[0].Status)
			require.Equal(t, "access denied for the project or a configured resource", rows[0].Reason)
			require.False(t, rows[0].Retryable)
			require.ErrorIs(t, r.ChangeInbound(ctx, project, rows[0].ID, rows[0].Version, "retry"), channel.ErrConflict)

			// After fixing the route the next message can run without advancing the clock.
			setTestMessageRule(t, ctx, r.connections, project, c.ID, "task")
			require.True(t, process())
			store.failure = ErrTaskPromptRequired
			emit("invalid")
			require.True(t, process())

			// A timeout still preserves order and exposes only a safe failure reason.
			store.failure = context.DeadlineExceeded
			emit("third")
			emit("fourth")
			require.True(t, process())
			require.False(t, process())
			rows, err = r.InboundMessages(ctx, project)
			require.NoError(t, err)
			require.Len(t, rows, 4)
			require.Equal(t, "failed", rows[1].Status)
			require.Equal(t, "invalid task settings", rows[1].Reason)
			require.False(t, rows[1].Retryable)
			require.Equal(t, "pending", rows[2].Status)
			require.Equal(t, "task creation failed", rows[2].Reason)
			require.True(t, rows[2].Retryable)
			now = time.Unix(rows[2].Due, 0)
			require.True(t, process())
			require.True(t, process())
			emit("first")
			emit("second")
			require.False(t, process())
			tasks, err := env.Tasks.ListByProject(ctx, project, "")
			require.NoError(t, err)
			var prompts []string
			for _, task := range tasks {
				prompts = append(prompts, task.Prompt)
			}
			require.ElementsMatch(t, []string{"Handle second", "Handle third", "Handle fourth"}, prompts)

			r.SetAlertService(NewAlertService(env.Alerts, nil))
			accounts, _, err = r.ProjectChannels(ctx, project, nil, true)
			require.NoError(t, err)
			accounts[0].Routes = []models.ChannelRule{
				{Source: msg.target, Destination: "task", Priority: 2, Defaults: models.WebhookTaskDefaults{AgentID: "removed-model"}},
				{Destination: "task", Priority: 2},
			}
			accounts, _, err = r.ProjectChannels(ctx, project, accounts, true)
			require.NoError(t, err)
			emit("model-first")
			require.True(t, process())

			// Changing the fallback rule must not reissue the source's model alert.
			accounts[0].Routes[1].Priority++
			accounts, _, err = r.ProjectChannels(ctx, project, accounts, true)
			require.NoError(t, err)
			emit("model-second")
			require.True(t, process())
			rows, err = r.InboundMessages(ctx, project)
			require.NoError(t, err)
			require.Len(t, rows, 4)
			for _, row := range rows[2:] {
				require.Equal(t, "failed", row.Status)
				require.Equal(t, ErrRouteModelUnavailable.Error(), row.Reason)
				require.False(t, row.Retryable)
			}
			alerts, err := env.Alerts.ListByProject(ctx, project, 10)
			require.NoError(t, err)
			require.Len(t, alerts, 1)
			require.Contains(t, alerts[0].Message, "Routing")
			require.Contains(t, alerts[0].Message, msg.target)

			accounts[0].Routes[0].Defaults.AgentID = "another-removed-model"
			_, _, err = r.ProjectChannels(ctx, project, accounts, true)
			require.NoError(t, err)
			emit("different-model")
			require.True(t, process())
			alerts, err = env.Alerts.ListByProject(ctx, project, 10)
			require.NoError(t, err)
			require.Len(t, alerts, 2)

			// The same model on the fallback rule is a separate problem.
			setTestRouteModel(t, ctx, env.ChannelConnections, project, "another-removed-model")
			emit("fallback-model")
			require.True(t, process())
			alerts, err = env.Alerts.ListByProject(ctx, project, 10)
			require.NoError(t, err)
			require.Len(t, alerts, 3)

			replacement := &models.LLMConfig{Name: "Replacement", Provider: models.ProviderTest, Model: "test"}
			require.NoError(t, env.LLMConfigs.Create(ctx, replacement))
			setTestRouteModel(t, ctx, env.ChannelConnections, project, replacement.ID)
			emit("corrected")
			require.True(t, process())
			tasks, err = env.Tasks.ListByProject(ctx, project, "")
			require.NoError(t, err)
			require.Len(t, tasks, 4)
			for _, task := range tasks {
				if task.Prompt == "corrected" {
					require.Equal(t, &replacement.ID, task.AgentID)
					return
				}
			}
			t.Fatal("corrected route did not create a task")
		})
	}
}

func setTestRouteModel(t *testing.T, ctx context.Context, store any, project, id string) {
	t.Helper()
	db := store.(projectChannels)
	rows, err := db.ProjectChannels(ctx, project, nil, true)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	rows[0].Routes = []models.ChannelRule{{Destination: "task", Priority: 2, Defaults: models.WebhookTaskDefaults{Category: models.CategoryBacklog, AgentID: id}}}
	_, err = db.ProjectChannels(ctx, project, rows, true)
	require.NoError(t, err)
}

func TestEmailTaskRouteDeletedModel(t *testing.T) {
	h, ctx, p, cfg := newMailboxPollFixture(t)
	h.svc.SetAlertService(NewAlertService(h.env.Alerts, nil))
	h.svc.channelMessageRouter.SetAlertService(h.svc.alertSvc)
	db, project := h.env.ChannelConnections, h.project.ID
	nativePolicy(t, ctx, db, project, "email", nativeMode("inbound.sender", "all"))
	model := &models.LLMConfig{Name: "Selected", Provider: models.ProviderTest, Model: "test"}
	require.NoError(t, h.env.LLMConfigs.Create(ctx, model))
	setTestRouteModel(t, ctx, db, project, model.ID)
	require.NoError(t, h.env.LLMConfigs.Delete(ctx, model.ID))
	client := newFakeEmailIMAPClient(testIMAPMessageWithBody(1, "private subject", "private@example.com", "private body"), testIMAPMessageWithBody(2, "private second", "private@example.com", "private body"))
	h.svc.connectIMAP = func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) { return client, nil }
	poll := func(n int) {
		t.Helper()
		require.NoError(t, h.svc.pollOnce(context.WithValue(ctx, mailboxKey{}, p), cfg))
		tasks, err := h.taskRepo.ListByProject(ctx, project, "")
		require.NoError(t, err)
		require.Len(t, tasks, n)
	}
	poll(0)
	poll(0)
	require.Equal(t, [][]uint32{{1, 2}}, client.fullBodyFetchIDs)
	alerts, err := h.env.Alerts.ListByProject(ctx, project, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	require.Contains(t, alerts[0].Message, "model is unavailable")
	require.NotContains(t, fmt.Sprint(alerts), "private")
	setTestMessageRule(t, ctx, db, project, p.c.ID, "task")
	poll(0)
	client.setMessage(testIMAPMessageWithBody(3, "new request", "private@example.com", "fresh message"))
	poll(1)
}

func TestXTaskRouteDeletedModel(t *testing.T) {
	env := teststores.New(t)
	_, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
	ctx, r, _, g := setupXReceiver(t, env, base, project.ID, models.BootstrapUserID)
	base.channelMessageRouter.SetAlertService(NewAlertService(env.Alerts, nil))
	base.taskSvc = NewTaskService(env.Tasks, nil, nil)
	r.lease = "poll"
	setTestRouteModel(t, ctx, r.db, project.ID, "removed-model")
	for _, id := range []string{"100", "101", "102"} {
		require.NoError(t, r.stageMention(ctx, xActivity{Payload: XTweet{ID: id, AuthorID: "77", Text: "event " + id}}))
	}
	require.NoError(t, r.processNextMention(ctx))
	require.NoError(t, r.processNextMention(ctx))
	alerts, err := env.Alerts.ListByProject(ctx, project.ID, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	setTestMessageRule(t, ctx, r.db, project.ID, g.C.ID, "task")
	require.NoError(t, r.processNextMention(ctx))
	tasks, err := env.Tasks.ListByProject(ctx, project.ID, "")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	require.Equal(t, "Handle event 102", tasks[0].Prompt)
}

func TestRouteModelAlertAfterRecovery(t *testing.T) {
	env := teststores.New(t)
	_, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
	ctx, r, _, _ := setupXReceiver(t, env, base, project.ID, models.BootstrapUserID)
	base.channelMessageRouter.SetAlertService(NewAlertService(env.Alerts, nil))
	base.taskSvc = NewTaskService(env.Tasks, nil, nil)
	r.lease = "poll"
	catalog := env.LLMConfigs.(persistence.ProviderConnectionStore)
	admin := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	cfg := &models.LLMConfig{Name: "Selected", Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodAPIKey, APIKey: "fake", Model: "selected"}
	provider, err := catalog.CreateProviderConnection(admin, cfg, cfg.Name)
	require.NoError(t, err)
	setTestRouteModel(t, ctx, r.db, project.ID, cfg.ID)
	refresh := func(lifecycle string) {
		t.Helper()
		require.NoError(t, catalog.SaveProviderCatalog(admin, provider.ID, []models.DiscoveredModel{{ID: cfg.Model, Lifecycle: lifecycle, Visible: lifecycle == "active"}, {ID: "other", Visible: true}}, "live"))
	}
	deliver := func(id string, wantAlerts, wantTasks int) []models.Alert {
		t.Helper()
		require.NoError(t, r.stageMention(ctx, xActivity{Payload: XTweet{ID: id, AuthorID: "77", Text: "event " + id}}))
		require.NoError(t, r.processNextMention(ctx))
		alerts, err := env.Alerts.ListByProject(ctx, project.ID, 10)
		require.NoError(t, err)
		require.Len(t, alerts, wantAlerts)
		tasks, err := env.Tasks.ListByProject(ctx, project.ID, "")
		require.NoError(t, err)
		require.Len(t, tasks, wantTasks)
		return alerts
	}
	refresh("retired")
	first := deliver("100", 1, 0)[0]
	require.NoError(t, env.Alerts.MarkRead(ctx, project.ID, first.ID))
	refresh("retired")
	require.NoError(t, catalog.SetProviderDiscoveryError(admin, provider.ID, "timeout"))
	deliver("101", 1, 0)
	refresh("active")
	deliver("102", 1, 1)
	refresh("retired")
	deliver("103", 2, 1)
	refresh("retired")
	deliver("104", 2, 1)

	// A confirmed recovery between messages counts even if the route was idle.
	refresh("active")
	refresh("retired")
	deliver("105", 3, 1)
}

func TestRouteModelCatalog(t *testing.T) {
	env := teststores.New(t)
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := env.LLMConfigs
	providers := repo.(persistence.ProviderConnectionStore)
	cfg := &models.LLMConfig{Name: "Local test", Provider: models.ProviderAnthropic, AuthMethod: models.AuthMethodAPIKey, APIKey: "fake", Model: "selected"}
	provider, err := providers.CreateProviderConnection(ctx, cfg, cfg.Name)
	require.NoError(t, err)
	update := func(lifecycle string, visible bool) {
		t.Helper()
		require.NoError(t, providers.SaveProviderCatalog(ctx, provider.ID, []models.DiscoveredModel{{ID: "selected", Lifecycle: lifecycle, Visible: visible}, {ID: "other", Visible: true}}, "live"))
	}
	update("active", true)
	m, err := RouteModel(ctx, repo, cfg.ID)
	require.NoError(t, err)
	require.Equal(t, cfg.ID, m.ID)
	update("deprecated", false)
	require.NoError(t, providers.SetProviderDiscoveryError(ctx, provider.ID, "timeout"))
	_, err = RouteModel(ctx, repo, cfg.ID)
	require.NoError(t, err)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	_, err = RouteModel(cancelled, repo, cfg.ID)
	require.Error(t, err)
	require.Empty(t, taskRouteRejection(err))
	update("retired", false)
	_, err = RouteModel(ctx, repo, cfg.ID)
	require.ErrorIs(t, err, ErrRouteModelUnavailable)
	for _, id := range []string{"", models.TaskModelDefault, models.TaskModelAuto} {
		_, err = RouteModel(ctx, nil, id)
		require.NoError(t, err)
	}
}
