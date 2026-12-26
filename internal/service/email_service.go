package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	netmail "net/mail"
	"net/smtp"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/emersion/go-imap"
	imapclient "github.com/emersion/go-imap/client"
	_ "github.com/emersion/go-message/charset" // registers decoders for common non-UTF-8 charsets
	messagemail "github.com/emersion/go-message/mail"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	llmoutput "github.com/openvibely/openvibely/internal/llm/output"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
	"github.com/openvibely/openvibely/internal/util"
)

const (
	EmailSettingProvider                = "email_provider"
	EmailSettingAddress                 = "email_address"
	EmailSettingPassword                = "email_password"
	EmailSettingIMAPHost                = "email_imap_host"
	EmailSettingIMAPPort                = "email_imap_port"
	EmailSettingSMTPHost                = "email_smtp_host"
	EmailSettingSMTPPort                = "email_smtp_port"
	EmailSettingPollIntervalSeconds     = "email_poll_interval_seconds"
	EmailSettingSendResponses           = "email_send_responses"
	EmailSettingSkipAttachments         = "email_skip_attachments"
	EmailSettingMarkExistingSeenOnStart = "email_mark_existing_seen_on_start"

	EmailProviderCustom   = "custom"
	EmailProviderGmail    = "gmail"
	EmailProviderOutlook  = "outlook"
	EmailProviderYahoo    = "yahoo"
	EmailProviderFastmail = "fastmail"
	EmailProviderICloud   = "icloud"

	emailProcessTimeout   = 5 * time.Minute
	emailChatHistoryLimit = 50

	emailMaxFileSize    = 20 << 20 // 20 MB per attachment
	emailMaxAttachments = 10

	emailMaxHeaderLineLength   = 998
	emailPreferredHeaderLength = 78
	emailMaxReferenceIDs       = 32
	emailMaxReferencesLength   = 4096
	emailMaxMessageIDLength    = emailMaxHeaderLineLength - len("In-Reply-To: ") - len("\r\n")
)

type EmailProviderPreset struct {
	Key      string
	Label    string
	IMAPHost string
	IMAPPort int
	SMTPHost string
	SMTPPort int
	HelpText string
}

var emailProviderPresets = map[string]EmailProviderPreset{
	EmailProviderGmail: {
		Key: EmailProviderGmail, Label: "Gmail", IMAPHost: "imap.gmail.com", IMAPPort: 993, SMTPHost: "smtp.gmail.com", SMTPPort: 587,
		HelpText: "Use a Google app password; IMAP must be enabled in Gmail settings.",
	},
	EmailProviderOutlook: {
		Key: EmailProviderOutlook, Label: "Outlook / Microsoft 365", IMAPHost: "outlook.office365.com", IMAPPort: 993, SMTPHost: "smtp.office365.com", SMTPPort: 587,
		HelpText: "Use an app password or tenant-approved SMTP auth.",
	},
	EmailProviderYahoo: {
		Key: EmailProviderYahoo, Label: "Yahoo Mail", IMAPHost: "imap.mail.yahoo.com", IMAPPort: 993, SMTPHost: "smtp.mail.yahoo.com", SMTPPort: 587,
		HelpText: "Use an app password.",
	},
	EmailProviderFastmail: {
		Key: EmailProviderFastmail, Label: "Fastmail", IMAPHost: "imap.fastmail.com", IMAPPort: 993, SMTPHost: "smtp.fastmail.com", SMTPPort: 587,
		HelpText: "Use an app password/API password.",
	},
	EmailProviderICloud: {
		Key: EmailProviderICloud, Label: "iCloud Mail", IMAPHost: "imap.mail.me.com", IMAPPort: 993, SMTPHost: "smtp.mail.me.com", SMTPPort: 587,
		HelpText: "Use an app-specific password.",
	},
	EmailProviderCustom: {
		Key: EmailProviderCustom, Label: "Custom IMAP/SMTP", IMAPPort: 993, SMTPPort: 587,
		HelpText: "Enter your IMAP and SMTP host details.",
	},
}

func EmailProviderPresets() []EmailProviderPreset {
	return []EmailProviderPreset{
		emailProviderPresets[EmailProviderGmail],
		emailProviderPresets[EmailProviderOutlook],
		emailProviderPresets[EmailProviderYahoo],
		emailProviderPresets[EmailProviderFastmail],
		emailProviderPresets[EmailProviderICloud],
		emailProviderPresets[EmailProviderCustom],
	}
}

func NormalizeEmailProvider(provider string) string {
	key := strings.ToLower(strings.TrimSpace(provider))
	if _, ok := emailProviderPresets[key]; ok {
		return key
	}
	return EmailProviderCustom
}

func NormalizeEmailPasswordForProvider(provider, password string) string {
	password = strings.TrimSpace(password)
	if NormalizeEmailProvider(provider) == EmailProviderCustom {
		return password
	}
	return regexp.MustCompile(`\s+`).ReplaceAllString(password, "")
}

func ResolveEmailProviderSettings(provider, imapHost, imapPort, smtpHost, smtpPort string) (string, string, int, string, int, error) {
	key := NormalizeEmailProvider(provider)
	preset := emailProviderPresets[key]
	if key != EmailProviderCustom {
		return key, preset.IMAPHost, preset.IMAPPort, preset.SMTPHost, preset.SMTPPort, nil
	}
	imapHost = strings.TrimSpace(imapHost)
	smtpHost = strings.TrimSpace(smtpHost)
	if imapHost == "" || smtpHost == "" {
		return key, imapHost, 0, smtpHost, 0, fmt.Errorf("custom email provider requires IMAP and SMTP hosts")
	}
	imapPortInt, err := parseEmailPort(imapPort, preset.IMAPPort)
	if err != nil {
		return key, imapHost, 0, smtpHost, 0, fmt.Errorf("invalid IMAP port")
	}
	smtpPortInt, err := parseEmailPort(smtpPort, preset.SMTPPort)
	if err != nil {
		return key, imapHost, 0, smtpHost, 0, fmt.Errorf("invalid SMTP port")
	}
	return key, imapHost, imapPortInt, smtpHost, smtpPortInt, nil
}

func parseEmailPort(value string, fallback int) (int, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return fallback, nil
	}
	port, err := strconv.Atoi(value)
	if err != nil || port <= 0 || port > 65535 {
		return 0, fmt.Errorf("invalid port")
	}
	return port, nil
}

type EmailConnectionStatus struct {
	Configured bool
	Running    bool
	Address    string
	Provider   string
	IMAPHost   string
	IMAPPort   int
	SMTPHost   string
	SMTPPort   int
}

type emailIMAPClient interface {
	Login(username, password string) error
	Select(name string, readOnly bool) (*imap.MailboxStatus, error)
	UidSearch(criteria *imap.SearchCriteria) ([]uint32, error)
	UidFetch(uidset *imap.SeqSet, items []imap.FetchItem, ch chan *imap.Message) error
	UidStore(uidset *imap.SeqSet, item imap.StoreItem, flags interface{}, ch chan *imap.Message) error
	Logout() error
}

// emailIMAPTerminator is implemented by clients that can close their transport
// without waiting for another IMAP command to complete. It is intentionally
// separate from emailIMAPClient so test and alternate clients do not need to
// provide transport-specific shutdown behavior.
type emailIMAPTerminator interface {
	Terminate() error
}

type emailPollRun struct {
	mailbox    string
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	generation uint64

	stateMu     sync.Mutex
	stopped     bool
	stopOnce    sync.Once
	fenced      chan struct{}
	client      emailIMAPClient
	sideEffects sync.RWMutex
}

func (r *emailPollRun) setClient(client emailIMAPClient) {
	if client == nil {
		return
	}
	r.stateMu.Lock()
	stopped := r.stopped
	if !stopped {
		r.client = client
	}
	r.stateMu.Unlock()
	if stopped {
		terminateEmailIMAPClient(client)
	}
}

func (r *emailPollRun) clearClient(emailIMAPClient) {
	r.stateMu.Lock()
	r.client = nil
	r.stateMu.Unlock()
}

func (r *emailPollRun) isActive() bool {
	if r.ctx.Err() != nil {
		return false
	}
	r.stateMu.Lock()
	active := !r.stopped
	r.stateMu.Unlock()
	return active
}

func (r *emailPollRun) releaseSideEffects() {
	r.sideEffects.RUnlock()
}

func (r *emailPollRun) stop() {
	r.stopOnce.Do(func() {
		r.stateMu.Lock()
		if r.stopped {
			r.stateMu.Unlock()
			close(r.fenced)
			return
		}
		r.stopped = true
		client := r.client
		r.stateMu.Unlock()

		r.cancel()
		terminateEmailIMAPClient(client)

		// Wait for any handoff that already acquired the read lock. Work that is
		// still blocked in IMAP does not hold this lock and is fenced when it
		// returns, so Stop does not wait on an operation without cancellation.
		r.sideEffects.Lock()
		r.sideEffects.Unlock()
		close(r.fenced)
	})
	<-r.fenced
}

func terminateEmailIMAPClient(client emailIMAPClient) {
	if terminator, ok := client.(emailIMAPTerminator); ok {
		_ = terminator.Terminate()
	}
}

type emailInboundReceiptStore interface {
	Exists(ctx context.Context, mailboxAddress, messageKey string) (bool, error)
	Record(ctx context.Context, mailboxAddress, messageKey string) error
	WithHandoff(ctx context.Context, mailboxAddress, messageKey string, persist func(persistence.Tx) error) (bool, error)
}

type emailInboundReceiptBatchStore interface {
	ExistsBatch(ctx context.Context, mailboxAddress string, messageKeys []string) (map[string]struct{}, error)
}

