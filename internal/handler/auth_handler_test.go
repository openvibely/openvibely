package handler

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/themes"
)

func authTestHandler(t *testing.T) (*Handler, *echo.Echo) {
	t.Helper()
	h, e, _ := setupTestHandler(t)
	h.SetAuthConfig(auth.Config{
		Enabled:       true,
		Username:      "admin",
		Password:      "secret",
		SessionSecret: "test-signing-secret",
		SessionTTL:    time.Hour,
	})
	e = echo.New()
	e.Use(h.AuthMiddleware())
	h.RegisterRoutes(e)
	return h, e
}

func TestAuthLoginPage_Render(t *testing.T) {
	for _, desktop := range []bool{false, true} {
		t.Run(fmt.Sprintf("desktop=%t", desktop), func(t *testing.T) {
			h, e := authTestHandler(t)
			h.SetDesktopMode(desktop)
			req := httptest.NewRequest(http.MethodGet, "/login", nil)
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d", rec.Code)
			}
			if !strings.Contains(rec.Body.String(), "Sign in") {
				t.Fatalf("expected login page content, got %s", rec.Body.String())
			}
			// Browser visits to a desktop backend must not load native window APIs.
			for _, marker := range []string{"desktop-project-titlebar", "/wails/runtime.js"} {
				if strings.Contains(rec.Body.String(), marker) {
					t.Errorf("browser login includes native chrome %q", marker)
				}
			}
		})
	}
}

func TestAuthLogin_NativeTransition(t *testing.T) {
	h, e := authTestHandler(t)
	h.SetDesktopMode(true)
	for _, theme := range []string{themes.DefaultDarkThemeID, "openvibely-dark", "openvibely-light"} {
		if err := h.settingsRepo.Set(t.Context(), uiPreferenceThemeKey, theme); err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "/login", nil)
		req.Header.Set("X-OpenVibely-Native-Window", "1")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		html := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(html, "await window.openVibelyLoginNavigate(result.destination)") {
			t.Fatalf("%s: native login must await transition capture", theme)
		}
		if strings.Contains(html, `id="desktop-login-transition"`) != (runtime.GOOS == "darwin") {
			t.Fatalf("%s: incorrect transition platform scope", theme)
		}
		if !strings.Contains(html, "background-color: var(--login-frame,") {
			t.Fatalf("%s: native title bar must use the login theme frame color", theme)
		}
		if strings.Contains(html, "SetBackgroundColour") {
			t.Fatal("login must not paint the native window")
		}
	}
}

func TestAuthLogin_SuccessSetsCookieAndRedirects(t *testing.T) {
	_, e := authTestHandler(t)
	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "secret")
	form.Set("next", "")
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("expected redirect '/', got %q", loc)
	}

	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected session cookie to be set")
	}
	var found bool
	for _, c := range cookies {
		if c.Name == auth.DefaultCookieName {
			found = true
			if !c.HttpOnly {
				t.Fatal("expected HttpOnly cookie")
			}
			if c.SameSite != http.SameSiteLaxMode {
				t.Fatalf("expected SameSite=Lax, got %v", c.SameSite)
			}
			if c.Path != "/" {
				t.Fatalf("expected path '/', got %q", c.Path)
			}
		}
	}
	if !found {
		t.Fatalf("expected %s cookie", auth.DefaultCookieName)
	}
}

