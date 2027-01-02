package service

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	"github.com/openvibely/openvibely/internal/httpclient"
	"github.com/openvibely/openvibely/internal/httpretry"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmoutput "github.com/openvibely/openvibely/internal/llm/output"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/util"
	"github.com/openvibely/openvibely/pkg/attachmentcontext"
	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
)

const (
	SlackSettingClientID         = "slack_client_id"
	SlackSettingClientSecret     = "slack_client_secret"
	SlackSettingAppToken         = "slack_app_token"
	SlackSettingBotToken         = "slack_bot_token"
	SlackSettingBotTokenOverride = "slack_bot_token_override"
	SlackSettingBotTokenSource   = "slack_bot_token_source"
	SlackSettingBotUserID        = "slack_bot_user_id"
	SlackSettingTeamID           = "slack_team_id"
	SlackSettingTeamName         = "slack_team_name"
	SlackSettingConnectedAt      = "slack_connected_at"
	SlackSettingOAuthState       = "slack_oauth_state"
	SlackSettingSendResponses    = "slack_send_responses"

	SlackBotTokenSourceOAuth  = "oauth"
	SlackBotTokenSourceManual = "manual"

	defaultSlackAPIBaseURL  = "https://slack.com/api"
	slackPreACKTimeout      = 2500 * time.Millisecond
	slackChatHistoryLimit   = 50
	slackMaxFileSize        = 10 << 20
	slackMaxFilesPerMessage = 3
)

var slackMentionRegex = regexp.MustCompile(`<@[^>]+>`)

type SlackConnectionStatus struct {
	Configured bool
	Connected  bool
	Running    bool

	TeamID    string
	TeamName  string
	BotUserID string

	HasClientID         bool
	HasClientSecret     bool
	HasAppToken         bool
	HasBotToken         bool
	HasBotTokenOverride bool
	BotTokenSource      string
}

// SlackService manages Slack OAuth, Socket Mode event processing, and
// Slack-origin task completion notifications.
type SlackService struct {
	installation  *slackInstallation
	installations sync.Map
	localServiceGate
	settingsRepo               persistence.SettingsStore
	projectRepo                persistence.ProjectStore
	projectSvc                 *ProjectService
	githubProjectSvc           GitHubProjectCloneProvider
	memorySvc                  *MemoryService
	agentLibraryMaintenanceSvc *AgentLibraryMaintenanceService
	llmConfigRepo              persistence.LLMConfigStore
	taskRepo                   persistence.TaskStore
	execRepo                   persistence.ExecutionStore
	scheduleRepo               persistence.ScheduleStore
	chatAttachmentRepo         persistence.ChatAttachmentStore
	taskSvc                    *TaskService
	taskGoalSvc                *TaskGoalService
	llmSvc                     *LLMService
	workerSvc                  *WorkerService
	automationGraphSvc         *AutomationGraphService
	automationDraftSvc         *AutomationDraftService
	automationCompiler         *AutomationCompiler
	slackUserProjectRepo       persistence.SlackUserProjectStore
	slackTaskContextRepo       persistence.SlackTaskContextStore
	slackInboundReceiptRepo    persistence.SlackInboundReceiptStore
	threadInputRepo            persistence.ThreadInputStore
	slackAuthRepo              persistence.SlackAuthStore
	agentRepo                  persistence.AgentStore
	chatBroadcaster            *events.ChatBroadcaster
	executionStreamHub         *events.ExecutionStreamHub
	queuedTurnPromoter         func(projectID string)
	queuedTaskThreadPromoter   func(taskID string)
	channelChatRunner          ChannelChatRunner
	channelTaskRunner          ChannelTaskRunner
	alertSvc                   *AlertService
	usageAnalyticsSvc          *UsageAnalyticsService
	upcomingSvc                *UpcomingService
	channelMessageRouter       *ChannelMessageRouter
	emailStatus                func(context.Context, string) EmailConnectionStatus
	webhookRepo                persistence.WebhookStore
	uploadsDir                 string

	httpClient   *http.Client
	oauthBaseURL string

	mu                                   sync.RWMutex
	projectSelectionMutationMu           sync.Mutex
	botClient                            *slack.Client
	socketClient                         *socketmode.Client
	running                              bool
	ctx                                  context.Context
	cancel                               context.CancelFunc
	userProjects                         map[string]string
	projectSelectionGeneration           uint64
	beforeActiveProjectCachePopulateHook func()
	processedMessageEvents               map[string]time.Time
	processingMessageEvents              map[string]struct{}
	cleanupMessageEvents                 map[string]struct{}
	postMessageFn                        func(channelID, threadTS, text string) (string, error)
	openConversationFn                   func(userID string) (string, error)
	processIncomingMessageFn             func(msg slackIncomingMessage)
	processIncomingMessageResultFn       func(msg slackIncomingMessage) bool
	ackSocketRequestFn                   func(*socketmode.Client, socketmode.Request)
	createQueuedInputFn                  func(context.Context, *models.ThreadInput) (bool, error)
	createExecutionFn                    func(context.Context, *models.Execution) (bool, error)
	createFirstTurnExecutionFn           func(context.Context, persistence.Tx, *models.Execution) error
	deleteProvisionalTaskFn              func(context.Context, string) error
	downloadSlackAttachmentsFn           func(context.Context, []slackIncomingFile) (string, []models.Attachment, []models.ChatAttachment, error)
	savePendingAttachmentsFn             func([]models.ChatAttachment) (string, error)
	cleanupAttachmentSourcesFn           func([]models.ChatAttachment)
	preACKTimeout                        time.Duration
	cleanupRetryDelay                    time.Duration
}

func NewSlackService(
	settingsRepo persistence.SettingsStore,
	projectRepo persistence.ProjectStore,
	llmConfigRepo persistence.LLMConfigStore,
	taskRepo persistence.TaskStore,
	execRepo persistence.ExecutionStore,
	scheduleRepo persistence.ScheduleStore,
	taskSvc *TaskService,
	llmSvc *LLMService,
	workerSvc *WorkerService,
	slackUserProjectRepo persistence.SlackUserProjectStore,
	slackTaskContextRepo persistence.SlackTaskContextStore,
	slackAuthRepo persistence.SlackAuthStore,
) *SlackService {
	return &SlackService{

		settingsRepo:         settingsRepo,
		projectRepo:          projectRepo,
		llmConfigRepo:        llmConfigRepo,
		taskRepo:             taskRepo,
		execRepo:             execRepo,
		scheduleRepo:         scheduleRepo,
		taskSvc:              taskSvc,
		llmSvc:               llmSvc,
		workerSvc:            workerSvc,
		slackUserProjectRepo: slackUserProjectRepo,
		slackTaskContextRepo: slackTaskContextRepo,
		slackAuthRepo:        slackAuthRepo,
		httpClient:           httpclient.New(httpclient.MessagingTimeout),

		oauthBaseURL:            defaultSlackAPIBaseURL,
		uploadsDir:              "uploads",
		userProjects:            make(map[string]string),
		processedMessageEvents:  make(map[string]time.Time),
		processingMessageEvents: make(map[string]struct{}),
		cleanupMessageEvents:    make(map[string]struct{}),
		preACKTimeout:           slackPreACKTimeout,
		cleanupRetryDelay:       100 * time.Millisecond,
	}
}

func (s *SlackService) SetProjectCreationServices(projectSvc *ProjectService, githubSvc GitHubProjectCloneProvider, memorySvc *MemoryService, agentLibraryMaintenanceSvc *AgentLibraryMaintenanceService) {
	s.projectSvc = projectSvc
	if projectSvc != nil {
		projectSvc.RegisterProjectSelectionCacheInvalidator(s)
	}
	s.githubProjectSvc = githubSvc
	s.memorySvc = memorySvc
	s.agentLibraryMaintenanceSvc = agentLibraryMaintenanceSvc
}

func (s *SlackService) SetChatBroadcaster(cb *events.ChatBroadcaster) {
	s.chatBroadcaster = cb
}

func (s *SlackService) SetExecutionStreamHub(hub *events.ExecutionStreamHub) {
	s.executionStreamHub = hub
}

func (s *SlackService) SetUsageAnalyticsService(svc *UsageAnalyticsService) {
	s.usageAnalyticsSvc = svc
}

func (s *SlackService) SetThreadInputRepo(repo persistence.ThreadInputStore) {
	s.threadInputRepo = repo
}

func (s *SlackService) SetSlackInboundReceiptRepo(repo persistence.SlackInboundReceiptStore) {
	s.slackInboundReceiptRepo = repo
}

func (s *SlackService) SetChatAttachmentRepo(repo persistence.ChatAttachmentStore) {
	s.chatAttachmentRepo = repo
}

func (s *SlackService) SetUploadsDir(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	s.uploadsDir = dir
}

func (s *SlackService) SetAgentRepo(repo persistence.AgentStore) {
	s.agentRepo = repo
}

func (s *SlackService) SetQueuedTurnPromoter(promoter func(projectID string)) {
	s.queuedTurnPromoter = promoter
}

func (s *SlackService) SetQueuedTaskThreadPromoter(promoter func(taskID string)) {
	s.queuedTaskThreadPromoter = promoter
}

func (s *SlackService) SetChannelChatRunner(runner ChannelChatRunner) {
	s.channelChatRunner = runner
}

func (s *SlackService) SetChannelTaskRunner(runner ChannelTaskRunner) {
	s.channelTaskRunner = runner
}

func (s *SlackService) SetAlertService(svc *AlertService) {
	s.alertSvc = svc
}

func (s *SlackService) SetUpcomingService(svc *UpcomingService) {
	s.upcomingSvc = svc
}

func (s *SlackService) SetAutomationGraphService(svc *AutomationGraphService) {
	s.automationGraphSvc = svc
}

func (s *SlackService) SetAutomationTemplateUpdateServices(drafts *AutomationDraftService, compiler *AutomationCompiler) {
	s.automationDraftSvc = drafts
	s.automationCompiler = compiler
}

func (s *SlackService) SetChannelMessageRouter(router *ChannelMessageRouter) {
	s.channelMessageRouter = router
}

func (s *SlackService) SetEmailStatusProvider(provider func(context.Context, string) EmailConnectionStatus) {
	s.emailStatus = provider
}

func (s *SlackService) SetWebhookRepo(repo persistence.WebhookStore) {
	s.webhookRepo = repo
}

// SetTaskGoalService injects the task goal service so Slack can execute
// goal-related chat-control tools with the same durable TaskGoalService
// behavior as web/API chat.
func (s *SlackService) SetTaskGoalService(svc *TaskGoalService) {
	s.taskGoalSvc = svc
}

func (s *SlackService) IsRunning() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running && (s.installation == nil || s.ctx != nil && s.ctx.Err() == nil)
}

