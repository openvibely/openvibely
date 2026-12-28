package handler

import (
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/service"
	"github.com/openvibely/openvibely/internal/service/authz"
)

type channelOAuthFlow struct {
	slack                   service.SlackConsent
	project                 string
	provider, userID, orgID string
	expires                 time.Time
}

// Pending connection state is single-use and process-local: restart requires a
// new connection attempt, never a fallback to the callback browser's identity.
func (h *Handler) bindChannelOAuth(c echo.Context, provider, destination string) (string, error) {
	if h.projectAccessSvc == nil && (provider != "slack" || !h.channelMessageRouter.ManagedBots()) {
		return destination, nil
	}
	if err := h.requireCurrentOrgAdmin(c); err != nil {
		return "", err
	}
	actor, ok := models.PrincipalFromContext(h.projectRuntimePrincipalContext(c.Request().Context()))
	if !ok || actor.UserID == "" || actor.OrgID == "" {
		return "", authz.ErrDenied
	}
	u, err := url.Parse(destination)
	if err != nil {
		return "", err
	}
	q := u.Query()
	state := q.Get("state")
	if state == "" {
		var nonce [32]byte
		if _, err := rand.Read(nonce[:]); err != nil {
			return "", err
		}
		state = hex.EncodeToString(nonce[:])
		q.Set("state", state)
		u.RawQuery = q.Encode()
	}
	h.channelOAuthMu.Lock()
	defer h.channelOAuthMu.Unlock()
	if h.channelOAuthFlows == nil {
		h.channelOAuthFlows = make(map[string]channelOAuthFlow)
	}
	now := time.Now()
	for key, flow := range h.channelOAuthFlows {
		if !now.Before(flow.expires) {
			delete(h.channelOAuthFlows, key)
		}
	}
	if _, exists := h.channelOAuthFlows[state]; exists {
		return "", authz.ErrDenied
	}
	if len(h.channelOAuthFlows) >= 256 {
		return "", authz.ErrDenied
	}
	h.channelOAuthFlows[state] = channelOAuthFlow{provider: provider, userID: actor.UserID, orgID: actor.OrgID, expires: now.Add(10 * time.Minute)}
	return u.String(), nil
}

func (h *Handler) consumeChannelOAuth(c echo.Context, provider string) error {
	if h.projectAccessSvc == nil && (provider != "slack" || !h.channelMessageRouter.ManagedBots()) {
		return nil
	}
	state := c.QueryParam("state")
	h.channelOAuthMu.Lock()
	flow, ok := h.channelOAuthFlows[state]
	if ok {
		delete(h.channelOAuthFlows, state)
	}
	h.channelOAuthMu.Unlock()
	if !ok || flow.provider != provider || !time.Now().Before(flow.expires) {
		return authz.ErrDenied
	}
	// The browser returning from the provider may have changed sessions.
	ctx := models.WithPrincipal(c.Request().Context(), models.Principal{UserID: flow.userID, OrgID: flow.orgID})
	if h.projectAccessSvc != nil {
		if err := h.requireOAuthActor(ctx, flow.userID); err != nil {
			return err
		}
	}
	c.Set("channelFlow", flow)
	c.SetRequest(c.Request().WithContext(ctx))
	return nil
}
