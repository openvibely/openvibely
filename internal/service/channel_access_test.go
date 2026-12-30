package service

import (
	"context"
	"fmt"
	"testing"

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

type xRouteFailureStore struct {
	persistence.TaskStore
	project string
	failure error
}

func (s *xRouteFailureStore) CreateWithGoalAndCallback(ctx context.Context, task *models.Task, goal *models.TaskGoal, after func(persistence.Tx) error) error {
	if task.ProjectID == s.project && s.failure != nil {
		err := s.failure
		s.failure = nil
		return fmt.Errorf("creating routed task: %w", err)
	}
	return s.TaskStore.CreateWithGoalAndCallback(ctx, task, goal, after)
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
			store := &xRouteFailureStore{TaskStore: r.base.taskRepo, project: o.Project, failure: tc.failure}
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
