package managedinference

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/llm/customauth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
)

// GuestRenewalMargin avoids expiry races caused by network delay and clock skew.
const GuestRenewalMargin = 5 * time.Minute

// EnsureGuest reuses the persisted bearer until it approaches expiration.
// Hosted has no guest refresh grant: renewal issues a new credential.
func EnsureGuest(ctx context.Context, repo persistence.LLMConfigStore, cfg models.LLMConfig, client *http.Client) (models.LLMConfig, error) {
	if repo == nil || !cfg.IsManagedGuest() || cfg.BaseURL != Origin+"/inference/v1" {
		return cfg, fmt.Errorf("invalid guest connection")
	}
	load := func() (*models.LLMConfig, error) {
		current, err := repo.GetByID(ctx, cfg.ID)
		if err != nil {
			return nil, err
		}
		if current == nil || !current.IsManagedGuest() || current.BaseURL != Origin+"/inference/v1" || current.OAuthConfigRevision != cfg.OAuthConfigRevision {
			return nil, fmt.Errorf("guest connection changed")
		}
		if current.OAuthNeedsReauth {
			return nil, fmt.Errorf("guest access revoked; sign in to continue")
		}
		return current, nil
	}
	observe := func() (customauth.TokenSet, bool, error) {
		current, err := load()
		if err != nil {
			return customauth.TokenSet{}, false, err
		}
		return customauth.TokenSet{AccessToken: current.OAuthAccessToken, ExpiresAt: current.OAuthExpiresAt}, current.OAuthAccessToken != "" && current.OAuthExpiresAt > time.Now().Add(GuestRenewalMargin).UnixMilli(), nil
	}
	tokens, err := customauth.CoordinatedRefreshDistributed(ctx, fmt.Sprintf("guest:%p:%s:%d", repo, cfg.ProviderConnectionID, cfg.OAuthConfigRevision), repo, cfg.ID, observe, func() (customauth.TokenSet, error) {
		existing, valid, err := observe()
		if err != nil || valid {
			return existing, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, Origin+"/inference/guest/token", nil)
		if err != nil {
			return customauth.TokenSet{}, err
		}
		requestedAt := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			return customauth.TokenSet{}, fmt.Errorf("unable to connect to free models")
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return customauth.TokenSet{}, fmt.Errorf("guest access unavailable (%d)", resp.StatusCode)
		}
		var data struct {
			AccessToken string `json:"access_token"`
			TokenType   string `json:"token_type"`
			ExpiresIn   int64  `json:"expires_in"`
		}
		if err := json.NewDecoder(io.LimitReader(resp.Body, 8192)).Decode(&data); err != nil {
			return customauth.TokenSet{}, fmt.Errorf("invalid guest credential response")
		}
		if !strings.HasPrefix(data.AccessToken, "ovg_") || len(data.AccessToken) != 47 || data.TokenType != "Bearer" || data.ExpiresIn <= 0 || data.ExpiresIn > 31*24*3600 {
			return customauth.TokenSet{}, fmt.Errorf("invalid guest credential response")
		}
		expiry := requestedAt.Add(time.Duration(data.ExpiresIn) * time.Second).UnixMilli()
		updated, err := repo.UpdateCustomOAuthTokensIfRevision(ctx, cfg.ID, cfg.OAuthConfigRevision, data.AccessToken, "", expiry)
		if err != nil {
			return customauth.TokenSet{}, err
		}
		if !updated {
			return customauth.TokenSet{}, fmt.Errorf("guest connection changed")
		}
		return customauth.TokenSet{AccessToken: data.AccessToken, ExpiresAt: expiry}, nil
	})
	if err != nil {
		return cfg, err
	}
	// Reload the discovery revision advanced by the credential write.
	current, err := load()
	if err != nil {
		return cfg, err
	}
	if current.OAuthAccessToken != tokens.AccessToken {
		return cfg, fmt.Errorf("guest credential changed")
	}
	return *current, nil
}

// GuestHTTPClient observes revocation without consuming the error body. A revoked
// guest must remain stopped across restarts, including after its original expiry.
func GuestHTTPClient(client *http.Client, repo persistence.LLMConfigStore, cfg models.LLMConfig) *http.Client {
	copy := *client
	base := copy.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	copy.Transport = guestTransport{base, repo, cfg}
	return &copy
}

type guestTransport struct {
	base http.RoundTripper
	repo persistence.LLMConfigStore
	cfg  models.LLMConfig
}

func (t guestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := t.base.RoundTrip(req)
	if err != nil || resp.StatusCode != http.StatusUnauthorized {
		return resp, err
	}
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, 65536))
	resp.Body.Close()
	if readErr != nil {
		return nil, readErr
	}
	resp.Body = io.NopCloser(bytes.NewReader(body))
	var data struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &data) == nil && data.Error.Code == "guest_revoked" {
		// A running client may have replaced its bearer since this transport
		// was created. Bind revocation to the token used on this request.
		_, err = t.repo.MarkManagedGuestRevoked(req.Context(), t.cfg.ID, t.cfg.OAuthConfigRevision, strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer "))
		if err != nil {
			resp.Body.Close()
			return nil, fmt.Errorf("could not save guest revocation: %w", err)
		}
	}
	return resp, nil
}
