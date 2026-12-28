package service

import (
	"context"
	"errors"
	"sync"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
)

// Socket and long-poll adapters authenticate the receiving bot before routing.
// No active-project selection or sender-supplied ID chooses a connection.
type botMessage struct {
	retryProject                                                             string // Only a previously admitted Telegram project may resume.
	connection, lease                                                        string
	provider, scope, account, sender, conversation, parent, kind, target, id string
}
type botProjectKey struct{}
type botDeliveryKey struct{}
type telegramBotKey struct{}

func (r *ChannelMessageRouter) receiveBot(ctx context.Context, msg botMessage, verify func(context.Context, string) (context.Context, error), deliver func(context.Context) bool) (managed, complete bool) {
	if msg.connection != "" {
		return true, r != nil && r.receiveInstallation(ctx, msg, deliver)
	}
	if r.ManagedBots() {
		return true, false
	}
	if r == nil || r.connections == nil || msg.account == "" {
		return false, false
	}
	inventory := persistence.WithMaintenanceOrg(ctx, models.DefaultOrgID)
	c, err := r.connections.BotConnection(inventory, msg.provider, msg.scope, msg.account)
	if err != nil {
		return true, false
	}
	if c.ID == "" {
		return false, false
	}
	if !c.Enabled || msg.id == "" || msg.sender == "" || msg.conversation == "" || !channel.Supports(msg.provider, "ingest", msg.kind) {
		return true, true
	}
	if r.policy == nil {
		return true, false
	}
	origins, err := r.connections.InboundAssignments(inventory, c.ID, msg.conversation)
	if err != nil {
		return true, false
	}
	complete = true
	for _, o := range origins {
		if o.Revision != c.Revision || o.Account != c.Account || o.Scope != c.Scope || o.Provider != c.Provider {
			return true, false
		}
		actor, err := verify(context.WithValue(ctx, botProjectKey{}, o.Project), o.Project)
		if err == nil {
			actor = r.projectContext(actor)
			p, _ := models.PrincipalFromContext(actor)
			o.Principal = p.UserID
			o.Sender, o.Parent, o.TargetKind, o.AdmissionTarget = msg.sender, msg.parent, msg.kind, msg.target
			if o.Principal == "" {
				err = authz.ErrDenied
			} else {
				err = r.requireProject(actor, o.Project, authz.Edit)
			}
			if err == nil {
				err = r.policy(actor, channel.Action{Origin: o, Operation: "ingest", Kind: msg.kind, Target: msg.target})
			}
		}
		if err != nil {
			if !errors.Is(err, authz.ErrDenied) && !errors.Is(err, persistence.ErrProjectDenied) && !errors.Is(err, channel.ErrUnavailable) {
				complete = false
			}
			continue
		}
		e := channel.Event{Origin: o, ID: msg.id, Route: msg.target, TargetKind: msg.kind, Kind: "message"}
		if !deliver(context.WithValue(actor, botDeliveryKey{}, e)) {
			complete = false
		}
	}
	return true, complete
}

// Gateway callbacks may arrive concurrently. Lease only the short receipt
// transaction, never a model run, attachment download, or provider request.
var botCommit sync.Mutex

func (r *ChannelMessageRouter) acceptBot(ctx context.Context, e channel.Event, kind string, work func(persistence.Tx) (string, error)) (bool, error) {
	if e.Lease != "" {
		e.WorkKind = kind
		accepted, err := r.connections.Accept(ctx, e, work)
		return !accepted && err == nil, err
	}
	botCommit.Lock()
	defer botCommit.Unlock()
	o := e.Origin
	c := channel.Connection{ID: o.ConnectionID, Provider: o.Provider, Account: o.Account, Scope: o.Scope, Revision: o.Revision}
	e.WorkKind, e.Lease = kind, persistence.NewID()
	if err := r.connections.Acquire(ctx, c, e.Lease); err != nil {
		return false, err
	}
	defer r.connections.Release(context.WithoutCancel(ctx), c.ID, e.Lease)
	accepted, err := r.connections.Accept(ctx, e, work)
	return !accepted && err == nil, err
}