func TestAuthLogin_UsesSavedThemePreference(t *testing.T) {
	h, e := authTestHandler(t)
	check := func(saved, want string) {
		t.Helper()
		if err := h.settingsRepo.Set(t.Context(), uiPreferenceThemeKey, saved); err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/login", nil))
		html := rec.Body.String()
		if rec.Code != http.StatusOK || !strings.Contains(html, `data-color-theme="`+want+`"`) || strings.Contains(html, `ov-avatar`) {
			t.Fatalf("saved %q: expected login theme %q, status %d", saved, want, rec.Code)
		}
		for _, theme := range themes.Catalog() {
			if theme.ID != want {
				continue
			}
			for _, fragment := range []string{`data-theme="` + theme.Mode + `"`, "--login-page:" + theme.SurfaceCSS["--ov-surface-default-page"], "--login-card:" + theme.SurfaceCSS["--ov-surface-default-card"], "--login-frame:" + theme.SurfaceCSS["--ov-surface-default-frame"], "--ov-input-bg:" + theme.CSS["--ov-input-bg"], "--ov-button-bg:" + theme.CSS["--ov-button-bg"], "--ov-focus:" + theme.CSS["--ov-focus"]} {
				if !strings.Contains(html, fragment) {
					t.Errorf("%s: missing %s", want, fragment)
				}
			}
		}
	}
	check("", themes.DefaultDarkThemeID)
	check("missing-theme", themes.DefaultDarkThemeID)
	check("dark", themes.OpenVibelyDarkThemeID)
	check("light", themes.OpenVibelyLightThemeID)
	for _, theme := range themes.Catalog() {
		want := theme.ID
		if want == "openvibely-layered" {
			want = themes.OpenVibelyDarkThemeID
		}
		check(theme.ID, want)
	}
}

func TestAuthLogin_DesktopNavigatesDirectly(t *testing.T) {
	h, e := authTestHandler(t)
	h.SetDesktopMode(true)
	for _, test := range []struct{ next, destination string }{
		{"", "/tasks/new"},
		{"/tasks?project_id=one", "/tasks?project_id=one"},
	} {
		form := url.Values{"username": {"admin"}, "password": {"secret"}, "next": {base64.RawURLEncoding.EncodeToString([]byte(test.next))}}
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.Header.Set("Accept", "application/json")
		req.Header.Set("X-OpenVibely-Native-Window", "1")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		var result struct{ Destination string }
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &result) != nil || result.Destination != test.destination {
			t.Fatalf("next %q: status %d, body %s", test.next, rec.Code, rec.Body.String())
		}
	}
}

func TestAuthLogin_FailureRedirectsBackToLogin(t *testing.T) {
	_, e := authTestHandler(t)
	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "wrong")
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d", rec.Code)
	}
	if !strings.HasPrefix(rec.Header().Get("Location"), "/login?next=") {
		t.Fatalf("expected redirect to login with next, got %q", rec.Header().Get("Location"))
	}
}

func TestAuthLogout_ClearsCookieAndRedirects(t *testing.T) {
	_, e := authTestHandler(t)
	req := httptest.NewRequest(http.MethodPost, "/logout", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d", rec.Code)
	}
	if rec.Header().Get("Location") != "/login" {
		t.Fatalf("expected redirect to /login, got %q", rec.Header().Get("Location"))
	}

	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatal("expected clearing cookie")
	}
	if cookies[0].MaxAge != -1 {
		t.Fatalf("expected MaxAge=-1 clear cookie, got %d", cookies[0].MaxAge)
	}
}

