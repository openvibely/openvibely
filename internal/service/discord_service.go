package service

import (
	"context"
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

	"github.com/bwmarrin/discordgo"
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
)

const (
	DiscordSettingBotToken      = "discord_bot_token"
	DiscordSettingBotUserID     = "discord_bot_user_id"
	DiscordSettingSendResponses = "discord_send_responses"

	discordProcessTimeout   = 5 * time.Minute
	discordChatHistoryLimit = 50
	discordMessageLimit     = 2000
	discordMaxFileSize      = 10 << 20
	discordMaxFilesPerMsg   = 3
	discordMaxRedirects     = 10
)

var discordMentionRegex = regexp.MustCompile(`<@!?[0-9]+>`)

type DiscordConnectionStatus struct {
	Configured    bool
	Connected     bool
	Running       bool
	BotUserID     string
	SendResponses bool
	HasBotToken   bool
	LastError     string
}

type DiscordService struct {
	installation *discordInstallation
	localServiceGate
	session                              *discordgo.Session
	settingsRepo                         persistence.SettingsStore
	discordAuthRepo                      persistence.DiscordAuthStore
	discordTaskContextRepo               persistence.DiscordTaskContextStore
	discordUserProjectRepo               persistence.DiscordUserProjectStore
	projectRepo                          persistence.ProjectStore
	projectSvc                           *ProjectService
	githubProjectSvc                     GitHubProjectCloneProvider
	memorySvc                            *MemoryService
	agentLibraryMaintenanceSvc           *AgentLibraryMaintenanceService
	llmConfigRepo                        persistence.LLMConfigStore
	taskRepo                             persistence.TaskStore
	execRepo                             persistence.ExecutionStore
	scheduleRepo                         persistence.ScheduleStore
	taskSvc                              *TaskService
	taskGoalSvc                          *TaskGoalService
	llmSvc                               *LLMService
	workerSvc                            *WorkerService
	automationGraphSvc                   *AutomationGraphService
	automationDraftSvc                   *AutomationDraftService
	automationCompiler                   *AutomationCompiler
	threadInputRepo                      persistence.ThreadInputStore
	chatAttachmentRepo                   persistence.ChatAttachmentStore
	agentRepo                            persistence.AgentStore
	alertSvc                             *AlertService
	usageAnalyticsSvc                    *UsageAnalyticsService
	upcomingSvc                          *UpcomingService
	emailStatus                          func(context.Context, string) EmailConnectionStatus
	webhookRepo                          persistence.WebhookStore
	chatBroadcaster                      *events.ChatBroadcaster
	executionStreamHub                   *events.ExecutionStreamHub
	queuedTurnPromoter                   func(projectID string)
	queuedTaskThreadPromoter             func(taskID string)
	channelChatRunner                    ChannelChatRunner
	channelTaskRunner                    ChannelTaskRunner
	channelMessageRouter                 *ChannelMessageRouter
	userProjects                         map[string]string
	projectSelectionGeneration           uint64
	beforeActiveProjectCachePopulateHook func()
	uploadsDir                           string
	httpClient                           *http.Client

	mu                         sync.RWMutex
	projectSelectionMutationMu sync.Mutex
	running                    bool
	lastStartError             string
	ctx                        context.Context
	cancel                     context.CancelFunc
	sendMessageFunc            func(channelID, messageID, text string) (string, error)
	createDMChannelFunc        func(userID string) (string, error)
	processIncomingMessageFn   func(msg discordIncomingMessage)
}

func NewDiscordService(
	settingsRepo persistence.SettingsStore,
	projectRepo persistence.ProjectStore,
	llmConfigRepo persistence.LLMConfigStore,
	taskRepo persistence.TaskStore,
	execRepo persistence.ExecutionStore,
	scheduleRepo persistence.ScheduleStore,
	taskSvc *TaskService,
	llmSvc *LLMService,
	workerSvc *WorkerService,
	discordAuthRepo persistence.DiscordAuthStore,
	discordTaskContextRepo persistence.DiscordTaskContextStore,
) *DiscordService {
	return &DiscordService{
		settingsRepo:           settingsRepo,
		projectRepo:            projectRepo,
		llmConfigRepo:          llmConfigRepo,
		taskRepo:               taskRepo,
		execRepo:               execRepo,
		scheduleRepo:           scheduleRepo,
		taskSvc:                taskSvc,
		llmSvc:                 llmSvc,
		workerSvc:              workerSvc,
		discordAuthRepo:        discordAuthRepo,
		discordTaskContextRepo: discordTaskContextRepo,
		userProjects:           make(map[string]string),
		uploadsDir:             "uploads",
		httpClient:             httpclient.New(httpclient.MessagingTimeout),
	}
}

func (s *DiscordService) SetChatBroadcaster(cb *events.ChatBroadcaster) { s.chatBroadcaster = cb }
func (s *DiscordService) SetExecutionStreamHub(hub *events.ExecutionStreamHub) {
	s.executionStreamHub = hub
}
func (s *DiscordService) SetChatAttachmentRepo(repo persistence.ChatAttachmentStore) {
	s.chatAttachmentRepo = repo
}
func (s *DiscordService) SetUploadsDir(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	s.uploadsDir = dir
}
func (s *DiscordService) SetUsageAnalyticsService(svc *UsageAnalyticsService) {
	s.usageAnalyticsSvc = svc
}

func (s *DiscordService) SetThreadInputRepo(repo persistence.ThreadInputStore) {
	s.threadInputRepo = repo
}
func (s *DiscordService) SetProjectCreationServices(projectSvc *ProjectService, githubSvc GitHubProjectCloneProvider, memorySvc *MemoryService, agentLibraryMaintenanceSvc *AgentLibraryMaintenanceService) {
	s.projectSvc = projectSvc
	if projectSvc != nil {
		projectSvc.RegisterProjectSelectionCacheInvalidator(s)
	}
	s.githubProjectSvc = githubSvc
	s.memorySvc = memorySvc
	s.agentLibraryMaintenanceSvc = agentLibraryMaintenanceSvc
}
func (s *DiscordService) SetAgentRepo(repo persistence.AgentStore) { s.agentRepo = repo }
func (s *DiscordService) SetAlertService(svc *AlertService)        { s.alertSvc = svc }
func (s *DiscordService) SetUpcomingService(svc *UpcomingService)  { s.upcomingSvc = svc }
func (s *DiscordService) SetEmailStatusProvider(provider func(context.Context, string) EmailConnectionStatus) {
	s.emailStatus = provider
}
func (s *DiscordService) SetWebhookRepo(repo persistence.WebhookStore) { s.webhookRepo = repo }
func (s *DiscordService) SetTaskGoalService(svc *TaskGoalService)      { s.taskGoalSvc = svc }
func (s *DiscordService) SetAutomationGraphService(svc *AutomationGraphService) {
	s.automationGraphSvc = svc
}
func (s *DiscordService) SetAutomationTemplateUpdateServices(drafts *AutomationDraftService, compiler *AutomationCompiler) {
	s.automationDraftSvc = drafts
	s.automationCompiler = compiler
}
func (s *DiscordService) SetQueuedTurnPromoter(promoter func(projectID string)) {
	s.queuedTurnPromoter = promoter
}
func (s *DiscordService) SetQueuedTaskThreadPromoter(promoter func(taskID string)) {
	s.queuedTaskThreadPromoter = promoter
}
func (s *DiscordService) SetChannelChatRunner(runner ChannelChatRunner) { s.channelChatRunner = runner }
func (s *DiscordService) SetChannelTaskRunner(runner ChannelTaskRunner) { s.channelTaskRunner = runner }
func (s *DiscordService) SetChannelMessageRouter(router *ChannelMessageRouter) {
	s.channelMessageRouter = router
}
func (s *DiscordService) SetDiscordUserProjectRepo(repo persistence.DiscordUserProjectStore) {
	s.discordUserProjectRepo = repo
}

func (s *DiscordService) IsRunning() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.installation != nil {
		if !s.running || s.ctx == nil || s.ctx.Err() != nil || s.session == nil {
			return false
		}
		s.session.RLock()
		defer s.session.RUnlock()
		return time.Since(s.session.LastHeartbeatAck) < 2*time.Minute
	}
	return s.running
}

