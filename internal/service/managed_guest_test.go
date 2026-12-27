package service

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/httpretry"
	"github.com/openvibely/openvibely/internal/managedinference"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/testutil/teststores"
	"github.com/stretchr/testify/require"
)

type guestRoundTrip func(*http.Request) (*http.Response, error)

func (f guestRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func guestResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}

type guestTestStore interface {
	persistence.LLMConfigStore
	BootstrapManagedGuest(context.Context) error
}

func guestStore(t *testing.T, store persistence.LLMConfigStore) guestTestStore {
	t.Helper()
	repo, ok := store.(guestTestStore)
	require.True(t, ok, "local model store must support guest bootstrap")
	return repo
}

func TestManagedGuestBootstrapLifecycle(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	path := filepath.Join(t.TempDir(), "guest.db")
	backend := teststores.OpenBackend(t, path, nil)
	repo := guestStore(t, backend.Stores().LLMConfigs)
	teststores.ClearLLMConfigs(t, repo)
	require.NoError(t, repo.BootstrapManagedGuest(ctx))
	require.NoError(t, repo.BootstrapManagedGuest(ctx))
	providers, err := repo.ListProviderConnections(ctx)
	require.NoError(t, err)
	require.Len(t, providers, 1)
	require.True(t, providers[0].Guest)
	id := providers[0].ConfigID
	var issued atomic.Int32
	var unavailable atomic.Bool
	unavailable.Store(true)
	token := "ovg_" + strings.Repeat("a", 43)
	client := &http.Client{Transport: guestRoundTrip(func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "openvibely.ai", r.URL.Host)
		switch r.URL.Path {
		case "/inference/guest/token":
			require.Equal(t, "POST", r.Method)
			require.Empty(t, r.Header.Get("Authorization"))
			number := issued.Add(1)
			issuedToken := token
			if number > 1 {
				issuedToken = "ovg_" + strings.Repeat("b", 43)
			}
			return guestResponse(200, fmt.Sprintf(`{"access_token":%q,"token_type":"Bearer","expires_in":2592000}`, issuedToken)), nil
		case "/inference/v1/models":
			require.Equal(t, "Bearer "+token, r.Header.Get("Authorization"))
			if unavailable.Load() {
				return guestResponse(503, `{"error":{"code":"pricing_unavailable"}}`), nil
			}
			return guestResponse(200, `{"data":[{"id":"paid","is_free":false,"supports_tools":true},{"id":"text-only","is_free":true,"supports_tools":false},{"id":"z-first","is_free":true,"supports_tools":true,"context_length":32768},{"id":"a-second","is_free":true,"supports_tools":true}]}`), nil
		default:
			t.Errorf("unexpected endpoint: %s", r.URL.Path)
			return guestResponse(500, `{}`), nil
		}
	})}
	// Exercise the full 503 retry path without sleeping through the backoff.
	retryCtx := httpretry.WithRetryTimer(ctx, func(time.Duration) <-chan time.Time { return time.After(0) })
	require.Error(t, SyncManagedGuest(retryCtx, repo, client))
	acquired, err := repo.TryAcquireOAuthRefreshLease(ctx, id, "next-refresh", time.Now(), time.Minute)
	require.NoError(t, err)
	require.True(t, acquired, "guest refresh must release its lease before discovery retries")
	require.NoError(t, repo.ReleaseOAuthRefreshLease(ctx, id, "next-refresh"))
	stored, err := repo.GetByID(ctx, id)
	require.NoError(t, err)
	require.Equal(t, token, stored.OAuthAccessToken)
	unavailable.Store(false)
	// Retry/restart reuses the saved credential, even after discovery failed.
	require.NoError(t, backend.Close())
	repo = guestStore(t, teststores.OpenBackend(t, path, nil).Stores().LLMConfigs)
	require.NoError(t, SyncManagedGuest(ctx, repo, client))
	require.EqualValues(t, 1, issued.Load())
	selected, err := repo.GetDefault(ctx)
	require.NoError(t, err)
	require.Equal(t, "z-first", selected.Model)
	require.True(t, selected.IsManagedGuest())
	require.Empty(t, selected.OAuthConnectionID)
	require.Equal(t, token, selected.OAuthAccessToken)
	providers, err = repo.ListProviderConnections(ctx)
	require.NoError(t, err)
	require.Len(t, providers[0].Catalog, 2)
	raw, err := json.Marshal(providers)
	require.NoError(t, err)
	require.NotContains(t, string(raw), token)
	require.NoError(t, SyncManagedGuest(ctx, repo, client))
	require.EqualValues(t, 1, issued.Load())
	// Expiration issues once, even when several requests arrive together.
	updated, err := repo.UpdateCustomOAuthTokensIfRevision(ctx, id, stored.OAuthConfigRevision, token, "", time.Now().Add(-time.Hour).UnixMilli())
	require.NoError(t, err)
	require.True(t, updated)
	selected, err = repo.GetByID(ctx, selected.ID)
	require.NoError(t, err)
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := managedinference.EnsureGuest(ctx, repo, *selected, client)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.EqualValues(t, 2, issued.Load())
	// Explicit revocation is durable and never triggers token replacement.
	revokedClient := managedinference.GuestHTTPClient(&http.Client{Transport: guestRoundTrip(func(*http.Request) (*http.Response, error) {
		return guestResponse(401, `{"error":{"code":"guest_revoked"}}`), nil
	})}, repo, *selected)
	req, err := http.NewRequestWithContext(ctx, "POST", "https://openvibely.ai/inference/v1/chat/completions", nil)
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+selected.OAuthAccessToken)
	resp, err := revokedClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	// This response used the old token and must not revoke its replacement.
	fresh, err := managedinference.EnsureGuest(ctx, repo, *selected, client)
	require.NoError(t, err)
	require.NotEqual(t, selected.OAuthAccessToken, fresh.OAuthAccessToken)
	revokedClient = managedinference.GuestHTTPClient(&http.Client{Transport: guestRoundTrip(func(*http.Request) (*http.Response, error) {
		return guestResponse(401, `{"error":{"code":"guest_revoked"}}`), nil
	})}, repo, fresh)
	req.Header.Set("Authorization", "Bearer "+fresh.OAuthAccessToken)
	resp, err = revokedClient.Do(req)
	require.NoError(t, err)
	resp.Body.Close()
	_, err = managedinference.EnsureGuest(ctx, repo, *selected, client)
	require.ErrorContains(t, err, "revoked")
	require.EqualValues(t, 2, issued.Load())
	require.ErrorContains(t, repo.DeleteProviderConnection(ctx, providers[0].ID), "cannot be removed")
	require.NoError(t, repo.BootstrapManagedGuest(ctx))
	providers, err = repo.ListProviderConnections(ctx)
	require.NoError(t, err)
	require.Len(t, providers, 1)
}

