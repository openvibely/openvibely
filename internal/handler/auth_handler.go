package handler

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/applog"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/themes"
	"github.com/openvibely/openvibely/web/static"
)

const (
	loginFailureWindow    = time.Hour
	loginFailureThreshold = 3
	loginLockDuration     = 6 * time.Hour
)

func (h *Handler) SetAuthConfig(cfg auth.Config) {
	norm := cfg.Normalized()
	h.authCfg = &norm
	if h.authMode != auth.AuthModeHostedSSO {
		if norm.Enabled {
			h.authMode = auth.AuthModeLocal
		} else {
			h.authMode = auth.AuthModeDisabled
		}
	}
}

func (h *Handler) SetAuthMode(mode auth.AuthMode) {
	h.authMode = mode
}

func (h *Handler) SetAppBaseURL(appBaseURL string) {
	h.appBaseURL = appBaseURL
}

func (h *Handler) SetHostedSSO(client *auth.HostedSSOClient, store *auth.PendingStore, key []byte, instanceID, appBaseURL string) {
	h.authMode = auth.AuthModeHostedSSO
	h.hostedSSOClient = client
	h.hostedPendingStore = store
	h.hostedSSOKey = append([]byte(nil), key...)
	h.hostedSSOInstanceID = instanceID
	h.appBaseURL = appBaseURL
}

func (h *Handler) authEnabled() bool {
	return h.authMode == auth.AuthModeLocal || h.authMode == auth.AuthModeHostedSSO
}

func (h *Handler) isAuthPublicPath(path string) bool {
	if path == "/invite" || path == "/login" || path == "/logout" || path == "/auth/me" || path == "/auth/sso/start" || path == "/auth/sso/callback" || path == "/logged-out" || path == "/api/system/health" || path == "/favicon.png" || path == "/favicon.ico" {
		return true
	}
	if strings.HasPrefix(path, "/swagger/") || strings.HasPrefix(path, static.Prefix) {
		return true
	}
	if path == "/webhooks/inbound" || strings.HasPrefix(path, "/webhooks/inbound/") {
		return true
	}
	return path == "/callback" ||
		path == "/auth/callback" ||
		path == "/oauth2callback" ||
		path == "/models/oauth/callback" ||
		path == "/channels/github/callback" ||
		path == "/channels/slack/callback"
}

type hostedCookieState uint8

const (
	hostedCookieMissing hostedCookieState = iota
	hostedCookieInvalid
	hostedCookieValid
)

type sessionRecognition struct {
	orgUser           *models.OrgUser
	localUser         *auth.User
	localToken        string
	hostedClaims      *auth.SessionClaims
	hostedCookieState hostedCookieState
	err               error
}

// verificationError separates unavailable session storage from rejected credentials.
// A transient lookup failure must not invalidate a remote server's saved login.
func (s sessionRecognition) verificationError() error {
	if s.err == nil || errors.Is(s.err, http.ErrNoCookie) || errors.Is(s.err, auth.ErrInvalidToken) || errors.Is(s.err, auth.ErrExpiredToken) {
		return nil
	}
	return echo.NewHTTPError(http.StatusServiceUnavailable, "Session verification temporarily unavailable").SetInternal(s.err)
}