func (s *DiscordService) runtimeStatus() (bool, string) {
	if s.installation != nil {
		return s.IsRunning(), ""
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running, s.lastStartError
}

func (s *DiscordService) Start() error {
	if s.installation != nil {
		return channel.ErrUnavailable
	}
	if !s.startAllowed() {
		return nil
	}
	listenerCtx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	botToken := strings.TrimSpace(s.getSetting(listenerCtx, DiscordSettingBotToken))
	if botToken == "" {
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
	session, err := discordgo.New("Bot " + botToken)
	if err != nil {
		wrapped := fmt.Errorf("create discord session: %w", err)
		s.lastStartError = wrapped.Error()
		return wrapped
	}
	session.Identify.Intents = discordgo.IntentsGuildMessages | discordgo.IntentsDirectMessages | discordgo.IntentsMessageContent
	session.AddHandler(func(sess *discordgo.Session, msg *discordgo.MessageCreate) {
		s.handleMessageCreate(listenerCtx, sess, msg)
	})
	ctx, cancel := context.WithCancel(listenerCtx)
	s.session = session
	s.ctx = ctx
	s.cancel = cancel
	if err := session.Open(); err != nil {
		cancel()
		s.session = nil
		s.ctx = nil
		s.cancel = nil
		s.running = false
		wrapped := fmt.Errorf("open discord gateway: %w", err)
		s.lastStartError = wrapped.Error()
		return wrapped
	}
	if session.State != nil && session.State.User != nil && strings.TrimSpace(session.State.User.ID) != "" {
		_ = s.saveBotIdentity(listenerCtx, botToken, session.State.User.ID)
	}
	s.running = true
	s.lastStartError = ""
	applog.Infof("[discord] gateway started")
	go func() {
		<-ctx.Done()
	}()
	return nil
}

func (s *DiscordService) Stop() {
	if s.installation != nil {
		s.StopInstallation()
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.running && s.session == nil {
		return
	}
	if s.cancel != nil {
		s.cancel()
	}
	if s.session != nil {
		_ = s.session.Close()
	}
	s.running = false
	s.session = nil
	s.ctx = nil
	s.cancel = nil
	applog.Infof("[discord] gateway stopped")
}

func (s *DiscordService) ReloadFromSettings(ctx context.Context) error {
	s.Stop()
	return s.Start()
}

func (s *DiscordService) Disconnect(ctx context.Context) error {
	ctx, accessErr := channelCredentialPrincipalContext(ctx, s.workerSvc)
	if accessErr != nil {
		return accessErr
	}
	if s.settingsRepo == nil {
		return fmt.Errorf("settings repository not configured")
	}
	if err := s.settingsRepo.SetMany(ctx, map[string]string{DiscordSettingBotToken: "",
		DiscordSettingBotUserID:     "",
		DiscordSettingSendResponses: ""}); err != nil {
		return err
	}
	s.Stop()
	return nil
}

func (s *DiscordService) GetConnectionStatus(ctx context.Context) (DiscordConnectionStatus, error) {
	botToken := strings.TrimSpace(s.getSetting(ctx, DiscordSettingBotToken))
	running, lastErr := s.runtimeStatus()
	status := DiscordConnectionStatus{
		HasBotToken:   botToken != "",
		BotUserID:     strings.TrimSpace(s.getSetting(ctx, DiscordSettingBotUserID)),
		SendResponses: s.IsSendResponsesEnabled(ctx),
		Running:       running,
		LastError:     lastErr,
	}
	status.Configured = status.HasBotToken
	status.Connected = status.Configured && status.Running
	return status, nil
}

func (s *DiscordService) TestConnection(ctx context.Context) error {
	ctx, accessErr := channelCredentialPrincipalContext(ctx, s.workerSvc)
	if accessErr != nil {
		return accessErr
	}
	botToken := strings.TrimSpace(s.getSetting(ctx, DiscordSettingBotToken))
	if botToken == "" {
		return errDiscordBotTokenMissing
	}
	session, err := discordgo.New("Bot " + botToken)
	if err != nil {
		return fmt.Errorf("create discord session: %w", err)
	}
	user, err := session.User("@me")
	if err != nil {
		return fmt.Errorf("auth test failed: %w", err)
	}
	if user != nil && strings.TrimSpace(user.ID) != "" {
		if err := s.saveBotIdentity(ctx, botToken, user.ID); err != nil {
			return fmt.Errorf("save discord bot identity: %w", err)
		}
	}
	return nil
}

func (s *DiscordService) IsSendResponsesEnabled(ctx context.Context) bool {
	val := strings.TrimSpace(strings.ToLower(s.getSetting(ctx, DiscordSettingSendResponses)))
	if val == "" {
		return true
	}
	return val != "false"
}

func (s *DiscordService) handleMessageCreate(ctx context.Context, sess *discordgo.Session, msg *discordgo.MessageCreate) {
	if msg == nil || msg.Message == nil || msg.Author == nil {
		return
	}
	var botID string
	if s.installation != nil {
		if sess == nil || sess != s.discordSession() || !discordID(msg.Author.ID) || !discordID(msg.ID) || !discordID(msg.ChannelID) || msg.WebhookID != "" || msg.GuildID != "" && !discordID(msg.GuildID) {
			return
		}
		botID = s.installation.account
	} else {
		botID = s.botUserID(ctx, sess)
	}
	if msg.Author.ID == botID || msg.Author.Bot {
		return
	}
	incoming := discordIncomingMessage{
		BotID:       botID,
		ChannelID:   msg.ChannelID,
		MessageID:   msg.ID,
		GuildID:     msg.GuildID,
		UserID:      msg.Author.ID,
		Username:    discordDisplayName(msg.Author),
		Text:        strings.TrimSpace(msg.Content),
		IsDM:        msg.GuildID == "",
		Source:      "discord",
		Attachments: discordIncomingAttachmentsFromMessage(msg.Attachments),
	}
	if s.installation == nil {
		incoming.ThreadID = discordThreadID(msg.Message)
		incoming.ParentChannelID = discordParentChannelID(sess, msg.ChannelID)
		incoming.IsDM = discordIsDM(sess, msg.ChannelID, msg.GuildID)
	}
	if strings.TrimSpace(incoming.Text) == "" && len(msg.Attachments) > 0 {
		incoming.Text = discordAttachmentPrompt(msg.Attachments)
	}
	if strings.TrimSpace(incoming.Text) == "" {
		return
	}
	if !incoming.IsDM && s.requiresMentionForMessage(ctx, incoming) && !discordMentionsBot(msg.Mentions, botID) && !strings.Contains(incoming.Text, "<@"+botID+">") && !strings.Contains(incoming.Text, "<@!"+botID+">") {
		return
	}
	incoming.Text = sanitizeDiscordText(incoming.Text, botID)
	if strings.TrimSpace(incoming.Text) == "" && len(msg.Attachments) > 0 {
		incoming.Text = discordAttachmentPrompt(msg.Attachments)
	}
	if strings.TrimSpace(incoming.Text) == "" {
		return
	}
	if s.installation != nil {
		kind, target, guild, err := s.verifyDiscordConversation(ctx, msg.ChannelID, msg.Author.ID)
		if err != nil || guild != msg.GuildID || (kind == "user") != incoming.IsDM || ctx.Err() != nil {
			if ctx.Err() == nil && (err == nil || errors.Is(err, channel.ErrUnavailable)) {
				s.recordDiscordDenial(ctx, msg.ID)
			} else {
				reportDiscordIntakeFailure(msg.ID)
			}
			return
		}
		if kind == "channel" && target != msg.ChannelID {
			incoming.ParentChannelID = target
			incoming.ThreadID = msg.ChannelID
		}
	}
	if s.processIncomingMessageFn != nil {
		s.processIncomingMessageFn(incoming)
		return
	}
	if s.installation != nil {
		s.processDiscordEvent(ctx, incoming)
		return
	}
	go s.processIncomingMessage(incoming)
}

type discordIncomingMessage struct {
	BotID           string
	ChannelID       string
	ThreadID        string
	ParentChannelID string
	MessageID       string
	GuildID         string
	UserID          string
	Username        string
	Text            string
	IsDM            bool
	Source          string
	Attachments     []discordIncomingAttachment
}

type discordIncomingAttachment struct {
	ID          string
	FileName    string
	ContentType string
	Size        int
	URL         string `json:"-"`
	ProxyURL    string `json:"-"`
}

func (s *DiscordService) processIncomingMessage(msg discordIncomingMessage) {
	s.processDiscordEvent(context.Background(), msg)
}
func (s *DiscordService) processDiscordEvent(parent context.Context, msg discordIncomingMessage) {
	if msg.ChannelID == "" || msg.UserID == "" || strings.TrimSpace(msg.Text) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(parent, discordProcessTimeout)
	defer cancel()

	kind, target := "channel", msg.ChannelID
	if msg.IsDM {
		kind, target = "user", msg.UserID
	} else if msg.ParentChannelID != "" {
		target = msg.ParentChannelID
	}
	event := botMessage{provider: "discord", scope: msg.GuildID, account: msg.BotID, sender: msg.UserID, conversation: msg.replyChannelID(), parent: msg.MessageID, kind: kind, target: target, id: msg.MessageID}
	if s.installation != nil {
		// Discord uses the thread channel itself as the conversation. Parent
		// identifies the message being answered, never the ordering key.
		event.connection, event.lease = s.installation.id, s.installation.lease
		payload, err := json.Marshal(msg)
		if err != nil || ctx.Err() != nil || msg.BotID != s.installation.account || event.connection == "" || event.lease == "" {
			reportDiscordIntakeFailure(msg.MessageID)
			return
		}
		event.payload = payload
		if _, done := s.channelMessageRouter.receiveBot(ctx, event, nil, nil); !done {
			reportDiscordIntakeFailure(msg.MessageID)
		}
		return
	}
	if !s.discordHandoffReady() {
		applog.Infof("[discord] incoming message ignored: service dependencies are not fully configured")
		return
	}
	managed, _ := s.channelMessageRouter.receiveBot(ctx, event, func(ctx context.Context, project string) (context.Context, error) {
		ctx, err := s.senderPrincipalContext(ctx, msg.UserID)
		if err != nil {
			return ctx, err
		}
		if s.requiresVerifiedDiscordIdentity() {
			return s.authorizeSenderAction(ctx, project, msg.UserID)
		}
		if s.discordAuthRepo != nil {
			ok, err := s.discordAuthRepo.IsAuthorizedAnywhere(ctx, msg.UserID)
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
		s.ingestDiscordMessage(ctx, msg, func() { handed = true })
		return handed
	})
	if !managed {
		s.ingestDiscordMessage(ctx, msg, nil)
	}
}

func (s *DiscordService) discordHandoffReady() bool {
	return s.taskRepo != nil && s.execRepo != nil && s.llmConfigRepo != nil && s.llmSvc != nil && s.taskSvc != nil && s.projectRepo != nil
}

func (s *DiscordService) ingestDiscordMessage(ctx context.Context, msg discordIncomingMessage, handoff func()) {
	start := time.Now()
	event, _ := ctx.Value(botDeliveryKey{}).(channel.Event)
	if s.installation != nil {
		if handoff == nil || !s.matchesDiscordAccount(event.Origin) || event.Origin.Sender != msg.UserID || event.Origin.Project == "" || event.Origin.Project != ctx.Value(botProjectKey{}) {
			return
		}
	} else {
		var identityErr error
		ctx, identityErr = s.senderPrincipalContext(ctx, msg.UserID)
		if identityErr != nil {
			applog.Infof("[discord] sender identity denied: %v", identityErr)
			return
		}
	}
	projectID := s.getActiveProject(ctx, msg.UserID)
	if projectID == "" {
		_ = s.sendDiscordMessage(msg.replyChannelID(), msg.MessageID, "No active project found. Please create a project first in the web UI.")
		return
	}
	if handoff == nil && !s.checkAuthorization(ctx, projectID, msg.UserID) {
		applog.Infof("[discord] unauthorized access blocked for user=%s project=%s", msg.UserID, projectID)
		_ = s.sendDiscordMessage(msg.replyChannelID(), msg.MessageID, "You are not authorized to use Discord access for this project. Contact the project owner to get access.")
		return
	}
	discordAckID := ""
	ctx = models.WithChannelSenderName(ctx, models.TaskOriginDiscord, msg.Username)
	runChannelChatIngress(ctx, channelChatIngressOptions{
		OnDurableHandoff: handoff,
		Router:           s.channelMessageRouter,
		PromoteQueued:    s.queuedTurnPromoter,
		Platform:         "discord",
		ProjectID:        projectID,
		Message:          msg.Text,
		Source:           msg.Source,
		Surface:          chatcontrol.SurfaceDiscord,
		HasAttachments:   len(msg.Attachments) > 0,
		Start:            start,
		TaskRepo:         s.taskRepo,
		ExecRepo:         s.execRepo,
		ThreadInputRepo:  s.threadInputRepo,
		LLMConfigRepo:    s.llmConfigRepo,
		ChatBroadcaster:  s.chatBroadcaster,
		UploadsDir:       s.uploadsDir,
		TaskSvc:          s.taskSvc,
		ScheduleRepo:     s.scheduleRepo,
		AgentRepo:        s.agentRepo,
		ProjectRepo:      s.projectRepo,
		DownloadAttachments: func(ctx context.Context) (channelChatIngressDownloadResult, error) {
			if len(msg.Attachments) == 0 {
				return channelChatIngressDownloadResult{}, nil
			}
			attCtx, imgAtts, chatAtts, err := s.downloadDiscordAttachments(ctx, msg.Attachments)
			if err != nil && s.installation != nil {
				// Transport errors may contain the signed CDN URL.
				err = errors.New("Discord attachment download failed")
			}
			return channelChatIngressDownloadResult{AttachmentContext: attCtx, ImageAttachments: imgAtts, ChatAttachments: chatAtts}, err
		},
		IncomingAttachmentsNeedVision: func() bool { return discordIncomingAttachmentsRequireVision(msg.Attachments) },
		AttachmentDownloadFailureMessage: func(error, bool) string {
			return "Failed to process attachment: unable to download attachment. Please try again."
		},
		SavePendingAttachments: s.saveChatAttachmentsToPendingSession,
		FindActiveExecution:    s.execRepo.FindLatestActiveChatExecution,
		RecordAttachmentFailure: func(ctx context.Context, agentID, msgText string) {
			s.recordQueuedAttachmentFailure(ctx, projectID, agentID, msg, msgText)
		},
		NewQueuedInput: func() *models.ThreadInput {
			return &models.ThreadInput{DiscordChannelID: msg.replyChannelID(), DiscordThreadID: msg.ThreadID, DiscordMessageID: msg.MessageID, DiscordUserID: msg.UserID}
		},
		OnAttachmentDownloadFailed: func(_ context.Context, msgText string) {
			_ = s.sendDiscordMessage(msg.replyChannelID(), msg.MessageID, "⚠️ "+msgText)
		},
		OnAttachmentStoreFailed: func(_ context.Context, msgText string) {
			_ = s.sendDiscordMessage(msg.replyChannelID(), msg.MessageID, "⚠️ "+msgText)
		},
		OnModelSelectionFailed: func(_ context.Context, err error) {
			_ = s.sendDiscordMessage(msg.replyChannelID(), msg.MessageID, fmt.Sprintf("Error selecting model: %v", err))
		},
		OnActiveLookupFailed: func(context.Context) {
			_ = s.sendDiscordMessage(msg.replyChannelID(), msg.MessageID, "Error checking active chat response. Please try again.")
		},
		OnQueueFailure: func(context.Context) {
			_ = s.sendDiscordMessage(msg.replyChannelID(), msg.MessageID, "Error queueing your message. Please try again.")
		},
		OnQueued: func(context.Context) {
			_ = s.sendDiscordMessage(msg.replyChannelID(), msg.MessageID, "Queued. I'll send this after the current response finishes.")
		},
		FirstTurn: channelChatIngressFirstTurnOptions{
			ChatAttachmentRepo: s.chatAttachmentRepo,
			Task:               &models.Task{Title: fmt.Sprintf("Discord %s: %s", time.Now().Format("15:04:05.000"), util.Truncate(msg.Text, 47)), CreatedVia: models.TaskOriginDiscord},
			ReplyContext:       ChannelReplyContext{Source: models.TaskOriginDiscord, DiscordChannelID: msg.replyChannelID(), DiscordThreadID: msg.ThreadID, DiscordMessageID: msg.MessageID, DiscordUserID: msg.UserID},
			RuntimeToolsForTask: func(taskID string) *llmcontracts.RuntimeTools {
				return s.buildDiscordActionToolRuntimeForTask(projectID, taskID, discordActionContext{
					origin:    event.Origin,
					ChannelID: msg.replyChannelID(),
					ThreadID:  msg.ThreadID,
					MessageID: msg.MessageID,
					UserID:    msg.UserID,
				}, nil)
			},
			ChannelChatRunner: s.channelChatRunner,
			CreateTaskContext: func(ctx context.Context, taskID string) error {
				if s.discordTaskContextRepo == nil {
					return nil
				}
				return s.discordTaskContextRepo.Upsert(ctx, &models.DiscordTaskContext{TaskID: taskID, DiscordChannelID: msg.replyChannelID(), DiscordThreadID: msg.ThreadID, DiscordMessageID: msg.MessageID, DiscordUserID: msg.UserID})
			},
			CompleteExecution: channelCompletionFunc("discord", s.execRepo, s.taskRepo, s.executionStreamHub, s.queuedTurnPromoter),
			LinkAttachments:   s.linkAttachmentsToExecution, AttachmentContextAndImages: discordAttachmentContextAndImages,
			ListChatHistory: func(ctx context.Context, projectID string) ([]models.Execution, error) {
				return s.execRepo.ListChatHistory(ctx, projectID, discordChatHistoryLimit)
			},
			FilterChatHistory: filterDiscordChatHistory,
			OnTaskCreateFailure: func(context.Context) {
				_ = s.sendDiscordMessage(msg.replyChannelID(), msg.MessageID, "Error processing your message. Please try again.")
			},
			OnTaskContextFailure: func(context.Context) {
				_ = s.sendDiscordMessage(msg.replyChannelID(), msg.MessageID, "Error processing your message. Please try again.")
			},
			OnExecutionCreateFailure: func(context.Context) {
				_ = s.sendDiscordMessage(msg.replyChannelID(), msg.MessageID, "Error processing your message. Please try again.")
			},
			OnAttachmentLinkFailure: func(_ context.Context, msgText string) {
				_ = s.sendDiscordMessage(msg.replyChannelID(), msg.MessageID, "⚠️ "+msgText)
			},
			PrepareRunner: func(ctx context.Context, taskID, execID string) int {
				discordAckID, _ = s.sendDiscordMessageWithID(msg.replyChannelID(), msg.MessageID, "Thinking...")
				if discordAckID != "" && s.discordTaskContextRepo != nil {
					if err := s.discordTaskContextRepo.Upsert(ctx, &models.DiscordTaskContext{TaskID: taskID, DiscordChannelID: msg.replyChannelID(), DiscordThreadID: msg.ThreadID, DiscordMessageID: discordAckID, DiscordUserID: msg.UserID}); err != nil {
						applog.Infof("[discord] update chat ack context failed task=%s: %v", taskID, err)
					}
				}
				return 0
			},
			OnRunnerUnavailable: func(_ context.Context, msgText string, _ int) {
				_ = s.editOrSendDiscordMessage(msg.replyChannelID(), discordAckID, msg.MessageID, msgText)
			},
		},
	})
}

func (m discordIncomingMessage) replyChannelID() string {
	if m.ThreadID != "" {
		return m.ThreadID
	}
	return m.ChannelID
}

func (s *DiscordService) recordQueuedAttachmentFailure(ctx context.Context, projectID, agentID string, msg discordIncomingMessage, msgText string) {
	if s.taskRepo == nil || s.execRepo == nil {
		if s.chatBroadcaster != nil {
			s.chatBroadcaster.Publish(events.ChatEvent{ActorUserID: models.ActorUserID(ctx), Type: events.ChatNewMessage, ProjectID: projectID, Message: msg.Text, Source: msg.Source, Queued: true, HasAttachments: len(msg.Attachments) > 0})
		}
		return
	}
	task := &models.Task{
		ProjectID:  projectID,
		Title:      fmt.Sprintf("Discord %s: %s", time.Now().Format("15:04:05.000"), util.Truncate(msg.Text, 47)),
		Prompt:     msg.Text,
		Status:     models.StatusPending,
		Category:   models.CategoryChat,
		AgentID:    &agentID,
		CreatedVia: models.TaskOriginDiscord,
	}
	if err := s.taskRepo.Create(ctx, task); err != nil {
		applog.Infof("[discord] create queued attachment failure task failed: %v", err)
		if s.chatBroadcaster != nil {
			s.chatBroadcaster.Publish(events.ChatEvent{ActorUserID: models.ActorUserID(ctx), Type: events.ChatNewMessage, ProjectID: projectID, Message: msg.Text, Source: msg.Source, Queued: true, HasAttachments: len(msg.Attachments) > 0})
		}
		return
	}
	if s.discordTaskContextRepo != nil {
		if err := s.discordTaskContextRepo.Upsert(ctx, &models.DiscordTaskContext{
			TaskID:           task.ID,
			DiscordChannelID: msg.replyChannelID(),
			DiscordThreadID:  msg.ThreadID,
			DiscordMessageID: msg.MessageID,
			DiscordUserID:    msg.UserID,
		}); err != nil {
			applog.Infof("[discord] create queued attachment failure context failed task=%s: %v", task.ID, err)
		}
	}
	exec := &models.Execution{TaskID: task.ID, AgentConfigID: agentID, Status: models.ExecRunning, PromptSent: msg.Text}
	if err := s.execRepo.Create(ctx, exec); err != nil {
		applog.Infof("[discord] create queued attachment failure execution failed task=%s: %v", task.ID, err)
		_ = s.taskRepo.Delete(ctx, task.ID)
		if s.chatBroadcaster != nil {
			s.chatBroadcaster.Publish(events.ChatEvent{ActorUserID: models.ActorUserID(ctx), Type: events.ChatNewMessage, ProjectID: projectID, Message: msg.Text, Source: msg.Source, Queued: true, HasAttachments: len(msg.Attachments) > 0})
		}
		return
	}
	channelCompletionFunc("discord", s.execRepo, s.taskRepo, s.executionStreamHub, s.queuedTurnPromoter)(ctx, exec.ID, task.ID, "", msgText, 0, 0)
	if s.chatBroadcaster != nil {
		s.chatBroadcaster.Publish(events.ChatEvent{ActorUserID: exec.AuthorUserID, Type: events.ChatNewMessage, ProjectID: projectID, ExecID: exec.ID, AuthorName: channelEventAuthor(s.taskSvc, exec.AuthorName), TaskID: task.ID, Message: msg.Text, Source: msg.Source, AgentName: "", HasAttachments: len(msg.Attachments) > 0})
	}
}

func (s *DiscordService) SendTaskCompletionToThread(ctx context.Context, channelID, threadID, messageID, taskTitle, output, errMsg, userID string) {
	if !s.IsSendResponsesEnabled(ctx) || channelID == "" {
		return
	}
	message := formatDiscordTaskCompletion(taskTitle, output, errMsg)
	if err := s.sendDiscordMessage(channelID, messageID, message); err != nil {
		applog.Infof("[discord] send completion notification failed for channel=%s thread=%s user=%s: %v", channelID, threadID, userID, err)
	}
}

func (s *DiscordService) SendTaskCompletionNotification(ctx context.Context, task models.Task, output string, errMsg string) {
	if !s.channelMessageRouter.LegacyAllowed(ctx, task.ProjectID, "discord") {
		return
	}
	if task.CreatedVia != models.TaskOriginDiscord && task.ID != "" && s.taskRepo != nil {
		loaded, err := s.taskRepo.GetByID(ctx, task.ID)
		if err == nil && loaded != nil {
			task = *loaded
		}
	}
	if task.CreatedVia != models.TaskOriginDiscord || task.Category == models.CategoryChat || !s.IsSendResponsesEnabled(ctx) || s.discordTaskContextRepo == nil {
		return
	}
	ctxRecord, err := s.discordTaskContextRepo.GetByTaskID(ctx, task.ID)
	if err != nil || ctxRecord == nil {
		return
	}
	if err := s.sendDiscordMessage(ctxRecord.DiscordChannelID, ctxRecord.DiscordMessageID, formatDiscordTaskCompletion(task.Title, output, errMsg)); err != nil {
		applog.Infof("[discord] send completion notification failed for task=%s: %v", task.ID, err)
	}
}

func (s *DiscordService) SendChatResponse(ctx context.Context, task models.Task, output string, errMsg string) {
	if !s.channelMessageRouter.LegacyAllowed(ctx, task.ProjectID, "discord") {
		return
	}
	if task.CreatedVia != models.TaskOriginDiscord || task.Category != models.CategoryChat || s.discordTaskContextRepo == nil || !s.IsSendResponsesEnabled(ctx) {
		return
	}
	ctxRecord, err := s.discordTaskContextRepo.GetByTaskID(ctx, task.ID)
	if err != nil || ctxRecord == nil {
		return
	}
	message := ""
	if errMsg != "" {
		message = fmt.Sprintf("Error: %s", util.Truncate(errMsg, 220))
	} else {
		message = llmoutput.CleanChatOutputForDisplay(output)
		if message == "" {
			message = "(No response)"
		}
	}
	if err := s.editOrSendDiscordMessage(ctxRecord.DiscordChannelID, ctxRecord.DiscordMessageID, ctxRecord.DiscordMessageID, message); err != nil {
		applog.Infof("[discord] send chat response failed for task=%s: %v", task.ID, err)
	}
}

func (s *DiscordService) checkAuthorization(ctx context.Context, projectID, discordUserID string) bool {
	if projectID != "" && !s.channelMessageRouter.LegacyAllowed(ctx, projectID, "discord") {
		return false
	}
	if s.requiresVerifiedDiscordIdentity() {
		_, err := s.authorizeSenderAction(ctx, projectID, discordUserID)
		return err == nil
	}
	if s.discordAuthRepo == nil {
		return true
	}
	authorized, err := s.discordAuthRepo.IsAuthorizedAnywhere(ctx, discordUserID)
	if err != nil {
		if strings.TrimSpace(projectID) == "" {
			applog.Infof("[discord] auth check error for user=%s anywhere: %v", discordUserID, err)
		} else {
			applog.Infof("[discord] auth check error for user=%s project=%s: %v", discordUserID, projectID, err)
		}
		return false
	}
	return authorized
}

func (s *DiscordService) getActiveProject(ctx context.Context, userID string) string {
	if project, ok := ctx.Value(botProjectKey{}).(string); ok {
		return project
	}
	if s.installation != nil {
		return ""
	}
	key := strings.TrimSpace(userID)
	for {
		s.mu.RLock()
		if projectID, ok := s.userProjects[key]; ok {
			s.mu.RUnlock()
			return projectID
		}
		generation := s.projectSelectionGeneration
		s.mu.RUnlock()

		if s.discordUserProjectRepo != nil {
			if saved, err := s.discordUserProjectRepo.GetUserProject(ctx, key); err == nil && saved != "" {
				if selected, ok := s.populateActiveProject(key, saved, generation); ok {
					return selected
				}
				continue
			} else if err != nil {
				applog.Infof("[discord] error loading persisted project for user=%s: %v", key, err)
			}
		}

		if s.projectRepo == nil {
			return ""
		}
		projects, err := s.projectRepo.ListSelectorOptions(ctx)
		if err != nil || len(projects) == 0 {
			return ""
		}
		selected := fallbackProjectID(projects)
		if s.requiresVerifiedDiscordIdentity() {
			selected = s.boundFallbackProject(ctx, key, projects)
			if selected == "" {
				return ""
			}
		}
		if cached, ok := s.populateActiveProject(key, selected, generation); ok {
			return cached
		}
	}
}

func (s *DiscordService) InvalidateProjectSelection(projectID string) {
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

func (s *DiscordService) populateActiveProject(key, projectID string, expectedGeneration uint64) (string, bool) {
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

func (s *DiscordService) buildDiscordActionToolRuntimeForTask(projectID, callerTaskID string, actionCtx discordActionContext, collector *channelActionSummaryCollector) *llmcontracts.RuntimeTools {
	handlers := s.discordActionHandlersForTask(projectID, callerTaskID, actionCtx, collector)
	runtime := buildFullChannelActionToolRuntime(chatcontrol.SurfaceDiscord, handlers)
	if s.installation != nil {
		runtime.Definitions = slices.DeleteFunc(slices.Clone(runtime.Definitions), func(def llmcontracts.RuntimeToolDefinition) bool { return def.Name == "switch_project" })
	}
	return runtime
}

type discordActionContext struct {
	origin    channel.Origin
	ChannelID string
	ThreadID  string
	MessageID string
	UserID    string
}

func (s *DiscordService) discordActionHandlersForTask(projectID, callerTaskID string, actionCtx discordActionContext, collector *channelActionSummaryCollector) map[string]chatcontrol.RuntimeActionHandler {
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
					if err := s.taskRepo.UpdateDiscordOrigin(ctx, t.ID); err != nil {
						applog.Infof("[discord] runtime create_task update discord origin failed for task=%s: %v", t.ID, err)
					}
				}
				if s.discordTaskContextRepo != nil {
					_ = s.discordTaskContextRepo.Upsert(ctx, &models.DiscordTaskContext{TaskID: t.ID, DiscordChannelID: actionCtx.ChannelID, DiscordThreadID: actionCtx.ThreadID, DiscordMessageID: actionCtx.MessageID, DiscordUserID: actionCtx.UserID})
				}
			}
			return nil
		},
	})
	mergeChannelRuntimeActionHandlers(handlers, buildChannelGoalActionHandlers(channelGoalActionHandlerOptions{ProjectID: projectID, TaskRepo: s.taskRepo, TaskGoalSvc: s.taskGoalSvc}))
	router := s.channelMessageRouter
	if s.installation != nil {
		router = router.ForWork(callerTaskID)
	}
	mergeChannelRuntimeActionHandlers(handlers, buildChannelThreadActionHandlers(channelThreadActionHandlerOptions{
		Platform:        "discord",
		ProjectID:       projectID,
		Surface:         chatcontrol.SurfaceDiscord,
		Source:          models.TaskOriginDiscord,
		ActorID:         actionCtx.UserID,
		TaskRepo:        s.taskRepo,
		ExecRepo:        s.execRepo,
		ThreadInputRepo: s.threadInputRepo,
		LLMConfigRepo:   s.llmConfigRepo,

		ChannelTaskRunner:        s.channelTaskRunner,
		QueuedTaskThreadPromoter: s.queuedTaskThreadPromoter,
		OnTaskInputQueued:        s.taskSvc.notifyTaskInputQueued,
		CompleteExecution:        channelCompletionFunc("discord", s.execRepo, s.taskRepo, s.executionStreamHub, s.queuedTurnPromoter),
		ChannelMessageRouter:     router,
		ReplyContext:             ChannelReplyContext{ConnectionID: actionCtx.origin.ConnectionID, Source: models.TaskOriginDiscord, DiscordChannelID: actionCtx.ChannelID, DiscordThreadID: actionCtx.ThreadID, DiscordMessageID: actionCtx.MessageID, DiscordUserID: actionCtx.UserID},
		NewQueuedInput: func(_ *models.Task, runExecutionID, agentID string) *models.ThreadInput {
			return &models.ThreadInput{ConnectionID: actionCtx.origin.ConnectionID, DiscordChannelID: actionCtx.ChannelID, DiscordThreadID: actionCtx.ThreadID, DiscordMessageID: actionCtx.MessageID, DiscordUserID: actionCtx.UserID}
		},
		FilterHistory: filterDiscordChatHistory,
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
		SettingsRepo:      s.settingsRepo,
		ProjectRepo:       s.projectRepo,
		AlertSvc:          s.alertSvc,
		UsageAnalyticsSvc: s.usageAnalyticsSvc,
		UpcomingSvc:       s.upcomingSvc,
		DiscordStatus:     s.GetConnectionStatus,
		DiscordAuthRepo:   s.discordAuthRepo,
		EmailStatus:       s.emailStatus,
		WebhookRepo:       s.webhookRepo,
		ChannelTargets:    channelTargetsFromRouter(s.channelMessageRouter),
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
			if !s.checkAuthorization(ctx, project.ID, actionCtx.UserID) {
				return fmt.Errorf("Discord user %q is not authorized to use project %q", actionCtx.UserID, project.Name)
			}
			return s.setActiveProject(ctx, actionCtx.UserID, project.ID)
		},
	}))
	mergeChannelRuntimeActionHandlers(handlers, buildChannelContextModeActionHandlers(channelContextModeActionHandlerOptions{
		ChannelDisplayName: "Discord",
		ProjectID:          projectID,
		ProjectRepo:        s.projectRepo,
	}))
	if s.installation != nil {
		delete(handlers, "switch_project")
		handlers["list_capabilities"] = func(context.Context, json.RawMessage) (string, error) {
			actions := chatcontrol.ListForContext(models.ChatModeOrchestrate, chatcontrol.SurfaceDiscord)
			actions = slices.DeleteFunc(actions, func(a chatcontrol.ActionSummary) bool { return a.Name == "switch_project" })
			return formatChannelCapabilities(actions), nil
		}
	}
	for name, handler := range handlers {
		handlers[name] = func(ctx context.Context, input json.RawMessage) (string, error) {
			var authorized context.Context
			var err error
			if s.installation != nil {
				if s.channelMessageRouter == nil || projectID != actionCtx.origin.Project || actionCtx.UserID != actionCtx.origin.Sender || s.ValidateDiscordOrigin(ctx, actionCtx.origin) != nil {
					return "", authz.ErrDenied
				}
				authorized, err = s.channelMessageRouter.authorizeBotAction(ctx, actionCtx.origin)
			} else {
				authorized, err = s.authorizeSenderAction(ctx, projectID, actionCtx.UserID)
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

func (s *DiscordService) setActiveProject(ctx context.Context, userID, projectID string) error {
	if _, err := s.authorizeSenderAction(ctx, projectID, userID); err != nil {
		return err
	}
	key := strings.TrimSpace(userID)
	s.projectSelectionMutationMu.Lock()
	defer s.projectSelectionMutationMu.Unlock()
	if s.discordUserProjectRepo != nil {
		if err := s.discordUserProjectRepo.SetUserProject(ctx, key, projectID); err != nil {
			applog.Infof("[discord] persist active project failed for user=%s: %v", key, err)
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

var errDiscordThread = errors.New("could not verify Discord thread belongs to the target channel")

// DiscordThreadLookup can be embedded by a managed runtime with its own session.
type DiscordThreadLookup struct{ Session *discordgo.Session }

func (l DiscordThreadLookup) DiscordDMRecipient(ctx context.Context, id string) (string, error) {
	if l.Session == nil || !discordSnowflakePattern.MatchString(id) {
		return "", channel.ErrUnavailable
	}
	ch, err := l.Session.Channel(id, discordgo.WithContext(ctx), discordgo.WithRestRetries(0))
	if err != nil || ch == nil || ch.ID != id {
		return "", discordLookupError(err)
	}
	switch ch.Type {
	case discordgo.ChannelTypeDM:
		if len(ch.Recipients) == 1 && ch.Recipients[0] != nil && discordID(ch.Recipients[0].ID) && ch.GuildID == "" && !ch.Recipients[0].Bot {
			return ch.Recipients[0].ID, nil
		}
	case discordgo.ChannelTypeGuildText, discordgo.ChannelTypeGuildNews, discordgo.ChannelTypeGuildVoice, discordgo.ChannelTypeGuildStageVoice:
		if discordID(ch.GuildID) {
			return "", nil
		}
	}
	return "", channel.ErrUnavailable
}

func (l DiscordThreadLookup) DiscordThreadParent(ctx context.Context, id string) (string, error) {
	if l.Session == nil || !discordSnowflakePattern.MatchString(id) {
		return "", errDiscordThread
	}
	thread, err := l.Session.Channel(id, discordgo.WithContext(ctx), discordgo.WithRestRetries(0))
	if err != nil || thread == nil || thread.ID != id || !thread.IsThread() || thread.ParentID == "" {
		return "", errDiscordThread
	}
	return thread.ParentID, nil
}

var errDiscordBotTokenMissing = errors.New("discord bot token is not configured")

func (s *DiscordService) SendOutboundMessage(ctx context.Context, channelID, threadID, text string) SendMessageResult {
	if s.installation != nil || !s.channelMessageRouter.permitsSingletonSend(ctx, "discord") {
		return beforeSendError("channel authorization required")
	}
	channelID = strings.TrimSpace(channelID)
	threadID = strings.TrimSpace(threadID)
	if channelID == "" {
		return SendMessageResult{SafeToRetry: true, Platform: "discord", Error: "discord channel id is required"}
	}
	if strings.TrimSpace(text) == "" {
		return SendMessageResult{SafeToRetry: true, Platform: "discord", Target: formatResolvedMessageTarget("discord", channelID, threadID), Error: "message is required"}
	}
	messageID, err := s.sendDiscordMessageToTarget(ctx, channelID, threadID, "", text)
	if err != nil {
		return SendMessageResult{SafeToRetry: errors.Is(err, errDiscordBotTokenMissing) || errors.Is(err, errDiscordThread), Platform: "discord", Target: formatResolvedMessageTarget("discord", channelID, threadID), Error: err.Error()}
	}
	return SendMessageResult{OK: true, Platform: "discord", Target: formatResolvedMessageTarget("discord", channelID, threadID), MessageID: messageID}
}

func (s *DiscordService) SendOutboundDirectMessage(ctx context.Context, userID, text string) SendMessageResult {
	if s.installation != nil || !s.channelMessageRouter.permitsSingletonSend(ctx, "discord") {
		return beforeSendError("channel authorization required")
	}
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return SendMessageResult{SafeToRetry: true, Platform: "discord", Error: "discord user id is required"}
	}
	if strings.TrimSpace(text) == "" {
		return SendMessageResult{SafeToRetry: true, Platform: "discord", Target: formatResolvedMessageTarget("discord", userID, ""), Error: "message is required"}
	}
	channelID, err := s.openDiscordDirectMessage(userID)
	if err != nil {
		// Opening the conversation never submits the message body.
		return SendMessageResult{SafeToRetry: true, Platform: "discord", Target: formatResolvedMessageTarget("discord", userID, ""), Error: err.Error()}
	}
	messageID, err := s.sendDiscordMessageWithID(channelID, "", text)
	if err != nil {
		return SendMessageResult{SafeToRetry: errors.Is(err, errDiscordBotTokenMissing), Platform: "discord", Target: formatResolvedMessageTarget("discord", userID, ""), Error: err.Error()}
	}
	return SendMessageResult{OK: true, Platform: "discord", Target: formatResolvedMessageTarget("discord", userID, ""), MessageID: messageID}
}

func (s *DiscordService) openDiscordDirectMessage(userID string) (string, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return "", fmt.Errorf("discord user id is required")
	}
	if s.createDMChannelFunc != nil {
		return s.createDMChannelFunc(userID)
	}
	s.mu.RLock()
	session := s.session
	s.mu.RUnlock()
	if session == nil {
		botToken := strings.TrimSpace(s.getSetting(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), DiscordSettingBotToken))
		if botToken == "" {
			return "", errDiscordBotTokenMissing
		}
		var err error
		session, err = discordgo.New("Bot " + botToken)
		if err != nil {
			return "", err
		}
	}
	channel, err := session.UserChannelCreate(userID)
	if err != nil {
		return "", fmt.Errorf("open discord direct message: %w", err)
	}
	if channel == nil || strings.TrimSpace(channel.ID) == "" {
		return "", fmt.Errorf("open discord direct message: missing channel id")
	}
	return strings.TrimSpace(channel.ID), nil
}

func (s *DiscordService) sendDiscordMessage(channelID, messageID, text string) error {
	_, err := s.sendDiscordMessageWithID(channelID, messageID, text)
	return err
}

func (s *DiscordService) sendDiscordMessageWithID(channelID, messageID, text string) (string, error) {
	return s.sendDiscordMessageToTarget(persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID), channelID, "", messageID, text)
}

func (s *DiscordService) sendDiscordMessageToTarget(ctx context.Context, channelID, threadID, messageID, text string) (string, error) {
	if s.installation != nil {
		return "", channel.ErrUnavailable
	}
	if strings.TrimSpace(channelID) == "" || strings.TrimSpace(text) == "" {
		return "", nil
	}
	s.mu.RLock()
	session := s.session
	s.mu.RUnlock()
	if session == nil && (threadID != "" || s.sendMessageFunc == nil) {
		botToken := strings.TrimSpace(s.getSetting(ctx, DiscordSettingBotToken))
		if botToken == "" {
			return "", errDiscordBotTokenMissing
		}
		var err error
		session, err = discordgo.New("Bot " + botToken)
		if err != nil {
			return "", err
		}
	}
	if threadID != "" {
		parent, err := (DiscordThreadLookup{Session: session}).DiscordThreadParent(ctx, threadID)
		if err != nil || parent != channelID || !s.channelMessageRouter.permitsSingletonSend(ctx, "discord") {
			return "", errDiscordThread
		}
		channelID = threadID
	}
	if s.sendMessageFunc != nil {
		return s.sendMessageFunc(channelID, messageID, text)
	}
	// A timeout or gateway error can follow a successful POST. Disable the
	// SDK's 502 replay and fall back only for an explicitly missing reference.
	noReplay := discordgo.WithRestRetries(0)
	messageID = strings.TrimSpace(messageID)
	var firstID string
	for _, chunk := range splitDiscordMessage(text) {
		var msg *discordgo.Message
		var err error
		if messageID != "" {
			ref := &discordgo.MessageReference{MessageID: messageID, ChannelID: channelID}
			msg, err = session.ChannelMessageSendReply(channelID, chunk, ref, noReplay)
			var rejection *discordgo.RESTError
			if errors.As(err, &rejection) && rejection.Response != nil && rejection.Response.StatusCode == http.StatusNotFound &&
				rejection.Message != nil && rejection.Message.Code == discordgo.ErrCodeUnknownMessage {
				messageID = ""
			}
		}
		if messageID == "" {
			msg, err = session.ChannelMessageSend(channelID, chunk, noReplay)
		}
		if err != nil {
			return firstID, fmt.Errorf("send discord message: %w", err)
		}
		if firstID == "" && msg != nil {
			firstID = msg.ID
		}
	}
	return firstID, nil
}

func (s *DiscordService) editOrSendDiscordMessage(channelID, editMessageID, replyMessageID, text string) error {
	if s.installation != nil {
		return channel.ErrUnavailable
	}
	if strings.TrimSpace(channelID) == "" || strings.TrimSpace(text) == "" {
		return nil
	}
	if editMessageID != "" && s.sendMessageFunc == nil {
		s.mu.RLock()
		session := s.session
		s.mu.RUnlock()
		if session != nil {
			chunk := text
			if len(chunk) > discordMessageLimit {
				chunk = messagePrefix(chunk, discordMessageLimit-3) + "..."
			}
			if _, err := session.ChannelMessageEdit(channelID, editMessageID, chunk); err == nil {
				return nil
			}
		}
	}
	return s.sendDiscordMessage(channelID, replyMessageID, text)
}

func splitDiscordMessage(text string) []string { return splitMessage(text, discordMessageLimit) }
func formatDiscordTaskCompletion(taskTitle, output, errMsg string) string {
	if errMsg != "" {
		return fmt.Sprintf("Task failed: %s\n\n%s", taskTitle, util.Truncate(errMsg, 500))
	}
	cleaned := llmoutput.CleanChatOutputForDisplay(output)
	if cleaned == "" {
		cleaned = "(No output)"
	}
	return fmt.Sprintf("Task completed: %s\n\n%s", taskTitle, util.Truncate(cleaned, 3500))
}
func filterDiscordChatHistory(executions []models.Execution, currentExecID string) []models.Execution {
	return filterSlackChatHistory(executions, currentExecID)
}
func sanitizeDiscordText(text, botID string) string {
	cleaned := discordMentionRegex.ReplaceAllString(text, "")
	if botID != "" {
		cleaned = strings.ReplaceAll(cleaned, "<@"+botID+">", "")
		cleaned = strings.ReplaceAll(cleaned, "<@!"+botID+">", "")
	}
	return strings.TrimSpace(cleaned)
}
func discordMentionsBot(mentions []*discordgo.User, botID string) bool {
	if botID == "" {
		return false
	}
	for _, user := range mentions {
		if user != nil && user.ID == botID {
			return true
		}
	}
	return false
}
func discordThreadID(msg *discordgo.Message) string {
	if msg == nil || msg.Thread == nil {
		return ""
	}
	return msg.Thread.ID
}
func discordDisplayName(user *discordgo.User) string {
	if user == nil {
		return ""
	}
	if user.GlobalName != "" {
		return user.GlobalName
	}
	return user.Username
}

func discordIncomingAttachmentsFromMessage(attachments []*discordgo.MessageAttachment) []discordIncomingAttachment {
	if len(attachments) == 0 {
		return nil
	}
	out := make([]discordIncomingAttachment, 0, len(attachments))
	for _, att := range attachments {
		if att == nil {
			continue
		}
		out = append(out, discordIncomingAttachment{
			ID:          strings.TrimSpace(att.ID),
			FileName:    strings.TrimSpace(att.Filename),
			ContentType: strings.TrimSpace(att.ContentType),
			Size:        att.Size,
			URL:         strings.TrimSpace(att.URL),
			ProxyURL:    strings.TrimSpace(att.ProxyURL),
		})
	}
	return out
}

func discordAttachmentPrompt(attachments []*discordgo.MessageAttachment) string {
	names := make([]string, 0, len(attachments))
	for _, att := range attachments {
		if att != nil && att.Filename != "" {
			names = append(names, att.Filename)
		}
	}
	if len(names) == 0 {
		return "User sent an attachment."
	}
	return "User sent attachment(s): " + strings.Join(names, ", ")
}

func (s *DiscordService) downloadDiscordAttachments(ctx context.Context, files []discordIncomingAttachment) (string, []models.Attachment, []models.ChatAttachment, error) {
	chatAttachments, err := s.downloadDiscordFiles(ctx, files)
	if err != nil {
		return "", nil, nil, err
	}
	attachmentContext, imageAttachments := discordAttachmentContextAndImages(chatAttachments)
	return attachmentContext, imageAttachments, chatAttachments, nil
}

func discordAttachmentContextAndImages(chatAttachments []models.ChatAttachment) (string, []models.Attachment) {
	return channelChatAttachmentContextAndImages(chatAttachments, channelChatMaxInlineTextAttachmentSize)
}

func discordIncomingAttachmentsRequireVision(files []discordIncomingAttachment) bool {
	for _, f := range files {
		fileName := discordSafeFileName(f)
		mediaType := discordIncomingFileMediaType(f, fileName)
		if isChannelChatImageMediaType(mediaType) {
			return true
		}
		if (mediaType == "" || mediaType == "application/octet-stream") && (strings.TrimSpace(f.URL) != "" || strings.TrimSpace(f.ProxyURL) != "") {
			return true
		}
	}
	return false
}

func (s *DiscordService) downloadDiscordFiles(ctx context.Context, files []discordIncomingAttachment) ([]models.ChatAttachment, error) {
	if len(files) == 0 {
		return nil, nil
	}
	if len(files) > discordMaxFilesPerMsg {
		return nil, fmt.Errorf("too many files (%d, max %d)", len(files), discordMaxFilesPerMsg)
	}
	tmpDir, err := os.MkdirTemp("", "discord-attachment-*")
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
		if f.Size > discordMaxFileSize {
			return nil, fmt.Errorf("file %q too large (%d bytes, max %d)", discordFileDisplayName(f), f.Size, discordMaxFileSize)
		}
		fileName := discordSafeFileName(f)
		mediaType := discordIncomingFileMediaType(f, fileName)
		destPath, mediaType, err := s.downloadDiscordFileCandidate(ctx, tmpDir, fileName, mediaType, f)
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
		applog.Infof("[discord] downloaded attachment file=%s size=%d mime=%s path=%s", fileName, info.Size(), mediaType, absPath)
	}
	cleanup = false
	return attachments, nil
}

func (s *DiscordService) downloadDiscordFileCandidate(ctx context.Context, tmpDir, fileName, mediaType string, f discordIncomingAttachment) (string, string, error) {
	candidates := discordAttachmentDownloadURLs(f)
	if len(candidates) == 0 {
		return "", "", fmt.Errorf("file %q has no download URL", discordFileDisplayName(f))
	}
	var lastErr error
	for _, candidateURL := range candidates {
		destPath := filepath.Join(tmpDir, uniqueChannelChatTempFilename(tmpDir, fileName))
		dest, err := os.Create(destPath)
		if err != nil {
			return "", "", fmt.Errorf("failed to create file: %w", err)
		}
		err = s.downloadDiscordFile(ctx, candidateURL, dest)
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
		normalizedMediaType, err := validateChannelChatDownloadedImageFile(destPath, fileName, mediaType, "discord")
		if err == nil {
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

func (s *DiscordService) downloadDiscordFile(ctx context.Context, downloadURL string, writer io.Writer) error {
	parsed, err := url.Parse(strings.TrimSpace(downloadURL))
	if err != nil {
		return err
	}
	if err := validateDiscordAttachmentURL(parsed); err != nil {
		return err
	}
	client := s.httpClient
	if client == nil {
		client = httpclient.New(httpclient.MessagingTimeout)
	}
	downloadClient := *client
	downloadClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	}

	currentURL := parsed
	for redirects := 0; redirects <= discordMaxRedirects; redirects++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, currentURL.String(), nil)
		if err != nil {
			return err
		}
		req.Header.Set("User-Agent", "OpenVibely Discord file downloader")
		resp, err := httpretry.DoRequest(&downloadClient, req)
		if err != nil {
			return err
		}
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			nextURL, err := discordRedirectLocation(currentURL.String(), resp.Header.Get("Location"))
			_ = resp.Body.Close()
			if err != nil {
				return err
			}
			if err := validateDiscordAttachmentURL(nextURL); err != nil {
				return fmt.Errorf("discord attachment download redirected to invalid target: %w", err)
			}
			currentURL = nextURL
			continue
		}
		defer resp.Body.Close()
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return fmt.Errorf("discord attachment download returned HTTP %d", resp.StatusCode)
		}
		n, err := io.Copy(writer, io.LimitReader(resp.Body, discordMaxFileSize+1))
		if err != nil {
			return err
		}
		if n > discordMaxFileSize {
			return fmt.Errorf("discord attachment download exceeded max size %d bytes", discordMaxFileSize)
		}
		return nil
	}
	return fmt.Errorf("discord attachment download exceeded redirect limit")
}

