package service

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/util"
	"github.com/rivo/uniseg"
	"golang.org/x/net/idna"
	"golang.org/x/text/unicode/norm"
)

const (
	XSettingConsumerKey         = "x_consumer_key"
	XSettingConsumerSecret      = "x_consumer_secret"
	XSettingAccessToken         = "x_access_token"
	XSettingAccessTokenSecret   = "x_access_token_secret"
	XSettingPollIntervalSeconds = "x_poll_interval_seconds"
	XSettingSendResponses       = "x_send_responses"
	XSettingSinceID             = "x_mentions_since_id"
	XSettingPaginationState     = "x_mentions_pagination_state"
	XSettingAccountID           = "x_account_id"
	XSettingConfigurationID     = "x_configuration_id"
	xProcessTimeout             = 5 * time.Minute
	xReceiptLease               = 10 * time.Minute

	xMaxWeightedPostLength  = 280
	xTransformedURLLength   = 23
	xMaxURLLength           = 4096
	xMaxTCOURLSlugLength    = 40
	xDefaultCharacterWeight = 2
)

var errXReceiptActive = errors.New("X mention receipt is actively leased")

type XConnectionStatus struct {
	Streaming, Polling bool
	Configured         bool
	Connected          bool
	Running            bool
	Username           string
	LastError          string
}
type XAPI interface {
	Me(context.Context) (XUser, error)

	Post(context.Context, string, string) (string, error)
}

const XSettingRunAsUserID = "x_run_as_user_id"

type XService struct {
	managed *channel.Event
	localServiceGate
	workerSvc                *WorkerService
	mu                       sync.RWMutex
	api                      XAPI
	credentials              XCredentials
	settingsRepo             persistence.SettingsStore
	projectRepo              persistence.ProjectStore
	llmConfigRepo            persistence.LLMConfigStore
	taskRepo                 persistence.TaskStore
	execRepo                 persistence.ExecutionStore
	scheduleRepo             persistence.ScheduleStore
	threadInputRepo          persistence.ThreadInputStore
	authRepo                 persistence.XAuthStore
	userProjectRepo          persistence.XUserProjectStore
	taskContextRepo          persistence.XTaskContextStore
	receiptRepo              persistence.XInboundReceiptStore
	taskSvc                  *TaskService
	agentRepo                persistence.AgentStore
	chatBroadcaster          *events.ChatBroadcaster
	executionStreamHub       *events.ExecutionStreamHub
	channelChatRunner        ChannelChatRunner
	channelTaskRunner        ChannelTaskRunner
	queuedTurnPromoter       func(string)
	queuedTaskThreadPromoter func(string)
	channelMessageRouter     *ChannelMessageRouter
	ctx                      context.Context
	cancel                   context.CancelFunc

	running         bool
	me              XUser
	configurationID string
	connected       bool
	lastError       string

	now func() time.Time
}

func NewXService(credentials XCredentials, settings persistence.SettingsStore, projects persistence.ProjectStore, configs persistence.LLMConfigStore, tasks persistence.TaskStore, execs persistence.ExecutionStore, schedules persistence.ScheduleStore, taskSvc *TaskService) *XService {
	ctx, cancel := context.WithCancel(context.Background())
	return &XService{api: NewXAPIClient(credentials), credentials: credentials, settingsRepo: settings, projectRepo: projects, llmConfigRepo: configs, taskRepo: tasks, execRepo: execs, scheduleRepo: schedules, taskSvc: taskSvc, ctx: ctx, cancel: cancel, now: time.Now}
}
func (s *XService) SetCredentialAuthorization(worker *WorkerService) { s.workerSvc = worker }

func (s *XService) startupPrincipal(ctx context.Context) (context.Context, error) {
	if s.workerSvc == nil || s.workerSvc.runOrganizations == nil {
		return ctx, nil
	}
	if s.settingsRepo == nil {
		return ctx, fmt.Errorf("X settings repository not configured")
	}
	userID, err := s.settingsRepo.Get(ctx, XSettingRunAsUserID)
	if err != nil {
		return ctx, err
	}
	if strings.TrimSpace(userID) == "" && s.workerSvc.runAuthOff {
		userID = models.BootstrapUserID
	}
	// Always replace the incoming identity: startup belongs to the saved installer.
	return channelCredentialPrincipalContext(models.WithPrincipal(ctx, models.Principal{UserID: userID}), s.workerSvc)
}

func (s *XService) SetRepositories(auth persistence.XAuthStore, selections persistence.XUserProjectStore, contexts persistence.XTaskContextStore, receipts persistence.XInboundReceiptStore, inputs persistence.ThreadInputStore) {
	s.authRepo = auth
	s.userProjectRepo = selections
	s.taskContextRepo = contexts
	s.receiptRepo = receipts
	s.threadInputRepo = inputs
}
func (s *XService) SetRuntime(agent persistence.AgentStore, broadcaster *events.ChatBroadcaster, hub *events.ExecutionStreamHub, chatRunner ChannelChatRunner, taskRunner ChannelTaskRunner, chatPromoter, taskPromoter func(string), router *ChannelMessageRouter) {
	s.agentRepo = agent
	s.chatBroadcaster = broadcaster
	s.executionStreamHub = hub
	s.channelChatRunner = chatRunner
	s.channelTaskRunner = taskRunner
	s.queuedTurnPromoter = chatPromoter
	s.queuedTaskThreadPromoter = taskPromoter
	s.channelMessageRouter = router
}

// SetAPI replaces the provider transport before the service starts. It is used
// by settings reconfiguration so verification and the running service share one
// credential-bound client.
func (s *XService) SetAPI(api XAPI) { s.api = api }

// SetConfigurationID binds this service instance to one persisted configuration
// generation before it is made authoritative for outbound delivery.
func (s *XService) SetConfigurationID(id string) { s.configurationID = strings.TrimSpace(id) }

// PrepareConnection tests the legacy outbound identity only.
func (s *XService) PrepareConnection(ctx context.Context) (XUser, string, error) {
	ctx, err := channelCredentialPrincipalContext(ctx, s.workerSvc)
	if err != nil {
		return XUser{}, "", err
	}
	return s.prepareConnection(ctx)
}

func (s *XService) prepareConnection(ctx context.Context) (XUser, string, error) {
	if !s.credentials.Ready() {
		return XUser{}, "", fmt.Errorf("X OAuth 1.0a credentials are incomplete")
	}
	me, err := s.api.Me(ctx)
	if err != nil {
		return XUser{}, "", err
	}
	return me, "", nil
}

