package service

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
)

// A staged installation owns its settings, clients, caches and lifecycle. Only
// dependencies wired before startup and the app's event directory are shared.
type slackInstallation struct {
	directory                         *sync.Map
	connection, lease, app, team, bot string
	client                            *slack.Client
}

const slackSettingAppID = "slack_app_id"
const slackSettingScopes = "slack_granted_scopes"
const slackPermissionScopes = "users:read,channels:read,groups:read,im:read,mpim:read"

func slackScopes(granted string) []string {
	return strings.FieldsFunc(granted, func(r rune) bool { return r == ',' || r == ' ' })
}

// A missing header means the grant is unknown. Never infer missing scopes
// from the age of a token or from the scopes requested during OAuth.
func missingSlackPermissionScopes(granted string) []string {
	scopes := slackScopes(granted)
	var missing []string
	for _, scope := range strings.Split(slackPermissionScopes, ",") {
		if !slices.Contains(scopes, scope) {
			missing = append(missing, scope)
		}
	}
	return missing
}

func slackScopeWarning(granted, mode string) string {
	if strings.TrimSpace(granted) == "" {
		return ""
	}
	missing := missingSlackPermissionScopes(granted)
	if len(missing) == 0 {
		return ""
	}
	action := "Reconnect Slack to verify users and conversations in Permissions."
	if mode == SlackBotTokenSourceManual {
		action = "Update the manual bot token to verify users and conversations in Permissions."
	}
	return action + " Missing scopes: " + strings.Join(missing, ", ") + "."
}

var slackAppPattern = regexp.MustCompile(`^xapp-[0-9]+-(A[A-Z0-9]+)-.+$`)

func slackAppTokenID(token string) string {
	parts := slackAppPattern.FindStringSubmatch(strings.TrimSpace(token))
	if len(parts) == 2 {
		return parts[1]
	}
	return ""
}

var slackTeamPattern = regexp.MustCompile(`^T[A-Z0-9]+$`)
var slackThreadPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)

func (s *SlackService) NewInstallation(ctx context.Context, settings persistence.SettingsStore) (*SlackService, error) {
	if s == nil || settings == nil || s.installation != nil {
		return nil, channel.ErrUnavailable
	}
	id, err := settings.Get(ctx, "connection_id")
	if err != nil {
		return nil, err
	}
	n := NewSlackService(settings, s.projectRepo, s.llmConfigRepo, s.taskRepo, s.execRepo, s.scheduleRepo, s.taskSvc, s.llmSvc, s.workerSvc, nil, nil, nil)
	n.installation = &slackInstallation{directory: &s.installations, connection: id}
	n.projectSvc, n.githubProjectSvc = s.projectSvc, s.githubProjectSvc
	n.memorySvc, n.agentLibraryMaintenanceSvc = s.memorySvc, s.agentLibraryMaintenanceSvc
	n.SetAutomationTemplateUpdateServices(s.automationDraftSvc, s.automationCompiler)
	n.automationGraphSvc, n.taskGoalSvc, n.agentRepo = s.automationGraphSvc, s.taskGoalSvc, s.agentRepo
	n.chatAttachmentRepo, n.threadInputRepo, n.uploadsDir = s.chatAttachmentRepo, s.threadInputRepo, s.uploadsDir
	n.chatBroadcaster, n.executionStreamHub = s.chatBroadcaster, s.executionStreamHub
	n.queuedTurnPromoter, n.queuedTaskThreadPromoter = s.queuedTurnPromoter, s.queuedTaskThreadPromoter
	n.channelChatRunner, n.channelTaskRunner = s.channelChatRunner, s.channelTaskRunner
	n.alertSvc, n.usageAnalyticsSvc, n.upcomingSvc = s.alertSvc, s.usageAnalyticsSvc, s.upcomingSvc
	n.channelMessageRouter, n.emailStatus, n.webhookRepo = s.channelMessageRouter, s.emailStatus, s.webhookRepo
	if s.httpClient != nil {
		n.httpClient = s.httpClient
	}
	if s.oauthBaseURL != "" {
		n.oauthBaseURL = s.oauthBaseURL
	}
	return n, nil
}