func discordRedirectLocation(currentURL, location string) (*url.URL, error) {
	if strings.TrimSpace(location) == "" {
		return nil, fmt.Errorf("discord attachment download redirect missing Location header")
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

func validateDiscordAttachmentURL(parsed *url.URL) error {
	if parsed == nil {
		return fmt.Errorf("discord attachment URL is empty")
	}
	if !strings.EqualFold(parsed.Scheme, "https") {
		return fmt.Errorf("discord attachment URL scheme %q is not allowed", parsed.Scheme)
	}
	if !discordTrustedAttachmentHost(parsed.Hostname()) {
		return fmt.Errorf("discord attachment URL host %q is not trusted", parsed.Host)
	}
	return nil
}

func discordAttachmentDownloadURLs(f discordIncomingAttachment) []string {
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
	add(f.URL)
	add(f.ProxyURL)
	return urls
}

func discordTrustedAttachmentHost(host string) bool {
	host = strings.ToLower(strings.TrimSpace(host))
	return host == "cdn.discordapp.com" || host == "media.discordapp.net"
}

func (s *DiscordService) saveChatAttachmentsToPendingSession(attachments []models.ChatAttachment) (string, error) {
	return saveChannelChatAttachmentsToPendingSession(s.uploadsDir, "discord-attachment", attachments)
}

func (s *DiscordService) linkAttachmentsToExecution(ctx context.Context, execID string, attachments []models.ChatAttachment) ([]models.ChatAttachment, error) {
	return linkChannelChatAttachmentsToExecution(ctx, execID, attachments, channelChatAttachmentLinkOptions{
		Platform:     "discord",
		UploadsDir:   s.uploadsDir,
		Repo:         s.chatAttachmentRepo,
		FallbackName: "discord-attachment",
	})
}

func discordSafeFileName(f discordIncomingAttachment) string {
	return channelChatSafeIncomingFileName(f.FileName, f.ID, "discord")
}

func discordFileDisplayName(f discordIncomingAttachment) string {
	return discordSafeFileName(f)
}

func discordIncomingFileMediaType(f discordIncomingAttachment, fileName string) string {
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(f.ContentType, ";")[0]))
	if mediaType == "" || mediaType == "application/octet-stream" {
		return mediaTypeFromSlackFilename(fileName)
	}
	return mediaType
}

