package service

import (
	"context"
	"strings"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

func (s *AlertService) nativeAuthentication(ctx context.Context, db persistence.ChannelStore, c channel.Connection, failed bool) {
	// X manages its own OAuth alerts, including posting-only connections.
	if c.Provider != "email" && !channel.IsBot(c.Provider) {
		return
	}
	ctx = persistence.WithServerMaintenance(ctx)
	projects, err := db.AssignedProjects(ctx, c.ID, true)
	if err != nil {
		if ctx.Err() == nil {
			applog.Infof("[channels] failed to load projects for connection %s: %v", c.ID, err)
		}
		return
	}
	const source = "channel_auth"
	key := source + ":" + c.ID
	name := c.DisplayName
	if name == "" {
		name = c.Account
	}
	provider := strings.ToUpper(c.Provider[:1]) + c.Provider[1:]
	for _, project := range projects {
		if failed {
			a := &models.Alert{ProjectID: project, Source: source, IdempotencyKey: key, Severity: models.SeverityWarning,
				Title:   provider + " authentication failed for " + name,
				Message: "Check the credentials for this account in Channels → Connections and reconnect it to restore messaging."}
			err = s.createOperationalAlert(ctx, a, source, "/alerts")
		} else {
			err = s.clearOperationalAlert(ctx, project, key, source)
		}
		if err != nil && ctx.Err() == nil {
			applog.Infof("[channels] failed to update authentication alert for connection %s: %v", c.ID, err)
		}
	}
}
