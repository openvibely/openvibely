package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/managedinference"
)

// Authenticate directly with the control plane, bound to this workspace's agent
// credential. Forwarded user headers never confer authority, even on a direct
// connection to the app. Live sockets repeat this check to observe revocation.
func (h *Handler) recognizeHostedAccount(r *http.Request, now time.Time) sessionRecognition {
	rejected := sessionRecognition{hostedCookieState: hostedCookieInvalid, err: auth.ErrInvalidToken}
	if len(r.Header.Values("Authorization")) != 1 {
		return rejected
	}
	token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
	if !ok || !strings.HasPrefix(token, "ovi_") || len(token) > 512 {
		return rejected
	}
	origin, agent := managedinference.WorkspaceCredential()
	if origin == "" || agent == "" {
		return rejected
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/api/workspace-account", nil)
	if err != nil {
		return rejected
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("X-OpenVibely-Workspace-Agent", agent)
	client := &http.Client{Timeout: 10 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	if h.managedAccountClient != nil {
		client = h.managedAccountClient
	}
	resp, err := client.Do(req)
	if err != nil {
		rejected.err = err
		return rejected
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		if resp.StatusCode >= 500 {
			rejected.err = fmt.Errorf("hosted account verification unavailable")
		}
		return rejected
	}
	var identity struct {
		Subject    string `json:"subject"`
		Email      string `json:"email"`
		InstanceID string `json:"instance_id"`
		ExpiresAt  int64  `json:"expires_at"`
	}
	if json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 16<<10)).Decode(&identity) != nil || identity.Subject == "" || identity.InstanceID != h.hostedSSOInstanceID || identity.ExpiresAt <= now.Unix() {
		return rejected
	}
	claims := &auth.SessionClaims{Version: 1, Subject: identity.Subject, Email: identity.Email, Display: identity.Email, InstanceID: identity.InstanceID, AuthSource: auth.HostedAuthSource, IssuedAt: now.Unix(), ExpiresAt: identity.ExpiresAt}
	session := sessionRecognition{hostedClaims: claims, hostedCookieState: hostedCookieValid}
	if h.organizationSvc != nil {
		user, err := h.organizationSvc.Store.BindHostedOwner(ctx, identity.Subject, identity.Email)
		if err != nil || user == nil || user.Disabled || user.Role == "" {
			return rejected
		}
		session.orgUser = user
	}
	return session
}

func (h *Handler) hostedAccountStreamContext(r *http.Request) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(r.Context())
	if h.authMode != auth.AuthModeHostedSSO {
		return ctx, cancel
	}
	go func() {
		ticker := time.NewTicker(15 * time.Second)
		defer ticker.Stop()
		defer cancel()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if h.recognizeSession(r.WithContext(ctx), time.Now()).hostedClaims == nil {
					return
				}
			}
		}
	}()
	return ctx, cancel
}