func (s *XService) Start() error {
	if s.settingsRepo != nil {
		generation, err := s.settingsRepo.Get(context.Background(), XSettingConfigurationID)
		if err != nil {
			return err
		}
		if strings.HasPrefix(generation, "managed:") {
			return nil
		}
	}
	if !s.startAllowed() {
		return nil
	}
	s.mu.Lock()
	if s.ctx.Err() != nil {
		s.ctx, s.cancel = context.WithCancel(context.Background())
	}
	s.mu.Unlock()
	ctx, err := s.startupPrincipal(s.ctx)
	if err != nil {
		return err
	}
	me, _, err := s.prepareConnection(ctx)
	if err != nil {
		s.mu.Lock()
		s.lastError = err.Error()
		s.mu.Unlock()
		return err
	}
	if s.settingsRepo != nil {
		values, err := s.settingsRepo.GetMany(ctx, []string{XSettingAccountID, XSettingConfigurationID})
		if err != nil {
			return fmt.Errorf("load X configuration identity: %w", err)
		}
		accountID := values[XSettingAccountID]
		configurationID := strings.TrimSpace(values[XSettingConfigurationID])
		updates := map[string]string{}
		if strings.TrimSpace(accountID) == "" {
			updates[XSettingAccountID] = me.ID
		} else if accountID != me.ID {
			return fmt.Errorf("configured X account does not match persisted mention cursor")
		}
		if configurationID == "" {
			configurationID = persistence.NewID()
			updates[XSettingConfigurationID] = configurationID
		}
		if err := s.settingsRepo.SetMany(ctx, updates); err != nil {
			return fmt.Errorf("save X configuration identity: %w", err)
		}
		s.SetConfigurationID(configurationID)
	}
	return s.StartVerified(me)
}

// StartVerified enables the legacy sender. Only managed grants can stream.
func (s *XService) StartVerified(me XUser) error {
	if !s.startAllowed() {
		return nil
	}
	if _, err := s.startupPrincipal(s.ctx); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.startAllowed() {
		return nil
	}
	if s.running {
		return nil
	}
	if !s.credentials.Ready() {
		return fmt.Errorf("X OAuth 1.0a credentials are incomplete")
	}
	if strings.TrimSpace(me.ID) == "" {
		return fmt.Errorf("X authenticated user is required")
	}
	s.me = me
	s.connected = true
	s.lastError = ""
	s.running = true
	return nil
}
func (s *XService) Stop() {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	s.cancel()
	s.running = false
	s.connected = false
	s.mu.Unlock()
}
func (s *XService) Status() XConnectionStatus {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return XConnectionStatus{Configured: s.credentials.Ready(), Connected: s.connected, Running: s.running, Username: s.me.Username, LastError: s.lastError}
}
func (s *XService) TestConnection(ctx context.Context) (XUser, error) {
	me, _, err := s.PrepareConnection(ctx)
	return me, err
}
func (s *XService) configurationGuards() map[string]string {
	return map[string]string{
		XSettingAccountID:       s.me.ID,
		XSettingConfigurationID: s.configurationID,
	}
}

func (s *XService) requireConfigurationInTx(ctx context.Context, tx persistence.Tx) error {
	matches, err := s.settingsRepo.MatchesInTx(ctx, tx, s.configurationGuards())
	if err != nil {
		return fmt.Errorf("verify X configuration during durable handoff: %w", err)
	}
	if !matches {
		return fmt.Errorf("X configuration changed during durable handoff")
	}
	return nil
}

func xTweetIDLess(a, b string) bool {
	a = strings.TrimLeft(a, "0")
	b = strings.TrimLeft(b, "0")
	if len(a) != len(b) {
		return len(a) < len(b)
	}
	return a < b
}

func stripXSelfMentions(text, username string) string {
	username = strings.TrimSpace(username)
	if username == "" {
		return text
	}
	for i := 0; i < len(username); i++ {
		if !isXHandleCharacter(username[i]) {
			return text
		}
	}

	var stripped strings.Builder
	last := 0
	search := 0
	removed := false
	for search < len(text) {
		relative := strings.IndexByte(text[search:], '@')
		if relative < 0 {
			break
		}
		start := search + relative
		end := start + 1 + len(username)
		if (start > 0 && isXHandleCharacter(text[start-1])) || end > len(text) {
			search = start + 1
			continue
		}
		if !strings.EqualFold(text[start+1:end], username) ||
			(end < len(text) && isXHandleCharacter(text[end])) {
			search = start + 1
			continue
		}
		if !removed {
			stripped.Grow(len(text))
			removed = true
		}
		stripped.WriteString(text[last:start])
		last = end
		search = end
	}
	if !removed {
		return text
	}
	stripped.WriteString(text[last:])
	return stripped.String()
}

func isXHandleCharacter(b byte) bool {
	return b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= '0' && b <= '9' || b == '_'
}