func (h *Handler) recognizeSession(request *http.Request, now time.Time) sessionRecognition {
	if h.authMode == auth.AuthModeHostedSSO {
		if request.Header.Get("Authorization") != "" {
			return h.recognizeHostedAccount(request, now)
		}
		cookie, err := request.Cookie(auth.DefaultCookieName)
		if err != nil {
			if errors.Is(err, http.ErrNoCookie) {
				return sessionRecognition{hostedCookieState: hostedCookieMissing}
			}
			return sessionRecognition{hostedCookieState: hostedCookieInvalid}
		}
		claims, err := auth.VerifyHostedSession(cookie.Value, h.hostedSSOKey, h.hostedSSOInstanceID, now)
		if err != nil {
			return sessionRecognition{hostedCookieState: hostedCookieInvalid}
		}
		if h.organizationSvc != nil {
			user, bindErr := h.organizationSvc.HostedSession(request.Context(), cookie.Value)
			if bindErr != nil || user == nil || user.OrgID != models.DefaultOrgID || user.Disabled || user.Role == "" {
				return sessionRecognition{hostedCookieState: hostedCookieInvalid, err: bindErr}
			}
			return sessionRecognition{orgUser: user, hostedClaims: claims, hostedCookieState: hostedCookieValid}
		}
		return sessionRecognition{hostedClaims: claims, hostedCookieState: hostedCookieValid}
	}
	if h.authMode == auth.AuthModeLocal && h.authCfg != nil {
		if h.organizationSvc != nil {
			cookie, err := request.Cookie(h.authCfg.CookieName)
			if err != nil {
				return sessionRecognition{err: err}
			}
			user, err := h.organizationSvc.Session(request.Context(), cookie.Value)
			if err != nil {
				return sessionRecognition{err: err}
			}
			// Keep secondary organizations internal until resource isolation ships.
			if user == nil || user.OrgID != models.DefaultOrgID {
				return sessionRecognition{err: auth.ErrInvalidToken}
			}
			return sessionRecognition{orgUser: user, localUser: &auth.User{Username: user.Username, Display: user.DisplayName}, localToken: cookie.Value}
		}
		user, err := auth.UserFromRequest(request, *h.authCfg, now)
		return sessionRecognition{localUser: user, err: err}
	}
	return sessionRecognition{}
}

func (h *Handler) AuthMiddleware() echo.MiddlewareFunc {
	return func(next echo.HandlerFunc) echo.HandlerFunc {
		return func(c echo.Context) error {
			if c.Request().URL.Path == "/computer-stream" {
				if !h.consumeComputerTicket(c) {
					return echo.NewHTTPError(http.StatusForbidden, "Computer viewer ticket required")
				}
				return next(c)
			}
			if err := h.consumeNativeLiveTicket(c); err != nil {
				return err
			}
			// Opaque-origin plugin frames cannot send session cookies for assets.
			// Only this registered GET route uses its per-load capability instead;
			// PluginAsset validates the handle, owner, and enabled instance.
			if c.Request().Method == http.MethodGet && c.Path() == "/plugin-assets/:handle/*" {
				return next(c)
			}
			if h.organizationSvc != nil {
				return h.organizationAuth(c, next)
			}
			if !h.authEnabled() {
				return next(c)
			}

			path := c.Request().URL.Path
			if h.isAuthPublicPath(path) {
				return next(c)
			}

			var authenticated any
			session := h.recognizeSession(c.Request(), time.Now())
			if err := session.verificationError(); err != nil {
				return err
			}
			if session.localUser != nil {
				authenticated = session.localUser
				// A verified local password session without an organization service
				// belongs to the single configured local account.
				c.SetRequest(c.Request().WithContext(models.WithPrincipal(c.Request().Context(), models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})))
			} else if session.hostedClaims != nil {
				authenticated = session.hostedClaims
			}
			if authenticated != nil {
				c.Set("auth_user", authenticated)
				return next(c)
			}

			if c.Request().Header.Get("Authorization") != "" {
				return echo.NewHTTPError(http.StatusUnauthorized, "Account authorization required")
			}
			nextURL := authNextURL(c.Request())
			loginURL := auth.RedirectURL(nextURL)
			if h.authMode == auth.AuthModeHostedSSO {
				loginURL = auth.HostedSSOStartURL(nextURL)
			}
			if c.Request().Header.Get("HX-Request") == "true" {
				c.Response().Header().Set("HX-Redirect", loginURL)
				return c.NoContent(http.StatusUnauthorized)
			}
			return c.Redirect(http.StatusFound, loginURL)
		}
	}
}

func authNextURL(request *http.Request) string {
	fallback := request.URL.RequestURI()
	if request.Header.Get("HX-Request") != "true" {
		return fallback
	}

	rawCurrentURL := strings.TrimSpace(request.Header.Get("HX-Current-URL"))
	if rawCurrentURL == "" || strings.HasPrefix(rawCurrentURL, "//") {
		return fallback
	}
	currentURL, err := url.Parse(rawCurrentURL)
	if err != nil {
		return fallback
	}
	if currentURL.Host != "" && !strings.EqualFold(currentURL.Host, request.Host) {
		return fallback
	}
	nextURL := currentURL.RequestURI()
	if nextURL == "" || !strings.HasPrefix(nextURL, "/") || strings.HasPrefix(nextURL, "//") {
		return fallback
	}
	return nextURL
}

