package handler

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/auth"
	"github.com/openvibely/openvibely/internal/channel"
	"github.com/openvibely/openvibely/internal/models"
	"github.com/openvibely/openvibely/internal/persistence"
	"github.com/openvibely/openvibely/internal/service"
)

func (h *Handler) SetXAccounts(x *service.XAccounts) { h.xAccounts = x }

func (h *Handler) xSetupProblem() string {
	if h.localServicesAllowed != nil && !h.localServicesAllowed() {
		return "Local services are paused. Enable local services on this server before connecting X."
	}
	return h.xAccounts.SetupProblem()
}

func (h *Handler) xCallbackOrigin(req *http.Request) bool {
	scheme := "http"
	if req.TLS != nil || (h.organizationSvc != nil && h.organizationSvc.TrustedProxyPeer(req.RemoteAddr) && req.Header.Get("X-Forwarded-Proto") == "https") {
		scheme = "https"
	}
	return h.xAccounts.CallbackOrigin(scheme, req.Host)
}

func setXCookie(c echo.Context, state, browser, callback string) {
	c.SetCookie(&http.Cookie{Name: "ov_x_" + state, Value: browser, HttpOnly: true, Secure: strings.HasPrefix(callback, "https:"), SameSite: http.SameSiteLaxMode, MaxAge: 600, Path: "/channels/x/oauth/callback"})
}