func (s *XService) processMention(ctx context.Context, tweet XTweet, user XUser) (bool, error) {
	if s.workerSvc != nil && s.workerSvc.runOrganizations != nil && (user.ID == "" || user.ID != tweet.AuthorID) {
		return false, persistence.ErrProjectDenied
	}
	projectID, err := s.projectForUser(ctx, user.ID)
	if err != nil {
		return false, err
	}
	if projectID == "" {
		applog.Infof("[x] ignored unauthorized user id=%s", user.ID)
		return true, nil
	}
	if s.workerSvc != nil && s.workerSvc.runOrganizations != nil {
		if user.ID == "" || user.ID != tweet.AuthorID {
			return false, persistence.ErrProjectDenied
		}
		installer, ok := models.PrincipalFromContext(ctx)
		if !ok {
			return false, persistence.ErrProjectDenied
		}
		mappedID, err := s.authRepo.ResolveApplicationUser(ctx, projectID, tweet.AuthorID)
		if err != nil {
			if !s.workerSvc.runAuthOff {
				return false, err
			}
			// Local auth-off retains the historical owner-backed allowlist behavior.
			mappedID = models.BootstrapUserID
		}
		sender, err := s.workerSvc.runOrganizations.UserByID(ctx, mappedID)
		if err != nil {
			return false, err
		}
		if sender == nil || sender.Disabled {
			return false, persistence.ErrProjectDenied
		}
		ctx = models.WithUserAction(models.WithPrincipal(ctx, sender.Principal))
		if err := (&authz.Authorizer{Store: s.workerSvc.runAccess}).Require(ctx, projectID, authz.Edit); err != nil {
			return false, err
		}
		if !s.workerSvc.runAuthOff || mappedID != models.BootstrapUserID {
			ctx = models.WithXIngressIdentity(ctx, models.XIngressIdentity{InstallerUserID: installer.UserID, ExternalUserID: tweet.AuthorID, ProjectID: projectID, UserID: mappedID})
		}
	}
	if !s.messageRouter().LegacyAllowed(ctx, projectID, "x") {
		return false, persistence.ErrProjectDenied
	}
	claim, err := s.receiptRepo.Claim(ctx, tweet.ID, projectID, s.now(), xReceiptLease)
	if err != nil {
		return false, err
	}
	switch claim.Result {
	case persistence.XReceiptCompleted:
		return true, nil
	case persistence.XReceiptActive:
		return false, errXReceiptActive
	case persistence.XReceiptClaimed:
	default:
		return false, fmt.Errorf("unexpected X receipt claim state %q", claim.Result)
	}
	text := strings.TrimSpace(stripXSelfMentions(tweet.mentionText(), s.me.Username))
	if text == "" {
		_, err := s.receiptRepo.CompleteWithHandoff(ctx, tweet.ID, claim.Token, nil, func(tx persistence.Tx) error {
			return s.requireConfigurationInTx(ctx, tx)
		})
		if err != nil {
			_ = s.receiptRepo.Release(context.Background(), tweet.ID, claim.Token)
		}
		return err == nil, err
	}
	handed, _, ingestErr := s.ingestMention(ctx, projectID, tweet, user, text, claim.Token)
	if ingestErr != nil {
		_ = s.receiptRepo.Release(context.Background(), tweet.ID, claim.Token)
		return false, ingestErr
	}
	if !handed {
		_ = s.receiptRepo.Release(context.Background(), tweet.ID, claim.Token)
		return false, nil
	}
	return true, nil
}
func (s *XService) projectForUser(ctx context.Context, userID string) (string, error) {
	if s.userProjectRepo != nil {
		if id, err := s.userProjectRepo.GetUserProject(ctx, userID); err != nil {
			return "", err
		} else if id != "" {
			ok, err := s.authRepo.IsAuthorized(ctx, id, userID)
			if err != nil {
				return "", err
			}
			if ok {
				return id, nil
			}
		}
	}
	return s.authRepo.FirstAuthorizedProject(ctx, userID)
}
func (s *XService) ingestMention(ctx context.Context, projectID string, tweet XTweet, user XUser, text, receiptToken string) (bool, string, error) {
	ctx, cancel := context.WithTimeout(ctx, xProcessTimeout)
	defer cancel()
	handed := false
	taskID := ""
	var handoffErr error
	conversationID := tweet.ConversationID
	if conversationID == "" {
		conversationID = tweet.ID
	}
	var connection string
	if s.managed != nil {
		connection = s.managed.Origin.ConnectionID
	}
	completeWithHandoff := func(ctx context.Context, taskID *string, resource *string, persist func(persistence.Tx) error) (bool, error) {
		if s.managed != nil {
			e := *s.managed
			e.WorkKind = "task"
			if taskID == nil {
				e.WorkKind = "input"
			}
			accepted, err := s.channelMessageRouter.connections.Accept(ctx, e, func(tx persistence.Tx) (string, error) { err := persist(tx); return *resource, err })
			handoffErr = err
			if !accepted && err == nil {
				handed = true
			}
			return !accepted && err == nil, err
		}
		alreadyHandedOff, err := s.receiptRepo.CompleteWithHandoff(ctx, tweet.ID, receiptToken, taskID, func(tx persistence.Tx) error {
			if err := s.requireConfigurationInTx(ctx, tx); err != nil {
				return err
			}
			if persist != nil {
				return persist(tx)
			}
			return nil
		})
		// A busy first turn can retry the handoff as a queued input.
		handoffErr = err
		return alreadyHandedOff, err
	}
	ctx = models.WithChannelSenderName(ctx, models.TaskOriginX, user.Username)
	runChannelChatIngress(ctx, channelChatIngressOptions{
		Router:        s.channelMessageRouter,
		PromoteQueued: s.queuedTurnPromoter,
		Platform:      "x", ProjectID: projectID, Message: text, Source: models.TaskOriginX, Surface: chatcontrol.SurfaceX, Start: s.now(),
		TaskRepo: s.taskRepo, ExecRepo: s.execRepo, ThreadInputRepo: s.threadInputRepo, LLMConfigRepo: s.llmConfigRepo,
		ScheduleRepo: s.scheduleRepo, AgentRepo: s.agentRepo,
		ProjectRepo: s.projectRepo, TaskSvc: s.taskSvc, ChatBroadcaster: s.chatBroadcaster,
		FindActiveExecution: s.execRepo.FindLatestActiveChatExecution,
		NewQueuedInput: func() *models.ThreadInput {
			return &models.ThreadInput{ConnectionID: connection, XAccountID: s.me.ID, XConversationID: conversationID, XReplyToTweetID: tweet.ID, XUserID: user.ID, XUsername: user.Username}
		}, CreateQueuedInput: func(ctx context.Context, input *models.ThreadInput) (bool, error) {
			if s.threadInputRepo == nil {
				return false, fmt.Errorf("thread input repository is not configured")
			}
			taskID = ""
			return completeWithHandoff(ctx, nil, &input.ID, func(tx persistence.Tx) error {
				return s.threadInputRepo.CreateQueuedInTx(ctx, tx, input)
			})
		},
		OnDurableHandoff: func() { handed = true },
		FirstTurn: channelChatIngressFirstTurnOptions{
			Task: &models.Task{Title: fmt.Sprintf("X @%s: %s", user.Username, util.Truncate(text, 48)), CreatedVia: models.TaskOriginX},
			RuntimeToolsForTask: func(string) *llmcontracts.RuntimeTools {
				return s.runtimeTools(taskID, projectID, s.me.ID, user.ID, conversationID, tweet.ID, user.Username)
			},
			ReplyContext: ChannelReplyContext{ConnectionID: connection, Source: models.TaskOriginX, XAccountID: s.me.ID, XConversationID: conversationID, XReplyToTweetID: tweet.ID, XUserID: user.ID, XUsername: user.Username}, ChannelChatRunner: s.channelChatRunner,
			CompleteExecution: channelCompletionFunc("x", s.execRepo, s.taskRepo, s.executionStreamHub, s.queuedTurnPromoter),
			CreateDurableFirstTurn: func(ctx context.Context, task *models.Task, execution *models.Execution, _ []models.ChatAttachment) (bool, error) {
				if s.taskContextRepo == nil {
					return false, fmt.Errorf("X task context repository is not configured")
				}
				return completeWithHandoff(ctx, &task.ID, &task.ID, func(tx persistence.Tx) error {
					if err := s.taskRepo.CreateInTx(ctx, tx, task); err != nil {
						return err
					}
					taskID = task.ID
					if err := s.taskContextRepo.UpsertInTx(ctx, tx, &models.XTaskContext{ConnectionID: connection, TaskID: task.ID, ProjectID: projectID, AccountID: s.me.ID, ConversationID: conversationID, ReplyToTweetID: tweet.ID, XUserID: user.ID, Username: user.Username}); err != nil {
						return err
					}
					execution.TaskID = task.ID
					if err := s.execRepo.CreateInTx(ctx, tx, execution); err != nil {
						return err
					}
					if s.managed != nil {
						return s.channelMessageRouter.connections.Remember(ctx, tx, "execution", execution.ID, s.managed.Origin)
					}
					return nil
				})
			},
			ListChatHistory: func(ctx context.Context, pid string) ([]models.Execution, error) {
				return s.execRepo.ListChatHistory(ctx, pid, 50)
			},
			FilterChatHistory: filterXChatHistory,
		},
	})
	if handoffErr != nil {
		return handed, taskID, handoffErr
	}
	return handed, taskID, nil
}
func filterXChatHistory(execs []models.Execution, current string) []models.Execution {
	out := make([]models.Execution, 0, len(execs))
	for _, e := range execs {
		if e.ID != current && e.Status != models.ExecRunning {
			out = append(out, e)
		}
	}
	return out
}