func (h *Handler) AuthLoginPage(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	if h.authMode == auth.AuthModeHostedSSO {
		destination, err := auth.DecodeHostedNext(c.Request().URL.RawQuery, len(c.Request().URL.RequestURI()))
		if err != nil {
			return echo.NewHTTPError(http.StatusBadRequest, "bad request")
		}
		if h.recognizeSession(c.Request(), time.Now()).hostedClaims != nil {
			return c.Redirect(http.StatusFound, destination)
		}
		return c.Redirect(http.StatusFound, auth.HostedSSOStartURL(destination))
	}
	if !h.authEnabled() {
		return c.Redirect(http.StatusFound, "/")
	}
	if h.recognizeSession(c.Request(), time.Now()).localUser != nil {
		return c.Redirect(http.StatusFound, "/")
	}

	return h.renderLoginPage(c, http.StatusOK, "", c.QueryParam("next"), "")
}

func (h *Handler) loginTheme(ctx context.Context) themes.Theme {
	var id string
	if h != nil && h.settingsRepo != nil {
		// The legacy single-password login page uses the local owner’s theme before sign-in.
		if _, signedIn := models.PrincipalFromContext(ctx); !signedIn && h.organizationSvc == nil {
			ctx = models.WithPrincipal(ctx, models.Principal{UserID: models.BootstrapUserID, OrgID: models.DefaultOrgID})
		}
		if theme, err := h.settingsRepo.Get(ctx, uiPreferenceThemeKey); err == nil {
			id = strings.TrimSpace(theme)
		}
	}
	switch id {
	case "light":
		id = themes.OpenVibelyLightThemeID
	case "dark", "openvibely-layered":
		id = themes.OpenVibelyDarkThemeID
	}
	var fallback themes.Theme
	for _, theme := range themes.Catalog() {
		if theme.ID == id {
			return theme
		}
		if theme.ID == themes.DefaultDarkThemeID {
			fallback = theme
		}
	}
	return fallback
}

func loginThemeStyle(theme themes.Theme) string {
	var style strings.Builder
	for _, key := range []string{"--ov-text", "--ov-input-bg", "--ov-input-border", "--ov-focus", "--ov-button-bg", "--ov-button-fg", "--ov-button-hover-bg", "--ov-button-hover-fg", "--ov-error", "--ov-subtle-border"} {
		style.WriteString(key + ":" + theme.CSS[key] + ";")
	}
	for _, role := range []string{"page", "card"} {
		style.WriteString("--login-" + role + ":" + theme.SurfaceCSS["--ov-surface-default-"+role] + ";")
	}
	return style.String()
}