func discordIsDM(sess *discordgo.Session, channelID, guildID string) bool {
	if guildID == "" {
		return true
	}
	if sess == nil {
		return false
	}
	ch, err := sess.State.Channel(channelID)
	if err != nil || ch == nil {
		ch, _ = sess.Channel(channelID)
	}
	return ch != nil && ch.Type == discordgo.ChannelTypeDM
}
func discordParentChannelID(sess *discordgo.Session, channelID string) string {
	if sess == nil || strings.TrimSpace(channelID) == "" {
		return ""
	}
	ch, err := sess.State.Channel(channelID)
	if err != nil || ch == nil {
		ch, _ = sess.Channel(channelID)
	}
	if ch == nil {
		return ""
	}
	return strings.TrimSpace(ch.ParentID)
}
func (s *DiscordService) requiresMentionForMessage(ctx context.Context, msg discordIncomingMessage) bool {
	return !msg.IsDM
}
func (s *DiscordService) botUserID(ctx context.Context, sess *discordgo.Session) string {
	if sess != nil && sess.State != nil && sess.State.User != nil && sess.State.User.ID != "" {
		return sess.State.User.ID
	}
	return strings.TrimSpace(s.getSetting(ctx, DiscordSettingBotUserID))
}
func (s *DiscordService) getSetting(ctx context.Context, key string) string {
	if s.settingsRepo == nil {
		return ""
	}
	val, _ := s.settingsRepo.Get(ctx, key)
	return val
}
func (s *DiscordService) saveBotIdentity(ctx context.Context, token, botID string) error {
	if s.settingsRepo == nil {
		return nil
	}
	// A gateway start or connection test can finish after a token edit.
	updated, err := s.settingsRepo.CompareAndSetMany(ctx, map[string]string{DiscordSettingBotToken: token}, map[string]string{DiscordSettingBotUserID: botID}, nil)
	if err == nil && !updated {
		return fmt.Errorf("Discord credentials changed during verification")
	}
	return err
}

