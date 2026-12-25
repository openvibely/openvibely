package service

import (
	"context"
	"encoding/json"
	"fmt"
	netmail "net/mail"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/openvibely/openvibely/internal/channel"

	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
)

// outboundContentError returns only local validation messages safe for human review.
func outboundContentError(platform, targetKind, text string) string {
	if platform == "x" && targetKind == "user" {
		if utf8.RuneCountInString(text) > 10_000 {
			return "X direct messages are limited to 10,000 characters. Shorten the message before approval."
		}
		return ""
	}
	if platform == "x" && xWeightedPostLength(text) > xMaxWeightedPostLength {
		return fmt.Sprintf("X posts are limited to %d weighted characters. Shorten the message before approval.", xMaxWeightedPostLength)
	}
	return ""
}

const SendMessageAllowExplicitTargetsSetting = "send_message_allow_explicit_targets"

const (
	SendMessageListDefaultLimit = 20
	SendMessageListMaxLimit     = 100
)

type channelTargetStore interface {
	ListByProject(ctx context.Context, projectID string) ([]models.ChannelTarget, error)
	ListByProjectPage(ctx context.Context, projectID string, limit, offset int) ([]models.ChannelTarget, error)
	FindHome(ctx context.Context, projectID, platform string) (*models.ChannelTarget, error)
	FindByName(ctx context.Context, projectID, platform, name string) (*models.ChannelTarget, error)
	FindByTarget(ctx context.Context, projectID, platform, targetID, threadID string) (*models.ChannelTarget, error)
	FindByTargetAndKind(ctx context.Context, projectID, platform, targetID, threadID, targetKind string) (*models.ChannelTarget, error)
	RecordSend(ctx context.Context, send models.ChannelMessageSend) error
}

type outboundSlackSender interface {
	SendOutboundMessage(ctx context.Context, channelID, threadTS, text string) SendMessageResult
}

type outboundSlackDMSender interface {
	SendOutboundDirectMessage(ctx context.Context, userID, text string) SendMessageResult
}

type outboundTelegramSender interface {
	SendOutboundMessage(ctx context.Context, chatID int64, threadID int, text string) SendMessageResult
}

type outboundXSender interface {
	SendOutboundMessage(ctx context.Context, targetID, threadID, text string) SendMessageResult
}

type outboundEmailSender interface {
	SendOutboundMessage(ctx context.Context, to, subject, body string) SendMessageResult
}

type outboundDiscordSender interface {
	SendOutboundMessage(ctx context.Context, channelID, threadID, text string) SendMessageResult
}

type outboundDiscordDMSender interface {
	SendOutboundDirectMessage(ctx context.Context, userID, text string) SendMessageResult
}

type outboundAuthorizedUserStore interface {
	IsAuthorized(ctx context.Context, projectID, userID string) (bool, error)
}

type outboundAuthorizedUserAnywhereStore interface {
	IsAuthorizedAnywhere(ctx context.Context, userID string) (bool, error)
}

type outboundTelegramAuthorizedUserStore interface {
	IsAuthorized(ctx context.Context, projectID string, telegramUserID int64, username string) (bool, error)
}

type outboundXState struct {
	mu     sync.RWMutex
	sender outboundXSender
}

type ChannelMessageRouter struct {
	issueStore      persistence.AutomationStore
	xAccount        string
	task, execution string
	scheduledRun    bool
	connections     persistence.ChannelStore
	manager         *channel.Manager
	policy          channel.Policy
	xState          *outboundXState
	slack           outboundSlackSender
	telegram        outboundTelegramSender
	email           outboundEmailSender
	discord         outboundDiscordSender
	slackAuth       outboundAuthorizedUserStore
	telegramAuth    outboundTelegramAuthorizedUserStore
	emailAuth       outboundAuthorizedUserStore
	discordAuth     outboundAuthorizedUserStore
	targets         channelTargetStore
	settings        persistence.SettingsStore
	newID           func() string
	auditSurface    string
	auditUser       string
	access          *ProjectAccessService
	authOff         bool
}

// ChannelTarget is the send_message tool view of a saved outbound target.
type ChannelTarget struct {
	ConnectionID   string `json:"connection_id,omitempty"`
	ProjectID      string `json:"project_id"`
	Platform       string `json:"platform"`
	TargetKind     string `json:"target_kind,omitempty"`
	Name           string `json:"name,omitempty"`
	TargetID       string `json:"target_id"`
	ThreadID       string `json:"thread_id,omitempty"`
	Home           bool   `json:"home"`
	DefaultSubject string `json:"default_subject,omitempty"`
}

type SendMessageRequest struct {
	OperationID     string `json:"operation_id,omitempty"`
	expectedAccount string
	ConnectionID    string `json:"connection_id,omitempty"`
	Action          string `json:"action"`
	Target          string `json:"target"`
	Message         string `json:"message"`
	Subject         string `json:"subject,omitempty"`
	Limit           int    `json:"limit,omitempty"`
	Offset          int    `json:"offset,omitempty"`
}