func (s *SlackService) Start() error {
	if s.installation != nil {
		return s.StartInstallation()
	}
	if !s.startAllowed() {
		return nil
	}
	listenerCtx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	appToken := s.getSetting(listenerCtx, SlackSettingAppToken)
	botToken := s.resolveBotToken(listenerCtx)
	if strings.TrimSpace(appToken) == "" || strings.TrimSpace(botToken) == "" {
		return nil
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.startAllowed() {
		return nil
	}
	if s.running {
		return nil
	}

	botClient := slack.New(botToken, slack.OptionAppLevelToken(appToken), slack.OptionHTTPClient(s.httpClient))
	socketClient := socketmode.New(botClient)
	ctx, cancel := context.WithCancel(listenerCtx)

	s.botClient = botClient
	s.socketClient = socketClient
	s.ctx = ctx
	s.cancel = cancel
	s.running = true

	go s.runSocketLoop(ctx, socketClient)
	go socketClient.RunContext(ctx)

	applog.Infof("[slack] socket mode started")
	return nil
}

func (s *SlackService) Stop() {
	if s.installation != nil {
		s.StopInstallation()
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running {
		return
	}
	if s.cancel != nil {
		s.cancel()
	}
	s.running = false
	s.socketClient = nil
	s.botClient = nil
	applog.Infof("[slack] socket mode stopped")
}

func (s *SlackService) ReloadFromSettings(ctx context.Context) error {
	s.Stop()
	return s.Start()
}

func (s *SlackService) GetConnectionStatus(ctx context.Context) (SlackConnectionStatus, error) {
	clientID := strings.TrimSpace(s.getSetting(ctx, SlackSettingClientID))
	clientSecret := strings.TrimSpace(s.getSetting(ctx, SlackSettingClientSecret))
	appToken := strings.TrimSpace(s.getSetting(ctx, SlackSettingAppToken))
	oauthBotToken := strings.TrimSpace(s.getSetting(ctx, SlackSettingBotToken))
	overrideBotToken := strings.TrimSpace(s.getSetting(ctx, SlackSettingBotTokenOverride))
	botToken := strings.TrimSpace(s.resolveBotToken(ctx))
	teamID := strings.TrimSpace(s.getSetting(ctx, SlackSettingTeamID))
	teamName := strings.TrimSpace(s.getSetting(ctx, SlackSettingTeamName))
	botUserID := strings.TrimSpace(s.getSetting(ctx, SlackSettingBotUserID))
	botTokenSource := s.getBotTokenSource(ctx)

	status := SlackConnectionStatus{
		HasClientID:         clientID != "",
		HasClientSecret:     clientSecret != "",
		HasAppToken:         appToken != "",
		HasBotToken:         botToken != "",
		HasBotTokenOverride: overrideBotToken != "",
		BotTokenSource:      botTokenSource,
		TeamID:              teamID,
		TeamName:            teamName,
		BotUserID:           botUserID,
		Running:             s.IsRunning(),
	}
	status.Configured = status.HasClientID || status.HasClientSecret || status.HasAppToken || status.HasBotToken
	status.Connected = oauthBotToken != "" || (botTokenSource == SlackBotTokenSourceManual && overrideBotToken != "")
	return status, nil
}

func (s *SlackService) ConnectURL(ctx context.Context, redirectURI string) (string, error) {
	ctx, accessErr := channelCredentialPrincipalContext(ctx, s.workerSvc)
	if accessErr != nil {
		return "", accessErr
	}
	clientID := strings.TrimSpace(s.getSetting(ctx, SlackSettingClientID))
	clientSecret := strings.TrimSpace(s.getSetting(ctx, SlackSettingClientSecret))
	if clientID == "" || clientSecret == "" {
		return "", fmt.Errorf("slack client id and client secret are required")
	}

	state, err := generateOAuthState()
	if err != nil {
		return "", fmt.Errorf("generate oauth state: %w", err)
	}
	if err := s.setSetting(ctx, SlackSettingOAuthState, state); err != nil {
		return "", fmt.Errorf("save oauth state: %w", err)
	}

	v := url.Values{}
	v.Set("client_id", clientID)
	v.Set("scope", "app_mentions:read,channels:history,groups:history,im:history,mpim:history,chat:write,im:write,files:read,"+slackPermissionScopes)
	v.Set("redirect_uri", redirectURI)
	v.Set("state", state)
	return "https://slack.com/oauth/v2/authorize?" + v.Encode(), nil
}

func (s *SlackService) HandleOAuthCallback(ctx context.Context, code, state, redirectURI string) error {
	ctx, accessErr := channelCredentialPrincipalContext(ctx, s.workerSvc)
	if accessErr != nil {
		return accessErr
	}
	code = strings.TrimSpace(code)
	state = strings.TrimSpace(state)
	if code == "" || state == "" {
		return fmt.Errorf("missing oauth code or state")
	}

	if s.settingsRepo == nil {
		return fmt.Errorf("settings repository not configured")
	}
	keys := []string{SlackSettingOAuthState, SlackSettingClientID, SlackSettingClientSecret, SlackSettingBotToken, SlackSettingBotTokenOverride, SlackSettingBotTokenSource, SlackSettingBotUserID, SlackSettingTeamID, SlackSettingSendResponses}
	if s.installation != nil {
		keys = append(keys, SlackSettingAppToken, slackSettingAppID)
	}
	expected, err := s.settingsRepo.GetMany(ctx, keys)
	if err != nil {
		return fmt.Errorf("read slack oauth settings: %w", err)
	}
	for _, key := range keys {
		if _, ok := expected[key]; !ok {
			expected[key] = ""
		}
	}
	expectedState := strings.TrimSpace(expected[SlackSettingOAuthState])
	if expectedState == "" || state != expectedState {
		return fmt.Errorf("invalid oauth state")
	}

	clientID := strings.TrimSpace(expected[SlackSettingClientID])
	clientSecret := strings.TrimSpace(expected[SlackSettingClientSecret])
	if clientID == "" || clientSecret == "" {
		return fmt.Errorf("slack client id and client secret are required")
	}

	form := url.Values{}
	form.Set("code", code)
	form.Set("client_id", clientID)
	form.Set("client_secret", clientSecret)
	form.Set("redirect_uri", redirectURI)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(s.oauthBaseURL, "/")+"/oauth.v2.access", strings.NewReader(form.Encode()))
	if err != nil {
		return fmt.Errorf("create oauth request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var resp *http.Response
	if s.installation != nil {
		// A managed Save exchanges a single-use code. Report throttling to the user.
		resp, err = managedBotClient(s.httpClient).Do(req.WithContext(withManualConnectionTest(ctx)))
	} else {
		resp, err = httpretry.DoRequest(s.httpClient, req)
	}
	if err != nil {
		return fmt.Errorf("exchange oauth code: %w", err)
	}
	defer resp.Body.Close()
	if s.installation != nil && (resp.StatusCode >= 500 || resp.StatusCode == http.StatusRequestTimeout) {
		return ErrConnectionTestTemporary
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read oauth response: %w", err)
	}

	var payload struct {
		OK          bool   `json:"ok"`
		Error       string `json:"error"`
		AppID       string `json:"app_id"`
		AccessToken string `json:"access_token"`
		Scope       string `json:"scope"`
		BotUserID   string `json:"bot_user_id"`
		Team        struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"team"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		return fmt.Errorf("decode oauth response: %w", err)
	}
	if !payload.OK {
		if s.installation != nil {
			switch payload.Error {
			case "ratelimited":
				return channel.RetryAfter{Delay: httpretry.RetryAfter(resp.Header)}
			case "missing_scope":
				return ErrSlackMissingScope
			case "invalid_client_id", "bad_client_secret", "invalid_auth":
				return channel.ErrAuthentication
			case "internal_error", "service_unavailable":
				return ErrConnectionTestTemporary
			}
		}
		if payload.Error == "" {
			payload.Error = "oauth exchange failed"
		}
		return fmt.Errorf("slack oauth error: %s", payload.Error)
	}
	if strings.TrimSpace(payload.AccessToken) == "" {
		return fmt.Errorf("oauth response missing bot access token")
	}
	botUserID := strings.TrimSpace(payload.BotUserID)
	teamID := strings.TrimSpace(payload.Team.ID)
	teamName := strings.TrimSpace(payload.Team.Name)
	if botUserID == "" || teamID == "" || teamName == "" {
		return fmt.Errorf("oauth response missing Slack bot or team identity")
	}

	if s.installation != nil {
		if expected[SlackSettingTeamID] != "" && teamID != expected[SlackSettingTeamID] || expected[SlackSettingBotUserID] != "" && botUserID != expected[SlackSettingBotUserID] {
			return channel.ErrAuthentication
		}
		if payload.AppID == "" || expected[slackSettingAppID] != "" && payload.AppID != expected[slackSettingAppID] ||
			expected[SlackSettingAppToken] != "" && slackAppTokenID(expected[SlackSettingAppToken]) != payload.AppID {
			return channel.ErrAuthentication
		}
	}
	oauthSettings := map[string]string{
		SlackSettingBotToken:       strings.TrimSpace(payload.AccessToken),
		SlackSettingBotTokenSource: SlackBotTokenSourceOAuth,
		SlackSettingBotUserID:      botUserID,
		SlackSettingTeamID:         teamID,
		SlackSettingTeamName:       teamName,
		SlackSettingConnectedAt:    time.Now().UTC().Format(time.RFC3339),
		SlackSettingOAuthState:     "",
	}
	if s.installation != nil {
		oauthSettings[slackSettingAppID] = payload.AppID
		oauthSettings[slackSettingScopes] = strings.TrimSpace(payload.Scope)
	}
	if strings.TrimSpace(expected[SlackSettingSendResponses]) == "" {
		oauthSettings[SlackSettingSendResponses] = "true"
	}
	updated, err := s.settingsRepo.CompareAndSetMany(ctx, expected, oauthSettings, nil)
	if err != nil {
		return fmt.Errorf("save slack oauth settings: %w", err)
	}
	if !updated {
		return fmt.Errorf("slack configuration changed during OAuth, please reconnect")
	}

	// Managed OAuth stages credentials only. VerifyInstallation and the shared
	// revision check must succeed before the active installation is replaced.
	if s.installation != nil {
		return nil
	}
	// The legacy socket reads the default organization's credentials at startup.
	if actor, ok := models.PrincipalFromContext(ctx); ok && actor.OrgID != "" && actor.OrgID != models.DefaultOrgID {
		return nil
	}
	return s.ReloadFromSettings(ctx)
}

func (s *SlackService) Disconnect(ctx context.Context) error {
	ctx, accessErr := channelCredentialPrincipalContext(ctx, s.workerSvc)
	if accessErr != nil {
		return accessErr
	}
	if s.settingsRepo == nil {
		return fmt.Errorf("settings repository not configured")
	}
	if err := s.settingsRepo.SetMany(ctx, map[string]string{SlackSettingBotToken: "",
		SlackSettingBotTokenOverride: "",
		SlackSettingBotTokenSource:   SlackBotTokenSourceOAuth,
		SlackSettingBotUserID:        "",
		SlackSettingTeamID:           "",
		SlackSettingTeamName:         "",
		SlackSettingConnectedAt:      "",
		SlackSettingOAuthState:       ""}); err != nil {
		return err
	}
	s.Stop()
	return nil
}

func (s *SlackService) TestConnection(ctx context.Context) error {
	ctx, accessErr := channelCredentialPrincipalContext(ctx, s.workerSvc)
	if accessErr != nil {
		return accessErr
	}
	botToken := strings.TrimSpace(s.resolveBotToken(ctx))
	if botToken == "" {
		return errSlackBotTokenMissing
	}
	client := slack.New(botToken)
	if _, err := client.AuthTestContext(ctx); err != nil {
		return fmt.Errorf("auth test failed: %w", err)
	}
	return nil
}

func (s *SlackService) IsSendResponsesEnabled(ctx context.Context) bool {
	val := s.getSetting(ctx, SlackSettingSendResponses)
	if strings.TrimSpace(val) == "" {
		return true
	}
	return strings.TrimSpace(strings.ToLower(val)) != "false"
}

func (s *SlackService) SendTaskCompletionToThread(ctx context.Context, channelID, threadTS, taskTitle, output, errMsg, userID string) {
	if !s.IsSendResponsesEnabled(ctx) || channelID == "" {
		return
	}
	var message string
	if errMsg != "" {
		message = fmt.Sprintf("❌ *Task failed:* %s\n\n%s", taskTitle, util.Truncate(errMsg, 500))
	} else {
		cleaned := llmoutput.CleanChatOutputForDisplay(output)
		if cleaned == "" {
			cleaned = "(No output)"
		}
		message = fmt.Sprintf("✅ *Task completed:* %s\n\n%s", taskTitle, util.Truncate(cleaned, 3500))
	}
	if err := s.sendSlackMessage(channelID, threadTS, message); err != nil {
		applog.Infof("[slack] send completion notification failed for channel=%s thread=%s user=%s: %v", channelID, threadTS, userID, err)
	}
}

func (s *SlackService) SendTaskCompletionNotification(ctx context.Context, task models.Task, output string, errMsg string) {
	if !s.channelMessageRouter.LegacyAllowed(ctx, task.ProjectID, "slack") {
		return
	}
	if task.CreatedVia != models.TaskOriginSlack && task.ID != "" && s.taskRepo != nil {
		loaded, err := s.taskRepo.GetByID(ctx, task.ID)
		if err == nil && loaded != nil {
			task = *loaded
		}
	}
	if task.CreatedVia != models.TaskOriginSlack {
		return
	}
	if task.Category == models.CategoryChat {
		return
	}
	if !s.IsSendResponsesEnabled(ctx) {
		return
	}
	if s.slackTaskContextRepo == nil {
		return
	}
	ctxRecord, err := s.slackTaskContextRepo.GetByTaskID(ctx, task.ID)
	if err != nil || ctxRecord == nil {
		return
	}

	var message string
	if errMsg != "" {
		message = fmt.Sprintf("❌ *Task failed:* %s\n\n%s", task.Title, util.Truncate(errMsg, 500))
	} else {
		cleaned := llmoutput.CleanChatOutputForDisplay(output)
		if cleaned == "" {
			cleaned = "(No output)"
		}
		message = fmt.Sprintf("✅ *Task completed:* %s\n\n%s", task.Title, util.Truncate(cleaned, 3500))
	}

	if err := s.sendSlackMessage(ctxRecord.SlackChannelID, ctxRecord.SlackThreadTS, message); err != nil {
		applog.Infof("[slack] send completion notification failed for task=%s: %v", task.ID, err)
	}
}

func (s *SlackService) runSocketLoop(ctx context.Context, client *socketmode.Client) {
	for {
		select {
		case <-ctx.Done():
			return
		case evt, ok := <-client.Events:
			if !ok {
				return
			}
			s.handleSocketEvent(ctx, client, evt)
		}
	}
}

func (s *SlackService) handleSocketEvent(ctx context.Context, client *socketmode.Client, evt socketmode.Event) {
	if evt.Request == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}
	requestCtx, cancel := context.WithCancel(ctx)
	timeout := s.preACKTimeout
	if timeout <= 0 {
		timeout = slackPreACKTimeout
	}
	preACKTimer := time.AfterFunc(timeout, cancel)
	defer func() {
		preACKTimer.Stop()
		cancel()
	}()

	var ackOnce sync.Once
	ack := func() {
		ackOnce.Do(func() {
			preACKTimer.Stop()
			if s.ackSocketRequestFn != nil {
				s.ackSocketRequestFn(client, *evt.Request)
				return
			}
			if client != nil {
				_ = client.Ack(*evt.Request)
			}
		})
	}
	if evt.Type != socketmode.EventTypeEventsAPI {
		ack() // Unsupported request-bearing envelopes are terminally ignored.
		return
	}

	eventsAPIEvent, ok := evt.Data.(slackevents.EventsAPIEvent)
	if !ok || eventsAPIEvent.Type != slackevents.CallbackEvent {
		ack() // Malformed and unsupported envelopes are terminally ignored.
		return
	}

	if s.installation != nil && !s.installation.accepts(eventsAPIEvent) {
		ack()
		return
	}
	teamID := strings.TrimSpace(eventsAPIEvent.TeamID)
	switch e := eventsAPIEvent.InnerEvent.Data.(type) {
	case *slackevents.AppMentionEvent:
		if e == nil {
			ack()
			return
		}
		s.handleAppMention(requestCtx, teamID, *e, ack)
	case slackevents.AppMentionEvent:
		s.handleAppMention(requestCtx, teamID, e, ack)
	case *slackevents.MessageEvent:
		if e == nil {
			ack()
			return
		}
		s.handleMessageEvent(requestCtx, teamID, *e, ack)
	case slackevents.MessageEvent:
		s.handleMessageEvent(requestCtx, teamID, e, ack)
	default:
		ack() // Events the integration intentionally does not support are terminal.
	}
}

func (s *SlackService) handleAppMention(ctx context.Context, teamID string, event slackevents.AppMentionEvent, ackFns ...func()) {
	ack := firstSlackAck(ackFns)
	if s.installation != nil && (event.UserTeam != "" && event.UserTeam != teamID || event.SourceTeam != "" && event.SourceTeam != teamID) {
		ack()
		return
	}
	if strings.TrimSpace(event.User) == "" {
		ack()
		return
	}
	if strings.TrimSpace(event.BotID) != "" {
		ack()
		return
	}
	botUserIDValue, err := s.getSettingValue(ctx, SlackSettingBotUserID)
	if err != nil {
		applog.Infof("[slack] bot user ID lookup failed: %v", err)
		return
	}
	botUserID := strings.TrimSpace(botUserIDValue)
	if botUserID != "" && strings.TrimSpace(event.User) == botUserID {
		ack()
		return
	}

	files := slackIncomingFilesFromAppMention(event)
	text := slackMessageTextOrAttachmentPrompt(sanitizeSlackText(event.Text), len(files) > 0)
	if text == "" {
		ack()
		return
	}

	threadTS := strings.TrimSpace(event.ThreadTimeStamp)
	if threadTS == "" {
		threadTS = strings.TrimSpace(event.TimeStamp)
	}

	eventKey := slackIncomingEventKey(teamID, event.Channel, event.TimeStamp, event.User)
	if eventKey == "" {
		ack()
		return
	}

	s.processIncoming(ctx, slackIncomingMessage{
		BotID:     botUserID,
		TeamID:    teamID,
		ChannelID: strings.TrimSpace(event.Channel),
		ThreadTS:  threadTS,
		UserID:    strings.TrimSpace(event.User),
		Text:      text,
		Source:    "slack",
		EventKey:  eventKey,
		Files:     files,
	}, ack)
}

func (s *SlackService) handleMessageEvent(ctx context.Context, teamID string, event slackevents.MessageEvent, ackFns ...func()) {
	ack := firstSlackAck(ackFns)
	channelType := strings.TrimSpace(event.ChannelType)
	if s.installation != nil && (event.UserTeam != "" && event.UserTeam != teamID || event.SourceTeam != "" && event.SourceTeam != teamID) {
		ack()
		return
	}
	if strings.TrimSpace(event.User) == "" {
		ack()
		return
	}
	if strings.TrimSpace(event.BotID) != "" {
		ack()
		return
	}
	if subtype := strings.TrimSpace(event.SubType); subtype != "" && subtype != "file_share" {
		ack()
		return
	}
	botUserIDValue, err := s.getSettingValue(ctx, SlackSettingBotUserID)
	if err != nil {
		applog.Infof("[slack] bot user ID lookup failed: %v", err)
		return
	}
	botUserID := strings.TrimSpace(botUserIDValue)
	if botUserID != "" && strings.TrimSpace(event.User) == botUserID {
		ack()
		return
	}
	if s.installation != nil && (channelType == "im") != strings.HasPrefix(event.Channel, "D") {
		ack()
		return
	}
	if channelType != "im" && !slackMessageMentionsBot(event, botUserID) {
		ack()
		return
	}

	files := slackIncomingFilesFromMessage(event.Message)
	text := slackMessageTextOrAttachmentPrompt(sanitizeSlackText(event.Text), len(files) > 0)
	if text == "" {
		ack()
		return
	}

	threadTS := strings.TrimSpace(event.ThreadTimeStamp)
	if threadTS == "" {
		threadTS = strings.TrimSpace(event.TimeStamp)
	}
	eventTS := strings.TrimSpace(event.TimeStamp)
	if eventTS == "" && event.Message != nil {
		eventTS = strings.TrimSpace(event.Message.Timestamp)
	}

	if threadTS == "" {
		threadTS = eventTS
	}
	eventKey := slackIncomingEventKey(teamID, event.Channel, eventTS, event.User)
	if eventKey == "" {
		ack()
		return
	}

	s.processIncoming(ctx, slackIncomingMessage{
		BotID:     botUserID,
		TeamID:    teamID,
		ChannelID: strings.TrimSpace(event.Channel),
		ThreadTS:  threadTS,
		UserID:    strings.TrimSpace(event.User),
		Text:      text,
		Source:    "slack",
		EventKey:  eventKey,
		Files:     files,
	}, ack)
}

type slackIncomingMessage struct {
	BotID     string
	TeamID    string
	ChannelID string
	ThreadTS  string
	UserID    string
	Text      string
	Source    string
	EventKey  string
	Files     []slackIncomingFile
}

type slackIncomingFile struct {
	ID                 string
	Name               string
	Title              string
	Mimetype           string
	Size               int
	URLPrivate         string
	URLPrivateDownload string
	FileAccess         string
	Thumb360           string
	Thumb480           string
	Thumb720           string
	Thumb960           string
	Thumb1024          string
}

func firstSlackAck(ackFns []func()) func() {
	if len(ackFns) > 0 && ackFns[0] != nil {
		return ackFns[0]
	}
	return func() {}
}

func (msg slackIncomingMessage) botMessage() botMessage {
	kind, target := "channel", msg.ChannelID
	if strings.HasPrefix(target, "D") {
		kind, target = "user", msg.UserID
	}
	return botMessage{provider: "slack", scope: msg.TeamID, account: msg.BotID, sender: msg.UserID, conversation: msg.ChannelID, parent: msg.ThreadTS, kind: kind, target: target, id: msg.EventKey}
}

func (s *SlackService) processIncoming(ctx context.Context, msg slackIncomingMessage, ack func()) {
	event := msg.botMessage()
	if i := s.installation; i != nil {
		if i.connection == "" || i.lease == "" || i.team != msg.TeamID || i.bot != msg.BotID {
			return
		}
		if !msg.validSlackRoute() {
			ack()
			return
		}
		event.connection, event.lease, event.thread = i.connection, i.lease, msg.ThreadTS
		payload, err := json.Marshal(msg.inboundPayload())
		if err != nil {
			return
		}
		event.payload = payload
	}
	if managed, done := s.channelMessageRouter.receiveBot(ctx, event, func(ctx context.Context, project string) (context.Context, error) {
		if s.installation != nil {
			return ctx, authz.ErrDenied
		}
		ctx, err := s.senderPrincipalContext(ctx, msg)
		if err != nil {
			return ctx, err
		}
		if s.slackAuthRepo != nil {
			ok, err := s.slackAuthRepo.IsAuthorizedAnywhere(ctx, msg.UserID)
			if err != nil {
				return ctx, err
			}
			if !ok {
				return ctx, authz.ErrDenied
			}
		}
		return ctx, nil
	}, func(ctx context.Context) bool {
		handed := false
		s.processIncomingMessageWithHandoff(ctx, msg, func() { handed = true }, true)
		return handed
	}); managed {
		if done {
			ack()
		}
		return
	}

	if s.installation != nil {
		return
	}
	var err error
	ctx, err = s.senderPrincipalContext(ctx, msg)
	if err != nil {
		applog.Infof("[slack] sender identity denied: %v", err)
		return
	}

	claimed, durableDuplicate := s.claimIncomingMessage(msg)
	if durableDuplicate {
		ack()
		return
	}
	if !claimed {
		return
	}
	if s.slackInboundReceiptRepo != nil && strings.TrimSpace(msg.EventKey) != "" {
		alreadyHandedOff, err := s.slackInboundReceiptRepo.Exists(ctx, msg.EventKey)
		if err != nil {
			applog.Infof("[slack] check durable event receipt failed key=%s: %v", msg.EventKey, err)
			s.finishIncomingMessage(msg, false)
			return
		}
		if alreadyHandedOff {
			s.finishIncomingMessage(msg, true)
			ack()
			return
		}
	}

	handedOff := false
	onDurableHandoff := func() {
		if handedOff {
			return
		}
		handedOff = true
		s.finishIncomingMessage(msg, true)
		ack()
	}
	if s.processIncomingMessageResultFn != nil {
		if s.processIncomingMessageResultFn(msg) {
			onDurableHandoff()
		}
	} else if s.processIncomingMessageFn != nil {
		s.processIncomingMessageFn(msg)
		onDurableHandoff()
	} else {
		s.processIncomingMessageWithHandoff(ctx, msg, onDurableHandoff, true)
	}
	if !handedOff {
		s.finishIncomingMessage(msg, false)
	}
}

const slackEventDedupeTTL = 10 * time.Minute

func slackIncomingEventKey(teamID, channelID, eventTS, userID string) string {
	channelID = strings.TrimSpace(channelID)
	eventTS = strings.TrimSpace(eventTS)
	userID = strings.TrimSpace(userID)
	if channelID == "" || eventTS == "" || userID == "" {
		return ""
	}
	return strings.Join([]string{
		strings.TrimSpace(teamID),
		channelID,
		eventTS,
		userID,
	}, "|")
}

func (s *SlackService) claimIncomingMessage(msg slackIncomingMessage) (claimed bool, durableDuplicate bool) {
	key := strings.TrimSpace(msg.EventKey)
	if key == "" {
		return true, false
	}

	now := time.Now()
	cutoff := now.Add(-slackEventDedupeTTL)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.processedMessageEvents == nil {
		s.processedMessageEvents = make(map[string]time.Time)
	}
	if s.processingMessageEvents == nil {
		s.processingMessageEvents = make(map[string]struct{})
	}
	if processedAt, ok := s.processedMessageEvents[key]; ok && processedAt.After(cutoff) {
		applog.Infof("[slack] ignoring duplicate Slack message event key=%s", key)
		return false, true
	}
	if _, ok := s.processingMessageEvents[key]; ok {
		return false, false
	}
	for eventKey, processedAt := range s.processedMessageEvents {
		if processedAt.Before(cutoff) {
			delete(s.processedMessageEvents, eventKey)
		}
	}
	s.processingMessageEvents[key] = struct{}{}
	return true, false
}

func (s *SlackService) finishIncomingMessage(msg slackIncomingMessage, durable bool) {
	key := strings.TrimSpace(msg.EventKey)
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !durable {
		if _, cleanupPending := s.cleanupMessageEvents[key]; cleanupPending {
			return
		}
		delete(s.processingMessageEvents, key)
		return
	}
	delete(s.processingMessageEvents, key)
	s.processedMessageEvents[key] = time.Now()
}

func (s *SlackService) beginIncomingMessageCleanup(msg slackIncomingMessage) {
	key := strings.TrimSpace(msg.EventKey)
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cleanupMessageEvents == nil {
		s.cleanupMessageEvents = make(map[string]struct{})
	}
	s.cleanupMessageEvents[key] = struct{}{}
}

func (s *SlackService) finishIncomingMessageCleanup(msg slackIncomingMessage) {
	key := strings.TrimSpace(msg.EventKey)
	if key == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cleanupMessageEvents, key)
	delete(s.processingMessageEvents, key)
}

func (s *SlackService) cleanupProvisionalTask(ctx context.Context, msg slackIncomingMessage, taskID, reason string) {
	defer s.finishIncomingMessageCleanup(msg)
	// Cleanup outlives the socket deadline, but must retain the sender and Slack binding.
	ctx = context.WithoutCancel(ctx)
	deleteTask := s.deleteProvisionalTaskFn
	if deleteTask == nil {
		deleteTask = s.taskRepo.Delete
	}
	delay := s.cleanupRetryDelay
	if delay <= 0 {
		delay = 100 * time.Millisecond
	}
	for {
		err := deleteTask(ctx, taskID)
		if err == nil {
			return
		}
		if errors.Is(err, persistence.ErrProjectDenied) || errors.Is(err, persistence.ErrOrgDenied) {
			applog.Infof("[slack] cleanup %s denied task=%s: %v", reason, taskID, err)
			return
		}
		applog.Infof("[slack] cleanup %s task failed task=%s; retrying: %v", reason, taskID, err)
		time.Sleep(delay)
	}
}

func slackIncomingFilesFromAppMention(event slackevents.AppMentionEvent) []slackIncomingFile {
	files := slackIncomingFilesFromSlackFiles(event.Files)
	files = append(files, slackIncomingFilesFromAttachments(event.Attachments)...)
	files = append(files, slackIncomingFilesFromBlocks(event.Blocks)...)
	return dedupeSlackIncomingFiles(files)
}

func slackIncomingFilesFromSlackFiles(files []slack.File) []slackIncomingFile {
	if len(files) == 0 {
		return nil
	}
	out := make([]slackIncomingFile, 0, len(files))
	for _, f := range files {
		out = append(out, slackIncomingFileFromSlackFile(f))
	}
	return out
}

func slackIncomingFileFromSlackFile(f slack.File) slackIncomingFile {
	return slackIncomingFile{
		ID:                 f.ID,
		Name:               f.Name,
		Title:              f.Title,
		Mimetype:           f.Mimetype,
		Size:               f.Size,
		URLPrivate:         f.URLPrivate,
		URLPrivateDownload: f.URLPrivateDownload,
		Thumb360:           f.Thumb360,
		Thumb480:           f.Thumb480,
		Thumb720:           f.Thumb720,
		Thumb960:           f.Thumb960,
		Thumb1024:          f.Thumb1024,
	}
}

func slackIncomingFilesFromMessage(msg *slack.Msg) []slackIncomingFile {
	if msg == nil {
		return nil
	}
	files := slackIncomingFilesFromSlackFiles(msg.Files)
	files = append(files, slackIncomingFilesFromAttachments(msg.Attachments)...)
	files = append(files, slackIncomingFilesFromBlocks(msg.Blocks)...)
	return dedupeSlackIncomingFiles(files)
}

func slackIncomingFilesFromAttachments(attachments []slack.Attachment) []slackIncomingFile {
	if len(attachments) == 0 {
		return nil
	}
	var files []slackIncomingFile
	for _, att := range attachments {
		name := strings.TrimSpace(att.Title)
		if name == "" {
			name = strings.TrimSpace(att.Fallback)
		}
		if slackIsTrustedFileURL(att.ImageURL) {
			files = append(files, slackIncomingFile{
				Name:       name,
				Title:      att.Title,
				Mimetype:   mediaTypeFromSlackFilename(name),
				Size:       att.ImageBytes,
				URLPrivate: att.ImageURL,
			})
		}
		if slackIsTrustedFileURL(att.ThumbURL) {
			files = append(files, slackIncomingFile{
				Name:       name,
				Title:      att.Title,
				Mimetype:   mediaTypeFromSlackFilename(name),
				Size:       att.ImageBytes,
				URLPrivate: att.ThumbURL,
			})
		}
		files = append(files, slackIncomingFilesFromBlocks(att.Blocks)...)
	}
	return files
}

func slackIncomingFilesFromBlocks(blocks slack.Blocks) []slackIncomingFile {
	if len(blocks.BlockSet) == 0 {
		return nil
	}
	var files []slackIncomingFile
	for _, block := range blocks.BlockSet {
		imageBlock, ok := block.(*slack.ImageBlock)
		if !ok || imageBlock == nil {
			continue
		}
		name := ""
		if imageBlock.Title != nil {
			name = strings.TrimSpace(imageBlock.Title.Text)
		}
		if name == "" {
			name = strings.TrimSpace(imageBlock.AltText)
		}
		if imageBlock.SlackFile != nil {
			file := slackIncomingFile{
				ID:       strings.TrimSpace(imageBlock.SlackFile.ID),
				Name:     name,
				Title:    name,
				Mimetype: mediaTypeFromSlackFilename(name),
			}
			if slackIsTrustedFileURL(imageBlock.SlackFile.URL) {
				file.URLPrivate = strings.TrimSpace(imageBlock.SlackFile.URL)
			}
			if file.ID != "" || file.URLPrivate != "" {
				files = append(files, file)
			}
			continue
		}
		if slackIsTrustedFileURL(imageBlock.ImageURL) {
			files = append(files, slackIncomingFile{
				Name:       name,
				Title:      name,
				Mimetype:   mediaTypeFromSlackFilename(name),
				URLPrivate: strings.TrimSpace(imageBlock.ImageURL),
			})
		}
	}
	return files
}

func dedupeSlackIncomingFiles(files []slackIncomingFile) []slackIncomingFile {
	if len(files) == 0 {
		return nil
	}
	// Indexes map an ID or private URL to the position of the kept entry.
	// Entries with neither an ID nor a URL are keyed by name and title only.
	seenIDs := make(map[string]int, len(files))
	seenURLs := make(map[string]int, len(files)*2)
	seenNames := make(map[string]bool, len(files))
	out := make([]slackIncomingFile, 0, len(files))
	for _, f := range files {
		id := strings.TrimSpace(f.ID)
		urls := make([]string, 0, 2)
		for _, u := range []string{f.URLPrivate, f.URLPrivateDownload} {
			if u = strings.TrimSpace(u); u != "" {
				urls = append(urls, u)
			}
		}
		if id == "" && len(urls) == 0 {
			nameKey := strings.TrimSpace(f.Name) + "|" + strings.TrimSpace(f.Title)
			if seenNames[nameKey] {
				continue
			}
			seenNames[nameKey] = true
			out = append(out, f)
			continue
		}
		// Match by ID first. A shared URL can link a URL-only reference to
		// an upload, but must never merge two distinct file IDs.
		pos := -1
		if id != "" {
			if p, ok := seenIDs[id]; ok {
				pos = p
			}
		}
		for _, u := range urls {
			if pos >= 0 {
				break
			}
			if p, ok := seenURLs[u]; ok {
				existingID := strings.TrimSpace(out[p].ID)
				if id != "" && existingID != "" && id != existingID {
					continue
				}
				pos = p
			}
		}
		if pos >= 0 {
			fillMissingSlackIncomingFileFields(&out[pos], f)
		} else {
			out = append(out, f)
			pos = len(out) - 1
		}
		if id != "" {
			if _, ok := seenIDs[id]; !ok {
				seenIDs[id] = pos
			}
		}
		for _, u := range urls {
			if _, ok := seenURLs[u]; !ok {
				seenURLs[u] = pos
			}
		}
	}
	return out
}

// fillMissingSlackIncomingFileFields fills fields that dst lacks from src. Existing values
// in dst are kept, so the first occurrence's position and primary fields win.
func fillMissingSlackIncomingFileFields(dst *slackIncomingFile, src slackIncomingFile) {
	fill := func(d *string, s string) {
		if *d == "" {
			*d = s
		}
	}
	fill(&dst.ID, strings.TrimSpace(src.ID))
	fill(&dst.Name, src.Name)
	fill(&dst.Title, src.Title)
	fill(&dst.Mimetype, src.Mimetype)
	fill(&dst.URLPrivate, strings.TrimSpace(src.URLPrivate))
	fill(&dst.URLPrivateDownload, strings.TrimSpace(src.URLPrivateDownload))
	fill(&dst.FileAccess, src.FileAccess)
	fill(&dst.Thumb360, src.Thumb360)
	fill(&dst.Thumb480, src.Thumb480)
	fill(&dst.Thumb720, src.Thumb720)
	fill(&dst.Thumb960, src.Thumb960)
	fill(&dst.Thumb1024, src.Thumb1024)
	if dst.Size == 0 {
		dst.Size = src.Size
	}
}

func (s *SlackService) recordQueuedAttachmentFailure(ctx context.Context, projectID, agentID string, msg slackIncomingMessage, msgText string) {
	if s.taskRepo == nil || s.execRepo == nil {
		if s.chatBroadcaster != nil {
			s.chatBroadcaster.Publish(events.ChatEvent{ActorUserID: models.ActorUserID(ctx), Type: events.ChatNewMessage, ProjectID: projectID, Message: msg.Text, Source: msg.Source, Queued: true, HasAttachments: len(msg.Files) > 0})
		}
		return
	}
	task := &models.Task{
		ProjectID:  projectID,
		Title:      fmt.Sprintf("Slack %s: %s", time.Now().Format("15:04:05.000"), util.Truncate(msg.Text, 47)),
		Prompt:     msg.Text,
		Status:     models.StatusPending,
		Category:   models.CategoryChat,
		AgentID:    &agentID,
		CreatedVia: models.TaskOriginSlack,
	}
	if err := s.taskRepo.Create(ctx, task); err != nil {
		applog.Infof("[slack] create queued attachment failure task failed: %v", err)
		if s.chatBroadcaster != nil {
			s.chatBroadcaster.Publish(events.ChatEvent{ActorUserID: models.ActorUserID(ctx), Type: events.ChatNewMessage, ProjectID: projectID, Message: msg.Text, Source: msg.Source, Queued: true, HasAttachments: len(msg.Files) > 0})
		}
		return
	}
	if s.slackTaskContextRepo != nil {
		if err := s.slackTaskContextRepo.Upsert(ctx, &models.SlackTaskContext{
			TaskID:         task.ID,
			SlackTeamID:    msg.TeamID,
			SlackChannelID: msg.ChannelID,
			SlackThreadTS:  msg.ThreadTS,
			SlackUserID:    msg.UserID,
		}); err != nil {
			applog.Infof("[slack] create queued attachment failure context failed task=%s: %v", task.ID, err)
		}
	}
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: agentID, Status: models.ExecRunning, PromptSent: msg.Text}
	if err := s.execRepo.Create(ctx, exec); err != nil {
		applog.Infof("[slack] create queued attachment failure execution failed task=%s: %v", task.ID, err)
		_ = s.taskRepo.Delete(ctx, task.ID)
		if s.chatBroadcaster != nil {
			s.chatBroadcaster.Publish(events.ChatEvent{ActorUserID: models.ActorUserID(ctx), Type: events.ChatNewMessage, ProjectID: projectID, Message: msg.Text, Source: msg.Source, Queued: true, HasAttachments: len(msg.Files) > 0})
		}
		return
	}
	channelCompletionFunc("slack", s.execRepo, s.taskRepo, s.executionStreamHub, s.queuedTurnPromoter)(ctx, exec.ID, task.ID, "", msgText, 0, 0)
	if s.chatBroadcaster != nil {
		s.chatBroadcaster.Publish(events.ChatEvent{ActorUserID: exec.AuthorUserID, Type: events.ChatNewMessage, ProjectID: projectID, ExecID: exec.ID, AuthorName: channelEventAuthor(s.taskSvc, exec.AuthorName), TaskID: task.ID, Message: msg.Text, Source: msg.Source, HasAttachments: len(msg.Files) > 0})
	}
}

