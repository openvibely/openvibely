package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/openvibely/openvibely/internal/testutil/xfixture"
	"github.com/stretchr/testify/require"
)

func TestXCallbackDefaultPort(t *testing.T) {
	ctx, x, api, existing, _ := setupXRefresh(t, time.Hour)
	o, err := x.db.Inbound(ctx, existing.C.ID, "", existing.C.Account)
	require.NoError(t, err)
	x.redirect = "https://public.example:443/channels/x/oauth/callback"
	link, err := x.Begin(ctx, o.Project, "browser", XConnect{Client: "new-app", AppCap: 500, Cap: 200, Estimate: 1})
	require.NoError(t, err)
	u, err := url.Parse(link)
	require.NoError(t, err)
	api.Bind("21", u.Query().Get("code_challenge"))
	state := u.Query().Get("state")
	_, err = x.Callback(ctx, "browser", "public.example:8443", state, "21")
	require.Error(t, err)
	_, err = x.Callback(ctx, "browser", "public.example", state, "21")
	require.NoError(t, err)
}

func TestXAccountsDurableRouting(t *testing.T) {
	env := teststores.New(t)
	ctx, base, _, auth, p, other := setupXServiceTestWithStores(t, env)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	db := env.ChannelConnections.(persistence.XStore)
	env.ChannelConnections.(persistence.AlertUploads).SetAlertUploads(t.TempDir())
	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: p.ID, XUserID: "77", Username: "jimbob", ApplicationUserID: models.BootstrapUserID}))
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "X", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	manager := channel.NewManager(4, db)
	router.ConfigureConnections(db, manager, db.Authorize)
	base.SetRuntime(nil, nil, nil, func(context.Context, ChannelChatRunRequest) {}, nil, nil, nil, router)
	api := &xfixture.API{Streams: make(chan *io.PipeWriter, 3)}
	x := OpenXAccounts(t.Context(), db, base, xfixture.Redirect, xfixture.LoadKey, api)
	require.Empty(t, x.SetupProblem())
	connect := func(code string) string {
		t.Helper()
		link, err := x.Begin(ctx, p.ID, "browser", XConnect{Client: "app", AppBearer: "app-bearer", AppCap: 500, Cap: 200, Estimate: 1, XOptions: XOptions{Intake: true, Responses: true, WrittenApproval: true, AutomationConsent: true, Scopes: strings.Fields("tweet.write dm.read dm.write bookmark.read bookmark.write follows.write media"), DMOptIn: []string{"77"}, ReplyOptIn: []string{"77"}}})
		require.NoError(t, err)
		u, _ := url.Parse(link)
		q := u.Query()
		api.Bind(code, q.Get("code_challenge"))
		state := q.Get("state")
		_, err = x.Callback(models.WithPrincipal(ctx, models.Principal{UserID: "other"}), "browser", "127.0.0.1:9111", state, code)
		require.Error(t, err)
		_, err = x.Callback(ctx, "browser", "untrusted.example", state, code)
		require.Error(t, err)
		_, err = x.Callback(ctx, "wrong", "127.0.0.1:9111", state, code)
		require.Error(t, err)
		id, err := x.Callback(ctx, "browser", "127.0.0.1:9111", state, code)
		require.NoError(t, err)
		return id
	}
	first, second := connect("11"), connect("22")
	link, err := x.Begin(ctx, p.ID, "browser", XConnect{Client: "app", Connection: first, Revision: 1, Cap: 200, Estimate: 1})
	require.NoError(t, err)
	redirect, err := url.Parse(link)
	require.NoError(t, err)
	api.Bind("33", redirect.Query().Get("code_challenge"))
	_, err = x.Callback(ctx, "browser", "127.0.0.1:9111", redirect.Query().Get("state"), "33")
	require.Error(t, err)
	original, err := db.XLoad(ctx, first)
	require.NoError(t, err)
	require.Equal(t, "11", original.C.Account)
	var initialConfig xAccountConfig
	require.NoError(t, json.Unmarshal([]byte(original.C.Config), &initialConfig))
	require.NotZero(t, initialConfig.ConnectedAt)
	require.EqualValues(t, 1, original.C.Revision)
	require.NoError(t, manager.Shutdown(ctx))
	for _, id := range []string{first, second} {
		v, err := x.Manage(ctx, p.ID, XManage{Connection: id, Revision: 1, Operation: "verify", Handle: "@jimbob", Field: "inbound.sender"})
		require.NoError(t, err)
		require.Equal(t, "77", v.(channel.Member).ID)
	}
	change := channel.Changes{Provider: "x"}
	snap, err := router.Permissions(ctx, p.ID, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snap[0].Version
	for key, mode := range map[string]string{"inbound.account": "all", "inbound.sender": "list", "actions.send": "allow", "actions.reply": "allow", "outbound.account": "all", "outbound.public": "all", "outbound.user": "all", "actions.dm": "allow", "actions.thread": "allow", "actions.search": "allow", "actions.timeline": "allow", "actions.quote": "allow", "actions.media": "allow", "actions.follow": "allow", "actions.unfollow": "allow", "actions.unbookmark": "allow", "actions.bookmark": "allow", "actions.repost": "allow"} {
		change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: key, Op: "mode", Mode: mode})
	}
	change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: "inbound.sender", Op: "add", Members: []channel.Member{{ID: "77"}}})
	_, err = router.Permissions(ctx, p.ID, []channel.Changes{change}, true)
	require.NoError(t, err)
	// Pausing one receiver must not require re-verifying the same sender.
	require.NoError(t, db.XSwitch(ctx, p.ID, second, 1, "disable"))
	require.NoError(t, db.XSwitch(ctx, p.ID, second, 2, "enable"))
	// Commit a replacement grant for the same account before receiving the shared mention.
	reconnected, err := db.XLoad(ctx, second)
	require.NoError(t, err)
	require.NoError(t, db.XCommit(ctx, p.ID, reconnected, false, false))
	tweet := XTweet{ID: "101", ConversationID: "99", AuthorID: "77", Text: "ship it"}
	longPoll := strings.Repeat("Review this release. ", 17) + "Do not publish. Draft only."
	var rejectUpload, timeoutUpload, losePostResponse atomic.Bool
	var threadFailure, threadCalls atomic.Int32
	var recoveryCalls atomic.Int32
	var gapMention, allowPoll, rejectNext, throttleNext, privateFollow, failRemoval atomic.Bool
	var removals atomic.Int32
	var rejoining atomic.Bool
	lookup, resume := make(chan struct{}), make(chan struct{})
	polls := make(chan string, 8)
	api.Hook = func(req *http.Request) (int, string) {
		if req.Method == http.MethodGet && req.URL.Path == "/2/activity/subscriptions" && req.URL.Query().Get("user_id") == "11" && rejoining.Swap(false) {
			close(lookup)
			select {
			case <-resume:
			case <-req.Context().Done():
				return 503, "{}"
			}
		}
		if req.Method == http.MethodDelete && req.URL.Path == "/2/activity/subscriptions/11" {
			removals.Add(1)
			if failRemoval.Load() {
				return 503, "{}"
			}
		}
		if req.Method == http.MethodPost && req.URL.Path == "/2/users/11/following" && privateFollow.Swap(false) {
			return 200, `{"data":{"following":false,"pending_follow":true}}`
		}
		if req.URL.Path == "/2/media/upload/81/append" && timeoutUpload.Swap(false) {
			return http.StatusRequestTimeout, `{}`
		}
		if req.URL.Path == "/2/media/upload/81/finalize" && rejectUpload.Swap(false) {
			return 400, `{}`
		}
		if req.URL.Path == "/2/tweets" && threadFailure.Load() != 0 && threadCalls.Add(1) == 2 {
			// The second request is still in flight. The final review update has not run.
			alerts, err := env.Alerts.ListByProject(ctx, p.ID, 20)
			if err != nil || !slices.ContainsFunc(alerts, func(v models.Alert) bool {
				return v.Message == "X thread — 1 of 3 tweets confirmed\nTweet 1 — Published\nTweet 2 — Delivery unknown\nTweet 3 — Not attempted"
			}) {
				t.Errorf("missing in-flight thread progress: %v", err)
			}
			if threadFailure.Load() == 403 {
				return 403, "{}"
			}
			return 201, `{"data":`
		}
		if req.URL.Path == "/2/tweets" && losePostResponse.Swap(false) {
			return 201, `{"data":`
		}
		if req.URL.Path == "/2/tweets" && throttleNext.Swap(false) {
			return 429, `{"limit_scope":"user","retry_after":1}`
		}
		if req.URL.Path == "/2/tweets" && rejectNext.Swap(false) {
			return 403, "{}"
		}
		if strings.HasSuffix(req.URL.Path, "/mentions") {
			if !strings.Contains(","+req.URL.Query().Get("tweet.fields")+",", ",note_tweet,") {
				t.Error("poll omitted note_tweet")
			}
			if !allowPoll.Load() {
				t.Error("unexpected poll during healthy stream")
			}
			id := strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer access-")
			if req.URL.Path != "/2/users/"+id+"/mentions" {
				t.Error("wrong account")
			}
			polls <- id
			if id == "11" {
				if req.URL.Query().Get("since_id") == "105" {
					select {
					case <-resume:
						return 200, fmt.Sprintf(`{"data":[{"id":"106","author_id":"77","conversation_id":"99","text":"during reauthorization","created_at":%q}]}`, time.Now().UTC().Format(time.RFC3339))
					default:
					}
					return 200, `{"data":[]}`
				}
				if req.URL.Query().Get("since_id") != "101" {
					t.Error("missing checkpoint")
				}
				now := time.Now().UTC().Format(time.RFC3339)
				if req.URL.Query().Get("pagination_token") == "next" {
					return 200, fmt.Sprintf(`{"data":[{"id":"101","author_id":"77","conversation_id":"99","text":"dup","created_at":%q}]}`, now)
				}
				return 200, fmt.Sprintf(`{"data":[{"id":"105","author_id":"88","text":"unauthorized","created_at":%q},{"id":"104","author_id":"77","conversation_id":"99","text":"fallback","note_tweet":{"text":%q},"created_at":%q}],"meta":{"next_token":"next"}}`, now, longPoll, now)
			}
			if req.URL.Query().Get("since_id") == "106" {
				return 200, fmt.Sprintf(`{"data":[{"id":"107","author_id":"77","conversation_id":"99","text":"during rotation","created_at":%q}]}`, time.Now().UTC().Format(time.RFC3339))
			}
			if gapMention.Load() {
				switch recoveryCalls.Add(1) {
				case 1:
					return 429, `{"limit_scope":"user","retry_after":1}`
				case 2:
					return 503, `{}`
				}
				if req.URL.Query().Get("since_id") != "103" {
					t.Error("recovery skipped the fallback checkpoint")
				}
				return 200, fmt.Sprintf(`{"data":[{"id":"104","author_id":"77","conversation_id":"99","text":"during gap","created_at":%q}]}`, time.Now().UTC().Format(time.RFC3339))
			}
			return 200, `{"data":[]}`
		}
		return 0, ""
	}
	for _, id := range []string{first, second} {
		g, err := db.XLoad(ctx, id)
		require.NoError(t, err)
		require.NotContains(t, string(g.Token), "refresh-")
		require.NoError(t, db.Acquire(ctx, g.C, "lease"))

		runtime, err := x.open(ctx, g.C)
		require.NoError(t, err)
		r := runtime.(*xRuntime)
		require.NoError(t, r.acceptMention(ctx, "lease", tweet, persistence.XMention{}))
		require.NoError(t, r.acceptMention(ctx, "lease", tweet, persistence.XMention{}))
		require.NoError(t, r.acceptMention(ctx, "lease", XTweet{ID: "102", AuthorID: "88", Text: "unauthorized"}, persistence.XMention{}))
		require.NoError(t, db.Release(ctx, id, "lease"))
		cursor, _, err := db.Checkpoint(ctx, id)
		require.NoError(t, err)
		require.Equal(t, "101", cursor)
	}
	tasks, err := env.Tasks.ListByProject(ctx, p.ID, string(models.CategoryChat))
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	a, err := db.Origin(ctx, "task", tasks[0].ID)
	require.NoError(t, err)
	require.Equal(t, first, a.ConnectionID)
	queued, err := env.ThreadInputs.ListPendingForChat(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	b, err := db.Origin(ctx, "input", queued[0].ID)
	require.NoError(t, err)
	require.Equal(t, second, b.ConnectionID)
	tools, managed := x.InputTools(ctx, tasks[0].ID, queued[0])
	require.True(t, managed)
	require.NotNil(t, tools)
	bad := queued[0]
	bad.XAccountID = "11"
	tools, managed = x.InputTools(ctx, tasks[0].ID, bad)
	require.True(t, managed)
	require.Nil(t, tools)
	g, err := db.XLoad(ctx, first)
	require.NoError(t, err)
	var token xToken
	require.NoError(t, x.unseal(grantLabel(g.C), g.Token, &token))
	token.Until = 1
	require.NoError(t, db.XRotate(ctx, g, x.seal(grantLabel(g.C), token)))
	require.ErrorIs(t, db.XRotate(ctx, g, g.Token), channel.ErrConflict)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if _, _, err := x.token(ctx, g.C); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	require.Equal(t, 1, api.Refresh)
	manager = channel.NewManager(4, db)
	defer manager.Shutdown(ctx)
	router.ConfigureConnections(db, manager, db.Authorize)
	x = OpenXAccounts(t.Context(), db, base, xfixture.Redirect, xfixture.LoadKey, api)
	x.SetAlertService(NewAlertService(env.Alerts, nil))
	require.NoError(t, router.ReloadConnections(ctx))
	waitStream := func() *io.PipeWriter {
		t.Helper()
		require.Eventually(t, func() bool {
			v, err := x.List(ctx, p.ID)
			return err == nil && len(v) == 2 && v[0].Streaming && v[1].Streaming
		}, 6*time.Second, 15*time.Millisecond)
		select {
		case w := <-api.Streams:
			return w
		default:
			t.Fatal("no HTTP stream")
			return nil
		}
	}
	w := waitStream()
	require.Empty(t, api.Streams)
	// Stream replay after restart must not repeat either account's work.
	event := func(account, tag, id string) {
		_, err := fmt.Fprintf(w, `{"data":{"created_at":%q,"event_type":"post.mention.create","filter":{"user_id":%q},"tag":"ov-%s","payload":{"id":%q,"conversation_id":"99","author_id":"77","text":"ship it"}}}`+"\n", time.Now().UTC().Format(time.RFC3339), account, tag, id)
		require.NoError(t, err)
	}
	event("11", second, "109")
	event("11", first, "101")
	event("22", second, "101")
	event("22", second, "103")
	require.Eventually(t, func() bool { cursor, _, _ := db.Checkpoint(ctx, second); return cursor == "103" }, time.Second*3, 10*time.Millisecond)
	allowPoll.Store(true)
	require.NoError(t, w.Close())
	require.Eventually(t, func() bool {
		status, e := x.List(ctx, p.ID)
		return e == nil && len(status) == 2 && status[0].Polling && status[1].Polling && len(polls) == 3
	}, time.Second, 5*time.Millisecond)
	require.Equal(t, "ready", manager.Status(first, time.Hour).State)
	require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "search", Text: "during fallback"}).OK)
	require.ElementsMatch(t, []string{"11", "11", "22"}, []string{<-polls, <-polls, <-polls})
	// A new mention arrives after the fallback poll but before the HTTP stream returns.
	gapMention.Store(true)
	w = waitStream()
	require.Eventually(t, func() bool { return len(polls) == 2 }, 3*time.Second, 10*time.Millisecond)
	require.ElementsMatch(t, []string{"11", "22"}, []string{<-polls, <-polls})
	// Stream delivery continues while the recovery request is throttled.
	event("22", second, "105")
	require.Eventually(t, func() bool { cursor, _, _ := db.Checkpoint(ctx, second); return cursor == "105" }, 3*time.Second, 10*time.Millisecond)
	require.Eventually(t, func() bool {
		inputs, err := env.ThreadInputs.ListPendingForChat(ctx, p.ID)
		return err == nil && len(inputs) == 5 && inputs[4].Content == "during gap"
	}, 8*time.Second, 20*time.Millisecond)
	require.EqualValues(t, 3, recoveryCalls.Load())
	event("22", second, "104")
	g, err = db.XLoad(ctx, first)
	require.NoError(t, err)
	require.Positive(t, g.LastGap)
	require.Empty(t, api.Streams)
	queued, err = env.ThreadInputs.ListPendingForChat(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, queued, 5)
	require.Equal(t, "105", queued[3].XReplyToTweetID)
	require.Equal(t, "during gap", queued[4].Content)
	require.Equal(t, "104", queued[2].XReplyToTweetID)
	require.Equal(t, longPoll, queued[2].Content)
	cursor, _, err := db.Checkpoint(ctx, first)
	require.NoError(t, err)
	require.Equal(t, "105", cursor, "skip the unauthorized mention after the last accepted post")
	cursor, _, err = db.Checkpoint(ctx, second)
	require.NoError(t, err)
	require.Equal(t, "105", cursor)
	require.False(t, router.Send(ctx, p.ID, SendMessageRequest{Target: "x:me", Message: "ambiguous"}).OK)
	require.False(t, router.Send(ctx, other.ID, SendMessageRequest{Target: "x:me", ConnectionID: first, Message: "wrong"}).OK)
	approveWithMessage := func(expected string) {
		t.Helper()
		alerts, err := env.Alerts.ListByProject(ctx, p.ID, 20)
		require.NoError(t, err)
		var alert string
		for _, v := range alerts {
			if v.DecisionState == models.AlertDecisionPending {
				alert = v.ID
			}
		}
		require.NotEmpty(t, alert)
		handled, err := router.ReviewChannelAction(ctx, p.ID, alert, "approved")
		require.NoError(t, err)
		require.True(t, handled)
		latest, err := env.Alerts.ListByProject(ctx, p.ID, 20)
		require.NoError(t, err)
		for _, item := range latest {
			if item.ID == alert {
				require.Equal(t, expected, item.Message)
				return
			}
		}
		t.Fatal("missing reviewed alert")
	}
	approve := func() { t.Helper(); approveWithMessage("Channel delivery outcome: sent") }
	replyRouter := router.ForWork(tasks[0].ID)
	for _, tc := range []struct{ post, text, want string }{
		{"999", "wrong post", "X reply blocked or unconfirmed"},
		{a.Parent, "reply 11", channel.ErrReview.Error()},
	} {
		result := replyRouter.Send(ctx, p.ID, SendMessageRequest{Target: "x:reply:" + tc.post, Message: tc.text})
		require.Equal(t, tc.want, result.Error)
		require.Equal(t, "x:reply:"+tc.post, result.Target)
		sends, err := env.Fixtures.ChannelMessageSends(ctx, p.ID)
		require.NoError(t, err)
		var matches []models.ChannelMessageSend
		for _, send := range sends {
			if send.MessagePreview == tc.text {
				matches = append(matches, send)
			}
		}
		require.Len(t, matches, 1)
		audit := matches[0]
		require.Equal(t, first, audit.ConnectionID)
		require.Equal(t, "x", audit.Platform)
		require.Equal(t, "reply", audit.TargetKind)
		require.Equal(t, tc.post, audit.ThreadID)
		require.False(t, audit.Success)
		require.Equal(t, tc.want, audit.Error)
		require.False(t, audit.CreatedAt.IsZero())
	}
	approve()
	reply := channel.Action{Origin: b, Kind: "account", Operation: "reply", Target: b.Conversation, Thread: b.Parent, Body: "reply " + b.Account}
	require.True(t, router.sendBound(ctx, reply, nil).PendingReview)
	generation := manager.Status(second, 0).Generation
	_, err = x.Manage(ctx, p.ID, XManage{Connection: second, Revision: b.Revision, Operation: "enable"})
	require.NoError(t, err)
	require.Equal(t, generation, manager.Status(second, 0).Generation)
	approve()
	require.Equal(t, []string{"11:reply 11", "22:reply 22"}, api.Writes)
	send := func(id, text string) SendMessageResult {
		return router.Send(ctx, p.ID, SendMessageRequest{Target: "x:me", ConnectionID: id, Message: text})
	}
	scheduled := func(text string) SendMessageResult {
		t.Helper()
		svc := &LLMService{channelMessageRouter: router}
		tools := svc.taskSendMessageRuntimeTools(models.Task{ID: "calendar-task", ProjectID: p.ID, Category: models.CategoryActive, ScheduledRun: true}, "calendar-execution")
		input, err := json.Marshal(SendMessageRequest{Target: "x:me", ConnectionID: first, Message: text})
		require.NoError(t, err)
		output, handled, failed, err := tools.Executor(ctx, "send_message", input)
		require.NoError(t, err)
		require.True(t, handled)
		require.False(t, failed, output)
		var result SendMessageResult
		require.NoError(t, json.Unmarshal([]byte(output), &result), output)
		return result
	}
	deliveryState := func(id, expected string) {
		t.Helper()
		state, err := env.Fixtures.ChannelDeliveryState(ctx, id)
		require.NoError(t, err)
		require.Equal(t, expected, state)
		sends, err := env.Fixtures.ChannelMessageSends(ctx, p.ID)
		require.NoError(t, err)
		idx := slices.IndexFunc(sends, func(s models.ChannelMessageSend) bool { return s.ID == id })
		require.GreaterOrEqual(t, idx, 0)
		audit := sends[idx]
		require.Equal(t, expected, audit.DeliveryState)
		require.Equal(t, expected == "sent", audit.Success)
		if expected == "sent" {
			require.Empty(t, audit.Error)
		} else {
			require.NotEmpty(t, audit.Error)
		}
	}
	throttleNext.Store(true)
	queuedPost := scheduled("scheduled")
	require.True(t, queuedPost.Queued, "%+v", queuedPost)
	require.NotEmpty(t, queuedPost.DeliveryID)
	require.Empty(t, queuedPost.MessageID)
	deliveryState(queuedPost.DeliveryID, "retry")
	due, err := db.Due(ctx)
	require.NoError(t, err)
	require.NotContains(t, due, queuedPost.DeliveryID)
	require.Len(t, api.Writes, 2)
	require.Eventually(t, func() bool {
		ids, err := db.Due(ctx)
		return err == nil && slices.Contains(ids, queuedPost.DeliveryID)
	}, 5*time.Second, 50*time.Millisecond)
	require.NoError(t, router.RunDeliveryPass(ctx))
	deliveryState(queuedPost.DeliveryID, "sent")
	require.Contains(t, api.Writes, "11:scheduled")
	publicPost := send(first, "original")
	require.True(t, publicPost.OK)
	require.Equal(t, "x:me", publicPost.Target)
	require.True(t, send(second, "original").OK)
	unknown := scheduled("uncertain")
	require.False(t, unknown.Queued)
	require.False(t, unknown.OK)
	deliveryState(unknown.DeliveryID, "unknown")
	require.NoError(t, router.RunDeliveryPass(ctx))
	require.False(t, unknown.SafeToRetry)
	require.Len(t, api.Writes, 6, "the scheduled send must not replay")
	require.True(t, send(first, " UNCERTAIN ").OK)
	deliveryState(unknown.DeliveryID, "unknown")
	require.True(t, send(second, " UNCERTAIN ").OK)
	req := SendMessageRequest{Target: "x:me", ConnectionID: first, Message: "rejected", OperationID: "retry-1"}
	rejectNext.Store(true)
	postRejection := router.Send(ctx, p.ID, req)
	require.False(t, postRejection.OK || postRejection.Queued)
	require.True(t, postRejection.SafeToRetry)
	require.Equal(t, "Message rejected by X.", postRejection.Error)
	require.True(t, router.Send(ctx, p.ID, req).OK)
	require.True(t, router.Send(ctx, p.ID, req).OK)
	require.Len(t, api.Writes, 10)
	long := strings.Repeat("a", 280)
	for _, text := range []string{"Sorry, Saturday", long + " Draft only."} {
		reply := channel.Action{Origin: a, Kind: "account", Operation: "reply", Target: a.Conversation, Thread: a.Parent, Body: text}
		before := len(api.Writes)
		require.True(t, router.sendBound(ctx, reply, nil).PendingReview)
		require.Len(t, api.Writes, before)
		if text == "Sorry, Saturday" {
			approve()
		} else {
			approveWithMessage("X thread — 2 of 2 tweets published\nTweet 1 — Published\nTweet 2 — Published")
		}
	}
	require.Equal(t, []string{"11:Sorry, Saturday", "11:" + long, "11:Draft only."}, api.Writes[10:])
	require.Equal(t, []string{a.Parent, a.Parent, "901"}, api.ReplyParents[2:])
	require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "thread", Parts: []string{"part one", "part two"}}).OK)
	require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "search", Text: "test"}).OK)
	require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "bookmark", User: "77", Post: "101"}).OK)
	require.False(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "bookmark", User: "99", Post: "101"}).OK)
	require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "media", Text: "image", Media: "iVBORw0KGgo="}).OK)
	require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "unbookmark", User: "77", Post: "101"}).OK)
	bookmark := XAction{Connection: first, Operation: "bookmark", User: "77", Post: "101", OperationID: "re-add"}
	require.True(t, router.XAction(ctx, p.ID, bookmark).OK)
	require.True(t, router.XAction(ctx, p.ID, bookmark).OK)
	require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "media", Text: "another image post", Media: "iVBORw0KGgo="}).OK)
	mediaChange := channel.Changes{Provider: "x"}
	snap, err = router.Permissions(ctx, p.ID, []channel.Changes{mediaChange}, false)
	require.NoError(t, err)
	mediaChange.Version = snap[0].Version
	mediaChange.Edits = []channel.Edit{
		{IDs: []string{""}, Field: "actions.media", Op: "mode", Mode: "ask"},
		{IDs: []string{""}, Field: "actions.thread", Op: "mode", Mode: "ask"},
	}
	_, err = router.Permissions(ctx, p.ID, []channel.Changes{mediaChange}, true)
	require.NoError(t, err)
	for _, tc := range []struct {
		code    int32
		message string
	}{
		{403, "X thread — 1 of 3 tweets published\nTweet 1 — Published\nTweet 2 — Rejected by X\nTweet 3 — Not attempted"},
		{201, "X thread — 1 of 3 tweets confirmed\nTweet 1 — Published\nTweet 2 — Delivery unknown\nTweet 3 — Not attempted"},
	} {
		threadCalls.Store(0)
		threadFailure.Store(tc.code)
		before := len(api.Writes)
		thread := XAction{Connection: first, Operation: "thread", Parts: []string{"Release", "Details", "Download"}}
		require.True(t, router.XAction(ctx, p.ID, thread).PendingReview)
		approveWithMessage(tc.message)
		require.NoError(t, router.RunDeliveryPass(ctx))
		require.EqualValues(t, 2, threadCalls.Load())
		require.Equal(t, []string{"11:Release"}, api.Writes[before:])
		threadFailure.Store(0)
	}
	image := XAction{Connection: first, Operation: "media", Text: "approved image", Media: "iVBORw0KGgo="}
	beforeUpload := len(api.Writes)
	for _, failure := range []*atomic.Bool{&rejectUpload, &timeoutUpload} {
		failure.Store(true)
		require.True(t, router.XAction(ctx, p.ID, image).PendingReview)
		approveWithMessage("Media upload failed. Post was not sent.")
		require.False(t, failure.Load())
		require.Len(t, api.Writes, beforeUpload)
	}
	require.True(t, router.XAction(ctx, p.ID, image).PendingReview)
	approve()
	require.Equal(t, []string{"11:approved image"}, api.Writes[beforeUpload:])
	image.Text = "lost media post response"
	losePostResponse.Store(true)
	require.True(t, router.XAction(ctx, p.ID, image).PendingReview)
	approveWithMessage("Channel delivery outcome: unknown")
	require.False(t, losePostResponse.Load())
	// A separate approval may send the same post again.
	require.Len(t, api.Writes, beforeUpload+1)
	require.True(t, router.XAction(ctx, p.ID, image).PendingReview)
	approve()
	require.Equal(t, []string{"11:lost media post response"}, api.Writes[beforeUpload+1:])

	thanks := channel.Action{Origin: a, Kind: "account", Operation: "reply", Target: a.Conversation, Thread: a.Parent, Body: "Thanks"}
	rejectNext.Store(true)
	require.True(t, router.sendBound(ctx, thanks, nil).PendingReview)
	approveWithMessage("Message rejected by X.")
	require.False(t, rejectNext.Load())
	losePostResponse.Store(true)
	require.True(t, router.sendBound(ctx, thanks, nil).PendingReview)
	approveWithMessage("Channel delivery outcome: unknown")
	require.True(t, router.sendBound(ctx, thanks, nil).PendingReview)
	approve()
	require.Equal(t, "11:Thanks", api.Writes[len(api.Writes)-1])
	require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "media", Text: "video", Media: "AAAAGGZ0eXBtcDQyAAAAAG1wNDJpc29t"}).PendingReview)
	approve()
	privateFollow.Store(true)
	require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "follow", User: "77"}).PendingReview)
	approveWithMessage("Follow request sent, awaiting approval.")
	// An uncertain reservation would block a new follow after cancellation.
	for _, op := range []string{"unfollow", "follow"} {
		require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: op, User: "77"}).PendingReview)
		approve()
	}
	require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "repost", User: "77", Post: "101"}).PendingReview)
	approve()
	dm := SendMessageRequest{ConnectionID: first, Target: "x:user:77", Message: strings.Repeat("界", 10_000)}
	require.Contains(t, send(first, strings.Repeat("a", 281)).Error, "280 weighted characters")
	firstDM := router.Send(ctx, p.ID, dm)
	require.Equal(t, channel.ErrReview.Error(), firstDM.Error)
	require.Equal(t, dm.Target, firstDM.Target)
	require.Equal(t, first, firstDM.ConnectionID)
	approve()
	followUp := router.Send(ctx, p.ID, SendMessageRequest{ConnectionID: firstDM.ConnectionID, Target: firstDM.Target, Message: "follow-up"})
	require.Equal(t, channel.ErrReview.Error(), followUp.Error)
	require.Equal(t, dm.Target, followUp.Target)
	approve()
	dm.Message += "!"
	require.Contains(t, router.Send(ctx, p.ID, dm).Error, "10,000 characters")
	require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "timeline"}).OK)
	quote, err := json.Marshal(XAction{Connection: first, Operation: "quote", Text: "quote", Post: "101", User: "77"})
	require.NoError(t, err)
	rejectNext.Store(true)
	_, err = ExecuteXTool(ctx, router, p.ID, "x_post_action", quote)
	require.EqualError(t, err, "Message rejected by X.")
	require.True(t, router.XAction(ctx, p.ID, XAction{Connection: first, Operation: "quote", Text: "quote", Post: "101", User: "77"}).OK)
	require.NotEqual(t, channel.ErrReview.Error(), router.Send(ctx, p.ID, SendMessageRequest{ConnectionID: first, Target: "x:user:88", Message: "no opt-in"}).Error)
	setSendMode := func(mode string) {
		t.Helper()
		edit := channel.Changes{Provider: "x"}
		snapshot, err := router.Permissions(ctx, p.ID, []channel.Changes{edit}, false)
		require.NoError(t, err)
		edit.Version = snapshot[0].Version
		edit.Edits = []channel.Edit{{IDs: []string{""}, Field: "actions.send", Op: "mode", Mode: mode}}
		_, err = router.Permissions(ctx, p.ID, []channel.Changes{edit}, true)
		require.NoError(t, err)
	}
	setSendMode("ask")
	beforeReview := len(api.Writes)
	post := scheduled("reviewed schedule")
	require.True(t, post.Queued, "%+v", post)
	deliveryState(post.DeliveryID, "queued")
	require.NoError(t, router.RunDeliveryPass(ctx))
	require.Len(t, api.Writes, beforeReview)
	throttleNext.Store(true)
	approveWithMessage("Queued for automatic retry")
	deliveryState(post.DeliveryID, "retry")
	require.Eventually(t, func() bool {
		ids, err := db.Due(ctx)
		return err == nil && slices.Contains(ids, post.DeliveryID)
	}, 5*time.Second, 50*time.Millisecond)
	require.NoError(t, router.RunDeliveryPass(ctx))
	deliveryState(post.DeliveryID, "sent")
	require.NoError(t, router.RunDeliveryPass(ctx))
	require.Equal(t, []string{"11:reviewed schedule"}, api.Writes[beforeReview:])
	alerts, err := env.Alerts.ListByProject(ctx, p.ID, 20)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(alerts, func(alert models.Alert) bool {
		return strings.Contains(alert.Body, "reviewed schedule") && alert.Message == "Channel delivery outcome: sent"
	}))
	unconfirmed := scheduled("approved but unconfirmed")
	losePostResponse.Store(true)
	approveWithMessage("Channel delivery outcome: unknown")
	deliveryState(unconfirmed.DeliveryID, "unknown")
	require.False(t, losePostResponse.Load(), "the fixture intercepted the unconfirmed request before logging it")
	rejected := scheduled("declined schedule")
	alerts, err = env.Alerts.ListByProject(ctx, p.ID, 20)
	require.NoError(t, err)
	pending := slices.IndexFunc(alerts, func(alert models.Alert) bool { return alert.DecisionState == models.AlertDecisionPending })
	require.GreaterOrEqual(t, pending, 0)
	handled, err := router.ReviewChannelAction(ctx, p.ID, alerts[pending].ID, "rejected")
	require.NoError(t, err)
	require.True(t, handled)
	deliveryState(rejected.DeliveryID, "blocked")
	require.NoError(t, router.RunDeliveryPass(ctx))
	require.Len(t, api.Writes, beforeReview+1, "no replay of the lost response or rejected schedule")
	retryPost := scheduled("retry across OAuth renewal")
	throttleNext.Store(true)
	approveWithMessage("Queued for automatic retry")
	deliveryState(retryPost.DeliveryID, "retry")
	renewalPost := scheduled("pending during OAuth renewal")
	deliveryState(renewalPost.DeliveryID, "queued")
	// Hold subscription lookup while the other account keeps the shared stream live.
	link, err = x.Begin(ctx, p.ID, "browser", XConnect{Client: "app", Connection: first, Revision: 1, Cap: 200, Estimate: 1, XOptions: XOptions{Intake: true, AutomationConsent: true, Scopes: []string{"tweet.write"}}})
	require.NoError(t, err)
	redirect, err = url.Parse(link)
	require.NoError(t, err)
	api.Bind("11", redirect.Query().Get("code_challenge"))
	rejoining.Store(true)
	_, err = x.Callback(ctx, "browser", "127.0.0.1:9111", redirect.Query().Get("state"), "11")
	require.NoError(t, err)
	select {
	case <-lookup:
	case <-time.After(3 * time.Second):
		t.Fatal("account did not rejoin")
	}
	event("11", first, "106")
	_, err = io.WriteString(w, "\n") // Ensure the reader finished the previous frame.
	close(resume)
	require.NoError(t, err)
	require.Eventually(t, func() bool { cursor, _, _ := db.Checkpoint(ctx, first); return cursor == "106" }, 3*time.Second, 10*time.Millisecond)
	queued, err = env.ThreadInputs.ListPendingForChat(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, queued, 6)
	require.Equal(t, "during reauthorization", queued[5].Content)
	renewed, err := db.XLoad(ctx, first)
	require.NoError(t, err)
	var renewedConfig xAccountConfig
	require.NoError(t, json.Unmarshal([]byte(renewed.C.Config), &renewedConfig))
	require.Equal(t, initialConfig.ConnectedAt, renewedConfig.ConnectedAt)
	require.Equal(t, first, queued[5].ConnectionID)
	require.Eventually(t, func() bool {
		ids, err := db.Due(ctx)
		return err == nil && slices.Contains(ids, retryPost.DeliveryID)
	}, 5*time.Second, 50*time.Millisecond)
	require.NoError(t, router.RunDeliveryPass(ctx))
	deliveryState(retryPost.DeliveryID, "sent")
	approve()
	deliveryState(renewalPost.DeliveryID, "sent")
	require.Equal(t, []string{"11:retry across OAuth renewal", "11:pending during OAuth renewal"}, api.Writes[beforeReview+1:])
	setSendMode("allow")
	event("11", first, "106")
	require.Empty(t, api.Streams)
	// Reauthorize account 11 for posting only. Account 22 keeps the same stream.
	failRemoval.Store(true)
	link, err = x.Begin(ctx, p.ID, "browser", XConnect{Client: "app", Connection: first, Revision: 2, Cap: 200, Estimate: 1, XOptions: XOptions{AutomationConsent: true, Scopes: []string{"tweet.write"}}})
	require.NoError(t, err)
	redirect, err = url.Parse(link)
	require.NoError(t, err)
	api.Bind("11", redirect.Query().Get("code_challenge"))
	_, err = x.Callback(ctx, "browser", "127.0.0.1:9111", redirect.Query().Get("state"), "11")
	require.NoError(t, err)
	warning := func() bool {
		rows, e := env.Alerts.ListByProject(ctx, p.ID, 50)
		return e == nil && slices.ContainsFunc(rows, func(a models.Alert) bool { return a.Source == xStreamBudget })
	}
	require.Eventually(t, warning, 4*time.Second, 20*time.Millisecond)
	require.True(t, send(first, "outbound only").OK)
	failRemoval.Store(false)
	require.Eventually(t, func() bool {
		v, e := db.XLoad(ctx, first)
		return e == nil && v.Subscription == "" && removals.Load() >= 2 && !warning()
	}, 5*time.Second, 20*time.Millisecond)
	require.Empty(t, api.Streams)
	event("22", second, "106")
	require.Eventually(t, func() bool { cursor, _, _ := db.Checkpoint(ctx, second); return cursor == "106" }, 3*time.Second, 10*time.Millisecond)
	queued, err = env.ThreadInputs.ListPendingForChat(ctx, p.ID)
	require.NoError(t, err)
	require.EqualValues(t, 3, recoveryCalls.Load())
	require.Len(t, queued, 7, "stream replay must not repeat the recovered mention")
	// Rotate the shared app via the posting-only account. Only the listener should catch up.
	bearer := "replacement-bearer"
	api.SetStreamBearer(bearer)
	_, err = x.Manage(ctx, p.ID, XManage{Operation: "rotate_app", Connection: first, Revision: 3, AppRevision: xAppRevision(g), AppBearer: &bearer})
	require.NoError(t, err)
	require.Eventually(t, func() bool { cursor, _, _ := db.Checkpoint(ctx, second); return cursor == "107" }, 3*time.Second, 10*time.Millisecond)
	require.Len(t, api.Streams, 1)
	w = <-api.Streams
	event("22", second, "107")
	event("22", second, "108")
	require.Eventually(t, func() bool { cursor, _, _ := db.Checkpoint(ctx, second); return cursor == "108" }, 3*time.Second, 10*time.Millisecond)
	queued, err = env.ThreadInputs.ListPendingForChat(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, queued, 9)
	require.Equal(t, "during rotation", queued[7].Content)
	require.Equal(t, second, queued[7].ConnectionID)
	_, err = x.Manage(ctx, p.ID, XManage{Operation: "default", Connection: first, Revision: 3, Default: true})
	require.NoError(t, err)
	disconnected, err := x.Manage(ctx, p.ID, XManage{Operation: "disconnect", Connection: first, Revision: 3})
	require.Equal(t, map[string]bool{"disconnected": true, "revoked": true, "unsubscribed": true}, disconnected)
	require.NoError(t, err)
	require.False(t, send(first, "disabled").OK)
	_, err = x.Manage(ctx, p.ID, XManage{Operation: "default", Connection: first, Revision: 4, Default: true})
	require.ErrorIs(t, err, channel.ErrUnavailable)
	_, err = x.Manage(ctx, p.ID, XManage{Operation: "default", Connection: second, Revision: b.Revision, Default: true})
	require.NoError(t, err)
	assignment, err := db.Assignment(ctx, p.ID, second)
	require.NoError(t, err)
	require.True(t, assignment.Default)
	senders, err := auth.ListByProject(ctx, p.ID)
	require.NoError(t, err)
	require.Len(t, senders, 1)
	require.NoError(t, auth.Delete(ctx, p.ID, senders[0].ID))
	listening, err := db.XListening(ctx, second)
	require.NoError(t, err)
	require.False(t, listening, "stale sender list must not keep intake running")
	require.Error(t, db.XCheck(ctx, channel.Action{Origin: b, Kind: "account", Operation: "ingest", Target: b.Account}))
	require.False(t, router.sendBound(ctx, channel.Action{Origin: b, Kind: "account", Operation: "reply", Target: b.Conversation, Thread: b.Parent, Body: "revoked"}, nil).PendingReview)
	require.True(t, send(second, "still works").OK)
	raw, _ := json.Marshal(g)
	require.NotContains(t, string(raw), "access-")
	require.NoError(t, db.XLimit(ctx, "app", "", "POST /tweets", time.Now().Unix()+60))
	require.False(t, send(second, "limited").OK)
}

