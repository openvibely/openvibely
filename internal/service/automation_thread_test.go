package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/automationfixture"
	"github.com/stretchr/testify/require"
)

type publicationThreadBot struct{ *channelFixture }

func (b publicationThreadBot) DiscordThreadParent(_ context.Context, id string) (string, error) {
	if id == "222" {
		return "111", nil
	}
	return "999", nil
}

func (b publicationThreadBot) Send(ctx context.Context, a channel.Action) channel.Result {
	result := b.channelFixture.Send(ctx, a)
	if a.Origin.Provider == "slack" && a.Body == "rejected" {
		return channel.Result{RejectedBy: "slack"}
	}
	if a.Origin.Provider == "telegram" && a.Progress.NextPart < 2 {
		return channel.Result{NextPart: a.Progress.NextPart + 1, TotalParts: 3, RetryAfter: time.Minute}
	}
	if a.Origin.Provider == "discord" && len(a.Body) > discordMessageLimit && a.Progress.NextPart == 0 {
		if strings.HasPrefix(a.Body, "rejected") {
			return channel.Result{NextPart: 1, TotalParts: 2, RejectedBy: "discord"}
		}
		if strings.HasPrefix(a.Body, "timeout") {
			return channel.Result{NextPart: 1, TotalParts: 2}
		}
		return channel.Result{NextPart: 1, TotalParts: 2, RetryAfter: time.Hour}
	}
	return result
}