func (s *SlackService) processIncomingMessage(msg slackIncomingMessage) {
	s.processIncomingMessageWithHandoff(context.Background(), msg, func() {}, false)
}

func (s *SlackService) processIncomingMessageWithHandoff(parent context.Context, msg slackIncomingMessage, onDurableHandoff func(), asyncPreACKFailures bool) {
	msg.Text = slackMessageTextOrAttachmentPrompt(msg.Text, len(msg.Files) > 0)
	if msg.ChannelID == "" || msg.UserID == "" || strings.TrimSpace(msg.Text) == "" {
		onDurableHandoff() // Valid envelope with unusable message content is terminal.
		return
	}
	if s.taskRepo == nil || s.execRepo == nil || s.llmConfigRepo == nil || s.llmSvc == nil || s.taskSvc == nil || s.projectRepo == nil {
		applog.Infof("[slack] incoming message ignored: service dependencies are not fully configured")
		if s.installation != nil {
			failInbound(parent, "provider unavailable", false)
			return
		}
		onDurableHandoff() // Configuration errors are not transient event persistence failures.
		return
	}

	if parent == nil {
		parent = context.Background()
	}
	delivery, managed := parent.Value(botDeliveryKey{}).(channel.Event)
	ctx := parent
	if i := s.installation; i != nil {
		o := delivery.Origin
		if !managed || o.ConnectionID != i.connection || o.Scope != i.team || o.Account != i.bot ||
			o.Sender != msg.UserID || o.Project == "" || o.Conversation != msg.ChannelID || o.Parent != msg.ThreadTS {
			return
		}
		ctx = context.WithValue(parent, botProjectKey{}, o.Project)
	} else {
		var identityErr error
		ctx, identityErr = s.senderPrincipalContext(parent, msg)
		if identityErr != nil {
			applog.Infof("[slack] sender identity denied: %v", identityErr)
			return
		}
	}
	durableHandoff := onDurableHandoff
	notifyPreACKFailure := func(notify func()) {
		if notify == nil {
			return
		}
		if asyncPreACKFailures {
			go notify()
			return
		}
		notify()
	}
	start := time.Now()

	projectID, err := s.getActiveProject(ctx, msg.TeamID, msg.UserID)
	if err != nil {
		applog.Infof("[slack] active project lookup failed user=%s team=%s: %v", msg.UserID, msg.TeamID, err)
		return
	}
	if projectID == "" {
		durableHandoff()
		_ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, "No active project found. Please create a project first in the web UI.")
		return
	}
	authorized := managed
	var authErr error
	if !authorized {
		authorized, authErr = s.checkAuthorizationResult(ctx, projectID, msg.UserID)
	}
	if authErr != nil {
		applog.Infof("[slack] authorization lookup failed user=%s team=%s project=%s: %v", msg.UserID, msg.TeamID, projectID, authErr)
		return
	}
	if !authorized {
		durableHandoff()
		applog.Infof("[slack] unauthorized access blocked for user=%s team=%s project=%s", msg.UserID, msg.TeamID, projectID)
		_ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, "You are not authorized to use Slack access for this project. Contact the project owner to get access.")
		return
	}

	if identity, ok := models.SlackIngressIdentityFromContext(ctx); ok && identity.ProjectID != projectID {
		return
	}
	if s.installation == nil {
		msg.Files = s.resolveSlackIncomingFilesForRouting(ctx, msg.Files)
	}
	var recordAttachmentFailure func(context.Context, string, string)
	if !asyncPreACKFailures {
		recordAttachmentFailure = func(ctx context.Context, agentID, msgText string) {
			s.recordQueuedAttachmentFailure(ctx, projectID, agentID, msg, msgText)
		}
	}
	var createDurableFirstTurn func(context.Context, *models.Task, *models.Execution, []models.ChatAttachment) (bool, error)
	if s.createExecutionFn == nil && s.slackInboundReceiptRepo != nil && strings.TrimSpace(msg.EventKey) != "" {
		createDurableFirstTurn = func(ctx context.Context, task *models.Task, execution *models.Execution, attachments []models.ChatAttachment) (bool, error) {
			alreadyHandedOff, err := s.slackInboundReceiptRepo.WithHandoff(ctx, msg.EventKey, func(tx persistence.Tx) error {
				if err := s.taskRepo.CreateInTx(ctx, tx, task); err != nil {
					return err
				}
				if s.slackTaskContextRepo != nil {
					if err := s.slackTaskContextRepo.UpsertInTx(ctx, tx, &models.SlackTaskContext{
						TaskID:         task.ID,
						SlackTeamID:    msg.TeamID,
						SlackChannelID: msg.ChannelID,
						SlackThreadTS:  msg.ThreadTS,
						SlackUserID:    msg.UserID,
					}); err != nil {
						return err
					}
				}
				execution.TaskID = task.ID
				if s.createFirstTurnExecutionFn != nil {
					if err := s.createFirstTurnExecutionFn(ctx, tx, execution); err != nil {
						return err
					}
				} else if err := s.execRepo.CreateInTx(ctx, tx, execution); err != nil {
					return err
				}
				if len(attachments) > 0 && s.chatAttachmentRepo == nil {
					return fmt.Errorf("chat attachment repository is unavailable")
				}
				for i := range attachments {
					attachments[i].ExecutionID = execution.ID
					if err := s.chatAttachmentRepo.CreateInTx(ctx, tx, &attachments[i]); err != nil {
						return err
					}
				}
				return nil
			})
			if err == nil && !alreadyHandedOff && len(attachments) > 0 {
				attachmentcontext.Invalidate(attachmentcontext.ChatProjectKey(task.ProjectID))
			}
			return alreadyHandedOff, err
		}
	}
	runChannelChatIngress(ctx, channelChatIngressOptions{
		Router:          s.channelMessageRouter,
		PromoteQueued:   s.queuedTurnPromoter,
		Platform:        "slack",
		ProjectID:       projectID,
		Message:         msg.Text,
		Source:          msg.Source,
		Surface:         chatcontrol.SurfaceSlack,
		HasAttachments:  len(msg.Files) > 0,
		Start:           start,
		TaskRepo:        s.taskRepo,
		ExecRepo:        s.execRepo,
		ThreadInputRepo: s.threadInputRepo,
		LLMConfigRepo:   s.llmConfigRepo,
		ChatBroadcaster: s.chatBroadcaster,
		UploadsDir:      s.uploadsDir,
		TaskSvc:         s.taskSvc,
		ScheduleRepo:    s.scheduleRepo,
		AgentRepo:       s.agentRepo,
		ProjectRepo:     s.projectRepo,
		DownloadAttachments: func(ctx context.Context) (channelChatIngressDownloadResult, error) {
			if len(msg.Files) == 0 {
				return channelChatIngressDownloadResult{}, nil
			}
			attCtx, imgAtts, chatAtts, err := s.downloadSlackAttachmentsBounded(ctx, msg.Files)
			if err != nil && s.installation != nil {
				// Transport errors can include private file URLs.
				err = errors.New("Slack attachment download failed")
			}
			return channelChatIngressDownloadResult{AttachmentContext: attCtx, ImageAttachments: imgAtts, ChatAttachments: chatAtts}, err
		},
		IncomingAttachmentsNeedVision:     func() bool { return slackIncomingFilesRequireVision(msg.Files) },
		SavePendingAttachmentsWithContext: s.saveChatAttachmentsToPendingSessionBounded,
		CleanupAttachmentSources:          s.cleanupSlackAttachmentSourcesBounded,
		CleanupPendingSession:             s.cleanupSlackPendingSessionBounded,
		FindActiveExecution:               s.execRepo.FindLatestActiveChatExecution,
		RecordAttachmentFailure:           recordAttachmentFailure,
		NewQueuedInput: func() *models.ThreadInput {
			return &models.ThreadInput{SlackTeamID: msg.TeamID, SlackChannelID: msg.ChannelID, SlackThreadTS: msg.ThreadTS, SlackUserID: msg.UserID}
		},
		CreateQueuedInput: func(ctx context.Context, input *models.ThreadInput) (bool, error) {
			if s.createQueuedInputFn != nil {
				return s.createQueuedInputFn(ctx, input)
			}
			if s.threadInputRepo == nil {
				return false, fmt.Errorf("thread input repository is not configured")
			}
			if s.slackInboundReceiptRepo == nil || strings.TrimSpace(msg.EventKey) == "" {
				return false, s.threadInputRepo.CreateQueued(ctx, input)
			}
			return s.slackInboundReceiptRepo.WithHandoff(ctx, msg.EventKey, func(tx persistence.Tx) error {
				return s.threadInputRepo.CreateQueuedInTx(ctx, tx, input)
			})
		},
		OnAttachmentDownloadFailed: func(_ context.Context, msgText string) {
			notifyPreACKFailure(func() { _ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, "⚠️ "+msgText) })
		},
		OnAttachmentStoreFailed: func(_ context.Context, msgText string) {
			notifyPreACKFailure(func() { _ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, "⚠️ "+msgText) })
		},
		OnModelSelectionFailed: func(_ context.Context, err error) {
			notifyPreACKFailure(func() {
				_ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, fmt.Sprintf("Error selecting model: %v", err))
			})
		},
		OnActiveLookupFailed: func(context.Context) {
			notifyPreACKFailure(func() {
				_ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, "Error checking active chat response. Please try again.")
			})
		},
		OnQueueFailure: func(context.Context) {
			notifyPreACKFailure(func() {
				_ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, "Error queueing your message. Please try again.")
			})
		},
		OnQueued: func(context.Context) {
			_ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, "Queued. I'll send this after the current response finishes.")
		},
		OnDurableHandoff: durableHandoff,
		FirstTurn: channelChatIngressFirstTurnOptions{
			ChatAttachmentRepo:        s.chatAttachmentRepo,
			Task:                      &models.Task{Title: fmt.Sprintf("Slack %s: %s", time.Now().Format("15:04:05.000"), util.Truncate(msg.Text, 47)), CreatedVia: models.TaskOriginSlack},
			PrepareDurableAttachments: s.publishSlackFirstTurnAttachmentsBounded,
			CreateDurableFirstTurn:    createDurableFirstTurn,
			ReplyContext:              ChannelReplyContext{Source: models.TaskOriginSlack, SlackTeamID: msg.TeamID, SlackChannelID: msg.ChannelID, SlackThreadTS: msg.ThreadTS, SlackUserID: msg.UserID},
			CreateExecution: func(ctx context.Context, execution *models.Execution) (bool, error) {
				if s.createExecutionFn != nil {
					return s.createExecutionFn(ctx, execution)
				}
				if s.slackInboundReceiptRepo == nil || strings.TrimSpace(msg.EventKey) == "" {
					return false, s.execRepo.Create(ctx, execution)
				}
				return s.slackInboundReceiptRepo.WithHandoff(ctx, msg.EventKey, func(tx persistence.Tx) error {
					return s.execRepo.CreateInTx(ctx, tx, execution)
				})
			},
			RuntimeToolsForTask: func(taskID string) *llmcontracts.RuntimeTools {
				if s.installation != nil {
					return s.InstallationTools(delivery.Origin, taskID)
				}
				return s.buildSlackActionToolRuntimeForTask(projectID, taskID, slackActionContext{
					TeamID:    msg.TeamID,
					ChannelID: msg.ChannelID,
					ThreadTS:  msg.ThreadTS,
					UserID:    msg.UserID,
				}, nil)
			},
			ChannelChatRunner: s.channelChatRunner,
			CreateTaskContext: func(ctx context.Context, taskID string) error {
				if s.slackTaskContextRepo == nil {
					return nil
				}
				return s.slackTaskContextRepo.Upsert(ctx, &models.SlackTaskContext{TaskID: taskID, SlackTeamID: msg.TeamID, SlackChannelID: msg.ChannelID, SlackThreadTS: msg.ThreadTS, SlackUserID: msg.UserID})
			},
			CleanupProvisionalTask: func(ctx context.Context, taskID, reason string) {
				if !asyncPreACKFailures {
					cleanupChannelChatProvisionalTask(ctx, "slack", s.taskRepo, taskID, reason)
					return
				}
				s.beginIncomingMessageCleanup(msg)
				go s.cleanupProvisionalTask(ctx, msg, taskID, reason)
			},
			CompleteExecution: channelCompletionFunc("slack", s.execRepo, s.taskRepo, s.executionStreamHub, s.queuedTurnPromoter),
			LinkAttachments:   s.linkAttachmentsToExecution, AttachmentContextAndImages: slackAttachmentContextAndImages,
			ListChatHistory: func(ctx context.Context, projectID string) ([]models.Execution, error) {
				return s.execRepo.ListChatHistory(ctx, projectID, slackChatHistoryLimit)
			},
			FilterChatHistory: filterSlackChatHistory,
			OnTaskCreateFailure: func(context.Context) {
				notifyPreACKFailure(func() {
					_ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, "Error processing your message. Please try again.")
				})
			},
			OnTaskContextFailure: func(context.Context) {
				notifyPreACKFailure(func() {
					_ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, "Error processing your message. Please try again.")
				})
			},
			OnExecutionCreateFailure: func(context.Context) {
				notifyPreACKFailure(func() {
					_ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, "Error processing your message. Please try again.")
				})
			},
			OnAttachmentLinkFailure: func(_ context.Context, msgText string) {
				notifyPreACKFailure(func() {
					_ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, "⚠️ "+msgText)
				})
			},
			OnRunnerUnavailable: func(_ context.Context, msgText string, _ int) {
				_ = s.sendSlackMessage(msg.ChannelID, msg.ThreadTS, msgText)
			},
		},
	})
	return
}