type ChannelTargetListPage struct {
	OK         bool            `json:"ok"`
	Targets    []ChannelTarget `json:"targets"`
	Limit      int             `json:"limit"`
	Offset     int             `json:"offset"`
	Returned   int             `json:"returned"`
	HasMore    bool            `json:"has_more"`
	NextOffset *int            `json:"next_offset,omitempty"`
}

type SendMessageResult struct {
	DeliveryID   string `json:"delivery_id,omitempty"`
	Queued       bool   `json:"queued,omitempty"`
	ConnectionID string `json:"connection_id,omitempty"`
	// SafeToRetry is set only when no part of the message could have been sent.
	// Unknown failures and partial deliveries must keep the zero value.
	SafeToRetry bool   `json:"-"`
	OK          bool   `json:"ok"`
	Platform    string `json:"platform,omitempty"`
	Target      string `json:"target,omitempty"`
	MessageID   string `json:"message_id,omitempty"`
	Error       string `json:"error,omitempty"`
}

func NewChannelMessageRouter(targets channelTargetStore, settings persistence.SettingsStore) *ChannelMessageRouter {
	return &ChannelMessageRouter{targets: targets, settings: settings, newID: persistence.NewID, xState: &outboundXState{}}
}

func (r *ChannelMessageRouter) SetSlackService(svc outboundSlackSender)       { r.slack = svc }
func (r *ChannelMessageRouter) SetTelegramService(svc outboundTelegramSender) { r.telegram = svc }
func (r *ChannelMessageRouter) SetEmailService(svc outboundEmailSender)       { r.email = svc }
func (r *ChannelMessageRouter) SetDiscordService(svc outboundDiscordSender)   { r.discord = svc }
func (r *ChannelMessageRouter) SetXService(svc outboundXSender) {
	if r.xState == nil {
		r.xState = &outboundXState{}
	}
	r.xState.mu.Lock()
	r.xState.sender = svc
	r.xState.mu.Unlock()
}
func (r *ChannelMessageRouter) SetSlackAuthStore(store outboundAuthorizedUserStore) {
	r.slackAuth = store
}
func (r *ChannelMessageRouter) SetTelegramAuthStore(store outboundTelegramAuthorizedUserStore) {
	r.telegramAuth = store
}
func (r *ChannelMessageRouter) SetEmailAuthStore(store outboundAuthorizedUserStore) {
	r.emailAuth = store
}
func (r *ChannelMessageRouter) SetDiscordAuthStore(store outboundAuthorizedUserStore) {
	r.discordAuth = store
}

// SetProjectAuthorization makes every list/send re-check the caller's current
// project role, so HTTP, chat and background task runtimes share one gate.
func (r *ChannelMessageRouter) SetProjectAuthorization(access *ProjectAccessService, authOff bool) {
	r.access, r.authOff = access, authOff
}

func (r *ChannelMessageRouter) requireProject(ctx context.Context, projectID string, permission authz.Permission) error {
	if r.access == nil {
		return nil
	}
	if p, ok := models.PrincipalFromContext(ctx); !ok || p.UserID == "" {
		if !r.authOff {
			return authz.ErrDenied
		}
		ctx = withChannelActor(ctx, models.BootstrapUserID)
	}
	return r.access.Require(ctx, projectID, permission)
}

func (r *ChannelMessageRouter) WithAuditContext(surface, user string) *ChannelMessageRouter {
	if r == nil {
		return nil
	}
	copy := *r
	copy.auditSurface = strings.TrimSpace(surface)
	copy.auditUser = strings.TrimSpace(user)
	return &copy
}

func (r *ChannelMessageRouter) ListTargets(ctx context.Context, projectID string, limit, offset int) (ChannelTargetListPage, error) {
	if r == nil || r.targets == nil {
		return ChannelTargetListPage{}, fmt.Errorf("channel message router is not configured")
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return ChannelTargetListPage{}, fmt.Errorf("project id is required")
	}
	if err := r.requireProject(ctx, projectID, authz.View); err != nil {
		return ChannelTargetListPage{}, fmt.Errorf("project not found")
	}
	limit, offset = normalizeSendMessageListPagination(limit, offset)
	stored, err := r.targets.ListByProjectPage(ctx, projectID, limit+1, offset)
	if err != nil {
		return ChannelTargetListPage{}, err
	}
	hasMore := len(stored) > limit
	if hasMore {
		stored = stored[:limit]
	}
	out := make([]ChannelTarget, 0, len(stored))
	for _, t := range stored {
		out = append(out, ChannelTarget{ConnectionID: t.ConnectionID, ProjectID: t.ProjectID, Platform: t.Platform, TargetKind: t.TargetKind, Name: t.Name, TargetID: t.TargetID, ThreadID: t.ThreadID, Home: t.Home, DefaultSubject: t.DefaultSubject})
	}
	page := ChannelTargetListPage{OK: true, Targets: out, Limit: limit, Offset: offset, Returned: len(out), HasMore: hasMore}
	if hasMore {
		next := offset + len(out)
		page.NextOffset = &next
	}
	return page, nil
}