func (h *Handler) renderLoginPage(c echo.Context, status int, username, nextValue, message string) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	next := template.HTMLEscapeString(nextValue)
	username = template.HTMLEscapeString(username)
	theme := h.loginTheme(c.Request().Context())
	themeLayer := "custom"
	if theme.ID == themes.OpenVibelyDarkThemeID || theme.ID == themes.OpenVibelyLightThemeID {
		themeLayer = "native"
	}
	errorHTML := ""
	if message != "" {
		errorHTML = `<p id="login-error" role="alert" class="text-sm text-error">` + template.HTMLEscapeString(message) + `</p>`
	}
	body := `<!DOCTYPE html>
<html lang="en" data-theme="` + theme.Mode + `" data-color-theme="` + theme.ID + `" data-ov-theme-layer="` + themeLayer + `" style="` + template.HTMLEscapeString(loginThemeStyle(theme)) + `">
<head>
  <meta charset="UTF-8" />
  <meta name="viewport" content="width=device-width, initial-scale=1.0" />
  <title>Login - OpenVibely</title>
  <link href="` + static.URL("app.css") + `" rel="stylesheet" type="text/css" />
  <link href="` + static.URL("app-utilities.css") + `" rel="stylesheet" type="text/css" />
  <style>
    [data-ov-theme-layer="custom"] body { background:var(--login-page); color:var(--ov-text); }
    [data-ov-theme-layer="custom"] .card { background:var(--login-card); border-color:var(--ov-subtle-border); }
    [data-ov-theme-layer="custom"] .input { background:var(--ov-input-bg); color:var(--ov-text); border-color:var(--ov-input-border); }
    [data-ov-theme-layer="custom"] .label-text { color:var(--ov-text); }
    [data-ov-theme-layer="custom"] .btn-primary { background:var(--ov-button-bg); color:var(--ov-button-fg); border-color:var(--ov-button-bg); }
    [data-ov-theme-layer="custom"] .btn-primary:hover:not(:disabled) { background:var(--ov-button-hover-bg); color:var(--ov-button-hover-fg); border-color:var(--ov-button-hover-bg); }
    [data-ov-theme-layer="custom"] .text-error { color:var(--ov-error); }
    /* A rounded focus ring also works in older WebViews without modern color syntax. */
    form[action="/login"] .input:focus {
      outline: none;
      border-color: var(--ov-focus);
      box-shadow: 0 0 0 1px var(--ov-focus);
    }
  </style>
</head>
<body class="min-h-screen bg-base-200 flex items-center justify-center p-6">
  <div class="card w-full max-w-md bg-base-100 shadow-xl border border-base-300">
    <div class="card-body">
      <h1 class="card-title text-2xl">Sign in</h1>
      <p class="text-sm opacity-70 mb-2">Enter your credentials to continue.</p>
      ` + errorHTML + `
      <form method="POST" action="/login" class="space-y-4">
        <input type="hidden" name="next" value="` + next + `" />
        <label class="form-control w-full">
          <span class="label-text mb-1">Username</span>
          <input name="username" type="text" value="` + username + `" autocomplete="username" class="input input-bordered w-full" required autofocus />
        </label>
        <label class="form-control w-full">
          <span class="label-text mb-1">Password</span>
          <input name="password" type="password" autocomplete="current-password" class="input input-bordered w-full" required />
        </label>
        <button type="submit" class="btn btn-primary w-full">Login</button>
      </form>
    </div>
  </div>
</body>
</html>`
	if h.nativeAuthWindow(c) {
		body = strings.Replace(body, "</body>", desktopLoginScript+"</body>", 1)
	}
	return h.renderAuthDocument(c, status, body)
}

// Submit from the current document so WebKit can navigate straight to the workspace.
const desktopLoginScript = `<script>
const form = document.querySelector('form[action="/login"]');
form.addEventListener('submit', async function(event) {
  event.preventDefault();
  const button = form.querySelector('button[type="submit"]');
  if (button.disabled) return;
  button.disabled = true;
  let message = 'Sign-in failed. Please try again.';
  try {
    const response = await fetch(form.action, {
      method: 'POST', headers: {Accept: 'application/json'},
      body: new URLSearchParams(new FormData(form))
    });
    if (response.ok) {
      const result = await response.json();
      if (window.openVibelyLoginNavigate) await window.openVibelyLoginNavigate(result.destination);
      else window.location.replace(result.destination);
      return;
    }
    if (response.status === 401) message = 'Incorrect username or password.';
    if (response.status === 429) message = 'Too many attempts. Try again later.';
  } catch (_) {}
  let error = document.getElementById('login-error');
  if (!error) {
    error = document.createElement('p');
    error.id = 'login-error';
    error.className = 'text-sm text-error';
    error.setAttribute('role', 'alert');
    form.before(error);
  }
  error.textContent = message;
  button.disabled = false;
});
</script>`

func (h *Handler) desktopLoginRequest(c echo.Context) bool {
	return h.nativeAuthWindow(c) && c.Request().Header.Get("Accept") == "application/json"
}

func (h *Handler) finishLogin(c echo.Context) error {
	next, err := auth.DecodeNext(c.FormValue("next"))
	if err != nil {
		next = "/"
	}
	if h.desktopLoginRequest(c) {
		if next == "/" {
			next = "/tasks/new"
		}
		return c.JSON(http.StatusOK, map[string]string{"destination": next})
	}
	return c.Redirect(http.StatusFound, next)
}

