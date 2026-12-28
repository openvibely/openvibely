package service

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"fmt"
	"strings"
	"testing"

	"github.com/emersion/go-msgauth/dkim"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

func TestEmailSignedRunAs(t *testing.T) {
	h := newEmailPollReceiptTestHarness(t)
	ctx := models.WithPrincipal(h.ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := h.env.ChannelConnections
	r := NewChannelMessageRouter(h.env.ChannelTargets, h.env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(h.env.ProjectAccess), false)
	r.ConfigureConnections(db, nil, db.Authorize)
	h.svc.SetChannelMessageRouter(r)
	r.OpenNative(h.svc, nil, "")
	c := channel.Connection{Provider: "email", ID: "mail", Scope: "imap.example.org", Account: "team@example.org", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "channel_mailboxes", Revision: 1}
	require.NoError(t, db.Save(ctx, c, 0))
	a, b := h.project.ID, "default"
	for _, pid := range []string{a, b} {
		require.NoError(t, db.Assign(ctx, pid, c.ID, true, false, 0))
	}
	require.NoError(t, db.Acquire(ctx, c, "test"))
	pctx := context.WithValue(h.ctx, mailboxKey{}, mailboxPoll{c, "test"})
	alice, bob := discordTestMember(t, h.env, "alice"), discordTestMember(t, h.env, "bob")
	require.NoError(t, h.env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, a, alice, "editor"))
	const key = "inbound.sender"
	const sender = "alice@example.com"
	add := nativeList("", key, sender)
	all := nativeMode(key, "all")
	snap := nativePolicy(t, ctx, db, a, "email")
	for _, bad := range []channel.Edit{add, all, {IDs: []string{""}, Field: key, Op: "mode", Mode: "all", RunAs: bob}} {
		_, err := db.Permissions(ctx, a, []channel.Changes{{Provider: "email", Version: snap.Version, Edits: []channel.Edit{bad}}}, true)
		require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	}
	add.Members[0].RunAs = alice
	all.RunAs = bob
	nativePolicy(t, ctx, db, a, "email", add, nativeMode(key, "list"), nativeMode("actions.reply", "allow"), nativeList("", "outbound.email", sender))
	nativePolicy(t, ctx, db, b, "email", all)
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	timeout := false
	h.svc.emailLookupTXT = func(_ context.Context, name string) ([]string, error) {
		if timeout {
			return nil, context.DeadlineExceeded
		}
		return []string{"v=DKIM1; k=ed25519; p=" + base64.StdEncoding.EncodeToString(pub)}, nil
	}
	recipient := c.Account
	mail := func(i uint32, domain string) string {
		var buf bytes.Buffer
		raw := fmt.Sprintf("From: %s\r\nTo: %s\r\nSubject: Test\r\nMessage-ID: <message-%d@example.com>\r\n\r\nHello\r\n", sender, recipient, i)
		require.NoError(t, dkim.Sign(&buf, strings.NewReader(raw), &dkim.SignOptions{Domain: domain, Selector: "test", Signer: priv}))
		return buf.String()
	}
	var status emailPollStatus
	poll := func(i uint32, raw string) *fakeEmailIMAPClient {
		msg := testIMAPMessage(i, "Test", sender)
		msg.Body = testIMAPBodySections(raw)
		im := newFakeEmailIMAPClient(msg)
		h.svc.connectIMAP = func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) { return im, nil }
		status = emailPollStatus{}
		require.NoError(t, h.svc.pollInbox(pctx, EmailRuntimeConfig{Address: c.Account}, &status))
		return im
	}
	check := func(pid string, n int) channel.Origin {
		tasks, err := h.taskRepo.ListByProject(ctx, pid, "")
		require.NoError(t, err)
		require.Len(t, tasks, n)
		if n == 0 {
			return channel.Origin{}
		}
		o, err := db.Origin(ctx, "task", tasks[0].ID)
		require.NoError(t, err)
		require.True(t, o.EmailVerified)
		return o
	}
	require.False(t, poll(1, mail(1, "other.org")).seen[1])
	require.False(t, poll(2, strings.Replace(mail(2, "example.com"), "Hello", "changed", 1)).seen[2])
	require.False(t, poll(3, "Authentication-Results: mx.example.org; dkim=pass\r\nFrom: alice@example.com\r\nMessage-ID: <message-3@example.com>\r\n\r\nHello\r\n").seen[3])
	recipient = "unrelated@example.org"
	require.False(t, poll(7, mail(7, "example.com")).seen[7])
	require.False(t, status.verificationDelayed)
	recipient = c.Account
	runs := map[string]string{}
	h.svc.SetChannelChatRunner(func(ctx context.Context, req ChannelChatRunRequest) {
		actor, _ := models.PrincipalFromContext(ctx)
		runs[req.ProjectID] = actor.UserID
	})
	good := mail(4, "example.com")
	timeout = true
	require.False(t, poll(4, good).seen[4])
	require.True(t, status.verificationDelayed)
	timeout = false
	check(a, 0)
	check(b, 0)
	require.True(t, poll(4, good).seen[4])
	require.False(t, status.verificationDelayed)
	poll(4, good)
	require.Equal(t, map[string]string{a: alice, b: bob}, runs)
	o := check(a, 1)
	require.Equal(t, alice, o.Principal)
	require.Equal(t, bob, check(b, 1).Principal)
	reply := channel.Action{Origin: o, Operation: "reply", Kind: "email", Target: sender, Thread: o.Parent, Body: "ok"}
	actor := withChannelActor(ctx, alice)
	tasks, err := h.taskRepo.ListByProject(ctx, a, "")
	require.NoError(t, err)
	task := tasks[0]
	require.Equal(t, models.TaskOriginEmail, task.CreatedVia)
	worker := NewWorkerService(nil, 1, h.env.Projects)
	worker.SetRunAuthorization(h.env.RunIdentities, h.env.Organizations, h.env.ProjectAccess, false)
	run, err := worker.runPrincipalContext(h.ctx, task)
	require.NoError(t, err)
	principal, _ := models.PrincipalFromContext(run)
	require.Equal(t, alice, principal.UserID)
	execs, err := h.env.Executions.ListByTask(actor, task.ID)
	require.NoError(t, err)
	require.Len(t, execs, 1)
	require.NoError(t, h.env.RunIdentities.CheckExecutionGoal(actor, execs[0].ID, task.ID))
	require.Error(t, h.env.RunIdentities.RequireChannelTaskProvenance(ctx, task.ID))
	child := models.Task{ProjectID: a, Title: "email child", Category: models.CategoryBacklog, Status: models.StatusPending, Priority: 2}
	require.NoError(t, h.taskRepo.Create(persistence.WithFollowupOrigin(actor, o), &child))
	require.Equal(t, models.TaskOriginEmail, child.CreatedVia)
	require.NoError(t, h.env.RunIdentities.RequireChannelTaskProvenance(actor, child.ID))
	require.NoError(t, db.Authorize(actor, reply))
	require.True(t, poll(6, mail(6, "example.com")).seen[6])
	queued, err := h.threadInputRepo.ListPendingForChat(actor, a)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	require.Equal(t, alice, queued[0].AuthorUserID)
	claim := func() error {
		next := models.Task{Title: "queued mail", CreatedVia: models.TaskOriginEmail, ProjectID: a, Category: models.CategoryChat, Status: models.StatusRunning, Priority: 2}
		exec := models.Execution{AgentConfigID: h.agent.ID, Status: models.ExecRunning}
		return h.threadInputRepo.ClaimQueuedForChatExecution(actor, queued[0].ID, &next, &exec, nil, nil, nil)
	}
	nativePolicy(t, ctx, db, a, "email", nativeMode(key, "off"))
	require.ErrorIs(t, claim(), persistence.ErrProjectDenied)
	nativePolicy(t, ctx, db, a, "email", nativeMode(key, "list"))
	require.NoError(t, claim())
	require.NoError(t, h.env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, a, alice, "viewer"))
	require.Error(t, db.Authorize(actor, reply))
	require.Error(t, worker.checkRunPermission(run, task))
	require.Error(t, h.env.RunIdentities.RequireChannelTaskProvenance(actor, child.ID))
	require.Error(t, h.env.RunIdentities.CheckExecutionGoal(actor, execs[0].ID, task.ID))
	nativePolicy(t, ctx, db, b, "email", nativeMode(key, "off"))
	require.Zero(t, poll(5, mail(5, "example.com")).fullBodyFetches)
	check(a, 3)
	check(b, 1)
}