// Discord's installation-wide allowlist is not application identity. In
// authenticated mode only an admin-attested project binding identifies a sender.
func (s *DiscordService) requiresVerifiedDiscordIdentity() bool {
	return s.workerSvc != nil && s.workerSvc.runOrganizations != nil && !s.workerSvc.runAuthOff
}

// Authenticated senders default only to a project where they hold a binding,
// so fallback selection never discloses or admits an unbound project.
func (s *DiscordService) boundFallbackProject(ctx context.Context, externalID string, projects []models.Project) string {
	if s.discordAuthRepo == nil {
		return ""
	}
	ordered := append([]models.Project(nil), projects...)
	if preferred := fallbackProjectID(projects); preferred != "" {
		for i, project := range ordered {
			if project.ID == preferred {
				ordered[0], ordered[i] = ordered[i], ordered[0]
				break
			}
		}
	}
	for _, project := range ordered {
		if _, err := s.discordAuthRepo.ResolveApplicationUser(ctx, project.ID, externalID); err == nil {
			return project.ID
		}
	}
	return ""
}

// senderPrincipalContext resolves the sender's binding for their selected
// project before any reply, dedupe or persistence. Transport principals never
// grant authority to an external sender.
func (s *DiscordService) senderPrincipalContext(ctx context.Context, externalID string) (context.Context, error) {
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
	if s.discordAuthRepo == nil || strings.TrimSpace(externalID) == "" {
		return ctx, authz.ErrDenied
	}
	// Resolve the project binding before the sender has an application principal.
	projectID := s.getActiveProject(persistence.WithServerMaintenance(ctx), externalID)
	if projectID == "" {
		return ctx, authz.ErrDenied
	}
	mapped, err := s.discordAuthRepo.ResolveApplicationUser(ctx, projectID, externalID)
	if err != nil {
		return ctx, err
	}
	return s.discordPrincipal(models.WithPrincipal(ctx, models.Principal{UserID: mapped}), projectID, externalID, mapped)
}

