package service

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/persistence"
)

// One installation belongs to a single credential revision. The manager owns
// reconnects, so an SDK reconnect can never revive a retired listener.
type discordInstallation struct {
	id, account, lease string
	open               func(*discordgo.Session) error
}

// NewInstallation shares only wired application dependencies. In particular it
// never copies mutexes, active-project selections, legacy grants or a session.
func (s *DiscordService) NewInstallation(ctx context.Context, settings persistence.SettingsStore) (*DiscordService, error) {
	if s == nil || settings == nil || s.installation != nil {
		return nil, channel.ErrUnavailable
	}
	id, err := settings.Get(ctx, "connection_id")
	if err != nil {
		return nil, err
	}
	clone := NewDiscordService(settings, s.projectRepo, s.llmConfigRepo, s.taskRepo, s.execRepo, s.scheduleRepo, s.taskSvc, s.llmSvc, s.workerSvc, nil, s.discordTaskContextRepo)
	clone.installation = &discordInstallation{id: id, open: (*discordgo.Session).Open}
	clone.projectSvc, clone.githubProjectSvc, clone.memorySvc = s.projectSvc, s.githubProjectSvc, s.memorySvc
	clone.agentLibraryMaintenanceSvc = s.agentLibraryMaintenanceSvc
	clone.taskGoalSvc, clone.automationGraphSvc = s.taskGoalSvc, s.automationGraphSvc
	clone.SetAutomationTemplateUpdateServices(s.automationDraftSvc, s.automationCompiler)
	clone.threadInputRepo, clone.chatAttachmentRepo, clone.agentRepo = s.threadInputRepo, s.chatAttachmentRepo, s.agentRepo
	clone.alertSvc, clone.usageAnalyticsSvc, clone.upcomingSvc = s.alertSvc, s.usageAnalyticsSvc, s.upcomingSvc
	clone.emailStatus, clone.webhookRepo = s.emailStatus, s.webhookRepo
	clone.chatBroadcaster, clone.executionStreamHub = s.chatBroadcaster, s.executionStreamHub
	clone.queuedTurnPromoter, clone.queuedTaskThreadPromoter = s.queuedTurnPromoter, s.queuedTaskThreadPromoter
	clone.channelChatRunner, clone.channelTaskRunner = s.channelChatRunner, s.channelTaskRunner
	clone.channelMessageRouter, clone.uploadsDir, clone.httpClient = s.channelMessageRouter, s.uploadsDir, s.httpClient
	return clone, nil
}

func discordID(id string) bool {
	n, err := strconv.ParseUint(id, 10, 64)
	return err == nil && n != 0 && strconv.FormatUint(n, 10) == id
}