func mergeSelectedChannelRuntimeActionHandlers(dst, src map[string]chatcontrol.RuntimeActionHandler, names ...string) {
	for _, name := range names {
		if handler := src[name]; handler != nil {
			dst[name] = handler
		}
	}
}

// validateRuntimeTaskContext ensures an X-created task has a usable reply
// destination and still belongs to the authenticated account. Queued task
// thread runtimes may be reconstructed while X is disconnected, so an empty
// current account is allowed and the durable context remains authoritative.
func (s *XService) validateRuntimeTaskContext(projectID, accountID, userID, conversationID, replyToTweetID string) error {
	missing := make([]string, 0, 5)
	fields := []struct {
		name  string
		value string
	}{
		{name: "project_id", value: projectID},
		{name: "account_id", value: accountID},
		{name: "x_user_id", value: userID},
		{name: "conversation_id", value: conversationID},
		{name: "reply_to_tweet_id", value: replyToTweetID},
	}
	for _, field := range fields {
		if strings.TrimSpace(field.value) == "" {
			missing = append(missing, field.name)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("X task reply context is incomplete: missing %s", strings.Join(missing, ", "))
	}

	s.mu.RLock()
	currentAccountID := strings.TrimSpace(s.me.ID)
	s.mu.RUnlock()
	if currentAccountID != "" && strings.TrimSpace(accountID) != currentAccountID {
		return fmt.Errorf("X task reply context account does not match the authenticated X account")
	}
	return nil
}

// RuntimeTools builds the X-identity-sensitive runtime overrides. The Handler
// composes these ahead of its complete generic runtime so unrelated actions keep
// their full application dependencies.
func (s *XService) RuntimeTools(callerTaskID, projectID, accountID, userID, conversationID, replyToTweetID, username string) *llmcontracts.RuntimeTools {
	return s.runtimeTools(callerTaskID, projectID, accountID, userID, conversationID, replyToTweetID, username)
}

func (s *XService) runtimeTools(callerTaskID, projectID, accountID, userID, conversationID, replyToTweetID, username string) *llmcontracts.RuntimeTools {
	var connection string
	if s.managed != nil {
		connection = s.managed.Origin.ConnectionID
	}
	handlers := map[string]chatcontrol.RuntimeActionHandler{}
	taskHandlers := buildChannelTaskActionHandlers(channelTaskActionHandlerOptions{
		ProjectID: projectID,
		TaskSvc:   s.taskSvc, TaskRepo: s.taskRepo, ExecRepo: s.execRepo,
		ThreadInputRepo: s.threadInputRepo, ExecutionStreamHub: s.executionStreamHub,
		LLMConfigRepo: s.llmConfigRepo, SwarmSvc: swarmFromTaskService(s.taskSvc),
		PersistTaskCreation: func(ctx context.Context, tx persistence.Tx, task *models.Task) error {
			if s.taskRepo == nil {
				return fmt.Errorf("X task repository is not configured")
			}
			if s.taskContextRepo == nil {
				return fmt.Errorf("X task context repository is not configured")
			}
			if err := s.validateRuntimeTaskContext(projectID, accountID, userID, conversationID, replyToTweetID); err != nil {
				return err
			}
			if s.managed != nil {
				if err := s.channelMessageRouter.connections.Remember(ctx, tx, "task", task.ID, s.managed.Origin); err != nil {
					return err
				}
			}
			if err := s.taskRepo.UpdateXOriginInTx(ctx, tx, task.ID); err != nil {
				return err
			}
			if err := s.taskContextRepo.UpsertInTx(ctx, tx, &models.XTaskContext{ConnectionID: connection, TaskID: task.ID, ProjectID: projectID, AccountID: accountID, ConversationID: conversationID, ReplyToTweetID: replyToTweetID, XUserID: userID, Username: username}); err != nil {
				return err
			}
			task.CreatedVia = models.TaskOriginX
			return nil
		},
		OnSwarmCreated: func(ctx context.Context, task *models.Task) error {
			if s.taskRepo == nil {
				return fmt.Errorf("X task repository is not configured")
			}
			if s.taskContextRepo == nil {
				return fmt.Errorf("X task context repository is not configured")
			}
			if err := s.taskRepo.UpdateXOrigin(ctx, task.ID); err != nil {
				return err
			}
			return s.taskContextRepo.Upsert(ctx, &models.XTaskContext{ConnectionID: connection, TaskID: task.ID, ProjectID: projectID, AccountID: accountID, ConversationID: conversationID, ReplyToTweetID: replyToTweetID, XUserID: userID, Username: username})
		},
	})
	mergeSelectedChannelRuntimeActionHandlers(handlers, taskHandlers, "create_task", "create_swarm_task")
	threadHandlers := buildChannelThreadActionHandlers(channelThreadActionHandlerOptions{
		Platform: "x", ProjectID: projectID, Surface: chatcontrol.SurfaceX, Source: models.TaskOriginX, ActorID: userID,
		TaskRepo: s.taskRepo, ExecRepo: s.execRepo, ThreadInputRepo: s.threadInputRepo, LLMConfigRepo: s.llmConfigRepo,
		ChannelTaskRunner: s.channelTaskRunner,
		RuntimeToolsForTask: func(taskID string) *llmcontracts.RuntimeTools {
			return s.runtimeTools(taskID, projectID, accountID, userID, conversationID, replyToTweetID, username)
		},
		QueuedTaskThreadPromoter: s.queuedTaskThreadPromoter,
		OnTaskInputQueued:        s.taskSvc.notifyTaskInputQueued,
		CompleteExecution:        channelCompletionFunc("x", s.execRepo, s.taskRepo, s.executionStreamHub, s.queuedTurnPromoter),
		ChannelMessageRouter:     s.channelMessageRouter.ForWork(callerTaskID).withXAccount(accountID),
		ReplyContext:             ChannelReplyContext{ConnectionID: connection, Source: models.TaskOriginX, XAccountID: accountID, XConversationID: conversationID, XReplyToTweetID: replyToTweetID, XUserID: userID, XUsername: username},
		NewQueuedInput: func(_ *models.Task, _, _ string) *models.ThreadInput {
			return &models.ThreadInput{ConnectionID: connection, XAccountID: accountID, XConversationID: conversationID, XReplyToTweetID: replyToTweetID, XUserID: userID, XUsername: username}
		},
		FilterHistory: filterXChatHistory,
	})
	mergeSelectedChannelRuntimeActionHandlers(handlers, threadHandlers, "send_to_task")
	projectHandlers := buildChannelProjectActionHandlers(channelProjectActionHandlerOptions{
		ProjectID: projectID, ProjectRepo: s.projectRepo,
		SwitchProject: func(ctx context.Context, project *models.Project) error {
			if project == nil || s.authRepo == nil || s.userProjectRepo == nil {
				return fmt.Errorf("X project switching is unavailable")
			}
			allowed, err := s.authRepo.IsAuthorized(ctx, project.ID, userID)
			if err != nil {
				return err
			}
			if !allowed {
				return fmt.Errorf("X user is not authorized for project %s", project.Name)
			}
			return s.userProjectRepo.SetUserProject(ctx, userID, project.ID)
		},
	})
	if s.managed == nil {
		mergeSelectedChannelRuntimeActionHandlers(handlers, projectHandlers, "switch_project")
	} else {
		delete(handlers, "create_swarm_task")
	}
	mergeChannelRuntimeActionHandlers(handlers, buildChannelContextModeActionHandlers(channelContextModeActionHandlerOptions{ChannelDisplayName: "X", ProjectID: projectID, ProjectRepo: s.projectRepo}))

	defs := make([]llmcontracts.RuntimeToolDefinition, 0, len(handlers))
	for _, def := range actionToolDefinitions(chatcontrol.SurfaceX, true) {
		if _, ok := handlers[def.Name]; ok {
			defs = append(defs, def)
		}
	}
	return &llmcontracts.RuntimeTools{Definitions: defs, Executor: func(ctx context.Context, name string, input json.RawMessage) (string, bool, bool, error) {
		handler, ok := handlers[name]
		if !ok {
			return "", false, false, nil
		}
		if s.workerSvc != nil && s.workerSvc.runOrganizations != nil && !s.workerSvc.runAuthOff {
			if err := requireRuntimeToolRole(ctx, s.workerSvc.runAccess, s.workerSvc.runOrganizations, projectID, name, input); err != nil {
				return "", true, true, err
			}
		}
		out, err := handler(ctx, input)
		return out, true, err != nil, err
	}}
}

func (s *XService) SendOutboundMessage(ctx context.Context, targetID, threadID, text string) SendMessageResult {
	if s.channelMessageRouter != nil && s.channelMessageRouter.connections != nil {
		if !s.channelMessageRouter.permitsSingletonSend(ctx, "x") || !xValidPost(text) || s.settingsRepo == nil {
			return beforeSendError("X legacy post blocked")
		}
		generation, err := s.settingsRepo.Get(ctx, XSettingConfigurationID)
		if err != nil || strings.HasPrefix(generation, "managed:") {
			return beforeSendError("X legacy sender retired")
		}
	}
	if !s.messageRouter().permitsSingletonSend(ctx, "x") {
		return beforeSendError("channel authorization required")
	}
	if threadID != "" {
		return beforeSendError("X outbound targets do not support thread IDs")
	}
	if targetID != "me" {
		return beforeSendError("X outbound targets only support the authenticated account target x:me")
	}
	if problem := outboundContentError("x", "account", text); problem != "" {
		return beforeSendError(problem)
	}
	id, err := s.api.Post(ctx, text, "")
	if err != nil {
		return SendMessageResult{Error: strings.TrimSpace(err.Error())}
	}
	return SendMessageResult{OK: true, Platform: "x", Target: "x:" + targetID, MessageID: id}
}
func (s *XService) SendReplyForAccount(ctx context.Context, accountID, replyTo, output, errMsg string) bool {
	s.mu.RLock()
	matches := strings.TrimSpace(accountID) != "" && accountID == s.me.ID
	s.mu.RUnlock()
	if !matches {
		return false
	}
	s.SendReply(ctx, replyTo, output, errMsg)
	return true
}

func (s *XService) SendReply(ctx context.Context, replyTo, output, errMsg string) {
	// The singleton has no verified parent, opt-in or review authority.
	if s.channelMessageRouter != nil && s.channelMessageRouter.connections != nil {
		return
	}
	if s.settingsRepo == nil {
		return
	}
	enabled, err := s.settingsRepo.Get(ctx, XSettingSendResponses)
	if err != nil || strings.EqualFold(strings.TrimSpace(enabled), "false") {
		return
	}
	text := strings.TrimSpace(output)
	if errMsg != "" {
		text = "Error: " + strings.TrimSpace(errMsg)
	}
	text = truncateXPost(text)
	if text == "" {
		return
	}
	if _, err := s.api.Post(ctx, text, replyTo); err != nil {
		applog.Infof("[x] failed to send reply: %v", err)
	}
}
func (s *XService) SendChatResponse(ctx context.Context, task models.Task, output, errMsg string) {
	if !s.messageRouter().LegacyAllowed(ctx, task.ProjectID, "x") {
		return
	}
	if s.taskContextRepo == nil {
		return
	}
	meta, err := s.taskContextRepo.GetByTaskID(ctx, task.ID)
	if err != nil || meta == nil {
		return
	}
	s.SendReplyForAccount(ctx, meta.AccountID, meta.ReplyToTweetID, output, errMsg)
}

type xTextRange struct {
	start int
	end   int
}

func xURLRanges(text string) []xTextRange {
	matches := xURLPattern.FindAllStringSubmatchIndex(text, -1)
	ranges := make([]xTextRange, 0, len(matches))
	for _, match := range matches {
		if len(match) < 4 {
			continue
		}
		start, end := match[2], match[3]
		if start < 0 || end <= start {
			continue
		}
		urlStart := start
		if end < len(text) && xURLDomainEndBlocked(text[end:]) {
			continue
		}
		end = xURLSuffixEnd(text, end)
		if !xURLWithinProviderLimit(text[urlStart:end]) {
			continue
		}

		candidate := text[urlStart:end]
		if xURLHasProtocol(candidate) {
			validatedEnd, ok := xValidatedURLSuffixEnd(candidate)
			if ok {
				ranges = append(ranges, xTextRange{start: urlStart, end: urlStart + validatedEnd})
			}
			continue
		}
		if !isXURLWithoutProtocolStart(text, urlStart) {
			continue
		}

		domain := xURLDomain(candidate)
		suffixes := xASCIIURLSuffixRanges(domain)
		for i, suffix := range suffixes {
			suffixEnd := suffix.end
			// twitter-text attaches a path or query to the final ASCII
			// domain match only when a slash path exists. Bare ports and
			// query-only suffixes remain ordinary weighted text.
			if i == len(suffixes)-1 && xURLHasBarePath(candidate, len(domain)) {
				suffixEnd = len(candidate)
			}
			ranges = append(ranges, xTextRange{start: urlStart + suffix.start, end: urlStart + suffixEnd})
		}
	}
	return ranges
}

func xValidatedURLSuffixEnd(candidate string) (int, bool) {
	if !xURLWithinProviderLimit(candidate) {
		return 0, false
	}

	lower := strings.ToLower(candidate)
	protocolLength := 0
	if strings.HasPrefix(lower, "http://") {
		protocolLength = len("http://")
	} else if strings.HasPrefix(lower, "https://") {
		protocolLength = len("https://")
	}
	if protocolLength == 0 {
		return len(candidate), true
	}
	if !strings.HasPrefix(lower[protocolLength:], "t.co/") {
		return len(candidate), true
	}

	slugStart := protocolLength + len("t.co/")
	slugEnd := slugStart
	for slugEnd < len(candidate) {
		c := candidate[slugEnd]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')) {
			break
		}
		slugEnd++
	}
	if slugEnd == slugStart {
		return len(candidate), true
	}
	if slugEnd-slugStart > xMaxTCOURLSlugLength {
		return 0, false
	}

	end := slugEnd
	if end < len(candidate) && candidate[end] == '?' {
		if query := xURLQueryPattern.FindStringIndex(candidate[end:]); query != nil && query[0] == 0 {
			end += query[1]
		}
	}
	return end, true
}

