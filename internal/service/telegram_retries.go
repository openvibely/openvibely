package service

import (
	"context"
	"encoding/json"
	"strconv"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
)

type telegramRetryStore interface {
	QueueTelegramRetry(context.Context, channel.Event, []byte, string) error
	TelegramRetries(context.Context, string, string) ([]channel.TelegramRetry, error)
	FinishTelegramRetry(context.Context, string, string, channel.TelegramRetry, bool) error
}

type telegramFailureKey struct{}

// Only record a safe failure category, never raw provider errors or secrets.
func recordTelegramFailure(ctx context.Context, reason string) {
	if failures, ok := ctx.Value(telegramFailureKey{}).(chan string); ok {
		select {
		case failures <- reason:
		default:
		}
	}
}

func (s *TelegramService) tryTelegramHandoff(ctx context.Context, m *tgbotapi.Message) string {
	if m.IsCommand() {
		switch m.Command() {
		case "start", "projects", "project":
			if !s.installationCommand(ctx, m.Command()) {
				return "command handoff failed"
			}
			return ""
		}
	}
	failures := make(chan string, 1)
	if s.handleChatMessageUntilDurable(context.WithValue(ctx, telegramFailureKey{}, failures), m) {
		return ""
	}
	select {
	case reason := <-failures:
		return reason
	default:
		return "chat handoff failed"
	}
}

type telegramRetryPayload struct {
	Message tgbotapi.Message
	Topic   int
}

func (s *TelegramService) deferTelegramMessage(ctx context.Context, m *tgbotapi.Message, topic int, reason string) bool {
	store, ok := s.channelMessageRouter.connections.(telegramRetryStore)
	if !ok {
		return false
	}
	e := ctx.Value(botDeliveryKey{}).(channel.Event)
	// Keep the input and bot-scoped file references, not unrelated chat history,
	// forwarded messages, temporary download URLs or bot credentials.
	input := tgbotapi.Message{
		MessageID: m.MessageID, From: &tgbotapi.User{ID: m.From.ID, UserName: m.From.UserName},
		Chat: &tgbotapi.Chat{ID: m.Chat.ID, Type: m.Chat.Type}, Text: m.Text, Caption: m.Caption,
		Entities: m.Entities, Photo: m.Photo, Document: m.Document, Audio: m.Audio,
		Video: m.Video, Voice: m.Voice, VideoNote: m.VideoNote, Sticker: m.Sticker,
	}
	payload, err := json.Marshal(telegramRetryPayload{Message: input, Topic: topic})
	if err != nil {
		return false
	}
	if err := store.QueueTelegramRetry(ctx, e, payload, reason); err != nil {
		return false
	}
	applog.Infof("[telegram] queued retry connection=%s project=%s event=%s reason=%s", e.Origin.ConnectionID, e.Origin.Project, e.ID, reason)
	return true
}

// One worker per leased installation. Slow retries cannot block getUpdates.
func (s *TelegramService) runTelegramRetries(ctx context.Context, store telegramRetryStore, lease string, resume bool) {
	const interval = 30 * time.Second
	delay := interval
	if resume {
		delay = 0
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if err := s.retryTelegramBatch(ctx, store, lease); err != nil && ctx.Err() == nil {
				applog.Infof("[telegram] could not process retry queue connection=%s", s.installation.id)
			}
			timer.Reset(interval)
		}
	}
}

func (s *TelegramService) retryTelegramBatch(ctx context.Context, store telegramRetryStore, lease string) error {
	items, err := store.TelegramRetries(ctx, s.installation.id, lease)
	if err != nil {
		return err
	}
	for _, item := range items {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var input telegramRetryPayload
		id, err := strconv.Atoi(item.EventID)
		done := err == nil && item.Project != "" && json.Unmarshal(item.Payload, &input) == nil && s.routeTelegramUpdate(ctx, id, &input.Message, input.Topic, item.Project)
		if err := store.FinishTelegramRetry(ctx, s.installation.id, lease, item, done); err != nil {
			return err
		}
	}
	return nil
}