type EmailService struct {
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
	taskSvc                    *TaskService
	llmSvc                     *LLMService
	workerSvc                  *WorkerService
	emailAuthRepo              persistence.EmailAuthStore
	emailTaskContextRepo       persistence.EmailTaskContextStore
	emailInboundReceiptStore   emailInboundReceiptStore
	emailSenderProjectRepo     persistence.EmailSenderProjectStore
	threadInputRepo            persistence.ThreadInputStore
	agentRepo                  persistence.AgentStore
	chatBroadcaster            *events.ChatBroadcaster
	executionStreamHub         *events.ExecutionStreamHub
	queuedTurnPromoter         func(projectID string)
	channelChatRunner          ChannelChatRunner
	channelMessageRouter       *ChannelMessageRouter
	chatAttachmentRepo         persistence.ChatAttachmentStore
	uploadsDir                 string

	mu                       sync.RWMutex
	lifecycleMu              sync.Mutex
	generation               uint64
	running                  bool
	ctx                      context.Context
	cancel                   context.CancelFunc
	pollRun                  *emailPollRun
	connectIMAP              func(ctx context.Context, cfg EmailRuntimeConfig) (emailIMAPClient, error)
	sendMail                 func(ctx context.Context, cfg EmailRuntimeConfig, to, subject, body, messageID, inReplyTo, references string) error
	configLoader             func(context.Context) (EmailRuntimeConfig, error)
	processIncomingMessageFn func(context.Context, EmailInboundMessage) bool
	parseIMAPMessageFn       func(*imap.Message, *imap.BodySectionName, bool) (EmailInboundMessage, error)
}

type EmailRuntimeConfig struct {
	Provider                string
	Address                 string
	Password                string
	IMAPHost                string
	IMAPPort                int
	SMTPHost                string
	SMTPPort                int
	PollInterval            time.Duration
	SendResponses           bool
	SkipAttachments         bool
	MarkExistingSeenOnStart bool
}

type EmailInboundMessage struct {
	FromName      string
	FromAddress   string
	Subject       string
	Body          string
	MessageID     string
	References    string
	InReplyTo     string
	AutoSubmitted string
	Precedence    string
	ListUnsub     string
	Attachments   []EmailInboundAttachment
}

// EmailInboundAttachment carries the decoded bytes and metadata of a single
// MIME attachment part extracted from an inbound email. The go-message/mail
// reader already decodes transfer encodings (base64/quoted-printable), so
// Data holds the raw file bytes.
type EmailInboundAttachment struct {
	FileName    string
	ContentType string
	Data        []byte
}

func NewEmailService(settingsRepo persistence.SettingsStore, projectRepo persistence.ProjectStore, llmConfigRepo persistence.LLMConfigStore, taskRepo persistence.TaskStore, execRepo persistence.ExecutionStore, scheduleRepo persistence.ScheduleStore, taskSvc *TaskService, llmSvc *LLMService, workerSvc *WorkerService, emailAuthRepo persistence.EmailAuthStore, emailTaskContextRepo persistence.EmailTaskContextStore) *EmailService {
	s := &EmailService{
		settingsRepo:         settingsRepo,
		projectRepo:          projectRepo,
		llmConfigRepo:        llmConfigRepo,
		taskRepo:             taskRepo,
		execRepo:             execRepo,
		scheduleRepo:         scheduleRepo,
		taskSvc:              taskSvc,
		llmSvc:               llmSvc,
		workerSvc:            workerSvc,
		emailAuthRepo:        emailAuthRepo,
		emailTaskContextRepo: emailTaskContextRepo,
	}
	s.connectIMAP = defaultEmailIMAPConnect
	s.sendMail = defaultEmailSendMail
	return s
}

func (s *EmailService) SetChatBroadcaster(cb *events.ChatBroadcaster) { s.chatBroadcaster = cb }
func (s *EmailService) SetExecutionStreamHub(hub *events.ExecutionStreamHub) {
	s.executionStreamHub = hub
}
func (s *EmailService) SetThreadInputRepo(repo persistence.ThreadInputStore) {
	s.threadInputRepo = repo
}
func (s *EmailService) SetProjectCreationServices(projectSvc *ProjectService, githubSvc GitHubProjectCloneProvider, memorySvc *MemoryService, agentLibraryMaintenanceSvc *AgentLibraryMaintenanceService) {
	s.projectSvc = projectSvc
	s.githubProjectSvc = githubSvc
	s.memorySvc = memorySvc
	s.agentLibraryMaintenanceSvc = agentLibraryMaintenanceSvc
}
func (s *EmailService) SetAgentRepo(repo persistence.AgentStore) { s.agentRepo = repo }
func (s *EmailService) SetQueuedTurnPromoter(promoter func(projectID string)) {
	s.queuedTurnPromoter = promoter
}
func (s *EmailService) SetChannelChatRunner(runner ChannelChatRunner) { s.channelChatRunner = runner }
func (s *EmailService) SetChannelMessageRouter(router *ChannelMessageRouter) {
	s.channelMessageRouter = router
}
func (s *EmailService) SetEmailSenderProjectRepo(repo persistence.EmailSenderProjectStore) {
	s.emailSenderProjectRepo = repo
}
func (s *EmailService) SetEmailInboundReceiptRepo(repo persistence.EmailInboundReceiptStore) {
	s.emailInboundReceiptStore = repo
}
func (s *EmailService) SetChatAttachmentRepo(repo persistence.ChatAttachmentStore) {
	s.chatAttachmentRepo = repo
}
func (s *EmailService) SetUploadsDir(dir string) {
	if strings.TrimSpace(dir) == "" {
		return
	}
	if abs, err := filepath.Abs(dir); err == nil {
		dir = abs
	}
	s.uploadsDir = dir
}

func (s *EmailService) IsRunning() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running
}

func (s *EmailService) Start() error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	return s.startLocked()
}

func (s *EmailService) startLocked() error {
	if !s.startAllowed() {
		return nil
	}
	listenerCtx := persistence.WithMaintenanceOrg(context.Background(), models.DefaultOrgID)
	cfg, err := s.loadConfig(listenerCtx)
	if err != nil || !cfg.Configured() {
		return err
	}
	if s.mailboxManaged(listenerCtx, cfg) {
		return nil
	}
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		return nil
	}
	ctx, cancel := context.WithCancel(listenerCtx)
	s.generation++
	run := &emailPollRun{
		mailbox:    emailMailboxIdentity(cfg),
		ctx:        ctx,
		cancel:     cancel,
		done:       make(chan struct{}),
		generation: s.generation,
		fenced:     make(chan struct{}),
	}
	s.ctx = ctx
	s.cancel = cancel
	s.pollRun = run
	s.running = true
	s.mu.Unlock()
	go s.pollLoop(run, cfg)
	applog.Infof("[email] polling started for %s", cfg.Address)
	return nil
}

func (s *EmailService) Stop() {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.stopLocked()
}

func (s *EmailService) stopLocked() {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}
	run := s.pollRun
	s.mu.Unlock()

	if run != nil {
		run.stop()
	}

	s.mu.Lock()
	s.running = false
	s.ctx = nil
	s.cancel = nil
	s.mu.Unlock()
	applog.Infof("[email] polling stopped")
}

func (s *EmailService) ReloadFromSettings(ctx context.Context) error {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	s.stopLocked()
	return s.startLocked()
}

func (s *EmailService) TestConnection(ctx context.Context) error {
	ctx, accessErr := channelCredentialPrincipalContext(ctx, s.workerSvc)
	if accessErr != nil {
		return accessErr
	}
	cfg, err := s.loadConfig(ctx)
	if err != nil {
		return err
	}
	if !cfg.Configured() {
		return fmt.Errorf("email channel is not fully configured")
	}
	client, err := s.connectIMAP(ctx, cfg)
	if err != nil {
		return err
	}
	defer client.Logout()
	return nil
}

func (s *EmailService) GetConnectionStatus(ctx context.Context) EmailConnectionStatus {
	cfg, _ := s.loadConfig(ctx)
	return EmailConnectionStatus{
		Configured: cfg.Configured(), Running: s.IsRunning(), Address: cfg.Address, Provider: cfg.Provider,
		IMAPHost: cfg.IMAPHost, IMAPPort: cfg.IMAPPort, SMTPHost: cfg.SMTPHost, SMTPPort: cfg.SMTPPort,
	}
}

func (cfg EmailRuntimeConfig) Configured() bool {
	return strings.TrimSpace(cfg.Address) != "" && strings.TrimSpace(cfg.Password) != "" && strings.TrimSpace(cfg.IMAPHost) != "" && strings.TrimSpace(cfg.SMTPHost) != ""
}

var emailRuntimeSettingKeys = []string{
	EmailSettingProvider,
	EmailSettingAddress,
	EmailSettingPassword,
	EmailSettingIMAPHost,
	EmailSettingIMAPPort,
	EmailSettingSMTPHost,
	EmailSettingSMTPPort,
	EmailSettingPollIntervalSeconds,
	EmailSettingSendResponses,
	EmailSettingSkipAttachments,
	EmailSettingMarkExistingSeenOnStart,
}

func (s *EmailService) loadConfig(ctx context.Context) (EmailRuntimeConfig, error) {
	if s.configLoader != nil {
		return s.configLoader(ctx)
	}
	if s.settingsRepo == nil {
		return EmailRuntimeConfig{}, fmt.Errorf("settings repository not configured")
	}
	values, err := s.settingsRepo.GetMany(ctx, emailRuntimeSettingKeys)
	if err != nil {
		return EmailRuntimeConfig{}, err
	}
	return emailRuntimeConfigFromValues(values), nil
}

func emailRuntimeConfigFromValues(values map[string]string) EmailRuntimeConfig {
	get := func(key string) string { return strings.TrimSpace(values[key]) }
	provider := NormalizeEmailProvider(get(EmailSettingProvider))
	if provider == "" {
		provider = EmailProviderCustom
	}
	imapPort, _ := parseEmailPort(get(EmailSettingIMAPPort), 993)
	smtpPort, _ := parseEmailPort(get(EmailSettingSMTPPort), 587)
	pollSeconds, _ := strconv.Atoi(get(EmailSettingPollIntervalSeconds))
	if pollSeconds <= 0 {
		pollSeconds = 15
	}
	cfg := EmailRuntimeConfig{
		Provider:                provider,
		Address:                 persistence.NormalizeEmailAddress(get(EmailSettingAddress)),
		Password:                NormalizeEmailPasswordForProvider(provider, get(EmailSettingPassword)),
		IMAPHost:                get(EmailSettingIMAPHost),
		IMAPPort:                imapPort,
		SMTPHost:                get(EmailSettingSMTPHost),
		SMTPPort:                smtpPort,
		PollInterval:            time.Duration(pollSeconds) * time.Second,
		SendResponses:           strings.ToLower(get(EmailSettingSendResponses)) != "false",
		SkipAttachments:         strings.ToLower(get(EmailSettingSkipAttachments)) == "true",
		MarkExistingSeenOnStart: strings.ToLower(get(EmailSettingMarkExistingSeenOnStart)) != "false",
	}
	if cfg.IMAPHost == "" && provider != EmailProviderCustom {
		preset := emailProviderPresets[provider]
		cfg.IMAPHost, cfg.IMAPPort, cfg.SMTPHost, cfg.SMTPPort = preset.IMAPHost, preset.IMAPPort, preset.SMTPHost, preset.SMTPPort
	}
	return cfg
}

