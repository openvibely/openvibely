package service

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/stretchr/testify/require"
)

func TestSlackInboundAttachmentReferences(t *testing.T) {
	msg := slackIncomingMessage{TeamID: "T1", Files: []slackIncomingFile{
		{ID: "F1", URLPrivateDownload: slackTestURL("private?secret"), Name: "private", Thumb360: "private"},
		{URLPrivate: slackTestURL("files-tmb/T1-F2-private/name?secret")},
		{URLPrivate: slackTestURL("files-pri/T2-F3/private")},
		{ID: "F4/secret"},
	}}
	payload := msg.inboundPayload()
	require.Equal(t, []string{"F1", "F2", ""}, payload.FileIDs)
	data, err := json.Marshal(payload)
	require.NoError(t, err)
	require.NotContains(t, string(data), "private")
	require.NotContains(t, string(data), "secret")
}

type slackMissingModel struct{ persistence.LLMConfigStore }

func (slackMissingModel) ListChatSelectionOptions(context.Context) ([]models.LLMConfig, error) {
	return nil, nil
}
func (slackMissingModel) ListVisionSelectionOptions(context.Context) ([]models.LLMConfig, error) {
	return nil, nil
}

func TestSlackInboundRecovery(t *testing.T) {
	p, f, env, ctx, project, calls := newSlackQueueFixture(t)
	now := time.Now().Add(time.Minute)
	r := p.channelMessageRouter
	r.inboundNow = func() time.Time { return now }
	// Drive claims manually without opening a socket.
	install := func() *SlackService {
		s := stagedSlack(t, p, "one", "a", true)
		verifySlackFixture(t, s, "T1")
		s.installation.lease = "lease-one"
		return s
	}
	s := install()
	s.llmConfigRepo = slackMissingModel{env.LLMConfigs}
	process := func() bool { return r.processInbound(ctx, "one", "lease-one", s.resumeSlack) }
	event := slackevents.AppMentionEvent{User: "U1", Channel: "C1", TimeStamp: "10.01", ThreadTimeStamp: "9.01", Text: "<@U9>", Files: []slack.File{{ID: "F1", URLPrivateDownload: slackTestURL("stale?secret")}}}
	acks := 0
	send := func(e slackevents.AppMentionEvent) { s.handleAppMention(ctx, "T1", e, func() { acks++ }) }
	s.installation.lease = "stale"
	send(event)
	require.Zero(t, acks, "failed storage cannot acknowledge")
	s.installation.lease = "lease-one"
	send(event)
	send(event)
	require.Equal(t, 2, acks)
	require.Empty(t, calls)
	require.True(t, process())
	require.Empty(t, calls)
	rows, err := r.InboundMessages(ctx, project)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "model selection failed", rows[0].Reason)
	require.Equal(t, 1, rows[0].Attempts)
	require.Equal(t, now.Unix()+1, rows[0].Due)
	next := event
	next.TimeStamp, next.Text, next.Files = "11.01", "<@U9> second", nil
	send(next)
	require.False(t, process(), "later message in same thread must wait")
	independent := next
	independent.TimeStamp, independent.ThreadTimeStamp = "12.01", "8.01"
	independent.Files = []slack.File{{ID: "invalid"}}
	send(independent)
	require.True(t, process(), "another thread should progress independently")
	require.False(t, process())
	rows, err = r.InboundMessages(ctx, project)
	require.NoError(t, err)
	require.Len(t, rows, 3)
	require.Equal(t, "failed", rows[2].Status)
	require.False(t, rows[2].Retryable)
	s = install()
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	f.fileLookupError = "internal_error"
	now = now.Add(time.Second)
	require.True(t, process())
	require.Empty(t, calls)
	rows, err = r.InboundMessages(ctx, project)
	require.NoError(t, err)
	require.Equal(t, "attachment download failed", rows[0].Reason)
	require.Equal(t, 2, rows[0].Attempts)
	require.False(t, process())
	f.fileLookupError = ""
	now = now.Add(2 * time.Second)
	require.True(t, process())
	select {
	case req := <-calls:
		require.Equal(t, "Please analyze the attachment.", req.Message)
		require.Equal(t, "one", req.ReplyContext.ConnectionID)
		require.Equal(t, "9.01", req.ReplyContext.SlackThreadTS)
		require.NotNil(t, req.RuntimeTools)
	case <-time.After(2 * time.Second):
		t.Fatal("missing recovered delivery")
	}
	files, err := env.ChatAttachments.ListByProject(ctx, project)
	require.NoError(t, err)
	require.Len(t, files, 1)
	content, err := os.ReadFile(files[0].FilePath)
	require.NoError(t, err)
	require.Equal(t, "workspace T1", string(content))
	require.True(t, process())
	send(event)
	send(next)
	require.False(t, process())
	pending, err := env.ThreadInputs.ListPendingForChat(ctx, project)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	require.Equal(t, "9.01", pending[0].SlackThreadTS)
	require.Empty(t, f.posts)
}

