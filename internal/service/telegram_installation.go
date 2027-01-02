package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	tgbotapi "github.com/go-telegram-bot-api/telegram-bot-api/v5"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/httpclient"
	"github.com/openvibely/openvibely/internal/persistence"
)

const telegramOffsetKey = "telegram_offset"

// Identity and bot are immutable for this generation. lifecycleMu protects poll state.
type telegramInstallation struct {
	id       string
	lastPoll time.Time
	err      error
}

var telegramTokenPattern = regexp.MustCompile(`^[1-9][0-9]*:[A-Za-z0-9_-]+$`)

// NewInstallation verifies a candidate without changing the working bot or consuming updates.
func (s *TelegramService) NewInstallation(ctx context.Context, settings persistence.SettingsStore) (*TelegramService, error) {
	if s == nil || settings == nil {
		return nil, channel.ErrUnavailable
	}
	id, err := settings.Get(ctx, "connection_id")
	if err != nil {
		return nil, err
	}
	token, err := settings.Get(ctx, TelegramSettingBotToken)
	if err != nil {
		return nil, err
	}
	if !telegramTokenPattern.MatchString(token) {
		return nil, channel.ErrAuthentication
	}
	client := s.installationClient
	if client == nil {
		client = httpclient.New(httpclient.MessagingPollTimeout)
	}
	safe := telegramHTTPClient{client: client, token: token, managed: true}
	bot, err := tgbotapi.NewBotAPIWithClient(token, tgbotapi.APIEndpoint, telegramPollClient{client: safe, ctx: ctx})
	if err != nil {
		return nil, telegramInstallationError(ctx, err)
	}
	if !bot.Self.IsBot || bot.Self.ID <= 0 || !strings.HasPrefix(token, strconv.FormatInt(bot.Self.ID, 10)+":") {
		return nil, channel.ErrAuthentication
	}
	bot.Client = safe
	// Copy dependencies explicitly. Never copy the prototype's locks, selection, previews,
	// credentials, legacy sender store, or lifecycle state.
	clone := NewTelegramPrototype(s.taskSvc, s.projectRepo, s.llmConfigRepo, s.taskRepo, s.execRepo, s.scheduleRepo, s.chatAttachmentRepo, s.llmSvc, s.workerSvc)
	clone.installation = &telegramInstallation{id: id}
	clone.bot, clone.settingsRepo = bot, settings
	clone.projectSvc, clone.githubProjectSvc = s.projectSvc, s.githubProjectSvc
	clone.memorySvc, clone.agentLibraryMaintenanceSvc = s.memorySvc, s.agentLibraryMaintenanceSvc
	clone.threadInputRepo, clone.agentRepo = s.threadInputRepo, s.agentRepo
	clone.alertSvc, clone.usageAnalyticsSvc, clone.upcomingSvc = s.alertSvc, s.usageAnalyticsSvc, s.upcomingSvc
	clone.channelMessageRouter, clone.emailStatus = s.channelMessageRouter, s.emailStatus
	clone.webhookRepo, clone.taskGoalSvc = s.webhookRepo, s.taskGoalSvc
	clone.automationGraphSvc, clone.automationDraftSvc, clone.automationCompiler = s.automationGraphSvc, s.automationDraftSvc, s.automationCompiler
	clone.chatBroadcaster, clone.executionStreamHub = s.chatBroadcaster, s.executionStreamHub
	clone.queuedTurnPromoter, clone.queuedTaskThreadPromoter = s.queuedTurnPromoter, s.queuedTaskThreadPromoter
	clone.channelChatRunner, clone.channelTaskRunner = s.channelChatRunner, s.channelTaskRunner
	clone.SetStartGate(s.startAllowed)
	return clone, nil
}

func (s *TelegramService) VerifyInstallation(ctx context.Context) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	if s.installation == nil || s.bot == nil {
		return "", "", channel.ErrUnavailable
	}
	channel.CaptureProfile(ctx, s.bot.Self.UserName, "")
	return "telegram", strconv.FormatInt(s.bot.Self.ID, 10), nil
}

func (s *TelegramService) StartInstallation() error {
	return s.StartInstallationContext(context.Background())
}

func (s *TelegramService) StartInstallationContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.installation == nil || s.installation.id == "" || s.channelMessageRouter == nil {
		return channel.ErrUnavailable
	}
	s.lifecycleOpMu.Lock()
	defer s.lifecycleOpMu.Unlock()
	s.startLocked(ctx)
	if !s.IsRunning() {
		if err := s.InstallationError(); err != nil {
			return err
		}
		return channel.ErrUnavailable
	}
	return nil
}
func (s *TelegramService) StopInstallation() { s.StopAndWait() }
func (s *TelegramService) InstallationError() error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	return s.installation.err
}
func (s *TelegramService) LastTelegramPoll() time.Time {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	return s.installation.lastPoll
}