func TestXStreamDeniedOrThrottled(t *testing.T) {
	for _, code := range []int{401, 403, 429} {
		t.Run(fmt.Sprint(code), func(t *testing.T) {
			env := teststores.New(t)
			ctx, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
			ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
			db := env.ChannelConnections.(persistence.XStore)
			manager := channel.NewManager(1, db)
			defer manager.Shutdown(ctx)
			router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			router.ConfigureConnections(db, manager, db.Authorize)
			base.SetRuntime(nil, nil, nil, nil, nil, nil, nil, router)
			api := &xfixture.API{Hook: func(req *http.Request) (int, string) {
				if req.URL.Path != "/2/activity/stream" {
					t.Errorf("unexpected request %s", req.URL.Path)
				}
				return code, "{}"
			}}
			x := OpenXAccounts(t.Context(), db, base, xfixture.Redirect, xfixture.LoadKey, api)
			c := channel.Connection{ID: "test", Provider: "x", Account: "11", Scope: "app", OwnerID: models.DefaultOrgID, Config: `{"Intake":true}`}
			g := persistence.XGrant{C: c, App: []byte("app"), Token: []byte("fixture"), AppCap: 100, Cap: 10, Estimate: 1}
			require.NoError(t, db.XCommit(ctx, project.ID, g, false, false))
			g, err := db.XLoad(ctx, c.ID)
			require.NoError(t, err)
			r := &xRuntime{XAccounts: x, c: g.C, ended: make(chan error, 1)}
			streamCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			s := &xStream{members: map[string]*xRuntime{c.Account: r}, cancel: cancel}
			x.streams[c.Scope] = s
			x.listen(streamCtx, s, g, "app-bearer")
			err = <-r.ended
			status, e := x.List(ctx, project.ID)
			require.NoError(t, e)
			require.Len(t, status, 1)
			require.False(t, status[0].Streaming)
			require.NotEmpty(t, status[0].Problem)
			if code == 401 || code == 403 {
				require.ErrorIs(t, err, errXStreamDenied)
				require.ErrorIs(t, err, channel.ErrTerminal)
			} else {
				var retry channel.RetryAfter
				require.ErrorAs(t, err, &retry)
				require.Positive(t, retry.Delay)
				require.Greater(t, status[0].RateLimits[xStreamEndpoint], time.Now().Unix())
				require.Zero(t, status[0].Paused)
				require.NoError(t, db.XReserve(ctx, g, 1))
			}
		})
	}
}

