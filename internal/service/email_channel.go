package service

import (
	"context"
	"encoding/json"
	"errors"
	"net/textproto"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type mailboxRuntime struct {
	base *EmailService
	c    channel.Connection
	cfg  EmailRuntimeConfig
}
type mailboxPoll struct {
	c     channel.Connection
	lease string
}
type mailboxKey struct{}
type mailDestinationKey struct{}

func mailLabel(c channel.Connection) []byte {
	return []byte("mailbox/" + c.ID + "/" + c.Scope + "/" + c.Account)
}
func (n *NativeAccounts) decrypt(c channel.Connection, sealed []byte) (EmailRuntimeConfig, error) {
	var cfg EmailRuntimeConfig
	raw, err := n.vault.Open(nil, nil, sealed, mailLabel(c))
	if err != nil || json.Unmarshal(raw, &cfg) != nil || cfg.Address != c.Account || cfg.IMAPHost != c.Scope || !channel.ValidAddress(c.Account) {
		return EmailRuntimeConfig{}, channel.ErrTerminal
	}
	return cfg, nil
}
func (n *NativeAccounts) openMailbox(ctx context.Context, c channel.Connection) (channel.Runtime, error) {
	b, err := n.db.Mailbox(persistence.WithServerMaintenance(ctx), c)
	if err != nil {
		return nil, err
	}
	cfg, err := n.decrypt(c, b)
	if err != nil || !cfg.Configured() {
		return nil, channel.ErrTerminal
	}
	return &mailboxRuntime{n.mail, c, cfg}, nil
}
func (m *mailboxRuntime) Identity() (string, string) { return m.c.Scope, m.c.Account }
func (m *mailboxRuntime) Close()                     {}
func (m *mailboxRuntime) ReadyOnPulse() bool {
	return m.base.channelMessageRouter.native != nil
}
func (m *mailboxRuntime) AutomaticRepliesEnabled() bool {
	return m.cfg.SendResponses
}
func (m *mailboxRuntime) Run(ctx context.Context, g channel.Generation) error {
	if !m.ReadyOnPulse() {
		<-ctx.Done()
		return ctx.Err()
	}
	if m.base.requiresVerifiedEmailIdentity() {
		ctx = persistence.WithMaintenanceOrg(ctx, m.c.OwnerID)
	} else {
		ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: m.c.OwnerID})
	}
	ctx = context.WithValue(ctx, mailboxKey{}, mailboxPoll{m.c, g.Lease})
	if !m.cfg.MarkExistingSeenOnStart {
		m.base.channelMessageRouter.native.mailStarts.Delete(m.c.ID)
	}
	ticker := time.NewTicker(m.cfg.PollInterval)
	defer ticker.Stop()
	for {
		if err := g.WaitForPoll(ctx); err != nil {
			return err
		}
		// Project deletion can cascade its last assignment without a settings reload.
		assigned, err := m.base.channelMessageRouter.native.db.MailboxAssigned(ctx, m.c)
		if err != nil {
			return err
		}
		if !assigned {
			return channel.ErrTerminal
		}
		var status emailPollStatus
		if err := m.base.pollInbox(ctx, m.cfg, &status); err != nil {
			return err
		}
		var warning string
		if status.verificationDelayed {
			warning = "Sender verification delayed. Retrying automatically."
		}
		if !g.PulseWithWarning(warning) {
			return channel.ErrConflict
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}
func mailboxDeliveryResult(err error) channel.Result {
	var reply *textproto.Error
	if errors.As(err, &reply) && reply.Code >= 400 && reply.Code < 600 {
		return channel.Result{RejectedBy: "email"}
	}
	return channel.Result{OK: err == nil}
}

func (m *mailboxRuntime) Send(ctx context.Context, a channel.Action) channel.Result {
	o := a.Origin
	if o.ConnectionID != m.c.ID || o.Account != m.cfg.Address || o.Scope != m.cfg.IMAPHost || !channel.ValidAddress(a.Target) || containsEmailHeaderControl(a.Subject) || strings.TrimSpace(a.Body) == "" {
		return channel.Result{Blocked: true}
	}
	switch a.Operation {
	case "send":
		if a.Thread != "" {
			return channel.Result{Blocked: true}
		}
		return mailboxDeliveryResult(m.base.sendMail(ctx, m.cfg, a.Target, defaultOutboundEmailSubject(a.Subject), a.Body, "", "", ""))
	case "reply":
		if !a.IsOriginalReply() && !m.AutomaticRepliesEnabled() || o.Sender != a.Target || o.Parent != a.Thread || !strings.HasPrefix(o.EmailSession, "mail:"+m.c.ID+":") {
			return channel.Result{Blocked: true}
		}
		return mailboxDeliveryResult(m.base.sendReply(ctx, m.cfg, a.Target, o.EmailSubject, a.Body, o.Parent, appendEmailReference(o.EmailReferences, o.Parent), o.Project, o.EmailSession))
	}
	return channel.Result{Blocked: true}
}

func (s *EmailService) mailEvent(ctx context.Context, p mailboxPoll, msg EmailInboundMessage, key string) (channel.Event, error) {
	r := s.channelMessageRouter
	sender := strings.ToLower(strings.TrimSpace(msg.FromAddress))
	if r == nil || s.requiresVerifiedEmailIdentity() && !msg.verified || containsEmailHeaderControl(msg.FromAddress) || !channel.ValidAddress(sender) || key == "" || containsEmailHeaderControl(msg.Subject) {
		return channel.Event{}, channel.ErrUnavailable
	}
	o, selected := ctx.Value(mailDestinationKey{}).(channel.Origin)
	var err error
	if selected {
		if o.ConnectionID != p.c.ID || o.Provider != "email" {
			return channel.Event{}, channel.ErrUnavailable
		}
		o.Conversation = sender
	} else {
		o, err = r.connections.Inbound(ctx, p.c.ID, sender, sender)
	}
	if err != nil || o.Revision != p.c.Revision || o.Account != p.c.Account || o.Scope != p.c.Scope {
		return channel.Event{}, channel.ErrUnavailable
	}
	if !r.authOff {
		if r.native == nil || !msg.verified || !o.EmailVerified || o.Principal == "" {
			return channel.Event{}, channel.ErrUnavailable
		}
	} else {
		o.Principal = models.BootstrapUserID
	}
	o.TargetKind = "email"
	o.Sender = sender
	o.AdmissionTarget = sender
	o.Parent = normalizeEmailMessageID(msg.MessageID)
	o.EmailSubject = msg.Subject
	o.EmailReferences = strings.Join(boundEmailReferenceIDs(emailReferenceIDs(msg.References)), " ")
	if r.policy == nil {
		return channel.Event{}, channel.ErrUnavailable
	}
	if err := r.policy(ctx, channel.Action{Origin: o, Operation: "ingest", Kind: "email", Target: sender}); err != nil {
		if errors.Is(err, channel.ErrEmailSenderDenied) {
			return channel.Event{}, err
		}
		return channel.Event{}, channel.ErrUnavailable
	}
	return channel.Event{Origin: o, Kind: "mail", TargetKind: "email", Route: sender, ID: key, Checkpoint: key, Lease: p.lease}, nil
}
func (s *EmailService) acceptMail(ctx context.Context, e channel.Event, kind string, id *string, fn func(persistence.Tx) error) (bool, error) {
	e.WorkKind = kind
	ok, err := s.channelMessageRouter.connections.Accept(ctx, e, func(tx persistence.Tx) (string, error) { err := fn(tx); return *id, err })
	return !ok && err == nil, err
}

// EmailInputTools restores the verified mailbox and sender after queue promotion.
func (r *ChannelMessageRouter) EmailInputTools(ctx context.Context, input models.ThreadInput) *llmcontracts.RuntimeTools {
	if r == nil || r.native == nil || r.native.mail == nil || input.Source != models.TaskOriginEmail || input.ConnectionID == "" {
		return nil
	}
	o, err := r.connections.Origin(ctx, "input", input.ID)
	if err != nil || o.Provider != "email" || o.ConnectionID != input.ConnectionID || o.Project != input.ProjectID || o.Sender != input.EmailFrom || o.EmailSession != input.EmailSessionKey {
		return nil
	}
	return r.native.mail.buildEmailActionToolRuntime(o)
}

// EmailProjectStatus lists only mailboxes assigned to the current project.
func (r *ChannelMessageRouter) EmailProjectStatus(ctx context.Context, project string) EmailConnectionStatus {
	var status EmailConnectionStatus
	if r == nil || r.native == nil {
		return status
	}
	mailboxes, err := r.native.db.ProjectMailboxes(r.projectContext(ctx), project)
	if err != nil {
		return status
	}
	for _, mailbox := range mailboxes {
		c := mailbox.Connection
		m := EmailAccountStatus{ConnectionID: c.ID, Name: c.DisplayName, Address: c.Account, Status: "disabled"}
		switch mailbox.SenderMode {
		case "list":
			m.InboundSenders = "access_list"
		case "all":
			m.InboundSenders = "allow_all"
		case "off":
			m.InboundSenders = "off"
		default:
			m.InboundSenders = "unknown"
		}
		if r.native.vault != nil {
			if cfg, err := r.native.decrypt(c, mailbox.Sealed); err == nil {
				m.Provider, m.SendResponses = NormalizeEmailProvider(cfg.Provider), cfg.SendResponses
			}
		}
		if c.Enabled {
			health := r.manager.Status(c.ID, 0)
			label := ConnectionHealthLabel(health)
			switch {
			case health.State == "ready":
				m.Status = "connected"
				status.Running = true
			case label != "":
				m.Status = strings.ReplaceAll(strings.ToLower(label), " ", "_")
			default:
				m.Status = "configured"
			}
		}
		status.Accounts = append(status.Accounts, m)
		status.Configured = true
	}
	return status
}

var (
	ErrMailboxPassword = errors.New("Enter the app password again before changing either mail server host.")
	ErrMailboxSMTP     = errors.New("SMTP verification failed. Check the server, port and app password.")
	ErrMailboxInterval = errors.New("Poll interval must be a whole number of seconds, at least 5.")
)

// Build the candidate separately from the stored configuration. Never use
// the old secret on a submitted host, including during Test or Enable.
func mailboxChange(cfg EmailRuntimeConfig, op NativeChange) (EmailRuntimeConfig, bool, bool, error) {
	input := op.Email
	if op.Revision == 0 {
		cfg = EmailRuntimeConfig{Address: strings.ToLower(strings.TrimSpace(input.Address)), PollInterval: 15 * time.Second, SendResponses: true}
	} else if input.Address != "" && strings.ToLower(strings.TrimSpace(input.Address)) != cfg.Address {
		return EmailRuntimeConfig{}, false, false, channel.ErrUnavailable
	}
	old := cfg
	if input.IMAPHost != "" || input.SMTPHost != "" || input.IMAPPort != 0 || input.SMTPPort != 0 || input.Provider != "" {
		cfg.Provider = NormalizeEmailProvider(input.Provider)
		cfg.IMAPHost = strings.ToLower(strings.TrimSpace(input.IMAPHost))
		cfg.SMTPHost = strings.ToLower(strings.TrimSpace(input.SMTPHost))
		cfg.IMAPPort, cfg.SMTPPort = input.IMAPPort, input.SMTPPort
	}
	if input.PollInterval != 0 {
		cfg.PollInterval = input.PollInterval
	}
	if cfg.PollInterval < 5*time.Second || cfg.PollInterval%time.Second != 0 {
		return EmailRuntimeConfig{}, false, false, ErrMailboxInterval
	}
	if op.EmailIntakePresent || op.Revision == 0 {
		cfg.SkipAttachments = input.SkipAttachments
		cfg.MarkExistingSeenOnStart = input.MarkExistingSeenOnStart
	}
	if op.EmailSendResponses != nil {
		cfg.SendResponses = *op.EmailSendResponses
	}
	password := NormalizeEmailPasswordForProvider(cfg.Provider, input.Password)
	if password != "" {
		cfg.Password = password
	} else if old.IMAPHost != cfg.IMAPHost || old.SMTPHost != cfg.SMTPHost {
		return EmailRuntimeConfig{}, false, false, ErrMailboxPassword
	}
	if !channel.ValidAddress(cfg.Address) || !cfg.Configured() || strings.ContainsAny(cfg.IMAPHost+cfg.SMTPHost, " /\\@\r\n\t:") || cfg.IMAPPort < 1 || cfg.IMAPPort > 65535 || cfg.SMTPPort < 1 || cfg.SMTPPort > 65535 {
		return EmailRuntimeConfig{}, false, false, channel.ErrUnavailable
	}
	reset := op.Revision > 0 && (old.IMAPHost != cfg.IMAPHost || old.IMAPPort != cfg.IMAPPort)
	if reset {
		cfg.InboxGeneration = ":" + persistence.NewID() + ":"
	}
	verify := op.Revision == 0 || reset || old.SMTPHost != cfg.SMTPHost || old.SMTPPort != cfg.SMTPPort || old.Provider != cfg.Provider || password != "" || op.Operation == "test" || op.Operation == "enable"
	return cfg, reset, verify, nil
}
