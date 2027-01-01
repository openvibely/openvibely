package service

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type captureContinuation struct {
	persistence.ChannelStore
	id string
}

func (s *captureContinuation) Queue(ctx context.Context, id string, a channel.Action, due time.Time) error {
	s.id = id
	return s.ChannelStore.Queue(ctx, id, a, due)
}

func TestChannelMultipartResume(t *testing.T) {
	for _, provider := range []string{"discord", "telegram"} {
		t.Run(provider, func(t *testing.T) {
			ctx := models.WithPrincipal(t.Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
			env := teststores.New(t)
			db := env.ChannelConnections
			c := channel.Connection{ID: "bot-41", Provider: provider, Scope: provider, Account: "101", OwnerKind: "organization", OwnerID: models.DefaultOrgID, Enabled: true, CredentialRef: "fixture"}
			var delivered []string
			var attempts, richCalls int
			var timeout bool
			post := func(text string) (*http.Response, error) {
				attempts++
				if attempts == 2 || attempts == 4 {
					if timeout {
						return nil, context.DeadlineExceeded
					}
					return botLimitedResponse("300", ""), nil
				}
				delivered = append(delivered, text)
				return telegramTestResponse(`{"id":"1000","ok":true,"result":{"message_id":9}}`), nil
			}
			var newBot func() botInstallation
			limit := discordMessageLimit
			a := channel.Action{Operation: "send", Kind: "channel", Target: "20", Thread: "21"}
			if provider == "discord" {
				fixture := &discordFixture{}
				transport := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/messages") {
						require.Contains(t, req.URL.Path, "/channels/21/messages")
						var msg struct {
							Content string `json:"content"`
						}
						require.NoError(t, json.NewDecoder(req.Body).Decode(&msg))
						return post(msg.Content)
					}
					return fixture.RoundTrip(req)
				})
				newBot = func() botInstallation {
					return discordInstall(t, &DiscordService{httpClient: &http.Client{Transport: transport}}, c.ID, "a")
				}
			} else {
				c.Account = "41"
				a.Kind, a.Target, a.Thread, limit = "chat", "-900", "7", maxMessageLength
				p := telegramTestPrototype(func(r *http.Request, id, method string) (*http.Response, error) {
					require.Equal(t, "7", r.Form.Get("message_thread_id"))
					if method == "sendRichMessage" {
						richCalls++
						return telegramTestResponse(`{"ok":false,"error_code":404}`), nil
					}
					require.Equal(t, "sendMessage", method)
					return post(r.Form.Get("text"))
				})
				newBot = func() botInstallation {
					bot, err := p.NewInstallation(ctx, telegramSettingsForBot("41"))
					require.NoError(t, err)
					return bot
				}
			}
			require.NoError(t, db.Save(ctx, c, 0))
			require.NoError(t, db.Assign(ctx, "default", c.ID, true, false, 0))
			nativePolicy(t, ctx, db, "default", provider, nativeMode("actions.send", "allow"), nativeMode("outbound."+a.Kind, "all"))
			origin, err := db.Resolve(ctx, "default", provider, c.ID)
			require.NoError(t, err)
			origin.Principal = models.BootstrapUserID
			a.Origin = origin
			a.Body = strings.Repeat("a", limit) + strings.Repeat("b", limit) + "c"
			store := &captureContinuation{ChannelStore: db}
			start := func() (*ChannelMessageRouter, *channel.Manager) {
				bot := newBot()
				m := channel.NewManager(1, db)
				ready := make(chan struct{})
				m.Register(provider, func(_ context.Context, conn channel.Connection) (channel.Runtime, error) {
					return &queueBotRuntime{&botRuntime{botInstallation: bot, c: conn}, ready}, nil
				})
				r := NewChannelMessageRouter(env.ChannelTargets, env.Settings)
				r.SetProjectAuthorization(NewProjectAccessService(env.ProjectAccess), false)
				r.ConfigureConnections(store, m, db.Authorize)
				require.NoError(t, r.ReloadConnections(ctx))
				select {
				case <-ready:
				case <-time.After(5 * time.Second):
					t.Fatal("bot failed to start")
				}
				return r, m
			}
			r, m := start()
			defer func() { m.Shutdown(ctx) }()
			require.NoError(t, db.Queue(ctx, "long", a, time.Now()))
			for part := 1; part <= 2; part++ {
				result, err := r.runDelivery(ctx, "long")
				require.NoError(t, err)
				require.Equal(t, part, result.NextPart, "%+v", result)
				require.True(t, m.Status(c.ID, 0).RateLimited)
				require.Len(t, delivered, part)
				require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, "long", 270))
				require.ErrorIs(t, r.DeliverJob(ctx, "long"), channel.ErrUnavailable)
				if part == 1 {
					m.Shutdown(ctx)
					r, m = start()
				}
				require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, "long", 31))
			}
			require.NoError(t, r.RunDeliveryPass(t.Context()))
			state, err := env.Fixtures.ChannelDeliveryState(ctx, "long")
			require.NoError(t, err)
			require.Equal(t, "sent", state)
			require.Equal(t, a.Body, strings.Join(delivered, ""))
			require.Equal(t, 5, attempts)
			if provider == "telegram" {
				require.Equal(t, 1, richCalls)
			}

			// An ambiguous send must never schedule the remainder.
			attempts, timeout = 0, true
			require.NoError(t, db.Queue(ctx, "timeout", a, time.Now()))
			require.NoError(t, r.DeliverJob(ctx, "timeout"))
			state, err = env.Fixtures.ChannelDeliveryState(ctx, "timeout")
			require.NoError(t, err)
			require.Equal(t, "unknown", state)

			// An immediate send must become a durable continuation and recheck access.
			attempts, timeout = 0, false
			send := func() SendMessageResult {
				return r.routeSend(ctx, "default", SendMessageRequest{Message: a.Body}, resolvedMessageTarget{Platform: provider, ConnectionID: c.ID, TargetKind: a.Kind, TargetID: a.Target, ThreadID: a.Thread})
			}
			res := send()
			require.True(t, res.Queued, "%+v", res)
			require.Equal(t, 2, attempts)
			nativePolicy(t, ctx, db, "default", provider, nativeMode("actions.send", "off"))
			require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, res.DeliveryID, 301))
			require.NoError(t, r.DeliverJob(ctx, res.DeliveryID))
			state, err = env.Fixtures.ChannelDeliveryState(ctx, res.DeliveryID)
			require.NoError(t, err)
			require.Equal(t, "blocked", state)
			require.Equal(t, 2, attempts)

			// A human approval covers this exact message, including its continuation.
			attempts, delivered, store.id = 0, nil, ""
			nativePolicy(t, ctx, db, "default", provider, nativeMode("actions.send", "ask"))
			require.Equal(t, channel.ErrReview.Error(), send().Error)
			require.Zero(t, attempts)
			alerts, err := env.Alerts.ListByProject(ctx, "default", 10)
			require.NoError(t, err)
			require.Len(t, alerts, 1)
			_, err = r.ReviewChannelAction(ctx, "default", alerts[0].ID, "approved")
			require.NoError(t, err)
			require.Equal(t, 2, attempts)
			require.NotEmpty(t, store.id)
			for i := 0; i < 2; i++ {
				require.NoError(t, env.Fixtures.AgeChannelDelivery(ctx, store.id, 301))
				require.NoError(t, r.RunDeliveryPass(t.Context()))
			}
			require.Equal(t, a.Body, strings.Join(delivered, ""))
			state, err = env.Fixtures.ChannelDeliveryState(ctx, store.id)
			require.NoError(t, err)
			require.Equal(t, "sent", state)
		})
	}
}