type slackActionContext struct {
	origin    channel.Origin
	TeamID    string
	ChannelID string
	ThreadTS  string
	UserID    string
}

func (s *SlackService) buildSlackActionToolRuntimeForTask(projectID, callerTaskID string, actionCtx slackActionContext, collector *channelActionSummaryCollector) *llmcontracts.RuntimeTools {
	handlers := s.slackActionHandlersForTask(projectID, callerTaskID, actionCtx, collector)
	tools := buildFullChannelActionToolRuntime(chatcontrol.SurfaceSlack, handlers)
	if actionCtx.origin.ConnectionID != "" {
		tools.Definitions = slices.DeleteFunc(tools.Definitions, func(def llmcontracts.RuntimeToolDefinition) bool { return def.Name == "switch_project" })
	}
	return tools
}

func (s *SlackService) slackActionHandlersForTask(projectID, callerTaskID string, actionCtx slackActionContext, collector *channelActionSummaryCollector) map[string]chatcontrol.RuntimeActionHandler {
	managed := actionCtx.origin.ConnectionID != ""
	var llmSvcForAutomation llmServiceForAutomation
	if s.llmSvc != nil {
		llmSvcForAutomation = s.llmSvc
	}
	prepareTaskCreation, createPreparedTask := buildAutomationTaskCreationCallbacks(callerTaskID, projectID, llmSvcForAutomation)
	handlers := buildChannelTaskActionHandlers(channelTaskActionHandlerOptions{
		ProjectID:          projectID,
		TaskSvc:            s.taskSvc,
		TaskRepo:           s.taskRepo,
		ExecRepo:           s.execRepo,
		ThreadInputRepo:    s.threadInputRepo,
		ExecutionStreamHub: s.executionStreamHub,
		LLMConfigRepo:      s.llmConfigRepo,
		Collector:          collector, PrepareTaskCreation: prepareTaskCreation,
		CreatePreparedTask: createPreparedTask,
		OnTasksCreated: func(ctx context.Context, _ []TaskCreationRequest, createdTasks []models.Task) error {
			for _, t := range createdTasks {
				if s.taskRepo != nil {
					if err := s.taskRepo.UpdateSlackOrigin(ctx, t.ID); err != nil {
						applog.Infof("[slack] runtime create_task update slack origin failed for task=%s: %v", t.ID, err)
					}
				}
				if !managed && s.slackTaskContextRepo != nil {
					_ = s.slackTaskContextRepo.Upsert(ctx, &models.SlackTaskContext{TaskID: t.ID, SlackTeamID: actionCtx.TeamID, SlackChannelID: actionCtx.ChannelID, SlackThreadTS: actionCtx.ThreadTS, SlackUserID: actionCtx.UserID})
				}
			}
			return nil
		},
	})
	mergeChannelRuntimeActionHandlers(handlers, buildChannelGoalActionHandlers(channelGoalActionHandlerOptions{ProjectID: projectID, TaskRepo: s.taskRepo, TaskGoalSvc: s.taskGoalSvc}))
	mergeChannelRuntimeActionHandlers(handlers, buildChannelThreadActionHandlers(channelThreadActionHandlerOptions{
		Platform:        "slack",
		ProjectID:       projectID,
		Surface:         chatcontrol.SurfaceSlack,
		Source:          models.TaskOriginSlack,
		ActorID:         actionCtx.UserID,
		TaskRepo:        s.taskRepo,
		ExecRepo:        s.execRepo,
		ThreadInputRepo: s.threadInputRepo,
		LLMConfigRepo:   s.llmConfigRepo,

		ChannelTaskRunner:        s.channelTaskRunner,
		QueuedTaskThreadPromoter: s.queuedTaskThreadPromoter,
		OnTaskInputQueued:        s.taskSvc.notifyTaskInputQueued,
		CompleteExecution:        channelCompletionFunc("slack", s.execRepo, s.taskRepo, s.executionStreamHub, s.queuedTurnPromoter),
		ChannelMessageRouter:     s.channelMessageRouter.ForWork(callerTaskID),
		ReplyContext:             ChannelReplyContext{ConnectionID: actionCtx.origin.ConnectionID, Source: models.TaskOriginSlack, SlackTeamID: actionCtx.TeamID, SlackChannelID: actionCtx.ChannelID, SlackThreadTS: actionCtx.ThreadTS, SlackUserID: actionCtx.UserID},
		NewQueuedInput: func(_ *models.Task, runExecutionID, agentID string) *models.ThreadInput {
			return &models.ThreadInput{ConnectionID: actionCtx.origin.ConnectionID, SlackTeamID: actionCtx.TeamID, SlackChannelID: actionCtx.ChannelID, SlackThreadTS: actionCtx.ThreadTS, SlackUserID: actionCtx.UserID}
		},
		FilterHistory: filterSlackChatHistory,
		ConfigureSendOptions: func(opts *channelTaskThreadSendOptions) {
			opts.OnBindQueuedInputSkipped = func(_ context.Context, task *models.Task, input *models.ThreadInput, err error) {
				applog.Infof("[slack] send_to_task task=%s input=%s active execution bind skipped: %v", task.ID, input.ID, err)
			}
			opts.OnPromotionRecheckSkipped = func(_ context.Context, task *models.Task, input *models.ThreadInput, err error) {
				applog.Infof("[slack] send_to_task task=%s input=%s promotion recheck skipped: %v", task.ID, input.ID, err)
			}
		},
	}))
	mergeChannelRuntimeActionHandlers(handlers, buildChannelUtilityActionHandlers(channelUtilityActionHandlerOptions{
		XAccounts:          xAccountsFromRouter(s.channelMessageRouter),
		OnAgentSaved:       s.taskSvc.notifyAgentSaved,
		GitHubConnection:   s.githubProjectSvc,
		ProjectID:          projectID,
		CallerTaskID:       callerTaskID,
		TaskRepo:           s.taskRepo,
		ScheduleRepo:       s.scheduleRepo,
		AutomationGraphSvc: s.automationGraphSvc,
		AutomationDraftSvc: s.automationDraftSvc,
		AutomationCompiler: s.automationCompiler,
		WorkerSvc:          s.workerSvc,
		LLMConfigRepo:      s.llmConfigRepo, AgentRepo: s.agentRepo,
		SettingsRepo:          s.settingsRepo,
		ProjectRepo:           s.projectRepo,
		AlertSvc:              s.alertSvc,
		UsageAnalyticsSvc:     s.usageAnalyticsSvc,
		UpcomingSvc:           s.upcomingSvc,
		SlackStatus:           s.GetConnectionStatus,
		SlackAuthRepo:         s.slackAuthRepo,
		EmailStatus:           s.emailStatus,
		WebhookRepo:           s.webhookRepo,
		ChannelRouter:         s.channelMessageRouter,
		UnavailableAgentsText: "Agent listing is currently unavailable on Slack (no agent repository configured on this surface).",
	}))
	mergeChannelRuntimeActionHandlers(handlers, buildChannelProjectActionHandlers(channelProjectActionHandlerOptions{
		ProjectID:     projectID,
		ProjectRepo:   s.projectRepo,
		ProjectSvc:    s.projectSvc,
		LLMConfigRepo: s.llmConfigRepo,
		WorkerSvc:     s.workerSvc,
		CreateProject: CreateGitHubProjectRuntimeOptions{
			ProjectSvc:                 s.projectSvc,
			GitHubSvc:                  s.githubProjectSvc,
			WorkerSvc:                  s.workerSvc,
			MemorySvc:                  s.memorySvc,
			AgentLibraryMaintenanceSvc: s.agentLibraryMaintenanceSvc,
		},
		SwitchProject: func(ctx context.Context, project *models.Project) error {
			if managed {
				return authz.ErrDenied
			}
			var identityErr error
			ctx, identityErr = s.authorizeSenderAction(ctx, project.ID, actionCtx)
			if identityErr != nil {
				return identityErr
			}
			authorized, err := s.checkAuthorizationResult(ctx, project.ID, actionCtx.UserID)
			if err != nil {
				return fmt.Errorf("check Slack authorization: %w", err)
			}
			if !authorized {
				return fmt.Errorf("Slack user %q is not authorized to use project %q", actionCtx.UserID, project.Name)
			}
			return s.setActiveProject(ctx, actionCtx.TeamID, actionCtx.UserID, project.ID)
		},
	}))
	mergeChannelRuntimeActionHandlers(handlers, buildChannelContextModeActionHandlers(channelContextModeActionHandlerOptions{
		ChannelDisplayName: "Slack",
		ProjectID:          projectID,
		ProjectRepo:        s.projectRepo,
	}))
	if managed {
		delete(handlers, "switch_project")
	}
	// Guard every domain, including read-only and cached actions, before dispatch.
	for name, handler := range handlers {
		handlers[name] = func(ctx context.Context, input json.RawMessage) (string, error) {
			var authorized context.Context
			var err error
			if managed {
				if s.channelMessageRouter == nil || actionCtx.origin.Project != projectID {
					return "", authz.ErrDenied
				}
				authorized, err = s.channelMessageRouter.authorizeBotAction(ctx, actionCtx.origin)
			} else {
				authorized, err = s.authorizeSenderAction(ctx, projectID, actionCtx)
			}
			if err != nil {
				return "", err
			}
			if s.workerSvc != nil && s.workerSvc.runOrganizations != nil {
				if err := requireRuntimeToolRole(authorized, s.workerSvc.runAccess, s.workerSvc.runOrganizations, projectID, name, input); err != nil {
					return "", err
				}
			}
			return handler(authorized, input)
		}
	}
	return handlers
}

