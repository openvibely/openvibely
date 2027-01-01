package service

import (
	"context"
	"encoding/json"
	"fmt"
	netmail "net/mail"
	"regexp"
	"strconv"
	"strings"
	"time"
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
	ListAllowAllAccounts(ctx context.Context, projectID string, limit, offset int) ([]models.ChannelSendingAccount, error)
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

type ChannelMessageRouter struct {
	steeringInputs  persistence.ThreadInputStore
	alerts          *AlertService
	inboundNow      func() time.Time
	issueStore      persistence.AutomationStore
	native          *NativeAccounts
	xAccounts       *XAccounts
	xAccount        string
	task, execution string
	scheduledRun    bool
	connections     persistence.ChannelStore
	manager         *channel.Manager
	policy          channel.Policy
	slack           outboundSlackSender
	telegram        outboundTelegramSender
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

// ChannelTarget is the send_message tool view of an outbound destination.
type ChannelTarget struct {
	models.ConnectionWarning
	ConnectionID    string `json:"connection_id,omitempty"`
	ConnectionName  string `json:"connection_name"`
	BotUsername     string `json:"bot_username,omitempty"`
	DestinationName string `json:"destination_name,omitempty"`
	ProjectID       string `json:"project_id"`
	Platform        string `json:"platform"`
	TargetKind      string `json:"target_kind,omitempty"`
	Name            string `json:"name,omitempty"`
	TargetID        string `json:"target_id"`
	ThreadID        string `json:"thread_id,omitempty"`
	Home            bool   `json:"home,omitempty"`
	DefaultSubject  string `json:"default_subject,omitempty"`
}

type SendMessageRequest struct {
	OperationID  string `json:"operation_id,omitempty"`
	ConnectionID string `json:"connection_id,omitempty"`
	Action       string `json:"action"`
	Target       string `json:"target"`
	Message      string `json:"message"`
	Subject      string `json:"subject,omitempty"`
	Limit        int    `json:"limit,omitempty"`
	Offset       int    `json:"offset,omitempty"`
}

// Targets and Accounts use the same limit and offset. Returned counts targets only.
type ChannelTargetListPage struct {
	OK         bool                           `json:"ok"`
	Targets    []ChannelTarget                `json:"targets"`
	Accounts   []models.ChannelSendingAccount `json:"accounts"`
	Limit      int                            `json:"limit"`
	Offset     int                            `json:"offset"`
	Returned   int                            `json:"returned"`
	HasMore    bool                           `json:"has_more"`
	NextOffset *int                           `json:"next_offset,omitempty"`
}

type SendMessageResult struct {
	deliveryReport bool   // Error contains a local delivery report safe to display on publication alerts.
	DeliveryID     string `json:"delivery_id,omitempty"`
	Queued         bool   `json:"queued,omitempty"`
	ConnectionID   string `json:"connection_id,omitempty"`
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
	return &ChannelMessageRouter{targets: targets, settings: settings, newID: persistence.NewID}
}

func (r *ChannelMessageRouter) SetAlertService(svc *AlertService)             { r.alerts = svc }
func (r *ChannelMessageRouter) SetSlackService(svc outboundSlackSender)       { r.slack = svc }
func (r *ChannelMessageRouter) SetTelegramService(svc outboundTelegramSender) { r.telegram = svc }
func (r *ChannelMessageRouter) SetDiscordService(svc outboundDiscordSender)   { r.discord = svc }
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

func (r *ChannelMessageRouter) projectContext(ctx context.Context) context.Context {
	if _, ok := models.PrincipalFromContext(ctx); !ok && r.authOff {
		return models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
	}
	return ctx
}

func (r *ChannelMessageRouter) requireProject(ctx context.Context, projectID string, permission authz.Permission) error {
	if r.access == nil {
		return nil
	}
	ctx = r.projectContext(ctx)
	if p, ok := models.PrincipalFromContext(ctx); !ok || p.UserID == "" {
		return authz.ErrDenied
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
	ctx = r.projectContext(ctx)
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
	accounts, err := r.targets.ListAllowAllAccounts(ctx, projectID, limit+1, offset)
	if err != nil {
		return ChannelTargetListPage{}, err
	}
	hasMore := len(stored) > limit || len(accounts) > limit
	stored = stored[:min(limit, len(stored))]
	accounts = accounts[:min(limit, len(accounts))]
	r.annotateDestinations(ctx, stored, accounts)
	out := make([]ChannelTarget, 0, len(stored))
	for _, t := range stored {
		out = append(out, ChannelTarget{
			ConnectionWarning: t.Warning, ConnectionID: t.ConnectionID, ConnectionName: t.ConnectionName,
			BotUsername: t.BotUsername, DestinationName: t.DestinationName,
			ProjectID: t.ProjectID, Platform: t.Platform, TargetKind: t.TargetKind, TargetID: t.TargetID, ThreadID: t.ThreadID,
		})
	}
	page := ChannelTargetListPage{OK: true, Targets: out, Accounts: accounts, Limit: limit, Offset: offset, Returned: len(out), HasMore: hasMore}
	if hasMore {
		next := offset + limit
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
	ctx = r.projectContext(ctx)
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
	if action != "send" && action != "reply" {
		return r.auditAndReturn(ctx, projectID, "", "", "", "", req.Message, beforeSendError("unsupported send_message action"))
	}
	if strings.TrimSpace(req.Target) == "" {
		return r.auditAndReturn(ctx, projectID, "", "", "", "", req.Message, beforeSendError("send_message requires target; call send_message with action=list to see configured targets"))
	}
	if strings.TrimSpace(req.Message) == "" {
		return r.auditAndReturn(ctx, projectID, "", "", "", "", req.Message, beforeSendError("send_message requires message"))
	}
	if action == "reply" {
		actor, _ := models.PrincipalFromContext(ctx)
		r = r.WithAuditContext(r.auditSurface, actor.UserID)
		if req.Target != "original" || req.ConnectionID != "" || req.Subject != "" || req.OperationID != "" || req.Limit != 0 || req.Offset != 0 {
			return r.auditAndReturn(ctx, projectID, "", "", "", "", req.Message, beforeSendError("Use action=reply with target=original and a message only. The task determines the account, destination and thread."))
		}
		target, ok := r.originalReplyTarget(ctx, projectID)
		if !ok {
			return r.auditAndReturn(ctx, projectID, "", "", "", "", req.Message, beforeSendError("This task has no verified original conversation available for replies."))
		}
		result := r.routeSend(ctx, projectID, req, target)
		result.Target = "original"
		return r.auditAndReturn(ctx, projectID, target.Platform, target.TargetKind, target.TargetID, target.ThreadID, req.Message, result)
	}
	// Native IDs can repeat across accounts. Scope the lookup to the task's
	// sender before checking permissions.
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
		case res.RejectedBy != "":
			result.Error = res.RejectionMessage()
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
	ctx = r.projectContext(ctx)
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
	if strings.EqualFold(strings.TrimSpace(req.Action), "reply") {
		return beforeSendError("A reply cannot specify a direct destination")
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
	resolved := fromDirectTarget(normalized)
	result := r.routeSend(ctx, projectID, req, resolved)
	return r.auditAndReturn(ctx, projectID, resolved.Platform, resolved.TargetKind, resolved.TargetID, resolved.ThreadID, req.Message, result)
}

func ExecuteSendMessageTool(ctx context.Context, router *ChannelMessageRouter, projectID string, input json.RawMessage) (string, error) {
	var req SendMessageRequest
	if err := chatcontrol.DecodeRuntimeToolInput(input, &req); err != nil {
		return "", err
	}
	if strings.EqualFold(strings.TrimSpace(req.Action), "reply") {
		// Unknown fields such as task_id or thread_id must never look like
		// successful routing overrides to the caller.
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(input, &fields); err != nil {
			return "", err
		}
		for key := range fields {
			if key != "action" && key != "target" && key != "message" {
				return "", fmt.Errorf("send_message reply accepts only action, target and message")
			}
		}
	}
	result := router.Send(ctx, projectID, req)
	if reqAction := strings.ToLower(strings.TrimSpace(req.Action)); reqAction == "list" && result.OK && result.MessageID != "" {
		return result.MessageID, nil
	}
	b, _ := json.Marshal(result)
	return string(b), nil
}

type resolvedMessageTarget struct {
	original       *channel.Origin
	ConnectionID   string `json:"connection_id,omitempty"`
	Platform       string
	TargetKind     string
	TargetID       string
	ThreadID       string
	DefaultSubject string
	DirectTarget   bool
	DirectUser     bool
}

// originalReplyTarget never consults the current execution, project defaults,
// saved destinations or other messages from the same sender.
func (r *ChannelMessageRouter) originalReplyTarget(ctx context.Context, project string) (resolvedMessageTarget, bool) {
	var none resolvedMessageTarget
	if r.task == "" || r.connections == nil {
		return none, false
	}
	o, err := r.connections.Origin(ctx, "task", r.task)
	if err != nil || o.Project != project {
		return none, false
	}
	return r.replyTargetForOrigin(o)
}

// Keep the model's availability hint in sync with route validation. An
// available route still requires current authorization at delivery time.
func (r *ChannelMessageRouter) replyTargetForOrigin(o channel.Origin) (resolvedMessageTarget, bool) {
	var none resolvedMessageTarget
	if o.ConnectionID == "" || o.Assignment == 0 || o.Revision <= 0 || o.Account == "" || o.Scope == "" || o.Principal == "" || o.Sender == "" || o.Conversation == "" {
		return none, false
	}
	t := resolvedMessageTarget{original: &o, ConnectionID: o.ConnectionID, Platform: o.Provider, TargetKind: o.TargetKind, TargetID: o.Conversation, ThreadID: o.Parent}
	if !channel.Supports(o.Provider, "send", o.TargetKind) {
		return none, false
	}
	switch o.Provider {
	case "email":
		if !r.authOff && !o.EmailVerified || !channel.ValidAddress(o.Sender) || o.Sender != o.Conversation || !strings.HasPrefix(o.EmailSession, "mail:"+o.ConnectionID+":") || o.Parent == "" || normalizeEmailMessageID(o.Parent) != o.Parent {
			return none, false
		}
	case "slack":
		if !slackNativeTargetPattern.MatchString(o.Conversation) || !slackThreadPattern.MatchString(o.Parent) || !slackUserTargetPattern.MatchString(o.Sender) || (o.TargetKind == "user") != strings.HasPrefix(o.Conversation, "D") {
			return none, false
		}
	case "discord":
		if !discordID(o.Conversation) || !discordID(o.Parent) || !discordID(o.Sender) || !discordID(o.AdmissionTarget) {
			return none, false
		}
	case "telegram":
		id, _, err := telegramDestination(o.Conversation, o.Parent)
		sender, _, senderErr := telegramDestination(o.Sender, "")
		if err != nil || senderErr != nil || sender <= 0 || id > 0 && id != sender {
			return none, false
		}
	case "x":
		if !xNumeric.MatchString(o.Sender) || o.Sender == o.Account {
			return none, false
		}
		if o.TargetKind == "user" {
			if o.Conversation != o.Sender {
				return none, false
			}
			t.ThreadID = ""
		} else if !xNumeric.MatchString(o.Parent) || !xNumeric.MatchString(o.Conversation) {
			return none, false
		}
	default:
		return none, false
	}
	return t, true
}

func (r *ChannelMessageRouter) resolveTarget(ctx context.Context, projectID, raw string) (resolvedMessageTarget, error) {
	platform, ref, threadID, err := parseSendMessageTarget(raw)
	if err != nil {
		return resolvedMessageTarget{}, err
	}
	if r.targets == nil {
		return resolvedMessageTarget{}, fmt.Errorf("no outbound channel targets are configured")
	}
	if ref == "" || strings.HasPrefix(ref, "#") {
		return resolvedMessageTarget{}, fmt.Errorf("provide an explicit %s destination ID or address", platform)
	}

	if platform == "x" && ref == "user" && xNumeric.MatchString(threadID) && r.connections != nil {
		o, err := r.connections.Resolve(ctx, projectID, "x", channel.TargetFilter(ctx))
		if err != nil || o.Assignment == 0 {
			return resolvedMessageTarget{}, channel.ErrUnavailable
		}
		return resolvedMessageTarget{Platform: "x", TargetKind: "user", TargetID: threadID, ConnectionID: o.ConnectionID}, nil
	}
	// Handle explicit user DM syntax: slack:user:<user_id> and discord:user:<user_id>.
	if (platform == "slack" || platform == "discord") && ref == "user" {
		userID := strings.TrimSpace(threadID)
		if userID == "" {
			return resolvedMessageTarget{}, fmt.Errorf("%s user DM target requires %s:user:<user_id>", platform, platform)
		}
		if err := validateOutboundUserDMTarget(platform, userID); err != nil {
			return resolvedMessageTarget{}, err
		}
		if dmTarget, dmErr := r.resolveAuthorizedDirectUserTarget(ctx, projectID, platform, userID); dmErr == nil {
			return dmTarget, nil
		}
		if !r.canResolveNative(ctx, projectID, platform) {
			return resolvedMessageTarget{}, fmt.Errorf("The %s DM recipient %s is unavailable. Check Permissions → Outbound.", platform, userID)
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
		if !r.canResolveNative(ctx, projectID, platform) {
			return resolvedMessageTarget{}, fmt.Errorf("This discord channel is unavailable. Check Permissions → Outbound or call send_message with action=list.")
		}
		return resolvedMessageTarget{Platform: platform, TargetKind: "channel", TargetID: channelID, ThreadID: channelThreadID}, nil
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
			return resolvedMessageTarget{}, fmt.Errorf("Bare Discord snowflake targets are ambiguous; use discord:channel:<channel_id>:<thread_id>")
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
		return resolvedMessageTarget{}, fmt.Errorf("This %s destination is unavailable. Check Permissions → Outbound or call send_message with action=list.", platform)
	}
	return resolvedMessageTarget{Platform: platform, TargetKind: models.DefaultChannelTargetKind(platform), TargetID: ref, ThreadID: threadID}, nil
}
func (r *ChannelMessageRouter) dispatch(ctx context.Context, req SendMessageRequest, target resolvedMessageTarget) SendMessageResult {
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
		return beforeSendError("X requires a connected OAuth 2.0 account")
	default:
		return beforeSendError("unknown platform")
	}
}

func (r *ChannelMessageRouter) auditAndReturn(ctx context.Context, projectID, platform, targetKind, targetID, threadID, message string, result SendMessageResult) SendMessageResult {
	if result.Platform == "" {
		result.Platform = platform
	}
	if result.Target == "" && platform != "" && targetID != "" {
		prefix := platform
		// Preserve the explicit kind required to reuse Discord destinations and X DMs.
		if (platform == "discord" && (targetKind == "channel" || targetKind == "user")) ||
			(platform == "x" && targetKind == "user") {
			prefix += ":" + targetKind
		}
		result.Target = formatResolvedMessageTarget(prefix, targetID, threadID)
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

func fromDirectTarget(target models.ChannelTarget) resolvedMessageTarget {
	kind := strings.ToLower(strings.TrimSpace(target.TargetKind))
	platform := strings.ToLower(strings.TrimSpace(target.Platform))
	id := strings.TrimSpace(target.TargetID)
	return resolvedMessageTarget{
		DirectTarget:   true,
		ConnectionID:   target.ConnectionID,
		Platform:       platform,
		TargetKind:     kind,
		TargetID:       id,
		ThreadID:       strings.TrimSpace(target.ThreadID),
		DefaultSubject: strings.TrimSpace(target.DefaultSubject),
		DirectUser:     kind == "user" && !isSlackDMConversation(platform, id),
	}
}

var slackNativeTargetPattern = regexp.MustCompile(`^[CGD][A-Z0-9]+$`)
var slackUserTargetPattern = regexp.MustCompile(`^U[A-Z0-9]+$`)
var discordSnowflakePattern = regexp.MustCompile(`^[0-9]+$`)

// Existing Slack DMs use user permissions but already have a conversation to post to.
func isSlackDMConversation(platform, id string) bool {
	return platform == "slack" && strings.HasPrefix(id, "D") && slackNativeTargetPattern.MatchString(id)
}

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

// NormalizeOutboundChannelTarget returns the canonical outbound destination.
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
		if isSlackDMConversation(target.Platform, target.TargetID) {
			return target, nil
		}
		return target, validateOutboundUserDMTarget(target.Platform, target.TargetID)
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
	if r.ManagedBots() && channel.IsBot(platform) {
		if err := validateOutboundUserDMTarget(platform, userID); err != nil {
			return resolvedMessageTarget{}, err
		}
		return resolvedMessageTarget{Platform: platform, TargetKind: "user", TargetID: userID, DirectUser: true}, nil
	}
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

// Resolving an address still requires final destination and action checks before delivery.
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

func formatResolvedMessageTarget(prefix, targetID, threadID string) string {
	if threadID != "" {
		return prefix + ":" + targetID + ":" + threadID
	}
	return prefix + ":" + targetID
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
