package service

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/textproto"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap"
	"github.com/openvibely/openvibely/internal/channel"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/stretchr/testify/require"
)

func nativePolicy(t *testing.T, ctx context.Context, db persistence.ChannelStore, project, provider string, edits ...channel.Edit) channel.Snapshot {
	t.Helper()
	v, err := db.Permissions(ctx, project, []channel.Changes{{Provider: provider}}, false)
	require.NoError(t, err)
	if len(edits) > 0 {
		v, err = db.Permissions(ctx, project, []channel.Changes{{Provider: provider, Version: v[0].Version, Edits: edits}}, true)
		require.NoError(t, err)
	}
	return v[0]
}
func nativeMode(field, value string) channel.Edit {
	return channel.Edit{IDs: []string{""}, Field: field, Op: "mode", Mode: value}
}
func nativeList(id, field, entry string) channel.Edit {
	return channel.Edit{IDs: []string{id}, Field: field, Op: "add", Members: []channel.Member{{ID: entry}}}
}
func TestManualMailboxConnectionTest(t *testing.T) {
	ctx, env, _, _, _, _, _, project, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	m := channel.NewManager(1, nil)
	defer m.Shutdown(ctx)
	r.ConfigureConnections(env.ChannelConnections, m, env.ChannelConnections.Authorize)
	mail := &EmailService{connectIMAP: func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) {
		return newFakeEmailIMAPClient(), nil
	}, verifySMTP: func(context.Context, EmailRuntimeConfig) error { return nil }}
	r.OpenNative(mail, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	cfg := EmailRuntimeConfig{Address: "bot@example.org", Password: "original", IMAPHost: "imap.example.org", SMTPHost: "smtp.example.org", IMAPPort: 993, SMTPPort: 587}
	require.NoError(t, r.ManageNative(ctx, project.ID, NativeChange{Global: true, Provider: "email", Operation: "save", Email: cfg}))
	accounts := r.NativeAccounts(ctx, project.ID)
	require.Len(t, accounts, 1)
	c := accounts[0].Connection
	for _, tc := range []struct {
		name             string
		imap, smtp, want error
	}{
		{"IMAP limit", errors.New("Login failed: too many login attempts"), nil, channel.RetryAfter{}},
		{"IMAP auth", channel.ErrAuthentication, nil, channel.ErrAuthentication},
		{"IMAP timeout", context.DeadlineExceeded, nil, ErrConnectionTestNetwork},
		{"SMTP limit", nil, &textproto.Error{Code: 421, Msg: "Too many requests"}, channel.RetryAfter{}},
		{"SMTP unavailable", nil, &textproto.Error{Code: 454, Msg: "Temporary authentication failure"}, ErrConnectionTestTemporary},
		{"SMTP rejected", nil, &textproto.Error{Code: 535, Msg: "Rejected"}, channel.ErrAuthentication},
		{"success", nil, nil, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			imapCalls, smtpCalls := 0, 0
			mail.connectIMAP = func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) {
				imapCalls++
				if tc.imap != nil {
					return nil, tc.imap
				}
				return newFakeEmailIMAPClient(), nil
			}
			mail.verifySMTP = func(context.Context, EmailRuntimeConfig) error { smtpCalls++; return tc.smtp }
			op := NativeChange{Global: true, ID: c.ID, Revision: c.Revision, Provider: "email", Operation: "test"}
			verify := func() {
				t.Helper()
				imapCalls, smtpCalls = 0, 0
				require.ErrorIs(t, r.ManageNative(ctx, project.ID, op), tc.want)
				require.Equal(t, 1, imapCalls)
				if tc.imap == nil {
					require.Equal(t, 1, smtpCalls)
				} else {
					require.Zero(t, smtpCalls)
				}
			}
			verify()
			if tc.want != nil {
				op.Operation = "save"
				op.Email.Password = "replacement"
				verify()
				op.ID, op.Revision, op.Email = "", 0, cfg
				op.Email.Address = "new@example.org"
				verify()
			}
		})
	}
	accounts = r.NativeAccounts(ctx, project.ID)
	require.Len(t, accounts, 1)
	require.Equal(t, c.Revision, accounts[0].Connection.Revision)
	sealed, err := r.native.db.Mailbox(ctx, c)
	require.NoError(t, err)
	current, err := r.native.decrypt(c, sealed)
	require.NoError(t, err)
	require.Equal(t, cfg.Password, current.Password)
}