func normalizeSendMessageListPagination(limit, offset int) (int, int) {
	if limit <= 0 {
		limit = SendMessageListDefaultLimit
	}
	if limit > SendMessageListMaxLimit {
		limit = SendMessageListMaxLimit
	}
	if offset < 0 {
		offset = 0
	}
	return limit, offset
}

func (r *ChannelMessageRouter) Send(ctx context.Context, projectID string, req SendMessageRequest) SendMessageResult {
	if r == nil {
		return beforeSendError("channel message router is not configured")
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return beforeSendError("project id is required")
	}
	action := strings.ToLower(strings.TrimSpace(req.Action))
	if action == "" {
		action = "send"
	}
	if action == "list" {
		page, err := r.ListTargets(ctx, projectID, req.Limit, req.Offset)
		if err != nil {
			return beforeSendError(err.Error())
		}
		b, _ := json.Marshal(page)
		return SendMessageResult{OK: true, MessageID: string(b)}
	}
	if err := r.requireProject(ctx, projectID, authz.Edit); err != nil {
		return beforeSendError("project not found")
	}
	if action != "send" {
		return r.auditAndReturn(ctx, projectID, "", "", "", "", req.Message, beforeSendError("unsupported send_message action"))
	}
	if strings.TrimSpace(req.Target) == "" {
		return r.auditAndReturn(ctx, projectID, "", "", "", "", req.Message, beforeSendError("send_message requires target; call send_message with action=list to see configured targets"))
	}
	if strings.TrimSpace(req.Message) == "" {
		return r.auditAndReturn(ctx, projectID, "", "", "", "", req.Message, beforeSendError("send_message requires message"))
	}
	// Native IDs can repeat across accounts. Scope the lookup to the task's
	// sender before checking for duplicates. Aliases and home targets are project-wide.
	platform, ref, thread, parseErr := parseSendMessageTarget(req.Target)
	if parseErr == nil && r.connections != nil && req.ConnectionID == "" && ref != "" && !strings.HasPrefix(ref, "#") {
		work, err := r.workOrigin(ctx)
		if err != nil {
			return beforeSendError(channel.ErrUnavailable.Error())
		}
		if work.Provider == platform {
			req.ConnectionID = work.ConnectionID
		} else if platform == "x" && ref == "me" {
			o, err := r.connections.Resolve(ctx, projectID, "x", "")
			if err != nil {
				return beforeSendError(channel.ErrUnavailable.Error())
			}
			req.ConnectionID = o.ConnectionID
		}
	}
	if platform == "x" && ref == "reply" && r.connections != nil {
		res := r.XAction(ctx, projectID, XAction{Connection: req.ConnectionID, OperationID: req.OperationID, Operation: "reply", Post: thread, Text: req.Message})
		var result SendMessageResult
		switch {
		case res.PendingReview:
			result = beforeSendError(channel.ErrReview.Error())
		case res.OK:
			result = SendMessageResult{OK: true, MessageID: res.MessageID}
		default:
			result.Error = "X reply blocked or unconfirmed"
		}
		result.ConnectionID = req.ConnectionID
		return r.auditAndReturn(ctx, projectID, platform, "reply", ref, thread, req.Message, result)
	}
	resolved, err := r.resolveTarget(channel.WithTargetFilter(ctx, req.ConnectionID), projectID, req.Target)
	if err != nil {
		return r.auditAndReturn(ctx, projectID, "", "", "", "", req.Message, beforeSendError(err.Error()))
	}
	result := r.routeSend(ctx, projectID, req, resolved)
	return r.auditAndReturn(ctx, projectID, resolved.Platform, resolved.TargetKind, resolved.TargetID, resolved.ThreadID, req.Message, result)
}

