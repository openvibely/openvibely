package service

import (
	"context"
	"encoding/json"
	"strconv"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
)

// Keep the wire format of Telegram retries created under migration 279.
type telegramRetryPayload struct {
	Message tgbotapi.Message
	Topic   int
}

func telegramPayload(m *tgbotapi.Message, topic int) ([]byte, error) {
	// Keep the input and bot-scoped file references, not unrelated chat history,
	// forwarded messages, temporary download URLs or bot credentials.
	input := tgbotapi.Message{
		MessageID: m.MessageID, From: &tgbotapi.User{ID: m.From.ID, UserName: m.From.UserName},
		Chat: &tgbotapi.Chat{ID: m.Chat.ID, Type: m.Chat.Type}, Text: m.Text, Caption: m.Caption,
		Entities: m.Entities, Photo: m.Photo, Document: m.Document, Audio: m.Audio,
		Video: m.Video, Voice: m.Voice, VideoNote: m.VideoNote, Sticker: m.Sticker,
	}
	return json.Marshal(telegramRetryPayload{Message: input, Topic: topic})
}

func (s *TelegramService) resumeTelegram(ctx context.Context, e channel.Event, payload []byte) bool {
	var input telegramRetryPayload
	id, err := strconv.Atoi(e.ID)
	if err != nil || id < 0 || strconv.Itoa(id) != e.ID || json.Unmarshal(payload, &input) != nil {
		failInbound(ctx, "invalid payload", true)
		return false
	}
	actor, ok := models.PrincipalFromContext(ctx)
	if s.installation == nil || s.bot == nil || !ok || e.Origin.Principal == "" || actor.UserID != e.Origin.Principal ||
		e.Kind != "message" || ctx.Value(botProjectKey{}) != e.Origin.Project || ctx.Value(botDeliveryKey{}) != e {
		failInbound(ctx, "invalid original admission", true)
		return false
	}
	lease, err := s.settingsRepo.Get(ctx, "lease")
	if err != nil || lease == "" || lease != e.Lease {
		failInbound(ctx, "provider unavailable", false)
		return false
	}
	m := &input.Message
	route, ok := s.telegramRoute(m, input.Topic)
	o := e.Origin
	if !ok || o.ConnectionID != route.connection || o.Provider != route.provider || o.Scope != route.scope || o.Account != route.account ||
		o.Sender != route.sender || o.Conversation != route.conversation || o.Parent != route.parent ||
		o.AdmissionTarget != route.target || o.TargetKind != route.kind || e.Route != route.target || e.TargetKind != route.kind {
		failInbound(ctx, "invalid payload", true)
		return false
	}
	switch command := m.Command(); command {
	case "start", "projects", "project":
		if !s.installationCommand(ctx, command) {
			failInbound(ctx, "command handoff failed", false)
			return false
		}
		return true
	}
	if !s.handleChatMessageUntilDurable(ctx, m) {
		failInbound(ctx, "chat handoff failed", false)
		return false
	}
	return true
}
