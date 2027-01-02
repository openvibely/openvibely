package service

import (
	"context"
	"encoding/base64"
	"errors"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

func TestEmailMailboxSettings(t *testing.T) {
	h := newEmailPollReceiptTestHarness(t)
	ctx := models.WithPrincipal(h.ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db, project := h.env.ChannelConnections, h.project.ID
	m := channel.NewManager(2, db)
	defer m.Shutdown(ctx)
	r := NewChannelMessageRouter(h.env.ChannelTargets, h.env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(h.env.ProjectAccess), true)
	r.ConfigureConnections(db, m, db.Authorize)
	h.svc.SetChannelMessageRouter(r)
	r.OpenNative(h.svc, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	type poll struct {
		mb  mailboxPoll
		cfg EmailRuntimeConfig
	}
	started := make(chan poll, 16)
	var verified []EmailRuntimeConfig
	h.svc.connectIMAP = func(ctx context.Context, c EmailRuntimeConfig) (emailIMAPClient, error) {
		if p, ok := ctx.Value(mailboxKey{}).(mailboxPoll); ok {
			select {
			case started <- poll{p, c}:
			default:
			}
		} else {
			verified = append(verified, c)
		}
		if c.IMAPHost == "bad.example.org" {
			return nil, errors.New("login failed")
		}
		return newFakeEmailIMAPClient(), nil
	}
	h.svc.verifySMTP = func(_ context.Context, c EmailRuntimeConfig) error {
		if c.SMTPHost == "bad.example.org" {
			return errors.New("rejected")
		}
		return nil
	}
	var delivered []string
	h.svc.sendMail = func(_ context.Context, c EmailRuntimeConfig, to, _, _, _, parent, _ string) error {
		delivered = append(delivered, c.Address+"/"+to+"/"+parent)
		return nil
	}
	cfg := EmailRuntimeConfig{Provider: "custom", IMAPHost: "imap.example.org", SMTPHost: "smtp.example.org", IMAPPort: 993, SMTPPort: 587, Password: "original"}
	create := func(address string) poll {
		in := cfg
		in.Address = address
		require.NoError(t, r.ManageNative(ctx, project, NativeChange{Provider: "email", Operation: "save", Email: in, Assignment: channel.Assignment{Active: true}}))
		select {
		case p := <-started:
			require.Equal(t, address, p.cfg.Address)
			require.True(t, p.cfg.SendResponses)
			require.Equal(t, 15*time.Second, p.cfg.PollInterval)
			return p
		case <-time.After(3 * time.Second):
			t.Fatal("missing poll")
		}
		return poll{}
	}
	first, second := create("one@example.org"), create("two@example.org")
	a, b := first.mb.c.ID, second.mb.c.ID
	card := func(id string) NativeAccount {
		for _, v := range r.NativeAccounts(ctx, project) {
			if v.Connection.ID == id {
				return v
			}
		}
		t.Fatal("no mailbox")
		return NativeAccount{}
	}
	edit := func() NativeChange {
		v := card(a)
		return NativeChange{Provider: "email", Operation: "save", ID: a, Revision: v.Connection.Revision, Assignment: v.Assignment}
	}
	ready := func() {
		require.Eventually(t, func() bool { return m.Status(a, 0).State == "ready" && m.Status(b, 0).State == "ready" }, 3*time.Second, time.Millisecond*10)
	}
	ready()
	unchanged := edit()
	require.NoError(t, r.ManageNative(ctx, project, unchanged))
	require.Equal(t, unchanged.Revision, card(a).Connection.Revision)
	require.Equal(t, unchanged.Assignment, card(a).Assignment)
	require.NoError(t, db.Renew(ctx, first.mb.c, first.mb.lease))
	const key = "inbound.sender"
	policy := func(edits ...channel.Edit) channel.Snapshot {
		return nativePolicy(t, ctx, db, project, "email", edits...)
	}
	event := func(p poll, from string) (channel.Event, error) {
		return h.svc.mailEvent(ctx, p.mb, EmailInboundMessage{FromAddress: from, MessageID: "<same@example.org>", Subject: "test"}, "same")
	}
	snap := policy(nativeList("", key, " New@Example.org "), channel.Edit{IDs: []string{b}, Field: key, Op: "replace", Members: []channel.Member{{ID: "other@example.org"}}})
	require.Equal(t, "new@example.org", snap.Defaults[key].Members[0].ID)
	_, err := event(first, "new@example.org")
	require.Error(t, err)
	for _, bad := range []string{"a,b@example.org", "invalid", "bad\r\n@example.org"} {
		_, err = db.Permissions(ctx, project, []channel.Changes{{Provider: "email", Version: snap.Version, Edits: []channel.Edit{nativeList(a, key, bad)}}}, true)
		require.Error(t, err)
	}
	snap = policy(channel.Edit{IDs: []string{a, b}, Field: key, Op: "add", Members: []channel.Member{{ID: "both@example.org"}}})
	for _, v := range snap.Accounts {
		require.True(t, v.Values[key].InheritsMode)
		require.False(t, v.Values[key].InheritsList)
		require.Equal(t, "off", v.Values[key].Mode)
	}
	policy(nativeMode(key, "list"), nativeMode("actions.send", "allow"), nativeMode("actions.reply", "allow"), nativeMode("outbound.email", "all"))
	_, err = event(first, "other@example.org")
	require.Error(t, err)
	_, err = event(second, "new@example.org")
	require.Error(t, err)
	_, err = event(second, "other@example.org")
	require.NoError(t, err)
	ev, err := event(first, "NEW@example.org")
	require.NoError(t, err)
	ev.WorkKind = "task"
	accept := func() error {
		_, err := db.Accept(ctx, ev, func(persistence.Tx) (string, error) { return "sample-task", nil })
		return err
	}
	policy(nativeMode(key, "off"))
	require.Error(t, accept())
	policy(nativeMode(key, "list"))
	require.NoError(t, accept())
	checkpoint := func(want string) {
		cursor, _, err := db.Checkpoint(ctx, a)
		require.NoError(t, err)
		require.Equal(t, want, cursor)
	}
	checkpoint("same")
	op := edit()
	off := false
	op.EmailSendResponses = &off
	op.EmailIntakePresent = true
	op.Email.SkipAttachments = true
	op.Email.MarkExistingSeenOnStart = true
	op.Email.PollInterval = 4 * time.Second
	require.ErrorIs(t, r.ManageNative(ctx, project, op), ErrMailboxInterval)
	op.Email.PollInterval = 5 * time.Second
	require.NoError(t, r.ManageNative(ctx, project, op))
	ready()
	first = <-started
	require.Equal(t, a, first.mb.c.ID)
	require.Equal(t, 5*time.Second, first.cfg.PollInterval)
	require.Equal(t, "original", first.cfg.Password)
	require.False(t, first.cfg.SendResponses)
	require.True(t, first.cfg.MarkExistingSeenOnStart)
	require.True(t, first.cfg.SkipAttachments)
	require.True(t, card(a).Mailbox.MarkExistingSeenOnStart)
	require.True(t, card(a).Mailbox.SkipAttachments)
	require.False(t, card(b).Mailbox.MarkExistingSeenOnStart)
	require.False(t, card(b).Mailbox.SkipAttachments)
	require.False(t, card(a).Mailbox.SendResponses)
	require.EqualValues(t, 5, card(a).Mailbox.PollSeconds)
	require.True(t, card(b).Mailbox.SendResponses)
	require.EqualValues(t, 15, card(b).Mailbox.PollSeconds)
	checkpoint("same")
	reply := func(p poll) channel.Action {
		e, err := event(p, "both@example.org")
		require.NoError(t, err)
		o := e.Origin
		o.EmailSession = "mail:" + o.ConnectionID + ":email:session"
		return channel.Action{Origin: o, Operation: "reply", Kind: "email", Target: o.Sender, Thread: o.Parent, Body: "done"}
	}
	policy(nativeMode("actions.reply", "ask"))
	require.True(t, r.sendBound(ctx, reply(first), nil).Blocked)
	alerts, err := h.env.Alerts.ListByProject(ctx, project, 10)
	require.NoError(t, err)
	require.Empty(t, alerts)
	policy(nativeMode("actions.reply", "allow"))
	require.True(t, r.Send(ctx, project, SendMessageRequest{ConnectionID: a, Target: "email:both@example.org", Message: "explicit"}).OK)
	act := reply(second)
	require.True(t, r.sendBound(ctx, act, nil).OK)
	policy(channel.Edit{IDs: []string{b}, Field: key, Op: "remove", Members: []channel.Member{{ID: "both@example.org"}}})
	require.False(t, r.sendBound(ctx, act, nil).OK)
	require.Equal(t, []string{"one@example.org/both@example.org/", "two@example.org/both@example.org/<same@example.org>"}, delivered)
	// Run both task outcomes through the real notification and delivery queue.
	worker := &LLMService{channelMessageRouter: r}
	for _, p := range []poll{first, second} {
		sender := "new@example.org"
		if p.mb.c.ID == b {
			sender = "other@example.org"
		}
		e, err := event(p, sender)
		require.NoError(t, err)
		e.Origin.EmailSession = "mail:" + p.mb.c.ID + ":email:session"
		e.WorkKind = "execution"
		for _, exec := range []*models.Execution{{ID: p.mb.c.ID + "-complete", Status: models.ExecCompleted, Output: "done"}, {ID: p.mb.c.ID + "-failed", Status: models.ExecFailed, ErrorMessage: "failed"}} {
			e.ID = exec.ID
			ok, err := db.Accept(ctx, e, func(persistence.Tx) (string, error) { return exec.ID, nil })
			require.NoError(t, err)
			require.True(t, ok)
			worker.notifyBackgroundCompletion(ctx, models.Task{ProjectID: project, CreatedVia: models.TaskOriginEmail}, exec)
		}
	}
	require.Equal(t, []string{"two@example.org/other@example.org/<same@example.org>", "two@example.org/other@example.org/<same@example.org>"}, delivered[2:])
	before := card(a)
	op = edit()
	op.Email = cfg
	op.Email.Password = ""
	op.Email.SMTPHost = "bad.example.org"
	count := len(verified)
	require.ErrorIs(t, r.ManageNative(ctx, project, op), ErrMailboxPassword)
	require.Len(t, verified, count)
	op.Email.Password = "fresh"
	require.ErrorIs(t, r.ManageNative(ctx, project, op), ErrMailboxSMTP)
	op.Email.IMAPHost = "bad.example.org"
	require.Error(t, r.ManageNative(ctx, project, op))
	require.Equal(t, before, card(a))
	checkpoint("same")
	op.Email.SMTPHost = "smtp.new.example.org"
	op.Email.IMAPHost = "imap.new.example.org"
	op.Email.IMAPPort = 999
	require.NoError(t, r.ManageNative(ctx, project, op))
	ready()
	moved := <-started
	require.Equal(t, a, moved.mb.c.ID)
	require.Equal(t, "fresh", moved.cfg.Password)
	require.NotEmpty(t, moved.cfg.InboxGeneration)
	require.False(t, moved.cfg.SendResponses)
	require.Equal(t, 5*time.Second, moved.cfg.PollInterval)
	checkpoint("")
	require.Equal(t, "imap.new.example.org", card(a).Mailbox.IMAPHost)
	require.Equal(t, 999, card(a).Mailbox.IMAPPort)
	require.Equal(t, "smtp.new.example.org", card(a).Mailbox.SMTPHost)
	_, err = event(moved, "new@example.org")
	require.NoError(t, err)
	_, err = event(moved, "other@example.org")
	require.Error(t, err)
	_, err = event(second, "other@example.org")
	require.NoError(t, err)
	require.NoError(t, db.Renew(ctx, second.mb.c, second.mb.lease))
	// A port-only change keeps the password but starts a new IMAP cursor.
	op = edit()
	op.Email = moved.cfg
	op.Email.Password = ""
	op.Email.IMAPPort = 993
	require.NoError(t, r.ManageNative(ctx, project, op))
	ready()
	portChange := <-started
	require.Equal(t, "fresh", portChange.cfg.Password)
	require.NotEqual(t, moved.cfg.InboxGeneration, portChange.cfg.InboxGeneration)
	op = edit()
	preset := emailProviderPresets[EmailProviderGmail]
	op.Email = EmailRuntimeConfig{Provider: preset.Key, IMAPHost: preset.IMAPHost, IMAPPort: preset.IMAPPort, SMTPHost: preset.SMTPHost, SMTPPort: preset.SMTPPort}
	op.Operation = "test"
	count = len(verified)
	require.ErrorIs(t, r.ManageNative(ctx, project, op), ErrMailboxPassword)
	require.Len(t, verified, count)
	op.Email.Password = "new credential"
	require.NoError(t, r.ManageNative(ctx, project, op))
	require.Equal(t, "custom", card(a).Mailbox.Provider)
	op.Operation = "save"
	require.NoError(t, r.ManageNative(ctx, project, op))
	ready()
	moved = <-started
	require.Equal(t, EmailProviderGmail, card(a).Mailbox.Provider)
	require.Equal(t, "newcredential", moved.cfg.Password)
	require.True(t, moved.cfg.SkipAttachments)
	require.True(t, moved.cfg.MarkExistingSeenOnStart)
	require.False(t, moved.cfg.SendResponses)
	policy(nativeMode(key, "all"))
	_, err = event(moved, "any@example.org")
	require.NoError(t, err)
	_, err = event(moved, "bad@example.org\r\n")
	require.Error(t, err)
	require.NoError(t, m.Shutdown(ctx))
	r.authOff = false
	r.native.db.SetEmailAuthOff(false)
	_, err = event(moved, "any@example.org")
	require.Error(t, err)
	require.Error(t, db.Authorize(ctx, act))
}

func TestEmailMailboxSMTPVerification(t *testing.T) {
	host, port, received := startTestSMTPServer(t, "")
	require.NoError(t, sendEmailSMTP(context.Background(), EmailRuntimeConfig{SMTPHost: host, SMTPPort: port, Address: "bot@example.org", Password: "test"}, "", nil, time.Second, time.Second))
	require.Empty(t, received)
}

func newMailboxPollFixture(t *testing.T) (*emailPollReceiptTestHarness, context.Context, mailboxPoll, EmailRuntimeConfig) {
	h := newEmailPollReceiptTestHarness(t)
	ctx := models.WithPrincipal(h.ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := h.env.ChannelConnections
	m := channel.NewManager(2, db)
	t.Cleanup(func() { m.Shutdown(ctx) })
	r := NewChannelMessageRouter(h.env.ChannelTargets, h.env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(h.env.ProjectAccess), true)
	r.ConfigureConnections(db, m, db.Authorize)
	h.svc.SetChannelMessageRouter(r)
	r.OpenNative(h.svc, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	h.svc.connectIMAP = func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) {
		return newFakeEmailIMAPClient(), nil
	}
	h.svc.sendMail = func(_ context.Context, c EmailRuntimeConfig, to, subject, body, id, parent, refs string) error {
		panic("unexpected send")
	}
	cfg := EmailRuntimeConfig{Address: "one@example.com", Password: "secret-one", IMAPHost: "imap.example.com", SMTPHost: "smtp.example.com", IMAPPort: 993, SMTPPort: 587}
	require.NoError(t, r.ManageNative(ctx, h.project.ID, NativeChange{Provider: "email", Operation: "save", Assignment: channel.Assignment{Active: true}, Email: cfg}))
	cards := r.NativeAccounts(ctx, h.project.ID)
	require.Len(t, cards, 1)
	c := cards[0].Connection
	require.Eventually(t, func() bool { return m.Status(c.ID, 0).State == "ready" }, 4*time.Second, 10*time.Millisecond)
	require.NoError(t, m.Shutdown(ctx))
	require.NoError(t, db.Acquire(ctx, c, "fixture"))
	t.Cleanup(func() { db.Release(ctx, c.ID, "fixture") })
	return h, ctx, mailboxPoll{c, "fixture"}, cfg
}

func TestEmailMailboxDeniedBeforeBodyFetch(t *testing.T) {
	for _, scenario := range []string{"off", "routing off", "routing off during fetch", "excluded", "timeout", "revoked during fetch", "revoked before commit"} {
		t.Run(scenario, func(t *testing.T) {
			h, ctx, p, cfg := newMailboxPollFixture(t)
			db, a, r := h.env.ChannelConnections, h.project.ID, h.svc.channelMessageRouter
			const sender = "newmail@example.com"
			allow := func() {
				nativePolicy(t, ctx, db, a, "email", nativeMode("inbound.sender", "list"), nativeList("", "inbound.sender", sender))
			}
			off := func() { nativePolicy(t, ctx, db, a, "email", nativeMode("inbound.sender", "off")) }
			client := newFakeEmailIMAPClient(testIMAPMessageWithBody(1, "old", sender, "old request"))
			restore := allow
			retry := false
			switch scenario {
			case "off":
				off()
			case "routing off", "routing off during fetch":
				allow()
				if scenario == "routing off" {
					setTestMessageRule(t, ctx, db, a, p.c.ID, "off")
				} else {
					client.afterUIDFetch = func(full bool) {
						if full {
							setTestMessageRule(t, ctx, db, a, p.c.ID, "off")
						}
					}
				}
				restore = func() { setTestMessageRule(t, ctx, db, a, p.c.ID, "task") }
			case "excluded":
				nativePolicy(t, ctx, db, a, "email", nativeMode("inbound.sender", "list"), nativeList("", "inbound.sender", "other@example.com"))
			case "timeout":
				allow()
				retry = true
				old := r.policy
				r.policy = func(context.Context, channel.Action) error { return context.DeadlineExceeded }
				restore = func() { r.policy = old }
			case "revoked before commit":
				allow()
				old := r.policy
				r.policy = func(ctx context.Context, action channel.Action) error {
					err := old(ctx, action)
					if action.Origin.Parent != "" {
						off()
					}
					return err
				}
				restore = func() { r.policy = old; nativePolicy(t, ctx, db, a, "email", nativeMode("inbound.sender", "list")) }
			case "revoked during fetch":
				allow()
				client.afterUIDFetch = func(full bool) {
					if full {
						off()
					}
				}
				restore = func() {
					client.afterUIDFetch = nil
					nativePolicy(t, ctx, db, a, "email", nativeMode("inbound.sender", "list"))
				}
			}
			h.svc.connectIMAP = func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) { return client, nil }
			poll := func(n int) {
				require.NoError(t, h.svc.pollOnce(context.WithValue(ctx, mailboxKey{}, p), cfg))
				tasks, err := h.taskRepo.ListByProject(ctx, a, "")
				require.NoError(t, err)
				require.Len(t, tasks, n)
			}
			poll(0)
			require.Empty(t, client.seenIDs())
			if scenario != "revoked during fetch" && scenario != "revoked before commit" && scenario != "routing off during fetch" {
				require.Zero(t, client.fullBodyFetches)
			}
			restore()
			if retry {
				poll(1)
				require.Equal(t, []uint32{1}, client.seenIDs())
				return
			}
			client = newFakeEmailIMAPClient(testIMAPMessageWithBody(1, "old", sender, "old request"), testIMAPMessageWithBody(2, "new", sender, "new request"))
			poll(1)
			poll(1)
			require.Equal(t, [][]uint32{{2}}, client.fullBodyFetchIDs)
			require.Equal(t, []uint32{2}, client.seenIDs())
		})
	}
}

func TestEmailSharedMailbox(t *testing.T) {
	for _, mode := range []string{"both", "A", "B", "A routing off", "A routing off with timeout", "neither", "timeout"} {
		t.Run(mode, func(t *testing.T) {
			h, ctx, p, cfg := newMailboxPollFixture(t)
			db, a, r := h.env.ChannelConnections, h.project.ID, h.svc.channelMessageRouter
			b := &models.Project{Name: "Other"}
			require.NoError(t, h.env.Projects.Create(ctx, b))
			require.NoError(t, db.Assign(ctx, b.ID, p.c.ID, true, false, 0))
			const sender = "newmail@example.com"
			require.NoError(t, db.Bind(ctx, a, p.c.ID, "conversation", sender))
			for name, id := range map[string]string{"A": a, "B": b.ID} {
				if mode == "neither" || (mode == "A" || mode == "B") && name != mode {
					nativePolicy(t, ctx, db, id, "email", nativeMode("inbound.sender", "off"))
				} else {
					nativePolicy(t, ctx, db, id, "email", nativeMode("inbound.sender", "list"), nativeList("", "inbound.sender", sender))
				}
			}
			off := mode == "A routing off" || mode == "A routing off with timeout"
			if off {
				setTestMessageRule(t, ctx, db, a, p.c.ID, "off")
			}
			client := newFakeEmailIMAPClient(testIMAPMessageWithBody(1, "shared", sender, "shared request"))
			h.svc.connectIMAP = func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) { return client, nil }
			poll := func() { require.NoError(t, h.svc.pollOnce(context.WithValue(ctx, mailboxKey{}, p), cfg)) }
			check := func(id string, want bool) {
				tasks, err := h.taskRepo.ListByProject(ctx, id, "")
				require.NoError(t, err)
				if want {
					require.Len(t, tasks, 1)
				} else {
					require.Empty(t, tasks)
				}
				pending, err := h.threadInputRepo.ListPendingForChat(ctx, id)
				require.NoError(t, err)
				require.Empty(t, pending)
			}
			if mode == "timeout" || mode == "A routing off with timeout" {
				old := r.policy
				r.policy = func(ctx context.Context, act channel.Action) error {
					if act.Origin.Project == b.ID {
						return context.DeadlineExceeded
					}
					return old(ctx, act)
				}
				poll()
				require.Empty(t, client.seenIDs())
				check(a, !off)
				check(b.ID, false)
				r.policy = old
				if off {
					// Only B should retry this message, even if A is enabled now.
					setTestMessageRule(t, ctx, db, a, p.c.ID, "task")
				}
			}
			poll()
			if mode == "neither" {
				require.Empty(t, client.seenIDs())
				require.Zero(t, client.fullBodyFetches)
			} else {
				require.Equal(t, []uint32{1}, client.seenIDs())
			}
			for _, id := range []string{a, b.ID} {
				nativePolicy(t, ctx, db, id, "email", nativeMode("inbound.sender", "all"))
			}
			poll()
			check(a, mode != "neither" && mode != "B" && !off)
			check(b.ID, mode != "neither" && mode != "A")
		})
	}
}

func TestEmailMailboxStartupSnapshot(t *testing.T) {
	for _, scenario := range []string{"enabled", "disabled", "empty", "retry", "lost lease", "changed validity"} {
		t.Run(scenario, func(t *testing.T) {
			h, ctx, p, cfg := newMailboxPollFixture(t)
			const sender = "allowed@example.com"
			nativePolicy(t, ctx, h.env.ChannelConnections, h.project.ID, "email", nativeMode("inbound.sender", "list"), nativeList("", "inbound.sender", sender))
			client := newFakeEmailIMAPClient()
			client.uidValidity = 123
			if scenario != "empty" {
				client.setMessage(testIMAPMessageWithBody(1, "existing", sender, "old"))
			}
			h.svc.connectIMAP = func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) { return client, nil }
			cfg.MarkExistingSeenOnStart = scenario != "disabled"
			cfg.SkipAttachments = true
			poll := func() error { return h.svc.pollOnce(context.WithValue(ctx, mailboxKey{}, p), cfg) }
			if scenario == "lost lease" {
				p.lease = "stale"
				require.Error(t, poll())
				require.Zero(t, client.storeCallCount())
				return
			}
			if scenario == "retry" || scenario == "changed validity" {
				client.storeFailures = 1
				require.Error(t, poll())
				require.Empty(t, client.seenIDs())
				if scenario == "changed validity" {
					client.uidValidity++
					require.ErrorIs(t, poll(), channel.ErrTerminal)
					require.Equal(t, 1, client.storeCallCount())
					return
				}
			} else {
				require.NoError(t, poll())
			}
			if scenario == "disabled" {
				require.Equal(t, [][]uint32{{1}}, client.fullBodyFetchIDs)
				return
			}
			client.setMessage(testIMAPMessageWithMIME(2, "new", sender, "process this text", []byte("attachment")))
			if scenario == "retry" {
				require.NoError(t, poll())
				require.Equal(t, [][]uint32{{1}, {1}}, client.storeBatches())
			}
			if scenario == "empty" {
				require.Empty(t, client.seenIDs())
			} else {
				require.Equal(t, []uint32{1}, client.seenIDs())
			}
			require.Zero(t, client.fetchCount)
			tasks, err := h.taskRepo.ListByProject(ctx, h.project.ID, "")
			require.NoError(t, err)
			require.Empty(t, tasks)
			h.svc.parseIMAPMessageFn = func(msg *imap.Message, section *imap.BodySectionName, skip bool) (EmailInboundMessage, error) {
				require.True(t, skip)
				mail, err := parseIMAPMessage(msg, section, skip)
				require.Empty(t, mail.Attachments)
				require.Contains(t, mail.Body, "process this text")
				return mail, err
			}
			require.NoError(t, poll())
			require.NoError(t, poll())
			require.Equal(t, [][]uint32{{2}}, client.fullBodyFetchIDs)
			tasks, err = h.taskRepo.ListByProject(ctx, h.project.ID, "")
			require.NoError(t, err)
			require.Len(t, tasks, 1)
		})
	}
}