// VerifyInstallation runs before publication. Never fall through from a missing
// manual token to a previously authorized OAuth account.
func (s *SlackService) VerifyInstallation(ctx context.Context) (string, string, error) {
	i := s.installation
	if i == nil {
		return "", "", channel.ErrUnavailable
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if i.client != nil {
		return "", "", channel.ErrConflict
	}
	values, err := s.settingsRepo.GetMany(ctx, []string{slackSettingAppID, SlackSettingAppToken, SlackSettingBotToken, SlackSettingBotTokenOverride, SlackSettingBotTokenSource, SlackSettingBotUserID, SlackSettingTeamID})
	if err != nil {
		return "", "", err
	}
	token := strings.TrimSpace(values[SlackSettingBotToken])
	switch values[SlackSettingBotTokenSource] {
	case SlackBotTokenSourceManual:
		token = strings.TrimSpace(values[SlackSettingBotTokenOverride])
	case "", SlackBotTokenSourceOAuth:
	default:
		return "", "", channel.ErrTerminal
	}
	if token == "" {
		return "", "", channel.ErrAuthentication
	}
	appToken := strings.TrimSpace(values[SlackSettingAppToken])
	client := slack.New(token, slack.OptionAppLevelToken(appToken), slack.OptionHTTPClient(managedBotClient(s.httpClient)), slack.OptionAPIURL(strings.TrimRight(s.oauthBaseURL, "/")+"/"))
	identity, err := client.AuthTestContext(ctx)
	if err != nil {
		return "", "", slackVerifyError(ctx, err)
	}
	team, bot := identity.TeamID, identity.UserID
	if !slackTeamPattern.MatchString(team) || !slackUserTargetPattern.MatchString(bot) || identity.BotID == "" ||
		values[SlackSettingTeamID] != "" && team != values[SlackSettingTeamID] || values[SlackSettingBotUserID] != "" && bot != values[SlackSettingBotUserID] {
		return "", "", channel.ErrAuthentication
	}
	granted := strings.TrimSpace(identity.Header.Get("X-OAuth-Scopes"))
	app := ""
	if appToken != "" {
		// Slack app-level tokens include their app ID. Verify the token with
		// Slack, without connecting a competing listener during a settings test.
		app = slackAppTokenID(appToken)
		if app == "" {
			return "", "", channel.ErrAuthentication
		}
		if saved := values[slackSettingAppID]; saved != "" && saved != app {
			return "", "", channel.ErrAuthentication
		}
		// For manual credentials, bots.info can also bind the token to its
		// app when the existing grant includes users:read. Otherwise the
		// socket callback must still identify this exact bot and workspace.
		if slices.Contains(strings.Split(strings.ReplaceAll(granted, " ", ""), ","), "users:read") {
			info, err := client.GetBotInfoContext(ctx, slack.GetBotInfoParameters{Bot: identity.BotID, TeamID: team})
			if err != nil {
				return "", "", slackVerifyError(ctx, err)
			}
			if info.AppID != app || info.ID != identity.BotID || info.UserID != bot || info.Deleted {
				return "", "", channel.ErrAuthentication
			}
		}
		if _, socketURL, err := client.StartSocketModeContext(ctx); err != nil {
			// apps.connections.open requires connections:write even when Slack omits needed.
			verifyErr := slackVerifyError(ctx, err)
			if errors.Is(verifyErr, ErrSlackMissingScope) {
				return "", "", ErrSlackAppScope
			}
			return "", "", verifyErr
		} else if !strings.HasPrefix(socketURL, "wss://") {
			return "", "", channel.ErrAuthentication
		}
	}
	update := map[string]string{SlackSettingTeamID: team, SlackSettingBotUserID: bot, SlackSettingTeamName: identity.Team}
	if granted != "" {
		update[slackSettingScopes] = granted
	}
	ok, err := s.settingsRepo.CompareAndSetMany(ctx, values, update, nil)
	if err != nil {
		return "", "", err
	}
	if !ok {
		return "", "", channel.ErrConflict
	}
	channel.CaptureProfile(ctx, identity.User, "")
	i.team, i.bot, i.app, i.client = team, bot, app, client
	s.botClient = client
	return team, bot, nil
}

func slackRateLimit(err error) (time.Duration, bool) {
	var retry channel.RetryAfter
	if errors.As(err, &retry) {
		return retry.Delay, true
	}
	var throttled *slack.RateLimitedError
	if errors.As(err, &throttled) {
		return throttled.RetryAfter, true
	}
	var apiErr slack.SlackErrorResponse
	return 0, errors.As(err, &apiErr) && apiErr.Err == "ratelimited"
}

func slackVerifyError(ctx context.Context, err error) error {
	if delay, limited := slackRateLimit(err); limited {
		return botRequestRetryAfter(ctx, delay)
	}
	// Slack also returns temporary failures in HTTP 200 responses. Only
	// confirmed authentication failures should stop connection retries.
	var apiErr slack.SlackErrorResponse
	if errors.As(err, &apiErr) {
		switch apiErr.Err {
		case "missing_scope":
			if manualConnectionTest(ctx) {
				return ErrSlackMissingScope
			}
		case "invalid_auth", "not_authed", "token_revoked", "token_expired", "account_inactive":
			return channel.ErrAuthentication
		}
	}
	return botLookupError(err)
}

func (s *SlackService) StartInstallation() error {
	return s.StartInstallationContext(context.Background())
}

func (s *SlackService) StartInstallationContext(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ready := make(chan error, 1)
	wait, err := s.startInstallation(ctx, ready)
	if err != nil || !wait {
		return err
	}
	timer := time.NewTimer(10 * time.Second)
	defer timer.Stop()
	select {
	case err = <-ready:
	case <-ctx.Done():
		err = ctx.Err()
	case <-timer.C:
		err = channel.ErrUnavailable
	}
	if err != nil {
		s.StopInstallation()
	}
	return err
}

func (s *SlackService) startInstallation(ctx context.Context, ready chan<- error) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.installation
	if i == nil || i.client == nil || i.connection == "" {
		return false, channel.ErrUnavailable
	}
	if s.cancel != nil {
		return false, nil
	}
	lease, err := s.settingsRepo.Get(ctx, "lease")
	if err != nil {
		return false, err
	}
	if i.app != "" && lease == "" || i.lease != "" && i.lease != lease {
		return false, channel.ErrConflict
	}
	if i.app != "" {
		if _, loaded := i.directory.LoadOrStore(i.app+"/"+i.team, s); loaded {
			return false, channel.ErrConflict
		}
	}
	if i.lease == "" {
		i.lease = lease
	}
	s.ctx, s.cancel = context.WithCancel(ctx)
	if s.channelMessageRouter != nil {
		go s.channelMessageRouter.runInbound(s.ctx, i.connection, i.lease, s.resumeSlack)
	}
	if i.app == "" {
		s.running = true
		return false, nil
	}
	client := socketmode.New(i.client)
	s.socketClient = client
	go s.runInstallationSocket(s.ctx, client, ready)
	return true, nil
}