func (s *EmailService) pollLoop(run *emailPollRun, cfg EmailRuntimeConfig) {
	defer close(run.done)
	ctx := run.ctx
	if cfg.MarkExistingSeenOnStart {
		if err := s.markUnreadSeenForRun(ctx, cfg, run); err != nil {
			applog.Infof("[email] mark existing seen failed: %v", err)
		}
	}
	ticker := time.NewTicker(cfg.PollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		default:
			s.pollOnceForRun(ctx, cfg, run)
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *EmailService) markUnreadSeenForRun(ctx context.Context, cfg EmailRuntimeConfig, run *emailPollRun) error {
	if s.requiresVerifiedEmailIdentity() {
		return authz.ErrDenied
	}
	if !s.pollRunCanContinue(ctx, run) {
		return ctx.Err()
	}
	client, err := s.connectIMAP(ctx, cfg)
	if err != nil {
		return err
	}
	if run != nil {
		run.setClient(client)
		defer run.clearClient(client)
	}
	defer client.Logout()
	if !s.pollRunCanContinue(ctx, run) {
		return ctx.Err()
	}
	if _, err := client.Select("INBOX", false); err != nil {
		return err
	}
	if !s.pollRunCanContinue(ctx, run) {
		return ctx.Err()
	}
	uids, err := client.UidSearch(unseenCriteria())
	if err != nil || len(uids) == 0 {
		return err
	}
	if !s.pollRunCanContinue(ctx, run) {
		return ctx.Err()
	}
	if run != nil {
		if !s.acquirePollSideEffects(ctx, run) {
			return ctx.Err()
		}
		defer run.releaseSideEffects()
		if !s.pollRunCanContinue(ctx, run) {
			return ctx.Err()
		}
	}
	return storeSeen(client, uids)
}

func emailPollCanContinue(ctx context.Context, run *emailPollRun) bool {
	if ctx.Err() != nil {
		return false
	}
	return run == nil || run.isActive()
}

func (s *EmailService) pollRunCanContinue(ctx context.Context, run *emailPollRun) bool {
	if s.requiresVerifiedEmailIdentity() {
		return false
	}
	if !emailPollCanContinue(ctx, run) {
		return false
	}
	if run == nil {
		return true
	}
	s.mu.RLock()
	current := s.running && s.pollRun == run && s.generation == run.generation
	s.mu.RUnlock()
	return current
}

func (s *EmailService) acquirePollSideEffects(ctx context.Context, run *emailPollRun) bool {
	if s.requiresVerifiedEmailIdentity() {
		return false
	}
	if run == nil {
		return emailPollCanContinue(ctx, nil)
	}
	run.sideEffects.RLock()
	if s.pollRunCanContinue(ctx, run) {
		return true
	}
	run.sideEffects.RUnlock()
	return false
}

func (s *EmailService) pollOnce(ctx context.Context, cfg EmailRuntimeConfig) {
	s.pollOnceForRun(ctx, cfg, nil)
}

func (s *EmailService) pollOnceForRun(ctx context.Context, cfg EmailRuntimeConfig, run *emailPollRun) {
	if !s.pollRunCanContinue(ctx, run) {
		return
	}
	client, err := s.connectIMAP(ctx, cfg)
	if err != nil {
		applog.Infof("[email] IMAP connection failed: %v", err)
		return
	}
	if run != nil {
		run.setClient(client)
		defer run.clearClient(client)
	}
	defer client.Logout()
	if !s.pollRunCanContinue(ctx, run) {
		return
	}
	mailbox, err := client.Select("INBOX", false)
	if err != nil {
		applog.Infof("[email] select inbox failed: %v", err)
		return
	}
	if !s.pollRunCanContinue(ctx, run) {
		return
	}
	uids, err := client.UidSearch(unseenCriteria())
	if err != nil || len(uids) == 0 {
		if err != nil {
			applog.Infof("[email] search unread failed: %v", err)
		}
		return
	}
	if !s.pollRunCanContinue(ctx, run) {
		return
	}
	metadata, err := fetchEmailMessageMetadata(client, uids)
	if err != nil {
		applog.Infof("[email] fetch message metadata failed: %v", err)
		return
	}
	if !s.pollRunCanContinue(ctx, run) {
		return
	}

	// cfg is the coherent snapshot loaded for this poll by Start/ReloadFromSettings.
	// Normalize the self address once here; direct ProcessIncoming callers intentionally
	// resolve the current setting through processIncomingMessage instead.
	mailboxIdentity := emailMailboxIdentity(cfg)
	if p, ok := ctx.Value(mailboxKey{}).(mailboxPoll); ok {
		mailboxIdentity = "mail:" + p.c.ID
	}
	selfAddress := persistence.NormalizeEmailAddress(cfg.Address)
	acknowledgementSet, unresolved := s.filterEmailReceiptCandidates(ctx, mailboxIdentity, mailbox.UidValidity, metadata)
	if !s.pollRunCanContinue(ctx, run) {
		return
	}

	if len(unresolved) > 0 {
		uids := make([]uint32, 0, len(unresolved))
		for _, candidate := range unresolved {
			uids = append(uids, candidate.UID)
		}
		messages, err := s.fetchEmailMessages(client, uids, cfg.SkipAttachments)
		if err != nil {
			applog.Infof("[email] fetch messages failed: %v", err)
		} else {
			if !s.pollRunCanContinue(ctx, run) {
				return
			}
			messagesByUID := make(map[uint32]fetchedEmailMessage, len(messages))
			for _, fetched := range messages {
				messagesByUID[fetched.UID] = fetched
			}
			for _, candidate := range unresolved {
				if !s.pollRunCanContinue(ctx, run) {
					return
				}
				fetched, ok := messagesByUID[candidate.UID]
				if !ok || fetched.UID != candidate.UID {
					continue
				}
				messageKey := candidate.MessageKey
				if strings.TrimSpace(fetched.Message.MessageID) != "" {
					messageKey, _ = emailInboundMessageKey(fetched.Message, mailbox.UidValidity, fetched.UID)
				} else if messageKey == "" {
					messageKey, ok = emailInboundMessageKey(fetched.Message, mailbox.UidValidity, fetched.UID)
					if !ok {
						applog.Infof("[email] message UID %d has no stable Message-ID or IMAP UID identity; leaving unread", fetched.UID)
						continue
					}
				}
				if s.emailInboundReceiptStore != nil && messageKey != candidate.MessageKey {
					received, err := s.emailInboundReceiptStore.Exists(ctx, mailboxIdentity, messageKey)
					if err != nil {
						applog.Infof("[email] check receipt for message UID %d failed: %v", fetched.UID, err)
						continue
					}
					if received {
						acknowledgementSet[fetched.UID] = struct{}{}
						continue
					}
				}
				if run != nil {
					if !s.acquirePollSideEffects(ctx, run) {
						return
					}
				}
				result := emailIncomingProcessResult{}
				if s.processIncomingMessageFn != nil {
					result.handled = s.ProcessIncoming(ctx, fetched.Message)
				} else {
					result = s.processIncomingMessageWithNormalizedSelfAddress(ctx, fetched.Message, mailboxIdentity, messageKey, selfAddress)
				}
				if result.handled && s.emailInboundReceiptStore != nil && !result.receiptRecorded {
					if err := s.emailInboundReceiptStore.Record(ctx, mailboxIdentity, messageKey); err != nil {
						applog.Infof("[email] record receipt for message UID %d failed: %v", fetched.UID, err)
					}
				}
				if run != nil {
					run.releaseSideEffects()
				}
				if !result.handled {
					continue
				}
				acknowledgementSet[fetched.UID] = struct{}{}
			}
		}
	}
	if !s.pollRunCanContinue(ctx, run) {
		return
	}
	acknowledgementUIDs := make([]uint32, 0, len(acknowledgementSet))
	for _, meta := range metadata {
		if _, ok := acknowledgementSet[meta.UID]; ok {
			acknowledgementUIDs = append(acknowledgementUIDs, meta.UID)
		}
	}
	if len(acknowledgementUIDs) > 0 {
		if run != nil {
			if !s.acquirePollSideEffects(ctx, run) {
				return
			}
			defer run.releaseSideEffects()
			if !s.pollRunCanContinue(ctx, run) {
				return
			}
		}
		if err := storeSeen(client, acknowledgementUIDs); err != nil {
			applog.Infof("[email] mark %d handled messages seen failed: %v", len(acknowledgementUIDs), err)
		}
	}
}
func (s *EmailService) filterEmailReceiptCandidates(ctx context.Context, mailboxAddress string, uidValidity uint32, metadata []emailMessageMetadata) (map[uint32]struct{}, []emailMessageCandidate) {
	acknowledgementSet := make(map[uint32]struct{}, len(metadata))
	metadataCandidates := make([]emailMessageCandidate, 0, len(metadata))
	stableKeys := make([]string, 0, len(metadata))
	seenStableKeys := make(map[string]struct{}, len(metadata))
	for _, meta := range metadata {
		messageKey, stable := emailInboundMessageKey(EmailInboundMessage{MessageID: meta.MessageID}, uidValidity, meta.UID)
		metadataCandidates = append(metadataCandidates, emailMessageCandidate{UID: meta.UID, MessageKey: messageKey})
		if stable {
			if _, seen := seenStableKeys[messageKey]; !seen {
				seenStableKeys[messageKey] = struct{}{}
				stableKeys = append(stableKeys, messageKey)
			}
		}
	}

	var receivedKeys map[string]struct{}
	failedReceiptKeys := make(map[string]struct{})
	if s.emailInboundReceiptStore != nil && len(stableKeys) > 0 {
		receivedKeys, failedReceiptKeys = s.emailInboundReceiptPresence(ctx, mailboxAddress, stableKeys)
	}
	unresolved := make([]emailMessageCandidate, 0, len(metadataCandidates))
	for _, candidate := range metadataCandidates {
		if candidate.MessageKey != "" {
			if _, failed := failedReceiptKeys[candidate.MessageKey]; failed {
				continue
			}
			if _, received := receivedKeys[candidate.MessageKey]; received {
				acknowledgementSet[candidate.UID] = struct{}{}
				continue
			}
		}
		unresolved = append(unresolved, candidate)
	}
	return acknowledgementSet, unresolved
}

func (s *EmailService) emailInboundReceiptPresence(ctx context.Context, mailboxAddress string, messageKeys []string) (map[string]struct{}, map[string]struct{}) {
	receivedKeys := make(map[string]struct{}, len(messageKeys))
	failedKeys := make(map[string]struct{})
	if len(messageKeys) == 1 {
		received, err := s.emailInboundReceiptStore.Exists(ctx, mailboxAddress, messageKeys[0])
		if err != nil {
			applog.Infof("[email] check receipt for message key %q failed: %v", messageKeys[0], err)
			failedKeys[messageKeys[0]] = struct{}{}
			return receivedKeys, failedKeys
		}
		if received {
			receivedKeys[messageKeys[0]] = struct{}{}
		}
		return receivedKeys, failedKeys
	}
	if batchStore, ok := s.emailInboundReceiptStore.(emailInboundReceiptBatchStore); ok {
		keys, err := batchStore.ExistsBatch(ctx, mailboxAddress, messageKeys)
		if err != nil {
			applog.Infof("[email] check receipt batch failed: %v", err)
			for _, messageKey := range messageKeys {
				failedKeys[messageKey] = struct{}{}
			}
			return receivedKeys, failedKeys
		}
		return keys, failedKeys
	}
	for _, messageKey := range messageKeys {
		received, err := s.emailInboundReceiptStore.Exists(ctx, mailboxAddress, messageKey)
		if err != nil {
			applog.Infof("[email] check receipt for message key %q failed: %v", messageKey, err)
			failedKeys[messageKey] = struct{}{}
			continue
		}
		if received {
			receivedKeys[messageKey] = struct{}{}
		}
	}
	return receivedKeys, failedKeys
}

func emailMailboxIdentity(cfg EmailRuntimeConfig) string {
	return strings.ToLower(strings.TrimSpace(cfg.IMAPHost)) + "\x00" + persistence.NormalizeEmailAddress(cfg.Address)
}

func emailInboundMessageKey(msg EmailInboundMessage, uidValidity, uid uint32) (string, bool) {
	if messageID := strings.TrimSpace(msg.MessageID); messageID != "" {
		return "message-id:" + messageID, true
	}
	if uidValidity == 0 || uid == 0 {
		return "", false
	}
	return fmt.Sprintf("imap-uid:%d:%d", uidValidity, uid), true
}

func unseenCriteria() *imap.SearchCriteria {
	criteria := imap.NewSearchCriteria()
	criteria.WithoutFlags = []string{imap.SeenFlag}
	return criteria
}

func storeSeen(client emailIMAPClient, uids []uint32) error {
	uidset := new(imap.SeqSet)
	uidset.AddNum(uids...)
	return client.UidStore(uidset, imap.FormatFlagsOp(imap.AddFlags, true), []interface{}{imap.SeenFlag}, nil)
}

func defaultEmailIMAPConnect(ctx context.Context, cfg EmailRuntimeConfig) (emailIMAPClient, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	addr := fmt.Sprintf("%s:%d", cfg.IMAPHost, cfg.IMAPPort)
	client, err := imapclient.DialTLS(addr, &tls.Config{ServerName: cfg.IMAPHost})
	if err != nil {
		return nil, fmt.Errorf("connect IMAP: %w", err)
	}
	if err := ctx.Err(); err != nil {
		_ = client.Terminate()
		return nil, err
	}
	if err := client.Login(cfg.Address, cfg.Password); err != nil {
		_ = client.Logout()
		return nil, fmt.Errorf("login IMAP: %w", err)
	}
	if err := ctx.Err(); err != nil {
		_ = client.Terminate()
		return nil, err
	}
	return client, nil
}

type emailMessageMetadata struct {
	UID       uint32
	MessageID string
}

type emailMessageCandidate struct {
	UID        uint32
	MessageKey string
}

type fetchedEmailMessage struct {
	UID     uint32
	Message EmailInboundMessage
}

func emailMessageIDHeaderSection() *imap.BodySectionName {
	return &imap.BodySectionName{
		Peek: true,
		BodyPartName: imap.BodyPartName{
			Specifier: imap.HeaderSpecifier,
			Fields:    []string{"Message-ID"},
		},
	}
}

func fetchEmailMessageMetadata(client emailIMAPClient, uids []uint32) ([]emailMessageMetadata, error) {
	uidset := new(imap.SeqSet)
	uidset.AddNum(uids...)
	section := emailMessageIDHeaderSection()
	items := []imap.FetchItem{imap.FetchEnvelope, imap.FetchUid, section.FetchItem()}
	ch := make(chan *imap.Message, len(uids))
	if err := client.UidFetch(uidset, items, ch); err != nil {
		return nil, err
	}

	requested := make(map[uint32]struct{}, len(uids))
	for _, uid := range uids {
		if uid != 0 {
			requested[uid] = struct{}{}
		}
	}
	byUID := make(map[uint32]emailMessageMetadata, len(uids))
	for msg := range ch {
		if msg == nil || msg.Uid == 0 {
			continue
		}
		if _, ok := requested[msg.Uid]; !ok {
			continue
		}
		messageID := ""
		if msg.Envelope != nil {
			messageID = strings.TrimSpace(msg.Envelope.MessageId)
		}
		if body := msg.GetBody(section); body != nil {
			if mr, err := messagemail.CreateReader(body); err == nil {
				messageID = firstNonEmpty(mr.Header.Get("Message-ID"), messageID)
			}
		}
		byUID[msg.Uid] = emailMessageMetadata{UID: msg.Uid, MessageID: messageID}
	}

	metadata := make([]emailMessageMetadata, 0, len(uids))
	for _, uid := range uids {
		if meta, ok := byUID[uid]; ok {
			metadata = append(metadata, meta)
		}
	}
	return metadata, nil
}

func (s *EmailService) fetchEmailMessages(client emailIMAPClient, uids []uint32, skipAttachments bool) ([]fetchedEmailMessage, error) {
	parseFn := s.parseIMAPMessageFn
	if parseFn == nil {
		parseFn = parseIMAPMessage
	}
	return fetchEmailMessagesWithParser(client, uids, skipAttachments, parseFn)
}

func fetchEmailMessages(client emailIMAPClient, uids []uint32, skipAttachments bool) ([]fetchedEmailMessage, error) {
	return fetchEmailMessagesWithParser(client, uids, skipAttachments, parseIMAPMessage)
}

func fetchEmailMessagesWithParser(client emailIMAPClient, uids []uint32, skipAttachments bool, parseFn func(*imap.Message, *imap.BodySectionName, bool) (EmailInboundMessage, error)) ([]fetchedEmailMessage, error) {
	uidset := new(imap.SeqSet)
	uidset.AddNum(uids...)
	section := &imap.BodySectionName{Peek: true}
	items := []imap.FetchItem{imap.FetchEnvelope, imap.FetchUid, section.FetchItem()}
	ch := make(chan *imap.Message, len(uids))
	if err := client.UidFetch(uidset, items, ch); err != nil {
		return nil, err
	}
	requested := make(map[uint32]struct{}, len(uids))
	for _, uid := range uids {
		if uid != 0 {
			requested[uid] = struct{}{}
		}
	}
	byUID := make(map[uint32]fetchedEmailMessage, len(uids))
	for msg := range ch {
		if msg == nil || msg.Uid == 0 {
			continue
		}
		if _, ok := requested[msg.Uid]; !ok {
			continue
		}
		inbound, err := parseFn(msg, section, skipAttachments)
		if err != nil {
			applog.Infof("[email] parse message UID %d failed: %v", msg.Uid, err)
			continue
		}
		byUID[msg.Uid] = fetchedEmailMessage{UID: msg.Uid, Message: inbound}
	}

	out := make([]fetchedEmailMessage, 0, len(byUID))
	for _, uid := range uids {
		if fetched, ok := byUID[uid]; ok {
			out = append(out, fetched)
		}
	}
	return out, nil
}

func parseIMAPMessage(msg *imap.Message, section *imap.BodySectionName, skipAttachments bool) (EmailInboundMessage, error) {
	var inbound EmailInboundMessage
	if msg.Envelope != nil {
		inbound.Subject = strings.TrimSpace(msg.Envelope.Subject)
		inbound.MessageID = strings.TrimSpace(msg.Envelope.MessageId)
		inbound.InReplyTo = strings.TrimSpace(msg.Envelope.InReplyTo)
		if len(msg.Envelope.From) > 1 {
			return inbound, fmt.Errorf("ambiguous sender")
		}
		if len(msg.Envelope.From) > 0 {
			from := msg.Envelope.From[0]
			inbound.FromName = strings.TrimSpace(from.PersonalName)
			inbound.FromAddress = persistence.NormalizeEmailAddress(from.MailboxName + "@" + from.HostName)
		}
	}
	body := msg.GetBody(section)
	if body != nil {
		mr, err := messagemail.CreateReader(body)
		if err != nil {
			return inbound, fmt.Errorf("create email reader: %w", err)
		}
		h := mr.Header
		if h.Has("From") {
			from, err := h.AddressList("From")
			if err != nil || len(from) != 1 || len(h.Values("From")) != 1 {
				return inbound, fmt.Errorf("invalid sender")
			}
			if inbound.FromAddress != "" && inbound.FromAddress != persistence.NormalizeEmailAddress(from[0].Address) {
				return inbound, fmt.Errorf("conflicting sender")
			}

			inbound.FromName = from[0].Name
			inbound.FromAddress = persistence.NormalizeEmailAddress(from[0].Address)
		}
		if subj, err := h.Subject(); err == nil && subj != "" {
			inbound.Subject = subj
		}
		inbound.MessageID = firstNonEmpty(h.Get("Message-ID"), inbound.MessageID)
		inbound.References = firstNonEmpty(h.Get("References"), inbound.References)
		inbound.InReplyTo = firstNonEmpty(h.Get("In-Reply-To"), inbound.InReplyTo)
		inbound.AutoSubmitted = h.Get("Auto-Submitted")
		inbound.Precedence = h.Get("Precedence")
		inbound.ListUnsub = h.Get("List-Unsubscribe")
		inbound.Body, inbound.Attachments, err = readEmailPartsWithError(mr, skipAttachments)
		if err != nil {
			return inbound, fmt.Errorf("read email parts: %w", err)
		}
	}
	if inbound.FromAddress == "" {
		return inbound, fmt.Errorf("missing sender")
	}
	return inbound, nil
}

// readEmailParts walks the MIME tree, returning the best plain-text body and any
// attachment parts. The go-message/mail reader decodes transfer encodings
// (base64/quoted-printable) on part.Body, so attachment Data holds raw bytes.
// Inline parts that carry a filename (for example embedded/inline images) are
// also treated as attachments. When skipAttachments is true, attachment parts
// are read past and discarded so behavior matches the legacy text-only path.
func readEmailParts(mr *messagemail.Reader, skipAttachments bool) (string, []EmailInboundAttachment) {
	body, attachments, _ := readEmailPartsWithError(mr, skipAttachments)
	return body, attachments
}

// readEmailPartsWithError is readEmailParts, but returns an error when MIME
// traversal fails before the end of the message (for example an unknown
// charset). Partial results are discarded so a broken message is never treated
// as an intentionally empty, handled email.
func readEmailPartsWithError(mr *messagemail.Reader, skipAttachments bool) (string, []EmailInboundAttachment, error) {
	var plain string
	var fallback string
	var attachments []EmailInboundAttachment
	for {
		part, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", nil, err
		}
		switch h := part.Header.(type) {
		case *messagemail.InlineHeader:
			contentType, _, _ := h.ContentType()
			fileName := emailPartFilename(h)
			// Named inline parts that will be dropped are stream-discarded without buffering.
			if fileName != "" && (skipAttachments || len(attachments) >= emailMaxAttachments) {
				_, _ = io.Copy(io.Discard, part.Body)
				continue
			}
			b, err := io.ReadAll(part.Body)
			if err != nil {
				return "", nil, err
			}
			// Inline parts with a filename (e.g. inline images or text files) are attachments.
			if fileName != "" {
				if !skipAttachments && len(attachments) < emailMaxAttachments {
					attachments = appendEmailAttachment(attachments, fileName, contentType, b)
				}
				continue
			}
			if plain == "" && strings.HasPrefix(contentType, "text/plain") {
				plain = strings.TrimSpace(string(b))
				continue
			}
			if fallback == "" && strings.HasPrefix(contentType, "text/html") {
				fallback = stripHTML(string(b))
			}
		case *messagemail.AttachmentHeader:
			if skipAttachments || len(attachments) >= emailMaxAttachments {
				_, _ = io.Copy(io.Discard, part.Body)
				continue
			}
			contentType, _, _ := h.ContentType()
			fileName := emailPartFilename(h)
			b, err := io.ReadAll(part.Body)
			if err != nil {
				return "", nil, err
			}
			attachments = appendEmailAttachment(attachments, fileName, contentType, b)
		}
	}
	body := plain
	if body == "" {
		body = strings.TrimSpace(fallback)
	}
	return body, attachments, nil
}