func (r *ChannelMessageRouter) SendDirectTarget(ctx context.Context, projectID string, target ChannelTarget, req SendMessageRequest) SendMessageResult {
	if r == nil {
		return beforeSendError("channel message router is not configured")
	}
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return beforeSendError("project id is required")
	}
	if err := r.requireProject(ctx, projectID, authz.Edit); err != nil {
		return beforeSendError("project not found")
	}
	if strings.TrimSpace(req.Message) == "" {
		return r.auditAndReturn(ctx, projectID, "", "", "", "", req.Message, beforeSendError("send_message requires message"))
	}
	if target.ProjectID != "" && target.ProjectID != projectID {
		return beforeSendError("target project mismatch")
	}
	normalized, err := NormalizeOutboundChannelTarget(models.ChannelTarget{
		ConnectionID:   target.ConnectionID,
		ProjectID:      target.ProjectID,
		Platform:       target.Platform,
		TargetKind:     target.TargetKind,
		Name:           target.Name,
		TargetID:       target.TargetID,
		ThreadID:       target.ThreadID,
		Home:           target.Home,
		DefaultSubject: target.DefaultSubject,
	})
	if err != nil {
		platform := strings.ToLower(strings.TrimSpace(target.Platform))
		targetKind := strings.ToLower(strings.TrimSpace(target.TargetKind))
		return r.auditAndReturn(ctx, projectID, platform, targetKind, strings.TrimSpace(target.TargetID), strings.TrimSpace(target.ThreadID), req.Message, beforeSendError(err.Error()))
	}
	resolved := fromStoredTarget(normalized)
	result := r.routeSend(ctx, projectID, req, resolved)
	return r.auditAndReturn(ctx, projectID, resolved.Platform, resolved.TargetKind, resolved.TargetID, resolved.ThreadID, req.Message, result)
}

func ExecuteSendMessageTool(ctx context.Context, router *ChannelMessageRouter, projectID string, input json.RawMessage) (string, error) {
	var req SendMessageRequest
	if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
		return "", err
	}
	result := router.Send(ctx, projectID, req)
	if reqAction := strings.ToLower(strings.TrimSpace(req.Action)); reqAction == "list" && result.OK && result.MessageID != "" {
		return result.MessageID, nil
	}
	b, _ := json.Marshal(result)
	return string(b), nil
}

type resolvedMessageTarget struct {
	ConnectionID   string `json:"connection_id,omitempty"`
	Platform       string
	TargetKind     string
	TargetID       string
	ThreadID       string
	DefaultSubject string
	Saved          bool
	DirectUser     bool
}