func (s *SlackService) StopInstallation() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.installation == nil || s.cancel == nil {
		return
	}
	s.cancel()
	i := s.installation
	i.directory.CompareAndDelete(i.app+"/"+i.team, s)
	s.running, s.socketClient, s.cancel = false, nil, nil
}

func (s *SlackService) runInstallationSocket(ctx context.Context, client *socketmode.Client, ready chan<- error) {
	notify := func(err error) {
		if ready != nil {
			ready <- err
			ready = nil
		}
	}
	defer notify(channel.ErrUnavailable)
	done := make(chan struct{})
	go func() { defer close(done); _ = client.RunContext(ctx) }()
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		if s.socketClient == client {
			s.running = false
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case e, ok := <-client.Events:
			if !ok {
				return
			}
			switch e.Type {
			case socketmode.EventTypeConnected, socketmode.EventTypeConnecting, socketmode.EventTypeInvalidAuth, socketmode.EventTypeConnectionError:
				s.mu.Lock()
				if s.socketClient == client {
					s.running = e.Type == socketmode.EventTypeConnected
					if s.running {
						notify(nil)
					} else if e.Type == socketmode.EventTypeInvalidAuth {
						notify(channel.ErrAuthentication)
					} else if e.Type == socketmode.EventTypeConnectionError {
						notify(channel.ErrUnavailable)
					}
				}
				s.mu.Unlock()
			default:
				s.routeInstallationSocket(ctx, client, e)
			}
		}
	}
}