func appendEmailAttachment(attachments []EmailInboundAttachment, fileName, contentType string, data []byte) []EmailInboundAttachment {
	if len(data) == 0 || len(data) > emailMaxFileSize {
		if len(data) > emailMaxFileSize {
			applog.Infof("[email] skipping oversized attachment file=%s size=%d max=%d", fileName, len(data), emailMaxFileSize)
		}
		return attachments
	}
	if strings.TrimSpace(fileName) == "" {
		fileName = "email-attachment"
	}
	mediaType := strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
	return append(attachments, EmailInboundAttachment{FileName: fileName, ContentType: mediaType, Data: data})
}

// emailPartHeader is the subset of go-message header behavior used to resolve a
// part's filename; both *mail.InlineHeader and *mail.AttachmentHeader satisfy it.
type emailPartHeader interface {
	ContentDisposition() (string, map[string]string, error)
	ContentType() (string, map[string]string, error)
}

// emailPartFilename resolves a part's filename, handling RFC 2047/2231 encoded
// names via the header's ContentDisposition/ContentType params.
func emailPartFilename(h emailPartHeader) string {
	if _, params, err := h.ContentDisposition(); err == nil {
		if name := strings.TrimSpace(params["filename"]); name != "" {
			return name
		}
	}
	if _, params, err := h.ContentType(); err == nil {
		if name := strings.TrimSpace(params["name"]); name != "" {
			return name
		}
	}
	return ""
}