func TestPublicationChannelThread(t *testing.T) {
	for _, tc := range []struct{ provider, parent, thread, link string }{
		{"slack", "C12345678", "1734567890.123456", "https://team.slack.com/archives/C12345678/p1734567891111111?thread_ts=1734567890.123456&cid=C12345678"},
		{"discord", "111", "222", "https://discord.com/channels/555/222/333"},
	} {
		for _, mode := range []string{"fixed", "matching"} {
			t.Run(tc.provider+"/"+mode, func(t *testing.T) {
				h := newAutomationSaveStoreHarness(t, "Publish to thread")
				project := h.project.ID
				ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
				human := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
				store := h.stores.ChannelConnections
				c := channel.Connection{ID: "bot", Provider: tc.provider, Scope: "fixture", Account: "42", OwnerKind: "organization", OwnerID: "default", CredentialRef: "fixture", Enabled: true}
				require.NoError(t, store.Save(human, c, 0))
				require.NoError(t, store.Assign(human, project, c.ID, true, false, 0))
				origin, err := store.Resolve(human, project, c.Provider, c.ID)
				require.NoError(t, err)
				require.NoError(t, store.RecordMember(human, origin, "outbound.channel", channel.Member{ID: tc.parent}, false))
				nativePolicy(t, human, store, project, c.Provider, nativeMode("actions.send", "ask"), nativeMode("outbound.channel", "list"), nativeList(c.ID, "outbound.channel", tc.parent))
				targets, err := h.stores.ChannelTargets.ListByProject(human, project)
				require.NoError(t, err)
				require.Len(t, targets, 1)
				require.Empty(t, targets[0].ThreadID)
				h.drafts.SetPublicationTargets(h.stores.ChannelTargets)
				candidate := automationfixture.Publication()
				config := publicationTargetForTask(candidate, "draft").Config
				config["destination_mode"] = mode
				if mode == "fixed" {
					config["destination"] = targets[0].ID
					config["thread_id"] = "invalid"
				} else {
					delete(config, "destination")
					config["thread_id"] = tc.thread
				}
				req := AutomationSaveRequest{ProjectID: project, Source: "manual", CreatedVia: "web", Candidate: candidate}
				_, err = h.compiler.Save(human, req)
				require.Error(t, err)
				if mode == "fixed" {
					config["thread_id"] = tc.link
				} else {
					delete(config, "thread_id")
				}
				saved, err := h.compiler.Save(human, req)
				require.NoError(t, err)
				d := saved.Definition
				if mode == "fixed" {
					require.Contains(t, automationNodeByKey(t, d, "publish").ConfigJSON, tc.thread)
					require.NotContains(t, automationNodeByKey(t, d, "publish").ConfigJSON, "https://")
				}
				binding := func(key string) models.AutomationBinding {
					return models.AutomationBinding{AutomationID: d.Automation.ID, VersionID: d.Version.ID, NodeID: automationNodeByKey(t, d, key).ID}
				}
				task := automationResourceID(t, d, "draft", "task")
				source := WithAutomationContext(ctx, models.AutomationContext{ProjectID: project, Bindings: []models.AutomationBinding{binding("draft")}})
				svc := NewAlertService(h.stores.Alerts, nil)
				m := channel.NewManager(1, store)
				defer m.Shutdown(ctx)
				started := make(chan channel.Generation, 1)
				writes := make(chan channel.Action, 8)
				m.Register(c.Provider, func(_ context.Context, conn channel.Connection) (channel.Runtime, error) {
					return publicationThreadBot{&channelFixture{conn, started, writes}}, nil
				})
				router := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
				router.SetProjectAuthorization(NewProjectAccessService(h.stores.ProjectAccess), false)
				jobs := &captureContinuation{ChannelStore: store}
				router.ConfigureConnections(jobs, m, store.Authorize)
				svc.SetChannelMessageRouter(router)
				require.NoError(t, router.ReloadConnections(human))
				select {
				case <-started:
				case <-time.After(5 * time.Second):
					t.Fatal("bot did not start")
				}
				body := "Release notes"
				propose := func(conn, parent, thread string) *models.Alert {
					t.Helper()
					a, err := svc.CreateActionable(source, &models.Alert{ProjectID: project, SourceTaskID: &task, Title: "Changelog", Body: body, Metadata: map[string]any{"connection_id": conn, "platform": c.Provider, "target_kind": "channel", "target_id": parent, "thread_id": thread}})
					require.NoError(t, err)
					return a
				}
				approve := func(a *models.Alert) {
					t.Helper()
					require.NotNil(t, a.Publication)
					require.NoError(t, svc.ReviewPublication(human, project, a.ID, a.Publication.Revision, "approve", "", ""))
				}
				deliver := func() {
					t.Helper()
					require.NoError(t, svc.deliverPublications(human, router, project, binding("inbox")))
				}
				if mode == "matching" {
					require.True(t, propose("wrong", tc.parent, tc.thread).ManualResponse())
					require.True(t, propose(c.ID, "other", tc.thread).ManualResponse())
					for _, invalid := range []string{"", "invalid", tc.link} {
						require.True(t, propose(c.ID, tc.parent, invalid).ManualResponse())
					}
					if tc.provider == "discord" {
						approve(propose(c.ID, tc.parent, "888"))
						deliver()
						require.Empty(t, writes, "wrong parent must never fall back to the channel")
					}
				}
				draft := func() *models.Alert {
					if mode == "fixed" {
						return propose("other", "other", "other")
					}
					return propose(c.ID, tc.parent, tc.thread)
				}
				a := draft()
				require.NotNil(t, a.Publication)
				require.Equal(t, tc.thread, a.Publication.Target.ThreadID)
				deliver()
				require.Empty(t, writes)
				approve(a)
				deliver()
				require.Len(t, writes, 1)
				got := <-writes
				require.Equal(t, tc.parent, got.Target)
				require.Equal(t, tc.thread, got.Thread)
				require.Equal(t, c.ID, got.Origin.ConnectionID)
				if tc.provider == "slack" {
					body = "rejected"
					rejected := draft()
					approve(rejected)
					deliver()
					require.Len(t, writes, 1)
					<-writes
					failed, err := svc.GetByID(human, project, rejected.ID)
					require.NoError(t, err)
					require.Equal(t, "Message rejected by Slack.", failed.ProcessingError)
					require.False(t, failed.CanRetryPublication())
					body = "Release notes"
				}
				if tc.provider == "discord" && mode == "fixed" {
					body = strings.Repeat("x", discordMessageLimit+50)
					partial := draft()
					approve(partial)
					deliver()
					require.Len(t, writes, 1)
					require.Zero(t, (<-writes).Progress.NextPart)
					deliver()
					require.Empty(t, writes)
					deliveryID := jobs.id
					require.NotEmpty(t, deliveryID)
					waiting, err := svc.GetByID(human, project, partial.ID)
					require.NoError(t, err)
					require.NotNil(t, waiting.ClaimExpiresAt)
					require.Equal(t, 1, waiting.Publication.Attempts[0].DeliveredParts)
					require.Equal(t, 2, waiting.Publication.Attempts[0].TotalParts)
					require.True(t, waiting.ClaimExpiresAt.After(time.Now().Add(time.Hour)))
					require.Equal(t, waiting.DecidedAt.Add(24*time.Hour), waiting.ClaimExpiresAt.UTC())
					require.NoError(t, h.stores.Fixtures.AgeChannelDelivery(human, deliveryID, 3601))
					require.NoError(t, router.RunDeliveryPass(t.Context()))
					require.Len(t, writes, 1)
					resumed := <-writes
					require.Equal(t, body, resumed.Body)
					require.Equal(t, 1, resumed.Progress.NextPart)
					require.Equal(t, tc.thread, resumed.Thread)
					finished, err := svc.GetByID(human, project, partial.ID)
					require.NoError(t, err)
					require.Equal(t, models.AlertProcessingCompleted, finished.ProcessingState)
					require.Len(t, finished.Publication.Attempts, 1)
					require.NotNil(t, finished.Publication.Attempts[0].Finished)
					require.Equal(t, 2, finished.Publication.Attempts[0].DeliveredParts)

					// A blocked continuation must warn reviewers that the first post is live.
					partial = draft()
					approve(partial)
					deliver()
					require.Len(t, writes, 1)
					<-writes
					nativePolicy(t, human, store, project, c.Provider, nativeMode("actions.send", "off"))
					require.NoError(t, h.stores.Fixtures.AgeChannelDelivery(human, jobs.id, 3601))
					require.NoError(t, router.RunDeliveryPass(t.Context()))
					require.Empty(t, writes)
					failed, err := svc.GetByID(human, project, partial.ID)
					require.NoError(t, err)
					require.Equal(t, "1 of 2 parts delivered. Further delivery was blocked. Check the destination before resending.", failed.ProcessingError)
					require.False(t, failed.CanRetryPublication())
					nativePolicy(t, human, store, project, c.Provider, nativeMode("actions.send", "ask"), nativeMode("outbound.channel", "list"), nativeList(c.ID, "outbound.channel", tc.parent))
					body = "timeout" + body
					partial = draft()
					approve(partial)
					deliver()
					require.Len(t, writes, 1)
					<-writes
					failed, err = svc.GetByID(human, project, partial.ID)
					require.NoError(t, err)
					require.Contains(t, failed.ProcessingError, "1 of 2 parts confirmed. Delivery of part 2 is uncertain.")
					require.False(t, failed.CanRetryPublication())
					body = "rejected" + body
					partial = draft()
					approve(partial)
					deliver()
					require.Len(t, writes, 1)
					<-writes
					failed, err = svc.GetByID(human, project, partial.ID)
					require.NoError(t, err)
					require.Contains(t, failed.ProcessingError, "1 of 2 parts delivered. Part 2 was rejected by Discord.")
					require.False(t, failed.CanRetryPublication())
					body = "Release notes"
				}
				queued := draft()
				approve(queued)
				if mode == "fixed" {
					req.AutomationID = d.Automation.ID
					delete(config, "thread_id")
					saved, err = h.compiler.Save(human, req)
					require.NoError(t, err)
					d = saved.Definition
					stale, err := svc.GetByID(human, project, queued.ID)
					require.NoError(t, err)
					require.Equal(t, models.AlertDecisionDismissed, stale.DecisionState)
				} else {
					require.NoError(t, store.RecordMember(human, origin, "outbound.channel", channel.Member{ID: tc.parent}, true))
					require.True(t, draft().ManualResponse())
				}
				deliver()
				require.Empty(t, writes)
			})
		}
	}
}

