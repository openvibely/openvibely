package service

import (
	"sync/atomic"
	"testing"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/stretchr/testify/require"
)

func TestLocalPausedChannelsDoNotStart(t *testing.T) {
	// Deliberately omit repositories and credentials: a paused startup or reload
	// must return before looking them up or making any network requests.
	gate := func() bool { return false }
	slack := &SlackService{}
	slack.SetStartGate(gate)
	require.NoError(t, slack.Start())
	require.NoError(t, slack.ReloadFromSettings(t.Context()))
	discord := &DiscordService{}
	discord.SetStartGate(gate)
	require.NoError(t, discord.Start())
	email := &EmailService{}
	email.SetStartGate(gate)
	require.False(t, email.startAllowed())
	telegram := &TelegramService{}
	telegram.SetStartGate(gate)
	telegram.Start()
	require.False(t, telegram.IsRunning())
}

func TestLocalTelegramPauseDrainsPollBeforeResume(t *testing.T) {
	client := &telegramStubClient{blockUpdates: make(chan struct{})}
	bot, err := tgbotapi.NewBotAPIWithClient("test-token", tgbotapi.APIEndpoint, client)
	require.NoError(t, err)
	svc := &TelegramService{bot: bot}
	defer func() { client.unblock(); svc.StopAndWait() }()
	svc.Start()
	require.Eventually(t, func() bool { return atomic.LoadInt32(&client.activeUpdates) == 1 }, time.Second, time.Millisecond)
	done := make(chan struct{})
	go func() { svc.StopAndWait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("pause did not cancel the active poll")
	}
	require.False(t, svc.IsRunning())
	require.EqualValues(t, 0, atomic.LoadInt32(&client.activeUpdates), "pause must wait for the cancelled poll to exit")
	// Leave the stub blocked: both stopping and restarting must work through
	// the polling context, without manually completing the old request.
	svc.Start()
	require.True(t, svc.IsRunning())
	require.Eventually(t, func() bool { return atomic.LoadInt32(&client.activeUpdates) == 1 }, time.Second, time.Millisecond)
	require.EqualValues(t, 1, atomic.LoadInt32(&client.maxActiveUpdates))
}