// Socket Mode sends an app's envelopes to any socket for that app. Dispatch
// using the verified destination's own generation, credentials and lease.
func (s *SlackService) routeInstallationSocket(ctx context.Context, client *socketmode.Client, evt socketmode.Event) {
	if ctx.Err() != nil {
		return
	}
	event, ok := evt.Data.(slackevents.EventsAPIEvent)
	if !ok || event.APIAppID != s.installation.app {
		if evt.Request != nil && client != nil {
			_ = client.Ack(*evt.Request)
		}
		return
	}
	entry, ok := s.installation.directory.Load(event.APIAppID + "/" + event.TeamID)
	if !ok {
		return
	}
	target := entry.(*SlackService)
	target.mu.RLock()
	active := target.ctx
	target.mu.RUnlock()
	if active != nil && active.Err() == nil {
		target.handleSocketEvent(active, client, evt)
	}
}

func (i *slackInstallation) accepts(e slackevents.EventsAPIEvent) bool {
	if e.TeamID != i.team || i.app == "" || e.APIAppID != i.app {
		return false
	}
	callback, ok := e.Data.(*slackevents.EventsAPICallbackEvent)
	if !ok || callback == nil || len(callback.Authorizations) == 0 {
		return false
	}
	for _, a := range callback.Authorizations {
		if a.IsBot && a.TeamID == i.team && a.UserID == i.bot {
			return true
		}
	}
	return false
}

// Slack can throttle a lookup, opening a DM or the post itself. Only a
// confirmed rate limit makes an otherwise unconfirmed post safe to retry.
func slackDeliveryError(err, fallback error) error {
	if delay, limited := slackRateLimit(err); limited {
		return botRetryAfter(delay)
	}
	return fallback
}

// ValidateMember is a read-only, installation-scoped lookup. A missing provider
// read grant is not evidence of membership.
func (s *SlackService) ValidateMember(ctx context.Context, field, id string) error {
	return s.validateSlackMember(ctx, field, id, false)
}

func (s *SlackService) validateSlackMember(ctx context.Context, field, id string, sending bool) error {
	// An existing grant may include write access without directory reads.
	// Only the policy-authorized send path may defer that check to Slack.
	lookupError := func(err error) error {
		if !sending {
			return botLookupError(err)
		}
		var slackErr slack.SlackErrorResponse
		if errors.As(err, &slackErr) && slackErr.Err == "missing_scope" {
			return nil
		}
		return slackDeliveryError(err, channel.ErrUnavailable)
	}
	i := s.installation
	if i == nil || i.client == nil {
		return channel.ErrUnavailable
	}
	switch field {
	case "inbound.sender", "inbound.user", "outbound.user":
		if field == "outbound.user" && strings.HasPrefix(id, "D") && slackNativeTargetPattern.MatchString(id) {
			c, err := i.client.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: id})
			if err != nil {
				return lookupError(err)
			}
			if c.ID == id && c.IsIM && !c.IsUserDeleted && (c.ContextTeamID == "" || c.ContextTeamID == i.team) {
				return s.validateSlackMember(ctx, "inbound.user", c.User, sending)
			}
		} else if slackUserTargetPattern.MatchString(id) && id != i.bot {
			u, err := i.client.GetUserInfoContext(ctx, id)
			if err != nil {
				return lookupError(err)
			}
			if u.ID == id && u.TeamID == i.team && !u.Deleted && !u.IsBot {
				channel.CaptureProfile(ctx, u.Name, u.RealName)
				return nil
			}
		}
	case "inbound.channel", "outbound.channel":
		if !slackNativeTargetPattern.MatchString(id) || strings.HasPrefix(id, "D") {
			return channel.ErrUnavailable
		}
		c, err := i.client.GetConversationInfoContext(ctx, &slack.GetConversationInfoInput{ChannelID: id})
		if err != nil {
			return lookupError(err)
		}
		if c.ID == id && !c.IsArchived && !c.IsIM && (c.IsMember || c.IsMpIM) && (c.ContextTeamID == "" || c.ContextTeamID == i.team) {
			channel.CaptureProfile(ctx, "", c.Name)
			return nil
		}
	}
	return channel.ErrUnavailable
}