func (r *ChannelMessageRouter) resolveTarget(ctx context.Context, projectID, raw string) (resolvedMessageTarget, error) {
	platform, ref, threadID, err := parseSendMessageTarget(raw)
	if err != nil {
		return resolvedMessageTarget{}, err
	}
	if r.targets == nil {
		return resolvedMessageTarget{}, fmt.Errorf("no outbound channel targets are configured")
	}
	if ref == "" {
		target, err := r.targets.FindHome(ctx, projectID, platform)
		if err != nil {
			return resolvedMessageTarget{}, err
		}
		if target == nil {
			return resolvedMessageTarget{}, fmt.Errorf("No home target configured for %s; call send_message with action=list", platform)
		}
		return fromStoredTarget(*target), nil
	}
	if strings.HasPrefix(ref, "#") {
		name := strings.TrimPrefix(ref, "#")
		target, err := r.targets.FindByName(ctx, projectID, platform, name)
		if err != nil {
			return resolvedMessageTarget{}, err
		}
		if target == nil {
			return resolvedMessageTarget{}, fmt.Errorf("No saved %s target named #%s; call send_message with action=list", platform, name)
		}
		return fromStoredTarget(*target), nil
	}

	if platform == "x" && ref == "user" && xNumeric.MatchString(threadID) && r.connections != nil {
		o, err := r.connections.Resolve(ctx, projectID, "x", channel.TargetFilter(ctx))
		if err != nil || o.Assignment == 0 {
			return resolvedMessageTarget{}, channel.ErrUnavailable
		}
		return resolvedMessageTarget{Platform: "x", TargetKind: "user", TargetID: threadID, ConnectionID: o.ConnectionID}, nil
	}
	// Handle explicit user DM syntax: slack:user:<user_id> and discord:user:<user_id>.
	// Saved user-kind targets are preferred, then authorized users are allowed
	// as direct recipients, then explicit DM policy applies.
	if (platform == "slack" || platform == "discord") && ref == "user" {
		userID := strings.TrimSpace(threadID)
		if userID == "" {
			return resolvedMessageTarget{}, fmt.Errorf("%s user DM target requires %s:user:<user_id>", platform, platform)
		}
		if err := validateOutboundUserDMTarget(platform, userID); err != nil {
			return resolvedMessageTarget{}, err
		}
		// Prefer a saved user-kind target, then allow system-authorized direct users
		// before falling through to the explicit-target policy.
		if saved, err := r.targets.FindByTargetAndKind(ctx, projectID, platform, userID, "", "user"); err != nil {
			return resolvedMessageTarget{}, err
		} else if saved != nil {
			return fromStoredTarget(*saved), nil
		}
		if dmTarget, dmErr := r.resolveAuthorizedDirectUserTarget(ctx, projectID, platform, userID); dmErr == nil {
			return dmTarget, nil
		}
		if !r.canResolveNative(ctx, projectID, platform) {
			return resolvedMessageTarget{}, fmt.Errorf("No saved or authorized %s user DM target for %s; add it in Outbound Message Targets or call send_message with action=list", platform, userID)
		}
		return resolvedMessageTarget{Platform: platform, TargetKind: "user", TargetID: userID, DirectUser: true}, nil
	}

	if platform == "email" {
		normalized, err := NormalizeOutboundEmailForTarget(ref)
		if err != nil {
			return resolvedMessageTarget{}, err
		}
		ref = normalized
	}
	if !isNativeTarget(platform, ref) {
		if isOutboundDirectUserTarget(platform, ref) {
			// Check saved targets first before falling back to the auth store.
			// A saved user-kind target routes as a DM; a saved channel-kind target routes as a channel.
			if saved, err := r.targets.FindByTarget(ctx, projectID, platform, ref, ""); err != nil {
				return resolvedMessageTarget{}, err
			} else if saved != nil {
				return fromStoredTarget(*saved), nil
			}
			dmTarget, dmErr := r.resolveAuthorizedDirectUserTarget(ctx, projectID, platform, ref)
			if dmErr == nil {
				return dmTarget, nil
			}
			if r.isAuthorizedDirectUserTargetAnywhere(ctx, platform, ref) {
				return resolvedMessageTarget{}, dmErr
			}
		}
		return resolvedMessageTarget{}, fmt.Errorf("Invalid %s target %q; call send_message with action=list", platform, ref)
	}
	if err := models.ValidateChannelThreadID(platform, models.DefaultChannelTargetKind(platform), threadID); err != nil {
		return resolvedMessageTarget{}, err
	}
	if platform == "discord" && ref == "channel" {
		channelID := strings.TrimSpace(threadID)
		if channelID == "" {
			return resolvedMessageTarget{}, fmt.Errorf("discord channel target requires discord:channel:<channel_id>")
		}
		channelThreadID := ""
		if idx := strings.Index(channelID, ":"); idx >= 0 {
			channelThreadID = strings.TrimSpace(channelID[idx+1:])
			channelID = strings.TrimSpace(channelID[:idx])
		}
		if saved, err := r.targets.FindByTargetAndKind(ctx, projectID, platform, channelID, channelThreadID, "channel"); err != nil {
			return resolvedMessageTarget{}, err
		} else if saved != nil {
			return fromStoredTarget(*saved), nil
		}
		if !r.canResolveNative(ctx, projectID, platform) {
			return resolvedMessageTarget{}, fmt.Errorf("Explicit discord channel target is not saved for this project; call send_message with action=list")
		}
		return resolvedMessageTarget{Platform: platform, TargetKind: "channel", TargetID: channelID, ThreadID: channelThreadID}, nil
	}
	if saved, err := r.targets.FindByTarget(ctx, projectID, platform, ref, threadID); err != nil {
		return resolvedMessageTarget{}, err
	} else if saved != nil {
		return fromStoredTarget(*saved), nil
	}
	if isOutboundDirectUserTarget(platform, ref) {
		if threadID == "" {
			dmTarget, dmErr := r.resolveAuthorizedDirectUserTarget(ctx, projectID, platform, ref)
			if dmErr == nil {
				return dmTarget, nil
			}
			if platform == "discord" || r.isAuthorizedDirectUserTargetAnywhere(ctx, platform, ref) {
				return resolvedMessageTarget{}, dmErr
			}
		} else if platform == "discord" {
			return resolvedMessageTarget{}, fmt.Errorf("Bare Discord snowflake targets are ambiguous; save the channel target or use discord:channel:<channel_id>:<thread_id>")
		}
	}
	if platform == "email" && threadID == "" {
		emailTarget, emailErr := r.resolveAuthorizedEmailTarget(ctx, projectID, ref)
		if emailErr == nil {
			return emailTarget, nil
		}
	}
	if platform == "telegram" && threadID == "" {
		telegramTarget, telegramErr := r.resolveAuthorizedTelegramTarget(ctx, projectID, ref)
		if telegramErr == nil {
			return telegramTarget, nil
		}
	}
	if !r.canResolveNative(ctx, projectID, platform) {
		return resolvedMessageTarget{}, fmt.Errorf("Explicit %s target is not saved for this project; call send_message with action=list", platform)
	}
	return resolvedMessageTarget{Platform: platform, TargetKind: models.DefaultChannelTargetKind(platform), TargetID: ref, ThreadID: threadID}, nil
}
func (r *ChannelMessageRouter) dispatch(ctx context.Context, req SendMessageRequest, target resolvedMessageTarget) SendMessageResult {
	// Saved home and named targets can predate thread validation.
	if err := models.ValidateChannelThreadID(target.Platform, target.TargetKind, target.ThreadID); err != nil {
		return beforeSendError(err.Error())
	}
	switch target.Platform {
	case "slack":
		if r.slack == nil {
			return beforeSendError("slack channel is not configured")
		}
		if target.DirectUser {
			dmSender, ok := r.slack.(outboundSlackDMSender)
			if !ok {
				return beforeSendError("slack direct messages are not supported by this channel service")
			}
			return dmSender.SendOutboundDirectMessage(ctx, target.TargetID, req.Message)
		}
		return r.slack.SendOutboundMessage(ctx, target.TargetID, target.ThreadID, req.Message)
	case "telegram":
		if r.telegram == nil {
			return beforeSendError("telegram channel is not configured")
		}
		chatID, err := models.ParseTelegramChatID(target.TargetID)
		if err != nil {
			return beforeSendError(err.Error())
		}
		threadID, err := models.ParseTelegramThreadID(target.ThreadID)
		if err != nil {
			return beforeSendError(err.Error())
		}
		return r.telegram.SendOutboundMessage(ctx, chatID, threadID, req.Message)
	case "email":
		if r.email == nil {
			return beforeSendError("email channel is not configured")
		}
		subject := strings.TrimSpace(req.Subject)
		if subject == "" {
			subject = strings.TrimSpace(target.DefaultSubject)
		}
		return r.email.SendOutboundMessage(ctx, target.TargetID, subject, req.Message)
	case "discord":
		if r.discord == nil {
			return beforeSendError("discord channel is not configured")
		}
		if target.DirectUser {
			dmSender, ok := r.discord.(outboundDiscordDMSender)
			if !ok {
				return beforeSendError("discord direct messages are not supported by this channel service")
			}
			return dmSender.SendOutboundDirectMessage(ctx, target.TargetID, req.Message)
		}
		return r.discord.SendOutboundMessage(ctx, target.TargetID, target.ThreadID, req.Message)
	case "x":
		if r.xState == nil {
			return beforeSendError("X channel is not configured")
		}
		r.xState.mu.RLock()
		xSender := r.xState.sender
		r.xState.mu.RUnlock()
		if xSender == nil {
			return beforeSendError("X channel is not configured")
		}
		if req.expectedAccount != "" {
			svc, ok := xSender.(*XService)
			if !ok {
				return beforeSendError("unverified X sender")
			}
			svc.mu.RLock()
			matches := svc.me.ID == req.expectedAccount
			svc.mu.RUnlock()
			if !matches {
				return beforeSendError("X sender changed")
			}
		}
		return xSender.SendOutboundMessage(ctx, target.TargetID, target.ThreadID, req.Message)
	default:
		return beforeSendError("unknown platform")
	}
}