// ---- New channel action executors for Slack ----

func (s *SlackService) setActiveProject(ctx context.Context, teamID, userID, projectID string) error {
	key := slackUserProjectKey(teamID, userID)
	s.projectSelectionMutationMu.Lock()
	defer s.projectSelectionMutationMu.Unlock()
	if s.slackUserProjectRepo != nil {
		if err := s.slackUserProjectRepo.SetUserProject(ctx, teamID, userID, projectID); err != nil {
			applog.Infof("[slack] persist active project failed: %v", err)
			return fmt.Errorf("persist failed: %w", err)
		}
	}
	s.mu.Lock()
	if s.userProjects == nil {
		s.userProjects = make(map[string]string)
	}
	s.userProjects[key] = projectID
	s.mu.Unlock()
	return nil
}

func (s *SlackService) InvalidateProjectSelection(projectID string) {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return
	}
	s.projectSelectionMutationMu.Lock()
	defer s.projectSelectionMutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.projectSelectionGeneration++
	for key, cachedProjectID := range s.userProjects {
		if cachedProjectID == projectID {
			delete(s.userProjects, key)
		}
	}
}

func (s *SlackService) getActiveProject(ctx context.Context, teamID, userID string) (string, error) {
	if project, ok := ctx.Value(botProjectKey{}).(string); ok {
		return project, nil
	}
	key := slackUserProjectKey(teamID, userID)
	for {
		s.mu.RLock()
		if projectID, ok := s.userProjects[key]; ok {
			s.mu.RUnlock()
			return projectID, nil
		}
		generation := s.projectSelectionGeneration
		s.mu.RUnlock()

		if s.slackUserProjectRepo != nil {
			saved, err := s.slackUserProjectRepo.GetUserProject(ctx, teamID, userID)
			if err != nil {
				return "", fmt.Errorf("load saved Slack project: %w", err)
			}
			if saved != "" {
				if selected, ok := s.populateActiveProject(key, saved, generation); ok {
					return selected, nil
				}
				continue
			}
		}

		if s.projectRepo == nil {
			return "", nil
		}
		projects, err := s.projectRepo.ListSelectorOptions(ctx)
		if err != nil {
			return "", fmt.Errorf("list Slack projects: %w", err)
		}
		if len(projects) == 0 {
			return "", nil
		}
		selected := fallbackProjectID(projects)
		if cached, ok := s.populateActiveProject(key, selected, generation); ok {
			return cached, nil
		}
	}
}