func xURLWithinProviderLimit(candidate string) bool {
	authorityStart := 0
	lower := strings.ToLower(candidate)
	if strings.HasPrefix(lower, "http://") {
		authorityStart = len("http://")
	} else if strings.HasPrefix(lower, "https://") {
		authorityStart = len("https://")
	}

	domainEnd := authorityStart
	for domainEnd < len(candidate) {
		r, size := utf8.DecodeRuneInString(candidate[domainEnd:])
		switch r {
		case ':', '/', '?', '#':
			goto domainComplete
		default:
			domainEnd += size
		}
	}

domainComplete:
	domain := candidate[authorityStart:domainEnd]
	encodedDomain, ok := xURLIDNAEncodedDomain(domain)
	if !ok {
		return false
	}

	// twitter-text validates each IDNA label and charges the URL-length delta
	// between the original UTF-16 domain and its Punycode form. A
	// protocol-less URL is checked as if it had the default https:// protocol.
	length := xUTF16Length(candidate) + xUTF16Length(encodedDomain) - xUTF16Length(domain)
	if authorityStart == 0 {
		length += xUTF16Length("https://")
	}
	return length <= xMaxURLLength
}

func xURLIDNAEncodedDomain(domain string) (string, bool) {
	if domain == "" {
		return "", false
	}
	// Match twitter-text's lightweight ACE-prefix guard. A domain beginning
	// with xn-- must contain an ASCII-domain match; raw Punycode conversion
	// alone must not accept a mixed Unicode label after that prefix.
	if strings.HasPrefix(domain, "xn--") && len(xASCIIURLSuffixRanges(domain)) == 0 {
		return "", false
	}

	encodedLabels := make([]string, 0, strings.Count(domain, ".")+1)
	for _, label := range strings.Split(domain, ".") {
		encoded, ok := xURLIDNAEncodedOuterLabel(label)
		if !ok {
			return "", false
		}
		encodedLabels = append(encodedLabels, encoded)
	}
	return strings.Join(encodedLabels, "."), true
}

