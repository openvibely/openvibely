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
	xStreamAuth   = "x_stream_auth"
	xStreamBudget = "x_stream_budget"
)

func (r *xRuntime) streamAlert(ctx context.Context, source string, active bool) {
	if r.alerts == nil {
		return
	}
	o, err := r.db.Inbound(ctx, r.c.ID, "", r.c.Account)
	if err != nil || o.Revision != r.c.Revision {
		return
	}
	if err = r.alerts.xStreamAlert(ctx, o.Project, r.c, source, active); err != nil && ctx.Err() == nil {
		applog.Infof("[x] failed to update stream alert for connection %s: %v", r.c.ID, err)
	}
}

func (s *AlertService) xStreamAlert(ctx context.Context, project string, c channel.Connection, source string, active bool) error {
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
	if source == xStreamBudget {
		a.Title = "X charges may continue for " + name + ". Subscription removal failed."
		a.Message = "Mention intake is paused, but X has not confirmed removal of the mention subscription. OpenVibely retries automatically unless authorization is invalid. If reauthorization is required, restore access or remove the subscription directly in X."
	}
	return s.createOperationalAlert(ctx, a, source, "/alerts")
}
