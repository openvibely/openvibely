package service

import (
	"context"
	"strings"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// Only the local connection monitor and OAuth service write these incidents.
// They are never project actions or remote RPC methods.
type connectionAlertStore interface {
	SetConnectionAlert(context.Context, channel.Connection, string, string, string, bool) (bool, error)
}

func (s *AlertService) connectionAuthentication(ctx context.Context, c channel.Connection, failed bool) {
	if s == nil || (c.Provider != "email" && c.Provider != "x" && !channel.IsBot(c.Provider)) {
		return
	}
	repo := s.alertRepo
	if local, ok := repo.(interface{ Local() persistence.AlertStore }); ok {
		repo = local.Local()
	}
	store, ok := repo.(connectionAlertStore)
	if !ok {
		return
	}
	name := c.DisplayName
	if name == "" {
		name = c.Account
	}
	source := "channel_auth"
	title := strings.ToUpper(c.Provider[:1]) + c.Provider[1:] + " authentication failed for " + name
	message := "An organization owner or admin needs to check the credentials in Channels → Connections and reconnect this account."
	if c.Provider == "x" {
		source = xReconnect
		name = c.Account
		if xHandle.MatchString(c.DisplayName) {
			name = "@" + c.DisplayName
		}
		title = "X account " + name + " requires reconnection."
		message = "X rejected this account’s authorization. An organization owner or admin needs to reconnect it to resume posting and scheduled sends."
	}
	changed, err := store.SetConnectionAlert(persistence.WithServerMaintenance(ctx), c, source, title, message, failed)
	if err != nil && ctx.Err() == nil {
		applog.Infof("[channels] failed to update authentication alert for connection %s: %v", c.ID, err)
	}
	if changed && s.broadcaster != nil {
		s.broadcaster.PublishOrganizationAlertsChanged(c.OwnerID, "")
	}
}

func (s *AlertService) notifyConnectionAccess(ctx context.Context) {
	if p, ok := models.PrincipalFromContext(ctx); ok && s != nil && s.broadcaster != nil {
		s.broadcaster.PublishOrganizationAlertsChanged(p.OrgID, "")
	}
}