func (s *SlackService) populateActiveProject(key, projectID string, expectedGeneration uint64) (string, bool) {
	if s.beforeActiveProjectCachePopulateHook != nil {
		s.beforeActiveProjectCachePopulateHook()
	}
	s.projectSelectionMutationMu.Lock()
	defer s.projectSelectionMutationMu.Unlock()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.projectSelectionGeneration != expectedGeneration {
		return "", false
	}
	if current, ok := s.userProjects[key]; ok {
		return current, true
	}
	if s.userProjects == nil {
		s.userProjects = make(map[string]string)
	}
	s.userProjects[key] = projectID
	return projectID, true
}

func slackUserProjectKey(teamID, userID string) string {
	return strings.TrimSpace(teamID) + ":" + strings.TrimSpace(userID)
}

func (s *SlackService) checkAuthorization(ctx context.Context, projectID, slackUserID string) bool {
	authorized, err := s.checkAuthorizationResult(ctx, projectID, slackUserID)
	if err != nil {
		applog.Infof("[slack] authorization lookup failed user=%s project=%s: %v", slackUserID, projectID, err)
		return false
	}
	return authorized
}

func (s *SlackService) checkAuthorizationResult(ctx context.Context, projectID, slackUserID string) (bool, error) {
	if projectID != "" && !s.channelMessageRouter.LegacyAllowed(ctx, projectID, "slack") {
		return false, nil
	}
	if s.slackAuthRepo == nil {
		return true, nil
	}

	authorized, err := s.slackAuthRepo.IsAuthorizedAnywhere(ctx, slackUserID)
	if err != nil {
		if strings.TrimSpace(projectID) == "" {
			return false, fmt.Errorf("check Slack authorization anywhere: %w", err)
		}
		return false, fmt.Errorf("check Slack authorization for project: %w", err)
	}
	return authorized, nil
}

func sanitizeSlackText(text string) string {
	cleaned := strings.TrimSpace(slackMentionRegex.ReplaceAllString(text, ""))
	return strings.TrimSpace(cleaned)
}

func slackMessageTextOrAttachmentPrompt(text string, hasFiles bool) string {
	text = strings.TrimSpace(text)
	if text == "" && hasFiles {
		return "Please analyze the attachment."
	}
	return text
}

func slackMessageMentionsBot(event slackevents.MessageEvent, botUserID string) bool {
	botUserID = strings.TrimSpace(botUserID)
	if botUserID == "" {
		return false
	}
	needle := "<@" + botUserID + ">"
	if strings.Contains(event.Text, needle) {
		return true
	}
	if event.Message != nil && strings.Contains(event.Message.Text, needle) {
		return true
	}
	return false
}

func (s *SlackService) downloadSlackAttachments(ctx context.Context, files []slackIncomingFile) (string, []models.Attachment, []models.ChatAttachment, error) {
	chatAttachments, err := s.downloadSlackFiles(ctx, files)
	if err != nil {
		return "", nil, nil, err
	}
	attachmentContext, imageAttachments := slackAttachmentContextAndImages(chatAttachments)
	return attachmentContext, imageAttachments, chatAttachments, nil
}

func slackAttachmentContextAndImages(chatAttachments []models.ChatAttachment) (string, []models.Attachment) {
	return channelChatAttachmentContextAndImages(chatAttachments, channelChatMaxInlineTextAttachmentSize)
}