func TestXStreamHundredReceivers(t *testing.T) {
	env := teststores.New(t)
	ctx, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	db := env.ChannelConnections.(persistence.XStore)
	manager := channel.NewManager(8, db)
	defer manager.Shutdown(ctx)
	router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	router.ConfigureConnections(db, manager, db.Authorize)
	base.SetRuntime(nil, nil, nil, nil, nil, nil, nil, router)
	api := &xfixture.API{Streams: make(chan *io.PipeWriter, 2)}
	x := OpenXAccounts(t.Context(), db, base, xfixture.Redirect, xfixture.LoadKey, api)
	app := x.seal(appLabel(channel.Connection{OwnerID: models.DefaultOrgID, Scope: "app"}), xApp{Bearer: "app-bearer"})
	var wg sync.WaitGroup
	for n := range 100 {
		id := fmt.Sprint(n + 1)
		c := channel.Connection{ID: "receiver-" + id, Provider: "x", Scope: "app", OwnerID: models.DefaultOrgID, Account: id, Config: `{"Intake":true,"AutomationConsent":true,"Scopes":["tweet.read"]}`}
		token := xToken{Access: "access-" + id, Refresh: "refresh-" + id, Scope: "tweet.read", Until: time.Now().Unix() + 3600}
		g := persistence.XGrant{C: c, App: app, AppCap: 500, Cap: 5, Estimate: 1, Token: x.seal(grantLabel(c), token)}
		require.NoError(t, db.XCommit(ctx, project.ID, g, false, false))
		g, err := db.XLoad(ctx, c.ID)
		require.NoError(t, err)
		rt, err := x.open(ctx, g.C)
		require.NoError(t, err)
		defer rt.Close()
		wg.Go(func() {
			if err := rt.(*xRuntime).joinStream(ctx, g, token, false); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	require.Eventually(t, func() bool {
		x.mu.Lock()
		defer x.mu.Unlock()
		s := x.streams["app"]
		return s != nil && s.connected && len(s.members) == 100
	}, 3*time.Second, 10*time.Millisecond)
	require.Len(t, api.Streams, 1)
}

func TestXStreamInboxBurstRestart(t *testing.T) {
	env := teststores.New(t)
	ctx, base, _, auth, project, _ := setupXServiceTestWithStores(t, env)
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	db := env.ChannelConnections.(persistence.XStore)
	require.NoError(t, auth.Create(ctx, &models.XAuthorizedUser{ProjectID: project.ID, XUserID: "77", Username: "jimbob", ApplicationUserID: models.BootstrapUserID}))
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "X", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	api := &xfixture.API{Streams: make(chan *io.PipeWriter, 2)}
	var recoveryPolls atomic.Int32
	api.Hook = func(req *http.Request) (int, string) {
		if req.URL.Path != "/2/users/11/mentions" {
			return 0, ""
		}
		if req.URL.Query().Get("since_id") == "182" {
			if recoveryPolls.Add(1) == 2 {
				return 503, "{}"
			}
			return 200, fmt.Sprintf(`{"data":[{"id":"183","author_id":"77","conversation_id":"99","text":"missed before restart","created_at":%q}]}`, time.Now().UTC().Format(time.RFC3339))
		}
		if req.URL.Query().Get("since_id") != "180" {
			return 200, `{"data":[]}`
		}
		recoveryPolls.Add(1)
		return 200, fmt.Sprintf(`{"data":[{"id":"181","author_id":"77","conversation_id":"99","text":"during downtime","created_at":%q}]}`, time.Now().UTC().Add(-30*time.Minute).Format(time.RFC3339))
	}
	delivered := make(chan string, 1)
	start := func() (*XAccounts, *channel.Manager) {
		manager := channel.NewManager(2, db)
		router := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
		router.ConfigureConnections(db, manager, db.Authorize)
		router.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
		base.SetRuntime(nil, nil, nil, func(_ context.Context, req ChannelChatRunRequest) { delivered <- req.Message }, nil, nil, nil, router)
		return OpenXAccounts(t.Context(), db, base, xfixture.Redirect, xfixture.LoadKey, api), manager
	}
	x, manager := start()
	c := channel.Connection{ID: "receiver", Provider: "x", Scope: "app", OwnerID: models.DefaultOrgID, Account: "11", DisplayName: "user11", Config: `{"Intake":true,"AutomationConsent":true,"Scopes":["tweet.read"]}`}
	token := xToken{Access: "access-11", Refresh: "refresh-11", Scope: "tweet.read", Until: time.Now().Unix() + 3600}
	require.NoError(t, db.XCommit(ctx, project.ID, persistence.XGrant{C: c, App: x.seal(appLabel(c), xApp{Bearer: "app-bearer"}), Token: x.seal(grantLabel(c), token), AppCap: 500, Cap: 300, Estimate: 1}, false, false))
	g, err := db.XLoad(ctx, c.ID)
	require.NoError(t, err)
	change := channel.Changes{Provider: "x"}
	snap, err := db.Permissions(ctx, project.ID, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snap[0].Version
	for _, field := range []string{"inbound.account", "inbound.sender"} {
		change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: field, Op: "mode", Mode: "all"})
	}
	_, err = db.Permissions(ctx, project.ID, []channel.Changes{change}, true)
	require.NoError(t, err)
	_, err = x.Manage(ctx, project.ID, XManage{Connection: c.ID, Revision: g.C.Revision, Operation: "verify", Handle: "@jimbob", Field: "inbound.sender"})
	require.NoError(t, err)
	// Start only the HTTP reader. No consumer can free a buffer slot.
	require.NoError(t, db.Acquire(ctx, g.C, "first"))
	rt, err := x.open(ctx, g.C)
	require.NoError(t, err)
	r := rt.(*xRuntime)
	r.lease = "first"
	defer r.Close()
	require.NoError(t, r.joinStream(ctx, g, token, false))
	var w *io.PipeWriter
	select {
	case w = <-api.Streams:
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not open")
	}
	longStream := strings.Repeat("Review the release notes. ", 15) + "Draft only. Do not send."
	write := func(id, author int) {
		note := ""
		if id == 100 || id == 101 {
			note = fmt.Sprintf(`,"note_tweet":{"text":%q}`, longStream)
		}
		_, err := fmt.Fprintf(w, `{"data":{"created_at":%q,"event_type":"post.mention.create","filter":{"user_id":"11"},"tag":"ov-receiver","payload":{"id":"%d","author_id":"%d","conversation_id":"99","text":"private mention %d"%s}}}`+"\n", time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), id, author, id, note)
		require.NoError(t, err)
	}
	write(99, 88) // no Run as binding
	for id := 100; id < 180; id++ {
		write(id, 77)
	}
	write(100, 77)
	require.NoError(t, w.Close())
	select {
	case <-r.ended:
	case <-time.After(3 * time.Second):
		t.Fatal("stream reader did not finish")
	}
	require.Len(t, r.inboxReady, 1)
	first, err := db.XNextMention(ctx, c.ID, "first")
	require.NoError(t, err)
	require.Equal(t, "99", first.ID)
	require.NotContains(t, string(first.Sealed), "private mention")
	// Simulate a command queued before a long outage.
	require.NoError(t, r.stageMention(ctx, xActivity{Created: time.Now().Add(-6 * time.Minute), Payload: XTweet{ID: "180", AuthorID: "77", ConversationID: "99", Text: "delayed command"}}))
	cursor, _, err := db.Checkpoint(ctx, c.ID)
	require.NoError(t, err)
	require.Empty(t, cursor)
	require.NoError(t, db.Release(ctx, c.ID, "first"))
	require.NoError(t, manager.Shutdown(ctx))
	// Reauthorize the same account while its encrypted inbox is still pending.
	g, err = db.XLoad(ctx, c.ID)
	require.NoError(t, err)
	token.Refresh = "replacement-11"
	g.Token = x.seal(grantLabel(c), token)
	require.NoError(t, db.XCommit(ctx, project.ID, g, false, false))
	// A fresh runtime has no wakeups or frames from the first stream.
	restarted, next := start()
	defer next.Shutdown(ctx)
	require.NoError(t, restarted.router.ReloadConnections(ctx))
	require.Eventually(t, func() bool { cursor, _, err := db.Checkpoint(ctx, c.ID); return err == nil && cursor == "180" }, 30*time.Second, 20*time.Millisecond)
	select {
	case message := <-delivered:
		require.Equal(t, longStream, message)
	case <-time.After(3 * time.Second):
		t.Fatal("missing first agent turn after restart")
	}
	// Wait for reconnect and its catch-up to finish before simulating another outage.
	require.Eventually(t, func() bool {
		_, page, err := db.Checkpoint(ctx, c.ID)
		return err == nil && !strings.HasPrefix(page, xPollPrefix)
	}, 3*time.Second, 10*time.Millisecond)
	restarted.mu.Lock()
	current := restarted.streams[c.Scope].members[c.Account]
	restarted.mu.Unlock()
	require.Eventually(t, func() bool { v, e := db.XNextMention(ctx, c.ID, current.lease); return e == nil && v.Seq == 0 }, 3*time.Second, 10*time.Millisecond)
	cursor, _, err = db.Checkpoint(ctx, c.ID)
	require.NoError(t, err)
	require.Equal(t, "180", cursor)
	tasks, err := env.Tasks.ListByProject(ctx, project.ID, string(models.CategoryChat))
	require.NoError(t, err)
	require.Len(t, tasks, 1)
	queued, err := env.ThreadInputs.ListPendingForChat(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, queued, 80)
	require.Equal(t, longStream, queued[0].Content)
	require.Equal(t, "private mention 102", queued[1].Content)
	for i, input := range queued {
		require.Equal(t, fmt.Sprint(101+i), input.XReplyToTweetID)
	}
	// Restart with a saved checkpoint and no other account keeping a stream open.
	select {
	case <-api.Streams:
	case <-time.After(3 * time.Second):
		t.Fatal("missing stream before restart")
	}
	require.NoError(t, next.Shutdown(ctx))
	cold, last := start()
	defer last.Shutdown(ctx)
	require.NoError(t, cold.router.ReloadConnections(ctx))
	select {
	case w = <-api.Streams:
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not reopen")
	}
	require.Eventually(t, func() bool {
		id, _, err := db.Checkpoint(ctx, c.ID)
		return err == nil && id == "181"
	}, 3*time.Second, 10*time.Millisecond)
	write(181, 77) // replay the recovered mention, then fence it with a live one
	write(182, 77)
	require.Eventually(t, func() bool {
		id, _, err := db.Checkpoint(ctx, c.ID)
		return err == nil && id == "182"
	}, 3*time.Second, 10*time.Millisecond)
	queued, err = env.ThreadInputs.ListPendingForChat(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, queued, 82)
	require.Equal(t, "during downtime", queued[80].Content)
	require.Equal(t, "182", queued[81].XReplyToTweetID)
	require.EqualValues(t, 1, recoveryPolls.Load())
	require.NoError(t, last.Shutdown(ctx))

	// A failed first page has no pagination token. A live handoff during
	// backoff must not erase the earlier recovery position on restart.
	interrupted, pending := start()
	defer pending.Shutdown(ctx)
	require.NoError(t, interrupted.router.ReloadConnections(ctx))
	select {
	case w = <-api.Streams:
	case <-time.After(3 * time.Second):
		t.Fatal("stream did not reopen for failed catch-up")
	}
	require.Eventually(t, func() bool { return recoveryPolls.Load() == 2 }, 3*time.Second, 10*time.Millisecond)
	write(184, 77)
	require.Eventually(t, func() bool {
		id, _, err := db.Checkpoint(ctx, c.ID)
		return err == nil && id == "184"
	}, 3*time.Second, 10*time.Millisecond)
	require.NoError(t, pending.Shutdown(ctx))
	require.EqualValues(t, 2, recoveryPolls.Load())
	resumed, final := start()
	defer final.Shutdown(ctx)
	require.NoError(t, resumed.router.ReloadConnections(ctx))
	require.Eventually(t, func() bool {
		id, page, err := db.Checkpoint(ctx, c.ID)
		return err == nil && id == "184" && page == "" && recoveryPolls.Load() == 3
	}, 3*time.Second, 10*time.Millisecond)
	queued, err = env.ThreadInputs.ListPendingForChat(ctx, project.ID)
	require.NoError(t, err)
	require.Len(t, queued, 84)
	require.Equal(t, "184", queued[82].XReplyToTweetID)
	require.Equal(t, "183", queued[83].XReplyToTweetID)
}

func setupXPoll(t *testing.T) (context.Context, *xRuntime, *xfixture.API, persistence.XGrant) {
	t.Helper()
	env := teststores.New(t)
	_, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
	return setupXReceiver(t, env, base, project.ID, models.BootstrapUserID)
}

func setupXReceiver(t *testing.T, env *teststores.Env, base *XService, project, member string) (context.Context, *xRuntime, *xfixture.API, persistence.XGrant) {
	t.Helper()
	ctx, x, api, g, _ := setupXGrant(t, env, base, project, time.Hour)
	db := x.db
	o, err := db.Inbound(ctx, g.C.ID, "99", g.C.Account)
	require.NoError(t, err)
	g.C.Config = `{"Intake":true,"AutomationConsent":true,"Scopes":["tweet.read"]}`
	require.NoError(t, db.XCommit(ctx, o.Project, g, false, false))
	g, err = db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.NoError(t, base.authRepo.Create(ctx, &models.XAuthorizedUser{ProjectID: project, XUserID: "77", Username: "sam_x", ApplicationUserID: member}))
	origin, err := db.Resolve(ctx, project, "x", g.C.ID)
	require.NoError(t, err)
	require.NoError(t, db.RecordMember(ctx, origin, "inbound.sender", channel.Member{ID: "77", RunAs: member}, false))
	change := channel.Changes{Provider: "x"}
	snap, err := db.Permissions(ctx, o.Project, []channel.Changes{change}, false)
	require.NoError(t, err)
	change.Version = snap[0].Version
	for _, field := range []string{"inbound.account", "inbound.sender"} {
		change.Edits = append(change.Edits, channel.Edit{IDs: []string{""}, Field: field, Op: "mode", Mode: "all"})
	}
	_, err = db.Permissions(ctx, o.Project, []channel.Changes{change}, true)
	require.NoError(t, err)
	require.NoError(t, db.Acquire(ctx, g.C, "poll"))
	return ctx, &xRuntime{XAccounts: x, c: g.C}, api, g
}

func TestXStreamInboxBeforeReconnectBudget(t *testing.T) {
	ctx, r, api, g := setupXPoll(t)
	o, err := r.db.Inbound(ctx, g.C.ID, "99", g.C.Account)
	require.NoError(t, err)
	require.NoError(t, r.base.llmConfigRepo.Create(ctx, &models.LLMConfig{Name: "X", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	delivered := make(chan string, 1)
	r.base.channelChatRunner = func(_ context.Context, req ChannelChatRunRequest) { delivered <- req.Message }
	require.NoError(t, r.db.XRotateApp(ctx, o.Project, g, r.seal(appLabel(g.C), xApp{Bearer: "app-bearer"})))
	r.lease = "poll"
	require.NoError(t, r.db.XAdvanceCheckpoint(ctx, g.C, r.lease, "100"))
	require.NoError(t, r.stageMention(ctx, xActivity{Payload: XTweet{ID: "102", AuthorID: "77", ConversationID: "99", Text: "saved command"}}))
	require.NoError(t, r.db.Release(ctx, g.C.ID, r.lease))
	g, err = r.db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.NoError(t, r.db.XReserve(ctx, g, g.Cap-g.Used-g.Estimate))
	api.Hook = func(req *http.Request) (int, string) {
		t.Errorf("spent the last reservation on %s", req.URL.Path)
		return 400, "{}"
	}
	require.NoError(t, r.router.ReloadConnections(ctx))
	select {
	case text := <-delivered:
		require.Equal(t, "saved command", text)
	case <-time.After(3 * time.Second):
		t.Fatal("queued stream command did not reach chat")
	}
	id, saved, err := r.db.Checkpoint(ctx, g.C.ID)
	require.NoError(t, err)
	require.Equal(t, "102", id)
	var recovery xPollState
	require.NoError(t, json.Unmarshal([]byte(strings.TrimPrefix(saved, xPollPrefix)), &recovery))
	require.Equal(t, "100", recovery.Since, "a missed mention before the queued one must remain reachable")
}

func TestXFallbackResumesAfterSuccessfulCatchUp(t *testing.T) {
	ctx, r, api, g := setupXPoll(t)
	o, err := r.db.Inbound(ctx, g.C.ID, "99", g.C.Account)
	require.NoError(t, err)
	require.NoError(t, r.db.Release(ctx, g.C.ID, "poll"))
	require.NoError(t, r.db.XRotateApp(ctx, o.Project, g, r.seal(appLabel(g.C), xApp{Bearer: "app-bearer"})))
	api.Streams = make(chan *io.PipeWriter, 1)
	var polls atomic.Int32
	api.Hook = func(req *http.Request) (int, string) {
		switch req.URL.Path {
		case "/2/activity/subscriptions":
			return 200, `{"data":[{"subscription_id":"11","event_type":"post.mention.create","filter":{"user_id":"11"},"tag":"ov-idle"}]}`
		case "/2/users/11/mentions":
			if polls.Add(1) == 1 {
				return 400, "{}"
			}
			return 200, `{"data":[]}`
		}
		return 0, ""
	}
	closeStream := func() {
		t.Helper()
		select {
		case w := <-api.Streams:
			require.NoError(t, w.Close())
		case <-time.After(4 * time.Second):
			t.Fatal("stream did not open")
		}
	}
	require.NoError(t, r.router.ReloadConnections(ctx))
	closeStream() // The first fallback poll is rejected.
	require.Eventually(t, func() bool { return polls.Load() == 2 }, 4*time.Second, 10*time.Millisecond)
	closeStream() // The replacement stream's catch-up succeeded. Poll again on loss.
	require.Eventually(t, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return r.fallbacks[g.C.ID].healthy && polls.Load() == 3
	}, 3*time.Second, 10*time.Millisecond)
}

func TestXPollPagination(t *testing.T) {
	for _, mode := range []string{"complete", "resume", "expired", "repeated"} {
		t.Run(mode, func(t *testing.T) {
			ctx, r, api, g := setupXPoll(t)
			db := r.db
			origin, err := db.Inbound(ctx, g.C.ID, "99", g.C.Account)
			require.NoError(t, err)
			require.NoError(t, r.base.llmConfigRepo.Create(ctx, &models.LLMConfig{Name: "X", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
			r.base.channelChatRunner = func(context.Context, ChannelChatRunRequest) {}
			require.NoError(t, db.XAdvanceCheckpoint(ctx, g.C, "poll", "100"))
			var requests []string
			api.Hook = func(req *http.Request) (int, string) {
				q := req.URL.Query()
				require.Equal(t, "100", q.Get("since_id"))
				token := q.Get("pagination_token")
				requests = append(requests, token)
				require.LessOrEqual(t, len(requests), 20)
				page := 1
				if token != "" {
					_, err := fmt.Sscanf(token, "page%d", &page)
					require.NoError(t, err)
				}
				if page == 9 && len(requests) == 9 {
					switch mode {
					case "resume", "expired":
						return 503, "{}"
					}
				}
				if mode == "expired" && len(requests) == 10 {
					return 400, "{}"
				}
				next := ""
				if page < 9 {
					next = fmt.Sprintf("page%d", page+1)
				} else if mode == "repeated" {
					next = token
				}
				return 200, fmt.Sprintf(`{"data":[{"id":"%d","author_id":"77","conversation_id":"99","text":"hello","created_at":%q}],"meta":{"next_token":%q}}`, 110-page, time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), next)
			}
			err = r.pollMentions(ctx, "poll")
			if mode == "resume" || mode == "expired" {
				require.Error(t, err)
				require.Len(t, requests, 9)
				queued, e := r.base.threadInputRepo.ListPendingForChat(ctx, origin.Project)
				require.NoError(t, e)
				require.Len(t, queued, 7, "first mention started a chat, seven queued before retry")
				current, e := db.XLoad(ctx, g.C.ID)
				require.NoError(t, e)
				require.Equal(t, g.Used+17*g.Estimate, current.Used, "nine reads and eight processed mentions")
				require.NoError(t, db.Release(ctx, g.C.ID, "poll"))
				require.NoError(t, db.Acquire(ctx, g.C, "restart"))
				if mode == "resume" {
					require.NoError(t, db.XAdvanceCheckpoint(ctx, g.C, "restart", "115"))
				}
				restarted := &xRuntime{XAccounts: r.XAccounts, c: g.C}
				err = restarted.pollMentions(ctx, "restart")
			}
			require.NoError(t, err)
			id, page, err := db.Checkpoint(ctx, g.C.ID)
			require.NoError(t, err)
			require.Empty(t, page)
			queued, err := r.base.threadInputRepo.ListPendingForChat(ctx, origin.Project)
			require.NoError(t, err)
			require.Len(t, queued, 8, "nine distinct mentions, including the first chat turn")
			if mode == "resume" {
				require.Equal(t, "115", id)
			} else {
				require.Equal(t, "109", id)
			}
			switch mode {
			case "complete":
				require.Len(t, requests, 9)
			case "resume":
				require.Equal(t, []string{"page9"}, requests[9:])
			case "expired":
				require.Equal(t, []string{"page9", ""}, requests[9:11])
			case "repeated":
				require.Len(t, requests, 9)
				api.Hook = func(req *http.Request) (int, string) {
					q := req.URL.Query()
					require.Equal(t, "109", q.Get("since_id"))
					require.Empty(t, q.Get("pagination_token"))
					return 200, `{"data":[{"id":"110","author_id":"77","conversation_id":"99","text":"new command","created_at":"2025-01-01T00:00:00Z"}]}`
				}
				require.NoError(t, r.pollMentions(ctx, "poll"))
				queued, err = r.base.threadInputRepo.ListPendingForChat(ctx, origin.Project)
				require.NoError(t, err)
				require.Len(t, queued, 9)
			}
		})
	}
}

func TestXPollPartialErrors(t *testing.T) {
	ctx, r, api, g := setupXPoll(t)
	origin, err := r.db.Inbound(ctx, g.C.ID, "99", g.C.Account)
	require.NoError(t, err)
	require.NoError(t, r.base.llmConfigRepo.Create(ctx, &models.LLMConfig{Name: "X", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	r.base.channelChatRunner = func(context.Context, ChannelChatRunRequest) {}
	require.NoError(t, r.db.XAdvanceCheckpoint(ctx, g.C, "poll", "100"))
	var requests []string
	mention := func(id string) string {
		return fmt.Sprintf(`{"id":%q,"author_id":"77","conversation_id":"99","text":"hello","created_at":%q}`, id, time.Now().UTC().Format(time.RFC3339))
	}
	api.Hook = func(req *http.Request) (int, string) {
		q := req.URL.Query()
		require.Equal(t, "100", q.Get("since_id"))
		token := q.Get("pagination_token")
		requests = append(requests, token)
		switch token {
		case "":
			return 200, `{"data":[` + mention("106") + `],"errors":[{"type":"https://api.x.com/2/problems/resource-not-found","resource_type":"tweet","resource_id":"105"}],"meta":{"next_token":"second"}}`
		case "second":
			if len(requests) == 2 {
				return 200, `{"data":[` + mention("104") + `],"errors":[{"resource_id":"103","status":503}],"meta":{"next_token":"third"}}`
			}
			return 200, `{"data":[` + mention("104") + `,` + mention("103") + `],"meta":{"next_token":"third"}}`
		default:
			return 200, `{"data":[` + mention("102") + `],"errors":[{"status":404,"resource_id":"101"}]}`
		}
	}
	require.ErrorIs(t, r.pollMentions(ctx, "poll"), channel.ErrUnavailable)
	require.Equal(t, []string{"", "second", "third"}, requests)
	queued, err := r.base.threadInputRepo.ListPendingForChat(ctx, origin.Project)
	require.NoError(t, err)
	require.Len(t, queued, 2, "three valid mentions including the first chat turn")
	require.NoError(t, r.pollMentions(ctx, "poll"))
	require.Equal(t, []string{"second", "third"}, requests[3:])
	queued, err = r.base.threadInputRepo.ListPendingForChat(ctx, origin.Project)
	require.NoError(t, err)
	require.Len(t, queued, 3, "only the recovered mention should add a command")
	current, err := r.db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.Equal(t, g.Used+9*g.Estimate, current.Used, "five reads and four distinct mentions")
	id, page, err := r.db.Checkpoint(ctx, g.C.ID)
	require.NoError(t, err)
	require.Equal(t, "106", id)
	require.Empty(t, page)
}

func TestXRecoveryAfterInterruptedPagination(t *testing.T) {
	ctx, r, api, g := setupXPoll(t)
	origin, err := r.db.Inbound(ctx, g.C.ID, "99", g.C.Account)
	require.NoError(t, err)
	require.NoError(t, r.base.llmConfigRepo.Create(ctx, &models.LLMConfig{Name: "X", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	r.base.channelChatRunner = func(context.Context, ChannelChatRunRequest) {}
	require.NoError(t, r.db.XAdvanceCheckpoint(ctx, g.C, "poll", "100"))
	var requests []string
	api.Hook = func(req *http.Request) (int, string) {
		q := req.URL.Query()
		requests = append(requests, q.Get("since_id")+"/"+q.Get("pagination_token"))
		id, next := "109", "older"
		switch len(requests) {
		case 1:
		case 2, 4:
			return 503, "{}"
		case 3:
			id, next = "101", ""
		case 5:
			id, next = "110", ""
		default:
			t.Fatal("unexpected poll")
		}
		return 200, fmt.Sprintf(`{"data":[{"id":%q,"author_id":"77","conversation_id":"99","text":"hello","created_at":%q}],"meta":{"next_token":%q}}`, id, time.Now().UTC().Format(time.RFC3339), next)
	}
	require.Error(t, r.pollMentions(ctx, "poll"))
	// A live frame advanced the checkpoint beyond the mention missed during the outage.
	require.NoError(t, r.db.XAdvanceCheckpoint(ctx, g.C, "poll", "115"))
	cursor := "115"
	require.Error(t, r.pollMentionsFrom(ctx, "poll", &cursor))
	require.NoError(t, r.pollMentionsFrom(ctx, "poll", &cursor))
	require.Equal(t, []string{"100/", "100/older", "100/older", "109/", "109/"}, requests)
	id, page, err := r.db.Checkpoint(ctx, g.C.ID)
	require.NoError(t, err)
	require.Equal(t, "115", id)
	require.Empty(t, page)
	queued, err := r.base.threadInputRepo.ListPendingForChat(ctx, origin.Project)
	require.NoError(t, err)
	require.Len(t, queued, 2, "three mentions including the first chat turn")
}

func TestXPollInitialConnectionBoundary(t *testing.T) {
	ctx, r, api, g := setupXPoll(t)
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	r.opts.ConnectedAt = start
	calls := 0
	api.Hook = func(req *http.Request) (int, string) {
		calls++
		require.Equal(t, start.Format(time.RFC3339), req.URL.Query().Get("start_time"))
		if calls == 1 {
			return 200, `{"data":[]}`
		}
		return 200, fmt.Sprintf(`{"data":[{"id":"105","author_id":"88","text":"delayed","created_at":%q}]}`, start.Add(time.Minute).Format(time.RFC3339))
	}
	require.False(t, r.validMentionTime(start.Add(-time.Second)))
	require.False(t, r.validMentionTime(time.Time{}))
	require.False(t, r.validMentionTime(time.Now().Add(2*time.Minute)))
	require.True(t, r.validMentionTime(start))
	require.NoError(t, r.pollMentions(ctx, "poll"))
	require.NoError(t, r.pollMentions(ctx, "poll"))
	cursor, _, err := r.db.Checkpoint(ctx, g.C.ID)
	require.NoError(t, err)
	require.Equal(t, "105", cursor)
}

func TestXPollTwoPageBudget(t *testing.T) {
	ctx, r, api, g := setupXPoll(t)
	db := r.db
	origin, err := db.Inbound(ctx, g.C.ID, "99", g.C.Account)
	require.NoError(t, err)
	require.NoError(t, r.base.llmConfigRepo.Create(ctx, &models.LLMConfig{Name: "X", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	delivered := make(chan string, 2)
	r.base.channelChatRunner = func(_ context.Context, req ChannelChatRunRequest) { delivered <- req.Message }
	require.NoError(t, db.XAdvanceCheckpoint(ctx, g.C, "poll", "100"))
	require.NoError(t, db.XReserve(ctx, g, g.Cap-2*g.Estimate))
	var requests []string
	api.Hook = func(req *http.Request) (int, string) {
		token := req.URL.Query().Get("pagination_token")
		requests = append(requests, token)
		id, next := "102", "older"
		if token == "older" {
			id, next = "101", ""
		}
		return 200, fmt.Sprintf(`{"data":[{"id":%q,"author_id":"77","conversation_id":"99","text":"command %s","created_at":"2025-01-01T00:00:00Z"}],"meta":{"next_token":%q}}`, id, id, next)
	}
	var retry channel.RetryAfter
	require.ErrorAs(t, r.pollMentions(ctx, "poll"), &retry)
	require.Equal(t, []string{"", "older"}, requests)
	require.Empty(t, delivered)
	require.NoError(t, db.Release(ctx, g.C.ID, "poll"))
	g.Cap += 2 * g.Estimate
	require.NoError(t, db.XCommit(ctx, origin.Project, g, false, false))
	g, err = db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.NoError(t, db.Acquire(ctx, g.C, "restart"))
	restarted := &xRuntime{XAccounts: r.XAccounts, c: g.C}
	require.NoError(t, restarted.pollMentions(ctx, "restart"), requests)
	require.Equal(t, []string{"", "older"}, requests)
	select {
	case text := <-delivered:
		require.Contains(t, text, "command 101")
	case <-time.After(2 * time.Second):
		t.Fatal("missing oldest command")
	}
	queued, err := r.base.threadInputRepo.ListPendingForChat(ctx, origin.Project)
	require.NoError(t, err)
	require.Len(t, queued, 1)
	id, page, err := db.Checkpoint(ctx, g.C.ID)
	require.NoError(t, err)
	require.Equal(t, "102", id)
	require.Empty(t, page)
}

func TestXPollBudgetResumeAfterRejectedMention(t *testing.T) {
	for _, mode := range []string{"poll", "recovery", "continuation"} {
		t.Run(mode, func(t *testing.T) {
			ctx, r, api, g := setupXPoll(t)
			db := r.db
			origin, err := db.Inbound(ctx, g.C.ID, "99", g.C.Account)
			require.NoError(t, err)
			require.NoError(t, r.base.llmConfigRepo.Create(ctx, &models.LLMConfig{Name: "X", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
			delivered := make(chan string, 1)
			r.base.channelChatRunner = func(_ context.Context, req ChannelChatRunRequest) { delivered <- req.Message }
			require.NoError(t, db.XAdvanceCheckpoint(ctx, g.C, "poll", "100"))
			switch mode {
			case "recovery":
				_, err = r.pinRecovery(ctx, "poll")
				require.NoError(t, err)
				require.NoError(t, db.XAdvanceCheckpoint(ctx, g.C, "poll", "115"))
			case "continuation":
				require.NoError(t, r.savePollState(ctx, "poll", &xPollState{Since: "100", Token: "older", Newest: "109"}))
			}
			require.NoError(t, db.XReserve(ctx, g, g.Cap-2*g.Estimate))
			var requests []string
			api.Hook = func(req *http.Request) (int, string) {
				q := req.URL.Query()
				requests = append(requests, q.Get("since_id")+"/"+q.Get("pagination_token"))
				data := `{"id":"102","author_id":"77","conversation_id":"99","text":"run this","created_at":"2025-01-01T00:00:00Z"}`
				if q.Get("since_id") == "100" {
					data += `,{"id":"101","author_id":"88","text":"ignore","created_at":"2025-01-01T00:00:00Z"}`
				}
				return 200, `{"data":[` + data + `]}`
			}
			var retry channel.RetryAfter
			require.ErrorAs(t, r.pollMentions(ctx, "poll"), &retry)
			// Allow just the remaining mention after restarting.
			require.NoError(t, db.Release(ctx, g.C.ID, "poll"))
			g.Cap += g.Estimate
			require.NoError(t, db.XCommit(ctx, origin.Project, g, false, false))
			g, err = db.XLoad(ctx, g.C.ID)
			require.NoError(t, err)
			require.NoError(t, db.Acquire(ctx, g.C, "restart"))
			restarted := &xRuntime{XAccounts: r.XAccounts, c: g.C}
			require.NoError(t, restarted.pollMentions(ctx, "restart"), requests)
			select {
			case text := <-delivered:
				require.Contains(t, text, "run this")
			case <-time.After(2 * time.Second):
				t.Fatal("missing authorized command")
			}
			id, page, err := db.Checkpoint(ctx, g.C.ID)
			require.NoError(t, err)
			require.Empty(t, page)
			if mode == "continuation" {
				require.Equal(t, []string{"100/older"}, requests)
				require.Equal(t, "109", id)
			} else {
				require.Equal(t, []string{"100/"}, requests)
				if mode == "recovery" {
					require.Equal(t, "115", id)
				} else {
					require.Equal(t, "102", id)
				}
			}
		})
	}
}

func TestXPollRejectedMentionCheckpoint(t *testing.T) {
	ctx, r, api, g := setupXPoll(t)
	db := r.db
	var cursors []string
	api.Hook = func(req *http.Request) (int, string) {
		require.Equal(t, "/2/users/11/mentions", req.URL.Path)
		cursor := req.URL.Query().Get("since_id")
		cursors = append(cursors, cursor)
		if cursor == "105" {
			return 200, `{"data":[]}`
		}
		return 200, fmt.Sprintf(`{"data":[{"id":"105","author_id":"88","text":"unauthorized","created_at":%q}]}`, time.Now().UTC().Format(time.RFC3339))
	}
	require.ErrorIs(t, r.pollMentions(ctx, "stale"), channel.ErrConflict)
	require.NoError(t, r.pollMentions(ctx, "poll"))
	before, err := db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.NoError(t, r.pollMentions(ctx, "poll"))
	require.Equal(t, []string{"", "105"}, cursors)
	after, err := db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.Equal(t, before.Used+g.Estimate, after.Used, "only the next API read is charged")
}

func TestXGapRecoveryStops(t *testing.T) {
	for _, err := range []error{nil, channel.ErrTerminal} {
		g := xGapRecovery{cursor: "103", active: true}
		g.schedule(channel.RetryAfter{Delay: 6 * time.Minute})
		require.NotNil(t, g.retry)
		require.True(t, g.active)
		require.Equal(t, "103", g.cursor)
		g.schedule(err)
		require.Zero(t, g)
	}
}

func TestXVideoFinalStatus(t *testing.T) {
	ctx, x, api, g, token := setupXRefresh(t, time.Hour)
	r := &xRuntime{XAccounts: x, c: g.C}
	video := channel.Action{Media: []string{"AAAAGGZ0eXBtcDQyAAAAAG1wNDJpc29t"}}
	for _, success := range []bool{true, false} {
		checks := 0
		api.Hook = func(req *http.Request) (int, string) {
			switch req.URL.Path {
			case "/2/media/upload/81/finalize":
			case "/2/media/upload":
				checks++
				if success && checks == 12 {
					return 200, `{"data":{"processing_info":{"state":"succeeded"}}}`
				}
			default:
				return 0, ""
			}
			// Offset the client's extra second so the fixture doesn't sleep.
			return 200, `{"data":{"processing_info":{"state":"in_progress","check_after_secs":-1}}}`
		}
		id, err := r.upload(ctx, g, token, video, nil)
		require.Equal(t, 12, checks)
		if success {
			require.NoError(t, err)
			require.Equal(t, "81", id)
		} else {
			require.ErrorIs(t, err, channel.ErrUnavailable)
			require.Empty(t, id)
		}
	}
}

func TestXCombinedLimitAndAccountSave(t *testing.T) {
	env := teststores.New(t)
	_, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
	ctx, x, api, g, _ := setupXGrant(t, env, base, project.ID, time.Hour)
	o, err := x.db.Inbound(ctx, g.C.ID, "", g.C.Account)
	require.NoError(t, err)
	in := XConnect{Client: g.C.Scope, Connection: g.C.ID, Revision: g.C.Revision, AppRevision: xAppRevision(g), AppCap: 900, Cap: 850, Estimate: 800}
	enabled := false
	in.Settings = &persistence.XSettings{Enabled: &enabled,
		AddAuthors:  []persistence.XAuthor{{XUserID: "77", ApplicationUserID: models.BootstrapUserID}},
		Assignments: []persistence.XAssignmentEdit{{Project: o.Project, Active: true, Default: true, Revision: 1}}}
	begin := func() string {
		t.Helper()
		link, err := x.Begin(ctx, o.Project, "browser", in)
		require.NoError(t, err)
		u, err := url.Parse(link)
		require.NoError(t, err)
		api.Bind(g.C.Account, u.Query().Get("code_challenge"))
		return u.Query().Get("state")
	}
	check := func(limit, account, revision int64) {
		t.Helper()
		saved, err := x.db.XLoad(ctx, g.C.ID)
		require.NoError(t, err)
		require.Equal(t, limit, saved.AppCap)
		require.Equal(t, account, saved.Cap)
		require.Equal(t, revision, saved.C.Revision)
		a, err := x.db.Assignment(ctx, o.Project, g.C.ID)
		require.NoError(t, err)
		require.Equal(t, revision == g.C.Revision, saved.C.Enabled)
		require.Equal(t, revision != g.C.Revision, a.Default)
		authors, err := env.XAuth.ListByProject(ctx, o.Project)
		require.NoError(t, err)
		if revision == g.C.Revision {
			require.Empty(t, authors)
		} else {
			require.Len(t, authors, 1)
			require.Equal(t, "77", authors[0].XUserID)
		}
	}
	// The new estimate exceeds the old shared limit, but fits both proposed limits.
	invalid := in
	invalid.AppCap = in.Estimate - 1
	_, err = x.Begin(ctx, o.Project, "browser", invalid)
	require.ErrorIs(t, err, channel.ErrInvalidPolicy)
	state := begin()
	_, err = x.Callback(ctx, "browser", "127.0.0.1:9111", state, "")
	require.Error(t, err)
	check(g.AppCap, g.Cap, g.C.Revision)
	state = begin()
	require.NoError(t, x.db.XSetAppCap(ctx, o.Project, g, 700))
	_, err = x.Callback(ctx, "browser", "127.0.0.1:9111", state, g.C.Account)
	require.ErrorIs(t, err, channel.ErrConflict)
	check(700, g.Cap, g.C.Revision)
	g.AppCap = 700
	in.AppRevision = xAppRevision(g)
	state = begin()
	_, err = x.Callback(ctx, "browser", "127.0.0.1:9111", state, g.C.Account)
	require.NoError(t, err)
	check(in.AppCap, in.Cap, g.C.Revision+1)
	saved, err := x.db.XLoad(ctx, g.C.ID)
	require.NoError(t, err)
	require.Equal(t, in.Estimate, saved.Estimate)
	require.Equal(t, g.Used+g.Estimate, saved.Used, "verification uses the active estimate")

	// A proposed increase cannot fund verification when the active budget is exhausted.
	probe := saved
	probe.C.Revision = 0 // OAuth verification also runs on disabled accounts.
	require.NoError(t, x.db.XReserve(ctx, probe, saved.Cap-saved.Used))
	in.Settings = nil
	in.Revision, in.AppRevision = saved.C.Revision, xAppRevision(saved)
	in.Cap, in.AppCap, in.Estimate = 1000, 1200, 1
	state = begin()
	_, err = x.Callback(ctx, "browser", "127.0.0.1:9111", state, g.C.Account)
	require.ErrorIs(t, err, channel.ErrUnavailable)
	check(saved.AppCap, saved.Cap, saved.C.Revision)
}

func TestXOverlappingAppSetup(t *testing.T) {
	ctx, x, api, existing, _ := setupXRefresh(t, time.Hour)
	o, err := x.db.Inbound(ctx, existing.C.ID, "", existing.C.Account)
	require.NoError(t, err)
	begin := func(code, secret, bearer string) func() (string, error) {
		t.Helper()
		link, err := x.Begin(ctx, o.Project, "browser", XConnect{Client: "new-app", Secret: secret, AppBearer: bearer, AppCap: 500, Cap: 100, Estimate: 1})
		require.NoError(t, err)
		u, err := url.Parse(link)
		require.NoError(t, err)
		api.Bind(code, u.Query().Get("code_challenge"))
		return func() (string, error) {
			return x.Callback(ctx, "browser", "127.0.0.1:9111", u.Query().Get("state"), code)
		}
	}
	first := begin("21", "secret", "bearer")
	second := begin("22", "secret", "bearer")
	wrongSecret := begin("23", "other", "bearer")
	wrongBearer := begin("24", "secret", "other")
	stale := begin("25", "secret", "replacement")
	// Finish another callback between the app lookup and the first commit.
	overlap := begin("26", "secret", "bearer")
	var id string
	x.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		resp, err := api.RoundTrip(req)
		if req.URL.Path == "/2/users/me" && req.Header.Get("Authorization") == "Bearer access-26" {
			var firstErr error
			id, firstErr = first()
			require.NoError(t, firstErr)
		}
		return resp, err
	})
	id3, err := overlap()
	require.NoError(t, err)
	require.NotEmpty(t, id)
	third, err := x.db.XLoad(ctx, id3)
	require.NoError(t, err)
	require.Equal(t, "26", third.C.Account)
	id2, err := second()
	require.NoError(t, err)
	a, err := x.db.XLoad(ctx, id)
	require.NoError(t, err)
	b, err := x.db.XLoad(ctx, id2)
	require.NoError(t, err)
	require.Equal(t, "21", a.C.Account)
	require.Equal(t, "22", b.C.Account)
	require.Equal(t, a.App, b.App)
	require.Equal(t, a.App, third.App)
	require.NotEqual(t, a.Token, b.Token)
	_, err = wrongSecret()
	require.ErrorIs(t, err, channel.ErrConflict)
	_, err = wrongBearer()
	require.ErrorIs(t, err, channel.ErrConflict)
	setCap := func(limit int64) {
		t.Helper()
		_, err := x.Manage(ctx, o.Project, XManage{Connection: id, Revision: a.C.Revision, Operation: "set_app_cap", AppRevision: xAppRevision(a), AppCap: limit})
		require.NoError(t, err)
		a.AppCap = limit
	}
	// An administrator can change the cap during consent or either HTTP request.
	for _, tc := range []struct {
		code, path string
		limit      int64
	}{
		{"27", "", 1000},
		{"28", "/2/oauth2/token", 300},
		{"29", "/2/users/me", 200},
	} {
		finish := begin(tc.code, "secret", "bearer")
		if tc.path == "" {
			setCap(tc.limit)
		}
		exchanges, reads := 0, 0
		x.client.Transport = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			resp, err := api.RoundTrip(req)
			switch req.URL.Path {
			case "/2/oauth2/token":
				exchanges++
			case "/2/users/me":
				reads++
			}
			if req.URL.Path == tc.path {
				setCap(tc.limit)
			}
			return resp, err
		})
		connected, err := finish()
		require.NoError(t, err, tc.path)
		require.Equal(t, 1, exchanges)
		require.Equal(t, 1, reads)
		grant, err := x.db.XLoad(ctx, connected)
		require.NoError(t, err)
		require.Equal(t, tc.limit, grant.AppCap)
	}
	x.client.Transport = api
	limited := begin("30", "secret", "bearer")
	setCap(1)
	_, err = limited()
	require.ErrorIs(t, err, channel.ErrUnavailable)
	setCap(500)
	replacement := "replacement"
	_, err = x.rotateApp(ctx, o.Project, a, XManage{AppRevision: xAppRevision(a), AppBearer: &replacement})
	require.NoError(t, err)
	_, err = stale()
	require.ErrorIs(t, err, channel.ErrConflict)
}

func TestXRecoveryHTTPRetryPolicy(t *testing.T) {
	ctx, r, api, _ := setupXPoll(t)
	calls := 0
	api.Hook = func(req *http.Request) (int, string) {
		calls++
		if calls <= 8 {
			return http.StatusServiceUnavailable, "{}"
		}
		return http.StatusBadRequest, "{}"
	}
	g := xGapRecovery{cursor: "103", active: true}
	for i := 1; i <= 8; i++ {
		err := r.pollMentionsFrom(ctx, "poll", &g.cursor)
		require.ErrorIs(t, err, errXTransport)
		g.schedule(err)
		require.NotNil(t, g.retry)
		require.Equal(t, i, g.attempt)
		require.Equal(t, i, calls, "one budgeted request per scheduled attempt")
	}
	err := r.pollMentionsFrom(ctx, "poll", &g.cursor)
	require.ErrorIs(t, err, errXRejected)
	g.schedule(err)
	require.Zero(t, g)
	require.Equal(t, 9, calls)
}

type xDelayedProject struct {
	persistence.XStore
	project string
}

func (x xDelayedProject) XCheck(ctx context.Context, a channel.Action) error {
	if a.Origin.Project == x.project && a.Operation == "ingest" {
		return context.DeadlineExceeded
	}
	return x.XStore.XCheck(ctx, a)
}

func setupSharedXMention(t *testing.T) (context.Context, *xRuntime, persistence.XGrant, channel.Origin, *models.Project) {
	t.Helper()
	ctx, r, _, g := setupXPoll(t)
	db := r.db
	o, err := db.Inbound(ctx, g.C.ID, "99", g.C.Account)
	require.NoError(t, err)
	dest := &models.Project{Name: "B"}
	require.NoError(t, r.base.projectRepo.Create(ctx, dest))
	require.NoError(t, db.Assign(ctx, dest.ID, g.C.ID, true, false, 0))
	require.NoError(t, r.base.authRepo.Create(ctx, &models.XAuthorizedUser{ProjectID: dest.ID, XUserID: "77", Username: "sam_x", ApplicationUserID: models.BootstrapUserID}))
	ob, err := db.Resolve(ctx, dest.ID, "x", g.C.ID)
	require.NoError(t, err)
	require.NoError(t, db.RecordMember(ctx, ob, "inbound.sender", channel.Member{ID: "77", RunAs: models.BootstrapUserID}, false))
	nativePolicy(t, ctx, db, dest.ID, "x", nativeMode("inbound.account", "all"), nativeMode("inbound.sender", "all"))
	return ctx, r, g, o, dest
}

func TestXEditorMentionCreatesAutoPRTask(t *testing.T) {
	env := teststores.New(t)
	owner, base, _, _, project, _ := setupXServiceTestWithStores(t, env)
	editor := discordTestMember(t, env, "x-editor")
	require.NoError(t, env.ProjectAccess.SetMember(owner, models.BootstrapUserID, project.ID, editor, "editor"))
	ctx, r, _, _ := setupXReceiver(t, env, base, project.ID, editor)
	r.lease = "poll"
	base.taskSvc = NewTaskService(env.Tasks, nil, nil)
	base.channelMessageRouter.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	store := r.db.(projectChannels)
	rows, err := store.ProjectChannels(ctx, project.ID, nil, true)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	upstream := "https://github.com/maintainer/original"
	rows[0].Routes = []models.ChannelRule{{Destination: "task", Auto: models.GitCreatePR, Branch: "develop", Defaults: models.WebhookTaskDefaults{Category: models.CategoryBacklog, AutoPRTargetURL: &upstream}}}
	_, err = store.ProjectChannels(ctx, project.ID, rows, true)
	require.NoError(t, err)
	require.NoError(t, r.stageMention(ctx, xActivity{Payload: XTweet{ID: "110", AuthorID: "77", Text: "Fix the bug"}}))
	require.NoError(t, r.processNextMention(ctx))
	created, err := env.Tasks.ListByProject(ctx, project.ID, "")
	require.NoError(t, err)
	require.Len(t, created, 1)
	require.Equal(t, models.GitCreatePR, created[0].GitAutoAction)
	require.Equal(t, "develop", created[0].MergeTargetBranch)
	require.Equal(t, &upstream, created[0].AutoPRTargetURL)
	user, err := env.RunIdentities.TaskUser(ctx, created[0].ID)
	require.NoError(t, err)
	require.Equal(t, editor, user)
}

func TestXSharedMentionTaskRejection(t *testing.T) {
	ctx, r, g, o, dest := setupSharedXMention(t)
	r.lease = "poll"
	r.base.taskSvc = NewTaskService(r.base.taskRepo, nil, nil)
	setTestMessageRule(t, ctx, r.db, o.Project, g.C.ID, "task")
	// An assigned agent disappears after a route was configured in project B.
	store := r.db.(projectChannels)
	rows, err := store.ProjectChannels(ctx, dest.ID, nil, true)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	rows[0].Routes = []models.ChannelRule{{Destination: "task", Agent: "removed-agent", Defaults: models.WebhookTaskDefaults{Category: models.CategoryBacklog}}}
	_, err = store.ProjectChannels(ctx, dest.ID, rows, true)
	require.NoError(t, err)
	deliver := func(id string) {
		require.NoError(t, r.stageMention(ctx, xActivity{Payload: XTweet{ID: id, AuthorID: "77", Text: "message " + id}}))
		require.NoError(t, r.processNextMention(ctx))
		m, err := r.db.XNextMention(ctx, g.C.ID, r.lease)
		require.NoError(t, err)
		require.Zero(t, m.Seq)
	}
	deliver("110")
	setTestMessageRule(t, ctx, r.db, dest.ID, g.C.ID, "task")
	deliver("111")
	first, err := r.base.taskRepo.ListByProject(ctx, o.Project, "")
	require.NoError(t, err)
	require.Len(t, first, 2)
	second, err := r.base.taskRepo.ListByProject(ctx, dest.ID, "")
	require.NoError(t, err)
	require.Len(t, second, 1)
	require.Equal(t, "Handle message 111", second[0].Prompt)
}

func TestXSharedMention(t *testing.T) {
	ctx, r, g, o, dest := setupSharedXMention(t)
	db := r.db
	require.NoError(t, r.base.llmConfigRepo.Create(ctx, &models.LLMConfig{Name: "X", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	r.base.channelChatRunner = func(context.Context, ChannelChatRunRequest) {}
	r.lease = "poll"
	on, err := db.XListening(ctx, g.C.ID)
	require.NoError(t, err)
	require.True(t, on)
	r.db = xDelayedProject{db, dest.ID}
	require.NoError(t, r.stageMention(ctx, xActivity{Payload: XTweet{ID: "100", AuthorID: "77", Text: "hello"}}))
	require.ErrorIs(t, r.processNextMention(ctx), context.DeadlineExceeded)
	pending, err := db.XNextMention(ctx, g.C.ID, "poll")
	require.NoError(t, err)
	require.Equal(t, dest.ID, pending.Project)
	r.db = db
	for _, id := range []string{"100", "100", "101"} {
		if id == "101" {
			nativePolicy(t, ctx, db, dest.ID, "x", nativeMode("inbound.sender", "off"))
		}
		require.NoError(t, r.stageMention(ctx, xActivity{Payload: XTweet{ID: id, AuthorID: "77", Text: "hello"}}))
		require.NoError(t, r.processNextMention(ctx))
		m, err := db.XNextMention(ctx, g.C.ID, "poll")
		require.NoError(t, err)
		require.Zero(t, m.Seq)
	}
	for _, pid := range []string{o.Project, dest.ID} {
		tasks, err := r.base.taskRepo.ListByProject(ctx, pid, "")
		require.NoError(t, err)
		require.Len(t, tasks, 1)
		pending, err := r.base.threadInputRepo.ListPendingForChat(ctx, pid)
		require.NoError(t, err)
		if pid == dest.ID {
			require.Empty(t, pending)
		} else {
			require.Len(t, pending, 1)
		}
	}
}
