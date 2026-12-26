package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/openvibely/openvibely/internal/applog"
	llmoauth "github.com/openvibely/openvibely/internal/llm/oauth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/oauthrefresh"
	"github.com/openvibely/openvibely/internal/persistence"
)

const (
	oauthBackgroundRefreshInterval       = 15 * time.Minute
	oauthBackgroundRefreshMinTTL         = time.Hour
	oauthBackgroundIdentityLookupTimeout = 10 * time.Second
)

// OAuthRefreshService schedules independent model and channel credential checks.
type OAuthRefreshService struct {
	repo             persistence.LLMConfigStore
	manager          *llmoauth.Manager
	anthropicRefresh llmoauth.RefreshFunc
	openAIRefresh    llmoauth.RefreshFunc
	geminiRefresh    llmoauth.RefreshFunc
	identityResolver func(context.Context, string) (AnthropicOAuthIdentity, error)
	openAIIdentity   OpenAIOAuthIdentityResolver
	identityTimeout  time.Duration
	afterRefresh     func(context.Context, bool)
	interval         time.Duration
	wg               sync.WaitGroup
	channels         []func(context.Context, time.Duration) error
}

func NewOAuthRefreshService(repo persistence.LLMConfigStore, manager *llmoauth.Manager) *OAuthRefreshService {
	if manager == nil {
		manager = llmoauth.NewManager(repo)
	}
	return &OAuthRefreshService{
		repo:             repo,
		manager:          manager,
		anthropicRefresh: llmoauth.AnthropicRefreshFunc(),
		openAIRefresh:    llmoauth.OpenAIRefreshFunc(),
		geminiRefresh:    llmoauth.GeminiRefreshFunc(),
		openAIIdentity:   ResolveVerifiedOpenAIOAuthIdentity,
		identityTimeout:  oauthBackgroundIdentityLookupTimeout,
		interval:         oauthBackgroundRefreshInterval,
	}
}

func (s *OAuthRefreshService) SetRefreshers(anthropicRefresh, openAIRefresh llmoauth.RefreshFunc) {
	if anthropicRefresh != nil {
		s.anthropicRefresh = anthropicRefresh
	}
	if openAIRefresh != nil {
		s.openAIRefresh = openAIRefresh
	}
}

func (s *OAuthRefreshService) SetAnthropicIdentityResolver(resolver func(context.Context, string) (AnthropicOAuthIdentity, error)) {
	s.identityResolver = resolver
}

func (s *OAuthRefreshService) SetOpenAIIdentityResolver(resolver OpenAIOAuthIdentityResolver) {
	s.openAIIdentity = resolver
}

// SetAfterRefresh installs a nonblocking hook invoked after each credential check.
// The hook receives true only for the initial startup check.
func (s *OAuthRefreshService) SetAfterRefresh(hook func(context.Context, bool)) {
	s.afterRefresh = hook
}

// RegisterChannel adds an idle grant check before Start.
func (s *OAuthRefreshService) RegisterChannel(check func(context.Context, time.Duration) error) {
	s.channels = append(s.channels, check)
}

func (s *OAuthRefreshService) Start(ctx context.Context) {
	if s == nil {
		return
	}
	if s.repo != nil && s.manager != nil {
		s.schedule(ctx, "models", s.RunOnce, s.afterRefresh)
	}
	for _, check := range s.channels {
		s.schedule(ctx, "channels", func(ctx context.Context) error { return check(ctx, oauthBackgroundRefreshMinTTL) }, nil)
	}
}

func (s *OAuthRefreshService) schedule(ctx context.Context, kind string, check func(context.Context) error, after func(context.Context, bool)) {
	s.wg.Go(func() {
		oauthrefresh.Schedule(ctx, s.interval, func(startup bool) error {
			err := check(ctx)
			if err != nil && ctx.Err() == nil {
				applog.Infof("[oauth-refresh] %s background refresh completed with errors: %v", kind, err)
			}
			if ctx.Err() == nil && after != nil {
				after(ctx, startup)
			}
			return err
		})
	})
}

func (s *OAuthRefreshService) Stop() {
	if s != nil {
		s.wg.Wait()
	}
}

