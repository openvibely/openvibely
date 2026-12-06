package service

import (
	"context"
	"net/http"
	"time"

	"github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service/providerdiscovery"
)

// SyncManagedGuest completes initial setup and retries persisted incomplete setup.
// Credentials are saved before discovery, so an outage does not mint new guests.
func SyncManagedGuest(ctx context.Context, repo persistence.LLMConfigStore, client *http.Client) error {
	providers, err := repo.ListProviderConnections(ctx)
	if err != nil {
		return err
	}
	for _, p := range providers {
		if !p.Guest {
			continue
		}
		cfg, err := repo.GetByID(ctx, p.ConfigID)
		if err != nil {
			return err
		}
		if cfg == nil {
			continue
		}
		if cfg.OAuthNeedsReauth {
			continue
		}
		if p.FetchedAt != nil && time.Since(*p.FetchedAt) < 6*time.Hour && cfg.OAuthExpiresAt > time.Now().Add(managedinference.GuestRenewalMargin).UnixMilli() {
			continue
		}
		fresh, err := managedinference.EnsureGuest(ctx, repo, *cfg, client)
		if err == nil {
			cfg = &fresh
			catalog, fetchErr := (providerdiscovery.Client{HTTP: managedinference.GuestHTTPClient(client, repo, *cfg)}).Fetch(ctx, *cfg)
			err = fetchErr
			if err == nil {
				err = repo.SaveProviderCatalogIfCurrent(ctx, p.ID, catalog, "live", cfg.DiscoveryFingerprint())
			}
		}
		if err != nil {
			_ = repo.SetProviderDiscoveryErrorIfCurrent(ctx, p.ID, err.Error(), cfg.DiscoveryFingerprint())
			return err
		}
	}
	return nil
}

// StartManagedGuest runs independently of the splash/UI. Each attempt is bounded
// and cancellation follows server shutdown. The first attempt starts immediately.
func StartManagedGuest(ctx context.Context, repo persistence.LLMConfigStore, changed func()) <-chan struct{} {
	first := make(chan struct{})
	go func() {
		firstPending := true
		defer func() {
			if firstPending {
				close(first)
			}
		}()
		delay := time.Duration(0)
		retry := 5 * time.Second
		for {
			if delay > 0 {
				timer := time.NewTimer(delay)
				select {
				case <-ctx.Done():
					timer.Stop()
					return
				case <-timer.C:
				}
			}
			providers, err := repo.ListProviderConnections(ctx)
			if err == nil {
				hasGuest := false
				for _, p := range providers {
					hasGuest = hasGuest || p.Guest
				}
				if !hasGuest {
					return
				}
			}
			work, cancel := context.WithTimeout(ctx, 30*time.Second)
			err = SyncManagedGuest(work, repo, customauth.NewHTTPClient(10*time.Second, false))
			cancel()
			if firstPending {
				close(first)
				firstPending = false
			}
			if ctx.Err() != nil {
				return
			}
			if changed != nil {
				changed()
			}
			if err != nil {
				delay = retry
				retry *= 2
				if retry > 5*time.Minute {
					retry = 5 * time.Minute
				}
			} else {
				delay = 5 * time.Minute
				retry = 5 * time.Second
			}
		}
	}()
	return first
}
