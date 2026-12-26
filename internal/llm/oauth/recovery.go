package oauth

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/oauthrefresh"
	"github.com/openvibely/openvibely/internal/persistence"
)

// ErrReauthenticationRequired marks a refresh-token failure that cannot recover
// without reconnecting the model configuration.
var ErrReauthenticationRequired = oauthrefresh.ErrReauthenticationRequired

// TokenSet is a provider-neutral OAuth token refresh result.
type TokenSet struct {
	AccessToken  string
	RefreshToken string
	ExpiresAt    int64
	AccountID    string
}

// RefreshFunc refreshes the selected config's OAuth tokens using its current refresh token.
type RefreshFunc func(ctx context.Context, cfg models.LLMConfig) (TokenSet, error)

// Manager coordinates OAuth refresh for provider adapters. It reloads the exact
// selected model and serializes refresh-token rotation in-process and across
// processes at the linked connection boundary.
type Manager struct {
	repo persistence.LLMConfigStore

	refresh oauthrefresh.Manager[models.LLMConfig]
}

func NewManager(repo persistence.LLMConfigStore) *Manager {
	return &Manager{repo: repo}
}

func (m *Manager) EnsureFresh(ctx context.Context, cfg models.LLMConfig, minTTL time.Duration, refresh RefreshFunc) (models.LLMConfig, error) {
	if !cfg.IsOAuth() || strings.TrimSpace(cfg.OAuthAccessToken) == "" {
		return cfg, nil
	}
	if cfg.OAuthNeedsReauth {
		return cfg, ErrReauthenticationRequired
	}
	if oauthrefresh.Fresh(cfg.OAuthAccessToken, "", time.UnixMilli(cfg.OAuthExpiresAt), minTTL) {
		return cfg, nil
	}
	fresh, err := m.refreshSelected(ctx, cfg, "", minTTL, refresh)
	if err != nil {
		return cfg, err
	}
	return fresh, nil
}

// RecoverUnauthorized reloads/refreshes the exact selected config after a 401.
// It returns recovered=false when no token change was available.
func (m *Manager) RecoverUnauthorized(ctx context.Context, cfg models.LLMConfig, tokenUsed string, refresh RefreshFunc) (models.LLMConfig, bool, error) {
	if !cfg.IsOAuth() || strings.TrimSpace(tokenUsed) == "" {
		return cfg, false, nil
	}
	fresh, err := m.refreshSelected(ctx, cfg, tokenUsed, 0, refresh)
	if err != nil {
		return cfg, false, err
	}
	return fresh, fresh.OAuthAccessToken != "" && fresh.OAuthAccessToken != tokenUsed, nil
}