func (h *Handler) AuthLogin(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	if h.authMode == auth.AuthModeHostedSSO {
		c.Response().Header().Set("Allow", http.MethodGet)
		return c.NoContent(http.StatusMethodNotAllowed)
	}
	if !h.authEnabled() {
		return c.Redirect(http.StatusFound, "/")
	}

	if h.organizationSvc != nil {
		return h.organizationLogin(c)
	}
	now := time.Now()
	username := strings.TrimSpace(c.FormValue("username"))
	if h.isConfiguredLoginUser(username) && h.isLoginLocked(now) {
		if h.desktopLoginRequest(c) {
			return c.NoContent(http.StatusUnauthorized)
		}
		encodedNext := c.FormValue("next")
		nextPath, _ := auth.DecodeNext(encodedNext)
		loginURL := auth.RedirectURL(nextPath)
		return c.Redirect(http.StatusFound, loginURL)
	}

	password := c.FormValue("password")
	if !h.authCfg.ValidateCredentials(username, password) {
		if h.isConfiguredLoginUser(username) {
			h.recordFailedLoginAttempt(now)
		}
		if h.desktopLoginRequest(c) {
			return c.NoContent(http.StatusUnauthorized)
		}
		encodedNext := c.FormValue("next")
		nextPath, _ := auth.DecodeNext(encodedNext)
		loginURL := auth.RedirectURL(nextPath)
		return c.Redirect(http.StatusFound, loginURL)
	}

	h.clearFailedLoginAttempts()
	token, err := h.authCfg.SignToken(now)
	if err != nil {
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to create session")
	}
	secure := c.Scheme() == "https"
	c.SetCookie(h.authCfg.SessionCookie(token, secure))

	return h.finishLogin(c)
}

func (h *Handler) HostedSSOStart(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	if h.authMode != auth.AuthModeHostedSSO {
		return c.NoContent(http.StatusNotFound)
	}
	if h.hostedSSOClient == nil || h.hostedPendingStore == nil || len(h.hostedSSOKey) != 32 {
		return echo.NewHTTPError(http.StatusInternalServerError, "hosted SSO unavailable")
	}
	destination, err := auth.DecodeHostedNext(c.Request().URL.RawQuery, len(c.Request().URL.RequestURI()))
	if err != nil {
		return echo.NewHTTPError(http.StatusBadRequest, "bad request")
	}
	if h.recognizeSession(c.Request(), time.Now()).hostedClaims != nil {
		return c.Redirect(http.StatusFound, destination)
	}

	browserNonce := ""
	if cookie, cookieErr := c.Request().Cookie("ov_sso_browser"); cookieErr == nil {
		browserNonce, _ = auth.VerifyBrowserBinding(cookie.Value, h.hostedSSOKey)
	}
	if browserNonce == "" {
		nonceBytes := make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, nonceBytes); err != nil {
			return echo.NewHTTPError(http.StatusInternalServerError, "failed to start hosted SSO")
		}
		browserNonce = base64.RawURLEncoding.EncodeToString(nonceBytes)
	}

	challenge := ""
	tx, err := h.hostedPendingStore.Admit(browserNonce, destination, func() (string, string, error) {
		state, verifier, generatedChallenge, generateErr := auth.GenerateStateAndPKCE(rand.Reader)
		challenge = generatedChallenge
		return state, verifier, generateErr
	})
	if err != nil {
		if errors.Is(err, auth.ErrPendingFull) || errors.Is(err, auth.ErrStartRateLimited) {
			c.Response().Header().Set("Retry-After", "1")
			return c.NoContent(http.StatusTooManyRequests)
		}
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to start hosted SSO")
	}
	authorizeURL, err := h.hostedSSOClient.AuthorizationURL(tx.State, challenge)
	if err != nil {
		h.hostedPendingStore.Discard(tx.State)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to start hosted SSO")
	}
	binding, err := auth.SignBrowserBinding(browserNonce, h.hostedSSOKey)
	if err != nil {
		h.hostedPendingStore.Discard(tx.State)
		return echo.NewHTTPError(http.StatusInternalServerError, "failed to start hosted SSO")
	}
	c.SetCookie(h.hostedBrowserCookie(binding))
	return c.Redirect(http.StatusFound, authorizeURL)
}