func xURLIDNAEncodedOuterLabel(label string) (string, bool) {
	if label == "" {
		return "", false
	}

	// punycode.toASCII normalizes RFC 3490 separators inside one
	// ASCII-dot-delimited outer label, then converts each resulting segment.
	// Empty inner segments are preserved; the provider checks the complete
	// normalized outer label length rather than validating those segments as
	// standalone DNS labels. Keep this order so alternate separators cannot
	// evade the outer label length limit.
	segments := strings.Split(xNormalizeIDNASeparators(label), ".")
	encodedSegments := make([]string, 0, len(segments))
	for _, segment := range segments {
		encoded, ok := xURLIDNAEncodedSegment(segment)
		if !ok {
			return "", false
		}
		encodedSegments = append(encodedSegments, encoded)
	}
	encoded := strings.Join(encodedSegments, ".")
	return encoded, encoded != "" && xUTF16Length(encoded) <= 63
}

func xNormalizeIDNASeparators(domain string) string {
	return strings.Map(func(r rune) rune {
		switch r {
		case '\u3002', '\uff0e', '\uff61':
			return '.'
		default:
			return r
		}
	}, domain)
}

func xURLIDNAEncodedSegment(segment string) (string, bool) {
	// twitter-text's punycode.toASCII leaves an ASCII label, including an
	// inner xn---prefixed label, unchanged. Go's Punycode profile decodes a
	// lowercase xn-- prefix, so invoke it only for segments containing
	// non-ASCII text and neutralize that prefix for the conversion.
	if xURLLabelIsASCII(segment) {
		return segment, true
	}
	if strings.HasPrefix(segment, "xn--") {
		segment = "X" + segment[1:]
	}
	encoded, err := idna.Punycode.ToASCII(segment)
	return encoded, err == nil && encoded != ""
}