func (h *Handler) xAccountsAPI(c echo.Context) error {
	req := c.Request()
	ctx := h.projectRuntimePrincipalContext(req.Context())
	c.Response().Header().Set("Cache-Control", "no-store")
	c.Response().Header().Set("Referrer-Policy", "no-referrer")
	x := h.xAccounts
	problem := h.xSetupProblem()
	if x == nil || problem != "" && c.Path() != "/channels/x/accounts" {
		return echo.NewHTTPError(503, problem)
	}
	project := c.QueryParam("project_id")
	if c.QueryParam("global") == "1" {
		project = models.AllProjectsID
	}
	decode := func(v any) bool {
		if !strings.HasPrefix(req.Header.Get("Content-Type"), "application/json") {
			return false
		}
		dec := json.NewDecoder(http.MaxBytesReader(c.Response(), req.Body, 24<<20))
		dec.DisallowUnknownFields()
		return dec.Decode(v) == nil && dec.Decode(new(any)) == io.EOF
	}
	prepareAuthors := func(settings *persistence.XSettings) bool {
		if settings == nil {
			return true
		}
		for i := range settings.AddAuthors {
			a := &settings.AddAuthors[i]
			a.ApplicationUserID = strings.TrimSpace(a.ApplicationUserID)
			if a.ApplicationUserID == "" && h.authMode == auth.AuthModeDisabled {
				a.ApplicationUserID = models.BootstrapUserID
			}
			if _, err := strconv.ParseUint(a.XUserID, 10, 64); err != nil || a.ApplicationUserID == "" {
				return false
			}
		}
		return true
	}
	actor, _ := models.PrincipalFromContext(ctx)
	var result any
	var err error
	switch c.Path() {
	case "/channels/x/oauth/continue":
		return h.continueXDesktop(c, actor)
	case "/channels/x/oauth/status":
		var in struct{ State string }
		if !h.xNativeRequest(c) || !decode(&in) {
			return echo.NewHTTPError(403)
		}
		return h.xDesktopStatus(c, actor, project, in.State)
	case "/channels/x/oauth/start", "/channels/x/oauth/desktop":
		desktop := c.Path() == "/channels/x/oauth/desktop"
		if desktop {
			if !h.xNativeRequest(c) {
				return echo.NewHTTPError(403)
			}
		} else {
			origin := req.Header.Get("Origin")
			scheme, host, _ := strings.Cut(origin, "://")
			if !h.xCallbackOrigin(req) || origin != "" && !x.CallbackOrigin(scheme, host) {
				return echo.NewHTTPError(403, "X callback origin mismatch. Open Channels at the registered callback origin. For HTTPS proxies, check AUTH_TRUSTED_PROXIES and X-Forwarded-Proto.")
			}
		}
		var in service.XConnect
		if !decode(&in) || !prepareAuthors(in.Settings) {
			return echo.NewHTTPError(400, "Invalid X configuration")
		}
		browser := rand.Text()
		var redirect string
		redirect, err = x.Begin(ctx, project, browser, in)
		if err == nil {
			u, _ := url.Parse(redirect)
			q := u.Query()
			if desktop {
				return h.launchXDesktop(c, actor, project, q.Get("state"), browser, redirect)
			}
			setXCookie(c, q.Get("state"), browser, q.Get("redirect_uri"))
			result = map[string]string{"url": redirect}
		}
	case "/channels/x/oauth/callback":
		if !h.xCallbackOrigin(req) {
			return echo.NewHTTPError(403, "X callback origin mismatch")
		}
		q := c.QueryParams()
		cookie, e := c.Cookie("ov_x_" + q.Get("state"))
		if e != nil || len(q["state"]) != 1 || len(q["code"]) > 1 {
			return echo.NewHTTPError(400, "Invalid X callback")
		}
		code := q.Get("code")
		if q.Has("error") {
			code = ""
		}
		state := q.Get("state")
		desktop, e := h.claimXDesktop(actor, state, cookie.Value)
		if e != nil {
			return e
		}
		var id string
		id, err = x.Callback(ctx, cookie.Value, req.Host, state, code)
		status := "connected"
		if err != nil {
			status = "authorization_failed"
			if errors.Is(err, service.ErrXSenderVerification) {
				status = "sender_verification_failed"
			} else if id != "" {
				// The grant was committed before ReloadConnections failed.
				status = "reload_failed"
			}
		}
		if desktop {
			h.finishXDesktop(state, status, id)
			message := "X authorization failed. Return to OpenVibely to try again."
			if id != "" {
				message = "X authorized. You can close this tab and return to OpenVibely."
			}
			return c.HTML(200, `<!doctype html><title>X authorization</title><p>`+message+`</p>`)
		}
		if strings.Contains(req.Header.Get("Accept"), "text/html") {
			// Only the result belongs in browser storage, never the callback code or state.
			data, _ := json.Marshal(map[string]string{"id": id, "status": status})
			return c.HTML(200, `<!doctype html><title>X authorization</title><script>
   const key='ov-x:'+new URLSearchParams(location.search).get('state');
   const query=sessionStorage.getItem(key);
   sessionStorage.removeItem(key);
   if(query!==null)sessionStorage.setItem('ov-x-result',JSON.stringify({...`+string(data)+`,query}));
   location.replace('/channels?'+new URLSearchParams(query||''));
   </script><a href="/channels">Return to Channels</a>`)
		}
		if errors.Is(err, service.ErrXSenderVerification) {
			return c.JSON(200, map[string]string{"connection_id": id, "status": status})
		}
		result = map[string]string{"connection_id": id}
	case "/channels/x/accounts":
		if req.Method == http.MethodGet {
			result, err = x.List(ctx, project)
			if err == nil {
				// Keep the account array compatible with existing API clients.
				c.Response().Header().Set("X-OV-X-Callback", x.CallbackURL())
				if problem != "" {
					c.Response().Header().Set("X-OV-X-Setup-Error", problem)
				}
			}
		} else {
			var in service.XManage
			if !decode(&in) || !prepareAuthors(in.Settings) {
				return echo.NewHTTPError(400, "Invalid X operation")
			}
			if problem != "" && in.Operation != "lookup_app" {
				return echo.NewHTTPError(503, problem)
			}
			result, err = x.Manage(ctx, project, in)
		}
	case "/channels/x/action":
		var in service.XAction
		if !decode(&in) {
			return echo.NewHTTPError(400, "Invalid X action")
		}
		if _, e := x.List(ctx, project); e != nil {
			return echo.NewHTTPError(403)
		}
		out := h.channelMessageRouter.XAction(ctx, project, in)
		if out.MediaUploadFailed {
			return echo.NewHTTPError(http.StatusBadGateway, channel.MediaUploadFailureMessage)
		}
		if out.Blocked && !out.PendingReview {
			return echo.NewHTTPError(403, "X action blocked")
		}
		result = out
	default:
		return echo.NewHTTPError(404)
	}
	if errors.Is(err, channel.ErrConflict) {
		return echo.NewHTTPError(409, "X configuration changed")
	}
	if err != nil {
		return echo.NewHTTPError(403, "X request denied or unavailable")
	}
	return c.JSON(200, result)
}