func (h *Handler) HostedSSOCallback(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	c.Response().Header().Set("Pragma", "no-cache")
	if h.authMode != auth.AuthModeHostedSSO {
		return c.NoContent(http.StatusNotFound)
	}
	if h.hostedSSOClient == nil || h.hostedPendingStore == nil || len(h.hostedSSOKey) != 32 {
		return h.hostedRetryPage(c, http.StatusBadRequest, "/")
	}
	callback, err := auth.ParseHostedCallback(c.Request().URL.RawQuery, len(c.Request().URL.RequestURI()))
	if err != nil {
		return h.hostedRetryPage(c, http.StatusBadRequest, "/")
	}
	browserCookie, err := c.Request().Cookie("ov_sso_browser")
	if err != nil {
		return h.hostedRetryPage(c, http.StatusBadRequest, "/")
	}
	browserNonce, err := auth.VerifyBrowserBinding(browserCookie.Value, h.hostedSSOKey)
	if err != nil {
		return h.hostedRetryPage(c, http.StatusBadRequest, "/")
	}
	tx, ok, remaining := h.hostedPendingStore.Consume(callback.State, browserNonce)
	if !ok {
		if !h.hostedPendingStore.HasBrowser(browserNonce) {
			c.SetCookie(h.clearHostedBrowserCookie())
		}
		return h.hostedRetryPage(c, http.StatusBadRequest, "/")
	}
	if !remaining {
		c.SetCookie(h.clearHostedBrowserCookie())
	}
	if callback.IsError {
		return h.hostedRetryPage(c, http.StatusBadRequest, tx.Destination)
	}
	identity, err := h.hostedSSOClient.Exchange(c.Request().Context(), callback.Code, tx.Verifier)
	if err != nil {
		var exchangeErr *auth.ExchangeError
		if errors.As(err, &exchangeErr) {
			applog.Infof("hosted SSO token exchange failed status=%d category=%s", exchangeErr.Status, exchangeErr.Category)
		} else {
			applog.Infof("hosted SSO token exchange failed status=0 category=exchange_failed")
		}
		return h.hostedRetryPage(c, http.StatusBadGateway, tx.Destination)
	}
	now := time.Now()
	claims := auth.SessionClaims{
		Version: 1, Subject: identity.Subject, Email: identity.Email, Display: identity.Email,
		InstanceID: identity.InstanceID, AuthSource: auth.HostedAuthSource,
		IssuedAt: now.Unix(), ExpiresAt: now.Add(auth.HostedSessionLifetime).Unix(),
	}
	token, err := auth.IssueHostedSession(claims, h.hostedSSOKey)
	if err != nil {
		return h.hostedRetryPage(c, http.StatusBadGateway, tx.Destination)
	}
	if h.organizationSvc != nil {
		user, err := h.organizationSvc.Store.BindHostedOwner(c.Request().Context(), identity.Subject, identity.Email)
		if err != nil || user == nil || user.Disabled || user.Role == "" {
			return h.hostedRetryPage(c, http.StatusForbidden, tx.Destination)
		}
		if err := h.organizationSvc.RegisterHostedSession(c.Request().Context(), token, user.UserID, claims.ExpiresAt); err != nil {
			return err
		}
	}
	c.SetCookie(h.hostedSessionCookie(token, now))
	return c.Redirect(http.StatusFound, tx.Destination)
}

func (h *Handler) LoggedOut(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	if h.authMode != auth.AuthModeHostedSSO {
		return c.Redirect(http.StatusFound, "/login")
	}
	body := `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Signed out - OpenVibely</title></head><body><main><h1>Workspace session ended</h1><p>You have logged out of this workspace. Your hosted account session may still be active.</p><a href="/auth/sso/start">Sign in again</a></main></body></html>`
	return h.renderAuthDocument(c, http.StatusOK, body)
}