func TestAuthMe_LocalSessionMatrix(t *testing.T) {
	h, e := authTestHandler(t)
	cfg := *h.authCfg
	cfg.CookieName = "custom_session"
	h.SetAuthConfig(cfg)
	now := time.Now()
	validToken, err := h.authCfg.SignToken(now)
	if err != nil {
		t.Fatal(err)
	}
	expiredToken, err := h.authCfg.SignToken(now.Add(-2 * time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	tamperedSignature, err := base64.RawURLEncoding.DecodeString(strings.Split(validToken, ".")[1])
	if err != nil {
		t.Fatal(err)
	}
	tamperedSignature[0] ^= 1
	tamperedToken := strings.Split(validToken, ".")[0] + "." + base64.RawURLEncoding.EncodeToString(tamperedSignature)

	for _, tt := range []struct {
		name              string
		cookie            string
		wantAuthenticated bool
	}{
		{name: "missing"},
		{name: "expired", cookie: expiredToken},
		{name: "tampered", cookie: tamperedToken},
		{name: "valid custom cookie", cookie: validToken, wantAuthenticated: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
			if tt.cookie != "" {
				req.AddCookie(&http.Cookie{Name: cfg.CookieName, Value: tt.cookie})
			}
			rec := httptest.NewRecorder()
			e.ServeHTTP(rec, req)
			if tt.wantAuthenticated {
				if rec.Code != http.StatusOK {
					t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
				}
				var body map[string]any
				if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
					t.Fatal(err)
				}
				if body["authenticated"] != true || body["username"] != cfg.Username || body["display"] != cfg.Username {
					t.Fatalf("body=%#v", body)
				}
				return
			}
			if rec.Code != http.StatusUnauthorized || strings.TrimSpace(rec.Body.String()) != `{"authenticated":false}` {
				t.Fatalf("status=%d body=%q", rec.Code, rec.Body.String())
			}
			if len(rec.Result().Cookies()) != 0 {
				t.Fatalf("local auth emitted cookies for rejected session: %#v", rec.Result().Cookies())
			}
		})
	}
}

func TestAuthMiddleware_FullPageRedirectWhenUnauthenticated(t *testing.T) {
	_, e := authTestHandler(t)
	req := httptest.NewRequest(http.MethodGet, "/tasks?project_id=p1", nil)
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d", rec.Code)
	}
	if !strings.HasPrefix(rec.Header().Get("Location"), "/login?next=") {
		t.Fatalf("expected login redirect, got %q", rec.Header().Get("Location"))
	}
}

func TestAuthMiddleware_HTMXGets401WithHXRedirect(t *testing.T) {
	_, e := authTestHandler(t)
	req := httptest.NewRequest(http.MethodGet, "/tasks/task-1/card/merge-options?project_id=p1", nil)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("HX-Current-URL", "http://example.com/tasks?project_id=p1")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", rec.Code)
	}
	redirectURL, err := url.Parse(rec.Header().Get("HX-Redirect"))
	if err != nil {
		t.Fatal(err)
	}
	nextURL, err := auth.DecodeNext(redirectURL.Query().Get("next"))
	if err != nil {
		t.Fatal(err)
	}
	if nextURL != "/tasks?project_id=p1" {
		t.Fatalf("expected login to return to the current Tasks page, got %q", nextURL)
	}
}

func TestAuthMiddleware_HTMXRejectsCrossOriginCurrentURL(t *testing.T) {
	_, e := authTestHandler(t)
	req := httptest.NewRequest(http.MethodGet, "/tasks/task-1/card/merge-options?project_id=p1", nil)
	req.Header.Set("HX-Request", "true")
	req.Header.Set("HX-Current-URL", "https://attacker.example/phishing")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	redirectURL, err := url.Parse(rec.Header().Get("HX-Redirect"))
	if err != nil {
		t.Fatal(err)
	}
	nextURL, err := auth.DecodeNext(redirectURL.Query().Get("next"))
	if err != nil {
		t.Fatal(err)
	}
	if nextURL != "/tasks/task-1/card/merge-options?project_id=p1" {
		t.Fatalf("expected unsafe current URL to fall back to the request URI, got %q", nextURL)
	}
}

