package service

import (
	"context"
	"encoding/json"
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
	return m.base.channelMessageRouter.authOff && !m.base.requiresVerifiedEmailIdentity()
}
func (m *mailboxRuntime) Run(ctx context.Context, g channel.Generation) error {
	if !m.ReadyOnPulse() {
		<-ctx.Done()
		return ctx.Err()
	}
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: m.c.OwnerID})
	ctx = context.WithValue(ctx, mailboxKey{}, mailboxPoll{m.c, g.Lease})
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
		if err := m.base.pollOnce(ctx, m.cfg); err != nil {
			return err
		}
		if !g.Pulse() {
			return channel.ErrConflict
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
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
		return channel.Result{OK: m.base.sendMail(ctx, m.cfg, a.Target, defaultOutboundEmailSubject(a.Subject), a.Body, "", "", "") == nil}
	case "reply":
		if !m.base.channelMessageRouter.authOff || !m.cfg.SendResponses || o.Sender != a.Target || o.Parent != a.Thread || !strings.HasPrefix(o.EmailSession, "mail:"+m.c.ID+":") {
			return channel.Result{Blocked: true}
		}
		return channel.Result{OK: m.base.sendReply(ctx, m.cfg, a.Target, o.EmailSubject, a.Body, o.Parent, appendEmailReference(o.EmailReferences, o.Parent), o.Project, o.EmailSession) == nil}
	}
	return channel.Result{Blocked: true}
}

func (s *EmailService) mailEvent(ctx context.Context, p mailboxPoll, msg EmailInboundMessage, key string) (channel.Event, error) {
	r := s.channelMessageRouter
	sender := strings.ToLower(strings.TrimSpace(msg.FromAddress))
	if !r.authOff || s.requiresVerifiedEmailIdentity() || !channel.ValidAddress(sender) || key == "" || containsEmailHeaderControl(msg.Subject) {
		return channel.Event{}, channel.ErrUnavailable
	}
	o, err := r.connections.Inbound(ctx, p.c.ID, sender, sender)
	if err != nil || o.Revision != p.c.Revision || o.Account != p.c.Account || o.Scope != p.c.Scope {
		return channel.Event{}, channel.ErrUnavailable
	}
	o.Principal = models.BootstrapUserID
	o.TargetKind = "email"
	o.Sender = sender
	o.AdmissionTarget = sender
	o.Parent = normalizeEmailMessageID(msg.MessageID)
	o.EmailSubject = msg.Subject
	o.EmailReferences = strings.Join(boundEmailReferenceIDs(emailReferenceIDs(msg.References)), " ")
	if r.policy == nil || r.policy(ctx, channel.Action{Origin: o, Operation: "ingest", Kind: "email", Target: sender}) != nil {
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
	if r == nil || !r.authOff || r.native == nil || r.native.mail == nil || input.Source != models.TaskOriginEmail || input.ConnectionID == "" {
		return nil
	}
	o, err := r.connections.Origin(ctx, "input", input.ID)
	if err != nil || o.Provider != "email" || o.ConnectionID != input.ConnectionID || o.Project != input.ProjectID || o.Sender != input.EmailFrom || o.EmailSession != input.EmailSessionKey {
		return nil
	}
	return r.native.mail.buildEmailActionToolRuntime(o)
}

// EmailProjectStatus summarizes only assigned mailboxes. Avoid reporting an
// arbitrary sender address for projects with multiple mailboxes.
func (r *ChannelMessageRouter) EmailProjectStatus(ctx context.Context, project string) EmailConnectionStatus {
	var status EmailConnectionStatus
	for _, a := range r.NativeAccounts(ctx, project) {
		if a.Connection.Provider != "email" || !a.Assignment.Active {
			continue
		}
		if status.Configured {
			status.Address = ""
		} else {
			status.Address = a.Connection.Account
		}
		status.Configured = true
		status.Running = status.Running || a.Running
	}
	return status
}
