package service

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	llmcontracts "github.com/openvibely/openvibely/internal/llm/contracts"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type xRuntime struct {
	*XAccounts
	c            channel.Connection
	opts         XOptions
	incoming     chan XTweet
	ended        chan error
	subscription string
}

func (x *XAccounts) open(ctx context.Context, c channel.Connection) (channel.Runtime, error) {
	r := &xRuntime{XAccounts: x, c: c, incoming: make(chan XTweet, 64), ended: make(chan error, 1)}
	if json.Unmarshal([]byte(c.Config), &r.opts) != nil || !xNumeric.MatchString(c.Account) {
		return nil, channel.ErrTerminal
	}
	g, t, err := x.token(ctx, c)
	if err != nil {
		return nil, err
	}
	if !t.valid(r.opts.Scopes) || g.C.Scope != c.Scope {
		return nil, channel.ErrTerminal
	}
	return r, nil
}
func (r *xRuntime) Identity() (string, string) { return r.c.Scope, r.c.Account }
func (r *xRuntime) Close()                     { r.leaveStream() }

// The timer checks local policy and lease health only. X Activity is the
// exclusive source of inbound events. The manager backs off on stream loss.
func (r *xRuntime) Run(ctx context.Context, gen channel.Generation) error {
	if r.opts.Intake {
		defer func() { _ = r.db.XGap(context.WithoutCancel(ctx), r.c) }()
	}
	tick := time.NewTicker(15 * time.Second)
	defer tick.Stop()
	joined := false
	for {
		enabled := false
		var err error
		if r.opts.Intake {
			enabled, err = r.db.XListening(ctx, r.c.ID)
		}
		if err != nil {
			return err
		}
		if enabled && !joined {
			g, t, err := r.token(ctx, r.c)
			if err != nil {
				return err
			}
			if err = r.joinStream(ctx, g, t); err != nil {
				return err
			}
			joined = true
		} else if !enabled && joined {
			r.leaveStream()
			joined = false
			if g, t, e := r.token(ctx, r.c); e == nil {
				r.unsubscribe(ctx, g, t, r.c.Revision)
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err := <-r.ended:
			return err
		case <-tick.C:
			if joined {
				if _, _, err := r.token(ctx, r.c); err != nil {
					return err
				}
			}
			if !gen.Pulse() {
				return channel.ErrConflict
			}
		case tweet := <-r.incoming:
			if !joined {
				continue
			}
			if err := r.acceptStream(ctx, gen.Lease, tweet); err != nil {
				return err
			}
			if !gen.Pulse() {
				return channel.ErrConflict
			}
		}
	}
}
func (r *xRuntime) acceptStream(ctx context.Context, lease string, t XTweet) error {
	g, _, err := r.token(ctx, r.c)
	if err != nil {
		return err
	}
	if err = r.reserve(ctx, g); err != nil {
		return err
	}
	if !xNumeric.MatchString(t.ID) || !xNumeric.MatchString(t.AuthorID) || t.AuthorID == r.c.Account {
		return nil
	}
	for _, ref := range t.References {
		if ref.Type == "retweeted" {
			return nil
		}
	}
	if t.ConversationID == "" {
		t.ConversationID = t.ID
	}
	if !xNumeric.MatchString(t.ConversationID) {
		return nil
	}
	text := strings.TrimSpace(stripXSelfMentions(t.Text, r.c.DisplayName))
	if text == "" {
		return nil
	}
	o, err := r.db.Inbound(ctx, r.c.ID, t.ConversationID, r.c.Account)
	if err != nil || o.Revision != r.c.Revision {
		return channel.ErrUnavailable
	}
	user, err := r.base.authRepo.ResolveApplicationUser(ctx, o.Project, t.AuthorID)
	if errors.Is(err, persistence.ErrProjectDenied) {
		return nil
	}
	if err != nil {
		return err
	}
	o.Principal = user
	o.TargetKind = "account"
	o.Sender = t.AuthorID
	o.Parent = t.ID
	o.AdmissionTarget = r.c.Account
	ctx = models.WithPrincipal(ctx, models.Principal{UserID: user, OrgID: r.c.OwnerID})
	a := channel.Action{Origin: o, Operation: "ingest", Kind: "account", Target: r.c.Account}
	if err = r.db.XCheck(ctx, a); err != nil {
		if errors.Is(err, channel.ErrUnavailable) {
			return nil
		}
		return err
	}
	e := channel.Event{Origin: o, Route: r.c.Account, Lease: lease, Kind: "mention", ID: t.ID, Checkpoint: t.ID, TargetKind: "account"}
	s := r.adapter(r.c, e)
	handed, _, err := s.ingestMention(ctx, o.Project, t, XUser{ID: t.AuthorID, Username: t.AuthorID}, text, "")
	if err == nil && !handed {
		return channel.ErrConflict
	}
	return err
}

func (x *XAccounts) adapter(c channel.Connection, e channel.Event) *XService {
	b := x.base
	s := NewXService(XCredentials{}, b.settingsRepo, b.projectRepo, b.llmConfigRepo, b.taskRepo, b.execRepo, b.scheduleRepo, b.taskSvc)
	s.SetRepositories(b.authRepo, b.userProjectRepo, b.taskContextRepo, b.receiptRepo, b.threadInputRepo)
	s.SetRuntime(b.agentRepo, b.chatBroadcaster, b.executionStreamHub, b.channelChatRunner, b.channelTaskRunner, b.queuedTurnPromoter, b.queuedTaskThreadPromoter, x.router)
	s.workerSvc = b.workerSvc
	s.managed = &e
	s.me = XUser{ID: c.Account, Username: c.DisplayName}
	return s
}

// Only legacy rows without a managed origin may use the legacy adapter.
func (x *XAccounts) InputTools(ctx context.Context, task string, in models.ThreadInput) (*llmcontracts.RuntimeTools, bool) {
	o, err := x.db.Origin(ctx, "input", in.ID)
	if err != nil {
		return nil, true
	}
	if o.ConnectionID == "" {
		return nil, in.ConnectionID != "" && in.ConnectionID != "legacy:x"
	}
	if o.ConnectionID != in.ConnectionID || o.Provider != "x" || o.Project != in.ProjectID || o.Account != in.XAccountID || o.Sender != in.XUserID || o.Parent != in.XReplyToTweetID || o.Conversation != in.XConversationID {
		return nil, true
	}
	g, err := x.db.XLoad(ctx, o.ConnectionID)
	if err != nil || !g.C.Enabled || g.C.Revision != o.Revision {
		return nil, true
	}
	svc := x.adapter(g.C, channel.Event{Origin: o})
	return svc.RuntimeTools(task, o.Project, o.Account, o.Sender, o.Conversation, o.Parent, in.XUsername), true
}