func (r *ChannelMessageRouter) auditAndReturn(ctx context.Context, projectID, platform, targetKind, targetID, threadID, message string, result SendMessageResult) SendMessageResult {
	if result.Platform == "" {
		result.Platform = platform
	}
	if result.Target == "" && platform != "" && targetID != "" {
		result.Target = formatResolvedMessageTarget(platform, targetID, threadID)
	}
	if r.targets == nil {
		return result
	}
	// Scheduled sends use the same ID for the audit row and every delivery attempt.
	id := result.DeliveryID
	if id == "" {
		if r.newID != nil {
			id = r.newID()
		} else {
			id = persistence.NewID()
		}
	}
	_ = r.targets.RecordSend(ctx, models.ChannelMessageSend{
		ConnectionID:       result.ConnectionID,
		ID:                 id,
		ProjectID:          projectID,
		Platform:           firstNonEmptyMessageString(platform, result.Platform),
		TargetKind:         targetKind,
		TargetID:           targetID,
		ThreadID:           threadID,
		RequestedBySurface: r.auditSurface,
		RequestedByUser:    r.auditUser,
		MessagePreview:     truncateSendMessagePreview(message, 500),
		Success:            result.OK,
		Error:              result.Error,
	})
	return result
}

func parseSendMessageTarget(raw string) (platform, ref, threadID string, err error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", "", "", fmt.Errorf("send_message target is required")
	}
	parts := strings.Split(raw, ":")
	platform = strings.ToLower(strings.TrimSpace(parts[0]))
	if !channel.Supports(platform, "send", models.DefaultChannelTargetKind(platform)) {
		return "", "", "", fmt.Errorf("Unknown send_message platform %q", platform)
	}
	if len(parts) == 1 {
		return platform, "", "", nil
	}
	if platform == "email" {
		return platform, strings.TrimSpace(strings.Join(parts[1:], ":")), "", nil
	}
	ref = strings.TrimSpace(parts[1])
	if len(parts) > 2 {
		threadID = strings.TrimSpace(strings.Join(parts[2:], ":"))
	}
	return platform, ref, threadID, nil
}

func fromStoredTarget(target models.ChannelTarget) resolvedMessageTarget {
	kind := strings.ToLower(strings.TrimSpace(target.TargetKind))
	directUser := kind == "user"
	return resolvedMessageTarget{
		Saved:          true,
		ConnectionID:   target.ConnectionID,
		Platform:       strings.ToLower(strings.TrimSpace(target.Platform)),
		TargetKind:     kind,
		TargetID:       strings.TrimSpace(target.TargetID),
		ThreadID:       strings.TrimSpace(target.ThreadID),
		DefaultSubject: strings.TrimSpace(target.DefaultSubject),
		DirectUser:     directUser,
	}
}

