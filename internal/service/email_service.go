package service

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	netmail "net/mail"
	"net/smtp"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap"
	imapclient "github.com/emersion/go-imap/client"
	_ "github.com/emersion/go-message/charset" // registers decoders for common non-UTF-8 charsets
	messagemail "github.com/emersion/go-message/mail"
	"github.com/emersion/go-msgauth/dkim"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/chatcontrol"
	"github.com/openvibely/openvibely/internal/events"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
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

	emailIMAPTimeout        = 15 * time.Second
	emailIMAPCommandTimeout = 30 * time.Second
	emailProcessTimeout     = 5 * time.Minute
	emailChatHistoryLimit   = 50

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
	Accounts   []EmailAccountStatus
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
	emailLookupTXT func(context.Context, string) ([]string, error)
	localServiceGate
	resolveFixtureProject      func(context.Context, string) (string, bool, error)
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

	emailTaskContextRepo     persistence.EmailTaskContextStore
	alertSvc                 *AlertService
	emailInboundReceiptStore emailInboundReceiptStore

	threadInputRepo          persistence.ThreadInputStore
	agentRepo                persistence.AgentStore
	chatBroadcaster          *events.ChatBroadcaster
	executionStreamHub       *events.ExecutionStreamHub
	queuedTurnPromoter       func(projectID string)
	channelChatRunner        ChannelChatRunner
	channelMessageRouter     *ChannelMessageRouter
	chatAttachmentRepo       persistence.ChatAttachmentStore
	uploadsDir               string
	connectIMAP              func(ctx context.Context, cfg EmailRuntimeConfig) (emailIMAPClient, error)
	verifySMTP               func(context.Context, EmailRuntimeConfig) error
	sendMail                 func(ctx context.Context, cfg EmailRuntimeConfig, to, subject, body, messageID, inReplyTo, references string) error
	processIncomingMessageFn func(context.Context, EmailInboundMessage) bool
	parseIMAPMessageFn       func(*imap.Message, *imap.BodySectionName, bool) (EmailInboundMessage, error)
}

