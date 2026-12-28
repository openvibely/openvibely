package service

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/authz"
)

type inboundStore interface {
	StoreInbound(context.Context, string, string, string, []channel.Origin, []byte, string) ([]channel.Origin, error)
	ClaimInbound(context.Context, string, string, int64) (channel.Event, []byte, error)
	FailInbound(context.Context, channel.Event, int64, string, bool) error
	InboundMessages(context.Context, string) ([]channel.InboundSummary, error)
	ChangeInbound(context.Context, string, string, int64, string) error
}

type inboundResume func(context.Context, channel.Event, []byte) bool
type inboundFailure struct {
	reason    string
	permanent bool
}
type inboundFailureKey struct{}

func failInbound(ctx context.Context, reason string, permanent bool) {
	if failures, ok := ctx.Value(inboundFailureKey{}).(chan inboundFailure); ok {
		select {
		case failures <- inboundFailure{reason, permanent}:
		default:
		}
	}
}

func (r *ChannelMessageRouter) inboundTime() int64 {
	if r.inboundNow != nil {
		return r.inboundNow().Unix()
	}
	return time.Now().Unix()
}

// Bound parallel handoffs per leased installation. The SQLite claim excludes
// earlier unfinished work in the same project and native thread.
func (r *ChannelMessageRouter) runInbound(ctx context.Context, id, lease string, resume inboundResume) {
	if r == nil || id == "" || lease == "" {
		return
	}
	db, ok := r.connections.(inboundStore)
	if !ok {
		return
	}
	slots := make(chan struct{}, 4)
	var workers sync.WaitGroup
	defer workers.Wait()
	timer := time.NewTimer(0)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		for ctx.Err() == nil {
			select {
			case <-ctx.Done():
				return
			case slots <- struct{}{}:
			}
			e, payload, err := db.ClaimInbound(ctx, id, lease, r.inboundTime())
			if err != nil || e.Claim == "" {
				<-slots
				break
			}
			workers.Add(1)
			go func() {
				defer workers.Done()
				defer func() { <-slots }()
				r.handoffInbound(ctx, db, e, payload, resume)
			}()
		}
		timer.Reset(time.Second)
	}
}

func (r *ChannelMessageRouter) handoffInbound(ctx context.Context, db inboundStore, e channel.Event, payload []byte, resume inboundResume) {
	// A failed write leaves a fenced claim for recovery. Only Accept can
	// transition work to accepted, never the adapter's return value.
	finish := func(reason string, permanent bool) {
		if err := db.FailInbound(ctx, e, r.inboundTime(), reason, permanent); err != nil && ctx.Err() == nil {
			applog.Infof("[channels] inbound claim update failed, awaiting recovery")
		}
	}
	if len(payload) == 0 {
		finish("invalid original admission", true)
		return
	}
	o := e.Origin
	live, err := r.connections.Resolve(persistence.WithServerMaintenance(ctx), o.Project, o.Provider, o.ConnectionID)
	if err != nil && !errors.Is(err, channel.ErrUnavailable) {
		finish("provider unavailable", false)
		return
	}
	var ok bool
	if e.Origin, ok = o.WithCurrentRevision(live); !ok || err != nil {
		finish("original access revoked", true)
		return
	}
	actor, err := r.authorizeBotOrigin(ctx, e.Origin, false)
	if err != nil {
		if errors.Is(err, channel.ErrUnavailable) || errors.Is(err, authz.ErrDenied) || errors.Is(err, persistence.ErrProjectDenied) {
			finish("original access revoked", true)
			return
		}
		finish("provider unavailable", false)
		return
	}
	actor = context.WithValue(actor, botProjectKey{}, o.Project)
	actor = context.WithValue(actor, botDeliveryKey{}, e)
	failures := make(chan inboundFailure, 1)
	if resume(context.WithValue(actor, inboundFailureKey{}, failures), e, payload) {
		finish("handoff outcome unknown", true)
		return
	}
	select {
	case f := <-failures:
		finish(f.reason, f.permanent)
	default:
		finish("chat handoff failed", false)
	}
}

func (r *ChannelMessageRouter) InboundMessages(ctx context.Context, project string) ([]channel.InboundSummary, error) {
	if r == nil || r.requireProject(ctx, project, authz.Manage) != nil {
		return nil, authz.ErrDenied
	}
	db, ok := r.connections.(inboundStore)
	if !ok {
		return nil, channel.ErrUnavailable
	}
	return db.InboundMessages(r.projectContext(ctx), project)
}

func (r *ChannelMessageRouter) ChangeInbound(ctx context.Context, project, id string, version int64, action string) error {
	if r == nil || r.requireProject(ctx, project, authz.Manage) != nil {
		return authz.ErrDenied
	}
	db, ok := r.connections.(inboundStore)
	if !ok {
		return channel.ErrUnavailable
	}
	return db.ChangeInbound(r.projectContext(ctx), project, id, version, action)
}