func TestAuthMiddleware_HTMXRejectsUnauthenticatedMergeMutation(t *testing.T) {
	_, e := authTestHandler(t)
	req := httptest.NewRequest(http.MethodPost, "/tasks/unauthorized/worktree/merge", strings.NewReader("merge_type=merge"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("HX-Request", "true")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected unauthenticated merge mutation to return 401, got %d", rec.Code)
	}
	if !strings.HasPrefix(rec.Header().Get("HX-Redirect"), "/login?next=") {
		t.Fatalf("expected merge mutation to redirect authentication through HTMX, got %q", rec.Header().Get("HX-Redirect"))
	}
}

func TestAuthMiddleware_RejectsLocalSessionAtExpirationBoundary(t *testing.T) {
	h, e := authTestHandler(t)
	cfg := *h.authCfg
	cfg.SessionTTL = time.Second
	h.SetAuthConfig(cfg)

	for attempt := 0; attempt < 20; attempt++ {
		expiresAt := time.Now().Unix()
		token, err := h.authCfg.SignToken(time.Unix(expiresAt-1, 0))
		if err != nil {
			t.Fatalf("SignToken error: %v", err)
		}
		if time.Now().Unix() != expiresAt {
			continue
		}

		req := httptest.NewRequest(http.MethodGet, "/tasks?project_id=p1", nil)
		req.AddCookie(&http.Cookie{Name: h.authCfg.CookieName, Value: token})
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)

		if rec.Code == http.StatusFound && strings.HasPrefix(rec.Header().Get("Location"), "/login?next=") {
			return
		}
		if time.Now().Unix() == expiresAt {
			t.Fatalf("local session was accepted at its expiration boundary: status=%d location=%q", rec.Code, rec.Header().Get("Location"))
		}
	}

	t.Fatal("could not observe a stable exact expiration boundary")
}

func TestAuthMiddleware_AllowsAuthenticatedPassThrough(t *testing.T) {
	h, e := authTestHandler(t)
	token, err := h.authCfg.SignToken(time.Now())
	if err != nil {
		t.Fatalf("SignToken error: %v", err)
	}

	req := httptest.NewRequest(http.MethodGet, "/tasks", nil)
	req.AddCookie(&http.Cookie{Name: auth.DefaultCookieName, Value: token, Path: "/"})
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code == http.StatusFound || rec.Code == http.StatusUnauthorized {
		t.Fatalf("expected authenticated request to pass through, got %d", rec.Code)
	}
}

func TestAuthLogin_ColonUsernameSessionAuthenticatesProtectedRequest(t *testing.T) {
	h, e := authTestHandler(t)
	h.SetAuthConfig(auth.Config{
		Enabled:       true,
		Username:      "ops:prod",
		Password:      "secret",
		SessionSecret: "test-signing-secret",
		SessionTTL:    time.Hour,
	})

	form := url.Values{}
	form.Set("username", "ops:prod")
	form.Set("password", "secret")
	form.Set("next", "")
	loginReq := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	loginReq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	loginRec := httptest.NewRecorder()
	e.ServeHTTP(loginRec, loginReq)
	if loginRec.Code != http.StatusFound {
		t.Fatalf("expected login redirect 302, got %d", loginRec.Code)
	}
	var sessionCookie *http.Cookie
	for _, c := range loginRec.Result().Cookies() {
		if c.Name == auth.DefaultCookieName {
			sessionCookie = c
		}
	}
	if sessionCookie == nil {
		t.Fatal("expected session cookie after login")
	}

	meReq := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
	meReq.AddCookie(sessionCookie)
	meRec := httptest.NewRecorder()
	e.ServeHTTP(meRec, meReq)
	if meRec.Code != http.StatusOK {
		t.Fatalf("expected authenticated /auth/me 200, got %d body=%s", meRec.Code, meRec.Body.String())
	}
	if !strings.Contains(meRec.Body.String(), `"authenticated":true`) || !strings.Contains(meRec.Body.String(), `"username":"ops:prod"`) {
		t.Fatalf("expected authenticated ops:prod session, got %s", meRec.Body.String())
	}

	protectedReq := httptest.NewRequest(http.MethodGet, "/tasks", nil)
	protectedReq.AddCookie(sessionCookie)
	protectedRec := httptest.NewRecorder()
	e.ServeHTTP(protectedRec, protectedReq)
	if protectedRec.Code == http.StatusFound || protectedRec.Code == http.StatusUnauthorized {
		t.Fatalf("expected colon-username session to reach protected route, got %d", protectedRec.Code)
	}
}

