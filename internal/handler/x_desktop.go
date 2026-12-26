package handler

import (
	"crypto/rand"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/openvibely/openvibely/internal/models"
)

// The Wails cookie jar is private. Hand the browser a single-use ticket,
// keeping both the PKCE verifier and callback cookie out of the launch URL.
type xDesktopFlow struct {
	user, org, project        string
	ticket, redirect, browser string
	status, id                string
	expires                   time.Time
}

func (h *Handler) xNativeRequest(c echo.Context) bool {
	r := c.Request()
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	// desktopAssetProxy validates the Wails origin and translates its scheme.
	return h.nativeAuthWindow(c) && err == nil && peer.Addr().IsLoopback() &&
		(r.Host == "localhost" || r.Host == "wails.localhost") && r.Header.Get("Origin") == "http://"+r.Host
}

func (h *Handler) launchXDesktop(c echo.Context, actor models.Principal, project, state, browser, redirect string) error {
	ticket := rand.Text()
	h.channelOAuthMu.Lock()
	if h.xDesktopFlows == nil {
		h.xDesktopFlows = make(map[string]xDesktopFlow)
	}
	h.xDesktopFlows[state] = xDesktopFlow{
		user: actor.UserID, org: actor.OrgID, project: project,
		ticket: ticket, redirect: redirect, browser: browser,
		expires: time.Now().Add(10 * time.Minute), status: "pending",
	}
	h.channelOAuthMu.Unlock()
	remove := func() {
		h.channelOAuthMu.Lock()
		delete(h.xDesktopFlows, state)
		h.channelOAuthMu.Unlock()
	}
	link := strings.TrimSuffix(h.xAccounts.CallbackURL(), "/callback") + "/continue?ticket=" + ticket
	if err := openOAuthURL(link); err != nil {
		remove()
		return echo.NewHTTPError(502, "Could not open your system browser. Open Channels in a browser and try again.")
	}
	time.AfterFunc(10*time.Minute, remove)
	return c.JSON(200, map[string]string{"state": state})
}

func (h *Handler) continueXDesktop(c echo.Context, actor models.Principal) error {
	ticket := c.QueryParam("ticket")
	if !h.desktopMode || ticket == "" || !h.xCallbackOrigin(c.Request()) {
		return echo.NewHTTPError(403)
	}
	h.channelOAuthMu.Lock()
	for state, flow := range h.xDesktopFlows {
		if flow.ticket != ticket || flow.user != actor.UserID || flow.org != actor.OrgID || !time.Now().Before(flow.expires) {
			continue
		}
		redirect := flow.redirect
		flow.ticket, flow.redirect = "", ""
		h.xDesktopFlows[state] = flow
		h.channelOAuthMu.Unlock()
		setXCookie(c, state, flow.browser, h.xAccounts.CallbackURL())
		return c.Redirect(http.StatusFound, redirect)
	}
	h.channelOAuthMu.Unlock()
	return echo.NewHTTPError(403, "Sign in with the same OpenVibely account and restart X authorization from the desktop app.")
}

// Claim the callback before exchanging the code. A duplicate browser request
// must not report a failure while the first request is still completing.
func (h *Handler) claimXDesktop(actor models.Principal, state, browser string) (bool, error) {
	h.channelOAuthMu.Lock()
	defer h.channelOAuthMu.Unlock()
	flow, ok := h.xDesktopFlows[state]
	if !ok {
		return false, nil
	}
	if flow.user != actor.UserID || flow.org != actor.OrgID || flow.ticket != "" || browser == "" || flow.browser != browser || !time.Now().Before(flow.expires) {
		return false, echo.NewHTTPError(403, "Invalid X desktop callback")
	}
	flow.browser = ""
	h.xDesktopFlows[state] = flow
	return true, nil
}

func (h *Handler) finishXDesktop(state, status, id string) {
	h.channelOAuthMu.Lock()
	defer h.channelOAuthMu.Unlock()
	if flow, ok := h.xDesktopFlows[state]; ok {
		flow.status, flow.id = status, id
		h.xDesktopFlows[state] = flow
	}
}

func (h *Handler) xDesktopStatus(c echo.Context, actor models.Principal, project, state string) error {
	h.channelOAuthMu.Lock()
	flow, ok := h.xDesktopFlows[state]
	h.channelOAuthMu.Unlock()
	if !ok || flow.user != actor.UserID || flow.org != actor.OrgID || flow.project != project || !time.Now().Before(flow.expires) {
		return echo.NewHTTPError(410, "X sign-in expired. Start again.")
	}
	return c.JSON(200, map[string]string{"status": flow.status, "id": flow.id})
}