func (h *Handler) hostedSecureCookies() bool {
	return strings.HasPrefix(h.appBaseURL, "https://")
}

func (h *Handler) hostedCookie(name, value, path string, maxAge int, expires time.Time) *http.Cookie {
	return &http.Cookie{
		Name: name, Value: value, Path: path, HttpOnly: true,
		SameSite: http.SameSiteLaxMode, Secure: h.hostedSecureCookies(), MaxAge: maxAge,
		Expires: expires,
	}
}

func (h *Handler) hostedSessionCookie(token string, now time.Time) *http.Cookie {
	return h.hostedCookie(
		auth.DefaultCookieName,
		token,
		"/",
		int(auth.HostedSessionLifetime.Seconds()),
		now.Add(auth.HostedSessionLifetime),
	)
}

func (h *Handler) hostedSessionDeletionCookie() *http.Cookie {
	return h.hostedCookie(auth.DefaultCookieName, "", "/", -1, time.Unix(0, 0).UTC())
}

func (h *Handler) hostedBrowserCookie(value string) *http.Cookie {
	return h.hostedCookie("ov_sso_browser", value, "/auth/sso", 600, time.Now().Add(10*time.Minute))
}

func (h *Handler) clearHostedBrowserCookie() *http.Cookie {
	return h.hostedCookie("ov_sso_browser", "", "/auth/sso", -1, time.Unix(0, 0).UTC())
}

func (h *Handler) hostedRetryPage(c echo.Context, status int, destination string) error {
	restart := template.HTMLEscapeString(auth.HostedSSOStartURL(destination))
	body := `<!doctype html><html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>Sign-in failed - OpenVibely</title></head><body><main><h1>Sign-in could not be completed</h1><p>Please restart workspace sign-in.</p><a href="` + restart + `">Try again</a></main></body></html>`
	return h.renderAuthDocument(c, status, body)
}

func (h *Handler) isConfiguredLoginUser(username string) bool {
	if h.authCfg == nil {
		return false
	}
	cfgUser := strings.TrimSpace(h.authCfg.Username)
	inputUser := strings.TrimSpace(username)
	if cfgUser == "" || inputUser == "" {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(inputUser), []byte(cfgUser)) == 1
}

func (h *Handler) isLoginLocked(now time.Time) bool {
	h.loginFailuresMu.Lock()
	defer h.loginFailuresMu.Unlock()

	h.pruneLoginFailuresLocked(now)
	if h.loginLockedUntil.After(now) {
		return true
	}
	if !h.loginLockedUntil.IsZero() {
		h.loginLockedUntil = time.Time{}
	}
	return false
}

func (h *Handler) recordFailedLoginAttempt(now time.Time) {
	h.loginFailuresMu.Lock()
	defer h.loginFailuresMu.Unlock()

	h.pruneLoginFailuresLocked(now)
	h.loginFailureTimes = append(h.loginFailureTimes, now)
	if len(h.loginFailureTimes) >= loginFailureThreshold {
		h.loginLockedUntil = now.Add(loginLockDuration)
	}
}

func (h *Handler) clearFailedLoginAttempts() {
	h.loginFailuresMu.Lock()
	defer h.loginFailuresMu.Unlock()
	h.loginFailureTimes = nil
	h.loginLockedUntil = time.Time{}
}

func (h *Handler) pruneLoginFailuresLocked(now time.Time) {
	if len(h.loginFailureTimes) == 0 {
		return
	}
	cutoff := now.Add(-loginFailureWindow)
	idx := 0
	for idx < len(h.loginFailureTimes) && h.loginFailureTimes[idx].Before(cutoff) {
		idx++
	}
	if idx > 0 {
		remaining := len(h.loginFailureTimes) - idx
		if remaining <= 0 {
			h.loginFailureTimes = nil
			return
		}
		trimmed := make([]time.Time, remaining)
		copy(trimmed, h.loginFailureTimes[idx:])
		h.loginFailureTimes = trimmed
	}
}

