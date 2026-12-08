package handler

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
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

// Each socket owns an immutable request snapshot. Renewal never changes the
// principal established at the handshake and is serialized with validity checks.
type hostedSocketAuth struct {
	mu      sync.Mutex
	h       *Handler
	request *http.Request
	subject string
}

func (h *Handler) newHostedSocketAuth(r *http.Request) *hostedSocketAuth {
	if h.authMode != auth.AuthModeHostedSSO || r.Header.Get("Authorization") == "" {
		return nil
	}
	a := &hostedSocketAuth{h: h, request: r.Clone(r.Context())}
	if claims := h.recognizeSession(r, time.Now()).hostedClaims; claims != nil {
		a.subject = claims.Subject
	}
	return a
}

func (a *hostedSocketAuth) valid() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	claims := a.h.recognizeSession(a.request, time.Now()).hostedClaims
	return claims != nil && a.subject != "" && claims.Subject == a.subject
}

func (a *hostedSocketAuth) renew(token string) bool {
	if a == nil || len(token) > 512 || !strings.HasPrefix(token, "ovi_") {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	r := a.request.Clone(a.request.Context())
	r.Header.Set("Authorization", "Bearer "+token)
	claims := a.h.recognizeSession(r, time.Now()).hostedClaims
	if claims == nil || a.subject == "" || claims.Subject != a.subject {
		return false
	}
	a.request = r
	return true
}

func (a *hostedSocketAuth) watch(ctx context.Context, cancel context.CancelFunc) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if !a.valid() {
				cancel()
				return
			}
		}
	}
}
