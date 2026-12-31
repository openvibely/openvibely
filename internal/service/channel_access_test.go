package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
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
						Router: r, Platform: provider, Source: provider, ProjectID: project, Message: string(body), TaskSvc: svc,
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
		})
	}
}