func (s *DiscordService) VerifyInstallation(ctx context.Context) (string, string, error) {
	if s.installation == nil {
		return "", "", channel.ErrUnavailable
	}
	token := strings.TrimSpace(s.getSetting(ctx, DiscordSettingBotToken))
	if token == "" {
		return "", "", channel.ErrAuthentication
	}
	expected, err := s.settingsRepo.Get(ctx, DiscordSettingBotUserID)
	if err != nil {
		return "", "", channel.ErrUnavailable
	}
	sess, err := discordgo.New("Bot " + token)
	if err != nil {
		return "", "", channel.ErrAuthentication
	}
	if s.httpClient != nil {
		sess.Client = s.httpClient
	}
	sess.Client = managedBotClient(sess.Client)
	sess.ShouldReconnectOnError = false
	sess.ShouldRetryOnRateLimit = false
	sess.MaxRestRetries = 0
	sess.Identify.Intents = discordgo.IntentsGuildMessages | discordgo.IntentsDirectMessages | discordgo.IntentsMessageContent
	user, err := sess.User("@me", discordgo.WithContext(ctx))
	if err != nil {
		var rest *discordgo.RESTError
		if errors.As(err, &rest) && rest.Response != nil && (rest.Response.StatusCode == http.StatusUnauthorized || rest.Response.StatusCode == http.StatusForbidden) {
			return "", "", channel.ErrAuthentication
		}
		return "", "", discordReadError(err)
	}
	if user == nil || !user.Bot || !discordID(user.ID) || expected != "" && expected != user.ID {
		return "", "", channel.ErrAuthentication
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if ctx.Err() != nil || s.ctx != nil || s.installation.account != "" && s.installation.account != user.ID {
		return "", "", channel.ErrConflict
	}
	if err := s.saveBotIdentity(ctx, token, user.ID); err != nil {
		return "", "", channel.ErrConflict
	}
	s.session = sess
	channel.CaptureProfile(ctx, user.Username, "")
	s.installation.account = user.ID
	return "discord", user.ID, nil
}

func discordReadError(err error) error {
	var limit *discordgo.RateLimitError
	if errors.As(err, &limit) && limit.RateLimit != nil && limit.TooManyRequests != nil {
		return botRetryAfter(limit.RetryAfter)
	}
	return botLookupError(err)
}

// Only definitive provider denials should consume a receipt. A failed
// transport or throttled lookup may succeed on a later retry.
func discordLookupError(err error) error {
	if err == nil {
		return channel.ErrUnavailable
	}
	var rest *discordgo.RESTError
	if errors.As(err, &rest) && rest.Response != nil {
		switch rest.Response.StatusCode {
		case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
			return channel.ErrUnavailable
		case http.StatusUnauthorized:
			// Block sends until reconnect without discarding pending intake.
			return channel.ErrAuthentication
		}
	}
	if delay := discordReadError(err); delay != channel.ErrUnavailable {
		return delay
	}
	// No message was sent. Use the queue default delay for transport errors.
	return channel.RetryAfter{}
}

func (s *DiscordService) recordDiscordDenial(ctx context.Context, id string) {
	if s.channelMessageRouter != nil && s.installation != nil && s.installation.lease != "" {
		if db, ok := s.channelMessageRouter.connections.(botStore); ok {
			if _, err := db.BotEvent(persistence.WithServerMaintenance(ctx), s.installation.id, id, s.installation.lease, nil); err == nil {
				return
			}
		}
	}
	reportDiscordIntakeFailure(id)
}

func (s *DiscordService) StartInstallation() error {
	return s.StartInstallationContext(context.Background())
}

func (s *DiscordService) StartInstallationContext(parent context.Context) error {
	s.mu.Lock()
	if s.installation == nil || s.session == nil || s.installation.id == "" || s.installation.account == "" {
		s.mu.Unlock()
		return channel.ErrUnavailable
	}
	if s.ctx != nil {
		s.mu.Unlock()
		return channel.ErrConflict
	}
	ctx, cancel := context.WithCancel(parent)
	lease := s.getSetting(ctx, "lease")
	if lease == "" || ctx.Err() != nil {
		cancel()
		s.mu.Unlock()
		return channel.ErrConflict
	}
	s.ctx, s.cancel = ctx, cancel
	s.installation.lease = lease
	sess := s.session
	account := s.installation.account
	ready := make(chan struct{})
	sess.SyncEvents = true
	sess.AddHandler(s.discordGatewayHandler(ctx, ready))
	sess.AddHandler(func(_ *discordgo.Session, _ *discordgo.Disconnect) { cancel() })
	s.mu.Unlock()
	// discordgo.Open waits for HELLO and READY without a read deadline.
	// Abort a stalled handshake by closing the underlying socket on timeout.
	opening, stop := context.WithTimeout(ctx, 30*time.Second)
	defer stop()
	dialer := *sess.Dialer
	var detach func() bool
	dialer.NetDialContext = func(_ context.Context, network, address string) (net.Conn, error) {
		conn, err := (&net.Dialer{}).DialContext(opening, network, address)
		if err == nil {
			detach = context.AfterFunc(opening, func() { _ = conn.Close() })
		}
		return conn, err
	}
	sess.Dialer = &dialer
	err := s.installation.open(sess)
	if detach != nil {
		detach()
	}
	if err != nil {
		cancel()
		return discordReadError(err)
	}
	sess.State.RLock()
	user := sess.State.User
	verified := user != nil && user.Bot && user.ID == account
	sess.State.RUnlock()
	s.mu.Lock()
	if !verified || opening.Err() != nil || s.session != sess {
		s.mu.Unlock()
		cancel()
		_ = sess.Close()
		return channel.ErrTerminal
	}
	s.running = true
	if s.channelMessageRouter != nil {
		go s.channelMessageRouter.runInbound(ctx, s.installation.id, lease, s.resumeDiscord)
	}
	close(ready)
	s.mu.Unlock()
	return nil
}

func (s *DiscordService) StopInstallation() {
	if s.installation == nil {
		return
	}
	s.mu.Lock()
	if s.cancel != nil {
		s.cancel()
	}
	sess, running := s.session, s.running
	s.session, s.running = nil, false
	s.mu.Unlock()
	if running && sess != nil {
		_ = sess.Close()
	}
}

func (s *DiscordService) discordSession() *discordgo.Session {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.installation == nil || s.ctx != nil && s.ctx.Err() != nil {
		return nil
	}
	return s.session
}

func (s *DiscordService) DiscordDMRecipient(ctx context.Context, id string) (string, error) {
	if !discordID(id) {
		return "", channel.ErrUnavailable
	}
	return (DiscordThreadLookup{Session: s.discordSession()}).DiscordDMRecipient(ctx, id)
}

func (s *DiscordService) DiscordThreadParent(ctx context.Context, id string) (string, error) {
	if !discordID(id) {
		return "", channel.ErrUnavailable
	}
	th, err := discordChannel(ctx, s.discordSession(), id)
	if err != nil {
		return "", err
	}
	if !th.IsThread() || !discordID(th.GuildID) || !discordID(th.ParentID) {
		return "", channel.ErrUnavailable
	}
	parent, err := discordChannel(ctx, s.discordSession(), th.ParentID)
	if err != nil {
		return "", err
	}
	if !discordGuildChannel(parent) || parent.GuildID != th.GuildID {
		return "", channel.ErrUnavailable
	}
	return th.ParentID, nil
}

func discordChannel(ctx context.Context, sess *discordgo.Session, id string) (*discordgo.Channel, error) {
	if sess == nil || !discordID(id) {
		return nil, channel.ErrUnavailable
	}
	ch, err := sess.Channel(id, discordgo.WithContext(ctx))
	if err != nil || ch == nil || ch.ID != id {
		return nil, discordLookupError(err)
	}
	return ch, nil
}

func discordGuildChannel(ch *discordgo.Channel) bool {
	switch ch.Type {
	case discordgo.ChannelTypeGuildText, discordgo.ChannelTypeGuildNews, discordgo.ChannelTypeGuildVoice, discordgo.ChannelTypeGuildStageVoice, discordgo.ChannelTypeGuildForum, discordgo.ChannelTypeGuildMedia:
		return discordID(ch.GuildID)
	}
	return false
}

func discordGuildMember(ctx context.Context, sess *discordgo.Session, guild, user string) error {
	if sess == nil || !discordID(guild) || !discordID(user) {
		return channel.ErrUnavailable
	}
	// discordgo.GuildMember overwrites GuildID and dereferences a nil member
	// on a malformed response. Validate the original provider payload instead.
	raw, err := sess.RequestWithBucketID(http.MethodGet, discordgo.EndpointGuildMember(guild, user), nil, discordgo.EndpointGuildMember(guild, ""), discordgo.WithContext(ctx))
	var m discordgo.Member
	if err != nil || json.Unmarshal(raw, &m) != nil || m.User == nil || m.User.ID != user || m.User.Bot || m.Pending || m.GuildID != "" && m.GuildID != guild {
		return discordLookupError(err)
	}
	channel.CaptureProfile(ctx, m.User.Username, m.User.GlobalName)
	return nil
}

// User IDs are global, but a directory entry must belong to a guild this bot
// can currently access. A successful users/{id} lookup alone proves neither.
func (s *DiscordService) ValidateMember(ctx context.Context, field, id string) error {
	sess := s.discordSession()
	if sess == nil || !discordID(id) {
		return channel.ErrUnavailable
	}
	switch field {
	case "inbound.channel", "outbound.channel":
		ch, err := discordChannel(ctx, sess, id)
		if err != nil {
			return err
		}
		if !discordGuildChannel(ch) {
			return channel.ErrUnavailable
		}
		channel.CaptureProfile(ctx, "", ch.Name)
		return nil
	case "inbound.sender", "inbound.user", "outbound.user":
		after := ""
		for ctx.Err() == nil {
			guilds, err := sess.UserGuilds(200, "", after, false, discordgo.WithContext(ctx))
			if err != nil {
				return discordLookupError(err)
			}
			prev := after
			for _, g := range guilds {
				if g == nil || !discordID(g.ID) {
					return channel.ErrUnavailable
				}
				if err := discordGuildMember(ctx, sess, g.ID, id); err == nil {
					return nil
				} else if err != channel.ErrUnavailable {
					return err
				}
				after = g.ID
			}
			if len(guilds) < 200 || prev == after {
				break
			}
		}
	}
	return channel.ErrUnavailable
}

func discordDMMatches(ch *discordgo.Channel, user string) bool {
	return ch != nil && discordID(ch.ID) && ch.Type == discordgo.ChannelTypeDM && ch.GuildID == "" && len(ch.Recipients) == 1 && ch.Recipients[0] != nil && ch.Recipients[0].ID == user && !ch.Recipients[0].Bot
}

// A category is not the admission channel. Only a native thread inherits the
// parent channel gate, and its own channel ID remains the reply conversation.
func (s *DiscordService) verifyDiscordConversation(ctx context.Context, id, user string) (kind, target, guild string, err error) {
	sess := s.discordSession()
	ch, err := discordChannel(ctx, sess, id)
	if err != nil {
		return "", "", "", err
	}
	if !discordID(user) {
		return "", "", "", channel.ErrUnavailable
	}
	if discordDMMatches(ch, user) {
		return "user", user, "", s.ValidateMember(ctx, "inbound.user", user)
	}
	guild = ch.GuildID
	if ch.IsThread() {
		ch, err = discordChannel(ctx, sess, ch.ParentID)
		if err != nil {
			return "", "", "", err
		}
		if ch.GuildID != guild {
			return "", "", "", channel.ErrUnavailable
		}
	}
	if !discordGuildChannel(ch) {
		return "", "", "", channel.ErrUnavailable
	}
	return "channel", ch.ID, guild, discordGuildMember(ctx, sess, guild, user)
}

func (s *DiscordService) matchesDiscordAccount(o channel.Origin) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.installation != nil && o.Provider == "discord" && o.Scope == "discord" && o.ConnectionID != "" && o.ConnectionID == s.installation.id && o.Account != "" && o.Account == s.installation.account
}

