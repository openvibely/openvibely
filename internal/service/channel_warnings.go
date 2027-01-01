package service

import (
	"context"
	"slices"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

type accountHealth struct {
	live channel.Health
	x    persistence.XConnectionHealth
}

// Take one snapshot per visible connection. X can require reauthorization even
// without an active listener, and its limits are scoped to individual operations.
func (r *ChannelMessageRouter) accountHealth(ctx context.Context, providers map[string]string) map[string]accountHealth {
	if r == nil {
		return nil
	}
	out := make(map[string]accountHealth)
	var xs []string
	for id, provider := range providers {
		var stall time.Duration
		switch {
		case channel.IsBot(provider):
			stall = 2 * time.Minute
		case provider == "x":
			xs = append(xs, id)
			stall = 2 * time.Hour
		case provider != "email":
			continue
		}
		if r.manager != nil {
			out[id] = accountHealth{live: r.manager.Status(id, stall)}
		}
	}
	if db, ok := r.connections.(persistence.XStore); ok && len(xs) > 0 {
		states, err := db.XHealth(r.projectContext(ctx), xs)
		if err != nil && ctx.Err() == nil {
			applog.Infof("[channels] could not load X connection health: %v", err)
		}
		for id, state := range states {
			out[id] = accountHealth{live: out[id].live, x: state}
		}
	}
	return out
}

func (h accountHealth) warning(kinds ...string) models.ConnectionWarning {
	if h.x.Reconnect {
		return models.ConnectionWarning{Status: "Reconnect required", Unavailable: true}
	}
	if h.live.State == "authentication_failed" {
		return models.ConnectionWarning{Status: ConnectionHealthLabel(h.live), Unavailable: true}
	}
	// Only account-wide views include limits on reading X activity.
	accountLimited := len(kinds) == 0 && len(h.x.Limited) > 0
	posts := slices.Contains(kinds, "account") && h.x.Limited["POST /tweets"]
	dms := slices.Contains(kinds, "user") && h.x.Limited["POST /dm_conversations/with/:id/messages"]
	if len(kinds) > 1 {
		switch {
		case posts && dms:
			return models.ConnectionWarning{Status: "Posts and DMs rate limited"}
		case posts:
			return models.ConnectionWarning{Status: "Posts rate limited"}
		case dms:
			return models.ConnectionWarning{Status: "DMs rate limited"}
		}
	}
	if accountLimited || posts || dms || h.live.RateLimited {
		return models.ConnectionWarning{Status: "Rate limited"}
	}
	if h.live.State == "starting" && h.live.Retries == 0 {
		return models.ConnectionWarning{}
	}
	return models.ConnectionWarning{Status: ConnectionHealthLabel(h.live)}
}

// ConnectionWarnings is for already authorized account rows, never permission validation.
func (r *ChannelMessageRouter) ConnectionWarnings(ctx context.Context, providers map[string]string) map[string]models.ConnectionWarning {
	out := make(map[string]models.ConnectionWarning)
	for id, h := range r.accountHealth(ctx, providers) {
		if w := h.warning(); w.Status != "" {
			out[id] = w
		}
	}
	return out
}

// AnnotateDestinations decorates the picker and Chat without changing saved targets.
func (r *ChannelMessageRouter) AnnotateDestinations(ctx context.Context, targets []models.ChannelTarget) {
	r.annotateDestinations(ctx, targets, nil)
}

func (r *ChannelMessageRouter) annotateDestinations(ctx context.Context, targets []models.ChannelTarget, accounts []models.ChannelSendingAccount) {
	providers := make(map[string]string)
	for _, a := range accounts {
		providers[a.ConnectionID] = a.Platform
	}
	for _, t := range targets {
		providers[t.ConnectionID] = t.Platform
	}
	health := r.accountHealth(ctx, providers)
	for i, a := range accounts {
		accounts[i].ConnectionWarning = health[a.ConnectionID].warning(a.AllowAllKinds...)
	}
	for i, t := range targets {
		targets[i].Warning = health[t.ConnectionID].warning(t.TargetKind)
	}
}