func TestNativeChannelMailboxes(t *testing.T) {
	h := newEmailPollReceiptTestHarness(t)
	ctx := models.WithPrincipal(h.ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := h.env.ChannelConnections
	project := h.project.ID
	m := channel.NewManager(2, db)
	defer m.Shutdown(ctx)
	r := NewChannelMessageRouter(h.env.ChannelTargets, h.env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(h.env.ProjectAccess), true)
	r.ConfigureConnections(db, m, db.Authorize)
	h.svc.SetChannelMessageRouter(r)
	h.svc.emailInboundReceiptStore = h.env.EmailInboundReceipts
	r.OpenNative(h.svc, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	h.svc.connectIMAP = func(_ context.Context, c EmailRuntimeConfig) (emailIMAPClient, error) {
		if c.Password != "secret-"+c.Address {
			return nil, channel.ErrTerminal
		}
		return newFakeEmailIMAPClient(), nil
	}
	var delivered []string
	h.svc.sendMail = func(_ context.Context, c EmailRuntimeConfig, to, subject, body, id, parent, refs string) error {
		switch body {
		case "rejected":
			return &textproto.Error{Code: 550, Msg: "private recipient details"}
		case "timeout":
			return context.DeadlineExceeded
		}
		delivered = append(delivered, c.Address+"/"+to+"/"+parent+"/"+subject)
		return nil
	}
	cfg := EmailRuntimeConfig{IMAPHost: "imap.example.com", SMTPHost: "smtp.example.com", IMAPPort: 993, SMTPPort: 587}
	op := NativeChange{Provider: "email", Operation: "save", Assignment: channel.Assignment{Active: true}, Email: cfg}
	op.Email.Address = "not an address"
	require.Error(t, r.ManageNative(ctx, project, op))
	for _, address := range []string{"one@example.com", "two@example.com"} {
		op.Email.Address = address
		op.Email.Password = "secret-" + address
		require.NoError(t, r.ManageNative(ctx, project, op))
	}
	cards := r.NativeAccounts(ctx, project)
	require.Len(t, cards, 2)
	a, b := cards[0].Connection, cards[1].Connection
	require.Eventually(t, func() bool { return m.Status(a.ID, 0).State == "ready" && m.Status(b.ID, 0).State == "ready" }, time.Second*4, 10*time.Millisecond)
	status := r.EmailProjectStatus(ctx, project)
	require.True(t, status.Configured)
	require.True(t, status.Running)
	require.Len(t, status.Accounts, 2)
	for _, mailbox := range status.Accounts {
		require.Equal(t, "off", mailbox.InboundSenders)
	}
	sealed, err := r.native.db.Mailbox(ctx, a)
	require.NoError(t, err)
	require.NotContains(t, string(sealed), "secret-")
	_, err = r.native.decrypt(b, sealed)
	require.Error(t, err)
	const sender = "alice@example.com"
	for _, bad := range []string{"other@example.com", sender + ", second@example.com", sender + "\r\nBcc: test@example.org"} {
		_, err = h.svc.mailEvent(ctx, mailboxPoll{c: a}, EmailInboundMessage{FromAddress: bad}, "event")
		require.Error(t, err)
	}
	snap := nativePolicy(t, ctx, db, project, "email", nativeMode("actions.send", "allow"), nativeMode("actions.reply", "allow"), nativeMode("inbound.sender", "list"), nativeList("", "inbound.sender", sender), nativeList("", "outbound.email", sender), nativeList(a.ID, "outbound.email", "extra@example.com"))
	require.True(t, snap.Accounts[0].Values["outbound.email"].InheritsMode)
	require.False(t, snap.Accounts[0].Values["outbound.email"].InheritsList)
	override := channel.Edit{IDs: []string{a.ID}, Field: "inbound.sender", Op: "mode", Mode: "all"}
	nativePolicy(t, ctx, db, project, "email", override)
	out, err := channelListChannelsResult(ctx, channelUtilityActionHandlerOptions{ProjectID: project, SettingsRepo: h.env.Settings, EmailStatus: r.EmailProjectStatus})
	require.NoError(t, err)
	for _, private := range []string{sender, "secret-", "authorized_sender_count", "imap.example.com", "smtp.example.com"} {
		require.NotContains(t, out, private)
	}
	var summary struct {
		Email ChannelStatusEmail `json:"email"`
	}
	require.NoError(t, json.Unmarshal([]byte(out), &summary))
	require.ElementsMatch(t, []EmailAccountStatus{
		{ConnectionID: a.ID, Name: a.DisplayName, Address: a.Account, Provider: EmailProviderCustom, Status: "connected", SendResponses: true, InboundSenders: "allow_all"},
		{ConnectionID: b.ID, Name: b.DisplayName, Address: b.Account, Provider: EmailProviderCustom, Status: "connected", SendResponses: true, InboundSenders: "access_list"},
	}, summary.Email.Accounts)
	uid := discordTestMember(t, h.env, "mail-reader")
	require.NoError(t, h.env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, project, uid, "editor"))
	reader := models.WithPrincipal(t.Context(), models.Principal{UserID: uid, OrgID: models.DefaultOrgID})
	memberOutput, err := channelListChannelsResult(reader, channelUtilityActionHandlerOptions{ProjectID: project, SettingsRepo: h.env.Settings, EmailStatus: r.EmailProjectStatus})
	require.NoError(t, err)
	var memberSummary channelStatusActionResponse
	require.NoError(t, json.Unmarshal([]byte(memberOutput), &memberSummary))
	require.ElementsMatch(t, summary.Email.Accounts, memberSummary.Email.Accounts)
	for _, private := range []string{sender, "secret-", "imap.example.com", "smtp.example.com"} {
		require.NotContains(t, memberOutput, private)
	}
	override.Mode = "list"
	nativePolicy(t, ctx, db, project, "email", override)
	send := func(id, target string) bool {
		return r.Send(ctx, project, SendMessageRequest{ConnectionID: id, Target: "email:" + target, Subject: "hello", Message: "test"}).OK
	}
	require.False(t, send("", sender))
	require.True(t, send(a.ID, sender))
	require.True(t, send(b.ID, sender))
	require.False(t, send(b.ID, "extra@example.com"))
	require.True(t, send(a.ID, "extra@example.com"))
	require.Len(t, delivered, 3)
	for _, body := range []string{"rejected", "timeout"} {
		result := r.Send(ctx, project, SendMessageRequest{ConnectionID: a.ID, Target: "email:" + sender, Message: body})
		require.False(t, result.OK || result.Queued || result.SafeToRetry)
		if body == "rejected" {
			require.Equal(t, "Email rejected by the mail server.", result.Error)
		} else {
			require.NotContains(t, result.Error, "rejected")
		}
	}
	sessions := map[string]bool{}
	for _, c := range []channel.Connection{a, b} {
		msg := EmailInboundMessage{FromAddress: sender, MessageID: "<same@example.com>", Body: "hello", Subject: "shared"}
		poll := mailboxPoll{c, "fixture"}
		pctx := context.WithValue(ctx, mailboxKey{}, poll)
		ev, err := h.svc.mailEvent(ctx, poll, msg, "same")
		require.NoError(t, err)
		o := ev.Origin
		o.EmailSession, err = h.svc.resolveEmailSessionKey(pctx, project, msg)
		require.NoError(t, err)
		sessions[o.EmailSession] = true
		require.True(t, r.sendBound(ctx, channel.Action{Origin: o, Operation: "reply", Kind: "email", Target: sender, Thread: o.Parent, Subject: o.EmailSubject, Body: "ok"}, nil).OK)
		require.Equal(t, c.Account+"/"+sender+"/<same@example.com>/Re: shared", delivered[len(delivered)-1])
		require.False(t, r.sendBound(ctx, channel.Action{Origin: o, Operation: "reply", Kind: "email", Target: sender, Thread: "<other>", Body: "bad"}, nil).OK)
	}
	require.Len(t, sessions, 2)
	nativePolicy(t, ctx, db, project, "email", nativeMode("actions.send", "ask"))
	require.False(t, send(a.ID, sender))
	alerts, err := h.env.Alerts.ListByProject(ctx, project, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	before := len(delivered)
	_, err = r.ReviewChannelAction(ctx, project, alerts[0].ID, "approved")
	require.NoError(t, err)
	require.Len(t, delivered, before+1)
	require.Equal(t, a.Account+"/"+sender+"//hello", delivered[before])
	_, _ = r.ReviewChannelAction(ctx, project, alerts[0].ID, "approved")
	require.Len(t, delivered, before+1)
	require.False(t, send(a.ID, "extra@example.com"))
	again, err := h.env.Alerts.ListByProject(ctx, project, 10)
	require.NoError(t, err)
	require.Len(t, again, 2)

	require.NoError(t, db.Assign(ctx, project, a.ID, false, false, 1))
	remaining := r.EmailProjectStatus(ctx, project).Accounts
	require.Len(t, remaining, 1)
	require.Equal(t, b.ID, remaining[0].ConnectionID)
	for _, alert := range again {
		if alert.ID != alerts[0].ID {
			_, _ = r.ReviewChannelAction(ctx, project, alert.ID, "approved")
		}
	}
	require.Len(t, delivered, before+1)
	nativePolicy(t, ctx, db, project, "email", nativeMode("actions.send", "allow"))
	require.False(t, send(a.ID, sender))
	require.True(t, send(b.ID, sender))
	require.NoError(t, m.Shutdown(ctx))
	require.NoError(t, db.Assign(ctx, project, a.ID, true, false, 2))
	var initial ChannelChatRunRequest
	h.svc.SetChannelChatRunner(func(_ context.Context, req ChannelChatRunRequest) { initial = req })
	for _, c := range []channel.Connection{a, b} {
		require.NoError(t, db.Acquire(ctx, c, "fixture"))
		pctx := context.WithValue(ctx, mailboxKey{}, mailboxPoll{c, "fixture"})
		msg := EmailInboundMessage{FromAddress: sender, MessageID: "<same@example.com>", Body: "hello", Subject: "shared"}
		for range 2 {
			result := h.svc.processIncomingMessageWithNormalizedSelfAddress(pctx, msg, "mail:"+c.ID, "same", c.Account)
			require.True(t, result.handled)
		}
		cursor, _, err := db.Checkpoint(ctx, c.ID)
		require.NoError(t, err)
		require.Equal(t, "same", cursor)
	}
	tasks, err := h.taskRepo.ListByProject(ctx, project, "")
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	inputs, err := h.threadInputRepo.ListPendingForChat(ctx, project)
	require.NoError(t, err)
	require.Len(t, inputs, 1)
	first, err := db.Origin(ctx, "task", tasks[0].ID)
	require.NoError(t, err)
	second, err := db.Origin(ctx, "input", inputs[0].ID)
	require.NoError(t, err)
	require.Equal(t, a.ID, first.ConnectionID)
	require.Equal(t, b.ID, second.ConnectionID)
	require.NotEqual(t, first.EmailSession, second.EmailSession)

	// First and queued turns must both stay in their permission-selected project.
	mismatch := inputs[0]
	mismatch.ConnectionID = a.ID
	require.Nil(t, r.EmailInputTools(ctx, mismatch))
	queued := r.EmailInputTools(ctx, inputs[0])
	for _, tools := range []*llmcontracts.RuntimeTools{initial.RuntimeTools, queued} {
		require.NotNil(t, tools)
		for _, def := range tools.Definitions {
			require.NotEqual(t, "switch_project", def.Name)
		}
		_, handled, _, err := tools.Executor(ctx, "switch_project", []byte(`{"project":"Other"}`))
		require.NoError(t, err)
		require.False(t, handled)
		_, handled, _, err = tools.Executor(ctx, "list_projects", []byte(`{}`))
		require.NoError(t, err)
		require.True(t, handled)
	}
	r.authOff = false
	r.native.db.SetEmailAuthOff(false)
	_, err = h.svc.mailEvent(ctx, mailboxPoll{c: b}, EmailInboundMessage{FromAddress: sender}, "event")
	require.Error(t, err)
	require.True(t, nativePolicy(t, ctx, db, project, "email").RequireRunAs)
}
func TestNativeChannelGitHub(t *testing.T) {
	ctx, env, _, _, _, _, _, p, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	m := channel.NewManager(1, db)
	defer m.Shutdown(ctx)
	r.ConfigureConnections(db, m, db.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	g := personalServiceForTest(t)
	g.SetChannelMessageRouter(r)
	r.OpenNative(nil, g, "")
	var calls []string
	g.httpClient = &http.Client{Transport: githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, "Bearer owner-token", req.Header.Get("Authorization"))
		calls = append(calls, req.URL.Path)
		body := `{"number":3,"title":"fixture"}`
		if req.URL.Path == "/user" {
			body = `{"login":"alice"}`
		}
		if req.URL.Path == "/user/emails" {
			body = `[]`
		}
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	require.NoError(t, r.ManageNative(ctx, p.ID, NativeChange{Provider: "github", Operation: "save", Assignment: channel.Assignment{Active: true}}))
	calls = nil
	nativePolicy(t, ctx, db, p.ID, "github", nativeMode("actions.read", "allow"), nativeMode("actions.comment", "ask"), nativeList("", "outbound.repository", "github.com/acme/repo"))
	repo, err := ResolveGitHubToolRepository(ctx, g, p.ID, "https://github.com/acme/repo", p)
	require.NoError(t, err)
	checkAutomation := func(actor context.Context, want bool) {
		t.Helper()
		managed, configured := managedAutomationGitHub(actor, g, repo)
		require.True(t, managed)
		require.Equal(t, want, configured)
	}
	checkAutomation(ctx, true)
	_, err = g.GetIssue(ctx, repo, 3)
	require.NoError(t, err)
	other, err := ResolveGitHubToolRepository(ctx, g, p.ID, "https://github.com/acme/other", p)
	require.NoError(t, err)
	_, err = g.GetIssue(ctx, other, 3)
	require.Error(t, err)
	forged := *repo
	forged.APIBaseURL = "https://elsewhere.example"
	_, err = g.GetIssue(ctx, &forged, 3)
	require.Error(t, err)
	require.Error(t, g.CloseIssue(ctx, repo, 3))
	for _, op := range []string{"labels", "create_issue", "publish_pr", "publish_branch", "replace_branch", "forward_feedback"} {
		scope := ctx
		_, err = g.managedOperation(&scope, repo, op, "denied", nil, nil)
		require.Error(t, err, op)
	}
	outsider := models.WithPrincipal(ctx, models.Principal{UserID: "bob", OrgID: models.DefaultOrgID})
	checkAutomation(outsider, false)
	_, err = g.GetIssue(outsider, repo, 3)
	require.Error(t, err)
	require.ErrorIs(t, g.CommentOnIssue(ctx, repo, 3, "review this"), channel.ErrReview)
	require.Len(t, calls, 1)
	alerts, err := env.Alerts.ListByProject(ctx, p.ID, 10)
	require.NoError(t, err)
	require.Len(t, alerts, 1)
	_, err = r.ReviewChannelAction(ctx, p.ID, alerts[0].ID, "approved")
	require.NoError(t, err)
	require.Equal(t, []string{"/repos/acme/repo/issues/3", "/repos/acme/repo/issues/3/comments"}, calls)
	_, err = g.DeletePersonalConnection(ctx, 1)
	require.NoError(t, err)
	checkAutomation(ctx, false)
	_, err = g.GetIssue(ctx, repo, 3)
	require.Error(t, err)
	require.Len(t, calls, 2)
}

func TestNativeChannelGitHubHealth(t *testing.T) {
	ctx, env, _, _, _, _, _, project, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	m := channel.NewManager(1, db)
	defer m.Shutdown(ctx)
	r.ConfigureConnections(db, m, db.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	g := personalServiceForTest(t)
	g.SetChannelMessageRouter(r)
	r.OpenNative(nil, g, "")
	code := 200
	var failureCalls int
	var failureHeader http.Header
	g.retryPolicy.After = func(time.Duration) <-chan time.Time { return time.After(0) }
	g.httpClient = &http.Client{Transport: githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if code != 200 {
			failureCalls++
			return &http.Response{StatusCode: code, Header: failureHeader, Body: io.NopCloser(strings.NewReader(`{"message":"private detail"}`))}, nil
		}
		body := `{"number":3}`
		switch req.URL.Path {
		case "/user":
			body = `{"login":"alice"}`
		case "/user/emails":
			body = `[]`
		}
		return &http.Response{StatusCode: code, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	change := NativeChange{Provider: "github", Operation: "save", Assignment: channel.Assignment{Active: true}}
	require.NoError(t, r.ManageNative(ctx, project.ID, change))
	check := func(status string) NativeAccount {
		t.Helper()
		cards := r.NativeAccounts(ctx, project.ID)
		require.Len(t, cards, 1)
		require.Equal(t, status, cards[0].Status)
		require.Equal(t, status == "", cards[0].Running)
		global, err := g.GetConnectionStatus(ctx)
		require.NoError(t, err)
		require.Equal(t, status, global.PersonalStatus)
		require.Equal(t, status == "", global.Connected)
		require.Equal(t, status != "Disconnected", global.authConfigured())
		return cards[0]
	}
	card := check("")
	change.ID, change.Revision, change.Assignment = card.Connection.ID, card.Connection.Revision, card.Assignment
	nativePolicy(t, ctx, db, project.ID, "github", nativeMode("actions.read", "allow"), nativeList("", "outbound.repository", "github.com/acme/repo"))
	repo, err := ResolveGitHubToolRepository(ctx, g, project.ID, "https://github.com/acme/repo", project)
	require.NoError(t, err)
	// Even identical tokens and revisions belong to independent organization grants.
	otherOrg := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: "other"})
	otherStatus, err := g.GetConnectionStatus(otherOrg)
	require.NoError(t, err)
	require.Equal(t, "Unverified", otherStatus.PersonalStatus)
	_, err = g.LookupPersonalGitHubIdentity(otherOrg, "owner-token", "")
	require.NoError(t, err)
	code = 401
	_, err = g.GetIssue(ctx, repo, 3)
	require.Error(t, err)
	check("Authentication failed")
	otherStatus, err = g.GetConnectionStatus(otherOrg)
	require.NoError(t, err)
	require.True(t, otherStatus.Connected)
	code = 200
	_, err = g.LookupPersonalGitHubIdentity(ctx, "unsaved", "")
	require.NoError(t, err)
	check("Authentication failed")
	bob := models.WithPrincipal(ctx, models.Principal{UserID: "bob"})
	_, err = g.LookupPersonalGitHubIdentity(bob, "bob-token", "")
	require.NoError(t, err)
	check("Authentication failed")
	change.Operation = "test"
	for _, tc := range []struct {
		code   int
		header http.Header
		want   error
	}{
		{429, http.Header{"Retry-After": {"300"}}, channel.RetryAfter{Delay: 5 * time.Minute}},
		{403, http.Header{"X-Ratelimit-Remaining": {"0"}}, channel.RetryAfter{}},
		{403, nil, channel.ErrUnavailable},
		{401, nil, channel.ErrAuthentication},
		{503, nil, ErrConnectionTestTemporary},
	} {
		for _, operation := range []string{"test", "save"} {
			op := change
			op.Operation = operation
			code, failureHeader, failureCalls = tc.code, tc.header, 0
			require.ErrorIs(t, r.ManageNative(ctx, project.ID, op), tc.want)
			require.Equal(t, 1, failureCalls)
		}
	}
	code, failureHeader = 200, nil
	require.NoError(t, r.ManageNative(ctx, project.ID, change))
	check("")
	code = 403
	_, err = g.GetIssue(ctx, repo, 3)
	require.Error(t, err)
	check("")
	code = 503
	_, err = g.GetIssue(ctx, repo, 3)
	require.Error(t, err)
	check("Reconnecting")
	code = 200
	_, err = g.GetIssue(ctx, repo, 3)
	require.NoError(t, err)
	check("")
	ok, err := g.SavePersonalConnection(ctx, models.GitHubConnection{PAT: "replacement"}, 1)
	require.NoError(t, err)
	require.True(t, ok)
	check("Unverified")
	code = 401
	require.Error(t, r.ManageNative(ctx, project.ID, change))
	check("Authentication failed")
	code = 200
	require.NoError(t, r.ManageNative(ctx, project.ID, change))
	require.Equal(t, "Unverified", r.NativeAccounts(ctx, project.ID)[0].Status)
	_, err = g.GetIssue(ctx, repo, 3)
	require.Error(t, err)
	change.Operation = "save"
	require.NoError(t, r.ManageNative(ctx, project.ID, change))
	check("")
	g.recordPersonalHealth(personalGitHubHealth{owner: personalHealthOwner(ctx), revision: 1}, "Authentication failed")
	check("")
	ok, err = g.DeletePersonalConnection(ctx, 2)
	require.NoError(t, err)
	require.True(t, ok)
	check("Disconnected")
}

func TestNativeChannelGitHubInstallations(t *testing.T) {
	ctx, env, _, _, _, _, _, p, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	r.ConfigureConnections(db, nil, db.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	privateKey := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))
	require.NoError(t, env.Settings.SetMany(ctx, map[string]string{GitHubSettingAppID: "1", GitHubSettingAppSlug: "test", GitHubSettingAppPrivateKey: privateKey}))
	g := NewGitHubService(env.Settings, "", "", "", "")
	g.SetChannelMessageRouter(r)
	r.OpenNative(&EmailService{}, g, "")
	var calls []string
	g.httpClient = &http.Client{Transport: githubRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		body := `{"account":{"login":"org"}}`
		path := req.URL.Path
		switch path {
		case "/app/installations/11", "/app/installations/12":
		case "/app/installations/11/access_tokens", "/app/installations/12/access_tokens":
			body = `{"token":"` + strings.Split(path, "/")[3] + `"}`
		case "/repos/acme/repo/issues/3":
			calls = append(calls, req.Header.Get("Authorization"))
			body = `{"number":3}`
		default:
			t.Fatalf("unexpected GitHub path %s", path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	for _, id := range []string{"11", "12"} {
		require.NoError(t, r.ManageNative(ctx, p.ID, NativeChange{Provider: "github", Operation: "save", Installation: id, Assignment: channel.Assignment{Active: true}}))
	}
	nativePolicy(t, ctx, db, p.ID, "github", nativeMode("actions.read", "allow"), nativeList("", "outbound.repository", "github.com/acme/repo"))
	repo, err := ParseGitHubRepoURL("https://github.com/acme/repo")
	require.NoError(t, err)
	repo.ProjectID = p.ID
	_, err = g.GetIssue(ctx, &repo, 3)
	require.Error(t, err)
	for _, a := range r.NativeAccounts(ctx, p.ID) {
		repo.ConnectionID = a.Connection.ID
		_, err = g.GetIssue(ctx, &repo, 3)
		require.NoError(t, err)
		require.Equal(t, "Bearer "+strings.TrimPrefix(a.Connection.Account, "app:"), calls[len(calls)-1])
	}
	require.Len(t, calls, 2)

	card := r.NativeAccounts(ctx, p.ID)[0].Connection
	checks := 0
	g.httpClient.Transport = githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
		checks++
		return botLimitedResponse("120", ""), nil
	})
	err = r.ManageNative(ctx, p.ID, NativeChange{Provider: "github", ID: card.ID, Revision: card.Revision, Operation: "test"})
	require.ErrorIs(t, err, channel.RetryAfter{Delay: 2 * time.Minute})
	require.Equal(t, 1, checks)
	err = r.ManageNative(ctx, p.ID, NativeChange{Provider: "github", Installation: "13", Operation: "save"})
	require.ErrorIs(t, err, channel.RetryAfter{Delay: 2 * time.Minute})
	require.Equal(t, 2, checks)

	// Rendering cards should only consult local configuration.
	g.httpClient.Transport = githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("unexpected GitHub request while rendering cards")
		return nil, nil
	})
	checkCards := func(status string) {
		t.Helper()
		cards := r.NativeAccounts(ctx, p.ID)
		require.Len(t, cards, 2)
		for _, card := range cards {
			require.Equal(t, status, card.Status)
			require.Equal(t, status == "", card.Running)
		}
	}
	checkCards("")
	require.NoError(t, env.Settings.Set(ctx, GitHubSettingAppPrivateKey, ""))
	checkCards("Disconnected")
	require.NoError(t, env.Settings.SetMany(ctx, map[string]string{GitHubSettingAppPrivateKey: privateKey, GitHubSettingAppID: "2"}))
	checkCards("Unverified")
	require.NoError(t, env.Settings.SetMany(ctx, map[string]string{GitHubSettingAppID: "1", GitHubSettingAPIEndpoint: "https://enterprise.example.com/api/v3"}))
	checkCards("Unverified")
	require.NoError(t, env.Settings.Set(ctx, GitHubSettingAPIEndpoint, ""))
	checkCards("")
}

func TestNativeChannelMailboxIgnoresStandaloneSettings(t *testing.T) {
	h := newEmailPollReceiptTestHarness(t)
	ctx := models.WithPrincipal(h.ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	require.NoError(t, h.env.Settings.SetMany(ctx, map[string]string{EmailSettingAddress: "bot@example.com", EmailSettingPassword: "unused", EmailSettingProvider: EmailProviderCustom, EmailSettingIMAPHost: "imap.example.com", EmailSettingIMAPPort: "993", EmailSettingSMTPHost: "smtp.example.com", EmailSettingSMTPPort: "587"}))
	db := h.env.ChannelConnections
	m := channel.NewManager(1, db)
	defer m.Shutdown(ctx)
	r := NewChannelMessageRouter(h.env.ChannelTargets, h.env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(h.env.ProjectAccess), true)
	r.ConfigureConnections(db, m, db.Authorize)
	h.svc.SetChannelMessageRouter(r)
	r.OpenNative(h.svc, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	h.svc.connectIMAP = func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) {
		t.Error("unexpected IMAP login")
		return nil, channel.ErrTerminal
	}
	require.NoError(t, r.ReloadConnections(ctx))
	require.Empty(t, r.NativeAccounts(ctx, h.project.ID))
	require.False(t, r.EmailProjectStatus(ctx, h.project.ID).Configured)
	require.False(t, r.Send(ctx, h.project.ID, SendMessageRequest{Target: "email:alice@example.com", Message: "test"}).OK)
	old, err := h.env.Settings.Get(ctx, EmailSettingPassword)
	require.NoError(t, err)
	require.Equal(t, "unused", old)
}

func TestNativeChannelMailboxCancelFencesBlockedFetch(t *testing.T) {
	h := newEmailPollReceiptTestHarness(t)
	client := newBlockingEmailIMAPClient(testIMAPMessageWithBody(1, "old message", "alice@example.com", "old body"))
	h.svc.connectIMAP = func(context.Context, EmailRuntimeConfig) (emailIMAPClient, error) { return client, nil }
	ctx, cancel := context.WithCancel(context.WithValue(h.ctx, mailboxKey{}, mailboxPoll{c: channel.Connection{ID: "one"}}))
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		h.svc.pollOnce(ctx, EmailRuntimeConfig{Address: "bot@example.com", IMAPHost: "imap.example.com"})
	}()
	select {
	case <-client.fetchStarted:
	case <-time.After(2 * time.Second):
		close(client.releaseFetch)
		t.Fatal("fetch did not start")
	}
	cancel()
	select {
	case <-client.terminateCalled:
	case <-time.After(2 * time.Second):
		close(client.releaseFetch)
		t.Fatal("canceled poll did not terminate IMAP")
	}
	close(client.releaseFetch)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("poll did not exit")
	}
	require.Empty(t, client.seenIDs())
	tasks, err := h.taskRepo.ListByProject(h.ctx, h.project.ID, "")
	require.NoError(t, err)
	require.Empty(t, tasks)
}

func TestNativeChannelMailboxPollingRequiresAssignment(t *testing.T) {
	h := newEmailPollReceiptTestHarness(t)
	ctx := models.WithPrincipal(h.ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	other := &models.Project{Name: "Second mailbox project"}
	require.NoError(t, h.env.Projects.Create(ctx, other))
	db := h.env.ChannelConnections
	m := channel.NewManager(1, db)
	defer m.Shutdown(ctx)
	r := NewChannelMessageRouter(h.env.ChannelTargets, h.env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(h.env.ProjectAccess), true)
	r.ConfigureConnections(db, m, db.Authorize)
	h.svc.SetChannelMessageRouter(r)
	r.OpenNative(h.svc, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	polls := make(chan context.Context, 8)
	checks := 0
	h.svc.connectIMAP = func(ctx context.Context, _ EmailRuntimeConfig) (emailIMAPClient, error) {
		if ctx.Value(mailboxKey{}) != nil {
			polls <- ctx
		} else {
			checks++
		}
		return newFakeEmailIMAPClient(), nil
	}
	project := h.project.ID
	require.NoError(t, r.ManageNative(ctx, project, NativeChange{Provider: "email", Operation: "save", Email: EmailRuntimeConfig{Address: "bot@example.com", Password: "test", IMAPHost: "imap.example.com", SMTPHost: "smtp.example.com", IMAPPort: 993, SMTPPort: 587}}))
	cards := r.NativeAccounts(ctx, project)
	require.Len(t, cards, 1)
	id := cards[0].Connection.ID
	require.True(t, cards[0].Connection.Enabled)
	require.Equal(t, "stopped", m.Status(id, 0).State)
	change := func(project, operation string, active bool) {
		t.Helper()
		cards := r.NativeAccounts(ctx, project)
		require.Len(t, cards, 1)
		a := cards[0].Assignment
		a.Active = active
		require.NoError(t, r.ManageNative(ctx, project, NativeChange{Provider: "email", Operation: operation, ID: id, Revision: cards[0].Connection.Revision, Assignment: a}))
	}
	nextPoll := func() context.Context {
		t.Helper()
		select {
		case poll := <-polls:
			return poll
		case <-time.After(3 * time.Second):
			t.Fatal("mailbox did not poll")
			return nil
		}
	}
	change(project, "test", false)
	require.Equal(t, 2, checks)
	require.NoError(t, r.ReloadConnections(ctx))
	require.Equal(t, "stopped", m.Status(id, 0).State)
	change(project, "save", true)
	first := nextPoll()
	change(project, "disable", true)
	require.Equal(t, "stopped", m.Status(id, 0).State)
	change(project, "save", true)
	require.Equal(t, "stopped", m.Status(id, 0).State)
	require.Eventually(t, func() bool { return first.Err() != nil }, time.Second, time.Millisecond)
	change(project, "enable", true)
	nextPoll()
	change(other.ID, "save", true)
	nextPoll()
	change(project, "save", false)
	active := nextPoll()
	require.NoError(t, active.Err())
	change(other.ID, "save", false)
	require.Equal(t, "stopped", m.Status(id, 0).State)
	change(other.ID, "save", false) // An unassigned mailbox stays stopped on an unchanged save.
	require.Equal(t, "stopped", m.Status(id, 0).State)
	require.Eventually(t, func() bool { return active.Err() != nil }, time.Second, time.Millisecond)
	require.NoError(t, r.ReloadConnections(ctx))
	require.Equal(t, "stopped", m.Status(id, 0).State)
	require.Empty(t, polls)
}

type timedOutSearchClient struct{ emailIMAPClient }

func (timedOutSearchClient) UidSearch(*imap.SearchCriteria) ([]uint32, error) {
	return nil, context.DeadlineExceeded
}

func TestNativeChannelMailboxPollHealth(t *testing.T) {
	h := newEmailPollReceiptTestHarness(t)
	ctx := models.WithPrincipal(h.ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := h.env.ChannelConnections
	m := channel.NewManager(1, db)
	defer m.Shutdown(ctx)
	r := NewChannelMessageRouter(h.env.ChannelTargets, h.env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(h.env.ProjectAccess), true)
	r.ConfigureConnections(db, m, db.Authorize)
	r.SetAlertService(NewAlertService(h.env.Alerts, nil))
	h.svc.SetChannelMessageRouter(r)
	r.OpenNative(h.svc, nil, base64.StdEncoding.EncodeToString(make([]byte, 32)))
	results := make(chan error, 1)
	h.svc.connectIMAP = func(ctx context.Context, _ EmailRuntimeConfig) (emailIMAPClient, error) {
		if ctx.Value(mailboxKey{}) != nil {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case err := <-results:
				if err == context.DeadlineExceeded {
					return timedOutSearchClient{newFakeEmailIMAPClient()}, nil
				}
				if err != nil {
					return nil, err
				}
			}
		}
		return newFakeEmailIMAPClient(), nil
	}
	project := h.project.ID
	cfg := EmailRuntimeConfig{Address: "bot@example.com", Password: "fixture", IMAPHost: "imap.example.com", SMTPHost: "smtp.example.com", IMAPPort: 993, SMTPPort: 587}
	require.NoError(t, r.ManageNative(ctx, project, NativeChange{Provider: "email", Operation: "save", Assignment: channel.Assignment{Active: true}, Email: cfg}))
	cards := r.NativeAccounts(ctx, project)
	require.Len(t, cards, 1)
	id := cards[0].Connection.ID
	check := func(state, label string) {
		t.Helper()
		require.Eventually(t, func() bool { return m.Status(id, 0).State == state }, 4*time.Second, 5*time.Millisecond)
		cards := r.NativeAccounts(ctx, project)
		require.Len(t, cards, 1)
		require.Equal(t, label, cards[0].Status)
		require.Equal(t, state == "ready", cards[0].Running)
		require.Equal(t, state == "ready", r.EmailProjectStatus(ctx, project).Running)
		if state == "starting" {
			label = ""
		}
		want := models.ConnectionWarning{Status: label, Unavailable: state == "authentication_failed"}
		require.Equal(t, want, r.ConnectionWarnings(ctx, map[string]string{id: "email"})[id])
		targets := []models.ChannelTarget{{Platform: "email", ConnectionID: id}}
		r.AnnotateDestinations(ctx, targets)
		require.Equal(t, want, targets[0].Warning)
	}
	check("starting", "Connecting")
	results <- emailLoginError(io.ErrUnexpectedEOF)
	check("backoff", "Reconnecting")
	rows, err := h.env.Alerts.ListByProject(ctx, project, 10)
	require.NoError(t, err)
	require.Empty(t, rows)
	require.True(t, m.Status(id, 0).LastSuccess.IsZero())
	results <- nil // An empty inbox is a successful poll.
	check("ready", "")
	require.False(t, m.Status(id, 0).LastSuccess.IsZero())
	require.Zero(t, m.Status(id, 0).Retries)
	results <- context.DeadlineExceeded // Login succeeds, but the unread search times out.
	require.NoError(t, m.Reconnect(id))
	check("backoff", "Reconnecting")
	results <- nil
	check("ready", "")
	results <- emailLoginError(errors.New("Invalid credentials"))
	require.NoError(t, m.Reconnect(id))
	check("authentication_failed", "Authentication failed")
	require.Eventually(t, func() bool {
		rows, err := h.env.Alerts.ListByProject(ctx, project, 10)
		return err == nil && len(rows) == 1 && rows[0].Scope == models.AlertScopeOrganization && strings.Contains(rows[0].Title, cfg.Address)
	}, time.Second, time.Millisecond)
	require.True(t, m.Status(id, 0).LastSuccess.IsZero())
	save := NativeChange{Global: true, ID: id, Revision: cards[0].Connection.Revision, Provider: "email", Operation: "save", Email: cfg}
	test := save
	test.Operation = "test"
	require.NoError(t, r.ManageNative(ctx, project, test))
	check("authentication_failed", "Authentication failed")
	require.NoError(t, r.ManageNative(ctx, project, save))
	require.Equal(t, save.Revision, r.NativeAccounts(ctx, project)[0].Connection.Revision)
	results <- nil
	check("ready", "")
	require.Eventually(t, func() bool {
		rows, err := h.env.Alerts.ListByProject(ctx, project, 10)
		return err == nil && len(rows) == 0
	}, time.Second, time.Millisecond)
}

func TestNativeChannelMailboxDisconnectRequiresOriginalKey(t *testing.T) {
	h := newEmailPollReceiptTestHarness(t)
	ctx := models.WithPrincipal(h.ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	project := h.project.ID
	db := h.env.ChannelConnections
	key := base64.StdEncoding.EncodeToString(make([]byte, 32))
	h.svc.connectIMAP = func(_ context.Context, cfg EmailRuntimeConfig) (emailIMAPClient, error) {
		if cfg.Password != "fixture" {
			return nil, channel.ErrAuthentication
		}
		return newFakeEmailIMAPClient(), nil
	}
	var r *ChannelMessageRouter
	open := func(key string) {
		if r != nil {
			require.NoError(t, r.manager.Shutdown(ctx))
		}
		r = NewChannelMessageRouter(h.env.ChannelTargets, h.env.Settings)
		r.SetProjectAuthorization(NewProjectAccessService(h.env.ProjectAccess), true)
		r.ConfigureConnections(db, channel.NewManager(1, db), db.Authorize)
		h.svc.SetChannelMessageRouter(r)
		r.OpenNative(h.svc, nil, key)
	}
	open(key)
	defer func() { _ = r.manager.Shutdown(ctx) }()
	cfg := EmailRuntimeConfig{Address: "bot@example.com", Password: "fixture", IMAPHost: "imap.example.com", IMAPPort: 993, SMTPHost: "smtp.example.com", SMTPPort: 587}
	require.NoError(t, r.ManageNative(ctx, project, NativeChange{Provider: "email", Operation: "save", Email: cfg, Assignment: channel.Assignment{Active: true}}))
	card := func() NativeAccount {
		cards := r.NativeAccounts(ctx, project)
		require.Len(t, cards, 1)
		return cards[0]
	}
	original := card()
	sealed := func() []byte {
		data, err := r.native.db.Mailbox(ctx, card().Connection)
		require.NoError(t, err)
		return data
	}
	before := sealed()
	change := func(op string) error {
		a := card()
		return r.ManageNative(ctx, project, NativeChange{Provider: "email", ID: original.Connection.ID, Revision: a.Connection.Revision, Assignment: a.Assignment, Operation: op})
	}
	for _, unavailable := range []string{base64.StdEncoding.EncodeToString([]byte(strings.Repeat("x", 32))), ""} {
		open(unavailable)
		require.ErrorContains(t, change("disconnect"), "mail-grant.key")
		require.Equal(t, original.Connection, card().Connection)
		require.Equal(t, original.Assignment, card().Assignment)
		require.Equal(t, before, sealed())
	}
	require.NoError(t, change("disable"))
	require.False(t, card().Connection.Enabled)
	require.Equal(t, before, sealed())
	open(key)
	require.NoError(t, change("enable"))
	require.NoError(t, change("disconnect"))
	require.False(t, card().Assignment.Active)
	saved, err := r.native.decrypt(card().Connection, sealed())
	require.NoError(t, err)
	require.Empty(t, saved.Password)
	require.Equal(t, cfg.SMTPHost, saved.SMTPHost)
}

func TestNativeChannelGitHubAutomation(t *testing.T) {
	ctx, env, _, _, _, _, _, p, r, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	r.ConfigureConnections(db, nil, db.Authorize)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	g := NewGitHubService(env.Settings, "1", "fixture", "unused", "")
	g.SetChannelMessageRouter(r)
	r.OpenNative(nil, g, "")
	g.httpClient = &http.Client{Transport: githubRoundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("validation contacted GitHub")
		return nil, nil
	})}
	p.RepoURL = "https://github.com/acme/repo"
	require.NoError(t, env.Projects.Update(ctx, p))
	require.NoError(t, env.Settings.Set(ctx, GitHubSettingAuthMode, GitHubAuthModeApp))
	builder := NewAutomationCapabilitySnapshotBuilder(env.Projects, nil, nil, env.Settings)
	builder.SetGitHubAuthRepository(env.GitHubAuth)
	builder.SetGitHubConnectionProvider(g)
	validator := NewAutomationSaveValidator(nil, nil)
	validator.SetCapabilityDependencies(env.Projects, env.Settings, env.GitHubAuth)
	validator.SetGitHubConnectionProvider(g)
	candidate := models.AutomationDraftCandidate{Nodes: []models.AutomationDraftNode{{Role: "github_inbox"}}}
	check := func(code string) {
		t.Helper()
		snapshot, err := builder.Build(ctx, p.ID)
		require.NoError(t, err)
		issues, err := validator.capabilityIssues(ctx, p.ID, candidate)
		require.NoError(t, err)
		if code == "" {
			require.Empty(t, issues)
		} else {
			require.Len(t, issues, 1)
			require.Equal(t, code, issues[0].Code)
		}
		require.Equal(t, code == "", snapshot.Integrations["github"].Configured)
	}
	add := func(id string) {
		binding, err := json.Marshal(gitBinding{API: "https://api.github.com", Installation: id, AppID: "1"})
		require.NoError(t, err)
		c := channel.Connection{ID: id, Provider: "github", Scope: "github.com", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Account: "app:" + id, CredentialRef: "native:app", Config: string(binding), Enabled: true}
		require.NoError(t, r.native.db.SaveNative(ctx, p.ID, c, channel.Assignment{Active: true}, nil, false))
	}
	add("11")
	nativePolicy(t, ctx, db, p.ID, "github", nativeMode("actions.read", "allow"), nativeList("", "outbound.repository", "github.com/acme/repo"))
	check("github_approval_inbox_unavailable")
	require.NoError(t, env.GitHubAuth.UpsertAuthorizedActor(ctx, &models.GitHubAuthorizedActor{GitHubLogin: "automation-bot"}))
	check("")
	// A global installation cannot rescue ambiguous, denied or revoked access.
	require.NoError(t, env.Settings.Set(ctx, githubSettingInstallationID, "99"))
	add("12")
	check("github_auth_unavailable")
	require.NoError(t, db.Assign(ctx, p.ID, "11", true, true, 1))
	check("")
	nativePolicy(t, ctx, db, p.ID, "github", channel.Edit{IDs: []string{"11"}, Field: "actions.read", Op: "mode", Mode: "off"})
	check("github_auth_unavailable")
	nativePolicy(t, ctx, db, p.ID, "github", channel.Edit{IDs: []string{"11"}, Field: "actions.read", Op: "mode", Mode: "allow"})
	p.RepoURL = "https://github.com/acme/other"
	require.NoError(t, env.Projects.Update(ctx, p))
	check("github_auth_unavailable")
	p.RepoURL = "https://github.com/acme/repo"
	require.NoError(t, env.Projects.Update(ctx, p))
	require.NoError(t, db.Assign(ctx, p.ID, "12", false, false, 1))
	require.NoError(t, r.ManageNative(ctx, p.ID, NativeChange{Provider: "github", ID: "11", Revision: 1, Operation: "disable", Assignment: channel.Assignment{Active: true, Default: true, Revision: 2}}))
	check("github_auth_unavailable")
	require.NoError(t, db.Assign(ctx, p.ID, "11", false, false, 3))
	check("github_auth_unavailable")
	p = &models.Project{Name: "Unmanaged", RepoURL: p.RepoURL}
	require.NoError(t, env.Projects.Create(ctx, p))
	check("")
}

func TestGitHubEditorChannelActions(t *testing.T) {
	ctx, env, _, _, _, _, _, p, _, _, _, _, _ := setupChannelMessageRouterTest(t)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	db := env.ChannelConnections
	c := channel.Connection{ID: "11", Provider: "github", Scope: "github.com", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Account: "app:11", CredentialRef: "native:app", Enabled: true}
	require.NoError(t, db.Save(ctx, c, 0))
	require.NoError(t, db.Assign(ctx, p.ID, c.ID, true, false, 0))
	uid := discordTestMember(t, env, "contributor")
	caller := models.WithPrincipal(ctx, models.Principal{UserID: uid, OrgID: models.DefaultOrgID})
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, uid, "editor"))
	operations := []string{"create_issue", "comment", "labels", "close", "publish_pr", "publish_branch", "replace_branch"}
	edits := []channel.Edit{nativeList("", "outbound.repository", "github.com/acme/repo"), nativeMode("actions.read", "allow"), nativeMode("actions.forward_feedback", "allow")}
	for _, op := range operations {
		edits = append(edits, nativeMode("actions."+op, "allow"))
	}
	nativePolicy(t, ctx, db, p.ID, "github", edits...)
	origin, err := db.Resolve(caller, p.ID, "github", c.ID)
	require.NoError(t, err)
	origin.Principal = uid
	check := func(op, target string) error {
		return db.Authorize(caller, channel.Action{Origin: origin, Operation: op, Kind: "repository", Target: target, Body: `{}`})
	}
	const repo = "github.com/acme/repo"
	for _, op := range operations {
		require.NoError(t, check(op, repo), op)
		require.ErrorIs(t, check(op, "github.com/acme/other"), channel.ErrUnavailable, op)
	}
	require.ErrorIs(t, check("forward_feedback", repo), channel.ErrUnavailable)
	nativePolicy(t, ctx, db, p.ID, "github", nativeMode("actions.replace_branch", "off"), nativeMode("actions.comment", "ask"))
	require.ErrorIs(t, check("replace_branch", repo), channel.ErrUnavailable)
	require.ErrorIs(t, check("comment", repo), channel.ErrReview)
	require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, p.ID, uid, "viewer"))
	require.ErrorIs(t, check("publish_branch", repo), channel.ErrUnavailable)
}