var slackNativeTargetPattern = regexp.MustCompile(`^[CGD][A-Z0-9]+$`)
var slackUserTargetPattern = regexp.MustCompile(`^U[A-Z0-9]+$`)
var discordSnowflakePattern = regexp.MustCompile(`^[0-9]+$`)

func isNativeTarget(platform, ref string) bool {
	ref = strings.TrimSpace(ref)
	switch platform {
	case "slack":
		return slackNativeTargetPattern.MatchString(ref)
	case "telegram":
		_, err := models.ParseTelegramChatID(ref)
		return err == nil
	case "email":
		return ref != "" && strings.Contains(ref, "@")
	case "discord":
		return ref != ""
	case "x":
		return ref == "me"
	default:
		return false
	}
}

func isOutboundDirectUserTarget(platform, ref string) bool {
	ref = strings.TrimSpace(ref)
	switch platform {
	case "slack":
		return slackUserTargetPattern.MatchString(ref)
	case "discord":
		return discordSnowflakePattern.MatchString(ref)
	default:
		return false
	}
}

// NormalizeOutboundChannelTarget returns the canonical saved/draft outbound target representation.
func NormalizeOutboundChannelTarget(target models.ChannelTarget) (models.ChannelTarget, error) {
	target.ID = strings.TrimSpace(target.ID)
	target.ProjectID = strings.TrimSpace(target.ProjectID)
	target.Platform = strings.ToLower(strings.TrimSpace(target.Platform))
	target.TargetKind = strings.ToLower(strings.TrimSpace(target.TargetKind))
	target.Name = strings.Trim(strings.ToLower(strings.TrimSpace(target.Name)), "#")
	target.TargetID = strings.TrimSpace(target.TargetID)
	target.ThreadID = strings.TrimSpace(target.ThreadID)
	target.DefaultSubject = strings.TrimSpace(target.DefaultSubject)

	if !channel.Supports(target.Platform, "send", models.DefaultChannelTargetKind(target.Platform)) {
		return target, fmt.Errorf("Unsupported platform")
	}
	if target.TargetKind == "" {
		target.TargetKind = models.DefaultChannelTargetKind(target.Platform)
	}
	switch target.Platform {
	case "slack", "discord":
		if target.TargetKind != "channel" && target.TargetKind != "user" {
			return target, fmt.Errorf("Invalid target type for %s; expected channel or user", target.Platform)
		}
	case "telegram":
		target.TargetKind = "chat"
	case "email":
		target.TargetKind = "email"
	case "x":
		target.TargetKind = "account"
		target.TargetID = strings.ToLower(target.TargetID)
	}
	if err := models.ValidateChannelThreadID(target.Platform, target.TargetKind, target.ThreadID); err != nil {
		return target, err
	}
	if target.TargetID == "" {
		return target, fmt.Errorf("Target ID is required")
	}
	if target.TargetKind == "user" {
		if err := validateOutboundUserDMTarget(target.Platform, target.TargetID); err != nil {
			return target, err
		}
		return target, nil
	}
	if target.Platform == "email" {
		normalized, err := NormalizeOutboundEmailForTarget(target.TargetID)
		if err != nil {
			return target, err
		}
		target.TargetID = normalized
	}
	if !isNativeTarget(target.Platform, target.TargetID) {
		return target, fmt.Errorf("Invalid %s target %q", target.Platform, target.TargetID)
	}
	return target, nil
}

func validateOutboundUserDMTarget(platform, targetID string) error {
	switch platform {
	case "slack":
		if !slackUserTargetPattern.MatchString(strings.TrimSpace(targetID)) {
			return fmt.Errorf("Invalid Slack user ID %q; expected format U...", strings.TrimSpace(targetID))
		}
	case "discord":
		if !discordSnowflakePattern.MatchString(strings.TrimSpace(targetID)) {
			return fmt.Errorf("Invalid Discord user ID %q; expected a numeric snowflake", strings.TrimSpace(targetID))
		}
	default:
		return fmt.Errorf("Invalid target type for %s; expected channel or user", platform)
	}
	return nil
}

func (r *ChannelMessageRouter) resolveAuthorizedDirectUserTarget(ctx context.Context, projectID, platform, userID string) (resolvedMessageTarget, error) {
	userID = strings.TrimSpace(userID)
	store := r.authorizedUserStore(platform)
	if store == nil {
		return resolvedMessageTarget{}, fmt.Errorf("%s authorized-user store is not configured", platform)
	}
	allowed, err := store.IsAuthorized(ctx, projectID, userID)
	if err != nil {
		return resolvedMessageTarget{}, err
	}
	if !allowed {
		return resolvedMessageTarget{}, fmt.Errorf("%s user is not authorized for outbound direct messages", platform)
	}
	return resolvedMessageTarget{Platform: platform, TargetKind: "user", TargetID: userID, DirectUser: true}, nil
}