var htmlTagRE = regexp.MustCompile(`<[^>]+>`)

func stripHTML(s string) string { return strings.TrimSpace(htmlTagRE.ReplaceAllString(s, " ")) }
func firstNonEmpty(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return strings.TrimSpace(a)
	}
	return strings.TrimSpace(b)
}

type emailIncomingProcessResult struct {
	handled         bool
	receiptRecorded bool
}

func (s *EmailService) ProcessIncoming(ctx context.Context, msg EmailInboundMessage) bool {
	if s.requiresVerifiedEmailIdentity() {
		return false
	}
	if s.processIncomingMessageFn != nil {
		return s.processIncomingMessageFn(ctx, msg)
	}
	return s.processIncomingMessage(ctx, msg, "", "").handled
}

func (s *EmailService) processIncomingMessage(ctx context.Context, msg EmailInboundMessage, mailboxIdentity, messageKey string) emailIncomingProcessResult {
	if s.requiresVerifiedEmailIdentity() {
		return emailIncomingProcessResult{}
	}
	return s.processIncomingMessageWithSelfAddress(ctx, msg, mailboxIdentity, messageKey, s.getConfiguredAddress(ctx))
}

func (s *EmailService) processIncomingMessageWithSelfAddress(ctx context.Context, msg EmailInboundMessage, mailboxIdentity, messageKey, selfAddress string) emailIncomingProcessResult {
	return s.processIncomingMessageWithNormalizedSelfAddress(ctx, msg, mailboxIdentity, messageKey, persistence.NormalizeEmailAddress(selfAddress))
}