func (m *Manager) refreshSelected(ctx context.Context, cfg models.LLMConfig, tokenUsed string, minTTL time.Duration, refresh RefreshFunc) (models.LLMConfig, error) {
	if m == nil || m.repo == nil {
		return cfg, fmt.Errorf("OAuth recovery unavailable for model config %q (provider=%s model=%s)", cfg.Name, cfg.Provider, cfg.Model)
	}
	if strings.TrimSpace(cfg.ID) == "" {
		return cfg, fmt.Errorf("OAuth refresh requires selected model config id for %q", cfg.Name)
	}
	if refresh == nil {
		return cfg, fmt.Errorf("OAuth refresh not implemented for model config %q (provider=%s model=%s)", cfg.Name, cfg.Provider, cfg.Model)
	}

	ownerID := cfg.ID
	if strings.TrimSpace(cfg.OAuthConnectionID) != "" {
		ownerID = cfg.OAuthConnectionID
	}
	key := string(cfg.Provider) + ":" + ownerID
	var loaded *models.LLMConfig
	grant := oauthrefresh.Grant[models.LLMConfig]{Store: m.repo, ID: ownerID}
	grant.Observe = func() (models.LLMConfig, bool, error) {
		var loadErr error
		loaded, loadErr = m.repo.GetByID(ctx, cfg.ID)
		if loadErr != nil {
			return cfg, false, fmt.Errorf("reload selected OAuth config %q (provider=%s model=%s): %w", cfg.Name, cfg.Provider, cfg.Model, loadErr)
		}
		if loaded == nil {
			return cfg, false, fmt.Errorf("selected OAuth config %q (provider=%s model=%s) no longer exists", cfg.Name, cfg.Provider, cfg.Model)
		}
		if loaded.Provider != cfg.Provider || loaded.AuthMethod != models.AuthMethodOAuth {
			return cfg, false, fmt.Errorf("selected OAuth config changed authentication context for %q", cfg.Name)
		}
		if strings.TrimSpace(cfg.OAuthConnectionID) != "" && loaded.OAuthConnectionID != cfg.OAuthConnectionID {
			return cfg, false, fmt.Errorf("selected OAuth config changed account connection for %q", cfg.Name)
		}
		if loaded.OAuthNeedsReauth {
			return *loaded, false, ErrReauthenticationRequired
		}
		return *loaded, oauthrefresh.Fresh(loaded.OAuthAccessToken, tokenUsed, time.UnixMilli(loaded.OAuthExpiresAt), minTTL), nil
	}
	grant.Reauthorize = func() error {
		var changed bool
		var markErr error
		if loaded.OAuthConnectionID != "" {
			changed, markErr = m.repo.MarkLinkedOAuthConnectionNeedsReauthIfRevision(ctx, loaded.ID, loaded.OAuthConnectionID, loaded.OAuthConfigRevision, loaded.Provider)
		} else {
			changed, markErr = m.repo.MarkOAuthNeedsReauthIfRevision(ctx, loaded.ID, loaded.OAuthConfigRevision, loaded.Provider)
		}
		if markErr != nil {
			return fmt.Errorf("persist OAuth reauthentication state for model config %q: %w", loaded.Name, markErr)
		}
		if !changed {
			return fmt.Errorf("model config %q changed while OAuth refresh was in progress", loaded.Name)
		}
		return nil
	}
	grant.Rotate = func() (models.LLMConfig, error) {
		if strings.TrimSpace(loaded.OAuthRefreshToken) == "" {
			return *loaded, fmt.Errorf("OAuth refresh unavailable for model config %q (provider=%s model=%s): missing refresh token", loaded.Name, loaded.Provider, loaded.Model)
		}
		tokens, refreshErr := refresh(ctx, *loaded)
		if refreshErr != nil {
			if errors.Is(refreshErr, ErrReauthenticationRequired) {
				return *loaded, ErrReauthenticationRequired
			}
			return *loaded, fmt.Errorf("OAuth token refresh failed for model config %q (provider=%s model=%s): %w", loaded.Name, loaded.Provider, loaded.Model, refreshErr)
		}
		if strings.TrimSpace(tokens.AccessToken) == "" {
			return *loaded, fmt.Errorf("OAuth token refresh failed for model config %q (provider=%s model=%s): refresh response missing access token", loaded.Name, loaded.Provider, loaded.Model)
		}
		if strings.TrimSpace(tokens.RefreshToken) == "" {
			tokens.RefreshToken = loaded.OAuthRefreshToken
		}
		if tokens.ExpiresAt == 0 {
			tokens.ExpiresAt = loaded.OAuthExpiresAt
		}

		var changed bool
		var err error
		if loaded.OAuthConnectionID != "" {
			if tokens.AccountID != "" {
				changed, err = m.repo.UpdateLinkedOAuthConnectionTokensIfRevision(ctx, loaded.ID, loaded.OAuthConnectionID, loaded.OAuthConfigRevision, loaded.Provider, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt, tokens.AccountID)
			} else {
				changed, err = m.repo.UpdateLinkedOAuthConnectionTokensIfRevision(ctx, loaded.ID, loaded.OAuthConnectionID, loaded.OAuthConfigRevision, loaded.Provider, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt)
			}
		} else if tokens.AccountID != "" {
			changed, err = m.repo.UpdateStandardOAuthTokensIfRevision(ctx, loaded.ID, loaded.OAuthConfigRevision, loaded.Provider, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt, tokens.AccountID)
		} else {
			changed, err = m.repo.UpdateStandardOAuthTokensIfRevision(ctx, loaded.ID, loaded.OAuthConfigRevision, loaded.Provider, tokens.AccessToken, tokens.RefreshToken, tokens.ExpiresAt)
		}
		if err != nil {
			return *loaded, fmt.Errorf("persist refreshed OAuth tokens for model config %q (provider=%s model=%s): %w", loaded.Name, loaded.Provider, loaded.Model, err)
		}
		if !changed {
			return *loaded, fmt.Errorf("model config %q changed while OAuth refresh was in progress", loaded.Name)
		}

		loaded.OAuthAccessToken = tokens.AccessToken
		loaded.OAuthRefreshToken = tokens.RefreshToken
		loaded.OAuthExpiresAt = tokens.ExpiresAt
		loaded.OAuthNeedsReauth = false
		if tokens.AccountID != "" {
			loaded.OAuthAccountID = tokens.AccountID
		}
		applog.Infof("[oauth-recovery] refreshed selected config provider=%s model=%s expires=%s", loaded.Provider, loaded.Model, time.UnixMilli(loaded.OAuthExpiresAt).Format(time.RFC3339))
		return *loaded, nil
	}
	fresh, err := m.refresh.Refresh(ctx, key, grant)
	if err != nil {
		return cfg, err
	}
	if strings.TrimSpace(cfg.OAuthConnectionID) == "" {
		return fresh, nil
	}
	current, loadErr := m.repo.GetByID(ctx, cfg.ID)
	if loadErr != nil {
		return cfg, fmt.Errorf("reload selected OAuth config %q after shared refresh: %w", cfg.Name, loadErr)
	}
	if current == nil {
		return cfg, fmt.Errorf("selected OAuth config %q no longer exists after shared refresh", cfg.Name)
	}
	if current.Provider != cfg.Provider || current.AuthMethod != models.AuthMethodOAuth || current.OAuthConnectionID != cfg.OAuthConnectionID {
		return cfg, fmt.Errorf("selected OAuth config changed account connection for %q", cfg.Name)
	}
	return *current, nil
}