func TestAuthMiddleware_PublicRouteExceptions(t *testing.T) {
	_, e := authTestHandler(t)
	allowed := []string{
		"/login",
		"/favicon.png",
		"/favicon.ico",
		"/webhooks/inbound/token123",
		"/callback",
		"/auth/callback",
		"/oauth2callback",
		"/models/oauth/callback",
		"/channels/github/callback",
		"/channels/slack/callback",
	}
	for _, p := range allowed {
		req := httptest.NewRequest(http.MethodGet, p, nil)
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code == http.StatusFound && strings.HasPrefix(rec.Header().Get("Location"), "/login?next=") {
			t.Fatalf("expected public path %s not to be auth-redirected", p)
		}
	}
}

func TestAuthLoginFlowSanitizesRedirectDestinations(t *testing.T) {
	_, e := authTestHandler(t)
	tests := []struct {
		name        string
		destination string
		want        string
	}{
		{name: "safe internal path", destination: "/chat?project_id=p1", want: "/chat?project_id=p1"},
		{name: "backslash authority form", destination: "/\\attacker.example", want: "/"},
		{name: "double backslash authority form", destination: "/\\\\attacker.example", want: "/"},
		{name: "mixed slash authority form", destination: "/\\/attacker.example", want: "/"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			request := httptest.NewRequest(http.MethodGet, tt.destination, nil)
			loginResponse := httptest.NewRecorder()
			e.ServeHTTP(loginResponse, request)
			if loginResponse.Code != http.StatusFound {
				t.Fatalf("protected request: expected 302, got %d", loginResponse.Code)
			}

			loginLocation := loginResponse.Header().Get("Location")
			if !strings.HasPrefix(loginLocation, "/login?next=") {
				t.Fatalf("protected request: expected login redirect, got %q", loginLocation)
			}

			loginPageRequest := httptest.NewRequest(http.MethodGet, loginLocation, nil)
			loginPageResponse := httptest.NewRecorder()
			e.ServeHTTP(loginPageResponse, loginPageRequest)
			if loginPageResponse.Code != http.StatusOK {
				t.Fatalf("login page: expected 200, got %d", loginPageResponse.Code)
			}

			const hiddenNextPrefix = `<input type="hidden" name="next" value="`
			body := loginPageResponse.Body.String()
			nextStart := strings.Index(body, hiddenNextPrefix)
			if nextStart < 0 {
				t.Fatalf("login page did not contain hidden next value")
			}
			nextStart += len(hiddenNextPrefix)
			nextEnd := strings.IndexByte(body[nextStart:], '"')
			if nextEnd < 0 {
				t.Fatalf("login page hidden next value was not terminated")
			}
			nextEncoded := body[nextStart : nextStart+nextEnd]

			form := url.Values{}
			form.Set("username", "admin")
			form.Set("password", "secret")
			form.Set("next", nextEncoded)
			loginRequest := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
			loginRequest.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			finalResponse := httptest.NewRecorder()
			e.ServeHTTP(finalResponse, loginRequest)

			if finalResponse.Code != http.StatusFound {
				t.Fatalf("login submission: expected 302, got %d", finalResponse.Code)
			}
			if got := finalResponse.Header().Get("Location"); got != tt.want {
				t.Fatalf("login submission: expected redirect %q, got %q", tt.want, got)
			}
		})
	}
}