func (s *EmailService) processIncomingMessageWithNormalizedSelfAddress(ctx context.Context, msg EmailInboundMessage, mailboxIdentity, messageKey, selfAddress string) emailIncomingProcessResult {
	if s.requiresVerifiedEmailIdentity() {
		return emailIncomingProcessResult{}
	}
	if isIgnoredEmailWithNormalizedSelfAddress(msg, selfAddress) ||
		(strings.TrimSpace(msg.Body) == "" && len(msg.Attachments) == 0) {
		return emailIncomingProcessResult{handled: true}
	}
	if s.taskRepo == nil || s.execRepo == nil || s.llmConfigRepo == nil || s.llmSvc == nil || s.taskSvc == nil || s.projectRepo == nil {
		applog.Infof("[email] incoming message deferred: service dependencies are not fully configured")
		return emailIncomingProcessResult{}
	}
	ctx, cancel := context.WithTimeout(ctx, emailProcessTimeout)
	defer cancel()
	ctx, err := channelCredentialPrincipalContext(ctx, s.workerSvc)
	if err != nil {
		return emailIncomingProcessResult{}
	}
	var event channel.Event
	var projectID string
	var authorized bool
	poll, managed := ctx.Value(mailboxKey{}).(mailboxPoll)
	if managed {
		event, err = s.mailEvent(ctx, poll, msg, messageKey)
		projectID = event.Origin.Project
		authorized = err == nil
	} else {
		projectID, authorized, err = s.resolveAuthorizedProjectForInbound(ctx, msg.FromAddress)
		event.Origin = channel.Origin{Project: projectID, Sender: msg.FromAddress}
	}
	if err != nil {
		applog.Infof("[email] project authorization lookup failed for sender=%s: %v", redactEmail(msg.FromAddress), err)
		return emailIncomingProcessResult{}
	}
	if !authorized || projectID == "" {
		applog.Infof("[email] unauthorized or no project for sender=%s", redactEmail(msg.FromAddress))
		return emailIncomingProcessResult{handled: true}
	}
	prompt := BuildEmailPrompt(msg)
	sessionKey, err := s.resolveEmailSessionKey(ctx, projectID, msg)
	if err != nil {
		applog.Infof("[email] session resolution failed for sender=%s: %v", redactEmail(msg.FromAddress), err)
		return emailIncomingProcessResult{}
	}
	handedOff := false
	receiptRecorded := false
	var durable func(context.Context, *models.Task, *models.Execution, []models.ChatAttachment) (bool, error)
	if managed {
		event.Origin.EmailSession = sessionKey
		durable = func(ctx context.Context, task *models.Task, execution *models.Execution, files []models.ChatAttachment) (bool, error) {
			return s.acceptMail(ctx, event, "task", &task.ID, func(tx persistence.Tx) error {
				if err := s.taskRepo.CreateInTx(ctx, tx, task); err != nil {
					return err
				}
				execution.TaskID = task.ID
				if err := s.execRepo.CreateInTx(ctx, tx, execution); err != nil {
					return err
				}
				if repo, ok := s.emailTaskContextRepo.(interface {
					UpsertInTx(context.Context, persistence.Tx, *models.EmailTaskContext) error
				}); ok {
					if err := repo.UpsertInTx(ctx, tx, &models.EmailTaskContext{TaskID: task.ID, EmailFrom: msg.FromAddress, EmailMessageID: msg.MessageID, EmailReferences: msg.References, EmailSubject: msg.Subject, EmailSessionKey: sessionKey}); err != nil {
						return err
					}
				}
				for i := range files {
					if err := s.chatAttachmentRepo.CreateInTx(ctx, tx, &files[i]); err != nil {
						return err
					}
				}
				return s.channelMessageRouter.connections.Remember(ctx, tx, "execution", execution.ID, event.Origin)
			})
		}
	}
	runChannelChatIngress(ctx, channelChatIngressOptions{
		Router:           s.channelMessageRouter,
		PromoteQueued:    s.queuedTurnPromoter,
		Platform:         "email",
		ProjectID:        projectID,
		Message:          prompt,
		Source:           models.TaskOriginEmail,
		Surface:          chatcontrol.SurfaceEmail,
		HasAttachments:   len(msg.Attachments) > 0,
		TaskRepo:         s.taskRepo,
		ExecRepo:         s.execRepo,
		ThreadInputRepo:  s.threadInputRepo,
		LLMConfigRepo:    s.llmConfigRepo,
		ChatBroadcaster:  s.chatBroadcaster,
		TaskSvc:          s.taskSvc,
		ScheduleRepo:     s.scheduleRepo,
		AgentRepo:        s.agentRepo,
		ProjectRepo:      s.projectRepo,
		UploadsDir:       s.emailUploadsDir(),
		SelectionMessage: msg.Body,
		DownloadAttachments: func(ctx context.Context) (channelChatIngressDownloadResult, error) {
			if len(msg.Attachments) == 0 {
				return channelChatIngressDownloadResult{}, nil
			}
			attCtx, imgAtts, chatAtts, err := s.stageEmailAttachments(msg.Attachments)
			return channelChatIngressDownloadResult{AttachmentContext: attCtx, ImageAttachments: imgAtts, ChatAttachments: chatAtts}, err
		},
		IncomingAttachmentsNeedVision: func() bool { return emailIncomingAttachmentsRequireVision(msg.Attachments) },
		SavePendingAttachments:        s.saveChatAttachmentsToPendingSession,
		// The project owns the queue. The email session only scopes history and replies.
		FindActiveExecution: s.execRepo.FindLatestActiveChatExecution,
		NewQueuedInput: func() *models.ThreadInput {
			return &models.ThreadInput{ConnectionID: event.Origin.ConnectionID, EmailFrom: msg.FromAddress, EmailMessageID: msg.MessageID, EmailReferences: msg.References, EmailSubject: msg.Subject, EmailSessionKey: sessionKey}
		},
		CreateQueuedInput: func(ctx context.Context, input *models.ThreadInput) (bool, error) {
			if s.threadInputRepo == nil {
				return false, fmt.Errorf("thread input repository is not configured")
			}
			if managed {
				return s.acceptMail(ctx, event, "input", &input.ID, func(tx persistence.Tx) error { return s.threadInputRepo.CreateQueuedInTx(ctx, tx, input) })
			}
			if s.emailInboundReceiptStore == nil || mailboxIdentity == "" || messageKey == "" {
				return false, s.threadInputRepo.CreateQueued(ctx, input)
			}
			alreadyHandedOff, err := s.emailInboundReceiptStore.WithHandoff(ctx, mailboxIdentity, messageKey, func(tx persistence.Tx) error {
				return s.threadInputRepo.CreateQueuedInTx(ctx, tx, input)
			})
			if err == nil {
				receiptRecorded = true
			}
			return alreadyHandedOff, err
		},
		OnAttachmentDownloadFailed: func(context.Context, string) { applog.Infof("[email] attachment processing failed") },
		OnAttachmentStoreFailed:    func(context.Context, string) { applog.Infof("[email] attachment staging failed") },
		OnModelSelectionFailed:     func(context.Context, error) { applog.Infof("[email] model selection failed") },
		OnActiveLookupFailed:       func(context.Context) { applog.Infof("[email] active chat check failed") },
		OnDurableHandoff:           func() { handedOff = true },
		FirstTurn: channelChatIngressFirstTurnOptions{
			Task:                   &models.Task{Title: fmt.Sprintf("Email %s: %s", time.Now().Format("15:04:05.000"), util.Truncate(msg.Subject, 47)), CreatedVia: models.TaskOriginEmail},
			CreateDurableFirstTurn: durable,
			PrepareDurableAttachments: func(_ context.Context, id string, files []models.ChatAttachment) ([]models.ChatAttachment, error) {
				return publishChannelChatAttachmentFiles(id, files, channelChatAttachmentLinkOptions{Platform: "email", UploadsDir: s.emailUploadsDir(), FallbackName: "email-attachment"})
			},
			ReplyContext:      ChannelReplyContext{ConnectionID: event.Origin.ConnectionID, Source: models.TaskOriginEmail, EmailFrom: msg.FromAddress, EmailMessageID: msg.MessageID, EmailReferences: msg.References, EmailSubject: msg.Subject, EmailSessionKey: sessionKey},
			ChannelChatRunner: s.channelChatRunner,
			CreateExecution: func(ctx context.Context, execution *models.Execution) (bool, error) {
				if s.emailInboundReceiptStore == nil || mailboxIdentity == "" || messageKey == "" {
					return false, s.execRepo.Create(ctx, execution)
				}
				alreadyHandedOff, err := s.emailInboundReceiptStore.WithHandoff(ctx, mailboxIdentity, messageKey, func(tx persistence.Tx) error {
					return s.execRepo.CreateInTx(ctx, tx, execution)
				})
				if err == nil {
					receiptRecorded = true
				}
				return alreadyHandedOff, err
			},
			RuntimeTools:               s.buildEmailActionToolRuntime(event.Origin),
			LinkAttachments:            s.linkAttachmentsToExecution,
			AttachmentContextAndImages: emailAttachmentContextAndImages,
			CreateTaskContext: func(ctx context.Context, taskID string) error {
				if s.emailTaskContextRepo == nil {
					return nil
				}
				return s.emailTaskContextRepo.Upsert(ctx, &models.EmailTaskContext{TaskID: taskID, EmailFrom: msg.FromAddress, EmailMessageID: msg.MessageID, EmailReferences: msg.References, EmailSubject: msg.Subject, EmailSessionKey: sessionKey})
			},
			CompleteExecution: channelCompletionFunc("email", s.execRepo, s.taskRepo, s.executionStreamHub, s.queuedTurnPromoter),
			ListChatHistory: func(ctx context.Context, projectID string) ([]models.Execution, error) {
				return s.execRepo.ListEmailChatHistory(ctx, projectID, sessionKey, emailChatHistoryLimit)
			},
			FilterChatHistory: filterEmailChatHistory,
		},
	})
	return emailIncomingProcessResult{handled: handedOff, receiptRecorded: receiptRecorded}
}

// emailUploadsDir returns the configured uploads root, defaulting to "uploads"
// so attachment staging/linking works even before SetUploadsDir wiring.
func (s *EmailService) emailUploadsDir() string {
	if strings.TrimSpace(s.uploadsDir) != "" {
		return s.uploadsDir
	}
	return "uploads"
}

// stageEmailAttachments writes decoded MIME attachment bytes to a temp dir,
// sniffs/validates the bytes (so mislabeled images are classified correctly),
// and returns attachment context, image attachments, and chat attachment
// records for the shared ingress pipeline.
func (s *EmailService) stageEmailAttachments(parts []EmailInboundAttachment) (string, []models.Attachment, []models.ChatAttachment, error) {
	if len(parts) == 0 {
		return "", nil, nil, nil
	}
	tmpDir, err := os.MkdirTemp("", "email-attachment-*")
	if err != nil {
		return "", nil, nil, fmt.Errorf("failed to create temp directory: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(tmpDir)
		}
	}()
	chatAttachments := make([]models.ChatAttachment, 0, len(parts))
	for _, part := range parts {
		if len(part.Data) > emailMaxFileSize {
			return "", nil, nil, fmt.Errorf("attachment %q too large (%d bytes, max %d)", part.FileName, len(part.Data), emailMaxFileSize)
		}
		fileName := safeChannelChatAttachmentFileName(part.FileName, "email-attachment")
		destPath := filepath.Join(tmpDir, uniqueChannelChatTempFilename(tmpDir, fileName))
		if err := os.WriteFile(destPath, part.Data, 0644); err != nil {
			return "", nil, nil, fmt.Errorf("failed to write attachment %q: %w", fileName, err)
		}
		mediaType := part.ContentType
		normalizedMediaType, validateErr := validateChannelChatDownloadedImageFile(destPath, fileName, mediaType, "email")
		if validateErr != nil {
			return "", nil, nil, validateErr
		}
		if normalizedMediaType != "" {
			mediaType = normalizedMediaType
		}
		absPath, err := filepath.Abs(destPath)
		if err != nil {
			absPath = destPath
		}
		chatAttachments = append(chatAttachments, models.ChatAttachment{
			FileName:  fileName,
			FilePath:  absPath,
			MediaType: mediaType,
			FileSize:  int64(len(part.Data)),
		})
		applog.Infof("[email] staged attachment file=%s size=%d mime=%s", fileName, len(part.Data), mediaType)
	}
	cleanup = false
	attachmentContext, imageAttachments := emailAttachmentContextAndImages(chatAttachments)
	return attachmentContext, imageAttachments, chatAttachments, nil
}

func emailAttachmentContextAndImages(chatAttachments []models.ChatAttachment) (string, []models.Attachment) {
	return channelChatAttachmentContextAndImages(chatAttachments, channelChatMaxInlineTextAttachmentSize)
}

func (s *EmailService) saveChatAttachmentsToPendingSession(attachments []models.ChatAttachment) (string, error) {
	return saveChannelChatAttachmentsToPendingSession(s.emailUploadsDir(), "email-attachment", attachments)
}

func (s *EmailService) linkAttachmentsToExecution(ctx context.Context, execID string, attachments []models.ChatAttachment) ([]models.ChatAttachment, error) {
	return linkChannelChatAttachmentsToExecution(ctx, execID, attachments, channelChatAttachmentLinkOptions{
		Platform:     "email",
		UploadsDir:   s.emailUploadsDir(),
		Repo:         s.chatAttachmentRepo,
		FallbackName: "email-attachment",
	})
}

// emailIncomingAttachmentsRequireVision reports whether any inbound attachment
// is (or may be) an image, based on declared content types. Final image
// classification is done from sniffed bytes after staging.
func emailIncomingAttachmentsRequireVision(parts []EmailInboundAttachment) bool {
	for _, part := range parts {
		mediaType := strings.ToLower(strings.TrimSpace(strings.Split(part.ContentType, ";")[0]))
		if isChannelChatImageMediaType(mediaType) {
			return true
		}
		if mediaType == "" || mediaType == "application/octet-stream" {
			return true
		}
	}
	return false
}

