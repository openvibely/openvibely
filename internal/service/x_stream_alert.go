package service

import (
	"context"
	"errors"
	"fmt"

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
)

// Posting-only accounts can be assigned to projects without an inbound route.
func (x *XAccounts) reconnectAlert(ctx context.Context, c channel.Connection, active bool) {
	if x.alerts == nil {
		return
	}
	projects, err := x.db.XAssignedProjects(ctx, c.ID)
	if err != nil {
		applog.Infof("[x] failed to load projects for connection %s: %v", c.ID, err)
		return
	}
	for _, project := range projects {
		if err := x.alerts.xAccountAlert(ctx, project, c, xReconnect, active); err != nil {
			applog.Infof("[x] failed to update reconnect alert for connection %s: %v", c.ID, err)
		}
	}
}

func (r *xRuntime) streamAlert(ctx context.Context, source string, active bool) {
	if r.alerts == nil {
		return
	}
	o, err := r.db.Inbound(ctx, r.c.ID, "", r.c.Account)
	if err != nil || o.Revision != r.c.Revision {
		return
	}
	if err = r.alerts.xAccountAlert(ctx, o.Project, r.c, source, active); err != nil && ctx.Err() == nil {
		applog.Infof("[x] failed to update stream alert for connection %s: %v", r.c.ID, err)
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
