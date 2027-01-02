package service

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/stretchr/testify/require"
)

// Exercise the real managed destination lookups and send path against a fake
// transport. The simulated gateway is already running when registration starts.
type queueBotRuntime struct {
	*botRuntime
	ready chan struct{}
}

func (d *queueBotRuntime) Run(ctx context.Context, g channel.Generation) error {
	g.Pulse()
	close(d.ready)
	<-ctx.Done()
	return ctx.Err()
}

func TestChannelQueueDiscordDestinationLookup(t *testing.T) {
	ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	env := teststores.New(t)
	db := env.ChannelConnections
	c := channel.Connection{ID: "bot", Provider: "discord", Scope: "discord", Account: "101", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "fixture"}
	require.NoError(t, db.Save(ctx, c, 0))
	require.NoError(t, db.Assign(ctx, "default", c.ID, true, false, 0))
	nativePolicy(t, ctx, db, "default", c.Provider, nativeMode("actions.send", "allow"), nativeMode("outbound.channel", "all"))
	o, err := db.Resolve(ctx, "default", c.Provider, c.ID)
	require.NoError(t, err)
	o.Principal = models.BootstrapUserID
	var lookups, failAt int
	var rejection int
	var emptyResponse bool
	fixture := &discordFixture{}
	transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && strings.Contains(req.URL.Path, "/channels/") {
			lookups++
			if lookups == failAt {
				if emptyResponse {
					return botLimitedResponse("", ""), nil
				}
				if rejection != 0 {
					return &http.Response{StatusCode: rejection, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"retry_after":300,"global":false}`))}, nil
				}
				return nil, context.DeadlineExceeded
			}
		}
		return fixture.RoundTrip(req)
	})
	discord := discordInstall(t, &DiscordService{httpClient: &http.Client{Transport: transport}}, c.ID, "a")
	m := channel.NewManager(1, db)
	defer m.Shutdown(ctx)
	started := make(chan struct{})
	m.Register(c.Provider, func(_ context.Context, conn channel.Connection) (channel.Runtime, error) {
		return &queueBotRuntime{&botRuntime{botInstallation: discord, c: conn}, started}, nil
	})
	r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
	r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
	r.ConfigureConnections(db, m, db.Authorize)
	require.NoError(t, r.ReloadConnections(ctx))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("simulated bot failed to start")
	}
	for _, tc := range []struct {
		name, target, thread, want string
		failAt                     int
	}{
		{"missing", "99", "", "blocked", 0},
		{"invalid-request", "20", "", "blocked", 1},
		{"unauthorized", "20", "21", "blocked", 1},
		{"forbidden", "20", "21", "blocked", 3},
		{"wrong-guild", "20", "23", "blocked", 0},
		{"channel-timeout", "20", "", "retry", 1},
		{"thread-timeout", "20", "21", "retry", 1},
		{"channel-recheck-timeout", "20", "", "retry", 2},
		{"thread-recheck-timeout", "20", "21", "retry", 3},
		{"channel-throttled", "20", "", "retry", 1},
		{"empty-throttled", "20", "21", "retry", 1},
		{"thread-throttled", "20", "21", "retry", 1},
		{"channel-recheck-throttled", "20", "", "retry", 2},
		{"thread-recheck-throttled", "20", "21", "retry", 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := channel.Action{Origin: o, Operation: "send", Kind: "channel", Target: tc.target, Thread: tc.thread, Body: "fixture"}
			require.NoError(t, db.Queue(ctx, tc.name, a, time.Now()))
			before := len(fixture.posts)
			lookups, failAt = 0, tc.failAt
			emptyResponse = tc.name == "empty-throttled"
			rejection = map[string]int{"invalid-request": http.StatusBadRequest, "unauthorized": http.StatusUnauthorized, "forbidden": http.StatusForbidden}[tc.name]
			if strings.HasSuffix(tc.name, "-throttled") {
				rejection = http.StatusTooManyRequests
			}
			result, err := r.runDelivery(ctx, tc.name)
			require.NoError(t, err)
			require.Len(t, fixture.posts, before)
			state, err := env.Fixtures.ChannelDeliveryState(ctx, tc.name)
			require.NoError(t, err)
			require.Equal(t, tc.want, state)
			require.ErrorIs(t, r.DeliverJob(ctx, tc.name), channel.ErrUnavailable)
			if tc.want == "retry" {
				if rejection == http.StatusTooManyRequests {
					delay := 5 * time.Minute
					if emptyResponse {
						delay = time.Minute
					}
					require.Equal(t, delay, result.RetryAfter)
					require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, tc.name, int(delay/time.Second)-30))
					require.ErrorIs(t, r.DeliverJob(ctx, tc.name), channel.ErrUnavailable)
					require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, tc.name, 31))
				} else {
					require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, tc.name, 120))
				}
				require.NoError(t, r.DeliverJob(ctx, tc.name))
				require.Len(t, fixture.posts, before+1)
				dest := tc.target
				if tc.thread != "" {
					dest = tc.thread
				}
				require.Equal(t, "Bot a/"+dest+"/messages/", fixture.posts[before])
				require.ErrorIs(t, r.DeliverJob(ctx, tc.name), channel.ErrUnavailable)
			}
		})
	}
}

func TestChannelQueueFrozenAdmissionAcrossRestart(t *testing.T) {
	for _, provider := range []string{"slack", "discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			env, ctx, actor, c, msg, r := inboundAccessFixture(t, provider)
			db := env.ChannelConnections
			queue := db.(inboundStore)
			other := &models.Project{Name: "Second"}
			require.NoError(t, env.Projects.Create(ctx, other))
			require.NoError(t, env.ProjectAccess.SetMember(ctx, models.BootstrapUserID, other.ID, actor, "editor"))
			sender := nativeMode("inbound.sender", "all")
			sender.RunAs = actor
			access := func(pid, mode string) {
				t.Helper()
				nativePolicy(t, ctx, db, pid, provider, sender, nativeMode("inbound."+msg.kind, mode))
			}
			if provider != "discord" {
				msg.parent, msg.thread = "41", "41"
			}
			if provider == "telegram" {
				msg.target += ":41"
			}
			submit := func(id string) {
				t.Helper()
				m := msg
				m.id = id
				if id == "independent" {
					switch provider {
					case "slack":
						m.parent, m.thread = "42", "42"
					case "discord":
						m.conversation, m.target = "124", "124"
					case "telegram":
						m.parent, m.thread, m.target = "42", "42", m.conversation+":42"
					}
				}
				if provider == "discord" {
					m.parent = id
				}
				require.True(t, r.receiveInstallation(ctx, m))
			}
			access("default", "off")
			submit("denied")
			access("default", "all")
			submit("single")
			submit("independent")
			require.NoError(t, db.Assign(ctx, other.ID, c.ID, true, false, 0))
			access(other.ID, "all")
			submit("shared")
			submit("later")
			now := time.Now().Add(time.Minute)
			old, _, err := queue.ClaimInbound(ctx, c.ID, msg.lease, now.Unix())
			require.NoError(t, err)
			require.Equal(t, "single", old.ID)
			require.NoError(t, db.Release(ctx, c.ID, msg.lease))
			msg.lease = "restarted"
			require.NoError(t, db.Acquire(ctx, c, msg.lease))
			r = NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
			r.ConfigureConnections(db, nil, db.Authorize)
			r.inboundNow = func() time.Time { return now }
			msg.payload = []byte("changed on replay")
			for _, id := range []string{"denied", "single", "independent", "shared", "later"} {
				submit(id)
			}
			var delivered []string
			resume := func(actorCtx context.Context, e channel.Event, data []byte) bool {
				require.Equal(t, "body", string(data))
				require.Equal(t, actor, e.Origin.Principal)
				if e.ID == "single" && len(delivered) == 0 {
					failInbound(actorCtx, "provider unavailable", false)
					return false
				}
				duplicate, err := r.acceptBot(actorCtx, e, "task", func(persistence.Tx) (string, error) {
					delivered = append(delivered, e.Origin.Project+"/"+e.ID)
					return persistence.NewID(), nil
				})
				require.NoError(t, err)
				require.False(t, duplicate)
				return true
			}
			process := func() bool { return r.processInbound(t.Context(), c.ID, msg.lease, resume) }
			for range 4 {
				require.True(t, process())
			}
			require.False(t, process())
			require.Equal(t, []string{"default/independent", other.ID + "/shared", other.ID + "/later"}, delivered)
			rows, err := r.InboundMessages(ctx, "default")
			require.NoError(t, err)
			require.Len(t, rows, 3)
			require.Equal(t, "provider unavailable", rows[0].Reason)
			require.NoError(t, r.ChangeInbound(ctx, "default", rows[0].ID, rows[0].Version, "retry"))
			require.ErrorIs(t, r.ChangeInbound(ctx, "default", rows[0].ID, rows[0].Version, "dismiss"), channel.ErrConflict)
			for range 3 {
				require.True(t, process())
			}
			require.Equal(t, []string{"default/single", "default/shared", "default/later"}, delivered[3:])
			// Neither permission restoration nor a new assignment revives prior messages.
			submit("revoked")
			access("default", "off")
			access("default", "all")
			for _, active := range []bool{false, true} {
				a, err := db.Assignment(ctx, other.ID, c.ID)
				require.NoError(t, err)
				require.NoError(t, db.Assign(ctx, other.ID, c.ID, active, false, a.Revision))
			}
			for _, pid := range []string{"default", other.ID} {
				rows, err := r.InboundMessages(ctx, pid)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, "failed", rows[0].Status)
				require.False(t, rows[0].Retryable)
				require.ErrorIs(t, r.ChangeInbound(ctx, pid, rows[0].ID, rows[0].Version, "retry"), channel.ErrConflict)
				require.NoError(t, r.ChangeInbound(ctx, pid, rows[0].ID, rows[0].Version, "dismiss"))
			}
			for _, id := range []string{"denied", "single", "independent", "shared", "later", "revoked"} {
				submit(id)
			}
			require.False(t, process())
			require.Len(t, delivered, 6)
		})
	}
}

// The first lookup is inconclusive. A subsequent permanent rejection must
// release the next message immediately and survive a replay after dismissal.
func TestChannelQueueAttachmentRetryAndDismiss(t *testing.T) {
	for _, provider := range []string{"slack", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			var r *ChannelMessageRouter
			var ctx context.Context
			var calls <-chan ChannelChatRunRequest
			var emit func()
			var process func() bool
			var permanent bool
			project, reason := "default", "attachment too large"
			if provider == "slack" {
				p, f, env, actor, pid, out := newSlackQueueFixture(t)
				ctx, project, calls, r, reason = actor, pid, out, p.channelMessageRouter, "attachment deleted"
				require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Synthetic", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
				svc := stagedSlack(t, p, "one", "a", true)
				verifySlackFixture(t, svc, "T1")
				svc.installation.lease = "lease-one"
				emit = func() {
					event := slackevents.AppMentionEvent{User: "U1", Channel: "C1", TimeStamp: "10.01", ThreadTimeStamp: "9.01", Text: "<@U9> inspect", Files: []slack.File{{ID: "F1"}}}
					acks := 0
					svc.handleAppMention(ctx, "T1", event, func() { acks++ })
					event.TimeStamp, event.Text, event.Files = "11.01", "<@U9> next", nil
					svc.handleAppMention(ctx, "T1", event, func() { acks++ })
					require.Equal(t, 2, acks)
				}
				process = func() bool {
					f.fileLookupError = "internal_error"
					if permanent {
						f.fileLookupError = "file_deleted"
					}
					return r.processInbound(ctx, "one", "lease-one", svc.resumeSlack)
				}
			} else {
				client := telegramTestPrototype(func(req *http.Request, id, method string) (*http.Response, error) {
					if method != "getFile" || req.Form.Get("file_id") != "file" {
						t.Errorf("unexpected API call %s", method)
					}
					if permanent {
						return telegramTestResponse(`{"ok":false,"error_code":400,"description":"Bad Request: file is too big"}`), nil
					}
					return telegramTestResponse(`{"ok":false,"error_code":503}`), nil
				}).installationClient
				svc, settings, actor, out := telegramAttachmentFixture(t, client)
				r, ctx, calls = svc.channelMessageRouter, actor, out
				nativePolicy(t, ctx, r.connections, project, provider, nativeMode("inbound.chat", "all"))
				emit = func() {
					m := &tgbotapi.Message{From: &tgbotapi.User{ID: 71}, Chat: &tgbotapi.Chat{ID: -120, Type: "supergroup"}, Document: &tgbotapi.Document{FileID: "file", FileName: "fixture.txt"}}
					require.True(t, svc.receiveInstallationUpdate(ctx, 10, m, 42))
					m.Document, m.Text = nil, "next"
					require.True(t, svc.receiveInstallationUpdate(ctx, 11, m, 42))
				}
				process = func() bool {
					return r.processInbound(t.Context(), settings.values["connection_id"], settings.values["lease"], svc.resumeTelegram)
				}
			}
			now := time.Now().Add(time.Minute)
			r.inboundNow = func() time.Time { return now }
			emit()
			require.True(t, process())
			require.False(t, process())
			rows, err := r.InboundMessages(ctx, project)
			require.NoError(t, err)
			require.Len(t, rows, 2)
			require.True(t, rows[0].Retryable)
			require.Equal(t, "attachment download failed", rows[0].Reason)
			require.NoError(t, r.ChangeInbound(ctx, project, rows[0].ID, rows[0].Version, "retry"))
			permanent = true
			require.True(t, process())
			require.True(t, process())
			select {
			case call := <-calls:
				require.Equal(t, "next", call.Message)
				origin, err := r.connections.Origin(ctx, "execution", call.ExecID)
				require.NoError(t, err)
				require.Equal(t, map[string]string{"slack": "9.01", "telegram": "42"}[provider], origin.Parent)
			case <-time.After(3 * time.Second):
				t.Fatal("later message did not run")
			}
			rows, err = r.InboundMessages(ctx, project)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			row := rows[0]
			require.Equal(t, reason, row.Reason)
			require.Equal(t, "failed", row.Status)
			require.False(t, row.Retryable)
			require.ErrorIs(t, r.ChangeInbound(ctx, project, row.ID, row.Version, "retry"), channel.ErrConflict)
			require.NoError(t, r.ChangeInbound(ctx, project, row.ID, row.Version, "dismiss"))
			emit()
			require.False(t, process())
			rows, err = r.InboundMessages(ctx, project)
			require.NoError(t, err)
			require.Empty(t, rows)
		})
	}
}

// Discord has a parent channel, a thread channel, and the message to reply to.
// A saved send targets the first two. A reply targets the last two.
type queueDeliveryBot struct{ channelFixture }

func (*queueDeliveryBot) DiscordThreadParent(_ context.Context, id string) (string, error) {
	if id == "21" {
		return "20", nil
	}
	return "", channel.ErrUnavailable
}
func (b *queueDeliveryBot) Send(ctx context.Context, a channel.Action) channel.Result {
	if a.Origin.ConnectionID != b.ID || a.Origin.Account != b.Account || a.Origin.Scope != b.Scope {
		return channel.Result{Blocked: true}
	}
	result := b.channelFixture.Send(ctx, a)
	if a.Body == "uncertain" {
		return channel.Result{}
	}
	return result
}

func TestChannelQueuePinnedDelivery(t *testing.T) {
	for _, tc := range []struct{ provider, kind, sender, target, thread, conversation, parent, route string }{
		{"discord", "channel", "41", "20", "21", "21", "80", "20"},
		{"slack", "channel", "U1", "C1", "10.01", "C1", "10.01", "C1"},
		{"telegram", "chat", "71", "-123", "42", "-123", "42", "-123:42"},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
			env := teststores.New(t)
			db := env.ChannelConnections
			r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
			m := channel.NewManager(2, db)
			defer m.Shutdown(ctx)
			r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
			r.ConfigureConnections(db, m, db.Authorize)
			ready := map[string]chan channel.Generation{"original": make(chan channel.Generation, 1), "new": make(chan channel.Generation, 1)}
			writes := make(chan channel.Action, 8)
			m.Register(tc.provider, func(_ context.Context, c channel.Connection) (channel.Runtime, error) {
				return &queueDeliveryBot{channelFixture{c, ready[c.ID], writes}}, nil
			})
			for id, account := range map[string]string{"original": "101", "new": "102"} {
				c := channel.Connection{ID: id, Provider: tc.provider, Scope: tc.provider, Account: account, OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "fixture"}
				if tc.provider == "slack" {
					c.Scope, c.Account = "T"+account, "U9"
				}
				require.NoError(t, db.Save(ctx, c, 0))
				require.NoError(t, db.Assign(ctx, "default", id, true, id == "original", 0))
			}
			require.NoError(t, r.ReloadConnections(ctx))
			var lease string
			for id, ch := range ready {
				select {
				case g := <-ch:
					if id == "original" {
						lease = g.Lease
					}
				case <-time.After(5 * time.Second):
					t.Fatal("missing runtime", id)
				}
			}
			o, err := db.Resolve(ctx, "default", tc.provider, "")
			require.NoError(t, err)
			require.Equal(t, "original", o.ConnectionID)
			o.Conversation, o.Parent, o.AdmissionTarget, o.TargetKind, o.Sender, o.Principal = tc.conversation, tc.parent, tc.route, tc.kind, tc.sender, models.BootstrapUserID
			require.NoError(t, db.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: o.Sender, RunAs: o.Principal}, false))
			nativePolicy(t, ctx, db, o.Project, tc.provider, nativeMode("inbound.sender", "all"), nativeMode("inbound."+tc.kind, "all"), nativeMode("actions.send", "allow"), nativeMode("actions.reply", "allow"), nativeMode("outbound."+tc.kind, "all"))
			event := channel.Event{Origin: o, Lease: lease, Kind: "message", ID: "80", WorkKind: "execution", TargetKind: tc.kind, Route: tc.route}
			accepted, err := db.Accept(ctx, event, func(persistence.Tx) (string, error) { return "run", nil })
			require.NoError(t, err)
			require.True(t, accepted)
			// Defer the first attempt until after a default change.
			m.SetLimit(tc.provider, func(context.Context, channel.Connection, string) error { return channel.RetryAfter{Delay: time.Minute} })
			work := r.ForWork("task", "run")
			reply := func(body string) {
				t.Helper()
				require.True(t, work.HandleReply(ctx, &models.Task{ProjectID: o.Project}, ChannelReplyContext{Source: tc.provider, ConnectionID: o.ConnectionID}, body, ""))
			}
			state := func(id, want string) {
				t.Helper()
				got, err := env.Fixtures.ChannelDeliveryState(ctx, id)
				require.NoError(t, err)
				require.Equal(t, want, got, id)
			}
			reply("original body")
			state("reply:run", "retry")
			reply("duplicate")
			require.Empty(t, writes)
			require.NoError(t, db.Assign(ctx, o.Project, "new", true, true, 1))
			m.SetLimit(tc.provider, nil)
			require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, "reply:run", 62))
			require.NoError(t, r.RunDeliveryPass(t.Context()))
			state("reply:run", "sent")
			require.Len(t, writes, 1)
			a := <-writes
			require.Equal(t, channel.Action{ExecutionID: "run", Origin: o, Operation: "reply", Target: tc.conversation, Thread: tc.parent, Kind: tc.kind, Body: "original body"}, a)
			ref := tc.provider + ":" + tc.target + ":" + tc.thread
			if tc.provider == "discord" {
				ref = "discord:channel:" + tc.target + ":" + tc.thread
			}
			req := SendMessageRequest{ConnectionID: o.ConnectionID, Target: ref, Message: "pinned"}
			scheduled := *r
			scheduled.scheduledRun = true
			res := scheduled.Send(ctx, o.Project, req)
			require.True(t, res.OK, res.Error)
			require.Equal(t, ref, res.Target)
			state(res.DeliveryID, "sent")
			require.Len(t, writes, 1)
			sent := <-writes
			require.Equal(t, o.ConnectionID, sent.Origin.ConnectionID)
			require.Equal(t, tc.target, sent.Target)
			require.Equal(t, tc.thread, sent.Thread)
			req.ConnectionID = "new"
			req.Target = tc.provider + ":#ops"
			require.False(t, r.Send(ctx, o.Project, req).OK)
			for _, id := range []string{"lost", "uncertain", "blocked"} {
				a.Body = id
				require.NoError(t, db.Queue(ctx, id, a, time.Now()))
			}
			_, claim, err := db.Claim(ctx, "lost")
			require.NoError(t, err)
			require.ErrorIs(t, r.DeliverJob(ctx, "lost"), channel.ErrUnavailable)
			require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, "lost", 61))
			require.ErrorIs(t, db.RenewDelivery(ctx, "lost", claim), channel.ErrConflict)
			require.ErrorIs(t, r.DeliverJob(ctx, "lost"), channel.ErrUnavailable)
			state("lost", "unknown")
			require.ErrorIs(t, db.Finish(ctx, "lost", claim, channel.Result{OK: true}, time.Time{}), channel.ErrConflict)
			require.NoError(t, r.DeliverJob(ctx, "uncertain"))
			state("uncertain", "unknown")
			require.Len(t, writes, 1)
			require.Equal(t, "uncertain", (<-writes).Body)
			nativePolicy(t, ctx, db, o.Project, tc.provider, nativeMode("actions.reply", "off"))
			require.NoError(t, r.RunDeliveryPass(t.Context()))
			state("blocked", "blocked")
			nativePolicy(t, ctx, db, o.Project, tc.provider, nativeMode("actions.reply", "allow"))
			require.NoError(t, r.RunDeliveryPass(t.Context()))
			require.Empty(t, writes)
		})
	}
}
