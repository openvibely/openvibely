package customauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// ErrReauthenticationRequired means another refresh cannot recover this sign-in.
var ErrReauthenticationRequired = errors.New("Reconnect Required: OAuth refresh token is no longer valid")

// PersistRefreshFailure only marks the credential generation used by the failed
// request. A late failure must not invalidate a newly reconnected account.
func PersistRefreshFailure(ctx context.Context, store persistence.OAuthRefreshStore, cfg models.LLMConfig, refreshErr error) error {
	if !errors.Is(refreshErr, ErrReauthenticationRequired) {
		return refreshErr
	}
	var changed bool
	var err error
	if cfg.OAuthConnectionID != "" {
		changed, err = store.MarkLinkedOAuthConnectionNeedsReauthIfRevision(ctx, cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, cfg.Provider)
	} else {
		changed, err = store.MarkOAuthNeedsReauthIfRevision(ctx, cfg.ID, cfg.OAuthConfigRevision, cfg.Provider)
	}
	applog.Infof("[provider-oauth] reconnect decision provider=%s config=%s connection=%s revision=%d reason=invalid_grant applied=%t persistence_failed=%t", cfg.Provider, cfg.ID, cfg.OAuthConnectionID, cfg.OAuthConfigRevision, changed, err != nil)
	if err != nil {
		return fmt.Errorf("persist OAuth reconnect state: %w", err)
	}
	if !changed {
		return fmt.Errorf("OAuth configuration changed during token refresh")
	}
	return refreshErr
}

// RefreshForConfig records credential lifecycle events without logging tokens,
// endpoint URLs, response bodies, or potentially credential-bearing error text.
func RefreshForConfig(ctx context.Context, client *http.Client, cfg Config, agent models.LLMConfig, source string) (TokenSet, error) {
	start := time.Now()
	applog.Infof("[provider-oauth] refresh started source=%s provider=%s config=%s connection=%s revision=%d expires_at=%d", source, agent.Provider, agent.ID, agent.OAuthConnectionID, agent.OAuthConfigRevision, agent.OAuthExpiresAt)
	tokens, err := Refresh(ctx, client, cfg, agent.OAuthRefreshToken, RefreshOptions{ClientID: agent.OAuthClientID, ClientSecret: agent.OAuthClientSecret})
	outcome := "success"
	switch {
	case errors.Is(err, ErrReauthenticationRequired):
		outcome = "invalid_grant"
	case errors.Is(err, context.Canceled):
		outcome = "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		outcome = "timeout"
	case err != nil:
		outcome = "failed"
	}
	applog.Infof("[provider-oauth] refresh finished source=%s provider=%s config=%s connection=%s revision=%d outcome=%s error_type=%T duration_ms=%d expires_at=%d refresh_rotated=%t", source, agent.Provider, agent.ID, agent.OAuthConnectionID, agent.OAuthConfigRevision, outcome, err, time.Since(start).Milliseconds(), tokens.ExpiresAt, err == nil && tokens.RefreshToken != agent.OAuthRefreshToken)
	return tokens, err
}