func prepareBotHandoff(opts *channelChatIngressOptions, e channel.Event) {
	first := &opts.FirstTurn
	first.ReplyContext.ConnectionID = e.Origin.ConnectionID
	// Singleton notification callbacks have no project or connection policy.
	first.PrepareRunner, first.OnRunnerUnavailable = nil, nil
	if e.Origin.Provider == "telegram" && e.Lease != "" {
		first.PrepareRunner = func(ctx context.Context, _, exec string) int {
			go opts.Router.previewTelegram(ctx, e.Origin, exec)
			return 0
		}
	}
	first.OnExecutionCreateFailure, first.OnTaskCreateFailure, first.OnAttachmentLinkFailure = nil, nil, nil
	opts.OnQueued, opts.OnQueueFailure, opts.OnModelSelectionFailed, opts.OnActiveLookupFailed = nil, nil, nil, nil
	opts.OnAttachmentDownloadFailed, opts.OnQueuedAttachmentDownloadFailed, opts.OnAttachmentStoreFailed, opts.RecordAttachmentFailure = nil, nil, nil, nil
	if e.Origin.Provider == "telegram" && e.Lease != "" {
		opts.OnModelSelectionFailed = func(ctx context.Context, _ error) { recordTelegramFailure(ctx, "model selection failed") }
		opts.OnAttachmentDownloadFailed = func(ctx context.Context, _ string) { recordTelegramFailure(ctx, "attachment download failed") }
		opts.OnAttachmentStoreFailed = func(ctx context.Context, _ string) { recordTelegramFailure(ctx, "attachment storage failed") }
	}
	opts.CreateQueuedInput = func(ctx context.Context, in *models.ThreadInput) (bool, error) {
		if opts.ThreadInputRepo == nil {
			return false, channel.ErrUnavailable
		}
		in.ConnectionID = e.Origin.ConnectionID
		return opts.Router.acceptBot(ctx, e, "input", func(tx persistence.Tx) (string, error) {
			err := opts.ThreadInputRepo.CreateQueuedInTx(ctx, tx, in)
			return in.ID, err
		})
	}
	if first.PrepareDurableAttachments == nil {
		first.PrepareDurableAttachments = func(ctx context.Context, id string, files []models.ChatAttachment) ([]models.ChatAttachment, error) {
			return publishChannelChatAttachmentFiles(id, files, channelChatAttachmentLinkOptions{Platform: opts.Platform, UploadsDir: opts.UploadsDir, Repo: first.ChatAttachmentRepo, FallbackName: "attachment"})
		}
	}
	first.CreateDurableFirstTurn = func(ctx context.Context, task *models.Task, exec *models.Execution, files []models.ChatAttachment) (bool, error) {
		return opts.Router.acceptBot(ctx, e, "task", func(tx persistence.Tx) (string, error) {
			if err := opts.TaskRepo.CreateInTx(ctx, tx, task); err != nil {
				return "", err
			}
			exec.TaskID = task.ID
			if err := opts.ExecRepo.CreateInTx(ctx, tx, exec); err != nil {
				return "", err
			}
			for i := range files {
				if first.ChatAttachmentRepo == nil {
					return "", channel.ErrUnavailable
				}
				files[i].ExecutionID = exec.ID
				if err := first.ChatAttachmentRepo.CreateInTx(ctx, tx, &files[i]); err != nil {
					return "", err
				}
			}
			return task.ID, opts.Router.connections.Remember(ctx, tx, "execution", exec.ID, e.Origin)
		})
	}
}

type botStore interface {
	BotCheckpoint(context.Context, channel.Connection, string, string) error
	BotActor(context.Context, channel.Origin) (models.Principal, error)
	BotEvent(context.Context, string, string, string, []channel.Origin) ([]channel.Origin, error)
}

func (r *ChannelMessageRouter) authorizeBotAction(ctx context.Context, o channel.Origin) (context.Context, error) {
	bound := o.Principal != ""
	db, ok := r.connections.(botStore)
	if !ok || r.policy == nil {
		return ctx, channel.ErrUnavailable
	}
	p, err := db.BotActor(persistence.WithServerMaintenance(ctx), o)
	if err != nil {
		return ctx, err
	}
	ctx = models.WithUserAction(models.WithPrincipal(ctx, p))
	o.Principal = p.UserID
	if err := r.requireProject(ctx, o.Project, authz.Edit); err != nil {
		return ctx, err
	}
	if bound && o.Conversation != "" {
		ctx = persistence.WithFollowupOrigin(ctx, o)
	}
	return ctx, r.policy(ctx, channel.Action{Origin: o, Operation: "ingest", Kind: o.TargetKind, Target: o.AdmissionTarget})
}
func (r *ChannelMessageRouter) receiveInstallation(ctx context.Context, m botMessage, deliver func(context.Context) bool) bool {
	db, ok := r.connections.(botStore)
	if !ok || m.lease == "" || m.id == "" || m.sender == "" || m.conversation == "" {
		return false
	}
	inventory := persistence.WithServerMaintenance(ctx)
	origins, err := r.connections.InboundAssignments(inventory, m.connection, m.conversation)
	if err != nil {
		return false
	}
	type admission struct {
		origin channel.Origin
		actor  context.Context
	}
	admitted := make(map[string]admission, len(origins))
	var eligible []channel.Origin
	for _, o := range origins {
		if m.retryProject != "" && o.Project != m.retryProject {
			continue
		}
		if o.Provider != m.provider || o.Account != m.account || o.Scope != m.scope && !(m.provider == "discord" && o.Scope == "discord") {
			return false
		}
		o.Sender, o.Parent, o.TargetKind, o.AdmissionTarget = m.sender, m.parent, m.kind, m.target
		actor, err := r.authorizeBotAction(ctx, o)
		if err != nil {
			if errors.Is(err, channel.ErrUnavailable) || errors.Is(err, authz.ErrDenied) || errors.Is(err, persistence.ErrProjectDenied) {
				continue
			}
			return false
		}
		p, _ := models.PrincipalFromContext(actor)
		o.Principal = p.UserID
		admitted[o.Project] = admission{o, context.WithValue(actor, botProjectKey{}, o.Project)}
		eligible = append(eligible, o)
	}
	saved, err := db.BotEvent(inventory, m.connection, m.id, m.lease, eligible)
	if err != nil {
		return false
	}
	complete := true
	for _, original := range saved {
		current, ok := admitted[original.Project]
		if !ok {
			continue
		}
		// A retry may cross a configuration edit. Only the revision may
		// advance, never the original grant, principal or message route.
		o, ok := original.WithCurrentRevision(current.origin)
		if !ok || o != current.origin {
			continue
		}
		e := channel.Event{Origin: o, ID: m.id, Lease: m.lease, Route: m.target, TargetKind: m.kind, Kind: "message"}
		if !deliver(context.WithValue(current.actor, botDeliveryKey{}, e)) {
			complete = false
		}
	}
	return complete
}