func (h *Handler) authPrincipalID(c echo.Context) string {
	if c != nil {
		if p, ok := models.PrincipalFromContext(c.Request().Context()); ok {
			return "user:" + p.UserID
		}
	}
	if c != nil {
		if value := c.Get("auth_user"); value != nil {
			if user, ok := value.(*auth.User); ok && strings.TrimSpace(user.Username) != "" {
				return "web:" + strings.TrimSpace(user.Username)
			}
		}
	}
	return "local"
}

func (h *Handler) AuthLogout(c echo.Context) error {
	c.Response().Header().Set("Cache-Control", "no-store")
	if h.authMode == auth.AuthModeHostedSSO {
		origins := c.Request().Header.Values("Origin")
		if len(origins) != 1 || origins[0] != h.appBaseURL {
			return c.NoContent(http.StatusForbidden)
		}
		if h.organizationSvc != nil {
			if cookie, err := c.Cookie(auth.DefaultCookieName); err == nil {
				if err := h.organizationSvc.Logout(c.Request().Context(), cookie.Value); err != nil {
					return err
				}
			}
		}
		c.SetCookie(h.hostedSessionDeletionCookie())
		return c.Redirect(http.StatusFound, "/logged-out")
	}
	if h.organizationSvc != nil {
		if err := requireOrgSameOrigin(c); err != nil {
			return err
		}
		if cookie, err := c.Cookie(h.authCfg.CookieName); err == nil {
			if err := h.organizationSvc.Logout(c.Request().Context(), cookie.Value); err != nil {
				return err
			}
		}
	}
	if h.authCfg != nil {
		secure := c.Scheme() == "https"
		c.SetCookie(h.authCfg.ClearSessionCookie(secure))
	}
	return c.Redirect(http.StatusFound, "/login")
}

func (h *Handler) AuthMe(c echo.Context) error {
	if h.organizationSvc != nil {
		return h.organizationMe(c)
	}
	c.Response().Header().Set("Cache-Control", "no-store")
	if h.authMode == auth.AuthModeHostedSSO {
		session := h.recognizeSession(c.Request(), time.Now())
		if session.hostedClaims == nil {
			if session.hostedCookieState == hostedCookieInvalid {
				c.SetCookie(h.hostedSessionDeletionCookie())
			}
			return c.JSON(http.StatusUnauthorized, map[string]any{"authenticated": false})
		}
		claims := session.hostedClaims
		return c.JSON(http.StatusOK, map[string]any{
			"authenticated": true,
			"auth_source":   auth.HostedAuthSource,
			"subject":       claims.Subject,
			"email":         claims.Email,
			"username":      claims.Email,
			"display":       claims.Display,
		})
	}
	if !h.authEnabled() {
		return c.JSON(http.StatusOK, map[string]any{
			"authenticated": false,
		})
	}

	if v := c.Get("auth_user"); v != nil {
		if u, ok := v.(*auth.User); ok {
			return c.JSON(http.StatusOK, map[string]any{
				"authenticated": true,
				"username":      u.Username,
				"display":       u.Display,
			})
		}
	}

	session := h.recognizeSession(c.Request(), time.Now())
	if session.err != nil {
		if errors.Is(session.err, http.ErrNoCookie) || errors.Is(session.err, auth.ErrExpiredToken) || errors.Is(session.err, auth.ErrInvalidToken) {
			return c.JSON(http.StatusUnauthorized, map[string]any{"authenticated": false})
		}
		return session.verificationError()
	}
	user := session.localUser

	return c.JSON(http.StatusOK, map[string]any{
		"authenticated": true,
		"username":      user.Username,
		"display":       user.Display,
	})
}

type actionPrincipalKey struct{}

// actionCtx carries authPrincipalID into actions, which have no echo context.
func (h *Handler) actionCtx(c echo.Context) context.Context {
	return context.WithValue(c.Request().Context(), actionPrincipalKey{}, h.authPrincipalID(c))
}

// principalIDFromContext is authPrincipalID inside an action. Remote callers
// arrive with the socket's principal instead.
func principalIDFromContext(ctx context.Context) string {
	if id, ok := ctx.Value(actionPrincipalKey{}).(string); ok {
		return id
	}
	if p, ok := models.PrincipalFromContext(ctx); ok {
		return "user:" + p.UserID
	}
	return "local"
}