func (s *EmailService) resolveAuthorizedProjectForInbound(ctx context.Context, sender string) (string, bool, error) {
	if s.requiresVerifiedEmailIdentity() {
		return "", false, authz.ErrDenied
	}
	if s.emailAuthRepo == nil || sender == "" || s.projectRepo == nil {
		return "", false, fmt.Errorf("email authorization dependencies are not configured")
	}
	ok, err := s.emailAuthRepo.IsAuthorized(ctx, "", sender)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, nil
	}
	if s.emailSenderProjectRepo != nil {
		savedProjectID, err := s.emailSenderProjectRepo.GetSenderProject(ctx, sender)
		if err != nil {
			return "", true, err
		}
		if savedProjectID != "" {
			project, projectErr := s.projectRepo.GetByID(ctx, savedProjectID)
			if projectErr != nil {
				return "", true, projectErr
			}
			if project != nil {
				return savedProjectID, true, nil
			}
			applog.Infof("[email] saved project %s no longer exists for sender=%s; using default", savedProjectID, redactEmail(sender))
		}
	}
	projects, err := s.projectRepo.List(ctx)
	if err != nil {
		return "", true, err
	}
	if len(projects) == 0 {
		return "", true, fmt.Errorf("no projects configured")
	}
	return fallbackProjectID(projects), true, nil
}

// buildEmailActionToolRuntime returns channel-specific RuntimeTools for an
// inbound email chat turn. It covers only the project-sensitive tools
// (switch_project with persistence, get_current_project). The handler's
// generic runtime supplies the remaining tools (task creation, scheduling, etc.)
// via CompositeRuntimeTools in processStreamingResponse.
func (s *EmailService) buildEmailActionToolRuntime(origin channel.Origin) *llmcontracts.RuntimeTools {
	handlers := s.emailActionHandlers(origin)
	defs := make([]llmcontracts.RuntimeToolDefinition, 0, len(handlers))
	// Emit definitions only for the handlers this runtime covers.
	allDefs := actionToolDefinitions(chatcontrol.SurfaceEmail, true)
	for _, def := range allDefs {
		if _, ok := handlers[def.Name]; ok {
			defs = append(defs, def)
		}
	}
	return &llmcontracts.RuntimeTools{
		Definitions: defs,
		Executor:    chatcontrol.BuildRuntimeToolExecutorForActions(models.ChatModeOrchestrate, chatcontrol.SurfaceEmail, handlers, runtimeActionHandlerSet(handlers)),
	}
}

func (s *EmailService) emailActionHandlers(origin channel.Origin) map[string]chatcontrol.RuntimeActionHandler {
	projectID, sender := origin.Project, origin.Sender
	handlers := buildChannelProjectActionHandlers(channelProjectActionHandlerOptions{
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
			if origin.ConnectionID != "" {
				r := s.channelMessageRouter
				if r == nil || !r.authOff || r.native == nil {
					return authz.ErrDenied
				}
				return r.native.db.SwitchEmailProject(ctx, origin, project.ID)
			}
			if s.emailAuthRepo != nil {
				ok, err := s.emailAuthRepo.IsAuthorized(ctx, project.ID, sender)
				if err != nil || !ok {
					return fmt.Errorf("email sender is not authorized to use project %q", project.Name)
				}
			}
			if s.emailSenderProjectRepo == nil {
				return fmt.Errorf("email sender project repository not configured")
			}
			return s.emailSenderProjectRepo.SetSenderProject(ctx, sender, project.ID)
		},
	})
	mergeChannelRuntimeActionHandlers(handlers, buildChannelContextModeActionHandlers(channelContextModeActionHandlerOptions{
		ChannelDisplayName: "Email",
		ProjectID:          projectID,
		ProjectRepo:        s.projectRepo,
	}))
	for name, handler := range handlers {
		handlers[name] = func(ctx context.Context, input json.RawMessage) (string, error) {
			if s.requiresVerifiedEmailIdentity() {
				return "", authz.ErrDenied
			}
			return handler(ctx, input)
		}
	}
	return handlers
}

func (s *EmailService) getConfiguredAddress(ctx context.Context) string {
	if s.settingsRepo == nil {
		return ""
	}
	v, _ := s.settingsRepo.Get(ctx, EmailSettingAddress)
	return persistence.NormalizeEmailAddress(v)
}

func isIgnoredEmailWithNormalizedSelfAddress(msg EmailInboundMessage, selfAddress string) bool {
	from := persistence.NormalizeEmailAddress(msg.FromAddress)
	if from == "" || (selfAddress != "" && from == selfAddress) {
		return true
	}
	if auto := strings.TrimSpace(strings.ToLower(msg.AutoSubmitted)); auto != "" && auto != "no" {
		return true
	}
	precedence := strings.TrimSpace(strings.ToLower(msg.Precedence))
	if precedence == "bulk" || precedence == "list" || precedence == "junk" {
		return true
	}
	if strings.TrimSpace(msg.ListUnsub) != "" {
		return true
	}
	local := from
	if idx := strings.Index(local, "@"); idx >= 0 {
		local = local[:idx]
	}
	for _, token := range []string{"no-reply", "noreply", "do-not-reply", "donotreply", "mailer-daemon"} {
		if strings.Contains(local, token) {
			return true
		}
	}
	return false
}

func BuildEmailPrompt(msg EmailInboundMessage) string {
	name := strings.TrimSpace(msg.FromName)
	from := msg.FromAddress
	if name != "" {
		from = fmt.Sprintf("%s <%s>", name, msg.FromAddress)
	}
	return fmt.Sprintf("[Email from: %s]\n[Subject: %s]\n\n%s", from, strings.TrimSpace(msg.Subject), strings.TrimSpace(msg.Body))
}

func (s *EmailService) resolveEmailSessionKey(ctx context.Context, projectID string, msg EmailInboundMessage) (string, error) {
	prefix := ""
	if p, ok := ctx.Value(mailboxKey{}).(mailboxPoll); ok {
		prefix = "mail:" + p.c.ID + ":"
	}
	if len(emailReferenceIDs(msg.References)) == 0 && s.emailTaskContextRepo != nil {
		if inReplyTo := normalizeEmailMessageID(msg.InReplyTo); inReplyTo != "" {
			sessionKey, err := s.emailTaskContextRepo.ResolveOutboundMessageSessionKey(ctx, projectID, msg.FromAddress, inReplyTo)
			if err != nil {
				return "", err
			}
			if prefix == "" && sessionKey != "" && !strings.HasPrefix(sessionKey, "mail:") || strings.HasPrefix(sessionKey, prefix+"email:") {
				return sessionKey, nil
			}
		}
	}
	return prefix + EmailSessionKey(msg.FromAddress, msg.MessageID, msg.References, msg.InReplyTo, msg.Subject), nil
}

func EmailSessionKey(sender, messageID, references, inReplyTo, subject string) string {
	sender = persistence.NormalizeEmailAddress(sender)
	var root string
	if ids := emailReferenceIDs(references); len(ids) > 0 {
		root = ids[0]
	}
	if root == "" {
		root = normalizeEmailMessageID(inReplyTo)
	}
	if root == "" {
		root = normalizeEmailMessageID(messageID)
	}
	if root != "" {
		return "email:" + sender + ":" + root
	}
	h := sha256.Sum256([]byte(strings.TrimSpace(strings.ToLower(subject))))
	return "email:" + sender + ":" + hex.EncodeToString(h[:8])
}

func filterEmailChatHistory(history []models.Execution, currentExecID string) []models.Execution {
	filtered := make([]models.Execution, 0, len(history))
	for _, exec := range history {
		if exec.ID != currentExecID {
			filtered = append(filtered, exec)
		}
	}
	return filtered
}

func (s *EmailService) IsSendResponsesEnabled(ctx context.Context) bool {
	cfg, _ := s.loadConfig(ctx)
	return cfg.SendResponses
}

func (s *EmailService) SendTaskCompletionToThread(ctx context.Context, to, inboundMessageID, references, subject, taskTitle, output, errMsg string) {
	cfg, err := s.loadConfig(ctx)
	if err != nil || !cfg.SendResponses || strings.TrimSpace(to) == "" {
		return
	}
	body := buildEmailCompletionBody(taskTitle, output, errMsg)
	if err := s.sendReply(ctx, cfg, to, subject, body, inboundMessageID, appendEmailReference(references, inboundMessageID), "", ""); err != nil {
		applog.Infof("[email] send thread reply failed: %v", err)
	}
}

func (s *EmailService) SendChatResponse(ctx context.Context, task models.Task, output, errMsg string) {
	if !s.channelMessageRouter.LegacyAllowed(ctx, task.ProjectID, "email") {
		return
	}
	if s.emailTaskContextRepo == nil {
		return
	}
	cfg, err := s.loadConfig(ctx)
	if err != nil || !cfg.SendResponses {
		return
	}
	etc, err := s.emailTaskContextRepo.GetByTaskID(ctx, task.ID)
	if err != nil || etc == nil {
		return
	}
	body := buildEmailChatBody(output, errMsg)
	if err := s.sendReply(ctx, cfg, etc.EmailFrom, etc.EmailSubject, body, etc.EmailMessageID, appendEmailReference(etc.EmailReferences, etc.EmailMessageID), task.ProjectID, etc.EmailSessionKey); err != nil {
		applog.Infof("[email] send chat response failed task=%s: %v", task.ID, err)
	}
}

func (s *EmailService) SendTaskCompletionNotification(ctx context.Context, task models.Task, output, errMsg string) {
	if !s.channelMessageRouter.LegacyAllowed(ctx, task.ProjectID, "email") {
		return
	}
	if task.CreatedVia != models.TaskOriginEmail && task.ID != "" && s.taskRepo != nil {
		if loaded, err := s.taskRepo.GetByID(ctx, task.ID); err == nil && loaded != nil {
			task = *loaded
		}
	}
	if task.CreatedVia != models.TaskOriginEmail || task.Category == models.CategoryChat || s.emailTaskContextRepo == nil {
		return
	}
	cfg, err := s.loadConfig(ctx)
	if err != nil || !cfg.SendResponses {
		return
	}
	etc, err := s.emailTaskContextRepo.GetByTaskID(ctx, task.ID)
	if err != nil || etc == nil {
		return
	}
	body := buildEmailCompletionBody(task.Title, output, errMsg)
	if err := s.sendReply(ctx, cfg, etc.EmailFrom, etc.EmailSubject, body, etc.EmailMessageID, appendEmailReference(etc.EmailReferences, etc.EmailMessageID), task.ProjectID, etc.EmailSessionKey); err != nil {
		applog.Infof("[email] send task notification failed task=%s: %v", task.ID, err)
	}
}