// authorizeSenderAction rechecks the captured sender at each runtime boundary;
// a rebinding or the connection owner cannot replace the admitted principal.
func (s *DiscordService) authorizeSenderAction(ctx context.Context, projectID, externalID string) (context.Context, error) {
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
	if s.workerSvc.runAuthOff {
		user, err := s.workerSvc.runOrganizations.UserByID(ctx, principal.UserID)
		if err != nil {
			return ctx, err
		}
		if user == nil || user.Disabled {
			return ctx, authz.ErrDenied
		}
		return models.WithUserAction(models.WithPrincipal(ctx, user.Principal)), nil
	}
	if s.discordAuthRepo == nil || strings.TrimSpace(externalID) == "" {
		return ctx, authz.ErrDenied
	}
	mapped, err := s.discordAuthRepo.ResolveApplicationUser(ctx, projectID, externalID)
	if err != nil {
		return ctx, err
	}
	if mapped != principal.UserID {
		return ctx, authz.ErrDenied
	}
	return s.discordPrincipal(ctx, projectID, externalID, mapped)
}

func (s *DiscordService) discordPrincipal(ctx context.Context, projectID, externalID, userID string) (context.Context, error) {
	if original, ok := models.DiscordIngressIdentityFromContext(ctx); ok && (original.UserID != userID || original.ExternalUserID != externalID) {
		return ctx, authz.ErrDenied
	}
	user, err := s.workerSvc.runOrganizations.UserByID(ctx, userID)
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
	return models.WithDiscordIngressIdentity(ctx, models.DiscordIngressIdentity{ProjectID: projectID, ExternalUserID: externalID, UserID: userID}), nil
}