func telegramInstallationError(ctx context.Context, err error) error {
	var api *tgbotapi.Error
	if errors.As(err, &api) {
		switch api.Code {
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return channel.ErrAuthentication
		case http.StatusTooManyRequests:
			return botRequestRetryAfter(ctx, time.Duration(api.RetryAfter)*time.Second)
		}
	}
	return botLookupError(err)
}

func (s *TelegramService) telegramBotWithContext(ctx context.Context) *tgbotapi.BotAPI {
	bot := *s.bot
	bot.Client = telegramPollClient{client: bot.Client, ctx: ctx}
	return &bot
}

// v5.5.1 predates forum topics. Decode the native topic alongside its Message
// instead of silently replying to the main group.
type telegramNativeUpdate struct {
	ID      int `json:"update_id"`
	Message *struct {
		tgbotapi.Message
		Topic int `json:"message_thread_id"`
	} `json:"message"`
}

func (s *TelegramService) pollInstallation(ctx context.Context) error {
	lease, err := s.settingsRepo.Get(ctx, "lease")
	if err != nil || lease == "" || s.installation.id == "" {
		return channel.ErrConflict
	}
	raw, err := s.settingsRepo.Get(ctx, telegramOffsetKey)
	if err != nil {
		return err
	}
	offset := 0
	if raw != "" {
		offset, err = strconv.Atoi(raw)
		if err != nil || offset < 0 {
			return channel.ErrTerminal
		}
	}
	workerCtx, cancel := context.WithCancel(ctx)
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		s.channelMessageRouter.runInbound(workerCtx, s.installation.id, lease, s.resumeTelegram)
	}()
	defer func() { cancel(); <-stopped }()
	return s.pollTelegramUpdates(ctx, offset)
}

func (s *TelegramService) pollTelegramUpdates(ctx context.Context, offset int) error {
	bot := s.telegramBotWithContext(ctx)
	for ctx.Err() == nil {
		res, err := bot.MakeRequest("getUpdates", tgbotapi.Params{"offset": strconv.Itoa(offset), "timeout": "30", "allowed_updates": `["message"]`})
		if err != nil {
			return telegramInstallationError(ctx, err)
		}
		var updates []telegramNativeUpdate
		if json.Unmarshal(res.Result, &updates) != nil {
			return channel.ErrUnavailable
		}
		for _, u := range updates {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if u.ID < offset {
				continue
			}
			if u.Message != nil && !s.receiveInstallationUpdate(ctx, u.ID, &u.Message.Message, u.Message.Topic) {
				return channel.ErrUnavailable
			}
			// A higher offset acknowledges every earlier update to Telegram. Advance
			// only after each project accepted, rejected or durably queued the event.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := s.settingsRepo.Set(ctx, telegramOffsetKey, strconv.Itoa(u.ID+1)); err != nil {
				return err
			}
			offset = u.ID + 1
		}
		s.lifecycleMu.Lock()
		s.installation.lastPoll = time.Now()
		s.lifecycleMu.Unlock()
	}
	return ctx.Err()
}

func (s *TelegramService) receiveInstallationUpdate(ctx context.Context, id int, m *tgbotapi.Message, topic int) bool {
	event, ok := s.telegramRoute(m, topic)
	if !ok {
		return true
	}
	lease, err := s.settingsRepo.Get(ctx, "lease")
	if err != nil || lease == "" || s.installation.id == "" {
		return false
	}
	event.id, event.lease = strconv.Itoa(id), lease
	event.payload, err = telegramPayload(m, topic)
	if err != nil {
		return false
	}
	managed, done := s.channelMessageRouter.receiveBot(ctx, event, nil, nil)
	return managed && done
}

// Apply the same numeric identity and topic rules at intake and replay.
func (s *TelegramService) telegramRoute(m *tgbotapi.Message, topic int) (botMessage, bool) {
	if m == nil || m.Chat == nil || m.From == nil || m.From.IsBot || m.From.ID <= 0 || m.SenderChat != nil || topic < 0 {
		return botMessage{}, false
	}
	switch m.Chat.Type {
	case "private":
		if m.Chat.ID != m.From.ID || topic != 0 {
			return botMessage{}, false
		}
	case "group":
		if m.Chat.ID >= 0 || topic != 0 {
			return botMessage{}, false
		}
	case "supergroup":
		if m.Chat.ID >= 0 {
			return botMessage{}, false
		}
	default:
		return botMessage{}, false
	}
	fileID, _, _, _ := extractTelegramAttachment(m)
	if m.Text == "" && m.Caption == "" && fileID == "" {
		return botMessage{}, false
	}
	// Command() slices Text using the provider-supplied entity length.
	if m.IsCommand() && (m.Entities[0].Length < 2 || m.Entities[0].Length > len(m.Text) || m.Text[0] != '/') {
		return botMessage{}, false
	}
	chat := strconv.FormatInt(m.Chat.ID, 10)
	thread := threadIDString(topic)
	event := botMessage{
		provider: "telegram", scope: "telegram", account: strconv.FormatInt(s.bot.Self.ID, 10),
		connection: s.installation.id, sender: strconv.FormatInt(m.From.ID, 10),
		conversation: chat, parent: thread, thread: thread, kind: "chat", target: chat,
	}
	if topic > 0 {
		event.target += ":" + thread
	}
	return event, true
}