func TestManagedGuestPreservesExistingConfiguration(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := guestStore(t, teststores.New(t).LLMConfigs)
	teststores.ClearLLMConfigs(t, repo)
	cfg := &models.LLMConfig{Name: "Existing", Provider: models.ProviderOpenAI, AuthMethod: models.AuthMethodAPIKey, APIKey: "secret", Model: "test"}
	require.NoError(t, repo.Create(ctx, cfg))
	require.NoError(t, repo.BootstrapManagedGuest(ctx))
	all, err := repo.List(ctx)
	require.NoError(t, err)
	require.Len(t, all, 2)
	selected, err := repo.GetDefault(ctx)
	require.NoError(t, err)
	require.Equal(t, cfg.ID, selected.ID)
	providers, err := repo.ListProviderConnections(ctx)
	require.NoError(t, err)
	require.Len(t, providers, 1)
	require.True(t, providers[0].Builtin)
	require.True(t, providers[0].Guest)
	tools := true
	require.NoError(t, repo.SaveProviderCatalog(ctx, providers[0].ID, []models.DiscoveredModel{{ID: "free", Visible: true, IsFree: true, SupportsTools: &tools}}, "live"))
	require.NoError(t, repo.BootstrapManagedGuest(ctx))
	selected, err = repo.GetDefault(ctx)
	require.NoError(t, err)
	require.Equal(t, cfg.ID, selected.ID)
	restarted, err := repo.ListProviderConnections(ctx)
	require.NoError(t, err)
	require.Len(t, restarted, 1)
	require.Equal(t, providers[0].ID, restarted[0].ID)
	require.True(t, restarted[0].Guest)
}