type EmailRuntimeConfig struct {
	InboxGeneration         string `json:",omitempty"`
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
	verified      bool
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

func NewEmailService(projectRepo persistence.ProjectStore, llmConfigRepo persistence.LLMConfigStore, taskRepo persistence.TaskStore, execRepo persistence.ExecutionStore, scheduleRepo persistence.ScheduleStore, taskSvc *TaskService, llmSvc *LLMService, workerSvc *WorkerService, emailTaskContextRepo persistence.EmailTaskContextStore) *EmailService {
	s := &EmailService{

		projectRepo:   projectRepo,
		llmConfigRepo: llmConfigRepo,
		taskRepo:      taskRepo,
		execRepo:      execRepo,
		scheduleRepo:  scheduleRepo,
		taskSvc:       taskSvc,
		llmSvc:        llmSvc,
		workerSvc:     workerSvc,

		emailTaskContextRepo: emailTaskContextRepo,
	}
	s.connectIMAP = defaultEmailIMAPConnect
	s.sendMail = defaultEmailSendMail
	s.verifySMTP = func(ctx context.Context, cfg EmailRuntimeConfig) error {
		return sendEmailSMTP(ctx, cfg, "", nil, 15*time.Second, 30*time.Second)
	}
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
func (s *EmailService) SetAlertService(svc *AlertService) { s.alertSvc = svc }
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

func (cfg EmailRuntimeConfig) Configured() bool {
	return strings.TrimSpace(cfg.Address) != "" && strings.TrimSpace(cfg.Password) != "" && strings.TrimSpace(cfg.IMAPHost) != "" && strings.TrimSpace(cfg.SMTPHost) != ""
}

// Remember the first unread snapshot across automatic reconnects. A failed
// STORE must never extend the snapshot to mail that arrived during a retry.
type mailboxStartup struct {
	generation string
	validity   uint32
	pending    []uint32
}

// The manager serializes attempts for each connection. Drop the snapshot on
// success, retaining only the generation until polling stops.
func (n *NativeAccounts) markStartupMail(ctx context.Context, p mailboxPoll, generation string, client emailIMAPClient, validity uint32, unread []uint32) (bool, error) {
	if p.lease == "" || ctx.Err() != nil {
		return true, channel.ErrConflict
	}
	v, _ := n.mailStarts.Load(p.c.ID)
	if old, found := v.(mailboxStartup); found && old.generation == generation {
		if len(old.pending) == 0 {
			return false, nil
		}
		if old.validity != validity {
			return true, channel.ErrTerminal
		}
		unread = old.pending
	}
	state := mailboxStartup{generation: generation, validity: validity, pending: unread}
	if len(unread) > 0 {
		for _, uid := range unread {
			if uid == 0 {
				return true, channel.ErrTerminal
			}
		}
		// Bound the command size even when the unread UIDs are sparse.
		for len(state.pending) > 0 {
			n.mailStarts.Store(p.c.ID, state)
			if err := n.db.Renew(ctx, p.c, p.lease); err != nil {
				return true, err
			}
			batch := min(len(state.pending), 500)
			if err := storeSeen(client, state.pending[:batch]); err != nil {
				return true, err
			}
			state.pending = state.pending[batch:]
		}
	}
	state.pending = nil
	n.mailStarts.Store(p.c.ID, state)
	return true, nil
}

type emailPollStatus struct{ verificationDelayed bool }

func (s *EmailService) pollOnce(ctx context.Context, cfg EmailRuntimeConfig) error {
	return s.pollInbox(ctx, cfg, &emailPollStatus{})
}

func (s *EmailService) pollInbox(ctx context.Context, cfg EmailRuntimeConfig, status *emailPollStatus) error {
	if _, ok := ctx.Value(mailboxKey{}).(mailboxPoll); s.channelMessageRouter != nil && !ok {
		return channel.ErrUnavailable
	}
	if ctx.Err() != nil {
		return channel.ErrUnavailable
	}
	if s.requiresVerifiedEmailIdentity() && (s.channelMessageRouter == nil || s.channelMessageRouter.authOff || s.channelMessageRouter.native == nil) {
		return channel.ErrUnavailable
	}
	client, err := s.connectIMAP(ctx, cfg)
	if err != nil {
		applog.Infof("[email] IMAP connection failed: %v", err)
		return err
	}
	defer logoutEmailIMAP(ctx, client)
	stop := context.AfterFunc(ctx, func() { terminateEmailIMAPClient(client) })
	defer stop()
	if ctx.Err() != nil {
		return channel.ErrUnavailable
	}
	mailbox, err := client.Select("INBOX", false)
	if err != nil {
		applog.Infof("[email] select inbox failed: %v", err)
		return err
	}
	if ctx.Err() != nil {
		return channel.ErrUnavailable
	}
	uids, err := client.UidSearch(unseenCriteria())
	if err != nil {
		applog.Infof("[email] search unread failed: %v", err)
		return err
	}
	if p, managed := ctx.Value(mailboxKey{}).(mailboxPoll); managed && cfg.MarkExistingSeenOnStart {
		if startup, err := s.channelMessageRouter.native.markStartupMail(ctx, p, cfg.InboxGeneration, client, mailbox.UidValidity, uids); startup {
			return err
		}
	}
	if len(uids) == 0 {
		return ctx.Err()
	}
	if ctx.Err() != nil {
		return channel.ErrUnavailable
	}
	metadata, err := fetchEmailMessageMetadata(client, uids)
	if err != nil {
		applog.Infof("[email] fetch message metadata failed: %v", err)
		return err
	}
	if ctx.Err() != nil {
		return channel.ErrUnavailable
	}

	// Use the connection snapshot for the entire poll.
	mailboxIdentity := emailMailboxIdentity(cfg)
	p, managed := ctx.Value(mailboxKey{}).(mailboxPoll)
	if managed {
		mailboxIdentity = "mail:" + p.c.ID + cfg.InboxGeneration
	}
	selfAddress := persistence.NormalizeEmailAddress(cfg.Address)
	acknowledgementSet, unresolved, pollErr := s.filterEmailReceiptCandidates(ctx, mailboxIdentity, mailbox.UidValidity, metadata)
	if ctx.Err() != nil {
		return channel.ErrUnavailable
	}

	if managed && len(unresolved) > 0 {
		allowed, err := s.admitMailboxHeaders(ctx, p, mailboxIdentity, unresolved, acknowledgementSet)
		if err != nil {
			return err
		}
		unresolved = allowed
	}
	if len(unresolved) > 0 {
		uids := make([]uint32, 0, len(unresolved))
		for _, candidate := range unresolved {
			uids = append(uids, candidate.UID)
		}
		messages, err := s.fetchEmailMessages(ctx, client, uids, cfg.SkipAttachments, status)
		if err != nil {
			applog.Infof("[email] fetch messages failed: %v", err)
			pollErr = err
		} else {
			if ctx.Err() != nil {
				return channel.ErrUnavailable
			}
			messagesByUID := make(map[uint32]fetchedEmailMessage, len(messages))
			for _, fetched := range messages {
				messagesByUID[fetched.UID] = fetched
			}
			for _, candidate := range unresolved {
				if ctx.Err() != nil {
					return channel.ErrUnavailable
				}
				fetched, ok := messagesByUID[candidate.UID]
				if !ok || fetched.UID != candidate.UID || (managed && fetched.Message.FromAddress != candidate.Sender) {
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
						pollErr = err
						continue
					}
					if received {
						acknowledgementSet[fetched.UID] = struct{}{}
						continue
					}
				}
				result := emailIncomingProcessResult{}
				if managed {
					for _, o := range candidate.destinations {
						destCtx := context.WithValue(ctx, mailDestinationKey{}, o)
						outcome := s.processIncomingMessageWithNormalizedSelfAddress(destCtx, fetched.Message, mailboxIdentity, cfg.InboxGeneration+messageKey, selfAddress)
						rejection := taskRouteRejection(outcome.taskRouteErr)
						switch {
						case outcome.denied || rejection != "":
							// Stop retrying only this destination. Leave the message unread
							// if no project accepted it, as for other ignored mail.
							key := candidate.projectKey(o.Project, true)
							// Missing models already have one alert per rule.
							if rejection != "" && !errors.Is(outcome.taskRouteErr, ErrRouteModelUnavailable) {
								s.reportEmailTaskRejection(ctx, o, candidate.UID, mailboxIdentity, key, rejection)
							}
							if err := s.emailInboundReceiptStore.Record(ctx, mailboxIdentity, key); err != nil {
								return err
							}
						case outcome.handled:
							if err := s.emailInboundReceiptStore.Record(ctx, mailboxIdentity, candidate.projectKey(o.Project, false)); err != nil {
								return err
							}
							candidate.delivered = true
						default:
							candidate.pending = true
						}
					}
					if candidate.pending {
						continue
					}
					result.handled = candidate.delivered
					result.denied = !candidate.delivered
				} else if s.processIncomingMessageFn != nil {
					result.handled = s.processIncomingMessageFn(ctx, fetched.Message)
				} else {
					result = s.processIncomingMessageWithNormalizedSelfAddress(ctx, fetched.Message, mailboxIdentity, cfg.InboxGeneration+messageKey, selfAddress)
				}
				if result.denied {
					if err := s.emailInboundReceiptStore.Record(ctx, mailboxIdentity, candidate.ignoredKey()); err != nil {
						return err
					}
					continue
				}
				if result.handled && s.emailInboundReceiptStore != nil && !result.receiptRecorded {
					if err := s.emailInboundReceiptStore.Record(ctx, mailboxIdentity, messageKey); err != nil {
						applog.Infof("[email] record receipt for message UID %d failed: %v", fetched.UID, err)
						pollErr = err
					}
				}
				if !result.handled {
					continue
				}
				acknowledgementSet[fetched.UID] = struct{}{}
			}
		}
	}
	if ctx.Err() != nil {
		return channel.ErrUnavailable
	}
	acknowledgementUIDs := make([]uint32, 0, len(acknowledgementSet))
	for _, meta := range metadata {
		if _, ok := acknowledgementSet[meta.UID]; ok {
			acknowledgementUIDs = append(acknowledgementUIDs, meta.UID)
		}
	}
	if len(acknowledgementUIDs) > 0 {
		if err := storeSeen(client, acknowledgementUIDs); err != nil {
			applog.Infof("[email] mark %d handled messages seen failed: %v", len(acknowledgementUIDs), err)
			return err
		}
	}
	return pollErr
}

func (s *EmailService) reportEmailTaskRejection(ctx context.Context, o channel.Origin, uid uint32, mailbox, key, reason string) {
	// Only use the shared classifier's safe reason. The receipt contains the
	// sender and Message-ID, so use its digest for deduplication across retries.
	applog.Infof("[email] task rejected connection=%s project=%s uid=%d reason=%s", o.ConnectionID, o.Project, uid, reason)
	if s.alertSvc == nil {
		return
	}
	alert := &models.Alert{
		ProjectID: o.Project, Type: models.AlertCustom, Severity: models.SeverityError,
		Source: "email", Title: "Email task creation rejected",
		Message:        fmt.Sprintf("OpenVibely could not create a task from email UID %d (%s). Check the agent in Channels → Routing and the sender’s Run as permissions. After correcting the problem, send a new email to try again.", uid, reason),
		IdempotencyKey: fmt.Sprintf("email-task-rejection:%x", sha256.Sum256([]byte(mailbox+"\x00"+key))),
	}
	if err := s.alertSvc.Create(ctx, alert); err != nil {
		applog.Infof("[email] could not save rejection alert connection=%s project=%s uid=%d: %v", o.ConnectionID, o.Project, uid, err)
	}
}

// Normal receipts cause IMAP acknowledgement. Ignored receipts must leave mail unread.
// Include the sender so a denied sender cannot reserve another sender's Message-ID.
func (c emailMessageCandidate) ignoredKey() string {
	return "ignored:" + c.Sender + "\x00" + c.MessageKey
}

func (c emailMessageCandidate) projectKey(project string, denied bool) string {
	prefix := "delivered:"
	if denied {
		prefix = "denied:"
	}
	return prefix + project + "\x00" + c.ignoredKey()
}

// Fetch a body once if any destination needs it. A transient failure holds
// the IMAP acknowledgement without blocking the other projects' handoffs.
func (s *EmailService) admitMailboxHeaders(ctx context.Context, p mailboxPoll, identity string, candidates []emailMessageCandidate, ack map[uint32]struct{}) ([]emailMessageCandidate, error) {
	if s.emailInboundReceiptStore == nil || s.channelMessageRouter == nil {
		return nil, channel.ErrUnavailable
	}
	inventory := ctx
	if s.requiresVerifiedEmailIdentity() {
		inventory = persistence.WithMaintenanceOrg(ctx, p.c.OwnerID)
	} else {
		var err error
		ctx, err = channelCredentialPrincipalContext(ctx, s.workerSvc)
		if err != nil {
			return nil, err
		}
		inventory = ctx
	}
	origins, err := s.channelMessageRouter.connections.InboundAssignments(inventory, p.c.ID, "")
	if err != nil || len(origins) == 0 {
		return nil, err
	}
	keys := make([]string, 0, 2*len(candidates)*len(origins))
	for _, c := range candidates {
		for _, o := range origins {
			keys = append(keys, c.projectKey(o.Project, true), c.projectKey(o.Project, false))
		}
	}
	receipts, failed := s.emailInboundReceiptPresence(ctx, identity, keys)
	if len(failed) > 0 {
		return nil, channel.ErrUnavailable
	}
	// Email has one route per assignment. Check it once per batch so an Off
	// route can be ignored without downloading the message or attachments.
	routes, routed := s.channelMessageRouter.connections.(projectChannels)
	routeOff := make(map[string]bool, len(origins))
	if routed {
		for _, o := range origins {
			rule, _, err := routes.IncomingRule(inventory, o)
			if err == nil {
				routeOff[o.Project] = rule.Destination == "off"
			}
		}
	}
	allowed := candidates[:0]
	for _, c := range candidates {
		if c.MessageKey == "" {
			continue
		}
		for _, o := range origins {
			if _, ok := receipts[c.projectKey(o.Project, true)]; ok {
				continue
			}
			if _, ok := receipts[c.projectKey(o.Project, false)]; ok {
				c.delivered = true
				continue
			}
			off, known := routeOff[o.Project]
			if routed && !known {
				c.pending = true
				continue
			}
			var err error
			if !off && s.requiresVerifiedEmailIdentity() {
				var actor context.Context
				actor, err = s.emailActor(ctx, o, c.Sender)
				if err == nil {
					principal, _ := models.PrincipalFromContext(actor)
					o.Principal = principal.UserID
				}
			} else if !off {
				_, err = s.mailEvent(context.WithValue(ctx, mailDestinationKey{}, o), p, EmailInboundMessage{FromAddress: c.Sender}, c.MessageKey)
			}
			switch {
			case off || errors.Is(err, channel.ErrEmailSenderDenied):
				if err := s.emailInboundReceiptStore.Record(ctx, identity, c.projectKey(o.Project, true)); err != nil {
					return nil, err
				}
			case err == nil:
				c.destinations = append(c.destinations, o)
			default:
				c.pending = true
			}
		}
		switch {
		case len(c.destinations) > 0:
			allowed = append(allowed, c)
		case c.pending:
			continue
		case c.delivered:
			if err := s.emailInboundReceiptStore.Record(ctx, identity, c.MessageKey); err != nil {
				return nil, err
			}
			ack[c.UID] = struct{}{}
		default:
			if err := s.emailInboundReceiptStore.Record(ctx, identity, c.ignoredKey()); err != nil {
				return nil, err
			}
		}
	}
	return allowed, nil
}

func (s *EmailService) filterEmailReceiptCandidates(ctx context.Context, mailboxAddress string, uidValidity uint32, metadata []emailMessageMetadata) (map[uint32]struct{}, []emailMessageCandidate, error) {
	_, managed := ctx.Value(mailboxKey{}).(mailboxPoll)
	acknowledgementSet := make(map[uint32]struct{}, len(metadata))
	metadataCandidates := make([]emailMessageCandidate, 0, len(metadata))
	stableKeys := make([]string, 0, len(metadata))
	seenStableKeys := make(map[string]struct{}, len(metadata))
	for _, meta := range metadata {
		messageKey, stable := emailInboundMessageKey(EmailInboundMessage{MessageID: meta.MessageID}, uidValidity, meta.UID)
		candidate := emailMessageCandidate{UID: meta.UID, MessageKey: messageKey, Sender: meta.Sender}
		metadataCandidates = append(metadataCandidates, candidate)
		if stable {
			if _, seen := seenStableKeys[messageKey]; !seen {
				seenStableKeys[messageKey] = struct{}{}
				stableKeys = append(stableKeys, messageKey)
			}
			if managed {
				stableKeys = append(stableKeys, candidate.ignoredKey())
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
			if managed {
				key := candidate.ignoredKey()
				if _, ignored := receivedKeys[key]; ignored {
					continue
				}
				if _, failed := failedReceiptKeys[key]; failed {
					continue
				}
			}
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
	if len(failedReceiptKeys) > 0 {
		return acknowledgementSet, unresolved, channel.ErrUnavailable
	}
	return acknowledgementSet, unresolved, nil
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
	return connectEmailIMAP(ctx, cfg, &tls.Config{ServerName: cfg.IMAPHost}, emailIMAPTimeout, emailIMAPTimeout)
}

func connectEmailIMAP(ctx context.Context, cfg EmailRuntimeConfig, config *tls.Config, connectTimeout, loginTimeout time.Duration) (emailIMAPClient, error) {
	connectCtx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	dialer := tls.Dialer{Config: config}
	conn, err := dialer.DialContext(connectCtx, "tcp", net.JoinHostPort(cfg.IMAPHost, strconv.Itoa(cfg.IMAPPort)))
	if err != nil {
		return nil, fmt.Errorf("connect IMAP: %w", err)
	}
	// New reads the greeting and may request capabilities. IMAP commands can
	// clear socket deadlines, so interrupt blocked reads by closing the transport.
	closeConn := func() { _ = conn.(*tls.Conn).NetConn().Close() }
	stop := context.AfterFunc(connectCtx, closeConn)
	client, err := imapclient.New(conn)
	stop()
	if connectCtx.Err() != nil {
		closeConn()
		return nil, connectCtx.Err()
	}
	if err != nil {
		closeConn()
		return nil, fmt.Errorf("connect IMAP: %w", err)
	}

	loginCtx, cancelLogin := context.WithTimeout(ctx, loginTimeout)
	defer cancelLogin()
	stop = context.AfterFunc(loginCtx, closeConn)
	err = client.Login(cfg.Address, cfg.Password)
	stop()
	if loginCtx.Err() != nil {
		closeConn()
		return nil, loginCtx.Err()
	}
	if err != nil {
		closeConn()
		if manualConnectionTest(ctx) {
			// Keep the original rejection until the test can distinguish throttling from a bad password.
			return nil, err
		}
		return nil, emailLoginError(err)
	}
	client.Timeout = emailIMAPCommandTimeout
	return &emailIMAPSession{Client: client, conn: conn}, nil
}

type emailIMAPSession struct {
	*imapclient.Client
	conn net.Conn
}

func (s *emailIMAPSession) UidFetch(set *imap.SeqSet, items []imap.FetchItem, ch chan *imap.Message) error {
	// go-imap leaves its command deadline on the socket. Local receipt checks
	// and message processing between FETCH and the next command can take longer.
	defer s.conn.SetDeadline(time.Time{})
	return s.Client.UidFetch(set, items, ch)
}

func (s *emailIMAPSession) Logout() error {
	// A read timeout can stop the IMAP reader without closing the socket.
	defer s.Terminate()
	return s.Client.Logout()
}

func logoutEmailIMAP(ctx context.Context, client emailIMAPClient) {
	// A stalled LOGOUT must not hold up a credential test or listener restart.
	ctx, cancel := context.WithTimeout(ctx, emailIMAPTimeout)
	defer cancel()
	stop := context.AfterFunc(ctx, func() { terminateEmailIMAPClient(client) })
	defer stop()
	_ = client.Logout()
}

// go-imap v1 returns the server's LOGIN text as an untyped error. Only
// explicit credential rejections should stop retries. Never show the raw text.
func emailLoginError(err error) error {
	text := strings.ToLower(err.Error())
	for _, rejection := range []string{"authenticationfailed", "authentication failed", "invalid credentials", "invalid login", "login failed", "incorrect password", "invalid password", "username and password not accepted"} {
		if strings.Contains(text, rejection) {
			return channel.ErrAuthentication
		}
	}
	return fmt.Errorf("login IMAP: %w", err)
}

type emailMessageMetadata struct {
	Sender    string
	UID       uint32
	MessageID string
}

type emailMessageCandidate struct {
	destinations       []channel.Origin
	delivered, pending bool
	Sender             string
	UID                uint32
	MessageKey         string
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
			Fields:    []string{"Message-ID", "From"},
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
		header, err := parseIMAPMessage(msg, section, true)
		if err != nil {
			header.FromAddress = ""
		}
		byUID[msg.Uid] = emailMessageMetadata{UID: msg.Uid, MessageID: header.MessageID, Sender: header.FromAddress}
	}

	metadata := make([]emailMessageMetadata, 0, len(uids))
	for _, uid := range uids {
		if meta, ok := byUID[uid]; ok {
			metadata = append(metadata, meta)
		}
	}
	return metadata, nil
}

func (s *EmailService) fetchEmailMessages(ctx context.Context, client emailIMAPClient, uids []uint32, skipAttachments bool, status *emailPollStatus) ([]fetchedEmailMessage, error) {
	if s.requiresVerifiedEmailIdentity() {
		return fetchEmailMessagesWithParser(client, uids, skipAttachments, func(msg *imap.Message, section *imap.BodySectionName, skip bool) (EmailInboundMessage, error) {
			in, err := s.parseSignedEmail(ctx, msg, section, skip)
			if dkim.IsTempFail(err) {
				status.verificationDelayed = true
			}
			return in, err
		})
	}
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
		if section.Specifier == imap.HeaderSpecifier {
			return inbound, nil
		}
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
	taskRouteErr    error
	denied          bool
	handled         bool
	receiptRecorded bool
}

func (s *EmailService) processIncomingMessageWithNormalizedSelfAddress(ctx context.Context, msg EmailInboundMessage, mailboxIdentity, messageKey, selfAddress string) emailIncomingProcessResult {
	if s.requiresVerifiedEmailIdentity() {
		o, ok := ctx.Value(mailDestinationKey{}).(channel.Origin)
		if !ok || o.Principal == "" {
			return emailIncomingProcessResult{}
		}
		if !msg.verified {
			return emailIncomingProcessResult{denied: true}
		}
		actor, err := s.emailActor(ctx, o, msg.FromAddress)
		if err != nil {
			return emailIncomingProcessResult{denied: errors.Is(err, channel.ErrEmailSenderDenied)}
		}
		o.EmailVerified = true
		ctx = context.WithValue(actor, mailDestinationKey{}, o)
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
	var err error
	if !s.requiresVerifiedEmailIdentity() {
		ctx, err = channelCredentialPrincipalContext(ctx, s.workerSvc)
		if err != nil {
			return emailIncomingProcessResult{}
		}
	}
	var event channel.Event
	var projectID string
	var authorized bool
	poll, managed := ctx.Value(mailboxKey{}).(mailboxPoll)
	if managed {
		event, err = s.mailEvent(ctx, poll, msg, messageKey)
		if errors.Is(err, channel.ErrEmailSenderDenied) {
			return emailIncomingProcessResult{denied: true}
		}
		projectID = event.Origin.Project
		authorized = err == nil
	} else if s.channelMessageRouter == nil && s.resolveFixtureProject != nil {
		projectID, authorized, err = s.resolveFixtureProject(ctx, msg.FromAddress)
		event.Origin = channel.Origin{Project: projectID, Sender: msg.FromAddress}
	} else {
		return emailIncomingProcessResult{}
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
	denied := false
	var taskRouteErr error
	// The policy can change during attachment staging or before the transaction.
	accept := func(ctx context.Context, kind string, id *string, fn func(persistence.Tx) error) (bool, error) {
		ok, err := s.acceptMail(ctx, event, kind, id, fn)
		denied = errors.Is(err, channel.ErrEmailSenderDenied)
		return ok, err
	}
	receiptRecorded := false
	var durable func(context.Context, *models.Task, *models.Execution, []models.ChatAttachment) (bool, error)
	if managed {
		event.Origin.EmailSession = sessionKey
		durable = func(ctx context.Context, task *models.Task, execution *models.Execution, files []models.ChatAttachment) (bool, error) {
			return accept(ctx, "task", &task.ID, func(tx persistence.Tx) error {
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
		Router: s.channelMessageRouter, Event: event, RouteContext: func(ctx context.Context, tx persistence.Tx, id string) error {
			if repo, ok := s.emailTaskContextRepo.(interface {
				UpsertInTx(context.Context, persistence.Tx, *models.EmailTaskContext) error
			}); ok {
				return repo.UpsertInTx(ctx, tx, &models.EmailTaskContext{TaskID: id, EmailFrom: msg.FromAddress, EmailMessageID: msg.MessageID, EmailReferences: msg.References, EmailSubject: msg.Subject, EmailSessionKey: sessionKey})
			}
			return nil
		},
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
				return accept(ctx, "input", &input.ID, func(tx persistence.Tx) error { return s.threadInputRepo.CreateQueuedInTx(ctx, tx, input) })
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
		OnRouteSkipped:             func() { denied = true }, // Routing changed to Off during the fetch.
		OnTaskRouteError:           func(err error) { taskRouteErr = err },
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
	return emailIncomingProcessResult{handled: handedOff, receiptRecorded: receiptRecorded, denied: denied, taskRouteErr: taskRouteErr}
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

// buildEmailActionToolRuntime supplies project tools for the authorized Email turn.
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
	projectID := origin.Project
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
	})
	// Each mailbox assignment independently authorizes delivery on every message.
	delete(handlers, "switch_project")
	mergeChannelRuntimeActionHandlers(handlers, buildChannelContextModeActionHandlers(channelContextModeActionHandlerOptions{
		ChannelDisplayName: "Email",
		ProjectID:          projectID,
		ProjectRepo:        s.projectRepo,
	}))
	for name, handler := range handlers {
		handlers[name] = func(ctx context.Context, input json.RawMessage) (string, error) {
			if s.requiresVerifiedEmailIdentity() {
				r := s.channelMessageRouter
				if !origin.EmailVerified || r == nil || r.policy == nil || r.policy(ctx, channel.Action{Origin: origin, Operation: "ingest", Kind: "email", Target: origin.Sender}) != nil {
					return "", authz.ErrDenied
				}
			}
			return handler(ctx, input)
		}
	}
	return handlers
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
	return sendEmailSMTP(ctx, cfg, to, buf.Bytes(), 15*time.Second, 30*time.Second)
}

func sendEmailSMTP(ctx context.Context, cfg EmailRuntimeConfig, to string, message []byte, connectTimeout, deliveryTimeout time.Duration) error {
	// Include the server greeting in the connection budget. Closing the raw
	// socket also interrupts STARTTLS and pending replies on mailbox shutdown.
	dialer := net.Dialer{Deadline: time.Now().Add(connectTimeout)}
	conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(cfg.SMTPHost, strconv.Itoa(cfg.SMTPPort)))
	if err != nil {
		return err
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if err := conn.SetDeadline(dialer.Deadline); err != nil {
		return err
	}
	client, err := smtp.NewClient(conn, cfg.SMTPHost)
	if err != nil {
		return err
	}
	if err := conn.SetDeadline(time.Now().Add(deliveryTimeout)); err != nil {
		return err
	}
	if ok, _ := client.Extension("STARTTLS"); ok {
		if err := client.StartTLS(&tls.Config{ServerName: cfg.SMTPHost}); err != nil {
			return err
		}
	}
	if ok, _ := client.Extension("AUTH"); !ok {
		return fmt.Errorf("SMTP server does not support authentication")
	}
	if err := client.Auth(smtp.PlainAuth("", cfg.Address, cfg.Password, cfg.SMTPHost)); err != nil {
		return err
	}
	// Credential tests stop before MAIL FROM. They never submit a message.
	if message == nil && to == "" {
		return client.Quit()
	}
	if err := client.Mail(cfg.Address); err != nil {
		return err
	}
	if err := client.Rcpt(to); err != nil {
		return err
	}
	data, err := client.Data()
	if err != nil {
		return err
	}
	if _, err := data.Write(message); err != nil {
		return err
	}
	if err := data.Close(); err != nil {
		return err
	}
	// DATA has been accepted. A failed QUIT cannot undo delivery.
	_ = client.Quit()
	return nil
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
	return s.channelMessageRouter != nil && !s.channelMessageRouter.authOff || s.workerSvc != nil && s.workerSvc.runOrganizations != nil && !s.workerSvc.runAuthOff
}