func telegramDestination(chat, topic string) (int64, int, error) {
	id, err := strconv.ParseInt(chat, 10, 64)
	if err != nil || id == 0 || strconv.FormatInt(id, 10) != chat {
		return 0, 0, channel.ErrUnavailable
	}
	if topic == "" {
		return id, 0, nil
	}
	thread, err := strconv.ParseInt(topic, 10, 32)
	if err != nil || thread <= 0 || strconv.FormatInt(thread, 10) != topic || id > 0 {
		return 0, 0, channel.ErrUnavailable
	}
	return id, int(thread), nil
}

func (s *TelegramService) ValidateMember(ctx context.Context, field, id string) error {
	chat, topic, hasTopic := strings.Cut(id, ":")
	chatID, _, err := telegramDestination(chat, topic)
	if err != nil || hasTopic && topic == "" || s.installation == nil {
		return channel.ErrUnavailable
	}
	switch field {
	case "inbound.sender", "inbound.user":
		if chatID <= 0 || chatID == s.bot.Self.ID {
			return channel.ErrUnavailable
		}
	case "inbound.chat":
		if chatID >= 0 {
			return channel.ErrUnavailable
		}
	case "outbound.chat":
	default:
		return channel.ErrUnavailable
	}
	bot := s.telegramBotWithContext(ctx)
	res, err := bot.MakeRequest("getChat", tgbotapi.Params{"chat_id": chat})
	if err != nil {
		return botLookupError(err)
	}
	var info struct {
		tgbotapi.Chat
		Forum bool `json:"is_forum"`
	}
	if json.Unmarshal(res.Result, &info) != nil || info.ID != chatID {
		return channel.ErrUnavailable
	}
	if info.Type == "private" && chatID > 0 {
		channel.CaptureProfile(ctx, info.UserName, strings.TrimSpace(info.FirstName+" "+info.LastName))
		return nil
	}
	if chatID > 0 || (info.Type != "group" && info.Type != "supergroup" && !(field == "outbound.chat" && info.Type == "channel")) || hasTopic && !info.Forum {
		return channel.ErrUnavailable
	}
	member, err := bot.GetChatMember(tgbotapi.GetChatMemberConfig{ChatConfigWithUser: tgbotapi.ChatConfigWithUser{ChatID: chatID, UserID: bot.Self.ID}})
	if err != nil || member.User == nil || member.User.ID != bot.Self.ID {
		return botLookupError(err)
	}
	switch member.Status {
	case "member", "administrator", "creator":
		channel.CaptureProfile(ctx, "", info.Title)
		return nil
	}
	return channel.ErrUnavailable
}

func (s *TelegramService) DeliverInstallation(ctx context.Context, a channel.Action) error {
	scope, account, err := s.VerifyInstallation(ctx)
	o := a.Origin
	if err != nil || o.Scope != scope || o.Account != account || o.Provider != "telegram" || o.ConnectionID == "" || o.ConnectionID != s.installation.id || a.Kind != "chat" || strings.TrimSpace(a.Body) == "" || len(a.Media) > 0 {
		return channel.ErrUnavailable
	}
	switch a.Operation {
	case "send":
	case "reply", "ack":
		if a.Target != o.Conversation || a.Thread != o.Parent || a.Operation == "reply" && !a.IsOriginalReply() && !s.IsSendResponsesEnabled(ctx) {
			return channel.ErrUnavailable
		}
	default:
		return channel.ErrUnavailable
	}
	chatID, thread, err := telegramDestination(a.Target, a.Thread)
	if err != nil {
		return err
	}
	// Bind cancellation to this delivery only, even when the poller is active.
	sender := &TelegramService{bot: s.telegramBotWithContext(ctx), settingsRepo: s.settingsRepo}
	// A resumed message already used the chunked fallback. Trying rich delivery
	// again would send the entire original message, including accepted parts.
	if a.Progress.NextPart == 0 {
		var sent bool
		sent, err = sender.sendRichMessageToTarget(ctx, chatID, thread, a.Body)
		if sent {
			return nil
		}
	}
	var accepted, total int
	if err == nil || isTelegramRichFallbackError(err) {
		accepted, total, err = sender.sendLegacyChunks(ctx, chatID, thread, a.Body, a.Progress.NextPart)
		if err == nil {
			return nil
		}
	}
	var api *tgbotapi.Error
	status := 0
	if errors.As(err, &api) {
		status = api.Code
	}
	if retry, ok := telegramInstallationError(ctx, err).(channel.RetryAfter); ok {
		if accepted > 0 {
			return partialBotDelivery{nextPart: accepted, totalParts: total, delay: retry.Delay}
		}
		return retry
	}
	return chunkedPostFailure(status, accepted, total)
}