func (s *SlackService) downloadSlackFiles(ctx context.Context, files []slackIncomingFile) ([]models.ChatAttachment, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if len(files) > slackMaxFilesPerMessage {
		return nil, fmt.Errorf("too many files (%d, max %d)", len(files), slackMaxFilesPerMessage)
	}
	botToken := strings.TrimSpace(s.resolveBotToken(ctx))
	if botToken == "" {
		return nil, errSlackBotTokenMissing
	}
	tmpDir, err := os.MkdirTemp("", "slack-attachment-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temp directory: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	attachments := make([]models.ChatAttachment, 0, len(files))
	for _, f := range files {
		var err error
		if s.installation == nil {
			f, err = s.resolveSlackFileInfo(ctx, f)
			if err != nil {
				return nil, err
			}
		}
		if f.Size > slackMaxFileSize {
			return nil, fmt.Errorf("file %q too large (%d bytes, max %d)", slackFileDisplayName(f), f.Size, slackMaxFileSize)
		}
		fileName := slackSafeFileName(f)
		mediaType := slackIncomingFileMediaType(f, fileName)
		destPath, mediaType, err := s.downloadSlackFileCandidate(ctx, botToken, tmpDir, fileName, mediaType, f)
		if err != nil {
			return nil, err
		}
		info, err := os.Stat(destPath)
		if err != nil {
			return nil, fmt.Errorf("failed to stat file %q: %w", fileName, err)
		}
		absPath, err := filepath.Abs(destPath)
		if err != nil {
			absPath = destPath
		}
		attachments = append(attachments, models.ChatAttachment{
			FileName:  fileName,
			FilePath:  absPath,
			MediaType: mediaType,
			FileSize:  info.Size(),
		})
		applog.Infof("[slack] downloaded attachment file=%s size=%d mime=%s path=%s", fileName, info.Size(), mediaType, absPath)
	}
	cleanup = false
	return attachments, nil
}

func (s *SlackService) resolveSlackFileInfo(ctx context.Context, f slackIncomingFile) (slackIncomingFile, error) {
	mediaType := slackIncomingFileMediaType(f, slackSafeFileName(f))
	forceInfo := strings.EqualFold(strings.TrimSpace(f.FileAccess), "check_file_info") || !slackIncomingFileHasDownloadURL(f)
	optionalInfo := isChannelChatImageMediaType(mediaType) && strings.TrimSpace(f.URLPrivateDownload) == "" && strings.TrimSpace(f.URLPrivate) != ""
	needsInfo := strings.TrimSpace(f.ID) != "" && (forceInfo || optionalInfo)
	if !needsInfo {
		return f, nil
	}
	client := s.slackClientForFiles(ctx)
	if client == nil {
		if err := ctx.Err(); err != nil {
			return f, err
		}
		if optionalInfo && !forceInfo {
			return f, nil
		}
		return f, errSlackBotTokenMissing
	}
	info, _, _, err := client.GetFileInfoContext(ctx, strings.TrimSpace(f.ID), 0, 0)
	if err != nil {
		if optionalInfo && !forceInfo {
			applog.Infof("[slack] optional file info refresh failed for %s; using event file URL: %v", strings.TrimSpace(f.ID), err)
			return f, nil
		}
		return f, fmt.Errorf("failed to fetch Slack file info for %s: %w", strings.TrimSpace(f.ID), err)
	}
	if info == nil || strings.TrimSpace(info.ID) == "" {
		if optionalInfo && !forceInfo {
			applog.Infof("[slack] optional file info refresh returned empty file for %s; using event file URL", strings.TrimSpace(f.ID))
			return f, nil
		}
		return f, fmt.Errorf("Slack file info for %s was empty", strings.TrimSpace(f.ID))
	}
	resolved := slackIncomingFileFromSlackFile(*info)
	return mergeSlackIncomingFile(f, resolved), nil
}

func (s *SlackService) resolveSlackIncomingFilesForRouting(ctx context.Context, files []slackIncomingFile) []slackIncomingFile {
	if len(files) == 0 {
		return files
	}
	resolved := make([]slackIncomingFile, len(files))
	copy(resolved, files)
	for i, f := range resolved {
		mediaType := slackIncomingFileMediaType(f, slackSafeFileName(f))
		if isChannelChatImageMediaType(mediaType) {
			continue
		}
		if strings.TrimSpace(f.ID) == "" {
			continue
		}
		needsFileInfo := strings.EqualFold(strings.TrimSpace(f.FileAccess), "check_file_info")
		needsFileInfo = needsFileInfo || mediaType == "" || mediaType == "application/octet-stream"
		if !needsFileInfo && slackIncomingFileHasDownloadURL(f) {
			continue
		}
		if needsFileInfo {
			f.FileAccess = "check_file_info"
		}
		fileInfo, err := s.resolveSlackFileInfo(ctx, f)
		if err != nil {
			applog.Infof("[slack] file info refresh for routing failed for %s: %v", strings.TrimSpace(f.ID), err)
			continue
		}
		fileInfo.FileAccess = ""
		resolved[i] = fileInfo
	}
	return resolved
}

func slackIncomingFileHasDownloadURL(f slackIncomingFile) bool {
	return strings.TrimSpace(f.URLPrivateDownload) != "" || strings.TrimSpace(f.URLPrivate) != "" || strings.TrimSpace(f.Thumb1024) != "" || strings.TrimSpace(f.Thumb960) != "" || strings.TrimSpace(f.Thumb720) != "" || strings.TrimSpace(f.Thumb480) != "" || strings.TrimSpace(f.Thumb360) != ""
}

func mergeSlackIncomingFile(original, resolved slackIncomingFile) slackIncomingFile {
	if strings.TrimSpace(resolved.ID) == "" {
		resolved.ID = original.ID
	}
	if strings.TrimSpace(resolved.Name) == "" {
		resolved.Name = original.Name
	}
	if strings.TrimSpace(resolved.Title) == "" {
		resolved.Title = original.Title
	}
	if strings.TrimSpace(resolved.Mimetype) == "" || strings.TrimSpace(resolved.Mimetype) == "application/octet-stream" {
		if mt := strings.TrimSpace(original.Mimetype); mt != "" && mt != "application/octet-stream" {
			resolved.Mimetype = mt
		}
	}
	if resolved.Size == 0 {
		resolved.Size = original.Size
	}
	if strings.TrimSpace(resolved.URLPrivate) == "" {
		resolved.URLPrivate = original.URLPrivate
	}
	if strings.TrimSpace(resolved.URLPrivateDownload) == "" {
		resolved.URLPrivateDownload = original.URLPrivateDownload
	}
	if strings.TrimSpace(resolved.FileAccess) == "" {
		resolved.FileAccess = original.FileAccess
	}
	if strings.TrimSpace(resolved.Thumb360) == "" {
		resolved.Thumb360 = original.Thumb360
	}
	if strings.TrimSpace(resolved.Thumb480) == "" {
		resolved.Thumb480 = original.Thumb480
	}
	if strings.TrimSpace(resolved.Thumb720) == "" {
		resolved.Thumb720 = original.Thumb720
	}
	if strings.TrimSpace(resolved.Thumb960) == "" {
		resolved.Thumb960 = original.Thumb960
	}
	if strings.TrimSpace(resolved.Thumb1024) == "" {
		resolved.Thumb1024 = original.Thumb1024
	}
	return resolved
}

func (s *SlackService) downloadSlackFileCandidate(ctx context.Context, botToken, tmpDir, fileName, mediaType string, f slackIncomingFile) (string, string, error) {
	candidates := slackFileDownloadURLs(f, mediaType)
	if len(candidates) == 0 {
		return "", "", fmt.Errorf("file %q has no private download URL", slackFileDisplayName(f))
	}
	var lastErr error
	for i, candidateURL := range candidates {
		destPath := filepath.Join(tmpDir, uniqueChannelChatTempFilename(tmpDir, fileName))
		dest, err := os.Create(destPath)
		if err != nil {
			return "", "", fmt.Errorf("failed to create file: %w", err)
		}
		err = s.downloadSlackPrivateFile(ctx, botToken, candidateURL, dest)
		closeErr := dest.Close()
		if err != nil {
			_ = os.Remove(destPath)
			lastErr = fmt.Errorf("failed to download file %q: %w", fileName, err)
			continue
		}
		if closeErr != nil {
			_ = os.Remove(destPath)
			return "", "", fmt.Errorf("failed to save file %q: %w", fileName, closeErr)
		}
		normalizedMediaType, err := validateChannelChatDownloadedImageFile(destPath, fileName, mediaType, "slack")
		if err == nil {
			if i > 0 {
				applog.Infof("[slack] attachment file=%s downloaded from fallback URL after earlier candidate failed", fileName)
			}
			if normalizedMediaType != "" {
				mediaType = normalizedMediaType
			}
			return destPath, mediaType, nil
		}
		_ = os.Remove(destPath)
		lastErr = err
		if !isChannelChatImageMediaType(mediaType) {
			break
		}
	}
	if lastErr != nil {
		return "", "", lastErr
	}
	return "", "", fmt.Errorf("failed to download file %q", fileName)
}

func slackFileDownloadURLs(f slackIncomingFile, mediaType string) []string {
	seen := make(map[string]bool)
	var urls []string
	add := func(raw string) {
		raw = strings.TrimSpace(raw)
		if raw == "" || seen[raw] {
			return
		}
		seen[raw] = true
		urls = append(urls, raw)
	}
	add(f.URLPrivateDownload)
	add(f.URLPrivate)
	if isChannelChatImageMediaType(mediaType) {
		add(f.Thumb1024)
		add(f.Thumb960)
		add(f.Thumb720)
		add(f.Thumb480)
		add(f.Thumb360)
	}
	return urls
}

func (s *SlackService) downloadSlackPrivateFile(ctx context.Context, botToken, downloadURL string, writer io.Writer) error {
	if strings.TrimSpace(downloadURL) == "" {
		return fmt.Errorf("received empty download URL")
	}
	if strings.TrimSpace(botToken) == "" {
		return errSlackBotTokenMissing
	}
	client := s.httpClient
	if client == nil {
		client = httpclient.New(httpclient.MessagingTimeout)
	}
	downloadClient := *client
	downloadClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}

	parsedDownloadURL, err := url.Parse(downloadURL)
	if err != nil {
		return err
	}
	if !slackTrustedOriginalFileDownloadHost(parsedDownloadURL.Hostname()) {
		return fmt.Errorf("slack file download URL host %q is not trusted", parsedDownloadURL.Host)
	}

	currentURL := downloadURL
	for redirects := 0; redirects <= 10; redirects++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+botToken)
		req.Header.Set("User-Agent", "OpenVibely Slack file downloader")

		resp, err := httpretry.DoRequest(&downloadClient, req)
		if err != nil {
			return err
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			nextURL, err := slackRedirectLocation(currentURL, resp.Header.Get("Location"))
			_ = resp.Body.Close()
			if err != nil {
				return err
			}
			if !slackCanForwardFileAuth(downloadURL, nextURL) {
				return fmt.Errorf("slack file download redirected to untrusted host %q", nextURL.Host)
			}
			currentURL = nextURL.String()
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("slack file download returned HTTP %d", resp.StatusCode)
		}
		written, err := io.Copy(writer, io.LimitReader(resp.Body, slackMaxFileSize))
		if err != nil {
			return err
		}
		if written == slackMaxFileSize {
			var extra [1]byte
			n, err := resp.Body.Read(extra[:])
			if err != nil && err != io.EOF {
				return err
			}
			if n > 0 {
				return fmt.Errorf("slack file download exceeded maximum size %d bytes", slackMaxFileSize)
			}
		}
		return nil
	}
	return fmt.Errorf("slack file download exceeded redirect limit")
}

func slackRedirectLocation(currentURL, location string) (*url.URL, error) {
	if strings.TrimSpace(location) == "" {
		return nil, fmt.Errorf("slack file download redirect missing Location header")
	}
	base, err := url.Parse(currentURL)
	if err != nil {
		return nil, err
	}
	next, err := url.Parse(location)
	if err != nil {
		return nil, err
	}
	return base.ResolveReference(next), nil
}

func slackCanForwardFileAuth(originalURL string, nextURL *url.URL) bool {
	if nextURL == nil {
		return false
	}
	original, err := url.Parse(originalURL)
	if err != nil {
		return false
	}
	return slackTrustedFileDownloadHost(original.Hostname(), nextURL.Hostname())
}

func slackIsTrustedFileURL(rawURL string) bool {
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return false
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return false
	}
	return slackTrustedOriginalFileDownloadHost(parsed.Hostname())
}

func slackTrustedOriginalFileDownloadHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	if host == "" {
		return false
	}
	if host == "slack.com" || strings.HasSuffix(host, ".slack.com") {
		return true
	}
	if host == "slack-files.com" || strings.HasSuffix(host, ".slack-files.com") {
		return true
	}
	return false
}

func slackTrustedFileDownloadHost(originalHost, nextHost string) bool {
	originalHost = strings.ToLower(strings.TrimSpace(originalHost))
	nextHost = strings.ToLower(strings.TrimSpace(nextHost))
	if nextHost == "" {
		return false
	}
	if nextHost == originalHost {
		return true
	}
	if nextHost == "slack.com" || strings.HasSuffix(nextHost, ".slack.com") {
		return true
	}
	if nextHost == "slack-files.com" || strings.HasSuffix(nextHost, ".slack-files.com") {
		return true
	}
	return false
}

func (s *SlackService) slackClientForFiles(ctx context.Context) *slack.Client {
	s.mu.RLock()
	client := s.botClient
	s.mu.RUnlock()
	if client != nil {
		return client
	}
	botToken := strings.TrimSpace(s.resolveBotToken(ctx))
	if botToken == "" {
		return nil
	}
	return slack.New(botToken, slack.OptionHTTPClient(s.httpClient))
}

func (s *SlackService) publishSlackFirstTurnAttachmentsBounded(ctx context.Context, execID string, attachments []models.ChatAttachment) ([]models.ChatAttachment, error) {
	type result struct {
		attachments []models.ChatAttachment
		err         error
	}
	results := make(chan result, 1)
	go func() {
		published, err := publishChannelChatAttachmentFiles(execID, attachments, channelChatAttachmentLinkOptions{
			Platform: "slack", UploadsDir: s.uploadsDir, FallbackName: "slack-attachment",
		})
		results <- result{attachments: published, err: err}
	}()
	select {
	case completed := <-results:
		return completed.attachments, completed.err
	case <-ctx.Done():
		go func() {
			completed := <-results
			if completed.err == nil {
				cleanupSlackAttachmentSourceDirs(completed.attachments)
			}
		}()
		return nil, ctx.Err()
	}
}

