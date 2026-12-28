package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"

	"github.com/bwmarrin/discordgo"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
)

func reportDiscordIntakeFailure(id string) {
	// The Gateway provides neither a per-event nack nor guaranteed replay.
	applog.Infof("[discord] durable intake unconfirmed for event=%s, gateway message may be lost", id)
}

// discordgo ordinarily spawns one goroutine per callback. Sequence admission
// per conversation before concurrent membership lookups can reorder it. The
// synchronous Gateway handler itself must never wait on REST or database I/O.
func (s *DiscordService) discordGatewayHandler(ctx context.Context, ready <-chan struct{}) func(*discordgo.Session, *discordgo.MessageCreate) {
	var mu sync.Mutex
	tails := make(map[string]chan struct{})
	return func(sess *discordgo.Session, msg *discordgo.MessageCreate) {
		if msg == nil || msg.Message == nil || !discordID(msg.ChannelID) || !discordID(msg.ID) {
			return
		}
		id := msg.ChannelID
		done := make(chan struct{})
		mu.Lock()
		var previous <-chan struct{} = tails[id]
		if previous == nil {
			previous = ready
		}
		tails[id] = done
		mu.Unlock()
		go func() {
			defer func() {
				mu.Lock()
				if tails[id] == done {
					delete(tails, id)
				}
				close(done)
				mu.Unlock()
			}()
			select {
			case <-ctx.Done():
				reportDiscordIntakeFailure(msg.ID)
			case <-previous:
				s.handleMessageCreate(ctx, sess, msg)
			}
		}()
	}
}

func (s *DiscordService) resumeDiscord(ctx context.Context, e channel.Event, payload []byte) bool {
	var msg discordIncomingMessage
	o := e.Origin
	actor, ok := models.PrincipalFromContext(ctx)
	if !s.matchesDiscordAccount(o) || !ok || actor.UserID == "" || actor.UserID != o.Principal ||
		e.Lease == "" || e.Lease != s.installation.lease || ctx.Value(botDeliveryKey{}) != e ||
		o.Project == "" || ctx.Value(botProjectKey{}) != o.Project ||
		json.Unmarshal(payload, &msg) != nil || !msg.matchesDiscordEvent(e) {
		failInbound(ctx, "invalid payload", true)
		return false
	}
	if !s.IsRunning() {
		failInbound(ctx, "provider unavailable", false)
		return false
	}
	kind, target, guild, err := s.verifyDiscordConversation(ctx, msg.ChannelID, msg.UserID)
	if err != nil {
		if errors.Is(err, channel.ErrUnavailable) {
			failInbound(ctx, "original access revoked", true)
		} else {
			failInbound(ctx, "provider unavailable", false)
		}
		return false
	}
	if kind != o.TargetKind || target != o.AdmissionTarget || guild != msg.GuildID {
		failInbound(ctx, "invalid original admission", true)
		return false
	}
	if !s.discordHandoffReady() {
		failInbound(ctx, "chat handoff failed", false)
		return false
	}
	if len(msg.Attachments) > 0 && !s.restoreDiscordAttachments(ctx, msg) {
		return false
	}
	if ctx.Err() != nil {
		return false
	}
	handed := false
	s.ingestDiscordMessage(ctx, msg, func() { handed = true })
	if !handed {
		failInbound(ctx, "chat handoff failed", false)
	}
	return handed
}

func (msg discordIncomingMessage) matchesDiscordEvent(e channel.Event) bool {
	o := e.Origin
	if e.Kind != "message" || msg.Source != "discord" || msg.BotID != o.Account || msg.UserID == msg.BotID || !discordID(msg.UserID) || msg.UserID != o.Sender ||
		!discordID(msg.MessageID) || msg.MessageID != e.ID || e.ID != o.Parent || !discordID(msg.ChannelID) || msg.ChannelID != o.Conversation ||
		msg.IsDM != (msg.GuildID == "") || strings.TrimSpace(msg.Text) == "" || e.Route != o.AdmissionTarget || e.TargetKind != o.TargetKind {
		return false
	}
	if msg.IsDM {
		return o.TargetKind == "user" && o.AdmissionTarget == msg.UserID && msg.ThreadID == "" && msg.ParentChannelID == ""
	}
	if !discordID(msg.GuildID) || o.TargetKind != "channel" {
		return false
	}
	if o.AdmissionTarget == msg.ChannelID {
		return msg.ParentChannelID == "" && msg.ThreadID == ""
	}
	return msg.ThreadID == msg.ChannelID && msg.ParentChannelID == o.AdmissionTarget
}

// Signed CDN links expire and carry access credentials. Resolve only the
// original attachment IDs on the original bot, never replay edited text.
func (s *DiscordService) restoreDiscordAttachments(ctx context.Context, msg discordIncomingMessage) bool {
	sess := s.discordSession()
	if sess == nil {
		failInbound(ctx, "provider unavailable", false)
		return false
	}
	if len(msg.Attachments) > discordMaxFilesPerMsg {
		failInbound(ctx, "invalid payload", true)
		return false
	}
	current, err := sess.ChannelMessage(msg.ChannelID, msg.MessageID, discordgo.WithContext(ctx))
	if err != nil {
		failInbound(ctx, "attachment download failed", errors.Is(discordLookupError(err), channel.ErrUnavailable))
		return false
	}
	if current == nil || current.ID != msg.MessageID || current.ChannelID != msg.ChannelID || current.GuildID != "" && current.GuildID != msg.GuildID ||
		current.WebhookID != "" || current.Author == nil || current.Author.Bot || current.Author.ID != msg.UserID {
		failInbound(ctx, "invalid original admission", true)
		return false
	}
	for i, original := range msg.Attachments {
		if !discordID(original.ID) || original.Size < 0 || original.Size > discordMaxFileSize {
			failInbound(ctx, "invalid payload", true)
			return false
		}
		for _, file := range current.Attachments {
			if file != nil && file.ID == original.ID && file.Size == original.Size {
				msg.Attachments[i].URL, msg.Attachments[i].ProxyURL = file.URL, file.ProxyURL
				break
			}
		}
		if len(discordAttachmentDownloadURLs(msg.Attachments[i])) == 0 {
			failInbound(ctx, "attachment download failed", true)
			return false
		}
	}
	return true
}