func (s *EmailService) sendReply(ctx context.Context, cfg EmailRuntimeConfig, to, subject, body, inReplyTo, references, projectID, sessionKey string) error {
	if !cfg.Configured() || containsEmailHeaderControl(subject) {
		return channel.ErrUnavailable
	}
	messageID, err := generateOutboundEmailMessageID(cfg.Address)
	if err != nil {
		return err
	}
	if err := s.sendMail(ctx, cfg, to, replySubject(subject), body, messageID, inReplyTo, references); err != nil {
		return err
	}
	if s.emailTaskContextRepo != nil && strings.TrimSpace(projectID) != "" && strings.TrimSpace(sessionKey) != "" {
		if err := s.emailTaskContextRepo.RecordOutboundMessageRef(ctx, projectID, to, messageID, sessionKey); err != nil {
			applog.Infof("[email] record outbound reply reference failed: %v", err)
		}
	}
	return nil
}

func (s *EmailService) SendOutboundMessage(ctx context.Context, to, subject, body string) SendMessageResult {
	if !s.channelMessageRouter.permitsSingletonSend(ctx, "email") {
		return beforeSendError("channel authorization required")
	}
	addr, err := netmail.ParseAddress(strings.TrimSpace(to))
	if err != nil || addr == nil || strings.TrimSpace(addr.Address) == "" {
		return SendMessageResult{SafeToRetry: true, Platform: "email", Error: "invalid email recipient"}
	}
	to = persistence.NormalizeEmailAddress(addr.Address)
	if strings.TrimSpace(body) == "" {
		return SendMessageResult{SafeToRetry: true, Platform: "email", Target: "email:" + to, Error: "message is required"}
	}
	cfg, err := s.loadConfig(ctx)
	if err != nil {
		return SendMessageResult{SafeToRetry: true, Platform: "email", Target: "email:" + to, Error: err.Error()}
	}
	if !cfg.Configured() {
		return SendMessageResult{SafeToRetry: true, Platform: "email", Target: "email:" + to, Error: "email channel is not fully configured"}
	}
	if err := s.sendMail(ctx, cfg, to, defaultOutboundEmailSubject(subject), body, "", "", ""); err != nil {
		return SendMessageResult{OK: false, Platform: "email", Target: "email:" + to, Error: err.Error()}
	}
	return SendMessageResult{OK: true, Platform: "email", Target: "email:" + to}
}

func buildEmailCompletionBody(taskTitle, output, errMsg string) string {
	if errMsg != "" {
		return fmt.Sprintf("Task failed: %s\n\n%s", taskTitle, util.Truncate(errMsg, 1000))
	}
	cleaned := llmoutput.CleanChatOutputForDisplay(output)
	if cleaned == "" {
		cleaned = "(No output)"
	}
	return fmt.Sprintf("Task completed: %s\n\n%s", taskTitle, util.Truncate(cleaned, 8000))
}

func buildEmailChatBody(output, errMsg string) string {
	if errMsg != "" {
		return "Error: " + util.Truncate(errMsg, 1000)
	}
	cleaned := llmoutput.CleanChatOutputForDisplay(output)
	if cleaned == "" {
		return "(No output)"
	}
	return util.Truncate(cleaned, 8000)
}

func defaultOutboundEmailSubject(subject string) string {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		return "OpenVibely"
	}
	return subject
}

func replySubject(subject string) string {
	subject = strings.TrimSpace(subject)
	if subject == "" {
		subject = "OpenVibely response"
	}
	if strings.HasPrefix(strings.ToLower(subject), "re:") {
		return subject
	}
	return "Re: " + subject
}

func appendEmailReference(references, messageID string) string {
	ids := emailReferenceIDs(references)
	if messageID = normalizeEmailMessageID(messageID); messageID != "" && !containsEmailMessageID(ids, messageID) {
		ids = append(ids, messageID)
	}
	return strings.Join(boundEmailReferenceIDs(ids), " ")
}

func normalizeEmailMessageID(value string) string {
	ids := emailReferenceIDs(value)
	if len(ids) == 0 {
		return ""
	}
	return ids[len(ids)-1]
}

func emailReferenceIDs(value string) []string {
	if containsEmailHeaderControl(value) {
		return nil
	}
	var ids []string
	for {
		start := strings.IndexByte(value, '<')
		if start < 0 {
			break
		}
		end := strings.IndexByte(value[start:], '>')
		if end < 0 {
			break
		}
		end += start
		candidate := value[start : end+1]
		if validEmailMessageID(candidate) && !containsEmailMessageID(ids, candidate) {
			ids = append(ids, candidate)
		}
		value = value[end+1:]
	}
	return ids
}

func containsEmailHeaderControl(value string) bool {
	for _, r := range value {
		if r < 32 || r == 127 {
			return true
		}
	}
	return false
}

func validEmailMessageID(value string) bool {
	if len(value) < 3 || len(value) > emailMaxMessageIDLength || value[0] != '<' || value[len(value)-1] != '>' || containsEmailHeaderControl(value) {
		return false
	}
	for _, r := range value {
		if r < 33 || r > 126 {
			return false
		}
	}
	address, err := netmail.ParseAddress(value)
	return err == nil && address != nil && address.Name == "" && address.Address != ""
}

func containsEmailMessageID(ids []string, messageID string) bool {
	for _, id := range ids {
		if id == messageID {
			return true
		}
	}
	return false
}

func boundEmailReferenceIDs(ids []string) []string {
	if len(ids) <= emailMaxReferenceIDs && joinedEmailReferenceLength(ids) <= emailMaxReferencesLength {
		return ids
	}
	if len(ids) == 0 {
		return nil
	}

	root := ids[0]
	suffix := make([]string, 0, emailMaxReferenceIDs-1)
	length := len(root)
	for i := len(ids) - 1; i > 0 && len(suffix) < emailMaxReferenceIDs-1; i-- {
		id := ids[i]
		if length+1+len(id) > emailMaxReferencesLength {
			continue
		}
		suffix = append(suffix, id)
		length += 1 + len(id)
	}
	for left, right := 0, len(suffix)-1; left < right; left, right = left+1, right-1 {
		suffix[left], suffix[right] = suffix[right], suffix[left]
	}
	return append([]string{root}, suffix...)
}

func joinedEmailReferenceLength(ids []string) int {
	length := 0
	for i, id := range ids {
		if i > 0 {
			length++
		}
		length += len(id)
	}
	return length
}

func generateOutboundEmailMessageID(from string) (string, error) {
	domain := "openvibely.local"
	if addr, err := netmail.ParseAddress(strings.TrimSpace(from)); err == nil && addr != nil {
		if parts := strings.Split(addr.Address, "@"); len(parts) == 2 {
			cleaned := sanitizeEmailMessageIDDomain(parts[1])
			if cleaned != "" {
				domain = cleaned
			}
		}
	}
	var randomBytes [12]byte
	if _, err := rand.Read(randomBytes[:]); err != nil {
		return "", fmt.Errorf("generating outbound email message id: %w", err)
	}
	messageID := fmt.Sprintf("<openvibely.%d.%s@%s>", time.Now().UnixNano(), hex.EncodeToString(randomBytes[:]), domain)
	if !validEmailMessageID(messageID) {
		return "", fmt.Errorf("generated invalid outbound email message id")
	}
	return messageID, nil
}

func sanitizeEmailMessageIDDomain(domain string) string {
	domain = strings.TrimSpace(strings.ToLower(domain))
	var b strings.Builder
	for _, r := range domain {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '.' || r == '-' {
			b.WriteRune(r)
		}
	}
	domain = strings.Trim(b.String(), ".-")
	if domain == "" {
		return ""
	}
	return domain
}

func defaultEmailSendMail(ctx context.Context, cfg EmailRuntimeConfig, to, subject, body, messageID, inReplyTo, references string) error {
	var buf bytes.Buffer
	from := mailAddress(cfg.Address)
	toAddr := mailAddress(to)
	headers := map[string]string{"From": from.String(), "To": toAddr.String(), "Subject": mime.QEncoding.Encode("utf-8", subject), "MIME-Version": "1.0", "Content-Type": `text/plain; charset="utf-8"`, "Content-Transfer-Encoding": "8bit"}
	for _, key := range []string{"From", "To", "Subject", "MIME-Version", "Content-Type", "Content-Transfer-Encoding"} {
		if v := headers[key]; v != "" {
			fmt.Fprintf(&buf, "%s: %s\r\n", key, v)
		}
	}
	if messageID = normalizeEmailMessageID(messageID); messageID != "" {
		writeFoldedEmailMessageIDHeader(&buf, "Message-ID", []string{messageID})
	}
	if inReplyTo = normalizeEmailMessageID(inReplyTo); inReplyTo != "" {
		writeFoldedEmailMessageIDHeader(&buf, "In-Reply-To", []string{inReplyTo})
	}
	if referenceIDs := boundEmailReferenceIDs(emailReferenceIDs(references)); len(referenceIDs) > 0 {
		writeFoldedEmailMessageIDHeader(&buf, "References", referenceIDs)
	}
	buf.WriteString("\r\n")
	buf.WriteString(body)
	addr := fmt.Sprintf("%s:%d", cfg.SMTPHost, cfg.SMTPPort)
	auth := smtp.PlainAuth("", cfg.Address, cfg.Password, cfg.SMTPHost)
	return smtp.SendMail(addr, auth, cfg.Address, []string{to}, buf.Bytes())
}

func writeFoldedEmailMessageIDHeader(buf *bytes.Buffer, name string, ids []string) {
	if len(ids) == 0 {
		return
	}
	lineLength := len(name) + len(": ")
	fmt.Fprintf(buf, "%s: %s", name, ids[0])
	lineLength += len(ids[0])
	for _, id := range ids[1:] {
		if lineLength+1+len(id)+len("\r\n") > emailPreferredHeaderLength {
			buf.WriteString("\r\n ")
			buf.WriteString(id)
			lineLength = 1 + len(id)
			continue
		}
		buf.WriteByte(' ')
		buf.WriteString(id)
		lineLength += 1 + len(id)
	}
	buf.WriteString("\r\n")
}

func mailAddress(address string) *netmail.Address {
	return &netmail.Address{Address: strings.TrimSpace(address)}
}

func redactEmail(email string) string {
	email = persistence.NormalizeEmailAddress(email)
	at := strings.Index(email, "@")
	if at <= 1 {
		return "[redacted]"
	}
	return email[:1] + "***" + email[at:]
}

// An external sender allowlist does not establish an application identity.
func (s *EmailService) requiresVerifiedEmailIdentity() bool {
	return s.workerSvc != nil && s.workerSvc.runOrganizations != nil && !s.workerSvc.runAuthOff
}