func (s *TelegramService) installationCommand(ctx context.Context, command string) bool {
	e, ok := ctx.Value(botDeliveryKey{}).(channel.Event)
	if !ok || s.projectRepo == nil {
		return false
	}
	o := e.Origin
	projects, err := s.projectRepo.List(ctx)
	if err != nil {
		return false
	}
	for _, p := range projects {
		if p.ID != o.Project {
			continue
		}
		text := "This bot is assigned to " + p.Name + ". Manage project assignments in Channels."
		if command == "start" {
			text = "Welcome to OpenVibely! Send a message to ask a question or create a task.\n\n" + text
		}
		r := s.channelMessageRouter
		db, ok := r.connections.(interface {
			QueueBotNotice(context.Context, persistence.Tx, channel.Action) (string, error)
		})
		if !ok {
			return false
		}
		_, err := r.acceptBot(ctx, e, "notice", func(tx persistence.Tx) (string, error) {
			return db.QueueBotNotice(ctx, tx, channel.Action{Origin: o, Operation: "reply", Kind: o.TargetKind, Target: o.Conversation, Thread: o.Parent, Body: text})
		})
		return err == nil
	}
	return false
}

// Drafts leave OpenVibely before the durable reply is authorized. Check
// participants and the bot's current reply policy on every streamed update.
func (r *ChannelMessageRouter) canPreviewTelegram(ctx context.Context, exec string, o channel.Origin, text string) bool {
	db, ok := r.connections.(interface {
		AllowBotDraft(context.Context, channel.Action) error
	})
	if !ok || r.steeringInputs != nil && CheckSteeringParticipants(ctx, r.steeringInputs, exec) != nil {
		return false
	}
	return db.AllowBotDraft(ctx, channel.Action{Origin: o, ExecutionID: exec, Operation: "reply", Kind: "chat", Target: o.Conversation, Body: text}) == nil
}

// A temporary private draft cannot be mistaken for a completed delivery.
// Keep the actual response in the durable queue, including after a restart.
func (r *ChannelMessageRouter) previewTelegram(ctx context.Context, o channel.Origin, exec string) {
	if r.manager == nil {
		return
	}
	chat, err := strconv.ParseInt(o.Conversation, 10, 64)
	if err != nil || chat <= 0 || o.Parent != "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), telegramProcessTimeout)
	defer cancel()
	_ = r.manager.WithBot(ctx, o, func(ctx context.Context, rt channel.Runtime) error {
		b, ok := rt.(*botRuntime)
		if !ok || !b.responses {
			return nil
		}
		s, ok := b.botInstallation.(*TelegramService)
		if !ok || s.execRepo == nil {
			return nil
		}
		draft := newTelegramRichDraftID()
		rich := s.IsRichMessagesV2Enabled(ctx)
		stream, stop := context.WithCancel(ctx)
		defer stop()
		s.streamTelegramExecutionOutput(stream, exec, nil, func(text string, terminal bool) bool {
			if terminal || !r.canPreviewTelegram(stream, exec, o, text) {
				stop()
				return false
			}
			params := tgbotapi.Params{"chat_id": o.Conversation, "draft_id": strconv.Itoa(draft)}
			bot := s.telegramBotWithContext(stream)
			if rich {
				if err := params.AddInterface("rich_message", telegramRichMarkdownPayload(text)); err != nil {
					stop()
					return false
				}
				_, err := bot.MakeRequest("sendRichMessageDraft", params)
				if err == nil {
					return true
				}
				if !isTelegramRichFallbackError(err) {
					stop()
					return false
				}
				rich = false
				delete(params, "rich_message")
				return false
			}
			params["text"] = telegramStreamingDisplay(text, false)
			if _, err := bot.MakeRequest("sendMessageDraft", params); err != nil {
				stop()
				return false
			}
			return true
		})
		return nil
	})
}
