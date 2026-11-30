package handler

import (
	"context"
	"errors"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"sync/atomic"
	"testing"
	"time"

	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/remote"
	"github.com/stretchr/testify/require"
)

type unavailableSessionStore struct {
	persistence.OrganizationStore
	fail     atomic.Bool
	failures atomic.Int32
}

func (s *unavailableSessionStore) SessionUser(ctx context.Context, hash string, now int64) (*models.OrgUser, error) {
	if s.fail.Load() {
		s.failures.Add(1)
		return nil, errors.New("temporary session storage failure")
	}
	return s.OrganizationStore.SessionUser(ctx, hash, now)
}

func TestSessionLookupFailureAllowsRemoteReconnect(t *testing.T) {
	tc, e := organizationTestApp(t, true)
	org := tc.handler.organizationSvc
	token, err := org.NewSession(t.Context(), models.BootstrapUserID, time.Hour)
	require.NoError(t, err)
	store := &unavailableSessionStore{OrganizationStore: org.Store}
	org.Store = store
	store.fail.Store(true)
	cookie := &http.Cookie{Name: auth.DefaultCookieName, Value: token, Path: "/"}
	for _, path := range []string{"/events/ws", "/auth/me"} {
		response := orgRequest(e, http.MethodGet, path, nil, cookie)
		require.Equal(t, http.StatusServiceUnavailable, response.Code, path)
		require.Empty(t, response.Header().Get("Location"))
		require.Empty(t, response.Result().Cookies())
	}
	// Keepalive may call AuthMe without middleware-populated principal state.
	req := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	req.AddCookie(cookie)
	rec := httptest.NewRecorder()
	c := e.NewContext(req, rec)
	e.HTTPErrorHandler(tc.handler.AuthMe(c), c)
	require.Equal(t, http.StatusServiceUnavailable, rec.Code)

	srv := httptest.NewServer(e)
	defer srv.Close()
	base, err := url.Parse(srv.URL)
	require.NoError(t, err)
	jar, err := cookiejar.New(nil)
	require.NoError(t, err)
	jar.SetCookies(base, []*http.Cookie{cookie})
	var expired atomic.Bool
	hub := &remote.Hub{}
	defer hub.Close("user", "box")
	before := store.failures.Load()
	hub.Connect("user", "box", base, jar, func() { expired.Store(true) })
	require.Eventually(t, func() bool { return store.failures.Load() > before }, 5*time.Second, 10*time.Millisecond)
	require.False(t, expired.Load())
	store.fail.Store(false)
	require.Eventually(t, func() bool { return len(hub.Servers("user")) == 1 }, 10*time.Second, 20*time.Millisecond)
	require.False(t, expired.Load())
	require.Equal(t, http.StatusOK, orgRequest(e, http.MethodGet, "/auth/me", nil, cookie).Code)
	// A genuinely invalid token still requires authentication.
	invalid := &http.Cookie{Name: auth.DefaultCookieName, Value: "invalid"}
	require.Equal(t, http.StatusUnauthorized, orgRequest(e, http.MethodGet, "/auth/me", nil, invalid).Code)
	require.Equal(t, http.StatusFound, orgRequest(e, http.MethodGet, "/events/ws", nil, invalid).Code)
}