func xURLLabelIsASCII(label string) bool {
	for i := 0; i < len(label); i++ {
		if label[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

func xUTF16Length(text string) int {
	return len(utf16.Encode([]rune(text)))
}

func xURLHasProtocol(candidate string) bool {
	lower := strings.ToLower(candidate)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

func xURLDomain(candidate string) string {
	authorityStart := 0
	lower := strings.ToLower(candidate)
	if strings.HasPrefix(lower, "http://") {
		authorityStart = len("http://")
	} else if strings.HasPrefix(lower, "https://") {
		authorityStart = len("https://")
	}

	domainEnd := authorityStart
	for domainEnd < len(candidate) {
		r, size := utf8.DecodeRuneInString(candidate[domainEnd:])
		switch r {
		case ':', '/', '?', '#':
			return candidate[authorityStart:domainEnd]
		default:
			domainEnd += size
		}
	}
	return candidate[authorityStart:domainEnd]
}

func xASCIIURLSuffixRanges(domain string) []xTextRange {
	ranges := make([]xTextRange, 0)
	searchStart := 0
	for searchStart < len(domain) {
		bestStart, bestEnd := -1, -1
		for start := searchStart; start < len(domain); {
			first, size := utf8.DecodeRuneInString(domain[start:])
			if !isXASCIIURLDomainRune(first) {
				start += size
				continue
			}

			for end := start; end < len(domain); {
				r, size := utf8.DecodeRuneInString(domain[end:])
				end += size
				if r == '.' {
					if xValidASCIIURLSuffix(domain[start : end-size]) {
						bestStart, bestEnd = start, end-size
					}
				}
			}
			if xValidASCIIURLSuffix(domain[start:]) {
				bestStart, bestEnd = start, len(domain)
			}
			if bestEnd >= 0 {
				break
			}
			start += size
		}
		if bestEnd < 0 {
			break
		}
		ranges = append(ranges, xTextRange{start: bestStart, end: bestEnd})
		searchStart = bestEnd
	}
	return ranges
}

func xValidASCIIURLSuffix(candidate string) bool {
	labels := strings.Split(candidate, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels[:len(labels)-1] {
		if !isXASCIIURLDomainLabel(label) {
			return false
		}
	}
	return xValidBareURLDomain(candidate)
}

func xValidBareURLDomain(candidate string) bool {
	matches := xURLPattern.FindStringSubmatchIndex(candidate)
	return len(matches) >= 4 && matches[2] == 0 && matches[3] == len(candidate)
}

func isXASCIIURLDomainLabel(label string) bool {
	if label == "" {
		return false
	}
	for _, r := range label {
		if !isXASCIIURLDomainRune(r) {
			return false
		}
	}
	return true
}

func isXASCIIURLDomainRune(r rune) bool {
	switch {
	case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-':
		return true
	case r >= 0x00c0 && r <= 0x00d6, r >= 0x00d8 && r <= 0x00f6, r >= 0x00f8 && r <= 0x00ff:
		return true
	case r >= 0x0100 && r <= 0x024f:
		return true
	case r == 0x0253 || r == 0x0254 || r == 0x0256 || r == 0x0257 || r == 0x0259 || r == 0x025b || r == 0x0263 || r == 0x0268 || r == 0x026f || r == 0x0272 || r == 0x0289 || r == 0x028b || r == 0x02bb:
		return true
	case r >= 0x0300 && r <= 0x036f, r >= 0x1e00 && r <= 0x1eff:
		return true
	default:
		return false
	}
}

func isXURLWithoutProtocolStart(text string, start int) bool {
	if start == 0 {
		return true
	}
	previous, _ := utf8.DecodeLastRuneInString(text[:start])
	return !strings.ContainsRune("-_./", previous)
}

func xURLDomainEndBlocked(text string) bool {
	r, _ := utf8.DecodeRuneInString(text)
	switch {
	case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9':
		return true
	case r == '@' || r == '+' || r == '-':
		return true
	default:
		return false
	}
}

func xURLHasBarePath(candidate string, domainLength int) bool {
	if domainLength < 0 || domainLength >= len(candidate) {
		return false
	}
	remainder := candidate[domainLength:]
	if remainder[0] == '/' {
		return true
	}
	if remainder[0] != ':' {
		return false
	}
	portEnd := 1
	for portEnd < len(remainder) && remainder[portEnd] >= '0' && remainder[portEnd] <= '9' {
		portEnd++
	}
	return portEnd < len(remainder) && remainder[portEnd] == '/'
}

func xURLSuffixEnd(text string, baseEnd int) int {
	end := baseEnd
	if end < len(text) && text[end] == ':' {
		offset := end + 1
		for offset < len(text) && text[offset] >= '0' && text[offset] <= '9' {
			offset++
		}
		if offset > end+1 {
			end = offset
		}
	}
	if end < len(text) && text[end] == '/' {
		end++
		if path := xURLPathPattern.FindStringIndex(text[end:]); path != nil {
			end += path[1]
		}
	}
	if end < len(text) && text[end] == '?' {
		if query := xURLQueryPattern.FindStringIndex(text[end:]); query != nil {
			end += query[1]
		}
	}
	return end
}

// xWeightedPostLength follows the current twitter-text v3 configuration:
// https://github.com/twitter/twitter-text/blob/30e2430d90cff3b46393ea54caf511441983c260/config/v3.json
func xWeightedPostLength(text string) int {
	text = norm.NFC.String(text)
	return xWeightedNormalizedPostLength(text, xURLRanges(text))
}

// xWeightedNormalizedPostLength counts already-normalized text with reusable URL ranges.
func xWeightedNormalizedPostLength(text string, urls []xTextRange) int {
	weighted := 0
	offset := 0
	for _, url := range urls {
		if url.start < offset {
			continue
		}
		weighted += xWeightedCharacters(text[offset:url.start])
		weighted += xTransformedURLLength
		offset = url.end
	}
	return weighted + xWeightedCharacters(text[offset:])
}

func xEmojiRanges(text string) []xTextRange {
	matches := xEmojiPattern.FindAllStringIndex(text, -1)
	ranges := make([]xTextRange, 0, len(matches))
	for _, match := range matches {
		if len(match) != 2 || match[1] <= match[0] {
			continue
		}
		// RE2 cannot express twitter-text's (?!VS15) lookahead. The generated
		// pattern keeps VS16 optional, so discard a match that ends immediately
		// before a text-presentation variation selector unless it already
		// contains VS16.
		if match[1] < len(text) {
			nextRune, _ := utf8.DecodeRuneInString(text[match[1]:])
			if nextRune == '\ufe0e' && !strings.ContainsRune(text[match[0]:match[1]], '\ufe0f') {
				continue
			}
		}
		ranges = append(ranges, xTextRange{start: match[0], end: match[1]})
	}
	return ranges
}

func xWeightedCharacters(text string) int {
	emojis := xEmojiRanges(text)
	weighted := 0
	offset := 0
	for _, emoji := range emojis {
		if emoji.start < offset {
			continue
		}
		weighted += xWeightedCharactersPlain(text[offset:emoji.start])
		weighted += xDefaultCharacterWeight
		offset = emoji.end
	}
	return weighted + xWeightedCharactersPlain(text[offset:])
}

func xWeightedCharactersPlain(text string) int {
	weighted := 0
	for offset := 0; offset < len(text); {
		r, size := utf8.DecodeRuneInString(text[offset:])
		weighted += xCharacterWeight(r)
		offset += size
	}
	return weighted
}

func xCharacterWeight(r rune) int {
	// These ranges are the one-unit ranges from twitter-text's v3 config;
	// characters outside them have the two-unit default weight.
	if r >= 0 && r <= 4351 ||
		r >= 8192 && r <= 8205 ||
		r >= 8208 && r <= 8223 ||
		r >= 8242 && r <= 8247 {
		return 1
	}
	return xDefaultCharacterWeight
}

func xTextEntityRanges(text string) []xTextRange {
	ranges := append(xURLRanges(text), xEmojiRanges(text)...)
	sort.Slice(ranges, func(i, j int) bool {
		return ranges[i].start < ranges[j].start
	})
	return ranges
}

// SendTaskCompletionNotification sends a completed active-task result to the
// X conversation that created it. Chat tasks use SendChatResponse through the
// interactive streaming path and must not be notified a second time here.
func (s *XService) SendTaskCompletionNotification(ctx context.Context, task models.Task, output, errMsg string) {
	if !s.messageRouter().LegacyAllowed(ctx, task.ProjectID, "x") {
		return
	}
	if task.CreatedVia != models.TaskOriginX && task.ID != "" && s.taskRepo != nil {
		loaded, err := s.taskRepo.GetByID(ctx, task.ID)
		if err == nil && loaded != nil {
			task = *loaded
		}
	}
	if task.CreatedVia != models.TaskOriginX || task.Category == models.CategoryChat {
		return
	}
	s.SendChatResponse(ctx, task, output, errMsg)
}

func truncateXPost(v string) string {
	return xPostPrefix(strings.TrimSpace(v), "…")
}

// Keep the exact reviewed text until dispatch. Prefer word boundaries but
// split a long word at a complete grapheme when necessary.
func splitXReply(text string) []string {
	var parts []string
	for rest := strings.TrimSpace(text); rest != ""; {
		part := xPostPrefix(rest, "")
		if part == "" {
			return nil
		}
		if len(part) < len(rest) {
			next, _ := utf8.DecodeRuneInString(rest[len(part):])
			if i := strings.LastIndexFunc(part, unicode.IsSpace); i > 0 && !unicode.IsSpace(next) {
				part = part[:i]
			}
		}
		parts = append(parts, strings.TrimSpace(part))
		rest = strings.TrimSpace(rest[len(part):])
	}
	return parts
}

func xPostPrefix(text, suffix string) string {
	suffixWeight := xWeightedCharacters(suffix)
	normalized := norm.NFC.String(text)
	urls := xURLRanges(normalized)
	if xWeightedNormalizedPostLength(normalized, urls) <= xMaxWeightedPostLength {
		return text
	}

	entities := append(append([]xTextRange(nil), urls...), xEmojiRanges(normalized)...)
	sort.Slice(entities, func(i, j int) bool { return entities[i].start < entities[j].start })
	entityIndex := 0
	originalEnd, normalizedEnd := 0, 0
	// Accumulate complete entity weights. A trailing gap
	// must still be analyzed as a prefix: an otherwise rejected URL (for
	// example one beyond the provider length limit) can have valid prefixes.
	committedEnd, weight := 0, 0
	urlIndex := 0
	graphemes := uniseg.NewGraphemes(text)
	for graphemes.Next() {
		_, candidateOriginalEnd := graphemes.Positions()
		// Extended grapheme boundaries keep NFC composition together. Normalize
		// only the new grapheme, never the growing prefix, to map original byte
		// boundaries to normalized offsets while retaining the original output.
		candidateNormalizedEnd := normalizedEnd + len(norm.NFC.String(graphemes.Str()))
		for entityIndex < len(entities) && entities[entityIndex].end <= normalizedEnd {
			entityIndex++
		}
		hasEntity := entityIndex < len(entities) && entities[entityIndex].start >= normalizedEnd && entities[entityIndex].start < candidateNormalizedEnd
		if hasEntity {
			entityEnd := entities[entityIndex].end
			for candidateNormalizedEnd < entityEnd && graphemes.Next() {
				_, candidateOriginalEnd = graphemes.Positions()
				candidateNormalizedEnd += len(norm.NFC.String(graphemes.Str()))
			}
			entityIndex++
		}
		previousURLIndex := urlIndex
		for urlIndex < len(urls) && urls[urlIndex].end <= candidateNormalizedEnd {
			urlIndex++
		}
		candidateWeight := 0
		if hasEntity {
			candidateWeight = weight
			offset := normalizedEnd
			for _, url := range urls[previousURLIndex:urlIndex] {
				candidateWeight += xWeightedCharacters(normalized[offset:url.start]) + xTransformedURLLength
				offset = url.end
			}
			candidateWeight += xWeightedCharacters(normalized[offset:candidateNormalizedEnd])
			if strings.ContainsRune(normalized[committedEnd:normalizedEnd], '.') {
				// A newly complete entity can change recognition of the
				// preceding partial domain. Recognize URLs in the candidate:
				// ranges rejected in the full input may be valid here.
				candidate := normalized[:candidateNormalizedEnd] + suffix
				candidateWeight = xWeightedNormalizedPostLength(candidate, xURLRanges(candidate)) - suffixWeight
			}
		} else if strings.ContainsRune(normalized[committedEnd:candidateNormalizedEnd], '.') {
			// URL recognition can depend on preceding labels and on the end
			// of the candidate. Preserve those rules for text outside the
			// complete entities, without normalizing a prefix again.
			candidate := normalized[:candidateNormalizedEnd] + suffix
			candidateWeight = xWeightedNormalizedPostLength(candidate, xURLRanges(candidate)) - suffixWeight
		} else {
			candidateWeight = weight + xWeightedCharacters(normalized[normalizedEnd:candidateNormalizedEnd])
		}
		if candidateWeight+suffixWeight > xMaxWeightedPostLength {
			break
		}
		originalEnd, normalizedEnd = candidateOriginalEnd, candidateNormalizedEnd
		weight = candidateWeight
		if hasEntity {
			committedEnd = normalizedEnd
		}
	}
	return text[:originalEnd] + suffix
}

func (s *XService) messageRouter() *ChannelMessageRouter {
	if s.workerSvc == nil || s.workerSvc.llmSvc == nil {
		return nil
	}
	return s.workerSvc.llmSvc.channelMessageRouter
}