func TestSlackInboundDeletedFileReleasesThread(t *testing.T) {
	p, f, env, ctx, project, calls := newSlackQueueFixture(t)
	r := p.channelMessageRouter
	now := time.Now().Add(time.Minute)
	r.inboundNow = func() time.Time { return now }
	s := stagedSlack(t, p, "one", "a", true)
	verifySlackFixture(t, s, "T1")
	s.installation.lease = "lease-one"
	process := func() bool { return r.processInbound(ctx, "one", "lease-one", s.resumeSlack) }
	s.llmConfigRepo = slackMissingModel{env.LLMConfigs}
	event := slackevents.AppMentionEvent{User: "U1", Channel: "C1", TimeStamp: "10.01", ThreadTimeStamp: "9.01", Text: "<@U9> review", Files: []slack.File{{ID: "F1"}}}
	s.handleAppMention(ctx, "T1", event)
	require.True(t, process())
	event.TimeStamp, event.Text, event.Files = "11.01", "<@U9> second", nil
	s.handleAppMention(ctx, "T1", event)
	require.False(t, process())

	// The file is deleted while the first message waits for model recovery.
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	s.llmConfigRepo = env.LLMConfigs
	f.fileLookupError = "file_deleted"
	now = now.Add(time.Second)
	require.True(t, process())
	rows, err := r.InboundMessages(ctx, project)
	require.NoError(t, err)
	require.Len(t, rows, 2)
	require.Equal(t, "failed", rows[0].Status)
	require.Equal(t, "attachment deleted", rows[0].Reason)
	require.False(t, rows[0].Retryable)
	require.Equal(t, 2, rows[0].Attempts)
	require.Empty(t, calls)
	require.True(t, process(), "the next message must run without advancing the clock")
	select {
	case req := <-calls:
		require.Equal(t, "second", req.Message)
		require.Equal(t, "9.01", req.ReplyContext.SlackThreadTS)
	case <-time.After(2 * time.Second):
		t.Fatal("missing second message")
	}
}

func TestSlackInboundPermissionRevokedBeforeHandoff(t *testing.T) {
	for _, field := range []string{"inbound.sender", "inbound.channel"} {
		t.Run(field, func(t *testing.T) {
			p, _, env, ctx, project, calls := newSlackQueueFixture(t)
			require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
			s := stagedSlack(t, p, "one", "a", true)
			verifySlackFixture(t, s, "T1")
			s.installation.lease = "lease-one"
			process := func() bool { return p.channelMessageRouter.processInbound(ctx, "one", "lease-one", s.resumeSlack) }
			event := slackevents.AppMentionEvent{User: "U1", Channel: "C1", TimeStamp: "10.01", Text: "<@U9> hello"}
			acks := 0
			send := func() { s.handleAppMention(ctx, "T1", event, func() { acks++ }) }
			send()
			nativePolicy(t, ctx, env.ChannelConnections, project, "slack", nativeMode(field, "off"))
			require.False(t, process(), "revocation invalidates queued work immediately")
			event.TimeStamp = "10.02"
			send() // Freeze an empty admission while access is off.
			nativePolicy(t, ctx, env.ChannelConnections, project, "slack", nativeMode(field, "all"))
			send()
			event.TimeStamp = "10.01"
			send()
			require.Equal(t, 4, acks)
			require.False(t, process())
			require.Empty(t, calls)
			tasks, err := env.Tasks.ListByProject(ctx, project, "")
			require.NoError(t, err)
			require.Empty(t, tasks)
		})
	}
}