// Only definitive post failures identify a rejection. Slack also returns
// internal errors in successful HTTP responses without confirming delivery.
func slackPostRejected(err error) bool {
	var status slack.StatusCodeError
	if errors.As(err, &status) {
		return botPostRejected(status.Code)
	}
	var api slack.SlackErrorResponse
	if errors.As(err, &api) {
		switch api.Err {
		case "not_in_channel", "channel_not_found", "is_archived", "missing_scope", "no_permission",
			"restricted_action", "restricted_action_read_only_channel", "restricted_action_thread_locked",
			"restricted_action_non_threadable_channel", "restricted_action_thread_only_channel", "invalid_auth", "not_authed",
			"account_inactive", "token_revoked", "token_expired", "msg_too_long", "thread_not_found",
			"invalid_blocks", "cannot_reply_to_message", "invalid_arguments", "no_text":
			return true
		}
	}
	return false
}

func (s *SlackService) DeliverInstallation(ctx context.Context, a channel.Action) error {
	s.mu.RLock()
	stopped := s.ctx != nil && s.ctx.Err() != nil
	s.mu.RUnlock()
	if stopped || ctx.Err() != nil {
		return channel.ErrUnavailable
	}
	i, o := s.installation, a.Origin
	if i == nil || i.client == nil || i.connection == "" || o.Provider != "slack" ||
		o.ConnectionID != i.connection || o.Account != i.bot || o.Scope != i.team ||
		strings.TrimSpace(a.Body) == "" || a.Thread != "" && !slackThreadPattern.MatchString(a.Thread) {
		return channel.ErrUnavailable
	}
	target := a.Target
	switch a.Operation {
	case "reply", "ack":
		if !a.IsOriginalReply() && !s.IsSendResponsesEnabled(ctx) || !slackUserTargetPattern.MatchString(o.Sender) || !slackNativeTargetPattern.MatchString(target) ||
			a.Kind != o.TargetKind || target != o.Conversation || a.Thread == "" || a.Thread != o.Parent ||
			a.Kind != "channel" && a.Kind != "user" || (a.Kind == "user") != strings.HasPrefix(target, "D") {
			return channel.ErrUnavailable
		}
	case "send":
		field := "outbound." + a.Kind
		if strings.HasPrefix(target, "D") {
			field = "outbound.user"
		}
		if err := s.validateSlackMember(ctx, field, target, true); err != nil {
			return err
		}
		if a.Kind == "user" && slackUserTargetPattern.MatchString(target) {
			if a.Thread != "" || target == i.bot {
				return channel.ErrUnavailable
			}
			dm, _, _, err := i.client.OpenConversationContext(ctx, &slack.OpenConversationParameters{ReturnIM: true, Users: []string{target}})
			if err != nil {
				return slackDeliveryError(err, channel.ErrUnavailable)
			}
			if dm == nil || !strings.HasPrefix(dm.ID, "D") || !slackNativeTargetPattern.MatchString(dm.ID) || dm.User != "" && dm.User != target {
				return channel.ErrUnavailable
			}
			target = dm.ID
		} else if !slackNativeTargetPattern.MatchString(target) || a.Kind != "channel" && !(a.Kind == "user" && strings.HasPrefix(target, "D")) {
			return channel.ErrUnavailable
		}
	default:
		return channel.ErrUnavailable
	}
	_, timestamp, err := i.client.PostMessageContext(ctx, target, slack.MsgOptionPostMessageParameters(slack.PostMessageParameters{ThreadTimestamp: a.Thread}), slack.MsgOptionText(a.Body, false))
	if err != nil || timestamp == "" {
		if slackPostRejected(err) {
			return errBotMessageRejected
		}
		return slackDeliveryError(err, errors.New("Slack message delivery unconfirmed"))
	}
	return nil
}

func (s *SlackService) InstallationTools(o channel.Origin, taskID string) *llmcontracts.RuntimeTools {
	if o.Provider != "slack" || o.ConnectionID == "" || o.Project == "" || s.installation != nil && o.ConnectionID != s.installation.connection {
		return nil
	}
	return s.buildSlackActionToolRuntimeForTask(o.Project, taskID, slackActionContext{TeamID: o.Scope, ChannelID: o.Conversation, ThreadTS: o.Parent, UserID: o.Sender, origin: o}, nil)
}