func (s *DiscordService) ValidateDiscordOrigin(ctx context.Context, o channel.Origin) error {
	if !s.matchesDiscordAccount(o) {
		return channel.ErrUnavailable
	}
	kind, target, _, err := s.verifyDiscordConversation(ctx, o.Conversation, o.Sender)
	if err != nil {
		return err
	}
	if kind != o.TargetKind || target != o.AdmissionTarget {
		return channel.ErrUnavailable
	}
	return nil
}

func (s *DiscordService) discordDestination(ctx context.Context, sess *discordgo.Session, a channel.Action) (string, string, error) {
	o := a.Origin
	if !s.matchesDiscordAccount(o) || !discordID(a.Target) || strings.TrimSpace(a.Body) == "" {
		return "", "", channel.ErrUnavailable
	}
	if o.Sender != "" {
		if err := s.ValidateDiscordOrigin(ctx, o); err != nil {
			return "", "", err
		}
	}
	if a.Operation == "reply" || a.Operation == "ack" {
		if !s.IsSendResponsesEnabled(ctx) || o.Sender == "" || a.Kind != o.TargetKind || a.Target != o.Conversation || a.Thread != o.Parent || o.Parent != "" && !discordID(o.Parent) {
			return "", "", channel.ErrUnavailable
		}
		return o.Conversation, o.Parent, nil
	}
	if a.Operation != "send" {
		return "", "", channel.ErrUnavailable
	}
	switch a.Kind {
	case "channel":
		if a.Thread == "" {
			return a.Target, "", s.ValidateMember(ctx, "outbound.channel", a.Target)
		}
		parent, err := s.DiscordThreadParent(ctx, a.Thread)
		if err != nil {
			return "", "", err
		}
		if parent != a.Target {
			return "", "", channel.ErrUnavailable
		}
		return a.Thread, "", nil
	case "user":
		if a.Thread != "" {
			return "", "", channel.ErrUnavailable
		}
		if err := s.ValidateMember(ctx, "outbound.user", a.Target); err != nil {
			return "", "", err
		}
		var ch *discordgo.Channel
		var err error
		if a.DiscordConversation != "" {
			ch, err = discordChannel(ctx, sess, a.DiscordConversation)
		} else {
			ch, err = sess.UserChannelCreate(a.Target, discordgo.WithContext(ctx))
		}
		if a.DiscordConversation != "" && err != nil {
			return "", "", err
		}
		if err != nil || !discordDMMatches(ch, a.Target) {
			return "", "", discordReadError(err)
		}
		return ch.ID, "", nil
	}
	return "", "", channel.ErrUnavailable
}