func TestSlackInboundFrozenProjects(t *testing.T) {
	p, _, env, ctx, project, calls := newSlackQueueFixture(t)
	db := env.ChannelConnections
	require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
	require.NoError(t, db.Assign(ctx, "default", "one", true, false, 0))
	o, err := db.Resolve(ctx, "default", "slack", "one")
	require.NoError(t, err)
	require.NoError(t, db.RecordMember(ctx, o, "inbound.sender", channel.Member{ID: "U1", RunAs: models.BootstrapUserID}, false))
	nativePolicy(t, ctx, db, "default", "slack", nativeMode("inbound.sender", "list"), nativeList("", "inbound.sender", "U1"), nativeMode("inbound.channel", "all"))
	s := stagedSlack(t, p, "one", "a", true)
	verifySlackFixture(t, s, "T1")
	s.installation.lease = "lease-one"
	r := p.channelMessageRouter
	event := slackevents.AppMentionEvent{User: "U1", Channel: "C1", TimeStamp: "10.01", Text: "<@U9> original"}
	acks := 0
	s.handleAppMention(ctx, "T1", event, func() {
		acks++
		for _, id := range []string{"default", project} {
			rows, err := r.InboundMessages(ctx, id)
			require.NoError(t, err)
			require.Len(t, rows, 1, "all projects must be durable at acknowledgment")
		}
	})
	require.Equal(t, 1, acks)
	// Removing and restoring an assignment cannot restore its original grant.
	require.NoError(t, db.Assign(ctx, "default", "one", false, false, 1))
	require.NoError(t, db.Assign(ctx, "default", "one", true, false, 2))
	process := func() bool { return r.processInbound(ctx, "one", "lease-one", s.resumeSlack) }
	require.True(t, process())
	require.False(t, process(), "revoked grant must not be claimed")
	select {
	case req := <-calls:
		require.Equal(t, project, req.ProjectID)
	case <-time.After(2 * time.Second):
		t.Fatal("other project did not progress")
	}
	s.handleAppMention(ctx, "T1", event, func() { acks++ })
	require.Equal(t, 2, acks)
	require.False(t, process())
	rows, err := r.InboundMessages(ctx, "default")
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, "failed", rows[0].Status)
	require.False(t, rows[0].Retryable)
	require.Empty(t, calls)
}

func TestSlackInboundRootOrdering(t *testing.T) {
	for _, kind := range []string{"mention", "channel", "im"} {
		t.Run(kind, func(t *testing.T) {
			p, _, env, ctx, project, calls := newSlackQueueFixture(t)
			s := stagedSlack(t, p, "one", "a", true)
			verifySlackFixture(t, s, "T1")
			s.installation.lease = "lease-one"
			r := p.channelMessageRouter
			now := time.Now().Add(time.Minute)
			r.inboundNow = func() time.Time { return now }
			process := func() bool { return r.processInbound(ctx, "one", "lease-one", s.resumeSlack) }
			send := func(ts, parent string) {
				t.Helper()
				acknowledged := false
				ack := func() { acknowledged = true }
				text := "<@U9> message " + ts
				if kind == "mention" {
					s.handleAppMention(ctx, "T1", slackevents.AppMentionEvent{User: "U1", Channel: "C1", TimeStamp: ts, ThreadTimeStamp: parent, Text: text}, ack)
				} else {
					ch := "C1"
					if kind == "im" {
						ch, text = "D1", "message "+ts
					}
					s.handleMessageEvent(ctx, "T1", slackevents.MessageEvent{User: "U1", Channel: ch, ChannelType: kind, TimeStamp: ts, ThreadTimeStamp: parent, Text: text}, ack)
				}
				require.True(t, acknowledged)
			}
			s.llmConfigRepo = slackMissingModel{env.LLMConfigs}
			send("10.01", "")
			require.True(t, process())
			rows, err := r.InboundMessages(ctx, project)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			require.Equal(t, "model selection failed", rows[0].Reason)
			require.NoError(t, env.LLMConfigs.Create(ctx, &models.LLMConfig{Name: "Test", Provider: models.ProviderTest, Model: "test", IsDefault: true}))
			s.llmConfigRepo = env.LLMConfigs
			send("11.01", "")
			send("12.01", "10.01")
			require.False(t, process(), "neither a later root nor an explicit reply may overtake the root")
			now = time.Unix(rows[0].Due, 0)
			require.True(t, process())
			select {
			case req := <-calls:
				require.Equal(t, "message 10.01", req.Message)
				require.Equal(t, "10.01", req.ReplyContext.SlackThreadTS)
			case <-time.After(2 * time.Second):
				t.Fatal("missing root delivery")
			}
			require.True(t, process())
			require.True(t, process())
			require.False(t, process())
			pending, err := env.ThreadInputs.ListPendingForChat(ctx, project)
			require.NoError(t, err)
			require.Len(t, pending, 2)
			require.Equal(t, "11.01", pending[0].SlackThreadTS)
			require.Equal(t, "10.01", pending[1].SlackThreadTS)
		})
	}
}
