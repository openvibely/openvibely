package service

import (
	"context"
	"testing"

	"github.com/openvibely/openvibely/internal/models"
	"github.com/stretchr/testify/require"
)

func TestChannelAccessMessageRules(t *testing.T) {
	setRule := func(ctx context.Context, store any, project, id, dest string) {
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
	t.Run("mailbox", func(t *testing.T) {
		h, ctx, p, cfg := newMailboxPollFixture(t)
		db := h.env.ChannelConnections
		nativePolicy(t, ctx, db, h.project.ID, "email", nativeMode("inbound.sender", "all"))
		setRule(ctx, db, h.project.ID, p.c.ID, "task")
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
			setRule(ctx, r.db, o.Project, g.C.ID, run.dest)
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
