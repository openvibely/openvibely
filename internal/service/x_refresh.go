package service

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/oauthrefresh"
	"github.com/openvibely/openvibely/internal/persistence"
)

type xCredential struct {
	g persistence.XGrant
	t xToken
}

func (x *XAccounts) token(ctx context.Context, c channel.Connection) (persistence.XGrant, xToken, error) {
	v, err := x.ensureToken(ctx, c, "", time.Minute)
	return v.g, v.t, err
}

func (x *XAccounts) ensureToken(ctx context.Context, c channel.Connection, rejected string, minTTL time.Duration) (xCredential, error) {
	return x.refreshCredential(ctx, c, rejected, minTTL, false)
}

// Cleanup callers hold the connection lock and may only refresh a disabled
// grant while it still owns a subscription. Normal callers require enabled.
func (x *XAccounts) refreshCredential(ctx context.Context, c channel.Connection, rejected string, minTTL time.Duration, cleanup bool) (xCredential, error) {
	var current xCredential
	observe := func() (xCredential, bool, error) {
		g, err := x.db.XLoad(ctx, c.ID)
		if err != nil {
			return xCredential{}, false, err
		}
		var t xToken
		if g.C.Enabled == cleanup || (cleanup && g.Subscription == "") || g.C.Revision != c.Revision || g.C.Account != c.Account || g.C.Scope != c.Scope || g.C.OwnerID != c.OwnerID || g.Problem == "reauthorize" || x.unseal(grantLabel(g.C), g.Token, &t) != nil {
			return xCredential{}, false, channel.ErrTerminal
		}
		current = xCredential{g, t}
		if oauthrefresh.Fresh(t.Access, rejected, time.Unix(t.Until, 0), minTTL) {
			return current, true, nil
		}
		return current, false, nil
	}
	if v, done, err := observe(); done || err != nil {
		return v, err
	}
	grant := oauthrefresh.Grant[xCredential]{Store: x.db, ID: c.ID, Observe: observe}
	grant.Rotate = func() (xCredential, error) {
		// Serialize with local consent changes and disconnects as well as other refreshes.
		if !cleanup {
			defer x.lock(c.ID)()
		}
		if v, done, err := observe(); done || err != nil {
			return v, err
		}
		g, t := current.g, current.t
		var next xToken
		if err := x.oauth(ctx, g, "token", url.Values{"grant_type": {"refresh_token"}, "refresh_token": {t.Refresh}}, &next); err != nil {
			var retry channel.RetryAfter
			if errors.Is(err, errXTransport) || errors.As(err, &retry) {
				err = errors.Join(channel.ErrRefreshPending, err)
			}
			return current, err
		}
		if next.Scope == "" {
			next.Scope = t.Scope
		}
		if next.Refresh == "" {
			next.Refresh = t.Refresh
		}
		if !next.valid(strings.Fields(t.Scope)) {
			return current, errors.Join(channel.ErrRefreshPending, errXTransport)
		}
		// After rotation a canceled caller must not discard the replacement grant.
		save, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		g.Token = x.seal(grantLabel(g.C), next)
		if err := x.db.XRotate(save, g, g.Token); err != nil {
			return current, err
		}
		g.Version++
		return xCredential{g, next}, nil
	}
	grant.Reauthorize = func() error {
		save := context.WithoutCancel(ctx)
		if !cleanup {
			defer x.lock(c.ID)()
		}
		if err := x.db.XProblem(save, current.g, "reauthorize"); err != nil {
			return err
		}
		// Disabled cleanup has its own subscription warning.
		if !cleanup {
			x.reconnectAlert(save, current.g.C, true)
		}
		return nil
	}
	v, err := x.refresh.Refresh(ctx, fmt.Sprintf("%s:%d:%t", c.ID, c.Revision, cleanup), grant)
	if errors.Is(err, oauthrefresh.ErrReauthenticationRequired) {
		return v, channel.ErrTerminal
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return v, errors.Join(channel.ErrRefreshPending, err)
	}
	return v, err
}

// RefreshGrants maintains idle accounts without reading any X event endpoints.
func (x *XAccounts) RefreshGrants(ctx context.Context, minTTL time.Duration) error {
	if !x.base.startAllowed() {
		return nil
	}
	inventory := persistence.WithServerMaintenance(ctx)
	all, err := x.db.Desired(inventory)
	if err != nil {
		return err
	}
	var failures []error
	for _, c := range all {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if c.Provider != "x" || c.Legacy || !c.Enabled || c.CredentialRef != "x_grants" {
			continue
		}
		refreshCtx := ctx
		if persistence.ServerMaintenance(inventory) {
			if c.OwnerKind != "organization" || c.OwnerID == "" {
				continue
			}
			refreshCtx = persistence.WithMaintenanceOrg(ctx, c.OwnerID)
		}
		if _, err := x.ensureToken(refreshCtx, c, "", minTTL); err != nil && !errors.Is(err, channel.ErrTerminal) {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}