func (r *ChannelMessageRouter) resolveAuthorizedEmailTarget(ctx context.Context, projectID, emailAddress string) (resolvedMessageTarget, error) {
	store := r.authorizedUserStore("email")
	if store == nil {
		return resolvedMessageTarget{}, fmt.Errorf("email authorized-sender store is not configured")
	}
	normalized, err := NormalizeOutboundEmailForTarget(emailAddress)
	if err != nil {
		return resolvedMessageTarget{}, err
	}
	allowed, err := store.IsAuthorized(ctx, projectID, normalized)
	if err != nil {
		return resolvedMessageTarget{}, err
	}
	if !allowed {
		return resolvedMessageTarget{}, fmt.Errorf("email recipient is not an authorized sender")
	}
	return resolvedMessageTarget{Platform: "email", TargetKind: "email", TargetID: normalized}, nil
}

func (r *ChannelMessageRouter) resolveAuthorizedTelegramTarget(ctx context.Context, projectID, ref string) (resolvedMessageTarget, error) {
	if r.telegramAuth == nil {
		return resolvedMessageTarget{}, fmt.Errorf("telegram authorized-user store is not configured")
	}
	userID, err := strconv.ParseInt(strings.TrimSpace(ref), 10, 64)
	if err != nil || userID <= 0 {
		return resolvedMessageTarget{}, fmt.Errorf("telegram authorized direct recipients require a positive numeric user id")
	}
	allowed, err := r.telegramAuth.IsAuthorized(ctx, projectID, userID, "")
	if err != nil {
		return resolvedMessageTarget{}, err
	}
	if !allowed {
		return resolvedMessageTarget{}, fmt.Errorf("telegram user is not authorized for outbound direct messages")
	}
	return resolvedMessageTarget{Platform: "telegram", TargetKind: "chat", TargetID: strconv.FormatInt(userID, 10)}, nil
}

func (r *ChannelMessageRouter) authorizedUserStore(platform string) outboundAuthorizedUserStore {
	switch platform {
	case "slack":
		return r.slackAuth
	case "email":
		return r.emailAuth
	case "discord":
		return r.discordAuth
	default:
		return nil
	}
}

func (r *ChannelMessageRouter) isAuthorizedDirectUserTargetAnywhere(ctx context.Context, platform, userID string) bool {
	store, ok := r.authorizedUserStore(platform).(outboundAuthorizedUserAnywhereStore)
	if !ok || store == nil {
		return false
	}
	allowed, err := store.IsAuthorizedAnywhere(ctx, strings.TrimSpace(userID))
	return err == nil && allowed
}

func NormalizeOutboundEmailForTarget(email string) (string, error) {
	addr, err := netmail.ParseAddress(strings.TrimSpace(email))
	if err != nil || addr == nil || strings.TrimSpace(addr.Address) == "" {
		return "", fmt.Errorf("invalid email recipient")
	}
	return persistence.NormalizeEmailAddress(addr.Address), nil
}

// Resolution grants no authority. Managed raw IDs go through the same final
// destination and action gates as saved targets, regardless of legacy flags.
func (r *ChannelMessageRouter) canResolveNative(ctx context.Context, project, provider string) bool {
	if r.connections != nil {
		o, err := r.connections.Resolve(ctx, project, provider, channel.TargetFilter(ctx))
		if err != nil {
			return false
		}
		if o.Assignment != 0 {
			return true
		}
	}
	return r.allowExplicitTargets(ctx, project)
}

func (r *ChannelMessageRouter) allowExplicitTargets(ctx context.Context, projectID string) bool {
	if r.settings == nil {
		return false
	}
	if strings.TrimSpace(projectID) != "" {
		val, _ := r.settings.Get(ctx, SendMessageAllowExplicitTargetsSetting+":"+strings.TrimSpace(projectID))
		if strings.TrimSpace(val) != "" {
			return strings.EqualFold(strings.TrimSpace(val), "true")
		}
	}
	val, _ := r.settings.Get(ctx, SendMessageAllowExplicitTargetsSetting)
	return strings.EqualFold(strings.TrimSpace(val), "true")
}

func formatResolvedMessageTarget(platform, targetID, threadID string) string {
	if threadID != "" {
		return platform + ":" + targetID + ":" + threadID
	}
	return platform + ":" + targetID
}

func beforeSendError(msg string) SendMessageResult {
	return SendMessageResult{SafeToRetry: true, Error: strings.TrimSpace(msg)}
}

func truncateSendMessagePreview(value string, limit int) string {
	value = strings.TrimSpace(value)
	if limit > 0 && len(value) > limit {
		return value[:limit]
	}
	return value
}

func firstNonEmptyMessageString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