func TestAuthLogin_RejectsTamperedBackslashNext(t *testing.T) {
	_, e := authTestHandler(t)
	for _, destination := range []string{
		"/\\attacker.example",
		"/\\\\attacker.example",
		"/\\/attacker.example",
		"/%5Cattacker.example",
		"/safe\\path",
	} {
		t.Run(destination, func(t *testing.T) {
			encodedNext := base64.RawURLEncoding.EncodeToString([]byte(destination))
			form := url.Values{}
			form.Set("username", "admin")
			form.Set("password", "secret")
			form.Set("next", encodedNext)
			request := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
			request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			response := httptest.NewRecorder()
			e.ServeHTTP(response, request)

			if response.Code != http.StatusFound {
				t.Fatalf("expected 302, got %d", response.Code)
			}
			if got := response.Header().Get("Location"); got != "/" {
				t.Fatalf("expected safe local redirect '/', got %q", got)
			}
		})
	}
}

func TestAuthLogin_LocksAfterThreeFailedAttemptsForSixHours(t *testing.T) {
	_, e := authTestHandler(t)

	for i := 0; i < 3; i++ {
		form := url.Values{}
		form.Set("username", "admin")
		form.Set("password", "wrong")
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("attempt %d: expected 302, got %d", i+1, rec.Code)
		}
	}

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "secret")
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 while locked, got %d", rec.Code)
	}
	if !strings.HasPrefix(rec.Header().Get("Location"), "/login?next=") {
		t.Fatalf("expected redirect to login while locked, got %q", rec.Header().Get("Location"))
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == auth.DefaultCookieName && c.Value != "" {
			t.Fatalf("expected no session cookie while locked, got %q", c.Value)
		}
	}
}

func TestAuthLogin_WrongUsernameDoesNotTriggerConfiguredUserLockout(t *testing.T) {
	_, e := authTestHandler(t)

	for i := 0; i < 5; i++ {
		form := url.Values{}
		form.Set("username", "someone-else")
		form.Set("password", "wrong")
		req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		e.ServeHTTP(rec, req)
		if rec.Code != http.StatusFound {
			t.Fatalf("attempt %d: expected 302, got %d", i+1, rec.Code)
		}
	}

	form := url.Values{}
	form.Set("username", "admin")
	form.Set("password", "secret")
	req := httptest.NewRequest(http.MethodPost, "/login", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	e.ServeHTTP(rec, req)

	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "/" {
		t.Fatalf("expected successful redirect '/', got %q", loc)
	}
}

func TestAuthLoginLockout_SlidingWindowAndDuration(t *testing.T) {
	h, _ := authTestHandler(t)
	base := time.Date(2026, 1, 10, 9, 0, 0, 0, time.UTC)

	h.recordFailedLoginAttempt(base)
	h.recordFailedLoginAttempt(base.Add(30 * time.Minute))
	h.recordFailedLoginAttempt(base.Add(61 * time.Minute))
	if h.isLoginLocked(base.Add(61 * time.Minute)) {
		t.Fatal("did not expect lock after only two failures in the last hour")
	}

	thirdInWindow := base.Add(70 * time.Minute)
	h.recordFailedLoginAttempt(thirdInWindow)
	if !h.isLoginLocked(thirdInWindow) {
		t.Fatal("expected lock after third failure within one-hour sliding window")
	}
	if !h.isLoginLocked(thirdInWindow.Add(6*time.Hour - time.Second)) {
		t.Fatal("expected lock to remain active until full six-hour duration elapsed")
	}
	if h.isLoginLocked(thirdInWindow.Add(6*time.Hour + time.Second)) {
		t.Fatal("expected lock to expire after six hours")
	}
}

func TestAuthLoginLockout_SuccessClearsFailureState(t *testing.T) {
	h, _ := authTestHandler(t)
	base := time.Date(2026, 2, 2, 12, 0, 0, 0, time.UTC)

	h.recordFailedLoginAttempt(base)
	h.recordFailedLoginAttempt(base.Add(10 * time.Minute))
	h.clearFailedLoginAttempts()
	h.recordFailedLoginAttempt(base.Add(20 * time.Minute))

	if h.isLoginLocked(base.Add(20 * time.Minute)) {
		t.Fatal("did not expect lock after successful login cleared prior failures")
	}
}
