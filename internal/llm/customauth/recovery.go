package customauth

import (
	"context"
	"errors"
	"fmt"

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
	if err != nil {
		return fmt.Errorf("persist OAuth reconnect state: %w", err)
	}
	if !changed {
		return fmt.Errorf("OAuth configuration changed during token refresh")
	}
	return refreshErr
}