func TestManagedGuestReadyOnFirstAttempt(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
	repo := guestStore(t, teststores.New(t).LLMConfigs)
	teststores.ClearLLMConfigs(t, repo)
	require.NoError(t, repo.BootstrapManagedGuest(ctx))
	client := &http.Client{Transport: guestRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/inference/guest/token" {
			return guestResponse(200, fmt.Sprintf(`{"access_token":%q,"token_type":"Bearer","expires_in":2592000}`, "ovg_"+strings.Repeat("a", 43))), nil
		}
		require.Equal(t, "/inference/v1/models", r.URL.Path)
		return guestResponse(200, `{"data":[{"id":"free","is_free":true,"supports_tools":true}]}`), nil
	})}
	require.NoError(t, SyncManagedGuest(ctx, repo, client))
	selected, err := repo.GetDefault(ctx)
	require.NoError(t, err)
	require.NotNil(t, selected)
	require.Equal(t, "free", selected.Model)
	require.True(t, selected.IsManagedGuest())
	providers, err := repo.ListProviderConnections(ctx)
	require.NoError(t, err)
	require.Empty(t, providers[0].LastError)
}

func TestManagedGuestEarlyRenewalWithCachedCatalog(t *testing.T) {
	t.Setenv("OPENVIBELY_HOSTED_SSO_ENABLED", "false")
	for _, tc := range []struct {
		name       string
		remaining  time.Duration
		revoked    bool
		wantIssued int
	}{
		{"fresh", 6 * time.Minute, false, 0},
		{"near expiry", 4 * time.Minute, false, 1},
		{"revoked near expiry", 4 * time.Minute, true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := persistence.WithMaintenanceOrg(t.Context(), models.DefaultOrgID)
			repo := guestStore(t, teststores.New(t).LLMConfigs)
			teststores.ClearLLMConfigs(t, repo)
			require.NoError(t, repo.BootstrapManagedGuest(ctx))
			providers, err := repo.ListProviderConnections(ctx)
			require.NoError(t, err)
			p := providers[0]
			cfg, err := repo.GetByID(ctx, p.ConfigID)
			require.NoError(t, err)
			token := "ovg_" + strings.Repeat("a", 43)
			replacement := "ovg_" + strings.Repeat("b", 43)
			ok, err := repo.UpdateCustomOAuthTokensIfRevision(ctx, cfg.ID, cfg.OAuthConfigRevision, token, "", time.Now().Add(tc.remaining).UnixMilli())
			require.NoError(t, err)
			require.True(t, ok)
			tools := true
			require.NoError(t, repo.SaveProviderCatalog(ctx, p.ID, []models.DiscoveredModel{{ID: "free", Visible: true, IsFree: true, SupportsTools: &tools}}, "live"))
			if tc.revoked {
				ok, err = repo.MarkManagedGuestRevoked(ctx, cfg.ID, cfg.OAuthConfigRevision, token)
				require.NoError(t, err)
				require.True(t, ok)
			}
			issued := 0
			client := &http.Client{Transport: guestRoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path == "/inference/guest/token" {
					issued++
					return guestResponse(200, fmt.Sprintf(`{"access_token":%q,"token_type":"Bearer","expires_in":2592000}`, replacement)), nil
				}
				require.Equal(t, "/inference/v1/models", r.URL.Path)
				require.Equal(t, "Bearer "+replacement, r.Header.Get("Authorization"))
				return guestResponse(200, `{"data":[{"id":"free","is_free":true,"supports_tools":true}]}`), nil
			})}
			require.NoError(t, SyncManagedGuest(ctx, repo, client))
			require.Equal(t, tc.wantIssued, issued)
			saved, err := repo.GetByID(ctx, cfg.ID)
			require.NoError(t, err)
			if tc.wantIssued == 1 {
				require.Equal(t, replacement, saved.OAuthAccessToken)
			} else {
				require.Equal(t, token, saved.OAuthAccessToken)
			}
			require.NoError(t, SyncManagedGuest(ctx, repo, client))
			require.Equal(t, tc.wantIssued, issued, "reuse the replacement on the next sync")
		})
	}
}