func (s *SlackService) cleanupSlackAttachmentSourcesBounded(ctx context.Context, attachments []models.ChatAttachment) {
	done := make(chan struct{})
	go func() {
		cleanup := s.cleanupAttachmentSourcesFn
		if cleanup == nil {
			cleanup = cleanupSlackAttachmentSourceDirs
		}
		cleanup(attachments)
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *SlackService) cleanupSlackPendingSessionBounded(ctx context.Context, sessionID string) {
	done := make(chan struct{})
	go func() {
		_ = os.RemoveAll(filepath.Join(s.uploadsDir, "chat", "pending", sessionID))
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

func (s *SlackService) downloadSlackAttachmentsBounded(ctx context.Context, files []slackIncomingFile) (string, []models.Attachment, []models.ChatAttachment, error) {
	type result struct {
		attachmentContext string
		images            []models.Attachment
		attachments       []models.ChatAttachment
		err               error
	}
	results := make(chan result, 1)
	go func() {
		download := s.downloadSlackAttachmentsFn
		if download == nil {
			download = s.downloadSlackAttachments
		}
		attachmentContext, images, attachments, err := download(ctx, files)
		results <- result{attachmentContext: attachmentContext, images: images, attachments: attachments, err: err}
	}()
	select {
	case completed := <-results:
		return completed.attachmentContext, completed.images, completed.attachments, completed.err
	case <-ctx.Done():
		go func() {
			completed := <-results
			if completed.err == nil {
				cleanupSlackAttachmentSourceDirs(completed.attachments)
			}
		}()
		return "", nil, nil, ctx.Err()
	}
}

func (s *SlackService) saveChatAttachmentsToPendingSessionBounded(ctx context.Context, attachments []models.ChatAttachment) (string, error) {
	type result struct {
		sessionID string
		err       error
	}
	results := make(chan result, 1)
	go func() {
		save := s.savePendingAttachmentsFn
		if save == nil {
			save = s.saveChatAttachmentsToPendingSession
		}
		sessionID, err := save(attachments)
		results <- result{sessionID: sessionID, err: err}
	}()
	select {
	case completed := <-results:
		return completed.sessionID, completed.err
	case <-ctx.Done():
		go func() {
			completed := <-results
			if completed.sessionID != "" {
				_ = os.RemoveAll(filepath.Join(s.uploadsDir, "chat", "pending", completed.sessionID))
			}
		}()
		return "", ctx.Err()
	}
}

func (s *SlackService) saveChatAttachmentsToPendingSession(attachments []models.ChatAttachment) (string, error) {
	return saveChannelChatAttachmentsToPendingSession(s.uploadsDir, "slack-attachment", attachments)
}

func (s *SlackService) linkAttachmentsToExecution(ctx context.Context, execID string, attachments []models.ChatAttachment) ([]models.ChatAttachment, error) {
	return linkChannelChatAttachmentsToExecution(ctx, execID, attachments, channelChatAttachmentLinkOptions{
		Platform:     "slack",
		UploadsDir:   s.uploadsDir,
		Repo:         s.chatAttachmentRepo,
		FallbackName: "slack-attachment",
	})
}

func cleanupSlackAttachmentSourceDirs(attachments []models.ChatAttachment) {
	cleanupChannelChatAttachmentSourceDirs(attachments)
}

func slackSafeFileName(f slackIncomingFile) string {
	name := f.Name
	if strings.TrimSpace(name) == "" {
		name = f.Title
	}
	return channelChatSafeIncomingFileName(name, f.ID, "slack")
}

func slackFileDisplayName(f slackIncomingFile) string {
	return slackSafeFileName(f)
}

func slackIncomingFileMediaType(f slackIncomingFile, fileName string) string {
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(f.Mimetype, ";")[0]))
	filenameMediaType := mediaTypeFromSlackFilename(fileName)
	if mediaType == "" || mediaType == "application/octet-stream" {
		return filenameMediaType
	}
	return mediaType
}

func slackIncomingFilesRequireVision(files []slackIncomingFile) bool {
	for _, f := range files {
		mediaType := slackIncomingFileMediaType(f, slackSafeFileName(f))
		if isChannelChatImageMediaType(mediaType) {
			return true
		}
		if (mediaType == "" || mediaType == "application/octet-stream") && slackIncomingFileHasDownloadURL(f) {
			return true
		}
	}
	return false
}

func mediaTypeFromSlackFilename(filename string) string {
	ext := strings.ToLower(filepath.Ext(filename))
	switch ext {
	case ".jpg", ".jpeg":
		return "image/jpeg"
	case ".png":
		return "image/png"
	case ".gif":
		return "image/gif"
	case ".webp":
		return "image/webp"
	case ".pdf":
		return "application/pdf"
	case ".txt", ".md", ".csv", ".json", ".log", ".go", ".py", ".js", ".ts", ".tsx", ".jsx", ".html", ".css", ".scss", ".sql", ".sh", ".yaml", ".yml", ".xml":
		return "text/plain"
	default:
		return "application/octet-stream"
	}
}

func filterSlackChatHistory(executions []models.Execution, currentExecID string) []models.Execution {
	if len(executions) == 0 {
		return []models.Execution{}
	}
	result := make([]models.Execution, 0, len(executions))
	for i := range executions {
		if executions[i].ID == currentExecID || executions[i].Status == models.ExecRunning {
			continue
		}
		result = append(result, executions[i])
	}
	return result
}

func (s *SlackService) sendSlackMessage(channelID, threadTS, text string) error {
	_, err := s.postSlackMessage(channelID, threadTS, text)
	return err
}

func (s *SlackService) openSlackDirectMessage(userID string) (string, error) {
	if s.installation != nil {
		return "", channel.ErrUnavailable
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", fmt.Errorf("slack user id is required")
	}
	if s.openConversationFn != nil {
		return s.openConversationFn(userID)
	}
	s.mu.RLock()
	client := s.botClient
	s.mu.RUnlock()
	if client == nil {
		botToken := strings.TrimSpace(s.resolveBotToken(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)))
		if botToken == "" {
			return "", errSlackBotTokenMissing
		}
		client = slack.New(botToken)
	}
	channel, _, _, err := client.OpenConversation(&slack.OpenConversationParameters{ReturnIM: true, Users: []string{userID}})
	if err != nil {
		return "", fmt.Errorf("open slack direct message: %w", err)
	}
	if channel == nil || strings.TrimSpace(channel.ID) == "" {
		return "", fmt.Errorf("open slack direct message: missing channel id")
	}
	return strings.TrimSpace(channel.ID), nil
}

func (s *SlackService) postSlackMessage(channelID, threadTS, text string) (string, error) {
	if s.installation != nil {
		return "", channel.ErrUnavailable
	}
	if strings.TrimSpace(channelID) == "" || strings.TrimSpace(text) == "" {
		return "", nil
	}
	if s.postMessageFn != nil {
		return s.postMessageFn(channelID, threadTS, text)
	}

	s.mu.RLock()
	client := s.botClient
	s.mu.RUnlock()
	if client == nil {
		botToken := strings.TrimSpace(s.resolveBotToken(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)))
		if botToken == "" {
			return "", errSlackBotTokenMissing
		}
		client = slack.New(botToken)
	}

	params := slack.PostMessageParameters{}
	if strings.TrimSpace(threadTS) != "" {
		params.ThreadTimestamp = threadTS
	}
	_, ts, err := client.PostMessage(channelID,
		slack.MsgOptionPostMessageParameters(params),
		slack.MsgOptionText(text, false),
	)
	if err != nil {
		return "", fmt.Errorf("post slack message: %w", err)
	}
	return ts, nil
}

var errSlackBotTokenMissing = errors.New("slack bot token is not configured")

func (s *SlackService) SendOutboundMessage(ctx context.Context, channelID, threadTS, text string) SendMessageResult {
	if !s.channelMessageRouter.permitsSingletonSend(ctx, "slack") {
		return beforeSendError("channel authorization required")
	}
	if strings.TrimSpace(channelID) == "" {
		return SendMessageResult{SafeToRetry: true, Platform: "slack", Error: "slack channel id is required"}
	}
	if strings.TrimSpace(text) == "" {
		return SendMessageResult{SafeToRetry: true, Platform: "slack", Target: formatResolvedMessageTarget("slack", channelID, threadTS), Error: "message is required"}
	}
	messageID, err := s.postSlackMessage(channelID, threadTS, text)
	if err != nil {
		return SendMessageResult{SafeToRetry: errors.Is(err, errSlackBotTokenMissing), Platform: "slack", Target: formatResolvedMessageTarget("slack", channelID, threadTS), Error: err.Error()}
	}
	return SendMessageResult{OK: true, Platform: "slack", Target: formatResolvedMessageTarget("slack", channelID, threadTS), MessageID: messageID}
}

func (s *SlackService) SendOutboundDirectMessage(ctx context.Context, userID, text string) SendMessageResult {
	if !s.channelMessageRouter.permitsSingletonSend(ctx, "slack") {
		return beforeSendError("channel authorization required")
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return SendMessageResult{SafeToRetry: true, Platform: "slack", Error: "slack user id is required"}
	}
	if strings.TrimSpace(text) == "" {
		return SendMessageResult{SafeToRetry: true, Platform: "slack", Target: formatResolvedMessageTarget("slack", userID, ""), Error: "message is required"}
	}
	channelID, err := s.openSlackDirectMessage(userID)
	if err != nil {
		// Opening the conversation never submits the message body.
		return SendMessageResult{SafeToRetry: true, Platform: "slack", Target: formatResolvedMessageTarget("slack", userID, ""), Error: err.Error()}
	}
	messageID, err := s.postSlackMessage(channelID, "", text)
	if err != nil {
		return SendMessageResult{SafeToRetry: errors.Is(err, errSlackBotTokenMissing), Platform: "slack", Target: formatResolvedMessageTarget("slack", userID, ""), Error: err.Error()}
	}
	return SendMessageResult{OK: true, Platform: "slack", Target: formatResolvedMessageTarget("slack", userID, ""), MessageID: messageID}
}

func generateOAuthState() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func (s *SlackService) getSettingValue(ctx context.Context, key string) (string, error) {
	if s.settingsRepo == nil {
		return "", nil
	}
	return s.settingsRepo.Get(ctx, key)
}

func (s *SlackService) getSetting(ctx context.Context, key string) string {
	val, _ := s.getSettingValue(ctx, key)
	return val
}

func (s *SlackService) setSetting(ctx context.Context, key, value string) error {
	if s.settingsRepo == nil {
		return nil
	}
	return s.settingsRepo.Set(ctx, key, value)
}

func (s *SlackService) getBotTokenSource(ctx context.Context) string {
	source := strings.TrimSpace(strings.ToLower(s.getSetting(ctx, SlackSettingBotTokenSource)))
	switch source {
	case SlackBotTokenSourceManual:
		return SlackBotTokenSourceManual
	default:
		return SlackBotTokenSourceOAuth
	}
}

func (s *SlackService) resolveBotToken(ctx context.Context) string {
	source := s.getBotTokenSource(ctx)
	if source == SlackBotTokenSourceManual {
		overrideToken := strings.TrimSpace(s.getSetting(ctx, SlackSettingBotTokenOverride))
		if overrideToken != "" || s.installation != nil {
			return overrideToken
		}
	}
	return strings.TrimSpace(s.getSetting(ctx, SlackSettingBotToken))
}

// SendChatResponse sends a completed chat-orchestrator response back to the
// originating Slack thread. Unlike task completion notifications, this is only
// for chat-category tasks that were promoted from queued channel input.
func (s *SlackService) SendChatResponse(ctx context.Context, task models.Task, output string, errMsg string) {
	if !s.channelMessageRouter.LegacyAllowed(ctx, task.ProjectID, "slack") {
		return
	}
	if task.CreatedVia != models.TaskOriginSlack || task.Category != models.CategoryChat || s.slackTaskContextRepo == nil {
		return
	}
	if !s.IsSendResponsesEnabled(ctx) {
		return
	}
	ctxRecord, err := s.slackTaskContextRepo.GetByTaskID(ctx, task.ID)
	if err != nil || ctxRecord == nil {
		return
	}
	var message string
	if errMsg != "" {
		message = fmt.Sprintf("❌ Error: %s", util.Truncate(errMsg, 220))
	} else {
		cleaned := llmoutput.CleanChatOutputForDisplay(output)
		if cleaned == "" {
			cleaned = "(No response)"
		}
		message = cleaned
	}
	if err := s.sendSlackMessage(ctxRecord.SlackChannelID, ctxRecord.SlackThreadTS, message); err != nil {
		applog.Infof("[slack] send chat response failed for task=%s: %v", task.ID, err)
	}
}

// Resolve the provider's immutable workspace/user pair before dedupe or work.
// Existing transport principals never grant authority to an external sender.
func (s *SlackService) senderPrincipalContext(ctx context.Context, msg slackIncomingMessage) (context.Context, error) {
	if s.workerSvc == nil || s.workerSvc.runOrganizations == nil {
		return ctx, nil
	}
	if s.workerSvc.runAuthOff {
		user, err := s.workerSvc.runOrganizations.UserByID(ctx, models.BootstrapUserID)
		if err != nil {
			return ctx, err
		}
		if user == nil || user.Disabled {
			return ctx, authz.ErrDenied
		}
		return models.WithUserAction(models.WithPrincipal(ctx, user.Principal)), nil
	}
	if s.slackAuthRepo == nil || strings.TrimSpace(msg.TeamID) == "" || strings.TrimSpace(msg.UserID) == "" {
		return ctx, authz.ErrDenied
	}
	// Resolve only the project ID needed to verify the sender binding.
	projectID, err := s.getActiveProject(persistence.WithServerMaintenance(ctx), msg.TeamID, msg.UserID)
	if err != nil {
		return ctx, err
	}
	mapped, err := s.slackAuthRepo.ResolveApplicationUser(ctx, projectID, msg.TeamID, msg.UserID)
	if err != nil {
		return ctx, err
	}
	if original, ok := models.SlackIngressIdentityFromContext(ctx); ok {
		if original.UserID != mapped || original.ProjectID != projectID || original.TeamID != msg.TeamID || original.ExternalUserID != msg.UserID || original.EventKey != msg.EventKey {
			return ctx, authz.ErrDenied
		}
	}
	user, err := s.workerSvc.runOrganizations.UserByID(ctx, mapped)
	if err != nil {
		return ctx, err
	}
	if user == nil || user.Disabled {
		return ctx, authz.ErrDenied
	}
	ctx = models.WithUserAction(models.WithPrincipal(ctx, user.Principal))
	if err := (&authz.Authorizer{Store: s.workerSvc.runAccess}).Require(ctx, projectID, authz.Edit); err != nil {
		return ctx, err
	}
	return models.WithSlackIngressIdentity(ctx, models.SlackIngressIdentity{TeamID: msg.TeamID, ExternalUserID: msg.UserID, ProjectID: projectID, UserID: mapped, EventKey: msg.EventKey}), nil
}

// Recheck the captured sender at each runtime boundary; never replace its
// principal with the connection owner or a newly rebound application user.
func (s *SlackService) authorizeSenderAction(ctx context.Context, projectID string, sender slackActionContext) (context.Context, error) {
	if s.workerSvc == nil || s.workerSvc.runOrganizations == nil {
		return ctx, nil
	}
	principal, ok := models.PrincipalFromContext(ctx)
	if !ok || principal.UserID == "" {
		if !s.workerSvc.runAuthOff {
			return ctx, authz.ErrDenied
		}
		principal.UserID = models.BootstrapUserID
	}
	if !s.workerSvc.runAuthOff {
		if s.slackAuthRepo == nil || sender.TeamID == "" || sender.UserID == "" {
			return ctx, authz.ErrDenied
		}
		mapped, err := s.slackAuthRepo.ResolveApplicationUser(ctx, projectID, sender.TeamID, sender.UserID)
		if err != nil {
			return ctx, err
		}
		if mapped != principal.UserID {
			return ctx, authz.ErrDenied
		}
	}
	user, err := s.workerSvc.runOrganizations.UserByID(ctx, principal.UserID)
	if err != nil {
		return ctx, err
	}
	if user == nil || user.Disabled {
		return ctx, authz.ErrDenied
	}
	ctx = models.WithUserAction(models.WithPrincipal(ctx, user.Principal))
	if err := (&authz.Authorizer{Store: s.workerSvc.runAccess}).Require(ctx, projectID, authz.Edit); err != nil {
		return ctx, err
	}
	if !s.workerSvc.runAuthOff {
		if _, captured := models.SlackIngressIdentityFromContext(ctx); !captured {
			ctx = models.WithSlackIngressIdentity(ctx, models.SlackIngressIdentity{ProjectID: projectID, TeamID: sender.TeamID, ExternalUserID: sender.UserID, UserID: principal.UserID})
		}
	}
	return ctx, nil
}