func (s *OAuthRefreshService) RunOnce(ctx context.Context) error {
	if s == nil || s.repo == nil || s.manager == nil {
		return fmt.Errorf("OAuth refresh service is not configured")
	}
	if _, scoped := persistence.MaintenanceOrg(ctx); scoped {
		return s.refreshOrganization(ctx)
	}
	if inventory, ok := s.repo.(interface {
		OAuthOrganizations(context.Context) ([]string, error)
	}); ok {
		if _, identified := models.PrincipalFromContext(ctx); !identified {
			ids, err := inventory.OAuthOrganizations(persistence.WithServerMaintenance(ctx))
			if err != nil {
				return err
			}
			var failures []error
			for _, id := range ids {
				if err := s.refreshOrganization(persistence.WithMaintenanceOrg(ctx, id)); err != nil {
					failures = append(failures, err)
				}
			}
			return errors.Join(failures...)
		}
	}
	return s.refreshOrganization(ctx)
}
func (s *OAuthRefreshService) refreshOrganization(ctx context.Context) error {
	configs, err := s.repo.ListRefreshableOAuth(ctx)
	if err != nil {
		return fmt.Errorf("list OAuth model configurations: %w", err)
	}
	var refreshErrors []error
	processedConnections := map[string]struct{}{}
	for _, cfg := range configs {
		current, loadErr := s.repo.GetByID(ctx, cfg.ID)
		if loadErr != nil {
			refreshErrors = append(refreshErrors, loadErr)
			continue
		}
		if current == nil {
			continue
		}
		cfg = *current
		if _, seen := processedConnections[cfg.OAuthConnectionID]; seen {
			continue
		}
		processedConnections[cfg.OAuthConnectionID] = struct{}{}
		if cfg.AuthMethod != models.AuthMethodOAuth || cfg.OAuthNeedsReauth || strings.TrimSpace(cfg.OAuthAccessToken) == "" || strings.TrimSpace(cfg.OAuthRefreshToken) == "" {
			continue
		}
		var refresh llmoauth.RefreshFunc
		switch cfg.Provider {
		case models.ProviderAnthropic:
			refresh = s.anthropicRefresh
		case models.ProviderOpenAI:
			refresh = s.openAIRefresh
		case models.ProviderGemini:
			refresh = s.geminiRefresh
		default:
			continue
		}
		fresh, refreshErr := s.manager.EnsureFresh(ctx, cfg, oauthBackgroundRefreshMinTTL, refresh)
		if refreshErr != nil {
			if errors.Is(refreshErr, llmoauth.ErrReauthenticationRequired) {
				continue
			}
			refreshErrors = append(refreshErrors, refreshErr)
			continue
		}
		if cfg.Provider == models.ProviderAnthropic && s.identityResolver != nil {
			identityCtx, cancelIdentity := context.WithTimeout(ctx, s.identityTimeout)
			identity, identityErr := s.identityResolver(identityCtx, fresh.OAuthAccessToken)
			cancelIdentity()
			if identityErr == nil {
				updated, updateErr := s.repo.UpdateLinkedOAuthConnectionProfileIfRevision(
					ctx, fresh.ID, fresh.OAuthConnectionID, fresh.OAuthConfigRevision, fresh.Provider,
					identity.AccountID, identity.DisplayName, identity.PrincipalHash,
				)
				if updateErr != nil {
					refreshErrors = append(refreshErrors, updateErr)
				} else if !updated {
					refreshErrors = append(refreshErrors, fmt.Errorf("OAuth connection changed while its provider profile was being resolved"))
				}
			}
		} else if cfg.Provider == models.ProviderOpenAI && s.openAIIdentity != nil {
			identityCtx, cancelIdentity := context.WithTimeout(ctx, s.identityTimeout)
			identity, identityErr := s.openAIIdentity(identityCtx, fresh.OAuthAccessToken)
			cancelIdentity()
			if identityErr == nil && identity.PrincipalHash != "" {
				updated, updateErr := s.repo.UpdateLinkedOAuthConnectionProfileIfRevision(
					ctx, fresh.ID, fresh.OAuthConnectionID, fresh.OAuthConfigRevision, fresh.Provider,
					identity.AccountID, identity.DisplayName, identity.PrincipalHash,
				)
				if updateErr != nil {
					refreshErrors = append(refreshErrors, updateErr)
				} else if !updated {
					refreshErrors = append(refreshErrors, fmt.Errorf("OAuth connection changed while its OpenAI identity was being resolved"))
				}
			}
		}
	}
	if s.openAIIdentity != nil {
		staleConfigs, staleErr := s.repo.ListUnrefreshableOpenAIOAuth(ctx)
		if staleErr != nil {
			refreshErrors = append(refreshErrors, staleErr)
		} else {
			for _, stale := range staleConfigs {
				principalHash := ""
				if stale.PrincipalVerified {
					principalHash = strings.TrimSpace(stale.PrincipalHash)
				}
				if principalHash == "" {
					identityCtx, cancelIdentity := context.WithTimeout(ctx, s.identityTimeout)
					identity, identityErr := s.openAIIdentity(identityCtx, stale.OAuthAccessToken)
					cancelIdentity()
					if identityErr != nil || identity.PrincipalHash == "" {
						continue
					}
					principalHash = identity.PrincipalHash
				}
				_, adoptErr := s.repo.AdoptUnrefreshableOpenAIConnectionIfPrincipalMatches(
					ctx, stale.ID, stale.OAuthConnectionID, stale.OAuthConfigRevision, principalHash,
				)
				if adoptErr != nil {
					refreshErrors = append(refreshErrors, adoptErr)
				}
			}
		}
	}
	return errors.Join(refreshErrors...)
}