func (s *DiscordService) DeliverInstallation(ctx context.Context, a channel.Action) error {
	sess := s.discordSession()
	if sess == nil || !s.IsRunning() {
		return channel.ErrUnavailable
	}
	dest, reply, err := s.discordDestination(ctx, sess, a)
	if err != nil {
		var delay channel.RetryAfter
		if errors.As(err, &delay) {
			return delay
		}
		return channel.ErrUnavailable
	}
	chunks := splitDiscordMessage(a.Body)
	start := a.Progress.NextPart
	if start < 0 || start >= len(chunks) {
		return channel.ErrUnavailable
	}
	for i := start; i < len(chunks); i++ {
		chunk := chunks[i]
		if ctx.Err() != nil || s.discordSession() != sess {
			if i == 0 {
				return channel.ErrUnavailable
			}
			return partialBotDelivery{nextPart: i, totalParts: len(chunks)}
		}
		var sent *discordgo.Message
		if reply != "" {
			sent, err = sess.ChannelMessageSendReply(dest, chunk, &discordgo.MessageReference{MessageID: reply, ChannelID: dest}, discordgo.WithContext(ctx))
		} else {
			sent, err = sess.ChannelMessageSend(dest, chunk, discordgo.WithContext(ctx))
		}
		if err != nil || sent == nil || !discordID(sent.ID) {
			if retry, ok := discordReadError(err).(channel.RetryAfter); ok {
				if i > 0 {
					return partialBotDelivery{nextPart: i, totalParts: len(chunks), delay: retry.Delay}
				}
				return retry
			}
			if i > 0 {
				return partialBotDelivery{nextPart: i, totalParts: len(chunks)}
			}
			if err != nil {
				var rejection *discordgo.RESTError
				if errors.As(err, &rejection) && rejection.Response != nil && rejection.Response.StatusCode >= 400 && rejection.Response.StatusCode < 500 {
					return channel.ErrUnavailable
				}
			}
			// A timeout can follow a successful POST. Never replay partial messages.
			return errors.New("Discord delivery uncertain")
		}
	}
	return nil
}
