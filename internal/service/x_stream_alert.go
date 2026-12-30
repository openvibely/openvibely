package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

var errXStreamDenied = fmt.Errorf("X Activity access denied: %w", channel.ErrTerminal)

func (x *XAccounts) SetAlertService(s *AlertService) { x.alerts = s }

// Let the account runtime update its project outside the shared stream lock.
func (r *xRuntime) signalConnected() {
	select {
	case r.connected <- struct{}{}:
	default:
	}
}

const (
	xReconnect    = "x_reauthorize"
	xStreamAuth   = "x_stream_auth"
	xStreamBudget = "x_stream_budget"
	xStreamCap    = "x_stream_cap"
)

// Posting-only accounts can be assigned to projects without an inbound route.
func (x *XAccounts) reconnectAlert(ctx context.Context, c channel.Connection, active bool) {
	x.assignedAlerts(ctx, c, active, xReconnect)
}

// Project assignments remain available after disconnect, even when inbound routes are disabled.
func (x *XAccounts) assignedAlerts(ctx context.Context, c channel.Connection, active bool, sources ...string) {
	if x.alerts == nil {
		return
	}
	projects, err := x.db.AssignedProjects(ctx, c.ID, false)
	if err != nil {
		applog.Infof("[x] failed to load projects for connection %s: %v", c.ID, err)
		return
	}
	for _, project := range projects {
		for _, source := range sources {
			if err := x.alerts.xAccountAlert(ctx, project, c, source, active); err != nil {
				applog.Infof("[x] failed to update %s alert for connection %s: %v", source, c.ID, err)
			}
		}
	}
}

func (r *xRuntime) streamAlert(ctx context.Context, source string, active bool) {
	if r.alerts == nil {
		return
	}
	origins, err := r.db.InboundAssignments(ctx, r.c.ID, "")
	if err != nil {
		return
	}
	for _, o := range origins {
		if o.Revision != r.c.Revision {
			continue
		}
		if err = r.alerts.xAccountAlert(ctx, o.Project, r.c, source, active); err != nil && ctx.Err() == nil {
			applog.Infof("[x] failed to update stream alert for connection %s: %v", r.c.ID, err)
		}
	}
}

func (s *AlertService) xAccountAlert(ctx context.Context, project string, c channel.Connection, source string, active bool) error {
	key := source + ":" + c.ID
	if !active {
		a, err := s.alertRepo.GetByIdempotencyKey(ctx, project, key)
		if errors.Is(err, persistence.ErrAlertNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if a == nil || a.Source != source {
			return nil
		}
		return s.Delete(ctx, project, a.ID)
	}
	name := "@" + c.DisplayName
	if !xHandle.MatchString(c.DisplayName) {
		name = c.Account
	}
	a := &models.Alert{ProjectID: project, Source: source, IdempotencyKey: key, Severity: models.SeverityWarning,
		Title:   "X denied streaming access for " + name + ". Mention polling may incur charges.",
		Message: "OpenVibely switched to polling mentions every 60 seconds, subject to rate limits and spending caps. Check the app bearer token and X Activity permissions. Streaming will retry automatically."}
	if source == xReconnect {
		a.Title = "X account " + name + " requires reconnection."
		a.Message = "X rejected this account’s authorization. Reconnect the account to resume posting and scheduled sends."
	} else if source == xStreamBudget {
		a.Title = "X charges may continue for " + name + ". Subscription removal failed."
		a.Message = "Mention intake is paused, but X has not confirmed removal of the mention subscription. OpenVibely retries temporary failures automatically. If X rejects the request, check the app credentials and reconnect the account or remove the subscription directly in X."
	}
	return s.createOperationalAlert(ctx, a, source, "/alerts")
}

// Unlike incident alerts, this configuration warning belongs to the user.
// Remember delivery even after the user deletes the Alert.
func (r *xRuntime) warnStreamCap(ctx context.Context, g persistence.XGrant, charges int64) {
	minimum := charges * g.Estimate
	if r.alerts == nil || (g.Cap >= minimum && g.AppCap >= minimum) {
		return
	}
	origins, err := r.db.InboundAssignments(ctx, r.c.ID, "")
	if err != nil {
		return
	}
	for _, o := range origins {
		if o.Revision == r.c.Revision {
			r.warnProjectStreamCap(ctx, g, minimum, o.Project)
		}
	}
}
func (r *xRuntime) warnProjectStreamCap(ctx context.Context, g persistence.XGrant, minimum int64, project string) {
	key := xStreamCap + ":" + r.c.ID
	marker := key + ":" + project
	settings := r.base.settingsRepo
	seen, err := settings.Get(ctx, marker)
	if err != nil {
		applog.Infof("[x] failed to check streaming limit warning for %s: %v", r.c.ID, err)
		return
	}
	if seen != "" {
		return
	}
	limit := "account and shared app limits"
	if g.AppCap >= minimum {
		limit = "account limit"
	} else if g.Cap >= minimum {
		limit = "shared app limit"
	}
	name := r.c.Account
	if xHandle.MatchString(r.c.DisplayName) {
		name = "@" + r.c.DisplayName
	}
	amount := fmt.Sprintf("$%d.%02d", minimum/1000000, minimum/10000%100) + strings.TrimRight(fmt.Sprintf("%04d", minimum%10000), "0")
	a := &models.Alert{ProjectID: project, Source: xStreamCap, IdempotencyKey: key, Severity: models.SeverityWarning,
		Title:   "X spending limit too low for streaming on " + name,
		Message: fmt.Sprintf("Streaming setup and one mention cost an estimated %s. Increase the %s to at least %s.", amount, limit, amount)}
	if err := r.alerts.createOperationalAlert(ctx, a, xStreamCap, "/alerts"); err != nil {
		applog.Infof("[x] failed to create streaming limit warning for %s: %v", r.c.ID, err)
		return
	}
	if err := settings.Set(context.WithoutCancel(ctx), marker, "1"); err != nil {
		applog.Infof("[x] failed to remember streaming limit warning for %s: %v", r.c.ID, err)
	}
}