func TestPublicationTelegramPartialProgress(t *testing.T) {
	h := newAutomationSaveStoreHarness(t, "Publish to topic")
	project, store := h.project.ID, h.stores.ChannelConnections
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	owner := models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID, Role: "owner"})
	c := channel.Connection{ID: "bot", Provider: "telegram", Scope: "telegram", Account: "42", OwnerKind: "organization", OwnerID: models.DefaultOrgID, CredentialRef: "fixture", Enabled: true}
	require.NoError(t, store.Save(owner, c, 0))
	require.NoError(t, store.Assign(owner, project, c.ID, true, false, 0))
	origin, err := store.Resolve(owner, project, c.Provider, c.ID)
	require.NoError(t, err)
	require.NoError(t, store.RecordMember(owner, origin, "outbound.chat", channel.Member{ID: "-100123:42"}, false))
	nativePolicy(t, owner, store, project, c.Provider, nativeMode("actions.send", "ask"), nativeMode("outbound.chat", "list"), nativeList(c.ID, "outbound.chat", "-100123:42"))
	svc, source, task := prepareConnectionPublication(t, h, ctx, owner, "fixed", "")
	m := channel.NewManager(1, store)
	defer m.Shutdown(ctx)
	started, writes := make(chan channel.Generation, 1), make(chan channel.Action, 8)
	m.Register(c.Provider, func(_ context.Context, conn channel.Connection) (channel.Runtime, error) {
		return publicationThreadBot{&channelFixture{conn, started, writes}}, nil
	})
	router := NewChannelMessageRouter(h.stores.ChannelTargets, h.stores.Settings)
	router.SetProjectAuthorization(NewProjectAccessService(h.stores.ProjectAccess), false)
	jobs := &captureContinuation{ChannelStore: store}
	router.ConfigureConnections(jobs, m, store.Authorize)
	svc.SetChannelMessageRouter(router)
	require.NoError(t, router.ReloadConnections(owner))
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("bot did not start")
	}
	body := strings.Repeat("x", 2*maxMessageLength+1)
	a, err := svc.CreateActionable(source, &models.Alert{ProjectID: project, SourceTaskID: &task, Title: "Changelog", Body: body, Message: "Private notes"})
	require.NoError(t, err)
	p := a.Publication
	require.NotNil(t, p)
	require.NoError(t, svc.ReviewPublication(owner, project, a.ID, p.Revision, "approve", "", ""))
	require.NoError(t, svc.deliverPublications(owner, router, project, models.AutomationBinding{AutomationID: p.AutomationID, VersionID: p.VersionID, NodeID: p.InboxID}))
	get := func() *models.Alert {
		t.Helper()
		current, err := svc.GetByID(owner, project, a.ID)
		require.NoError(t, err)
		require.Equal(t, body, current.Body)
		require.Equal(t, "Private notes", current.Message)
		require.Equal(t, p.Revision, current.Publication.Revision)
		require.Len(t, current.Publication.Attempts, 1)
		return current
	}
	resume := func() {
		t.Helper()
		require.NoError(t, h.stores.Fixtures.AgeChannelDelivery(owner, jobs.id, 61))
		require.NoError(t, router.RunDeliveryPass(t.Context()))
	}
	for i := 1; i <= 2; i++ {
		if i == 2 {
			resume()
		}
		require.Len(t, writes, 1)
		require.Equal(t, i-1, (<-writes).Progress.NextPart)
		waiting := get()
		require.Empty(t, waiting.ProcessingError)
		require.Equal(t, models.AlertProcessingClaimed, waiting.ProcessingState)
		require.Equal(t, i, waiting.Publication.Attempts[0].DeliveredParts)
		require.Equal(t, 3, waiting.Publication.Attempts[0].TotalParts)
	}
	waiting := get()
	require.NoError(t, svc.reconcileExpiredPublications(ctx, waiting.ClaimExpiresAt.Add(time.Second)))
	resume()
	require.Empty(t, writes)
	failed := get()
	require.Contains(t, failed.ProcessingError, "2 of 3 parts delivered. Approval expired.")
	require.False(t, failed.CanRetryPublication())
}
